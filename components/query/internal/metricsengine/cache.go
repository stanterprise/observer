package metricsengine

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stanterprise/observer/internal/metrics"
	"gorm.io/gorm"
)

// cachedResult is a row of metric_results.
type cachedResult struct {
	CacheKey       string
	MetricID       string
	Payload        []byte
	CalculatedAt   time.Time
	FreshUntil     time.Time
	UsableUntil    time.Time
	LastAccessedAt time.Time
}

func loadResult(ctx context.Context, db *gorm.DB, key string) (*cachedResult, error) {
	var rows []cachedResult
	err := db.WithContext(ctx).Raw(`SELECT cache_key, metric_id, payload::text AS payload, calculated_at, fresh_until, usable_until, last_accessed_at
		FROM metric_results WHERE cache_key = ?`, key).Scan(&rows).Error
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	return &rows[0], nil
}

func (c *cachedResult) decode() (metrics.Result, error) {
	var result metrics.Result
	err := json.Unmarshal(c.Payload, &result)
	return result, err
}

// lineageCandidates bounds how many earlier results loadLineage inspects.
const lineageCandidates = 5

// lineageResult is a cached result together with its stored identity.
type lineageResult struct {
	cachedResult
	Identity []byte
}

// lineageRow is the flat scan target of loadLineage.
type lineageRow struct {
	CacheKey       string
	MetricID       string
	Identity       []byte
	Payload        []byte
	CalculatedAt   time.Time
	FreshUntil     time.Time
	UsableUntil    time.Time
	LastAccessedAt time.Time
}

// loadLineage returns the newest usable results that share identity's calculation inputs except
// for the window and anchor. Callers validate each candidate's window.
func loadLineage(ctx context.Context, db *gorm.DB, identity metrics.Identity, now time.Time) ([]*lineageResult, error) {
	lineage, err := json.Marshal(map[string]any{
		"metricId": identity.MetricID, "calculationRevision": identity.CalculationRevision, "type": identity.Type,
		"algorithmVersion": identity.AlgorithmVersion, "filterScope": identity.FilterScope,
		"populationDigest": identity.PopulationDigest, "resolution": identity.Resolution,
	})
	if err != nil {
		return nil, err
	}
	var rows []lineageRow
	err = db.WithContext(ctx).Raw(`SELECT cache_key, metric_id, identity::text AS identity, payload::text AS payload,
			calculated_at, fresh_until, usable_until, last_accessed_at
		FROM metric_results WHERE metric_id = ? AND usable_until > ? AND identity @> ?::jsonb
		ORDER BY calculated_at DESC LIMIT ?`, identity.MetricID, now, string(lineage), lineageCandidates).Scan(&rows).Error
	if err != nil {
		return nil, err
	}
	results := make([]*lineageResult, 0, len(rows))
	for _, row := range rows {
		results = append(results, &lineageResult{Identity: row.Identity, cachedResult: cachedResult{
			CacheKey: row.CacheKey, MetricID: row.MetricID, Payload: row.Payload, CalculatedAt: row.CalculatedAt,
			FreshUntil: row.FreshUntil, UsableUntil: row.UsableUntil, LastAccessedAt: row.LastAccessedAt,
		}})
	}
	return results, nil
}

// storeResult upserts a successful calculation. An existing row is replaced only by a newer
// calculation, so a slow, older computation never overwrites a fresher one.
func storeResult(ctx context.Context, tx *gorm.DB, key string, identity metrics.Identity, result metrics.Result, calculatedAt time.Time, fresh, usable time.Duration) (bool, error) {
	identityJSON, err := json.Marshal(identity)
	if err != nil {
		return false, err
	}
	payload, err := json.Marshal(result)
	if err != nil {
		return false, err
	}
	// A savepoint keeps the transaction usable if the Metric was deleted concurrently (FK violation).
	if err := tx.SavePoint("store_result").Error; err != nil {
		return false, err
	}
	outcome := tx.WithContext(ctx).Exec(`INSERT INTO metric_results
		(cache_key, metric_id, identity, payload, calculated_at, fresh_until, usable_until, last_accessed_at)
		VALUES (?, ?, ?::jsonb, ?::jsonb, ?, ?, ?, ?)
		ON CONFLICT (cache_key) DO UPDATE SET payload = EXCLUDED.payload, identity = EXCLUDED.identity,
			calculated_at = EXCLUDED.calculated_at, fresh_until = EXCLUDED.fresh_until,
			usable_until = EXCLUDED.usable_until, last_accessed_at = EXCLUDED.last_accessed_at
		WHERE metric_results.calculated_at < EXCLUDED.calculated_at`,
		key, identity.MetricID, string(identityJSON), string(payload), calculatedAt, calculatedAt.Add(fresh), calculatedAt.Add(usable), calculatedAt)
	if outcome.Error != nil {
		var pgErr *pgconn.PgError
		if errors.As(outcome.Error, &pgErr) && pgErr.Code == "23503" {
			// The Metric was deleted while calculating; the result is simply not cached.
			return false, tx.RollbackTo("store_result").Error
		}
		return false, outcome.Error
	}
	return outcome.RowsAffected > 0, nil
}

// touchResult records access at most once per interval so that reads stay cheap.
func touchResult(ctx context.Context, db *gorm.DB, key string, now time.Time, interval time.Duration) error {
	return db.WithContext(ctx).Exec(`UPDATE metric_results SET last_accessed_at = ? WHERE cache_key = ? AND last_accessed_at < ?`,
		now, key, now.Add(-interval)).Error
}

// cleanupLockKey serializes the cleanup sweep across Query replicas.
const cleanupLockKey int64 = 0x6f62736d65747231 // "obsmetr1"

// cleanup deletes unusable results, then results beyond the per-Metric and global caps (least
// recently accessed first). Each statement deletes at most batch rows; it returns rows deleted.
func cleanup(ctx context.Context, db *gorm.DB, now time.Time, batch, perMetric, global int) (int64, error) {
	var deleted int64
	err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var locked bool
		if err := tx.Raw(`SELECT pg_try_advisory_xact_lock(?)`, cleanupLockKey).Scan(&locked).Error; err != nil || !locked {
			return err
		}
		statements := []struct {
			sql  string
			args []any
		}{
			{`DELETE FROM metric_results WHERE cache_key IN (
				SELECT cache_key FROM metric_results WHERE usable_until < ? ORDER BY usable_until LIMIT ?)`, []any{now, batch}},
			{`DELETE FROM metric_results WHERE cache_key IN (
				SELECT cache_key FROM (SELECT cache_key, row_number() OVER (PARTITION BY metric_id ORDER BY last_accessed_at DESC, cache_key) AS rn
					FROM metric_results) ranked WHERE rn > ? LIMIT ?)`, []any{perMetric, batch}},
			{`DELETE FROM metric_results WHERE cache_key IN (
				SELECT cache_key FROM metric_results ORDER BY last_accessed_at DESC, cache_key OFFSET ? LIMIT ?)`, []any{global, batch}},
		}
		for _, statement := range statements {
			result := tx.Exec(statement.sql, statement.args...)
			if result.Error != nil {
				return result.Error
			}
			deleted += result.RowsAffected
		}
		return nil
	})
	return deleted, err
}

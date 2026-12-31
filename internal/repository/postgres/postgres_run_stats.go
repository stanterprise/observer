package postgres

import (
	"context"
	"fmt"
	"time"

	m "github.com/stanterprise/observer/internal/models"
	"github.com/stanterprise/observer/internal/repository"
	"gorm.io/gorm"
)

// recomputeRunStatsSQL rebuilds the run_stats row of one run from its tests rows in ONE statement.
// It produces the same numbers as ensureRunStats + collectRunStats (the Go oracle used by the
// SQLite tests): the counters follow mapStatusToRunStatsColumn, total is the number of tests, and
// duration is the time between the stats row's created_at and now, in whole milliseconds
// (truncated toward zero like time.Duration.Milliseconds) while the run is still running. Once the
// run is terminal (its status is a result and finished_at is set by the run.end finalize) the
// duration is frozen at finished_at, so a recompute that lands after run.end (debounced scheduler,
// late event, redelivery) reproduces the same value instead of advancing it. A missing stats row is created with
// created_at = the run's started_at (or now) and name = the run's name (or its id); a stats name
// that is still the defaulted run id is upgraded to the run's real name.
//
// The canonical_* columns count the read-path status of each test (CanonicalTestStatusSQL) for
// metrics, and canonical_finished_at records the terminal finished_at they were computed against.
// tests.status is derived from the attempts of the execution that wrote last, so it already equals
// the canonical status unless the test has attempts in several executions; only those tests pay for
// the canonical derivation, so a sharded run costs one pass over its tests.
//
// Parameters: run id, now.
var recomputeRunStatsSQL = `WITH p AS (
  SELECT ?::text AS run_id, ?::timestamptz AS now_at
), r AS (
  SELECT runs.id, COALESCE(NULLIF(runs.name, ''), runs.id) AS name, runs.started_at,
         CASE WHEN COALESCE(runs.status, '') NOT IN ('', 'RUNNING', 'NOT_RUN') THEN runs.finished_at END AS terminal_at
    FROM runs, p WHERE runs.id = p.run_id
), multi_ids AS (
  SELECT a.test_id FROM test_attempts a JOIN p ON a.run_id = p.run_id
   GROUP BY a.test_id HAVING count(DISTINCT a.execution_id) > 1
), multi AS MATERIALIZED (
  SELECT tests.id, ` + CanonicalTestStatusSQL("tests") + ` AS canonical
    FROM multi_ids JOIN p ON true JOIN tests ON tests.run_id = p.run_id AND tests.id = multi_ids.test_id
), t AS (
  SELECT tests.status, COALESCE(multi.canonical, tests.status, '') AS canonical
    FROM tests JOIN p ON tests.run_id = p.run_id LEFT JOIN multi ON multi.id = tests.id
), c AS (
  SELECT count(*) AS total,
         count(*) FILTER (WHERE t.status = 'PASSED') AS passed,
         count(*) FILTER (WHERE t.status = 'FAILED') AS failed,
         count(*) FILTER (WHERE t.status = 'SKIPPED') AS skipped,
         count(*) FILTER (WHERE t.status = 'FLAKY') AS flaky,
         count(*) FILTER (WHERE t.status = 'BROKEN') AS broken,
         count(*) FILTER (WHERE t.status = 'TIMEDOUT') AS timedout,
         count(*) FILTER (WHERE t.status = 'INTERRUPTED') AS interrupted,
         count(*) FILTER (WHERE t.status = 'NOT_RUN') AS not_run,
         count(*) FILTER (WHERE COALESCE(t.status, '') IN ('RUNNING', '')) AS running,
         count(*) FILTER (WHERE COALESCE(t.status, '') NOT IN
             ('PASSED', 'FAILED', 'SKIPPED', 'FLAKY', 'BROKEN', 'TIMEDOUT', 'INTERRUPTED', 'NOT_RUN', 'RUNNING', '')) AS unknown,
         count(*) FILTER (WHERE t.canonical NOT IN ('NOT_RUN', 'RUNNING', '')) AS canonical_executed,
         count(*) FILTER (WHERE t.canonical = 'PASSED') AS canonical_passed,
         count(*) FILTER (WHERE t.canonical = 'FLAKY') AS canonical_flaky,
         count(*) FILTER (WHERE t.canonical = 'FAILED') AS canonical_failed,
         count(*) FILTER (WHERE t.canonical = 'BROKEN') AS canonical_broken,
         count(*) FILTER (WHERE t.canonical = 'TIMEDOUT') AS canonical_timedout
    FROM t
)
INSERT INTO run_stats AS s (run_id, name, total, passed, failed, flaky, skipped, broken, timedout, interrupted,
                            unknown, not_run, running, duration, created_at, updated_at,
                            canonical_executed, canonical_passed, canonical_flaky, canonical_failed,
                            canonical_broken, canonical_timedout, canonical_finished_at)
SELECT r.id, r.name, c.total, c.passed, c.failed, c.flaky, c.skipped, c.broken, c.timedout, c.interrupted,
       c.unknown, c.not_run, c.running,
       trunc(extract(epoch FROM (COALESCE(r.terminal_at, p.now_at) - COALESCE(r.started_at, p.now_at))) * 1000)::bigint,
       COALESCE(r.started_at, p.now_at), p.now_at,
       c.canonical_executed, c.canonical_passed, c.canonical_flaky, c.canonical_failed,
       c.canonical_broken, c.canonical_timedout, r.terminal_at
  FROM p, r, c
ON CONFLICT (run_id) DO UPDATE SET
    name = (CASE WHEN COALESCE(s.name, '') IN ('', s.run_id) THEN EXCLUDED.name ELSE s.name END),
    total = EXCLUDED.total, passed = EXCLUDED.passed, failed = EXCLUDED.failed, flaky = EXCLUDED.flaky,
    skipped = EXCLUDED.skipped, broken = EXCLUDED.broken, timedout = EXCLUDED.timedout,
    interrupted = EXCLUDED.interrupted, unknown = EXCLUDED.unknown, not_run = EXCLUDED.not_run,
    running = EXCLUDED.running,
    duration = trunc(extract(epoch FROM (COALESCE((SELECT terminal_at FROM r), EXCLUDED.updated_at) - s.created_at)) * 1000)::bigint,
    updated_at = EXCLUDED.updated_at,
    canonical_executed = EXCLUDED.canonical_executed, canonical_passed = EXCLUDED.canonical_passed,
    canonical_flaky = EXCLUDED.canonical_flaky, canonical_failed = EXCLUDED.canonical_failed,
    canonical_broken = EXCLUDED.canonical_broken, canonical_timedout = EXCLUDED.canonical_timedout,
    canonical_finished_at = EXCLUDED.canonical_finished_at`

// RecomputeRunStats rebuilds the run_stats row of runID from the tests rows of the run.
//
// It runs as ONE transaction that first takes the run's advisory lock (pg_advisory_xact_lock on
// hashtext(run_id)) and only then reads the tests rows, as a separate statement so that it gets a
// fresh READ COMMITTED snapshot after the lock was acquired. Concurrent callers for the same run
// (goroutines or replicas) are therefore serialised and each one sees every test row committed
// before it started, so the last recompute always reflects all committed tests: the unsynchronised
// read-compute-write of the earlier implementation lost updates. The call is idempotent and cheap
// to repeat; a run that does not exist is ignored.
func (r *PostgresRepository) RecomputeRunStats(ctx context.Context, runID string) error {
	if err := repository.ValidateRunID(runID); err != nil {
		return err
	}
	if err := r.ensureDB(); err != nil {
		return err
	}

	now := time.Now()
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		return r.recomputeRunStatsInTx(ctx, tx, runID, now)
	})
	if err != nil {
		return fmt.Errorf("recompute run stats %s: %w", runID, err)
	}
	r.logger.Debug("run stats recomputed", "run_id", runID)
	return nil
}

func (r *PostgresRepository) recomputeRunStatsInTx(ctx context.Context, tx *gorm.DB, runID string, now time.Time) error {
	if !isPostgres(tx) {
		// Portable path (SQLite in unit tests): same result through the Go helpers.
		var run m.TestRun
		if err := tx.Where("id = ?", runID).First(&run).Error; err != nil {
			if err == gorm.ErrRecordNotFound {
				return nil
			}
			return fmt.Errorf("load run: %w", err)
		}
		if err := ensureRunStats(tx, &run, now); err != nil {
			return err
		}
		_, err := r.collectRunStats(ctx, tx, runID)
		return err
	}

	if err := lockRunStats(tx, runID); err != nil {
		return err
	}
	if err := tx.Exec(recomputeRunStatsSQL, runID, now).Error; err != nil {
		return fmt.Errorf("upsert run_stats: %w", err)
	}
	return nil
}

// lockRunStats serialises run_stats recomputes of one run: it takes the transaction-scoped advisory
// lock keyed by the run id (hashtext(run_id)) and holds it until the transaction ends. Every
// transaction that reads the tests rows in order to write run_stats must call it BEFORE reading
// them, and as its own statement so the following read gets a fresh snapshot. It is a no-op on
// dialects without advisory locks (SQLite in unit tests).
func lockRunStats(tx *gorm.DB, runID string) error {
	if !isPostgres(tx) {
		return nil
	}
	if err := tx.Exec("SELECT pg_advisory_xact_lock(hashtext(?))", runID).Error; err != nil {
		return fmt.Errorf("lock run stats for run %s: %w", runID, err)
	}
	return nil
}

func isPostgres(tx *gorm.DB) bool {
	return tx != nil && tx.Dialector != nil && tx.Name() == "postgres"
}

// PendingCanonicalRunStats returns up to limit run ids, in ascending order after afterRunID, whose
// run_stats row has no canonical counts yet (rows written before migration 000009). Recomputing
// them with RecomputeRunStats fills the counts; callers page with the last returned id.
func (r *PostgresRepository) PendingCanonicalRunStats(ctx context.Context, afterRunID string, limit int) ([]string, error) {
	if err := r.ensureDB(); err != nil {
		return nil, err
	}
	ids := []string{}
	err := r.db.WithContext(ctx).Model(&m.RunStat{}).
		Where("canonical_executed IS NULL AND run_id > ?", afterRunID).
		Order("run_id").Limit(limit).Pluck("run_id", &ids).Error
	if err != nil {
		return nil, fmt.Errorf("list run stats pending canonical counts: %w", err)
	}
	return ids, nil
}

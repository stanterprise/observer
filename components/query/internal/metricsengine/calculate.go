package metricsengine

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/stanterprise/observer/internal/metrics"
	"github.com/stanterprise/observer/internal/repository/postgres"
	"github.com/stanterprise/observer/internal/search"
	"gorm.io/gorm"
)

// Terminal logical run statuses produced by the run reducer. Only finished runs in one of these
// statuses are eligible, so active and UNKNOWN runs never contribute.
var eligibleRunStatuses = []string{"PASSED", "FAILED", "TIMEDOUT", "INTERRUPTED"}

// Canonical test outcome classes; see docs/projects-metrics-contract.md.
const (
	outcomeStatuses    = "'PASSED', 'FLAKY', 'FAILED', 'BROKEN', 'TIMEDOUT'"
	successfulStatuses = "'PASSED', 'FLAKY'"
)

// settledRunStats matches the run_stats row of eligible run e when its counters equal the canonical
// test outcomes: the row was recomputed after the run finished, and the run has at most one
// execution. With several executions a late event of an older execution can make the canonical
// read path select that execution while tests.status keeps the newer one.
const settledRunStats = "rs.run_id = e.id AND rs.updated_at >= e.finished_at" +
	" AND (SELECT count(*) FROM (SELECT 1 FROM run_executions x WHERE x.run_id = e.id LIMIT 2) executions) < 2"

// aggregateSQL builds one statement returning a row per populated bucket.
// Test statistics are joined only for test-based types and duration percentiles
// are computed only for the P95 type. predicate is a compiled Search condition over runs.
//
// Test statistics come from the per-run run_stats counters when they are settled, so the cost
// scales with runs rather than tests. Other runs derive the canonical status of each test.
func aggregateSQL(definition metrics.TypeDefinition, predicate string) string {
	where := "runs.finished_at IS NOT NULL AND runs.started_at IS NOT NULL" +
		" AND runs.status IN ('" + strings.Join(eligibleRunStatuses, "', '") + "')" +
		" AND runs.started_at >= ? AND runs.started_at < ?"
	if predicate != "" {
		where += " AND (" + predicate + ")"
	}
	p95 := "NULL::double precision"
	if definition.ID == metrics.TypeRunDurationP95 {
		p95 = "percentile_cont(0.95) WITHIN GROUP (ORDER BY e.duration_ms) FILTER (WHERE e.duration_ms >= 0)"
	}
	var b strings.Builder
	b.WriteString("WITH eligible AS MATERIALIZED (SELECT runs.id, runs.finished_at, date_trunc(?, runs.started_at, 'UTC') AS bucket," +
		" EXTRACT(EPOCH FROM (runs.finished_at - runs.started_at))::double precision * 1000 AS duration_ms FROM runs WHERE " + where + "),\n")
	b.WriteString("run_aggregate AS (SELECT e.bucket, count(*) AS matched_runs," +
		" count(*) FILTER (WHERE e.duration_ms >= 0) AS duration_count," +
		" COALESCE(sum(e.duration_ms) FILTER (WHERE e.duration_ms >= 0), 0) AS duration_sum, " + p95 + " AS duration_p95" +
		" FROM eligible e GROUP BY e.bucket)")
	if definition.TestBased {
		b.WriteString(",\ntest_status AS (SELECT e.bucket, " + postgres.CanonicalTestStatusSQL("t") + " AS status" +
			" FROM eligible e JOIN tests t ON t.run_id = e.id" +
			" WHERE NOT EXISTS (SELECT 1 FROM run_stats rs WHERE " + settledRunStats + ")),\n")
		// run_stats.running counts RUNNING and empty statuses; both paths exclude them from totals.
		b.WriteString("test_counts AS (SELECT e.bucket, (rs.total - rs.not_run - rs.running)::bigint AS total_tests," +
			" (rs.passed + rs.flaky + rs.failed + rs.broken + rs.timedout)::bigint AS outcome_tests," +
			" (rs.passed + rs.flaky)::bigint AS successful_tests, rs.flaky::bigint AS flaky_tests" +
			" FROM eligible e JOIN run_stats rs ON " + settledRunStats +
			"\nUNION ALL SELECT s.bucket," +
			" count(*) FILTER (WHERE s.status NOT IN ('NOT_RUN', 'RUNNING', '')) AS total_tests," +
			" count(*) FILTER (WHERE s.status IN (" + outcomeStatuses + ")) AS outcome_tests," +
			" count(*) FILTER (WHERE s.status IN (" + successfulStatuses + ")) AS successful_tests," +
			" count(*) FILTER (WHERE s.status = 'FLAKY') AS flaky_tests" +
			" FROM test_status s GROUP BY s.bucket),\n")
		b.WriteString("test_aggregate AS (SELECT c.bucket, sum(c.total_tests)::bigint AS total_tests," +
			" sum(c.outcome_tests)::bigint AS outcome_tests, sum(c.successful_tests)::bigint AS successful_tests," +
			" sum(c.flaky_tests)::bigint AS flaky_tests FROM test_counts c GROUP BY c.bucket)")
	} else {
		b.WriteString(",\ntest_aggregate AS (SELECT NULL::timestamptz AS bucket, 0::bigint AS total_tests," +
			" 0::bigint AS outcome_tests, 0::bigint AS successful_tests, 0::bigint AS flaky_tests WHERE FALSE)")
	}
	b.WriteString("\nSELECT r.bucket, r.matched_runs, r.duration_count, r.duration_sum, r.duration_p95," +
		" COALESCE(t.total_tests, 0), COALESCE(t.outcome_tests, 0), COALESCE(t.successful_tests, 0), COALESCE(t.flaky_tests, 0)" +
		" FROM run_aggregate r LEFT JOIN test_aggregate t USING (bucket)")
	return b.String()
}

// calculate runs the aggregation inside tx and returns sufficient statistics for every bucket
// (empty buckets are zero-filled).
func calculate(ctx context.Context, tx *gorm.DB, definition metrics.TypeDefinition, population search.Population, window metrics.Window) (metrics.Result, error) {
	predicate, predicateArgs, err := search.CompilePredicate(population.Query, tx.Name())
	if err != nil {
		return metrics.Result{}, fmt.Errorf("compile population: %w", err)
	}
	args := make([]any, 0, len(predicateArgs)+3)
	args = append(args, window.Resolution, window.Start, window.Cutoff)
	args = append(args, predicateArgs...)
	rows, err := tx.WithContext(ctx).Raw(aggregateSQL(definition, predicate), args...).Rows()
	if err != nil {
		return metrics.Result{}, err
	}
	defer func() { _ = rows.Close() }()

	result := metrics.Result{}
	byStart := map[int64]metrics.Stats{}
	for rows.Next() {
		var bucket time.Time
		var stats metrics.Stats
		var p95 sql.NullFloat64
		if err := rows.Scan(&bucket, &stats.MatchedRuns, &stats.DurationCount, &stats.DurationSumMs, &p95,
			&stats.TotalTests, &stats.OutcomeTests, &stats.SuccessfulTests, &stats.FlakyTests); err != nil {
			return metrics.Result{}, err
		}
		if p95.Valid {
			value := p95.Float64
			stats.DurationP95Ms = &value
		}
		byStart[bucket.UTC().Unix()] = stats
	}
	if err := rows.Err(); err != nil {
		return metrics.Result{}, err
	}
	for _, bucket := range window.Buckets() {
		result.Series = append(result.Series, metrics.BucketStats{Start: bucket.Start, End: bucket.End, Stats: byStart[bucket.Start.Unix()]})
	}
	return result, nil
}

// statementTimeoutSQL formats SET LOCAL statement_timeout for d (milliseconds, at least 1).
func statementTimeoutSQL(d time.Duration) string {
	ms := d.Milliseconds()
	if ms < 1 {
		ms = 1
	}
	return fmt.Sprintf("SET LOCAL statement_timeout = %d", ms)
}

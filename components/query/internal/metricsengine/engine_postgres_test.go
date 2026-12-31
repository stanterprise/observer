package metricsengine

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stanterprise/observer/internal/database"
	"github.com/stanterprise/observer/internal/metrics"
	"github.com/stanterprise/observer/migrations"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"
	"gorm.io/gorm"
)

func startPostgres(t *testing.T) (string, *gorm.DB) {
	t.Helper()
	if os.Getenv("OBSERVER_POSTGRES_TEST") != "1" {
		t.Skip("set OBSERVER_POSTGRES_TEST=1 to run the Metrics Engine PostgreSQL test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	container, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: testcontainers.ContainerRequest{
			Image:        "postgres:16-alpine",
			ExposedPorts: []string{"5432/tcp"},
			Env:          map[string]string{"POSTGRES_DB": "metrics", "POSTGRES_USER": "test", "POSTGRES_PASSWORD": "test"},
			WaitingFor:   wait.ForLog("database system is ready to accept connections").WithOccurrence(2).WithStartupTimeout(time.Minute),
		},
		Started: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := container.Terminate(context.Background()); err != nil {
			t.Error(err)
		}
	})
	host, err := container.Host(ctx)
	if err != nil {
		t.Fatal(err)
	}
	port, err := container.MappedPort(ctx, "5432/tcp")
	if err != nil {
		t.Fatal(err)
	}
	dsn := fmt.Sprintf("postgres://test:test@%s:%s/metrics?sslmode=disable", host, port.Port())
	if err := migrations.Up(dsn); err != nil {
		t.Fatal(err)
	}
	pool, err := database.OpenPostgresWritePool(dsn, database.PostgresPoolConfig{MaxOpenConns: 6, MaxIdleConns: 2}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pool.Close() })
	return dsn, pool.DB
}

func exec(t *testing.T, db *gorm.DB, statement string, args ...any) {
	t.Helper()
	if err := db.Exec(statement, args...).Error; err != nil {
		t.Fatalf("%s: %v", statement, err)
	}
}

func day(d, hour int) time.Time { return time.Date(2025, 1, d, hour, 0, 0, 0, time.UTC) }

// seedRun inserts a run with markers and logical tests. Each test is a list of attempt statuses
// (oldest first); a nil list keeps the stored test status without attempts.
func seedRun(t *testing.T, db *gorm.DB, id, status string, started time.Time, finished *time.Time, markers map[string]string, tests map[string][]string, stored map[string]string) {
	t.Helper()
	exec(t, db, `INSERT INTO runs (id, name, status, started_at, finished_at) VALUES (?, ?, ?, ?, ?)`, id, id, status, started, finished)
	for key, value := range markers {
		exec(t, db, `INSERT INTO run_markers (run_id, key, value) VALUES (?, ?, ?)`, id, key, value)
	}
	exec(t, db, `INSERT INTO suites (id, run_id, external_suite_id, status, created_at, updated_at) VALUES ('suite', ?, 'suite', 'PASSED', now(), now())`, id)
	for testID, attempts := range tests {
		exec(t, db, `INSERT INTO tests (id, run_id, suite_id, status, created_at, updated_at) VALUES (?, ?, 'suite', ?, now(), now())`, testID, id, stored[testID])
		for index, attemptStatus := range attempts {
			at := started.Add(time.Duration(index) * time.Second)
			exec(t, db, `INSERT INTO test_attempts (id, run_id, test_id, attempt_index, status, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?)`,
				fmt.Sprintf("%s-%s-%d", id, testID, index), id, testID, index, attemptStatus, at, at)
		}
	}
}

func ptr(t time.Time) *time.Time { return &t }

func TestEnginePostgresContract(t *testing.T) {
	_, db := startPostgres(t)
	// Run r1 (Jan 1): pass, failed-then-passed (flaky), fail, skipped, interrupted, planned not-run.
	seedRun(t, db, "r1", "FAILED", day(1, 10), ptr(day(1, 10).Add(100*time.Millisecond)), map[string]string{"suite": "contract"},
		map[string][]string{"pass": {"PASSED"}, "flaky": {"FAILED", "PASSED"}, "fail": {"FAILED"}, "skip": {"SKIPPED"}, "intr": {"INTERRUPTED"}, "planned": nil},
		map[string]string{"planned": "NOT_RUN"})
	// Run r2 starts exactly on the Jan 2 boundary and reuses test IDs from r1 as different logical executions.
	seedRun(t, db, "r2", "FAILED", day(2, 0), ptr(day(2, 0)), map[string]string{"suite": "contract"},
		map[string][]string{"pass": {"BROKEN"}, "flaky": {"TIMEDOUT"}}, nil)
	// Run r3 matches through two markers but contributes one duration observation and no tests.
	seedRun(t, db, "r3", "PASSED", day(2, 12), ptr(day(2, 12).Add(300*time.Millisecond)), map[string]string{"suite": "contract", "team": "a"}, nil, nil)
	// Ineligible: active, exactly at the window end, unmatched, and reversed endpoints never count.
	seedRun(t, db, "active", "RUNNING", day(1, 11), nil, map[string]string{"suite": "contract"}, map[string][]string{"x": {"PASSED"}}, nil)
	seedRun(t, db, "at-end", "PASSED", day(3, 0), ptr(day(3, 1)), map[string]string{"suite": "contract"}, map[string][]string{"x": {"FAILED"}}, nil)
	seedRun(t, db, "other", "PASSED", day(1, 12), ptr(day(1, 13)), map[string]string{"suite": "other"}, map[string][]string{"x": {"FAILED"}}, nil)

	exec(t, db, `INSERT INTO projects (id, name) VALUES ('p', 'Project')`)
	exec(t, db, `INSERT INTO saved_filters (id, name, scope, oql, created_at, updated_at) VALUES ('f', 'Contract', 'runs', ?, now(), now())`,
		"SELECT runs WHERE marker.suite = 'contract' OR marker.team = 'a'")
	for _, metricType := range []string{metrics.TypePassRate, metrics.TypeTotalTestCount, metrics.TypeFlakyTestCount, metrics.TypeFlakyTestRate, metrics.TypeRunDurationAvg, metrics.TypeRunDurationP95} {
		exec(t, db, `INSERT INTO metrics (id, project_id, filter_id, type, name) VALUES (?, 'p', 'f', ?, ?)`, metricType, metricType, metricType)
	}

	var offset atomic.Int64
	engine := New(db, Config{RetryAfter: time.Second}, nil, nil)
	engine.now = func() time.Time { return time.Now().UTC().Add(time.Duration(offset.Load())) }
	engine.Start(t.Context())
	t.Cleanup(engine.Close)

	start, end := day(1, 0), day(3, 0)
	request := func(metricType string) metrics.EvaluationRequest {
		return metrics.EvaluationRequest{
			Metric: metrics.MetricSnapshot{ID: metricType, Type: metricType, CalculationRevision: 1},
			Filter: metrics.FilterSnapshot{ID: "f", Scope: "runs", OQL: "SELECT runs WHERE marker.suite = 'contract' OR marker.team = 'a'"},
			Window: metrics.WindowRequest{Start: &start, End: &end, Resolution: metrics.ResolutionDay},
		}
	}
	evaluate := func(metricType string) Outcome {
		t.Helper()
		outcome := engine.Evaluate(t.Context(), request(metricType))
		if outcome.Response == nil {
			t.Fatalf("%s: %d %s %s", metricType, outcome.Status, outcome.ErrorCode, outcome.Error)
		}
		return outcome
	}
	expect := []struct {
		metricType string
		summary    float64
		buckets    []float64
	}{
		{metrics.TypePassRate, 100.0 / 3, []float64{200.0 / 3, 0}},
		{metrics.TypeTotalTestCount, 3.5, []float64{5, 2}},
		{metrics.TypeFlakyTestCount, 0.5, []float64{1, 0}},
		{metrics.TypeFlakyTestRate, 50.0 / 3, []float64{100.0 / 3, 0}},
		{metrics.TypeRunDurationAvg, 125, []float64{100, 150}},
		{metrics.TypeRunDurationP95, 192.5, []float64{100, 285}},
	}
	for _, want := range expect {
		outcome := evaluate(want.metricType)
		response := outcome.Response
		if outcome.Status != http.StatusOK || response.Calculation.State != metrics.CalculationReady || response.Calculation.Freshness != metrics.FreshnessFresh {
			t.Fatalf("%s: status %d calculation %+v", want.metricType, outcome.Status, response.Calculation)
		}
		summary := response.Summary
		if summary == nil || summary.MatchedRunCount != 3 || summary.SampleCount != 2 || summary.Value == nil ||
			math.Abs(*summary.Value-want.summary) > 1e-9 || summary.Numerator != nil || summary.Denominator != nil {
			t.Errorf("%s summary = %+v, want %v (mean of 2 readings over 3 runs)", want.metricType, summary, want.summary)
		}
		if len(response.Series) != len(want.buckets) {
			t.Fatalf("%s series has %d points", want.metricType, len(response.Series))
		}
		for i, value := range want.buckets {
			got := response.Series[i].Value
			if got == nil || math.Abs(*got-value) > 1e-9 {
				t.Errorf("%s bucket %d = %v, want %v", want.metricType, i, got, value)
			}
		}
	}

	// A fresh cached result is served without reading source tables: remove all runs and expect
	// the identical calculation.
	first := evaluate(metrics.TypePassRate).Response
	exec(t, db, `DELETE FROM test_attempts`)
	exec(t, db, `DELETE FROM tests`)
	exec(t, db, `DELETE FROM runs`)
	cached := evaluate(metrics.TypePassRate).Response
	if !cached.Calculation.CalculatedAt.Equal(*first.Calculation.CalculatedAt) || *cached.Summary.Value != *first.Summary.Value {
		t.Fatalf("cache hit recalculated: %+v", cached.Calculation)
	}

	// Threshold edits do not change the raw cache identity; they only regrade.
	a, b, c := 50.0, 30.0, 10.0
	withPolicy := request(metrics.TypePassRate)
	withPolicy.Thresholds = []metrics.ThresholdVersion{{ID: "v1", Sequence: 1, EffectiveFrom: day(1, 0).Add(-time.Hour), Direction: "higher", A: &a, B: &b, C: &c}}
	graded := engine.Evaluate(t.Context(), withPolicy).Response
	if !graded.Calculation.CalculatedAt.Equal(*first.Calculation.CalculatedAt) || graded.Summary.Evaluation.Grade != "B" ||
		graded.Series[0].Evaluation.Grade != "A" || graded.Series[1].Evaluation.Grade != "D" {
		t.Fatalf("graded = %+v / %+v / %+v", graded.Summary.Evaluation, graded.Series[0].Evaluation, graded.Series[1].Evaluation)
	}

	// After the fresh TTL the old value is served as stale while a bounded refresh replaces it.
	offset.Store(int64(61 * time.Minute))
	stale := evaluate(metrics.TypePassRate)
	if stale.Status != http.StatusOK || stale.Response.Calculation.Freshness != metrics.FreshnessStale ||
		stale.Response.Calculation.State != metrics.CalculationRefreshing || *stale.Response.Summary.Value != *first.Summary.Value {
		t.Fatalf("stale = %d %+v", stale.Status, stale.Response.Calculation)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		refreshed := evaluate(metrics.TypePassRate).Response
		if refreshed.Calculation.Freshness == metrics.FreshnessFresh {
			if refreshed.Summary.Status != metrics.ObservationNoData || refreshed.Summary.Value != nil {
				t.Fatalf("refreshed empty population = %+v", refreshed.Summary.Observation)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("stale result was not refreshed")
		}
		time.Sleep(50 * time.Millisecond)
	}

	// Another replica holding the key's calculation lock yields a retryable pending outcome.
	var key string
	if err := db.Raw(`SELECT cache_key FROM metric_results WHERE metric_id = ?`, metrics.TypeTotalTestCount).Scan(&key).Error; err != nil || key == "" {
		t.Fatalf("cache key: %q %v", key, err)
	}
	exec(t, db, `DELETE FROM metric_results WHERE cache_key = ?`, key)
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	conn, err := sqlDB.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.ExecContext(t.Context(), `SELECT pg_advisory_lock(hashtextextended($1, 0))`, key); err != nil {
		t.Fatal(err)
	}
	pending := engine.Evaluate(t.Context(), request(metrics.TypeTotalTestCount))
	if pending.Status != http.StatusAccepted || pending.Response.Calculation.State != metrics.CalculationPending || pending.RetryAfter != time.Second {
		t.Fatalf("contended = %d %+v", pending.Status, pending.Response.Calculation)
	}
	if _, err := conn.ExecContext(t.Context(), `SELECT pg_advisory_unlock(hashtextextended($1, 0))`, key); err != nil {
		t.Fatal(err)
	}
	_ = conn.Close()
	if ready := evaluate(metrics.TypeTotalTestCount); ready.Status != http.StatusOK || ready.Response.Summary.Status != metrics.ObservationNoData {
		t.Fatalf("after unlock = %d %+v", ready.Status, ready.Response.Summary)
	}

	// A Metric deleted while calculating still answers but leaves no orphaned cache entry.
	exec(t, db, `DELETE FROM metrics WHERE id = ?`, metrics.TypeFlakyTestCount)
	if gone := evaluate(metrics.TypeFlakyTestCount); gone.Status != http.StatusOK {
		t.Fatalf("deleted metric = %d", gone.Status)
	}
	assertCount(t, db, `SELECT count(*) FROM metric_results WHERE metric_id = ?`, 0, metrics.TypeFlakyTestCount)

	// A LIMIT Filter is an invalid population, not a sample.
	limited := request(metrics.TypePassRate)
	limited.Filter.OQL = "SELECT runs WHERE marker.suite = 'contract' LIMIT 5"
	if invalid := engine.Evaluate(t.Context(), limited); invalid.Status != http.StatusConflict || invalid.ErrorCode != "invalid_metric_filter" {
		t.Fatalf("limited = %d %s", invalid.Status, invalid.ErrorCode)
	}
}

// TestRunStatsPostgres proves settled canonical run_stats counters replace per-test status
// derivation, and that runs without them or computed for an older finalization fall back to the
// canonical test status.
func TestRunStatsPostgres(t *testing.T) {
	_, db := startPostgres(t)
	tests := map[string][]string{"pass": {"PASSED"}, "fail": {"FAILED"}, "busy": {"RUNNING"}}
	seedRun(t, db, "settled", "PASSED", day(1, 10), ptr(day(1, 11)), map[string]string{"suite": "s"}, tests, nil)
	seedRun(t, db, "refinalized", "PASSED", day(2, 10), ptr(day(2, 11)), map[string]string{"suite": "s"}, tests, nil)
	seedRun(t, db, "pending", "PASSED", day(3, 10), ptr(day(3, 11)), map[string]string{"suite": "s"}, tests, nil)
	// Counters deliberately differ from the tests so the source of each bucket is observable.
	stats := `INSERT INTO run_stats (run_id, name, total, updated_at, canonical_executed, canonical_passed, canonical_flaky,
		canonical_failed, canonical_broken, canonical_timedout, canonical_finished_at) VALUES (?, ?, 10, now(), 10, 3, 1, 2, 0, 0, ?)`
	exec(t, db, stats, "settled", "settled", day(1, 11))
	exec(t, db, stats, "refinalized", "refinalized", day(2, 11).Add(-time.Second))
	exec(t, db, `INSERT INTO run_stats (run_id, name, total, passed, updated_at) VALUES ('pending', 'pending', 10, 10, now())`)
	exec(t, db, `INSERT INTO projects (id, name) VALUES ('p', 'Project')`)
	exec(t, db, `INSERT INTO saved_filters (id, name, scope, oql, created_at, updated_at) VALUES ('f', 'S', 'runs', ?, now(), now())`, "SELECT runs WHERE marker.suite = 's'")

	engine := New(db, Config{RetryAfter: time.Second}, nil, nil)
	start, end := day(1, 0), day(4, 0)
	for metricType, want := range map[string][]float64{
		metrics.TypeTotalTestCount: {10, 2, 2},
		metrics.TypePassRate:       {4 * 100.0 / 6, 50, 50},
	} {
		exec(t, db, `INSERT INTO metrics (id, project_id, filter_id, type, name) VALUES (?, 'p', 'f', ?, ?)`, metricType, metricType, metricType)
		outcome := engine.Evaluate(t.Context(), metrics.EvaluationRequest{
			Metric: metrics.MetricSnapshot{ID: metricType, Type: metricType, CalculationRevision: 1},
			Filter: metrics.FilterSnapshot{ID: "f", Scope: "runs", OQL: "SELECT runs WHERE marker.suite = 's'"},
			Window: metrics.WindowRequest{Start: &start, End: &end, Resolution: metrics.ResolutionDay},
		})
		if outcome.Response == nil || len(outcome.Response.Series) != len(want) {
			t.Fatalf("%s: %+v", metricType, outcome)
		}
		for i, value := range want {
			if got := outcome.Response.Series[i].Value; got == nil || math.Abs(*got-value) > 1e-9 {
				t.Errorf("%s bucket %d = %v, want %v", metricType, i, got, value)
			}
		}
	}
}

// TestRollingReusePostgres proves a rolling preset reuses the latest result across anchor slots,
// reporting it stale, and refreshes the current anchor in the background only once it is due.
func TestRollingReusePostgres(t *testing.T) {
	_, db := startPostgres(t)
	base := metrics.AnchorAt(time.Now()).Add(time.Minute)
	seedRun(t, db, "r1", "PASSED", base.Add(-2*time.Hour), ptr(base.Add(-time.Hour)), map[string]string{"suite": "s"},
		map[string][]string{"pass": {"PASSED"}}, nil)
	exec(t, db, `INSERT INTO projects (id, name) VALUES ('p', 'Project')`)
	exec(t, db, `INSERT INTO saved_filters (id, name, scope, oql, created_at, updated_at) VALUES ('f', 'S', 'runs', ?, now(), now())`, "SELECT runs WHERE marker.suite = 's'")
	exec(t, db, `INSERT INTO metrics (id, project_id, filter_id, type, name) VALUES ('m', 'p', 'f', 'total_test_count', 'Total')`)

	var offset atomic.Int64
	engine := New(db, Config{RetryAfter: time.Second}, nil, nil)
	engine.now = func() time.Time { return base.Add(time.Duration(offset.Load())) }
	engine.Start(t.Context())
	t.Cleanup(engine.Close)
	evaluate := func() *metrics.EvaluationResponse {
		t.Helper()
		outcome := engine.Evaluate(t.Context(), metrics.EvaluationRequest{
			Metric: metrics.MetricSnapshot{ID: "m", Type: metrics.TypeTotalTestCount, CalculationRevision: 1},
			Filter: metrics.FilterSnapshot{ID: "f", Scope: "runs", OQL: "SELECT runs WHERE marker.suite = 's'"},
			Window: metrics.WindowRequest{Preset: "24h"},
		})
		if outcome.Status != http.StatusOK || outcome.Response == nil || outcome.Response.Summary == nil {
			t.Fatalf("evaluate: %+v", outcome)
		}
		return outcome.Response
	}

	first := evaluate()
	firstAnchor := metrics.AnchorAt(base)
	if !first.Window.Anchor.Equal(firstAnchor) || first.Calculation.Freshness != metrics.FreshnessFresh {
		t.Fatalf("first = %+v %+v", first.Window, first.Calculation)
	}
	// A later anchor slot serves the earlier result as stale without recalculating before it is due,
	// so a new run is not visible yet.
	seedRun(t, db, "r2", "PASSED", base.Add(-30*time.Minute), ptr(base.Add(5*time.Minute)), map[string]string{"suite": "s"},
		map[string][]string{"pass": {"PASSED"}}, nil)
	offset.Store(int64(10 * time.Minute))
	reused := evaluate()
	if !reused.Calculation.CalculatedAt.Equal(*first.Calculation.CalculatedAt) || !reused.Window.Anchor.Equal(firstAnchor) ||
		reused.Calculation.Freshness != metrics.FreshnessStale || reused.Calculation.State != metrics.CalculationReady ||
		*reused.Summary.Value != 1 {
		t.Fatalf("reused = %+v %+v %+v", reused.Window, reused.Calculation, reused.Summary)
	}
	time.Sleep(200 * time.Millisecond)
	assertCount(t, db, `SELECT count(*) FROM metric_results`, 1)

	offset.Store(int64(61 * time.Minute))
	stale := evaluate()
	if !stale.Window.Anchor.Equal(firstAnchor) || stale.Calculation.Freshness != metrics.FreshnessStale ||
		stale.Calculation.State != metrics.CalculationRefreshing {
		t.Fatalf("stale = %+v %+v", stale.Window, stale.Calculation)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		refreshed := evaluate()
		if refreshed.Window.Anchor.Equal(metrics.AnchorAt(base.Add(61 * time.Minute))) {
			if refreshed.Calculation.Freshness != metrics.FreshnessFresh || refreshed.Summary.Value == nil || *refreshed.Summary.Value != 1 ||
				refreshed.Summary.MatchedRunCount != 2 {
				t.Fatalf("refreshed = %+v %+v", refreshed.Calculation, refreshed.Summary)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("stale rolling result was not refreshed")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func assertCount(t *testing.T, db *gorm.DB, query string, want int64, args ...any) {
	t.Helper()
	var got int64
	if err := db.Raw(query, args...).Scan(&got).Error; err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatalf("%s = %d, want %d", query, got, want)
	}
}

func TestCleanupPostgres(t *testing.T) {
	_, db := startPostgres(t)
	exec(t, db, `INSERT INTO projects (id, name) VALUES ('p', 'Project')`)
	exec(t, db, `INSERT INTO saved_filters (id, name, scope, oql, created_at, updated_at) VALUES ('f', 'All', 'runs', 'SELECT runs', now(), now())`)
	exec(t, db, `INSERT INTO metrics (id, project_id, filter_id, type, name) VALUES ('m1', 'p', 'f', 'pass_rate', 'one'), ('m2', 'p', 'f', 'pass_rate', 'two')`)
	now := time.Date(2025, 6, 1, 0, 0, 0, 0, time.UTC)
	insert := func(key, metric string, usable time.Time, accessed time.Time) {
		exec(t, db, `INSERT INTO metric_results (cache_key, metric_id, identity, payload, calculated_at, fresh_until, usable_until, last_accessed_at)
			VALUES (?, ?, '{}', '{}', ?, ?, ?, ?)`, key, metric, accessed, accessed, usable, accessed)
	}
	insert("expired", "m1", now.Add(-time.Second), now.Add(-time.Hour))
	for i := range 4 {
		insert(fmt.Sprintf("m1-%d", i), "m1", now.Add(time.Hour), now.Add(-time.Duration(i)*time.Minute))
	}
	insert("m2-0", "m2", now.Add(time.Hour), now.Add(-time.Hour))
	insert("m2-1", "m2", now.Add(time.Hour), now.Add(-2*time.Hour))

	deleted, err := cleanup(t.Context(), db, now, 100, 3, 4)
	if err != nil {
		t.Fatal(err)
	}
	// expired, then m1-3 over the per-metric cap, then the least recently accessed (m2-1) over the global cap.
	if deleted != 3 {
		t.Fatalf("deleted %d rows", deleted)
	}
	var remaining []string
	if err := db.Raw(`SELECT cache_key FROM metric_results ORDER BY cache_key`).Scan(&remaining).Error; err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(remaining) != "[m1-0 m1-1 m1-2 m2-0]" {
		t.Fatalf("remaining = %v", remaining)
	}
}

// TestRestrictedRolePostgres proves the documented least-privilege grants are sufficient for
// calculation, caching and cleanup, and that the role cannot mutate operational data.
func TestRestrictedRolePostgres(t *testing.T) {
	dsn, db := startPostgres(t)
	exec(t, db, `CREATE ROLE observer_metrics LOGIN PASSWORD 'metrics'`)
	exec(t, db, `GRANT USAGE ON SCHEMA public TO observer_metrics`)
	exec(t, db, `GRANT SELECT ON runs, run_markers, tests, test_attempts, run_stats TO observer_metrics`)
	exec(t, db, `GRANT SELECT, INSERT, UPDATE, DELETE ON metric_results TO observer_metrics`)

	seedRun(t, db, "r1", "PASSED", day(1, 10), ptr(day(1, 11)), map[string]string{"suite": "a"},
		map[string][]string{"pass": {"PASSED"}, "fail": {"FAILED"}}, nil)
	exec(t, db, `INSERT INTO projects (id, name) VALUES ('p', 'Project')`)
	exec(t, db, `INSERT INTO saved_filters (id, name, scope, oql, created_at, updated_at) VALUES ('f', 'A', 'runs', ?, now(), now())`, "SELECT runs WHERE marker.suite = 'a'")
	exec(t, db, `INSERT INTO metrics (id, project_id, filter_id, type, name) VALUES ('m', 'p', 'f', 'pass_rate', 'Pass rate')`)

	restricted, err := database.OpenPostgresWritePool(strings.Replace(dsn, "test:test@", "observer_metrics:metrics@", 1),
		database.PostgresPoolConfig{MaxOpenConns: 2, MaxIdleConns: 1}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = restricted.Close() })

	engine := New(restricted.DB, Config{RetryAfter: time.Second}, nil, nil)
	engine.Start(t.Context())
	t.Cleanup(engine.Close)
	start, end := day(1, 0), day(2, 0)
	outcome := engine.Evaluate(t.Context(), metrics.EvaluationRequest{
		Metric: metrics.MetricSnapshot{ID: "m", Type: metrics.TypePassRate, CalculationRevision: 1},
		Filter: metrics.FilterSnapshot{ID: "f", Scope: "runs", OQL: "SELECT runs WHERE marker.suite = 'a'"},
		Window: metrics.WindowRequest{Start: &start, End: &end, Resolution: metrics.ResolutionDay},
	})
	if outcome.Response == nil || outcome.Response.Summary == nil || outcome.Response.Summary.Value == nil || *outcome.Response.Summary.Value != 50 {
		t.Fatalf("evaluation through restricted role: %+v", outcome)
	}
	var cached int64
	if err := db.Raw(`SELECT count(*) FROM metric_results`).Scan(&cached).Error; err != nil || cached != 1 {
		t.Fatalf("cached rows = %d, %v", cached, err)
	}
	if _, err := cleanup(t.Context(), restricted.DB, time.Now(), 100, 50, 1000); err != nil {
		t.Fatalf("cleanup through restricted role: %v", err)
	}
	if err := restricted.DB.Exec(`UPDATE runs SET name = 'changed'`).Error; err == nil {
		t.Fatal("restricted role must not mutate runs")
	}
}

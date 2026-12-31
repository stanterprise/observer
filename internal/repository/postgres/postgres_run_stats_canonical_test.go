package postgres

import (
	"context"
	"fmt"
	"testing"
	"time"

	m "github.com/stanterprise/observer/internal/models"
	"github.com/stanterprise/proto-go/testsystem/v1/common"
)

// canonicalCounters renders the canonical counters of a run_stats row.
func canonicalCounters(s *m.RunStat) string {
	v := func(p *int32) string {
		if p == nil {
			return "nil"
		}
		return fmt.Sprint(*p)
	}
	return fmt.Sprintf("executed=%s passed=%s flaky=%s failed=%s broken=%s timedout=%s", v(s.CanonicalExecuted), v(s.CanonicalPassed),
		v(s.CanonicalFlaky), v(s.CanonicalFailed), v(s.CanonicalBroken), v(s.CanonicalTimedOut))
}

// TestRunStatsCanonicalCountsPostgres proves the recompute stores the counts of the canonical
// read-path status of every test (CanonicalTestStatusSQL) for a sharded run with retries, planned
// tests that never ran, and a test re-run in a second execution whose canonical execution differs
// from the one that wrote tests.status last, and that they are tied to the run's finalization.
func TestRunStatsCanonicalCountsPostgres(t *testing.T) {
	fx := newPostgresFixture(t)
	ctx := context.Background()
	const runID = "run-canonical-stats"
	shards := []string{"shard-1", "shard-2", "shard-3"}
	statuses := []common.TestStatus{common.TestStatus_PASSED, common.TestStatus_FAILED, common.TestStatus_BROKEN, common.TestStatus_TIMEDOUT, common.TestStatus_SKIPPED}
	for _, shard := range shards {
		l := newLifecycle(runID)
		l.executionID = shard
		l.testID = "planned-" + shard
		applyEvents(t, fx.repo, l.runStart())
	}
	for i := range 30 {
		l := newLifecycle(runID)
		l.executionID = shards[i%len(shards)]
		l.testID = fmt.Sprintf("test-%02d", i)
		evs := []pgEvent{l.testBegin(0)}
		if i%4 == 0 {
			// Failed first attempt, passing retry: FLAKY.
			evs = append(evs, l.testEnd(common.TestStatus_FAILED, 0), l.testBegin(1), l.testEnd(common.TestStatus_PASSED, 1))
		} else {
			evs = append(evs, l.testEnd(statuses[i%len(statuses)], 0))
		}
		applyEvents(t, fx.repo, evs...)
	}
	// test-rerun fails in shard-1 and passes when re-run in shard-2; shard-1's attempt is then
	// stamped as the latest activity, so the canonical execution is not the last writer.
	rerun := newLifecycle(runID)
	rerun.testID = "test-rerun"
	rerun.executionID = "shard-1"
	applyEvents(t, fx.repo, rerun.testBegin(0), rerun.testEnd(common.TestStatus_FAILED, 0))
	rerun.executionID = "shard-2"
	applyEvents(t, fx.repo, rerun.testBegin(0), rerun.testEnd(common.TestStatus_PASSED, 0))
	if err := fx.db.Exec(`UPDATE test_attempts SET updated_at = ? WHERE run_id = ? AND test_id = 'test-rerun' AND execution_id = 'shard-1'`,
		time.Now().Add(time.Hour), runID).Error; err != nil {
		t.Fatal(err)
	}
	for _, shard := range shards {
		l := newLifecycle(runID)
		l.executionID = shard
		applyEvents(t, fx.repo, l.runEnd(common.TestStatus_FAILED))
	}
	if err := fx.repo.RecomputeRunStats(ctx, runID); err != nil {
		t.Fatal(err)
	}

	var stored m.RunStat
	if err := fx.db.Where("run_id = ?", runID).First(&stored).Error; err != nil {
		t.Fatal(err)
	}
	var want struct{ Executed, Passed, Flaky, Failed, Broken, Timedout int32 }
	if err := fx.db.Raw(`SELECT count(*) FILTER (WHERE s NOT IN ('NOT_RUN', 'RUNNING', '')) AS executed,
		count(*) FILTER (WHERE s = 'PASSED') AS passed, count(*) FILTER (WHERE s = 'FLAKY') AS flaky,
		count(*) FILTER (WHERE s = 'FAILED') AS failed, count(*) FILTER (WHERE s = 'BROKEN') AS broken,
		count(*) FILTER (WHERE s = 'TIMEDOUT') AS timedout
		FROM (SELECT `+CanonicalTestStatusSQL("t")+` AS s FROM tests t WHERE t.run_id = ?) c`, runID).Scan(&want).Error; err != nil {
		t.Fatal(err)
	}
	wantCounters := canonicalCounters(&m.RunStat{CanonicalExecuted: &want.Executed, CanonicalPassed: &want.Passed, CanonicalFlaky: &want.Flaky,
		CanonicalFailed: &want.Failed, CanonicalBroken: &want.Broken, CanonicalTimedOut: &want.Timedout})
	if got := canonicalCounters(&stored); got != wantCounters {
		t.Fatalf("canonical counters = %s, want %s", got, wantCounters)
	}
	// The canonical counts must differ from tests.status for test-rerun, or the case proves nothing.
	if stored.Passed == *stored.CanonicalPassed || want.Executed != 31 || stored.NotRun != 3 {
		t.Fatalf("fixture lost its shape: %s, %s", statsCounters(&stored), wantCounters)
	}

	var finishedAt time.Time
	if err := fx.db.Raw(`SELECT finished_at FROM runs WHERE id = ?`, runID).Scan(&finishedAt).Error; err != nil {
		t.Fatal(err)
	}
	if stored.CanonicalFinishedAt == nil || !stored.CanonicalFinishedAt.Equal(finishedAt) {
		t.Fatalf("canonical_finished_at = %v, want %v", stored.CanonicalFinishedAt, finishedAt)
	}

	if err := fx.db.Exec(`UPDATE run_stats SET canonical_executed = NULL`).Error; err != nil {
		t.Fatal(err)
	}
	pending, err := fx.repo.PendingCanonicalRunStats(ctx, "", 10)
	if err != nil || len(pending) != 1 || pending[0] != runID {
		t.Fatalf("pending = %v, %v", pending, err)
	}
	if pending, err := fx.repo.PendingCanonicalRunStats(ctx, runID, 10); err != nil || len(pending) != 0 {
		t.Fatalf("pending after %s = %v, %v", runID, pending, err)
	}
	if err := fx.repo.RecomputeRunStats(ctx, runID); err != nil {
		t.Fatal(err)
	}
	if pending, err := fx.repo.PendingCanonicalRunStats(ctx, "", 10); err != nil || len(pending) != 0 {
		t.Fatalf("pending after recompute = %v, %v", pending, err)
	}
}

package postgres

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stanterprise/observer/internal/markers"
	m "github.com/stanterprise/observer/internal/models"
	"github.com/stanterprise/proto-go/testsystem/v1/common"
	"github.com/stanterprise/proto-go/testsystem/v1/events"
	"gorm.io/gorm"
)

// Tests of the run-level writers (run.start, run.end) under the merge rules of postgres_merge.go:
// they must work in any order relative to the per-event writers, and a redelivery must not move a
// run backwards.

func loadRunExecutions(t testing.TB, fx *pgFixture, runID string) []m.RunExecution {
	t.Helper()
	var executions []m.RunExecution
	if err := fx.db.Where("run_id = ?", runID).Order("id").Find(&executions).Error; err != nil {
		t.Fatalf("load executions of %s: %v", runID, err)
	}
	return executions
}

func loadRun(t testing.TB, fx *pgFixture, runID string) m.TestRun {
	t.Helper()
	var run m.TestRun
	if err := fx.db.Where("id = ?", runID).First(&run).Error; err != nil {
		t.Fatalf("load run %s: %v", runID, err)
	}
	return run
}

// runStartWith is run.start of the lifecycle's run with the given metadata and no suites.
func runStartWith(l lifecycle, name string, metadata map[string]string) pgEvent {
	return pgEvent{"run.start+metadata", func(ctx context.Context, repo *PostgresRepository) error {
		return repo.HandleRunStart(ctx, &events.ReportRunStartEventRequest{RunId: l.runID, Name: name, ExecutionId: l.executionID, Metadata: metadata})
	}}
}

// TestRunEndBeforeRunStart: run.end may be applied before the run exists (or before run.start). It
// creates a placeholder run and finalises the execution; run.start, whenever it arrives, enriches the
// run and cannot reopen the finished execution.
func TestRunEndBeforeRunStart(t *testing.T) {
	fx := newPostgresFixture(t)
	l := newLifecycle("run-end-first")

	applyEvents(t, fx.repo, l.runEnd(common.TestStatus_PASSED))

	run := loadRun(t, fx, l.runID)
	if run.Status != "PASSED" || run.Name != "" {
		t.Errorf("run after run.end alone = %q/%q, want PASSED with no name yet", run.Status, run.Name)
	}
	executions := loadRunExecutions(t, fx, l.runID)
	if len(executions) != 1 || executions[0].ID != l.executionID || executions[0].Status != "PASSED" || executions[0].EndTime == nil {
		t.Fatalf("executions after run.end alone = %+v, want one finished PASSED execution", executions)
	}
	if got := storedStatsCounters(t, fx.db, l.runID); got != "total=0 passed=0 failed=0 flaky=0 skipped=0 broken=0 timedout=0 interrupted=0 unknown=0 not_run=0 running=0" {
		t.Errorf("stats after run.end alone: %s", got)
	}
	var stats m.RunStat
	if err := fx.db.Where("run_id = ?", l.runID).First(&stats).Error; err != nil || stats.Name != l.runID {
		t.Errorf("stats name before run.start = %q (%v), want the run id", stats.Name, err)
	}

	// Redelivered run.end: still one finished execution and the same run. (The end time is the
	// processing time of the last delivery, the event carries none, so it is not compared here.)
	applyEvents(t, fx.repo, l.runEnd(common.TestStatus_PASSED))
	executions = loadRunExecutions(t, fx, l.runID)
	if len(executions) != 1 || executions[0].Status != "PASSED" || executions[0].EndTime == nil {
		t.Fatalf("executions after a redelivered run.end = %+v, want one finished PASSED execution", executions)
	}
	if run = loadRun(t, fx, l.runID); run.Status != "PASSED" {
		t.Errorf("run after a redelivered run.end = %q, want PASSED", run.Status)
	}
	endedAt := *executions[0].EndTime

	// run.start arrives late: it names the run (and its stats) but cannot reopen it or touch its end.
	applyEvents(t, fx.repo, l.runStart(), l.runStart())
	run = loadRun(t, fx, l.runID)
	if run.Status != "PASSED" || run.Name != "ordered run" {
		t.Errorf("run after the late run.start = %q/%q, want PASSED/ordered run", run.Status, run.Name)
	}
	executions = loadRunExecutions(t, fx, l.runID)
	if len(executions) != 1 || executions[0].Status != "PASSED" || executions[0].EndTime == nil || !executions[0].EndTime.Equal(endedAt) {
		t.Errorf("executions after the late run.start = %+v, want the finished execution unchanged (ended %s)", executions, endedAt)
	}
	if err := fx.db.Where("run_id = ?", l.runID).First(&stats).Error; err != nil || stats.Name != "ordered run" || stats.Total != 1 || stats.NotRun != 1 {
		t.Errorf("stats after the late run.start = %q total=%d not_run=%d (%v), want the run's name and the planned test", stats.Name, stats.Total, stats.NotRun, err)
	}
}

// TestRunStartRedeliveredAfterRunEndKeepsTheFinalState replays run.start and run.end after the run
// finished: the run, its execution and its stats keep what the first pass produced.
func TestRunStartRedeliveredAfterRunEndKeepsTheFinalState(t *testing.T) {
	fx := newPostgresFixture(t)

	script := func(l lifecycle) []pgEvent {
		return []pgEvent{
			l.runStart(), l.suiteBegin(), l.testBegin(0), l.testEnd(common.TestStatus_FAILED, 0, oneStep("a")),
			l.suiteEnd(common.TestStatus_FAILED), l.runEnd(common.TestStatus_FAILED),
		}
	}
	reference := newLifecycle("run-final-reference")
	applyEvents(t, fx.repo, script(reference)...)
	want := loadRunState(t, fx.db, reference.runID)
	wantExecutions := loadRunExecutions(t, fx, reference.runID)
	if len(wantExecutions) != 1 || wantExecutions[0].Status != "FAILED" || wantExecutions[0].EndTime == nil {
		t.Fatalf("the clean pass left %+v, want one finished FAILED execution", wantExecutions)
	}

	l := newLifecycle("run-final-replayed")
	applyEvents(t, fx.repo, script(l)...)
	applyEvents(t, fx.repo, l.runStart(), l.runStart(), l.runEnd(common.TestStatus_FAILED), l.runStart())
	if got := loadRunState(t, fx.db, l.runID); got != want {
		t.Errorf("replaying run.start and run.end changed the final state\n--- got ---\n%s--- want ---\n%s", got, want)
	}
	executions := loadRunExecutions(t, fx, l.runID)
	if len(executions) != 1 || executions[0].Status != "FAILED" || executions[0].EndTime == nil {
		t.Errorf("executions after the replay = %+v, want one finished FAILED execution", executions)
	}
	if run := loadRun(t, fx, l.runID); run.Status != "FAILED" {
		t.Errorf("run status after the replay = %s, want FAILED", run.Status)
	}
}

// TestRunStartAfterTestEventsInitialisesMarkers: a test event that arrives before run.start creates
// the run as a placeholder; the run.start that follows is the run's first real creation, so its
// markers are initialised exactly as if it had come first, once: a redelivery adds nothing and does
// not bring back a marker that was removed in the meantime.
func TestRunStartAfterTestEventsInitialisesMarkers(t *testing.T) {
	fx := newPostgresFixture(t)
	ctx := context.Background()
	metadata := map[string]string{"MARKER": "smoke,build=00123", "other": "kept"}
	want := []markers.Marker{{Key: "build", Value: "00123"}, {Key: "smoke", Value: ""}}

	markersOf := func(runID string) []markers.Marker {
		t.Helper()
		run, err := fx.repo.GetRun(ctx, runID, false)
		if err != nil {
			t.Fatalf("get run %s: %v", runID, err)
		}
		return run.Markers
	}

	inOrder := newLifecycle("run-markers-in-order")
	applyEvents(t, fx.repo, runStartWith(inOrder, "marked", metadata), inOrder.testBegin(0))
	if got := markersOf(inOrder.runID); !reflect.DeepEqual(got, want) {
		t.Fatalf("markers when run.start comes first = %#v, want %#v", got, want)
	}

	late := newLifecycle("run-markers-late")
	applyEvents(t, fx.repo, late.testBegin(0))
	if got := markersOf(late.runID); len(got) != 0 {
		t.Fatalf("markers of a run placeholder = %#v, want none", got)
	}
	applyEvents(t, fx.repo, runStartWith(late, "marked", metadata))
	if got := markersOf(late.runID); !reflect.DeepEqual(got, want) {
		t.Fatalf("markers when run.start comes after a test event = %#v, want %#v", got, want)
	}
	if run := loadRun(t, fx, late.runID); run.Name != "marked" || run.Status != "RUNNING" {
		t.Errorf("run after the late run.start = %q/%q, want marked/RUNNING", run.Name, run.Status)
	}

	// Redelivery adds nothing, and a marker the user removed stays removed.
	applyEvents(t, fx.repo, runStartWith(late, "marked", metadata))
	if got := markersOf(late.runID); !reflect.DeepEqual(got, want) {
		t.Errorf("markers after a redelivered run.start = %#v, want %#v", got, want)
	}
	if _, err := fx.repo.MutateRunsMarker(ctx, []string{late.runID}, markers.Marker{Key: "smoke"}, false); err != nil {
		t.Fatalf("remove marker: %v", err)
	}
	applyEvents(t, fx.repo, runStartWith(late, "marked", metadata))
	if got, wantAfterRemoval := markersOf(late.runID), want[:1]; !reflect.DeepEqual(got, wantAfterRemoval) {
		t.Errorf("markers after removing one and redelivering run.start = %#v, want %#v", got, wantAfterRemoval)
	}
}

// TestRunLevelEventsRefreshTheStats: run.start and run.end recompute the run's stats from the tests
// rows in their own transaction, whatever the tests did before.
func TestRunLevelEventsRefreshTheStats(t *testing.T) {
	fx := newPostgresFixture(t)

	check := func(step string, l lifecycle, wantPrefix string) {
		t.Helper()
		stored, derived := storedStatsCounters(t, fx.db, l.runID), derivedStatsCounters(t, fx.db, l.runID)
		if stored != derived {
			t.Errorf("%s: run_stats %s differs from the tests rows %s", step, stored, derived)
		}
		if len(stored) < len(wantPrefix) || stored[:len(wantPrefix)] != wantPrefix {
			t.Errorf("%s: run_stats = %s, want it to start with %q", step, stored, wantPrefix)
		}
	}

	l := newLifecycle("run-level-stats")
	// A test event that came first and did not recompute (a test.begin) leaves stale numbers; run.start fixes them.
	applyEvents(t, fx.repo, l.testBegin(0), l.runStart())
	check("run.start after test.begin", l, "total=1 passed=0 failed=0 flaky=0 skipped=0 broken=0 timedout=0 interrupted=0 unknown=0 not_run=0 running=1")

	applyEvents(t, fx.repo, pgEvent{"test.end without the bridge", func(ctx context.Context, repo *PostgresRepository) error {
		return finalizeOnly(ctx, repo, l, common.TestStatus_PASSED, 0)
	}})
	if stored, derived := storedStatsCounters(t, fx.db, l.runID), derivedStatsCounters(t, fx.db, l.runID); stored == derived {
		t.Fatalf("setup: the stats were expected to be stale before run.end, both are %s", stored)
	}
	applyEvents(t, fx.repo, l.runEnd(common.TestStatus_PASSED))
	check("run.end", l, "total=1 passed=1 failed=0 flaky=0 skipped=0 broken=0 timedout=0 interrupted=0 unknown=0 not_run=0 running=0")

	applyEvents(t, fx.repo, l.runStart(), l.runEnd(common.TestStatus_PASSED))
	check("redelivered run.start and run.end", l, "total=1 passed=1 ")
}

// TestMergeRunsNeverDowngrades covers the run row merge of run.start: forward-only status,
// non-empty name overrides, earliest start, latest end, longest duration.
func TestMergeRunsNeverDowngrades(t *testing.T) {
	t0 := time.Date(2024, 5, 1, 10, 0, 0, 0, time.UTC)
	at := func(d time.Duration) *time.Time { v := t0.Add(d); return &v }
	dur := func(d time.Duration) *int64 { v := d.Nanoseconds(); return &v }

	stored := m.TestRun{
		ID: "r", Name: "stored name", Status: "PASSED",
		StartTime: at(time.Minute), EndTime: at(5 * time.Minute), Duration: dur(4 * time.Minute),
		Metadata: map[string]interface{}{"keep": "yes", "shared": "old"},
	}

	cases := []struct {
		name     string
		stored   m.TestRun
		incoming m.TestRun
		check    func(t *testing.T, merged m.TestRun)
	}{
		{
			name: "a redelivered run.start does not reopen a finished run", stored: stored, incoming: m.TestRun{ID: "r", Status: "RUNNING"},
			check: func(t *testing.T, merged m.TestRun) {
				if merged.Status != "PASSED" {
					t.Errorf("status = %s, want PASSED", merged.Status)
				}
			},
		},
		{
			name: "the placeholder status is replaced by a real one", stored: m.TestRun{ID: "r", Status: runPlaceholderStatus}, incoming: m.TestRun{ID: "r", Status: "RUNNING"},
			check: func(t *testing.T, merged m.TestRun) {
				if merged.Status != "RUNNING" {
					t.Errorf("status = %s, want RUNNING", merged.Status)
				}
			},
		},
		{
			name: "an empty incoming status keeps the stored one", stored: stored, incoming: m.TestRun{ID: "r"},
			check: func(t *testing.T, merged m.TestRun) {
				if merged.Status != "PASSED" || merged.Name != "stored name" {
					t.Errorf("status/name = %s/%q, want PASSED/stored name", merged.Status, merged.Name)
				}
			},
		},
		{
			name: "a non-empty name overrides", stored: stored, incoming: m.TestRun{ID: "r", Name: "new name"},
			check: func(t *testing.T, merged m.TestRun) {
				if merged.Name != "new name" {
					t.Errorf("name = %q, want new name", merged.Name)
				}
			},
		},
		{
			name: "start moves earlier, end moves later, duration grows", stored: stored,
			incoming: m.TestRun{ID: "r", StartTime: at(0), EndTime: at(9 * time.Minute), Duration: dur(9 * time.Minute)},
			check: func(t *testing.T, merged m.TestRun) {
				if !merged.StartTime.Equal(*at(0)) || !merged.EndTime.Equal(*at(9 * time.Minute)) || *merged.Duration != (9*time.Minute).Nanoseconds() {
					t.Errorf("times = %s..%s duration %d", fmtTime(merged.StartTime), fmtTime(merged.EndTime), *merged.Duration)
				}
			},
		},
		{
			name: "start never moves later, end never earlier, duration never shrinks", stored: stored,
			incoming: m.TestRun{ID: "r", StartTime: at(2 * time.Minute), EndTime: at(3 * time.Minute), Duration: dur(time.Minute)},
			check: func(t *testing.T, merged m.TestRun) {
				if !merged.StartTime.Equal(*at(time.Minute)) || !merged.EndTime.Equal(*at(5 * time.Minute)) || *merged.Duration != (4*time.Minute).Nanoseconds() {
					t.Errorf("times = %s..%s duration %d", fmtTime(merged.StartTime), fmtTime(merged.EndTime), *merged.Duration)
				}
			},
		},
		{
			name: "metadata is merged, incoming keys win", stored: stored, incoming: m.TestRun{ID: "r", Metadata: map[string]interface{}{"shared": "new", "added": "x"}},
			check: func(t *testing.T, merged m.TestRun) {
				want := map[string]interface{}{"keep": "yes", "shared": "new", "added": "x"}
				if !reflect.DeepEqual(merged.Metadata, want) {
					t.Errorf("metadata = %v, want %v", merged.Metadata, want)
				}
				if stored.Metadata["shared"] != "old" || len(stored.Metadata) != 2 {
					t.Errorf("the stored run's metadata map was modified: %v", stored.Metadata)
				}
			},
		},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			tc.check(t, mergeRuns(tc.stored, tc.incoming))
		})
	}
}

// TestLockOrCreateRun: the helper of run.end. It creates a missing run as a placeholder, leaves an
// existing run alone, and leaves the transaction holding the run row's FOR NO KEY UPDATE lock either
// way (a concurrent run-level writer or marker mutation waits), without blocking the KEY SHARE locks
// of the children that are inserted concurrently.
func TestLockOrCreateRun(t *testing.T) {
	fx := newPostgresFixture(t)
	ctx := context.Background()

	t.Run("creates a missing run as a placeholder", func(t *testing.T) {
		const runID = "run-lock-create"
		if err := fx.db.Transaction(func(tx *gorm.DB) error { return lockOrCreateRun(tx, runID, time.Now()) }); err != nil {
			t.Fatalf("lockOrCreateRun: %v", err)
		}
		if run := loadRun(t, fx, runID); run.Status != runPlaceholderStatus || run.Name != "" {
			t.Errorf("run = %q/%q, want the %s placeholder", run.Status, run.Name, runPlaceholderStatus)
		}
	})

	t.Run("leaves an existing run alone and keeps its row lock until the transaction ends", func(t *testing.T) {
		l := newLifecycle("run-lock-existing")
		applyEvents(t, fx.repo, l.runStart(), l.runEnd(common.TestStatus_PASSED))
		before := loadRun(t, fx, l.runID)

		holder := beginHolder(t, fx)
		if err := lockOrCreateRun(holder, l.runID, time.Now()); err != nil {
			t.Fatalf("lockOrCreateRun: %v", err)
		}

		// Another transaction cannot lock the row for update while the holder is open ...
		probe := beginHolder(t, fx)
		err := probe.Exec("SELECT 1 FROM runs WHERE id = ? FOR NO KEY UPDATE NOWAIT", l.runID).Error
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != "55P03" {
			t.Fatalf("locking the run while lockOrCreateRun's transaction is open: %v, want lock_not_available (55P03)", err)
		}
		if err := probe.Rollback().Error; err != nil {
			t.Fatalf("rollback probe: %v", err)
		}

		// ... but the children's foreign keys (KEY SHARE) are not blocked by it.
		child := l
		child.testID = "test-child"
		finished, err := within(10*time.Second, func() error { return child.testBegin(0).apply(ctx, fx.repo) })
		if !finished || err != nil {
			t.Fatalf("test.begin while the run row is locked: finished=%v err=%v", finished, err)
		}

		if err := holder.Commit().Error; err != nil {
			t.Fatalf("commit: %v", err)
		}
		after := loadRun(t, fx, l.runID)
		if after.Status != before.Status || after.Name != before.Name || !after.UpdatedAt.Equal(before.UpdatedAt) {
			t.Errorf("an existing run was modified: %+v -> %+v", before, after)
		}
	})
}

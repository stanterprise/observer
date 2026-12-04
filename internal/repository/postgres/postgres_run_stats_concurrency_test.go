package postgres

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	m "github.com/stanterprise/observer/internal/models"
	"github.com/stanterprise/proto-go/testsystem/v1/common"
	"gorm.io/gorm"
)

// Concurrency tests of the run_stats recompute. The processor handles events from several workers
// and replicas at once; the earlier unsynchronised read-compute-write of run_stats lost updates
// (a recompute that read the tests rows early overwrote the numbers of one that read them later).
// RecomputeRunStats serialises the recomputes of a run with an advisory lock and reads the tests
// rows only after it holds the lock.

// statsCounters renders the counters of a run_stats row.
func statsCounters(s *m.RunStat) string {
	return fmt.Sprintf("total=%d passed=%d failed=%d flaky=%d skipped=%d broken=%d timedout=%d interrupted=%d unknown=%d not_run=%d running=%d",
		s.Total, s.Passed, s.Failed, s.Flaky, s.Skipped, s.Broken, s.TimedOut, s.Interrupted, s.Unknown, s.NotRun, s.Running)
}

// storedStatsCounters returns the counters of the stored run_stats row.
func storedStatsCounters(t testing.TB, db *gorm.DB, runID string) string {
	t.Helper()
	var stats m.RunStat
	if err := db.Where("run_id = ?", runID).First(&stats).Error; err != nil {
		return "<no run_stats row: " + err.Error() + ">"
	}
	return statsCounters(&stats)
}

// derivedStatsCounters is what the tests rows of a run say the counters must be, computed with the
// Go mapping (mapStatusToRunStatsColumn) the SQL statement has to reproduce.
func derivedStatsCounters(t testing.TB, db *gorm.DB, runID string) string {
	t.Helper()
	var grouped []runStatusCount
	if err := db.Table("tests").Select("status, count(*) as count").Where("run_id = ?", runID).Group("status").Scan(&grouped).Error; err != nil {
		t.Fatalf("count tests of %s: %v", runID, err)
	}
	return statsCounters(generateRunStatWithStatusCounts(runID, grouped))
}

// finalizeOnly sends test.end without the stats bridge the consumer adds after it.
func finalizeOnly(ctx context.Context, repo *PostgresRepository, l lifecycle, status common.TestStatus, retry int32) error {
	test, attempt := l.relational(l.testCase(status, retry, true))
	return repo.FinalizeTestEnd(ctx, test, attempt)
}

// recomputeWithoutLock is RecomputeRunStats minus the advisory lock: the same upsert statement in
// its own transaction. It exists only as the negative control of the stress test below.
func recomputeWithoutLock(repo *PostgresRepository) func(context.Context, string) error {
	return func(ctx context.Context, runID string) error {
		return repo.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			return tx.Exec(recomputeRunStatsSQL, runID, time.Now()).Error
		})
	}
}

// statsStress finalizes 48 tests of a fresh run from 16 goroutines (each test: begin, end, then the
// recompute the consumer runs after test.end, and a passing retry for every third test) while 32
// more goroutines recompute the stats in a loop. It returns the stored and the derived counters once
// every goroutine has stopped. No recompute follows the last one, so they must already agree.
func statsStress(t *testing.T, fx *pgFixture, runID string, recompute func(context.Context, string) error) (stored, derived string) {
	t.Helper()
	const (
		tests       = 48
		finalizers  = 16
		recomputers = 32
	)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	base := newLifecycle(runID)
	base.testID = "test-00" // the test run.start plans; it is finalized like the others
	applyEvents(t, fx.repo, base.runStart())

	statuses := []common.TestStatus{
		common.TestStatus_PASSED, common.TestStatus_PASSED, common.TestStatus_FAILED, common.TestStatus_SKIPPED,
		common.TestStatus_BROKEN, common.TestStatus_TIMEDOUT, common.TestStatus_INTERRUPTED,
	}

	stop := make(chan struct{})
	errs := make(chan error, tests+recomputers)
	var spinners, workers sync.WaitGroup
	for i := 0; i < recomputers; i++ {
		spinners.Add(1)
		go func() {
			defer spinners.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				if err := recompute(ctx, runID); err != nil {
					errs <- fmt.Errorf("recompute: %w", err)
					return
				}
			}
		}()
	}
	for w := 0; w < finalizers; w++ {
		workers.Add(1)
		go func(w int) {
			defer workers.Done()
			for i := w; i < tests; i += finalizers {
				l := base
				l.testID = fmt.Sprintf("test-%02d", i)
				steps := []func() error{
					func() error { return l.testBegin(0).apply(ctx, fx.repo) },
					func() error { return finalizeOnly(ctx, fx.repo, l, statuses[i%len(statuses)], 0) },
					func() error { return recompute(ctx, runID) },
				}
				if i%3 == 0 {
					steps = append(steps,
						func() error { return l.testBegin(1).apply(ctx, fx.repo) },
						func() error { return finalizeOnly(ctx, fx.repo, l, common.TestStatus_PASSED, 1) },
						func() error { return recompute(ctx, runID) },
					)
				}
				for _, step := range steps {
					if err := step(); err != nil {
						errs <- fmt.Errorf("test %s: %w", l.testID, err)
						return
					}
				}
			}
		}(w)
	}
	workers.Wait()
	close(stop)
	spinners.Wait()
	close(errs)
	for err := range errs {
		t.Errorf("worker failed: %v", err)
	}
	return storedStatsCounters(t, fx.db, runID), derivedStatsCounters(t, fx.db, runID)
}

// TestRecomputeRunStatsIsSafeUnderConcurrency: 32 goroutines recompute the stats of one run while
// 16 others finalize its tests. Whatever interleaving happens, once the last write is done the
// stored counters equal the counters of the tests rows. Without the advisory lock a recompute that
// read the rows early can commit after a later one and leave stale numbers.
func TestRecomputeRunStatsIsSafeUnderConcurrency(t *testing.T) {
	fx := newPostgresFixture(t)

	for round := 0; round < 3; round++ {
		runID := fmt.Sprintf("run-stats-stress-%d", round)
		stored, derived := statsStress(t, fx, runID, fx.repo.RecomputeRunStats)
		if !strings.HasPrefix(derived, "total=48 ") {
			t.Fatalf("round %d: the tests rows say %s, want 48 tests", round, derived)
		}
		if stored != derived {
			t.Errorf("round %d: run_stats is stale\n stored:  %s\n derived: %s", round, stored, derived)
		}
	}

	// Negative control: the same stress with the lock removed. It is a race, so it is only logged:
	// the deterministic tests below are the proof, this shows how often the lost update happens.
	const rounds = 4
	stale := 0
	for round := 0; round < rounds; round++ {
		runID := fmt.Sprintf("run-stats-stress-unlocked-%d", round)
		stored, derived := statsStress(t, fx, runID, recomputeWithoutLock(fx.repo))
		if stored != derived {
			stale++
		}
	}
	t.Logf("negative control (recompute without the advisory lock): %d of %d rounds ended with stale run_stats", stale, rounds)
}

// holdRunStatsLock opens a transaction that holds the advisory lock of a run until the returned
// release function is called (it commits; the test cleanup rolls back if the test fails first).
func holdRunStatsLock(t *testing.T, fx *pgFixture, runID string) (release func()) {
	t.Helper()
	holder := fx.db.Begin()
	if holder.Error != nil {
		t.Fatalf("begin lock holder: %v", holder.Error)
	}
	t.Cleanup(func() { _ = holder.Rollback() })
	if err := lockRunStats(holder, runID); err != nil {
		t.Fatalf("take the run lock: %v", err)
	}
	return func() {
		if err := holder.Commit().Error; err != nil {
			t.Fatalf("release the run lock: %v", err)
		}
	}
}

// within runs fn on its own goroutine and reports whether it finished inside d.
func within(d time.Duration, fn func() error) (finished bool, err error) {
	done := make(chan error, 1)
	go func() { done <- fn() }()
	select {
	case err := <-done:
		return true, err
	case <-time.After(d):
		return false, nil
	}
}

// TestRunStatsLockOrdersRecomputeAfterConcurrentWrites is the deterministic proof of the locking
// discipline. Another transaction holds the run's lock; a recompute (or run.end) must wait for it,
// and when it finally runs it must see the test that was finalized while it waited. A recompute
// without the lock returns immediately, one that locks inside the statement that reads the rows
// computes from a snapshot taken before the wait and reports one test too few.
func TestRunStatsLockOrdersRecomputeAfterConcurrentWrites(t *testing.T) {
	fx := newPostgresFixture(t)
	ctx := context.Background()

	cases := []struct {
		name string
		// run is the call that has to wait for the lock.
		run func(l lifecycle) func() error
	}{
		{"RecomputeRunStats", func(l lifecycle) func() error {
			return func() error { return fx.repo.RecomputeRunStats(ctx, l.runID) }
		}},
		{"HandleRunEnd", func(l lifecycle) func() error {
			return func() error { return l.runEnd(common.TestStatus_PASSED).apply(ctx, fx.repo) }
		}},
	}
	for i, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			l := newLifecycle(fmt.Sprintf("run-stats-lock-%d", i))
			second := l
			second.testID = "test-2"
			applyEvents(t, fx.repo, l.runStart(), l.testBegin(0))
			if got := storedStatsCounters(t, fx.db, l.runID); !strings.HasPrefix(got, "total=1 ") {
				t.Fatalf("setup: stats %s, want one test", got)
			}

			release := holdRunStatsLock(t, fx, l.runID)

			waiting := make(chan error, 1)
			go func() { waiting <- tc.run(l)() }()
			select {
			case err := <-waiting:
				t.Fatalf("%s returned (%v) while another transaction held the run's lock", tc.name, err)
			case <-time.After(300 * time.Millisecond):
			}

			// The recomputes of another run are not held up by the lock of this run.
			other := newLifecycle(fmt.Sprintf("run-stats-lock-other-%d", i))
			applyEvents(t, fx.repo, other.runStart())
			if finished, err := within(10*time.Second, func() error { return fx.repo.RecomputeRunStats(ctx, other.runID) }); !finished || err != nil {
				t.Fatalf("recompute of another run: finished=%v err=%v; the lock must be per run", finished, err)
			}

			// A test is finalized while the first recompute waits. Per-event writers never take the
			// advisory lock and, because run-level writers lock the run row FOR NO KEY UPDATE, are not
			// blocked by the row locks a waiting run.end holds either.
			if finished, err := within(10*time.Second, func() error { return finalizeOnly(ctx, fx.repo, second, common.TestStatus_PASSED, 0) }); !finished || err != nil {
				t.Fatalf("finalize while %s waits: finished=%v err=%v", tc.name, finished, err)
			}

			release()
			select {
			case err := <-waiting:
				if err != nil {
					t.Fatalf("%s after the lock was released: %v", tc.name, err)
				}
			case <-time.After(10 * time.Second):
				t.Fatalf("%s did not finish after the lock was released", tc.name)
			}

			got := storedStatsCounters(t, fx.db, l.runID)
			want := "total=2 passed=1 failed=0 flaky=0 skipped=0 broken=0 timedout=0 interrupted=0 unknown=0 not_run=0 running=1"
			if got != want {
				t.Errorf("stats after the waiting %s\n got:  %s\n want: %s\n(the numbers must come from rows read after the lock was granted)", tc.name, got, want)
			}
		})
	}
}

// TestRunStatsLockKeyIsPerRun makes sure the per-run assertion above is not vacuous: the run ids it
// uses must hash to different advisory lock keys.
func TestRunStatsLockKeyIsPerRun(t *testing.T) {
	fx := newPostgresFixture(t)
	for i := 0; i < 2; i++ {
		var differ bool
		held, other := fmt.Sprintf("run-stats-lock-%d", i), fmt.Sprintf("run-stats-lock-other-%d", i)
		if err := fx.db.Raw("SELECT hashtext(?) <> hashtext(?)", held, other).Scan(&differ).Error; err != nil {
			t.Fatalf("hashtext: %v", err)
		}
		if !differ {
			t.Fatalf("the lock keys of %q and %q collide; pick other run ids", held, other)
		}
	}
}

// TestRecomputeRunStatsEdgeCases: validation, a run that does not exist, idempotence.
func TestRecomputeRunStatsEdgeCases(t *testing.T) {
	repo := newTestRepository(t)
	ctx := context.Background()

	if err := repo.RecomputeRunStats(ctx, ""); err == nil {
		t.Error("an empty run id must be rejected")
	}
	if err := repo.RecomputeRunStats(ctx, "run-that-does-not-exist"); err != nil {
		t.Errorf("a run that does not exist is ignored, got %v", err)
	}
	var stats []m.RunStat
	if err := repo.db.Where("run_id = ?", "run-that-does-not-exist").Find(&stats).Error; err != nil || len(stats) != 0 {
		t.Errorf("no stats row may be created for a missing run: %v %v", stats, err)
	}

	l := newLifecycle("run-recompute-idempotent")
	if err := l.runStart().apply(ctx, repo); err != nil {
		t.Fatalf("run.start: %v", err)
	}
	var first, second m.RunStat
	for i, dst := range []*m.RunStat{&first, &second} {
		if err := repo.RecomputeRunStats(ctx, l.runID); err != nil {
			t.Fatalf("recompute %d: %v", i, err)
		}
		if err := repo.db.Where("run_id = ?", l.runID).First(dst).Error; err != nil {
			t.Fatalf("load stats %d: %v", i, err)
		}
	}
	if statsCounters(&first) != statsCounters(&second) || first.Name != second.Name || !first.CreatedAt.Equal(second.CreatedAt) {
		t.Errorf("recomputing twice changed the numbers: %+v vs %+v", first, second)
	}
	if first.Name != "ordered run" || first.Total != 1 || first.NotRun != 1 {
		t.Errorf("stats of a started run = %q %s, want the planned test counted as not_run", first.Name, statsCounters(&first))
	}
}

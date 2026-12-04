package postgres

import (
	"context"
	"fmt"
	"testing"
	"time"

	m "github.com/stanterprise/observer/internal/models"
	"gorm.io/gorm"
)

// The Go implementation of the stats recompute (ensureRunStats + collectRunStats, the code path of
// the SQLite unit tests) is the oracle of the single-statement RecomputeRunStats: both are run on
// two runs with identical tests and must store the same numbers.

// statsOracleStatuses is the status mix of the comparison: every counter, the empty and NULL
// statuses (counted as running) and a status without a counter of its own (counted as unknown).
var statsOracleStatuses = []interface{}{
	"PASSED", "PASSED", "PASSED", "FAILED", "FAILED", "SKIPPED", "FLAKY", "FLAKY", "BROKEN", "TIMEDOUT", "INTERRUPTED",
	"NOT_RUN", "NOT_RUN", "RUNNING", "RUNNING", "RUNNING", "", nil, "UNKNOWN", "UNKNOWN", "SOMETHING_NEW",
}

// wantStatsOracleCounters is the hand-counted result for statsOracleStatuses, so that two equally
// wrong implementations cannot agree by accident: 3 passed, 2 failed, 1 skipped, 2 flaky, 1 broken,
// 1 timed out, 1 interrupted, 2 not run, 5 running (3 RUNNING + "" + NULL), 3 unknown (2 UNKNOWN +
// the status nobody knows), 21 in total.
const wantStatsOracleCounters = "total=21 passed=3 failed=2 flaky=2 skipped=1 broken=1 timedout=1 interrupted=1 unknown=3 not_run=2 running=5"

func seedRunWithTests(t testing.TB, db *gorm.DB, runID, runName string, startedAt time.Time, statuses []interface{}) {
	t.Helper()
	if err := db.Exec(`INSERT INTO runs (id, name, status, started_at) VALUES (?, ?, 'RUNNING', ?)`, runID, runName, startedAt).Error; err != nil {
		t.Fatalf("insert run %s: %v", runID, err)
	}
	if err := db.Exec(`INSERT INTO suites (id, run_id, status) VALUES ('s1', ?, 'RUNNING')`, runID).Error; err != nil {
		t.Fatalf("insert suite of %s: %v", runID, err)
	}
	for i, status := range statuses {
		if err := db.Exec(`INSERT INTO tests (id, run_id, suite_id, status) VALUES (?, ?, 's1', ?)`, fmt.Sprintf("t-%02d", i), runID, status).Error; err != nil {
			t.Fatalf("insert test %d of %s: %v", i, runID, err)
		}
	}
}

func loadRunStat(t testing.TB, db *gorm.DB, runID string) m.RunStat {
	t.Helper()
	var stats m.RunStat
	if err := db.Where("run_id = ?", runID).First(&stats).Error; err != nil {
		t.Fatalf("load run_stats of %s: %v", runID, err)
	}
	return stats
}

func TestRecomputeRunStatsMatchesTheGoOracle(t *testing.T) {
	ctx := context.Background()
	startedAt := time.Now().Add(-time.Hour)
	statsCreatedAt := time.Now().Add(-2 * time.Hour)

	scenarios := []struct {
		name     string
		statuses []interface{}
		// existing creates the run_stats row that exists before the recompute (nil: none).
		existing     func(runID string) *m.RunStat
		wantName     string
		wantCounters string
		// wantDuration is the expected duration in milliseconds (the age of the stats row).
		wantDuration time.Duration
	}{
		{
			name:         "no stats row yet: created with the run's name and start time",
			statuses:     statsOracleStatuses,
			wantName:     "Named run",
			wantCounters: wantStatsOracleCounters,
			wantDuration: time.Hour,
		},
		{
			name:     "stats row with the defaulted name: the run's real name is taken over",
			statuses: statsOracleStatuses,
			existing: func(runID string) *m.RunStat {
				return &m.RunStat{RunID: runID, Name: runID, CreatedAt: statsCreatedAt, UpdatedAt: statsCreatedAt}
			},
			wantName:     "Named run",
			wantCounters: wantStatsOracleCounters,
			wantDuration: 2 * time.Hour,
		},
		{
			name:     "stats row with another name keeps it",
			statuses: statsOracleStatuses,
			existing: func(runID string) *m.RunStat {
				return &m.RunStat{RunID: runID, Name: "Custom name", CreatedAt: statsCreatedAt, UpdatedAt: statsCreatedAt}
			},
			wantName:     "Custom name",
			wantCounters: wantStatsOracleCounters,
			wantDuration: 2 * time.Hour,
		},
		{
			name:     "stale counters are replaced",
			statuses: statsOracleStatuses,
			existing: func(runID string) *m.RunStat {
				return &m.RunStat{RunID: runID, Name: "Named run", Total: 99, Passed: 99, Failed: 99, NotRun: 99, CreatedAt: statsCreatedAt, UpdatedAt: statsCreatedAt}
			},
			wantName:     "Named run",
			wantCounters: wantStatsOracleCounters,
			wantDuration: 2 * time.Hour,
		},
		{
			name:         "a run without tests has all-zero counters",
			statuses:     nil,
			wantName:     "Named run",
			wantCounters: "total=0 passed=0 failed=0 flaky=0 skipped=0 broken=0 timedout=0 interrupted=0 unknown=0 not_run=0 running=0",
			wantDuration: time.Hour,
		},
	}

	for _, sc := range scenarios {
		t.Run(sc.name, func(t *testing.T) {
			fx := newPostgresFixture(t)
			sqlRun, goRun := "run-stats-sql", "run-stats-go"
			for _, runID := range []string{sqlRun, goRun} {
				seedRunWithTests(t, fx.db, runID, "Named run", startedAt, sc.statuses)
				if sc.existing != nil {
					if err := fx.db.Create(sc.existing(runID)).Error; err != nil {
						t.Fatalf("seed run_stats of %s: %v", runID, err)
					}
				}
			}

			if err := fx.repo.RecomputeRunStats(ctx, sqlRun); err != nil {
				t.Fatalf("RecomputeRunStats: %v", err)
			}
			err := fx.db.Transaction(func(tx *gorm.DB) error {
				var run m.TestRun
				if err := tx.Where("id = ?", goRun).First(&run).Error; err != nil {
					return err
				}
				if err := ensureRunStats(tx, &run, time.Now()); err != nil {
					return err
				}
				_, err := fx.repo.collectRunStats(ctx, tx, goRun)
				return err
			})
			if err != nil {
				t.Fatalf("Go oracle: %v", err)
			}

			got, want := loadRunStat(t, fx.db, sqlRun), loadRunStat(t, fx.db, goRun)
			if got.Name != sc.wantName || want.Name != sc.wantName {
				t.Errorf("names: sql=%q oracle=%q, want %q", got.Name, want.Name, sc.wantName)
			}
			if statsCounters(&got) != sc.wantCounters {
				t.Errorf("sql counters = %s\n           want   %s", statsCounters(&got), sc.wantCounters)
			}
			if statsCounters(&want) != sc.wantCounters {
				t.Errorf("oracle counters = %s\n              want      %s", statsCounters(&want), sc.wantCounters)
			}
			if d := got.CreatedAt.Sub(want.CreatedAt).Abs(); d > time.Millisecond {
				t.Errorf("created_at: sql=%s oracle=%s", got.CreatedAt, want.CreatedAt)
			}
			// Both durations are the age of the stats row, measured a few milliseconds apart.
			for label, stats := range map[string]m.RunStat{"sql": got, "oracle": want} {
				age := time.Duration(stats.Duration) * time.Millisecond
				if age < sc.wantDuration || age > sc.wantDuration+time.Minute {
					t.Errorf("%s duration = %s, want about %s", label, age, sc.wantDuration)
				}
			}
			if d := got.Duration - want.Duration; d < -10_000 || d > 10_000 {
				t.Errorf("durations differ by %d ms: sql=%d oracle=%d", d, got.Duration, want.Duration)
			}
		})
	}
}

// TestRecomputeRunStatsIsIdempotentAndIgnoresUnknownRuns: repeating the call changes nothing but
// the timestamps, a run that does not exist gets no stats row and no error.
func TestRecomputeRunStatsIsIdempotentAndIgnoresUnknownRuns(t *testing.T) {
	fx := newPostgresFixture(t)
	ctx := context.Background()
	seedRunWithTests(t, fx.db, "run-idem", "Named run", time.Now().Add(-time.Minute), statsOracleStatuses)

	for i := 0; i < 3; i++ {
		if err := fx.repo.RecomputeRunStats(ctx, "run-idem"); err != nil {
			t.Fatalf("RecomputeRunStats #%d: %v", i, err)
		}
		if got := storedStatsCounters(t, fx.db, "run-idem"); got != wantStatsOracleCounters {
			t.Fatalf("counters after call #%d = %s, want %s", i, got, wantStatsOracleCounters)
		}
	}
	var rows int64
	if err := fx.db.Table("run_stats").Where("run_id = ?", "run-idem").Count(&rows).Error; err != nil || rows != 1 {
		t.Errorf("run_stats rows = %d (err %v), want exactly 1", rows, err)
	}

	if err := fx.repo.RecomputeRunStats(ctx, "run-that-never-existed"); err != nil {
		t.Errorf("recompute for an unknown run must be ignored, got %v", err)
	}
	if err := fx.db.Table("run_stats").Where("run_id = ?", "run-that-never-existed").Count(&rows).Error; err != nil || rows != 0 {
		t.Errorf("an unknown run got %d run_stats rows (err %v)", rows, err)
	}
	if err := fx.repo.RecomputeRunStats(ctx, ""); err == nil {
		t.Errorf("an empty run id must be rejected")
	}
}

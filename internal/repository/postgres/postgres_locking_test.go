package postgres

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	m "github.com/stanterprise/observer/internal/models"
	"github.com/stanterprise/proto-go/testsystem/v1/common"
	"gorm.io/gorm"
)

// TestPerEventWritersDoNotQueueBehindUpdatesOfExistingRows pins the NOT EXISTS guard of the
// placeholder inserts. INSERT ... ON CONFLICT DO NOTHING on an existing row waits for a concurrent
// transaction that has UPDATED the row, so without the guard every per-event writer of a run would
// queue behind a long run.start (or a run.end waiting for the stats lock) that touched the run or
// suite row. With the guard the existing rows are only read, and the foreign keys' KEY SHARE locks
// do not conflict with the NO KEY UPDATE lock of an update of non-key columns.
func TestPerEventWritersDoNotQueueBehindUpdatesOfExistingRows(t *testing.T) {
	fx := newPostgresFixture(t)
	ctx := context.Background()

	l := newLifecycle("run-placeholder-guard")
	applyEvents(t, fx.repo, l.runStart(), l.suiteBegin())

	// A run-level transaction that has updated (not merely locked) the run and the suite row and
	// stays open.
	holder := fx.db.Begin()
	if holder.Error != nil {
		t.Fatalf("begin holder: %v", holder.Error)
	}
	t.Cleanup(func() { _ = holder.Rollback() })
	if err := holder.Exec("UPDATE runs SET description = 'held' WHERE id = ?", l.runID).Error; err != nil {
		t.Fatalf("update run: %v", err)
	}
	if err := holder.Exec("UPDATE suites SET description = 'held' WHERE id = ? AND run_id = ?", l.suiteID, l.runID).Error; err != nil {
		t.Fatalf("update suite: %v", err)
	}

	begun, ended := l, l
	begun.testID, ended.testID = "test-begun", "test-ended"
	parent := l.suiteID
	cases := []struct {
		name  string
		apply func() error
	}{
		{"test.begin of a new test", func() error { return begun.testBegin(0).apply(ctx, fx.repo) }},
		{"test.end of a new test", func() error { return finalizeOnly(ctx, fx.repo, ended, common.TestStatus_PASSED, 0) }},
		{"suite.begin of a child suite", func() error {
			return fx.repo.UpsertSuite(ctx, &m.Suite{ID: "suite-child", RunID: l.runID, ParentSuiteID: &parent, Name: "child", Status: "RUNNING"})
		}},
	}
	for _, tc := range cases {
		finished, err := within(10*time.Second, tc.apply)
		if !finished {
			t.Fatalf("%s did not finish: it queued behind a transaction that updated the run or suite row", tc.name)
		}
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
	}
}

// --- deterministic lock-order tests ----------------------------------------------------------------
//
// The tests below freeze one transaction (the "holder") in the middle of a run: it owns uncommitted
// rows, so the statement under test has to wait for it, and the test checks what that waiting
// statement already holds. A statement that waits while holding a row the holder needs next is the
// deadlock the 64-writer stress test found (SQLSTATE 40P01); here it is reproduced without luck.

// waitForBackend blocks until a backend of the fixture database waits for a heavyweight lock of the
// given kind (pg_stat_activity.wait_event: "transactionid" is another transaction's uncommitted row,
// "advisory" an advisory lock) while it runs a statement that matches queryPattern (a regular
// expression).
func waitForBackend(t testing.TB, fx *pgFixture, waitEvent, queryPattern string) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for {
		var waiting int64
		err := fx.db.Raw(`SELECT count(*) FROM pg_stat_activity
 WHERE datname = current_database() AND pid <> pg_backend_pid()
   AND wait_event_type = 'Lock' AND wait_event = ? AND query ~* ?`, waitEvent, queryPattern).Scan(&waiting).Error
		if err != nil {
			t.Fatalf("query pg_stat_activity: %v", err)
		}
		if waiting > 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("no backend waits for a %q lock while running a statement matching %q", waitEvent, queryPattern)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// beginHolder opens a transaction that stays open until the test commits it or ends.
func beginHolder(t testing.TB, fx *pgFixture) *gorm.DB {
	t.Helper()
	holder := fx.db.Begin()
	if holder.Error != nil {
		t.Fatalf("begin transaction: %v", holder.Error)
	}
	t.Cleanup(func() { _ = holder.Rollback() })
	return holder
}

func holderInsertRun(tx *gorm.DB, runID string) error {
	return tx.Exec(`INSERT INTO runs (id, status) VALUES (?, 'RUNNING')`, runID).Error
}

func holderInsertSuite(tx *gorm.DB, runID, suiteID string, parent *string) error {
	return tx.Exec(`INSERT INTO suites (id, run_id, parent_suite_id, status) VALUES (?, ?, ?, 'RUNNING')`, suiteID, runID, parent).Error
}

func holderInsertTest(tx *gorm.DB, runID, suiteID, testID string) error {
	return tx.Exec(`INSERT INTO tests (id, run_id, suite_id, status) VALUES (?, ?, ?, 'RUNNING')`, testID, runID, suiteID).Error
}

// TestOneStatementWritersCreateParentsBeforeTheyTouchTheirOwnRows pins the order of the data-modifying
// CTEs of the per-event statements (runs, suites, tests, attempts: postgres_merge.go). The statement
// under test has to wait for an uncommitted parent row of the holder. While it waits it must not
// hold any row the holder is going to insert next: the holder then inserts exactly that row. If the
// statement had already inserted it (a CTE that ran too early), the holder would wait for the
// statement and the statement for the holder: a deadlock.
//
// The first case is the regression of the stress test: PostgreSQL did not evaluate the run
// placeholder of a root suite until the very end of the statement, after the suite row was inserted.
func TestOneStatementWritersCreateParentsBeforeTheyTouchTheirOwnRows(t *testing.T) {
	ctx := context.Background()
	const runID = "run-cte-order"

	type lockOrderCase struct {
		name string
		// committed seeds rows the statement finds committed.
		committed func(t *testing.T, fx *pgFixture)
		// held creates the uncommitted rows the statement has to wait for, in the holder's transaction.
		held func(tx *gorm.DB) error
		// statement is the repository call under test.
		statement func(ctx context.Context, repo *PostgresRepository) error
		// stolen inserts, in the holder's transaction, a row the statement inserts itself.
		stolen func(tx *gorm.DB) error
		// verify checks the merged result once both finished.
		verify func(t *testing.T, fx *pgFixture)
	}
	cases := []lockOrderCase{
		{
			name: "suite.begin of a root suite waits for the run before it inserts the suite",
			held: func(tx *gorm.DB) error { return holderInsertRun(tx, runID) },
			statement: func(ctx context.Context, repo *PostgresRepository) error {
				return repo.UpsertSuite(ctx, pgSuite(runID, "s-root", "RUNNING"))
			},
			stolen: func(tx *gorm.DB) error { return holderInsertSuite(tx, runID, "s-root", nil) },
			verify: func(t *testing.T, fx *pgFixture) {
				if got := loadSuite(t, fx.db, runID, "s-root"); got.Name != "suite-s-root" || got.Status != "RUNNING" {
					t.Errorf("suite = %q/%s, want the event merged into the holder's row", got.Name, got.Status)
				}
			},
		},
		{
			name:      "suite.begin of a child waits for the parent placeholder before it inserts the child",
			committed: func(t *testing.T, fx *pgFixture) { seedRunSuite(t, fx.db, runID) },
			held:      func(tx *gorm.DB) error { return holderInsertSuite(tx, runID, "s-parent", nil) },
			statement: func(ctx context.Context, repo *PostgresRepository) error {
				child := pgSuite(runID, "s-child", "RUNNING")
				child.ParentSuiteID = ptr("s-parent")
				return repo.UpsertSuite(ctx, child)
			},
			stolen: func(tx *gorm.DB) error { return holderInsertSuite(tx, runID, "s-child", ptr("s-parent")) },
			verify: func(t *testing.T, fx *pgFixture) {
				got := loadSuite(t, fx.db, runID, "s-child")
				if got.Name != "suite-s-child" || fmtString(got.ParentSuiteID) != "s-parent" {
					t.Errorf("child suite = %q parent %s", got.Name, fmtString(got.ParentSuiteID))
				}
			},
		},
		{
			name: "test.begin waits for the run and the suite before it inserts the test",
			held: func(tx *gorm.DB) error {
				if err := holderInsertRun(tx, runID); err != nil {
					return err
				}
				return holderInsertSuite(tx, runID, "s-1", nil)
			},
			statement: func(ctx context.Context, repo *PostgresRepository) error {
				return repo.UpsertTestBegin(ctx, pgTest(runID, "t-1", "s-1", "RUNNING"), pgAttempt(runID, "t-1", "exec-1", 0, "RUNNING"))
			},
			stolen: func(tx *gorm.DB) error { return holderInsertTest(tx, runID, "s-1", "t-1") },
			verify: verifyMergedTest,
		},
		{
			name:      "test.end waits for the suite placeholder before it inserts the test",
			committed: func(t *testing.T, fx *pgFixture) { seedRunSuite(t, fx.db, runID) },
			held:      func(tx *gorm.DB) error { return holderInsertSuite(tx, runID, "s-1", nil) },
			statement: func(ctx context.Context, repo *PostgresRepository) error {
				return repo.FinalizeTestEnd(ctx, pgTest(runID, "t-1", "s-1", "PASSED"), pgAttempt(runID, "t-1", "exec-1", 0, "PASSED"))
			},
			stolen: func(tx *gorm.DB) error { return holderInsertTest(tx, runID, "s-1", "t-1") },
			verify: func(t *testing.T, fx *pgFixture) {
				verifyMergedTest(t, fx)
				if got := loadTest(t, fx.db, runID, "t-1").Status; got != "PASSED" {
					t.Errorf("test status = %s, want PASSED", got)
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fx := newPostgresFixture(t)
			if tc.committed != nil {
				tc.committed(t, fx)
			}
			holder := beginHolder(t, fx)
			if err := tc.held(holder); err != nil {
				t.Fatalf("create the holder's uncommitted rows: %v", err)
			}

			done := make(chan error, 1)
			go func() { done <- tc.statement(ctx, fx.repo) }()
			waitForBackend(t, fx, "transactionid", `^WITH p AS`)

			if err := holder.Exec(`SET LOCAL lock_timeout = '3s'`).Error; err != nil {
				t.Fatalf("set lock_timeout: %v", err)
			}
			if err := tc.stolen(holder); err != nil {
				t.Fatalf("the holder could not insert a row that the waiting statement inserts as well: the statement touched its own row "+
					"before it had created the parent rows it is waiting for (lock order violated): %v", err)
			}
			if err := holder.Commit().Error; err != nil {
				t.Fatalf("commit holder: %v", err)
			}

			select {
			case err := <-done:
				if err != nil {
					t.Fatalf("statement failed after the holder committed: %v", err)
				}
			case <-time.After(15 * time.Second):
				t.Fatal("the statement did not finish after the holder committed")
			}
			tc.verify(t, fx)
		})
	}
}

// verifyMergedTest checks that the event was merged into the row the holder had created.
func verifyMergedTest(t *testing.T, fx *pgFixture) {
	t.Helper()
	const runID = "run-cte-order"
	if got := loadTest(t, fx.db, runID, "t-1"); got.Name != "name-t-1" || fmtString(got.SuiteID) != "s-1" {
		t.Errorf("test = %q in suite %s, want the event merged into the holder's row", got.Name, fmtString(got.SuiteID))
	}
	if attempts := loadAttempts(t, fx.db, runID, "t-1"); len(attempts) != 1 {
		t.Errorf("want 1 attempt, got %d", len(attempts))
	}
}

// TestRunLevelWritersHoldTheRunRowWhenTheyLoseTheCreationRace freezes run.start and run.end right
// after they dealt with the run row and checks from outside that the row is locked. Both create the
// run when it does not exist yet; when another transaction creates it first (here: the holder, which
// commits while the writer waits for its insert) the writer must still end up holding the row lock,
// otherwise it runs concurrently with the other run-level writer: both create the run's execution
// row while each waits for the other's UPDATE of the run row (the deadlock family found by the
// stress test). The freeze is a trigger on run_executions that waits for an advisory lock the test
// holds.
func TestRunLevelWritersHoldTheRunRowWhenTheyLoseTheCreationRace(t *testing.T) {
	const stallKey = 424242
	cases := []struct {
		name  string
		apply func(ctx context.Context, repo *PostgresRepository, runID string) error
	}{
		{"run.start", func(ctx context.Context, repo *PostgresRepository, runID string) error {
			return repo.HandleRunStart(ctx, runStartEvent(runID, "exec-1", 1))
		}},
		{"run.end", func(ctx context.Context, repo *PostgresRepository, runID string) error {
			return repo.HandleRunEnd(ctx, runEndEvent(runID, "exec-1"))
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fx := newPostgresFixture(t)
			ctx := context.Background()
			const runID = "run-lost-creation-race"

			for _, statement := range []string{
				fmt.Sprintf(`CREATE FUNCTION test_stall() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN PERFORM pg_advisory_xact_lock(%d); RETURN NEW; END $$`, stallKey),
				`CREATE TRIGGER test_stall BEFORE INSERT ON run_executions FOR EACH ROW EXECUTE FUNCTION test_stall()`,
			} {
				if err := fx.db.Exec(statement).Error; err != nil {
					t.Fatalf("install the stall trigger: %v", err)
				}
			}
			stall, err := fx.sql.Conn(ctx)
			if err != nil {
				t.Fatalf("open the connection that holds the advisory lock: %v", err)
			}
			if _, err := stall.ExecContext(ctx, fmt.Sprintf(`SELECT pg_advisory_lock(%d)`, stallKey)); err != nil {
				t.Fatalf("take the advisory lock: %v", err)
			}
			released := false
			release := func() {
				if released {
					return
				}
				released = true
				if _, err := stall.ExecContext(ctx, fmt.Sprintf(`SELECT pg_advisory_unlock(%d)`, stallKey)); err != nil {
					t.Errorf("release the advisory lock: %v", err)
				}
				_ = stall.Close()
			}
			t.Cleanup(release)

			// The holder owns the (uncommitted) run row: the writer's insert has to wait for it.
			holder := beginHolder(t, fx)
			if err := holderInsertRun(holder, runID); err != nil {
				t.Fatalf("holder insert run: %v", err)
			}
			done := make(chan error, 1)
			go func() { done <- tc.apply(ctx, fx.repo, runID) }()
			waitForBackend(t, fx, "transactionid", `^INSERT INTO "?runs"?[ (]`)

			// The holder commits: the writer lost the creation race. It must now take the row lock
			// and carry on until the trigger freezes it at the creation of its execution row.
			if err := holder.Commit().Error; err != nil {
				t.Fatalf("commit holder: %v", err)
			}
			waitForBackend(t, fx, "advisory", `run_executions`)

			probe := beginHolder(t, fx)
			probeErr := probe.Exec(`SELECT 1 FROM runs WHERE id = ? FOR NO KEY UPDATE NOWAIT`, runID).Error
			_ = probe.Rollback()
			var pgErr *pgconn.PgError
			if !errors.As(probeErr, &pgErr) || pgErr.Code != "55P03" {
				t.Errorf("a %s transaction that lost the race to create the run does not hold the run row (NOWAIT probe: %v, want lock_not_available)", tc.name, probeErr)
			}

			release()
			select {
			case err := <-done:
				if err != nil {
					t.Fatalf("%s failed after the lock was released: %v", tc.name, err)
				}
			case <-time.After(15 * time.Second):
				t.Fatalf("%s did not finish after the advisory lock was released", tc.name)
			}
			var executions int64
			if err := fx.db.Table("run_executions").Where("run_id = ?", runID).Count(&executions).Error; err != nil || executions != 1 {
				t.Errorf("run executions = %d (err %v), want 1", executions, err)
			}
		})
	}
}

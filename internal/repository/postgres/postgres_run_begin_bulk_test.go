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
	"github.com/stanterprise/proto-go/testsystem/v1/entities"
	"github.com/stanterprise/proto-go/testsystem/v1/events"
	"gorm.io/gorm"
)

func TestRunStartTestUpsertSQLFillsRetryIndexOnly(t *testing.T) {
	sql := runStartTestUpsertSuffix
	if !strings.Contains(sql, "retry_index = COALESCE(t.retry_index, EXCLUDED.retry_index)") {
		t.Fatalf("run.start must only fill a missing retry_index:\n%s", sql)
	}
	if strings.Contains(sql, "retry_index = COALESCE(EXCLUDED.retry_index, t.retry_index)") {
		t.Fatalf("run.start must not overwrite the retry_index owned by the attempts:\n%s", sql)
	}
	if !strings.Contains(sql, "test_attempts pa") {
		t.Fatalf("planned status must be guarded by the attempts of the test:\n%s", sql)
	}
}

func TestSuiteLevelsAreParentFirstAndSorted(t *testing.T) {
	suite := func(id, parent string) *m.Suite {
		s := &m.Suite{ID: id, RunID: "r"}
		if parent != "" {
			s.ParentSuiteID = strPtr(parent)
		}
		return s
	}
	levels := suiteLevels([]*m.Suite{
		suite("z-grandchild", "m-child"), suite("m-child", "root"), suite("root", ""),
		suite("a-orphan", "not-in-payload"), suite("b-self", "b-self"), suite("c-cycle1", "c-cycle2"), suite("c-cycle2", "c-cycle1"),
	})
	var got []string
	for _, level := range levels {
		var ids []string
		for _, s := range level {
			ids = append(ids, s.ID)
		}
		got = append(got, strings.Join(ids, ","))
	}
	want := []string{"a-orphan,b-self,root", "c-cycle2,m-child", "c-cycle1,z-grandchild"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("levels = %v, want %v", got, want)
	}
}

func TestSplitTestRoundsNeverRepeatsAKey(t *testing.T) {
	mk := func(id, name string) *m.Test { return &m.Test{ID: id, RunID: "r", Name: name} }
	rounds := splitTestRounds([]*m.Test{mk("b", "1"), mk("a", "2"), mk("b", "3"), mk("c", "4")})
	if len(rounds) != 2 {
		t.Fatalf("rounds = %d, want 2", len(rounds))
	}
	if rounds[0][0].ID != "a" || rounds[0][1].ID != "b" || rounds[0][1].Name != "1" || rounds[0][2].ID != "c" {
		t.Fatalf("round 0 not sorted by id in payload order: %+v", rounds[0])
	}
	if len(rounds[1]) != 1 || rounds[1][0].Name != "3" {
		t.Fatalf("round 1 = %+v, want the second b", rounds[1])
	}
}

// dumpPlanRows renders the suites and tests of a run without the bookkeeping timestamps; NULL and
// empty text are the same thing to the readers (placeholders store NULL, GORM writes empty strings).
func dumpPlanRows(t *testing.T, db *gorm.DB, runID string) string {
	t.Helper()
	var sb strings.Builder
	for _, table := range []string{"suites", "tests"} {
		var rows []string
		err := db.Raw(`SELECT (SELECT jsonb_object_agg(k, v ORDER BY k) FROM jsonb_each(to_jsonb(x) - 'created_at' - 'updated_at') e(k, v)
		 WHERE v NOT IN ('null'::jsonb, '""'::jsonb))::text FROM `+table+` x WHERE run_id = ? ORDER BY id`, runID).Scan(&rows).Error
		if err != nil {
			t.Fatalf("dump %s: %v", table, err)
		}
		sb.WriteString(table + ":\n" + strings.Join(rows, "\n") + "\n")
	}
	return sb.String()
}

func fixedTime(sec int) *time.Time {
	ts := time.Date(2026, 1, 1, 10, 0, sec, 0, time.UTC)
	return &ts
}

// seedPlanState builds the stored state a planned run.start meets: tests started by test events
// before it (running, passed, with tags) and a test that only exists as an earlier plan.
func seedPlanState(t *testing.T, fx *pgFixture, runID string) {
	t.Helper()
	ctx := context.Background()
	begin := func(testID, status string, tags []string) {
		test := pgTest(runID, testID, "suite-root", status)
		test.StartTime = fixedTime(5)
		test.Tags = tags
		attempt := pgAttempt(runID, testID, "exec-1", 0, status)
		attempt.StartTime = fixedTime(5)
		if err := fx.repo.UpsertTestBegin(ctx, test, attempt); err != nil {
			t.Fatalf("seed begin %s: %v", testID, err)
		}
	}
	begin("t-running", "RUNNING", []string{"keep"})
	begin("t-passed", "RUNNING", nil)
	test := pgTest(runID, "t-passed", "suite-root", "PASSED")
	test.StartTime = fixedTime(5)
	test.EndTime = fixedTime(9)
	attempt := pgAttempt(runID, "t-passed", "exec-1", 0, "PASSED")
	attempt.StartTime = fixedTime(5)
	attempt.EndTime = fixedTime(9)
	if err := fx.repo.FinalizeTestEnd(ctx, test, attempt); err != nil {
		t.Fatalf("seed end: %v", err)
	}
}

func planFixture(runID string) ([]*m.Suite, []*m.Test) {
	suite := func(id, parent, status string) *m.Suite {
		s := pgSuite(runID, id, status)
		s.StartTime = fixedTime(1)
		s.Tags = []string{"s-tag"}
		if parent != "" {
			s.ParentSuiteID = strPtr(parent)
		}
		return s
	}
	zero, three := int32(0), int32(3)
	planned := func(id, suiteID, status string) *m.Test {
		test := pgTest(runID, id, suiteID, status)
		test.StartTime = fixedTime(2)
		test.Name = "planned " + id
		test.Tags = []string{"planned"}
		test.RetryIndex = &zero
		test.RetryCount = &three
		return test
	}
	empty := planned("t-passed", "suite-root", "NOT_RUN")
	empty.Name, empty.Tags = "", nil
	// Parent first: the per-row path cannot create a child before its parent.
	suites := []*m.Suite{
		suite("suite-root", "", "NOT_RUN"),
		suite("suite-child", "suite-root", "NOT_RUN"),
		suite("suite-grand", "suite-child", "NOT_RUN"),
		suite("suite-orphan", "suite-parent-only-referenced", "NOT_RUN"),
	}
	tests := []*m.Test{
		planned("t-new-b", "suite-grand", "NOT_RUN"),
		planned("t-new-a", "suite-child", "NOT_RUN"),
		planned("t-running", "suite-root", "NOT_RUN"),
		empty,
		planned("t-skipped", "suite-missing-from-payload", "SKIPPED"),
	}
	tests[3].Tags = []string{}
	return suites, tests
}

func applyPlan(t *testing.T, fx *pgFixture, bulk bool, suites []*m.Suite, tests []*m.Test) {
	t.Helper()
	now := time.Now()
	err := fx.db.Transaction(func(tx *gorm.DB) error {
		if bulk {
			return upsertRunStartPlan(tx, suites, tests, now)
		}
		// The per-row path needs the parents of the payload; the bulk path creates them itself.
		for _, id := range []string{"suite-parent-only-referenced", "suite-missing-from-payload"} {
			if err := ensureRelationalSuiteExists(tx, "run-eq", id, now); err != nil {
				return err
			}
		}
		return upsertRunStartPlanPerRow(tx, suites, tests, now)
	})
	if err != nil {
		t.Fatalf("apply plan (bulk=%v): %v", bulk, err)
	}
}

// The bulk upsert must leave exactly the rows the per-row implementation left, whatever the stored
// state was (new tests, started tests, finished tests, earlier plans, placeholders).
func TestBulkRunStartEquivalentToPerRow(t *testing.T) {
	requirePostgres(t)
	const runID = "run-eq"
	dumps := make(map[bool]string)
	for _, bulk := range []bool{false, true} {
		fx := newPostgresFixture(t)
		seedPlanState(t, fx, runID)
		suites, tests := planFixture(runID)
		applyPlan(t, fx, bulk, suites, tests)
		// Redelivery changes nothing.
		first := dumpPlanRows(t, fx.db, runID)
		suites, tests = planFixture(runID)
		applyPlan(t, fx, bulk, suites, tests)
		if again := dumpPlanRows(t, fx.db, runID); again != first {
			t.Fatalf("bulk=%v: redelivery changed rows:\nfirst:\n%s\nagain:\n%s", bulk, first, again)
		}
		dumps[bulk] = first
	}
	if dumps[true] != dumps[false] {
		t.Fatalf("bulk and per-row rows differ:\nper-row:\n%s\nbulk:\n%s", dumps[false], dumps[true])
	}
	t.Logf("rows:\n%s", dumps[true])
}

func TestBulkRunStartNeverDowngrades(t *testing.T) {
	requirePostgres(t)
	fx := newPostgresFixture(t)
	const runID = "run-nodown"
	seedPlanState(t, fx, runID)
	// The plan names the same tests again with NOT_RUN, a later start, empty descriptive fields.
	suites := []*m.Suite{pgSuite(runID, "suite-root", "NOT_RUN")}
	planned := func(id string) *m.Test {
		test := pgTest(runID, id, "suite-root", "NOT_RUN")
		test.StartTime = fixedTime(50)
		test.Name, test.Title, test.Tags = "", "", nil
		return test
	}
	if err := fx.db.Transaction(func(tx *gorm.DB) error {
		return upsertRunStartPlan(tx, suites, []*m.Test{planned("t-running"), planned("t-passed"), planned("t-fresh")}, time.Now())
	}); err != nil {
		t.Fatalf("plan: %v", err)
	}
	want := map[string]string{"t-running": "RUNNING", "t-passed": "PASSED", "t-fresh": "NOT_RUN"}
	for id, status := range want {
		var row struct {
			Status    string
			Name      string
			Tags      string
			StartedAt time.Time
		}
		if err := fx.db.Raw(`SELECT status, name, tags::text AS tags, started_at FROM tests WHERE run_id = ? AND id = ?`, runID, id).Scan(&row).Error; err != nil {
			t.Fatal(err)
		}
		if row.Status != status {
			t.Errorf("%s status = %s, want %s", id, row.Status, status)
		}
		if id != "t-fresh" && row.Name != "name-"+id {
			t.Errorf("%s name erased: %q", id, row.Name)
		}
		if id == "t-running" && row.Tags != `["keep"]` {
			t.Errorf("t-running tags erased: %s", row.Tags)
		}
		if id != "t-fresh" && !row.StartedAt.Equal(*fixedTime(5)) {
			t.Errorf("%s started_at = %v, want the earlier %v", id, row.StartedAt, fixedTime(5))
		}
	}
	// The attempts are untouched.
	var attempts int
	if err := fx.db.Raw(`SELECT count(*) FROM test_attempts WHERE run_id = ?`, runID).Scan(&attempts).Error; err != nil || attempts != 2 {
		t.Fatalf("attempts = %d (%v), want 2 untouched", attempts, err)
	}
}

func bigRunStart(runID string, n int) *events.ReportRunStartEventRequest {
	req := &events.ReportRunStartEventRequest{RunId: runID, Name: "run " + runID, ExecutionId: "exec-1"}
	const suites = 30
	for s := 0; s < suites; s++ {
		suite := &entities.TestSuiteRun{Id: fmt.Sprintf("suite-%s-%02d", runID, s), RunId: runID, Name: fmt.Sprintf("suite %d", s)}
		if s > 0 {
			suite.ParentSuiteId = fmt.Sprintf("suite-%s-%02d", runID, (s-1)/3)
		}
		for i := s; i < n; i += suites {
			suite.TestCases = append(suite.TestCases, &entities.TestCaseRun{
				Id: fmt.Sprintf("%s-test-%04d", runID, i), RunId: runID, Name: fmt.Sprintf("test %d", i), Status: common.TestStatus_NOT_RUN,
			})
		}
		req.TestSuites = append(req.TestSuites, suite)
	}
	return req
}

// A 3,000-test run.start is a handful of statements, not thousands: the statement count follows the
// number of 500-row chunks, and the run completes far below the 30 s AckWait.
func TestBulkRunStartScalesByChunks(t *testing.T) {
	fx := newPostgresFixture(t)
	ctx := context.Background()
	wire := func(runID string, n int) (int, time.Duration) {
		fx.rec.Reset()
		started := time.Now()
		if err := fx.repo.HandleRunStart(ctx, bigRunStart(runID, n)); err != nil {
			t.Fatalf("run.start %d tests: %v", n, err)
		}
		return len(fx.rec.WireStatements()), time.Since(started)
	}
	small, _ := wire("run-small", 30)
	big, elapsed := wire("run-big", 3000)
	t.Logf("MEASURE run.start 30 tests: wire=%d; 3000 tests: wire=%d in %v (local, ~0 ms RTT); at 3 ms RTT >= %v", small, big, elapsed, time.Duration(big)*3*time.Millisecond)
	if extra := big - small; extra > 6 {
		t.Fatalf("3000 tests need %d more statements than 30 tests, want at most 6 (chunks)", extra)
	}
	if big > 40 {
		t.Fatalf("3000-test run.start sent %d statements, want at most 40", big)
	}
	if elapsed > 5*time.Second {
		t.Fatalf("3000-test run.start took %v", elapsed)
	}
	var tests, planned, suites int
	if err := fx.db.Raw(`SELECT count(*), count(*) FILTER (WHERE status = 'NOT_RUN') FROM tests WHERE run_id = 'run-big'`).Row().Scan(&tests, &planned); err != nil {
		t.Fatalf("count run tests: %v", err)
	}
	if err := fx.db.Raw(`SELECT count(*) FROM suites WHERE run_id = 'run-big'`).Row().Scan(&suites); err != nil {
		t.Fatalf("count run suites: %v", err)
	}
	if tests != 3000 || planned != 3000 || suites != 30 {
		t.Fatalf("tests=%d planned=%d suites=%d, want 3000/3000/30", tests, planned, suites)
	}
	var total int
	if err := fx.db.Raw(`SELECT total FROM run_stats WHERE run_id = 'run-big'`).Row().Scan(&total); err != nil {
		t.Fatalf("read run stats total: %v", err)
	}
	if total != 3000 {
		t.Fatalf("run_stats.total = %d, want 3000", total)
	}
	// Redelivery is idempotent and also a handful of statements.
	again, _ := wire("run-big", 3000)
	if again > 40 {
		t.Fatalf("redelivered run.start sent %d statements", again)
	}
	if err := fx.db.Raw(`SELECT count(*) FROM tests WHERE run_id = 'run-big'`).Row().Scan(&tests); err != nil {
		t.Fatalf("count tests after redelivery: %v", err)
	}
	if tests != 3000 {
		t.Fatalf("redelivery changed the test count to %d", tests)
	}
}

// 64 goroutines write one run at the same time: bulk 3,000-test run.start (several copies, like
// redeliveries) and per-test begin/end events of planned and unplanned tests. Row locks are taken in
// the order runs, suites, tests, so nothing may deadlock (a 40P01 error) or stall.
func TestBulkRunStartDoesNotDeadlockWithPerTestEvents(t *testing.T) {
	fx := newPostgresFixture(t)
	const runID = "run-stress"
	const bulkWorkers = 4
	const workers = 64
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	suiteID := fmt.Sprintf("suite-%s-%02d", runID, 0)

	var wg sync.WaitGroup
	errs := make(chan error, workers)
	start := make(chan struct{})
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			<-start
			if w < bulkWorkers {
				if err := fx.repo.HandleRunStart(ctx, bigRunStart(runID, 3000)); err != nil {
					errs <- fmt.Errorf("run.start worker %d: %w", w, err)
				}
				return
			}
			// Planned tests spread over the whole id range, so the events collide with every chunk (a
			// test may be hit by two workers: both end it PASSED), plus unplanned tests.
			for i := 0; i < 12; i++ {
				testID := fmt.Sprintf("%s-test-%04d", runID, (w*47+i*251)%3000)
				if i >= 10 {
					testID = fmt.Sprintf("%s-extra-%d-%d", runID, w, i)
				}
				test := pgTest(runID, testID, suiteID, "RUNNING")
				begin := pgAttempt(runID, testID, "exec-1", 0, "RUNNING")
				if err := fx.repo.UpsertTestBegin(ctx, test, begin); err != nil {
					errs <- fmt.Errorf("begin %s: %w", testID, err)
					return
				}
				finished := time.Now().UTC().Truncate(time.Microsecond)
				end := pgTest(runID, testID, suiteID, "PASSED")
				end.EndTime = &finished
				endAttempt := pgAttempt(runID, testID, "exec-1", 0, "PASSED")
				endAttempt.EndTime = &finished
				if err := fx.repo.FinalizeTestEnd(ctx, end, endAttempt); err != nil {
					errs <- fmt.Errorf("end %s: %w", testID, err)
					return
				}
			}
		}(w)
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	if t.Failed() {
		return
	}

	var planned, passedPlanned, extra, passedExtra, notDone int
	if err := fx.db.Raw(`SELECT count(*) FILTER (WHERE id LIKE '%-test-%'),
	       count(*) FILTER (WHERE id LIKE '%-test-%' AND status = 'PASSED'),
	       count(*) FILTER (WHERE id LIKE '%-extra-%'),
	       count(*) FILTER (WHERE id LIKE '%-extra-%' AND status = 'PASSED'),
	       count(*) FILTER (WHERE status NOT IN ('PASSED', 'NOT_RUN'))
	  FROM tests WHERE run_id = ?`, runID).Row().Scan(&planned, &passedPlanned, &extra, &passedExtra, &notDone); err != nil {
		t.Fatal(err)
	}
	if planned != 3000 || extra != (workers-bulkWorkers)*2 || passedExtra != extra || notDone != 0 || passedPlanned == 0 {
		t.Fatalf("planned=%d (passed %d) extra=%d (passed %d) other=%d", planned, passedPlanned, extra, passedExtra, notDone)
	}
}

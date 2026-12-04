package postgres

import (
	"context"
	"fmt"
	"testing"
	"time"

	m "github.com/stanterprise/observer/internal/models"
	"github.com/stanterprise/proto-go/testsystem/v1/common"
	"github.com/stanterprise/proto-go/testsystem/v1/entities"
	"github.com/stanterprise/proto-go/testsystem/v1/events"
)

func runEndEvent(runID, executionID string) *events.TestRunEndEventRequest {
	return &events.TestRunEndEventRequest{RunId: runID, ExecutionId: executionID, FinalStatus: common.TestStatus_PASSED}
}

// runStartEvent builds a run.start event with one suite carrying n embedded tests.
func runStartEvent(runID, executionID string, n int) *events.ReportRunStartEventRequest {
	suite := &entities.TestSuiteRun{Id: "suite-" + runID, RunId: runID, Name: "root"}
	for i := 0; i < n; i++ {
		suite.TestCases = append(suite.TestCases, &entities.TestCaseRun{
			Id:     fmt.Sprintf("%s-test-%03d", runID, i),
			RunId:  runID,
			Name:   fmt.Sprintf("test %d", i),
			Status: common.TestStatus_NOT_RUN,
		})
	}
	return &events.ReportRunStartEventRequest{
		RunId:       runID,
		Name:        "run " + runID,
		ExecutionId: executionID,
		TestSuites:  []*entities.TestSuiteRun{suite},
	}
}

// Shared builders for the PostgreSQL integration tests. They mirror what the consumer
// handlers hand to the repository (see TestCaseRunToRelationalTest/TestCaseRunToRelationalAttempt).

func pgTest(runID, testID, suiteID, status string) *m.Test {
	zero := int32(0)
	timeout := int32(30000)
	started := time.Now().UTC().Truncate(time.Microsecond)
	test := &m.Test{
		ID:             testID,
		RunID:          runID,
		ExternalTestID: testID,
		Name:           "name-" + testID,
		Title:          "title-" + testID,
		Status:         status,
		StartTime:      &started,
		Metadata:       map[string]interface{}{},
		RetryCount:     &zero,
		RetryIndex:     &zero,
		Timeout:        &timeout,
	}
	if suiteID != "" {
		test.SuiteID = &suiteID
	}
	return test
}

func pgAttempt(runID, testID, executionID string, index int32, status string) *m.TestAttempt {
	started := time.Now().UTC().Truncate(time.Microsecond)
	return &m.TestAttempt{
		RunID:        runID,
		TestID:       testID,
		ExecutionID:  executionID,
		AttemptIndex: index,
		Status:       status,
		StartTime:    &started,
		Attachments:  []map[string]interface{}{},
	}
}

func pgSuite(runID, suiteID, status string) *m.Suite {
	return &m.Suite{
		ID:              suiteID,
		RunID:           runID,
		ExternalSuiteID: suiteID,
		Name:            "suite-" + suiteID,
		Status:          status,
		Type:            "SUITE",
		Metadata:        map[string]interface{}{},
	}
}

// TestStatementCounts pins how many statements each repository entry point sends to PostgreSQL:
// the processor is bound by client/server round trips (about 3 ms each against a remote server), so
// a handler that grows another statement is a throughput regression. "gorm" counts statements issued
// through GORM callbacks; "wire" counts every query pgx executed, including BEGIN/COMMIT, i.e. the
// round trips. Limits are upper bounds; the logged MEASURE lines show the exact numbers (before the
// rewrite: test.begin 5/7, test.end 10/12, failure/error 4/6, suite 2/4, run.end 11/13, run.start of
// one suite with one test 16/18 and with ten tests 43/45).
func TestStatementCounts(t *testing.T) {
	fx := newPostgresFixture(t)
	ctx := context.Background()
	const runID = "run-count"

	// Steady state: the run was started by run.start (run, execution, run_stats exist) and the
	// suite row exists. Parent rows are seeded explicitly because PostgreSQL enforces the FKs.
	if err := fx.repo.HandleRunStart(ctx, runStartEvent(runID, "exec-1", 0)); err != nil {
		t.Fatalf("seed run start: %v", err)
	}
	seedRunSuite(t, fx.db, runID, "suite-1")
	measure := func(name string, maxGorm, maxWire int, fn func() error) {
		t.Helper()
		fx.rec.Reset()
		if err := fn(); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		g, w := fx.rec.GormStatements(), fx.rec.WireStatements()
		t.Logf("MEASURE %-46s gorm=%2d wire=%2d", name, len(g), len(w))
		for i, s := range w {
			t.Logf("    wire[%d] %.110s", i, compactSQL(s))
		}
		if len(g) > maxGorm || len(w) > maxWire {
			t.Errorf("%s: %d GORM statements / %d wire queries, want at most %d / %d", name, len(g), len(w), maxGorm, maxWire)
		}
	}

	// Per-event writes: ONE statement, ONE round trip (no transaction).
	measure("test.begin (new test, parents exist)", 1, 1, func() error {
		return fx.repo.UpsertTestBegin(ctx, pgTest(runID, "test-1", "suite-1", "RUNNING"), pgAttempt(runID, "test-1", "exec-1", 0, "RUNNING"))
	})
	measure("test.begin (redelivery)", 1, 1, func() error {
		return fx.repo.UpsertTestBegin(ctx, pgTest(runID, "test-1", "suite-1", "RUNNING"), pgAttempt(runID, "test-1", "exec-1", 0, "RUNNING"))
	})
	measure("test.begin (retry 1, new attempt)", 1, 1, func() error {
		retry := int32(1)
		test := pgTest(runID, "test-1", "suite-1", "RUNNING")
		test.RetryIndex = &retry
		return fx.repo.UpsertTestBegin(ctx, test, pgAttempt(runID, "test-1", "exec-1", 1, "RUNNING"))
	})
	measure("test.begin (new test, run has no suite row)", 1, 1, func() error {
		return fx.repo.UpsertTestBegin(ctx, pgTest(runID, "test-2", "suite-missing", "RUNNING"), pgAttempt(runID, "test-2", "exec-1", 0, "RUNNING"))
	})

	end := func() error {
		finished := time.Now().UTC().Truncate(time.Microsecond)
		duration := int64(25)
		test := pgTest(runID, "test-1", "suite-1", "PASSED")
		test.EndTime = &finished
		test.Duration = &duration
		attempt := pgAttempt(runID, "test-1", "exec-1", 1, "PASSED")
		attempt.EndTime = &finished
		attempt.Duration = &duration
		steps, err := m.StepFromDocuments([]*m.StepDocument{{ID: "step-1", Title: "step"}})
		if err != nil {
			return err
		}
		attempt.Steps = steps
		attempt.StepsCount = 1
		return fx.repo.FinalizeTestEnd(ctx, test, attempt)
	}
	// The design allows two statements for test.end; the implementation needs one.
	measure("test.end (with steps)", 2, 2, end)
	measure("test.end (redelivery)", 2, 2, end)

	measure("test.failure", 1, 1, func() error {
		return fx.repo.AppendTestFailure(ctx, runID, "exec-1", "test-1", 1, &m.TestFailureDocument{FailureMessage: "boom"})
	})
	measure("test.error", 1, 1, func() error {
		return fx.repo.AppendTestError(ctx, runID, "exec-1", "test-1", 1, &m.TestErrorDocument{ErrorMessage: "oops"})
	})

	measure("suite.begin (new suite)", 1, 1, func() error {
		return fx.repo.UpsertSuite(ctx, pgSuite(runID, "suite-1", "RUNNING"))
	})
	measure("suite.end (existing suite)", 1, 1, func() error {
		suite := pgSuite(runID, "suite-1", "PASSED")
		finished := time.Now().UTC().Truncate(time.Microsecond)
		suite.EndTime = &finished
		return fx.repo.UpsertSuite(ctx, suite)
	})

	// The stats recompute: BEGIN, advisory lock, upsert, COMMIT.
	measure("RecomputeRunStats", 2, 4, func() error {
		return fx.repo.RecomputeRunStats(ctx, runID)
	})

	// Run-level events are rare (one per run): a regression guard, not a target.
	measure("run.end (existing run)", 9, 11, func() error {
		return fx.repo.HandleRunEnd(ctx, runEndEvent(runID, "exec-1"))
	})
	// run.start still writes its planned tests one by one inside one transaction (the bulk upsert
	// replaces that loop later), so the number grows with the tests: about 3 statements per test.
	for _, n := range []int{1, 10} {
		measure(fmt.Sprintf("run.start (1 suite, %d tests)", n), 14+3*n, 16+3*n, func() error {
			return fx.repo.HandleRunStart(ctx, runStartEvent(fmt.Sprintf("run-start-%d", n), "exec-1", n))
		})
	}
}

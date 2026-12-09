package postgres

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	m "github.com/stanterprise/observer/internal/models"
	"gorm.io/gorm"
)

func TestGetRun_ExcludesStepsFromAttemptQuery(t *testing.T) {
	repo := newTestRepository(t)
	ctx := context.Background()
	now := time.Now()
	if err := repo.db.Create(&m.TestRun{ID: "run-1", CreatedAt: now, UpdatedAt: now}).Error; err != nil {
		t.Fatalf("seed run: %v", err)
	}
	suiteID := "suite-1"
	if err := repo.db.Create(&m.Suite{ID: suiteID, RunID: "run-1", CreatedAt: now, UpdatedAt: now}).Error; err != nil {
		t.Fatalf("seed suite: %v", err)
	}
	if err := repo.db.Create(&m.Test{ID: "test-1", RunID: "run-1", SuiteID: &suiteID, Status: "PASSED", CreatedAt: now, UpdatedAt: now}).Error; err != nil {
		t.Fatalf("seed test: %v", err)
	}
	if err := repo.db.Create(&m.TestAttempt{
		ID: "attempt-1", RunID: "run-1", TestID: "test-1", AttemptIndex: 0, Status: "PASSED",
		Steps: stepPayload(t, []*m.StepDocument{{ID: "step-1", Title: "large detail omitted"}}),
	}).Error; err != nil {
		t.Fatalf("seed attempt: %v", err)
	}

	var attemptQuery string
	if err := repo.db.Callback().Query().After("gorm:query").Register("test:capture_attempt_query", func(tx *gorm.DB) {
		if tx.Statement.Table == "test_attempts" {
			attemptQuery = tx.Statement.SQL.String()
		}
	}); err != nil {
		t.Fatalf("register query callback: %v", err)
	}

	run, err := repo.GetRun(ctx, "run-1", false)
	if err != nil {
		t.Fatalf("GetRun failed: %v", err)
	}
	if run == nil || len(run.Suites) != 1 || len(run.Suites[0].Tests) != 1 || len(run.Suites[0].Tests[0].Attempts) != 1 {
		t.Fatalf("unexpected run details: %+v", run)
	}
	if run.Suites[0].Tests[0].Attempts[0].Steps != nil {
		t.Fatal("run overview unexpectedly hydrated attempt steps")
	}
	if attemptQuery == "" {
		t.Fatal("test_attempts query was not captured")
	}
	queryWithoutStepCount := strings.ReplaceAll(strings.ToLower(attemptQuery), "steps_count", "")
	if strings.Contains(queryWithoutStepCount, "steps") {
		t.Fatalf("run overview query selected steps: %s", attemptQuery)
	}
}

func TestGetRunSummary_ProjectsOutAttemptDiagnostics(t *testing.T) {
	repo := newTestRepository(t)
	ctx := context.Background()
	now := time.Now()
	if err := repo.db.Create(&m.TestRun{ID: "run-summary", CreatedAt: now, UpdatedAt: now}).Error; err != nil {
		t.Fatalf("seed run: %v", err)
	}
	suiteID := "suite-summary"
	if err := repo.db.Create(&m.Suite{ID: suiteID, RunID: "run-summary", Name: "Suite", Type: "FILE", CreatedAt: now, UpdatedAt: now}).Error; err != nil {
		t.Fatalf("seed suite: %v", err)
	}
	if err := repo.db.Create(&m.Test{
		ID: "test-summary", RunID: "run-summary", SuiteID: &suiteID, Title: "Test", Status: "FAILED",
		Tags: []string{"smoke"}, CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed test: %v", err)
	}
	if err := repo.db.Create(&m.TestAttempt{
		ID: "attempt-summary", RunID: "run-summary", TestID: "test-summary", AttemptIndex: 0, Status: "FAILED",
		Steps:       stepPayload(t, []*m.StepDocument{{ID: "step-1", Title: "large detail omitted"}}),
		Attachments: []map[string]interface{}{{"content": "large inline payload"}},
		StdOut:      []*m.OutputDocument{{Message: "large stdout payload"}},
		StdErr:      []*m.OutputDocument{{Message: "large stderr payload"}},
		StackTrace:  "large stack trace",
		CreatedAt:   now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed attempt: %v", err)
	}

	var attemptQuery string
	if err := repo.db.Callback().Query().After("gorm:query").Register("test:capture_summary_attempt_query", func(tx *gorm.DB) {
		if tx.Statement.Table == "test_attempts" {
			attemptQuery = tx.Statement.SQL.String()
		}
	}); err != nil {
		t.Fatalf("register query callback: %v", err)
	}

	run, err := repo.GetRunSummary(ctx, "run-summary")
	if err != nil {
		t.Fatalf("GetRunSummary failed: %v", err)
	}
	if run == nil || len(run.Suites) != 1 || len(run.Suites[0].Tests) != 1 {
		t.Fatalf("summary hierarchy missing: %+v", run)
	}
	test := run.Suites[0].Tests[0]
	if test.Title != "Test" || len(test.Tags) != 1 || len(test.Attempts) != 1 || test.Attempts[0].Status != "FAILED" {
		t.Fatalf("summary fields missing: %+v", test)
	}
	attempt := test.Attempts[0]
	if attempt.Steps != nil || len(attempt.Attachments) != 0 || len(attempt.StdOut) != 0 ||
		len(attempt.StdErr) != 0 || attempt.StackTrace != "" {
		t.Fatalf("summary loaded attempt diagnostics: %+v", attempt)
	}
	if !strings.Contains(strings.ToLower(attemptQuery), "select") {
		t.Fatalf("summary attempt query was not captured: %s", attemptQuery)
	}
	for _, diagnosticColumn := range []string{"steps", "attachments", "stdout", "stderr", "stack_trace", "metadata", "errors", "failures"} {
		if strings.Contains(strings.ToLower(attemptQuery), diagnosticColumn) {
			t.Fatalf("summary attempt query selected %q: %s", diagnosticColumn, attemptQuery)
		}
	}
}

func TestGetTestLoadsOnlyRequestedTestAttempts(t *testing.T) {
	repo := newTestRepository(t)
	ctx := context.Background()
	now := time.Now()
	if err := repo.db.Create(&m.TestRun{ID: "run-1", CreatedAt: now, UpdatedAt: now}).Error; err != nil {
		t.Fatalf("seed run: %v", err)
	}
	suiteID := "suite-1"
	if err := repo.db.Create(&m.Suite{ID: suiteID, RunID: "run-1", CreatedAt: now, UpdatedAt: now}).Error; err != nil {
		t.Fatalf("seed suite: %v", err)
	}
	if err := repo.db.Create(&[]m.Test{
		{ID: "test-requested", RunID: "run-1", SuiteID: &suiteID, Status: "PASSED", CreatedAt: now, UpdatedAt: now},
		{ID: "test-other", RunID: "run-1", SuiteID: &suiteID, Status: "PASSED", CreatedAt: now, UpdatedAt: now},
	}).Error; err != nil {
		t.Fatalf("seed tests: %v", err)
	}
	requestedSteps := stepPayload(t, []*m.StepDocument{{ID: "step-requested", Title: "requested"}})
	if err := repo.db.Create(&[]m.TestAttempt{
		m.TestAttempt{ID: "attempt-requested", RunID: "run-1", TestID: "test-requested", AttemptIndex: 0, Status: "PASSED", Steps: requestedSteps},
		m.TestAttempt{
			ID: "attempt-other", RunID: "run-1", TestID: "test-other", AttemptIndex: 0, Status: "PASSED",
			Steps: stepPayload(t, []*m.StepDocument{{ID: "step-other", Title: "must not be loaded"}}),
		},
	}).Error; err != nil {
		t.Fatalf("seed attempts: %v", err)
	}

	var attemptQuery string
	if err := repo.db.Callback().Query().After("gorm:query").Register("test:capture_requested_attempt_query", func(tx *gorm.DB) {
		if tx.Statement.Table == "test_attempts" {
			attemptQuery = tx.Statement.SQL.String()
		}
	}); err != nil {
		t.Fatalf("register query callback: %v", err)
	}

	test, err := repo.GetTest(ctx, "run-1", "test-requested")
	if err != nil {
		t.Fatalf("GetTest failed: %v", err)
	}
	if test == nil || test.ID != "test-requested" || len(test.Attempts) != 1 {
		t.Fatalf("unexpected test details: %+v", test)
	}
	if test.Attempts[0].Steps == nil {
		t.Fatal("requested test steps are missing")
	}
	var steps []m.StepDocument
	if err := json.Unmarshal(*test.Attempts[0].Steps, &steps); err != nil {
		t.Fatalf("decode requested test steps: %v", err)
	}
	if len(steps) != 1 || steps[0].ID != "step-requested" || steps[0].Title != "requested" {
		t.Fatalf("unexpected requested test steps: %+v", steps)
	}
	parts := strings.SplitN(strings.ToLower(attemptQuery), " where ", 2)
	if len(parts) != 2 || !strings.Contains(parts[1], "run_id = ") || !strings.Contains(parts[1], "test_id = ") {
		t.Fatalf("test attempt query is not scoped to the requested test: %s", attemptQuery)
	}
}

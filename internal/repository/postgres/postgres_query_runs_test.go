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
	now := time.Date(2026, 12, 1, 10, 0, 0, 123456000, time.UTC)
	if err := repo.db.Create(&m.TestRun{ID: "run-summary", CreatedAt: now, UpdatedAt: now}).Error; err != nil {
		t.Fatalf("seed run: %v", err)
	}
	suiteID := "suite-summary"
	if err := repo.db.Create(&m.Suite{ID: suiteID, RunID: "run-summary", Name: "Suite", Type: "FILE", CreatedAt: now, UpdatedAt: now}).Error; err != nil {
		t.Fatalf("seed suite: %v", err)
	}
	if err := repo.db.Create(&m.Test{
		ID: "test-summary", RunID: "run-summary", SuiteID: &suiteID, Title: "Test", Status: "PASSED",
		Tags: []string{"smoke"}, CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed test: %v", err)
	}
	if err := repo.db.Create(&m.TestAttempt{
		ID: "attempt-summary", RunID: "run-summary", TestID: "test-summary", AttemptIndex: 0, Status: "FAILED",
		ExpectedStatus: "failed", Outcome: "expected",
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
	if !run.UpdatedAt.Equal(now) {
		t.Fatalf("summary run updatedAt = %s, want %s", run.UpdatedAt, now)
	}
	test := run.Suites[0].Tests[0]
	if test.Title != "Test" || test.Status != "PASSED" || len(test.Tags) != 1 ||
		len(test.Attempts) != 1 || test.Attempts[0].Status != "FAILED" {
		t.Fatalf("summary fields missing: %+v", test)
	}
	attempt := test.Attempts[0]
	if attempt.ExpectedStatus != "failed" || attempt.Outcome != "expected" {
		t.Fatalf("summary outcome fields = %q/%q, want failed/expected", attempt.ExpectedStatus, attempt.Outcome)
	}
	if attempt.Steps != nil || len(attempt.Attachments) != 0 || len(attempt.StdOut) != 0 ||
		len(attempt.StdErr) != 0 || attempt.StackTrace != "" {
		t.Fatalf("summary loaded attempt diagnostics: %+v", attempt)
	}
	if !attempt.CreatedAt.Equal(now) || !attempt.UpdatedAt.Equal(now) {
		t.Fatalf("summary attempt timestamps = %s/%s, want %s/%s", attempt.CreatedAt, attempt.UpdatedAt, now, now)
	}
	if !strings.Contains(strings.ToLower(attemptQuery), "select") {
		t.Fatalf("summary attempt query was not captured: %s", attemptQuery)
	}
	for _, diagnosticColumn := range []string{"steps", "attachments", "stdout", "stderr", "stack_trace", "metadata", "errors", "failures"} {
		if strings.Contains(strings.ToLower(attemptQuery), diagnosticColumn) {
			t.Fatalf("summary attempt query selected %q: %s", diagnosticColumn, attemptQuery)
		}
	}
	for _, outcomeColumn := range []string{"expected_status", "outcome"} {
		if !strings.Contains(strings.ToLower(attemptQuery), outcomeColumn) {
			t.Fatalf("summary attempt query omitted %q: %s", outcomeColumn, attemptQuery)
		}
	}
}

func TestGetRunSummary_SelectsLatestExecutionUsingAttemptTimestamps(t *testing.T) {
	repo := newTestRepository(t)
	ctx := context.Background()
	startedAt := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	olderUpdatedAt := startedAt.Add(time.Minute)
	newerUpdatedAt := startedAt.Add(2 * time.Minute)
	olderStart := startedAt
	newerStart := startedAt.Add(time.Hour)
	if err := repo.db.Create(&m.TestRun{ID: "run-summary-latest", CreatedAt: startedAt, UpdatedAt: newerUpdatedAt}).Error; err != nil {
		t.Fatalf("seed run: %v", err)
	}
	suiteID := "suite-summary-latest"
	if err := repo.db.Create(&m.Suite{ID: suiteID, RunID: "run-summary-latest", CreatedAt: startedAt, UpdatedAt: startedAt}).Error; err != nil {
		t.Fatalf("seed suite: %v", err)
	}
	if err := repo.db.Create(&m.Test{
		ID: "test-summary-latest", RunID: "run-summary-latest", SuiteID: &suiteID,
		Status: "FAILED", CreatedAt: startedAt, UpdatedAt: startedAt,
	}).Error; err != nil {
		t.Fatalf("seed test: %v", err)
	}
	if err := repo.db.Create(&[]m.TestAttempt{
		{
			ID: "attempt-old-execution", RunID: "run-summary-latest", ExecutionID: "execution-old",
			TestID: "test-summary-latest", AttemptIndex: 0, Status: "PASSED",
			StartTime: &olderStart, CreatedAt: startedAt, UpdatedAt: olderUpdatedAt,
		},
		{
			ID: "attempt-new-execution", RunID: "run-summary-latest", ExecutionID: "execution-new",
			TestID: "test-summary-latest", AttemptIndex: 0, Status: "FAILED",
			ExpectedStatus: "failed", Outcome: "expected",
			StartTime: &newerStart, CreatedAt: newerStart, UpdatedAt: newerUpdatedAt,
		},
	}).Error; err != nil {
		t.Fatalf("seed attempts: %v", err)
	}

	run, err := repo.GetRunSummary(ctx, "run-summary-latest")
	if err != nil {
		t.Fatalf("GetRunSummary failed: %v", err)
	}
	if run == nil || len(run.Suites) != 1 || len(run.Suites[0].Tests) != 1 {
		t.Fatalf("summary hierarchy missing: %+v", run)
	}
	test := run.Suites[0].Tests[0]
	if test.Status != "PASSED" || test.LatestExecutionID != "execution-new" || len(test.Attempts) != 2 {
		t.Fatalf("summary selected wrong execution: status=%q attempts=%+v", test.Status, test.Attempts)
	}
}

func TestGetRunDetailVersionDetectsNonMaximumChildUpdates(t *testing.T) {
	repo := newTestRepository(t)
	ctx := context.Background()
	start := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	maxUpdatedAt := start.Add(time.Hour)
	if err := repo.db.Create(&m.TestRun{ID: "run-version", CreatedAt: start, UpdatedAt: maxUpdatedAt}).Error; err != nil {
		t.Fatalf("seed run: %v", err)
	}
	suiteID := "suite-version"
	if err := repo.db.Create(&m.Suite{ID: suiteID, RunID: "run-version", CreatedAt: start, UpdatedAt: maxUpdatedAt}).Error; err != nil {
		t.Fatalf("seed suite: %v", err)
	}
	if err := repo.db.Create(&[]m.Test{
		{ID: "test-version-old", RunID: "run-version", SuiteID: &suiteID, Status: "RUNNING", CreatedAt: start, UpdatedAt: start},
		{ID: "test-version-max", RunID: "run-version", SuiteID: &suiteID, Status: "RUNNING", CreatedAt: start, UpdatedAt: maxUpdatedAt},
	}).Error; err != nil {
		t.Fatalf("seed tests: %v", err)
	}

	before, exists, err := repo.GetRunDetailVersion(ctx, "run-version")
	if err != nil || !exists {
		t.Fatalf("GetRunDetailVersion before update = %q, %t, %v", before, exists, err)
	}
	if err := repo.db.Model(&m.Test{}).Where("run_id = ? AND id = ?", "run-version", "test-version-old").
		Update("updated_at", start.Add(30*time.Minute)).Error; err != nil {
		t.Fatalf("update non-maximum test: %v", err)
	}
	after, exists, err := repo.GetRunDetailVersion(ctx, "run-version")
	if err != nil || !exists {
		t.Fatalf("GetRunDetailVersion after update = %q, %t, %v", after, exists, err)
	}
	if after == before {
		t.Fatal("non-maximum child update did not change run detail version")
	}
}

func TestGetRunDetailVersionDetectsPostgresUpdatesWithoutTimestampChange(t *testing.T) {
	repo := newTestRepository(t)
	if repo.db.Dialector.Name() != "postgres" {
		t.Skip("PostgreSQL row versions are only available in PostgreSQL")
	}
	ctx := context.Background()
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	if err := repo.db.Create(&m.TestRun{ID: "run-version-xmin", CreatedAt: now, UpdatedAt: now}).Error; err != nil {
		t.Fatalf("seed run: %v", err)
	}
	suiteID := "suite-version-xmin"
	if err := repo.db.Create(&m.Suite{ID: suiteID, RunID: "run-version-xmin", CreatedAt: now, UpdatedAt: now}).Error; err != nil {
		t.Fatalf("seed suite: %v", err)
	}
	if err := repo.db.Create(&m.Test{
		ID: "test-version-xmin", RunID: "run-version-xmin", SuiteID: &suiteID, Status: "RUNNING",
		CreatedAt: now, UpdatedAt: now,
	}).Error; err != nil {
		t.Fatalf("seed test: %v", err)
	}

	before, _, err := repo.GetRunDetailVersion(ctx, "run-version-xmin")
	if err != nil {
		t.Fatalf("GetRunDetailVersion before update: %v", err)
	}
	if err := repo.db.Model(&m.Test{}).Where("run_id = ? AND id = ?", "run-version-xmin", "test-version-xmin").
		UpdateColumn("status", "PASSED").Error; err != nil {
		t.Fatalf("update status without timestamp: %v", err)
	}
	after, _, err := repo.GetRunDetailVersion(ctx, "run-version-xmin")
	if err != nil {
		t.Fatalf("GetRunDetailVersion after update: %v", err)
	}
	if after == before {
		t.Fatal("PostgreSQL row update without timestamp change did not change run detail version")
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
	retryIndex := int32(0)
	if err := repo.db.Create(&[]m.Test{
		{ID: "test-requested", RunID: "run-1", SuiteID: &suiteID, Status: "PASSED", RetryIndex: &retryIndex, CreatedAt: now, UpdatedAt: now},
		{ID: "test-other", RunID: "run-1", SuiteID: &suiteID, Status: "PASSED", CreatedAt: now, UpdatedAt: now},
	}).Error; err != nil {
		t.Fatalf("seed tests: %v", err)
	}
	requestedSteps := stepPayload(t, []*m.StepDocument{{ID: "step-requested", Title: "requested"}})
	if err := repo.db.Create(&[]m.TestAttempt{
		{
			ID: "attempt-old-execution", RunID: "run-1", ExecutionID: "execution-a-old",
			TestID: "test-requested", AttemptIndex: 0, Status: "PASSED",
			CreatedAt: now.Add(-time.Minute), UpdatedAt: now.Add(-time.Minute),
		},
		{
			ID: "attempt-requested", RunID: "run-1", ExecutionID: "execution-z-current",
			TestID: "test-requested", AttemptIndex: 0, Status: "FAILED",
			ExpectedStatus: "failed", Outcome: "expected", Steps: requestedSteps,
			CreatedAt: now, UpdatedAt: now,
		},
		{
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
	if test == nil || test.ID != "test-requested" || test.Status != "PASSED" ||
		test.LatestExecutionID != "execution-z-current" || len(test.Attempts) != 2 {
		t.Fatalf("unexpected test details: %+v", test)
	}
	if test.Attempts[1].Steps == nil {
		t.Fatal("requested test steps are missing")
	}
	var steps []m.StepDocument
	if err := json.Unmarshal(*test.Attempts[1].Steps, &steps); err != nil {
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

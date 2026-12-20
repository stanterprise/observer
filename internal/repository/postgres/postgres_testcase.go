package postgres

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"

	m "github.com/stanterprise/observer/internal/models"
	"github.com/stanterprise/observer/internal/repository"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// upsertRelationalTest merges one test of a run.start payload (the transitional per-test path of
// HandleRunStart, which still reads the row, merges in Go and saves the whole row). The read takes
// FOR NO KEY UPDATE so that a concurrent test.begin/test.end (a one-statement upsert) cannot slip in
// between the read and the save and be overwritten with stale values, and the insert is ON CONFLICT
// DO NOTHING so that a test created by a concurrent event is merged instead of failing the
// transaction with a duplicate key error.
func upsertRelationalTest(tx *gorm.DB, test *m.Test, now time.Time) error {
	for attempt := 0; attempt < 2; attempt++ {
		var stored m.Test
		err := tx.Clauses(clause.Locking{Strength: "NO KEY UPDATE"}).Where("run_id = ? AND id = ?", test.RunID, test.ID).First(&stored).Error
		if err == nil {
			hasAttempts, err := testHasAttempts(tx, test.RunID, test.ID)
			if err != nil {
				return err
			}
			return mergeStoredRelationalTest(tx, &stored, test, hasAttempts, now)
		}
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return fmt.Errorf("load relational test: %w", err)
		}
		if test.SuiteID == nil {
			return fmt.Errorf("suite id is required for new relational test")
		}
		if err := ensureRelationalSuiteExists(tx, test.RunID, *test.SuiteID, now); err != nil {
			return err
		}
		create := m.Test{
			ID:             test.ID,
			RunID:          test.RunID,
			ExternalTestID: test.ExternalTestID,
			SuiteID:        test.SuiteID,
			Name:           test.Name,
			Title:          test.Title,
			Description:    test.Description,
			Status:         test.Status,
			StartTime:      test.StartTime,
			EndTime:        test.EndTime,
			Duration:       test.Duration,
			Metadata:       test.Metadata,
			Tags:           test.Tags,
			Location:       test.Location,
			RetryCount:     test.RetryCount,
			RetryIndex:     test.RetryIndex,
			Timeout:        test.Timeout,
			UpdatedAt:      now,
			CreatedAt:      now,
		}
		result := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&create)
		if result.Error != nil {
			return fmt.Errorf("create relational test: %w", result.Error)
		}
		if result.RowsAffected > 0 {
			return nil
		}
		// A concurrent event created the test between the read and the insert: merge into it.
	}
	return fmt.Errorf("upsert relational test %s/%s: row is neither readable nor insertable", test.RunID, test.ID)
}

// testHasAttempts reports whether the test already has attempt rows. It is a statement of its own,
// issued after the test row was locked: it then sees every attempt that committed before the lock
// was granted, and no per-event statement can add one before this transaction ends (it has to
// update the locked test row first). A sub-select of the locking query would not do: when the lock
// had to wait, the re-evaluation of the row still uses the snapshot of the statement start.
func testHasAttempts(tx *gorm.DB, runID, testID string) (bool, error) {
	var exists bool
	err := tx.Raw(`SELECT EXISTS (SELECT 1 FROM test_attempts WHERE run_id = ? AND test_id = ?)`, runID, testID).Scan(&exists).Error
	if err != nil {
		return false, fmt.Errorf("check attempts of test %s/%s: %w", runID, testID, err)
	}
	return exists, nil
}

// mergeStoredRelationalTest merges the planned test of a run.start into the stored row (locked by
// the caller). hasAttempts tells whether the test already has attempts: its status is then derived
// from them (testAttemptUpsertSQL) and run.start leaves it alone.
func mergeStoredRelationalTest(tx *gorm.DB, stored *m.Test, test *m.Test, hasAttempts bool, now time.Time) error {
	if test.RunID != "" {
		stored.RunID = test.RunID
	}
	if test.ExternalTestID != "" {
		stored.ExternalTestID = test.ExternalTestID
	}
	if test.SuiteID != nil {
		stored.SuiteID = test.SuiteID
	}
	if test.Name != "" {
		stored.Name = test.Name
	}
	if test.Title != "" {
		stored.Title = test.Title
	}
	if test.Description != "" {
		stored.Description = test.Description
	}
	// Merge rules of postgres_merge.go: the status only moves forward (a run.start that is
	// redelivered, or applied after test events, must not reset a running or finished test), start
	// times take the earliest and end times the latest value. The status of a test that has attempts
	// is derived from them, never from the plan: a planned status could otherwise win over the
	// derived one (a terminal planned status such as SKIPPED over a PASSED attempt) and the end state
	// would depend on the order of run.start and the test events.
	if !hasAttempts {
		stored.Status = forwardStatus(stored.Status, test.Status)
	}
	if test.StartTime != nil && (stored.StartTime == nil || test.StartTime.Before(*stored.StartTime)) {
		stored.StartTime = test.StartTime
	}
	if test.EndTime != nil && (stored.EndTime == nil || test.EndTime.After(*stored.EndTime)) {
		stored.EndTime = test.EndTime
	}
	if test.Duration != nil {
		stored.Duration = test.Duration
	}
	if len(test.Metadata) > 0 {
		stored.Metadata = test.Metadata
	}
	if len(test.Tags) > 0 {
		stored.Tags = test.Tags
	}
	if test.Location != "" {
		stored.Location = test.Location
	}
	if test.RetryCount != nil {
		stored.RetryCount = test.RetryCount
	}
	if test.RetryIndex != nil && stored.RetryIndex == nil {
		// Only fills a missing value: the retry index of an existing test is owned by its attempts
		// (see testAttemptUpsertSQL), a planned test of a late run.start always carries index 0.
		stored.RetryIndex = test.RetryIndex
	}
	if test.Timeout != nil {
		stored.Timeout = test.Timeout
	}
	stored.UpdatedAt = now

	if err := tx.Save(stored).Error; err != nil {
		return fmt.Errorf("update relational test: %w", err)
	}
	return nil
}

// ensureRelationalSuiteExists creates the suite placeholder a new test needs (foreign key) unless
// the suite exists; the insert is ON CONFLICT DO NOTHING so that concurrent creators cannot collide.
func ensureRelationalSuiteExists(tx *gorm.DB, runID, suiteID string, now time.Time) error {
	placeholder := m.Suite{
		ID:              suiteID,
		RunID:           runID,
		ExternalSuiteID: suiteID,
		Status:          suitePlaceholderStatus,
		CreatedAt:       now,
		UpdatedAt:       now,
	}
	if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&placeholder).Error; err != nil {
		return fmt.Errorf("create placeholder suite: %w", err)
	}

	return nil
}

// aggregateTestAttemptStatuses derives a test's status from one execution's attempts. A framework
// outcome on the latest attempt takes precedence; older events retain the legacy status-based rule.
// It is the read-path rule and Go oracle for sqlAttemptAggregate, and sorts the slice it is given.
func aggregateTestAttemptStatuses(attempts []m.TestAttempt) string {
	if len(attempts) == 0 {
		return "NOT_RUN"
	}

	// Newest creation time and highest attempt index sort first.
	sort.Slice(attempts, func(i, j int) bool {
		if attempts[i].CreatedAt.Equal(attempts[j].CreatedAt) {
			return attempts[i].AttemptIndex > attempts[j].AttemptIndex
		}
		return attempts[i].CreatedAt.After(attempts[j].CreatedAt)
	})

	if status, ok := playwrightOutcomeStatus(attempts[0].Outcome, attempts[0].Status); ok {
		return status
	}
	if len(attempts) == 1 {
		return attempts[0].Status
	}

	latest := attempts[0].Status

	if latest == "PASSED" {
		isFlaky := false
		for _, attempt := range attempts[1:] {
			if attempt.Status == "FAILED" ||
				attempt.Status == "BROKEN" ||
				attempt.Status == "TIMEDOUT" ||
				attempt.Status == "INTERRUPTED" {
				isFlaky = true
				break
			}
		}

		if isFlaky {
			return "FLAKY"
		}
		return "PASSED"
	}

	allSame := true
	for _, attempt := range attempts[1:] {
		if attempt.Status != latest {
			allSame = false
			break
		}
	}
	if allSame {
		return latest
	}

	if len(attempts) > 1 && (latest == "UNKNOWN" || latest == "" || latest == "NOT_RUN" || latest == "SKIPPED") {
		return "UNKNOWN"
	}

	return latest
}

func playwrightOutcomeStatus(outcome, attemptStatus string) (string, bool) {
	switch outcome {
	case "expected":
		return "PASSED", true
	case "unexpected":
		if attemptStatus == "TIMEDOUT" {
			return "TIMEDOUT", true
		}
		return "FAILED", true
	case "flaky":
		return "FLAKY", true
	case "skipped":
		return "SKIPPED", true
	default:
		return "", false
	}
}

func latestExecutionAttemptSet(attempts []m.TestAttempt) ([]m.TestAttempt, string) {
	if len(attempts) == 0 {
		return nil, ""
	}

	type executionWindow struct {
		executionID string
		attempts    []m.TestAttempt
		latestAt    time.Time
		minIndex    int32
	}

	windows := make(map[string]*executionWindow, len(attempts))
	for _, attempt := range attempts {
		executionID := attempt.ExecutionID
		window, ok := windows[executionID]
		if !ok {
			window = &executionWindow{executionID: executionID, minIndex: attempt.AttemptIndex}
			windows[executionID] = window
		}
		window.minIndex = min(window.minIndex, attempt.AttemptIndex)
		window.attempts = append(window.attempts, attempt)

		candidate := latestAttemptTimestamp(attempt)
		if candidate.After(window.latestAt) {
			window.latestAt = candidate
		}
	}

	var selected *executionWindow
	for _, window := range windows {
		if selected == nil || window.latestAt.After(selected.latestAt) ||
			(window.latestAt.Equal(selected.latestAt) && (window.minIndex < selected.minIndex ||
				(window.minIndex == selected.minIndex && window.executionID < selected.executionID))) {
			selected = window
		}
	}

	return selected.attempts, selected.executionID
}

func latestAttemptTimestamp(attempt m.TestAttempt) time.Time {
	if !attempt.UpdatedAt.IsZero() {
		return attempt.UpdatedAt
	}
	if attempt.EndTime != nil {
		return *attempt.EndTime
	}
	if attempt.StartTime != nil {
		return *attempt.StartTime
	}
	if !attempt.CreatedAt.IsZero() {
		return attempt.CreatedAt
	}
	return time.Time{}
}

// AppendTestFailure adds a failure document to the specified test attempt.
func (r *PostgresRepository) AppendTestFailure(ctx context.Context, runID, executionID, testID string, attemptIndex int32, failure *m.TestFailureDocument) error {
	if err := repository.ValidateRunID(runID); err != nil {
		return err
	}
	if testID == "" {
		return fmt.Errorf("test id is required")
	}
	if failure == nil {
		return fmt.Errorf("failure is nil")
	}
	if err := r.ensureDB(); err != nil {
		return err
	}
	if err := r.appendAttemptDocument(ctx, appendFailureSQL, runID, executionID, testID, attemptIndex, failure); err != nil {
		return err
	}

	r.logger.Debug("test failure appended", "run_id", runID, "execution_id", executionID, "test_id", testID, "attempt_index", attemptIndex)
	return nil
}

// AppendTestError adds an error document to the specified test attempt.
func (r *PostgresRepository) AppendTestError(ctx context.Context, runID, executionID, testID string, attemptIndex int32, errorDoc *m.TestErrorDocument) error {
	if err := repository.ValidateRunID(runID); err != nil {
		return err
	}
	if testID == "" {
		return fmt.Errorf("test id is required")
	}
	if errorDoc == nil {
		return fmt.Errorf("error document is nil")
	}
	if err := r.ensureDB(); err != nil {
		return err
	}
	if err := r.appendAttemptDocument(ctx, appendErrorSQL, runID, executionID, testID, attemptIndex, errorDoc); err != nil {
		return err
	}

	r.logger.Debug("test error appended", "run_id", runID, "execution_id", executionID, "test_id", testID, "attempt_index", attemptIndex)
	return nil
}

package postgres

import (
	"context"
	"fmt"

	m "github.com/stanterprise/observer/internal/models"
	"github.com/stanterprise/observer/internal/repository"
)

// FinalizeTestEnd applies the terminal state of an attempt to the relational test row in ONE
// statement (testAttemptUpsertSQL): the test and attempt upsert including the steps replace, and
// the aggregated test status (FLAKY detection etc.) derived from the attempts of the execution.
//
// It does no run_stats work: the run totals are recomputed by RecomputeRunStats (see
// postgres_run_stats.go), which callers schedule per run instead of per test. The pre-existing
// quirk attempt.StepsCount = len(top-level steps) is set by the caller and stored as given.
func (r *PostgresRepository) FinalizeTestEnd(ctx context.Context, test *m.Test, attempt *m.TestAttempt) error {
	if test == nil {
		return fmt.Errorf("test is nil")
	}
	if attempt == nil {
		return fmt.Errorf("test attempt is nil")
	}
	if err := repository.ValidateRunID(test.RunID); err != nil {
		return err
	}
	if test.ID == "" {
		return fmt.Errorf("test id is required")
	}
	if err := r.ensureDB(); err != nil {
		return err
	}

	if err := r.upsertTestAttempt(ctx, test, attempt); err != nil {
		return err
	}

	r.logger.Debug("test end finalized", "run_id", test.RunID, "test_id", test.ID, "attempt_index", attempt.AttemptIndex, "status", attempt.Status)
	return nil
}

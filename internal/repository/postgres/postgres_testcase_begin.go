package postgres

import (
	"context"
	"fmt"

	m "github.com/stanterprise/observer/internal/models"
)

// UpsertTestBegin creates or updates the relational test row and its current attempt in ONE
// statement (testAttemptUpsertSQL): missing run/suite placeholders, the test row and the attempt
// row. It is commutative and idempotent: a redelivered or late begin never downgrades a test or an
// attempt that already progressed (see the merge rules in postgres_merge.go).
func (r *PostgresRepository) UpsertTestBegin(ctx context.Context, test *m.Test, attempt *m.TestAttempt) error {
	if test == nil {
		return fmt.Errorf("test is nil")
	}
	if attempt == nil {
		return fmt.Errorf("test attempt is nil")
	}
	if test.RunID == "" {
		return fmt.Errorf("test run id is required")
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

	r.logger.Debug("test begin upserted", "run_id", test.RunID, "test_id", test.ID, "attempt_index", attempt.AttemptIndex)
	return nil
}

package postgres

import (
	"context"
	"fmt"
	"time"

	m "github.com/stanterprise/observer/internal/models"
	"github.com/stanterprise/observer/internal/repository"
	"github.com/stanterprise/proto-go/testsystem/v1/events"
	"gorm.io/gorm"
)

// HandleRunEnd finalizes one execution of a run. It is idempotent (a redelivered run.end rewrites
// the same execution) and tolerates a missing run row: run.end may be applied before run.start, in
// which case a placeholder run is created (see postgres_merge.go) and run.start enriches it later.
// The run's stats are recomputed in the same transaction, under the run's advisory lock.
func (r *PostgresRepository) HandleRunEnd(ctx context.Context, event *events.TestRunEndEventRequest) error {
	runID, execution, err := prepareRunEnd(event)
	if err != nil {
		return err
	}
	if err := r.ensureDB(); err != nil {
		return err
	}

	now := time.Now()
	err = r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		return r.finalizeRunEndInTx(ctx, tx, runID, execution, now)
	})
	if err != nil {
		return err
	}

	r.logger.Debug("run end persisted", "run_id", execution.RunID, "execution_id", execution.ID, "status", execution.Status)
	return nil
}

// prepareRunEnd validates a run.end event and maps it to the execution row it finalizes.
func prepareRunEnd(event *events.TestRunEndEventRequest) (runID string, execution *m.RunExecution, err error) {
	if event == nil {
		return "", nil, fmt.Errorf("run end request is nil")
	}
	runFields := m.RunEndEventToTestRun(event)
	execution = m.RunEndEventToRunExecution(event)
	if execution == nil {
		return "", nil, fmt.Errorf("run end mapping produced nil execution")
	}
	if err := repository.ValidateRunID(runFields.ID); err != nil {
		return "", nil, err
	}
	return runFields.ID, execution, nil
}

// finalizeRunEndInTx is the body of HandleRunEnd, run inside the caller's transaction (also used by
// the run.end barrier, which holds its barrier row lock before calling it: lock order barrier row,
// run row, run advisory lock).
func (r *PostgresRepository) finalizeRunEndInTx(ctx context.Context, tx *gorm.DB, runID string, execution *m.RunExecution, now time.Time) error {
	// run.end before run.start (or a run that was never started) creates the placeholder run the
	// execution row references; run.start enriches it whenever it arrives. Either way the
	// transaction holds the run row lock from here on.
	if err := lockOrCreateRun(tx, runID, now); err != nil {
		return err
	}
	if err := upsertRunExecutionEnd(tx, execution, now); err != nil {
		return err
	}
	if err := refreshLogicalRunAggregate(tx, runID, now); err != nil {
		return err
	}

	// Same locking discipline as RecomputeRunStats: the run's advisory lock is taken before the
	// tests rows are read, so a concurrent recompute can never overwrite these numbers with a
	// staler snapshot.
	return r.recomputeRunStatsInTx(ctx, tx, runID, now)
}

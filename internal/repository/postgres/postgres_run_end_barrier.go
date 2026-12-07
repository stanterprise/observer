package postgres

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	m "github.com/stanterprise/observer/internal/models"
	"github.com/stanterprise/proto-go/testsystem/v1/events"
	"google.golang.org/protobuf/encoding/protojson"
	"gorm.io/gorm"
)

// sweepBatch bounds the number of stale barriers one FinalizeStaleRunEndBarriers call considers.
const sweepBatch = 100

// HandleRunEndMarker records the run.end marker of one partition for the barrier of
// (event.RunId, event.ExecutionId) and finalizes the execution when the markers of all
// partitionsExpected partitions have arrived. finalized is true only for the call that ran the
// finalize.
//
// Everything happens in ONE transaction:
//
//  1. the barrier row is upserted (keeping the first payload and first_marker_at); the upsert takes
//     the row lock, so the marker handlers of one execution are serialised and each sees the arrivals
//     committed by the previous ones (no two "last" arrivals can both see N-1);
//  2. the arrival of this partition is inserted (ON CONFLICT DO NOTHING: redelivery is idempotent);
//  3. if the barrier is still open and every partition has arrived, the body of HandleRunEnd runs in
//     the same transaction and finalized_at is set.
//
// The finalize and its flag commit together: a failure rolls back both, including this arrival, and
// the redelivered marker retries. A marker for an already finalized barrier only records its
// arrival. Locks are taken in the repository lock order extended by the barrier: barrier row, run
// row, run advisory lock.
func (r *PostgresRepository) HandleRunEndMarker(ctx context.Context, event *events.TestRunEndEventRequest, partition, partitionsExpected int) (finalized bool, err error) {
	runID, execution, err := prepareRunEnd(event)
	if err != nil {
		return false, err
	}
	if partitionsExpected < 1 || partition < 0 || partition >= partitionsExpected {
		return false, fmt.Errorf("run end marker of run %s: partition %d out of range [0, %d)", runID, partition, partitionsExpected)
	}
	if err := r.ensureDB(); err != nil {
		return false, err
	}
	payload, err := protojson.Marshal(event)
	if err != nil {
		return false, fmt.Errorf("marshal run end payload: %w", err)
	}

	now := time.Now()
	err = r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		finalized = false
		if !isPostgres(tx) {
			return errors.New("run end barriers require PostgreSQL")
		}

		var barrier struct{ FinalizedAt *time.Time }
		if err := tx.Raw(`INSERT INTO run_end_barriers (run_id, execution_id, partitions_expected, payload)
			VALUES (?, ?, ?, ?::jsonb)
			ON CONFLICT (run_id, execution_id) DO UPDATE SET partitions_expected = EXCLUDED.partitions_expected
			RETURNING finalized_at`,
			runID, execution.ID, partitionsExpected, string(payload)).Scan(&barrier).Error; err != nil {
			return fmt.Errorf("upsert run end barrier: %w", err)
		}
		if err := tx.Exec(`INSERT INTO run_end_barrier_arrivals (run_id, execution_id, "partition", arrived_at)
			VALUES (?, ?, ?, ?) ON CONFLICT DO NOTHING`, runID, execution.ID, partition, now).Error; err != nil {
			return fmt.Errorf("record run end arrival: %w", err)
		}
		if barrier.FinalizedAt != nil {
			return nil
		}

		var arrived int
		if err := tx.Raw(`SELECT count(*) FROM run_end_barrier_arrivals WHERE run_id = ? AND execution_id = ?`,
			runID, execution.ID).Scan(&arrived).Error; err != nil {
			return fmt.Errorf("count run end arrivals: %w", err)
		}
		if arrived < partitionsExpected {
			return nil
		}
		if err := r.finalizeBarrierInTx(ctx, tx, runID, execution, now, false); err != nil {
			return err
		}
		finalized = true
		return nil
	})
	if err != nil {
		return false, err
	}
	if finalized {
		r.logger.Info("run end barrier finalized", "run_id", runID, "execution_id", execution.ID,
			"partitions", partitionsExpected, "status", execution.Status)
	}
	return finalized, nil
}

// finalizeBarrierInTx runs the HandleRunEnd body and marks the (already locked) barrier finalized.
func (r *PostgresRepository) finalizeBarrierInTx(ctx context.Context, tx *gorm.DB, runID string, execution *m.RunExecution, now time.Time, partial bool) error {
	if err := r.finalizeRunEndInTx(ctx, tx, runID, execution, now); err != nil {
		return err
	}
	if err := tx.Exec(`UPDATE run_end_barriers SET finalized_at = now(), partial = ? WHERE run_id = ? AND execution_id = ?`,
		partial, runID, execution.ID).Error; err != nil {
		return fmt.Errorf("mark run end barrier finalized: %w", err)
	}
	return nil
}

// IsRunEndFinalized reports whether the run.end barrier of (runID, executionID) is finalized. It is
// one indexed primary-key lookup, used to detect events that arrive after their run ended.
func (r *PostgresRepository) IsRunEndFinalized(ctx context.Context, runID, executionID string) (bool, error) {
	if err := r.ensureDB(); err != nil {
		return false, err
	}
	if !isPostgres(r.db) {
		return false, nil
	}
	var finalized bool
	if err := r.db.WithContext(ctx).Raw(`SELECT EXISTS (SELECT 1 FROM run_end_barriers
		WHERE run_id = ? AND execution_id = ? AND finalized_at IS NOT NULL)`, runID, executionID).Scan(&finalized).Error; err != nil {
		return false, fmt.Errorf("look up run end barrier: %w", err)
	}
	return finalized, nil
}

// CountOpenRunEndBarriers returns the number of barriers that are not finalized yet.
func (r *PostgresRepository) CountOpenRunEndBarriers(ctx context.Context) (int, error) {
	if err := r.ensureDB(); err != nil {
		return 0, err
	}
	if !isPostgres(r.db) {
		return 0, nil
	}
	var n int
	if err := r.db.WithContext(ctx).Raw(`SELECT count(*) FROM run_end_barriers WHERE finalized_at IS NULL`).Scan(&n).Error; err != nil {
		return 0, fmt.Errorf("count open run end barriers: %w", err)
	}
	return n, nil
}

// FinalizeStaleRunEndBarriers finalizes the open barriers whose first marker is older than olderThan
// (database clock) with the payload stored by the first marker, flagging them partial. It covers a
// partially failed marker fan-out or a lost marker. Each barrier is finalized in its own transaction
// under its row lock, taken with SKIP LOCKED: a barrier that a marker handler or another sweeper is
// working on is left to it, and a barrier finalized in the meantime is skipped, so concurrent
// sweepers (replicas) finalize every barrier exactly once. It returns the number of barriers this
// call finalized; a failing barrier does not stop the others (the errors are joined).
func (r *PostgresRepository) FinalizeStaleRunEndBarriers(ctx context.Context, olderThan time.Duration) (int, error) {
	if err := r.ensureDB(); err != nil {
		return 0, err
	}
	if !isPostgres(r.db) {
		return 0, errors.New("run end barriers require PostgreSQL")
	}
	if olderThan < 0 {
		olderThan = 0
	}
	secs := olderThan.Seconds()

	var candidates []struct{ RunID, ExecutionID string }
	if err := r.db.WithContext(ctx).Raw(`SELECT run_id, execution_id FROM run_end_barriers
		WHERE finalized_at IS NULL AND first_marker_at <= now() - make_interval(secs => ?)
		ORDER BY first_marker_at LIMIT ?`, secs, sweepBatch).Scan(&candidates).Error; err != nil {
		return 0, fmt.Errorf("list stale run end barriers: %w", err)
	}

	var (
		n    int
		errs []error
	)
	for _, c := range candidates {
		if ctx.Err() != nil {
			errs = append(errs, ctx.Err())
			break
		}
		ok, err := r.finalizeStaleBarrier(ctx, c.RunID, c.ExecutionID, secs)
		if err != nil {
			errs = append(errs, fmt.Errorf("run %s execution %s: %w", c.RunID, c.ExecutionID, err))
			continue
		}
		if ok {
			n++
		}
	}
	return n, errors.Join(errs...)
}

func (r *PostgresRepository) finalizeStaleBarrier(ctx context.Context, runID, executionID string, secs float64) (finalized bool, err error) {
	var missing []int
	var expected int
	err = r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		finalized = false
		var row struct {
			PartitionsExpected int
			Payload            string
		}
		res := tx.Raw(`SELECT partitions_expected, payload::text AS payload FROM run_end_barriers
			WHERE run_id = ? AND execution_id = ? AND finalized_at IS NULL
			  AND first_marker_at <= now() - make_interval(secs => ?)
			FOR UPDATE SKIP LOCKED`, runID, executionID, secs).Scan(&row)
		if res.Error != nil {
			return fmt.Errorf("lock run end barrier: %w", res.Error)
		}
		if res.RowsAffected == 0 {
			return nil
		}

		var arrived []int
		if err := tx.Raw(`SELECT "partition" FROM run_end_barrier_arrivals WHERE run_id = ? AND execution_id = ?`,
			runID, executionID).Scan(&arrived).Error; err != nil {
			return fmt.Errorf("load run end arrivals: %w", err)
		}
		seen := make(map[int]bool, len(arrived))
		for _, p := range arrived {
			seen[p] = true
		}
		missing = missing[:0]
		for p := 0; p < row.PartitionsExpected; p++ {
			if !seen[p] {
				missing = append(missing, p)
			}
		}
		expected = row.PartitionsExpected

		var event events.TestRunEndEventRequest
		if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal([]byte(row.Payload), &event); err != nil {
			return fmt.Errorf("decode stored run end payload: %w", err)
		}
		_, execution, err := prepareRunEnd(&event)
		if err != nil {
			return err
		}
		if err := r.finalizeBarrierInTx(ctx, tx, runID, execution, time.Now(), len(missing) > 0); err != nil {
			return err
		}
		finalized = true
		return nil
	})
	if err != nil || !finalized {
		return false, err
	}
	if len(missing) > 0 {
		r.logger.Warn("run end barrier finalized without all markers",
			"run_id", runID, "execution_id", executionID, "partial", true,
			"partitions_expected", expected, "missing_count", len(missing), "missing_partitions", formatPartitions(missing))
	} else {
		r.logger.Info("run end barrier finalized by sweeper", "run_id", runID, "execution_id", executionID)
	}
	return true, nil
}

// formatPartitions renders a sorted partition list such as "3,17,40".
func formatPartitions(partitions []int) string {
	sorted := append([]int(nil), partitions...)
	sort.Ints(sorted)
	parts := make([]string, len(sorted))
	for i, p := range sorted {
		parts[i] = strconv.Itoa(p)
	}
	return strings.Join(parts, ",")
}

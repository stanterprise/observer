package mongodb

import (
	"context"
	"errors"
	"fmt"
	"time"

	m "github.com/stanterprise/observer/internal/models"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

// liveStepFlushBatchSize is the cursor batch size of a flush: large enough to
// stream a 20,000-step test in about ten round trips.
const liveStepFlushBatchSize = 2000

// liveStepFlushProjection leaves out the fields a flush never reads.
var liveStepFlushProjection = bson.D{{Key: "_id", Value: 0}, {Key: "b", Value: 0}, {Key: "ttl_at", Value: 0}}

func noRelease() {}

// LoadLiveSteps reads every step of the test attempt and rebuilds the step
// tree in one pass. The result marshals through m.StepFromDocuments to the same
// JSON the legacy read-modify-write buffer produced for the same events (apart
// from the createdAt/updatedAt wall-clock stamps). Siblings are in begin order,
// a step whose parent is missing becomes a root so nothing is lost, and there is
// no depth or size limit (20,000 steps and nesting deeper than 120 levels work).
//
// For tests that were in flight when the per-step buffer was introduced, the
// legacy live_step_buffers document of the same test attempt is read as well and
// the per-step documents are overlaid on it by step id (the per-step document
// wins), so no step is lost during the cutover.
//
// found reports whether anything was buffered for the attempt. When it is false
// the caller must not overwrite the persisted steps, because a redelivered
// test.end after DeleteLiveSteps finds nothing and must not replace the stored
// steps with an empty list.
//
// Heavy flushes, those with more than Options.HeavyFlushThreshold steps
// (default 2,000), are limited to Options.HeavyFlushConcurrency (default 2,
// HEAVY_FLUSH_CONCURRENCY) at a time; small flushes bypass the gate. A heavy
// flush holds its gate slot until release is called, because the caller's
// marshalling of the tree dominates the memory use. A waiter blocked on the
// gate returns an error as soon as ctx is done.
//
// release is never nil and is idempotent. It must be called on every path,
// including when err is not nil (it is then a no-op), so defer it right after
// the call.
//
// Call sequence of a test.end handler (the equivalent of the legacy
// Prepare → build → persist → Delete, with Reset on error):
//
//	steps, found, release, err := repo.LoadLiveSteps(ctx, key)
//	if err != nil {
//		return err
//	}
//	defer release()
//	if found {
//		attempt.StepsCount = int32(len(steps)) // top-level steps, as before
//		raw, err := m.StepFromDocuments(steps)
//		if err != nil {
//			return err // nothing to reset: the buffer was not modified
//		}
//		attempt.Steps = raw
//	}
//	if err := pg.FinalizeTestEnd(ctx, test, attempt); err != nil {
//		return err // the buffer is kept; a redelivered test.end flushes it again
//	}
//	release() // free the heavy-flush slot before the delete round trip
//	if found {
//		return repo.DeleteLiveSteps(ctx, key) // only after the commit; the TTL is the backstop
//	}
//
// FlushLiveSteps wraps exactly this protocol.
func (r *MongoRepository) LoadLiveSteps(ctx context.Context, key LiveStepKey) (steps []*m.StepDocument, found bool, release func(), err error) {
	if err = key.validate(); err != nil {
		return nil, false, noRelease, err
	}
	if r.steps == nil {
		return nil, false, noRelease, errLiveStepsNotConfigured
	}

	started := time.Now()

	// The legacy document read is independent of the per-step cursor, so it
	// overlaps with it instead of adding a round trip to every flush.
	legacyCtx, cancelLegacy := context.WithCancel(ctx)
	defer cancelLegacy()
	legacyDone := make(chan legacyBufferResult, 1)
	go func() { legacyDone <- r.readLegacyBuffer(legacyCtx, key) }()

	var (
		releaseGate func()
		gateWait    time.Duration
	)
	defer func() {
		if err != nil && releaseGate != nil {
			releaseGate()
		}
	}()
	acquireGate := func() error {
		if releaseGate != nil {
			return nil
		}
		waitStarted := time.Now()
		acquired, gateErr := r.gate.acquire(ctx)
		if gateErr != nil {
			return fmt.Errorf("wait for heavy flush slot: %w", gateErr)
		}
		releaseGate = acquired
		gateWait = time.Since(waitStarted)
		return nil
	}

	nodes, err := r.readLiveStepNodes(ctx, key, acquireGate)
	if err != nil {
		return nil, false, noRelease, err
	}

	legacy := <-legacyDone
	if legacy.err != nil {
		return nil, false, noRelease, legacy.err
	}

	legacySteps := 0
	if legacy.buffer != nil {
		legacySteps = countSteps(legacy.buffer.Steps)
	}
	total := len(nodes) + legacySteps
	if total > r.opts.HeavyFlushThreshold {
		if err = acquireGate(); err != nil {
			return nil, false, noRelease, err
		}
	}

	found = len(nodes) > 0 || legacy.buffer != nil
	if !found {
		return nil, false, noRelease, nil
	}

	tree := newStepTree(total)
	if legacy.buffer != nil {
		tree.seed(legacy.buffer.Steps)
	}
	for _, node := range nodes {
		tree.add(node)
	}
	steps = tree.roots
	if steps == nil {
		steps = []*m.StepDocument{}
	}

	release = noRelease
	if releaseGate != nil {
		release = releaseGate
	}

	attrs := []any{
		"run_id", key.RunID,
		"execution_id", key.ExecutionID,
		"test_id", key.TestID,
		"attempt", key.AttemptIndex,
		"steps", total,
		"legacy_steps", legacySteps,
		"duration", time.Since(started),
	}
	if releaseGate != nil {
		r.logger.Info("heavy live step flush loaded", append(attrs, "gate_wait", gateWait)...)
	} else {
		r.logger.Debug("live steps loaded", attrs...)
	}
	return steps, true, release, nil
}

// readLiveStepNodes streams the attempt's step documents in begin order and
// converts each to a StepDocument. onHeavy runs once, as soon as the count
// passes the heavy-flush threshold and before the rest of the tree is read.
func (r *MongoRepository) readLiveStepNodes(ctx context.Context, key LiveStepKey, onHeavy func() error) ([]*m.StepDocument, error) {
	cursor, err := r.steps.Find(ctx,
		bson.D{{Key: "b", Value: key.BufferKey()}},
		options.Find().
			SetSort(bson.D{{Key: "o", Value: 1}}).
			SetBatchSize(liveStepFlushBatchSize).
			SetProjection(liveStepFlushProjection),
	)
	if err != nil {
		return nil, fmt.Errorf("find live steps: %w", err)
	}
	defer r.closeCursor(ctx, cursor)

	nodes := make([]*m.StepDocument, 0, 64)
	heavy := false
	for cursor.Next(ctx) {
		var doc m.LiveStepDocument
		if err := cursor.Decode(&doc); err != nil {
			return nil, fmt.Errorf("decode live step: %w", err)
		}
		nodes = append(nodes, stepFromLiveDocument(key, &doc))

		if !heavy && len(nodes) > r.opts.HeavyFlushThreshold {
			heavy = true
			if err := onHeavy(); err != nil {
				return nil, err
			}
		}
	}
	if err := cursor.Err(); err != nil {
		return nil, fmt.Errorf("read live steps: %w", err)
	}
	return nodes, nil
}

// closeCursor releases the server-side cursor even when ctx is already done.
func (r *MongoRepository) closeCursor(ctx context.Context, cursor *mongo.Cursor) {
	closeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := cursor.Close(closeCtx); err != nil {
		r.logger.Debug("failed to close live steps cursor", "error", err)
	}
}

type legacyBufferResult struct {
	buffer *m.LiveStepBufferDocument
	err    error
}

// readLegacyBuffer loads the legacy live_step_buffers document of the same test
// attempt, if there is one.
func (r *MongoRepository) readLegacyBuffer(ctx context.Context, key LiveStepKey) legacyBufferResult {
	if r.collection == nil {
		return legacyBufferResult{}
	}

	var buffer m.LiveStepBufferDocument
	err := r.collection.FindOne(ctx, bson.D{
		{Key: "_id", Value: liveStepBufferID(key.RunID, key.ExecutionID, key.TestID)},
		{Key: "attempt_index", Value: key.AttemptIndex},
	}).Decode(&buffer)
	if errors.Is(err, mongo.ErrNoDocuments) {
		return legacyBufferResult{}
	}
	if err != nil {
		return legacyBufferResult{err: fmt.Errorf("read legacy live step buffer: %w", err)}
	}
	return legacyBufferResult{buffer: &buffer}
}

// FlushLiveSteps runs the complete flush protocol for a test.end: it loads the
// attempt's steps, hands them to persist (which writes them to the relational
// store), and deletes the buffer only when persist succeeded. persist is always
// called, with found=false when nothing was buffered, so the caller can still
// finalize the test; it must not overwrite persisted steps in that case.
//
// The heavy-flush gate slot is released as soon as persist returns, on every
// path. A persist error is returned as is and keeps the buffer, so a redelivered
// event flushes it again; a delete error is returned wrapped for the same
// reason (the flush is idempotent and rewrites the same JSON).
func (r *MongoRepository) FlushLiveSteps(ctx context.Context, key LiveStepKey, persist func(steps []*m.StepDocument, found bool) error) error {
	if persist == nil {
		return fmt.Errorf("%w: persist is required", ErrInvalidArgument)
	}

	steps, found, release, err := r.LoadLiveSteps(ctx, key)
	if err != nil {
		return err
	}
	defer release()

	if err := persist(steps, found); err != nil {
		return err
	}
	release()

	if !found {
		return nil
	}
	if err := r.DeleteLiveSteps(ctx, key); err != nil {
		return fmt.Errorf("delete live steps after flush: %w", err)
	}
	return nil
}

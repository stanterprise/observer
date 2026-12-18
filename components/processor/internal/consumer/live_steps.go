package consumer

import (
	"context"

	"github.com/stanterprise/observer/components/processor/internal/repository/mongodb"
	m "github.com/stanterprise/observer/internal/models"
)

// liveStepStore is the part of the MongoDB live step buffer the handlers use.
// *mongodb.MongoRepository implements it.
type liveStepStore interface {
	UpsertLiveStepBegin(ctx context.Context, key mongodb.LiveStepKey, step *m.StepDocument, ordinal uint64) error
	UpsertLiveStepEnd(ctx context.Context, key mongodb.LiveStepKey, end mongodb.LiveStepEnd, ordinal uint64) error
	RefreshLiveStepsTTL(ctx context.Context, key mongodb.LiveStepKey) error
	FlushLiveSteps(ctx context.Context, key mongodb.LiveStepKey, persist func(steps []*m.StepDocument, found bool) error) error
}

var _ liveStepStore = (*mongodb.MongoRepository)(nil)

// streamOrdinal is the ordinal of a step document: the stream sequence of the
// message being handled, which is stable across redelivery. Outside of a
// message dispatch there is none and 0 is used.
func streamOrdinal(ctx context.Context) uint64 {
	meta, _ := MetaFromContext(ctx)
	return meta.StreamSeq
}

// touchLiveSteps extends the TTL of a test attempt's step documents. The
// repository rate-limits the actual refresh. A failure only costs the early
// steps of a very long test their expiry margin, so it never fails the event.
func (c *NATSConsumer) touchLiveSteps(ctx context.Context, key mongodb.LiveStepKey) {
	if err := c.bufferRepo.RefreshLiveStepsTTL(ctx, key); err != nil {
		c.logger.Warn("failed to refresh live step ttl",
			"run_id", key.RunID, "test_id", key.TestID, "attempt", key.AttemptIndex, "error", err)
	}
}

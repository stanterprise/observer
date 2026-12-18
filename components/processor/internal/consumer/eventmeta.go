package consumer

import (
	"context"
	"time"
)

// LegacyPartition is the EventMeta.Partition of messages that arrived on the
// unpartitioned legacy subjects.
const LegacyPartition = -1

// EventMeta describes the delivery of the message a handler is processing. It
// travels in the handler context (see MetaFromContext) so handler signatures
// stay unchanged.
type EventMeta struct {
	// StreamSeq is the JetStream stream sequence of the message. It grows
	// monotonically per partition and tells a handler which of two events
	// of the same test was published first.
	StreamSeq uint64
	// Delivered is the delivery count: 1 on the first delivery.
	Delivered uint64
	// Partition is the partition the message was consumed from, or
	// LegacyPartition for the legacy subject scheme.
	Partition int
	// Timestamp is the publish time recorded in the event envelope.
	Timestamp time.Time
}

type eventMetaKey struct{}

// WithEventMeta returns a context carrying meta.
func WithEventMeta(ctx context.Context, meta EventMeta) context.Context {
	return context.WithValue(ctx, eventMetaKey{}, meta)
}

// MetaFromContext returns the delivery metadata of the event being handled.
// ok is false outside of a message dispatch.
func MetaFromContext(ctx context.Context) (EventMeta, bool) {
	meta, ok := ctx.Value(eventMetaKey{}).(EventMeta)
	return meta, ok
}

func (m EventMeta) legacy() bool { return m.Partition == LegacyPartition }

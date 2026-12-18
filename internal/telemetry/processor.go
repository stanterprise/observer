package telemetry

import (
	"context"
	"math"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

// Outcomes of handling one message: the result label of
// observer_processor_messages_total.
const (
	ResultOK      = "ok"      // handled and acknowledged
	ResultNak     = "nak"     // negatively acknowledged, redelivered later
	ResultDLQ     = "dlq"     // published to the dead-letter stream
	ResultTerm    = "term"    // terminated without redelivery
	ResultSkipped = "skipped" // acknowledged without doing work
)

// Outcomes shared by several metrics: the result label of
// observer_processor_stats_recompute_total, observer_processor_mongo_ops_total
// and observer_ingestion_publish_total.
const (
	ResultError     = "error"     // the operation failed
	ResultDuplicate = "duplicate" // the broker dropped the message as a duplicate
)

// Failure classes of a negative acknowledgement: the class label of
// observer_processor_naks_total.
const (
	NakClassData  = "data"  // constraint violation or unexpected state
	NakClassInfra = "infra" // dependency outage: connection, timeout, pool, deadlock
)

// Reasons a message is dead-lettered: the reason label of
// observer_processor_dlq_total.
const (
	DLQPermanent = "permanent" // malformed message, never retryable
	DLQExhausted = "exhausted" // a data failure that used up its retries
)

// LegacyPartition is the partition value reported for the legacy
// (non-partitioned) consumer.
const LegacyPartition = -1

// MaxPartitions is the number of partitions whose lag is tracked: partition
// ids 0 to MaxPartitions-1 plus LegacyPartition. Other values are ignored, so
// a misbehaving caller cannot grow the label space.
const MaxPartitions = 1024

// Indexes of the secondary labels of ProcessorMetrics.types.
const (
	typeResult = iota
	typeClass
	typeReason
)

// Index of the result label of ProcessorMetrics.mongoOps.
const mongoOpResult = 0

var (
	processorResults = []string{ResultOK, ResultNak, ResultDLQ, ResultTerm, ResultSkipped}
	nakClasses       = []string{NakClassData, NakClassInfra}
	dlqReasons       = []string{DLQPermanent, DLQExhausted}
	errorResults     = []string{ResultOK, ResultError}
	partialValues    = []string{"true", "false"}
)

// Bucket boundaries, in seconds unless noted otherwise.
var (
	handlerBuckets = []float64{0.001, 0.0025, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30}
	ageBuckets     = []float64{0.01, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60, 120, 300, 900, 1800, 3600}
	statsBuckets   = []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60}
	dbOpBuckets    = []float64{0.0005, 0.001, 0.0025, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10}
	flushBuckets   = []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30}
	// Steps per flush and bytes per flush are counts, not seconds.
	stepBuckets = []float64{1, 10, 50, 100, 250, 500, 1000, 2500, 5000, 10000, 25000, 50000, 100000}
	byteBuckets = []float64{
		1 << 10, 4 << 10, 16 << 10, 64 << 10, 256 << 10, 1 << 20, 4 << 20, 16 << 20, 64 << 20, 256 << 20, 1 << 30,
	}
)

// processorInstruments are the synchronous instruments of the processor. The
// gauges are observable and live on ProcessorMetrics itself.
type processorInstruments struct {
	messages               metric.Int64Counter
	handlerDuration        metric.Float64Histogram
	eventAge               metric.Float64Histogram
	redeliveries           metric.Int64Counter
	naks                   metric.Int64Counter
	dlq                    metric.Int64Counter
	lateEvents             metric.Int64Counter
	partitionMismatch      metric.Int64Counter
	barrierFinalized       metric.Int64Counter
	statsRecomputeDuration metric.Float64Histogram
	statsRecompute         metric.Int64Counter
	mongoOpDuration        metric.Float64Histogram
	mongoOps               metric.Int64Counter
	flushSteps             metric.Int64Histogram
	flushBytes             metric.Int64Histogram
	flushDuration          metric.Float64Histogram
	pgOpDuration           metric.Float64Histogram
}

// ProcessorMetrics instruments the event processor. Obtain it with Processor.
//
// Every method is safe for concurrent use, tolerates a nil receiver and does
// nothing but update a few atomics until Setup has been called (and again after
// Shutdown). The recording methods do not allocate.
//
// Event types and operation names are used as label values. Each accepts at
// most 128 distinct values; further values are reported as "other", and an
// empty value as "unknown". Closed-set labels (result, class, reason) report
// values outside their set as "other".
type ProcessorMetrics struct {
	inst atomic.Pointer[processorInstruments]

	types       *labelTable // type: result, class, reason
	mongoOps    *labelTable // op: result
	pgOps       *labelTable // op
	partial     enumAttrs   // partial
	statsResult enumAttrs   // result

	workers        gaugeValue
	inflight       gaugeValue
	barrierPending gaugeValue
	statsDirtyRuns gaugeValue
	heavyWaiters   gaugeValue
	lag            partitionLag
}

func newProcessorMetrics() *ProcessorMetrics {
	return &ProcessorMetrics{
		types: newLabelTable("type",
			enum{key: "result", values: processorResults},
			enum{key: "class", values: nakClasses},
			enum{key: "reason", values: dlqReasons}),
		mongoOps:    newLabelTable("op", enum{key: "result", values: errorResults}),
		pgOps:       newLabelTable("op"),
		partial:     newEnumAttrs("partial", partialValues),
		statsResult: newEnumAttrs("result", errorResults),
	}
}

// install creates the instruments on meter and makes them live.
func (p *ProcessorMetrics) install(meter metric.Meter) error {
	b := &builder{meter: meter}
	in := &processorInstruments{
		messages: b.counter("observer_processor_messages",
			"Messages handled by the processor, by event type and result."),
		handlerDuration: b.seconds("observer_processor_handler_duration",
			"Time spent handling one message, by event type.", handlerBuckets),
		eventAge: b.seconds("observer_processor_event_age",
			"Age of an event (now minus its envelope timestamp) when handling starts.", ageBuckets),
		redeliveries: b.counter("observer_processor_redeliveries",
			"Messages delivered to the processor more than once."),
		naks: b.counter("observer_processor_naks",
			"Messages negatively acknowledged for redelivery, by failure class (data or infra)."),
		dlq: b.counter("observer_processor_dlq",
			"Messages sent to the dead-letter stream, by reason (permanent or exhausted)."),
		lateEvents: b.counter("observer_processor_late_events",
			"Events that arrived after the run-end barrier of their run had finalized."),
		partitionMismatch: b.counter("observer_processor_partition_mismatch",
			"Messages whose partition key hashes to a different partition than their subject."),
		barrierFinalized: b.counter("observer_processor_barrier_finalized",
			"Run-end barriers finalized, by whether the finalization was partial."),
		statsRecomputeDuration: b.seconds("observer_processor_stats_recompute_duration",
			"Time spent recomputing run statistics.", statsBuckets),
		statsRecompute: b.counter("observer_processor_stats_recompute",
			"Run statistics recomputations, by result."),
		mongoOpDuration: b.seconds("observer_processor_mongo_op_duration",
			"Duration of MongoDB operations, by operation.", dbOpBuckets),
		mongoOps: b.counter("observer_processor_mongo_ops",
			"MongoDB operations, by operation and result."),
		flushSteps: b.sizes("observer_processor_flush_steps",
			"Steps written by one flush of buffered test steps.", stepBuckets),
		flushBytes: b.sizes("observer_processor_flush_bytes",
			"Bytes written by one flush of buffered test steps.", byteBuckets),
		flushDuration: b.seconds("observer_processor_flush_duration",
			"Time spent on one flush of buffered test steps.", flushBuckets),
		pgOpDuration: b.seconds("observer_processor_pg_op_duration",
			"Duration of PostgreSQL statements and transactions, by operation.", dbOpBuckets),
	}

	b.valueGauge("observer_processor_inflight_handlers",
		"Handlers currently running.", &p.inflight)
	b.valueGauge("observer_processor_workers",
		"Configured number of concurrent handler slots.", &p.workers)
	b.valueGauge("observer_processor_barrier_pending",
		"Run-end barriers that have not finalized yet.", &p.barrierPending)
	b.valueGauge("observer_processor_stats_dirty_runs",
		"Runs whose statistics are waiting for a recomputation.", &p.statsDirtyRuns)
	b.valueGauge("observer_processor_heavy_flush_waiters",
		"Flushes waiting for a heavy-flush slot.", &p.heavyWaiters)
	b.gauge("observer_processor_pending_messages",
		"Messages not yet delivered to the processor, by partition (-1 is the legacy consumer).",
		func(o metric.Int64Observer) { p.lag.observe(o, false) })
	b.gauge("observer_processor_ack_pending_messages",
		"Messages delivered to the processor and not yet acknowledged, by partition (-1 is the legacy consumer).",
		func(o metric.Int64Observer) { p.lag.observe(o, true) })

	if err := b.err(); err != nil {
		return err
	}
	p.inst.Store(in)
	return nil
}

// uninstall turns the recording methods back into no-ops.
func (p *ProcessorMetrics) uninstall() { p.inst.Store(nil) }

func (p *ProcessorMetrics) live() *processorInstruments {
	if p == nil {
		return nil
	}
	return p.inst.Load()
}

// MessageHandled records the outcome of handling one message: it counts the
// message by eventType and result (one of the Result* constants) and records
// d in the handler duration histogram. A negative d skips the histogram, for
// messages that were never handed to a handler.
func (p *ProcessorMetrics) MessageHandled(eventType, result string, d time.Duration) {
	in := p.live()
	if in == nil {
		return
	}
	ctx := context.Background()
	e := p.types.get(eventType)
	in.messages.Add(ctx, 1, e.with[typeResult].pick(result).add...)
	if d >= 0 {
		in.handlerDuration.Record(ctx, d.Seconds(), e.only.rec...)
	}
}

// HandlerStarted increments the in-flight handlers gauge. Pair it with
// HandlerFinished.
func (p *ProcessorMetrics) HandlerStarted() {
	if p != nil {
		p.inflight.add(1)
	}
}

// HandlerFinished decrements the in-flight handlers gauge.
func (p *ProcessorMetrics) HandlerFinished() {
	if p != nil {
		p.inflight.add(-1)
	}
}

// SetWorkers sets the configured number of concurrent handler slots. It also
// makes the in-flight handlers gauge report, so that an idle processor shows 0
// rather than no series.
func (p *ProcessorMetrics) SetWorkers(n int) {
	if p != nil {
		p.workers.set(int64(n))
		p.inflight.markUsed()
	}
}

// EventAge records how old an event is when its handling starts, given the
// timestamp of its envelope. A zero timestamp is ignored and a timestamp in the
// future (clock skew between hosts) counts as age zero.
func (p *ProcessorMetrics) EventAge(eventType string, envelopeTime time.Time) {
	in := p.live()
	if in == nil || envelopeTime.IsZero() {
		return
	}
	in.eventAge.Record(context.Background(), seconds(time.Since(envelopeTime)), p.types.get(eventType).only.rec...)
}

// SetPartitionLag stores the latest lag sample of a partition: the messages
// not yet delivered (pending) and the messages delivered but not acknowledged
// (ackPending). The values are reported by observer_processor_pending_messages
// and observer_processor_ack_pending_messages until they are replaced or
// cleared. Use LegacyPartition for the legacy consumer. Partitions outside
// LegacyPartition..MaxPartitions-1 are ignored.
func (p *ProcessorMetrics) SetPartitionLag(partition int, pending, ackPending uint64) {
	if p != nil {
		p.lag.set(partition, pending, ackPending)
	}
}

// ClearPartitionLag stops reporting the lag of a partition. Call it when the
// consumer of the partition stops, otherwise its last sample is reported
// forever.
func (p *ProcessorMetrics) ClearPartitionLag(partition int) {
	if p != nil {
		p.lag.clear(partition)
	}
}

// Redelivered counts a message that was delivered to the processor more than
// once.
func (p *ProcessorMetrics) Redelivered(eventType string) {
	if in := p.live(); in != nil {
		in.redeliveries.Add(context.Background(), 1, p.types.get(eventType).only.add...)
	}
}

// Nak counts a message negatively acknowledged for redelivery. class is
// NakClassData or NakClassInfra.
func (p *ProcessorMetrics) Nak(eventType, class string) {
	if in := p.live(); in != nil {
		in.naks.Add(context.Background(), 1, p.types.get(eventType).with[typeClass].pick(class).add...)
	}
}

// DeadLettered counts a message sent to the dead-letter stream. reason is
// DLQPermanent or DLQExhausted.
func (p *ProcessorMetrics) DeadLettered(eventType, reason string) {
	if in := p.live(); in != nil {
		in.dlq.Add(context.Background(), 1, p.types.get(eventType).with[typeReason].pick(reason).add...)
	}
}

// LateEvent counts an event that arrived after the run-end barrier of its run
// had finalized.
func (p *ProcessorMetrics) LateEvent(eventType string) {
	if in := p.live(); in != nil {
		in.lateEvents.Add(context.Background(), 1, p.types.get(eventType).only.add...)
	}
}

// PartitionMismatch counts a message whose partition key hashes to a different
// partition than the one it was delivered on.
func (p *ProcessorMetrics) PartitionMismatch(eventType string) {
	if in := p.live(); in != nil {
		in.partitionMismatch.Add(context.Background(), 1, p.types.get(eventType).only.add...)
	}
}

// SetBarrierPending sets the number of run-end barriers that have not
// finalized yet. The value is cluster-wide, so replicas that sample it must all
// report the same number.
func (p *ProcessorMetrics) SetBarrierPending(n int) {
	if p != nil {
		p.barrierPending.set(int64(n))
	}
}

// BarrierFinalized counts a finalized run-end barrier. partial reports whether
// the sweeper finalized it before every partition marker had arrived.
func (p *ProcessorMetrics) BarrierFinalized(partial bool) {
	in := p.live()
	if in == nil {
		return
	}
	v := "false"
	if partial {
		v = "true"
	}
	in.barrierFinalized.Add(context.Background(), 1, p.partial.pick(v).add...)
}

// StatsRecomputed records one run statistics recomputation: its duration and
// its result (ResultOK or ResultError).
func (p *ProcessorMetrics) StatsRecomputed(result string, d time.Duration) {
	in := p.live()
	if in == nil {
		return
	}
	ctx := context.Background()
	in.statsRecomputeDuration.Record(ctx, seconds(d))
	in.statsRecompute.Add(ctx, 1, p.statsResult.pick(result).add...)
}

// SetStatsDirtyRuns sets the number of runs whose statistics are waiting for a
// recomputation.
func (p *ProcessorMetrics) SetStatsDirtyRuns(n int) {
	if p != nil {
		p.statsDirtyRuns.set(int64(n))
	}
}

// MongoOp records one MongoDB operation by name (for example "bulk_write") and
// result (ResultOK or ResultError).
func (p *ProcessorMetrics) MongoOp(op, result string, d time.Duration) {
	in := p.live()
	if in == nil {
		return
	}
	ctx := context.Background()
	e := p.mongoOps.get(op)
	in.mongoOpDuration.Record(ctx, seconds(d), e.only.rec...)
	in.mongoOps.Add(ctx, 1, e.with[mongoOpResult].pick(result).add...)
}

// Flush records one flush of buffered test steps: the number of steps and
// bytes written and the time it took.
func (p *ProcessorMetrics) Flush(steps, bytes int, d time.Duration) {
	in := p.live()
	if in == nil {
		return
	}
	ctx := context.Background()
	in.flushSteps.Record(ctx, nonNegative(steps))
	in.flushBytes.Record(ctx, nonNegative(bytes))
	in.flushDuration.Record(ctx, seconds(d))
}

// HeavyFlushWaitStarted increments the heavy-flush waiters gauge. Pair it with
// HeavyFlushWaitFinished.
func (p *ProcessorMetrics) HeavyFlushWaitStarted() {
	if p != nil {
		p.heavyWaiters.add(1)
	}
}

// HeavyFlushWaitFinished decrements the heavy-flush waiters gauge.
func (p *ProcessorMetrics) HeavyFlushWaitFinished() {
	if p != nil {
		p.heavyWaiters.add(-1)
	}
}

// PGOp records the duration of one PostgreSQL statement or transaction by
// operation name (for example "upsert_tests").
func (p *ProcessorMetrics) PGOp(op string, d time.Duration) {
	if in := p.live(); in != nil {
		in.pgOpDuration.Record(context.Background(), seconds(d), p.pgOps.get(op).only.rec...)
	}
}

// partitionLag remembers the last lag sample of every partition so that the
// observable gauges can report it at collection time.
type partitionLag struct {
	mu    sync.Mutex
	slots map[int]*lagSlot
}

type lagSlot struct {
	pending    int64
	ackPending int64
	attrs      []metric.ObserveOption
}

func (l *partitionLag) set(partition int, pending, ackPending uint64) {
	if partition < LegacyPartition || partition >= MaxPartitions {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	s := l.slots[partition]
	if s == nil {
		if l.slots == nil {
			l.slots = make(map[int]*lagSlot)
		}
		s = &lagSlot{attrs: []metric.ObserveOption{
			metric.WithAttributeSet(attribute.NewSet(attribute.String("partition", strconv.Itoa(partition)))),
		}}
		l.slots[partition] = s
	}
	s.pending = clampInt64(pending)
	s.ackPending = clampInt64(ackPending)
}

func (l *partitionLag) clear(partition int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.slots, partition)
}

func (l *partitionLag) observe(o metric.Int64Observer, ackPending bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, s := range l.slots {
		v := s.pending
		if ackPending {
			v = s.ackPending
		}
		o.Observe(v, s.attrs...)
	}
}

func clampInt64(v uint64) int64 {
	if v > math.MaxInt64 {
		return math.MaxInt64
	}
	return int64(v)
}

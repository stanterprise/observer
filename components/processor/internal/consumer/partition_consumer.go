package consumer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/nats-io/nats.go/jetstream"
	eventmodel "github.com/stanterprise/observer/internal/event"
	"github.com/stanterprise/observer/internal/partition"
)

// dispatchFunc handles one decoded event. The context carries the delivery
// metadata (MetaFromContext) and the handler timeout. A nil return acks the
// message; an error is classified (classifyError) and settled accordingly.
type dispatchFunc func(ctx context.Context, ev eventmodel.Event) error

// consumerMetrics is the instrumentation hook of the consume loop.
type consumerMetrics interface {
	// PartitionMismatch reports a message whose key hashes to a partition
	// other than the one it was published to.
	PartitionMismatch(partition int, eventType string)
	// Handled reports a settled message: outcome is "ok", "retry", "dlq" or
	// "term" (a message dropped without a dead letter); class is the failure
	// class for non-ok outcomes.
	Handled(partition int, eventType, outcome string, class failureClass, d time.Duration)
	// SlotWait reports how long a message waited for a worker slot.
	SlotWait(d time.Duration)
	// InFlight reports a change in the number of running handlers.
	InFlight(delta int)
	// LateEvent reports an event processed after the run.end barrier of its
	// execution was finalized.
	LateEvent(eventType string)
	// EventAge reports the age of an event (envelope timestamp) when its
	// handling starts.
	EventAge(eventType string, envelopeTime time.Time)
	// Redelivered reports a delivery that is not the first of its message.
	Redelivered(eventType string)
}

type noopMetrics struct{}

func (noopMetrics) LateEvent(string)                                         {}
func (noopMetrics) PartitionMismatch(int, string)                            {}
func (noopMetrics) Handled(int, string, string, failureClass, time.Duration) {}
func (noopMetrics) SlotWait(time.Duration)                                   {}
func (noopMetrics) InFlight(int)                                             {}
func (noopMetrics) EventAge(string, time.Time)                               {}
func (noopMetrics) Redelivered(string)                                       {}

// deliveredMsg is the part of jetstream.Msg the consume loop uses.
type deliveredMsg interface {
	Data() []byte
	Subject() string
	Metadata() (*jetstream.MsgMetadata, error)
	Ack() error
	Nak() error
	NakWithDelay(delay time.Duration) error
	Term() error
	InProgress() error
}

// engineConfig is the configuration of the consume loop.
type engineConfig struct {
	Stream       string
	ConsumerName string // legacy durable; partition durables are <name>-pNN
	Prefix       string // subject prefix of the stream
	DLQSubject   string

	Partitions      int
	Workers         int
	AckWait         time.Duration
	NakSchedule     []time.Duration
	LegacyDrain     bool
	MaxDeliver      int // legacy durable only
	ShutdownTimeout time.Duration
	HandlerTimeout  time.Duration
}

// errForeignSubject marks a message on the legacy durable that does not use a
// legacy subject.
var errForeignSubject = errors.New("message does not use a legacy subject")

// source is one durable consumer: a partition or the legacy durable.
type source struct {
	partition int // LegacyPartition for the legacy durable
	durable   string
}

// engine pulls from one durable consumer per partition (plus the optional
// legacy durable), runs handlers on a bounded worker pool and settles every
// message. The broker enforces the per-partition order: MaxAckPending=1 means
// a partition's next message is only delivered after the previous one was
// acked, termed or is waiting out a NakWithDelay.
type engine struct {
	js       jetstream.JetStream
	cfg      engineConfig
	dispatch dispatchFunc
	logger   *slog.Logger
	metrics  consumerMetrics
	// lag samples the pending counts of the durables; nil disables it.
	lag *lagPoller

	sem           chan struct{}
	progressEvery time.Duration

	// hctx parents every handler context. It is only cancelled when the
	// shutdown timeout elapses, so graceful shutdown lets handlers finish.
	hctx    context.Context
	hcancel context.CancelFunc

	mu       sync.Mutex
	stopping bool
	stopCh   chan struct{}
	drained  chan struct{} // closed once no consume context delivers any more
	wg       sync.WaitGroup
}

func newEngine(js jetstream.JetStream, cfg engineConfig, dispatch dispatchFunc, logger *slog.Logger, metrics consumerMetrics) *engine {
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(&noopWriter{}, nil))
	}
	if metrics == nil {
		metrics = noopMetrics{}
	}
	if cfg.Workers < 1 {
		cfg.Workers = DefaultWorkers
	}
	if cfg.AckWait <= 0 {
		cfg.AckWait = DefaultAckWait
	}
	if cfg.HandlerTimeout <= 0 {
		cfg.HandlerTimeout = DefaultHandlerTimeout
	}
	if cfg.ShutdownTimeout <= 0 {
		cfg.ShutdownTimeout = DefaultShutdownTimeout
	}
	if len(cfg.NakSchedule) == 0 {
		cfg.NakSchedule = defaultNakSchedule
	}
	hctx, hcancel := context.WithCancel(context.Background())
	return &engine{
		js:            js,
		cfg:           cfg,
		dispatch:      dispatch,
		logger:        logger,
		metrics:       metrics,
		sem:           make(chan struct{}, cfg.Workers),
		progressEvery: max(cfg.AckWait/3, time.Millisecond),
		hctx:          hctx,
		hcancel:       hcancel,
		stopCh:        make(chan struct{}),
		drained:       make(chan struct{}),
	}
}

// partitionDurable returns the durable name of partition p: <base>-p07.
func partitionDurable(base string, p int) string {
	return base + "-" + partition.PartitionToken(p)
}

func partitionConsumerConfig(cfg engineConfig, p int) jetstream.ConsumerConfig {
	return jetstream.ConsumerConfig{
		Durable:       partitionDurable(cfg.ConsumerName, p),
		Description:   "Observer processor partition consumer",
		FilterSubject: partition.FilterSubject(cfg.Prefix, p),
		AckPolicy:     jetstream.AckExplicitPolicy,
		DeliverPolicy: jetstream.DeliverAllPolicy,
		MaxAckPending: 1,
		AckWait:       cfg.AckWait,
		MaxDeliver:    -1,
	}
}

// legacyConsumerConfig narrows the legacy durable to the legacy subjects so
// it never receives partitioned messages. MaxAckPending=1 makes the drain
// serial across all replicas: the legacy subjects carry no partition key, so
// concurrent handlers would apply the events of one test out of order.
func legacyConsumerConfig(cfg engineConfig) jetstream.ConsumerConfig {
	return jetstream.ConsumerConfig{
		Durable:        cfg.ConsumerName,
		Description:    "Observer test event processor consumer (legacy subjects)",
		FilterSubjects: partition.LegacyFilterSubjects(cfg.Prefix),
		AckPolicy:      jetstream.AckExplicitPolicy,
		DeliverPolicy:  jetstream.DeliverAllPolicy,
		MaxAckPending:  1,
		AckWait:        cfg.AckWait,
		MaxDeliver:     cfg.MaxDeliver,
	}
}

// run creates the durables, consumes until ctx is cancelled and then shuts
// down gracefully. It returns an error only when consuming could not start.
func (e *engine) run(ctx context.Context) error {
	defer e.hcancel()
	type plan struct {
		src     source
		cfg     jetstream.ConsumerConfig
		pullMax int
	}
	var plans []plan
	if e.cfg.LegacyDrain {
		plans = append(plans, plan{source{LegacyPartition, e.cfg.ConsumerName}, legacyConsumerConfig(e.cfg), 1})
	}
	for p := 0; p < e.cfg.Partitions; p++ {
		cc := partitionConsumerConfig(e.cfg, p)
		plans = append(plans, plan{source{p, cc.Durable}, cc, 1})
	}

	consumers := make([]jetstream.Consumer, len(plans))
	for i, pl := range plans {
		c, err := e.js.CreateOrUpdateConsumer(ctx, e.cfg.Stream, pl.cfg)
		if err != nil {
			return fmt.Errorf("create or update consumer %s: %w", pl.cfg.Durable, err)
		}
		consumers[i] = c
		e.logger.Debug("consumer ready", "consumer", pl.cfg.Durable, "partition", pl.src.partition)
	}

	started := make([]jetstream.ConsumeContext, 0, len(plans))
	for i, pl := range plans {
		src := pl.src
		cc, err := consumers[i].Consume(
			func(msg jetstream.Msg) { e.onMessage(src, msg) },
			jetstream.PullMaxMessages(pl.pullMax),
			jetstream.ConsumeErrHandler(func(_ jetstream.ConsumeContext, err error) {
				e.logger.Warn("consume error", "consumer", src.durable, "error", err)
			}),
		)
		if err != nil {
			e.shutdown(started)
			return fmt.Errorf("start consuming %s: %w", pl.cfg.Durable, err)
		}
		started = append(started, cc)
	}
	e.logger.Info("partition consumers started",
		"partitions", e.cfg.Partitions, "workers", e.cfg.Workers,
		"legacy_drain", e.cfg.LegacyDrain, "ack_wait", e.cfg.AckWait)

	if e.lag != nil {
		targets := make([]lagTarget, len(plans))
		for i, pl := range plans {
			targets[i] = lagTarget{partition: pl.src.partition, info: func(ctx context.Context) (*jetstream.ConsumerInfo, error) {
				return consumers[i].Info(ctx)
			}}
		}
		// ctx is cancelled by the time run returns, so the poller ends then.
		defer func(done <-chan struct{}) { <-done }(e.lag.start(ctx, targets))
	}
	<-ctx.Done()
	e.shutdown(started)
	return nil
}

// shutdown stops pulling, NAKs messages that have not started, waits for
// running handlers for at most ShutdownTimeout and then cancels them.
func (e *engine) shutdown(consumes []jetstream.ConsumeContext) {
	e.mu.Lock()
	if !e.stopping {
		e.stopping = true
		close(e.stopCh)
	}
	e.mu.Unlock()

	for _, cc := range consumes {
		cc.Drain()
	}

	done := make(chan struct{})
	go func() {
		for _, cc := range consumes {
			<-cc.Closed()
		}
		close(e.drained)
		e.wg.Wait()
		close(done)
	}()

	timer := time.NewTimer(e.cfg.ShutdownTimeout)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
		e.logger.Warn("shutdown timeout: cancelling in-flight handlers", "timeout", e.cfg.ShutdownTimeout)
		e.hcancel()
		grace := time.NewTimer(2 * time.Second)
		defer grace.Stop()
		select {
		case <-done:
		case <-grace.C:
			e.logger.Warn("handlers still running after cancellation; unacked messages will be redelivered after ack wait")
		}
	}
	e.hcancel()
}

// onMessage runs in the consume callback and must return quickly so that
// heartbeat handling of the subscription is not delayed.
func (e *engine) onMessage(src source, msg deliveredMsg) {
	e.mu.Lock()
	if e.stopping {
		e.wg.Add(1)
		e.mu.Unlock()
		go func() {
			defer e.wg.Done()
			e.nakAfterDrain(msg, nil)
		}()
		return
	}
	e.wg.Add(1)
	e.mu.Unlock()
	go func() {
		defer e.wg.Done()
		e.process(src, msg)
	}()
}

// nakAfterDrain NAKs msg once the consume contexts are closed. Earlier, the
// broker would redeliver the message straight into this process's pull request
// that is about to be cancelled, and it would sit unacked until AckWait.
func (e *engine) nakAfterDrain(msg deliveredMsg, stopKeepAlive func()) {
	<-e.drained
	if stopKeepAlive != nil {
		stopKeepAlive()
	}
	e.nak(msg)
}

func (e *engine) nak(msg deliveredMsg) {
	if err := msg.Nak(); err != nil {
		e.logger.Warn("failed to nak message", "subject", msg.Subject(), "error", err)
	}
}

// process waits for a worker slot (keeping the message alive with InProgress),
// runs the handler and settles the message.
func (e *engine) process(src source, msg deliveredMsg) {
	stopKeepAlive := e.keepAlive(msg)

	waitStart := time.Now()
	select {
	case e.sem <- struct{}{}:
	case <-e.stopCh:
		e.nakAfterDrain(msg, stopKeepAlive)
		return
	}
	select {
	case <-e.stopCh:
		<-e.sem
		e.nakAfterDrain(msg, stopKeepAlive)
		return
	default:
	}
	e.metrics.SlotWait(time.Since(waitStart))
	e.metrics.InFlight(1)

	start := time.Now()
	ev, meta, err := e.execute(src, msg)
	took := time.Since(start)

	<-e.sem
	e.metrics.InFlight(-1)
	stopKeepAlive()

	e.settle(src, msg, ev, meta, err, took)
}

// keepAlive extends the ack deadline of msg every AckWait/3 until the returned
// function is called, so a message held for a slot or a long handler is not
// redelivered while this process is alive.
func (e *engine) keepAlive(msg deliveredMsg) (stop func()) {
	done := make(chan struct{})
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		t := time.NewTicker(e.progressEvery)
		defer t.Stop()
		for {
			select {
			case <-t.C:
				if err := msg.InProgress(); err != nil {
					e.logger.Debug("in-progress failed", "subject", msg.Subject(), "error", err)
				}
			case <-done:
				return
			}
		}
	}()
	return func() {
		close(done)
		<-finished
	}
}

// execute decodes the envelope once, validates the partition key and calls the
// dispatch function with a timeout.
func (e *engine) execute(src source, msg deliveredMsg) (eventmodel.Event, EventMeta, error) {
	meta := EventMeta{Partition: src.partition, Delivered: 1}
	if md, err := msg.Metadata(); err == nil {
		meta.StreamSeq = md.Sequence.Stream
		meta.Delivered = md.NumDelivered
	}

	var ev eventmodel.Event
	if src.partition == LegacyPartition {
		if ps, ok := partition.ParseSubject(e.cfg.Prefix, msg.Subject()); !ok || ps.Scheme != partition.SchemeLegacy {
			return ev, meta, errForeignSubject
		}
	}
	if err := json.Unmarshal(msg.Data(), &ev); err != nil {
		return ev, meta, permanent("unmarshal event envelope: %w", err)
	}
	meta.Timestamp = ev.Timestamp
	e.metrics.EventAge(string(ev.Type), ev.Timestamp)
	if meta.Delivered > 1 {
		e.metrics.Redelivered(string(ev.Type))
	}

	if src.partition != LegacyPartition {
		if err := e.checkKey(src, msg, ev); err != nil {
			return ev, meta, err
		}
	}

	ctx, cancel := context.WithTimeout(e.hctx, e.cfg.HandlerTimeout)
	defer cancel()
	return ev, meta, e.safeDispatch(WithEventMeta(ctx, meta), ev)
}

func (e *engine) safeDispatch(ctx context.Context, ev eventmodel.Event) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("handler panic: %v", r)
		}
	}()
	return e.dispatch(ctx, ev)
}

// checkKey verifies that the event has a run id and that its key hashes to the
// partition it was consumed from. A mismatch is reported but still processed.
func (e *engine) checkKey(src source, msg deliveredMsg, ev eventmodel.Event) error {
	key, err := partition.KeyFromJSON(string(ev.Type), ev.Data)
	switch {
	case err == nil:
		if key.RunID == "" {
			return permanent("event %s has no run_id", ev.Type)
		}
		if got := key.Partition(e.cfg.Partitions); got != src.partition {
			e.metrics.PartitionMismatch(src.partition, string(ev.Type))
			e.logger.Warn("partition mismatch",
				"subject", msg.Subject(), "type", ev.Type, "run_id", key.RunID,
				"consumed_partition", src.partition, "key_partition", got)
		}
	case errors.Is(err, partition.ErrNotKeyed):
		// run.end markers go to every partition; only the run id is needed.
		if ev.Type == eventmodel.EventTypeRunEnd && extractRunID(ev.Data) == "" {
			return permanent("event %s has no run_id", ev.Type)
		}
	case errors.Is(err, partition.ErrUnknownEventType):
		// The dispatcher logs and acks unknown types.
	default:
		return permanent("event %s: %w", ev.Type, err)
	}
	return nil
}

// planLegacySettlement keeps the behaviour of the legacy durable: immediate
// redelivery until MaxDeliver, then the DLQ, whatever the error class.
func planLegacySettlement(class failureClass, delivered uint64, maxDeliver int) settlement {
	switch {
	case class == classPermanent:
		return settlement{kind: settleDLQTerm}
	case maxDeliver > 0 && delivered >= uint64(maxDeliver):
		return settlement{kind: settleDLQAck}
	}
	return settlement{kind: settleRetry}
}

func (e *engine) settle(src source, msg deliveredMsg, ev eventmodel.Event, meta EventMeta, err error, took time.Duration) {
	if err == nil {
		if ackErr := msg.Ack(); ackErr != nil {
			e.logger.Warn("failed to ack message", "subject", msg.Subject(), "error", ackErr)
		}
		e.metrics.Handled(src.partition, string(ev.Type), "ok", classData, took)
		e.logger.Debug("event processed",
			"type", ev.Type, "subject", msg.Subject(), "partition", src.partition,
			"stream_seq", meta.StreamSeq, "duration", took)
		return
	}

	if errors.Is(err, errForeignSubject) {
		// Before the legacy durable was narrowed it may have had partitioned
		// or DLQ messages in flight. Those belong to other consumers: drop
		// them from this durable only.
		e.logger.Warn("legacy durable received a non-legacy subject; terminating it for this consumer",
			"subject", msg.Subject(), "stream_seq", meta.StreamSeq)
		if termErr := msg.Term(); termErr != nil {
			e.logger.Warn("failed to term message", "subject", msg.Subject(), "error", termErr)
		}
		e.metrics.Handled(src.partition, string(ev.Type), "term", classPermanent, took)
		return
	}

	class := classifyError(err)
	var plan settlement
	if src.partition == LegacyPartition {
		plan = planLegacySettlement(class, meta.Delivered, e.cfg.MaxDeliver)
	} else {
		plan = planSettlement(class, meta.Delivered, e.cfg.NakSchedule)
	}

	attrs := []any{
		"type", ev.Type, "subject", msg.Subject(), "partition", src.partition,
		"stream_seq", meta.StreamSeq, "delivered", meta.Delivered,
		"class", class.String(), "error", err,
	}

	if plan.kind == settleRetry {
		e.logger.Warn("event failed; will retry", append(attrs, "delay", plan.delay)...)
		e.retry(msg, plan.delay)
		e.metrics.Handled(src.partition, string(ev.Type), "retry", class, took)
		return
	}

	if dlqErr := e.publishDLQ(msg, ev, meta, err, class); dlqErr != nil {
		// Never lose an event: keep it in the stream and retry the whole path.
		e.logger.Error("failed to publish to DLQ; will retry", append(attrs, "dlq_error", dlqErr)...)
		e.retry(msg, e.cfg.NakSchedule[len(e.cfg.NakSchedule)-1])
		e.metrics.Handled(src.partition, string(ev.Type), "retry", classInfra, took)
		return
	}
	e.logger.Error("event sent to DLQ", append(attrs, "dlq_subject", e.cfg.DLQSubject)...)
	var settleErr error
	if plan.kind == settleDLQTerm {
		settleErr = msg.Term()
	} else {
		settleErr = msg.Ack()
	}
	if settleErr != nil {
		e.logger.Warn("failed to settle message after DLQ", "subject", msg.Subject(), "error", settleErr)
	}
	e.metrics.Handled(src.partition, string(ev.Type), "dlq", class, took)
}

func (e *engine) retry(msg deliveredMsg, delay time.Duration) {
	var err error
	if delay > 0 {
		err = msg.NakWithDelay(delay)
	} else {
		err = msg.Nak()
	}
	if err != nil {
		e.logger.Warn("failed to nak message", "subject", msg.Subject(), "error", err)
	}
}

func (e *engine) publishDLQ(msg deliveredMsg, ev eventmodel.Event, meta EventMeta, cause error, class failureClass) error {
	payload := map[string]any{
		"reason":            cause.Error(),
		"class":             class.String(),
		"run_id":            extractRunID(ev.Data),
		"stream":            e.cfg.Stream,
		"original_subject":  msg.Subject(),
		"stream_sequence":   meta.StreamSeq,
		"partition":         meta.Partition,
		"num_delivered":     meta.Delivered,
		"max_deliver":       e.cfg.MaxDeliver,
		"failed_at":         time.Now().UTC(),
		"event_type":        ev.Type,
		"original_envelope": json.RawMessage(validJSONOrQuoted(msg.Data())),
	}
	b, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("marshal dlq payload: %w", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := e.js.Publish(ctx, e.cfg.DLQSubject, b); err != nil {
		return fmt.Errorf("publish dlq payload: %w", err)
	}
	return nil
}

// validJSONOrQuoted returns data when it is valid JSON and a JSON string of it
// otherwise, so that the DLQ payload of an undecodable message still marshals.
func validJSONOrQuoted(data []byte) []byte {
	if json.Valid(data) {
		return data
	}
	q, _ := json.Marshal(string(data))
	return q
}

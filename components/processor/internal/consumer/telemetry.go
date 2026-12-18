package consumer

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	"github.com/stanterprise/observer/internal/telemetry"
)

const (
	// lagPollInterval is how often the lag of every durable is sampled.
	lagPollInterval = 10 * time.Second
	// lagInfoTimeout bounds the Info request of one durable.
	lagInfoTimeout = 2 * time.Second
	// heavyFlushPollInterval is how often the heavy-flush waiters are sampled.
	heavyFlushPollInterval = time.Second
)

// processorTelemetry adapts telemetry.Processor() to the consumer's hooks.
// Every method is allocation-free on the hot path: event types are the
// publisher constants and the outcome strings are literals.
type processorTelemetry struct {
	p *telemetry.ProcessorMetrics
}

func newProcessorTelemetry() processorTelemetry {
	return processorTelemetry{p: telemetry.Processor()}
}

var _ consumerMetrics = processorTelemetry{}

func (t processorTelemetry) PartitionMismatch(_ int, eventType string) {
	t.p.PartitionMismatch(eventType)
}

func (t processorTelemetry) Handled(_ int, eventType, outcome string, class failureClass, d time.Duration) {
	switch outcome {
	case "ok":
		t.p.MessageHandled(eventType, telemetry.ResultOK, d)
	case "retry":
		t.p.MessageHandled(eventType, telemetry.ResultNak, d)
		nakClass := telemetry.NakClassData
		if class == classInfra {
			nakClass = telemetry.NakClassInfra
		}
		t.p.Nak(eventType, nakClass)
	case "dlq":
		t.p.MessageHandled(eventType, telemetry.ResultDLQ, d)
		reason := telemetry.DLQExhausted
		if class == classPermanent {
			reason = telemetry.DLQPermanent
		}
		t.p.DeadLettered(eventType, reason)
	default:
		t.p.MessageHandled(eventType, telemetry.ResultTerm, d)
	}
}

// SlotWait has no metric: the in-flight gauge against the workers gauge shows
// saturation.
func (processorTelemetry) SlotWait(time.Duration) {}

func (t processorTelemetry) InFlight(delta int) {
	if delta > 0 {
		t.p.HandlerStarted()
	} else {
		t.p.HandlerFinished()
	}
}

func (t processorTelemetry) LateEvent(eventType string) { t.p.LateEvent(eventType) }

func (t processorTelemetry) EventAge(eventType string, envelopeTime time.Time) {
	t.p.EventAge(eventType, envelopeTime)
}

func (t processorTelemetry) Redelivered(eventType string) { t.p.Redelivered(eventType) }

// statsTelemetry adapts telemetry.Processor() to the stats scheduler hook.
type statsTelemetry struct {
	p *telemetry.ProcessorMetrics
}

var _ statsMetrics = statsTelemetry{}

func (t statsTelemetry) Recomputed(d time.Duration, err error) {
	result := telemetry.ResultOK
	if err != nil {
		result = telemetry.ResultError
	}
	t.p.StatsRecomputed(result, d)
}

func (t statsTelemetry) Pending(n int) { t.p.SetStatsDirtyRuns(n) }

// barrierTelemetry adapts telemetry.Processor() to the barrier hook.
type barrierTelemetry struct {
	p *telemetry.ProcessorMetrics
}

var _ barrierMetrics = barrierTelemetry{}

func (t barrierTelemetry) Finalized(partial bool) { t.p.BarrierFinalized(partial) }
func (t barrierTelemetry) Pending(n int)          { t.p.SetBarrierPending(n) }

// observePG records the duration of one PostgreSQL call made by a handler.
func observePG(op string, start time.Time) {
	telemetry.Processor().PGOp(op, time.Since(start))
}

// observeMongo records one MongoDB operation made by a handler.
func observeMongo(op string, start time.Time, err error) {
	result := telemetry.ResultOK
	if err != nil {
		result = telemetry.ResultError
	}
	telemetry.Processor().MongoOp(op, result, time.Since(start))
}

// flushObservation collects the numbers of one live step flush. FlushLiveSteps
// runs the PostgreSQL commit inside its callback, so the MongoDB time is the
// total minus the callback.
type flushObservation struct {
	start        time.Time
	callback     time.Duration
	callbackErr  error
	steps, bytes int
	found        bool
}

// report records the flush. err is the result of FlushLiveSteps: an error
// that came from the callback (a PostgreSQL or encoding failure) is not a
// MongoDB failure.
func (f *flushObservation) report(err error) {
	total := time.Since(f.start)
	p := telemetry.Processor()
	result := telemetry.ResultOK
	if err != nil && f.callbackErr == nil {
		result = telemetry.ResultError
	}
	p.MongoOp("flush_live_steps", result, max(total-f.callback, 0))
	if f.found && err == nil {
		p.Flush(f.steps, f.bytes, total)
	}
}

// lagSink receives the lag samples; *telemetry.ProcessorMetrics implements it.
type lagSink interface {
	SetPartitionLag(partition int, pending, ackPending uint64)
	ClearPartitionLag(partition int)
}

// lagTarget is one durable whose lag is polled.
type lagTarget struct {
	partition int // LegacyPartition for the legacy durable
	info      func(ctx context.Context) (*jetstream.ConsumerInfo, error)
}

// lagPoller samples the pending and ack-pending counts of the durables. A
// failed sample keeps the previous value and never affects message handling.
type lagPoller struct {
	sink     lagSink
	interval time.Duration
	timeout  time.Duration
	logger   *slog.Logger
}

func newLagPoller(sink lagSink, logger *slog.Logger) *lagPoller {
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(&noopWriter{}, nil))
	}
	return &lagPoller{sink: sink, interval: lagPollInterval, timeout: lagInfoTimeout, logger: logger}
}

// start polls in a goroutine until ctx is cancelled. The returned channel is
// closed once the goroutine ended and the lag series were cleared.
func (l *lagPoller) start(ctx context.Context, targets []lagTarget) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer func() {
			for _, t := range targets {
				l.sink.ClearPartitionLag(t.partition)
			}
		}()
		l.poll(ctx, targets)
		ticker := time.NewTicker(l.interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				l.poll(ctx, targets)
			}
		}
	}()
	return done
}

func (l *lagPoller) poll(ctx context.Context, targets []lagTarget) {
	for _, t := range targets {
		if ctx.Err() != nil {
			return
		}
		ictx, cancel := context.WithTimeout(ctx, l.timeout)
		info, err := t.info(ictx)
		cancel()
		switch {
		case err == nil && info != nil:
			l.sink.SetPartitionLag(t.partition, info.NumPending, clampNonNegative(info.NumAckPending))
		case errors.Is(err, jetstream.ErrConsumerNotFound):
			l.sink.ClearPartitionLag(t.partition)
		case err != nil && ctx.Err() == nil:
			l.logger.Debug("consumer lag poll failed", "partition", t.partition, "error", err)
		}
	}
}

func clampNonNegative(n int) uint64 {
	if n < 0 {
		return 0
	}
	return uint64(n)
}

// heavyFlushStats is implemented by a live step store that bounds its heavy
// flushes (*mongodb.MongoRepository).
type heavyFlushStats interface {
	HeavyFlushWaiters() int
}

// pollHeavyFlushWaiters mirrors the store's waiter count into the gauge by
// applying the change since the last sample, until ctx is cancelled.
func pollHeavyFlushWaiters(ctx context.Context, stats heavyFlushStats, p *telemetry.ProcessorMetrics) {
	last := 0
	sample := func() {
		n := stats.HeavyFlushWaiters()
		for ; last < n; last++ {
			p.HeavyFlushWaitStarted()
		}
		for ; last > n; last-- {
			p.HeavyFlushWaitFinished()
		}
	}
	ticker := time.NewTicker(heavyFlushPollInterval)
	defer ticker.Stop()
	defer func() {
		for ; last > 0; last-- {
			p.HeavyFlushWaitFinished()
		}
	}()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			sample()
		}
	}
}

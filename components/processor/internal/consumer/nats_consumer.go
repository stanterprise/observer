package consumer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stanterprise/observer/components/processor/internal/repository/mongodb"
	eventmodel "github.com/stanterprise/observer/internal/event"
	"github.com/stanterprise/observer/internal/partition"
	"github.com/stanterprise/observer/internal/repository/postgres"
	"github.com/stanterprise/observer/internal/storage"
	"github.com/stanterprise/observer/internal/telemetry"
	"github.com/stanterprise/proto-go/testsystem/v1/common"
	events "github.com/stanterprise/proto-go/testsystem/v1/events"
	"google.golang.org/protobuf/encoding/protojson"
)

// noopWriter implements io.Writer but drops logs when no logger provided.
type noopWriter struct{}

func (n *noopWriter) Write(p []byte) (int, error) { return len(p), nil }

// NATSConsumer wraps a NATS JetStream consumer for processing test events.
// Structured run, suite, test, and attempt data is persisted to PostgreSQL,
// while MongoDB is retained only for the live step buffer used during in-flight
// execution.
type NATSConsumer struct {
	nc            *nats.Conn
	js            jetstream.JetStream
	logger        *slog.Logger
	bufferRepo    liveStepStore
	pgRepo        *postgres.PostgresRepository
	storageDriver storage.Driver
	stream        string
	prefix        string
	maxDeliver    int
	ackWait       time.Duration
	dlqSubject    string

	engine *engine
	// stats debounces run_stats recomputes; nil is valid (marks are ignored).
	stats        *statsScheduler
	statsTimeout time.Duration // bounds the final flush on shutdown

	// partitions is the stream's partition count: the number of run.end
	// markers a barrier waits for.
	partitions int
	// runEnd overrides pgRepo for the run.end barrier (tests); nil uses pgRepo.
	runEnd runEndStore
	// finalized caches the finalized barriers for late event detection; nil disables it.
	finalized *finalizedCache
	// metrics receives the consumer's counters; nil is valid.
	metrics consumerMetrics
	// barrier receives the run.end barrier metrics; nil is valid.
	barrier barrierMetrics
	// barrierTimeout is the age at which the sweeper finalizes a barrier.
	barrierTimeout time.Duration
}

// NATSConsumerConfig holds configuration for NATS consumer. Zero values select
// the defaults in config.go, except LegacyDrain, which is false unless set.
type NATSConsumerConfig struct {
	URL           string
	StreamName    string
	SubjectPrefix string
	ConsumerName  string // legacy durable name; partition durables are <name>-pNN
	MaxDeliver    int    // legacy durable only; partition consumers redeliver without limit
	AckWait       time.Duration
	DLQSubject    string

	// Partitions is the stream's partition count, validated against the
	// stream metadata at startup.
	Partitions int
	// Workers bounds the handlers running at once in this process.
	Workers int
	// NakSchedule holds the retry delays (see planSettlement).
	NakSchedule []time.Duration
	// LegacyDrain keeps draining the legacy durable (narrowed to the legacy
	// subjects) during the migration to partitioned subjects.
	LegacyDrain bool
	// ShutdownTimeout bounds how long Start waits for running handlers after
	// its context is cancelled.
	ShutdownTimeout time.Duration
	// HandlerTimeout bounds a single handler invocation.
	HandlerTimeout time.Duration
	// StatsDebounce is the interval of the run stats recompute (default 1s).
	StatsDebounce time.Duration
	// RunEndBarrierTimeout is the age after which a run.end barrier that
	// still misses partition markers is finalized as partial (default 2m).
	RunEndBarrierTimeout time.Duration

	BatchSize             int           // Deprecated no-op: messages are pulled one per partition.
	MaxWait               time.Duration // Deprecated no-op.
	DeferQueueMaxAttempts int           // Deprecated no-op: the deferred step queue was removed.
	DeferQueueTTL         time.Duration // Deprecated no-op: the deferred step queue was removed.
	RetainMessages        bool          // Deprecated no-op; legacy raw message retention was removed.
}

// NewNATSConsumer creates a new NATS JetStream consumer with Postgres backend and MongoDB-backed live step buffer support.
func NewNATSConsumer(cfg NATSConsumerConfig, logger *slog.Logger, bufferRepo *mongodb.MongoRepository, pgRepo *postgres.PostgresRepository) (*NATSConsumer, error) {
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(&noopWriter{}, nil))
	}
	if err := cfg.normalize(); err != nil {
		return nil, err
	}
	if pgRepo == nil {
		return nil, fmt.Errorf("postgres repository is required for processor")
	}
	if bufferRepo == nil {
		return nil, fmt.Errorf("MongoDB live step buffer repository is required for processor")
	}

	// Initialize storage driver (optional)
	storageDriver, err := storage.NewDriverFromEnv(logger)
	if err != nil {
		return nil, fmt.Errorf("initialize storage driver: %w", err)
	}
	if storageDriver != nil {
		logger.Info("storage driver initialized", "driver", storageDriver.Name())
	} else {
		logger.Info("storage driver not configured; using inline attachment storage")
	}
	closeStorage := func() error {
		if storageDriver != nil {
			return storageDriver.Close()
		}
		return nil
	}

	// Connect to NATS. Reconnect forever: a closed connection would leave the
	// processor idle without failing.
	nc, err := nats.Connect(cfg.URL, nats.Name("observer-processor"), nats.MaxReconnects(-1))
	if err != nil {
		if closeErr := closeStorage(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("close storage driver: %w", closeErr))
		}
		return nil, fmt.Errorf("connect to NATS: %w", err)
	}

	// Create JetStream context
	js, err := jetstream.New(nc)
	if err != nil {
		nc.Close()
		if closeErr := closeStorage(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("close storage driver: %w", closeErr))
		}
		return nil, fmt.Errorf("create jetstream context: %w", err)
	}

	// Fail fast when the stream is partitioned differently than configured.
	ensureCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := partition.EnsureStreamPartitions(ensureCtx, js, cfg.StreamName, cfg.Partitions); err != nil {
		nc.Close()
		if closeErr := closeStorage(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("close storage driver: %w", closeErr))
		}
		return nil, fmt.Errorf("validate stream partitions: %w", err)
	}

	c := &NATSConsumer{
		nc:             nc,
		js:             js,
		logger:         logger,
		bufferRepo:     bufferRepo,
		pgRepo:         pgRepo,
		storageDriver:  storageDriver,
		stream:         cfg.StreamName,
		prefix:         cfg.SubjectPrefix,
		maxDeliver:     cfg.MaxDeliver,
		ackWait:        cfg.AckWait,
		dlqSubject:     cfg.DLQSubject,
		partitions:     cfg.Partitions,
		finalized:      newFinalizedCache(),
		metrics:        newProcessorTelemetry(),
		barrier:        barrierTelemetry{p: telemetry.Processor()},
		barrierTimeout: cfg.RunEndBarrierTimeout,
	}
	c.stats = newStatsScheduler(pgRepo, statsSchedulerConfig{
		Debounce: cfg.StatsDebounce,
		Metrics:  statsTelemetry{p: telemetry.Processor()},
	}, logger)
	c.statsTimeout = cfg.ShutdownTimeout
	c.engine = newEngine(js, engineConfig{
		Stream:          cfg.StreamName,
		ConsumerName:    cfg.ConsumerName,
		Prefix:          c.prefix,
		DLQSubject:      cfg.DLQSubject,
		Partitions:      cfg.Partitions,
		Workers:         cfg.Workers,
		AckWait:         cfg.AckWait,
		NakSchedule:     cfg.NakSchedule,
		LegacyDrain:     cfg.LegacyDrain,
		MaxDeliver:      cfg.MaxDeliver,
		ShutdownTimeout: cfg.ShutdownTimeout,
		HandlerTimeout:  cfg.HandlerTimeout,
	}, c.dispatchEvent, logger, c.metrics)
	c.engine.lag = newLagPoller(telemetry.Processor(), logger)
	telemetry.Processor().SetWorkers(c.engine.cfg.Workers)

	logger.Info("NATS consumer initialized",
		"url", cfg.URL,
		"stream", cfg.StreamName,
		"consumer", cfg.ConsumerName,
		"partitions", cfg.Partitions,
		"workers", cfg.Workers,
		"max_deliver", cfg.MaxDeliver,
		"ack_wait", cfg.AckWait,
		"nak_schedule", cfg.NakSchedule,
		"legacy_drain", cfg.LegacyDrain,
		"shutdown_timeout", cfg.ShutdownTimeout,
		"handler_timeout", cfg.HandlerTimeout,
		"stats_debounce", cfg.StatsDebounce,
		"run_end_barrier_timeout", cfg.RunEndBarrierTimeout,
		"dlq_subject", cfg.DLQSubject,
	)

	return c, nil
}

// Start creates the durable consumers and processes messages until ctx is
// cancelled. It then stops pulling, waits for running handlers (bounded by the
// shutdown timeout), NAKs messages it has not started and returns nil. It
// returns an error if consuming cannot be set up.
func (c *NATSConsumer) Start(ctx context.Context) error {
	c.logger.Info("starting NATS consumer")
	defer c.logger.Info("consumer stopped")

	statsCtx, stopStats := context.WithCancel(ctx)
	statsDone := make(chan struct{})
	go func() {
		defer close(statsDone)
		c.stats.Run(statsCtx)
	}()

	sweepCtx, stopSweeper := context.WithCancel(ctx)
	sweeperDone := make(chan struct{})
	go func() {
		defer close(sweeperDone)
		if store := c.runEndRepo(); store != nil {
			sweeper := newBarrierSweeper(store, c.barrierTimeout, c.logger)
			if c.barrier != nil {
				sweeper.metrics = c.barrier
			}
			sweeper.Run(sweepCtx)
		}
	}()

	if c.pgRepo != nil && c.pgRepo.IsConfigured() {
		backfillCtx, stopBackfill := context.WithCancel(ctx)
		backfillDone := make(chan struct{})
		go func() {
			defer close(backfillDone)
			backfillCanonicalRunStats(backfillCtx, c.pgRepo, c.logger)
		}()
		defer func() {
			stopBackfill()
			<-backfillDone
		}()
	}

	if heavy, ok := c.bufferRepo.(heavyFlushStats); ok {
		heavyCtx, stopHeavy := context.WithCancel(ctx)
		heavyDone := make(chan struct{})
		go func() {
			defer close(heavyDone)
			pollHeavyFlushWaiters(heavyCtx, heavy, telemetry.Processor())
		}()
		defer func() {
			stopHeavy()
			<-heavyDone
		}()
	}

	err := c.engine.run(ctx)

	// Handlers have drained: recompute every run still dirty so no run_stats
	// row is left stale, bounded by the shutdown timeout.
	stopSweeper()
	<-sweeperDone
	stopStats()
	<-statsDone
	flushCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), c.statsTimeout)
	defer cancel()
	c.stats.Flush(flushCtx)
	return err
}

// processMessage decodes and handles one message as on the legacy subjects.
func (c *NATSConsumer) processMessage(ctx context.Context, msg jetstream.Msg) (eventmodel.Event, error) {
	var event eventmodel.Event
	if err := json.Unmarshal(msg.Data(), &event); err != nil {
		return event, fmt.Errorf("unmarshal event: %w", err)
	}
	return event, c.dispatchEvent(ctx, event)
}

// dispatchEvent routes an event to its handler. It is the engine's dispatch
// function and also serves processMessage.
func (c *NATSConsumer) dispatchEvent(ctx context.Context, event eventmodel.Event) error {
	switch event.Type {
	case eventmodel.EventTypeSuiteBegin:
		return c.handleSuiteBegin(ctx, event.Data)
	case eventmodel.EventTypeSuiteEnd:
		return c.handleSuiteEnd(ctx, event.Data)
	case eventmodel.EventTypeTestBegin:
		return c.handleTestBegin(ctx, event.Data)
	case eventmodel.EventTypeTestEnd:
		return c.handleTestEnd(ctx, event.Data)
	case eventmodel.EventTypeStepBegin:
		return c.handleStepBegin(ctx, event.Data)
	case eventmodel.EventTypeStepEnd:
		return c.handleStepEnd(ctx, event.Data)
	case eventmodel.EventTypeTestFailure:
		return c.handleTestFailure(ctx, event.Data)
	case eventmodel.EventTypeTestError:
		return c.handleTestError(ctx, event.Data)
	case eventmodel.EventTypeStdOutput:
		return c.handleStdOutput(ctx, event.Data)
	case eventmodel.EventTypeStdError:
		return c.handleStdError(ctx, event.Data)
	case eventmodel.EventTypeHeartbeat:
		return c.handleHeartbeat(ctx, event.Data)
	case eventmodel.EventTypeRunEnd:
		return c.handleRunEnd(ctx, event.Data)
	case eventmodel.EventTypeRunStart:
		return c.handleRunStart(ctx, event.Data)
	default:
		c.logger.Warn("unknown event type", "type", event.Type)
		return nil
	}
}

// handleHeartbeat processes a heartbeat event
func (c *NATSConsumer) handleHeartbeat(ctx context.Context, data json.RawMessage) error {
	var req events.HeartbeatEventRequest
	unmarshaler := protojson.UnmarshalOptions{
		DiscardUnknown: true,
	}
	if err := unmarshaler.Unmarshal(data, &req); err != nil {
		return fmt.Errorf("unmarshal heartbeat event: %w", err)
	}

	c.logger.Debug("heartbeat", "source_id", req.SourceId)
	return nil
}

// extractRunID extracts the run_id from a JSON-encoded event data payload.
// It handles the different nesting structures used by each event type:
//   - run.start / run.end / test.failure / test.error / stdout / stderr → top-level "run_id"
//   - suite.begin / suite.end → nested under "suite.run_id"
//   - test.begin / test.end → nested under "test_case.run_id"
//   - step.begin / step.end → nested under "step.run_id"
func extractRunID(data json.RawMessage) string {
	var probe struct {
		RunID    string  `json:"run_id"`
		Suite    *runRef `json:"suite"`
		TestCase *runRef `json:"test_case"`
		Step     *runRef `json:"step"`
	}
	// A type mismatch of one field must not hide the others; the partial
	// result of Unmarshal is still usable, only a syntax error voids it.
	if err := json.Unmarshal(data, &probe); err != nil {
		var typeErr *json.UnmarshalTypeError
		if !errors.As(err, &typeErr) {
			return ""
		}
	}
	if probe.RunID != "" {
		return probe.RunID
	}
	for _, nested := range []*runRef{probe.Suite, probe.TestCase, probe.Step} {
		if nested != nil && nested.RunID != "" {
			return nested.RunID
		}
	}
	return ""
}

// runRef is the part of a nested event object that extractRunID reads.
type runRef struct {
	RunID string `json:"run_id"`
}

// statusToString converts protobuf status to string
func statusToString(status common.TestStatus) string {
	return status.String()
}

// Connected reports whether the NATS connection is currently up. It is used by
// the readiness probe: the client reconnects forever, so a false value is
// transient.
func (c *NATSConsumer) Connected() bool {
	return c.nc != nil && c.nc.IsConnected()
}

// Close closes the NATS connection
func (c *NATSConsumer) Close() error {
	if c.storageDriver != nil {
		if err := c.storageDriver.Close(); err != nil {
			c.logger.Warn("failed to close storage driver", "error", err)
		}
	}
	if c.nc != nil {
		c.nc.Close()
		c.logger.Info("NATS consumer closed")
	}
	return nil
}

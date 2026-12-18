package main

import (
	"context"
	"database/sql"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"gorm.io/gorm"

	"github.com/stanterprise/observer/components/processor/internal/consumer"
	"github.com/stanterprise/observer/components/processor/internal/repository/mongodb"
	"github.com/stanterprise/observer/internal/database"
	"github.com/stanterprise/observer/internal/partition"
	"github.com/stanterprise/observer/internal/publisher"
	"github.com/stanterprise/observer/internal/repository/postgres"
	"github.com/stanterprise/observer/internal/telemetry"
	"github.com/stanterprise/observer/internal/version"
)

func main() {
	logger := slog.New(slog.NewTextHandler(os.Stdout, nil))

	var (
		natsURL         = flag.String("nats-url", envOr("NATS_URL", "nats://localhost:4222"), "NATS server URL")
		streamName      = flag.String("stream", envOr("NATS_STREAM", "tests_events"), "NATS stream name")
		subjectPrefix   = flag.String("subject-prefix", envOr("NATS_SUBJECT_PREFIX", "tests.events.v1"), "NATS subject prefix shared with ingestion")
		consumerName    = flag.String("consumer", envOr("NATS_CONSUMER", "processor"), "NATS consumer name (partition durables are <name>-pNN)")
		maxDeliver      = flag.String("max-deliver", envOr("NATS_MAX_DELIVER", "5"), "Maximum delivery attempts before DLQ (legacy durable only)")
		ackWait         = flag.String("ack-wait", envOr("NATS_ACK_WAIT", consumer.DefaultAckWait.String()), "JetStream ack wait timeout")
		dlqSubject      = flag.String("dlq-subject", envOr("NATS_DLQ_SUBJECT", ""), "JetStream subject for dead-letter messages (defaults to <subject-prefix>.dlq)")
		partitions      = flag.String("partitions", envOr("NATS_PARTITIONS", strconv.Itoa(partition.DefaultPartitions)), "Number of stream partitions, validated against the stream metadata")
		workers         = flag.String("workers", envOr("PROCESSOR_WORKERS", strconv.Itoa(consumer.DefaultWorkers)), "Concurrent handlers per processor")
		nakSchedule     = flag.String("nak-schedule", envOr("NATS_NAK_SCHEDULE", consumer.DefaultNakSchedule), "Comma-separated retry delays for failed messages")
		legacyDrain     = flag.String("legacy-drain", envOr("NATS_LEGACY_DRAIN", "true"), "Keep draining the legacy (unpartitioned) durable consumer")
		shutdownTimeout = flag.String("shutdown-timeout", envOr("PROCESSOR_SHUTDOWN_TIMEOUT", consumer.DefaultShutdownTimeout.String()), "Time to wait for in-flight handlers on shutdown")
		handlerTimeout  = flag.String("handler-timeout", envOr("PROCESSOR_HANDLER_TIMEOUT", consumer.DefaultHandlerTimeout.String()), "Timeout of a single event handler")
		statsDebounce   = flag.String("stats-debounce", envOr("STATS_DEBOUNCE", consumer.DefaultStatsDebounce.String()), "Interval of the debounced run stats recompute")
		barrierTimeout  = flag.String("run-end-barrier-timeout", envOr("RUN_END_BARRIER_TIMEOUT", consumer.DefaultRunEndBarrierTimeout.String()), "Age after which a run.end barrier that is still missing partition markers is finalized as partial")
		batchSize       = flag.Int("batch-size", 0, "Deprecated no-op: messages are pulled one at a time per partition")
		maxWait         = flag.Duration("max-wait", 0, "Deprecated no-op: messages are pulled one at a time per partition")
		_               = flag.Int("defer-max-attempts", envOrInt("DEFER_QUEUE_MAX_ATTEMPTS", 5), "Deprecated no-op: the deferred step queue was removed")
		_               = flag.Duration("defer-ttl", envOrDuration("DEFER_QUEUE_TTL", 5*time.Minute), "Deprecated no-op: the deferred step queue was removed")
		retainMessages  = flag.Bool("retain-messages", envOr("RETAIN_MESSAGES", "") == "true", "Deprecated no-op retained for compatibility; raw MongoDB message retention has been removed")
	)
	flag.Parse()

	set := map[string]bool{}
	flag.Visit(func(f *flag.Flag) { set[f.Name] = true })
	for _, name := range []string{"batch-size", "max-wait", "defer-max-attempts", "defer-ttl", "retain-messages"} {
		if set[name] {
			logger.Warn("deprecated flag is ignored", "flag", name)
		}
	}
	for _, env := range []string{"DEFER_QUEUE_MAX_ATTEMPTS", "DEFER_QUEUE_TTL", "RETAIN_MESSAGES"} {
		if os.Getenv(env) != "" {
			logger.Warn("deprecated environment variable is ignored", "env", env)
		}
	}

	cfg, err := buildConsumerConfig(rawConfig{
		url: *natsURL, stream: *streamName, subjectPrefix: *subjectPrefix, consumer: *consumerName, dlqSubject: *dlqSubject,
		maxDeliver: *maxDeliver, ackWait: *ackWait, partitions: *partitions, workers: *workers,
		nakSchedule: *nakSchedule, legacyDrain: *legacyDrain,
		shutdownTimeout: *shutdownTimeout, handlerTimeout: *handlerTimeout,
		statsDebounce: *statsDebounce, barrierTimeout: *barrierTimeout,
	})
	if err != nil {
		logger.Error("invalid configuration", "error", err)
		os.Exit(1)
	}
	cfg.BatchSize = *batchSize
	cfg.MaxWait = *maxWait
	cfg.RetainMessages = *retainMessages

	// Metrics and health server first, so that /healthz answers while the
	// databases connect. Deferred first: it stops last, after the consumer
	// drained, so /readyz keeps reporting draining until the end.
	tel := startTelemetry(context.Background(), logger)
	defer stopTelemetry(tel, logger)

	// Connect to MongoDB for bufferized step management only.
	mongoDB, err := database.ConnectMongoDBFromEnv(logger)
	if err != nil {
		logger.Error("mongodb connect failed", "error", err)
		os.Exit(1)
	}
	if mongoDB == nil {
		logger.Error("MONGODB_URI or MONGO_URI not set (required for bufferized step management)")
		os.Exit(1)
	}
	defer func() {
		if err := mongoDB.Close(context.Background()); err != nil {
			logger.Warn("failed to close MongoDB connection", "error", err)
		}
	}()

	// Connect to PostgreSQL (optional — processor continues without it but PG writes will no-op).
	pgDB, err := database.ConnectPostgresFromEnv(logger)
	if err != nil {
		logger.Error("postgres connect failed", "error", err)
		os.Exit(1)
	}
	var pgGormDB *gorm.DB
	var pgSQL *sql.DB
	if pgDB != nil {
		defer func() {
			if closeErr := pgDB.Close(); closeErr != nil {
				logger.Warn("failed to close postgres connection", "error", closeErr)
			}
		}()
		pgGormDB = pgDB.DB
		if sqlDB, sqlErr := pgDB.DB.DB(); sqlErr == nil {
			pgSQL = sqlDB
			telemetry.RegisterPostgresPool("primary", sqlDB)
			defer telemetry.UnregisterPostgresPool("primary")
		}
	}
	pgRepo := postgres.NewPostgresRepository(pgGormDB, logger)

	// Instantiate MongoRepository for the transient per-step live buffer.
	// Invalid HEAVY_FLUSH_CONCURRENCY fails the startup.
	bufferOpts, err := mongodb.OptionsFromEnv(logger)
	if err != nil {
		logger.Error("invalid live step buffer configuration", "error", err)
		os.Exit(1)
	}
	bufferRepo := mongodb.NewMongoRepositoryWithOptions(mongoDB.LiveStepBuffersCollection(), logger, bufferOpts)

	natsConsumer, err := consumer.NewNATSConsumer(cfg, logger, bufferRepo, pgRepo)
	if err != nil {
		logger.Error("failed to create NATS consumer", "error", err)
		os.Exit(1)
	}
	defer func() {
		if err := natsConsumer.Close(); err != nil {
			logger.Warn("failed to close NATS consumer", "error", err)
		}
	}()

	removeChecks := registerReadiness(natsConsumer.Connected, pgSQL, mongoDB.Client)
	defer removeChecks()
	logger.Info("processor service starting",
		"version", version.Version,
		"commit", version.Commit,
		"nats_url", cfg.URL,
		"stream", cfg.StreamName,
		"consumer", cfg.ConsumerName,
		"partitions", cfg.Partitions,
		"workers", cfg.Workers,
		"max_deliver", cfg.MaxDeliver,
		"ack_wait", cfg.AckWait,
		"nak_schedule", cfg.NakSchedule,
		"legacy_drain", cfg.LegacyDrain,
		"shutdown_timeout", cfg.ShutdownTimeout,
		"stats_debounce", cfg.StatsDebounce,
		"run_end_barrier_timeout", cfg.RunEndBarrierTimeout,
		"dlq_subject", cfg.DLQSubject)

	// SIGINT/SIGTERM cancel ctx; Start then drains for at most the shutdown
	// timeout and returns.
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	// Fail /readyz first, before the consumer starts draining.
	context.AfterFunc(ctx, telemetry.SetDraining)

	if err := natsConsumer.Start(ctx); err != nil {
		logger.Error("consumer error", "error", err)
		// os.Exit skips defers: release the connections explicitly.
		stop()
		_ = natsConsumer.Close()
		_ = mongoDB.Close(context.Background())
		stopTelemetry(tel, logger)
		os.Exit(1)
	}
	logger.Info("processor service stopped gracefully")
}

// rawConfig holds the unparsed text of every consumer setting.
type rawConfig struct {
	url, stream, subjectPrefix, consumer, dlqSubject string
	maxDeliver, ackWait, partitions, workers         string
	nakSchedule, legacyDrain                         string
	shutdownTimeout, handlerTimeout                  string
	statsDebounce                                    string
	barrierTimeout                                   string
}

// buildConsumerConfig parses and validates the settings; any malformed value
// is an error so that a typo in a deployment fails at startup instead of
// silently falling back to a default.
func buildConsumerConfig(raw rawConfig) (consumer.NATSConsumerConfig, error) {
	cfg := consumer.NATSConsumerConfig{
		URL: raw.url, StreamName: raw.stream, SubjectPrefix: raw.subjectPrefix,
		ConsumerName: raw.consumer, DLQSubject: raw.dlqSubject,
	}
	if cfg.SubjectPrefix == "" {
		cfg.SubjectPrefix = publisher.DefaultSubjectPrefix
	}
	if cfg.DLQSubject == "" {
		cfg.DLQSubject = cfg.SubjectPrefix + ".dlq"
	}
	var err error
	if cfg.MaxDeliver, err = positiveInt("NATS_MAX_DELIVER", raw.maxDeliver); err != nil {
		return cfg, err
	}
	if cfg.AckWait, err = positiveDuration("NATS_ACK_WAIT", raw.ackWait); err != nil {
		return cfg, err
	}
	if cfg.Partitions, err = positiveInt("NATS_PARTITIONS", raw.partitions); err != nil {
		return cfg, err
	}
	if cfg.Partitions > partition.MaxPartitions {
		return cfg, fmt.Errorf("NATS_PARTITIONS=%d exceeds the maximum of %d", cfg.Partitions, partition.MaxPartitions)
	}
	if cfg.Workers, err = positiveInt("PROCESSOR_WORKERS", raw.workers); err != nil {
		return cfg, err
	}
	if cfg.NakSchedule, err = consumer.ParseNakSchedule(raw.nakSchedule); err != nil {
		return cfg, fmt.Errorf("NATS_NAK_SCHEDULE: %w", err)
	}
	if cfg.LegacyDrain, err = strconv.ParseBool(raw.legacyDrain); err != nil {
		return cfg, fmt.Errorf("NATS_LEGACY_DRAIN=%q: %w", raw.legacyDrain, err)
	}
	if cfg.ShutdownTimeout, err = positiveDuration("PROCESSOR_SHUTDOWN_TIMEOUT", raw.shutdownTimeout); err != nil {
		return cfg, err
	}
	if cfg.HandlerTimeout, err = positiveDuration("PROCESSOR_HANDLER_TIMEOUT", raw.handlerTimeout); err != nil {
		return cfg, err
	}
	if cfg.StatsDebounce, err = positiveDuration("STATS_DEBOUNCE", raw.statsDebounce); err != nil {
		return cfg, err
	}
	if cfg.RunEndBarrierTimeout, err = positiveDuration("RUN_END_BARRIER_TIMEOUT", raw.barrierTimeout); err != nil {
		return cfg, err
	}
	return cfg, nil
}

func positiveInt(name, s string) (int, error) {
	n, err := strconv.Atoi(strings.TrimSpace(s))
	if err != nil || n < 1 {
		return 0, fmt.Errorf("%s=%q must be a positive integer", name, s)
	}
	return n, nil
}

func positiveDuration(name, s string) (time.Duration, error) {
	d, err := time.ParseDuration(strings.TrimSpace(s))
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("%s=%q must be a positive duration such as 15s", name, s)
	}
	return d, nil
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func envOrInt(key string, def int) int {
	if v := os.Getenv(key); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return def
}

func envOrDuration(key string, def time.Duration) time.Duration {
	if v := os.Getenv(key); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			return d
		}
	}
	return def
}

package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"time"

	"github.com/stanterprise/observer/components/query/internal/metricsengine"
	"github.com/stanterprise/observer/internal/database"
	"github.com/stanterprise/observer/internal/telemetry"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

// startMetricsEngine opens the Metrics Engine's own small writable pool. It may use a dedicated
// role (METRICS_POSTGRES_DSN) that can read operational data and write only metric_results.
func startMetricsEngine(ctx context.Context, dsn string, tel *telemetry.Telemetry, logger *slog.Logger) (*metricsengine.Engine, func(), error) {
	cfg, err := metricsConfigFromEnv()
	if err != nil {
		return nil, nil, err
	}
	if override := os.Getenv("METRICS_POSTGRES_DSN"); override != "" {
		dsn = override
	}
	maxOpen, err := positiveInt("METRICS_POSTGRES_MAX_OPEN_CONNS", envOr("METRICS_POSTGRES_MAX_OPEN_CONNS", fmt.Sprint(cfg.MaxInFlight+2)), 1000)
	if err != nil {
		return nil, nil, err
	}
	pool := database.DefaultPostgresPoolConfig()
	pool.MaxOpenConns, pool.MaxIdleConns = maxOpen, min(maxOpen, 2)
	pg, err := database.OpenPostgresWritePool(dsn, pool, logger)
	if err != nil {
		return nil, nil, fmt.Errorf("open metrics PostgreSQL pool: %w", err)
	}
	sqlDB, err := pg.DB.DB()
	if err != nil {
		_ = pg.Close()
		return nil, nil, fmt.Errorf("get metrics PostgreSQL pool: %w", err)
	}
	telemetry.RegisterPostgresPool("query_metrics", sqlDB)
	histogram, err := tel.MeterProvider().Meter("observer-query").Float64Histogram("observer_query_metric_calculation_duration",
		metric.WithDescription("Metric calculation latency by kind (sync or refresh) and outcome (stored, reused, locked, timeout, error)."),
		metric.WithUnit("s"),
		metric.WithExplicitBucketBoundaries(.01, .05, .1, .25, .5, 1, 2, 5, 10))
	if err != nil {
		telemetry.UnregisterPostgresPool("query_metrics")
		_ = pg.Close()
		return nil, nil, fmt.Errorf("register metric calculation metrics: %w", err)
	}
	record := func(ctx context.Context, kind, outcome string, duration time.Duration) {
		histogram.Record(ctx, duration.Seconds(), metric.WithAttributes(attribute.String("kind", kind), attribute.String("outcome", outcome)))
	}
	engine := metricsengine.New(pg.DB, cfg, logger, record)
	engine.Start(ctx)
	effective := engine.Config()
	logger.Info("metrics engine configured", "max_in_flight", effective.MaxInFlight, "fresh_ttl", effective.FreshTTL,
		"stale_ttl", effective.StaleTTL, "statement_timeout", effective.StatementTimeout, "pool_max_open", maxOpen)
	return engine, func() {
		engine.Close()
		telemetry.UnregisterPostgresPool("query_metrics")
		if err := pg.Close(); err != nil {
			logger.Warn("failed to close metrics PostgreSQL pool", "error", err)
		}
	}, nil
}

func metricsConfigFromEnv() (metricsengine.Config, error) {
	cfg := metricsengine.DefaultConfig()
	durations := []struct {
		name   string
		target *time.Duration
	}{
		{"METRICS_FRESH_TTL", &cfg.FreshTTL},
		{"METRICS_STALE_TTL", &cfg.StaleTTL},
		{"METRICS_STATEMENT_TIMEOUT", &cfg.StatementTimeout},
		{"METRICS_CLEANUP_INTERVAL", &cfg.CleanupInterval},
	}
	for _, setting := range durations {
		value := os.Getenv(setting.name)
		if value == "" {
			continue
		}
		parsed, err := time.ParseDuration(value)
		if err != nil || parsed <= 0 {
			return cfg, fmt.Errorf("%s must be a positive duration", setting.name)
		}
		*setting.target = parsed
	}
	if cfg.StaleTTL < cfg.FreshTTL {
		return cfg, fmt.Errorf("METRICS_STALE_TTL must be at least METRICS_FRESH_TTL")
	}
	if cfg.StatementTimeout > 9*time.Second {
		return cfg, fmt.Errorf("METRICS_STATEMENT_TIMEOUT must not exceed 9s, below the API evaluation timeout")
	}
	ints := []struct {
		name   string
		target *int
		max    int
	}{
		{"METRICS_MAX_IN_FLIGHT", &cfg.MaxInFlight, 64},
		{"METRICS_REFRESH_QUEUE", &cfg.RefreshQueue, 10000},
		{"METRICS_MAX_RESULTS_PER_METRIC", &cfg.MaxResultsPerMetric, 100000},
		{"METRICS_MAX_RESULTS", &cfg.MaxResults, 10000000},
	}
	for _, setting := range ints {
		value := os.Getenv(setting.name)
		if value == "" {
			continue
		}
		parsed, err := positiveInt(setting.name, value, setting.max)
		if err != nil {
			return cfg, err
		}
		*setting.target = parsed
	}
	return cfg, nil
}

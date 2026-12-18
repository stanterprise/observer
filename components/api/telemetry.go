package main

import (
	"context"
	"database/sql"
	"log/slog"
	"time"

	"github.com/stanterprise/observer/internal/telemetry"
)

const (
	serviceName = "observer-api"
	// telemetryShutdownTimeout bounds the final metrics export and the stop of
	// the metrics server.
	telemetryShutdownTimeout = 5 * time.Second
)

// checkPostgres is the name of the PostgreSQL readiness check in the /readyz body.
const checkPostgres = "postgres"

// startTelemetry starts the metrics server and exporters. A failure (for
// example METRICS_PORT already bound by another service of the all-in-one
// container) is not fatal: the API runs without metrics and nil is returned.
func startTelemetry(ctx context.Context, logger *slog.Logger) *telemetry.Telemetry {
	cfg := telemetry.ConfigFromEnv(serviceName)
	cfg.Logger = logger
	t, err := telemetry.Setup(ctx, cfg)
	if err != nil {
		logger.Warn("telemetry disabled: could not start the metrics server; set METRICS_PORT to a free port or to off to silence this",
			"metrics_addr", cfg.MetricsAddr, "error", err)
		return nil
	}
	if t.Addr() != "" {
		logger.Info("metrics server listening", "addr", t.Addr())
	}
	return t
}

// stopTelemetry shuts t down; a nil t is ignored.
func stopTelemetry(t *telemetry.Telemetry, logger *slog.Logger) {
	if t == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), telemetryShutdownTimeout)
	defer cancel()
	if err := t.Shutdown(ctx); err != nil {
		logger.Warn("telemetry shutdown failed", "error", err)
	}
}

// registerReadiness installs the /readyz check of the API: PostgreSQL
// reachable. It returns a function that removes the check again.
func registerReadiness(pg *sql.DB) (remove func()) {
	if pg == nil {
		return func() {}
	}
	telemetry.AddReadinessCheck(checkPostgres, pg.PingContext)
	return func() { telemetry.RemoveReadinessCheck(checkPostgres) }
}

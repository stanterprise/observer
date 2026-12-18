package main

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"time"

	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/readpref"

	"github.com/stanterprise/observer/internal/telemetry"
)

const (
	serviceName = "observer-processor"
	// telemetryShutdownTimeout bounds the final metrics export and the stop of
	// the metrics server.
	telemetryShutdownTimeout = 5 * time.Second
)

// startTelemetry starts the metrics server and exporters. A failure (for
// example METRICS_PORT already bound by another service of the all-in-one
// container) is not fatal: the processor runs without metrics and nil is
// returned.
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

// Readiness check names reported in the /readyz body.
const (
	checkNATS     = "nats"
	checkPostgres = "postgres"
	checkMongoDB  = "mongodb"
)

// registerReadiness installs the /readyz checks of the processor: NATS
// connected, PostgreSQL and MongoDB reachable. A nil dependency is skipped. It
// returns a function that removes the checks again.
func registerReadiness(natsConnected func() bool, pg *sql.DB, mongoClient *mongo.Client) (remove func()) {
	if natsConnected != nil {
		telemetry.AddReadinessCheck(checkNATS, func(context.Context) error {
			if !natsConnected() {
				return errors.New("not connected to NATS")
			}
			return nil
		})
	}
	if pg != nil {
		telemetry.AddReadinessCheck(checkPostgres, pg.PingContext)
	}
	if mongoClient != nil {
		telemetry.AddReadinessCheck(checkMongoDB, func(ctx context.Context) error {
			return mongoClient.Ping(ctx, readpref.Primary())
		})
	}
	return func() {
		telemetry.RemoveReadinessCheck(checkNATS)
		telemetry.RemoveReadinessCheck(checkPostgres)
		telemetry.RemoveReadinessCheck(checkMongoDB)
	}
}

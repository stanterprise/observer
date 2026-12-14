package main

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/stanterprise/observer/internal/telemetry"
)

const (
	serviceName = "observer-ingestion"
	// telemetryShutdownTimeout bounds the final metrics export and the stop of
	// the metrics server.
	telemetryShutdownTimeout = 5 * time.Second
)

// checkNATS is the name of the NATS readiness check in the /readyz body.
const checkNATS = "nats"

// startTelemetry starts the metrics server and exporters. A failure (for
// example METRICS_PORT already bound by another service of the all-in-one
// container) is not fatal: ingestion runs without metrics and nil is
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

// registerReadiness installs the /readyz check of ingestion: NATS connected.
// A nil natsConnected (NATS_URL unset: events are acknowledged and dropped)
// registers nothing. It returns a function that removes the check again.
func registerReadiness(natsConnected func() bool) (remove func()) {
	if natsConnected == nil {
		return func() {}
	}
	telemetry.AddReadinessCheck(checkNATS, func(context.Context) error {
		if !natsConnected() {
			return errors.New("not connected to NATS")
		}
		return nil
	})
	return func() { telemetry.RemoveReadinessCheck(checkNATS) }
}

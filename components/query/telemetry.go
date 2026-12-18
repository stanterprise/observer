package main

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5/middleware"
	"github.com/stanterprise/observer/internal/searchhttp"
	"github.com/stanterprise/observer/internal/telemetry"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

func startTelemetry(ctx context.Context, logger *slog.Logger) (*telemetry.Telemetry, metric.Float64Histogram, error) {
	cfg := telemetry.ConfigFromEnv("observer-query")
	cfg.Logger = logger
	tel, err := telemetry.Setup(ctx, cfg)
	if err != nil {
		return nil, nil, fmt.Errorf("start Query telemetry: %w", err)
	}
	histogram, err := tel.MeterProvider().Meter("observer-query").Float64Histogram("observer_query_request_duration",
		metric.WithDescription("Query HTTP request latency; histogram count includes errors, timeouts, and overload."),
		metric.WithUnit("s"),
		metric.WithExplicitBucketBoundaries(.005, .01, .025, .05, .1, .25, .5, 1, 2, 5, 10))
	if err != nil {
		stopTelemetry(tel, logger)
		return nil, nil, fmt.Errorf("register Query request metrics: %w", err)
	}
	logger.Info("query telemetry configured", "addr", tel.Addr())
	return tel, histogram, nil
}

func stopTelemetry(tel *telemetry.Telemetry, logger *slog.Logger) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := tel.Shutdown(ctx); err != nil {
		logger.Warn("Query telemetry shutdown failed", "error", err)
	}
}

func requestBudget(limit int, duration metric.Float64Histogram, logger *slog.Logger) func(http.Handler) http.Handler {
	slots := make(chan struct{}, limit)
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			start := time.Now()
			writer := middleware.NewWrapResponseWriter(w, r.ProtoMajor)
			defer func() {
				status := writer.Status()
				outcome := "completed"
				switch {
				case r.Context().Err() != nil:
					outcome = "cancelled"
				case status == http.StatusGatewayTimeout:
					outcome = "timeout"
				case status == http.StatusServiceUnavailable:
					outcome = "overload"
				case status >= http.StatusBadRequest:
					outcome = "error"
				}
				duration.Record(r.Context(), time.Since(start).Seconds(),
					metric.WithAttributes(attribute.String("outcome", outcome), attribute.Int("http.response.status_code", status)))
				if id := r.Header.Get("X-Request-ID"); len(id) == 26 && strings.Trim(id, "ABCDEFGHIJKLMNOPQRSTUVWXYZ234567") == "" {
					level := slog.LevelDebug
					if status >= 500 {
						level = slog.LevelWarn
					}
					logger.Log(r.Context(), level, "query request", "request_id", id, "status", status, "outcome", outcome)
				}
			}()
			select {
			case slots <- struct{}{}:
				defer func() { <-slots }()
				next.ServeHTTP(writer, r)
			default:
				searchhttp.WriteError(writer, http.StatusServiceUnavailable, "query service busy", nil)
			}
		})
	}
}

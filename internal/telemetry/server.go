package telemetry

import (
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	otelprom "go.opentelemetry.io/otel/exporters/prometheus"
)

// prometheusMetrics is the pull side of the metrics: a reader of the meter
// provider and the handler that serves what it collects.
type prometheusMetrics struct {
	exporter *otelprom.Exporter
	handler  http.Handler
}

// newPrometheus creates a Prometheus registry with the Go runtime and process
// collectors and the exporter that fills it from OpenTelemetry. The registry is
// private to the Telemetry, so nothing is shared with
// prometheus.DefaultRegisterer. The otel_scope_* labels are dropped: all
// instruments come from one scope.
func newPrometheus(logger *slog.Logger) (*prometheusMetrics, error) {
	registry := prometheus.NewRegistry()
	registry.MustRegister(
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
	)
	exporter, err := otelprom.New(otelprom.WithRegisterer(registry), otelprom.WithoutScopeInfo())
	if err != nil {
		return nil, fmt.Errorf("create Prometheus exporter: %w", err)
	}
	// A collection error, such as a metric name used twice, must not turn the
	// whole scrape into an HTTP 500: serve what could be gathered.
	handler := promhttp.HandlerFor(registry, promhttp.HandlerOpts{
		ErrorLog:      promLogger{logger},
		ErrorHandling: promhttp.ContinueOnError,
		Registry:      registry,
	})
	return &prometheusMetrics{
		exporter: exporter,
		handler:  promhttp.InstrumentMetricHandler(registry, handler),
	}, nil
}

// promLogger adapts a slog.Logger to promhttp.Logger.
type promLogger struct{ logger *slog.Logger }

func (l promLogger) Println(v ...any) {
	l.logger.Warn("metrics scrape error", "error", strings.TrimSpace(fmt.Sprintln(v...)))
}

// newMux serves /metrics with metrics, /healthz and /readyz.
func newMux(metrics http.Handler, ready *readiness) http.Handler {
	mux := http.NewServeMux()
	mux.Handle("GET /metrics", metrics)
	mux.Handle("GET /healthz", livenessHandler())
	mux.Handle("GET /readyz", ready.handler())
	return mux
}

// newServer returns the HTTP server of the endpoints. Its timeouts bound what
// a slow or hostile client can hold, as the port is reachable from the network.
func newServer(handler http.Handler, logger *slog.Logger) *http.Server {
	return &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    16 << 10,
		ErrorLog:          slog.NewLogLogger(logger.Handler(), slog.LevelWarn),
	}
}

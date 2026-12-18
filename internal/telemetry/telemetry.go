package telemetry

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/resource"
	semconv "go.opentelemetry.io/otel/semconv/v1.34.0"

	"github.com/stanterprise/observer/internal/version"
)

const (
	// meterName is the instrumentation scope of the instruments of this
	// package.
	meterName = "github.com/stanterprise/observer/internal/telemetry"

	defaultServiceName = "observer"
	defaultMetricsAddr = ":9090"

	envMetricsPort = "METRICS_PORT"
	envServiceName = "OTEL_SERVICE_NAME"

	// defaultShutdownTimeout bounds Telemetry.Shutdown whatever the deadline
	// of its context: the OTLP exporters keep retrying for a minute when the
	// collector is down, which must not hold up the exit of a service.
	defaultShutdownTimeout = 10 * time.Second
	// rollbackTimeout bounds the clean-up of a Setup that failed half way.
	rollbackTimeout = 2 * time.Second
)

// Config configures Setup.
type Config struct {
	// ServiceName is the service.name resource attribute. Default "observer".
	ServiceName string
	// ServiceVersion is the service.version resource attribute. It is omitted
	// when empty.
	ServiceVersion string
	// MetricsAddr is the listen address of the HTTP server that serves
	// /metrics, /healthz and /readyz, for example ":9090" or "127.0.0.1:0".
	// Empty disables the server; the metrics are then only pushed over OTLP.
	MetricsAddr string
	// OTLPEndpoint enables the OTLP metric exporter. It is interpreted like
	// OTEL_EXPORTER_OTLP_ENDPOINT: an http:// or https:// URL, or a bare
	// host:port. For OTLP/HTTP it is a base URL to which /v1/metrics is
	// appended. Empty disables the exporter.
	OTLPEndpoint string
	// Logger receives the logs of the package. Default slog.Default().
	Logger *slog.Logger
}

// ConfigFromEnv reads the configuration of the service from the environment.
//
//	OTEL_SERVICE_NAME                  service.name; service is used when unset
//	METRICS_PORT                       port of the HTTP server: 9090 when unset
//	                                   or empty; "off", "false", "none",
//	                                   "disabled" or "-1" disable the server; "0"
//	                                   picks a free port (see Telemetry.Addr); a
//	                                   host:port value is used as is
//	OTEL_EXPORTER_OTLP_METRICS_ENDPOINT  OTLP endpoint; wins over
//	OTEL_EXPORTER_OTLP_ENDPOINT          the general one; none disables OTLP
//
// The service version is the linker injected internal/version.Version. Setup reads
// the remaining OTEL_* variables itself.
func ConfigFromEnv(service string) Config {
	name := strings.TrimSpace(os.Getenv(envServiceName))
	if name == "" {
		name = service
	}
	return Config{
		ServiceName:    name,
		ServiceVersion: version.Version,
		MetricsAddr:    metricsAddr(os.Getenv(envMetricsPort)),
		OTLPEndpoint:   otlpEndpointFromEnv(),
	}
}

// metricsAddr converts a METRICS_PORT value into a listen address. The empty
// string means that the server is disabled. A value that is neither a port nor
// a switch is returned unchanged so that Setup reports it when listening.
func metricsAddr(v string) string {
	v = strings.TrimSpace(v)
	switch strings.ToLower(v) {
	case "":
		return defaultMetricsAddr
	case "off", "false", "none", "disabled", "-1":
		return ""
	}
	if isDigits(v) {
		return ":" + v
	}
	return v
}

func isDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, c := range s {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

func (c Config) withDefaults() Config {
	if c.Logger == nil {
		c.Logger = slog.Default()
	}
	if c.ServiceName == "" {
		c.ServiceName = defaultServiceName
	}
	return c
}

var (
	processorMetrics = newProcessorMetrics()
	ingestionMetrics = newIngestionMetrics()

	// lifecycleMu serialises Setup and Shutdown; current is the running
	// Telemetry, if any.
	lifecycleMu sync.Mutex
	current     *Telemetry
)

// Processor returns the metrics of the event processor. It never returns nil
// and is safe to call from anywhere at any time: before Setup and after
// Shutdown the returned methods do (almost) nothing, after Setup they record.
func Processor() *ProcessorMetrics { return processorMetrics }

// Ingestion returns the metrics of the ingestion service, with the same
// guarantees as Processor.
func Ingestion() *IngestionMetrics { return ingestionMetrics }

// installAll creates the package's instruments on meter and makes the global
// metric helpers live.
func installAll(meter metric.Meter) error {
	return errors.Join(
		processorMetrics.install(meter),
		ingestionMetrics.install(meter),
		registerPostgresPools(meter),
		registerMongoPools(meter),
	)
}

// uninstallAll turns the global metric helpers back into no-ops.
func uninstallAll() {
	processorMetrics.uninstall()
	ingestionMetrics.uninstall()
	unregisterMongoPools()
}

// Telemetry is the running telemetry of the process, created by Setup.
type Telemetry struct {
	handler  http.Handler
	provider *sdkmetric.MeterProvider

	server *http.Server  // nil when the HTTP server is disabled
	addr   string        // address the HTTP server listens on
	served chan struct{} // closed when the server goroutine has returned

	shutdownTimeout time.Duration
	once            sync.Once
	err             error
}

// Setup starts the telemetry of the process: it creates an OpenTelemetry meter
// provider, serves the Prometheus metrics, health and readiness endpoints on
// cfg.MetricsAddr, pushes the metrics to cfg.OTLPEndpoint if one is set, and
// makes Processor, Ingestion, MongoPoolMonitor and the pool gauges live.
// Callers should defer Telemetry.Shutdown.
//
// Setup returns an error, and starts nothing, if the metrics address cannot be
// bound or the OTLP configuration is invalid (an unsupported protocol or an
// endpoint that is not a host:port or an http(s) URL). The caller decides
// whether that is fatal; calling Setup again with an empty OTLPEndpoint or
// MetricsAddr degrades to the part that works. An OTLP collector that is down
// is not an error: the exporter connects lazily and reports failures in the
// log, at most once a minute per distinct message.
//
// Setup is idempotent. While a Telemetry is running, further calls return it
// and ignore their configuration, so several services sharing a process (the
// all-in-one deployment) share one set of metrics and one server. After
// Shutdown, Setup starts a new instance.
//
// Setup does not replace the global OpenTelemetry meter provider; use
// Telemetry.MeterProvider to instrument other libraries. It does install an
// error handler for the OpenTelemetry SDK that logs through cfg.Logger.
func Setup(ctx context.Context, cfg Config) (*Telemetry, error) {
	lifecycleMu.Lock()
	defer lifecycleMu.Unlock()

	if current != nil {
		return current, nil
	}
	t, err := start(ctx, cfg.withDefaults())
	if err != nil {
		return nil, fmt.Errorf("telemetry: %w", err)
	}
	current = t
	return t, nil
}

// undoStack records how to undo the steps of a Setup that fails half way.
type undoStack []func()

func (u *undoStack) push(f func()) { *u = append(*u, f) }

func (u undoStack) run() {
	for i := len(u) - 1; i >= 0; i-- {
		u[i]()
	}
}

// start performs Setup. The caller holds lifecycleMu.
func start(ctx context.Context, cfg Config) (_ *Telemetry, err error) {
	logger := cfg.Logger

	var undo undoStack
	defer func() {
		if err != nil {
			undo.run()
		}
	}()

	// Validate the OTLP configuration before binding anything.
	var otlp *otlpTarget
	if cfg.OTLPEndpoint != "" {
		target, err := resolveOTLPTarget(cfg.OTLPEndpoint)
		if err != nil {
			return nil, err
		}
		otlp = &target
	}

	var ln net.Listener
	if cfg.MetricsAddr != "" {
		ln, err = net.Listen("tcp", cfg.MetricsAddr)
		if err != nil {
			return nil, fmt.Errorf("listen on %q: %w", cfg.MetricsAddr, err)
		}
		undo.push(func() { _ = ln.Close() })
	}

	metrics, err := newPrometheus(logger)
	if err != nil {
		return nil, err
	}
	opts := []sdkmetric.Option{
		sdkmetric.WithResource(newResource(ctx, cfg)),
		sdkmetric.WithReader(metrics.exporter),
	}
	logAttrs := []any{"service", cfg.ServiceName, "version", cfg.ServiceVersion}
	if otlp != nil {
		interval := exportInterval(logger)
		reader, err := newOTLPReader(ctx, *otlp, interval)
		if err != nil {
			_ = metrics.exporter.Shutdown(ctx)
			return nil, err
		}
		opts = append(opts, sdkmetric.WithReader(reader))
		logAttrs = append(logAttrs,
			"otlp_endpoint", otlp.endpoint.String(), "otlp_protocol", otlp.protocol, "otlp_interval", interval)
	}
	provider := sdkmetric.NewMeterProvider(opts...)
	undo.push(func() {
		rollbackCtx, cancel := context.WithTimeout(context.Background(), rollbackTimeout)
		defer cancel()
		_ = provider.Shutdown(rollbackCtx)
	})

	if err := installAll(provider.Meter(meterName)); err != nil {
		uninstallAll()
		return nil, fmt.Errorf("create instruments: %w", err)
	}

	t := &Telemetry{
		handler:         newMux(metrics.handler, defaultReadiness),
		provider:        provider,
		shutdownTimeout: defaultShutdownTimeout,
	}
	// Readiness and logging are process state that a previous run may have
	// left behind.
	defaultReadiness.draining.Store(false)
	sdkErrors.use(logger)

	if ln != nil {
		t.addr = ln.Addr().String()
		t.server = newServer(t.handler, logger)
		t.served = make(chan struct{})
		go func() {
			defer close(t.served)
			if err := t.server.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
				logger.Error("metrics server stopped", "error", err)
			}
		}()
		logAttrs = append(logAttrs, "metrics_addr", t.addr)
	}
	logger.Info("telemetry started", logAttrs...)
	return t, nil
}

// newResource describes the service. The explicit configuration takes
// precedence over OTEL_RESOURCE_ATTRIBUTES and OTEL_SERVICE_NAME.
func newResource(ctx context.Context, cfg Config) *resource.Resource {
	attrs := []attribute.KeyValue{semconv.ServiceName(cfg.ServiceName)}
	if cfg.ServiceVersion != "" {
		attrs = append(attrs, semconv.ServiceVersion(cfg.ServiceVersion))
	}
	// resource.New always returns a usable resource; an error only means that
	// a detector, here the environment, could only contribute part of it.
	res, err := resource.New(ctx,
		resource.WithFromEnv(),
		resource.WithTelemetrySDK(),
		resource.WithAttributes(attrs...),
	)
	if err != nil {
		cfg.Logger.Warn("telemetry resource is incomplete", "error", err)
	}
	return res
}

// Handler returns the handler of the HTTP endpoints (/metrics, /healthz and
// /readyz). It serves the same requests as the HTTP server, which makes it
// usable in tests and in processes that mount the endpoints on their own
// server; it works even when Config.MetricsAddr is empty.
func (t *Telemetry) Handler() http.Handler { return t.handler }

// Addr returns the address the HTTP server listens on, or the empty string if
// the server is disabled. It reports the port that was picked for port 0.
func (t *Telemetry) Addr() string { return t.addr }

// MeterProvider returns the meter provider behind the metrics, to instrument
// libraries with their own meters (for example the otelgrpc handlers). The
// global OpenTelemetry meter provider is not replaced, see Setup.
func (t *Telemetry) MeterProvider() metric.MeterProvider { return t.provider }

// Shutdown stops the telemetry: it turns the metric helpers back into no-ops,
// pushes the final metrics to the OTLP collector and stops the HTTP server
// gracefully. It returns when both are done or ctx expires, and never takes
// longer than 10 seconds. It is safe to call more than once; later calls
// return the result of the first.
func (t *Telemetry) Shutdown(ctx context.Context) error {
	t.once.Do(func() { t.err = t.shutdown(ctx) })
	return t.err
}

func (t *Telemetry) shutdown(ctx context.Context) error {
	lifecycleMu.Lock()
	if current == t {
		current = nil
		uninstallAll()
		sdkErrors.use(nil)
	}
	lifecycleMu.Unlock()

	ctx, cancel := context.WithTimeout(ctx, t.shutdownTimeout)
	defer cancel()

	// The final export is the slow part when the collector is unreachable, so
	// it runs concurrently with the HTTP server shutdown.
	providerDone := make(chan error, 1)
	go func() { providerDone <- t.provider.Shutdown(ctx) }()

	var errs []error
	if t.server != nil {
		if err := t.server.Shutdown(ctx); err != nil {
			errs = append(errs, fmt.Errorf("stop metrics server: %w", err))
			_ = t.server.Close()
		}
		<-t.served
	}
	select {
	case err := <-providerDone:
		if err != nil {
			errs = append(errs, fmt.Errorf("shut down meter provider: %w", err))
		}
	case <-ctx.Done():
		errs = append(errs, fmt.Errorf("shut down meter provider: %w", ctx.Err()))
	}
	return errors.Join(errs...)
}

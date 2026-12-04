package telemetry

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"path"
	"strconv"
	"strings"
	"time"

	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetricgrpc"
	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetrichttp"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
)

// Standard OpenTelemetry variables read by this package. The OTLP exporters
// read the remaining OTEL_EXPORTER_OTLP_* variables (headers, insecure,
// certificates, compression, timeout, temporality) themselves.
const (
	envOTLPEndpoint        = "OTEL_EXPORTER_OTLP_ENDPOINT"
	envOTLPMetricsEndpoint = "OTEL_EXPORTER_OTLP_METRICS_ENDPOINT"
	envOTLPProtocol        = "OTEL_EXPORTER_OTLP_PROTOCOL"
	envOTLPMetricsProtocol = "OTEL_EXPORTER_OTLP_METRICS_PROTOCOL"
	envExportInterval      = "OTEL_METRIC_EXPORT_INTERVAL"
)

const (
	protocolGRPC = "grpc"
	protocolHTTP = "http/protobuf"

	// defaultExportInterval is how often metrics are pushed over OTLP.
	defaultExportInterval = 15 * time.Second
	// maxExportIntervalMillis rejects intervals that are certainly mistakes
	// (and would overflow time.Duration for absurd values).
	maxExportIntervalMillis = int64(24 * time.Hour / time.Millisecond)

	// otlpMetricsPath is the path of the OTLP/HTTP metrics endpoint.
	otlpMetricsPath = "/v1/metrics"
)

// otlpEndpointFromEnv returns the endpoint configured by the standard
// variables: the metrics-specific one wins over the general one.
func otlpEndpointFromEnv() string {
	for _, key := range [...]string{envOTLPMetricsEndpoint, envOTLPEndpoint} {
		if v := strings.TrimSpace(os.Getenv(key)); v != "" {
			return v
		}
	}
	return ""
}

// otlpProtocolFromEnv returns the protocol configured by the standard
// variables (grpc if none is set) or an error for a protocol that is not
// supported.
func otlpProtocolFromEnv() (string, error) {
	for _, key := range [...]string{envOTLPMetricsProtocol, envOTLPProtocol} {
		v := strings.ToLower(strings.TrimSpace(os.Getenv(key)))
		switch v {
		case "":
			continue
		case protocolGRPC, protocolHTTP:
			return v, nil
		default:
			return "", fmt.Errorf("%s=%q is not supported (use %q or %q)", key, v, protocolGRPC, protocolHTTP)
		}
	}
	return protocolGRPC, nil
}

// exportInterval returns the period of the OTLP export: the standard
// OTEL_METRIC_EXPORT_INTERVAL (milliseconds) or 15 seconds.
func exportInterval(logger *slog.Logger) time.Duration {
	v := strings.TrimSpace(os.Getenv(envExportInterval))
	if v == "" {
		return defaultExportInterval
	}
	ms, err := strconv.ParseInt(v, 10, 64)
	if err != nil || ms <= 0 || ms > maxExportIntervalMillis {
		logger.Warn("ignoring invalid "+envExportInterval+"; expected a number of milliseconds between 1 and 86400000",
			"value", v, "using", defaultExportInterval)
		return defaultExportInterval
	}
	return time.Duration(ms) * time.Millisecond
}

// otlpEndpoint is a parsed OTLP endpoint.
type otlpEndpoint struct {
	scheme string // "http" or "https"; empty for a bare host:port
	host   string // host[:port]
	path   string // URL path; empty if there is none
}

// parseOTLPEndpoint accepts a URL (http:// or https://) or a bare host:port.
// Any userinfo is dropped: the exporters ignore it and credentials belong in
// OTEL_EXPORTER_OTLP_HEADERS.
func parseOTLPEndpoint(raw string) (otlpEndpoint, error) {
	raw = strings.TrimSpace(raw)
	target := raw
	hasScheme := strings.Contains(raw, "://")
	if !hasScheme {
		target = "//" + raw
	}
	u, err := url.Parse(target)
	if err != nil {
		// The message of a *url.Error contains the whole URL, which may carry
		// credentials.
		var uerr *url.Error
		if errors.As(err, &uerr) {
			err = uerr.Err
		}
		return otlpEndpoint{}, fmt.Errorf("invalid OTLP endpoint: %w", err)
	}
	if u.Hostname() == "" {
		return otlpEndpoint{}, errors.New("invalid OTLP endpoint: no host")
	}
	ep := otlpEndpoint{host: u.Host, path: u.Path}
	if hasScheme {
		ep.scheme = strings.ToLower(u.Scheme)
		if ep.scheme != "http" && ep.scheme != "https" {
			return otlpEndpoint{}, fmt.Errorf("invalid OTLP endpoint: scheme %q is not supported (use http or https)", u.Scheme)
		}
	}
	return ep, nil
}

// String renders the endpoint for logs, without credentials.
func (e otlpEndpoint) String() string {
	if e.scheme == "" {
		return e.host + e.path
	}
	return e.scheme + "://" + e.host + e.path
}

// otlpTarget is a validated OTLP destination.
type otlpTarget struct {
	protocol string
	endpoint otlpEndpoint
	// fromEnv reports that the exporter finds the endpoint in the standard
	// environment variables itself. That keeps the specified difference between
	// OTEL_EXPORTER_OTLP_ENDPOINT (a base URL that gets /v1/metrics appended for
	// OTLP/HTTP) and OTEL_EXPORTER_OTLP_METRICS_ENDPOINT (used as is), and the
	// scheme based choice between TLS and plaintext.
	fromEnv bool
}

// resolveOTLPTarget validates endpoint and the protocol variables without
// touching the network.
func resolveOTLPTarget(endpoint string) (otlpTarget, error) {
	protocol, err := otlpProtocolFromEnv()
	if err != nil {
		return otlpTarget{}, err
	}
	ep, err := parseOTLPEndpoint(endpoint)
	if err != nil {
		return otlpTarget{}, err
	}
	// The exporters cannot tell a bare host:port from a URL with the scheme
	// "host", so a bare endpoint is always passed explicitly.
	fromEnv := ep.scheme != "" && strings.TrimSpace(endpoint) == otlpEndpointFromEnv()
	return otlpTarget{protocol: protocol, endpoint: ep, fromEnv: fromEnv}, nil
}

// newOTLPReader creates a reader that pushes metrics to target every interval.
// The exporters connect lazily, so an unreachable collector does not delay or
// fail the call; the failures are reported when exporting.
func newOTLPReader(ctx context.Context, target otlpTarget, interval time.Duration) (sdkmetric.Reader, error) {
	var (
		exp sdkmetric.Exporter
		err error
	)
	switch target.protocol {
	case protocolHTTP:
		exp, err = otlpmetrichttp.New(ctx, httpOptions(target)...)
	default:
		exp, err = otlpmetricgrpc.New(ctx, grpcOptions(target)...)
	}
	if err != nil {
		return nil, fmt.Errorf("create OTLP %s exporter: %w", target.protocol, err)
	}
	return sdkmetric.NewPeriodicReader(exp, sdkmetric.WithInterval(interval)), nil
}

// grpcOptions returns the endpoint options of the OTLP/gRPC exporter. They
// take precedence over the environment. A URL selects TLS by its scheme; for
// a bare host:port the exporter's default (TLS unless
// OTEL_EXPORTER_OTLP_INSECURE=true) applies.
func grpcOptions(t otlpTarget) []otlpmetricgrpc.Option {
	switch {
	case t.fromEnv:
		return nil
	case t.endpoint.scheme != "":
		return []otlpmetricgrpc.Option{otlpmetricgrpc.WithEndpointURL(t.endpoint.scheme + "://" + t.endpoint.host)}
	default:
		return []otlpmetricgrpc.Option{otlpmetricgrpc.WithEndpoint(t.endpoint.host)}
	}
}

// httpOptions returns the endpoint options of the OTLP/HTTP exporter. They
// take precedence over the environment. The endpoint is a base URL: the signal
// path /v1/metrics is appended unless the URL already ends in it.
func httpOptions(t otlpTarget) []otlpmetrichttp.Option {
	urlPath := metricsURLPath(t.endpoint.path)
	switch {
	case t.fromEnv:
		return nil
	case t.endpoint.scheme != "":
		return []otlpmetrichttp.Option{otlpmetrichttp.WithEndpointURL(t.endpoint.scheme + "://" + t.endpoint.host + urlPath)}
	default:
		return []otlpmetrichttp.Option{otlpmetrichttp.WithEndpoint(t.endpoint.host), otlpmetrichttp.WithURLPath(urlPath)}
	}
}

// metricsURLPath returns the OTLP/HTTP request path for a base path.
func metricsURLPath(base string) string {
	p := path.Clean("/" + base)
	if strings.HasSuffix(p, otlpMetricsPath) {
		return p
	}
	return path.Join(p, otlpMetricsPath)
}

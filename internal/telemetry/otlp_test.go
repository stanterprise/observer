package telemetry

import (
	"compress/gzip"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	colmetricspb "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	metricspb "go.opentelemetry.io/proto/otlp/metrics/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/proto"
)

func TestOTLPEndpointFromEnv(t *testing.T) {
	tests := []struct {
		name string
		env  map[string]string
		want string
	}{
		{"unset", nil, ""},
		{"general", map[string]string{envOTLPEndpoint: "http://general:4317"}, "http://general:4317"},
		{"metrics specific", map[string]string{envOTLPMetricsEndpoint: "http://metrics:4317"}, "http://metrics:4317"},
		{
			"metrics specific wins",
			map[string]string{envOTLPEndpoint: "http://general:4317", envOTLPMetricsEndpoint: "http://metrics:4317"},
			"http://metrics:4317",
		},
		{
			"blank counts as unset",
			map[string]string{envOTLPEndpoint: "http://general:4317", envOTLPMetricsEndpoint: "  "},
			"http://general:4317",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for k, v := range tt.env {
				t.Setenv(k, v)
			}
			if got := otlpEndpointFromEnv(); got != tt.want {
				t.Errorf("otlpEndpointFromEnv() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestOTLPProtocolFromEnv(t *testing.T) {
	tests := []struct {
		name    string
		env     map[string]string
		want    string
		wantErr string
	}{
		{name: "default is grpc", want: protocolGRPC},
		{name: "grpc", env: map[string]string{envOTLPProtocol: "grpc"}, want: protocolGRPC},
		{name: "http", env: map[string]string{envOTLPProtocol: "http/protobuf"}, want: protocolHTTP},
		{name: "case and space are ignored", env: map[string]string{envOTLPProtocol: " HTTP/Protobuf "}, want: protocolHTTP},
		{
			name: "metrics specific wins",
			env:  map[string]string{envOTLPProtocol: "grpc", envOTLPMetricsProtocol: "http/protobuf"},
			want: protocolHTTP,
		},
		{name: "blank counts as unset", env: map[string]string{envOTLPProtocol: " ", envOTLPMetricsProtocol: ""}, want: protocolGRPC},
		{name: "http/json is not supported", env: map[string]string{envOTLPProtocol: "http/json"}, wantErr: envOTLPProtocol},
		{
			name:    "an unsupported metrics protocol is not masked by the general one",
			env:     map[string]string{envOTLPProtocol: "grpc", envOTLPMetricsProtocol: "udp"},
			wantErr: envOTLPMetricsProtocol,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for k, v := range tt.env {
				t.Setenv(k, v)
			}
			got, err := otlpProtocolFromEnv()
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("error = %v, want one naming %s", err, tt.wantErr)
				}
				return
			}
			if err != nil || got != tt.want {
				t.Errorf("otlpProtocolFromEnv() = %q, %v; want %q", got, err, tt.want)
			}
		})
	}
}

func TestExportInterval(t *testing.T) {
	tests := []struct {
		env  string
		want time.Duration
		warn bool
	}{
		{"", 15 * time.Second, false},
		{"  ", 15 * time.Second, false},
		{"100", 100 * time.Millisecond, false},
		{" 250 ", 250 * time.Millisecond, false},
		{"60000", time.Minute, false},
		{"86400000", 24 * time.Hour, false},
		{"86400001", 15 * time.Second, true},
		{"0", 15 * time.Second, true},
		{"-5", 15 * time.Second, true},
		{"abc", 15 * time.Second, true},
		{"1.5", 15 * time.Second, true},
		{"15s", 15 * time.Second, true},
		{"99999999999999999999", 15 * time.Second, true},
	}
	for _, tt := range tests {
		t.Run(tt.env, func(t *testing.T) {
			t.Setenv(envExportInterval, tt.env)
			logger, logs := newTestLogger()
			if got := exportInterval(logger); got != tt.want {
				t.Errorf("exportInterval() = %v, want %v", got, tt.want)
			}
			if warned := strings.Contains(logs.String(), "level=WARN"); warned != tt.warn {
				t.Errorf("warning logged = %v, want %v; logs: %q", warned, tt.warn, logs.String())
			}
		})
	}
}

func TestParseOTLPEndpoint(t *testing.T) {
	tests := []struct {
		in      string
		want    otlpEndpoint
		wantStr string
		wantErr string
	}{
		{in: "collector:4317", want: otlpEndpoint{host: "collector:4317"}, wantStr: "collector:4317"},
		{in: "  collector:4317  ", want: otlpEndpoint{host: "collector:4317"}, wantStr: "collector:4317"},
		{in: "collector", want: otlpEndpoint{host: "collector"}, wantStr: "collector"},
		{in: "[::1]:4317", want: otlpEndpoint{host: "[::1]:4317"}, wantStr: "[::1]:4317"},
		{in: "collector:4317/otlp", want: otlpEndpoint{host: "collector:4317", path: "/otlp"}, wantStr: "collector:4317/otlp"},
		{in: "http://collector:4318", want: otlpEndpoint{scheme: "http", host: "collector:4318"}, wantStr: "http://collector:4318"},
		{
			in:      "HTTPS://Collector:4318/otlp/",
			want:    otlpEndpoint{scheme: "https", host: "Collector:4318", path: "/otlp/"},
			wantStr: "https://Collector:4318/otlp/",
		},
		// Credentials are dropped and must never reach the logs.
		{in: "http://user:secret@collector:4318", want: otlpEndpoint{scheme: "http", host: "collector:4318"}, wantStr: "http://collector:4318"},
		{in: "user:secret@collector:4317", want: otlpEndpoint{host: "collector:4317"}, wantStr: "collector:4317"},
		{in: "", wantErr: "no host"},
		{in: "http://", wantErr: "no host"},
		{in: "ftp://collector", wantErr: `scheme "ftp"`},
		{in: "unix:///tmp/otel.sock", wantErr: "invalid OTLP endpoint"},
		{in: "collector:port", wantErr: "invalid OTLP endpoint"},
		{in: "http://user:secret@collector:bad%zz", wantErr: "invalid OTLP endpoint"},
	}
	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			got, err := parseOTLPEndpoint(tt.in)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("error = %v, want one containing %q", err, tt.wantErr)
				}
				if strings.Contains(err.Error(), "secret") {
					t.Errorf("error %q leaks the credentials of the endpoint", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got != tt.want {
				t.Errorf("parseOTLPEndpoint(%q) = %+v, want %+v", tt.in, got, tt.want)
			}
			if s := got.String(); s != tt.wantStr || strings.Contains(s, "secret") {
				t.Errorf("String() = %q, want %q", s, tt.wantStr)
			}
		})
	}
}

func TestMetricsURLPath(t *testing.T) {
	tests := []struct{ base, want string }{
		{"", "/v1/metrics"},
		{"/", "/v1/metrics"},
		{"/otlp", "/otlp/v1/metrics"},
		{"/otlp/", "/otlp/v1/metrics"},
		{"/v1/metrics", "/v1/metrics"},
		{"/otlp/v1/metrics", "/otlp/v1/metrics"},
		{"/a/../b", "/b/v1/metrics"},
	}
	for _, tt := range tests {
		if got := metricsURLPath(tt.base); got != tt.want {
			t.Errorf("metricsURLPath(%q) = %q, want %q", tt.base, got, tt.want)
		}
	}
}

func TestResolveOTLPTarget(t *testing.T) {
	tests := []struct {
		name         string
		endpoint     string
		env          map[string]string
		wantProtocol string
		wantFromEnv  bool
		wantErr      string
	}{
		{name: "explicit URL", endpoint: "http://collector:4317", wantProtocol: protocolGRPC},
		{
			name:         "URL equal to the general variable is left to the exporter",
			endpoint:     "http://collector:4318",
			env:          map[string]string{envOTLPEndpoint: "http://collector:4318", envOTLPProtocol: "http/protobuf"},
			wantProtocol: protocolHTTP,
			wantFromEnv:  true,
		},
		{
			name:         "URL equal to the metrics variable is left to the exporter",
			endpoint:     "http://collector:4318/ingest",
			env:          map[string]string{envOTLPMetricsEndpoint: "http://collector:4318/ingest"},
			wantProtocol: protocolGRPC,
			wantFromEnv:  true,
		},
		{
			// The exporter would read the metrics variable instead.
			name:     "the general variable is shadowed by the metrics variable",
			endpoint: "http://general:4318",
			env: map[string]string{
				envOTLPEndpoint:        "http://general:4318",
				envOTLPMetricsEndpoint: "http://metrics:4318",
			},
			wantProtocol: protocolGRPC,
		},
		{
			// url.Parse reads "collector:4317" as the scheme "collector".
			name:         "a bare endpoint is never left to the exporter",
			endpoint:     "collector:4317",
			env:          map[string]string{envOTLPEndpoint: "collector:4317"},
			wantProtocol: protocolGRPC,
		},
		{name: "unsupported protocol", endpoint: "http://collector:4317", env: map[string]string{envOTLPProtocol: "http/json"}, wantErr: "not supported"},
		{name: "unsupported scheme", endpoint: "ftp://collector", wantErr: "scheme"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for k, v := range tt.env {
				t.Setenv(k, v)
			}
			got, err := resolveOTLPTarget(tt.endpoint)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("error = %v, want one containing %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got.protocol != tt.wantProtocol || got.fromEnv != tt.wantFromEnv {
				t.Errorf("resolveOTLPTarget(%q) = protocol %q fromEnv %v; want %q %v",
					tt.endpoint, got.protocol, got.fromEnv, tt.wantProtocol, tt.wantFromEnv)
			}
		})
	}
}

// export is one OTLP request received by a fake collector.
type export struct {
	req    *colmetricspb.ExportMetricsServiceRequest
	path   string              // request path of OTLP/HTTP; empty for gRPC
	header map[string][]string // HTTP headers or gRPC metadata; lower-case keys
}

// fakeCollector records the exports it receives.
type fakeCollector struct {
	mu      sync.Mutex
	exports []export
}

func (c *fakeCollector) record(e export) {
	c.mu.Lock()
	c.exports = append(c.exports, e)
	c.mu.Unlock()
}

func (c *fakeCollector) snapshot() []export {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.exports)
}

// await returns the first export for which ok holds, waiting for it to arrive.
func (c *fakeCollector) await(t *testing.T, ok func(export) bool) export {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		for _, e := range c.snapshot() {
			if ok(e) {
				return e
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("the collector did not receive a matching export; it received %d exports", len(c.snapshot()))
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// startHTTPCollector serves OTLP/HTTP with protobuf bodies.
func startHTTPCollector(t *testing.T) (*httptest.Server, *fakeCollector) {
	t.Helper()
	c := &fakeCollector{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body io.Reader = r.Body
		if r.Header.Get("Content-Encoding") == "gzip" {
			zr, err := gzip.NewReader(r.Body)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			defer func() {
				if err := zr.Close(); err != nil {
					t.Errorf("close gzip reader: %v", err)
				}
			}()
			body = zr
		}
		raw, err := io.ReadAll(body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		var req colmetricspb.ExportMetricsServiceRequest
		if err := proto.Unmarshal(raw, &req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		header := make(map[string][]string, len(r.Header))
		for k, v := range r.Header {
			header[strings.ToLower(k)] = v
		}
		c.record(export{req: &req, path: r.URL.Path, header: header})
		w.Header().Set("Content-Type", "application/x-protobuf")
	}))
	t.Cleanup(srv.Close)
	return srv, c
}

type grpcCollector struct {
	colmetricspb.UnimplementedMetricsServiceServer
	c *fakeCollector
}

func (g grpcCollector) Export(ctx context.Context, req *colmetricspb.ExportMetricsServiceRequest) (*colmetricspb.ExportMetricsServiceResponse, error) {
	md, _ := metadata.FromIncomingContext(ctx)
	g.c.record(export{req: req, header: md})
	return &colmetricspb.ExportMetricsServiceResponse{}, nil
}

// startGRPCCollector serves OTLP/gRPC in plaintext and returns its address.
func startGRPCCollector(t *testing.T) (string, *fakeCollector) {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	c := &fakeCollector{}
	srv := grpc.NewServer()
	colmetricspb.RegisterMetricsServiceServer(srv, grpcCollector{c: c})
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)
	return lis.Addr().String(), c
}

// closedAddr returns a loopback address that nothing listens on.
func closedAddr(t *testing.T) string {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := lis.Addr().String()
	if err := lis.Close(); err != nil {
		t.Fatal(err)
	}
	return addr
}

func attrMap(kvs []*commonpb.KeyValue) map[string]string {
	m := make(map[string]string, len(kvs))
	for _, kv := range kvs {
		m[kv.GetKey()] = kv.GetValue().GetStringValue()
	}
	return m
}

func exportedMetric(req *colmetricspb.ExportMetricsServiceRequest, name string) *metricspb.Metric {
	for _, rm := range req.GetResourceMetrics() {
		for _, sm := range rm.GetScopeMetrics() {
			for _, m := range sm.GetMetrics() {
				if m.GetName() == name {
					return m
				}
			}
		}
	}
	return nil
}

// messageCount returns the exported value of observer_processor_messages for
// an event type and result.
func messageCount(req *colmetricspb.ExportMetricsServiceRequest, eventType, result string) (int64, bool) {
	m := exportedMetric(req, "observer_processor_messages")
	for _, dp := range m.GetSum().GetDataPoints() {
		a := attrMap(dp.GetAttributes())
		if a["type"] == eventType && a["result"] == result {
			return dp.GetAsInt(), true
		}
	}
	return 0, false
}

func carries(eventType string) func(export) bool {
	return func(e export) bool {
		_, ok := messageCount(e.req, eventType, ResultOK)
		return ok
	}
}

// checkExport verifies what MessageHandled(eventType, ResultOK, d) must have
// produced.
func checkExport(t *testing.T, req *colmetricspb.ExportMetricsServiceRequest, eventType string) {
	t.Helper()
	if v, ok := messageCount(req, eventType, ResultOK); !ok || v != 1 {
		t.Errorf("observer_processor_messages{type=%q,result=ok} = %d (exported: %v), want 1", eventType, v, ok)
	}
	if sum := exportedMetric(req, "observer_processor_messages").GetSum(); sum == nil || !sum.GetIsMonotonic() {
		t.Errorf("observer_processor_messages is not a monotonic sum: %v", sum)
	}

	hist := exportedMetric(req, "observer_processor_handler_duration")
	if hist == nil {
		t.Fatal("observer_processor_handler_duration is not exported")
	}
	if hist.GetUnit() != "s" {
		t.Errorf("handler duration unit = %q, want s", hist.GetUnit())
	}
	var count uint64
	for _, dp := range hist.GetHistogram().GetDataPoints() {
		if attrMap(dp.GetAttributes())["type"] != eventType {
			continue
		}
		count = dp.GetCount()
		if !slices.Equal(dp.GetExplicitBounds(), handlerBuckets) {
			t.Errorf("handler duration buckets = %v, want %v", dp.GetExplicitBounds(), handlerBuckets)
		}
	}
	if count != 1 {
		t.Errorf("handler duration samples = %d, want 1", count)
	}
}

func checkResource(t *testing.T, req *colmetricspb.ExportMetricsServiceRequest, name, version string) {
	t.Helper()
	rms := req.GetResourceMetrics()
	if len(rms) != 1 {
		t.Fatalf("export has %d resources, want 1", len(rms))
	}
	res := attrMap(rms[0].GetResource().GetAttributes())
	if res["service.name"] != name || res["service.version"] != version {
		t.Errorf("resource = %v, want service.name=%s service.version=%s", res, name, version)
	}
}

func checkHeader(t *testing.T, e export, key, want string) {
	t.Helper()
	if got := e.header[key]; len(got) != 1 || got[0] != want {
		t.Errorf("header %s = %v, want %q", key, got, want)
	}
}

// flush shuts tel down, which pushes the final metrics to the collector.
func flush(t *testing.T, tel *Telemetry) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := tel.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
}

func TestOTLPOverGRPC(t *testing.T) {
	addr, got := startGRPCCollector(t)
	t.Setenv("OTEL_EXPORTER_OTLP_HEADERS", "authorization=Bearer s3cret,x-tenant=acme")
	cfg := testConfig()
	cfg.OTLPEndpoint = "http://" + addr
	tel := startTelemetry(t, cfg)

	Processor().MessageHandled("otlp.grpc", ResultOK, 5*time.Millisecond)

	// Prometheus and OTLP are two readers of the same provider.
	wantValue(t, scrape(t, tel), "observer_processor_messages_total",
		map[string]string{"type": "otlp.grpc", "result": "ok"}, 1)

	// The final export at Shutdown makes the delivery deterministic.
	flush(t, tel)
	e := got.await(t, carries("otlp.grpc"))
	checkResource(t, e.req, "observer-test", "1.2.3")
	checkExport(t, e.req, "otlp.grpc")
	checkHeader(t, e, "authorization", "Bearer s3cret")
	checkHeader(t, e, "x-tenant", "acme")
}

func TestOTLPOverHTTP(t *testing.T) {
	srv, got := startHTTPCollector(t)
	t.Setenv("OTEL_EXPORTER_OTLP_PROTOCOL", "http/protobuf")
	t.Setenv("OTEL_EXPORTER_OTLP_HEADERS", "authorization=Bearer s3cret")
	t.Setenv("OTEL_EXPORTER_OTLP_COMPRESSION", "gzip")
	cfg := testConfig()
	cfg.OTLPEndpoint = srv.URL + "/otlp" // a base URL: the signal path is appended
	tel := startTelemetry(t, cfg)

	Processor().MessageHandled("otlp.http", ResultOK, 5*time.Millisecond)
	flush(t, tel)

	e := got.await(t, carries("otlp.http"))
	if e.path != "/otlp/v1/metrics" {
		t.Errorf("request path = %q, want /otlp/v1/metrics", e.path)
	}
	checkResource(t, e.req, "observer-test", "1.2.3")
	checkExport(t, e.req, "otlp.http")
	checkHeader(t, e, "authorization", "Bearer s3cret")
	checkHeader(t, e, "content-type", "application/x-protobuf")
	checkHeader(t, e, "content-encoding", "gzip")
}

func TestOTLPHTTPEndpointWithTheSignalPath(t *testing.T) {
	srv, got := startHTTPCollector(t)
	t.Setenv("OTEL_EXPORTER_OTLP_PROTOCOL", "http/protobuf")
	cfg := testConfig()
	cfg.OTLPEndpoint = srv.URL + "/v1/metrics"
	tel := startTelemetry(t, cfg)

	Processor().MessageHandled("otlp.signalpath", ResultOK, time.Millisecond)
	flush(t, tel)
	if e := got.await(t, carries("otlp.signalpath")); e.path != "/v1/metrics" {
		t.Errorf("request path = %q, want /v1/metrics (not doubled)", e.path)
	}
}

func TestOTLPFromStandardEnvironment(t *testing.T) {
	tests := []struct {
		name     string
		env      map[string]string
		wantPath string
	}{
		{
			name:     "the general endpoint is a base URL",
			env:      map[string]string{envOTLPEndpoint: "{srv}/base"},
			wantPath: "/base/v1/metrics",
		},
		{
			name:     "the general endpoint without a path",
			env:      map[string]string{envOTLPEndpoint: "{srv}"},
			wantPath: "/v1/metrics",
		},
		{
			name:     "the metrics endpoint is used as it is",
			env:      map[string]string{envOTLPMetricsEndpoint: "{srv}/custom/ingest"},
			wantPath: "/custom/ingest",
		},
		{
			name: "the metrics endpoint wins over the general one",
			env: map[string]string{
				envOTLPMetricsEndpoint: "{srv}/custom/ingest",
				envOTLPEndpoint:        "http://unused.invalid:1",
			},
			wantPath: "/custom/ingest",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv, got := startHTTPCollector(t)
			t.Setenv(envOTLPProtocol, protocolHTTP)
			for k, v := range tt.env {
				t.Setenv(k, strings.ReplaceAll(v, "{srv}", srv.URL))
			}
			t.Setenv(envServiceName, "env-service")

			cfg := ConfigFromEnv("ignored")
			cfg.MetricsAddr = "127.0.0.1:0"
			cfg.Logger, _ = newTestLogger()
			tel := startTelemetry(t, cfg)

			Processor().MessageHandled("otlp.env", ResultOK, time.Millisecond)
			flush(t, tel)

			e := got.await(t, carries("otlp.env"))
			if e.path != tt.wantPath {
				t.Errorf("request path = %q, want %q", e.path, tt.wantPath)
			}
			checkResource(t, e.req, "env-service", cfg.ServiceVersion)
		})
	}
}

func TestOTLPBareEndpoint(t *testing.T) {
	// A bare host:port has no scheme to choose between TLS and plaintext: TLS
	// applies unless OTEL_EXPORTER_OTLP_INSECURE says otherwise.
	t.Run("grpc", func(t *testing.T) {
		addr, got := startGRPCCollector(t)
		t.Setenv("OTEL_EXPORTER_OTLP_INSECURE", "true")
		cfg := testConfig()
		cfg.OTLPEndpoint = addr
		tel := startTelemetry(t, cfg)

		Processor().MessageHandled("otlp.bare.grpc", ResultOK, time.Millisecond)
		flush(t, tel)
		got.await(t, carries("otlp.bare.grpc"))
	})
	t.Run("http", func(t *testing.T) {
		srv, got := startHTTPCollector(t)
		t.Setenv("OTEL_EXPORTER_OTLP_PROTOCOL", "http/protobuf")
		t.Setenv("OTEL_EXPORTER_OTLP_INSECURE", "true")
		cfg := testConfig()
		cfg.OTLPEndpoint = srv.Listener.Addr().String()
		tel := startTelemetry(t, cfg)

		Processor().MessageHandled("otlp.bare.http", ResultOK, time.Millisecond)
		flush(t, tel)
		if e := got.await(t, carries("otlp.bare.http")); e.path != "/v1/metrics" {
			t.Errorf("request path = %q, want /v1/metrics", e.path)
		}
	})
}

func TestOTLPPeriodicExport(t *testing.T) {
	addr, got := startGRPCCollector(t)
	t.Setenv("OTEL_METRIC_EXPORT_INTERVAL", "50")
	cfg := testConfig()
	cfg.OTLPEndpoint = "http://" + addr
	startTelemetry(t, cfg)

	// No Shutdown: the metrics arrive because the interval is honoured.
	Processor().MessageHandled("otlp.periodic", ResultOK, time.Millisecond)
	got.await(t, carries("otlp.periodic"))
}

func TestSetupRejectsInvalidOTLPConfig(t *testing.T) {
	tests := []struct {
		name     string
		endpoint string
		env      map[string]string
		wantErr  string
	}{
		{name: "unsupported scheme", endpoint: "ftp://collector:4317", wantErr: `scheme "ftp"`},
		{name: "no host", endpoint: "http://", wantErr: "no host"},
		{name: "bad port", endpoint: "collector:port", wantErr: "invalid OTLP endpoint"},
		{
			name:     "unsupported protocol",
			endpoint: "http://collector:4317",
			env:      map[string]string{envOTLPProtocol: "http/json"},
			wantErr:  envOTLPProtocol,
		},
		{
			name:     "unsupported metrics protocol",
			endpoint: "http://collector:4317",
			env:      map[string]string{envOTLPMetricsProtocol: "udp"},
			wantErr:  envOTLPMetricsProtocol,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for k, v := range tt.env {
				t.Setenv(k, v)
			}
			cfg := testConfig()
			cfg.OTLPEndpoint = tt.endpoint
			tel, err := Setup(context.Background(), cfg)
			if err == nil {
				_ = tel.Shutdown(context.Background())
				t.Fatal("Setup accepted the configuration")
			}
			if !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("error %q does not contain %q", err, tt.wantErr)
			}
			if tel != nil || Processor().live() != nil {
				t.Error("a failed Setup left something running")
			}

			// The caller decides: dropping the exporter degrades to
			// Prometheus only.
			cfg.OTLPEndpoint = ""
			startTelemetry(t, cfg)
		})
	}
}

func TestOTLPUnreachableCollector(t *testing.T) {
	for _, protocol := range []string{protocolGRPC, protocolHTTP} {
		t.Run(protocol, func(t *testing.T) {
			t.Setenv(envOTLPProtocol, protocol)
			t.Setenv(envExportInterval, "50")
			logger, logs := newTestLogger()
			cfg := testConfig()
			cfg.Logger = logger
			cfg.OTLPEndpoint = "http://" + closedAddr(t)

			// A collector that is down is not an error and does not delay
			// Setup: the exporters connect lazily.
			start := time.Now()
			tel, err := Setup(context.Background(), cfg)
			if err != nil {
				t.Fatalf("Setup: %v", err)
			}
			if d := time.Since(start); d > 2*time.Second {
				t.Errorf("Setup took %v", d)
			}
			t.Cleanup(func() { _ = tel.Shutdown(context.Background()) })

			// Recording and the Prometheus endpoint do not depend on it.
			Processor().MessageHandled("otlp.down", ResultOK, time.Millisecond)
			wantValue(t, scrape(t, tel), "observer_processor_messages_total",
				map[string]string{"type": "otlp.down", "result": "ok"}, 1)

			// Shutdown gives up on the final export when its context expires.
			ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
			defer cancel()
			start = time.Now()
			_ = tel.Shutdown(ctx)
			if d := time.Since(start); d > 5*time.Second {
				t.Errorf("Shutdown took %v with a 500ms deadline", d)
			}
			if !strings.Contains(logs.String(), "telemetry started") {
				t.Errorf("logs do not contain the start message: %q", logs.String())
			}
		})
	}
}

func TestOTLPExportFailuresAreLoggedOnce(t *testing.T) {
	// OTLP/HTTP fails immediately on a refused connection, so with a 50ms
	// interval the same failure recurs many times a second.
	t.Setenv(envOTLPProtocol, protocolHTTP)
	t.Setenv(envExportInterval, "50")
	logger, logs := newTestLogger()
	cfg := testConfig()
	cfg.Logger = logger
	cfg.OTLPEndpoint = "http://" + closedAddr(t)
	tel, err := Setup(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	// The final export fails too, which Shutdown reports.
	t.Cleanup(func() { _ = tel.Shutdown(context.Background()) })

	deadline := time.Now().Add(10 * time.Second)
	for !strings.Contains(logs.String(), "OpenTelemetry error") {
		if time.Now().After(deadline) {
			t.Fatalf("the failed exports were not logged; logs: %q", logs.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(400 * time.Millisecond) // several more failed intervals
	if n := strings.Count(logs.String(), "OpenTelemetry error"); n != 1 {
		t.Errorf("the failure was logged %d times, want once:\n%s", n, logs.String())
	}
}

func TestShutdownIsBoundedByItsOwnTimeout(t *testing.T) {
	// The gRPC exporter retries a failed export for a minute; a service that
	// is exiting must not wait for that, whatever context it passes.
	t.Setenv(envOTLPProtocol, protocolGRPC)
	cfg := testConfig()
	cfg.OTLPEndpoint = "http://" + closedAddr(t)
	tel, err := Setup(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	tel.shutdownTimeout = 300 * time.Millisecond
	Processor().MessageHandled("otlp.bounded", ResultOK, time.Millisecond)

	start := time.Now()
	err = tel.Shutdown(context.Background())
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("Shutdown took %v with a 300ms cap", d)
	}
	if err == nil {
		t.Error("Shutdown reported success although the final export could not be delivered")
	}
}

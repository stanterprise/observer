package telemetry

import (
	"context"
	"log"
	"log/slog"
	"math"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	dto "github.com/prometheus/client_model/go"
	"go.mongodb.org/mongo-driver/event"
)

// callEveryHelper calls every metric helper once. Increments are paired, so it
// leaves the process-wide gauges where it found them.
func callEveryHelper(p *ProcessorMetrics, in *IngestionMetrics) {
	p.SetWorkers(4)
	p.HandlerStarted()
	p.MessageHandled("test.begin", ResultOK, 12*time.Millisecond)
	p.HandlerFinished()
	p.EventAge("test.begin", time.Now().Add(-3*time.Second))
	p.SetPartitionLag(0, 7, 2)
	p.SetPartitionLag(LegacyPartition, 1, 0)
	p.Redelivered("test.begin")
	p.Nak("test.begin", NakClassInfra)
	p.DeadLettered("test.begin", DLQPermanent)
	p.LateEvent("test.end")
	p.PartitionMismatch("test.begin")
	p.SetBarrierPending(3)
	p.BarrierFinalized(true)
	p.StatsRecomputed(ResultOK, 40*time.Millisecond)
	p.SetStatsDirtyRuns(5)
	p.MongoOp("bulk_write", ResultOK, 8*time.Millisecond)
	p.Flush(250, 64<<10, 30*time.Millisecond)
	p.HeavyFlushWaitStarted()
	p.HeavyFlushWaitFinished()
	p.PGOp("upsert_tests", 3*time.Millisecond)

	in.RequestStarted()
	in.Published("test.begin", ResultOK, 4*time.Millisecond)
	in.RunEndFanout(20 * time.Millisecond)
	in.RequestFinished()

	mon := MongoPoolMonitor()
	for _, e := range []event.PoolEvent{
		{Type: event.ConnectionCreated},
		{Type: event.GetStarted},
		{Type: event.GetSucceeded, Duration: 2 * time.Millisecond},
		{Type: event.ConnectionReturned},
		{Type: event.ConnectionClosed, Reason: event.ReasonIdle},
	} {
		mon.Event(&e)
	}
}

func clearPartitions(t *testing.T) {
	t.Helper()
	t.Cleanup(func() {
		Processor().ClearPartitionLag(0)
		Processor().ClearPartitionLag(LegacyPartition)
	})
}

// metricsCatalogue lists every family of the package with its type and the
// sorted label names of its series (the documented contract).
var metricsCatalogue = []struct {
	name   string
	typ    dto.MetricType
	labels []string
}{
	{"observer_processor_messages_total", dto.MetricType_COUNTER, []string{"result", "type"}},
	{"observer_processor_handler_duration_seconds", dto.MetricType_HISTOGRAM, []string{"type"}},
	{"observer_processor_inflight_handlers", dto.MetricType_GAUGE, nil},
	{"observer_processor_workers", dto.MetricType_GAUGE, nil},
	{"observer_processor_event_age_seconds", dto.MetricType_HISTOGRAM, []string{"type"}},
	{"observer_processor_pending_messages", dto.MetricType_GAUGE, []string{"partition"}},
	{"observer_processor_ack_pending_messages", dto.MetricType_GAUGE, []string{"partition"}},
	{"observer_processor_redeliveries_total", dto.MetricType_COUNTER, []string{"type"}},
	{"observer_processor_naks_total", dto.MetricType_COUNTER, []string{"class", "type"}},
	{"observer_processor_dlq_total", dto.MetricType_COUNTER, []string{"reason", "type"}},
	{"observer_processor_late_events_total", dto.MetricType_COUNTER, []string{"type"}},
	{"observer_processor_partition_mismatch_total", dto.MetricType_COUNTER, []string{"type"}},
	{"observer_processor_barrier_pending", dto.MetricType_GAUGE, nil},
	{"observer_processor_barrier_finalized_total", dto.MetricType_COUNTER, []string{"partial"}},
	{"observer_processor_stats_recompute_duration_seconds", dto.MetricType_HISTOGRAM, nil},
	{"observer_processor_stats_recompute_total", dto.MetricType_COUNTER, []string{"result"}},
	{"observer_processor_stats_dirty_runs", dto.MetricType_GAUGE, nil},
	{"observer_processor_mongo_op_duration_seconds", dto.MetricType_HISTOGRAM, []string{"op"}},
	{"observer_processor_mongo_ops_total", dto.MetricType_COUNTER, []string{"op", "result"}},
	{"observer_processor_flush_steps", dto.MetricType_HISTOGRAM, nil},
	{"observer_processor_flush_bytes", dto.MetricType_HISTOGRAM, nil},
	{"observer_processor_flush_duration_seconds", dto.MetricType_HISTOGRAM, nil},
	{"observer_processor_heavy_flush_waiters", dto.MetricType_GAUGE, nil},
	{"observer_processor_pg_op_duration_seconds", dto.MetricType_HISTOGRAM, []string{"op"}},

	{"observer_ingestion_publish_duration_seconds", dto.MetricType_HISTOGRAM, []string{"type"}},
	{"observer_ingestion_publish_total", dto.MetricType_COUNTER, []string{"result", "type"}},
	{"observer_ingestion_runend_fanout_duration_seconds", dto.MetricType_HISTOGRAM, nil},
	{"observer_ingestion_inflight_requests", dto.MetricType_GAUGE, nil},

	{"observer_postgres_pool_open_connections", dto.MetricType_GAUGE, []string{"pool"}},
	{"observer_postgres_pool_in_use_connections", dto.MetricType_GAUGE, []string{"pool"}},
	{"observer_postgres_pool_idle_connections", dto.MetricType_GAUGE, []string{"pool"}},
	{"observer_postgres_pool_max_open_connections", dto.MetricType_GAUGE, []string{"pool"}},
	{"observer_postgres_pool_wait_count_total", dto.MetricType_COUNTER, []string{"pool"}},
	{"observer_postgres_pool_wait_duration_seconds_total", dto.MetricType_COUNTER, []string{"pool"}},

	{"observer_mongodb_pool_open_connections", dto.MetricType_GAUGE, []string{"pool"}},
	{"observer_mongodb_pool_in_use_connections", dto.MetricType_GAUGE, []string{"pool"}},
	{"observer_mongodb_pool_idle_connections", dto.MetricType_GAUGE, []string{"pool"}},
	{"observer_mongodb_pool_pending_checkouts", dto.MetricType_GAUGE, []string{"pool"}},
	{"observer_mongodb_pool_connections_created_total", dto.MetricType_COUNTER, []string{"pool"}},
	{"observer_mongodb_pool_connections_closed_total", dto.MetricType_COUNTER, []string{"pool", "reason"}},
	{"observer_mongodb_pool_checkout_failures_total", dto.MetricType_COUNTER, []string{"pool", "reason"}},
	{"observer_mongodb_pool_checkout_duration_seconds", dto.MetricType_HISTOGRAM, []string{"pool"}},
}

func TestScrapeExposesEveryMetric(t *testing.T) {
	clearPartitions(t)
	tel := startTelemetry(t, testConfig())
	newFakePool(t, "pg_scrape", 2)
	callEveryHelper(Processor(), Ingestion())

	code, header, body := get(t, tel, "/metrics")
	if code != http.StatusOK {
		t.Fatalf("GET /metrics = %d\n%s", code, body)
	}
	if ct := header.Get("Content-Type"); !strings.HasPrefix(ct, "text/plain") {
		t.Errorf("Content-Type = %q, want the Prometheus text format", ct)
	}
	fams := families(t, body)

	wanted := make(map[string]bool, len(metricsCatalogue))
	for _, want := range metricsCatalogue {
		wanted[want.name] = true
		fam := fams[want.name]
		if fam == nil {
			t.Errorf("%s is not exposed", want.name)
			continue
		}
		if fam.GetType() != want.typ {
			t.Errorf("%s: type %v, want %v", want.name, fam.GetType(), want.typ)
		}
		if fam.GetHelp() == "" {
			t.Errorf("%s: no HELP text", want.name)
		}
		for _, m := range fam.GetMetric() {
			if got := labelNames(m); strings.Join(got, ",") != strings.Join(want.labels, ",") {
				t.Errorf("%s: labels %v, want %v", want.name, got, want.labels)
			}
		}
	}
	for name := range fams {
		if strings.HasPrefix(name, "observer_") && !wanted[name] {
			t.Errorf("%s is exposed but not part of the catalogue", name)
		}
	}

	// Standard families: the resource, the Go runtime and the scrape itself.
	info := find(fams, "target_info", nil)
	if info == nil {
		t.Fatal("target_info is not exposed")
	}
	labels := map[string]string{}
	for _, l := range info.GetLabel() {
		labels[l.GetName()] = l.GetValue()
	}
	if labels["service_name"] != "observer-test" || labels["service_version"] != "1.2.3" {
		t.Errorf("target_info labels = %v, want service_name and service_version from the config", labels)
	}
	for _, name := range []string{"go_goroutines", "promhttp_metric_handler_requests_total"} {
		if fams[name] == nil {
			t.Errorf("%s is not exposed", name)
		}
	}
}

func TestScrapeBuckets(t *testing.T) {
	tel := startTelemetry(t, testConfig())
	callEveryHelper(Processor(), Ingestion())
	fams := scrape(t, tel)

	tests := []struct {
		family      string
		first, last float64
	}{
		{"observer_processor_handler_duration_seconds", 0.001, 30},
		{"observer_processor_event_age_seconds", 0.01, 3600},
		{"observer_ingestion_publish_duration_seconds", 0.001, 2},
	}
	for _, tt := range tests {
		fam := fams[tt.family]
		if fam == nil || len(fam.GetMetric()) == 0 {
			t.Errorf("%s: not exposed", tt.family)
			continue
		}
		var bounds []float64
		for _, b := range bucketBounds(fam.GetMetric()[0]) {
			if !math.IsInf(b, 1) {
				bounds = append(bounds, b)
			}
		}
		if len(bounds) == 0 || bounds[0] != tt.first || bounds[len(bounds)-1] != tt.last {
			t.Errorf("%s: buckets %v, want %v to %v", tt.family, bounds, tt.first, tt.last)
		}
	}

	// The reporter gives up on a publish after 1s: the publish buckets must
	// resolve 0.5s to 1s.
	var between int
	for _, b := range bucketBounds(fams["observer_ingestion_publish_duration_seconds"].GetMetric()[0]) {
		if b >= 0.5 && b <= 1 {
			between++
		}
	}
	if between < 4 {
		t.Errorf("only %d publish buckets between 0.5s and 1s", between)
	}
}

func TestScrapeValues(t *testing.T) {
	clearPartitions(t)
	tel := startTelemetry(t, testConfig())
	p, in := Processor(), Ingestion()

	for range 3 {
		p.MessageHandled("scrape.begin", ResultOK, 5*time.Millisecond)
	}
	p.MessageHandled("scrape.begin", ResultNak, 5*time.Millisecond)
	p.MessageHandled("", ResultTerm, -1)                          // no type; never reached a handler
	p.MessageHandled("scrape.end", "no-such-result", time.Second) // outside the closed set
	p.Nak("scrape.begin", NakClassData)
	p.Nak("scrape.begin", NakClassData)
	p.DeadLettered("scrape.begin", DLQExhausted)
	p.BarrierFinalized(false)
	p.BarrierFinalized(true)
	p.BarrierFinalized(true)
	p.StatsRecomputed(ResultError, time.Millisecond)
	p.MongoOp("scrape_op", ResultError, time.Millisecond)
	p.SetPartitionLag(0, 10, 2)
	p.SetPartitionLag(LegacyPartition, 4, 1)
	in.Published("scrape.begin", ResultDuplicate, time.Millisecond)
	in.Published("scrape.begin", ResultDuplicate, time.Millisecond)
	p.SetWorkers(16)
	p.SetBarrierPending(9)
	p.SetStatsDirtyRuns(2)

	fams := scrape(t, tel)
	wantValue(t, fams, "observer_processor_messages_total", map[string]string{"type": "scrape.begin", "result": "ok"}, 3)
	wantValue(t, fams, "observer_processor_messages_total", map[string]string{"type": "scrape.begin", "result": "nak"}, 1)
	wantValue(t, fams, "observer_processor_messages_total", map[string]string{"type": "unknown", "result": "term"}, 1)
	wantValue(t, fams, "observer_processor_messages_total", map[string]string{"type": "scrape.end", "result": "other"}, 1)
	// The negative duration of the second message skipped the histogram.
	wantValue(t, fams, "observer_processor_handler_duration_seconds", map[string]string{"type": "scrape.begin"}, 4)
	if find(fams, "observer_processor_handler_duration_seconds", map[string]string{"type": "unknown"}) != nil {
		t.Error("a message that never reached a handler was recorded in the duration histogram")
	}
	wantValue(t, fams, "observer_processor_naks_total", map[string]string{"type": "scrape.begin", "class": "data"}, 2)
	wantValue(t, fams, "observer_processor_dlq_total", map[string]string{"type": "scrape.begin", "reason": "exhausted"}, 1)
	wantValue(t, fams, "observer_processor_barrier_finalized_total", map[string]string{"partial": "true"}, 2)
	wantValue(t, fams, "observer_processor_barrier_finalized_total", map[string]string{"partial": "false"}, 1)
	wantValue(t, fams, "observer_processor_stats_recompute_total", map[string]string{"result": "error"}, 1)
	wantValue(t, fams, "observer_processor_mongo_ops_total", map[string]string{"op": "scrape_op", "result": "error"}, 1)
	wantValue(t, fams, "observer_ingestion_publish_total", map[string]string{"type": "scrape.begin", "result": "duplicate"}, 2)
	wantValue(t, fams, "observer_processor_pending_messages", map[string]string{"partition": "0"}, 10)
	wantValue(t, fams, "observer_processor_ack_pending_messages", map[string]string{"partition": "0"}, 2)
	wantValue(t, fams, "observer_processor_pending_messages", map[string]string{"partition": "-1"}, 4)
	wantValue(t, fams, "observer_processor_ack_pending_messages", map[string]string{"partition": "-1"}, 1)
	wantValue(t, fams, "observer_processor_workers", nil, 16)
	wantValue(t, fams, "observer_processor_barrier_pending", nil, 9)
	wantValue(t, fams, "observer_processor_stats_dirty_runs", nil, 2)

	// A partition that stopped is not reported forever.
	p.ClearPartitionLag(0)
	fams = scrape(t, tel)
	if find(fams, "observer_processor_pending_messages", map[string]string{"partition": "0"}) != nil {
		t.Error("a cleared partition is still reported")
	}
	wantValue(t, fams, "observer_processor_pending_messages", map[string]string{"partition": "-1"}, 4)
}

func TestSetupIsIdempotent(t *testing.T) {
	first := startTelemetry(t, testConfig())

	// A second call returns the running instance and ignores its config.
	cfg := testConfig()
	cfg.MetricsAddr = "127.0.0.1:1" // would fail if it were used
	second, err := Setup(context.Background(), cfg)
	if err != nil {
		t.Fatalf("second Setup: %v", err)
	}
	if second != first {
		t.Fatal("second Setup did not return the running instance")
	}
	if code, _, _ := get(t, first, "/healthz"); code != http.StatusOK {
		t.Errorf("GET /healthz = %d, want 200", code)
	}

	// After Shutdown, Setup starts a fresh instance.
	if err := first.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	third, err := Setup(context.Background(), testConfig())
	if err != nil {
		t.Fatalf("Setup after Shutdown: %v", err)
	}
	t.Cleanup(func() { _ = third.Shutdown(context.Background()) })
	if third == first {
		t.Fatal("Setup after Shutdown returned the stopped instance")
	}
	Processor().MessageHandled("restart.begin", ResultOK, time.Millisecond)
	wantValue(t, scrape(t, third), "observer_processor_messages_total",
		map[string]string{"type": "restart.begin", "result": "ok"}, 1)
}

func TestSetupReturnsBindError(t *testing.T) {
	busy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	registerTestCleanup(t, "close busy listener", busy.Close)

	cfg := testConfig()
	cfg.MetricsAddr = busy.Addr().String()
	tel, err := Setup(context.Background(), cfg)
	if err == nil {
		_ = tel.Shutdown(context.Background())
		t.Fatal("Setup succeeded on an address that is in use")
	}
	if tel != nil {
		t.Error("Setup returned a Telemetry together with an error")
	}
	if !strings.Contains(err.Error(), cfg.MetricsAddr) {
		t.Errorf("error %q does not name the address", err)
	}
	if Processor().live() != nil || Ingestion().live() != nil {
		t.Error("a failed Setup left the metric helpers live")
	}

	// The failure left nothing behind: a correct configuration still works.
	startTelemetry(t, testConfig())
}

func TestSetupRejectsGarbageAddress(t *testing.T) {
	cfg := testConfig()
	cfg.MetricsAddr = "not-an-address"
	if tel, err := Setup(context.Background(), cfg); err == nil {
		_ = tel.Shutdown(context.Background())
		t.Fatal("Setup accepted an address without a port")
	}
}

func TestSetupWithoutHTTPServer(t *testing.T) {
	cfg := testConfig()
	cfg.MetricsAddr = ""
	tel := startTelemetry(t, cfg)
	if tel.Addr() != "" {
		t.Errorf("Addr = %q, want empty without a server", tel.Addr())
	}

	Processor().MessageHandled("noserver.begin", ResultOK, time.Millisecond)
	code, _, body := serve(tel.Handler(), http.MethodGet, "/metrics")
	if code != http.StatusOK {
		t.Fatalf("GET /metrics = %d", code)
	}
	wantValue(t, families(t, body), "observer_processor_messages_total",
		map[string]string{"type": "noserver.begin", "result": "ok"}, 1)
}

func TestSetupDefaultsAndZeroConfig(t *testing.T) {
	// The zero Config is valid: no server, no OTLP, the default logger and the
	// default service name.
	logger, logs := newTestLogger()
	prevLogger, prevOutput, prevFlags := slog.Default(), log.Writer(), log.Flags()
	slog.SetDefault(logger)
	t.Cleanup(func() {
		slog.SetDefault(prevLogger)
		log.SetOutput(prevOutput)
		log.SetFlags(prevFlags)
	})

	tel := startTelemetry(t, Config{})
	if tel.Addr() != "" {
		t.Errorf("Addr = %q, want empty", tel.Addr())
	}
	if !strings.Contains(logs.String(), "telemetry started") {
		t.Errorf("a nil Logger did not fall back to slog.Default(); logs: %q", logs.String())
	}
	_, _, body := serve(tel.Handler(), http.MethodGet, "/metrics")
	info := find(families(t, body), "target_info", map[string]string{"service_name": defaultServiceName})
	if info == nil {
		t.Errorf("target_info does not carry the default service name:\n%s", body)
	}
}

func TestShutdown(t *testing.T) {
	clearPartitions(t)
	tel, err := Setup(context.Background(), testConfig())
	if err != nil {
		t.Fatal(err)
	}
	addr := tel.Addr()
	Processor().MessageHandled("shutdown.begin", ResultOK, time.Millisecond)
	if Processor().live() == nil {
		t.Fatal("the processor helpers are not live after Setup")
	}

	if err := tel.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	if err := tel.Shutdown(context.Background()); err != nil {
		t.Errorf("second Shutdown: %v", err)
	}
	if Processor().live() != nil || Ingestion().live() != nil {
		t.Error("the metric helpers are still live after Shutdown")
	}
	if conn, err := net.DialTimeout("tcp", addr, time.Second); err == nil {
		if closeErr := conn.Close(); closeErr != nil {
			t.Errorf("close unexpected health connection: %v", closeErr)
		}
		t.Errorf("%s still accepts connections after Shutdown", addr)
	}

	// Everything stays callable.
	callEveryHelper(Processor(), Ingestion())
}

func TestShutdownRespectsContext(t *testing.T) {
	tel, err := Setup(context.Background(), testConfig())
	if err != nil {
		t.Fatal(err)
	}
	// A canceled context must not hang or panic: an HTTP server without
	// connections stops at once and an unconfigured OTLP exporter has nothing
	// to flush.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = tel.Shutdown(ctx)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Shutdown with a canceled context did not return")
	}
}

func TestAccessorsAreNeverNil(t *testing.T) {
	p1, p2 := Processor(), Processor()
	i1, i2 := Ingestion(), Ingestion()
	if p1 == nil || i1 == nil {
		t.Fatal("an accessor returned nil")
	}
	if p1 != p2 || i1 != i2 {
		t.Error("the accessors do not return stable instances")
	}
}

func TestHelpersAreSafeWithoutSetup(t *testing.T) {
	if Processor().live() != nil || Ingestion().live() != nil {
		t.Fatal("a previous test left the helpers live")
	}
	clearPartitions(t)
	callEveryHelper(Processor(), Ingestion())

	// Nil receivers, as handed to code that was given no metrics.
	var p *ProcessorMetrics
	var in *IngestionMetrics
	callEveryHelper(p, in)
	p.ClearPartitionLag(0)
}

func TestConcurrentUseAcrossLifecycle(t *testing.T) {
	clearPartitions(t)
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				callEveryHelper(Processor(), Ingestion())
			}
		}()
	}

	for range 3 {
		tel, err := Setup(context.Background(), testConfig())
		if err != nil {
			t.Errorf("Setup: %v", err)
			break
		}
		for range 5 {
			if code, _, _ := serve(tel.Handler(), http.MethodGet, "/metrics"); code != http.StatusOK {
				t.Errorf("GET /metrics = %d", code)
			}
		}
		if err := tel.Shutdown(context.Background()); err != nil {
			t.Errorf("Shutdown: %v", err)
		}
	}
	close(stop)
	wg.Wait()
}

func TestResourceAttributes(t *testing.T) {
	t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "deployment.environment=staging,service.name=from-env,service.version=9.9.9")
	t.Setenv("OTEL_SERVICE_NAME", "also-from-env")
	tel := startTelemetry(t, testConfig())

	info := find(scrape(t, tel), "target_info", nil)
	if info == nil {
		t.Fatal("target_info is not exposed")
	}
	labels := map[string]string{}
	for _, l := range info.GetLabel() {
		labels[l.GetName()] = l.GetValue()
	}
	// The explicit configuration wins; other resource attributes come through.
	if labels["service_name"] != "observer-test" || labels["service_version"] != "1.2.3" {
		t.Errorf("service attributes = %q %q, want the configured ones", labels["service_name"], labels["service_version"])
	}
	if labels["deployment_environment"] != "staging" {
		t.Errorf("deployment_environment = %q, want staging (labels: %v)", labels["deployment_environment"], labels)
	}
}

func TestConfigFromEnv(t *testing.T) {
	tests := []struct {
		name string
		env  map[string]string
		want Config
	}{
		{
			name: "defaults",
			want: Config{ServiceName: "svc", MetricsAddr: ":9090"},
		},
		{
			name: "service name from the environment wins",
			env:  map[string]string{"OTEL_SERVICE_NAME": "named"},
			want: Config{ServiceName: "named", MetricsAddr: ":9090"},
		},
		{
			name: "port",
			env:  map[string]string{"METRICS_PORT": "9102"},
			want: Config{ServiceName: "svc", MetricsAddr: ":9102"},
		},
		{
			name: "server disabled",
			env:  map[string]string{"METRICS_PORT": "off"},
			want: Config{ServiceName: "svc", MetricsAddr: ""},
		},
		{
			name: "general endpoint",
			env:  map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": "http://collector:4317"},
			want: Config{ServiceName: "svc", MetricsAddr: ":9090", OTLPEndpoint: "http://collector:4317"},
		},
		{
			name: "metrics endpoint wins over the general one",
			env: map[string]string{
				"OTEL_EXPORTER_OTLP_ENDPOINT":         "http://general:4317",
				"OTEL_EXPORTER_OTLP_METRICS_ENDPOINT": "http://metrics:4317",
			},
			want: Config{ServiceName: "svc", MetricsAddr: ":9090", OTLPEndpoint: "http://metrics:4317"},
		},
		{
			name: "blank values count as unset",
			env: map[string]string{
				"OTEL_SERVICE_NAME":           "  ",
				"METRICS_PORT":                " ",
				"OTEL_EXPORTER_OTLP_ENDPOINT": " ",
			},
			want: Config{ServiceName: "svc", MetricsAddr: ":9090"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for _, key := range []string{
				"OTEL_SERVICE_NAME", "METRICS_PORT", "OTEL_EXPORTER_OTLP_ENDPOINT", "OTEL_EXPORTER_OTLP_METRICS_ENDPOINT",
			} {
				t.Setenv(key, "")
			}
			for k, v := range tt.env {
				t.Setenv(k, v)
			}
			got := ConfigFromEnv("svc")
			if got.ServiceVersion == "" {
				t.Error("ServiceVersion is empty")
			}
			got.ServiceVersion = ""
			if got != tt.want {
				t.Errorf("ConfigFromEnv = %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestMetricsAddr(t *testing.T) {
	tests := []struct {
		in   string
		want string
	}{
		{"", ":9090"},
		{"  ", ":9090"},
		{"9090", ":9090"},
		{"2112", ":2112"},
		{" 8080 ", ":8080"},
		{"0", ":0"},
		{"off", ""},
		{"OFF", ""},
		{"false", ""},
		{"none", ""},
		{"disabled", ""},
		{"-1", ""},
		{"127.0.0.1:9100", "127.0.0.1:9100"},
		{"[::1]:9100", "[::1]:9100"},
		{":9100", ":9100"},
		{"garbage", "garbage"},
	}
	for _, tt := range tests {
		if got := metricsAddr(tt.in); got != tt.want {
			t.Errorf("metricsAddr(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

func TestSetupWithPortZeroPicksAFreePort(t *testing.T) {
	cfg := testConfig()
	cfg.MetricsAddr = metricsAddr("0") // ":0": every interface, any free port
	tel := startTelemetry(t, cfg)
	_, port, err := net.SplitHostPort(tel.Addr())
	if err != nil || port == "0" || port == "" {
		t.Fatalf("Addr = %q (%v), want the port that was picked", tel.Addr(), err)
	}
	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Get("http://" + net.JoinHostPort("127.0.0.1", port) + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := resp.Body.Close(); err != nil {
			t.Errorf("close health response body: %v", err)
		}
	}()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("GET /healthz = %d, want 200", resp.StatusCode)
	}
}

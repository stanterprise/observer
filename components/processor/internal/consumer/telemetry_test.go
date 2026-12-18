package consumer

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"

	eventmodel "github.com/stanterprise/observer/internal/event"
	"github.com/stanterprise/observer/internal/partition"
	"github.com/stanterprise/observer/internal/telemetry"
)

func registerConsumerTestCleanup(t testing.TB, description string, cleanup func() error) {
	t.Helper()
	t.Cleanup(func() {
		if err := cleanup(); err != nil {
			t.Errorf("%s: %v", description, err)
		}
	})
}

// startTestTelemetry runs telemetry on an ephemeral port until the test ends.
func startTestTelemetry(t *testing.T) *telemetry.Telemetry {
	t.Helper()
	tel, err := telemetry.Setup(context.Background(), telemetry.Config{
		ServiceName: "observer-consumer-test",
		MetricsAddr: "127.0.0.1:0",
		Logger:      slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatalf("telemetry.Setup: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := tel.Shutdown(ctx); err != nil {
			t.Errorf("telemetry shutdown: %v", err)
		}
	})
	return tel
}

func scrapeBody(t *testing.T, tel *telemetry.Telemetry) string {
	t.Helper()
	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Get("http://" + tel.Addr() + "/metrics")
	if err != nil {
		t.Fatalf("GET /metrics: %v", err)
	}
	defer func() {
		if err := resp.Body.Close(); err != nil {
			t.Errorf("close metrics response body: %v", err)
		}
	}()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read /metrics: %v", err)
	}
	return string(body)
}

// sampleValue returns the value of the first sample of name whose label set
// contains every fragment in labels; ok is false when there is none.
func sampleValue(body, name string, labels ...string) (float64, bool) {
	for _, line := range strings.Split(body, "\n") {
		if !strings.HasPrefix(line, name+"{") && !strings.HasPrefix(line, name+" ") {
			continue
		}
		match := true
		for _, l := range labels {
			if !strings.Contains(line, l) {
				match = false
				break
			}
		}
		if !match {
			continue
		}
		v, err := strconv.ParseFloat(line[strings.LastIndexByte(line, ' ')+1:], 64)
		if err != nil {
			continue
		}
		return v, true
	}
	return 0, false
}

func requireSample(t *testing.T, body, name string, want float64, labels ...string) {
	t.Helper()
	got, ok := sampleValue(body, name, labels...)
	if !ok {
		t.Fatalf("no sample %s %v in:\n%s", name, labels, body)
	}
	if got != want {
		t.Fatalf("%s %v = %v, want %v", name, labels, got, want)
	}
}

func TestEngineEmitsProcessorMetrics(t *testing.T) {
	tel := startTestTelemetry(t)
	js := &fakeJS{}
	dispatch := func(_ context.Context, ev eventmodel.Event) error {
		switch string(ev.Type) {
		case "test.end":
			return errors.New("dial tcp: connection refused")
		case "step.end":
			return permanent("bad payload")
		}
		return nil
	}
	e := newTestEngine(js, engineConfig{Workers: 2}, dispatch)
	e.metrics = newProcessorTelemetry()
	defer e.hcancel()

	_, p := partitionSubject("t.events", 4, "r", "t")
	subject := func(typ string) string { return partition.Subject("t.events", p, typ) }

	ok := newFakeMsg(subject("test.begin"), testEnvelope("test.begin", testCaseData("r", "t")))
	redelivered := newFakeMsg(subject("test.begin"), testEnvelope("test.begin", testCaseData("r", "t")))
	redelivered.delivered = 2
	infra := newFakeMsg(subject("test.end"), testEnvelope("test.end", testCaseData("r", "t")))
	perm := newFakeMsg(subject("step.end"), testEnvelope("step.end", `{"step":{"run_id":"r","test_case_id":"r-t","id":"s"}}`))
	for _, m := range []*fakeMsg{ok, redelivered, infra, perm} {
		e.onMessage(source{partition: p}, m)
		m.result(t)
	}
	e.wg.Wait()

	body := scrapeBody(t, tel)
	requireSample(t, body, "observer_processor_messages_total", 2, `type="test.begin"`, `result="ok"`)
	requireSample(t, body, "observer_processor_messages_total", 1, `type="test.end"`, `result="nak"`)
	requireSample(t, body, "observer_processor_messages_total", 1, `type="step.end"`, `result="dlq"`)
	requireSample(t, body, "observer_processor_naks_total", 1, `type="test.end"`, `class="infra"`)
	requireSample(t, body, "observer_processor_dlq_total", 1, `type="step.end"`, `reason="permanent"`)
	requireSample(t, body, "observer_processor_redeliveries_total", 1, `type="test.begin"`)
	requireSample(t, body, "observer_processor_inflight_handlers", 0)
	if _, ok := sampleValue(body, "observer_processor_event_age_seconds_count", `type="test.begin"`); !ok {
		t.Fatalf("event age histogram missing:\n%s", body)
	}
	if _, ok := sampleValue(body, "observer_processor_handler_duration_seconds_count", `type="test.begin"`); !ok {
		t.Fatalf("handler duration histogram missing:\n%s", body)
	}
}

func TestEngineMismatchAndLateEventMetrics(t *testing.T) {
	tel := startTestTelemetry(t)
	m := newProcessorTelemetry()
	m.PartitionMismatch(3, "test.begin")
	m.LateEvent("test.end")
	body := scrapeBody(t, tel)
	requireSample(t, body, "observer_processor_partition_mismatch_total", 1, `type="test.begin"`)
	requireSample(t, body, "observer_processor_late_events_total", 1, `type="test.end"`)
}

func TestStatsAndBarrierTelemetry(t *testing.T) {
	tel := startTestTelemetry(t)
	s := statsTelemetry{p: telemetry.Processor()}
	s.Recomputed(time.Millisecond, nil)
	s.Recomputed(time.Millisecond, errors.New("boom"))
	s.Pending(7)
	b := barrierTelemetry{p: telemetry.Processor()}
	b.Finalized(true)
	b.Finalized(false)
	b.Finalized(false)
	b.Pending(5)

	body := scrapeBody(t, tel)
	requireSample(t, body, "observer_processor_stats_recompute_total", 1, `result="ok"`)
	requireSample(t, body, "observer_processor_stats_recompute_total", 1, `result="error"`)
	requireSample(t, body, "observer_processor_stats_dirty_runs", 7)
	requireSample(t, body, "observer_processor_barrier_finalized_total", 1, `partial="true"`)
	requireSample(t, body, "observer_processor_barrier_finalized_total", 2, `partial="false"`)
	requireSample(t, body, "observer_processor_barrier_pending", 5)
}

func TestFlushObservation(t *testing.T) {
	tel := startTestTelemetry(t)
	fl := flushObservation{start: time.Now().Add(-100 * time.Millisecond), steps: 12, bytes: 3456, found: true}
	fl.report(nil)
	// A failure that came from the callback is not a MongoDB error.
	cb := flushObservation{start: time.Now(), callbackErr: errors.New("pg down")}
	cb.report(cb.callbackErr)
	// A failure without a callback error is.
	bad := flushObservation{start: time.Now()}
	bad.report(errors.New("mongo down"))
	observePG("finalize_test_end", time.Now())

	body := scrapeBody(t, tel)
	requireSample(t, body, "observer_processor_mongo_ops_total", 2, `op="flush_live_steps"`, `result="ok"`)
	requireSample(t, body, "observer_processor_mongo_ops_total", 1, `op="flush_live_steps"`, `result="error"`)
	requireSample(t, body, "observer_processor_flush_steps_count", 1)
	requireSample(t, body, "observer_processor_pg_op_duration_seconds_count", 1, `op="finalize_test_end"`)
}

type fakeLagSink struct {
	mu      sync.Mutex
	pending map[int]uint64
	acks    map[int]uint64
	cleared map[int]int
}

func newFakeLagSink() *fakeLagSink {
	return &fakeLagSink{pending: map[int]uint64{}, acks: map[int]uint64{}, cleared: map[int]int{}}
}

func (f *fakeLagSink) SetPartitionLag(p int, pending, ack uint64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pending[p], f.acks[p] = pending, ack
}

func (f *fakeLagSink) ClearPartitionLag(p int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.pending, p)
	delete(f.acks, p)
	f.cleared[p]++
}

func (f *fakeLagSink) get(p int) (pending, ack uint64, ok bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	pending, ok = f.pending[p]
	return pending, f.acks[p], ok
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not met in time")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestLagPollerSamplesAndClears(t *testing.T) {
	sink := newFakeLagSink()
	var calls atomic.Int32
	gone := false
	var goneMu sync.Mutex
	targets := []lagTarget{
		{partition: 0, info: func(context.Context) (*jetstream.ConsumerInfo, error) {
			return &jetstream.ConsumerInfo{NumPending: uint64(10 + calls.Add(1)), NumAckPending: 1}, nil
		}},
		{partition: LegacyPartition, info: func(context.Context) (*jetstream.ConsumerInfo, error) {
			return &jetstream.ConsumerInfo{NumPending: 4, NumAckPending: 2}, nil
		}},
		{partition: 2, info: func(context.Context) (*jetstream.ConsumerInfo, error) {
			goneMu.Lock()
			defer goneMu.Unlock()
			if gone {
				return nil, jetstream.ErrConsumerNotFound
			}
			return &jetstream.ConsumerInfo{NumPending: 1}, nil
		}},
		{partition: 3, info: func(context.Context) (*jetstream.ConsumerInfo, error) {
			return nil, errors.New("timeout")
		}},
	}
	lp := newLagPoller(sink, nil)
	lp.interval = 5 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	done := lp.start(ctx, targets)

	waitFor(t, func() bool { _, _, ok := sink.get(2); return ok && calls.Load() >= 2 })
	if p, a, ok := sink.get(LegacyPartition); !ok || p != 4 || a != 2 {
		t.Fatalf("legacy lag = %d/%d ok=%v", p, a, ok)
	}
	if _, _, ok := sink.get(3); ok {
		t.Fatal("a failed poll must not report a sample")
	}

	goneMu.Lock()
	gone = true
	goneMu.Unlock()
	waitFor(t, func() bool { _, _, ok := sink.get(2); return !ok })

	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("poller did not stop")
	}
	for _, p := range []int{0, LegacyPartition} {
		if _, _, ok := sink.get(p); ok {
			t.Fatalf("partition %d still reported after the poller stopped", p)
		}
	}
}

func TestLagPollerBoundsSlowInfo(t *testing.T) {
	sink := newFakeLagSink()
	lp := newLagPoller(sink, nil)
	lp.timeout = 20 * time.Millisecond
	lp.interval = time.Hour
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var finished atomic.Bool
	targets := []lagTarget{
		{partition: 0, info: func(ctx context.Context) (*jetstream.ConsumerInfo, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		}},
		{partition: 1, info: func(context.Context) (*jetstream.ConsumerInfo, error) {
			finished.Store(true)
			return &jetstream.ConsumerInfo{NumPending: 3}, nil
		}},
	}
	done := lp.start(ctx, targets)
	waitFor(t, finished.Load)
	cancel()
	<-done
}

type fakeHeavy struct{ n atomic.Int32 }

func (f *fakeHeavy) HeavyFlushWaiters() int { return int(f.n.Load()) }

func TestPollHeavyFlushWaiters(t *testing.T) {
	tel := startTestTelemetry(t)
	h := &fakeHeavy{}
	h.n.Store(3)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		pollHeavyFlushWaiters(ctx, h, telemetry.Processor())
	}()
	waitFor(t, func() bool {
		v, ok := sampleValue(scrapeBody(t, tel), "observer_processor_heavy_flush_waiters")
		return ok && v == 3
	})
	h.n.Store(1)
	waitFor(t, func() bool {
		v, ok := sampleValue(scrapeBody(t, tel), "observer_processor_heavy_flush_waiters")
		return ok && v == 1
	})
	cancel()
	<-done
	requireSample(t, scrapeBody(t, tel), "observer_processor_heavy_flush_waiters", 0)
}

type openCountStore struct {
	fakeRunEndStore
	open int
	err  error
}

func (s *openCountStore) CountOpenRunEndBarriers(context.Context) (int, error) { return s.open, s.err }

type recordingBarrier struct {
	partial, full atomic.Int32
	pending       atomic.Int32
}

func (r *recordingBarrier) Finalized(partial bool) {
	if partial {
		r.partial.Add(1)
	} else {
		r.full.Add(1)
	}
}
func (r *recordingBarrier) Pending(n int) { r.pending.Store(int32(n)) }

func TestSweeperReportsBarrierMetrics(t *testing.T) {
	store := &openCountStore{open: 4}
	store.sweepN = 2
	rec := &recordingBarrier{}
	s := newBarrierSweeper(store, time.Minute, nil)
	s.metrics = rec
	if n := s.sweep(context.Background()); n != 2 {
		t.Fatalf("sweep finalized %d", n)
	}
	if rec.partial.Load() != 2 || rec.full.Load() != 0 || rec.pending.Load() != 4 {
		t.Fatalf("partial=%d full=%d pending=%d", rec.partial.Load(), rec.full.Load(), rec.pending.Load())
	}

	// A count failure keeps the previous gauge value and does not fail the sweep.
	store.err = errors.New("db down")
	store.open = 99
	s.sweep(context.Background())
	if rec.pending.Load() != 4 {
		t.Fatalf("pending changed to %d after a failed count", rec.pending.Load())
	}

	// A store that cannot count reports nothing.
	plain := newBarrierSweeper(&fakeRunEndStore{}, time.Minute, nil)
	plain.metrics = rec
	plain.sweep(context.Background())
	if rec.pending.Load() != 4 {
		t.Fatal("a store without CountOpenRunEndBarriers must not report pending")
	}
}

// BenchmarkDispatchInstrumentation measures what the instrumentation adds to
// one message: the hooks the engine calls per message, with telemetry live
// (adapter) and without it (no-op).
func BenchmarkDispatchInstrumentation(b *testing.B) {
	hooks := func(m consumerMetrics, ts time.Time) {
		m.EventAge("test.end", ts)
		m.InFlight(1)
		m.InFlight(-1)
		m.Handled(3, "test.end", "ok", classData, 2*time.Millisecond)
	}
	run := func(b *testing.B, m consumerMetrics) {
		ts := time.Now()
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			hooks(m, ts)
		}
	}
	b.Run("noop", func(b *testing.B) { run(b, noopMetrics{}) })
	b.Run("telemetry-disabled", func(b *testing.B) { run(b, newProcessorTelemetry()) })
	b.Run("telemetry-live", func(b *testing.B) {
		tel, err := telemetry.Setup(context.Background(), telemetry.Config{ServiceName: "bench"})
		if err != nil {
			b.Fatal(err)
		}
		registerConsumerTestCleanup(b, "shutdown benchmark telemetry", func() error {
			return tel.Shutdown(context.Background())
		})
		run(b, newProcessorTelemetry())
	})
}

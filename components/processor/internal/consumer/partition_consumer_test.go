package consumer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"
	eventmodel "github.com/stanterprise/observer/internal/event"
	"github.com/stanterprise/observer/internal/partition"
)

// fakeMsg records how the engine settles it.
type fakeMsg struct {
	data      []byte
	subject   string
	delivered uint64
	seq       uint64

	mu         sync.Mutex
	calls      []string
	nakDelay   time.Duration
	inProgress atomic.Int32
	settled    chan struct{}
	once       sync.Once
}

func newFakeMsg(subject string, data []byte) *fakeMsg {
	return &fakeMsg{data: data, subject: subject, delivered: 1, seq: 42, settled: make(chan struct{})}
}

func (m *fakeMsg) Data() []byte    { return m.data }
func (m *fakeMsg) Subject() string { return m.subject }
func (m *fakeMsg) Metadata() (*jetstream.MsgMetadata, error) {
	md := &jetstream.MsgMetadata{NumDelivered: m.delivered}
	md.Sequence.Stream = m.seq
	return md, nil
}
func (m *fakeMsg) record(call string) error {
	m.mu.Lock()
	m.calls = append(m.calls, call)
	m.mu.Unlock()
	m.once.Do(func() { close(m.settled) })
	return nil
}
func (m *fakeMsg) Ack() error  { return m.record("ack") }
func (m *fakeMsg) Nak() error  { return m.record("nak") }
func (m *fakeMsg) Term() error { return m.record("term") }
func (m *fakeMsg) NakWithDelay(d time.Duration) error {
	m.mu.Lock()
	m.nakDelay = d
	m.mu.Unlock()
	return m.record("nakdelay")
}
func (m *fakeMsg) InProgress() error { m.inProgress.Add(1); return nil }

func (m *fakeMsg) result(t *testing.T) []string {
	t.Helper()
	select {
	case <-m.settled:
	case <-time.After(5 * time.Second):
		t.Fatal("message was never settled")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.calls...)
}

type fakeJS struct {
	jetstream.JetStream
	mu        sync.Mutex
	published [][]byte
	err       error
}

func (f *fakeJS) Publish(_ context.Context, _ string, b []byte, _ ...jetstream.PublishOpt) (*jetstream.PubAck, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return nil, f.err
	}
	f.published = append(f.published, b)
	return &jetstream.PubAck{}, nil
}

func (f *fakeJS) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.published)
}

func testEnvelope(typ string, data string) []byte {
	b, _ := json.Marshal(map[string]any{"type": typ, "timestamp": time.Unix(1700000000, 0).UTC(), "data": json.RawMessage(data)})
	return b
}

func testCaseData(run, id string) string {
	return fmt.Sprintf(`{"test_case":{"run_id":%q,"id":%q}}`, run, id)
}

func newTestEngine(js jetstream.JetStream, cfg engineConfig, dispatch dispatchFunc) *engine {
	if cfg.Partitions == 0 {
		cfg.Partitions = 4
	}
	if cfg.Prefix == "" {
		cfg.Prefix = "t.events"
	}
	cfg.Stream = "s"
	cfg.DLQSubject = "t.events.dlq"
	cfg.NakSchedule = []time.Duration{10 * time.Millisecond, 20 * time.Millisecond, 30 * time.Millisecond}
	cfg.MaxDeliver = 3
	return newEngine(js, cfg, dispatch, slog.New(slog.NewTextHandler(io.Discard, nil)), nil)
}

// partitionSubject returns the subject and partition of a test event key.
func partitionSubject(prefix string, n int, run, id string) (string, int) {
	p := partition.Key{RunID: run, ID: id}.Partition(n)
	return partition.Subject(prefix, p, "test.begin"), p
}

func TestEngineProcessOutcomes(t *testing.T) {
	good := testCaseData("run-1", "t1")
	subject, p := partitionSubject("t.events", 4, "run-1", "t1")
	tests := []struct {
		name      string
		data      []byte
		delivered uint64
		err       error
		want      string
		wantDLQ   int
		src       int
	}{
		{"success acks", testEnvelope("test.begin", good), 1, nil, "ack", 0, p},
		{"data error naks with delay", testEnvelope("test.begin", good), 1, errors.New("constraint"), "nakdelay", 0, p},
		{"data error exhausted goes to DLQ and acks", testEnvelope("test.begin", good), 3, errors.New("constraint"), "ack", 1, p},
		{"infra error never DLQs", testEnvelope("test.begin", good), 500, context.DeadlineExceeded, "nakdelay", 0, p},
		{"bad envelope is terminated", []byte("{nope"), 1, nil, "term", 1, p},
		{"missing run id is terminated", testEnvelope("test.begin", testCaseData("", "t1")), 1, nil, "term", 1, p},
		{"legacy failure naks immediately", testEnvelope("test.begin", good), 1, errors.New("constraint"), "nak", 0, LegacyPartition},
		{"legacy exhausted goes to DLQ", testEnvelope("test.begin", good), 3, errors.New("constraint"), "ack", 1, LegacyPartition},
		{"legacy durable terminates a partitioned subject without DLQ", testEnvelope("test.begin", good), 2, nil, "term", 0, LegacyPartition},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			js := &fakeJS{}
			var dispatched atomic.Int32
			e := newTestEngine(js, engineConfig{Workers: 2}, func(ctx context.Context, ev eventmodel.Event) error {
				dispatched.Add(1)
				return tt.err
			})
			defer e.hcancel()
			subj := subject
			if tt.src == LegacyPartition && tt.want != "term" {
				subj = "t.events.test.begin"
			}
			msg := newFakeMsg(subj, tt.data)
			msg.delivered = tt.delivered
			e.onMessage(source{partition: tt.src, durable: "d"}, msg)
			got := msg.result(t)
			e.wg.Wait()
			if len(got) != 1 || got[0] != tt.want {
				t.Fatalf("settled with %v, want [%s]", got, tt.want)
			}
			if js.count() != tt.wantDLQ {
				t.Fatalf("DLQ messages = %d, want %d", js.count(), tt.wantDLQ)
			}
			if tt.want == "term" && dispatched.Load() != 0 {
				t.Fatal("permanent failures must not reach the handler")
			}
		})
	}
}

func TestEngineNakDelayFollowsSchedule(t *testing.T) {
	subject, p := partitionSubject("t.events", 4, "r", "t")
	for _, tc := range []struct {
		err       error
		delivered uint64
		want      time.Duration
	}{
		{errors.New("data"), 1, 10 * time.Millisecond},
		{errors.New("data"), 2, 20 * time.Millisecond},
		{context.DeadlineExceeded, 1, 20 * time.Millisecond},
		{context.DeadlineExceeded, 9, 30 * time.Millisecond},
	} {
		e := newTestEngine(&fakeJS{}, engineConfig{Workers: 1}, func(context.Context, eventmodel.Event) error { return tc.err })
		msg := newFakeMsg(subject, testEnvelope("test.begin", testCaseData("r", "t")))
		msg.delivered = tc.delivered
		e.onMessage(source{partition: p}, msg)
		msg.result(t)
		e.wg.Wait()
		e.hcancel()
		msg.mu.Lock()
		got := msg.nakDelay
		msg.mu.Unlock()
		if got != tc.want {
			t.Errorf("%v delivery %d: nak delay %v, want %v", tc.err, tc.delivered, got, tc.want)
		}
	}
}

func TestEngineDLQFailureKeepsMessage(t *testing.T) {
	js := &fakeJS{err: errors.New("nats down")}
	e := newTestEngine(js, engineConfig{Workers: 1}, func(context.Context, eventmodel.Event) error { return errors.New("bad") })
	defer e.hcancel()
	subject, p := partitionSubject("t.events", 4, "r", "t")
	msg := newFakeMsg(subject, testEnvelope("test.begin", testCaseData("r", "t")))
	msg.delivered = 3
	e.onMessage(source{partition: p}, msg)
	got := msg.result(t)
	e.wg.Wait()
	if len(got) != 1 || got[0] != "nakdelay" {
		t.Fatalf("a message whose DLQ publish failed must be retried, got %v", got)
	}
}

func TestEnginePassesMetaAndSurvivesPanic(t *testing.T) {
	subject, p := partitionSubject("t.events", 4, "r", "t")
	var got EventMeta
	var ok bool
	e := newTestEngine(&fakeJS{}, engineConfig{Workers: 1}, func(ctx context.Context, ev eventmodel.Event) error {
		got, ok = MetaFromContext(ctx)
		return nil
	})
	defer e.hcancel()
	msg := newFakeMsg(subject, testEnvelope("test.begin", testCaseData("r", "t")))
	msg.delivered, msg.seq = 2, 777
	e.onMessage(source{partition: p}, msg)
	msg.result(t)
	e.wg.Wait()
	if !ok || got.StreamSeq != 777 || got.Delivered != 2 || got.Partition != p || !got.Timestamp.Equal(time.Unix(1700000000, 0)) {
		t.Fatalf("meta = %+v (ok=%v)", got, ok)
	}
	if _, ok := MetaFromContext(context.Background()); ok {
		t.Fatal("empty context must carry no meta")
	}

	pe := newTestEngine(&fakeJS{}, engineConfig{Workers: 1}, func(context.Context, eventmodel.Event) error { panic("boom") })
	defer pe.hcancel()
	pm := newFakeMsg(subject, testEnvelope("test.begin", testCaseData("r", "t")))
	pe.onMessage(source{partition: p}, pm)
	if res := pm.result(t); res[0] != "nakdelay" {
		t.Fatalf("panicking handler must be retried, got %v", res)
	}
	pe.wg.Wait()
}

type countingMetrics struct {
	noopMetrics
	mismatches atomic.Int32
}

func (c *countingMetrics) PartitionMismatch(int, string) { c.mismatches.Add(1) }

func TestEnginePartitionMismatchStillProcesses(t *testing.T) {
	subject, p := partitionSubject("t.events", 4, "r", "t")
	wrong := (p + 1) % 4
	metrics := &countingMetrics{}
	e := newTestEngine(&fakeJS{}, engineConfig{Workers: 1}, func(context.Context, eventmodel.Event) error { return nil })
	e.metrics = metrics
	defer e.hcancel()

	msg := newFakeMsg(subject, testEnvelope("test.begin", testCaseData("r", "t")))
	e.onMessage(source{partition: wrong}, msg)
	if res := msg.result(t); res[0] != "ack" {
		t.Fatalf("mismatched message must still be processed, got %v", res)
	}
	e.wg.Wait()
	if metrics.mismatches.Load() != 1 {
		t.Fatalf("mismatch counter = %d, want 1", metrics.mismatches.Load())
	}

	ok := newFakeMsg(subject, testEnvelope("test.begin", testCaseData("r", "t")))
	e.onMessage(source{partition: p}, ok)
	ok.result(t)
	e.wg.Wait()
	if metrics.mismatches.Load() != 1 {
		t.Fatal("a correctly routed message must not count as mismatch")
	}
}

func TestEngineRunEndMarkerNeedsRunID(t *testing.T) {
	e := newTestEngine(&fakeJS{}, engineConfig{Workers: 1}, func(context.Context, eventmodel.Event) error { return nil })
	defer e.hcancel()
	good := newFakeMsg("t.events.p01.run.end", testEnvelope("run.end", `{"run_id":"r","execution_id":"e"}`))
	e.onMessage(source{partition: 1}, good)
	if res := good.result(t); res[0] != "ack" {
		t.Fatalf("run.end marker: %v", res)
	}
	bad := newFakeMsg("t.events.p01.run.end", testEnvelope("run.end", `{"execution_id":"e"}`))
	e.onMessage(source{partition: 1}, bad)
	if res := bad.result(t); res[0] != "term" {
		t.Fatalf("run.end without run id: %v", res)
	}
	e.wg.Wait()
}

// A message that waits for a worker slot is kept alive with InProgress and
// runs once a slot frees up; the worker bound is never exceeded.
func TestEngineSlotWaitSendsInProgress(t *testing.T) {
	var running, maxRunning atomic.Int32
	release := make(chan struct{})
	started := make(chan struct{}, 4)
	e := newTestEngine(&fakeJS{}, engineConfig{Workers: 1, AckWait: 30 * time.Millisecond}, func(context.Context, eventmodel.Event) error {
		n := running.Add(1)
		for {
			m := maxRunning.Load()
			if n <= m || maxRunning.CompareAndSwap(m, n) {
				break
			}
		}
		started <- struct{}{}
		<-release
		running.Add(-1)
		return nil
	})
	defer e.hcancel()
	subject, p := partitionSubject("t.events", 4, "r", "t")
	first := newFakeMsg(subject, testEnvelope("test.begin", testCaseData("r", "t")))
	second := newFakeMsg(subject, testEnvelope("test.begin", testCaseData("r", "t")))
	e.onMessage(source{partition: p}, first)
	<-started
	e.onMessage(source{partition: p}, second)

	deadline := time.Now().Add(5 * time.Second)
	for second.inProgress.Load() < 2 {
		if time.Now().After(deadline) {
			t.Fatalf("waiting message got %d InProgress, want >= 2", second.inProgress.Load())
		}
		time.Sleep(5 * time.Millisecond)
	}
	if running.Load() != 1 {
		t.Fatalf("running handlers = %d with 1 worker", running.Load())
	}
	release <- struct{}{}
	first.result(t)
	<-started
	release <- struct{}{}
	if res := second.result(t); res[0] != "ack" {
		t.Fatalf("second: %v", res)
	}
	e.wg.Wait()
	if maxRunning.Load() != 1 {
		t.Fatalf("max concurrent handlers = %d, want 1", maxRunning.Load())
	}
}

// A long-running handler also keeps its message alive.
func TestEngineHandlerSendsInProgress(t *testing.T) {
	e := newTestEngine(&fakeJS{}, engineConfig{Workers: 1, AckWait: 30 * time.Millisecond}, func(context.Context, eventmodel.Event) error {
		time.Sleep(120 * time.Millisecond)
		return nil
	})
	defer e.hcancel()
	subject, p := partitionSubject("t.events", 4, "r", "t")
	msg := newFakeMsg(subject, testEnvelope("test.begin", testCaseData("r", "t")))
	e.onMessage(source{partition: p}, msg)
	msg.result(t)
	e.wg.Wait()
	if n := msg.inProgress.Load(); n < 2 {
		t.Fatalf("InProgress sent %d times during a 120ms handler with 10ms interval", n)
	}
}

func TestEngineStopNaksUnstartedAndWaitsForRunning(t *testing.T) {
	release := make(chan struct{})
	started := make(chan struct{}, 1)
	e := newTestEngine(&fakeJS{}, engineConfig{Workers: 1, ShutdownTimeout: 5 * time.Second}, func(context.Context, eventmodel.Event) error {
		started <- struct{}{}
		<-release
		return nil
	})
	subject, p := partitionSubject("t.events", 4, "r", "t")
	running := newFakeMsg(subject, testEnvelope("test.begin", testCaseData("r", "t")))
	held := newFakeMsg(subject, testEnvelope("test.begin", testCaseData("r", "t")))
	e.onMessage(source{partition: p}, running)
	<-started
	e.onMessage(source{partition: p}, held)

	shutdownDone := make(chan struct{})
	go func() { e.shutdown(nil); close(shutdownDone) }()

	if res := held.result(t); res[0] != "nak" {
		t.Fatalf("unstarted message must be NAKed, got %v", res)
	}
	select {
	case <-shutdownDone:
		t.Fatal("shutdown returned while a handler was still running")
	case <-time.After(50 * time.Millisecond):
	}
	late := newFakeMsg(subject, testEnvelope("test.begin", testCaseData("r", "t")))
	e.onMessage(source{partition: p}, late)
	if res := late.result(t); res[0] != "nak" {
		t.Fatalf("message delivered after stop must be NAKed, got %v", res)
	}
	close(release)
	select {
	case <-shutdownDone:
	case <-time.After(5 * time.Second):
		t.Fatal("shutdown did not finish after handler returned")
	}
	if res := running.result(t); res[0] != "ack" {
		t.Fatalf("running message must finish and ack, got %v", res)
	}
}

func TestEngineShutdownTimeoutCancelsHandlers(t *testing.T) {
	cancelled := make(chan struct{})
	e := newTestEngine(&fakeJS{}, engineConfig{Workers: 1, ShutdownTimeout: 50 * time.Millisecond}, func(ctx context.Context, _ eventmodel.Event) error {
		<-ctx.Done()
		close(cancelled)
		return ctx.Err()
	})
	subject, p := partitionSubject("t.events", 4, "r", "t")
	msg := newFakeMsg(subject, testEnvelope("test.begin", testCaseData("r", "t")))
	e.onMessage(source{partition: p}, msg)
	time.Sleep(20 * time.Millisecond)
	start := time.Now()
	e.shutdown(nil)
	select {
	case <-cancelled:
	default:
		t.Fatal("handler context was not cancelled after the shutdown timeout")
	}
	if time.Since(start) > 3*time.Second {
		t.Fatalf("shutdown took %v", time.Since(start))
	}
	if res := msg.result(t); res[0] != "nakdelay" {
		t.Fatalf("a handler cancelled by shutdown is an infrastructure retry, got %v", res)
	}
}

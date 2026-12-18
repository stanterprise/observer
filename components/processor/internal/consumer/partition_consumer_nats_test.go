package consumer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	eventmodel "github.com/stanterprise/observer/internal/event"
	"github.com/stanterprise/observer/internal/partition"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"
)

const natsTestImage = "nats:2.10.26-alpine"

// natsTestURL returns NATS_TEST_URL or starts a throwaway nats container.
func natsTestURL(t *testing.T) string {
	t.Helper()
	if url := os.Getenv("NATS_TEST_URL"); url != "" {
		return url
	}
	if os.Getenv("OBSERVER_NATS_TEST") != "1" {
		t.Skip("set NATS_TEST_URL or OBSERVER_NATS_TEST=1 to run NATS integration tests")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	container, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: testcontainers.ContainerRequest{
			Name:         fmt.Sprintf("obs-partcons-%d", time.Now().UnixNano()),
			Image:        natsTestImage,
			ExposedPorts: []string{"4222/tcp"},
			Cmd:          []string{"-js"},
			WaitingFor:   wait.ForListeningPort("4222/tcp"),
		},
		Started: true,
	})
	if err != nil {
		t.Fatalf("start NATS container: %v", err)
	}
	t.Cleanup(func() {
		if err := container.Terminate(context.Background()); err != nil {
			t.Errorf("terminate NATS container: %v", err)
		}
	})
	host, err := container.Host(ctx)
	if err != nil {
		t.Fatal(err)
	}
	port, err := container.MappedPort(ctx, "4222/tcp")
	if err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf("nats://%s:%s", host, port.Port())
}

type natsEnv struct {
	url    string
	stream string
	prefix string
	n      int
	js     jetstream.JetStream
}

// newNATSEnv creates an isolated stream claimed for n partitions.
func newNATSEnv(t *testing.T, n int) *natsEnv {
	t.Helper()
	url := natsTestURL(t)
	_, js := connectJS(t, url)
	stream := fmt.Sprintf("pc_%d", time.Now().UnixNano())
	prefix := stream + ".events"
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := js.CreateStream(ctx, jetstream.StreamConfig{Name: stream, Subjects: []string{prefix + ".>"}}); err != nil {
		t.Fatalf("create stream: %v", err)
	}
	t.Cleanup(func() { _ = js.DeleteStream(context.Background(), stream) })
	if err := partition.EnsureStreamPartitions(ctx, js, stream, n); err != nil {
		t.Fatal(err)
	}
	return &natsEnv{url: url, stream: stream, prefix: prefix, n: n, js: js}
}

func connectJS(t *testing.T, url string) (*nats.Conn, jetstream.JetStream) {
	t.Helper()
	nc, err := nats.Connect(url)
	if err != nil {
		t.Fatalf("connect NATS: %v", err)
	}
	t.Cleanup(nc.Close)
	js, err := jetstream.New(nc)
	if err != nil {
		t.Fatal(err)
	}
	return nc, js
}

func (e *natsEnv) engineConfig() engineConfig {
	return engineConfig{
		Stream:          e.stream,
		ConsumerName:    "processor",
		Prefix:          e.prefix,
		DLQSubject:      e.prefix + ".dlq",
		Partitions:      e.n,
		Workers:         4,
		AckWait:         5 * time.Second,
		NakSchedule:     []time.Duration{50 * time.Millisecond, 100 * time.Millisecond, 200 * time.Millisecond},
		MaxDeliver:      5,
		ShutdownTimeout: 5 * time.Second,
		HandlerTimeout:  10 * time.Second,
	}
}

// publishKeyed publishes a test.begin event for (run, id) on its partition. The
// name field carries a label the stub handler reads back.
func (e *natsEnv) publishKeyed(t *testing.T, run, id, label string) int {
	t.Helper()
	p := partition.Key{RunID: run, ID: id}.Partition(e.n)
	data := fmt.Sprintf(`{"test_case":{"run_id":%q,"id":%q,"name":%q}}`, run, id, label)
	e.publish(t, partition.Subject(e.prefix, p, "test.begin"), "test.begin", data)
	return p
}

func (e *natsEnv) publish(t *testing.T, subject, typ, data string) {
	t.Helper()
	body, err := json.Marshal(eventmodel.Event{Type: eventmodel.EventType(typ), Timestamp: time.Now().UTC(), Data: json.RawMessage(data)})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := e.js.Publish(ctx, subject, body); err != nil {
		t.Fatalf("publish %s: %v", subject, err)
	}
}

// label extracts the name label published by publishKeyed.
func label(t testing.TB, ev eventmodel.Event) string {
	t.Helper()
	var d struct {
		TestCase struct {
			Name string `json:"name"`
		} `json:"test_case"`
	}
	if err := json.Unmarshal(ev.Data, &d); err != nil {
		t.Errorf("decode stub event: %v", err)
	}
	return d.TestCase.Name
}

type runningEngine struct {
	eng    *engine
	cancel context.CancelFunc
	done   chan error
	nc     *nats.Conn
}

// startEngine starts an engine on its own connection (one replica).
func startEngine(t *testing.T, env *natsEnv, cfg engineConfig, dispatch dispatchFunc) *runningEngine {
	t.Helper()
	nc, js := connectJS(t, env.url)
	eng := newEngine(js, cfg, dispatch, slog.New(slog.NewTextHandler(io.Discard, nil)), nil)
	ctx, cancel := context.WithCancel(context.Background())
	re := &runningEngine{eng: eng, cancel: cancel, done: make(chan error, 1), nc: nc}
	go func() { re.done <- eng.run(ctx) }()
	t.Cleanup(func() { re.stop(t) })
	return re
}

func (r *runningEngine) stop(t *testing.T) {
	r.cancel()
	select {
	case err := <-r.done:
		if err != nil {
			t.Errorf("engine run: %v", err)
		}
		r.done <- nil
	case <-time.After(30 * time.Second):
		t.Error("engine did not stop")
	}
}

func eventually(t *testing.T, timeout time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// Two replicas compete for many partitions. The broker must keep every
// partition strictly serial and ordered, and deliver every message once.
func TestPartitionOrderingWithCompetingReplicas(t *testing.T) {
	const (
		partitions = 16
		keys       = 40
		perKey     = 25
	)
	env := newNATSEnv(t, partitions)

	type state struct {
		mu       sync.Mutex
		active   map[int]int
		nextSeq  map[string]int
		seen     int
		violated []string
		byRep    [2]int
	}
	st := &state{active: map[int]int{}, nextSeq: map[string]int{}}
	stub := func(replica int) dispatchFunc {
		return func(ctx context.Context, ev eventmodel.Event) error {
			meta, _ := MetaFromContext(ctx)
			var d struct {
				TestCase struct {
					ID   string `json:"id"`
					Name string `json:"name"`
				} `json:"test_case"`
			}
			if err := json.Unmarshal(ev.Data, &d); err != nil {
				return err
			}
			seq, _ := strconv.Atoi(d.TestCase.Name)

			st.mu.Lock()
			st.active[meta.Partition]++
			if st.active[meta.Partition] > 1 {
				st.violated = append(st.violated, fmt.Sprintf("partition %d ran %d handlers at once", meta.Partition, st.active[meta.Partition]))
			}
			if want := st.nextSeq[d.TestCase.ID]; seq != want {
				st.violated = append(st.violated, fmt.Sprintf("key %s got seq %d, want %d (stream seq %d)", d.TestCase.ID, seq, want, meta.StreamSeq))
			}
			st.nextSeq[d.TestCase.ID] = seq + 1
			st.mu.Unlock()

			time.Sleep(time.Duration(rand.Intn(3)) * time.Millisecond)

			st.mu.Lock()
			st.active[meta.Partition]--
			st.seen++
			st.byRep[replica]++
			st.mu.Unlock()
			return nil
		}
	}
	a := startEngine(t, env, env.engineConfig(), stub(0))
	b := startEngine(t, env, env.engineConfig(), stub(1))

	for seq := 0; seq < perKey; seq++ {
		for k := 0; k < keys; k++ {
			env.publishKeyed(t, "run-order", fmt.Sprintf("test-%d", k), strconv.Itoa(seq))
		}
	}
	total := keys * perKey
	eventually(t, 60*time.Second, "all messages", func() bool {
		st.mu.Lock()
		defer st.mu.Unlock()
		return st.seen >= total
	})
	a.stop(t)
	b.stop(t)

	st.mu.Lock()
	defer st.mu.Unlock()
	if len(st.violated) > 0 {
		t.Fatalf("%d ordering violations, first: %s", len(st.violated), st.violated[0])
	}
	if st.seen != total {
		t.Fatalf("handled %d messages, want exactly %d", st.seen, total)
	}
	if st.byRep[0] == 0 || st.byRep[1] == 0 {
		t.Logf("load was not shared between replicas: %v", st.byRep)
	}
	t.Logf("messages per replica: %v", st.byRep)
}

// dlqConsumer reads the dead-letter subject.
func (e *natsEnv) dlqMessages(t *testing.T, want int, wait time.Duration) []map[string]any {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cons, err := e.js.CreateOrUpdateConsumer(ctx, e.stream, jetstream.ConsumerConfig{
		FilterSubject: e.prefix + ".dlq", AckPolicy: jetstream.AckNonePolicy,
	})
	if err != nil {
		t.Fatal(err)
	}
	var out []map[string]any
	deadline := time.Now().Add(wait)
	for len(out) < want && time.Now().Before(deadline) {
		batch, err := cons.Fetch(want, jetstream.FetchMaxWait(500*time.Millisecond))
		if err != nil {
			continue
		}
		for msg := range batch.Messages() {
			var m map[string]any
			if err := json.Unmarshal(msg.Data(), &m); err != nil {
				t.Fatalf("DLQ payload: %v", err)
			}
			out = append(out, m)
		}
	}
	return out
}

// A NAKed message is redelivered with a growing delivery count, after the
// scheduled delay, and the later messages of its partition wait behind it.
func TestRedeliveryAfterNakKeepsOrder(t *testing.T) {
	env := newNATSEnv(t, 4)
	var mu sync.Mutex
	var log []string
	var firstAttempt, successAt time.Time
	startEngine(t, env, env.engineConfig(), func(ctx context.Context, ev eventmodel.Event) error {
		meta, _ := MetaFromContext(ctx)
		mu.Lock()
		defer mu.Unlock()
		l := label(t, ev)
		log = append(log, fmt.Sprintf("%s#%d", l, meta.Delivered))
		if l == "first" {
			if meta.Delivered == 1 {
				firstAttempt = time.Now()
			}
			if meta.Delivered < 3 {
				return errors.New("constraint violation")
			}
			successAt = time.Now()
		}
		return nil
	})
	env.publishKeyed(t, "run-nak", "same-test", "first")
	env.publishKeyed(t, "run-nak", "same-test", "second")
	eventually(t, 15*time.Second, "both messages", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(log) >= 4
	})
	mu.Lock()
	defer mu.Unlock()
	want := []string{"first#1", "first#2", "first#3", "second#1"}
	for i, w := range want {
		if log[i] != w {
			t.Fatalf("delivery order = %v, want %v", log, want)
		}
	}
	if d := successAt.Sub(firstAttempt); d < 140*time.Millisecond {
		t.Fatalf("retries came after %v, want >= schedule 50ms+100ms", d)
	}
}

func TestFailureClassesEndToEnd(t *testing.T) {
	env := newNATSEnv(t, 4)
	var mu sync.Mutex
	deliveries := map[string]int{}
	var infraOK atomic.Bool
	startEngine(t, env, env.engineConfig(), func(ctx context.Context, ev eventmodel.Event) error {
		meta, _ := MetaFromContext(ctx)
		l := label(t, ev)
		mu.Lock()
		deliveries[l]++
		mu.Unlock()
		switch l {
		case "data":
			return errors.New("unexpected state")
		case "infra":
			if meta.Delivered <= 6 {
				return &timeoutErr{}
			}
			infraOK.Store(true)
		}
		return nil
	})
	env.publishKeyed(t, "run-fc", "t-data", "data")
	env.publishKeyed(t, "run-fc", "t-infra", "infra")
	env.publish(t, partition.Subject(env.prefix, 0, "test.begin"), "test.begin", `{"test_case":{"id":"x","name":"permanent"}}`) // no run_id

	// Data: 3 deliveries (50ms, 100ms retries, then DLQ), permanent: 1 DLQ without handler.
	dlq := env.dlqMessages(t, 2, 15*time.Second)
	if len(dlq) != 2 {
		t.Fatalf("DLQ has %d messages, want 2 (data and permanent)", len(dlq))
	}
	classes := map[string]bool{}
	for _, m := range dlq {
		classes[m["class"].(string)] = true
	}
	if !classes["data"] || !classes["permanent"] {
		t.Fatalf("DLQ classes = %v", classes)
	}
	eventually(t, 30*time.Second, "infra message to succeed after outage", infraOK.Load)

	mu.Lock()
	defer mu.Unlock()
	if deliveries["data"] != 3 {
		t.Fatalf("data message delivered %d times, want 3", deliveries["data"])
	}
	if deliveries["permanent"] != 0 {
		t.Fatal("permanent failure reached the handler")
	}
	if deliveries["infra"] < 7 {
		t.Fatalf("infra message delivered %d times, want >= 7", deliveries["infra"])
	}
	if extra := env.dlqMessages(t, 3, 2*time.Second); len(extra) != 2 {
		t.Fatalf("infrastructure error must never reach the DLQ, got %d DLQ messages", len(extra))
	}
}

// timeoutErr is a timeout error the classifier treats as infrastructure.
type timeoutErr struct{}

func (*timeoutErr) Error() string   { return "i/o timeout" }
func (*timeoutErr) Timeout() bool   { return true }
func (*timeoutErr) Temporary() bool { return true }

// A replica that dies without acking: its in-flight message is redelivered to
// the other replica after AckWait, and the partition stays blocked until then.
func TestCrashRedeliveryAfterAckWait(t *testing.T) {
	env := newNATSEnv(t, 2)
	cfg := env.engineConfig()
	cfg.AckWait = 1500 * time.Millisecond
	cfg.ShutdownTimeout = time.Second

	gotA := make(chan struct{})
	releaseA := make(chan struct{})
	defer close(releaseA)
	a := startEngine(t, env, cfg, func(ctx context.Context, ev eventmodel.Event) error {
		select {
		case <-gotA:
		default:
			close(gotA)
		}
		<-releaseA
		return nil
	})
	env.publishKeyed(t, "run-crash", "t1", "m1")
	env.publishKeyed(t, "run-crash", "t1", "m2")
	select {
	case <-gotA:
	case <-time.After(10 * time.Second):
		t.Fatal("replica A never received the message")
	}

	type delivery struct {
		label     string
		delivered uint64
		at        time.Time
	}
	var mu sync.Mutex
	var got []delivery
	crashed := time.Now()
	a.nc.Close() // kill the connection: no ack, no more InProgress
	startEngine(t, env, cfg, func(ctx context.Context, ev eventmodel.Event) error {
		meta, _ := MetaFromContext(ctx)
		mu.Lock()
		got = append(got, delivery{label(t, ev), meta.Delivered, time.Now()})
		mu.Unlock()
		return nil
	})
	eventually(t, 20*time.Second, "redelivery to replica B", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(got) >= 2
	})
	mu.Lock()
	defer mu.Unlock()
	if got[0].label != "m1" || got[0].delivered != 2 || got[1].label != "m2" {
		t.Fatalf("deliveries after crash = %+v, want m1 (2nd delivery) then m2", got)
	}
	if d := got[0].at.Sub(crashed); d < time.Second {
		t.Fatalf("message was redelivered %v after the crash, want about AckWait (1.5s)", d)
	}
}

// On shutdown a message that was delivered but never started is NAKed at once
// instead of waiting out AckWait, and the running handler is allowed to finish.
func TestGracefulShutdownNaksUnstarted(t *testing.T) {
	env := newNATSEnv(t, 8)
	cfg := env.engineConfig()
	cfg.Workers = 1
	cfg.AckWait = time.Minute

	// Pick two keys on different partitions.
	p1 := env.publishKeyed(t, "run-shutdown", "k0", "a")
	var p2 int
	for i := 1; ; i++ {
		p2 = env.publishKeyed(t, "run-shutdown", fmt.Sprintf("k%d", i), "b")
		if p2 != p1 {
			break
		}
	}
	var calls atomic.Int32
	started := make(chan struct{}, 4)
	release := make(chan struct{})
	re := startEngine(t, env, cfg, func(context.Context, eventmodel.Event) error {
		calls.Add(1)
		started <- struct{}{}
		<-release
		return nil
	})
	<-started

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	infoOf := func(p int) *jetstream.ConsumerInfo {
		c, err := env.js.Consumer(ctx, env.stream, partitionDurable("processor", p))
		if err != nil {
			t.Fatal(err)
		}
		info, err := c.Info(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return info
	}
	eventually(t, 10*time.Second, "both partitions to hold a message", func() bool {
		a, b := infoOf(p1), infoOf(p2)
		return a.NumAckPending == 1 && b.NumAckPending == 1
	})

	re.cancel()
	time.Sleep(500 * time.Millisecond) // let the unstarted message be NAKed
	select {
	case err := <-re.done:
		t.Fatalf("engine stopped (%v) while a handler was still running", err)
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	if err := <-re.done; err != nil {
		t.Fatal(err)
	}
	re.done <- nil
	if calls.Load() != 1 {
		t.Fatalf("handler ran %d times, want 1 (the held message must not start)", calls.Load())
	}

	// The NAKed message is immediately available to another consumer of the durable.
	for _, p := range []int{p1, p2} {
		c, err := env.js.Consumer(ctx, env.stream, partitionDurable("processor", p))
		if err != nil {
			t.Fatal(err)
		}
		batch, err := c.Fetch(1, jetstream.FetchMaxWait(2*time.Second))
		if err != nil {
			t.Fatal(err)
		}
		for msg := range batch.Messages() {
			md, _ := msg.Metadata()
			if md.NumDelivered != 2 {
				t.Fatalf("partition %d: message delivered %d times, want 2 (NAK, then redelivery)", p, md.NumDelivered)
			}
			t.Logf("partition %d redelivered immediately after shutdown", p)
			return
		}
	}
	t.Fatal("the NAKed message was not redelivered within 2s although AckWait is 1m")
}

// The processor of the previous version created its durable without filters.
// Updating it with FilterSubjects must keep working on the existing durable and
// stop it from receiving partitioned messages, stored or new.
func TestLegacyDurableIsNarrowedWithFilterSubjects(t *testing.T) {
	env := newNATSEnv(t, 4)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// State of an old deployment: unfiltered durable, mixed traffic stored.
	old, err := env.js.CreateOrUpdateConsumer(ctx, env.stream, jetstream.ConsumerConfig{
		Durable: "processor", AckPolicy: jetstream.AckExplicitPolicy,
		DeliverPolicy: jetstream.DeliverAllPolicy, AckWait: time.Second, MaxDeliver: 5,
	})
	if err != nil {
		t.Fatal(err)
	}
	env.publishKeyed(t, "run-mix", "t0", "part-0")
	env.publish(t, partition.LegacySubject(env.prefix, "test.begin"), "test.begin", `{"test_case":{"run_id":"run-mix","id":"l0","name":"legacy-0"}}`)
	env.publishKeyed(t, "run-mix", "t1", "part-1")
	env.publish(t, partition.LegacySubject(env.prefix, "test.begin"), "test.begin", `{"test_case":{"run_id":"run-mix","id":"l1","name":"legacy-1"}}`)
	// The old consumer has fetched the first two (one partitioned, one legacy)
	// and not acked them.
	batch, err := old.Fetch(2, jetstream.FetchMaxWait(2*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	pending := 0
	for range batch.Messages() {
		pending++
	}
	if pending != 2 {
		t.Fatalf("precondition: fetched %d messages, want 2", pending)
	}

	type result struct {
		partition int
		delivered uint64
	}
	var mu sync.Mutex
	got := map[string][]result{}
	cfg := env.engineConfig()
	cfg.LegacyDrain = true
	cfg.AckWait = time.Second
	re := startEngine(t, env, cfg, func(ctx context.Context, ev eventmodel.Event) error {
		meta, _ := MetaFromContext(ctx)
		mu.Lock()
		got[label(t, ev)] = append(got[label(t, ev)], result{meta.Partition, meta.Delivered})
		mu.Unlock()
		return nil
	})
	eventually(t, 20*time.Second, "all four events", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(got) >= 4
	})
	// Leave time for stray redeliveries of the pending messages.
	time.Sleep(3 * time.Second)
	re.stop(t)

	mu.Lock()
	defer mu.Unlock()
	for _, name := range []string{"legacy-0", "legacy-1"} {
		if r := got[name]; len(r) != 1 || r[0].partition != LegacyPartition {
			t.Fatalf("%s: %+v, want one delivery through the legacy durable", name, r)
		}
	}
	for _, name := range []string{"part-0", "part-1"} {
		r := got[name]
		if len(r) != 1 || r[0].partition < 0 {
			t.Fatalf("%s: %+v, want exactly one delivery through a partition durable", name, r)
		}
	}

	c, err := env.js.Consumer(ctx, env.stream, "processor")
	if err != nil {
		t.Fatal(err)
	}
	info, err := c.Info(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(info.Config.FilterSubjects) != len(partition.LegacyFilterSubjects(env.prefix)) {
		t.Fatalf("legacy durable filters = %v", info.Config.FilterSubjects)
	}
	if info.NumPending != 0 || info.NumAckPending != 0 {
		t.Fatalf("legacy durable not drained: pending=%d ack pending=%d", info.NumPending, info.NumAckPending)
	}
}

// With LegacyDrain=false the legacy durable is neither created nor consumed.
func TestLegacyDrainDisabledLeavesLegacyDurableAlone(t *testing.T) {
	env := newNATSEnv(t, 2)
	env.publish(t, partition.LegacySubject(env.prefix, "test.begin"), "test.begin", `{"test_case":{"run_id":"r","id":"l","name":"legacy"}}`)
	var legacySeen atomic.Int32
	var partSeen atomic.Int32
	startEngine(t, env, env.engineConfig(), func(ctx context.Context, ev eventmodel.Event) error {
		if meta, _ := MetaFromContext(ctx); meta.legacy() {
			legacySeen.Add(1)
		} else {
			partSeen.Add(1)
		}
		return nil
	})
	env.publishKeyed(t, "r", "t", "p")
	eventually(t, 10*time.Second, "partitioned event", func() bool { return partSeen.Load() == 1 })
	time.Sleep(500 * time.Millisecond)
	if legacySeen.Load() != 0 {
		t.Fatal("LegacyDrain=false must not consume legacy subjects")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := env.js.Consumer(ctx, env.stream, "processor"); !errors.Is(err, jetstream.ErrConsumerNotFound) {
		t.Fatalf("legacy durable must not be created when drain is disabled, got %v", err)
	}
}

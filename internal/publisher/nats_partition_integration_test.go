package publisher

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	eventmodel "github.com/stanterprise/observer/internal/event"
	"github.com/stanterprise/observer/internal/partition"
	"github.com/stanterprise/proto-go/testsystem/v1/entities"
	"github.com/stanterprise/proto-go/testsystem/v1/events"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"
)

// Opt-in NATS integration tests: set NATS_TEST_URL to use a running server, or
// OBSERVER_NATS_TEST=1 to start one with testcontainers (one container shared
// by this package's tests).

const natsTestImage = "nats:2.10-alpine"

var (
	sharedNATS struct {
		once      sync.Once
		url       string
		err       error
		container testcontainers.Container
	}
)

func TestMain(m *testing.M) {
	code := m.Run()
	if c := sharedNATS.container; c != nil {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		if err := c.Terminate(ctx); err != nil {
			fmt.Fprintf(os.Stderr, "terminate NATS container: %v\n", err)
		}
		cancel()
	}
	os.Exit(code)
}

func natsURL(t *testing.T) string {
	t.Helper()
	if url := os.Getenv("NATS_TEST_URL"); url != "" {
		return url
	}
	if os.Getenv("OBSERVER_NATS_TEST") != "1" {
		t.Skip("set NATS_TEST_URL or OBSERVER_NATS_TEST=1 to run the NATS integration tests")
	}
	sharedNATS.once.Do(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		c, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
			ContainerRequest: testcontainers.ContainerRequest{
				Name:         fmt.Sprintf("obs-publish-nats-%d", time.Now().UnixNano()),
				Image:        natsTestImage,
				ExposedPorts: []string{"4222/tcp"},
				Cmd:          []string{"-js"},
				WaitingFor:   wait.ForListeningPort("4222/tcp"),
			},
			Started: true,
		})
		sharedNATS.container = c
		if err != nil {
			sharedNATS.err = err
			return
		}
		host, err := c.Host(ctx)
		if err != nil {
			sharedNATS.err = err
			return
		}
		port, err := c.MappedPort(ctx, "4222/tcp")
		if err != nil {
			sharedNATS.err = err
			return
		}
		sharedNATS.url = fmt.Sprintf("nats://%s:%s", host, port.Port())
	})
	if sharedNATS.err != nil {
		t.Fatalf("start NATS container: %v", sharedNATS.err)
	}
	return sharedNATS.url
}

type natsEnv struct {
	url    string
	stream string
	prefix string
	js     jetstream.JetStream
}

func newNATSEnv(t *testing.T) *natsEnv {
	t.Helper()
	url := natsURL(t)
	nc, err := nats.Connect(url)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	js, err := jetstream.New(nc)
	if err != nil {
		t.Fatal(err)
	}
	e := &natsEnv{url: url, stream: fmt.Sprintf("pub_test_%d", time.Now().UnixNano()), js: js}
	e.prefix = e.stream + ".events"
	t.Cleanup(func() {
		_ = js.DeleteStream(context.Background(), e.stream)
		nc.Close()
	})
	return e
}

func (e *natsEnv) publisher(t *testing.T, partitions int) *NATSPublisher {
	t.Helper()
	pub, err := NewNATSPublisher(NATSConfig{
		URL: e.url, StreamName: e.stream, SubjectPrefix: e.prefix, Partitions: partitions,
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("NewNATSPublisher: %v", err)
	}
	t.Cleanup(func() { _ = pub.Close() })
	return pub
}

// messages returns every message currently stored in the stream.
func (e *natsEnv) messages(t *testing.T) []*jetstream.RawStreamMsg {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	s, err := e.js.Stream(ctx, e.stream)
	if err != nil {
		t.Fatal(err)
	}
	info, err := s.Info(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var out []*jetstream.RawStreamMsg
	for seq := info.State.FirstSeq; seq != 0 && seq <= info.State.LastSeq; seq++ {
		msg, err := s.GetMsg(ctx, seq)
		if err != nil {
			t.Fatalf("GetMsg(%d): %v", seq, err)
		}
		out = append(out, msg)
	}
	return out
}

func testStepBegin(stepID string) *events.StepBeginEventRequest {
	return &events.StepBeginEventRequest{Step: &entities.StepRun{Id: stepID, RunId: "run-1", TestCaseId: "run-1-test-1"}}
}

func TestIntegrationSubjectsAndHeaders(t *testing.T) {
	const n = 8
	e := newNATSEnv(t)
	pub := e.publisher(t, n)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	step := testStepBegin("s1")
	suite := &events.SuiteBeginEventRequest{Suite: &entities.TestSuiteRun{Id: "suite-1", RunId: "run-1"}}
	pubs := []struct {
		t    eventmodel.EventType
		data interface{}
	}{
		{eventmodel.EventTypeStepBegin, step},
		{eventmodel.EventTypeSuiteBegin, suite},
		{eventmodel.EventTypeStdOutput, &events.StdOutputEventRequest{TestId: "test-1", Message: "hi"}},
		{eventmodel.EventTypeHeartbeat, &events.HeartbeatEventRequest{SourceId: "src"}},
	}
	for _, p := range pubs {
		if err := pub.Publish(ctx, p.t, p.data); err != nil {
			t.Fatalf("Publish(%s): %v", p.t, err)
		}
	}

	stepP := partition.Key{RunID: "run-1", ID: "test-1"}.Partition(n)
	suiteP := partition.Key{RunID: "run-1", ID: "suite-1"}.Partition(n)
	stepID, _ := partition.MessageID(partition.TypeStepBegin, step)
	suiteID, _ := partition.MessageID(partition.TypeSuiteBegin, suite)

	type want struct {
		subject, partition, msgID string
	}
	wants := []want{
		{partition.Subject(e.prefix, stepP, "step.begin"), fmt.Sprint(stepP), stepID},
		{partition.Subject(e.prefix, suiteP, "suite.begin"), fmt.Sprint(suiteP), suiteID},
		{e.prefix + ".live.stdout", "", ""},
		{e.prefix + ".live.heartbeat", "", ""},
	}
	msgs := e.messages(t)
	if len(msgs) != len(wants) {
		t.Fatalf("stored %d messages, want %d", len(msgs), len(wants))
	}
	for i, w := range wants {
		m := msgs[i]
		h := nats.Header(m.Header)
		if m.Subject != w.subject {
			t.Errorf("msg %d subject = %q, want %q", i, m.Subject, w.subject)
		}
		if got := h.Get(partition.HeaderPartition); got != w.partition {
			t.Errorf("msg %d %s = %q, want %q", i, partition.HeaderPartition, got, w.partition)
		}
		if got := h.Get(partition.HeaderPartitions); got != fmt.Sprint(n) {
			t.Errorf("msg %d %s = %q, want %d", i, partition.HeaderPartitions, got, n)
		}
		if got := h.Get(partition.HeaderMsgID); got != w.msgID {
			t.Errorf("msg %d %s = %q, want %q", i, partition.HeaderMsgID, got, w.msgID)
		}
	}
}

func TestIntegrationDedupeByMsgID(t *testing.T) {
	e := newNATSEnv(t)
	pub := e.publisher(t, 8)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	for i := 0; i < 2; i++ {
		if err := pub.Publish(ctx, eventmodel.EventTypeStepBegin, testStepBegin("s1")); err != nil {
			t.Fatalf("publish #%d (duplicate must be success): %v", i, err)
		}
	}
	if got := len(e.messages(t)); got != 1 {
		t.Fatalf("stream holds %d messages after publishing the same step twice, want 1", got)
	}
	if err := pub.Publish(ctx, eventmodel.EventTypeStepBegin, testStepBegin("s2")); err != nil {
		t.Fatal(err)
	}
	if got := len(e.messages(t)); got != 2 {
		t.Fatalf("stream holds %d messages, want 2", got)
	}
}

func TestIntegrationRunEndFanOut(t *testing.T) {
	const n = 8
	e := newNATSEnv(t)
	pub := e.publisher(t, n)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	end := &events.TestRunEndEventRequest{RunId: "run-1", ExecutionId: "exec-1"}
	if err := pub.Publish(ctx, eventmodel.EventTypeRunEnd, end); err != nil {
		t.Fatal(err)
	}
	msgs := e.messages(t)
	if len(msgs) != n {
		t.Fatalf("run.end produced %d messages, want %d", len(msgs), n)
	}
	subjects := make([]string, 0, n)
	for _, m := range msgs {
		subjects = append(subjects, m.Subject)
		h := nats.Header(m.Header)
		p := h.Get(partition.HeaderPartition)
		var idx int
		if _, err := fmt.Sscan(p, &idx); err != nil {
			t.Fatalf("bad %s %q", partition.HeaderPartition, p)
		}
		if got, want := h.Get(partition.HeaderMsgID), partition.RunEndMarkerID("run-1", "exec-1", idx); got != want {
			t.Errorf("marker %d id = %q, want %q", idx, got, want)
		}
		if m.Subject != partition.Subject(e.prefix, idx, "run.end") {
			t.Errorf("marker subject %q does not match partition %d", m.Subject, idx)
		}
	}
	sort.Strings(subjects)
	for i := 1; i < len(subjects); i++ {
		if subjects[i] == subjects[i-1] {
			t.Fatalf("duplicate marker subject %s", subjects[i])
		}
	}

	if err := pub.Publish(ctx, eventmodel.EventTypeRunEnd, end); err != nil {
		t.Fatalf("republish run.end: %v", err)
	}
	if got := len(e.messages(t)); got != n {
		t.Fatalf("after republish stream holds %d messages, want %d (deduped)", got, n)
	}

	if err := pub.Publish(ctx, eventmodel.EventTypeRunEnd, &events.TestRunEndEventRequest{RunId: "run-1", ExecutionId: "exec-2"}); err != nil {
		t.Fatal(err)
	}
	if got := len(e.messages(t)); got != 2*n {
		t.Fatalf("a new execution must add %d markers, stream holds %d", n, got)
	}
}

func TestIntegrationRunEndFanOutRespectsContext(t *testing.T) {
	e := newNATSEnv(t)
	pub := e.publisher(t, 4)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := pub.Publish(ctx, eventmodel.EventTypeRunEnd, &events.TestRunEndEventRequest{RunId: "r", ExecutionId: "x"}); err == nil {
		t.Fatal("Publish with a canceled context should fail")
	}
}

func TestIntegrationStreamMetadataMismatchFailsFast(t *testing.T) {
	e := newNATSEnv(t)
	e.publisher(t, 8)

	_, err := NewNATSPublisher(NATSConfig{URL: e.url, StreamName: e.stream, SubjectPrefix: e.prefix, Partitions: 16}, nil)
	var mismatch *partition.MismatchError
	if !errors.As(err, &mismatch) {
		t.Fatalf("err = %v, want *partition.MismatchError", err)
	}
	if mismatch.Have != 8 || mismatch.Want != 16 {
		t.Fatalf("mismatch = %+v, want Have=8 Want=16", mismatch)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	s, err := e.js.Stream(ctx, e.stream)
	if err != nil {
		t.Fatal(err)
	}
	if got := s.CachedInfo().Config.Metadata[partition.StreamMetaPartitions]; got != "8" {
		t.Fatalf("stream metadata = %q, want 8", got)
	}
}

func TestIntegrationLegacyMode(t *testing.T) {
	e := newNATSEnv(t)
	pub := e.publisher(t, 0)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	if err := pub.Publish(ctx, eventmodel.EventTypeStepBegin, testStepBegin("s1")); err != nil {
		t.Fatal(err)
	}
	if err := pub.Publish(ctx, eventmodel.EventTypeRunEnd, &events.TestRunEndEventRequest{RunId: "run-1", ExecutionId: "e"}); err != nil {
		t.Fatal(err)
	}
	if err := pub.Publish(ctx, eventmodel.EventTypeStdOutput, &events.StdOutputEventRequest{TestId: "t"}); err != nil {
		t.Fatal(err)
	}
	msgs := e.messages(t)
	wantSubjects := []string{e.prefix + ".step.begin", e.prefix + ".run.end", e.prefix + ".stdout"}
	if len(msgs) != len(wantSubjects) {
		t.Fatalf("stored %d messages, want %d (single run.end in legacy mode)", len(msgs), len(wantSubjects))
	}
	for i, m := range msgs {
		if m.Subject != wantSubjects[i] {
			t.Errorf("msg %d subject = %q, want %q", i, m.Subject, wantSubjects[i])
		}
		if len(m.Header) != 0 {
			t.Errorf("msg %d has headers in legacy mode: %v", i, m.Header)
		}
	}

	ctx2, cancel2 := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel2()
	s, err := e.js.Stream(ctx2, e.stream)
	if err != nil {
		t.Fatal(err)
	}
	if _, has := s.CachedInfo().Config.Metadata[partition.StreamMetaPartitions]; has {
		t.Fatal("legacy mode must not record partition metadata")
	}
}

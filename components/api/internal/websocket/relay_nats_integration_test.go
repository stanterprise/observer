package websocket

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	eventmodel "github.com/stanterprise/observer/internal/event"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"
)

// startNATS returns the URL of a JetStream server: NATS_TEST_URL when set,
// otherwise a throwaway container that is removed when the test ends.
func startNATS(ctx context.Context, t *testing.T) string {
	t.Helper()

	if url := os.Getenv("NATS_TEST_URL"); url != "" {
		return url
	}

	container, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: testcontainers.ContainerRequest{
			Name:         fmt.Sprintf("obs-wsrelay-%d", time.Now().UnixNano()),
			Image:        "nats:2.11-alpine",
			ExposedPorts: []string{"4222/tcp"},
			Cmd:          []string{"-js"},
			WaitingFor:   wait.ForListeningPort("4222/tcp"),
		},
		Started: true,
	})
	testcontainers.CleanupContainer(t, container)
	if err != nil {
		t.Fatalf("start NATS container: %v", err)
	}

	host, err := container.Host(ctx)
	if err != nil {
		t.Fatalf("NATS container host: %v", err)
	}
	port, err := container.MappedPort(ctx, "4222/tcp")
	if err != nil {
		t.Fatalf("NATS container port: %v", err)
	}
	return fmt.Sprintf("nats://%s:%s", host, port.Port())
}

func testCaseData(id string) string {
	return fmt.Sprintf(`{"test_case":{"id":%q,"run_id":"run-1","test_suite_id":"suite-1","name":"should login","status":"TEST_CASE_STATUS_RUNNING","start_time":"2026-05-11T00:31:11.964Z"}}`, id)
}

// The relay against a real JetStream server, with messages on all three subject
// schemes and the headers ingestion puts on them.
func TestRelay_NATSIntegration_PartitionedSubjects(t *testing.T) {
	if os.Getenv("NATS_TEST_URL") == "" && os.Getenv("OBSERVER_NATS_TEST") != "1" {
		t.Skip("set NATS_TEST_URL or OBSERVER_NATS_TEST=1 to run the WebSocket relay NATS integration test")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	url := startNATS(ctx, t)

	nc, err := nats.Connect(url, nats.Name("obs-wsrelay-test"))
	if err != nil {
		t.Fatalf("connect to NATS: %v", err)
	}
	t.Cleanup(nc.Close)
	js, err := jetstream.New(nc)
	if err != nil {
		t.Fatalf("create jetstream context: %v", err)
	}

	// A prefix with a different token count than the default one: the relay
	// must not depend on it.
	id := time.Now().UnixNano()
	stream := fmt.Sprintf("wsrelay_%d", id)
	prefix := fmt.Sprintf("obswsrelay%d.a.b.events", id)
	if _, err := js.CreateStream(ctx, jetstream.StreamConfig{
		Name:     stream,
		Subjects: []string{prefix + ".>"},
		Storage:  jetstream.MemoryStorage,
	}); err != nil {
		t.Fatalf("create stream: %v", err)
	}
	t.Cleanup(func() {
		if err := js.DeleteStream(context.Background(), stream); err != nil {
			t.Errorf("delete stream: %v", err)
		}
	})

	sent := 0
	publish := func(subject string, data []byte, msgID string, partition string) {
		t.Helper()
		msg := nats.NewMsg(subject)
		msg.Data = data
		msg.Header.Set(nats.MsgIdHdr, msgID)
		if partition != "" {
			msg.Header.Set("Obs-Partition", partition)
			msg.Header.Set("Obs-Partitions", "64")
		}
		if _, err := js.PublishMsg(ctx, msg); err != nil {
			t.Fatalf("publish to %s: %v", subject, err)
		}
		sent++
	}

	hub := NewHub(slog.New(slog.NewTextHandler(io.Discard, nil)))
	cfg := NATSConfig{
		URL:          url,
		StreamName:   stream,
		ConsumerName: "websocket_relay_it",
		BatchSize:    10,
		MaxWait:      250 * time.Millisecond,
	}
	if err := hub.InitNATS(cfg); err != nil {
		t.Fatalf("InitNATS: %v", err)
	}
	t.Cleanup(hub.nc.Close)

	info, err := hub.consumer.Info(ctx)
	if err != nil {
		t.Fatalf("consumer info: %v", err)
	}
	if info.Config.FilterSubject != "" || len(info.Config.FilterSubjects) != 0 {
		t.Fatalf("relay consumer is filtered (%q, %v); it must receive every subject",
			info.Config.FilterSubject, info.Config.FilterSubjects)
	}

	runCtx, stop := context.WithCancel(ctx)
	defer stop()
	done := make(chan struct{})
	go func() {
		defer close(done)
		hub.Run(runCtx, cfg)
	}()
	t.Cleanup(func() {
		stop()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Error("Run did not return after its context was cancelled")
		}
	})

	client := &Client{hub: hub, send: make(chan []byte, 100)}
	hub.register <- client

	// Partitioned, live and legacy subjects. The first has an envelope type, the
	// second lacks it and relies on the subject.
	publish(prefix+".p07.test.begin", envelopeJSON(eventmodel.EventTypeTestBegin, testCaseData("test-p07")), "m-p07", "7")
	publish(prefix+".p12.test.begin", envelopeJSON("", testCaseData("test-p12")), "m-p12", "12")
	publish(prefix+".live.stdout", envelopeJSON(eventmodel.EventTypeStdOutput, `{"run_id":"run-1","message":"hello"}`), "m-stdout", "")
	publish(prefix+".live.heartbeat", envelopeJSON(eventmodel.EventTypeHeartbeat, `{"run_id":"run-1"}`), "m-heartbeat", "")
	publish(prefix+".test.end", envelopeJSON(eventmodel.EventTypeTestEnd, testCaseData("test-legacy")), "m-legacy-test-end", "")
	// Low priority: acknowledged by the relay, not sent to a client without filters.
	publish(prefix+".p05.step.begin", envelopeJSON(eventmodel.EventTypeStepBegin, stepBeginData), "m-step", "5")
	// Not an event envelope: terminated, so it must not be redelivered.
	publish(prefix+".p02.test.begin", []byte(`{not json`), "m-malformed", "2")

	// run.end is published to every partition. Two executions of one run
	// interleave, as they would on a busy stream.
	for p := 0; p < 64; p++ {
		subject := fmt.Sprintf("%s.p%02d.run.end", prefix, p)
		for _, exec := range []string{"exec-1", "exec-2"} {
			publish(subject, envelopeJSON(eventmodel.EventTypeRunEnd, runEndData("run-1", exec, fmt.Sprintf("p%02d", p))),
				fmt.Sprintf("run-1/%s/run.end/%d", exec, p), fmt.Sprintf("%d", p))
		}
	}
	// A run.end of the old scheme: one message per execution.
	publish(prefix+".run.end", envelopeJSON(eventmodel.EventTypeRunEnd, runEndData("run-2", "exec-9", "legacy")), "m-legacy-run-end", "")
	// The last message of the stream: once the client has it, everything before
	// it went through the hub.
	publish(prefix+".p01.test.end", envelopeJSON(eventmodel.EventTypeTestEnd, testCaseData("sentinel")), "m-sentinel", "1")

	var received []forwarded
	timeout := time.After(30 * time.Second)
	for sentinel := false; !sentinel; {
		select {
		case payload := <-client.send:
			f := decodeForwarded(t, payload)
			received = append(received, f)
			sentinel = f.Type == eventmodel.EventTypeTestEnd && f.field(t, "id") == "sentinel"
		case <-timeout:
			t.Fatalf("timed out waiting for the last message; received %d events: %v", len(received), typesOf(received))
		}
	}

	wantTypes := []eventmodel.EventType{
		eventmodel.EventTypeTestBegin, // p07, type from the envelope
		eventmodel.EventTypeTestBegin, // p12, type from the subject
		eventmodel.EventTypeStdOutput,
		eventmodel.EventTypeHeartbeat,
		eventmodel.EventTypeTestEnd, // legacy subject
		eventmodel.EventTypeRunEnd,  // run-1/exec-1, first of 64 markers
		eventmodel.EventTypeRunEnd,  // run-1/exec-2, first of 64 markers
		eventmodel.EventTypeRunEnd,  // run-2/exec-9, legacy
		eventmodel.EventTypeTestEnd, // last message
	}
	if len(received) != len(wantTypes) {
		t.Fatalf("client received %d events %v, want %d %v", len(received), typesOf(received), len(wantTypes), wantTypes)
	}
	for i, want := range wantTypes {
		if received[i].Type != want {
			t.Errorf("event %d type = %q, want %q (all: %v)", i, received[i].Type, want, typesOf(received))
		}
	}
	for i, wantID := range map[int]string{0: "test-p07", 1: "test-p12", 4: "test-legacy"} {
		if got := received[i].field(t, "id"); got != wantID {
			t.Errorf("event %d id = %v, want %s", i, got, wantID)
		}
	}
	for i, want := range map[int][2]string{5: {"run-1", "exec-1"}, 6: {"run-1", "exec-2"}, 7: {"run-2", "exec-9"}} {
		if got := [2]any{received[i].field(t, "run_id"), received[i].field(t, "execution_id")}; got != [2]any{want[0], want[1]} {
			t.Errorf("run.end event %d is for %v, want %v", i, got, want)
		}
	}
	for i, marker := range map[int]string{5: "p00", 6: "p00", 7: "legacy"} {
		if got := received[i].field(t, "marker"); got != marker {
			t.Errorf("run.end event %d marker = %v, want %s", i, got, marker)
		}
	}
	if got := hub.GetMetrics().DedupedRunEnds; got != 126 {
		t.Errorf("DedupedRunEnds = %d, want 126 (63 per execution)", got)
	}
	if got := hub.GetMetrics().DroppedBroadcasts; got != 0 {
		t.Errorf("DroppedBroadcasts = %d, want 0", got)
	}

	// The consumer has to be settled for every message, duplicates included, and
	// nothing may have been redelivered.
	deadline := time.Now().Add(15 * time.Second)
	for {
		info, err = hub.consumer.Info(ctx)
		if err != nil {
			t.Fatalf("consumer info: %v", err)
		}
		if info.NumPending == 0 && info.NumAckPending == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("consumer did not settle: pending=%d ack_pending=%d: messages were left unacknowledged",
				info.NumPending, info.NumAckPending)
		}
		time.Sleep(50 * time.Millisecond)
	}
	if info.NumRedelivered != 0 {
		t.Errorf("NumRedelivered = %d, want 0", info.NumRedelivered)
	}
	if info.Delivered.Consumer != uint64(sent) {
		t.Errorf("Delivered.Consumer = %d, want %d: a message was delivered more than once", info.Delivered.Consumer, sent)
	}
	if info.AckFloor.Consumer != uint64(sent) {
		t.Errorf("AckFloor.Consumer = %d, want %d: every message must be acknowledged or terminated", info.AckFloor.Consumer, sent)
	}
}

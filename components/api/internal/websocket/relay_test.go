package websocket

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	eventmodel "github.com/stanterprise/observer/internal/event"
)

const (
	testBeginData = `{"test_case":{"id":"test-1","run_id":"run-1","test_suite_id":"suite-1","name":"should login","status":"TEST_CASE_STATUS_RUNNING","start_time":"2026-05-11T00:31:11.964Z"}}`
	stepBeginData = `{"step":{"id":"step-1","run_id":"run-1","test_case_id":"test-1","title":"Open page","status":"STEP_STATUS_RUNNING","start_time":"2026-05-11T00:23:26.943Z"}}`
	runStartData  = `{"run_id":"run-1","name":"CI Run","total_tests":42,"start_time":"2026-05-11T00:31:11.964Z"}`
)

// fakeMsg is a jetstream.Msg that records how the relay settled it.
type fakeMsg struct {
	subject string
	data    []byte
	headers nats.Header

	ackErr  error
	termErr error

	mu    sync.Mutex
	acks  int
	naks  int
	terms int
}

var _ jetstream.Msg = (*fakeMsg)(nil)

func newFakeMsg(subject string, data []byte) *fakeMsg {
	return &fakeMsg{subject: subject, data: data, headers: nats.Header{}}
}

func (m *fakeMsg) Metadata() (*jetstream.MsgMetadata, error) { return &jetstream.MsgMetadata{}, nil }
func (m *fakeMsg) Data() []byte                              { return m.data }
func (m *fakeMsg) Headers() nats.Header                      { return m.headers }
func (m *fakeMsg) Subject() string                           { return m.subject }
func (m *fakeMsg) Reply() string                             { return "" }
func (m *fakeMsg) DoubleAck(context.Context) error           { return m.Ack() }
func (m *fakeMsg) NakWithDelay(time.Duration) error          { return m.Nak() }
func (m *fakeMsg) InProgress() error                         { return nil }
func (m *fakeMsg) TermWithReason(string) error               { return m.Term() }

func (m *fakeMsg) Ack() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.acks++
	return m.ackErr
}

func (m *fakeMsg) Nak() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.naks++
	return nil
}

func (m *fakeMsg) Term() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.terms++
	return m.termErr
}

func (m *fakeMsg) settled() (acks, naks, terms int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.acks, m.naks, m.terms
}

// assertAckedOnce fails unless every message was acknowledged exactly once and
// never negatively acknowledged or terminated.
func assertAckedOnce(t *testing.T, msgs []*fakeMsg) {
	t.Helper()
	for i, m := range msgs {
		if acks, naks, terms := m.settled(); acks != 1 || naks != 0 || terms != 0 {
			t.Errorf("message %d (%s): acks=%d naks=%d terms=%d, want exactly one ack", i, m.subject, acks, naks, terms)
		}
	}
}

// envelopeJSON builds an event envelope the way the publisher puts it on the
// wire. An empty typ leaves the type field out entirely.
func envelopeJSON(typ eventmodel.EventType, data string) []byte {
	if typ == "" {
		return []byte(`{"timestamp":"2025-01-01T12:00:00Z","data":` + data + `}`)
	}
	return []byte(fmt.Sprintf(`{"type":%q,"timestamp":"2025-01-01T12:00:00Z","data":%s}`, typ, data))
}

func runEndData(runID, executionID, marker string) string {
	return fmt.Sprintf(`{"run_id":%q,"execution_id":%q,"status":"passed","marker":%q}`, runID, executionID, marker)
}

func runEndMsg(subject, runID, executionID, marker string) *fakeMsg {
	return newFakeMsg(subject, envelopeJSON(eventmodel.EventTypeRunEnd, runEndData(runID, executionID, marker)))
}

// runEndMarkers returns the 64 per-partition run.end markers of one execution,
// in the order a relay could see them: starting at partition first and wrapping
// around. Each carries the headers JetStream messages have, and a marker field
// naming its partition so a test can tell which one was forwarded.
func runEndMarkers(runID, executionID string, first int) []*fakeMsg {
	msgs := make([]*fakeMsg, 0, 64)
	for i := 0; i < 64; i++ {
		p := (first + i) % 64
		m := runEndMsg(fmt.Sprintf("tests.events.v1.p%02d.run.end", p), runID, executionID, fmt.Sprintf("p%02d", p))
		m.headers.Set("Obs-Partition", fmt.Sprintf("%d", p))
		m.headers.Set("Obs-Partitions", "64")
		m.headers.Set("Nats-Msg-Id", fmt.Sprintf("%s/%s/run.end/%d", runID, executionID, p))
		msgs = append(msgs, m)
	}
	return msgs
}

// drainBroadcast removes and returns everything queued for the hub loop.
func drainBroadcast(h *Hub) [][]byte {
	var out [][]byte
	for {
		select {
		case p := <-h.broadcast:
			out = append(out, p)
		default:
			return out
		}
	}
}

// forwarded is a decoded broadcast payload.
type forwarded struct {
	Type eventmodel.EventType `json:"type"`
	Data json.RawMessage      `json:"data"`
}

func decodeForwarded(t *testing.T, payload []byte) forwarded {
	t.Helper()
	var f forwarded
	if err := json.Unmarshal(payload, &f); err != nil {
		t.Fatalf("broadcast payload is not an event envelope: %v\n%s", err, payload)
	}
	return f
}

// field returns one top-level field of the payload's data object.
func (f forwarded) field(t *testing.T, name string) any {
	t.Helper()
	var data map[string]any
	if err := json.Unmarshal(f.Data, &data); err != nil {
		t.Fatalf("data is not an object: %v\n%s", err, f.Data)
	}
	return data[name]
}

func decodeAll(t *testing.T, payloads [][]byte) []forwarded {
	t.Helper()
	out := make([]forwarded, 0, len(payloads))
	for _, p := range payloads {
		out = append(out, decodeForwarded(t, p))
	}
	return out
}

// syncBuffer is a bytes.Buffer that tolerates concurrent writers.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func newLoggedHub(level slog.Level) (*Hub, *syncBuffer) {
	logs := &syncBuffer{}
	logger := slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: level}))
	return NewHub(logger), logs
}

func TestRelayMessage_RunEndMarkers_ForwardedExactlyOnce(t *testing.T) {
	h := NewHub(nil)
	// Start in the middle so that "first received" differs from "lowest partition".
	msgs := runEndMarkers("run-1", "exec-1", 7)

	for _, m := range msgs {
		h.relayMessage(m)
	}

	out := decodeAll(t, drainBroadcast(h))
	if len(out) != 1 {
		t.Fatalf("forwarded %d run.end events, want exactly 1", len(out))
	}
	if out[0].Type != eventmodel.EventTypeRunEnd {
		t.Errorf("forwarded type = %q, want %q", out[0].Type, eventmodel.EventTypeRunEnd)
	}
	if got := out[0].field(t, "marker"); got != "p07" {
		t.Errorf("forwarded marker = %v, want p07 (the first one received)", got)
	}
	if got := out[0].field(t, "run_id"); got != "run-1" {
		t.Errorf("forwarded run_id = %v, want run-1", got)
	}
	if got := out[0].field(t, "execution_id"); got != "exec-1" {
		t.Errorf("forwarded execution_id = %v, want exec-1", got)
	}

	// Every marker, forwarded or not, must be settled so the consumer does not
	// redeliver the duplicates.
	assertAckedOnce(t, msgs)

	if got := h.GetMetrics().DedupedRunEnds; got != 63 {
		t.Errorf("DedupedRunEnds = %d, want 63", got)
	}
	if got := h.GetMetrics().DroppedBroadcasts; got != 0 {
		t.Errorf("DroppedBroadcasts = %d, want 0", got)
	}
	if got := h.runEnds.size(); got != 1 {
		t.Errorf("seen-set holds %d executions, want 1", got)
	}
}

func TestRelayMessage_RunEndMarkers_ForwardedOncePerExecution(t *testing.T) {
	h := NewHub(nil)
	executions := []string{"exec-1", "exec-2", "exec-3"}

	// Interleave the executions the way a busy stream does.
	perExec := make([][]*fakeMsg, len(executions))
	for i, exec := range executions {
		perExec[i] = runEndMarkers("run-1", exec, 0)
	}
	var all []*fakeMsg
	for p := 0; p < 64; p++ {
		for i := range executions {
			m := perExec[i][p]
			all = append(all, m)
			h.relayMessage(m)
		}
	}

	out := decodeAll(t, drainBroadcast(h))
	if len(out) != len(executions) {
		t.Fatalf("forwarded %d run.end events, want %d (one per execution)", len(out), len(executions))
	}
	for i, exec := range executions {
		if got := out[i].field(t, "execution_id"); got != exec {
			t.Errorf("forwarded[%d] execution_id = %v, want %s", i, got, exec)
		}
	}
	assertAckedOnce(t, all)
	if got, want := h.GetMetrics().DedupedRunEnds, int64(len(all)-len(executions)); got != want {
		t.Errorf("DedupedRunEnds = %d, want %d", got, want)
	}
}

func TestRelayMessage_RunEndKeySemantics(t *testing.T) {
	type key struct{ run, exec string }
	tests := []struct {
		name          string
		first, second key
		wantForwarded int
	}{
		{"same run and execution", key{"run-1", "exec-1"}, key{"run-1", "exec-1"}, 1},
		{"same run, different execution", key{"run-1", "exec-1"}, key{"run-1", "exec-2"}, 2},
		{"different run, same execution id", key{"run-1", "exec-1"}, key{"run-2", "exec-1"}, 2},
		{"empty execution id is keyed by run id only", key{"run-1", ""}, key{"run-1", ""}, 1},
		{"empty execution id differs from a reported one", key{"run-1", ""}, key{"run-1", "exec-1"}, 2},
		{"empty execution id of different runs", key{"run-1", ""}, key{"run-2", ""}, 2},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := NewHub(nil)
			var all []*fakeMsg
			for _, k := range []key{tt.first, tt.second} {
				msgs := runEndMarkers(k.run, k.exec, 0)
				all = append(all, msgs...)
				for _, m := range msgs {
					h.relayMessage(m)
				}
			}

			if got := len(drainBroadcast(h)); got != tt.wantForwarded {
				t.Errorf("forwarded %d run.end events, want %d", got, tt.wantForwarded)
			}
			assertAckedOnce(t, all)
		})
	}
}

// Markers whose payload uses camelCase names are keyed the same way.
func TestRelayMessage_RunEndMarkers_CamelCaseIdentifiers(t *testing.T) {
	h := NewHub(nil)
	var all []*fakeMsg
	for p := 0; p < 64; p++ {
		m := newFakeMsg(fmt.Sprintf("tests.events.v1.p%02d.run.end", p),
			envelopeJSON(eventmodel.EventTypeRunEnd, `{"runId":"run-1","executionId":"exec-1"}`))
		all = append(all, m)
		h.relayMessage(m)
	}

	if got := len(drainBroadcast(h)); got != 1 {
		t.Errorf("forwarded %d run.end events, want 1", got)
	}
	assertAckedOnce(t, all)
}

func TestRelayMessage_LegacyRunEnd_ForwardedOnce(t *testing.T) {
	h := NewHub(nil)
	const legacySubject = "tests.events.v1.run.end"

	first := runEndMsg(legacySubject, "run-1", "exec-1", "legacy")
	h.relayMessage(first)

	out := decodeAll(t, drainBroadcast(h))
	if len(out) != 1 {
		t.Fatalf("forwarded %d run.end events for one legacy message, want 1", len(out))
	}
	if out[0].Type != eventmodel.EventTypeRunEnd {
		t.Errorf("forwarded type = %q, want %q", out[0].Type, eventmodel.EventTypeRunEnd)
	}
	assertAckedOnce(t, []*fakeMsg{first})

	// A redelivery of the same legacy message is a duplicate.
	redelivered := runEndMsg(legacySubject, "run-1", "exec-1", "legacy")
	h.relayMessage(redelivered)
	if got := len(drainBroadcast(h)); got != 0 {
		t.Errorf("redelivered legacy run.end was forwarded again (%d events)", got)
	}
	assertAckedOnce(t, []*fakeMsg{redelivered})

	// A legacy run.end of another execution still gets through.
	other := runEndMsg(legacySubject, "run-1", "exec-2", "legacy")
	h.relayMessage(other)
	if got := len(drainBroadcast(h)); got != 1 {
		t.Errorf("legacy run.end of another execution forwarded %d times, want 1", got)
	}
	assertAckedOnce(t, []*fakeMsg{other})
}

// During migration both schemes can carry the same execution.
func TestRelayMessage_LegacyAndPartitionedRunEndOfSameExecution(t *testing.T) {
	h := NewHub(nil)
	legacy := runEndMsg("tests.events.v1.run.end", "run-1", "exec-1", "legacy")
	h.relayMessage(legacy)
	for _, m := range runEndMarkers("run-1", "exec-1", 0) {
		h.relayMessage(m)
	}

	if got := len(drainBroadcast(h)); got != 1 {
		t.Errorf("forwarded %d run.end events, want 1", got)
	}
}

// A run.end without a run id cannot be keyed and is never swallowed.
func TestRelayMessage_RunEndWithoutRunID_IsNeverDeduplicated(t *testing.T) {
	payloads := map[string][]byte{
		"empty object":    envelopeJSON(eventmodel.EventTypeRunEnd, `{}`),
		"null data":       envelopeJSON(eventmodel.EventTypeRunEnd, `null`),
		"missing data":    []byte(`{"type":"run.end","timestamp":"2025-01-01T12:00:00Z"}`),
		"empty run id":    envelopeJSON(eventmodel.EventTypeRunEnd, `{"run_id":"","execution_id":"exec-1"}`),
		"non-object data": envelopeJSON(eventmodel.EventTypeRunEnd, `"done"`),
		"wrong id type":   envelopeJSON(eventmodel.EventTypeRunEnd, `{"run_id":42}`),
	}

	for name, payload := range payloads {
		t.Run(name, func(t *testing.T) {
			h := NewHub(nil)
			var all []*fakeMsg
			for i := 0; i < 3; i++ {
				m := newFakeMsg(fmt.Sprintf("tests.events.v1.p%02d.run.end", i), payload)
				all = append(all, m)
				h.relayMessage(m)
			}

			if got := len(drainBroadcast(h)); got != 3 {
				t.Errorf("forwarded %d events, want 3 (no run id, nothing to dedupe on)", got)
			}
			if got := h.GetMetrics().DedupedRunEnds; got != 0 {
				t.Errorf("DedupedRunEnds = %d, want 0", got)
			}
			assertAckedOnce(t, all)
		})
	}
}

// The envelope's type decides what a message is, so a run.end subject carrying
// another type is not a run.end marker.
func TestRelayMessage_EnvelopeTypeDecidesDedupe(t *testing.T) {
	t.Run("run.end subject with another envelope type is not deduplicated", func(t *testing.T) {
		h := NewHub(nil)
		var all []*fakeMsg
		for p := 0; p < 3; p++ {
			m := newFakeMsg(fmt.Sprintf("tests.events.v1.p%02d.run.end", p),
				envelopeJSON(eventmodel.EventTypeHeartbeat, runEndData("run-1", "exec-1", "x")))
			all = append(all, m)
			h.relayMessage(m)
		}

		out := decodeAll(t, drainBroadcast(h))
		if len(out) != 3 {
			t.Fatalf("forwarded %d events, want 3", len(out))
		}
		for i, f := range out {
			if f.Type != eventmodel.EventTypeHeartbeat {
				t.Errorf("forwarded[%d] type = %q, want %q", i, f.Type, eventmodel.EventTypeHeartbeat)
			}
		}
		assertAckedOnce(t, all)
	})

	t.Run("run.end envelope on another subject is deduplicated", func(t *testing.T) {
		h := NewHub(nil)
		var all []*fakeMsg
		for p := 0; p < 3; p++ {
			m := newFakeMsg(fmt.Sprintf("tests.events.v1.p%02d.test.end", p),
				envelopeJSON(eventmodel.EventTypeRunEnd, runEndData("run-1", "exec-1", "x")))
			all = append(all, m)
			h.relayMessage(m)
		}

		if got := len(drainBroadcast(h)); got != 1 {
			t.Errorf("forwarded %d events, want 1", got)
		}
		assertAckedOnce(t, all)
	})

	t.Run("typeless envelope on a run.end subject is a run.end", func(t *testing.T) {
		h := NewHub(nil)
		var all []*fakeMsg
		for p := 0; p < 64; p++ {
			m := newFakeMsg(fmt.Sprintf("tests.events.v1.p%02d.run.end", p),
				envelopeJSON("", runEndData("run-1", "exec-1", "x")))
			all = append(all, m)
			h.relayMessage(m)
		}

		out := decodeAll(t, drainBroadcast(h))
		if len(out) != 1 {
			t.Fatalf("forwarded %d events, want 1", len(out))
		}
		if out[0].Type != eventmodel.EventTypeRunEnd {
			t.Errorf("forwarded type = %q, want %q", out[0].Type, eventmodel.EventTypeRunEnd)
		}
		assertAckedOnce(t, all)
	})
}

func TestRelayMessage_ExpiredRunEndIsForwardedAgain(t *testing.T) {
	const ttl = 10 * time.Minute
	clock := newFakeClock()
	h := NewHub(nil)
	h.runEnds = newRunEndDeduper(ttl, 100, clock.Now)

	relay := func(marker string) int {
		h.relayMessage(runEndMsg("tests.events.v1.p00.run.end", "run-1", "exec-1", marker))
		return len(drainBroadcast(h))
	}

	if got := relay("first"); got != 1 {
		t.Fatalf("first run.end forwarded %d times, want 1", got)
	}
	clock.Advance(ttl - time.Second)
	if got := relay("dup"); got != 0 {
		t.Fatalf("run.end within the TTL forwarded %d times, want 0", got)
	}
	clock.Advance(time.Second)
	if got := relay("after-ttl"); got != 1 {
		t.Fatalf("run.end after the TTL expired forwarded %d times, want 1", got)
	}
}

func TestRelayMessage_RunEndCapacityEviction(t *testing.T) {
	clock := newFakeClock()
	h := NewHub(nil)
	h.runEnds = newRunEndDeduper(time.Hour, 2, clock.Now)

	relay := func(exec string) int {
		h.relayMessage(runEndMsg("tests.events.v1.p00.run.end", "run-1", exec, exec))
		return len(drainBroadcast(h))
	}

	for _, exec := range []string{"exec-1", "exec-2", "exec-3"} {
		if got := relay(exec); got != 1 {
			t.Fatalf("run.end of %s forwarded %d times, want 1", exec, got)
		}
		clock.Advance(time.Second)
	}
	if got := h.runEnds.size(); got != 2 {
		t.Fatalf("seen-set holds %d executions, want the cap of 2", got)
	}
	if got := relay("exec-1"); got != 1 {
		t.Errorf("run.end of the evicted exec-1 forwarded %d times, want 1", got)
	}
	if got := relay("exec-3"); got != 0 {
		t.Errorf("run.end of the remembered exec-3 forwarded %d times, want 0", got)
	}
}

func TestRelayMessage_ResolvesTypeFromSubjectWhenEnvelopeHasNone(t *testing.T) {
	tests := []struct {
		name    string
		subject string
		data    string
		want    eventmodel.EventType
	}{
		{"legacy suite.begin", "tests.events.v1.suite.begin", `{"suite":{"id":"suite-1"}}`, eventmodel.EventTypeSuiteBegin},
		{"legacy test.begin", "tests.events.v1.test.begin", testBeginData, eventmodel.EventTypeTestBegin},
		{"partitioned test.begin", "tests.events.v1.p03.test.begin", testBeginData, eventmodel.EventTypeTestBegin},
		{"partitioned step.begin", "tests.events.v1.p41.step.begin", stepBeginData, eventmodel.EventTypeStepBegin},
		{"partitioned run.start", "tests.events.v1.p00.run.start", runStartData, eventmodel.EventTypeRunStart},
		{"partitioned suite.end", "tests.events.v1.p63.suite.end", `{"suite":{"id":"suite-1"}}`, eventmodel.EventTypeSuiteEnd},
		{"live stdout", "tests.events.v1.live.stdout", `{"run_id":"run-1","message":"hello"}`, eventmodel.EventTypeStdOutput},
		{"live stderr", "tests.events.v1.live.stderr", `{"run_id":"run-1","message":"oops"}`, eventmodel.EventTypeStdError},
		{"live heartbeat", "tests.events.v1.live.heartbeat", `{"run_id":"run-1"}`, eventmodel.EventTypeHeartbeat},
		{"custom prefix, partitioned", "a.b.c.d.p10.suite.end", `{"suite":{"id":"suite-1"}}`, eventmodel.EventTypeSuiteEnd},
		{"custom prefix, live", "obs.live.heartbeat", `{"run_id":"run-1"}`, eventmodel.EventTypeHeartbeat},
		{"type unknown to the relay", "tests.events.v1.live.run.finalized", `{"run_id":"run-1"}`, "run.finalized"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := NewHub(nil)

			typeless := newFakeMsg(tt.subject, envelopeJSON("", tt.data))
			h.relayMessage(typeless)
			fromSubject := drainBroadcast(h)

			typed := newFakeMsg(tt.subject, envelopeJSON(tt.want, tt.data))
			h.relayMessage(typed)
			fromEnvelope := drainBroadcast(h)

			if len(fromSubject) != 1 || len(fromEnvelope) != 1 {
				t.Fatalf("forwarded %d typeless and %d typed events, want 1 each", len(fromSubject), len(fromEnvelope))
			}
			if got := decodeForwarded(t, fromSubject[0]).Type; got != tt.want {
				t.Errorf("type resolved from subject %q = %q, want %q", tt.subject, got, tt.want)
			}
			if !bytes.Equal(fromSubject[0], fromEnvelope[0]) {
				t.Errorf("typeless and typed envelopes were relayed differently:\n typeless: %s\n typed:    %s", fromSubject[0], fromEnvelope[0])
			}
			assertAckedOnce(t, []*fakeMsg{typeless, typed})
		})
	}
}

// The envelope's own type wins over what the subject says.
func TestRelayMessage_EnvelopeTypeIsAuthoritative(t *testing.T) {
	h := NewHub(nil)
	m := newFakeMsg("tests.events.v1.p00.test.begin", envelopeJSON(eventmodel.EventTypeSuiteBegin, `{"suite":{"id":"suite-1"}}`))
	h.relayMessage(m)

	out := decodeAll(t, drainBroadcast(h))
	if len(out) != 1 {
		t.Fatalf("forwarded %d events, want 1", len(out))
	}
	if out[0].Type != eventmodel.EventTypeSuiteBegin {
		t.Errorf("type = %q, want %q (the envelope's)", out[0].Type, eventmodel.EventTypeSuiteBegin)
	}
	assertAckedOnce(t, []*fakeMsg{m})
}

// Dead-letter records share the stream but are no events. They were relayed
// with an empty type before and still are.
func TestRelayMessage_DeadLetterRecordKeepsEmptyType(t *testing.T) {
	h := NewHub(nil)
	m := newFakeMsg("tests.events.v1.dlq", []byte(`{"subject":"tests.events.v1.p03.test.begin","error":"boom","attempts":3}`))
	h.relayMessage(m)

	out := decodeAll(t, drainBroadcast(h))
	if len(out) != 1 {
		t.Fatalf("forwarded %d events, want 1", len(out))
	}
	if out[0].Type != "" {
		t.Errorf("type = %q, want empty: the dlq subject names no event", out[0].Type)
	}
	assertAckedOnce(t, []*fakeMsg{m})
}

// When the payload cannot be normalized the raw message is relayed. A type that
// only the subject knows must not be lost on that path.
func TestRelayMessage_RawFallbackCarriesResolvedType(t *testing.T) {
	const subject = "tests.events.v1.p03.test.begin"
	// A test.begin whose data is not an object cannot be normalized.
	const badData = `"oops"`

	t.Run("typed envelope is relayed byte for byte", func(t *testing.T) {
		h := NewHub(nil)
		raw := envelopeJSON(eventmodel.EventTypeTestBegin, badData)
		m := newFakeMsg(subject, raw)
		h.relayMessage(m)

		out := drainBroadcast(h)
		if len(out) != 1 {
			t.Fatalf("forwarded %d events, want 1", len(out))
		}
		if !bytes.Equal(out[0], raw) {
			t.Errorf("raw fallback altered the payload:\n got:  %s\n want: %s", out[0], raw)
		}
		assertAckedOnce(t, []*fakeMsg{m})
	})

	t.Run("typeless envelope gets the type from the subject", func(t *testing.T) {
		h := NewHub(nil)
		m := newFakeMsg(subject, envelopeJSON("", badData))
		h.relayMessage(m)

		out := decodeAll(t, drainBroadcast(h))
		if len(out) != 1 {
			t.Fatalf("forwarded %d events, want 1", len(out))
		}
		if out[0].Type != eventmodel.EventTypeTestBegin {
			t.Errorf("type = %q, want %q", out[0].Type, eventmodel.EventTypeTestBegin)
		}
		if string(out[0].Data) != badData {
			t.Errorf("data = %s, want %s", out[0].Data, badData)
		}
		assertAckedOnce(t, []*fakeMsg{m})
	})
}

func TestRelayMessage_MalformedEnvelopeIsTerminatedNotRedelivered(t *testing.T) {
	payloads := map[string][]byte{
		"not json":        []byte(`{not json`),
		"truncated":       []byte(`{"type":"test.begin","data":`),
		"empty":           {},
		"json array":      []byte(`[1,2,3]`),
		"json string":     []byte(`"hello"`),
		"wrong data type": []byte(`{"type":5}`),
	}

	for name, payload := range payloads {
		t.Run(name, func(t *testing.T) {
			h := NewHub(nil)
			m := newFakeMsg("tests.events.v1.p03.test.begin", payload)
			h.relayMessage(m)

			acks, naks, terms := m.settled()
			if acks != 0 || naks != 0 || terms != 1 {
				t.Errorf("acks=%d naks=%d terms=%d, want the message terminated once: a malformed payload never gets better", acks, naks, terms)
			}
			if got := len(drainBroadcast(h)); got != 0 {
				t.Errorf("forwarded %d events for a malformed payload, want 0", got)
			}
		})
	}
}

// A full broadcast queue drops the event, as before, and the message is still
// settled. A dropped run.end must not make its siblings look like duplicates.
func TestRelayMessage_BroadcastFull(t *testing.T) {
	fill := func(h *Hub) {
		for len(h.broadcast) < cap(h.broadcast) {
			h.broadcast <- []byte(`{"type":"filler"}`)
		}
	}

	t.Run("dropped run.end releases its claim", func(t *testing.T) {
		h := NewHub(nil)
		markers := runEndMarkers("run-1", "exec-1", 0)
		fill(h)

		h.relayMessage(markers[0])
		if got := h.GetMetrics().DroppedBroadcasts; got != 1 {
			t.Fatalf("DroppedBroadcasts = %d, want 1", got)
		}
		if got := h.runEnds.size(); got != 0 {
			t.Fatalf("seen-set holds %d executions after the drop, want 0", got)
		}

		drainBroadcast(h)
		h.relayMessage(markers[1])
		out := decodeAll(t, drainBroadcast(h))
		if len(out) != 1 || out[0].Type != eventmodel.EventTypeRunEnd {
			t.Fatalf("next marker forwarded %d events, want the run.end that was dropped before", len(out))
		}
		if got := out[0].field(t, "marker"); got != "p01" {
			t.Errorf("forwarded marker = %v, want p01", got)
		}

		// With the run.end forwarded, the remaining markers are duplicates again.
		for _, m := range markers[2:] {
			h.relayMessage(m)
		}
		if got := len(drainBroadcast(h)); got != 0 {
			t.Errorf("remaining markers forwarded %d events, want 0", got)
		}
		assertAckedOnce(t, markers)
	})

	t.Run("dropped event is acknowledged", func(t *testing.T) {
		h := NewHub(nil)
		fill(h)
		m := newFakeMsg("tests.events.v1.live.heartbeat", envelopeJSON(eventmodel.EventTypeHeartbeat, `{"run_id":"run-1"}`))
		h.relayMessage(m)

		if got := h.GetMetrics().DroppedBroadcasts; got != 1 {
			t.Errorf("DroppedBroadcasts = %d, want 1", got)
		}
		assertAckedOnce(t, []*fakeMsg{m})
	})

	t.Run("warns on every 50th drop", func(t *testing.T) {
		h, logs := newLoggedHub(slog.LevelWarn)
		fill(h)
		for i := 0; i < 100; i++ {
			h.relayMessage(newFakeMsg("tests.events.v1.live.heartbeat", envelopeJSON(eventmodel.EventTypeHeartbeat, `{"run_id":"run-1"}`)))
		}

		if got := h.GetMetrics().DroppedBroadcasts; got != 100 {
			t.Errorf("DroppedBroadcasts = %d, want 100", got)
		}
		if got := strings.Count(logs.String(), "broadcast channel full, dropping event"); got != 2 {
			t.Errorf("logged %d drop warnings for 100 drops, want 2 (every 50th)\n%s", got, logs.String())
		}
	})
}

func TestRelayMessage_AckAndTermFailuresAreLoggedNotFatal(t *testing.T) {
	h, logs := newLoggedHub(slog.LevelWarn)

	acked := newFakeMsg("tests.events.v1.live.heartbeat", envelopeJSON(eventmodel.EventTypeHeartbeat, `{"run_id":"run-1"}`))
	acked.ackErr = errors.New("connection closed")
	h.relayMessage(acked)
	if got := len(drainBroadcast(h)); got != 1 {
		t.Errorf("event whose ack failed was forwarded %d times, want 1", got)
	}

	malformed := newFakeMsg("tests.events.v1.live.heartbeat", []byte(`{`))
	malformed.termErr = errors.New("connection closed")
	h.relayMessage(malformed)

	for _, want := range []string{"acknowledge message failed", "terminate message failed"} {
		if !strings.Contains(logs.String(), want) {
			t.Errorf("log does not contain %q:\n%s", want, logs.String())
		}
	}
}

func TestRelayMessage_Logging(t *testing.T) {
	t.Run("duplicate markers are logged at debug", func(t *testing.T) {
		h, logs := newLoggedHub(slog.LevelDebug)
		for _, m := range runEndMarkers("run-1", "exec-1", 0) {
			h.relayMessage(m)
		}

		var dupLines []string
		for _, line := range strings.Split(logs.String(), "\n") {
			if strings.Contains(line, `msg="duplicate run.end marker skipped"`) {
				dupLines = append(dupLines, line)
			}
		}
		if len(dupLines) != 63 {
			t.Fatalf("logged %d duplicate markers, want 63", len(dupLines))
		}
		for _, line := range dupLines {
			for _, want := range []string{"level=DEBUG", "run_id=run-1", "execution_id=exec-1"} {
				if !strings.Contains(line, want) {
					t.Errorf("duplicate log line lacks %q: %s", want, line)
				}
			}
		}
	})

	t.Run("the hot path logs nothing at info", func(t *testing.T) {
		h, logs := newLoggedHub(slog.LevelInfo)
		for i := 0; i < 50; i++ {
			h.relayMessage(newFakeMsg("tests.events.v1.p05.step.begin", envelopeJSON(eventmodel.EventTypeStepBegin, stepBeginData)))
			h.relayMessage(newFakeMsg("tests.events.v1.p05.test.begin", envelopeJSON("", testBeginData)))
			h.relayMessage(newFakeMsg("tests.events.v1.live.stdout", envelopeJSON(eventmodel.EventTypeStdOutput, `{"run_id":"run-1","message":"x"}`)))
			drainBroadcast(h)
		}
		for _, m := range runEndMarkers("run-1", "exec-1", 0) {
			h.relayMessage(m)
		}

		if got := logs.String(); got != "" {
			t.Errorf("relaying valid events logged at info or above:\n%s", got)
		}
	})

	t.Run("metrics report deduplicated markers", func(t *testing.T) {
		h, logs := newLoggedHub(slog.LevelInfo)
		for _, m := range runEndMarkers("run-1", "exec-1", 0) {
			h.relayMessage(m)
		}
		h.LogMetrics()

		if !strings.Contains(logs.String(), "deduped_run_ends=63") {
			t.Errorf("LogMetrics does not report deduped_run_ends=63:\n%s", logs.String())
		}
	})
}

// The relay loop is the only caller in production, but the relay must not
// depend on that: racing callers still forward each execution once.
func TestRelayMessage_ConcurrentMarkersForwardedOncePerExecution(t *testing.T) {
	const executions = 8
	h := NewHub(nil)

	var all []*fakeMsg
	for e := 0; e < executions; e++ {
		all = append(all, runEndMarkers("run-1", fmt.Sprintf("exec-%d", e), e)...)
	}

	var wg sync.WaitGroup
	start := make(chan struct{})
	for _, m := range all {
		wg.Add(1)
		go func(m *fakeMsg) {
			defer wg.Done()
			<-start
			h.relayMessage(m)
		}(m)
	}
	close(start)
	wg.Wait()

	out := decodeAll(t, drainBroadcast(h))
	if len(out) != executions {
		t.Fatalf("forwarded %d run.end events, want %d", len(out), executions)
	}
	seen := make(map[any]bool)
	for _, f := range out {
		exec := f.field(t, "execution_id")
		if seen[exec] {
			t.Errorf("execution %v forwarded more than once", exec)
		}
		seen[exec] = true
	}
	assertAckedOnce(t, all)
	if got, want := h.GetMetrics().DedupedRunEnds, int64(len(all)-executions); got != want {
		t.Errorf("DedupedRunEnds = %d, want %d", got, want)
	}
}

func TestRelayConsumerConfig_IsUnfiltered(t *testing.T) {
	cfg := relayConsumerConfig("websocket")

	if cfg.FilterSubject != "" {
		t.Errorf("FilterSubject = %q: the relay must receive every subject of the stream", cfg.FilterSubject)
	}
	if len(cfg.FilterSubjects) != 0 {
		t.Errorf("FilterSubjects = %v: the relay must receive every subject of the stream", cfg.FilterSubjects)
	}
	if cfg.Durable != "websocket" {
		t.Errorf("Durable = %q, want websocket", cfg.Durable)
	}
	if cfg.AckPolicy != jetstream.AckExplicitPolicy {
		t.Errorf("AckPolicy = %v, want explicit", cfg.AckPolicy)
	}
	if cfg.DeliverPolicy != jetstream.DeliverAllPolicy {
		t.Errorf("DeliverPolicy = %v, want all", cfg.DeliverPolicy)
	}
	if cfg.MaxDeliver != 3 {
		t.Errorf("MaxDeliver = %d, want 3", cfg.MaxDeliver)
	}
	if cfg.AckWait != 10*time.Second {
		t.Errorf("AckWait = %v, want 10s", cfg.AckWait)
	}
}

// fakeConsumer serves canned batches and then reports an idle stream, the way a
// pull consumer with no pending messages does.
type fakeConsumer struct {
	jetstream.Consumer // every method but Fetch is unused

	gate chan struct{} // when set, Fetch blocks until it is closed
	idle time.Duration // how long an empty Fetch waits before timing out

	mu      sync.Mutex
	batches [][]*fakeMsg
	fetches int
}

func (c *fakeConsumer) Fetch(_ int, _ ...jetstream.FetchOpt) (jetstream.MessageBatch, error) {
	if c.gate != nil {
		<-c.gate
	}

	c.mu.Lock()
	c.fetches++
	if len(c.batches) == 0 {
		c.mu.Unlock()
		time.Sleep(c.idle)
		return nil, nats.ErrTimeout
	}
	msgs := c.batches[0]
	c.batches = c.batches[1:]
	c.mu.Unlock()

	ch := make(chan jetstream.Msg, len(msgs))
	for _, m := range msgs {
		ch <- m
	}
	close(ch)
	return &fakeBatch{msgs: ch}, nil
}

func (c *fakeConsumer) fetchCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.fetches
}

type fakeBatch struct{ msgs chan jetstream.Msg }

func (b *fakeBatch) Messages() <-chan jetstream.Msg { return b.msgs }
func (b *fakeBatch) Error() error                   { return nil }

func chunk(msgs []*fakeMsg, size int) [][]*fakeMsg {
	var out [][]*fakeMsg
	for len(msgs) > size {
		out = append(out, msgs[:size])
		msgs = msgs[size:]
	}
	return append(out, msgs)
}

func waitFor(t *testing.T, timeout time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out after %v waiting for %s", timeout, what)
		}
		time.Sleep(time.Millisecond)
	}
}

// goroutinesIn counts the goroutines whose stack mentions needle.
func goroutinesIn(needle string) int {
	buf := make([]byte, 1<<16)
	for {
		n := runtime.Stack(buf, true)
		if n < len(buf) {
			buf = buf[:n]
			break
		}
		buf = make([]byte, 2*len(buf))
	}
	count := 0
	for _, g := range strings.Split(string(buf), "\n\n") {
		if strings.Contains(g, needle) {
			count++
		}
	}
	return count
}

// The whole path: stream messages of all three subject schemes go through the
// consume loop and the hub to a client.
func TestHub_Run_RelaysPartitionedStreamEndToEnd(t *testing.T) {
	h := NewHub(nil)

	var all []*fakeMsg
	add := func(m ...*fakeMsg) { all = append(all, m...) }

	// Typeless envelope on a partitioned subject: the type comes from the subject.
	add(newFakeMsg("tests.events.v1.p03.test.begin", envelopeJSON("", testBeginData)))
	add(runEndMarkers("run-1", "exec-1", 7)...)
	add(newFakeMsg("tests.events.v1.live.stdout", envelopeJSON(eventmodel.EventTypeStdOutput, `{"run_id":"run-1","message":"hello"}`)))
	// Step events are low priority: a client without filters does not get them.
	add(newFakeMsg("tests.events.v1.p00.step.begin", envelopeJSON(eventmodel.EventTypeStepBegin, stepBeginData)))
	// A legacy run.end of another run, published on the old subject.
	add(runEndMsg("tests.events.v1.run.end", "run-2", "exec-9", "legacy"))
	// The sentinel is the last message: once the client has it, everything before
	// it has been through the hub.
	add(newFakeMsg("tests.events.v1.p01.test.end", envelopeJSON(eventmodel.EventTypeTestEnd,
		`{"test_case":{"id":"sentinel","run_id":"run-1","status":"TEST_CASE_STATUS_PASSED"}}`)))

	gate := make(chan struct{})
	h.consumer = &fakeConsumer{gate: gate, idle: time.Millisecond, batches: chunk(all, 10)}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.Run(ctx, NATSConfig{BatchSize: 10, MaxWait: time.Millisecond})
	}()

	client := &Client{hub: h, send: make(chan []byte, 100)}
	h.register <- client
	close(gate) // the client is registered; let the stream flow

	var received []forwarded
	deadline := time.After(5 * time.Second)
	for sentinel := false; !sentinel; {
		select {
		case payload := <-client.send:
			f := decodeForwarded(t, payload)
			received = append(received, f)
			sentinel = f.Type == eventmodel.EventTypeTestEnd && f.field(t, "id") == "sentinel"
		case <-deadline:
			t.Fatalf("timed out waiting for the sentinel; received %d events", len(received))
		}
	}

	wantTypes := []eventmodel.EventType{
		eventmodel.EventTypeTestBegin, // typeless envelope on a partitioned subject
		eventmodel.EventTypeRunEnd,    // run-1/exec-1: first of 64 markers
		eventmodel.EventTypeStdOutput, // live subject
		eventmodel.EventTypeRunEnd,    // run-2/exec-9: legacy subject
		eventmodel.EventTypeTestEnd,   // sentinel
	}
	if len(received) != len(wantTypes) {
		t.Fatalf("client received %d events, want %d: %v", len(received), len(wantTypes), typesOf(received))
	}
	for i, want := range wantTypes {
		if received[i].Type != want {
			t.Errorf("event %d type = %q, want %q (all: %v)", i, received[i].Type, want, typesOf(received))
		}
	}
	if got := received[1].field(t, "marker"); got != "p07" {
		t.Errorf("forwarded run.end marker = %v, want p07 (the first one received)", got)
	}
	if got := received[1].field(t, "run_id"); got != "run-1" {
		t.Errorf("first run.end run_id = %v, want run-1", got)
	}
	if got := received[3].field(t, "run_id"); got != "run-2" {
		t.Errorf("second run.end run_id = %v, want run-2", got)
	}
	if got := received[0].field(t, "runId"); got != "run-1" {
		t.Errorf("test.begin was not normalized: runId = %v, want run-1", got)
	}

	waitFor(t, 5*time.Second, "every message to be acknowledged", func() bool {
		for _, m := range all {
			if acks, _, _ := m.settled(); acks == 0 {
				return false
			}
		}
		return true
	})
	assertAckedOnce(t, all)
	if got := h.GetMetrics().DedupedRunEnds; got != 63 {
		t.Errorf("DedupedRunEnds = %d, want 63", got)
	}

	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after its context was cancelled")
	}
}

func typesOf(events []forwarded) []eventmodel.EventType {
	out := make([]eventmodel.EventType, len(events))
	for i, e := range events {
		out[i] = e.Type
	}
	return out
}

// Shutting the hub down must stop the relay loop, and the run.end seen-set must
// not leave anything running behind it.
func TestHub_Run_ShutdownLeavesNoRelayGoroutines(t *testing.T) {
	before := runtime.NumGoroutine()

	for i := 0; i < 20; i++ {
		h := NewHub(nil)
		msgs := runEndMarkers("run-1", fmt.Sprintf("exec-%d", i), 0)
		fc := &fakeConsumer{idle: time.Millisecond, batches: chunk(msgs, 10)}
		h.consumer = fc

		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			defer close(done)
			h.Run(ctx, NATSConfig{BatchSize: 10, MaxWait: time.Millisecond})
		}()

		waitFor(t, 5*time.Second, "the batches to be relayed", func() bool {
			return fc.fetchCount() > len(msgs)/10+1
		})
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("Run did not return after its context was cancelled")
		}
		assertAckedOnce(t, msgs)
	}

	waitFor(t, 5*time.Second, "the relay loops to exit", func() bool {
		return goroutinesIn("(*Hub).consumeNATSEvents") == 0
	})
	if n := goroutinesIn("(*runEndDeduper)"); n != 0 {
		t.Errorf("%d goroutines are running in the run.end deduper, want none", n)
	}
	waitFor(t, 5*time.Second, "the goroutine count to return to its starting level", func() bool {
		return runtime.NumGoroutine() <= before
	})
}

func TestConsumeNATSEvents_StopsOnContextCancel(t *testing.T) {
	h := NewHub(nil)
	h.consumer = &fakeConsumer{idle: time.Millisecond}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.consumeNATSEvents(ctx, NATSConfig{BatchSize: 10, MaxWait: time.Millisecond})
	}()

	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("consumeNATSEvents did not return after its context was cancelled")
	}
}

// Creating and using seen-sets must not start goroutines.
func TestRunEndDeduper_StartsNoGoroutines(t *testing.T) {
	before := runtime.NumGoroutine()
	for i := 0; i < 100; i++ {
		d := newRunEndDeduper(time.Minute, 10, nil)
		d.claim(execKey(i))
		d.claim(execKey(i))
		d.release(execKey(i))
	}
	if after := runtime.NumGoroutine(); after > before {
		t.Errorf("goroutines grew from %d to %d", before, after)
	}
}

func BenchmarkRelayMessage_StepEvent(b *testing.B) {
	h := NewHub(nil)
	m := newFakeMsg("tests.events.v1.p05.step.begin", envelopeJSON(eventmodel.EventTypeStepBegin, stepBeginData))

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		h.relayMessage(m)
		<-h.broadcast
	}
}

func BenchmarkRelayMessage_TestEventTypeFromSubject(b *testing.B) {
	h := NewHub(nil)
	m := newFakeMsg("tests.events.v1.p05.test.begin", envelopeJSON("", testBeginData))

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		h.relayMessage(m)
		<-h.broadcast
	}
}

func BenchmarkRelayMessage_DuplicateRunEndMarker(b *testing.B) {
	h := NewHub(nil)
	h.relayMessage(runEndMsg("tests.events.v1.p00.run.end", "run-1", "exec-1", "p00"))
	<-h.broadcast
	dup := runEndMsg("tests.events.v1.p01.run.end", "run-1", "exec-1", "p01")

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		h.relayMessage(dup)
	}
}

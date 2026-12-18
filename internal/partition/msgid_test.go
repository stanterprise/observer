package partition_test

import (
	"fmt"
	"regexp"
	"strings"
	"testing"

	"github.com/nats-io/nats.go/jetstream"
	"github.com/stanterprise/observer/internal/partition"
	"github.com/stanterprise/proto-go/testsystem/v1/common"
	"github.com/stanterprise/proto-go/testsystem/v1/entities"
	"github.com/stanterprise/proto-go/testsystem/v1/events"
	"google.golang.org/protobuf/proto"
)

var hex32 = regexp.MustCompile(`^[0-9a-f]{32}$`)

func TestHeaderNamesMatchJetStream(t *testing.T) {
	if partition.HeaderMsgID != jetstream.MsgIDHeader {
		t.Errorf("HeaderMsgID = %q, jetstream.MsgIDHeader = %q", partition.HeaderMsgID, jetstream.MsgIDHeader)
	}
}

func mustID(t testing.TB, eventType string, msg proto.Message) string {
	t.Helper()
	id, ok := partition.MessageID(eventType, msg)
	if !ok {
		t.Fatalf("MessageID(%s) reported no id", eventType)
	}
	return id
}

func TestMessageIDIsDeterministic(t *testing.T) {
	for _, fx := range keyedFixtures {
		t.Run(fx.typ, func(t *testing.T) {
			a := mustID(t, fx.typ, fx.build("run-1", "test-1"))
			if !hex32.MatchString(a) {
				t.Errorf("id %q is not 32 lowercase hex characters", a)
			}
			// A separately built, equal message and a clone get the same id.
			if b := mustID(t, fx.typ, fx.build("run-1", "test-1")); a != b {
				t.Errorf("equal messages got ids %q and %q", a, b)
			}
			if c := mustID(t, fx.typ, proto.Clone(fx.build("run-1", "test-1"))); a != c {
				t.Errorf("a clone got id %q, want %q", c, a)
			}
		})
	}
}

// Map fields are written in random order unless the encoding is deterministic.
func TestMessageIDIgnoresMapOrder(t *testing.T) {
	newMsg := func() proto.Message {
		tc := richTestCase("run-1", "test-1")
		for i := 0; i < 40; i++ {
			tc.Metadata[fmt.Sprintf("key-%02d", i)] = fmt.Sprintf("value-%d", i)
		}
		return &events.TestEndEventRequest{TestCase: tc}
	}
	want := mustID(t, partition.TypeTestEnd, newMsg())
	for i := 0; i < 100; i++ {
		if got := mustID(t, partition.TypeTestEnd, newMsg()); got != want {
			t.Fatalf("attempt %d: id %q, want %q", i, got, want)
		}
	}
	msg := newMsg()
	for i := 0; i < 100; i++ {
		if got := mustID(t, partition.TypeTestEnd, msg); got != want {
			t.Fatalf("re-encoding attempt %d: id %q, want %q", i, got, want)
		}
	}
}

func TestMessageIDDependsOnTypeAndPayload(t *testing.T) {
	// Same wire bytes, different event: only the type tells them apart.
	tc := richTestCase("run-1", "test-1")
	begin, end := &events.TestBeginEventRequest{TestCase: tc}, &events.TestEndEventRequest{TestCase: tc}
	deterministic := proto.MarshalOptions{Deterministic: true}
	bb, _ := deterministic.Marshal(begin)
	eb, _ := deterministic.Marshal(end)
	if string(bb) != string(eb) {
		t.Fatal("test setup: test.begin and test.end requests are expected to share their wire format")
	}
	if mustID(t, partition.TypeTestBegin, begin) == mustID(t, partition.TypeTestEnd, end) {
		t.Error("test.begin and test.end of the same test case got the same id")
	}
	step := richStep("run-1", "run-1-test-1")
	if mustID(t, partition.TypeStepBegin, &events.StepBeginEventRequest{Step: step}) == mustID(t, partition.TypeStepEnd, &events.StepEndEventRequest{Step: step}) {
		t.Error("step.begin and step.end of the same step got the same id")
	}
	suite := richSuite("run-1", "suite-1")
	if mustID(t, partition.TypeSuiteBegin, &events.SuiteBeginEventRequest{Suite: suite}) == mustID(t, partition.TypeSuiteEnd, &events.SuiteEndEventRequest{Suite: suite}) {
		t.Error("suite.begin and suite.end of the same suite got the same id")
	}

	base := mustID(t, partition.TypeTestEnd, &events.TestEndEventRequest{TestCase: richTestCase("run-1", "test-1")})
	mutations := map[string]func(*entities.TestCaseRun){
		"id":             func(c *entities.TestCaseRun) { c.Id = "test-2" },
		"run id":         func(c *entities.TestCaseRun) { c.RunId = "run-2" },
		"name":           func(c *entities.TestCaseRun) { c.Name += "!" },
		"status":         func(c *entities.TestCaseRun) { c.Status = common.TestStatus_PASSED },
		"end time":       func(c *entities.TestCaseRun) { c.EndTime.Nanos++ },
		"retry index":    func(c *entities.TestCaseRun) { c.RetryIndex++ },
		"execution id":   func(c *entities.TestCaseRun) { c.ExecutionId = "exec-2" },
		"metadata value": func(c *entities.TestCaseRun) { c.Metadata["id"] = "other" },
		"metadata key":   func(c *entities.TestCaseRun) { c.Metadata["extra"] = "" },
		"errors":         func(c *entities.TestCaseRun) { c.Errors = append(c.Errors, "e3") },
		"attachment byte": func(c *entities.TestCaseRun) {
			c.Attachments[0].Payload = &common.Attachment_Content{Content: []byte("x")}
		},
	}
	for name, mutate := range mutations {
		tc := richTestCase("run-1", "test-1")
		mutate(tc)
		if got := mustID(t, partition.TypeTestEnd, &events.TestEndEventRequest{TestCase: tc}); got == base {
			t.Errorf("changing the %s did not change the id", name)
		}
	}
}

func TestMessageIDOfLargeMessage(t *testing.T) {
	build := func(last byte) proto.Message {
		content := make([]byte, 2<<20)
		content[len(content)-1] = last
		tc := richTestCase("run-1", "test-1")
		tc.Attachments = []*common.Attachment{{Name: "trace", Payload: &common.Attachment_Content{Content: content}}}
		return &events.TestEndEventRequest{TestCase: tc}
	}
	a, b := mustID(t, partition.TypeTestEnd, build(0)), mustID(t, partition.TypeTestEnd, build(0))
	if a != b {
		t.Errorf("equal large messages got ids %q and %q", a, b)
	}
	if c := mustID(t, partition.TypeTestEnd, build(1)); c == a {
		t.Error("a change in the last byte of a large message did not change the id")
	}
}

func TestMessageIDKnownAnswer(t *testing.T) {
	msg := &events.TestBeginEventRequest{TestCase: &entities.TestCaseRun{Id: "t1", RunId: "r1"}}
	wire, err := proto.Marshal(msg)
	if err != nil {
		t.Fatal(err)
	}
	if want := "\x0a\x08\x0a\x02t1\x22\x02r1"; string(wire) != want {
		t.Fatalf("wire format changed: % x", wire)
	}
	// sha256("test.begin" 0x00 wire)[:16], computed independently.
	const want = "706bae4822a0bc7149824dedc701783d"
	if got := mustID(t, partition.TypeTestBegin, msg); got != want {
		t.Errorf("MessageID = %q, want %q", got, want)
	}
}

func TestMessageIDNoIDForOtherEvents(t *testing.T) {
	someMessage := &events.TestRunEndEventRequest{RunId: "run-1", ExecutionId: "exec-1"}
	for _, typ := range []string{partition.TypeRunEnd, partition.TypeStdout, partition.TypeStderr, partition.TypeHeartbeat, "", "bogus", "TEST.BEGIN"} {
		if id, ok := partition.MessageID(typ, someMessage); ok || id != "" {
			t.Errorf("MessageID(%q) = %q, %v; want no id", typ, id, ok)
		}
	}
	for _, typ := range []string{partition.TypeStdout, partition.TypeStderr} {
		msg := &events.StdOutputEventRequest{TestId: "t1", Message: "same line", RunId: "r1"}
		if id, ok := partition.MessageID(typ, msg); ok {
			t.Errorf("MessageID(%s) = %q; identical repeated output is legitimate and must not be de-duplicated", typ, id)
		}
	}
	if id, ok := partition.MessageID(partition.TypeHeartbeat, &events.HeartbeatEventRequest{SourceId: "s"}); ok {
		t.Errorf("MessageID(heartbeat) = %q", id)
	}

	for _, fx := range keyedFixtures {
		if id, ok := partition.MessageID(fx.typ, nil); ok {
			t.Errorf("MessageID(%s, nil) = %q, want no id", fx.typ, id)
		}
		if id, ok := partition.MessageID(fx.typ, fx.typedNil()); ok {
			t.Errorf("MessageID(%s, typed nil) = %q, want no id", fx.typ, id)
		}
		if _, ok := partition.MessageID(fx.typ, fx.empty()); !ok {
			t.Errorf("MessageID(%s, empty message) has no id", fx.typ)
		}
	}
}

func TestMessageIDsDoNotCollide(t *testing.T) {
	seen := map[string]string{}
	for i := 0; i < 10000; i++ {
		fx := keyedFixtures[i%len(keyedFixtures)]
		run, test := fmt.Sprintf("run-%d", i), fmt.Sprintf("test-%d", i)
		name := fmt.Sprintf("%s %s %s", fx.typ, run, test)
		id := mustID(t, fx.typ, fx.build(run, test))
		if other, dup := seen[id]; dup {
			t.Fatalf("%s and %s share id %s", name, other, id)
		}
		seen[id] = name
	}
}

func TestRunEndMarkerID(t *testing.T) {
	tests := []struct {
		run, exec string
		p         int
		want      string
	}{
		{"run-1", "exec-1", 7, "runend:run-1:exec-1:7"},
		{"run-1", "exec-1", 0, "runend:run-1:exec-1:0"},
		{"run-1", "exec-1", 63, "runend:run-1:exec-1:63"},
		{"7c9e6679-7425-40de-944b-e07fc1f90ae7", "0f8fad5b-d9cb-469f-a165-70867728950e", 12, "runend:7c9e6679-7425-40de-944b-e07fc1f90ae7:0f8fad5b-d9cb-469f-a165-70867728950e:12"},
		{"run-1", "", 3, "runend:run-1::3"},
		{"", "", 0, "runend:::0"},
		// Separators and header-hostile characters are percent-encoded.
		{"a:b", "c", 1, "runend:a%3Ab:c:1"},
		{"a", "b:c", 1, "runend:a:b%3Ac:1"},
		{"100%", "x", 1, "runend:100%25:x:1"},
		{"a\r\nb", "c", 1, "runend:a%0D%0Ab:c:1"},
	}
	for _, tt := range tests {
		if got := partition.RunEndMarkerID(tt.run, tt.exec, tt.p); got != tt.want {
			t.Errorf("RunEndMarkerID(%q, %q, %d) = %q, want %q", tt.run, tt.exec, tt.p, got, tt.want)
		}
	}
}

// Distinct (run, execution, partition) triples must never share an id, or
// JetStream would drop a marker as a duplicate and a run would never finish.
func TestRunEndMarkerIDIsInjective(t *testing.T) {
	pieces := []string{"", "a", "b", ":", "%", "%3A", "%25", "\r", "\n", "\r\n", " ", "run", "1", "::", "a:b"}
	values := make([]string, 0, len(pieces)*len(pieces))
	for _, x := range pieces {
		for _, y := range pieces {
			values = append(values, x+y)
		}
	}
	type triple struct {
		run, exec string
		p         int
	}
	seen := map[string]triple{}
	for _, run := range values {
		for _, exec := range values {
			for _, p := range []int{0, 1, 12, 63} {
				id := partition.RunEndMarkerID(run, exec, p)
				if strings.ContainsAny(id, "\r\n") {
					t.Fatalf("id %q for (%q, %q, %d) contains CR or LF, which headers rewrite", id, run, exec, p)
				}
				cur := triple{run, exec, p}
				if prev, dup := seen[id]; dup && prev != cur {
					t.Fatalf("%+v and %+v share id %q", prev, cur, id)
				}
				seen[id] = cur
			}
		}
	}
}

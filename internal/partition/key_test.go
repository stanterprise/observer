package partition_test

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stanterprise/observer/internal/partition"
	"github.com/stanterprise/proto-go/testsystem/v1/common"
	"github.com/stanterprise/proto-go/testsystem/v1/entities"
	"github.com/stanterprise/proto-go/testsystem/v1/events"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

var fixedTime = time.Date(2025, 1, 2, 3, 4, 5, 0, time.UTC)

// decoyMetadata holds members named like key fields. They must never be
// mistaken for the key, whatever their position.
func decoyMetadata() map[string]string {
	return map[string]string{
		"run_id": "decoy-run", "id": "decoy-id", "test_id": "decoy-test", "test_case_id": "decoy-case",
		"test_case": `{"id":"decoy","run_id":"decoy"}`, "step": "decoy", "suite": "decoy",
	}
}

func richAttachments() []*common.Attachment {
	return []*common.Attachment{
		{Name: `shot "1".png`, MimeType: "image/png", Payload: &common.Attachment_Content{Content: []byte(`{"run_id":"decoy","id":"decoy"}`)}},
		{Name: "trace", MimeType: "application/zip", Payload: &common.Attachment_Uri{Uri: "https://example.test/a?run_id=decoy&id=decoy"}},
	}
}

func richTestCase(runID, id string) *entities.TestCaseRun {
	return &entities.TestCaseRun{
		Id: id, Name: `checkout {flow} "quoted"`, Description: `a \ b , c : d ] e [ f } g { h`,
		RunId: runID, TestSuiteId: "suite-9", Status: common.TestStatus_FAILED,
		StartTime: timestamppb.New(fixedTime), EndTime: timestamppb.New(fixedTime.Add(time.Second)),
		Duration: durationpb.New(time.Second), Attachments: richAttachments(),
		ErrorMessage: "boom", StackTrace: "at x\n\tat y", Errors: []string{"e1", `e"2"`},
		Metadata: decoyMetadata(), Tags: []string{"@smoke"}, Location: "tests/a.spec.ts:10",
		RetryCount: 2, RetryIndex: 1, Timeout: 30000, ExecutionId: "exec-1",
	}
}

func richStep(runID, testCaseID string) *entities.StepRun {
	return &entities.StepRun{
		Id: "step-1", RunId: runID, TestCaseId: testCaseID, Title: "click {button}", Description: "d",
		StartTime: timestamppb.New(fixedTime), Duration: durationpb.New(time.Millisecond),
		Type: "execution", Metadata: decoyMetadata(), ParentStepId: "step-0", WorkerIndex: "3",
		Status: common.TestStatus_PASSED, Errors: []string{"x"}, Location: "a.ts:1", Category: "test.step",
		Attachments: richAttachments(), ExecutionId: "exec-1",
	}
}

func richSuite(runID, id string) *entities.TestSuiteRun {
	return &entities.TestSuiteRun{
		Id: id, Name: "suite", RunId: runID, StartTime: timestamppb.New(fixedTime),
		Metadata: decoyMetadata(), Location: "tests/", Type: entities.SuiteType_FILE,
		ParentSuiteId: "parent", TestCaseIds: []string{"a", "b"}, SubSuiteIds: []string{"c"},
		TestCases:   []*entities.TestCaseRun{richTestCase("decoy-run", "decoy-test")},
		SubSuites:   []*entities.TestSuiteRun{{Id: "decoy-suite", RunId: "decoy-run"}},
		ExecutionId: "exec-1",
	}
}

// keyedFixture builds the request message of one keyed event type. build(run,
// id) makes a message whose partition key is want(run, id).
type keyedFixture struct {
	typ      string
	build    func(runID, id string) proto.Message
	empty    func() proto.Message
	typedNil func() proto.Message
	want     func(runID, id string) partition.Key
}

func sameKey(runID, id string) partition.Key { return partition.Key{RunID: runID, ID: id} }

// A step refers to its test as "{runId}-{testId}"; without a run id the
// reference is returned as it is.
func stepKey(runID, id string) partition.Key {
	if runID == "" {
		return partition.Key{ID: "-" + id}
	}
	return partition.Key{RunID: runID, ID: id}
}

func runOnlyKey(runID, _ string) partition.Key { return partition.Key{RunID: runID} }

var keyedFixtures = []keyedFixture{
	{
		typ: partition.TypeRunStart,
		build: func(run, _ string) proto.Message {
			return &events.ReportRunStartEventRequest{RunId: run, Name: "n", TotalTests: 3, Metadata: decoyMetadata(), ExecutionId: "exec-1", TestSuites: []*entities.TestSuiteRun{richSuite("decoy-run", "decoy-suite")}}
		},
		empty:    func() proto.Message { return &events.ReportRunStartEventRequest{} },
		typedNil: func() proto.Message { return (*events.ReportRunStartEventRequest)(nil) },
		want:     runOnlyKey,
	},
	{
		typ:      partition.TypeSuiteBegin,
		build:    func(run, id string) proto.Message { return &events.SuiteBeginEventRequest{Suite: richSuite(run, id)} },
		empty:    func() proto.Message { return &events.SuiteBeginEventRequest{} },
		typedNil: func() proto.Message { return (*events.SuiteBeginEventRequest)(nil) },
		want:     sameKey,
	},
	{
		typ:      partition.TypeSuiteEnd,
		build:    func(run, id string) proto.Message { return &events.SuiteEndEventRequest{Suite: richSuite(run, id)} },
		empty:    func() proto.Message { return &events.SuiteEndEventRequest{} },
		typedNil: func() proto.Message { return (*events.SuiteEndEventRequest)(nil) },
		want:     sameKey,
	},
	{
		typ: partition.TypeTestBegin,
		build: func(run, id string) proto.Message {
			return &events.TestBeginEventRequest{TestCase: richTestCase(run, id)}
		},
		empty:    func() proto.Message { return &events.TestBeginEventRequest{} },
		typedNil: func() proto.Message { return (*events.TestBeginEventRequest)(nil) },
		want:     sameKey,
	},
	{
		typ: partition.TypeTestEnd,
		build: func(run, id string) proto.Message {
			return &events.TestEndEventRequest{TestCase: richTestCase(run, id)}
		},
		empty:    func() proto.Message { return &events.TestEndEventRequest{} },
		typedNil: func() proto.Message { return (*events.TestEndEventRequest)(nil) },
		want:     sameKey,
	},
	{
		typ: partition.TypeTestFailure,
		build: func(run, id string) proto.Message {
			return &events.TestFailureEventRequest{TestId: id, RunId: run, FailureMessage: `expected "a" got {b}`, StackTrace: "st", Timestamp: timestamppb.New(fixedTime), Attachments: richAttachments(), RetryIndex: 1, ExecutionId: "exec-1"}
		},
		empty:    func() proto.Message { return &events.TestFailureEventRequest{} },
		typedNil: func() proto.Message { return (*events.TestFailureEventRequest)(nil) },
		want:     sameKey,
	},
	{
		typ: partition.TypeTestError,
		build: func(run, id string) proto.Message {
			return &events.TestErrorEventRequest{TestId: id, RunId: run, ErrorMessage: `oops "x"`, StackTrace: "st", Timestamp: timestamppb.New(fixedTime), Attachments: richAttachments(), RetryIndex: 1, ExecutionId: "exec-1"}
		},
		empty:    func() proto.Message { return &events.TestErrorEventRequest{} },
		typedNil: func() proto.Message { return (*events.TestErrorEventRequest)(nil) },
		want:     sameKey,
	},
	{
		typ: partition.TypeStepBegin,
		build: func(run, id string) proto.Message {
			return &events.StepBeginEventRequest{Step: richStep(run, run+"-"+id)}
		},
		empty:    func() proto.Message { return &events.StepBeginEventRequest{} },
		typedNil: func() proto.Message { return (*events.StepBeginEventRequest)(nil) },
		want:     stepKey,
	},
	{
		typ: partition.TypeStepEnd,
		build: func(run, id string) proto.Message {
			return &events.StepEndEventRequest{Step: richStep(run, run+"-"+id)}
		},
		empty:    func() proto.Message { return &events.StepEndEventRequest{} },
		typedNil: func() proto.Message { return (*events.StepEndEventRequest)(nil) },
		want:     stepKey,
	},
}

func keyedTypes() []string {
	types := make([]string, len(keyedFixtures))
	for i, fx := range keyedFixtures {
		types[i] = fx.typ
	}
	return types
}

// The ways a payload reaches KeyFromJSON: protojson with either field naming,
// with and without unpopulated fields, indented, and as the data member of the
// envelope after a trip through encoding/json (which compacts it and
// HTML-escapes <, > and &).
var jsonVariants = []struct {
	name string
	opts protojson.MarshalOptions
}{
	{"proto names", protojson.MarshalOptions{UseProtoNames: true}},
	{"json names", protojson.MarshalOptions{}},
	{"proto names, emit unpopulated", protojson.MarshalOptions{UseProtoNames: true, EmitUnpopulated: true}},
	{"json names, emit unpopulated", protojson.MarshalOptions{EmitUnpopulated: true}},
	{"indented", protojson.MarshalOptions{UseProtoNames: true, Multiline: true, Indent: "  "}},
}

type envelope struct {
	Type      string          `json:"type"`
	Timestamp time.Time       `json:"timestamp"`
	Data      json.RawMessage `json:"data"`
}

func payloads(t testing.TB, eventType string, msg proto.Message) map[string][]byte {
	t.Helper()
	out := map[string][]byte{}
	for _, v := range jsonVariants {
		data, err := v.opts.Marshal(msg)
		if err != nil {
			t.Fatalf("protojson (%s): %v", v.name, err)
		}
		out[v.name] = data
	}
	raw, err := json.Marshal(envelope{Type: eventType, Timestamp: fixedTime, Data: out["proto names"]})
	if err != nil {
		t.Fatalf("marshal envelope: %v", err)
	}
	var env envelope
	if err := json.Unmarshal(raw, &env); err != nil {
		t.Fatalf("unmarshal envelope: %v", err)
	}
	out["envelope round trip"] = env.Data
	return out
}

func TestKeyFromProtoAndJSON(t *testing.T) {
	tests := []struct {
		name string
		typ  string
		msg  proto.Message
		want partition.Key
	}{
		{"test.begin", partition.TypeTestBegin, &events.TestBeginEventRequest{TestCase: richTestCase("run-1", "test-1")}, partition.Key{RunID: "run-1", ID: "test-1"}},
		{"test.end", partition.TypeTestEnd, &events.TestEndEventRequest{TestCase: richTestCase("run-1", "test-1")}, partition.Key{RunID: "run-1", ID: "test-1"}},
		{"test.failure", partition.TypeTestFailure, &events.TestFailureEventRequest{RunId: "run-1", TestId: "test-1", FailureMessage: "x"}, partition.Key{RunID: "run-1", ID: "test-1"}},
		{"test.error", partition.TypeTestError, &events.TestErrorEventRequest{RunId: "run-1", TestId: "test-1", ErrorMessage: "x"}, partition.Key{RunID: "run-1", ID: "test-1"}},
		{"step.begin strips the run prefix", partition.TypeStepBegin, &events.StepBeginEventRequest{Step: richStep("run-1", "run-1-test-1")}, partition.Key{RunID: "run-1", ID: "test-1"}},
		{"step.end strips the run prefix", partition.TypeStepEnd, &events.StepEndEventRequest{Step: richStep("run-1", "run-1-test-1")}, partition.Key{RunID: "run-1", ID: "test-1"}},
		{"step.begin without the prefix keeps the id", partition.TypeStepBegin, &events.StepBeginEventRequest{Step: richStep("run-1", "test-1")}, partition.Key{RunID: "run-1", ID: "test-1"}},
		{"step.end ignores the step's own id", partition.TypeStepEnd, &events.StepEndEventRequest{Step: richStep("run-1", "other-9")}, partition.Key{RunID: "run-1", ID: "other-9"}},
		{"suite.begin", partition.TypeSuiteBegin, &events.SuiteBeginEventRequest{Suite: richSuite("run-1", "suite-1")}, partition.Key{RunID: "run-1", ID: "suite-1"}},
		{"suite.end", partition.TypeSuiteEnd, &events.SuiteEndEventRequest{Suite: richSuite("run-1", "suite-1")}, partition.Key{RunID: "run-1", ID: "suite-1"}},
		{"run.start is keyed by the run only", partition.TypeRunStart, &events.ReportRunStartEventRequest{RunId: "run-1", Name: "n", TestSuites: []*entities.TestSuiteRun{richSuite("decoy-run", "decoy-suite")}}, partition.Key{RunID: "run-1"}},

		// A test id that starts with the run id is not stripped on test events.
		{"test.begin id starting with the run id", partition.TypeTestBegin, &events.TestBeginEventRequest{TestCase: richTestCase("run1", "run1-foo")}, partition.Key{RunID: "run1", ID: "run1-foo"}},
		{"test.end id starting with the run id", partition.TypeTestEnd, &events.TestEndEventRequest{TestCase: richTestCase("run1", "run1-foo")}, partition.Key{RunID: "run1", ID: "run1-foo"}},
		{"test.failure id starting with the run id", partition.TypeTestFailure, &events.TestFailureEventRequest{RunId: "run1", TestId: "run1-foo"}, partition.Key{RunID: "run1", ID: "run1-foo"}},
		{"test.error id starting with the run id", partition.TypeTestError, &events.TestErrorEventRequest{RunId: "run1", TestId: "run1-foo"}, partition.Key{RunID: "run1", ID: "run1-foo"}},
		{"suite id starting with the run id", partition.TypeSuiteBegin, &events.SuiteBeginEventRequest{Suite: richSuite("run1", "run1-foo")}, partition.Key{RunID: "run1", ID: "run1-foo"}},
		{"step of such a test", partition.TypeStepBegin, &events.StepBeginEventRequest{Step: richStep("run1", "run1-run1-foo")}, partition.Key{RunID: "run1", ID: "run1-foo"}},

		// Empty ids are hashed like any other value, never rejected.
		{"test.begin without test case", partition.TypeTestBegin, &events.TestBeginEventRequest{}, partition.Key{}},
		{"test.begin with empty test case", partition.TypeTestBegin, &events.TestBeginEventRequest{TestCase: &entities.TestCaseRun{}}, partition.Key{}},
		{"test.begin without run id", partition.TypeTestBegin, &events.TestBeginEventRequest{TestCase: &entities.TestCaseRun{Id: "t1"}}, partition.Key{ID: "t1"}},
		{"test.begin without id", partition.TypeTestBegin, &events.TestBeginEventRequest{TestCase: &entities.TestCaseRun{RunId: "r1"}}, partition.Key{RunID: "r1"}},
		{"test.end without test case", partition.TypeTestEnd, &events.TestEndEventRequest{}, partition.Key{}},
		{"test.failure empty", partition.TypeTestFailure, &events.TestFailureEventRequest{}, partition.Key{}},
		{"test.error empty", partition.TypeTestError, &events.TestErrorEventRequest{}, partition.Key{}},
		{"step.begin without step", partition.TypeStepBegin, &events.StepBeginEventRequest{}, partition.Key{}},
		{"step.end without test case id", partition.TypeStepEnd, &events.StepEndEventRequest{Step: &entities.StepRun{RunId: "r1"}}, partition.Key{RunID: "r1"}},
		{"step.begin without run id keeps the reference", partition.TypeStepBegin, &events.StepBeginEventRequest{Step: &entities.StepRun{TestCaseId: "-foo"}}, partition.Key{ID: "-foo"}},
		{"suite.begin without suite", partition.TypeSuiteBegin, &events.SuiteBeginEventRequest{}, partition.Key{}},
		{"suite.end empty suite", partition.TypeSuiteEnd, &events.SuiteEndEventRequest{Suite: &entities.TestSuiteRun{}}, partition.Key{}},
		{"run.start empty", partition.TypeRunStart, &events.ReportRunStartEventRequest{}, partition.Key{}},

		// Content that has to be decoded, not just copied.
		{"id with quotes, slashes and unicode", partition.TypeTestBegin, &events.TestBeginEventRequest{TestCase: richTestCase("r\"1\\", "t/é日\u2028\n<&>")}, partition.Key{RunID: "r\"1\\", ID: "t/é日\u2028\n<&>"}},
		{"astral plane id", partition.TypeTestFailure, &events.TestFailureEventRequest{RunId: "😀", TestId: "🧪-1"}, partition.Key{RunID: "😀", ID: "🧪-1"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := partition.KeyFromProto(tt.typ, tt.msg)
			if err != nil {
				t.Fatalf("KeyFromProto: %v", err)
			}
			if got != tt.want {
				t.Errorf("KeyFromProto = %+v, want %+v", got, tt.want)
			}
			for name, data := range payloads(t, tt.typ, tt.msg) {
				got, err := partition.KeyFromJSON(tt.typ, data)
				if err != nil {
					t.Errorf("KeyFromJSON (%s): %v\npayload: %.300s", name, err, data)
					continue
				}
				if got != tt.want {
					t.Errorf("KeyFromJSON (%s) = %+v, want %+v\npayload: %.300s", name, got, tt.want, data)
				}
			}
		})
	}
}

// All events of one test must land on the same partition, including for a test
// whose id starts with the run id: its test.begin carries "run1-foo" while its
// steps refer to it as "run1-run1-foo".
func TestEventsOfOneTestShareAPartition(t *testing.T) {
	const n = partition.DefaultPartitions
	cases := []struct{ run, id string }{
		{"run1", "run1-foo"},
		{"run1", "foo"},
		{"run1", "run1"},
		{"run1", "run1-run1-foo"},
		{"a", "a-a-a"},
		{"run-2024", "tests/login.spec.ts:12"},
	}
	for _, c := range cases {
		t.Run(c.run+"/"+c.id, func(t *testing.T) {
			want := partition.Key{RunID: c.run, ID: c.id}.Partition(n)
			seen := 0
			for _, fx := range keyedFixtures {
				if fx.typ == partition.TypeRunStart {
					continue // run.start belongs to the run, not to a test
				}
				msg := fx.build(c.run, c.id)
				key, err := partition.KeyFromProto(fx.typ, msg)
				if err != nil {
					t.Fatalf("%s: KeyFromProto: %v", fx.typ, err)
				}
				if p := key.Partition(n); p != want {
					t.Errorf("%s: proto key %+v is in partition %d, want %d", fx.typ, key, p, want)
				}
				for name, data := range payloads(t, fx.typ, msg) {
					key, err := partition.KeyFromJSON(fx.typ, data)
					if err != nil {
						t.Fatalf("%s: KeyFromJSON (%s): %v", fx.typ, name, err)
					}
					if p := key.Partition(n); p != want {
						t.Errorf("%s: JSON (%s) key %+v is in partition %d, want %d", fx.typ, name, key, p, want)
					}
				}
				seen++
			}
			if seen != 8 {
				t.Fatalf("checked %d event types, want 8", seen)
			}
		})
	}

	t.Run("literal edge case", func(t *testing.T) {
		begin := &events.TestBeginEventRequest{TestCase: &entities.TestCaseRun{RunId: "run1", Id: "run1-foo"}}
		step := &events.StepBeginEventRequest{Step: &entities.StepRun{RunId: "run1", TestCaseId: "run1-run1-foo"}}
		bk, err := partition.KeyFromProto(partition.TypeTestBegin, begin)
		if err != nil {
			t.Fatal(err)
		}
		sk, err := partition.KeyFromProto(partition.TypeStepBegin, step)
		if err != nil {
			t.Fatal(err)
		}
		if bk != sk || bk.Partition(n) != sk.Partition(n) {
			t.Errorf("test.begin key %+v and step.begin key %+v differ", bk, sk)
		}
	})
}

func TestKeyFromJSONMatchesProtoForRandomIDs(t *testing.T) {
	rng := newRand(10)
	alphabet := []string{
		"a", "b", "Z", "0", "9", "-", "_", "/", `"`, `\`, "<", ">", "&", "\n", "\t", "\x00", "\u2028",
		"é", "日", "😀", " ", "{", "}", "[", "]", ",", ":", "run1", "id", `\u0041`, "%",
	}
	random := func() string {
		var sb strings.Builder
		for i, n := 0, rng.IntN(8); i < n; i++ {
			sb.WriteString(alphabet[rng.IntN(len(alphabet))])
		}
		return sb.String()
	}
	for range 300 {
		run, id := random(), random()
		for _, fx := range keyedFixtures {
			msg := fx.build(run, id)
			want := fx.want(run, id)
			got, err := partition.KeyFromProto(fx.typ, msg)
			if err != nil || got != want {
				t.Fatalf("%s: KeyFromProto(run=%q, id=%q) = %+v, %v; want %+v", fx.typ, run, id, got, err, want)
			}
			for name, data := range payloads(t, fx.typ, msg) {
				got, err := partition.KeyFromJSON(fx.typ, data)
				if err != nil || got != want {
					t.Fatalf("%s: KeyFromJSON (%s) (run=%q, id=%q) = %+v, %v; want %+v\npayload: %.300s", fx.typ, name, run, id, got, err, want, data)
				}
			}
		}
	}
}

// handcrafted payloads: formatting, field order, naming, decoys, escapes,
// missing and null members.
var handcrafted = []struct {
	name string
	typ  string
	json string
	want partition.Key
}{
	{"whitespace everywhere", partition.TypeTestBegin, " \n\t{ \"test_case\" \t: \r\n { \"id\" : \"t1\" , \"run_id\" : \"r1\" } } \n", partition.Key{RunID: "r1", ID: "t1"}},
	{"run_id before id", partition.TypeTestBegin, `{"test_case":{"run_id":"r1","id":"t1"}}`, partition.Key{RunID: "r1", ID: "t1"}},
	{"camelCase names", partition.TypeTestBegin, `{"testCase":{"id":"t1","runId":"r1"}}`, partition.Key{RunID: "r1", ID: "t1"}},
	{"mixed spellings", partition.TypeTestEnd, `{"testCase":{"id":"t1","run_id":"r1"}}`, partition.Key{RunID: "r1", ID: "t1"}},
	{"test.failure snake_case", partition.TypeTestFailure, `{"test_id":"t1","failure_message":"x","run_id":"r1"}`, partition.Key{RunID: "r1", ID: "t1"}},
	{"test.failure camelCase", partition.TypeTestFailure, `{"testId":"t1","runId":"r1"}`, partition.Key{RunID: "r1", ID: "t1"}},
	{"test.error camelCase", partition.TypeTestError, `{"runId":"r1","testId":"t1"}`, partition.Key{RunID: "r1", ID: "t1"}},
	{"step snake_case", partition.TypeStepBegin, `{"step":{"id":"s1","run_id":"r1","test_case_id":"r1-t1"}}`, partition.Key{RunID: "r1", ID: "t1"}},
	{"step camelCase", partition.TypeStepEnd, `{"step":{"id":"s1","runId":"r1","testCaseId":"r1-t1"}}`, partition.Key{RunID: "r1", ID: "t1"}},
	{"step test_case_id before run_id", partition.TypeStepBegin, `{"step":{"test_case_id":"run1-foo","run_id":"run1"}}`, partition.Key{RunID: "run1", ID: "foo"}},
	{"step ignores its own id", partition.TypeStepBegin, `{"step":{"id":"step-9","run_id":"run1","test_case_id":"run1-foo"}}`, partition.Key{RunID: "run1", ID: "foo"}},
	{"step without test_case_id", partition.TypeStepBegin, `{"step":{"id":"s","run_id":"run1"}}`, partition.Key{RunID: "run1"}},
	{"step test case id of another run", partition.TypeStepBegin, `{"step":{"run_id":"run1","test_case_id":"run2-foo"}}`, partition.Key{RunID: "run1", ID: "run2-foo"}},
	{"suite", partition.TypeSuiteBegin, `{"suite":{"id":"su1","run_id":"r1"}}`, partition.Key{RunID: "r1", ID: "su1"}},
	{"run.start", partition.TypeRunStart, `{"run_id":"r1","name":"n"}`, partition.Key{RunID: "r1"}},
	{"run.start camelCase", partition.TypeRunStart, `{"runId":"r1"}`, partition.Key{RunID: "r1"}},
	{"run.start ignores nested suites", partition.TypeRunStart, `{"test_suites":[{"id":"a","run_id":"b"}],"run_id":"r1"}`, partition.Key{RunID: "r1"}},

	{"test id starting with the run id is not stripped", partition.TypeTestBegin, `{"test_case":{"run_id":"run1","id":"run1-foo"}}`, partition.Key{RunID: "run1", ID: "run1-foo"}},
	{"failure test id starting with the run id is not stripped", partition.TypeTestFailure, `{"run_id":"run1","test_id":"run1-foo"}`, partition.Key{RunID: "run1", ID: "run1-foo"}},

	{"decoys in metadata before the fields", partition.TypeTestBegin, `{"test_case":{"metadata":{"run_id":"decoy","id":"decoy"},"id":"t1","run_id":"r1"}}`, partition.Key{RunID: "r1", ID: "t1"}},
	{"decoy container nested in a sibling", partition.TypeTestBegin, `{"other":{"test_case":{"id":"decoy","run_id":"decoy"}},"test_case":{"id":"t1","run_id":"r1"}}`, partition.Key{RunID: "r1", ID: "t1"}},
	{"decoy container inside arrays", partition.TypeTestBegin, `{"list":[{"id":"x"},[{"test_case":{"id":"decoy"}}]],"test_case":{"id":"t1","run_id":"r1"}}`, partition.Key{RunID: "r1", ID: "t1"}},
	{"top-level fields are not the test case's", partition.TypeTestBegin, `{"run_id":"decoy","id":"decoy","test_case":{"id":"t1"}}`, partition.Key{ID: "t1"}},
	{"test.failure ignores nested fields", partition.TypeTestFailure, `{"test_case":{"test_id":"decoy","run_id":"decoy"},"test_id":"t1","run_id":"r1"}`, partition.Key{RunID: "r1", ID: "t1"}},
	{"suite ignores nested test cases", partition.TypeSuiteBegin, `{"suite":{"test_cases":[{"id":"tc","run_id":"decoy"}],"sub_suites":[{"id":"x"}],"id":"su1","run_id":"r1"}}`, partition.Key{RunID: "r1", ID: "su1"}},
	{"braces and quotes inside skipped strings", partition.TypeTestBegin, `{"test_case":{"description":"} { \" ] [ \\\" , :","id":"t1","run_id":"r1"}}`, partition.Key{RunID: "r1", ID: "t1"}},
	{"skipped string ending in an escaped backslash", partition.TypeTestBegin, `{"test_case":{"name":"c:\\","id":"t1","run_id":"r1"}}`, partition.Key{RunID: "r1", ID: "t1"}},
	{"member syntax inside a skipped string", partition.TypeTestBegin, `{"test_case":{"name":"\"id\":\"decoy\"","id":"t1","run_id":"r1"}}`, partition.Key{RunID: "r1", ID: "t1"}},
	{"key with an escaped quote", partition.TypeTestBegin, `{"test_case":{"na\"me":"x","id":"t1","run_id":"r1"}}`, partition.Key{RunID: "r1", ID: "t1"}},
	{"numbers and literals are skipped", partition.TypeTestBegin, `{"test_case":{"retry_count":2,"timeout":-1.5e+3,"flag":true,"off":false,"none":null,"id":"t1","run_id":"r1"}}`, partition.Key{RunID: "r1", ID: "t1"}},
	{"numbers beyond float64 are skipped", partition.TypeTestBegin, `{"test_case":{"retry_count":1E700,"timeout":-1e-9999,"big":123456789012345678901234567890,"id":"t1","run_id":"r1"}}`, partition.Key{RunID: "r1", ID: "t1"}},
	{"wrong case is another field", partition.TypeTestBegin, `{"test_case":{"ID":"decoy","Run_Id":"decoy","id":"t1","run_id":"r1"}}`, partition.Key{RunID: "r1", ID: "t1"}},

	{"escaped quote in id", partition.TypeTestBegin, `{"test_case":{"id":"a\"b","run_id":"r1"}}`, partition.Key{RunID: "r1", ID: `a"b`}},
	{"unicode escapes", partition.TypeTestBegin, `{"test_case":{"id":"\u00e9\u65e5","run_id":"r1"}}`, partition.Key{RunID: "r1", ID: "é日"}},
	{"surrogate pair", partition.TypeTestBegin, `{"test_case":{"id":"\ud83d\ude00","run_id":"r1"}}`, partition.Key{RunID: "r1", ID: "😀"}},
	{"HTML escapes as written by encoding/json", partition.TypeTestBegin, `{"test_case":{"id":"a\u003cb\u003e\u0026c","run_id":"r1"}}`, partition.Key{RunID: "r1", ID: "a<b>&c"}},
	{"solidus and control escapes", partition.TypeTestBegin, `{"test_case":{"id":"a\/b\n\t\b\f\r\\","run_id":"r1"}}`, partition.Key{RunID: "r1", ID: "a/b\n\t\b\f\r\\"}},
	{"escaped key names", partition.TypeTestBegin, `{"test_case":{"\u0069d":"t1","run\u005fid":"r1"}}`, partition.Key{RunID: "r1", ID: "t1"}},
	{"escaped container name", partition.TypeTestBegin, `{"test\u005fcase":{"id":"t1","run_id":"r1"}}`, partition.Key{RunID: "r1", ID: "t1"}},
	{"lone surrogate becomes U+FFFD like encoding/json", partition.TypeTestBegin, `{"test_case":{"id":"a\ud800b","run_id":"r1"}}`, partition.Key{RunID: "r1", ID: "a\ufffdb"}},
	{"invalid UTF-8 becomes U+FFFD like encoding/json", partition.TypeTestBegin, "{\"test_case\":{\"id\":\"a\xffb\",\"run_id\":\"r\xc3\"}}", partition.Key{RunID: "r\ufffd", ID: "a\ufffdb"}},
	{"truncated UTF-8 sequence is one U+FFFD per byte", partition.TypeTestBegin, "{\"test_case\":{\"id\":\"\xe6\x97\",\"run_id\":\"r1\"}}", partition.Key{RunID: "r1", ID: "\ufffd\ufffd"}},
	{"invalid UTF-8 next to an escape", partition.TypeTestFailure, "{\"test_id\":\"\xff\\n\xfe\",\"run_id\":\"r1\"}", partition.Key{RunID: "r1", ID: "\ufffd\n\ufffd"}},

	{"missing run_id", partition.TypeTestBegin, `{"test_case":{"id":"t1"}}`, partition.Key{ID: "t1"}},
	{"missing id", partition.TypeTestBegin, `{"test_case":{"run_id":"r1"}}`, partition.Key{RunID: "r1"}},
	{"null id", partition.TypeTestBegin, `{"test_case":{"id":null,"run_id":"r1"}}`, partition.Key{RunID: "r1"}},
	{"null run_id", partition.TypeTestBegin, `{"test_case":{"id":"t1","run_id":null}}`, partition.Key{ID: "t1"}},
	{"null container", partition.TypeTestBegin, `{"test_case":null}`, partition.Key{}},
	{"missing container", partition.TypeTestBegin, `{"other":1}`, partition.Key{}},
	{"empty object", partition.TypeTestBegin, `{}`, partition.Key{}},
	{"empty container", partition.TypeTestBegin, `{"test_case":{}}`, partition.Key{}},
	{"empty strings", partition.TypeTestBegin, `{"test_case":{"id":"","run_id":""}}`, partition.Key{}},
	{"run.start empty object", partition.TypeRunStart, `{}`, partition.Key{}},
	{"test.failure empty object", partition.TypeTestFailure, `{}`, partition.Key{}},
	{"step null container", partition.TypeStepEnd, `{"step":null}`, partition.Key{}},

	{"first occurrence wins", partition.TypeTestBegin, `{"test_case":{"id":"first","run_id":"r1","id":"second"}}`, partition.Key{RunID: "r1", ID: "first"}},
	{"first container wins", partition.TypeTestBegin, `{"test_case":{"id":"first","run_id":"r1"},"test_case":{"id":"second","run_id":"r2"}}`, partition.Key{RunID: "r1", ID: "first"}},
	{"a null occurrence is also first", partition.TypeTestBegin, `{"test_case":{"id":null,"id":"second","run_id":"r1"}}`, partition.Key{RunID: "r1"}},
	{"both spellings, first wins", partition.TypeTestBegin, `{"test_case":{"runId":"first","run_id":"second","id":"t1"}}`, partition.Key{RunID: "first", ID: "t1"}},
	{"trailing garbage after the fields is not examined", partition.TypeTestBegin, `{"test_case":{"id":"t1","run_id":"r1"} garbage`, partition.Key{RunID: "r1", ID: "t1"}},

	// The scan stops once the key fields are found, so what follows them in
	// the same object is never examined, however large or malformed it is.
	{"nothing after the key fields is examined", partition.TypeTestBegin, `{"test_case":{"id":"t1","run_id":"r1","x":@}}`, partition.Key{RunID: "r1", ID: "t1"}},
	{"truncated right after the key fields", partition.TypeTestBegin, `{"test_case":{"id":"t1","run_id":"r1"`, partition.Key{RunID: "r1", ID: "t1"}},
	{"test.failure stops at its fields", partition.TypeTestFailure, `{"test_id":"t1","run_id":"r1","x":@}`, partition.Key{RunID: "r1", ID: "t1"}},
	{"run.start stops at the run id", partition.TypeRunStart, `{"run_id":"r1","x":@}`, partition.Key{RunID: "r1"}},
}

func TestKeyFromJSON(t *testing.T) {
	for _, tt := range handcrafted {
		t.Run(tt.name, func(t *testing.T) {
			got, err := partition.KeyFromJSON(tt.typ, []byte(tt.json))
			if err != nil {
				t.Fatalf("KeyFromJSON(%s, %s): %v", tt.typ, tt.json, err)
			}
			if got != tt.want {
				t.Errorf("KeyFromJSON(%s, %s) = %+v, want %+v", tt.typ, tt.json, got, tt.want)
			}
		})
	}
}

func TestKeyFromJSONMalformed(t *testing.T) {
	tests := []struct {
		name string
		typ  string
		json string
	}{
		{"empty input", partition.TypeTestBegin, ``},
		{"whitespace only", partition.TypeTestBegin, ` `},
		{"array", partition.TypeTestBegin, `[]`},
		{"string", partition.TypeTestBegin, `"x"`},
		{"null", partition.TypeTestBegin, `null`},
		{"number", partition.TypeRunStart, `1`},
		{"truncated after brace", partition.TypeTestBegin, `{`},
		{"truncated after key", partition.TypeTestBegin, `{"test_case"`},
		{"truncated after colon", partition.TypeTestBegin, `{"test_case":`},
		{"truncated in container", partition.TypeTestBegin, `{"test_case":{"id":"t1"`},
		{"truncated in string", partition.TypeTestBegin, `{"test_case":{"id":"t1`},
		{"truncated in skipped string", partition.TypeTestBegin, `{"x":"abc`},
		{"truncated in skipped array", partition.TypeTestBegin, `{"x":[1,2`},
		{"truncated in skipped object", partition.TypeTestBegin, `{"x":{"a":{"b":1}`},
		{"container is a string", partition.TypeTestBegin, `{"test_case":"x"}`},
		{"container is an array", partition.TypeTestBegin, `{"test_case":[]}`},
		{"container is a number", partition.TypeTestBegin, `{"test_case":1}`},
		{"container is a boolean", partition.TypeSuiteBegin, `{"suite":true}`},
		{"id is a number", partition.TypeTestBegin, `{"test_case":{"id":5,"run_id":"r1"}}`},
		{"id is an object", partition.TypeTestBegin, `{"test_case":{"id":{},"run_id":"r1"}}`},
		{"id is an array", partition.TypeTestFailure, `{"test_id":[],"run_id":"r1"}`},
		{"id is a boolean", partition.TypeStepBegin, `{"step":{"test_case_id":false,"run_id":"r1"}}`},
		{"run_id is a number", partition.TypeTestBegin, `{"test_case":{"id":"t1","run_id":5}}`},
		{"run_id is an object", partition.TypeRunStart, `{"run_id":{"a":1}}`},
		{"missing colon", partition.TypeTestBegin, `{"test_case" {"id":"t1"}}`},
		{"comma instead of colon", partition.TypeTestBegin, `{"x","y"}`},
		{"unquoted key", partition.TypeTestBegin, `{test_case:{}}`},
		{"trailing comma", partition.TypeTestBegin, `{"test_case":{"id":"t1",}}`},
		{"missing comma", partition.TypeTestBegin, `{"a":1 "b":2}`},
		{"missing value", partition.TypeTestBegin, `{"x":}`},
		{"garbage value", partition.TypeTestBegin, `{"x":@}`},
		{"bad escape in a key field", partition.TypeTestBegin, `{"test_case":{"id":"a\qb","run_id":"r1"}}`},
		{"truncated literal", partition.TypeTestBegin, `{"test_case":{"id":nul}}`},
		{"truncated literal at end", partition.TypeRunStart, `{"run_id":nu`},
		{"null container then garbage", partition.TypeTestBegin, `{"test_case":nul}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := partition.KeyFromJSON(tt.typ, []byte(tt.json))
			if !errors.Is(err, partition.ErrInvalidMessage) {
				t.Fatalf("KeyFromJSON(%s, %q) = %+v, %v; want ErrInvalidMessage", tt.typ, tt.json, got, err)
			}
			if got != (partition.Key{}) {
				t.Errorf("KeyFromJSON returned a key with an error: %+v", got)
			}
			if errors.Is(err, partition.ErrNotKeyed) || errors.Is(err, partition.ErrUnknownEventType) {
				t.Errorf("error is classified as more than one kind: %v", err)
			}
		})
	}
}

func TestKeyFromJSONNilData(t *testing.T) {
	if _, err := partition.KeyFromJSON(partition.TypeTestBegin, nil); !errors.Is(err, partition.ErrInvalidMessage) {
		t.Errorf("KeyFromJSON(nil) error = %v, want ErrInvalidMessage", err)
	}
}

// The data member of an envelope is a sub-slice of the message buffer, so the
// bytes after len(data) are live memory that KeyFromJSON must never look at
// (reslicing within capacity would not panic). Every prefix of every document,
// as a view onto the whole document, must give what a tight copy gives.
func TestKeyFromJSONStaysWithinTheSlice(t *testing.T) {
	for _, tt := range handcrafted {
		doc := []byte(tt.json)
		for n := range len(doc) {
			view := doc[:n]
			tight := append(make([]byte, 0, n), view...)
			want, wantErr := partition.KeyFromJSON(tt.typ, tight)
			got, gotErr := partition.KeyFromJSON(tt.typ, view)
			if got != want || (gotErr == nil) != (wantErr == nil) {
				t.Fatalf("%s: %q cut at %d: view gives %+v, %v; tight copy gives %+v, %v",
					tt.name, tt.json, n, got, gotErr, want, wantErr)
			}
		}
	}
}

var notKeyedTypes = []string{partition.TypeRunEnd, partition.TypeStdout, partition.TypeStderr, partition.TypeHeartbeat}

func TestKeyErrorKinds(t *testing.T) {
	for _, typ := range notKeyedTypes {
		t.Run("not keyed/"+typ, func(t *testing.T) {
			_, err := partition.KeyFromProto(typ, &events.TestRunEndEventRequest{RunId: "r1"})
			assertKind(t, "KeyFromProto", err, partition.ErrNotKeyed)
			_, err = partition.KeyFromJSON(typ, []byte(`{"run_id":"r1"}`))
			assertKind(t, "KeyFromJSON", err, partition.ErrNotKeyed)
		})
	}
	for _, typ := range []string{"", "bogus", "TEST.BEGIN", "test.begin ", "dlq"} {
		t.Run("unknown/"+typ, func(t *testing.T) {
			_, err := partition.KeyFromProto(typ, &events.TestBeginEventRequest{})
			assertKind(t, "KeyFromProto", err, partition.ErrUnknownEventType)
			_, err = partition.KeyFromJSON(typ, []byte(`{}`))
			assertKind(t, "KeyFromJSON", err, partition.ErrUnknownEventType)
		})
	}
}

func assertKind(t *testing.T, what string, err, want error) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Errorf("%s error = %v, want %v", what, err, want)
		return
	}
	for _, other := range []error{partition.ErrNotKeyed, partition.ErrUnknownEventType, partition.ErrInvalidMessage} {
		if other != want && errors.Is(err, other) {
			t.Errorf("%s error %v also matches %v", what, err, other)
		}
	}
}

func TestKeyFromProtoInvalidMessages(t *testing.T) {
	for _, fx := range keyedFixtures {
		t.Run(fx.typ, func(t *testing.T) {
			if _, err := partition.KeyFromProto(fx.typ, nil); !errors.Is(err, partition.ErrInvalidMessage) {
				t.Errorf("nil message: error = %v, want ErrInvalidMessage", err)
			}
			if _, err := partition.KeyFromProto(fx.typ, fx.typedNil()); !errors.Is(err, partition.ErrInvalidMessage) {
				t.Errorf("typed nil message: error = %v, want ErrInvalidMessage", err)
			}
			if _, err := partition.KeyFromProto(fx.typ, &events.HeartbeatEventRequest{}); !errors.Is(err, partition.ErrInvalidMessage) {
				t.Errorf("unrelated message: error = %v, want ErrInvalidMessage", err)
			}
			if _, err := partition.KeyFromProto(fx.typ, fx.empty()); err != nil {
				t.Errorf("empty message: error = %v, want none", err)
			}
			for _, other := range keyedFixtures {
				if other.typ == fx.typ || fx.empty().ProtoReflect().Descriptor() == other.empty().ProtoReflect().Descriptor() {
					continue
				}
				if _, err := partition.KeyFromProto(fx.typ, other.empty()); !errors.Is(err, partition.ErrInvalidMessage) {
					t.Errorf("%s message for %s: error = %v, want ErrInvalidMessage", other.typ, fx.typ, err)
				}
			}
		})
	}
}

func TestKeyedFixturesCoverEveryKeyedType(t *testing.T) {
	covered := map[string]bool{}
	for _, fx := range keyedFixtures {
		covered[fx.typ] = true
	}
	for _, typ := range partition.AllTypes() {
		route, err := partition.RouteOf(typ)
		if err != nil {
			t.Fatal(err)
		}
		if (route == partition.RouteKeyed) != covered[typ] {
			t.Errorf("type %q: keyed=%v but fixture=%v", typ, route == partition.RouteKeyed, covered[typ])
		}
	}
}

func largePayload(attachmentBytes int, idsLast bool) []byte {
	blob := base64.StdEncoding.EncodeToString(make([]byte, attachmentBytes))
	attachments := `"attachments":[{"name":"trace.zip","mime_type":"application/zip","content":"` + blob + `"}],"metadata":{"run_id":"decoy","id":"decoy"}`
	ids := `"id":"test-1","run_id":"run-1"`
	if idsLast {
		return []byte(`{"test_case":{` + attachments + `,` + ids + `}}`)
	}
	return []byte(`{"test_case":{` + ids + `,` + attachments + `}}`)
}

// KeyFromJSON replaces decoding the whole payload on the consumer hot path, so
// its cost must not grow with the payload: the two id strings are all it may
// allocate.
func TestKeyFromJSONAllocations(t *testing.T) {
	const maxAllocs = 3
	check := func(t *testing.T, eventType string, data []byte) {
		t.Helper()
		allocs := testing.AllocsPerRun(20, func() {
			if _, err := partition.KeyFromJSON(eventType, data); err != nil {
				t.Fatal(err)
			}
		})
		if allocs > maxAllocs {
			t.Errorf("KeyFromJSON(%s) allocates %.0f times per call on a %d byte payload, want at most %d", eventType, allocs, len(data), maxAllocs)
		}
	}
	for _, fx := range keyedFixtures {
		t.Run(fx.typ, func(t *testing.T) {
			for name, data := range payloads(t, fx.typ, fx.build("run-1", "test-1")) {
				t.Run(name, func(t *testing.T) { check(t, fx.typ, data) })
			}
		})
	}
	t.Run("large payload, ids first", func(t *testing.T) { check(t, partition.TypeTestEnd, largePayload(1<<20, false)) })
	t.Run("large payload, ids last", func(t *testing.T) { check(t, partition.TypeTestEnd, largePayload(1<<20, true)) })
}

func BenchmarkKeyFromJSON(b *testing.B) {
	small, err := protojson.MarshalOptions{UseProtoNames: true}.Marshal(&events.TestEndEventRequest{TestCase: richTestCase("run-1", "test-1")})
	if err != nil {
		b.Fatal(err)
	}
	cases := []struct {
		name string
		data []byte
	}{
		{"small", small},
		{"256KiB ids first", largePayload(256<<10, false)},
		{"256KiB ids last", largePayload(256<<10, true)},
	}
	for _, c := range cases {
		b.Run(c.name, func(b *testing.B) {
			b.ReportAllocs()
			b.SetBytes(int64(len(c.data)))
			for i := 0; i < b.N; i++ {
				if _, err := partition.KeyFromJSON(partition.TypeTestEnd, c.data); err != nil {
					b.Fatal(err)
				}
			}
		})
		// What the consumer did before: decode the envelope member by member.
		b.Run(c.name+" (decode into maps)", func(b *testing.B) {
			b.ReportAllocs()
			b.SetBytes(int64(len(c.data)))
			for i := 0; i < b.N; i++ {
				var top map[string]json.RawMessage
				if err := json.Unmarshal(c.data, &top); err != nil {
					b.Fatal(err)
				}
				var tc struct {
					ID    string `json:"id"`
					RunID string `json:"run_id"`
				}
				if err := json.Unmarshal(top["test_case"], &tc); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

package main

import (
	"bytes"
	"context"
	"errors"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stanterprise/proto-go/testsystem/v1/observer"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/health"
	"google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/proto"

	events "github.com/stanterprise/proto-go/testsystem/v1/events"
)

func TestRetryable(t *testing.T) {
	tests := map[codes.Code]bool{
		codes.Unavailable:      true,
		codes.DeadlineExceeded: true,
		codes.Internal:         true,
		codes.Unknown:          true,
		codes.OK:               false,
		codes.InvalidArgument:  false,
		codes.NotFound:         false,
		codes.AlreadyExists:    false,
		codes.PermissionDenied: false,
		codes.Unauthenticated:  false,
		codes.Canceled:         false,
		codes.Unimplemented:    false,
	}
	for code, want := range tests {
		if got := retryable(code); got != want {
			t.Errorf("retryable(%s) = %v, want %v", code, got, want)
		}
	}
}

// script returns an invokeFunc that answers with the given outcomes in turn
// (and success afterwards) and records the events it was asked to send.
type outcome struct {
	resp *observer.AckResponse
	err  error
}

func script(outcomes ...outcome) (invokeFunc, *[]Event) {
	var calls []Event
	return func(ctx context.Context, ev Event) (*observer.AckResponse, error) {
		i := len(calls)
		calls = append(calls, ev)
		if i < len(outcomes) {
			return outcomes[i].resp, outcomes[i].err
		}
		return &observer.AckResponse{Success: true}, nil
	}, &calls
}

func unavailable() outcome {
	return outcome{err: status.Error(codes.Unavailable, "connection refused")}
}

func newTestSender(call invokeFunc, retries int) (*shardSender, *[]time.Duration, *atomic.Int64) {
	var acked atomic.Int64
	s := newShardSender(senderConfig{Timeout: time.Second, Retries: retries, Backoff: 100 * time.Millisecond}, call, &acked)
	var slept []time.Duration
	s.sleep = func(_ context.Context, d time.Duration) bool {
		slept = append(slept, d)
		return true
	}
	return s, &slept, &acked
}

func sampleEvent() Event {
	return Event{Kind: KindTestBegin, Shard: 1, Req: &events.TestBeginEventRequest{}}
}

func TestDeliverSuccess(t *testing.T) {
	call, calls := script()
	s, slept, acked := newTestSender(call, 3)
	if err := s.deliver(context.Background(), sampleEvent()); err != nil {
		t.Fatal(err)
	}
	if s.res.Acked != 1 || s.res.Retries != 0 || s.res.Drops != 0 || s.res.Rejected != 0 {
		t.Fatalf("result %+v", s.res)
	}
	if len(*calls) != 1 || len(*slept) != 0 || acked.Load() != 1 {
		t.Fatalf("calls=%d slept=%v acked=%d", len(*calls), *slept, acked.Load())
	}
	if len(s.lat) != 1 || len(s.byKind[KindTestBegin]) != 1 {
		t.Fatalf("latency samples: all=%d byKind=%d", len(s.lat), len(s.byKind[KindTestBegin]))
	}
}

func TestDeliverTreatsNilResponseAsSuccess(t *testing.T) {
	call, _ := script(outcome{})
	s, _, _ := newTestSender(call, 3)
	if err := s.deliver(context.Background(), sampleEvent()); err != nil || s.res.Acked != 1 {
		t.Fatalf("err=%v result=%+v", err, s.res)
	}
}

func TestDeliverRetriesTheSameRequestWithDoublingBackoff(t *testing.T) {
	call, calls := script(unavailable(), unavailable())
	s, slept, _ := newTestSender(call, 3)
	ev := sampleEvent()
	if err := s.deliver(context.Background(), ev); err != nil {
		t.Fatal(err)
	}
	if s.res.Acked != 1 || s.res.Retries != 2 || s.res.Drops != 0 {
		t.Fatalf("result %+v", s.res)
	}
	if len(*calls) != 3 {
		t.Fatalf("%d attempts, want 3", len(*calls))
	}
	for i, c := range *calls {
		if c.Req != ev.Req {
			t.Fatalf("attempt %d sent a different request object", i)
		}
	}
	want := []time.Duration{100 * time.Millisecond, 200 * time.Millisecond}
	if len(*slept) != 2 || (*slept)[0] != want[0] || (*slept)[1] != want[1] {
		t.Fatalf("backoff %v, want %v", *slept, want)
	}
	// Only the successful attempt is a latency sample.
	if len(s.lat) != 1 {
		t.Fatalf("%d latency samples", len(s.lat))
	}
}

func TestDeliverDropsAfterRetriesAreExhausted(t *testing.T) {
	always := make([]outcome, 4) // the request and its three retries
	for i := range always {
		always[i] = outcome{err: status.Error(codes.Internal, "boom")}
	}
	call, calls := script(always...)
	s, slept, acked := newTestSender(call, 3)
	if err := s.deliver(context.Background(), sampleEvent()); err != nil {
		t.Fatalf("a dropped request is not an error: %v", err)
	}
	if s.res.Acked != 0 || s.res.Retries != 3 || s.res.Drops != 1 || s.res.Rejected != 0 {
		t.Fatalf("result %+v", s.res)
	}
	if len(*calls) != 4 {
		t.Fatalf("%d attempts, want 1 + 3 retries", len(*calls))
	}
	want := []time.Duration{100 * time.Millisecond, 200 * time.Millisecond, 400 * time.Millisecond}
	if len(*slept) != 3 || (*slept)[0] != want[0] || (*slept)[1] != want[1] || (*slept)[2] != want[2] {
		t.Fatalf("backoff %v, want %v", *slept, want)
	}
	if acked.Load() != 0 || len(s.lat) != 0 {
		t.Fatalf("a dropped request must not count as acked (acked=%d lat=%d)", acked.Load(), len(s.lat))
	}
	if s.firstFailure == nil || !strings.Contains(s.firstFailure.Error(), "test.begin") {
		t.Fatalf("firstFailure = %v", s.firstFailure)
	}
	// Delivery continues with the next event after a drop.
	if err := s.deliver(context.Background(), sampleEvent()); err != nil || s.res.Acked != 1 {
		t.Fatalf("next event: err=%v result=%+v", err, s.res)
	}
}

func TestDeliverDoesNotRetryClientErrorsOrNegativeAcks(t *testing.T) {
	tests := []struct {
		name   string
		out    outcome
		phrase string
	}{
		{"invalid argument", outcome{err: status.Error(codes.InvalidArgument, "bad")}, "bad"},
		{"unauthenticated", outcome{err: status.Error(codes.Unauthenticated, "no token")}, "no token"},
		{"negative ack", outcome{resp: &observer.AckResponse{Success: false, Message: "rejected"}}, "negative ack: rejected"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			call, calls := script(tt.out)
			s, slept, _ := newTestSender(call, 3)
			if err := s.deliver(context.Background(), sampleEvent()); err != nil {
				t.Fatal(err)
			}
			if s.res.Rejected != 1 || s.res.Retries != 0 || s.res.Drops != 0 || s.res.Acked != 0 {
				t.Fatalf("result %+v", s.res)
			}
			if len(*calls) != 1 || len(*slept) != 0 {
				t.Fatalf("calls=%d slept=%v: must not retry", len(*calls), *slept)
			}
			if s.firstFailure == nil || !strings.Contains(s.firstFailure.Error(), tt.phrase) {
				t.Fatalf("firstFailure = %v, want it to mention %q", s.firstFailure, tt.phrase)
			}
		})
	}
}

func TestDeliverCountsDeadlinesAndAppliesThePerCallTimeout(t *testing.T) {
	var attempts int
	call := func(ctx context.Context, ev Event) (*observer.AckResponse, error) {
		attempts++
		if attempts == 1 {
			<-ctx.Done() // the server never answers
			return nil, status.FromContextError(ctx.Err()).Err()
		}
		return &observer.AckResponse{Success: true}, nil
	}
	var acked atomic.Int64
	s := newShardSender(senderConfig{Timeout: 30 * time.Millisecond, Retries: 3, Backoff: time.Millisecond}, call, &acked)
	t0 := time.Now()
	if err := s.deliver(context.Background(), sampleEvent()); err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(t0); elapsed < 30*time.Millisecond || elapsed > 2*time.Second {
		t.Fatalf("elapsed %s: the 30ms deadline was not applied", elapsed)
	}
	if s.timeouts != 1 || s.res.Retries != 1 || s.res.Acked != 1 || s.res.Drops != 0 {
		t.Fatalf("timeouts=%d result=%+v", s.timeouts, s.res)
	}
}

func TestDeliverStopsWhenTheContextIsCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	call := func(ctx context.Context, ev Event) (*observer.AckResponse, error) {
		cancel()
		return nil, status.Error(codes.Canceled, "context canceled")
	}
	s, _, _ := newTestSender(call, 3)
	err := s.deliver(ctx, sampleEvent())
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if s.res.Drops != 0 || s.res.Rejected != 0 || s.res.Retries != 0 {
		t.Fatalf("an interrupted send must not be counted as a drop: %+v", s.res)
	}

	// Cancelled while waiting for the backoff.
	ctx2, cancel2 := context.WithCancel(context.Background())
	call2, _ := script(unavailable())
	s2 := newShardSender(senderConfig{Timeout: time.Second, Retries: 3, Backoff: time.Hour}, call2, nil)
	go func() { time.Sleep(20 * time.Millisecond); cancel2() }()
	if err := s2.deliver(ctx2, sampleEvent()); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled while backing off", err)
	}
}

func TestSleepCtx(t *testing.T) {
	if !sleepCtx(context.Background(), time.Millisecond) {
		t.Fatal("sleepCtx returned false without cancellation")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	t0 := time.Now()
	if sleepCtx(ctx, time.Hour) || time.Since(t0) > time.Second {
		t.Fatal("sleepCtx did not return promptly on a cancelled context")
	}
}

// recordingClient implements only the RPCs the harness uses and records which
// one was called.
type recordingClient struct {
	observer.TestEventCollectorClient
	called string
}

func (r *recordingClient) ack(kind EventKind) (*observer.AckResponse, error) {
	r.called = kind.String()
	return &observer.AckResponse{Success: true}, nil
}

func (r *recordingClient) ReportRunStart(_ context.Context, _ *events.ReportRunStartEventRequest, _ ...grpc.CallOption) (*observer.AckResponse, error) {
	return r.ack(KindRunStart)
}
func (r *recordingClient) ReportSuiteBegin(_ context.Context, _ *events.SuiteBeginEventRequest, _ ...grpc.CallOption) (*observer.AckResponse, error) {
	return r.ack(KindSuiteBegin)
}
func (r *recordingClient) ReportSuiteEnd(_ context.Context, _ *events.SuiteEndEventRequest, _ ...grpc.CallOption) (*observer.AckResponse, error) {
	return r.ack(KindSuiteEnd)
}
func (r *recordingClient) ReportTestBegin(_ context.Context, _ *events.TestBeginEventRequest, _ ...grpc.CallOption) (*observer.AckResponse, error) {
	return r.ack(KindTestBegin)
}
func (r *recordingClient) ReportTestEnd(_ context.Context, _ *events.TestEndEventRequest, _ ...grpc.CallOption) (*observer.AckResponse, error) {
	return r.ack(KindTestEnd)
}
func (r *recordingClient) ReportStepBegin(_ context.Context, _ *events.StepBeginEventRequest, _ ...grpc.CallOption) (*observer.AckResponse, error) {
	return r.ack(KindStepBegin)
}
func (r *recordingClient) ReportStepEnd(_ context.Context, _ *events.StepEndEventRequest, _ ...grpc.CallOption) (*observer.AckResponse, error) {
	return r.ack(KindStepEnd)
}
func (r *recordingClient) ReportTestFailure(_ context.Context, _ *events.TestFailureEventRequest, _ ...grpc.CallOption) (*observer.AckResponse, error) {
	return r.ack(KindTestFailure)
}
func (r *recordingClient) ReportTestError(_ context.Context, _ *events.TestErrorEventRequest, _ ...grpc.CallOption) (*observer.AckResponse, error) {
	return r.ack(KindTestError)
}
func (r *recordingClient) ReportRunEnd(_ context.Context, _ *events.TestRunEndEventRequest, _ ...grpc.CallOption) (*observer.AckResponse, error) {
	return r.ack(KindRunEnd)
}

func TestInvokerMapsEveryEventKindToItsRPC(t *testing.T) {
	spec := mixedSpec()
	spec.RetryFraction, spec.FailFraction = 0.3, 0.7 // failures and errors of every kind
	w := newTestWorkload(t, spec)
	rc := &recordingClient{}
	call := invoker(rc)

	seen := map[EventKind]bool{}
	for sh := range w.Shards {
		err := w.EmitShard(sh, func(ev Event) error {
			rc.called = ""
			resp, err := call(context.Background(), ev)
			if err != nil || !resp.GetSuccess() {
				t.Fatalf("%s: resp=%v err=%v", ev.Kind, resp, err)
			}
			if rc.called != ev.Kind.String() {
				t.Fatalf("%s event went to the %q RPC", ev.Kind, rc.called)
			}
			seen[ev.Kind] = true
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	for k := EventKind(0); k < numKinds; k++ {
		if !seen[k] {
			t.Errorf("the workload never produced a %s event: the mapping is untested", k)
		}
	}
	if _, err := call(context.Background(), Event{Kind: KindStepBegin, Req: &events.HeartbeatEventRequest{}}); err == nil {
		t.Fatal("an unmapped request type must be an error, not silently dropped")
	}
}

// ---------------------------------------------------------------------------
// End to end against an in-memory gRPC server.

type recorded struct {
	kind EventKind
	req  proto.Message
}

// fakeCollector is a minimal ingestion server: it acknowledges everything,
// records what it received per execution and can misbehave on demand.
type fakeCollector struct {
	observer.UnimplementedTestEventCollectorServer

	delay time.Duration
	// behave decides the response to the n-th (1-based) request of an
	// execution; a nil error acknowledges it.
	behave func(ctx context.Context, exec string, n int, kind EventKind) error

	mu          sync.Mutex
	inflight    map[string]int
	maxInflight map[string]int
	calls       map[string][]recorded
	runIDs      map[string]struct{}
}

func newFakeCollector() *fakeCollector {
	return &fakeCollector{
		inflight: map[string]int{}, maxInflight: map[string]int{},
		calls: map[string][]recorded{}, runIDs: map[string]struct{}{},
	}
}

// identify returns the execution id and run id a request carries.
func identify(req proto.Message) (string, string) {
	switch r := req.(type) {
	case *events.ReportRunStartEventRequest:
		return r.GetExecutionId(), r.GetRunId()
	case *events.SuiteBeginEventRequest:
		return r.GetSuite().GetExecutionId(), r.GetSuite().GetRunId()
	case *events.SuiteEndEventRequest:
		return r.GetSuite().GetExecutionId(), r.GetSuite().GetRunId()
	case *events.TestBeginEventRequest:
		return r.GetTestCase().GetExecutionId(), r.GetTestCase().GetRunId()
	case *events.TestEndEventRequest:
		return r.GetTestCase().GetExecutionId(), r.GetTestCase().GetRunId()
	case *events.StepBeginEventRequest:
		return r.GetStep().GetExecutionId(), r.GetStep().GetRunId()
	case *events.StepEndEventRequest:
		return r.GetStep().GetExecutionId(), r.GetStep().GetRunId()
	case *events.TestFailureEventRequest:
		return r.GetExecutionId(), r.GetRunId()
	case *events.TestErrorEventRequest:
		return r.GetExecutionId(), r.GetRunId()
	case *events.TestRunEndEventRequest:
		return r.GetExecutionId(), r.GetRunId()
	}
	return "", ""
}

func (f *fakeCollector) handle(ctx context.Context, kind EventKind, req proto.Message) (*observer.AckResponse, error) {
	exec, run := identify(req)
	f.mu.Lock()
	f.inflight[exec]++
	if f.inflight[exec] > f.maxInflight[exec] {
		f.maxInflight[exec] = f.inflight[exec]
	}
	f.calls[exec] = append(f.calls[exec], recorded{kind, req})
	n := len(f.calls[exec])
	f.runIDs[run] = struct{}{}
	f.mu.Unlock()
	defer func() {
		f.mu.Lock()
		f.inflight[exec]--
		f.mu.Unlock()
	}()

	if f.delay > 0 {
		time.Sleep(f.delay)
	}
	if f.behave != nil {
		if err := f.behave(ctx, exec, n, kind); err != nil {
			return nil, err
		}
	}
	return &observer.AckResponse{Success: true}, nil
}

func (f *fakeCollector) ReportRunStart(ctx context.Context, r *events.ReportRunStartEventRequest) (*observer.AckResponse, error) {
	return f.handle(ctx, KindRunStart, r)
}
func (f *fakeCollector) ReportSuiteBegin(ctx context.Context, r *events.SuiteBeginEventRequest) (*observer.AckResponse, error) {
	return f.handle(ctx, KindSuiteBegin, r)
}
func (f *fakeCollector) ReportSuiteEnd(ctx context.Context, r *events.SuiteEndEventRequest) (*observer.AckResponse, error) {
	return f.handle(ctx, KindSuiteEnd, r)
}
func (f *fakeCollector) ReportTestBegin(ctx context.Context, r *events.TestBeginEventRequest) (*observer.AckResponse, error) {
	return f.handle(ctx, KindTestBegin, r)
}
func (f *fakeCollector) ReportTestEnd(ctx context.Context, r *events.TestEndEventRequest) (*observer.AckResponse, error) {
	return f.handle(ctx, KindTestEnd, r)
}
func (f *fakeCollector) ReportStepBegin(ctx context.Context, r *events.StepBeginEventRequest) (*observer.AckResponse, error) {
	return f.handle(ctx, KindStepBegin, r)
}
func (f *fakeCollector) ReportStepEnd(ctx context.Context, r *events.StepEndEventRequest) (*observer.AckResponse, error) {
	return f.handle(ctx, KindStepEnd, r)
}
func (f *fakeCollector) ReportTestFailure(ctx context.Context, r *events.TestFailureEventRequest) (*observer.AckResponse, error) {
	return f.handle(ctx, KindTestFailure, r)
}
func (f *fakeCollector) ReportTestError(ctx context.Context, r *events.TestErrorEventRequest) (*observer.AckResponse, error) {
	return f.handle(ctx, KindTestError, r)
}
func (f *fakeCollector) ReportRunEnd(ctx context.Context, r *events.TestRunEndEventRequest) (*observer.AckResponse, error) {
	return f.handle(ctx, KindRunEnd, r)
}

// startCollector serves f (and, optionally, a health service) over an
// in-memory listener and returns the dial options and target for send().
func startCollector(t *testing.T, f *fakeCollector, hs *health.Server) *sendFlags {
	t.Helper()
	lis := bufconn.Listen(1 << 20)
	srv := grpc.NewServer()
	observer.RegisterTestEventCollectorServer(srv, f)
	if hs != nil {
		grpc_health_v1.RegisterHealthServer(srv, hs)
	}
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)
	return &sendFlags{
		target:   "passthrough:///bufnet",
		cfg:      senderConfig{Timeout: time.Second, Retries: 3, Backoff: time.Millisecond},
		connect:  5 * time.Second,
		quiet:    true,
		progress: time.Hour,
		dialOpts: []grpc.DialOption{grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return lis.DialContext(ctx)
		})},
	}
}

func kindsOf(calls []recorded) []EventKind {
	out := make([]EventKind, len(calls))
	for i, c := range calls {
		out[i] = c.kind
	}
	return out
}

func TestSendEndToEnd(t *testing.T) {
	spec := mixedSpec()
	w := newTestWorkload(t, spec)
	f := newFakeCollector()
	f.delay = 50 * time.Microsecond // widens the window for overlapping requests
	flags := startCollector(t, f, health.NewServer())

	res, err := send(context.Background(), w, flags, &bytes.Buffer{})
	if err != nil {
		t.Fatal(err)
	}
	planned := w.Counts()
	if res.Planned != planned.Total || res.Acked != planned.Total {
		t.Fatalf("planned=%d acked=%d, want %d", res.Planned, res.Acked, planned.Total)
	}
	if res.Retries != 0 || res.Drops != 0 || res.Rejected != 0 || res.DeadlineExceeded != 0 || res.Aborted {
		t.Fatalf("a healthy server produced %+v", res)
	}
	if res.Schema != sendSchema || res.Spec.RunID != spec.RunID || res.Target != flags.target {
		t.Fatalf("header %q %q %q", res.Schema, res.Spec.RunID, res.Target)
	}
	if res.MsgPerSec <= 0 || res.EndUnixNano <= res.StartUnixNano || res.Seconds <= 0 {
		t.Fatalf("timing: %+v", res)
	}
	if res.LatencyMS.Count != res.Acked || res.LatencyMS.P50 <= 0 || res.LatencyMS.Max < res.LatencyMS.P99 || res.LatencyMS.P99 < res.LatencyMS.P50 {
		t.Fatalf("latency %+v", res.LatencyMS)
	}
	if n := res.ByKind["step.begin"].Count; n != planned.ByKind[KindStepBegin] {
		t.Fatalf("step.begin count %d, want %d", n, planned.ByKind[KindStepBegin])
	}
	for name, n := range res.PlannedByKind {
		if res.ByKind[name].Count != n {
			t.Errorf("%s: sent %d, planned %d", name, res.ByKind[name].Count, n)
		}
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.runIDs) != 1 {
		t.Fatalf("shards used %d run ids, want one shared run id: %v", len(f.runIDs), f.runIDs)
	}
	if _, ok := f.runIDs[spec.RunID]; !ok {
		t.Fatalf("run id %q never seen: %v", spec.RunID, f.runIDs)
	}
	if len(f.calls) != spec.Shards {
		t.Fatalf("server saw %d executions, want %d", len(f.calls), spec.Shards)
	}
	if len(res.Shards) != spec.Shards {
		t.Fatalf("%d shard results", len(res.Shards))
	}
	for i := 0; i < spec.Shards; i++ {
		exec := w.Shards[i].ExecID
		calls := f.calls[exec]
		sc := w.ShardCounts(i)
		if len(calls) != sc.Total {
			t.Errorf("shard %d: server received %d messages, want %d", i, len(calls), sc.Total)
		}
		if f.maxInflight[exec] != 1 {
			t.Errorf("shard %d had up to %d RPCs in flight: a shard must send one at a time", i, f.maxInflight[exec])
		}
		// The shard sends exactly the generated sequence, in order.
		var want []EventKind
		if err := w.EmitShard(i, func(ev Event) error { want = append(want, ev.Kind); return nil }); err != nil {
			t.Fatal(err)
		}
		got := kindsOf(calls)
		if len(got) != len(want) {
			t.Fatalf("shard %d: %d != %d messages", i, len(got), len(want))
		}
		for j := range want {
			if got[j] != want[j] {
				t.Fatalf("shard %d: message %d is %s, want %s", i, j, got[j], want[j])
			}
		}
		if got[0] != KindRunStart || got[len(got)-1] != KindRunEnd {
			t.Errorf("shard %d starts with %s and ends with %s", i, got[0], got[len(got)-1])
		}
		sr := res.Shards[i]
		if sr.ExecutionID != exec || sr.Planned != sc.Total || sr.Acked != sc.Total || sr.Shard != i {
			t.Errorf("shard result %+v", sr)
		}
	}
}

func TestSendRetriesTheSameRequestAfterFailuresAndDeadlines(t *testing.T) {
	spec := presetSpec("w1", 2)
	spec.Tests, spec.Steps = 6, 3
	w := newTestWorkload(t, spec)
	exec0, exec1 := w.Shards[0].ExecID, w.Shards[1].ExecID

	var once sync.Map
	f := newFakeCollector()
	f.behave = func(ctx context.Context, exec string, n int, kind EventKind) error {
		switch {
		case exec == exec1 && n == 5:
			if _, seen := once.LoadOrStore("unavailable", true); !seen {
				return status.Error(codes.Unavailable, "transient")
			}
		case exec == exec0 && n == 9:
			if _, seen := once.LoadOrStore("hang", true); !seen {
				<-ctx.Done() // never answers: the client deadline fires
				return status.FromContextError(ctx.Err()).Err()
			}
		}
		return nil
	}
	flags := startCollector(t, f, health.NewServer())
	flags.cfg.Timeout = 150 * time.Millisecond

	res, err := send(context.Background(), w, flags, &bytes.Buffer{})
	if err != nil {
		t.Fatal(err)
	}
	total := w.Counts().Total
	if res.Acked != total || res.Drops != 0 || res.Rejected != 0 {
		t.Fatalf("acked=%d drops=%d rejected=%d, want %d acked", res.Acked, res.Drops, res.Rejected, total)
	}
	if res.Retries != 2 || res.DeadlineExceeded != 1 {
		t.Fatalf("retries=%d deadline_exceeded=%d, want 2 and 1", res.Retries, res.DeadlineExceeded)
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	for _, tc := range []struct {
		exec string
		n    int // 1-based arrival index of the request that was retried
	}{{exec1, 5}, {exec0, 9}} {
		calls := f.calls[tc.exec]
		first, again := calls[tc.n-1], calls[tc.n]
		if first.kind != again.kind || !proto.Equal(first.req, again.req) {
			t.Errorf("%s: the retry (arrival %d) is not the same request as arrival %d", tc.exec, tc.n+1, tc.n)
		}
	}
	if got, want := len(f.calls[exec0]), w.ShardCounts(0).Total+1; got != want {
		t.Errorf("shard 0: server saw %d requests, want %d (one retried)", got, want)
	}
	if got, want := len(f.calls[exec1]), w.ShardCounts(1).Total+1; got != want {
		t.Errorf("shard 1: server saw %d requests, want %d (one retried)", got, want)
	}
	if f.maxInflight[exec0] != 1 || f.maxInflight[exec1] != 1 {
		t.Errorf("retries overlapped: %v", f.maxInflight)
	}
}

func TestSendDropsAnUndeliverableRequestAndContinues(t *testing.T) {
	spec := presetSpec("w1", 1)
	spec.Tests, spec.Steps = 4, 2
	w := newTestWorkload(t, spec)

	f := newFakeCollector()
	var failing atomic.Int64
	f.behave = func(_ context.Context, _ string, n int, _ EventKind) error {
		// Arrivals 4..7 are one request (arrival 4) and its three retries:
		// the sender gives up on it and goes on with the next one.
		if n >= 4 && n <= 7 {
			failing.Add(1)
			return status.Error(codes.Unavailable, "down")
		}
		return nil
	}
	flags := startCollector(t, f, health.NewServer())

	res, err := send(context.Background(), w, flags, &bytes.Buffer{})
	if err != nil {
		t.Fatal(err)
	}
	total := w.Counts().Total
	if res.Drops != 1 || res.Retries != 3 || res.Acked != total-1 {
		t.Fatalf("drops=%d retries=%d acked=%d, want 1 drop, 3 retries and %d acked", res.Drops, res.Retries, res.Acked, total-1)
	}
	if failing.Load() != 4 {
		t.Fatalf("the request was attempted %d times, want 1 + 3 retries", failing.Load())
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	calls := f.calls[w.Shards[0].ExecID]
	if len(calls) != total+3 {
		t.Fatalf("server saw %d requests, want %d", len(calls), total+3)
	}
	if last := calls[len(calls)-1]; last.kind != KindRunEnd {
		t.Fatalf("sending did not continue to run.end after the drop: last is %s", last.kind)
	}
	if res.Shards[0].Drops != 1 {
		t.Fatalf("shard result %+v", res.Shards[0])
	}
}

func TestSendInterruptedReturnsPartialResult(t *testing.T) {
	spec := presetSpec("w1", 2)
	spec.Tests, spec.Steps = 20, 5
	w := newTestWorkload(t, spec)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f := newFakeCollector()
	var seen atomic.Int64
	f.behave = func(_ context.Context, _ string, _ int, _ EventKind) error {
		if seen.Add(1) == 30 {
			cancel()
		}
		return nil
	}
	flags := startCollector(t, f, health.NewServer())

	res, err := send(ctx, w, flags, &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "interrupted") {
		t.Fatalf("err = %v, want an interruption", err)
	}
	if res == nil || !res.Aborted {
		t.Fatalf("result %+v must be returned and marked aborted", res)
	}
	if res.Acked >= res.Planned || res.Drops != 0 {
		t.Fatalf("acked=%d planned=%d drops=%d", res.Acked, res.Planned, res.Drops)
	}
}

func TestSendWithoutHealthServiceStillWorks(t *testing.T) {
	spec := presetSpec("w3", 1)
	spec.Tests = 3
	w := newTestWorkload(t, spec)
	flags := startCollector(t, newFakeCollector(), nil)
	res, err := send(context.Background(), w, flags, &bytes.Buffer{})
	if err != nil || res.Acked != w.Counts().Total {
		t.Fatalf("err=%v res=%+v", err, res)
	}
}

func TestSendFailsWhenTheServerIsNotServing(t *testing.T) {
	spec := presetSpec("w3", 1)
	spec.Tests = 1
	w := newTestWorkload(t, spec)
	hs := health.NewServer()
	hs.SetServingStatus("", grpc_health_v1.HealthCheckResponse_NOT_SERVING)
	flags := startCollector(t, newFakeCollector(), hs)
	flags.connect = 400 * time.Millisecond

	res, err := send(context.Background(), w, flags, &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "not ready") {
		t.Fatalf("err = %v, want 'ingestion not ready'", err)
	}
	if res != nil {
		t.Fatalf("no result expected before anything was sent, got %+v", res)
	}
}

func TestPrintSendSummary(t *testing.T) {
	w := newTestWorkload(t, presetSpec("w3", 2))
	flags := startCollector(t, newFakeCollector(), health.NewServer())
	res, err := send(context.Background(), w, flags, &bytes.Buffer{})
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := printSendSummary(&out, res); err != nil {
		t.Fatalf("print send summary: %v", err)
	}
	for _, want := range []string{"SEND   run_id=lt-test workload=w3 shards=2 messages=804 (planned 804)", "publish latency ms", "test.begin", "run.end"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("summary lacks %q:\n%s", want, out.String())
		}
	}
}

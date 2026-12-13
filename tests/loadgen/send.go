package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/stanterprise/proto-go/testsystem/v1/observer"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/status"

	events "github.com/stanterprise/proto-go/testsystem/v1/events"
)

const sendSchema = "observer.loadgen.send/v1"

// KindStats is the latency summary of one RPC kind.
type KindStats struct {
	Count   int         `json:"count"`
	Latency Percentiles `json:"latency_ms"`
}

// ShardResult is the outcome of one sequential sender.
type ShardResult struct {
	Shard       int     `json:"shard"`
	ExecutionID string  `json:"execution_id"`
	Planned     int     `json:"planned"`
	Acked       int     `json:"acked"`
	Retries     int     `json:"retries"`
	Drops       int     `json:"drops"`
	Rejected    int     `json:"rejected"`
	Seconds     float64 `json:"seconds"`
}

// SendResult is written by `send --out`; `verify` and `drain` read it back.
type SendResult struct {
	Schema           string               `json:"schema"`
	Spec             Spec                 `json:"spec"`
	Target           string               `json:"target"`
	Planned          int                  `json:"planned"`
	PlannedByKind    map[string]int       `json:"planned_by_kind"`
	Acked            int                  `json:"acked"`
	Retries          int                  `json:"retries"`
	Drops            int                  `json:"drops"`
	Rejected         int                  `json:"rejected"`
	DeadlineExceeded int                  `json:"deadline_exceeded"`
	StartUnixNano    int64                `json:"start_unix_nano"`
	EndUnixNano      int64                `json:"end_unix_nano"`
	Seconds          float64              `json:"seconds"`
	MsgPerSec        float64              `json:"msg_per_s"`
	LatencyMS        Percentiles          `json:"latency_ms"`
	ByKind           map[string]KindStats `json:"by_kind"`
	Shards           []ShardResult        `json:"shards"`
	Aborted          bool                 `json:"aborted"`
}

// invokeFunc performs one ingestion RPC for ev.
type invokeFunc func(ctx context.Context, ev Event) (*observer.AckResponse, error)

// invoker maps an event onto the matching RPC of the collector service.
func invoker(c observer.TestEventCollectorClient) invokeFunc {
	return func(ctx context.Context, ev Event) (*observer.AckResponse, error) {
		switch r := ev.Req.(type) {
		case *events.ReportRunStartEventRequest:
			return c.ReportRunStart(ctx, r)
		case *events.SuiteBeginEventRequest:
			return c.ReportSuiteBegin(ctx, r)
		case *events.SuiteEndEventRequest:
			return c.ReportSuiteEnd(ctx, r)
		case *events.TestBeginEventRequest:
			return c.ReportTestBegin(ctx, r)
		case *events.TestEndEventRequest:
			return c.ReportTestEnd(ctx, r)
		case *events.StepBeginEventRequest:
			return c.ReportStepBegin(ctx, r)
		case *events.StepEndEventRequest:
			return c.ReportStepEnd(ctx, r)
		case *events.TestFailureEventRequest:
			return c.ReportTestFailure(ctx, r)
		case *events.TestErrorEventRequest:
			return c.ReportTestError(ctx, r)
		case *events.TestRunEndEventRequest:
			return c.ReportRunEnd(ctx, r)
		}
		return nil, fmt.Errorf("no RPC for event kind %s (%T)", ev.Kind, ev.Req)
	}
}

// retryable reports whether the reporter retries a call that failed with code.
// The Playwright reporter retries exactly these four.
func retryable(code codes.Code) bool {
	switch code {
	case codes.Unavailable, codes.DeadlineExceeded, codes.Internal, codes.Unknown:
		return true
	}
	return false
}

// senderConfig mirrors the Playwright reporter defaults: a 1000 ms deadline per
// call, 3 retries of the same request with 100/200/400 ms backoff, then drop.
type senderConfig struct {
	Timeout time.Duration
	Retries int
	Backoff time.Duration
}

// shardSender sends the events of one shard strictly one at a time, waiting
// for each acknowledgement, exactly like the reporter's message queue.
type shardSender struct {
	cfg    senderConfig
	call   invokeFunc
	sleep  func(ctx context.Context, d time.Duration) bool
	acked  *atomic.Int64
	lat    []time.Duration
	byKind [numKinds][]time.Duration

	res          ShardResult
	timeouts     int
	firstFailure error
}

func newShardSender(cfg senderConfig, call invokeFunc, acked *atomic.Int64) *shardSender {
	return &shardSender{cfg: cfg, call: call, sleep: sleepCtx, acked: acked}
}

// sleepCtx sleeps for d; it returns false when ctx ends first.
func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}

// deliver sends ev, retrying the very same request. A request that cannot be
// delivered is dropped and counted; delivery then continues with the next
// event. It returns an error only when ctx is cancelled.
func (s *shardSender) deliver(ctx context.Context, ev Event) error {
	for try := 0; ; try++ {
		cctx, cancel := context.WithTimeout(ctx, s.cfg.Timeout)
		t0 := time.Now()
		resp, err := s.call(cctx, ev)
		elapsed := time.Since(t0)
		cancel()

		if err == nil && (resp == nil || resp.Success) {
			s.res.Acked++
			s.lat = append(s.lat, elapsed)
			s.byKind[ev.Kind] = append(s.byKind[ev.Kind], elapsed)
			if s.acked != nil {
				s.acked.Add(1)
			}
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if s.firstFailure == nil {
			cause := err
			if cause == nil {
				cause = fmt.Errorf("negative ack: %s", resp.GetMessage())
			}
			s.firstFailure = fmt.Errorf("%s: %w", ev.Kind, cause)
		}
		code := codes.OK
		if err != nil {
			code = status.Code(err)
		}
		if code == codes.DeadlineExceeded {
			s.timeouts++
		}
		if err == nil || !retryable(code) {
			// A negative acknowledgement or a client error: retrying the same
			// request cannot help.
			s.res.Rejected++
			return nil
		}
		if try >= s.cfg.Retries {
			s.res.Drops++
			return nil
		}
		s.res.Retries++
		if !s.sleep(ctx, s.cfg.Backoff<<uint(try)) {
			return ctx.Err()
		}
	}
}

type sendFlags struct {
	wl       *workloadFlags
	target   string
	cfg      senderConfig
	connect  time.Duration
	out      string
	quiet    bool
	progress time.Duration
	// dialOpts are extra gRPC dial options (tests dial an in-memory server).
	dialOpts []grpc.DialOption
}

func runSend(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("send", flag.ContinueOnError)
	f := &sendFlags{}
	f.wl = addWorkloadFlags(fs, false)
	fs.StringVar(&f.target, "target", envOr("localhost:50051", "INGESTION_ADDR"), "ingestion gRPC address (env INGESTION_ADDR)")
	fs.DurationVar(&f.cfg.Timeout, "rpc-timeout", time.Second, "per-RPC deadline")
	fs.IntVar(&f.cfg.Retries, "rpc-retries", 3, "retries of the same request after a failure or deadline, then the request is dropped")
	fs.DurationVar(&f.cfg.Backoff, "rpc-backoff", 100*time.Millisecond, "first retry backoff; doubles on every retry")
	fs.DurationVar(&f.connect, "connect-timeout", 30*time.Second, "how long to wait for the ingestion server to become ready")
	fs.StringVar(&f.out, "out", "", "write the result JSON to this file")
	fs.BoolVar(&f.quiet, "quiet", false, "no progress lines")
	fs.DurationVar(&f.progress, "progress", 2*time.Second, "progress interval")
	var usageErr error
	fs.Usage = func() {
		_, usageErr = fmt.Fprint(fs.Output(), `usage: loadgen send [flags]

Drives the real ingestion gRPC server as N independent sequential shards: one
goroutine per shard, one awaited RPC at a time, a 1s deadline per RPC, up to 3
retries of the same request, then the request is dropped and counted (the
Playwright reporter semantics). All shards share one run id and each has its own
execution id; every shard sends run.start, its tests and its own run.end.

Workloads:
`+listPresets()+`
flags:
`)
		fs.PrintDefaults()
	}
	if err := parseFlags(fs, args); err != nil {
		return errors.Join(err, usageErr)
	}
	if usageErr != nil {
		return fmt.Errorf("print send usage: %w", usageErr)
	}
	spec, err := f.wl.spec(true)
	if err != nil {
		return err
	}
	w, err := NewWorkload(spec)
	if err != nil {
		return usagef("%v", err)
	}
	res, err := send(ctx, w, f, os.Stderr)
	if res != nil {
		if err := printSendSummary(os.Stdout, res); err != nil {
			return fmt.Errorf("write send summary: %w", err)
		}
		if f.out != "" {
			if werr := writeJSONFile(f.out, res); werr != nil {
				return fmt.Errorf("write %s: %w", f.out, werr)
			}
		}
	}
	return err
}

// send runs the workload against the ingestion server and returns the result
// (also when interrupted).
func send(ctx context.Context, w *Workload, f *sendFlags, logw io.Writer) (*SendResult, error) {
	planned := w.Counts()
	spec := w.Spec
	if _, err := fmt.Fprintf(logw, "send: run_id=%s workload=%s (%s) shards=%d seed=%d -> %s messages\n",
		spec.RunID, spec.Workload, spec.Describe(), spec.Shards, spec.Seed, thousands(planned.Total)); err != nil {
		return nil, fmt.Errorf("write send summary: %w", err)
	}

	conns := make([]*grpc.ClientConn, spec.Shards)
	defer func() {
		for _, c := range conns {
			if c != nil {
				_ = c.Close()
			}
		}
	}()
	clients := make([]observer.TestEventCollectorClient, spec.Shards)
	for i := range conns {
		opts := append([]grpc.DialOption{grpc.WithTransportCredentials(insecure.NewCredentials())}, f.dialOpts...)
		cc, err := grpc.NewClient(f.target, opts...)
		if err != nil {
			return nil, fmt.Errorf("dial %s: %w", f.target, err)
		}
		conns[i] = cc
		clients[i] = observer.NewTestEventCollectorClient(cc)
	}
	if err := warmUp(ctx, conns, f.connect); err != nil {
		return nil, err
	}

	var acked atomic.Int64
	senders := make([]*shardSender, spec.Shards)
	for i := range senders {
		senders[i] = newShardSender(f.cfg, invoker(clients[i]), &acked)
		senders[i].res = ShardResult{Shard: i, ExecutionID: w.Shards[i].ExecID, Planned: w.ShardCounts(i).Total}
	}

	stopProgress := make(chan struct{})
	progressErr := make(chan error, 1)
	var progressDone sync.WaitGroup
	if !f.quiet && f.progress > 0 {
		progressDone.Add(1)
		go func() {
			defer progressDone.Done()
			t := time.NewTicker(f.progress)
			defer t.Stop()
			begin := time.Now()
			for {
				select {
				case <-t.C:
					n := acked.Load()
					if _, err := fmt.Fprintf(logw, "send: %s/%s acked (%.0f msg/s)\n", thousands(int(n)), thousands(planned.Total),
						float64(n)/time.Since(begin).Seconds()); err != nil {
						progressErr <- fmt.Errorf("write send progress: %w", err)
						return
					}
				case <-stopProgress:
					return
				}
			}
		}()
	}

	gate := make(chan struct{})
	shardErrs := make([]error, spec.Shards)
	shardSecs := make([]time.Duration, spec.Shards)
	var wg sync.WaitGroup
	for i := range senders {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-gate
			t0 := time.Now()
			shardErrs[i] = w.EmitShard(i, func(ev Event) error { return senders[i].deliver(ctx, ev) })
			shardSecs[i] = time.Since(t0)
		}(i)
	}
	start := time.Now()
	close(gate)
	wg.Wait()
	end := time.Now()
	close(stopProgress)
	progressDone.Wait()
	select {
	case err := <-progressErr:
		return nil, err
	default:
	}

	res := &SendResult{
		Schema: sendSchema, Spec: spec, Target: f.target,
		Planned: planned.Total, PlannedByKind: map[string]int{},
		StartUnixNano: start.UnixNano(), EndUnixNano: end.UnixNano(),
		Seconds: round(end.Sub(start).Seconds(), 3), ByKind: map[string]KindStats{},
	}
	for k := EventKind(0); k < numKinds; k++ {
		if planned.ByKind[k] > 0 {
			res.PlannedByKind[k.String()] = planned.ByKind[k]
		}
	}
	var all []time.Duration
	var byKind [numKinds][]time.Duration
	for i, s := range senders {
		s.res.Seconds = round(shardSecs[i].Seconds(), 3)
		res.Shards = append(res.Shards, s.res)
		res.Acked += s.res.Acked
		res.Retries += s.res.Retries
		res.Drops += s.res.Drops
		res.Rejected += s.res.Rejected
		res.DeadlineExceeded += s.timeouts
		all = append(all, s.lat...)
		for k := range byKind {
			byKind[k] = append(byKind[k], s.byKind[k]...)
		}
		if s.firstFailure != nil {
			if _, err := fmt.Fprintf(logw, "send: shard %d first failure: %v\n", i, s.firstFailure); err != nil {
				return nil, fmt.Errorf("write shard failure: %w", err)
			}
		}
	}
	for k := range byKind {
		if len(byKind[k]) > 0 {
			res.ByKind[EventKind(k).String()] = KindStats{Count: len(byKind[k]), Latency: summarize(byKind[k])}
		}
	}
	res.LatencyMS = summarize(all)
	if res.Seconds > 0 {
		res.MsgPerSec = round(float64(res.Acked)/end.Sub(start).Seconds(), 1)
	}
	for _, e := range shardErrs {
		if e != nil {
			res.Aborted = true
			return res, fmt.Errorf("send interrupted: %w", e)
		}
	}
	return res, nil
}

// warmUp waits until the server answers its health check on every connection so
// that connection setup is not part of the measured send time.
func warmUp(ctx context.Context, conns []*grpc.ClientConn, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for _, cc := range conns {
		hc := grpc_health_v1.NewHealthClient(cc)
		for {
			cctx, cancel := context.WithTimeout(ctx, 2*time.Second)
			resp, err := hc.Check(cctx, &grpc_health_v1.HealthCheckRequest{}, grpc.WaitForReady(true))
			cancel()
			if err == nil && resp.GetStatus() != grpc_health_v1.HealthCheckResponse_NOT_SERVING {
				break
			}
			if err != nil && status.Code(err) == codes.Unimplemented {
				break // no health service: the first RPC connects
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if time.Now().After(deadline) {
				if err == nil {
					err = errors.New("serving status is NOT_SERVING")
				}
				return fmt.Errorf("ingestion not ready after %s: %w", timeout, err)
			}
			if !sleepCtx(ctx, 200*time.Millisecond) {
				return ctx.Err()
			}
		}
	}
	return nil
}

func printSendSummary(w io.Writer, r *SendResult) error {
	var writeErr error
	write := func(format string, args ...any) {
		if writeErr == nil {
			_, writeErr = fmt.Fprintf(w, format, args...)
		}
	}
	write("SEND   run_id=%s workload=%s shards=%d messages=%s (planned %s)\n",
		r.Spec.RunID, r.Spec.Workload, r.Spec.Shards, thousands(r.Acked), thousands(r.Planned))
	write("SEND   %.2fs  %.0f msg/s  retries=%d drops=%d rejected=%d deadline_exceeded=%d\n",
		r.Seconds, r.MsgPerSec, r.Retries, r.Drops, r.Rejected, r.DeadlineExceeded)
	write("SEND   publish latency ms  p50=%.2f p95=%.2f p99=%.2f max=%.2f\n",
		r.LatencyMS.P50, r.LatencyMS.P95, r.LatencyMS.P99, r.LatencyMS.Max)
	kinds := make([]string, 0, len(r.ByKind))
	for k := range r.ByKind {
		kinds = append(kinds, k)
	}
	sort.Strings(kinds)
	for _, k := range kinds {
		ks := r.ByKind[k]
		write("SEND     %-12s n=%-6d p50=%.2f p99=%.2f max=%.2f\n", k, ks.Count, ks.Latency.P50, ks.Latency.P99, ks.Latency.Max)
	}
	return writeErr
}

// parseFlags parses args; -h/--help is not an error. A parse error has already
// been reported by the flag package (with the usage) when it is returned.
func parseFlags(fs *flag.FlagSet, args []string) error {
	fs.SetOutput(os.Stderr)
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return errHelp
		}
		return errUsagePrinted
	}
	if fs.NArg() > 0 {
		return usagef("unexpected arguments: %v", fs.Args())
	}
	return nil
}

var (
	// errHelp ends a command after it printed its usage on request.
	errHelp = errors.New("help requested")
	// errUsagePrinted ends a command whose flags were rejected and reported.
	errUsagePrinted = errors.New("invalid flags")
)

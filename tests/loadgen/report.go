package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"runtime"
	"strings"
	"time"
)

const resultSchema = "observer.loadtest.result/v1"

// ResultBuild identifies the build under test.
type ResultBuild struct {
	ID    string `json:"id"`
	Dirty bool   `json:"dirty"`
	Src   string `json:"src,omitempty"`
}

// ResultWorkload describes the workload that was run.
type ResultWorkload struct {
	Name          string  `json:"name"`
	Description   string  `json:"description"`
	RunID         string  `json:"run_id"`
	Seed          int64   `json:"seed"`
	Tests         int     `json:"tests"`
	Steps         int     `json:"steps"`
	Depth         int     `json:"depth"`
	PushProb      float64 `json:"push_prob"`
	RetryFraction float64 `json:"retry_fraction"`
	FailFraction  float64 `json:"fail_fraction"`
	Retries       int     `json:"retries"`
	TestsPerSuite int     `json:"tests_per_suite"`
	SuiteEvents   bool    `json:"suite_events"`
	ShardMetadata bool    `json:"shard_metadata"`
	StepBytes     int     `json:"step_bytes"`
}

// ResultRTT is the effective round trip time to the databases as measured by
// the rtt subcommand through the addresses the processors used.
type ResultRTT struct {
	TargetMS     float64 `json:"target_ms"`
	PGMS         float64 `json:"pg_ms,omitempty"`
	MongoMS      float64 `json:"mongo_ms,omitempty"`
	PGDelayMS    float64 `json:"pg_delay_ms_per_direction,omitempty"`
	MongoDelayMS float64 `json:"mongo_delay_ms_per_direction,omitempty"`
}

// ResultSend summarises the send phase.
type ResultSend struct {
	Seconds   float64 `json:"seconds"`
	MsgPerSec float64 `json:"msg_per_s"`
	Acked     int     `json:"acked"`
	Retries   int     `json:"retries"`
	Drops     int     `json:"drops"`
	Rejected  int     `json:"rejected"`
	P50MS     float64 `json:"p50_ms"`
	P95MS     float64 `json:"p95_ms"`
	P99MS     float64 `json:"p99_ms"`
	MaxMS     float64 `json:"max_ms"`
}

// ResultDrain summarises the drain phase.
type ResultDrain struct {
	Seconds           float64 `json:"seconds"`
	ProcessingSeconds float64 `json:"processing_seconds"`
	MsgPerSec         float64 `json:"msg_per_s"`
	TimedOut          bool    `json:"timed_out"`
	Consumers         int     `json:"consumers"`
	Redeliveries      uint64  `json:"redeliveries"`
	PeakRedelivered   int     `json:"peak_redelivered"`
	// StreamMessages is what the stream holds when the drain ended. It exceeds
	// the events sent when the ingestion publishes more than one stream message
	// per event (the run.end fan-out to every partition adds P-1 per run.end).
	StreamMessages uint64 `json:"stream_messages"`
}

// ResultVerify summarises the integrity checks.
type ResultVerify struct {
	Ran                 bool     `json:"ran"`
	OK                  bool     `json:"ok"`
	Pass                int      `json:"pass"`
	Fail                int      `json:"fail"`
	KnownBaselineBug    int      `json:"known_baseline_bug"`
	Skip                int      `json:"skip"`
	SettledAfterSeconds float64  `json:"settled_after_seconds"`
	Failed              []string `json:"failed,omitempty"`
	Known               []string `json:"known,omitempty"`
}

// Result is the one-line record of a load test run.
type Result struct {
	Schema            string         `json:"schema"`
	Timestamp         string         `json:"timestamp"`
	Label             string         `json:"label,omitempty"`
	Build             ResultBuild    `json:"build"`
	Workload          ResultWorkload `json:"workload"`
	Shards            int            `json:"shards"`
	Replicas          int            `json:"replicas"`
	Workers           *int           `json:"workers"`    // PROCESSOR_WORKERS; null = not set (the build's default)
	Partitions        *int           `json:"partitions"` // NATS_PARTITIONS; null = not set (the build's default), 0 = legacy subjects
	Mode              string         `json:"mode"`
	RTT               *ResultRTT     `json:"rtt,omitempty"`
	Messages          int            `json:"messages"`
	Send              ResultSend     `json:"send"`
	Drain             ResultDrain    `json:"drain"`
	ThroughputMsgS    float64        `json:"throughput_msg_s"`
	E2ESeconds        float64        `json:"e2e_seconds"`
	E2EMsgS           float64        `json:"e2e_msg_s"`
	Verify            ResultVerify   `json:"verify"`
	DLQ               uint64         `json:"dlq"`
	ProcessorRestarts int            `json:"processor_restarts"`
	KillAfterSeconds  float64        `json:"kill_after_seconds,omitempty"`
	KillSignal        string         `json:"kill_signal,omitempty"`
	HostCPUs          int            `json:"host_cpus"`
	OK                bool           `json:"ok"`
	Notes             []string       `json:"notes,omitempty"`
}

type reportFlags struct {
	send, drain, verify, rtt string
	buildID, src, mode       string
	dirty                    bool
	replicas, workers        int
	partitions               int
	rttTarget                float64
	pgDelay, mongoDelay      float64
	restarts                 int
	killAfter                float64
	killSignal               string
	label                    string
	results, out             string
	notes                    string
	quiet                    bool
}

func runReport(_ context.Context, args []string) error {
	fs := flag.NewFlagSet("report", flag.ContinueOnError)
	f := &reportFlags{}
	fs.StringVar(&f.send, "send", "", "result file of `send` (required)")
	fs.StringVar(&f.drain, "drain", "", "result file of `drain`")
	fs.StringVar(&f.verify, "verify", "", "summary file of `verify`")
	fs.StringVar(&f.rtt, "rtt", "", "result file of `rtt`")
	fs.StringVar(&f.buildID, "build-id", "unknown", "build under test (git short hash)")
	fs.BoolVar(&f.dirty, "build-dirty", false, "the build had uncommitted changes")
	fs.StringVar(&f.src, "src", "", "source tree the build came from")
	fs.StringVar(&f.mode, "mode", "backlog", "backlog (processors start after the send) or live (processors run during the send)")
	fs.IntVar(&f.replicas, "replicas", 1, "processor processes")
	fs.IntVar(&f.workers, "workers", -1, "PROCESSOR_WORKERS per processor (-1 = not set: the build's default)")
	fs.IntVar(&f.partitions, "partitions", -1, "NATS_PARTITIONS given to ingestion and processors (-1 = not set: the build's default, 0 = legacy subjects)")
	fs.Float64Var(&f.rttTarget, "rtt-target-ms", 0, "requested effective RTT to the databases (0 = none added)")
	fs.Float64Var(&f.pgDelay, "pg-delay-ms", 0, "one-way proxy delay in front of PostgreSQL")
	fs.Float64Var(&f.mongoDelay, "mongo-delay-ms", 0, "one-way proxy delay in front of MongoDB")
	fs.IntVar(&f.restarts, "restarts", 0, "processor restarts performed during the run")
	fs.Float64Var(&f.killAfter, "kill-after", 0, "seconds after which a processor was killed (0 = never)")
	fs.StringVar(&f.killSignal, "kill-signal", "", "signal used to kill the processor")
	fs.StringVar(&f.label, "label", "", "free text label stored in the record")
	fs.StringVar(&f.results, "results", "", "append the JSON line to this file")
	fs.StringVar(&f.out, "out", "", "write the JSON record (indented) to this file")
	fs.StringVar(&f.notes, "notes", "", "semicolon separated notes stored in the record")
	fs.BoolVar(&f.quiet, "quiet", false, "do not print the table")
	var usageErr error
	fs.Usage = func() {
		_, usageErr = fmt.Fprint(fs.Output(), `usage: loadgen report --send send.json [--drain drain.json] [--verify verify.json] [--rtt rtt.json] [flags]

Merges the result files of one run into a table and one JSON line (appended to
--results). Exits 1 when the run is not OK: the drain timed out or a check failed.

flags:
`)
		fs.PrintDefaults()
	}
	if err := parseFlags(fs, args); err != nil {
		return errors.Join(err, usageErr)
	}
	if usageErr != nil {
		return fmt.Errorf("print report usage: %w", usageErr)
	}
	if f.send == "" {
		return usagef("--send is required")
	}
	if f.mode != "backlog" && f.mode != "live" {
		return usagef("--mode must be backlog or live")
	}
	res, err := buildResult(f)
	if err != nil {
		return err
	}
	if !f.quiet {
		if err := printResultTable(os.Stdout, res); err != nil {
			return fmt.Errorf("write report table: %w", err)
		}
	}
	line, err := json.Marshal(res)
	if err != nil {
		return err
	}
	fmt.Println(string(line))
	if f.results != "" {
		if err := appendLine(f.results, line); err != nil {
			return fmt.Errorf("append to %s: %w", f.results, err)
		}
	}
	if f.out != "" {
		if err := writeJSONFile(f.out, res); err != nil {
			return fmt.Errorf("write %s: %w", f.out, err)
		}
	}
	if !res.OK {
		return errFailed
	}
	return nil
}

// appendLine appends line and a newline to path with a single write.
func appendLine(path string, line []byte) error {
	fh, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	if _, err := fh.Write(append(append([]byte(nil), line...), '\n')); err != nil {
		_ = fh.Close()
		return err
	}
	return fh.Close()
}

// buildResult merges the result files into one record.
func buildResult(f *reportFlags) (*Result, error) {
	var send SendResult
	if err := readJSONFile(f.send, &send); err != nil {
		return nil, err
	}
	spec := send.Spec
	res := &Result{
		Schema:    resultSchema,
		Timestamp: time.Now().UTC().Format(time.RFC3339),
		Label:     f.label,
		Build:     ResultBuild{ID: f.buildID, Dirty: f.dirty, Src: f.src},
		Workload: ResultWorkload{
			Name: spec.Workload, Description: spec.Describe(), RunID: spec.RunID, Seed: spec.Seed,
			Tests: spec.Tests, Steps: spec.Steps, Depth: spec.Depth, PushProb: spec.PushProb,
			RetryFraction: spec.RetryFraction, FailFraction: spec.FailFraction, Retries: spec.Retries,
			TestsPerSuite: spec.TestsPerSuite, SuiteEvents: spec.SuiteEvents, ShardMetadata: spec.ShardMetadata,
			StepBytes: spec.StepBytes,
		},
		Shards: spec.Shards, Replicas: f.replicas, Workers: optInt(f.workers), Partitions: optInt(f.partitions), Mode: f.mode,
		Messages: send.Acked,
		Send: ResultSend{
			Seconds: send.Seconds, MsgPerSec: send.MsgPerSec, Acked: send.Acked, Retries: send.Retries,
			Drops: send.Drops, Rejected: send.Rejected, P50MS: send.LatencyMS.P50, P95MS: send.LatencyMS.P95,
			P99MS: send.LatencyMS.P99, MaxMS: send.LatencyMS.Max,
		},
		ProcessorRestarts: f.restarts,
		KillAfterSeconds:  f.killAfter,
		KillSignal:        f.killSignal,
		HostCPUs:          runtime.NumCPU(),
	}
	if f.notes != "" {
		res.Notes = splitNotes(f.notes)
	}
	if send.Aborted {
		res.Notes = append(res.Notes, "send was interrupted")
	}
	if send.Drops > 0 || send.Rejected > 0 {
		res.Notes = append(res.Notes, fmt.Sprintf("sender dropped %d and had %d request(s) rejected", send.Drops, send.Rejected))
	}

	if f.rtt != "" {
		var r RTTResult
		if err := readJSONFile(f.rtt, &r); err != nil {
			return nil, err
		}
		rr := &ResultRTT{TargetMS: f.rttTarget, PGDelayMS: f.pgDelay, MongoDelayMS: f.mongoDelay}
		if r.PG != nil {
			rr.PGMS = r.PG.AvgMS
		}
		if r.Mongo != nil {
			rr.MongoMS = r.Mongo.AvgMS
		}
		res.RTT = rr
	}

	drainOK := false
	if f.drain != "" {
		var d DrainResult
		if err := readJSONFile(f.drain, &d); err != nil {
			return nil, err
		}
		res.Drain = ResultDrain{
			Seconds: d.DrainSeconds, ProcessingSeconds: d.ProcessingSeconds, MsgPerSec: d.MsgPerSec,
			TimedOut: d.TimedOut, Consumers: d.Consumers, Redeliveries: d.Redeliveries, PeakRedelivered: d.PeakRedelivered,
			StreamMessages: d.StreamMessages,
		}
		res.DLQ = d.DLQ
		res.E2ESeconds, res.E2EMsgS = d.E2ESeconds, d.E2EMsgPerSec
		drainOK = !d.TimedOut
		if d.Messages > 0 {
			res.Messages = d.Messages
		}
		switch {
		case d.TimedOut:
		case f.mode == "live":
			res.ThroughputMsgS = d.E2EMsgPerSec
		default:
			res.ThroughputMsgS = d.MsgPerSec
		}
	}

	verifyOK := true
	if f.verify != "" {
		var v VerifySummary
		if err := readJSONFile(f.verify, &v); err != nil {
			return nil, err
		}
		res.Verify = ResultVerify{
			Ran: true, OK: v.OK, Pass: v.Pass, Fail: v.Fail, KnownBaselineBug: v.KnownBaselineBug, Skip: v.Skip,
			SettledAfterSeconds: v.SettledAfterSeconds,
		}
		for _, c := range v.Checks {
			switch c.Status {
			case outFail:
				res.Verify.Failed = append(res.Verify.Failed, c.Name)
			case outKnown:
				res.Verify.Known = append(res.Verify.Known, c.Name)
			}
		}
		verifyOK = v.OK
	}
	res.OK = drainOK && verifyOK && !send.Aborted
	if f.killAfter > 0 && f.restarts == 0 {
		// A crash/restart run that never crashed a processor proves nothing.
		res.Notes = append(res.Notes, fmt.Sprintf("a processor kill was requested after %gs but none was performed (the run ended first)", f.killAfter))
		res.OK = false
	}
	return res, nil
}

func splitNotes(s string) []string {
	var out []string
	for _, n := range strings.Split(s, ";") {
		if n = strings.TrimSpace(n); n != "" {
			out = append(out, n)
		}
	}
	return out
}

// optInt turns the "-1 = not set" flag convention into a nullable JSON value.
func optInt(n int) *int {
	if n < 0 {
		return nil
	}
	return &n
}

// dflt renders a setting that may be unset.
func dflt(p *int) string {
	if p == nil {
		return "default"
	}
	return fmt.Sprint(*p)
}

// partitionsText renders NATS_PARTITIONS: 0 selects the legacy subjects.
func partitionsText(p *int) string {
	if p != nil && *p == 0 {
		return "0 (legacy subjects)"
	}
	return dflt(p)
}

func printResultTable(w io.Writer, r *Result) error {
	var writeErr error
	row := func(key, format string, args ...any) {
		if writeErr == nil {
			_, writeErr = fmt.Fprintf(w, "RESULT %-11s %s\n", key, fmt.Sprintf(format, args...))
		}
	}
	dirty := "clean"
	if r.Build.Dirty {
		dirty = "dirty"
	}
	row("build", "%s (%s)  %s", r.Build.ID, dirty, r.Build.Src)
	row("workload", "%s: %s  seed=%d shards=%d", r.Workload.Name, r.Workload.Description, r.Workload.Seed, r.Shards)
	row("topology", "replicas=%d workers=%s partitions=%s mode=%s", r.Replicas, dflt(r.Workers), partitionsText(r.Partitions), r.Mode)
	if r.RTT != nil {
		extra := ""
		if r.RTT.PGDelayMS > 0 || r.RTT.MongoDelayMS > 0 {
			extra = fmt.Sprintf("  (proxy delay %.2f ms pg / %.2f ms mongo per direction)", r.RTT.PGDelayMS, r.RTT.MongoDelayMS)
		}
		row("rtt", "target %.1f ms, effective pg %.2f ms, mongo %.2f ms%s", r.RTT.TargetMS, r.RTT.PGMS, r.RTT.MongoMS, extra)
	}
	row("messages", "%s", thousands(r.Messages))
	row("send", "%.2f s, %s msg/s, retries=%d drops=%d rejected=%d", r.Send.Seconds, thousands(int(r.Send.MsgPerSec)), r.Send.Retries, r.Send.Drops, r.Send.Rejected)
	row("publish", "latency ms p50=%.2f p95=%.2f p99=%.2f max=%.2f", r.Send.P50MS, r.Send.P95MS, r.Send.P99MS, r.Send.MaxMS)
	if r.Drain.TimedOut {
		row("drain", "TIMED OUT after %.1f s", r.Drain.Seconds)
	} else {
		row("drain", "%.2f s (processing %.2f s), dlq=%d, redeliveries=%d, durables=%d",
			r.Drain.Seconds, r.Drain.ProcessingSeconds, r.DLQ, r.Drain.Redeliveries, r.Drain.Consumers)
		if r.Messages > 0 && r.Drain.StreamMessages > uint64(r.Messages) {
			row("stream", "%s messages for %s events sent (%s more, e.g. run.end fan-out markers)",
				thousands(int(r.Drain.StreamMessages)), thousands(r.Messages),
				thousands(int(r.Drain.StreamMessages)-r.Messages))
		}
		basis := "messages / processing time after the send"
		if r.Mode == "live" {
			basis = "messages / (send start .. drained)"
		}
		row("throughput", "%s msg/s  (%s)", thousands(int(r.ThroughputMsgS)), basis)
		if r.E2ESeconds > 0 {
			row("end-to-end", "%.2f s, %s msg/s", r.E2ESeconds, thousands(int(r.E2EMsgS)))
		}
	}
	if r.Verify.Ran {
		verdict := "OK"
		if !r.Verify.OK {
			verdict = "FAILED"
		}
		row("verify", "%s  pass=%d fail=%d known-baseline-bug=%d skip=%d (settled after %.1f s)",
			verdict, r.Verify.Pass, r.Verify.Fail, r.Verify.KnownBaselineBug, r.Verify.Skip, r.Verify.SettledAfterSeconds)
		if len(r.Verify.Failed) > 0 {
			row("", "failed: %s", strings.Join(r.Verify.Failed, ", "))
		}
		if len(r.Verify.Known) > 0 {
			row("", "known baseline bug: %s", strings.Join(r.Verify.Known, ", "))
		}
	} else {
		row("verify", "not run")
	}
	restarts := fmt.Sprintf("%d processor restart(s)", r.ProcessorRestarts)
	if r.KillAfterSeconds > 0 {
		restarts += fmt.Sprintf(" (SIG%s after %.0f s)", r.KillSignal, r.KillAfterSeconds)
	}
	row("restarts", "%s", restarts)
	row("host", "%d CPUs", r.HostCPUs)
	for _, n := range r.Notes {
		row("note", "%s", n)
	}
	status := "OK"
	if !r.OK {
		status = "FAILED"
	}
	row("status", "%s", status)
	return writeErr
}

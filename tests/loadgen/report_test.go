package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// reportFixture writes result files into a temp dir and returns report flags
// that point at them.
type reportFixture struct {
	t     *testing.T
	dir   string
	flags *reportFlags
}

func newReportFixture(t *testing.T) *reportFixture {
	t.Helper()
	dir := t.TempDir()
	f := &reportFixture{t: t, dir: dir, flags: &reportFlags{mode: "backlog", buildID: "abc1234", replicas: 2, workers: 4, partitions: 8}}
	f.write("send", &f.flags.send, SendResult{
		Schema: sendSchema, Spec: presetSpec("w1", 2), Planned: 2204, Acked: 2204, Seconds: 1.4, MsgPerSec: 1574,
		LatencyMS: Percentiles{P50: 0.5, P95: 1, P99: 2, Max: 9},
	})
	f.write("drain", &f.flags.drain, DrainResult{
		Schema: drainSchema, Messages: 2204, DrainSeconds: 1.8, ProcessingSeconds: 1.5, MsgPerSec: 1469,
		E2ESeconds: 3.2, E2EMsgPerSec: 688, Consumers: 8, Redeliveries: 5, PeakRedelivered: 2, StreamMessages: 2204,
	})
	f.write("verify", &f.flags.verify, VerifySummary{
		Schema: verifySchema, OK: true, Pass: 6, Skip: 1, SettledAfterSeconds: 0.4,
		Checks: []CheckResult{{"a.tests", outPass, ""}},
	})
	return f
}

func (f *reportFixture) write(name string, dst *string, v any) {
	f.t.Helper()
	path := filepath.Join(f.dir, name+".json")
	if err := writeJSONFile(path, v); err != nil {
		f.t.Fatal(err)
	}
	*dst = path
}

func (f *reportFixture) build() *Result {
	f.t.Helper()
	res, err := buildResult(f.flags)
	if err != nil {
		f.t.Fatal(err)
	}
	return res
}

func TestBuildResultBacklogRun(t *testing.T) {
	f := newReportFixture(t)
	f.flags.dirty, f.flags.src, f.flags.label = true, "/tmp/src", "baseline"
	res := f.build()

	if res.Schema != resultSchema || res.Build != (ResultBuild{ID: "abc1234", Dirty: true, Src: "/tmp/src"}) || res.Label != "baseline" {
		t.Fatalf("header: %+v", res)
	}
	if res.Workload.Name != "w1" || res.Workload.RunID != "lt-test" || res.Workload.Tests != 100 || res.Workload.Steps != 10 || res.Workload.Depth != 3 {
		t.Fatalf("workload: %+v", res.Workload)
	}
	if res.Shards != 2 || res.Replicas != 2 || res.Workers == nil || *res.Workers != 4 || res.Partitions == nil || *res.Partitions != 8 || res.Mode != "backlog" {
		t.Fatalf("topology: %+v", res)
	}
	if res.Messages != 2204 || res.Send.Seconds != 1.4 || res.Send.P99MS != 2 || res.Send.P50MS != 0.5 {
		t.Fatalf("send: %+v messages=%d", res.Send, res.Messages)
	}
	if res.ThroughputMsgS != 1469 {
		t.Fatalf("backlog mode throughput must be messages/processing time (1469), got %v", res.ThroughputMsgS)
	}
	if res.E2EMsgS != 688 || res.Drain.ProcessingSeconds != 1.5 || res.Drain.Consumers != 8 || res.Drain.Redeliveries != 5 || res.Drain.PeakRedelivered != 2 {
		t.Fatalf("drain: %+v e2e=%v", res.Drain, res.E2EMsgS)
	}
	if !res.Verify.Ran || !res.Verify.OK || res.Verify.Pass != 6 || res.Verify.Skip != 1 {
		t.Fatalf("verify: %+v", res.Verify)
	}
	if !res.OK || res.HostCPUs < 1 || res.Timestamp == "" {
		t.Fatalf("ok=%v cpus=%d ts=%q", res.OK, res.HostCPUs, res.Timestamp)
	}
	if res.RTT != nil {
		t.Fatalf("no rtt file was given: %+v", res.RTT)
	}
}

func TestBuildResultLiveRunUsesEndToEndThroughput(t *testing.T) {
	f := newReportFixture(t)
	f.flags.mode = "live"
	if res := f.build(); res.ThroughputMsgS != 688 {
		t.Fatalf("live mode throughput must be the end-to-end rate (688), got %v", res.ThroughputMsgS)
	}
}

func TestBuildResultVerdicts(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(f *reportFixture)
		wantOK bool
		check  func(t *testing.T, r *Result)
	}{
		{"all good", func(f *reportFixture) {}, true, nil},
		{"drain timed out", func(f *reportFixture) {
			f.write("drain", &f.flags.drain, DrainResult{Schema: drainSchema, TimedOut: true, DrainSeconds: 600})
		}, false, func(t *testing.T, r *Result) {
			if r.ThroughputMsgS != 0 || !r.Drain.TimedOut {
				t.Fatalf("a timed out drain has no throughput: %+v", r)
			}
		}},
		{"verify failed", func(f *reportFixture) {
			f.write("verify", &f.flags.verify, VerifySummary{OK: false, Pass: 4, Fail: 2, Checks: []CheckResult{
				{"a.tests", outFail, "x"}, {"b.steps", outPass, ""}, {"d.run-stats", outFail, "y"}, {"c.failures-attached", outKnown, "z"},
			}})
		}, false, func(t *testing.T, r *Result) {
			if strings.Join(r.Verify.Failed, ",") != "a.tests,d.run-stats" || strings.Join(r.Verify.Known, ",") != "c.failures-attached" {
				t.Fatalf("failed=%v known=%v", r.Verify.Failed, r.Verify.Known)
			}
		}},
		{"known baseline bug alone does not fail the run", func(f *reportFixture) {
			f.write("verify", &f.flags.verify, VerifySummary{OK: true, Pass: 5, KnownBaselineBug: 1, Checks: []CheckResult{
				{"c.failures-attached", outKnown, "z"},
			}})
		}, true, func(t *testing.T, r *Result) {
			if r.Verify.KnownBaselineBug != 1 || len(r.Verify.Failed) != 0 || len(r.Verify.Known) != 1 {
				t.Fatalf("verify %+v", r.Verify)
			}
		}},
		{"send aborted", func(f *reportFixture) {
			f.write("send", &f.flags.send, SendResult{Spec: presetSpec("w1", 2), Acked: 10, Planned: 2204, Aborted: true})
		}, false, func(t *testing.T, r *Result) {
			if !containsNote(r.Notes, "interrupted") {
				t.Fatalf("notes %v", r.Notes)
			}
		}},
		{"sender dropped requests", func(f *reportFixture) {
			f.write("send", &f.flags.send, SendResult{Spec: presetSpec("w1", 2), Acked: 2200, Planned: 2204, Drops: 3, Rejected: 1})
		}, true, func(t *testing.T, r *Result) {
			if !containsNote(r.Notes, "dropped 3") || !containsNote(r.Notes, "1 request(s) rejected") {
				t.Fatalf("notes %v", r.Notes)
			}
		}},
		{"never drained", func(f *reportFixture) { f.flags.drain = "" }, false, nil},
		{"requested kill was performed", func(f *reportFixture) {
			f.flags.killAfter, f.flags.killSignal, f.flags.restarts = 5, "KILL", 1
		}, true, func(t *testing.T, r *Result) {
			if r.ProcessorRestarts != 1 || containsNote(r.Notes, "kill was requested") {
				t.Fatalf("restarts %d notes %v", r.ProcessorRestarts, r.Notes)
			}
		}},
		{"requested kill never happened", func(f *reportFixture) {
			f.flags.killAfter, f.flags.killSignal = 60, "KILL"
		}, false, func(t *testing.T, r *Result) {
			if !containsNote(r.Notes, "kill was requested after 60s but none was performed") {
				t.Fatalf("notes %v", r.Notes)
			}
		}},
		{"verify not run", func(f *reportFixture) { f.flags.verify = "" }, true, func(t *testing.T, r *Result) {
			if r.Verify.Ran {
				t.Fatalf("verify %+v", r.Verify)
			}
		}},
		{"notes are split", func(f *reportFixture) { f.flags.notes = " a ;; b;" }, true, func(t *testing.T, r *Result) {
			if strings.Join(r.Notes, "|") != "a|b" {
				t.Fatalf("notes %q", r.Notes)
			}
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newReportFixture(t)
			tt.mutate(f)
			res := f.build()
			if res.OK != tt.wantOK {
				t.Fatalf("OK = %v, want %v", res.OK, tt.wantOK)
			}
			if tt.check != nil {
				tt.check(t, res)
			}
		})
	}
}

func containsNote(notes []string, sub string) bool {
	for _, n := range notes {
		if strings.Contains(n, sub) {
			return true
		}
	}
	return false
}

func TestBuildResultRTT(t *testing.T) {
	f := newReportFixture(t)
	f.write("rtt", &f.flags.rtt, RTTResult{Schema: rttSchema, PG: &RTTStats{AvgMS: 3.02}, Mongo: &RTTStats{AvgMS: 2.94}})
	f.flags.rttTarget, f.flags.pgDelay, f.flags.mongoDelay = 3, 1.4, 1.45
	res := f.build()
	want := ResultRTT{TargetMS: 3, PGMS: 3.02, MongoMS: 2.94, PGDelayMS: 1.4, MongoDelayMS: 1.45}
	if res.RTT == nil || *res.RTT != want {
		t.Fatalf("rtt = %+v, want %+v", res.RTT, want)
	}
}

func TestBuildResultReadErrors(t *testing.T) {
	f := newReportFixture(t)
	f.flags.send = filepath.Join(f.dir, "missing.json")
	if _, err := buildResult(f.flags); err == nil {
		t.Fatal("a missing send file must be an error")
	}
	f = newReportFixture(t)
	if err := os.WriteFile(f.flags.drain, []byte("{not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := buildResult(f.flags); err == nil || !strings.Contains(err.Error(), "drain.json") {
		t.Fatalf("a corrupt drain file must name the file: %v", err)
	}
}

func TestResultJSONSchema(t *testing.T) {
	f := newReportFixture(t)
	res := f.build()
	b, err := json.Marshal(res)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"schema", "timestamp", "build", "workload", "shards", "replicas", "workers", "partitions", "mode",
		"messages", "send", "drain", "throughput_msg_s", "verify", "dlq", "processor_restarts", "host_cpus", "ok"} {
		if _, ok := m[key]; !ok {
			t.Errorf("result JSON lacks %q", key)
		}
	}
	send := m["send"].(map[string]any)
	for _, key := range []string{"seconds", "p50_ms", "p99_ms"} {
		if _, ok := send[key]; !ok {
			t.Errorf("send lacks %q", key)
		}
	}
	drain := m["drain"].(map[string]any)
	for _, key := range []string{"seconds", "processing_seconds", "msg_per_s", "timed_out", "consumers", "redeliveries", "peak_redelivered", "stream_messages"} {
		if _, ok := drain[key]; !ok {
			t.Errorf("drain lacks %q", key)
		}
	}
	if bytes.ContainsRune(b, '\n') {
		t.Fatal("the result must be one line")
	}
}

func TestAppendLine(t *testing.T) {
	path := filepath.Join(t.TempDir(), "results.jsonl")
	const writers, each = 16, 10
	var wg sync.WaitGroup
	for i := 0; i < writers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for j := 0; j < each; j++ {
				line, _ := json.Marshal(map[string]any{"writer": i, "n": j, "pad": strings.Repeat("x", 200)})
				if err := appendLine(path, line); err != nil {
					t.Error(err)
				}
			}
		}(i)
	}
	wg.Wait()

	fh, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	registerLoadgenTestCleanup(t, "close report result file", fh.Close)
	lines := 0
	sc := bufio.NewScanner(fh)
	for sc.Scan() {
		var m map[string]any
		if err := json.Unmarshal(sc.Bytes(), &m); err != nil {
			t.Fatalf("interleaved or truncated line %d: %v", lines, err)
		}
		lines++
	}
	if lines != writers*each {
		t.Fatalf("%d lines, want %d", lines, writers*each)
	}
	if err := appendLine(filepath.Join(t.TempDir(), "no", "such", "dir", "x"), []byte("{}")); err == nil {
		t.Fatal("append into a missing directory must fail")
	}
}

func TestPrintResultTable(t *testing.T) {
	f := newReportFixture(t)
	f.write("rtt", &f.flags.rtt, RTTResult{PG: &RTTStats{AvgMS: 3.02}, Mongo: &RTTStats{AvgMS: 2.94}})
	f.flags.rttTarget, f.flags.pgDelay, f.flags.mongoDelay = 3, 1.4, 1.45
	f.flags.restarts, f.flags.killAfter, f.flags.killSignal = 1, 5, "KILL"
	f.flags.notes = "shared host"
	res := f.build()

	var out bytes.Buffer
	if err := printResultTable(&out, res); err != nil {
		t.Fatalf("print result table: %v", err)
	}
	text := out.String()
	for _, want := range []string{
		"RESULT build", "abc1234 (clean)",
		"RESULT workload", "w1:", "shards=2",
		"RESULT topology", "replicas=2 workers=4 partitions=8 mode=backlog",
		"RESULT rtt", "target 3.0 ms, effective pg 3.02 ms, mongo 2.94 ms",
		"RESULT messages    2,204",
		"RESULT send", "RESULT publish", "p99=2.00",
		"RESULT drain", "dlq=0, redeliveries=5, durables=8",
		"RESULT throughput", "1,469 msg/s", "messages / processing time after the send",
		"RESULT end-to-end",
		"RESULT verify", "OK  pass=6",
		"RESULT restarts", "1 processor restart(s) (SIGKILL after 5 s)",
		"RESULT note", "shared host",
		"RESULT status      OK",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("table lacks %q:\n%s", want, text)
		}
	}
	for _, line := range strings.Split(strings.TrimRight(text, "\n"), "\n") {
		if !strings.HasPrefix(line, "RESULT ") {
			t.Errorf("line %q does not start with RESULT", line)
		}
	}
	if strings.Contains(text, "RESULT stream") {
		t.Errorf("the stream holds exactly the events sent, no stream row expected:\n%s", text)
	}
}

// A service that publishes to the stream itself makes it hold more messages
// than were sent; the table says so.
func TestPrintResultTableShowsStreamAmplification(t *testing.T) {
	f := newReportFixture(t)
	f.write("drain", &f.flags.drain, DrainResult{
		Schema: drainSchema, Messages: 2204, DrainSeconds: 1.8, ProcessingSeconds: 1.5, MsgPerSec: 1469, Consumers: 65, StreamMessages: 2330,
	})
	res := f.build()
	if res.Drain.StreamMessages != 2330 {
		t.Fatalf("stream messages = %d", res.Drain.StreamMessages)
	}
	var out bytes.Buffer
	if err := printResultTable(&out, res); err != nil {
		t.Fatalf("print result table: %v", err)
	}
	if want := "RESULT stream      2,330 messages for 2,204 events sent (126 more, e.g. run.end fan-out markers)"; !strings.Contains(out.String(), want) {
		t.Fatalf("table lacks %q:\n%s", want, out.String())
	}
}

func TestPrintResultTableFailureModes(t *testing.T) {
	f := newReportFixture(t)
	f.flags.mode = "live"
	f.write("drain", &f.flags.drain, DrainResult{TimedOut: true, DrainSeconds: 120})
	f.write("verify", &f.flags.verify, VerifySummary{OK: false, Fail: 1, KnownBaselineBug: 1, Checks: []CheckResult{
		{"a.tests", outFail, ""}, {"c.failures-attached", outKnown, ""},
	}})
	var out bytes.Buffer
	if err := printResultTable(&out, f.build()); err != nil {
		t.Fatalf("print result table: %v", err)
	}
	for _, want := range []string{"TIMED OUT after 120.0 s", "FAILED  pass=0 fail=1", "failed: a.tests", "known baseline bug: c.failures-attached", "RESULT status      FAILED"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("table lacks %q:\n%s", want, out.String())
		}
	}

	f = newReportFixture(t)
	f.flags.mode, f.flags.verify = "live", ""
	out.Reset()
	if err := printResultTable(&out, f.build()); err != nil {
		t.Fatalf("print result table: %v", err)
	}
	if !strings.Contains(out.String(), "messages / (send start .. drained)") || !strings.Contains(out.String(), "RESULT verify      not run") {
		t.Fatalf("live table:\n%s", out.String())
	}
}

func TestRunReport(t *testing.T) {
	f := newReportFixture(t)
	results := filepath.Join(f.dir, "results.jsonl")
	out := filepath.Join(f.dir, "record.json")
	args := []string{"--send", f.flags.send, "--drain", f.flags.drain, "--verify", f.flags.verify,
		"--build-id", "abc1234", "--results", results, "--out", out, "--quiet"}

	var err error
	stdout := captureStdout(t, func() { err = runReport(context.Background(), args) })
	if err != nil {
		t.Fatal(err)
	}
	line := strings.TrimSpace(stdout)
	var res Result
	if err := json.Unmarshal([]byte(line), &res); err != nil || !res.OK || res.Build.ID != "abc1234" {
		t.Fatalf("stdout is not the one-line record: %q (%v)", line, err)
	}
	b, err := os.ReadFile(results)
	if err != nil || strings.TrimSpace(string(b)) != line {
		t.Fatalf("results file %q != stdout line (%v)", b, err)
	}
	var rec Result
	if err := readJSONFile(out, &rec); err != nil || rec.Workload.RunID != "lt-test" {
		t.Fatalf("--out record: %+v (%v)", rec, err)
	}

	// A failed run still prints and records, then signals failure.
	f.write("drain", &f.flags.drain, DrainResult{TimedOut: true})
	args[3] = f.flags.drain
	captureStdout(t, func() { err = runReport(context.Background(), args) })
	if !errors.Is(err, errFailed) {
		t.Fatalf("err = %v, want errFailed for a timed out drain", err)
	}
	if b, _ := os.ReadFile(results); strings.Count(string(b), "\n") != 2 {
		t.Fatalf("the failed run was not appended:\n%s", b)
	}

	var ue usageError
	if err := runReport(context.Background(), nil); !errors.As(err, &ue) {
		t.Fatalf("missing --send: %v", err)
	}
	if err := runReport(context.Background(), []string{"--send", f.flags.send, "--mode", "weird"}); !errors.As(err, &ue) {
		t.Fatalf("bad --mode: %v", err)
	}
}

func TestSplitNotesAndDflt(t *testing.T) {
	if got := splitNotes("a; b ;;c "); strings.Join(got, "|") != "a|b|c" {
		t.Fatalf("splitNotes = %q", got)
	}
	if splitNotes("") != nil || splitNotes(" ; ") != nil {
		t.Fatal("blank notes must yield nothing")
	}
	zero, eight := 0, 8
	if dflt(nil) != "default" || dflt(&zero) != "0" || dflt(&eight) != "8" {
		t.Fatalf("dflt: %q %q %q", dflt(nil), dflt(&zero), dflt(&eight))
	}
	if partitionsText(nil) != "default" || partitionsText(&zero) != "0 (legacy subjects)" || partitionsText(&eight) != "8" {
		t.Fatalf("partitionsText: %q %q %q", partitionsText(nil), partitionsText(&zero), partitionsText(&eight))
	}
	if optInt(-1) != nil || optInt(0) == nil || *optInt(0) != 0 || *optInt(7) != 7 {
		t.Fatal("optInt: -1 is unset, 0 is a value")
	}
}

// An unset setting is null in the JSON record, and an explicit 0 partitions
// (the legacy subjects) is not confused with it.
func TestResultNullableTopology(t *testing.T) {
	f := newReportFixture(t)
	f.flags.workers, f.flags.partitions = -1, -1
	res := f.build()
	line, err := json.Marshal(res)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(line, &m); err != nil {
		t.Fatal(err)
	}
	if v, ok := m["workers"]; !ok || v != nil {
		t.Errorf("workers = %v (present=%v), want null", v, ok)
	}
	if v, ok := m["partitions"]; !ok || v != nil {
		t.Errorf("partitions = %v (present=%v), want null", v, ok)
	}

	f.flags.partitions = 0
	res = f.build()
	if res.Partitions == nil || *res.Partitions != 0 {
		t.Fatalf("partitions = %v, want an explicit 0", res.Partitions)
	}
	var out bytes.Buffer
	if err := printResultTable(&out, res); err != nil {
		t.Fatalf("print result table: %v", err)
	}
	if !strings.Contains(out.String(), "partitions=0 (legacy subjects)") {
		t.Fatalf("table:\n%s", out.String())
	}
}

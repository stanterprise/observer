package main

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// treeFixture is one generated attempt with its faithful stored copy.
type treeFixture struct {
	w      *Workload
	t      *TestPlan
	a      *Attempt
	stored []*storedStep
}

func newTreeFixture(t *testing.T, spec Spec) *treeFixture {
	t.Helper()
	w := newTestWorkload(t, spec)
	tp := &w.Tests[0]
	a := w.BuildAttempt(tp, 0)
	return &treeFixture{w: w, t: tp, a: a, stored: storedFromNodes(w, tp, a, a.Roots)}
}

func (f *treeFixture) fresh() []*storedStep { return storedFromNodes(f.w, f.t, f.a, f.a.Roots) }

func (f *treeFixture) compare(stored []*storedStep) TreeReport {
	return compareSteps(f.w, f.t, f.a, stored)
}

func treeSpec() Spec {
	s := presetSpec("w1", 1)
	s.Tests, s.Steps, s.Depth, s.PushProb = 1, 40, 5, 0.6
	return s
}

// firstNested returns the first stored step that has children, and its parent
// slice position.
func firstNested(steps []*storedStep) *storedStep {
	for _, s := range steps {
		if len(s.Steps) > 0 {
			return s
		}
		if n := firstNested(s.Steps); n != nil {
			return n
		}
	}
	return nil
}

func flattenStored(steps []*storedStep) []*storedStep {
	var out []*storedStep
	for _, s := range steps {
		out = append(out, s)
		out = append(out, flattenStored(s.Steps)...)
	}
	return out
}

func TestCompareStepsFaithfulCopy(t *testing.T) {
	f := newTreeFixture(t, treeSpec())
	rep := f.compare(f.stored)
	if !rep.OK() {
		t.Fatalf("faithful copy rejected: %s %v", rep.Summary(), rep.Problems)
	}
	if rep.Total != f.a.Steps || rep.Top != len(f.a.Roots) || rep.MaxDepth != f.a.MaxDepth {
		t.Fatalf("report %+v, generated total=%d top=%d depth=%d", rep, f.a.Steps, len(f.a.Roots), f.a.MaxDepth)
	}
	if f.a.MaxDepth < 3 {
		t.Fatalf("fixture too shallow to be meaningful: depth %d", f.a.MaxDepth)
	}
	if rep.Summary() != "" {
		t.Fatalf("Summary of a faithful copy = %q", rep.Summary())
	}
}

func TestCompareStepsEmpty(t *testing.T) {
	spec := presetSpec("w3", 1)
	spec.Tests = 1
	f := newTreeFixture(t, spec)
	if rep := f.compare(nil); !rep.OK() || rep.Total != 0 || rep.MaxDepth != 0 {
		t.Fatalf("no steps expected, none stored: %+v", rep)
	}
	extra := []*storedStep{{ID: "ghost", Status: "PASSED"}}
	if rep := f.compare(extra); rep.Unexpected != 1 {
		t.Fatalf("a step stored for a test without steps must be unexpected: %+v", rep)
	}
}

func TestCompareStepsDetectsCorruption(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(f *treeFixture, s []*storedStep) []*storedStep
		check  func(r TreeReport) bool
		phrase string
	}{
		{
			"missing leaf",
			func(f *treeFixture, s []*storedStep) []*storedStep {
				all := flattenStored(s)
				victim := all[len(all)-1]
				for _, n := range all {
					for i, c := range n.Steps {
						if c == victim {
							n.Steps = append(n.Steps[:i], n.Steps[i+1:]...)
							return s
						}
					}
				}
				return s[:len(s)-1]
			},
			func(r TreeReport) bool { return r.Missing == 1 },
			"missing",
		},
		{
			"missing subtree",
			func(f *treeFixture, s []*storedStep) []*storedStep {
				n := firstNested(s)
				n.Steps = nil
				return s
			},
			func(r TreeReport) bool { return r.Missing >= 1 },
			"missing",
		},
		{
			"unexpected step",
			func(f *treeFixture, s []*storedStep) []*storedStep {
				n := firstNested(s)
				n.Steps = append(n.Steps, &storedStep{ID: "never-sent", Status: "PASSED", Duration: new(int64)})
				return s
			},
			func(r TreeReport) bool { return r.Unexpected == 1 },
			"unexpected",
		},
		{
			"flattened: nested step stored at top level",
			func(f *treeFixture, s []*storedStep) []*storedStep {
				n := firstNested(s)
				child := n.Steps[0]
				n.Steps = n.Steps[1:]
				return append(s, child)
			},
			func(r TreeReport) bool { return r.Misplaced >= 1 },
			"misplaced",
		},
		{
			"moved below another parent",
			func(f *treeFixture, s []*storedStep) []*storedStep {
				n := firstNested(s)
				child := n.Steps[0]
				n.Steps = n.Steps[1:]
				// Re-parent below the first top-level step (or its sibling).
				host := s[0]
				if host == n {
					host = s[len(s)-1]
				}
				host.Steps = append(host.Steps, child)
				return s
			},
			func(r TreeReport) bool { return r.Misplaced >= 1 },
			"misplaced",
		},
		{
			"wrong parentStepId",
			func(f *treeFixture, s []*storedStep) []*storedStep {
				n := firstNested(s)
				n.Steps[0].ParentStepID = "someone-else"
				return s
			},
			func(r TreeReport) bool { return r.Misplaced == 1 },
			"misplaced",
		},
		{
			"siblings out of begin order",
			func(f *treeFixture, s []*storedStep) []*storedStep {
				if len(s) < 2 {
					t.Fatal("fixture needs two top-level steps")
				}
				s[0], s[1] = s[1], s[0]
				return s
			},
			func(r TreeReport) bool { return r.OrderViolations >= 1 },
			"out of order",
		},
		{
			"unfinished: running status",
			func(f *treeFixture, s []*storedStep) []*storedStep {
				s[0].Status = "RUNNING"
				return s
			},
			func(r TreeReport) bool { return r.Unfinished == 1 },
			"without end data",
		},
		{
			"unfinished: no duration",
			func(f *treeFixture, s []*storedStep) []*storedStep {
				flattenStored(s)[3].Duration = nil
				return s
			},
			func(r TreeReport) bool { return r.Unfinished == 1 },
			"without end data",
		},
		{
			"unfinished: empty status",
			func(f *treeFixture, s []*storedStep) []*storedStep {
				flattenStored(s)[2].Status = ""
				return s
			},
			func(r TreeReport) bool { return r.Unfinished == 1 },
			"without end data",
		},
		{
			"null element",
			func(f *treeFixture, s []*storedStep) []*storedStep {
				return append(s, nil)
			},
			func(r TreeReport) bool { return r.Unexpected == 1 },
			"unexpected",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newTreeFixture(t, treeSpec())
			rep := f.compare(tt.mutate(f, f.fresh()))
			if rep.OK() {
				t.Fatal("corruption not detected")
			}
			if !tt.check(rep) {
				t.Fatalf("unexpected report %+v", rep)
			}
			if !strings.Contains(rep.Summary(), tt.phrase) {
				t.Fatalf("Summary %q lacks %q", rep.Summary(), tt.phrase)
			}
			if len(rep.Problems) == 0 {
				t.Fatal("no example problem reported")
			}
		})
	}
}

func TestCompareStepsDuplicate(t *testing.T) {
	f := newTreeFixture(t, treeSpec())
	s := f.fresh()
	dup := *s[0]
	dup.Steps = nil
	s = append(s, &dup)
	rep := f.compare(s)
	if rep.Duplicates != 1 || rep.OK() || !strings.Contains(rep.Summary(), "duplicate") {
		t.Fatalf("report %+v (%s)", rep, rep.Summary())
	}
}

func TestCompareStepsAttributes(t *testing.T) {
	spec := treeSpec()
	spec.FailFraction, spec.Retries = 1, 1
	attrs := []struct {
		name   string
		mutate func(s *storedStep)
	}{
		{"title", func(s *storedStep) { s.Title += "x" }},
		{"description", func(s *storedStep) { s.Description = "x" }},
		{"category", func(s *storedStep) { s.Category = "other" }},
		{"location", func(s *storedStep) { s.Location = "elsewhere" }},
		{"type", func(s *storedStep) { s.Type = "" }},
		{"workerIndex", func(s *storedStep) { s.WorkerIndex = "9" }},
		{"status", func(s *storedStep) { s.Status = "SKIPPED" }},
		{"duration", func(s *storedStep) { d := *s.Duration + 1; s.Duration = &d }},
		{"startTime", func(s *storedStep) { st := s.StartTime.Add(time.Second); s.StartTime = &st }},
		{"runId", func(s *storedStep) { s.RunID = "other-run" }},
		{"executionId", func(s *storedStep) { s.ExecutionID = "other-exec" }},
		{"retryIndex", func(s *storedStep) { s.RetryIndex = 5 }},
		{"testCaseRunId", func(s *storedStep) { s.TestCaseRunID = "other-test" }},
		{"metadata", func(s *storedStep) { s.Metadata = map[string]any{"apiName": "x"} }},
		{"error", func(s *storedStep) { s.Error = "changed" }},
		{"errors", func(s *storedStep) { s.Errors = nil }},
	}
	for _, at := range attrs {
		t.Run(at.name, func(t *testing.T) {
			f := newTreeFixture(t, spec)
			s := f.fresh()
			// Corrupt the step on the failing chain so that error/errors apply.
			var victim *storedStep
			for _, n := range flattenStored(s) {
				if n.Error != "" {
					victim = n
					break
				}
			}
			if victim == nil {
				t.Fatal("fixture has no failed step")
			}
			at.mutate(victim)
			rep := f.compare(s)
			if rep.FieldMismatches != 1 {
				t.Fatalf("FieldMismatches = %d, want 1 (%v)", rep.FieldMismatches, rep.Problems)
			}
			if len(rep.Problems) == 0 || !strings.Contains(rep.Problems[0], at.name) {
				t.Fatalf("problem %v does not name %q", rep.Problems, at.name)
			}
		})
	}
}

// The test case id may be stored plain or prefixed with the run id.
func TestCompareStepsAcceptsBothTestCaseRunIDForms(t *testing.T) {
	f := newTreeFixture(t, treeSpec())
	s := f.fresh()
	for _, n := range flattenStored(s) {
		n.TestCaseRunID = f.w.Spec.RunID + "-" + f.t.ID
	}
	if rep := f.compare(s); !rep.OK() {
		t.Fatalf("prefixed testCaseRunId rejected: %s", rep.Summary())
	}
}

// Mongo keeps millisecond precision.
func TestCompareStepsStartTimeMillisecondPrecision(t *testing.T) {
	f := newTreeFixture(t, treeSpec())
	s := f.fresh()
	for _, n := range flattenStored(s) {
		st := n.StartTime.Add(900 * time.Microsecond)
		n.StartTime = &st
	}
	if rep := f.compare(s); !rep.OK() {
		t.Fatalf("sub-millisecond difference rejected: %s", rep.Summary())
	}
}

// A subtree below an unexpected step is not blamed on its (unknown) parent.
func TestCompareStepsUnknownParentSubtree(t *testing.T) {
	f := newTreeFixture(t, treeSpec())
	s := f.fresh()
	moved := s[len(s)-1]
	s = s[:len(s)-1]
	ghost := &storedStep{ID: "ghost", Status: "PASSED", Duration: new(int64), Steps: []*storedStep{moved}}
	s = append(s, ghost)
	rep := f.compare(s)
	if rep.Unexpected != 1 || rep.Misplaced != 0 {
		t.Fatalf("report %+v", rep)
	}
}

func TestParseSteps(t *testing.T) {
	f := newTreeFixture(t, treeSpec())
	raw, err := json.Marshal(f.stored)
	if err != nil {
		t.Fatal(err)
	}
	got, err := parseSteps(raw)
	if err != nil {
		t.Fatal(err)
	}
	if rep := f.compare(got); !rep.OK() {
		t.Fatalf("JSON round trip lost information: %s", rep.Summary())
	}
	for _, empty := range []string{"", "  ", "null", "[]", " [] \n"} {
		steps, err := parseSteps([]byte(empty))
		if err != nil || len(steps) != 0 {
			t.Fatalf("parseSteps(%q) = %v, %v; want no steps", empty, steps, err)
		}
	}
	if _, err := parseSteps([]byte(`{"not":"an array"}`)); err == nil {
		t.Fatal("an object is not a steps array")
	}
	if _, err := parseSteps([]byte(`[{"id":`)); err == nil {
		t.Fatal("truncated JSON must fail")
	}
}

// The wire format the processor stores (StepDocument): camel case keys,
// nanosecond duration, RFC 3339 start time, nested "steps".
func TestParseStepsStoredShape(t *testing.T) {
	raw := `[{"id":"a","runId":"r","executionId":"e","testCaseRunId":"t1","title":"T","startTime":"2023-11-14T22:13:20.007Z",
	  "duration":1500000,"type":"action","workerIndex":"3","status":"PASSED","category":"pw:api","location":"f.ts:1:2",
	  "metadata":{"apiName":"locator.click"},"steps":[{"id":"b","parentStepId":"a","status":"FAILED","duration":5,"error":"boom","errors":["boom"],"retryIndex":2}]}]`
	steps, err := parseSteps([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	if len(steps) != 1 || len(steps[0].Steps) != 1 {
		t.Fatalf("decoded %+v", steps)
	}
	a, b := steps[0], steps[0].Steps[0]
	if a.ID != "a" || *a.Duration != 1_500_000 || a.StartTime.UnixMilli() != 1700000000007 || a.WorkerIndex != "3" || a.Metadata["apiName"] != "locator.click" {
		t.Fatalf("parent decoded as %+v", a)
	}
	if b.ParentStepID != "a" || b.RetryIndex != 2 || b.Error != "boom" || len(b.Errors) != 1 {
		t.Fatalf("child decoded as %+v", b)
	}
}

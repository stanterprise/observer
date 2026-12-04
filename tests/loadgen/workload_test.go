package main

import (
	"bytes"
	"fmt"
	"strings"
	"testing"

	"github.com/stanterprise/proto-go/testsystem/v1/common"
	"github.com/stanterprise/proto-go/testsystem/v1/entities"
	events "github.com/stanterprise/proto-go/testsystem/v1/events"
	"google.golang.org/protobuf/proto"
)

// The baseline of the performance plan (section 2) was measured with exactly
// these message counts; the presets must reproduce them with two shards so that
// results stay comparable.
func TestPresetMessageCounts(t *testing.T) {
	tests := []struct {
		preset string
		shards int
		want   int
	}{
		{"w1", 2, 2204},
		{"w2", 2, 8012},
		{"w3", 2, 804},
		{"w1", 1, 2202},
		{"w1", 4, 2208},
		{"w2", 1, 8010},
		{"w3", 3, 806},
		{"heavy", 1, 40004},
	}
	for _, tt := range tests {
		t.Run(fmt.Sprintf("%s/%d", tt.preset, tt.shards), func(t *testing.T) {
			w := newTestWorkload(t, presetSpec(tt.preset, tt.shards))
			if got := w.Counts().Total; got != tt.want {
				t.Fatalf("Counts().Total = %d, want %d", got, tt.want)
			}
			p := presets[tt.preset]
			// run.start + run.end per shard, test.begin/end per test and
			// step.begin/end per step.
			if formula := p.Tests*(2+2*p.Steps) + 2*tt.shards; formula != tt.want {
				t.Fatalf("formula %d != %d", formula, tt.want)
			}
			plan, err := planWorkload(w.Spec)
			if err != nil {
				t.Fatal(err)
			}
			if plan.Messages != tt.want {
				t.Fatalf("plan.Messages = %d, want %d", plan.Messages, tt.want)
			}
		})
	}
}

// Counts is computed without generating trees; it must agree with what
// EmitShard really emits, for every feature combination.
func TestCountsMatchEmission(t *testing.T) {
	specs := map[string]Spec{
		"w1":    presetSpec("w1", 2),
		"w3":    presetSpec("w3", 2),
		"mixed": mixedSpec(),
		"flaky": func() Spec {
			s := presetSpec("w1", 3)
			s.RetryFraction = 0.3
			return s
		}(),
		"failing3": func() Spec {
			s := presetSpec("w1", 1)
			s.FailFraction = 0.5
			s.Retries = 3
			return s
		}(),
		"more shards than tests": func() Spec {
			s := presetSpec("w1", 8)
			s.Tests = 3
			return s
		}(),
		"no tests": func() Spec {
			s := presetSpec("w1", 2)
			s.Tests = 0
			return s
		}(),
	}
	for name, spec := range specs {
		t.Run(name, func(t *testing.T) {
			w := newTestWorkload(t, spec)
			var got Counts
			for sh := range w.Shards {
				var per Counts
				err := w.EmitShard(sh, func(ev Event) error {
					per.add(ev.Kind, 1)
					return nil
				})
				if err != nil {
					t.Fatal(err)
				}
				if want := w.ShardCounts(sh); per != want {
					t.Fatalf("shard %d: emitted %+v, ShardCounts %+v", sh, per, want)
				}
				got.merge(per)
			}
			if want := w.Counts(); got != want {
				t.Fatalf("emitted %+v, Counts %+v", got, want)
			}
		})
	}
}

func TestEmitShardStopsOnError(t *testing.T) {
	w := newTestWorkload(t, presetSpec("w1", 2))
	n := 0
	stop := fmt.Errorf("stop")
	err := w.EmitShard(0, func(Event) error {
		n++
		if n == 5 {
			return stop
		}
		return nil
	})
	if err != stop || n != 5 {
		t.Fatalf("err=%v after %d events, want the stop error after 5", err, n)
	}
}

// Same seed, same bytes; another seed, another workload.
func TestDeterminism(t *testing.T) {
	encode := func(spec Spec) []byte {
		w := newTestWorkload(t, spec)
		var buf bytes.Buffer
		for sh := range w.Shards {
			if err := w.EmitShard(sh, func(ev Event) error {
				b, err := proto.MarshalOptions{Deterministic: true}.Marshal(ev.Req)
				if err != nil {
					return err
				}
				fmt.Fprintf(&buf, "%d %s %d\n", ev.Shard, ev.Kind, len(b))
				buf.Write(b)
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		}
		return buf.Bytes()
	}
	for _, spec := range []Spec{presetSpec("w1", 2), presetSpec("w2", 2), mixedSpec()} {
		a, b := encode(spec), encode(spec)
		if !bytes.Equal(a, b) {
			t.Fatalf("%s: two generations with the same seed differ", spec.Workload)
		}
		other := spec
		other.Seed++
		if spec.Steps > 0 && bytes.Equal(a, encode(other)) {
			t.Fatalf("%s: a different seed generated the same events", spec.Workload)
		}
	}
}

// The expectation model (BuildAttempt) is what verify compares against, so it
// must not depend on the order or timing of calls.
func TestBuildAttemptIsPure(t *testing.T) {
	w := newTestWorkload(t, mixedSpec())
	for i := range w.Tests {
		tp := &w.Tests[i]
		for k := 0; k < tp.Attempts; k++ {
			a, b := w.BuildAttempt(tp, k), w.BuildAttempt(tp, k)
			if len(a.Events) != len(b.Events) || a.Steps != b.Steps || a.MaxDepth != b.MaxDepth {
				t.Fatalf("%s attempt %d differs between builds", tp.ID, k)
			}
			for j := range a.Events {
				x, y := a.Events[j], b.Events[j]
				if x.Begin != y.Begin || x.Node.ID != y.Node.ID || x.Node.Title != y.Node.Title ||
					x.Node.Duration != y.Node.Duration || x.Node.Description != y.Node.Description {
					t.Fatalf("%s attempt %d event %d differs between builds", tp.ID, k, j)
				}
			}
		}
	}
}

func countNodes(nodes []*StepNode) (total, maxDepth int) {
	for _, n := range nodes {
		total++
		if n.Depth > maxDepth {
			maxDepth = n.Depth
		}
		c, d := countNodes(n.Children)
		total += c
		if d > maxDepth {
			maxDepth = d
		}
	}
	return total, maxDepth
}

func TestStepTreeShape(t *testing.T) {
	tests := []struct {
		name         string
		spec         Spec
		wantMaxDepth int // 0: only an upper bound is checked
	}{
		{"w1", presetSpec("w1", 2), 3},
		{"w2", presetSpec("w2", 2), 8},
		{"heavy default", presetSpec("heavy", 1), 30},
		{"deep", func() Spec {
			s := presetSpec("heavy", 1)
			s.Steps, s.Depth = 2000, 100
			return s
		}(), 100},
		{"depth larger than steps", func() Spec {
			s := presetSpec("w1", 1)
			s.Steps, s.Depth = 5, 50
			return s
		}(), 5},
		{"flat", func() Spec {
			s := presetSpec("w1", 1)
			s.Depth = 1
			return s
		}(), 1},
		{"no pushes after the spine", func() Spec {
			s := presetSpec("w2", 1)
			s.PushProb = 0
			return s
		}(), 8},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := newTestWorkload(t, tt.spec)
			for i := range w.Tests {
				tp := &w.Tests[i]
				a := w.BuildAttempt(tp, 0)
				if a.Steps != tt.spec.Steps {
					t.Fatalf("%s: %d steps, want %d", tp.ID, a.Steps, tt.spec.Steps)
				}
				if len(a.Events) != 2*tt.spec.Steps {
					t.Fatalf("%s: %d step events, want %d", tp.ID, len(a.Events), 2*tt.spec.Steps)
				}
				total, depth := countNodes(a.Roots)
				if total != tt.spec.Steps {
					t.Fatalf("%s: tree holds %d nodes, want %d", tp.ID, total, tt.spec.Steps)
				}
				if depth != a.MaxDepth || depth > tt.spec.Depth {
					t.Fatalf("%s: tree depth %d, MaxDepth %d, limit %d", tp.ID, depth, a.MaxDepth, tt.spec.Depth)
				}
				if tt.wantMaxDepth > 0 && depth != tt.wantMaxDepth {
					t.Fatalf("%s: depth %d, want %d", tp.ID, depth, tt.wantMaxDepth)
				}
				if i == 2 { // a few tests are enough
					break
				}
			}
		})
	}
}

// A2 asks for a depth above 90; the generator must be able to produce it.
func TestDepthAboveNinety(t *testing.T) {
	spec := presetSpec("heavy", 1)
	spec.Steps, spec.Depth = 400, 120
	w := newTestWorkload(t, spec)
	a := w.BuildAttempt(&w.Tests[0], 0)
	if a.MaxDepth != 120 {
		t.Fatalf("MaxDepth = %d, want 120", a.MaxDepth)
	}
}

// Step events nest properly: a step begins after its parent began, ends before
// its parent ends, and Seq is the begin order.
func TestStepEventsAreWellNested(t *testing.T) {
	w := newTestWorkload(t, presetSpec("w2", 1))
	a := w.BuildAttempt(&w.Tests[0], 0)
	open := map[string]bool{}
	var stack []*StepNode
	seq := 0
	for _, ev := range a.Events {
		n := ev.Node
		if ev.Begin {
			if n.Seq != seq {
				t.Fatalf("step %s has Seq %d, want %d", n.ID, n.Seq, seq)
			}
			seq++
			if n.ParentID != "" && !open[n.ParentID] {
				t.Fatalf("step %s begins while its parent %s is not open", n.ID, n.ParentID)
			}
			if want := len(stack) + 1; n.Depth != want {
				t.Fatalf("step %s depth %d, want %d", n.ID, n.Depth, want)
			}
			open[n.ID] = true
			stack = append(stack, n)
			continue
		}
		if len(stack) == 0 || stack[len(stack)-1] != n {
			t.Fatalf("step %s ends out of order", n.ID)
		}
		stack = stack[:len(stack)-1]
		open[n.ID] = false
	}
	if len(stack) != 0 {
		t.Fatalf("%d steps never ended", len(stack))
	}
	// Children are in begin order.
	var check func(nodes []*StepNode)
	check = func(nodes []*StepNode) {
		for i := 1; i < len(nodes); i++ {
			if nodes[i-1].Seq >= nodes[i].Seq {
				t.Fatalf("siblings %s, %s are not in begin order", nodes[i-1].ID, nodes[i].ID)
			}
		}
		for _, n := range nodes {
			check(n.Children)
		}
	}
	check(a.Roots)
}

func TestClassAssignment(t *testing.T) {
	tests := []struct {
		name                 string
		retry, fail          float64
		tests, retries       int
		wantFlaky, wantFail  int
		wantAttempts         int
		wantRun              string
		wantFailed, wantFlak int // run_stats
	}{
		{"all passing", 0, 0, 100, 1, 0, 0, 100, "PASSED", 0, 0},
		{"flaky only", 0.1, 0, 100, 1, 10, 0, 110, "PASSED", 0, 10},
		{"failing only", 0, 0.1, 100, 2, 0, 10, 120, "FAILED", 10, 0},
		{"both", 0.2, 0.3, 100, 1, 20, 30, 150, "FAILED", 30, 20},
		{"rounding", 0.25, 0, 10, 1, 3, 0, 13, "PASSED", 0, 3},
		{"overlap is capped", 0.7, 0.3, 10, 1, 7, 3, 20, "FAILED", 3, 7},
		{"no retries allowed for failing", 0, 0.5, 10, 0, 0, 5, 10, "FAILED", 5, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			spec := presetSpec("w1", 2)
			spec.Tests, spec.RetryFraction, spec.FailFraction, spec.Retries = tt.tests, tt.retry, tt.fail, tt.retries
			w := newTestWorkload(t, spec)
			var flaky, failing, attempts int
			for i := range w.Tests {
				tp := &w.Tests[i]
				attempts += tp.Attempts
				switch tp.Class {
				case ClassFlaky:
					flaky++
					if tp.Attempts != 2 || tp.Final != statusFlaky {
						t.Fatalf("flaky test %+v", *tp)
					}
					if w.attemptStatus(tp, 0) != statusFailed || w.attemptStatus(tp, 1) != statusPassed {
						t.Fatalf("flaky test %s: attempts must fail then pass", tp.ID)
					}
				case ClassFailing:
					failing++
					if tp.Attempts != tt.retries+1 || tp.Final != statusFailed {
						t.Fatalf("failing test %+v", *tp)
					}
					for k := 0; k < tp.Attempts; k++ {
						if w.attemptStatus(tp, k) != statusFailed {
							t.Fatalf("failing test %s attempt %d must fail", tp.ID, k)
						}
					}
				default:
					if tp.Attempts != 1 || tp.Final != statusPassed {
						t.Fatalf("passing test %+v", *tp)
					}
				}
			}
			if flaky != tt.wantFlaky || failing != tt.wantFail || attempts != tt.wantAttempts {
				t.Fatalf("flaky=%d failing=%d attempts=%d, want %d/%d/%d", flaky, failing, attempts, tt.wantFlaky, tt.wantFail, tt.wantAttempts)
			}
			if got := w.RunFinal(); got != tt.wantRun {
				t.Fatalf("RunFinal = %s, want %s", got, tt.wantRun)
			}
			st := w.ExpectedStats()
			if st.Total != tt.tests || st.Failed != tt.wantFailed || st.Flaky != tt.wantFlak || st.Passed != tt.tests-tt.wantFailed-tt.wantFlak {
				t.Fatalf("ExpectedStats = %s", st)
			}
		})
	}
}

// The seeded shuffle chooses the same tests every time and other tests for
// another seed.
func TestClassSelectionIsSeeded(t *testing.T) {
	spec := presetSpec("w1", 2)
	spec.RetryFraction, spec.FailFraction = 0.2, 0.2
	pick := func(seed int64) string {
		spec.Seed = seed
		var b strings.Builder
		for _, c := range assignClasses(spec) {
			b.WriteString(c.String()[:1])
		}
		return b.String()
	}
	first, again, other := pick(1), pick(1), pick(2)
	if first != again {
		t.Fatal("the same seed selected different tests")
	}
	if first == other {
		t.Fatal("different seeds selected the same tests")
	}
}

func TestShardAndSuiteAssignment(t *testing.T) {
	spec := mixedSpec()
	w := newTestWorkload(t, spec)
	seen := map[int]bool{}
	for si := range w.Shards {
		sh := &w.Shards[si]
		if sh.ExecID == "" || (si > 0 && sh.ExecID == w.Shards[si-1].ExecID) {
			t.Fatalf("shard %d needs its own execution id, got %q", si, sh.ExecID)
		}
		if len(sh.Suites) == 0 {
			t.Fatalf("shard %d has no suite (run.start requires one)", si)
		}
		inSuites := 0
		for _, su := range sh.Suites {
			if len(su.Tests) > spec.TestsPerSuite {
				t.Fatalf("suite %s holds %d tests, limit %d", su.ID, len(su.Tests), spec.TestsPerSuite)
			}
			for _, ti := range su.Tests {
				inSuites++
				if w.Tests[ti].SuiteID != su.ID || w.Tests[ti].Shard != si || w.Tests[ti].ExecID != sh.ExecID {
					t.Fatalf("test %s is wired to %s/%s/shard %d, expected %s/%s/shard %d",
						w.Tests[ti].ID, w.Tests[ti].SuiteID, w.Tests[ti].ExecID, w.Tests[ti].Shard, su.ID, sh.ExecID, si)
				}
				if seen[ti] {
					t.Fatalf("test %d is in two suites", ti)
				}
				seen[ti] = true
			}
		}
		if inSuites != len(sh.Tests) {
			t.Fatalf("shard %d: %d tests in suites, %d in the shard", si, inSuites, len(sh.Tests))
		}
	}
	if len(seen) != spec.Tests {
		t.Fatalf("%d tests assigned, want %d", len(seen), spec.Tests)
	}
	ids := map[string]bool{}
	for si := range w.Shards {
		for _, su := range w.Shards[si].Suites {
			if ids[su.ID] {
				t.Fatalf("suite id %s is not unique", su.ID)
			}
			ids[su.ID] = true
		}
	}

	t.Run("default is one suite per shard", func(t *testing.T) {
		w := newTestWorkload(t, presetSpec("w1", 2))
		for si := range w.Shards {
			if len(w.Shards[si].Suites) != 1 {
				t.Fatalf("shard %d has %d suites", si, len(w.Shards[si].Suites))
			}
		}
	})
	t.Run("a shard without tests keeps a suite", func(t *testing.T) {
		s := presetSpec("w1", 4)
		s.Tests = 2
		w := newTestWorkload(t, s)
		for si := range w.Shards {
			if len(w.Shards[si].Suites) != 1 {
				t.Fatalf("shard %d has %d suites", si, len(w.Shards[si].Suites))
			}
		}
		if len(w.Shards[3].Tests) != 0 {
			t.Fatal("shard 3 should have no tests")
		}
	})
}

// Everything a Playwright reporter sends for one shard, in order.
func TestEmittedEventSequence(t *testing.T) {
	spec := mixedSpec()
	w := newTestWorkload(t, spec)
	for sh := range w.Shards {
		var evs []Event
		if err := w.EmitShard(sh, func(ev Event) error { evs = append(evs, ev); return nil }); err != nil {
			t.Fatal(err)
		}
		if evs[0].Kind != KindRunStart || evs[len(evs)-1].Kind != KindRunEnd {
			t.Fatalf("shard %d must start with run.start and end with run.end", sh)
		}
		start := evs[0].Req.(*events.ReportRunStartEventRequest)
		if start.RunId != spec.RunID || start.ExecutionId != w.Shards[sh].ExecID || len(start.TestSuites) == 0 {
			t.Fatalf("shard %d run.start: run=%q exec=%q suites=%d", sh, start.RunId, start.ExecutionId, len(start.TestSuites))
		}
		if start.Metadata["shard.current"] != fmt.Sprint(sh+1) || start.Metadata["shard.total"] != fmt.Sprint(spec.Shards) {
			t.Fatalf("shard %d metadata %v", sh, start.Metadata)
		}
		listed := 0
		for _, su := range start.TestSuites {
			listed += len(su.TestCases)
		}
		if listed != len(w.Shards[sh].Tests) || int(start.TotalTests) != listed {
			t.Fatalf("shard %d run.start lists %d tests (total_tests=%d), shard has %d", sh, listed, start.TotalTests, len(w.Shards[sh].Tests))
		}
		end := evs[len(evs)-1].Req.(*events.TestRunEndEventRequest)
		if end.RunId != spec.RunID || end.ExecutionId != w.Shards[sh].ExecID || end.FinalStatus.String() != w.Shards[sh].Final {
			t.Fatalf("shard %d run.end %v, want exec %s status %s", sh, end, w.Shards[sh].ExecID, w.Shards[sh].Final)
		}

		// Suite events bracket their tests; attempts are contiguous.
		openSuite := ""
		var current *entities.TestCaseRun
		openSteps := 0
		for _, ev := range evs[1 : len(evs)-1] {
			switch r := ev.Req.(type) {
			case *events.SuiteBeginEventRequest:
				if openSuite != "" {
					t.Fatalf("suite %s begins inside %s", r.Suite.Id, openSuite)
				}
				openSuite = r.Suite.Id
			case *events.SuiteEndEventRequest:
				if openSuite != r.Suite.Id {
					t.Fatalf("suite %s ends but %s is open", r.Suite.Id, openSuite)
				}
				openSuite = ""
			case *events.TestBeginEventRequest:
				if openSuite == "" || current != nil || openSteps != 0 {
					t.Fatalf("test.begin of %s outside a suite or inside another test", r.TestCase.Id)
				}
				if r.TestCase.TestSuiteId != openSuite || r.TestCase.ExecutionId != w.Shards[sh].ExecID {
					t.Fatalf("test %s in suite %q exec %q, want %q %q", r.TestCase.Id, r.TestCase.TestSuiteId, r.TestCase.ExecutionId, openSuite, w.Shards[sh].ExecID)
				}
				current = r.TestCase
			case *events.StepBeginEventRequest:
				if current == nil {
					t.Fatal("step.begin outside a test")
				}
				if r.Step.RetryIndex != current.RetryIndex || r.Step.RunId != spec.RunID || r.Step.ExecutionId != w.Shards[sh].ExecID {
					t.Fatalf("step %s carries retry %d run %q exec %q", r.Step.Id, r.Step.RetryIndex, r.Step.RunId, r.Step.ExecutionId)
				}
				if r.Step.Status != common.TestStatus_RUNNING {
					t.Fatalf("step.begin status %s", r.Step.Status)
				}
				openSteps++
			case *events.StepEndEventRequest:
				if current == nil || openSteps == 0 {
					t.Fatal("step.end without an open step")
				}
				if r.Step.Duration == nil || r.Step.Status == common.TestStatus_RUNNING {
					t.Fatalf("step.end of %s carries no end data", r.Step.Id)
				}
				openSteps--
			case *events.TestFailureEventRequest:
				if current == nil || openSteps != 0 || r.TestId != current.Id || r.RetryIndex != current.RetryIndex || r.RunId != spec.RunID {
					t.Fatalf("test.failure %+v does not belong to the running attempt %v", r, current)
				}
			case *events.TestErrorEventRequest:
				if current == nil || openSteps != 0 || r.TestId != current.Id || r.RetryIndex != current.RetryIndex || r.RunId != spec.RunID {
					t.Fatalf("test.error %+v does not belong to the running attempt %v", r, current)
				}
			case *events.TestEndEventRequest:
				if current == nil || r.TestCase.Id != current.Id || r.TestCase.RetryIndex != current.RetryIndex || openSteps != 0 {
					t.Fatalf("test.end of %s without a matching test.begin", r.TestCase.Id)
				}
				if r.TestCase.Duration == nil || r.TestCase.EndTime == nil {
					t.Fatalf("test.end of %s carries no end data", r.TestCase.Id)
				}
				current = nil
			default:
				t.Fatalf("unexpected event %T", r)
			}
		}
		if openSuite != "" || current != nil {
			t.Fatalf("shard %d ends with %q / %v still open", sh, openSuite, current)
		}
	}
}

// Failing attempts report their failures with the retry_index of the attempt:
// the property checked by verify (c).
func TestFailureEventsCarryRetryIndex(t *testing.T) {
	spec := presetSpec("w1", 1)
	spec.Tests, spec.Steps, spec.FailFraction, spec.Retries = 6, 3, 1, 2
	w := newTestWorkload(t, spec)
	perTest := map[string]map[int32]int{}
	if err := w.EmitShard(0, func(ev Event) error {
		switch r := ev.Req.(type) {
		case *events.TestFailureEventRequest:
			if perTest[r.TestId] == nil {
				perTest[r.TestId] = map[int32]int{}
			}
			perTest[r.TestId][r.RetryIndex]++
			if !strings.Contains(r.FailureMessage, fmt.Sprintf("attempt %d", r.RetryIndex)) {
				t.Fatalf("failure message %q does not identify attempt %d", r.FailureMessage, r.RetryIndex)
			}
		case *events.TestErrorEventRequest:
			if perTest[r.TestId] == nil {
				perTest[r.TestId] = map[int32]int{}
			}
			perTest[r.TestId][r.RetryIndex]++
			if !strings.Contains(r.ErrorMessage, fmt.Sprintf("attempt %d", r.RetryIndex)) {
				t.Fatalf("error message %q does not identify attempt %d", r.ErrorMessage, r.RetryIndex)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for i := range w.Tests {
		id := w.Tests[i].ID
		for k := int32(0); k < 3; k++ {
			if perTest[id][k] == 0 {
				t.Fatalf("%s: no failure/error event with retry_index %d (got %v)", id, k, perTest[id])
			}
		}
	}
}

func TestFailLastStepPropagatesToAncestors(t *testing.T) {
	spec := presetSpec("w1", 1)
	spec.Tests, spec.Steps, spec.Depth, spec.FailFraction = 1, 12, 4, 1
	w := newTestWorkload(t, spec)
	a := w.BuildAttempt(&w.Tests[0], 0)
	if a.Status != statusFailed {
		t.Fatalf("attempt status %s", a.Status)
	}
	var last *StepNode
	for _, ev := range a.Events {
		if ev.Begin && ev.Node.Seq == a.Steps-1 {
			last = ev.Node
		}
	}
	failed := 0
	for _, ev := range a.Events {
		if !ev.Begin && ev.Node.Status == statusFailed {
			failed++
		}
	}
	chain := 0
	for n := last; n != nil; n = n.parent {
		chain++
		if n.Status != statusFailed || n.Error == "" {
			t.Fatalf("step %s on the failing chain is %s without error", n.ID, n.Status)
		}
	}
	if failed != chain {
		t.Fatalf("%d steps failed, the failing chain has %d", failed, chain)
	}
}

func TestStepBytesPadsBeginOnly(t *testing.T) {
	spec := presetSpec("w1", 1)
	spec.Tests, spec.Steps, spec.StepBytes = 1, 4, 200
	w := newTestWorkload(t, spec)
	a := w.BuildAttempt(&w.Tests[0], 0)
	for _, ev := range a.Events {
		if len(ev.Node.Description) != 200 {
			t.Fatalf("step %s description is %d bytes", ev.Node.ID, len(ev.Node.Description))
		}
		req := w.step(&w.Tests[0], 0, ev.Node, ev.Begin)
		switch {
		case ev.Begin && req.Description != ev.Node.Description:
			t.Fatal("step.begin must carry the padding")
		case !ev.Begin && req.Description != "":
			t.Fatal("step.end must not repeat the padding")
		}
	}
}

func TestSpecValidate(t *testing.T) {
	ok := presetSpec("w1", 2)
	if err := ok.Validate(); err != nil {
		t.Fatalf("valid spec rejected: %v", err)
	}
	tests := []struct {
		name   string
		mutate func(*Spec)
		want   string
	}{
		{"no run id", func(s *Spec) { s.RunID = "" }, "run id"},
		{"no shards", func(s *Spec) { s.Shards = 0 }, "shards"},
		{"negative tests", func(s *Spec) { s.Tests = -1 }, "tests"},
		{"negative steps", func(s *Spec) { s.Steps = -1 }, "steps"},
		{"steps without depth", func(s *Spec) { s.Depth = 0 }, "depth"},
		{"push prob", func(s *Spec) { s.PushProb = 1.5 }, "push-prob"},
		{"retry fraction", func(s *Spec) { s.RetryFraction = 1.1 }, "retry-fraction"},
		{"fail fraction", func(s *Spec) { s.FailFraction = -0.1 }, "fail-fraction"},
		{"fractions overflow", func(s *Spec) { s.RetryFraction, s.FailFraction = 0.6, 0.6 }, "<= 1"},
		{"negative retries", func(s *Spec) { s.Retries = -1 }, "retries"},
		{"flaky needs a retry", func(s *Spec) { s.RetryFraction, s.Retries = 0.1, 0 }, "retries >= 1"},
		{"negative tests per suite", func(s *Spec) { s.TestsPerSuite = -1 }, "tests-per-suite"},
		{"negative step bytes", func(s *Spec) { s.StepBytes = -1 }, "step-bytes"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := ok
			tt.mutate(&s)
			err := s.Validate()
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("Validate() = %v, want an error mentioning %q", err, tt.want)
			}
			if _, err := NewWorkload(s); err == nil {
				t.Fatal("NewWorkload accepted an invalid spec")
			}
		})
	}
}

func TestPlanOutput(t *testing.T) {
	p, err := planWorkload(mixedSpec())
	if err != nil {
		t.Fatal(err)
	}
	sum := 0
	for _, n := range p.ByKind {
		sum += n
	}
	if sum != p.Messages || p.Messages == 0 {
		t.Fatalf("by_kind sums to %d, messages %d", sum, p.Messages)
	}
	if p.ByKind["suite.begin"] == 0 || p.ByKind["test.failure"] == 0 || p.ByKind["test.error"] == 0 {
		t.Fatalf("the mixed spec should produce suite and failure events: %v", p.ByKind)
	}
	if p.Steps != p.Attempts*p.Spec.Steps || p.ExpectedRun != statusFailed {
		t.Fatalf("plan %+v", p)
	}
}

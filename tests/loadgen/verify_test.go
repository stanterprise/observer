package main

import (
	"errors"
	"strings"
	"testing"
)

func evaluate(t *testing.T, w *Workload, st *dbState, mutate func(v *verifier)) []CheckResult {
	t.Helper()
	v := newTestVerifier(w)
	if mutate != nil {
		mutate(v)
	}
	return v.evaluate(st, nil, &natsFlags{})
}

func wantStatus(t *testing.T, checks []CheckResult, name, want string) CheckResult {
	t.Helper()
	c := checkByName(t, checks, name)
	if c.Status != want {
		t.Fatalf("%s = %s (%s), want %s", name, c.Status, c.Detail, want)
	}
	return c
}

func TestVerifyPerfectRunPasses(t *testing.T) {
	for name, spec := range map[string]Spec{
		"w1":    presetSpec("w1", 2),
		"w3":    presetSpec("w3", 2),
		"mixed": mixedSpec(),
		"one shard": func() Spec {
			s := presetSpec("w1", 1)
			s.Tests = 10
			return s
		}(),
	} {
		t.Run(name, func(t *testing.T) {
			w := newTestWorkload(t, spec)
			checks := evaluate(t, w, perfectState(w, "top-level", nil), nil)
			for _, n := range []string{checkTests, checkSteps, checkFailures, checkStats, checkRunEnd} {
				wantStatus(t, checks, n, outPass)
			}
			// No JetStream view: the NATS checks are skipped, not failed.
			wantStatus(t, checks, checkDLQ, outSkip)
			wantStatus(t, checks, checkBacklog, outSkip)
			if sum := summarizeChecks("r", checks); !sum.OK || sum.Pass != 5 || sum.Skip != 2 || sum.Fail != 0 {
				t.Fatalf("summary %+v", sum)
			}
		})
	}
}

func TestVerifyTestsCheck(t *testing.T) {
	spec := mixedSpec()
	tests := []struct {
		name   string
		state  func(w *Workload) *dbState
		phrase string
	}{
		{"missing test", func(w *Workload) *dbState {
			st := perfectState(w, "top-level", nil)
			delete(st.tests, w.Tests[3].ID)
			return st
		}, "missing"},
		{"wrong terminal status", func(w *Workload) *dbState {
			st := perfectState(w, "top-level", nil)
			row := st.tests[w.Tests[0].ID]
			row.status = "FAILED"
			if w.Tests[0].Final == "FAILED" {
				row.status = "PASSED"
			}
			st.tests[w.Tests[0].ID] = row
			return st
		}, "status"},
		{"wrong suite", func(w *Workload) *dbState {
			st := perfectState(w, "top-level", nil)
			row := st.tests[w.Tests[1].ID]
			row.suiteID = "another-suite"
			st.tests[w.Tests[1].ID] = row
			return st
		}, "suite"},
		{"extra test", func(w *Workload) *dbState {
			st := perfectState(w, "top-level", nil)
			st.tests["stranger"] = testRow{status: "PASSED"}
			return st
		}, "unexpected test stranger"},
		{"missing attempt", func(w *Workload) *dbState {
			return perfectState(w, "top-level", func(tp *TestPlan, o *attemptObs) bool {
				return !(tp.Attempts > 1 && o.Index == 1)
			})
		}, "attempts, expected"},
		{"attempt of an unknown test", func(w *Workload) *dbState {
			st := perfectState(w, "top-level", nil)
			st.acc.add(attemptObs{TestID: "stranger", Index: 0}, "top-level")
			return st
		}, "unknown test"},
		{"extra attempt", func(w *Workload) *dbState {
			st := perfectState(w, "top-level", nil)
			tp := &w.Tests[0]
			st.acc.add(perfectObs(w, tp, w.BuildAttempt(tp, tp.Attempts)), "top-level")
			return st
		}, "unexpected attempt"},
		{"wrong attempt status", func(w *Workload) *dbState {
			return perfectState(w, "top-level", func(tp *TestPlan, o *attemptObs) bool {
				if tp.Index == 2 && o.Index == 0 {
					if o.Status == "PASSED" {
						o.Status = "FAILED"
					} else {
						o.Status = "PASSED"
					}
				}
				return true
			})
		}, "attempt 0 status"},
		{"attempt of another execution", func(w *Workload) *dbState {
			return perfectState(w, "top-level", func(tp *TestPlan, o *attemptObs) bool {
				if tp.Index == 2 && o.Index == 0 {
					o.ExecID = "stray-exec"
				}
				return true
			})
		}, "belongs to execution"},
		{"wrong number of suites", func(w *Workload) *dbState {
			st := perfectState(w, "top-level", nil)
			st.suites++
			return st
		}, "suites stored"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := newTestWorkload(t, spec)
			c := wantStatus(t, evaluate(t, w, tt.state(w), nil), checkTests, outFail)
			if !strings.Contains(c.Detail, tt.phrase) {
				t.Fatalf("detail %q lacks %q", c.Detail, tt.phrase)
			}
		})
	}
}

func TestVerifyStepsCheck(t *testing.T) {
	spec := presetSpec("w1", 2)
	spec.Tests, spec.Steps, spec.Depth = 8, 30, 4
	tests := []struct {
		name       string
		stepsCount string // verify mode
		mutate     func(tp *TestPlan, o *attemptObs) bool
		want       string
		phrase     string
	}{
		{"unmodified", "top-level", nil, outPass, ""},
		{"steps_count holding the total is the other mode", "top-level", func(tp *TestPlan, o *attemptObs) bool {
			o.StepsCount = 30
			return true
		}, outFail, "steps_count"},
		{"total mode accepts the total", "total", func(tp *TestPlan, o *attemptObs) bool {
			o.StepsCount = 30
			return true
		}, outPass, ""},
		{"total mode rejects the top-level count", "total", nil, outFail, "steps_count"},
		{"any mode accepts the quirk", "any", nil, outPass, ""},
		{"any mode accepts the total", "any", func(tp *TestPlan, o *attemptObs) bool {
			o.StepsCount = 30
			return true
		}, outPass, ""},
		{"any mode rejects anything else", "any", func(tp *TestPlan, o *attemptObs) bool {
			o.StepsCount = 7
			return true
		}, outFail, "steps_count"},
		{"a missing nested step", "top-level", func(tp *TestPlan, o *attemptObs) bool {
			if tp.Index == 0 {
				if n := firstNested(o.Steps); n != nil {
					n.Steps = n.Steps[:len(n.Steps)-1]
				}
			}
			return true
		}, outFail, "missing"},
		{"a missing top-level step changes the top-level count", "top-level", func(tp *TestPlan, o *attemptObs) bool {
			if tp.Index == 0 {
				o.Steps = o.Steps[:len(o.Steps)-1]
			}
			return true
		}, outFail, "top-level steps stored"},
		{"unfinished step", "top-level", func(tp *TestPlan, o *attemptObs) bool {
			if tp.Index == 1 {
				o.Steps[0].Duration = nil
			}
			return true
		}, outFail, "without end data"},
		{"undecodable steps", "top-level", func(tp *TestPlan, o *attemptObs) bool {
			if tp.Index == 1 {
				o.Steps, o.StepsErr = nil, errors.New("invalid character")
			}
			return true
		}, outFail, "invalid"},
		{"an attempt row is missing altogether", "top-level", func(tp *TestPlan, o *attemptObs) bool {
			return tp.Index != 4
		}, outFail, "missing"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := newTestWorkload(t, spec)
			st := perfectState(w, tt.stepsCount, tt.mutate)
			c := wantStatus(t, evaluate(t, w, st, func(v *verifier) { v.stepsCount = tt.stepsCount }), checkSteps, tt.want)
			if !strings.Contains(c.Detail, tt.phrase) {
				t.Fatalf("detail %q lacks %q", c.Detail, tt.phrase)
			}
		})
	}
}

func TestVerifyStepsCheckWithoutSteps(t *testing.T) {
	w := newTestWorkload(t, presetSpec("w3", 2))
	c := wantStatus(t, evaluate(t, w, perfectState(w, "top-level", nil), nil), checkSteps, outPass)
	if !strings.Contains(c.Detail, "without steps") {
		t.Fatalf("detail %q", c.Detail)
	}
}

// The depth the tree reaches is part of the structure: a processor that
// flattens deep trees must be caught even if every step is present.
func TestVerifyStepsCheckDetectsFlattenedDepth(t *testing.T) {
	spec := presetSpec("heavy", 1)
	spec.Steps, spec.Depth = 60, 12
	w := newTestWorkload(t, spec)
	st := perfectState(w, "top-level", func(tp *TestPlan, o *attemptObs) bool {
		flat := flattenStored(o.Steps)
		for _, s := range flat {
			s.Steps = nil
		}
		o.Steps = flat
		o.StepsCount = len(flat)
		return true
	})
	c := wantStatus(t, evaluate(t, w, st, nil), checkSteps, outFail)
	if !strings.Contains(c.Detail, "misplaced") && !strings.Contains(c.Detail, "depth") {
		t.Fatalf("detail %q does not mention the lost nesting", c.Detail)
	}
}

// movedToAttemptZero reproduces the baseline defect: handleTestFailure and
// handleTestError hard-code retry index 0, so every failure lands on attempt 0.
func movedToAttemptZero(w *Workload) func(tp *TestPlan, o *attemptObs) bool {
	return func(tp *TestPlan, o *attemptObs) bool {
		if o.Index == 0 {
			// Collect the failures of the later attempts first.
			for k := 1; k < tp.Attempts; k++ {
				a := w.BuildAttempt(tp, k)
				o.Failures = append(o.Failures, messages(a.Failures)...)
				o.Errors = append(o.Errors, messages(a.Errors)...)
			}
			return true
		}
		o.Failures, o.Errors = nil, nil
		return true
	}
}

func TestVerifyFailuresAttachedKnownBaselineBug(t *testing.T) {
	spec := presetSpec("w1", 2)
	spec.Tests, spec.Steps, spec.FailFraction, spec.Retries = 10, 2, 0.5, 2
	w := newTestWorkload(t, spec)

	t.Run("fix expected: a hard failure", func(t *testing.T) {
		st := perfectState(w, "top-level", movedToAttemptZero(w))
		c := wantStatus(t, evaluate(t, w, st, nil), checkFailures, outFail)
		if !strings.Contains(c.Detail, "misattached") {
			t.Fatalf("detail %q", c.Detail)
		}
		checks := evaluate(t, w, st, nil)
		if sum := summarizeChecks("r", checks); sum.OK || sum.Fail != 1 {
			t.Fatalf("summary %+v", sum)
		}
	})

	t.Run("baseline: reported as known and not failing the run", func(t *testing.T) {
		st := perfectState(w, "top-level", movedToAttemptZero(w))
		checks := evaluate(t, w, st, func(v *verifier) { v.expectRetryFix = false })
		c := wantStatus(t, checks, checkFailures, outKnown)
		if line := c.Line(); !strings.HasPrefix(line, "FAIL (known-baseline-bug) c.failures-attached ") {
			t.Fatalf("line %q", line)
		}
		sum := summarizeChecks("r", checks)
		if !sum.OK || sum.Fail != 0 || sum.KnownBaselineBug != 1 {
			t.Fatalf("a known baseline bug must not fail the run: %+v", sum)
		}
		if hardFailures(checks) != 0 {
			t.Fatal("hardFailures counts the known bug")
		}
	})

	t.Run("a fixed build passes", func(t *testing.T) {
		st := perfectState(w, "top-level", nil)
		c := wantStatus(t, evaluate(t, w, st, nil), checkFailures, outPass)
		if !strings.Contains(c.Detail, "retry_index > 0") || strings.Contains(c.Detail, "NOTE") {
			t.Fatalf("detail %q", c.Detail)
		}
		// Expecting the bug but finding none is a pass, flagged in the detail.
		c = wantStatus(t, evaluate(t, w, st, func(v *verifier) { v.expectRetryFix = false }), checkFailures, outPass)
		if !strings.Contains(c.Detail, "already honours retry_index") {
			t.Fatalf("detail %q", c.Detail)
		}
	})
}

// A workload whose failures all carry retry_index 0 cannot expose the defect;
// the report says so instead of claiming the handling is verified.
func TestVerifyFailuresNotExercisedNote(t *testing.T) {
	spec := presetSpec("w1", 2)
	spec.Tests, spec.Steps, spec.RetryFraction = 10, 2, 0.5
	w := newTestWorkload(t, spec)
	c := wantStatus(t, evaluate(t, w, perfectState(w, "top-level", nil), nil), checkFailures, outPass)
	if !strings.Contains(c.Detail, "NOTE no event carries retry_index > 0") {
		t.Fatalf("detail %q", c.Detail)
	}
}

func TestVerifyFailuresCheckDetectsLossAndDuplicates(t *testing.T) {
	spec := presetSpec("w1", 1)
	spec.Tests, spec.Steps, spec.FailFraction, spec.Retries = 6, 2, 1, 1
	w := newTestWorkload(t, spec)
	cases := map[string]func(tp *TestPlan, o *attemptObs) bool{
		"lost": func(tp *TestPlan, o *attemptObs) bool {
			if tp.Index == 0 && o.Index == 1 {
				o.Failures, o.Errors = nil, nil
			}
			return true
		},
		"duplicated": func(tp *TestPlan, o *attemptObs) bool {
			if tp.Index == 0 && o.Index == 1 {
				o.Failures = append(o.Failures, o.Failures...)
				o.Errors = append(o.Errors, o.Errors...)
				o.Failures = append(o.Failures, "extra")
			}
			return true
		},
		"invalid JSON": func(tp *TestPlan, o *attemptObs) bool {
			if tp.Index == 0 && o.Index == 1 {
				o.MsgErr = errors.New("bad json")
			}
			return true
		},
	}
	for name, mut := range cases {
		t.Run(name, func(t *testing.T) {
			wantStatus(t, evaluate(t, w, perfectState(w, "top-level", mut), nil), checkFailures, outFail)
		})
	}
}

func TestVerifyStatsCheck(t *testing.T) {
	w := newTestWorkload(t, mixedSpec())
	tests := []struct {
		name   string
		mutate func(st *dbState)
		phrase string
	}{
		{"no row", func(st *dbState) { st.stats = nil }, "no run_stats"},
		{"counter off by one", func(st *dbState) { st.stats.Passed-- }, "recompute"},
		{"total off", func(st *dbState) { st.stats.Total++ }, "total"},
		{"flaky counted as passed", func(st *dbState) { st.stats.Flaky--; st.stats.Passed++ }, "flaky"},
		{"tests rows differ from what was generated", func(st *dbState) {
			// run_stats agrees with the rows, but the rows are wrong.
			id := w.Tests[0].ID
			row := st.tests[id]
			row.status = "SKIPPED"
			st.tests[id] = row
			var rec StatsRow
			for _, r := range st.tests {
				rec.add(r.status)
			}
			*st.stats = rec
		}, "generated outcome"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st := perfectState(w, "top-level", nil)
			tt.mutate(st)
			c := wantStatus(t, evaluate(t, w, st, nil), checkStats, outFail)
			if !strings.Contains(c.Detail, tt.phrase) {
				t.Fatalf("detail %q lacks %q", c.Detail, tt.phrase)
			}
		})
	}
}

func TestVerifyRunEndCheck(t *testing.T) {
	spec := presetSpec("w1", 3)
	spec.Tests, spec.Steps, spec.FailFraction = 9, 1, 0.34
	w := newTestWorkload(t, spec)
	if w.RunFinal() != statusFailed {
		t.Fatalf("fixture should produce a failed run, got %s", w.RunFinal())
	}
	tests := []struct {
		name   string
		mutate func(st *dbState)
		phrase string
	}{
		{"no runs row", func(st *dbState) { st.run = runRow{} }, "no runs row"},
		{"wrong run status", func(st *dbState) { st.run.status = "RUNNING" }, "runs.status"},
		{"run not finished", func(st *dbState) { st.run.finished = false }, "finished_at"},
		{"execution missing", func(st *dbState) { st.execs = st.execs[:2] }, "no run_executions row"},
		{"execution still running", func(st *dbState) { st.execs[1].status = "RUNNING" }, "status"},
		{"execution without end data", func(st *dbState) { st.execs[0].finished = false }, "not finalized"},
		{"execution without duration", func(st *dbState) { st.execs[0].hasDuration = false }, "not finalized"},
		{"execution stored twice", func(st *dbState) { st.execs = append(st.execs, st.execs[0]) }, "2 run_executions rows"},
		{"foreign execution", func(st *dbState) { st.execs = append(st.execs, execRow{id: "stray"}) }, "executions stored"},
		{"shard fields missing", func(st *dbState) { st.execs[2].isShard = false }, "shard fields"},
		{"shard index wrong", func(st *dbState) { i := 9; st.execs[1].shardIndex = &i }, "shard fields"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st := perfectState(w, "top-level", nil)
			tt.mutate(st)
			c := wantStatus(t, evaluate(t, w, st, nil), checkRunEnd, outFail)
			if !strings.Contains(c.Detail, tt.phrase) {
				t.Fatalf("detail %q lacks %q", c.Detail, tt.phrase)
			}
		})
	}

	t.Run("unsharded runs need no shard fields", func(t *testing.T) {
		s := spec
		s.Shards, s.ShardMetadata = 1, true
		w := newTestWorkload(t, s)
		wantStatus(t, evaluate(t, w, perfectState(w, "top-level", nil), nil), checkRunEnd, outPass)
	})
}

// Builds with a run-end barrier table must show exactly one finalization per
// execution.
func TestVerifyRunEndBarrier(t *testing.T) {
	w := newTestWorkload(t, presetSpec("w1", 2))
	barrier := func(st *dbState, rows ...barrierRow) {
		st.barrier.present = true
		st.barrier.rows = rows
	}
	e0, e1 := w.Shards[0].ExecID, w.Shards[1].ExecID

	st := perfectState(w, "top-level", nil)
	barrier(st, barrierRow{e0, true}, barrierRow{e1, true})
	c := wantStatus(t, evaluate(t, w, st, nil), checkRunEnd, outPass)
	if !strings.Contains(c.Detail, "one finalization per execution") {
		t.Fatalf("detail %q", c.Detail)
	}

	for name, rows := range map[string][]barrierRow{
		"never finalized":         {{e0, true}, {e1, false}},
		"no barrier row":          {{e0, true}},
		"two rows per exec":       {{e0, true}, {e0, true}, {e1, true}},
		"all barriers unfinished": {{e0, false}, {e1, false}},
	} {
		t.Run(name, func(t *testing.T) {
			st := perfectState(w, "top-level", nil)
			barrier(st, rows...)
			wantStatus(t, evaluate(t, w, st, nil), checkRunEnd, outFail)
		})
	}

	t.Run("unreadable barrier table is a note, not a failure", func(t *testing.T) {
		st := perfectState(w, "top-level", nil)
		st.barrier.present = true
		st.barrier.err = errors.New("column does not exist")
		c := wantStatus(t, evaluate(t, w, st, nil), checkRunEnd, outPass)
		if !strings.Contains(c.Detail, "not readable") {
			t.Fatalf("detail %q", c.Detail)
		}
	})
}

func TestVerifyNATSChecks(t *testing.T) {
	w := newTestWorkload(t, presetSpec("w1", 2))
	v := newTestVerifier(w)
	nf := &natsFlags{stream: "tests_events", consumer: "processor", dlq: "tests.events.v1.dlq"}

	healthy := &natsView{matching: 2, all: []consumerState{{Name: "processor-p00"}, {Name: "processor-p01"}}}
	if c := v.checkDLQ(healthy, nf); c.Status != outPass {
		t.Fatalf("dlq: %+v", c)
	}
	if c := v.checkBacklog(healthy, nf); c.Status != outPass || !strings.Contains(c.Detail, "2 matching processor*") {
		t.Fatalf("backlog: %+v", c)
	}

	t.Run("dead letters", func(t *testing.T) {
		c := v.checkDLQ(&natsView{dlq: 3, matching: 1}, nf)
		if c.Status != outFail || !strings.Contains(c.Detail, "3 message(s) on the dead-letter subject tests.events.v1.dlq") {
			t.Fatalf("dlq: %+v", c)
		}
	})
	t.Run("dead letters that cannot be counted", func(t *testing.T) {
		c := v.checkDLQ(&natsView{dlqErr: errors.New("boom"), matching: 1}, nf)
		if c.Status != outFail || !strings.Contains(c.Detail, "cannot count") {
			t.Fatalf("dlq: %+v", c)
		}
	})
	t.Run("jetstream unreachable", func(t *testing.T) {
		view := &natsView{err: errors.New("no route")}
		for _, c := range []CheckResult{v.checkDLQ(view, nf), v.checkBacklog(view, nf)} {
			if c.Status != outFail || !strings.Contains(c.Detail, "cannot inspect") {
				t.Fatalf("%+v", c)
			}
		}
	})

	t.Run("backlog on any durable counts, also one not matching the prefix", func(t *testing.T) {
		view := &natsView{matching: 1, all: []consumerState{{Name: "processor"}, {Name: "relay", Pending: 4}}}
		c := v.checkBacklog(view, nf)
		if c.Status != outFail || !strings.Contains(c.Detail, "relay pending=4") {
			t.Fatalf("backlog: %+v", c)
		}
		view = &natsView{matching: 1, all: []consumerState{{Name: "processor", AckPending: 2}}}
		if c := v.checkBacklog(view, nf); c.Status != outFail || !strings.Contains(c.Detail, "ack_pending=2") {
			t.Fatalf("backlog: %+v", c)
		}
	})
	t.Run("no durable matching the prefix fails", func(t *testing.T) {
		c := v.checkBacklog(&natsView{matching: 0, all: []consumerState{{Name: "other"}}}, nf)
		if c.Status != outFail || !strings.Contains(c.Detail, "no durable named processor*") {
			t.Fatalf("backlog: %+v", c)
		}
	})
	t.Run("skipped without a NATS view", func(t *testing.T) {
		if v.checkDLQ(nil, nf).Status != outSkip || v.checkBacklog(nil, nf).Status != outSkip {
			t.Fatal("nil view must skip")
		}
	})
}

func TestCheckResultLineAndSummary(t *testing.T) {
	checks := []CheckResult{
		{"a.tests", outPass, "ok"},
		{"b.steps", outFail, "bad"},
		{"c.failures-attached", outKnown, "known"},
		{"f.dlq", outSkip, "no nats"},
	}
	wantLines := []string{
		"PASS a.tests ok",
		"FAIL b.steps bad",
		"FAIL (known-baseline-bug) c.failures-attached known",
		"SKIP f.dlq no nats",
	}
	for i, c := range checks {
		if got := c.Line(); got != wantLines[i] {
			t.Fatalf("Line() = %q, want %q", got, wantLines[i])
		}
	}
	sum := summarizeChecks("run-1", checks)
	if sum.OK || sum.Pass != 1 || sum.Fail != 1 || sum.KnownBaselineBug != 1 || sum.Skip != 1 || sum.RunID != "run-1" || sum.Schema != verifySchema {
		t.Fatalf("summary %+v", sum)
	}
	if ok := summarizeChecks("r", checks[:1]); !ok.OK {
		t.Fatal("all-pass summary must be OK")
	}
	if ok := summarizeChecks("r", []CheckResult{checks[2], checks[3]}); !ok.OK {
		t.Fatal("known-baseline-bug and skip alone must not fail the run")
	}
}

func TestDecodeMessages(t *testing.T) {
	got, err := decodeMessages([]byte(`[{"failureMessage":"a","stackTrace":"x"},{"failureMessage":"b"},{"other":1}]`), "failureMessage")
	if err != nil || len(got) != 3 || got[0] != "a" || got[1] != "b" || got[2] != "" {
		t.Fatalf("decodeMessages = %v, %v", got, err)
	}
	for _, empty := range []string{"", "null", "  null "} {
		if got, err := decodeMessages([]byte(empty), "k"); err != nil || got != nil {
			t.Fatalf("decodeMessages(%q) = %v, %v", empty, got, err)
		}
	}
	if _, err := decodeMessages([]byte(`{"a":1}`), "a"); err == nil {
		t.Fatal("an object is not a message array")
	}
}

func TestSameMessagesIgnoresOrderOnly(t *testing.T) {
	if !sameMessages([]string{"a", "b"}, []string{"b", "a"}) {
		t.Fatal("order must not matter")
	}
	if sameMessages([]string{"a", "b"}, []string{"a", "a"}) || sameMessages([]string{"a"}, []string{"a", "a"}) {
		t.Fatal("multisets must match exactly")
	}
	if !sameMessages(nil, []string{}) {
		t.Fatal("nil and empty are the same")
	}
}

func TestProblemsBoundsExamples(t *testing.T) {
	var p problems
	for i := 0; i < 20; i++ {
		p.add("problem %d", i)
	}
	if p.n != 20 || len(p.ex) != maxProblemExamples {
		t.Fatalf("n=%d examples=%d", p.n, len(p.ex))
	}
	if s := p.String(); !strings.Contains(s, "... 15 more") || !strings.Contains(s, "problem 0") {
		t.Fatalf("String() = %q", s)
	}
}

func TestStatsRow(t *testing.T) {
	var s StatsRow
	for _, st := range []string{"PASSED", "PASSED", "FAILED", "FLAKY", "SKIPPED", "BROKEN", "TIMEDOUT", "INTERRUPTED", "NOT_RUN", "RUNNING", "", "WEIRD"} {
		s.add(st)
	}
	want := StatsRow{Total: 12, Passed: 2, Failed: 1, Flaky: 1, Skipped: 1, Broken: 1, Timedout: 1, Interrupted: 1, NotRun: 1, Running: 2, Unknown: 1}
	if s != want {
		t.Fatalf("got %+v, want %+v", s, want)
	}
	if d := s.diff(want); len(d) != 0 {
		t.Fatalf("diff of equal rows: %v", d)
	}
	o := want
	o.Failed, o.Total = 4, 15
	d := s.diff(o)
	if len(d) != 2 || d[0] != "total: 12 != 15" || d[1] != "failed: 1 != 4" {
		t.Fatalf("diff = %v", d)
	}
	if got := (StatsRow{Total: 3, Passed: 2, Flaky: 1}).String(); got != "total=3 passed=2 flaky=1" {
		t.Fatalf("String() = %q", got)
	}
	if n := len(s.targets()); n != len(strings.Split(statsColumns, ",")) {
		t.Fatalf("%d scan targets for %d columns", n, len(strings.Split(statsColumns, ",")))
	}
}

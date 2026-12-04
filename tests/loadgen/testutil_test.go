package main

import (
	"testing"
	"time"
)

// testClock is the fixed wall clock the generated events carry in tests.
var testClock = time.UnixMilli(1_800_000_000_000).UTC()

// presetSpec returns the spec of a preset with the given shard count.
func presetSpec(name string, shards int) Spec {
	p := presets[name]
	return Spec{
		Workload: name, Seed: 1, RunID: "lt-test", Shards: shards,
		Tests: p.Tests, Steps: p.Steps, Depth: p.Depth,
		PushProb: 0.5, Retries: 1, ShardMetadata: true,
	}
}

// mixedSpec is a small workload that exercises every feature: nested steps,
// flaky and failing tests, several suites, suite events and step padding.
func mixedSpec() Spec {
	return Spec{
		Workload: "custom", Seed: 7, RunID: "lt-mixed", Shards: 3,
		Tests: 30, Steps: 25, Depth: 5, PushProb: 0.5,
		RetryFraction: 0.2, FailFraction: 0.2, Retries: 2,
		TestsPerSuite: 4, SuiteEvents: true, ShardMetadata: true, StepBytes: 16,
	}
}

// newTestWorkload expands spec with a fixed clock.
func newTestWorkload(t testing.TB, spec Spec) *Workload {
	t.Helper()
	w, err := NewWorkload(spec)
	if err != nil {
		t.Fatalf("NewWorkload: %v", err)
	}
	w.now = func() time.Time { return testClock }
	return w
}

// storedFromNodes renders generated steps the way the processor persists them
// (the JSON shape of test_attempts.steps).
func storedFromNodes(w *Workload, t *TestPlan, a *Attempt, nodes []*StepNode) []*storedStep {
	out := make([]*storedStep, 0, len(nodes))
	for _, n := range nodes {
		dur := n.Duration.Nanoseconds()
		start := n.Start
		s := &storedStep{
			ID: n.ID, RunID: w.Spec.RunID, ExecutionID: t.ExecID, TestCaseRunID: t.ID,
			ParentStepID: n.ParentID, Title: n.Title, Description: n.Description,
			StartTime: &start, Duration: &dur, Type: stepType,
			Metadata:    map[string]any{"apiName": stepMetaAPIName, "selector": stepMetaSelector},
			WorkerIndex: stepWorkerIndex, Status: n.Status, Category: n.Category, Location: n.Location,
			RetryIndex: int32(a.Index), Error: n.Error,
		}
		if n.Error != "" {
			s.Errors = []string{n.Error}
		}
		s.Steps = storedFromNodes(w, t, a, n.Children)
		out = append(out, s)
	}
	return out
}

// perfectObs is the test_attempts row a faithful processor stores for an
// attempt.
func perfectObs(w *Workload, t *TestPlan, a *Attempt) attemptObs {
	return attemptObs{
		TestID: t.ID, ExecID: t.ExecID, Index: a.Index, Status: a.Status,
		StepsCount: len(a.Roots), Steps: storedFromNodes(w, t, a, a.Roots),
		Failures: messages(a.Failures), Errors: messages(a.Errors),
	}
}

// perfectState is the database state of a flawless run of w.
func perfectState(w *Workload, stepsCount string, mutate func(t *TestPlan, o *attemptObs) bool) *dbState {
	st := &dbState{tests: map[string]testRow{}, acc: newAccumulator(w)}
	st.run = runRow{found: true, status: w.RunFinal(), finished: true}
	for i := range w.Tests {
		tp := &w.Tests[i]
		st.tests[tp.ID] = testRow{status: tp.Final, suiteID: tp.SuiteID}
		for k := 0; k < tp.Attempts; k++ {
			o := perfectObs(w, tp, w.BuildAttempt(tp, k))
			if mutate != nil && !mutate(tp, &o) {
				continue // the row is dropped
			}
			st.acc.add(o, stepsCount)
		}
	}
	stats := w.ExpectedStats()
	st.stats = &stats
	for i := range w.Shards {
		sh := &w.Shards[i]
		idx, total := sh.Index+1, w.Spec.Shards
		e := execRow{id: sh.ExecID, status: sh.Final, finished: true, hasDuration: true}
		if w.Spec.ShardMetadata && w.Spec.Shards >= 2 {
			e.isShard, e.shardIndex, e.shardTotal = true, &idx, &total
		}
		st.execs = append(st.execs, e)
		st.suites += len(sh.Suites)
	}
	return st
}

func newTestVerifier(w *Workload) *verifier {
	return &verifier{w: w, spec: w.Spec, expectRetryFix: true, stepsCount: "top-level"}
}

// checkByName finds a check result.
func checkByName(t testing.TB, checks []CheckResult, name string) CheckResult {
	t.Helper()
	for _, c := range checks {
		if c.Name == name {
			return c
		}
	}
	t.Fatalf("no check named %q in %v", name, checks)
	return CheckResult{}
}

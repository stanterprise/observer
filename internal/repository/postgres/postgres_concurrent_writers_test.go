package postgres

import (
	"context"
	"fmt"
	"math/rand"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stanterprise/proto-go/testsystem/v1/common"
	"github.com/stanterprise/proto-go/testsystem/v1/entities"
	"github.com/stanterprise/proto-go/testsystem/v1/events"
)

// Deadlock and convergence test for the per-event writers. 64 workers replay, at the same time and
// against one database, the events of three runs (4 suites with 10 tests each): test.begin/end with
// retries, failure and error documents, suite.begin/end, run.start (sent three times) and run.end
// (twice), with duplicates, late begins and late replays, while spinner goroutines recompute the
// run stats. Each test is owned by ONE worker, like a (run_id, test_id) partition is owned by one
// consumer; runs, suites and stats are shared by everybody.
//
// Afterwards every run must be in exactly the state a clean, sequential, duplicate-free execution
// of the same events leaves a twin run in, every test must match the Go aggregation oracle, and
// run_stats must equal the counters of the tests rows without any final recompute. A deadlock
// shows up as a 40P01 error (or as the 90 s context deadline) of one of the events.

const (
	stressRuns          = 3
	stressSuitesPerRun  = 4
	stressTestsPerSuite = 10
	stressWorkers       = 64
)

// stressStep is one event of one test.
type stressStep struct {
	kind   string // "begin", "end", "failure" or "error"
	retry  int32
	status common.TestStatus // end only
	msg    string            // failure and error only
}

func (s stressStep) String() string {
	switch s.kind {
	case "begin":
		return fmt.Sprintf("begin(%d)", s.retry)
	case "end":
		return fmt.Sprintf("end(%d,%s)", s.retry, s.status)
	default:
		return fmt.Sprintf("%s(%d,%q)", s.kind, s.retry, s.msg)
	}
}

func (s stressStep) event(l lifecycle) pgEvent {
	switch s.kind {
	case "begin":
		return l.testBegin(s.retry)
	case "end":
		return l.testEnd(s.status, s.retry, oneStep(fmt.Sprintf("%s-attempt-%d", l.testID, s.retry)))
	case "failure":
		return l.failure(s.retry, s.msg)
	default:
		return l.errorEvent(s.retry, s.msg)
	}
}

// stressScript is the event stream of one test: the clean version (begin, documents, end for every
// attempt, in order) and a noisy version of the same facts (late begins, duplicates, late replays).
type stressScript struct {
	clean, noisy []stressStep
	model        oracleModel        // attempt statuses both versions must leave behind
	failures     map[int32][]string // failure messages per attempt, sorted
	errors       map[int32][]string // error messages per attempt, sorted
}

func newStressScript(seed int64) stressScript {
	rng := rand.New(rand.NewSource(seed))
	earlier := []common.TestStatus{
		common.TestStatus_FAILED, common.TestStatus_FAILED, common.TestStatus_TIMEDOUT,
		common.TestStatus_INTERRUPTED, common.TestStatus_BROKEN,
	}
	last := []common.TestStatus{
		common.TestStatus_PASSED, common.TestStatus_PASSED, common.TestStatus_PASSED, common.TestStatus_FAILED,
		common.TestStatus_SKIPPED, common.TestStatus_BROKEN, common.TestStatus_UNKNOWN,
	}

	s := stressScript{model: oracleModel{}, failures: map[int32][]string{}, errors: map[int32][]string{}}
	attempts := 1 + rng.Intn(3)
	for k := 0; k < attempts; k++ {
		retry := int32(k)
		status := last[rng.Intn(len(last))]
		if k < attempts-1 {
			status = earlier[rng.Intn(len(earlier))]
		}
		begin := stressStep{kind: "begin", retry: retry}
		end := stressStep{kind: "end", retry: retry, status: status}

		var docs []stressStep
		for i, n := 0, rng.Intn(3); i < n; i++ {
			msg := fmt.Sprintf("failure %d.%d", k, i)
			docs = append(docs, stressStep{kind: "failure", retry: retry, msg: msg})
			s.failures[retry] = append(s.failures[retry], msg)
		}
		for i, n := 0, rng.Intn(2); i < n; i++ {
			msg := fmt.Sprintf("error %d.%d", k, i)
			docs = append(docs, stressStep{kind: "error", retry: retry, msg: msg})
			s.errors[retry] = append(s.errors[retry], msg)
		}

		s.clean = append(s.clean, begin)
		s.clean = append(s.clean, docs...)
		s.clean = append(s.clean, end)
		s.model.apply(oracleBegin("exec-1", retry))
		s.model.apply(oracleEnd("exec-1", retry, status))

		// A begin that arrives after its end (redelivery, a lagging partition). An UNKNOWN end is
		// left in order: the late begin would legitimately move that attempt, and the test row, from
		// UNKNOWN to RUNNING after the end's stats recompute, and only test.end recomputes.
		order := []stressStep{begin, end}
		if status != common.TestStatus_UNKNOWN && rng.Intn(100) < 15 {
			order = []stressStep{end, begin}
		}
		for _, d := range docs {
			pos := 1 + rng.Intn(len(order)) // after the first event of the attempt, so the attempt exists
			order = append(order[:pos], append([]stressStep{d}, order[pos:]...)...)
		}
		s.noisy = append(s.noisy, order...)
	}
	for _, list := range []map[int32][]string{s.failures, s.errors} {
		for _, msgs := range list {
			sort.Strings(msgs)
		}
	}

	// Duplicates in place and a few late replays of events the test has already had.
	noisy := make([]stressStep, 0, len(s.noisy)*2)
	for _, st := range s.noisy {
		noisy = append(noisy, st)
		if rng.Intn(100) < 30 {
			noisy = append(noisy, st)
		}
	}
	if rng.Intn(2) == 0 {
		for i, n := 0, 1+rng.Intn(4); i < n; i++ {
			noisy = append(noisy, s.noisy[rng.Intn(len(s.noisy))])
		}
	}
	s.noisy = noisy
	return s
}

func stressRunID(r int) string { return fmt.Sprintf("run-stress-%d", r) }

func stressLifecycle(runID string, suite, test int) lifecycle {
	l := newLifecycle(runID)
	l.suiteID = fmt.Sprintf("suite-%d", suite)
	l.testID = fmt.Sprintf("test-%d-%02d", suite, test)
	return l
}

// stressRunStart is run.start with all suites and all planned tests of the run.
func stressRunStart(runID string) pgEvent {
	return pgEvent{"run.start", func(ctx context.Context, repo *PostgresRepository) error {
		var suites []*entities.TestSuiteRun
		for s := 0; s < stressSuitesPerRun; s++ {
			suite := &entities.TestSuiteRun{Id: stressLifecycle(runID, s, 0).suiteID, RunId: runID, Name: "root"}
			for n := 0; n < stressTestsPerSuite; n++ {
				planned := stressLifecycle(runID, s, n).testCase(common.TestStatus_NOT_RUN, 0, false)
				planned.StartTime = nil
				suite.TestCases = append(suite.TestCases, planned)
			}
			suites = append(suites, suite)
		}
		return repo.HandleRunStart(ctx, &events.ReportRunStartEventRequest{
			RunId: runID, Name: "stress run", ExecutionId: "exec-1", TestSuites: suites,
		})
	}}
}

// firstDifferences lists the first lines where two multi-line states differ.
func firstDifferences(got, want string, limit int) string {
	g, w := strings.Split(got, "\n"), strings.Split(want, "\n")
	var out []string
	for i := 0; (i < len(g) || i < len(w)) && len(out) < limit; i++ {
		var gl, wl string
		if i < len(g) {
			gl = g[i]
		}
		if i < len(w) {
			wl = w[i]
		}
		if gl != wl {
			out = append(out, fmt.Sprintf("line %d\n   concurrent: %s\n   sequential: %s", i+1, gl, wl))
		}
	}
	return strings.Join(out, "\n")
}

func TestConcurrentWritersDoNotDeadlock(t *testing.T) {
	fx := newPostgresFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	type testPlan struct {
		l      lifecycle
		script stressScript
	}
	var plans []testPlan
	for r := 0; r < stressRuns; r++ {
		for s := 0; s < stressSuitesPerRun; s++ {
			for n := 0; n < stressTestsPerSuite; n++ {
				plans = append(plans, testPlan{stressLifecycle(stressRunID(r), s, n), newStressScript(int64(len(plans) + 1))})
			}
		}
	}

	// Every test goes to one worker, in order; the shared events land at random places.
	scripts := make([][]pgEvent, stressWorkers)
	for i, p := range plans {
		for _, st := range p.script.noisy {
			scripts[i%stressWorkers] = append(scripts[i%stressWorkers], st.event(p.l))
		}
	}
	rng := rand.New(rand.NewSource(7))
	place := func(ev pgEvent) {
		w := rng.Intn(stressWorkers)
		pos := rng.Intn(len(scripts[w]) + 1)
		scripts[w] = append(scripts[w][:pos], append([]pgEvent{ev}, scripts[w][pos:]...)...)
	}
	for r := 0; r < stressRuns; r++ {
		runID := stressRunID(r)
		for i := 0; i < 3; i++ {
			place(stressRunStart(runID))
		}
		for i := 0; i < 2; i++ {
			place(newLifecycle(runID).runEnd(common.TestStatus_PASSED))
		}
		for s := 0; s < stressSuitesPerRun; s++ {
			l := stressLifecycle(runID, s, 0)
			place(l.suiteBegin())
			place(l.suiteEnd(common.TestStatus_PASSED))
			place(l.suiteEnd(common.TestStatus_PASSED))
			if rng.Intn(2) == 0 {
				place(l.suiteBegin())
			}
		}
	}

	var (
		mu       sync.Mutex
		failures []string
		wg       sync.WaitGroup
		start    = make(chan struct{})
	)
	fail := func(format string, args ...interface{}) {
		mu.Lock()
		defer mu.Unlock()
		if len(failures) < 20 {
			failures = append(failures, fmt.Sprintf(format, args...))
		}
	}
	for w := 0; w < stressWorkers; w++ {
		wg.Add(1)
		go func(w int, evs []pgEvent) {
			defer wg.Done()
			<-start
			for _, ev := range evs {
				if err := ev.apply(ctx, fx.repo); err != nil {
					fail("worker %d: %s: %v", w, ev.name, err)
				}
			}
		}(w, scripts[w])
	}
	for r := 0; r < stressRuns; r++ {
		for k := 0; k < 2; k++ {
			wg.Add(1)
			go func(runID string) {
				defer wg.Done()
				<-start
				for i := 0; i < 15; i++ {
					if err := fx.repo.RecomputeRunStats(ctx, runID); err != nil {
						fail("recompute of %s: %v", runID, err)
						return
					}
				}
			}(stressRunID(r))
		}
	}
	close(start)
	wg.Wait()
	if len(failures) > 0 {
		t.Fatalf("%d event(s) failed (a 40P01 is a deadlock):\n  %s", len(failures), strings.Join(failures, "\n  "))
	}

	// The same facts, clean and one after the other, on twin runs.
	for r := 0; r < stressRuns; r++ {
		refID := fmt.Sprintf("run-stress-ref-%d", r)
		applyEvents(t, fx.repo, stressRunStart(refID))
		for s := 0; s < stressSuitesPerRun; s++ {
			suite := stressLifecycle(refID, s, 0)
			applyEvents(t, fx.repo, suite.suiteBegin())
			for n := 0; n < stressTestsPerSuite; n++ {
				l := stressLifecycle(refID, s, n)
				for _, st := range plans[(r*stressSuitesPerRun+s)*stressTestsPerSuite+n].script.clean {
					applyEvents(t, fx.repo, st.event(l))
				}
			}
			applyEvents(t, fx.repo, suite.suiteEnd(common.TestStatus_PASSED))
		}
		applyEvents(t, fx.repo, newLifecycle(refID).runEnd(common.TestStatus_PASSED))
	}

	for r := 0; r < stressRuns; r++ {
		runID, refID := stressRunID(r), fmt.Sprintf("run-stress-ref-%d", r)

		// The reference itself must be what the events say, or equality would prove nothing.
		want := loadRunState(t, fx.db, refID)
		if !strings.Contains(want, `run: name="stress run" status=PASSED`) ||
			strings.Count(want, "\nsuite suite-") != stressSuitesPerRun ||
			strings.Count(want, "\ntest test-") != stressSuitesPerRun*stressTestsPerSuite ||
			strings.Count(want, ` status=PASSED type="`) != stressSuitesPerRun ||
			!strings.Contains(want, "total=40 ") {
			t.Fatalf("the sequential reference of run %d is not what its events describe:\n%s", r, want)
		}
		if got := loadRunState(t, fx.db, runID); got != want {
			t.Errorf("run %s did not converge to the state of the clean sequential run:\n%s", runID, firstDifferences(got, want, 6))
		}

		// run_stats equals the tests rows although nothing recomputed it after the last event.
		if stored, derived := storedStatsCounters(t, fx.db, runID), derivedStatsCounters(t, fx.db, runID); stored != derived {
			t.Errorf("run %s: run_stats is stale\n stored:  %s\n derived: %s", runID, stored, derived)
		}
	}

	// Every test against the Go oracle and the documents that were sent.
	for _, p := range plans {
		var trace []string
		for _, st := range p.script.noisy {
			trace = append(trace, st.String())
		}
		checkOracle(t, fx, p.l, p.script.model, trace)

		for _, a := range loadAttempts(t, fx.db, p.l.runID, p.l.testID) {
			var gotFailures, gotErrors []string
			for _, f := range a.Failures {
				gotFailures = append(gotFailures, f.FailureMessage)
			}
			for _, e := range a.Errors {
				gotErrors = append(gotErrors, e.ErrorMessage)
			}
			sort.Strings(gotFailures)
			sort.Strings(gotErrors)
			if got, want := strings.Join(gotFailures, "|"), strings.Join(p.script.failures[a.AttemptIndex], "|"); got != want {
				t.Errorf("%s/%s attempt %d: failure documents %q, want %q (events: %s)", p.l.runID, p.l.testID, a.AttemptIndex, got, want, strings.Join(trace, " "))
			}
			if got, want := strings.Join(gotErrors, "|"), strings.Join(p.script.errors[a.AttemptIndex], "|"); got != want {
				t.Errorf("%s/%s attempt %d: error documents %q, want %q (events: %s)", p.l.runID, p.l.testID, a.AttemptIndex, got, want, strings.Join(trace, " "))
			}
			if a.Steps == nil || a.StepsCount != 1 {
				t.Errorf("%s/%s attempt %d: steps=%s steps_count=%d, want the single step of its test.end", p.l.runID, p.l.testID, a.AttemptIndex, stepsLabel(t, a.Steps), a.StepsCount)
			}
		}
	}
}

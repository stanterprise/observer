package postgres

import (
	"context"
	"fmt"
	"math/rand"
	"strings"
	"testing"

	m "github.com/stanterprise/observer/internal/models"
	"github.com/stanterprise/proto-go/testsystem/v1/common"
)

// Behavioural oracle for the status of a test row. Before the single-statement rewrite the test
// status was computed in Go: FinalizeTestEnd loaded every attempt of the test and stored
// aggregateTestAttemptStatuses(latestExecutionAttemptSet(attempts)). The statement now derives it in
// SQL (sqlAttemptAggregate); postgres_merge_test.go proves the two functions equal on isolated
// attempt sets, and these tests prove that the whole write path (begin, end, retries, several
// executions, any order, any status) leaves tests.status exactly where the Go functions, applied to
// the attempt rows the repository itself wrote, say it must be.

// oracleEvent is one test.begin (status RUNNING) or test.end (any other status) of an attempt.
type oracleEvent struct {
	execution string
	retry     int32
	status    common.TestStatus
}

func (e oracleEvent) String() string {
	if e.status == common.TestStatus_RUNNING {
		return fmt.Sprintf("begin(%s,%d)", e.execution, e.retry)
	}
	return fmt.Sprintf("end(%s,%d,%s)", e.execution, e.retry, e.status)
}

func oracleBegin(execution string, retry int32) oracleEvent {
	return oracleEvent{execution, retry, common.TestStatus_RUNNING}
}

func oracleEnd(execution string, retry int32, status common.TestStatus) oracleEvent {
	return oracleEvent{execution, retry, status}
}

// applyOracleEvent sends the event through the repository method the consumer uses for it.
func applyOracleEvent(ctx context.Context, repo *PostgresRepository, l lifecycle, e oracleEvent) error {
	l.executionID = e.execution
	test, attempt := l.relational(l.testCase(e.status, e.retry, e.status != common.TestStatus_RUNNING))
	if e.status == common.TestStatus_RUNNING {
		return repo.UpsertTestBegin(ctx, test, attempt)
	}
	return repo.FinalizeTestEnd(ctx, test, attempt)
}

// goExpectedTestState is what the pre-rewrite code derived from all attempt rows of a test: the
// aggregate over the latest execution, and the highest attempt index of that execution (which the
// statement now stores in tests.retry_index).
func goExpectedTestState(attempts []m.TestAttempt) (status string, retryIndex int32) {
	latest, _ := latestExecutionAttemptSet(attempts)
	for _, a := range latest {
		if a.AttemptIndex > retryIndex {
			retryIndex = a.AttemptIndex
		}
	}
	// aggregateTestAttemptStatuses sorts the slice it is given, hand it a copy.
	return aggregateTestAttemptStatuses(append([]m.TestAttempt(nil), latest...)), retryIndex
}

// oracleModel tracks the status every attempt must have: the forward-only merge of the statuses
// sent for it (forwardStatus is the Go twin of the SQL rank merge).
type oracleModel map[string]string

func (om oracleModel) apply(e oracleEvent) {
	key := fmt.Sprintf("%s/%d", e.execution, e.retry)
	om[key] = forwardStatus(om[key], e.status.String())
}

// checkOracle compares the stored rows with the Go oracle and the attempt model.
func checkOracle(t *testing.T, fx *pgFixture, l lifecycle, om oracleModel, trace []string) {
	t.Helper()
	attempts := loadAttempts(t, fx.db, l.runID, l.testID)
	test := loadTest(t, fx.db, l.runID, l.testID)

	fail := func(format string, args ...interface{}) {
		t.Helper()
		t.Fatalf("%s\nevents so far: %s", fmt.Sprintf(format, args...), strings.Join(trace, " "))
	}

	if len(attempts) != len(om) {
		fail("stored %d attempts, the events created %d", len(attempts), len(om))
	}
	for _, a := range attempts {
		key := fmt.Sprintf("%s/%d", a.ExecutionID, a.AttemptIndex)
		if want, ok := om[key]; !ok || a.Status != want {
			fail("attempt %s has status %q, want %q", key, a.Status, want)
		}
	}

	wantStatus, wantRetryIndex := goExpectedTestState(attempts)
	if test.Status != wantStatus {
		fail("tests.status = %s, the Go aggregation of the stored attempts says %s", test.Status, wantStatus)
	}
	if test.RetryIndex == nil || *test.RetryIndex != wantRetryIndex {
		fail("tests.retry_index = %s, the latest execution's highest attempt index is %d", fmtInt32(test.RetryIndex), wantRetryIndex)
	}
}

// TestTestStatusFollowsTheGoAggregation walks scripted scenarios with hand-written expectations (so
// the oracle itself cannot silently agree with a wrong answer) and then thousands of random events.
func TestTestStatusFollowsTheGoAggregation(t *testing.T) {
	fx := newPostgresFixture(t)
	ctx := context.Background()

	type step struct {
		event    oracleEvent
		wantTest string
	}
	const (
		passed      = common.TestStatus_PASSED
		failed      = common.TestStatus_FAILED
		skipped     = common.TestStatus_SKIPPED
		timedOut    = common.TestStatus_TIMEDOUT
		interrupted = common.TestStatus_INTERRUPTED
		unknown     = common.TestStatus_UNKNOWN
	)
	scenarios := []struct {
		name  string
		steps []step
	}{
		{"a retry that passes is flaky", []step{
			{oracleBegin("e1", 0), "RUNNING"},
			{oracleEnd("e1", 0, failed), "FAILED"},
			{oracleBegin("e1", 1), "RUNNING"},
			{oracleEnd("e1", 1, passed), "FLAKY"},
		}},
		{"a retry after a timeout or an interruption that passes is flaky", []step{
			{oracleEnd("e1", 0, timedOut), "TIMEDOUT"},
			{oracleEnd("e1", 1, interrupted), "INTERRUPTED"},
			{oracleEnd("e1", 2, passed), "FLAKY"},
		}},
		{"all attempts failed", []step{
			{oracleBegin("e1", 0), "RUNNING"},
			{oracleEnd("e1", 0, failed), "FAILED"},
			{oracleBegin("e1", 1), "RUNNING"},
			{oracleEnd("e1", 1, failed), "FAILED"},
			{oracleEnd("e1", 2, failed), "FAILED"},
		}},
		{"skipped after a failure is unknown", []step{
			{oracleEnd("e1", 0, failed), "FAILED"},
			{oracleEnd("e1", 1, skipped), "UNKNOWN"},
		}},
		{"a later execution is judged on its own", []step{
			{oracleEnd("e1", 0, failed), "FAILED"},
			{oracleBegin("e2", 0), "RUNNING"},
			{oracleEnd("e2", 0, passed), "PASSED"},
		}},
		{"running becomes passed on the same attempt", []step{
			{oracleBegin("e1", 0), "RUNNING"},
			{oracleEnd("e1", 0, passed), "PASSED"},
			{oracleBegin("e1", 0), "PASSED"},
			{oracleEnd("e1", 0, passed), "PASSED"},
		}},
		{"a retry after a pass is running again", []step{
			{oracleEnd("e1", 0, passed), "PASSED"},
			{oracleBegin("e1", 1), "RUNNING"},
		}},
		{"an unknown end leaves a running attempt running", []step{
			{oracleBegin("e1", 0), "RUNNING"},
			{oracleEnd("e1", 0, unknown), "RUNNING"},
			{oracleEnd("e1", 0, failed), "FAILED"},
		}},
		{"a terminal status overwrites another terminal status", []step{
			{oracleEnd("e1", 0, failed), "FAILED"},
			{oracleEnd("e1", 0, passed), "PASSED"},
		}},
	}
	for i, sc := range scenarios {
		sc := sc
		l := newLifecycle(fmt.Sprintf("run-oracle-scripted-%d", i))
		t.Run(sc.name, func(t *testing.T) {
			om := oracleModel{}
			var trace []string
			for _, st := range sc.steps {
				trace = append(trace, st.event.String())
				if err := applyOracleEvent(ctx, fx.repo, l, st.event); err != nil {
					t.Fatalf("%s: %v", st.event, err)
				}
				om.apply(st.event)
				checkOracle(t, fx, l, om, trace)
				if got := loadTest(t, fx.db, l.runID, l.testID).Status; got != st.wantTest {
					t.Fatalf("after %s: tests.status = %s, want %s\nevents so far: %s", st.event, got, st.wantTest, strings.Join(trace, " "))
				}
			}
		})
	}

	t.Run("random events", func(t *testing.T) {
		endStatuses := []common.TestStatus{
			common.TestStatus_PASSED, common.TestStatus_PASSED, common.TestStatus_FAILED, common.TestStatus_FAILED,
			common.TestStatus_SKIPPED, common.TestStatus_BROKEN, common.TestStatus_TIMEDOUT, common.TestStatus_INTERRUPTED, common.TestStatus_UNKNOWN,
		}
		executions := []string{"e1", "e2", "e3"}
		for seed := int64(1); seed <= 30; seed++ {
			rng := rand.New(rand.NewSource(seed))
			l := newLifecycle(fmt.Sprintf("run-oracle-random-%02d", seed))
			om := oracleModel{}
			var trace []string
			for i := 0; i < 30; i++ {
				e := oracleEvent{execution: executions[rng.Intn(len(executions))], retry: int32(rng.Intn(4)), status: common.TestStatus_RUNNING}
				if rng.Intn(100) >= 35 {
					e.status = endStatuses[rng.Intn(len(endStatuses))]
				}
				trace = append(trace, e.String())
				if err := applyOracleEvent(ctx, fx.repo, l, e); err != nil {
					t.Fatalf("seed %d: %s: %v", seed, e, err)
				}
				om.apply(e)
				checkOracle(t, fx, l, om, trace)
			}
		}
	})
}

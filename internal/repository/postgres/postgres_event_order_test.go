package postgres

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	m "github.com/stanterprise/observer/internal/models"
	"github.com/stanterprise/proto-go/testsystem/v1/common"
)

// Integration tests for the commutative / idempotent / never-downgrading write rules of the
// PostgreSQL repository (postgres_merge.go). They need a real PostgreSQL (OBSERVER_POSTGRES_TEST=1).

// orderedFinalState is the state every ordering of {run.start, suite.begin, test.begin, test.end}
// must converge to (run id independent, see loadRunState).
const orderedFinalState = `run: name="ordered run" status=RUNNING
suite suite-1: external="suite-1" parent=- name="root" status=RUNNING type="ROOT" started=2024-05-01T10:00:00Z finished=- duration=-
test test-1: external="test-1" suite=suite-1 name="name-test-1" title="name-test-1" status=PASSED started=2024-05-01T10:00:00Z finished=2024-05-01T10:00:00.025Z duration=25000000 retry_index=0
attempt test-1/exec-1/0: status=PASSED started=2024-05-01T10:00:00Z finished=2024-05-01T10:00:00.025Z duration=25000000 steps=1 steps_count=1 failures=0 errors=0
stats: name="ordered run" total=1 passed=1 failed=0 flaky=0 skipped=0 broken=0 timedout=0 interrupted=0 unknown=0 not_run=0 running=0
`

// TestEventsCommuteInEveryOrder applies the four events of a test in all 24 orders. Whatever
// arrives first creates the placeholders the others need, and nothing that arrives later may
// downgrade what an earlier event established.
func TestEventsCommuteInEveryOrder(t *testing.T) {
	fx := newPostgresFixture(t)

	for n, order := range permutations(4) {
		l := newLifecycle(fmt.Sprintf("run-order-%02d", n))
		evs := []pgEvent{l.runStart(), l.suiteBegin(), l.testBegin(0), l.testEnd(common.TestStatus_PASSED, 0, oneStep("s1"))}
		ordered := make([]pgEvent, 0, len(order))
		names := make([]string, 0, len(order))
		for _, idx := range order {
			ordered = append(ordered, evs[idx])
			names = append(names, evs[idx].name)
		}
		t.Run(strings.Join(names, " > "), func(t *testing.T) {
			applyEvents(t, fx.repo, ordered...)
			if got := loadRunState(t, fx.db, l.runID); got != orderedFinalState {
				t.Errorf("state after %s differs from the expected state\n--- got ---\n%s--- want ---\n%s", strings.Join(names, " > "), got, orderedFinalState)
			}
		})
	}
}

// redeliveryScript is a whole run of one test with a retry, a failure and an error.
func redeliveryScript(l lifecycle) []pgEvent {
	return []pgEvent{
		l.runStart(),
		l.suiteBegin(),
		l.testBegin(0),
		l.testEnd(common.TestStatus_FAILED, 0, oneStep("a")),
		l.failure(0, "boom"),
		l.errorEvent(0, "oops"),
		l.testBegin(1),
		l.testEnd(common.TestStatus_PASSED, 1, oneStep("a"), oneStep("b")),
		l.suiteEnd(common.TestStatus_PASSED),
		l.runEnd(common.TestStatus_PASSED),
	}
}

const redeliveryFinalState = `run: name="ordered run" status=PASSED
suite suite-1: external="suite-1" parent=- name="root" status=PASSED type="ROOT" started=2024-05-01T10:00:00Z finished=2024-05-01T10:01:00Z duration=60000000000
test test-1: external="test-1" suite=suite-1 name="name-test-1" title="name-test-1" status=FLAKY started=2024-05-01T10:00:00Z finished=2024-05-01T10:00:01.025Z duration=25000000 retry_index=1
attempt test-1/exec-1/0: status=FAILED started=2024-05-01T10:00:00Z finished=2024-05-01T10:00:00.025Z duration=25000000 steps=1 steps_count=1 failures=1 errors=1
attempt test-1/exec-1/1: status=PASSED started=2024-05-01T10:00:01Z finished=2024-05-01T10:00:01.025Z duration=25000000 steps=2 steps_count=2 failures=0 errors=0
stats: name="ordered run" total=1 passed=0 failed=0 flaky=1 skipped=0 broken=0 timedout=0 interrupted=0 unknown=0 not_run=0 running=0
`

// TestRedeliveryIsIdempotent replays events the way at-least-once delivery does (duplicates in a
// row, the whole stream again, late duplicates of early events) and requires the state of the
// single clean pass: nothing is appended twice and nothing moves backwards.
func TestRedeliveryIsIdempotent(t *testing.T) {
	fx := newPostgresFixture(t)

	reference := newLifecycle("run-redelivery-reference")
	applyEvents(t, fx.repo, redeliveryScript(reference)...)
	want := loadRunState(t, fx.db, reference.runID)
	if want != redeliveryFinalState {
		t.Fatalf("the single clean pass does not produce the expected state\n--- got ---\n%s--- want ---\n%s", want, redeliveryFinalState)
	}

	check := func(t *testing.T, l lifecycle) {
		t.Helper()
		if got := loadRunState(t, fx.db, l.runID); got != want {
			t.Errorf("state differs from the clean pass\n--- got ---\n%s--- want ---\n%s", got, want)
		}
	}

	t.Run("every event delivered twice and three times in a row", func(t *testing.T) {
		for copies := 2; copies <= 3; copies++ {
			l := newLifecycle(fmt.Sprintf("run-redelivery-in-place-%d", copies))
			for _, ev := range redeliveryScript(l) {
				for i := 0; i < copies; i++ {
					applyEvents(t, fx.repo, ev)
				}
			}
			check(t, l)
		}
	})

	t.Run("the whole stream replayed twice", func(t *testing.T) {
		l := newLifecycle("run-redelivery-replay")
		applyEvents(t, fx.repo, redeliveryScript(l)...)
		applyEvents(t, fx.repo, redeliveryScript(l)...)
		check(t, l)
	})

	t.Run("late duplicates of every event in reverse order", func(t *testing.T) {
		l := newLifecycle("run-redelivery-late")
		script := redeliveryScript(l)
		applyEvents(t, fx.repo, script...)
		for i := len(script) - 1; i >= 0; i-- {
			applyEvents(t, fx.repo, script[i])
		}
		check(t, l)
	})
}

// TestRedeliveredFailureWithDifferentAttachmentsIsNotAppendedTwice covers the redelivery of a
// failure whose attachment metadata changed (external uploads get new keys), and the contrary: a
// genuinely different failure is kept.
func TestRedeliveredFailureWithDifferentAttachmentsIsNotAppendedTwice(t *testing.T) {
	fx := newPostgresFixture(t)
	ctx := context.Background()
	l := newLifecycle("run-failure-dedupe")
	applyEvents(t, fx.repo, l.testBegin(0))

	ts := l.t0.Add(time.Second)
	first := &m.TestFailureDocument{FailureMessage: "boom", Timestamp: &ts,
		Attachments: []map[string]interface{}{{"name": "trace", "storageKey": "key-1"}}}
	redelivered := &m.TestFailureDocument{FailureMessage: "boom", Timestamp: &ts,
		Attachments: []map[string]interface{}{{"name": "trace", "storageKey": "key-2"}}}
	later := &m.TestFailureDocument{FailureMessage: "boom", Timestamp: ptr(ts.Add(time.Second))}

	for _, doc := range []*m.TestFailureDocument{first, redelivered, first, later, later} {
		if err := fx.repo.AppendTestFailure(ctx, l.runID, l.executionID, l.testID, 0, doc); err != nil {
			t.Fatalf("append failure: %v", err)
		}
	}
	attempts := loadAttempts(t, fx.db, l.runID, l.testID)
	if len(attempts) != 1 || len(attempts[0].Failures) != 2 {
		t.Fatalf("want 1 attempt with 2 failures (the original and the later one), got %+v", attempts)
	}
	if got := attempts[0].Failures[0].Attachments[0]["storageKey"]; got != "key-1" {
		t.Errorf("the first delivery must be kept as it was, got attachment key %v", got)
	}

	errTime := l.t0.Add(2 * time.Second)
	for _, doc := range []*m.TestErrorDocument{
		{ErrorMessage: "oops", Timestamp: &errTime},
		{ErrorMessage: "oops", Timestamp: &errTime},
		{ErrorMessage: "oops again", Timestamp: &errTime},
	} {
		if err := fx.repo.AppendTestError(ctx, l.runID, l.executionID, l.testID, 0, doc); err != nil {
			t.Fatalf("append error: %v", err)
		}
	}
	attempts = loadAttempts(t, fx.db, l.runID, l.testID)
	if len(attempts[0].Errors) != 2 {
		t.Fatalf("want 2 distinct errors, got %d: %+v", len(attempts[0].Errors), attempts[0].Errors)
	}
}

func ptr[T any](v T) *T { return &v }

// TestRetryDocumentsAttachToTheirAttemptIndex: a failure or error carries the retry index of its
// event, and must land on that attempt (the consumer used to always send index 0).
func TestRetryDocumentsAttachToTheirAttemptIndex(t *testing.T) {
	fx := newPostgresFixture(t)
	l := newLifecycle("run-retry-attachment")

	applyEvents(t, fx.repo,
		l.testBegin(0),
		l.testEnd(common.TestStatus_FAILED, 0, oneStep("a")),
		l.failure(0, "first failure"),
		l.testBegin(1),
		l.failure(1, "second failure"),
		l.errorEvent(1, "second error"),
		l.testEnd(common.TestStatus_PASSED, 1, oneStep("b")),
	)

	attempts := loadAttempts(t, fx.db, l.runID, l.testID)
	if len(attempts) != 2 {
		t.Fatalf("want 2 attempts, got %d", len(attempts))
	}
	messages := func(a m.TestAttempt) (failures, errs []string) {
		for _, f := range a.Failures {
			failures = append(failures, f.FailureMessage)
		}
		for _, e := range a.Errors {
			errs = append(errs, e.ErrorMessage)
		}
		return failures, errs
	}
	f0, e0 := messages(attempts[0])
	f1, e1 := messages(attempts[1])
	if !reflect.DeepEqual(f0, []string{"first failure"}) || len(e0) != 0 {
		t.Errorf("attempt 0 holds failures %v errors %v, want only its own failure", f0, e0)
	}
	if !reflect.DeepEqual(f1, []string{"second failure"}) || !reflect.DeepEqual(e1, []string{"second error"}) {
		t.Errorf("attempt 1 holds failures %v errors %v, want its own failure and error", f1, e1)
	}
	if test := loadTest(t, fx.db, l.runID, l.testID); test.Status != "FLAKY" {
		t.Errorf("a pass after a failed attempt is FLAKY, got %s", test.Status)
	}
}

// TestAppendErrorsForMissingParentsKeepTheirText: documents are never created out of thin air.
func TestAppendErrorsForMissingParentsKeepTheirText(t *testing.T) {
	fx := newPostgresFixture(t)
	ctx := context.Background()
	l := newLifecycle("run-append-missing")
	failure := &m.TestFailureDocument{FailureMessage: "x"}
	errorDoc := &m.TestErrorDocument{ErrorMessage: "x"}

	// Before the test exists.
	wantNoTest := fmt.Sprintf("test not found: runID=%s, testID=%s", l.runID, l.testID)
	if err := fx.repo.AppendTestFailure(ctx, l.runID, l.executionID, l.testID, 0, failure); err == nil || err.Error() != wantNoTest {
		t.Errorf("failure before test.begin: got %v, want %q", err, wantNoTest)
	}
	if err := fx.repo.AppendTestError(ctx, l.runID, l.executionID, l.testID, 0, errorDoc); err == nil || err.Error() != wantNoTest {
		t.Errorf("error before test.begin: got %v, want %q", err, wantNoTest)
	}

	// The test exists but not the attempt (retry 2 never began, other execution).
	applyEvents(t, fx.repo, l.testBegin(0))
	wantNoAttempt := fmt.Sprintf("test attempt not found: runID=%s, executionID=%s, testID=%s, attemptIndex=2", l.runID, l.executionID, l.testID)
	if err := fx.repo.AppendTestFailure(ctx, l.runID, l.executionID, l.testID, 2, failure); err == nil || err.Error() != wantNoAttempt {
		t.Errorf("failure for a missing attempt: got %v, want %q", err, wantNoAttempt)
	}
	wantOtherExecution := fmt.Sprintf("test attempt not found: runID=%s, executionID=exec-other, testID=%s, attemptIndex=0", l.runID, l.testID)
	if err := fx.repo.AppendTestError(ctx, l.runID, "exec-other", l.testID, 0, errorDoc); err == nil || err.Error() != wantOtherExecution {
		t.Errorf("error for another execution: got %v, want %q", err, wantOtherExecution)
	}

	// Nothing was written by the failed calls.
	if attempts := loadAttempts(t, fx.db, l.runID, l.testID); len(attempts) != 1 || len(attempts[0].Failures) != 0 || len(attempts[0].Errors) != 0 {
		t.Errorf("failed appends must not modify anything, got %+v", attempts)
	}
}

// TestAppendResolvesTheTestByExternalIDOrID: events reference the test by its external id, rows are
// keyed by the internal id; both references must work.
func TestAppendResolvesTheTestByExternalIDOrID(t *testing.T) {
	fx := newPostgresFixture(t)
	ctx := context.Background()
	const runID = "run-append-resolve"
	test := pgTest(runID, "internal-1", "suite-1", "RUNNING")
	test.ExternalTestID = "external-1"
	attempt := pgAttempt(runID, "internal-1", "exec-1", 0, "RUNNING")
	if err := fx.repo.UpsertTestBegin(ctx, test, attempt); err != nil {
		t.Fatalf("begin: %v", err)
	}
	for _, ref := range []string{"external-1", "internal-1"} {
		if err := fx.repo.AppendTestFailure(ctx, runID, "exec-1", ref, 0, &m.TestFailureDocument{FailureMessage: "via " + ref}); err != nil {
			t.Fatalf("append via %s: %v", ref, err)
		}
	}
	attempts := loadAttempts(t, fx.db, runID, "internal-1")
	if len(attempts) != 1 || len(attempts[0].Failures) != 2 {
		t.Fatalf("both references must reach the attempt, got %+v", attempts)
	}
}

// TestNeverDowngrades walks through the merge rules of postgres_merge.go one by one.
func TestNeverDowngrades(t *testing.T) {
	fx := newPostgresFixture(t)
	ctx := context.Background()

	t.Run("a late test.begin does not undo test.end", func(t *testing.T) {
		endOnly := newLifecycle("run-late-begin-reference")
		applyEvents(t, fx.repo, endOnly.testEnd(common.TestStatus_PASSED, 0, oneStep("a")))
		want := loadRunState(t, fx.db, endOnly.runID)

		l := newLifecycle("run-late-begin")
		applyEvents(t, fx.repo, l.testEnd(common.TestStatus_PASSED, 0, oneStep("a")), l.testBegin(0), l.testBegin(0))
		if got := loadRunState(t, fx.db, l.runID); got != want {
			t.Errorf("a begin after the end changed the state\n--- got ---\n%s--- want ---\n%s", got, want)
		}
	})

	t.Run("an UNKNOWN end cannot move a running attempt", func(t *testing.T) {
		l := newLifecycle("run-unknown-end")
		applyEvents(t, fx.repo, l.testBegin(0))
		test, attempt := l.relational(l.testCase(common.TestStatus_UNKNOWN, 0, true))
		if err := fx.repo.FinalizeTestEnd(ctx, test, attempt); err != nil {
			t.Fatalf("finalize: %v", err)
		}
		if got := loadAttempts(t, fx.db, l.runID, l.testID)[0].Status; got != "RUNNING" {
			t.Errorf("attempt status = %s, want RUNNING", got)
		}
		if got := loadTest(t, fx.db, l.runID, l.testID).Status; got != "RUNNING" {
			t.Errorf("test status = %s, want RUNNING", got)
		}
	})

	t.Run("an older finish never overwrites a later finish or its duration", func(t *testing.T) {
		l := newLifecycle("run-older-finish")
		finish := func(after time.Duration) pgEvent {
			return pgEvent{"end+" + after.String(), func(ctx context.Context, repo *PostgresRepository) error {
				test, attempt := l.relational(l.testCase(common.TestStatus_PASSED, 0, true))
				end := l.t0.Add(after)
				d := after.Nanoseconds()
				test.EndTime, test.Duration = &end, &d
				attempt.EndTime, attempt.Duration = &end, &d
				return repo.FinalizeTestEnd(ctx, test, attempt)
			}}
		}
		expect := func(step string, after time.Duration) {
			t.Helper()
			test := loadTest(t, fx.db, l.runID, l.testID)
			attempt := loadAttempts(t, fx.db, l.runID, l.testID)[0]
			wantEnd, wantDuration := l.t0.Add(after).UTC(), after.Nanoseconds()
			if test.EndTime == nil || !test.EndTime.UTC().Equal(wantEnd) || test.Duration == nil || *test.Duration != wantDuration {
				t.Errorf("%s: test finished=%s duration=%s, want %s / %d", step, fmtTime(test.EndTime), fmtInt64(test.Duration), wantEnd.Format(time.RFC3339Nano), wantDuration)
			}
			if attempt.EndTime == nil || !attempt.EndTime.UTC().Equal(wantEnd) || attempt.Duration == nil || *attempt.Duration != wantDuration {
				t.Errorf("%s: attempt finished=%s duration=%s, want %s / %d", step, fmtTime(attempt.EndTime), fmtInt64(attempt.Duration), wantEnd.Format(time.RFC3339Nano), wantDuration)
			}
		}
		applyEvents(t, fx.repo, finish(50*time.Millisecond))
		expect("first finish", 50*time.Millisecond)
		applyEvents(t, fx.repo, finish(10*time.Millisecond))
		expect("older finish redelivered", 50*time.Millisecond)
		applyEvents(t, fx.repo, finish(80*time.Millisecond))
		expect("newer finish", 80*time.Millisecond)
	})

	t.Run("a suite begin after its end keeps the result", func(t *testing.T) {
		l := newLifecycle("run-suite-order")
		applyEvents(t, fx.repo, l.suiteEnd(common.TestStatus_PASSED), l.suiteBegin(), l.suiteBegin())
		suite := loadSuite(t, fx.db, l.runID, l.suiteID)
		if suite.Status != "PASSED" || suite.Name != "root" {
			t.Errorf("suite = %s/%q, want PASSED/root", suite.Status, suite.Name)
		}
		if suite.EndTime == nil || !suite.EndTime.UTC().Equal(l.t0.Add(time.Minute)) || suite.Duration == nil || *suite.Duration != time.Minute.Nanoseconds() {
			t.Errorf("suite finished=%s duration=%s, want the values of suite.end", fmtTime(suite.EndTime), fmtInt64(suite.Duration))
		}
		if suite.StartTime == nil || !suite.StartTime.UTC().Equal(l.t0) {
			t.Errorf("suite started=%s, want %s", fmtTime(suite.StartTime), l.t0.Format(time.RFC3339))
		}

		// An empty name never erases, a non-empty one overrides.
		if err := fx.repo.UpsertSuite(ctx, &m.Suite{ID: l.suiteID, RunID: l.runID, Status: "RUNNING"}); err != nil {
			t.Fatalf("suite without a name: %v", err)
		}
		if got := loadSuite(t, fx.db, l.runID, l.suiteID); got.Name != "root" || got.Status != "PASSED" {
			t.Errorf("empty values changed the suite: %s/%q", got.Status, got.Name)
		}
		if err := fx.repo.UpsertSuite(ctx, &m.Suite{ID: l.suiteID, RunID: l.runID, Name: "renamed", Status: "PASSED"}); err != nil {
			t.Fatalf("suite rename: %v", err)
		}
		if got := loadSuite(t, fx.db, l.runID, l.suiteID); got.Name != "renamed" {
			t.Errorf("a non-empty name must override, got %q", got.Name)
		}
	})

	t.Run("an UNKNOWN suite.begin cannot downgrade a suite placeholder", func(t *testing.T) {
		l := newLifecycle("run-suite-placeholder")
		applyEvents(t, fx.repo, l.testBegin(0)) // creates the suite placeholder (RUNNING)
		if err := fx.repo.UpsertSuite(ctx, m.SuiteRunToRelationalSuite(l.suiteProto(common.TestStatus_UNKNOWN, false))); err != nil {
			t.Fatalf("suite.begin: %v", err)
		}
		suite := loadSuite(t, fx.db, l.runID, l.suiteID)
		if suite.Status != "RUNNING" || suite.Name != "root" {
			t.Errorf("suite = %s/%q, want RUNNING/root (enriched, not downgraded)", suite.Status, suite.Name)
		}
	})

	t.Run("empty fields never erase and non-empty fields override", func(t *testing.T) {
		const runID = "run-empty-fields"
		full := pgTest(runID, "t1", "s1", "RUNNING")
		full.Description, full.Location = "desc", "loc"
		full.Tags = []string{"a"}
		full.Metadata = map[string]interface{}{"k": "v"}
		fullAttempt := pgAttempt(runID, "t1", "exec-1", 0, "RUNNING")
		fullAttempt.ErrorMessage, fullAttempt.StackTrace = "attempt error", "attempt stack"
		if err := fx.repo.UpsertTestBegin(ctx, full, fullAttempt); err != nil {
			t.Fatalf("first begin: %v", err)
		}

		empty := pgTest(runID, "t1", "s1", "RUNNING")
		empty.ExternalTestID, empty.Name, empty.Title = "", "", ""
		emptyAttempt := pgAttempt(runID, "t1", "exec-1", 0, "RUNNING")
		if err := fx.repo.UpsertTestBegin(ctx, empty, emptyAttempt); err != nil {
			t.Fatalf("empty begin: %v", err)
		}
		got := loadTest(t, fx.db, runID, "t1")
		if got.ExternalTestID != "t1" || got.Name != "name-t1" || got.Title != "title-t1" || got.Description != "desc" || got.Location != "loc" ||
			!reflect.DeepEqual(got.Tags, []string{"a"}) || !reflect.DeepEqual(got.Metadata, map[string]interface{}{"k": "v"}) {
			t.Errorf("an event with empty fields erased test data: %+v", got)
		}
		if a := loadAttempts(t, fx.db, runID, "t1")[0]; a.ErrorMessage != "attempt error" || a.StackTrace != "attempt stack" {
			t.Errorf("an event with empty fields erased attempt data: %q / %q", a.ErrorMessage, a.StackTrace)
		}

		override := pgTest(runID, "t1", "s1", "RUNNING")
		override.Description, override.Name = "desc2", "name2"
		override.Tags = []string{"b", "c"}
		override.Metadata = map[string]interface{}{"k2": "v2"}
		overrideAttempt := pgAttempt(runID, "t1", "exec-1", 0, "RUNNING")
		overrideAttempt.ErrorMessage = "attempt error 2"
		if err := fx.repo.UpsertTestBegin(ctx, override, overrideAttempt); err != nil {
			t.Fatalf("override begin: %v", err)
		}
		got = loadTest(t, fx.db, runID, "t1")
		if got.Description != "desc2" || got.Name != "name2" || !reflect.DeepEqual(got.Tags, []string{"b", "c"}) || !reflect.DeepEqual(got.Metadata, map[string]interface{}{"k2": "v2"}) {
			t.Errorf("non-empty values must override: %+v", got)
		}
		if a := loadAttempts(t, fx.db, runID, "t1")[0]; a.ErrorMessage != "attempt error 2" || a.StackTrace != "attempt stack" {
			t.Errorf("attempt override = %q / %q", a.ErrorMessage, a.StackTrace)
		}
	})

	t.Run("start times only move earlier and finish times only later", func(t *testing.T) {
		const runID = "run-time-bounds"
		base := time.Date(2024, 5, 1, 10, 0, 0, 0, time.UTC)
		send := func(start, end *time.Time) {
			t.Helper()
			test := pgTest(runID, "t1", "s1", "RUNNING")
			test.StartTime, test.EndTime = start, end
			attempt := pgAttempt(runID, "t1", "exec-1", 0, "RUNNING")
			attempt.StartTime, attempt.EndTime = start, end
			if err := fx.repo.UpsertTestBegin(ctx, test, attempt); err != nil {
				t.Fatalf("upsert: %v", err)
			}
		}
		at := func(d time.Duration) *time.Time { v := base.Add(d); return &v }
		expect := func(step string, start, end *time.Time) {
			t.Helper()
			test := loadTest(t, fx.db, runID, "t1")
			attempt := loadAttempts(t, fx.db, runID, "t1")[0]
			for name, got := range map[string][2]*time.Time{"test": {test.StartTime, test.EndTime}, "attempt": {attempt.StartTime, attempt.EndTime}} {
				if fmtTime(got[0]) != fmtTime(start) || fmtTime(got[1]) != fmtTime(end) {
					t.Errorf("%s: %s started=%s finished=%s, want %s / %s", step, name, fmtTime(got[0]), fmtTime(got[1]), fmtTime(start), fmtTime(end))
				}
			}
		}
		send(at(time.Hour), at(2*time.Hour))
		expect("first", at(time.Hour), at(2*time.Hour))
		send(at(0), at(time.Hour+time.Minute))
		expect("earlier start, earlier end", at(0), at(2*time.Hour))
		send(at(2*time.Hour), at(3*time.Hour))
		expect("later start, later end", at(0), at(3*time.Hour))
		send(nil, nil)
		expect("no times", at(0), at(3*time.Hour))
	})

	t.Run("attempts are keyed by execution and attempt index", func(t *testing.T) {
		l1 := newLifecycle("run-two-executions")
		l2 := l1
		l2.executionID = "exec-2"
		applyEvents(t, fx.repo, l1.testBegin(0), l1.testEnd(common.TestStatus_FAILED, 0))
		if got := loadTest(t, fx.db, l1.runID, l1.testID).Status; got != "FAILED" {
			t.Fatalf("test status after the first execution = %s, want FAILED", got)
		}
		applyEvents(t, fx.repo, l2.testBegin(0))
		if attempts := loadAttempts(t, fx.db, l1.runID, l1.testID); len(attempts) != 2 {
			t.Fatalf("the same attempt index of another execution is another attempt, got %d rows", len(attempts))
		}
		// The test status follows the latest execution only: a pass after a failure of an EARLIER
		// execution is a plain pass, not a flaky one.
		if got := loadTest(t, fx.db, l1.runID, l1.testID).Status; got != "RUNNING" {
			t.Errorf("test status while the second execution runs = %s, want RUNNING", got)
		}
		applyEvents(t, fx.repo, l2.testEnd(common.TestStatus_PASSED, 0))
		if got := loadTest(t, fx.db, l1.runID, l1.testID).Status; got != "PASSED" {
			t.Errorf("test status after the second execution = %s, want PASSED", got)
		}
	})

	t.Run("the retry index follows the attempts, not the order of delivery", func(t *testing.T) {
		l := newLifecycle("run-retry-index")
		applyEvents(t, fx.repo, l.testBegin(0), l.testEnd(common.TestStatus_FAILED, 0), l.testBegin(1), l.testEnd(common.TestStatus_PASSED, 1))
		if got := fmtInt32(loadTest(t, fx.db, l.runID, l.testID).RetryIndex); got != "1" {
			t.Fatalf("retry index = %s, want 1", got)
		}
		applyEvents(t, fx.repo, l.testBegin(0), l.testEnd(common.TestStatus_FAILED, 0), l.runStart())
		if got := fmtInt32(loadTest(t, fx.db, l.runID, l.testID).RetryIndex); got != "1" {
			t.Errorf("late duplicates and a late run.start moved the retry index to %s", got)
		}
	})
}

// TestPlaceholdersForEarlyEvents: an event may arrive before its parents.
func TestPlaceholdersForEarlyEvents(t *testing.T) {
	fx := newPostgresFixture(t)
	ctx := context.Background()

	t.Run("test.begin on an empty database creates run and suite placeholders", func(t *testing.T) {
		l := newLifecycle("run-placeholders")
		applyEvents(t, fx.repo, l.testBegin(0))

		var run m.TestRun
		if err := fx.db.Where("id = ?", l.runID).First(&run).Error; err != nil {
			t.Fatalf("run placeholder: %v", err)
		}
		if run.Status != runPlaceholderStatus || run.Name != "" {
			t.Errorf("run placeholder = %q/%q, want %q/empty", run.Status, run.Name, runPlaceholderStatus)
		}
		suite := loadSuite(t, fx.db, l.runID, l.suiteID)
		if suite.Status != suitePlaceholderStatus || suite.ExternalSuiteID != l.suiteID || suite.Name != "" {
			t.Errorf("suite placeholder = %q external %q name %q", suite.Status, suite.ExternalSuiteID, suite.Name)
		}
		if got := loadTest(t, fx.db, l.runID, l.testID).Status; got != "RUNNING" {
			t.Errorf("test status = %s, want RUNNING", got)
		}

		// run.start later enriches the placeholders and moves the run forward.
		applyEvents(t, fx.repo, l.runStart())
		if err := fx.db.Where("id = ?", l.runID).First(&run).Error; err != nil {
			t.Fatalf("run after run.start: %v", err)
		}
		if run.Name != "ordered run" || run.Status != "RUNNING" {
			t.Errorf("run after run.start = %q/%q, want %q/RUNNING", run.Name, run.Status, "ordered run")
		}
		if got := loadSuite(t, fx.db, l.runID, l.suiteID).Name; got != "root" {
			t.Errorf("run.start did not enrich the suite placeholder: name %q", got)
		}
	})

	t.Run("a child suite before its parent and its run", func(t *testing.T) {
		const runID = "run-suite-parents"
		child := &m.Suite{ID: "child", RunID: runID, ExternalSuiteID: "child", ParentSuiteID: ptr("parent"), Name: "child suite", Status: "RUNNING", Type: "FILE"}
		if err := fx.repo.UpsertSuite(ctx, child); err != nil {
			t.Fatalf("child suite.begin: %v", err)
		}
		parent := loadSuite(t, fx.db, runID, "parent")
		if parent.Status != suitePlaceholderStatus || parent.ExternalSuiteID != "parent" {
			t.Errorf("parent placeholder = %q external %q", parent.Status, parent.ExternalSuiteID)
		}
		if got := loadSuite(t, fx.db, runID, "child"); fmtString(got.ParentSuiteID) != "parent" || got.Name != "child suite" {
			t.Errorf("child = parent %s name %q", fmtString(got.ParentSuiteID), got.Name)
		}

		// The parent's own event enriches the placeholder and ends it; a redelivered begin cannot undo that.
		ended := time.Date(2024, 5, 1, 10, 5, 0, 0, time.UTC)
		for _, status := range []string{"RUNNING", "PASSED", "RUNNING"} {
			s := &m.Suite{ID: "parent", RunID: runID, ExternalSuiteID: "parent", Name: "parent suite", Status: status, Type: "PROJECT"}
			if status == "PASSED" {
				s.EndTime = &ended
			}
			if err := fx.repo.UpsertSuite(ctx, s); err != nil {
				t.Fatalf("parent suite %s: %v", status, err)
			}
		}
		if got := loadSuite(t, fx.db, runID, "parent"); got.Status != "PASSED" || got.Name != "parent suite" || got.Type != "PROJECT" || fmtTime(got.EndTime) != fmtTime(&ended) {
			t.Errorf("parent = %s/%q/%s finished %s, want PASSED/parent suite/PROJECT", got.Status, got.Name, got.Type, fmtTime(got.EndTime))
		}
	})

	t.Run("a new test without a suite id is rejected and nothing is written", func(t *testing.T) {
		const runID = "run-no-suite"
		test := pgTest(runID, "t1", "", "RUNNING")
		err := fx.repo.UpsertTestBegin(ctx, test, pgAttempt(runID, "t1", "exec-1", 0, "RUNNING"))
		if err == nil || err.Error() != "suite id is required for new relational test" {
			t.Fatalf("error = %v, want the suite id error", err)
		}
		for _, table := range []string{"runs", "suites", "tests", "test_attempts"} {
			column := "run_id"
			if table == "runs" {
				column = "id"
			}
			var n int64
			if err := fx.db.Table(table).Where(column+" = ?", runID).Count(&n).Error; err != nil {
				t.Fatalf("count %s: %v", table, err)
			}
			if n != 0 {
				t.Errorf("%s has %d rows for the rejected event, want none (the statement is atomic)", table, n)
			}
		}

		// An existing test keeps its suite when a later event does not carry one.
		if err := fx.repo.UpsertTestBegin(ctx, pgTest(runID, "t1", "s1", "RUNNING"), pgAttempt(runID, "t1", "exec-1", 0, "RUNNING")); err != nil {
			t.Fatalf("begin with a suite: %v", err)
		}
		end := pgTest(runID, "t1", "", "PASSED")
		endAttempt := pgAttempt(runID, "t1", "exec-1", 0, "PASSED")
		if err := fx.repo.FinalizeTestEnd(ctx, end, endAttempt); err != nil {
			t.Fatalf("end without a suite id: %v", err)
		}
		if got := loadTest(t, fx.db, runID, "t1"); fmtString(got.SuiteID) != "s1" || got.Status != "PASSED" {
			t.Errorf("test = suite %s status %s, want s1/PASSED", fmtString(got.SuiteID), got.Status)
		}
	})
}

// TestPlannedRunStartNeverOverridesWhatTestEventsEstablished: the planned status of run.start must
// not win over the status that test events derived from the attempts, whatever the delivery order.
// Two defects used to break that, both found by TestConcurrentWritersDoNotDeadlock:
//   - a planned NOT_RUN and the status UNKNOWN had the same rank and ties go to the incoming status,
//     so a run.start applied after an UNKNOWN test.end left NOT_RUN where the other order left
//     UNKNOWN (the status table now ranks NOT_RUN below UNKNOWN);
//   - a planned status of a terminal rank (a reporter may plan SKIPPED) ties with any result, so a
//     late or redelivered run.start replaced a PASSED/FAILED test (run.start no longer touches the
//     status of a test that already has attempts).
func TestPlannedRunStartNeverOverridesWhatTestEventsEstablished(t *testing.T) {
	fx := newPostgresFixture(t)

	cases := []struct{ planned, end common.TestStatus }{
		{common.TestStatus_NOT_RUN, common.TestStatus_UNKNOWN},
		{common.TestStatus_NOT_RUN, common.TestStatus_SKIPPED},
		{common.TestStatus_NOT_RUN, common.TestStatus_PASSED},
		{common.TestStatus_SKIPPED, common.TestStatus_UNKNOWN},
		{common.TestStatus_SKIPPED, common.TestStatus_PASSED},
		{common.TestStatus_SKIPPED, common.TestStatus_FAILED},
	}
	for _, tc := range cases {
		var reference string
		for n, order := range permutations(3) {
			l := newLifecycle(fmt.Sprintf("run-planned-%s-%s-%d", tc.planned, tc.end, n))
			evs := []pgEvent{l.runStartPlanned(tc.planned), l.suiteBegin(), l.testEnd(tc.end, 0, oneStep("a"))}
			ordered := make([]pgEvent, 0, len(order)+1)
			names := make([]string, 0, len(order))
			for _, idx := range order {
				ordered = append(ordered, evs[idx])
				names = append(names, evs[idx].name)
			}
			// A redelivered run.start after everything else must not change anything either.
			ordered = append(ordered, evs[0])

			applyEvents(t, fx.repo, ordered...)
			got := loadRunState(t, fx.db, l.runID)
			if test := loadTest(t, fx.db, l.runID, l.testID); test.Status != tc.end.String() {
				t.Errorf("planned %s, end %s, %s: test status = %s, want %s", tc.planned, tc.end, strings.Join(names, " > "), test.Status, tc.end)
			}
			if n == 0 {
				reference = got
				continue
			}
			if got != reference {
				t.Errorf("planned %s, end %s: the order %s ends in another state than the first order\n--- got ---\n%s--- want ---\n%s",
					tc.planned, tc.end, strings.Join(names, " > "), got, reference)
			}
		}
	}
}

// TestPlannedTestStatusAssignmentOfBulkUpserts runs the status assignment that multi-row run.start
// upserts use (sqlPlannedTestStatus) in a statement of the shape the bulk writer builds: a planned
// status moves a test without attempts forward, never backwards, and never touches the status of a
// test that has attempts.
func TestPlannedTestStatusAssignmentOfBulkUpserts(t *testing.T) {
	fx := newPostgresFixture(t)
	ctx := context.Background()
	const runID = "run-bulk-planned"
	seedRunSuite(t, fx.db, runID, "s1")

	// t-attempt has an attempt (derived PASSED); t-planned only exists as a plan.
	if err := fx.repo.FinalizeTestEnd(ctx, pgTest(runID, "t-attempt", "s1", "PASSED"), pgAttempt(runID, "t-attempt", "exec-1", 0, "PASSED")); err != nil {
		t.Fatalf("finalize: %v", err)
	}

	bulk := func(planned string) {
		t.Helper()
		now := time.Now()
		statement := "INSERT INTO tests AS t (" + testInsertColumns + ") VALUES " +
			"(?, ?, NULL, ?, NULL, NULL, NULL, ?, NULL, NULL, NULL, NULL, NULL, NULL, NULL, NULL, NULL, ?, ?), " +
			"(?, ?, NULL, ?, NULL, NULL, NULL, ?, NULL, NULL, NULL, NULL, NULL, NULL, NULL, NULL, NULL, ?, ?) " +
			"ON CONFLICT (id, run_id) DO UPDATE SET " + testMergeAssignments("t", sqlPlannedTestStatus("t"))
		// Rows sorted by primary key: the lock order of postgres_merge.go.
		err := fx.db.Exec(statement,
			"t-attempt", runID, "s1", planned, now, now,
			"t-planned", runID, "s1", planned, now, now).Error
		if err != nil {
			t.Fatalf("bulk upsert of planned status %s: %v", planned, err)
		}
	}
	status := func(testID string) string { return loadTest(t, fx.db, runID, testID).Status }

	steps := []struct {
		planned                string
		wantAttempt, wantPlain string
	}{
		{"NOT_RUN", "PASSED", "NOT_RUN"}, // first plan creates t-planned
		{"SKIPPED", "PASSED", "SKIPPED"}, // a terminal plan moves a test without attempts, never one with attempts
		{"NOT_RUN", "PASSED", "SKIPPED"}, // a planned status never moves backwards
		{"UNKNOWN", "PASSED", "SKIPPED"}, // nor does an indecisive one
		{"RUNNING", "PASSED", "SKIPPED"}, // nor a running one
		{"SKIPPED", "PASSED", "SKIPPED"}, // redelivery of the same plan
		{"FAILED", "PASSED", "FAILED"},   // results overwrite each other for tests without attempts
		{"NOT_RUN", "PASSED", "FAILED"},  // and a redelivered older plan changes nothing
		{"FAILED", "PASSED", "FAILED"},   // idempotent
		{"SKIPPED", "PASSED", "SKIPPED"}, // last writer wins between two results of a test without attempts
	}
	for _, step := range steps {
		bulk(step.planned)
		if got := status("t-attempt"); got != step.wantAttempt {
			t.Errorf("after planned %s: test with attempts = %s, want %s", step.planned, got, step.wantAttempt)
		}
		if got := status("t-planned"); got != step.wantPlain {
			t.Errorf("after planned %s: test without attempts = %s, want %s", step.planned, got, step.wantPlain)
		}
	}
}

// TestEnsureSuitePlaceholders: the bulk writers create the suites their tests reference with one
// statement. Missing suites become RUNNING placeholders without a parent, existing suites are
// untouched, duplicates and empty ids are ignored, and a transaction that has updated an existing
// suite does not hold the statement up (only rows that are missing are offered to the insert).
func TestEnsureSuitePlaceholders(t *testing.T) {
	fx := newPostgresFixture(t)
	const runID = "run-suite-placeholders"
	seedRunSuite(t, fx.db, runID, "kept")
	if err := fx.db.Exec("UPDATE suites SET name = 'kept name', status = 'PASSED' WHERE id = 'kept' AND run_id = ?", runID).Error; err != nil {
		t.Fatalf("prepare the existing suite: %v", err)
	}

	fx.rec.Reset()
	if err := ensureSuitePlaceholders(fx.db, runID, []string{"b", "", "a", "kept", "b"}, time.Now()); err != nil {
		t.Fatalf("ensureSuitePlaceholders: %v", err)
	}
	if got := len(fx.rec.GormStatements()); got != 1 {
		t.Errorf("ensureSuitePlaceholders issued %d statements, want 1:\n%s", got, strings.Join(fx.rec.GormStatements(), "\n"))
	}
	for _, id := range []string{"a", "b"} {
		suite := loadSuite(t, fx.db, runID, id)
		if suite.Status != suitePlaceholderStatus || suite.ExternalSuiteID != id || suite.ParentSuiteID != nil || suite.Name != "" {
			t.Errorf("placeholder %s = status %q external %q parent %s name %q", id, suite.Status, suite.ExternalSuiteID, fmtString(suite.ParentSuiteID), suite.Name)
		}
	}
	if kept := loadSuite(t, fx.db, runID, "kept"); kept.Status != "PASSED" || kept.Name != "kept name" {
		t.Errorf("the existing suite changed: %s/%q", kept.Status, kept.Name)
	}
	var count int64
	if err := fx.db.Model(&m.Suite{}).Where("run_id = ?", runID).Count(&count).Error; err != nil || count != 3 {
		t.Errorf("suites of the run = %d (%v), want 3", count, err)
	}

	// Nothing to create, nothing sent; repeating is a no-op.
	fx.rec.Reset()
	for _, ids := range [][]string{nil, {""}, {"a", "b", "kept"}} {
		if err := ensureSuitePlaceholders(fx.db, runID, ids, time.Now()); err != nil {
			t.Fatalf("ensureSuitePlaceholders(%v): %v", ids, err)
		}
	}
	if got := len(fx.rec.GormStatements()); got != 1 {
		t.Errorf("empty id lists must not send a statement: %d statements for three calls, want 1", got)
	}

	// A transaction that updated an existing suite and stays open must not block the statement.
	holder := beginHolder(t, fx)
	if err := holder.Exec("UPDATE suites SET description = 'held' WHERE id = 'kept' AND run_id = ?", runID).Error; err != nil {
		t.Fatalf("update the existing suite: %v", err)
	}
	finished, err := within(10*time.Second, func() error {
		return ensureSuitePlaceholders(fx.db, runID, []string{"c", "kept"}, time.Now())
	})
	if !finished {
		t.Fatal("ensureSuitePlaceholders queued behind a transaction that updated an existing suite")
	}
	if err != nil {
		t.Fatalf("ensureSuitePlaceholders while a suite is locked: %v", err)
	}
	if got := loadSuite(t, fx.db, runID, "c").Status; got != suitePlaceholderStatus {
		t.Errorf("placeholder c status = %q, want %q", got, suitePlaceholderStatus)
	}
}

package postgres

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	m "github.com/stanterprise/observer/internal/models"
	"github.com/stanterprise/proto-go/testsystem/v1/common"
	"github.com/stanterprise/proto-go/testsystem/v1/entities"
	"github.com/stanterprise/proto-go/testsystem/v1/events"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"
	"gorm.io/gorm"
)

// Event scripting for the PostgreSQL integration tests. A lifecycle builds the repository calls the
// NATS consumer makes for the events of ONE test of ONE run, with the same mappers the handlers use
// (m.TestCaseRunToRelationalTest, m.TestCaseRunToRelationalAttempt, m.SuiteRunToRelationalSuite), so
// the tests feed the repository realistic payloads. Every timestamp is derived from t0, never from
// the wall clock, so replays of an event are byte-for-byte the same event (redelivery).

const lifecycleDuration = 25 * time.Millisecond

type lifecycle struct {
	runID       string
	suiteID     string
	testID      string
	executionID string
	t0          time.Time
}

func newLifecycle(runID string) lifecycle {
	return lifecycle{
		runID:       runID,
		suiteID:     "suite-1",
		testID:      "test-1",
		executionID: "exec-1",
		t0:          time.Date(2024, 5, 1, 10, 0, 0, 0, time.UTC),
	}
}

// pgEvent is one repository call; apply must be safe to run any number of times (redelivery).
type pgEvent struct {
	name  string
	apply func(ctx context.Context, repo *PostgresRepository) error
}

// applyEvents runs the events in order and fails the test on the first error.
func applyEvents(t testing.TB, repo *PostgresRepository, evs ...pgEvent) {
	t.Helper()
	ctx := context.Background()
	for _, ev := range evs {
		if err := ev.apply(ctx, repo); err != nil {
			t.Fatalf("event %s: %v", ev.name, err)
		}
	}
}

// attemptStart is the start time of attempt `retry`: attempts begin one second apart.
func (l lifecycle) attemptStart(retry int32) time.Time {
	return l.t0.Add(time.Duration(retry) * time.Second)
}

func (l lifecycle) attemptEnd(retry int32) time.Time {
	return l.attemptStart(retry).Add(lifecycleDuration)
}

// testCase is the TestCaseRun the reporter sends with test.begin (ended=false) or test.end.
func (l lifecycle) testCase(status common.TestStatus, retry int32, ended bool) *entities.TestCaseRun {
	tc := &entities.TestCaseRun{
		Id:          l.testID,
		RunId:       l.runID,
		ExecutionId: l.executionID,
		TestSuiteId: l.suiteID,
		Name:        "name-" + l.testID,
		Status:      status,
		RetryIndex:  retry,
		StartTime:   timestamppb.New(l.attemptStart(retry)),
		Timeout:     30000,
	}
	if ended {
		tc.EndTime = timestamppb.New(l.attemptEnd(retry))
		tc.Duration = durationpb.New(lifecycleDuration)
	}
	return tc
}

// relational maps a TestCaseRun the way handleTestBegin / handleTestEnd do.
func (l lifecycle) relational(tc *entities.TestCaseRun) (*m.Test, *m.TestAttempt) {
	return m.TestCaseRunToRelationalTest(tc), m.TestCaseRunToRelationalAttempt(tc, []map[string]interface{}{})
}

// runStart is run.start with one suite that embeds the planned test (status NOT_RUN).
func (l lifecycle) runStart() pgEvent {
	return l.runStartPlanned(common.TestStatus_NOT_RUN)
}

// runStartPlanned is run.start whose planned test carries the given status (a reporter may plan a
// test as SKIPPED, a terminal status).
func (l lifecycle) runStartPlanned(status common.TestStatus) pgEvent {
	name := "run.start"
	if status != common.TestStatus_NOT_RUN {
		name = fmt.Sprintf("run.start(planned %s)", status)
	}
	return pgEvent{name, func(ctx context.Context, repo *PostgresRepository) error {
		planned := l.testCase(status, 0, false)
		planned.StartTime = nil
		suite := &entities.TestSuiteRun{
			Id:        l.suiteID,
			RunId:     l.runID,
			Name:      "root",
			TestCases: []*entities.TestCaseRun{planned},
		}
		return repo.HandleRunStart(ctx, &events.ReportRunStartEventRequest{
			RunId:       l.runID,
			Name:        "ordered run",
			ExecutionId: l.executionID,
			TestSuites:  []*entities.TestSuiteRun{suite},
		})
	}}
}

func (l lifecycle) runEnd(status common.TestStatus) pgEvent {
	return pgEvent{"run.end", func(ctx context.Context, repo *PostgresRepository) error {
		start := timestamppb.New(l.t0)
		duration := durationpb.New(time.Minute)
		end := timestamppb.New(l.t0.Add(time.Minute))
		return repo.HandleRunEnd(ctx, &events.TestRunEndEventRequest{
			RunId: l.runID, ExecutionId: l.executionID, FinalStatus: status,
			StartTime: start, Duration: duration, EndTime: end,
		})
	}}
}

func (l lifecycle) suiteProto(status common.TestStatus, ended bool) *entities.TestSuiteRun {
	suite := &entities.TestSuiteRun{
		Id:        l.suiteID,
		RunId:     l.runID,
		Name:      "root",
		Status:    status,
		StartTime: timestamppb.New(l.t0),
	}
	if ended {
		suite.EndTime = timestamppb.New(l.t0.Add(time.Minute))
		suite.Duration = durationpb.New(time.Minute)
	}
	return suite
}

func (l lifecycle) suiteBegin() pgEvent {
	return pgEvent{"suite.begin", func(ctx context.Context, repo *PostgresRepository) error {
		return repo.UpsertSuite(ctx, m.SuiteRunToRelationalSuite(l.suiteProto(common.TestStatus_RUNNING, false)))
	}}
}

func (l lifecycle) suiteEnd(status common.TestStatus) pgEvent {
	return pgEvent{"suite.end", func(ctx context.Context, repo *PostgresRepository) error {
		return repo.UpsertSuite(ctx, m.SuiteRunToRelationalSuite(l.suiteProto(status, true)))
	}}
}

func (l lifecycle) testBegin(retry int32) pgEvent {
	return pgEvent{fmt.Sprintf("test.begin(%d)", retry), func(ctx context.Context, repo *PostgresRepository) error {
		test, attempt := l.relational(l.testCase(common.TestStatus_RUNNING, retry, false))
		return repo.UpsertTestBegin(ctx, test, attempt)
	}}
}

// testEnd is test.end followed by the stats bridge of handleTestEnd. Steps are attached like the
// consumer does when the step buffer had steps (StepsCount = the number of top-level steps).
func (l lifecycle) testEnd(status common.TestStatus, retry int32, steps ...*m.StepDocument) pgEvent {
	return pgEvent{fmt.Sprintf("test.end(%d,%s)", retry, status), func(ctx context.Context, repo *PostgresRepository) error {
		test, attempt := l.relational(l.testCase(status, retry, true))
		if len(steps) > 0 {
			payload, err := m.StepFromDocuments(steps)
			if err != nil {
				return err
			}
			attempt.Steps = payload
			attempt.StepsCount = int32(len(steps))
		}
		if err := repo.FinalizeTestEnd(ctx, test, attempt); err != nil {
			return err
		}
		return repo.RecomputeRunStats(ctx, l.runID)
	}}
}

func (l lifecycle) failure(retry int32, message string) pgEvent {
	return pgEvent{fmt.Sprintf("test.failure(%d,%s)", retry, message), func(ctx context.Context, repo *PostgresRepository) error {
		ts := l.attemptStart(retry).Add(10 * time.Millisecond)
		return repo.AppendTestFailure(ctx, l.runID, l.executionID, l.testID, retry,
			&m.TestFailureDocument{FailureMessage: message, StackTrace: "stack of " + message, Timestamp: &ts, Attachments: []map[string]interface{}{}})
	}}
}

func (l lifecycle) errorEvent(retry int32, message string) pgEvent {
	return pgEvent{fmt.Sprintf("test.error(%d,%s)", retry, message), func(ctx context.Context, repo *PostgresRepository) error {
		ts := l.attemptStart(retry).Add(11 * time.Millisecond)
		return repo.AppendTestError(ctx, l.runID, l.executionID, l.testID, retry,
			&m.TestErrorDocument{ErrorMessage: message, StackTrace: "stack of " + message, Timestamp: &ts, Attachments: []map[string]interface{}{}})
	}}
}

func oneStep(id string) *m.StepDocument { return &m.StepDocument{ID: id, Title: "step " + id} }

func fmtTime(ts *time.Time) string {
	if ts == nil {
		return "-"
	}
	return ts.UTC().Format(time.RFC3339Nano)
}

func fmtInt64(v *int64) string {
	if v == nil {
		return "-"
	}
	return fmt.Sprint(*v)
}

func fmtInt32(v *int32) string {
	if v == nil {
		return "-"
	}
	return fmt.Sprint(*v)
}

func fmtString(v *string) string {
	if v == nil {
		return "-"
	}
	return *v
}

// loadRunState renders everything the repository stored for one run as stable text: no row ids that
// depend on the clock, no created/updated timestamps, no stats duration, and the run id replaced by
// "<run>" (a run without a name is named after its id in run_stats). Equal text means equal
// observable state, so tests compare states with plain string equality and get a readable diff.
func loadRunState(t testing.TB, db *gorm.DB, runID string) string {
	t.Helper()
	var b strings.Builder

	var run m.TestRun
	if err := db.Where("id = ?", runID).First(&run).Error; err != nil {
		b.WriteString("run: <none>\n")
	} else {
		fmt.Fprintf(&b, "run: name=%q status=%s\n", run.Name, run.Status)
	}

	var suites []m.Suite
	if err := db.Where("run_id = ?", runID).Order("id").Find(&suites).Error; err != nil {
		t.Fatalf("load suites: %v", err)
	}
	for _, s := range suites {
		fmt.Fprintf(&b, "suite %s: external=%q parent=%s name=%q status=%s type=%q started=%s finished=%s duration=%s\n",
			s.ID, s.ExternalSuiteID, fmtString(s.ParentSuiteID), s.Name, s.Status, s.Type, fmtTime(s.StartTime), fmtTime(s.EndTime), fmtInt64(s.Duration))
	}

	var tests []m.Test
	if err := db.Where("run_id = ?", runID).Order("id").Find(&tests).Error; err != nil {
		t.Fatalf("load tests: %v", err)
	}
	for _, tc := range tests {
		fmt.Fprintf(&b, "test %s: external=%q suite=%s name=%q title=%q status=%s started=%s finished=%s duration=%s retry_index=%s\n",
			tc.ID, tc.ExternalTestID, fmtString(tc.SuiteID), tc.Name, tc.Title, tc.Status, fmtTime(tc.StartTime), fmtTime(tc.EndTime), fmtInt64(tc.Duration), fmtInt32(tc.RetryIndex))
	}

	var attempts []m.TestAttempt
	if err := db.Where("run_id = ?", runID).Order("test_id, execution_id, attempt_index").Find(&attempts).Error; err != nil {
		t.Fatalf("load attempts: %v", err)
	}
	for _, a := range attempts {
		fmt.Fprintf(&b, "attempt %s/%s/%d: status=%s started=%s finished=%s duration=%s steps=%s steps_count=%d failures=%d errors=%d\n",
			a.TestID, a.ExecutionID, a.AttemptIndex, a.Status, fmtTime(a.StartTime), fmtTime(a.EndTime), fmtInt64(a.Duration),
			stepsLabel(t, a.Steps), a.StepsCount, len(a.Failures), len(a.Errors))
	}

	var stats m.RunStat
	if err := db.Where("run_id = ?", runID).First(&stats).Error; err != nil {
		b.WriteString("stats: <none>\n")
	} else {
		fmt.Fprintf(&b, "stats: name=%q total=%d passed=%d failed=%d flaky=%d skipped=%d broken=%d timedout=%d interrupted=%d unknown=%d not_run=%d running=%d\n",
			stats.Name, stats.Total, stats.Passed, stats.Failed, stats.Flaky, stats.Skipped, stats.Broken, stats.TimedOut, stats.Interrupted, stats.Unknown, stats.NotRun, stats.Running)
	}
	return strings.ReplaceAll(b.String(), runID, "<run>")
}

func stepsLabel(t testing.TB, steps *m.Step) string {
	t.Helper()
	if steps == nil {
		return "-"
	}
	var decoded []json.RawMessage
	if err := json.Unmarshal(*steps, &decoded); err != nil {
		t.Fatalf("decode stored steps %s: %v", string(*steps), err)
	}
	return fmt.Sprint(len(decoded))
}

// loadAttempts returns the attempt rows of one test of one run, ordered by (execution, index).
func loadAttempts(t testing.TB, db *gorm.DB, runID, testID string) []m.TestAttempt {
	t.Helper()
	var attempts []m.TestAttempt
	if err := db.Where("run_id = ? AND test_id = ?", runID, testID).Order("execution_id, attempt_index").Find(&attempts).Error; err != nil {
		t.Fatalf("load attempts of %s/%s: %v", runID, testID, err)
	}
	return attempts
}

func loadTest(t testing.TB, db *gorm.DB, runID, testID string) m.Test {
	t.Helper()
	var test m.Test
	if err := db.Where("run_id = ? AND id = ?", runID, testID).First(&test).Error; err != nil {
		t.Fatalf("load test %s/%s: %v", runID, testID, err)
	}
	return test
}

func loadSuite(t testing.TB, db *gorm.DB, runID, suiteID string) m.Suite {
	t.Helper()
	var suite m.Suite
	if err := db.Where("run_id = ? AND id = ?", runID, suiteID).First(&suite).Error; err != nil {
		t.Fatalf("load suite %s/%s: %v", runID, suiteID, err)
	}
	return suite
}

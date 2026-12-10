package postgres

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	m "github.com/stanterprise/observer/internal/models"
)

// testAttemptParamCount is the number of positional parameters of testAttemptUpsertSQL; it must
// match the "p" CTE and testAttemptUpsertArgs (a unit test checks the three agree).
const testAttemptParamCount = 33

// testAttemptUpsertSQL is the single statement behind UpsertTestBegin and FinalizeTestEnd. One round
// trip creates the missing run/suite placeholders, upserts the test row (status re-derived from the
// attempts of the current execution) and upserts the attempt row (steps included).
//
// The data-modifying CTEs run in a fixed order (runs, suites, tests, attempts: the lock order of
// postgres_merge.go): every step reads the order gate (sqlOrderGate) of the previous step, aliased
// p like the parameter CTE, instead of p itself, so it cannot get its first row before the previous
// step has finished, whatever the planner filters first. The aggregate is computed from the
// statement snapshot (the other attempts) plus the merged current attempt, so it is exact whenever
// the events of one test are applied one at a time, which the (run_id, test_id) partitioning
// guarantees; any later event of the test recomputes it. The test's retry_index is derived the same
// way, as the highest attempt index of the current execution, so a redelivered begin of an earlier
// retry cannot move it back.
var testAttemptUpsertSQL = buildTestAttemptUpsertSQL()

func buildTestAttemptUpsertSQL() string {
	const currentAttemptKey = "a.run_id = p.run_id AND a.test_id = p.test_id AND a.execution_id = p.execution_id"

	var b strings.Builder
	b.WriteString(`WITH p AS (
  SELECT ?::text AS run_id, ?::text AS test_id, ?::text AS suite_id, ?::text AS external_test_id,
         ?::text AS name, ?::text AS title, ?::text AS description, ?::text AS location, ?::text AS test_status,
         ?::timestamptz AS t_started_at, ?::timestamptz AS t_finished_at, ?::bigint AS t_duration,
         ?::jsonb AS t_metadata, ?::jsonb AS t_tags, ?::int AS retry_count, ?::int AS retry_index, ?::int AS timeout,
         ?::text AS attempt_id, ?::text AS execution_id, ?::int AS attempt_index, ?::text AS a_status,
         ?::text AS a_expected_status, ?::text AS a_outcome,
         ?::timestamptz AS a_started_at, ?::timestamptz AS a_finished_at, ?::bigint AS a_duration,
         ?::jsonb AS a_attachments, ?::text AS a_error_message, ?::text AS a_stack_trace, ?::jsonb AS a_error_list,
         ?::jsonb AS a_steps, ?::int AS a_steps_count, ?::timestamptz AS now_at
), run_ph AS (
  INSERT INTO runs (id, status, created_at, updated_at)
  SELECT p.run_id, '` + runPlaceholderStatus + `', p.now_at, p.now_at FROM p
   WHERE NOT EXISTS (SELECT 1 FROM runs r WHERE r.id = p.run_id)
  ON CONFLICT (id) DO NOTHING
  RETURNING 1 AS ok
), ` + sqlOrderGate("g_run", "p", "run_ph") + `, suite_ph AS (
  INSERT INTO suites (id, run_id, external_suite_id, status, created_at, updated_at)
  SELECT p.suite_id, p.run_id, p.suite_id, '` + suitePlaceholderStatus + `', p.now_at, p.now_at
    FROM g_run p
   WHERE p.suite_id IS NOT NULL
     AND NOT EXISTS (SELECT 1 FROM suites s WHERE s.id = p.suite_id AND s.run_id = p.run_id)
  ON CONFLICT (id, run_id) DO NOTHING
  RETURNING 1 AS ok
), ` + sqlOrderGate("g_suite", "g_run", "suite_ph") + `, cur AS (
  SELECT a.status, a.outcome, a.created_at
    FROM test_attempts a, p
   WHERE ` + currentAttemptKey + ` AND a.attempt_index = p.attempt_index
), src AS (
  SELECT a.status, a.outcome, a.created_at, a.attempt_index
    FROM test_attempts a, p
   WHERE ` + currentAttemptKey + ` AND a.attempt_index <> p.attempt_index
  UNION ALL
  SELECT ` + sqlForwardStatus("cur.status", "p.a_status") + ` AS status,
         COALESCE(NULLIF(p.a_outcome, ''), cur.outcome, '') AS outcome,
         COALESCE(cur.created_at, p.now_at) AS created_at, p.attempt_index
    FROM p LEFT JOIN cur ON true
), agg AS (
  SELECT ` + sqlAttemptAggregate("src") + ` AS status,
         (SELECT max(src.attempt_index) FROM src) AS latest_index
), test_up AS (
  INSERT INTO tests AS t (` + testInsertColumns + `)
  SELECT p.test_id, p.run_id, p.external_test_id,
         COALESCE(p.suite_id, (SELECT t0.suite_id FROM tests t0 WHERE t0.run_id = p.run_id AND t0.id = p.test_id)),
         p.name, p.title, p.description,
         COALESCE(NULLIF((SELECT agg.status FROM agg), ''), p.test_status),
         p.t_started_at, p.t_finished_at, p.t_duration, p.t_metadata, p.t_tags, p.location,
         p.retry_count,
         (CASE WHEN p.retry_index IS NULL THEN NULL ELSE (SELECT agg.latest_index FROM agg) END),
         p.timeout, p.now_at, p.now_at
    FROM g_suite p
  ON CONFLICT (id, run_id) DO UPDATE SET
    `)
	b.WriteString(testMergeAssignments("t", "COALESCE(NULLIF(EXCLUDED.status, ''), t.status)"))
	b.WriteString(`
  RETURNING 1 AS ok
), ` + sqlOrderGate("g_test", "g_suite", "test_up") + `
INSERT INTO test_attempts AS a (id, run_id, execution_id, test_id, attempt_index, status, started_at, finished_at,
                                expected_status, outcome, duration, steps, steps_count, attachments, error_message, stack_trace, error_list,
                                created_at, updated_at)
SELECT p.attempt_id, p.run_id, p.execution_id, p.test_id, p.attempt_index, p.a_status, p.a_started_at, p.a_finished_at,
       p.a_expected_status, p.a_outcome,
       p.a_duration, p.a_steps, (CASE WHEN p.a_steps IS NOT NULL THEN COALESCE(p.a_steps_count, 0) ELSE 0 END),
       p.a_attachments, p.a_error_message, p.a_stack_trace, p.a_error_list, p.now_at, p.now_at
  FROM g_test p
ON CONFLICT (run_id, test_id, execution_id, attempt_index) DO UPDATE SET
    `)
	b.WriteString(attemptMergeAssignments("a"))
	return b.String()
}

// testAttemptUpsertArgs lists the statement parameters in the order of the "p" CTE.
func testAttemptUpsertArgs(test *m.Test, attempt *m.TestAttempt, now time.Time) ([]interface{}, error) {
	metadata, err := jsonParam(test.Metadata)
	if err != nil {
		return nil, fmt.Errorf("marshal test metadata: %w", err)
	}
	tags, err := jsonParam(test.Tags)
	if err != nil {
		return nil, fmt.Errorf("marshal test tags: %w", err)
	}
	attachments, err := jsonParam(attempt.Attachments)
	if err != nil {
		return nil, fmt.Errorf("marshal attempt attachments: %w", err)
	}
	errorList, err := jsonParam(attempt.ErrorList)
	if err != nil {
		return nil, fmt.Errorf("marshal attempt error list: %w", err)
	}

	var suiteID interface{}
	if test.SuiteID != nil && *test.SuiteID != "" {
		suiteID = *test.SuiteID
	}
	var steps interface{}
	if attempt.Steps != nil && len(*attempt.Steps) > 0 {
		steps = string(*attempt.Steps)
	}

	return []interface{}{
		test.RunID, test.ID, suiteID, test.ExternalTestID,
		test.Name, test.Title, test.Description, test.Location, test.Status,
		timeParam(test.StartTime), timeParam(test.EndTime), int64Param(test.Duration),
		metadata, tags, int32Param(test.RetryCount), int32Param(test.RetryIndex), int32Param(test.Timeout),
		attempt.ID, attempt.ExecutionID, attempt.AttemptIndex, attempt.Status,
		attempt.ExpectedStatus, attempt.Outcome,
		timeParam(attempt.StartTime), timeParam(attempt.EndTime), int64Param(attempt.Duration),
		attachments, attempt.ErrorMessage, attempt.StackTrace, errorList,
		steps, attempt.StepsCount, now,
	}, nil
}

// upsertTestAttempt runs testAttemptUpsertSQL for the test and its current attempt in ONE
// statement. It sets the CreatedAt/UpdatedAt/ID fields of the inputs like the earlier
// implementation did.
func (r *PostgresRepository) upsertTestAttempt(ctx context.Context, test *m.Test, attempt *m.TestAttempt) error {
	now := time.Now()
	test.CreatedAt = now
	test.UpdatedAt = now
	attempt.CreatedAt = now
	attempt.UpdatedAt = now
	attempt.ID = m.BuildTestAttemptID(test.RunID, test.ID, attempt.ExecutionID, attempt.AttemptIndex)

	args, err := testAttemptUpsertArgs(test, attempt, now)
	if err != nil {
		return err
	}
	if err := r.db.WithContext(ctx).Exec(testAttemptUpsertSQL, args...).Error; err != nil {
		return mapTestAttemptUpsertError(err)
	}
	return nil
}

// mapTestAttemptUpsertError keeps the error text callers saw when a new test had no suite id.
func mapTestAttemptUpsertError(err error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23502" && pgErr.TableName == "tests" && pgErr.ColumnName == "suite_id" {
		return fmt.Errorf("suite id is required for new relational test")
	}
	return fmt.Errorf("upsert test and attempt: %w", err)
}

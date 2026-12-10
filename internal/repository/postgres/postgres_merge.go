package postgres

// This file holds the merge rules shared by every PostgreSQL write path, plus the reusable SQL
// fragments (placeholders, merge assignments, attempt aggregation). Per-event handlers and the
// run.start bulk upserts compose these fragments instead of re-implementing the rules.
//
// # Why merge rules
//
// The processor applies events concurrently (partitioned consumers, several workers, several
// replicas) and JetStream redelivers messages. Any event may therefore be applied before its
// parents exist, applied twice, or applied after a later event of the same entity. Every write is
// an upsert that is commutative (order does not matter), idempotent (applying it twice equals
// once) and never moves an entity backwards:
//
//   - parents (run, suite, test) are created as placeholders with INSERT ... ON CONFLICT DO NOTHING,
//     guarded by WHERE NOT EXISTS in the per-event statements: DO NOTHING on an existing row still
//     waits for a concurrent transaction that UPDATED that row (PostgreSQL has to know whether the
//     conflicting row survives), which would queue every per-event writer of a run behind a long
//     run.start or a run.end that waits for the stats lock. The guard reads the row with the
//     statement snapshot and only attempts the insert when the row is missing; a concurrent creator
//     is still handled by ON CONFLICT;
//   - enrichment never erases: a non-empty incoming text overrides, an empty one is ignored
//     (COALESCE(NULLIF(incoming, ''), stored)); empty JSON arrays/objects never erase either;
//   - start times take LEAST, end times take GREATEST, updated_at takes GREATEST (NULLs are ignored
//     by LEAST/GREATEST in PostgreSQL);
//   - statuses only move forward, see the rank table below.
//
// # Status rank table
//
// Statuses actually used in this code base are the proto TestStatus names (UNKNOWN, PASSED,
// FAILED, SKIPPED, BROKEN, TIMEDOUT, INTERRUPTED, RUNNING, NOT_RUN), the aggregate-only FLAKY of
// a retried test, and the empty string of a row that never received a status.
//
//	rank 0  none         "" (or NULL)   the row never received a status
//	rank 1  planned      NOT_RUN        the entity is known (run.start's plan, a placeholder), nothing observed
//	rank 2  indecisive   UNKNOWN        events were observed but nothing decisive (see sqlAttemptAggregate)
//	rank 3  in progress  RUNNING
//	rank 4  terminal     PASSED, FAILED, SKIPPED, BROKEN, TIMEDOUT, INTERRUPTED, FLAKY and any
//	                     other non-empty value (an unknown status is treated as a result)
//
// An incoming status wins when it is non-empty and its rank is >= the stored rank (ties go to the
// incoming value, so two terminal statuses overwrite each other and a redelivered event is a
// no-op). A lower rank never wins: a redelivered test.begin (RUNNING) cannot undo a PASSED test,
// and a planned/indecisive status cannot undo RUNNING or a result. Every non-terminal status has
// its own rank, so merging two different non-terminal statuses gives the same result in either
// order (planned NOT_RUN of a late run.start versus a derived UNKNOWN: UNKNOWN, always); only two
// different results (say FAILED and PASSED of the same attempt) are last-writer-wins. statusRank
// and forwardStatus are the Go twins of sqlStatusRank/sqlForwardStatus; a test keeps them in lock
// step.
//
// The status of a test row that has attempts is not rank-merged: it is re-derived from the attempts
// of the current execution (sqlAttemptAggregate, equivalent to aggregateTestAttemptStatuses), and
// the attempt statuses themselves are rank-merged. Starting a retry (a new attempt) therefore
// legitimately moves a FAILED test back to RUNNING, while a redelivered begin of a finished
// attempt cannot.
//
// # Lock order
//
// Every statement that writes more than one table, and every transaction that issues several
// statements, takes row locks in the same global order: runs, then suites (parents before
// children, otherwise by primary key), then tests (by primary key), then test_attempts (by
// primary key), and the per-run advisory lock used by the run_stats recompute (see
// lockRunStats) last. Multi-row statements must sort their rows by primary key and must not
// contain the same primary key twice (ON CONFLICT DO UPDATE cannot affect a row twice).
//
// # Order of the data-modifying CTEs
//
// PostgreSQL runs the data-modifying CTEs of one statement in an unspecified order. The one-statement
// upserts need the order runs, suites, tests, attempts (the lock order above), otherwise a statement
// that already holds a suite or test row can wait for a run placeholder that a concurrent run.start
// created, while that run.start waits for the row the statement holds: a deadlock. A plain
// "FROM p, (SELECT count(*) FROM previous) dep" join does not force the order, the planner may
// evaluate a filter on p first, return no row and never evaluate the dependency (the previous CTE
// then runs at the very end of the statement). sqlOrderGate builds a MATERIALIZED one-row gate CTE
// that always evaluates the count of the previous data-modifying CTE; every later step reads the
// gate instead of p, so it cannot get its first row before the previous step has finished
// (MATERIALIZED needs PostgreSQL 12 or later).
//
// # Foreign keys and locks
//
// ON CONFLICT DO UPDATE statements that only touch non-key columns take a "no key update" row lock;
// foreign key checks take "key share" locks on the referenced run/suite/test rows. The two do not
// conflict, so concurrent children of the same run never block each other. Never use
// SELECT ... FOR UPDATE on runs/suites/tests: it conflicts with those key share locks.

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Status rank values, see the rank table above.
const (
	statusRankNone       = 0
	statusRankPlanned    = 1
	statusRankIndecisive = 2
	statusRankInProgress = 3
	statusRankTerminal   = 4
)

// runPlaceholderStatus is the status of a run row created by an event that arrived before the
// run's own run.start. It is never produced by a real run event, so run.start can recognise the
// placeholder and still run its "first creation" initialisation (markers). It has the planned rank,
// hence any real run status (RUNNING, UNKNOWN or a result) replaces it.
const runPlaceholderStatus = "NOT_RUN"

// suitePlaceholderStatus is the status of a suite row created because a test or a child suite
// references it before the suite's own event arrived (same value the pre-merge code used).
const suitePlaceholderStatus = "RUNNING"

// statusRank returns the forward-only rank of a status. See the rank table in the file comment.
func statusRank(status string) int {
	switch status {
	case "":
		return statusRankNone
	case "NOT_RUN":
		return statusRankPlanned
	case "UNKNOWN":
		return statusRankIndecisive
	case "RUNNING":
		return statusRankInProgress
	default:
		return statusRankTerminal
	}
}

// forwardStatus returns the status that results from merging an incoming status into a stored one:
// the incoming status wins when it is non-empty and its rank is not lower than the stored rank.
func forwardStatus(stored, incoming string) string {
	if incoming == "" || statusRank(incoming) < statusRank(stored) {
		return stored
	}
	return incoming
}

// sqlStatusRank is the SQL twin of statusRank for the (text) expression expr.
func sqlStatusRank(expr string) string {
	return "(CASE COALESCE(" + expr + ", '') WHEN '' THEN 0 WHEN 'NOT_RUN' THEN 1 WHEN 'UNKNOWN' THEN 2 WHEN 'RUNNING' THEN 3 ELSE 4 END)"
}

// sqlForwardStatus is the SQL twin of forwardStatus for the expressions stored and incoming.
func sqlForwardStatus(stored, incoming string) string {
	return "(CASE WHEN COALESCE(" + incoming + ", '') <> '' AND " + sqlStatusRank(incoming) + " >= " +
		sqlStatusRank(stored) + " THEN " + incoming + " ELSE " + stored + " END)"
}

// sqlPlannedTestStatus is the status assignment of a multi-row run.start upsert of planned tests
// (INSERT INTO tests ... ON CONFLICT DO UPDATE SET status = ..., alias is the stored row): the rank
// merge of sqlForwardStatus, except that a test which already has attempts keeps its status, which
// is derived from the attempts (testAttemptUpsertSQL) and never from the plan. It is the SQL twin of
// the hasAttempts rule of mergeStoredRelationalTest. The attempts are read with the snapshot of the
// statement, so an attempt committed by a concurrent test event after the statement started is not
// seen: that only matters for a planned status of a terminal rank (a reporter sending SKIPPED for a
// test it plans to skip), a planned NOT_RUN can never win over a status derived from attempts.
func sqlPlannedTestStatus(alias string) string {
	return "(CASE WHEN EXISTS (SELECT 1 FROM test_attempts pa WHERE pa.run_id = " + alias + ".run_id AND pa.test_id = " + alias + ".id)" +
		" THEN " + alias + ".status ELSE " + sqlForwardStatus(alias+".status", "EXCLUDED.status") + " END)"
}

// sqlOrderGate returns the definition of a gate CTE, see "Order of the data-modifying CTEs" in the
// file comment. The gate reads the CTE source (the parameter CTE or the previous gate), passes all
// of its columns through and adds the column after_<after> holding count(*) of the data-modifying
// CTE after, which therefore runs to completion before the first row of the gate exists. A step
// that must run after `after` selects FROM the gate (aliased like the parameter CTE).
func sqlOrderGate(name, source, after string) string {
	return name + " AS MATERIALIZED (SELECT " + source + ".*, (SELECT count(*) FROM " + after + ") AS after_" + after +
		" FROM " + source + ")"
}

// sqlNonEmptyText keeps the stored text unless the incoming text is non-empty.
func sqlNonEmptyText(incoming, stored string) string {
	return "COALESCE(NULLIF(" + incoming + ", ''), " + stored + ")"
}

// sqlNonEmptyJSONArray keeps the stored jsonb array unless the incoming array has elements.
func sqlNonEmptyJSONArray(incoming, stored string) string {
	return "(CASE WHEN jsonb_array_length(" + incoming + ") > 0 THEN " + incoming + " ELSE " + stored + " END)"
}

// sqlNonEmptyJSONObject keeps the stored jsonb object unless the incoming object has keys.
func sqlNonEmptyJSONObject(incoming, stored string) string {
	return "(CASE WHEN " + incoming + " IS NOT NULL AND " + incoming + " <> '{}'::jsonb THEN " + incoming + " ELSE " + stored + " END)"
}

// sqlAttemptAggregate returns a scalar subquery with the aggregated status of a test's attempts. It
// is the SQL twin of aggregateTestAttemptStatuses. A framework outcome takes precedence when
// present; otherwise the legacy status-based rule is preserved. source is a relation (table name
// or parenthesised subquery) with status, outcome, created_at and attempt_index.
func sqlAttemptAggregate(source string) string {
	return `(SELECT CASE
  WHEN count(*) = 0 THEN 'NOT_RUN'
  WHEN max(w.latest_outcome) = 'expected' THEN 'PASSED'
  WHEN max(w.latest_outcome) = 'unexpected' AND max(w.latest) = 'TIMEDOUT' THEN 'TIMEDOUT'
  WHEN max(w.latest_outcome) = 'unexpected' THEN 'FAILED'
  WHEN max(w.latest_outcome) = 'flaky' THEN 'FLAKY'
  WHEN max(w.latest_outcome) = 'skipped' THEN 'SKIPPED'
  WHEN count(*) = 1 THEN max(w.latest)
  WHEN max(w.latest) = 'PASSED' THEN CASE
    WHEN COALESCE(bool_or(w.status IN ('FAILED', 'BROKEN', 'TIMEDOUT', 'INTERRUPTED')) FILTER (WHERE w.rn > 1), false) THEN 'FLAKY'
    ELSE 'PASSED' END
  WHEN COALESCE(bool_and(w.status = w.latest) FILTER (WHERE w.rn > 1), true) THEN max(w.latest)
  WHEN max(w.latest) IN ('UNKNOWN', '', 'NOT_RUN', 'SKIPPED') THEN 'UNKNOWN'
  ELSE max(w.latest) END
FROM (
  SELECT COALESCE(s.status, '') AS status,
         COALESCE(s.outcome, '') AS outcome,
         first_value(COALESCE(s.status, '')) OVER ord AS latest,
         first_value(COALESCE(s.outcome, '')) OVER ord AS latest_outcome,
         row_number() OVER ord AS rn
  FROM ` + source + ` s
  WINDOW ord AS (ORDER BY s.created_at DESC, s.attempt_index DESC)
) w)`
}

// Column lists of the multi-row friendly merge statements. Bulk writers use them to build
// INSERT INTO tests/suites ... VALUES (...), (...) ON CONFLICT ... DO UPDATE SET <merge assignments>.
const (
	testInsertColumns = "id, run_id, external_test_id, suite_id, name, title, description, status, " +
		"started_at, finished_at, duration, metadata, tags, location, retry_count, retry_index, timeout, created_at, updated_at"
	suiteInsertColumns = "id, run_id, external_suite_id, parent_suite_id, name, description, status, metadata, duration, " +
		"location, type, test_suite_spec_id, initiated_by, project_name, author, owner, test_case_ids, sub_suite_ids, tags, " +
		"started_at, finished_at, created_at, updated_at"
)

// sqlDurationFollowingFinish merges a duration so that it always belongs to the latest finish: an
// incoming duration wins unless the incoming row finished before the stored one (an older, redelivered
// finish never pairs its duration with the later finished_at). prefix expressions end with a dot,
// e.g. "t." and "EXCLUDED.".
func sqlDurationFollowingFinish(stored, incoming string) string {
	return "(CASE WHEN " + incoming + "duration IS NULL THEN " + stored + "duration" +
		" WHEN " + stored + "duration IS NULL OR " + stored + "finished_at IS NULL OR " + incoming + "finished_at IS NULL" +
		" OR " + incoming + "finished_at >= " + stored + "finished_at THEN " + incoming + "duration ELSE " + stored + "duration END)"
}

// testMergeAssignments returns the ON CONFLICT DO UPDATE SET list that merges the proposed test row
// (EXCLUDED) into the stored row (alias). statusAssign is the new status expression: the status
// derived from the attempts when the caller recomputed it (testAttemptUpsertSQL), or
// sqlPlannedTestStatus(alias) for planned tests (run.start).
//
// retry_count, retry_index and timeout take the incoming value when it is not NULL. The retry index
// of an existing test is owned by its attempts, so callers that write planned tests (run.start) must
// pass a NULL retry_index, otherwise a late run.start would move the index back to 0; the per-event
// statement derives it from the attempts instead (testAttemptUpsertSQL).
func testMergeAssignments(alias, statusAssign string) string {
	t := alias + "."
	e := "EXCLUDED."
	assignments := []string{
		"external_test_id = " + sqlNonEmptyText(e+"external_test_id", t+"external_test_id"),
		"suite_id = COALESCE(" + e + "suite_id, " + t + "suite_id)",
		"name = " + sqlNonEmptyText(e+"name", t+"name"),
		"title = " + sqlNonEmptyText(e+"title", t+"title"),
		"description = " + sqlNonEmptyText(e+"description", t+"description"),
		"status = " + statusAssign,
		"started_at = LEAST(" + t + "started_at, " + e + "started_at)",
		"finished_at = GREATEST(" + t + "finished_at, " + e + "finished_at)",
		"duration = " + sqlDurationFollowingFinish(t, e),
		"metadata = " + sqlNonEmptyJSONObject(e+"metadata", t+"metadata"),
		"tags = " + sqlNonEmptyJSONArray(e+"tags", t+"tags"),
		"location = " + sqlNonEmptyText(e+"location", t+"location"),
		"retry_count = COALESCE(" + e + "retry_count, " + t + "retry_count)",
		"retry_index = COALESCE(" + e + "retry_index, " + t + "retry_index)",
		"timeout = COALESCE(" + e + "timeout, " + t + "timeout)",
		"updated_at = GREATEST(" + t + "updated_at, " + e + "updated_at)",
	}
	return strings.Join(assignments, ",\n    ")
}

// suiteMergeAssignments returns the ON CONFLICT DO UPDATE SET list that merges the proposed suite
// row (EXCLUDED) into the stored row (alias). Statuses are rank-merged, metadata objects are
// merged key by key (incoming keys win), lists override only when non-empty.
func suiteMergeAssignments(alias string) string {
	s := alias + "."
	e := "EXCLUDED."
	assignments := []string{
		"external_suite_id = " + sqlNonEmptyText(e+"external_suite_id", s+"external_suite_id"),
		"parent_suite_id = COALESCE(" + e + "parent_suite_id, " + s + "parent_suite_id)",
		"name = " + sqlNonEmptyText(e+"name", s+"name"),
		"description = " + sqlNonEmptyText(e+"description", s+"description"),
		"status = " + sqlForwardStatus(s+"status", e+"status"),
		"metadata = (CASE WHEN " + e + "metadata IS NOT NULL AND " + e + "metadata <> '{}'::jsonb" +
			" THEN COALESCE(" + s + "metadata, '{}'::jsonb) || " + e + "metadata ELSE " + s + "metadata END)",
		"duration = " + sqlDurationFollowingFinish(s, e),
		"location = " + sqlNonEmptyText(e+"location", s+"location"),
		"type = " + sqlNonEmptyText(e+"type", s+"type"),
		"test_suite_spec_id = " + sqlNonEmptyText(e+"test_suite_spec_id", s+"test_suite_spec_id"),
		"initiated_by = " + sqlNonEmptyText(e+"initiated_by", s+"initiated_by"),
		"project_name = " + sqlNonEmptyText(e+"project_name", s+"project_name"),
		"author = " + sqlNonEmptyText(e+"author", s+"author"),
		"owner = " + sqlNonEmptyText(e+"owner", s+"owner"),
		"test_case_ids = " + sqlNonEmptyJSONArray(e+"test_case_ids", s+"test_case_ids"),
		"sub_suite_ids = " + sqlNonEmptyJSONArray(e+"sub_suite_ids", s+"sub_suite_ids"),
		"tags = " + sqlNonEmptyJSONArray(e+"tags", s+"tags"),
		"started_at = LEAST(" + s + "started_at, " + e + "started_at)",
		"finished_at = GREATEST(" + s + "finished_at, " + e + "finished_at)",
		"updated_at = GREATEST(" + s + "updated_at, " + e + "updated_at)",
	}
	return strings.Join(assignments, ",\n    ")
}

// attemptMergeAssignments returns the ON CONFLICT DO UPDATE SET list that merges the proposed attempt
// row (EXCLUDED) into the stored row (alias). The attempt key (run, test, execution, index) and the
// id never change; failures, errors and output are owned by the append statements and are never
// touched here; steps are replaced only when the incoming row carries them.
func attemptMergeAssignments(alias string) string {
	a := alias + "."
	e := "EXCLUDED."
	assignments := []string{
		"status = " + sqlForwardStatus(a+"status", e+"status"),
		"expected_status = " + sqlNonEmptyText(e+"expected_status", a+"expected_status"),
		"outcome = " + sqlNonEmptyText(e+"outcome", a+"outcome"),
		"started_at = LEAST(" + a + "started_at, " + e + "started_at)",
		"finished_at = GREATEST(" + a + "finished_at, " + e + "finished_at)",
		"duration = " + sqlDurationFollowingFinish(a, e),
		"steps = COALESCE(" + e + "steps, " + a + "steps)",
		"steps_count = (CASE WHEN " + e + "steps IS NOT NULL THEN " + e + "steps_count ELSE " + a + "steps_count END)",
		"attachments = " + sqlNonEmptyJSONArray(e+"attachments", a+"attachments"),
		"error_message = " + sqlNonEmptyText(e+"error_message", a+"error_message"),
		"stack_trace = " + sqlNonEmptyText(e+"stack_trace", a+"stack_trace"),
		"error_list = " + sqlNonEmptyJSONArray(e+"error_list", a+"error_list"),
		"updated_at = GREATEST(" + a + "updated_at, " + e + "updated_at)",
	}
	return strings.Join(assignments, ",\n    ")
}

// lockOrCreateRun takes the FOR NO KEY UPDATE lock of the run row and creates the run as a
// placeholder (status runPlaceholderStatus) when it does not exist yet, so that a run-level writer
// that may arrive before run.start (run.end) can proceed whatever the event order; run.start
// enriches the placeholder later. FOR NO KEY UPDATE serialises the run-level writers of one run
// (run.start, run.end, marker mutations) but, unlike FOR UPDATE, does not conflict with the KEY
// SHARE locks that foreign keys take on the run row while suites, tests and attempts are inserted
// concurrently.
//
// On return the transaction holds the row lock in every case:
//   - the row exists: the SELECT locks it;
//   - the row does not exist and this transaction inserts it: the creator owns the new row;
//   - the row did not exist at the SELECT but another transaction created it before the INSERT:
//     ON CONFLICT DO NOTHING inserts nothing (it waited for that transaction to commit), so the row
//     is selected again and locked. Carrying on after the DO NOTHING without the lock would let
//     this writer run concurrently with the transaction that created the run and still holds its
//     lock: both would create the run's execution row while each waits for the other's UPDATE of the
//     run row (a deadlock found by the stress test).
//
// The statements are portable (PostgreSQL and SQLite; GORM's SQLite dialect ignores the lock clause).
func lockOrCreateRun(tx *gorm.DB, runID string, now time.Time) error {
	const maxAttempts = 5
	for attempt := 0; attempt < maxAttempts; attempt++ {
		var ids []string
		if err := tx.Clauses(clause.Locking{Strength: "NO KEY UPDATE"}).Table("runs").Where("id = ?", runID).Pluck("id", &ids).Error; err != nil {
			return fmt.Errorf("lock run %s: %w", runID, err)
		}
		if len(ids) > 0 {
			return nil
		}
		result := tx.Exec(
			`INSERT INTO runs (id, status, created_at, updated_at) VALUES (?, ?, ?, ?) ON CONFLICT (id) DO NOTHING`,
			runID, runPlaceholderStatus, now, now,
		)
		if result.Error != nil {
			return fmt.Errorf("create run placeholder %s: %w", runID, result.Error)
		}
		if result.RowsAffected > 0 {
			return nil
		}
		// Somebody else created the run in between: select (and lock) it in the next round.
	}
	return fmt.Errorf("lock run %s: the run row keeps appearing and disappearing", runID)
}

// ensureSuitePlaceholders creates the missing suite rows (status suitePlaceholderStatus) in ONE
// statement, inserted in id order (the lock order of the file comment). Existing suites are left
// untouched, and, like the placeholder steps of the per-event statements, only the rows that are
// missing are offered to INSERT ... ON CONFLICT DO NOTHING: a row that exists is merely read, so the
// statement never waits for a concurrent transaction that has updated it. Duplicate and empty ids are
// ignored. Suites that have a parent must be created parents first by the caller; placeholders never
// have a parent. PostgreSQL only.
func ensureSuitePlaceholders(tx *gorm.DB, runID string, suiteIDs []string, now time.Time) error {
	ids := uniqueSorted(suiteIDs)
	if len(ids) == 0 {
		return nil
	}
	var sb strings.Builder
	sb.WriteString("WITH v(id) AS (VALUES ")
	args := make([]interface{}, 0, len(ids)+4)
	for i, id := range ids {
		if i > 0 {
			sb.WriteString(", ")
		}
		sb.WriteString("(?::text)")
		args = append(args, id)
	}
	sb.WriteString(`)
INSERT INTO suites (id, run_id, external_suite_id, status, created_at, updated_at)
SELECT v.id, ?::text, v.id, '` + suitePlaceholderStatus + `', ?::timestamptz, ?::timestamptz
  FROM v
 WHERE NOT EXISTS (SELECT 1 FROM suites s WHERE s.id = v.id AND s.run_id = ?::text)
 ORDER BY v.id
ON CONFLICT (id, run_id) DO NOTHING`)
	args = append(args, runID, now, now, runID)
	if err := tx.Exec(sb.String(), args...).Error; err != nil {
		return fmt.Errorf("ensure suite placeholders for run %s: %w", runID, err)
	}
	return nil
}

func uniqueSorted(values []string) []string {
	seen := make(map[string]struct{}, len(values))
	out := make([]string, 0, len(values))
	for _, v := range values {
		if v == "" {
			continue
		}
		if _, ok := seen[v]; ok {
			continue
		}
		seen[v] = struct{}{}
		out = append(out, v)
	}
	sort.Strings(out)
	return out
}

// --- statement parameter helpers ---------------------------------------------------------------

// jsonParam marshals a slice or map exactly like GORM's JSON serializer: a nil value becomes SQL
// NULL, everything else (including empty values) its JSON text.
func jsonParam(value interface{}) (interface{}, error) {
	switch v := value.(type) {
	case nil:
		return nil, nil
	case []string:
		if v == nil {
			return nil, nil
		}
	case []map[string]interface{}:
		if v == nil {
			return nil, nil
		}
	case map[string]interface{}:
		if v == nil {
			return nil, nil
		}
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	return string(raw), nil
}

func timeParam(t *time.Time) interface{} {
	if t == nil {
		return nil
	}
	return *t
}

func int64Param(v *int64) interface{} {
	if v == nil {
		return nil
	}
	return *v
}

func int32Param(v *int32) interface{} {
	if v == nil {
		return nil
	}
	return *v
}

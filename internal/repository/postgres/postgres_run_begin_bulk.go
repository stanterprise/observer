package postgres

import (
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	m "github.com/stanterprise/observer/internal/models"
	"gorm.io/gorm"
)

// runStartChunkSize is the number of rows of one multi-row INSERT ... ON CONFLICT statement of
// run.start. 500 rows of 23 columns stay far below the 65,535 parameter limit of the protocol, and
// keep a statement small enough to be planned and executed in a few milliseconds, while a 3,000-test
// run needs 6 statements instead of 3,000 x 3 sequential round trips.
const runStartChunkSize = 500

// The multi-row upserts of run.start (suites, then tests). They follow the rules of
// postgres_merge.go:
//
//   - lock order: the caller holds the run row; suites are written parents first (level by level),
//     each level sorted by primary key, then the tests sorted by primary key, in the same transaction.
//     Every per-event statement locks its rows in the order runs, suites, tests, so a bulk upsert and
//     concurrent test.begin/test.end events cannot deadlock;
//   - one primary key never appears twice in one statement (ON CONFLICT DO UPDATE cannot affect a
//     row twice): duplicates of a payload are written by later statements, in payload order;
//   - the merge is the shared one (suiteMergeAssignments, testMergeAssignments): enrichment never
//     erases, start times take LEAST, end times GREATEST, statuses move forward only, and the status
//     of a test that already has attempts is left alone (sqlPlannedTestStatus), so a planned NOT_RUN
//     never downgrades or touches a test that was already started;
//   - the statements are plain multi-row INSERTs executed one after the other (the order is the
//     statement order), so no order gates are needed: they are only required inside one statement
//     with several data-modifying CTEs.
//
// The SQL needs PostgreSQL (LEAST/GREATEST on timestamps, jsonb functions); HandleRunStart keeps the
// per-row path for other dialects.
var (
	runStartSuiteUpsertPrefix = "INSERT INTO suites AS s (" + suiteInsertColumns + ") VALUES "
	runStartSuiteUpsertSuffix = " ON CONFLICT (id, run_id) DO UPDATE SET\n    " + suiteMergeAssignments("s")
	runStartTestUpsertPrefix  = "INSERT INTO tests AS t (" + testInsertColumns + ") VALUES "
	runStartTestUpsertSuffix  = buildRunStartTestUpsertSuffix()
)

const (
	runStartSuiteColumns = 23
	runStartTestColumns  = 19
)

func buildRunStartTestUpsertSuffix() string {
	assignments := testMergeAssignments("t", sqlPlannedTestStatus("t"))
	// The retry index of an existing test is owned by its attempts: the plan only fills a missing
	// value (testMergeAssignments lets the incoming value win, which per-event statements need).
	const incoming = "retry_index = COALESCE(EXCLUDED.retry_index, t.retry_index)"
	const fillOnly = "retry_index = COALESCE(t.retry_index, EXCLUDED.retry_index)"
	if !strings.Contains(assignments, incoming) {
		panic("postgres: testMergeAssignments no longer contains the retry_index rule run.start adapts")
	}
	assignments = strings.Replace(assignments, incoming, fillOnly, 1)
	return " ON CONFLICT (id, run_id) DO UPDATE SET\n    " + assignments
}

// upsertRunStartPlan writes the suites and planned tests of a run.start payload with chunked
// multi-row upserts. The caller's transaction already holds the run row. Suites and tests that
// reference a suite which is not part of the payload get a placeholder suite first.
func upsertRunStartPlan(tx *gorm.DB, suites []*m.Suite, tests []*m.Test, now time.Time) error {
	suites = nonNilSuites(suites)
	tests = nonNilTests(tests)

	if err := ensureRunStartSuitePlaceholders(tx, suites, tests, now); err != nil {
		return err
	}
	for _, round := range splitSuiteRounds(suites) {
		for _, level := range suiteLevels(round) {
			for start := 0; start < len(level); start += runStartChunkSize {
				end := min(start+runStartChunkSize, len(level))
				if err := upsertRunStartSuiteChunk(tx, level[start:end], now); err != nil {
					return err
				}
			}
		}
	}
	for _, round := range splitTestRounds(tests) {
		for start := 0; start < len(round); start += runStartChunkSize {
			end := min(start+runStartChunkSize, len(round))
			if err := upsertRunStartTestChunk(tx, round[start:end], now); err != nil {
				return err
			}
		}
	}
	return nil
}

func nonNilSuites(in []*m.Suite) []*m.Suite {
	out := make([]*m.Suite, 0, len(in))
	for _, suite := range in {
		if suite != nil {
			out = append(out, suite)
		}
	}
	return out
}

func nonNilTests(in []*m.Test) []*m.Test {
	out := make([]*m.Test, 0, len(in))
	for _, test := range in {
		if test != nil {
			out = append(out, test)
		}
	}
	return out
}

// ensureRunStartSuitePlaceholders creates the suites that the payload references but does not
// define: the suite of a test and the parent of a suite. Nothing else of the payload is touched.
func ensureRunStartSuitePlaceholders(tx *gorm.DB, suites []*m.Suite, tests []*m.Test, now time.Time) error {
	defined := make(map[string]struct{}, len(suites))
	for _, suite := range suites {
		defined[runScoped(suite.RunID, suite.ID)] = struct{}{}
	}
	missingByRun := make(map[string][]string)
	add := func(runID, suiteID string) {
		if suiteID == "" {
			return
		}
		if _, ok := defined[runScoped(runID, suiteID)]; ok {
			return
		}
		missingByRun[runID] = append(missingByRun[runID], suiteID)
	}
	for _, suite := range suites {
		if suite.ParentSuiteID != nil {
			add(suite.RunID, *suite.ParentSuiteID)
		}
	}
	for _, test := range tests {
		if test.SuiteID != nil {
			add(test.RunID, *test.SuiteID)
		}
	}
	runIDs := make([]string, 0, len(missingByRun))
	for runID := range missingByRun {
		runIDs = append(runIDs, runID)
	}
	sort.Strings(runIDs)
	for _, runID := range runIDs {
		ids := uniqueSorted(missingByRun[runID])
		for start := 0; start < len(ids); start += runStartChunkSize {
			end := min(start+runStartChunkSize, len(ids))
			if err := ensureSuitePlaceholders(tx, runID, ids[start:end], now); err != nil {
				return err
			}
		}
	}
	return nil
}

func runScoped(runID, id string) string { return runID + "\x00" + id }

// splitSuiteRounds groups the suites so that no round contains a primary key twice; the nth
// occurrence of an id lands in round n, which keeps the payload order of duplicates.
func splitSuiteRounds(suites []*m.Suite) [][]*m.Suite {
	var rounds [][]*m.Suite
	seen := make(map[string]int, len(suites))
	for _, suite := range suites {
		key := runScoped(suite.RunID, suite.ID)
		n := seen[key]
		seen[key] = n + 1
		if n == len(rounds) {
			rounds = append(rounds, nil)
		}
		rounds[n] = append(rounds[n], suite)
	}
	return rounds
}

// splitTestRounds is splitSuiteRounds for tests; every round is sorted by primary key (the lock
// order), the sort is stable so duplicates keep the payload order across rounds.
func splitTestRounds(tests []*m.Test) [][]*m.Test {
	var rounds [][]*m.Test
	seen := make(map[string]int, len(tests))
	for _, test := range tests {
		key := runScoped(test.RunID, test.ID)
		n := seen[key]
		seen[key] = n + 1
		if n == len(rounds) {
			rounds = append(rounds, nil)
		}
		rounds[n] = append(rounds[n], test)
	}
	for _, round := range rounds {
		sort.SliceStable(round, func(i, j int) bool {
			if round[i].RunID != round[j].RunID {
				return round[i].RunID < round[j].RunID
			}
			return round[i].ID < round[j].ID
		})
	}
	return rounds
}

// suiteLevels orders unique suites parent first: level 0 holds the suites whose parent is not in the
// set (or that have none), level n the suites whose parent is in level n-1. Every level is sorted by
// (run id, suite id). A parent cycle (corrupt payload) is cut at the first suite met, so every
// suite is written exactly once and the foreign key, checked at the end of each statement, decides.
func suiteLevels(suites []*m.Suite) [][]*m.Suite {
	byKey := make(map[string]*m.Suite, len(suites))
	for _, suite := range suites {
		byKey[runScoped(suite.RunID, suite.ID)] = suite
	}
	depth := make(map[string]int, len(suites))
	visiting := make(map[string]bool)
	var depthOf func(suite *m.Suite) int
	depthOf = func(suite *m.Suite) int {
		key := runScoped(suite.RunID, suite.ID)
		if d, ok := depth[key]; ok {
			return d
		}
		if visiting[key] {
			return 0
		}
		visiting[key] = true
		d := 0
		if suite.ParentSuiteID != nil && *suite.ParentSuiteID != suite.ID {
			if parent, ok := byKey[runScoped(suite.RunID, *suite.ParentSuiteID)]; ok {
				d = depthOf(parent) + 1
			}
		}
		visiting[key] = false
		depth[key] = d
		return d
	}
	var levels [][]*m.Suite
	for _, suite := range suites {
		d := depthOf(suite)
		for len(levels) <= d {
			levels = append(levels, nil)
		}
		levels[d] = append(levels[d], suite)
	}
	for _, level := range levels {
		sort.SliceStable(level, func(i, j int) bool {
			if level[i].RunID != level[j].RunID {
				return level[i].RunID < level[j].RunID
			}
			return level[i].ID < level[j].ID
		})
	}
	return levels
}

func valuesList(rows, columns int, cell func(row, col int) string) string {
	var sb strings.Builder
	for i := 0; i < rows; i++ {
		if i > 0 {
			sb.WriteString(", ")
		}
		sb.WriteByte('(')
		for c := 0; c < columns; c++ {
			if c > 0 {
				sb.WriteString(", ")
			}
			sb.WriteString(cell(i, c))
		}
		sb.WriteByte(')')
	}
	return sb.String()
}

func upsertRunStartSuiteChunk(tx *gorm.DB, suites []*m.Suite, now time.Time) error {
	args := make([]interface{}, 0, len(suites)*runStartSuiteColumns)
	for _, suite := range suites {
		metadata, err := jsonParam(suite.Metadata)
		if err != nil {
			return fmt.Errorf("marshal suite %s metadata: %w", suite.ID, err)
		}
		testCaseIDs, err := jsonParam(suite.TestCaseIDs)
		if err != nil {
			return fmt.Errorf("marshal suite %s test case ids: %w", suite.ID, err)
		}
		subSuiteIDs, err := jsonParam(suite.SubSuiteIDs)
		if err != nil {
			return fmt.Errorf("marshal suite %s sub suite ids: %w", suite.ID, err)
		}
		tags, err := jsonParam(suite.Tags)
		if err != nil {
			return fmt.Errorf("marshal suite %s tags: %w", suite.ID, err)
		}
		var parent interface{}
		if suite.ParentSuiteID != nil && *suite.ParentSuiteID != "" {
			parent = *suite.ParentSuiteID
		}
		args = append(args,
			suite.ID, suite.RunID, suite.ExternalSuiteID, parent,
			suite.Name, suite.Description, suite.Status, metadata, int64Param(suite.Duration),
			suite.Location, suite.Type, suite.TestSuiteSpecID, suite.InitiatedBy,
			suite.ProjectName, suite.Author, suite.Owner,
			testCaseIDs, subSuiteIDs, tags,
			timeParam(suite.StartTime), timeParam(suite.EndTime), now, now,
		)
	}
	statement := runStartSuiteUpsertPrefix +
		valuesList(len(suites), runStartSuiteColumns, func(int, int) string { return "?" }) +
		runStartSuiteUpsertSuffix
	if err := tx.Exec(statement, args...).Error; err != nil {
		return fmt.Errorf("upsert run start suites (%d rows from %s): %w", len(suites), suites[0].ID, err)
	}
	return nil
}

// suiteIDCell is the VALUES cell of the suite_id column (index 3 of testInsertColumns). A planned
// test without a suite keeps the suite of its stored row (NOT NULL is checked on the proposed row,
// before ON CONFLICT is considered); without a stored row the statement fails like a new test
// without a suite always did.
const (
	testSuiteIDColumn   = 3
	testSuiteIDFallback = "COALESCE(?::text, (SELECT t0.suite_id FROM tests t0 WHERE t0.run_id = ?::text AND t0.id = ?::text))"
)

func upsertRunStartTestChunk(tx *gorm.DB, tests []*m.Test, now time.Time) error {
	args := make([]interface{}, 0, len(tests)*(runStartTestColumns+2))
	noSuite := make(map[int]bool)
	for i, test := range tests {
		metadata, err := jsonParam(test.Metadata)
		if err != nil {
			return fmt.Errorf("marshal test %s metadata: %w", test.ID, err)
		}
		tags, err := jsonParam(test.Tags)
		if err != nil {
			return fmt.Errorf("marshal test %s tags: %w", test.ID, err)
		}
		args = append(args, test.ID, test.RunID, test.ExternalTestID)
		if test.SuiteID != nil && *test.SuiteID != "" {
			args = append(args, *test.SuiteID)
		} else {
			noSuite[i] = true
			args = append(args, nil, test.RunID, test.ID)
		}
		args = append(args,
			test.Name, test.Title, test.Description, test.Status,
			timeParam(test.StartTime), timeParam(test.EndTime), int64Param(test.Duration),
			metadata, tags, test.Location,
			int32Param(test.RetryCount), int32Param(test.RetryIndex), int32Param(test.Timeout),
			now, now,
		)
	}
	statement := runStartTestUpsertPrefix +
		valuesList(len(tests), runStartTestColumns, func(row, col int) string {
			if col == testSuiteIDColumn && noSuite[row] {
				return testSuiteIDFallback
			}
			return "?"
		}) +
		runStartTestUpsertSuffix
	if err := tx.Exec(statement, args...).Error; err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23502" && pgErr.TableName == "tests" && pgErr.ColumnName == "suite_id" {
			return fmt.Errorf("suite id is required for new relational test")
		}
		return fmt.Errorf("upsert run start tests (%d rows from %s): %w", len(tests), tests[0].ID, err)
	}
	return nil
}

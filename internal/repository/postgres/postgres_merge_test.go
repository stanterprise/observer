package postgres

import (
	"encoding/json"
	"fmt"
	"math/rand"
	"reflect"
	"strings"
	"testing"
	"time"

	m "github.com/stanterprise/observer/internal/models"
	"github.com/stanterprise/proto-go/testsystem/v1/common"
)

// documentedStatusRanks spells out the rank table of postgres_merge.go. Every proto TestStatus must
// be listed, so adding a status to the protocol forces a conscious decision about its rank.
var documentedStatusRanks = map[string]int{
	"UNKNOWN":     statusRankIndecisive,
	"NOT_RUN":     statusRankPlanned,
	"RUNNING":     statusRankInProgress,
	"PASSED":      statusRankTerminal,
	"FAILED":      statusRankTerminal,
	"SKIPPED":     statusRankTerminal,
	"BROKEN":      statusRankTerminal,
	"TIMEDOUT":    statusRankTerminal,
	"INTERRUPTED": statusRankTerminal,
	"FLAKY":       statusRankTerminal, // aggregate-only status of a retried test
}

// everyStatus is the status universe used by the property and equivalence tests: the empty status
// of a row that never got one, every status of the protocol, FLAKY and a status nobody knows yet.
var everyStatus = []string{
	"", "UNKNOWN", "NOT_RUN", "RUNNING", "PASSED", "FAILED", "SKIPPED", "BROKEN", "TIMEDOUT", "INTERRUPTED", "FLAKY", "SOMETHING_NEW",
}

func TestStatusRankTable(t *testing.T) {
	for name := range common.TestStatus_value {
		if _, ok := documentedStatusRanks[name]; !ok {
			t.Errorf("proto status %q has no documented rank: decide its place in the rank table of postgres_merge.go", name)
		}
	}
	for status, want := range documentedStatusRanks {
		if got := statusRank(status); got != want {
			t.Errorf("statusRank(%q) = %d, want %d", status, got, want)
		}
	}
	if got := statusRank(""); got != statusRankNone {
		t.Errorf("statusRank(\"\") = %d, want %d", got, statusRankNone)
	}
	if got := statusRank("SOMETHING_NEW"); got != statusRankTerminal {
		t.Errorf("an unknown status must count as a result: statusRank = %d, want %d", got, statusRankTerminal)
	}
	// The ranks of the non-terminal statuses are distinct and ordered none < planned < indecisive <
	// in progress < terminal: that is what makes their merge commutative.
	order := []string{"", "NOT_RUN", "UNKNOWN", "RUNNING", "PASSED"}
	for i := 1; i < len(order); i++ {
		if statusRank(order[i-1]) >= statusRank(order[i]) {
			t.Errorf("rank(%q) = %d must be lower than rank(%q) = %d", order[i-1], statusRank(order[i-1]), order[i], statusRank(order[i]))
		}
	}
}

func TestForwardStatusTable(t *testing.T) {
	tests := []struct {
		name     string
		stored   string
		incoming string
		want     string
	}{
		{"empty incoming keeps the stored status", "RUNNING", "", "RUNNING"},
		{"first status", "", "RUNNING", "RUNNING"},
		{"running replaces a placeholder", "NOT_RUN", "RUNNING", "RUNNING"},
		{"a placeholder never replaces running", "RUNNING", "NOT_RUN", "RUNNING"},
		{"unknown never replaces running", "RUNNING", "UNKNOWN", "RUNNING"},
		{"running never replaces a result", "PASSED", "RUNNING", "PASSED"},
		{"a placeholder never replaces a result", "FAILED", "NOT_RUN", "FAILED"},
		{"a result replaces running", "RUNNING", "FAILED", "FAILED"},
		{"results overwrite each other", "FAILED", "PASSED", "PASSED"},
		{"the same status is a no-op", "PASSED", "PASSED", "PASSED"},
		{"a planned status replaces nothing", "", "NOT_RUN", "NOT_RUN"},
		{"unknown replaces a planned status", "NOT_RUN", "UNKNOWN", "UNKNOWN"},
		{"a planned status never replaces unknown (late run.start after an indecisive test.end)", "UNKNOWN", "NOT_RUN", "UNKNOWN"},
		{"an unknown status counts as a result", "RUNNING", "SOMETHING_NEW", "SOMETHING_NEW"},
		{"running does not replace an unknown status", "SOMETHING_NEW", "RUNNING", "SOMETHING_NEW"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := forwardStatus(tt.stored, tt.incoming); got != tt.want {
				t.Fatalf("forwardStatus(%q, %q) = %q, want %q", tt.stored, tt.incoming, got, tt.want)
			}
		})
	}
}

// TestForwardStatusProperties checks the commutativity/idempotency contract of the merge for every
// pair and every ordering of three statuses: a status never moves to a lower rank, applying an
// event twice equals applying it once, and the rank reached after any ordering of a set of events
// is the highest rank among them.
func TestForwardStatusProperties(t *testing.T) {
	for _, stored := range everyStatus {
		for _, incoming := range everyStatus {
			got := forwardStatus(stored, incoming)
			if statusRank(got) < statusRank(stored) {
				t.Errorf("forwardStatus(%q, %q) = %q lowers the rank", stored, incoming, got)
			}
			if again := forwardStatus(got, incoming); again != got {
				t.Errorf("forwardStatus is not idempotent for (%q, %q): %q then %q", stored, incoming, got, again)
			}
			if incoming == "" && got != stored {
				t.Errorf("an empty incoming status changed %q to %q", stored, got)
			}
			// Two different non-terminal statuses merge to the same status in either order (the
			// property behind the convergence of planned NOT_RUN versus derived UNKNOWN).
			if statusRank(stored) < statusRankTerminal && statusRank(incoming) < statusRankTerminal {
				if other := forwardStatus(incoming, stored); other != got {
					t.Errorf("forwardStatus(%q, %q) = %q but forwardStatus(%q, %q) = %q: not commutative below the terminal rank",
						stored, incoming, got, incoming, stored, other)
				}
			}
		}
	}

	for _, perm := range permutations(3) {
		for _, a := range everyStatus {
			for _, b := range everyStatus {
				for _, c := range everyStatus {
					in := []string{a, b, c}
					state := ""
					maxRank := 0
					for _, i := range perm {
						state = forwardStatus(state, in[i])
						if r := statusRank(in[i]); r > maxRank {
							maxRank = r
						}
					}
					if statusRank(state) != maxRank {
						t.Fatalf("events %v applied in order %v end at %q (rank %d), want rank %d", in, perm, state, statusRank(state), maxRank)
					}
				}
			}
		}
	}
}

func TestStatementParameterCounts(t *testing.T) {
	test := pgTest("run", "test", "suite", "RUNNING")
	attempt := pgAttempt("run", "test", "exec", 0, "RUNNING")
	attemptArgs, err := testAttemptUpsertArgs(test, attempt, time.Now())
	if err != nil {
		t.Fatalf("testAttemptUpsertArgs: %v", err)
	}
	suiteArgs, err := suiteUpsertArgs(pgSuite("run", "suite", "RUNNING"), time.Now())
	if err != nil {
		t.Fatalf("suiteUpsertArgs: %v", err)
	}

	tests := []struct {
		name         string
		statement    string
		placeholders int
		args         int
	}{
		{"test attempt upsert", testAttemptUpsertSQL, testAttemptParamCount, len(attemptArgs)},
		{"suite upsert", suiteUpsertSQL, suiteUpsertParamCount, len(suiteArgs)},
		{"append failure", appendFailureSQL, 6, 6},
		{"append error", appendErrorSQL, 6, 6},
		{"recompute run stats", recomputeRunStatsSQL, 2, 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := strings.Count(tt.statement, "?"); got != tt.placeholders {
				t.Fatalf("statement has %d placeholders, want %d", got, tt.placeholders)
			}
			if tt.args != tt.placeholders {
				t.Fatalf("builder produces %d arguments for %d placeholders", tt.args, tt.placeholders)
			}
		})
	}
}

func TestUniqueSorted(t *testing.T) {
	got := uniqueSorted([]string{"b", "", "a", "b", "c", "a"})
	if want := []string{"a", "b", "c"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("uniqueSorted = %v, want %v", got, want)
	}
	if got := uniqueSorted(nil); len(got) != 0 {
		t.Fatalf("uniqueSorted(nil) = %v, want empty", got)
	}
}

func TestJSONParam(t *testing.T) {
	tests := []struct {
		name  string
		value interface{}
		want  interface{}
	}{
		{"nil", nil, nil},
		{"nil string slice", []string(nil), nil},
		{"nil map", map[string]interface{}(nil), nil},
		{"nil attachment slice", []map[string]interface{}(nil), nil},
		{"empty string slice", []string{}, "[]"},
		{"empty map", map[string]interface{}{}, "{}"},
		{"values", []string{"a", "b"}, `["a","b"]`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := jsonParam(tt.value)
			if err != nil {
				t.Fatalf("jsonParam: %v", err)
			}
			if got != tt.want {
				t.Fatalf("jsonParam(%#v) = %#v, want %#v", tt.value, got, tt.want)
			}
		})
	}
}

// TestSQLStatusExpressionsMatchGo proves the SQL rank/forward expressions equal their Go twins for
// every pair of statuses, including the NULL status.
func TestSQLStatusExpressionsMatchGo(t *testing.T) {
	fx := newPostgresFixture(t)

	universe := make([]interface{}, 0, len(everyStatus)+1)
	for _, status := range everyStatus {
		universe = append(universe, status)
	}
	universe = append(universe, nil) // JSON null becomes SQL NULL
	raw, err := json.Marshal(universe)
	if err != nil {
		t.Fatal(err)
	}

	query := `WITH s(v) AS (SELECT jsonb_array_elements_text(?::jsonb))
SELECT a.v AS stored, b.v AS incoming, ` + sqlStatusRank("a.v") + ` AS stored_rank,
       COALESCE(` + sqlForwardStatus("a.v", "b.v") + `, '') AS merged
  FROM s a CROSS JOIN s b`
	var rows []struct {
		Stored     *string
		Incoming   *string
		StoredRank int
		Merged     string
	}
	if err := fx.db.Raw(query, string(raw)).Scan(&rows).Error; err != nil {
		t.Fatalf("query status expressions: %v", err)
	}
	if want := (len(everyStatus) + 1) * (len(everyStatus) + 1); len(rows) != want {
		t.Fatalf("got %d rows, want %d", len(rows), want)
	}

	deref := func(s *string) string {
		if s == nil {
			return ""
		}
		return *s
	}
	for _, row := range rows {
		stored, incoming := deref(row.Stored), deref(row.Incoming)
		if want := statusRank(stored); row.StoredRank != want {
			t.Errorf("SQL rank of %q (null=%v) = %d, Go = %d", stored, row.Stored == nil, row.StoredRank, want)
		}
		if want := forwardStatus(stored, incoming); row.Merged != want {
			t.Errorf("SQL forward(%q, %q) = %q, Go = %q (stored null=%v, incoming null=%v)",
				stored, incoming, row.Merged, want, row.Stored == nil, row.Incoming == nil)
		}
	}
}

// aggregateAttempt is one attempt of an aggregation case, in the JSON shape the SQL side reads.
type aggregateAttempt struct {
	Status       string `json:"status"`
	Outcome      string `json:"outcome"`
	CreatedAt    string `json:"created_at"`
	AttemptIndex int    `json:"attempt_index"`
}

type aggregateCase struct {
	CaseID   int                `json:"case_id"`
	Attempts []aggregateAttempt `json:"attempts"`
}

var aggregateBase = time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)

// newAggregateCase builds a case whose i-th attempt (attempt_index i) was created at rank
// createdOrder[i]: a higher rank means created later.
func newAggregateCase(id int, statuses []string, createdOrder []int) aggregateCase {
	c := aggregateCase{CaseID: id, Attempts: make([]aggregateAttempt, len(statuses))}
	for i, status := range statuses {
		c.Attempts[i] = aggregateAttempt{
			Status:       status,
			CreatedAt:    aggregateBase.Add(time.Duration(createdOrder[i]) * time.Second).Format(time.RFC3339Nano),
			AttemptIndex: i,
		}
	}
	return c
}

// goAggregate runs the Go oracle on a copy of the case (aggregateTestAttemptStatuses sorts its
// argument in place).
func goAggregate(t *testing.T, c aggregateCase, createdAt func(aggregateAttempt) time.Time) string {
	t.Helper()
	attempts := make([]m.TestAttempt, len(c.Attempts))
	for i, a := range c.Attempts {
		attempts[i] = m.TestAttempt{
			Status:       a.Status,
			Outcome:      a.Outcome,
			AttemptIndex: int32(a.AttemptIndex),
			CreatedAt:    createdAt(a),
		}
	}
	return aggregateTestAttemptStatuses(attempts)
}

func parseAggregateTime(t *testing.T) func(aggregateAttempt) time.Time {
	return func(a aggregateAttempt) time.Time {
		parsed, err := time.Parse(time.RFC3339Nano, a.CreatedAt)
		if err != nil {
			t.Fatalf("parse created_at %q: %v", a.CreatedAt, err)
		}
		return parsed
	}
}

// aggregateRows evaluates sqlAttemptAggregate once per case, in ONE statement.
func aggregateRows(t *testing.T, fx *pgFixture, cases []aggregateCase) map[int]string {
	t.Helper()
	raw, err := json.Marshal(cases)
	if err != nil {
		t.Fatal(err)
	}
	attemptsOfCase := `(SELECT y.status, y.outcome, y.created_at, y.attempt_index
        FROM jsonb_to_recordset(c.attempts) AS y(status text, outcome text, created_at timestamptz, attempt_index int))`
	query := `WITH cases AS (
  SELECT x.case_id, x.attempts FROM jsonb_to_recordset(?::jsonb) AS x(case_id int, attempts jsonb)
)
SELECT c.case_id, ` + sqlAttemptAggregate(attemptsOfCase) + ` AS status FROM cases c`
	var rows []struct {
		CaseID int
		Status *string
	}
	if err := fx.db.Raw(query, string(raw)).Scan(&rows).Error; err != nil {
		t.Fatalf("aggregate query: %v", err)
	}
	if len(rows) != len(cases) {
		t.Fatalf("got %d aggregate rows, want %d", len(rows), len(cases))
	}
	out := make(map[int]string, len(rows))
	for _, row := range rows {
		if row.Status == nil {
			t.Fatalf("case %d: SQL aggregate is NULL", row.CaseID)
		}
		out[row.CaseID] = *row.Status
	}
	return out
}

// TestSQLAttemptAggregateMatchesGoOracle runs the Go aggregation (aggregateTestAttemptStatuses, the
// old write-path implementation and the current read path) and its SQL twin over every sequence of
// up to three attempts and every creation order, all sequences of four attempts over a reduced
// alphabet, and a seeded random sample of five to six attempts, and requires identical results.
func TestSQLAttemptAggregateMatchesGoOracle(t *testing.T) {
	fx := newPostgresFixture(t)

	var cases []aggregateCase
	add := func(statuses []string, order []int) {
		cases = append(cases, newAggregateCase(len(cases), statuses, order))
	}

	add(nil, nil) // no attempts at all
	for length := 1; length <= 3; length++ {
		for _, statuses := range sequences(everyStatus, length) {
			for _, order := range permutations(length) {
				add(statuses, order)
			}
		}
	}
	reduced := []string{"", "RUNNING", "PASSED", "FAILED", "SKIPPED"}
	identity := []int{0, 1, 2, 3}
	reversed := []int{3, 2, 1, 0}
	for _, statuses := range sequences(reduced, 4) {
		add(statuses, identity)
		add(statuses, reversed)
	}
	expectedOutcomeStatuses := make(map[int]string)
	for _, scenario := range []struct {
		statuses []string
		outcomes []string
		want     string
	}{
		{[]string{"FAILED"}, []string{"expected"}, "PASSED"},
		{[]string{"PASSED"}, []string{"unexpected"}, "FAILED"},
		{[]string{"TIMEDOUT"}, []string{"unexpected"}, "TIMEDOUT"},
		{[]string{"PASSED", "FAILED"}, []string{"unexpected", "flaky"}, "FLAKY"},
		{[]string{"FAILED", "SKIPPED"}, []string{"unexpected", "flaky"}, "FLAKY"},
		{[]string{"SKIPPED"}, []string{"skipped"}, "SKIPPED"},
	} {
		c := newAggregateCase(len(cases), scenario.statuses, make([]int, len(scenario.statuses)))
		for i, outcome := range scenario.outcomes {
			c.Attempts[i].Outcome = outcome
		}
		expectedOutcomeStatuses[c.CaseID] = scenario.want
		cases = append(cases, c)
	}
	rng := rand.New(rand.NewSource(20240607))
	for i := 0; i < 3000; i++ {
		length := 5 + rng.Intn(2)
		statuses := make([]string, length)
		for j := range statuses {
			statuses[j] = everyStatus[rng.Intn(len(everyStatus))]
		}
		add(statuses, rng.Perm(length))
	}

	got := aggregateRows(t, fx, cases)
	parse := parseAggregateTime(t)
	mismatches := 0
	for _, c := range cases {
		want := goAggregate(t, c, parse)
		if got[c.CaseID] != want {
			mismatches++
			if mismatches <= 10 {
				t.Errorf("attempts %+v: SQL = %q, Go = %q", c.Attempts, got[c.CaseID], want)
			}
		}
	}
	t.Logf("compared %d attempt combinations, %d mismatches", len(cases), mismatches)

	for caseID, expected := range expectedOutcomeStatuses {
		if got[caseID] != expected {
			t.Errorf("case %d: SQL = %q, want %q", caseID, got[caseID], expected)
		}
	}
}

// TestSQLAttemptAggregateBreaksCreationTiesByAttemptIndex verifies that both aggregators treat
// the higher attempt_index as the later attempt when created_at values tie.
func TestSQLAttemptAggregateBreaksCreationTiesByAttemptIndex(t *testing.T) {
	fx := newPostgresFixture(t)

	var cases []aggregateCase
	for length := 2; length <= 3; length++ {
		for _, statuses := range sequences(everyStatus, length) {
			cases = append(cases, newAggregateCase(len(cases), statuses, make([]int, length))) // equal created_at
		}
	}
	got := aggregateRows(t, fx, cases)
	// The oracle sees the same attempts, created one second apart in attempt_index order.
	byIndex := func(a aggregateAttempt) time.Time {
		return aggregateBase.Add(time.Duration(a.AttemptIndex) * time.Second)
	}
	for _, c := range cases {
		if want := goAggregate(t, c, byIndex); got[c.CaseID] != want {
			t.Errorf("attempts %+v: SQL = %q, Go (ordered by attempt_index) = %q", c.Attempts, got[c.CaseID], want)
		}
	}
}

// permutations returns every permutation of 0..n-1 (n = 0 yields one empty permutation).
func permutations(n int) [][]int {
	if n == 0 {
		return [][]int{{}}
	}
	var out [][]int
	var build func(prefix []int, rest []int)
	build = func(prefix, rest []int) {
		if len(rest) == 0 {
			out = append(out, append([]int(nil), prefix...))
			return
		}
		for i := range rest {
			next := append(append([]int(nil), rest[:i]...), rest[i+1:]...)
			build(append(prefix, rest[i]), next)
		}
	}
	all := make([]int, n)
	for i := range all {
		all[i] = i
	}
	build(nil, all)
	return out
}

// sequences returns every sequence of the given length over the alphabet.
func sequences(alphabet []string, length int) [][]string {
	out := [][]string{{}}
	for i := 0; i < length; i++ {
		var next [][]string
		for _, prefix := range out {
			for _, s := range alphabet {
				next = append(next, append(append([]string(nil), prefix...), s))
			}
		}
		out = next
	}
	return out
}

func TestPermutationsAndSequencesHelpers(t *testing.T) {
	if got := len(permutations(3)); got != 6 {
		t.Fatalf("permutations(3) = %d, want 6", got)
	}
	if got := len(permutations(4)); got != 24 {
		t.Fatalf("permutations(4) = %d, want 24", got)
	}
	if got := len(sequences([]string{"a", "b", "c"}, 3)); got != 27 {
		t.Fatalf("sequences = %d, want 27", got)
	}
	seen := map[string]bool{}
	for _, p := range permutations(4) {
		seen[fmt.Sprint(p)] = true
	}
	if len(seen) != 24 {
		t.Fatalf("permutations(4) are not distinct: %d", len(seen))
	}
}

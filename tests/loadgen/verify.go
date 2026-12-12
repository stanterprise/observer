package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

const verifySchema = "observer.loadgen.verify/v1"

// Check outcomes.
const (
	outPass  = "pass"
	outFail  = "fail"
	outKnown = "known-baseline-bug"
	outSkip  = "skip"
)

// Check names, in the order of the acceptance criteria.
const (
	checkTests    = "a.tests"
	checkSteps    = "b.steps"
	checkFailures = "c.failures-attached"
	checkStats    = "d.run-stats"
	checkRunEnd   = "e.run-end"
	checkDLQ      = "f.dlq"
	checkBacklog  = "g.backlog"
)

// CheckResult is the verdict of one check.
type CheckResult struct {
	Name   string `json:"name"`
	Status string `json:"status"`
	Detail string `json:"detail"`
}

// Line renders the check as "PASS|FAIL|SKIP <check> <detail>"; a failure that
// is a documented defect of the build under test reads
// "FAIL (known-baseline-bug) <check> <detail>".
func (c CheckResult) Line() string {
	label := map[string]string{
		outPass: "PASS", outFail: "FAIL", outKnown: "FAIL (known-baseline-bug)", outSkip: "SKIP",
	}[c.Status]
	return fmt.Sprintf("%s %s %s", label, c.Name, c.Detail)
}

// VerifySummary is the final JSON document of `verify`.
type VerifySummary struct {
	Schema              string        `json:"schema"`
	OK                  bool          `json:"ok"`
	RunID               string        `json:"run_id"`
	Pass                int           `json:"pass"`
	Fail                int           `json:"fail"`
	KnownBaselineBug    int           `json:"known_baseline_bug"`
	Skip                int           `json:"skip"`
	SettledAfterSeconds float64       `json:"settled_after_seconds"`
	SendDropped         int           `json:"send_dropped,omitempty"`
	Checks              []CheckResult `json:"checks"`
}

func summarizeChecks(runID string, checks []CheckResult) VerifySummary {
	s := VerifySummary{Schema: verifySchema, RunID: runID, Checks: checks}
	for _, c := range checks {
		switch c.Status {
		case outPass:
			s.Pass++
		case outFail:
			s.Fail++
		case outKnown:
			s.KnownBaselineBug++
		case outSkip:
			s.Skip++
		}
	}
	s.OK = s.Fail == 0
	return s
}

// problems collects a count and a few examples of what is wrong.
type problems struct {
	n  int
	ex []string
}

func (p *problems) add(format string, args ...any) {
	p.n++
	if len(p.ex) < maxProblemExamples {
		p.ex = append(p.ex, fmt.Sprintf(format, args...))
	}
}

func (p *problems) any() bool { return p.n > 0 }

func (p *problems) String() string {
	s := strings.Join(p.ex, "; ")
	if p.n > len(p.ex) {
		s += fmt.Sprintf("; ... %d more", p.n-len(p.ex))
	}
	return s
}

// ---------------------------------------------------------------------------
// What the database holds.

type testRow struct {
	status     string
	suiteID    string
	retryCount *int
	retryIndex *int
}

type runRow struct {
	found    bool
	status   string
	finished bool
}

type execRow struct {
	id          string
	status      string
	isShard     bool
	shardIndex  *int
	shardTotal  *int
	finished    bool
	hasDuration bool
}

type barrierRow struct {
	executionID string
	finalized   bool
}

// attemptObs is one test_attempts row reduced to what is verified. The step
// tree is only held while the row is processed.
type attemptObs struct {
	TestID     string
	ExecID     string
	Index      int
	Status     string
	StepsCount int
	Steps      []*storedStep
	StepsErr   error
	Failures   []string // messages of test.failure events
	Errors     []string // messages of test.error events
	MsgErr     error
}

type attemptSummary struct {
	index  int
	status string
	execID string
}

// dbState is the verified state of one run, read in a single consistent
// snapshot.
type dbState struct {
	run     runRow
	tests   map[string]testRow
	stats   *StatsRow
	execs   []execRow
	suites  int
	acc     *accumulator
	barrier struct {
		present bool
		rows    []barrierRow
		err     error
	}
}

// accumulator digests the attempt rows one by one (they can be huge, so the
// step trees are compared and dropped immediately).
type accumulator struct {
	w    *Workload
	byID map[string]int

	attempts map[string][]attemptSummary

	rows               int
	unexpectedAttempts problems

	// (b) steps
	steps         TreeReport
	expectedSteps int
	expectedTop   int
	expectedDepth int
	storedDepth   int
	columnBad     problems // steps_count column
	topBad        problems // top-level count
	depthBad      problems
	treeBad       problems // everything else, from the tree comparison
	decodeBad     problems

	// (c) failures
	failBad       problems
	failExercised int // expected failure/error events carrying retry_index > 0
	failExpected  int
	failStored    int
}

func newAccumulator(w *Workload) *accumulator {
	by := make(map[string]int, len(w.Tests))
	for i := range w.Tests {
		by[w.Tests[i].ID] = i
	}
	return &accumulator{w: w, byID: by, attempts: map[string][]attemptSummary{}}
}

// add digests one attempt row; stepsCount semantics select how the steps_count
// column is judged ("top-level" is the processor's documented quirk).
func (a *accumulator) add(o attemptObs, stepsCount string) {
	a.rows++
	ti, ok := a.byID[o.TestID]
	if !ok {
		a.unexpectedAttempts.add("attempt %d of unknown test %s", o.Index, o.TestID)
		return
	}
	t := &a.w.Tests[ti]
	a.attempts[o.TestID] = append(a.attempts[o.TestID], attemptSummary{index: o.Index, status: o.Status, execID: o.ExecID})
	if o.Index < 0 || o.Index >= t.Attempts {
		a.unexpectedAttempts.add("%s has an unexpected attempt %d (generated %d)", t.ID, o.Index, t.Attempts)
		return
	}
	exp := a.w.BuildAttempt(t, o.Index)
	label := fmt.Sprintf("%s attempt %d", t.ID, o.Index)

	// (b)
	a.expectedSteps += exp.Steps
	a.expectedTop += len(exp.Roots)
	if exp.MaxDepth > a.expectedDepth {
		a.expectedDepth = exp.MaxDepth
	}
	if o.StepsErr != nil {
		a.decodeBad.add("%s: steps JSON is invalid: %v", label, o.StepsErr)
	} else {
		rep := compareSteps(a.w, t, exp, o.Steps)
		a.steps.merge(rep)
		if !rep.OK() {
			a.treeBad.add("%s: %s", label, rep.Summary())
			for _, p := range rep.Problems {
				a.treeBad.ex = appendCapped(a.treeBad.ex, p)
			}
		}
		if rep.MaxDepth > a.storedDepth {
			a.storedDepth = rep.MaxDepth
		}
		if rep.MaxDepth != exp.MaxDepth {
			a.depthBad.add("%s: stored max depth %d, generated %d", label, rep.MaxDepth, exp.MaxDepth)
		}
		if len(o.Steps) != len(exp.Roots) {
			a.topBad.add("%s: %d top-level steps stored, generated %d", label, len(o.Steps), len(exp.Roots))
		}
	}
	wantCount := len(exp.Roots)
	switch stepsCount {
	case "total":
		wantCount = exp.Steps
	case "any":
		if o.StepsCount == exp.Steps {
			wantCount = exp.Steps
		}
	}
	if o.StepsCount != wantCount {
		a.columnBad.add("%s: steps_count=%d, expected %d (%s)", label, o.StepsCount, wantCount, stepsCount)
	}

	// (c)
	if o.MsgErr != nil {
		a.failBad.add("%s: failures/errors JSON is invalid: %v", label, o.MsgErr)
		return
	}
	wantFail := messages(exp.Failures)
	wantErr := messages(exp.Errors)
	if exp.Index > 0 {
		a.failExercised += len(wantFail) + len(wantErr)
	}
	a.failExpected += len(wantFail) + len(wantErr)
	a.failStored += len(o.Failures) + len(o.Errors)
	if !sameMessages(wantFail, o.Failures) {
		a.failBad.add("%s: failures %s, generated %s", label, quoteList(o.Failures), quoteList(wantFail))
	}
	if !sameMessages(wantErr, o.Errors) {
		a.failBad.add("%s: errors %s, generated %s", label, quoteList(o.Errors), quoteList(wantErr))
	}
}

func appendCapped(list []string, s string) []string {
	if len(list) < maxProblemExamples {
		return append(list, s)
	}
	return list
}

func messages(f []Failure) []string {
	out := make([]string, len(f))
	for i := range f {
		out[i] = f[i].Message
	}
	return out
}

func sameMessages(want, got []string) bool {
	if len(want) != len(got) {
		return false
	}
	a := append([]string(nil), want...)
	b := append([]string(nil), got...)
	sort.Strings(a)
	sort.Strings(b)
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func quoteList(s []string) string {
	if len(s) == 0 {
		return "[]"
	}
	q := make([]string, len(s))
	for i, m := range s {
		if len(m) > 40 {
			m = m[:40] + "..."
		}
		q[i] = fmt.Sprintf("%q", m)
	}
	return "[" + strings.Join(q, " ") + "]"
}

// ---------------------------------------------------------------------------
// Checks.

type verifier struct {
	w              *Workload
	spec           Spec
	expectRetryFix bool
	stepsCount     string
	// noBarrier: the events travelled on legacy subjects, which finalize an
	// execution directly and write no run_end_barriers row.
	noBarrier bool
}

func plural(n int, one, many string) string {
	if n == 1 {
		return fmt.Sprintf("%d %s", n, one)
	}
	return fmt.Sprintf("%s %s", thousands(n), many)
}

// checkTests: every generated test exists exactly once with the expected
// terminal status, attempt count and per-attempt status.
func (v *verifier) checkTests(st *dbState) CheckResult {
	var p problems
	wantAttempts := 0
	for i := range v.w.Tests {
		t := &v.w.Tests[i]
		wantAttempts += t.Attempts
		row, ok := st.tests[t.ID]
		if !ok {
			p.add("test %s missing", t.ID)
			continue
		}
		if row.status != t.Final {
			p.add("test %s status %q, expected %q", t.ID, row.status, t.Final)
		}
		if row.suiteID != t.SuiteID {
			p.add("test %s in suite %q, expected %q", t.ID, row.suiteID, t.SuiteID)
		}
		atts := st.acc.attempts[t.ID]
		if len(atts) != t.Attempts {
			p.add("test %s has %d attempts, expected %d", t.ID, len(atts), t.Attempts)
		}
		for k, at := range atts {
			if at.index != k {
				p.add("test %s attempts are not contiguous (position %d holds attempt %d)", t.ID, k, at.index)
				break
			}
			if want := v.w.attemptStatus(t, at.index); at.status != want {
				p.add("test %s attempt %d status %q, expected %q", t.ID, at.index, at.status, want)
			}
			if at.execID != t.ExecID {
				p.add("test %s attempt %d belongs to execution %q, expected %q", t.ID, at.index, at.execID, t.ExecID)
			}
		}
	}
	for id := range st.tests {
		if _, ok := st.acc.byID[id]; !ok {
			p.add("unexpected test %s", id)
		}
	}
	for _, u := range st.acc.unexpectedAttempts.ex {
		p.add("%s", u)
	}
	wantSuites := 0
	for i := range v.w.Shards {
		wantSuites += len(v.w.Shards[i].Suites)
	}
	if st.suites != wantSuites {
		p.add("%d suites stored, expected %d", st.suites, wantSuites)
	}
	if p.any() {
		return CheckResult{checkTests, outFail, fmt.Sprintf("%d problem(s): %s", p.n, p.String())}
	}
	var by StatsRow
	for i := range v.w.Tests {
		by.add(v.w.Tests[i].Final)
	}
	return CheckResult{checkTests, outPass, fmt.Sprintf("%s present exactly once (%s), %s, %s",
		plural(len(v.w.Tests), "test", "tests"), by, plural(wantAttempts, "attempt", "attempts"), plural(wantSuites, "suite", "suites"))}
}

// checkSteps: per attempt the stored steps equal the generated tree.
func (v *verifier) checkSteps(st *dbState) CheckResult {
	a := st.acc
	var p problems
	wantAttempts := 0
	for i := range v.w.Tests {
		wantAttempts += v.w.Tests[i].Attempts
	}
	if missing := wantAttempts - len(flattenAttempts(a)); missing > 0 && v.spec.Steps > 0 {
		p.add("%d attempt(s) missing, so their steps are missing", missing)
	}
	for _, g := range []*problems{&a.decodeBad, &a.columnBad, &a.topBad, &a.depthBad, &a.treeBad} {
		if g.any() {
			p.n += g.n
			p.ex = append(p.ex, g.ex...)
		}
	}
	if len(p.ex) > maxProblemExamples {
		p.ex = p.ex[:maxProblemExamples]
	}
	if a.steps.Total != a.expectedSteps {
		p.add("%d steps stored in total, generated %d", a.steps.Total, a.expectedSteps)
	}
	if p.any() {
		return CheckResult{checkSteps, outFail, fmt.Sprintf("%d problem(s): %s", p.n, p.String())}
	}
	if a.expectedSteps == 0 {
		return CheckResult{checkSteps, outPass, fmt.Sprintf("%s without steps, as generated", plural(a.rows, "attempt", "attempts"))}
	}
	return CheckResult{checkSteps, outPass, fmt.Sprintf(
		"%s: %s (%s top-level), max depth %d; nested structure, depth, begin order, end data and attributes match the generated trees; steps_count=%s",
		plural(a.rows, "attempt", "attempts"), plural(a.steps.Total, "step", "steps"), thousands(a.steps.Top), a.storedDepth, v.stepsCount)}
}

func flattenAttempts(a *accumulator) []attemptSummary {
	var out []attemptSummary
	for _, s := range a.attempts {
		out = append(out, s...)
	}
	return out
}

// checkFailures: failures and errors are attached to the attempt whose
// retry_index they carry. The processor of the baseline hard-codes retry
// index 0, which only shows once a failure/error event carries retry_index > 0.
func (v *verifier) checkFailures(st *dbState) CheckResult {
	a := st.acc
	if !a.failBad.any() {
		detail := fmt.Sprintf("%s of failure/error events attached to the attempt they belong to", thousands(a.failExpected))
		if a.failExercised == 0 {
			detail += "; NOTE no event carries retry_index > 0 so the retry-index handling is not exercised (use --fail-fraction with --retries >= 1)"
		} else {
			detail += fmt.Sprintf(", %d of them with retry_index > 0", a.failExercised)
		}
		if !v.expectRetryFix && a.failExercised > 0 {
			detail += "; unexpected pass: the build under test already honours retry_index"
		}
		return CheckResult{checkFailures, outPass, detail}
	}
	detail := fmt.Sprintf("%d attempt(s) with misattached failures/errors: %s", a.failBad.n, a.failBad.String())
	if !v.expectRetryFix {
		return CheckResult{checkFailures, outKnown, detail + " [handleTestFailure/handleTestError hard-code retry index 0]"}
	}
	return CheckResult{checkFailures, outFail, detail}
}

// checkStats: run_stats equals a recompute from the tests rows (and what was
// generated).
func (v *verifier) checkStats(st *dbState) CheckResult {
	if st.stats == nil {
		return CheckResult{checkStats, outFail, "no run_stats row for the run"}
	}
	var rec StatsRow
	for _, t := range st.tests {
		rec.add(t.status)
	}
	var p problems
	if d := st.stats.diff(rec); len(d) > 0 {
		p.add("run_stats differs from a recompute over the tests rows (%s)", strings.Join(d, ", "))
	}
	if d := rec.diff(v.w.ExpectedStats()); len(d) > 0 {
		p.add("tests rows differ from the generated outcome (%s)", strings.Join(d, ", "))
	}
	if p.any() {
		return CheckResult{checkStats, outFail, p.String()}
	}
	return CheckResult{checkStats, outPass, fmt.Sprintf("run_stats (%s) equals the recompute over %s", st.stats, plural(len(st.tests), "tests row", "tests rows"))}
}

// checkRunEnd: the run and every shard execution are ended and finalized
// exactly once.
func (v *verifier) checkRunEnd(st *dbState) CheckResult {
	var p problems
	if !st.run.found {
		return CheckResult{checkRunEnd, outFail, "no runs row for the run"}
	}
	if want := v.w.RunFinal(); st.run.status != want {
		p.add("runs.status %q, expected %q", st.run.status, want)
	}
	if !st.run.finished {
		p.add("runs.finished_at is not set")
	}
	byID := map[string][]execRow{}
	for _, e := range st.execs {
		byID[e.id] = append(byID[e.id], e)
	}
	meta := v.spec.ShardMetadata && v.spec.Shards >= 2
	for i := range v.w.Shards {
		sh := &v.w.Shards[i]
		rows := byID[sh.ExecID]
		switch len(rows) {
		case 0:
			p.add("execution %s has no run_executions row", sh.ExecID)
			continue
		case 1:
		default:
			p.add("execution %s has %d run_executions rows", sh.ExecID, len(rows))
		}
		e := rows[0]
		if e.status != sh.Final {
			p.add("execution %s status %q, expected %q", sh.ExecID, e.status, sh.Final)
		}
		if !e.finished || !e.hasDuration {
			p.add("execution %s is not finalized (finished_at/duration not set)", sh.ExecID)
		}
		if meta {
			if !e.isShard || e.shardIndex == nil || *e.shardIndex != sh.Index+1 || e.shardTotal == nil || *e.shardTotal != v.spec.Shards {
				p.add("execution %s shard fields (is_shard=%t index=%s total=%s), expected %d/%d", sh.ExecID,
					e.isShard, intStr(e.shardIndex), intStr(e.shardTotal), sh.Index+1, v.spec.Shards)
			}
		}
	}
	if len(st.execs) != len(v.w.Shards) {
		p.add("%d executions stored, expected %d", len(st.execs), len(v.w.Shards))
	}
	barrierNote := ""
	if st.barrier.present && !v.noBarrier {
		switch {
		case st.barrier.err != nil:
			barrierNote = fmt.Sprintf("; run_end_barriers present but not readable (%v)", st.barrier.err)
		default:
			seen := map[string]int{}
			for _, b := range st.barrier.rows {
				seen[b.executionID]++
				if !b.finalized {
					p.add("barrier of execution %s was never finalized", b.executionID)
				}
			}
			for i := range v.w.Shards {
				if n := seen[v.w.Shards[i].ExecID]; n != 1 {
					p.add("execution %s has %d run_end_barriers rows, expected exactly 1", v.w.Shards[i].ExecID, n)
				}
			}
			barrierNote = fmt.Sprintf("; run_end_barriers: %d row(s), one finalization per execution", len(st.barrier.rows))
		}
	}
	if p.any() {
		return CheckResult{checkRunEnd, outFail, fmt.Sprintf("%d problem(s): %s", p.n, p.String())}
	}
	return CheckResult{checkRunEnd, outPass, fmt.Sprintf("run %s and %s finalized once each%s",
		st.run.status, plural(len(v.w.Shards), "execution", "executions"), barrierNote)}
}

func intStr(p *int) string {
	if p == nil {
		return "NULL"
	}
	return fmt.Sprint(*p)
}

// ---------------------------------------------------------------------------
// NATS checks.

// natsView is what the verifier needs to know about JetStream.
type natsView struct {
	dlq      uint64
	dlqErr   error
	all      []consumerState
	matching int
	err      error
}

func observeNATS(ctx context.Context, nf *natsFlags) natsView {
	nc, js, err := nf.connect()
	if err != nil {
		return natsView{err: err}
	}
	defer nc.Close()
	cctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	stream, err := waitStream(cctx, js, nf.stream, 5*time.Second)
	if err != nil {
		return natsView{err: err}
	}
	snap, err := snapshotStream(cctx, stream)
	if err != nil {
		return natsView{err: err}
	}
	v := natsView{all: snap.Consumers, matching: len(snap.withPrefix(nf.consumer))}
	v.dlq, v.dlqErr = dlqCount(cctx, stream, nf.dlq)
	return v
}

func (v *verifier) checkDLQ(n *natsView, nf *natsFlags) CheckResult {
	switch {
	case n == nil:
		return CheckResult{checkDLQ, outSkip, "no --nats-url"}
	case n.err != nil:
		return CheckResult{checkDLQ, outFail, fmt.Sprintf("cannot inspect JetStream: %v", n.err)}
	case n.dlqErr != nil:
		return CheckResult{checkDLQ, outFail, fmt.Sprintf("cannot count dead letters: %v", n.dlqErr)}
	case n.dlq > 0:
		return CheckResult{checkDLQ, outFail, fmt.Sprintf("%d message(s) on the dead-letter subject %s", n.dlq, nf.dlq)}
	}
	return CheckResult{checkDLQ, outPass, fmt.Sprintf("dead-letter subject %s is empty", nf.dlq)}
}

func (v *verifier) checkBacklog(n *natsView, nf *natsFlags) CheckResult {
	switch {
	case n == nil:
		return CheckResult{checkBacklog, outSkip, "no --nats-url"}
	case n.err != nil:
		return CheckResult{checkBacklog, outFail, fmt.Sprintf("cannot inspect JetStream: %v", n.err)}
	case n.matching == 0:
		return CheckResult{checkBacklog, outFail, fmt.Sprintf("no durable named %s* on stream %s", nf.consumer, nf.stream)}
	}
	var p problems
	for _, c := range n.all {
		if c.backlog() {
			p.add("%s pending=%d ack_pending=%d", c.Name, c.Pending, c.AckPending)
		}
	}
	if p.any() {
		return CheckResult{checkBacklog, outFail, fmt.Sprintf("%d durable(s) with a backlog: %s", p.n, p.String())}
	}
	return CheckResult{checkBacklog, outPass, fmt.Sprintf("%d durable(s) (%d matching %s*), nothing pending or unacknowledged", len(n.all), n.matching, nf.consumer)}
}

// evaluate runs every check against one snapshot of the system.
func (v *verifier) evaluate(st *dbState, n *natsView, nf *natsFlags) []CheckResult {
	return []CheckResult{
		v.checkTests(st),
		v.checkSteps(st),
		v.checkFailures(st),
		v.checkStats(st),
		v.checkRunEnd(st),
		v.checkDLQ(n, nf),
		v.checkBacklog(n, nf),
	}
}

func hardFailures(checks []CheckResult) int {
	n := 0
	for _, c := range checks {
		if c.Status == outFail {
			n++
		}
	}
	return n
}

// ---------------------------------------------------------------------------
// Reading PostgreSQL.

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// decodeMessages extracts key from every element of a JSON array.
func decodeMessages(raw []byte, key string) ([]string, error) {
	raw = []byte(strings.TrimSpace(string(raw)))
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil
	}
	var items []map[string]any
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, err
	}
	out := make([]string, 0, len(items))
	for _, it := range items {
		s, _ := it[key].(string)
		out = append(out, s)
	}
	return out, nil
}

// collect reads the whole state of the run in one repeatable-read snapshot.
func (v *verifier) collect(ctx context.Context, conn *pgx.Conn) (*dbState, error) {
	runID := v.spec.RunID
	tx, err := conn.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(context.Background()) }()

	st := &dbState{tests: map[string]testRow{}, acc: newAccumulator(v.w)}

	var status *string
	err = tx.QueryRow(ctx, `SELECT status, finished_at IS NOT NULL FROM runs WHERE id = $1`, runID).Scan(&status, &st.run.finished)
	switch {
	case err == nil:
		st.run.found, st.run.status = true, deref(status)
	case errors.Is(err, pgx.ErrNoRows):
	default:
		return nil, fmt.Errorf("read runs: %w", err)
	}

	rows, err := tx.Query(ctx, `SELECT id, status, suite_id, retry_count, retry_index FROM tests WHERE run_id = $1`, runID)
	if err != nil {
		return nil, fmt.Errorf("read tests: %w", err)
	}
	for rows.Next() {
		var id string
		var status, suite *string
		var tr testRow
		if err := rows.Scan(&id, &status, &suite, &tr.retryCount, &tr.retryIndex); err != nil {
			rows.Close()
			return nil, fmt.Errorf("read tests: %w", err)
		}
		tr.status, tr.suiteID = deref(status), deref(suite)
		st.tests[id] = tr
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read tests: %w", err)
	}

	rows, err = tx.Query(ctx, `SELECT test_id, execution_id, attempt_index, status, steps_count, failures, errors, steps
		FROM test_attempts WHERE run_id = $1 ORDER BY test_id, attempt_index`, runID)
	if err != nil {
		return nil, fmt.Errorf("read test_attempts: %w", err)
	}
	for rows.Next() {
		var o attemptObs
		var status *string
		var failures, errs, steps []byte
		if err := rows.Scan(&o.TestID, &o.ExecID, &o.Index, &status, &o.StepsCount, &failures, &errs, &steps); err != nil {
			rows.Close()
			return nil, fmt.Errorf("read test_attempts: %w", err)
		}
		o.Status = deref(status)
		o.Steps, o.StepsErr = parseSteps(steps)
		if o.Failures, o.MsgErr = decodeMessages(failures, "failureMessage"); o.MsgErr == nil {
			o.Errors, o.MsgErr = decodeMessages(errs, "errorMessage")
		}
		st.acc.add(o, v.stepsCount)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read test_attempts: %w", err)
	}

	var stats StatsRow
	err = tx.QueryRow(ctx, `SELECT `+statsColumns+` FROM run_stats WHERE run_id = $1`, runID).Scan(stats.targets()...)
	switch {
	case err == nil:
		st.stats = &stats
	case errors.Is(err, pgx.ErrNoRows):
	default:
		return nil, fmt.Errorf("read run_stats: %w", err)
	}

	rows, err = tx.Query(ctx, `SELECT id, status, is_shard, shard_index, shard_total, finished_at IS NOT NULL, duration IS NOT NULL
		FROM run_executions WHERE run_id = $1 ORDER BY id`, runID)
	if err != nil {
		return nil, fmt.Errorf("read run_executions: %w", err)
	}
	for rows.Next() {
		var e execRow
		var status *string
		var isShard *bool
		if err := rows.Scan(&e.id, &status, &isShard, &e.shardIndex, &e.shardTotal, &e.finished, &e.hasDuration); err != nil {
			rows.Close()
			return nil, fmt.Errorf("read run_executions: %w", err)
		}
		e.status = deref(status)
		e.isShard = isShard != nil && *isShard
		st.execs = append(st.execs, e)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read run_executions: %w", err)
	}

	if err := tx.QueryRow(ctx, `SELECT count(*) FROM suites WHERE run_id = $1`, runID).Scan(&st.suites); err != nil {
		return nil, fmt.Errorf("read suites: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	probeBarrier(ctx, conn, runID, st)
	return st, nil
}

// probeBarrier reads the run-end barrier table of builds that have one (it
// does not exist at the baseline). It is best effort: the table layout is not
// part of the contract, so a failure is reported, not failed on.
func probeBarrier(ctx context.Context, conn *pgx.Conn, runID string, st *dbState) {
	var reg *string
	if err := conn.QueryRow(ctx, `SELECT to_regclass('run_end_barriers')::text`).Scan(&reg); err != nil || reg == nil {
		return
	}
	st.barrier.present = true
	rows, err := conn.Query(ctx, `SELECT execution_id, finalized_at IS NOT NULL FROM run_end_barriers WHERE run_id = $1`, runID)
	if err != nil {
		st.barrier.err = err
		return
	}
	defer rows.Close()
	for rows.Next() {
		var b barrierRow
		if err := rows.Scan(&b.executionID, &b.finalized); err != nil {
			st.barrier.err = err
			return
		}
		st.barrier.rows = append(st.barrier.rows, b)
	}
	if err := rows.Err(); err != nil {
		st.barrier.err = err
	}
}

// ---------------------------------------------------------------------------
// Command.

type verifyFlags struct {
	wl         *workloadFlags
	dsn        string
	nats       *natsFlags
	retryFix   bool
	noBarrier  bool
	wait       time.Duration
	out        string
	stepsCount string
}

func runVerify(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("verify", flag.ContinueOnError)
	f := &verifyFlags{}
	f.wl = addWorkloadFlags(fs, true)
	f.nats = addNATSFlags(fs, "")
	fs.StringVar(&f.dsn, "dsn", envOr("", "POSTGRES_DSN", "DATABASE_URL"), "PostgreSQL DSN (env POSTGRES_DSN)")
	fs.BoolVar(&f.retryFix, "expect-retry-fix", true, "the build under test attaches failures to the attempt of their retry_index; false (the unmodified baseline) reports check c as FAIL (known-baseline-bug) instead of failing")
	fs.BoolVar(&f.noBarrier, "legacy-finalize", false, "the events used legacy subjects (NATS_PARTITIONS=0): executions are finalized directly, so no run_end_barriers rows are expected")
	fs.DurationVar(&f.wait, "wait", 10*time.Second, "keep re-checking this long until every check passes (the processors finish asynchronously)")
	fs.StringVar(&f.out, "out", "", "write the summary JSON to this file")
	fs.StringVar(&f.stepsCount, "steps-count", "top-level", "what test_attempts.steps_count holds: top-level (the processor's documented quirk), total or any")
	var usageErr error
	fs.Usage = func() {
		_, usageErr = fmt.Fprint(fs.Output(), `usage: loadgen verify (--send-result FILE | --run-id ID <same workload flags as send>) [flags]

Regenerates the workload from its spec and checks the final state in
PostgreSQL (and JetStream). One line per check:

  PASS|FAIL|SKIP <check> <detail>

  a.tests               every generated test exists once with the expected terminal status and attempt count
  b.steps               per attempt: steps_count, nested structure, depth, begin order, end data, attributes
  c.failures-attached   failures/errors sit on the attempt whose retry_index they carry
  d.run-stats           run_stats equals a recompute from the tests rows
  e.run-end             the run and every shard execution are ended/finalized exactly once
  f.dlq                 the dead-letter subject is empty              (needs --nats-url)
  g.backlog             no durable has pending or unacknowledged messages (needs --nats-url)

then one JSON line with the summary. Exit status is 1 if any check FAILs; a
FAIL (known-baseline-bug) (--expect-retry-fix=false) does not count.

flags:
`)
		fs.PrintDefaults()
	}
	if err := parseFlags(fs, args); err != nil {
		return errors.Join(err, usageErr)
	}
	if usageErr != nil {
		return fmt.Errorf("print verify usage: %w", usageErr)
	}
	switch f.stepsCount {
	case "top-level", "total", "any":
	default:
		return usagef("--steps-count must be top-level, total or any")
	}
	if f.dsn == "" {
		return usagef("--dsn (or POSTGRES_DSN) is required")
	}

	var spec Spec
	dropped := 0
	if f.wl.sendResult != "" {
		var sr SendResult
		if err := readJSONFile(f.wl.sendResult, &sr); err != nil {
			return err
		}
		spec, dropped = sr.Spec, sr.Drops+sr.Rejected
	} else {
		var err error
		if spec, err = f.wl.spec(false); err != nil {
			return err
		}
	}
	w, err := NewWorkload(spec)
	if err != nil {
		return usagef("%v", err)
	}
	v := &verifier{w: w, spec: spec, expectRetryFix: f.retryFix, stepsCount: f.stepsCount, noBarrier: f.noBarrier}

	conn, err := pgx.Connect(ctx, f.dsn)
	if err != nil {
		return fmt.Errorf("connect postgres: %w", err)
	}
	defer func() { _ = conn.Close(context.Background()) }()

	sum, err := verifyUntilSettled(ctx, v, conn, f)
	if err != nil {
		return err
	}
	sum.SendDropped = dropped
	if err := printVerifySummary(os.Stdout, sum, dropped); err != nil {
		return err
	}
	if f.out != "" {
		if err := writeJSONFile(f.out, sum); err != nil {
			return fmt.Errorf("write %s: %w", f.out, err)
		}
	}
	if !sum.OK {
		return errFailed
	}
	return nil
}

// verifyUntilSettled evaluates the checks, repeating until none fails or
// f.wait is over.
func verifyUntilSettled(ctx context.Context, v *verifier, conn *pgx.Conn, f *verifyFlags) (VerifySummary, error) {
	start := time.Now()
	for {
		st, err := v.collect(ctx, conn)
		if err != nil {
			return VerifySummary{}, err
		}
		var nv *natsView
		if f.nats.url != "" {
			n := observeNATS(ctx, f.nats)
			nv = &n
		}
		checks := v.evaluate(st, nv, f.nats)
		elapsed := time.Since(start)
		if hardFailures(checks) == 0 || elapsed >= f.wait {
			sum := summarizeChecks(v.spec.RunID, checks)
			sum.SettledAfterSeconds = round(elapsed.Seconds(), 3)
			return sum, nil
		}
		if !sleepCtx(ctx, 500*time.Millisecond) {
			return VerifySummary{}, ctx.Err()
		}
	}
}

func printVerifySummary(w io.Writer, s VerifySummary, dropped int) error {
	if dropped > 0 {
		if _, err := fmt.Fprintf(w, "WARN   the sender dropped or had rejected %d request(s): mismatches below can be a consequence\n", dropped); err != nil {
			return err
		}
	}
	for _, c := range s.Checks {
		if _, err := fmt.Fprintln(w, c.Line()); err != nil {
			return err
		}
	}
	b, err := json.Marshal(s)
	if err != nil {
		return fmt.Errorf("encode verification summary: %w", err)
	}
	_, err = fmt.Fprintln(w, string(b))
	return err
}

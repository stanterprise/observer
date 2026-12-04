package main

import (
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/stanterprise/proto-go/testsystem/v1/common"
	"github.com/stanterprise/proto-go/testsystem/v1/entities"
	events "github.com/stanterprise/proto-go/testsystem/v1/events"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// Statuses used by the workload, spelled exactly like common.TestStatus.String().
const (
	statusPassed = "PASSED"
	statusFailed = "FAILED"
	statusFlaky  = "FLAKY"
)

// preset is the shape of a named workload.
type preset struct {
	Tests int
	Steps int
	Depth int
	Desc  string
}

// presets holds the named workloads. w1..w3 reproduce the baseline mixes of the
// performance plan; with two shards they produce 2,204 / 8,012 / 804 messages.
var presets = map[string]preset{
	"w1":    {Tests: 100, Steps: 10, Depth: 3, Desc: "100 tests x 10 steps, depth <= 3 (the legacy mix)"},
	"w2":    {Tests: 4, Steps: 1000, Depth: 8, Desc: "4 tests x 1000 steps, depth <= 8"},
	"w3":    {Tests: 400, Steps: 0, Depth: 1, Desc: "400 tests without steps"},
	"heavy": {Tests: 1, Steps: 20000, Depth: 30, Desc: "one heavy test: 20000 steps, depth <= 30"},
}

// presetNames lists the valid values of --workload.
const presetNames = "w1, w2, w3, heavy, custom"

// Spec fully determines a workload: the same Spec always generates the same
// events and the same expected final state, so `send` and `verify` agree.
type Spec struct {
	Workload      string  `json:"workload"`
	Seed          int64   `json:"seed"`
	RunID         string  `json:"run_id"`
	Shards        int     `json:"shards"`
	Tests         int     `json:"tests"`
	Steps         int     `json:"steps"`
	Depth         int     `json:"depth"`
	PushProb      float64 `json:"push_prob"`
	RetryFraction float64 `json:"retry_fraction"`
	FailFraction  float64 `json:"fail_fraction"`
	Retries       int     `json:"retries"`
	TestsPerSuite int     `json:"tests_per_suite"`
	SuiteEvents   bool    `json:"suite_events"`
	ShardMetadata bool    `json:"shard_metadata"`
	// StepBytes pads every step with that many bytes of deterministic text
	// (step.description) to build documents of a chosen size.
	StepBytes int `json:"step_bytes"`
}

// Validate reports the first problem with the spec.
func (s *Spec) Validate() error {
	switch {
	case s.RunID == "":
		return errors.New("run id is required")
	case s.Shards < 1:
		return errors.New("shards must be >= 1")
	case s.Tests < 0:
		return errors.New("tests must be >= 0")
	case s.Steps < 0:
		return errors.New("steps must be >= 0")
	case s.Steps > 0 && s.Depth < 1:
		return errors.New("depth must be >= 1 when steps > 0")
	case s.PushProb < 0 || s.PushProb > 1:
		return errors.New("push-prob must be within [0,1]")
	case s.RetryFraction < 0 || s.RetryFraction > 1:
		return errors.New("retry-fraction must be within [0,1]")
	case s.FailFraction < 0 || s.FailFraction > 1:
		return errors.New("fail-fraction must be within [0,1]")
	case s.RetryFraction+s.FailFraction > 1:
		return errors.New("retry-fraction + fail-fraction must be <= 1")
	case s.Retries < 0:
		return errors.New("retries must be >= 0")
	case s.RetryFraction > 0 && s.Retries < 1:
		return errors.New("retry-fraction > 0 requires retries >= 1")
	case s.TestsPerSuite < 0:
		return errors.New("tests-per-suite must be >= 0")
	case s.StepBytes < 0:
		return errors.New("step-bytes must be >= 0")
	}
	return nil
}

// Describe returns a one-line human description of the workload shape.
func (s *Spec) Describe() string {
	shape := fmt.Sprintf("%d tests x %d steps", s.Tests, s.Steps)
	if s.Steps > 0 {
		shape += fmt.Sprintf(", depth <= %d", s.Depth)
	}
	if s.RetryFraction > 0 {
		shape += fmt.Sprintf(", %.0f%% flaky", s.RetryFraction*100)
	}
	if s.FailFraction > 0 {
		shape += fmt.Sprintf(", %.0f%% failing x%d retries", s.FailFraction*100, s.Retries)
	}
	if s.StepBytes > 0 {
		shape += fmt.Sprintf(", %d B/step padding", s.StepBytes)
	}
	return shape
}

// Class says how a generated test behaves across attempts.
type Class int

// Test classes.
const (
	// ClassPassing passes on its first attempt.
	ClassPassing Class = iota
	// ClassFlaky fails on attempt 0 and passes on attempt 1 (expected FLAKY).
	ClassFlaky
	// ClassFailing fails on every attempt, Retries+1 attempts in total.
	ClassFailing
)

func (c Class) String() string {
	switch c {
	case ClassFlaky:
		return "flaky"
	case ClassFailing:
		return "failing"
	}
	return "passing"
}

// TestPlan describes one generated test.
type TestPlan struct {
	Index    int
	ID       string
	Shard    int
	ExecID   string
	SuiteID  string
	Class    Class
	Attempts int
	// Final is the expected terminal tests.status.
	Final string
}

// SuitePlan is one suite of a shard.
type SuitePlan struct {
	ID    string
	Tests []int
}

// ShardPlan describes one independent sequential source (one execution).
type ShardPlan struct {
	Index  int
	ExecID string
	Tests  []int
	Suites []SuitePlan
	// Final is the expected run_executions.status for the shard.
	Final string
}

// Workload is a Spec expanded into tests, shards and suites.
type Workload struct {
	Spec   Spec
	Tests  []TestPlan
	Shards []ShardPlan
	// now supplies wall-clock timestamps for events; tests replace it.
	now func() time.Time
}

// NewWorkload validates the spec and expands it.
func NewWorkload(spec Spec) (*Workload, error) {
	if err := spec.Validate(); err != nil {
		return nil, err
	}
	w := &Workload{Spec: spec, now: time.Now}

	classes := assignClasses(spec)
	w.Tests = make([]TestPlan, spec.Tests)
	w.Shards = make([]ShardPlan, spec.Shards)
	for sh := range w.Shards {
		w.Shards[sh] = ShardPlan{Index: sh, ExecID: fmt.Sprintf("shard-%d", sh), Final: statusPassed}
	}
	for i := range w.Tests {
		sh := i % spec.Shards
		c := classes[i]
		w.Tests[i] = TestPlan{
			Index:    i,
			ID:       fmt.Sprintf("t%05d", i),
			Shard:    sh,
			ExecID:   w.Shards[sh].ExecID,
			Class:    c,
			Attempts: attemptsFor(c, spec.Retries),
			Final:    finalStatusFor(c),
		}
		w.Shards[sh].Tests = append(w.Shards[sh].Tests, i)
		if w.Tests[i].Final == statusFailed {
			w.Shards[sh].Final = statusFailed
		}
	}
	for sh := range w.Shards {
		w.buildSuites(&w.Shards[sh])
	}
	return w, nil
}

func (w *Workload) suiteID(shard, n int) string {
	if w.Spec.TestsPerSuite == 0 {
		return fmt.Sprintf("%s-suite-%d", w.Spec.RunID, shard)
	}
	return fmt.Sprintf("%s-suite-%d-%d", w.Spec.RunID, shard, n)
}

// buildSuites groups a shard's tests into suites (a shard always has at least
// one suite because run.start requires one) and records each test's suite.
func (w *Workload) buildSuites(s *ShardPlan) {
	per := w.Spec.TestsPerSuite
	if per == 0 || len(s.Tests) == 0 {
		per = len(s.Tests)
	}
	if per == 0 {
		s.Suites = []SuitePlan{{ID: w.suiteID(s.Index, 0)}}
		return
	}
	for start, n := 0, 0; start < len(s.Tests); start, n = start+per, n+1 {
		end := start + per
		if end > len(s.Tests) {
			end = len(s.Tests)
		}
		su := SuitePlan{ID: w.suiteID(s.Index, n), Tests: append([]int(nil), s.Tests[start:end]...)}
		for _, ti := range su.Tests {
			w.Tests[ti].SuiteID = su.ID
		}
		s.Suites = append(s.Suites, su)
	}
}

func attemptsFor(c Class, retries int) int {
	switch c {
	case ClassFlaky:
		return 2
	case ClassFailing:
		return retries + 1
	}
	return 1
}

func finalStatusFor(c Class) string {
	switch c {
	case ClassFlaky:
		return statusFlaky
	case ClassFailing:
		return statusFailed
	}
	return statusPassed
}

// assignClasses picks exactly round(fraction*tests) flaky and failing tests
// through a seeded shuffle so the same seed always selects the same tests.
func assignClasses(spec Spec) []Class {
	classes := make([]Class, spec.Tests)
	nFlaky := int(math.Round(spec.RetryFraction * float64(spec.Tests)))
	nFail := int(math.Round(spec.FailFraction * float64(spec.Tests)))
	if nFlaky+nFail > spec.Tests {
		nFail = spec.Tests - nFlaky
	}
	if nFlaky+nFail == 0 {
		return classes
	}
	perm := make([]int, spec.Tests)
	for i := range perm {
		perm[i] = i
	}
	r := newPRNG(uint64(spec.Seed), saltClasses)
	for i := len(perm) - 1; i > 0; i-- {
		j := r.intn(i + 1)
		perm[i], perm[j] = perm[j], perm[i]
	}
	for k, idx := range perm {
		switch {
		case k < nFlaky:
			classes[idx] = ClassFlaky
		case k < nFlaky+nFail:
			classes[idx] = ClassFailing
		}
	}
	return classes
}

// RunFinal is the expected final status of the logical run.
func (w *Workload) RunFinal() string {
	for i := range w.Shards {
		if w.Shards[i].Final == statusFailed {
			return statusFailed
		}
	}
	return statusPassed
}

// ExpectedStats is the run_stats row the workload must end with.
func (w *Workload) ExpectedStats() StatsRow {
	var s StatsRow
	for i := range w.Tests {
		s.add(w.Tests[i].Final)
	}
	return s
}

// attemptStatus is the status the generator reports for an attempt.
func (w *Workload) attemptStatus(t *TestPlan, attempt int) string {
	switch t.Class {
	case ClassFlaky:
		if attempt == 0 {
			return statusFailed
		}
	case ClassFailing:
		return statusFailed
	}
	return statusPassed
}

// ---------------------------------------------------------------------------
// Deterministic pseudo random numbers (splitmix64): independent of the Go
// version, so a seed keeps selecting the same tests, trees and durations.

const (
	saltClasses uint64 = 0xC1A55E5
	saltSteps   uint64 = 0x57E9
	saltFailure uint64 = 0xFA11

	goldenGamma uint64 = 0x9E3779B97F4A7C15
)

type prng struct{ state uint64 }

// newPRNG derives an independent stream from the given key parts.
func newPRNG(parts ...uint64) *prng {
	h := goldenGamma
	for _, p := range parts {
		h = fin64((h ^ p) + goldenGamma)
	}
	return &prng{state: h}
}

func fin64(z uint64) uint64 {
	z = (z ^ (z >> 30)) * 0xBF58476D1CE4E5B9
	z = (z ^ (z >> 27)) * 0x94D049BB133111EB
	return z ^ (z >> 31)
}

func (r *prng) next() uint64 {
	r.state += goldenGamma
	return fin64(r.state)
}

func (r *prng) intn(n int) int {
	if n <= 1 {
		return 0
	}
	return int(r.next() % uint64(n))
}

func (r *prng) float() float64 {
	return float64(r.next()>>11) / (1 << 53)
}

// text returns n bytes of pseudo random hexadecimal text.
func (r *prng) text(n int) string {
	const digits = "0123456789abcdef"
	b := make([]byte, n)
	for i := 0; i < n; {
		v := r.next()
		for k := 0; k < 16 && i < n; k++ {
			b[i] = digits[v&0xf]
			v >>= 4
			i++
		}
	}
	return string(b)
}

// ---------------------------------------------------------------------------
// Attempts and step trees.

// StepNode is one generated step.
type StepNode struct {
	ID          string
	ParentID    string
	Title       string
	Description string
	Category    string
	Location    string
	Seq         int // creation (begin) index within the attempt
	Depth       int // 1 for a top-level step
	Start       time.Time
	Duration    time.Duration
	Status      string
	Error       string
	Children    []*StepNode

	parent *StepNode
}

// StepEvent is a step.begin or step.end in emission (DFS) order.
type StepEvent struct {
	Begin bool
	Node  *StepNode
}

// Failure is one test.failure or test.error event of an attempt.
type Failure struct {
	Message string
	Stack   string
}

// Attempt is one generated execution of a test.
type Attempt struct {
	Index    int
	Status   string
	Roots    []*StepNode
	Events   []StepEvent
	Steps    int // total step count, nested included
	MaxDepth int
	Failures []Failure // test.failure events, in emission order
	Errors   []Failure // test.error events, in emission order
}

var stepEpoch = time.UnixMilli(1_700_000_000_000).UTC()

var stepTitles = []string{
	"locator.click(getByRole('button', { name: 'Add to cart' }))",
	"expect.toBeVisible(getByTestId('checkout-summary'))",
	"page.goto(https://shop.example.com/products/12345)",
	"locator.fill(getByLabel('Email address'))",
	"Login as standard user",
	"Fill in shipping details",
	"page.waitForResponse(/api\\/orders/)",
}

var stepCategories = []string{"pw:api", "test.step", "expect"}

// failureKinds says which reporting events a failed attempt emits: a
// test.failure, a test.error, or both.
func (w *Workload) failureKinds(t *TestPlan, attempt int) (failure, errEvt bool) {
	r := newPRNG(uint64(w.Spec.Seed), uint64(t.Index), uint64(attempt), saltFailure)
	switch r.intn(3) {
	case 0:
		return true, false
	case 1:
		return false, true
	}
	return true, true
}

// BuildAttempt generates attempt `attempt` of test t.
func (w *Workload) BuildAttempt(t *TestPlan, attempt int) *Attempt {
	a := &Attempt{Index: attempt, Status: w.attemptStatus(t, attempt)}
	w.buildSteps(t, a)
	if a.Status == statusFailed {
		failure, errEvt := w.failureKinds(t, attempt)
		if failure {
			a.Failures = append(a.Failures, Failure{
				Message: fmt.Sprintf("expect(received).toBe(expected) in %s attempt %d", t.ID, attempt),
				Stack:   fmt.Sprintf("Error: expect(received).toBe(expected)\n    at tests/e2e/checkout.spec.ts:12:5 (%s#%d)", t.ID, attempt),
			})
		}
		if errEvt {
			a.Errors = append(a.Errors, Failure{
				Message: fmt.Sprintf("TimeoutError: locator.click timed out in %s attempt %d", t.ID, attempt),
				Stack:   fmt.Sprintf("TimeoutError: locator.click\n    at tests/e2e/checkout.spec.ts:20:9 (%s#%d)", t.ID, attempt),
			})
		}
		failLastStep(a)
	}
	return a
}

// buildSteps generates a deterministic step tree with exactly Spec.Steps steps
// whose nesting never exceeds Spec.Depth. The first min(steps, depth) steps
// nest, so the requested depth is actually reached; the rest is a random walk
// that descends with probability PushProb.
func (w *Workload) buildSteps(t *TestPlan, a *Attempt) {
	steps, maxDepth := w.Spec.Steps, w.Spec.Depth
	if steps == 0 {
		return
	}
	forced := steps
	if maxDepth < forced {
		forced = maxDepth
	}
	r := newPRNG(uint64(w.Spec.Seed), uint64(t.Index), uint64(a.Index), saltSteps)
	a.Events = make([]StepEvent, 0, 2*steps)
	stack := make([]*StepNode, 0, forced)
	created := 0
	for created < steps || len(stack) > 0 {
		push := false
		if created < steps && len(stack) < maxDepth {
			push = len(stack) == 0 || created < forced || r.float() < w.Spec.PushProb
		}
		if !push {
			n := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			a.Events = append(a.Events, StepEvent{Node: n})
			continue
		}
		n := &StepNode{
			ID:       fmt.Sprintf("%s-r%d-s%06d", t.ID, a.Index, created),
			Title:    stepTitles[r.intn(len(stepTitles))],
			Category: stepCategories[r.intn(len(stepCategories))],
			Location: fmt.Sprintf("/home/runner/work/shop/shop/tests/e2e/checkout/flow.spec.ts:%d:%d", 10+r.intn(400), 3+r.intn(40)),
			Seq:      created,
			Depth:    len(stack) + 1,
			Start:    stepEpoch.Add(time.Duration(a.Index)*time.Hour + time.Duration(created)*7*time.Millisecond),
			Duration: time.Duration(1+r.intn(500)) * time.Millisecond,
			Status:   statusPassed,
		}
		if w.Spec.StepBytes > 0 {
			n.Description = r.text(w.Spec.StepBytes)
		}
		if len(stack) > 0 {
			p := stack[len(stack)-1]
			n.parent = p
			n.ParentID = p.ID
			p.Children = append(p.Children, n)
		} else {
			a.Roots = append(a.Roots, n)
		}
		created++
		stack = append(stack, n)
		if len(stack) > a.MaxDepth {
			a.MaxDepth = len(stack)
		}
		a.Events = append(a.Events, StepEvent{Begin: true, Node: n})
	}
	a.Steps = created
}

// failLastStep marks the most recently begun step and all its ancestors failed,
// the way a reporter propagates a failing nested step.
func failLastStep(a *Attempt) {
	if a.Steps == 0 {
		return
	}
	var last *StepNode
	for i := len(a.Events) - 1; i >= 0; i-- {
		if a.Events[i].Begin && a.Events[i].Node.Seq == a.Steps-1 {
			last = a.Events[i].Node
			break
		}
	}
	for n := last; n != nil; n = n.parent {
		n.Status = statusFailed
		n.Error = fmt.Sprintf("step failed: %s", n.Title)
	}
}

// ---------------------------------------------------------------------------
// Events.

// EventKind is the type of one ingestion RPC.
type EventKind int

// Event kinds, in the order a shard emits them.
const (
	KindRunStart EventKind = iota
	KindSuiteBegin
	KindSuiteEnd
	KindTestBegin
	KindStepBegin
	KindStepEnd
	KindTestFailure
	KindTestError
	KindTestEnd
	KindRunEnd
	numKinds
)

var kindNames = [numKinds]string{
	"run.start", "suite.begin", "suite.end", "test.begin", "step.begin",
	"step.end", "test.failure", "test.error", "test.end", "run.end",
}

func (k EventKind) String() string {
	if k < 0 || k >= numKinds {
		return "unknown"
	}
	return kindNames[k]
}

// Event is one ingestion RPC request.
type Event struct {
	Kind  EventKind
	Shard int
	Req   proto.Message
}

// Counts is a message tally per kind.
type Counts struct {
	Total  int
	ByKind [numKinds]int
}

func (c *Counts) add(k EventKind, n int) {
	c.ByKind[k] += n
	c.Total += n
}

func (c *Counts) merge(o Counts) {
	for k := range o.ByKind {
		c.add(EventKind(k), o.ByKind[k])
	}
}

// ShardCounts computes how many messages one shard sends, without generating
// any step tree.
func (w *Workload) ShardCounts(shard int) Counts {
	var c Counts
	sh := &w.Shards[shard]
	c.add(KindRunStart, 1)
	c.add(KindRunEnd, 1)
	if w.Spec.SuiteEvents {
		c.add(KindSuiteBegin, len(sh.Suites))
		c.add(KindSuiteEnd, len(sh.Suites))
	}
	for _, ti := range sh.Tests {
		t := &w.Tests[ti]
		for attempt := 0; attempt < t.Attempts; attempt++ {
			c.add(KindTestBegin, 1)
			c.add(KindTestEnd, 1)
			c.add(KindStepBegin, w.Spec.Steps)
			c.add(KindStepEnd, w.Spec.Steps)
			if w.attemptStatus(t, attempt) == statusFailed {
				failure, errEvt := w.failureKinds(t, attempt)
				if failure {
					c.add(KindTestFailure, 1)
				}
				if errEvt {
					c.add(KindTestError, 1)
				}
			}
		}
	}
	return c
}

// Counts computes how many messages the whole workload produces.
func (w *Workload) Counts() Counts {
	var c Counts
	for sh := range w.Shards {
		c.merge(w.ShardCounts(sh))
	}
	return c
}

func statusEnum(s string) common.TestStatus {
	if v, ok := common.TestStatus_value[s]; ok {
		return common.TestStatus(v)
	}
	return common.TestStatus_UNKNOWN
}

// EmitShard generates the full, ordered event sequence of one shard:
// run.start, [suite.begin], tests (every attempt: test.begin, step events,
// test.failure/test.error, test.end), [suite.end], run.end. emit may stop the
// generation by returning an error.
func (w *Workload) EmitShard(shard int, emit func(Event) error) error {
	sh := &w.Shards[shard]
	started := w.now()
	send := func(k EventKind, req proto.Message) error {
		return emit(Event{Kind: k, Shard: shard, Req: req})
	}
	if err := send(KindRunStart, w.runStart(sh)); err != nil {
		return err
	}
	for si := range sh.Suites {
		su := &sh.Suites[si]
		if w.Spec.SuiteEvents {
			if err := send(KindSuiteBegin, &events.SuiteBeginEventRequest{Suite: w.suiteRun(sh, su, common.TestStatus_RUNNING, nil)}); err != nil {
				return err
			}
		}
		suiteStatus := statusPassed
		for _, ti := range su.Tests {
			t := &w.Tests[ti]
			if t.Final == statusFailed {
				suiteStatus = statusFailed
			}
			for attempt := 0; attempt < t.Attempts; attempt++ {
				if err := w.emitAttempt(t, w.BuildAttempt(t, attempt), send); err != nil {
					return err
				}
			}
		}
		if w.Spec.SuiteEvents {
			end := w.now()
			if err := send(KindSuiteEnd, &events.SuiteEndEventRequest{Suite: w.suiteRun(sh, su, statusEnum(suiteStatus), &end)}); err != nil {
				return err
			}
		}
	}
	return send(KindRunEnd, &events.TestRunEndEventRequest{
		RunId:       w.Spec.RunID,
		FinalStatus: statusEnum(sh.Final),
		ExecutionId: sh.ExecID,
		StartTime:   timestamppb.New(started),
		Duration:    durationpb.New(w.now().Sub(started)),
	})
}

// shardMetadata returns the metadata a Playwright reporter attaches to a
// sharded run (1-based shard numbers), or nil when the run is not sharded.
func (w *Workload) shardMetadata(sh *ShardPlan) map[string]string {
	if !w.Spec.ShardMetadata || w.Spec.Shards < 2 {
		return nil
	}
	return map[string]string{
		"shard.current": fmt.Sprint(sh.Index + 1),
		"shard.total":   fmt.Sprint(w.Spec.Shards),
	}
}

func (w *Workload) runStart(sh *ShardPlan) *events.ReportRunStartEventRequest {
	suites := make([]*entities.TestSuiteRun, 0, len(sh.Suites))
	for si := range sh.Suites {
		su := &sh.Suites[si]
		suite := w.suiteRun(sh, su, common.TestStatus_UNKNOWN, nil)
		for _, ti := range su.Tests {
			t := &w.Tests[ti]
			suite.TestCases = append(suite.TestCases, &entities.TestCaseRun{
				Id: t.ID, Name: t.ID, RunId: w.Spec.RunID, TestSuiteId: su.ID, ExecutionId: sh.ExecID,
			})
		}
		suites = append(suites, suite)
	}
	return &events.ReportRunStartEventRequest{
		RunId:       w.Spec.RunID,
		TestSuites:  suites,
		TotalTests:  int32(len(sh.Tests)),
		Name:        "loadtest",
		ExecutionId: sh.ExecID,
		Metadata:    w.shardMetadata(sh),
	}
}

func (w *Workload) suiteRun(sh *ShardPlan, su *SuitePlan, status common.TestStatus, end *time.Time) *entities.TestSuiteRun {
	s := &entities.TestSuiteRun{
		Id: su.ID, Name: "suite", RunId: w.Spec.RunID, ExecutionId: sh.ExecID, Project: "bench", Status: status,
	}
	if end != nil {
		s.EndTime = timestamppb.New(*end)
	} else {
		s.StartTime = timestamppb.New(w.now())
	}
	return s
}

func (w *Workload) testCase(t *TestPlan, attempt int, status common.TestStatus, end bool) *entities.TestCaseRun {
	tc := &entities.TestCaseRun{
		Id: t.ID, Name: t.ID, RunId: w.Spec.RunID, TestSuiteId: t.SuiteID, ExecutionId: t.ExecID,
		Status: status, StartTime: timestamppb.New(w.now()), Location: "tests/e2e/checkout.spec.ts:12",
		RetryIndex: int32(attempt), RetryCount: int32(w.Spec.Retries),
	}
	if end {
		tc.EndTime = timestamppb.New(w.now())
		tc.Duration = durationpb.New(2 * time.Second)
	}
	return tc
}

// Constant step attributes the generator sends and the verifier expects back.
const (
	stepType         = "action"
	stepWorkerIndex  = "3"
	stepMetaAPIName  = "locator.click"
	stepMetaSelector = "internal:role=button"
)

func (w *Workload) step(t *TestPlan, attempt int, n *StepNode, begin bool) *entities.StepRun {
	st := &entities.StepRun{
		Id: n.ID, RunId: w.Spec.RunID, TestCaseId: w.Spec.RunID + "-" + t.ID, ParentStepId: n.ParentID,
		Title: n.Title, Type: stepType, Category: n.Category, Location: n.Location,
		ExecutionId: t.ExecID, WorkerIndex: stepWorkerIndex, RetryIndex: int32(attempt), StartTime: timestamppb.New(n.Start),
		Metadata: map[string]string{"apiName": stepMetaAPIName, "selector": stepMetaSelector},
	}
	if begin {
		// The padding travels once, with step.begin, which is what the
		// processor stores.
		st.Description = n.Description
		st.Status = common.TestStatus_RUNNING
		return st
	}
	st.Status = statusEnum(n.Status)
	st.Duration = durationpb.New(n.Duration)
	if n.Error != "" {
		st.Error = n.Error
		st.Errors = []string{n.Error}
	}
	return st
}

func (w *Workload) emitAttempt(t *TestPlan, a *Attempt, send func(EventKind, proto.Message) error) error {
	if err := send(KindTestBegin, &events.TestBeginEventRequest{TestCase: w.testCase(t, a.Index, common.TestStatus_RUNNING, false)}); err != nil {
		return err
	}
	for _, ev := range a.Events {
		var err error
		if ev.Begin {
			err = send(KindStepBegin, &events.StepBeginEventRequest{Step: w.step(t, a.Index, ev.Node, true)})
		} else {
			err = send(KindStepEnd, &events.StepEndEventRequest{Step: w.step(t, a.Index, ev.Node, false)})
		}
		if err != nil {
			return err
		}
	}
	for _, f := range a.Failures {
		req := &events.TestFailureEventRequest{
			TestId: t.ID, FailureMessage: f.Message, StackTrace: f.Stack, Timestamp: timestamppb.New(w.now()),
			RunId: w.Spec.RunID, RetryIndex: int32(a.Index), ExecutionId: t.ExecID,
		}
		if err := send(KindTestFailure, req); err != nil {
			return err
		}
	}
	for _, e := range a.Errors {
		req := &events.TestErrorEventRequest{
			TestId: t.ID, ErrorMessage: e.Message, StackTrace: e.Stack, Timestamp: timestamppb.New(w.now()),
			RunId: w.Spec.RunID, RetryIndex: int32(a.Index), ExecutionId: t.ExecID,
		}
		if err := send(KindTestError, req); err != nil {
			return err
		}
	}
	return send(KindTestEnd, &events.TestEndEventRequest{TestCase: w.testCase(t, a.Index, statusEnum(a.Status), true)})
}

package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// storedStep is a step as the processor persisted it in test_attempts.steps.
type storedStep struct {
	ID            string         `json:"id"`
	RunID         string         `json:"runId"`
	ExecutionID   string         `json:"executionId"`
	TestCaseRunID string         `json:"testCaseRunId"`
	ParentStepID  string         `json:"parentStepId"`
	Title         string         `json:"title"`
	Description   string         `json:"description"`
	StartTime     *time.Time     `json:"startTime"`
	Duration      *int64         `json:"duration"`
	Type          string         `json:"type"`
	Metadata      map[string]any `json:"metadata"`
	WorkerIndex   string         `json:"workerIndex"`
	Status        string         `json:"status"`
	Category      string         `json:"category"`
	Location      string         `json:"location"`
	RetryIndex    int32          `json:"retryIndex"`
	Error         string         `json:"error"`
	Errors        []string       `json:"errors"`
	Steps         []*storedStep  `json:"steps"`
}

// parseSteps decodes test_attempts.steps. NULL, an empty value, `null` and `[]`
// all mean "no steps".
func parseSteps(raw []byte) ([]*storedStep, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return nil, nil
	}
	var steps []*storedStep
	if err := json.Unmarshal(raw, &steps); err != nil {
		return nil, err
	}
	return steps, nil
}

// maxProblemExamples bounds the examples kept per compared attempt.
const maxProblemExamples = 5

// TreeReport is the outcome of comparing a stored step tree with the generated
// one. Every counter is zero for a faithful copy.
type TreeReport struct {
	Top      int // top-level steps stored
	Total    int // all steps stored, nested included
	MaxDepth int // deepest nesting stored (1 = only top-level steps)

	Unfinished      int // steps without end data (running status or no duration)
	Duplicates      int // step ids stored more than once
	Unexpected      int // stored steps that were never generated
	Missing         int // generated steps that are not stored
	Misplaced       int // steps stored below the wrong parent or at the wrong depth
	FieldMismatches int // steps whose attributes differ from the generated ones
	OrderViolations int // steps stored out of begin order among their siblings

	Problems []string // a few concrete examples
}

// OK reports whether the stored tree equals the generated one.
func (r *TreeReport) OK() bool {
	return r.Unfinished == 0 && r.Duplicates == 0 && r.Unexpected == 0 && r.Missing == 0 &&
		r.Misplaced == 0 && r.FieldMismatches == 0 && r.OrderViolations == 0
}

func (r *TreeReport) problem(format string, args ...any) {
	if len(r.Problems) < maxProblemExamples {
		r.Problems = append(r.Problems, fmt.Sprintf(format, args...))
	}
}

// Summary is a one-line description of what differs (empty when OK).
func (r *TreeReport) Summary() string {
	var parts []string
	add := func(n int, what string) {
		if n > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", n, what))
		}
	}
	add(r.Missing, "missing")
	add(r.Unexpected, "unexpected")
	add(r.Duplicates, "duplicate")
	add(r.Misplaced, "misplaced")
	add(r.OrderViolations, "out of order")
	add(r.Unfinished, "without end data")
	add(r.FieldMismatches, "with wrong attributes")
	return strings.Join(parts, ", ")
}

// merge adds the counters of o (examples are kept up to the bound).
func (r *TreeReport) merge(o TreeReport) {
	r.Top += o.Top
	r.Total += o.Total
	if o.MaxDepth > r.MaxDepth {
		r.MaxDepth = o.MaxDepth
	}
	r.Unfinished += o.Unfinished
	r.Duplicates += o.Duplicates
	r.Unexpected += o.Unexpected
	r.Missing += o.Missing
	r.Misplaced += o.Misplaced
	r.FieldMismatches += o.FieldMismatches
	r.OrderViolations += o.OrderViolations
	for _, p := range o.Problems {
		r.problem("%s", p)
	}
}

// compareSteps checks the stored tree of attempt a of test t against the
// generated one: same steps (ids), same parent/child structure and depth,
// children in begin order, every step finished, attributes unchanged.
func compareSteps(w *Workload, t *TestPlan, a *Attempt, stored []*storedStep) TreeReport {
	rep := TreeReport{Top: len(stored)}
	expected := make(map[string]*StepNode, a.Steps)
	for _, ev := range a.Events {
		if ev.Begin {
			expected[ev.Node.ID] = ev.Node
		}
	}
	seen := make(map[string]struct{}, len(expected))
	label := fmt.Sprintf("%s attempt %d", t.ID, a.Index)

	// unknownParent marks the children of a step that was not generated: their
	// placement cannot be judged.
	unknownParent := &StepNode{}

	var walk func(siblings []*storedStep, parent *StepNode, depth int)
	walk = func(siblings []*storedStep, parent *StepNode, depth int) {
		if len(siblings) > 0 && depth > rep.MaxDepth {
			rep.MaxDepth = depth
		}
		prevSeq := -1
		for _, got := range siblings {
			rep.Total++
			if got == nil {
				rep.Unexpected++
				rep.problem("%s: null step stored at depth %d", label, depth)
				continue
			}
			finished := got.Status != "" && got.Status != "RUNNING" && got.Duration != nil
			if !finished {
				rep.Unfinished++
			}
			exp, known := expected[got.ID]
			if !known {
				rep.Unexpected++
				rep.problem("%s: unexpected step %q at depth %d", label, got.ID, depth)
				walk(got.Steps, unknownParent, depth+1)
				continue
			}
			if _, dup := seen[got.ID]; dup {
				rep.Duplicates++
				rep.problem("%s: step %q stored more than once", label, got.ID)
				walk(got.Steps, exp, depth+1)
				continue
			}
			seen[got.ID] = struct{}{}

			// Depth follows from the chain of parents, so judging the parent
			// (by identity and by the stored parentStepId) is enough.
			if parent != unknownParent && (exp.parent != parent || got.ParentStepID != exp.ParentID) {
				rep.Misplaced++
				rep.problem("%s: step %q stored at depth %d under %q (parentStepId %q), generated at depth %d under %q",
					label, got.ID, depth, idOf(parent), got.ParentStepID, exp.Depth, idOf(exp.parent))
			}
			if exp.Seq < prevSeq {
				rep.OrderViolations++
				rep.problem("%s: step %q (begin #%d) stored after a later sibling (begin #%d)", label, got.ID, exp.Seq, prevSeq)
			} else {
				prevSeq = exp.Seq
			}
			if diffs := stepDiffs(w, t, a, exp, got); len(diffs) > 0 {
				rep.FieldMismatches++
				rep.problem("%s: step %q differs in %s", label, got.ID, strings.Join(diffs, ", "))
			}
			walk(got.Steps, exp, depth+1)
		}
	}
	walk(stored, nil, 1)

	rep.Missing = len(expected) - len(seen)
	if rep.Missing > 0 {
		for _, ev := range a.Events {
			if !ev.Begin {
				continue
			}
			if _, ok := seen[ev.Node.ID]; !ok {
				rep.problem("%s: step %q was not stored", label, ev.Node.ID)
				break
			}
		}
	}
	return rep
}

func idOf(n *StepNode) string {
	if n == nil {
		return ""
	}
	return n.ID
}

// stepDiffs names the attributes of got that differ from the generated step.
func stepDiffs(w *Workload, t *TestPlan, a *Attempt, exp *StepNode, got *storedStep) []string {
	var d []string
	check := func(ok bool, name string) {
		if !ok {
			d = append(d, name)
		}
	}
	check(got.Title == exp.Title, "title")
	check(got.Description == exp.Description, "description")
	check(got.Category == exp.Category, "category")
	check(got.Location == exp.Location, "location")
	check(got.Type == stepType, "type")
	check(got.WorkerIndex == stepWorkerIndex, "workerIndex")
	check(got.Status == exp.Status, "status")
	check(got.Duration != nil && *got.Duration == exp.Duration.Nanoseconds(), "duration")
	check(got.StartTime != nil && got.StartTime.UnixMilli() == exp.Start.UnixMilli(), "startTime")
	check(got.RunID == w.Spec.RunID, "runId")
	check(got.ExecutionID == t.ExecID, "executionId")
	check(got.RetryIndex == int32(a.Index), "retryIndex")
	check(got.TestCaseRunID == t.ID || got.TestCaseRunID == w.Spec.RunID+"-"+t.ID, "testCaseRunId")
	api, _ := got.Metadata["apiName"].(string)
	sel, _ := got.Metadata["selector"].(string)
	check(api == stepMetaAPIName && sel == stepMetaSelector, "metadata")
	if exp.Error != "" {
		check(got.Error == exp.Error, "error")
		check(len(got.Errors) == 1 && got.Errors[0] == exp.Error, "errors")
	} else {
		check(got.Error == "" && len(got.Errors) == 0, "error")
	}
	return d
}

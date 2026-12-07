package main

import (
	"fmt"
	"strings"
)

// StatsRow mirrors the counters of a run_stats row.
type StatsRow struct {
	Total       int `json:"total"`
	Passed      int `json:"passed"`
	Failed      int `json:"failed"`
	Flaky       int `json:"flaky"`
	Skipped     int `json:"skipped"`
	Broken      int `json:"broken"`
	Timedout    int `json:"timedout"`
	Interrupted int `json:"interrupted"`
	Unknown     int `json:"unknown"`
	NotRun      int `json:"not_run"`
	Running     int `json:"running"`
}

// statsColumns lists the run_stats counter columns in the order of
// (*StatsRow).targets.
const statsColumns = "total, passed, failed, flaky, skipped, broken, timedout, interrupted, unknown, not_run, running"

// targets returns scan destinations in the order of statsColumns.
func (s *StatsRow) targets() []any {
	return []any{&s.Total, &s.Passed, &s.Failed, &s.Flaky, &s.Skipped, &s.Broken,
		&s.Timedout, &s.Interrupted, &s.Unknown, &s.NotRun, &s.Running}
}

// add counts one test with the given terminal status, using the same status to
// column mapping as the processor (an empty status counts as running, anything
// unrecognised as unknown).
func (s *StatsRow) add(status string) {
	s.Total++
	switch status {
	case "PASSED":
		s.Passed++
	case "FAILED":
		s.Failed++
	case "SKIPPED":
		s.Skipped++
	case "FLAKY":
		s.Flaky++
	case "BROKEN":
		s.Broken++
	case "TIMEDOUT":
		s.Timedout++
	case "INTERRUPTED":
		s.Interrupted++
	case "NOT_RUN":
		s.NotRun++
	case "RUNNING", "":
		s.Running++
	default:
		s.Unknown++
	}
}

// fields returns the counters by column name, in a stable order.
func (s StatsRow) fields() []statField {
	return []statField{
		{"total", s.Total}, {"passed", s.Passed}, {"failed", s.Failed}, {"flaky", s.Flaky},
		{"skipped", s.Skipped}, {"broken", s.Broken}, {"timedout", s.Timedout},
		{"interrupted", s.Interrupted}, {"unknown", s.Unknown}, {"not_run", s.NotRun}, {"running", s.Running},
	}
}

type statField struct {
	name string
	n    int
}

// String lists the total and every non-zero counter.
func (s StatsRow) String() string {
	parts := make([]string, 0, 4)
	for i, f := range s.fields() {
		if i == 0 || f.n != 0 {
			parts = append(parts, fmt.Sprintf("%s=%d", f.name, f.n))
		}
	}
	return strings.Join(parts, " ")
}

// diff lists the counters in which s and o differ ("failed: 3 != 4").
func (s StatsRow) diff(o StatsRow) []string {
	var out []string
	a, b := s.fields(), o.fields()
	for i := range a {
		if a[i].n != b[i].n {
			out = append(out, fmt.Sprintf("%s: %d != %d", a[i].name, a[i].n, b[i].n))
		}
	}
	return out
}

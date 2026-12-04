package main

import (
	"crypto/rand"
	"encoding/hex"
	"flag"
	"fmt"
	"sort"
	"strings"
	"time"
)

// workloadFlags are the flags that describe a workload; `send` and `verify`
// register the same set so both regenerate the identical workload.
type workloadFlags struct {
	fs *flag.FlagSet

	workload      string
	seed          int64
	runID         string
	shards        int
	tests         int
	steps         int
	depth         int
	pushProb      float64
	retryFraction float64
	failFraction  float64
	retries       int
	testsPerSuite int
	suiteEvents   bool
	shardMeta     bool
	stepBytes     int
	sendResult    string
}

func addWorkloadFlags(fs *flag.FlagSet, withSendResult bool) *workloadFlags {
	f := &workloadFlags{fs: fs}
	fs.StringVar(&f.workload, "workload", "w1", "workload preset: "+presetNames)
	fs.Int64Var(&f.seed, "seed", 1, "seed; the same seed always generates the same workload")
	fs.StringVar(&f.runID, "run-id", "", "run id shared by every shard (send: generated when empty)")
	fs.IntVar(&f.shards, "shards", 2, "independent sequential senders (one execution each)")
	fs.IntVar(&f.tests, "tests", 0, "total tests (overrides the preset)")
	fs.IntVar(&f.steps, "steps", 0, "steps per test attempt (overrides the preset)")
	fs.IntVar(&f.depth, "depth", 0, "maximum step nesting depth (overrides the preset)")
	fs.Float64Var(&f.pushProb, "push-prob", 0.5, "probability that the next step nests below the current one")
	fs.Float64Var(&f.retryFraction, "retry-fraction", 0, "fraction of tests that fail on attempt 0 (failure/error event, retry_index=0) and pass on attempt 1 (retry_index=1): flaky")
	fs.Float64Var(&f.failFraction, "fail-fraction", 0, "fraction of tests that fail on every one of --retries+1 attempts, each with its own retry_index")
	fs.IntVar(&f.retries, "retries", 1, "retries allowed per test (retry_count); failing tests run retries+1 attempts")
	fs.IntVar(&f.testsPerSuite, "tests-per-suite", 0, "tests per suite within a shard (0 = one suite per shard)")
	fs.BoolVar(&f.suiteEvents, "suite-events", false, "also send suite.begin/suite.end (adds 2 messages per suite)")
	fs.BoolVar(&f.shardMeta, "shard-metadata", true, "send Playwright-style shard.current/shard.total metadata when shards > 1")
	fs.IntVar(&f.stepBytes, "step-bytes", 0, "pad every step.begin with this many bytes of description text")
	if withSendResult {
		fs.StringVar(&f.sendResult, "send-result", "", "load the workload spec (and drop count) from the --out file of `send`; other workload flags are ignored")
	}
	return f
}

// explicit returns the names of the flags set on the command line.
func (f *workloadFlags) explicit() map[string]bool {
	set := map[string]bool{}
	f.fs.Visit(func(fl *flag.Flag) { set[fl.Name] = true })
	return set
}

// spec resolves the flags (preset first, explicit flags override) into a Spec.
// With allowGenerate a missing --run-id is generated.
func (f *workloadFlags) spec(allowGenerate bool) (Spec, error) {
	name := f.workload
	p, ok := presets[name]
	if name == "custom" {
		p, ok = presets["w1"], true
	}
	if !ok {
		return Spec{}, usagef("unknown --workload %q (valid: %s)", name, presetNames)
	}
	set := f.explicit()
	tests, steps, depth := p.Tests, p.Steps, p.Depth
	reshaped := false
	if set["tests"] {
		tests, reshaped = f.tests, true
	}
	if set["steps"] {
		steps, reshaped = f.steps, true
	}
	if set["depth"] {
		depth, reshaped = f.depth, true
	}
	if reshaped && name != "heavy" {
		name = "custom"
	}
	runID := f.runID
	if runID == "" {
		if !allowGenerate {
			return Spec{}, usagef("--run-id (or --send-result) is required")
		}
		runID = newRunID()
	}
	s := Spec{
		Workload: name, Seed: f.seed, RunID: runID, Shards: f.shards,
		Tests: tests, Steps: steps, Depth: depth, PushProb: f.pushProb,
		RetryFraction: f.retryFraction, FailFraction: f.failFraction, Retries: f.retries,
		TestsPerSuite: f.testsPerSuite, SuiteEvents: f.suiteEvents, ShardMetadata: f.shardMeta,
		StepBytes: f.stepBytes,
	}
	if err := s.Validate(); err != nil {
		return Spec{}, usagef("%v", err)
	}
	return s, nil
}

// newRunID returns a unique, sortable run id.
func newRunID() string {
	var b [3]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("lt-%d", time.Now().UnixNano())
	}
	return fmt.Sprintf("lt-%s-%s", time.Now().UTC().Format("20060102-150405"), hex.EncodeToString(b[:]))
}

// listPresets renders the preset table for --help output.
func listPresets() string {
	names := make([]string, 0, len(presets))
	for n := range presets {
		names = append(names, n)
	}
	sort.Strings(names)
	var b strings.Builder
	for _, n := range names {
		fmt.Fprintf(&b, "  %-6s %s\n", n, presets[n].Desc)
	}
	b.WriteString("  custom starts from w1 and takes --tests/--steps/--depth as given\n")
	return b.String()
}

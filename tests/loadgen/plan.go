package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
)

const planSchema = "observer.loadgen.plan/v1"

// Plan is the offline description of a workload: what `send` would produce.
type Plan struct {
	Schema   string         `json:"schema"`
	Spec     Spec           `json:"spec"`
	Messages int            `json:"messages"`
	ByKind   map[string]int `json:"by_kind"`
	Tests    int            `json:"tests"`
	Attempts int            `json:"attempts"`
	Steps    int            `json:"steps"`
	// ExpectedRun and ExpectedStats are what `verify` expects to find.
	ExpectedRun   string   `json:"expected_run_status"`
	ExpectedStats StatsRow `json:"expected_stats"`
}

// planWorkload computes the plan without generating any step tree.
func planWorkload(spec Spec) (*Plan, error) {
	w, err := NewWorkload(spec)
	if err != nil {
		return nil, err
	}
	c := w.Counts()
	p := &Plan{
		Schema: planSchema, Spec: spec, Messages: c.Total,
		ByKind: map[string]int{}, Tests: len(w.Tests),
		ExpectedRun: w.RunFinal(), ExpectedStats: w.ExpectedStats(),
	}
	for k := EventKind(0); k < numKinds; k++ {
		if c.ByKind[k] > 0 {
			p.ByKind[k.String()] = c.ByKind[k]
		}
	}
	for i := range w.Tests {
		p.Attempts += w.Tests[i].Attempts
	}
	p.Steps = p.Attempts * spec.Steps
	return p, nil
}

// runPlan implements `plan`: print how many messages a workload produces.
func runPlan(_ context.Context, args []string) error {
	fs := flag.NewFlagSet("plan", flag.ContinueOnError)
	wf := addWorkloadFlags(fs, false)
	asJSON := fs.Bool("json", false, "print one JSON line instead of the table")
	var usageErr error
	fs.Usage = func() {
		_, usageErr = fmt.Fprintf(fs.Output(), "usage: loadgen plan [workload flags] [--json]\n\nPrints the number of messages (per kind) a workload produces and what verify\nwill expect, without contacting any service.\n\nworkloads:\n%s\nflags:\n", listPresets())
		fs.PrintDefaults()
	}
	if err := parseFlags(fs, args); err != nil {
		return errors.Join(err, usageErr)
	}
	if usageErr != nil {
		return fmt.Errorf("print plan usage: %w", usageErr)
	}
	spec, err := wf.spec(true)
	if err != nil {
		return err
	}
	p, err := planWorkload(spec)
	if err != nil {
		return usagef("%v", err)
	}
	if *asJSON {
		b, err := json.Marshal(p)
		if err != nil {
			return err
		}
		fmt.Println(string(b))
		return nil
	}
	fmt.Printf("PLAN workload   %s: %s, seed=%d shards=%d\n", spec.Workload, spec.Describe(), spec.Seed, spec.Shards)
	fmt.Printf("PLAN tests      %d tests, %d attempts, %d steps\n", p.Tests, p.Attempts, p.Steps)
	fmt.Printf("PLAN messages   %s\n", thousands(p.Messages))
	for k := EventKind(0); k < numKinds; k++ {
		if n := p.ByKind[k.String()]; n > 0 {
			fmt.Printf("PLAN   %-13s %s\n", k.String(), thousands(n))
		}
	}
	fmt.Printf("PLAN expected   run=%s run_stats=%s\n", p.ExpectedRun, p.ExpectedStats)
	return nil
}

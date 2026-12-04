package main

import (
	"context"
	"errors"
	"flag"
	"io"
	"os"
	"strings"
	"testing"
)

// TestMain keeps the test output readable: the commands under test print
// progress and usage text on stderr. Failures are reported by the testing
// package on stdout and are not affected.
func TestMain(m *testing.M) {
	if devNull, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0); err == nil {
		os.Stderr = devNull
	}
	os.Exit(m.Run())
}

// captureStdout runs fn with os.Stdout redirected and returns what it wrote.
// Tests using it must not run in parallel.
func captureStdout(t *testing.T, fn func()) string {
	t.Helper()
	old := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan string, 1)
	go func() {
		b, _ := io.ReadAll(r)
		done <- string(b)
	}()
	os.Stdout = w
	func() {
		defer func() {
			os.Stdout = old
			_ = w.Close()
		}()
		fn()
	}()
	out := <-done
	_ = r.Close()
	return out
}

func TestExitCode(t *testing.T) {
	live := context.Background()
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	tests := []struct {
		name string
		ctx  context.Context
		err  error
		want int
	}{
		{"success", live, nil, 0},
		{"help", live, errHelp, 0},
		{"wrapped help", live, errors.Join(errors.New("x"), errHelp), 0},
		{"usage already printed", live, errUsagePrinted, 2},
		{"usage error", live, usagef("bad flag"), 2},
		{"wrapped usage error", live, errors.Join(errors.New("ctx"), usagef("bad")), 2},
		{"negative verdict", live, errFailed, 1},
		{"other error", live, errors.New("boom"), 1},
		{"canceled but not interrupted", live, context.Canceled, 1},
		{"interrupted", cancelled, context.Canceled, 130},
		{"interrupted with context", cancelled, errors.Join(errors.New("send interrupted"), context.Canceled), 130},
		{"a verdict wins over an interrupt", cancelled, errFailed, 1},
		{"unrelated error after an interrupt", cancelled, errors.New("boom"), 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := exitCode(tt.ctx, "cmd", tt.err); got != tt.want {
				t.Fatalf("exitCode = %d, want %d", got, tt.want)
			}
		})
	}
}

func TestRunDispatch(t *testing.T) {
	if got := run(nil); got != 2 {
		t.Fatalf("no command: %d, want 2", got)
	}
	if got := run([]string{"bogus"}); got != 2 {
		t.Fatalf("unknown command: %d, want 2", got)
	}
	var code int
	out := captureStdout(t, func() { code = run([]string{"--help"}) })
	if code != 0 {
		t.Fatalf("--help: %d", code)
	}
	for _, c := range commands {
		if !strings.Contains(out, c.name) {
			t.Errorf("usage does not list %q", c.name)
		}
	}
	// `help <command>` shows the flags of that command and succeeds.
	if code := run([]string{"help", "plan"}); code != 0 {
		t.Fatalf("help plan: %d", code)
	}
	if code := run([]string{"plan", "--bogus-flag"}); code != 2 {
		t.Fatalf("a bad flag must exit 2, got %d", code)
	}
	if code := run([]string{"plan", "stray"}); code != 2 {
		t.Fatalf("stray argument must exit 2, got %d", code)
	}
}

func TestCommandTableIsComplete(t *testing.T) {
	seen := map[string]bool{}
	for _, c := range commands {
		if c.name == "" || c.summary == "" || c.run == nil {
			t.Errorf("incomplete command %+v", c)
		}
		if seen[c.name] {
			t.Errorf("duplicate command %q", c.name)
		}
		seen[c.name] = true
	}
	for _, name := range []string{"send", "drain", "verify", "reset", "delayproxy", "rtt", "report", "wait", "freeport", "plan"} {
		if !seen[name] {
			t.Errorf("command %q is missing", name)
		}
	}
}

func TestWorkloadFlags(t *testing.T) {
	parse := func(t *testing.T, args ...string) (*workloadFlags, error) {
		t.Helper()
		fs := flag.NewFlagSet("t", flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		f := addWorkloadFlags(fs, false)
		if err := fs.Parse(args); err != nil {
			t.Fatal(err)
		}
		return f, nil
	}
	mustSpec := func(t *testing.T, args ...string) Spec {
		t.Helper()
		f, _ := parse(t, args...)
		s, err := f.spec(true)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}

	t.Run("presets", func(t *testing.T) {
		for name, want := range map[string][3]int{"w1": {100, 10, 3}, "w2": {4, 1000, 8}, "w3": {400, 0, 1}, "heavy": {1, 20000, 30}} {
			s := mustSpec(t, "--workload", name)
			if s.Workload != name || [3]int{s.Tests, s.Steps, s.Depth} != want {
				t.Errorf("%s: %s tests=%d steps=%d depth=%d, want %v", name, s.Workload, s.Tests, s.Steps, s.Depth, want)
			}
		}
	})
	t.Run("defaults", func(t *testing.T) {
		s := mustSpec(t)
		if s.Workload != "w1" || s.Shards != 2 || s.Seed != 1 || s.Retries != 1 || s.SuiteEvents || !s.ShardMetadata || s.PushProb != 0.5 {
			t.Fatalf("defaults: %+v", s)
		}
	})
	t.Run("an override turns a preset into custom", func(t *testing.T) {
		s := mustSpec(t, "--workload", "w2", "--tests", "7")
		if s.Workload != "custom" || s.Tests != 7 || s.Steps != 1000 || s.Depth != 8 {
			t.Fatalf("spec %+v", s)
		}
	})
	t.Run("heavy keeps its name when reshaped", func(t *testing.T) {
		s := mustSpec(t, "--workload", "heavy", "--tests", "3", "--steps", "500", "--depth", "40")
		if s.Workload != "heavy" || s.Tests != 3 || s.Steps != 500 || s.Depth != 40 {
			t.Fatalf("spec %+v", s)
		}
	})
	t.Run("custom starts from w1", func(t *testing.T) {
		s := mustSpec(t, "--workload", "custom", "--steps", "4")
		if s.Workload != "custom" || s.Tests != 100 || s.Steps != 4 || s.Depth != 3 {
			t.Fatalf("spec %+v", s)
		}
	})
	t.Run("explicit zero is honoured", func(t *testing.T) {
		s := mustSpec(t, "--workload", "w1", "--steps", "0")
		if s.Steps != 0 || s.Workload != "custom" {
			t.Fatalf("spec %+v", s)
		}
	})
	t.Run("every knob is carried over", func(t *testing.T) {
		s := mustSpec(t, "--seed", "9", "--run-id", "r1", "--shards", "4", "--retry-fraction", "0.1", "--fail-fraction", "0.2",
			"--retries", "3", "--tests-per-suite", "5", "--suite-events", "--shard-metadata=false", "--step-bytes", "64", "--push-prob", "0.7")
		want := Spec{Workload: "w1", Seed: 9, RunID: "r1", Shards: 4, Tests: 100, Steps: 10, Depth: 3, PushProb: 0.7,
			RetryFraction: 0.1, FailFraction: 0.2, Retries: 3, TestsPerSuite: 5, SuiteEvents: true, ShardMetadata: false, StepBytes: 64}
		if s != want {
			t.Fatalf("spec %+v, want %+v", s, want)
		}
	})
	t.Run("run ids", func(t *testing.T) {
		a, b := mustSpec(t), mustSpec(t)
		if !strings.HasPrefix(a.RunID, "lt-") || a.RunID == b.RunID {
			t.Fatalf("generated run ids %q %q must be unique and prefixed", a.RunID, b.RunID)
		}
		f, _ := parse(t, "--workload", "w1")
		var ue usageError
		if _, err := f.spec(false); !errors.As(err, &ue) {
			t.Fatalf("verify without a run id: %v", err)
		}
		if s, err := mustSpecAllowGenerate(t, false, "--run-id", "given"); err != nil || s.RunID != "given" {
			t.Fatalf("explicit run id: %+v %v", s, err)
		}
	})
	t.Run("rejects", func(t *testing.T) {
		var ue usageError
		for name, args := range map[string][]string{
			"unknown workload":   {"--workload", "w9"},
			"no shards":          {"--shards", "0"},
			"fractions over one": {"--retry-fraction", "0.6", "--fail-fraction", "0.6"},
			"negative tests":     {"--tests", "-1"},
		} {
			f, _ := parse(t, args...)
			if _, err := f.spec(true); !errors.As(err, &ue) {
				t.Errorf("%s: err = %v, want a usage error", name, err)
			}
		}
	})
	t.Run("an empty workload is valid", func(t *testing.T) {
		// Only run.start and run.end per shard: the run-end handling can be
		// exercised without any test.
		s := mustSpec(t, "--tests", "0", "--shards", "3")
		w, err := NewWorkload(s)
		if err != nil {
			t.Fatal(err)
		}
		if got := w.Counts().Total; got != 6 {
			t.Fatalf("%d messages, want run.start + run.end for each of 3 shards", got)
		}
	})
}

func mustSpecAllowGenerate(t *testing.T, allow bool, args ...string) (Spec, error) {
	t.Helper()
	fs := flag.NewFlagSet("t", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	f := addWorkloadFlags(fs, false)
	if err := fs.Parse(args); err != nil {
		t.Fatal(err)
	}
	return f.spec(allow)
}

func TestListPresets(t *testing.T) {
	s := listPresets()
	for _, want := range []string{"w1", "w2", "w3", "heavy", "custom"} {
		if !strings.Contains(s, want) {
			t.Errorf("preset list lacks %q:\n%s", want, s)
		}
	}
}

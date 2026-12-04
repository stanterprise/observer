package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestEnvOr(t *testing.T) {
	t.Setenv("LOADGEN_TEST_A", "")
	t.Setenv("LOADGEN_TEST_B", "from-b")
	t.Setenv("LOADGEN_TEST_C", "from-c")
	tests := []struct {
		name string
		def  string
		keys []string
		want string
	}{
		{"first non-empty wins", "def", []string{"LOADGEN_TEST_A", "LOADGEN_TEST_B", "LOADGEN_TEST_C"}, "from-b"},
		{"unset falls through", "def", []string{"LOADGEN_TEST_UNSET", "LOADGEN_TEST_C"}, "from-c"},
		{"nothing set uses the default", "def", []string{"LOADGEN_TEST_UNSET", "LOADGEN_TEST_A"}, "def"},
		{"no keys", "def", nil, "def"},
	}
	for _, tt := range tests {
		if got := envOr(tt.def, tt.keys...); got != tt.want {
			t.Errorf("%s: envOr = %q, want %q", tt.name, got, tt.want)
		}
	}
}

func TestSummarize(t *testing.T) {
	if got := summarize(nil); got != (Percentiles{}) {
		t.Fatalf("empty sample: %+v", got)
	}
	one := summarize([]time.Duration{7 * time.Millisecond})
	if one.Count != 1 || one.P50 != 7 || one.P99 != 7 || one.Max != 7 || one.Mean != 7 {
		t.Fatalf("single sample: %+v", one)
	}

	d := make([]time.Duration, 0, 100)
	for i := 100; i >= 1; i-- { // unsorted input
		d = append(d, time.Duration(i)*time.Millisecond)
	}
	p := summarize(d)
	if p.Count != 100 || p.P50 != 50 || p.P95 != 95 || p.P99 != 99 || p.Max != 100 || p.Mean != 50.5 {
		t.Fatalf("1..100ms: %+v", p)
	}
	if d[0] != time.Millisecond {
		t.Fatal("summarize is documented to sort its argument in place")
	}

	// Nearest rank: with 10 samples p99 is the largest, p50 the 5th.
	ten := make([]time.Duration, 10)
	for i := range ten {
		ten[i] = time.Duration(i+1) * time.Millisecond
	}
	if p := summarize(ten); p.P50 != 5 || p.P95 != 10 || p.P99 != 10 {
		t.Fatalf("10 samples: %+v", p)
	}
}

func TestThousands(t *testing.T) {
	for in, want := range map[int]string{
		0: "0", 7: "7", 999: "999", 1000: "1,000", 2204: "2,204", 12345: "12,345",
		100000: "100,000", 1234567: "1,234,567", -1: "-1", -1000: "-1,000", -1234567: "-1,234,567",
	} {
		if got := thousands(in); got != want {
			t.Errorf("thousands(%d) = %q, want %q", in, got, want)
		}
	}
}

func TestSplitList(t *testing.T) {
	if got := splitList(" a, b ,,c ,"); strings.Join(got, "|") != "a|b|c" {
		t.Fatalf("splitList = %q", got)
	}
	if splitList("") != nil || splitList(" , ") != nil {
		t.Fatal("blank list must yield nothing")
	}
}

func TestRoundAndMillis(t *testing.T) {
	if round(1.23456, 2) != 1.23 || round(1.235, 2) != 1.24 || round(-1.235, 2) != -1.24 || round(10, 0) != 10 {
		t.Fatalf("round: %v %v %v", round(1.23456, 2), round(1.235, 2), round(-1.235, 2))
	}
	if millis(1500*time.Microsecond) != 1.5 || millis(0) != 0 || millis(1234567*time.Nanosecond) != 1.235 {
		t.Fatalf("millis: %v %v", millis(1500*time.Microsecond), millis(1234567*time.Nanosecond))
	}
}

func TestJSONFileRoundTrip(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "r.json")
	in := map[string]any{"a": 1.0, "b": "x"}
	if err := writeJSONFile(path, in); err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	if err := readJSONFile(path, &out); err != nil || out["a"] != 1.0 || out["b"] != "x" {
		t.Fatalf("round trip: %v %v", out, err)
	}
	// Overwriting replaces the document atomically and leaves no temp files.
	if err := writeJSONFile(path, map[string]any{"c": true}); err != nil {
		t.Fatal(err)
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 {
		t.Fatalf("directory holds %d entries after two writes, want only the result file", len(entries))
	}
	if b, _ := os.ReadFile(path); !strings.HasSuffix(string(b), "}\n") {
		t.Fatalf("file should end with a newline: %q", b)
	}

	if err := writeJSONFile(filepath.Join(dir, "missing", "r.json"), in); err == nil {
		t.Fatal("writing into a missing directory must fail")
	}
	if err := writeJSONFile(path, make(chan int)); err == nil {
		t.Fatal("an unmarshalable value must fail")
	}
	if b, _ := os.ReadFile(path); !strings.Contains(string(b), `"c"`) {
		t.Fatal("a failed write must leave the previous file intact")
	}

	if err := readJSONFile(filepath.Join(dir, "nope.json"), &out); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing file: %v", err)
	}
	bad := filepath.Join(dir, "bad.json")
	if err := os.WriteFile(bad, []byte("{oops"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := readJSONFile(bad, &out); err == nil || !strings.Contains(err.Error(), "bad.json") {
		t.Fatalf("corrupt file error must name the file: %v", err)
	}
}

func TestUsageErrors(t *testing.T) {
	err := usagef("bad %s: %d", "flag", 3)
	var ue usageError
	if !errors.As(err, &ue) || err.Error() != "bad flag: 3" {
		t.Fatalf("usagef = %v", err)
	}
}

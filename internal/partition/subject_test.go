package partition_test

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/stanterprise/observer/internal/partition"
)

const testPrefix = "tests.events.v1"

func TestPartitionToken(t *testing.T) {
	tests := map[int]string{
		0: "p00", 7: "p07", 9: "p09", 10: "p10", 63: "p63", 64: "p64", 99: "p99",
		100: "p100", 123: "p123", 999: "p999", 1000: "p1000", 1023: "p1023",
	}
	for p, want := range tests {
		if got := partition.PartitionToken(p); got != want {
			t.Errorf("PartitionToken(%d) = %q, want %q", p, got, want)
		}
	}
	for p := 0; p < partition.MaxPartitions; p++ {
		if got, want := partition.PartitionToken(p), fmt.Sprintf("p%02d", p); got != want {
			t.Fatalf("PartitionToken(%d) = %q, want %q", p, got, want)
		}
	}

	// Out-of-range partitions do not panic and never parse back.
	for _, p := range []int{-1, -100, partition.MaxPartitions, 5000} {
		tok := partition.PartitionToken(p)
		if tok != fmt.Sprintf("p%d", p) {
			t.Errorf("PartitionToken(%d) = %q, want it formatted as is", p, tok)
		}
		if _, ok := partition.ParseSubject(testPrefix, partition.Subject(testPrefix, p, partition.TypeTestBegin)); ok {
			t.Errorf("a subject of partition %d parses back", p)
		}
	}
}

func TestSubjectBuilders(t *testing.T) {
	tests := []struct{ name, got, want string }{
		{"Subject", partition.Subject(testPrefix, 7, partition.TypeTestBegin), "tests.events.v1.p07.test.begin"},
		{"Subject high", partition.Subject(testPrefix, 63, partition.TypeRunEnd), "tests.events.v1.p63.run.end"},
		{"Subject three digits", partition.Subject(testPrefix, 123, partition.TypeStepEnd), "tests.events.v1.p123.step.end"},
		{"LiveSubject", partition.LiveSubject(testPrefix, partition.TypeStdout), "tests.events.v1.live.stdout"},
		{"LegacySubject", partition.LegacySubject(testPrefix, partition.TypeTestBegin), "tests.events.v1.test.begin"},
		{"FilterSubject", partition.FilterSubject(testPrefix, 7), "tests.events.v1.p07.>"},
		{"FilterSubject high", partition.FilterSubject(testPrefix, 63), "tests.events.v1.p63.>"},
		{"another prefix", partition.Subject("obs", 0, partition.TypeHeartbeat), "obs.p00.heartbeat"},
	}
	for _, tt := range tests {
		if tt.got != tt.want {
			t.Errorf("%s = %q, want %q", tt.name, tt.got, tt.want)
		}
	}
}

func TestLegacyFilterSubjects(t *testing.T) {
	got := partition.LegacyFilterSubjects(testPrefix)
	if len(got) != 13 {
		t.Fatalf("LegacyFilterSubjects has %d entries, want 13: %v", len(got), got)
	}
	for i, typ := range partition.AllTypes() {
		if want := testPrefix + "." + typ; got[i] != want {
			t.Errorf("LegacyFilterSubjects[%d] = %q, want %q", i, got[i], want)
		}
	}
	unique := slices.Clone(got)
	slices.Sort(unique)
	if len(slices.Compact(unique)) != len(got) {
		t.Errorf("LegacyFilterSubjects has duplicates: %v", got)
	}

	got[0] = "mutated"
	if again := partition.LegacyFilterSubjects(testPrefix); again[0] == "mutated" {
		t.Error("LegacyFilterSubjects returns a shared slice")
	}
}

func TestSubjectRoundTrip(t *testing.T) {
	partitions := []int{0, 1, 7, 9, 10, 63, 64, 99, 100, 123, 999, 1000, 1023}
	for _, prefix := range []string{testPrefix, "obs", "a.b.c.d", "p07", "live"} {
		for _, typ := range partition.AllTypes() {
			check := func(name, subject string, want partition.ParsedSubject) {
				t.Helper()
				got, ok := partition.ParseSubject(prefix, subject)
				if !ok || got != want {
					t.Errorf("%s: ParseSubject(%q, %q) = %+v, %v; want %+v", name, prefix, subject, got, ok, want)
				}
			}
			check("legacy", partition.LegacySubject(prefix, typ),
				partition.ParsedSubject{Scheme: partition.SchemeLegacy, Partition: -1, EventType: typ})
			check("live", partition.LiveSubject(prefix, typ),
				partition.ParsedSubject{Scheme: partition.SchemeLive, Partition: -1, EventType: typ})
			for _, p := range partitions {
				check(partition.PartitionToken(p), partition.Subject(prefix, p, typ),
					partition.ParsedSubject{Scheme: partition.SchemePartitioned, Partition: p, EventType: typ})
			}
		}
	}

	// Every supported partition, not just a sample.
	for p := 0; p < partition.MaxPartitions; p++ {
		got, ok := partition.ParseSubject(testPrefix, partition.Subject(testPrefix, p, partition.TypeTestEnd))
		if !ok || got.Scheme != partition.SchemePartitioned || got.Partition != p || got.EventType != partition.TypeTestEnd {
			t.Fatalf("partition %d: ParseSubject = %+v, %v", p, got, ok)
		}
	}
}

func TestParseSubjectRejects(t *testing.T) {
	subjects := []string{
		"",
		testPrefix,
		testPrefix + ".",
		testPrefix + "x.test.begin",
		// The prefix must be followed by a dot, however valid the rest looks.
		testPrefix + "xtest.begin",
		testPrefix + "-p07.test.begin",
		testPrefix + "xlive.stdout",
		"tests.events.v2.test.begin",
		"other.test.begin",
		"test.begin",
		testPrefix + ".dlq", // the dead-letter subject lives under the prefix
		testPrefix + ".p07.dlq",
		testPrefix + ".live.dlq",
		testPrefix + ".test",
		testPrefix + ".TEST.BEGIN",
		testPrefix + ".test.begin.extra",
		testPrefix + "..test.begin",
		testPrefix + ".p07",
		testPrefix + ".p07.",
		testPrefix + ".live",
		testPrefix + ".live.",
		testPrefix + ".p7.test.begin",
		testPrefix + ".p007.test.begin",
		testPrefix + ".p0100.test.begin",
		testPrefix + ".p1024.test.begin",
		testPrefix + ".p2000.test.begin",
		testPrefix + ".p9999999999999999999999.test.begin",
		testPrefix + ".P07.test.begin",
		testPrefix + ".p07x.test.begin",
		testPrefix + ".p-1.test.begin",
		testPrefix + ".p+7.test.begin",
		// ':' and '/' are the ASCII neighbours of the digits.
		testPrefix + ".p0:.test.begin",
		testPrefix + ".p1/.test.begin",
		testPrefix + ".p:1.test.begin",
		testPrefix + ".p/1.test.begin",
		testPrefix + ".p.test.begin",
		testPrefix + ".p0.test.begin",
		testPrefix + ".p07.live.stdout",
		testPrefix + ".p07.p08.test.begin",
		testPrefix + ".live.p07.test.begin",
		testPrefix + ".live.live.stdout",
		testPrefix + ".p07.test.begin.extra",
		testPrefix + ".p07.>",
		testPrefix + ".*.test.begin",
		testPrefix + ".test.begin.>",
		testPrefix + ".>",
	}
	for _, s := range subjects {
		if got, ok := partition.ParseSubject(testPrefix, s); ok {
			t.Errorf("ParseSubject(%q, %q) = %+v, want it rejected", testPrefix, s, got)
		}
	}
	if got, ok := partition.ParseSubject("", "test.begin"); ok {
		t.Errorf("ParseSubject with an empty prefix = %+v, want it rejected", got)
	}
	if got, ok := partition.ParseSubject(testPrefix+".p07", partition.Subject(testPrefix, 7, partition.TypeTestBegin)); !ok || got.Scheme != partition.SchemeLegacy {
		t.Errorf("a prefix may itself look like a partition: got %+v, %v", got, ok)
	}
}

func TestSchemeString(t *testing.T) {
	tests := map[partition.Scheme]string{
		partition.SchemeLegacy:      "legacy",
		partition.SchemePartitioned: "partitioned",
		partition.SchemeLive:        "live",
		partition.Scheme(9):         "unknown",
	}
	for s, want := range tests {
		if got := s.String(); got != want {
			t.Errorf("Scheme(%d).String() = %q, want %q", int(s), got, want)
		}
	}
}

// subjectMatches implements NATS subject matching: "*" matches exactly one
// token and ">" one or more trailing tokens.
func subjectMatches(filter, subject string) bool {
	f, s := strings.Split(filter, "."), strings.Split(subject, ".")
	for i, ft := range f {
		if ft == ">" {
			return i == len(f)-1 && len(s) > i
		}
		if i >= len(s) || ft != "*" && ft != s[i] {
			return false
		}
	}
	return len(f) == len(s)
}

func TestSubjectMatcherHelper(t *testing.T) {
	tests := []struct {
		filter, subject string
		want            bool
	}{
		{"a.b.c", "a.b.c", true},
		{"a.b.c", "a.b", false},
		{"a.b", "a.b.c", false},
		{"a.*.c", "a.x.c", true},
		{"a.*.c", "a.x.y.c", false},
		{"a.>", "a.b", true},
		{"a.>", "a.b.c.d", true},
		{"a.>", "a", false},
		{"a.>", "b.c", false},
		{">", "a.b", true},
	}
	for _, tt := range tests {
		if got := subjectMatches(tt.filter, tt.subject); got != tt.want {
			t.Errorf("subjectMatches(%q, %q) = %v, want %v", tt.filter, tt.subject, got, tt.want)
		}
	}
}

// The three schemes share one stream, so a filter built for one must never
// select the messages of another.
func TestSchemesDoNotCollide(t *testing.T) {
	types := partition.AllTypes()
	legacy := partition.LegacyFilterSubjects(testPrefix)
	streamSubject := testPrefix + ".>"

	for _, typ := range types {
		if !subjectMatches(streamSubject, partition.LiveSubject(testPrefix, typ)) ||
			!subjectMatches(streamSubject, partition.LegacySubject(testPrefix, typ)) {
			t.Errorf("stream subject %q does not capture all schemes for %s", streamSubject, typ)
		}
		for _, filter := range legacy {
			if subjectMatches(filter, partition.LiveSubject(testPrefix, typ)) {
				t.Errorf("legacy filter %q selects the live subject of %s", filter, typ)
			}
		}
	}

	for p := 0; p < partition.MaxPartitions; p++ {
		filter := partition.FilterSubject(testPrefix, p)
		for _, typ := range types {
			subject := partition.Subject(testPrefix, p, typ)
			if slices.Contains(legacy, subject) {
				t.Fatalf("partitioned subject %q equals a legacy subject", subject)
			}
			if !subjectMatches(filter, subject) {
				t.Fatalf("filter %q does not select %q", filter, subject)
			}
			if !subjectMatches(streamSubject, subject) {
				t.Fatalf("stream subject %q does not capture %q", streamSubject, subject)
			}
			for _, lf := range legacy {
				if subjectMatches(lf, subject) {
					t.Fatalf("legacy filter %q selects the partitioned subject %q", lf, subject)
				}
			}
			if subjectMatches(filter, partition.LiveSubject(testPrefix, typ)) || subjectMatches(filter, partition.LegacySubject(testPrefix, typ)) {
				t.Fatalf("filter %q selects a live or legacy subject of %s", filter, typ)
			}
		}
		if subjectMatches(filter, testPrefix+".dlq") {
			t.Fatalf("filter %q selects the dead-letter subject", filter)
		}
	}

	// A partition's filter selects that partition and no other.
	for _, p := range []int{0, 1, 7, 10, 63, 64, 99, 100, 1000, 1023} {
		filter := partition.FilterSubject(testPrefix, p)
		for q := 0; q < partition.MaxPartitions; q++ {
			if q == p {
				continue
			}
			for _, typ := range types {
				if subjectMatches(filter, partition.Subject(testPrefix, q, typ)) {
					t.Fatalf("filter of partition %d selects a subject of partition %d", p, q)
				}
			}
		}
	}
}

// Package-level sinks keep the compiler from discarding the calls measured below.
var (
	sinkString string
	sinkParsed partition.ParsedSubject
	sinkOK     bool
)

// The consumer parses a subject for every message, so parsing must not allocate.
func TestSubjectFunctionsAllocate(t *testing.T) {
	tests := []struct {
		name string
		max  float64
		fn   func()
	}{
		{"PartitionToken", 0, func() { sinkString = partition.PartitionToken(37) }},
		{"ParseSubject partitioned", 0, func() { sinkParsed, sinkOK = partition.ParseSubject(testPrefix, "tests.events.v1.p37.test.begin") }},
		{"ParseSubject live", 0, func() { sinkParsed, sinkOK = partition.ParseSubject(testPrefix, "tests.events.v1.live.stdout") }},
		{"ParseSubject legacy", 0, func() { sinkParsed, sinkOK = partition.ParseSubject(testPrefix, "tests.events.v1.test.begin") }},
		{"ParseSubject rejected", 0, func() { sinkParsed, sinkOK = partition.ParseSubject(testPrefix, "tests.events.v1.dlq") }},
		{"Subject", 1, func() { sinkString = partition.Subject(testPrefix, 37, partition.TypeTestBegin) }},
	}
	for _, tt := range tests {
		if got := testing.AllocsPerRun(50, tt.fn); got > tt.max {
			t.Errorf("%s allocates %.0f times, want at most %.0f", tt.name, got, tt.max)
		}
	}
}

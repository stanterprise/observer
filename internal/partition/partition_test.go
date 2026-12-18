package partition_test

import (
	"errors"
	"fmt"
	"hash/fnv"
	"math"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"github.com/stanterprise/observer/internal/partition"
)

// newRand returns a deterministic generator so every run sees the same data.
func newRand(seed uint64) *rand.Rand {
	return rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15))
}

func TestConstants(t *testing.T) {
	if partition.DefaultPartitions != 64 {
		t.Errorf("DefaultPartitions = %d, want 64", partition.DefaultPartitions)
	}
	if partition.MaxPartitions != 1024 {
		t.Errorf("MaxPartitions = %d, want 1024", partition.MaxPartitions)
	}
	for name, c := range map[string][2]string{
		"HeaderPartition":      {partition.HeaderPartition, "Obs-Partition"},
		"HeaderPartitions":     {partition.HeaderPartitions, "Obs-Partitions"},
		"HeaderMsgID":          {partition.HeaderMsgID, "Nats-Msg-Id"},
		"StreamMetaPartitions": {partition.StreamMetaPartitions, "observer.partitions"},
	} {
		if c[0] != c[1] {
			t.Errorf("%s = %q, want %q", name, c[0], c[1])
		}
	}
}

// The event type strings are the wire names shared with internal/publisher and
// every deployed consumer, so they are pinned literally.
func TestAllTypes(t *testing.T) {
	want := []string{
		"run.start", "run.end",
		"suite.begin", "suite.end",
		"test.begin", "test.end", "test.failure", "test.error",
		"step.begin", "step.end",
		"stdout", "stderr", "heartbeat",
	}
	got := partition.AllTypes()
	if !slices.Equal(got, want) {
		t.Fatalf("AllTypes() = %v, want %v", got, want)
	}

	got[0] = "mutated"
	if again := partition.AllTypes(); !slices.Equal(again, want) {
		t.Errorf("AllTypes() shares its backing array with callers: %v", again)
	}

	consts := []string{
		partition.TypeRunStart, partition.TypeRunEnd,
		partition.TypeSuiteBegin, partition.TypeSuiteEnd,
		partition.TypeTestBegin, partition.TypeTestEnd, partition.TypeTestFailure, partition.TypeTestError,
		partition.TypeStepBegin, partition.TypeStepEnd,
		partition.TypeStdout, partition.TypeStderr, partition.TypeHeartbeat,
	}
	if !slices.Equal(consts, want) {
		t.Errorf("Type* constants = %v, want %v", consts, want)
	}
}

func TestRouteOf(t *testing.T) {
	tests := []struct {
		eventType string
		want      partition.Route
	}{
		{partition.TypeRunStart, partition.RouteKeyed},
		{partition.TypeSuiteBegin, partition.RouteKeyed},
		{partition.TypeSuiteEnd, partition.RouteKeyed},
		{partition.TypeTestBegin, partition.RouteKeyed},
		{partition.TypeTestEnd, partition.RouteKeyed},
		{partition.TypeTestFailure, partition.RouteKeyed},
		{partition.TypeTestError, partition.RouteKeyed},
		{partition.TypeStepBegin, partition.RouteKeyed},
		{partition.TypeStepEnd, partition.RouteKeyed},
		{partition.TypeRunEnd, partition.RouteFanOut},
		{partition.TypeStdout, partition.RouteLive},
		{partition.TypeStderr, partition.RouteLive},
		{partition.TypeHeartbeat, partition.RouteLive},
	}
	covered := map[string]bool{}
	for _, tt := range tests {
		t.Run(tt.eventType, func(t *testing.T) {
			got, err := partition.RouteOf(tt.eventType)
			if err != nil {
				t.Fatalf("RouteOf(%q) error: %v", tt.eventType, err)
			}
			if got != tt.want {
				t.Errorf("RouteOf(%q) = %v, want %v", tt.eventType, got, tt.want)
			}
		})
		covered[tt.eventType] = true
	}
	for _, typ := range partition.AllTypes() {
		if !covered[typ] {
			t.Errorf("event type %q has no routing expectation", typ)
		}
	}

	for _, typ := range []string{"", "test", "TEST.BEGIN", "test.begin ", "dlq", "live.stdout", "run.start.x"} {
		t.Run("unknown/"+typ, func(t *testing.T) {
			_, err := partition.RouteOf(typ)
			if !errors.Is(err, partition.ErrUnknownEventType) {
				t.Errorf("RouteOf(%q) error = %v, want ErrUnknownEventType", typ, err)
			}
		})
	}
}

func TestRouteString(t *testing.T) {
	tests := map[partition.Route]string{
		partition.RouteKeyed:  "keyed",
		partition.RouteFanOut: "fanout",
		partition.RouteLive:   "live",
		partition.Route(42):   "unknown",
	}
	for r, want := range tests {
		if got := r.String(); got != want {
			t.Errorf("Route(%d).String() = %q, want %q", int(r), got, want)
		}
	}
}

func TestKeyString(t *testing.T) {
	tests := []struct {
		key  partition.Key
		want string
	}{
		{partition.Key{RunID: "run1", ID: "test1"}, "run1/test1"},
		{partition.Key{RunID: "run1"}, "run1"},
		{partition.Key{ID: "test1"}, "/test1"},
		{partition.Key{}, ""},
		{partition.Key{RunID: "a/b", ID: "c"}, "a/b/c"},
	}
	for _, tt := range tests {
		if got := tt.key.String(); got != tt.want {
			t.Errorf("%+v.String() = %q, want %q", tt.key, got, tt.want)
		}
	}
}

// Golden values come from an independent FNV-1a implementation. They pin the
// hash that every publisher and consumer must agree on: changing it reroutes
// in-flight tests to other partitions.
func TestIndexGolden(t *testing.T) {
	tests := []struct {
		key             string
		hash            uint32
		p10, p64, p1024 int
	}{
		{"", 0x811c9dc5, 1, 5, 453},
		{"a", 0xe40c292c, 0, 44, 300},
		{"foobar", 0xbf9cf968, 0, 40, 360},
		{"run1", 0x5c335521, 1, 33, 289},
		{"run1/foo", 0xcc0e783a, 6, 58, 58},
		{"run1/run1-foo", 0xbc3a868b, 9, 11, 651},
		{"run-1/test-1", 0x01406e8f, 3, 15, 655},
		{"r/t", 0x446ebb4e, 8, 14, 846},
		{"run-2024-01-01/tests/login.spec.ts:12", 0x11aa85ba, 6, 58, 442},
		{"7c9e6679-7425-40de-944b-e07fc1f90ae7", 0x0905f093, 1, 19, 147},
		{"7c9e6679-7425-40de-944b-e07fc1f90ae7/0f8fad5b-d9cb-469f-a165-70867728950e", 0xa65a5258, 6, 24, 600},
		{"héllo/wörld", 0x65401e9b, 5, 27, 667},
	}
	for _, tt := range tests {
		t.Run(tt.key, func(t *testing.T) {
			h := fnv.New32a()
			h.Write([]byte(tt.key))
			if got := h.Sum32(); got != tt.hash {
				t.Fatalf("golden table is wrong: hash/fnv(%q) = %#x, table has %#x", tt.key, got, tt.hash)
			}
			for n, want := range map[int]int{10: tt.p10, 64: tt.p64, 1024: tt.p1024} {
				if got := partition.Index(tt.key, n); got != want {
					t.Errorf("Index(%q, %d) = %d, want %d", tt.key, n, got, want)
				}
			}
		})
	}
}

func TestKeyPartitionGolden(t *testing.T) {
	tests := []struct {
		key  partition.Key
		want int
	}{
		{partition.Key{RunID: "run1", ID: "foo"}, 58},
		{partition.Key{RunID: "run1", ID: "run1-foo"}, 11},
		{partition.Key{RunID: "run1"}, 33}, // run.start: the run id alone
		{partition.Key{}, 5},               // empty ids hash the empty string
		{partition.Key{RunID: "run-1", ID: "test-1"}, 15},
	}
	for _, tt := range tests {
		if got := tt.key.Partition(64); got != tt.want {
			t.Errorf("%+v.Partition(64) = %d, want %d", tt.key, got, tt.want)
		}
	}
}

func randomString(rng *rand.Rand, maxLen int) string {
	b := make([]byte, rng.IntN(maxLen+1))
	for i := range b {
		b[i] = byte(rng.IntN(256))
	}
	return string(b)
}

func TestIndexMatchesStdlibFNV(t *testing.T) {
	rng := newRand(1)
	counts := []int{1, 2, 3, 7, 10, 16, 63, 64, 65, 100, 1000, 1024}
	for i := 0; i < 2000; i++ {
		key := randomString(rng, 40)
		h := fnv.New32a()
		h.Write([]byte(key))
		sum := h.Sum32()
		for _, n := range counts {
			want := int(sum % uint32(n))
			if got := partition.Index(key, n); got != want {
				t.Fatalf("Index(%q, %d) = %d, want %d", key, n, got, want)
			}
		}
	}
}

func TestKeyPartitionEqualsIndexOfString(t *testing.T) {
	rng := newRand(2)
	for i := 0; i < 2000; i++ {
		k := partition.Key{RunID: randomString(rng, 24), ID: randomString(rng, 24)}
		if i%7 == 0 {
			k.ID = ""
		}
		for _, n := range []int{1, 5, 64, 1024} {
			if got, want := k.Partition(n), partition.Index(k.String(), n); got != want {
				t.Fatalf("%q.Partition(%d) = %d, Index(String()) = %d", k, n, got, want)
			}
		}
	}
}

func TestPartitionIsStableAndInRange(t *testing.T) {
	rng := newRand(3)
	for i := 0; i < 1000; i++ {
		k := partition.Key{RunID: randomString(rng, 16), ID: randomString(rng, 16)}
		for _, n := range []int{1, 2, 64, 1024, math.MaxInt32, math.MaxInt} {
			first := k.Partition(n)
			if first < 0 || first >= n {
				t.Fatalf("%q.Partition(%d) = %d, out of range", k, n, first)
			}
			if again := k.Partition(n); again != first {
				t.Fatalf("%q.Partition(%d) not stable: %d then %d", k, n, first, again)
			}
		}
	}
}

func TestNonPositivePartitionCount(t *testing.T) {
	for _, n := range []int{0, -1, -64, math.MinInt} {
		if got := partition.Index("run1/test1", n); got != 0 {
			t.Errorf("Index(_, %d) = %d, want 0", n, got)
		}
		if got := (partition.Key{RunID: "run1", ID: "test1"}).Partition(n); got != 0 {
			t.Errorf("Key.Partition(%d) = %d, want 0", n, got)
		}
	}
	if got := partition.Index("run1/test1", 1); got != 0 {
		t.Errorf("Index(_, 1) = %d, want 0", got)
	}
}

func randomHex(rng *rand.Rand, n int) string {
	const digits = "0123456789abcdef"
	b := make([]byte, n)
	for i := range b {
		b[i] = digits[rng.IntN(len(digits))]
	}
	return string(b)
}

func randomUUID(rng *rand.Rand) string {
	h := randomHex(rng, 32)
	return h[:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
}

// FNV-1a mod 64 only looks at the low six bits of every byte, so check the id
// shapes real reporters produce rather than only uniform random bytes.
func TestDistributionOverDefaultPartitions(t *testing.T) {
	const (
		n    = partition.DefaultPartitions
		keys = 20000
	)
	mean := float64(keys) / n
	sigma := math.Sqrt(float64(keys) * (1.0 / n) * (1 - 1.0/n))
	lo, hi := int(mean-5*sigma), int(mean+5*sigma)

	rng := newRand(4)
	runs := make([]string, 20)
	for i := range runs {
		runs[i] = randomUUID(rng)
	}
	shapes := []struct {
		name string
		key  func(i int) partition.Key
	}{
		{"uuid test ids", func(int) partition.Key {
			return partition.Key{RunID: runs[rng.IntN(len(runs))], ID: randomUUID(rng)}
		}},
		{"hex test ids", func(int) partition.Key {
			return partition.Key{RunID: runs[rng.IntN(len(runs))], ID: randomHex(rng, 20)}
		}},
		{"sequential ids", func(i int) partition.Key {
			return partition.Key{RunID: "run-1", ID: fmt.Sprintf("test-%d", i)}
		}},
		{"sequential run ids", func(i int) partition.Key {
			return partition.Key{RunID: fmt.Sprintf("run-%d", i), ID: "test-1"}
		}},
		{"path-like ids", func(i int) partition.Key {
			return partition.Key{RunID: "run-2024-01-01", ID: fmt.Sprintf("tests/suite%03d/file%03d.spec.ts:%d", i%50, i%100, i)}
		}},
		{"run id only", func(int) partition.Key {
			return partition.Key{RunID: randomUUID(rng)}
		}},
	}
	for _, shape := range shapes {
		t.Run(shape.name, func(t *testing.T) {
			var buckets [n]int
			for i := 0; i < keys; i++ {
				buckets[shape.key(i).Partition(n)]++
			}
			minC, maxC := slices.Min(buckets[:]), slices.Max(buckets[:])
			t.Logf("min=%d max=%d (mean %.1f, accepted [%d, %d])", minC, maxC, mean, lo, hi)
			if minC < lo || maxC > hi {
				t.Errorf("uneven distribution: min=%d max=%d, accepted [%d, %d]", minC, maxC, lo, hi)
			}
		})
	}
}

// referenceExtractTestID is the original private helper of components/processor/internal/consumer.
func referenceExtractTestID(testCaseRunID, runID string) string {
	if runID != "" {
		prefix := runID + "-"
		if strings.HasPrefix(testCaseRunID, prefix) {
			return strings.TrimPrefix(testCaseRunID, prefix)
		}
	}
	return testCaseRunID
}

func TestExtractTestID(t *testing.T) {
	tests := []struct {
		name, testCaseRunID, runID, want string
	}{
		{"strips run id prefix", "run-123-test-abc", "run-123", "test-abc"},
		{"no prefix is returned as is", "test-abc", "run-123", "test-abc"},
		{"empty run id is returned as is", "run-123-test-abc", "", "run-123-test-abc"},
		{"run id without dash is not a prefix", "run-1234-test", "run-123", "run-1234-test"},
		{"equal to run id", "run1", "run1", "run1"},
		{"prefix and dash only", "run1-", "run1", ""},
		{"strips only the first prefix", "run1-run1-foo", "run1", "run1-foo"},
		{"both empty", "", "", ""},
		{"empty test case id", "", "run1", ""},
		{"dash inside the id", "run1-a-b-c", "run1", "a-b-c"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := partition.ExtractTestID(tt.testCaseRunID, tt.runID); got != tt.want {
				t.Errorf("ExtractTestID(%q, %q) = %q, want %q", tt.testCaseRunID, tt.runID, got, tt.want)
			}
			if got := referenceExtractTestID(tt.testCaseRunID, tt.runID); got != tt.want {
				t.Errorf("test expectation disagrees with the original helper: %q", got)
			}
		})
	}
}

func TestExtractTestIDMatchesOriginal(t *testing.T) {
	rng := newRand(5)
	alphabet := []string{"a", "b", "-", "run", "run1", "run1-", "x", "é"}
	pick := func() string {
		var sb strings.Builder
		for i, n := 0, rng.IntN(5); i < n; i++ {
			sb.WriteString(alphabet[rng.IntN(len(alphabet))])
		}
		return sb.String()
	}
	for i := 0; i < 20000; i++ {
		runID, testCaseRunID := pick(), pick()
		if i%2 == 0 { // make prefixed inputs common
			testCaseRunID = runID + "-" + testCaseRunID
		}
		if got, want := partition.ExtractTestID(testCaseRunID, runID), referenceExtractTestID(testCaseRunID, runID); got != want {
			t.Fatalf("ExtractTestID(%q, %q) = %q, original gives %q", testCaseRunID, runID, got, want)
		}
	}
}

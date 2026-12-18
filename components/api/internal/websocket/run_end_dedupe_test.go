package websocket

import (
	"encoding/json"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeClock is a manually advanced clock that is safe for concurrent use.
type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func newFakeClock() *fakeClock {
	return &fakeClock{now: time.Date(2025, time.January, 1, 12, 0, 0, 0, time.UTC)}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

func execKey(i int) runEndKey {
	return runEndKey{runID: "run-1", executionID: "exec-" + strconv.Itoa(i)}
}

func TestRunEndDeduper_FirstClaimWinsDuplicatesLose(t *testing.T) {
	d := newRunEndDeduper(time.Minute, 10, newFakeClock().Now)
	key := runEndKey{runID: "run-1", executionID: "exec-1"}

	if !d.claim(key) {
		t.Fatal("first claim must win")
	}
	for i := 0; i < 63; i++ {
		if d.claim(key) {
			t.Fatalf("duplicate claim %d must lose", i)
		}
	}
	if got := d.size(); got != 1 {
		t.Errorf("size = %d, want 1", got)
	}
}

func TestRunEndDeduper_DistinctKeysAreIndependent(t *testing.T) {
	d := newRunEndDeduper(time.Minute, 10, newFakeClock().Now)

	keys := []runEndKey{
		{runID: "run-1", executionID: "exec-1"},
		{runID: "run-1", executionID: "exec-2"},
		{runID: "run-2", executionID: "exec-1"},
		{runID: "run-1", executionID: ""},
		{runID: "run-2", executionID: ""},
	}
	for _, key := range keys {
		if !d.claim(key) {
			t.Errorf("claim(%+v) must win the first time", key)
		}
	}
	for _, key := range keys {
		if d.claim(key) {
			t.Errorf("claim(%+v) must lose the second time", key)
		}
	}
	if got := d.size(); got != len(keys) {
		t.Errorf("size = %d, want %d", got, len(keys))
	}
}

func TestRunEndDeduper_TTLExpiry(t *testing.T) {
	const ttl = 10 * time.Minute
	clock := newFakeClock()
	d := newRunEndDeduper(ttl, 100, clock.Now)
	key := runEndKey{runID: "run-1", executionID: "exec-1"}

	if !d.claim(key) {
		t.Fatal("first claim must win")
	}

	clock.Advance(ttl - time.Nanosecond)
	if d.claim(key) {
		t.Fatal("a claim just before the TTL elapsed must still be a duplicate")
	}

	clock.Advance(time.Nanosecond) // exactly ttl after the first claim
	if !d.claim(key) {
		t.Fatal("a run.end seen after the TTL expired must not be dropped")
	}
	if got := d.size(); got != 1 {
		t.Errorf("size = %d after re-claim, want 1", got)
	}

	// The re-claim opens a new window.
	clock.Advance(ttl - time.Nanosecond)
	if d.claim(key) {
		t.Fatal("a claim within the new window must be a duplicate")
	}
	clock.Advance(time.Nanosecond)
	if !d.claim(key) {
		t.Fatal("a claim after the new window expired must win")
	}
}

// Duplicates must not extend the window: the set stays bounded in time even
// when markers of an execution keep arriving.
func TestRunEndDeduper_DuplicatesDoNotRefreshTTL(t *testing.T) {
	const ttl = 10 * time.Minute
	clock := newFakeClock()
	d := newRunEndDeduper(ttl, 100, clock.Now)
	key := runEndKey{runID: "run-1", executionID: "exec-1"}

	if !d.claim(key) {
		t.Fatal("first claim must win")
	}
	for i := 0; i < 9; i++ {
		clock.Advance(time.Minute)
		if d.claim(key) {
			t.Fatalf("duplicate at +%dm must lose", i+1)
		}
	}
	clock.Advance(time.Minute) // +10m after the first claim, +1m after the last duplicate
	if !d.claim(key) {
		t.Fatal("window must be measured from the first claim, not from the last duplicate")
	}
}

func TestRunEndDeduper_TTLEvictionFreesMemory(t *testing.T) {
	const ttl = time.Minute
	clock := newFakeClock()
	d := newRunEndDeduper(ttl, 1000, clock.Now)

	for i := 0; i < 500; i++ {
		d.claim(execKey(i))
	}
	if got := d.size(); got != 500 {
		t.Fatalf("size = %d, want 500", got)
	}

	clock.Advance(ttl)
	if !d.claim(execKey(10_000)) {
		t.Fatal("claim of a new key must win")
	}
	if got := d.size(); got != 1 {
		t.Errorf("size = %d after every old entry expired, want 1", got)
	}
}

// Entries expire in claim order: a later claim keeps its own window while the
// older ones drop out.
func TestRunEndDeduper_TTLEvictsOnlyExpiredEntries(t *testing.T) {
	const ttl = 10 * time.Minute
	clock := newFakeClock()
	d := newRunEndDeduper(ttl, 100, clock.Now)

	d.claim(execKey(1))
	clock.Advance(6 * time.Minute)
	d.claim(execKey(2))
	clock.Advance(6 * time.Minute) // exec-1 is 12m old, exec-2 is 6m old

	if !d.claim(execKey(1)) {
		t.Error("exec-1 expired and must win again")
	}
	if d.claim(execKey(2)) {
		t.Error("exec-2 is still within its TTL and must be a duplicate")
	}
}

func TestRunEndDeduper_CapacityEvictsOldestFirst(t *testing.T) {
	clock := newFakeClock()
	d := newRunEndDeduper(time.Hour, 3, clock.Now)

	assertSize := func(want int) {
		t.Helper()
		if got := d.size(); got != want {
			t.Fatalf("size = %d, want %d", got, want)
		}
	}
	mustWin := func(i int) {
		t.Helper()
		if !d.claim(execKey(i)) {
			t.Fatalf("claim(exec-%d) must win", i)
		}
	}
	mustLose := func(i int) {
		t.Helper()
		if d.claim(execKey(i)) {
			t.Fatalf("claim(exec-%d) must be a duplicate", i)
		}
	}

	for i := 1; i <= 3; i++ {
		mustWin(i)
		clock.Advance(time.Second)
	}
	assertSize(3)

	mustWin(4) // evicts exec-1, the oldest
	assertSize(3)

	// Touch the surviving entries with the oldest one last. Eviction is
	// oldest-claimed-first, not least-recently-seen, so this must not save it.
	mustLose(3)
	mustLose(4)
	mustLose(2)
	assertSize(3)

	mustWin(5) // evicts exec-2
	assertSize(3)
	mustLose(3)
	mustLose(4)
	mustLose(5)

	mustWin(2) // exec-2 was evicted, so it counts as unseen again (evicts exec-3)
	assertSize(3)
	mustWin(1) // exec-1 was evicted long ago (evicts exec-4)
	assertSize(3)
}

func TestRunEndDeduper_CapacityNeverExceeded(t *testing.T) {
	const maxEntries = 50
	d := newRunEndDeduper(time.Hour, maxEntries, newFakeClock().Now)

	for i := 0; i < 10*maxEntries; i++ {
		d.claim(execKey(i))
		if got := d.size(); got > maxEntries {
			t.Fatalf("size = %d after %d claims, exceeds cap %d", got, i+1, maxEntries)
		}
	}
	if got := d.size(); got != maxEntries {
		t.Errorf("size = %d, want %d", got, maxEntries)
	}
	if got := len(d.entries); got != maxEntries {
		t.Errorf("index holds %d keys, want %d (list and map must stay in step)", got, maxEntries)
	}
}

func TestRunEndDeduper_ExpiredEntriesAreEvictedBeforeCapacityApplies(t *testing.T) {
	const ttl = time.Minute
	clock := newFakeClock()
	d := newRunEndDeduper(ttl, 3, clock.Now)

	for i := 1; i <= 3; i++ {
		d.claim(execKey(i))
	}
	clock.Advance(ttl)
	d.claim(execKey(4))
	if got := d.size(); got != 1 {
		t.Errorf("size = %d, want 1: expired entries must be dropped, not counted against the cap", got)
	}
}

func TestRunEndDeduper_Release(t *testing.T) {
	d := newRunEndDeduper(time.Hour, 10, newFakeClock().Now)
	key := execKey(1)

	d.release(key) // unknown key is a no-op
	if got := d.size(); got != 0 {
		t.Fatalf("size = %d after releasing an unknown key, want 0", got)
	}

	if !d.claim(key) {
		t.Fatal("first claim must win")
	}
	if d.claim(key) {
		t.Fatal("second claim must lose")
	}
	d.release(key)
	if got := d.size(); got != 0 {
		t.Fatalf("size = %d after release, want 0", got)
	}
	if got := len(d.entries); got != 0 {
		t.Fatalf("index holds %d keys after release, want 0", got)
	}
	if !d.claim(key) {
		t.Fatal("a released key must be claimable again")
	}
}

func TestRunEndDeduper_ReleaseKeepsOtherEntriesAndOrder(t *testing.T) {
	d := newRunEndDeduper(time.Hour, 3, newFakeClock().Now)
	for i := 1; i <= 3; i++ {
		d.claim(execKey(i))
	}

	d.release(execKey(2)) // middle element
	if got := d.size(); got != 2 {
		t.Fatalf("size = %d, want 2", got)
	}
	if d.claim(execKey(1)) || d.claim(execKey(3)) {
		t.Fatal("the other entries must survive a release")
	}

	d.claim(execKey(4))
	d.claim(execKey(5)) // evicts exec-1, the oldest remaining
	if d.claim(execKey(3)) {
		t.Error("exec-3 must still be present")
	}
	if !d.claim(execKey(1)) {
		t.Error("exec-1 must have been evicted as the oldest")
	}
}

func TestRunEndDeduper_Defaults(t *testing.T) {
	d := newRunEndDeduper(0, 0, nil)
	if d.ttl != runEndDedupeTTL {
		t.Errorf("ttl = %v, want %v", d.ttl, runEndDedupeTTL)
	}
	if d.maxEntries != runEndDedupeMaxEntries {
		t.Errorf("maxEntries = %d, want %d", d.maxEntries, runEndDedupeMaxEntries)
	}
	if d.now == nil {
		t.Fatal("clock must default to time.Now")
	}

	d = newRunEndDeduper(-time.Second, -1, nil)
	if d.ttl != runEndDedupeTTL || d.maxEntries != runEndDedupeMaxEntries {
		t.Errorf("negative values must select the defaults, got ttl=%v max=%d", d.ttl, d.maxEntries)
	}

	if !d.claim(execKey(1)) || d.claim(execKey(1)) {
		t.Error("deduper with the default clock must still dedupe")
	}
}

func TestNewHub_HasBoundedRunEndDeduper(t *testing.T) {
	h := NewHub(nil)
	if h.runEnds == nil {
		t.Fatal("NewHub must create the run.end deduper")
	}
	if h.runEnds.ttl != 10*time.Minute {
		t.Errorf("ttl = %v, want 10m", h.runEnds.ttl)
	}
	if h.runEnds.maxEntries != 10000 {
		t.Errorf("maxEntries = %d, want 10000", h.runEnds.maxEntries)
	}
}

// Many callers racing on the same keys: exactly one of them wins each key.
func TestRunEndDeduper_ConcurrentClaimsHaveExactlyOneWinnerPerKey(t *testing.T) {
	const (
		goroutines = 32
		keys       = 200
	)
	d := newRunEndDeduper(time.Hour, goroutines*keys, nil)

	var winners [keys]atomic.Int32
	var wg sync.WaitGroup
	start := make(chan struct{})
	for g := 0; g < goroutines; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			for k := 0; k < keys; k++ {
				if d.claim(execKey(k)) {
					winners[k].Add(1)
				}
			}
		}()
	}
	close(start)
	wg.Wait()

	for k := range winners {
		if got := winners[k].Load(); got != 1 {
			t.Errorf("key %d had %d winners, want exactly 1", k, got)
		}
	}
	if got := d.size(); got != keys {
		t.Errorf("size = %d, want %d", got, keys)
	}
}

// Claims, releases, size reads and clock movement racing with each other must
// keep the list and the index consistent and the set within its cap.
func TestRunEndDeduper_ConcurrentMixedOperationsStayConsistent(t *testing.T) {
	const (
		maxEntries = 64
		goroutines = 16
		iterations = 2000
	)
	clock := newFakeClock()
	d := newRunEndDeduper(time.Second, maxEntries, clock.Now)

	var wg sync.WaitGroup
	for g := 0; g < goroutines; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < iterations; i++ {
				key := execKey((g*iterations + i) % 300)
				switch i % 5 {
				case 0, 1, 2:
					d.claim(key)
				case 3:
					d.release(key)
				default:
					if got := d.size(); got > maxEntries {
						t.Errorf("size = %d exceeds cap %d", got, maxEntries)
						return
					}
					clock.Advance(50 * time.Millisecond)
				}
			}
		}(g)
	}
	wg.Wait()

	d.mu.Lock()
	defer d.mu.Unlock()
	if d.order.Len() != len(d.entries) {
		t.Errorf("list holds %d entries but index holds %d", d.order.Len(), len(d.entries))
	}
	if d.order.Len() > maxEntries {
		t.Errorf("size = %d exceeds cap %d", d.order.Len(), maxEntries)
	}
	for key, elem := range d.entries {
		if elem.Value.(*runEndEntry).key != key {
			t.Errorf("index entry %+v points at %+v", key, elem.Value.(*runEndEntry).key)
		}
	}
}

func TestRunEndKeyFromData(t *testing.T) {
	tests := []struct {
		name    string
		data    string
		wantKey runEndKey
		wantOK  bool
	}{
		{
			name:    "snake_case run and execution",
			data:    `{"run_id":"run-1","execution_id":"exec-1"}`,
			wantKey: runEndKey{runID: "run-1", executionID: "exec-1"},
			wantOK:  true,
		},
		{
			name:    "camelCase run and execution",
			data:    `{"runId":"run-1","executionId":"exec-1"}`,
			wantKey: runEndKey{runID: "run-1", executionID: "exec-1"},
			wantOK:  true,
		},
		{
			name:    "snake_case wins over camelCase",
			data:    `{"run_id":"run-a","runId":"run-b","execution_id":"exec-a","executionId":"exec-b"}`,
			wantKey: runEndKey{runID: "run-a", executionID: "exec-a"},
			wantOK:  true,
		},
		{
			name:    "execution id omitted",
			data:    `{"run_id":"run-1"}`,
			wantKey: runEndKey{runID: "run-1"},
			wantOK:  true,
		},
		{
			name:    "execution id empty string",
			data:    `{"run_id":"run-1","execution_id":""}`,
			wantKey: runEndKey{runID: "run-1"},
			wantOK:  true,
		},
		{
			name:    "other fields are ignored",
			data:    `{"run_id":"run-1","execution_id":"exec-1","status":"passed","end_time":"2025-01-01T00:00:00Z","metadata":{"a":1},"stats":[1,2,3]}`,
			wantKey: runEndKey{runID: "run-1", executionID: "exec-1"},
			wantOK:  true,
		},
		{name: "empty run id", data: `{"run_id":"","execution_id":"exec-1"}`},
		{name: "missing run id", data: `{"execution_id":"exec-1"}`},
		{name: "empty object", data: `{}`},
		{name: "null", data: `null`},
		{name: "empty payload", data: ``},
		{name: "array", data: `[1,2]`},
		{name: "number", data: `5`},
		{name: "string", data: `"run-1"`},
		{name: "truncated json", data: `{"run_id":"run-1"`},
		{name: "wrong run id type", data: `{"run_id":42}`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotKey, gotOK := runEndKeyFromData(json.RawMessage(tt.data))
			if gotOK != tt.wantOK {
				t.Fatalf("runEndKeyFromData(%s) ok = %v, want %v", tt.data, gotOK, tt.wantOK)
			}
			if tt.wantOK && gotKey != tt.wantKey {
				t.Errorf("runEndKeyFromData(%s) = %+v, want %+v", tt.data, gotKey, tt.wantKey)
			}
		})
	}
}

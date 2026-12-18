package websocket

import (
	"container/list"
	"encoding/json"
	"sync"
	"time"
)

const (
	// runEndDedupeTTL is how long a forwarded run.end suppresses the other
	// markers of the same execution. The markers of one execution are published
	// back to back, so this only has to outlast consumer lag and redelivery.
	runEndDedupeTTL = 10 * time.Minute

	// runEndDedupeMaxEntries hard-caps the seen-set. The oldest entries are
	// evicted first.
	runEndDedupeMaxEntries = 10000
)

// runEndKey identifies one execution of a run. An empty executionID means the
// source did not report one, so the run alone identifies the execution.
type runEndKey struct {
	runID       string
	executionID string
}

type runEndEntry struct {
	key       runEndKey
	claimedAt time.Time
}

// runEndDeduper remembers which executions already had a run.end forwarded to
// WebSocket clients. Ingestion publishes one run.end marker to every partition,
// so the relay sees many identical run.end events per execution and must
// forward only the first.
//
// The set is bounded in time (ttl) and in size (maxEntries). Expired entries
// are evicted by the callers as they go, so it owns no goroutine and needs no
// shutdown. It is safe for concurrent use.
type runEndDeduper struct {
	mu         sync.Mutex
	ttl        time.Duration
	maxEntries int
	now        func() time.Time

	// order holds *runEndEntry values oldest first, so claimedAt never
	// decreases from front to back.
	order   list.List
	entries map[runEndKey]*list.Element
}

// newRunEndDeduper creates a deduper. Non-positive ttl and maxEntries and a nil
// now select the defaults.
func newRunEndDeduper(ttl time.Duration, maxEntries int, now func() time.Time) *runEndDeduper {
	if ttl <= 0 {
		ttl = runEndDedupeTTL
	}
	if maxEntries <= 0 {
		maxEntries = runEndDedupeMaxEntries
	}
	if now == nil {
		now = time.Now
	}
	return &runEndDeduper{
		ttl:        ttl,
		maxEntries: maxEntries,
		now:        now,
		entries:    make(map[runEndKey]*list.Element),
	}
}

// claim reports whether key has not been claimed within the TTL and records it
// if so. Of any number of concurrent callers with the same key exactly one gets
// true. A key claimed longer ago than the TTL counts as unseen.
func (d *runEndDeduper) claim(key runEndKey) bool {
	d.mu.Lock()
	defer d.mu.Unlock()

	now := d.now()
	d.evictExpired(now)
	if _, seen := d.entries[key]; seen {
		return false
	}

	d.entries[key] = d.order.PushBack(&runEndEntry{key: key, claimedAt: now})
	for d.order.Len() > d.maxEntries {
		d.remove(d.order.Front())
	}
	return true
}

// release forgets key so that the next marker of that execution counts as the
// first again. It undoes a claim whose run.end could not be forwarded.
func (d *runEndDeduper) release(key runEndKey) {
	d.mu.Lock()
	defer d.mu.Unlock()

	if e, ok := d.entries[key]; ok {
		d.remove(e)
	}
}

// size returns the number of remembered executions.
func (d *runEndDeduper) size() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.order.Len()
}

// evictExpired drops every entry claimed at least ttl ago. The caller holds mu.
func (d *runEndDeduper) evictExpired(now time.Time) {
	for e := d.order.Front(); e != nil; e = d.order.Front() {
		if now.Sub(e.Value.(*runEndEntry).claimedAt) < d.ttl {
			return
		}
		d.remove(e)
	}
}

// remove deletes one entry from the list and the index. The caller holds mu.
func (d *runEndDeduper) remove(e *list.Element) {
	delete(d.entries, d.order.Remove(e).(*runEndEntry).key)
}

// runEndIDs holds the identifiers a run.end is deduplicated by. The publisher
// emits snake_case names; camelCase is accepted like everywhere else in the
// relay.
type runEndIDs struct {
	RunID            string `json:"run_id"`
	RunIDCamel       string `json:"runId"`
	ExecutionID      string `json:"execution_id"`
	ExecutionIDCamel string `json:"executionId"`
}

// runEndKeyFromData extracts the dedupe key from a run.end payload. It reports
// false when the payload has no run id, in which case the event must not be
// deduplicated.
func runEndKeyFromData(data json.RawMessage) (runEndKey, bool) {
	var ids runEndIDs
	if err := json.Unmarshal(data, &ids); err != nil {
		return runEndKey{}, false
	}

	key := runEndKey{runID: ids.RunID, executionID: ids.ExecutionID}
	if key.runID == "" {
		key.runID = ids.RunIDCamel
	}
	if key.executionID == "" {
		key.executionID = ids.ExecutionIDCamel
	}
	return key, key.runID != ""
}

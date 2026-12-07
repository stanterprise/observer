package mongodb

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	m "github.com/stanterprise/observer/internal/models"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/bsontype"
	"go.mongodb.org/mongo-driver/bson/primitive"
	"go.mongodb.org/mongo-driver/mongo/options"
)

// These tests need a real MongoDB; see requireMongoURI.

func liveKey(test string) LiveStepKey {
	return LiveStepKey{RunID: "run-1", ExecutionID: "exec-1", TestID: test}
}

func waitUntil(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// testClock is a settable clock for the repository's now hook.
type testClock struct {
	mu  sync.Mutex
	now time.Time
}

func newTestClock(at time.Time) *testClock { return &testClock{now: at} }

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *testClock) Set(at time.Time) {
	c.mu.Lock()
	c.now = at
	c.mu.Unlock()
}

// ttlOf returns the stored ttl_at of a step, requiring the BSON date type the
// TTL index needs (a TTL index silently ignores any other type).
func ttlOf(t *testing.T, env *liveStepEnv, key LiveStepKey, stepID string) time.Time {
	t.Helper()
	doc, ok := env.storedDocs(t, key)[stepID]
	if !ok {
		t.Fatalf("no stored document for step %q", stepID)
	}
	value, ok := doc["ttl_at"].(primitive.DateTime)
	if !ok {
		t.Fatalf("ttl_at of %q is %T, want a BSON date", stepID, doc["ttl_at"])
	}
	return value.Time().UTC()
}

func beginStep(id, parent, title string) *m.StepDocument {
	return &m.StepDocument{ID: id, ParentStepID: parent, Title: title, Status: "RUNNING"}
}

func seedSteps(t *testing.T, repo *MongoRepository, key LiveStepKey, count int) {
	t.Helper()
	ctx := context.Background()
	for i := 0; i < count; i++ {
		id := fmt.Sprintf("s%d", i)
		if err := repo.UpsertLiveStepBegin(ctx, key, beginStep(id, "", id), uint64(100+i)); err != nil {
			t.Fatalf("seed begin: %v", err)
		}
	}
}

// ----------------------------------------------------------------------------
// Equivalence with the legacy buffer
// ----------------------------------------------------------------------------

// TestLiveStepsFlushMatchesLegacy is the core proof: for randomised workloads,
// the per-step buffer fed with shuffled, duplicated and concurrent deliveries
// flushes to the same JSON the legacy read-modify-write buffer produces for the
// same events delivered in order (apart from the createdAt/updatedAt stamps).
func TestLiveStepsFlushMatchesLegacy(t *testing.T) {
	env := newLiveStepEnv(t, Options{})
	coverage := newJSONCoverage()

	for seed := int64(1); seed <= 36; seed++ {
		seed := seed
		t.Run(fmt.Sprintf("seed-%02d", seed), func(t *testing.T) {
			rng := rand.New(rand.NewSource(seed))
			wo := workloadOptions{steps: 1 + rng.Intn(180), maxDepth: 1 + rng.Intn(14), prefix: "p", rich: seed%6 != 0}
			if seed%7 == 0 {
				wo.maxDepth = 40
			}
			events := genWorkload(rng, wo)
			key := LiveStepKey{RunID: "run-eq", ExecutionID: "exec-eq", TestID: fmt.Sprintf("test-%d", seed), AttemptIndex: int32(seed % 3)}

			startLegacyBuffer(t, env.repo, key)
			applyLegacyEvents(t, env.repo, key, events)
			want := stepsJSON(t, legacyFlush(t, env.repo, key))
			// Guard against a vacuous comparison: every step of the workload
			// is in the legacy result, and the interesting fields show up.
			if got, steps := strings.Count(want, `"id":"`), specCount(events); got != steps {
				t.Fatalf("the legacy flush holds %d steps, the workload has %d", got, steps)
			}
			coverage.observe(want)

			delivery := withDuplicates(rng, shuffled(rng, events), 30)
			deliverLive(t, env.repo, key, delivery, 1+rng.Intn(8))
			if got, want := env.countDocs(t, key), specCount(events); got != want {
				t.Fatalf("stored %d step documents for %d distinct steps", got, want)
			}

			got := stepsJSON(t, loadAll(t, env.repo, key))
			requireSameJSON(t, "shuffled+duplicated delivery vs legacy", want, got)

			// A late replay of the whole stream (a consumer restart redelivering
			// everything) must not change the flushed result either.
			deliverLive(t, env.repo, key, shuffled(rng, events), 4)
			requireSameJSON(t, "after full replay", want, stepsJSON(t, loadAll(t, env.repo, key)))

			if err := env.repo.DeleteLiveSteps(context.Background(), key); err != nil {
				t.Fatalf("DeleteLiveSteps: %v", err)
			}
		})
	}
	coverage.require(t)
}

// TestLiveStepsCutoverOverlayMatchesLegacy covers tests that are in flight while
// the processor is upgraded: the prefix of the stream was buffered by the legacy
// code, the suffix by the per-step code, and the flush must still equal the
// all-legacy result.
func TestLiveStepsCutoverOverlayMatchesLegacy(t *testing.T) {
	env := newLiveStepEnv(t, Options{})
	coverage := newJSONCoverage()
	interiorSplits := 0

	for seed := int64(1); seed <= 24; seed++ {
		seed := seed
		t.Run(fmt.Sprintf("seed-%02d", seed), func(t *testing.T) {
			rng := rand.New(rand.NewSource(1000 + seed))
			events := genWorkload(rng, workloadOptions{steps: 1 + rng.Intn(120), maxDepth: 1 + rng.Intn(10), prefix: "c", rich: seed%4 != 0})
			key := LiveStepKey{RunID: "run-cut", ExecutionID: "exec-cut", TestID: fmt.Sprintf("test-%d", seed), AttemptIndex: int32(seed % 2)}

			startLegacyBuffer(t, env.repo, key)
			applyLegacyEvents(t, env.repo, key, events)
			want := stepsJSON(t, legacyFlush(t, env.repo, key))
			if got, steps := strings.Count(want, `"id":"`), specCount(events); got != steps {
				t.Fatalf("the legacy flush holds %d steps, the workload has %d", got, steps)
			}
			coverage.observe(want)

			split := rng.Intn(len(events) + 1)
			if split > 0 && split < len(events) {
				interiorSplits++
			}
			startLegacyBuffer(t, env.repo, key)
			applyLegacyEvents(t, env.repo, key, events[:split])
			// No event is delivered to both implementations, but the per-step
			// suffix itself arrives shuffled and with redeliveries.
			deliverLive(t, env.repo, key, withDuplicates(rng, shuffled(rng, events[split:]), 25), 1+rng.Intn(6))

			got := stepsJSON(t, loadAll(t, env.repo, key))
			requireSameJSON(t, fmt.Sprintf("cutover at event %d of %d", split, len(events)), want, got)

			if err := env.repo.DeleteLiveSteps(context.Background(), key); err != nil {
				t.Fatalf("DeleteLiveSteps: %v", err)
			}
			if steps, found, release, err := env.repo.LoadLiveSteps(context.Background(), key); err != nil || found || len(steps) != 0 {
				t.Fatalf("after delete: steps=%d found=%v err=%v, want nothing (both buffers deleted)", len(steps), found, err)
			} else {
				release()
			}
		})
	}
	coverage.require(t)
	if interiorSplits < 12 {
		t.Fatalf("only %d of 24 workloads were split between the two buffers", interiorSplits)
	}
}

func TestLiveStepsLegacyOverlay(t *testing.T) {
	ctx := context.Background()

	t.Run("per-step documents win and attach to legacy nodes", func(t *testing.T) {
		env := newLiveStepEnv(t, Options{})
		key := liveKey("overlay")

		startLegacyBuffer(t, env.repo, key)
		legacyStart := time.Date(2025, 3, 1, 12, 0, 1, 0, time.UTC)
		for _, step := range []*m.StepDocument{
			{ID: "A", Title: "legacy A", Status: "RUNNING", StartTime: &legacyStart},
			{ID: "B", ParentStepID: "A", Title: "legacy B", Status: "RUNNING", Metadata: map[string]interface{}{"from": "legacy", "shared": "legacy"}},
		} {
			if err := env.repo.UpsertStepBegin(ctx, key.RunID, key.ExecutionID, step, key.TestID, key.AttemptIndex); err != nil {
				t.Fatalf("legacy begin: %v", err)
			}
		}

		duration := int64(7)
		mustNil := func(err error) {
			t.Helper()
			if err != nil {
				t.Fatal(err)
			}
		}
		mustNil(env.repo.UpsertLiveStepEnd(ctx, key, LiveStepEnd{StepID: "B", Status: "passed", Duration: &duration, Metadata: map[string]interface{}{"shared": "per-step", "new": "x"}}, 20))
		mustNil(env.repo.UpsertLiveStepBegin(ctx, key, beginStep("C", "A", "per-step C"), 21))
		mustNil(env.repo.UpsertLiveStepBegin(ctx, key, beginStep("D", "B", "per-step D"), 22))
		mustNil(env.repo.UpsertLiveStepEnd(ctx, key, LiveStepEnd{StepID: "C", Status: "failed", Error: "boom"}, 23))

		steps := loadAll(t, env.repo, key)
		if got := stepIDs(steps); !reflect.DeepEqual(got, []string{"A"}) {
			t.Fatalf("roots = %v, want [A]", got)
		}
		a := steps[0]
		if got := stepIDs(a.Steps); !reflect.DeepEqual(got, []string{"B", "C"}) {
			t.Fatalf("A children = %v, want legacy B first then per-step C", got)
		}
		b, c := a.Steps[0], a.Steps[1]
		if b.Title != "legacy B" || b.Status != "passed" || b.Duration == nil || *b.Duration != 7 {
			t.Fatalf("B = %+v, want legacy title kept and per-step status/duration winning", b)
		}
		if want := map[string]interface{}{"from": "legacy", "shared": "per-step", "new": "x"}; !reflect.DeepEqual(b.Metadata, want) {
			t.Fatalf("B metadata = %v, want %v", b.Metadata, want)
		}
		if got := stepIDs(b.Steps); !reflect.DeepEqual(got, []string{"D"}) {
			t.Fatalf("B children = %v, want [D]", got)
		}
		if c.Status != "failed" || c.Error != "boom" || c.Title != "per-step C" {
			t.Fatalf("C = %+v", c)
		}
		if a.Title != "legacy A" || a.StartTime == nil || !a.StartTime.Equal(legacyStart) {
			t.Fatalf("A must come from the legacy buffer untouched: %+v", a)
		}

		// One delete clears both buffers.
		mustNil(env.repo.DeleteLiveSteps(ctx, key))
		if n, err := env.repo.collection.CountDocuments(ctx, bson.D{}); err != nil || n != 0 {
			t.Fatalf("legacy documents left = %d, err = %v", n, err)
		}
		if env.countDocs(t, key) != 0 {
			t.Fatal("per-step documents left after delete")
		}
	})

	t.Run("legacy only buffer is flushed as is", func(t *testing.T) {
		env := newLiveStepEnv(t, Options{})
		key := liveKey("legacy-only")
		startLegacyBuffer(t, env.repo, key)
		if err := env.repo.UpsertStepBegin(ctx, key.RunID, key.ExecutionID, beginStep("only", "", "only"), key.TestID, key.AttemptIndex); err != nil {
			t.Fatal(err)
		}
		steps := loadAll(t, env.repo, key)
		if got := stepIDs(steps); !reflect.DeepEqual(got, []string{"only"}) {
			t.Fatalf("steps = %v", got)
		}
	})

	t.Run("a legacy buffer without steps is still found", func(t *testing.T) {
		// The legacy buffer exists for every test whose test.begin was
		// processed, including tests without any step: found must be true so
		// the caller persists an empty step list, like the legacy flush did.
		env := newLiveStepEnv(t, Options{})
		key := liveKey("legacy-empty")
		startLegacyBuffer(t, env.repo, key)
		steps := loadAll(t, env.repo, key)
		if steps == nil || len(steps) != 0 {
			t.Fatalf("steps = %#v, want an empty non-nil slice", steps)
		}
		if got := stepsJSON(t, steps); got != "[]" {
			t.Fatalf("empty flush JSON = %s, want []", got)
		}
	})

	t.Run("a legacy buffer of another attempt is ignored", func(t *testing.T) {
		env := newLiveStepEnv(t, Options{})
		key := liveKey("legacy-attempt")
		stale := key
		stale.AttemptIndex = 1
		startLegacyBuffer(t, env.repo, stale)
		if err := env.repo.UpsertStepBegin(ctx, stale.RunID, stale.ExecutionID, beginStep("old", "", "old"), stale.TestID, stale.AttemptIndex); err != nil {
			t.Fatal(err)
		}

		steps, found, release, err := env.repo.LoadLiveSteps(ctx, key)
		defer release()
		if err != nil || found || len(steps) != 0 {
			t.Fatalf("attempt 0 must not see the attempt 1 legacy buffer: steps=%d found=%v err=%v", len(steps), found, err)
		}
	})
}

// ----------------------------------------------------------------------------
// Idempotency and ordering
// ----------------------------------------------------------------------------

func TestLiveStepsRedeliveryIsANoOp(t *testing.T) {
	env := newLiveStepEnv(t, Options{})
	clock := newTestClock(time.Date(2025, 3, 1, 12, 0, 0, 0, time.UTC))
	env.repo.now = clock.Now
	ctx := context.Background()
	key := liveKey("redelivery")

	rng := rand.New(rand.NewSource(99))
	events := genWorkload(rng, workloadOptions{steps: 120, maxDepth: 8, prefix: "r", rich: true})
	deliverLive(t, env.repo, key, events, 1)
	first := env.storedDocs(t, key)
	firstJSON := stepsJSON(t, loadAll(t, env.repo, key))

	// With an unchanged clock, replaying every event leaves every document
	// as it was.
	deliverLive(t, env.repo, key, shuffled(rng, withDuplicates(rng, events, 50)), 6)
	if second := env.storedDocs(t, key); !reflect.DeepEqual(first, second) {
		t.Fatal("replaying the stream changed the stored documents")
	}
	requireSameJSON(t, "after replay", firstJSON, stepsJSON(t, loadAll(t, env.repo, key)))

	// And Mongo itself reports the replayed upsert as matched but not modified.
	now := clock.Now()
	update := buildLiveStepBeginUpdate(key.BufferKey(), events[0].spec.begin, int64(events[0].ordinal), now, now.Add(env.repo.opts.StepBufferTTL))
	result, err := env.repo.steps.UpdateOne(ctx, update.filter, update.update, options.Update().SetUpsert(true))
	if err != nil {
		t.Fatal(err)
	}
	if result.MatchedCount != 1 || result.ModifiedCount != 0 || result.UpsertedCount != 0 {
		t.Fatalf("redelivered begin: matched=%d modified=%d upserted=%d, want 1/0/0", result.MatchedCount, result.ModifiedCount, result.UpsertedCount)
	}

	// With a moving clock only the bookkeeping fields (updatedAt, ttl_at) move.
	clock.Set(now.Add(3 * time.Minute))
	deliverLive(t, env.repo, key, events, 4)
	third := env.storedDocs(t, key)
	for sid, doc := range third {
		before := first[sid]
		for _, bookkeeping := range []string{"ua", "ttl_at"} {
			if reflect.DeepEqual(doc[bookkeeping], before[bookkeeping]) {
				t.Fatalf("step %s: %s should advance on redelivery", sid, bookkeeping)
			}
			delete(doc, bookkeeping)
			delete(before, bookkeeping)
		}
		if !reflect.DeepEqual(doc, before) {
			t.Fatalf("step %s changed beyond bookkeeping: before=%v after=%v", sid, before, doc)
		}
	}
	requireSameJSON(t, "after moving-clock replay", firstJSON, stepsJSON(t, loadAll(t, env.repo, key)))
}

func TestLiveStepsEndBeforeBeginYieldsTheSameDocuments(t *testing.T) {
	env := newLiveStepEnv(t, Options{})
	env.repo.now = newTestClock(time.Date(2025, 3, 1, 12, 0, 0, 0, time.UTC)).Now

	rng := rand.New(rand.NewSource(5))
	events := genWorkload(rng, workloadOptions{steps: 150, maxDepth: 9, prefix: "e", rich: true})
	var begins, ends []liveEvent
	for _, ev := range events {
		if ev.isBegin {
			begins = append(begins, ev)
		} else {
			ends = append(ends, ev)
		}
	}

	inOrder := liveKey("begin-first")
	reversed := liveKey("end-first")
	deliverLive(t, env.repo, inOrder, append(append([]liveEvent(nil), begins...), ends...), 1)
	deliverLive(t, env.repo, reversed, append(shuffled(rng, ends), shuffled(rng, begins)...), 1)

	strip := func(docs map[string]bson.M) map[string]bson.M {
		for _, doc := range docs {
			delete(doc, "_id")
			delete(doc, "b")
		}
		return docs
	}
	want, got := strip(env.storedDocs(t, inOrder)), strip(env.storedDocs(t, reversed))
	if len(want) != len(got) {
		t.Fatalf("document counts differ: %d vs %d", len(want), len(got))
	}
	for sid, doc := range want {
		if !reflect.DeepEqual(doc, got[sid]) {
			t.Fatalf("step %s: begin-first doc %v != end-first doc %v", sid, doc, got[sid])
		}
	}

	// The flush output differs only by the test id that is part of every step.
	a := stepsJSON(t, loadAll(t, env.repo, inOrder))
	b := strings.ReplaceAll(stepsJSON(t, loadAll(t, env.repo, reversed)), reversed.TestID, inOrder.TestID)
	requireSameJSON(t, "end-first vs begin-first flush", a, b)
}

func TestLiveStepsSiblingsFollowBeginOrdinal(t *testing.T) {
	env := newLiveStepEnv(t, Options{})
	ctx := context.Background()
	key := liveKey("ordinals")

	// Delivered in the reverse of the begin order.
	order := []struct {
		id      string
		parent  string
		ordinal uint64
	}{{"c3", "root", 40}, {"c2", "root", 30}, {"c1", "root", 20}, {"root", "", 10}}
	for _, step := range order {
		if err := env.repo.UpsertLiveStepBegin(ctx, key, beginStep(step.id, step.parent, step.id), step.ordinal); err != nil {
			t.Fatal(err)
		}
	}
	// A late end carries a larger ordinal and must not reorder anything.
	if err := env.repo.UpsertLiveStepEnd(ctx, key, LiveStepEnd{StepID: "c1", Status: "passed"}, 90); err != nil {
		t.Fatal(err)
	}

	steps := loadAll(t, env.repo, key)
	if got := stepIDs(steps); !reflect.DeepEqual(got, []string{"root"}) {
		t.Fatalf("roots = %v", got)
	}
	if got := stepIDs(steps[0].Steps); !reflect.DeepEqual(got, []string{"c1", "c2", "c3"}) {
		t.Fatalf("children = %v, want begin order [c1 c2 c3]", got)
	}
}

func TestLiveStepsMissingParentBecomesRoot(t *testing.T) {
	env := newLiveStepEnv(t, Options{})
	ctx := context.Background()
	key := liveKey("orphans")

	for i, step := range []*m.StepDocument{
		beginStep("orphan", "never-begun", "orphan"),
		beginStep("grandchild", "orphan", "grandchild"),
		beginStep("early", "late", "early"), // its parent begins after it
		beginStep("late", "", "late"),
		beginStep("self", "self", "self"),
	} {
		if err := env.repo.UpsertLiveStepBegin(ctx, key, step, uint64(10+i)); err != nil {
			t.Fatal(err)
		}
	}

	steps := loadAll(t, env.repo, key)
	if got := stepIDs(steps); !reflect.DeepEqual(got, []string{"orphan", "early", "late", "self"}) {
		t.Fatalf("roots = %v, want every step with an unknown parent promoted to a root, in begin order", got)
	}
	if steps[0].ParentStepID != "never-begun" {
		t.Fatalf("a promoted root keeps its declared parent id, got %q", steps[0].ParentStepID)
	}
	if got := stepIDs(steps[0].Steps); !reflect.DeepEqual(got, []string{"grandchild"}) {
		t.Fatalf("orphan children = %v", got)
	}
}

func TestLiveStepsEndOnlyStepIsKept(t *testing.T) {
	env := newLiveStepEnv(t, Options{})
	ctx := context.Background()
	key := liveKey("end-only")
	duration := int64(42)

	if err := env.repo.UpsertLiveStepBegin(ctx, key, beginStep("root", "", "root"), 10); err != nil {
		t.Fatal(err)
	}
	// The begin of "lost" never arrives; its end still carries the parent hint.
	if err := env.repo.UpsertLiveStepEnd(ctx, key, LiveStepEnd{StepID: "lost", ParentStepID: "root", Status: "failed", Duration: &duration}, 11); err != nil {
		t.Fatal(err)
	}

	steps := loadAll(t, env.repo, key)
	if len(steps) != 1 || len(steps[0].Steps) != 1 {
		t.Fatalf("tree = %s, want root with the end-only step as its child", stepsJSON(t, steps))
	}
	lost := steps[0].Steps[0]
	if lost.ID != "lost" || lost.Status != "failed" || lost.Duration == nil || *lost.Duration != 42 {
		t.Fatalf("end-only step = %+v", lost)
	}
}

func TestLiveStepsBeginIsAuthoritativeForTheParent(t *testing.T) {
	env := newLiveStepEnv(t, Options{})
	ctx := context.Background()
	key := liveKey("parent-hint")

	// end first with a hint, then the begin that names the real parent.
	if err := env.repo.UpsertLiveStepEnd(ctx, key, LiveStepEnd{StepID: "child", ParentStepID: "hinted"}, 30); err != nil {
		t.Fatal(err)
	}
	if err := env.repo.UpsertLiveStepBegin(ctx, key, beginStep("child", "real", "child"), 20); err != nil {
		t.Fatal(err)
	}
	// begin first, then an end whose hint disagrees: the hint is ignored.
	if err := env.repo.UpsertLiveStepBegin(ctx, key, beginStep("other", "real", "other"), 21); err != nil {
		t.Fatal(err)
	}
	if err := env.repo.UpsertLiveStepEnd(ctx, key, LiveStepEnd{StepID: "other", ParentStepID: "hinted"}, 31); err != nil {
		t.Fatal(err)
	}

	docs := env.storedDocs(t, key)
	for _, sid := range []string{"child", "other"} {
		if got := docs[sid]["p"]; got != "real" {
			t.Fatalf("step %s parent = %v, want real", sid, got)
		}
	}
	if got := docs["child"]["o"]; got != int64(20) {
		t.Fatalf("child ordinal = %v (%T), want the smaller begin ordinal 20", got, got)
	}
}

func TestLiveStepsDocumentShape(t *testing.T) {
	env := newLiveStepEnv(t, Options{})
	clock := newTestClock(time.Date(2025, 3, 1, 12, 0, 0, 0, time.UTC))
	env.repo.now = clock.Now
	ctx := context.Background()
	key := LiveStepKey{RunID: "run-1", ExecutionID: "exec-1", TestID: "shape", AttemptIndex: 2}

	if err := env.repo.UpsertLiveStepBegin(ctx, key, beginStep("s1", "p1", "title"), 77); err != nil {
		t.Fatal(err)
	}
	var raw bson.Raw
	if err := env.repo.steps.FindOne(ctx, bson.D{{Key: "b", Value: key.BufferKey()}}).Decode(&raw); err != nil {
		t.Fatal(err)
	}

	if want := "run-1:execution:exec-1:shape:a2#s1"; raw.Lookup("_id").StringValue() != want {
		t.Fatalf("_id = %v, want %s", raw.Lookup("_id"), want)
	}
	if want := "run-1:execution:exec-1:shape:a2"; raw.Lookup("b").StringValue() != want {
		t.Fatalf("b = %v, want %s", raw.Lookup("b"), want)
	}
	if raw.Lookup("sid").StringValue() != "s1" || raw.Lookup("p").StringValue() != "p1" {
		t.Fatalf("sid/p wrong: %v", raw)
	}
	if raw.Lookup("o").Type != bsontype.Int64 || raw.Lookup("o").Int64() != 77 {
		t.Fatalf("o = %v, want int64 77", raw.Lookup("o"))
	}
	for _, field := range []string{"ca", "ua", "ttl_at"} {
		if raw.Lookup(field).Type != bsontype.DateTime {
			t.Fatalf("%s = %v, want a BSON date", field, raw.Lookup(field))
		}
	}
	if !raw.Lookup("bs").Boolean() {
		t.Fatal("bs must be true after a begin")
	}
	if _, err := raw.LookupErr("es"); err == nil {
		t.Fatal("es must not exist before an end")
	}
	if want := clock.Now().Add(15 * time.Minute); !ttlOf(t, env, key, "s1").Equal(want) {
		t.Fatalf("ttl_at = %v, want now + default 15m = %v", ttlOf(t, env, key, "s1"), want)
	}

	// The documents are served by the {b:1,o:1} index.
	explain := env.repo.steps.Database().RunCommand(ctx, bson.D{{Key: "explain", Value: bson.D{
		{Key: "find", Value: env.repo.steps.Name()},
		{Key: "filter", Value: bson.D{{Key: "b", Value: key.BufferKey()}}},
		{Key: "sort", Value: bson.D{{Key: "o", Value: 1}}},
	}}})
	var plan bson.M
	if err := explain.Decode(&plan); err != nil {
		t.Fatal(err)
	}
	planText := fmt.Sprint(plan["queryPlanner"])
	if !strings.Contains(planText, "IXSCAN") || strings.Contains(planText, "SORT") || strings.Contains(planText, "COLLSCAN") {
		t.Fatalf("flush query must be an index scan that needs no in-memory sort: %s", planText)
	}
}

func TestLiveStepsUpsertDoesNotModifyItsInput(t *testing.T) {
	env := newLiveStepEnv(t, Options{})
	ctx := context.Background()
	key := liveKey("immutable")

	start := time.Date(2025, 3, 1, 12, 0, 0, 0, time.UTC)
	duration := int64(3)
	step := &m.StepDocument{
		ID: "s", ParentStepID: "p", Title: "t", StartTime: &start, Duration: &duration,
		Metadata: map[string]interface{}{"k": "v"}, Tags: []string{"x"}, Errors: []string{"e"},
		Attachments: []map[string]interface{}{{"name": "n"}},
	}
	snapshot := cloneBegin(step)

	if err := env.repo.UpsertLiveStepBegin(ctx, key, step, 1); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(step, snapshot) {
		t.Fatalf("UpsertLiveStepBegin modified its input:\n got %+v\nwant %+v", step, snapshot)
	}
}

func TestLiveStepsMetadataKeysAreNotRestricted(t *testing.T) {
	// The legacy buffer stored metadata as BSON field names, which cannot hold
	// every key; the {k,v} list stores keys as values and round-trips them all.
	env := newLiveStepEnv(t, Options{})
	ctx := context.Background()
	key := liveKey("odd-keys")

	metadata := map[string]interface{}{
		"a.b":                         "dotted",
		"$set":                        "dollar prefixed",
		"x$y":                         "dollar inside",
		"":                            "empty key",
		"unicode-ключ":                "value",
		strings.Repeat("long", 200):   "long key",
		"nested":                      map[string]interface{}{"in.ner": []interface{}{map[string]interface{}{"k": int32(1)}}},
		"list-of-documents-in-an-arr": []interface{}{map[string]interface{}{"a": "b"}},
	}
	if err := env.repo.UpsertLiveStepBegin(ctx, key, &m.StepDocument{ID: "s", Metadata: metadata}, 1); err != nil {
		t.Fatal(err)
	}

	steps := loadAll(t, env.repo, key)
	if len(steps) != 1 {
		t.Fatalf("steps = %d", len(steps))
	}
	if !reflect.DeepEqual(steps[0].Metadata, normalizeBSONValue(metadata)) {
		t.Fatalf("metadata did not round trip:\n got %#v\nwant %#v", steps[0].Metadata, metadata)
	}
}

func TestLiveStepsAttemptsAreIsolated(t *testing.T) {
	env := newLiveStepEnv(t, Options{})
	ctx := context.Background()

	first, second := liveKey("attempts"), liveKey("attempts")
	second.AttemptIndex = 1
	if err := env.repo.UpsertLiveStepBegin(ctx, first, beginStep("a", "", "attempt 0"), 1); err != nil {
		t.Fatal(err)
	}
	if err := env.repo.UpsertLiveStepBegin(ctx, second, beginStep("a", "", "attempt 1"), 2); err != nil {
		t.Fatal(err)
	}

	if got := loadAll(t, env.repo, first); len(got) != 1 || got[0].Title != "attempt 0" || got[0].RetryIndex != 0 {
		t.Fatalf("attempt 0 = %+v", got)
	}
	if got := loadAll(t, env.repo, second); len(got) != 1 || got[0].Title != "attempt 1" || got[0].RetryIndex != 1 {
		t.Fatalf("attempt 1 = %+v", got)
	}

	// Flushing and deleting attempt 1 leaves attempt 0 alone.
	if err := env.repo.DeleteLiveSteps(ctx, second); err != nil {
		t.Fatal(err)
	}
	if env.countDocs(t, first) != 1 || env.countDocs(t, second) != 0 {
		t.Fatalf("delete of attempt 1 touched attempt 0: %d/%d", env.countDocs(t, first), env.countDocs(t, second))
	}
}

func TestLiveStepsNothingBuffered(t *testing.T) {
	env := newLiveStepEnv(t, Options{})
	steps, found, release, err := env.repo.LoadLiveSteps(context.Background(), liveKey("unknown"))
	if release == nil {
		t.Fatal("release must never be nil")
	}
	release()
	if err != nil || found || len(steps) != 0 {
		t.Fatalf("LoadLiveSteps(unknown) = %d steps, found=%v, err=%v; want nothing and found=false", len(steps), found, err)
	}
}

func TestLiveStepsHotPathIsQuiet(t *testing.T) {
	env := newLiveStepEnv(t, Options{})
	ctx := context.Background()
	key := liveKey("quiet")

	for i := 0; i < 200; i++ {
		id := fmt.Sprintf("s%d", i)
		if err := env.repo.UpsertLiveStepBegin(ctx, key, beginStep(id, "", id), uint64(2*i+1)); err != nil {
			t.Fatal(err)
		}
		if err := env.repo.UpsertLiveStepEnd(ctx, key, LiveStepEnd{StepID: id, Status: "passed"}, uint64(2*i+2)); err != nil {
			t.Fatal(err)
		}
		if err := env.repo.RefreshLiveStepsTTL(ctx, key); err != nil {
			t.Fatal(err)
		}
	}
	if logged := env.logs.String(); logged != "" {
		t.Fatalf("per-step hot path must not log, got:\n%s", logged)
	}

	steps := loadAll(t, env.repo, key)
	if len(steps) != 200 {
		t.Fatalf("steps = %d", len(steps))
	}
	if strings.Contains(env.logs.String(), "level=INFO") {
		t.Fatalf("a small flush logs at Debug only, got:\n%s", env.logs.String())
	}
}

// ----------------------------------------------------------------------------
// Scale
// ----------------------------------------------------------------------------

// assertTreeMatchesBulkWorkload checks a flushed tree against a non-rich
// workload: every step appears exactly once under its declared parent, and
// siblings are in begin-ordinal order.
func assertTreeMatchesBulkWorkload(t *testing.T, roots []*m.StepDocument, events []liveEvent) (steps, maxDepth int) {
	t.Helper()
	beginOrdinal := map[string]uint64{}
	declaredParent := map[string]string{}
	for _, ev := range events {
		if ev.isBegin {
			beginOrdinal[ev.spec.id] = ev.ordinal
			declaredParent[ev.spec.id] = ev.spec.begin.ParentStepID
		}
	}

	seen := make(map[string]struct{}, len(beginOrdinal))
	type frame struct {
		step   *m.StepDocument
		parent string
		depth  int
	}
	stack := make([]frame, 0, len(roots))
	for i := len(roots) - 1; i >= 0; i-- {
		stack = append(stack, frame{roots[i], "", 1})
	}
	var lastRoot uint64
	for _, root := range roots {
		if o := beginOrdinal[root.ID]; o < lastRoot {
			t.Fatalf("roots are not in begin order at %s", root.ID)
		} else {
			lastRoot = o
		}
	}
	for len(stack) > 0 {
		f := stack[len(stack)-1]
		stack = stack[:len(stack)-1]

		if _, dup := seen[f.step.ID]; dup {
			t.Fatalf("step %s appears twice in the tree", f.step.ID)
		}
		seen[f.step.ID] = struct{}{}
		if declaredParent[f.step.ID] != f.parent {
			t.Fatalf("step %s sits under %q, declared parent is %q", f.step.ID, f.parent, declaredParent[f.step.ID])
		}
		if f.depth > maxDepth {
			maxDepth = f.depth
		}
		var last uint64
		for _, child := range f.step.Steps {
			if o := beginOrdinal[child.ID]; o < last {
				t.Fatalf("children of %s are not in begin order at %s", f.step.ID, child.ID)
			} else {
				last = o
			}
		}
		for i := len(f.step.Steps) - 1; i >= 0; i-- {
			stack = append(stack, frame{f.step.Steps[i], f.step.ID, f.depth + 1})
		}
	}
	if len(seen) != len(beginOrdinal) {
		t.Fatalf("tree holds %d steps, workload has %d", len(seen), len(beginOrdinal))
	}
	return len(seen), maxDepth
}

func TestLiveStepsDeepNesting(t *testing.T) {
	// The legacy buffer nests the whole step tree in one BSON document, which
	// MongoDB limits to 100 levels (it failed at depth ~90). Per-step documents
	// have no such limit.
	env := newLiveStepEnv(t, Options{})

	for _, depth := range []int{121, 1000} {
		depth := depth
		t.Run(fmt.Sprintf("depth-%d", depth), func(t *testing.T) {
			key := liveKey(fmt.Sprintf("deep-%d", depth))
			events := make([]liveEvent, 0, 2*depth)
			for i := 0; i < depth; i++ {
				parent := ""
				if i > 0 {
					parent = fmt.Sprintf("n%d", i-1)
				}
				id := fmt.Sprintf("n%d", i)
				spec := &liveStepSpec{id: id, begin: beginStep(id, parent, id), end: &LiveStepEnd{StepID: id, Status: "passed"}}
				events = append(events, liveEvent{spec: spec, isBegin: true, ordinal: uint64(1 + i)})
			}
			// Ends close the chain from the inside out.
			for i := depth - 1; i >= 0; i-- {
				events = append(events, liveEvent{spec: events[i].spec, isBegin: false, ordinal: uint64(depth + (depth - i))})
			}

			rng := rand.New(rand.NewSource(int64(depth)))
			deliverLive(t, env.repo, key, shuffled(rng, events), 8)

			steps := loadAll(t, env.repo, key)
			count, maxDepth := assertTreeMatchesBulkWorkload(t, steps, events)
			if count != depth || maxDepth != depth {
				t.Fatalf("flushed %d steps with depth %d, want %d and %d", count, maxDepth, depth, depth)
			}
			// The persisted JSON is nested as deep as the chain.
			if raw := stepsJSON(t, steps); strings.Count(raw, `"steps":[`) != depth-1 {
				t.Fatalf("JSON nests %d levels, want %d", strings.Count(raw, `"steps":[`)+1, depth)
			}
		})
	}
}

// TestLiveSteps20kSteps flushes a 20,000-step, depth-30 test. A test that big
// cannot be buffered by the legacy design: its single document would pass the
// 16 MB limit and every event would rewrite it.
func TestLiveSteps20kSteps(t *testing.T) {
	t.Run("minimal steps", func(t *testing.T) { run20kStepScenario(t, 0, 0) })
	// About 1.2 KB per step: the flushed JSON is well above the 16 MiB BSON
	// document limit that capped the legacy buffer.
	t.Run("payload above the legacy 16 MiB limit", func(t *testing.T) { run20kStepScenario(t, 800, 16<<20) })
}

// fattenWorkload gives every step of the workload about payloadBytes of
// description, metadata and end error, to size a test's flushed JSON.
func fattenWorkload(events []liveEvent, payloadBytes int) {
	const valueLen = 64
	seen := make(map[*liveStepSpec]struct{})
	for _, ev := range events {
		spec := ev.spec
		if _, done := seen[spec]; done {
			continue
		}
		seen[spec] = struct{}{}

		spec.begin.Description = strings.Repeat("d", payloadBytes/4)
		metadata := make(map[string]interface{})
		for i := 0; i < payloadBytes*5/8/valueLen; i++ {
			metadata[fmt.Sprintf("key-%02d", i)] = strings.Repeat("v", valueLen)
		}
		spec.begin.Metadata = metadata
		if spec.end != nil {
			spec.end.Error = strings.Repeat("e", payloadBytes/4)
		}
	}
}

func run20kStepScenario(t *testing.T, payloadBytes, minJSONBytes int) {
	t.Helper()
	env := newLiveStepEnv(t, Options{})
	ctx := context.Background()
	key := liveKey("twenty-thousand")

	rng := rand.New(rand.NewSource(20000))
	events := genWorkload(rng, workloadOptions{steps: 20000, maxDepth: 30, prefix: "k", rich: false})
	if payloadBytes > 0 {
		fattenWorkload(events, payloadBytes)
	}

	started := time.Now()
	deliverLive(t, env.repo, key, shuffled(rng, events), 8)
	writeTime := time.Since(started)
	if env.countDocs(t, key) != 20000 {
		t.Fatalf("stored %d documents, want 20000", env.countDocs(t, key))
	}

	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	loadStarted := time.Now()
	steps, found, release, err := env.repo.LoadLiveSteps(ctx, key)
	loadTime := time.Since(loadStarted)
	runtime.ReadMemStats(&after)
	defer release()
	if err != nil || !found {
		t.Fatalf("LoadLiveSteps: found=%v err=%v", found, err)
	}
	if got := env.repo.HeavyFlushActive(); got != 1 {
		t.Fatalf("a 20,000-step flush must hold a heavy-flush slot, active = %d", got)
	}
	retained := after.HeapAlloc
	if after.HeapAlloc < before.HeapAlloc {
		retained = before.HeapAlloc
	}

	marshalStarted := time.Now()
	raw, err := m.StepFromDocuments(steps)
	marshalTime := time.Since(marshalStarted)
	if err != nil {
		t.Fatal(err)
	}

	count, maxDepth := assertTreeMatchesBulkWorkload(t, steps, events)
	t.Logf("20,000 steps (%d B payload/step, %d events, depth %d): %d writers upserted in %v (%.0f events/s); LoadLiveSteps %v "+
		"(allocated %.1f MB, heap in use after %.1f MB); StepFromDocuments %v -> %.1f MB JSON",
		payloadBytes, len(events), maxDepth, 8, writeTime.Round(time.Millisecond), float64(len(events))/writeTime.Seconds(),
		loadTime.Round(time.Millisecond), float64(after.TotalAlloc-before.TotalAlloc)/(1<<20), float64(retained)/(1<<20),
		marshalTime.Round(time.Millisecond), float64(len(*raw))/(1<<20))
	if count != 20000 {
		t.Fatalf("flushed %d steps", count)
	}
	if len(*raw) < minJSONBytes {
		t.Fatalf("the flushed JSON is %d bytes, the scenario needs at least %d", len(*raw), minJSONBytes)
	}
	if loadTime > 30*time.Second {
		t.Fatalf("flushing 20,000 steps took %v", loadTime)
	}

	release()
	if got := env.repo.HeavyFlushActive(); got != 0 {
		t.Fatalf("release must free the slot, active = %d", got)
	}
	if err := env.repo.DeleteLiveSteps(ctx, key); err != nil {
		t.Fatal(err)
	}
	if env.countDocs(t, key) != 0 {
		t.Fatal("documents left after delete")
	}
}

func TestLiveStepsThroughput(t *testing.T) {
	// The workload that took the legacy buffer ~1.7k events/s: 32 concurrent
	// tests with 2,000 steps each, events of one test arriving in order.
	const (
		tests = 32
		steps = 2000
	)
	env := newLiveStepEnv(t, Options{})

	workloads := make([][]liveEvent, tests)
	keys := make([]LiveStepKey, tests)
	total := 0
	for i := range workloads {
		rng := rand.New(rand.NewSource(int64(7000 + i)))
		workloads[i] = genWorkload(rng, workloadOptions{steps: steps, maxDepth: 12, prefix: "t", rich: false})
		keys[i] = liveKey(fmt.Sprintf("throughput-%02d", i))
		total += len(workloads[i])
	}

	var (
		wg      sync.WaitGroup
		started = time.Now()
	)
	for i := range workloads {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for _, ev := range workloads[i] {
				if err := applyLiveEvent(context.Background(), env.repo, keys[i], ev); err != nil {
					t.Errorf("test %d: %v", i, err)
					return
				}
			}
		}(i)
	}
	wg.Wait()
	elapsed := time.Since(started)
	t.Logf("%d tests x %d steps: %d events by %d concurrent writers in %v = %.0f events/s (mean %.2f ms/event per writer)",
		tests, steps, total, tests, elapsed.Round(time.Millisecond), float64(total)/elapsed.Seconds(),
		elapsed.Seconds()*1000/float64(len(workloads[0])))
	if t.Failed() {
		return
	}

	// Flush every test (2,000 steps is below the heavy-flush threshold, so
	// these flushes do not touch the gate).
	var slowest, sum time.Duration
	for i, key := range keys {
		runtime.GC()
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		flushStarted := time.Now()
		tree, found, release, err := env.repo.LoadLiveSteps(context.Background(), key)
		took := time.Since(flushStarted)
		runtime.ReadMemStats(&after)
		if err != nil || !found {
			t.Fatalf("flush %d: found=%v err=%v", i, found, err)
		}
		if env.repo.HeavyFlushActive() != 0 {
			t.Fatalf("a %d-step flush must bypass the heavy-flush gate", steps)
		}
		release()

		marshalStarted := time.Now()
		raw, err := m.StepFromDocuments(tree)
		marshal := time.Since(marshalStarted)
		if err != nil {
			t.Fatal(err)
		}
		if count, _ := assertTreeMatchesBulkWorkload(t, tree, workloads[i]); count != steps {
			t.Fatalf("test %d flushed %d steps, want %d", i, count, steps)
		}
		sum += took
		if took > slowest {
			slowest = took
		}
		if i == 0 {
			t.Logf("2,000-step flush: LoadLiveSteps %v (allocated %.1f MB), StepFromDocuments %v -> %.2f MB JSON",
				took.Round(time.Millisecond), float64(after.TotalAlloc-before.TotalAlloc)/(1<<20), marshal.Round(time.Millisecond), float64(len(*raw))/(1<<20))
		}
	}
	t.Logf("2,000-step flushes: mean %v, slowest %v", (sum / tests).Round(time.Millisecond), slowest.Round(time.Millisecond))
}

// ----------------------------------------------------------------------------
// Concurrency
// ----------------------------------------------------------------------------

func TestLiveStepsConcurrentWritersOnTheSameTest(t *testing.T) {
	env := newLiveStepEnv(t, Options{})
	ctx := context.Background()
	key := liveKey("same-test")

	rng := rand.New(rand.NewSource(11))
	events := genWorkload(rng, workloadOptions{steps: 500, maxDepth: 12, prefix: "w", rich: true})

	deliverLive(t, env.repo, key, events, 1)
	want := stepsJSON(t, loadAll(t, env.repo, key))
	if err := env.repo.DeleteLiveSteps(ctx, key); err != nil {
		t.Fatal(err)
	}

	deliverLive(t, env.repo, key, withDuplicates(rng, shuffled(rng, events), 40), 16)
	requireSameJSON(t, "16 concurrent writers vs 1", want, stepsJSON(t, loadAll(t, env.repo, key)))
}

func TestLiveStepsConcurrentWritersOnDifferentTests(t *testing.T) {
	env := newLiveStepEnv(t, Options{})

	const tests = 8
	keys := make([]LiveStepKey, tests)
	type taggedEvent struct {
		key   LiveStepKey
		event liveEvent
	}
	var stream []taggedEvent
	rng := rand.New(rand.NewSource(12))
	for i := 0; i < tests; i++ {
		keys[i] = liveKey(fmt.Sprintf("multi-%d", i))
		for _, ev := range genWorkload(rng, workloadOptions{steps: 250, maxDepth: 10, prefix: fmt.Sprintf("t%d-", i), rich: true}) {
			stream = append(stream, taggedEvent{keys[i], ev})
		}
	}
	rng.Shuffle(len(stream), func(i, j int) { stream[i], stream[j] = stream[j], stream[i] })

	var wg sync.WaitGroup
	const writers = 16
	chunk := (len(stream) + writers - 1) / writers
	for w := 0; w < writers; w++ {
		lo, hi := w*chunk, (w+1)*chunk
		if hi > len(stream) {
			hi = len(stream)
		}
		wg.Add(1)
		go func(part []taggedEvent) {
			defer wg.Done()
			for _, ev := range part {
				if err := applyLiveEvent(context.Background(), env.repo, ev.key, ev.event); err != nil {
					t.Errorf("apply: %v", err)
					return
				}
			}
		}(stream[lo:hi])
	}
	wg.Wait()

	for i, key := range keys {
		steps := loadAll(t, env.repo, key)
		prefix := fmt.Sprintf("t%d-", i)
		walkSteps(steps, func(step *m.StepDocument, _ int) {
			if !strings.HasPrefix(step.ID, prefix) {
				t.Fatalf("test %d flushed a step of another test: %s", i, step.ID)
			}
			if step.TestCaseRunID != key.TestID {
				t.Fatalf("step %s carries test id %q, want %q", step.ID, step.TestCaseRunID, key.TestID)
			}
		})
		if got := env.countDocs(t, key); got != 250 {
			t.Fatalf("test %d stored %d documents, want 250", i, got)
		}
	}
}

func TestLiveStepsConcurrentUpsertsOfTheSameStep(t *testing.T) {
	// Many writers race to create the same documents: begin, end and
	// redeliveries of both. No call may fail (duplicate-key races on insert are
	// retried) and every document ends up with both halves.
	env := newLiveStepEnv(t, Options{})
	key := liveKey("same-step")

	const stepCount = 150
	var wg sync.WaitGroup
	var failures atomic.Int64
	for round := 0; round < 4; round++ {
		for i := 0; i < stepCount; i++ {
			id := fmt.Sprintf("s%d", i)
			wg.Add(2)
			go func() {
				defer wg.Done()
				if err := env.repo.UpsertLiveStepBegin(context.Background(), key, beginStep(id, "", id), uint64(10+i)); err != nil {
					failures.Add(1)
					t.Errorf("begin %s: %v", id, err)
				}
			}()
			go func() {
				defer wg.Done()
				if err := env.repo.UpsertLiveStepEnd(context.Background(), key, LiveStepEnd{StepID: id, Status: "passed"}, uint64(1000+i)); err != nil {
					failures.Add(1)
					t.Errorf("end %s: %v", id, err)
				}
			}()
		}
	}
	wg.Wait()
	if failures.Load() != 0 {
		t.FailNow()
	}

	docs := env.storedDocs(t, key)
	if len(docs) != stepCount {
		t.Fatalf("stored %d documents, want %d", len(docs), stepCount)
	}
	for sid, doc := range docs {
		if doc["bs"] != true || doc["es"] != true || doc["est"] != "passed" || doc["bst"] != "RUNNING" {
			t.Fatalf("step %s is missing a half: %v", sid, doc)
		}
		var index int
		if _, err := fmt.Sscanf(sid, "s%d", &index); err != nil {
			t.Fatal(err)
		}
		if doc["o"] != int64(10+index) {
			t.Fatalf("step %s ordinal = %v, want the begin ordinal %d", sid, doc["o"], 10+index)
		}
	}
}

// ----------------------------------------------------------------------------
// Heavy-flush gate
// ----------------------------------------------------------------------------

func TestLiveStepsHeavyFlushGate(t *testing.T) {
	env := newLiveStepEnv(t, Options{HeavyFlushConcurrency: 1, HeavyFlushThreshold: 5})
	repo := env.repo
	ctx := context.Background()

	heavyA, heavyB, light := liveKey("heavy-a"), liveKey("heavy-b"), liveKey("light")
	seedSteps(t, repo, heavyA, 12)
	seedSteps(t, repo, heavyB, 12)
	seedSteps(t, repo, light, 5) // exactly at the threshold: not heavy

	_, found, releaseA, err := repo.LoadLiveSteps(ctx, heavyA)
	if err != nil || !found {
		t.Fatalf("heavy A: found=%v err=%v", found, err)
	}
	if repo.HeavyFlushActive() != 1 || repo.HeavyFlushWaiters() != 0 {
		t.Fatalf("active/waiters = %d/%d, want 1/0", repo.HeavyFlushActive(), repo.HeavyFlushWaiters())
	}

	t.Run("a light flush bypasses a held gate", func(t *testing.T) {
		lightCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		steps, found, release, err := repo.LoadLiveSteps(lightCtx, light)
		defer release()
		if err != nil || !found || len(steps) != 5 {
			t.Fatalf("light flush: steps=%d found=%v err=%v", len(steps), found, err)
		}
		if repo.HeavyFlushActive() != 1 {
			t.Fatalf("a light flush must not take a slot, active = %d", repo.HeavyFlushActive())
		}
	})

	t.Run("a second heavy flush blocks and respects cancellation", func(t *testing.T) {
		cancelCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		type result struct {
			steps   []*m.StepDocument
			found   bool
			release func()
			err     error
		}
		done := make(chan result, 1)
		go func() {
			steps, found, release, err := repo.LoadLiveSteps(cancelCtx, heavyB)
			done <- result{steps, found, release, err}
		}()

		waitUntil(t, "the heavy flush to wait on the gate", func() bool { return repo.HeavyFlushWaiters() == 1 })
		select {
		case r := <-done:
			t.Fatalf("heavy flush returned while the only slot is held: %d steps, err=%v", len(r.steps), r.err)
		case <-time.After(150 * time.Millisecond):
		}

		cancel()
		r := <-done
		if !errors.Is(r.err, context.Canceled) {
			t.Fatalf("blocked flush error = %v, want context.Canceled", r.err)
		}
		if r.found || r.release == nil {
			t.Fatalf("found=%v release nil=%v; release must always be usable", r.found, r.release == nil)
		}
		r.release()
		waitUntil(t, "the waiter to leave the gate", func() bool { return repo.HeavyFlushWaiters() == 0 })
		if repo.HeavyFlushActive() != 1 {
			t.Fatalf("the cancelled waiter must not disturb the holder, active = %d", repo.HeavyFlushActive())
		}
	})

	t.Run("release is idempotent and hands the slot to a waiter", func(t *testing.T) {
		type result struct {
			steps   []*m.StepDocument
			release func()
			err     error
		}
		done := make(chan result, 1)
		go func() {
			steps, _, release, err := repo.LoadLiveSteps(ctx, heavyB)
			done <- result{steps, release, err}
		}()
		waitUntil(t, "the heavy flush to wait on the gate", func() bool { return repo.HeavyFlushWaiters() == 1 })

		releaseA()
		releaseA() // must not free a slot owned by someone else
		r := <-done
		if r.err != nil || len(r.steps) != 12 {
			t.Fatalf("waiter: steps=%d err=%v", len(r.steps), r.err)
		}
		if repo.HeavyFlushActive() != 1 || repo.HeavyFlushWaiters() != 0 {
			t.Fatalf("active/waiters = %d/%d, want 1/0 (the waiter holds the slot)", repo.HeavyFlushActive(), repo.HeavyFlushWaiters())
		}
		r.release()
		r.release()
		if repo.HeavyFlushActive() != 0 {
			t.Fatalf("active = %d after release, want 0", repo.HeavyFlushActive())
		}
	})
}

func TestLiveStepsHeavyFlushGateBoundsConcurrency(t *testing.T) {
	env := newLiveStepEnv(t, Options{HeavyFlushConcurrency: 2, HeavyFlushThreshold: 5})
	repo := env.repo

	const flushes = 8
	keys := make([]LiveStepKey, flushes)
	for i := range keys {
		keys[i] = liveKey(fmt.Sprintf("bounded-%d", i))
		seedSteps(t, repo, keys[i], 10)
	}

	var (
		wg        sync.WaitGroup
		current   atomic.Int64
		maxActive atomic.Int64
	)
	for _, key := range keys {
		wg.Add(1)
		go func(key LiveStepKey) {
			defer wg.Done()
			steps, found, release, err := repo.LoadLiveSteps(context.Background(), key)
			if err != nil || !found || len(steps) != 10 {
				t.Errorf("flush %s: steps=%d found=%v err=%v", key.TestID, len(steps), found, err)
				release()
				return
			}
			now := current.Add(1)
			for {
				seen := maxActive.Load()
				if now <= seen || maxActive.CompareAndSwap(seen, now) {
					break
				}
			}
			time.Sleep(40 * time.Millisecond) // hold the decoded tree for a while
			current.Add(-1)
			release()
		}(key)
	}
	wg.Wait()

	if got := maxActive.Load(); got > 2 {
		t.Fatalf("%d heavy flushes held their tree at once, limit is 2", got)
	}
	if got := maxActive.Load(); got < 2 {
		t.Fatalf("the gate should allow its 2 slots to be used, saw a peak of %d", got)
	}
	if repo.HeavyFlushActive() != 0 || repo.HeavyFlushWaiters() != 0 {
		t.Fatalf("gate not drained: active=%d waiters=%d", repo.HeavyFlushActive(), repo.HeavyFlushWaiters())
	}
}

func TestLiveStepsLegacyStepsCountTowardsTheHeavyThreshold(t *testing.T) {
	env := newLiveStepEnv(t, Options{HeavyFlushConcurrency: 1, HeavyFlushThreshold: 5})
	ctx := context.Background()
	key := liveKey("legacy-heavy")

	startLegacyBuffer(t, env.repo, key)
	for i := 0; i < 8; i++ {
		id := fmt.Sprintf("l%d", i)
		if err := env.repo.UpsertStepBegin(ctx, key.RunID, key.ExecutionID, beginStep(id, "", id), key.TestID, key.AttemptIndex); err != nil {
			t.Fatal(err)
		}
	}

	steps, found, release, err := env.repo.LoadLiveSteps(ctx, key)
	defer release()
	if err != nil || !found || len(steps) != 8 {
		t.Fatalf("steps=%d found=%v err=%v", len(steps), found, err)
	}
	if env.repo.HeavyFlushActive() != 1 {
		t.Fatalf("a legacy buffer above the threshold must take a slot, active = %d", env.repo.HeavyFlushActive())
	}
}

// ----------------------------------------------------------------------------
// Flush protocol
// ----------------------------------------------------------------------------

func TestFlushLiveSteps(t *testing.T) {
	ctx := context.Background()

	t.Run("deletes only after a successful persist", func(t *testing.T) {
		env := newLiveStepEnv(t, Options{})
		key := liveKey("flush-ok")
		seedSteps(t, env.repo, key, 3)
		startLegacyBuffer(t, env.repo, key)

		var persisted []*m.StepDocument
		err := env.repo.FlushLiveSteps(ctx, key, func(steps []*m.StepDocument, found bool) error {
			if !found {
				t.Error("persist must see found=true")
			}
			if env.countDocs(t, key) != 3 {
				t.Error("the buffer must still exist while persisting")
			}
			persisted = steps
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if len(persisted) != 3 {
			t.Fatalf("persisted %d steps, want 3", len(persisted))
		}
		if env.countDocs(t, key) != 0 {
			t.Fatal("per-step documents must be deleted after a successful persist")
		}
		if n, _ := env.repo.collection.CountDocuments(ctx, bson.D{}); n != 0 {
			t.Fatal("the legacy buffer must be deleted too")
		}
	})

	t.Run("a persist error keeps the buffer and is returned as is", func(t *testing.T) {
		env := newLiveStepEnv(t, Options{HeavyFlushConcurrency: 1, HeavyFlushThreshold: 2})
		key := liveKey("flush-persist-error")
		seedSteps(t, env.repo, key, 6) // heavy: holds a gate slot while persisting

		persistErr := errors.New("postgres is down")
		err := env.repo.FlushLiveSteps(ctx, key, func(steps []*m.StepDocument, found bool) error {
			if env.repo.HeavyFlushActive() != 1 {
				t.Errorf("a heavy flush holds its slot while persisting, active = %d", env.repo.HeavyFlushActive())
			}
			return persistErr
		})
		if !errors.Is(err, persistErr) || err != persistErr {
			t.Fatalf("error = %v, want the persist error unchanged", err)
		}
		if env.countDocs(t, key) != 6 {
			t.Fatal("the buffer must be kept so a redelivered test.end can flush it again")
		}
		if env.repo.HeavyFlushActive() != 0 {
			t.Fatalf("the slot must be released on the error path, active = %d", env.repo.HeavyFlushActive())
		}

		// A retry succeeds and then deletes.
		if err := env.repo.FlushLiveSteps(ctx, key, func([]*m.StepDocument, bool) error { return nil }); err != nil {
			t.Fatal(err)
		}
		if env.countDocs(t, key) != 0 {
			t.Fatal("the retry must delete the buffer")
		}
	})

	t.Run("nothing buffered still calls persist with found=false", func(t *testing.T) {
		env := newLiveStepEnv(t, Options{})
		called := false
		err := env.repo.FlushLiveSteps(ctx, liveKey("flush-nothing"), func(steps []*m.StepDocument, found bool) error {
			called = true
			if found || len(steps) != 0 {
				t.Errorf("found=%v steps=%d, want false/0", found, len(steps))
			}
			return nil
		})
		if err != nil || !called {
			t.Fatalf("called=%v err=%v", called, err)
		}
	})

	t.Run("a failed delete is reported and keeps the buffer", func(t *testing.T) {
		env := newLiveStepEnv(t, Options{})
		key := liveKey("flush-delete-error")
		seedSteps(t, env.repo, key, 3)

		cancelCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		err := env.repo.FlushLiveSteps(cancelCtx, key, func([]*m.StepDocument, bool) error {
			cancel() // the context dies after the commit, before the delete
			return nil
		})
		if !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "delete live steps after flush") {
			t.Fatalf("error = %v, want a wrapped delete failure", err)
		}
		if env.countDocs(t, key) != 3 {
			t.Fatal("the buffer must survive a failed delete (TTL is the backstop)")
		}
	})
}

// ----------------------------------------------------------------------------
// TTL
// ----------------------------------------------------------------------------

func TestLiveStepsTTL(t *testing.T) {
	t0 := time.Date(2025, 3, 1, 12, 0, 0, 0, time.UTC)
	ttl := 30 * time.Minute // refresh interval: ttl/3 = 10m
	ctx := context.Background()

	env := newLiveStepEnv(t, Options{StepBufferTTL: ttl})
	clock := newTestClock(t0)
	env.repo.now = clock.Now
	repo := env.repo

	a, b := liveKey("ttl-a"), liveKey("ttl-b")
	seedSteps(t, repo, a, 3)
	seedSteps(t, repo, b, 2)

	for _, sid := range []string{"s0", "s1", "s2"} {
		if got := ttlOf(t, env, a, sid); !got.Equal(t0.Add(ttl)) {
			t.Fatalf("a/%s ttl_at = %v, want write time + TTL = %v", sid, got, t0.Add(ttl))
		}
	}

	t.Run("the first refresh of a test always runs and touches only that test", func(t *testing.T) {
		clock.Set(t0.Add(5 * time.Minute))
		if err := repo.RefreshLiveStepsTTL(ctx, a); err != nil {
			t.Fatal(err)
		}
		for _, sid := range []string{"s0", "s1", "s2"} {
			if got, want := ttlOf(t, env, a, sid), t0.Add(35*time.Minute); !got.Equal(want) {
				t.Fatalf("a/%s ttl_at = %v, want %v", sid, got, want)
			}
		}
		if got, want := ttlOf(t, env, b, "s0"), t0.Add(ttl); !got.Equal(want) {
			t.Fatalf("test b must be untouched, ttl_at = %v, want %v", got, want)
		}
	})

	t.Run("refreshes are rate limited to once per ttl/3", func(t *testing.T) {
		clock.Set(t0.Add(9 * time.Minute)) // 4m after the last refresh
		if err := repo.RefreshLiveStepsTTL(ctx, a); err != nil {
			t.Fatal(err)
		}
		if got, want := ttlOf(t, env, a, "s0"), t0.Add(35*time.Minute); !got.Equal(want) {
			t.Fatalf("a refresh inside the interval must be skipped, ttl_at = %v, want %v", got, want)
		}

		clock.Set(t0.Add(15 * time.Minute)) // 10m after the last refresh
		if err := repo.RefreshLiveStepsTTL(ctx, a); err != nil {
			t.Fatal(err)
		}
		if got, want := ttlOf(t, env, a, "s0"), t0.Add(45*time.Minute); !got.Equal(want) {
			t.Fatalf("ttl_at = %v, want %v", got, want)
		}
	})

	t.Run("a refresh never shortens a deadline", func(t *testing.T) {
		repo.refresh.forget(a.BufferKey())
		clock.Set(t0) // a processor with a slow clock
		if err := repo.RefreshLiveStepsTTL(ctx, a); err != nil {
			t.Fatal(err)
		}
		if got, want := ttlOf(t, env, a, "s0"), t0.Add(45*time.Minute); !got.Equal(want) {
			t.Fatalf("ttl_at = %v, want the existing later deadline %v", got, want)
		}
	})

	t.Run("a failed refresh is retried on the next call", func(t *testing.T) {
		clock.Set(t0.Add(20 * time.Minute))
		repo.refresh.forget(a.BufferKey())
		cancelled, cancel := context.WithCancel(ctx)
		cancel()
		if err := repo.RefreshLiveStepsTTL(cancelled, a); err == nil {
			t.Fatal("expected an error from a cancelled context")
		}
		// Same instant: the failed attempt was not remembered, so this runs.
		if err := repo.RefreshLiveStepsTTL(ctx, a); err != nil {
			t.Fatal(err)
		}
		if got, want := ttlOf(t, env, a, "s0"), t0.Add(50*time.Minute); !got.Equal(want) {
			t.Fatalf("ttl_at = %v, want %v", got, want)
		}
	})

	t.Run("every write sets ttl_at from its own clock", func(t *testing.T) {
		clock.Set(t0.Add(40 * time.Minute))
		if err := repo.UpsertLiveStepEnd(ctx, a, LiveStepEnd{StepID: "s1", Status: "passed"}, 500); err != nil {
			t.Fatal(err)
		}
		if got, want := ttlOf(t, env, a, "s1"), t0.Add(70*time.Minute); !got.Equal(want) {
			t.Fatalf("ttl_at = %v, want %v", got, want)
		}
	})

	t.Run("delete forgets the rate limit", func(t *testing.T) {
		clock.Set(t0.Add(41 * time.Minute))
		if err := repo.RefreshLiveStepsTTL(ctx, b); err != nil { // first call for b
			t.Fatal(err)
		}
		if err := repo.DeleteLiveSteps(ctx, b); err != nil {
			t.Fatal(err)
		}
		seedSteps(t, repo, b, 1) // the same test attempt starts over
		clock.Set(t0.Add(42 * time.Minute))
		if err := repo.RefreshLiveStepsTTL(ctx, b); err != nil {
			t.Fatal(err)
		}
		if got, want := ttlOf(t, env, b, "s0"), t0.Add(72*time.Minute); !got.Equal(want) {
			t.Fatalf("ttl_at = %v, want %v (refresh right after a delete must run)", got, want)
		}
	})
}

func TestLiveStepsRefreshLimiterStaysBounded(t *testing.T) {
	// A processor that has seen many distinct tests must not accumulate
	// limiter entries without bound.
	env := newLiveStepEnv(t, Options{StepBufferTTL: 30 * time.Minute})
	clock := newTestClock(time.Date(2025, 3, 1, 12, 0, 0, 0, time.UTC))
	env.repo.now = clock.Now
	env.repo.refresh = newRefreshLimiter(10*time.Minute, 500)

	ctx := context.Background()
	for i := 0; i < 2000; i++ {
		if err := env.repo.RefreshLiveStepsTTL(ctx, liveKey(fmt.Sprintf("many-%d", i))); err != nil {
			t.Fatal(err)
		}
		if size := env.repo.refresh.size(); size > 500 {
			t.Fatalf("limiter holds %d keys after %d tests, cap is 500", size, i+1)
		}
	}
	// Once the interval passed, finished tests are purged on the next refresh.
	clock.Set(clock.Now().Add(11 * time.Minute))
	if err := env.repo.RefreshLiveStepsTTL(ctx, liveKey("one-more")); err != nil {
		t.Fatal(err)
	}
	if size := env.repo.refresh.size(); size != 1 {
		t.Fatalf("limiter holds %d keys, want only the fresh one", size)
	}
}

// ----------------------------------------------------------------------------
// Delete
// ----------------------------------------------------------------------------

func TestDeleteLiveSteps(t *testing.T) {
	env := newLiveStepEnv(t, Options{})
	ctx := context.Background()
	keep, drop := liveKey("keep"), liveKey("drop")
	seedSteps(t, env.repo, keep, 4)
	seedSteps(t, env.repo, drop, 4)

	if err := env.repo.DeleteLiveSteps(ctx, drop); err != nil {
		t.Fatal(err)
	}
	if env.countDocs(t, drop) != 0 || env.countDocs(t, keep) != 4 {
		t.Fatalf("delete touched the wrong test: drop=%d keep=%d", env.countDocs(t, drop), env.countDocs(t, keep))
	}
	if err := env.repo.DeleteLiveSteps(ctx, drop); err != nil {
		t.Fatalf("deleting nothing must not be an error: %v", err)
	}
	if err := env.repo.DeleteLiveSteps(ctx, liveKey("never-existed")); err != nil {
		t.Fatalf("deleting an unknown test must not be an error: %v", err)
	}
}

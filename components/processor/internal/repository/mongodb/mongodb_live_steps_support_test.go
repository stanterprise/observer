package mongodb

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"math/rand"
	"os"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	db "github.com/stanterprise/observer/internal/database"
	m "github.com/stanterprise/observer/internal/models"
	"github.com/testcontainers/testcontainers-go"
	mongocontainer "github.com/testcontainers/testcontainers-go/modules/mongodb"
	"go.mongodb.org/mongo-driver/bson"
)

// The tests in this file family run against a real MongoDB (mongo:7.0 through
// testcontainers). They are opt-in, like the other integration tests of the
// repo: set OBSERVER_MONGO_TEST=1 and have Docker available.
const mongoTestEnv = "OBSERVER_MONGO_TEST"

var (
	sharedMongoOnce      sync.Once
	sharedMongoURI       string
	sharedMongoStartErr  error
	sharedMongoContainer *mongocontainer.MongoDBContainer
	testDBCounter        atomic.Int64
)

// TestMain terminates the shared MongoDB container, which is started lazily by
// the first integration test that needs it (and never when they are skipped).
func TestMain(tm *testing.M) {
	code := tm.Run()
	if sharedMongoContainer != nil {
		if err := testcontainers.TerminateContainer(sharedMongoContainer); err != nil {
			fmt.Fprintf(os.Stderr, "terminate mongo container: %v\n", err)
		}
	}
	os.Exit(code)
}

func requireMongoURI(t *testing.T) string {
	t.Helper()
	if os.Getenv(mongoTestEnv) != "1" {
		t.Skipf("set %s=1 to run the MongoDB live step integration tests", mongoTestEnv)
	}

	sharedMongoOnce.Do(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
		defer cancel()

		container, err := mongocontainer.Run(ctx, "mongo:7.0")
		// Keep a partially started container so TestMain can clean it up.
		sharedMongoContainer = container
		if err != nil {
			sharedMongoStartErr = fmt.Errorf("start mongo container: %w", err)
			return
		}
		uri, err := container.ConnectionString(ctx)
		if err != nil {
			sharedMongoStartErr = fmt.Errorf("mongo connection string: %w", err)
			return
		}
		sharedMongoURI = strings.TrimSuffix(uri, "/")
	})
	if sharedMongoStartErr != nil {
		t.Fatalf("%v", sharedMongoStartErr)
	}
	return sharedMongoURI
}

// syncBuffer is a goroutine-safe log sink.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// liveStepEnv is an isolated database (with the production indexes) plus a
// repository on it.
type liveStepEnv struct {
	repo *MongoRepository
	conn *db.MongoDBConnection
	logs *syncBuffer
}

func newLiveStepEnv(t *testing.T, opts Options) *liveStepEnv {
	t.Helper()
	uri := requireMongoURI(t)

	dbName := fmt.Sprintf("obs_live_steps_%d_%d", os.Getpid(), testDBCounter.Add(1))
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	conn, err := db.ConnectMongoDBWithPool(uri+"/"+dbName, db.MongoPoolConfig{MaxPoolSize: 100, MinPoolSize: 1}, quiet)
	if err != nil {
		t.Fatalf("connect mongo: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_ = conn.Database.Drop(ctx)
		_ = conn.Close(ctx)
	})

	logs := &syncBuffer{}
	logger := slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	return &liveStepEnv{
		repo: NewMongoRepositoryWithOptions(conn.LiveStepBuffersCollection(), logger, opts),
		conn: conn,
		logs: logs,
	}
}

// countDocs returns the number of per-step documents of key.
func (e *liveStepEnv) countDocs(t *testing.T, key LiveStepKey) int {
	t.Helper()
	n, err := e.repo.steps.CountDocuments(context.Background(), bson.D{{Key: "b", Value: key.BufferKey()}})
	if err != nil {
		t.Fatalf("count live steps: %v", err)
	}
	return int(n)
}

// storedDocs returns every per-step document of key keyed by step id, decoded
// as generic documents (field order does not matter).
func (e *liveStepEnv) storedDocs(t *testing.T, key LiveStepKey) map[string]bson.M {
	t.Helper()
	cursor, err := e.repo.steps.Find(context.Background(), bson.D{{Key: "b", Value: key.BufferKey()}})
	if err != nil {
		t.Fatalf("find live steps: %v", err)
	}
	var docs []bson.M
	if err := cursor.All(context.Background(), &docs); err != nil {
		t.Fatalf("decode live steps: %v", err)
	}
	out := make(map[string]bson.M, len(docs))
	for _, doc := range docs {
		out[doc["sid"].(string)] = doc
	}
	return out
}

// ----------------------------------------------------------------------------
// Workload generator
// ----------------------------------------------------------------------------

// liveStepSpec is one step of a generated workload: the payload of its begin
// event and, unless the step never ends, of its end event.
type liveStepSpec struct {
	id    string
	begin *m.StepDocument
	end   *LiveStepEnd
}

// liveEvent is one step.begin or step.end message with its stream sequence.
type liveEvent struct {
	spec    *liveStepSpec
	isBegin bool
	ordinal uint64
}

type workloadOptions struct {
	steps    int
	maxDepth int
	prefix   string
	// rich adds the optional payload fields (metadata, attachments, errors,
	// tags...) and odd shapes (orphan, forward and self parents, steps that
	// never end). Without it the payloads are minimal, like a bulk load.
	rich bool
}

var (
	metadataKeyPool = []string{"pw:category", "browser", "viewport", "a.b", "retry", "x$y", "note"}
	statusPool      = []string{"passed", "failed", "skipped", "timedOut", ""}
	typePool        = []string{"", "action", "hook", "expect", "test.step"}
	categoryPool    = []string{"", "pw:api", "test.step", "hook"}
)

func pick(rng *rand.Rand, values []string) string { return values[rng.Intn(len(values))] }

func chance(rng *rand.Rand, percent int) bool { return rng.Intn(100) < percent }

func genMetadata(rng *rand.Rand, nested bool) map[string]interface{} {
	md := make(map[string]interface{})
	for i, n := 0, 1+rng.Intn(3); i < n; i++ {
		key := pick(rng, metadataKeyPool)
		if nested && chance(rng, 35) {
			switch rng.Intn(5) {
			case 0:
				md[key] = map[string]interface{}{"inner": "v", "n": int32(rng.Intn(100)), "deeper": map[string]interface{}{"ok": true}}
			case 1:
				md[key] = []interface{}{"a", int32(1), 2.5, false, nil}
			case 2:
				md[key] = int64(rng.Intn(1 << 30))
			case 3:
				md[key] = []interface{}{map[string]interface{}{"name": "n", "list": []interface{}{"x", map[string]interface{}{"deep": int32(1)}}}}
			default:
				md[key] = float64(rng.Intn(1000)) / 8
			}
			continue
		}
		md[key] = fmt.Sprintf("value-%d", rng.Intn(1000))
	}
	return md
}

func genAttachments(rng *rand.Rand) []map[string]interface{} {
	out := make([]map[string]interface{}, 0, 2)
	for i, n := 0, 1+rng.Intn(2); i < n; i++ {
		out = append(out, map[string]interface{}{
			"name":     fmt.Sprintf("shot-%d.png", rng.Intn(100)),
			"mimeType": "image/png",
			"uri":      fmt.Sprintf("s3://bucket/%d", rng.Intn(1000)),
			"size":     int64(rng.Intn(1 << 20)),
			"inline":   chance(rng, 50),
		})
	}
	return out
}

// genWorkload simulates a test run: steps begin inside the step on top of a
// stack and end in LIFO order. Event ordinals increase strictly, with gaps like
// the stream sequences of a stream shared with other tests.
func genWorkload(rng *rand.Rand, wo workloadOptions) []liveEvent {
	if wo.maxDepth < 1 {
		wo.maxDepth = 1
	}
	base := time.Date(2025, 3, 1, 12, 0, 0, 0, time.UTC)
	ordinal := uint64(1000 + rng.Intn(1000))
	nextOrdinal := func() uint64 {
		ordinal += uint64(1 + rng.Intn(4))
		return ordinal
	}

	var (
		events []liveEvent
		stack  []*liveStepSpec
		begun  int
	)
	for begun < wo.steps || len(stack) > 0 {
		canBegin := begun < wo.steps && len(stack) < wo.maxDepth
		if len(stack) > 0 && (!canBegin || chance(rng, 45)) {
			top := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			if top.end != nil {
				events = append(events, liveEvent{spec: top, isBegin: false, ordinal: nextOrdinal()})
			}
			continue
		}

		id := fmt.Sprintf("%ss%d", wo.prefix, begun)
		parent := ""
		if len(stack) > 0 {
			parent = stack[len(stack)-1].id
		}
		if wo.rich {
			switch {
			case chance(rng, 3):
				parent = fmt.Sprintf("%sghost-%d", wo.prefix, begun) // never begins: becomes a root
			case chance(rng, 2):
				parent = id // self parent: becomes a root
			case chance(rng, 2):
				parent = fmt.Sprintf("%ss%d", wo.prefix, begun+1) // parent begins later
			}
		}

		start := base.Add(time.Duration(begun) * 37 * time.Millisecond)
		spec := &liveStepSpec{
			id: id,
			begin: &m.StepDocument{
				ID:           id,
				ParentStepID: parent,
				Title:        fmt.Sprintf("Step %d", begun),
				StartTime:    &start,
				Type:         pick(rng, typePool),
				Status:       "RUNNING",
			},
			end: &LiveStepEnd{StepID: id, Status: pick(rng, statusPool[:3])},
		}
		if d := int64(rng.Intn(5_000_000)); chance(rng, 90) {
			spec.end.Duration = &d
		}

		if wo.rich {
			b, e := spec.begin, spec.end
			if chance(rng, 85) {
				b.Title = fmt.Sprintf("Step %d", begun)
			} else {
				b.Title = ""
			}
			if chance(rng, 20) {
				b.Description = "a longer description of the step"
			}
			if chance(rng, 20) {
				b.StartTime = nil
			}
			if chance(rng, 40) {
				b.Metadata = genMetadata(rng, true)
			}
			if chance(rng, 5) {
				b.Tags = []string{"smoke", "api"}
			}
			if chance(rng, 50) {
				b.WorkerIndex = pick(rng, []string{"0", "1", "2"})
			}
			if chance(rng, 30) {
				b.Status = ""
			}
			b.Category = pick(rng, categoryPool)
			if chance(rng, 40) {
				b.Location = "tests/a.spec.ts:12:5"
			}
			if chance(rng, 4) {
				b.Error = "begin error"
			}
			if chance(rng, 3) {
				b.Errors = []string{"begin e1", "begin e2"}
			}
			if chance(rng, 5) {
				b.Attachments = genAttachments(rng)
			}
			if chance(rng, 10) {
				zero := int64(rng.Intn(3))
				b.Duration = &zero
			}

			if chance(rng, 35) {
				e.Metadata = genMetadata(rng, true)
			}
			if chance(rng, 10) {
				e.Error = "end error"
			}
			if chance(rng, 8) {
				e.Errors = []string{"end e1"}
			}
			if chance(rng, 8) {
				e.Attachments = genAttachments(rng)
			}
			if chance(rng, 5) {
				e.Status = ""
			}
			if chance(rng, 50) {
				e.ParentStepID = parent // optional hint some producers send
			}
			if chance(rng, 8) {
				spec.end = nil // the step never ends (begin-only)
			}
		}

		events = append(events, liveEvent{spec: spec, isBegin: true, ordinal: nextOrdinal()})
		stack = append(stack, spec)
		begun++
	}
	return events
}

func shuffled(rng *rand.Rand, events []liveEvent) []liveEvent {
	out := append([]liveEvent(nil), events...)
	rng.Shuffle(len(out), func(i, j int) { out[i], out[j] = out[j], out[i] })
	return out
}

// withDuplicates redelivers each event once more with the given percentage,
// at a random later position, like a JetStream redelivery after a missing ack.
func withDuplicates(rng *rand.Rand, events []liveEvent, percent int) []liveEvent {
	out := append([]liveEvent(nil), events...)
	for _, ev := range events {
		if chance(rng, percent) {
			at := rng.Intn(len(out) + 1)
			out = append(out, liveEvent{})
			copy(out[at+1:], out[at:])
			out[at] = ev
		}
	}
	return out
}

func specCount(events []liveEvent) int {
	seen := map[string]struct{}{}
	for _, ev := range events {
		seen[ev.spec.id] = struct{}{}
	}
	return len(seen)
}

// ----------------------------------------------------------------------------
// Event delivery
// ----------------------------------------------------------------------------

func applyLiveEvent(ctx context.Context, repo *MongoRepository, key LiveStepKey, ev liveEvent) error {
	if ev.isBegin {
		return repo.UpsertLiveStepBegin(ctx, key, ev.spec.begin, ev.ordinal)
	}
	return repo.UpsertLiveStepEnd(ctx, key, *ev.spec.end, ev.ordinal)
}

// deliverLive applies events with the given number of concurrent writers, each
// taking a contiguous slice of the list, and fails the test on any error.
func deliverLive(t *testing.T, repo *MongoRepository, key LiveStepKey, events []liveEvent, writers int) {
	t.Helper()
	if writers < 1 {
		writers = 1
	}
	var wg sync.WaitGroup
	chunk := (len(events) + writers - 1) / writers
	for w := 0; w < writers; w++ {
		lo, hi := w*chunk, (w+1)*chunk
		if lo >= len(events) {
			break
		}
		if hi > len(events) {
			hi = len(events)
		}
		wg.Add(1)
		go func(part []liveEvent) {
			defer wg.Done()
			for _, ev := range part {
				if err := applyLiveEvent(context.Background(), repo, key, ev); err != nil {
					t.Errorf("apply event for %s (begin=%v): %v", ev.spec.id, ev.isBegin, err)
					return
				}
			}
		}(events[lo:hi])
	}
	wg.Wait()
}

// cloneBegin deep-copies a begin payload: the legacy buffer mutates the step it
// is given.
func cloneBegin(src *m.StepDocument) *m.StepDocument {
	dup := *src
	if src.Metadata != nil {
		dup.Metadata = make(map[string]interface{}, len(src.Metadata))
		for k, v := range src.Metadata {
			dup.Metadata[k] = v
		}
	}
	dup.Tags = append([]string(nil), src.Tags...)
	dup.Errors = append([]string(nil), src.Errors...)
	dup.Attachments = append([]map[string]interface{}(nil), src.Attachments...)
	dup.Steps = nil
	return &dup
}

// applyLegacyEvents feeds events, in the order given, to the legacy
// read-modify-write buffer.
func applyLegacyEvents(t *testing.T, repo *MongoRepository, key LiveStepKey, events []liveEvent) {
	t.Helper()
	ctx := context.Background()
	for _, ev := range events {
		if ev.isBegin {
			if err := repo.UpsertStepBegin(ctx, key.RunID, key.ExecutionID, cloneBegin(ev.spec.begin), key.TestID, key.AttemptIndex); err != nil {
				t.Fatalf("legacy begin %s: %v", ev.spec.id, err)
			}
			continue
		}
		end := ev.spec.end
		if err := repo.UpsertStepEnd(ctx, key.RunID, key.ExecutionID, end.StepID, key.TestID, key.AttemptIndex,
			end.Status, end.Metadata, end.Error, end.Errors, end.Duration, end.Attachments); err != nil {
			t.Fatalf("legacy end %s: %v", end.StepID, err)
		}
	}
}

func startLegacyBuffer(t *testing.T, repo *MongoRepository, key LiveStepKey) {
	t.Helper()
	start := time.Date(2025, 3, 1, 12, 0, 0, 0, time.UTC)
	if err := repo.SyncActiveTestSteps(context.Background(), key.RunID, key.ExecutionID, key.TestID, key.AttemptIndex, &start); err != nil {
		t.Fatalf("legacy sync: %v", err)
	}
}

// legacyFlush is the legacy test.end read: Prepare, then Delete.
func legacyFlush(t *testing.T, repo *MongoRepository, key LiveStepKey) []*m.StepDocument {
	t.Helper()
	ctx := context.Background()
	steps, found, err := repo.PrepareActiveTestStepsFlush(ctx, key.RunID, key.ExecutionID, key.TestID, key.AttemptIndex)
	if err != nil || !found {
		t.Fatalf("legacy prepare flush: found=%v err=%v", found, err)
	}
	if err := repo.DeleteActiveTestSteps(ctx, key.RunID, key.ExecutionID, key.TestID, key.AttemptIndex); err != nil {
		t.Fatalf("legacy delete: %v", err)
	}
	return steps
}

// ----------------------------------------------------------------------------
// Comparison helpers
// ----------------------------------------------------------------------------

// volatileTimestamps matches the wall-clock stamps of a step. They are the only
// part of the persisted JSON that legitimately differs between two runs.
var volatileTimestamps = regexp.MustCompile(`"(createdAt|updatedAt)":"[^"]*"`)

// stepsJSON renders steps exactly as the relational store persists them, with
// the volatile timestamps masked.
func stepsJSON(t *testing.T, steps []*m.StepDocument) string {
	t.Helper()
	raw, err := m.StepFromDocuments(steps)
	if err != nil {
		t.Fatalf("StepFromDocuments: %v", err)
	}
	return volatileTimestamps.ReplaceAllString(string(*raw), `"$1":"-"`)
}

// requireSameJSON fails with a short window around the first difference.
func requireSameJSON(t *testing.T, label, want, got string) {
	t.Helper()
	if want == got {
		return
	}
	i := 0
	for i < len(want) && i < len(got) && want[i] == got[i] {
		i++
	}
	window := func(s string) string {
		lo, hi := i-120, i+200
		if lo < 0 {
			lo = 0
		}
		if hi > len(s) {
			hi = len(s)
		}
		return s[lo:hi]
	}
	t.Fatalf("%s: JSON differs at byte %d (want %d bytes, got %d bytes)\nwant: ...%s...\n got: ...%s...", label, i, len(want), len(got), window(want), window(got))
}

// jsonCoverage counts, over many flushed results, how often each interesting
// field of a step shows up, so an equivalence test can prove that it compared
// something other than empty steps.
type jsonCoverage struct {
	hits map[string]int
}

func newJSONCoverage() *jsonCoverage {
	markers := []string{
		`"steps":`, `"metadata":`, `"attachments":`, `"errors":`, `"error":`, `"duration":`,
		`"tags":`, `"startTime":`, `"workerIndex":`, `"category":`, `"location":`, `"status":`,
		`"inner":`, `"deep":`,
	}
	c := &jsonCoverage{hits: make(map[string]int, len(markers))}
	for _, marker := range markers {
		c.hits[marker] = 0
	}
	return c
}

func (c *jsonCoverage) observe(payload string) {
	for marker := range c.hits {
		if strings.Contains(payload, marker) {
			c.hits[marker]++
		}
	}
}

func (c *jsonCoverage) require(t *testing.T) {
	t.Helper()
	for marker, hits := range c.hits {
		if hits == 0 {
			t.Errorf("no workload produced %s: the comparison does not cover it", marker)
		}
	}
}

func stepIDs(steps []*m.StepDocument) []string {
	out := make([]string, 0, len(steps))
	for _, s := range steps {
		out = append(out, s.ID)
	}
	return out
}

// walkSteps visits every step of the tree (iteratively: trees can be deeper
// than is comfortable for recursion).
func walkSteps(roots []*m.StepDocument, visit func(step *m.StepDocument, depth int)) {
	type frame struct {
		step  *m.StepDocument
		depth int
	}
	stack := make([]frame, 0, len(roots))
	for i := len(roots) - 1; i >= 0; i-- {
		stack = append(stack, frame{roots[i], 1})
	}
	for len(stack) > 0 {
		f := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		visit(f.step, f.depth)
		for i := len(f.step.Steps) - 1; i >= 0; i-- {
			stack = append(stack, frame{f.step.Steps[i], f.depth + 1})
		}
	}
}

// loadAll runs LoadLiveSteps, requires success and that something was found,
// and releases the heavy-flush slot when the test ends.
func loadAll(t *testing.T, repo *MongoRepository, key LiveStepKey) []*m.StepDocument {
	t.Helper()
	steps, found, release, err := repo.LoadLiveSteps(context.Background(), key)
	t.Cleanup(release)
	if err != nil {
		t.Fatalf("LoadLiveSteps: %v", err)
	}
	if !found {
		t.Fatalf("LoadLiveSteps found nothing for %s", key.BufferKey())
	}
	return steps
}

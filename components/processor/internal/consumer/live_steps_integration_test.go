package consumer

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"testing"
	"time"

	"github.com/stanterprise/observer/components/processor/internal/repository/mongodb"
	m "github.com/stanterprise/observer/internal/models"
	"github.com/stanterprise/proto-go/testsystem/v1/common"
	"github.com/stanterprise/proto-go/testsystem/v1/entities"
	"github.com/stanterprise/proto-go/testsystem/v1/events"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/durationpb"
)

// stepEv is one step event with the stream sequence it was "published" at.
type stepEv struct {
	begin bool
	seq   uint64
	step  *entities.StepRun
}

func mkStep(run, exec, test string, attempt int32, id, parent string, status common.TestStatus) *entities.StepRun {
	return &entities.StepRun{
		Id: id, RunId: run, ExecutionId: exec, TestCaseId: run + "-" + test, ParentStepId: parent,
		Title: "title-" + id, RetryIndex: attempt, Status: status,
	}
}

// chainEvents returns the events of n steps nested in chains of depth steps: the
// steps of a chain begin parent first and end child first, like a real reporter.
func chainEvents(run, exec, test string, attempt int32, n, depth int) []stepEv {
	var evs []stepEv
	for start := 0; start < n; start += depth {
		end := min(start+depth, n)
		for i := start; i < end; i++ {
			parent := ""
			if i > start {
				parent = fmt.Sprintf("s%05d", i-1)
			}
			evs = append(evs, stepEv{begin: true, step: mkStep(run, exec, test, attempt, fmt.Sprintf("s%05d", i), parent, common.TestStatus_RUNNING)})
		}
		for i := end - 1; i >= start; i-- {
			parent := ""
			if i > start {
				parent = fmt.Sprintf("s%05d", i-1)
			}
			s := mkStep(run, exec, test, attempt, fmt.Sprintf("s%05d", i), parent, common.TestStatus_PASSED)
			s.Duration = durationpb.New(time.Duration(1000+i) * time.Nanosecond)
			evs = append(evs, stepEv{step: s})
		}
	}
	return evs
}

// endBeforeBegin moves the step.end of each listed step in front of its step.begin.
func endBeforeBegin(evs []stepEv, ids ...string) []stepEv {
	out := append([]stepEv(nil), evs...)
	for _, id := range ids {
		endAt, beginAt := -1, -1
		for i, e := range out {
			if e.step.Id != id {
				continue
			}
			if e.begin {
				beginAt = i
			} else {
				endAt = i
			}
		}
		if endAt < beginAt {
			continue
		}
		end := out[endAt]
		copy(out[beginAt+1:endAt+1], out[beginAt:endAt])
		out[beginAt] = end
	}
	return out
}

// numberFrom assigns the stream sequences first, first+1, ... in slice order.
func numberFrom(evs []stepEv, first uint64) []stepEv {
	for i := range evs {
		evs[i].seq = first + uint64(i)
	}
	return evs
}

func applyStepEvents(t testing.TB, c *NATSConsumer, partition int, evs []stepEv) {
	t.Helper()
	for _, e := range evs {
		ctx := WithEventMeta(context.Background(), EventMeta{StreamSeq: e.seq, Delivered: 1, Partition: partition})
		var err error
		if e.begin {
			err = c.handleStepBegin(ctx, stepBeginJSON(t, e.step))
		} else {
			err = c.handleStepEnd(ctx, stepEndJSON(t, e.step))
		}
		if err != nil {
			t.Fatalf("step event %s (begin=%v seq=%d): %v", e.step.Id, e.begin, e.seq, err)
		}
	}
}

func tcJSON(t testing.TB, run, exec, test string, attempt int32, status common.TestStatus, end bool) json.RawMessage {
	t.Helper()
	tc := &entities.TestCaseRun{Id: test, Name: test, RunId: run, ExecutionId: exec, TestSuiteId: "suite", Status: status, RetryIndex: attempt}
	var data []byte
	var err error
	if end {
		data, err = protojson.Marshal(&events.TestEndEventRequest{TestCase: tc})
	} else {
		data, err = protojson.Marshal(&events.TestBeginEventRequest{TestCase: tc})
	}
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// expNode is the reference tree built from the events alone.
type expNode struct {
	id, parent, title, status string
	minSeq                    uint64
	children                  []*expNode
}

func referenceTree(evs []stepEv) []*expNode {
	nodes := map[string]*expNode{}
	var order []*expNode
	for _, e := range evs {
		n := nodes[e.step.Id]
		if n == nil {
			n = &expNode{id: e.step.Id, parent: e.step.ParentStepId, minSeq: e.seq}
			nodes[n.id] = n
			order = append(order, n)
		}
		n.minSeq = min(n.minSeq, e.seq)
		if e.begin {
			n.title = e.step.Title
			if n.status == "" {
				n.status = e.step.Status.String()
			}
		} else {
			n.status = e.step.Status.String()
		}
	}
	var roots []*expNode
	for _, n := range order {
		if p := nodes[n.parent]; n.parent != "" && p != nil {
			p.children = append(p.children, n)
		} else {
			roots = append(roots, n)
		}
	}
	var sortAll func([]*expNode)
	sortAll = func(ns []*expNode) {
		sort.SliceStable(ns, func(i, j int) bool { return ns[i].minSeq < ns[j].minSeq })
		for _, n := range ns {
			sortAll(n.children)
		}
	}
	sortAll(roots)
	return roots
}

// assertStepsMatch compares the persisted steps JSON with the reference tree
// built from evs (ids, parents, order, titles and statuses) and returns the
// number of steps and the deepest nesting level.
func assertStepsMatch(t testing.TB, raw []byte, evs []stepEv) (total, depth int) {
	t.Helper()
	var got []*m.StepDocument
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("persisted steps are not valid JSON: %v", err)
	}
	var walk func(level int, got []*m.StepDocument, want []*expNode)
	walk = func(level int, got []*m.StepDocument, want []*expNode) {
		if len(got) != len(want) {
			t.Fatalf("level %d: %d steps, want %d", level, len(got), len(want))
		}
		for i, g := range got {
			w := want[i]
			if g.ID != w.id || g.Title != w.title || g.Status != w.status || g.ParentStepID != w.parent {
				t.Fatalf("level %d #%d: got {%s parent=%q %q %s}, want {%s parent=%q %q %s}",
					level, i, g.ID, g.ParentStepID, g.Title, g.Status, w.id, w.parent, w.title, w.status)
			}
			total++
			depth = max(depth, level)
			walk(level+1, g.Steps, w.children)
		}
	}
	walk(1, got, referenceTree(evs))
	return total, depth
}

func (s *realStores) attemptSteps(t testing.TB, run, exec, test string, attempt int32) ([]byte, m.TestAttempt) {
	t.Helper()
	var at m.TestAttempt
	if err := s.gorm.First(&at, "run_id = ? AND execution_id = ? AND test_id = ? AND attempt_index = ?", run, exec, test, attempt).Error; err != nil {
		t.Fatalf("attempt %s/%s/%d: %v", run, test, attempt, err)
	}
	if at.Steps == nil {
		return nil, at
	}
	return []byte(*at.Steps), at
}

func (s *realStores) buffered(t testing.TB, run, exec, test string, attempt int32) bool {
	t.Helper()
	_, found, release, err := s.mongo.LoadLiveSteps(context.Background(), mongodb.LiveStepKey{RunID: run, ExecutionID: exec, TestID: test, AttemptIndex: attempt})
	if err != nil {
		t.Fatal(err)
	}
	release()
	return found
}

func countTopLevel(raw []byte) int {
	var roots []json.RawMessage
	_ = json.Unmarshal(raw, &roots)
	return len(roots)
}

// The whole test lifecycle against real MongoDB and PostgreSQL.
func TestLiveStepLifecycleRealMongoPostgres(t *testing.T) {
	s := startRealStores(t)
	ctx := context.Background()
	const exec = "exec-1"
	meta := func(seq uint64, p int) context.Context {
		return WithEventMeta(ctx, EventMeta{StreamSeq: seq, Delivered: 1, Partition: p})
	}

	t.Run("lifecycle with out-of-order ends and a chain deeper than 90", func(t *testing.T) {
		c := s.consumer(nil)
		const run, test = "run-life", "t-1"
		if err := c.handleTestBegin(meta(1, 2), tcJSON(t, run, exec, test, 0, common.TestStatus_RUNNING, false)); err != nil {
			t.Fatal(err)
		}
		// A deep chain, a few small trees, and step.end events that overtake their step.begin.
		evs := chainEvents(run, exec, test, 0, 120, 120)
		small := chainEvents(run, exec, test, 0, 12, 3)
		for i := range small { // distinct ids from the deep chain
			small[i].step.Id = "x" + small[i].step.Id
			if small[i].step.ParentStepId != "" {
				small[i].step.ParentStepId = "x" + small[i].step.ParentStepId
			}
			small[i].step.Title = "title-" + small[i].step.Id
		}
		evs = append(evs, small...)
		evs = endBeforeBegin(evs, "s00119", "s00050", "xs00001", "xs00002")
		evs = numberFrom(evs, 100)
		applyStepEvents(t, c, 2, evs)

		if err := c.handleTestEnd(meta(500, 2), tcJSON(t, run, exec, test, 0, common.TestStatus_PASSED, true)); err != nil {
			t.Fatal(err)
		}
		raw, at := s.attemptSteps(t, run, exec, test, 0)
		total, depth := assertStepsMatch(t, raw, evs)
		if total != 132 || depth != 120 {
			t.Fatalf("steps=%d depth=%d, want 132 and 120", total, depth)
		}
		if int(at.StepsCount) != countTopLevel(raw) {
			t.Fatalf("steps_count %d != top-level steps %d", at.StepsCount, countTopLevel(raw))
		}
		if s.buffered(t, run, exec, test, 0) {
			t.Fatal("step documents were not deleted after the commit")
		}
	})

	t.Run("redelivery of events and test.end is idempotent", func(t *testing.T) {
		c := s.consumer(nil)
		const run, test = "run-redeliver", "t-1"
		evs := numberFrom(endBeforeBegin(chainEvents(run, exec, test, 0, 60, 7), "s00003", "s00040"), 10)
		applyStepEvents(t, c, 1, evs)
		applyStepEvents(t, c, 1, evs) // redelivered before test.end
		end := tcJSON(t, run, exec, test, 0, common.TestStatus_PASSED, true)
		if err := c.handleTestEnd(meta(900, 1), end); err != nil {
			t.Fatal(err)
		}
		first, _ := s.attemptSteps(t, run, exec, test, 0)
		assertStepsMatch(t, first, evs)

		// Redelivered test.end after the delete: nothing buffered, steps stay.
		if err := c.handleTestEnd(meta(900, 1), end); err != nil {
			t.Fatal(err)
		}
		again, at := s.attemptSteps(t, run, exec, test, 0)
		if !jsonEqual(t, first, again) || at.StepsCount == 0 {
			t.Fatalf("steps changed by a redelivered test.end (count %d)", at.StepsCount)
		}

		// Everything redelivered after the delete (a late redelivery burst) rewrites the same steps.
		applyStepEvents(t, c, 1, evs)
		if err := c.handleTestEnd(meta(900, 1), end); err != nil {
			t.Fatal(err)
		}
		last, _ := s.attemptSteps(t, run, exec, test, 0)
		if !jsonEqual(t, first, last) || s.buffered(t, run, exec, test, 0) {
			t.Fatal("redelivery burst changed the steps or left documents behind")
		}
	})

	t.Run("crash between PostgreSQL commit and Mongo delete", func(t *testing.T) {
		const run, test = "run-crash", "t-1"
		evs := numberFrom(chainEvents(run, exec, test, 1, 25, 5), 10)
		crashing := s.consumer(crashBeforeDelete{s.mongo})
		applyStepEvents(t, crashing, 4, evs)
		end := tcJSON(t, run, exec, test, 1, common.TestStatus_FAILED, true)
		if err := crashing.handleTestEnd(meta(300, 4), end); err == nil {
			t.Fatal("the simulated crash did not surface")
		}
		committed, _ := s.attemptSteps(t, run, exec, test, 1)
		assertStepsMatch(t, committed, evs)
		if !s.buffered(t, run, exec, test, 1) {
			t.Fatal("documents must survive until the delete")
		}

		healthy := s.consumer(nil)
		if err := healthy.handleTestEnd(meta(300, 4), end); err != nil {
			t.Fatal(err)
		}
		redone, _ := s.attemptSteps(t, run, exec, test, 1)
		if !jsonEqual(t, committed, redone) || s.buffered(t, run, exec, test, 1) {
			t.Fatal("redelivered test.end must rewrite the same JSON and delete the documents")
		}
	})

	t.Run("attempts keep separate step trees", func(t *testing.T) {
		c := s.consumer(nil)
		const run, test = "run-attempts", "t-1"
		first := numberFrom(chainEvents(run, exec, test, 0, 6, 3), 10)
		second := numberFrom(chainEvents(run, exec, test, 1, 4, 2), 100)
		applyStepEvents(t, c, 5, first)
		applyStepEvents(t, c, 5, second)
		if err := c.handleTestEnd(meta(200, 5), tcJSON(t, run, exec, test, 0, common.TestStatus_FAILED, true)); err != nil {
			t.Fatal(err)
		}
		if err := c.handleTestEnd(meta(300, 5), tcJSON(t, run, exec, test, 1, common.TestStatus_PASSED, true)); err != nil {
			t.Fatal(err)
		}
		raw0, _ := s.attemptSteps(t, run, exec, test, 0)
		raw1, _ := s.attemptSteps(t, run, exec, test, 1)
		if n, _ := assertStepsMatch(t, raw0, first); n != 6 {
			t.Fatalf("attempt 0 steps = %d", n)
		}
		if n, _ := assertStepsMatch(t, raw1, second); n != 4 {
			t.Fatalf("attempt 1 steps = %d", n)
		}
	})

	t.Run("legacy buffer and per-step documents are merged by step id", func(t *testing.T) {
		const run, test = "run-legacy", "t-1"
		c := s.consumer(nil)
		started := time.Now()
		if err := s.mongo.SyncActiveTestSteps(ctx, run, exec, test, 0, &started); err != nil {
			t.Fatal(err)
		}
		for _, step := range []*m.StepDocument{
			{ID: "L1", Title: "legacy-1", Status: "RUNNING"},
			{ID: "L2", Title: "legacy-2-old", Status: "RUNNING"},
		} {
			if err := s.mongo.UpsertStepBegin(ctx, run, exec, step, test, 0); err != nil {
				t.Fatal(err)
			}
		}
		legacyDocs := func() int64 {
			n, err := s.conn.LiveStepBuffersCollection().CountDocuments(ctx, map[string]any{})
			if err != nil {
				t.Fatal(err)
			}
			return n
		}
		before := legacyDocs()

		// Events of the legacy subject scheme use the per-step path and never write a legacy document.
		evs := []stepEv{
			{begin: true, seq: 100, step: mkStep(run, exec, test, 0, "N1", "L1", common.TestStatus_RUNNING)},
			{begin: true, seq: 101, step: mkStep(run, exec, test, 0, "L2", "", common.TestStatus_RUNNING)},
			{seq: 102, step: mkStep(run, exec, test, 0, "L2", "", common.TestStatus_FAILED)},
		}
		evs[1].step.Title = "legacy-2-new"
		applyStepEvents(t, c, LegacyPartition, evs)
		if after := legacyDocs(); after != before {
			t.Fatalf("legacy documents %d -> %d: legacy-subject events must not write legacy documents", before, after)
		}

		if err := c.handleTestEnd(meta(200, LegacyPartition), tcJSON(t, run, exec, test, 0, common.TestStatus_FAILED, true)); err != nil {
			t.Fatal(err)
		}
		raw, _ := s.attemptSteps(t, run, exec, test, 0)
		var got []*m.StepDocument
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Fatal(err)
		}
		byID := map[string]*m.StepDocument{}
		var index func([]*m.StepDocument)
		index = func(ss []*m.StepDocument) {
			for _, st := range ss {
				byID[st.ID] = st
				index(st.Steps)
			}
		}
		index(got)
		if len(byID) != 3 || byID["L1"] == nil || byID["L2"] == nil || byID["N1"] == nil {
			t.Fatalf("merged steps = %s", raw)
		}
		if len(byID["L1"].Steps) != 1 || byID["L1"].Steps[0].ID != "N1" || byID["L1"].Title != "legacy-1" {
			t.Fatalf("L1 = %+v", byID["L1"])
		}
		if byID["L2"].Title != "legacy-2-new" || byID["L2"].Status != "FAILED" {
			t.Fatalf("L2 = %+v (the per-step document must win)", byID["L2"])
		}
		if s.buffered(t, run, exec, test, 0) || legacyDocs() != before-1 {
			t.Fatal("legacy document was not deleted with the flush")
		}
	})

	t.Run("2000 steps", func(t *testing.T) {
		heavyLifecycle(t, s, "run-2k", 2000, 30)
	})

	t.Run("20000 steps at depth 30", func(t *testing.T) {
		if testing.Short() {
			t.Skip("heavy: skipped with -short")
		}
		heavyLifecycle(t, s, "run-20k", 20000, 30)
	})
}

func heavyLifecycle(t *testing.T, s *realStores, run string, n, depth int) {
	t.Helper()
	const exec, test = "exec-1", "t-heavy"
	c := s.consumer(nil)
	evs := numberFrom(chainEvents(run, exec, test, 0, n, depth), 1000)
	started := time.Now()
	applyStepEvents(t, c, 3, evs)
	t.Logf("%d step events handled in %s", len(evs), time.Since(started).Round(time.Millisecond))

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	endCtx := WithEventMeta(ctx, EventMeta{StreamSeq: uint64(1000 + len(evs)), Delivered: 1, Partition: 3})
	started = time.Now()
	if err := c.handleTestEnd(endCtx, tcJSON(t, run, exec, test, 0, common.TestStatus_PASSED, true)); err != nil {
		t.Fatal(err)
	}
	t.Logf("test.end flush of %d steps in %s", n, time.Since(started).Round(time.Millisecond))

	raw, at := s.attemptSteps(t, run, exec, test, 0)
	total, deepest := assertStepsMatch(t, raw, evs)
	if total != n || deepest != depth {
		t.Fatalf("steps=%d depth=%d, want %d and %d", total, deepest, n, depth)
	}
	wantRoots := (n + depth - 1) / depth
	if int(at.StepsCount) != wantRoots {
		t.Fatalf("steps_count = %d, want %d", at.StepsCount, wantRoots)
	}
	var roundTrip []*m.StepDocument
	if err := json.Unmarshal(raw, &roundTrip); err != nil {
		t.Fatal(err)
	}
	if _, err := json.Marshal(roundTrip); err != nil {
		t.Fatal(err)
	}
	if s.buffered(t, run, exec, test, 0) {
		t.Fatal("step documents left behind")
	}
}

func jsonEqual(t testing.TB, a, b []byte) bool {
	t.Helper()
	var strip func(v any) any
	strip = func(v any) any {
		switch x := v.(type) {
		case map[string]any:
			delete(x, "createdAt") // wall-clock stamps differ between rewrites
			delete(x, "updatedAt")
			for k, e := range x {
				x[k] = strip(e)
			}
		case []any:
			for i, e := range x {
				x[i] = strip(e)
			}
		}
		return v
	}
	var x, y any
	if err := json.Unmarshal(a, &x); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &y); err != nil {
		t.Fatal(err)
	}
	ax, _ := json.Marshal(strip(x))
	by, _ := json.Marshal(strip(y))
	return string(ax) == string(by)
}

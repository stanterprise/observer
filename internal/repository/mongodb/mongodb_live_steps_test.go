package mongodb

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	m "github.com/stanterprise/observer/internal/models"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/bson/primitive"
)

func TestLiveStepKeyBufferKey(t *testing.T) {
	tests := []struct {
		name string
		key  LiveStepKey
		want string
	}{
		{"with execution", LiveStepKey{RunID: "r1", ExecutionID: "e1", TestID: "t1", AttemptIndex: 0}, "r1:execution:e1:t1:a0"},
		{"without execution", LiveStepKey{RunID: "r1", TestID: "t1", AttemptIndex: 2}, "r1:t1:a2"},
		{"escapes dots and dollars", LiveStepKey{RunID: "r1", ExecutionID: "e1", TestID: "a.b$c", AttemptIndex: 1}, "r1:execution:e1:a%2Eb%24c:a1"},
		{"attempts get their own buffer", LiveStepKey{RunID: "r1", ExecutionID: "e1", TestID: "t1", AttemptIndex: 7}, "r1:execution:e1:t1:a7"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.key.BufferKey(); got != tt.want {
				t.Fatalf("BufferKey() = %q, want %q", got, tt.want)
			}
			legacy := liveStepBufferID(tt.key.RunID, tt.key.ExecutionID, tt.key.TestID)
			if !strings.HasPrefix(tt.key.BufferKey(), legacy+":a") {
				t.Fatalf("BufferKey() %q must extend the legacy id %q with the attempt", tt.key.BufferKey(), legacy)
			}
		})
	}
}

func TestLiveStepKeyValidate(t *testing.T) {
	tests := []struct {
		name    string
		key     LiveStepKey
		wantErr bool
	}{
		{"valid", LiveStepKey{RunID: "r", TestID: "t"}, false},
		{"missing run", LiveStepKey{TestID: "t"}, true},
		{"missing test", LiveStepKey{RunID: "r"}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.key.validate()
			if (err != nil) != tt.wantErr {
				t.Fatalf("validate() error = %v, wantErr %v", err, tt.wantErr)
			}
			if err != nil && !errors.Is(err, ErrInvalidArgument) {
				t.Fatalf("validate() error %v must wrap ErrInvalidArgument", err)
			}
		})
	}
}

func TestLiveStepOrdinal(t *testing.T) {
	if got, err := liveStepOrdinal(42); err != nil || got != 42 {
		t.Fatalf("liveStepOrdinal(42) = %d, %v", got, err)
	}
	if _, err := liveStepOrdinal(1 << 63); !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("liveStepOrdinal(1<<63) error = %v, want ErrInvalidArgument", err)
	}
}

func operatorDoc(t *testing.T, update bson.D, operator string) bson.D {
	t.Helper()
	for _, element := range update {
		if element.Key == operator {
			doc, ok := element.Value.(bson.D)
			if !ok {
				t.Fatalf("operator %s is %T, want bson.D", operator, element.Value)
			}
			return doc
		}
	}
	return nil
}

func docKeys(doc bson.D) []string {
	keys := make([]string, 0, len(doc))
	for _, element := range doc {
		keys = append(keys, element.Key)
	}
	sort.Strings(keys)
	return keys
}

func docValue(doc bson.D, key string) (interface{}, bool) {
	for _, element := range doc {
		if element.Key == key {
			return element.Value, true
		}
	}
	return nil, false
}

// assertNoPathConflicts fails when a field appears in two update operators,
// which MongoDB rejects ("would create a conflict").
func assertNoPathConflicts(t *testing.T, update bson.D) {
	t.Helper()
	seen := map[string]string{}
	for _, operator := range update {
		fields, ok := operator.Value.(bson.D)
		if !ok {
			t.Fatalf("operator %s is %T, want bson.D", operator.Key, operator.Value)
		}
		for _, field := range fields {
			if previous, dup := seen[field.Key]; dup {
				t.Fatalf("field %q is in both %s and %s", field.Key, previous, operator.Key)
			}
			seen[field.Key] = operator.Key
		}
	}
}

// storedDocument simulates the document MongoDB inserts for an upsert, by
// applying $setOnInsert, $min and $set to an empty document, then decodes it
// like the flush does. It guards the builders against drifting from the model's
// bson tags.
func storedDocument(t *testing.T, update liveStepUpdate) m.LiveStepDocument {
	t.Helper()
	flat := bson.D{}
	for _, operator := range []string{"$setOnInsert", "$min", "$set"} {
		flat = append(flat, operatorDoc(t, update.update, operator)...)
	}
	for _, element := range update.filter {
		flat = append(flat, element)
	}
	raw, err := bson.Marshal(flat)
	if err != nil {
		t.Fatalf("marshal simulated document: %v", err)
	}
	var doc m.LiveStepDocument
	if err := bson.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("unmarshal simulated document: %v", err)
	}
	return doc
}

func TestBuildLiveStepBeginUpdate(t *testing.T) {
	now := time.Date(2025, 1, 2, 3, 4, 5, 0, time.UTC)
	ttlAt := now.Add(15 * time.Minute)
	start := now.Add(-time.Second)
	zero := int64(0)

	t.Run("full payload", func(t *testing.T) {
		step := &m.StepDocument{
			ID: "s1", ParentStepID: "p1", Title: "click", Description: "d", StartTime: &start, Type: "action",
			Metadata: map[string]interface{}{"z": "1", "a": "2"}, Tags: []string{"x"}, WorkerIndex: "w0", Status: "RUNNING",
			Category: "pw:api", Location: "a.ts:1", Error: "boom", Errors: []string{"e1"}, Duration: &zero,
			Attachments: []map[string]interface{}{{"name": "n", "size": 3}},
		}
		update := buildLiveStepBeginUpdate("bk", step, 9, now, ttlAt)
		assertNoPathConflicts(t, update.update)

		if id, _ := docValue(update.filter, "_id"); id != "bk#s1" {
			t.Fatalf("filter _id = %v, want bk#s1", id)
		}
		if got := docKeys(operatorDoc(t, update.update, "$setOnInsert")); !reflect.DeepEqual(got, []string{"b", "ca", "sid"}) {
			t.Fatalf("$setOnInsert keys = %v", got)
		}
		if got, _ := docValue(operatorDoc(t, update.update, "$min"), "o"); got != int64(9) {
			t.Fatalf("$min o = %v (%T), want int64(9)", got, got)
		}

		doc := storedDocument(t, update)
		if doc.ID != "bk#s1" || doc.BufferKey != "bk" || doc.StepID != "s1" || doc.ParentStepID != "p1" || doc.Ordinal != 9 {
			t.Fatalf("identity fields wrong: %+v", doc)
		}
		if !doc.Begun || doc.Ended {
			t.Fatalf("begun/ended = %v/%v, want true/false", doc.Begun, doc.Ended)
		}
		if doc.Title != "click" || doc.Description != "d" || doc.Type != "action" || doc.WorkerIndex != "w0" ||
			doc.Category != "pw:api" || doc.Location != "a.ts:1" || doc.BeginStatus != "RUNNING" || doc.BeginError != "boom" {
			t.Fatalf("begin string fields wrong: %+v", doc)
		}
		if doc.StartTime == nil || !doc.StartTime.Equal(start) {
			t.Fatalf("start time = %v, want %v", doc.StartTime, start)
		}
		if doc.BeginDuration == nil || *doc.BeginDuration != 0 {
			t.Fatalf("begin duration = %v, want pointer to 0", doc.BeginDuration)
		}
		if len(doc.BeginMetadata) != 2 || doc.BeginMetadata[0].Key != "a" || doc.BeginMetadata[1].Key != "z" {
			t.Fatalf("metadata must be stored sorted by key, got %+v", doc.BeginMetadata)
		}
		if !reflect.DeepEqual(doc.Tags, []string{"x"}) || !reflect.DeepEqual(doc.BeginErrors, []string{"e1"}) || len(doc.BeginAttachments) != 1 {
			t.Fatalf("slice fields wrong: %+v", doc)
		}
		if !doc.CreatedAt.Equal(now) || !doc.UpdatedAt.Equal(now) || !doc.TTLAt.Equal(ttlAt) {
			t.Fatalf("timestamps wrong: ca=%v ua=%v ttl=%v", doc.CreatedAt, doc.UpdatedAt, doc.TTLAt)
		}
	})

	t.Run("empty fields are not written", func(t *testing.T) {
		update := buildLiveStepBeginUpdate("bk", &m.StepDocument{ID: "s1"}, 1, now, ttlAt)
		assertNoPathConflicts(t, update.update)
		want := []string{"bs", "p", "ttl_at", "ua"}
		if got := docKeys(operatorDoc(t, update.update, "$set")); !reflect.DeepEqual(got, want) {
			t.Fatalf("$set keys = %v, want %v (empty fields must not erase data)", got, want)
		}
	})
}

func TestBuildLiveStepEndUpdate(t *testing.T) {
	now := time.Date(2025, 1, 2, 3, 4, 5, 0, time.UTC)
	ttlAt := now.Add(15 * time.Minute)
	dur := int64(1500)

	t.Run("full payload", func(t *testing.T) {
		end := LiveStepEnd{
			StepID: "s1", ParentStepID: "p1", Status: "passed", Metadata: map[string]interface{}{"k": "v"},
			Error: "bad", Errors: []string{"e"}, Duration: &dur, Attachments: []map[string]interface{}{{"name": "n"}},
		}
		update := buildLiveStepEndUpdate("bk", end, 12, now, ttlAt)
		assertNoPathConflicts(t, update.update)

		doc := storedDocument(t, update)
		if doc.ID != "bk#s1" || doc.BufferKey != "bk" || doc.StepID != "s1" || doc.Ordinal != 12 {
			t.Fatalf("identity fields wrong: %+v", doc)
		}
		if doc.Begun || !doc.Ended {
			t.Fatalf("begun/ended = %v/%v, want false/true", doc.Begun, doc.Ended)
		}
		if doc.ParentStepID != "p1" {
			t.Fatalf("parent hint = %q, want p1 on insert", doc.ParentStepID)
		}
		if doc.EndStatus != "passed" || doc.EndError != "bad" || !reflect.DeepEqual(doc.EndErrors, []string{"e"}) ||
			doc.EndDuration == nil || *doc.EndDuration != 1500 || len(doc.EndMetadata) != 1 || len(doc.EndAttachments) != 1 {
			t.Fatalf("end fields wrong: %+v", doc)
		}
		// The end half must never touch the begin half's fields.
		set := docKeys(operatorDoc(t, update.update, "$set"))
		for _, begin := range []string{"bs", "p", "ti", "bst", "bmd", "berr", "berrs", "batt", "bdur"} {
			for _, field := range set {
				if field == begin {
					t.Fatalf("end $set must not write begin field %q", begin)
				}
			}
		}
	})

	t.Run("parent hint only on insert and never a self parent", func(t *testing.T) {
		withHint := buildLiveStepEndUpdate("bk", LiveStepEnd{StepID: "s1", ParentStepID: "p1"}, 1, now, ttlAt)
		if _, ok := docValue(operatorDoc(t, withHint.update, "$set"), "p"); ok {
			t.Fatal("parent hint must be in $setOnInsert, not $set")
		}
		if got, _ := docValue(operatorDoc(t, withHint.update, "$setOnInsert"), "p"); got != "p1" {
			t.Fatalf("$setOnInsert p = %v, want p1", got)
		}
		self := buildLiveStepEndUpdate("bk", LiveStepEnd{StepID: "s1", ParentStepID: "s1"}, 1, now, ttlAt)
		if _, ok := docValue(operatorDoc(t, self.update, "$setOnInsert"), "p"); ok {
			t.Fatal("self parent hint must not be stored")
		}
	})
}

func TestStepFromLiveDocument(t *testing.T) {
	key := LiveStepKey{RunID: "run", ExecutionID: "exec", TestID: "test", AttemptIndex: 3}
	zero, five, nine := int64(0), int64(5), int64(9)

	tests := []struct {
		name string
		doc  m.LiveStepDocument
		want func(*testing.T, *m.StepDocument)
	}{
		{
			name: "identity comes from the key",
			doc:  m.LiveStepDocument{StepID: "s", ParentStepID: "p", Title: "t"},
			want: func(t *testing.T, s *m.StepDocument) {
				if s.ID != "s" || s.ParentStepID != "p" || s.RunID != "run" || s.ExecutionID != "exec" || s.TestCaseRunID != "test" || s.RetryIndex != 3 {
					t.Fatalf("identity wrong: %+v", s)
				}
			},
		},
		{
			name: "end status error errors attachments win over begin",
			doc: m.LiveStepDocument{
				StepID: "s", BeginStatus: "RUNNING", EndStatus: "passed", BeginError: "b", EndError: "e",
				BeginErrors: []string{"b"}, EndErrors: []string{"e1", "e2"},
				BeginAttachments: []map[string]interface{}{{"n": "b"}}, EndAttachments: []map[string]interface{}{{"n": "e"}},
			},
			want: func(t *testing.T, s *m.StepDocument) {
				if s.Status != "passed" || s.Error != "e" || !reflect.DeepEqual(s.Errors, []string{"e1", "e2"}) || s.Attachments[0]["n"] != "e" {
					t.Fatalf("end must win: %+v", s)
				}
			},
		},
		{
			name: "begin values survive an empty end",
			doc: m.LiveStepDocument{
				StepID: "s", BeginStatus: "RUNNING", BeginError: "b", BeginErrors: []string{"b"},
				BeginAttachments: []map[string]interface{}{{"n": "b"}}, BeginDuration: &five, Ended: true,
			},
			want: func(t *testing.T, s *m.StepDocument) {
				if s.Status != "RUNNING" || s.Error != "b" || len(s.Errors) != 1 || len(s.Attachments) != 1 || s.Duration == nil || *s.Duration != 5 {
					t.Fatalf("begin values lost: %+v", s)
				}
			},
		},
		{
			name: "end duration of zero overrides the begin duration",
			doc:  m.LiveStepDocument{StepID: "s", BeginDuration: &nine, EndDuration: &zero},
			want: func(t *testing.T, s *m.StepDocument) {
				if s.Duration == nil || *s.Duration != 0 {
					t.Fatalf("duration = %v, want pointer to 0", s.Duration)
				}
			},
		},
		{
			name: "metadata is merged by key with end winning",
			doc: m.LiveStepDocument{
				StepID:        "s",
				BeginMetadata: []m.LiveStepMetaEntry{{Key: "a", Value: "1"}, {Key: "b", Value: "begin"}},
				EndMetadata:   []m.LiveStepMetaEntry{{Key: "b", Value: "end"}, {Key: "c", Value: "3"}},
			},
			want: func(t *testing.T, s *m.StepDocument) {
				want := map[string]interface{}{"a": "1", "b": "end", "c": "3"}
				if !reflect.DeepEqual(s.Metadata, want) {
					t.Fatalf("metadata = %v, want %v", s.Metadata, want)
				}
			},
		},
		{
			name: "no metadata stays nil",
			doc:  m.LiveStepDocument{StepID: "s"},
			want: func(t *testing.T, s *m.StepDocument) {
				if s.Metadata != nil {
					t.Fatalf("metadata = %v, want nil", s.Metadata)
				}
			},
		},
		{
			name: "end only step is kept as a partial step",
			doc:  m.LiveStepDocument{StepID: "s", Ended: true, EndStatus: "failed", EndDuration: &five},
			want: func(t *testing.T, s *m.StepDocument) {
				if s.ID != "s" || s.Status != "failed" || s.Duration == nil || *s.Duration != 5 || s.Title != "" {
					t.Fatalf("partial step wrong: %+v", s)
				}
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			doc := tt.doc
			tt.want(t, stepFromLiveDocument(key, &doc))
		})
	}
}

func TestNormalizeBSONValue(t *testing.T) {
	input := primitive.D{
		{Key: "name", Value: "x"},
		{Key: "list", Value: primitive.A{int32(1), primitive.D{{Key: "deep", Value: true}}}},
		{Key: "m", Value: primitive.M{"k": primitive.D{{Key: "d", Value: "v"}}}},
	}
	want := map[string]interface{}{
		"name": "x",
		"list": []interface{}{int32(1), map[string]interface{}{"deep": true}},
		"m":    map[string]interface{}{"k": map[string]interface{}{"d": "v"}},
	}
	if got := normalizeBSONValue(input); !reflect.DeepEqual(got, want) {
		t.Fatalf("normalizeBSONValue() = %#v, want %#v", got, want)
	}
	if got := normalizeBSONValue("plain"); got != "plain" {
		t.Fatalf("scalars must pass through, got %v", got)
	}
	empty, ok := normalizeBSONValue(primitive.A{}).([]interface{})
	if !ok || empty == nil || len(empty) != 0 {
		t.Fatalf("an empty array must stay an empty, non-nil slice, got %#v", empty)
	}
}

func step(id, parent string) *m.StepDocument {
	return &m.StepDocument{ID: id, ParentStepID: parent}
}

func TestStepTree(t *testing.T) {
	ids := func(steps []*m.StepDocument) []string {
		out := make([]string, 0, len(steps))
		for _, s := range steps {
			out = append(out, s.ID)
		}
		return out
	}

	t.Run("children attach in begin order", func(t *testing.T) {
		tree := newStepTree(0)
		for _, s := range []*m.StepDocument{step("root", ""), step("a", "root"), step("b", "root"), step("a1", "a"), step("c", "root")} {
			tree.add(s)
		}
		if got := ids(tree.roots); !reflect.DeepEqual(got, []string{"root"}) {
			t.Fatalf("roots = %v", got)
		}
		if got := ids(tree.byID["root"].Steps); !reflect.DeepEqual(got, []string{"a", "b", "c"}) {
			t.Fatalf("root children = %v", got)
		}
		if got := ids(tree.byID["a"].Steps); !reflect.DeepEqual(got, []string{"a1"}) {
			t.Fatalf("a children = %v", got)
		}
	})

	t.Run("missing parent becomes a root", func(t *testing.T) {
		tree := newStepTree(0)
		tree.add(step("orphan", "ghost"))
		tree.add(step("child", "orphan"))
		if got := ids(tree.roots); !reflect.DeepEqual(got, []string{"orphan"}) {
			t.Fatalf("roots = %v, want only orphan", got)
		}
		if tree.byID["orphan"].ParentStepID != "ghost" {
			t.Fatal("the original parent id must be preserved on a promoted root")
		}
		if got := ids(tree.byID["orphan"].Steps); !reflect.DeepEqual(got, []string{"child"}) {
			t.Fatalf("orphan children = %v", got)
		}
	})

	t.Run("child that begins before its parent stays a root", func(t *testing.T) {
		tree := newStepTree(0)
		tree.add(step("child", "late"))
		tree.add(step("late", ""))
		if got := ids(tree.roots); !reflect.DeepEqual(got, []string{"child", "late"}) {
			t.Fatalf("roots = %v, want [child late] (never re-parented, like the legacy buffer)", got)
		}
	})

	t.Run("self parent is a root and creates no cycle", func(t *testing.T) {
		tree := newStepTree(0)
		tree.add(step("loop", "loop"))
		if got := ids(tree.roots); !reflect.DeepEqual(got, []string{"loop"}) {
			t.Fatalf("roots = %v", got)
		}
		if len(tree.byID["loop"].Steps) != 0 {
			t.Fatal("a self-parented step must not contain itself")
		}
	})

	t.Run("cycles in the data cannot form", func(t *testing.T) {
		// a names b as its parent and b names a: whichever is seen first is a
		// root (its parent is unknown), the other attaches to it, so the result
		// is a plain tree rather than a loop.
		tree := newStepTree(0)
		tree.add(step("a", "b"))
		tree.add(step("b", "a"))
		if got := ids(tree.roots); !reflect.DeepEqual(got, []string{"a"}) {
			t.Fatalf("roots = %v, want [a]", got)
		}
		if got := ids(tree.byID["a"].Steps); !reflect.DeepEqual(got, []string{"b"}) {
			t.Fatalf("a children = %v, want [b]", got)
		}
		if len(tree.byID["b"].Steps) != 0 {
			t.Fatal("b must not contain a: that would be a cycle")
		}
		if got := countSteps(tree.roots); got != 2 {
			t.Fatalf("countSteps = %d, want 2 (a cycle would loop or lose steps)", got)
		}
	})

	t.Run("very deep chain needs no recursion", func(t *testing.T) {
		const depth = 100_000
		tree := newStepTree(depth)
		parent := ""
		for i := 0; i < depth; i++ {
			id := fmt.Sprintf("s%d", i)
			tree.add(step(id, parent))
			parent = id
		}
		if len(tree.roots) != 1 {
			t.Fatalf("roots = %d, want 1", len(tree.roots))
		}
		if got := countSteps(tree.roots); got != depth {
			t.Fatalf("countSteps = %d, want %d", got, depth)
		}
	})
}

func TestStepTreeSeedAndOverlay(t *testing.T) {
	created := time.Date(2024, 5, 6, 7, 8, 9, 0, time.UTC)
	legacyChild := &m.StepDocument{ID: "child", ParentStepID: "root", Title: "legacy title", Status: "RUNNING", CreatedAt: created, Metadata: map[string]interface{}{"a": "1"}}
	legacyRoot := &m.StepDocument{ID: "root", Title: "root", Steps: []*m.StepDocument{legacyChild}}

	tree := newStepTree(4)
	tree.seed([]*m.StepDocument{legacyRoot, nil})

	// The per-step document for an existing step merges into the legacy node.
	dur := int64(7)
	tree.add(&m.StepDocument{
		ID: "child", ParentStepID: "root", Status: "passed", Duration: &dur,
		Metadata: map[string]interface{}{"b": "2"}, CreatedAt: created.Add(time.Hour),
	})
	// A new step attaches under a legacy parent, and under a step that was only
	// overlaid.
	tree.add(&m.StepDocument{ID: "new", ParentStepID: "root"})
	tree.add(&m.StepDocument{ID: "grandchild", ParentStepID: "child"})

	if len(tree.roots) != 1 || tree.roots[0] != legacyRoot {
		t.Fatalf("roots = %+v, want the legacy root only", tree.roots)
	}
	if len(legacyRoot.Steps) != 2 || legacyRoot.Steps[0] != legacyChild || legacyRoot.Steps[1].ID != "new" {
		t.Fatalf("root children wrong: %+v", legacyRoot.Steps)
	}
	if legacyChild.Title != "legacy title" {
		t.Fatalf("empty per-step fields must not erase legacy data, title = %q", legacyChild.Title)
	}
	if legacyChild.Status != "passed" || legacyChild.Duration == nil || *legacyChild.Duration != 7 {
		t.Fatalf("per-step fields must win: %+v", legacyChild)
	}
	if !reflect.DeepEqual(legacyChild.Metadata, map[string]interface{}{"a": "1", "b": "2"}) {
		t.Fatalf("metadata = %v, want union", legacyChild.Metadata)
	}
	if !legacyChild.CreatedAt.Equal(created) {
		t.Fatalf("createdAt = %v, want the legacy creation time", legacyChild.CreatedAt)
	}
	if len(legacyChild.Steps) != 1 || legacyChild.Steps[0].ID != "grandchild" {
		t.Fatalf("child children = %+v", legacyChild.Steps)
	}
	if got := countSteps(tree.roots); got != 4 {
		t.Fatalf("countSteps = %d, want 4", got)
	}
}

func TestFlushGate(t *testing.T) {
	waitFor := func(t *testing.T, what string, cond func() bool) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for !cond() {
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for %s", what)
			}
			time.Sleep(time.Millisecond)
		}
	}

	t.Run("limits holders and counts waiters", func(t *testing.T) {
		gate := newFlushGate(2)
		ctx := context.Background()
		r1, err := gate.acquire(ctx)
		if err != nil {
			t.Fatal(err)
		}
		r2, err := gate.acquire(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if gate.holders() != 2 || gate.waiting() != 0 {
			t.Fatalf("holders=%d waiting=%d, want 2/0", gate.holders(), gate.waiting())
		}

		acquired := make(chan func(), 1)
		go func() {
			release, err := gate.acquire(ctx)
			if err != nil {
				t.Errorf("blocked acquire failed: %v", err)
			}
			acquired <- release
		}()
		waitFor(t, "a waiter", func() bool { return gate.waiting() == 1 })
		select {
		case <-acquired:
			t.Fatal("third acquire must block while two slots are held")
		case <-time.After(20 * time.Millisecond):
		}

		r1()
		release3 := <-acquired
		if gate.waiting() != 0 || gate.holders() != 2 {
			t.Fatalf("holders=%d waiting=%d, want 2/0", gate.holders(), gate.waiting())
		}
		r2()
		release3()
		if gate.holders() != 0 {
			t.Fatalf("holders = %d, want 0", gate.holders())
		}
	})

	t.Run("a blocked waiter respects ctx cancellation", func(t *testing.T) {
		gate := newFlushGate(1)
		release, err := gate.acquire(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		defer release()

		ctx, cancel := context.WithCancel(context.Background())
		result := make(chan error, 1)
		go func() {
			_, err := gate.acquire(ctx)
			result <- err
		}()
		waitFor(t, "a waiter", func() bool { return gate.waiting() == 1 })
		cancel()
		if err := <-result; !errors.Is(err, context.Canceled) {
			t.Fatalf("acquire error = %v, want context.Canceled", err)
		}
		if gate.waiting() != 0 {
			t.Fatalf("waiting = %d after cancel, want 0", gate.waiting())
		}
		if gate.holders() != 1 {
			t.Fatalf("holders = %d, want the original holder only", gate.holders())
		}
	})

	t.Run("an already cancelled ctx never takes a slot", func(t *testing.T) {
		gate := newFlushGate(1)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if _, err := gate.acquire(ctx); !errors.Is(err, context.Canceled) {
			t.Fatalf("acquire error = %v, want context.Canceled", err)
		}
		if gate.holders() != 0 {
			t.Fatalf("holders = %d, want 0", gate.holders())
		}
	})

	t.Run("release is idempotent", func(t *testing.T) {
		gate := newFlushGate(1)
		release, err := gate.acquire(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		release()
		release()
		// A second release must not free a slot it does not own.
		first, err := gate.acquire(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		release()
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancel()
		if _, err := gate.acquire(ctx); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("slot must still be held, acquire error = %v", err)
		}
		first()
	})

	t.Run("concurrent holders never exceed the limit", func(t *testing.T) {
		const limit = 3
		gate := newFlushGate(limit)
		var (
			mu        sync.Mutex
			current   int
			maxActive int
			wg        sync.WaitGroup
		)
		for i := 0; i < 50; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				release, err := gate.acquire(context.Background())
				if err != nil {
					t.Errorf("acquire: %v", err)
					return
				}
				mu.Lock()
				current++
				if current > maxActive {
					maxActive = current
				}
				mu.Unlock()
				time.Sleep(time.Millisecond)
				mu.Lock()
				current--
				mu.Unlock()
				release()
			}()
		}
		wg.Wait()
		if maxActive > limit {
			t.Fatalf("max concurrent holders = %d, want <= %d", maxActive, limit)
		}
		if gate.holders() != 0 || gate.waiting() != 0 {
			t.Fatalf("holders=%d waiting=%d, want 0/0", gate.holders(), gate.waiting())
		}
	})
}

func TestRefreshLimiter(t *testing.T) {
	base := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	interval := 5 * time.Minute

	t.Run("at most once per interval per key", func(t *testing.T) {
		limiter := newRefreshLimiter(interval, 100)
		if !limiter.allow("a", base) {
			t.Fatal("first call for a key must be allowed")
		}
		if limiter.allow("a", base.Add(interval-time.Second)) {
			t.Fatal("a second call inside the interval must be rejected")
		}
		if !limiter.allow("b", base.Add(time.Second)) {
			t.Fatal("another key is limited independently")
		}
		if !limiter.allow("a", base.Add(interval)) {
			t.Fatal("a call after the interval must be allowed")
		}
		if limiter.allow("a", base.Add(interval+time.Second)) {
			t.Fatal("the interval restarts at the last allowed call")
		}
	})

	t.Run("forget makes the key refreshable again", func(t *testing.T) {
		limiter := newRefreshLimiter(interval, 100)
		limiter.allow("a", base)
		limiter.forget("a")
		if !limiter.allow("a", base.Add(time.Second)) {
			t.Fatal("a forgotten key must be allowed")
		}
		if limiter.size() != 1 {
			t.Fatalf("size = %d, want 1", limiter.size())
		}
	})

	t.Run("stale keys are purged so finished tests do not leak", func(t *testing.T) {
		limiter := newRefreshLimiter(interval, maxRefreshLimiterKeys)
		for i := 0; i < 100_000; i++ {
			if !limiter.allow(fmt.Sprintf("run:test-%d:a0", i), base) {
				t.Fatalf("distinct key %d was rejected", i)
			}
		}
		if limiter.size() != 100_000 {
			t.Fatalf("size = %d, want 100000 live keys", limiter.size())
		}
		// Every tracked test is now older than the interval, as if all those
		// tests had finished; the next call purges them.
		if !limiter.allow("fresh", base.Add(interval+time.Second)) {
			t.Fatal("fresh key must be allowed")
		}
		if size := limiter.size(); size != 1 {
			t.Fatalf("size = %d after the purge, want 1", size)
		}
	})

	t.Run("hard cap bounds the map when every key is live", func(t *testing.T) {
		const maxKeys = 1000
		limiter := newRefreshLimiter(interval, maxKeys)
		for i := 0; i < 100_000; i++ {
			limiter.allow(fmt.Sprintf("run:test-%d:a0", i), base)
		}
		if size := limiter.size(); size > maxKeys {
			t.Fatalf("size = %d, want <= %d", size, maxKeys)
		}
	})

	t.Run("safe for concurrent use", func(t *testing.T) {
		limiter := newRefreshLimiter(interval, 100)
		var wg sync.WaitGroup
		for g := 0; g < 8; g++ {
			wg.Add(1)
			go func(g int) {
				defer wg.Done()
				for i := 0; i < 500; i++ {
					key := fmt.Sprintf("k%d", i%20)
					limiter.allow(key, base.Add(time.Duration(i)*time.Millisecond))
					if i%7 == 0 {
						limiter.forget(key)
					}
				}
			}(g)
		}
		wg.Wait()
	})
}

func TestOptionsFromEnv(t *testing.T) {
	t.Run("defaults", func(t *testing.T) {
		t.Setenv(EnvHeavyFlushConcurrency, "")
		t.Setenv("MONGO_STEP_BUFFER_TTL", "")
		opts, err := OptionsFromEnv(nil)
		if err != nil {
			t.Fatal(err)
		}
		if opts.HeavyFlushConcurrency != 2 || opts.HeavyFlushThreshold != 2000 || opts.StepBufferTTL != 15*time.Minute {
			t.Fatalf("defaults wrong: %+v", opts)
		}
	})

	t.Run("overrides", func(t *testing.T) {
		t.Setenv(EnvHeavyFlushConcurrency, " 5 ")
		t.Setenv("MONGO_STEP_BUFFER_TTL", "30m")
		opts, err := OptionsFromEnv(nil)
		if err != nil {
			t.Fatal(err)
		}
		if opts.HeavyFlushConcurrency != 5 || opts.StepBufferTTL != 30*time.Minute {
			t.Fatalf("overrides wrong: %+v", opts)
		}
	})

	for _, raw := range []string{"0", "-1", "abc", "1.5", "2x"} {
		t.Run("rejects "+raw, func(t *testing.T) {
			t.Setenv(EnvHeavyFlushConcurrency, raw)
			if _, err := OptionsFromEnv(nil); err == nil {
				t.Fatalf("OptionsFromEnv accepted %s=%q", EnvHeavyFlushConcurrency, raw)
			}
		})
	}

	t.Run("NewMongoRepository tolerates an invalid value", func(t *testing.T) {
		t.Setenv(EnvHeavyFlushConcurrency, "nope")
		repo := NewMongoRepository(nil, nil)
		if repo == nil || repo.opts.HeavyFlushConcurrency != DefaultHeavyFlushConcurrency {
			t.Fatalf("repo = %+v, want the default concurrency", repo)
		}
	})
}

func TestOptionsWithDefaults(t *testing.T) {
	got := Options{}.withDefaults(nil)
	if got.HeavyFlushConcurrency != DefaultHeavyFlushConcurrency || got.HeavyFlushThreshold != DefaultHeavyFlushThreshold || got.StepBufferTTL <= 0 {
		t.Fatalf("zero options must take defaults, got %+v", got)
	}
	explicit := Options{StepBufferTTL: time.Minute, HeavyFlushConcurrency: 7, HeavyFlushThreshold: 9}.withDefaults(nil)
	if explicit.StepBufferTTL != time.Minute || explicit.HeavyFlushConcurrency != 7 || explicit.HeavyFlushThreshold != 9 {
		t.Fatalf("explicit options must be kept, got %+v", explicit)
	}
}

func TestLiveStepMethodsValidateBeforeTouchingMongo(t *testing.T) {
	repo := NewMongoRepositoryWithOptions(nil, nil, Options{})
	ctx := context.Background()
	key := LiveStepKey{RunID: "r", TestID: "t"}

	invalid := []struct {
		name string
		err  error
	}{
		{"begin without run", repo.UpsertLiveStepBegin(ctx, LiveStepKey{TestID: "t"}, &m.StepDocument{ID: "s"}, 1)},
		{"begin without step", repo.UpsertLiveStepBegin(ctx, key, nil, 1)},
		{"begin without step id", repo.UpsertLiveStepBegin(ctx, key, &m.StepDocument{}, 1)},
		{"begin ordinal overflow", repo.UpsertLiveStepBegin(ctx, key, &m.StepDocument{ID: "s"}, 1<<63)},
		{"end without test", repo.UpsertLiveStepEnd(ctx, LiveStepKey{RunID: "r"}, LiveStepEnd{StepID: "s"}, 1)},
		{"end without step id", repo.UpsertLiveStepEnd(ctx, key, LiveStepEnd{}, 1)},
		{"end ordinal overflow", repo.UpsertLiveStepEnd(ctx, key, LiveStepEnd{StepID: "s"}, 1<<63)},
		{"delete without run", repo.DeleteLiveSteps(ctx, LiveStepKey{TestID: "t"})},
		{"refresh without test", repo.RefreshLiveStepsTTL(ctx, LiveStepKey{RunID: "r"})},
		{"flush without persist", repo.FlushLiveSteps(ctx, key, nil)},
	}
	for _, tt := range invalid {
		if !errors.Is(tt.err, ErrInvalidArgument) {
			t.Errorf("%s: error = %v, want ErrInvalidArgument", tt.name, tt.err)
		}
	}

	_, found, release, err := repo.LoadLiveSteps(ctx, LiveStepKey{TestID: "t"})
	if !errors.Is(err, ErrInvalidArgument) || found || release == nil {
		t.Errorf("LoadLiveSteps(invalid) = found %v, release nil %v, err %v", found, release == nil, err)
	}
	release()

	// With valid arguments but no collection configured, calls fail cleanly
	// instead of panicking.
	if err := repo.UpsertLiveStepBegin(ctx, key, &m.StepDocument{ID: "s"}, 1); !errors.Is(err, errLiveStepsNotConfigured) {
		t.Errorf("begin without collection: error = %v", err)
	}
	if _, _, release, err := repo.LoadLiveSteps(ctx, key); !errors.Is(err, errLiveStepsNotConfigured) || release == nil {
		t.Errorf("LoadLiveSteps without collection: err = %v", err)
	} else {
		release()
	}

	if repo.HeavyFlushWaiters() != 0 || repo.HeavyFlushActive() != 0 {
		t.Errorf("gate accessors = %d/%d, want 0/0", repo.HeavyFlushWaiters(), repo.HeavyFlushActive())
	}
}

func TestHeavyFlushAccessors(t *testing.T) {
	repo := NewMongoRepositoryWithOptions(nil, nil, Options{HeavyFlushConcurrency: 1})
	release, err := repo.gate.acquire(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if repo.HeavyFlushActive() != 1 {
		t.Fatalf("HeavyFlushActive = %d, want 1", repo.HeavyFlushActive())
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = repo.gate.acquire(ctx) // blocks until cancelled; the error is the point of this test
	}()
	deadline := time.Now().Add(5 * time.Second)
	for repo.HeavyFlushWaiters() != 1 {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for the waiter to appear")
		}
		time.Sleep(time.Millisecond)
	}
	cancel()
	<-done
	release()
	if repo.HeavyFlushWaiters() != 0 || repo.HeavyFlushActive() != 0 {
		t.Fatalf("accessors = %d/%d, want 0/0", repo.HeavyFlushWaiters(), repo.HeavyFlushActive())
	}
}

package consumer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sync"
	"testing"

	"github.com/stanterprise/observer/components/processor/internal/repository/mongodb"
	m "github.com/stanterprise/observer/internal/models"
	"github.com/stanterprise/proto-go/testsystem/v1/common"
	"github.com/stanterprise/proto-go/testsystem/v1/entities"
	"github.com/stanterprise/proto-go/testsystem/v1/events"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/durationpb"
)

type beginCall struct {
	key     mongodb.LiveStepKey
	step    *m.StepDocument
	ordinal uint64
}

type endCall struct {
	key     mongodb.LiveStepKey
	end     mongodb.LiveStepEnd
	ordinal uint64
}

// fakeStepStore records the calls of the step handlers.
type fakeStepStore struct {
	mu         sync.Mutex
	begins     []beginCall
	ends       []endCall
	refreshes  []mongodb.LiveStepKey
	beginErr   error
	endErr     error
	refreshErr error
}

func (f *fakeStepStore) UpsertLiveStepBegin(_ context.Context, key mongodb.LiveStepKey, step *m.StepDocument, ordinal uint64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.begins = append(f.begins, beginCall{key, step, ordinal})
	return f.beginErr
}

func (f *fakeStepStore) UpsertLiveStepEnd(_ context.Context, key mongodb.LiveStepKey, end mongodb.LiveStepEnd, ordinal uint64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ends = append(f.ends, endCall{key, end, ordinal})
	return f.endErr
}

func (f *fakeStepStore) RefreshLiveStepsTTL(_ context.Context, key mongodb.LiveStepKey) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.refreshes = append(f.refreshes, key)
	return f.refreshErr
}

func (f *fakeStepStore) FlushLiveSteps(context.Context, mongodb.LiveStepKey, func([]*m.StepDocument, bool) error) error {
	return errors.New("not used")
}

func stepConsumer(store liveStepStore) *NATSConsumer {
	return &NATSConsumer{bufferRepo: store, logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
}

func stepBeginJSON(t testing.TB, step *entities.StepRun) json.RawMessage {
	t.Helper()
	data, err := protojson.Marshal(&events.StepBeginEventRequest{Step: step})
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func stepEndJSON(t testing.TB, step *entities.StepRun) json.RawMessage {
	t.Helper()
	data, err := protojson.Marshal(&events.StepEndEventRequest{Step: step})
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestStepHandlersWriteOneDocumentPerEvent(t *testing.T) {
	store := &fakeStepStore{}
	c := stepConsumer(store)
	ctx := WithEventMeta(context.Background(), EventMeta{StreamSeq: 42, Delivered: 1, Partition: 7})

	step := &entities.StepRun{
		Id: "s1", RunId: "run-1", ExecutionId: "exec-1", TestCaseId: "run-1-test-9",
		ParentStepId: "p0", Title: "click", RetryIndex: 2, Status: common.TestStatus_RUNNING,
	}
	if err := c.handleStepBegin(ctx, stepBeginJSON(t, step)); err != nil {
		t.Fatal(err)
	}
	step.Status = common.TestStatus_PASSED
	step.Duration = durationpb.New(1500)
	endCtx := WithEventMeta(context.Background(), EventMeta{StreamSeq: 43, Delivered: 1, Partition: 7})
	if err := c.handleStepEnd(endCtx, stepEndJSON(t, step)); err != nil {
		t.Fatal(err)
	}

	wantKey := mongodb.LiveStepKey{RunID: "run-1", ExecutionID: "exec-1", TestID: "test-9", AttemptIndex: 2}
	if len(store.begins) != 1 || len(store.ends) != 1 {
		t.Fatalf("calls: %d begins, %d ends", len(store.begins), len(store.ends))
	}
	if b := store.begins[0]; b.key != wantKey || b.ordinal != 42 || b.step.ID != "s1" || b.step.ParentStepID != "p0" || b.step.Title != "click" {
		t.Fatalf("begin call %+v / %+v", b, b.step)
	}
	e := store.ends[0]
	if e.key != wantKey || e.ordinal != 43 || e.end.StepID != "s1" || e.end.Status != "PASSED" || e.end.Duration == nil || *e.end.Duration != 1500 {
		t.Fatalf("end call %+v", e)
	}
	if len(store.refreshes) != 2 || store.refreshes[0] != wantKey || store.refreshes[1] != wantKey {
		t.Fatalf("ttl refreshes = %+v", store.refreshes)
	}
}

// Legacy-subject deliveries and deliveries without metadata use the same path.
func TestStepHandlersLegacyAndMetaless(t *testing.T) {
	store := &fakeStepStore{}
	c := stepConsumer(store)
	step := &entities.StepRun{Id: "s1", RunId: "run-1", TestCaseId: "t-1"}

	legacy := WithEventMeta(context.Background(), EventMeta{StreamSeq: 9, Delivered: 1, Partition: LegacyPartition})
	if err := c.handleStepEnd(legacy, stepEndJSON(t, step)); err != nil { // end before begin
		t.Fatal(err)
	}
	if err := c.handleStepBegin(context.Background(), stepBeginJSON(t, step)); err != nil {
		t.Fatal(err)
	}
	if store.ends[0].ordinal != 9 || store.ends[0].key.TestID != "t-1" || store.begins[0].ordinal != 0 {
		t.Fatalf("ends=%+v begins=%+v", store.ends, store.begins)
	}
}

func TestStepHandlerErrors(t *testing.T) {
	infra := errors.New("connection refused")
	tests := []struct {
		name  string
		store *fakeStepStore
		step  *entities.StepRun
		want  failureClass
	}{
		{"invalid argument is permanent", &fakeStepStore{beginErr: fmt.Errorf("upsert: %w", mongodb.ErrInvalidArgument)}, &entities.StepRun{Id: "s", RunId: "r", TestCaseId: "t"}, classPermanent},
		{"outage is infrastructure", &fakeStepStore{beginErr: infra}, &entities.StepRun{Id: "s", RunId: "r", TestCaseId: "t"}, classInfra},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := stepConsumer(tt.store).handleStepBegin(context.Background(), stepBeginJSON(t, tt.step))
			if err == nil {
				t.Fatal("expected an error")
			}
			if got := classifyError(err); got != tt.want {
				t.Fatalf("class = %s, want %s (%v)", got, tt.want, err)
			}
			if len(tt.store.refreshes) != 0 {
				t.Fatal("a failed write must not refresh the TTL")
			}
		})
	}

	t.Run("failed refresh does not fail the event", func(t *testing.T) {
		store := &fakeStepStore{refreshErr: infra}
		if err := stepConsumer(store).handleStepBegin(context.Background(), stepBeginJSON(t, &entities.StepRun{Id: "s", RunId: "r", TestCaseId: "t"})); err != nil {
			t.Fatal(err)
		}
	})
}

func TestStepHandlerRejectsMalformedEvents(t *testing.T) {
	c := stepConsumer(&fakeStepStore{})
	if err := c.handleStepBegin(context.Background(), json.RawMessage(`{"step":null}`)); err == nil {
		t.Fatal("nil step accepted")
	}
	if err := c.handleStepEnd(context.Background(), json.RawMessage(`{`)); err == nil {
		t.Fatal("invalid JSON accepted")
	}
}

func TestInvalidArgumentIsPermanent(t *testing.T) {
	if got := classifyError(fmt.Errorf("x: %w", mongodb.ErrInvalidArgument)); got != classPermanent {
		t.Fatalf("class = %s", got)
	}
}

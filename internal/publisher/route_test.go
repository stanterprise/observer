package publisher

import (
	"errors"
	"testing"

	eventmodel "github.com/stanterprise/observer/internal/event"
	"github.com/stanterprise/observer/internal/partition"
	"github.com/stanterprise/proto-go/testsystem/v1/entities"
	"github.com/stanterprise/proto-go/testsystem/v1/events"
)

const testPrefix = "tests.events.v1"

func stepEvent(runID, testID string) *events.StepBeginEventRequest {
	return &events.StepBeginEventRequest{Step: &entities.StepRun{
		Id: "s1", RunId: runID, TestCaseId: runID + "-" + testID,
	}}
}

func TestResolveRoute(t *testing.T) {
	const n = 64
	step := stepEvent("run-1", "test-1")
	wantP := partition.Key{RunID: "run-1", ID: "test-1"}.Partition(n)
	stepID, ok := partition.MessageID(partition.TypeStepBegin, step)
	if !ok {
		t.Fatal("expected message id for step.begin")
	}

	tests := []struct {
		name       string
		partitions int
		eventType  eventmodel.EventType
		data       interface{}
		want       route
		wantErr    error
	}{
		{
			name: "keyed step", partitions: n, eventType: eventmodel.EventTypeStepBegin, data: step,
			want: route{kind: partition.RouteKeyed, subject: partition.Subject(testPrefix, wantP, "step.begin"), partition: wantP, msgID: stepID},
		},
		{
			name: "live stdout", partitions: n, eventType: eventmodel.EventTypeStdOutput, data: &events.StdOutputEventRequest{},
			want: route{kind: partition.RouteLive, subject: testPrefix + ".live.stdout", partition: -1},
		},
		{
			name: "live heartbeat non-proto", partitions: n, eventType: eventmodel.EventTypeHeartbeat, data: map[string]string{"a": "b"},
			want: route{kind: partition.RouteLive, subject: testPrefix + ".live.heartbeat", partition: -1},
		},
		{
			name: "run end fans out", partitions: n, eventType: eventmodel.EventTypeRunEnd, data: &events.TestRunEndEventRequest{RunId: "r"},
			want: route{kind: partition.RouteFanOut, partition: -1},
		},
		{
			name: "legacy keyed", partitions: 0, eventType: eventmodel.EventTypeStepBegin, data: step,
			want: route{kind: partition.RouteKeyed, subject: testPrefix + ".step.begin", partition: -1},
		},
		{
			name: "legacy run end", partitions: 0, eventType: eventmodel.EventTypeRunEnd, data: &events.TestRunEndEventRequest{},
			want: route{kind: partition.RouteKeyed, subject: testPrefix + ".run.end", partition: -1},
		},
		{
			name: "unknown type", partitions: n, eventType: "bogus", data: step,
			wantErr: partition.ErrUnknownEventType,
		},
		{
			name: "keyed non-proto", partitions: n, eventType: eventmodel.EventTypeStepBegin, data: map[string]string{},
			wantErr: partition.ErrInvalidMessage,
		},
		{
			name: "keyed wrong message type", partitions: n, eventType: eventmodel.EventTypeStepBegin, data: &events.StepEndEventRequest{},
			wantErr: partition.ErrInvalidMessage,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := resolveRoute(testPrefix, tt.partitions, tt.eventType, tt.data)
			if tt.wantErr != nil {
				if !errors.Is(err, tt.wantErr) {
					t.Fatalf("err = %v, want %v", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got != tt.want {
				t.Fatalf("route = %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestRouteHeader(t *testing.T) {
	if h := (route{partition: -1}).header(0); h != nil {
		t.Fatalf("legacy header = %v, want nil", h)
	}

	h := route{partition: 7, msgID: "abc"}.header(64)
	if h.Get(partition.HeaderPartition) != "7" || h.Get(partition.HeaderPartitions) != "64" || h.Get(partition.HeaderMsgID) != "abc" {
		t.Fatalf("keyed header = %v", h)
	}

	live := route{partition: -1}.header(64)
	if _, has := live[partition.HeaderPartition]; has {
		t.Fatalf("live header must omit %s: %v", partition.HeaderPartition, live)
	}
	if _, has := live[partition.HeaderMsgID]; has {
		t.Fatalf("live header must omit %s: %v", partition.HeaderMsgID, live)
	}
	if live.Get(partition.HeaderPartitions) != "64" {
		t.Fatalf("live header = %v", live)
	}
}

func TestRunEndMarker(t *testing.T) {
	m := runEndMarker(testPrefix, 4, 3, "run", "exec", []byte("{}"))
	if m.Subject != testPrefix+".p03.run.end" {
		t.Fatalf("subject = %q", m.Subject)
	}
	if got, want := m.Header.Get(partition.HeaderMsgID), partition.RunEndMarkerID("run", "exec", 3); got != want {
		t.Fatalf("msg id = %q, want %q", got, want)
	}
	if m.Header.Get(partition.HeaderPartition) != "3" || m.Header.Get(partition.HeaderPartitions) != "4" {
		t.Fatalf("header = %v", m.Header)
	}
}

func TestValidatePartitions(t *testing.T) {
	for _, n := range []int{0, 1, 64, partition.MaxPartitions} {
		if err := ValidatePartitions(n); err != nil {
			t.Errorf("ValidatePartitions(%d) = %v", n, err)
		}
	}
	for _, n := range []int{-1, partition.MaxPartitions + 1} {
		if err := ValidatePartitions(n); err == nil {
			t.Errorf("ValidatePartitions(%d) = nil, want error", n)
		}
	}
	if _, err := NewNATSPublisher(NATSConfig{URL: "nats://127.0.0.1:1", Partitions: -1}, nil); err == nil {
		t.Error("NewNATSPublisher with invalid partitions should fail")
	}
}

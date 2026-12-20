package consumer

import (
	"context"
	"encoding/json"
	"log/slog"
	"testing"
	"time"

	events "github.com/stanterprise/proto-go/testsystem/v1/events"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func TestHandleRunEndUsesEventTimesAndEnvelopeFallback(t *testing.T) {
	publishedAt := time.Date(2026, 4, 18, 10, 0, 0, 0, time.UTC)
	startedAt := publishedAt.Add(-time.Minute)
	store := &fakeRunEndStore{}
	consumer := &NATSConsumer{runEnd: store, logger: slog.Default()}

	tests := []struct {
		name  string
		event *events.TestRunEndEventRequest
		want  time.Time
	}{
		{
			name: "event start and duration",
			event: &events.TestRunEndEventRequest{
				RunId: "run", ExecutionId: "exec",
				StartTime: timestamppb.New(startedAt), Duration: durationpb.New(30 * time.Second),
			},
			want: startedAt.Add(30 * time.Second),
		},
		{
			name: "envelope timestamp for legacy event",
			event: &events.TestRunEndEventRequest{
				RunId: "run", ExecutionId: "legacy-exec",
			},
			want: publishedAt,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			data, err := protojson.Marshal(tt.event)
			if err != nil {
				t.Fatalf("marshal run.end: %v", err)
			}
			ctx := WithEventMeta(context.Background(), EventMeta{
				Partition: LegacyPartition,
				Timestamp: publishedAt,
			})
			if err := consumer.handleRunEnd(ctx, json.RawMessage(data)); err != nil {
				t.Fatalf("handleRunEnd: %v", err)
			}

			store.mu.Lock()
			got := store.direct[len(store.direct)-1]
			store.mu.Unlock()
			if got.EndTime == nil || !got.EndTime.AsTime().Equal(tt.want) {
				t.Fatalf("end_time = %v, want %v", got.EndTime, tt.want)
			}
		})
	}
}

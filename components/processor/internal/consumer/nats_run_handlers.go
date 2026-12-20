package consumer

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	events "github.com/stanterprise/proto-go/testsystem/v1/events"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func (c *NATSConsumer) handleRunStart(ctx context.Context, data json.RawMessage) error {
	var req events.ReportRunStartEventRequest
	unmarshaler := protojson.UnmarshalOptions{
		DiscardUnknown: true,
	}
	if err := unmarshaler.Unmarshal(data, &req); err != nil {
		return fmt.Errorf("unmarshal run start event: %w", err)
	}
	if req.StartTime == nil {
		if meta, ok := MetaFromContext(ctx); ok && !meta.Timestamp.IsZero() {
			req.StartTime = timestamppb.New(meta.Timestamp)
		}
	}

	c.logger.Info("run start",
		"run_id", req.RunId,
		"execution_id", req.ExecutionId,
		"name", req.Name,
		"total_tests", req.TotalTests,
		"suite_count", len(req.TestSuites))

	if c.pgRepo.IsConfigured() {
		pgStart := time.Now()
		err := c.pgRepo.HandleRunStart(ctx, &req)
		observePG("handle_run_start", pgStart)
		if err != nil {
			return fmt.Errorf("handle run start: %w", err)
		}
	}

	return nil
}

// handleRunEnd processes a test run end event
func (c *NATSConsumer) handleRunEnd(ctx context.Context, data json.RawMessage) error {
	var req events.TestRunEndEventRequest
	unmarshaler := protojson.UnmarshalOptions{
		DiscardUnknown: true,
	}
	if err := unmarshaler.Unmarshal(data, &req); err != nil {
		return fmt.Errorf("unmarshal run end event: %w", err)
	}
	if req.EndTime == nil {
		if req.StartTime != nil && req.Duration != nil {
			req.EndTime = timestamppb.New(req.StartTime.AsTime().Add(req.Duration.AsDuration()))
		} else if meta, ok := MetaFromContext(ctx); ok && !meta.Timestamp.IsZero() {
			req.EndTime = timestamppb.New(meta.Timestamp)
		}
	}
	if req.StartTime == nil && req.EndTime != nil && req.Duration != nil {
		req.StartTime = timestamppb.New(req.EndTime.AsTime().Add(-req.Duration.AsDuration()))
	}

	c.logger.Info("run end", "run_id", req.RunId, "execution_id", req.ExecutionId, "status", req.FinalStatus)

	// A marker from a partitioned subject feeds the barrier; every other
	// delivery (legacy subjects, no delivery metadata) finalizes directly.
	if meta, ok := MetaFromContext(ctx); ok && !meta.legacy() {
		return c.handleRunEndMarker(ctx, &req, meta.Partition)
	}

	if store := c.runEndRepo(); store != nil {
		pgStart := time.Now()
		err := store.HandleRunEnd(ctx, &req)
		observePG("handle_run_end", pgStart)
		if err != nil {
			return fmt.Errorf("handle run end: %w", err)
		}
	}

	return nil
}

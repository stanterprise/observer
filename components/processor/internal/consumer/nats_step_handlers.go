package consumer

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/stanterprise/observer/components/processor/internal/repository/mongodb"
	m "github.com/stanterprise/observer/internal/models"
	"github.com/stanterprise/observer/internal/partition"
	"github.com/stanterprise/observer/internal/storage"
	"github.com/stanterprise/proto-go/testsystem/v1/common"
	"github.com/stanterprise/proto-go/testsystem/v1/events"
	"google.golang.org/protobuf/encoding/protojson"
)

// handleStepBegin processes a step begin event
func (c *NATSConsumer) handleStepBegin(ctx context.Context, data json.RawMessage) error {
	var req events.StepBeginEventRequest
	unmarshaler := protojson.UnmarshalOptions{
		DiscardUnknown: true,
	}
	if err := unmarshaler.Unmarshal(data, &req); err != nil {
		return fmt.Errorf("unmarshal step begin event: %w", err)
	}

	if req.Step == nil {
		return errors.New("step is nil")
	}

	c.logger.Debug("step start",
		"id", req.Step.Id,
		"test_case_run_id", req.Step.TestCaseId,
		"retry_index", req.Step.RetryIndex)

	// Convert metadata
	md := make(map[string]interface{})
	for k, v := range req.Step.Metadata {
		md[k] = v
	}

	var startTime *time.Time
	if req.Step.StartTime != nil {
		t := req.Step.StartTime.AsTime()
		startTime = &t
	}

	step := &m.StepDocument{
		ID:            req.Step.Id,
		RunID:         req.Step.RunId,
		ExecutionID:   req.Step.ExecutionId,
		TestCaseRunID: req.Step.TestCaseId,
		ParentStepID:  req.Step.ParentStepId,
		Title:         req.Step.Title,
		Description:   req.Step.Description,
		StartTime:     startTime,
		Type:          req.Step.Type,
		Metadata:      md,
		// Tags:          req.Step.Tags, // TODO: Add when available in protobuf
		WorkerIndex: req.Step.WorkerIndex,
		Status:      req.Step.Status.String(),
		Category:    req.Step.Category,
		Location:    req.Step.Location,
		Error:       req.Step.Error,
		Errors:      req.Step.Errors,
	}
	for _, att := range req.Step.Attachments {
		attachment, err := c.processAttachment(ctx, att, storage.AttachmentScope{
			RunID: req.Step.RunId, TestID: partition.ExtractTestID(req.Step.TestCaseId, req.Step.RunId),
			AttemptIndex: req.Step.RetryIndex, StepID: req.Step.Id,
		})
		if err != nil {
			return fmt.Errorf("process step begin attachment: %w", err)
		}
		step.Attachments = append(step.Attachments, attachment)
	}

	if req.Step.Duration != nil {
		nanos := req.Step.Duration.AsDuration().Nanoseconds()
		step.Duration = &nanos
	}

	key := mongodb.LiveStepKey{
		RunID:        req.Step.RunId,
		ExecutionID:  req.Step.ExecutionId,
		TestID:       partition.ExtractTestID(req.Step.TestCaseId, req.Step.RunId),
		AttemptIndex: req.Step.RetryIndex,
	}
	if c.bufferRepo != nil {
		mongoStart := time.Now()
		err := c.bufferRepo.UpsertLiveStepBegin(ctx, key, step, streamOrdinal(ctx))
		observeMongo("upsert_step_begin", mongoStart, err)
		if err != nil {
			return fmt.Errorf("upsert live step begin: %w", err)
		}
		c.touchLiveSteps(ctx, key)
	}
	return nil
}

// handleStepEnd processes a step end event
func (c *NATSConsumer) handleStepEnd(ctx context.Context, data json.RawMessage) error {
	var req events.StepEndEventRequest
	unmarshaler := protojson.UnmarshalOptions{
		DiscardUnknown: true,
	}
	if err := unmarshaler.Unmarshal(data, &req); err != nil {
		return fmt.Errorf("unmarshal step end event: %w", err)
	}

	if req.Step == nil {
		return errors.New("step is nil")
	}

	c.logger.Debug("step end",
		"id", req.Step.Id,
		"status", req.Step.Status,
		"retry_index", req.Step.RetryIndex)

	testID := partition.ExtractTestID(req.Step.TestCaseId, req.Step.RunId)
	runID := req.Step.RunId
	retryIndex := req.Step.RetryIndex

	// Convert metadata (including error metadata from Playwright reporter)
	metadata := make(map[string]interface{})
	for k, v := range req.Step.Metadata {
		metadata[k] = v
	}

	// Extract step attachments from metadata if present
	scope := storage.AttachmentScope{RunID: runID, TestID: testID, AttemptIndex: retryIndex, StepID: req.Step.Id}
	stepAttachments, err := c.extractStepAttachments(ctx, req.Step.Metadata, scope)
	if err != nil {
		return fmt.Errorf("process step metadata attachments: %w", err)
	}
	for _, key := range []string{"attachments", "attachments_json", "step.attachments", "pw:attachments"} {
		delete(metadata, key)
	}
	for _, att := range req.Step.Attachments {
		attachment, err := c.processAttachment(ctx, att, scope)
		if err != nil {
			return fmt.Errorf("process step end attachment: %w", err)
		}
		stepAttachments = append(stepAttachments, attachment)
	}

	errorMsg := req.Step.Error
	errors := req.Step.Errors

	var duration *int64
	if req.Step.Duration != nil {
		nanos := req.Step.Duration.AsDuration().Nanoseconds()
		duration = &nanos
	}

	// The test id is derived from step.test_case_id ("{runId}-{testId}"), the
	// attempt from step.retry_index, as test.end derives them from
	// test_case.id and test_case.retry_index, so both sides share a buffer key.
	if c.bufferRepo != nil {
		key := mongodb.LiveStepKey{
			RunID:        req.Step.RunId,
			ExecutionID:  req.Step.ExecutionId,
			TestID:       partition.ExtractTestID(req.Step.TestCaseId, req.Step.RunId),
			AttemptIndex: req.Step.RetryIndex,
		}
		end := mongodb.LiveStepEnd{
			StepID:       req.Step.Id,
			ParentStepID: req.Step.ParentStepId,
			Status:       statusToString(req.Step.Status),
			Metadata:     metadata,
			Error:        errorMsg,
			Errors:       errors,
			Duration:     duration,
			Attachments:  stepAttachments,
		}
		mongoStart := time.Now()
		err := c.bufferRepo.UpsertLiveStepEnd(ctx, key, end, streamOrdinal(ctx))
		observeMongo("upsert_step_end", mongoStart, err)
		if err != nil {
			return fmt.Errorf("upsert live step end: %w", err)
		}
		c.touchLiveSteps(ctx, key)
	}

	return nil
}

type stepAttachmentPayload struct {
	Name        string `json:"name"`
	ContentType string `json:"contentType"`
	MimeType    string `json:"mime_type"`
	Body        string `json:"body"`
	Encoding    string `json:"encoding"`
	URI         string `json:"uri"`
}

func (c *NATSConsumer) extractStepAttachments(ctx context.Context, metadata map[string]string, scope storage.AttachmentScope) ([]map[string]interface{}, error) {
	keys := []string{"attachments", "attachments_json", "step.attachments", "pw:attachments"}
	var raw string
	for _, key := range keys {
		if value, ok := metadata[key]; ok && value != "" {
			raw = value
			break
		}
	}
	if raw == "" {
		return nil, nil
	}

	var payloads []stepAttachmentPayload
	if err := json.Unmarshal([]byte(raw), &payloads); err != nil {
		var single stepAttachmentPayload
		if err := json.Unmarshal([]byte(raw), &single); err != nil {
			c.logger.Warn("failed to parse step attachments", "error", err)
			return nil, nil
		}
		payloads = []stepAttachmentPayload{single}
	}

	attachments := make([]map[string]interface{}, 0, len(payloads))
	for _, payload := range payloads {
		mimeType := payload.MimeType
		if mimeType == "" {
			mimeType = payload.ContentType
		}
		name := payload.Name

		if payload.URI != "" {
			att := &common.Attachment{
				Name:     name,
				MimeType: mimeType,
				Payload:  &common.Attachment_Uri{Uri: payload.URI},
			}
			attMap, err := c.processAttachment(ctx, att, scope)
			if err != nil {
				return nil, fmt.Errorf("process step attachment URI: %w", err)
			}
			attachments = append(attachments, attMap)
			continue
		}

		body := payload.Body
		if body == "" {
			continue
		}

		var content []byte
		if payload.Encoding == "base64" {
			decoded, err := base64.StdEncoding.DecodeString(body)
			if err != nil {
				c.logger.Warn("failed to decode step attachment body", "error", err)
				continue
			}
			content = decoded
		} else {
			content = []byte(body)
		}

		att := &common.Attachment{
			Name:     name,
			MimeType: mimeType,
			Payload:  &common.Attachment_Content{Content: content},
		}
		attMap, err := c.processAttachment(ctx, att, scope)
		if err != nil {
			return nil, fmt.Errorf("process step attachment body: %w", err)
		}
		attachments = append(attachments, attMap)
	}

	return attachments, nil
}

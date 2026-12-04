package consumer

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	m "github.com/stanterprise/observer/internal/models"
	"github.com/stanterprise/observer/internal/repository/mongodb"
	"github.com/stanterprise/observer/pkg/storage"
	"github.com/stanterprise/proto-go/testsystem/v1/common"
	events "github.com/stanterprise/proto-go/testsystem/v1/events"
	"google.golang.org/protobuf/encoding/protojson"
)

func ensureRelationalTestSuiteID(relationalTest *m.Test, suiteID string) {
	if relationalTest == nil || relationalTest.SuiteID != nil {
		return
	}
	if suiteID == "" {
		return
	}
	relationalTest.SuiteID = &suiteID
}

// handleTestBegin processes a test begin event
func (c *NATSConsumer) handleTestBegin(ctx context.Context, data json.RawMessage) error {
	var req events.TestBeginEventRequest
	unmarshaler := protojson.UnmarshalOptions{
		DiscardUnknown: true,
	}
	if err := unmarshaler.Unmarshal(data, &req); err != nil {
		return fmt.Errorf("unmarshal test begin event: %w", err)
	}

	if req.TestCase == nil {
		return errors.New("test_case is nil")
	}

	c.logger.Debug("test start",
		"id", req.TestCase.Id,
		"run_id", req.TestCase.RunId,
		"execution_id", req.TestCase.ExecutionId,
		"title", req.TestCase.Name)

	// Convert attachments
	attachments := make([]map[string]interface{}, 0, len(req.TestCase.Attachments))
	for _, att := range req.TestCase.Attachments {
		attMap, err := c.processAttachment(ctx, att, storage.AttachmentScope{RunID: req.TestCase.RunId, TestID: req.TestCase.Id, AttemptIndex: req.TestCase.RetryIndex})
		if err != nil {
			c.logger.Error("failed to process attachment", "error", err)
			continue
		}
		attachments = append(attachments, attMap)
	}

	// runID identifies the document
	// TestSuiteRunId is the parent suite containing this test
	runID := req.TestCase.RunId
	executionID := req.TestCase.ExecutionId
	suiteID := req.TestCase.TestSuiteId
	relationalTest := m.TestCaseRunToRelationalTest(req.TestCase)
	ensureRelationalTestSuiteID(relationalTest, suiteID)
	relationalAttempt := m.TestCaseRunToRelationalAttempt(req.TestCase, attachments)
	if c.pgRepo.IsConfigured() {
		pgStart := time.Now()
		err := c.pgRepo.UpsertTestBegin(ctx, relationalTest, relationalAttempt)
		observePG("upsert_test_begin", pgStart)
		if err != nil {
			return fmt.Errorf("upsert relational test begin: %w", err)
		}
		// A new test row counts towards total/running.
		c.stats.MarkDirty(runID)
		c.noteLateEvent(ctx, "test.begin", runID, executionID, false)
	}
	return nil
}

// handleTestEnd processes a test end event
func (c *NATSConsumer) handleTestEnd(ctx context.Context, data json.RawMessage) error {
	var req events.TestEndEventRequest
	unmarshaler := protojson.UnmarshalOptions{
		DiscardUnknown: true,
	}
	if err := unmarshaler.Unmarshal(data, &req); err != nil {
		return fmt.Errorf("unmarshal test end event: %w", err)
	}

	if req.TestCase == nil {
		return errors.New("test_case is nil")
	}

	c.logger.Debug("test finish",
		"id", req.TestCase.Id,
		"run_id", req.TestCase.RunId,
		"execution_id", req.TestCase.ExecutionId,
		"status", req.TestCase.Status,
		"retry_index", req.TestCase.RetryIndex)

	// Convert attachments
	attachments := make([]map[string]interface{}, 0, len(req.TestCase.Attachments))
	for _, att := range req.TestCase.Attachments {
		attMap, err := c.processAttachment(ctx, att, storage.AttachmentScope{RunID: req.TestCase.RunId, TestID: req.TestCase.Id, AttemptIndex: req.TestCase.RetryIndex})
		if err != nil {
			c.logger.Error("failed to process attachment", "error", err)
			continue
		}
		attachments = append(attachments, attMap)
	}

	runID := req.TestCase.RunId
	executionID := req.TestCase.ExecutionId
	relationalTest := m.TestCaseRunToRelationalTest(req.TestCase)
	ensureRelationalTestSuiteID(relationalTest, req.TestCase.TestSuiteId)
	relationalAttempt := m.TestCaseRunToRelationalAttempt(req.TestCase, attachments)

	if !c.pgRepo.IsConfigured() {
		return nil
	}

	finalize := func() error {
		pgStart := time.Now()
		err := c.pgRepo.FinalizeTestEnd(ctx, relationalTest, relationalAttempt)
		observePG("finalize_test_end", pgStart)
		if err != nil {
			return fmt.Errorf("finalize relational test end: %w", err)
		}
		// Marked after the commit: the debounced recompute then sees this test.
		c.stats.MarkDirty(runID)
		c.noteLateEvent(ctx, "test.end", runID, executionID, true)
		return nil
	}
	if c.bufferRepo == nil {
		return finalize()
	}

	// The step documents are read (and the tree rebuilt) before the PG
	// transaction opens, so no pooled PG connection is held during Mongo I/O.
	// They are deleted only after the commit; a crash in between leaves them for
	// the redelivered test.end, which rewrites the same JSON. When nothing is
	// buffered (a redelivery after the delete) the stored steps stay untouched.
	key := mongodb.LiveStepKey{RunID: runID, ExecutionID: executionID, TestID: req.TestCase.Id, AttemptIndex: req.TestCase.RetryIndex}
	fl := flushObservation{start: time.Now()}
	err := c.bufferRepo.FlushLiveSteps(ctx, key, func(steps []*m.StepDocument, found bool) error {
		if found {
			rawSteps, err := m.StepFromDocuments(steps)
			if err != nil {
				return fmt.Errorf("marshal attempt steps: %w", err)
			}
			relationalAttempt.StepsCount = int32(len(steps))
			relationalAttempt.Steps = rawSteps
			fl.steps, fl.bytes, fl.found = len(steps), len(*rawSteps), true
		}
		callbackStart := time.Now()
		err := finalize()
		fl.callback = time.Since(callbackStart)
		fl.callbackErr = err
		return err
	})
	fl.report(err)
	return err
}

// handleTestFailure processes a test failure event
func (c *NATSConsumer) handleTestFailure(ctx context.Context, data json.RawMessage) error {
	var req events.TestFailureEventRequest
	unmarshaler := protojson.UnmarshalOptions{
		DiscardUnknown: true,
	}
	if err := unmarshaler.Unmarshal(data, &req); err != nil {
		return fmt.Errorf("unmarshal test failure event: %w", err)
	}

	c.logger.Debug("test failure",
		"run_id", req.RunId,
		"test_id", req.TestId,
		"message_len", len(req.FailureMessage))

	if req.RunId == "" {
		c.logger.Warn("test failure event missing run_id", "test_id", req.TestId)
		return nil
	}

	// Convert protobuf Timestamp to *time.Time
	var timestamp *time.Time
	if req.Timestamp != nil {
		t := req.Timestamp.AsTime()
		timestamp = &t
	}

	// Convert attachments to map slice
	attachments := make([]map[string]interface{}, 0, len(req.Attachments))
	for _, att := range req.Attachments {
		attMap, err := c.processAttachment(ctx, att, storage.AttachmentScope{RunID: req.RunId, TestID: req.TestId})
		if err != nil {
			c.logger.Error("failed to process attachment", "error", err)
			continue
		}
		attachments = append(attachments, attMap)
	}

	failure := m.TestFailureDocument{
		FailureMessage: req.FailureMessage,
		StackTrace:     req.StackTrace,
		Timestamp:      timestamp,
		Attachments:    attachments,
	}

	// The failure belongs to the attempt identified by the event's retry_index.
	retryIndex := req.RetryIndex
	if c.pgRepo.IsConfigured() {
		pgStart := time.Now()
		err := c.pgRepo.AppendTestFailure(ctx, req.RunId, req.ExecutionId, req.TestId, retryIndex, &failure)
		observePG("append_test_failure", pgStart)
		if err != nil {
			return fmt.Errorf("append relational test failure: %w", err)
		}
	}
	return nil
}

// handleTestError processes a test error event
func (c *NATSConsumer) handleTestError(ctx context.Context, data json.RawMessage) error {
	var req events.TestErrorEventRequest
	unmarshaler := protojson.UnmarshalOptions{
		DiscardUnknown: true,
	}
	if err := unmarshaler.Unmarshal(data, &req); err != nil {
		return fmt.Errorf("unmarshal test error event: %w", err)
	}

	c.logger.Debug("test error",
		"run_id", req.RunId,
		"test_id", req.TestId,
		"message_len", len(req.ErrorMessage))

	if req.RunId == "" {
		c.logger.Warn("test error event missing run_id", "test_id", req.TestId)
		return nil
	}

	// Convert protobuf Timestamp to *time.Time
	var timestamp *time.Time
	if req.Timestamp != nil {
		t := req.Timestamp.AsTime()
		timestamp = &t
	}

	// Convert attachments to map slice
	attachments := make([]map[string]interface{}, 0, len(req.Attachments))
	for _, att := range req.Attachments {
		attMap, err := c.processAttachment(ctx, att, storage.AttachmentScope{RunID: req.RunId, TestID: req.TestId})
		if err != nil {
			c.logger.Error("failed to process attachment", "error", err)
			continue
		}
		attachments = append(attachments, attMap)
	}

	errorDoc := m.TestErrorDocument{
		ErrorMessage: req.ErrorMessage,
		StackTrace:   req.StackTrace,
		Timestamp:    timestamp,
		Attachments:  attachments,
	}

	// The error belongs to the attempt identified by the event's retry_index.
	retryIndex := req.RetryIndex
	if c.pgRepo.IsConfigured() {
		pgStart := time.Now()
		err := c.pgRepo.AppendTestError(ctx, req.RunId, req.ExecutionId, req.TestId, retryIndex, &errorDoc)
		observePG("append_test_error", pgStart)
		if err != nil {
			return fmt.Errorf("append relational test error: %w", err)
		}
	}
	return nil
}

// processAttachment processes an attachment and returns a map suitable for storage.
// It uses a size-based strategy:
// - < 100KB: Store inline as base64 content
// - >= 100KB: Store in external storage (if configured)
// Falls back to inline storage if external storage is not configured.
func (c *NATSConsumer) processAttachment(ctx context.Context, att *common.Attachment, scope storage.AttachmentScope) (map[string]interface{}, error) {
	if att == nil {
		return nil, fmt.Errorf("attachment is required")
	}
	attMap := make(map[string]interface{})
	attMap["name"] = storage.DisplayName(att.Name)
	attMap["mime_type"] = att.MimeType

	// Handle attachment content
	if content := att.GetContent(); len(content) > 0 {
		const inlineThreshold = 100 * 1024 // 100KB

		if len(content) < inlineThreshold {
			// Small attachments: store inline
			attMap["content"] = base64.StdEncoding.EncodeToString(content)
			attMap["content_encoding"] = "base64"
			attMap["storage"] = "inline"
			attMap["size"] = len(content)
		} else if c.storageDriver != nil {
			// Large attachments: store in external storage
			reader := bytes.NewReader(content)
			metadata, err := c.storageDriver.Upload(ctx, scope, att.Name, att.MimeType, reader)
			if err != nil {
				// Log error but don't fail the event processing
				c.logger.Error("storage upload failed, falling back to inline",
					"size", len(content),
					"error", err)
				attMap["content"] = base64.StdEncoding.EncodeToString(content)
				attMap["content_encoding"] = "base64"
				attMap["storage"] = "inline"
				attMap["size"] = len(content)
			} else {
				attMap["storage_key"] = metadata.StorageKey
				attMap["storage_uri"] = metadata.StorageURI
				attMap["size"] = metadata.Size
				attMap["storage"] = c.storageDriver.Name()
				attMap["uploaded_at"] = metadata.UploadedAt
				c.logger.Debug("attachment stored externally",
					"size", metadata.Size,
					"storage", c.storageDriver.Name())
			}
		} else {
			// No storage driver configured: store inline
			attMap["content"] = base64.StdEncoding.EncodeToString(content)
			attMap["content_encoding"] = "base64"
			attMap["storage"] = "inline"
			attMap["size"] = len(content)
		}
	} else if uri := att.GetUri(); uri != "" {
		// External URI reference
		attMap["uri"] = uri
		attMap["storage"] = "external"
	}

	return attMap, nil
}

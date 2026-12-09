package postgres

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"strings"

	m "github.com/stanterprise/observer/internal/models"
	"github.com/stanterprise/observer/internal/repository"
	"github.com/stanterprise/observer/pkg/storage"
	"gorm.io/gorm"
)

type TestAttachment struct {
	ID         string
	Attachment map[string]interface{}
}

type attachmentQueryRow struct {
	AttemptID     string `gorm:"column:attempt_id"`
	ID            string `gorm:"column:id"`
	Kind          string `gorm:"column:kind"`
	AttachmentRaw string `gorm:"column:attachment_json"`
}

func (r *PostgresRepository) GetTestAttachments(ctx context.Context, runID, testID string) ([]TestAttachment, error) {
	if runID == "" || testID == "" {
		return nil, fmt.Errorf("run id and test id are required")
	}
	if err := repository.ValidateRunID(runID); err != nil {
		return nil, err
	}
	if err := r.ensureDB(); err != nil {
		return nil, err
	}
	if r.db.Dialector.Name() == "postgres" {
		return r.getTestAttachmentsPostgres(ctx, runID, testID)
	}

	var attempts []m.TestAttempt
	if err := r.db.WithContext(ctx).
		Select("id", "run_id", "test_id", "attempt_index", "attachments", "steps", "failures", "errors").
		Where("run_id = ? AND test_id = ?", runID, testID).
		Order("attempt_index asc, execution_id asc").
		Find(&attempts).Error; err != nil {
		return nil, fmt.Errorf("load test attachments: %w", err)
	}

	result := make([]TestAttachment, 0)
	var appendErr error
	appendAttachments := func(attemptID string, attachments []map[string]interface{}) {
		for _, attachment := range attachments {
			id, err := stableAttachmentID(attemptID, attachment)
			if err != nil {
				appendErr = fmt.Errorf("identify test attachment: %w", err)
				return
			}
			result = append(result, TestAttachment{
				ID:         id,
				Attachment: attachment,
			})
		}
	}
	for _, attempt := range attempts {
		appendAttachments(attempt.ID, attempt.Attachments)
		if attempt.Steps != nil {
			var steps []*m.StepDocument
			if err := json.Unmarshal(*attempt.Steps, &steps); err != nil {
				return nil, fmt.Errorf("decode test steps for attachments: %w", err)
			}
			if err := collectStepAttachments(steps, appendAttachments, attempt.ID); err != nil {
				return nil, err
			}
		}
		for _, failure := range attempt.Failures {
			if failure != nil {
				appendAttachments(attempt.ID, failure.Attachments)
			}
		}
		for _, errorDoc := range attempt.Errors {
			if errorDoc != nil {
				appendAttachments(attempt.ID, errorDoc.Attachments)
			}
		}
		if appendErr != nil {
			return nil, appendErr
		}
	}
	return result, nil
}

func (r *PostgresRepository) getTestAttachmentsPostgres(ctx context.Context, runID, testID string) ([]TestAttachment, error) {
	var rows []attachmentQueryRow
	if err := r.db.WithContext(ctx).Raw(postgresAttachmentMetadataQuery, runID, testID).Scan(&rows).Error; err != nil {
		return nil, fmt.Errorf("load test attachment metadata: %w", err)
	}
	result := make([]TestAttachment, 0, len(rows))
	for _, row := range rows {
		attachment, err := decodeAttachmentQueryRow(row, false)
		if err != nil {
			return nil, err
		}
		result = append(result, TestAttachment{ID: row.ID, Attachment: attachment})
	}
	return result, nil
}

func (r *PostgresRepository) GetTestAttachmentByID(ctx context.Context, runID, testID, attachmentID string) (*TestAttachment, error) {
	if runID == "" || testID == "" || attachmentID == "" {
		return nil, fmt.Errorf("run id, test id and attachment id are required")
	}
	if err := repository.ValidateRunID(runID); err != nil {
		return nil, err
	}
	if err := r.ensureDB(); err != nil {
		return nil, err
	}
	if r.db.Dialector.Name() == "postgres" {
		var row attachmentQueryRow
		if err := r.db.WithContext(ctx).Raw(postgresAttachmentContentQuery, runID, testID, attachmentID).Scan(&row).Error; err != nil {
			return nil, fmt.Errorf("load test attachment content: %w", err)
		}
		if row.ID == "" {
			return nil, nil
		}
		attachment, err := decodeAttachmentQueryRow(row, true)
		if err != nil {
			return nil, err
		}
		return &TestAttachment{ID: row.ID, Attachment: attachment}, nil
	}

	attachments, err := r.GetTestAttachments(ctx, runID, testID)
	if err != nil {
		return nil, err
	}
	for i := range attachments {
		if attachments[i].ID == attachmentID {
			return &attachments[i], nil
		}
	}
	return nil, nil
}

func decodeAttachmentQueryRow(row attachmentQueryRow, includeBody bool) (map[string]interface{}, error) {
	var attachment map[string]interface{}
	if err := json.Unmarshal([]byte(row.AttachmentRaw), &attachment); err != nil {
		return nil, fmt.Errorf("decode test attachment metadata: %w", err)
	}
	if row.Kind == "legacy" {
		return normalizeLegacyAttachment(attachment, includeBody)
	}
	return attachment, nil
}

func normalizeLegacyAttachment(raw map[string]interface{}, includeBody bool) (map[string]interface{}, error) {
	attachment := make(map[string]interface{}, len(raw)+4)
	for key, value := range raw {
		attachment[key] = value
	}
	hasInlineBody, _ := attachment["has_inline_body"].(bool)
	delete(attachment, "has_inline_body")
	mimeType, _ := attachment["mime_type"].(string)
	if mimeType == "" {
		mimeType, _ = attachment["contentType"].(string)
	}
	delete(attachment, "contentType")
	if mimeType != "" {
		attachment["mime_type"] = mimeType
	}
	uri, _ := attachment["uri"].(string)
	if uri != "" {
		reference, isS3Reference, err := storage.ParseS3Reference(uri)
		if err != nil {
			return nil, err
		}
		if isS3Reference {
			attachment["storage"] = "s3"
			attachment["storage_key"] = reference.StorageKey
			attachment["size"] = reference.Size
			delete(attachment, "uri")
		} else {
			attachment["storage"] = "external"
		}
		return attachment, nil
	}
	body, _ := attachment["body"].(string)
	encoding, _ := attachment["encoding"].(string)
	delete(attachment, "body")
	delete(attachment, "encoding")
	if hasInlineBody || body != "" {
		attachment["storage"] = "inline"
		if includeBody {
			attachment["content"] = body
			if encoding == "base64" {
				attachment["content_encoding"] = encoding
			}
		}
	}
	return attachment, nil
}

func stableAttachmentID(attemptID string, attachment map[string]interface{}) (string, error) {
	raw, err := json.Marshal(attachment)
	if err != nil {
		return "", err
	}
	value := append([]byte(attemptID+"\x00"), raw...)
	sum := md5.Sum(value)
	return hex.EncodeToString(sum[:]), nil
}

const postgresAttachmentCandidateCTE = `
WITH attempts AS (
	SELECT id AS attempt_id, attempt_index, execution_id, attachments, steps, failures, errors
	FROM test_attempts
	WHERE run_id = ? AND test_id = ?
),
candidates AS (
	SELECT a.attempt_id, a.attempt_index, a.execution_id, 1 AS source_order,
		item.ordinality AS outer_order, 0::bigint AS inner_order, 'document' AS kind, item.value AS attachment
	FROM attempts a
	CROSS JOIN LATERAL jsonb_array_elements(COALESCE(a.attachments, '[]'::jsonb))
		WITH ORDINALITY AS item(value, ordinality)
	UNION ALL
	SELECT a.attempt_id, a.attempt_index, a.execution_id, 2,
		item.ordinality, 0::bigint, 'document', item.value
	FROM attempts a
	CROSS JOIN LATERAL jsonb_path_query(COALESCE(a.steps, '[]'::jsonb), 'strict $.**.attachments[*]')
		WITH ORDINALITY AS item(value, ordinality)
	UNION ALL
	SELECT a.attempt_id, a.attempt_index, a.execution_id, 3,
		failure.ordinality, item.ordinality, 'document', item.value
	FROM attempts a
	CROSS JOIN LATERAL jsonb_array_elements(COALESCE(a.failures, '[]'::jsonb))
		WITH ORDINALITY AS failure(value, ordinality)
	CROSS JOIN LATERAL jsonb_array_elements(COALESCE(failure.value->'attachments', '[]'::jsonb))
		WITH ORDINALITY AS item(value, ordinality)
	UNION ALL
	SELECT a.attempt_id, a.attempt_index, a.execution_id, 4,
		error_doc.ordinality, item.ordinality, 'document', item.value
	FROM attempts a
	CROSS JOIN LATERAL jsonb_array_elements(COALESCE(a.errors, '[]'::jsonb))
		WITH ORDINALITY AS error_doc(value, ordinality)
	CROSS JOIN LATERAL jsonb_array_elements(COALESCE(error_doc.value->'attachments', '[]'::jsonb))
		WITH ORDINALITY AS item(value, ordinality)
	UNION ALL
	SELECT a.attempt_id, a.attempt_index, a.execution_id, 5,
		step_metadata.ordinality, item.ordinality, 'legacy', item.value
	FROM attempts a
	CROSS JOIN LATERAL jsonb_path_query(COALESCE(a.steps, '[]'::jsonb), 'strict $.**.metadata')
		WITH ORDINALITY AS step_metadata(value, ordinality)
	CROSS JOIN LATERAL jsonb_each(
		CASE WHEN jsonb_typeof(step_metadata.value) = 'object'
			THEN step_metadata.value ELSE '{}'::jsonb END
	) WITH ORDINALITY AS metadata(key, value, ordinality)
	CROSS JOIN LATERAL (
		SELECT CASE
			WHEN metadata.key IN ('attachments', 'attachments_json', 'step.attachments', 'pw:attachments')
				AND jsonb_typeof(metadata.value) = 'string'
			THEN (metadata.value #>> '{}')::jsonb
			ELSE NULL::jsonb
		END AS value
	) AS decoded
	CROSS JOIN LATERAL jsonb_array_elements(
		CASE
			WHEN jsonb_typeof(decoded.value) = 'array' THEN decoded.value
			WHEN jsonb_typeof(decoded.value) = 'object' THEN jsonb_build_array(decoded.value)
			ELSE '[]'::jsonb
		END
	) WITH ORDINALITY AS item(value, ordinality)
),
identified AS (
	SELECT attempt_id, attempt_index, execution_id, source_order, outer_order, inner_order,
		kind, attachment,
		md5(attempt_id || ':' || kind || ':' || attachment::text) AS id
	FROM candidates
)
`

const postgresAttachmentMetadataQuery = postgresAttachmentCandidateCTE + `
SELECT attempt_id, id, kind,
	CASE WHEN kind = 'legacy' THEN
		(attachment - 'body' - 'encoding' - 'contentType') ||
		jsonb_build_object(
			'mime_type', COALESCE(NULLIF(attachment->>'mime_type', ''), attachment->>'contentType'),
			'storage', CASE
				WHEN attachment->>'uri' LIKE 'observer+s3://%' THEN 's3'
				WHEN attachment->>'uri' IS NOT NULL AND attachment->>'uri' <> '' THEN 'external'
				ELSE 'inline'
			END,
			'has_inline_body', COALESCE(attachment->>'body', '') <> ''
		)
	ELSE attachment - 'content' - 'content_encoding'
	END AS attachment_json
FROM identified
ORDER BY attempt_index, execution_id, source_order, outer_order, inner_order
`

const postgresAttachmentContentQuery = postgresAttachmentCandidateCTE + `
SELECT attempt_id, id, kind, attachment::text AS attachment_json
FROM identified
WHERE id = ?
LIMIT 1
`

func collectStepAttachments(steps []*m.StepDocument, appendAttachments func(string, []map[string]interface{}), attemptID string) error {
	for _, step := range steps {
		if step == nil {
			continue
		}
		appendAttachments(attemptID, step.Attachments)
		for _, key := range []string{"attachments", "attachments_json", "step.attachments", "pw:attachments"} {
			raw, ok := step.Metadata[key].(string)
			if !ok || raw == "" {
				continue
			}
			items, err := decodeLegacyStepAttachments(raw)
			if err != nil {
				return fmt.Errorf("decode legacy step attachments: %w", err)
			}
			legacy := make([]map[string]interface{}, 0, len(items))
			for _, item := range items {
				attachment := map[string]interface{}{"name": item.Name, "mime_type": item.MimeType}
				if attachment["mime_type"] == "" {
					attachment["mime_type"] = item.ContentType
				}
				if item.URI != "" {
					if storageKey, isS3Reference, err := storage.ParseS3ReferenceURI(item.URI); err != nil {
						return err
					} else if isS3Reference {
						attachment["storage"] = "s3"
						attachment["storage_key"] = storageKey
					} else {
						attachment["storage"] = "external"
						attachment["uri"] = item.URI
					}
				} else if item.Body != "" {
					attachment["storage"] = "inline"
					attachment["content"] = item.Body
					if item.Encoding == "base64" {
						attachment["content_encoding"] = "base64"
					}
				}
				legacy = append(legacy, attachment)
			}
			appendAttachments(attemptID, legacy)
		}
		if err := collectStepAttachments(step.Steps, appendAttachments, attemptID); err != nil {
			return err
		}
	}
	return nil
}

func decodeLegacyStepAttachments(raw string) ([]legacyStepAttachment, error) {
	var items []legacyStepAttachment
	if err := json.Unmarshal([]byte(raw), &items); err == nil {
		return items, nil
	}
	var single legacyStepAttachment
	if err := json.Unmarshal([]byte(raw), &single); err != nil {
		return nil, err
	}
	return []legacyStepAttachment{single}, nil
}

func (r *PostgresRepository) FindAttachmentByStorageKey(ctx context.Context, storageKey string) (map[string]interface{}, error) {
	if storageKey == "" {
		return nil, fmt.Errorf("storage key is required")
	}
	if err := r.ensureDB(); err != nil {
		return nil, err
	}

	// Scoped keys (<run_id>/<test_id>/<attempt>/<step>/<file>) resolve through indexed columns.
	if runID, testID, ok := scopedAttachmentOwner(storageKey); ok {
		var attempts []m.TestAttempt
		if err := r.attachmentLookupQuery(ctx).
			Where("run_id = ? AND test_id = ?", runID, testID).
			Find(&attempts).Error; err != nil {
			return nil, fmt.Errorf("list scoped attempts for attachment lookup: %w", err)
		}
		attachment, err := findAttachmentInAttempts(attempts, storageKey)
		if attachment != nil || err != nil {
			return attachment, err
		}
		return nil, nil
	}

	if !isLegacyAttachmentStorageKey(storageKey) {
		return nil, nil
	}

	// Legacy keys carry no scope, so narrow candidates in SQL; loading every attempt
	// (with inline content) exhausts API memory.
	pattern, err := storageKeyLikePattern(storageKey)
	if err != nil {
		return nil, err
	}
	var attempts []m.TestAttempt
	if err := r.attachmentLookupQuery(ctx).
		Where(`CAST(attachments AS TEXT) LIKE ? ESCAPE '\' OR CAST(steps AS TEXT) LIKE ? ESCAPE '\' OR CAST(failures AS TEXT) LIKE ? ESCAPE '\' OR CAST(errors AS TEXT) LIKE ? ESCAPE '\'`,
			pattern, pattern, pattern, pattern).
		Limit(20).
		Find(&attempts).Error; err != nil {
		return nil, fmt.Errorf("list attempts for attachment lookup: %w", err)
	}
	return findAttachmentInAttempts(attempts, storageKey)
}

func (r *PostgresRepository) attachmentLookupQuery(ctx context.Context) *gorm.DB {
	return r.db.WithContext(ctx).
		Select("id", "attachments", "steps", "failures", "errors").
		Order("updated_at desc")
}

func scopedAttachmentOwner(storageKey string) (string, string, bool) {
	segments := strings.Split(storageKey, "/")
	if len(segments) != 5 {
		return "", "", false
	}
	runID, err := url.PathUnescape(segments[0])
	if err != nil || runID == "" {
		return "", "", false
	}
	testID, err := url.PathUnescape(segments[1])
	if err != nil || testID == "" {
		return "", "", false
	}
	return runID, testID, true
}

var legacyAttachmentStorageKeyPattern = regexp.MustCompile(`^attachments/[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}(?:\.[A-Za-z0-9][A-Za-z0-9._+-]*)?$`)

func isLegacyAttachmentStorageKey(storageKey string) bool {
	return legacyAttachmentStorageKeyPattern.MatchString(storageKey)
}

func findAttachmentInAttempts(attempts []m.TestAttempt, storageKey string) (map[string]interface{}, error) {
	for _, attempt := range attempts {
		if attachment := findAttachmentInMaps(attempt.Attachments, storageKey); attachment != nil {
			return attachment, nil
		}
		if attempt.Steps != nil {
			var steps []*m.StepDocument
			if err := json.Unmarshal(*attempt.Steps, &steps); err != nil {
				return nil, fmt.Errorf("decode steps for attachment lookup: %w", err)
			}
			if attachment := findAttachmentInSteps(steps, storageKey); attachment != nil {
				return attachment, nil
			}
		}
		for _, failure := range attempt.Failures {
			if attachment := findAttachmentInMaps(failure.Attachments, storageKey); attachment != nil {
				return attachment, nil
			}
		}
		for _, errDoc := range attempt.Errors {
			if attachment := findAttachmentInMaps(errDoc.Attachments, storageKey); attachment != nil {
				return attachment, nil
			}
		}
	}

	return nil, nil
}

// storageKeyLikePattern matches the key as a JSON string value inside a JSON column.
func storageKeyLikePattern(storageKey string) (string, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(storageKey); err != nil {
		return "", fmt.Errorf("encode storage key: %w", err)
	}
	escaped := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(strings.TrimSpace(buf.String()))
	return "%" + escaped + "%", nil
}

func findAttachmentInSteps(steps []*m.StepDocument, storageKey string) map[string]interface{} {
	for _, step := range steps {
		if step == nil {
			continue
		}
		if attachment := findAttachmentInMaps(step.Attachments, storageKey); attachment != nil {
			return attachment
		}
		if attachment := findAttachmentInSteps(step.Steps, storageKey); attachment != nil {
			return attachment
		}
	}
	return nil
}

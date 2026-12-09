package postgres

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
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
	var attempts []m.TestAttempt
	if err := r.db.WithContext(ctx).
		Select("id", "run_id", "test_id", "attempt_index", "attachments", "steps", "failures", "errors").
		Where("run_id = ? AND test_id = ?", runID, testID).
		Order("attempt_index asc, execution_id asc").
		Find(&attempts).Error; err != nil {
		return nil, fmt.Errorf("load test attachments: %w", err)
	}

	result := make([]TestAttachment, 0)
	appendAttachments := func(attemptID string, attachments []map[string]interface{}) {
		for _, attachment := range attachments {
			result = append(result, TestAttachment{
				ID:         strconv.Itoa(len(result)),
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
	}
	return result, nil
}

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

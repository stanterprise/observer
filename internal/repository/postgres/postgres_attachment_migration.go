package postgres

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"time"

	m "github.com/stanterprise/observer/internal/models"
	"github.com/stanterprise/observer/internal/storage"
)

type AttachmentMigrationStats struct {
	AttemptsScanned  int64
	AttachmentsFound int64
	AttachmentsMoved int64
	BytesFound       int64
	BytesMoved       int64
}

type legacyStepAttachment struct {
	Name        string `json:"name,omitempty"`
	ContentType string `json:"contentType,omitempty"`
	MimeType    string `json:"mime_type,omitempty"`
	Body        string `json:"body,omitempty"`
	Encoding    string `json:"encoding,omitempty"`
	URI         string `json:"uri,omitempty"`
}

func (r *PostgresRepository) MigrateInlineAttachments(ctx context.Context, driver storage.Driver, batchSize int, dryRun bool, progress func(AttachmentMigrationStats)) (AttachmentMigrationStats, error) {
	var stats AttachmentMigrationStats
	if driver == nil || driver.Name() != "s3" {
		return stats, fmt.Errorf("S3 storage driver is required")
	}
	if batchSize < 1 {
		return stats, fmt.Errorf("batch size must be positive")
	}
	if err := r.ensureDB(); err != nil {
		return stats, err
	}

	cursor := ""
	for {
		var attempts []m.TestAttempt
		if err := r.db.WithContext(ctx).
			Select("id", "run_id", "test_id", "attempt_index", "updated_at", "attachments", "steps", "failures", "errors").
			Where("id > ?", cursor).
			Order("id asc").
			Limit(batchSize).
			Find(&attempts).Error; err != nil {
			return stats, fmt.Errorf("load attachment migration batch: %w", err)
		}
		if len(attempts) == 0 {
			return stats, nil
		}

		for i := range attempts {
			attempt := &attempts[i]
			cursor = attempt.ID
			stats.AttemptsScanned++
			if dryRun {
				found, bytesFound, err := countInlineAttachments(attempt)
				if err != nil {
					return stats, fmt.Errorf("inspect attachments for attempt %q: %w", attempt.ID, err)
				}
				stats.AttachmentsFound += found
				stats.BytesFound += bytesFound
				continue
			}
			updates, found, moved, bytesMoved, err := migrateAttemptAttachments(ctx, driver, attempt)
			stats.AttachmentsFound += found
			if err != nil {
				return stats, fmt.Errorf("migrate attachments for attempt %q: %w", attempt.ID, err)
			}
			stats.BytesFound += bytesMoved
			if dryRun || moved == 0 {
				continue
			}
			updates["updated_at"] = time.Now().UTC()
			result := r.db.WithContext(ctx).
				Model(&m.TestAttempt{}).
				Where("id = ? AND updated_at = ?", attempt.ID, attempt.UpdatedAt).
				UpdateColumns(updates)
			if result.Error != nil {
				return stats, fmt.Errorf("save migrated attachments for attempt %q: %w", attempt.ID, result.Error)
			}
			if result.RowsAffected != 1 {
				return stats, fmt.Errorf("attempt %q changed during migration; rerun to continue safely", attempt.ID)
			}
			stats.AttachmentsMoved += moved
			stats.BytesMoved += bytesMoved
		}
		if progress != nil {
			progress(stats)
		}
	}
}

func countInlineAttachments(attempt *m.TestAttempt) (int64, int64, error) {
	var count, size int64
	countMaps := func(items []map[string]interface{}) error {
		for _, item := range items {
			if item == nil {
				continue
			}
			inline, hasContent := attachmentContentState(item)
			if !inline || !hasContent {
				continue
			}
			content, ok := item["content"].(string)
			if !ok {
				return fmt.Errorf("inline attachment content is not a string")
			}
			if item["content_encoding"] == "base64" {
				decoded, err := base64.StdEncoding.DecodeString(content)
				if err != nil {
					return fmt.Errorf("decode inline attachment: %w", err)
				}
				size += int64(len(decoded))
			} else {
				size += int64(len(content))
			}
			count++
		}
		return nil
	}
	if err := countMaps(attempt.Attachments); err != nil {
		return count, size, err
	}
	if attempt.Steps != nil {
		var steps []*m.StepDocument
		if err := json.Unmarshal(*attempt.Steps, &steps); err != nil {
			return count, size, fmt.Errorf("decode steps: %w", err)
		}
		if err := countStepAttachments(steps, &count, &size); err != nil {
			return count, size, err
		}
	}
	for _, failure := range attempt.Failures {
		if failure != nil {
			if err := countMaps(failure.Attachments); err != nil {
				return count, size, err
			}
		}
	}
	for _, errorDoc := range attempt.Errors {
		if errorDoc != nil {
			if err := countMaps(errorDoc.Attachments); err != nil {
				return count, size, err
			}
		}
	}
	return count, size, nil
}

func countStepAttachments(steps []*m.StepDocument, count, size *int64) error {
	for _, step := range steps {
		if step == nil {
			continue
		}
		for _, item := range step.Attachments {
			if item == nil {
				continue
			}
			inline, hasContent := attachmentContentState(item)
			if !inline || !hasContent {
				continue
			}
			content, ok := item["content"].(string)
			if !ok {
				return fmt.Errorf("inline step attachment content is not a string")
			}
			if item["content_encoding"] == "base64" {
				decoded, err := base64.StdEncoding.DecodeString(content)
				if err != nil {
					return fmt.Errorf("decode inline step attachment: %w", err)
				}
				*size += int64(len(decoded))
			} else {
				*size += int64(len(content))
			}
			*count++
		}
		if err := countStepAttachments(step.Steps, count, size); err != nil {
			return err
		}
		if step.Metadata != nil {
			for _, key := range []string{"attachments", "attachments_json", "step.attachments", "pw:attachments"} {
				raw, ok := step.Metadata[key].(string)
				if !ok || raw == "" {
					continue
				}
				var items []legacyStepAttachment
				if err := json.Unmarshal([]byte(raw), &items); err != nil {
					var single legacyStepAttachment
					if err := json.Unmarshal([]byte(raw), &single); err != nil {
						continue
					}
					items = []legacyStepAttachment{single}
				}
				for _, item := range items {
					if item.Body == "" {
						continue
					}
					content := []byte(item.Body)
					if item.Encoding == "base64" {
						decoded, err := base64.StdEncoding.DecodeString(item.Body)
						if err != nil {
							return fmt.Errorf("decode legacy step attachment: %w", err)
						}
						content = decoded
					}
					*count++
					*size += int64(len(content))
				}
			}
		}
	}
	return nil
}

func migrateAttemptAttachments(ctx context.Context, driver storage.Driver, attempt *m.TestAttempt) (map[string]interface{}, int64, int64, int64, error) {
	updates := make(map[string]interface{})
	var found, moved, bytesMoved int64
	scope := storage.AttachmentScope{RunID: attempt.RunID, TestID: attempt.TestID, AttemptIndex: attempt.AttemptIndex}
	migrateMaps := func(items []map[string]interface{}, itemScope storage.AttachmentScope) (bool, error) {
		changed := false
		for _, item := range items {
			if item == nil {
				continue
			}
			isInline, hasContent := attachmentContentState(item)
			if !isInline || !hasContent {
				continue
			}
			found++
			if err := migrateInlineAttachment(ctx, driver, itemScope, item); err != nil {
				return changed, err
			}
			moved++
			bytesMoved += attachmentSize(item["size"])
			changed = true
		}
		return changed, nil
	}

	changed, err := migrateMaps(attempt.Attachments, scope)
	if err != nil {
		return nil, found, moved, bytesMoved, err
	}
	if changed {
		encoded, err := json.Marshal(attempt.Attachments)
		if err != nil {
			return nil, found, moved, bytesMoved, fmt.Errorf("encode test attachments: %w", err)
		}
		updates["attachments"] = string(encoded)
	}

	if attempt.Steps != nil {
		var steps []*m.StepDocument
		if err := json.Unmarshal(*attempt.Steps, &steps); err != nil {
			return nil, found, moved, bytesMoved, fmt.Errorf("decode steps: %w", err)
		}
		changed, err := migrateStepAttachments(ctx, driver, scope, steps, &found, &moved, &bytesMoved)
		if err != nil {
			return nil, found, moved, bytesMoved, err
		}
		if changed {
			encoded, err := json.Marshal(steps)
			if err != nil {
				return nil, found, moved, bytesMoved, fmt.Errorf("encode steps: %w", err)
			}
			updates["steps"] = encoded
		}
	}

	failuresChanged := false
	for _, failure := range attempt.Failures {
		if failure == nil {
			continue
		}
		changed, err := migrateMaps(failure.Attachments, scope)
		if err != nil {
			return nil, found, moved, bytesMoved, err
		}
		failuresChanged = failuresChanged || changed
	}
	if failuresChanged {
		encoded, err := json.Marshal(attempt.Failures)
		if err != nil {
			return nil, found, moved, bytesMoved, fmt.Errorf("encode failures: %w", err)
		}
		updates["failures"] = string(encoded)
	}
	errorsChanged := false
	for _, errorDoc := range attempt.Errors {
		if errorDoc == nil {
			continue
		}
		changed, err := migrateMaps(errorDoc.Attachments, scope)
		if err != nil {
			return nil, found, moved, bytesMoved, err
		}
		errorsChanged = errorsChanged || changed
	}
	if errorsChanged {
		encoded, err := json.Marshal(attempt.Errors)
		if err != nil {
			return nil, found, moved, bytesMoved, fmt.Errorf("encode errors: %w", err)
		}
		updates["errors"] = string(encoded)
	}
	return updates, found, moved, bytesMoved, nil
}

func migrateStepAttachments(ctx context.Context, driver storage.Driver, scope storage.AttachmentScope, steps []*m.StepDocument, found, moved, bytesMoved *int64) (bool, error) {
	changed := false
	for _, step := range steps {
		if step == nil {
			continue
		}
		stepScope := scope
		stepScope.StepID = step.ID
		stepChanged, err := migrateAttachmentMaps(ctx, driver, stepScope, step.Attachments, found, moved, bytesMoved)
		if err != nil {
			return changed, err
		}
		changed = changed || stepChanged
		if step.Metadata != nil {
			metadataChanged, err := migrateLegacyStepMetadata(ctx, driver, stepScope, step.Metadata, found, moved, bytesMoved)
			if err != nil {
				return changed, err
			}
			changed = changed || metadataChanged
		}
		childChanged, err := migrateStepAttachments(ctx, driver, scope, step.Steps, found, moved, bytesMoved)
		if err != nil {
			return changed, err
		}
		changed = changed || childChanged
	}
	return changed, nil
}

func migrateAttachmentMaps(ctx context.Context, driver storage.Driver, scope storage.AttachmentScope, items []map[string]interface{}, found, moved, bytesMoved *int64) (bool, error) {
	changed := false
	for _, item := range items {
		if item == nil {
			continue
		}
		isInline, hasContent := attachmentContentState(item)
		if !isInline || !hasContent {
			continue
		}
		*found++
		if err := migrateInlineAttachment(ctx, driver, scope, item); err != nil {
			return changed, err
		}
		*moved++
		*bytesMoved += attachmentSize(item["size"])
		changed = true
	}
	return changed, nil
}

func migrateLegacyStepMetadata(ctx context.Context, driver storage.Driver, scope storage.AttachmentScope, metadata map[string]interface{}, found, moved, bytesMoved *int64) (bool, error) {
	changed := false
	for _, key := range []string{"attachments", "attachments_json", "step.attachments", "pw:attachments"} {
		raw, ok := metadata[key].(string)
		if !ok || raw == "" {
			continue
		}
		var items []legacyStepAttachment
		if err := json.Unmarshal([]byte(raw), &items); err != nil {
			var single legacyStepAttachment
			if err := json.Unmarshal([]byte(raw), &single); err != nil {
				continue
			}
			items = []legacyStepAttachment{single}
		}
		for i := range items {
			item := &items[i]
			if item.Body == "" {
				continue
			}
			*found++
			content := []byte(item.Body)
			if item.Encoding == "base64" {
				decoded, err := base64.StdEncoding.DecodeString(item.Body)
				if err != nil {
					return changed, fmt.Errorf("decode legacy step attachment: %w", err)
				}
				content = decoded
			}
			mimeType := item.MimeType
			if mimeType == "" {
				mimeType = item.ContentType
			}
			if mimeType == "" {
				mimeType = "application/octet-stream"
			}
			metadata, err := uploadAndVerify(ctx, driver, scope, item.Name, mimeType, content)
			if err != nil {
				return changed, err
			}
			item.Body = ""
			item.Encoding = ""
			item.URI = storage.S3ReferenceURIWithMetadata(storage.S3AttachmentReference{
				StorageKey: metadata.StorageKey,
				Size:       metadata.Size,
			})
			*moved++
			*bytesMoved += metadata.Size
			changed = true
		}
		if changed {
			encoded, err := json.Marshal(items)
			if err != nil {
				return changed, fmt.Errorf("encode legacy step attachment metadata: %w", err)
			}
			metadata[key] = string(encoded)
		}
	}
	return changed, nil
}

func attachmentContentState(item map[string]interface{}) (bool, bool) {
	if storageType, _ := item["storage"].(string); storageType != "" && storageType != "inline" {
		return false, false
	}
	_, hasContent := item["content"]
	return true, hasContent
}

func migrateInlineAttachment(ctx context.Context, driver storage.Driver, scope storage.AttachmentScope, item map[string]interface{}) error {
	content, ok := item["content"].(string)
	if !ok {
		return fmt.Errorf("inline attachment content is not a string")
	}
	contentBytes := []byte(content)
	if item["content_encoding"] == "base64" {
		decoded, err := base64.StdEncoding.DecodeString(content)
		if err != nil {
			return fmt.Errorf("decode inline attachment: %w", err)
		}
		contentBytes = decoded
	}
	name, _ := item["name"].(string)
	mimeType, _ := item["mime_type"].(string)
	if mimeType == "" {
		mimeType = "application/octet-stream"
	}
	metadata, err := uploadAndVerify(ctx, driver, scope, name, mimeType, contentBytes)
	if err != nil {
		return err
	}
	item["storage"] = "s3"
	item["storage_key"] = metadata.StorageKey
	item["storage_uri"] = metadata.StorageURI
	item["size"] = metadata.Size
	item["uploaded_at"] = metadata.UploadedAt
	delete(item, "content")
	delete(item, "content_encoding")
	return nil
}

func uploadAndVerify(ctx context.Context, driver storage.Driver, scope storage.AttachmentScope, name, mimeType string, content []byte) (*storage.AttachmentMetadata, error) {
	uploaded, err := driver.Upload(ctx, scope, name, mimeType, bytes.NewReader(content))
	if err != nil {
		return nil, fmt.Errorf("upload attachment to S3: %w", err)
	}
	if uploaded == nil || uploaded.Size != int64(len(content)) {
		return nil, fmt.Errorf("S3 upload size verification failed")
	}
	if err := storage.ValidateStorageKeyScope(uploaded.StorageKey, scope); err != nil {
		return nil, fmt.Errorf("S3 upload returned an invalid object key: %w", err)
	}
	stored, err := driver.GetMetadata(ctx, uploaded.StorageKey)
	if err != nil {
		return nil, fmt.Errorf("verify S3 attachment: %w", err)
	}
	if stored == nil || stored.StorageKey != uploaded.StorageKey || stored.Size != int64(len(content)) ||
		(uploaded.ID != "" && stored.ID != uploaded.ID) {
		return nil, fmt.Errorf("S3 attachment size mismatch after upload")
	}
	return uploaded, nil
}

func attachmentSize(raw interface{}) int64 {
	switch size := raw.(type) {
	case int:
		return int64(size)
	case int64:
		return size
	case float64:
		return int64(size)
	default:
		return 0
	}
}

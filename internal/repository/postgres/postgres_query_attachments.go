package postgres

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"strings"

	m "github.com/stanterprise/observer/internal/models"
	"gorm.io/gorm"
)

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

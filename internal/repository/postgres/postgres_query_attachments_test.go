package postgres

import (
	"context"
	"encoding/json"
	"testing"

	m "github.com/stanterprise/observer/internal/models"
	"gorm.io/gorm"
)

func TestFindAttachmentByStorageKeyFiltersCandidates(t *testing.T) {
	repo := newSQLitePostgresRepository(t)
	ctx := context.Background()

	stepKey := "run-1/test-1/0/step-1/abc.txt"
	steps := m.Step(mustJSON(t, []*m.StepDocument{{
		ID: "parent",
		Steps: []*m.StepDocument{{
			ID:          "step-1",
			Attachments: []map[string]interface{}{{"storage_key": stepKey, "storage": "s3"}},
		}},
	}}))
	attempts := []m.TestAttempt{
		{ID: "a-steps", RunID: "run-1", TestID: "test-1", Steps: &steps},
		{
			ID: "a-failure", RunID: "run-1", TestID: "test-2",
			Failures: []*m.TestFailureDocument{{Attachments: []map[string]interface{}{{"storage_key": "run-1/test-2/0/_test/a_b.png", "storage": "s3"}}}},
		},
		{
			ID: "a-legacy", RunID: "run-2", TestID: "test-3",
			Attachments: []map[string]interface{}{{"storage_key": "attachments/550e8400-e29b-41d4-a716-446655440000.txt", "storage": "inline"}},
		},
	}
	for i := range attempts {
		if err := repo.db.Create(&attempts[i]).Error; err != nil {
			t.Fatalf("create attempt %s: %v", attempts[i].ID, err)
		}
	}

	got, err := repo.FindAttachmentByStorageKey(ctx, stepKey)
	if err != nil || got == nil || got["storage_key"] != stepKey {
		t.Fatalf("step lookup = %v, %v", got, err)
	}

	got, err = repo.FindAttachmentByStorageKey(ctx, "run-1/test-2/0/_test/a_b.png")
	if err != nil || got == nil || got["storage"] != "s3" {
		t.Fatalf("failure lookup = %v, %v", got, err)
	}

	got, err = repo.FindAttachmentByStorageKey(ctx, "attachments/550e8400-e29b-41d4-a716-446655440000.txt")
	if err != nil || got == nil || got["storage"] != "inline" {
		t.Fatalf("legacy lookup = %v, %v", got, err)
	}

	got, err = repo.FindAttachmentByStorageKey(ctx, "run-1/test-%/0/_test/missing.png")
	if err != nil || got != nil {
		t.Fatalf("missing lookup = %v, %v", got, err)
	}
}

func TestFindAttachmentByStorageKeySkipsFallbackForScopedMiss(t *testing.T) {
	repo := newSQLitePostgresRepository(t)
	ctx := context.Background()

	var attemptQueries int
	if err := repo.db.Callback().Query().After("gorm:query").Register(
		"test:count_attachment_lookup_queries",
		func(db *gorm.DB) {
			if db.Statement.Table == "test_attempts" {
				attemptQueries++
			}
		},
	); err != nil {
		t.Fatalf("register query callback: %v", err)
	}

	got, err := repo.FindAttachmentByStorageKey(ctx, "run-1/test-1/0/_test/missing.png")
	if err != nil || got != nil {
		t.Fatalf("scoped miss = %v, %v", got, err)
	}
	if attemptQueries != 1 {
		t.Fatalf("attempt queries after scoped miss = %d, want 1 scoped query", attemptQueries)
	}

	got, err = repo.FindAttachmentByStorageKey(ctx, "attachments/not-a-uuid.txt")
	if err != nil || got != nil {
		t.Fatalf("invalid legacy key = %v, %v", got, err)
	}
	if attemptQueries != 1 {
		t.Fatalf("attempt queries after invalid legacy key = %d, want no additional query", attemptQueries)
	}
}

func TestGetTestAttachmentsCollectsAttemptStepFailureAndErrorItems(t *testing.T) {
	repo := newSQLitePostgresRepository(t)
	ctx := context.Background()
	steps := m.Step(mustJSON(t, []*m.StepDocument{{
		ID: "step-1",
		Attachments: []map[string]interface{}{{
			"name": "step.txt", "storage": "inline", "content": "c3RlcA==",
		}},
		Steps: []*m.StepDocument{{
			ID: "child",
			Attachments: []map[string]interface{}{{
				"name": "child.txt", "storage": "inline", "content": "Y2hpbGQ=",
			}},
		}},
		Metadata: map[string]interface{}{
			"attachments": `[{"name":"metadata.txt","mime_type":"text/plain","body":"metadata body"}]`,
		},
	}}))
	attempt := m.TestAttempt{
		ID: "attempt-1", RunID: "run-1", TestID: "test-1", AttemptIndex: 0,
		Attachments: []map[string]interface{}{{"name": "test.txt", "storage": "inline", "content": "dGVzdA=="}},
		Steps:       &steps,
		Failures:    []*m.TestFailureDocument{{Attachments: []map[string]interface{}{{"name": "failure.txt", "storage": "inline", "content": "ZmFpbHVyZQ=="}}}},
		Errors:      []*m.TestErrorDocument{{Attachments: []map[string]interface{}{{"name": "error.txt", "storage": "inline", "content": "ZXJyb3I="}}}},
	}
	if err := repo.db.Create(&attempt).Error; err != nil {
		t.Fatal(err)
	}

	got, err := repo.GetTestAttachments(ctx, "run-1", "test-1")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 6 {
		t.Fatalf("attachment count = %d, want 6", len(got))
	}
	for i, name := range []string{"test.txt", "step.txt", "metadata.txt", "child.txt", "failure.txt", "error.txt"} {
		if got[i].Attachment["name"] != name || got[i].ID == "" {
			t.Fatalf("attachment %d = %+v, want %q and an ID", i, got[i], name)
		}
	}
}

func TestPostgresAttachmentMetadataProjectionAndStableLookup(t *testing.T) {
	fx := newPostgresFixture(t)
	repo := fx.repo
	runID, testID, suiteID := "attachment-run", "attachment-test", "attachment-suite"
	seedRunSuite(t, fx.db, runID, suiteID)
	if err := fx.db.Create(&m.Test{ID: testID, RunID: runID, SuiteID: &suiteID}).Error; err != nil {
		t.Fatal(err)
	}
	steps := m.Step(mustJSON(t, []*m.StepDocument{{
		ID: "step-1",
		Attachments: []map[string]interface{}{{
			"name": "step.txt", "storage": "inline", "content": "c3RlcA==",
		}},
		Steps: []*m.StepDocument{{
			ID: "child-step",
			Attachments: []map[string]interface{}{{
				"name": "child.txt", "storage": "inline", "content": "Y2hpbGQ=",
			}},
		}},
		Metadata: map[string]interface{}{
			"pw:attachments": `[{"name":"legacy.txt","contentType":"text/plain","body":"bGVnYWN5","encoding":"base64"}]`,
		},
	}}))
	attempt := m.TestAttempt{
		ID: "attachment-attempt", RunID: runID, TestID: testID, AttemptIndex: 0,
		Attachments: []map[string]interface{}{{
			"name": "inline.txt", "mime_type": "text/plain", "storage": "inline",
			"content_encoding": "base64", "content": "aW5saW5l",
		}},
		Steps:    &steps,
		Failures: []*m.TestFailureDocument{{Attachments: []map[string]interface{}{{"name": "failure.txt", "content": "ZmFpbHVyZQ=="}}}},
		Errors:   []*m.TestErrorDocument{{Attachments: []map[string]interface{}{{"name": "error.txt", "content": "ZXJyb3I="}}}},
	}
	if err := fx.db.Create(&attempt).Error; err != nil {
		t.Fatal(err)
	}

	listed, err := repo.GetTestAttachments(context.Background(), runID, testID)
	if err != nil {
		t.Fatal(err)
	}
	if len(listed) != 6 {
		t.Fatalf("listed %d attachments, want 6", len(listed))
	}
	var inlineID string
	for _, item := range listed {
		if _, ok := item.Attachment["content"]; ok {
			t.Fatalf("metadata projection retained content: %+v", item.Attachment)
		}
		if _, ok := item.Attachment["body"]; ok {
			t.Fatalf("metadata projection retained legacy body: %+v", item.Attachment)
		}
		if item.Attachment["name"] == "inline.txt" {
			inlineID = item.ID
		}
	}
	if inlineID == "" {
		t.Fatal("inline attachment was not listed")
	}

	if err := fx.db.Create(&m.TestAttempt{
		ID: "earlier-attempt", RunID: runID, TestID: testID, AttemptIndex: -1,
		Attachments: []map[string]interface{}{{
			"name": "earlier.txt", "storage": "inline", "content": "ZWFybGllcg==",
		}},
	}).Error; err != nil {
		t.Fatal(err)
	}
	item, err := repo.GetTestAttachmentByID(context.Background(), runID, testID, inlineID)
	if err != nil {
		t.Fatal(err)
	}
	if item == nil || item.Attachment["content"] != "aW5saW5l" {
		t.Fatalf("stable attachment lookup returned %+v, want original inline body", item)
	}
}

func mustJSON(t *testing.T, v interface{}) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return b
}

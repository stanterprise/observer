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

func mustJSON(t *testing.T, v interface{}) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return b
}

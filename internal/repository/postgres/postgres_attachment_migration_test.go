package postgres

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"testing"

	m "github.com/stanterprise/observer/internal/models"
	"github.com/stanterprise/observer/internal/storage"
)

type migrationTestDriver struct {
	storage.Driver
	objects map[string][]byte
	uploads int
}

func (d *migrationTestDriver) Name() string { return "s3" }

func (d *migrationTestDriver) Upload(_ context.Context, scope storage.AttachmentScope, name, mimeType string, content io.Reader) (*storage.AttachmentMetadata, error) {
	data, err := io.ReadAll(content)
	if err != nil {
		return nil, err
	}
	stepID := scope.StepID
	if stepID == "" {
		stepID = "_test"
	}
	d.uploads++
	key := fmt.Sprintf("%s/%s/%d/%s/object-%d", scope.RunID, scope.TestID, scope.AttemptIndex, stepID, d.uploads)
	if d.objects == nil {
		d.objects = make(map[string][]byte)
	}
	d.objects[key] = append([]byte(nil), data...)
	return &storage.AttachmentMetadata{
		Name: name, MimeType: mimeType, Size: int64(len(data)), StorageKey: key,
		StorageURI: "s3://bucket/" + key,
	}, nil
}

func (d *migrationTestDriver) GetMetadata(_ context.Context, key string) (*storage.AttachmentMetadata, error) {
	data, ok := d.objects[key]
	if !ok {
		return nil, fmt.Errorf("object not found")
	}
	return &storage.AttachmentMetadata{StorageKey: key, Size: int64(len(data))}, nil
}

func TestMigrateInlineAttachmentsIsDryRunSafeAndResumable(t *testing.T) {
	repo := newSQLitePostgresRepository(t)
	inline := map[string]interface{}{
		"name": "test.txt", "mime_type": "text/plain", "storage": "inline",
		"content_encoding": "base64", "content": base64.StdEncoding.EncodeToString([]byte("test body")),
	}
	steps := m.Step(mustJSON(t, []*m.StepDocument{{
		ID: "step-1",
		Attachments: []map[string]interface{}{{
			"name": "step.txt", "mime_type": "text/plain", "storage": "inline",
			"content_encoding": "base64", "content": base64.StdEncoding.EncodeToString([]byte("step body")),
		}},
		Metadata: map[string]interface{}{
			"attachments": `[{"name":"metadata.txt","mime_type":"text/plain","body":"metadata body"}]`,
		},
	}}))
	attempt := m.TestAttempt{
		ID: "attempt-1", RunID: "run-1", TestID: "test-1", AttemptIndex: 1,
		Attachments: []map[string]interface{}{inline},
		Steps:       &steps,
		Failures:    []*m.TestFailureDocument{{Attachments: []map[string]interface{}{{"name": "failure.txt", "mime_type": "text/plain", "content": "failure body"}}}},
		Errors:      []*m.TestErrorDocument{{Attachments: []map[string]interface{}{{"name": "error.txt", "mime_type": "text/plain", "content": "error body"}}}},
	}
	if err := repo.db.Create(&attempt).Error; err != nil {
		t.Fatal(err)
	}
	driver := &migrationTestDriver{}
	ctx := context.Background()

	dryRun, err := repo.MigrateInlineAttachments(ctx, driver, 1, true, nil)
	if err != nil {
		t.Fatal(err)
	}
	if dryRun.AttachmentsFound != 5 || dryRun.AttachmentsMoved != 0 || driver.uploads != 0 {
		t.Fatalf("dry run uploaded or miscounted attachments: stats=%+v uploads=%d", dryRun, driver.uploads)
	}

	migrated, err := repo.MigrateInlineAttachments(ctx, driver, 1, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	if migrated.AttachmentsFound != 5 || migrated.AttachmentsMoved != 5 || driver.uploads != 5 {
		t.Fatalf("unexpected migration result: stats=%+v uploads=%d", migrated, driver.uploads)
	}
	if migrated.BytesMoved != int64(len("test body")+len("step body")+len("metadata body")+len("failure body")+len("error body")) {
		t.Fatalf("migrated byte count = %d", migrated.BytesMoved)
	}

	var stored m.TestAttempt
	if err := repo.db.First(&stored, "id = ?", attempt.ID).Error; err != nil {
		t.Fatal(err)
	}
	for _, item := range stored.Attachments {
		if item["storage"] != "s3" || item["content"] != nil {
			t.Fatalf("test attachment was not externalized: %v", item)
		}
	}
	var migratedSteps []*m.StepDocument
	if stored.Steps == nil || json.Unmarshal(*stored.Steps, &migratedSteps) != nil {
		t.Fatal("migrated steps could not be decoded")
	}
	if migratedSteps[0].Attachments[0]["storage"] != "s3" || migratedSteps[0].Attachments[0]["content"] != nil {
		t.Fatalf("step attachment was not externalized: %v", migratedSteps[0].Attachments[0])
	}
	var metadataAttachments []map[string]interface{}
	if err := json.Unmarshal([]byte(migratedSteps[0].Metadata["attachments"].(string)), &metadataAttachments); err != nil {
		t.Fatal(err)
	}
	if metadataAttachments[0]["body"] != nil || metadataAttachments[0]["uri"] == nil {
		t.Fatalf("step metadata still contains body data: %v", metadataAttachments[0])
	}
	if stored.Failures[0].Attachments[0]["storage"] != "s3" || stored.Errors[0].Attachments[0]["storage"] != "s3" {
		t.Fatal("failure or error attachment was not externalized")
	}

	again, err := repo.MigrateInlineAttachments(ctx, driver, 1, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	if again.AttachmentsFound != 0 || again.AttachmentsMoved != 0 || driver.uploads != 5 {
		t.Fatalf("rerun was not idempotent: stats=%+v uploads=%d", again, driver.uploads)
	}
	if !bytes.Equal(driver.objects["run-1/test-1/1/_test/object-1"], []byte("test body")) {
		t.Fatal("S3 object contents do not match the migrated attachment")
	}
}

package consumer

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	m "github.com/stanterprise/observer/internal/models"
	"github.com/stanterprise/observer/pkg/storage"
	"github.com/stanterprise/proto-go/testsystem/v1/common"
	"github.com/stanterprise/proto-go/testsystem/v1/entities"
	"github.com/stanterprise/proto-go/testsystem/v1/events"
	"google.golang.org/protobuf/encoding/protojson"
)

func TestHandleStepEndUploadsScopedAttachments(t *testing.T) {
	dir := t.TempDir()
	driver, err := storage.NewLocalDriver(storage.Config{LocalBasePath: dir, LocalBaseURL: "http://local"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	consumer := &NATSConsumer{storageDriver: driver, logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	content := bytes.Repeat([]byte("x"), 100*1024)
	payload, err := protojson.Marshal(&events.StepEndEventRequest{Step: &entities.StepRun{
		Id: "step-1", RunId: "run-1", TestCaseId: "test-1", RetryIndex: 3,
		Attachments: []*common.Attachment{{
			Name: "trace.txt", MimeType: "text/plain",
			Payload: &common.Attachment_Content{Content: content},
		}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err := consumer.handleStepEnd(context.Background(), payload); err != nil {
		t.Fatal(err)
	}
	files, err := filepath.Glob(filepath.Join(dir, "run-1", "test-1", "3", "step-1", "*.txt"))
	if err != nil || len(files) != 1 {
		t.Fatalf("step upload not found in its scope: %v, %v", files, err)
	}
	stored, err := os.ReadFile(files[0])
	if err != nil || !bytes.Equal(stored, content) {
		t.Fatalf("step attachment contents differ: %v", err)
	}
}

func TestAttachmentThresholdAndScope(t *testing.T) {
	driver, err := storage.NewLocalDriver(storage.Config{LocalBasePath: t.TempDir(), LocalBaseURL: "http://local"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	consumer := &NATSConsumer{storageDriver: driver, logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	for _, size := range []int{100*1024 - 1, 100 * 1024} {
		content := bytes.Repeat([]byte("x"), size)
		attachment, err := consumer.processAttachment(context.Background(), &common.Attachment{
			Name: "original.txt", MimeType: "text/plain", Payload: &common.Attachment_Content{Content: content},
		}, storage.AttachmentScope{RunID: "run-1", TestID: "test-1", AttemptIndex: 2, StepID: "step-1"})
		if err != nil {
			t.Fatal(err)
		}
		if size < 100*1024 {
			if attachment["storage"] != "inline" {
				t.Fatal("small attachment was not kept inline")
			}
		} else {
			key, _ := attachment["storage_key"].(string)
			if attachment["storage"] != "local" || !strings.HasPrefix(key, "run-1/test-1/2/step-1/") {
				t.Fatalf("large attachment not scoped: %+v", attachment)
			}
		}
	}
}

func TestEnsureRelationalTestSuiteIDUsesRawSuiteID(t *testing.T) {
	relationalTest := &m.Test{ID: "test-123", RunID: "run-123"}

	ensureRelationalTestSuiteID(relationalTest, "suite-123")

	if relationalTest.SuiteID == nil {
		t.Fatal("SuiteID was not assigned")
	}
	if *relationalTest.SuiteID != "suite-123" {
		t.Fatalf("SuiteID = %q, want suite-123", *relationalTest.SuiteID)
	}
}

package consumer

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	m "github.com/stanterprise/observer/internal/models"
	"github.com/stanterprise/observer/internal/storage"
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

type testS3AttachmentDriver struct {
	storage.Driver
	uploadErr error
	uploads   int
}

func (d *testS3AttachmentDriver) Name() string { return "s3" }

func (d *testS3AttachmentDriver) Upload(_ context.Context, scope storage.AttachmentScope, name, mimeType string, content io.Reader) (*storage.AttachmentMetadata, error) {
	d.uploads++
	if d.uploadErr != nil {
		return nil, d.uploadErr
	}
	data, err := io.ReadAll(content)
	if err != nil {
		return nil, err
	}
	key := scope.RunID + "/" + scope.TestID + "/" + "2/" + "_test/" + name
	return &storage.AttachmentMetadata{
		StorageKey: key,
		StorageURI: storage.S3ReferenceURI(key),
		Size:       int64(len(data)),
	}, nil
}

func TestS3AttachmentsAlwaysUploadAndNeverFallBackInline(t *testing.T) {
	for _, content := range [][]byte{[]byte("small"), {}} {
		driver := &testS3AttachmentDriver{}
		consumer := &NATSConsumer{storageDriver: driver, logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
		attachment, err := consumer.processAttachment(context.Background(), &common.Attachment{
			Name: "file.txt", MimeType: "text/plain",
			Payload: &common.Attachment_Content{Content: content},
		}, storage.AttachmentScope{RunID: "run-1", TestID: "test-1", AttemptIndex: 2})
		if err != nil {
			t.Fatal(err)
		}
		if driver.uploads != 1 || attachment["storage"] != "s3" || attachment["content"] != nil {
			t.Fatalf("S3 attachment was not stored exclusively: uploads=%d attachment=%v", driver.uploads, attachment)
		}
	}

	driver := &testS3AttachmentDriver{uploadErr: errors.New("S3 unavailable")}
	consumer := &NATSConsumer{storageDriver: driver, logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	if _, err := consumer.processAttachment(context.Background(), &common.Attachment{
		Name: "file.txt", MimeType: "text/plain",
		Payload: &common.Attachment_Content{Content: []byte("body")},
	}, storage.AttachmentScope{RunID: "run-1", TestID: "test-1", AttemptIndex: 2}); err == nil {
		t.Fatal("S3 upload failure was silently accepted")
	}
}

func TestProcessAttachmentResolvesIngestionS3Reference(t *testing.T) {
	consumer := &NATSConsumer{logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	scope := storage.AttachmentScope{RunID: "run-1", TestID: "test-1", AttemptIndex: 2, StepID: "step-1"}
	key := "run-1/test-1/2/step-1/hash.txt"
	attachment, err := consumer.processAttachment(context.Background(), &common.Attachment{
		Name: "file.txt", MimeType: "text/plain",
		Payload: &common.Attachment_Uri{Uri: storage.S3ReferenceURIWithMetadata(storage.S3AttachmentReference{
			StorageKey: key,
			Size:       12,
		})},
	}, scope)
	if err != nil {
		t.Fatal(err)
	}
	if attachment["storage"] != "s3" || attachment["storage_key"] != key || attachment["size"] != int64(12) {
		t.Fatalf("unexpected stored reference metadata: %v", attachment)
	}

	_, err = consumer.processAttachment(context.Background(), &common.Attachment{
		Name: "file.txt", MimeType: "text/plain",
		Payload: &common.Attachment_Uri{Uri: storage.S3ReferenceURI("run-2/test-1/2/step-1/hash.txt")},
	}, scope)
	if err == nil {
		t.Fatal("accepted an S3 reference outside the event scope")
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

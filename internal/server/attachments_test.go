package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/stanterprise/observer/internal/storage"
	"github.com/stanterprise/proto-go/testsystem/v1/common"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type ingestionAttachmentDriver struct {
	storage.Driver
	content []byte
	err     error
	stepID  string
}

func (d *ingestionAttachmentDriver) Name() string { return "s3" }

func (d *ingestionAttachmentDriver) Upload(_ context.Context, scope storage.AttachmentScope, _, _ string, content io.Reader) (*storage.AttachmentMetadata, error) {
	if d.err != nil {
		return nil, d.err
	}
	if scope.RunID != "run-1" || scope.TestID != "test-1" || scope.AttemptIndex != 2 || scope.StepID != d.stepID {
		return nil, errors.New("unexpected attachment scope")
	}
	var err error
	d.content, err = io.ReadAll(content)
	stepID := scope.StepID
	if stepID == "" {
		stepID = "_test"
	}
	return &storage.AttachmentMetadata{
		StorageKey: "run-1/test-1/2/" + stepID + "/hash.txt",
		StorageURI: "s3://bucket/run-1/test-1/2/" + stepID + "/hash.txt",
		Size:       int64(len(d.content)),
		UploadedAt: time.Now(),
	}, err
}

func TestPrepareAttachmentsUploadsAndReplacesBodies(t *testing.T) {
	for _, content := range [][]byte{[]byte("small body"), {}} {
		driver := &ingestionAttachmentDriver{}
		server := NewWithPublisherAndStorage(slog.Default(), nil, driver)
		attachment := &common.Attachment{
			Name:     "trace.txt",
			MimeType: "text/plain",
			Payload:  &common.Attachment_Content{Content: content},
		}

		if err := server.prepareAttachments(context.Background(), []*common.Attachment{attachment}, storage.AttachmentScope{
			RunID: "run-1", TestID: "test-1", AttemptIndex: 2,
		}); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(driver.content, content) {
			t.Fatalf("uploaded bytes = %q, want %q", driver.content, content)
		}
		if got := attachment.GetUri(); got != storage.S3ReferenceURIWithMetadata(storage.S3AttachmentReference{
			StorageKey: "run-1/test-1/2/_test/hash.txt",
			Size:       int64(len(content)),
		}) {
			t.Fatalf("attachment URI = %q, expected S3 reference", got)
		}
		if _, ok := attachment.GetPayload().(*common.Attachment_Uri); !ok {
			t.Fatal("attachment body remains in the event payload")
		}
	}
}

func TestPrepareStepMetadataAttachmentsUploadsAndReplacesBodies(t *testing.T) {
	driver := &ingestionAttachmentDriver{stepID: "step-1"}
	server := NewWithPublisherAndStorage(slog.Default(), nil, driver)
	metadata := map[string]string{
		"pw:attachments": `[{"name":"trace.txt","contentType":"text/plain","body":"aGVsbG8=","encoding":"base64"}]`,
	}
	scope := storage.AttachmentScope{RunID: "run-1", TestID: "test-1", AttemptIndex: 2, StepID: "step-1"}

	if err := server.prepareStepMetadataAttachments(context.Background(), metadata, scope); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(driver.content, []byte("hello")) {
		t.Fatalf("uploaded bytes = %q, want %q", driver.content, "hello")
	}
	var attachments []stepMetadataAttachment
	if err := json.Unmarshal([]byte(metadata["pw:attachments"]), &attachments); err != nil {
		t.Fatal(err)
	}
	if len(attachments) != 1 || attachments[0].Body != "" || attachments[0].Encoding != "" {
		t.Fatalf("step attachment body was not removed: %#v", attachments)
	}
	key, isReference, err := storage.ParseS3ReferenceURI(attachments[0].URI)
	if err != nil || !isReference || key != "run-1/test-1/2/step-1/hash.txt" {
		t.Fatalf("step attachment URI = %q, isReference = %t, err = %v", attachments[0].URI, isReference, err)
	}
}

func TestPrepareAttachmentsReturnsUnavailableOnUploadFailure(t *testing.T) {
	server := NewWithPublisherAndStorage(slog.Default(), nil, &ingestionAttachmentDriver{err: errors.New("S3 unavailable")})
	attachment := &common.Attachment{
		Name: "trace.txt", MimeType: "text/plain",
		Payload: &common.Attachment_Content{Content: []byte("body")},
	}
	err := server.prepareAttachments(context.Background(), []*common.Attachment{attachment}, storage.AttachmentScope{
		RunID: "run-1", TestID: "test-1", AttemptIndex: 2,
	})
	if status.Code(err) != codes.Unavailable {
		t.Fatalf("upload failure status = %s, want Unavailable", status.Code(err))
	}
	if _, ok := attachment.GetPayload().(*common.Attachment_Content); !ok {
		t.Fatal("failed upload should leave the original content intact")
	}
}

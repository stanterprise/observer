package storage

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

func TestScopedUploads(t *testing.T) {
	ctx := context.Background()
	content := []byte("hello world")
	hash := "b94d27b9934d3e08a52e52d7da7dabfac484efe37a5380ee9088f7ace2efcde9"
	scope := AttachmentScope{RunID: "run-1", TestID: "test-1", AttemptIndex: 2, StepID: "step-1"}
	key := "run-1/test-1/2/step-1/" + hash + ".txt"
	objects := make(map[string][]byte)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Amz-Meta-Original-Name") != "" {
			t.Error("original name leaked into S3 metadata")
		}

		if r.Method != http.MethodPut {
			t.Errorf("unexpected request method: %s", r.Method)
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}
		objects[strings.TrimPrefix(r.URL.Path, "/bucket/")] = body
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	s3Driver, err := NewS3Driver(Config{
		S3Endpoint: server.URL, S3Bucket: "bucket", S3Region: "us-east-1",
		S3AccessKeyID: "test", S3SecretAccessKey: "test", S3UsePathStyle: true,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	localDriver, err := NewLocalDriver(Config{LocalBasePath: t.TempDir(), LocalBaseURL: "http://local/api/attachments"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, driver := range []Driver{localDriver, s3Driver} {
		t.Run(driver.Name(), func(t *testing.T) {
			metadata, err := driver.Upload(ctx, scope, "../../unsafe.exe\r\n", "text/plain; charset=utf-8", bytes.NewReader(content))
			if err != nil {
				t.Fatal(err)
			}
			if metadata.StorageKey != key || metadata.ID != hash || metadata.Name != "unsafe.exe" {
				t.Fatalf("unexpected upload metadata: %+v", metadata)
			}
			again, err := driver.Upload(ctx, scope, "other.txt", "text/plain", bytes.NewReader(content))
			if err != nil || again.StorageKey != key {
				t.Fatalf("repeat content key = %+v, error = %v", again, err)
			}
			changed, err := driver.Upload(ctx, scope, "other.txt", "text/plain", strings.NewReader("different bytes"))
			if err != nil || changed.StorageKey == key {
				t.Fatalf("different content collided: %+v, error = %v", changed, err)
			}
			for _, other := range []AttachmentScope{
				{RunID: "run-2", TestID: "test-1", AttemptIndex: 2, StepID: "step-1"},
				{RunID: "run-1", TestID: "test-2", AttemptIndex: 2, StepID: "step-1"},
				{RunID: "run-1", TestID: "test-1", AttemptIndex: 3, StepID: "step-1"},
				{RunID: "run-1", TestID: "test-1", AttemptIndex: 2, StepID: "step-2"},
				{RunID: "run/1", TestID: "test%2F1"},
			} {
				scoped, err := driver.Upload(ctx, other, "other.txt", "text/plain", bytes.NewReader(content))
				if err != nil || scoped.StorageKey == key || len(strings.Split(scoped.StorageKey, "/")) != 5 {
					t.Fatalf("invalid scoped key: %+v, error = %v", scoped, err)
				}
				if other.StepID == "" && !strings.Contains(scoped.StorageKey, "/0/_test/") {
					t.Fatalf("test-level key = %s", scoped.StorageKey)
				}
			}
			if driver.Name() == "local" {
				reader, err := driver.Download(ctx, key)
				if err != nil {
					t.Fatal(err)
				}
				registerTestCleanup(t, "close downloaded attachment", reader.Close)
				got, err := io.ReadAll(reader)
				if err != nil || !bytes.Equal(got, content) {
					t.Fatalf("original upload was overwritten: %q, %v", got, err)
				}
			}
			for _, bad := range []AttachmentScope{
				{RunID: "..", TestID: "test-1"},
				{RunID: "run-1"},
				{RunID: "run-1", TestID: "test-1", AttemptIndex: -1},
			} {
				if _, err := driver.Upload(ctx, bad, "name.txt", "text/plain", bytes.NewReader(content)); err == nil {
					t.Fatalf("accepted invalid scope: %+v", bad)
				}
			}
		})
	}
	if !bytes.Equal(objects[key], content) {
		t.Fatal("S3 object contents do not match upload")
	}
	if _, err := localDriver.Download(ctx, filepath.Base(key)); err == nil {
		t.Fatal("unexpected flat upload")
	}
}

func TestS3ReferenceURIEncodesSizeAndScope(t *testing.T) {
	scope := AttachmentScope{RunID: "run-1", TestID: "test-1", AttemptIndex: 2, StepID: "step-1"}
	key := "run-1/test-1/2/step-1/hash.txt"
	uri := S3ReferenceURIWithMetadata(S3AttachmentReference{StorageKey: key, Size: 42})
	reference, isS3, err := ParseS3Reference(uri)
	if err != nil || !isS3 || reference.StorageKey != key || reference.Size != 42 {
		t.Fatalf("parsed reference = %+v, %v, %v", reference, isS3, err)
	}
	if err := ValidateStorageKeyScope(reference.StorageKey, scope); err != nil {
		t.Fatalf("valid scoped reference rejected: %v", err)
	}
	if err := ValidateStorageKeyScope(reference.StorageKey, AttachmentScope{
		RunID: "run-2", TestID: "test-1", AttemptIndex: 2, StepID: "step-1",
	}); err == nil {
		t.Fatal("accepted a reference outside its declared run")
	}
	if _, isS3, err := ParseS3Reference(s3ReferenceURIPrefix + "not-base64!"); err == nil || !isS3 {
		t.Fatal("accepted a malformed internal reference")
	}
}

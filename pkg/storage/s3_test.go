package storage

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"
)

func TestS3Driver_Integration(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping integration test")
	}

	ctx := context.Background()
	const accessKey, secretKey = "observer-test", "observer-test-secret"

	s3Container, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: testcontainers.ContainerRequest{
			Image:        "rustfs/rustfs:1.0.0",
			ExposedPorts: []string{"9000/tcp"},
			Env: map[string]string{
				"RUSTFS_ACCESS_KEY":     accessKey,
				"RUSTFS_SECRET_KEY":     secretKey,
				"RUSTFS_CONSOLE_ENABLE": "false",
			},
			WaitingFor: wait.ForHTTP("/health/ready").WithPort("9000/tcp"),
		},
		Started: true,
	})
	if err != nil {
		t.Fatalf("failed to start RustFS S3 container: %v", err)
	}
	registerTestCleanup(t, "terminate RustFS S3 container", func() error {
		return s3Container.Terminate(ctx)
	})

	endpoint, err := s3Container.Endpoint(ctx, "")
	if err != nil {
		t.Fatalf("failed to get RustFS S3 endpoint: %v", err)
	}

	logger := slog.New(slog.NewTextHandler(os.Stdout, nil))

	cfg := Config{
		Driver:            "s3",
		S3Endpoint:        "http://" + endpoint,
		S3Region:          "us-east-1",
		S3Bucket:          "test-bucket",
		S3AccessKeyID:     accessKey,
		S3SecretAccessKey: secretKey,
		S3UsePathStyle:    true,
	}

	driver, err := NewS3Driver(cfg, logger)
	if err != nil {
		t.Fatalf("failed to create S3 driver: %v", err)
	}
	registerTestCleanup(t, "close S3 storage driver", driver.Close)

	if _, err := driver.client.CreateBucket(ctx, &s3.CreateBucketInput{Bucket: &cfg.S3Bucket}); err != nil {
		t.Fatalf("failed to create bucket: %v", err)
	}

	// Test Upload
	t.Run("upload", func(t *testing.T) {
		testContent := []byte("test content for S3")
		reader := bytes.NewReader(testContent)

		metadata, err := driver.Upload(ctx, AttachmentScope{RunID: "run-1", TestID: "test-1"}, "test.txt", "text/plain", reader)
		if err != nil {
			t.Fatalf("Upload() error = %v", err)
		}

		if metadata.Name != "test.txt" {
			t.Errorf("Name = %v, want test.txt", metadata.Name)
		}
		if metadata.Size != int64(len(testContent)) {
			t.Errorf("Size = %v, want %v", metadata.Size, len(testContent))
		}
		if metadata.StorageKey == "" {
			t.Error("StorageKey is empty")
		}
		if !strings.HasPrefix(metadata.StorageKey, "run-1/test-1/0/_test/") {
			t.Errorf("StorageKey has incorrect scope, got %v", metadata.StorageKey)
		}

		// Test Download
		t.Run("download", func(t *testing.T) {
			downloadReader, err := driver.Download(ctx, metadata.StorageKey)
			if err != nil {
				t.Fatalf("Download() error = %v", err)
			}
			registerTestCleanup(t, "close downloaded attachment", downloadReader.Close)

			downloadedContent, err := io.ReadAll(downloadReader)
			if err != nil {
				t.Fatalf("failed to read downloaded content: %v", err)
			}

			if !bytes.Equal(downloadedContent, testContent) {
				t.Error("downloaded content does not match original")
			}
		})

		// Test GetMetadata
		t.Run("get metadata", func(t *testing.T) {
			meta, err := driver.GetMetadata(ctx, metadata.StorageKey)
			if err != nil {
				t.Fatalf("GetMetadata() error = %v", err)
			}

			if meta.StorageKey != metadata.StorageKey {
				t.Errorf("StorageKey = %v, want %v", meta.StorageKey, metadata.StorageKey)
			}
			if meta.Size != int64(len(testContent)) {
				t.Errorf("Size = %v, want %v", meta.Size, len(testContent))
			}
		})

		// Test GetSignedURL
		t.Run("get signed URL", func(t *testing.T) {
			url, err := driver.GetSignedURL(ctx, metadata.StorageKey, 15*time.Minute)
			if err != nil {
				t.Fatalf("GetSignedURL() error = %v", err)
			}

			if url == "" {
				t.Error("signed URL is empty")
			}
			// URL should contain the storage key or be a valid presigned URL
			if !strings.Contains(url, "s3://") && !strings.Contains(url, endpoint) {
				t.Errorf("unexpected URL format: %v", url)
			}
		})

		// Test Delete
		t.Run("delete", func(t *testing.T) {
			err := driver.Delete(ctx, metadata.StorageKey)
			if err != nil {
				t.Fatalf("Delete() error = %v", err)
			}

			// Verify file is deleted
			_, err = driver.Download(ctx, metadata.StorageKey)
			if err == nil {
				t.Error("expected error when downloading deleted file")
			}
		})
	})
}

package storage

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/url"
	"os"
	"path"
	"strconv"
	"strings"
	"time"
	"unicode"
)

const s3ReferenceURIPrefix = "observer+s3://"

type S3AttachmentReference struct {
	StorageKey string `json:"storage_key"`
	Size       int64  `json:"size,omitempty"`
}

func S3ReferenceURI(storageKey string) string {
	return S3ReferenceURIWithMetadata(S3AttachmentReference{StorageKey: storageKey})
}

func S3ReferenceURIWithMetadata(reference S3AttachmentReference) string {
	data := []byte(strconv.FormatInt(reference.Size, 10) + "\x00")
	data = append(data, reference.StorageKey...)
	return s3ReferenceURIPrefix + base64.RawURLEncoding.EncodeToString(data)
}

func ParseS3Reference(uri string) (S3AttachmentReference, bool, error) {
	if !strings.HasPrefix(uri, s3ReferenceURIPrefix) {
		return S3AttachmentReference{}, false, nil
	}
	encoded := strings.TrimPrefix(uri, s3ReferenceURIPrefix)
	data, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil {
		return S3AttachmentReference{}, true, fmt.Errorf("invalid S3 attachment reference")
	}
	size, key, ok := strings.Cut(string(data), "\x00")
	if !ok || key == "" {
		return S3AttachmentReference{}, true, fmt.Errorf("invalid S3 attachment reference")
	}
	sizeBytes, err := strconv.ParseInt(size, 10, 64)
	if err != nil || sizeBytes < 0 {
		return S3AttachmentReference{}, true, fmt.Errorf("invalid S3 attachment reference")
	}
	reference := S3AttachmentReference{StorageKey: key, Size: sizeBytes}
	return reference, true, nil
}

func ParseS3ReferenceURI(uri string) (string, bool, error) {
	reference, isReference, err := ParseS3Reference(uri)
	return reference.StorageKey, isReference, err
}

// noopWriter implements io.Writer but drops logs when no logger provided.
type noopWriter struct{}

func (n *noopWriter) Write(p []byte) (int, error) { return len(p), nil }

// AttachmentMetadata contains metadata about a stored attachment
type AttachmentMetadata struct {
	ID         string    // Content SHA-256 for new uploads; UUID for legacy objects
	Name       string    // Sanitized display filename
	MimeType   string    // MIME type
	Size       int64     // Size in bytes
	StorageKey string    // Storage backend key
	StorageURI string    // Full URI for retrieval
	UploadedAt time.Time // Upload timestamp
}

// Driver defines the interface for attachment storage backends
type Driver interface {
	// Upload stores an attachment and returns metadata
	Upload(ctx context.Context, scope AttachmentScope, name, mimeType string, content io.Reader) (*AttachmentMetadata, error)

	// Download retrieves an attachment by storage key
	Download(ctx context.Context, storageKey string) (io.ReadCloser, error)

	// GetMetadata retrieves metadata for an attachment
	GetMetadata(ctx context.Context, storageKey string) (*AttachmentMetadata, error)

	// Delete removes an attachment (for cleanup)
	Delete(ctx context.Context, storageKey string) error

	// GetSignedURL generates a time-limited direct access URL (for cloud storage)
	GetSignedURL(ctx context.Context, storageKey string, expiration time.Duration) (string, error)

	// Name returns the driver name (e.g., "local", "s3")
	Name() string

	// Close cleans up resources
	Close() error
}

type AttachmentScope struct {
	RunID        string
	TestID       string
	AttemptIndex int32
	StepID       string
}

func attachmentStorageKey(scope AttachmentScope, content []byte, mimeType string) (string, string, error) {
	prefix, err := attachmentScopePrefix(scope)
	if err != nil {
		return "", "", err
	}
	id := fmt.Sprintf("%x", sha256.Sum256(content))
	mediaType, _, err := mime.ParseMediaType(mimeType)
	if err != nil {
		return "", "", fmt.Errorf("invalid attachment MIME type: %w", err)
	}
	return prefix + id + inferExtensionFromMimeType(mediaType), id, nil
}

func ValidateStorageKeyScope(storageKey string, scope AttachmentScope) error {
	prefix, err := attachmentScopePrefix(scope)
	if err != nil {
		return err
	}
	objectName := strings.TrimPrefix(storageKey, prefix)
	if objectName == storageKey || objectName == "" || strings.Contains(objectName, "/") {
		return fmt.Errorf("attachment storage key is outside its declared scope")
	}
	return nil
}

func attachmentScopePrefix(scope AttachmentScope) (string, error) {
	if scope.AttemptIndex < 0 {
		return "", fmt.Errorf("attachment attempt index must be non-negative")
	}
	stepID := scope.StepID
	if stepID == "" {
		stepID = "_test"
	}
	segments := []string{scope.RunID, scope.TestID, strconv.FormatInt(int64(scope.AttemptIndex), 10), stepID}
	for i, segment := range segments {
		if segment == "" || segment == "." || segment == ".." || strings.ContainsRune(segment, 0) {
			return "", fmt.Errorf("invalid attachment scope segment %d", i)
		}
		segments[i] = url.PathEscape(segment)
	}
	return strings.Join(segments, "/") + "/", nil
}

// DisplayName retains a filename for display, never for constructing an object key.
func DisplayName(name string) string {
	name = path.Base(strings.ReplaceAll(name, "\\", "/"))
	name = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, name)
	if name == "" || name == "." || name == ".." || name == "/" {
		return "Attachment"
	}
	return name
}

// Config holds storage driver configuration
type Config struct {
	Driver string // "local", "s3", "gcs", "minio"

	// Local filesystem config
	LocalBasePath string // e.g., "/data/artifacts"
	LocalBaseURL  string // e.g., "http://localhost:8080/attachments"

	// S3-compatible config
	S3Endpoint        string // AWS endpoint or MinIO URL
	S3Region          string // AWS region
	S3Bucket          string // Bucket name
	S3AccessKeyID     string
	S3SecretAccessKey string
	S3UsePathStyle    bool   // For MinIO compatibility
	S3PublicURL       string // Base URL for public access (optional)
}

// NewDriver creates a storage driver based on configuration
func NewDriver(cfg Config, logger *slog.Logger) (Driver, error) {
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(&noopWriter{}, nil))
	}

	switch cfg.Driver {
	case "local":
		return NewLocalDriver(cfg, logger)
	case "s3", "minio":
		return NewS3Driver(cfg, logger)
	case "":
		return nil, fmt.Errorf("storage driver not specified")
	default:
		return nil, fmt.Errorf("unsupported storage driver: %s", cfg.Driver)
	}
}

// NewDriverFromEnv creates a driver from environment variables
func NewDriverFromEnv(logger *slog.Logger) (Driver, error) {
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(&noopWriter{}, nil))
	}

	cfg := Config{
		Driver: os.Getenv("STORAGE_DRIVER"),

		// Local config
		LocalBasePath: os.Getenv("STORAGE_LOCAL_BASE_PATH"),
		LocalBaseURL:  os.Getenv("STORAGE_LOCAL_BASE_URL"),

		// S3 config
		S3Endpoint:        os.Getenv("STORAGE_S3_ENDPOINT"),
		S3Region:          os.Getenv("STORAGE_S3_REGION"),
		S3Bucket:          os.Getenv("STORAGE_S3_BUCKET"),
		S3AccessKeyID:     os.Getenv("STORAGE_S3_ACCESS_KEY_ID"),
		S3SecretAccessKey: os.Getenv("STORAGE_S3_SECRET_ACCESS_KEY"),
		S3UsePathStyle:    os.Getenv("STORAGE_S3_USE_PATH_STYLE") == "true",
		S3PublicURL:       os.Getenv("STORAGE_S3_PUBLIC_URL"),
	}

	if cfg.Driver == "" {
		logger.Info("STORAGE_DRIVER not set; storage driver not configured")
		return nil, nil
	}

	return NewDriver(cfg, logger)
}

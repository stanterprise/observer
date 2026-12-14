package api

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	pgRepo "github.com/stanterprise/observer/internal/repository/postgres"
	"github.com/stanterprise/observer/internal/storage"
)

type PostgresAttachmentHandler struct {
	repo          *pgRepo.PostgresRepository
	storageDriver storage.Driver
	logger        *slog.Logger
}

func NewPostgresAttachmentHandler(repo *pgRepo.PostgresRepository, storageDriver storage.Driver, logger *slog.Logger) *PostgresAttachmentHandler {
	if logger == nil {
		logger = slog.Default()
	}
	return &PostgresAttachmentHandler{repo: repo, storageDriver: storageDriver, logger: logger}
}

func (h *PostgresAttachmentHandler) RegisterRoutes(r chi.Router) {
	r.Get("/api/attachments/*", h.handleAttachment)
	r.Get("/api/runs/{runId}/tests/{testId}/attachments", h.handleTestAttachments)
	r.Get("/api/runs/{runId}/tests/{testId}/attachments/{attachmentID}/content", h.handleTestAttachmentContent)
}

func (h *PostgresAttachmentHandler) handleAttachment(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("X-Content-Type-Options", "nosniff")

	// URL.Path is already decoded; chi's wildcard can retain escaped slashes.
	storageKey, ok := strings.CutPrefix(r.URL.Path, "/api/attachments/")
	if !ok || storageKey == "" {
		http.Error(w, "Storage key is required", http.StatusBadRequest)
		return
	}

	attachment, err := h.repo.FindAttachmentByStorageKey(r.Context(), storageKey)
	if err != nil {
		h.logger.Error("failed to find postgres attachment", "storage_key", storageKey, "error", err)
		http.Error(w, "Attachment not found", http.StatusNotFound)
		return
	}
	if attachment == nil {
		http.Error(w, "Attachment not found", http.StatusNotFound)
		return
	}
	if preview := r.URL.Query().Get("preview"); preview != "" {
		h.handleTextPreview(w, r, storageKey, attachment, preview)
		return
	}

	h.deliverAttachment(w, r, storageKey, attachment)
}

func (h *PostgresAttachmentHandler) handleTestAttachments(w http.ResponseWriter, r *http.Request) {
	runID := chi.URLParam(r, "runId")
	testID := chi.URLParam(r, "testId")
	attachments, err := h.repo.GetTestAttachments(r.Context(), runID, testID)
	if err != nil {
		h.logger.Error("failed to list test attachments", "run_id", runID, "test_id", testID, "error", err)
		http.Error(w, "Failed to retrieve attachments", http.StatusInternalServerError)
		return
	}
	response := make([]map[string]interface{}, 0, len(attachments))
	for _, item := range attachments {
		metadata := make(map[string]interface{}, len(item.Attachment)+2)
		for key, value := range item.Attachment {
			if key == "content" || key == "content_encoding" {
				continue
			}
			metadata[key] = value
		}
		metadata["id"] = item.ID
		metadata["content_url"] = fmt.Sprintf("/api/runs/%s/tests/%s/attachments/%s/content",
			url.PathEscape(runID), url.PathEscape(testID), url.PathEscape(item.ID))
		response = append(response, metadata)
	}
	w.Header().Set("Cache-Control", "private, no-cache")
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(map[string]interface{}{"attachments": response}); err != nil {
		h.logger.Error("failed to write test attachment list", "run_id", runID, "test_id", testID, "error", err)
	}
}

func (h *PostgresAttachmentHandler) handleTestAttachmentContent(w http.ResponseWriter, r *http.Request) {
	runID := chi.URLParam(r, "runId")
	testID := chi.URLParam(r, "testId")
	attachmentID := chi.URLParam(r, "attachmentID")
	item, err := h.repo.GetTestAttachmentByID(r.Context(), runID, testID, attachmentID)
	if err != nil {
		h.logger.Error("failed to find test attachment", "run_id", runID, "test_id", testID, "attachment_id", attachmentID, "error", err)
		http.Error(w, "Failed to retrieve attachment", http.StatusInternalServerError)
		return
	}
	if item != nil {
		if preview := r.URL.Query().Get("preview"); preview != "" {
			storageKey, _ := item.Attachment["storage_key"].(string)
			h.handleTextPreview(w, r, storageKey, item.Attachment, preview)
			return
		}
		storageKey, _ := item.Attachment["storage_key"].(string)
		h.deliverAttachment(w, r, storageKey, item.Attachment)
		return
	}
	http.Error(w, "Attachment not found", http.StatusNotFound)
}

func (h *PostgresAttachmentHandler) deliverAttachment(w http.ResponseWriter, r *http.Request, storageKey string, attachment map[string]interface{}) {
	storageType, _ := attachment["storage"].(string)
	switch storageType {
	case "inline":
		handleInlineAttachment(w, h.logger, attachment)
	case "local", "s3":
		if h.storageDriver == nil {
			http.Error(w, "Storage driver not configured", http.StatusInternalServerError)
			return
		}
		if storageType == "s3" && isSafeInlineImage(attachment) {
			if signedURL, err := h.storageDriver.GetSignedURL(r.Context(), storageKey, 15*time.Minute); err == nil {
				http.Redirect(w, r, signedURL, http.StatusTemporaryRedirect)
				return
			}
		}
		handleProxyAttachment(w, r, h.storageDriver, h.logger, storageKey, attachment)
	case "external":
		if uri, ok := attachment["uri"].(string); ok && uri != "" {
			http.Redirect(w, r, uri, http.StatusTemporaryRedirect)
			return
		}
		http.Error(w, "External URI not found", http.StatusInternalServerError)
	default:
		http.Error(w, fmt.Sprintf("Unknown storage type: %s", storageType), http.StatusInternalServerError)
	}
}

func (h *PostgresAttachmentHandler) handleTextPreview(w http.ResponseWriter, r *http.Request, storageKey string, attachment map[string]interface{}, mode string) {
	if mode != "1" && mode != "full" {
		http.Error(w, "Invalid preview mode", http.StatusBadRequest)
		return
	}
	mimeType, _ := attachment["mime_type"].(string)
	mediaType, _, err := mime.ParseMediaType(mimeType)
	if err != nil || (!strings.HasPrefix(mediaType, "text/") && mediaType != "application/json" && mediaType != "application/xml" && !strings.HasSuffix(mediaType, "+json") && !strings.HasSuffix(mediaType, "+xml")) {
		http.Error(w, "Text preview is not supported for this attachment", http.StatusUnsupportedMediaType)
		return
	}

	var reader io.ReadCloser
	switch attachment["storage"] {
	case "inline":
		content, _ := attachment["content"].(string)
		if attachment["content_encoding"] == "base64" {
			decoded, err := base64.StdEncoding.DecodeString(content)
			if err != nil {
				h.logger.Error("failed to decode text attachment", "storage_key", storageKey, "error", err)
				http.Error(w, "Failed to retrieve attachment", http.StatusInternalServerError)
				return
			}
			content = string(decoded)
		}
		reader = io.NopCloser(strings.NewReader(content))
	case "local", "s3":
		if h.storageDriver == nil {
			http.Error(w, "Storage driver not configured", http.StatusInternalServerError)
			return
		}
		reader, err = h.storageDriver.Download(r.Context(), storageKey)
		if err != nil {
			h.logger.Error("failed to download text attachment", "storage_key", storageKey, "error", err)
			http.Error(w, "Failed to retrieve attachment", http.StatusBadGateway)
			return
		}
	default:
		http.Error(w, "Text preview is not supported for this storage type", http.StatusUnsupportedMediaType)
		return
	}
	defer func() {
		if err := reader.Close(); err != nil {
			h.logger.Warn("failed to close text attachment reader", "storage_key", storageKey, "error", err)
		}
	}()

	limit := 4096
	if mode == "full" {
		limit = 16 * 1024 * 1024
	}
	content, err := io.ReadAll(io.LimitReader(reader, int64(limit+1)))
	if err != nil {
		h.logger.Error("failed to read text attachment", "storage_key", storageKey, "error", err)
		http.Error(w, "Failed to retrieve attachment", http.StatusBadGateway)
		return
	}
	truncated := len(content) > limit
	if mode == "full" && truncated {
		http.Error(w, "Attachment exceeds the 16 MiB text viewing limit; use Open to download it", http.StatusRequestEntityTooLarge)
		return
	}
	if truncated {
		content = content[:limit]
	}
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(struct {
		Text      string `json:"text"`
		Truncated bool   `json:"truncated"`
	}{Text: string(content), Truncated: truncated}); err != nil {
		h.logger.Error("failed to write text preview", "storage_key", storageKey, "error", err)
	}
}

func handleInlineAttachment(w http.ResponseWriter, logger *slog.Logger, attachment map[string]interface{}) {
	content, ok := attachment["content"].(string)
	if !ok {
		http.Error(w, "Inline content not found", http.StatusInternalServerError)
		return
	}

	contentBytes := []byte(content)
	if encoding, ok := attachment["content_encoding"].(string); ok && encoding == "base64" {
		decoded, err := base64.StdEncoding.DecodeString(content)
		if err != nil {
			logger.Error("failed to decode base64 attachment", "error", err)
		} else {
			contentBytes = decoded
		}
	}

	setAttachmentResponseHeaders(w, attachment)

	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(contentBytes)
}

func handleProxyAttachment(w http.ResponseWriter, r *http.Request, storageDriver storage.Driver, logger *slog.Logger, storageKey string, attachment map[string]interface{}) {
	reader, err := storageDriver.Download(r.Context(), storageKey)
	if err != nil {
		logger.Error("failed to download attachment", "storage_key", storageKey, "error", err)
		http.Error(w, "Failed to retrieve attachment", http.StatusInternalServerError)
		return
	}
	defer func() {
		if err := reader.Close(); err != nil {
			logger.Warn("failed to close attachment reader", "storage_key", storageKey, "error", err)
		}
	}()

	setAttachmentResponseHeaders(w, attachment)
	if rawSize, ok := attachment["size"]; ok {
		var size int64
		switch v := rawSize.(type) {
		case int64:
			size = v
		case int32:
			size = int64(v)
		case int:
			size = int64(v)
		case float64:
			size = int64(v)
		}
		if size > 0 {
			w.Header().Set("Content-Length", fmt.Sprintf("%d", size))
		}
	}
	w.WriteHeader(http.StatusOK)
	if _, err := io.Copy(w, reader); err != nil {
		logger.Error("failed to stream attachment", "storage_key", storageKey, "error", err)
	}
}

func setAttachmentResponseHeaders(w http.ResponseWriter, attachment map[string]interface{}) {
	w.Header().Set("X-Content-Type-Options", "nosniff")

	mimeType, _ := attachment["mime_type"].(string)
	mediaType, _, err := mime.ParseMediaType(mimeType)
	if err != nil || mediaType == "" {
		mediaType = "application/octet-stream"
	}

	disposition := "attachment"
	if isSafeInlineImage(attachment) {
		disposition = "inline"
	} else {
		mediaType = "application/octet-stream"
	}
	w.Header().Set("Content-Type", mediaType)

	name, _ := attachment["name"].(string)
	if name == "" {
		w.Header().Set("Content-Disposition", disposition)
		return
	}
	contentDisposition := mime.FormatMediaType(disposition, map[string]string{
		"filename": storage.DisplayName(name),
	})
	if contentDisposition == "" {
		contentDisposition = disposition
	}
	w.Header().Set("Content-Disposition", contentDisposition)
}

func isSafeInlineImage(attachment map[string]interface{}) bool {
	mimeType, _ := attachment["mime_type"].(string)
	mediaType, _, err := mime.ParseMediaType(mimeType)
	if err != nil {
		return false
	}
	switch strings.ToLower(mediaType) {
	case "image/avif", "image/bmp", "image/gif", "image/jpeg", "image/png", "image/webp":
		return true
	default:
		return false
	}
}

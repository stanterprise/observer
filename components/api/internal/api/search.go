package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/stanterprise/observer/internal/search"
)

const maximumSearchRequestBytes = 128 << 10

type SearchHandler struct {
	engine *search.Engine
	logger *slog.Logger
}

func NewSearchHandler(engine *search.Engine, logger *slog.Logger) *SearchHandler {
	if logger == nil {
		logger = slog.Default()
	}
	return &SearchHandler{engine: engine, logger: logger}
}

func (h *SearchHandler) RegisterRoutes(r chi.Router) {
	r.Post("/api/search", h.handleSearch)
	r.Post("/api/search/complete", h.handleComplete)
	r.Get("/api/search/scopes/{scope}", h.handleDescribeScope)
}

func (h *SearchHandler) handleComplete(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maximumSearchRequestBytes)
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	var request search.CompletionRequest
	if err := decoder.Decode(&request); err != nil {
		var maxBytesError *http.MaxBytesError
		if errors.As(err, &maxBytesError) {
			writeSearchError(w, http.StatusRequestEntityTooLarge, "completion request is too large", nil)
			return
		}
		writeSearchError(w, http.StatusBadRequest, "invalid completion request", nil)
		return
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		writeSearchError(w, http.StatusBadRequest, "completion request must contain exactly one JSON object", nil)
		return
	}

	result, err := h.engine.Complete(r.Context(), request)
	switch {
	case err == nil:
	case errors.Is(err, search.ErrCompletionDataUnavailable):
		h.logger.Warn("search completion returned without marker data", "error", err)
	case errors.Is(err, search.ErrInvalidCompletionCursor):
		writeSearchError(w, http.StatusBadRequest, err.Error(), nil)
		return
	case search.IsQueryError(err):
		var queryErr *search.QueryError
		_ = errors.As(err, &queryErr)
		writeSearchError(w, http.StatusBadRequest, "invalid completion request", queryErr.Diagnostics)
		return
	case r.Context().Err() != nil:
		return
	default:
		h.logger.Error("search completion failed", "error", err)
		writeSearchError(w, http.StatusInternalServerError, "completion failed", nil)
		return
	}
	writeSearchJSON(w, http.StatusOK, result)
}

func (h *SearchHandler) handleSearch(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maximumSearchRequestBytes)
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	var request search.Request
	if err := decoder.Decode(&request); err != nil {
		var maxBytesError *http.MaxBytesError
		if errors.As(err, &maxBytesError) {
			writeSearchError(w, http.StatusRequestEntityTooLarge, "search request is too large", nil)
			return
		}
		writeSearchError(w, http.StatusBadRequest, "invalid search request", nil)
		return
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		writeSearchError(w, http.StatusBadRequest, "search request must contain exactly one JSON object", nil)
		return
	}

	started := time.Now()
	result, err := h.engine.Search(r.Context(), request, search.Constraints{})
	duration := time.Since(started)
	if err != nil {
		switch {
		case search.IsQueryError(err):
			var queryErr *search.QueryError
			_ = errors.As(err, &queryErr)
			code := "invalid_query"
			if len(queryErr.Diagnostics) > 0 {
				code = queryErr.Diagnostics[0].Code
			}
			h.logger.Warn("search query rejected", "duration", duration, "code", code)
			writeSearchError(w, http.StatusBadRequest, "invalid search query", queryErr.Diagnostics)
		case errors.Is(err, search.ErrInvalidCursor):
			h.logger.Warn("search cursor rejected", "duration", duration)
			writeSearchError(w, http.StatusBadRequest, "invalid or incompatible search cursor", nil)
		case errors.Is(err, search.ErrResponseTooLarge):
			h.logger.Warn("search response exceeded size limit", "duration", duration)
			writeSearchError(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("search result exceeds the %d MiB response limit; narrow the query", search.MaximumResponseBytes/(1<<20)), nil)
		case search.IsTimeout(err):
			h.logger.Warn("search request timed out", "duration", duration)
			writeSearchError(w, http.StatusGatewayTimeout, "search request timed out", nil)
		case r.Context().Err() != nil:
			return
		default:
			h.logger.Error("search request failed", "duration", duration, "error", err)
			writeSearchError(w, http.StatusInternalServerError, "search failed", nil)
		}
		return
	}
	h.logger.Info("search request completed", "duration", duration, "result_count", len(result.Runs), "limit", result.Pagination.Limit)
	writeSearchJSON(w, http.StatusOK, result)
}

func (h *SearchHandler) handleDescribeScope(w http.ResponseWriter, r *http.Request) {
	description, err := search.DescribeScope(chi.URLParam(r, "scope"))
	if err != nil {
		var queryErr *search.QueryError
		if errors.As(err, &queryErr) {
			writeSearchError(w, http.StatusNotFound, "search scope not found", queryErr.Diagnostics)
			return
		}
		h.logger.Error("failed to describe search scope", "error", err)
		writeSearchError(w, http.StatusInternalServerError, "search scope unavailable", nil)
		return
	}
	writeSearchJSON(w, http.StatusOK, description)
}

type searchErrorResponse struct {
	Error       string              `json:"error"`
	Diagnostics []search.Diagnostic `json:"diagnostics,omitempty"`
}

func writeSearchError(w http.ResponseWriter, status int, message string, diagnostics []search.Diagnostic) {
	writeSearchJSON(w, status, searchErrorResponse{Error: message, Diagnostics: diagnostics})
}

func writeSearchJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(value); err != nil {
		slog.Error("failed to encode search response", "error", err)
	}
}

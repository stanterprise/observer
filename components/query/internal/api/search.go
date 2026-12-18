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
	"github.com/stanterprise/observer/internal/searchhttp"
)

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
	searchhttp.RegisterRoutes(r, h.handleSearch, h.handleComplete, h.handleDescribeScope)
}

func (h *SearchHandler) handleComplete(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, searchhttp.MaximumRequestBytes)
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	var request search.CompletionRequest
	if err := decoder.Decode(&request); err != nil {
		var maxBytesError *http.MaxBytesError
		if errors.As(err, &maxBytesError) {
			searchhttp.WriteError(w, http.StatusRequestEntityTooLarge, "completion request is too large", nil)
			return
		}
		searchhttp.WriteError(w, http.StatusBadRequest, "invalid completion request", nil)
		return
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		searchhttp.WriteError(w, http.StatusBadRequest, "completion request must contain exactly one JSON object", nil)
		return
	}

	result, err := h.engine.Complete(r.Context(), request)
	switch {
	case err == nil:
	case errors.Is(err, search.ErrCompletionDataUnavailable):
		h.logger.Warn("search completion returned without marker data", "timeout", search.IsTimeout(err))
	case errors.Is(err, search.ErrInvalidCompletionCursor):
		searchhttp.WriteError(w, http.StatusBadRequest, err.Error(), nil)
		return
	case search.IsQueryError(err):
		var queryErr *search.QueryError
		_ = errors.As(err, &queryErr)
		searchhttp.WriteError(w, http.StatusBadRequest, "invalid completion request", queryErr.Diagnostics)
		return
	case r.Context().Err() != nil:
		return
	default:
		h.logger.Error("search completion failed", "error_type", fmt.Sprintf("%T", err))
		searchhttp.WriteError(w, http.StatusInternalServerError, "completion failed", nil)
		return
	}
	searchhttp.WriteJSON(w, http.StatusOK, result)
}

func (h *SearchHandler) handleSearch(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, searchhttp.MaximumRequestBytes)
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	var request search.Request
	if err := decoder.Decode(&request); err != nil {
		var maxBytesError *http.MaxBytesError
		if errors.As(err, &maxBytesError) {
			searchhttp.WriteError(w, http.StatusRequestEntityTooLarge, "search request is too large", nil)
			return
		}
		searchhttp.WriteError(w, http.StatusBadRequest, "invalid search request", nil)
		return
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		searchhttp.WriteError(w, http.StatusBadRequest, "search request must contain exactly one JSON object", nil)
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
			searchhttp.WriteError(w, http.StatusBadRequest, "invalid search query", queryErr.Diagnostics)
		case errors.Is(err, search.ErrInvalidCursor):
			h.logger.Warn("search cursor rejected", "duration", duration)
			searchhttp.WriteError(w, http.StatusBadRequest, "invalid or incompatible search cursor", nil)
		case errors.Is(err, search.ErrResponseTooLarge):
			h.logger.Warn("search response exceeded size limit", "duration", duration)
			searchhttp.WriteError(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("search result exceeds the %d MiB response limit; narrow the query", search.MaximumResponseBytes/(1<<20)), nil)
		case search.IsTimeout(err):
			h.logger.Warn("search request timed out", "duration", duration)
			searchhttp.WriteError(w, http.StatusGatewayTimeout, "search request timed out", nil)
		case r.Context().Err() != nil:
			return
		default:
			h.logger.Error("search request failed", "duration", duration, "error_type", fmt.Sprintf("%T", err))
			searchhttp.WriteError(w, http.StatusInternalServerError, "search failed", nil)
		}
		return
	}
	h.logger.Info("search request completed", "duration", duration, "result_count", len(result.Runs), "limit", result.Pagination.Limit)
	searchhttp.WriteJSON(w, http.StatusOK, result)
}

func (h *SearchHandler) handleDescribeScope(w http.ResponseWriter, r *http.Request) {
	description, err := search.DescribeScope(chi.URLParam(r, "scope"))
	if err != nil {
		var queryErr *search.QueryError
		if errors.As(err, &queryErr) {
			searchhttp.WriteError(w, http.StatusNotFound, "search scope not found", queryErr.Diagnostics)
			return
		}
		h.logger.Error("failed to describe search scope", "error_type", fmt.Sprintf("%T", err))
		searchhttp.WriteError(w, http.StatusInternalServerError, "search scope unavailable", nil)
		return
	}
	searchhttp.WriteJSON(w, http.StatusOK, description)
}

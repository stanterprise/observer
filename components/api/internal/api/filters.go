package api

import (
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"
	"github.com/stanterprise/observer/internal/repository/postgres"
	"github.com/stanterprise/observer/internal/search"
	"github.com/stanterprise/observer/internal/searchhttp"
)

const maximumFilterNameLength = 200

// FilterHandler serves CRUD endpoints for saved OQL search filters.
type FilterHandler struct {
	repo   *postgres.PostgresRepository
	logger *slog.Logger
}

func NewFilterHandler(repo *postgres.PostgresRepository, logger *slog.Logger) *FilterHandler {
	if logger == nil {
		logger = slog.Default()
	}
	return &FilterHandler{repo: repo, logger: logger}
}

func (h *FilterHandler) RegisterRoutes(r chi.Router) {
	r.Get("/api/filters", h.handleList)
	r.Post("/api/filters", h.handleCreate)
	r.Get("/api/filters/{filterId}", h.handleGet)
	r.Put("/api/filters/{filterId}", h.handleUpdate)
	r.Delete("/api/filters/{filterId}", h.handleDelete)
}

type filterRequest struct {
	Name  *string `json:"name"`
	Scope string  `json:"scope,omitempty"`
	OQL   string  `json:"oql"`
}

func (h *FilterHandler) handleList(w http.ResponseWriter, r *http.Request) {
	filters, err := h.repo.ListSavedFilters(r.Context())
	if err != nil {
		h.logger.Error("failed to list saved filters", "error", err)
		searchhttp.WriteError(w, http.StatusInternalServerError, "failed to list filters", nil)
		return
	}
	searchhttp.WriteJSON(w, http.StatusOK, map[string]any{"filters": filters, "count": len(filters)})
}

func (h *FilterHandler) handleGet(w http.ResponseWriter, r *http.Request) {
	filter, err := h.repo.GetSavedFilter(r.Context(), chi.URLParam(r, "filterId"))
	if err != nil {
		h.writeRepositoryError(w, "get", err)
		return
	}
	searchhttp.WriteJSON(w, http.StatusOK, filter)
}

func (h *FilterHandler) handleCreate(w http.ResponseWriter, r *http.Request) {
	input, ok := h.decodeInput(w, r)
	if !ok {
		return
	}
	filter, err := h.repo.CreateSavedFilter(r.Context(), input)
	if err != nil {
		h.writeRepositoryError(w, "create", err)
		return
	}
	searchhttp.WriteJSON(w, http.StatusCreated, filter)
}

func (h *FilterHandler) handleUpdate(w http.ResponseWriter, r *http.Request) {
	input, ok := h.decodeInput(w, r)
	if !ok {
		return
	}
	filter, err := h.repo.UpdateSavedFilterGuarded(r.Context(), chi.URLParam(r, "filterId"), input, func(dependents []postgres.MetricDependency, total int) error {
		return validateReferencedFilter(input, dependents, total)
	})
	if err != nil {
		h.writeRepositoryError(w, "update", err)
		return
	}
	searchhttp.WriteJSON(w, http.StatusOK, filter)
}

func (h *FilterHandler) handleDelete(w http.ResponseWriter, r *http.Request) {
	if err := h.repo.DeleteSavedFilter(r.Context(), chi.URLParam(r, "filterId")); err != nil {
		h.writeRepositoryError(w, "delete", err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// decodeInput parses and validates a filter body; the OQL must parse so that
// only runnable queries are saved.
func (h *FilterHandler) decodeInput(w http.ResponseWriter, r *http.Request) (postgres.SavedFilterInput, bool) {
	r.Body = http.MaxBytesReader(w, r.Body, searchhttp.MaximumRequestBytes)
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	var request filterRequest
	if err := decoder.Decode(&request); err != nil {
		var maxBytesError *http.MaxBytesError
		if errors.As(err, &maxBytesError) {
			searchhttp.WriteError(w, http.StatusRequestEntityTooLarge, "filter request is too large", nil)
			return postgres.SavedFilterInput{}, false
		}
		searchhttp.WriteError(w, http.StatusBadRequest, "invalid filter request", nil)
		return postgres.SavedFilterInput{}, false
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		searchhttp.WriteError(w, http.StatusBadRequest, "filter request must contain exactly one JSON object", nil)
		return postgres.SavedFilterInput{}, false
	}

	var name *string
	if request.Name != nil {
		trimmed := strings.TrimSpace(*request.Name)
		if utf8.RuneCountInString(trimmed) > maximumFilterNameLength {
			searchhttp.WriteError(w, http.StatusBadRequest, "filter name must be at most 200 characters", nil)
			return postgres.SavedFilterInput{}, false
		}
		if trimmed != "" {
			name = &trimmed
		}
	}
	oql := strings.TrimSpace(request.OQL)
	if oql == "" {
		searchhttp.WriteError(w, http.StatusBadRequest, "filter oql is required", nil)
		return postgres.SavedFilterInput{}, false
	}
	scope := request.Scope
	if scope == "" {
		scope = search.ScopeRuns
	}
	query, err := search.Parse(scope, oql)
	if err != nil {
		var queryErr *search.QueryError
		if errors.As(err, &queryErr) {
			searchhttp.WriteError(w, http.StatusBadRequest, "invalid filter query", queryErr.Diagnostics)
			return postgres.SavedFilterInput{}, false
		}
		h.logger.Error("failed to validate filter query", "error", err)
		searchhttp.WriteError(w, http.StatusInternalServerError, "failed to validate filter", nil)
		return postgres.SavedFilterInput{}, false
	}
	return postgres.SavedFilterInput{Name: name, Scope: query.Scope, OQL: oql}, true
}

func (h *FilterHandler) writeRepositoryError(w http.ResponseWriter, operation string, err error) {
	if errors.Is(err, postgres.ErrSavedFilterNotFound) {
		searchhttp.WriteError(w, http.StatusNotFound, "filter not found", nil)
		return
	}
	if writeFilterDependencyError(w, err) {
		return
	}
	h.logger.Error("saved filter operation failed", "operation", operation, "error", err)
	searchhttp.WriteError(w, http.StatusInternalServerError, "filter "+operation+" failed", nil)
}

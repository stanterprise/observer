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
	"github.com/stanterprise/observer/internal/searchhttp"
)

const (
	maximumProjectNameLength = 200
	maximumDescriptionLength = 2000
)

// ProjectHandler serves Project hierarchy endpoints. Nesting is organizational only.
type ProjectHandler struct {
	repo   *postgres.PostgresRepository
	logger *slog.Logger
}

func NewProjectHandler(repo *postgres.PostgresRepository, logger *slog.Logger) *ProjectHandler {
	if logger == nil {
		logger = slog.Default()
	}
	return &ProjectHandler{repo: repo, logger: logger}
}

func (h *ProjectHandler) RegisterRoutes(r chi.Router) {
	r.Get("/api/projects", h.handleList)
	r.Post("/api/projects", h.handleCreate)
	r.Get("/api/projects/{projectId}", h.handleGet)
	r.Patch("/api/projects/{projectId}", h.handleUpdate)
	r.Delete("/api/projects/{projectId}", h.handleDelete)
}

// decodeObject reads exactly one bounded JSON object into a field map restricted to allowed keys.
func decodeObject(w http.ResponseWriter, r *http.Request, allowed ...string) (map[string]json.RawMessage, bool) {
	r.Body = http.MaxBytesReader(w, r.Body, searchhttp.MaximumRequestBytes)
	decoder := json.NewDecoder(r.Body)
	var fields map[string]json.RawMessage
	if err := decoder.Decode(&fields); err != nil || fields == nil {
		var maxBytesError *http.MaxBytesError
		if errors.As(err, &maxBytesError) {
			searchhttp.WriteError(w, http.StatusRequestEntityTooLarge, "request is too large", nil)
			return nil, false
		}
		searchhttp.WriteError(w, http.StatusBadRequest, "request must be a JSON object", nil)
		return nil, false
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		searchhttp.WriteError(w, http.StatusBadRequest, "request must contain exactly one JSON object", nil)
		return nil, false
	}
	for key := range fields {
		known := false
		for _, name := range allowed {
			known = known || key == name
		}
		if !known {
			searchhttp.WriteError(w, http.StatusBadRequest, "unknown field "+key, nil)
			return nil, false
		}
	}
	return fields, true
}

// stringField decodes an optional string. present reports whether the key exists; value is nil
// for JSON null.
func stringField(fields map[string]json.RawMessage, key string) (value *string, present bool, err error) {
	raw, present := fields[key]
	if !present || string(raw) == "null" {
		return nil, present, nil
	}
	var decoded string
	if err := json.Unmarshal(raw, &decoded); err != nil {
		return nil, true, errors.New(key + " must be a string")
	}
	return &decoded, true, nil
}

func boolField(fields map[string]json.RawMessage, key string) (*bool, error) {
	raw, ok := fields[key]
	if !ok {
		return nil, nil
	}
	var value bool
	if string(raw) == "null" || json.Unmarshal(raw, &value) != nil {
		return nil, errors.New(key + " must be a boolean")
	}
	return &value, nil
}

func requiredName(value *string, label string) (string, error) {
	if value == nil || strings.TrimSpace(*value) == "" {
		return "", errors.New(label + " name is required")
	}
	name := strings.TrimSpace(*value)
	if utf8.RuneCountInString(name) > maximumProjectNameLength {
		return "", errors.New(label + " name must be at most 200 characters")
	}
	return name, nil
}

func optionalDescription(value *string) (*string, error) {
	if value == nil {
		return nil, nil
	}
	trimmed := strings.TrimSpace(*value)
	if utf8.RuneCountInString(trimmed) > maximumDescriptionLength {
		return nil, errors.New("description must be at most 2000 characters")
	}
	if trimmed == "" {
		return nil, nil
	}
	return &trimmed, nil
}

func (h *ProjectHandler) handleList(w http.ResponseWriter, r *http.Request) {
	view := r.URL.Query().Get("view")
	if view != "" && view != "favorites" && view != "scorecards" {
		searchhttp.WriteError(w, http.StatusBadRequest, "view must be favorites or scorecards", nil)
		return
	}
	projects, truncated, err := h.repo.ListProjects(r.Context(), view == "favorites", view == "scorecards")
	if err != nil {
		h.writeError(w, "list", err)
		return
	}
	searchhttp.WriteJSON(w, http.StatusOK, map[string]any{
		"projects": projects, "count": len(projects), "truncated": truncated, "maxDepth": postgres.MaxProjectDepth,
	})
}

func (h *ProjectHandler) handleGet(w http.ResponseWriter, r *http.Request) {
	project, err := h.repo.GetProject(r.Context(), chi.URLParam(r, "projectId"))
	if err != nil {
		h.writeError(w, "get", err)
		return
	}
	searchhttp.WriteJSON(w, http.StatusOK, project)
}

func (h *ProjectHandler) handleCreate(w http.ResponseWriter, r *http.Request) {
	fields, ok := decodeObject(w, r, "name", "description", "parentId")
	if !ok {
		return
	}
	nameValue, _, err := stringField(fields, "name")
	if err != nil {
		searchhttp.WriteError(w, http.StatusBadRequest, err.Error(), nil)
		return
	}
	name, err := requiredName(nameValue, "project")
	if err != nil {
		searchhttp.WriteError(w, http.StatusBadRequest, err.Error(), nil)
		return
	}
	descriptionValue, _, err := stringField(fields, "description")
	if err != nil {
		searchhttp.WriteError(w, http.StatusBadRequest, err.Error(), nil)
		return
	}
	description, err := optionalDescription(descriptionValue)
	if err != nil {
		searchhttp.WriteError(w, http.StatusBadRequest, err.Error(), nil)
		return
	}
	parentID, _, err := stringField(fields, "parentId")
	if err != nil {
		searchhttp.WriteError(w, http.StatusBadRequest, err.Error(), nil)
		return
	}
	project, err := h.repo.CreateProject(r.Context(), postgres.ProjectInput{Name: name, Description: description, ParentID: parentID})
	if err != nil {
		h.writeError(w, "create", err)
		return
	}
	searchhttp.WriteJSON(w, http.StatusCreated, project)
}

func (h *ProjectHandler) handleUpdate(w http.ResponseWriter, r *http.Request) {
	fields, ok := decodeObject(w, r, "name", "description", "parentId", "favorite")
	if !ok {
		return
	}
	var patch postgres.ProjectPatch
	nameValue, namePresent, err := stringField(fields, "name")
	if err == nil && namePresent {
		var name string
		name, err = requiredName(nameValue, "project")
		patch.Name = &name
	}
	if err == nil {
		var description *string
		description, patch.SetDescription, err = stringField(fields, "description")
		if err == nil {
			patch.Description, err = optionalDescription(description)
		}
	}
	if err == nil {
		patch.ParentID, patch.SetParent, err = stringField(fields, "parentId")
	}
	if err == nil {
		patch.Favorite, err = boolField(fields, "favorite")
	}
	if err != nil {
		searchhttp.WriteError(w, http.StatusBadRequest, err.Error(), nil)
		return
	}
	project, err := h.repo.UpdateProject(r.Context(), chi.URLParam(r, "projectId"), patch)
	if err != nil {
		h.writeError(w, "update", err)
		return
	}
	searchhttp.WriteJSON(w, http.StatusOK, project)
}

func (h *ProjectHandler) handleDelete(w http.ResponseWriter, r *http.Request) {
	if err := h.repo.DeleteProject(r.Context(), chi.URLParam(r, "projectId")); err != nil {
		h.writeError(w, "delete", err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

type projectConflictResponse struct {
	Error    string `json:"error"`
	Code     string `json:"code"`
	Children int64  `json:"children"`
	Metrics  int64  `json:"metrics"`
}

func (h *ProjectHandler) writeError(w http.ResponseWriter, operation string, err error) {
	var notEmpty *postgres.ProjectNotEmptyError
	switch {
	case errors.Is(err, postgres.ErrProjectNotFound):
		searchhttp.WriteError(w, http.StatusNotFound, "project not found", nil)
	case errors.Is(err, postgres.ErrParentProjectNotFound):
		searchhttp.WriteError(w, http.StatusBadRequest, err.Error(), nil)
	case errors.Is(err, postgres.ErrProjectCycle), errors.Is(err, postgres.ErrProjectDepth):
		searchhttp.WriteError(w, http.StatusConflict, err.Error(), nil)
	case errors.As(err, &notEmpty):
		searchhttp.WriteJSON(w, http.StatusConflict, projectConflictResponse{Error: notEmpty.Error(), Code: "project_not_empty", Children: notEmpty.Children, Metrics: notEmpty.Metrics})
	default:
		h.logger.Error("project operation failed", "operation", operation, "error", err)
		searchhttp.WriteError(w, http.StatusInternalServerError, "project "+operation+" failed", nil)
	}
}

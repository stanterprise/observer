package api

import (
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/stanterprise/observer/internal/metrics"
	m "github.com/stanterprise/observer/internal/models"
	"github.com/stanterprise/observer/internal/repository/postgres"
	"github.com/stanterprise/observer/internal/searchhttp"
)

// maximumAnchorAge bounds client-supplied dashboard anchors so they cannot mint unbounded cache keys.
const maximumAnchorAge = 15 * time.Minute

// MetricHandler serves Metric configuration, threshold policy and evaluation endpoints. It never
// aggregates data itself; evaluation is delegated to Query.
type MetricHandler struct {
	repo      *postgres.PostgresRepository
	evaluator MetricsEvaluator
	logger    *slog.Logger
	now       func() time.Time
}

func NewMetricHandler(repo *postgres.PostgresRepository, evaluator MetricsEvaluator, logger *slog.Logger) *MetricHandler {
	if logger == nil {
		logger = slog.Default()
	}
	return &MetricHandler{repo: repo, evaluator: evaluator, logger: logger, now: time.Now}
}

func (h *MetricHandler) RegisterRoutes(r chi.Router) {
	r.Get("/api/metrics/types", h.handleTypes)
	r.Get("/api/projects/{projectId}/metrics", h.handleList)
	r.Post("/api/projects/{projectId}/metrics", h.handleCreate)
	r.Get("/api/metrics/{metricId}", h.handleGet)
	r.Patch("/api/metrics/{metricId}", h.handleUpdate)
	r.Delete("/api/metrics/{metricId}", h.handleDelete)
	r.Get("/api/metrics/{metricId}/thresholds", h.handleListThresholds)
	r.Post("/api/metrics/{metricId}/thresholds", h.handleAppendThreshold)
	r.Delete("/api/metrics/{metricId}/thresholds/{versionId}", h.handleDeleteThreshold)
	r.Get("/api/metrics/{metricId}/evaluation", h.handleEvaluate(false))
	r.Post("/api/metrics/{metricId}/evaluation/refresh", h.handleEvaluate(true))
}

func (h *MetricHandler) handleTypes(w http.ResponseWriter, _ *http.Request) {
	searchhttp.WriteJSON(w, http.StatusOK, map[string]any{
		"types": metrics.Types(), "windows": metrics.Presets(), "defaultWindow": metrics.DefaultPreset,
		"anchorGranularitySeconds": int(metrics.AnchorGranularity / time.Second),
	})
}

func (h *MetricHandler) handleList(w http.ResponseWriter, r *http.Request) {
	rows, err := h.repo.ListProjectMetrics(r.Context(), chi.URLParam(r, "projectId"))
	if err != nil {
		h.writeError(w, "list", err)
		return
	}
	searchhttp.WriteJSON(w, http.StatusOK, map[string]any{"metrics": rows, "count": len(rows)})
}

func (h *MetricHandler) handleGet(w http.ResponseWriter, r *http.Request) {
	metric, err := h.repo.GetMetric(r.Context(), chi.URLParam(r, "metricId"))
	if err != nil {
		h.writeError(w, "get", err)
		return
	}
	searchhttp.WriteJSON(w, http.StatusOK, metric)
}

func intField(fields map[string]json.RawMessage, key string) (*int, error) {
	raw, ok := fields[key]
	if !ok || string(raw) == "null" {
		return nil, nil
	}
	var value int
	if err := json.Unmarshal(raw, &value); err != nil {
		return nil, errors.New(key + " must be an integer")
	}
	return &value, nil
}

func (h *MetricHandler) handleCreate(w http.ResponseWriter, r *http.Request) {
	fields, ok := decodeObject(w, r, "name", "description", "filterId", "type", "sortOrder")
	if !ok {
		return
	}
	input := postgres.MetricInput{ProjectID: chi.URLParam(r, "projectId")}
	nameValue, _, err := stringField(fields, "name")
	if err == nil {
		input.Name, err = requiredName(nameValue, "metric")
	}
	var description, filterID, metricType *string
	if err == nil {
		description, _, err = stringField(fields, "description")
	}
	if err == nil {
		input.Description, err = optionalDescription(description)
	}
	if err == nil {
		filterID, _, err = stringField(fields, "filterId")
		if err == nil && (filterID == nil || *filterID == "") {
			err = errors.New("filterId is required")
		}
	}
	if err == nil {
		metricType, _, err = stringField(fields, "type")
		if err == nil {
			if metricType == nil {
				err = errors.New("type is required")
			} else if _, known := metrics.LookupType(*metricType); !known {
				err = errors.New("unknown metric type " + *metricType)
			}
		}
	}
	if err == nil {
		input.SortOrder, err = intField(fields, "sortOrder")
	}
	if err != nil {
		searchhttp.WriteError(w, http.StatusBadRequest, err.Error(), nil)
		return
	}
	input.FilterID, input.Type = *filterID, *metricType
	metric, err := h.repo.CreateMetric(r.Context(), input, validateMetricFilter)
	if err != nil {
		h.writeError(w, "create", err)
		return
	}
	searchhttp.WriteJSON(w, http.StatusCreated, metric)
}

func (h *MetricHandler) handleUpdate(w http.ResponseWriter, r *http.Request) {
	fields, ok := decodeObject(w, r, "name", "description", "filterId", "projectId", "sortOrder", "type")
	if !ok {
		return
	}
	metricID := chi.URLParam(r, "metricId")
	var patch postgres.MetricPatch
	metricType, typePresent, err := stringField(fields, "type")
	if err == nil && typePresent {
		current, getErr := h.repo.GetMetric(r.Context(), metricID)
		if getErr != nil {
			h.writeError(w, "update", getErr)
			return
		}
		if metricType == nil || *metricType != current.Type {
			err = errors.New("the metric type cannot be changed; create a new metric instead")
		}
	}
	if err == nil {
		var name *string
		var present bool
		name, present, err = stringField(fields, "name")
		if err == nil && present {
			var trimmed string
			trimmed, err = requiredName(name, "metric")
			patch.Name = &trimmed
		}
	}
	if err == nil {
		var description *string
		description, patch.SetDescription, err = stringField(fields, "description")
		if err == nil {
			patch.Description, err = optionalDescription(description)
		}
	}
	if err == nil {
		patch.FilterID, _, err = stringField(fields, "filterId")
	}
	if err == nil {
		patch.ProjectID, _, err = stringField(fields, "projectId")
	}
	if err == nil {
		patch.SortOrder, err = intField(fields, "sortOrder")
	}
	if err != nil {
		searchhttp.WriteError(w, http.StatusBadRequest, err.Error(), nil)
		return
	}
	metric, err := h.repo.UpdateMetric(r.Context(), metricID, patch, validateMetricFilter)
	if err != nil {
		h.writeError(w, "update", err)
		return
	}
	searchhttp.WriteJSON(w, http.StatusOK, metric)
}

func (h *MetricHandler) handleDelete(w http.ResponseWriter, r *http.Request) {
	if err := h.repo.DeleteMetric(r.Context(), chi.URLParam(r, "metricId")); err != nil {
		h.writeError(w, "delete", err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func thresholdDTO(version m.MetricThresholdVersion) metrics.ThresholdVersion {
	dto := metrics.ThresholdVersion{
		ID: version.ID, Sequence: version.Sequence, EffectiveFrom: version.EffectiveFrom.UTC(), Disabled: version.Disabled,
		A: version.CutoffA, B: version.CutoffB, C: version.CutoffC, CreatedAt: version.CreatedAt.UTC(),
	}
	if version.Direction != nil {
		dto.Direction = *version.Direction
	}
	return dto
}

func thresholdDTOs(versions []m.MetricThresholdVersion) []metrics.ThresholdVersion {
	out := make([]metrics.ThresholdVersion, 0, len(versions))
	for _, version := range versions {
		out = append(out, thresholdDTO(version))
	}
	return out
}

func (h *MetricHandler) handleListThresholds(w http.ResponseWriter, r *http.Request) {
	versions, err := h.repo.ListThresholdVersions(r.Context(), chi.URLParam(r, "metricId"))
	if err != nil {
		h.writeError(w, "list thresholds", err)
		return
	}
	searchhttp.WriteJSON(w, http.StatusOK, map[string]any{"versions": thresholdDTOs(versions)})
}

func (h *MetricHandler) handleAppendThreshold(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, searchhttp.MaximumRequestBytes)
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	var input *metrics.ThresholdInput
	if err := decoder.Decode(&input); err != nil || input == nil || decoder.Decode(new(any)) != io.EOF {
		searchhttp.WriteError(w, http.StatusBadRequest, "invalid threshold request", nil)
		return
	}
	stored := postgres.ThresholdVersionInput{Disabled: input.Disabled, A: input.A, B: input.B, C: input.C, ExpectedSequence: input.ExpectedSequence, EffectiveFrom: input.EffectiveFrom}
	if input.Direction != "" {
		direction := input.Direction
		stored.Direction = &direction
	}
	version, err := h.repo.AppendThresholdVersion(r.Context(), chi.URLParam(r, "metricId"), stored, func(metric m.Metric) error {
		definition, ok := metrics.LookupType(metric.Type)
		if !ok {
			return &metrics.ValidationError{Code: "invalid_metric", Message: "metric has an unknown type " + metric.Type}
		}
		return metrics.ValidateThreshold(definition, *input)
	})
	if err != nil {
		h.writeError(w, "append threshold", err)
		return
	}
	searchhttp.WriteJSON(w, http.StatusCreated, thresholdDTO(*version))
}

func (h *MetricHandler) handleDeleteThreshold(w http.ResponseWriter, r *http.Request) {
	if err := h.repo.DeleteThresholdVersion(r.Context(), chi.URLParam(r, "metricId"), chi.URLParam(r, "versionId")); err != nil {
		h.writeError(w, "delete threshold", err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// parseWindow reads preset, start, end, resolution and anchor query parameters.
func (h *MetricHandler) parseWindow(r *http.Request) (metrics.WindowRequest, *time.Time, error) {
	query := r.URL.Query()
	window := metrics.WindowRequest{Preset: query.Get("preset"), Resolution: query.Get("resolution")}
	parse := func(name string) (*time.Time, error) {
		raw := query.Get(name)
		if raw == "" {
			return nil, nil
		}
		parsed, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			return nil, errors.New(name + " must be an RFC3339 timestamp")
		}
		parsed = parsed.UTC()
		return &parsed, nil
	}
	var err error
	if window.Start, err = parse("start"); err != nil {
		return window, nil, err
	}
	if window.End, err = parse("end"); err != nil {
		return window, nil, err
	}
	anchor, err := parse("anchor")
	if err != nil {
		return window, nil, err
	}
	if anchor != nil {
		now := h.now().UTC()
		if anchor.After(now) || now.Sub(*anchor) > maximumAnchorAge {
			return window, nil, errors.New("anchor must be within the last 15 minutes")
		}
	}
	return window, anchor, nil
}

func (h *MetricHandler) handleEvaluate(refresh bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		window, anchor, err := h.parseWindow(r)
		if err != nil {
			searchhttp.WriteError(w, http.StatusBadRequest, err.Error(), nil)
			return
		}
		snapshot, err := h.repo.MetricEvaluationSnapshot(r.Context(), chi.URLParam(r, "metricId"))
		if err != nil {
			h.writeError(w, "evaluate", err)
			return
		}
		if err := validateMetricFilter(snapshot.Filter, snapshot.Metric.Type); err != nil {
			h.writeError(w, "evaluate", err)
			return
		}
		if h.evaluator == nil {
			searchhttp.WriteError(w, http.StatusServiceUnavailable, "metrics evaluation is not configured", nil)
			return
		}
		result, err := h.evaluator.Evaluate(r.Context(), metrics.EvaluationRequest{
			Metric:     metrics.MetricSnapshot{ID: snapshot.Metric.ID, Type: snapshot.Metric.Type, CalculationRevision: snapshot.Metric.CalculationRevision},
			Filter:     metrics.FilterSnapshot{ID: snapshot.Filter.ID, Scope: snapshot.Filter.Scope, OQL: snapshot.Filter.OQL},
			Window:     window,
			Anchor:     anchor,
			Thresholds: thresholdDTOs(snapshot.Thresholds),
			Refresh:    refresh,
		})
		if err != nil {
			if r.Context().Err() != nil {
				return
			}
			if errors.Is(err, ErrMetricsBusy) {
				w.Header().Set("Retry-After", "2")
				searchhttp.WriteError(w, http.StatusServiceUnavailable, "metrics evaluation is busy; retry shortly", nil)
				return
			}
			status, message := http.StatusBadGateway, "query service unavailable"
			if isQueryTimeout(err) {
				status, message = http.StatusGatewayTimeout, "metric calculation timed out"
			}
			h.logger.Warn("metric evaluation failed", "metric_id", snapshot.Metric.ID, "error", err)
			searchhttp.WriteError(w, status, message, nil)
			return
		}
		if result.RetryAfter != "" {
			w.Header().Set("Retry-After", result.RetryAfter)
		}
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(result.Status)
		_, _ = w.Write(result.Body)
	}
}

func (h *MetricHandler) writeError(w http.ResponseWriter, operation string, err error) {
	var filterErr *MetricFilterError
	var validation *metrics.ValidationError
	var effectiveErr *postgres.ThresholdEffectiveError
	switch {
	case errors.Is(err, postgres.ErrMetricNotFound):
		searchhttp.WriteError(w, http.StatusNotFound, "metric not found", nil)
	case errors.Is(err, postgres.ErrThresholdVersionNotFound):
		searchhttp.WriteError(w, http.StatusNotFound, "threshold version not found", nil)
	case errors.Is(err, postgres.ErrProjectNotFound):
		searchhttp.WriteError(w, http.StatusNotFound, "project not found", nil)
	case errors.Is(err, postgres.ErrSavedFilterNotFound):
		searchhttp.WriteError(w, http.StatusBadRequest, "filter not found", nil)
	case errors.Is(err, postgres.ErrThresholdSequenceConflict):
		searchhttp.WriteError(w, http.StatusConflict, err.Error(), nil)
	case errors.Is(err, postgres.ErrThresholdVersionLimit):
		searchhttp.WriteJSON(w, http.StatusConflict, map[string]string{"error": err.Error(), "code": "threshold_version_limit"})
	case errors.As(err, &effectiveErr):
		searchhttp.WriteJSON(w, http.StatusConflict, map[string]any{
			"error": err.Error(), "code": "threshold_effective_conflict", "latestEffectiveFrom": effectiveErr.Latest.UTC(),
		})
	case errors.As(err, &filterErr):
		status := http.StatusBadRequest
		if operation == "evaluate" {
			// A stored binding that no longer validates needs repair, not a different request.
			status = http.StatusConflict
		}
		searchhttp.WriteJSON(w, status, map[string]any{"error": filterErr.Message, "code": "invalid_metric_filter", "diagnostics": filterErr.Diagnostics})
	case errors.As(err, &validation):
		searchhttp.WriteJSON(w, http.StatusBadRequest, map[string]any{"error": validation.Message, "code": validation.Code})
	default:
		h.logger.Error("metric operation failed", "operation", operation, "error", err)
		searchhttp.WriteError(w, http.StatusInternalServerError, "metric "+strings.TrimSpace(operation)+" failed", nil)
	}
}

package api

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/stanterprise/observer/internal/markers"
	m "github.com/stanterprise/observer/internal/models"
	"github.com/stanterprise/observer/internal/repository"
	pgRepo "github.com/stanterprise/observer/internal/repository/postgres"
)

type PostgresHandler struct {
	repo        *pgRepo.PostgresRepository
	liveRunRepo liveRunRepository
	logger      *slog.Logger
}

type liveRunRepository interface {
	GetTestRun(ctx context.Context, id string) (*m.TestRun, error)
}

func NewPostgresHandler(repo *pgRepo.PostgresRepository, logger *slog.Logger) *PostgresHandler {
	if logger == nil {
		logger = slog.Default()
	}
	return &PostgresHandler{repo: repo, logger: logger}
}

func (h *PostgresHandler) RegisterRoutes(r chi.Router) {
	r.Get("/api/tests", h.handleTests)
	r.Get("/api/tests/{testId}/trends", h.handleTestTrends)
	r.Get("/api/runs", h.handleRuns)
	r.Get("/api/runs/stats", h.handleRunsStats)
	r.Get("/api/runs/{runId}/summary", h.handleRunSummary)
	r.Get("/api/runs/{runId}", h.handleRunDetail)
	r.Get("/api/runs/{runId}/tests/{testId}", h.handleTestDetailByRunAndTest)
	r.Delete("/api/runs/delete", h.handleDeleteRuns)
	r.Post("/api/runs/markers", h.handleUpdateMarker)
	r.Delete("/api/runs/markers", h.handleUpdateMarker)
	r.Get("/api/markers", h.handleMarkers)
	r.Get("/api/markers/stats", h.handleMarkerStats)
}

func (h *PostgresHandler) handleTests(w http.ResponseWriter, r *http.Request) {
	filter := pgRepo.ListRunsFilter{
		RunID:       r.URL.Query().Get("runId"),
		Status:      r.URL.Query().Get("status"),
		ProjectName: r.URL.Query().Get("project"),
		MarkerKey:   r.URL.Query().Get("markerKey"),
	}
	if r.URL.Query().Has("markerValue") {
		value := r.URL.Query().Get("markerValue")
		filter.MarkerValue = &value
	}
	if filter.MarkerValue != nil && filter.MarkerKey == "" {
		h.logger.Warn("marker value without key")
		h.badRequest(w, "markerKey is required with markerValue")
		return
	}
	limit, offset := parseLimitOffset(r, 20)
	docs, total, err := h.repo.GetRuns(r.Context(), filter, limit, offset, false)
	if err != nil {
		h.logger.Error("failed to fetch test runs from postgres", "error", err)
		h.internalError(w)
		return
	}

	tests := make([]*m.Test, 0)
	for _, doc := range docs {
		tests = append(tests, doc.Tests...)
		for _, suite := range doc.Suites {
			collectSuiteTests(suite, &tests)
		}
	}

	h.writeJSON(w, map[string]interface{}{
		"data": tests,
		"pagination": map[string]interface{}{
			"total":  total,
			"limit":  limit,
			"offset": offset,
		},
	})
}

func (h *PostgresHandler) handleRuns(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		h.methodNotAllowed(w)
		return
	}

	limit, offset := parseLimitOffset(r, 50)
	filter := pgRepo.ListRunsFilter{MarkerKey: r.URL.Query().Get("markerKey")}
	if r.URL.Query().Has("markerValue") {
		value := r.URL.Query().Get("markerValue")
		filter.MarkerValue = &value
	}
	if filter.MarkerValue != nil && filter.MarkerKey == "" {
		h.badRequest(w, "markerKey is required with markerValue")
		return
	}
	stats, err := h.repo.GetFilteredRunStats(r.Context(), filter, limit, offset)
	if err != nil {
		h.logger.Error("failed to fetch run stats from postgres", "error", err)
		h.internalError(w)
		return
	}

	runIDs := make([]string, 0, len(stats))
	for _, stat := range stats {
		runIDs = append(runIDs, stat.RunID)
	}

	metadataByRunID, err := h.repo.GetRunMetadataByIDs(r.Context(), runIDs)
	if err != nil {
		h.logger.Error("failed to fetch run metadata from postgres", "error", err)
		h.internalError(w)
		return
	}
	markersByRunID, err := h.repo.GetRunMarkersByIDs(r.Context(), runIDs)
	if err != nil {
		h.logger.Error("failed to fetch run markers", "error", err)
		h.internalError(w)
		return
	}

	runs := make([]map[string]interface{}, 0, len(stats))
	for _, stat := range stats {
		runStatus := "NOT_RUN"
		if stat.Total == 0 {
			runStatus = "NOT_RUN"
		}
		if stat.NotRun == stat.Total {
			runStatus = "NOT_RUN"
		}
		if stat.Passed+stat.Flaky+stat.Skipped == stat.Total {
			runStatus = "PASSED"
		}
		if stat.NotRun == 0 {
			if stat.Failed > 0 || stat.Broken > 0 || stat.TimedOut > 0 || stat.Interrupted > 0 {
				runStatus = "FAILED"
			} else if stat.Running > 0 {
				runStatus = "RUNNING"
			}
		} else {
			runStatus = "RUNNING"
		}

		metadata := map[string]interface{}{}
		if m, ok := metadataByRunID[stat.RunID]; ok && m != nil {
			metadata = m
		}

		runs = append(runs, map[string]interface{}{
			"id":         stat.RunID,
			"name":       stat.Name,
			"createdAt":  stat.CreatedAt,
			"updatedAt":  stat.UpdatedAt,
			"totalTests": stat.Total,
			"status":     runStatus,
			"metadata":   metadata,
			"markers":    markersByRunID[stat.RunID],
			"statistics": stat,
		})
	}

	h.writeJSON(w, map[string]interface{}{"runs": runs})
}

func (h *PostgresHandler) handleRunsStats(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		h.methodNotAllowed(w)
		return
	}

	limit, offset := parseLimitOffset(r, 50)
	stats, err := h.repo.GetAllRunStats(r.Context(), limit, offset)
	if err != nil {
		h.logger.Error("failed to fetch run stats from postgres", "error", err)
		h.internalError(w)
		return
	}

	h.writeJSON(w, map[string]interface{}{"runs": stats})
}

func (h *PostgresHandler) handleRunDetail(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		h.methodNotAllowed(w)
		return
	}

	runID := routeParamOrPath(r, "runId", "/api/runs/", "")
	if runID == "" {
		h.badRequest(w, "Run ID required")
		return
	}

	notModified, exists, err := h.runDetailNotModified(w, r, runID)
	if err != nil {
		h.logger.Error("failed to check run version", "run_id", runID, "error", err)
		h.internalError(w)
		return
	}
	if !exists {
		h.notFound(w, "Run not found")
		return
	}
	if notModified {
		return
	}

	doc, err := h.repo.GetRun(r.Context(), runID, false)
	if err != nil {
		h.logger.Error("failed to fetch run from postgres", "run_id", runID, "error", err)
		h.internalError(w)
		return
	}
	if doc == nil {
		h.notFound(w, "Run not found")
		return
	}
	if err := stripRunAttachmentBodies(doc); err != nil {
		h.logger.Error("failed to remove attachment bodies from run response", "run_id", runID, "error", err)
		h.internalError(w)
		return
	}

	h.writeJSON(w, doc)
}

func (h *PostgresHandler) handleRunSummary(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		h.methodNotAllowed(w)
		return
	}

	runID := routeParamOrPath(r, "runId", "/api/runs/", "/summary")
	if runID == "" {
		h.badRequest(w, "Run ID required")
		return
	}

	notModified, exists, err := h.runDetailNotModified(w, r, runID)
	if err != nil {
		h.logger.Error("failed to check run summary version", "run_id", runID, "error", err)
		h.internalError(w)
		return
	}
	if !exists {
		h.notFound(w, "Run not found")
		return
	}
	if notModified {
		return
	}

	doc, err := h.repo.GetRunSummary(r.Context(), runID)
	if err != nil {
		h.logger.Error("failed to fetch run summary from postgres", "run_id", runID, "error", err)
		h.internalError(w)
		return
	}
	if doc == nil {
		h.notFound(w, "Run not found")
		return
	}

	h.writeJSON(w, doc)
}

func (h *PostgresHandler) runDetailNotModified(w http.ResponseWriter, r *http.Request, runID string) (bool, bool, error) {
	etag, exists, err := h.repo.GetRunDetailVersion(r.Context(), runID)
	if err != nil {
		return false, false, err
	}
	if !exists {
		return false, false, nil
	}

	w.Header().Set("ETag", etag)
	w.Header().Set("Cache-Control", "private, no-cache")
	if ifNoneMatch(r.Header.Get("If-None-Match"), etag) {
		w.WriteHeader(http.StatusNotModified)
		return true, true, nil
	}
	return false, true, nil
}

func ifNoneMatch(header, etag string) bool {
	for _, candidate := range strings.Split(header, ",") {
		candidate = strings.TrimSpace(candidate)
		if candidate == "*" || strings.TrimPrefix(candidate, "W/") == etag {
			return true
		}
	}
	return false
}

func (h *PostgresHandler) handleTestDetailByRunAndTest(w http.ResponseWriter, r *http.Request) {
	runID, testID := runAndTestParams(r)
	if runID == "" || testID == "" {
		h.badRequest(w, "Run ID and Test ID required")
		return
	}

	test, err := h.repo.GetTest(r.Context(), runID, testID)
	if err != nil {
		h.logger.Error("failed to fetch test from postgres", "run_id", runID, "test_id", testID, "error", err)
		h.internalError(w)
		return
	}
	if test == nil {
		h.notFound(w, "Test not found")
		return
	}
	foundTests := []*m.Test{test}

	liveTests, err := h.loadLiveRunningTestDetails(r.Context(), runID, foundTests)
	if err != nil {
		h.logger.Error("failed to load live running test details", "run_id", runID, "test_id", testID, "error", err)
		h.internalError(w)
		return
	}
	if liveTests != nil {
		foundTests = liveTests
	}
	for _, test := range foundTests {
		if err := stripTestAttachmentBodies(test); err != nil {
			h.logger.Error("failed to remove attachment bodies from test response", "run_id", runID, "test_id", testID, "error", err)
			h.internalError(w)
			return
		}
	}

	h.writeJSON(w, map[string]interface{}{
		"runId": runID,
		"tests": foundTests,
	})
}

func (h *PostgresHandler) handleTestTrends(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		h.methodNotAllowed(w)
		return
	}

	testID := routeParamOrPath(r, "testId", "/api/tests/", "/trends")
	if testID == "" {
		h.badRequest(w, "Test ID required")
		return
	}

	limit := int64(50)
	if l := r.URL.Query().Get("limit"); l != "" {
		if parsed, err := strconv.ParseInt(l, 10, 64); err == nil && parsed > 0 {
			limit = parsed
		}
	}

	trends, err := h.repo.GetTestTrends(r.Context(), testID, limit)
	if err != nil {
		h.logger.Error("failed to fetch test trends from postgres", "test_id", testID, "error", err)
		h.internalError(w)
		return
	}
	if trends == nil {
		trends = []*pgRepo.TestTrendItem{}
	}

	h.writeJSON(w, map[string]interface{}{
		"testId": testID,
		"trends": trends,
		"count":  len(trends),
	})
}

func (h *PostgresHandler) handleMarkers(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		h.methodNotAllowed(w)
		return
	}

	markers, err := h.repo.GetUniqueMarkers(r.Context())
	if err != nil {
		h.logger.Error("failed to fetch markers from postgres", "error", err)
		h.internalError(w)
		return
	}

	h.writeJSON(w, map[string]interface{}{
		"markers": markers,
		"count":   len(markers),
	})
}

func (h *PostgresHandler) handleMarkerStats(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		h.methodNotAllowed(w)
		return
	}

	key := r.URL.Query().Get("key")
	if key == "" {
		h.badRequest(w, "Marker key required")
		return
	}
	var value *string
	if r.URL.Query().Has("value") {
		v := r.URL.Query().Get("value")
		value = &v
	}
	queryMarker := markers.Marker{Key: key}
	if value != nil {
		queryMarker.Value = *value
	}
	if _, err := markers.Normalize(queryMarker); err != nil {
		h.logger.Warn("invalid marker statistics query", "reason", err.Error())
		h.badRequest(w, err.Error())
		return
	}

	stats, err := h.repo.GetRunStatsByMarker(r.Context(), key, value)
	if err != nil {
		h.logger.Error("failed to fetch marker stats from postgres", "error", err)
		h.internalError(w)
		return
	}

	h.writeJSON(w, map[string]interface{}{
		"key":   key,
		"value": value,
		"runs":  stats,
	})
}

func (h *PostgresHandler) handleDeleteRuns(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodDelete && r.Method != http.MethodPost {
		h.methodNotAllowed(w)
		return
	}

	var req struct {
		RunIDs []string `json:"runIds"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		h.logger.Error("failed to decode delete request", "error", err)
		h.badRequest(w, "Invalid request body")
		return
	}
	if len(req.RunIDs) == 0 {
		h.badRequest(w, "No run IDs provided")
		return
	}

	deleted, err := h.repo.DeleteRuns(r.Context(), req.RunIDs)
	if err != nil {
		h.logger.Error("failed to delete runs from postgres", "runIds", req.RunIDs, "error", err)
		h.internalError(w)
		return
	}

	h.writeJSON(w, map[string]interface{}{
		"deleted":   deleted,
		"requested": len(req.RunIDs),
	})
}

func (h *PostgresHandler) handleUpdateMarker(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodDelete && r.Method != http.MethodPost {
		h.methodNotAllowed(w)
		return
	}

	var req struct {
		RunIDs []string `json:"runIds"`
		Marker *struct {
			Key   *string `json:"key"`
			Value *string `json:"value"`
		} `json:"marker"`
	}
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&req); err != nil {
		h.logger.Error("failed to decode marker update request", "error", err)
		h.badRequest(w, "Invalid request body")
		return
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		h.logger.Warn("invalid trailing marker request data")
		h.badRequest(w, "Invalid request body")
		return
	}
	if len(req.RunIDs) == 0 {
		h.badRequest(w, "No run IDs provided")
		return
	}

	for _, id := range req.RunIDs {
		if err := repository.ValidateRunID(id); err != nil {
			h.logger.Warn("invalid marker mutation run ID")
			h.badRequest(w, "Invalid run ID")
			return
		}
	}
	if req.Marker == nil || req.Marker.Key == nil || req.Marker.Value == nil {
		h.logger.Warn("invalid structured marker request")
		h.badRequest(w, "Marker key and value must be strings")
		return
	}
	marker := markers.Marker{Key: *req.Marker.Key, Value: *req.Marker.Value}
	normalized, err := markers.Normalize(marker)
	if err != nil {
		h.logger.Warn("invalid marker", "reason", err.Error())
		h.badRequest(w, err.Error())
		return
	}
	add := r.Method == http.MethodPost
	if add {
		marker = normalized
	}
	result, err := h.repo.MutateRunsMarker(r.Context(), req.RunIDs, marker, add)
	if err != nil {
		h.logger.Error("failed to update markers in postgres", "runIds", req.RunIDs, "error", err)
		h.internalError(w)
		return
	}

	h.writeJSON(w, result)
}

func (h *PostgresHandler) writeJSON(w http.ResponseWriter, payload interface{}) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(payload)
}

func (h *PostgresHandler) methodNotAllowed(w http.ResponseWriter) {
	http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
}

func (h *PostgresHandler) badRequest(w http.ResponseWriter, message string) {
	http.Error(w, message, http.StatusBadRequest)
}

func (h *PostgresHandler) notFound(w http.ResponseWriter, message string) {
	http.Error(w, message, http.StatusNotFound)
}

func (h *PostgresHandler) internalError(w http.ResponseWriter) {
	http.Error(w, "Internal server error", http.StatusInternalServerError)
}

func parseLimitOffset(r *http.Request, defaultLimit int64) (int64, int64) {
	limit := defaultLimit
	offset := int64(0)
	if l := r.URL.Query().Get("limit"); l != "" {
		if parsed, err := strconv.ParseInt(l, 10, 64); err == nil && parsed > 0 {
			limit = parsed
		}
	}
	if o := r.URL.Query().Get("offset"); o != "" {
		if parsed, err := strconv.ParseInt(o, 10, 64); err == nil && parsed >= 0 {
			offset = parsed
		}
	}
	return limit, offset
}

func flattenRunTests(doc *m.TestRun) []*m.Test {
	tests := make([]*m.Test, 0, len(doc.Tests))
	tests = append(tests, doc.Tests...)
	for _, suite := range doc.Suites {
		collectSuiteTests(suite, &tests)
	}
	return tests
}

func collectSuiteTests(suite *m.Suite, target *[]*m.Test) {
	*target = append(*target, suite.Tests...)
	for _, nested := range suite.Suites {
		collectSuiteTests(nested, target)
	}
}

func findTestsInRun(doc *m.TestRun, testID string) []*m.Test {
	found := make([]*m.Test, 0, 1)
	for _, test := range doc.Tests {
		if test.ID == testID {
			found = append(found, test)
			return found
		}
	}
	for _, suite := range doc.Suites {
		findTestsInSuite(suite, testID, &found)
		if len(found) > 0 {
			break
		}
	}
	return found
}

func findTestsInSuite(suite *m.Suite, testID string, found *[]*m.Test) {
	for _, test := range suite.Tests {
		if test.ID == testID {
			*found = append(*found, test)
			return
		}
	}
	for _, nested := range suite.Suites {
		findTestsInSuite(nested, testID, found)
		if len(*found) > 0 {
			return
		}
	}
}

func (h *PostgresHandler) loadLiveRunningTestDetails(ctx context.Context, runID string, tests []*m.Test) ([]*m.Test, error) {
	if h.liveRunRepo == nil || !needsLiveRunningDetails(tests) {
		return nil, nil
	}

	liveDoc, err := h.liveRunRepo.GetTestRun(ctx, runID)
	if err != nil {
		return nil, err
	}
	if liveDoc == nil {
		return nil, nil
	}

	liveTests := make([]*m.Test, 0, len(tests))
	for _, test := range tests {
		liveMatches := findTestsInRun(liveDoc, test.ID)
		if len(liveMatches) == 0 {
			liveTests = append(liveTests, test)
			continue
		}
		liveTests = append(liveTests, mergeLiveRunningTestDetails(test, liveMatches[0]))
	}

	return liveTests, nil
}

func needsLiveRunningDetails(tests []*m.Test) bool {
	for _, test := range tests {
		if test != nil && (test.Status == "RUNNING" || test.Status == "") {
			return true
		}
	}
	return false
}

func mergeLiveRunningTestDetails(base, live *m.Test) *m.Test {
	if base == nil {
		return live
	}
	if live == nil {
		return base
	}

	merged := *base
	if live.Status != "" {
		merged.Status = live.Status
	}
	if live.StartTime != nil {
		merged.StartTime = live.StartTime
	}
	if live.EndTime != nil {
		merged.EndTime = live.EndTime
	}
	if live.Duration != nil {
		merged.Duration = live.Duration
	}
	if !live.UpdatedAt.IsZero() {
		merged.UpdatedAt = live.UpdatedAt
	}
	if live.RetryIndex != nil {
		merged.RetryIndex = live.RetryIndex
	}
	if len(live.Attempts) > 0 {
		merged.Attempts = live.Attempts
	}

	return &merged
}

func buildTestStatistics(tests []*m.Test) map[string]int {
	stats := map[string]int{
		"total":       len(tests),
		"passed":      0,
		"failed":      0,
		"skipped":     0,
		"running":     0,
		"broken":      0,
		"timedout":    0,
		"interrupted": 0,
		"unknown":     0,
		"flaky":       0,
	}
	for _, test := range tests {
		switch test.Status {
		case "PASSED":
			stats["passed"]++
		case "FAILED":
			stats["failed"]++
		case "SKIPPED":
			stats["skipped"]++
		case "RUNNING", "":
			stats["running"]++
		case "BROKEN":
			stats["broken"]++
		case "TIMEDOUT":
			stats["timedout"]++
		case "INTERRUPTED":
			stats["interrupted"]++
		case "FLAKY":
			stats["flaky"]++
		default:
			stats["unknown"]++
		}
	}
	return stats
}

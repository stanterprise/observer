package api

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	m "github.com/stanterprise/observer/internal/models"
)

type runInspectionRepository interface {
	GetRunOverview(ctx context.Context, runID string) (*m.TestRun, *m.RunStat, error)
	ListRunTestSummaries(ctx context.Context, runID, after, status string, limit int) ([]m.Test, error)
}

func (h *PostgresHandler) handleRunOverview(w http.ResponseWriter, r *http.Request) {
	run, stats, err := h.runInspectionRepo.GetRunOverview(r.Context(), chi.URLParam(r, "runId"))
	if err != nil {
		h.logger.Error("failed to fetch run overview", "error", err)
		h.internalError(w)
		return
	}
	if run == nil {
		h.notFound(w, "Run not found")
		return
	}
	h.writeJSON(w, struct {
		Run        *m.TestRun `json:"run"`
		Statistics *m.RunStat `json:"statistics"`
	}{run, stats})
}

func (h *PostgresHandler) handleRunTestPage(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	limit := 20
	if query.Has("limit") {
		var err error
		limit, err = strconv.Atoi(query.Get("limit"))
		if err != nil || limit < 1 || limit > 100 {
			h.badRequest(w, "limit must be an integer from 1 to 100")
			return
		}
	}
	status := strings.ToUpper(query.Get("status"))
	switch status {
	case "", "PASSED", "FAILED", "FLAKY", "SKIPPED", "BROKEN", "TIMEDOUT", "INTERRUPTED", "UNKNOWN", "NOT_RUN", "RUNNING":
	default:
		h.badRequest(w, "unknown test outcome")
		return
	}
	after := query.Get("after")
	if len(after) > 1024 || strings.ContainsRune(after, 0) {
		h.badRequest(w, "invalid after cursor")
		return
	}
	runID := chi.URLParam(r, "runId")
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	tests, err := h.runInspectionRepo.ListRunTestSummaries(ctx, runID, after, status, limit+1)
	if err != nil {
		h.logger.Error("failed to fetch run test page", "error", err)
		h.internalError(w)
		return
	}
	if tests == nil {
		h.notFound(w, "Run not found")
		return
	}
	page := struct {
		Limit int    `json:"limit"`
		Next  string `json:"nextCursor,omitempty"`
	}{Limit: limit}
	if len(tests) > limit {
		tests = tests[:limit]
		page.Next = tests[limit-1].ID
	}
	h.writeJSON(w, map[string]any{"runId": runID, "tests": tests, "pagination": page})
}

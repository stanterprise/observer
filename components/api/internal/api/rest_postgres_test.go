package api

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	m "github.com/stanterprise/observer/internal/models"
	pgRepo "github.com/stanterprise/observer/internal/repository/postgres"
	"github.com/stanterprise/observer/internal/storage"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

type signedAttachmentDriver struct {
	storage.Driver
	storageKey    string
	content       []byte
	downloadError error
}

func (d *signedAttachmentDriver) Download(_ context.Context, storageKey string) (io.ReadCloser, error) {
	d.storageKey = storageKey
	if d.downloadError != nil {
		return nil, d.downloadError
	}
	return io.NopCloser(bytes.NewReader(d.content)), nil
}

func TestPostgresTextAttachmentPreview(t *testing.T) {
	content := strings.Repeat("Observer <script>alert('text only')</script>\n", 4000)
	for _, tc := range []struct {
		name          string
		storage       string
		mimeType      string
		mode          string
		content       string
		wantStatus    int
		wantLength    int
		truncated     bool
		downloadError error
	}{
		{"s3 snippet", "s3", "text/plain", "1", content, 200, 4096, true, nil},
		{"s3 full", "s3", "text/plain", "full", content, 200, len(content), false, nil},
		{"inline snippet", "inline", "application/json", "1", content, 200, 4096, true, nil},
		{"inline full", "inline", "text/plain", "full", content, 200, len(content), false, nil},
		{"image refused", "s3", "image/png", "1", content, 415, 0, false, nil},
		{"invalid mode", "s3", "text/plain", "invalid", content, 400, 0, false, nil},
		{"download failure", "s3", "text/plain", "1", content, 502, 0, false, errors.New("storage unavailable")},
		{"oversized full", "s3", "text/plain", "full", strings.Repeat("x", 16*1024*1024+1), 413, 0, false, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			handler, db := setupPostgresHandler(t)
			key := "run-1/test-1/0/_test/hash.txt"
			seedAttempts(t, db, m.TestAttempt{
				ID: "attempt-1", RunID: "run-1", TestID: "test-1",
				Attachments: []map[string]interface{}{{
					"name": "file.txt", "storage": tc.storage, "storage_key": key,
					"mime_type": tc.mimeType, "content_encoding": "base64",
					"content": base64.StdEncoding.EncodeToString([]byte(tc.content)),
				}},
			})
			driver := &signedAttachmentDriver{content: []byte(tc.content), downloadError: tc.downloadError}
			router := chi.NewRouter()
			NewPostgresAttachmentHandler(handler.repo, driver, nil).RegisterRoutes(router)
			req := httptest.NewRequest(http.MethodGet, "/api/attachments/"+url.PathEscape(key)+"?preview="+tc.mode, nil)
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d; body = %s", rec.Code, tc.wantStatus, rec.Body.String())
			}
			if rec.Code == http.StatusOK {
				var response struct {
					Text      string `json:"text"`
					Truncated bool   `json:"truncated"`
				}
				if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
					t.Fatal(err)
				}
				if response.Text != tc.content[:tc.wantLength] || response.Truncated != tc.truncated {
					t.Fatalf("incorrect preview: %d bytes, truncated=%v", len(response.Text), response.Truncated)
				}
				if rec.Header().Get("Content-Type") != "application/json" || rec.Header().Get("Location") != "" {
					t.Fatal("preview was not served as same-origin JSON")
				}
			}
		})
	}
}

func TestPostgresStepAttachmentDownload(t *testing.T) {
	handler, db := setupPostgresHandler(t)
	key := "run-1/test-1/1/step-2/hash.png"
	steps := stepPayload(t, []*m.StepDocument{{ID: "step-1", Steps: []*m.StepDocument{{
		ID: "step-2", Attachments: []map[string]interface{}{{"storage": "s3", "storage_key": key, "mime_type": "image/png"}},
	}}}})
	seedAttempts(t, db, m.TestAttempt{ID: "attempt-1", RunID: "run-1", TestID: "test-1", Steps: steps})
	driver := &signedAttachmentDriver{}
	router := chi.NewRouter()
	NewPostgresAttachmentHandler(handler.repo, driver, nil).RegisterRoutes(router)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/attachments/"+url.PathEscape(key), nil))
	if rec.Code != http.StatusTemporaryRedirect || driver.storageKey != key {
		t.Fatalf("nested step attachment lookup failed: status=%d key=%q", rec.Code, driver.storageKey)
	}
}

func TestPostgresAttachmentDeliveryHeaders(t *testing.T) {
	for _, tc := range []struct {
		name            string
		storageType     string
		mimeType        string
		fileExt         string
		content         string
		wantContentType string
		wantDisposition string
	}{
		{
			name:            "inline HTML is downloaded as opaque bytes",
			storageType:     "inline",
			mimeType:        "text/html",
			fileExt:         "html",
			content:         "<script>alert(1)</script>",
			wantContentType: "application/octet-stream",
			wantDisposition: "attachment; filename=payload.html",
		},
		{
			name:            "S3 SVG is proxied as opaque bytes",
			storageType:     "s3",
			mimeType:        "image/svg+xml",
			fileExt:         "svg",
			content:         "<svg onload=\"alert(1)\"></svg>",
			wantContentType: "application/octet-stream",
			wantDisposition: "attachment; filename=payload.svg",
		},
		{
			name:            "inline PNG remains displayable",
			storageType:     "inline",
			mimeType:        "image/png",
			fileExt:         "png",
			content:         "png-bytes",
			wantContentType: "image/png",
			wantDisposition: "inline; filename=payload.png",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			handler, db := setupPostgresHandler(t)
			key := "run-1/test-1/0/_test/payload." + tc.fileExt
			seedAttempts(t, db, m.TestAttempt{
				ID: "attempt-1", RunID: "run-1", TestID: "test-1",
				Attachments: []map[string]interface{}{{
					"name":    "payload." + tc.fileExt,
					"storage": tc.storageType, "storage_key": key,
					"mime_type": tc.mimeType, "content": tc.content,
				}},
			})
			driver := &signedAttachmentDriver{content: []byte(tc.content)}
			router := chi.NewRouter()
			NewPostgresAttachmentHandler(handler.repo, driver, nil).RegisterRoutes(router)
			req := httptest.NewRequest(http.MethodGet, "/api/attachments/"+url.PathEscape(key), nil)
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)

			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200; body = %s", rec.Code, rec.Body.String())
			}
			if got := rec.Header().Get("Content-Type"); got != tc.wantContentType {
				t.Errorf("Content-Type = %q, want %q", got, tc.wantContentType)
			}
			if got := rec.Header().Get("Content-Disposition"); got != tc.wantDisposition {
				t.Errorf("Content-Disposition = %q, want %q", got, tc.wantDisposition)
			}
			if got := rec.Header().Get("X-Content-Type-Options"); got != "nosniff" {
				t.Errorf("X-Content-Type-Options = %q, want nosniff", got)
			}
			if rec.Body.String() != tc.content {
				t.Errorf("body = %q, want %q", rec.Body.String(), tc.content)
			}
		})
	}
}

func (d *signedAttachmentDriver) GetSignedURL(_ context.Context, storageKey string, _ time.Duration) (string, error) {
	d.storageKey = storageKey
	return "https://storage.example/download", nil
}

func TestPostgresAttachmentDownloadStorageKey(t *testing.T) {
	for _, tc := range []struct {
		name       string
		storageKey string
		path       string
	}{
		{"encoded slash", "run-1/test-1/0/_test/object.txt", "run-1%2Ftest-1%2F0%2F_test%2Fobject.txt"},
		{"literal slash", "run-1/test-1/0/_test/object.txt", "run-1/test-1/0/_test/object.txt"},
		{"special characters", "run-1/test-1/0/_test/a+b %.txt", url.PathEscape("run-1/test-1/0/_test/a+b %.txt")},
		{"literal percent escape", "run-1/test-1/0/_test/literal%2F.txt", url.PathEscape("run-1/test-1/0/_test/literal%2F.txt")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			handler, db := setupPostgresHandler(t)
			seedAttempts(t, db, m.TestAttempt{
				ID: "attempt-1", RunID: "run-1", TestID: "test-1",
				Attachments: []map[string]interface{}{{
					"name": "object.png", "storage": "s3", "storage_key": tc.storageKey, "mime_type": "image/png",
				}},
			})
			driver := &signedAttachmentDriver{}
			router := chi.NewRouter()
			NewPostgresAttachmentHandler(handler.repo, driver, nil).RegisterRoutes(router)
			req := httptest.NewRequest(http.MethodGet, "/api/attachments/"+tc.path, nil)
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)

			if rec.Code != http.StatusTemporaryRedirect {
				t.Fatalf("status = %d, want 307; body = %s", rec.Code, rec.Body.String())
			}
			if driver.storageKey != tc.storageKey {
				t.Fatalf("signed key = %q, want %q", driver.storageKey, tc.storageKey)
			}
			if got := rec.Header().Get("Location"); got != "https://storage.example/download" {
				t.Fatalf("redirect = %q, want signed URL", got)
			}
		})
	}
}

func TestPostgresHandleMarkers(t *testing.T) {
	handler, db := setupPostgresHandler(t)
	now := time.Date(2026, 4, 18, 10, 0, 0, 0, time.UTC)
	seedRuns(t, db,
		m.TestRun{ID: "run-1", Name: "Run 1", Metadata: map[string]interface{}{"MARKER": "release-1.0"}, CreatedAt: now, UpdatedAt: now},
		m.TestRun{ID: "run-2", Name: "Run 2", Metadata: map[string]interface{}{"MARKER": "release-1.0"}, CreatedAt: now.Add(time.Minute), UpdatedAt: now.Add(time.Minute)},
		m.TestRun{ID: "run-3", Name: "Run 3", Metadata: map[string]interface{}{"MARKER": "nightly"}, CreatedAt: now.Add(2 * time.Minute), UpdatedAt: now.Add(2 * time.Minute)},
		m.TestRun{ID: "run-4", Name: "Run 4", Metadata: map[string]interface{}{"environment": "staging"}, CreatedAt: now.Add(3 * time.Minute), UpdatedAt: now.Add(3 * time.Minute)},
	)
	if err := db.Omit("Run").Create(&[]m.RunMarker{
		{RunID: "run-1", Key: "release-1.0"},
		{RunID: "run-2", Key: "release-1.0"},
		{RunID: "run-3", Key: "nightly"},
	}).Error; err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodGet, "/api/markers", nil)
	rec := httptest.NewRecorder()
	handler.handleMarkers(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected status 200, got %d", rec.Code)
	}

	var response struct {
		Markers []struct {
			Key   string `json:"key"`
			Count int64  `json:"count"`
		} `json:"markers"`
		Count int `json:"count"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if response.Count != 2 {
		t.Fatalf("expected 2 unique markers, got %d", response.Count)
	}
	if len(response.Markers) != 2 {
		t.Fatalf("expected 2 marker rows, got %d", len(response.Markers))
	}
	if response.Markers[0].Key != "release-1.0" || response.Markers[0].Count != 2 {
		t.Fatalf("unexpected first marker row: %+v", response.Markers[0])
	}
}

func TestPostgresHandleRuns(t *testing.T) {
	handler, db := setupPostgresHandler(t)
	now := time.Date(2026, 4, 18, 11, 0, 0, 0, time.UTC)
	suiteID := "suite-1"
	suiteID2 := "suite-2"
	seedRuns(t, db, m.TestRun{ID: "run-1", Name: "Release", Status: "RUNNING", CreatedAt: now, UpdatedAt: now})
	seedRunStats(t, db, m.RunStat{RunID: "run-1", Name: "Release", Total: 2, Passed: 1, Failed: 1, CreatedAt: now, UpdatedAt: now})
	seedSuites(t, db,
		m.Suite{ID: suiteID, RunID: "run-1", Name: "Suite", CreatedAt: now, UpdatedAt: now},
		m.Suite{ID: suiteID2, RunID: "run-1", Name: "Suite 2", CreatedAt: now.Add(time.Second), UpdatedAt: now.Add(time.Second)},
	)
	seedTests(t, db,
		m.Test{ID: "test-root", RunID: "run-1", SuiteID: &suiteID2, Name: "Root Test", Title: "Root Test", Status: "PASSED", CreatedAt: now, UpdatedAt: now},
		m.Test{ID: "test-suite", RunID: "run-1", SuiteID: &suiteID, Name: "Suite Test", Title: "Suite Test", Status: "FAILED", CreatedAt: now.Add(time.Second), UpdatedAt: now.Add(time.Second)},
	)

	req := httptest.NewRequest(http.MethodGet, "/api/runs", nil)
	rec := httptest.NewRecorder()
	handler.handleRuns(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected status 200, got %d", rec.Code)
	}

	var response struct {
		Runs []struct {
			ID         string                 `json:"id"`
			Name       string                 `json:"name"`
			TotalTests int                    `json:"totalTests"`
			Statistics map[string]interface{} `json:"statistics"`
		} `json:"runs"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if len(response.Runs) != 1 {
		t.Fatalf("expected 1 run, got %d", len(response.Runs))
	}
	if response.Runs[0].ID != "run-1" || response.Runs[0].TotalTests != 2 {
		t.Fatalf("unexpected run summary: %+v", response.Runs[0])
	}
	if got := int(response.Runs[0].Statistics["passed"].(float64)); got != 1 {
		t.Fatalf("passed count = %d, want 1", got)
	}
	if got := int(response.Runs[0].Statistics["failed"].(float64)); got != 1 {
		t.Fatalf("failed count = %d, want 1", got)
	}
}

type runInspectionStub struct {
	overview func(runID string)
	tests    func(runID, after, status string, limit int) []m.Test
}

func (s runInspectionStub) GetRunOverview(_ context.Context, runID string) (*m.TestRun, *m.RunStat, error) {
	s.overview(runID)
	return nil, nil, nil
}

func (s runInspectionStub) ListRunTestSummaries(_ context.Context, runID, after, status string, limit int) ([]m.Test, error) {
	return s.tests(runID, after, status, limit), nil
}

func TestPostgresRunInspectionInvalidRequestsAndMissingRuns(t *testing.T) {
	for _, tc := range []struct {
		name, path, message string
		wantStatus          int
	}{
		{"invalid limit", "/api/runs/r/tests?limit=1.5", "limit must be an integer", http.StatusBadRequest},
		{"out of range", "/api/runs/r/tests?limit=101", "limit must be an integer", http.StatusBadRequest},
		{"invalid status", "/api/runs/r/tests?status=bogus", "unknown test outcome", http.StatusBadRequest},
		{"invalid cursor", "/api/runs/r/tests?after=%00", "invalid after cursor", http.StatusBadRequest},
		{"oversized cursor", "/api/runs/r/tests?after=" + strings.Repeat("a", 1025), "invalid after cursor", http.StatusBadRequest},
		{"missing test page", "/api/runs/missing/tests", "Run not found", http.StatusNotFound},
		{"missing overview", "/api/runs/missing/overview", "Run not found", http.StatusNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := NewPostgresHandler(nil, nil)
			h.runInspectionRepo = runInspectionStub{
				overview: func(runID string) {
					if tc.name != "missing overview" || runID != "missing" {
						t.Fatalf("unexpected overview lookup: %q", runID)
					}
				},
				tests: func(runID, after, status string, limit int) []m.Test {
					if tc.name != "missing test page" || runID != "missing" || after != "" || status != "" || limit != 21 {
						t.Fatalf("unexpected test page lookup: %q, %q, %q, %d", runID, after, status, limit)
					}
					return nil
				},
			}
			router := chi.NewRouter()
			h.RegisterRoutes(router)
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, tc.path, nil))
			if rec.Code != tc.wantStatus || !strings.Contains(rec.Body.String(), tc.message) {
				t.Fatalf("response = %d %s, want %d with %q", rec.Code, rec.Body, tc.wantStatus, tc.message)
			}
		})
	}
}

func TestPostgresRunTestPageCursor(t *testing.T) {
	h := NewPostgresHandler(nil, nil)
	h.runInspectionRepo = runInspectionStub{tests: func(runID, after, status string, limit int) []m.Test {
		if runID != "r" || status != "FLAKY" || limit != 2 {
			t.Fatalf("unexpected repository call: %q, %q, %q, %d", runID, after, status, limit)
		}
		switch after {
		case "":
			return []m.Test{{ID: "a", Status: "FLAKY"}, {ID: "b", Status: "FLAKY"}}
		case "a":
			return []m.Test{{ID: "b", Status: "FLAKY"}}
		default:
			t.Fatalf("unexpected cursor %q", after)
			return nil
		}
	}}
	router := chi.NewRouter()
	h.RegisterRoutes(router)
	type page struct {
		RunID      string   `json:"runId"`
		Tests      []m.Test `json:"tests"`
		Pagination struct {
			Limit      int             `json:"limit"`
			NextCursor json.RawMessage `json:"nextCursor"`
		} `json:"pagination"`
	}
	get := func(after string) page {
		t.Helper()
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/runs/r/tests?limit=1&status=flaky&after="+url.QueryEscape(after), nil))
		var result page
		if err := json.Unmarshal(rec.Body.Bytes(), &result); rec.Code != http.StatusOK || err != nil ||
			result.RunID != "r" || result.Pagination.Limit != 1 || len(result.Tests) != 1 {
			t.Fatalf("response = %d %s, decode error = %v", rec.Code, rec.Body, err)
		}
		return result
	}
	first := get("")
	var cursor string
	if err := json.Unmarshal(first.Pagination.NextCursor, &cursor); err != nil || first.Tests[0].ID != "a" || cursor != "a" {
		t.Fatalf("first page = %+v, want test a and cursor a", first)
	}
	last := get(cursor)
	if last.Tests[0].ID != "b" || last.Pagination.NextCursor != nil {
		t.Fatalf("last page = %+v, want test b without a cursor", last)
	}
}

func TestPostgresHandleRunsStatusAndUpdatedSinceFilters(t *testing.T) {
	handler, db := setupPostgresHandler(t)
	now := time.Date(2026, 4, 18, 11, 0, 0, 0, time.UTC)
	seedRuns(t, db,
		m.TestRun{ID: "active", Status: "RUNNING", CreatedAt: now, UpdatedAt: now},
		m.TestRun{ID: "abandoned", Status: "RUNNING", CreatedAt: now.Add(-72 * time.Hour), UpdatedAt: now.Add(-72 * time.Hour)},
		m.TestRun{ID: "done", Status: "PASSED", CreatedAt: now.Add(-time.Hour), UpdatedAt: now},
		m.TestRun{ID: "older-failure", Status: "FAILED", CreatedAt: now.Add(-2 * time.Hour), UpdatedAt: now},
		m.TestRun{ID: "unknown-status", CreatedAt: now.Add(-3 * time.Hour), UpdatedAt: now},
	)
	if err := db.Exec("UPDATE runs SET status = NULL WHERE id = ?", "unknown-status").Error; err != nil {
		t.Fatalf("set unknown run status to NULL: %v", err)
	}
	seedRunStats(t, db,
		m.RunStat{RunID: "active", CreatedAt: now, UpdatedAt: now},
		m.RunStat{RunID: "abandoned", Total: 1, Running: 1, CreatedAt: now.Add(-72 * time.Hour), UpdatedAt: now.Add(-72 * time.Hour)},
		m.RunStat{RunID: "done", Total: 1, Passed: 1, CreatedAt: now.Add(-time.Hour), UpdatedAt: now},
		m.RunStat{RunID: "older-failure", Total: 1, Failed: 1, CreatedAt: now.Add(-2 * time.Hour), UpdatedAt: now},
		m.RunStat{RunID: "unknown-status", CreatedAt: now.Add(-3 * time.Hour), UpdatedAt: now},
	)

	list := func(query string, expectedStatuses ...string) []string {
		t.Helper()
		rec := httptest.NewRecorder()
		handler.handleRuns(rec, httptest.NewRequest(http.MethodGet, "/api/runs?"+query, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("%s status = %d body=%s", query, rec.Code, rec.Body)
		}
		var response struct {
			Runs []struct {
				ID     string `json:"id"`
				Status string `json:"status"`
			} `json:"runs"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
			t.Fatalf("decode response: %v", err)
		}
		ids := []string{}
		for i, run := range response.Runs {
			if i < len(expectedStatuses) && run.Status != expectedStatuses[i] {
				t.Errorf("run %s: status = %q, want %s", run.ID, run.Status, expectedStatuses[i])
			}
			ids = append(ids, run.ID)
		}
		return ids
	}

	if got := list("status=running", "RUNNING", "RUNNING"); strings.Join(got, ",") != "active,abandoned" {
		t.Fatalf("status filter = %v", got)
	}
	since := now.Add(-24 * time.Hour).Format(time.RFC3339)
	if got := list("status=RUNNING&updatedSince="+since, "RUNNING"); strings.Join(got, ",") != "active" {
		t.Fatalf("status+updatedSince filter = %v", got)
	}
	if got := list("excludeStatus=running", "PASSED", "FAILED", ""); strings.Join(got, ",") != "done,older-failure,unknown-status" {
		t.Fatalf("excludeStatus filter = %v", got)
	}
	if got := list("excludeStatus=RUNNING&limit=1"); strings.Join(got, ",") != "done" {
		t.Fatalf("excludeStatus filter with limit = %v", got)
	}
	rec := httptest.NewRecorder()
	handler.handleRuns(rec, httptest.NewRequest(http.MethodGet, "/api/runs?updatedSince=yesterday", nil))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid updatedSince status = %d", rec.Code)
	}
}

func TestPostgresHandleRuns_LogicalRunWithMultipleExecutionsReturnsSingleRow(t *testing.T) {
	handler, db := setupPostgresHandler(t)
	now := time.Date(2026, 4, 18, 11, 30, 0, 0, time.UTC)

	seedRuns(t, db, m.TestRun{ID: "run-1", Name: "Logical Aggregate", Status: "RUNNING", CreatedAt: now, UpdatedAt: now})
	seedRunStats(t, db, m.RunStat{RunID: "run-1", Name: "Logical Aggregate", Total: 2, Running: 2, CreatedAt: now, UpdatedAt: now.Add(time.Second)})
	seedRunExecutions(t, db,
		m.RunExecution{ID: "exec-a", RunID: "run-1", Name: "Logical Aggregate", Status: "RUNNING", CreatedAt: now, UpdatedAt: now},
		m.RunExecution{ID: "exec-b", RunID: "run-1", Name: "Logical Aggregate", Status: "RUNNING", CreatedAt: now.Add(time.Second), UpdatedAt: now.Add(time.Second)},
	)

	req := httptest.NewRequest(http.MethodGet, "/api/runs", nil)
	rec := httptest.NewRecorder()
	handler.handleRuns(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected status 200, got %d", rec.Code)
	}

	var response struct {
		Runs []struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"runs"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if len(response.Runs) != 1 {
		t.Fatalf("expected 1 logical run row, got %d: %s", len(response.Runs), rec.Body.String())
	}
	if response.Runs[0].ID != "run-1" {
		t.Fatalf("run id = %q, want run-1", response.Runs[0].ID)
	}
}

func TestPostgresHandleRunDetail(t *testing.T) {
	handler, db := setupPostgresHandler(t)
	now := time.Date(2026, 4, 18, 12, 0, 0, 0, time.UTC)
	suiteID := "suite-1"
	retryIndex := int32(0)
	stepsPayload := stepPayload(t, []*m.StepDocument{{
		ID:        "step-1",
		Title:     "Step 1",
		Status:    "PASSED",
		CreatedAt: now,
		UpdatedAt: now,
	}})
	seedRuns(t, db, m.TestRun{ID: "run-1", Name: "Release", Status: "PASSED", CreatedAt: now, UpdatedAt: now})
	seedSuites(t, db, m.Suite{ID: suiteID, RunID: "run-1", Name: "Suite", CreatedAt: now, UpdatedAt: now})
	seedTests(t, db, m.Test{ID: "test-1", RunID: "run-1", SuiteID: &suiteID, Name: "Suite Test", Title: "Suite Test", Status: "PASSED", RetryIndex: &retryIndex, CreatedAt: now, UpdatedAt: now})
	seedAttempts(t, db, m.TestAttempt{ID: "test-1:0", RunID: "run-1", TestID: "test-1", AttemptIndex: 0, Status: "PASSED", Steps: stepsPayload, Attachments: []map[string]interface{}{{"name": "trace.txt", "storage": "inline", "content": "dGVzdA==", "content_encoding": "base64"}}, CreatedAt: now, UpdatedAt: now})

	req := httptest.NewRequest(http.MethodGet, "/api/runs/run-1", nil)
	rec := httptest.NewRecorder()
	handler.handleRunDetail(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected status 200, got %d", rec.Code)
	}

	var raw map[string]interface{}
	if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
		t.Fatalf("decode raw response: %v", err)
	}
	suites, ok := raw["suites"].([]interface{})
	if !ok || len(suites) != 1 {
		t.Fatalf("raw suites = %+v, want 1 suite", raw["suites"])
	}
	suiteMap, ok := suites[0].(map[string]interface{})
	if !ok {
		t.Fatalf("raw suite payload = %+v, want object", suites[0])
	}
	tests, ok := suiteMap["tests"].([]interface{})
	if !ok || len(tests) != 1 {
		t.Fatalf("raw suite tests = %+v, want 1 test", suiteMap["tests"])
	}
	testMap, ok := tests[0].(map[string]interface{})
	if !ok {
		t.Fatalf("raw test payload = %+v, want object", tests[0])
	}
	attempts, ok := testMap["attempts"].([]interface{})
	if !ok || len(attempts) != 1 {
		t.Fatalf("raw attempts = %+v, want 1 attempt", testMap["attempts"])
	}
	_, ok = attempts[0].(map[string]interface{})
	if !ok {
		t.Fatalf("raw attempt payload = %+v, want object", attempts[0])
	}

	var response m.TestRun
	if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if response.ID != "run-1" {
		t.Fatalf("run id = %q, want run-1", response.ID)
	}
	if response.Status != "PASSED" {
		t.Fatalf("run status = %q, want PASSED", response.Status)
	}
}

func TestPostgresHandleRunSummary_ExcludesDiagnosticsAndSupportsConditionalRequests(t *testing.T) {
	handler, db := setupPostgresHandler(t)
	now := time.Date(2026, 4, 18, 12, 0, 0, 0, time.UTC)
	suiteID := "suite-summary"
	seedRuns(t, db, m.TestRun{ID: "run-summary", Name: "Release", Status: "RUNNING", CreatedAt: now, UpdatedAt: now})
	seedSuites(t, db, m.Suite{ID: suiteID, RunID: "run-summary", Name: "Suite", Type: "FILE", CreatedAt: now, UpdatedAt: now})
	seedTests(t, db, m.Test{
		ID: "test-summary", RunID: "run-summary", SuiteID: &suiteID, Title: "Test", Status: "FAILED",
		Tags: []string{"smoke"}, CreatedAt: now, UpdatedAt: now,
	})
	seedAttempts(t, db, m.TestAttempt{
		ID: "attempt-summary", RunID: "run-summary", TestID: "test-summary", AttemptIndex: 0, Status: "FAILED",
		Steps:       stepPayload(t, []*m.StepDocument{{ID: "step-1", Title: "detail"}}),
		Attachments: []map[string]interface{}{{"name": "trace.txt", "content": "sensitive inline content"}},
		StdOut:      []*m.OutputDocument{{Message: "large stdout"}},
		StackTrace:  "large stack trace",
		CreatedAt:   now, UpdatedAt: now,
	})

	req := httptest.NewRequest(http.MethodGet, "/api/runs/run-summary/summary", nil)
	rec := httptest.NewRecorder()
	handler.handleRunSummary(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("summary status = %d, want 200: %s", rec.Code, rec.Body.String())
	}
	var response m.TestRun
	if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
		t.Fatalf("decode summary response: %v", err)
	}
	if !response.UpdatedAt.Equal(now) {
		t.Fatalf("summary updatedAt = %s, want %s", response.UpdatedAt, now)
	}
	etag := rec.Header().Get("ETag")
	if etag == "" {
		t.Fatal("summary response omitted ETag")
	}
	for _, diagnostic := range []string{"sensitive inline content", "large stdout", "large stack trace", `"steps"`, `"attachments"`, `"stdout"`} {
		if strings.Contains(rec.Body.String(), diagnostic) {
			t.Fatalf("summary response contains diagnostic %q: %s", diagnostic, rec.Body.String())
		}
	}
	for _, summaryField := range []string{`"title":"Test"`, `"tags":["smoke"]`, `"attemptIndex":0`, `"status":"FAILED"`} {
		if !strings.Contains(rec.Body.String(), summaryField) {
			t.Fatalf("summary response omitted %s: %s", summaryField, rec.Body.String())
		}
	}

	conditionalReq := httptest.NewRequest(http.MethodGet, "/api/runs/run-summary/summary", nil)
	conditionalReq.Header.Set("If-None-Match", etag)
	conditionalRec := httptest.NewRecorder()
	handler.handleRunSummary(conditionalRec, conditionalReq)
	if conditionalRec.Code != http.StatusNotModified || conditionalRec.Body.Len() != 0 {
		t.Fatalf("conditional summary status/body = %d/%q, want 304/empty", conditionalRec.Code, conditionalRec.Body.String())
	}

	if err := db.Model(&m.Test{}).Where("run_id = ? AND id = ?", "run-summary", "test-summary").
		Update("updated_at", now.Add(time.Second)).Error; err != nil {
		t.Fatalf("update test version: %v", err)
	}
	updatedReq := httptest.NewRequest(http.MethodGet, "/api/runs/run-summary/summary", nil)
	updatedReq.Header.Set("If-None-Match", etag)
	updatedRec := httptest.NewRecorder()
	handler.handleRunSummary(updatedRec, updatedReq)
	if updatedRec.Code != http.StatusOK || updatedRec.Header().Get("ETag") == etag {
		t.Fatalf("changed summary status/etag = %d/%q, want 200 with a new ETag", updatedRec.Code, updatedRec.Header().Get("ETag"))
	}

	if err := db.Create(&m.RunMarker{RunID: "run-summary", Key: "team", Value: "qa"}).Error; err != nil {
		t.Fatalf("add run marker: %v", err)
	}
	markerReq := httptest.NewRequest(http.MethodGet, "/api/runs/run-summary/summary", nil)
	markerReq.Header.Set("If-None-Match", updatedRec.Header().Get("ETag"))
	markerRec := httptest.NewRecorder()
	handler.handleRunSummary(markerRec, markerReq)
	if markerRec.Code != http.StatusOK {
		t.Fatalf("marker update did not invalidate summary ETag: status=%d", markerRec.Code)
	}
}

func TestPostgresHandleRunDetail_RecomputesInflatedTotalTestsFromAttachedTests(t *testing.T) {
	handler, db := setupPostgresHandler(t)
	now := time.Date(2026, 4, 18, 12, 30, 0, 0, time.UTC)
	suiteID := "suite-1"
	seedRuns(t, db, m.TestRun{ID: "run-1", Name: "Release", Status: "FAILED", CreatedAt: now, UpdatedAt: now})
	seedSuites(t, db, m.Suite{ID: suiteID, RunID: "run-1", Name: "Suite", CreatedAt: now, UpdatedAt: now})
	seedTests(t, db,
		m.Test{ID: "test-1", RunID: "run-1", SuiteID: &suiteID, Name: "Suite Test 1", Title: "Suite Test 1", Status: "PASSED", CreatedAt: now, UpdatedAt: now},
		m.Test{ID: "test-2", RunID: "run-1", SuiteID: &suiteID, Name: "Suite Test 2", Title: "Suite Test 2", Status: "FAILED", CreatedAt: now.Add(time.Second), UpdatedAt: now.Add(time.Second)},
	)

	req := httptest.NewRequest(http.MethodGet, "/api/runs/run-1", nil)
	rec := httptest.NewRecorder()
	handler.handleRunDetail(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected status 200, got %d", rec.Code)
	}

	var response m.TestRun
	if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
		t.Fatalf("decode response: %v", err)
	}
}

func TestPostgresHandleRuns_DerivesStatisticsFromAttemptStatusWhenTestWasResetToNotRun(t *testing.T) {
	handler, db := setupPostgresHandler(t)
	now := time.Date(2026, 4, 29, 3, 35, 1, 0, time.UTC)
	suiteID := "suite-1"
	seedRuns(t, db, m.TestRun{ID: "run-1", Name: "Logical Aggregate", Status: "PASSED", CreatedAt: now, UpdatedAt: now})
	seedRunStats(t, db, m.RunStat{RunID: "run-1", Name: "Logical Aggregate", Total: 1, Passed: 1, Unknown: 0, CreatedAt: now, UpdatedAt: now})
	seedSuites(t, db, m.Suite{ID: suiteID, RunID: "run-1", Name: "Suite", CreatedAt: now, UpdatedAt: now})
	seedTests(t, db, m.Test{ID: "test-1", RunID: "run-1", SuiteID: &suiteID, Name: "Suite Test", Title: "Suite Test", Status: "NOT_RUN", CreatedAt: now, UpdatedAt: now})
	seedAttempts(t, db, m.TestAttempt{ID: "test-1:execution:exec-a:attempt:0", RunID: "run-1", ExecutionID: "exec-a", TestID: "test-1", AttemptIndex: 0, Status: "PASSED", CreatedAt: now, UpdatedAt: now})

	req := httptest.NewRequest(http.MethodGet, "/api/runs", nil)
	rec := httptest.NewRecorder()
	handler.handleRuns(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected status 200, got %d", rec.Code)
	}

	var response struct {
		Runs []struct {
			Status     string                 `json:"status"`
			Statistics map[string]interface{} `json:"statistics"`
		} `json:"runs"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if len(response.Runs) != 1 {
		t.Fatalf("expected 1 run, got %d", len(response.Runs))
	}
	if got := int(response.Runs[0].Statistics["passed"].(float64)); got != 1 {
		t.Fatalf("passed count = %d, want 1", got)
	}
	if got := int(response.Runs[0].Statistics["unknown"].(float64)); got != 0 {
		t.Fatalf("unknown count = %d, want 0", got)
	}
}

func TestPostgresHandleTestDetailLoadsOnlyRequestedTest(t *testing.T) {
	handler, db := setupPostgresHandler(t)
	now := time.Date(2026, 4, 18, 12, 45, 0, 0, time.UTC)
	seedRuns(t, db, m.TestRun{ID: "run-1", Name: "Release", Status: "PASSED", CreatedAt: now, UpdatedAt: now})
	suiteID := "suite-1"
	retryIndex := int32(1)
	seedSuites(t, db, m.Suite{ID: suiteID, RunID: "run-1", Name: "Suite", CreatedAt: now, UpdatedAt: now})
	seedTests(t, db,
		m.Test{ID: "test-requested", RunID: "run-1", SuiteID: &suiteID, Title: "Requested", Status: "NOT_RUN", RetryIndex: &retryIndex, CreatedAt: now, UpdatedAt: now},
		m.Test{ID: "test-other", RunID: "run-1", SuiteID: &suiteID, Title: "Other", Status: "PASSED", CreatedAt: now, UpdatedAt: now},
	)
	seedAttempts(t, db,
		m.TestAttempt{
			ID: "attempt-requested-0", RunID: "run-1", ExecutionID: "exec-1", TestID: "test-requested",
			AttemptIndex: 0, Status: "FAILED", ErrorMessage: "first attempt failed", CreatedAt: now, UpdatedAt: now,
			Steps: stepPayload(t, []*m.StepDocument{{ID: "failed-step", Title: "Failed step"}}), StepsCount: 1,
		},
		m.TestAttempt{
			ID: "attempt-requested-1", RunID: "run-1", ExecutionID: "exec-1", TestID: "test-requested",
			AttemptIndex: 1, Status: "PASSED", CreatedAt: now.Add(time.Second), UpdatedAt: now.Add(time.Second),
			Steps: stepPayload(t, []*m.StepDocument{{
				ID: "step-requested", Title: "Requested step",
				Steps: []*m.StepDocument{{ID: "nested-step", ParentStepID: "step-requested", Title: "Nested step"}},
			}}), StepsCount: 1,
			Attachments: []map[string]interface{}{{"name": "trace.txt", "storage": "inline", "content": "dGVzdA=="}},
		},
		m.TestAttempt{
			ID: "attempt-other", RunID: "run-1", TestID: "test-other", AttemptIndex: 0, Status: "PASSED",
			Steps: stepPayload(t, []*m.StepDocument{{ID: "step-other", Title: "Unrequested step"}}),
		},
	)

	run, err := handler.repo.GetRun(context.Background(), "run-1", true)
	if err != nil {
		t.Fatalf("load original run detail: %v", err)
	}
	expectedJSON, err := json.Marshal(map[string]interface{}{
		"runId": "run-1",
		"tests": findTestsInRun(run, "test-requested"),
	})
	if err != nil {
		t.Fatalf("encode original test detail: %v", err)
	}

	router := chi.NewRouter()
	handler.RegisterRoutes(router)
	req := httptest.NewRequest(http.MethodGet, "/api/runs/run-1/tests/test-requested", nil)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected status 200, got %d with body %s", rec.Code, rec.Body.String())
	}

	var response struct {
		RunID string   `json:"runId"`
		Tests []m.Test `json:"tests"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if response.RunID != "run-1" || len(response.Tests) != 1 || response.Tests[0].ID != "test-requested" {
		t.Fatalf("unexpected test detail response: %+v", response)
	}
	if response.Tests[0].Status != "FLAKY" || len(response.Tests[0].Attempts) != 2 || response.Tests[0].Attempts[1].Steps == nil {
		t.Fatalf("requested attempt steps missing: %+v", response.Tests[0].Attempts)
	}
	var steps []*m.StepDocument
	if err := json.Unmarshal(*response.Tests[0].Attempts[1].Steps, &steps); err != nil {
		t.Fatalf("decode requested steps: %v", err)
	}
	if len(steps) != 1 || len(steps[0].Steps) != 1 || steps[0].Steps[0].ID != "nested-step" {
		t.Fatalf("nested step tree changed: %+v", steps)
	}
	if strings.Contains(rec.Body.String(), "test-other") || strings.Contains(rec.Body.String(), "Unrequested step") {
		t.Fatalf("response contains another test's data: %s", rec.Body.String())
	}
	var expected, actual interface{}
	if err := json.Unmarshal(expectedJSON, &expected); err != nil {
		t.Fatalf("decode original response: %v", err)
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &actual); err != nil {
		t.Fatalf("decode new response: %v", err)
	}
	if !reflect.DeepEqual(actual, expected) {
		t.Fatalf("test detail changed:\n got: %s\nwant: %s", rec.Body.Bytes(), expectedJSON)
	}
}

func TestPostgresHandleRunDetail_DerivesNestedTestStatusFromAttemptStatusWhenTestWasResetToNotRun(t *testing.T) {
	handler, db := setupPostgresHandler(t)
	now := time.Date(2026, 4, 29, 3, 35, 1, 0, time.UTC)
	suiteID := "suite-1"
	seedRuns(t, db, m.TestRun{ID: "run-1", Name: "Logical Aggregate", Status: "PASSED", CreatedAt: now, UpdatedAt: now})
	seedSuites(t, db, m.Suite{ID: suiteID, RunID: "run-1", Name: "Suite", CreatedAt: now, UpdatedAt: now})
	seedTests(t, db, m.Test{ID: "test-1", RunID: "run-1", SuiteID: &suiteID, Name: "Suite Test", Title: "Suite Test", Status: "NOT_RUN", CreatedAt: now, UpdatedAt: now})
	seedAttempts(t, db, m.TestAttempt{ID: "test-1:execution:exec-a:attempt:0", RunID: "run-1", ExecutionID: "exec-a", TestID: "test-1", AttemptIndex: 0, Status: "PASSED", CreatedAt: now, UpdatedAt: now})

	req := httptest.NewRequest(http.MethodGet, "/api/runs/run-1", nil)
	rec := httptest.NewRecorder()
	handler.handleRunDetail(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected status 200, got %d", rec.Code)
	}

	var response m.TestRun
	if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if len(response.Suites) != 1 || len(response.Suites[0].Tests) != 1 {
		t.Fatalf("unexpected suites payload: %+v", response.Suites)
	}
	if response.Suites[0].Tests[0].Status != "PASSED" {
		t.Fatalf("nested test status = %q, want PASSED", response.Suites[0].Tests[0].Status)
	}
}

func TestPostgresHandleRuns_UsesLatestExecutionStatusForRepeatedLogicalTest(t *testing.T) {
	handler, db := setupPostgresHandler(t)
	firstStart := time.Date(2026, 4, 29, 4, 30, 0, 0, time.UTC)
	firstEnd := firstStart.Add(2 * time.Second)
	secondStart := firstStart.Add(10 * time.Second)
	secondEnd := secondStart.Add(2 * time.Second)
	suiteID := "suite-1"

	seedRuns(t, db, m.TestRun{ID: "run-1", Name: "Logical Aggregate", Status: "FAILED", CreatedAt: firstStart, UpdatedAt: secondEnd})
	seedRunStats(t, db, m.RunStat{RunID: "run-1", Name: "Logical Aggregate", Total: 1, Failed: 1, CreatedAt: firstStart, UpdatedAt: secondEnd})
	seedSuites(t, db, m.Suite{ID: suiteID, RunID: "run-1", Name: "Suite", CreatedAt: firstStart, UpdatedAt: secondEnd})
	seedTests(t, db, m.Test{ID: "test-1", RunID: "run-1", SuiteID: &suiteID, Name: "Suite Test", Title: "Suite Test", Status: "PASSED", CreatedAt: firstStart, UpdatedAt: secondEnd})
	seedAttempts(t, db,
		m.TestAttempt{ID: "test-1:execution:exec-a:attempt:0", RunID: "run-1", ExecutionID: "exec-a", TestID: "test-1", AttemptIndex: 0, Status: "PASSED", StartTime: &firstStart, EndTime: &firstEnd, CreatedAt: firstStart, UpdatedAt: firstEnd},
		m.TestAttempt{ID: "test-1:execution:exec-b:attempt:0", RunID: "run-1", ExecutionID: "exec-b", TestID: "test-1", AttemptIndex: 0, Status: "FAILED", StartTime: &secondStart, EndTime: &secondEnd, CreatedAt: secondStart, UpdatedAt: secondEnd},
	)

	req := httptest.NewRequest(http.MethodGet, "/api/runs", nil)
	rec := httptest.NewRecorder()
	handler.handleRuns(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected status 200, got %d", rec.Code)
	}

	var response struct {
		Runs []struct {
			Statistics map[string]interface{} `json:"statistics"`
		} `json:"runs"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if len(response.Runs) != 1 {
		t.Fatalf("expected 1 run, got %d", len(response.Runs))
	}
	if got := int(response.Runs[0].Statistics["failed"].(float64)); got != 1 {
		t.Fatalf("failed count = %d, want 1", got)
	}
	if got := int(response.Runs[0].Statistics["passed"].(float64)); got != 0 {
		t.Fatalf("passed count = %d, want 0", got)
	}
}

func TestPostgresLoadLiveRunningTestDetails_UsesLiveRunningDetailRepo(t *testing.T) {
	handler := NewPostgresHandler(nil, nil)
	now := time.Date(2026, 4, 19, 15, 0, 0, 0, time.UTC)

	retryIndex := int32(0)
	stepStart := now.Add(5 * time.Second)
	stepDuration := int64(3 * time.Second)
	stepsPayload := stepPayload(t, []*m.StepDocument{{
		ID:        "step-1",
		Title:     "Live step",
		Status:    "RUNNING",
		StartTime: &stepStart,
		Duration:  &stepDuration,
	}})

	handler.liveRunRepo = fakeLiveRunRepo{doc: &m.TestRun{
		ID: "run-1",
		Tests: []*m.Test{{
			ID:         "test-1",
			Status:     "RUNNING",
			RetryIndex: &retryIndex,
			Attempts: []m.TestAttempt{{
				ID:           "test-1:0",
				AttemptIndex: 0,
				Status:       "RUNNING",
				StartTime:    &stepStart,
				Duration:     &stepDuration,
				Steps:        stepsPayload,
			}},
		}},
	}}

	baseTests := []*m.Test{{
		ID:         "test-1",
		Status:     "RUNNING",
		RetryIndex: &retryIndex,
	}}

	liveTests, err := handler.loadLiveRunningTestDetails(context.Background(), "run-1", baseTests)
	if err != nil {
		t.Fatalf("loadLiveRunningTestDetails: %v", err)
	}
	if len(liveTests) != 1 {
		t.Fatalf("expected 1 live test, got %d", len(liveTests))
	}
	if len(liveTests[0].Attempts) != 1 {
		t.Fatalf("expected 1 live attempt, got %+v", liveTests[0].Attempts)
	}
	if liveTests[0].Attempts[0].Status != "RUNNING" {
		t.Fatalf("attempt status = %q, want RUNNING", liveTests[0].Attempts[0].Status)
	}

	var steps []*m.StepDocument
	if liveTests[0].Attempts[0].Steps == nil {
		t.Fatal("expected live attempt steps payload")
	}
	if err := json.Unmarshal(*liveTests[0].Attempts[0].Steps, &steps); err != nil {
		t.Fatalf("decode live attempt steps: %v", err)
	}
	if len(steps) != 1 || steps[0].Title != "Live step" {
		t.Fatalf("expected live step details, got %+v", steps)
	}
}

func TestPostgresHandleDeleteRuns(t *testing.T) {
	handler, db := setupPostgresHandler(t)
	now := time.Date(2026, 4, 19, 14, 0, 0, 0, time.UTC)
	suiteID := "run-1:suite:root"
	testID := "run-1:test:test-1"
	attemptID := testID + ":0"

	seedRuns(t, db,
		m.TestRun{ID: "run-1", Name: "Delete Me", CreatedAt: now, UpdatedAt: now},
		m.TestRun{ID: "run-keep", Name: "Keep Me", CreatedAt: now, UpdatedAt: now},
	)
	seedSuites(t, db, m.Suite{ID: suiteID, RunID: "run-1", ExternalSuiteID: "root", Name: "Suite", CreatedAt: now, UpdatedAt: now})
	seedTests(t, db, m.Test{ID: testID, RunID: "run-1", ExternalTestID: "test-1", SuiteID: &suiteID, Name: "Suite Test", Title: "Suite Test", CreatedAt: now, UpdatedAt: now})
	seedAttempts(t, db, m.TestAttempt{ID: attemptID, RunID: "run-1", TestID: testID, AttemptIndex: 0, Status: "PASSED", CreatedAt: now, UpdatedAt: now})
	seedAttachments(t, db, m.Attachment{ID: "attachment-1", RunID: "run-1", TestID: testID, TestAttemptID: attemptID, Name: "trace.zip", CreatedAt: now})

	body := bytes.NewBufferString(`{"runIds":["run-1"]}`)
	req := httptest.NewRequest(http.MethodDelete, "/api/runs/delete", body)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()

	handler.handleDeleteRuns(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected status 200, got %d with body %s", rec.Code, rec.Body.String())
	}

	var response struct {
		Deleted   int64 `json:"deleted"`
		Requested int   `json:"requested"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if response.Deleted != 1 || response.Requested != 1 {
		t.Fatalf("unexpected delete response: %+v", response)
	}

	assertRecordCount(t, db, &m.TestRun{}, "id", "run-1", 0)
	assertRecordCount(t, db, &m.Suite{}, "run_id", "run-1", 0)
	assertRecordCount(t, db, &m.Test{}, "run_id", "run-1", 0)
	assertRecordCount(t, db, &m.TestAttempt{}, "run_id", "run-1", 0)
	assertRecordCount(t, db, &m.Attachment{}, "run_id", "run-1", 0)
	assertRecordCount(t, db, &m.TestRun{}, "id", "run-keep", 1)
}

func setupPostgresHandler(t *testing.T) (*PostgresHandler, *gorm.DB) {
	t.Helper()
	dsn := fmt.Sprintf("file:%s?mode=memory&cache=shared", t.Name())
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{})
	if err != nil {
		t.Fatalf("open sqlite db: %v", err)
	}
	if err := db.AutoMigrate(modelsForPostgresHandlerTests()...); err != nil {
		t.Fatalf("auto migrate: %v", err)
	}
	repo := pgRepo.NewPostgresRepository(db, nil)
	return NewPostgresHandler(repo, nil), db
}

func modelsForPostgresHandlerTests() []interface{} {
	return []interface{}{
		&m.TestRun{},
		&m.RunMarker{},
		&m.RunExecution{},
		&m.Suite{},
		&m.Test{},
		&m.TestAttempt{},
		&m.Attachment{},
		&m.RunStat{},
		&m.SavedFilter{},
		&m.Project{},
		&m.Metric{},
		&m.MetricThresholdVersion{},
		&m.MetricResult{},
	}
}

func seedRuns(t *testing.T, db *gorm.DB, runs ...m.TestRun) {
	t.Helper()
	if err := db.WithContext(context.Background()).Create(&runs).Error; err != nil {
		t.Fatalf("seed runs: %v", err)
	}
}

func seedRunStats(t *testing.T, db *gorm.DB, stats ...m.RunStat) {
	t.Helper()
	if err := db.WithContext(context.Background()).Create(&stats).Error; err != nil {
		t.Fatalf("seed run stats: %v", err)
	}
}

func seedRunExecutions(t *testing.T, db *gorm.DB, executions ...m.RunExecution) {
	t.Helper()
	if err := db.WithContext(context.Background()).Create(&executions).Error; err != nil {
		t.Fatalf("seed run executions: %v", err)
	}
}

func seedSuites(t *testing.T, db *gorm.DB, suites ...m.Suite) {
	t.Helper()
	if err := db.WithContext(context.Background()).Create(&suites).Error; err != nil {
		t.Fatalf("seed suites: %v", err)
	}
}

func seedTests(t *testing.T, db *gorm.DB, tests ...m.Test) {
	t.Helper()
	if err := db.WithContext(context.Background()).Create(&tests).Error; err != nil {
		t.Fatalf("seed tests: %v", err)
	}
}

func seedAttempts(t *testing.T, db *gorm.DB, attempts ...m.TestAttempt) {
	t.Helper()
	if err := db.WithContext(context.Background()).Create(&attempts).Error; err != nil {
		t.Fatalf("seed attempts: %v", err)
	}
}

func seedAttachments(t *testing.T, db *gorm.DB, attachments ...m.Attachment) {
	t.Helper()
	if err := db.WithContext(context.Background()).Create(&attachments).Error; err != nil {
		t.Fatalf("seed attachments: %v", err)
	}
}

func assertRecordCount(t *testing.T, db *gorm.DB, model interface{}, column, value string, want int64) {
	t.Helper()
	var count int64
	if err := db.WithContext(context.Background()).Model(model).Where(column+" = ?", value).Count(&count).Error; err != nil {
		t.Fatalf("count %T for %s=%s: %v", model, column, value, err)
	}
	if count != want {
		t.Fatalf("count %T for %s=%s = %d, want %d", model, column, value, count, want)
	}
}

type fakeLiveRunRepo struct {
	doc *m.TestRun
	err error
}

func (f fakeLiveRunRepo) GetTestRun(_ context.Context, _ string) (*m.TestRun, error) {
	return f.doc, f.err
}

func stepPayload(t *testing.T, steps []*m.StepDocument) *m.Step {
	t.Helper()
	raw, err := json.Marshal(steps)
	if err != nil {
		t.Fatalf("marshal steps: %v", err)
	}
	payload := m.Step(raw)
	return &payload
}

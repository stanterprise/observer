package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	m "github.com/stanterprise/observer/internal/models"
	"github.com/stanterprise/observer/internal/search"
	"github.com/stanterprise/observer/internal/searchhttp"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func TestSearchHandlerStructuredAndOQLRequestsShareEngine(t *testing.T) {
	db := setupSearchDB(t)
	startedAt := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	if err := db.Create(&[]m.TestRun{
		{ID: "match", Name: "Nightly Listing", Status: "RUNNING", StartTime: &startedAt},
		{ID: "other", Name: "Weekly Listing", StartTime: &startedAt},
	}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&m.RunStat{
		RunID: "match", Total: 3, Passed: 1, Failed: 1, Flaky: 1, Duration: 2500,
	}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&m.RunMarker{RunID: "match", Key: "trigger", Value: "nightly"}).Error; err != nil {
		t.Fatal(err)
	}

	router := chi.NewRouter()
	NewSearchHandler(search.NewEngine(db), nil).RegisterRoutes(router)
	structured := `{"query":{"version":1,"scope":"runs","predicate":{"kind":"comparison","field":"marker.trigger","operator":"eq","value":"nightly"}},"page":{"limit":1}}`
	structuredResponse := serveSearchRequest(router, http.MethodPost, "/api/search", structured)
	if structuredResponse.Code != http.StatusOK {
		t.Fatalf("structured status = %d, body=%s", structuredResponse.Code, structuredResponse.Body)
	}
	var result search.Response
	if err := json.Unmarshal(structuredResponse.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if len(result.Runs) != 1 || result.Runs[0].ID != "match" || len(result.Runs[0].Markers) != 1 {
		t.Fatalf("structured response = %#v", result)
	}
	if result.Runs[0].Status != "RUNNING" || result.Runs[0].Statistics == nil ||
		result.Runs[0].Statistics.Total != 3 || result.Runs[0].Statistics.Duration != 2500 {
		t.Fatalf("structured run status/statistics = %#v", result.Runs[0])
	}

	oqlResponse := serveSearchRequest(router, http.MethodPost, "/api/search", `{"oql":"SELECT runs WHERE marker.trigger = 'nightly'","page":{"limit":1}}`)
	if oqlResponse.Code != http.StatusOK {
		t.Fatalf("OQL status = %d, body=%s", oqlResponse.Code, oqlResponse.Body)
	}
	var oqlResult search.Response
	if err := json.Unmarshal(oqlResponse.Body.Bytes(), &oqlResult); err != nil {
		t.Fatal(err)
	}
	if len(oqlResult.Runs) != 1 || oqlResult.Runs[0].ID != result.Runs[0].ID {
		t.Fatalf("OQL response = %#v, structured response = %#v", oqlResult, result)
	}

	relativeResponse := serveSearchRequest(router, http.MethodPost, "/api/search", `{"oql":"SELECT runs WHERE started_at >= NOW() ORDER BY started_at ASC LIMIT 1"}`)
	if relativeResponse.Code != http.StatusOK {
		t.Fatalf("relative OQL status = %d, body=%s", relativeResponse.Code, relativeResponse.Body)
	}
	var relativeResult search.Response
	if err := json.Unmarshal(relativeResponse.Body.Bytes(), &relativeResult); err != nil {
		t.Fatal(err)
	}
	if relativeResult.AsOf == "" || relativeResult.Pagination.HasMore {
		t.Fatalf("relative OQL response = %#v", relativeResult)
	}

	completionResponse := serveSearchRequest(router, http.MethodPost, "/api/search/complete", `{"scope":"runs","oql":"SELECT runs WHERE marker.trigger = 'n","cursor":37}`)
	if completionResponse.Code != http.StatusOK {
		t.Fatalf("completion status = %d, body=%s", completionResponse.Code, completionResponse.Body)
	}
	var completion search.CompletionResponse
	if err := json.Unmarshal(completionResponse.Body.Bytes(), &completion); err != nil {
		t.Fatal(err)
	}
	if completion.From != 35 || len(completion.Items) != 1 || completion.Items[0].Apply != "'nightly' " || len(completion.Diagnostics) != 1 {
		t.Fatalf("completion response = %#v", completion)
	}
	invalidCursor := serveSearchRequest(router, http.MethodPost, "/api/search/complete", `{"oql":"id","cursor":3}`)
	if invalidCursor.Code != http.StatusBadRequest {
		t.Fatalf("invalid cursor status = %d, body=%s", invalidCursor.Code, invalidCursor.Body)
	}
}

func TestSearchHandlerReturnsStructuredDiagnosticsAndCapability(t *testing.T) {
	db := setupSearchDB(t)
	router := chi.NewRouter()
	NewSearchHandler(search.NewEngine(db), nil).RegisterRoutes(router)

	invalid := serveSearchRequest(router, http.MethodPost, "/api/search", `{"query":{"version":1,"scope":"runs","predicate":{"kind":"comparison","field":"runs.metadata","operator":"eq","value":"x"}}}`)
	if invalid.Code != http.StatusBadRequest {
		t.Fatalf("invalid query status = %d, want 400; body=%s", invalid.Code, invalid.Body)
	}
	var body searchhttp.ErrorResponse
	if err := json.Unmarshal(invalid.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if len(body.Diagnostics) != 1 || body.Diagnostics[0].Code != "unknown_field" {
		t.Fatalf("diagnostics = %#v, want unknown_field", body.Diagnostics)
	}

	capability := serveSearchRequest(router, http.MethodGet, "/api/search/scopes/runs", "")
	var description search.ScopeDescription
	if err := json.Unmarshal(capability.Body.Bytes(), &description); err != nil {
		t.Fatal(err)
	}
	if capability.Code != http.StatusOK || len(description.Fields) != 5 || description.Fields[4].Name != "marker.<key>" {
		t.Fatalf("capability status/body = %d, %s", capability.Code, capability.Body)
	}
	unknownScope := serveSearchRequest(router, http.MethodGet, "/api/search/scopes/steps", "")
	if unknownScope.Code != http.StatusNotFound {
		t.Fatalf("unknown scope status = %d, want 404", unknownScope.Code)
	}
}

func TestSearchHandlerRejectsAmbiguousAndOversizedRequests(t *testing.T) {
	db := setupSearchDB(t)
	router := chi.NewRouter()
	NewSearchHandler(search.NewEngine(db), nil).RegisterRoutes(router)

	ambiguous := serveSearchRequest(router, http.MethodPost, "/api/search", `{"query":{"version":1,"scope":"runs"},"scope":"runs","oql":""}`)
	if ambiguous.Code != http.StatusBadRequest {
		t.Fatalf("ambiguous request status = %d, want 400", ambiguous.Code)
	}
	conflictingSort := serveSearchRequest(router, http.MethodPost, "/api/search", `{"oql":"SELECT runs ORDER BY id","sort":[{"field":"startedAt","direction":"desc"}]}`)
	if conflictingSort.Code != http.StatusBadRequest {
		t.Fatalf("conflicting sort status = %d, want 400", conflictingSort.Code)
	}
	invalidAnchor := serveSearchRequest(router, http.MethodPost, "/api/search", `{"oql":"SELECT runs WHERE started_at >= NOW()","asOf":"yesterday"}`)
	if invalidAnchor.Code != http.StatusBadRequest {
		t.Fatalf("invalid asOf status = %d, want 400", invalidAnchor.Code)
	}
	oversized := serveSearchRequest(router, http.MethodPost, "/api/search", strings.Repeat(" ", searchhttp.MaximumRequestBytes+1))
	if oversized.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized request status = %d, want 413", oversized.Code)
	}

	trailing := serveSearchRequest(router, http.MethodPost, "/api/search", `{"query":{"version":1,"scope":"runs"}} {}`)
	if trailing.Code != http.StatusBadRequest {
		t.Fatalf("trailing JSON status = %d, want 400", trailing.Code)
	}
}

func serveSearchRequest(router http.Handler, method, path, body string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(method, path, bytes.NewBufferString(body))
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, request)
	return recorder
}

func setupSearchDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open("file:"+t.Name()+"?mode=memory&cache=shared"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := sqlDB.Close(); err != nil {
			t.Error(err)
		}
	})
	if err := db.AutoMigrate(&m.TestRun{}, &m.RunMarker{}, &m.RunStat{}); err != nil {
		t.Fatal(err)
	}
	return db
}

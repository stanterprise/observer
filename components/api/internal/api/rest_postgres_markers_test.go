package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/stanterprise/observer/internal/markers"
	m "github.com/stanterprise/observer/internal/models"
	pg "github.com/stanterprise/observer/internal/repository/postgres"
)

func TestPostgresMarkerMutations(t *testing.T) {
	handler, db := setupPostgresHandler(t)
	seedRuns(t, db, m.TestRun{ID: "run-api"})
	seedRunStats(t, db, m.RunStat{RunID: "run-api", Name: "API"})
	router := chi.NewRouter()
	handler.RegisterRoutes(router)
	request := func(method, path, body string) *httptest.ResponseRecorder {
		t.Helper()
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(method, path, strings.NewReader(body)))
		return rec
	}
	body := `{"runIds":["run-api","run-api","missing-api"],"marker":{"key":" product ","value":" listings "}}`
	for i := 0; i < 2; i++ {
		rec := request(http.MethodPost, "/api/runs/markers", body)
		var result pg.MarkerMutationResult
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &result) != nil {
			t.Fatalf("mutation: %d %s", rec.Code, rec.Body.String())
		}
		if result.Modified != int64(1-i) || len(result.MissingRunIDs) != 1 || len(result.Runs) != 1 || result.Runs[0].Markers[0] != (markers.Marker{Key: "product", Value: "listings"}) {
			t.Fatalf("result: %+v", result)
		}
	}
	for _, path := range []string{"/api/runs", "/api/runs/run-api", "/api/markers", "/api/markers/stats?key=product&value=listings", "/api/markers/stats?key=product"} {
		rec := request(http.MethodGet, path, "")
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"product"`) && !strings.Contains(rec.Body.String(), `"run-api"`) {
			t.Fatalf("read %s: %d %s", path, rec.Code, rec.Body.String())
		}
	}
	for _, invalid := range []string{
		`{"runIds":["run-api"],"marker":null}`,
		`{"runIds":["run-api"],"marker":{"key":" ","value":""}}`,
		`{"runIds":["run-api"],"marker":{"key":"build","value":123}}`,
		`{"runIds":["run-api"],"marker":{"key":"build","value":null}}`,
		`{"runIds":[],"marker":{"key":"build","value":""}}`,
		`{"runIds":[""],"marker":{"key":"build","value":""}}`,
		`{"runIds":["run-api"],"marker":{"key":"build","value":""}} {}`,
	} {
		if rec := request(http.MethodPost, "/api/runs/markers", invalid); rec.Code != http.StatusBadRequest {
			t.Fatalf("invalid body returned %d: %s", rec.Code, rec.Body.String())
		}
	}
	remove := `{"runIds":["run-api"],"marker":{"key":"product","value":"listings"}}`
	for i := 0; i < 2; i++ {
		rec := request(http.MethodDelete, "/api/runs/markers", remove)
		var result pg.MarkerMutationResult
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &result) != nil || result.Modified != int64(1-i) || len(result.Runs[0].Markers) != 0 {
			t.Fatalf("remove: %d %s", rec.Code, rec.Body.String())
		}
	}
	rec := request(http.MethodGet, "/api/runs/run-api", "")
	if !strings.Contains(rec.Body.String(), `"markers":[]`) {
		t.Fatalf("missing empty collection: %s", rec.Body.String())
	}
	rec = request(http.MethodPost, "/api/runs/markers", `{"runIds":["missing-only"],"marker":{"key":"nightly","value":""}}`)
	var missing pg.MarkerMutationResult
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &missing) != nil || missing.Modified != 0 || len(missing.Runs) != 0 || len(missing.MissingRunIDs) != 1 {
		t.Fatalf("all-missing request: %d %s", rec.Code, rec.Body.String())
	}
	for _, path := range []string{"/api/markers/stats?key=", "/api/markers/stats?key=%20", "/api/runs?markerValue=x", "/api/tests?markerValue=x"} {
		if rec := request(http.MethodGet, path, ""); rec.Code != http.StatusBadRequest {
			t.Fatalf("invalid query %s: %d %s", path, rec.Code, rec.Body.String())
		}
	}
}

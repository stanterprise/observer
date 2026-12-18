package api

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/go-chi/chi/v5"
	m "github.com/stanterprise/observer/internal/models"
	pgRepo "github.com/stanterprise/observer/internal/repository/postgres"
	"github.com/stanterprise/observer/internal/searchhttp"
)

func TestFilterHandlerCRUD(t *testing.T) {
	_, db := setupPostgresHandler(t)
	router := chi.NewRouter()
	NewFilterHandler(pgRepo.NewPostgresRepository(db, nil), nil).RegisterRoutes(router)

	created := serveSearchRequest(router, http.MethodPost, "/api/filters", `{"name":"  Nightly prod  ","oql":"SELECT runs WHERE marker = 'nightly' AND started_at >= NOW() - INTERVAL '7 days'"}`)
	if created.Code != http.StatusCreated {
		t.Fatalf("create status = %d, body=%s", created.Code, created.Body)
	}
	var filter m.SavedFilter
	if err := json.Unmarshal(created.Body.Bytes(), &filter); err != nil {
		t.Fatal(err)
	}
	if filter.ID == "" || filter.Name == nil || *filter.Name != "Nightly prod" || filter.Scope != "runs" || filter.CreatedAt.IsZero() {
		t.Fatalf("created filter = %#v", filter)
	}
	if want := "SELECT runs WHERE marker = 'nightly' AND started_at >= NOW() - INTERVAL '7 days'"; filter.OQL != want {
		t.Fatalf("relative OQL must be stored verbatim, got %q", filter.OQL)
	}

	unnamed := serveSearchRequest(router, http.MethodPost, "/api/filters", `{"name":"   ","oql":"SELECT runs"}`)
	var unnamedFilter m.SavedFilter
	if err := json.Unmarshal(unnamed.Body.Bytes(), &unnamedFilter); err != nil || unnamed.Code != http.StatusCreated || unnamedFilter.Name != nil {
		t.Fatalf("unnamed create status = %d, body=%s", unnamed.Code, unnamed.Body)
	}

	updated := serveSearchRequest(router, http.MethodPut, "/api/filters/"+filter.ID, `{"name":"Stage","oql":"SELECT runs WHERE marker.env = 'stage'"}`)
	var updatedFilter m.SavedFilter
	if err := json.Unmarshal(updated.Body.Bytes(), &updatedFilter); err != nil || updated.Code != http.StatusOK {
		t.Fatalf("update status = %d, body=%s", updated.Code, updated.Body)
	}
	if *updatedFilter.Name != "Stage" || updatedFilter.OQL != "SELECT runs WHERE marker.env = 'stage'" || !updatedFilter.CreatedAt.Equal(filter.CreatedAt) || updatedFilter.UpdatedAt.Before(filter.UpdatedAt) {
		t.Fatalf("updated filter = %#v, original = %#v", updatedFilter, filter)
	}

	list := serveSearchRequest(router, http.MethodGet, "/api/filters", "")
	var listed struct {
		Filters []m.SavedFilter `json:"filters"`
		Count   int             `json:"count"`
	}
	if err := json.Unmarshal(list.Body.Bytes(), &listed); err != nil || listed.Count != 2 {
		t.Fatalf("list status = %d, body=%s", list.Code, list.Body)
	}

	if deleted := serveSearchRequest(router, http.MethodDelete, "/api/filters/"+filter.ID, ""); deleted.Code != http.StatusNoContent {
		t.Fatalf("delete status = %d, body=%s", deleted.Code, deleted.Body)
	}
	for _, request := range []struct{ method, body string }{
		{http.MethodGet, ""},
		{http.MethodPut, `{"oql":"SELECT runs"}`},
		{http.MethodDelete, ""},
	} {
		if response := serveSearchRequest(router, request.method, "/api/filters/"+filter.ID, request.body); response.Code != http.StatusNotFound {
			t.Fatalf("%s deleted filter status = %d, body=%s", request.method, response.Code, response.Body)
		}
	}
}

func TestFilterHandlerRejectsInvalidInput(t *testing.T) {
	_, db := setupPostgresHandler(t)
	router := chi.NewRouter()
	NewFilterHandler(pgRepo.NewPostgresRepository(db, nil), nil).RegisterRoutes(router)

	for name, body := range map[string]string{
		"empty oql":      `{"oql":"   "}`,
		"invalid oql":    `{"oql":"SELECT runs WHERE"}`,
		"unknown field":  `{"oql":"SELECT runs","owner":"me"}`,
		"scope mismatch": `{"scope":"tests","oql":"SELECT runs"}`,
	} {
		if response := serveSearchRequest(router, http.MethodPost, "/api/filters", body); response.Code != http.StatusBadRequest {
			t.Fatalf("%s: status = %d, body=%s", name, response.Code, response.Body)
		}
	}
	invalid := serveSearchRequest(router, http.MethodPost, "/api/filters", `{"oql":"SELECT runs WHERE"}`)
	var failure searchhttp.ErrorResponse
	if err := json.Unmarshal(invalid.Body.Bytes(), &failure); err != nil || len(failure.Diagnostics) == 0 {
		t.Fatalf("invalid OQL must return diagnostics, body=%s", invalid.Body)
	}
	var count int64
	if err := db.Model(&m.SavedFilter{}).Count(&count).Error; err != nil || count != 0 {
		t.Fatalf("invalid requests persisted %d filters, err=%v", count, err)
	}
}

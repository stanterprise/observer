package api

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	pgRepo "github.com/stanterprise/observer/internal/repository/postgres"
	"github.com/stanterprise/observer/internal/search"
	"github.com/stanterprise/observer/internal/searchhttp"
	"github.com/stanterprise/observer/internal/version"
)

func TestQueryProxyPreservesSearchContract(t *testing.T) {
	tests := []struct {
		method, path, body, response string
		status                       int
	}{
		{http.MethodPost, "/api/search/?x=%2F&x=2;3", `{"page":{"cursor":"next"},"asOf":"2026-12-01T00:00:00Z","oql":"SELECT runs"}`, `{"runs":[],"pagination":{"nextCursor":"abc"}}`, 200},
		{http.MethodPost, "/api/search/complete", `{"oql":"é","cursor":2}`, `{"from":0,"to":2,"items":[]}`, 200},
		{http.MethodPost, "/api/search", `{`, `{"error":"invalid search query","diagnostics":[{"code":"unknown_field"}]}`, 400},
		{http.MethodGet, "/api/search/scopes/%72uns", "", `{"scope":"runs"}`, 200},
		{http.MethodGet, "/api/search/scopes/ste%2Fps", "", `{"error":"search scope not found"}`, 404},
		{http.MethodPost, "/api/search/complete", strings.Repeat(" ", searchhttp.MaximumRequestBytes+1024), `{"error":"completion request is too large"}`, 413},
		{http.MethodPost, "/api/search", `{}`, `{"error":"search request timed out"}`, 504},
		{http.MethodPost, "/api/search", `{}`, `{"error":"query service busy"}`, 503},
	}
	for _, tt := range tests {
		t.Run(tt.method+" "+tt.path+" "+http.StatusText(tt.status), func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, err := io.ReadAll(r.Body)
				if err != nil {
					t.Error(err)
				}
				if r.Method != tt.method || r.RequestURI != tt.path || string(body) != tt.body[:min(len(tt.body), searchhttp.MaximumRequestBytes+1)] {
					t.Errorf("forwarded method=%s URI=%s body length=%d", r.Method, r.RequestURI, len(body))
				}
				if r.Header.Get("Content-Type") != "application/json" || r.Header.Get("Accept") != "application/json" {
					t.Errorf("representation headers lost: %v", r.Header)
				}
				for _, header := range []string{"Authorization", "Cookie", "X-User-Id", "X-Forwarded-For", "X-Query-Constraints"} {
					if r.Header.Get(header) != "" {
						t.Errorf("forwarded untrusted %s", header)
					}
				}
				if id := r.Header.Get("X-Request-ID"); id == "spoofed" || id == "" {
					t.Error("missing internally generated request ID")
				}
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("Retry-After", "1")
				w.WriteHeader(tt.status)
				_, _ = io.WriteString(w, tt.response)
			}))
			defer upstream.Close()
			router := testQueryProxy(t, upstream.URL)
			r := httptest.NewRequest(tt.method, tt.path, strings.NewReader(tt.body))
			for key, value := range map[string]string{
				"Content-Type": "application/json", "Accept": "application/json", "Authorization": "Bearer token",
				"Cookie": "session=test", "X-Request-ID": "spoofed", "X-User-Id": "spoofed", "X-Forwarded-For": "spoofed",
				"X-Query-Constraints": "spoofed",
			} {
				r.Header.Set(key, value)
			}
			response := httptest.NewRecorder()
			router.ServeHTTP(response, r)
			if response.Code != tt.status || response.Body.String() != tt.response ||
				response.Header().Get("Content-Type") != "application/json" || response.Header().Get("Retry-After") != "1" {
				t.Fatalf("status=%d body=%s headers=%v", response.Code, response.Body, response.Header())
			}
		})
	}
}

func TestQueryProxyDoesNotOwnOtherRoutesOrRequireAnUpstream(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	upstream.Close()
	router := testQueryProxy(t, upstream.URL)
	_, db := setupPostgresHandler(t)
	NewFilterHandler(pgRepo.NewPostgresRepository(db, nil), nil).RegisterRoutes(router)
	router.Get("/api/version", version.Handler)
	for _, tt := range []struct {
		method, path, body string
		status             int
	}{
		{http.MethodGet, "/api/search", "", 405},
		{http.MethodPost, "/api/search/scopes/runs", "", 405},
		{http.MethodPost, "/api/search/other", "", 404},
		{http.MethodPost, "/api/search", `{}`, 502},
		{http.MethodPost, "/api/filters", `{"oql":"SELECT runs"}`, 201},
		{http.MethodGet, "/api/version", "", 200},
	} {
		if response := serveSearchRequest(router, tt.method, tt.path, tt.body); response.Code != tt.status {
			t.Errorf("%s %s: got %d: %s", tt.method, tt.path, response.Code, response.Body)
		}
	}
}

func TestQueryProxyRejectsAnUpstreamLoop(t *testing.T) {
	server := httptest.NewUnstartedServer(nil)
	defer server.Close()
	server.Config.Handler = testQueryProxy(t, "http://"+server.Listener.Addr().String())
	server.Start()
	if response := serveSearchRequest(server.Config.Handler, http.MethodPost, "/api/search", `{}`); response.Code != 502 {
		t.Fatalf("loop returned %d: %s", response.Code, response.Body)
	}
}

func TestQueryProxyBoundsForwarding(t *testing.T) {
	t.Run("admission preserves unrelated responses", func(t *testing.T) {
		started, release := make(chan struct{}), make(chan struct{})
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			close(started)
			<-release
			w.WriteHeader(http.StatusOK)
		}))
		defer upstream.Close()
		proxy, err := NewQueryProxy(upstream.URL, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer proxy.Close()
		proxy.slots = make(chan struct{}, 1)
		router := chi.NewRouter()
		proxy.RegisterRoutes(router)
		router.Get("/api/version", version.Handler)
		completed := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			completed <- serveSearchRequest(router, http.MethodPost, "/api/search", `{}`)
		}()
		<-started
		busy := serveSearchRequest(router, http.MethodPost, "/api/search/complete", `{}`)
		versionResponse := serveSearchRequest(router, http.MethodGet, "/api/version", "")
		close(release)
		if forwarded := <-completed; forwarded.Code != 200 || busy.Code != 503 || versionResponse.Code != 200 {
			t.Fatalf("forwarded=%d overloaded=%d version=%d", forwarded.Code, busy.Code, versionResponse.Code)
		}
	})
	t.Run("slow upstream and cancellation", func(t *testing.T) {
		finished := make(chan error, 1)
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			w.(http.Flusher).Flush()
			<-r.Context().Done()
			finished <- r.Context().Err()
		}))
		defer upstream.Close()
		proxy, err := NewQueryProxy(upstream.URL, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer proxy.Close()
		response := serveSearchRequest(proxy.forward(250*time.Millisecond), http.MethodPost, "/api/search", `{}`)
		if response.Code != 504 {
			t.Fatalf("timeout returned %d: %s", response.Code, response.Body)
		}
		select {
		case err := <-finished:
			if !errors.Is(err, context.Canceled) {
				t.Fatal(err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("upstream request was not canceled")
		}
	})
	t.Run("oversized upstream response", func(t *testing.T) {
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, strings.Repeat(" ", search.MaximumResponseBytes+1))
		}))
		defer upstream.Close()
		if response := serveSearchRequest(testQueryProxy(t, upstream.URL), http.MethodPost, "/api/search", `{}`); response.Code != 502 {
			t.Errorf("oversized upstream response returned %d", response.Code)
		}
	})
}

func testQueryProxy(t *testing.T, upstream string) *chi.Mux {
	t.Helper()
	proxy, err := NewQueryProxy(upstream, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(proxy.Close)
	router := chi.NewRouter()
	router.Use(middleware.StripSlashes)
	proxy.RegisterRoutes(router)
	return router
}

func serveSearchRequest(router http.Handler, method, path, body string) *httptest.ResponseRecorder {
	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(method, path, strings.NewReader(body)))
	return response
}

// Package searchhttp defines the HTTP contract shared by the public API and Query.
package searchhttp

import (
	"encoding/json"
	"log/slog"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/stanterprise/observer/internal/search"
)

const MaximumRequestBytes = 128 << 10

func RegisterRoutes(r chi.Router, execute, complete, scope http.HandlerFunc) {
	r.Post("/api/search", execute)
	r.Post("/api/search/complete", complete)
	r.Get("/api/search/scopes/{scope}", scope)
}

type ErrorResponse struct {
	Error       string              `json:"error"`
	Diagnostics []search.Diagnostic `json:"diagnostics,omitempty"`
}

func WriteError(w http.ResponseWriter, status int, message string, diagnostics []search.Diagnostic) {
	WriteJSON(w, status, ErrorResponse{Error: message, Diagnostics: diagnostics})
}

func WriteJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(value); err != nil {
		slog.Error("failed to encode search or filter response", "error", err)
	}
}

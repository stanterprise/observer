package metricsengine

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/stanterprise/observer/internal/metrics"
	"github.com/stanterprise/observer/internal/repository/postgres"
)

// EvaluatePath is the internal route the API calls; it is not exposed through public ingress.
const EvaluatePath = "/internal/metrics/evaluate"

const (
	// Leave room for a full policy history plus the maximum supported OQL input.
	maxRequestBytes  = 512 << 10
	maxResponseBytes = 1 << 20
)

// Handler serves EvaluatePath.
func (e *Engine) Handler() http.Handler {
	return handler{evaluate: func(r *http.Request, request metrics.EvaluationRequest) Outcome {
		return e.Evaluate(r.Context(), request)
	}}
}

type handler struct {
	evaluate func(*http.Request, metrics.EvaluationRequest) Outcome
}

func (h handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"code": "method_not_allowed", "error": "use POST"})
		return
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxRequestBytes))
	decoder.DisallowUnknownFields()
	var request metrics.EvaluationRequest
	if err := decoder.Decode(&request); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"code": "request_too_large", "error": "evaluation request is too large"})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]string{"code": "invalid_request", "error": "invalid evaluation request JSON"})
		return
	}
	if decoder.Decode(&struct{}{}) != io.EOF {
		writeJSON(w, http.StatusBadRequest, map[string]string{"code": "invalid_request", "error": "evaluation request must contain one JSON object"})
		return
	}
	if len(request.Thresholds) > postgres.MaxThresholdVersions {
		writeJSON(w, http.StatusBadRequest, map[string]string{"code": "invalid_request", "error": "too many threshold versions"})
		return
	}
	outcome := h.evaluate(r, request)
	if outcome.RetryAfter > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(max(1, int(outcome.RetryAfter/time.Second))))
	}
	if outcome.Response == nil {
		body := map[string]any{"code": outcome.ErrorCode, "error": outcome.Error}
		if len(outcome.Diagnostics) > 0 {
			body["diagnostics"] = outcome.Diagnostics
		}
		writeJSON(w, outcome.Status, body)
		return
	}
	writeJSON(w, outcome.Status, outcome.Response)
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	var body bytes.Buffer
	if err := json.NewEncoder(&body).Encode(value); err != nil || body.Len() > maxResponseBytes {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"code":"response_too_large","error":"metric response could not be encoded"}` + "\n"))
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_, _ = w.Write(body.Bytes())
}

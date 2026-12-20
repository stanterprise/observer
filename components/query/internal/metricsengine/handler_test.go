package metricsengine

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stanterprise/observer/internal/metrics"
	"github.com/stanterprise/observer/internal/repository/postgres"
)

func TestHandlerValidatesAndRelaysRetryAfter(t *testing.T) {
	var received metrics.EvaluationRequest
	h := handler{evaluate: func(_ *http.Request, request metrics.EvaluationRequest) Outcome {
		received = request
		return Outcome{Status: http.StatusAccepted, RetryAfter: 2 * time.Second,
			Response: &metrics.EvaluationResponse{MetricID: request.Metric.ID, Calculation: metrics.Calculation{State: metrics.CalculationPending}}}
	}}
	serve := func(method, body string) *httptest.ResponseRecorder {
		recorder := httptest.NewRecorder()
		h.ServeHTTP(recorder, httptest.NewRequest(method, EvaluatePath, strings.NewReader(body)))
		return recorder
	}
	if got := serve(http.MethodGet, ""); got.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET = %d", got.Code)
	}
	for _, body := range []string{`{"metric":{"sql":"DROP"}}`, `{} {}`, `not json`} {
		if got := serve(http.MethodPost, body); got.Code != http.StatusBadRequest {
			t.Fatalf("%s = %d %s", body, got.Code, got.Body)
		}
	}
	if got := serve(http.MethodPost, `{"metric":{"id":"`+strings.Repeat("x", maxRequestBytes)+`"}}`); got.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized = %d", got.Code)
	}
	got := serve(http.MethodPost, `{"metric":{"id":"m","type":"pass_rate","calculationRevision":1},"filter":{"scope":"runs","oql":"SELECT runs"},"window":{"preset":"7d"}}`)
	if got.Code != http.StatusAccepted || got.Header().Get("Retry-After") != "2" || !strings.Contains(got.Body.String(), `"state":"pending"`) || received.Metric.ID != "m" {
		t.Fatalf("pending = %d %q %s", got.Code, got.Header().Get("Retry-After"), got.Body)
	}
}

func TestHandlerAcceptsFullThresholdHistory(t *testing.T) {
	now := time.Date(2025, 1, 1, 0, 0, 0, 123456000, time.UTC)
	a, b, c := 99.123456789, 95.123456789, 90.123456789
	request := metrics.EvaluationRequest{
		Metric: metrics.MetricSnapshot{ID: "m", Type: metrics.TypePassRate, CalculationRevision: 1},
		Filter: metrics.FilterSnapshot{Scope: "runs", OQL: "SELECT runs"},
	}
	for i := range postgres.MaxThresholdVersions {
		at := now.Add(time.Duration(i) * time.Second)
		request.Thresholds = append(request.Thresholds, metrics.ThresholdVersion{
			ID: fmt.Sprintf("00000000-0000-4000-8000-%012d", i), Sequence: i + 1,
			EffectiveFrom: at, CreatedAt: at, Direction: metrics.DirectionHigher, A: &a, B: &b, C: &c,
		})
	}
	body, err := json.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	h := handler{evaluate: func(_ *http.Request, got metrics.EvaluationRequest) Outcome {
		if len(got.Thresholds) != postgres.MaxThresholdVersions {
			t.Fatalf("received %d threshold versions", len(got.Thresholds))
		}
		return Outcome{Status: http.StatusAccepted, Response: &metrics.EvaluationResponse{}}
	}}
	response := httptest.NewRecorder()
	h.ServeHTTP(response, httptest.NewRequest(http.MethodPost, EvaluatePath, bytes.NewReader(body)))
	if response.Code != http.StatusAccepted {
		t.Fatalf("full history (%d bytes) returned %d: %s", len(body), response.Code, response.Body)
	}
}

func TestEvaluateRejectsInvalidRequestsBeforeTouchingTheDatabase(t *testing.T) {
	engine := New(nil, Config{}, nil, nil)
	valid := metrics.EvaluationRequest{
		Metric: metrics.MetricSnapshot{ID: "m", Type: metrics.TypePassRate, CalculationRevision: 1},
		Filter: metrics.FilterSnapshot{Scope: "runs", OQL: "SELECT runs"},
	}
	cases := map[string]func(*metrics.EvaluationRequest){
		"unknown_metric_type": func(r *metrics.EvaluationRequest) { r.Metric.Type = "custom_sql" },
		"invalid_metric":      func(r *metrics.EvaluationRequest) { r.Metric.CalculationRevision = 0 },
		"invalid_anchor": func(r *metrics.EvaluationRequest) {
			old := time.Now().Add(-48 * time.Hour)
			r.Anchor = &old
		},
		"invalid_window":        func(r *metrics.EvaluationRequest) { r.Window.Preset = "forever" },
		"invalid_metric_filter": func(r *metrics.EvaluationRequest) { r.Filter.OQL = "SELECT runs LIMIT 3" },
	}
	for code, mutate := range cases {
		request := valid
		mutate(&request)
		if outcome := engine.Evaluate(t.Context(), request); outcome.ErrorCode != code {
			t.Errorf("%s: got %d %s %s", code, outcome.Status, outcome.ErrorCode, outcome.Error)
		}
	}
	wrongScope := valid
	wrongScope.Filter.Scope = "tests"
	if outcome := engine.Evaluate(t.Context(), wrongScope); outcome.Status != http.StatusConflict {
		t.Errorf("wrong scope = %d", outcome.Status)
	}
}

package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	m "github.com/stanterprise/observer/internal/models"
)

func TestTestAttachmentsAreListedWithoutBodiesAndDownloadedSeparately(t *testing.T) {
	handler, db := setupPostgresHandler(t)
	seedAttempts(t, db, m.TestAttempt{
		ID: "attempt-1", RunID: "run-1", TestID: "test-1", AttemptIndex: 0,
		Attachments: []map[string]interface{}{{
			"name": "inline.txt", "mime_type": "text/plain", "storage": "inline",
			"content_encoding": "base64", "content": "aW5saW5l",
		}},
	})
	router := chi.NewRouter()
	NewPostgresAttachmentHandler(handler.repo, nil, nil).RegisterRoutes(router)

	list := httptest.NewRecorder()
	router.ServeHTTP(list, httptest.NewRequest(http.MethodGet, "/api/runs/run-1/tests/test-1/attachments", nil))
	if list.Code != http.StatusOK {
		t.Fatalf("attachment list status = %d, want 200", list.Code)
	}
	if strings.Contains(list.Body.String(), "aW5saW5l") || strings.Contains(list.Body.String(), "content_encoding") {
		t.Fatalf("attachment list exposed inline content: %s", list.Body.String())
	}
	var response struct {
		Attachments []map[string]interface{} `json:"attachments"`
	}
	if err := json.Unmarshal(list.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if len(response.Attachments) != 1 {
		t.Fatalf("listed %d attachments, want 1", len(response.Attachments))
	}
	contentURL, ok := response.Attachments[0]["content_url"].(string)
	if !ok || contentURL == "" {
		t.Fatalf("attachment content URL missing: %v", response.Attachments[0])
	}

	seedAttempts(t, db, m.TestAttempt{
		ID: "attempt-earlier", RunID: "run-1", TestID: "test-1", AttemptIndex: -1,
		Attachments: []map[string]interface{}{{
			"name": "earlier.txt", "mime_type": "text/plain", "storage": "inline",
			"content_encoding": "base64", "content": "ZWFybGllcg==",
		}},
	})
	content := httptest.NewRecorder()
	router.ServeHTTP(content, httptest.NewRequest(http.MethodGet, contentURL, nil))
	if content.Code != http.StatusOK || content.Body.String() != "inline" {
		t.Fatalf("content URL changed after an earlier attachment was added: response = %d %q, want 200 %q", content.Code, content.Body.String(), "inline")
	}
}

func TestStripTestAttachmentBodiesFromDetails(t *testing.T) {
	steps := m.Step(mustAPIJSON(t, []*m.StepDocument{{
		ID: "step-1",
		Attachments: []map[string]interface{}{{
			"name": "step.txt", "storage": "inline", "content": "c3RlcA==",
		}},
	}}))
	test := &m.Test{Attempts: []m.TestAttempt{{
		Attachments: []map[string]interface{}{{"name": "test.txt", "content": "dGVzdA=="}},
		Steps:       &steps,
		Failures:    []*m.TestFailureDocument{{Attachments: []map[string]interface{}{{"content": "ZmFpbHVyZQ=="}}}},
		Errors:      []*m.TestErrorDocument{{Attachments: []map[string]interface{}{{"content": "ZXJyb3I="}}}},
	}}}
	var responseSteps []*m.StepDocument
	if err := json.Unmarshal(*test.Attempts[0].Steps, &responseSteps); err != nil {
		t.Fatal(err)
	}
	responseSteps[0].Metadata = map[string]interface{}{
		"attachments": `[{"name":"metadata.txt","body":"metadata attachment body"}]`,
	}
	rawSteps, err := m.StepFromDocuments(responseSteps)
	if err != nil {
		t.Fatal(err)
	}
	test.Attempts[0].Steps = rawSteps

	if err := stripTestAttachmentBodies(test); err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(test)
	if err != nil {
		t.Fatal(err)
	}
	for _, privateContent := range []string{"dGVzdA==", "c3RlcA==", "ZmFpbHVyZQ==", "ZXJyb3I=", "metadata attachment body"} {
		if strings.Contains(string(body), privateContent) {
			t.Fatalf("test detail contains attachment body %q: %s", privateContent, body)
		}
	}
}

func mustAPIJSON(t *testing.T, value interface{}) []byte {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

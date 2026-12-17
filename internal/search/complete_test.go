package search

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func completionLabels(response CompletionResponse) []string {
	labels := make([]string, 0, len(response.Items))
	for _, item := range response.Items {
		labels = append(labels, item.Label)
	}
	return labels
}

func TestCompleteFollowsGrammarState(t *testing.T) {
	engine, _ := newTestEngine(t)
	cases := []struct {
		input string
		want  string
		from  int
	}{
		{"", "SELECT,WHERE,NOT,id,name,started_at,marker,marker.", 0},
		{"SELECT ", "runs", 7},
		{"select ru", "runs", 7},
		{"SELECT runs ", "WHERE,ORDER BY,LIMIT", 12},
		{"SELECT runs WHERE na", "NOT,id,name,started_at,marker,marker.", 18},
		{"marker.env ", "=,IN,NOT IN,IS NULL,IS NOT NULL", 11},
		{"marker ", "=,IN,NOT IN", 7},
		{"name NOT ", "LIKE,ILIKE", 9},
		{"marker.env IS ", "NULL,NOT NULL", 14},
		{"id IN ", "(", 6},
		{"id IN ('a'", ",,)", 10},
		{"(id = 'a' ", "AND,OR,ORDER BY,LIMIT,)", 10},
		{"id = 'a'", "", 8},
		{"SELECT runs ORDER ", "BY", 18},
		{"SELECT runs ORDER BY ", "started_at,id", 21},
		{"SELECT runs ORDER BY started_at ", "ASC,DESC", 32},
		{"SELECT runs LIMIT ", "50,100,200", 18},
		{"SELECT runs WHERE started_at >= NOW() - ", "INTERVAL", 40},
		{"SELECT runs WHERE started_at >= NOW() - INTERVAL ", "'7 days','24 hours'", 49},
		{"SELECT runs WHERE started_at >= NOW() - INTERVAL '7 days' ", "AND,OR,ORDER BY,LIMIT", 58},
		{"name = 'x' AND 'oops' ", "", 22},
	}
	for _, test := range cases {
		response, err := engine.Complete(context.Background(), CompletionRequest{Scope: ScopeRuns, OQL: test.input})
		if err != nil {
			t.Fatalf("%q: %v", test.input, err)
		}
		if got := strings.Join(completionLabels(response), ","); got != test.want || response.From != test.from {
			t.Fatalf("%q completions = %q from %d, want %q from %d", test.input, got, response.From, test.want, test.from)
		}
	}
}

func TestCompleteSuggestsBasicAndKeyValueMarkers(t *testing.T) {
	engine, db := newTestEngine(t, searchTestRun{ID: "one"}, searchTestRun{ID: "two"})
	if err := db.Create([]searchTestMarker{
		{RunID: "one", Key: "nightly", Value: ""},
		{RunID: "two", Key: "nightly", Value: ""},
		{RunID: "one", Key: "smoke", Value: ""},
		{RunID: "one", Key: "nightly", Value: "true"},
		{RunID: "one", Key: "env", Value: "prod"},
		{RunID: "two", Key: "env", Value: "stage"},
		{RunID: "two", Key: "build-id", Value: "it's"},
	}).Error; err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		input, want, firstApply string
		from                    int
	}{
		{"marker = ", "nightly,smoke", "'nightly' ", 9},
		{"marker = 'ni", "nightly", "'nightly' ", 9},
		{"marker IN ('smoke', ", "nightly,smoke", "'nightly' ", 20},
		{"marker.", "build-id,env,nightly,smoke", `"build-id" `, 7},
		{"marker.e", "env", "env ", 7},
		{`marker."bu`, "build-id", `"build-id" `, 7},
		{"marker.env IN ('prod', ", "prod,stage", "'prod' ", 23},
		{`marker."build-id" = `, "it's", "'it''s' ", 20},
		{"marker.nightly = ", "true", "'true' ", 17},
	}
	for _, test := range cases {
		response, err := engine.Complete(context.Background(), CompletionRequest{Scope: ScopeRuns, OQL: test.input})
		if err != nil {
			t.Fatalf("%q: %v", test.input, err)
		}
		if got := strings.Join(completionLabels(response), ","); got != test.want || response.From != test.from || response.ClientFilter {
			t.Fatalf("%q completions = %q from %d (client filter %v), want %q from %d", test.input, got, response.From, response.ClientFilter, test.want, test.from)
		}
		if response.Items[0].Apply != test.firstApply {
			t.Fatalf("%q first apply = %q, want %q", test.input, response.Items[0].Apply, test.firstApply)
		}
	}
}

func TestCompleteReportsDiagnosticsAndValidatesCursor(t *testing.T) {
	engine, _ := newTestEngine(t)
	input := "marker = 'x' AND id"
	cursor := len("marker ")
	response, err := engine.Complete(context.Background(), CompletionRequest{Scope: ScopeRuns, OQL: input, Cursor: &cursor})
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(completionLabels(response), ","); got != "=,IN,NOT IN" {
		t.Fatalf("mid-input completions = %q", got)
	}
	if len(response.Diagnostics) != 1 || response.Diagnostics[0].Start == nil || *response.Diagnostics[0].Start != len(input) {
		t.Fatalf("diagnostics = %#v, want incomplete predicate at end", response.Diagnostics)
	}
	valid, err := engine.Complete(context.Background(), CompletionRequest{Scope: ScopeRuns, OQL: "SELECT runs WHERE id = 'a'"})
	if err != nil || len(valid.Diagnostics) != 0 {
		t.Fatalf("valid diagnostics = %#v, %v", valid.Diagnostics, err)
	}

	for _, cursor := range []int{-1, len("é") + 1, 1} {
		_, err := engine.Complete(context.Background(), CompletionRequest{OQL: "é", Cursor: &cursor})
		if !errors.Is(err, ErrInvalidCompletionCursor) {
			t.Fatalf("cursor %d error = %v, want ErrInvalidCompletionCursor", cursor, err)
		}
	}
}

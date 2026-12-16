package search

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

type searchTestRun struct {
	ID        string `gorm:"primaryKey"`
	Name      string
	StartedAt *time.Time
	CreatedAt time.Time
	UpdatedAt time.Time
}

func (searchTestRun) TableName() string { return "runs" }

type searchTestMarker struct {
	ID    int64 `gorm:"primaryKey;autoIncrement"`
	RunID string
	Key   string
	Value string
}

func (searchTestMarker) TableName() string { return "run_markers" }

func newTestEngine(t *testing.T, runs ...searchTestRun) (*Engine, *gorm.DB) {
	t.Helper()
	db, err := gorm.Open(sqlite.Open("file:"+strings.ReplaceAll(t.Name(), "/", "_")+"?mode=memory&cache=shared"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AutoMigrate(&searchTestRun{}, &searchTestMarker{}); err != nil {
		t.Fatal(err)
	}
	if len(runs) > 0 {
		if err := db.Create(&runs).Error; err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		sqlDB, err := db.DB()
		if err == nil {
			_ = sqlDB.Close()
		}
	})
	return NewEngine(db), db
}

func stringOperand(value string) json.RawMessage {
	encoded, _ := json.Marshal(value)
	return encoded
}

func inOperand(values ...string) json.RawMessage {
	encoded, _ := json.Marshal(values)
	return encoded
}

func comparison(field, operator string, value json.RawMessage) *Expression {
	return &Expression{Kind: "comparison", Field: field, Operator: operator, Value: value}
}

func structuredRequest(predicate *Expression, limit int) Request {
	return Request{
		Query: &Query{Version: QueryVersion, Scope: ScopeRuns, Predicate: predicate},
		Page:  &Page{Limit: &limit},
	}
}

func TestSearchUsesMarkerMembershipAndNullSafeNegation(t *testing.T) {
	started := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	engine, db := newTestEngine(t,
		searchTestRun{ID: "one", Name: "One", StartedAt: &started},
		searchTestRun{ID: "two", Name: "Two"},
		searchTestRun{ID: "three", Name: "Three", StartedAt: &started},
	)
	if err := db.Create([]searchTestMarker{
		{RunID: "one", Key: "product", Value: "listings"},
		{RunID: "one", Key: "product", Value: "search"},
		{RunID: "one", Key: "nightly", Value: ""},
		{RunID: "two", Key: "product", Value: "listings"},
	}).Error; err != nil {
		t.Fatal(err)
	}

	query := &Expression{Kind: "and", Children: []*Expression{
		comparison("marker.product", "in", inOperand("listings", "search")),
		comparison("marker.nightly", "exists", nil),
	}}
	result, err := engine.Search(context.Background(), structuredRequest(query, 10), Constraints{})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Runs) != 1 || result.Runs[0].ID != "one" {
		t.Fatalf("runs = %#v, want only run one once", result.Runs)
	}
	if len(result.Runs[0].Markers) != 3 {
		t.Fatalf("markers = %#v, want all three associations", result.Runs[0].Markers)
	}

	negated := &Expression{Kind: "not", Child: comparison("startedAt", "gte", stringOperand("2026-12-01T00:00:00Z"))}
	result, err = engine.Search(context.Background(), structuredRequest(negated, 10), Constraints{})
	if err != nil {
		t.Fatal(err)
	}
	got := []string{result.Runs[0].ID}
	if len(result.Runs) > 1 {
		got = append(got, result.Runs[1].ID)
	}
	if strings.Join(got, ",") != "two" {
		t.Fatalf("negated timestamp matches = %v, want missing start time only", got)
	}
}

func TestSearchCursorIsDeterministicAndBoundToQuery(t *testing.T) {
	started := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	engine, _ := newTestEngine(t,
		searchTestRun{ID: "a", StartedAt: &started},
		searchTestRun{ID: "b", StartedAt: &started},
		searchTestRun{ID: "c", StartedAt: &started},
		searchTestRun{ID: "z"},
	)
	firstRequest := structuredRequest(nil, 2)
	first, err := engine.Search(context.Background(), firstRequest, Constraints{})
	if err != nil {
		t.Fatal(err)
	}
	if len(first.Runs) != 2 || !first.Pagination.HasMore || first.Runs[0].ID != "a" || first.Runs[1].ID != "b" {
		t.Fatalf("first page = %#v", first)
	}

	secondRequest := firstRequest
	secondLimit := first.Pagination.Limit
	secondRequest.Page = &Page{Limit: &secondLimit, Cursor: first.Pagination.NextCursor}
	second, err := engine.Search(context.Background(), secondRequest, Constraints{})
	if err != nil {
		t.Fatal(err)
	}
	if len(second.Runs) != 2 || second.Pagination.HasMore || second.Runs[0].ID != "c" || second.Runs[1].ID != "z" {
		t.Fatalf("second page = %#v", second)
	}

	changed := structuredRequest(comparison("id", "eq", stringOperand("a")), 2)
	changed.Page.Cursor = first.Pagination.NextCursor
	if _, err := engine.Search(context.Background(), changed, Constraints{}); !errors.Is(err, ErrInvalidCursor) {
		t.Fatalf("changed query cursor error = %v, want ErrInvalidCursor", err)
	}
	changed = firstRequest
	changed.Page = &Page{Limit: &secondLimit, Cursor: first.Pagination.NextCursor}
	if _, err := engine.Search(context.Background(), changed, Constraints{Fingerprint: "different-scope"}); !errors.Is(err, ErrInvalidCursor) {
		t.Fatalf("changed constraint cursor error = %v, want ErrInvalidCursor", err)
	}
}

func TestSearchCursorCanContinueAcrossConcurrentInsert(t *testing.T) {
	started := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	engine, db := newTestEngine(t,
		searchTestRun{ID: "a", StartedAt: &started},
		searchTestRun{ID: "c", StartedAt: &started},
	)
	first, err := engine.Search(context.Background(), structuredRequest(nil, 1), Constraints{})
	if err != nil {
		t.Fatal(err)
	}
	if first.Runs[0].ID != "a" || !first.Pagination.HasMore {
		t.Fatalf("first page = %#v", first)
	}
	if err := db.Create(&searchTestRun{ID: "b", StartedAt: &started}).Error; err != nil {
		t.Fatal(err)
	}
	limit := 1
	next, err := engine.Search(context.Background(), Request{
		Query: &Query{Version: QueryVersion, Scope: ScopeRuns},
		Page:  &Page{Limit: &limit, Cursor: first.Pagination.NextCursor},
	}, Constraints{})
	if err != nil {
		t.Fatal(err)
	}
	if len(next.Runs) != 1 || next.Runs[0].ID != "b" {
		t.Fatalf("next page after concurrent insert = %#v, want inserted run b", next.Runs)
	}
}

func TestSearchNullStartedAtSortsLastInBothDirections(t *testing.T) {
	started := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	engine, _ := newTestEngine(t,
		searchTestRun{ID: "missing", Name: "Missing"},
		searchTestRun{ID: "present", Name: "Present", StartedAt: &started},
	)
	for _, direction := range []string{"asc", "desc"} {
		request := structuredRequest(nil, 10)
		request.Sort = []Sort{{Field: "startedAt", Direction: direction}}
		result, err := engine.Search(context.Background(), request, Constraints{})
		if err != nil {
			t.Fatal(err)
		}
		if result.Runs[0].ID != "present" || result.Runs[1].ID != "missing" {
			t.Fatalf("%s order = %s, %s; expected missing last", direction, result.Runs[0].ID, result.Runs[1].ID)
		}
	}
}

func TestSearchAppliesTrustedConstraintOutsideUserBooleanExpression(t *testing.T) {
	engine, _ := newTestEngine(t,
		searchTestRun{ID: "allowed"},
		searchTestRun{ID: "denied"},
	)
	userPredicate := &Expression{Kind: "or", Children: []*Expression{
		comparison("id", "eq", stringOperand("allowed")),
		comparison("id", "eq", stringOperand("denied")),
	}}
	constraints := Constraints{Predicate: comparison("id", "eq", stringOperand("allowed")), Fingerprint: "principal-scope"}
	result, err := engine.Search(context.Background(), structuredRequest(userPredicate, 10), constraints)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Runs) != 1 || result.Runs[0].ID != "allowed" {
		t.Fatalf("trusted constraint result = %#v", result.Runs)
	}
}

func TestSearchResponseAndQueryBounds(t *testing.T) {
	engine, db := newTestEngine(t, searchTestRun{ID: "large"})
	largeMarker := strings.Repeat("x", maxMarkerTextBytes+1)
	if err := db.Create(&searchTestMarker{RunID: "large", Key: "large", Value: largeMarker}).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := engine.Search(context.Background(), structuredRequest(nil, 10), Constraints{}); !errors.Is(err, ErrResponseTooLarge) {
		t.Fatalf("oversized marker result error = %v, want ErrResponseTooLarge", err)
	}

	tooMany := make([]*Expression, MaximumNodes+1)
	for i := range tooMany {
		tooMany[i] = comparison("id", "eq", stringOperand("large"))
	}
	_, err := Validate(&Query{Version: QueryVersion, Scope: ScopeRuns, Predicate: &Expression{Kind: "and", Children: tooMany}})
	if !IsQueryError(err) {
		t.Fatalf("oversized expression error = %v, want QueryError", err)
	}

	for _, invalid := range []json.RawMessage{json.RawMessage("null"), json.RawMessage(`["valid",null]`)} {
		predicate := comparison("id", "eq", invalid)
		if invalid[0] == '[' {
			predicate.Operator = "in"
		}
		if _, err := Validate(&Query{Version: QueryVersion, Scope: ScopeRuns, Predicate: predicate}); !IsQueryError(err) {
			t.Fatalf("invalid null operand %s error = %v, want QueryError", invalid, err)
		}
	}
}

func TestParseOQLPrecedenceAndDiagnostics(t *testing.T) {
	query, err := Parse(ScopeRuns, `id = "a" OR id = "b" AND marker.nightly EXISTS`)
	if err != nil {
		t.Fatal(err)
	}
	if query.Predicate.Kind != "or" || query.Predicate.Children[1].Kind != "and" {
		t.Fatalf("parsed expression = %#v; want AND to bind tighter than OR", query.Predicate)
	}

	_, err = Parse(ScopeRuns, `startedAt >= "2026-12-01T00:00:00"`)
	var queryErr *QueryError
	if !errors.As(err, &queryErr) || queryErr.Diagnostics[0].Code != "invalid_timestamp" || queryErr.Diagnostics[0].Start == nil {
		t.Fatalf("invalid timestamp diagnostic = %#v, want positioned invalid_timestamp", err)
	}
	_, err = Parse(ScopeRuns, `name LIKE "x"`)
	if !errors.As(err, &queryErr) || queryErr.Diagnostics[0].Code != "unsupported_operator" {
		t.Fatalf("unknown operator diagnostic = %#v, want unsupported_operator", err)
	}
}

func TestSearchContainsUsesCaseInsensitiveLiteralSubstring(t *testing.T) {
	engine, _ := newTestEngine(t,
		searchTestRun{ID: "match", Name: "Add 100%_Listings"},
		searchTestRun{ID: "no-match", Name: "Add 100xxListings"},
	)
	result, err := engine.Search(context.Background(), structuredRequest(comparison("name", "contains", stringOperand("100%_")), 10), Constraints{})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Runs) != 1 || result.Runs[0].ID != "match" {
		t.Fatalf("literal substring matches = %#v", result.Runs)
	}
}

func TestSearchPropagatesCallerCancellation(t *testing.T) {
	engine, _ := newTestEngine(t, searchTestRun{ID: "one"})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := engine.Search(ctx, structuredRequest(nil, 10), Constraints{})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled search error = %v, want context.Canceled", err)
	}
}

func TestValidateNormalizesTimestampOffsets(t *testing.T) {
	query, err := Validate(&Query{
		Version:   QueryVersion,
		Scope:     ScopeRuns,
		Predicate: comparison("startedAt", "GTE", stringOperand("2026-12-01T01:00:00+01:00")),
	})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := string(query.Predicate.Value), string(stringOperand("2026-12-01T00:00:00Z")); got != want {
		t.Fatalf("normalized timestamp = %s", got)
	}
}

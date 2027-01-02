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
	Status    string
	StartedAt *time.Time
	CreatedAt time.Time
	UpdatedAt time.Time
}

func (searchTestRun) TableName() string { return "runs" }

type searchTestRunStat struct {
	RunID       string `gorm:"primaryKey"`
	Total       int32
	Passed      int32
	Failed      int32
	Flaky       int32
	Skipped     int32
	Broken      int32
	TimedOut    int32 `gorm:"column:timedout"`
	Interrupted int32
	Unknown     int32
	NotRun      int32 `gorm:"column:not_run"`
	Running     int32
	Duration    int64
}

func (searchTestRunStat) TableName() string { return "run_stats" }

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
	if err := db.AutoMigrate(&searchTestRun{}, &searchTestMarker{}, &searchTestRunStat{}); err != nil {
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
		searchTestRun{ID: "one", Name: "One", Status: "RUNNING", StartedAt: &started},
		searchTestRun{ID: "two", Name: "Two"},
		searchTestRun{ID: "three", Name: "Three", StartedAt: &started},
	)
	if err := db.Create(&searchTestRunStat{
		RunID: "one", Total: 5, Passed: 2, Failed: 1, Flaky: 1, Skipped: 1,
		Duration: 1250,
	}).Error; err != nil {
		t.Fatal(err)
	}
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
	if result.Runs[0].Status != "RUNNING" || result.Runs[0].Statistics == nil {
		t.Fatalf("run status/statistics = %q/%#v", result.Runs[0].Status, result.Runs[0].Statistics)
	}
	if stats := result.Runs[0].Statistics; stats.Total != 5 || stats.Failed != 1 || stats.Flaky != 1 || stats.Duration != 1250 {
		t.Fatalf("run statistics = %#v", stats)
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

func TestParseOQLUsesSQLLikeSyntax(t *testing.T) {
	query, err := Parse(ScopeRuns, `where id = 'a' OR id = 'b' and marker."build-id" IS NOT NULL`)
	if err != nil {
		t.Fatal(err)
	}
	if query.Predicate.Kind != "or" || query.Predicate.Children[1].Kind != "and" {
		t.Fatalf("parsed expression = %#v; want AND to bind tighter than OR", query.Predicate)
	}
	if got := query.Predicate.Children[1].Children[1]; got.Field != "marker.build-id" || got.Operator != "exists" {
		t.Fatalf("quoted marker key = %#v", got)
	}

	cases := map[string]Expression{
		`marker = 'it''s'`:                     {Kind: "comparison", Field: "markers", Operator: "has", Value: stringOperand("it's")},
		`marker IN ('nightly', 'smoke')`:       {Kind: "comparison", Field: "markers", Operator: "in", Value: inOperand("nightly", "smoke")},
		`marker.env = 'prod'`:                  {Kind: "comparison", Field: "marker.env", Operator: "eq", Value: stringOperand("prod")},
		`started_at >= '2026-12-01T00:00:00Z'`: {Kind: "comparison", Field: "startedAt", Operator: "gte", Value: stringOperand("2026-12-01T00:00:00Z")},
		`name ILIKE 'checkout%'`:               {Kind: "comparison", Field: "name", Operator: "ilike", Value: stringOperand("checkout%")},
	}
	for input, want := range cases {
		query, err := Parse(ScopeRuns, input)
		if err != nil {
			t.Fatalf("%s: %v", input, err)
		}
		got := query.Predicate
		if got.Kind != want.Kind || got.Field != want.Field || got.Operator != want.Operator || string(got.Value) != string(want.Value) {
			t.Fatalf("%s parsed as %#v, want %#v", input, got, want)
		}
	}
	for _, input := range []string{`id NOT IN ('a')`, `name NOT LIKE 'a%'`, `marker.env IS NULL`} {
		query, err := Parse(ScopeRuns, input)
		if err != nil {
			t.Fatalf("%s: %v", input, err)
		}
		if query.Predicate.Kind != "not" {
			t.Fatalf("%s parsed as %#v, want NOT wrapper", input, query.Predicate)
		}
	}
}

func TestParseOQLSelectsScope(t *testing.T) {
	for _, input := range []string{"SELECT runs\nWHERE marker = 'nightly'", `select RUNS where marker = 'nightly'`} {
		query, err := Parse("", input)
		if err != nil {
			t.Fatalf("%s: %v", input, err)
		}
		if query.Scope != ScopeRuns || query.Predicate.Field != "markers" {
			t.Fatalf("%s parsed as %#v", input, query)
		}
	}
	query, err := Parse("", `SELECT runs`)
	if err != nil || query.Predicate != nil {
		t.Fatalf("bare SELECT = %#v, %v; want browse query", query, err)
	}

	cases := map[string]struct{ scope, code string }{
		`SELECT tests WHERE name = 'x'`: {"", "unknown_scope"},
		`SELECT runs name = 'x'`:        {"", "syntax_error"},
		`SELECT WHERE name = 'x'`:       {"", "syntax_error"},
		`SELECT runs WHERE id = 'x'`:    {"tests", "ambiguous_input"},
	}
	for input, want := range cases {
		_, err := Parse(want.scope, input)
		var queryErr *QueryError
		if !errors.As(err, &queryErr) || queryErr.Diagnostics[0].Code != want.code || queryErr.Diagnostics[0].Start == nil {
			t.Fatalf("%s diagnostic = %#v, want positioned %s", input, err, want.code)
		}
	}
	_, err = Parse("", `WHERE id = 'x'`)
	var queryErr *QueryError
	if !errors.As(err, &queryErr) || queryErr.Diagnostics[0].Code != "missing_scope" {
		t.Fatalf("scope-less OQL error = %#v, want missing_scope", err)
	}
}

func TestParseOQLOptionsAndRelativeTimestamps(t *testing.T) {
	now := time.Date(2026, 12, 16, 22, 0, 0, 0, time.UTC)
	query, sort, limit, relative, err := parseOQL(
		"",
		`SELECT runs WHERE started_at >= NOW() - INTERVAL '7 days' ORDER BY started_at ASC LIMIT 2`,
		now,
	)
	if err != nil {
		t.Fatal(err)
	}
	if !relative || len(sort) != 2 || sort[0] != (Sort{Field: "startedAt", Direction: "asc"}) ||
		sort[1] != (Sort{Field: "id", Direction: "asc"}) || limit == nil || *limit != 2 {
		t.Fatalf("options = sort:%#v limit:%v relative:%t", sort, limit, relative)
	}
	if got, want := string(query.Predicate.Value), `"2026-12-09T22:00:00Z"`; got != want {
		t.Fatalf("relative timestamp = %s, want %s", got, want)
	}

	for _, input := range []string{
		`SELECT runs ORDER BY name`,
		`SELECT runs ORDER BY started_at sideways`,
		`SELECT runs LIMIT 0`,
		`SELECT runs LIMIT 201`,
		`SELECT runs LIMIT 2.5`,
		`SELECT runs WHERE started_at >= NOW() - INTERVAL '0 days'`,
		`SELECT runs WHERE started_at >= NOW() - INTERVAL '3 months'`,
	} {
		if _, err := Parse("", input); !IsQueryError(err) {
			t.Errorf("%s error = %v, want QueryError", input, err)
		}
	}
}

func TestSearchOQLLimitAndRelativeCursorAnchor(t *testing.T) {
	startedA := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	startedB := time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC)
	startedC := time.Date(2026, 12, 12, 0, 0, 0, 0, time.UTC)
	engine, _ := newTestEngine(t,
		searchTestRun{ID: "a", StartedAt: &startedA},
		searchTestRun{ID: "b", StartedAt: &startedB},
		searchTestRun{ID: "c", StartedAt: &startedC},
	)
	oql := `SELECT runs WHERE started_at >= NOW() - INTERVAL '7 days' ORDER BY started_at ASC LIMIT 2`
	pageSize := 1
	request := Request{
		OQL: &oql, AsOf: "2026-12-16T00:00:00Z",
		Page: &Page{Limit: &pageSize},
	}
	first, err := engine.Search(context.Background(), request, Constraints{})
	if err != nil {
		t.Fatal(err)
	}
	if len(first.Runs) != 1 || first.Runs[0].ID != "a" || !first.Pagination.HasMore || first.AsOf == "" {
		t.Fatalf("first page = %#v", first)
	}

	withoutAnchor := request
	withoutAnchor.AsOf = ""
	withoutAnchor.Page = &Page{Limit: &pageSize, Cursor: first.Pagination.NextCursor}
	if _, err := engine.Search(context.Background(), withoutAnchor, Constraints{}); !errors.Is(err, ErrInvalidCursor) {
		t.Fatalf("cursor without asOf error = %v, want ErrInvalidCursor", err)
	}

	request.AsOf = first.AsOf
	request.Page = &Page{Limit: &pageSize, Cursor: first.Pagination.NextCursor}
	second, err := engine.Search(context.Background(), request, Constraints{})
	if err != nil {
		t.Fatal(err)
	}
	if len(second.Runs) != 1 || second.Runs[0].ID != "b" || second.Pagination.HasMore || second.AsOf != first.AsOf {
		t.Fatalf("second page = %#v", second)
	}
}

func TestDescribedOQLFieldNamesParse(t *testing.T) {
	description, err := DescribeScope(ScopeRuns)
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range description.Fields {
		oql := strings.Replace(field.OQL, "<key>", "env", 1)
		value := "'x'"
		if field.Type == "timestamp" {
			value = "'2026-12-01T00:00:00Z'"
		}
		query, err := Parse(ScopeRuns, oql+" = "+value)
		if err != nil {
			t.Fatalf("described OQL field %q (API %q) did not parse: %v", field.OQL, field.Name, err)
		}
		if want := strings.Replace(field.Name, "<key>", "env", 1); query.Predicate == nil || query.Predicate.Field != want {
			t.Fatalf("OQL field %q compiled to %#v, want API field %q", field.OQL, query.Predicate, want)
		}
	}
}

func TestParseOQLDiagnostics(t *testing.T) {
	cases := map[string]string{
		`started_at >= '2026-12-01T00:00:00'`: "invalid_timestamp",
		`marker.env = "prod"`:                 "syntax_error",
		`marker.env = prod`:                   "syntax_error",
		`name != 'x'`:                         "syntax_error",
		`marker LIKE 'x%'`:                    "unsupported_operator",
		`name LIKE 'x\'`:                      "invalid_pattern",
		`startedAt = '2026-12-01T00:00:00Z'`:  "unknown_field",
		`WHERE`:                               "syntax_error",
	}
	for input, code := range cases {
		_, err := Parse(ScopeRuns, input)
		var queryErr *QueryError
		if !errors.As(err, &queryErr) || queryErr.Diagnostics[0].Code != code || queryErr.Diagnostics[0].Start == nil {
			t.Fatalf("%s diagnostic = %#v, want positioned %s", input, err, code)
		}
	}
}

func TestSearchDistinguishesBasicAndKeyValueMarkers(t *testing.T) {
	engine, db := newTestEngine(t,
		searchTestRun{ID: "basic", Name: "Checkout"},
		searchTestRun{ID: "keyed", Name: "checkout"},
		searchTestRun{ID: "smoke", Name: "Search"},
	)
	if err := db.Create([]searchTestMarker{
		{RunID: "basic", Key: "nightly", Value: ""},
		{RunID: "keyed", Key: "nightly", Value: "true"},
		{RunID: "smoke", Key: "smoke", Value: ""},
	}).Error; err != nil {
		t.Fatal(err)
	}
	for oql, want := range map[string]string{
		`marker = 'nightly'`:             "basic",
		`marker.nightly = 'true'`:        "keyed",
		`marker.nightly IS NOT NULL`:     "basic,keyed",
		`marker IN ('nightly', 'smoke')`: "basic,smoke",
		`name ILIKE 'CHECK%'`:            "basic,keyed",
	} {
		limit := 10
		request := Request{Scope: ScopeRuns, OQL: &oql, Page: &Page{Limit: &limit}}
		result, err := engine.Search(context.Background(), request, Constraints{})
		if err != nil {
			t.Fatalf("%s: %v", oql, err)
		}
		ids := make([]string, 0, len(result.Runs))
		for _, run := range result.Runs {
			ids = append(ids, run.ID)
		}
		if strings.Join(ids, ",") != want {
			t.Fatalf("%s matched %v, want %s", oql, ids, want)
		}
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

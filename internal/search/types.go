package search

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

const (
	ScopeRuns      = "runs"
	QueryVersion   = 1
	DefaultLimit   = 50
	MaximumLimit   = 200
	MaximumDepth   = 12
	MaximumNodes   = 100
	MaximumInItems = 100
	MaximumLiteral = 1024
	MaximumOQLSize = 8 * 1024
)

var (
	ErrInvalidCursor    = errors.New("invalid or incompatible search cursor")
	ErrResponseTooLarge = errors.New("search response exceeds the configured size limit")
	ErrDatabaseRequired = errors.New("search database is not configured")
)

type Query struct {
	Version   int         `json:"version"`
	Scope     string      `json:"scope"`
	Predicate *Expression `json:"predicate,omitempty"`
}

type Expression struct {
	Kind     string          `json:"kind"`
	Children []*Expression   `json:"children,omitempty"`
	Child    *Expression     `json:"child,omitempty"`
	Field    string          `json:"field,omitempty"`
	Operator string          `json:"operator,omitempty"`
	Value    json.RawMessage `json:"value,omitempty"`
	Start    *int            `json:"-"`
	End      *int            `json:"-"`
}

type Sort struct {
	Field     string `json:"field"`
	Direction string `json:"direction"`
}

type Page struct {
	Limit  *int   `json:"limit,omitempty"`
	Cursor string `json:"cursor,omitempty"`
}

type Request struct {
	Query *Query  `json:"query,omitempty"`
	Scope string  `json:"scope,omitempty"`
	OQL   *string `json:"oql,omitempty"`
	Sort  []Sort  `json:"sort,omitempty"`
	Page  *Page   `json:"page,omitempty"`
	AsOf  string  `json:"asOf,omitempty"`
}

type RunSummary struct {
	ID         string          `json:"id"`
	Name       string          `json:"name,omitempty"`
	Status     string          `json:"status,omitempty"`
	StartTime  *string         `json:"startTime,omitempty"`
	CreatedAt  string          `json:"createdAt"`
	UpdatedAt  string          `json:"updatedAt"`
	Markers    []MarkerSummary `json:"markers"`
	Statistics *RunStatistics  `json:"statistics,omitempty"`
}

type RunStatistics struct {
	Total       int32 `json:"total"`
	Passed      int32 `json:"passed"`
	Failed      int32 `json:"failed"`
	Flaky       int32 `json:"flaky"`
	Skipped     int32 `json:"skipped"`
	Broken      int32 `json:"broken"`
	TimedOut    int32 `json:"timedout"`
	Interrupted int32 `json:"interrupted"`
	Unknown     int32 `json:"unknown"`
	NotRun      int32 `json:"notRun"`
	Running     int32 `json:"running"`
	Duration    int64 `json:"duration"`
}

type MarkerSummary struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

type PageInfo struct {
	Limit      int    `json:"limit"`
	HasMore    bool   `json:"hasMore"`
	NextCursor string `json:"nextCursor,omitempty"`
}

type Response struct {
	Runs       []RunSummary `json:"runs"`
	Pagination PageInfo     `json:"pagination"`
	AsOf       string       `json:"asOf,omitempty"`
}

type Constraints struct {
	Predicate   *Expression
	Fingerprint string
}

type Diagnostic struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Start   *int   `json:"start,omitempty"`
	End     *int   `json:"end,omitempty"`
}

type QueryError struct {
	Diagnostics []Diagnostic
}

func (e *QueryError) Error() string {
	if e == nil || len(e.Diagnostics) == 0 {
		return "invalid search query"
	}
	return e.Diagnostics[0].Message
}

func queryError(code, message string, expression *Expression) error {
	diagnostic := Diagnostic{Code: code, Message: message}
	if expression != nil {
		diagnostic.Start = expression.Start
		diagnostic.End = expression.End
	}
	return &QueryError{Diagnostics: []Diagnostic{diagnostic}}
}

type FieldDescription struct {
	Name        string   `json:"name"`
	OQL         string   `json:"oql"`
	Type        string   `json:"type"`
	Operators   []string `json:"operators"`
	Description string   `json:"description"`
}

type ScopeDescription struct {
	Name        string             `json:"scope"`
	Description string             `json:"description"`
	Fields      []FieldDescription `json:"fields"`
}

func DescribeScope(scope string) (ScopeDescription, error) {
	if scope != ScopeRuns {
		return ScopeDescription{}, queryError("unknown_scope", fmt.Sprintf("unsupported search scope %q", scope), nil)
	}
	return ScopeDescription{
		Name:        ScopeRuns,
		Description: "Logical test runs.",
		Fields:      runFieldDescriptions(),
	}, nil
}

// runFieldDescriptions lists each field's structured API name and its OQL spelling, which differ for startedAt and markers.
func runFieldDescriptions() []FieldDescription {
	return []FieldDescription{
		{Name: "id", OQL: "id", Type: "string", Operators: []string{"eq", "in"}, Description: "Run identifier."},
		{Name: "name", OQL: "name", Type: "string", Operators: []string{"eq", "contains", "like", "ilike"}, Description: "Run name. LIKE is case-sensitive, ILIKE is case-insensitive, and both use % and _ wildcards with backslash escaping."},
		{Name: "startedAt", OQL: "started_at", Type: "timestamp", Operators: []string{"eq", "gt", "gte", "lt", "lte"}, Description: "Run start time as RFC3339; OQL also supports NOW() and relative INTERVAL values."},
		{Name: "markers", OQL: "marker", Type: "basic-marker", Operators: []string{"has", "in"}, Description: "A basic marker without a value."},
		{Name: "marker.<key>", OQL: "marker.<key>", Type: "string", Operators: []string{"eq", "in", "exists"}, Description: "One or more string values for a case-sensitive key/value marker; EXISTS also matches a basic marker with that key."},
	}
}

func resolveField(name string) (FieldDescription, bool) {
	for _, field := range runFieldDescriptions() {
		if field.Name == name {
			return field, true
		}
		if field.Name == "marker.<key>" && strings.HasPrefix(name, "marker.") && len(name) > len("marker.") {
			field.Name = name
			return field, true
		}
	}
	return FieldDescription{}, false
}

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
}

type RunSummary struct {
	ID        string          `json:"id"`
	Name      string          `json:"name,omitempty"`
	StartTime *string         `json:"startTime,omitempty"`
	CreatedAt string          `json:"createdAt"`
	UpdatedAt string          `json:"updatedAt"`
	Markers   []MarkerSummary `json:"markers"`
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

func runFieldDescriptions() []FieldDescription {
	return []FieldDescription{
		{Name: "id", Type: "string", Operators: []string{"eq", "in"}, Description: "Run identifier."},
		{Name: "name", Type: "string", Operators: []string{"eq", "contains"}, Description: "Run name."},
		{Name: "startedAt", Type: "timestamp", Operators: []string{"eq", "gt", "gte", "lt", "lte"}, Description: "Run start time as an RFC3339 timestamp."},
		{Name: "markers", Type: "standalone-marker", Operators: []string{"has"}, Description: "A standalone marker key."},
		{Name: "marker.<key>", Type: "string", Operators: []string{"eq", "in", "exists"}, Description: "One or more string values for a case-sensitive marker key; EXISTS includes standalone markers."},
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

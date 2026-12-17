package search

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	completionLimit       = 20
	completionTimeout     = 2 * time.Second
	completionPrefixRunes = 256
)

var (
	ErrInvalidCompletionCursor = errors.New("completion cursor must be a UTF-8 byte offset on a character boundary within the OQL input")
	// ErrCompletionDataUnavailable accompanies a usable response without marker suggestions.
	ErrCompletionDataUnavailable = errors.New("marker completion data is unavailable")
)

// CompletionRequest positions are UTF-8 byte offsets, matching diagnostic spans.
type CompletionRequest struct {
	Scope  string `json:"scope,omitempty"`
	OQL    string `json:"oql"`
	Cursor *int   `json:"cursor,omitempty"`
}

func afterPredicateItems(depth int) []CompletionItem {
	items := []CompletionItem{
		keywordItem("AND", "Both conditions must match", "AND "),
		keywordItem("OR", "Either condition may match", "OR "),
		keywordItem("ORDER BY", "Sort the results", "ORDER BY "),
		keywordItem("LIMIT", "Cap the total results", "LIMIT "),
	}
	if depth > 0 {
		items = append(items, CompletionItem{Label: ")", Kind: "punctuation", Detail: "Close the group", Apply: ") "})
	}
	return items
}

type CompletionItem struct {
	Label  string `json:"label"`
	Kind   string `json:"kind"`
	Detail string `json:"detail,omitempty"`
	Apply  string `json:"apply"`
}

// CompletionResponse replaces input[From:To] with an item's Apply text. When
// ClientFilter is true the items are not narrowed by the typed prefix, so clients may
// filter and reuse them while the user keeps typing the same word.
type CompletionResponse struct {
	From         int              `json:"from"`
	To           int              `json:"to"`
	ClientFilter bool             `json:"clientFilter"`
	Items        []CompletionItem `json:"items"`
	Diagnostics  []Diagnostic     `json:"diagnostics"`
}

type completionState int

const (
	stateInvalid completionState = iota
	stateStart
	stateScope
	stateAfterScope
	stateCondition
	stateField
	stateMarkerKey
	stateFieldNot
	stateIs
	stateIsNot
	stateValue
	stateInOpen
	stateInValue
	stateInNext
	stateAfterPredicate
	stateOrder
	stateOrderField
	stateOrderDirection
	stateAfterOrder
	stateLimitValue
	stateAfterLimit
	stateNowParen
	stateNowClose
	stateNowOptionalInterval
	stateIntervalKeyword
	stateIntervalValue
)

type completionContext struct {
	state  completionState
	field  oqlField
	depth  int
	prefix string
	from   int
}

func (e *Engine) Complete(ctx context.Context, request CompletionRequest) (CompletionResponse, error) {
	if len(request.OQL) > MaximumOQLSize {
		return CompletionResponse{}, queryError("query_too_large", fmt.Sprintf("OQL input exceeds the %d byte limit", MaximumOQLSize), nil)
	}
	cursor := len(request.OQL)
	if request.Cursor != nil {
		cursor = *request.Cursor
	}
	if cursor < 0 || cursor > len(request.OQL) || (cursor < len(request.OQL) && !utf8.RuneStart(request.OQL[cursor])) {
		return CompletionResponse{}, ErrInvalidCompletionCursor
	}

	response := CompletionResponse{From: cursor, To: cursor, Items: []CompletionItem{}, Diagnostics: []Diagnostic{}}
	if strings.TrimSpace(request.OQL) != "" {
		if _, err := Parse(request.Scope, request.OQL); err != nil {
			var queryErr *QueryError
			if !errors.As(err, &queryErr) {
				return CompletionResponse{}, err
			}
			response.Diagnostics = queryErr.Diagnostics
		}
	}

	completion := completionAt(request.OQL[:cursor])
	if completion.state == stateInvalid {
		return response, nil
	}
	response.From = completion.from
	items, clientFilter := grammarCompletions(completion)
	response.ClientFilter = clientFilter
	if !clientFilter {
		items = filterByPrefix(items, completion.prefix)
	}
	if completion.state == stateMarkerKey || completion.state == stateValue || completion.state == stateInValue {
		dataItems, err := e.dataCompletions(ctx, completion)
		if err != nil {
			if ctx.Err() != nil {
				return CompletionResponse{}, ctx.Err()
			}
			response.Items = items
			return response, fmt.Errorf("%w: %w", ErrCompletionDataUnavailable, err)
		}
		items = append(items, dataItems...)
	}
	response.Items = items
	return response, nil
}

func completionAt(input string) completionContext {
	tokens, err := lexTokens(input, true)
	if err != nil {
		return completionContext{}
	}
	tokens = tokens[:len(tokens)-1]
	completion := completionContext{state: stateStart, from: len(input)}

	var partial *token
	adjacentLiteral := false
	if len(tokens) > 0 {
		last := tokens[len(tokens)-1]
		if last.end == len(input) {
			switch {
			case last.kind == tokenIdentifier || last.kind == tokenQuotedIdentifier && last.open || last.kind == tokenString && last.open:
				partial = &last
				tokens = tokens[:len(tokens)-1]
			case last.kind == tokenString || last.kind == tokenQuotedIdentifier:
				adjacentLiteral = true
			}
		}
	}

	for _, current := range tokens {
		completion = advanceCompletion(completion, current)
		if completion.state == stateInvalid {
			return completion
		}
	}
	if adjacentLiteral && completion.state != stateInNext {
		// Keywords typed directly after a closing quote would need a separating space.
		return completionContext{}
	}
	if partial == nil {
		return completion
	}

	completion.from = partial.start
	completion.prefix = partial.text
	switch {
	case partial.kind == tokenIdentifier:
		return completion
	case partial.kind == tokenQuotedIdentifier && completion.state == stateMarkerKey:
		return completion
	case partial.kind == tokenString && (completion.state == stateValue || completion.state == stateInValue):
		return completion
	default:
		return completionContext{}
	}
}

func advanceCompletion(completion completionContext, current token) completionContext {
	keyword := ""
	if current.kind == tokenIdentifier {
		keyword = strings.ToUpper(current.text)
	}
	next := func(state completionState) completionContext {
		completion.state = state
		return completion
	}
	switch completion.state {
	case stateStart:
		switch keyword {
		case "SELECT":
			return next(stateScope)
		case "WHERE":
			return next(stateCondition)
		}
		completion.state = stateCondition
		return advanceCompletion(completion, current)
	case stateScope:
		if current.kind == tokenIdentifier && !isReservedWord(current.text) {
			return next(stateAfterScope)
		}
	case stateAfterScope:
		switch keyword {
		case "WHERE":
			return next(stateCondition)
		case "ORDER":
			return next(stateOrder)
		case "LIMIT":
			return next(stateLimitValue)
		}
	case stateCondition:
		switch {
		case keyword == "NOT":
			return next(stateCondition)
		case current.kind == tokenLeftParen:
			completion.depth++
			return next(stateCondition)
		case current.kind == tokenIdentifier && !isReservedWord(current.text):
			name := strings.ToLower(current.text)
			switch name {
			case "id", "name", "started_at", "marker":
				completion.field = oqlField{name: name}
				return next(stateField)
			}
		}
	case stateField:
		switch {
		case current.kind == tokenDot && completion.field.name == "marker" && !completion.field.key:
			return next(stateMarkerKey)
		case keyword == "NOT":
			return next(stateFieldNot)
		case keyword == "IS" && completion.field.key:
			return next(stateIs)
		case keyword == "IN" && fieldAllows(completion.field, "IN"):
			return next(stateInOpen)
		case (keyword == "LIKE" || keyword == "ILIKE") && fieldAllows(completion.field, keyword):
			return next(stateValue)
		case current.kind == tokenOperator && fieldAllows(completion.field, current.text):
			return next(stateValue)
		}
	case stateMarkerKey:
		if current.kind == tokenIdentifier || current.kind == tokenQuotedIdentifier {
			completion.field = oqlField{name: "marker." + current.text, key: true}
			return next(stateField)
		}
	case stateFieldNot:
		switch {
		case keyword == "IN" && fieldAllows(completion.field, "IN"):
			return next(stateInOpen)
		case (keyword == "LIKE" || keyword == "ILIKE") && fieldAllows(completion.field, keyword):
			return next(stateValue)
		}
	case stateIs:
		switch keyword {
		case "NOT":
			return next(stateIsNot)
		case "NULL":
			return next(stateAfterPredicate)
		}
	case stateIsNot:
		if keyword == "NULL" {
			return next(stateAfterPredicate)
		}
	case stateValue:
		if current.kind == tokenString {
			return next(stateAfterPredicate)
		}
		if completion.field.name == "started_at" && keyword == "NOW" {
			return next(stateNowParen)
		}
	case stateInOpen:
		if current.kind == tokenLeftParen {
			return next(stateInValue)
		}
	case stateInValue:
		if current.kind == tokenString {
			return next(stateInNext)
		}
	case stateInNext:
		switch current.kind {
		case tokenComma:
			return next(stateInValue)
		case tokenRightParen:
			return next(stateAfterPredicate)
		}
	case stateAfterPredicate:
		switch {
		case keyword == "AND" || keyword == "OR":
			return next(stateCondition)
		case keyword == "ORDER":
			return next(stateOrder)
		case keyword == "LIMIT":
			return next(stateLimitValue)
		case current.kind == tokenRightParen && completion.depth > 0:
			completion.depth--
			return next(stateAfterPredicate)
		}
	case stateOrder:
		if keyword == "BY" {
			return next(stateOrderField)
		}
	case stateOrderField:
		if current.kind == tokenIdentifier && (strings.EqualFold(current.text, "started_at") || strings.EqualFold(current.text, "id")) {
			return next(stateOrderDirection)
		}
	case stateOrderDirection:
		if keyword == "ASC" || keyword == "DESC" {
			return next(stateAfterOrder)
		}
	case stateAfterOrder:
		if keyword == "LIMIT" {
			return next(stateLimitValue)
		}
	case stateLimitValue:
		if current.kind == tokenNumber {
			return next(stateAfterLimit)
		}
	case stateNowParen:
		if current.kind == tokenLeftParen {
			return next(stateNowClose)
		}
	case stateNowClose:
		if current.kind == tokenRightParen {
			return next(stateNowOptionalInterval)
		}
	case stateNowOptionalInterval:
		if current.kind == tokenOperator && current.text == "-" {
			return next(stateIntervalKeyword)
		}
		switch {
		case keyword == "AND" || keyword == "OR":
			return next(stateCondition)
		case keyword == "ORDER":
			return next(stateOrder)
		case keyword == "LIMIT":
			return next(stateLimitValue)
		case current.kind == tokenRightParen && completion.depth > 0:
			completion.depth--
			return next(stateAfterPredicate)
		}
	case stateIntervalKeyword:
		if keyword == "INTERVAL" {
			return next(stateIntervalValue)
		}
	case stateIntervalValue:
		if current.kind == tokenString {
			return next(stateAfterPredicate)
		}
	}
	return completionContext{}
}

func fieldAllows(field oqlField, operator string) bool {
	_, supported := oqlOperator(field, operator)
	return supported
}

func grammarCompletions(completion completionContext) ([]CompletionItem, bool) {
	switch completion.state {
	case stateStart:
		items := []CompletionItem{
			keywordItem("SELECT", "Choose the result scope", "SELECT "),
			keywordItem("WHERE", "Start a condition", "WHERE "),
		}
		return append(items, conditionStartItems()...), true
	case stateScope:
		return []CompletionItem{{Label: ScopeRuns, Kind: "scope", Detail: "Logical test runs", Apply: ScopeRuns + " "}}, true
	case stateAfterScope:
		return []CompletionItem{
			keywordItem("WHERE", "Start a condition", "WHERE "),
			keywordItem("ORDER BY", "Sort the results", "ORDER BY "),
			keywordItem("LIMIT", "Cap the total results", "LIMIT "),
		}, true
	case stateCondition:
		return conditionStartItems(), true
	case stateField:
		return operatorItems(completion.field), true
	case stateFieldNot:
		items := []CompletionItem{}
		for _, operator := range []string{"IN", "LIKE", "ILIKE"} {
			if fieldAllows(completion.field, operator) {
				apply := operator + " "
				if operator == "IN" {
					apply = "IN ("
				}
				items = append(items, CompletionItem{Label: operator, Kind: "operator", Apply: apply})
			}
		}
		return items, true
	case stateIs:
		return []CompletionItem{
			{Label: "NULL", Kind: "operator", Detail: "Key is absent", Apply: "NULL "},
			{Label: "NOT NULL", Kind: "operator", Detail: "Key is present", Apply: "NOT NULL "},
		}, true
	case stateIsNot:
		return []CompletionItem{{Label: "NULL", Kind: "operator", Detail: "Key is present", Apply: "NULL "}}, true
	case stateInOpen:
		return []CompletionItem{{Label: "(", Kind: "punctuation", Detail: "Start the value list", Apply: "("}}, true
	case stateInNext:
		return []CompletionItem{
			{Label: ",", Kind: "punctuation", Detail: "Add another value", Apply: ", "},
			{Label: ")", Kind: "punctuation", Detail: "Close the value list", Apply: ") "},
		}, true
	case stateAfterPredicate:
		return afterPredicateItems(completion.depth), true
	case stateOrder:
		return []CompletionItem{keywordItem("BY", "Choose a sort field", "BY ")}, true
	case stateOrderField:
		return []CompletionItem{
			{Label: "started_at", Kind: "field", Detail: "Run start time", Apply: "started_at "},
			{Label: "id", Kind: "field", Detail: "Run identifier", Apply: "id "},
		}, true
	case stateOrderDirection:
		return []CompletionItem{
			{Label: "ASC", Kind: "keyword", Detail: "Oldest or lowest first", Apply: "ASC "},
			{Label: "DESC", Kind: "keyword", Detail: "Newest or highest first", Apply: "DESC "},
		}, true
	case stateAfterOrder:
		return []CompletionItem{keywordItem("LIMIT", "Cap the total results", "LIMIT ")}, true
	case stateLimitValue:
		return []CompletionItem{
			{Label: "50", Kind: "value", Detail: "Cap at 50 total results", Apply: "50 "},
			{Label: "100", Kind: "value", Detail: "Up to 100 total results", Apply: "100 "},
			{Label: "200", Kind: "value", Detail: "Maximum total results", Apply: "200 "},
		}, true
	case stateNowOptionalInterval:
		return append(afterPredicateItems(completion.depth), CompletionItem{
			Label: "INTERVAL", Kind: "keyword", Detail: "Use a relative duration", Apply: "- INTERVAL '7 days' ",
		}), true
	case stateIntervalKeyword:
		return []CompletionItem{keywordItem("INTERVAL", "Specify the relative duration", "INTERVAL ")}, true
	case stateIntervalValue:
		return []CompletionItem{
			{Label: "'7 days'", Kind: "value", Detail: "Seven days before now", Apply: "'7 days' "},
			{Label: "'24 hours'", Kind: "value", Detail: "Twenty-four hours before now", Apply: "'24 hours' "},
		}, true
	case stateValue, stateInValue:
		if completion.field.name == "started_at" {
			items := timestampItems(time.Now().UTC())
			if completion.state == stateValue {
				items = append(items,
					CompletionItem{Label: "NOW()", Kind: "value", Detail: "Current time (UTC)", Apply: "NOW() "},
					CompletionItem{Label: "7 days ago", Kind: "value", Detail: "Relative time", Apply: "NOW() - INTERVAL '7 days' "},
				)
			}
			return items, false
		}
	}
	return []CompletionItem{}, false
}

func keywordItem(label, detail, apply string) CompletionItem {
	return CompletionItem{Label: label, Kind: "keyword", Detail: detail, Apply: apply}
}

func conditionStartItems() []CompletionItem {
	return []CompletionItem{
		keywordItem("NOT", "Negate the next condition", "NOT "),
		{Label: "id", Kind: "field", Detail: "Run identifier", Apply: "id "},
		{Label: "name", Kind: "field", Detail: "Run name", Apply: "name "},
		{Label: "started_at", Kind: "field", Detail: "Run start time (RFC3339)", Apply: "started_at "},
		{Label: "marker", Kind: "field", Detail: "Basic marker (no value)", Apply: "marker "},
		{Label: "marker.", Kind: "field", Detail: "Key/value marker", Apply: "marker."},
	}
}

func operatorItems(field oqlField) []CompletionItem {
	var operators []string
	switch {
	case field.key:
		operators = []string{"=", "IN", "NOT IN", "IS NULL", "IS NOT NULL"}
	case field.name == "id" || field.name == "marker":
		operators = []string{"=", "IN", "NOT IN"}
	case field.name == "name":
		operators = []string{"=", "LIKE", "NOT LIKE", "ILIKE", "NOT ILIKE"}
	case field.name == "started_at":
		operators = []string{"=", ">", ">=", "<", "<="}
	}
	items := make([]CompletionItem, 0, len(operators))
	for _, operator := range operators {
		apply := operator + " "
		if strings.HasSuffix(operator, "IN") {
			apply = operator + " ("
		}
		items = append(items, CompletionItem{Label: operator, Kind: "operator", Detail: operatorDetail(field, operator), Apply: apply})
	}
	return items
}

func operatorDetail(field oqlField, operator string) string {
	switch {
	case field.name == "marker" && operator == "=":
		return "Has the basic marker"
	case field.name == "marker" && operator == "IN":
		return "Has any of the basic markers"
	case operator == "LIKE":
		return "Case-sensitive pattern (% and _)"
	case operator == "ILIKE":
		return "Case-insensitive pattern (% and _)"
	case operator == "IS NULL":
		return "Key is absent"
	case operator == "IS NOT NULL":
		return "Key is present, with or without a value"
	}
	return ""
}

func timestampItems(now time.Time) []CompletionItem {
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	items := make([]CompletionItem, 0, 3)
	for _, option := range []struct {
		days   int
		detail string
	}{{0, "Today, 00:00 UTC"}, {7, "7 days ago, 00:00 UTC"}, {30, "30 days ago, 00:00 UTC"}} {
		value := today.AddDate(0, 0, -option.days).Format(time.RFC3339)
		items = append(items, CompletionItem{Label: value, Kind: "value", Detail: option.detail, Apply: sqlString(value) + " "})
	}
	return items
}

func filterByPrefix(items []CompletionItem, prefix string) []CompletionItem {
	filtered := items[:0]
	for _, item := range items {
		if strings.HasPrefix(item.Label, prefix) {
			filtered = append(filtered, item)
		}
	}
	return filtered
}

func (e *Engine) dataCompletions(ctx context.Context, completion completionContext) ([]CompletionItem, error) {
	if e == nil || e.db == nil || utf8.RuneCountInString(completion.prefix) >= completionPrefixRunes {
		return nil, nil
	}
	ctx, cancel := context.WithTimeout(ctx, completionTimeout)
	defer cancel()

	switch {
	case completion.state == stateMarkerKey:
		keys, err := e.distinctMarkerText(ctx, "key", "", nil, completion.prefix)
		if err != nil {
			return nil, err
		}
		items := make([]CompletionItem, 0, len(keys))
		for _, key := range keys {
			items = append(items, CompletionItem{Label: key, Kind: "marker", Detail: "Marker key", Apply: oqlIdentifier(key) + " "})
		}
		return items, nil
	case completion.field.name == "marker" && !completion.field.key:
		keys, err := e.distinctMarkerText(ctx, "key", "value = ''", nil, completion.prefix)
		if err != nil {
			return nil, err
		}
		return valueItems(keys, "Basic marker"), nil
	case completion.field.key:
		key := strings.TrimPrefix(completion.field.name, "marker.")
		if utf8.RuneCountInString(key) >= completionPrefixRunes {
			return nil, nil
		}
		values, err := e.distinctMarkerText(ctx, "value", "substr(key, 1, 256) = ? AND key = ?", []any{key, key}, completion.prefix)
		if err != nil {
			return nil, err
		}
		return valueItems(values, "Value of "+key), nil
	}
	return nil, nil
}

// distinctMarkerText walks distinct indexed prefixes one row at a time so lookups stay
// cheap on large marker tables. Values at the prefix length may be truncated and are
// skipped because inserting them would not match the stored text.
func (e *Engine) distinctMarkerText(ctx context.Context, column, condition string, arguments []any, prefix string) ([]string, error) {
	expression := "substr(" + column + ", 1, 256)"
	where := ""
	if condition != "" {
		where = condition + " AND "
	}
	results := make([]string, 0, completionLimit)
	last, comparison := prefix, ">="
	for attempts := 0; len(results) < completionLimit && attempts < completionLimit*3; attempts++ {
		var rows []string
		queryArguments := append(append([]any(nil), arguments...), last)
		err := e.db.WithContext(ctx).Raw(
			"SELECT "+expression+" FROM run_markers WHERE "+where+expression+" "+comparison+" ? ORDER BY "+expression+" LIMIT 1",
			queryArguments...,
		).Scan(&rows).Error
		if err != nil {
			return nil, fmt.Errorf("complete marker %s: %w", column, err)
		}
		if len(rows) == 0 || !strings.HasPrefix(rows[0], prefix) {
			break
		}
		last, comparison = rows[0], ">"
		if rows[0] == "" || utf8.RuneCountInString(rows[0]) >= completionPrefixRunes {
			continue
		}
		results = append(results, rows[0])
	}
	return results, nil
}

func valueItems(values []string, detail string) []CompletionItem {
	items := make([]CompletionItem, 0, len(values))
	for _, value := range values {
		items = append(items, CompletionItem{Label: value, Kind: "value", Detail: detail, Apply: sqlString(value) + " "})
	}
	return items
}

func sqlString(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "''") + "'"
}

func oqlIdentifier(value string) string {
	if value != "" && isIdentifierStart(value[0]) && !isReservedWord(value) {
		simple := true
		for index := 1; index < len(value); index++ {
			if !isIdentifierPart(value[index]) {
				simple = false
				break
			}
		}
		if simple {
			return value
		}
	}
	return `"` + strings.ReplaceAll(value, `"`, `""`) + `"`
}

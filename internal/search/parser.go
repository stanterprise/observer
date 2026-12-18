package search

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

type tokenKind int

const (
	tokenEOF tokenKind = iota
	tokenIdentifier
	tokenQuotedIdentifier
	tokenString
	tokenNumber
	tokenOperator
	tokenLeftParen
	tokenRightParen
	tokenComma
	tokenDot
)

type token struct {
	kind  tokenKind
	text  string
	start int
	end   int
	open  bool
}

type parser struct {
	input    string
	tokens   []token
	index    int
	now      time.Time
	relative bool
}

type oqlField struct {
	name  string
	field string
	key   bool
	start int
	end   int
}

func Parse(scope, input string) (*Query, error) {
	query, _, _, _, err := parseOQL(scope, input, time.Now().UTC())
	return query, err
}

func parseOQL(scope, input string, now time.Time) (*Query, []Sort, *int, bool, error) {
	if len(input) > MaximumOQLSize {
		return nil, nil, nil, false, queryError("query_too_large", fmt.Sprintf("OQL input exceeds the %d byte limit", MaximumOQLSize), nil)
	}
	tokens, err := lex(input)
	if err != nil {
		return nil, nil, nil, false, err
	}
	p := parser{input: input, tokens: tokens, now: now.UTC()}
	if p.isKeyword(p.peek(), "SELECT") {
		selected, err := p.parseSelect()
		if err != nil {
			return nil, nil, nil, false, err
		}
		if scope != "" && scope != selected.text {
			return nil, nil, nil, false, &QueryError{Diagnostics: []Diagnostic{{
				Code:    "ambiguous_input",
				Message: fmt.Sprintf("request scope %q does not match SELECT %s", scope, selected.text),
				Start:   intPointer(selected.start),
				End:     intPointer(selected.end),
			}}}
		}
		scope = selected.text
		next := p.peek()
		if next.kind != tokenEOF && !p.isKeyword(next, "WHERE") && !p.isKeyword(next, "ORDER") && !p.isKeyword(next, "LIMIT") {
			return nil, nil, nil, false, p.syntaxError(next, fmt.Sprintf("expected WHERE, ORDER BY, or LIMIT after SELECT %s", scope))
		}
	} else if scope == "" {
		return nil, nil, nil, false, queryError("missing_scope", "start OQL with SELECT runs or provide a request scope", nil)
	} else if scope != ScopeRuns {
		return nil, nil, nil, false, queryError("unknown_scope", fmt.Sprintf("unsupported search scope %q", scope), nil)
	}
	var expression *Expression
	if p.isKeyword(p.peek(), "WHERE") {
		where := p.take()
		if p.peek().kind == tokenEOF || p.isKeyword(p.peek(), "ORDER") || p.isKeyword(p.peek(), "LIMIT") {
			return nil, nil, nil, false, p.syntaxError(where, "WHERE requires a condition")
		}
		expression, err = p.parseOr()
		if err != nil {
			return nil, nil, nil, false, err
		}
	} else if p.peek().kind != tokenEOF && !p.isKeyword(p.peek(), "ORDER") && !p.isKeyword(p.peek(), "LIMIT") {
		expression, err = p.parseOr()
		if err != nil {
			return nil, nil, nil, false, err
		}
	}

	var sort []Sort
	if p.isKeyword(p.peek(), "ORDER") {
		p.take()
		if !p.isKeyword(p.peek(), "BY") {
			return nil, nil, nil, false, p.syntaxError(p.peek(), "expected BY after ORDER")
		}
		p.take()
		field := p.peek()
		if field.kind != tokenIdentifier {
			return nil, nil, nil, false, p.syntaxError(field, "ORDER BY supports started_at or id")
		}
		p.take()
		sortField := ""
		switch strings.ToLower(field.text) {
		case "started_at":
			sortField = "startedAt"
		case "id":
			sortField = "id"
		default:
			return nil, nil, nil, false, &QueryError{Diagnostics: []Diagnostic{{
				Code: "invalid_sort", Message: "ORDER BY supports started_at or id",
				Start: intPointer(field.start), End: intPointer(field.end),
			}}}
		}
		direction := "asc"
		if p.isKeyword(p.peek(), "ASC") || p.isKeyword(p.peek(), "DESC") {
			direction = strings.ToLower(p.take().text)
		}
		sort = []Sort{{Field: sortField, Direction: direction}}
		if sortField == "startedAt" {
			sort = append(sort, Sort{Field: "id", Direction: "asc"})
		}
	}

	var limit *int
	if p.isKeyword(p.peek(), "LIMIT") {
		limitToken := p.take()
		value := p.peek()
		if value.kind != tokenNumber {
			return nil, nil, nil, false, p.syntaxError(value, "LIMIT requires a positive integer")
		}
		p.take()
		n, parseErr := strconv.Atoi(value.text)
		if parseErr != nil || n < 1 || n > MaximumLimit {
			return nil, nil, nil, false, &QueryError{Diagnostics: []Diagnostic{{
				Code: "invalid_limit", Message: fmt.Sprintf("OQL LIMIT must be between 1 and %d", MaximumLimit),
				Start: intPointer(limitToken.start), End: intPointer(value.end),
			}}}
		}
		limit = &n
	}
	if p.peek().kind != tokenEOF {
		return nil, nil, nil, false, p.syntaxError(p.peek(), "unexpected input after query")
	}
	query, err := Validate(&Query{Version: QueryVersion, Scope: scope, Predicate: expression})
	if err != nil {
		return nil, nil, nil, false, err
	}
	return query, sort, limit, p.relative, nil
}

func (p *parser) parseSelect() (token, error) {
	p.take()
	selected := p.peek()
	if selected.kind != tokenIdentifier || isReservedWord(selected.text) {
		return token{}, p.syntaxError(selected, fmt.Sprintf("expected a scope after SELECT; supported scopes: %s", ScopeRuns))
	}
	p.take()
	selected.text = strings.ToLower(selected.text)
	if selected.text != ScopeRuns {
		return token{}, &QueryError{Diagnostics: []Diagnostic{{
			Code:    "unknown_scope",
			Message: fmt.Sprintf("unsupported search scope %q; supported scopes: %s", selected.text, ScopeRuns),
			Start:   intPointer(selected.start),
			End:     intPointer(selected.end),
		}}}
	}
	return selected, nil
}

func lex(input string) ([]token, error) {
	return lexTokens(input, false)
}

// lexTokens in partial mode tolerates a trailing unterminated quote so completion can
// reason about text that is still being typed.
func lexTokens(input string, partial bool) ([]token, error) {
	tokens := make([]token, 0, len(input)/3+1)
	for position := 0; position < len(input); {
		r, size := utf8.DecodeRuneInString(input[position:])
		if unicode.IsSpace(r) {
			position += size
			continue
		}
		start := position
		switch {
		case isIdentifierStart(input[position]):
			position++
			for position < len(input) && isIdentifierPart(input[position]) {
				position++
			}
			tokens = append(tokens, token{kind: tokenIdentifier, text: input[start:position], start: start, end: position})
		case input[position] >= '0' && input[position] <= '9':
			position++
			for position < len(input) && input[position] >= '0' && input[position] <= '9' {
				position++
			}
			tokens = append(tokens, token{kind: tokenNumber, text: input[start:position], start: start, end: position})
		case input[position] == '\'' || input[position] == '"':
			quote := input[position]
			value, next, terminated := lexQuoted(input, position, quote)
			kind := tokenString
			if quote == '"' {
				kind = tokenQuotedIdentifier
			}
			if !terminated {
				if partial {
					tokens = append(tokens, token{kind: kind, text: value, start: start, end: len(input), open: true})
					position = len(input)
					continue
				}
				if quote == '"' {
					return nil, syntaxDiagnostic(start, len(input), "unterminated quoted identifier")
				}
				return nil, syntaxDiagnostic(start, len(input), "unterminated string literal")
			}
			position = next
			if quote == '"' && !partial {
				if value == "" {
					return nil, syntaxDiagnostic(start, position, "quoted identifiers cannot be empty")
				}
			}
			tokens = append(tokens, token{kind: kind, text: value, start: start, end: position})
		case input[position] == '(':
			position++
			tokens = append(tokens, token{kind: tokenLeftParen, text: "(", start: start, end: position})
		case input[position] == ')':
			position++
			tokens = append(tokens, token{kind: tokenRightParen, text: ")", start: start, end: position})
		case input[position] == ',':
			position++
			tokens = append(tokens, token{kind: tokenComma, text: ",", start: start, end: position})
		case input[position] == '.':
			position++
			tokens = append(tokens, token{kind: tokenDot, text: ".", start: start, end: position})
		case input[position] == '=' || input[position] == '<' || input[position] == '>' || input[position] == '!' || input[position] == '-':
			position++
			if position < len(input) && (input[position] == '=' || (input[start] == '<' && input[position] == '>')) {
				position++
			}
			if input[start:position] == "!" {
				return nil, syntaxDiagnostic(start, position, "unexpected character '!'")
			}
			tokens = append(tokens, token{kind: tokenOperator, text: input[start:position], start: start, end: position})
		default:
			return nil, syntaxDiagnostic(start, start+size, fmt.Sprintf("unexpected character %q", r))
		}
	}
	tokens = append(tokens, token{kind: tokenEOF, start: len(input), end: len(input)})
	return tokens, nil
}

func lexQuoted(input string, start int, quote byte) (string, int, bool) {
	var value strings.Builder
	for position := start + 1; position < len(input); position++ {
		if input[position] != quote {
			value.WriteByte(input[position])
			continue
		}
		if position+1 < len(input) && input[position+1] == quote {
			value.WriteByte(quote)
			position++
			continue
		}
		return value.String(), position + 1, true
	}
	return value.String(), len(input), false
}

func isIdentifierStart(value byte) bool {
	return value == '_' || value >= 'a' && value <= 'z' || value >= 'A' && value <= 'Z'
}

func isIdentifierPart(value byte) bool {
	return isIdentifierStart(value) || value >= '0' && value <= '9'
}

func (p *parser) parseOr() (*Expression, error) {
	left, err := p.parseAnd()
	if err != nil {
		return nil, err
	}
	children := []*Expression{left}
	for p.isKeyword(p.peek(), "OR") {
		p.take()
		right, err := p.parseAnd()
		if err != nil {
			return nil, err
		}
		children = append(children, right)
	}
	if len(children) == 1 {
		return left, nil
	}
	return group("or", children), nil
}

func (p *parser) parseAnd() (*Expression, error) {
	left, err := p.parseNot()
	if err != nil {
		return nil, err
	}
	children := []*Expression{left}
	for p.isKeyword(p.peek(), "AND") {
		p.take()
		right, err := p.parseNot()
		if err != nil {
			return nil, err
		}
		children = append(children, right)
	}
	if len(children) == 1 {
		return left, nil
	}
	return group("and", children), nil
}

func (p *parser) parseNot() (*Expression, error) {
	if p.isKeyword(p.peek(), "NOT") {
		start := p.take().start
		child, err := p.parseNot()
		if err != nil {
			return nil, err
		}
		return &Expression{Kind: "not", Child: child, Start: intPointer(start), End: child.End}, nil
	}
	if p.peek().kind == tokenLeftParen {
		start := p.take().start
		expression, err := p.parseOr()
		if err != nil {
			return nil, err
		}
		closing := p.peek()
		if closing.kind != tokenRightParen {
			return nil, p.syntaxError(closing, "expected closing parenthesis")
		}
		p.take()
		expression.Start = intPointer(start)
		expression.End = intPointer(closing.end)
		return expression, nil
	}
	return p.parsePredicate()
}

func (p *parser) parseField() (oqlField, error) {
	first := p.peek()
	if first.kind != tokenIdentifier && first.kind != tokenQuotedIdentifier {
		if first.kind == tokenString {
			return oqlField{}, p.syntaxError(first, "expected a field name; single quotes delimit string values")
		}
		return oqlField{}, p.syntaxError(first, "expected a field name")
	}
	if first.kind == tokenIdentifier && isReservedWord(first.text) {
		return oqlField{}, p.syntaxError(first, fmt.Sprintf("expected a field name, found keyword %s", strings.ToUpper(first.text)))
	}
	p.take()
	name := first.text
	if first.kind == tokenIdentifier {
		name = strings.ToLower(name)
	}
	if p.peek().kind != tokenDot {
		switch name {
		case "id", "name", "marker":
			field := name
			if name == "marker" {
				field = "markers"
			}
			return oqlField{name: name, field: field, start: first.start, end: first.end}, nil
		case "started_at":
			return oqlField{name: name, field: "startedAt", start: first.start, end: first.end}, nil
		case "startedat":
			return oqlField{}, fieldDiagnostic(first, "unknown field startedAt; use started_at")
		case "markers":
			return oqlField{}, fieldDiagnostic(first, "unknown field markers; use marker")
		default:
			return oqlField{}, fieldDiagnostic(first, fmt.Sprintf("unknown field %s; supported fields are id, name, started_at, marker, and marker.<key>", first.text))
		}
	}
	dot := p.take()
	key := p.peek()
	if key.kind != tokenIdentifier && key.kind != tokenQuotedIdentifier {
		return oqlField{}, p.syntaxError(key, "expected a marker key after '.'; quote unusual keys with double quotes")
	}
	p.take()
	if name != "marker" {
		return oqlField{}, fieldDiagnostic(token{start: first.start, end: key.end}, fmt.Sprintf("unknown field %s; only marker accepts a key", p.input[first.start:key.end]))
	}
	if dot.start != first.end || key.start != dot.end {
		return oqlField{}, syntaxDiagnostic(first.start, key.end, "marker field references cannot contain whitespace around '.'")
	}
	return oqlField{name: "marker." + key.text, field: "marker." + key.text, key: true, start: first.start, end: key.end}, nil
}

func (p *parser) parsePredicate() (*Expression, error) {
	field, err := p.parseField()
	if err != nil {
		return nil, err
	}
	operator := p.peek()
	negated := false
	if p.isKeyword(operator, "NOT") {
		p.take()
		negated = true
		operator = p.peek()
		if !p.isKeyword(operator, "IN") && !p.isKeyword(operator, "LIKE") && !p.isKeyword(operator, "ILIKE") {
			return nil, p.syntaxError(operator, "expected IN, LIKE, or ILIKE after NOT")
		}
	}
	if operator.kind != tokenIdentifier && operator.kind != tokenOperator {
		return nil, p.syntaxError(operator, "expected a comparison operator")
	}
	p.take()

	text := strings.ToUpper(operator.text)
	if text == "<>" || text == "!=" {
		return nil, p.syntaxError(operator, "inequality is not supported; use NOT (field = 'value')")
	}
	if text == "IS" {
		return p.parseNullCheck(field, operator)
	}
	structuredOperator, supported := oqlOperator(field, text)
	if !supported {
		return nil, &QueryError{Diagnostics: []Diagnostic{{
			Code:    "unsupported_operator",
			Message: fmt.Sprintf("%s is not supported for %s; supported operators: %s", text, field.name, supportedOQLOperators(field)),
			Start:   intPointer(operator.start),
			End:     intPointer(operator.end),
		}}}
	}
	expression := &Expression{Kind: "comparison", Field: field.field, Operator: structuredOperator, Start: intPointer(field.start)}
	if text == "IN" {
		values, end, err := p.parseValues()
		if err != nil {
			return nil, err
		}
		expression.Value, _ = json.Marshal(values)
		expression.End = intPointer(end)
	} else {
		var value token
		if field.name == "started_at" {
			value, err = p.parseTimestampValue()
		} else {
			value, err = p.parseValue()
		}
		if err != nil {
			return nil, err
		}
		expression.Value, _ = json.Marshal(value.text)
		expression.End = intPointer(value.end)
	}
	if negated {
		return &Expression{Kind: "not", Child: expression, Start: expression.Start, End: expression.End}, nil
	}
	return expression, nil
}

func (p *parser) parseTimestampValue() (token, error) {
	if !p.isKeyword(p.peek(), "NOW") {
		return p.parseValue()
	}
	start := p.take().start
	if p.peek().kind != tokenLeftParen {
		return token{}, p.syntaxError(p.peek(), "NOW must be followed by ()")
	}
	p.take()
	if p.peek().kind != tokenRightParen {
		return token{}, p.syntaxError(p.peek(), "NOW takes no arguments")
	}
	end := p.take().end
	value := p.now
	p.relative = true
	if p.peek().kind == tokenOperator && p.peek().text == "-" {
		p.take()
		if !p.isKeyword(p.peek(), "INTERVAL") {
			return token{}, p.syntaxError(p.peek(), "expected INTERVAL after NOW() -")
		}
		p.take()
		interval := p.peek()
		if interval.kind != tokenString {
			return token{}, p.syntaxError(interval, "INTERVAL must be a single-quoted duration such as '7 days'")
		}
		p.take()
		duration, err := parseRelativeInterval(interval.text)
		if err != nil {
			return token{}, &QueryError{Diagnostics: []Diagnostic{{
				Code: "invalid_interval", Message: err.Error(),
				Start: intPointer(interval.start), End: intPointer(interval.end),
			}}}
		}
		value = value.Add(-duration)
		end = interval.end
	}
	return token{kind: tokenString, text: value.UTC().Format(time.RFC3339Nano), start: start, end: end}, nil
}

func parseRelativeInterval(value string) (time.Duration, error) {
	parts := strings.Fields(strings.ToLower(value))
	if len(parts) != 2 {
		return 0, fmt.Errorf("INTERVAL must contain an integer and a unit (minutes, hours, days, or weeks)")
	}
	amount, err := strconv.Atoi(parts[0])
	if err != nil || amount < 1 {
		return 0, fmt.Errorf("INTERVAL amount must be a positive integer")
	}
	var unit time.Duration
	switch parts[1] {
	case "minute", "minutes":
		unit = time.Minute
	case "hour", "hours":
		unit = time.Hour
	case "day", "days":
		unit = 24 * time.Hour
	case "week", "weeks":
		unit = 7 * 24 * time.Hour
	default:
		return 0, fmt.Errorf("INTERVAL unit must be minutes, hours, days, or weeks")
	}
	if amount > int((3650*24*time.Hour)/unit) {
		return 0, fmt.Errorf("INTERVAL cannot exceed 10 years")
	}
	return time.Duration(amount) * unit, nil
}

func (p *parser) parseNullCheck(field oqlField, operator token) (*Expression, error) {
	negated := false
	if p.isKeyword(p.peek(), "NOT") {
		p.take()
		negated = true
	}
	null := p.peek()
	if !p.isKeyword(null, "NULL") {
		return nil, p.syntaxError(null, "expected NULL after IS")
	}
	p.take()
	if !field.key {
		return nil, &QueryError{Diagnostics: []Diagnostic{{
			Code:    "unsupported_operator",
			Message: fmt.Sprintf("IS NULL is not supported for %s; supported operators: %s", field.name, supportedOQLOperators(field)),
			Start:   intPointer(operator.start),
			End:     intPointer(null.end),
		}}}
	}
	expression := &Expression{Kind: "comparison", Field: field.field, Operator: "exists", Start: intPointer(field.start), End: intPointer(null.end)}
	if negated {
		return expression, nil
	}
	return &Expression{Kind: "not", Child: expression, Start: expression.Start, End: expression.End}, nil
}

func oqlOperator(field oqlField, operator string) (string, bool) {
	operators := map[string]map[string]string{
		"id":         {"=": "eq", "IN": "in"},
		"name":       {"=": "eq", "LIKE": "like", "ILIKE": "ilike"},
		"started_at": {"=": "eq", ">": "gt", ">=": "gte", "<": "lt", "<=": "lte"},
		"marker":     {"=": "has", "IN": "in"},
		"marker.key": {"=": "eq", "IN": "in"},
	}
	name := field.name
	if field.key {
		name = "marker.key"
	}
	result, found := operators[name][operator]
	return result, found
}

func supportedOQLOperators(field oqlField) string {
	switch {
	case field.key:
		return "=, IN, NOT IN, IS NULL, IS NOT NULL"
	case field.name == "id" || field.name == "marker":
		return "=, IN, NOT IN"
	case field.name == "name":
		return "=, LIKE, NOT LIKE, ILIKE, NOT ILIKE"
	default:
		return "=, >, >=, <, <="
	}
}

func (p *parser) parseValues() ([]string, int, error) {
	if p.peek().kind != tokenLeftParen {
		return nil, 0, p.syntaxError(p.peek(), "IN requires a parenthesized list of string values")
	}
	p.take()
	values := make([]string, 0, 2)
	for {
		value, err := p.parseValue()
		if err != nil {
			return nil, 0, err
		}
		values = append(values, value.text)
		if p.peek().kind != tokenComma {
			break
		}
		p.take()
	}
	closing := p.peek()
	if closing.kind != tokenRightParen {
		return nil, 0, p.syntaxError(closing, "expected closing parenthesis after IN values")
	}
	p.take()
	return values, closing.end, nil
}

func (p *parser) parseValue() (token, error) {
	value := p.peek()
	switch value.kind {
	case tokenString:
		p.take()
		return value, nil
	case tokenQuotedIdentifier:
		return token{}, p.syntaxError(value, "string values use single quotes; double quotes delimit identifiers")
	case tokenIdentifier:
		return token{}, p.syntaxError(value, "values must be single-quoted strings")
	default:
		return token{}, p.syntaxError(value, "expected a single-quoted string value")
	}
}

func isReservedWord(value string) bool {
	switch strings.ToUpper(value) {
	case "AND", "OR", "NOT", "IN", "LIKE", "ILIKE", "IS", "NULL", "WHERE", "SELECT", "ORDER", "BY", "LIMIT", "ASC", "DESC", "NOW", "INTERVAL":
		return true
	default:
		return false
	}
}

func fieldDiagnostic(current token, message string) error {
	return &QueryError{Diagnostics: []Diagnostic{{
		Code:    "unknown_field",
		Message: message,
		Start:   intPointer(current.start),
		End:     intPointer(current.end),
	}}}
}

func group(kind string, children []*Expression) *Expression {
	return &Expression{Kind: kind, Children: children, Start: children[0].Start, End: children[len(children)-1].End}
}

func (p *parser) peek() token {
	return p.tokens[p.index]
}

func (p *parser) take() token {
	current := p.peek()
	p.index++
	return current
}

func (p *parser) isKeyword(current token, keyword string) bool {
	return current.kind == tokenIdentifier && strings.EqualFold(current.text, keyword)
}

func (p *parser) syntaxError(current token, message string) error {
	return syntaxDiagnostic(current.start, current.end, message)
}

func syntaxDiagnostic(start, end int, message string) error {
	return &QueryError{Diagnostics: []Diagnostic{{
		Code:    "syntax_error",
		Message: message,
		Start:   intPointer(start),
		End:     intPointer(end),
	}}}
}

func intPointer(value int) *int {
	return &value
}

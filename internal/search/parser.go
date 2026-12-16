package search

import (
	"encoding/json"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"
)

type tokenKind int

const (
	tokenEOF tokenKind = iota
	tokenIdentifier
	tokenString
	tokenOperator
	tokenLeftParen
	tokenRightParen
	tokenComma
)

type token struct {
	kind  tokenKind
	text  string
	start int
	end   int
}

type parser struct {
	input  string
	tokens []token
	index  int
}

func Parse(scope, input string) (*Query, error) {
	if len(input) > MaximumOQLSize {
		return nil, queryError("query_too_large", fmt.Sprintf("OQL input exceeds the %d byte limit", MaximumOQLSize), nil)
	}
	if scope != ScopeRuns {
		return nil, queryError("unknown_scope", fmt.Sprintf("unsupported search scope %q", scope), nil)
	}
	tokens, err := lex(input)
	if err != nil {
		return nil, err
	}
	p := parser{input: input, tokens: tokens}
	var expression *Expression
	if p.peek().kind != tokenEOF {
		expression, err = p.parseOr()
		if err != nil {
			return nil, err
		}
	}
	if p.peek().kind != tokenEOF {
		return nil, p.syntaxError(p.peek(), "unexpected input after expression")
	}
	query, err := Validate(&Query{Version: QueryVersion, Scope: scope, Predicate: expression})
	if err != nil {
		return nil, err
	}
	return query, nil
}

func lex(input string) ([]token, error) {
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
			if position < len(input) && input[position] == '.' {
				position++
				if position == len(input) || !isIdentifierStart(input[position]) {
					return nil, syntaxDiagnostic(start, position, "field suffix must be an identifier")
				}
				position++
				for position < len(input) && isIdentifierPart(input[position]) {
					position++
				}
			}
			tokens = append(tokens, token{kind: tokenIdentifier, text: input[start:position], start: start, end: position})
		case input[position] == '"':
			position++
			var value strings.Builder
			closed := false
			for position < len(input) {
				current := input[position]
				position++
				if current == '"' {
					closed = true
					break
				}
				if current == '\\' {
					if position == len(input) {
						return nil, syntaxDiagnostic(start, len(input), "unterminated escape sequence")
					}
					escaped := input[position]
					position++
					switch escaped {
					case '"', '\\':
						value.WriteByte(escaped)
					case 'n':
						value.WriteByte('\n')
					case 'r':
						value.WriteByte('\r')
					case 't':
						value.WriteByte('\t')
					default:
						return nil, syntaxDiagnostic(position-2, position, fmt.Sprintf("unsupported escape sequence \\%c", escaped))
					}
					continue
				}
				if current < 0x20 {
					return nil, syntaxDiagnostic(position-1, position, "control characters must be escaped in string literals")
				}
				value.WriteByte(current)
			}
			if !closed {
				return nil, syntaxDiagnostic(start, len(input), "unterminated string literal")
			}
			tokens = append(tokens, token{kind: tokenString, text: value.String(), start: start, end: position})
		case input[position] == '(':
			position++
			tokens = append(tokens, token{kind: tokenLeftParen, text: "(", start: start, end: position})
		case input[position] == ')':
			position++
			tokens = append(tokens, token{kind: tokenRightParen, text: ")", start: start, end: position})
		case input[position] == ',':
			position++
			tokens = append(tokens, token{kind: tokenComma, text: ",", start: start, end: position})
		case input[position] == '=' || input[position] == '<' || input[position] == '>':
			position++
			if position < len(input) && (input[position] == '=' || (input[start] == '<' && input[position] == '>')) {
				position++
			}
			tokens = append(tokens, token{kind: tokenOperator, text: input[start:position], start: start, end: position})
		default:
			return nil, syntaxDiagnostic(start, start+size, fmt.Sprintf("unexpected character %q", r))
		}
	}
	tokens = append(tokens, token{kind: tokenEOF, start: len(input), end: len(input)})
	return tokens, nil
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
	return p.parseComparison()
}

func (p *parser) parseComparison() (*Expression, error) {
	field := p.peek()
	if field.kind != tokenIdentifier {
		return nil, p.syntaxError(field, "expected a field name")
	}
	p.take()
	operatorToken := p.peek()
	if operatorToken.kind != tokenIdentifier && operatorToken.kind != tokenOperator {
		return nil, p.syntaxError(operatorToken, "expected a comparison operator")
	}
	p.take()
	operator := strings.ToLower(operatorToken.text)
	switch operator {
	case "=":
		operator = "eq"
	case ">":
		operator = "gt"
	case ">=":
		operator = "gte"
	case "<":
		operator = "lt"
	case "<=":
		operator = "lte"
	}
	expression := &Expression{Kind: "comparison", Field: field.text, Operator: operator, Start: intPointer(field.start)}

	switch operator {
	case "exists":
		expression.End = intPointer(operatorToken.end)
		return expression, nil
	case "in":
		if p.peek().kind != tokenLeftParen {
			return nil, p.syntaxError(p.peek(), "IN requires a parenthesized list of strings")
		}
		p.take()
		values := make([]string, 0, 2)
		for {
			value := p.peek()
			if value.kind != tokenString {
				return nil, p.syntaxError(value, "IN list items must be quoted strings")
			}
			p.take()
			values = append(values, value.text)
			if p.peek().kind != tokenComma {
				break
			}
			p.take()
		}
		closing := p.peek()
		if closing.kind != tokenRightParen {
			return nil, p.syntaxError(closing, "expected closing parenthesis after IN values")
		}
		p.take()
		raw, _ := json.Marshal(values)
		expression.Value = raw
		expression.End = intPointer(closing.end)
		return expression, nil
	}

	value := p.peek()
	if value.kind != tokenString {
		return nil, p.syntaxError(value, "comparison values must be quoted strings")
	}
	p.take()
	raw, _ := json.Marshal(value.text)
	expression.Value = raw
	expression.End = intPointer(value.end)
	return expression, nil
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

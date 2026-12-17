package search

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

func Validate(query *Query) (*Query, error) {
	if query == nil {
		return nil, queryError("missing_query", "query is required", nil)
	}
	if query.Version != QueryVersion {
		return nil, queryError("unsupported_version", fmt.Sprintf("unsupported query version %d", query.Version), nil)
	}
	if query.Scope != ScopeRuns {
		return nil, queryError("unknown_scope", fmt.Sprintf("unsupported search scope %q", query.Scope), nil)
	}
	normalized := &Query{Version: QueryVersion, Scope: query.Scope}
	if query.Predicate == nil {
		return normalized, nil
	}
	nodes := 0
	predicate, err := normalizeExpression(query.Predicate, 1, &nodes)
	if err != nil {
		return nil, err
	}
	normalized.Predicate = predicate
	return normalized, nil
}

func normalizeExpression(expression *Expression, depth int, nodes *int) (*Expression, error) {
	if expression == nil {
		return nil, queryError("invalid_expression", "expression cannot be null", nil)
	}
	*nodes++
	if *nodes > MaximumNodes {
		return nil, queryError("query_too_complex", fmt.Sprintf("query exceeds the %d node limit", MaximumNodes), expression)
	}
	if depth > MaximumDepth {
		return nil, queryError("query_too_complex", fmt.Sprintf("query exceeds the %d expression depth limit", MaximumDepth), expression)
	}

	normalized := &Expression{Kind: expression.Kind, Start: expression.Start, End: expression.End}
	switch expression.Kind {
	case "and", "or":
		if len(expression.Children) == 0 {
			return nil, queryError("empty_group", "AND and OR groups must contain at least one child", expression)
		}
		if expression.Child != nil || expression.Field != "" || expression.Operator != "" || len(expression.Value) != 0 {
			return nil, queryError("invalid_expression", "boolean groups may only contain children", expression)
		}
		normalized.Children = make([]*Expression, 0, len(expression.Children))
		for _, child := range expression.Children {
			result, err := normalizeExpression(child, depth+1, nodes)
			if err != nil {
				return nil, err
			}
			normalized.Children = append(normalized.Children, result)
		}
		return normalized, nil
	case "not":
		if expression.Child == nil || len(expression.Children) != 0 || expression.Field != "" || expression.Operator != "" || len(expression.Value) != 0 {
			return nil, queryError("invalid_expression", "NOT must contain exactly one child", expression)
		}
		child, err := normalizeExpression(expression.Child, depth+1, nodes)
		if err != nil {
			return nil, err
		}
		normalized.Child = child
		return normalized, nil
	case "comparison":
		if expression.Child != nil || len(expression.Children) != 0 {
			return nil, queryError("invalid_expression", "comparisons cannot contain child expressions", expression)
		}
		return normalizeComparison(expression, normalized)
	default:
		return nil, queryError("invalid_expression", fmt.Sprintf("unknown expression kind %q", expression.Kind), expression)
	}
}

func normalizeComparison(expression, normalized *Expression) (*Expression, error) {
	field := expression.Field
	operator := strings.ToLower(expression.Operator)
	if field == "" {
		return nil, queryError("invalid_field", "field is required", expression)
	}
	fieldDescription, found := resolveField(field)
	if !found {
		return nil, queryError("unknown_field", fmt.Sprintf("unsupported field %q", field), expression)
	}
	if strings.ContainsRune(field, '\x00') {
		return nil, queryError("invalid_field", "field names cannot contain null characters", expression)
	}
	if strings.HasPrefix(field, "marker.") && len(strings.TrimPrefix(field, "marker.")) > MaximumLiteral {
		return nil, queryError("literal_too_long", fmt.Sprintf("marker keys must be at most %d bytes", MaximumLiteral), expression)
	}
	if !fieldSupportsOperator(fieldDescription, operator) {
		return nil, queryError("unsupported_operator", fmt.Sprintf("operator %q is not supported for field %q", expression.Operator, field), expression)
	}
	normalized.Field = field
	normalized.Operator = operator

	if operator == "exists" {
		if len(bytes.TrimSpace(expression.Value)) != 0 {
			return nil, queryError("invalid_arity", "EXISTS does not accept a value", expression)
		}
		return normalized, nil
	}
	if len(bytes.TrimSpace(expression.Value)) == 0 {
		return nil, queryError("invalid_operand", "comparison value is required", expression)
	}

	if operator == "in" {
		var rawValues []json.RawMessage
		if err := json.Unmarshal(expression.Value, &rawValues); err != nil || rawValues == nil {
			return nil, queryError("invalid_operand", "IN requires an array of strings", expression)
		}
		if len(rawValues) == 0 || len(rawValues) > MaximumInItems {
			return nil, queryError("invalid_operand", fmt.Sprintf("IN requires between 1 and %d values", MaximumInItems), expression)
		}
		values := make([]string, 0, len(rawValues))
		for _, rawValue := range rawValues {
			value, err := stringValue(rawValue)
			if err != nil {
				return nil, queryError("invalid_operand", "IN requires an array of strings", expression)
			}
			values = append(values, value)
		}
		for _, value := range values {
			if len(value) > MaximumLiteral {
				return nil, queryError("literal_too_long", fmt.Sprintf("string values must be at most %d bytes", MaximumLiteral), expression)
			}
			if strings.ContainsRune(value, '\x00') {
				return nil, queryError("invalid_operand", "string values cannot contain null characters", expression)
			}
		}
		normalized.Value, _ = json.Marshal(values)
		return normalized, nil
	}

	value, err := stringValue(expression.Value)
	if err != nil {
		return nil, queryError("invalid_operand", "comparison requires a string value", expression)
	}
	if len(value) > MaximumLiteral {
		return nil, queryError("literal_too_long", fmt.Sprintf("string values must be at most %d bytes", MaximumLiteral), expression)
	}
	if strings.ContainsRune(value, '\x00') {
		return nil, queryError("invalid_operand", "string values cannot contain null characters", expression)
	}
	if operator == "like" || operator == "ilike" {
		if err := validateLikePattern(value); err != nil {
			return nil, queryError("invalid_pattern", err.Error(), expression)
		}
	}
	if field == "startedAt" {
		parsed, err := time.Parse(time.RFC3339Nano, value)
		if err != nil {
			return nil, queryError("invalid_timestamp", "startedAt values must be RFC3339 timestamps with an explicit UTC offset", expression)
		}
		value = parsed.UTC().Format(time.RFC3339Nano)
	}
	normalized.Value, _ = json.Marshal(value)
	return normalized, nil
}

func fieldSupportsOperator(field FieldDescription, operator string) bool {
	for _, supported := range field.Operators {
		if supported == operator {
			return true
		}
	}
	return false
}

func validateLikePattern(pattern string) error {
	for index := 0; index < len(pattern); index++ {
		if pattern[index] != '\\' {
			continue
		}
		if index+1 == len(pattern) {
			return fmt.Errorf("LIKE patterns cannot end with an unescaped backslash")
		}
		index++
	}
	return nil
}

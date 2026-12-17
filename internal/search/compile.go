package search

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

func compileExpression(expression *Expression, dialect string) (string, []any, error) {
	switch expression.Kind {
	case "and", "or":
		parts := make([]string, 0, len(expression.Children))
		var arguments []any
		for _, child := range expression.Children {
			sql, args, err := compileExpression(child, dialect)
			if err != nil {
				return "", nil, err
			}
			parts = append(parts, "("+sql+")")
			arguments = append(arguments, args...)
		}
		joiner := " AND "
		if expression.Kind == "or" {
			joiner = " OR "
		}
		return strings.Join(parts, joiner), arguments, nil
	case "not":
		sql, args, err := compileExpression(expression.Child, dialect)
		if err != nil {
			return "", nil, err
		}
		return "NOT (" + sql + ")", args, nil
	case "comparison":
		return compileComparison(expression, dialect)
	default:
		return "", nil, fmt.Errorf("unsupported expression kind %q", expression.Kind)
	}
}

func compileComparison(expression *Expression, dialect string) (string, []any, error) {
	field := expression.Field
	operator := expression.Operator
	if strings.HasPrefix(field, "marker.") {
		key := strings.TrimPrefix(field, "marker.")
		keySQL, keyArguments := markerKeyCondition(dialect, key)
		switch operator {
		case "exists":
			return "EXISTS (SELECT 1 FROM run_markers AS marker_filter WHERE marker_filter.run_id = runs.id AND " + keySQL + ")", keyArguments, nil
		case "eq":
			value, err := stringValue(expression.Value)
			valueSQL, valueArguments := markerValueCondition(dialect, value)
			return "EXISTS (SELECT 1 FROM run_markers AS marker_filter WHERE marker_filter.run_id = runs.id AND " + keySQL + " AND " + valueSQL + ")", append(keyArguments, valueArguments...), err
		case "in":
			values, err := stringValues(expression.Value)
			if err != nil {
				return "", nil, err
			}
			conditions := make([]string, 0, len(values))
			arguments := append([]any(nil), keyArguments...)
			for _, value := range values {
				valueSQL, valueArguments := markerValueCondition(dialect, value)
				conditions = append(conditions, "("+valueSQL+")")
				arguments = append(arguments, valueArguments...)
			}
			return "EXISTS (SELECT 1 FROM run_markers AS marker_filter WHERE marker_filter.run_id = runs.id AND " + keySQL + " AND (" + strings.Join(conditions, " OR ") + "))", arguments, nil
		}
	}

	if field == "markers" && operator == "in" {
		values, err := stringValues(expression.Value)
		if err != nil {
			return "", nil, err
		}
		conditions := make([]string, 0, len(values))
		arguments := make([]any, 0, len(values)*2+2)
		for _, value := range values {
			keySQL, keyArguments := markerKeyCondition(dialect, value)
			conditions = append(conditions, "("+keySQL+")")
			arguments = append(arguments, keyArguments...)
		}
		valueSQL, valueArguments := markerValueCondition(dialect, "")
		return "EXISTS (SELECT 1 FROM run_markers AS marker_filter WHERE marker_filter.run_id = runs.id AND (" + strings.Join(conditions, " OR ") + ") AND " + valueSQL + ")", append(arguments, valueArguments...), nil
	}

	if field == "markers" && operator == "has" {
		value, err := stringValue(expression.Value)
		keySQL, keyArguments := markerKeyCondition(dialect, value)
		valueSQL, valueArguments := markerValueCondition(dialect, "")
		return "EXISTS (SELECT 1 FROM run_markers AS marker_filter WHERE marker_filter.run_id = runs.id AND " + keySQL + " AND " + valueSQL + ")", append(keyArguments, valueArguments...), err
	}

	if operator == "in" {
		values, err := stringValues(expression.Value)
		if err != nil {
			return "", nil, err
		}
		placeholders := strings.TrimSuffix(strings.Repeat("?,", len(values)), ",")
		return "COALESCE(runs.id IN (" + placeholders + "), FALSE)", stringsToAny(values), nil
	}

	value, err := stringValue(expression.Value)
	if err != nil {
		return "", nil, err
	}
	column := ""
	switch field {
	case "id":
		column = "runs.id"
	case "name":
		column = "runs.name"
	case "startedAt":
		column = "runs.started_at"
	default:
		return "", nil, fmt.Errorf("unsupported search field %q", field)
	}

	if field == "name" && operator == "contains" {
		value = strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(value)
		return "COALESCE(LOWER(runs.name) LIKE LOWER(?) ESCAPE '\\', FALSE)", []any{"%" + value + "%"}, nil
	}
	if field == "name" && operator == "like" {
		return "COALESCE(runs.name LIKE ? ESCAPE '\\', FALSE)", []any{value}, nil
	}
	if field == "name" && operator == "ilike" {
		if dialect == "postgres" {
			return "COALESCE(runs.name ILIKE ? ESCAPE '\\', FALSE)", []any{value}, nil
		}
		return "COALESCE(LOWER(runs.name) LIKE LOWER(?) ESCAPE '\\', FALSE)", []any{value}, nil
	}
	if field == "startedAt" {
		timestamp, parseErr := time.Parse(time.RFC3339Nano, value)
		if parseErr != nil {
			return "", nil, fmt.Errorf("parse normalized timestamp: %w", parseErr)
		}
		var sqlOperator string
		switch operator {
		case "eq":
			sqlOperator = "="
		case "gt":
			sqlOperator = ">"
		case "gte":
			sqlOperator = ">="
		case "lt":
			sqlOperator = "<"
		case "lte":
			sqlOperator = "<="
		}
		return "COALESCE(" + column + " " + sqlOperator + " ?, FALSE)", []any{timestamp}, nil
	}

	return "COALESCE(" + column + " = ?, FALSE)", []any{value}, nil
}

func markerKeyCondition(dialect, key string) (string, []any) {
	if dialect == "postgres" {
		return "md5(marker_filter.key) = md5(?) AND marker_filter.key = ?", []any{key, key}
	}
	return "marker_filter.key = ?", []any{key}
}

func markerValueCondition(dialect, value string) (string, []any) {
	if dialect == "postgres" {
		return "md5(marker_filter.value) = md5(?) AND marker_filter.value = ?", []any{value, value}
	}
	return "marker_filter.value = ?", []any{value}
}

func stringValue(raw json.RawMessage) (string, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || raw[0] != '"' {
		return "", fmt.Errorf("operand is not a JSON string")
	}
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return "", fmt.Errorf("decode normalized string operand: %w", err)
	}
	return value, nil
}

func stringValues(raw json.RawMessage) ([]string, error) {
	var values []string
	if err := json.Unmarshal(raw, &values); err != nil {
		return nil, fmt.Errorf("decode normalized string operands: %w", err)
	}
	return values, nil
}

func stringsToAny(values []string) []any {
	arguments := make([]any, len(values))
	for i, value := range values {
		arguments[i] = value
	}
	return arguments
}

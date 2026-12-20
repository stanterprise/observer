package search

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"time"
)

// Population is a saved runs query resolved for aggregation. Membership is defined only by the
// predicate: ORDER BY is ignored and a total-result LIMIT is rejected by ParsePopulation.
type Population struct {
	Query *Query
	// Relative is true when the OQL used a relative time expression resolved against the anchor.
	Relative bool
	// Digest identifies the canonical validated semantic expression, independent of formatting.
	Digest string
}

// ErrPopulationLimit is the diagnostic code returned when a population query uses LIMIT.
const ErrPopulationLimit = "population_limit"

// ParsePopulation parses saved OQL with the Search parser and validator, resolving relative time
// expressions against anchor. A LIMIT clause is rejected because it would sample the population.
func ParsePopulation(scope, oql string, anchor time.Time) (Population, error) {
	query, _, limit, relative, err := parseOQL(scope, oql, anchor.UTC())
	if err != nil {
		return Population{}, err
	}
	if limit != nil {
		return Population{}, queryError(ErrPopulationLimit, "Metrics measure every matching run; remove LIMIT from this Filter", nil)
	}
	encoded, err := json.Marshal(query)
	if err != nil {
		return Population{}, fmt.Errorf("encode population query: %w", err)
	}
	sum := sha256.Sum256(encoded)
	return Population{Query: query, Relative: relative, Digest: hex.EncodeToString(sum[:])}, nil
}

// CompilePredicate compiles a validated query predicate into a parameterized SQL condition over
// the runs table (aliased "runs") for dialect. An empty condition means every run matches.
func CompilePredicate(query *Query, dialect string) (string, []any, error) {
	if query == nil || query.Predicate == nil {
		return "", nil, nil
	}
	normalized, err := Validate(query)
	if err != nil {
		return "", nil, err
	}
	if normalized.Predicate == nil {
		return "", nil, nil
	}
	return compileExpression(normalized.Predicate, dialect)
}

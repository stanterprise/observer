package api

import (
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/stanterprise/observer/internal/metrics"
	m "github.com/stanterprise/observer/internal/models"
	"github.com/stanterprise/observer/internal/repository/postgres"
	"github.com/stanterprise/observer/internal/search"
	"github.com/stanterprise/observer/internal/searchhttp"
)

// MetricFilterError reports a Filter that cannot define a Metric population.
type MetricFilterError struct {
	Message     string
	Diagnostics []search.Diagnostic
}

func (e *MetricFilterError) Error() string { return e.Message }

// FilterIncompatibleError rejects a Filter edit that would break the Metrics referencing it.
type FilterIncompatibleError struct {
	MetricFilterError
	Dependents []postgres.MetricDependency
	Total      int
}

// validateMetricFilter checks that filter defines a population for metricType: the scope must
// match the registry and the OQL must parse as a population (no LIMIT).
func validateMetricFilter(filter m.SavedFilter, metricType string) error {
	definition, ok := metrics.LookupType(metricType)
	if !ok {
		return &MetricFilterError{Message: fmt.Sprintf("unknown metric type %q", metricType)}
	}
	return validatePopulation(definition, filter.Scope, filter.OQL)
}

func validatePopulation(definition metrics.TypeDefinition, scope, oql string) error {
	if scope != definition.Scope {
		return &MetricFilterError{Message: fmt.Sprintf("metric type %s requires a %s filter, not %s", definition.ID, definition.Scope, scope)}
	}
	if _, err := search.ParsePopulation(scope, oql, time.Now()); err != nil {
		var queryErr *search.QueryError
		if errors.As(err, &queryErr) {
			return &MetricFilterError{Message: "filter cannot define a metric population: " + queryErr.Error(), Diagnostics: queryErr.Diagnostics}
		}
		return err
	}
	return nil
}

// validateReferencedFilter rejects a new definition for a Filter that Metrics depend on when it
// is incompatible with any of their types.
func validateReferencedFilter(input postgres.SavedFilterInput, dependents []postgres.MetricDependency, total int) error {
	for _, definition := range metrics.Types() {
		if err := validatePopulation(definition, input.Scope, input.OQL); err != nil {
			var filterErr *MetricFilterError
			if errors.As(err, &filterErr) {
				filterErr.Message = "filter is used by metrics and this change would invalidate them: " + filterErr.Message
				return &FilterIncompatibleError{MetricFilterError: *filterErr, Dependents: dependents, Total: total}
			}
			return err
		}
	}
	return nil
}

type dependencyErrorResponse struct {
	Error       string                      `json:"error"`
	Code        string                      `json:"code"`
	Diagnostics []search.Diagnostic         `json:"diagnostics,omitempty"`
	Dependents  []postgres.MetricDependency `json:"dependents"`
	Total       int                         `json:"totalDependents"`
}

// writeFilterDependencyError writes 409 responses for Filter edits or deletes blocked by Metrics.
func writeFilterDependencyError(w http.ResponseWriter, err error) bool {
	var inUse *postgres.FilterInUseError
	if errors.As(err, &inUse) {
		searchhttp.WriteJSON(w, http.StatusConflict, dependencyErrorResponse{Error: inUse.Error(), Code: "filter_in_use", Dependents: inUse.Dependents, Total: inUse.Total})
		return true
	}
	var incompatible *FilterIncompatibleError
	if errors.As(err, &incompatible) {
		searchhttp.WriteJSON(w, http.StatusConflict, dependencyErrorResponse{
			Error: incompatible.Message, Code: "filter_incompatible_with_metrics",
			Diagnostics: incompatible.Diagnostics, Dependents: incompatible.Dependents, Total: incompatible.Total,
		})
		return true
	}
	return false
}

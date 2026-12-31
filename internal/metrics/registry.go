// Package metrics defines the pure Metrics contract shared by the API and Query: the Metric Type
// registry, measurement windows, observations, threshold policies and grading. It performs no I/O.
package metrics

import "github.com/stanterprise/observer/internal/search"

const (
	TypePassRate       = "pass_rate"
	TypeTotalTestCount = "total_test_count"
	TypeFlakyTestCount = "flaky_test_count"
	TypeFlakyTestRate  = "flaky_test_rate"
	TypeRunDurationAvg = "run_duration_avg"
	TypeRunDurationP95 = "run_duration_p95"

	UnitPercent      = "percent"
	UnitCount        = "count"
	UnitMilliseconds = "milliseconds"

	DirectionHigher = "higher"
	DirectionLower  = "lower"
	DirectionNone   = "none"
)

// TypeDefinition describes one registered calculation. AlgorithmVersion is part of every
// calculation identity; bump it whenever the formula or eligibility semantics change.
type TypeDefinition struct {
	ID               string `json:"id"`
	DisplayName      string `json:"displayName"`
	Description      string `json:"description"`
	Unit             string `json:"unit"`
	Scope            string `json:"scope"`
	DefaultDirection string `json:"defaultDirection"`
	AlgorithmVersion int    `json:"algorithmVersion"`
	// TestBased metrics aggregate logical tests; the others aggregate run durations.
	TestBased bool `json:"-"`
}

var registry = []TypeDefinition{
	{
		ID: TypePassRate, DisplayName: "Pass rate", Unit: UnitPercent, Scope: search.ScopeRuns,
		DefaultDirection: DirectionHigher, AlgorithmVersion: 2, TestBased: true,
		Description: "Eventually successful logical tests (PASSED or FLAKY) divided by tests with a terminal outcome (PASSED, FLAKY, FAILED, BROKEN, TIMEDOUT), as a percentage.",
	},
	{
		ID: TypeTotalTestCount, DisplayName: "Total test executions", Unit: UnitCount, Scope: search.ScopeRuns,
		DefaultDirection: DirectionNone, AlgorithmVersion: 3, TestBased: true,
		Description: "Logical test executions in eligible finalized runs, including skipped tests but excluding planned NOT_RUN and still-running tests. Retries are not counted separately.",
	},
	{
		ID: TypeFlakyTestCount, DisplayName: "Flaky test executions", Unit: UnitCount, Scope: search.ScopeRuns,
		DefaultDirection: DirectionLower, AlgorithmVersion: 2, TestBased: true,
		Description: "Logical test executions that Observer classifies as FLAKY.",
	},
	{
		ID: TypeFlakyTestRate, DisplayName: "Flaky test rate", Unit: UnitPercent, Scope: search.ScopeRuns,
		DefaultDirection: DirectionLower, AlgorithmVersion: 2, TestBased: true,
		Description: "FLAKY logical tests divided by tests with a terminal outcome, as a percentage.",
	},
	{
		ID: TypeRunDurationAvg, DisplayName: "Mean run duration", Unit: UnitMilliseconds, Scope: search.ScopeRuns,
		DefaultDirection: DirectionLower, AlgorithmVersion: 2,
		Description: "Mean wall-clock duration (finish minus start) of eligible finalized runs.",
	},
	{
		ID: TypeRunDurationP95, DisplayName: "P95 run duration", Unit: UnitMilliseconds, Scope: search.ScopeRuns,
		DefaultDirection: DirectionLower, AlgorithmVersion: 2,
		Description: "Continuous 95th percentile (linear interpolation, PostgreSQL percentile_cont) of wall-clock durations of eligible finalized runs.",
	},
}

// Types returns the registered Metric Types in display order.
func Types() []TypeDefinition {
	return append([]TypeDefinition(nil), registry...)
}

// LookupType returns the registered definition of id.
func LookupType(id string) (TypeDefinition, bool) {
	for _, definition := range registry {
		if definition.ID == id {
			return definition, true
		}
	}
	return TypeDefinition{}, false
}

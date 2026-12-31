package metrics

const (
	ObservationOK     = "ok"
	ObservationNoData = "no_data"
)

// Stats are the additive sufficient statistics produced by one aggregation over a population.
// DurationP95Ms is the exact percentile of the same population and is never merged across buckets.
type Stats struct {
	MatchedRuns     int64    `json:"matchedRuns"`
	TotalTests      int64    `json:"totalTests"`
	OutcomeTests    int64    `json:"outcomeTests"`
	SuccessfulTests int64    `json:"successfulTests"`
	FlakyTests      int64    `json:"flakyTests"`
	DurationCount   int64    `json:"durationCount"`
	DurationSumMs   float64  `json:"durationSumMs"`
	DurationP95Ms   *float64 `json:"durationP95Ms,omitempty"`
}

// Observation is a raw metric value with its supporting counts. Value is unrounded.
type Observation struct {
	Status string   `json:"status"`
	Value  *float64 `json:"value"`
	// SampleCount is the number of observations behind Value: measured buckets for the summary,
	// otherwise the outcome denominator for rates and flaky counts, logical tests for total count,
	// or valid run durations for duration types.
	SampleCount int64 `json:"sampleCount"`
	// MatchedRunCount is the number of eligible finalized runs matched by the Filter in the interval.
	MatchedRunCount int64    `json:"matchedRunCount"`
	Numerator       *float64 `json:"numerator,omitempty"`
	Denominator     *float64 `json:"denominator,omitempty"`
}

func float(v float64) *float64 { return &v }

// Observe derives the observation of metricType from stats.
func Observe(metricType string, stats Stats) Observation {
	observation := Observation{Status: ObservationNoData, MatchedRunCount: stats.MatchedRuns}
	rate := func(numerator int64) {
		observation.SampleCount = stats.OutcomeTests
		observation.Numerator = float(float64(numerator))
		observation.Denominator = float(float64(stats.OutcomeTests))
		if stats.OutcomeTests > 0 {
			observation.Status = ObservationOK
			observation.Value = float(float64(numerator) * 100 / float64(stats.OutcomeTests))
		}
	}
	switch metricType {
	case TypePassRate:
		rate(stats.SuccessfulTests)
	case TypeFlakyTestRate:
		rate(stats.FlakyTests)
	case TypeTotalTestCount:
		observation.SampleCount = stats.TotalTests
		observation.Value = float(float64(stats.TotalTests))
		if stats.TotalTests > 0 {
			observation.Status = ObservationOK
		}
	case TypeFlakyTestCount:
		observation.SampleCount = stats.OutcomeTests
		observation.Value = float(float64(stats.FlakyTests))
		if stats.OutcomeTests > 0 {
			observation.Status = ObservationOK
		}
	case TypeRunDurationAvg:
		observation.SampleCount = stats.DurationCount
		if stats.DurationCount > 0 {
			observation.Status = ObservationOK
			observation.Numerator = float(stats.DurationSumMs)
			observation.Denominator = float(float64(stats.DurationCount))
			observation.Value = float(stats.DurationSumMs / float64(stats.DurationCount))
		}
	case TypeRunDurationP95:
		observation.SampleCount = stats.DurationCount
		if stats.DurationCount > 0 && stats.DurationP95Ms != nil {
			observation.Status = ObservationOK
			observation.Value = float(*stats.DurationP95Ms)
		}
	}
	return observation
}

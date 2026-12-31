package metrics

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"time"
)

// MetricSnapshot is the calculation-relevant part of a Metric definition resolved by the API.
type MetricSnapshot struct {
	ID                  string `json:"id"`
	Type                string `json:"type"`
	CalculationRevision int    `json:"calculationRevision"`
}

// FilterSnapshot is the saved Filter definition resolved by the API at admission.
type FilterSnapshot struct {
	ID    string `json:"id"`
	Scope string `json:"scope"`
	OQL   string `json:"oql"`
}

// EvaluationRequest is the typed internal request sent by the API to Query. It carries a
// server-resolved configuration snapshot, never SQL.
type EvaluationRequest struct {
	Metric     MetricSnapshot     `json:"metric"`
	Filter     FilterSnapshot     `json:"filter"`
	Window     WindowRequest      `json:"window"`
	Anchor     *time.Time         `json:"anchor,omitempty"`
	Thresholds []ThresholdVersion `json:"thresholds"`
	// Refresh asks Query to recalculate a usable cached result now (subject to admission).
	Refresh bool `json:"refresh,omitempty"`
}

// BucketStats are the sufficient statistics of one series bucket.
type BucketStats struct {
	Start time.Time `json:"start"`
	End   time.Time `json:"end"`
	Stats Stats     `json:"stats"`
}

// Result is the raw cached calculation: statistics for each bucket.
type Result struct {
	Series []BucketStats `json:"series"`
}

// Identity is the server-derived calculation identity of a cached result. Threshold policies,
// names, sort order and Project placement are deliberately excluded.
type Identity struct {
	MetricID            string    `json:"metricId"`
	CalculationRevision int       `json:"calculationRevision"`
	Type                string    `json:"type"`
	AlgorithmVersion    int       `json:"algorithmVersion"`
	FilterScope         string    `json:"filterScope"`
	PopulationDigest    string    `json:"populationDigest"`
	WindowStart         time.Time `json:"windowStart"`
	WindowEnd           time.Time `json:"windowEnd"`
	Cutoff              time.Time `json:"cutoff"`
	Resolution          string    `json:"resolution"`
	// Anchor is set only when the window is open or the Filter uses relative time.
	Anchor *time.Time `json:"anchor,omitempty"`
}

// Key returns the deterministic cache key of identity.
func (identity Identity) Key() string {
	encoded, _ := json.Marshal(identity)
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:])
}

const (
	CalculationReady      = "ready"
	CalculationRefreshing = "refreshing"
	CalculationPending    = "pending"
	CalculationError      = "error"

	FreshnessFresh = "fresh"
	FreshnessStale = "stale"
)

// Calculation describes how the returned result was obtained, independent of data and grade.
type Calculation struct {
	State             string     `json:"state"`
	Freshness         string     `json:"freshness,omitempty"`
	CalculatedAt      *time.Time `json:"calculatedAt,omitempty"`
	FreshUntil        *time.Time `json:"freshUntil,omitempty"`
	UsableUntil       *time.Time `json:"usableUntil,omitempty"`
	RetryAfterSeconds int        `json:"retryAfterSeconds,omitempty"`
	Error             string     `json:"error,omitempty"`
}

// GradedObservation is an observation with its evaluation.
type GradedObservation struct {
	Observation
	Evaluation Evaluation `json:"evaluation"`
}

// SeriesPoint is one graded bucket.
type SeriesPoint struct {
	Start time.Time `json:"start"`
	End   time.Time `json:"end"`
	GradedObservation
}

// EvaluationResponse is returned by Query and relayed by the API.
type EvaluationResponse struct {
	MetricID            string             `json:"metricId"`
	Type                string             `json:"type"`
	Unit                string             `json:"unit"`
	CalculationRevision int                `json:"calculationRevision"`
	AlgorithmVersion    int                `json:"algorithmVersion"`
	Window              Window             `json:"window"`
	RelativeFilter      bool               `json:"relativeFilter"`
	Calculation         Calculation        `json:"calculation"`
	Summary             *GradedObservation `json:"summary,omitempty"`
	Series              []SeriesPoint      `json:"series,omitempty"`
	Thresholds          []ThresholdSegment `json:"thresholds"`
}

// Build grades each bucket at its end and the mean of measured buckets at the window cutoff.
func Build(definition TypeDefinition, result Result, thresholds []ThresholdVersion, window Window) (*GradedObservation, []SeriesPoint) {
	summaryObservation := Observation{Status: ObservationNoData}
	var sum float64
	series := make([]SeriesPoint, 0, len(result.Series))
	for _, bucket := range result.Series {
		observation := Observe(definition.ID, bucket.Stats)
		summaryObservation.MatchedRunCount += observation.MatchedRunCount
		if observation.Status == ObservationOK && observation.Value != nil {
			summaryObservation.SampleCount++
			sum += *observation.Value
		}
		series = append(series, SeriesPoint{
			Start: bucket.Start, End: bucket.End,
			GradedObservation: GradedObservation{Observation: observation, Evaluation: Grade(observation, thresholds, bucket.End)},
		})
	}
	if summaryObservation.SampleCount > 0 {
		summaryObservation.Status = ObservationOK
		summaryObservation.Value = float(sum / float64(summaryObservation.SampleCount))
	}
	summary := &GradedObservation{Observation: summaryObservation, Evaluation: Grade(summaryObservation, thresholds, window.Cutoff)}
	return summary, series
}

package metrics

import (
	"math"
	"time"
)

const (
	GradeA = "A"
	GradeB = "B"
	GradeC = "C"
	GradeD = "D"

	StateGood    = "good"
	StateOkay    = "okay"
	StateDanger  = "danger"
	StateBad     = "bad"
	StateUnrated = "unrated"
	StateNoData  = "no_data"
)

// ThresholdVersion is one immutable threshold policy. It applies from EffectiveFrom until the
// EffectiveFrom of the next version. A is the good cutoff, B okay and C danger; values beyond C
// grade D. Disabled versions carry no cutoffs.
type ThresholdVersion struct {
	ID            string    `json:"id"`
	Sequence      int       `json:"sequence"`
	EffectiveFrom time.Time `json:"effectiveFrom"`
	Disabled      bool      `json:"disabled"`
	Direction     string    `json:"direction,omitempty"`
	A             *float64  `json:"a,omitempty"`
	B             *float64  `json:"b,omitempty"`
	C             *float64  `json:"c,omitempty"`
	CreatedAt     time.Time `json:"createdAt"`
}

// ThresholdInput is a request to append a threshold version.
type ThresholdInput struct {
	Disabled  bool     `json:"disabled"`
	Direction string   `json:"direction,omitempty"`
	A         *float64 `json:"a,omitempty"`
	B         *float64 `json:"b,omitempty"`
	C         *float64 `json:"c,omitempty"`
	// ExpectedSequence, when set, must equal the current latest sequence (0 for none).
	ExpectedSequence *int `json:"expectedSequence,omitempty"`
	// EffectiveFrom, when set, is when the policy takes effect instead of now. It may be in the
	// future but must be after the latest version's effective time.
	EffectiveFrom *time.Time `json:"effectiveFrom,omitempty"`
}

// ValidateThreshold checks direction, ordering and unit domain of input for definition.
func ValidateThreshold(definition TypeDefinition, input ThresholdInput) error {
	if input.Disabled {
		if input.Direction != "" || input.A != nil || input.B != nil || input.C != nil {
			return invalid("invalid_threshold", "a disabled threshold must not include a direction or cutoffs")
		}
		return nil
	}
	if input.A == nil || input.B == nil || input.C == nil {
		return invalid("invalid_threshold", "thresholds require cutoffs a, b and c")
	}
	cutoffs := []float64{*input.A, *input.B, *input.C}
	for _, value := range cutoffs {
		if math.IsNaN(value) || math.IsInf(value, 0) {
			return invalid("invalid_threshold", "threshold cutoffs must be finite numbers")
		}
		switch definition.Unit {
		case UnitPercent:
			if value < 0 || value > 100 {
				return invalid("invalid_threshold", "percent cutoffs must be between 0 and 100")
			}
		case UnitMilliseconds:
			if value < 0 {
				return invalid("invalid_threshold", "duration cutoffs must not be negative")
			}
		case UnitCount:
			if value < 0 || value != math.Trunc(value) {
				return invalid("invalid_threshold", "count cutoffs must be non-negative integers")
			}
		}
	}
	switch input.Direction {
	case DirectionHigher:
		if !(cutoffs[0] > cutoffs[1] && cutoffs[1] > cutoffs[2]) {
			return invalid("invalid_threshold", "higher-is-better cutoffs must satisfy a > b > c")
		}
	case DirectionLower:
		if !(cutoffs[0] < cutoffs[1] && cutoffs[1] < cutoffs[2]) {
			return invalid("invalid_threshold", "lower-is-better cutoffs must satisfy a < b < c")
		}
	default:
		return invalid("invalid_threshold", "direction must be higher or lower")
	}
	return nil
}

// PolicyAt returns the version in effect strictly before at, or nil before the first version.
// versions must be ordered by Sequence (and therefore by EffectiveFrom).
func PolicyAt(versions []ThresholdVersion, at time.Time) *ThresholdVersion {
	var active *ThresholdVersion
	for i := range versions {
		if !versions[i].EffectiveFrom.Before(at) {
			break
		}
		active = &versions[i]
	}
	return active
}

// Evaluation is the grade of one observation as of a cutoff.
type Evaluation struct {
	Grade               string     `json:"grade,omitempty"`
	State               string     `json:"state"`
	PolicyVersionID     string     `json:"policyVersionId,omitempty"`
	PolicyEffectiveFrom *time.Time `json:"policyEffectiveFrom,omitempty"`
	AsOf                time.Time  `json:"asOf"`
}

// Grade evaluates observation against the policy effective strictly before asOf. No data takes
// precedence over every policy; a missing or disabled policy is unrated.
func Grade(observation Observation, versions []ThresholdVersion, asOf time.Time) Evaluation {
	evaluation := Evaluation{State: StateUnrated, AsOf: asOf.UTC()}
	policy := PolicyAt(versions, asOf)
	if policy != nil {
		effective := policy.EffectiveFrom
		evaluation.PolicyVersionID = policy.ID
		evaluation.PolicyEffectiveFrom = &effective
	}
	if observation.Status != ObservationOK || observation.Value == nil {
		evaluation.State = StateNoData
		return evaluation
	}
	if policy == nil || policy.Disabled || policy.A == nil || policy.B == nil || policy.C == nil {
		return evaluation
	}
	value := *observation.Value
	better := func(value, cutoff float64) bool {
		if policy.Direction == DirectionLower {
			return value <= cutoff
		}
		return value >= cutoff
	}
	switch {
	case better(value, *policy.A):
		evaluation.Grade, evaluation.State = GradeA, StateGood
	case better(value, *policy.B):
		evaluation.Grade, evaluation.State = GradeB, StateOkay
	case better(value, *policy.C):
		evaluation.Grade, evaluation.State = GradeC, StateDanger
	default:
		evaluation.Grade, evaluation.State = GradeD, StateBad
	}
	return evaluation
}

// ThresholdSegment is the policy displayed over [From, To) of a chart.
type ThresholdSegment struct {
	From      time.Time `json:"from"`
	To        time.Time `json:"to"`
	VersionID string    `json:"versionId"`
	Sequence  int       `json:"sequence"`
	Disabled  bool      `json:"disabled"`
	Direction string    `json:"direction,omitempty"`
	A         *float64  `json:"a,omitempty"`
	B         *float64  `json:"b,omitempty"`
	C         *float64  `json:"c,omitempty"`
}

// Segments returns the policy versions overlapping [start, end), clipped to it, including the
// version already active at start. Intervals before the first version are omitted.
func Segments(versions []ThresholdVersion, start, end time.Time) []ThresholdSegment {
	segments := []ThresholdSegment{}
	for i, version := range versions {
		to := end
		if i+1 < len(versions) && versions[i+1].EffectiveFrom.Before(end) {
			to = versions[i+1].EffectiveFrom
		}
		from := version.EffectiveFrom
		if from.Before(start) {
			from = start
		}
		if !from.Before(to) {
			continue
		}
		segments = append(segments, ThresholdSegment{
			From: from.UTC(), To: to.UTC(), VersionID: version.ID, Sequence: version.Sequence,
			Disabled: version.Disabled, Direction: version.Direction, A: version.A, B: version.B, C: version.C,
		})
	}
	return segments
}

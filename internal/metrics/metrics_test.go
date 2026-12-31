package metrics

import (
	"math"
	"testing"
	"time"
)

func ptr(v float64) *float64 { return &v }

func ts(value string) time.Time {
	t, err := time.Parse(time.RFC3339, value)
	if err != nil {
		panic(err)
	}
	return t
}

func TestObserveDerivesMetricValues(t *testing.T) {
	bucket := Stats{MatchedRuns: 2, TotalTests: 102, OutcomeTests: 102, SuccessfulTests: 100}
	observation := Observe(TypePassRate, bucket)
	if observation.Status != ObservationOK || math.Abs(*observation.Value-100.0/102*100) > 1e-9 {
		t.Fatalf("pass rate = %+v", observation)
	}

	fixture := Stats{MatchedRuns: 1, TotalTests: 7, OutcomeTests: 5, SuccessfulTests: 2, FlakyTests: 1}
	if got := *Observe(TypePassRate, fixture).Value; got != 40 {
		t.Fatalf("pass rate with BROKEN/TIMEDOUT = %v", got)
	}
	if got := *Observe(TypeFlakyTestRate, fixture).Value; got != 20 {
		t.Fatalf("flaky rate = %v", got)
	}
	if got := Observe(TypeTotalTestCount, fixture); *got.Value != 7 || got.SampleCount != 7 {
		t.Fatalf("total = %+v", got)
	}

	durations := Stats{MatchedRuns: 3, DurationCount: 3, DurationSumMs: 300, DurationP95Ms: ptr(190)}
	if got := *Observe(TypeRunDurationAvg, durations).Value; got != 100 {
		t.Fatalf("avg = %v", got)
	}
	if got := *Observe(TypeRunDurationP95, durations).Value; got != 190 {
		t.Fatalf("p95 = %v", got)
	}
}

func TestObserveDistinguishesNoDataFromValidZero(t *testing.T) {
	empty := Stats{MatchedRuns: 1}
	for _, metricType := range []string{TypePassRate, TypeFlakyTestRate, TypeRunDurationAvg, TypeRunDurationP95} {
		if got := Observe(metricType, empty); got.Status != ObservationNoData || got.Value != nil {
			t.Fatalf("%s empty = %+v", metricType, got)
		}
	}
	count := Observe(TypeTotalTestCount, empty)
	if count.Status != ObservationNoData || *count.Value != 0 {
		t.Fatalf("empty count = %+v", count)
	}
	zeroFlaky := Observe(TypeFlakyTestCount, Stats{MatchedRuns: 1, OutcomeTests: 4})
	if zeroFlaky.Status != ObservationOK || *zeroFlaky.Value != 0 {
		t.Fatalf("valid zero = %+v", zeroFlaky)
	}
	versions := []ThresholdVersion{{ID: "v1", Sequence: 1, EffectiveFrom: ts("2026-01-01T00:00:00Z"), Direction: DirectionLower, A: ptr(0), B: ptr(2), C: ptr(5)}}
	if got := Grade(zeroFlaky, versions, ts("2026-02-01T00:00:00Z")); got.Grade != GradeA {
		t.Fatalf("valid zero grade = %+v", got)
	}
	if got := Grade(count, versions, ts("2026-02-01T00:00:00Z")); got.State != StateNoData || got.Grade != "" {
		t.Fatalf("no data grade = %+v", got)
	}
}

func TestBuildAveragesMeasuredBucketsWithoutRounding(t *testing.T) {
	definition, _ := LookupType(TypeFlakyTestCount)
	start := ts("2026-01-01T00:00:00Z")
	cutoff := start.AddDate(0, 0, 4)
	thresholds := []ThresholdVersion{
		{ID: "v1", EffectiveFrom: start, Direction: DirectionLower, A: ptr(2), B: ptr(5), C: ptr(10)},
	}
	result := Result{Series: []BucketStats{
		{Stats: Stats{MatchedRuns: 2, OutcomeTests: 80, FlakyTests: 3}},
		{Stats: Stats{MatchedRuns: 1}},
		{Stats: Stats{MatchedRuns: 1, OutcomeTests: 12, FlakyTests: 0}},
		{Stats: Stats{MatchedRuns: 1, OutcomeTests: 4, FlakyTests: 4}},
	}}
	for i := range result.Series {
		result.Series[i].Start = start.AddDate(0, 0, i)
		result.Series[i].End = start.AddDate(0, 0, i+1)
	}

	summary, series := Build(definition, result, thresholds, Window{Cutoff: cutoff})
	if summary.Status != ObservationOK || summary.Value == nil || math.Abs(*summary.Value-7.0/3) > 1e-9 ||
		summary.SampleCount != 3 || summary.MatchedRunCount != 5 || summary.Evaluation.Grade != GradeB {
		t.Fatalf("summary = %+v, want 7/3 (B) over 3 readings and 5 runs", summary)
	}
	if series[1].Status != ObservationNoData || series[2].Value == nil || *series[2].Value != 0 || series[2].Evaluation.Grade != GradeA {
		t.Fatalf("missing and zero readings were not preserved: %+v / %+v", series[1], series[2])
	}

	summary, _ = Build(definition, Result{Series: result.Series[1:2]}, thresholds, Window{Cutoff: cutoff})
	if summary.Status != ObservationNoData || summary.Value != nil || summary.SampleCount != 0 ||
		summary.MatchedRunCount != 1 || summary.Evaluation.State != StateNoData || summary.Evaluation.Grade != "" {
		t.Fatalf("summary without readings = %+v, want ungraded no_data despite a matched run", summary)
	}
}

func TestBuildGradesCountAverageAtInclusiveCutoff(t *testing.T) {
	definition, _ := LookupType(TypeFlakyTestCount)
	start := ts("2026-01-01T00:00:00Z")
	values := []int64{0, 4, 3, 4, 0, 2, 1}
	result := Result{Series: make([]BucketStats, 0, len(values))}
	for i, value := range values {
		result.Series = append(result.Series, BucketStats{
			Start: start.AddDate(0, 0, i),
			End:   start.AddDate(0, 0, i+1),
			Stats: Stats{MatchedRuns: 1, OutcomeTests: 4, FlakyTests: value},
		})
	}
	thresholds := []ThresholdVersion{
		{ID: "v1", EffectiveFrom: start, Direction: DirectionLower, A: ptr(2), B: ptr(5), C: ptr(10)},
	}
	summary, _ := Build(definition, result, thresholds, Window{Cutoff: start.AddDate(0, 0, len(values))})
	if summary.Value == nil || *summary.Value != 2 || summary.Evaluation.Grade != GradeA {
		t.Fatalf("summary = %+v, want exactly 2 (A)", summary)
	}
}

func TestGradeCutoffsAndDirections(t *testing.T) {
	at := ts("2026-02-01T00:00:00Z")
	higher := []ThresholdVersion{{ID: "h", EffectiveFrom: ts("2026-01-01T00:00:00Z"), Direction: DirectionHigher, A: ptr(99), B: ptr(95), C: ptr(90)}}
	lower := []ThresholdVersion{{ID: "l", EffectiveFrom: ts("2026-01-01T00:00:00Z"), Direction: DirectionLower, A: ptr(1), B: ptr(3), C: ptr(5)}}
	cases := []struct {
		versions []ThresholdVersion
		value    float64
		grade    string
	}{
		{higher, 99, GradeA}, {higher, 98.9999, GradeB}, {higher, 95, GradeB}, {higher, 90, GradeC}, {higher, 89.99, GradeD},
		{lower, 1, GradeA}, {lower, 1.0001, GradeB}, {lower, 3, GradeB}, {lower, 5, GradeC}, {lower, 5.01, GradeD},
	}
	for _, tc := range cases {
		got := Grade(Observation{Status: ObservationOK, Value: ptr(tc.value)}, tc.versions, at)
		if got.Grade != tc.grade {
			t.Errorf("%s %v = %s, want %s", tc.versions[0].Direction, tc.value, got.Grade, tc.grade)
		}
	}
}

func TestGradeUsesPolicyEffectiveStrictlyBeforeCutoff(t *testing.T) {
	versions := []ThresholdVersion{
		{ID: "v1", Sequence: 1, EffectiveFrom: ts("2026-01-02T00:00:00Z"), Direction: DirectionHigher, A: ptr(99), B: ptr(95), C: ptr(90)},
		{ID: "v2", Sequence: 2, EffectiveFrom: ts("2026-01-03T12:00:00Z"), Direction: DirectionHigher, A: ptr(90), B: ptr(80), C: ptr(70)},
		{ID: "v3", Sequence: 3, EffectiveFrom: ts("2026-01-05T00:00:00Z"), Disabled: true},
		{ID: "v4", Sequence: 4, EffectiveFrom: ts("2026-01-06T00:00:00Z"), Direction: DirectionHigher, A: ptr(50), B: ptr(40), C: ptr(30)},
	}
	value := Observation{Status: ObservationOK, Value: ptr(91)}
	cases := []struct {
		asOf    string
		state   string
		version string
	}{
		{"2026-01-02T00:00:00Z", StateUnrated, ""},   // before the first policy
		{"2026-01-03T00:00:00Z", StateDanger, "v1"},  // v1 boundary already passed
		{"2026-01-03T12:00:00Z", StateDanger, "v1"},  // update exactly at the bucket end does not apply
		{"2026-01-04T00:00:00Z", StateGood, "v2"},    // update inside the bucket applies at its end
		{"2026-01-05T12:00:00Z", StateUnrated, "v3"}, // disabled
		{"2026-01-07T00:00:00Z", StateGood, "v4"},    // re-enabled
	}
	for _, tc := range cases {
		got := Grade(value, versions, ts(tc.asOf))
		if got.State != tc.state || got.PolicyVersionID != tc.version {
			t.Errorf("as of %s = %+v, want %s/%s", tc.asOf, got, tc.state, tc.version)
		}
	}

	segments := Segments(versions, ts("2026-01-03T00:00:00Z"), ts("2026-01-05T06:00:00Z"))
	if len(segments) != 3 || segments[0].VersionID != "v1" || !segments[0].From.Equal(ts("2026-01-03T00:00:00Z")) ||
		!segments[1].From.Equal(ts("2026-01-03T12:00:00Z")) || !segments[2].Disabled || !segments[2].To.Equal(ts("2026-01-05T06:00:00Z")) {
		t.Fatalf("segments = %+v", segments)
	}
	if got := Segments(versions, ts("2025-12-01T00:00:00Z"), ts("2026-01-01T00:00:00Z")); len(got) != 0 {
		t.Fatalf("pre-policy segments = %+v", got)
	}
}

func TestValidateThreshold(t *testing.T) {
	passRate, _ := LookupType(TypePassRate)
	count, _ := LookupType(TypeTotalTestCount)
	valid := ThresholdInput{Direction: DirectionHigher, A: ptr(99), B: ptr(95), C: ptr(90)}
	if err := ValidateThreshold(passRate, valid); err != nil {
		t.Fatal(err)
	}
	invalidInputs := []struct {
		definition TypeDefinition
		input      ThresholdInput
	}{
		{passRate, ThresholdInput{Direction: DirectionHigher, A: ptr(90), B: ptr(95), C: ptr(99)}},
		{passRate, ThresholdInput{Direction: DirectionHigher, A: ptr(101), B: ptr(95), C: ptr(90)}},
		{passRate, ThresholdInput{Direction: DirectionHigher, A: ptr(99), B: ptr(99), C: ptr(90)}},
		{passRate, ThresholdInput{Direction: "sideways", A: ptr(99), B: ptr(95), C: ptr(90)}},
		{passRate, ThresholdInput{Direction: DirectionHigher, A: ptr(math.NaN()), B: ptr(95), C: ptr(90)}},
		{passRate, ThresholdInput{Disabled: true, A: ptr(1)}},
		{count, ThresholdInput{Direction: DirectionLower, A: ptr(1.5), B: ptr(3), C: ptr(5)}},
	}
	for i, tc := range invalidInputs {
		if err := ValidateThreshold(tc.definition, tc.input); err == nil {
			t.Errorf("case %d accepted %+v", i, tc.input)
		}
	}
	if err := ValidateThreshold(count, ThresholdInput{Disabled: true}); err != nil {
		t.Fatal(err)
	}
}

func TestNormalizeWindow(t *testing.T) {
	now := ts("2026-12-18T10:07:31Z")
	window, err := NormalizeWindow(WindowRequest{Preset: "7d"}, now)
	if err != nil {
		t.Fatal(err)
	}
	buckets := window.Buckets()
	if !window.Anchor.Equal(ts("2026-12-18T10:05:00Z")) || !window.Start.Equal(ts("2026-12-12T00:00:00Z")) || !window.Open ||
		len(buckets) != 7 || !buckets[6].End.Equal(window.Anchor) {
		t.Fatalf("7d window = %+v buckets=%d", window, len(buckets))
	}
	hours, _ := NormalizeWindow(WindowRequest{Preset: "24h"}, now)
	if len(hours.Buckets()) != 24 {
		t.Fatalf("24h buckets = %d", len(hours.Buckets()))
	}
	weekly, _ := NormalizeWindow(WindowRequest{Preset: "90d-weekly"}, now)
	if weekly.Start.Weekday() != time.Monday || len(weekly.Buckets()) != 13 {
		t.Fatalf("weekly = %+v", weekly)
	}

	start, end := ts("2026-11-01T00:00:00Z"), ts("2026-12-01T00:00:00Z")
	closed, err := NormalizeWindow(WindowRequest{Start: &start, End: &end, Resolution: ResolutionDay}, now)
	if err != nil || closed.Open || !closed.Cutoff.Equal(end) || len(closed.Buckets()) != 30 {
		t.Fatalf("closed = %+v %v", closed, err)
	}
	misaligned := ts("2026-11-01T01:00:00Z")
	tooLongStart := ts("2025-01-01T00:00:00Z")
	future := ts("2027-01-01T00:00:00Z")
	for i, request := range []WindowRequest{
		{Preset: "1y"},
		{Preset: "7d", Resolution: ResolutionHour},
		{Start: &misaligned, End: &end},
		{Start: &end, End: &start},
		{Start: &tooLongStart, End: &end},
		{Start: &start},
		{Start: &future, End: &future},
	} {
		if _, err := NormalizeWindow(request, now); err == nil {
			t.Errorf("case %d accepted %+v", i, request)
		}
	}
}

func TestIdentityExcludesPolicyAndCosmeticFields(t *testing.T) {
	base := Identity{MetricID: "m", CalculationRevision: 1, Type: TypePassRate, AlgorithmVersion: 1, PopulationDigest: "d", Resolution: ResolutionDay}
	changed := base
	changed.CalculationRevision = 2
	again := base
	if base.Key() == changed.Key() || base.Key() != again.Key() {
		t.Fatal("identity key is not deterministic or ignores revision")
	}
}

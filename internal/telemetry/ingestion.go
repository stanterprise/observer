package telemetry

import (
	"context"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel/metric"
)

// Index of the result label of IngestionMetrics.types.
const ingestionResult = 0

var (
	ingestionResults = []string{ResultOK, ResultDuplicate, ResultError}

	// The reporter gives up on a publish after 1s, so the resolution around
	// 0.5s to 1s decides whether an alert can see a publish path that is about
	// to start dropping events.
	publishBuckets = []float64{
		0.001, 0.0025, 0.005, 0.01, 0.025, 0.05, 0.1, 0.2, 0.3, 0.4, 0.5, 0.6, 0.7, 0.8, 0.9, 1, 1.25, 1.5, 2,
	}
)

type ingestionInstruments struct {
	publishDuration      metric.Float64Histogram
	published            metric.Int64Counter
	runEndFanoutDuration metric.Float64Histogram
}

// IngestionMetrics instruments the ingestion service. Obtain it with
// Ingestion.
//
// Every method is safe for concurrent use, tolerates a nil receiver and does
// nothing but update an atomic until Setup has been called (and again after
// Shutdown). The recording methods do not allocate. Event types are capped at
// 128 distinct label values like the processor's.
type IngestionMetrics struct {
	inst atomic.Pointer[ingestionInstruments]

	types    *labelTable // type: result
	inflight gaugeValue
}

func newIngestionMetrics() *IngestionMetrics {
	return &IngestionMetrics{
		types: newLabelTable("type", enum{key: "result", values: ingestionResults}),
	}
}

// install creates the instruments on meter and makes them live.
func (m *IngestionMetrics) install(meter metric.Meter) error {
	b := &builder{meter: meter}
	in := &ingestionInstruments{
		publishDuration: b.seconds("observer_ingestion_publish_duration",
			"Time to publish one event to the broker, by event type.", publishBuckets),
		published: b.counter("observer_ingestion_publish",
			"Events published to the broker, by event type and result."),
		runEndFanoutDuration: b.seconds("observer_ingestion_runend_fanout_duration",
			"Time to fan a run-end event out to every partition.", publishBuckets),
	}
	b.valueGauge("observer_ingestion_inflight_requests",
		"Ingestion requests currently being served.", &m.inflight)

	if err := b.err(); err != nil {
		return err
	}
	m.inst.Store(in)
	return nil
}

// uninstall turns the recording methods back into no-ops.
func (m *IngestionMetrics) uninstall() { m.inst.Store(nil) }

func (m *IngestionMetrics) live() *ingestionInstruments {
	if m == nil {
		return nil
	}
	return m.inst.Load()
}

// Published records one publish to the broker: its duration and its result
// (ResultOK, ResultDuplicate or ResultError).
func (m *IngestionMetrics) Published(eventType, result string, d time.Duration) {
	in := m.live()
	if in == nil {
		return
	}
	ctx := context.Background()
	e := m.types.get(eventType)
	in.publishDuration.Record(ctx, seconds(d), e.only.rec...)
	in.published.Add(ctx, 1, e.with[ingestionResult].pick(result).add...)
}

// RunEndFanout records the time taken to publish a run-end marker to every
// partition.
func (m *IngestionMetrics) RunEndFanout(d time.Duration) {
	if in := m.live(); in != nil {
		in.runEndFanoutDuration.Record(context.Background(), seconds(d))
	}
}

// RequestStarted increments the in-flight requests gauge. Pair it with
// RequestFinished.
func (m *IngestionMetrics) RequestStarted() {
	if m != nil {
		m.inflight.add(1)
	}
}

// RequestFinished decrements the in-flight requests gauge.
func (m *IngestionMetrics) RequestFinished() {
	if m != nil {
		m.inflight.add(-1)
	}
}

package telemetry

import (
	"context"
	"errors"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

// The tests in this file drive private ProcessorMetrics and IngestionMetrics
// instances through an in-memory reader. They see the OpenTelemetry names of
// the instruments (the Prometheus exporter adds _total and the unit), and they
// do not depend on, or disturb, the global state that Setup manages.

// manualMetrics is a pair of metric helpers whose instruments are read by
// collect.
type manualMetrics struct {
	t      *testing.T
	reader *sdkmetric.ManualReader
	p      *ProcessorMetrics
	in     *IngestionMetrics
}

func newManualMetrics(t *testing.T) *manualMetrics {
	t.Helper()
	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	t.Cleanup(func() { _ = provider.Shutdown(context.Background()) })

	m := &manualMetrics{t: t, reader: reader, p: newProcessorMetrics(), in: newIngestionMetrics()}
	meter := provider.Meter("test")
	if err := m.p.install(meter); err != nil {
		t.Fatalf("install processor metrics: %v", err)
	}
	if err := m.in.install(meter); err != nil {
		t.Fatalf("install ingestion metrics: %v", err)
	}
	return m
}

// collect returns the metrics reported right now by name. Instruments without
// data points are absent.
func (m *manualMetrics) collect() map[string]metricdata.Metrics {
	m.t.Helper()
	var rm metricdata.ResourceMetrics
	if err := m.reader.Collect(context.Background(), &rm); err != nil {
		m.t.Fatalf("collect: %v", err)
	}
	out := make(map[string]metricdata.Metrics)
	for _, sm := range rm.ScopeMetrics {
		for _, mt := range sm.Metrics {
			out[mt.Name] = mt
		}
	}
	return out
}

// encode renders an attribute set as "key=value,key=value" in key order.
func encode(set attribute.Set) string { return set.Encoded(attribute.DefaultEncoder()) }

// counts returns the data points of an int64 counter or gauge by attribute
// set.
func counts(t *testing.T, ms map[string]metricdata.Metrics, name string) map[string]int64 {
	t.Helper()
	out := make(map[string]int64)
	mt, ok := ms[name]
	if !ok {
		return out
	}
	var points []metricdata.DataPoint[int64]
	switch d := mt.Data.(type) {
	case metricdata.Sum[int64]:
		points = d.DataPoints
	case metricdata.Gauge[int64]:
		points = d.DataPoints
	default:
		t.Fatalf("%s is a %T, not an int64 sum or gauge", name, mt.Data)
	}
	for _, dp := range points {
		out[encode(dp.Attributes)] = dp.Value
	}
	return out
}

func wantCounts(t *testing.T, ms map[string]metricdata.Metrics, name string, want map[string]int64) {
	t.Helper()
	if got := counts(t, ms, name); !maps.Equal(got, want) {
		t.Errorf("%s = %v, want %v", name, got, want)
	}
}

// distribution is the count and the sum of the samples of a histogram series.
type distribution struct {
	count uint64
	sum   float64
}

// distributions returns the data points of a histogram by attribute set.
func distributions[N int64 | float64](t *testing.T, ms map[string]metricdata.Metrics, name string) map[string]distribution {
	t.Helper()
	out := make(map[string]distribution)
	mt, ok := ms[name]
	if !ok {
		return out
	}
	h, ok := mt.Data.(metricdata.Histogram[N])
	if !ok {
		t.Fatalf("%s is a %T, not a histogram of the expected type", name, mt.Data)
	}
	for _, dp := range h.DataPoints {
		out[encode(dp.Attributes)] = distribution{count: dp.Count, sum: float64(dp.Sum)}
	}
	return out
}

// wantDistributions checks the sample counts exactly and the sums to within a
// nanosecond.
func wantDistributions[N int64 | float64](t *testing.T, ms map[string]metricdata.Metrics, name string, want map[string]distribution) {
	t.Helper()
	got := distributions[N](t, ms, name)
	if len(got) != len(want) {
		t.Errorf("%s = %v, want %v", name, got, want)
		return
	}
	for series, w := range want {
		g, ok := got[series]
		if !ok || g.count != w.count || math.Abs(g.sum-w.sum) > 1e-9 {
			t.Errorf("%s{%s} = %v, want %v", name, series, g, w)
		}
	}
}

// attrOf returns the value of the attribute key in a pre-built label entry.
func attrOf(e *labelEntry, key string) string {
	set := metric.NewAddConfig(e.only.add).Attributes()
	v, _ := set.Value(attribute.Key(key))
	return v.AsString()
}

func TestLabelTableCapsDistinctValues(t *testing.T) {
	tab := newLabelTable("type", enum{key: "result", values: []string{ResultOK}})

	entries := make([]*labelEntry, maxLabelValues)
	distinct := make(map[*labelEntry]bool)
	for i := range entries {
		v := "type-" + strconv.Itoa(i)
		e := tab.get(v)
		if e == tab.other || e == tab.unknown {
			t.Fatalf("%q is within the cap but was reported as %q", v, attrOf(e, "type"))
		}
		if got := attrOf(e, "type"); got != v {
			t.Fatalf("the entry of %q reports type=%q", v, got)
		}
		entries[i] = e
		distinct[e] = true
	}
	if len(distinct) != maxLabelValues {
		t.Fatalf("%d distinct entries for %d values", len(distinct), maxLabelValues)
	}

	// Past the cap, every new value shares one series, however often it is
	// asked for, and the table stops growing.
	for i := range 1000 {
		if e := tab.get("overflow-" + strconv.Itoa(i)); e != tab.other {
			t.Fatalf("overflow value %d was given a series of its own", i)
		}
	}
	if got := attrOf(tab.other, "type"); got != otherLabel {
		t.Errorf("overflow series reports type=%q, want %q", got, otherLabel)
	}
	if n := len(*tab.entries.Load()); n != maxLabelValues {
		t.Errorf("the table holds %d entries, want %d", n, maxLabelValues)
	}

	// The values seen before the cap was hit keep their series.
	for i, e := range entries {
		if got := tab.get("type-" + strconv.Itoa(i)); got != e {
			t.Fatalf("type-%d lost its series after the cap was reached", i)
		}
	}

	// An empty value is unknown, also when the table is full.
	if tab.get("") != tab.unknown {
		t.Error("an empty value was not reported as unknown")
	}
	if got := attrOf(tab.unknown, "type"); got != unknownLabel {
		t.Errorf("unknown series reports type=%q, want %q", got, unknownLabel)
	}
}

func TestLabelTableRejectsLongValues(t *testing.T) {
	tab := newLabelTable("op")

	atLimit := strings.Repeat("a", maxLabelLen)
	if e := tab.get(atLimit); e == tab.other || attrOf(e, "op") != atLimit {
		t.Errorf("a value of %d bytes was not accepted", maxLabelLen)
	}
	for _, n := range []int{maxLabelLen + 1, 1 << 20} {
		if tab.get(strings.Repeat("b", n)) != tab.other {
			t.Errorf("a value of %d bytes was not reported as %q", n, otherLabel)
		}
	}
	if n := len(*tab.entries.Load()); n != 1 {
		t.Errorf("the table holds %d entries, rejected values must not be stored", n)
	}
}

func TestLabelTableConcurrentInserts(t *testing.T) {
	const goroutines, values = 16, 3 * maxLabelValues
	tab := newLabelTable("type", enum{key: "result", values: processorResults})

	var wg sync.WaitGroup
	for g := range goroutines {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range values {
				// 7 is coprime to values, so every goroutine visits every value
				// in an order of its own.
				tab.get("type-" + strconv.Itoa((i*7+g*13)%values))
			}
		}()
	}
	wg.Wait()

	entries := *tab.entries.Load()
	if len(entries) != maxLabelValues {
		t.Fatalf("the table holds %d entries, want %d", len(entries), maxLabelValues)
	}
	for v, e := range entries {
		if got := attrOf(e, "type"); got != v {
			t.Errorf("the entry of %q reports type=%q", v, got)
		}
		if tab.get(v) != e {
			t.Errorf("the entry of %q is not stable", v)
		}
	}
}

func TestEnumAttrsPick(t *testing.T) {
	e := newEnumAttrs("result", []string{ResultOK, ResultNak}, attribute.String("type", "run.start"))
	tests := []struct{ in, want string }{
		{ResultOK, "result=ok,type=run.start"},
		{ResultNak, "result=nak,type=run.start"},
		{"bogus", "result=other,type=run.start"},
		{"", "result=other,type=run.start"},
		{"OK", "result=other,type=run.start"},
	}
	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			a := e.pick(tt.in)
			if got := encode(metric.NewAddConfig(a.add).Attributes()); got != tt.want {
				t.Errorf("counter attributes = %q, want %q", got, tt.want)
			}
			if got := encode(metric.NewRecordConfig(a.rec).Attributes()); got != tt.want {
				t.Errorf("histogram attributes = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestMessageHandledRecordsResultAndDuration(t *testing.T) {
	m := newManualMetrics(t)
	m.p.MessageHandled("run.start", ResultOK, 3*time.Millisecond)
	m.p.MessageHandled("run.start", ResultOK, 5*time.Millisecond)
	// A message that was never handed to a handler has no duration.
	m.p.MessageHandled("run.start", "weird", -1)
	m.p.MessageHandled("", ResultNak, 0)
	ms := m.collect()

	wantCounts(t, ms, "observer_processor_messages", map[string]int64{
		"result=ok,type=run.start":    2,
		"result=other,type=run.start": 1,
		"result=nak,type=unknown":     1,
	})
	wantDistributions[float64](t, ms, "observer_processor_handler_duration", map[string]distribution{
		"type=run.start": {count: 2, sum: 0.008},
		"type=unknown":   {count: 1, sum: 0},
	})
}

func TestEventTypesAreCapped(t *testing.T) {
	m := newManualMetrics(t)
	const total = maxLabelValues + 72
	for i := range total {
		m.p.Redelivered("type-" + strconv.Itoa(i))
	}
	got := counts(t, m.collect(), "observer_processor_redeliveries")
	if len(got) != maxLabelValues+1 {
		t.Fatalf("%d series, want %d plus the overflow series", len(got), maxLabelValues)
	}
	if got["type=other"] != total-maxLabelValues {
		t.Errorf("overflow series = %d, want %d", got["type=other"], total-maxLabelValues)
	}
	for i := range maxLabelValues {
		if v := got["type=type-"+strconv.Itoa(i)]; v != 1 {
			t.Fatalf("type-%d = %d, want 1", i, v)
		}
	}
}

func TestOperationNamesAreCappedIndependentlyOfEventTypes(t *testing.T) {
	m := newManualMetrics(t)
	for i := range maxLabelValues {
		m.p.Redelivered("type-" + strconv.Itoa(i))
	}
	m.p.PGOp("upsert_tests", time.Millisecond)
	m.p.MongoOp("bulk_write", ResultOK, time.Millisecond)
	ms := m.collect()

	wantDistributions[float64](t, ms, "observer_processor_pg_op_duration", map[string]distribution{
		"op=upsert_tests": {count: 1, sum: 0.001},
	})
	wantCounts(t, ms, "observer_processor_mongo_ops", map[string]int64{"op=bulk_write,result=ok": 1})
}

func TestEventAge(t *testing.T) {
	m := newManualMetrics(t)

	// An envelope without a timestamp says nothing about its age.
	m.p.EventAge("run.start", time.Time{})
	if _, ok := m.collect()["observer_processor_event_age"]; ok {
		t.Fatal("an event without a timestamp was recorded")
	}

	m.p.EventAge("run.start", time.Now().Add(time.Hour)) // clock skew
	m.p.EventAge("test.end", time.Now().Add(-90*time.Second))
	got := distributions[float64](t, m.collect(), "observer_processor_event_age")

	if d := got["type=run.start"]; d.count != 1 || d.sum != 0 {
		t.Errorf("an event from the future = %+v, want one sample of age 0", d)
	}
	if d := got["type=test.end"]; d.count != 1 || d.sum < 90 || d.sum > 120 {
		t.Errorf("a 90s old event = %+v, want one sample of about 90s", d)
	}
}

func TestFlushClampsNegativeValues(t *testing.T) {
	m := newManualMetrics(t)
	m.p.Flush(-5, -1, -time.Second)
	m.p.Flush(250, 4096, 20*time.Millisecond)
	ms := m.collect()

	wantDistributions[int64](t, ms, "observer_processor_flush_steps", map[string]distribution{"": {count: 2, sum: 250}})
	wantDistributions[int64](t, ms, "observer_processor_flush_bytes", map[string]distribution{"": {count: 2, sum: 4096}})
	wantDistributions[float64](t, ms, "observer_processor_flush_duration", map[string]distribution{"": {count: 2, sum: 0.02}})
}

func TestStatsRecomputed(t *testing.T) {
	m := newManualMetrics(t)
	m.p.StatsRecomputed(ResultOK, 10*time.Millisecond)
	m.p.StatsRecomputed(ResultError, -time.Second)
	m.p.StatsRecomputed("weird", 0)
	ms := m.collect()

	wantCounts(t, ms, "observer_processor_stats_recompute", map[string]int64{
		"result=ok": 1, "result=error": 1, "result=other": 1,
	})
	wantDistributions[float64](t, ms, "observer_processor_stats_recompute_duration", map[string]distribution{
		"": {count: 3, sum: 0.01},
	})
}

func TestMongoOpAndPGOp(t *testing.T) {
	m := newManualMetrics(t)
	m.p.MongoOp("bulk_write", ResultOK, 2*time.Millisecond)
	m.p.MongoOp("bulk_write", ResultError, time.Millisecond)
	m.p.MongoOp("bulk_write", "weird", 0)
	m.p.MongoOp("find", ResultOK, -time.Second)
	m.p.PGOp("upsert_tests", time.Second)
	m.p.PGOp("", -time.Second)
	ms := m.collect()

	wantDistributions[float64](t, ms, "observer_processor_mongo_op_duration", map[string]distribution{
		"op=bulk_write": {count: 3, sum: 0.003},
		"op=find":       {count: 1, sum: 0},
	})
	wantCounts(t, ms, "observer_processor_mongo_ops", map[string]int64{
		"op=bulk_write,result=ok":    1,
		"op=bulk_write,result=error": 1,
		"op=bulk_write,result=other": 1,
		"op=find,result=ok":          1,
	})
	wantDistributions[float64](t, ms, "observer_processor_pg_op_duration", map[string]distribution{
		"op=upsert_tests": {count: 1, sum: 1},
		"op=unknown":      {count: 1, sum: 0},
	})
}

func TestCountersByClassAndReason(t *testing.T) {
	m := newManualMetrics(t)
	m.p.Nak("run.start", NakClassData)
	m.p.Nak("run.start", NakClassInfra)
	m.p.Nak("run.start", NakClassInfra)
	m.p.Nak("run.start", "weird")
	m.p.DeadLettered("run.start", DLQPermanent)
	m.p.DeadLettered("test.end", DLQExhausted)
	m.p.DeadLettered("test.end", "")
	m.p.Redelivered("run.start")
	m.p.LateEvent("test.end")
	m.p.PartitionMismatch("run.end")
	m.p.BarrierFinalized(true)
	m.p.BarrierFinalized(false)
	m.p.BarrierFinalized(false)
	ms := m.collect()

	wantCounts(t, ms, "observer_processor_naks", map[string]int64{
		"class=data,type=run.start": 1, "class=infra,type=run.start": 2, "class=other,type=run.start": 1,
	})
	wantCounts(t, ms, "observer_processor_dlq", map[string]int64{
		"reason=permanent,type=run.start": 1, "reason=exhausted,type=test.end": 1, "reason=other,type=test.end": 1,
	})
	wantCounts(t, ms, "observer_processor_redeliveries", map[string]int64{"type=run.start": 1})
	wantCounts(t, ms, "observer_processor_late_events", map[string]int64{"type=test.end": 1})
	wantCounts(t, ms, "observer_processor_partition_mismatch", map[string]int64{"type=run.end": 1})
	wantCounts(t, ms, "observer_processor_barrier_finalized", map[string]int64{"partial=true": 1, "partial=false": 2})
}

func TestIngestionPublished(t *testing.T) {
	m := newManualMetrics(t)
	m.in.Published("run.start", ResultOK, 5*time.Millisecond)
	m.in.Published("run.start", ResultDuplicate, 7*time.Millisecond)
	m.in.Published("run.start", "weird", -time.Second)
	m.in.Published("", ResultError, time.Second)
	m.in.RunEndFanout(40 * time.Millisecond)
	m.in.RunEndFanout(-time.Second)
	ms := m.collect()

	wantCounts(t, ms, "observer_ingestion_publish", map[string]int64{
		"result=ok,type=run.start":        1,
		"result=duplicate,type=run.start": 1,
		"result=other,type=run.start":     1,
		"result=error,type=unknown":       1,
	})
	wantDistributions[float64](t, ms, "observer_ingestion_publish_duration", map[string]distribution{
		"type=run.start": {count: 3, sum: 0.012},
		"type=unknown":   {count: 1, sum: 1},
	})
	wantDistributions[float64](t, ms, "observer_ingestion_runend_fanout_duration", map[string]distribution{
		"": {count: 2, sum: 0.04},
	})
}

func TestGaugesAreReportedOnceWritten(t *testing.T) {
	m := newManualMetrics(t)
	gauges := []string{
		"observer_processor_inflight_handlers",
		"observer_processor_workers",
		"observer_processor_barrier_pending",
		"observer_processor_stats_dirty_runs",
		"observer_processor_heavy_flush_waiters",
		"observer_processor_pending_messages",
		"observer_processor_ack_pending_messages",
		"observer_ingestion_inflight_requests",
	}
	ms := m.collect()
	for _, name := range gauges {
		if _, ok := ms[name]; ok {
			t.Errorf("%s is reported although nothing was written to it", name)
		}
	}

	// A processor that knows its workers reports that none are busy.
	m.p.SetWorkers(4)
	ms = m.collect()
	wantCounts(t, ms, "observer_processor_workers", map[string]int64{"": 4})
	wantCounts(t, ms, "observer_processor_inflight_handlers", map[string]int64{"": 0})
	if _, ok := ms["observer_processor_barrier_pending"]; ok {
		t.Error("SetWorkers made an unrelated gauge report")
	}

	for range 3 {
		m.p.HandlerStarted()
	}
	m.p.HandlerFinished()
	m.p.SetBarrierPending(5)
	m.p.SetStatsDirtyRuns(7)
	m.p.HeavyFlushWaitStarted()
	m.p.HeavyFlushWaitStarted()
	m.p.HeavyFlushWaitFinished()
	m.in.RequestStarted()
	ms = m.collect()

	for name, want := range map[string]int64{
		"observer_processor_inflight_handlers":   2,
		"observer_processor_workers":             4,
		"observer_processor_barrier_pending":     5,
		"observer_processor_stats_dirty_runs":    7,
		"observer_processor_heavy_flush_waiters": 1,
		"observer_ingestion_inflight_requests":   1,
	} {
		wantCounts(t, ms, name, map[string]int64{"": want})
	}

	// A gauge that returns to zero is still reported.
	m.p.SetBarrierPending(0)
	m.in.RequestFinished()
	ms = m.collect()
	wantCounts(t, ms, "observer_processor_barrier_pending", map[string]int64{"": 0})
	wantCounts(t, ms, "observer_ingestion_inflight_requests", map[string]int64{"": 0})
}

func TestPartitionLagReportsTheLatestSample(t *testing.T) {
	m := newManualMetrics(t)
	const pending, ackPending = "observer_processor_pending_messages", "observer_processor_ack_pending_messages"

	m.p.SetPartitionLag(0, 10, 2)
	m.p.SetPartitionLag(3, 7, 1)
	m.p.SetPartitionLag(LegacyPartition, 5, 6)
	ms := m.collect()
	wantCounts(t, ms, pending, map[string]int64{"partition=0": 10, "partition=3": 7, "partition=-1": 5})
	wantCounts(t, ms, ackPending, map[string]int64{"partition=0": 2, "partition=3": 1, "partition=-1": 6})

	// A new sample replaces the previous one.
	m.p.SetPartitionLag(0, 0, 9)
	ms = m.collect()
	wantCounts(t, ms, pending, map[string]int64{"partition=0": 0, "partition=3": 7, "partition=-1": 5})
	wantCounts(t, ms, ackPending, map[string]int64{"partition=0": 9, "partition=3": 1, "partition=-1": 6})

	// The samples stay until they are replaced; collecting does not consume them.
	ms = m.collect()
	wantCounts(t, ms, pending, map[string]int64{"partition=0": 0, "partition=3": 7, "partition=-1": 5})
}

func TestPartitionLagIgnoresInvalidPartitions(t *testing.T) {
	m := newManualMetrics(t)
	for _, partition := range []int{LegacyPartition - 1, MaxPartitions, MaxPartitions + 1, math.MaxInt, math.MinInt} {
		m.p.SetPartitionLag(partition, 1, 1)
	}
	ms := m.collect()
	if got := counts(t, ms, "observer_processor_pending_messages"); len(got) != 0 {
		t.Fatalf("invalid partitions were reported: %v", got)
	}

	// The first and the last valid partitions are accepted.
	m.p.SetPartitionLag(LegacyPartition, 1, 1)
	m.p.SetPartitionLag(0, 2, 2)
	m.p.SetPartitionLag(MaxPartitions-1, 3, 3)
	wantCounts(t, m.collect(), "observer_processor_pending_messages", map[string]int64{
		"partition=-1": 1, "partition=0": 2, "partition=1023": 3,
	})
}

func TestPartitionLagClear(t *testing.T) {
	m := newManualMetrics(t)
	const pending, ackPending = "observer_processor_pending_messages", "observer_processor_ack_pending_messages"

	m.p.SetPartitionLag(1, 10, 20)
	m.p.SetPartitionLag(2, 30, 40)
	m.p.ClearPartitionLag(1)
	m.p.ClearPartitionLag(1)   // clearing twice is harmless
	m.p.ClearPartitionLag(500) // so is clearing a partition that was never set
	ms := m.collect()
	wantCounts(t, ms, pending, map[string]int64{"partition=2": 30})
	wantCounts(t, ms, ackPending, map[string]int64{"partition=2": 40})

	m.p.SetPartitionLag(1, 11, 21)
	wantCounts(t, m.collect(), pending, map[string]int64{"partition=1": 11, "partition=2": 30})

	m.p.ClearPartitionLag(1)
	m.p.ClearPartitionLag(2)
	if got := counts(t, m.collect(), pending); len(got) != 0 {
		t.Errorf("cleared partitions are still reported: %v", got)
	}
}

func TestPartitionLagSeriesAreBounded(t *testing.T) {
	m := newManualMetrics(t)
	for partition := LegacyPartition; partition < 2*MaxPartitions; partition++ {
		m.p.SetPartitionLag(partition, uint64(partition+2), 1)
	}
	got := counts(t, m.collect(), "observer_processor_pending_messages")
	if want := MaxPartitions + 1; len(got) != want {
		t.Fatalf("%d series, want %d", len(got), want)
	}
	if got["partition=1023"] != 1025 || got["partition=-1"] != 1 {
		t.Errorf("unexpected samples: partition 1023 = %d, partition -1 = %d", got["partition=1023"], got["partition=-1"])
	}
	if _, ok := got["partition=1024"]; ok {
		t.Error("partition 1024 is reported")
	}
}

func TestPartitionLagClampsHugeSamples(t *testing.T) {
	m := newManualMetrics(t)
	m.p.SetPartitionLag(1, math.MaxUint64, math.MaxInt64+1)
	m.p.SetPartitionLag(2, math.MaxInt64, 0)
	ms := m.collect()
	wantCounts(t, ms, "observer_processor_pending_messages", map[string]int64{
		"partition=1": math.MaxInt64, "partition=2": math.MaxInt64,
	})
	wantCounts(t, ms, "observer_processor_ack_pending_messages", map[string]int64{
		"partition=1": math.MaxInt64, "partition=2": 0,
	})
}

func TestPartitionLagIsSafeToUseWhileCollecting(t *testing.T) {
	m := newManualMetrics(t)

	stop := make(chan struct{})
	var collector sync.WaitGroup
	collector.Add(1)
	go func() {
		defer collector.Done()
		var rm metricdata.ResourceMetrics
		for {
			select {
			case <-stop:
				return
			default:
				// Fatal must not be called from here; the error is checked below.
				_ = m.reader.Collect(context.Background(), &rm)
			}
		}
	}()

	var writers sync.WaitGroup
	for w := range 8 {
		writers.Add(1)
		go func() {
			defer writers.Done()
			for i := range 2000 {
				partition := (w*37 + i) % 64
				m.p.SetPartitionLag(partition, uint64(i), uint64(w))
				if i%7 == 0 {
					m.p.ClearPartitionLag(partition)
				}
			}
		}()
	}
	writers.Wait()
	close(stop)
	collector.Wait()

	got := counts(t, m.collect(), "observer_processor_pending_messages")
	if len(got) > 64 {
		t.Errorf("%d series for 64 partitions", len(got))
	}
}

// failingMeter cannot create the counter named fail.
type failingMeter struct {
	metric.Meter
	fail string
}

func (m failingMeter) Int64Counter(name string, opts ...metric.Int64CounterOption) (metric.Int64Counter, error) {
	if name == m.fail {
		return nil, errors.New("cannot create " + name)
	}
	return m.Meter.Int64Counter(name, opts...)
}

func TestInstallFailureLeavesTheMetricsDisabled(t *testing.T) {
	provider := sdkmetric.NewMeterProvider()
	t.Cleanup(func() { _ = provider.Shutdown(context.Background()) })

	t.Run("processor", func(t *testing.T) {
		p := newProcessorMetrics()
		err := p.install(failingMeter{Meter: provider.Meter("test"), fail: "observer_processor_naks"})
		if err == nil || !strings.Contains(err.Error(), "observer_processor_naks") {
			t.Fatalf("install error = %v, want the instrument that failed", err)
		}
		if p.live() != nil {
			t.Error("the metrics went live although their installation failed")
		}
		p.Nak("run.start", NakClassData)
		p.MessageHandled("run.start", ResultOK, time.Millisecond)
	})
	t.Run("ingestion", func(t *testing.T) {
		in := newIngestionMetrics()
		err := in.install(failingMeter{Meter: provider.Meter("test"), fail: "observer_ingestion_publish"})
		if err == nil || !strings.Contains(err.Error(), "observer_ingestion_publish") {
			t.Fatalf("install error = %v, want the instrument that failed", err)
		}
		if in.live() != nil {
			t.Error("the metrics went live although their installation failed")
		}
		in.Published("run.start", ResultOK, time.Millisecond)
	})
}

func TestUninstallTurnsTheHelpersIntoNoOps(t *testing.T) {
	m := newManualMetrics(t)
	m.p.Redelivered("run.start")
	m.in.Published("run.start", ResultOK, time.Millisecond)
	m.p.uninstall()
	m.in.uninstall()
	m.p.Redelivered("run.start")
	m.in.Published("run.start", ResultOK, time.Millisecond)

	ms := m.collect()
	wantCounts(t, ms, "observer_processor_redeliveries", map[string]int64{"type=run.start": 1})
	wantCounts(t, ms, "observer_ingestion_publish", map[string]int64{"result=ok,type=run.start": 1})
}

// hotPaths returns one call per recording method.
func hotPaths(p *ProcessorMetrics, in *IngestionMetrics) map[string]func() {
	born := time.Now()
	return map[string]func(){
		"MessageHandled":        func() { p.MessageHandled("run.start", ResultOK, time.Millisecond) },
		"MessageHandled/nak":    func() { p.MessageHandled("test.end", ResultNak, -1) },
		"HandlerStarted":        func() { p.HandlerStarted() },
		"HandlerFinished":       func() { p.HandlerFinished() },
		"SetWorkers":            func() { p.SetWorkers(8) },
		"EventAge":              func() { p.EventAge("run.start", born) },
		"SetPartitionLag":       func() { p.SetPartitionLag(3, 10, 2) },
		"ClearPartitionLag":     func() { p.ClearPartitionLag(1000) },
		"Redelivered":           func() { p.Redelivered("run.start") },
		"Nak":                   func() { p.Nak("run.start", NakClassInfra) },
		"DeadLettered":          func() { p.DeadLettered("run.start", DLQPermanent) },
		"LateEvent":             func() { p.LateEvent("run.start") },
		"PartitionMismatch":     func() { p.PartitionMismatch("run.start") },
		"SetBarrierPending":     func() { p.SetBarrierPending(3) },
		"BarrierFinalized":      func() { p.BarrierFinalized(true) },
		"StatsRecomputed":       func() { p.StatsRecomputed(ResultOK, time.Millisecond) },
		"SetStatsDirtyRuns":     func() { p.SetStatsDirtyRuns(3) },
		"MongoOp":               func() { p.MongoOp("bulk_write", ResultOK, time.Millisecond) },
		"Flush":                 func() { p.Flush(100, 4096, time.Millisecond) },
		"HeavyFlushWaitStarted": func() { p.HeavyFlushWaitStarted() },
		"HeavyFlushWaitDone":    func() { p.HeavyFlushWaitFinished() },
		"PGOp":                  func() { p.PGOp("upsert_tests", time.Millisecond) },
		"Published":             func() { in.Published("run.start", ResultOK, time.Millisecond) },
		"RunEndFanout":          func() { in.RunEndFanout(time.Millisecond) },
		"RequestStarted":        func() { in.RequestStarted() },
		"RequestFinished":       func() { in.RequestFinished() },
	}
}

// TestHotPathsDoNotAllocate guards the property the metric helpers promise:
// they run for every message, so recording must not create garbage, whether or
// not Setup has been called.
func TestHotPathsDoNotAllocate(t *testing.T) {
	live := newManualMetrics(t)
	idle := hotPaths(newProcessorMetrics(), newIngestionMetrics()) // never installed
	var nilProcessor *ProcessorMetrics
	var nilIngestion *IngestionMetrics
	nilCalls := hotPaths(nilProcessor, nilIngestion)

	for _, state := range []struct {
		name  string
		calls map[string]func()
	}{
		{"live", hotPaths(live.p, live.in)},
		{"not installed", idle},
		{"nil receiver", nilCalls},
	} {
		for _, name := range slices.Sorted(maps.Keys(state.calls)) {
			call := state.calls[name]
			t.Run(state.name+"/"+name, func(t *testing.T) {
				if n := testing.AllocsPerRun(200, call); n != 0 {
					t.Errorf("%v allocations per call, want 0", n)
				}
			})
		}
	}
}

package telemetry

import (
	"context"
	"errors"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel/metric"
)

// builder creates OpenTelemetry instruments and collects every creation error,
// which keeps the instrument tables linear.
type builder struct {
	meter metric.Meter
	errs  []error
}

func (b *builder) fail(err error) {
	if err != nil {
		b.errs = append(b.errs, err)
	}
}

func (b *builder) err() error { return errors.Join(b.errs...) }

// counter creates a monotonic counter. The Prometheus exporter appends _total
// to its name.
func (b *builder) counter(name, desc string) metric.Int64Counter {
	c, err := b.meter.Int64Counter(name, metric.WithDescription(desc))
	b.fail(err)
	return c
}

// seconds creates a histogram of durations. The Prometheus exporter appends
// _seconds to its name because of the unit.
func (b *builder) seconds(name, desc string, buckets []float64) metric.Float64Histogram {
	h, err := b.meter.Float64Histogram(name,
		metric.WithDescription(desc),
		metric.WithUnit("s"),
		metric.WithExplicitBucketBoundaries(buckets...))
	b.fail(err)
	return h
}

// sizes creates a histogram of dimensionless integers. The name carries its
// own suffix (_bytes, _steps), so no unit is set: the exporter would append
// the unit to the name a second time.
func (b *builder) sizes(name, desc string, buckets []float64) metric.Int64Histogram {
	h, err := b.meter.Int64Histogram(name,
		metric.WithDescription(desc),
		metric.WithExplicitBucketBoundaries(buckets...))
	b.fail(err)
	return h
}

// gauge registers an observable gauge whose series are produced by observe at
// collection time.
func (b *builder) gauge(name, desc string, observe func(metric.Int64Observer)) {
	_, err := b.meter.Int64ObservableGauge(name,
		metric.WithDescription(desc),
		metric.WithInt64Callback(func(_ context.Context, o metric.Int64Observer) error {
			observe(o)
			return nil
		}))
	b.fail(err)
}

// valueGauge registers an observable gauge reporting a process-owned value.
func (b *builder) valueGauge(name, desc string, g *gaugeValue) {
	b.gauge(name, desc, g.observe)
}

// observableGauge creates an observable gauge without a callback of its own;
// its values are reported by a callback registered with Meter.RegisterCallback.
func (b *builder) observableGauge(name, desc string) metric.Int64Observable {
	g, err := b.meter.Int64ObservableGauge(name, metric.WithDescription(desc))
	b.fail(err)
	return g
}

// observableCounter is like observableGauge for a cumulative value. The
// Prometheus exporter appends _total to its name.
func (b *builder) observableCounter(name, desc string) metric.Int64Observable {
	c, err := b.meter.Int64ObservableCounter(name, metric.WithDescription(desc))
	b.fail(err)
	return c
}

// gaugeValue is a process-owned value reported through an observable gauge.
// Keeping the value outside of the OpenTelemetry instrument makes it
// independent of Setup and Shutdown, and the hot path a single atomic
// operation. A gauge is only reported once it has been written, so a service
// does not export gauges of components it does not run.
type gaugeValue struct {
	v    atomic.Int64
	used atomic.Bool
}

func (g *gaugeValue) set(n int64) {
	g.v.Store(n)
	g.markUsed()
}

func (g *gaugeValue) add(delta int64) {
	g.v.Add(delta)
	g.markUsed()
}

func (g *gaugeValue) markUsed() {
	if !g.used.Load() {
		g.used.Store(true)
	}
}

func (g *gaugeValue) observe(o metric.Int64Observer) {
	if g.used.Load() {
		o.Observe(g.v.Load())
	}
}

// seconds converts d for a histogram; negative durations (clock steps) are
// recorded as zero.
func seconds(d time.Duration) float64 {
	if d < 0 {
		return 0
	}
	return d.Seconds()
}

// nonNegative converts n for an Int64 histogram.
func nonNegative(n int) int64 {
	if n < 0 {
		return 0
	}
	return int64(n)
}

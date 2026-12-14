package consumer

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	eventmodel "github.com/stanterprise/observer/internal/event"
	"github.com/stanterprise/observer/internal/telemetry"
)

// TestNATSEngineMetrics runs the engine against a real NATS server, publishes
// N events and checks the scraped metrics: handled == N and a partition lag
// series for every durable.
func TestNATSEngineMetrics(t *testing.T) {
	const partitions, total = 4, 40
	env := newNATSEnv(t, partitions)
	tel := startTestTelemetry(t)

	var handled atomic.Int32
	dispatch := func(context.Context, eventmodel.Event) error { handled.Add(1); return nil }

	_, js := connectJS(t, env.url)
	telemetry.Processor().SetWorkers(env.engineConfig().Workers)
	eng := newEngine(js, env.engineConfig(), dispatch, slog.New(slog.NewTextHandler(io.Discard, nil)), newProcessorTelemetry())
	lp := newLagPoller(telemetry.Processor(), nil)
	lp.interval = 100 * time.Millisecond
	eng.lag = lp
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- eng.run(ctx) }()
	defer func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("engine run: %v", err)
			}
		case <-time.After(30 * time.Second):
			t.Error("engine did not stop")
		}
	}()

	for i := 0; i < total; i++ {
		env.publishKeyed(t, fmt.Sprintf("run-%d", i%7), fmt.Sprintf("t-%d", i), "x")
	}
	eventually(t, 20*time.Second, "all events handled", func() bool { return handled.Load() == total })
	eventually(t, 20*time.Second, "metrics", func() bool {
		v, ok := sampleValue(scrapeBody(t, tel), "observer_processor_messages_total", `type="test.begin"`, `result="ok"`)
		return ok && v == total
	})

	body := scrapeBody(t, tel)
	requireSample(t, body, "observer_processor_messages_total", total, `type="test.begin"`, `result="ok"`)
	requireSample(t, body, "observer_processor_workers", float64(env.engineConfig().Workers))
	eventually(t, 10*time.Second, "partition lag series", func() bool {
		b := scrapeBody(t, tel)
		n := 0
		for _, l := range strings.Split(b, "\n") {
			if strings.HasPrefix(l, "observer_processor_pending_messages{") {
				n++
			}
		}
		return n >= partitions
	})
}

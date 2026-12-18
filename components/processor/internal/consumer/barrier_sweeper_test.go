package consumer

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	eventmodel "github.com/stanterprise/observer/internal/event"
	events "github.com/stanterprise/proto-go/testsystem/v1/events"
)

type markerCall struct {
	runID, executionID           string
	partition, partitionsExpects int
}

// fakeRunEndStore records the calls of the run.end handling.
type fakeRunEndStore struct {
	mu        sync.Mutex
	direct    []*events.TestRunEndEventRequest
	markers   []markerCall
	finalize  bool // HandleRunEndMarker reports a finalize
	finalized map[finalizedKey]bool
	lookups   int
	lookupErr error
	sweeps    []time.Duration
	sweepN    int
	sweepErr  error
}

func (f *fakeRunEndStore) HandleRunEnd(_ context.Context, ev *events.TestRunEndEventRequest) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.direct = append(f.direct, ev)
	return nil
}

func (f *fakeRunEndStore) HandleRunEndMarker(_ context.Context, ev *events.TestRunEndEventRequest, partition, expected int) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.markers = append(f.markers, markerCall{ev.RunId, ev.ExecutionId, partition, expected})
	return f.finalize, nil
}

func (f *fakeRunEndStore) IsRunEndFinalized(_ context.Context, runID, executionID string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lookups++
	return f.finalized[finalizedKey{runID, executionID}], f.lookupErr
}

func (f *fakeRunEndStore) FinalizeStaleRunEndBarriers(_ context.Context, olderThan time.Duration) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sweeps = append(f.sweeps, olderThan)
	return f.sweepN, f.sweepErr
}

func (f *fakeRunEndStore) snapshot() (direct, markers, lookups, sweeps int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.direct), len(f.markers), f.lookups, len(f.sweeps)
}

type lateMetrics struct {
	noopMetrics
	late atomic.Int32
}

func (m *lateMetrics) LateEvent(string) { m.late.Add(1) }

func newBarrierTestConsumer(store runEndStore) (*NATSConsumer, *lateMetrics) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	metrics := &lateMetrics{}
	return &NATSConsumer{
		logger: logger, runEnd: store, partitions: 16, finalized: newFinalizedCache(), metrics: metrics,
		stats: newStatsScheduler(&noopRecomputer{}, statsSchedulerConfig{Debounce: time.Hour}, logger),
	}, metrics
}

type noopRecomputer struct{}

func (*noopRecomputer) RecomputeRunStats(context.Context, string) error { return nil }

func runEndEvent(t *testing.T, runID, execID string) eventmodel.Event {
	t.Helper()
	data, err := json.Marshal(map[string]any{"run_id": runID, "execution_id": execID, "final_status": "PASSED"})
	if err != nil {
		t.Fatal(err)
	}
	return eventmodel.Event{Type: eventmodel.EventTypeRunEnd, Timestamp: time.Now(), Data: data}
}

func TestRunEndRoutesPartitionedToBarrierAndLegacyToDirect(t *testing.T) {
	store := &fakeRunEndStore{finalize: true}
	c, _ := newBarrierTestConsumer(store)
	ev := runEndEvent(t, "run-1", "exec-1")

	// Partitioned subject: the marker goes to the barrier with the stream's partition count.
	if err := c.dispatchEvent(WithEventMeta(context.Background(), EventMeta{Partition: 5, Delivered: 1}), ev); err != nil {
		t.Fatal(err)
	}
	direct, markers, _, _ := store.snapshot()
	if direct != 0 || markers != 1 {
		t.Fatalf("partitioned: direct=%d markers=%d", direct, markers)
	}
	if got := store.markers[0]; got != (markerCall{"run-1", "exec-1", 5, 16}) {
		t.Fatalf("marker call = %+v", got)
	}
	if finalized, known := c.finalized.lookup("run-1", "exec-1"); !finalized || !known {
		t.Fatal("finalize was not remembered for late event detection")
	}

	// Legacy subject and no delivery metadata: direct finalize, like before.
	for name, ctx := range map[string]context.Context{
		"legacy":  WithEventMeta(context.Background(), EventMeta{Partition: LegacyPartition, Delivered: 1}),
		"no meta": context.Background(),
	} {
		if err := c.dispatchEvent(ctx, ev); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
	direct, markers, _, _ = store.snapshot()
	if direct != 2 || markers != 1 {
		t.Fatalf("legacy: direct=%d markers=%d", direct, markers)
	}
}

func TestRunEndMarkerNeedsPartitionCountAndStore(t *testing.T) {
	store := &fakeRunEndStore{}
	c, _ := newBarrierTestConsumer(store)
	c.partitions = 0
	ctx := WithEventMeta(context.Background(), EventMeta{Partition: 1})
	if err := c.dispatchEvent(ctx, runEndEvent(t, "r", "e")); err == nil {
		t.Fatal("expected an error without a partition count")
	}

	c, _ = newBarrierTestConsumer(nil)
	if err := c.dispatchEvent(ctx, runEndEvent(t, "r", "e")); err != nil {
		t.Fatalf("run.end without PostgreSQL must be a no-op: %v", err)
	}
}

func TestNoteLateEvent(t *testing.T) {
	partitioned := WithEventMeta(context.Background(), EventMeta{Partition: 3})
	legacy := WithEventMeta(context.Background(), EventMeta{Partition: LegacyPartition})
	key := finalizedKey{"run-1", "exec-1"}

	t.Run("finalized in PG", func(t *testing.T) {
		store := &fakeRunEndStore{finalized: map[finalizedKey]bool{key: true}}
		c, metrics := newBarrierTestConsumer(store)
		c.noteLateEvent(partitioned, "test.end", "run-1", "exec-1", true)
		c.noteLateEvent(partitioned, "test.end", "run-1", "exec-1", true)
		if metrics.late.Load() != 2 || c.stats.pending() != 1 {
			t.Fatalf("late=%d pending=%d", metrics.late.Load(), c.stats.pending())
		}
		if _, _, lookups, _ := store.snapshot(); lookups != 1 {
			t.Fatalf("lookups = %d, the answer must be cached", lookups)
		}
	})
	t.Run("not finalized is cached briefly", func(t *testing.T) {
		store := &fakeRunEndStore{}
		c, metrics := newBarrierTestConsumer(store)
		for i := 0; i < 5; i++ {
			c.noteLateEvent(partitioned, "test.end", "run-1", "exec-1", true)
		}
		if _, _, lookups, _ := store.snapshot(); lookups != 1 || metrics.late.Load() != 0 || c.stats.pending() != 0 {
			t.Fatalf("lookups=%d late=%d pending=%d", lookups, metrics.late.Load(), c.stats.pending())
		}
	})
	t.Run("test.begin only uses the cache", func(t *testing.T) {
		store := &fakeRunEndStore{finalized: map[finalizedKey]bool{key: true}}
		c, metrics := newBarrierTestConsumer(store)
		c.noteLateEvent(partitioned, "test.begin", "run-1", "exec-1", false)
		if _, _, lookups, _ := store.snapshot(); lookups != 0 || metrics.late.Load() != 0 {
			t.Fatalf("lookups=%d late=%d", lookups, metrics.late.Load())
		}
		c.finalized.markFinalized("run-1", "exec-1")
		c.noteLateEvent(partitioned, "test.begin", "run-1", "exec-1", false)
		if metrics.late.Load() != 1 {
			t.Fatal("cached finalize not reported")
		}
	})
	t.Run("legacy deliveries and lookup errors are ignored", func(t *testing.T) {
		store := &fakeRunEndStore{finalized: map[finalizedKey]bool{key: true}}
		c, metrics := newBarrierTestConsumer(store)
		c.noteLateEvent(legacy, "test.end", "run-1", "exec-1", true)
		c.noteLateEvent(context.Background(), "test.end", "run-1", "exec-1", true)
		store.lookupErr = context.DeadlineExceeded
		c.noteLateEvent(partitioned, "test.end", "run-1", "exec-1", true)
		if _, _, lookups, _ := store.snapshot(); lookups != 1 || metrics.late.Load() != 0 {
			t.Fatalf("lookups=%d late=%d", lookups, metrics.late.Load())
		}
	})
	t.Run("zero value consumer", func(t *testing.T) {
		(&NATSConsumer{}).noteLateEvent(partitioned, "test.end", "r", "e", true)
	})
}

func TestFinalizedCacheExpiryAndBound(t *testing.T) {
	now := time.Now()
	f := newFinalizedCache()
	f.now = func() time.Time { return now }

	f.remember("r", "negative", false)
	f.markFinalized("r", "positive")
	now = now.Add(notFinalizedCacheTTL + time.Second)
	if _, known := f.lookup("r", "negative"); known {
		t.Fatal("negative entry must expire quickly")
	}
	if finalized, known := f.lookup("r", "positive"); !finalized || !known {
		t.Fatal("finalized entry must outlive the negative TTL")
	}
	now = now.Add(finalizedCacheTTL)
	if _, known := f.lookup("r", "positive"); known {
		t.Fatal("finalized entry must expire")
	}

	for i := 0; i < finalizedCacheSize+10; i++ {
		f.markFinalized("run", string(rune('a'+i%26))+time.Duration(i).String())
	}
	f.mu.Lock()
	size := len(f.entries)
	f.mu.Unlock()
	if size > finalizedCacheSize {
		t.Fatalf("cache grew to %d entries", size)
	}
	var nilCache *finalizedCache
	nilCache.markFinalized("a", "b")
	if _, known := nilCache.lookup("a", "b"); known {
		t.Fatal("nil cache must miss")
	}
}

func TestBarrierSweeperRunsPeriodicallyAndStops(t *testing.T) {
	store := &fakeRunEndStore{sweepN: 2}
	s := newBarrierSweeper(store, 90*time.Second, nil)
	s.interval = 5 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); s.Run(ctx) }()
	eventually(t, 5*time.Second, "three sweeps", func() bool { _, _, _, n := store.snapshot(); return n >= 3 })
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("sweeper did not stop")
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	for _, d := range store.sweeps {
		if d != 90*time.Second {
			t.Fatalf("threshold = %s", d)
		}
	}
}

func TestBarrierSweeperSurvivesErrorsAndDefaults(t *testing.T) {
	store := &fakeRunEndStore{sweepErr: context.DeadlineExceeded}
	s := newBarrierSweeper(store, 0, nil)
	if s.timeout != DefaultRunEndBarrierTimeout || s.interval != barrierSweepInterval {
		t.Fatalf("defaults: %+v", s)
	}
	s.interval = 5 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	go s.Run(ctx)
	eventually(t, 5*time.Second, "sweeps despite errors", func() bool { _, _, _, n := store.snapshot(); return n >= 2 })
	cancel()
	(*barrierSweeper)(nil).Run(context.Background())
}

func TestConfigNormalizeRunEndBarrierTimeout(t *testing.T) {
	cfg := NATSConsumerConfig{URL: "nats://x"}
	if err := cfg.normalize(); err != nil || cfg.RunEndBarrierTimeout != DefaultRunEndBarrierTimeout {
		t.Fatalf("default: %v %s", err, cfg.RunEndBarrierTimeout)
	}
	cfg = NATSConsumerConfig{URL: "nats://x", RunEndBarrierTimeout: -time.Second}
	if err := cfg.normalize(); err == nil {
		t.Fatal("negative timeout must be rejected")
	}
}

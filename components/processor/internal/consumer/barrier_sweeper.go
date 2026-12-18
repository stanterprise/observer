package consumer

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	events "github.com/stanterprise/proto-go/testsystem/v1/events"
)

// Defaults and tunables of the run.end barrier (plan 4.5).
const (
	// DefaultRunEndBarrierTimeout is the default RunEndBarrierTimeout: the age
	// after which a barrier that still misses markers is finalized as partial.
	DefaultRunEndBarrierTimeout = 2 * time.Minute

	finalizedCacheSize     = 8192
	finalizedCacheTTL      = time.Hour
	notFinalizedCacheTTL   = 5 * time.Second
	finalizedLookupTimeout = 5 * time.Second
	barrierSweepTimeout    = time.Minute
)

// barrierSweepInterval is how often the sweeper looks for stale barriers.
// A variable so that tests can shorten it.
var barrierSweepInterval = 30 * time.Second

// runEndStore is the part of the PostgreSQL repository the run.end handling
// uses. *postgres.PostgresRepository implements it; tests substitute a fake.
type runEndStore interface {
	// HandleRunEnd finalizes an execution directly (legacy subjects).
	HandleRunEnd(ctx context.Context, event *events.TestRunEndEventRequest) error
	// HandleRunEndMarker records the marker of one partition and finalizes
	// the execution when all partitionsExpected markers have arrived.
	HandleRunEndMarker(ctx context.Context, event *events.TestRunEndEventRequest, partition, partitionsExpected int) (finalized bool, err error)
	// IsRunEndFinalized reports whether the barrier of the execution is finalized.
	IsRunEndFinalized(ctx context.Context, runID, executionID string) (bool, error)
	// FinalizeStaleRunEndBarriers finalizes the barriers older than olderThan as partial.
	FinalizeStaleRunEndBarriers(ctx context.Context, olderThan time.Duration) (int, error)
}

// runEndRepo returns the store of run.end barriers, nil when PostgreSQL is
// not configured.
func (c *NATSConsumer) runEndRepo() runEndStore {
	if c.runEnd != nil {
		return c.runEnd
	}
	if c.pgRepo != nil && c.pgRepo.IsConfigured() {
		return c.pgRepo
	}
	return nil
}

// handleRunEndMarker processes a run.end marker consumed from a partitioned
// subject: it feeds the barrier, which finalizes the execution once the markers
// of every partition were handled. It never touches the legacy integrity
// counters or the deferral queue.
func (c *NATSConsumer) handleRunEndMarker(ctx context.Context, req *events.TestRunEndEventRequest, partition int) error {
	store := c.runEndRepo()
	if store == nil {
		return nil
	}
	if c.partitions < 1 {
		return errors.New("run end marker: partition count is not configured")
	}
	pgStart := time.Now()
	finalized, err := store.HandleRunEndMarker(ctx, req, partition, c.partitions)
	observePG("run_end_marker", pgStart)
	if err != nil {
		return err
	}
	if finalized {
		c.finalized.markFinalized(req.RunId, req.ExecutionId)
		if c.barrier != nil {
			c.barrier.Finalized(false)
		}
		c.logger.Info("run end finalized", "run_id", req.RunId, "execution_id", req.ExecutionId, "status", req.FinalStatus)
	}
	return nil
}

// noteLateEvent detects an event that arrives for an execution whose run.end
// barrier is already finalized: its source's ordering was violated (or the
// sweeper finalized the run without all markers). The event has been processed
// normally; here it is logged, counted and the run is marked dirty so that its
// stats are recomputed. Only partitioned deliveries are checked. With lookup
// false only the in-process cache is consulted (free); otherwise a miss costs
// one indexed primary-key lookup, itself cached for notFinalizedCacheTTL. A
// lookup failure is ignored: detection is best effort and must never fail the
// event.
func (c *NATSConsumer) noteLateEvent(ctx context.Context, eventType, runID, executionID string, lookup bool) {
	if c.finalized == nil || runID == "" {
		return
	}
	if meta, ok := MetaFromContext(ctx); !ok || meta.legacy() {
		return
	}
	late, known := c.finalized.lookup(runID, executionID)
	if !known {
		store := c.runEndRepo()
		if !lookup || store == nil {
			return
		}
		lctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), finalizedLookupTimeout)
		defer cancel()
		var err error
		if late, err = store.IsRunEndFinalized(lctx, runID, executionID); err != nil {
			c.logger.Debug("late event check failed", "run_id", runID, "execution_id", executionID, "error", err)
			return
		}
		c.finalized.remember(runID, executionID, late)
	}
	if !late {
		return
	}
	c.logger.Warn("event arrived after its run.end barrier was finalized",
		"type", eventType, "run_id", runID, "execution_id", executionID)
	if c.metrics != nil {
		c.metrics.LateEvent(eventType)
	}
	c.stats.MarkDirty(runID)
}

type finalizedKey struct{ runID, executionID string }

type finalizedEntry struct {
	finalized bool
	expires   time.Time
}

// finalizedCache remembers which (run, execution) barriers are finalized.
// Finalized entries live for finalizedCacheTTL; "not finalized" answers only
// for notFinalizedCacheTTL because another replica may finalize at any time.
// It is bounded: when full, expired entries are dropped and, if that is not
// enough, the cache is cleared. A nil *finalizedCache is valid and always misses.
type finalizedCache struct {
	mu      sync.Mutex
	entries map[finalizedKey]finalizedEntry
	now     func() time.Time
}

func newFinalizedCache() *finalizedCache {
	return &finalizedCache{entries: make(map[finalizedKey]finalizedEntry), now: time.Now}
}

func (f *finalizedCache) markFinalized(runID, executionID string) {
	f.remember(runID, executionID, true)
}

func (f *finalizedCache) remember(runID, executionID string, finalized bool) {
	if f == nil {
		return
	}
	ttl := notFinalizedCacheTTL
	if finalized {
		ttl = finalizedCacheTTL
	}
	now := f.now()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.entries) >= finalizedCacheSize {
		for k, e := range f.entries {
			if !now.Before(e.expires) {
				delete(f.entries, k)
			}
		}
		if len(f.entries) >= finalizedCacheSize {
			clear(f.entries)
		}
	}
	f.entries[finalizedKey{runID, executionID}] = finalizedEntry{finalized: finalized, expires: now.Add(ttl)}
}

// lookup returns the cached answer; known is false on a miss or expired entry.
func (f *finalizedCache) lookup(runID, executionID string) (finalized, known bool) {
	if f == nil {
		return false, false
	}
	k := finalizedKey{runID, executionID}
	now := f.now()
	f.mu.Lock()
	defer f.mu.Unlock()
	e, ok := f.entries[k]
	if !ok {
		return false, false
	}
	if !now.Before(e.expires) {
		delete(f.entries, k)
		return false, false
	}
	return e.finalized, true
}

// barrierSweeper finalizes run.end barriers that have waited longer than the
// timeout for their markers (a partially failed fan-out or a lost marker),
// using the payload stored by the first marker. Replicas need no leader
// election: the repository finalizes each barrier under its row lock with
// SKIP LOCKED and re-checks that it is still open, so concurrent sweepers
// finalize every barrier exactly once.
type barrierSweeper struct {
	store    runEndStore
	timeout  time.Duration
	interval time.Duration
	logger   *slog.Logger
	metrics  barrierMetrics
}

// barrierMetrics is the instrumentation hook of the run.end barrier.
type barrierMetrics interface {
	// Finalized reports a finalized barrier; partial is set when the sweeper
	// finalized it before every partition marker had arrived.
	Finalized(partial bool)
	// Pending reports the cluster-wide number of open barriers.
	Pending(n int)
}

type noopBarrierMetrics struct{}

func (noopBarrierMetrics) Finalized(bool) {}
func (noopBarrierMetrics) Pending(int)    {}

// barrierCounter is optionally implemented by a runEndStore that can count the
// open barriers (a cluster-wide number, so every replica reports the same).
type barrierCounter interface {
	CountOpenRunEndBarriers(ctx context.Context) (int, error)
}

func newBarrierSweeper(store runEndStore, timeout time.Duration, logger *slog.Logger) *barrierSweeper {
	if logger == nil {
		logger = slog.Default()
	}
	if timeout <= 0 {
		timeout = DefaultRunEndBarrierTimeout
	}
	return &barrierSweeper{store: store, timeout: timeout, interval: barrierSweepInterval, logger: logger, metrics: noopBarrierMetrics{}}
}

// Run sweeps once immediately and then every interval until ctx is cancelled.
func (s *barrierSweeper) Run(ctx context.Context) {
	if s == nil || s.store == nil {
		return
	}
	s.sweep(ctx)
	ticker := time.NewTicker(s.interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.sweep(ctx)
		}
	}
}

func (s *barrierSweeper) sweep(ctx context.Context) int {
	sctx, cancel := context.WithTimeout(ctx, barrierSweepTimeout)
	defer cancel()
	n, err := s.store.FinalizeStaleRunEndBarriers(sctx, s.timeout)
	if err != nil && ctx.Err() == nil {
		s.logger.Error("run end barrier sweep failed", "finalized", n, "error", err)
	}
	if n > 0 {
		s.logger.Warn("run end barriers finalized by the sweeper", "count", n, "timeout", s.timeout)
		for i := 0; i < n; i++ {
			s.metrics.Finalized(true)
		}
	}
	s.reportPending(ctx)
	return n
}

// reportPending samples the open barriers when the store can count them. A
// failure keeps the previous gauge value: it must never affect the sweep.
func (s *barrierSweeper) reportPending(ctx context.Context) {
	counter, ok := s.store.(barrierCounter)
	if !ok {
		return
	}
	cctx, cancel := context.WithTimeout(ctx, finalizedLookupTimeout)
	defer cancel()
	pending, err := counter.CountOpenRunEndBarriers(cctx)
	if err != nil {
		s.logger.Debug("run end barrier count failed", "error", err)
		return
	}
	s.metrics.Pending(pending)
}

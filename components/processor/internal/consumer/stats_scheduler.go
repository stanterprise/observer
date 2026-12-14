package consumer

import (
	"context"
	"log/slog"
	"sync"
	"time"
)

// Defaults of the run stats scheduler (plan 4.6).
const (
	DefaultStatsDebounce = time.Second

	statsParallelism      = 4
	statsMaxBackoff       = 30 * time.Second
	statsRecomputeTimeout = 30 * time.Second
)

// RunStatsRecomputer rebuilds the run_stats row of a run from its test rows.
// *postgres.PostgresRepository implements it.
type RunStatsRecomputer interface {
	RecomputeRunStats(ctx context.Context, runID string) error
}

// statsMetrics is the instrumentation hook of the stats scheduler.
type statsMetrics interface {
	// Recomputed reports one recompute attempt of a run; err is nil on success.
	Recomputed(d time.Duration, err error)
	// Pending reports the number of runs waiting for a recompute.
	Pending(n int)
}

type noopStatsMetrics struct{}

func (noopStatsMetrics) Recomputed(time.Duration, error) {}
func (noopStatsMetrics) Pending(int)                     {}

type statsSchedulerConfig struct {
	// Debounce is the tick interval: a run marked dirty is recomputed at most
	// once per tick, however many tests finished in between.
	Debounce time.Duration
	// Parallelism bounds the concurrent recomputes (default statsParallelism).
	Parallelism int
	// MaxBackoff caps the retry delay of a failing run (default statsMaxBackoff).
	MaxBackoff time.Duration
	Metrics    statsMetrics
}

type dirtyRun struct {
	// notBefore is the earliest time the run may be recomputed (retry backoff).
	notBefore time.Time
}

// statsScheduler debounces run_stats recomputes. Handlers mark a run dirty
// after committing a change that affects the run totals; Run recomputes every
// dirty run once per tick. A run marked while its recompute is running is
// recomputed again on a later tick, and a failed recompute keeps the run dirty
// with an exponential backoff, so no change is lost. A nil *statsScheduler is
// valid and ignores marks.
type statsScheduler struct {
	rec    RunStatsRecomputer
	logger *slog.Logger
	cfg    statsSchedulerConfig

	mu       sync.Mutex
	dirty    map[string]dirtyRun
	failures map[string]int
}

func newStatsScheduler(rec RunStatsRecomputer, cfg statsSchedulerConfig, logger *slog.Logger) *statsScheduler {
	if logger == nil {
		logger = slog.Default()
	}
	if cfg.Debounce <= 0 {
		cfg.Debounce = DefaultStatsDebounce
	}
	if cfg.Parallelism <= 0 {
		cfg.Parallelism = statsParallelism
	}
	if cfg.MaxBackoff <= 0 {
		cfg.MaxBackoff = statsMaxBackoff
	}
	if cfg.Metrics == nil {
		cfg.Metrics = noopStatsMetrics{}
	}
	return &statsScheduler{
		rec:      rec,
		logger:   logger,
		cfg:      cfg,
		dirty:    make(map[string]dirtyRun),
		failures: make(map[string]int),
	}
}

// MarkDirty schedules a recompute of the run. It is cheap, never blocks on I/O
// and is safe for concurrent use.
func (s *statsScheduler) MarkDirty(runID string) {
	if s == nil || runID == "" {
		return
	}
	s.mu.Lock()
	if _, ok := s.dirty[runID]; !ok {
		s.dirty[runID] = dirtyRun{}
		s.cfg.Metrics.Pending(len(s.dirty))
	}
	s.mu.Unlock()
}

// Run recomputes the dirty runs every Debounce until ctx is cancelled. A
// recompute that has started always completes (bounded by
// statsRecomputeTimeout) so cancelling never aborts a transaction midway.
// Run does not flush: call Flush afterwards.
func (s *statsScheduler) Run(ctx context.Context) {
	if s == nil {
		return
	}
	ticker := time.NewTicker(s.cfg.Debounce)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.process(context.WithoutCancel(ctx), s.take(time.Now(), false, nil))
		}
	}
}

// Flush recomputes every dirty run now, ignoring retry backoff, until none is
// left or ctx expires. A run whose recompute fails during the flush is not
// retried within it and stays dirty. It returns the number of runs still dirty.
func (s *statsScheduler) Flush(ctx context.Context) int {
	if s == nil {
		return 0
	}
	failed := make(map[string]bool)
	for ctx.Err() == nil {
		runs := s.take(time.Now(), true, failed)
		if len(runs) == 0 {
			break
		}
		for _, id := range s.process(ctx, runs) {
			failed[id] = true
		}
	}
	s.mu.Lock()
	left := len(s.dirty)
	s.mu.Unlock()
	if left > 0 {
		s.logger.Warn("stats flush left runs stale", "runs", left, "error", ctx.Err())
	}
	return left
}

// take removes and returns the runs to recompute: those whose backoff has
// elapsed (or all when force is set), except skip.
func (s *statsScheduler) take(now time.Time, force bool, skip map[string]bool) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var runs []string
	for id, d := range s.dirty {
		if skip[id] || (!force && now.Before(d.notBefore)) {
			continue
		}
		delete(s.dirty, id)
		runs = append(runs, id)
	}
	if len(runs) > 0 {
		s.cfg.Metrics.Pending(len(s.dirty))
	}
	return runs
}

// process recomputes runs with bounded parallelism and returns those that failed.
func (s *statsScheduler) process(ctx context.Context, runs []string) []string {
	if len(runs) == 0 {
		return nil
	}
	var (
		wg       sync.WaitGroup
		failedMu sync.Mutex
		failed   []string
		sem      = make(chan struct{}, s.cfg.Parallelism)
	)
	for _, id := range runs {
		sem <- struct{}{}
		wg.Add(1)
		go func(id string) {
			defer wg.Done()
			defer func() { <-sem }()
			if !s.recompute(ctx, id) {
				failedMu.Lock()
				failed = append(failed, id)
				failedMu.Unlock()
			}
		}(id)
	}
	wg.Wait()
	return failed
}

func (s *statsScheduler) recompute(ctx context.Context, runID string) bool {
	rctx, cancel := context.WithTimeout(ctx, statsRecomputeTimeout)
	defer cancel()
	start := time.Now()
	err := s.rec.RecomputeRunStats(rctx, runID)
	s.cfg.Metrics.Recomputed(time.Since(start), err)

	s.mu.Lock()
	defer s.mu.Unlock()
	if err == nil {
		delete(s.failures, runID)
		return true
	}
	n := s.failures[runID] + 1
	s.failures[runID] = n
	backoff := s.backoff(n)
	s.dirty[runID] = dirtyRun{notBefore: time.Now().Add(backoff)}
	s.cfg.Metrics.Pending(len(s.dirty))
	s.logger.Warn("run stats recompute failed; will retry",
		"run_id", runID, "attempt", n, "retry_in", backoff, "error", err)
	return false
}

// backoff is Debounce doubled per consecutive failure, capped at MaxBackoff.
func (s *statsScheduler) backoff(failures int) time.Duration {
	d := s.cfg.Debounce
	for i := 1; i < failures && d < s.cfg.MaxBackoff; i++ {
		d *= 2
	}
	return min(d, s.cfg.MaxBackoff)
}

package consumer

import (
	"context"
	"log/slog"
	"time"
)

// Tunables of the canonical run_stats backfill. Variables so that tests can shorten them.
var (
	canonicalBackfillBatch = 100
	canonicalBackfillPause = 200 * time.Millisecond
	canonicalBackfillRetry = 30 * time.Second
)

// canonicalBackfillStore is the part of the PostgreSQL repository the backfill uses.
type canonicalBackfillStore interface {
	PendingCanonicalRunStats(ctx context.Context, afterRunID string, limit int) ([]string, error)
	RunStatsRecomputer
}

// backfillCanonicalRunStats recomputes, once, every run_stats row that predates the canonical
// outcome counts, in run id order and small paced batches so that it does not compete with event
// processing. A run whose recompute fails is skipped until the next processor start. Recomputes are
// idempotent and serialised per run, so concurrent replicas are safe. It returns when every row
// was visited or ctx is cancelled.
func backfillCanonicalRunStats(ctx context.Context, store canonicalBackfillStore, logger *slog.Logger) {
	if logger == nil {
		logger = slog.Default()
	}
	after, done, failed := "", 0, 0
	for {
		ids, err := store.PendingCanonicalRunStats(ctx, after, canonicalBackfillBatch)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			logger.Warn("canonical run stats backfill: list failed", "error", err)
			if !sleepCtx(ctx, canonicalBackfillRetry) {
				return
			}
			continue
		}
		if len(ids) == 0 {
			if done > 0 || failed > 0 {
				logger.Info("canonical run stats backfill finished", "runs", done, "failed", failed)
			}
			return
		}
		for _, id := range ids {
			rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), statsRecomputeTimeout)
			err := store.RecomputeRunStats(rctx, id)
			cancel()
			if err != nil {
				failed++
				logger.Warn("canonical run stats backfill: recompute failed", "run_id", id, "error", err)
			} else {
				done++
			}
			if ctx.Err() != nil {
				return
			}
		}
		after = ids[len(ids)-1]
		if !sleepCtx(ctx, canonicalBackfillPause) {
			return
		}
	}
}

// sleepCtx waits for d and reports false when ctx is cancelled first.
func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

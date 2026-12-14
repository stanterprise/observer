package mongodb

import (
	"context"
	"sync"
	"sync/atomic"
	"time"
)

// flushGate bounds how many heavy flushes may hold their decoded step tree at
// the same time. It is a context-aware counting semaphore that also exposes how
// many callers are blocked on it, for telemetry.
type flushGate struct {
	slots   chan struct{}
	waiters atomic.Int64
	active  atomic.Int64
}

func newFlushGate(limit int) *flushGate {
	if limit < 1 {
		limit = 1
	}
	return &flushGate{slots: make(chan struct{}, limit)}
}

// acquire blocks until a slot is free or ctx is done. The returned release
// function is idempotent, so callers can defer it and also call it early.
func (g *flushGate) acquire(ctx context.Context) (release func(), err error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	select {
	case g.slots <- struct{}{}:
	default:
		g.waiters.Add(1)
		select {
		case g.slots <- struct{}{}:
			g.waiters.Add(-1)
		case <-ctx.Done():
			g.waiters.Add(-1)
			return nil, ctx.Err()
		}
	}

	g.active.Add(1)
	var once sync.Once
	return func() {
		once.Do(func() {
			g.active.Add(-1)
			<-g.slots
		})
	}, nil
}

// waiting reports how many callers are currently blocked in acquire.
func (g *flushGate) waiting() int { return int(g.waiters.Load()) }

// holders reports how many slots are currently held.
func (g *flushGate) holders() int { return int(g.active.Load()) }

// maxRefreshLimiterKeys caps the number of tests the TTL refresh limiter
// remembers. Evicting a key only means that test may refresh once earlier than
// its interval, which is harmless.
const maxRefreshLimiterKeys = 100_000

// refreshLimiter rate-limits TTL refreshes per test attempt. A key is allowed
// at most once per interval; entries older than the interval are equivalent to
// "never refreshed", so they are purged (at most once per interval) and the map
// size tracks the tests refreshed within the last interval instead of growing
// with every test the process has ever seen.
type refreshLimiter struct {
	mu        sync.Mutex
	interval  time.Duration
	maxKeys   int
	last      map[string]time.Time
	nextPurge time.Time
}

func newRefreshLimiter(interval time.Duration, maxKeys int) *refreshLimiter {
	if maxKeys < 1 {
		maxKeys = maxRefreshLimiterKeys
	}
	return &refreshLimiter{
		interval: interval,
		maxKeys:  maxKeys,
		last:     make(map[string]time.Time),
	}
}

// allow reports whether key may be refreshed at now and, if so, records the
// refresh. An unknown key (first event for a test, or the first event after a
// process takeover) is always allowed.
func (l *refreshLimiter) allow(key string, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()

	if last, ok := l.last[key]; ok && now.Sub(last) < l.interval {
		return false
	}

	l.purgeLocked(now)
	if _, known := l.last[key]; !known && len(l.last) >= l.maxKeys {
		for evicted := range l.last {
			delete(l.last, evicted)
			break
		}
	}
	l.last[key] = now
	return true
}

// forget drops key, e.g. once the test was flushed or a refresh failed.
func (l *refreshLimiter) forget(key string) {
	l.mu.Lock()
	delete(l.last, key)
	l.mu.Unlock()
}

// size reports how many keys are tracked.
func (l *refreshLimiter) size() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.last)
}

func (l *refreshLimiter) purgeLocked(now time.Time) {
	if now.Before(l.nextPurge) {
		return
	}
	l.nextPurge = now.Add(l.interval)
	for key, last := range l.last {
		if now.Sub(last) >= l.interval {
			delete(l.last, key)
		}
	}
}

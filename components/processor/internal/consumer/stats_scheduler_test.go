package consumer

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type fakeRecomputer struct {
	mu      sync.Mutex
	calls   map[string]int
	fail    map[string]int // remaining failures per run
	hook    func(runID string)
	running atomic.Int32
	peak    atomic.Int32
}

func newFakeRecomputer() *fakeRecomputer {
	return &fakeRecomputer{calls: map[string]int{}, fail: map[string]int{}}
}

func (f *fakeRecomputer) RecomputeRunStats(_ context.Context, runID string) error {
	n := f.running.Add(1)
	for {
		p := f.peak.Load()
		if n <= p || f.peak.CompareAndSwap(p, n) {
			break
		}
	}
	defer f.running.Add(-1)
	if f.hook != nil {
		f.hook(runID)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls[runID]++
	if f.fail[runID] > 0 {
		f.fail[runID]--
		return errors.New("boom")
	}
	return nil
}

func (f *fakeRecomputer) count(runID string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[runID]
}

func (s *statsScheduler) pending() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.dirty)
}

func tickOnce(s *statsScheduler) []string {
	return s.process(context.Background(), s.take(time.Now(), false, nil))
}

func TestStatsSchedulerNilIsSafe(t *testing.T) {
	var s *statsScheduler
	s.MarkDirty("r")
	s.Run(context.Background())
	if s.Flush(context.Background()) != 0 {
		t.Fatal("nil flush must report nothing left")
	}
}

func TestStatsSchedulerCoalescesMarksIntoOneRecompute(t *testing.T) {
	f := newFakeRecomputer()
	s := newStatsScheduler(f, statsSchedulerConfig{Debounce: time.Second}, nil)
	for i := 0; i < 100; i++ {
		s.MarkDirty("a")
	}
	s.MarkDirty("b")
	s.MarkDirty("")
	tickOnce(s)
	if f.count("a") != 1 || f.count("b") != 1 {
		t.Fatalf("calls a=%d b=%d, want 1 each", f.count("a"), f.count("b"))
	}
	tickOnce(s)
	if f.count("a") != 1 {
		t.Fatal("a clean run must not be recomputed again")
	}
}

func TestStatsSchedulerMarkDuringRecomputeRecomputesAgain(t *testing.T) {
	f := newFakeRecomputer()
	s := newStatsScheduler(f, statsSchedulerConfig{Debounce: time.Second}, nil)
	var once sync.Once
	f.hook = func(id string) { once.Do(func() { s.MarkDirty(id) }) }
	s.MarkDirty("a")
	tickOnce(s)
	if f.count("a") != 1 || s.pending() != 1 {
		t.Fatalf("after first tick calls=%d pending=%d, want 1 and 1", f.count("a"), s.pending())
	}
	tickOnce(s)
	if f.count("a") != 2 || s.pending() != 0 {
		t.Fatalf("after second tick calls=%d pending=%d, want 2 and 0", f.count("a"), s.pending())
	}
}

func TestStatsSchedulerRetriesWithBackoff(t *testing.T) {
	f := newFakeRecomputer()
	f.fail["a"] = 2
	s := newStatsScheduler(f, statsSchedulerConfig{Debounce: 100 * time.Millisecond, MaxBackoff: 300 * time.Millisecond}, nil)

	if got := []time.Duration{s.backoff(1), s.backoff(2), s.backoff(3), s.backoff(9)}; got[0] != 100*time.Millisecond ||
		got[1] != 200*time.Millisecond || got[2] != 300*time.Millisecond || got[3] != 300*time.Millisecond {
		t.Fatalf("backoff sequence %v", got)
	}

	s.MarkDirty("a")
	if failed := tickOnce(s); len(failed) != 1 {
		t.Fatalf("failed = %v", failed)
	}
	if s.pending() != 1 {
		t.Fatal("failed run must stay dirty")
	}
	// Still inside the backoff window: not retried (no hot loop).
	tickOnce(s)
	if f.count("a") != 1 {
		t.Fatalf("retried inside backoff: calls=%d", f.count("a"))
	}
	// After the window it is retried; second failure doubles the delay.
	s.process(context.Background(), s.take(time.Now().Add(time.Second), false, nil))
	if f.count("a") != 2 || s.pending() != 1 {
		t.Fatalf("calls=%d pending=%d", f.count("a"), s.pending())
	}
	s.process(context.Background(), s.take(time.Now().Add(time.Second), false, nil))
	if f.count("a") != 3 || s.pending() != 0 {
		t.Fatalf("calls=%d pending=%d, want 3 and 0", f.count("a"), s.pending())
	}
	if _, ok := s.failures["a"]; ok {
		t.Fatal("failure count must reset on success")
	}
}

func TestStatsSchedulerRunRecomputesOnTick(t *testing.T) {
	f := newFakeRecomputer()
	s := newStatsScheduler(f, statsSchedulerConfig{Debounce: 10 * time.Millisecond}, nil)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { s.Run(ctx); close(done) }()
	s.MarkDirty("a")
	deadline := time.Now().Add(5 * time.Second)
	for f.count("a") == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	<-done
	if f.count("a") != 1 {
		t.Fatalf("calls = %d, want 1", f.count("a"))
	}
}

func TestStatsSchedulerFlushRecomputesEverythingIgnoringBackoff(t *testing.T) {
	f := newFakeRecomputer()
	f.fail["bad"] = 1000
	s := newStatsScheduler(f, statsSchedulerConfig{Debounce: time.Hour}, nil)
	s.MarkDirty("a")
	s.MarkDirty("b")
	s.MarkDirty("bad")
	tickOnce(s) // bad fails and is backed off for an hour

	s.MarkDirty("a")
	left := s.Flush(context.Background())
	if left != 1 {
		t.Fatalf("left = %d, want only the failing run", left)
	}
	if f.count("a") != 2 || f.count("b") != 1 {
		t.Fatalf("a=%d b=%d", f.count("a"), f.count("b"))
	}
	if f.count("bad") != 2 {
		t.Fatalf("failing run must be tried once per flush, got %d total", f.count("bad"))
	}

	f.fail["bad"] = 0
	if left := s.Flush(context.Background()); left != 0 || f.count("bad") != 3 {
		t.Fatalf("left=%d calls=%d", left, f.count("bad"))
	}
}

func TestStatsSchedulerFlushPicksUpMarksMadeDuringFlush(t *testing.T) {
	f := newFakeRecomputer()
	s := newStatsScheduler(f, statsSchedulerConfig{Debounce: time.Hour}, nil)
	var once sync.Once
	f.hook = func(id string) { once.Do(func() { s.MarkDirty(id) }) }
	s.MarkDirty("a")
	if left := s.Flush(context.Background()); left != 0 || f.count("a") != 2 {
		t.Fatalf("left=%d calls=%d, want 0 and 2", left, f.count("a"))
	}
}

func TestStatsSchedulerFlushHonoursContext(t *testing.T) {
	f := newFakeRecomputer()
	s := newStatsScheduler(f, statsSchedulerConfig{Debounce: time.Hour}, nil)
	s.MarkDirty("a")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if left := s.Flush(ctx); left != 1 || f.count("a") != 0 {
		t.Fatalf("left=%d calls=%d, want 1 and 0", left, f.count("a"))
	}
}

func TestStatsSchedulerBoundsParallelism(t *testing.T) {
	f := newFakeRecomputer()
	f.hook = func(string) { time.Sleep(20 * time.Millisecond) }
	s := newStatsScheduler(f, statsSchedulerConfig{Debounce: time.Second, Parallelism: 3}, nil)
	for i := 0; i < 20; i++ {
		s.MarkDirty(fmt.Sprintf("run-%d", i))
	}
	tickOnce(s)
	if peak := f.peak.Load(); peak > 3 || peak < 2 {
		t.Fatalf("peak concurrency = %d, want within [2,3]", peak)
	}
	for i := 0; i < 20; i++ {
		if f.count(fmt.Sprintf("run-%d", i)) != 1 {
			t.Fatalf("run-%d recomputed %d times", i, f.count(fmt.Sprintf("run-%d", i)))
		}
	}
}

func TestStatsSchedulerConcurrentMarks(t *testing.T) {
	f := newFakeRecomputer()
	s := newStatsScheduler(f, statsSchedulerConfig{Debounce: 2 * time.Millisecond}, nil)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { s.Run(ctx); close(done) }()

	var wg sync.WaitGroup
	for g := 0; g < 16; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 200; i++ {
				s.MarkDirty(fmt.Sprintf("run-%d", (g+i)%5))
			}
		}(g)
	}
	wg.Wait()
	cancel()
	<-done
	if left := s.Flush(context.Background()); left != 0 {
		t.Fatalf("left = %d", left)
	}
	for i := 0; i < 5; i++ {
		if f.count(fmt.Sprintf("run-%d", i)) == 0 {
			t.Fatalf("run-%d never recomputed", i)
		}
	}
}

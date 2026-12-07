package main

import (
	"testing"
	"time"
)

var drainT0 = time.Unix(1_800_000_000, 0)

func cs(name string, pending uint64, ackPending int, delivered uint64) consumerState {
	return consumerState{Name: name, Pending: pending, AckPending: ackPending, Delivered: delivered, AckFloor: delivered - uint64(ackPending)}
}

func snap(lastSeq uint64, consumers ...consumerState) streamSnapshot {
	return streamSnapshot{Msgs: lastSeq, LastSeq: lastSeq, Consumers: consumers}
}

func TestDrainTrackerSequence(t *testing.T) {
	type step struct {
		at   time.Duration
		snap streamSnapshot
		done bool
	}
	tests := []struct {
		name   string
		expect int
		stable time.Duration
		steps  []step
		// wantFinished is the offset at which the drain is reported to have
		// ended (the first quiescent poll), when it was done.
		wantFinished time.Duration
		wantProgress time.Duration // -1: no progress seen
	}{
		{
			name: "legacy single durable drains", expect: 1, stable: time.Second,
			steps: []step{
				{0, snap(100, cs("processor", 100, 0, 0)), false},
				{500 * time.Millisecond, snap(100, cs("processor", 40, 10, 50)), false},
				{time.Second, snap(100, cs("processor", 0, 0, 100)), false},
				{1500 * time.Millisecond, snap(100, cs("processor", 0, 0, 100)), false},
				{2 * time.Second, snap(100, cs("processor", 0, 0, 100)), true},
			},
			wantFinished: time.Second, wantProgress: 500 * time.Millisecond,
		},
		{
			name: "per partition durables must all drain", expect: 3, stable: 500 * time.Millisecond,
			steps: []step{
				{0, snap(90, cs("processor-p00", 30, 0, 0), cs("processor-p01", 30, 0, 0), cs("processor-p02", 30, 0, 0)), false},
				{time.Second, snap(90, cs("processor-p00", 0, 0, 30), cs("processor-p01", 0, 0, 30), cs("processor-p02", 5, 0, 25)), false},
				{2 * time.Second, snap(90, cs("processor-p00", 0, 0, 30), cs("processor-p01", 0, 0, 30), cs("processor-p02", 0, 0, 30)), false},
				{2600 * time.Millisecond, snap(90, cs("processor-p00", 0, 0, 30), cs("processor-p01", 0, 0, 30), cs("processor-p02", 0, 0, 30)), true},
			},
			wantFinished: 2 * time.Second, wantProgress: time.Second,
		},
		{
			name: "durables of other consumers are ignored", expect: 1, stable: 0,
			steps: []step{
				{0, snap(10, cs("audit", 10, 0, 0), cs("processor", 0, 0, 10)), true},
			},
			wantFinished: 0, wantProgress: 0,
		},
		{
			name: "no durable yet is not drained", expect: 1, stable: 0,
			steps: []step{
				{0, snap(10), false},
				{time.Second, snap(10, cs("audit", 0, 0, 10)), false},
				{2 * time.Second, snap(10, cs("processor", 0, 0, 10)), true},
			},
			wantFinished: 2 * time.Second, wantProgress: 2 * time.Second,
		},
		{
			name: "fewer durables than expected is not drained", expect: 2, stable: 0,
			steps: []step{
				{0, snap(10, cs("processor-p00", 0, 0, 10)), false},
				{time.Second, snap(10, cs("processor-p00", 0, 0, 10), cs("processor-p01", 0, 0, 10)), true},
			},
			wantFinished: time.Second, wantProgress: 0,
		},
		{
			name: "a growing stream restarts the stable window", expect: 1, stable: time.Second,
			steps: []step{
				{0, snap(10, cs("processor", 0, 0, 10)), false},
				{600 * time.Millisecond, snap(12, cs("processor", 0, 0, 12)), false}, // more arrived
				{1200 * time.Millisecond, snap(12, cs("processor", 0, 0, 12)), false},
				{1700 * time.Millisecond, snap(12, cs("processor", 0, 0, 12)), true},
			},
			wantFinished: 600 * time.Millisecond, wantProgress: 0,
		},
		{
			name: "a durable registering late restarts the stable window", expect: 1, stable: time.Second,
			steps: []step{
				// p00 has nothing for its partition; p01 is created a moment later
				// and holds the real backlog of the stream.
				{0, snap(10, cs("processor-p00", 0, 0, 0)), false},
				{600 * time.Millisecond, snap(10, cs("processor-p00", 0, 0, 0)), false},
				{900 * time.Millisecond, snap(10, cs("processor-p00", 0, 0, 0), cs("processor-p01", 10, 0, 0)), false},
				{1700 * time.Millisecond, snap(10, cs("processor-p00", 0, 0, 0), cs("processor-p01", 0, 0, 10)), false},
				{2300 * time.Millisecond, snap(10, cs("processor-p00", 0, 0, 0), cs("processor-p01", 0, 0, 10)), false},
				{2800 * time.Millisecond, snap(10, cs("processor-p00", 0, 0, 0), cs("processor-p01", 0, 0, 10)), true},
			},
			wantFinished: 1700 * time.Millisecond, wantProgress: 1700 * time.Millisecond,
		},
		{
			name: "a backlog that reappears resets the window", expect: 1, stable: time.Second,
			steps: []step{
				{0, snap(10, cs("processor", 0, 0, 10)), false},
				{500 * time.Millisecond, snap(10, cs("processor", 0, 3, 10)), false}, // redelivery after a crash
				{time.Second, snap(10, cs("processor", 0, 0, 10)), false},
				{1500 * time.Millisecond, snap(10, cs("processor", 0, 0, 10)), false},
				{2100 * time.Millisecond, snap(10, cs("processor", 0, 0, 10)), true},
			},
			wantFinished: time.Second, wantProgress: 0,
		},
		{
			name: "ack pending alone keeps waiting", expect: 1, stable: 0,
			steps: []step{
				{0, snap(10, cs("processor", 0, 4, 10)), false},
				{time.Second, snap(10, cs("processor", 0, 0, 10)), true},
			},
			wantFinished: time.Second, wantProgress: 0,
		},
		{
			name: "a killed processor leaves its durable behind and the drain waits for the restart", expect: 1, stable: 300 * time.Millisecond,
			steps: []step{
				{0, snap(50, cs("processor", 50, 0, 0)), false},
				{time.Second, snap(50, cs("processor", 20, 10, 20)), false},
				{2 * time.Second, snap(50, cs("processor", 20, 10, 20)), false}, // processor killed: nothing moves
				{3 * time.Second, snap(50, cs("processor", 12, 8, 30)), false},  // restarted
				{4 * time.Second, snap(50, cs("processor", 0, 0, 50)), false},
				{4400 * time.Millisecond, snap(50, cs("processor", 0, 0, 50)), true},
			},
			wantFinished: 4 * time.Second, wantProgress: time.Second,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tr := newDrainTracker("processor", tt.expect, tt.stable, drainT0)
			for i, st := range tt.steps {
				if got := tr.observe(drainT0.Add(st.at), st.snap); got != st.done {
					t.Fatalf("step %d (t+%s): observe = %v, want %v", i, st.at, got, st.done)
				}
			}
			last := tt.steps[len(tt.steps)-1]
			if !last.done {
				return
			}
			if want := tt.wantFinished.Seconds(); tr.drainSeconds() != want {
				t.Fatalf("drainSeconds = %v, want %v", tr.drainSeconds(), want)
			}
			if tt.wantProgress >= 0 {
				if want := (tt.wantFinished - tt.wantProgress).Seconds(); tr.processingSeconds() != want {
					t.Fatalf("processingSeconds = %v, want %v (progress at %s)", tr.processingSeconds(), want, tt.wantProgress)
				}
			}
		})
	}
}

func TestDrainTrackerTracksRedeliveriesAndConsumers(t *testing.T) {
	tr := newDrainTracker("processor", 1, 0, drainT0)
	a := cs("processor-p00", 5, 0, 0)
	a.Redelivered = 3
	b := cs("processor-p01", 5, 0, 0)
	b.Redelivered = 4
	tr.observe(drainT0, snap(10, a, b))
	if tr.consumers != 2 || tr.peakRedelivered != 7 {
		t.Fatalf("consumers=%d peakRedelivered=%d", tr.consumers, tr.peakRedelivered)
	}
	// The peak is a high-water mark: it must not shrink when the counters do.
	a.Redelivered, b.Redelivered = 0, 1
	tr.observe(drainT0.Add(time.Second), snap(10, a, b))
	if tr.peakRedelivered != 7 {
		t.Fatalf("peakRedelivered = %d after the counters dropped", tr.peakRedelivered)
	}
}

// The delivery counters see redeliveries that polling num_redelivered misses.
func TestStreamSnapshotRedeliveries(t *testing.T) {
	withDeliveries := func(name string, deliveries uint64) consumerState {
		c := cs(name, 0, 0, deliveries)
		c.Deliveries = deliveries
		return c
	}
	tests := []struct {
		name     string
		snapshot streamSnapshot
		distinct uint64
		want     uint64
	}{
		{"every message delivered once", snap(100, withDeliveries("processor", 100)), 100, 0},
		{"a crashed batch comes back", snap(100, withDeliveries("processor", 105)), 100, 5},
		{"counted over all matching durables", snap(100,
			withDeliveries("processor", 10), withDeliveries("processor-p00", 48), withDeliveries("processor-p01", 47),
			withDeliveries("audit", 1000)), 100, 5},
		{"a message nobody consumed never makes the count negative", snap(100, withDeliveries("processor", 90)), 100, 0},
		{"no matching durable", snap(100, withDeliveries("audit", 500)), 100, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.snapshot.redeliveries("processor", tt.distinct); got != tt.want {
				t.Fatalf("redeliveries = %d, want %d", got, tt.want)
			}
		})
	}
}

// A durable that was already consuming when the drain started counts as
// progressing from the first poll; one that only starts later counts from the
// first poll that shows movement.
func TestDrainTrackerProgressTiming(t *testing.T) {
	t.Run("already consuming", func(t *testing.T) {
		tr := newDrainTracker("processor", 1, 0, drainT0)
		tr.observe(drainT0.Add(100*time.Millisecond), snap(100, cs("processor", 60, 0, 40)))
		tr.observe(drainT0.Add(time.Second), snap(100, cs("processor", 0, 0, 100)))
		if got := tr.processingSeconds(); got != 0.9 {
			t.Fatalf("processingSeconds = %v, want 0.9", got)
		}
	})
	t.Run("starts late", func(t *testing.T) {
		tr := newDrainTracker("processor", 1, 0, drainT0)
		tr.observe(drainT0, snap(100, cs("processor", 100, 0, 0)))
		tr.observe(drainT0.Add(2*time.Second), snap(100, cs("processor", 100, 0, 0)))
		tr.observe(drainT0.Add(3*time.Second), snap(100, cs("processor", 90, 5, 10)))
		tr.observe(drainT0.Add(4*time.Second), snap(100, cs("processor", 0, 0, 100)))
		if got := tr.drainSeconds(); got != 4 {
			t.Fatalf("drainSeconds = %v, want 4", got)
		}
		if got := tr.processingSeconds(); got != 1 {
			t.Fatalf("processingSeconds = %v, want 1 (start-up is excluded)", got)
		}
	})
	t.Run("never any progress falls back to the drain time", func(t *testing.T) {
		tr := newDrainTracker("processor", 1, 0, drainT0)
		tr.observe(drainT0.Add(time.Second), snap(0, cs("processor", 0, 0, 0)))
		if got := tr.processingSeconds(); got != tr.drainSeconds() || got != 1 {
			t.Fatalf("processingSeconds = %v, drainSeconds = %v", got, tr.drainSeconds())
		}
	})
}

func TestStreamSnapshotWithPrefix(t *testing.T) {
	s := snap(1, cs("processor", 0, 0, 1), cs("processor-p00", 0, 0, 1), cs("reprocessor", 0, 0, 1), cs("audit", 0, 0, 1))
	got := s.withPrefix("processor")
	if len(got) != 2 || got[0].Name != "processor" || got[1].Name != "processor-p00" {
		t.Fatalf("withPrefix = %+v", got)
	}
	if n := len(s.withPrefix("")); n != 4 {
		t.Fatalf("empty prefix matches %d durables, want all 4", n)
	}
	if !(consumerState{Pending: 1}).backlog() || !(consumerState{AckPending: 1}).backlog() || (consumerState{}).backlog() {
		t.Fatal("backlog() must be true iff pending or ack_pending is non-zero")
	}
}

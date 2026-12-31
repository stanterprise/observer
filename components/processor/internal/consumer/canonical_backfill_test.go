package consumer

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"
)

type fakeCanonicalStore struct {
	pending    []string
	failOnce   map[string]bool
	listErrs   int
	recomputed []string
}

func (f *fakeCanonicalStore) PendingCanonicalRunStats(_ context.Context, after string, limit int) ([]string, error) {
	if f.listErrs > 0 {
		f.listErrs--
		return nil, errors.New("db down")
	}
	out := []string{}
	for _, id := range f.pending {
		if id > after && len(out) < limit {
			out = append(out, id)
		}
	}
	return out, nil
}

func (f *fakeCanonicalStore) RecomputeRunStats(_ context.Context, runID string) error {
	f.recomputed = append(f.recomputed, runID)
	if f.failOnce[runID] {
		return errors.New("boom")
	}
	f.pending = slices.DeleteFunc(f.pending, func(id string) bool { return id == runID })
	return nil
}

// TestBackfillCanonicalRunStats proves the backfill pages through every pending row once, retries
// a failed listing, and skips (instead of looping on) a run whose recompute fails.
func TestBackfillCanonicalRunStats(t *testing.T) {
	defer func(batch int, pause, retry time.Duration) {
		canonicalBackfillBatch, canonicalBackfillPause, canonicalBackfillRetry = batch, pause, retry
	}(canonicalBackfillBatch, canonicalBackfillPause, canonicalBackfillRetry)
	canonicalBackfillBatch, canonicalBackfillPause, canonicalBackfillRetry = 2, time.Millisecond, time.Millisecond

	store := &fakeCanonicalStore{pending: []string{"a", "b", "c", "d", "e"}, failOnce: map[string]bool{"c": true}, listErrs: 1}
	done := make(chan struct{})
	go func() {
		defer close(done)
		backfillCanonicalRunStats(t.Context(), store, nil)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("backfill did not finish")
	}
	if want := []string{"a", "b", "c", "d", "e"}; !slices.Equal(store.recomputed, want) {
		t.Fatalf("recomputed %v, want %v", store.recomputed, want)
	}
	if !slices.Equal(store.pending, []string{"c"}) {
		t.Fatalf("pending %v, want [c]", store.pending)
	}
}

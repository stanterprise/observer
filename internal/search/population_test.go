package search

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func TestParsePopulationRejectsLimitAndIgnoresOrdering(t *testing.T) {
	anchor := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	_, err := ParsePopulation("", "SELECT runs WHERE marker.trigger = 'nightly' LIMIT 10", anchor)
	var queryErr *QueryError
	if !errors.As(err, &queryErr) || queryErr.Diagnostics[0].Code != ErrPopulationLimit {
		t.Fatalf("LIMIT error = %v", err)
	}

	ordered, err := ParsePopulation("", "SELECT runs WHERE marker.trigger = 'nightly' ORDER BY started_at DESC", anchor)
	if err != nil {
		t.Fatal(err)
	}
	plain, err := ParsePopulation("runs", "marker.trigger = 'nightly'", anchor)
	if err != nil {
		t.Fatal(err)
	}
	if ordered.Digest != plain.Digest || ordered.Relative {
		t.Fatalf("ORDER BY changed membership digest: %+v vs %+v", ordered, plain)
	}
}

func TestParsePopulationResolvesRelativeTimeAgainstAnchor(t *testing.T) {
	oql := "SELECT runs WHERE started_at >= NOW() - INTERVAL '7 days'"
	first, err := ParsePopulation("", oql, time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	again, _ := ParsePopulation("", oql, time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC))
	later, _ := ParsePopulation("", oql, time.Date(2026, 12, 18, 12, 5, 0, 0, time.UTC))
	if !first.Relative || first.Digest != again.Digest || first.Digest == later.Digest {
		t.Fatalf("relative digests: %+v %+v %+v", first, again, later)
	}
	sql, args, err := CompilePredicate(first.Query, "postgres")
	if err != nil || !strings.Contains(sql, "runs.started_at") || len(args) != 1 {
		t.Fatalf("predicate = %q %v %v", sql, args, err)
	}
	if empty, _, _ := CompilePredicate(nil, "postgres"); empty != "" {
		t.Fatalf("nil predicate = %q", empty)
	}
}

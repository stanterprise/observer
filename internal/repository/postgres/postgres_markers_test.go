package postgres

import (
	"bytes"
	"context"
	"log/slog"
	"reflect"
	"strings"
	"testing"

	"github.com/stanterprise/observer/internal/markers"
	m "github.com/stanterprise/observer/internal/models"
	"github.com/stanterprise/proto-go/testsystem/v1/events"
)

func TestMarkerOwnershipAndQueries(t *testing.T) {
	repo := newSQLitePostgresRepository(t)
	ctx := context.Background()
	var logs bytes.Buffer
	repo.logger = slog.New(slog.NewTextHandler(&logs, nil))
	start := &events.ReportRunStartEventRequest{
		RunId: "run-markers", ExecutionId: "exec-a", Name: "Results survive invalid markers",
		Metadata: map[string]string{"MARKER": "nightly,product=listings,product=search,=invalid,product=listings", "marker": "ignored", "other": "preserved"},
	}
	if err := repo.HandleRunStart(ctx, start); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(logs.String(), "skipping invalid marker") || !strings.Contains(logs.String(), "token=4") {
		t.Fatalf("missing diagnostic: %s", logs.String())
	}
	assertMarkers := func(want []markers.Marker) {
		t.Helper()
		run, err := repo.GetRun(ctx, start.RunId, false)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(run.Markers, want) {
			t.Fatalf("markers = %#v, want %#v", run.Markers, want)
		}
		if run.Metadata["other"] != "preserved" || run.Metadata["MARKER"] != nil || run.Metadata["marker"] != nil {
			t.Fatalf("unexpected public metadata: %#v", run.Metadata)
		}
	}
	assertMarkers([]markers.Marker{{Key: "nightly", Value: ""}, {Key: "product", Value: "listings"}, {Key: "product", Value: "search"}})
	result, err := repo.MutateRunsMarker(ctx, []string{start.RunId, start.RunId, "missing-run"}, markers.Marker{Key: " product ", Value: " listings "}, true)
	if err != nil || result.Modified != 0 || !reflect.DeepEqual(result.MissingRunIDs, []string{"missing-run"}) {
		t.Fatalf("duplicate addition: %+v, %v", result, err)
	}
	if _, err := repo.MutateRunsMarker(ctx, []string{start.RunId}, markers.Marker{Key: "nightly"}, false); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.MutateRunsMarker(ctx, []string{start.RunId}, markers.Marker{Key: "manual", Value: "00123"}, true); err != nil {
		t.Fatal(err)
	}
	if err := repo.HandleRunStart(ctx, start); err != nil {
		t.Fatal(err)
	}
	start.ExecutionId = "exec-b"
	start.Metadata["MARKER"] = "replacement"
	if err := repo.HandleRunStart(ctx, start); err != nil {
		t.Fatal(err)
	}
	assertMarkers([]markers.Marker{{Key: "manual", Value: "00123"}, {Key: "product", Value: "listings"}, {Key: "product", Value: "search"}})
	for _, tc := range []struct {
		key   string
		value *string
		want  int64
	}{{"product", nil, 1}, {"product", stringPtr("listings"), 1}, {"product", stringPtr("missing"), 0}, {"nightly", stringPtr(""), 0}} {
		runs, count, err := repo.ListRuns(ctx, ListRunsFilter{MarkerKey: tc.key, MarkerValue: tc.value}, 50, 0)
		if err != nil || count != tc.want || int64(len(runs)) != tc.want {
			t.Fatalf("filter %+v: %d, %v", tc, count, err)
		}
		stats, err := repo.GetRunStatsByMarker(ctx, tc.key, tc.value)
		if err != nil || int64(len(stats)) != tc.want {
			t.Fatalf("stats %+v: %#v, %v", tc, stats, err)
		}
	}
	if _, err := repo.DeleteRuns(ctx, []string{start.RunId}); err != nil {
		t.Fatal(err)
	}
	var count int64
	if err := repo.db.Model(&m.RunMarker{}).Count(&count).Error; err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("orphaned markers: %d", count)
	}
}

func TestMarkerFirstCreationAndLiteralRemoval(t *testing.T) {
	repo := newSQLitePostgresRepository(t)
	ctx := context.Background()
	for _, tc := range []struct {
		id       string
		metadata map[string]string
		want     []markers.Marker
	}{
		{"uppercase-empty", map[string]string{"MARKER": "", "marker": "ignored"}, []markers.Marker{}},
		{"lowercase", map[string]string{"marker": "smoke,build=00123"}, []markers.Marker{{Key: "build", Value: "00123"}, {Key: "smoke", Value: ""}}},
	} {
		if err := repo.HandleRunStart(ctx, &events.ReportRunStartEventRequest{RunId: tc.id, Metadata: tc.metadata}); err != nil {
			t.Fatal(err)
		}
		run, err := repo.GetRun(ctx, tc.id, false)
		if err != nil || !reflect.DeepEqual(run.Markers, tc.want) {
			t.Fatalf("%s: %+v, %v", tc.id, run, err)
		}
	}
	if err := repo.db.Create(&m.TestRun{ID: "early-run"}).Error; err != nil {
		t.Fatal(err)
	}
	if err := repo.HandleRunStart(ctx, &events.ReportRunStartEventRequest{RunId: "early-run", Metadata: map[string]string{"MARKER": "must-not-initialize"}}); err != nil {
		t.Fatal(err)
	}
	literal := markers.Marker{Key: " nightly,product=listings "}
	if err := repo.db.Omit("Run").Create(&m.RunMarker{RunID: "early-run", Key: literal.Key}).Error; err != nil {
		t.Fatal(err)
	}
	result, err := repo.MutateRunsMarker(ctx, []string{"early-run"}, literal, false)
	if err != nil || result.Modified != 1 || len(result.Runs[0].Markers) != 0 {
		t.Fatalf("literal removal: %+v, %v", result, err)
	}
	if err := repo.HandleRunStart(ctx, &events.ReportRunStartEventRequest{RunId: "early-run", Metadata: map[string]string{"MARKER": "must-not-initialize"}}); err != nil {
		t.Fatal(err)
	}
	collections, err := repo.GetRunMarkersByIDs(ctx, []string{"early-run"})
	if err != nil || len(collections["early-run"]) != 0 {
		t.Fatalf("empty ownership lost: %#v, %v", collections, err)
	}
}

func stringPtr(value string) *string { return &value }

package search

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	m "github.com/stanterprise/observer/internal/models"
	pgRepo "github.com/stanterprise/observer/internal/repository/postgres"
	"github.com/stanterprise/observer/migrations"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"
	pg "gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func TestSearchPostgresIntegration(t *testing.T) {
	if os.Getenv("OBSERVER_POSTGRES_TEST") != "1" {
		t.Skip("set OBSERVER_POSTGRES_TEST=1 to run the isolated PostgreSQL search integration test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	container, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: testcontainers.ContainerRequest{
			Image:        "postgres:16-alpine",
			ExposedPorts: []string{"5432/tcp"},
			Env:          map[string]string{"POSTGRES_DB": "observer_search_test", "POSTGRES_USER": "test", "POSTGRES_PASSWORD": "test"},
			WaitingFor:   wait.ForLog("database system is ready to accept connections").WithOccurrence(2).WithStartupTimeout(time.Minute),
		},
		Started: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := container.Terminate(context.Background()); err != nil {
			t.Errorf("terminate PostgreSQL: %v", err)
		}
	})
	host, err := container.Host(ctx)
	if err != nil {
		t.Fatal(err)
	}
	port, err := container.MappedPort(ctx, "5432/tcp")
	if err != nil {
		t.Fatal(err)
	}
	dsn := fmt.Sprintf("postgres://test:test@%s:%s/observer_search_test?sslmode=disable", host, port.Port())
	if err := migrations.Up(dsn); err != nil {
		t.Fatal(err)
	}
	db, err := gorm.Open(pg.Open(dsn), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := sqlDB.Close(); err != nil {
			t.Errorf("close PostgreSQL: %v", err)
		}
	})

	startedAt := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	runs := []m.TestRun{
		{ID: "search-a", Name: "Nightly 100%_Run", StartTime: &startedAt},
		{ID: "search-b", Name: "Nightly Run", StartTime: &startedAt},
		{ID: "search-c", Name: "No start time"},
	}
	if err := db.Create(&runs).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create([]m.RunMarker{
		{RunID: "search-a", Key: "trigger", Value: "nightly"},
		{RunID: "search-a", Key: "product", Value: "listings"},
		{RunID: "search-a", Key: "product", Value: "search"},
		{RunID: "search-b", Key: "nightly", Value: ""},
	}).Error; err != nil {
		t.Fatal(err)
	}

	engine := NewEngine(db)
	query := &Expression{Kind: "and", Children: []*Expression{
		comparison("name", "contains", stringOperand("100%_")),
		comparison("marker.product", "in", inOperand("listings", "search")),
	}}
	firstRequest := structuredRequest(query, 1)
	first, err := engine.Search(ctx, firstRequest, Constraints{})
	if err != nil {
		t.Fatal(err)
	}
	if len(first.Runs) != 1 || first.Runs[0].ID != "search-a" || len(first.Runs[0].Markers) != 3 {
		t.Fatalf("PostgreSQL result = %#v", first)
	}
	oql := `SELECT runs WHERE name ILIKE '%100\%\_%' AND marker.product IN ('listings', 'search')`
	oqlRequest := firstRequest
	oqlRequest.Query = nil
	oqlRequest.OQL = &oql
	oqlResult, err := engine.Search(ctx, oqlRequest, Constraints{})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(oqlResult.Runs, first.Runs) {
		t.Fatalf("structured/OQL results differ: structured=%#v OQL=%#v", first.Runs, oqlResult.Runs)
	}

	relativeOQL := `SELECT runs WHERE started_at >= NOW() - INTERVAL '7 days' ORDER BY started_at ASC LIMIT 2`
	relativeRequest := Request{
		OQL:  &relativeOQL,
		AsOf: "2026-12-02T00:00:00Z",
		Page: &Page{Limit: intPointer(1)},
	}
	relativeFirst, err := engine.Search(ctx, relativeRequest, Constraints{})
	if err != nil {
		t.Fatal(err)
	}
	if len(relativeFirst.Runs) != 1 || relativeFirst.Runs[0].ID != "search-a" ||
		!relativeFirst.Pagination.HasMore || relativeFirst.AsOf != relativeRequest.AsOf {
		t.Fatalf("relative OQL first page = %#v", relativeFirst)
	}
	relativeRequest.Page = &Page{Limit: intPointer(1), Cursor: relativeFirst.Pagination.NextCursor}
	relativeRequest.AsOf = relativeFirst.AsOf
	relativeSecond, err := engine.Search(ctx, relativeRequest, Constraints{})
	if err != nil {
		t.Fatal(err)
	}
	if len(relativeSecond.Runs) != 1 || relativeSecond.Runs[0].ID != "search-b" ||
		relativeSecond.Pagination.HasMore {
		t.Fatalf("relative OQL second page = %#v", relativeSecond)
	}

	for pattern, want := range map[string]int{`name LIKE 'nightly%'`: 0, `name ILIKE 'nightly%'`: 2} {
		likeRequest := structuredRequest(nil, 10)
		likeRequest.Query = nil
		likeRequest.Scope = ScopeRuns
		likeRequest.OQL = &pattern
		likeResult, err := engine.Search(ctx, likeRequest, Constraints{})
		if err != nil {
			t.Fatal(err)
		}
		if len(likeResult.Runs) != want {
			t.Fatalf("%s matched %d runs, want %d", pattern, len(likeResult.Runs), want)
		}
	}

	standalone, err := engine.Search(ctx, structuredRequest(comparison("markers", "has", stringOperand("nightly")), 10), Constraints{})
	if err != nil {
		t.Fatal(err)
	}
	if len(standalone.Runs) != 1 || standalone.Runs[0].ID != "search-b" {
		t.Fatalf("standalone marker result = %#v", standalone.Runs)
	}

	for input, want := range map[string]string{
		"marker.":                         "nightly,product,trigger",
		"marker = ":                       "nightly",
		"marker.product IN ('listings', ": "listings,search",
	} {
		completion, err := engine.Complete(ctx, CompletionRequest{Scope: ScopeRuns, OQL: input})
		if err != nil {
			t.Fatalf("%q: %v", input, err)
		}
		if got := strings.Join(completionLabels(completion), ","); got != want {
			t.Fatalf("PostgreSQL completion %q = %q, want %q", input, got, want)
		}
	}
	for index, query := range []string{
		"SELECT substr(key, 1, 256) FROM run_markers WHERE substr(key, 1, 256) >= 'p' ORDER BY substr(key, 1, 256) LIMIT 1",
		"SELECT substr(key, 1, 256) FROM run_markers WHERE value = '' AND substr(key, 1, 256) >= 'n' ORDER BY substr(key, 1, 256) LIMIT 1",
	} {
		var plan []string
		err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			if err := tx.Exec("SET LOCAL enable_seqscan = off").Error; err != nil {
				return err
			}
			return tx.Raw("EXPLAIN " + query).Scan(&plan).Error
		})
		if err != nil {
			t.Fatal(err)
		}
		wantIndex := []string{"idx_run_markers_key_value_prefix", "idx_run_markers_basic_key_prefix"}[index]
		if !strings.Contains(strings.Join(plan, "\n"), wantIndex) {
			t.Fatalf("completion lookup plan does not use %s:\n%s", wantIndex, strings.Join(plan, "\n"))
		}
	}

	pageRequest := structuredRequest(nil, 2)
	page, err := engine.Search(ctx, pageRequest, Constraints{})
	if err != nil {
		t.Fatal(err)
	}
	if !page.Pagination.HasMore || page.Runs[0].ID != "search-a" || page.Runs[1].ID != "search-b" {
		t.Fatalf("first PostgreSQL page = %#v", page)
	}
	nextLimit := 2
	pageRequest.Page = &Page{Limit: &nextLimit, Cursor: page.Pagination.NextCursor}
	last, err := engine.Search(ctx, pageRequest, Constraints{})
	if err != nil {
		t.Fatal(err)
	}
	if len(last.Runs) != 1 || last.Runs[0].ID != "search-c" || last.Pagination.HasMore {
		t.Fatalf("second PostgreSQL page = %#v", last)
	}

	runSyntheticScaleCheck(t, ctx, db, engine)
}

func runSyntheticScaleCheck(t *testing.T, ctx context.Context, db *gorm.DB, engine *Engine) {
	t.Helper()
	const runCount = 10000
	base := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	runs := make([]m.TestRun, 0, runCount)
	stats := make([]m.RunStat, 0, runCount)
	markerRows := make([]m.RunMarker, 0, runCount*2)
	for i := 0; i < runCount; i++ {
		id := fmt.Sprintf("synthetic-%05d", i)
		name := fmt.Sprintf("Synthetic suite %05d", i)
		started := base.Add(time.Duration(i%24) * time.Hour)
		runs = append(runs, m.TestRun{ID: id, Name: name, StartTime: &started})
		stats = append(stats, m.RunStat{RunID: id, Name: name, Total: 10, Passed: 10})
		value := "search"
		if i%4 == 0 {
			value = "listings"
		}
		markerRows = append(markerRows, m.RunMarker{RunID: id, Key: "product", Value: value})
		if i%2 == 0 {
			markerRows = append(markerRows, m.RunMarker{RunID: id, Key: "trigger", Value: "nightly"})
		}
	}
	for start := 0; start < len(runs); start += 500 {
		end := min(start+500, len(runs))
		if err := db.CreateInBatches(runs[start:end], 500).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.CreateInBatches(stats[start:end], 500).Error; err != nil {
			t.Fatal(err)
		}
	}
	for start := 0; start < len(markerRows); start += 1000 {
		end := min(start+1000, len(markerRows))
		if err := db.CreateInBatches(markerRows[start:end], 1000).Error; err != nil {
			t.Fatal(err)
		}
	}

	var count int64
	if err := db.Model(&m.TestRun{}).Count(&count).Error; err != nil {
		t.Fatal(err)
	}
	if count != runCount+3 {
		t.Fatalf("synthetic dataset run count = %d, want %d", count, runCount+3)
	}

	var queryCount atomic.Int64
	countQuery := func(*gorm.DB) {
		queryCount.Add(1)
	}
	if err := db.Callback().Query().Before("gorm:query").Register("observer_search_performance_query_count", countQuery); err != nil {
		t.Fatal(err)
	}
	if err := db.Callback().Row().Before("gorm:row").Register("observer_search_performance_row_count", countQuery); err != nil {
		t.Fatal(err)
	}
	listing := "listings"
	query := &Expression{Kind: "and", Children: []*Expression{
		comparison("name", "contains", stringOperand("Synthetic suite 09")),
		comparison("marker.product", "eq", stringOperand(listing)),
		comparison("startedAt", "gte", stringOperand("2026-12-01T12:00:00Z")),
	}}
	request := structuredRequest(query, 50)

	queryCount.Store(0)
	firstStarted := time.Now()
	first, err := engine.Search(ctx, request, Constraints{})
	firstDuration := time.Since(firstStarted)
	if err != nil {
		t.Fatal(err)
	}
	firstQueries := queryCount.Load()
	encoded, err := json.Marshal(first)
	if err != nil {
		t.Fatal(err)
	}

	queryCount.Store(0)
	warmStarted := time.Now()
	for i := 0; i < 3; i++ {
		if _, err := engine.Search(ctx, request, Constraints{}); err != nil {
			t.Fatal(err)
		}
	}
	warmDuration := time.Since(warmStarted) / 3
	warmQueries := queryCount.Load() / 3

	queryCount.Store(0)
	oldStarted := time.Now()
	repository := pgRepo.NewPostgresRepository(db, nil)
	oldStats, err := repository.GetFilteredRunStats(ctx, pgRepo.ListRunsFilter{MarkerKey: "product", MarkerValue: &listing}, 50, 0)
	if err != nil {
		t.Fatal(err)
	}
	oldIDs := make([]string, len(oldStats))
	for i := range oldStats {
		oldIDs[i] = oldStats[i].RunID
	}
	fieldsByRun, err := repository.GetRunListFieldsByIDs(ctx, oldIDs)
	if err != nil {
		t.Fatal(err)
	}
	markersByRun, err := repository.GetRunMarkersByIDs(ctx, oldIDs)
	if err != nil {
		t.Fatal(err)
	}
	oldDuration := time.Since(oldStarted)
	oldQueries := queryCount.Load()
	oldRuns := make([]map[string]any, 0, len(oldStats))
	for _, stat := range oldStats {
		metadata := fieldsByRun[stat.RunID].Metadata
		if metadata == nil {
			metadata = map[string]any{}
		}
		oldRuns = append(oldRuns, map[string]any{
			"id":         stat.RunID,
			"name":       stat.Name,
			"createdAt":  stat.CreatedAt,
			"updatedAt":  stat.UpdatedAt,
			"totalTests": stat.Total,
			"status":     "PASSED",
			"metadata":   metadata,
			"markers":    markersByRun[stat.RunID],
			"statistics": stat,
		})
	}
	oldResponse, err := json.Marshal(map[string]any{"runs": oldRuns})
	if err != nil {
		t.Fatal(err)
	}

	sql, args, err := compileExpression(query, "postgres")
	if err != nil {
		t.Fatal(err)
	}
	var planRows []struct {
		Line string `gorm:"column:QUERY PLAN"`
	}
	args = append(args, 50)
	if err := db.WithContext(ctx).Raw("EXPLAIN (ANALYZE, BUFFERS) SELECT runs.id FROM runs WHERE "+sql+" ORDER BY runs.started_at DESC NULLS LAST, runs.id ASC LIMIT ?", args...).Scan(&planRows).Error; err != nil {
		t.Fatal(err)
	}
	plan := make([]string, len(planRows))
	for i, row := range planRows {
		plan[i] = row.Line
	}
	t.Logf("search scale smoke: runs=%d markers=%d (product=listings 25%%; trigger=nightly 50%%); page=50; first_request=%s; warm_avg=%s; response_bytes=%d; engine_queries=%d/%d; existing_marker_browse=%s (%d queries, response_bytes=%d); combined_filter_plan:\n%s",
		count, len(markerRows)+4, firstDuration, warmDuration, len(encoded)+1, firstQueries, warmQueries, oldDuration, oldQueries, len(oldResponse)+1, strings.Join(plan, "\n"))
}

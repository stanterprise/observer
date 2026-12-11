package postgres

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/golang-migrate/migrate/v4"
	pgdriver "github.com/golang-migrate/migrate/v4/database/postgres"
	"github.com/golang-migrate/migrate/v4/source/iofs"
	"github.com/stanterprise/observer/internal/markers"
	m "github.com/stanterprise/observer/internal/models"
	"github.com/stanterprise/observer/migrations"
	"github.com/stanterprise/proto-go/testsystem/v1/events"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"
	pg "gorm.io/driver/postgres"
	"gorm.io/gorm"
)

func TestMarkerPostgresIntegration(t *testing.T) {
	if os.Getenv("OBSERVER_POSTGRES_TEST") != "1" {
		t.Skip("set OBSERVER_POSTGRES_TEST=1 to run isolated PostgreSQL Marker integration tests")
	}
	ctx := context.Background()
	container, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: testcontainers.ContainerRequest{
			Image: "postgres:16-alpine", ExposedPorts: []string{"5432/tcp"},
			Env:        map[string]string{"POSTGRES_DB": "observer_test", "POSTGRES_USER": "test", "POSTGRES_PASSWORD": "test"},
			WaitingFor: wait.ForLog("database system is ready to accept connections").WithOccurrence(2).WithStartupTimeout(time.Minute),
		}, Started: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := container.Terminate(ctx); err != nil {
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
	dsn := fmt.Sprintf("postgres://test:test@%s:%s/observer_test?sslmode=disable", host, port.Port())
	db, err := gorm.Open(pg.Open(dsn), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	initial, err := os.ReadFile("../../../migrations/000001_init.up.sql")
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Exec(string(initial)).Error; err != nil {
		t.Fatal(err)
	}
	historical := []m.TestRun{
		{ID: "history-a", Metadata: map[string]interface{}{"MARKER": " nightly,product=listings "}},
		{ID: "history-b", Metadata: map[string]interface{}{"marker": "build=00123"}},
		{ID: "history-c", Metadata: map[string]interface{}{"MARKER": "", "marker": "ignored"}},
		{ID: "history-invalid", Metadata: map[string]interface{}{"MARKER": true}},
	}
	if err := db.Create(&historical).Error; err != nil {
		t.Fatal(err)
	}
	if err := migrations.Up(dsn); err == nil {
		t.Fatal("non-string historical marker migration unexpectedly succeeded")
	}
	if err := db.Model(&m.TestRun{}).Where("id = ?", "history-invalid").Update("metadata", map[string]interface{}{"MARKER": nil}).Error; err != nil {
		t.Fatal(err)
	}
	if err := migrations.Force(dsn, 1); err != nil {
		t.Fatal(err)
	}
	if err := migrations.Up(dsn); err != nil {
		t.Fatal(err)
	}
	repo := NewPostgresRepository(db, nil)
	collections, err := repo.GetRunMarkersByIDs(ctx, []string{"history-a", "history-b", "history-c", "history-invalid"})
	if err != nil || !reflect.DeepEqual(collections["history-a"], []markers.Marker{{Key: " nightly,product=listings "}}) ||
		!reflect.DeepEqual(collections["history-b"], []markers.Marker{{Key: "build=00123"}}) || len(collections["history-c"]) != 0 || len(collections["history-invalid"]) != 0 {
		t.Fatalf("literal migration: %#v, %v", collections, err)
	}
	t.Run("concurrent creation and manual ownership", func(t *testing.T) {
		parallelMarkerCalls(t, func() error {
			return repo.HandleRunStart(ctx, &events.ReportRunStartEventRequest{RunId: "concurrent-run", ExecutionId: "same-execution", Metadata: map[string]string{"MARKER": "nightly,product=listings,product=search,nightly"}})
		})
		var count int64
		if err := db.Model(&m.RunMarker{}).Where("run_id = ?", "concurrent-run").Count(&count).Error; err != nil || count != 3 {
			t.Fatalf("association count = %d, %v", count, err)
		}
		parallelMarkerCalls(t, func() error {
			_, err := repo.MutateRunsMarker(ctx, []string{"concurrent-run"}, markers.Marker{Key: "manual", Value: "false"}, true)
			return err
		})
		parallelMarkerCalls(t, func() error {
			return db.Omit("Run").Create(&m.RunMarker{RunID: "concurrent-run", Key: "direct", Value: "same"}).Error
		})
		if err := db.Model(&m.RunMarker{}).Where("run_id = ? AND key = ?", "concurrent-run", "direct").Count(&count).Error; err != nil || count != 1 {
			t.Fatalf("database guard count = %d, %v", count, err)
		}
		if _, err := repo.MutateRunsMarker(ctx, []string{"concurrent-run"}, markers.Marker{Key: "nightly"}, false); err != nil {
			t.Fatal(err)
		}
		if err := repo.HandleRunStart(ctx, &events.ReportRunStartEventRequest{RunId: "concurrent-run", ExecutionId: "new-execution", Metadata: map[string]string{"MARKER": "nightly,replacement"}}); err != nil {
			t.Fatal(err)
		}
		rows, err := repo.GetRunMarkersByIDs(ctx, []string{"concurrent-run"})
		if err != nil || len(rows["concurrent-run"]) != 4 {
			t.Fatalf("manual ownership: %#v, %v", rows, err)
		}
		for _, marker := range rows["concurrent-run"] {
			if marker.Key == "nightly" || marker.Key == "replacement" {
				t.Fatalf("ingestion changed markers: %#v", rows)
			}
		}
		stats, err := repo.GetRunStatsByMarker(ctx, "product", nil)
		if err != nil || len(stats) != 1 {
			t.Fatalf("key-only stats duplicated runs: %#v, %v", stats, err)
		}
	})
	t.Run("long strings and indexed exact lookup", func(t *testing.T) {
		marker := markers.Marker{Key: strings.Repeat("key,=", 4000), Value: strings.Repeat("00123=false=", 4000)}
		if _, err := repo.MutateRunsMarker(ctx, []string{"history-a"}, marker, true); err != nil {
			t.Fatal(err)
		}
		runs, total, err := repo.ListRuns(ctx, ListRunsFilter{MarkerKey: marker.Key, MarkerValue: &marker.Value}, 50, 0)
		if err != nil || total != 1 || len(runs) != 1 || runs[0].ID != "history-a" {
			t.Fatalf("long lookup: %d, %v", total, err)
		}
		var definition string
		if err := db.Raw("SELECT indexdef FROM pg_indexes WHERE indexname = 'idx_run_markers_pair_digest'").Scan(&definition).Error; err != nil || !strings.Contains(definition, "md5(key)") || !strings.Contains(definition, "md5(value)") {
			t.Fatalf("missing digest index: %s, %v", definition, err)
		}
		if err := db.Exec(`INSERT INTO runs (id) SELECT 'fixture-' || n FROM generate_series(1, 10000) n`).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Exec(`INSERT INTO run_markers (run_id, key, value) SELECT 'fixture-' || n, 'fixture-' || n, '' FROM generate_series(1, 10000) n`).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Exec("ANALYZE run_markers").Error; err != nil {
			t.Fatal(err)
		}
		var plan []string
		if err := db.Raw("EXPLAIN SELECT run_id FROM run_markers WHERE md5(key) = md5(?) AND md5(value) = md5(?) AND key = ? AND value = ?", marker.Key, marker.Value, marker.Key, marker.Value).Scan(&plan).Error; err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(strings.Join(plan, "\n"), "idx_run_markers_pair_digest") {
			t.Fatalf("lookup did not use digest index: %v", plan)
		}
		if _, err := repo.MutateRunsMarker(ctx, []string{"history-a"}, marker, false); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("rollback rejects loss and preserves representable collections", func(t *testing.T) {
		manager := markerTestMigrator(t, dsn)
		// Migrations 3 and 4 are independent of Markers; undo them before testing the marker rollback.
		if err := manager.Steps(-2); err != nil {
			t.Fatal(err)
		}
		_, _ = manager.Close()
		manager = markerTestMigrator(t, dsn)
		if err := manager.Steps(-1); err == nil {
			t.Fatal("lossy rollback unexpectedly succeeded")
		}
		_, _ = manager.Close()
		if err := migrations.Force(dsn, 2); err != nil {
			t.Fatal(err)
		}
		if err := db.Where("run_id = ?", "concurrent-run").Delete(&m.RunMarker{}).Error; err != nil {
			t.Fatal(err)
		}
		manager = markerTestMigrator(t, dsn)
		if err := manager.Steps(-1); err != nil {
			t.Fatal(err)
		}
		_, _ = manager.Close()
		var restored m.TestRun
		if err := db.First(&restored, "id = ?", "history-a").Error; err != nil || restored.Metadata["MARKER"] != " nightly,product=listings " {
			t.Fatalf("rollback lost literal: %#v, %v", restored.Metadata, err)
		}
		if err := migrations.Up(dsn); err != nil {
			t.Fatal(err)
		}
	})
}

func parallelMarkerCalls(t *testing.T, call func() error) {
	t.Helper()
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); errs <- call() }()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
}

func markerTestMigrator(t *testing.T, dsn string) *migrate.Migrate {
	t.Helper()
	source, err := iofs.New(os.DirFS("../../../migrations"), ".")
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	driver, err := pgdriver.WithInstance(db, &pgdriver.Config{})
	if err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	manager, err := migrate.NewWithInstance("iofs", source, "postgres", driver)
	if err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	return manager
}

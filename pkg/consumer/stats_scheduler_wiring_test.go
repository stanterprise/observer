package consumer

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"log/slog"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/stanterprise/observer/internal/models"
	"github.com/stanterprise/observer/internal/repository/postgres"
	"github.com/stanterprise/observer/migrations"
	"github.com/stanterprise/proto-go/testsystem/v1/common"
	"github.com/stanterprise/proto-go/testsystem/v1/entities"
	"github.com/stanterprise/proto-go/testsystem/v1/events"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"
	"google.golang.org/protobuf/encoding/protojson"
	pg "gorm.io/driver/postgres"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

// TestHandleTestEndDefersRunStatsToScheduler runs against a real PostgreSQL
// (OBSERVER_POSTGRES_TEST=1): concurrent test ends no longer recompute run_stats
// themselves, mark the run dirty, and one scheduler flush leaves run_stats equal
// to a fresh recompute.
func TestHandleTestEndDefersRunStatsToScheduler(t *testing.T) {
	if os.Getenv("OBSERVER_POSTGRES_TEST") != "1" {
		t.Skip("set OBSERVER_POSTGRES_TEST=1 to run against a real PostgreSQL")
	}
	ctx := context.Background()
	container, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: testcontainers.ContainerRequest{
			Image:        "postgres:16-alpine",
			ExposedPorts: []string{"5432/tcp"},
			Env:          map[string]string{"POSTGRES_DB": "observer", "POSTGRES_USER": "test", "POSTGRES_PASSWORD": "test"},
			WaitingFor:   wait.ForLog("database system is ready to accept connections").WithOccurrence(2).WithStartupTimeout(time.Minute),
		},
		Started: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := container.Terminate(context.Background()); err != nil {
			t.Errorf("terminate postgres: %v", err)
		}
	}()
	host, err := container.Host(ctx)
	if err != nil {
		t.Fatal(err)
	}
	port, err := container.MappedPort(ctx, "5432/tcp")
	if err != nil {
		t.Fatal(err)
	}
	dsn := fmt.Sprintf("postgres://test:test@%s:%s/observer?sslmode=disable", host, port.Port())
	if err := migrations.Up(dsn); err != nil {
		t.Fatal(err)
	}
	sqlDB, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	registerConsumerTestCleanup(t, "close scheduler test database", sqlDB.Close)
	sqlDB.SetMaxOpenConns(40)
	db, err := gorm.Open(pg.New(pg.Config{Conn: sqlDB}), &gorm.Config{Logger: gormlogger.Default.LogMode(gormlogger.Silent)})
	if err != nil {
		t.Fatal(err)
	}

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	repo := postgres.NewPostgresRepository(db, logger)
	c := &NATSConsumer{
		pgRepo: repo, logger: logger,
		stats: newStatsScheduler(repo, statsSchedulerConfig{Debounce: time.Hour}, logger),
	}

	const runID, n = "sched-run", 32
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			status := common.TestStatus_PASSED
			if i%4 == 0 {
				status = common.TestStatus_FAILED
			}
			data, err := protojson.Marshal(&events.TestEndEventRequest{TestCase: &entities.TestCaseRun{
				Id: fmt.Sprintf("t-%d", i), Name: "t", RunId: runID, ExecutionId: "exec", TestSuiteId: "suite", Status: status,
			}})
			if err == nil {
				err = c.handleTestEnd(ctx, data)
			}
			errs <- err
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}

	var before int64
	if err := db.Model(&models.RunStat{}).Where("run_id = ?", runID).Count(&before).Error; err != nil {
		t.Fatal(err)
	}
	if before != 0 {
		t.Fatal("handleTestEnd must not recompute run_stats synchronously")
	}
	if c.stats.pending() != 1 {
		t.Fatalf("pending runs = %d, want 1", c.stats.pending())
	}

	if left := c.stats.Flush(ctx); left != 0 {
		t.Fatalf("flush left %d runs", left)
	}
	var flushed models.RunStat
	if err := db.First(&flushed, "run_id = ?", runID).Error; err != nil {
		t.Fatal(err)
	}
	if flushed.Total != n || flushed.Failed != n/4 || flushed.Passed != n-n/4 {
		t.Fatalf("run_stats after flush = %+v", flushed)
	}

	if err := repo.RecomputeRunStats(ctx, runID); err != nil {
		t.Fatal(err)
	}
	var fresh models.RunStat
	if err := db.First(&fresh, "run_id = ?", runID).Error; err != nil {
		t.Fatal(err)
	}
	if flushed.Total != fresh.Total || flushed.Passed != fresh.Passed || flushed.Failed != fresh.Failed || flushed.Running != fresh.Running {
		t.Fatalf("flushed %+v != fresh %+v", flushed, fresh)
	}
}

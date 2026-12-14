package consumer

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stanterprise/observer/components/processor/internal/repository/mongodb"
	dbpkg "github.com/stanterprise/observer/internal/database"
	m "github.com/stanterprise/observer/internal/models"
	"github.com/stanterprise/observer/internal/repository/postgres"
	"github.com/testcontainers/testcontainers-go"
	mongocontainer "github.com/testcontainers/testcontainers-go/modules/mongodb"
	"gorm.io/gorm"
)

// realStores is a real MongoDB (live steps) next to a real, migrated
// PostgreSQL. Both are throwaway containers and need OBSERVER_MONGO_TEST=1 and
// OBSERVER_POSTGRES_TEST=1.
type realStores struct {
	mongo *mongodb.MongoRepository
	conn  *dbpkg.MongoDBConnection
	pg    *postgres.PostgresRepository
	gorm  *gorm.DB
}

func startRealStores(t *testing.T) *realStores {
	t.Helper()
	if os.Getenv("OBSERVER_MONGO_TEST") != "1" {
		t.Skip("set OBSERVER_MONGO_TEST=1 and OBSERVER_POSTGRES_TEST=1 to run against real MongoDB and PostgreSQL")
	}
	if os.Getenv("OBSERVER_POSTGRES_TEST") != "1" {
		t.Skip("set OBSERVER_POSTGRES_TEST=1 to run against a real PostgreSQL")
	}
	pg, gdb := startBarrierPostgres(t)

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	container, err := mongocontainer.Run(ctx, "mongo:7.0",
		testcontainers.WithName(fmt.Sprintf("obs-mongoglue-%d", time.Now().UnixNano())))
	if container != nil {
		t.Cleanup(func() {
			if err := testcontainers.TerminateContainer(container); err != nil {
				t.Errorf("terminate mongo container: %v", err)
			}
		})
	}
	if err != nil {
		t.Fatalf("start mongo container: %v", err)
	}
	uri, err := container.ConnectionString(ctx)
	if err != nil {
		t.Fatal(err)
	}
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	conn, err := dbpkg.ConnectMongoDBWithPool(strings.TrimSuffix(uri, "/")+"/observer_glue", dbpkg.MongoPoolConfig{MaxPoolSize: 100, MinPoolSize: 1}, quiet)
	if err != nil {
		t.Fatalf("connect mongo: %v", err)
	}
	t.Cleanup(func() {
		closeCtx, closeCancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer closeCancel()
		_ = conn.Close(closeCtx)
	})
	return &realStores{
		mongo: mongodb.NewMongoRepositoryWithOptions(conn.LiveStepBuffersCollection(), quiet, mongodb.Options{}),
		conn:  conn,
		pg:    pg,
		gorm:  gdb,
	}
}

// consumer returns a NATSConsumer over the real stores; store replaces the
// Mongo repository (to inject faults) when not nil.
func (s *realStores) consumer(store liveStepStore) *NATSConsumer {
	if store == nil {
		store = s.mongo
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	if testing.Verbose() {
		logger = slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	}
	return &NATSConsumer{
		pgRepo: s.pg, bufferRepo: store, logger: logger, partitions: 16, finalized: newFinalizedCache(),
		metrics: noopMetrics{},
		stats:   newStatsScheduler(s.pg, statsSchedulerConfig{Debounce: time.Hour}, logger),
	}
}

// crashBeforeDelete flushes like the real repository but "crashes" after the
// PostgreSQL commit, so the step documents stay behind.
type crashBeforeDelete struct{ *mongodb.MongoRepository }

func (c crashBeforeDelete) FlushLiveSteps(ctx context.Context, key mongodb.LiveStepKey, persist func([]*m.StepDocument, bool) error) error {
	steps, found, release, err := c.LoadLiveSteps(ctx, key)
	if err != nil {
		return err
	}
	defer release()
	if err := persist(steps, found); err != nil {
		return err
	}
	return errors.New("simulated crash between the PostgreSQL commit and the Mongo delete")
}

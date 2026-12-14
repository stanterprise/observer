package consumer

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"sync/atomic"
	"testing"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"
	eventmodel "github.com/stanterprise/observer/internal/event"
	m "github.com/stanterprise/observer/internal/models"
	"github.com/stanterprise/observer/internal/publisher"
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

// startBarrierPostgres starts a throwaway, migrated PostgreSQL (OBSERVER_POSTGRES_TEST=1).
func startBarrierPostgres(t *testing.T) (*postgres.PostgresRepository, *gorm.DB) {
	t.Helper()
	if os.Getenv("OBSERVER_POSTGRES_TEST") != "1" {
		t.Skip("set OBSERVER_POSTGRES_TEST=1 to run against a real PostgreSQL")
	}
	ctx := context.Background()
	container, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: testcontainers.ContainerRequest{
			Name:         fmt.Sprintf("obs-runendbarrier-pg-%d", time.Now().UnixNano()),
			Image:        "postgres:16-alpine",
			ExposedPorts: []string{"5432/tcp"},
			Env:          map[string]string{"POSTGRES_DB": "observer", "POSTGRES_USER": "test", "POSTGRES_PASSWORD": "test"},
			Cmd:          []string{"postgres", "-c", "max_connections=200", "-c", "fsync=off"},
			WaitingFor:   wait.ForLog("database system is ready to accept connections").WithOccurrence(2).WithStartupTimeout(time.Minute),
		},
		Started: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := container.Terminate(context.Background()); err != nil {
			t.Errorf("terminate postgres: %v", err)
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
	dsn := fmt.Sprintf("postgres://test:test@%s:%s/observer?sslmode=disable", host, port.Port())
	if err := migrations.Up(dsn); err != nil {
		t.Fatal(err)
	}
	sqlDB, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	sqlDB.SetMaxOpenConns(60)
	db, err := gorm.Open(pg.New(pg.Config{Conn: sqlDB}), &gorm.Config{Logger: gormlogger.Default.LogMode(gormlogger.Silent)})
	if err != nil {
		t.Fatal(err)
	}
	return postgres.NewPostgresRepository(db, slog.New(slog.NewTextHandler(io.Discard, nil))), db
}

func testEndData(t testing.TB, runID, execID, testID string, status common.TestStatus) json.RawMessage {
	t.Helper()
	data, err := protojson.Marshal(&events.TestEndEventRequest{TestCase: &entities.TestCaseRun{
		Id: testID, Name: testID, RunId: runID, ExecutionId: execID, TestSuiteId: "suite", Status: status,
	}})
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func runEndData(t testing.TB, runID, execID string, status common.TestStatus) json.RawMessage {
	t.Helper()
	data, err := protojson.Marshal(&events.TestRunEndEventRequest{RunId: runID, ExecutionId: execID, FinalStatus: status})
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// A test.end that arrives after the barrier of its execution was finalized is processed, counted
// and its run's stats are recomputed (fake metrics, real PostgreSQL). A replica that did not
// finalize the barrier (empty cache) finds out through the database.
func TestLateEventAfterBarrierFinalizeRealPostgres(t *testing.T) {
	repo, db := startBarrierPostgres(t)
	ctx := context.Background()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	const runID, execID, parts = "late-run", "exec-1", 4

	newReplica := func() (*NATSConsumer, *lateMetrics) {
		lm := &lateMetrics{}
		return &NATSConsumer{
			pgRepo: repo, logger: logger, partitions: parts, finalized: newFinalizedCache(),
			metrics: lm,
			stats:   newStatsScheduler(repo, statsSchedulerConfig{Debounce: time.Hour}, logger),
		}, lm
	}
	a, am := newReplica()
	b, bm := newReplica()
	metaCtx := func(p int) context.Context { return WithEventMeta(ctx, EventMeta{Partition: p, Delivered: 1}) }

	if err := a.handleTestEnd(metaCtx(0), testEndData(t, runID, execID, "t-1", common.TestStatus_PASSED)); err != nil {
		t.Fatal(err)
	}
	for p := 0; p < parts; p++ {
		if err := a.handleRunEnd(metaCtx(p), runEndData(t, runID, execID, common.TestStatus_PASSED)); err != nil {
			t.Fatal(err)
		}
	}
	if am.late.Load() != 0 {
		t.Fatal("events before the finalize must not be late")
	}
	if finalized, _ := a.finalized.lookup(runID, execID); !finalized {
		t.Fatal("replica a did not remember the finalize")
	}
	var before m.RunStat
	if err := db.First(&before, "run_id = ?", runID).Error; err != nil || before.Total != 1 || before.Passed != 1 {
		t.Fatalf("stats at finalize: %+v, %v", before, err)
	}
	a.stats.Flush(ctx) // clear the dirty mark of the first test.end

	// Late test.end on the finalizing replica (cache hit).
	if err := a.handleTestEnd(metaCtx(1), testEndData(t, runID, execID, "t-late-a", common.TestStatus_FAILED)); err != nil {
		t.Fatal(err)
	}
	// Late test.end on another replica (cache miss, database lookup).
	if err := b.handleTestEnd(metaCtx(2), testEndData(t, runID, execID, "t-late-b", common.TestStatus_PASSED)); err != nil {
		t.Fatal(err)
	}
	if am.late.Load() != 1 || bm.late.Load() != 1 {
		t.Fatalf("late counters a=%d b=%d", am.late.Load(), bm.late.Load())
	}
	if a.stats.pending() != 1 || b.stats.pending() != 1 {
		t.Fatalf("stats not marked dirty: %d %d", a.stats.pending(), b.stats.pending())
	}
	// Late events are processed normally.
	var tests int64
	if err := db.Model(&m.Test{}).Where("run_id = ?", runID).Count(&tests).Error; err != nil || tests != 3 {
		t.Fatalf("tests = %d, %v", tests, err)
	}

	if left := a.stats.Flush(ctx); left != 0 {
		t.Fatal("flush left runs")
	}
	var after m.RunStat
	if err := db.First(&after, "run_id = ?", runID).Error; err != nil {
		t.Fatal(err)
	}
	if after.Total != 3 || after.Passed != 2 || after.Failed != 1 {
		t.Fatalf("stats after late events: %+v", after)
	}
	if after.Duration != before.Duration {
		t.Fatalf("duration moved after run end: %d -> %d", before.Duration, after.Duration)
	}
}

// End to end with the real publisher (16 partitions), a real NATS JetStream and PostgreSQL: a run
// with two shards, tests and run.end per shard. Each shard's barrier must finalize exactly once
// (all 16 markers), and the final run state must be right.
func TestRunEndBarrierEndToEnd(t *testing.T) {
	url := natsTestURL(t)
	repo, db := startBarrierPostgres(t)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	const parts = 16
	stream := fmt.Sprintf("barrier_e2e_%d", time.Now().UnixNano())
	prefix := stream + ".events"

	pub, err := publisher.NewNATSPublisher(publisher.NATSConfig{URL: url, StreamName: stream, SubjectPrefix: prefix, Partitions: parts}, logger)
	if err != nil {
		t.Fatal(err)
	}
	registerConsumerTestCleanup(t, "close NATS publisher", pub.Close)
	_, js := connectJS(t, url)
	t.Cleanup(func() { _ = js.DeleteStream(context.Background(), stream) })

	recording := &countingStore{PostgresRepository: repo}
	c := &NATSConsumer{
		pgRepo: repo, runEnd: recording, logger: logger, partitions: parts, finalized: newFinalizedCache(),
		metrics: noopMetrics{},
		stats:   newStatsScheduler(repo, statsSchedulerConfig{Debounce: 50 * time.Millisecond}, logger),
	}
	cfg := engineConfig{
		Stream: stream, ConsumerName: "processor", Prefix: prefix, DLQSubject: prefix + ".dlq", Partitions: parts,
		Workers: 8, AckWait: 10 * time.Second, NakSchedule: []time.Duration{50 * time.Millisecond, 200 * time.Millisecond},
		MaxDeliver: 5, ShutdownTimeout: 10 * time.Second, HandlerTimeout: 30 * time.Second,
	}
	eng := newEngine(js, cfg, c.dispatchEvent, logger, nil)
	ctx, cancel := context.WithCancel(context.Background())
	statsDone := make(chan struct{})
	go func() { defer close(statsDone); c.stats.Run(ctx) }()
	engDone := make(chan error, 1)
	go func() { engDone <- eng.run(ctx) }()
	defer func() {
		cancel()
		<-statsDone
		if err := <-engDone; err != nil {
			t.Errorf("engine: %v", err)
		}
	}()

	const runID = "e2e-run"
	pubCtx, pubCancel := context.WithTimeout(context.Background(), time.Minute)
	defer pubCancel()
	shards := []string{"shard-1", "shard-2"}
	const testsPerShard = 12
	for _, exec := range shards {
		suite := &entities.TestSuiteRun{Id: "suite", RunId: runID, Name: "root"}
		if err := pub.Publish(pubCtx, eventmodel.EventTypeRunStart, &events.ReportRunStartEventRequest{RunId: runID, ExecutionId: exec, Name: "e2e", TestSuites: []*entities.TestSuiteRun{suite}}); err != nil {
			t.Fatal(err)
		}
		for i := 0; i < testsPerShard; i++ {
			status := common.TestStatus_PASSED
			if i == 0 && exec == "shard-2" {
				status = common.TestStatus_FAILED
			}
			tc := &entities.TestCaseRun{Id: fmt.Sprintf("%s-t%d", exec, i), Name: "t", RunId: runID, ExecutionId: exec, TestSuiteId: "suite", Status: status}
			if err := pub.Publish(pubCtx, eventmodel.EventTypeTestEnd, &events.TestEndEventRequest{TestCase: tc}); err != nil {
				t.Fatal(err)
			}
		}
		final := common.TestStatus_PASSED
		if exec == "shard-2" {
			final = common.TestStatus_FAILED
		}
		if err := pub.Publish(pubCtx, eventmodel.EventTypeRunEnd, &events.TestRunEndEventRequest{RunId: runID, ExecutionId: exec, FinalStatus: final}); err != nil {
			t.Fatal(err)
		}
	}

	eventually(t, 60*time.Second, "both barriers finalized", func() bool {
		var n int64
		_ = db.Raw(`SELECT count(*) FROM run_end_barriers WHERE run_id = ? AND finalized_at IS NOT NULL`, runID).Scan(&n).Error
		return n == int64(len(shards))
	})
	eventually(t, 30*time.Second, "stats settled", func() bool {
		var s m.RunStat
		return db.First(&s, "run_id = ?", runID).Error == nil && s.Total == int32(len(shards)*testsPerShard) && s.Running == 0
	})

	if got := recording.finalizations.Load(); got != int32(len(shards)) {
		t.Fatalf("finalizations = %d, want %d (one per execution)", got, len(shards))
	}
	if got := recording.direct.Load(); got != 0 {
		t.Fatalf("partitioned run.end used the direct path %d times", got)
	}
	for _, exec := range shards {
		var arrivals int64
		if err := db.Raw(`SELECT count(*) FROM run_end_barrier_arrivals WHERE run_id = ? AND execution_id = ?`, runID, exec).Scan(&arrivals).Error; err != nil || arrivals != parts {
			t.Fatalf("%s arrivals = %d, %v", exec, arrivals, err)
		}
	}
	var run m.TestRun
	if err := db.First(&run, "id = ?", runID).Error; err != nil {
		t.Fatal(err)
	}
	var stats m.RunStat
	if err := db.First(&stats, "run_id = ?", runID).Error; err != nil {
		t.Fatal(err)
	}
	if run.Status != "FAILED" || run.EndTime == nil || stats.Failed != 1 || stats.Passed != int32(len(shards)*testsPerShard-1) {
		t.Fatalf("final state run=%s ended=%v stats=%+v", run.Status, run.EndTime != nil, stats)
	}
	var executions int64
	if err := db.Model(&m.RunExecution{}).Where("run_id = ? AND finished_at IS NOT NULL", runID).Count(&executions).Error; err != nil || executions != int64(len(shards)) {
		t.Fatalf("finished executions = %d, %v", executions, err)
	}
}

// countingStore counts the run.end calls reaching the repository.
type countingStore struct {
	*postgres.PostgresRepository
	finalizations atomic.Int32
	direct        atomic.Int32
}

func (s *countingStore) HandleRunEnd(ctx context.Context, ev *events.TestRunEndEventRequest) error {
	s.direct.Add(1)
	return s.PostgresRepository.HandleRunEnd(ctx, ev)
}

func (s *countingStore) HandleRunEndMarker(ctx context.Context, ev *events.TestRunEndEventRequest, p, n int) (bool, error) {
	fin, err := s.PostgresRepository.HandleRunEndMarker(ctx, ev, p, n)
	if fin {
		s.finalizations.Add(1)
	}
	return fin, err
}

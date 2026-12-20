package postgres

import (
	"context"
	"fmt"
	"math/rand"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	m "github.com/stanterprise/observer/internal/models"
	"github.com/stanterprise/observer/migrations"
	"github.com/stanterprise/proto-go/testsystem/v1/common"
	"github.com/stanterprise/proto-go/testsystem/v1/events"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"
	pg "gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func barrierRunEnd(runID, execID string, status common.TestStatus) *events.TestRunEndEventRequest {
	endTime := time.Now()
	duration := 90 * time.Second
	return &events.TestRunEndEventRequest{
		RunId:       runID,
		ExecutionId: execID,
		FinalStatus: status,
		StartTime:   timestamppb.New(endTime.Add(-duration)),
		Duration:    durationpb.New(duration),
		EndTime:     timestamppb.New(endTime),
	}
}

// seedBarrierRun starts run/execution and finishes one test per status.
func seedBarrierRun(t testing.TB, repo *PostgresRepository, runID, execID string, statuses ...common.TestStatus) {
	t.Helper()
	for i, status := range statuses {
		l := newLifecycle(runID)
		l.executionID = execID
		l.testID = fmt.Sprintf("%s-t%d", execID, i)
		if i == 0 {
			applyEvents(t, repo, l.runStart())
		}
		applyEvents(t, repo, l.testBegin(0), l.testEnd(status, 0))
	}
}

// secondRepository opens an independent connection pool on the database of fx.
func secondRepository(t testing.TB, fx *pgFixture) *PostgresRepository {
	t.Helper()
	cfg, err := pgx.ParseConfig(fx.dsn)
	if err != nil {
		t.Fatal(err)
	}
	sqlDB := stdlib.OpenDB(*cfg)
	sqlDB.SetMaxOpenConns(40)
	db, err := gorm.Open(pg.New(pg.Config{Conn: sqlDB}), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	return NewPostgresRepository(db, nil)
}

type runSnapshot struct {
	runStatus string
	runEnded  bool
	execs     map[string]string // execution id -> status|duration|ended
	stats     m.RunStat
}

func snapshotRun(t testing.TB, db *gorm.DB, runID string) runSnapshot {
	t.Helper()
	var run m.TestRun
	if err := db.First(&run, "id = ?", runID).Error; err != nil {
		t.Fatalf("load run %s: %v", runID, err)
	}
	var execs []m.RunExecution
	if err := db.Find(&execs, "run_id = ?", runID).Error; err != nil {
		t.Fatal(err)
	}
	snap := runSnapshot{runStatus: run.Status, runEnded: run.EndTime != nil, execs: map[string]string{}}
	for _, e := range execs {
		d := int64(-1)
		if e.Duration != nil {
			d = *e.Duration
		}
		snap.execs[e.ID] = fmt.Sprintf("%s|%d|%v", e.Status, d, e.EndTime != nil)
	}
	if err := db.First(&snap.stats, "run_id = ?", runID).Error; err != nil {
		t.Fatalf("load run_stats %s: %v", runID, err)
	}
	snap.stats.RunID, snap.stats.Name, snap.stats.Duration = "", "", 0
	snap.stats.CreatedAt, snap.stats.UpdatedAt = time.Time{}, time.Time{}
	return snap
}

type barrierRow struct {
	Finalized bool
	Partial   bool
	Arrivals  int
}

func loadBarrier(t testing.TB, db *gorm.DB, runID, execID string) barrierRow {
	t.Helper()
	var row barrierRow
	if err := db.Raw(`SELECT b.finalized_at IS NOT NULL AS finalized, b.partial,
		(SELECT count(*) FROM run_end_barrier_arrivals a WHERE a.run_id = b.run_id AND a.execution_id = b.execution_id) AS arrivals
		FROM run_end_barriers b WHERE b.run_id = ? AND b.execution_id = ?`, runID, execID).Scan(&row).Error; err != nil {
		t.Fatal(err)
	}
	return row
}

var barrierMix = []common.TestStatus{common.TestStatus_PASSED, common.TestStatus_FAILED, common.TestStatus_PASSED, common.TestStatus_SKIPPED, common.TestStatus_PASSED}

func TestRunEndBarrierConcurrentMarkersFinalizeOnce(t *testing.T) {
	fx := newPostgresFixture(t)
	repos := []*PostgresRepository{fx.repo, secondRepository(t, fx)}
	ctx := context.Background()
	const parts = 64

	seedBarrierRun(t, fx.repo, "run-barrier", "exec-1", barrierMix...)
	seedBarrierRun(t, fx.repo, "run-direct", "exec-1", barrierMix...)
	if err := fx.repo.HandleRunEnd(ctx, barrierRunEnd("run-direct", "exec-1", common.TestStatus_FAILED)); err != nil {
		t.Fatal(err)
	}

	var finalizations atomic.Int32
	var wg sync.WaitGroup
	errs := make(chan error, parts)
	start := make(chan struct{})
	for p := 0; p < parts; p++ {
		wg.Add(1)
		go func(p int) {
			defer wg.Done()
			<-start
			fin, err := repos[p%2].HandleRunEndMarker(ctx, barrierRunEnd("run-barrier", "exec-1", common.TestStatus_FAILED), p, parts)
			if fin {
				finalizations.Add(1)
			}
			errs <- err
		}(p)
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if got := finalizations.Load(); got != 1 {
		t.Fatalf("finalizations = %d, want exactly 1", got)
	}
	if b := loadBarrier(t, fx.db, "run-barrier", "exec-1"); !b.Finalized || b.Partial || b.Arrivals != parts {
		t.Fatalf("barrier = %+v", b)
	}
	got, want := snapshotRun(t, fx.db, "run-barrier"), snapshotRun(t, fx.db, "run-direct")
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("barrier result %+v != direct HandleRunEnd result %+v", got, want)
	}
	if got.runStatus != "FAILED" || got.stats.Total != int32(len(barrierMix)) || got.stats.Failed != 1 || got.stats.Passed != 3 || got.stats.Skipped != 1 {
		t.Fatalf("unexpected final state %+v", got)
	}
}

func TestRunEndBarrierRollsBackWithFinalize(t *testing.T) {
	fx := newPostgresFixture(t)
	ctx := context.Background()
	seedBarrierRun(t, fx.repo, "run-rb", "exec-1", barrierMix...)
	ev := barrierRunEnd("run-rb", "exec-1", common.TestStatus_PASSED)

	// The finalize recomputes run_stats; make that fail so the failure happens inside the finalize tx.
	for _, stmt := range []string{
		`CREATE FUNCTION obs_inject_failure() RETURNS trigger AS $$ BEGIN RAISE EXCEPTION 'injected failure'; END $$ LANGUAGE plpgsql`,
		`CREATE TRIGGER obs_inject BEFORE INSERT OR UPDATE ON run_stats FOR EACH ROW EXECUTE FUNCTION obs_inject_failure()`,
	} {
		if err := fx.db.Exec(stmt).Error; err != nil {
			t.Fatal(err)
		}
	}
	for p := 0; p < 2; p++ {
		if fin, err := fx.repo.HandleRunEndMarker(ctx, ev, p, 3); fin || err != nil {
			t.Fatalf("marker %d: finalized=%v err=%v", p, fin, err)
		}
	}
	if fin, err := fx.repo.HandleRunEndMarker(ctx, ev, 2, 3); fin || err == nil {
		t.Fatalf("expected the injected failure, got finalized=%v err=%v", fin, err)
	}
	if b := loadBarrier(t, fx.db, "run-rb", "exec-1"); b.Finalized || b.Arrivals != 2 {
		t.Fatalf("failed finalize left side effects: %+v", b)
	}
	var ended int64
	if err := fx.db.Model(&m.RunExecution{}).Where("run_id = ? AND finished_at IS NOT NULL", "run-rb").Count(&ended).Error; err != nil || ended != 0 {
		t.Fatalf("execution end persisted (%d, %v)", ended, err)
	}

	if err := fx.db.Exec(`DROP TRIGGER obs_inject ON run_stats`).Error; err != nil {
		t.Fatal(err)
	}
	if fin, err := fx.repo.HandleRunEndMarker(ctx, ev, 2, 3); !fin || err != nil {
		t.Fatalf("redelivery: finalized=%v err=%v", fin, err)
	}
	if b := loadBarrier(t, fx.db, "run-rb", "exec-1"); !b.Finalized || b.Arrivals != 3 {
		t.Fatalf("barrier after redelivery = %+v", b)
	}
}

func TestRunEndBarrierOrderAndDuplicates(t *testing.T) {
	fx := newPostgresFixture(t)
	ctx := context.Background()
	const parts = 8
	seedBarrierRun(t, fx.repo, "run-ord", "exec-1", barrierMix...)
	ev := barrierRunEnd("run-ord", "exec-1", common.TestStatus_FAILED)

	rng := rand.New(rand.NewSource(7))
	var seq []int
	for p := 0; p < parts; p++ {
		seq = append(seq, p, p, p) // every marker delivered three times
	}
	rng.Shuffle(len(seq), func(i, j int) { seq[i], seq[j] = seq[j], seq[i] })

	finalizations := 0
	for i, p := range seq {
		fin, err := fx.repo.HandleRunEndMarker(ctx, ev, p, parts)
		if err != nil {
			t.Fatal(err)
		}
		if fin {
			finalizations++
			seen := map[int]bool{}
			for _, q := range seq[:i+1] {
				seen[q] = true
			}
			if len(seen) != parts {
				t.Fatalf("finalized after %d distinct partitions", len(seen))
			}
		}
	}
	if finalizations != 1 {
		t.Fatalf("finalizations = %d, want 1", finalizations)
	}
	first := snapshotRun(t, fx.db, "run-ord")
	var exec m.RunExecution
	if err := fx.db.First(&exec, "run_id = ? AND id = ?", "run-ord", "exec-1").Error; err != nil {
		t.Fatal(err)
	}

	// Redelivered markers after the finalize are no-ops...
	time.Sleep(20 * time.Millisecond)
	for p := 0; p < parts; p++ {
		if fin, err := fx.repo.HandleRunEndMarker(ctx, ev, p, parts); fin || err != nil {
			t.Fatalf("late redelivery: %v %v", fin, err)
		}
	}
	// ...and a redelivered run.end must not move the recorded end later.
	if err := fx.repo.HandleRunEnd(ctx, ev); err != nil {
		t.Fatal(err)
	}
	var again m.RunExecution
	if err := fx.db.First(&again, "run_id = ? AND id = ?", "run-ord", "exec-1").Error; err != nil {
		t.Fatal(err)
	}
	if !again.EndTime.Equal(*exec.EndTime) {
		t.Fatalf("execution end moved from %v to %v", exec.EndTime, again.EndTime)
	}
	if after := snapshotRun(t, fx.db, "run-ord"); fmt.Sprint(after) != fmt.Sprint(first) {
		t.Fatalf("state changed by redelivery: %+v -> %+v", first, after)
	}
	var run m.TestRun
	if err := fx.db.First(&run, "id = ?", "run-ord").Error; err != nil {
		t.Fatal(err)
	}
	if run.EndTime == nil || !run.EndTime.Equal(*exec.EndTime) {
		t.Fatalf("run end %v, execution end %v", run.EndTime, exec.EndTime)
	}
}

func TestRunEndBarrierExecutionsAreIndependent(t *testing.T) {
	fx := newPostgresFixture(t)
	ctx := context.Background()
	const parts = 4
	seedBarrierRun(t, fx.repo, "run-shards", "exec-a", common.TestStatus_PASSED, common.TestStatus_PASSED)
	seedBarrierRun(t, fx.repo, "run-shards", "exec-b", common.TestStatus_FAILED)

	for p := 0; p < parts; p++ {
		if _, err := fx.repo.HandleRunEndMarker(ctx, barrierRunEnd("run-shards", "exec-a", common.TestStatus_PASSED), p, parts); err != nil {
			t.Fatal(err)
		}
	}
	for p := 0; p < parts-1; p++ {
		if fin, err := fx.repo.HandleRunEndMarker(ctx, barrierRunEnd("run-shards", "exec-b", common.TestStatus_FAILED), p, parts); fin || err != nil {
			t.Fatalf("exec-b marker %d: %v %v", p, fin, err)
		}
	}
	if a, b := loadBarrier(t, fx.db, "run-shards", "exec-a"), loadBarrier(t, fx.db, "run-shards", "exec-b"); !a.Finalized || b.Finalized || b.Arrivals != parts-1 {
		t.Fatalf("barriers a=%+v b=%+v", a, b)
	}
	if snap := snapshotRun(t, fx.db, "run-shards"); snap.runStatus != "RUNNING" {
		t.Fatalf("run status with an open shard = %s", snap.runStatus)
	}

	if fin, err := fx.repo.HandleRunEndMarker(ctx, barrierRunEnd("run-shards", "exec-b", common.TestStatus_FAILED), parts-1, parts); !fin || err != nil {
		t.Fatalf("last exec-b marker: %v %v", fin, err)
	}
	snap := snapshotRun(t, fx.db, "run-shards")
	if snap.runStatus != "FAILED" || !snap.runEnded || snap.stats.Total != 3 || snap.stats.Passed != 2 || snap.stats.Failed != 1 || len(snap.execs) != 2 {
		t.Fatalf("aggregate after both executions: %+v", snap)
	}
}

func TestRunEndBarrierWithConcurrentTestEventsAndStats(t *testing.T) {
	fx := newPostgresFixture(t)
	repos := []*PostgresRepository{fx.repo, secondRepository(t, fx)}
	ctx := context.Background()
	const parts, tests = 16, 40
	seedBarrierRun(t, fx.repo, "run-mix", "exec-1", common.TestStatus_PASSED)

	var spin sync.WaitGroup
	errs := make(chan error, parts+tests+8)
	stop := make(chan struct{})
	for i := 0; i < 4; i++ { // stats recompute spinners (the scheduler of the consumer)
		spin.Add(1)
		go func(i int) {
			defer spin.Done()
			for {
				select {
				case <-stop:
					return
				default:
					if err := repos[i%2].RecomputeRunStats(ctx, "run-mix"); err != nil {
						errs <- err
						return
					}
				}
			}
		}(i)
	}
	var work sync.WaitGroup
	for p := 0; p < parts; p++ {
		work.Add(1)
		go func(p int) {
			defer work.Done()
			_, err := repos[p%2].HandleRunEndMarker(ctx, barrierRunEnd("run-mix", "exec-1", common.TestStatus_PASSED), p, parts)
			errs <- err
		}(p)
	}
	for i := 0; i < tests; i++ {
		work.Add(1)
		go func(i int) {
			defer work.Done()
			l := newLifecycle("run-mix")
			l.testID = fmt.Sprintf("mix-%d", i)
			status := common.TestStatus_PASSED
			if i%5 == 0 {
				status = common.TestStatus_FAILED
			}
			for _, ev := range []pgEvent{l.testBegin(0), l.testEnd(status, 0)} {
				if err := ev.apply(ctx, repos[i%2]); err != nil {
					errs <- err
					return
				}
			}
		}(i)
	}
	work.Wait()
	close(stop)
	spin.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if b := loadBarrier(t, fx.db, "run-mix", "exec-1"); !b.Finalized || b.Arrivals != parts {
		t.Fatalf("barrier = %+v", b)
	}
	if err := fx.repo.RecomputeRunStats(ctx, "run-mix"); err != nil {
		t.Fatal(err)
	}
	snap := snapshotRun(t, fx.db, "run-mix")
	if snap.stats.Total != tests+1 || snap.stats.Failed != tests/5 || snap.stats.Passed != tests-tests/5+1 || snap.stats.Running != 0 {
		t.Fatalf("stats = %+v", snap.stats)
	}
}

func TestRunEndBarrierSweeperFinalizesPartialBarrier(t *testing.T) {
	fx := newPostgresFixture(t)
	repos := []*PostgresRepository{fx.repo, secondRepository(t, fx)}
	ctx := context.Background()
	const parts, arrived = 64, 60
	seedBarrierRun(t, fx.repo, "run-sweep", "exec-1", barrierMix...)
	// The stored payload (first marker) is the one the sweeper finalizes with.
	ev := barrierRunEnd("run-sweep", "exec-1", common.TestStatus_TIMEDOUT)
	eventStart := time.Date(2026, 4, 18, 10, 0, 0, 0, time.UTC)
	ev.StartTime = timestamppb.New(eventStart)
	ev.EndTime = timestamppb.New(eventStart.Add(90 * time.Second))
	for p := 0; p < arrived; p++ {
		if fin, err := fx.repo.HandleRunEndMarker(ctx, ev, p, parts); fin || err != nil {
			t.Fatalf("marker %d: %v %v", p, fin, err)
		}
	}
	if n, err := fx.repo.FinalizeStaleRunEndBarriers(ctx, time.Hour); err != nil || n != 0 {
		t.Fatalf("fresh barrier swept: n=%d err=%v", n, err)
	}
	if err := fx.db.Exec(`UPDATE run_end_barriers SET first_marker_at = now() - interval '10 minutes'`).Error; err != nil {
		t.Fatal(err)
	}

	var total atomic.Int32
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			n, err := repos[i%2].FinalizeStaleRunEndBarriers(ctx, time.Minute)
			total.Add(int32(n))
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
	if total.Load() != 1 {
		t.Fatalf("concurrent sweepers finalized %d barriers, want 1", total.Load())
	}
	if b := loadBarrier(t, fx.db, "run-sweep", "exec-1"); !b.Finalized || !b.Partial || b.Arrivals != arrived {
		t.Fatalf("barrier = %+v", b)
	}
	snap := snapshotRun(t, fx.db, "run-sweep")
	if snap.runStatus != "TIMEDOUT" || snap.stats.Total != int32(len(barrierMix)) {
		t.Fatalf("state after sweep = %+v", snap)
	}
	var execution m.RunExecution
	if err := fx.db.Where("run_id = ? AND id = ?", "run-sweep", "exec-1").First(&execution).Error; err != nil {
		t.Fatalf("load swept execution: %v", err)
	}
	wantEnd := eventStart.Add(90 * time.Second)
	if execution.EndTime == nil || !execution.EndTime.Equal(wantEnd) {
		t.Fatalf("swept execution finished_at = %v, want event time %v", execution.EndTime, wantEnd)
	}
	var storedRun m.TestRun
	if err := fx.db.Where("id = ?", "run-sweep").First(&storedRun).Error; err != nil {
		t.Fatalf("load swept run: %v", err)
	}
	if storedRun.EndTime == nil || !storedRun.EndTime.Equal(wantEnd) {
		t.Fatalf("swept run finished_at = %v, want event time %v", storedRun.EndTime, wantEnd)
	}
	if n, err := fx.repo.FinalizeStaleRunEndBarriers(ctx, time.Minute); err != nil || n != 0 {
		t.Fatalf("second sweep: n=%d err=%v", n, err)
	}
	// A marker that arrives after the sweep only records its arrival.
	if fin, err := fx.repo.HandleRunEndMarker(ctx, ev, arrived, parts); fin || err != nil {
		t.Fatalf("late marker: %v %v", fin, err)
	}
	if b := loadBarrier(t, fx.db, "run-sweep", "exec-1"); b.Arrivals != arrived+1 || !b.Partial {
		t.Fatalf("barrier after late marker = %+v", b)
	}
}

func TestRunEndBarrierSweeperSkipsLockedBarrier(t *testing.T) {
	fx := newPostgresFixture(t)
	ctx := context.Background()
	seedBarrierRun(t, fx.repo, "run-lock", "exec-1", barrierMix...)
	if _, err := fx.repo.HandleRunEndMarker(ctx, barrierRunEnd("run-lock", "exec-1", common.TestStatus_PASSED), 0, 2); err != nil {
		t.Fatal(err)
	}
	if err := fx.db.Exec(`UPDATE run_end_barriers SET first_marker_at = now() - interval '1 hour'`).Error; err != nil {
		t.Fatal(err)
	}
	// A marker handler holds the barrier row: the sweeper must leave the barrier to it, not block.
	tx := fx.db.Begin()
	defer tx.Rollback()
	if err := tx.Exec(`SELECT 1 FROM run_end_barriers FOR UPDATE`).Error; err != nil {
		t.Fatal(err)
	}
	cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if n, err := fx.repo.FinalizeStaleRunEndBarriers(cctx, time.Minute); err != nil || n != 0 {
		t.Fatalf("sweep with locked barrier: n=%d err=%v", n, err)
	}
}

func TestRunEndFinalizedLookup(t *testing.T) {
	fx := newPostgresFixture(t)
	ctx := context.Background()
	seedBarrierRun(t, fx.repo, "run-look", "exec-1", barrierMix...)
	ev := barrierRunEnd("run-look", "exec-1", common.TestStatus_PASSED)
	if ok, err := fx.repo.IsRunEndFinalized(ctx, "run-look", "exec-1"); ok || err != nil {
		t.Fatalf("before: %v %v", ok, err)
	}
	if _, err := fx.repo.HandleRunEndMarker(ctx, ev, 0, 1); err != nil {
		t.Fatal(err)
	}
	if ok, err := fx.repo.IsRunEndFinalized(ctx, "run-look", "exec-1"); !ok || err != nil {
		t.Fatalf("after: %v %v", ok, err)
	}
	if ok, _ := fx.repo.IsRunEndFinalized(ctx, "run-look", "exec-2"); ok {
		t.Fatal("other execution must not be finalized")
	}
}

func TestRunEndMarkerValidation(t *testing.T) {
	repo := newSQLitePostgresRepository(t)
	ctx := context.Background()
	ev := barrierRunEnd("r", "e", common.TestStatus_PASSED)
	for name, call := range map[string]func() error{
		"nil event":       func() error { _, err := repo.HandleRunEndMarker(ctx, nil, 0, 1); return err },
		"negative":        func() error { _, err := repo.HandleRunEndMarker(ctx, ev, -1, 4); return err },
		"out of range":    func() error { _, err := repo.HandleRunEndMarker(ctx, ev, 4, 4); return err },
		"zero expected":   func() error { _, err := repo.HandleRunEndMarker(ctx, ev, 0, 0); return err },
		"not postgres":    func() error { _, err := repo.HandleRunEndMarker(ctx, ev, 0, 4); return err },
		"sweep not on pg": func() error { _, err := repo.FinalizeStaleRunEndBarriers(ctx, time.Second); return err },
	} {
		if call() == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
}

func TestRunStatsDurationFrozenAfterRunEnd(t *testing.T) {
	fx := newPostgresFixture(t)
	ctx := context.Background()
	seedBarrierRun(t, fx.repo, "run-dur", "exec-1", barrierMix...)
	duration := func() int64 {
		var d int64
		if err := fx.db.Raw(`SELECT duration FROM run_stats WHERE run_id = ?`, "run-dur").Scan(&d).Error; err != nil {
			t.Fatal(err)
		}
		return d
	}

	if err := fx.repo.RecomputeRunStats(ctx, "run-dur"); err != nil {
		t.Fatal(err)
	}
	running := duration()
	time.Sleep(60 * time.Millisecond)
	if err := fx.repo.RecomputeRunStats(ctx, "run-dur"); err != nil {
		t.Fatal(err)
	}
	if d := duration(); d < running+40 {
		t.Fatalf("duration of a running run did not advance: %d -> %d", running, d)
	}

	if _, err := fx.repo.HandleRunEndMarker(ctx, barrierRunEnd("run-dur", "exec-1", common.TestStatus_PASSED), 0, 1); err != nil {
		t.Fatal(err)
	}
	final := duration()
	time.Sleep(60 * time.Millisecond)
	for i := 0; i < 2; i++ { // debounced recompute and late event recompute
		if err := fx.repo.RecomputeRunStats(ctx, "run-dur"); err != nil {
			t.Fatal(err)
		}
	}
	if d := duration(); d != final {
		t.Fatalf("duration advanced after run.end: %d -> %d", final, d)
	}
	// It equals finished_at - created_at of the stats row.
	var want int64
	if err := fx.db.Raw(`SELECT trunc(extract(epoch FROM (r.finished_at - s.created_at)) * 1000)::bigint
		FROM runs r JOIN run_stats s ON s.run_id = r.id WHERE r.id = ?`, "run-dur").Scan(&want).Error; err != nil {
		t.Fatal(err)
	}
	if final != want {
		t.Fatalf("final duration %d, want %d", final, want)
	}
}

func TestRunEndBarrierMigrationRoundTrip(t *testing.T) {
	fx := newPostgresFixture(t)
	tables := func() int {
		var n int
		if err := fx.db.Raw(`SELECT count(*) FROM information_schema.tables WHERE table_schema = current_schema()
			AND table_name IN ('run_end_barriers', 'run_end_barrier_arrivals')`).Scan(&n).Error; err != nil {
			t.Fatal(err)
		}
		return n
	}
	if n := tables(); n != 2 {
		t.Fatalf("tables after up = %d", n)
	}
	if err := migrations.Down(fx.dsn); err != nil {
		t.Fatalf("down: %v", err)
	}
	if n := tables(); n != 0 {
		t.Fatalf("tables after down = %d", n)
	}
	for i := 0; i < 2; i++ { // up, and up again (idempotent)
		if err := migrations.Up(fx.dsn); err != nil {
			t.Fatalf("up #%d: %v", i+1, err)
		}
	}
	if n := tables(); n != 2 {
		t.Fatalf("tables after up = %d", n)
	}
	if _, err := fx.repo.HandleRunEndMarker(context.Background(), barrierRunEnd("run-mig", "exec-1", common.TestStatus_PASSED), 0, 1); err != nil {
		t.Fatalf("barrier unusable after the roundtrip: %v", err)
	}
}

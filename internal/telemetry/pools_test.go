package telemetry

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/event"
)

// mongoPoolSeq numbers the Mongo pools of the tests. Mongo pool state lives as
// long as the process and its counters never go down, so each test takes a
// pool name of its own: repeated runs (-count) and shuffled runs (-shuffle)
// then never see the totals of another run.
var mongoPoolSeq atomic.Uint64

func uniquePool(base string) string {
	return base + "_" + strconv.FormatUint(mongoPoolSeq.Add(1), 10)
}

// fakeConnector hands out connections that do nothing: enough to exercise the
// statistics of a database/sql pool without a database.
type fakeConnector struct{}

func (fakeConnector) Connect(context.Context) (driver.Conn, error) { return fakeConn{}, nil }
func (fakeConnector) Driver() driver.Driver                        { return fakeDriver{} }

type fakeDriver struct{}

func (fakeDriver) Open(string) (driver.Conn, error) { return fakeConn{}, nil }

type fakeConn struct{}

func (fakeConn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("fake: unsupported") }
func (fakeConn) Close() error                        { return nil }
func (fakeConn) Begin() (driver.Tx, error)           { return nil, errors.New("fake: unsupported") }

// newFakePool returns a pool of at most maxOpen fake connections registered
// as pool name, and unregisters it when the test ends.
func newFakePool(t *testing.T, name string, maxOpen int) *sql.DB {
	t.Helper()
	db := sql.OpenDB(fakeConnector{})
	db.SetMaxOpenConns(maxOpen)
	RegisterPostgresPool(name, db)
	t.Cleanup(func() {
		UnregisterPostgresPool(name)
		_ = db.Close()
	})
	return db
}

func TestPostgresPoolGauges(t *testing.T) {
	tel := startTelemetry(t, testConfig())
	db := newFakePool(t, "pg_gauges", 2)
	ctx := context.Background()

	c1, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	c2, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// The pool is exhausted: a third checkout queues and gives up.
	waitCtx, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
	defer cancel()
	if _, err := db.Conn(waitCtx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("third checkout error = %v, want deadline exceeded", err)
	}

	pool := map[string]string{"pool": "pg_gauges"}
	fams := scrape(t, tel)
	wantValue(t, fams, "observer_postgres_pool_open_connections", pool, 2)
	wantValue(t, fams, "observer_postgres_pool_in_use_connections", pool, 2)
	wantValue(t, fams, "observer_postgres_pool_idle_connections", pool, 0)
	wantValue(t, fams, "observer_postgres_pool_max_open_connections", pool, 2)
	wantValue(t, fams, "observer_postgres_pool_wait_count_total", pool, 1)
	if m := find(fams, "observer_postgres_pool_wait_duration_seconds_total", pool); m == nil || value(m) <= 0 {
		t.Errorf("wait duration = %v, want a positive total", m)
	}

	if err := c1.Close(); err != nil { // returns the connection to the pool
		t.Fatal(err)
	}
	fams = scrape(t, tel)
	wantValue(t, fams, "observer_postgres_pool_open_connections", pool, 2)
	wantValue(t, fams, "observer_postgres_pool_in_use_connections", pool, 1)
	wantValue(t, fams, "observer_postgres_pool_idle_connections", pool, 1)
	if err := c2.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestPostgresPoolRegistration(t *testing.T) {
	// A pool registered before Setup is reported once metrics are running.
	db := newFakePool(t, "pg_early", 1)
	conn, err := db.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	registerTestCleanup(t, "close database connection", conn.Close)

	tel := startTelemetry(t, testConfig())
	wantValue(t, scrape(t, tel), "observer_postgres_pool_in_use_connections", map[string]string{"pool": "pg_early"}, 1)

	// Registering the same name replaces the pool.
	other := sql.OpenDB(fakeConnector{})
	registerTestCleanup(t, "close replacement database pool", other.Close)
	RegisterPostgresPool("pg_early", other)
	wantValue(t, scrape(t, tel), "observer_postgres_pool_in_use_connections", map[string]string{"pool": "pg_early"}, 0)

	// A nil pool is ignored and an unregistered pool disappears.
	RegisterPostgresPool("pg_nil", nil)
	UnregisterPostgresPool("pg_early")
	fams := scrape(t, tel)
	for _, name := range []string{"pg_nil", "pg_early"} {
		if m := find(fams, "observer_postgres_pool_open_connections", map[string]string{"pool": name}); m != nil {
			t.Errorf("pool %q is still reported", name)
		}
	}
}

func TestPostgresPoolEmptyNameIsUnknown(t *testing.T) {
	tel := startTelemetry(t, testConfig())
	newFakePool(t, "", 1)
	if m := find(scrape(t, tel), "observer_postgres_pool_open_connections", map[string]string{"pool": unknownLabel}); m == nil {
		t.Error("pool without a name is not reported as unknown")
	}
}

func emitPool(mon *event.PoolMonitor, typ string, d time.Duration, reason string) {
	mon.Event(&event.PoolEvent{Type: typ, Duration: d, Reason: reason})
}

func TestMongoPoolMonitor(t *testing.T) {
	tel := startTelemetry(t, testConfig())
	name := uniquePool("mongo_events")
	mon := MongoPoolMonitorFor(name)
	pool := map[string]string{"pool": name}

	emitPool(mon, event.ConnectionCreated, 0, "")
	emitPool(mon, event.ConnectionCreated, 0, "")
	emitPool(mon, event.GetStarted, 0, "")

	fams := scrape(t, tel)
	wantValue(t, fams, "observer_mongodb_pool_open_connections", pool, 2)
	wantValue(t, fams, "observer_mongodb_pool_pending_checkouts", pool, 1)
	wantValue(t, fams, "observer_mongodb_pool_in_use_connections", pool, 0)

	emitPool(mon, event.GetSucceeded, 40*time.Millisecond, "")
	fams = scrape(t, tel)
	wantValue(t, fams, "observer_mongodb_pool_pending_checkouts", pool, 0)
	wantValue(t, fams, "observer_mongodb_pool_in_use_connections", pool, 1)
	wantValue(t, fams, "observer_mongodb_pool_idle_connections", pool, 1)
	wantValue(t, fams, "observer_mongodb_pool_connections_created_total", pool, 2)
	checkout := find(fams, "observer_mongodb_pool_checkout_duration_seconds", pool)
	if checkout == nil || checkout.GetHistogram().GetSampleCount() != 1 {
		t.Fatalf("checkout duration histogram = %v, want one sample", checkout)
	}
	if sum := checkout.GetHistogram().GetSampleSum(); sum < 0.039 || sum > 0.041 {
		t.Errorf("checkout duration sum = %v, want 0.04", sum)
	}

	// A wait-queue timeout.
	emitPool(mon, event.GetStarted, 0, "")
	emitPool(mon, event.GetFailed, 0, event.ReasonTimedOut)
	emitPool(mon, event.ConnectionReturned, 0, "")
	emitPool(mon, event.ConnectionClosed, 0, event.ReasonIdle)
	emitPool(mon, event.ConnectionClosed, 0, "a reason from a newer driver")

	fams = scrape(t, tel)
	wantValue(t, fams, "observer_mongodb_pool_checkout_failures_total", map[string]string{"pool": name, "reason": "timeout"}, 1)
	wantValue(t, fams, "observer_mongodb_pool_checkout_failures_total", map[string]string{"pool": name, "reason": "other"}, 0)
	wantValue(t, fams, "observer_mongodb_pool_connections_closed_total", map[string]string{"pool": name, "reason": "idle"}, 1)
	wantValue(t, fams, "observer_mongodb_pool_connections_closed_total", map[string]string{"pool": name, "reason": "other"}, 1)
	wantValue(t, fams, "observer_mongodb_pool_pending_checkouts", pool, 0)
	wantValue(t, fams, "observer_mongodb_pool_in_use_connections", pool, 0)
	wantValue(t, fams, "observer_mongodb_pool_open_connections", pool, 0)
}

func TestMongoPoolMonitorBeforeSetupAndDefaultName(t *testing.T) {
	// Events delivered before Setup are not lost, and the default monitor
	// reports pool="mongodb".
	mon := MongoPoolMonitor()
	before := mongoPoolFor(defaultMongoPool).created.Load()
	emitPool(mon, event.ConnectionCreated, 0, "")
	emitPool(mon, event.GetStarted, 0, "")
	emitPool(mon, event.GetSucceeded, time.Millisecond, "") // no histogram yet: must not panic
	emitPool(mon, event.ConnectionReturned, 0, "")
	emitPool(mon, event.ConnectionClosed, 0, event.ReasonIdle)

	tel := startTelemetry(t, testConfig())
	m := find(scrape(t, tel), "observer_mongodb_pool_connections_created_total", map[string]string{"pool": defaultMongoPool})
	if m == nil || value(m) != float64(before+1) {
		t.Errorf("created connections = %v, want %d", m, before+1)
	}
}

func TestMongoPoolMonitorIgnoresUnknownAndNilEvents(t *testing.T) {
	name := uniquePool("mongo_ignored")
	mon := MongoPoolMonitorFor(name)
	mon.Event(nil)
	emitPool(mon, event.PoolCleared, 0, "")
	emitPool(mon, "NotAnEvent", 0, "")
	p := mongoPoolFor(name)
	if p.open() != 0 || p.checkedOut.Load() != 0 || p.pending.Load() != 0 {
		t.Errorf("unrelated events changed the pool: open=%d checkedOut=%d pending=%d", p.open(), p.checkedOut.Load(), p.pending.Load())
	}
}

func TestMongoPoolMonitorsWithTheSameNameShareSeries(t *testing.T) {
	name := uniquePool("mongo_shared")
	a, b := MongoPoolMonitorFor(name), MongoPoolMonitorFor(name)
	emitPool(a, event.ConnectionCreated, 0, "")
	emitPool(b, event.ConnectionCreated, 0, "")
	if got := mongoPoolFor(name).created.Load(); got != 2 {
		t.Errorf("created = %d, want 2", got)
	}
}

func TestMongoPoolMonitorConcurrent(t *testing.T) {
	tel := startTelemetry(t, testConfig())
	name := uniquePool("mongo_concurrent")
	mon := MongoPoolMonitorFor(name)

	const workers, rounds = 8, 200
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range rounds {
				emitPool(mon, event.ConnectionCreated, 0, "")
				emitPool(mon, event.GetStarted, 0, "")
				emitPool(mon, event.GetSucceeded, time.Millisecond, "")
				emitPool(mon, event.ConnectionReturned, 0, "")
				emitPool(mon, event.ConnectionClosed, 0, event.ReasonStale)
			}
		}()
	}
	// Collect while events arrive.
	for range 5 {
		scrape(t, tel)
	}
	wg.Wait()

	fams := scrape(t, tel)
	pool := map[string]string{"pool": name}
	wantValue(t, fams, "observer_mongodb_pool_connections_created_total", pool, workers*rounds)
	wantValue(t, fams, "observer_mongodb_pool_in_use_connections", pool, 0)
	wantValue(t, fams, "observer_mongodb_pool_pending_checkouts", pool, 0)
	wantValue(t, fams, "observer_mongodb_pool_open_connections", pool, 0)
}

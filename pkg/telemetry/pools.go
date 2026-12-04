package telemetry

import (
	"context"
	"database/sql"
	"sync"
	"sync/atomic"

	"go.mongodb.org/mongo-driver/event"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

// defaultMongoPool is the pool label of MongoPoolMonitor.
const defaultMongoPool = "mongodb"

// poolLabel returns the pool label value for name.
func poolLabel(name string) string {
	if name == "" {
		return unknownLabel
	}
	return name
}

// postgresPools are the database/sql pools reported by the observable gauges.
// The registry is global and read at collection time, so a pool can be
// registered before or after Setup.
var postgresPools = struct {
	sync.RWMutex
	pools map[string]*sql.DB
}{pools: make(map[string]*sql.DB)}

// RegisterPostgresPool reports the statistics of db as the observer_postgres_pool_*
// metrics with pool=name. The statistics are read from sql.DBStats when metrics
// are collected, so registration costs nothing on the query path. It may be
// called before or after Setup. Registering a name again replaces the pool; a
// nil db is ignored.
func RegisterPostgresPool(name string, db *sql.DB) {
	if db == nil {
		return
	}
	postgresPools.Lock()
	postgresPools.pools[poolLabel(name)] = db
	postgresPools.Unlock()
}

// UnregisterPostgresPool stops reporting the pool registered under name.
func UnregisterPostgresPool(name string) {
	postgresPools.Lock()
	delete(postgresPools.pools, poolLabel(name))
	postgresPools.Unlock()
}

// registerPostgresPools creates the pool instruments and the callback that
// reads sql.DBStats of every registered pool.
func registerPostgresPools(meter metric.Meter) error {
	b := &builder{meter: meter}
	open := b.observableGauge("observer_postgres_pool_open_connections",
		"Established connections of a PostgreSQL pool, in use and idle.")
	inUse := b.observableGauge("observer_postgres_pool_in_use_connections",
		"Connections of a PostgreSQL pool currently in use.")
	idle := b.observableGauge("observer_postgres_pool_idle_connections",
		"Idle connections of a PostgreSQL pool.")
	maxOpen := b.observableGauge("observer_postgres_pool_max_open_connections",
		"Configured maximum number of open connections of a PostgreSQL pool (0 is unlimited).")
	waitCount := b.observableCounter("observer_postgres_pool_wait_count",
		"Connection requests that had to wait for a free connection.")
	waitDuration, err := meter.Float64ObservableCounter("observer_postgres_pool_wait_duration",
		metric.WithDescription("Total time connection requests spent waiting for a free connection."),
		metric.WithUnit("s"))
	b.fail(err)
	if err := b.err(); err != nil {
		return err
	}

	_, err = meter.RegisterCallback(func(_ context.Context, o metric.Observer) error {
		postgresPools.RLock()
		defer postgresPools.RUnlock()
		for name, db := range postgresPools.pools {
			s := db.Stats()
			pool := metric.WithAttributes(attribute.String("pool", name))
			o.ObserveInt64(open, int64(s.OpenConnections), pool)
			o.ObserveInt64(inUse, int64(s.InUse), pool)
			o.ObserveInt64(idle, int64(s.Idle), pool)
			o.ObserveInt64(maxOpen, int64(s.MaxOpenConnections), pool)
			o.ObserveInt64(waitCount, s.WaitCount, pool)
			o.ObserveFloat64(waitDuration, s.WaitDuration.Seconds(), pool)
		}
		return nil
	}, open, inUse, idle, maxOpen, waitCount, waitDuration)
	return err
}

// reasonLabel maps a reason reported by the MongoDB driver to a bounded label
// value.
type reasonLabel struct{ driver, label string }

var (
	mongoCloseReasons = [...]reasonLabel{
		{event.ReasonIdle, "idle"},
		{event.ReasonStale, "stale"},
		{event.ReasonPoolClosed, "pool_closed"},
		{event.ReasonConnectionErrored, "conn_error"},
		{event.ReasonError, "error"},
	}
	mongoFailReasons = [...]reasonLabel{
		{event.ReasonTimedOut, "timeout"},
		{event.ReasonPoolClosed, "pool_closed"},
		{event.ReasonConnectionErrored, "conn_error"},
	}
)

// reasonIndex returns the index of the driver reason in table, or len(table)
// for reasons the table does not know (reported as "other").
func reasonIndex(table []reasonLabel, reason string) int {
	for i := range table {
		if table[i].driver == reason {
			return i
		}
	}
	return len(table)
}

func reasonName(table []reasonLabel, i int) string {
	if i < len(table) {
		return table[i].label
	}
	return otherLabel
}

// mongoPool accumulates the connection pool events of one MongoDB client. All
// state is kept in atomics so that the monitor works whether it is created
// before or after Setup.
type mongoPool struct {
	name  string
	attrs attrs // {pool}, for the checkout duration histogram

	created    atomic.Int64
	checkedOut atomic.Int64
	pending    atomic.Int64
	// closed and failures count by reason; the last element is "other".
	closed   [len(mongoCloseReasons) + 1]atomic.Int64
	failures [len(mongoFailReasons) + 1]atomic.Int64
}

// mongoPools holds the pools by name: monitors created with the same name
// report into the same series.
var mongoPools = struct {
	sync.Mutex
	pools map[string]*mongoPool
}{pools: make(map[string]*mongoPool)}

// mongoCheckout is the checkout duration histogram, set while telemetry is
// running.
var mongoCheckout atomic.Pointer[metric.Float64Histogram]

func mongoPoolFor(name string) *mongoPool {
	name = poolLabel(name)
	mongoPools.Lock()
	defer mongoPools.Unlock()
	p := mongoPools.pools[name]
	if p == nil {
		p = &mongoPool{name: name, attrs: newAttrs(attribute.String("pool", name))}
		mongoPools.pools[name] = p
	}
	return p
}

// MongoPoolMonitor returns a connection pool monitor that reports the pool
// of a MongoDB client as the observer_mongodb_pool_* metrics with
// pool="mongodb". Install it when building the client:
//
//	options.Client().SetPoolMonitor(telemetry.MongoPoolMonitor())
//
// The monitor may be created before or after Setup. To observe several
// clients separately use MongoPoolMonitorFor.
func MongoPoolMonitor() *event.PoolMonitor {
	return MongoPoolMonitorFor(defaultMongoPool)
}

// MongoPoolMonitorFor is like MongoPoolMonitor with a custom pool label.
// Monitors created with the same name share their series.
func MongoPoolMonitorFor(pool string) *event.PoolMonitor {
	return &event.PoolMonitor{Event: mongoPoolFor(pool).handle}
}

func (p *mongoPool) handle(e *event.PoolEvent) {
	if e == nil {
		return
	}
	switch e.Type {
	case event.ConnectionCreated:
		p.created.Add(1)
	case event.ConnectionClosed:
		p.closed[reasonIndex(mongoCloseReasons[:], e.Reason)].Add(1)
	case event.GetStarted:
		p.pending.Add(1)
	case event.GetSucceeded:
		p.pending.Add(-1)
		p.checkedOut.Add(1)
		if h := mongoCheckout.Load(); h != nil {
			(*h).Record(context.Background(), seconds(e.Duration), p.attrs.rec...)
		}
	case event.GetFailed:
		p.pending.Add(-1)
		p.failures[reasonIndex(mongoFailReasons[:], e.Reason)].Add(1)
	case event.ConnectionReturned:
		p.checkedOut.Add(-1)
	}
}

// open returns the established connections: created minus closed.
func (p *mongoPool) open() int64 {
	open := p.created.Load()
	for i := range p.closed {
		open -= p.closed[i].Load()
	}
	return max(open, 0)
}

// registerMongoPools creates the pool instruments and the callback that
// reports every pool a monitor was created for.
func registerMongoPools(meter metric.Meter) error {
	b := &builder{meter: meter}
	openConns := b.observableGauge("observer_mongodb_pool_open_connections",
		"Established connections of a MongoDB pool, checked out and available.")
	inUseConns := b.observableGauge("observer_mongodb_pool_in_use_connections",
		"Connections of a MongoDB pool currently checked out.")
	idleConns := b.observableGauge("observer_mongodb_pool_idle_connections",
		"Established connections of a MongoDB pool that are not checked out.")
	pendingCheckouts := b.observableGauge("observer_mongodb_pool_pending_checkouts",
		"Connection checkouts of a MongoDB pool waiting for a connection.")
	createdConns := b.observableCounter("observer_mongodb_pool_connections_created",
		"Connections created by a MongoDB pool.")
	closedConns := b.observableCounter("observer_mongodb_pool_connections_closed",
		"Connections closed by a MongoDB pool, by reason.")
	failedCheckouts := b.observableCounter("observer_mongodb_pool_checkout_failures",
		"Failed connection checkouts of a MongoDB pool, by reason (timeout is a wait-queue timeout).")
	checkout := b.seconds("observer_mongodb_pool_checkout_duration",
		"Time to check a connection out of a MongoDB pool.", dbOpBuckets)
	if err := b.err(); err != nil {
		return err
	}

	_, err := meter.RegisterCallback(func(_ context.Context, o metric.Observer) error {
		mongoPools.Lock()
		pools := make([]*mongoPool, 0, len(mongoPools.pools))
		for _, p := range mongoPools.pools {
			pools = append(pools, p)
		}
		mongoPools.Unlock()

		for _, p := range pools {
			pool := attribute.String("pool", p.name)
			poolOpt := metric.WithAttributes(pool)
			open, inUse := p.open(), max(p.checkedOut.Load(), 0)
			o.ObserveInt64(openConns, open, poolOpt)
			o.ObserveInt64(inUseConns, inUse, poolOpt)
			o.ObserveInt64(idleConns, max(open-inUse, 0), poolOpt)
			o.ObserveInt64(pendingCheckouts, max(p.pending.Load(), 0), poolOpt)
			o.ObserveInt64(createdConns, p.created.Load(), poolOpt)
			for i := range p.closed {
				reason := attribute.String("reason", reasonName(mongoCloseReasons[:], i))
				o.ObserveInt64(closedConns, p.closed[i].Load(), metric.WithAttributes(pool, reason))
			}
			for i := range p.failures {
				reason := attribute.String("reason", reasonName(mongoFailReasons[:], i))
				o.ObserveInt64(failedCheckouts, p.failures[i].Load(), metric.WithAttributes(pool, reason))
			}
		}
		return nil
	}, openConns, inUseConns, idleConns, pendingCheckouts, createdConns, closedConns, failedCheckouts)
	if err != nil {
		return err
	}
	mongoCheckout.Store(&checkout)
	return nil
}

// unregisterMongoPools makes the monitors stop recording durations.
func unregisterMongoPools() { mongoCheckout.Store(nil) }

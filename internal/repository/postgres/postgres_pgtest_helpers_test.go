package postgres

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/stanterprise/observer/migrations"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"
	pg "gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// pgTestEnv is the opt-in switch shared by every PostgreSQL integration test.
const pgTestEnv = "OBSERVER_POSTGRES_TEST"

func postgresTestsEnabled() bool { return os.Getenv(pgTestEnv) == "1" }

// requirePostgres skips tests that rely on PostgreSQL-only SQL (data-modifying CTEs,
// advisory locks, GREATEST/LEAST, jsonb functions) unless the opt-in switch is set.
func requirePostgres(t testing.TB) {
	t.Helper()
	if !postgresTestsEnabled() {
		t.Skipf("set %s=1 to run PostgreSQL integration tests", pgTestEnv)
	}
}

// sharedPostgres lazily starts ONE PostgreSQL container per test binary. Every test gets its
// own database cloned from a migrated template, so tests are isolated and cheap.
var sharedPostgres struct {
	once      sync.Once
	err       error
	container testcontainers.Container
	host      string
	port      string
	createMu  sync.Mutex
	seq       atomic.Int64
}

const pgTemplateDB = "observer_template"

// pgTestImageEnv overrides the PostgreSQL image of the integration tests (the repository targets
// PostgreSQL 16 and 17: run the tests with OBSERVER_POSTGRES_TEST_IMAGE=postgres:17-alpine as well).
const pgTestImageEnv = "OBSERVER_POSTGRES_TEST_IMAGE"

func pgTestImage() string {
	if image := os.Getenv(pgTestImageEnv); image != "" {
		return image
	}
	return "postgres:16-alpine"
}

func pgDSN(database string) string {
	return fmt.Sprintf("postgres://test:test@%s:%s/%s?sslmode=disable", sharedPostgres.host, sharedPostgres.port, database)
}

func startSharedPostgres() error {
	sharedPostgres.once.Do(func() {
		ctx := context.Background()
		container, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
			ContainerRequest: testcontainers.ContainerRequest{
				Image:        pgTestImage(),
				ExposedPorts: []string{"5432/tcp"},
				Env:          map[string]string{"POSTGRES_DB": "postgres", "POSTGRES_USER": "test", "POSTGRES_PASSWORD": "test"},
				Cmd: []string{"postgres", "-c", "max_connections=400", "-c", "fsync=off",
					"-c", "synchronous_commit=off", "-c", "full_page_writes=off"},
				WaitingFor: wait.ForLog("database system is ready to accept connections").WithOccurrence(2).WithStartupTimeout(time.Minute),
			},
			Started: true,
		})
		if err != nil {
			sharedPostgres.err = fmt.Errorf("start postgres container: %w", err)
			return
		}
		sharedPostgres.container = container
		if sharedPostgres.host, err = container.Host(ctx); err != nil {
			sharedPostgres.err = err
			return
		}
		port, err := container.MappedPort(ctx, "5432/tcp")
		if err != nil {
			sharedPostgres.err = err
			return
		}
		sharedPostgres.port = port.Port()

		admin, err := sql.Open("pgx", pgDSN("postgres"))
		if err != nil {
			sharedPostgres.err = err
			return
		}
		defer func() { _ = admin.Close() }()
		if _, err := admin.ExecContext(ctx, "CREATE DATABASE "+pgTemplateDB); err != nil {
			sharedPostgres.err = fmt.Errorf("create template database: %w", err)
			return
		}
		if err := migrations.Up(pgDSN(pgTemplateDB)); err != nil {
			sharedPostgres.err = fmt.Errorf("migrate template database: %w", err)
			return
		}
	})
	return sharedPostgres.err
}

// TestMain terminates the shared PostgreSQL container (if any test started it).
func TestMain(m *testing.M) {
	code := m.Run()
	if sharedPostgres.container != nil {
		if err := sharedPostgres.container.Terminate(context.Background()); err != nil {
			fmt.Fprintf(os.Stderr, "terminate shared postgres container: %v\n", err)
		}
	}
	os.Exit(code)
}

// sqlRecorder counts what a repository call sends to PostgreSQL, at two levels:
//   - gorm: statements that went through a GORM callback (what the repository code issued);
//   - wire: every query pgx executed, which also contains BEGIN/COMMIT (client/server round trips).
type sqlRecorder struct {
	mu   sync.Mutex
	gorm []string
	wire []string
}

func (r *sqlRecorder) Reset() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.gorm, r.wire = nil, nil
}

func (r *sqlRecorder) GormStatements() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.gorm...)
}

func (r *sqlRecorder) WireStatements() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.wire...)
}

func (r *sqlRecorder) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	r.mu.Lock()
	r.wire = append(r.wire, data.SQL)
	r.mu.Unlock()
	return ctx
}

func (r *sqlRecorder) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func (r *sqlRecorder) attach(t testing.TB, db *gorm.DB) {
	t.Helper()
	record := func(tx *gorm.DB) {
		r.mu.Lock()
		r.gorm = append(r.gorm, tx.Statement.SQL.String())
		r.mu.Unlock()
	}
	cb := db.Callback()
	for name, register := range map[string]func(string) error{
		"create": func(n string) error { return cb.Create().After("gorm:create").Register(n, record) },
		"query":  func(n string) error { return cb.Query().After("gorm:query").Register(n, record) },
		"update": func(n string) error { return cb.Update().After("gorm:update").Register(n, record) },
		"delete": func(n string) error { return cb.Delete().After("gorm:delete").Register(n, record) },
		"row":    func(n string) error { return cb.Row().After("gorm:row").Register(n, record) },
		"raw":    func(n string) error { return cb.Raw().After("gorm:raw").Register(n, record) },
	} {
		if err := register("test:record_" + name); err != nil {
			t.Fatalf("register %s recorder: %v", name, err)
		}
	}
}

// pgFixture is one isolated, migrated PostgreSQL database plus a repository on top of it.
type pgFixture struct {
	repo *PostgresRepository
	db   *gorm.DB
	sql  *sql.DB
	rec  *sqlRecorder
	dsn  string
	name string
}

// newPostgresFixture requires the opt-in switch, then returns a fresh database cloned from the
// migrated template. The pool is large enough for the concurrency tests.
func newPostgresFixture(t testing.TB) *pgFixture {
	t.Helper()
	requirePostgres(t)
	if err := startSharedPostgres(); err != nil {
		t.Fatalf("shared postgres: %v", err)
	}

	name := fmt.Sprintf("obs_t_%d_%d", os.Getpid(), sharedPostgres.seq.Add(1))
	ctx := context.Background()
	admin, err := sql.Open("pgx", pgDSN("postgres"))
	if err != nil {
		t.Fatalf("open admin connection: %v", err)
	}
	sharedPostgres.createMu.Lock()
	_, err = admin.ExecContext(ctx, fmt.Sprintf("CREATE DATABASE %s TEMPLATE %s", name, pgTemplateDB))
	sharedPostgres.createMu.Unlock()
	if err != nil {
		_ = admin.Close()
		t.Fatalf("create database %s: %v", name, err)
	}

	dsn := pgDSN(name)
	connConfig, err := pgx.ParseConfig(dsn)
	if err != nil {
		t.Fatalf("parse dsn: %v", err)
	}
	rec := &sqlRecorder{}
	connConfig.Tracer = rec
	sqlDB := stdlib.OpenDB(*connConfig)
	sqlDB.SetMaxOpenConns(40)
	sqlDB.SetMaxIdleConns(40)

	db, err := gorm.Open(pg.New(pg.Config{Conn: sqlDB}), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatalf("open gorm: %v", err)
	}
	rec.attach(t, db)

	t.Cleanup(func() {
		_ = sqlDB.Close()
		if _, err := admin.ExecContext(ctx, fmt.Sprintf("DROP DATABASE IF EXISTS %s WITH (FORCE)", name)); err != nil {
			t.Errorf("drop database %s: %v", name, err)
		}
		_ = admin.Close()
	})

	return &pgFixture{repo: NewPostgresRepository(db, nil), db: db, sql: sqlDB, rec: rec, dsn: dsn, name: name}
}

// newTestRepository returns a repository on a real PostgreSQL database when the opt-in switch is
// set, and on in-memory SQLite otherwise. Use it for tests whose code paths work on both; tests
// that exercise PostgreSQL-only SQL call newPostgresFixture (or requirePostgres) directly.
func newTestRepository(t *testing.T) *PostgresRepository {
	t.Helper()
	if postgresTestsEnabled() {
		return newPostgresFixture(t).repo
	}
	return newSQLitePostgresRepository(t)
}

// seedRunSuite inserts the parent rows (run, suite) that PostgreSQL foreign keys require when a
// test seeds tests/attempts by hand instead of going through the repository.
func seedRunSuite(t testing.TB, db *gorm.DB, runID string, suiteIDs ...string) {
	t.Helper()
	now := time.Now()
	if err := db.Exec(`INSERT INTO runs (id, status, created_at, updated_at) VALUES (?, 'RUNNING', ?, ?) ON CONFLICT (id) DO NOTHING`, runID, now, now).Error; err != nil {
		t.Fatalf("seed run %s: %v", runID, err)
	}
	for _, suiteID := range suiteIDs {
		if err := db.Exec(`INSERT INTO suites (id, run_id, external_suite_id, status, created_at, updated_at) VALUES (?, ?, ?, 'RUNNING', ?, ?) ON CONFLICT (id, run_id) DO NOTHING`,
			suiteID, runID, suiteID, now, now).Error; err != nil {
			t.Fatalf("seed suite %s: %v", suiteID, err)
		}
	}
}

// compactSQL collapses whitespace so statements can be logged on one line.
func compactSQL(statement string) string {
	return strings.Join(strings.Fields(statement), " ")
}

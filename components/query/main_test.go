package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stanterprise/observer/internal/database"
	"github.com/stanterprise/observer/migrations"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"
	"go.opentelemetry.io/otel/metric/noop"
)

func TestQueryAdmissionRejectsBeforeExecuting(t *testing.T) {
	histogram, err := noop.NewMeterProvider().Meter("test").Float64Histogram("duration")
	if err != nil {
		t.Fatal(err)
	}
	started, release, completed := make(chan struct{}), make(chan struct{}), make(chan struct{})
	handler := requestBudget(1, histogram, slog.Default())(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		close(started)
		<-release
		w.WriteHeader(http.StatusOK)
	}))
	go func() {
		handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/api/search", nil))
		close(completed)
	}()
	defer func() {
		close(release)
		<-completed
	}()
	<-started
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/search/complete", nil))
	if response.Code != http.StatusServiceUnavailable || response.Body.String() != "{\"error\":\"query service busy\"}\n" {
		t.Fatalf("admission returned %d %s", response.Code, response.Body)
	}
}

func TestQueryExportsRequestDuration(t *testing.T) {
	t.Setenv("METRICS_PORT", "127.0.0.1:0")
	t.Setenv("OTEL_EXPORTER_OTLP_METRICS_ENDPOINT", "none")
	logger := slog.Default()
	tel, duration, err := startTelemetry(t.Context(), logger)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { stopTelemetry(tel, logger) })
	handler := requestBudget(1, duration, logger)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusGatewayTimeout)
	}))
	handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/api/search", nil))

	client := &http.Client{Timeout: 2 * time.Second}
	response, err := client.Get("http://" + tel.Addr() + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := response.Body.Close(); err != nil {
			t.Error(err)
		}
	}()
	scrape, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	if response.StatusCode != 200 || !strings.Contains(string(scrape), `observer_query_request_duration_seconds_count{http_response_status_code="504",outcome="timeout"} 1`) {
		t.Fatal("scrape did not count the timed-out Query request")
	}
}

func TestQueryPostgresReadinessAndReadOnlyPool(t *testing.T) {
	if os.Getenv("OBSERVER_POSTGRES_TEST") != "1" {
		t.Skip("set OBSERVER_POSTGRES_TEST=1 to run the isolated Query PostgreSQL test")
	}
	t.Setenv("ENABLE_AUTO_MIGRATE", "true")
	t.Setenv("ENV", "local")
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	pg, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: testcontainers.ContainerRequest{
			Image:        "postgres:16-alpine",
			ExposedPorts: []string{"5432/tcp"},
			Env:          map[string]string{"POSTGRES_DB": "query", "POSTGRES_USER": "test", "POSTGRES_PASSWORD": "test"},
			WaitingFor:   wait.ForLog("database system is ready to accept connections").WithOccurrence(2).WithStartupTimeout(time.Minute),
		},
		Started: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := pg.Terminate(context.Background()); err != nil {
			t.Error(err)
		}
	})
	host, err := pg.Host(ctx)
	if err != nil {
		t.Fatal(err)
	}
	port, err := pg.MappedPort(ctx, "5432/tcp")
	if err != nil {
		t.Fatal(err)
	}
	dsn := fmt.Sprintf("postgres://test:test@%s:%s/query?sslmode=disable", host, port.Port())
	pool, err := database.OpenPostgresReadPool(dsn, database.PostgresPoolConfig{MaxOpenConns: 5, MaxIdleConns: 2}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := pool.Close(); err != nil {
			t.Error(err)
		}
	})
	db, err := pool.DB.DB()
	if err != nil {
		t.Fatal(err)
	}
	if err := db.PingContext(ctx); err != nil {
		t.Fatal(err)
	}
	if err := checkSchema(ctx, db); err == nil {
		t.Fatal("Query was ready without migrations")
	}
	if err := migrations.Up(dsn); err != nil {
		t.Fatal(err)
	}
	if err := checkSchema(ctx, db); err != nil {
		t.Fatal(err)
	}
	admin, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := admin.Close(); err != nil {
			t.Error(err)
		}
	}()
	if _, err := admin.ExecContext(ctx, `CREATE ROLE search_reader LOGIN PASSWORD 'search_test';
		GRANT SELECT ON runs, run_markers TO search_reader`); err != nil {
		t.Fatal(err)
	}
	reader, err := sql.Open("pgx", fmt.Sprintf("postgres://search_reader:search_test@%s:%s/query?sslmode=disable", host, port.Port()))
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := reader.Close(); err != nil {
			t.Error(err)
		}
	}()
	if err := reader.PingContext(ctx); err != nil {
		t.Fatal(err)
	}
	if err := checkSchema(ctx, reader); err == nil {
		t.Fatal("Query was ready without the run_stats grant")
	}
	if _, err := admin.ExecContext(ctx, `GRANT SELECT ON run_stats TO search_reader`); err != nil {
		t.Fatal(err)
	}
	if err := checkSchema(ctx, reader); err != nil {
		t.Fatalf("Query was not ready with the Search grants: %v", err)
	}
	_, err = db.ExecContext(ctx, `INSERT INTO runs (id, name) VALUES ('unexpected', 'Query must not write')`)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "25006" {
		t.Fatalf("Query attempted write: got %v, want read-only SQLSTATE 25006", err)
	}
	if err := pg.Stop(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if err := checkSchema(ctx, db); err == nil {
		t.Fatal("Query was ready with PostgreSQL stopped")
	}
}

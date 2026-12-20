package main

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	queryapi "github.com/stanterprise/observer/components/query/internal/api"
	"github.com/stanterprise/observer/components/query/internal/metricsengine"
	"github.com/stanterprise/observer/internal/database"
	"github.com/stanterprise/observer/internal/search"
	"github.com/stanterprise/observer/internal/telemetry"
	"github.com/stanterprise/observer/internal/version"
)

func main() {
	port := flag.String("port", envOr("PORT", "8082"), "Query HTTP port")
	flag.Parse()
	logger := slog.New(slog.NewTextHandler(os.Stdout, nil))
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, *port, logger); err != nil {
		logger.Error("query service stopped", "error", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, port string, logger *slog.Logger) error {
	if _, err := positiveInt("PORT", port, 65535); err != nil {
		return err
	}
	inFlight, err := positiveInt("QUERY_MAX_IN_FLIGHT", envOr("QUERY_MAX_IN_FLIGHT", "5"), 65535)
	if err != nil {
		return err
	}
	dsn := database.PostgresDSNFromEnv()
	if dsn == "" {
		return errors.New("PostgreSQL is required; set POSTGRES_DSN, DATABASE_URL, or POSTGRES_HOST")
	}
	defaults := database.DefaultPostgresPoolConfig()
	defaults.MaxOpenConns, defaults.MaxIdleConns = 5, 2
	pool, err := database.PostgresPoolConfigFromEnvWithDefaults(defaults)
	if err != nil {
		return err
	}
	pg, err := database.OpenPostgresReadPool(dsn, pool, logger)
	if err != nil {
		return err
	}
	defer func() {
		if err := pg.Close(); err != nil {
			logger.Warn("failed to close PostgreSQL pool", "error", err)
		}
	}()
	sqlDB, err := pg.DB.DB()
	if err != nil {
		return fmt.Errorf("get PostgreSQL pool: %w", err)
	}

	telemetry.RegisterPostgresPool("query", sqlDB)
	defer telemetry.UnregisterPostgresPool("query")
	telemetry.AddReadinessCheck("postgres", func(ctx context.Context) error { return checkSchema(ctx, sqlDB) })
	defer telemetry.RemoveReadinessCheck("postgres")

	tel, duration, err := startTelemetry(ctx, logger)
	if err != nil {
		return err
	}
	defer stopTelemetry(tel, logger)

	engine, closeMetrics, err := startMetricsEngine(ctx, dsn, tel, logger)
	if err != nil {
		return err
	}
	defer closeMetrics()
	metricsHTTP, err := positiveInt("METRICS_HTTP_MAX_IN_FLIGHT", envOr("METRICS_HTTP_MAX_IN_FLIGHT", "16"), 65535)
	if err != nil {
		return err
	}

	router := chi.NewRouter()
	router.Use(middleware.StripSlashes)
	// Metrics evaluation has its own admission so slow analytics never consume Search slots.
	router.With(requestBudget(metricsHTTP, duration, logger)).Method(http.MethodPost, metricsengine.EvaluatePath, engine.Handler())
	router.Group(func(searchRoutes chi.Router) {
		searchRoutes.Use(requestBudget(inFlight, duration, logger))
		queryapi.NewSearchHandler(search.NewEngine(pg.DB), logger).RegisterRoutes(searchRoutes)
	})
	addr := net.JoinHostPort(os.Getenv("QUERY_BIND_HOST"), port)
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("listen for Query HTTP: %w", err)
	}
	requestCtx, cancelRequests := context.WithCancel(context.Background())
	defer cancelRequests()
	server := &http.Server{
		Handler:           router,
		BaseContext:       func(net.Listener) context.Context { return requestCtx },
		ReadHeaderTimeout: 2 * time.Second,
		ReadTimeout:       5 * time.Second,
		WriteTimeout:      12 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    64 << 10,
	}
	served := make(chan error, 1)
	go func() { served <- server.Serve(listener) }()
	logger.Info("query server listening", "addr", listener.Addr(), "version", version.Version, "commit", version.Commit)
	select {
	case err := <-served:
		return fmt.Errorf("serve Query HTTP: %w", err)
	case <-ctx.Done():
	}
	telemetry.SetDraining()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	if err := server.Shutdown(shutdownCtx); err != nil {
		cancelRequests()
		if closeErr := server.Close(); closeErr != nil {
			logger.Warn("forced Query HTTP close failed", "error", closeErr)
		}
		return fmt.Errorf("drain Query HTTP: %w", err)
	}
	return nil
}

func checkSchema(ctx context.Context, db *sql.DB) error {
	_, err := db.ExecContext(ctx, `SELECT runs.id, runs.name, runs.status, runs.started_at, runs.created_at, runs.updated_at,
		run_markers.run_id, key, value, run_stats.run_id, total, passed, failed, flaky, skipped, broken,
		timedout, interrupted, unknown, not_run, running, run_stats.duration
		FROM runs CROSS JOIN run_markers CROSS JOIN run_stats WHERE FALSE`)
	if err != nil {
		return errors.New("PostgreSQL or the migrated search schema is unavailable")
	}
	return nil
}

func positiveInt(name, value string, max int) (int, error) {
	n, err := strconv.Atoi(value)
	if err != nil || n < 1 || n > max {
		return 0, fmt.Errorf("%s must be an integer between 1 and %d", name, max)
	}
	return n, nil
}

func envOr(key, fallback string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return fallback
}

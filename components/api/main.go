package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/stanterprise/observer/components/api/internal/api"
	"github.com/stanterprise/observer/components/api/internal/websocket"
	"github.com/stanterprise/observer/internal/database"
	"github.com/stanterprise/observer/internal/repository/postgres"
	"github.com/stanterprise/observer/internal/storage"
	"github.com/stanterprise/observer/internal/telemetry"
	"github.com/stanterprise/observer/internal/version"
)

func main() {
	port := flag.String("port", envOr("PORT", "8080"), "HTTP port to listen on")
	flag.Parse()

	logger := slog.New(slog.NewTextHandler(os.Stdout, nil))
	queryProxy, err := api.NewQueryProxy(envOr("QUERY_BACKEND_URL", "http://127.0.0.1:8082"), logger)
	if err != nil {
		logger.Error("invalid Query upstream configuration", "error", err)
		os.Exit(1)
	}
	defer queryProxy.Close()
	metricsClient, err := api.NewQueryMetricsClient(envOr("QUERY_BACKEND_URL", "http://127.0.0.1:8082"), logger)
	if err != nil {
		logger.Error("invalid Query upstream configuration", "error", err)
		os.Exit(1)
	}
	defer metricsClient.Close()

	// Metrics and health server (/metrics, /healthz, /readyz). Not fatal when
	// it cannot start.
	tel := startTelemetry(context.Background(), logger)
	defer stopTelemetry(tel, logger)

	// Connect to PostgreSQL (required for the REST API).
	pgDB, err := database.ConnectPostgresFromEnv(logger)
	if err != nil {
		logger.Error("postgres connect failed", "error", err)
		os.Exit(1)
	}
	if pgDB == nil {
		logger.Error("POSTGRES_DSN / DATABASE_URL not set; PostgreSQL is required for the REST API")
		os.Exit(1)
	}
	defer func() {
		if closeErr := pgDB.Close(); closeErr != nil {
			logger.Warn("failed to close postgres connection", "error", closeErr)
		}
	}()

	if sqlDB, sqlErr := pgDB.DB.DB(); sqlErr == nil {
		telemetry.RegisterPostgresPool("primary", sqlDB)
		defer telemetry.UnregisterPostgresPool("primary")
		removeChecks := registerReadiness(sqlDB)
		defer removeChecks()
	}

	// Create database-backed handlers.
	pgRepo := postgres.NewPostgresRepository(pgDB.DB, logger)

	// Initialize storage driver (optional)
	storageDriver, err := storage.NewDriverFromEnv(logger)
	if err != nil {
		logger.Error("failed to initialize storage driver", "error", err)
		os.Exit(1)
	}
	if storageDriver != nil {
		logger.Info("storage driver initialized for API", "driver", storageDriver.Name())
		// Ensure cleanup
		defer func() {
			if closeErr := storageDriver.Close(); closeErr != nil {
				logger.Warn("failed to close storage driver", "error", closeErr)
			}
		}()
	} else {
		logger.Info("storage driver not configured; attachment retrieval will use inline storage only")
	}

	postgresHandler := api.NewPostgresHandler(pgRepo, logger)
	postgresAttachmentHandler := api.NewPostgresAttachmentHandler(pgRepo, storageDriver, logger)
	filterHandler := api.NewFilterHandler(pgRepo, logger)
	projectHandler := api.NewProjectHandler(pgRepo, logger)
	metricHandler := api.NewMetricHandler(pgRepo, metricsClient, logger)

	// Initialize WebSocket hub
	hub := websocket.NewHub(logger)

	// Configure NATS for WebSocket if NATS_URL is provided
	natsURL := os.Getenv("NATS_URL")
	if natsURL != "" {
		wsConfig := websocket.NATSConfig{
			URL:          natsURL,
			StreamName:   envOr("NATS_STREAM", "tests_events"),
			ConsumerName: envOr("NATS_WS_CONSUMER", "websocket"),
			BatchSize:    10,
			MaxWait:      5 * time.Second,
		}

		if err := hub.InitNATS(wsConfig); err != nil {
			logger.Error("failed to initialize NATS for WebSocket", "error", err)
			os.Exit(1)
		}
	}

	// Start WebSocket hub in background
	hubCtx, hubCancel := context.WithCancel(context.Background())
	defer hubCancel()

	go hub.Run(hubCtx, websocket.NATSConfig{
		BatchSize: 10,
		MaxWait:   5 * time.Second,
	})

	// Create HTTP server with endpoints
	router := chi.NewRouter()
	router.Use(middleware.StripSlashes)

	// Health check endpoint
	router.Get("/health", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		if _, err := fmt.Fprint(w, "OK\n"); err != nil {
			logger.Debug("failed to write health response", "error", err)
		}
	})
	router.Get("/api/version", version.Handler)
	router.Get("/ws", func(w http.ResponseWriter, r *http.Request) {
		hub.ServeWS(w, r)
	})
	router.Get("/", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		if _, err := fmt.Fprint(w, `Observer API Service
Available endpoints:
  GET /health - Health check
  GET /api/version - Build version info
  GET /ws - WebSocket endpoint for real-time events

WebSocket Filters (Query Parameters):
  ?eventTypes=test.begin,test.end    - Filter by event types (comma-separated)
                                       Available: test.begin, test.end, step.begin, step.end,
                                                  suite.begin, suite.end, test.failure, test.error,
                                                  stdout, stderr
  ?runId=<run_id>                    - Filter by run ID
  ?testId=<test_id>                  - Filter by test ID
  ?suiteId=<suite_id>                - Filter by suite ID

Example: ws://localhost:8080/ws?eventTypes=test.begin,test.end&runId=my-run-123

REST API:
  GET  /api/tests           - List test cases (supports ?runId, ?status, ?search, ?limit, ?offset)
  GET  /api/tests/{id}      - Get specific test case with steps
  GET  /api/runs            - List all test runs
  GET  /api/runs/{runId}    - Get run details with statistics
  GET  /api/filters         - List saved OQL filters (POST to create)
  GET  /api/filters/{id}    - Get a saved filter (PUT to update, DELETE to remove)
  GET  /api/projects        - List projects (POST to create)
  GET  /api/projects/{id}   - Get a project with children and metrics (PATCH, DELETE)
  GET  /api/projects/{id}/metrics - List project metrics (POST to create)
  GET  /api/metrics/types   - Metric type registry and window presets
  GET  /api/metrics/{id}    - Get a metric (PATCH, DELETE)
  GET  /api/metrics/{id}/thresholds - Threshold policy history (POST appends a version)
  GET  /api/metrics/{id}/evaluation - Graded metric summary and series (POST .../evaluation/refresh)
`); err != nil {
			logger.Debug("failed to write API index response", "error", err)
		}
	})

	// REST API endpoints
	postgresHandler.RegisterRoutes(router)
	postgresAttachmentHandler.RegisterRoutes(router)
	queryProxy.RegisterRoutes(router)
	filterHandler.RegisterRoutes(router)
	projectHandler.RegisterRoutes(router)
	metricHandler.RegisterRoutes(router)

	addr := ":" + *port

	// Wrap with CORS middleware for local development
	handler := corsMiddleware(router, logger)

	srv := &http.Server{
		Addr:    addr,
		Handler: handler,
	}

	logger.Info("api server starting",
		"version", version.Version,
		"commit", version.Commit,
		"addr", addr,
		"rest_api", "/api/tests, /api/runs")

	// Run server in separate goroutine and capture fatal serve errors.
	errChan := make(chan error, 1)
	go func() {
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			errChan <- fmt.Errorf("serve failed: %w", err)
		}
		close(errChan)
	}()

	// Graceful shutdown handling or fatal serve error.
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	select {
	case sig := <-sigCh:
		logger.Info("shutdown signal received", "signal", sig)
	case err := <-errChan:
		if err != nil {
			logger.Error("server serve error", "error", err)
		}
	}

	// Fail /readyz before draining so that traffic stops first.
	telemetry.SetDraining()

	// Stop WebSocket hub
	hubCancel()

	// Allow up to 5s for graceful stop.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil {
		logger.Error("shutdown error", "error", err)
		stopTelemetry(tel, logger)
		os.Exit(1)
	}
	logger.Info("api server stopped gracefully")

	// If Serve returned an error earlier, exit non-zero.
	select {
	case err := <-errChan:
		if err != nil {
			os.Exit(1)
		}
	default:
	}
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// corsMiddleware adds CORS headers to support local web development
// where the web UI runs on a different port (e.g., Vite dev server on :3000)
func corsMiddleware(next http.Handler, logger *slog.Logger) http.Handler {
	allowedOrigins := envOr("CORS_ALLOWED_ORIGINS", "*")

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := r.Header.Get("Origin")

		// Set CORS headers
		if allowedOrigins == "*" {
			w.Header().Set("Access-Control-Allow-Origin", "*")
		} else if origin != "" {
			// TODO: Check origin against allowedOrigins list
			w.Header().Set("Access-Control-Allow-Origin", origin)
		}

		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization")
		w.Header().Set("Access-Control-Allow-Credentials", "true")

		// Handle preflight requests
		if r.Method == "OPTIONS" {
			w.WriteHeader(http.StatusNoContent)
			return
		}

		next.ServeHTTP(w, r)
	})
}

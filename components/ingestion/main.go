package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/stanterprise/observer/components/ingestion/internal/healthhttp"
	"github.com/stanterprise/observer/internal/partition"
	"github.com/stanterprise/observer/internal/publisher"
	"github.com/stanterprise/observer/internal/server"
	"github.com/stanterprise/observer/internal/storage"
	"github.com/stanterprise/observer/internal/telemetry"
	"github.com/stanterprise/observer/internal/version"
	"google.golang.org/grpc"
)

func main() {
	var (
		port       = flag.String("port", envOr("PORT", "50051"), "TCP port to listen on")
		healthPort = flag.String("health-port", envOr("HEALTH_PORT", "8081"), "HTTP health check port")
	)
	flag.Parse()

	logger := slog.New(slog.NewTextHandler(os.Stdout, nil))
	storageDriver, err := storage.NewDriverFromEnv(logger)
	if err != nil {
		logger.Error("failed to initialize storage driver", "error", err)
		os.Exit(1)
	}
	if storageDriver != nil {
		defer func() {
			if err := storageDriver.Close(); err != nil {
				logger.Warn("failed to close storage driver", "error", err)
			}
		}()
	}
	mode := envOr("OBSERVER_MODE", "distributed")
	grpcServer, err := newIngestionGRPCServer(logger, mode, os.Getenv("INGESTION_AUTH_KEY"))
	if err != nil {
		logger.Error("invalid ingestion authentication configuration", "error", err)
		os.Exit(1)
	}

	reflectionEnabled, err := strconv.ParseBool(envOr("GRPC_REFLECTION", "false"))
	if err != nil {
		logger.Error("invalid GRPC_REFLECTION value", "error", err)
		os.Exit(1)
	}
	if reflectionEnabled && mode != "local" {
		logger.Error("GRPC_REFLECTION can only be enabled in local mode")
		os.Exit(1)
	}

	partitions, err := parsePartitions(os.Getenv("NATS_PARTITIONS"))
	if err != nil {
		logger.Error("invalid NATS_PARTITIONS value", "error", err)
		os.Exit(1)
	}

	// Metrics and health server (/metrics, /healthz, /readyz). Not fatal when
	// it cannot start. The gRPC server keeps its own health service and
	// HEALTH_PORT endpoint for existing probes.
	tel := startTelemetry(context.Background(), logger)

	addr := ":" + *port
	lis, err := net.Listen("tcp", addr)
	if err != nil {
		logger.Error("listen failed", "error", err, "addr", addr)
		os.Exit(1)
	}

	// Initialize NATS publisher if NATS_URL is configured
	var pub *publisher.NATSPublisher
	if natsURL := os.Getenv("NATS_URL"); natsURL != "" {
		cfg := publisher.NATSConfig{
			URL:           natsURL,
			StreamName:    envOr("NATS_STREAM", publisher.DefaultStreamName),
			SubjectPrefix: envOr("NATS_SUBJECT_PREFIX", publisher.DefaultSubjectPrefix),
			Partitions:    partitions,
		}
		pub, err = publisher.NewNATSPublisher(cfg, logger)
		if err != nil {
			logger.Error("failed to initialize NATS publisher", "error", err)
			os.Exit(1)
		}
		defer func() {
			if err := pub.Close(); err != nil {
				logger.Error("failed to close NATS publisher", "error", err)
			}
		}()
		removeChecks := registerReadiness(pub.Connected)
		defer removeChecks()
		logger.Info("NATS publisher enabled", "url", natsURL)
	} else {
		logger.Info("NATS publisher disabled - NATS_URL not set")
	}

	// Start HTTP health check server for GCE load balancer compatibility
	healthServer := healthhttp.NewServer(*healthPort, logger)
	go func() {
		if err := healthServer.Start(); err != nil {
			logger.Error("HTTP health server failed", "error", err)
		}
	}()

	// Ingestion service does not use database directly - it publishes to NATS
	// For now, we run without DB to maintain stateless ingestion pattern
	if pub != nil {
		server.RegisterServicesWithPublisherAndStorage(grpcServer, logger, pub, storageDriver)
	} else {
		server.RegisterServices(grpcServer, logger, nil)
	}
	if reflectionEnabled {
		logger.Warn("gRPC reflection is enabled; use only in local development")
		server.RegisterReflection(grpcServer)
	}
	logger.Info("ingestion server starting", "version", version.Version, "commit", version.Commit, "addr", lis.Addr().String())

	// Run server in separate goroutine and capture fatal serve errors.
	errChan := make(chan error, 1)
	go func() {
		if err := grpcServer.Serve(lis); err != nil {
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

	// Allow up to 5s for graceful stop.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Shutdown HTTP health server
	if err := healthServer.Shutdown(ctx); err != nil {
		logger.Error("HTTP health server shutdown error", "error", err)
	}

	done := make(chan struct{})
	go func() {
		grpcServer.GracefulStop()
		close(done)
	}()
	select {
	case <-ctx.Done():
		logger.Warn("graceful stop timeout, forcing stop")
		grpcServer.Stop()
	case <-done:
		logger.Info("ingestion server stopped gracefully")
	}
	stopTelemetry(tel, logger)

	// If Serve returned an error earlier, exit non-zero.
	select {
	case err := <-errChan:
		if err != nil {
			os.Exit(1)
		}
	default:
	}
}

func newIngestionGRPCServer(logger *slog.Logger, mode, authKey string) (*grpc.Server, error) {
	switch mode {
	case "local":
		if authKey != "" {
			return nil, fmt.Errorf("INGESTION_AUTH_KEY must not be set in local mode")
		}
		return server.NewGRPCServer(logger), nil
	case "distributed":
		if authKey == "" {
			return nil, fmt.Errorf("INGESTION_AUTH_KEY is required in distributed mode")
		}
		return server.NewAuthenticatedGRPCServer(logger, authKey)
	default:
		return nil, fmt.Errorf("OBSERVER_MODE must be either local or distributed")
	}
}

// parsePartitions parses NATS_PARTITIONS: empty selects the default (64),
// 0 selects the legacy subjects, otherwise 1..partition.MaxPartitions.
func parsePartitions(v string) (int, error) {
	if v == "" {
		return partition.DefaultPartitions, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return 0, fmt.Errorf("NATS_PARTITIONS must be an integer: %w", err)
	}
	if err := publisher.ValidatePartitions(n); err != nil {
		return 0, fmt.Errorf("NATS_PARTITIONS: %w", err)
	}
	return n, nil
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

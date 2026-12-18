package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/stanterprise/observer/internal/database"
	"github.com/stanterprise/observer/internal/repository/postgres"
	"github.com/stanterprise/observer/internal/storage"
)

func main() {
	dryRun := flag.Bool("dry-run", false, "inspect inline attachments without uploading or changing PostgreSQL")
	batchSize := flag.Int("batch-size", 100, "number of attempts loaded per database batch")
	flag.Parse()

	logger := slog.New(slog.NewTextHandler(os.Stdout, nil))
	if err := run(logger, *batchSize, *dryRun); err != nil {
		logger.Error("attachment migration failed", "error", err)
		os.Exit(1)
	}
}

func run(logger *slog.Logger, batchSize int, dryRun bool) error {
	if batchSize < 1 {
		return fmt.Errorf("batch-size must be positive")
	}
	driver, err := storage.NewDriverFromEnv(logger)
	if err != nil {
		return fmt.Errorf("initialize S3 storage: %w", err)
	}
	if driver == nil || driver.Name() != "s3" {
		return errors.New("set STORAGE_DRIVER=s3 and configure S3 before migrating attachments")
	}
	defer func() {
		if err := driver.Close(); err != nil {
			logger.Warn("failed to close storage driver", "error", err)
		}
	}()

	pgDB, err := database.ConnectPostgresFromEnv(logger)
	if err != nil {
		return fmt.Errorf("connect to PostgreSQL: %w", err)
	}
	if pgDB == nil {
		return errors.New("POSTGRES_DSN or DATABASE_URL is required")
	}
	defer func() {
		if err := pgDB.Close(); err != nil {
			logger.Warn("failed to close PostgreSQL connection", "error", err)
		}
	}()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	repo := postgres.NewPostgresRepository(pgDB.DB, logger)
	stats, err := repo.MigrateInlineAttachments(ctx, driver, batchSize, dryRun, func(stats postgres.AttachmentMigrationStats) {
		logger.Info("attachment migration progress",
			"dry_run", dryRun,
			"attempts_scanned", stats.AttemptsScanned,
			"attachments_found", stats.AttachmentsFound,
			"attachments_moved", stats.AttachmentsMoved,
			"bytes_found", stats.BytesFound,
			"bytes_moved", stats.BytesMoved)
	})
	if err != nil {
		return err
	}
	logger.Info("attachment migration complete",
		"dry_run", dryRun,
		"attempts_scanned", stats.AttemptsScanned,
		"attachments_found", stats.AttachmentsFound,
		"attachments_moved", stats.AttachmentsMoved,
		"bytes_found", stats.BytesFound,
		"bytes_moved", stats.BytesMoved)
	return nil
}

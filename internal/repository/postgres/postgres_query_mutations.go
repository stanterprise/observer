package postgres

import (
	"context"
	"fmt"

	m "github.com/stanterprise/observer/internal/models"
	"github.com/stanterprise/observer/internal/repository"
	"gorm.io/gorm"
)

func (r *PostgresRepository) DeleteRuns(ctx context.Context, runIDs []string) (int64, error) {
	if err := r.ensureDB(); err != nil {
		return 0, err
	}
	if len(runIDs) == 0 {
		return 0, nil
	}
	for _, runID := range runIDs {
		if err := repository.ValidateRunID(runID); err != nil {
			return 0, fmt.Errorf("invalid runID %s: %w", runID, err)
		}
	}

	var deletedRuns int64
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("run_id IN ?", runIDs).Delete(&m.Attachment{}).Error; err != nil {
			return fmt.Errorf("delete run attachments: %w", err)
		}
		if err := tx.Where("run_id IN ?", runIDs).Delete(&m.TestAttempt{}).Error; err != nil {
			return fmt.Errorf("delete run attempts: %w", err)
		}
		if err := tx.Where("run_id IN ?", runIDs).Delete(&m.Test{}).Error; err != nil {
			return fmt.Errorf("delete run tests: %w", err)
		}
		if err := tx.Where("run_id IN ?", runIDs).Delete(&m.Suite{}).Error; err != nil {
			return fmt.Errorf("delete run suites: %w", err)
		}
		if err := tx.Where("run_id IN ?", runIDs).Delete(&m.RunExecution{}).Error; err != nil {
			return fmt.Errorf("delete run executions: %w", err)
		}
		if err := tx.Where("run_id IN ?", runIDs).Delete(&m.RunMarker{}).Error; err != nil {
			return fmt.Errorf("delete run markers: %w", err)
		}

		result := tx.Where("id IN ?", runIDs).Delete(&m.TestRun{})
		if result.Error != nil {
			return fmt.Errorf("delete runs: %w", result.Error)
		}
		deletedRuns = result.RowsAffected
		return nil
	})
	if err != nil {
		return 0, err
	}

	return deletedRuns, nil
}

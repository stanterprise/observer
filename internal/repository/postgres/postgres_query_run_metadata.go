package postgres

import (
	"context"
	"fmt"

	m "github.com/stanterprise/observer/internal/models"
)

// GetRunListFieldsByIDs returns the lifecycle status and public metadata from the runs table.
func (r *PostgresRepository) GetRunListFieldsByIDs(ctx context.Context, runIDs []string) (map[string]m.TestRun, error) {
	if err := r.ensureDB(); err != nil {
		return nil, err
	}
	if len(runIDs) == 0 {
		return map[string]m.TestRun{}, nil
	}

	var runs []m.TestRun
	if err := r.db.WithContext(ctx).
		Model(&m.TestRun{}).
		Select("id", "status", "metadata", "started_at", "finished_at", "duration").
		Where("id IN ?", runIDs).
		Find(&runs).Error; err != nil {
		return nil, fmt.Errorf("load run list fields: %w", err)
	}

	byRunID := make(map[string]m.TestRun, len(runs))
	for _, run := range runs {
		run.Metadata = publicRunMetadata(run.Metadata)
		byRunID[run.ID] = run
	}

	return byRunID, nil
}

package postgres

import (
	"context"
	"errors"
	"fmt"

	m "github.com/stanterprise/observer/internal/models"
	"gorm.io/gorm"
)

// GetRunOverview reads the run row and persisted counters without hydrating the test tree.
func (r *PostgresRepository) GetRunOverview(ctx context.Context, runID string) (*m.TestRun, *m.RunStat, error) {
	if err := r.ensureDB(); err != nil {
		return nil, nil, err
	}
	db := r.db.WithContext(ctx)
	var run m.TestRun
	err := db.Select("id", "name", "status", "duration", "started_at", "finished_at", "created_at", "updated_at").
		Take(&run, "id = ?", runID).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("load run overview: %w", err)
	}
	var stats m.RunStat
	err = db.Take(&stats, "run_id = ?", runID).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return &run, nil, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("load run overview statistics: %w", err)
	}
	return &run, &stats, nil
}

// ListRunTestSummaries returns logical tests in ID order without reading their step or log payloads.
// A nil slice signals a missing run; a present run may have an empty page.
func (r *PostgresRepository) ListRunTestSummaries(ctx context.Context, runID, after, status string, limit int) ([]m.Test, error) {
	if err := r.ensureDB(); err != nil {
		return nil, err
	}
	db := r.db.WithContext(ctx)
	var run m.TestRun
	err := db.Select("id").Take(&run, "id = ?", runID).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("find run for test page: %w", err)
	}
	page := db.Table("tests t").Where("t.run_id = ?", runID)
	if after != "" {
		page = page.Where("t.id > ?", after)
	}
	const columns = "t.id, t.run_id, t.suite_id, t.name, t.title, t.started_at, t.finished_at, t.duration, t.created_at, t.updated_at"
	canonical := CanonicalTestStatusSQL("t")
	if status == "" {
		page = page.Select(columns + ", " + canonical + " AS status")
	} else {
		// The returned value is known from the predicate; don't evaluate the expression twice.
		page = page.Select(columns+", CAST(? AS text) AS status", status).Where(canonical+" = ?", status)
	}
	tests := make([]m.Test, 0, limit)
	if err := page.Order("t.id").Limit(limit).Scan(&tests).Error; err != nil {
		return nil, fmt.Errorf("list run test summaries: %w", err)
	}
	return tests, nil
}

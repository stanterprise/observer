package postgres

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	m "github.com/stanterprise/observer/internal/models"
	"github.com/stanterprise/observer/internal/repository"
	"gorm.io/gorm"
)

func (r *PostgresRepository) ListRuns(ctx context.Context, filter ListRunsFilter, limit, offset int64) ([]*m.TestRun, int64, error) {
	if err := r.ensureDB(); err != nil {
		return nil, 0, err
	}
	if limit <= 0 {
		limit = 50
	}
	if offset < 0 {
		offset = 0
	}

	query := r.db.WithContext(ctx).Model(&m.TestRun{})
	query, err := r.applyRunListFilter(ctx, query, filter)
	if err != nil {
		return nil, 0, err
	}

	var total int64
	if err := query.Count(&total).Error; err != nil {
		return nil, 0, fmt.Errorf("count runs: %w", err)
	}

	var runs []*m.TestRun
	if err := query.Order("created_at desc").Offset(int(offset)).Limit(int(limit)).Find(&runs).Error; err != nil {
		return nil, 0, fmt.Errorf("list runs: %w", err)
	}
	if err := hydrateRunMarkers(r.db.WithContext(ctx), runs); err != nil {
		return nil, 0, err
	}

	return runs, total, nil
}

func (r *PostgresRepository) GetRun(ctx context.Context, runID string, includeSteps bool) (*m.TestRun, error) {
	if err := repository.ValidateRunID(runID); err != nil {
		return nil, err
	}
	if err := r.ensureDB(); err != nil {
		return nil, err
	}

	runDocs, err := r.buildRuns(ctx, []string{runID}, includeSteps, false)
	if err != nil {
		return nil, err
	}
	if len(runDocs) == 0 {
		return nil, nil
	}

	return runDocs[0], nil
}

func (r *PostgresRepository) GetRunSummary(ctx context.Context, runID string) (*m.TestRun, error) {
	if err := repository.ValidateRunID(runID); err != nil {
		return nil, err
	}
	if err := r.ensureDB(); err != nil {
		return nil, err
	}

	runDocs, err := r.buildRuns(ctx, []string{runID}, false, true)
	if err != nil {
		return nil, err
	}
	if len(runDocs) == 0 {
		return nil, nil
	}

	return runDocs[0], nil
}

func (r *PostgresRepository) GetRunDetailVersion(ctx context.Context, runID string) (string, bool, error) {
	if err := repository.ValidateRunID(runID); err != nil {
		return "", false, err
	}
	if err := r.ensureDB(); err != nil {
		return "", false, err
	}

	var version struct {
		RunCount        int64  `gorm:"column:run_count"`
		RunUpdatedAt    string `gorm:"column:run_updated_at"`
		ExecutionCount  int64  `gorm:"column:execution_count"`
		ExecutionUpdate string `gorm:"column:execution_updated_at"`
		SuiteCount      int64  `gorm:"column:suite_count"`
		SuiteUpdatedAt  string `gorm:"column:suite_updated_at"`
		TestCount       int64  `gorm:"column:test_count"`
		TestUpdatedAt   string `gorm:"column:test_updated_at"`
		AttemptCount    int64  `gorm:"column:attempt_count"`
		AttemptUpdated  string `gorm:"column:attempt_updated_at"`
	}
	if err := r.db.WithContext(ctx).Raw(`
		SELECT
			(SELECT COUNT(*) FROM runs WHERE id = ?) AS run_count,
			COALESCE((SELECT CAST(updated_at AS TEXT) FROM runs WHERE id = ?), '') AS run_updated_at,
			(SELECT COUNT(*) FROM run_executions WHERE run_id = ?) AS execution_count,
			COALESCE((SELECT CAST(MAX(updated_at) AS TEXT) FROM run_executions WHERE run_id = ?), '') AS execution_updated_at,
			(SELECT COUNT(*) FROM suites WHERE run_id = ?) AS suite_count,
			COALESCE((SELECT CAST(MAX(updated_at) AS TEXT) FROM suites WHERE run_id = ?), '') AS suite_updated_at,
			(SELECT COUNT(*) FROM tests WHERE run_id = ?) AS test_count,
			COALESCE((SELECT CAST(MAX(updated_at) AS TEXT) FROM tests WHERE run_id = ?), '') AS test_updated_at,
			(SELECT COUNT(*) FROM test_attempts WHERE run_id = ?) AS attempt_count,
			COALESCE((SELECT CAST(MAX(updated_at) AS TEXT) FROM test_attempts WHERE run_id = ?), '') AS attempt_updated_at
	`, runID, runID, runID, runID, runID, runID, runID, runID, runID, runID).Scan(&version).Error; err != nil {
		return "", false, fmt.Errorf("load run detail version: %w", err)
	}
	if version.RunCount == 0 {
		return "", false, nil
	}

	var markers []struct {
		Key   string `gorm:"column:key"`
		Value string `gorm:"column:value"`
	}
	if err := r.db.WithContext(ctx).Model(&m.RunMarker{}).
		Select("key", "value").
		Where("run_id = ?", runID).
		Order("key asc, value asc").
		Scan(&markers).Error; err != nil {
		return "", false, fmt.Errorf("load run marker version: %w", err)
	}

	var markerVersion strings.Builder
	for _, marker := range markers {
		fmt.Fprintf(&markerVersion, "%d:%s:%d:%s;", len(marker.Key), marker.Key, len(marker.Value), marker.Value)
	}
	versionData := fmt.Sprintf(
		"%d:%s:%d:%s:%d:%s:%d:%s:%d:%s",
		version.RunCount, version.RunUpdatedAt,
		version.ExecutionCount, version.ExecutionUpdate,
		version.SuiteCount, version.SuiteUpdatedAt,
		version.TestCount, version.TestUpdatedAt,
		version.AttemptCount, version.AttemptUpdated,
	)
	sum := sha256.Sum256([]byte(versionData + ":" + markerVersion.String()))
	return `"` + hex.EncodeToString(sum[:]) + `"`, true, nil
}

func (r *PostgresRepository) GetTest(ctx context.Context, runID, testID string) (*m.Test, error) {
	if err := repository.ValidateRunID(runID); err != nil {
		return nil, err
	}
	if testID == "" {
		return nil, fmt.Errorf("test id is required")
	}
	if err := r.ensureDB(); err != nil {
		return nil, err
	}

	var test m.Test
	if err := r.db.WithContext(ctx).
		Where("run_id = ? AND id = ?", runID, testID).
		First(&test).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, fmt.Errorf("load test: %w", err)
	}

	var attempts []m.TestAttempt
	if err := r.db.WithContext(ctx).
		Where("run_id = ? AND test_id = ?", runID, testID).
		Order("attempt_index asc, execution_id asc").
		Find(&attempts).Error; err != nil {
		return nil, fmt.Errorf("load test attempts: %w", err)
	}

	test.Attempts = attempts
	hydrateTestFromAttempts(&test)
	return &test, nil
}

func (r *PostgresRepository) GetRuns(ctx context.Context, filter ListRunsFilter, limit, offset int64, includeSteps bool) ([]*m.TestRun, int64, error) {
	runs, total, err := r.ListRuns(ctx, filter, limit, offset)
	if err != nil {
		return nil, 0, err
	}
	if len(runs) == 0 {
		return []*m.TestRun{}, total, nil
	}

	runIDs := make([]string, 0, len(runs))
	for _, run := range runs {
		runIDs = append(runIDs, run.ID)
	}

	docs, err := r.buildRuns(ctx, runIDs, includeSteps, false)
	if err != nil {
		return nil, 0, err
	}

	ordered := make([]*m.TestRun, 0, len(runIDs))
	byID := make(map[string]*m.TestRun, len(docs))
	for _, doc := range docs {
		byID[doc.ID] = doc
	}
	for _, runID := range runIDs {
		if doc, ok := byID[runID]; ok {
			ordered = append(ordered, doc)
		}
	}

	return ordered, total, nil
}

func (r *PostgresRepository) GetUniqueMarkers(ctx context.Context) ([]*MarkerInfo, error) {
	if err := r.ensureDB(); err != nil {
		return nil, err
	}

	markers := make([]*MarkerInfo, 0)
	if err := r.db.WithContext(ctx).Model(&m.RunMarker{}).
		Select("key, value, COUNT(DISTINCT run_id) AS count").
		Group("key, value").Order("count DESC, key, value").Scan(&markers).Error; err != nil {
		return nil, fmt.Errorf("list markers: %w", err)
	}

	return markers, nil
}

func (r *PostgresRepository) applyRunListFilter(ctx context.Context, query *gorm.DB, filter ListRunsFilter) (*gorm.DB, error) {
	if filter.RunID != "" {
		query = query.Where("id = ?", filter.RunID)
	}
	if filter.Status != "" {
		query = query.Where("status = ?", filter.Status)
	}
	if filter.ProjectName != "" {
		query = query.Where("project_name = ?", filter.ProjectName)
	}
	if filter.MarkerKey == "" && filter.MarkerValue != nil {
		return nil, fmt.Errorf("marker key is required with marker value")
	}
	if filter.MarkerKey != "" {
		membership := markerPredicate(r.db.WithContext(ctx).Model(&m.RunMarker{}).Select("run_id"), filter.MarkerKey, filter.MarkerValue)
		query = query.Where("runs.id IN (?)", membership)
	}
	return query, nil
}

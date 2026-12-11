package postgres

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"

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

func (r *PostgresRepository) GetRunDetailVersion(ctx context.Context, runID string) (version string, exists bool, retErr error) {
	if err := repository.ValidateRunID(runID); err != nil {
		return "", false, err
	}
	if err := r.ensureDB(); err != nil {
		return "", false, err
	}

	rowVersion := "CAST(updated_at AS TEXT)"
	if r.db.Dialector.Name() == "postgres" {
		rowVersion = "xmin::text"
	}
	query := fmt.Sprintf(`
		SELECT entity, row_id, row_version, marker_key, marker_value
		FROM (
			SELECT 'runs' AS entity, CAST(id AS TEXT) AS row_id, %s AS row_version, '' AS marker_key, '' AS marker_value
			FROM runs WHERE id = ?
			UNION ALL
			SELECT 'run_executions', CAST(id AS TEXT), %s, '', ''
			FROM run_executions WHERE run_id = ?
			UNION ALL
			SELECT 'suites', CAST(id AS TEXT), %s, '', ''
			FROM suites WHERE run_id = ?
			UNION ALL
			SELECT 'tests', CAST(id AS TEXT), %s, '', ''
			FROM tests WHERE run_id = ?
			UNION ALL
			SELECT 'test_attempts', CAST(id AS TEXT), %s, '', ''
			FROM test_attempts WHERE run_id = ?
			UNION ALL
			SELECT 'run_markers', CAST(id AS TEXT), '', key, value
			FROM run_markers WHERE run_id = ?
		) AS versions
		ORDER BY entity, row_id, marker_key, marker_value
	`, rowVersion, rowVersion, rowVersion, rowVersion, rowVersion)
	rows, err := r.db.WithContext(ctx).Raw(query, runID, runID, runID, runID, runID, runID).Rows()
	if err != nil {
		return "", false, fmt.Errorf("load run detail version: %w", err)
	}
	defer func() {
		if err := rows.Close(); err != nil {
			retErr = errors.Join(retErr, fmt.Errorf("close run detail rows: %w", err))
		}
	}()

	versionHash := sha256.New()
	hasRun := false
	for rows.Next() {
		var entity, rowID, rowVersionValue, markerKey, markerValue string
		if err := rows.Scan(&entity, &rowID, &rowVersionValue, &markerKey, &markerValue); err != nil {
			return "", false, fmt.Errorf("scan run detail version: %w", err)
		}
		if entity == "runs" {
			hasRun = true
		}
		for _, part := range []string{entity, rowID, rowVersionValue, markerKey, markerValue} {
			if _, err := fmt.Fprintf(versionHash, "%d:%s", len(part), part); err != nil {
				return "", false, fmt.Errorf("hash run detail version: %w", err)
			}
		}
	}
	if err := rows.Err(); err != nil {
		return "", false, fmt.Errorf("iterate run detail versions: %w", err)
	}
	if !hasRun {
		return "", false, nil
	}

	return `"` + hex.EncodeToString(versionHash.Sum(nil)) + `"`, true, nil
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
		Omit("Attachments").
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

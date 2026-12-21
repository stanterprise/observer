package postgres

import (
	"context"
	"fmt"

	m "github.com/stanterprise/observer/internal/models"
	"gorm.io/gorm/clause"
)

func (r *PostgresRepository) GetAllRunStats(ctx context.Context, limit int64, offset int64) ([]m.RunStat, error) {
	return r.GetFilteredRunStats(ctx, ListRunsFilter{}, limit, offset)
}

func (r *PostgresRepository) GetFilteredRunStats(ctx context.Context, filter ListRunsFilter, limit int64, offset int64) ([]m.RunStat, error) {
	if err := r.ensureDB(); err != nil {
		return nil, err
	}

	var stats []m.RunStat
	query := r.db.WithContext(ctx)
	if filter.MarkerKey != "" {
		membership := markerPredicate(r.db.WithContext(ctx).Model(&m.RunMarker{}).Select("run_id"), filter.MarkerKey, filter.MarkerValue)
		query = query.Where("run_stats.run_id IN (?)", membership)
	}
	if filter.Status != "" {
		query = query.Where("run_stats.run_id IN (?)", r.db.WithContext(ctx).Model(&m.TestRun{}).Select("id").Where("status = ?", filter.Status))
	}
	if filter.ExcludeStatus != "" {
		query = query.Where("run_stats.run_id IN (?)", r.db.WithContext(ctx).Model(&m.TestRun{}).Select("id").Where("status IS NULL OR status <> ?", filter.ExcludeStatus))
	}
	if filter.UpdatedSince != nil {
		query = query.Where("run_stats.updated_at >= ?", *filter.UpdatedSince)
	}
	if err := query.
		Order(clause.OrderBy{Columns: []clause.OrderByColumn{
			{
				Column: clause.Column{Name: "created_at"},
				Desc:   true,
			},
		}}).
		Limit(int(limit)).
		Offset(int(offset)).
		Find(&stats).Error; err != nil {
		return nil, fmt.Errorf("load all run stats: %w", err)
	}

	return stats, nil
}

func (r *PostgresRepository) GetRunStatsByMarker(ctx context.Context, key string, value *string) ([]m.RunStat, error) {
	if err := r.ensureDB(); err != nil {
		return nil, err
	}

	stats := []m.RunStat{}
	membership := markerPredicate(r.db.WithContext(ctx).Model(&m.RunMarker{}).Select("run_id"), key, value)
	if err := r.db.
		WithContext(ctx).
		Where("run_stats.run_id IN (?)", membership).
		Order(clause.OrderBy{Columns: []clause.OrderByColumn{
			{
				Column: clause.Column{Name: "created_at"},
				Desc:   true,
			},
		}}).
		Find(&stats).Error; err != nil {
		return nil, fmt.Errorf("load run stats by marker: %w", err)
	}

	return stats, nil
}

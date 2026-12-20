package postgres

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	m "github.com/stanterprise/observer/internal/models"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// ErrSavedFilterNotFound is returned when a saved filter ID does not exist.
var ErrSavedFilterNotFound = errors.New("saved filter not found")

// SavedFilterInput holds the user-editable fields of a saved filter.
type SavedFilterInput struct {
	Name  *string
	Scope string
	OQL   string
}

// normalizeSavedFilter reports timestamps in UTC regardless of the session time zone.
func normalizeSavedFilter(filter *m.SavedFilter) {
	filter.CreatedAt = filter.CreatedAt.UTC()
	filter.UpdatedAt = filter.UpdatedAt.UTC()
}

func (r *PostgresRepository) ListSavedFilters(ctx context.Context) ([]m.SavedFilter, error) {
	filters := []m.SavedFilter{}
	if err := r.db.WithContext(ctx).Order("created_at DESC").Order("id ASC").Find(&filters).Error; err != nil {
		return nil, err
	}
	for i := range filters {
		normalizeSavedFilter(&filters[i])
	}
	return filters, nil
}

func (r *PostgresRepository) GetSavedFilter(ctx context.Context, id string) (*m.SavedFilter, error) {
	var filter m.SavedFilter
	err := r.db.WithContext(ctx).Where("id = ?", id).Take(&filter).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, ErrSavedFilterNotFound
	}
	if err != nil {
		return nil, err
	}
	normalizeSavedFilter(&filter)
	return &filter, nil
}

func (r *PostgresRepository) CreateSavedFilter(ctx context.Context, input SavedFilterInput) (*m.SavedFilter, error) {
	now := time.Now().UTC()
	filter := m.SavedFilter{
		ID:        uuid.NewString(),
		Name:      input.Name,
		Scope:     input.Scope,
		OQL:       input.OQL,
		CreatedAt: now,
		UpdatedAt: now,
	}
	if err := r.db.WithContext(ctx).Create(&filter).Error; err != nil {
		return nil, err
	}
	return &filter, nil
}

func (r *PostgresRepository) UpdateSavedFilter(ctx context.Context, id string, input SavedFilterInput) (*m.SavedFilter, error) {
	return r.UpdateSavedFilterGuarded(ctx, id, input, nil)
}

// UpdateSavedFilterGuarded updates a filter after locking it against concurrent Metric binding.
// When Metrics reference the filter, guard can reject the new definition (for example an
// unsupported scope or LIMIT) with an error naming the dependents.
func (r *PostgresRepository) UpdateSavedFilterGuarded(ctx context.Context, id string, input SavedFilterInput, guard func(dependents []MetricDependency, total int) error) (*m.SavedFilter, error) {
	var filter *m.SavedFilter
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var ids []string
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Model(&m.SavedFilter{}).Where("id = ?", id).Pluck("id", &ids).Error; err != nil {
			return err
		}
		if len(ids) == 0 {
			return ErrSavedFilterNotFound
		}
		if guard != nil {
			dependents, total, err := filterDependents(tx, id)
			if err != nil {
				return err
			}
			if len(dependents) > 0 {
				if err := guard(dependents, total); err != nil {
					return err
				}
			}
		}
		result := tx.Model(&m.SavedFilter{}).Where("id = ?", id).Updates(map[string]any{
			"name":       input.Name,
			"scope":      input.Scope,
			"oql":        input.OQL,
			"updated_at": time.Now().UTC(),
		})
		if result.Error != nil {
			return result.Error
		}
		var updated m.SavedFilter
		if err := tx.Where("id = ?", id).Take(&updated).Error; err != nil {
			return err
		}
		normalizeSavedFilter(&updated)
		filter = &updated
		return nil
	})
	if err != nil {
		return nil, err
	}
	return filter, nil
}

// DeleteSavedFilter deletes an unreferenced filter. A filter referenced by Metrics is kept and a
// *FilterInUseError lists the dependents.
func (r *PostgresRepository) DeleteSavedFilter(ctx context.Context, id string) error {
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var ids []string
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Model(&m.SavedFilter{}).Where("id = ?", id).Pluck("id", &ids).Error; err != nil {
			return err
		}
		if len(ids) == 0 {
			return ErrSavedFilterNotFound
		}
		dependents, total, err := filterDependents(tx, id)
		if err != nil {
			return err
		}
		if len(dependents) > 0 {
			return &FilterInUseError{Dependents: dependents, Total: total}
		}
		return tx.Where("id = ?", id).Delete(&m.SavedFilter{}).Error
	})
}

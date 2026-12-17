package postgres

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	m "github.com/stanterprise/observer/internal/models"
	"gorm.io/gorm"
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
	var filter *m.SavedFilter
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		result := tx.Model(&m.SavedFilter{}).Where("id = ?", id).Updates(map[string]any{
			"name":       input.Name,
			"scope":      input.Scope,
			"oql":        input.OQL,
			"updated_at": time.Now().UTC(),
		})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected == 0 {
			return ErrSavedFilterNotFound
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

func (r *PostgresRepository) DeleteSavedFilter(ctx context.Context, id string) error {
	result := r.db.WithContext(ctx).Where("id = ?", id).Delete(&m.SavedFilter{})
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return ErrSavedFilterNotFound
	}
	return nil
}

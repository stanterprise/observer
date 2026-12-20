package postgres

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	m "github.com/stanterprise/observer/internal/models"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// MaxThresholdVersions bounds both retained policy history and the evaluation snapshot.
const MaxThresholdVersions = 1000

var (
	ErrMetricNotFound             = errors.New("metric not found")
	ErrThresholdSequenceConflict  = errors.New("threshold policy changed concurrently; reload and retry")
	ErrThresholdEffectiveConflict = errors.New("threshold effective time must be after the latest version")
	ErrThresholdVersionNotFound   = errors.New("threshold version not found")
	ErrThresholdVersionLimit      = fmt.Errorf("a metric can have at most %d threshold versions; delete a version before adding another", MaxThresholdVersions)
)

// FilterInUseError reports the Metrics that depend on a saved Filter.
type FilterInUseError struct {
	Dependents []MetricDependency
	Total      int
}

func (e *FilterInUseError) Error() string {
	return fmt.Sprintf("filter is used by %d metrics; reassign or delete them first", e.Total)
}

// MetricDependency identifies a Metric (and its Project) that references a Filter.
type MetricDependency struct {
	MetricID    string `json:"metricId"`
	MetricName  string `json:"metricName"`
	ProjectID   string `json:"projectId"`
	ProjectName string `json:"projectName"`
}

// FilterValidator checks that a saved Filter is usable by a Metric of metricType.
type FilterValidator func(filter m.SavedFilter, metricType string) error

// MetricInput holds the fields of a new Metric.
type MetricInput struct {
	ProjectID   string
	FilterID    string
	Type        string
	Name        string
	Description *string
	SortOrder   *int
}

// MetricPatch holds optional Metric changes. The Metric Type is immutable.
type MetricPatch struct {
	ProjectID      *string
	FilterID       *string
	Name           *string
	Description    *string
	SetDescription bool
	SortOrder      *int
}

// MetricSummary is a Metric with the names of its Filter and Project.
type MetricSummary struct {
	m.Metric
	FilterName  *string `json:"filterName"`
	FilterOQL   string  `json:"filterOql"`
	ProjectName string  `json:"projectName"`
}

// MetricEvaluationSnapshot is a consistent view of everything needed to evaluate a Metric.
type MetricEvaluationSnapshot struct {
	Metric     m.Metric
	Filter     m.SavedFilter
	Thresholds []m.MetricThresholdVersion
}

func normalizeMetric(metric *m.Metric) {
	metric.CreatedAt = metric.CreatedAt.UTC()
	metric.UpdatedAt = metric.UpdatedAt.UTC()
}

func listMetricSummaries(tx *gorm.DB, where string, args ...any) ([]MetricSummary, error) {
	rows := []MetricSummary{}
	err := tx.Table("metrics").
		Select("metrics.*, saved_filters.name AS filter_name, saved_filters.oql AS filter_oql, projects.name AS project_name").
		Joins("JOIN saved_filters ON saved_filters.id = metrics.filter_id").
		Joins("JOIN projects ON projects.id = metrics.project_id").
		Where(where, args...).
		Order("metrics.sort_order ASC").Order("metrics.name ASC").Order("metrics.id ASC").
		Scan(&rows).Error
	if err != nil {
		return nil, err
	}
	for i := range rows {
		normalizeMetric(&rows[i].Metric)
	}
	return rows, nil
}

func (r *PostgresRepository) ListProjectMetrics(ctx context.Context, projectID string) ([]MetricSummary, error) {
	var rows []MetricSummary
	err := r.readTransaction(ctx, func(tx *gorm.DB) error {
		var count int64
		if err := tx.Model(&m.Project{}).Where("id = ?", projectID).Count(&count).Error; err != nil {
			return err
		}
		if count == 0 {
			return ErrProjectNotFound
		}
		var err error
		rows, err = listMetricSummaries(tx, "metrics.project_id = ?", projectID)
		return err
	})
	return rows, err
}

func (r *PostgresRepository) GetMetric(ctx context.Context, id string) (*MetricSummary, error) {
	rows, err := listMetricSummaries(r.db.WithContext(ctx), "metrics.id = ?", id)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, ErrMetricNotFound
	}
	return &rows[0], nil
}

// lockFilterForMetric share-locks a Filter so it cannot be deleted or edited concurrently with the
// Metric binding, then validates it for metricType.
func lockFilterForMetric(tx *gorm.DB, filterID, metricType string, validate FilterValidator) error {
	var filter m.SavedFilter
	if err := tx.Clauses(clause.Locking{Strength: "SHARE"}).Where("id = ?", filterID).Take(&filter).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return ErrSavedFilterNotFound
		}
		return err
	}
	if validate != nil {
		return validate(filter, metricType)
	}
	return nil
}

func lockProjectForContent(tx *gorm.DB, projectID string) error {
	var ids []string
	if err := tx.Clauses(clause.Locking{Strength: "KEY SHARE"}).Model(&m.Project{}).Where("id = ?", projectID).Pluck("id", &ids).Error; err != nil {
		return err
	}
	if len(ids) == 0 {
		return ErrProjectNotFound
	}
	return nil
}

func (r *PostgresRepository) CreateMetric(ctx context.Context, input MetricInput, validate FilterValidator) (*MetricSummary, error) {
	now := time.Now().UTC().Truncate(time.Microsecond)
	metric := m.Metric{
		ID: uuid.NewString(), ProjectID: input.ProjectID, FilterID: input.FilterID, Type: input.Type,
		Name: input.Name, Description: input.Description, CalculationRevision: 1, CreatedAt: now, UpdatedAt: now,
	}
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := lockProjectForContent(tx, input.ProjectID); err != nil {
			return err
		}
		if err := lockFilterForMetric(tx, input.FilterID, input.Type, validate); err != nil {
			return err
		}
		if input.SortOrder != nil {
			metric.SortOrder = *input.SortOrder
		} else {
			var maxOrder *int
			if err := tx.Model(&m.Metric{}).Where("project_id = ?", input.ProjectID).Select("MAX(sort_order)").Scan(&maxOrder).Error; err != nil {
				return err
			}
			if maxOrder != nil {
				metric.SortOrder = *maxOrder + 10
			}
		}
		return tx.Create(&metric).Error
	})
	if err != nil {
		return nil, err
	}
	return r.GetMetric(ctx, metric.ID)
}

func (r *PostgresRepository) UpdateMetric(ctx context.Context, id string, patch MetricPatch, validate FilterValidator) (*MetricSummary, error) {
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var current m.Metric
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("id = ?", id).Take(&current).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrMetricNotFound
			}
			return err
		}
		updates := map[string]any{"updated_at": time.Now().UTC().Truncate(time.Microsecond)}
		if patch.ProjectID != nil && *patch.ProjectID != current.ProjectID {
			if err := lockProjectForContent(tx, *patch.ProjectID); err != nil {
				return err
			}
			updates["project_id"] = *patch.ProjectID
		}
		if patch.FilterID != nil && *patch.FilterID != current.FilterID {
			if err := lockFilterForMetric(tx, *patch.FilterID, current.Type, validate); err != nil {
				return err
			}
			updates["filter_id"] = *patch.FilterID
			// A new population invalidates every cached result of the previous revision.
			updates["calculation_revision"] = current.CalculationRevision + 1
		}
		if patch.Name != nil {
			updates["name"] = *patch.Name
		}
		if patch.SetDescription {
			updates["description"] = patch.Description
		}
		if patch.SortOrder != nil {
			updates["sort_order"] = *patch.SortOrder
		}
		return tx.Model(&m.Metric{}).Where("id = ?", id).Updates(updates).Error
	})
	if err != nil {
		return nil, err
	}
	return r.GetMetric(ctx, id)
}

// DeleteMetric removes a Metric, its threshold history and cached results. Its Filter and test
// data are unaffected.
func (r *PostgresRepository) DeleteMetric(ctx context.Context, id string) error {
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Where("metric_id = ?", id).Delete(&m.MetricResult{}).Error; err != nil {
			return err
		}
		if err := tx.Where("metric_id = ?", id).Delete(&m.MetricThresholdVersion{}).Error; err != nil {
			return err
		}
		result := tx.Where("id = ?", id).Delete(&m.Metric{})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected == 0 {
			return ErrMetricNotFound
		}
		return nil
	})
}

func filterDependents(tx *gorm.DB, filterID string) ([]MetricDependency, int, error) {
	var rows []struct {
		MetricDependency `gorm:"embedded"`
		Total            int
	}
	err := tx.Table("metrics").
		Select("metrics.id AS metric_id, metrics.name AS metric_name, projects.id AS project_id, projects.name AS project_name, COUNT(*) OVER () AS total").
		Joins("JOIN projects ON projects.id = metrics.project_id").
		Where("metrics.filter_id = ?", filterID).
		Order("projects.name, metrics.name, metrics.id").Limit(100).
		Scan(&rows).Error
	if err != nil || len(rows) == 0 {
		return nil, 0, err
	}
	dependents := make([]MetricDependency, len(rows))
	for i, row := range rows {
		dependents[i] = row.MetricDependency
	}
	return dependents, rows[0].Total, nil
}

// ListThresholdVersions returns a Metric's threshold history ordered by sequence.
func (r *PostgresRepository) ListThresholdVersions(ctx context.Context, metricID string) ([]m.MetricThresholdVersion, error) {
	var versions []m.MetricThresholdVersion
	err := r.readTransaction(ctx, func(tx *gorm.DB) error {
		var count int64
		if err := tx.Model(&m.Metric{}).Where("id = ?", metricID).Count(&count).Error; err != nil {
			return err
		}
		if count == 0 {
			return ErrMetricNotFound
		}
		var err error
		versions, err = thresholdVersions(tx, metricID)
		return err
	})
	return versions, err
}

func thresholdVersions(tx *gorm.DB, metricID string) ([]m.MetricThresholdVersion, error) {
	versions := []m.MetricThresholdVersion{}
	if err := tx.Where("metric_id = ?", metricID).Order("sequence ASC").Find(&versions).Error; err != nil {
		return nil, err
	}
	for i := range versions {
		versions[i].EffectiveFrom = versions[i].EffectiveFrom.UTC()
		versions[i].CreatedAt = versions[i].CreatedAt.UTC()
	}
	return versions, nil
}

// ThresholdVersionInput is a validated policy to append.
type ThresholdVersionInput struct {
	Disabled         bool
	Direction        *string
	A, B, C          *float64
	ExpectedSequence *int
	// EffectiveFrom overrides the default effective time (now).
	EffectiveFrom *time.Time
}

// ThresholdEffectiveError rejects an effective time at or before the latest version's.
type ThresholdEffectiveError struct {
	Latest time.Time
}

func (e *ThresholdEffectiveError) Error() string {
	return fmt.Sprintf("threshold effective time must be after the latest version (%s)", e.Latest.UTC().Format(time.RFC3339Nano))
}

func (e *ThresholdEffectiveError) Unwrap() error { return ErrThresholdEffectiveConflict }

// thresholdNow reads the database clock so every API replica orders threshold versions against
// the same time; other dialects (unit tests) fall back to the local clock.
func thresholdNow(tx *gorm.DB) (time.Time, error) {
	if tx.Name() != "postgres" {
		return time.Now().UTC().Truncate(time.Microsecond), nil
	}
	var now time.Time
	if err := tx.Raw("SELECT clock_timestamp()").Scan(&now).Error; err != nil {
		return time.Time{}, err
	}
	return now.UTC().Truncate(time.Microsecond), nil
}

// AppendThresholdVersion appends an immutable policy effective from input.EffectiveFrom, or the
// database's current time when unset. Effective times are strictly monotonic per Metric: an
// explicit time must follow the latest version, and an undated append is rejected while the latest
// version is still in the future (scheduled). Only an exact tie with the latest version, from two
// appends within the same microsecond, moves an undated append one microsecond later.
// validate receives the locked Metric so it can check the policy against the Metric Type.
func (r *PostgresRepository) AppendThresholdVersion(ctx context.Context, metricID string, input ThresholdVersionInput, validate func(m.Metric) error) (*m.MetricThresholdVersion, error) {
	var version m.MetricThresholdVersion
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var metric m.Metric
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("id = ?", metricID).Take(&metric).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrMetricNotFound
			}
			return err
		}
		if validate != nil {
			if err := validate(metric); err != nil {
				return err
			}
		}
		var last m.MetricThresholdVersion
		hasLast := true
		if err := tx.Where("metric_id = ?", metricID).Order("sequence DESC").Take(&last).Error; err != nil {
			if !errors.Is(err, gorm.ErrRecordNotFound) {
				return err
			}
			hasLast = false
		}
		if input.ExpectedSequence != nil && *input.ExpectedSequence != last.Sequence {
			return ErrThresholdSequenceConflict
		}
		if last.Sequence >= MaxThresholdVersions {
			var count int64
			if err := tx.Model(&m.MetricThresholdVersion{}).Where("metric_id = ?", metricID).Count(&count).Error; err != nil {
				return err
			}
			if count >= MaxThresholdVersions {
				return ErrThresholdVersionLimit
			}
		}
		now, err := thresholdNow(tx)
		if err != nil {
			return err
		}
		effective := now
		switch {
		case input.EffectiveFrom != nil:
			effective = input.EffectiveFrom.UTC().Truncate(time.Microsecond)
			if hasLast && !effective.After(last.EffectiveFrom) {
				return &ThresholdEffectiveError{Latest: last.EffectiveFrom}
			}
		case hasLast && last.EffectiveFrom.After(now):
			return &ThresholdEffectiveError{Latest: last.EffectiveFrom}
		case hasLast && last.EffectiveFrom.Equal(now):
			effective = now.Add(time.Microsecond)
		}
		version = m.MetricThresholdVersion{
			ID: uuid.NewString(), MetricID: metricID, Sequence: last.Sequence + 1, EffectiveFrom: effective,
			Disabled: input.Disabled, Direction: input.Direction, CutoffA: input.A, CutoffB: input.B, CutoffC: input.C, CreatedAt: now,
		}
		return tx.Create(&version).Error
	})
	if err != nil {
		return nil, err
	}
	return &version, nil
}

// DeleteThresholdVersion removes one policy version. The preceding version then applies until the
// next one; deleting the first leaves earlier periods unrated. Cached results hold raw values only,
// so no cache invalidation is needed.
func (r *PostgresRepository) DeleteThresholdVersion(ctx context.Context, metricID, versionID string) error {
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var metric m.Metric
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("id = ?", metricID).Take(&metric).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrMetricNotFound
			}
			return err
		}
		result := tx.Where("metric_id = ? AND id = ?", metricID, versionID).Delete(&m.MetricThresholdVersion{})
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected == 0 {
			return ErrThresholdVersionNotFound
		}
		return nil
	})
}

// MetricEvaluationSnapshot reads a Metric, its Filter and threshold history from one snapshot.
func (r *PostgresRepository) MetricEvaluationSnapshot(ctx context.Context, metricID string) (*MetricEvaluationSnapshot, error) {
	var snapshot MetricEvaluationSnapshot
	err := r.readTransaction(ctx, func(tx *gorm.DB) error {
		if err := tx.Where("id = ?", metricID).Take(&snapshot.Metric).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrMetricNotFound
			}
			return err
		}
		if err := tx.Where("id = ?", snapshot.Metric.FilterID).Take(&snapshot.Filter).Error; err != nil {
			return fmt.Errorf("load metric filter: %w", err)
		}
		var err error
		snapshot.Thresholds, err = thresholdVersions(tx, metricID)
		return err
	})
	if err != nil {
		return nil, err
	}
	return &snapshot, nil
}

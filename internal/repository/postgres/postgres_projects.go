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

// MaxProjectDepth bounds the nesting depth (a root project has depth 1).
const MaxProjectDepth = 32

// MaxListedProjects bounds the flat project list response.
const MaxListedProjects = 2000

// projectHierarchyLockKey serializes hierarchy mutations so concurrent reciprocal moves cannot
// commit a cycle. Hierarchy edits are rare; Metric reads and evaluation never take it.
const projectHierarchyLockKey int64 = 0x6f62735f70726a // "obs_prj"

var (
	ErrProjectNotFound       = errors.New("project not found")
	ErrParentProjectNotFound = errors.New("parent project not found")
	ErrProjectCycle          = errors.New("a project cannot be moved under itself or one of its descendants")
	ErrProjectDepth          = fmt.Errorf("projects can be nested at most %d levels deep", MaxProjectDepth)
)

// ProjectNotEmptyError reports why a project cannot be deleted.
type ProjectNotEmptyError struct {
	Children int64
	Metrics  int64
}

func (e *ProjectNotEmptyError) Error() string {
	return fmt.Sprintf("project still contains %d child projects and %d metrics; move or delete them first", e.Children, e.Metrics)
}

// ProjectInput holds the editable fields of a new project.
type ProjectInput struct {
	Name        string
	Description *string
	ParentID    *string
}

// ProjectPatch holds optional project changes. SetParent with a nil ParentID moves to the root.
type ProjectPatch struct {
	Name           *string
	Description    *string
	SetDescription bool
	ParentID       *string
	SetParent      bool
	// Favorite is a shared display preference; changing only it does not bump updated_at.
	Favorite *bool
}

// ProjectSummary is a project with its direct content counts.
type ProjectSummary struct {
	m.Project
	ChildCount  int64 `json:"childCount"`
	MetricCount int64 `json:"metricCount"`
}

// ProjectDetail is a project with its ancestry, direct children and metrics.
type ProjectDetail struct {
	ProjectSummary
	Ancestors []m.Project      `json:"ancestors"`
	Children  []ProjectSummary `json:"children"`
	Metrics   []MetricSummary  `json:"metrics"`
}

func normalizeProject(project *m.Project) {
	project.CreatedAt = project.CreatedAt.UTC()
	project.UpdatedAt = project.UpdatedAt.UTC()
}

func lockProjectHierarchy(tx *gorm.DB) error {
	if tx.Name() != "postgres" {
		return nil
	}
	return tx.Exec("SELECT pg_advisory_xact_lock(?)", projectHierarchyLockKey).Error
}

// projectDepth returns the depth of id (1 for a root), bounded to detect corrupt cycles.
func projectDepth(tx *gorm.DB, id string) (int, error) {
	var depth int
	err := tx.Raw(`
		WITH RECURSIVE chain(id, parent_id, depth) AS (
			SELECT id, parent_id, 1 FROM projects WHERE id = ?
			UNION ALL
			SELECT p.id, p.parent_id, chain.depth + 1
			FROM projects p JOIN chain ON p.id = chain.parent_id
			WHERE chain.depth <= ?
		)
		SELECT COALESCE(MAX(depth), 0) FROM chain`, id, MaxProjectDepth).Scan(&depth).Error
	return depth, err
}

// subtreeHeight returns the number of levels in the subtree rooted at id (1 for a leaf).
func subtreeHeight(tx *gorm.DB, id string) (int, error) {
	var height int
	err := tx.Raw(`
		WITH RECURSIVE tree(id, level) AS (
			SELECT id, 1 FROM projects WHERE id = ?
			UNION ALL
			SELECT p.id, tree.level + 1
			FROM projects p JOIN tree ON p.parent_id = tree.id
			WHERE tree.level <= ?
		)
		SELECT COALESCE(MAX(level), 0) FROM tree`, id, MaxProjectDepth).Scan(&height).Error
	return height, err
}

func projectSummaries(tx *gorm.DB, where string, args ...any) ([]ProjectSummary, error) {
	rows := []ProjectSummary{}
	query := tx.Table("projects").Select(`projects.*,
		(SELECT COUNT(*) FROM projects c WHERE c.parent_id = projects.id) AS child_count,
		(SELECT COUNT(*) FROM metrics mt WHERE mt.project_id = projects.id) AS metric_count`)
	if where != "" {
		query = query.Where(where, args...)
	}
	if err := query.Order("projects.name ASC").Order("projects.id ASC").Scan(&rows).Error; err != nil {
		return nil, err
	}
	for i := range rows {
		normalizeProject(&rows[i].Project)
	}
	return rows, nil
}

// ListProjects returns up to MaxListedProjects projects as a flat list ordered by name and ID.
func (r *PostgresRepository) ListProjects(ctx context.Context, favoritesOnly, withMetricsOnly bool) ([]ProjectSummary, bool, error) {
	rows := []ProjectSummary{}
	query := r.db.WithContext(ctx).Table("projects").Select(`projects.*,
		(SELECT COUNT(*) FROM projects c WHERE c.parent_id = projects.id) AS child_count,
		(SELECT COUNT(*) FROM metrics mt WHERE mt.project_id = projects.id) AS metric_count`)
	if favoritesOnly {
		query = query.Where("projects.favorite")
	}
	if withMetricsOnly {
		query = query.Where("EXISTS (SELECT 1 FROM metrics WHERE metrics.project_id = projects.id)")
	}
	err := query.Order("projects.name ASC").Order("projects.id ASC").Limit(MaxListedProjects + 1).Scan(&rows).Error
	if err != nil {
		return nil, false, err
	}
	truncated := len(rows) > MaxListedProjects
	if truncated {
		rows = rows[:MaxListedProjects]
	}
	for i := range rows {
		normalizeProject(&rows[i].Project)
	}
	return rows, truncated, nil
}

// GetProject returns a project with its ancestors (root first), children and metrics.
func (r *PostgresRepository) GetProject(ctx context.Context, id string) (*ProjectDetail, error) {
	var detail *ProjectDetail
	err := r.readTransaction(ctx, func(tx *gorm.DB) error {
		summaries, err := projectSummaries(tx, "projects.id = ?", id)
		if err != nil {
			return err
		}
		if len(summaries) == 0 {
			return ErrProjectNotFound
		}
		ancestors := []m.Project{}
		if err := tx.Raw(`
			WITH RECURSIVE chain(id, depth) AS (
				SELECT parent_id, 1 FROM projects WHERE id = ? AND parent_id IS NOT NULL
				UNION ALL
				SELECT p.parent_id, chain.depth + 1
				FROM projects p JOIN chain ON p.id = chain.id
				WHERE p.parent_id IS NOT NULL AND chain.depth < ?
			)
			SELECT projects.* FROM projects JOIN chain ON projects.id = chain.id ORDER BY chain.depth DESC`, id, MaxProjectDepth).
			Scan(&ancestors).Error; err != nil {
			return err
		}
		for i := range ancestors {
			normalizeProject(&ancestors[i])
		}
		children, err := projectSummaries(tx, "projects.parent_id = ?", id)
		if err != nil {
			return err
		}
		metrics, err := listMetricSummaries(tx, "metrics.project_id = ?", id)
		if err != nil {
			return err
		}
		detail = &ProjectDetail{ProjectSummary: summaries[0], Ancestors: ancestors, Children: children, Metrics: metrics}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return detail, nil
}

func validateParent(tx *gorm.DB, parentID string, height int) error {
	var count int64
	if err := tx.Model(&m.Project{}).Where("id = ?", parentID).Count(&count).Error; err != nil {
		return err
	}
	if count == 0 {
		return ErrParentProjectNotFound
	}
	depth, err := projectDepth(tx, parentID)
	if err != nil {
		return err
	}
	if depth+height > MaxProjectDepth {
		return ErrProjectDepth
	}
	return nil
}

func (r *PostgresRepository) CreateProject(ctx context.Context, input ProjectInput) (*m.Project, error) {
	now := time.Now().UTC().Truncate(time.Microsecond)
	project := m.Project{ID: uuid.NewString(), Name: input.Name, Description: input.Description, ParentID: input.ParentID, CreatedAt: now, UpdatedAt: now}
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if input.ParentID != nil {
			if err := lockProjectHierarchy(tx); err != nil {
				return err
			}
			if err := validateParent(tx, *input.ParentID, 1); err != nil {
				return err
			}
		}
		return tx.Create(&project).Error
	})
	if err != nil {
		return nil, err
	}
	return &project, nil
}

func (r *PostgresRepository) UpdateProject(ctx context.Context, id string, patch ProjectPatch) (*m.Project, error) {
	var updated m.Project
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if patch.SetParent {
			if err := lockProjectHierarchy(tx); err != nil {
				return err
			}
		}
		var current m.Project
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("id = ?", id).Take(&current).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrProjectNotFound
			}
			return err
		}
		updates := map[string]any{}
		if patch.Name != nil || patch.SetDescription || patch.SetParent {
			updates["updated_at"] = time.Now().UTC().Truncate(time.Microsecond)
		}
		if patch.Favorite != nil {
			updates["favorite"] = *patch.Favorite
		}
		if patch.Name != nil {
			updates["name"] = *patch.Name
		}
		if patch.SetDescription {
			updates["description"] = patch.Description
		}
		if patch.SetParent {
			if patch.ParentID != nil {
				if *patch.ParentID == id {
					return ErrProjectCycle
				}
				var ancestorHit int64
				if err := tx.Raw(`
					WITH RECURSIVE chain(id, parent_id, depth) AS (
						SELECT id, parent_id, 1 FROM projects WHERE id = ?
						UNION ALL
						SELECT p.id, p.parent_id, chain.depth + 1
						FROM projects p JOIN chain ON p.id = chain.parent_id
						WHERE chain.depth <= ?
					)
					SELECT COUNT(*) FROM chain WHERE id = ?`, *patch.ParentID, MaxProjectDepth, id).Scan(&ancestorHit).Error; err != nil {
					return err
				}
				if ancestorHit > 0 {
					return ErrProjectCycle
				}
				height, err := subtreeHeight(tx, id)
				if err != nil {
					return err
				}
				if err := validateParent(tx, *patch.ParentID, height); err != nil {
					return err
				}
			}
			updates["parent_id"] = patch.ParentID
		}
		if len(updates) > 0 {
			// UpdateColumns: updated_at is managed explicitly above, not by GORM.
			if err := tx.Model(&m.Project{}).Where("id = ?", id).UpdateColumns(updates).Error; err != nil {
				return err
			}
		}
		if err := tx.Where("id = ?", id).Take(&updated).Error; err != nil {
			return err
		}
		normalizeProject(&updated)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &updated, nil
}

// DeleteProject removes an empty project. Children and metrics must be moved or deleted first.
func (r *PostgresRepository) DeleteProject(ctx context.Context, id string) error {
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := lockProjectHierarchy(tx); err != nil {
			return err
		}
		var current m.Project
		if err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).Where("id = ?", id).Take(&current).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrProjectNotFound
			}
			return err
		}
		conflict := &ProjectNotEmptyError{}
		if err := tx.Model(&m.Project{}).Where("parent_id = ?", id).Count(&conflict.Children).Error; err != nil {
			return err
		}
		if err := tx.Model(&m.Metric{}).Where("project_id = ?", id).Count(&conflict.Metrics).Error; err != nil {
			return err
		}
		if conflict.Children > 0 || conflict.Metrics > 0 {
			return conflict
		}
		return tx.Where("id = ?", id).Delete(&m.Project{}).Error
	})
}

// readTransaction runs fn in a read-only snapshot on PostgreSQL so multi-statement reads are
// mutually consistent.
func (r *PostgresRepository) readTransaction(ctx context.Context, fn func(tx *gorm.DB) error) error {
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if tx.Name() == "postgres" {
			if err := tx.Exec("SET TRANSACTION ISOLATION LEVEL REPEATABLE READ, READ ONLY").Error; err != nil {
				return err
			}
		}
		return fn(tx)
	})
}

package postgres

import (
	"context"
	"fmt"
	"sort"

	"github.com/stanterprise/observer/internal/markers"
	m "github.com/stanterprise/observer/internal/models"
	"github.com/stanterprise/observer/internal/repository"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type MarkerMutationResult struct {
	Modified      int64        `json:"modified"`
	Runs          []RunMarkers `json:"runs"`
	MissingRunIDs []string     `json:"missingRunIds"`
}

type RunMarkers struct {
	RunID   string           `json:"runId"`
	Markers []markers.Marker `json:"markers"`
}

func markerPredicate(db *gorm.DB, key string, value *string) *gorm.DB {
	if db.Dialector.Name() == "postgres" {
		db = db.Where("md5(run_markers.key) = md5(?)", key)
		if value != nil {
			db = db.Where("md5(run_markers.value) = md5(?)", *value)
		}
	}
	db = db.Where("run_markers.key = ?", key)
	if value != nil {
		db = db.Where("run_markers.value = ?", *value)
	}
	return db
}

func insertRunMarker(tx *gorm.DB, runID string, marker markers.Marker) (int64, error) {
	var count int64
	query := tx.Model(&m.RunMarker{}).Where("run_id = ?", runID)
	if err := markerPredicate(query, marker.Key, &marker.Value).Count(&count).Error; err != nil {
		return 0, fmt.Errorf("check marker association: %w", err)
	}
	if count != 0 {
		return 0, nil
	}
	result := tx.Omit("Run").Create(&m.RunMarker{RunID: runID, Key: marker.Key, Value: marker.Value})
	if result.Error != nil {
		return 0, fmt.Errorf("create marker association: %w", result.Error)
	}
	return result.RowsAffected, nil
}

func loadRunMarkers(db *gorm.DB, runIDs []string) (map[string][]markers.Marker, error) {
	result := make(map[string][]markers.Marker, len(runIDs))
	for _, id := range runIDs {
		result[id] = []markers.Marker{}
	}
	if len(runIDs) == 0 {
		return result, nil
	}
	var rows []m.RunMarker
	if err := db.Where("run_id IN ?", runIDs).Order("key, value").Find(&rows).Error; err != nil {
		return nil, fmt.Errorf("load run markers: %w", err)
	}
	for _, row := range rows {
		result[row.RunID] = append(result[row.RunID], markers.Marker{Key: row.Key, Value: row.Value})
	}
	return result, nil
}

func (r *PostgresRepository) GetRunMarkersByIDs(ctx context.Context, runIDs []string) (map[string][]markers.Marker, error) {
	if err := r.ensureDB(); err != nil {
		return nil, err
	}
	return loadRunMarkers(r.db.WithContext(ctx), runIDs)
}

func (r *PostgresRepository) MutateRunsMarker(ctx context.Context, runIDs []string, marker markers.Marker, add bool) (*MarkerMutationResult, error) {
	if err := r.ensureDB(); err != nil {
		return nil, err
	}
	if len(runIDs) == 0 {
		return nil, fmt.Errorf("run IDs are required")
	}
	var err error
	if add {
		marker, err = markers.Normalize(marker)
		if err != nil {
			return nil, err
		}
	} else if _, err := markers.Normalize(marker); err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(runIDs))
	seen := make(map[string]bool)
	for _, id := range runIDs {
		if err := repository.ValidateRunID(id); err != nil {
			return nil, err
		}
		if !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	result := &MarkerMutationResult{Runs: []RunMarkers{}, MissingRunIDs: []string{}}
	err = r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var runs []m.TestRun
		// FOR NO KEY UPDATE still serialises concurrent marker mutations (and run start/end) of the same
		// runs, but does not block the KEY SHARE locks foreign keys take on a run while its tests are
		// being written; the run's key is never changed here.
		if err := tx.Clauses(clause.Locking{Strength: "NO KEY UPDATE"}).Where("id IN ?", ids).Order("id").Find(&runs).Error; err != nil {
			return fmt.Errorf("lock runs for marker mutation: %w", err)
		}
		existing := make(map[string]bool, len(runs))
		for _, run := range runs {
			existing[run.ID] = true
			var changed int64
			if add {
				changed, err = insertRunMarker(tx, run.ID, marker)
			} else {
				deleted := markerPredicate(tx.Where("run_id = ?", run.ID), marker.Key, &marker.Value).Delete(&m.RunMarker{})
				changed, err = deleted.RowsAffected, deleted.Error
			}
			if err != nil {
				return fmt.Errorf("mutate markers for run %s: %w", run.ID, err)
			}
			if changed > 0 {
				result.Modified++
			}
		}
		collections, err := loadRunMarkers(tx, ids)
		if err != nil {
			return err
		}
		for _, id := range ids {
			if !existing[id] {
				result.MissingRunIDs = append(result.MissingRunIDs, id)
			} else {
				result.Runs = append(result.Runs, RunMarkers{RunID: id, Markers: collections[id]})
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

func hydrateRunMarkers(db *gorm.DB, runs []*m.TestRun) error {
	ids := make([]string, 0, len(runs))
	for _, run := range runs {
		ids = append(ids, run.ID)
	}
	byID, err := loadRunMarkers(db, ids)
	if err != nil {
		return err
	}
	for _, run := range runs {
		run.Markers = byID[run.ID]
		run.Metadata = publicRunMetadata(run.Metadata)
	}
	return nil
}

func publicRunMetadata(metadata map[string]interface{}) map[string]interface{} {
	result := cloneMetadata(metadata)
	delete(result, "MARKER")
	delete(result, "marker")
	return result
}

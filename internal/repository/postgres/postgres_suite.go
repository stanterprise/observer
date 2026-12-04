package postgres

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	m "github.com/stanterprise/observer/internal/models"
	"github.com/stanterprise/observer/internal/repository"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// suiteUpsertParamCount is the number of positional parameters of suiteUpsertSQL.
const suiteUpsertParamCount = 22

// suiteUpsertSQL is the single statement behind UpsertSuite (suite.begin and suite.end): it creates
// the missing run and parent-suite placeholders and merges the suite row with the shared suite
// merge rules, in the lock order runs, then suites (the parent is created before the child). The
// data-modifying CTEs are chained with order gates (sqlOrderGate, see postgres_merge.go): every step
// reads the gate of the previous step (aliased p, like the parameter CTE) instead of p itself, so the
// run placeholder is always inserted before the parent placeholder, and both before the suite row,
// whatever filters the planner applies to p first.
var suiteUpsertSQL = buildSuiteUpsertSQL()

func buildSuiteUpsertSQL() string {
	var b strings.Builder
	b.WriteString(`WITH p AS (
  SELECT ?::text AS run_id, ?::text AS id, ?::text AS external_suite_id, ?::text AS parent_suite_id,
         ?::text AS name, ?::text AS description, ?::text AS status, ?::jsonb AS metadata, ?::bigint AS duration,
         ?::text AS location, ?::text AS type, ?::text AS test_suite_spec_id, ?::text AS initiated_by,
         ?::text AS project_name, ?::text AS author, ?::text AS owner,
         ?::jsonb AS test_case_ids, ?::jsonb AS sub_suite_ids, ?::jsonb AS tags,
         ?::timestamptz AS started_at, ?::timestamptz AS finished_at, ?::timestamptz AS now_at
), run_ph AS (
  INSERT INTO runs (id, status, created_at, updated_at)
  SELECT p.run_id, '` + runPlaceholderStatus + `', p.now_at, p.now_at FROM p
   WHERE NOT EXISTS (SELECT 1 FROM runs r WHERE r.id = p.run_id)
  ON CONFLICT (id) DO NOTHING
  RETURNING 1 AS ok
), ` + sqlOrderGate("g_run", "p", "run_ph") + `, parent_ph AS (
  INSERT INTO suites (id, run_id, external_suite_id, status, created_at, updated_at)
  SELECT p.parent_suite_id, p.run_id, p.parent_suite_id, '` + suitePlaceholderStatus + `', p.now_at, p.now_at
    FROM g_run p
   WHERE p.parent_suite_id IS NOT NULL AND p.parent_suite_id <> p.id
     AND NOT EXISTS (SELECT 1 FROM suites s WHERE s.id = p.parent_suite_id AND s.run_id = p.run_id)
  ON CONFLICT (id, run_id) DO NOTHING
  RETURNING 1 AS ok
), ` + sqlOrderGate("g_parent", "g_run", "parent_ph") + `
INSERT INTO suites AS s (` + suiteInsertColumns + `)
SELECT p.id, p.run_id, p.external_suite_id, p.parent_suite_id, p.name, p.description, p.status, p.metadata, p.duration,
       p.location, p.type, p.test_suite_spec_id, p.initiated_by, p.project_name, p.author, p.owner,
       p.test_case_ids, p.sub_suite_ids, p.tags, p.started_at, p.finished_at, p.now_at, p.now_at
  FROM g_parent p
ON CONFLICT (id, run_id) DO UPDATE SET
    `)
	b.WriteString(suiteMergeAssignments("s"))
	return b.String()
}

// suiteUpsertArgs lists the statement parameters in the order of the "p" CTE of suiteUpsertSQL.
func suiteUpsertArgs(suite *m.Suite, now time.Time) ([]interface{}, error) {
	metadata, err := jsonParam(suite.Metadata)
	if err != nil {
		return nil, fmt.Errorf("marshal suite metadata: %w", err)
	}
	testCaseIDs, err := jsonParam(suite.TestCaseIDs)
	if err != nil {
		return nil, fmt.Errorf("marshal suite test case ids: %w", err)
	}
	subSuiteIDs, err := jsonParam(suite.SubSuiteIDs)
	if err != nil {
		return nil, fmt.Errorf("marshal suite sub suite ids: %w", err)
	}
	tags, err := jsonParam(suite.Tags)
	if err != nil {
		return nil, fmt.Errorf("marshal suite tags: %w", err)
	}
	var parent interface{}
	if suite.ParentSuiteID != nil && *suite.ParentSuiteID != "" {
		parent = *suite.ParentSuiteID
	}

	return []interface{}{
		suite.RunID, suite.ID, suite.ExternalSuiteID, parent,
		suite.Name, suite.Description, suite.Status, metadata, int64Param(suite.Duration),
		suite.Location, suite.Type, suite.TestSuiteSpecID, suite.InitiatedBy,
		suite.ProjectName, suite.Author, suite.Owner,
		testCaseIDs, subSuiteIDs, tags,
		timeParam(suite.StartTime), timeParam(suite.EndTime), now,
	}, nil
}

// UpsertSuite creates or merges a suite row (suite.begin and suite.end) in ONE statement. Missing
// run and parent-suite rows are created as placeholders, so the event may arrive before them. The
// merge never downgrades a suite: the status moves forward only, start times take the earliest and
// end times the latest value, and empty values never erase stored ones (see postgres_merge.go).
func (r *PostgresRepository) UpsertSuite(ctx context.Context, suite *m.Suite) error {
	if suite == nil {
		return fmt.Errorf("suite is nil")
	}
	if err := repository.ValidateRunID(suite.RunID); err != nil {
		return err
	}
	if suite.ID == "" {
		return fmt.Errorf("suite id is required")
	}
	if err := r.ensureDB(); err != nil {
		return err
	}

	args, err := suiteUpsertArgs(suite, time.Now())
	if err != nil {
		return err
	}
	if err := r.db.WithContext(ctx).Exec(suiteUpsertSQL, args...).Error; err != nil {
		return fmt.Errorf("upsert suite %s: %w", suite.ID, err)
	}
	r.logger.Debug("suite upserted", "run_id", suite.RunID, "suite_id", suite.ID, "status", suite.Status)
	return nil
}

// upsertRunStartSuite merges one suite of a run.start payload. It is the transitional per-suite path
// of HandleRunStart, which still reads the row, merges in Go and saves the whole row. The read takes
// FOR NO KEY UPDATE so that a concurrent suite.begin/suite.end (a one-statement upsert) cannot slip in
// between the read and the save and be overwritten with stale values, and the insert is ON CONFLICT
// DO NOTHING so that a suite created by a concurrent event is merged instead of failing the
// transaction with a duplicate key error.
func upsertRunStartSuite(tx *gorm.DB, suite *m.Suite, now time.Time) error {
	for attempt := 0; attempt < 2; attempt++ {
		var stored m.Suite
		err := tx.Clauses(clause.Locking{Strength: "NO KEY UPDATE"}).Where("run_id = ? AND id = ?", suite.RunID, suite.ID).First(&stored).Error
		if err == nil {
			return mergeRunStartSuite(tx, &stored, suite, now)
		}
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return fmt.Errorf("load run start suite %s: %w", suite.ID, err)
		}

		create := *suite
		create.CreatedAt = now
		create.UpdatedAt = now
		result := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&create)
		if result.Error != nil {
			return fmt.Errorf("create run start suite %s: %w", suite.ID, result.Error)
		}
		if result.RowsAffected > 0 {
			return nil
		}
		// A concurrent event created the suite between the read and the insert: merge into it.
	}
	return fmt.Errorf("upsert run start suite %s: row is neither readable nor insertable", suite.ID)
}

func mergeRunStartSuite(tx *gorm.DB, stored *m.Suite, suite *m.Suite, now time.Time) error {
	if suite.RunID != "" {
		stored.RunID = suite.RunID
	}
	if suite.ExternalSuiteID != "" {
		stored.ExternalSuiteID = suite.ExternalSuiteID
	}
	if suite.ParentSuiteID != nil {
		stored.ParentSuiteID = suite.ParentSuiteID
	}
	if suite.Name != "" {
		stored.Name = suite.Name
	}
	if suite.Description != "" {
		stored.Description = suite.Description
	}
	stored.Status = mergeRunStartEntityStatus(stored.Status, suite.Status)
	if len(suite.Metadata) > 0 {
		stored.Metadata = mergeRunStartMetadata(stored.Metadata, suite.Metadata)
	}
	if suite.Duration != nil {
		stored.Duration = cloneInt64Ptr(suite.Duration)
	}
	if suite.Location != "" {
		stored.Location = suite.Location
	}
	if suite.Type != "" {
		stored.Type = suite.Type
	}
	if suite.TestSuiteSpecID != "" {
		stored.TestSuiteSpecID = suite.TestSuiteSpecID
	}
	if suite.InitiatedBy != "" {
		stored.InitiatedBy = suite.InitiatedBy
	}
	if suite.ProjectName != "" {
		stored.ProjectName = suite.ProjectName
	}
	if suite.Author != "" {
		stored.Author = suite.Author
	}
	if suite.Owner != "" {
		stored.Owner = suite.Owner
	}
	if len(suite.TestCaseIDs) > 0 {
		stored.TestCaseIDs = append([]string(nil), suite.TestCaseIDs...)
	}
	if len(suite.SubSuiteIDs) > 0 {
		stored.SubSuiteIDs = append([]string(nil), suite.SubSuiteIDs...)
	}
	if len(suite.Tags) > 0 {
		stored.Tags = append([]string(nil), suite.Tags...)
	}
	if suite.StartTime != nil && (stored.StartTime == nil || suite.StartTime.Before(*stored.StartTime)) {
		stored.StartTime = cloneTimePtr(suite.StartTime)
	}
	if suite.EndTime != nil && (stored.EndTime == nil || suite.EndTime.After(*stored.EndTime)) {
		stored.EndTime = cloneTimePtr(suite.EndTime)
	}
	stored.UpdatedAt = now

	if err := tx.Save(stored).Error; err != nil {
		return fmt.Errorf("update run start suite %s: %w", suite.ID, err)
	}
	return nil
}

func mergeRunStartEntityStatus(existing, incoming string) string {
	// Forward-only (rank table in postgres_merge.go): a placeholder status never replaces a real one
	// and a redelivered run.start (RUNNING) cannot move a finished suite backwards.
	return forwardStatus(existing, incoming)
}

func mergeRunStartMetadata(existing, incoming map[string]interface{}) map[string]interface{} {
	merged := make(map[string]interface{}, len(existing)+len(incoming))
	for key, value := range existing {
		merged[key] = value
	}
	for key, value := range incoming {
		merged[key] = value
	}
	return merged
}

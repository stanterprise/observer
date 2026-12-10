package postgres

import (
	"context"
	"fmt"
	"time"

	m "github.com/stanterprise/observer/internal/models"
)

func (r *PostgresRepository) buildRuns(ctx context.Context, runIDs []string, includeSteps, summaryOnly bool) ([]*m.TestRun, error) {
	if len(runIDs) == 0 {
		return []*m.TestRun{}, nil
	}

	var runs []*m.TestRun
	runsQuery := r.db.WithContext(ctx).Where("id IN ?", runIDs)
	if summaryOnly {
		runsQuery = runsQuery.Select([]string{
			"id", "name", "status", "duration", "started_at", "finished_at", "created_at", "updated_at",
		})
	}
	if err := runsQuery.Find(&runs).Error; err != nil {
		return nil, fmt.Errorf("load runs: %w", err)
	}

	if len(runs) == 0 {
		return []*m.TestRun{}, nil
	}
	if err := hydrateRunMarkers(r.db.WithContext(ctx), runs); err != nil {
		return nil, err
	}

	var suites []*m.Suite
	suitesQuery := r.db.WithContext(ctx).
		Where("run_id IN ?", runIDs).
		Order("created_at asc, id asc")
	if summaryOnly {
		suitesQuery = suitesQuery.Select([]string{
			"id", "run_id", "parent_suite_id", "name", "type", "tags",
		})
	}
	if err := suitesQuery.Find(&suites).Error; err != nil {
		return nil, fmt.Errorf("load suites: %w", err)
	}

	var tests []*m.Test
	testsQuery := r.db.WithContext(ctx).
		Where("run_id IN ?", runIDs).
		Order("created_at asc, id asc")
	if summaryOnly {
		testsQuery = testsQuery.Select([]string{
			"id", "run_id", "suite_id", "title", "status", "started_at", "finished_at",
			"duration", "tags", "created_at",
		})
	}
	if err := testsQuery.Find(&tests).Error; err != nil {
		return nil, fmt.Errorf("load tests: %w", err)
	}

	var executions []*m.RunExecution
	if !summaryOnly {
		if err := r.db.WithContext(ctx).
			Where("run_id IN ?", runIDs).
			Order("created_at asc, id asc").
			Find(&executions).Error; err != nil {
			return nil, fmt.Errorf("load run executions: %w", err)
		}
	}

	var attempts []m.TestAttempt
	attemptsQuery := r.db.WithContext(ctx).
		Where("run_id IN ?", runIDs).
		Order("test_id asc, attempt_index asc")
	if !summaryOnly {
		attemptsQuery = attemptsQuery.Omit("Attachments")
	}
	if summaryOnly {
		attemptsQuery = attemptsQuery.Select([]string{
			"id", "run_id", "execution_id", "test_id", "attempt_index", "status",
			"expected_status", "outcome",
			"started_at", "finished_at", "duration", "created_at", "updated_at",
		})
	} else if !includeSteps {
		attemptsQuery = attemptsQuery.Omit("Steps")
	}
	if err := attemptsQuery.Find(&attempts).Error; err != nil {
		return nil, fmt.Errorf("load test attempts: %w", err)
	}

	attemptsByTestID := make(map[string][]m.TestAttempt, len(attempts))
	for _, attempt := range attempts {
		key := runScopedEntityKey(attempt.RunID, attempt.TestID)
		attemptsByTestID[key] = append(attemptsByTestID[key], attempt)
	}

	runByID := make(map[string]*m.TestRun, len(runs))
	for _, run := range runs {
		run.Executions = nil
		run.Suites = nil
		run.Tests = nil
		runByID[run.ID] = run
	}

	for _, execution := range executions {
		if run, ok := runByID[execution.RunID]; ok {
			run.Executions = append(run.Executions, execution)
		}
	}

	suiteByID := make(map[string]*m.Suite, len(suites))
	for _, suite := range suites {
		suite.Suites = nil
		suite.Tests = nil
		suiteByID[runScopedEntityKey(suite.RunID, suite.ID)] = suite
	}

	for _, suite := range suites {
		if suite.ParentSuiteID != nil {
			if parent, ok := suiteByID[runScopedEntityKey(suite.RunID, *suite.ParentSuiteID)]; ok {
				parent.Suites = append(parent.Suites, suite)
				continue
			}
		}
		if run, ok := runByID[suite.RunID]; ok {
			run.Suites = append(run.Suites, suite)
		}
	}

	for _, test := range tests {
		if attachedAttempts, ok := attemptsByTestID[runScopedEntityKey(test.RunID, test.ID)]; ok {
			test.Attempts = attachedAttempts
			hydrateTestFromAttempts(test)
		} else {
			test.Attempts = nil
		}

		if test.SuiteID != nil {
			if suite, ok := suiteByID[runScopedEntityKey(test.RunID, *test.SuiteID)]; ok {
				suite.Tests = append(suite.Tests, test)
				continue
			}
		}
		if run, ok := runByID[test.RunID]; ok {
			run.Tests = append(run.Tests, test)
		}
	}

	return runs, nil
}

func runScopedEntityKey(runID, entityID string) string {
	return runID + ":" + entityID
}

func hydrateTestFromAttempts(test *m.Test) {
	if test == nil || len(test.Attempts) == 0 {
		return
	}

	latestAttempts, latestExecutionID := latestExecutionAttemptSet(test.Attempts)
	if len(latestAttempts) == 0 {
		return
	}

	test.LatestExecutionID = latestExecutionID
	test.Status = aggregateTestAttemptStatuses(latestAttempts)

	var startedAt *time.Time
	var finishedAt *time.Time
	for _, attempt := range latestAttempts {
		if attempt.StartTime != nil && (startedAt == nil || attempt.StartTime.Before(*startedAt)) {
			startedAt = cloneTimePtr(attempt.StartTime)
		}
		if attempt.EndTime != nil && (finishedAt == nil || attempt.EndTime.After(*finishedAt)) {
			finishedAt = cloneTimePtr(attempt.EndTime)
		}
	}
	if test.StartTime == nil && startedAt != nil {
		test.StartTime = startedAt
	}
	if test.EndTime == nil && finishedAt != nil {
		test.EndTime = finishedAt
	}
	if test.Duration == nil && startedAt != nil && finishedAt != nil {
		duration := finishedAt.Sub(*startedAt).Nanoseconds()
		test.Duration = &duration
	}
}

package postgres

import (
	"fmt"
	"math/rand"
	"testing"
	"time"

	m "github.com/stanterprise/observer/internal/models"
	"gorm.io/gorm"
)

// TestCanonicalTestStatusSQLMatchesReadPath checks that the SQL used by Metrics classifies every
// logical test exactly like the Go read path, including repeated executions and timestamp ties.
func TestCanonicalTestStatusSQLMatchesReadPath(t *testing.T) {
	fixture := newPostgresFixture(t)
	db := fixture.db
	seedRunSuite(t, db, "run-canonical", "suite")
	random := rand.New(rand.NewSource(7))
	statuses := []string{"PASSED", "FAILED", "BROKEN", "TIMEDOUT", "INTERRUPTED", "SKIPPED", "UNKNOWN", "", "NOT_RUN"}
	outcomes := []string{"", "", "expected", "unexpected", "flaky", "skipped"}
	executions := []string{"", "exec-a", "exec-b"}
	base := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	const tests = 400
	for i := range tests {
		testID := fmt.Sprintf("test-%03d", i)
		stored := statuses[random.Intn(len(statuses))]
		if err := db.Exec(`INSERT INTO tests (id, run_id, suite_id, status, created_at, updated_at) VALUES (?, 'run-canonical', 'suite', ?, ?, ?)`,
			testID, stored, base, base).Error; err != nil {
			t.Fatal(err)
		}
		used := map[string]bool{}
		for range random.Intn(4) {
			execution := executions[random.Intn(len(executions))]
			index := random.Intn(3)
			if used[fmt.Sprint(execution, index)] {
				continue
			}
			used[fmt.Sprint(execution, index)] = true
			// Few distinct instants so execution and attempt ordering ties are common.
			created := base.Add(time.Duration(random.Intn(3)) * time.Second)
			updated := base.Add(time.Duration(random.Intn(3)) * time.Second)
			if err := db.Exec(`INSERT INTO test_attempts (id, run_id, execution_id, test_id, attempt_index, status, outcome, created_at, updated_at)
				VALUES (?, 'run-canonical', ?, ?, ?, ?, ?, ?, ?)`,
				fmt.Sprintf("%s-%s-%d", testID, execution, index), execution, testID, index,
				statuses[random.Intn(len(statuses))], outcomes[random.Intn(len(outcomes))], created, updated).Error; err != nil {
				t.Fatal(err)
			}
		}
	}

	var loaded []m.Test
	if err := db.Preload("Attempts", func(q *gorm.DB) *gorm.DB { return q.Order("attempt_index desc, execution_id desc") }).
		Where("run_id = ?", "run-canonical").Order("id").Find(&loaded).Error; err != nil {
		t.Fatal(err)
	}
	var canonical []struct {
		ID     string
		Status string
	}
	if err := db.Raw(`SELECT t.id, ` + CanonicalTestStatusSQL("t") + ` AS status FROM tests t WHERE t.run_id = 'run-canonical' ORDER BY t.id`).
		Scan(&canonical).Error; err != nil {
		t.Fatal(err)
	}
	if len(canonical) != tests || len(loaded) != tests {
		t.Fatalf("loaded %d tests and %d canonical rows, want %d", len(loaded), len(canonical), tests)
	}
	for i := range loaded {
		hydrateTestFromAttempts(&loaded[i])
		if loaded[i].ID != canonical[i].ID || loaded[i].Status != canonical[i].Status {
			t.Errorf("%s: read path %q, SQL %q (attempts %+v)", loaded[i].ID, loaded[i].Status, canonical[i].Status, summarizeAttempts(loaded[i].Attempts))
		}
	}
}

func summarizeAttempts(attempts []m.TestAttempt) []string {
	summary := make([]string, 0, len(attempts))
	for _, attempt := range attempts {
		summary = append(summary, fmt.Sprintf("%s#%d %s/%s c=%s u=%s", attempt.ExecutionID, attempt.AttemptIndex, attempt.Status, attempt.Outcome,
			attempt.CreatedAt.Format("05"), attempt.UpdatedAt.Format("05")))
	}
	return summary
}

func TestRunInspectionPagesCanonicalOutcomesWithoutHydration(t *testing.T) {
	fx := newPostgresFixture(t)
	const runID = "inspection-run"
	seedRunSuite(t, fx.db, runID, "suite")
	seedRunSuite(t, fx.db, "another-run", "suite")
	if err := fx.db.Exec(`INSERT INTO tests (run_id, id, suite_id, title, status, created_at, updated_at) VALUES
			(?, 'a', 'suite', 'First', 'FAILED', now(), now()), (?, 'b', 'suite', 'Retried', 'PASSED', now(), now()),
			(?, 'c', 'suite', 'Third', 'NOT_RUN', now(), now()), ('another-run', 'z', 'suite', 'Other', 'FAILED', now(), now())`, runID, runID, runID).Error; err != nil {
		t.Fatal(err)
	}
	if err := fx.db.Exec(`INSERT INTO test_attempts (id, run_id, test_id, attempt_index, status, outcome, created_at, updated_at)
			VALUES ('b-attempt-0', ?, 'b', 0, 'FAILED', 'unexpected', now(), now()),
			       ('b-attempt-1', ?, 'b', 1, 'PASSED', 'flaky', now(), now())`, runID, runID).Error; err != nil {
		t.Fatal(err)
	}

	ctx := t.Context()
	first, err := fx.repo.ListRunTestSummaries(ctx, runID, "", "", 2)
	if err != nil || len(first) != 2 || first[0].ID != "a" || first[1].ID != "b" ||
		first[1].Status != "FLAKY" || len(first[1].Attempts) != 0 {
		t.Fatalf("first page = %#v, err = %v", first, err)
	}
	next, err := fx.repo.ListRunTestSummaries(ctx, runID, first[1].ID, "", 2)
	if err != nil || len(next) != 1 || next[0].ID != "c" {
		t.Fatalf("next page = %#v, err = %v", next, err)
	}
	flaky, err := fx.repo.ListRunTestSummaries(ctx, runID, "", "FLAKY", 2)
	if err != nil || len(flaky) != 1 || flaky[0].ID != "b" || flaky[0].Status != first[1].Status {
		t.Fatalf("flaky page = %#v, err = %v", flaky, err)
	}
	empty, err := fx.repo.ListRunTestSummaries(ctx, runID, first[1].ID, "FLAKY", 2)
	if err != nil || empty == nil || len(empty) != 0 {
		t.Fatalf("empty page = %#v, err = %v", empty, err)
	}
	missing, err := fx.repo.ListRunTestSummaries(ctx, "missing", "", "", 2)
	if err != nil || missing != nil {
		t.Fatalf("missing run page = %#v, err = %v", missing, err)
	}
	if err := fx.db.Create(&m.RunStat{RunID: runID, Total: 3, Flaky: 1}).Error; err != nil {
		t.Fatal(err)
	}
	run, stats, err := fx.repo.GetRunOverview(ctx, runID)
	if err != nil || run == nil || run.ID != runID || len(run.Tests) != 0 || len(run.Suites) != 0 ||
		stats == nil || stats.Total != 3 || stats.Flaky != 1 {
		t.Fatalf("overview = %+v, stats = %+v, err = %v", run, stats, err)
	}
}

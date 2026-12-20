package postgres

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	m "github.com/stanterprise/observer/internal/models"
)

// TestProjectHierarchyConcurrentReciprocalMoves races "A under B" against "B under A". Exactly one
// move per pair may commit, and no cycle may ever be persisted.
func TestProjectHierarchyConcurrentReciprocalMoves(t *testing.T) {
	fixture := newPostgresFixture(t)
	repo, ctx := fixture.repo, context.Background()
	const pairs = 20
	var wg sync.WaitGroup
	results := make([][2]error, pairs)
	for i := range pairs {
		a, err := repo.CreateProject(ctx, ProjectInput{Name: "a"})
		if err != nil {
			t.Fatal(err)
		}
		b, err := repo.CreateProject(ctx, ProjectInput{Name: "b"})
		if err != nil {
			t.Fatal(err)
		}
		for side, move := range [][2]string{{a.ID, b.ID}, {b.ID, a.ID}} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				parent := move[1]
				_, results[i][side] = repo.UpdateProject(ctx, move[0], ProjectPatch{ParentID: &parent, SetParent: true})
			}()
		}
	}
	wg.Wait()
	for i, pair := range results {
		succeeded := 0
		for _, err := range pair {
			switch {
			case err == nil:
				succeeded++
			case !errors.Is(err, ErrProjectCycle):
				t.Fatalf("pair %d: unexpected error %v", i, err)
			}
		}
		if succeeded != 1 {
			t.Fatalf("pair %d: %d moves committed (%v)", i, succeeded, pair)
		}
	}
	var cycles int64
	if err := fixture.db.Raw(`SELECT count(*) FROM projects c JOIN projects p ON c.parent_id = p.id WHERE p.parent_id = c.id`).Scan(&cycles).Error; err != nil {
		t.Fatal(err)
	}
	if cycles != 0 {
		t.Fatalf("%d reciprocal parent links persisted", cycles)
	}
}

// TestThresholdVersionsConcurrentAppends verifies that racing policy updates produce gap-free
// sequences with strictly increasing effective times, and that stale expected sequences conflict.
func TestThresholdVersionsConcurrentAppends(t *testing.T) {
	fixture := newPostgresFixture(t)
	repo, ctx := fixture.repo, context.Background()
	project, err := repo.CreateProject(ctx, ProjectInput{Name: "p"})
	if err != nil {
		t.Fatal(err)
	}
	if err := fixture.db.Exec(`INSERT INTO saved_filters (id, scope, oql, created_at, updated_at) VALUES ('f', 'runs', 'SELECT runs', now(), now())`).Error; err != nil {
		t.Fatal(err)
	}
	metric, err := repo.CreateMetric(ctx, MetricInput{ProjectID: project.ID, FilterID: "f", Type: "pass_rate", Name: "m"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	direction := "higher"
	a, b, c := 99.0, 95.0, 90.0
	const writers = 12
	var wg sync.WaitGroup
	errs := make([]error, writers)
	for i := range writers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, errs[i] = repo.AppendThresholdVersion(ctx, metric.ID, ThresholdVersionInput{Direction: &direction, A: &a, B: &b, C: &c}, func(m.Metric) error { return nil })
		}()
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	versions, err := repo.ListThresholdVersions(ctx, metric.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(versions) != writers {
		t.Fatalf("%d versions", len(versions))
	}
	for i, version := range versions {
		if version.Sequence != i+1 || (i > 0 && !version.EffectiveFrom.After(versions[i-1].EffectiveFrom)) {
			t.Fatalf("version %d = sequence %d at %s", i, version.Sequence, version.EffectiveFrom)
		}
	}
	stale := 1
	if _, err := repo.AppendThresholdVersion(ctx, metric.ID, ThresholdVersionInput{Disabled: true, ExpectedSequence: &stale}, func(m.Metric) error { return nil }); !errors.Is(err, ErrThresholdSequenceConflict) {
		t.Fatalf("stale expected sequence: %v", err)
	}

	latest := versions[len(versions)-1].EffectiveFrom
	appendAt := func(at *time.Time) (*m.MetricThresholdVersion, error) {
		return repo.AppendThresholdVersion(ctx, metric.ID, ThresholdVersionInput{Disabled: true, EffectiveFrom: at}, func(m.Metric) error { return nil })
	}
	tooEarly := latest
	var effectiveErr *ThresholdEffectiveError
	if _, err := appendAt(&tooEarly); !errors.As(err, &effectiveErr) || !effectiveErr.Latest.Equal(latest) {
		t.Fatalf("effective at latest: %v", err)
	}
	scheduled := time.Now().UTC().Add(48 * time.Hour).Truncate(time.Microsecond)
	version, err := appendAt(&scheduled)
	if err != nil || !version.EffectiveFrom.Equal(scheduled) {
		t.Fatalf("scheduled version = %+v, %v", version, err)
	}
	if _, err := appendAt(nil); !errors.Is(err, ErrThresholdEffectiveConflict) {
		t.Fatalf("undated append after a scheduled version: %v", err)
	}
	if err := repo.DeleteThresholdVersion(ctx, metric.ID, version.ID); err != nil {
		t.Fatal(err)
	}
	// Even a version due within seconds counts as scheduled: an undated append never lands after it.
	soon := time.Now().UTC().Add(5 * time.Second).Truncate(time.Microsecond)
	if _, err := appendAt(&soon); err != nil {
		t.Fatal(err)
	}
	if _, err := appendAt(nil); !errors.Is(err, ErrThresholdEffectiveConflict) {
		t.Fatalf("undated append before a version due in seconds: %v", err)
	}
}

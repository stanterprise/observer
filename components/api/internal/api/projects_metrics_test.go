package api

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/stanterprise/observer/internal/metrics"
	m "github.com/stanterprise/observer/internal/models"
	pgRepo "github.com/stanterprise/observer/internal/repository/postgres"
	"gorm.io/gorm"
)

type fakeEvaluator struct {
	mu       sync.Mutex
	requests []metrics.EvaluationRequest
	result   MetricsEvaluation
	err      error
}

func (f *fakeEvaluator) Evaluate(_ context.Context, request metrics.EvaluationRequest) (MetricsEvaluation, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests = append(f.requests, request)
	return f.result, f.err
}

func setupMetricsRouter(t *testing.T, evaluator MetricsEvaluator) (http.Handler, *gorm.DB) {
	t.Helper()
	_, db := setupPostgresHandler(t)
	repo := pgRepo.NewPostgresRepository(db, nil)
	router := chi.NewRouter()
	NewFilterHandler(repo, nil).RegisterRoutes(router)
	NewProjectHandler(repo, nil).RegisterRoutes(router)
	NewMetricHandler(repo, evaluator, nil).RegisterRoutes(router)
	return router, db
}

func mustDecode[T any](t *testing.T, response *httptest.ResponseRecorder, want int) T {
	t.Helper()
	if response.Code != want {
		t.Fatalf("status = %d, want %d, body=%s", response.Code, want, response.Body)
	}
	var value T
	if err := json.Unmarshal(response.Body.Bytes(), &value); err != nil {
		t.Fatalf("decode %s: %v", response.Body, err)
	}
	return value
}

func createProject(t *testing.T, router http.Handler, body string) m.Project {
	t.Helper()
	return mustDecode[m.Project](t, serveSearchRequest(router, http.MethodPost, "/api/projects", body), http.StatusCreated)
}

func createFilter(t *testing.T, router http.Handler, oql string) m.SavedFilter {
	t.Helper()
	body, _ := json.Marshal(map[string]string{"name": "population", "oql": oql})
	return mustDecode[m.SavedFilter](t, serveSearchRequest(router, http.MethodPost, "/api/filters", string(body)), http.StatusCreated)
}

func createMetric(t *testing.T, router http.Handler, projectID, filterID, metricType string) pgRepo.MetricSummary {
	t.Helper()
	body := fmt.Sprintf(`{"name":"Metric","filterId":%q,"type":%q}`, filterID, metricType)
	return mustDecode[pgRepo.MetricSummary](t, serveSearchRequest(router, http.MethodPost, "/api/projects/"+projectID+"/metrics", body), http.StatusCreated)
}

func TestProjectHierarchyLifecycle(t *testing.T) {
	router, _ := setupMetricsRouter(t, nil)
	root := createProject(t, router, `{"name":"  Platform  ","description":"Root"}`)
	if root.Name != "Platform" || root.ParentID != nil {
		t.Fatalf("root = %#v", root)
	}
	child := createProject(t, router, fmt.Sprintf(`{"name":"Checkout","parentId":%q}`, root.ID))
	grandchild := createProject(t, router, fmt.Sprintf(`{"name":"Payments","parentId":%q}`, child.ID))
	empty := createProject(t, router, `{"name":"Empty root"}`)

	if response := serveSearchRequest(router, http.MethodPost, "/api/projects", `{"name":"x","parentId":"missing"}`); response.Code != http.StatusBadRequest {
		t.Fatalf("missing parent status = %d", response.Code)
	}
	if response := serveSearchRequest(router, http.MethodPost, "/api/projects", `{"name":" "}`); response.Code != http.StatusBadRequest {
		t.Fatalf("blank name status = %d", response.Code)
	}
	if response := serveSearchRequest(router, http.MethodPost, "/api/projects", `{"name":"x","owner":"y"}`); response.Code != http.StatusBadRequest {
		t.Fatalf("unknown field status = %d", response.Code)
	}
	for _, body := range []string{
		fmt.Sprintf(`{"parentId":%q}`, root.ID),       // self
		fmt.Sprintf(`{"parentId":%q}`, grandchild.ID), // descendant
	} {
		if response := serveSearchRequest(router, http.MethodPatch, "/api/projects/"+root.ID, body); response.Code != http.StatusConflict {
			t.Fatalf("cycle %s status = %d, body=%s", body, response.Code, response.Body)
		}
	}

	detail := mustDecode[pgRepo.ProjectDetail](t, serveSearchRequest(router, http.MethodGet, "/api/projects/"+grandchild.ID, ""), http.StatusOK)
	if len(detail.Ancestors) != 2 || detail.Ancestors[0].ID != root.ID || detail.Ancestors[1].ID != child.ID {
		t.Fatalf("ancestors = %#v", detail.Ancestors)
	}

	// Move the subtree to the other root, then back to the top level.
	moved := mustDecode[m.Project](t, serveSearchRequest(router, http.MethodPatch, "/api/projects/"+child.ID, fmt.Sprintf(`{"parentId":%q,"description":null}`, empty.ID)), http.StatusOK)
	if moved.ParentID == nil || *moved.ParentID != empty.ID {
		t.Fatalf("moved = %#v", moved)
	}
	topLevel := mustDecode[m.Project](t, serveSearchRequest(router, http.MethodPatch, "/api/projects/"+child.ID, `{"parentId":null}`), http.StatusOK)
	if topLevel.ParentID != nil || topLevel.Name != "Checkout" {
		t.Fatalf("top level = %#v", topLevel)
	}

	conflict := serveSearchRequest(router, http.MethodDelete, "/api/projects/"+child.ID, "")
	if conflict.Code != http.StatusConflict || !strings.Contains(conflict.Body.String(), `"children":1`) {
		t.Fatalf("delete non-empty status = %d body=%s", conflict.Code, conflict.Body)
	}
	for _, id := range []string{grandchild.ID, child.ID} {
		if response := serveSearchRequest(router, http.MethodDelete, "/api/projects/"+id, ""); response.Code != http.StatusNoContent {
			t.Fatalf("delete %s status = %d body=%s", id, response.Code, response.Body)
		}
	}
	listed := mustDecode[struct {
		Projects []pgRepo.ProjectSummary `json:"projects"`
	}](t, serveSearchRequest(router, http.MethodGet, "/api/projects", ""), http.StatusOK)
	if len(listed.Projects) != 2 {
		t.Fatalf("projects = %#v", listed.Projects)
	}
	if response := serveSearchRequest(router, http.MethodGet, "/api/projects/"+child.ID, ""); response.Code != http.StatusNotFound {
		t.Fatalf("deleted project status = %d", response.Code)
	}
}

func TestProjectFavoriteToggle(t *testing.T) {
	router, _ := setupMetricsRouter(t, nil)
	project := createProject(t, router, `{"name":"Checkout","description":"kept"}`)
	if project.Favorite {
		t.Fatalf("new project is favorite: %#v", project)
	}
	starred := mustDecode[m.Project](t, serveSearchRequest(router, http.MethodPatch, "/api/projects/"+project.ID, `{"favorite":true}`), http.StatusOK)
	if !starred.Favorite || starred.Name != "Checkout" || starred.Description == nil || *starred.Description != "kept" {
		t.Fatalf("starred = %#v", starred)
	}
	if !starred.UpdatedAt.Equal(project.UpdatedAt) {
		t.Fatalf("favorite toggle changed updatedAt: %s -> %s", project.UpdatedAt, starred.UpdatedAt)
	}
	listed := mustDecode[struct {
		Projects []pgRepo.ProjectSummary `json:"projects"`
	}](t, serveSearchRequest(router, http.MethodGet, "/api/projects", ""), http.StatusOK)
	if len(listed.Projects) != 1 || !listed.Projects[0].Favorite {
		t.Fatalf("listed = %#v", listed.Projects)
	}
	for _, body := range []string{`{"favorite":"yes"}`, `{"favorite":null}`} {
		if response := serveSearchRequest(router, http.MethodPatch, "/api/projects/"+project.ID, body); response.Code != http.StatusBadRequest {
			t.Fatalf("%s status = %d", body, response.Code)
		}
	}
	unstarred := mustDecode[m.Project](t, serveSearchRequest(router, http.MethodPatch, "/api/projects/"+project.ID, `{"favorite":false}`), http.StatusOK)
	if unstarred.Favorite {
		t.Fatalf("unstarred = %#v", unstarred)
	}
}

func TestProjectDepthLimit(t *testing.T) {
	router, _ := setupMetricsRouter(t, nil)
	parent := createProject(t, router, `{"name":"level 1"}`)
	for level := 2; level <= pgRepo.MaxProjectDepth; level++ {
		parent = createProject(t, router, fmt.Sprintf(`{"name":"level %d","parentId":%q}`, level, parent.ID))
	}
	response := serveSearchRequest(router, http.MethodPost, "/api/projects", fmt.Sprintf(`{"name":"too deep","parentId":%q}`, parent.ID))
	if response.Code != http.StatusConflict {
		t.Fatalf("depth status = %d body=%s", response.Code, response.Body)
	}
	// A two-level subtree fits beneath level 30 but not beneath level 31 or 32.
	subtree := createProject(t, router, `{"name":"subtree"}`)
	createProject(t, router, fmt.Sprintf(`{"name":"leaf","parentId":%q}`, subtree.ID))
	detail := mustDecode[pgRepo.ProjectDetail](t, serveSearchRequest(router, http.MethodGet, "/api/projects/"+parent.ID, ""), http.StatusOK)
	levelThirtyOne := detail.Ancestors[len(detail.Ancestors)-1].ID
	levelThirty := detail.Ancestors[len(detail.Ancestors)-2].ID
	for _, target := range []string{parent.ID, levelThirtyOne} {
		if response := serveSearchRequest(router, http.MethodPatch, "/api/projects/"+subtree.ID, fmt.Sprintf(`{"parentId":%q}`, target)); response.Code != http.StatusConflict {
			t.Fatalf("subtree depth status = %d", response.Code)
		}
	}
	if response := serveSearchRequest(router, http.MethodPatch, "/api/projects/"+subtree.ID, fmt.Sprintf(`{"parentId":%q}`, levelThirty)); response.Code != http.StatusOK {
		t.Fatalf("allowed move status = %d body=%s", response.Code, response.Body)
	}
}

func TestProjectViewsFilterBeforeLimit(t *testing.T) {
	router, db := setupMetricsRouter(t, nil)
	emptyProjects := make([]m.Project, pgRepo.MaxListedProjects)
	for i := range emptyProjects {
		emptyProjects[i] = m.Project{ID: fmt.Sprintf("empty-%d", i), Name: fmt.Sprintf("Empty %d", i)}
	}
	if err := db.CreateInBatches(emptyProjects, 100).Error; err != nil {
		t.Fatal(err)
	}
	favorite := createProject(t, router, `{"name":"Z favorite"}`)
	mustDecode[m.Project](t, serveSearchRequest(router, http.MethodPatch, "/api/projects/"+favorite.ID, `{"favorite":true}`), http.StatusOK)
	scored := createProject(t, router, `{"name":"Z scored"}`)
	filter := createFilter(t, router, "SELECT runs")
	createMetric(t, router, scored.ID, filter.ID, metrics.TypePassRate)

	type list struct {
		Projects  []pgRepo.ProjectSummary `json:"projects"`
		Truncated bool                    `json:"truncated"`
	}
	all := mustDecode[list](t, serveSearchRequest(router, http.MethodGet, "/api/projects", ""), http.StatusOK)
	if !all.Truncated || len(all.Projects) != pgRepo.MaxListedProjects {
		t.Fatalf("unfiltered projects = %d, truncated = %v", len(all.Projects), all.Truncated)
	}
	for view, want := range map[string]string{"favorites": favorite.ID, "scorecards": scored.ID} {
		got := mustDecode[list](t, serveSearchRequest(router, http.MethodGet, "/api/projects?view="+view, ""), http.StatusOK)
		if got.Truncated || len(got.Projects) != 1 || got.Projects[0].ID != want {
			t.Fatalf("%s: got %+v, want only project %s", view, got, want)
		}
	}
}

func TestFilterDependencyCountExceedsPreview(t *testing.T) {
	router, db := setupMetricsRouter(t, nil)
	project := createProject(t, router, `{"name":"Checkout"}`)
	filter := createFilter(t, router, "SELECT runs")
	dependents := make([]m.Metric, 103)
	for i := range dependents {
		dependents[i] = m.Metric{ID: fmt.Sprintf("metric-%d", i), Name: fmt.Sprintf("Metric %d", i),
			ProjectID: project.ID, FilterID: filter.ID, Type: metrics.TypePassRate}
	}
	if err := db.CreateInBatches(dependents, 100).Error; err != nil {
		t.Fatal(err)
	}
	type conflict struct {
		Code            string                    `json:"code"`
		Dependents      []pgRepo.MetricDependency `json:"dependents"`
		TotalDependents int                       `json:"totalDependents"`
	}
	path := "/api/filters/" + filter.ID
	deletion := serveSearchRequest(router, http.MethodDelete, path, "")
	edit := serveSearchRequest(router, http.MethodPut, path, `{"name":"Limited","oql":"SELECT runs LIMIT 5"}`)
	for code, response := range map[string]*httptest.ResponseRecorder{
		"filter_in_use": deletion, "filter_incompatible_with_metrics": edit,
	} {
		got := mustDecode[conflict](t, response, http.StatusConflict)
		if got.Code != code || got.TotalDependents != 103 || len(got.Dependents) != 100 || got.Dependents[0].ProjectID != project.ID {
			t.Fatalf("%s: code = %q, total = %d, preview = %d", code, got.Code, got.TotalDependents, len(got.Dependents))
		}
	}
}

func TestMetricLifecycleAndFilterDependencies(t *testing.T) {
	router, db := setupMetricsRouter(t, nil)
	project := createProject(t, router, `{"name":"Checkout"}`)
	other := createProject(t, router, `{"name":"Platform"}`)
	nightly := createFilter(t, router, "SELECT runs WHERE marker = 'nightly'")
	stage := createFilter(t, router, "SELECT runs WHERE marker.env = 'stage'")
	limited := createFilter(t, router, "SELECT runs WHERE marker = 'nightly' LIMIT 10")

	for _, tc := range []struct{ filter, metricType string }{
		{limited.ID, metrics.TypePassRate},
		{nightly.ID, "made_up"},
		{"missing", metrics.TypePassRate},
	} {
		body := fmt.Sprintf(`{"name":"bad","filterId":%q,"type":%q}`, tc.filter, tc.metricType)
		if response := serveSearchRequest(router, http.MethodPost, "/api/projects/"+project.ID+"/metrics", body); response.Code != http.StatusBadRequest {
			t.Fatalf("invalid metric %v status = %d body=%s", tc, response.Code, response.Body)
		}
	}

	metric := createMetric(t, router, project.ID, nightly.ID, metrics.TypePassRate)
	second := createMetric(t, router, project.ID, nightly.ID, metrics.TypeFlakyTestRate)
	if metric.CalculationRevision != 1 || metric.FilterName == nil || metric.ProjectName != "Checkout" || second.SortOrder <= metric.SortOrder {
		t.Fatalf("metric = %#v, second = %#v", metric, second)
	}

	renamed := mustDecode[pgRepo.MetricSummary](t, serveSearchRequest(router, http.MethodPatch, "/api/metrics/"+metric.ID, fmt.Sprintf(`{"name":"Final pass rate","projectId":%q}`, other.ID)), http.StatusOK)
	if renamed.CalculationRevision != 1 || renamed.ProjectID != other.ID || renamed.FilterID != nightly.ID {
		t.Fatalf("cosmetic/move update changed calculation: %#v", renamed)
	}
	rebound := mustDecode[pgRepo.MetricSummary](t, serveSearchRequest(router, http.MethodPatch, "/api/metrics/"+metric.ID, fmt.Sprintf(`{"filterId":%q}`, stage.ID)), http.StatusOK)
	if rebound.CalculationRevision != 2 {
		t.Fatalf("filter change must bump revision: %#v", rebound)
	}
	if response := serveSearchRequest(router, http.MethodPatch, "/api/metrics/"+metric.ID, `{"type":"flaky_test_count"}`); response.Code != http.StatusBadRequest {
		t.Fatalf("type change status = %d", response.Code)
	}
	if response := serveSearchRequest(router, http.MethodPatch, "/api/metrics/"+metric.ID, fmt.Sprintf(`{"filterId":%q}`, limited.ID)); response.Code != http.StatusBadRequest {
		t.Fatalf("rebind to LIMIT filter status = %d", response.Code)
	}

	// Referenced filters cannot be deleted or made incompatible; compatible edits remain allowed.
	deleteConflict := serveSearchRequest(router, http.MethodDelete, "/api/filters/"+nightly.ID, "")
	if deleteConflict.Code != http.StatusConflict || !strings.Contains(deleteConflict.Body.String(), `"filter_in_use"`) || !strings.Contains(deleteConflict.Body.String(), second.ID) {
		t.Fatalf("delete referenced filter status = %d body=%s", deleteConflict.Code, deleteConflict.Body)
	}
	for _, oql := range []string{"SELECT runs WHERE marker = 'nightly' LIMIT 5"} {
		body, _ := json.Marshal(map[string]string{"name": "population", "oql": oql})
		response := serveSearchRequest(router, http.MethodPut, "/api/filters/"+nightly.ID, string(body))
		if response.Code != http.StatusConflict || !strings.Contains(response.Body.String(), "filter_incompatible_with_metrics") {
			t.Fatalf("incompatible edit %q status = %d body=%s", oql, response.Code, response.Body)
		}
	}
	if response := serveSearchRequest(router, http.MethodPut, "/api/filters/"+nightly.ID, `{"name":"Nightly","oql":"SELECT runs WHERE marker = 'nightly-2'"}`); response.Code != http.StatusOK {
		t.Fatalf("compatible edit status = %d body=%s", response.Code, response.Body)
	}
	if response := serveSearchRequest(router, http.MethodDelete, "/api/filters/"+limited.ID, ""); response.Code != http.StatusNoContent {
		t.Fatalf("unreferenced filter delete status = %d", response.Code)
	}

	if response := serveSearchRequest(router, http.MethodDelete, "/api/projects/"+project.ID, ""); response.Code != http.StatusConflict {
		t.Fatalf("project with metrics delete status = %d", response.Code)
	}
	appendThreshold(t, router, second.ID, `{"direction":"lower","a":1,"b":3,"c":5}`, http.StatusCreated)
	db.Create(&m.MetricResult{CacheKey: "k", MetricID: second.ID, Identity: []byte("{}"), Payload: []byte("{}"), CalculatedAt: time.Now(), FreshUntil: time.Now(), UsableUntil: time.Now(), LastAccessedAt: time.Now()})
	if response := serveSearchRequest(router, http.MethodDelete, "/api/metrics/"+second.ID, ""); response.Code != http.StatusNoContent {
		t.Fatalf("metric delete status = %d", response.Code)
	}
	var thresholds, results int64
	db.Model(&m.MetricThresholdVersion{}).Where("metric_id = ?", second.ID).Count(&thresholds)
	db.Model(&m.MetricResult{}).Where("metric_id = ?", second.ID).Count(&results)
	if thresholds != 0 || results != 0 {
		t.Fatalf("metric delete left thresholds=%d results=%d", thresholds, results)
	}
	if response := serveSearchRequest(router, http.MethodDelete, "/api/projects/"+project.ID, ""); response.Code != http.StatusNoContent {
		t.Fatalf("emptied project delete status = %d body=%s", response.Code, response.Body)
	}
	var filters int64
	db.Model(&m.SavedFilter{}).Where("id = ?", nightly.ID).Count(&filters)
	if filters != 1 {
		t.Fatal("deleting a metric must not delete its filter")
	}
}

func appendThreshold(t *testing.T, router http.Handler, metricID, body string, want int) *httptest.ResponseRecorder {
	t.Helper()
	response := serveSearchRequest(router, http.MethodPost, "/api/metrics/"+metricID+"/thresholds", body)
	if response.Code != want {
		t.Fatalf("threshold %s status = %d, want %d, body=%s", body, response.Code, want, response.Body)
	}
	return response
}

func TestThresholdVersionLimitCountsRemainingHistory(t *testing.T) {
	router, db := setupMetricsRouter(t, nil)
	project := createProject(t, router, `{"name":"Checkout"}`)
	filter := createFilter(t, router, "SELECT runs")
	metric := createMetric(t, router, project.ID, filter.ID, metrics.TypePassRate)
	versions := make([]m.MetricThresholdVersion, pgRepo.MaxThresholdVersions)
	start := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	for i := range versions {
		versions[i] = m.MetricThresholdVersion{ID: fmt.Sprintf("version-%d", i+1), MetricID: metric.ID,
			Sequence: i + 1, EffectiveFrom: start.Add(time.Duration(i) * time.Second), Disabled: true}
	}
	if err := db.CreateInBatches(versions, 100).Error; err != nil {
		t.Fatal(err)
	}
	body := `{"disabled":true}`
	assertAtLimit := func() {
		t.Helper()
		response := appendThreshold(t, router, metric.ID, body, http.StatusConflict)
		if !strings.Contains(response.Body.String(), `"code":"threshold_version_limit"`) {
			t.Fatalf("limit response: %s", response.Body)
		}
	}
	assertAtLimit()
	if response := serveSearchRequest(router, http.MethodDelete, "/api/metrics/"+metric.ID+"/thresholds/version-1", ""); response.Code != http.StatusNoContent {
		t.Fatalf("delete older version = %d, body = %s", response.Code, response.Body)
	}
	added := mustDecode[metrics.ThresholdVersion](t, appendThreshold(t, router, metric.ID, body, http.StatusCreated), http.StatusCreated)
	if added.Sequence != pgRepo.MaxThresholdVersions+1 {
		t.Fatalf("appended sequence = %d", added.Sequence)
	}
	assertAtLimit()
}

func TestThresholdVersionsAreAppendOnly(t *testing.T) {
	router, _ := setupMetricsRouter(t, nil)
	project := createProject(t, router, `{"name":"Checkout"}`)
	filter := createFilter(t, router, "SELECT runs")
	metric := createMetric(t, router, project.ID, filter.ID, metrics.TypePassRate)
	count := createMetric(t, router, project.ID, filter.ID, metrics.TypeTotalTestCount)

	for _, body := range []string{
		`{"direction":"higher","a":90,"b":95,"c":99}`,  // wrong order
		`{"direction":"higher","a":101,"b":95,"c":90}`, // outside percent domain
		`{"direction":"none","a":99,"b":95,"c":90}`,
		`{"disabled":true,"a":1}`,
		`{"direction":"higher","a":99,"b":95}`,
		`{"direction":"higher","a":99,"b":95,"c":90,"script":"x"}`,
		`{"disabled":true} {}`,
		`{"disabled":true} garbage`,
		`null`,
	} {
		appendThreshold(t, router, metric.ID, body, http.StatusBadRequest)
	}

	appendThreshold(t, router, count.ID, `{"direction":"higher","a":10.5,"b":5,"c":1}`, http.StatusBadRequest)

	first := mustDecode[metrics.ThresholdVersion](t, appendThreshold(t, router, metric.ID, `{"direction":"higher","a":99,"b":95,"c":90,"expectedSequence":0}`, http.StatusCreated), http.StatusCreated)
	appendThreshold(t, router, metric.ID, `{"direction":"higher","a":98,"b":95,"c":90,"expectedSequence":0}`, http.StatusConflict)
	second := mustDecode[metrics.ThresholdVersion](t, appendThreshold(t, router, metric.ID, `{"disabled":true,"expectedSequence":1}`, http.StatusCreated), http.StatusCreated)
	third := mustDecode[metrics.ThresholdVersion](t, appendThreshold(t, router, metric.ID, `{"direction":"higher","a":97,"b":93,"c":85}`, http.StatusCreated), http.StatusCreated)
	if first.Sequence != 1 || second.Sequence != 2 || third.Sequence != 3 || !second.Disabled ||
		!second.EffectiveFrom.After(first.EffectiveFrom) || !third.EffectiveFrom.After(second.EffectiveFrom) {
		t.Fatalf("versions = %#v %#v %#v", first, second, third)
	}
	listed := mustDecode[struct {
		Versions []metrics.ThresholdVersion `json:"versions"`
	}](t, serveSearchRequest(router, http.MethodGet, "/api/metrics/"+metric.ID+"/thresholds", ""), http.StatusOK)
	if len(listed.Versions) != 3 || *listed.Versions[0].A != 99 || listed.Versions[2].Direction != metrics.DirectionHigher {
		t.Fatalf("listed = %#v", listed.Versions)
	}
	appendThreshold(t, router, metric.ID, `{"disabled":true,"effectiveFrom":"yesterday"}`, http.StatusBadRequest)
	backdated := appendThreshold(t, router, metric.ID, `{"disabled":true,"effectiveFrom":"2020-01-01T00:00:00Z"}`, http.StatusConflict)
	if !strings.Contains(backdated.Body.String(), `"code":"threshold_effective_conflict"`) {
		t.Fatalf("backdated body = %s", backdated.Body)
	}
	scheduledAt := third.EffectiveFrom.Add(time.Hour).Truncate(time.Second)
	scheduled := mustDecode[metrics.ThresholdVersion](t, appendThreshold(t, router, metric.ID,
		`{"disabled":true,"effectiveFrom":"`+scheduledAt.Format(time.RFC3339)+`"}`, http.StatusCreated), http.StatusCreated)
	if scheduled.Sequence != 4 || !scheduled.EffectiveFrom.Equal(scheduledAt) {
		t.Fatalf("scheduled = %#v", scheduled)
	}
	appendThreshold(t, router, "missing", `{"direction":"higher","a":99,"b":95,"c":90}`, http.StatusNotFound)

	versionURL := func(metricID, versionID string) string {
		return "/api/metrics/" + metricID + "/thresholds/" + versionID
	}
	for _, path := range []string{versionURL(metric.ID, "missing"), versionURL(count.ID, second.ID), versionURL("missing", second.ID)} {
		if response := serveSearchRequest(router, http.MethodDelete, path, ""); response.Code != http.StatusNotFound {
			t.Fatalf("DELETE %s status = %d", path, response.Code)
		}
	}
	for _, id := range []string{scheduled.ID, second.ID} {
		if response := serveSearchRequest(router, http.MethodDelete, versionURL(metric.ID, id), ""); response.Code != http.StatusNoContent {
			t.Fatalf("DELETE %s status = %d, body=%s", id, response.Code, response.Body)
		}
	}
	remaining := mustDecode[struct {
		Versions []metrics.ThresholdVersion `json:"versions"`
	}](t, serveSearchRequest(router, http.MethodGet, "/api/metrics/"+metric.ID+"/thresholds", ""), http.StatusOK)
	if len(remaining.Versions) != 2 || remaining.Versions[0].ID != first.ID || remaining.Versions[1].ID != third.ID {
		t.Fatalf("remaining = %#v", remaining.Versions)
	}
	// With the scheduled version gone, a backdated policy may again follow the latest one.
	backfill := third.EffectiveFrom.Add(time.Millisecond).Format(time.RFC3339Nano)
	appendThreshold(t, router, metric.ID, `{"disabled":true,"effectiveFrom":"`+backfill+`"}`, http.StatusCreated)
}

func TestMetricEvaluationDelegatesResolvedSnapshotToQuery(t *testing.T) {
	evaluator := &fakeEvaluator{result: MetricsEvaluation{Status: http.StatusAccepted, Body: []byte(`{"calculation":{"state":"pending"}}`), RetryAfter: "2"}}
	router, _ := setupMetricsRouter(t, evaluator)
	project := createProject(t, router, `{"name":"Checkout"}`)
	filter := createFilter(t, router, "SELECT runs WHERE marker = 'nightly'")
	metric := createMetric(t, router, project.ID, filter.ID, metrics.TypePassRate)
	appendThreshold(t, router, metric.ID, `{"direction":"higher","a":99,"b":95,"c":90}`, http.StatusCreated)

	anchor := time.Now().UTC().Add(-time.Minute).Truncate(time.Second).Format(time.RFC3339)
	response := serveSearchRequest(router, http.MethodGet, "/api/metrics/"+metric.ID+"/evaluation?preset=7d&anchor="+anchor, "")
	if response.Code != http.StatusAccepted || response.Header().Get("Retry-After") != "2" || !strings.Contains(response.Body.String(), "pending") {
		t.Fatalf("relay status = %d headers=%v body=%s", response.Code, response.Header(), response.Body)
	}
	refresh := serveSearchRequest(router, http.MethodPost, "/api/metrics/"+metric.ID+"/evaluation/refresh", "")
	if refresh.Code != http.StatusAccepted {
		t.Fatalf("refresh status = %d", refresh.Code)
	}
	if len(evaluator.requests) != 2 {
		t.Fatalf("requests = %d", len(evaluator.requests))
	}
	request := evaluator.requests[0]
	if request.Metric.ID != metric.ID || request.Metric.Type != metrics.TypePassRate || request.Metric.CalculationRevision != 1 ||
		request.Filter.OQL != filter.OQL || request.Window.Preset != "7d" || request.Anchor == nil || request.Anchor.Format(time.RFC3339) != anchor ||
		len(request.Thresholds) != 1 || request.Refresh || !evaluator.requests[1].Refresh {
		t.Fatalf("request = %#v", request)
	}

	for _, query := range []string{"anchor=2000-01-01T00:00:00Z", "start=yesterday"} {
		if response := serveSearchRequest(router, http.MethodGet, "/api/metrics/"+metric.ID+"/evaluation?"+query, ""); response.Code != http.StatusBadRequest {
			t.Fatalf("%s status = %d", query, response.Code)
		}
	}
	if response := serveSearchRequest(router, http.MethodGet, "/api/metrics/missing/evaluation", ""); response.Code != http.StatusNotFound {
		t.Fatalf("missing metric status = %d", response.Code)
	}

	evaluator.err = context.DeadlineExceeded
	if response := serveSearchRequest(router, http.MethodGet, "/api/metrics/"+metric.ID+"/evaluation", ""); response.Code != http.StatusGatewayTimeout {
		t.Fatalf("timeout status = %d", response.Code)
	}
	evaluator.err = ErrMetricsBusy
	if response := serveSearchRequest(router, http.MethodGet, "/api/metrics/"+metric.ID+"/evaluation", ""); response.Code != http.StatusServiceUnavailable || response.Header().Get("Retry-After") == "" {
		t.Fatalf("busy status = %d", response.Code)
	}
}

func TestQueryMetricsClientPostsInternalRoute(t *testing.T) {
	var path, via string
	var decoded metrics.EvaluationRequest
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path, via = r.URL.Path, r.Header.Get("Via")
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &decoded)
		w.Header().Set("Retry-After", "3")
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer upstream.Close()
	client, err := NewQueryMetricsClient(upstream.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	result, err := client.Evaluate(context.Background(), metrics.EvaluationRequest{Metric: metrics.MetricSnapshot{ID: "metric-1"}})
	if err != nil || result.Status != http.StatusAccepted || result.RetryAfter != "3" || string(result.Body) != `{"ok":true}` {
		t.Fatalf("result = %#v err = %v", result, err)
	}
	if path != MetricsEvaluatePath || via != queryProxyVia || decoded.Metric.ID != "metric-1" {
		t.Fatalf("path=%q via=%q decoded=%#v", path, via, decoded)
	}
	if _, err := NewQueryMetricsClient("ftp://query", nil); err == nil {
		t.Fatal("non-HTTP origin must be rejected")
	}
}

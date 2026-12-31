package models

import (
	"encoding/json"
	"time"

	"github.com/stanterprise/observer/internal/markers"
)

type (
	Step json.RawMessage
)

func (step Step) MarshalJSON() ([]byte, error) {
	if len(step) == 0 {
		return []byte("null"), nil
	}
	return []byte(step), nil
}

func (step *Step) UnmarshalJSON(data []byte) error {
	if step == nil {
		return nil
	}
	if data == nil {
		*step = nil
		return nil
	}
	copyData := make([]byte, len(data))
	copy(copyData, data)
	*step = Step(copyData)
	return nil
}

func StepFromDocuments(steps []*StepDocument) (*Step, error) {
	if steps == nil {
		steps = []*StepDocument{}
	}

	raw, err := json.Marshal(steps)
	if err != nil {
		return nil, err
	}

	payload := Step(raw)
	return &payload, nil
}

// TestRun maps to the PostgreSQL runs table.
// It intentionally mirrors TestRunDocument fields where practical.
type TestRun struct {
	ID          string                 `gorm:"column:id;type:text;primaryKey" json:"id"`
	Name        string                 `gorm:"column:name;type:text" json:"name,omitempty"`
	Description string                 `gorm:"column:description;type:text" json:"description,omitempty"`
	Status      string                 `gorm:"column:status;type:text;index:idx_runs_status_started_at,priority:1" json:"status,omitempty"`
	Metadata    map[string]interface{} `gorm:"column:metadata;type:jsonb;serializer:json" json:"metadata,omitempty"`
	Duration    *int64                 `gorm:"column:duration" json:"duration,omitempty"`
	InitiatedBy string                 `gorm:"column:initiated_by;type:text" json:"initiatedBy,omitempty"`
	ProjectName string                 `gorm:"column:project_name;type:text" json:"projectName,omitempty"`
	StartTime   *time.Time             `gorm:"column:started_at;index:idx_runs_status_started_at,priority:2;index:idx_runs_started_at" json:"startTime,omitempty"`
	EndTime     *time.Time             `gorm:"column:finished_at" json:"endTime,omitempty"`
	CreatedAt   time.Time              `gorm:"column:created_at;autoCreateTime" json:"createdAt"`
	UpdatedAt   time.Time              `gorm:"column:updated_at;autoUpdateTime" json:"updatedAt"`
	Markers     []markers.Marker       `gorm:"-" json:"markers"`

	Executions []*RunExecution `gorm:"foreignKey:RunID;references:ID" json:"executions,omitempty"`
	Suites     []*Suite        `gorm:"foreignKey:RunID;references:ID" json:"suites,omitempty"`
	Tests      []*Test         `gorm:"foreignKey:RunID;references:ID" json:"tests,omitempty"`
}

func (TestRun) TableName() string {
	return "runs"
}

type RunMarker struct {
	ID    int64   `gorm:"primaryKey;autoIncrement" json:"-"`
	RunID string  `gorm:"type:text;not null;index:idx_run_markers_run_id" json:"-"`
	Key   string  `gorm:"type:text;not null"`
	Value string  `gorm:"type:text;not null;default:''"`
	Run   TestRun `gorm:"foreignKey:RunID;references:ID;constraint:OnDelete:CASCADE" json:"-"`
}

func (RunMarker) TableName() string {
	return "run_markers"
}

// RunExecution maps to the PostgreSQL run_executions table and captures
// execution-scoped state beneath a logical run.
type RunExecution struct {
	ID                 string                 `gorm:"column:id;type:text;primaryKey" json:"id"`
	RunID              string                 `gorm:"column:run_id;type:text;not null;primaryKey;index:idx_run_executions_run_status,priority:1" json:"runId"`
	Name               string                 `gorm:"column:name;type:text" json:"name,omitempty"`
	Status             string                 `gorm:"column:status;type:text;index:idx_run_executions_run_status,priority:2" json:"status,omitempty"`
	IsShard            bool                   `gorm:"column:is_shard" json:"isShard,omitempty"`
	ShardIndex         *int32                 `gorm:"column:shard_index" json:"shardIndex,omitempty"`
	ShardCountExpected *int32                 `gorm:"column:shard_total" json:"shardCountExpected,omitempty"`
	Metadata           map[string]interface{} `gorm:"column:metadata;type:jsonb;serializer:json" json:"metadata,omitempty"`
	StartTime          *time.Time             `gorm:"column:started_at;index:idx_run_executions_started_at" json:"startTime,omitempty"`
	EndTime            *time.Time             `gorm:"column:finished_at" json:"endTime,omitempty"`
	Duration           *int64                 `gorm:"column:duration" json:"duration,omitempty"`
	CreatedAt          time.Time              `gorm:"column:created_at;autoCreateTime" json:"createdAt"`
	UpdatedAt          time.Time              `gorm:"column:updated_at;autoUpdateTime" json:"updatedAt"`
}

func (RunExecution) TableName() string {
	return "run_executions"
}

// Suite maps to the PostgreSQL suites table.
type Suite struct {
	ID              string                 `gorm:"column:id;type:text;primaryKey" json:"id"`
	RunID           string                 `gorm:"column:run_id;primaryKey;type:text;not null;index:idx_suites_run_id;index:idx_suites_run_status,priority:1;index:idx_suites_run_external_suite_id,priority:1" json:"runId,omitempty"`
	ExternalSuiteID string                 `gorm:"column:external_suite_id;type:text;index:idx_suites_run_external_suite_id,priority:2" json:"externalSuiteId,omitempty"`
	ParentSuiteID   *string                `gorm:"column:parent_suite_id;type:text" json:"parentSuiteId,omitempty"`
	Name            string                 `gorm:"column:name;type:text" json:"name,omitempty"`
	Description     string                 `gorm:"column:description;type:text" json:"description,omitempty"`
	Status          string                 `gorm:"column:status;type:text;index:idx_suites_run_status,priority:2" json:"status,omitempty"`
	Metadata        map[string]interface{} `gorm:"column:metadata;type:jsonb;serializer:json" json:"metadata,omitempty"`
	Duration        *int64                 `gorm:"column:duration" json:"duration,omitempty"`
	Location        string                 `gorm:"column:location;type:text" json:"location,omitempty"`
	Type            string                 `gorm:"column:type;type:text" json:"type,omitempty"`
	TestSuiteSpecID string                 `gorm:"column:test_suite_spec_id;type:text" json:"testSuiteSpecId,omitempty"`
	InitiatedBy     string                 `gorm:"column:initiated_by;type:text" json:"initiatedBy,omitempty"`
	ProjectName     string                 `gorm:"column:project_name;type:text" json:"projectName,omitempty"`
	Author          string                 `gorm:"column:author;type:text" json:"author,omitempty"`
	Owner           string                 `gorm:"column:owner;type:text" json:"owner,omitempty"`
	TestCaseIDs     []string               `gorm:"column:test_case_ids;type:jsonb;serializer:json" json:"testCaseIds,omitempty"`
	SubSuiteIDs     []string               `gorm:"column:sub_suite_ids;type:jsonb;serializer:json" json:"subSuiteIds,omitempty"`
	Tags            []string               `gorm:"column:tags;type:jsonb;serializer:json" json:"tags,omitempty"`
	StartTime       *time.Time             `gorm:"column:started_at" json:"startTime,omitempty"`
	EndTime         *time.Time             `gorm:"column:finished_at" json:"endTime,omitempty"`
	CreatedAt       time.Time              `gorm:"column:created_at;autoCreateTime" json:"createdAt"`
	UpdatedAt       time.Time              `gorm:"column:updated_at;autoUpdateTime" json:"updatedAt"`

	Suites []*Suite `gorm:"foreignKey:ParentSuiteID,RunID;references:ID,RunID" json:"suites,omitempty"`
	Tests  []*Test  `gorm:"foreignKey:SuiteID,RunID;references:ID,RunID" json:"tests,omitempty"`
}

func (Suite) TableName() string {
	return "suites"
}

// Test maps to the PostgreSQL tests table.
type Test struct {
	ID                string                 `gorm:"column:id;type:text;primaryKey" json:"id"`
	RunID             string                 `gorm:"column:run_id;primaryKey;type:text;not null;index:idx_tests_run_id;index:idx_tests_run_external_test_id,priority:1" json:"runId,omitempty"`
	ExternalTestID    string                 `gorm:"column:external_test_id;type:text;index:idx_tests_suite_external_test_id,priority:2;index:idx_tests_run_external_test_id,priority:2" json:"externalTestId,omitempty"`
	SuiteID           *string                `gorm:"column:suite_id;type:text;not null;index:idx_tests_suite_status,priority:1;index:idx_tests_suite_external_test_id,priority:1" json:"suiteId,omitempty"`
	Name              string                 `gorm:"column:name;type:text" json:"name,omitempty"`
	Title             string                 `gorm:"column:title;type:text" json:"title,omitempty"`
	Description       string                 `gorm:"column:description;type:text" json:"description,omitempty"`
	Status            string                 `gorm:"column:status;type:text;index:idx_tests_suite_status,priority:2" json:"status,omitempty"`
	StartTime         *time.Time             `gorm:"column:started_at" json:"startTime,omitempty"`
	EndTime           *time.Time             `gorm:"column:finished_at" json:"endTime,omitempty"`
	Duration          *int64                 `gorm:"column:duration" json:"duration,omitempty"`
	Metadata          map[string]interface{} `gorm:"column:metadata;type:jsonb;serializer:json" json:"metadata,omitempty"`
	Tags              []string               `gorm:"column:tags;type:jsonb;serializer:json" json:"tags,omitempty"`
	Location          string                 `gorm:"column:location;type:text" json:"location,omitempty"`
	RetryCount        *int32                 `gorm:"column:retry_count" json:"retryCount,omitempty"`
	RetryIndex        *int32                 `gorm:"column:retry_index" json:"retryIndex,omitempty"`
	LatestExecutionID string                 `gorm:"-" json:"latestExecutionId,omitempty"`
	Timeout           *int32                 `gorm:"column:timeout" json:"timeout,omitempty"`
	CreatedAt         time.Time              `gorm:"column:created_at;autoCreateTime" json:"createdAt"`
	UpdatedAt         time.Time              `gorm:"column:updated_at;autoUpdateTime" json:"updatedAt"`

	Attempts []TestAttempt `gorm:"foreignKey:TestID,RunID;references:ID,RunID" json:"attempts,omitempty"`
}

func (Test) TableName() string {
	return "tests"
}

// TestAttempt maps to PostgreSQL test_attempts.
// Steps are stored on the attempt row as requested.
type TestAttempt struct {
	ID             string                   `gorm:"column:id;type:text;primaryKey" json:"id"`
	RunID          string                   `gorm:"column:run_id;type:text;not null;index:idx_attempts_run_id;uniqueIndex:ux_attempts_run_test_execution_attempt_index,priority:1" json:"runId,omitempty"`
	ExecutionID    string                   `gorm:"column:execution_id;type:text;not null;default:'';index:idx_attempts_execution_id;uniqueIndex:ux_attempts_run_test_execution_attempt_index,priority:3" json:"executionId,omitempty"`
	TestID         string                   `gorm:"column:test_id;type:text;not null;index:idx_attempts_test_attempt,priority:1;uniqueIndex:ux_attempts_run_test_execution_attempt_index,priority:2" json:"testId"`
	AttemptIndex   int32                    `gorm:"column:attempt_index;not null;index:idx_attempts_test_attempt,priority:2;uniqueIndex:ux_attempts_run_test_execution_attempt_index,priority:4" json:"attemptIndex"`
	Status         string                   `gorm:"column:status;type:text;index:idx_attempts_status_finished_at,priority:1" json:"status,omitempty"`
	ExpectedStatus string                   `gorm:"column:expected_status;type:text" json:"expectedStatus,omitempty"`
	Outcome        string                   `gorm:"column:outcome;type:text" json:"outcome,omitempty"`
	StartTime      *time.Time               `gorm:"column:started_at" json:"startTime,omitempty"`
	EndTime        *time.Time               `gorm:"column:finished_at;index:idx_attempts_status_finished_at,priority:2" json:"endTime,omitempty"`
	Duration       *int64                   `gorm:"column:duration" json:"duration,omitempty"`
	Steps          *Step                    `gorm:"column:steps;type:jsonb" json:"steps,omitempty"`
	StepsCount     int32                    `gorm:"column:steps_count" json:"stepsCount,omitempty"`
	Metadata       map[string]interface{}   `gorm:"column:metadata;type:jsonb;serializer:json" json:"metadata,omitempty"`
	Attachments    []map[string]interface{} `gorm:"column:attachments;type:jsonb;serializer:json" json:"attachments,omitempty"`
	ErrorMessage   string                   `gorm:"column:error_message;type:text" json:"errorMessage,omitempty"`
	StackTrace     string                   `gorm:"column:stack_trace;type:text" json:"stackTrace,omitempty"`
	ErrorList      []string                 `gorm:"column:error_list;type:jsonb;serializer:json" json:"errorList,omitempty"`
	Failures       []*TestFailureDocument   `gorm:"column:failures;type:jsonb;serializer:json" json:"failures,omitempty"`
	Errors         []*TestErrorDocument     `gorm:"column:errors;type:jsonb;serializer:json" json:"errors,omitempty"`
	StdOut         []*OutputDocument        `gorm:"column:stdout;type:jsonb;serializer:json" json:"stdout,omitempty"`
	StdErr         []*OutputDocument        `gorm:"column:stderr;type:jsonb;serializer:json" json:"stderr,omitempty"`
	CreatedAt      time.Time                `gorm:"column:created_at;autoCreateTime" json:"createdAt"`
	UpdatedAt      time.Time                `gorm:"column:updated_at;autoUpdateTime" json:"updatedAt"`

	AttachmentsRows []Attachment `gorm:"foreignKey:TestAttemptID;references:ID" json:"attachmentsRows,omitempty"`
}

func (TestAttempt) TableName() string {
	return "test_attempts"
}

// Attachment maps to PostgreSQL attachments metadata.
type Attachment struct {
	ID            string     `gorm:"column:id;type:text;primaryKey" json:"id"`
	RunID         string     `gorm:"column:run_id;type:text;not null;index:idx_attachments_run" json:"runId"`
	TestID        string     `gorm:"column:test_id;type:text;not null;index:idx_attachments_test" json:"testId"`
	TestAttemptID string     `gorm:"column:test_attempt_id;type:text;not null;index:idx_attachments_attempt" json:"testAttemptId"`
	StepID        *string    `gorm:"column:step_id;type:text" json:"stepId,omitempty"`
	Kind          string     `gorm:"column:kind;type:text" json:"kind,omitempty"`
	Name          string     `gorm:"column:name;type:text" json:"name,omitempty"`
	ContentType   string     `gorm:"column:content_type;type:text" json:"contentType,omitempty"`
	SizeBytes     int64      `gorm:"column:size_bytes" json:"sizeBytes,omitempty"`
	StorageKey    string     `gorm:"column:storage_key;type:text" json:"storageKey,omitempty"`
	Checksum      string     `gorm:"column:checksum;type:text" json:"checksum,omitempty"`
	CreatedAt     time.Time  `gorm:"column:created_at;autoCreateTime;index:idx_attachments_created_at" json:"createdAt"`
	DeletedAt     *time.Time `gorm:"column:deleted_at" json:"deletedAt,omitempty"`
}

func (Attachment) TableName() string {
	return "attachments"
}

type RunStat struct {
	RunID       string    `gorm:"column:run_id;type:text;primaryKey" json:"runId"`
	Name        string    `gorm:"column:name;type:text" json:"name"`
	Total       int32     `gorm:"column:total" json:"total"`
	Passed      int32     `gorm:"column:passed" json:"passed"`
	Failed      int32     `gorm:"column:failed" json:"failed"`
	Flaky       int32     `gorm:"column:flaky" json:"flaky"`
	Skipped     int32     `gorm:"column:skipped" json:"skipped"`
	Broken      int32     `gorm:"column:broken" json:"broken"`
	TimedOut    int32     `gorm:"column:timedout" json:"timedOut"`
	Interrupted int32     `gorm:"column:interrupted" json:"interrupted"`
	Unknown     int32     `gorm:"column:unknown" json:"unknown"`
	NotRun      int32     `gorm:"column:not_run" json:"notRun"`
	Running     int32     `gorm:"column:running" json:"running"`
	Duration    int64     `gorm:"column:duration" json:"duration"`
	CreatedAt   time.Time `gorm:"column:created_at;autoCreateTime" json:"createdAt"`
	UpdatedAt   time.Time `gorm:"column:updated_at;autoUpdateTime" json:"updatedAt"`
	// Canonical (read-path) outcome counts for metrics, maintained by the PostgreSQL recompute;
	// nil until computed. CanonicalFinishedAt is the runs.finished_at they were computed against.
	CanonicalExecuted   *int32     `gorm:"column:canonical_executed" json:"-"`
	CanonicalPassed     *int32     `gorm:"column:canonical_passed" json:"-"`
	CanonicalFlaky      *int32     `gorm:"column:canonical_flaky" json:"-"`
	CanonicalFailed     *int32     `gorm:"column:canonical_failed" json:"-"`
	CanonicalBroken     *int32     `gorm:"column:canonical_broken" json:"-"`
	CanonicalTimedOut   *int32     `gorm:"column:canonical_timedout" json:"-"`
	CanonicalFinishedAt *time.Time `gorm:"column:canonical_finished_at" json:"-"`
}

func (RunStat) TableName() string {
	return "run_stats"
}

// RunEndBarrier maps to the PostgreSQL run_end_barriers table: the per-(run, execution) barrier that
// finalizes run.end once the marker of every partition has arrived. Payload is the protojson of the
// run.end event, kept so that a sweeper can finalize a barrier whose markers did not all arrive.
type RunEndBarrier struct {
	RunID              string     `gorm:"column:run_id;type:text;primaryKey" json:"runId"`
	ExecutionID        string     `gorm:"column:execution_id;type:text;primaryKey" json:"executionId"`
	PartitionsExpected int        `gorm:"column:partitions_expected;not null" json:"partitionsExpected"`
	FirstMarkerAt      time.Time  `gorm:"column:first_marker_at;not null;index:idx_run_end_barriers_open,where:finalized_at IS NULL" json:"firstMarkerAt"`
	Payload            string     `gorm:"column:payload;type:jsonb;not null" json:"-"`
	FinalizedAt        *time.Time `gorm:"column:finalized_at" json:"finalizedAt,omitempty"`
	Partial            bool       `gorm:"column:partial;not null;default:false" json:"partial"`
}

func (RunEndBarrier) TableName() string {
	return "run_end_barriers"
}

// RunEndBarrierArrival maps to run_end_barrier_arrivals: one row per partition whose run.end marker
// was handled.
type RunEndBarrierArrival struct {
	RunID       string    `gorm:"column:run_id;type:text;primaryKey" json:"runId"`
	ExecutionID string    `gorm:"column:execution_id;type:text;primaryKey" json:"executionId"`
	Partition   int       `gorm:"column:partition;primaryKey;autoIncrement:false" json:"partition"`
	ArrivedAt   time.Time `gorm:"column:arrived_at;not null" json:"arrivedAt"`
}

func (RunEndBarrierArrival) TableName() string {
	return "run_end_barrier_arrivals"
}

// SavedFilter maps to saved_filters: a named, reusable OQL search query.
type SavedFilter struct {
	ID        string    `gorm:"column:id;type:text;primaryKey" json:"id"`
	Name      *string   `gorm:"column:name;type:text" json:"name"`
	Scope     string    `gorm:"column:scope;type:text;not null" json:"scope"`
	OQL       string    `gorm:"column:oql;type:text;not null" json:"oql"`
	CreatedAt time.Time `gorm:"column:created_at;not null;index:idx_saved_filters_created_at,sort:desc" json:"createdAt"`
	UpdatedAt time.Time `gorm:"column:updated_at;not null" json:"updatedAt"`
}

func (SavedFilter) TableName() string {
	return "saved_filters"
}

// Project maps to projects: an organizational vessel for Metrics. Nesting is organizational only.
type Project struct {
	ID          string    `gorm:"column:id;type:text;primaryKey" json:"id"`
	ParentID    *string   `gorm:"column:parent_id;type:text;index:idx_projects_parent,priority:1" json:"parentId"`
	Name        string    `gorm:"column:name;type:text;not null;index:idx_projects_parent,priority:2" json:"name"`
	Description *string   `gorm:"column:description;type:text" json:"description"`
	Favorite    bool      `gorm:"column:favorite;not null;default:false" json:"favorite"`
	CreatedAt   time.Time `gorm:"column:created_at;not null" json:"createdAt"`
	UpdatedAt   time.Time `gorm:"column:updated_at;not null" json:"updatedAt"`
}

func (Project) TableName() string {
	return "projects"
}

// Metric maps to metrics: one predefined Metric Type measured over the population of one saved
// Filter. CalculationRevision increments whenever a calculation-affecting field changes.
type Metric struct {
	ID                  string    `gorm:"column:id;type:text;primaryKey" json:"id"`
	ProjectID           string    `gorm:"column:project_id;type:text;not null;index:idx_metrics_project,priority:1" json:"projectId"`
	FilterID            string    `gorm:"column:filter_id;type:text;not null;index:idx_metrics_filter" json:"filterId"`
	Type                string    `gorm:"column:type;type:text;not null" json:"type"`
	Name                string    `gorm:"column:name;type:text;not null" json:"name"`
	Description         *string   `gorm:"column:description;type:text" json:"description"`
	CalculationRevision int       `gorm:"column:calculation_revision;not null;default:1" json:"calculationRevision"`
	SortOrder           int       `gorm:"column:sort_order;not null;default:0;index:idx_metrics_project,priority:2" json:"sortOrder"`
	CreatedAt           time.Time `gorm:"column:created_at;not null" json:"createdAt"`
	UpdatedAt           time.Time `gorm:"column:updated_at;not null" json:"updatedAt"`
}

func (Metric) TableName() string {
	return "metrics"
}

// MetricThresholdVersion maps to metric_threshold_versions: an immutable threshold policy.
type MetricThresholdVersion struct {
	ID            string    `gorm:"column:id;type:text;primaryKey" json:"id"`
	MetricID      string    `gorm:"column:metric_id;type:text;not null;uniqueIndex:metric_threshold_versions_sequence,priority:1" json:"metricId"`
	Sequence      int       `gorm:"column:sequence;not null;uniqueIndex:metric_threshold_versions_sequence,priority:2" json:"sequence"`
	EffectiveFrom time.Time `gorm:"column:effective_from;not null" json:"effectiveFrom"`
	Disabled      bool      `gorm:"column:disabled;not null;default:false" json:"disabled"`
	Direction     *string   `gorm:"column:direction;type:text" json:"direction"`
	CutoffA       *float64  `gorm:"column:cutoff_a" json:"a"`
	CutoffB       *float64  `gorm:"column:cutoff_b" json:"b"`
	CutoffC       *float64  `gorm:"column:cutoff_c" json:"c"`
	CreatedAt     time.Time `gorm:"column:created_at;not null" json:"createdAt"`
}

func (MetricThresholdVersion) TableName() string {
	return "metric_threshold_versions"
}

// MetricResult maps to metric_results: a disposable cached calculation written only by Query.
type MetricResult struct {
	CacheKey       string    `gorm:"column:cache_key;type:text;primaryKey"`
	MetricID       string    `gorm:"column:metric_id;type:text;not null;index:idx_metric_results_metric,priority:1"`
	Identity       []byte    `gorm:"column:identity;type:jsonb;not null"`
	Payload        []byte    `gorm:"column:payload;type:jsonb;not null"`
	CalculatedAt   time.Time `gorm:"column:calculated_at;not null"`
	FreshUntil     time.Time `gorm:"column:fresh_until;not null"`
	UsableUntil    time.Time `gorm:"column:usable_until;not null;index:idx_metric_results_usable_until"`
	LastAccessedAt time.Time `gorm:"column:last_accessed_at;not null;index:idx_metric_results_metric,priority:2,sort:desc"`
}

func (MetricResult) TableName() string {
	return "metric_results"
}

// ModelsForMigration lists models in schema creation order.
func ModelsForMigration() []interface{} {
	return []interface{}{
		&TestRun{},
		&RunMarker{},
		&RunExecution{},
		&Suite{},
		&Test{},
		&TestAttempt{},
		&Attachment{},
		&RunStat{},
		&RunEndBarrier{},
		&RunEndBarrierArrival{},
		&SavedFilter{},
		&Project{},
		&Metric{},
		&MetricThresholdVersion{},
		&MetricResult{},
	}
}

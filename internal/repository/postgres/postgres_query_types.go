package postgres

import "time"

type ListRunsFilter struct {
	RunID       string
	Status      string
	ProjectName string
	MarkerKey   string
	MarkerValue *string
	// UpdatedSince bounds run-stat listings to runs with recent activity.
	UpdatedSince *time.Time
	// ExcludeStatus filters run-stat listings by persisted run status.
	ExcludeStatus string
}

type TestTrendItem struct {
	TestID    string     `json:"testId"`
	RunID     string     `json:"runId"`
	Status    string     `json:"status"`
	Duration  *int64     `json:"duration,omitempty"`
	StartTime *time.Time `json:"startTime,omitempty"`
	EndTime   *time.Time `json:"endTime,omitempty"`
	CreatedAt time.Time  `json:"createdAt"`
}

type MarkerInfo struct {
	Key   string `json:"key"`
	Value string `json:"value"`
	Count int64  `json:"count"`
}

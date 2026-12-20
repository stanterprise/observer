package search

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"gorm.io/gorm"
)

const (
	searchTimeout         = 5 * time.Second
	MaximumResponseBytes  = 1 << 20
	maxSummaryTextBytes   = 64 << 10
	maxMarkerTextBytes    = 64 << 10
	maxMarkerPairsPerPage = 2048
)

type Engine struct {
	db *gorm.DB
}

func NewEngine(db *gorm.DB) *Engine {
	return &Engine{db: db}
}

type runPageRow struct {
	ID        string     `gorm:"column:id"`
	IDBytes   int64      `gorm:"column:id_bytes"`
	NameBytes int64      `gorm:"column:name_bytes"`
	Status    string     `gorm:"column:status"`
	StartTime *time.Time `gorm:"column:started_at"`
	CreatedAt time.Time  `gorm:"column:created_at"`
	UpdatedAt time.Time  `gorm:"column:updated_at"`
}

type runStatisticsRow struct {
	RunID       string `gorm:"column:run_id"`
	Total       int32  `gorm:"column:total"`
	Passed      int32  `gorm:"column:passed"`
	Failed      int32  `gorm:"column:failed"`
	Flaky       int32  `gorm:"column:flaky"`
	Skipped     int32  `gorm:"column:skipped"`
	Broken      int32  `gorm:"column:broken"`
	TimedOut    int32  `gorm:"column:timedout"`
	Interrupted int32  `gorm:"column:interrupted"`
	Unknown     int32  `gorm:"column:unknown"`
	NotRun      int32  `gorm:"column:not_run"`
	Running     int32  `gorm:"column:running"`
	Duration    int64  `gorm:"column:duration"`
}

type runNameRow struct {
	ID   string `gorm:"column:id"`
	Name string `gorm:"column:name"`
}

type markerUsage struct {
	RunID string `gorm:"column:run_id"`
	Count int64  `gorm:"column:marker_count"`
	Bytes int64  `gorm:"column:marker_bytes"`
}

func (e *Engine) Search(ctx context.Context, request Request, constraints Constraints) (Response, error) {
	if e == nil || e.db == nil {
		return Response{}, ErrDatabaseRequired
	}
	asOf := time.Now().UTC()
	if request.AsOf != "" {
		parsed, parseErr := time.Parse(time.RFC3339Nano, request.AsOf)
		if parseErr != nil {
			return Response{}, queryError("invalid_as_of", "asOf must be an RFC3339 timestamp with an explicit UTC offset", nil)
		}
		asOf = parsed.UTC()
	}
	query, oqlSort, oqlLimit, relative, err := requestQuery(request, asOf)
	if err != nil {
		return Response{}, err
	}
	query, err = Validate(query)
	if err != nil {
		return Response{}, err
	}
	if oqlSort != nil && len(request.Sort) > 0 {
		return Response{}, queryError("ambiguous_input", "provide ORDER BY in OQL or sort in the request, not both", nil)
	}
	if constraints.Predicate != nil {
		normalized, validateErr := Validate(&Query{Version: QueryVersion, Scope: query.Scope, Predicate: constraints.Predicate})
		if validateErr != nil {
			return Response{}, fmt.Errorf("invalid trusted search constraint: %w", validateErr)
		}
		constraints.Predicate = normalized.Predicate
	}
	requestSort := request.Sort
	if oqlSort != nil {
		requestSort = oqlSort
	}
	sort, err := normalizeSort(requestSort)
	if err != nil {
		return Response{}, err
	}
	limit, err := pageLimit(request.Page)
	if err != nil {
		return Response{}, err
	}
	fingerprint, err := fingerprint(query, sort, oqlLimit, constraints)
	if err != nil {
		return Response{}, err
	}
	var after *cursor
	if request.Page != nil && request.Page.Cursor != "" {
		after, err = decodeCursor(request.Page.Cursor, fingerprint, hasStartTimeSort(sort))
		if err != nil {
			return Response{}, err
		}
	}
	seen := 0
	if after != nil {
		seen = after.Seen
	}
	if oqlLimit != nil && seen >= *oqlLimit {
		return Response{Runs: []RunSummary{}, Pagination: PageInfo{Limit: limit}, AsOf: asOfResponse(relative, asOf)}, nil
	}
	fetchLimit := limit
	if oqlLimit != nil && fetchLimit > *oqlLimit-seen {
		fetchLimit = *oqlLimit - seen
	}

	searchCtx, cancel := context.WithTimeout(ctx, searchTimeout)
	defer cancel()
	pageRows, err := e.fetchPage(searchCtx, query.Predicate, constraints.Predicate, sort, after, fetchLimit)
	if err != nil {
		if searchCtx.Err() != nil {
			return Response{}, searchCtx.Err()
		}
		return Response{}, err
	}

	hasMore := len(pageRows) > fetchLimit && (oqlLimit == nil || seen+fetchLimit < *oqlLimit)
	if len(pageRows) > fetchLimit {
		pageRows = pageRows[:fetchLimit]
	}
	if len(pageRows) == 0 {
		return Response{Runs: []RunSummary{}, Pagination: PageInfo{Limit: fetchLimit}, AsOf: asOfResponse(relative, asOf)}, nil
	}

	runIDs := make([]string, len(pageRows))
	var summaryTextBytes int64
	for i, row := range pageRows {
		if row.IDBytes > 1024 || len(row.ID) > 1024 {
			return Response{}, ErrResponseTooLarge
		}
		summaryTextBytes += row.IDBytes + row.NameBytes
		runIDs[i] = row.ID
	}
	if summaryTextBytes > maxSummaryTextBytes {
		return Response{}, ErrResponseTooLarge
	}

	names, err := e.fetchRunNames(searchCtx, runIDs)
	if err != nil {
		if searchCtx.Err() != nil {
			return Response{}, searchCtx.Err()
		}
		return Response{}, err
	}
	markersByRun, err := e.fetchMarkers(searchCtx, runIDs)
	if err != nil {
		if searchCtx.Err() != nil {
			return Response{}, searchCtx.Err()
		}
		return Response{}, err
	}
	statisticsByRun, err := e.fetchRunStatistics(searchCtx, runIDs)
	if err != nil {
		if searchCtx.Err() != nil {
			return Response{}, searchCtx.Err()
		}
		return Response{}, err
	}

	resultRuns := make([]RunSummary, 0, len(pageRows))
	for _, row := range pageRows {
		run := RunSummary{
			ID:        row.ID,
			Name:      names[row.ID],
			Status:    row.Status,
			CreatedAt: row.CreatedAt.UTC().Format(time.RFC3339Nano),
			UpdatedAt: row.UpdatedAt.UTC().Format(time.RFC3339Nano),
			Markers:   markersByRun[row.ID],
		}
		if statistics, ok := statisticsByRun[row.ID]; ok {
			run.Statistics = &statistics
		}
		if row.StartTime != nil {
			formatted := row.StartTime.UTC().Format(time.RFC3339Nano)
			run.StartTime = &formatted
		}
		resultRuns = append(resultRuns, run)
	}

	pageInfo := PageInfo{Limit: fetchLimit, HasMore: hasMore}
	if hasMore {
		last := pageRows[len(pageRows)-1]
		pageInfo.NextCursor, err = encodeCursor(fingerprint, last.StartTime, last.ID, seen+len(pageRows))
		if err != nil {
			return Response{}, err
		}
	}
	response := Response{Runs: resultRuns, Pagination: pageInfo, AsOf: asOfResponse(relative, asOf)}
	encoded, err := json.Marshal(response)
	if err != nil {
		return Response{}, fmt.Errorf("encode search response size: %w", err)
	}
	if len(encoded)+1 > MaximumResponseBytes {
		return Response{}, ErrResponseTooLarge
	}
	return response, nil
}

func (e *Engine) fetchRunStatistics(ctx context.Context, runIDs []string) (map[string]RunStatistics, error) {
	var rows []runStatisticsRow
	if err := e.db.WithContext(ctx).
		Table("run_stats").
		Select("run_id, total, passed, failed, flaky, skipped, broken, timedout, interrupted, unknown, not_run, running, duration").
		Where("run_id IN ?", runIDs).
		Scan(&rows).Error; err != nil {
		return nil, fmt.Errorf("load run statistics for search results: %w", err)
	}
	statistics := make(map[string]RunStatistics, len(rows))
	for _, row := range rows {
		statistics[row.RunID] = RunStatistics{
			Total: row.Total, Passed: row.Passed, Failed: row.Failed, Flaky: row.Flaky,
			Skipped: row.Skipped, Broken: row.Broken, TimedOut: row.TimedOut,
			Interrupted: row.Interrupted, Unknown: row.Unknown, NotRun: row.NotRun,
			Running: row.Running, Duration: row.Duration,
		}
	}
	return statistics, nil
}

func asOfResponse(relative bool, asOf time.Time) string {
	if !relative {
		return ""
	}
	return asOf.UTC().Format(time.RFC3339Nano)
}

func requestQuery(request Request, asOf time.Time) (*Query, []Sort, *int, bool, error) {
	if request.Query != nil && request.OQL != nil {
		return nil, nil, nil, false, queryError("ambiguous_input", "provide either a structured query or OQL, not both", nil)
	}
	if request.Query != nil {
		if request.Scope != "" && request.Scope != request.Query.Scope {
			return nil, nil, nil, false, queryError("ambiguous_input", "scope must match the structured query scope", nil)
		}
		return request.Query, nil, nil, false, nil
	}
	if request.OQL == nil {
		return nil, nil, nil, false, queryError("missing_query", "provide a structured query or OQL expression", nil)
	}
	return parseOQL(request.Scope, *request.OQL, asOf)
}

func pageLimit(page *Page) (int, error) {
	if page == nil || page.Limit == nil {
		return DefaultLimit, nil
	}
	if *page.Limit < 1 || *page.Limit > MaximumLimit {
		return 0, queryError("invalid_limit", fmt.Sprintf("page limit must be between 1 and %d", MaximumLimit), nil)
	}
	return *page.Limit, nil
}

func normalizeSort(input []Sort) ([]Sort, error) {
	if len(input) == 0 {
		return []Sort{{Field: "startedAt", Direction: "desc"}, {Field: "id", Direction: "asc"}}, nil
	}
	if len(input) > 2 {
		return nil, queryError("invalid_sort", "sort supports startedAt and an optional id tie-breaker", nil)
	}
	sort := make([]Sort, len(input))
	for i, item := range input {
		field := item.Field
		direction := strings.ToLower(item.Direction)
		if field != "startedAt" && field != "id" {
			return nil, queryError("invalid_sort", fmt.Sprintf("unsupported sort field %q", field), nil)
		}
		if direction != "asc" && direction != "desc" {
			return nil, queryError("invalid_sort", "sort direction must be asc or desc", nil)
		}
		sort[i] = Sort{Field: field, Direction: direction}
	}
	if len(sort) == 1 && sort[0].Field == "startedAt" {
		sort = append(sort, Sort{Field: "id", Direction: "asc"})
	}
	if sort[0].Field == "id" && len(sort) != 1 {
		return nil, queryError("invalid_sort", "id must be the final sort field", nil)
	}
	if len(sort) == 2 && (sort[0].Field != "startedAt" || sort[1].Field != "id") {
		return nil, queryError("invalid_sort", "sort supports startedAt followed by an optional id tie-breaker", nil)
	}
	return sort, nil
}

func hasStartTimeSort(sort []Sort) bool {
	return len(sort) > 0 && sort[0].Field == "startedAt"
}

func (e *Engine) fetchPage(ctx context.Context, predicate, trusted *Expression, sort []Sort, after *cursor, limit int) ([]runPageRow, error) {
	dialect := e.db.Name()
	idLength := "octet_length(id)"
	nameLength := "COALESCE(octet_length(name), 0)"
	if dialect == "sqlite" {
		idLength = "length(CAST(id AS BLOB))"
		nameLength = "COALESCE(length(CAST(name AS BLOB)), 0)"
	}
	query := e.db.WithContext(ctx).Table("runs").
		Select("SUBSTR(id, 1, 1025) AS id, " + idLength + " AS id_bytes, " + nameLength + " AS name_bytes, status, started_at, created_at, updated_at")
	if predicate != nil {
		sql, args, err := compileExpression(predicate, dialect)
		if err != nil {
			return nil, fmt.Errorf("compile search predicate: %w", err)
		}
		query = query.Where(sql, args...)
	}
	if trusted != nil {
		sql, args, err := compileExpression(trusted, dialect)
		if err != nil {
			return nil, fmt.Errorf("compile trusted search constraint: %w", err)
		}
		query = query.Where(sql, args...)
	}
	if after != nil {
		sql, args, err := afterCursorSQL(sort, after)
		if err != nil {
			return nil, err
		}
		query = query.Where(sql, args...)
	}
	for _, item := range sort {
		if item.Field == "startedAt" {
			query = query.Order("runs.started_at " + strings.ToUpper(item.Direction) + " NULLS LAST")
			continue
		}
		query = query.Order("runs.id " + strings.ToUpper(item.Direction))
	}
	var rows []runPageRow
	if err := query.Limit(limit + 1).Scan(&rows).Error; err != nil {
		return nil, fmt.Errorf("execute run search: %w", err)
	}
	return rows, nil
}

func afterCursorSQL(sort []Sort, after *cursor) (string, []any, error) {
	if len(sort) == 1 && sort[0].Field == "id" {
		operator := ">"
		if sort[0].Direction == "desc" {
			operator = "<"
		}
		return "runs.id " + operator + " ?", []any{after.ID}, nil
	}
	if len(sort) != 2 || sort[0].Field != "startedAt" || sort[1].Field != "id" {
		return "", nil, fmt.Errorf("unsupported cursor sort")
	}
	idOperator := ">"
	if sort[1].Direction == "desc" {
		idOperator = "<"
	}
	if after.StartedAt == nil {
		return "runs.started_at IS NULL AND runs.id " + idOperator + " ?", []any{after.ID}, nil
	}
	startOperator := ">"
	if sort[0].Direction == "desc" {
		startOperator = "<"
	}
	startedAt, err := time.Parse(time.RFC3339Nano, *after.StartedAt)
	if err != nil {
		return "", nil, ErrInvalidCursor
	}
	return "(runs.started_at " + startOperator + " ? OR runs.started_at IS NULL OR (runs.started_at = ? AND runs.id " + idOperator + " ?))",
		[]any{startedAt, startedAt, after.ID}, nil
}

func (e *Engine) fetchRunNames(ctx context.Context, runIDs []string) (map[string]string, error) {
	names := make(map[string]string, len(runIDs))
	var rows []runNameRow
	if err := e.db.WithContext(ctx).Table("runs").Select("id, name").Where("id IN ?", runIDs).Scan(&rows).Error; err != nil {
		return nil, fmt.Errorf("load run search summaries: %w", err)
	}
	for _, row := range rows {
		names[row.ID] = row.Name
	}
	return names, nil
}

func (e *Engine) fetchMarkers(ctx context.Context, runIDs []string) (map[string][]MarkerSummary, error) {
	bytesExpression := "SUM(octet_length(key) + octet_length(value))"
	if e.db.Name() == "sqlite" {
		bytesExpression = "SUM(length(CAST(key AS BLOB)) + length(CAST(value AS BLOB)))"
	}
	var usage []markerUsage
	if err := e.db.WithContext(ctx).Table("run_markers").
		Select("run_id, COUNT(*) AS marker_count, COALESCE("+bytesExpression+", 0) AS marker_bytes").
		Where("run_id IN ?", runIDs).Group("run_id").Scan(&usage).Error; err != nil {
		return nil, fmt.Errorf("check marker search result size: %w", err)
	}
	markerCount, markerBytes := int64(0), int64(0)
	for _, item := range usage {
		markerCount += item.Count
		markerBytes += item.Bytes
	}
	if markerCount > maxMarkerPairsPerPage || markerBytes > maxMarkerTextBytes {
		return nil, ErrResponseTooLarge
	}

	result := make(map[string][]MarkerSummary, len(runIDs))
	for _, id := range runIDs {
		result[id] = []MarkerSummary{}
	}
	var rows []struct {
		RunID string `gorm:"column:run_id"`
		Key   string `gorm:"column:key"`
		Value string `gorm:"column:value"`
	}
	if err := e.db.WithContext(ctx).Table("run_markers").
		Select("run_id, key, value").Where("run_id IN ?", runIDs).
		Order("run_id, key, value").Scan(&rows).Error; err != nil {
		return nil, fmt.Errorf("load run search markers: %w", err)
	}
	for _, row := range rows {
		result[row.RunID] = append(result[row.RunID], MarkerSummary{Key: row.Key, Value: row.Value})
	}
	return result, nil
}

func IsQueryError(err error) bool {
	var queryErr *QueryError
	return errors.As(err, &queryErr)
}

func IsTimeout(err error) bool {
	return errors.Is(err, context.DeadlineExceeded)
}

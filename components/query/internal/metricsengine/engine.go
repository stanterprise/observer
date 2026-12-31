// Package metricsengine hosts Query's Metrics Engine: it resolves a typed evaluation request into
// a population (reusing the Search parser and compiler), aggregates it in PostgreSQL, caches the
// raw result in metric_results and grades it with the pure threshold evaluator.
package metricsengine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stanterprise/observer/internal/metrics"
	"github.com/stanterprise/observer/internal/search"
	"gorm.io/gorm"
)

// Config holds the engine budgets. Zero values are replaced by DefaultConfig values.
type Config struct {
	// FreshTTL is how long a result is served without refreshing it.
	FreshTTL time.Duration
	// StaleTTL is how long after calculation a result may still be served, marked stale.
	StaleTTL time.Duration
	// StatementTimeout bounds every aggregation statement.
	StatementTimeout time.Duration
	// MaxInFlight bounds concurrent calculations (synchronous and background) per replica.
	MaxInFlight int
	// RefreshQueue bounds queued background refreshes per replica; extra requests are dropped.
	RefreshQueue int
	// ManualRefreshMinAge rate-limits explicit refreshes of a fresh result.
	ManualRefreshMinAge time.Duration
	// RetryAfter is suggested to clients when a calculation is pending or capacity is busy.
	RetryAfter time.Duration
	// MaxAnchorAge bounds client-supplied anchors so they cannot mint unbounded cache keys.
	MaxAnchorAge time.Duration
	// CleanupInterval, CleanupBatch, MaxResultsPerMetric and MaxResults bound cache storage.
	CleanupInterval     time.Duration
	CleanupBatch        int
	MaxResultsPerMetric int
	MaxResults          int
	// TouchInterval limits last_accessed_at writes on cache hits.
	TouchInterval time.Duration
}

// DefaultConfig returns the documented starting policy.
func DefaultConfig() Config {
	return Config{
		FreshTTL:            time.Hour,
		StaleTTL:            24 * time.Hour,
		StatementTimeout:    5 * time.Second,
		MaxInFlight:         2,
		RefreshQueue:        32,
		ManualRefreshMinAge: time.Minute,
		RetryAfter:          2 * time.Second,
		MaxAnchorAge:        time.Hour,
		CleanupInterval:     10 * time.Minute,
		CleanupBatch:        500,
		MaxResultsPerMetric: 50,
		MaxResults:          20000,
		TouchInterval:       time.Hour,
	}
}

func (c Config) withDefaults() Config {
	d := DefaultConfig()
	if c.FreshTTL <= 0 {
		c.FreshTTL = d.FreshTTL
	}
	if c.StaleTTL < c.FreshTTL {
		c.StaleTTL = max(d.StaleTTL, c.FreshTTL)
	}
	if c.StatementTimeout <= 0 {
		c.StatementTimeout = d.StatementTimeout
	}
	if c.MaxInFlight <= 0 {
		c.MaxInFlight = d.MaxInFlight
	}
	if c.RefreshQueue <= 0 {
		c.RefreshQueue = d.RefreshQueue
	}
	if c.ManualRefreshMinAge <= 0 {
		c.ManualRefreshMinAge = d.ManualRefreshMinAge
	}
	if c.RetryAfter <= 0 {
		c.RetryAfter = d.RetryAfter
	}
	if c.MaxAnchorAge <= 0 {
		c.MaxAnchorAge = d.MaxAnchorAge
	}
	if c.CleanupInterval <= 0 {
		c.CleanupInterval = d.CleanupInterval
	}
	if c.CleanupBatch <= 0 {
		c.CleanupBatch = d.CleanupBatch
	}
	if c.MaxResultsPerMetric <= 0 {
		c.MaxResultsPerMetric = d.MaxResultsPerMetric
	}
	if c.MaxResults <= 0 {
		c.MaxResults = d.MaxResults
	}
	if c.TouchInterval <= 0 {
		c.TouchInterval = d.TouchInterval
	}
	return c
}

// Recorder receives calculation telemetry. kind is "sync" or "refresh"; outcome is "stored",
// "reused", "locked", "timeout" or "error".
type Recorder func(ctx context.Context, kind, outcome string, duration time.Duration)

// Engine evaluates Metrics. It is safe for concurrent use.
type Engine struct {
	db       *gorm.DB
	cfg      Config
	logger   *slog.Logger
	now      func() time.Time
	record   Recorder
	slots    chan struct{}
	queue    chan job
	mu       sync.Mutex
	inflight map[string]struct{}
	failures map[string]failure
	wg       sync.WaitGroup
	cancel   context.CancelFunc
	runCtx   context.Context
}

type failure struct {
	at      time.Time
	message string
}

// job is a fully resolved calculation.
type job struct {
	definition metrics.TypeDefinition
	population search.Population
	window     metrics.Window
	identity   metrics.Identity
	key        string
	// after skips the calculation when the cache already holds a result calculated after it.
	after time.Time
}

const maximumRememberedFailures = 1024

// New creates an engine over a writable pool restricted to the result cache. Call Start to run
// background refreshes and cleanup, and Close to stop them.
func New(db *gorm.DB, cfg Config, logger *slog.Logger, record Recorder) *Engine {
	if logger == nil {
		logger = slog.Default()
	}
	if record == nil {
		record = func(context.Context, string, string, time.Duration) {}
	}
	cfg = cfg.withDefaults()
	return &Engine{
		db: db, cfg: cfg, logger: logger, now: func() time.Time { return time.Now().UTC() }, record: record,
		slots: make(chan struct{}, cfg.MaxInFlight), queue: make(chan job, cfg.RefreshQueue),
		inflight: map[string]struct{}{}, failures: map[string]failure{},
		runCtx: context.Background(),
	}
}

// Config returns the effective configuration.
func (e *Engine) Config() Config { return e.cfg }

// Start launches one background refresh worker per calculation slot and the cleanup loop.
func (e *Engine) Start(ctx context.Context) {
	e.runCtx, e.cancel = context.WithCancel(ctx)
	for range e.cfg.MaxInFlight {
		e.wg.Add(1)
		go e.refreshWorker()
	}
	e.wg.Add(1)
	go e.cleanupLoop()
}

// Close stops background work and waits for it to finish.
func (e *Engine) Close() {
	if e.cancel != nil {
		e.cancel()
	}
	e.wg.Wait()
}

// Outcome is an evaluation result with its HTTP status.
type Outcome struct {
	Status     int
	Response   *metrics.EvaluationResponse
	RetryAfter time.Duration
	// ErrorCode and Error describe request or configuration errors (Response is nil).
	ErrorCode   string
	Error       string
	Diagnostics []search.Diagnostic
}

func badRequest(code, message string) Outcome {
	return Outcome{Status: http.StatusBadRequest, ErrorCode: code, Error: message}
}

// Evaluate resolves, serves or calculates request.
func (e *Engine) Evaluate(ctx context.Context, request metrics.EvaluationRequest) Outcome {
	definition, ok := metrics.LookupType(request.Metric.Type)
	if !ok {
		return badRequest("unknown_metric_type", "unknown metric type "+request.Metric.Type)
	}
	if request.Metric.ID == "" || request.Metric.CalculationRevision < 1 {
		return badRequest("invalid_metric", "metric id and calculation revision are required")
	}
	if request.Filter.Scope != definition.Scope {
		return Outcome{Status: http.StatusConflict, ErrorCode: "invalid_metric_filter",
			Error: fmt.Sprintf("%s requires a %s Filter, but the Filter scope is %s", definition.ID, definition.Scope, request.Filter.Scope)}
	}
	now := e.now()
	anchor := metrics.AnchorAt(now)
	if request.Anchor != nil {
		requested := request.Anchor.UTC()
		if requested.After(now.Add(time.Minute)) || now.Sub(requested) > e.cfg.MaxAnchorAge {
			return badRequest("invalid_anchor", "anchor is outside the accepted range")
		}
		anchor = metrics.AnchorAt(requested)
	}
	window, err := metrics.NormalizeWindow(request.Window, anchor)
	if err != nil {
		var validation *metrics.ValidationError
		if errors.As(err, &validation) {
			return badRequest(validation.Code, validation.Message)
		}
		return badRequest("invalid_window", err.Error())
	}
	population, err := search.ParsePopulation(request.Filter.Scope, request.Filter.OQL, anchor)
	if err != nil {
		var queryErr *search.QueryError
		if errors.As(err, &queryErr) {
			return Outcome{Status: http.StatusConflict, ErrorCode: "invalid_metric_filter", Error: queryErr.Error(), Diagnostics: queryErr.Diagnostics}
		}
		return Outcome{Status: http.StatusConflict, ErrorCode: "invalid_metric_filter", Error: err.Error()}
	}
	identity := metrics.Identity{
		MetricID: request.Metric.ID, CalculationRevision: request.Metric.CalculationRevision, Type: definition.ID,
		AlgorithmVersion: definition.AlgorithmVersion, FilterScope: request.Filter.Scope, PopulationDigest: population.Digest,
		WindowStart: window.Start, WindowEnd: window.End, Cutoff: window.Cutoff, Resolution: window.Resolution,
	}
	if window.Open || population.Relative {
		identity.Anchor = &window.Anchor
	}
	thresholds := append([]metrics.ThresholdVersion(nil), request.Thresholds...)
	sort.SliceStable(thresholds, func(i, j int) bool { return thresholds[i].Sequence < thresholds[j].Sequence })
	work := job{definition: definition, population: population, window: window, identity: identity, key: identity.Key()}
	baseFor := func(window metrics.Window) metrics.EvaluationResponse {
		return metrics.EvaluationResponse{
			MetricID: request.Metric.ID, Type: definition.ID, Unit: definition.Unit, CalculationRevision: request.Metric.CalculationRevision,
			AlgorithmVersion: definition.AlgorithmVersion, Window: window, RelativeFilter: population.Relative,
			Thresholds: metrics.Segments(thresholds, window.Start, window.Cutoff),
		}
	}
	base := baseFor(window)

	cached, err := loadResult(ctx, e.db, work.key)
	if err != nil {
		return e.failed(ctx, base, err)
	}
	if cached != nil && now.Before(cached.UsableUntil) {
		result, decodeErr := cached.decode()
		if decodeErr == nil {
			return e.serveCached(ctx, base, work, work, cached, result, thresholds, request.Refresh, now)
		}
		e.logger.Warn("discarding undecodable cached metric result", "metric_id", identity.MetricID, "error", decodeErr)
	}
	if window.Preset != "" {
		previous, err := e.latestRolling(ctx, work, now)
		if err != nil {
			return e.failed(ctx, base, err)
		}
		if previous != nil {
			return e.serveCached(ctx, baseFor(previous.work.window), previous.work, work, previous.cached, previous.result, thresholds, request.Refresh, now)
		}
	}
	return e.calculateNow(ctx, base, work, thresholds)
}

// rollingResult is a cached result of the same rolling preset at an earlier anchor.
type rollingResult struct {
	work   job
	cached *cachedResult
	result metrics.Result
}

// latestRolling returns the newest usable result of work's Metric calculation and preset at an
// earlier anchor, so moving to a new anchor serves it (marked stale) instead of recalculating the
// whole window on every anchor slot; serveCached refreshes it once its fresh period has passed.
func (e *Engine) latestRolling(ctx context.Context, work job, now time.Time) (*rollingResult, error) {
	candidates, err := loadLineage(ctx, e.db, work.identity, now)
	if err != nil {
		return nil, err
	}
	for _, candidate := range candidates {
		var identity metrics.Identity
		if json.Unmarshal(candidate.Identity, &identity) != nil || identity.Anchor == nil || !identity.Anchor.Before(work.window.Anchor) {
			continue
		}
		window, err := metrics.NormalizeWindow(metrics.WindowRequest{Preset: work.window.Preset}, *identity.Anchor)
		if err != nil || !window.Start.Equal(identity.WindowStart) || !window.End.Equal(identity.WindowEnd) ||
			!window.Cutoff.Equal(identity.Cutoff) || window.Resolution != identity.Resolution || identity.Key() != candidate.CacheKey {
			continue
		}
		result, err := candidate.decode()
		if err != nil {
			continue
		}
		previous := work
		previous.window, previous.identity, previous.key = window, identity, candidate.CacheKey
		return &rollingResult{work: previous, cached: &candidate.cachedResult, result: result}, nil
	}
	return nil, nil
}

// serveCached serves cached, calculated for work. next is work itself or, when cached belongs to an
// earlier anchor, the current anchor's job; such a result is always reported stale. A background
// calculation of next is queued only once cached is past its fresh period (or on an accepted
// manual refresh), so reuse across anchors recalculates at most once per FreshTTL.
func (e *Engine) serveCached(ctx context.Context, base metrics.EvaluationResponse, work, next job, cached *cachedResult, result metrics.Result, thresholds []metrics.ThresholdVersion, refresh bool, now time.Time) Outcome {
	calculatedAt, freshUntil, usableUntil := cached.CalculatedAt.UTC(), cached.FreshUntil.UTC(), cached.UsableUntil.UTC()
	calculation := metrics.Calculation{State: metrics.CalculationReady, Freshness: metrics.FreshnessFresh,
		CalculatedAt: &calculatedAt, FreshUntil: &freshUntil, UsableUntil: &usableUntil}
	due := !now.Before(freshUntil)
	if due || next.key != work.key {
		calculation.Freshness = metrics.FreshnessStale
	}
	if due || (refresh && now.Sub(calculatedAt) >= e.cfg.ManualRefreshMinAge) {
		next.after = calculatedAt
		if e.enqueue(next) || e.isInflight(next.key) {
			calculation.State = metrics.CalculationRefreshing
		} else if failed, ok := e.failureSince(next.key, calculatedAt); ok {
			calculation.State = metrics.CalculationError
			calculation.Error = failed.message
		}
	}
	if touchErr := touchResult(ctx, e.db, work.key, now, e.cfg.TouchInterval); touchErr != nil && ctx.Err() == nil {
		e.logger.Debug("touch metric result failed", "error", touchErr)
	}
	response := base
	response.Calculation = calculation
	response.Summary, response.Series = metrics.Build(work.definition, result, thresholds, work.window)
	return Outcome{Status: http.StatusOK, Response: &response}
}

var errLocked = errors.New("calculation in progress elsewhere")

func (e *Engine) calculateNow(ctx context.Context, base metrics.EvaluationResponse, work job, thresholds []metrics.ThresholdVersion) Outcome {
	if !e.claim(work.key) {
		return e.pending(base, http.StatusAccepted, "")
	}
	defer e.release(work.key)
	select {
	case e.slots <- struct{}{}:
	default:
		return e.pending(base, http.StatusServiceUnavailable, "metric calculation capacity is busy")
	}
	result, calculatedAt, err := e.run(ctx, "sync", work)
	<-e.slots
	if errors.Is(err, errLocked) {
		return e.pending(base, http.StatusAccepted, "")
	}
	if err != nil {
		e.rememberFailure(work.key, err)
		return e.failed(ctx, base, err)
	}
	e.forgetFailure(work.key)
	freshUntil, usableUntil := calculatedAt.Add(e.cfg.FreshTTL), calculatedAt.Add(e.cfg.StaleTTL)
	response := base
	response.Calculation = metrics.Calculation{State: metrics.CalculationReady, Freshness: metrics.FreshnessFresh,
		CalculatedAt: &calculatedAt, FreshUntil: &freshUntil, UsableUntil: &usableUntil}
	response.Summary, response.Series = metrics.Build(work.definition, result, thresholds, work.window)
	return Outcome{Status: http.StatusOK, Response: &response}
}

func (e *Engine) pending(base metrics.EvaluationResponse, status int, message string) Outcome {
	response := base
	response.Calculation = metrics.Calculation{State: metrics.CalculationPending, RetryAfterSeconds: int(e.cfg.RetryAfter / time.Second), Error: message}
	return Outcome{Status: status, Response: &response, RetryAfter: e.cfg.RetryAfter}
}

func isTimeout(err error) bool {
	var pgErr *pgconn.PgError
	return errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &pgErr) && pgErr.Code == "57014")
}

func (e *Engine) failed(ctx context.Context, base metrics.EvaluationResponse, err error) Outcome {
	response := base
	status, message := http.StatusInternalServerError, "metric calculation failed"
	if isTimeout(err) {
		status, message = http.StatusGatewayTimeout, "metric calculation timed out"
	}
	if ctx.Err() == nil {
		e.logger.Warn("metric calculation failed", "metric_id", base.MetricID, "error", err)
	}
	response.Calculation = metrics.Calculation{State: metrics.CalculationError, Error: message}
	return Outcome{Status: status, Response: &response}
}

// run calculates work inside one transaction guarded by a transaction-scoped advisory lock on the
// cache key, so concurrent replicas never calculate the same key at once. The lock is released
// on commit, rollback, cancellation or connection loss.
func (e *Engine) run(ctx context.Context, kind string, work job) (metrics.Result, time.Time, error) {
	started := time.Now()
	ctx, cancel := context.WithTimeout(ctx, e.cfg.StatementTimeout+2*time.Second)
	defer cancel()
	var result metrics.Result
	var calculatedAt time.Time
	outcome := "stored"
	err := e.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var locked bool
		if err := tx.Raw(`SELECT pg_try_advisory_xact_lock(hashtextextended(?, 0))`, work.key).Scan(&locked).Error; err != nil {
			return err
		}
		if !locked {
			return errLocked
		}
		now := e.now()
		cached, err := loadResult(ctx, tx, work.key)
		if err != nil {
			return err
		}
		if cached != nil && now.Before(cached.FreshUntil) && cached.CalculatedAt.After(work.after) {
			if decoded, decodeErr := cached.decode(); decodeErr == nil {
				result, calculatedAt, outcome = decoded, cached.CalculatedAt.UTC(), "reused"
				return nil
			}
		}
		if err := tx.Exec(statementTimeoutSQL(e.cfg.StatementTimeout)).Error; err != nil {
			return err
		}
		result, err = calculate(ctx, tx, work.definition, work.population, work.window)
		if err != nil {
			return err
		}
		calculatedAt = e.now().Truncate(time.Microsecond)
		_, err = storeResult(ctx, tx, work.key, work.identity, result, calculatedAt, e.cfg.FreshTTL, e.cfg.StaleTTL)
		return err
	})
	switch {
	case errors.Is(err, errLocked):
		outcome = "locked"
	case err != nil && isTimeout(err):
		outcome = "timeout"
	case err != nil:
		outcome = "error"
	}
	e.record(context.WithoutCancel(ctx), kind, outcome, time.Since(started))
	return result, calculatedAt, err
}

func (e *Engine) claim(key string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	if _, busy := e.inflight[key]; busy {
		return false
	}
	e.inflight[key] = struct{}{}
	return true
}

func (e *Engine) release(key string) {
	e.mu.Lock()
	delete(e.inflight, key)
	e.mu.Unlock()
}

func (e *Engine) isInflight(key string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	_, busy := e.inflight[key]
	return busy
}

func (e *Engine) rememberFailure(key string, err error) {
	message := "metric calculation failed"
	if isTimeout(err) {
		message = "metric calculation timed out"
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if len(e.failures) >= maximumRememberedFailures {
		for existing := range e.failures {
			delete(e.failures, existing)
			break
		}
	}
	e.failures[key] = failure{at: e.now(), message: message}
}

func (e *Engine) forgetFailure(key string) {
	e.mu.Lock()
	delete(e.failures, key)
	e.mu.Unlock()
}

func (e *Engine) failureSince(key string, since time.Time) (failure, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	failed, ok := e.failures[key]
	return failed, ok && failed.at.After(since)
}

// enqueue claims work.key and queues a background refresh; it reports whether it queued.
func (e *Engine) enqueue(work job) bool {
	if e.cancel == nil || !e.claim(work.key) {
		return false
	}
	select {
	case e.queue <- work:
		return true
	default:
		e.release(work.key)
		return false
	}
}

func (e *Engine) refreshWorker() {
	defer e.wg.Done()
	for {
		select {
		case <-e.runCtx.Done():
			return
		case work := <-e.queue:
			e.refresh(work)
		}
	}
}

func (e *Engine) refresh(work job) {
	defer e.release(work.key)
	select {
	case e.slots <- struct{}{}:
	case <-e.runCtx.Done():
		return
	}
	defer func() { <-e.slots }()
	_, _, err := e.run(e.runCtx, "refresh", work)
	switch {
	case err == nil:
		e.forgetFailure(work.key)
	case errors.Is(err, errLocked) || e.runCtx.Err() != nil:
	default:
		e.rememberFailure(work.key, err)
		e.logger.Warn("background metric refresh failed", "metric_id", work.identity.MetricID, "error", err)
	}
}

func (e *Engine) cleanupLoop() {
	defer e.wg.Done()
	ticker := time.NewTicker(e.cfg.CleanupInterval)
	defer ticker.Stop()
	for {
		select {
		case <-e.runCtx.Done():
			return
		case <-ticker.C:
			ctx, cancel := context.WithTimeout(e.runCtx, 30*time.Second)
			deleted, err := cleanup(ctx, e.db, e.now(), e.cfg.CleanupBatch, e.cfg.MaxResultsPerMetric, e.cfg.MaxResults)
			cancel()
			if err != nil && e.runCtx.Err() == nil {
				e.logger.Warn("metric result cleanup failed", "error", err)
			} else if deleted > 0 {
				e.logger.Info("metric result cleanup", "deleted", deleted)
			}
		}
	}
}

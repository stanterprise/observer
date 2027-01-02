package telemetry

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// readinessCheckTimeout bounds every readiness check.
	readinessCheckTimeout = 2 * time.Second
	// readinessCacheTTL is how long the result of the checks is reused, so
	// that probes from many sources do not multiply the load on dependencies.
	readinessCacheTTL = time.Second
	// readinessGrace is how long past its timeout the evaluation waits for a
	// check that does not honour its context before reporting it as timed out.
	readinessGrace = 250 * time.Millisecond
	// maxFailureMessage bounds a failure message in the /readyz body.
	maxFailureMessage = 256
)

// defaultReadiness holds the checks registered with AddReadinessCheck.
var defaultReadiness = newReadiness(readinessCheckTimeout, readinessCacheTTL)

// AddReadinessCheck registers a readiness check under name; /readyz answers 200
// only while every registered check returns nil. The check receives a context
// that is canceled after a short timeout (2s) and must return promptly when it
// is done; a check that panics, times out or is still running from the
// previous evaluation counts as failed. Results are cached for about a second.
//
// Registering a name again replaces its check; a nil check is ignored. Checks
// are global, so they can be registered before or after Setup.
func AddReadinessCheck(name string, check func(ctx context.Context) error) {
	defaultReadiness.add(name, check)
}

// RemoveReadinessCheck removes the check registered under name.
func RemoveReadinessCheck(name string) {
	defaultReadiness.remove(name)
}

// SetDraining makes /readyz fail immediately, regardless of the registered
// checks. Call it when graceful shutdown starts so that load balancers stop
// routing traffic while in-flight work drains. /healthz is unaffected. The
// state lasts until a Setup that starts a new instance (after Shutdown) clears
// it.
func SetDraining() {
	defaultReadiness.draining.Store(true)
}

type readinessCheck struct {
	fn func(context.Context) error
	// running is set while fn executes. A check that hangs would otherwise
	// leak one goroutine per evaluation.
	running atomic.Bool
}

func (c *readinessCheck) evaluate(timeout time.Duration) error {
	defer c.running.Store(false)
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	return callCheck(ctx, c.fn)
}

// readinessRun is an evaluation in progress, shared by concurrent probes.
type readinessRun struct {
	done     chan struct{}
	failures map[string]string
}

// readiness evaluates the registered checks.
type readiness struct {
	timeout time.Duration
	ttl     time.Duration

	draining atomic.Bool

	mu            sync.Mutex
	checks        map[string]*readinessCheck
	version       uint64 // incremented whenever the checks change
	cached        map[string]string
	cachedAt      time.Time
	cachedVersion uint64
	hasCached     bool
	inflight      *readinessRun
}

func newReadiness(timeout, ttl time.Duration) *readiness {
	return &readiness{timeout: timeout, ttl: ttl, checks: make(map[string]*readinessCheck)}
}

func (r *readiness) add(name string, fn func(context.Context) error) {
	if fn == nil {
		return
	}
	if name == "" {
		name = "unnamed"
	}
	r.mu.Lock()
	r.checks[name] = &readinessCheck{fn: fn}
	r.version++
	r.mu.Unlock()
}

func (r *readiness) remove(name string) {
	if name == "" {
		name = "unnamed"
	}
	r.mu.Lock()
	delete(r.checks, name)
	r.version++
	r.mu.Unlock()
}

// status reports the failed checks by name (empty when ready) and whether the
// process is draining.
func (r *readiness) status(ctx context.Context) (failures map[string]string, draining bool) {
	if r.draining.Load() {
		return nil, true
	}

	r.mu.Lock()
	if r.hasCached && r.cachedVersion == r.version && time.Since(r.cachedAt) < r.ttl {
		failures = r.cached
		r.mu.Unlock()
		return failures, false
	}
	if run := r.inflight; run != nil {
		r.mu.Unlock()
		select {
		case <-run.done:
			return run.failures, r.draining.Load()
		case <-ctx.Done():
			return map[string]string{"readyz": "request canceled"}, false
		}
	}
	run := &readinessRun{done: make(chan struct{})}
	r.inflight = run
	checks := make(map[string]*readinessCheck, len(r.checks))
	for name, c := range r.checks {
		checks[name] = c
	}
	version := r.version
	r.mu.Unlock()

	run.failures = r.run(checks)

	r.mu.Lock()
	r.inflight = nil
	if version == r.version {
		r.cached, r.cachedAt, r.cachedVersion, r.hasCached = run.failures, time.Now(), version, true
	}
	r.mu.Unlock()
	close(run.done)
	return run.failures, r.draining.Load()
}

// run executes the checks concurrently, each with its own timeout, and returns
// the failures by name. It never waits longer than the timeout plus a grace
// period, even for checks that ignore their context.
func (r *readiness) run(checks map[string]*readinessCheck) map[string]string {
	failures := make(map[string]string)
	if len(checks) == 0 {
		return failures
	}

	type result struct {
		name string
		err  error
	}
	results := make(chan result, len(checks))
	for name, c := range checks {
		if !c.running.CompareAndSwap(false, true) {
			results <- result{name, errors.New("previous check is still running")}
			continue
		}
		go func() {
			// Release the running flag before the next probe can observe this result.
			results <- result{name, c.evaluate(r.timeout)}
		}()
	}

	timer := time.NewTimer(r.timeout + readinessGrace)
	defer timer.Stop()
	reported := make(map[string]bool, len(checks))
	for len(reported) < len(checks) {
		select {
		case res := <-results:
			reported[res.name] = true
			if res.err != nil {
				failures[res.name] = r.describe(res.err)
			}
		case <-timer.C:
			for name := range checks {
				if !reported[name] {
					failures[name] = r.describe(context.DeadlineExceeded)
				}
			}
			return failures
		}
	}
	return failures
}

// describe turns a check error into a bounded, valid UTF-8 message.
func (r *readiness) describe(err error) string {
	if errors.Is(err, context.DeadlineExceeded) {
		return "timed out after " + r.timeout.String()
	}
	msg := err.Error()
	if len(msg) > maxFailureMessage {
		msg = strings.ToValidUTF8(msg[:maxFailureMessage], "") + "..."
	}
	return msg
}

func callCheck(ctx context.Context, fn func(context.Context) error) (err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("check panicked: %v", p)
		}
	}()
	return fn(ctx)
}

type healthResponse struct {
	Status   string            `json:"status"`
	Failures map[string]string `json:"failures,omitempty"`
}

func writeHealth(w http.ResponseWriter, code int, body healthResponse) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	// The client may already be gone; there is nothing useful to do about a
	// failed write of a health response.
	_ = json.NewEncoder(w).Encode(body)
}

// livenessHandler answers 200 for as long as the process can serve requests.
func livenessHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeHealth(w, http.StatusOK, healthResponse{Status: "ok"})
	})
}

// readinessHandler answers 200 when every readiness check passes and 503,
// with the failures in the body, otherwise.
func (r *readiness) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		failures, draining := r.status(req.Context())
		switch {
		case draining:
			writeHealth(w, http.StatusServiceUnavailable, healthResponse{Status: "draining"})
		case len(failures) > 0:
			writeHealth(w, http.StatusServiceUnavailable, healthResponse{Status: "unavailable", Failures: failures})
		default:
			writeHealth(w, http.StatusOK, healthResponse{Status: "ok"})
		}
	})
}

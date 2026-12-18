package telemetry

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"
)

// addCheck registers a readiness check for the duration of the test.
func addCheck(t *testing.T, name string, check func(context.Context) error) {
	t.Helper()
	AddReadinessCheck(name, check)
	t.Cleanup(func() { RemoveReadinessCheck(name) })
}

// resetDraining clears the draining state when the test ends.
func resetDraining(t *testing.T) {
	t.Helper()
	t.Cleanup(func() { defaultReadiness.draining.Store(false) })
}

func fail(msg string) func(context.Context) error {
	return func(context.Context) error { return errors.New(msg) }
}

func pass(context.Context) error { return nil }

// readyz requests /readyz from the HTTP server of tel and decodes the body.
func readyz(t *testing.T, tel *Telemetry) (int, healthResponse) {
	t.Helper()
	code, header, body := get(t, tel, "/readyz")
	if ct := header.Get("Content-Type"); ct != "application/json" {
		t.Errorf("/readyz Content-Type = %q, want application/json", ct)
	}
	if cc := header.Get("Cache-Control"); cc != "no-store" {
		t.Errorf("/readyz Cache-Control = %q, want no-store", cc)
	}
	var resp healthResponse
	if err := json.Unmarshal([]byte(body), &resp); err != nil {
		t.Fatalf("/readyz body %q is not JSON: %v", body, err)
	}
	return code, resp
}

func TestHealthz(t *testing.T) {
	tel := startTelemetry(t, testConfig())
	resetDraining(t)

	check := func(when string) {
		t.Helper()
		code, header, body := get(t, tel, "/healthz")
		if code != http.StatusOK {
			t.Errorf("%s: GET /healthz = %d, want 200", when, code)
		}
		if ct := header.Get("Content-Type"); ct != "application/json" {
			t.Errorf("%s: Content-Type = %q, want application/json", when, ct)
		}
		if strings.TrimSpace(body) != `{"status":"ok"}` {
			t.Errorf("%s: body = %q", when, body)
		}
	}
	check("idle")

	// Liveness does not depend on readiness: restarting a process because a
	// dependency is down, or because it is draining, would only make it worse.
	addCheck(t, "down", fail("dependency down"))
	SetDraining()
	check("draining with a failing check")
}

func TestReadyzWithoutChecks(t *testing.T) {
	tel := startTelemetry(t, testConfig())
	code, resp := readyz(t, tel)
	if code != http.StatusOK || resp.Status != "ok" || len(resp.Failures) != 0 {
		t.Errorf("GET /readyz = %d %+v, want 200 ok", code, resp)
	}
}

func TestReadyzFollowsTheChecks(t *testing.T) {
	tel := startTelemetry(t, testConfig())
	addCheck(t, "postgres", pass)
	addCheck(t, "nats", fail("connection refused"))

	code, resp := readyz(t, tel)
	if code != http.StatusServiceUnavailable || resp.Status != "unavailable" {
		t.Fatalf("GET /readyz = %d %+v, want 503 unavailable", code, resp)
	}
	if len(resp.Failures) != 1 || resp.Failures["nats"] != "connection refused" {
		t.Errorf("failures = %v, want only nats: connection refused", resp.Failures)
	}

	// The dependency comes back. Changing a check drops the cached result, so
	// readiness recovers at once rather than after the cache expires.
	AddReadinessCheck("nats", pass)
	if code, resp := readyz(t, tel); code != http.StatusOK || resp.Status != "ok" {
		t.Errorf("GET /readyz = %d %+v, want 200 ok", code, resp)
	}

	RemoveReadinessCheck("postgres")
	AddReadinessCheck("nats", fail("lost again"))
	if code, resp := readyz(t, tel); code != http.StatusServiceUnavailable || resp.Failures["nats"] != "lost again" {
		t.Errorf("GET /readyz = %d %+v, want 503 with nats failing", code, resp)
	}
	RemoveReadinessCheck("nats")
	if code, _ := readyz(t, tel); code != http.StatusOK {
		t.Errorf("GET /readyz = %d after removing every check, want 200", code)
	}
}

func TestReadyzReportsEveryFailure(t *testing.T) {
	tel := startTelemetry(t, testConfig())
	addCheck(t, "a", fail("a is down"))
	addCheck(t, "b", fail("b is down"))
	addCheck(t, "c", pass)

	code, resp := readyz(t, tel)
	if code != http.StatusServiceUnavailable {
		t.Fatalf("GET /readyz = %d, want 503", code)
	}
	if len(resp.Failures) != 2 || resp.Failures["a"] != "a is down" || resp.Failures["b"] != "b is down" {
		t.Errorf("failures = %v, want a and b", resp.Failures)
	}
}

func TestReadyzDraining(t *testing.T) {
	tel := startTelemetry(t, testConfig())
	resetDraining(t)
	addCheck(t, "ok", pass)

	if code, _ := readyz(t, tel); code != http.StatusOK { // fills the cache
		t.Fatalf("GET /readyz = %d, want 200", code)
	}
	SetDraining()
	code, resp := readyz(t, tel)
	if code != http.StatusServiceUnavailable || resp.Status != "draining" {
		t.Errorf("GET /readyz = %d %+v, want 503 draining straight away", code, resp)
	}

	// A new run of the telemetry starts ready.
	if err := tel.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	next := startTelemetry(t, testConfig())
	if code, resp := readyz(t, next); code != http.StatusOK || resp.Status != "ok" {
		t.Errorf("GET /readyz after a new Setup = %d %+v, want 200 ok", code, resp)
	}
}

func TestReadyzMethodsAndPaths(t *testing.T) {
	tel := startTelemetry(t, testConfig())
	h := tel.Handler()
	tests := []struct {
		method, path string
		want         int
	}{
		{http.MethodGet, "/readyz", http.StatusOK},
		{http.MethodHead, "/readyz", http.StatusOK},
		{http.MethodPost, "/readyz", http.StatusMethodNotAllowed},
		{http.MethodPost, "/healthz", http.StatusMethodNotAllowed},
		{http.MethodDelete, "/metrics", http.StatusMethodNotAllowed},
		{http.MethodGet, "/", http.StatusNotFound},
		{http.MethodGet, "/debug/pprof/", http.StatusNotFound},
	}
	for _, tt := range tests {
		if code, _, _ := serve(h, tt.method, tt.path); code != tt.want {
			t.Errorf("%s %s = %d, want %d", tt.method, tt.path, code, tt.want)
		}
	}
}

func TestAddReadinessCheckEdgeCases(t *testing.T) {
	tel := startTelemetry(t, testConfig())

	// A nil check is ignored rather than panicking at probe time.
	AddReadinessCheck("nil", nil)
	if code, _ := readyz(t, tel); code != http.StatusOK {
		t.Errorf("GET /readyz = %d after registering a nil check, want 200", code)
	}

	// A check without a name still shows up in the failures.
	addCheck(t, "", fail("broken"))
	code, resp := readyz(t, tel)
	if code != http.StatusServiceUnavailable || resp.Failures["unnamed"] != "broken" {
		t.Errorf("GET /readyz = %d %+v, want the unnamed check to fail", code, resp)
	}
}

func TestReadinessGlobalChecksBeforeSetup(t *testing.T) {
	// Checks registered before Setup apply to the server started later.
	addCheck(t, "early", fail("not yet"))
	tel := startTelemetry(t, testConfig())
	if code, resp := readyz(t, tel); code != http.StatusServiceUnavailable || resp.Failures["early"] != "not yet" {
		t.Errorf("GET /readyz = %d %+v, want 503", code, resp)
	}
}

func readinessStatus(t *testing.T, r *readiness) map[string]string {
	t.Helper()
	failures, draining := r.status(context.Background())
	if draining {
		t.Fatal("unexpectedly draining")
	}
	return failures
}

func TestReadinessTimeout(t *testing.T) {
	r := newReadiness(30*time.Millisecond, 0)
	r.add("slow", func(ctx context.Context) error {
		<-ctx.Done()
		return ctx.Err()
	})
	r.add("wrapped", func(ctx context.Context) error {
		<-ctx.Done()
		return errors.Join(errors.New("query"), ctx.Err())
	})
	r.add("fast", pass)

	start := time.Now()
	failures := readinessStatus(t, r)
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("status took %v, want about the 30ms timeout", elapsed)
	}
	want := map[string]string{"slow": "timed out after 30ms", "wrapped": "timed out after 30ms"}
	if len(failures) != len(want) || failures["slow"] != want["slow"] || failures["wrapped"] != want["wrapped"] {
		t.Errorf("failures = %v, want %v", failures, want)
	}
}

func TestReadinessHungCheckIsNotRunTwice(t *testing.T) {
	r := newReadiness(20*time.Millisecond, 0)
	release := make(chan struct{})
	var once sync.Once
	stop := func() { once.Do(func() { close(release) }) }
	t.Cleanup(stop)

	var calls atomic.Int32
	r.add("hung", func(context.Context) error {
		calls.Add(1)
		<-release // does not honour its context
		return nil
	})

	// The first evaluation gives up on the check after its timeout plus a
	// grace period; later evaluations do not start another goroutine.
	start := time.Now()
	if got := readinessStatus(t, r)["hung"]; got != "timed out after 20ms" {
		t.Errorf("first status: %q, want a timeout", got)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("the hung check held up the evaluation for %v", elapsed)
	}
	for range 3 {
		if got := readinessStatus(t, r)["hung"]; got != "previous check is still running" {
			t.Errorf("later status: %q, want the previous run to be reported", got)
		}
	}
	if n := calls.Load(); n != 1 {
		t.Errorf("the hung check was started %d times, want 1", n)
	}

	// Once it returns, the check runs again.
	stop()
	deadline := time.Now().Add(5 * time.Second)
	for len(readinessStatus(t, r)) != 0 {
		if time.Now().After(deadline) {
			t.Fatal("the check is still reported as failed after it returned")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if n := calls.Load(); n != 2 {
		t.Errorf("the check ran %d times, want 2", n)
	}
}

func TestReadinessPanickingCheck(t *testing.T) {
	r := newReadiness(time.Second, 0)
	r.add("boom", func(context.Context) error { panic("kaboom") })
	r.add("fine", pass)

	failures := readinessStatus(t, r)
	if len(failures) != 1 || !strings.Contains(failures["boom"], "kaboom") {
		t.Errorf("failures = %v, want the panic reported for boom only", failures)
	}
	// The panic must not break later evaluations.
	if again := readinessStatus(t, r); len(again) != 1 {
		t.Errorf("second evaluation: %v", again)
	}
}

func TestReadinessChecksRunConcurrently(t *testing.T) {
	r := newReadiness(time.Second, 0)
	var started atomic.Int32
	barrier := make(chan struct{})
	check := func(ctx context.Context) error {
		if started.Add(1) == 3 {
			close(barrier)
		}
		select {
		case <-barrier:
			return nil
		case <-ctx.Done():
			return errors.New("the checks did not run concurrently")
		}
	}
	for _, name := range []string{"a", "b", "c"} {
		r.add(name, check)
	}
	if failures := readinessStatus(t, r); len(failures) != 0 {
		t.Errorf("failures = %v", failures)
	}
}

func TestReadinessCachesResults(t *testing.T) {
	r := newReadiness(time.Second, time.Hour)
	var calls atomic.Int32
	r.add("flaky", func(context.Context) error {
		if calls.Add(1) == 1 {
			return errors.New("first call fails")
		}
		return nil
	})

	// Failures are cached as well: a failing dependency is not probed once
	// per request.
	for range 5 {
		if got := readinessStatus(t, r)["flaky"]; got != "first call fails" {
			t.Fatalf("status = %q, want the cached failure", got)
		}
	}
	if n := calls.Load(); n != 1 {
		t.Fatalf("check ran %d times within the TTL, want 1", n)
	}

	// A changed registration drops the cache.
	r.add("other", pass)
	if failures := readinessStatus(t, r); len(failures) != 0 {
		t.Errorf("failures after the change = %v, want none (the second call passes)", failures)
	}
	if n := calls.Load(); n != 2 {
		t.Errorf("check ran %d times, want 2", n)
	}
}

func TestReadinessCacheExpires(t *testing.T) {
	r := newReadiness(time.Second, 30*time.Millisecond)
	var calls atomic.Int32
	r.add("c", func(context.Context) error { calls.Add(1); return nil })

	readinessStatus(t, r)
	readinessStatus(t, r)
	if n := calls.Load(); n != 1 {
		t.Fatalf("check ran %d times within the TTL, want 1", n)
	}
	time.Sleep(60 * time.Millisecond)
	readinessStatus(t, r)
	if n := calls.Load(); n != 2 {
		t.Errorf("check ran %d times after the TTL, want 2", n)
	}
}

func TestReadinessConcurrentProbesShareEvaluations(t *testing.T) {
	r := newReadiness(time.Second, time.Hour)
	var calls atomic.Int32
	r.add("slow", func(context.Context) error {
		calls.Add(1)
		time.Sleep(50 * time.Millisecond)
		return errors.New("down")
	})

	var wg sync.WaitGroup
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			failures, _ := r.status(context.Background())
			if got := failures["slow"]; got != "down" {
				t.Errorf("status = %q, want down", got)
			}
		}()
	}
	wg.Wait()
	if n := calls.Load(); n != 1 {
		t.Errorf("the check ran %d times for 16 concurrent probes, want 1", n)
	}
}

func TestReadinessWaiterCanGiveUp(t *testing.T) {
	r := newReadiness(time.Second, 0)
	started := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	stop := func() { once.Do(func() { close(release) }) }
	t.Cleanup(stop)
	r.add("blocked", func(context.Context) error {
		close(started)
		<-release
		return nil
	})

	first := make(chan map[string]string, 1)
	go func() {
		failures, _ := r.status(context.Background())
		first <- failures
	}()
	<-started // an evaluation is in flight

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	failures, draining := r.status(ctx)
	if draining || failures["readyz"] != "request canceled" {
		t.Errorf("status of a canceled probe = %v (draining %v), want request canceled", failures, draining)
	}

	stop()
	if got := <-first; len(got) != 0 {
		t.Errorf("the evaluation in flight reported %v", got)
	}
}

func TestReadinessDrainingBypassesTheCache(t *testing.T) {
	r := newReadiness(time.Second, time.Hour)
	r.add("ok", pass)
	readinessStatus(t, r) // cached

	r.draining.Store(true)
	if failures, draining := r.status(context.Background()); !draining || failures != nil {
		t.Errorf("status = %v, draining %v; want draining", failures, draining)
	}
	code, _, body := serve(r.handler(), http.MethodGet, "/readyz")
	if code != http.StatusServiceUnavailable || !strings.Contains(body, `"draining"`) {
		t.Errorf("GET /readyz = %d %q, want 503 draining", code, body)
	}
}

func TestReadinessBoundsFailureMessages(t *testing.T) {
	r := newReadiness(time.Second, 0)
	// 3-byte runes: the cut at the limit falls inside one.
	r.add("verbose", fail(strings.Repeat("あ", 1000)))

	code, _, body := serve(r.handler(), http.MethodGet, "/readyz")
	if code != http.StatusServiceUnavailable {
		t.Fatalf("GET /readyz = %d, want 503", code)
	}
	var resp healthResponse
	if err := json.Unmarshal([]byte(body), &resp); err != nil {
		t.Fatalf("body is not JSON: %v", err)
	}
	msg := resp.Failures["verbose"]
	if !utf8.ValidString(msg) || !strings.HasSuffix(msg, "...") || len(msg) > maxFailureMessage+len("...") {
		t.Errorf("failure message has %d bytes (valid UTF-8: %v), want it cut at %d", len(msg), utf8.ValidString(msg), maxFailureMessage)
	}
}

func TestReadinessReplacingACheckKeepsOneEntry(t *testing.T) {
	r := newReadiness(time.Second, 0)
	r.add("dep", fail("old"))
	r.add("dep", fail("new"))
	failures := readinessStatus(t, r)
	if len(failures) != 1 || failures["dep"] != "new" {
		t.Errorf("failures = %v, want only the replacement", failures)
	}
}

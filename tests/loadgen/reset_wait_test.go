package main

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/health"
	"google.golang.org/grpc/health/grpc_health_v1"
)

func TestIsLoopbackHost(t *testing.T) {
	for host, want := range map[string]bool{
		"": true, "localhost": true, "LOCALHOST": true, "127.0.0.1": true, "127.1.2.3": true,
		"::1": true, "[::1]": true,
		"10.0.0.5": false, "192.168.1.1": false, "0.0.0.0": false, "example.com": false,
		"db.internal": false, "8.8.8.8": false, "2001:db8::1": false,
	} {
		if got := isLoopbackHost(host); got != want {
			t.Errorf("isLoopbackHost(%q) = %v, want %v", host, got, want)
		}
	}
}

func TestNatsHosts(t *testing.T) {
	tests := map[string][]string{
		"nats://localhost:4222":                       {"localhost"},
		"localhost:4222":                              {"localhost"},
		"nats://a.example:4222, nats://10.0.0.2:4222": {"a.example", "10.0.0.2"},
		"nats://[::1]:4222":                           {"::1"},
		"":                                            nil,
	}
	for in, want := range tests {
		got := natsHosts(in)
		if strings.Join(got, "|") != strings.Join(want, "|") {
			t.Errorf("natsHosts(%q) = %v, want %v", in, got, want)
		}
	}
}

// reset must refuse a remote server before it touches anything: these runs
// fail fast without opening a single connection.
func TestRunResetRefusesRemoteServers(t *testing.T) {
	ctx := context.Background()
	const local = "postgres://u:p@127.0.0.1:1/db"
	tests := []struct {
		name string
		args []string
		want string
	}{
		{"remote nats", []string{"--nats-url", "nats://nats.example.com:4222", "--skip-pg", "--skip-mongo"}, "NATS"},
		{"remote postgres", []string{"--skip-nats", "--dsn", "postgres://u:p@db.example.com:5432/db", "--skip-mongo"}, "PostgreSQL"},
		{"remote mongo", []string{"--skip-nats", "--skip-pg", "--mongo-uri", "mongodb://mongo.example.com:27017/observer"}, "MongoDB"},
		{"remote mongo among several hosts", []string{"--skip-nats", "--skip-pg", "--mongo-uri", "mongodb://127.0.0.1:27017,mongo.example.com:27017/observer"}, "MongoDB"},
		{"one remote nats among local ones", []string{"--nats-url", "nats://127.0.0.1:4222,nats://other.example.com:4222", "--skip-pg", "--skip-mongo"}, "NATS"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var ue usageError
			err := runReset(ctx, tt.args)
			if !errors.As(err, &ue) || !strings.Contains(err.Error(), "refusing") || !strings.Contains(err.Error(), tt.want) || !strings.Contains(err.Error(), "--force") {
				t.Fatalf("err = %v, want a refusal naming %s and --force", err, tt.want)
			}
		})
	}

	var ue usageError
	if err := runReset(ctx, []string{"--nats-url", ""}); !errors.As(err, &ue) {
		t.Fatalf("missing connection settings: %v", err)
	}
	if err := runReset(ctx, []string{"--skip-nats", "--skip-mongo", "--dsn", "::bad::"}); !errors.As(err, &ue) {
		t.Fatalf("bad dsn: %v", err)
	}
	// With everything skipped there is nothing to do and nothing to refuse.
	if err := runReset(ctx, []string{"--skip-nats", "--skip-pg", "--skip-mongo", "--dsn", local}); err != nil {
		t.Fatalf("all skipped: %v", err)
	}
}

func TestProbeHTTP(t *testing.T) {
	status := http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) }))
	defer srv.Close()
	ctx := context.Background()
	if err := probeHTTP(ctx, srv.URL); err != nil {
		t.Fatal(err)
	}
	status = http.StatusServiceUnavailable
	if err := probeHTTP(ctx, srv.URL); err == nil || !strings.Contains(err.Error(), "HTTP 503") {
		t.Fatalf("503: %v", err)
	}
	srv.Close()
	if err := probeHTTP(ctx, srv.URL); err == nil {
		t.Fatal("a closed server must not be ready")
	}
}

func startHealthServer(t *testing.T, hs *health.Server) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := grpc.NewServer()
	if hs != nil {
		grpc_health_v1.RegisterHealthServer(srv, hs)
	}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(srv.Stop)
	return ln.Addr().String()
}

func TestProbeGRPC(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	hs := health.NewServer()
	if err := probeGRPC(ctx, startHealthServer(t, hs)); err != nil {
		t.Fatalf("serving: %v", err)
	}
	hs.SetServingStatus("", grpc_health_v1.HealthCheckResponse_NOT_SERVING)
	addr := startHealthServer(t, hs)
	if err := probeGRPC(ctx, addr); err == nil || !strings.Contains(err.Error(), "NOT_SERVING") {
		t.Fatalf("not serving: %v", err)
	}
	if err := probeGRPC(ctx, startHealthServer(t, nil)); err == nil {
		t.Fatal("a server without a health service is not ready")
	}
}

func TestRunWait(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	defer srv.Close()
	ctx := context.Background()
	if err := runWait(ctx, []string{"--http", srv.URL, "--grpc", startHealthServer(t, health.NewServer()), "--timeout", "5s"}); err != nil {
		t.Fatal(err)
	}

	// A service that never answers: the wait gives up after its timeout.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	dead := "http://" + ln.Addr().String()
	_ = ln.Close()
	t0 := time.Now()
	err = runWait(ctx, []string{"--http", dead, "--timeout", "600ms"})
	if err == nil || !strings.Contains(err.Error(), "http not ready after 600ms") {
		t.Fatalf("err = %v", err)
	}
	if time.Since(t0) > 10*time.Second {
		t.Fatalf("gave up after %s", time.Since(t0))
	}

	// A service that comes up while waiting is picked up.
	late, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	lateAddr := late.Addr().String()
	_ = late.Close()
	go func() {
		time.Sleep(500 * time.Millisecond)
		l, err := net.Listen("tcp", lateAddr)
		if err != nil {
			return
		}
		s := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {})}
		go func() { _ = s.Serve(l) }()
		t.Cleanup(func() { _ = s.Close() })
	}()
	if err := runWait(ctx, []string{"--http", "http://" + lateAddr, "--timeout", "10s"}); err != nil {
		t.Fatalf("late service: %v", err)
	}

	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if err := runWait(cancelled, []string{"--http", dead, "--timeout", "10s"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled wait: %v", err)
	}
	var ue usageError
	if err := runWait(ctx, nil); !errors.As(err, &ue) {
		t.Fatalf("nothing to wait for: %v", err)
	}
	for name, args := range map[string][]string{
		"durables without nats": {"--durables", "2"},
		"negative durables":     {"--nats-url", "nats://127.0.0.1:1", "--durables", "-1"},
	} {
		if err := runWait(ctx, args); !errors.As(err, &ue) {
			t.Errorf("%s: err = %v, want a usage error", name, err)
		}
	}
}

// A NATS server that is not there is reported by the durables probe like any
// other unreachable service.
func TestProbeDurablesUnreachable(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	err = probeDurables(ctx, &natsFlags{url: "nats://" + addr, stream: "s", consumer: "processor"}, 1)
	if err == nil || !strings.Contains(err.Error(), "connect") {
		t.Fatalf("err = %v", err)
	}
}

func TestRunFreePort(t *testing.T) {
	var err error
	out := captureStdout(t, func() { err = runFreePort(context.Background(), []string{"-n", "20"}) })
	if err != nil {
		t.Fatal(err)
	}
	ports := strings.Fields(out)
	if len(ports) != 20 {
		t.Fatalf("%d ports printed, want 20: %q", len(ports), out)
	}
	seen := map[string]bool{}
	for _, p := range ports {
		if n, err := strconv.Atoi(p); err != nil || n < 1 || n > 65535 {
			t.Fatalf("bad port %q", p)
		}
		if seen[p] {
			t.Fatalf("port %s printed twice", p)
		}
		seen[p] = true
	}
	var ue usageError
	for _, bad := range []string{"0", "-3", "100000"} {
		if err := runFreePort(context.Background(), []string{"-n", bad}); !errors.As(err, &ue) {
			t.Errorf("-n %s: %v", bad, err)
		}
	}
}

package main

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stanterprise/observer/internal/telemetry"
)

func status(t *testing.T, addr, path string) (int, string) {
	t.Helper()
	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Get("http://" + addr + path)
	if err != nil {
		t.Fatalf("GET %s: %v", path, err)
	}
	defer func() {
		if err := resp.Body.Close(); err != nil {
			t.Errorf("close metrics response body: %v", err)
		}
	}()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func TestStartTelemetryFailureIsNotFatal(t *testing.T) {
	ln, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := ln.Close(); err != nil {
			t.Errorf("close occupied listener: %v", err)
		}
	}()
	t.Setenv("METRICS_PORT", strconv.Itoa(ln.Addr().(*net.TCPAddr).Port))

	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, nil))
	if tel := startTelemetry(context.Background(), logger); tel != nil {
		stopTelemetry(tel, logger)
		t.Fatal("startTelemetry succeeded on a bound port")
	}
	out := buf.String()
	if !strings.Contains(out, "level=WARN") || !strings.Contains(out, "METRICS_PORT") {
		t.Fatalf("expected a WARN naming METRICS_PORT, got: %s", out)
	}
	stopTelemetry(nil, logger) // nil-safe
}

func TestStartTelemetryDisabled(t *testing.T) {
	t.Setenv("METRICS_PORT", "off")
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	tel := startTelemetry(context.Background(), logger)
	if tel == nil {
		t.Fatal("a disabled metrics server is not a failure")
	}
	stopTelemetry(tel, logger)
}

func TestReadinessWiringAndDraining(t *testing.T) {
	t.Setenv("METRICS_PORT", "0")
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	tel := startTelemetry(context.Background(), logger)
	if tel == nil {
		t.Fatal("telemetry did not start")
	}
	defer stopTelemetry(tel, logger)

	connected := true
	remove := registerReadiness(func() bool { return connected }, nil, nil)
	defer remove()

	if code, body := status(t, tel.Addr(), "/readyz"); code != http.StatusOK {
		t.Fatalf("/readyz = %d %s", code, body)
	}
	time.Sleep(1100 * time.Millisecond) // readiness results are cached for 1s
	connected = false
	code, body := status(t, tel.Addr(), "/readyz")
	if code != http.StatusServiceUnavailable || !strings.Contains(body, checkNATS) {
		t.Fatalf("/readyz with NATS down = %d %s", code, body)
	}
	time.Sleep(1100 * time.Millisecond)
	connected = true
	if code, _ := status(t, tel.Addr(), "/readyz"); code != http.StatusOK {
		t.Fatalf("/readyz did not recover: %d", code)
	}
	if code, _ := status(t, tel.Addr(), "/healthz"); code != http.StatusOK {
		t.Fatalf("/healthz = %d", code)
	}

	telemetry.SetDraining()
	if code, _ := status(t, tel.Addr(), "/readyz"); code != http.StatusServiceUnavailable {
		t.Fatalf("/readyz while draining = %d", code)
	}
	if code, _ := status(t, tel.Addr(), "/healthz"); code != http.StatusOK {
		t.Fatalf("/healthz must stay up while draining, got %d", code)
	}
}

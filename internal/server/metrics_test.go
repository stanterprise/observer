package server

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"

	"github.com/stanterprise/observer/internal/telemetry"
)

func TestMetricsInterceptorTracksInFlightRequests(t *testing.T) {
	tel, err := telemetry.Setup(context.Background(), telemetry.Config{
		ServiceName: "observer-server-test",
		MetricsAddr: "127.0.0.1:0",
		Logger:      slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatalf("Setup: %v", err)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = tel.Shutdown(ctx)
	}()

	inflight := func() string {
		resp, err := http.Get("http://" + tel.Addr() + "/metrics")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := resp.Body.Close(); err != nil {
				t.Errorf("close response body: %v", err)
			}
		})
		b, _ := io.ReadAll(resp.Body)
		for _, l := range strings.Split(string(b), "\n") {
			if strings.HasPrefix(l, "observer_ingestion_inflight_requests") {
				return l[strings.LastIndexByte(l, ' ')+1:]
			}
		}
		return "missing"
	}

	ic := metricsInterceptor()
	method := "/testsystem.v1.events.EventService/ReportTestBegin"
	info := &grpc.UnaryServerInfo{FullMethod: method}

	inside := ""
	if _, err := ic(context.Background(), nil, info, func(context.Context, any) (any, error) {
		inside = inflight()
		return nil, nil
	}); err != nil {
		t.Fatal(err)
	}
	if inside != "1" {
		t.Fatalf("in-flight during the call = %q, want 1", inside)
	}
	if got := inflight(); got != "0" {
		t.Fatalf("in-flight after the call = %q, want 0", got)
	}

	// An error and a panic both release the gauge.
	_, _ = ic(context.Background(), nil, info, func(context.Context, any) (any, error) { return nil, errors.New("x") })
	func() {
		defer func() { _ = recover() }()
		_, _ = ic(context.Background(), nil, info, func(context.Context, any) (any, error) { panic("boom") })
	}()
	if got := inflight(); got != "0" {
		t.Fatalf("in-flight after error and panic = %q, want 0", got)
	}

	// Health checks are not requests of the ingestion API.
	hinfo := &grpc.UnaryServerInfo{FullMethod: "/grpc.health.v1.Health/Check"}
	_, _ = ic(context.Background(), nil, hinfo, func(context.Context, any) (any, error) {
		if got := inflight(); got != "0" {
			t.Errorf("health check counted as a request: %q", got)
		}
		return nil, nil
	})
}

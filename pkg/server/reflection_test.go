package server

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"os"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/reflection/grpc_reflection_v1"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
)

func TestReflectionIsOptIn(t *testing.T) {
	tests := []struct {
		name              string
		enableReflection  bool
		wantServiceListed bool
	}{
		{name: "disabled by default"},
		{name: "enabled explicitly", enableReflection: true, wantServiceListed: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			listener := bufconn.Listen(1024 * 1024)
			server := NewGRPCServer(slog.New(slog.NewTextHandler(os.Stderr, nil)))
			RegisterServices(server, nil, nil)
			if tt.enableReflection {
				RegisterReflection(server)
			}
			serveDone := make(chan error, 1)
			go func() {
				serveDone <- server.Serve(listener)
			}()
			t.Cleanup(func() {
				server.Stop()
				if err := listener.Close(); err != nil {
					t.Errorf("close bufconn listener: %v", err)
				}
				if err := <-serveDone; err != nil {
					t.Errorf("serve gRPC listener: %v", err)
				}
			})

			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			conn, err := grpc.NewClient(
				"passthrough:///bufnet",
				grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
					return listener.DialContext(ctx)
				}),
				grpc.WithTransportCredentials(insecure.NewCredentials()),
			)
			if err != nil {
				t.Fatalf("create gRPC client: %v", err)
			}
			t.Cleanup(func() {
				if err := conn.Close(); err != nil {
					t.Errorf("close bufconn client: %v", err)
				}
			})

			if _, err := healthpb.NewHealthClient(conn).Check(ctx, &healthpb.HealthCheckRequest{}); err != nil {
				t.Fatalf("check gRPC server readiness: %v", err)
			}

			stream, err := grpc_reflection_v1.NewServerReflectionClient(conn).ServerReflectionInfo(ctx)
			if err != nil {
				assertReflectionResult(t, tt.wantServiceListed, err)
				return
			}
			if err := stream.Send(&grpc_reflection_v1.ServerReflectionRequest{
				MessageRequest: &grpc_reflection_v1.ServerReflectionRequest_ListServices{
					ListServices: "",
				},
			}); err != nil {
				assertReflectionResult(t, tt.wantServiceListed, err)
				return
			}
			response, err := stream.Recv()
			if err != nil {
				assertReflectionResult(t, tt.wantServiceListed, err)
				return
			}
			if !tt.wantServiceListed {
				t.Fatal("reflection unexpectedly returned a response")
			}
			if len(response.GetListServicesResponse().GetService()) == 0 {
				t.Fatal("reflection response did not list any services")
			}
		})
	}
}

func assertReflectionResult(t *testing.T, wantServiceListed bool, err error) {
	t.Helper()
	if wantServiceListed {
		t.Fatalf("reflection request failed: %v", err)
	}
	if status.Code(err) != codes.Unimplemented && !errors.Is(err, io.EOF) {
		t.Fatalf("reflection should be disabled, got %v", err)
	}
}

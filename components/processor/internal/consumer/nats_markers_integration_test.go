package consumer

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"reflect"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	eventmodel "github.com/stanterprise/observer/internal/event"
	"github.com/stanterprise/observer/internal/markers"
	m "github.com/stanterprise/observer/internal/models"
	"github.com/stanterprise/observer/internal/publisher"
	"github.com/stanterprise/observer/internal/repository/postgres"
	"github.com/stanterprise/observer/internal/server"
	"github.com/stanterprise/proto-go/testsystem/v1/entities"
	"github.com/stanterprise/proto-go/testsystem/v1/events"
	observer "github.com/stanterprise/proto-go/testsystem/v1/observer"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/encoding/protojson"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
)

func TestMarkerNATSIntegration(t *testing.T) {
	url := os.Getenv("NATS_TEST_URL")
	if url == "" && os.Getenv("OBSERVER_NATS_TEST") != "1" {
		t.Skip("set NATS_TEST_URL or OBSERVER_NATS_TEST=1 for Marker transport/redelivery integration")
	}
	usesExternalNATS := url != ""
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if url == "" {
		container, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
			ContainerRequest: testcontainers.ContainerRequest{
				Image: "nats:2.11-alpine", ExposedPorts: []string{"4222/tcp"}, Cmd: []string{"-js"},
				WaitingFor: wait.ForListeningPort("4222/tcp"),
			}, Started: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			if err := container.Terminate(context.Background()); err != nil {
				t.Errorf("terminate NATS: %v", err)
			}
		}()
		host, err := container.Host(ctx)
		if err != nil {
			t.Fatal(err)
		}
		port, err := container.MappedPort(ctx, "4222/tcp")
		if err != nil {
			t.Fatal(err)
		}
		url = fmt.Sprintf("nats://%s:%s", host, port.Port())
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	stream := fmt.Sprintf("marker_test_%d", time.Now().UnixNano())
	pub, err := publisher.NewNATSPublisher(publisher.NATSConfig{URL: url, StreamName: stream, SubjectPrefix: stream + ".events"}, logger)
	if err != nil {
		t.Fatal(err)
	}
	registerConsumerTestCleanup(t, "close NATS publisher", pub.Close)
	nc, err := nats.Connect(url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { nc.Close() })
	js, err := jetstream.New(nc)
	if err != nil {
		t.Fatal(err)
	}
	if usesExternalNATS {
		t.Cleanup(func() {
			cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cleanupCancel()
			if err := js.DeleteStream(cleanupCtx, stream); err != nil {
				t.Errorf("delete marker test stream %q: %v", stream, err)
			}
		})
	}
	subscription, err := js.CreateOrUpdateConsumer(ctx, stream, jetstream.ConsumerConfig{Durable: "marker_processor", AckPolicy: jetstream.AckExplicitPolicy})
	if err != nil {
		t.Fatal(err)
	}
	db, err := gorm.Open(sqlite.Open("file:marker-nats?mode=memory&cache=shared"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	registerConsumerTestCleanup(t, "close marker test database", sqlDB.Close)
	if err := db.AutoMigrate(m.ModelsForMigration()...); err != nil {
		t.Fatal(err)
	}
	repo := postgres.NewPostgresRepository(db, logger)
	processor := &NATSConsumer{pgRepo: repo, logger: logger}
	listener := bufconn.Listen(1024 * 1024)
	grpcServer := server.NewGRPCServer(logger)
	server.RegisterServicesWithPublisher(grpcServer, logger, nil, pub)
	go func() { _ = grpcServer.Serve(listener) }()
	defer grpcServer.Stop()
	conn, err := grpc.NewClient("passthrough:///bufnet", grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) {
		return listener.Dial()
	}), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	registerConsumerTestCleanup(t, "close bufconn client", conn.Close)
	input := "nightly,product=listings,product=search,=invalid,build=00123"
	ack, err := observer.NewTestEventCollectorClient(conn).ReportRunStart(ctx, &events.ReportRunStartEventRequest{
		RunId: "marker-transport", ExecutionId: "exec-transport", Metadata: map[string]string{"MARKER": input},
		TestSuites: []*entities.TestSuiteRun{{Id: "transport-suite", RunId: "marker-transport"}},
	})
	if err != nil || !ack.Success {
		t.Fatalf("unchanged reporter request rejected: %+v, %v", ack, err)
	}
	for delivery := 1; delivery <= 2; delivery++ {
		msg, err := subscription.Next(jetstream.FetchMaxWait(5 * time.Second))
		if err != nil {
			t.Fatal(err)
		}
		var envelope eventmodel.Event
		var original events.ReportRunStartEventRequest
		if err := json.Unmarshal(msg.Data(), &envelope); err != nil {
			t.Fatal(err)
		}
		if err := protojson.Unmarshal(envelope.Data, &original); err != nil || original.Metadata["MARKER"] != input {
			t.Fatalf("transport changed marker string: %+v, %v", original.Metadata, err)
		}
		if _, err := processor.processMessage(ctx, msg); err != nil {
			t.Fatal(err)
		}
		if delivery == 1 {
			run, err := repo.GetRun(ctx, "marker-transport", false)
			if err != nil || len(run.Markers) != 4 || len(run.Suites) != 1 {
				t.Fatalf("execution or normalized markers missing: %+v, %v", run, err)
			}
			if _, err := repo.MutateRunsMarker(ctx, []string{run.ID}, markers.Marker{Key: "nightly"}, false); err != nil {
				t.Fatal(err)
			}
			if err := msg.Nak(); err != nil {
				t.Fatal(err)
			}
		} else {
			meta, err := msg.Metadata()
			if err != nil || meta.NumDelivered != 2 {
				t.Fatalf("not a redelivery: %+v, %v", meta, err)
			}
			if err := msg.DoubleAck(ctx); err != nil {
				t.Fatal(err)
			}
		}
	}
	run, err := repo.GetRun(ctx, "marker-transport", false)
	if err != nil || !reflect.DeepEqual(run.Markers, []markers.Marker{{Key: "build", Value: "00123"}, {Key: "product", Value: "listings"}, {Key: "product", Value: "search"}}) {
		t.Fatalf("redelivery lost manual ownership: %+v, %v", run, err)
	}
}

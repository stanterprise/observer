package partition_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"reflect"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stanterprise/observer/internal/partition"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"
)

// The tests in this file run the stream metadata functions against a real NATS
// server with JetStream. They are opt-in, like the other NATS integration
// tests of this repository: set NATS_TEST_URL to use a running server, or
// OBSERVER_NATS_TEST=1 to start one with testcontainers. The image defaults to
// nats:2.10-alpine and can be changed with OBSERVER_NATS_TEST_IMAGE.

const defaultNATSTestImage = "nats:2.10-alpine"

// natsTestURL returns the URL of a NATS server with JetStream, skipping the
// test unless integration tests are enabled.
func natsTestURL(t *testing.T) string {
	t.Helper()
	url := os.Getenv("NATS_TEST_URL")
	if url == "" {
		if os.Getenv("OBSERVER_NATS_TEST") != "1" {
			t.Skip("set NATS_TEST_URL or OBSERVER_NATS_TEST=1 to run the NATS integration tests")
		}
		url = startNATSContainer(t)
	}
	waitForJetStream(t, url)
	return url
}

func startNATSContainer(t *testing.T) string {
	t.Helper()
	image := os.Getenv("OBSERVER_NATS_TEST_IMAGE")
	if image == "" {
		image = defaultNATSTestImage
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	container, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: testcontainers.ContainerRequest{
			Name:         fmt.Sprintf("obs-partition-nats-%d", time.Now().UnixNano()),
			Image:        image,
			ExposedPorts: []string{"4222/tcp"},
			Cmd:          []string{"-js"},
			WaitingFor:   wait.ForListeningPort("4222/tcp"),
		},
		Started: true,
	})
	if container != nil {
		t.Cleanup(func() {
			stopCtx, stop := context.WithTimeout(context.Background(), time.Minute)
			defer stop()
			if err := container.Terminate(stopCtx); err != nil {
				t.Errorf("terminate NATS container: %v", err)
			}
		})
	}
	if err != nil {
		t.Fatalf("start NATS container %s: %v", image, err)
	}
	host, err := container.Host(ctx)
	if err != nil {
		t.Fatalf("NATS container host: %v", err)
	}
	port, err := container.MappedPort(ctx, "4222/tcp")
	if err != nil {
		t.Fatalf("NATS container port: %v", err)
	}
	return fmt.Sprintf("nats://%s:%s", host, port.Port())
}

// waitForJetStream returns once the server answers JetStream API requests.
func waitForJetStream(t *testing.T, url string) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		version, err := func() (string, error) {
			nc, err := nats.Connect(url, nats.Timeout(2*time.Second))
			if err != nil {
				return "", err
			}
			defer nc.Close()
			js, err := jetstream.New(nc)
			if err != nil {
				return "", err
			}
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			_, err = js.AccountInfo(ctx)
			return nc.ConnectedServerVersion(), err
		}()
		if err == nil {
			t.Logf("NATS server %s", version)
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("NATS at %s is not ready for JetStream: %v", url, err)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// connectJetStream opens a connection of its own, as every service does.
func connectJetStream(t *testing.T, url string) jetstream.JetStream {
	t.Helper()
	nc, err := nats.Connect(url, nats.Timeout(5*time.Second))
	if err != nil {
		t.Fatalf("connect to NATS: %v", err)
	}
	t.Cleanup(nc.Close)
	js, err := jetstream.New(nc)
	if err != nil {
		t.Fatalf("create JetStream context: %v", err)
	}
	return js
}

func callContext(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	return ctx
}

var streamSeq atomic.Int64

// createStream creates a stream configured like the publisher's, with the
// given metadata, and deletes it when the test ends.
func createStream(t *testing.T, js jetstream.JetStream, metadata map[string]string) string {
	t.Helper()
	name := fmt.Sprintf("partition_it_%d_%d", time.Now().UnixNano(), streamSeq.Add(1))
	_, err := js.CreateStream(callContext(t), jetstream.StreamConfig{
		Name: name, Description: "internal/partition integration test", Subjects: []string{name + ".>"},
		Retention: jetstream.LimitsPolicy, MaxAge: 24 * time.Hour, Storage: jetstream.FileStorage, Replicas: 1,
		Metadata: metadata,
	})
	if err != nil {
		t.Fatalf("create stream %s: %v", name, err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := js.DeleteStream(ctx, name); err != nil && !errors.Is(err, jetstream.ErrStreamNotFound) {
			t.Errorf("delete stream %s: %v", name, err)
		}
	})
	return name
}

func streamInfo(t *testing.T, js jetstream.JetStream, name string) *jetstream.StreamInfo {
	t.Helper()
	ctx := callContext(t)
	s, err := js.Stream(ctx, name)
	if err != nil {
		t.Fatalf("get stream %s: %v", name, err)
	}
	info, err := s.Info(ctx)
	if err != nil {
		t.Fatalf("stream info %s: %v", name, err)
	}
	return info
}

func requireCount(t *testing.T, js jetstream.JetStream, stream string, want int) {
	t.Helper()
	n, ok, err := partition.StreamPartitions(callContext(t), js, stream)
	if n != want || !ok || err != nil {
		t.Fatalf("StreamPartitions(%s) = %d, %v, %v; want %d, true, nil", stream, n, ok, err, want)
	}
}

func TestStreamMetadataNATS(t *testing.T) {
	url := natsTestURL(t)
	js := connectJetStream(t, url)
	key := partition.StreamMetaPartitions

	t.Run("claims an unclaimed stream and changes nothing else", func(t *testing.T) {
		name := createStream(t, js, map[string]string{"team": "observability"})
		if _, err := js.Publish(callContext(t), name+".test.begin", []byte("payload")); err != nil {
			t.Fatalf("publish: %v", err)
		}
		before := streamInfo(t, js, name)

		if n, ok, err := partition.StreamPartitions(callContext(t), js, name); n != 0 || ok || err != nil {
			t.Fatalf("StreamPartitions of an unclaimed stream = %d, %v, %v; want 0, false, nil", n, ok, err)
		}
		if err := partition.EnsureStreamPartitions(callContext(t), js, name, 64); err != nil {
			t.Fatalf("EnsureStreamPartitions: %v", err)
		}
		requireCount(t, js, name, 64)

		after := streamInfo(t, js, name)
		if after.Config.Metadata[key] != "64" || after.Config.Metadata["team"] != "observability" {
			t.Errorf("metadata = %v, want %s=64 and team=observability", after.Config.Metadata, key)
		}
		b, a := before.Config, after.Config
		b.Metadata, a.Metadata = nil, nil // servers add bookkeeping keys of their own
		if !reflect.DeepEqual(b, a) {
			t.Errorf("the update changed the stream configuration:\nbefore %+v\nafter  %+v", b, a)
		}
		if after.State.Msgs != 1 {
			t.Errorf("stream holds %d messages after the update, want 1", after.State.Msgs)
		}
	})

	t.Run("recording the same count again is accepted", func(t *testing.T) {
		name := createStream(t, js, nil)
		for i := 0; i < 3; i++ {
			if err := partition.EnsureStreamPartitions(callContext(t), js, name, 32); err != nil {
				t.Fatalf("call %d: %v", i, err)
			}
		}
		requireCount(t, js, name, 32)
	})

	t.Run("a different count is rejected and nothing changes", func(t *testing.T) {
		name := createStream(t, js, map[string]string{key: "16"})
		err := partition.EnsureStreamPartitions(callContext(t), js, name, 64)
		assertMismatch(t, err, partition.MismatchError{Stream: name, Have: 16, Want: 64})
		requireCount(t, js, name, 16)

		if err := partition.EnsureStreamPartitions(callContext(t), js, name, 16); err != nil {
			t.Errorf("the recorded count itself was rejected: %v", err)
		}
	})

	t.Run("a corrupt value is reported, not replaced", func(t *testing.T) {
		name := createStream(t, js, map[string]string{key: "many"})
		ctx := callContext(t)
		if _, _, err := partition.StreamPartitions(ctx, js, name); err == nil {
			t.Error("StreamPartitions accepted a corrupt value")
		}
		err := partition.EnsureStreamPartitions(ctx, js, name, 64)
		if err == nil {
			t.Fatal("EnsureStreamPartitions accepted a corrupt value")
		}
		assertNotMismatch(t, err)
		if got := streamInfo(t, js, name).Config.Metadata[key]; got != "many" {
			t.Errorf("the corrupt value was replaced by %q", got)
		}
	})

	t.Run("a missing stream is reported and not created", func(t *testing.T) {
		name := fmt.Sprintf("partition_it_missing_%d", time.Now().UnixNano())
		ctx := callContext(t)
		if err := partition.EnsureStreamPartitions(ctx, js, name, 64); !errors.Is(err, jetstream.ErrStreamNotFound) {
			t.Errorf("EnsureStreamPartitions: %v, want it to wrap ErrStreamNotFound", err)
		}
		if _, _, err := partition.StreamPartitions(ctx, js, name); !errors.Is(err, jetstream.ErrStreamNotFound) {
			t.Errorf("StreamPartitions: %v, want it to wrap ErrStreamNotFound", err)
		}
		if _, err := js.Stream(ctx, name); !errors.Is(err, jetstream.ErrStreamNotFound) {
			t.Errorf("the stream exists afterwards: %v", err)
		}
	})

	// Services of one deployment start together, each on its own connection.
	const callers = 8
	clients := make([]jetstream.JetStream, callers)
	for i := range clients {
		clients[i] = connectJetStream(t, url)
	}
	race := func(t *testing.T, name string, countOf func(i int) int) []error {
		t.Helper()
		ctx := callContext(t)
		errs := make([]error, callers)
		start := make(chan struct{})
		var wg sync.WaitGroup
		for i := range clients {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				errs[i] = partition.EnsureStreamPartitions(ctx, clients[i], name, countOf(i))
			}()
		}
		close(start)
		wg.Wait()
		return errs
	}

	t.Run("simultaneous starts with the same count all succeed", func(t *testing.T) {
		name := createStream(t, js, nil)
		for i, err := range race(t, name, func(int) int { return 64 }) {
			if err != nil {
				t.Errorf("caller %d: %v", i, err)
			}
		}
		requireCount(t, js, name, 64)
	})

	// Stream configuration has no compare-and-swap, so which caller wins is
	// not decided here, and several may pass. What must hold is that no
	// caller fails in any other way than a mismatch, that one count ends up
	// recorded, and that from then on every start tells the counts apart.
	t.Run("simultaneous starts with different counts settle on one", func(t *testing.T) {
		name := createStream(t, js, nil)
		counts := []int{16, 32, 64, 128}
		mismatches := 0
		for i, err := range race(t, name, func(i int) int { return counts[i%len(counts)] }) {
			if err == nil {
				continue
			}
			want := counts[i%len(counts)]
			var mismatch *partition.MismatchError
			if !errors.As(err, &mismatch) {
				t.Errorf("caller %d (%d partitions) failed with %v, want success or a mismatch", i, want, err)
				continue
			}
			if mismatch.Stream != name || mismatch.Want != want || mismatch.Have == want || !slices.Contains(counts, mismatch.Have) {
				t.Errorf("caller %d: unexpected mismatch %+v", i, *mismatch)
			}
			mismatches++
		}
		recorded, ok, err := partition.StreamPartitions(callContext(t), js, name)
		if !ok || err != nil {
			t.Fatalf("StreamPartitions = %d, %v, %v; want a recorded count", recorded, ok, err)
		}
		t.Logf("%d of %d callers were turned away; %d partitions recorded", mismatches, callers, recorded)
		for _, c := range counts {
			err := partition.EnsureStreamPartitions(callContext(t), js, name, c)
			if c == recorded {
				if err != nil {
					t.Errorf("the recorded count %d was rejected: %v", c, err)
				}
				continue
			}
			assertMismatch(t, err, partition.MismatchError{Stream: name, Have: recorded, Want: c})
		}
	})
}

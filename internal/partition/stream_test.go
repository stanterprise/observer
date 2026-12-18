package partition_test

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"
	"github.com/stanterprise/observer/internal/partition"
)

const fakeStreamName = "OBSERVER_TEST"

var errConnLost = errors.New("connection lost")

type ctxKey struct{}

// fakeServer is an in-memory stand-in for the stream API of a JetStream
// server. Its hooks let a test play a second service racing with the one under
// test. Streams hand out the server's own metadata map, as the worst case for
// callers that would modify what they were given.
type fakeServer struct {
	mu          sync.Mutex
	streams     map[string]jetstream.StreamConfig
	calls       []string                 // "Stream <name>" and "UpdateStream <name>", in order
	updates     []jetstream.StreamConfig // configurations received by UpdateStream
	ctxValues   []any                    // ctxKey value of the context of every call
	streamCalls int

	streamErr    func(n int) error         // error for the n-th Stream call (1-based)
	noInfo       bool                      // Stream returns streams that have no cached info
	onUpdate     func(s *fakeServer) error // runs first in UpdateStream; an error fails the call
	afterUpdate  func(s *fakeServer)       // runs after UpdateStream stored the configuration
	dropMetadata bool                      // a server without metadata support: stores everything but observer.partitions
}

func newFakeServer(configs ...jetstream.StreamConfig) *fakeServer {
	s := &fakeServer{streams: map[string]jetstream.StreamConfig{}}
	for _, c := range configs {
		s.streams[c.Name] = cloneConfig(c)
	}
	return s
}

func cloneConfig(c jetstream.StreamConfig) jetstream.StreamConfig {
	c.Metadata = maps.Clone(c.Metadata)
	c.Subjects = slices.Clone(c.Subjects)
	return c
}

func (s *fakeServer) js() jetstream.JetStream { return &fakeJS{srv: s} }

// setMetadata is another writer changing the stream behind the caller's back.
func (s *fakeServer) setMetadata(stream, key, value string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.streams[stream]
	if c.Metadata == nil {
		c.Metadata = map[string]string{}
	}
	c.Metadata[key] = value
	s.streams[stream] = c
}

func (s *fakeServer) config(stream string) jetstream.StreamConfig {
	s.mu.Lock()
	defer s.mu.Unlock()
	return cloneConfig(s.streams[stream])
}

func (s *fakeServer) recorded() (calls []string, updates []jetstream.StreamConfig) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.calls), slices.Clone(s.updates)
}

// fakeJS implements the two JetStream methods the package uses. Any other call
// reaches the nil embedded interface and panics, which fails the test.
type fakeJS struct {
	jetstream.JetStream
	srv *fakeServer
}

type fakeStream struct {
	jetstream.Stream
	info *jetstream.StreamInfo
}

func (f *fakeStream) CachedInfo() *jetstream.StreamInfo { return f.info }

func (f *fakeJS) Stream(ctx context.Context, name string) (jetstream.Stream, error) {
	s := f.srv
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, "Stream "+name)
	s.ctxValues = append(s.ctxValues, ctx.Value(ctxKey{}))
	s.streamCalls++
	if s.streamErr != nil {
		if err := s.streamErr(s.streamCalls); err != nil {
			return nil, err
		}
	}
	cfg, ok := s.streams[name]
	if !ok {
		return nil, jetstream.ErrStreamNotFound
	}
	if s.noInfo {
		return &fakeStream{}, nil
	}
	return &fakeStream{info: &jetstream.StreamInfo{Config: cfg}}, nil
}

func (f *fakeJS) UpdateStream(ctx context.Context, cfg jetstream.StreamConfig) (jetstream.Stream, error) {
	s := f.srv
	s.mu.Lock()
	s.calls = append(s.calls, "UpdateStream "+cfg.Name)
	s.ctxValues = append(s.ctxValues, ctx.Value(ctxKey{}))
	s.updates = append(s.updates, cloneConfig(cfg))
	onUpdate := s.onUpdate
	s.mu.Unlock()

	if onUpdate != nil {
		if err := onUpdate(s); err != nil {
			return nil, err
		}
	}

	s.mu.Lock()
	if _, ok := s.streams[cfg.Name]; !ok {
		s.mu.Unlock()
		return nil, jetstream.ErrStreamNotFound
	}
	stored := cloneConfig(cfg)
	if s.dropMetadata {
		delete(stored.Metadata, partition.StreamMetaPartitions)
	}
	s.streams[cfg.Name] = stored
	result := &fakeStream{info: &jetstream.StreamInfo{Config: cloneConfig(stored)}}
	afterUpdate := s.afterUpdate
	s.mu.Unlock()

	if afterUpdate != nil {
		afterUpdate(s)
	}
	return result, nil
}

func baseConfig() jetstream.StreamConfig {
	return jetstream.StreamConfig{
		Name: fakeStreamName, Description: "Test events", Subjects: []string{"tests.events.v1.>"},
		Retention: jetstream.LimitsPolicy, Storage: jetstream.FileStorage, Replicas: 1,
		MaxAge: 24 * time.Hour, MaxBytes: 1 << 30, MaxMsgs: -1, MaxMsgSize: -1, MaxConsumers: -1, MaxMsgsPerSubject: -1,
		Discard: jetstream.DiscardOld, Duplicates: 2 * time.Minute, AllowDirect: true,
	}
}

func configWithMetadata(metadata map[string]string) jetstream.StreamConfig {
	c := baseConfig()
	c.Metadata = metadata
	return c
}

func recordedCount(value string) map[string]string {
	return map[string]string{partition.StreamMetaPartitions: value}
}

func assertCalls(t *testing.T, srv *fakeServer, want ...string) {
	t.Helper()
	if calls, _ := srv.recorded(); !slices.Equal(calls, want) {
		t.Errorf("JetStream calls = %q, want %q", calls, want)
	}
}

func assertMismatch(t *testing.T, err error, want partition.MismatchError) {
	t.Helper()
	var got *partition.MismatchError
	if !errors.As(err, &got) {
		t.Fatalf("error %v is not a *MismatchError", err)
	}
	if *got != want {
		t.Errorf("mismatch = %+v, want %+v", *got, want)
	}
}

func assertNotMismatch(t *testing.T, err error) {
	t.Helper()
	var got *partition.MismatchError
	if errors.As(err, &got) {
		t.Errorf("error %v is a MismatchError, want a different failure", err)
	}
}

func TestEnsureStreamPartitionsRecordsTheCount(t *testing.T) {
	for _, partitions := range []int{1, 2, partition.DefaultPartitions, partition.MaxPartitions} {
		for name, metadata := range map[string]map[string]string{
			"no metadata map":     nil,
			"empty metadata map":  {},
			"other metadata kept": {"team": "observability", "_nats.ver": "2.11.0"},
		} {
			t.Run(fmt.Sprintf("%d partitions, %s", partitions, name), func(t *testing.T) {
				orig := configWithMetadata(maps.Clone(metadata))
				srv := newFakeServer(orig)
				ctx := context.WithValue(context.Background(), ctxKey{}, "marker")

				if err := partition.EnsureStreamPartitions(ctx, srv.js(), fakeStreamName, partitions); err != nil {
					t.Fatalf("EnsureStreamPartitions: %v", err)
				}

				// Read, write, read back to confirm the write.
				assertCalls(t, srv, "Stream "+fakeStreamName, "UpdateStream "+fakeStreamName, "Stream "+fakeStreamName)
				_, updates := srv.recorded()
				if len(updates) != 1 {
					t.Fatalf("%d updates, want 1", len(updates))
				}
				// The update resubmits the whole configuration, or JetStream
				// would reset every setting that is left out.
				want := cloneConfig(orig)
				if want.Metadata == nil {
					want.Metadata = map[string]string{}
				}
				want.Metadata[partition.StreamMetaPartitions] = strconv.Itoa(partitions)
				if !reflect.DeepEqual(updates[0], want) {
					t.Errorf("update config = %+v\nwant          %+v", updates[0], want)
				}
				if !reflect.DeepEqual(srv.config(fakeStreamName), want) {
					t.Errorf("stored config = %+v\nwant          %+v", srv.config(fakeStreamName), want)
				}

				n, ok, err := partition.StreamPartitions(ctx, srv.js(), fakeStreamName)
				if n != partitions || !ok || err != nil {
					t.Errorf("StreamPartitions = %d, %v, %v; want %d, true, nil", n, ok, err, partitions)
				}

				for i, v := range srv.ctxValues {
					if v != "marker" {
						t.Errorf("call %d did not receive the caller's context", i)
					}
				}
			})
		}
	}
}

func TestEnsureStreamPartitionsIsIdempotent(t *testing.T) {
	srv := newFakeServer(baseConfig())
	ctx := context.Background()
	for i := 0; i < 3; i++ {
		if err := partition.EnsureStreamPartitions(ctx, srv.js(), fakeStreamName, 64); err != nil {
			t.Fatalf("call %d: %v", i, err)
		}
	}
	// One read-write-read to claim the stream, then a single read per call.
	assertCalls(t, srv,
		"Stream "+fakeStreamName, "UpdateStream "+fakeStreamName, "Stream "+fakeStreamName,
		"Stream "+fakeStreamName, "Stream "+fakeStreamName)
}

func TestEnsureStreamPartitionsMatchingCountDoesNotWrite(t *testing.T) {
	orig := configWithMetadata(recordedCount("32"))
	srv := newFakeServer(orig)
	if err := partition.EnsureStreamPartitions(context.Background(), srv.js(), fakeStreamName, 32); err != nil {
		t.Fatal(err)
	}
	assertCalls(t, srv, "Stream "+fakeStreamName)
	if !reflect.DeepEqual(srv.config(fakeStreamName), orig) {
		t.Error("the stream configuration changed")
	}
}

func TestEnsureStreamPartitionsMismatch(t *testing.T) {
	orig := configWithMetadata(map[string]string{partition.StreamMetaPartitions: "16", "team": "observability"})
	srv := newFakeServer(orig)

	err := partition.EnsureStreamPartitions(context.Background(), srv.js(), fakeStreamName, 64)
	if err == nil {
		t.Fatal("expected an error")
	}
	want := partition.MismatchError{Stream: fakeStreamName, Have: 16, Want: 64}
	assertMismatch(t, err, want)

	// Callers may look for the value form, or wrap the error further.
	var byValue partition.MismatchError
	if !errors.As(err, &byValue) || byValue != want {
		t.Errorf("errors.As into a MismatchError value = %+v", byValue)
	}
	wrapped := fmt.Errorf("start processor: %w", err)
	assertMismatch(t, wrapped, want)
	if !errors.As(wrapped, &byValue) || byValue != want {
		t.Errorf("errors.As into a MismatchError value through a wrapper = %+v", byValue)
	}
	if errors.Is(err, jetstream.ErrStreamNotFound) {
		t.Error("a mismatch is not a missing stream")
	}

	for _, part := range []string{fakeStreamName, "16", "64", partition.StreamMetaPartitions, "restart"} {
		if !strings.Contains(err.Error(), part) {
			t.Errorf("error %q does not mention %q", err, part)
		}
	}

	// Nothing is written, and the recorded count stays what it was.
	assertCalls(t, srv, "Stream "+fakeStreamName)
	if !reflect.DeepEqual(srv.config(fakeStreamName), orig) {
		t.Error("the stream configuration changed")
	}
}

func TestMismatchErrorAs(t *testing.T) {
	want := partition.MismatchError{Stream: "s", Have: 16, Want: 64}
	for name, err := range map[string]error{
		"pointer":         &want,
		"value":           want,
		"wrapped pointer": fmt.Errorf("a: %w", &want),
		"wrapped value":   fmt.Errorf("a: %w", want),
		"joined":          errors.Join(errors.New("other"), &want),
	} {
		t.Run(name, func(t *testing.T) {
			var ptr *partition.MismatchError
			if !errors.As(err, &ptr) || ptr == nil || *ptr != want {
				t.Errorf("errors.As into *MismatchError = %+v", ptr)
			}
			var val partition.MismatchError
			if !errors.As(err, &val) || val != want {
				t.Errorf("errors.As into MismatchError = %+v", val)
			}
		})
	}

	var unrelated *partition.MismatchError
	if errors.As(errors.New("other"), &unrelated) || unrelated != nil {
		t.Error("errors.As matched an unrelated error")
	}
	var otherTarget *fakeServer
	if (partition.MismatchError{}).As(&otherTarget) {
		t.Error("As accepted a target of another type")
	}
}

// Another service may record its count between our read and our write.
func TestEnsureStreamPartitionsRacesWithAnotherWriter(t *testing.T) {
	cause := errors.New("update rejected")
	tests := []struct {
		name  string
		setup func(*fakeServer)
		check func(*testing.T, error)
	}{
		{
			name: "update fails, the same count was recorded meanwhile",
			setup: func(s *fakeServer) {
				s.onUpdate = func(s *fakeServer) error {
					s.setMetadata(fakeStreamName, partition.StreamMetaPartitions, "64")
					return cause
				}
			},
			check: func(t *testing.T, err error) {
				if err != nil {
					t.Errorf("err = %v, want nil", err)
				}
			},
		},
		{
			name: "update fails, another count was recorded meanwhile",
			setup: func(s *fakeServer) {
				s.onUpdate = func(s *fakeServer) error {
					s.setMetadata(fakeStreamName, partition.StreamMetaPartitions, "32")
					return cause
				}
			},
			check: func(t *testing.T, err error) {
				assertMismatch(t, err, partition.MismatchError{Stream: fakeStreamName, Have: 32, Want: 64})
			},
		},
		{
			name: "update succeeds, another count overwrote it",
			setup: func(s *fakeServer) {
				s.afterUpdate = func(s *fakeServer) { s.setMetadata(fakeStreamName, partition.StreamMetaPartitions, "32") }
			},
			check: func(t *testing.T, err error) {
				assertMismatch(t, err, partition.MismatchError{Stream: fakeStreamName, Have: 32, Want: 64})
			},
		},
		{
			name: "update succeeds, the same count overwrote it",
			setup: func(s *fakeServer) {
				s.afterUpdate = func(s *fakeServer) { s.setMetadata(fakeStreamName, partition.StreamMetaPartitions, "64") }
			},
			check: func(t *testing.T, err error) {
				if err != nil {
					t.Errorf("err = %v, want nil", err)
				}
			},
		},
		{
			name: "update fails and nothing was recorded",
			setup: func(s *fakeServer) {
				s.onUpdate = func(*fakeServer) error { return cause }
			},
			check: func(t *testing.T, err error) {
				if !errors.Is(err, cause) {
					t.Errorf("err = %v, want it to wrap the update failure", err)
				}
				assertNotMismatch(t, err)
				if !strings.Contains(err.Error(), fakeStreamName) || !strings.Contains(err.Error(), partition.StreamMetaPartitions) {
					t.Errorf("err = %q lacks the stream name or the metadata key", err)
				}
			},
		},
		{
			name: "update fails and the stream cannot be read again",
			setup: func(s *fakeServer) {
				s.onUpdate = func(*fakeServer) error { return cause }
				s.streamErr = func(n int) error {
					if n >= 2 {
						return errConnLost
					}
					return nil
				}
			},
			check: func(t *testing.T, err error) {
				if !errors.Is(err, cause) {
					t.Errorf("err = %v, want it to wrap the update failure", err)
				}
			},
		},
		{
			name: "update succeeds but the stream cannot be read back",
			setup: func(s *fakeServer) {
				s.streamErr = func(n int) error {
					if n >= 2 {
						return errConnLost
					}
					return nil
				}
			},
			check: func(t *testing.T, err error) {
				if !errors.Is(err, errConnLost) {
					t.Errorf("err = %v, want it to wrap the read failure", err)
				}
				assertNotMismatch(t, err)
			},
		},
		{
			name: "the server drops the metadata",
			setup: func(s *fakeServer) {
				s.dropMetadata = true
			},
			check: func(t *testing.T, err error) {
				if err == nil || !strings.Contains(err.Error(), "2.10") {
					t.Errorf("err = %v, want one that names the required server version", err)
				}
				assertNotMismatch(t, err)
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			orig := baseConfig()
			orig.Metadata = map[string]string{"team": "observability"}
			srv := newFakeServer(orig)
			tt.setup(srv)
			err := partition.EnsureStreamPartitions(context.Background(), srv.js(), fakeStreamName, 64)
			tt.check(t, err)
		})
	}
}

// A failed update must leave the stream as it was: the configuration read from
// the server is never modified in place.
func TestEnsureStreamPartitionsFailedUpdateLeavesStreamUntouched(t *testing.T) {
	orig := configWithMetadata(map[string]string{"team": "observability"})
	srv := newFakeServer(orig)
	srv.onUpdate = func(*fakeServer) error { return errors.New("update rejected") }

	if err := partition.EnsureStreamPartitions(context.Background(), srv.js(), fakeStreamName, 64); err == nil {
		t.Fatal("expected an error")
	}
	if got := srv.config(fakeStreamName); !reflect.DeepEqual(got, orig) {
		t.Errorf("stored config = %+v, want it unchanged: %+v", got, orig)
	}
}

func TestEnsureStreamPartitionsRejectsInvalidCounts(t *testing.T) {
	for _, partitions := range []int{0, -1, -64, partition.MaxPartitions + 1, 100000, math.MaxInt, math.MinInt} {
		t.Run(strconv.Itoa(partitions), func(t *testing.T) {
			srv := newFakeServer(baseConfig())
			err := partition.EnsureStreamPartitions(context.Background(), srv.js(), fakeStreamName, partitions)
			if err == nil {
				t.Fatal("expected an error")
			}
			assertNotMismatch(t, err)
			if !strings.Contains(err.Error(), strconv.Itoa(partitions)) {
				t.Errorf("err = %q, want it to name the count", err)
			}
			// Rejected before JetStream is asked anything.
			assertCalls(t, srv)
		})
	}
}

func TestStreamFunctionsRejectNilJetStream(t *testing.T) {
	ctx := context.Background()
	if err := partition.EnsureStreamPartitions(ctx, nil, fakeStreamName, 64); err == nil {
		t.Error("EnsureStreamPartitions(nil) succeeded")
	}
	if n, ok, err := partition.StreamPartitions(ctx, nil, fakeStreamName); err == nil || ok || n != 0 {
		t.Errorf("StreamPartitions(nil) = %d, %v, %v", n, ok, err)
	}
}

func TestStreamFunctionsOnMissingStream(t *testing.T) {
	srv := newFakeServer(baseConfig())
	ctx := context.Background()

	err := partition.EnsureStreamPartitions(ctx, srv.js(), "nope", 64)
	if !errors.Is(err, jetstream.ErrStreamNotFound) {
		t.Errorf("EnsureStreamPartitions: %v, want it to wrap ErrStreamNotFound", err)
	} else if !strings.Contains(err.Error(), "nope") {
		t.Errorf("EnsureStreamPartitions: %q does not name the stream", err)
	}
	assertNotMismatch(t, err)
	assertCalls(t, srv, "Stream nope") // a missing stream is not created

	n, ok, err := partition.StreamPartitions(ctx, srv.js(), "nope")
	if !errors.Is(err, jetstream.ErrStreamNotFound) || ok || n != 0 {
		t.Errorf("StreamPartitions = %d, %v, %v; want 0, false, ErrStreamNotFound", n, ok, err)
	}
}

func TestStreamFunctionsPassOnReadFailures(t *testing.T) {
	srv := newFakeServer(baseConfig())
	srv.streamErr = func(int) error { return errConnLost }
	ctx := context.Background()

	if err := partition.EnsureStreamPartitions(ctx, srv.js(), fakeStreamName, 64); !errors.Is(err, errConnLost) {
		t.Errorf("EnsureStreamPartitions: %v, want it to wrap the failure", err)
	}
	if _, _, err := partition.StreamPartitions(ctx, srv.js(), fakeStreamName); !errors.Is(err, errConnLost) {
		t.Errorf("StreamPartitions: %v, want it to wrap the failure", err)
	}
	for _, call := range srv.calls {
		if strings.HasPrefix(call, "UpdateStream") {
			t.Error("the stream was updated although it could not be read")
		}
	}
}

func TestStreamFunctionsWithoutStreamInfo(t *testing.T) {
	srv := newFakeServer(baseConfig())
	srv.noInfo = true
	ctx := context.Background()

	if err := partition.EnsureStreamPartitions(ctx, srv.js(), fakeStreamName, 64); err == nil {
		t.Error("EnsureStreamPartitions succeeded without stream info")
	}
	if n, ok, err := partition.StreamPartitions(ctx, srv.js(), fakeStreamName); err == nil || ok || n != 0 {
		t.Errorf("StreamPartitions = %d, %v, %v; want an error", n, ok, err)
	}
	for _, call := range srv.calls {
		if strings.HasPrefix(call, "UpdateStream") {
			t.Error("the stream was updated without knowing its configuration")
		}
	}
}

func TestStreamPartitions(t *testing.T) {
	tests := []struct {
		name     string
		metadata map[string]string
		wantN    int
		wantOK   bool
		wantErr  bool
	}{
		{name: "no metadata"},
		{name: "empty metadata", metadata: map[string]string{}},
		{name: "unrelated metadata", metadata: map[string]string{"team": "observability"}},
		{name: "one", metadata: recordedCount("1"), wantN: 1, wantOK: true},
		{name: "default", metadata: recordedCount("64"), wantN: 64, wantOK: true},
		{name: "upper bound", metadata: recordedCount("1024"), wantN: 1024, wantOK: true},
		{name: "with other metadata", metadata: map[string]string{"team": "x", partition.StreamMetaPartitions: "8"}, wantN: 8, wantOK: true},
		{name: "empty value", metadata: recordedCount(""), wantErr: true},
		{name: "text", metadata: recordedCount("many"), wantErr: true},
		{name: "zero", metadata: recordedCount("0"), wantErr: true},
		{name: "negative", metadata: recordedCount("-1"), wantErr: true},
		{name: "above the bound", metadata: recordedCount("1025"), wantErr: true},
		{name: "fraction", metadata: recordedCount("64.5"), wantErr: true},
		{name: "beyond int32", metadata: recordedCount("4294967297"), wantErr: true},
		{name: "beyond int64", metadata: recordedCount("99999999999999999999"), wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := newFakeServer(configWithMetadata(tt.metadata))
			ctx := context.Background()

			n, ok, err := partition.StreamPartitions(ctx, srv.js(), fakeStreamName)
			if (err != nil) != tt.wantErr || n != tt.wantN || ok != tt.wantOK {
				t.Fatalf("StreamPartitions = %d, %v, %v; want %d, %v, error=%v", n, ok, err, tt.wantN, tt.wantOK, tt.wantErr)
			}
			if tt.wantErr {
				assertNotMismatch(t, err)
				if !strings.Contains(err.Error(), partition.StreamMetaPartitions) {
					t.Errorf("err = %q does not name the metadata key", err)
				}
				// A corrupt value is for an operator to fix: it is neither
				// accepted nor overwritten.
				if err := partition.EnsureStreamPartitions(ctx, srv.js(), fakeStreamName, 64); err == nil {
					t.Error("EnsureStreamPartitions accepted a corrupt value")
				}
				if calls, updates := srv.recorded(); len(updates) != 0 {
					t.Errorf("a corrupt value was overwritten: %q", calls)
				}
			}
			// Reading never changes the stream.
			if calls, _ := srv.recorded(); slices.Contains(calls, "UpdateStream "+fakeStreamName) {
				t.Errorf("StreamPartitions updated the stream: %q", calls)
			}
		})
	}
}

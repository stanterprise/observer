package database

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/testcontainers/testcontainers-go"
	mongocontainer "github.com/testcontainers/testcontainers-go/modules/mongodb"
	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
)

func TestMongoPoolConfigFromEnv(t *testing.T) {
	tests := []struct {
		name    string
		maxSize string
		minSize string
		want    MongoPoolConfig
		wantErr bool
	}{
		{name: "defaults when unset", want: MongoPoolConfig{MaxPoolSize: 50, MinPoolSize: 10}},
		{name: "both set", maxSize: "200", minSize: "20", want: MongoPoolConfig{MaxPoolSize: 200, MinPoolSize: 20}},
		{name: "only max set above the default min", maxSize: "100", want: MongoPoolConfig{MaxPoolSize: 100, MinPoolSize: 10}},
		{name: "only min set", minSize: "30", want: MongoPoolConfig{MaxPoolSize: 50, MinPoolSize: 30}},
		{name: "min zero is allowed", minSize: "0", want: MongoPoolConfig{MaxPoolSize: 50, MinPoolSize: 0}},
		{name: "min equal to max", maxSize: "8", minSize: "8", want: MongoPoolConfig{MaxPoolSize: 8, MinPoolSize: 8}},
		{name: "whitespace is trimmed", maxSize: " 64 ", minSize: " 4 ", want: MongoPoolConfig{MaxPoolSize: 64, MinPoolSize: 4}},
		{name: "small max lowers an unset min", maxSize: "5", want: MongoPoolConfig{MaxPoolSize: 5, MinPoolSize: 5}},
		{name: "max unparsable", maxSize: "lots", wantErr: true},
		{name: "min unparsable", minSize: "few", wantErr: true},
		{name: "max negative", maxSize: "-1", wantErr: true},
		{name: "min negative", minSize: "-5", wantErr: true},
		{name: "max fractional", maxSize: "1.5", wantErr: true},
		{name: "max zero would mean unlimited", maxSize: "0", minSize: "0", wantErr: true},
		{name: "min above explicit max", maxSize: "5", minSize: "6", wantErr: true},
		{name: "max overflows", maxSize: "99999999999999999999", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv(EnvMongoMaxPoolSize, tt.maxSize)
			t.Setenv(EnvMongoMinPoolSize, tt.minSize)

			got, err := MongoPoolConfigFromEnv()
			if (err != nil) != tt.wantErr {
				t.Fatalf("MongoPoolConfigFromEnv() error = %v, wantErr %v", err, tt.wantErr)
			}
			if err == nil && got != tt.want {
				t.Fatalf("MongoPoolConfigFromEnv() = %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestMongoPoolConfigValidate(t *testing.T) {
	if err := DefaultMongoPoolConfig().Validate(); err != nil {
		t.Fatalf("default pool config must be valid: %v", err)
	}
	if got := DefaultMongoPoolConfig(); got.MaxPoolSize != 50 || got.MinPoolSize != 10 {
		t.Fatalf("defaults = %+v, want max 50 / min 10", got)
	}
	if err := (MongoPoolConfig{MaxPoolSize: 0, MinPoolSize: 0}).Validate(); err == nil {
		t.Fatal("max 0 must be rejected: the driver treats it as unlimited")
	}
	if err := (MongoPoolConfig{MaxPoolSize: 3, MinPoolSize: 4}).Validate(); err == nil {
		t.Fatal("min above max must be rejected")
	}
}

func TestClientOptionsAppliesPool(t *testing.T) {
	opts := clientOptions("mongodb://localhost:27017/observer?maxPoolSize=7&minPoolSize=1", MongoPoolConfig{MaxPoolSize: 120, MinPoolSize: 12})
	if opts.MaxPoolSize == nil || *opts.MaxPoolSize != 120 {
		t.Fatalf("MaxPoolSize = %v, want 120 (the configured value wins over the URI)", opts.MaxPoolSize)
	}
	if opts.MinPoolSize == nil || *opts.MinPoolSize != 12 {
		t.Fatalf("MinPoolSize = %v, want 12", opts.MinPoolSize)
	}
	if opts.MaxConnIdleTime == nil || *opts.MaxConnIdleTime != 30*time.Minute {
		t.Fatalf("MaxConnIdleTime = %v, want 30m (unchanged)", opts.MaxConnIdleTime)
	}
}

func TestConnectMongoDBWithPoolRejectsInvalidPoolBeforeConnecting(t *testing.T) {
	// 127.0.0.1:1 is never reachable: a validation error must come back
	// immediately instead of after the 10s connect timeout.
	started := time.Now()
	if _, err := ConnectMongoDBWithPool("mongodb://127.0.0.1:1/observer", MongoPoolConfig{MaxPoolSize: 2, MinPoolSize: 3}, nil); err == nil {
		t.Fatal("expected an error for min > max")
	}
	if elapsed := time.Since(started); elapsed > 2*time.Second {
		t.Fatalf("validation took %v; it must not try to connect", elapsed)
	}
}

func TestConnectMongoDBFromEnvPool(t *testing.T) {
	clearMongoURIEnv := func(t *testing.T) {
		t.Helper()
		t.Setenv("MONGODB_URI", "")
		t.Setenv("MONGO_URI", "")
		t.Setenv("MONGO_HOST", "")
	}

	t.Run("invalid pool settings fail fast when a uri is configured", func(t *testing.T) {
		clearMongoURIEnv(t)
		t.Setenv("MONGODB_URI", "mongodb://127.0.0.1:1/observer")
		t.Setenv(EnvMongoMaxPoolSize, "-3")

		started := time.Now()
		connection, err := ConnectMongoDBFromEnv(nil)
		if err == nil || connection != nil {
			t.Fatalf("ConnectMongoDBFromEnv() = %v, %v; want a configuration error", connection, err)
		}
		if !strings.Contains(err.Error(), EnvMongoMaxPoolSize) {
			t.Fatalf("error %q should name %s", err, EnvMongoMaxPoolSize)
		}
		if elapsed := time.Since(started); elapsed > 2*time.Second {
			t.Fatalf("configuration error took %v; it must not try to connect", elapsed)
		}
	})

	t.Run("no uri keeps running without a database", func(t *testing.T) {
		clearMongoURIEnv(t)
		t.Setenv(EnvMongoMaxPoolSize, "garbage")

		connection, err := ConnectMongoDBFromEnv(nil)
		if err != nil || connection != nil {
			t.Fatalf("ConnectMongoDBFromEnv() = %v, %v; want nil, nil (database is optional)", connection, err)
		}
	})
}

func TestIsIndexNotFound(t *testing.T) {
	if !isIndexNotFound(mongo.CommandError{Code: 27, Name: "IndexNotFound"}) {
		t.Fatal("code 27 must be detected")
	}
	if !isIndexNotFound(mongo.CommandError{Name: "IndexNotFound"}) {
		t.Fatal("name IndexNotFound must be detected")
	}
	if isIndexNotFound(mongo.CommandError{Code: 11000, Name: "DuplicateKey"}) {
		t.Fatal("other command errors must not be swallowed")
	}
	if isIndexNotFound(nil) {
		t.Fatal("nil is not an index-not-found error")
	}
}

func TestIndexKeyEquals(t *testing.T) {
	if !indexKeyEquals(bson.D{{Key: "b", Value: int32(1)}, {Key: "o", Value: int32(1)}}, "b", "o") {
		t.Fatal("{b:1,o:1} must match b,o")
	}
	if indexKeyEquals(bson.D{{Key: "o", Value: int32(1)}, {Key: "b", Value: int32(1)}}, "b", "o") {
		t.Fatal("key order matters for compound indexes")
	}
	if indexKeyEquals(bson.D{{Key: "b", Value: int32(-1)}, {Key: "o", Value: int32(1)}}, "b", "o") {
		t.Fatal("descending keys must not match")
	}
	if indexKeyEquals(bson.D{{Key: "b", Value: int32(1)}}, "b", "o") {
		t.Fatal("a prefix is not the same index")
	}
	if !indexKeyEquals(bson.D{{Key: "ttl_at", Value: int64(1)}}, "ttl_at") {
		t.Fatal("int64 order must match")
	}
}

// startMongoURI starts an isolated mongo:7.0 container and returns its base
// connection string (without a database path). Container tests are opt-in like
// the other integration tests of the repo.
func startMongoURI(t *testing.T) string {
	t.Helper()
	if os.Getenv("OBSERVER_MONGO_TEST") != "1" {
		t.Skip("set OBSERVER_MONGO_TEST=1 to run the live_steps MongoDB integration tests")
	}

	ctx := context.Background()
	container, err := mongocontainer.Run(ctx, "mongo:7.0")
	if err != nil {
		t.Fatalf("start mongo container: %v", err)
	}
	t.Cleanup(func() {
		if err := testcontainers.TerminateContainer(container); err != nil {
			t.Logf("terminate mongo container: %v", err)
		}
	})

	uri, err := container.ConnectionString(ctx)
	if err != nil {
		t.Fatalf("connection string: %v", err)
	}
	return strings.TrimSuffix(uri, "/")
}

func startMongoForTest(t *testing.T) *mongo.Client {
	t.Helper()
	client, err := mongo.Connect(context.Background(), options.Client().ApplyURI(startMongoURI(t)))
	if err != nil {
		t.Fatalf("mongo.Connect: %v", err)
	}
	t.Cleanup(func() { _ = client.Disconnect(context.Background()) })
	return client
}

type liveStepIndex struct {
	Name               string
	Key                bson.D
	ExpireAfterSeconds *int64
}

func listLiveStepIndexes(t *testing.T, connection *MongoDBConnection) []liveStepIndex {
	t.Helper()
	indexes, err := listIndexInfos(context.Background(), connection.LiveStepsCollection())
	if err != nil {
		t.Fatalf("list live_steps indexes: %v", err)
	}
	out := make([]liveStepIndex, 0, len(indexes))
	for _, index := range indexes {
		out = append(out, liveStepIndex{Name: index.Name, Key: index.Key, ExpireAfterSeconds: index.ExpireAfterSeconds})
	}
	return out
}

// countLiveStepIndexes returns how many {b:1,o:1} and ttl_at indexes the
// live_steps collection has.
func countLiveStepIndexes(t *testing.T, connection *MongoDBConnection) (keyIndexes, ttlIndexes int) {
	t.Helper()
	for _, index := range listLiveStepIndexes(t, connection) {
		switch {
		case indexKeyEquals(index.Key, "b", "o"):
			keyIndexes++
		case indexKeyEquals(index.Key, "ttl_at"):
			ttlIndexes++
		}
	}
	return keyIndexes, ttlIndexes
}

func TestEnsureLiveStepsIndexes(t *testing.T) {
	client := startMongoForTest(t)
	ctx := context.Background()
	connection := &MongoDBConnection{
		Client:   client,
		Database: client.Database("observer_live_steps_index_test"),
		logger:   slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)),
	}

	if got := connection.LiveStepsCollection().Name(); got != "live_steps" {
		t.Fatalf("LiveStepsCollection().Name() = %q, want live_steps", got)
	}

	assertIndexes := func(t *testing.T) {
		t.Helper()
		for _, index := range listLiveStepIndexes(t, connection) {
			switch {
			case indexKeyEquals(index.Key, "b", "o"):
				if index.ExpireAfterSeconds != nil {
					t.Fatalf("{b,o} index must not expire: %+v", index)
				}
			case indexKeyEquals(index.Key, "ttl_at"):
				if index.ExpireAfterSeconds == nil || *index.ExpireAfterSeconds != 0 {
					t.Fatalf("ttl_at index must have expireAfterSeconds 0: %+v", index)
				}
			}
		}
		if keyIndexes, ttlIndexes := countLiveStepIndexes(t, connection); keyIndexes != 1 || ttlIndexes != 1 {
			t.Fatalf("want exactly one {b:1,o:1} and one ttl_at index, got %d and %d: %+v", keyIndexes, ttlIndexes, listLiveStepIndexes(t, connection))
		}
	}

	t.Run("creates both indexes", func(t *testing.T) {
		if err := connection.EnsureLiveStepsIndexes(ctx); err != nil {
			t.Fatalf("EnsureLiveStepsIndexes: %v", err)
		}
		assertIndexes(t)

		names := map[string]bool{}
		for _, index := range listLiveStepIndexes(t, connection) {
			names[index.Name] = true
		}
		for _, want := range []string{"_id_", "live_steps_b_o_idx", "live_steps_ttl_at_ttl"} {
			if !names[want] {
				t.Fatalf("missing index %q in %v", want, names)
			}
		}
	})

	t.Run("is idempotent", func(t *testing.T) {
		for i := 0; i < 3; i++ {
			if err := connection.EnsureLiveStepsIndexes(ctx); err != nil {
				t.Fatalf("run %d: %v", i, err)
			}
		}
		assertIndexes(t)
	})

	t.Run("is safe to run concurrently from several processors", func(t *testing.T) {
		fresh := &MongoDBConnection{
			Client:   client,
			Database: client.Database("observer_live_steps_index_concurrent"),
			logger:   connection.logger,
		}
		var wg sync.WaitGroup
		errs := make(chan error, 8)
		for i := 0; i < 8; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				errs <- fresh.EnsureLiveStepsIndexes(ctx)
			}()
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			if err != nil {
				t.Fatalf("concurrent EnsureLiveStepsIndexes: %v", err)
			}
		}
		if keyIndexes, ttlIndexes := countLiveStepIndexes(t, fresh); keyIndexes != 1 || ttlIndexes != 1 {
			t.Fatalf("concurrent creation left %d key and %d ttl indexes", keyIndexes, ttlIndexes)
		}
	})

	t.Run("legacy live_step_buffers indexes are untouched", func(t *testing.T) {
		if err := connection.EnsureLiveStepBufferIndexes(ctx); err != nil {
			t.Fatalf("EnsureLiveStepBufferIndexes: %v", err)
		}
		if err := connection.EnsureLiveStepsIndexes(ctx); err != nil {
			t.Fatalf("EnsureLiveStepsIndexes: %v", err)
		}
		legacy, err := listIndexInfos(ctx, connection.LiveStepBuffersCollection())
		if err != nil {
			t.Fatal(err)
		}
		var ttl, runID bool
		for _, index := range legacy {
			ttl = ttl || (indexKeyEquals(index.Key, "ttl_at") && index.ExpireAfterSeconds != nil)
			runID = runID || indexKeyEquals(index.Key, "run_id")
		}
		if !ttl || !runID {
			t.Fatalf("legacy indexes must stay for the drain period: %+v", legacy)
		}
	})
}

func TestEnsureLiveStepsIndexesReconciles(t *testing.T) {
	client := startMongoForTest(t)
	ctx := context.Background()
	connection := &MongoDBConnection{
		Client:   client,
		Database: client.Database("observer_live_steps_reconcile_test"),
		logger:   slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)),
	}
	steps := connection.LiveStepsCollection()

	// An operator-created ttl_at index that expires documents after an hour
	// would delete live steps long after test.end; it must be replaced.
	if _, err := steps.Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys:    bson.D{{Key: "ttl_at", Value: 1}},
		Options: options.Index().SetName("custom_ttl").SetExpireAfterSeconds(3600),
	}); err != nil {
		t.Fatalf("create stale ttl index: %v", err)
	}
	// An equivalent {b:1,o:1} index under another name is kept, not duplicated.
	if _, err := steps.Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys:    bson.D{{Key: "b", Value: 1}, {Key: "o", Value: 1}},
		Options: options.Index().SetName("custom_b_o"),
	}); err != nil {
		t.Fatalf("create equivalent key index: %v", err)
	}

	if err := connection.EnsureLiveStepsIndexes(ctx); err != nil {
		t.Fatalf("EnsureLiveStepsIndexes: %v", err)
	}

	var ttl, key []liveStepIndex
	for _, index := range listLiveStepIndexes(t, connection) {
		if indexKeyEquals(index.Key, "ttl_at") {
			ttl = append(ttl, index)
		}
		if indexKeyEquals(index.Key, "b", "o") {
			key = append(key, index)
		}
	}
	if len(ttl) != 1 || ttl[0].Name != "live_steps_ttl_at_ttl" || ttl[0].ExpireAfterSeconds == nil || *ttl[0].ExpireAfterSeconds != 0 {
		t.Fatalf("stale ttl index must be replaced by expireAfterSeconds=0, got %+v", ttl)
	}
	if len(key) != 1 || key[0].Name != "custom_b_o" {
		t.Fatalf("equivalent {b,o} index must be kept as is, got %+v", key)
	}

	// Dropping an index that is already gone is what a second processor sees
	// when it reconciles concurrently; it must be recognised as harmless.
	_, err := steps.Indexes().DropOne(ctx, "no_such_index")
	if err == nil || !isIndexNotFound(err) {
		t.Fatalf("dropping a missing index: err = %v, want IndexNotFound", err)
	}
}

func TestConnectMongoDBWithPoolEnsuresLiveStepsIndexes(t *testing.T) {
	uri := startMongoURI(t) + "/observer_pool_test"

	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	connection, err := ConnectMongoDBWithPool(uri, MongoPoolConfig{MaxPoolSize: 7, MinPoolSize: 3}, logger)
	if err != nil {
		t.Fatalf("ConnectMongoDBWithPool(%s): %v", uri, err)
	}
	t.Cleanup(func() { _ = connection.Close(context.Background()) })

	if !strings.Contains(logs.String(), "max_pool_size=7") || !strings.Contains(logs.String(), "min_pool_size=3") {
		t.Fatalf("effective pool sizes must be logged at connect, got: %s", logs.String())
	}
	if n := strings.Count(logs.String(), "connected to mongodb"); n != 1 {
		t.Fatalf("connect must log once, logged %d times", n)
	}

	var keyIndex, ttlIndex bool
	for _, index := range listLiveStepIndexes(t, connection) {
		keyIndex = keyIndex || indexKeyEquals(index.Key, "b", "o")
		ttlIndex = ttlIndex || (indexKeyEquals(index.Key, "ttl_at") && index.ExpireAfterSeconds != nil && *index.ExpireAfterSeconds == 0)
	}
	if !keyIndex || !ttlIndex {
		t.Fatalf("connect must create the live_steps indexes (key=%v ttl=%v)", keyIndex, ttlIndex)
	}
}

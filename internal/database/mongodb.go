package database

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"go.mongodb.org/mongo-driver/bson"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"

	"github.com/stanterprise/observer/internal/telemetry"
)

const defaultMongoStepBufferTTL = 15 * time.Minute

const (
	// EnvMongoMaxPoolSize and EnvMongoMinPoolSize configure the MongoDB driver
	// connection pool read by ConnectMongoDBFromEnv.
	EnvMongoMaxPoolSize = "MONGODB_MAX_POOL_SIZE"
	EnvMongoMinPoolSize = "MONGODB_MIN_POOL_SIZE"

	// DefaultMongoMaxPoolSize and DefaultMongoMinPoolSize are the pool sizes
	// used when the environment does not override them.
	DefaultMongoMaxPoolSize uint64 = 50
	DefaultMongoMinPoolSize uint64 = 10
)

// MongoPoolConfig holds the MongoDB driver connection pool bounds.
type MongoPoolConfig struct {
	MaxPoolSize uint64
	MinPoolSize uint64
}

// DefaultMongoPoolConfig returns the pool bounds used when nothing is configured.
func DefaultMongoPoolConfig() MongoPoolConfig {
	return MongoPoolConfig{MaxPoolSize: DefaultMongoMaxPoolSize, MinPoolSize: DefaultMongoMinPoolSize}
}

// Validate rejects pool bounds the driver would silently treat as "unlimited"
// (max 0) or that can never be satisfied (min greater than max).
func (c MongoPoolConfig) Validate() error {
	if c.MaxPoolSize < 1 {
		return fmt.Errorf("mongodb max pool size (%s) must be at least 1, got %d", EnvMongoMaxPoolSize, c.MaxPoolSize)
	}
	if c.MinPoolSize > c.MaxPoolSize {
		return fmt.Errorf("mongodb min pool size (%s=%d) must not exceed max pool size (%s=%d)",
			EnvMongoMinPoolSize, c.MinPoolSize, EnvMongoMaxPoolSize, c.MaxPoolSize)
	}
	return nil
}

// MongoPoolConfigFromEnv reads MONGODB_MAX_POOL_SIZE and MONGODB_MIN_POOL_SIZE.
// Unset variables keep their defaults (50 and 10). Unparsable or negative
// values, a max below 1, or a min above the max are errors so a bad setting
// fails the service at startup instead of silently degrading it. When only the
// max is configured and it is below the default min, the min is lowered to the
// max rather than rejecting a variable the operator never set.
func MongoPoolConfigFromEnv() (MongoPoolConfig, error) {
	cfg := DefaultMongoPoolConfig()

	maxSize, maxSet, err := parsePoolSizeEnv(EnvMongoMaxPoolSize)
	if err != nil {
		return MongoPoolConfig{}, err
	}
	if maxSet {
		cfg.MaxPoolSize = maxSize
	}

	minSize, minSet, err := parsePoolSizeEnv(EnvMongoMinPoolSize)
	if err != nil {
		return MongoPoolConfig{}, err
	}
	if minSet {
		cfg.MinPoolSize = minSize
	} else if cfg.MinPoolSize > cfg.MaxPoolSize {
		cfg.MinPoolSize = cfg.MaxPoolSize
	}

	if err := cfg.Validate(); err != nil {
		return MongoPoolConfig{}, err
	}
	return cfg, nil
}

func parsePoolSizeEnv(name string) (value uint64, set bool, err error) {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return 0, false, nil
	}
	value, err = strconv.ParseUint(raw, 10, 32)
	if err != nil {
		return 0, false, fmt.Errorf("invalid %s %q: must be a non-negative integer", name, raw)
	}
	return value, true, nil
}

// clientOptions builds the driver options for uri with the given pool bounds.
func clientOptions(uri string, pool MongoPoolConfig) *options.ClientOptions {
	return options.Client().
		ApplyURI(uri).
		SetMaxPoolSize(pool.MaxPoolSize).
		SetMinPoolSize(pool.MinPoolSize).
		SetMaxConnIdleTime(30 * time.Minute).
		SetPoolMonitor(telemetry.MongoPoolMonitor())
}

// MongoDBConnection wraps a MongoDB client and database
type MongoDBConnection struct {
	Client   *mongo.Client
	Database *mongo.Database
	logger   *slog.Logger
}

// ConnectMongoDB connects to MongoDB using the provided URI and the default
// pool bounds (50/10).
// The URI should be in the format: mongodb://[user:pass@]host[:port]/database[?options]
// or mongodb+srv://... for Atlas clusters
func ConnectMongoDB(uri string, logger *slog.Logger) (*MongoDBConnection, error) {
	return ConnectMongoDBWithPool(uri, DefaultMongoPoolConfig(), logger)
}

// ConnectMongoDBWithPool connects to MongoDB using the provided URI and
// connection pool bounds, then ensures the live step indexes exist.
func ConnectMongoDBWithPool(uri string, pool MongoPoolConfig, logger *slog.Logger) (*MongoDBConnection, error) {
	if logger == nil {
		logger = slog.Default()
	}
	if err := pool.Validate(); err != nil {
		return nil, err
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Connect to MongoDB
	client, err := mongo.Connect(ctx, clientOptions(uri, pool))
	if err != nil {
		return nil, fmt.Errorf("connect to mongodb: %w", err)
	}

	// Verify connection with ping
	if err := client.Ping(ctx, nil); err != nil {
		return nil, fmt.Errorf("ping mongodb: %w", err)
	}

	// Extract database name from URI
	dbName := extractDBName(uri)
	if dbName == "" {
		dbName = "observer" // default database name
	}

	logger.Info("connected to mongodb",
		"database", dbName,
		"max_pool_size", pool.MaxPoolSize,
		"min_pool_size", pool.MinPoolSize)

	connection := &MongoDBConnection{
		Client:   client,
		Database: client.Database(dbName),
		logger:   logger,
	}

	if err := connection.EnsureLiveStepBufferIndexes(ctx); err != nil {
		return nil, err
	}
	if err := connection.EnsureLiveStepsIndexes(ctx); err != nil {
		return nil, err
	}

	return connection, nil
}

// ConnectMongoDBFromEnv reads MONGODB_URI or MONGO_URI env variable and connects to MongoDB.
// The connection pool is sized by MONGODB_MAX_POOL_SIZE (default 50) and
// MONGODB_MIN_POOL_SIZE (default 10); invalid values fail fast.
// Returns (nil, nil) if no MongoDB URI is configured.
func ConnectMongoDBFromEnv(logger *slog.Logger) (*MongoDBConnection, error) {
	// Check for MongoDB URI in environment
	uri := os.Getenv("MONGODB_URI")
	if uri == "" {
		uri = os.Getenv("MONGO_URI")
	}
	if uri == "" {
		// Try building from split env vars
		uri = buildMongoURIFromSplitEnv()
	}
	if uri == "" {
		return nil, nil
	}

	pool, err := MongoPoolConfigFromEnv()
	if err != nil {
		return nil, err
	}

	return ConnectMongoDBWithPool(uri, pool, logger)
}

// buildMongoURIFromSplitEnv constructs a MongoDB URI from individual env vars.
// Recognized: MONGO_HOST, MONGO_PORT, MONGO_USER, MONGO_PASSWORD, MONGO_DATABASE, MONGO_AUTH_SOURCE
// Returns empty string if required fields (at least host) are not set.
func buildMongoURIFromSplitEnv() string {
	host := os.Getenv("MONGO_HOST")
	if host == "" {
		return ""
	}

	port := os.Getenv("MONGO_PORT")
	if port == "" {
		port = "27017"
	}

	user := os.Getenv("MONGO_USER")
	password := os.Getenv("MONGO_PASSWORD")
	database := os.Getenv("MONGO_DATABASE")
	if database == "" {
		database = "observer"
	}
	authSource := os.Getenv("MONGO_AUTH_SOURCE")
	if authSource == "" {
		authSource = "admin"
	}

	uri := url.URL{
		Scheme: "mongodb",
		Host:   net.JoinHostPort(host, port),
		Path:   "/" + database,
	}
	if user != "" && password != "" {
		uri.User = url.UserPassword(user, password)
		uri.RawQuery = url.Values{"authSource": []string{authSource}}.Encode()
	}

	return uri.String()
}

// extractDBName extracts the database name from a MongoDB URI.
// For mongodb://host:port/dbname, returns "dbname"
// For mongodb://host:port/dbname?options, returns "dbname"
func extractDBName(uri string) string {
	// Remove scheme prefix
	uri = strings.TrimPrefix(uri, "mongodb://")
	uri = strings.TrimPrefix(uri, "mongodb+srv://")

	// Remove credentials if present
	if atIdx := strings.Index(uri, "@"); atIdx != -1 {
		uri = uri[atIdx+1:]
	}

	// Find the path part (after host:port)
	slashIdx := strings.Index(uri, "/")
	if slashIdx == -1 {
		return ""
	}

	// Extract database name (before query string)
	path := uri[slashIdx+1:]
	if qIdx := strings.Index(path, "?"); qIdx != -1 {
		path = path[:qIdx]
	}

	return path
}

// Close closes the MongoDB connection
func (m *MongoDBConnection) Close(ctx context.Context) error {
	if m.Client != nil {
		if err := m.Client.Disconnect(ctx); err != nil {
			return fmt.Errorf("disconnect mongodb: %w", err)
		}
		m.logger.Info("mongodb connection closed")
	}
	return nil
}

// Collection returns a collection handle for the specified collection name
func (m *MongoDBConnection) Collection(name string) *mongo.Collection {
	return m.Database.Collection(name)
}

// LiveStepBuffersCollection returns the live_step_buffers collection handle used
// for the standalone active-step-buffer contract. It is the legacy
// one-document-per-test buffer, kept readable while in-flight tests drain.
func (m *MongoDBConnection) LiveStepBuffersCollection() *mongo.Collection {
	return m.Collection("live_step_buffers")
}

// LiveStepsCollectionName is the transient per-step collection that replaces
// live_step_buffers for new data.
const LiveStepsCollectionName = "live_steps"

// LiveStepsCollection returns the live_steps collection handle: one document
// per step of an in-flight test attempt.
func (m *MongoDBConnection) LiveStepsCollection() *mongo.Collection {
	return m.Collection(LiveStepsCollectionName)
}

// EnsureLiveStepBufferIndexes creates the TTL and run sweep indexes required by
// the standalone live step buffer collection.
func (m *MongoDBConnection) EnsureLiveStepBufferIndexes(ctx context.Context) error {
	if m == nil || m.Database == nil {
		return fmt.Errorf("mongodb connection is not initialized")
	}

	if err := m.ensureLiveStepBufferTTLIndex(ctx); err != nil {
		return err
	}

	if err := m.ensureLiveStepBufferRunIDIndex(ctx); err != nil {
		return err
	}

	return nil
}

func (m *MongoDBConnection) ensureLiveStepBufferTTLIndex(ctx context.Context) error {
	collection := m.LiveStepBuffersCollection()
	existingIndexes, err := listCollectionIndexes(ctx, collection)
	if err != nil {
		return fmt.Errorf("list live step buffer indexes: %w", err)
	}

	for _, index := range existingIndexes {
		if !hasSingleFieldIndex(index["key"], "ttl_at") {
			continue
		}

		expireAfterSeconds, ok := extractInt64(index["expireAfterSeconds"])
		if ok && expireAfterSeconds == 0 {
			return nil
		}

		name, _ := index["name"].(string)
		if name == "" {
			return fmt.Errorf("found incompatible live step buffer ttl index without a name")
		}

		if _, err := collection.Indexes().DropOne(ctx, name); err != nil {
			return fmt.Errorf("drop incompatible live step buffer ttl index %q: %w", name, err)
		}
		break
	}

	model := mongo.IndexModel{
		Keys: bson.D{{Key: "ttl_at", Value: 1}},
		Options: options.Index().
			SetName("live_step_buffers_ttl_at_ttl").
			SetExpireAfterSeconds(0),
	}

	if _, err := collection.Indexes().CreateOne(ctx, model); err != nil {
		return fmt.Errorf("create live step buffer ttl index: %w", err)
	}

	return nil
}

func (m *MongoDBConnection) ensureLiveStepBufferRunIDIndex(ctx context.Context) error {
	collection := m.LiveStepBuffersCollection()
	existingIndexes, err := listCollectionIndexes(ctx, collection)
	if err != nil {
		return fmt.Errorf("list live step buffer indexes: %w", err)
	}

	for _, index := range existingIndexes {
		if hasSingleFieldIndex(index["key"], "run_id") {
			return nil
		}
	}

	model := mongo.IndexModel{
		Keys: bson.D{{Key: "run_id", Value: 1}},
		Options: options.Index().
			SetName("live_step_buffers_run_id_idx"),
	}

	if _, err := collection.Indexes().CreateOne(ctx, model); err != nil {
		return fmt.Errorf("create live step buffer run_id index: %w", err)
	}

	return nil
}

// liveStepsKeyIndexName and liveStepsTTLIndexName name the live_steps indexes.
const (
	liveStepsKeyIndexName = "live_steps_b_o_idx"
	liveStepsTTLIndexName = "live_steps_ttl_at_ttl"
)

// EnsureLiveStepsIndexes creates the indexes of the live_steps collection:
//
//   - {b:1, o:1}: serves the flush (Find by buffer key sorted by ordinal) and
//     the delete/TTL-refresh by buffer key.
//   - a TTL index on ttl_at (expireAfterSeconds 0): the absolute-expiry backstop
//     for buffers whose test.end never arrives.
//
// It is idempotent and safe to run concurrently from several processors. An
// existing ttl_at index with a different expiry is replaced; an equivalent
// index under another name is kept.
func (m *MongoDBConnection) EnsureLiveStepsIndexes(ctx context.Context) error {
	if m == nil || m.Database == nil {
		return fmt.Errorf("mongodb connection is not initialized")
	}

	collection := m.LiveStepsCollection()
	existing, err := listIndexInfos(ctx, collection)
	if err != nil {
		return fmt.Errorf("list live step indexes: %w", err)
	}

	if !hasIndexKey(existing, "b", "o") {
		model := mongo.IndexModel{
			Keys:    bson.D{{Key: "b", Value: 1}, {Key: "o", Value: 1}},
			Options: options.Index().SetName(liveStepsKeyIndexName),
		}
		if _, err := collection.Indexes().CreateOne(ctx, model); err != nil {
			return fmt.Errorf("create live step buffer key index: %w", err)
		}
	}

	for _, index := range existing {
		if !indexKeyEquals(index.Key, "ttl_at") {
			continue
		}
		if index.ExpireAfterSeconds != nil && *index.ExpireAfterSeconds == 0 {
			return nil
		}
		if index.Name == "" {
			return fmt.Errorf("found incompatible live step ttl index without a name")
		}
		if _, err := collection.Indexes().DropOne(ctx, index.Name); err != nil && !isIndexNotFound(err) {
			return fmt.Errorf("drop incompatible live step ttl index %q: %w", index.Name, err)
		}
		break
	}

	model := mongo.IndexModel{
		Keys: bson.D{{Key: "ttl_at", Value: 1}},
		Options: options.Index().
			SetName(liveStepsTTLIndexName).
			SetExpireAfterSeconds(0),
	}
	if _, err := collection.Indexes().CreateOne(ctx, model); err != nil {
		return fmt.Errorf("create live step ttl index: %w", err)
	}

	return nil
}

// isIndexNotFound reports whether err means the index to drop is already gone,
// for example because another processor reconciled the same collection first.
func isIndexNotFound(err error) bool {
	var commandErr mongo.CommandError
	return errors.As(err, &commandErr) && (commandErr.Code == 27 || commandErr.Name == "IndexNotFound")
}

// indexInfo is the subset of a listIndexes entry the live_steps reconciliation
// needs. Key is a bson.D because the order of compound index keys matters.
type indexInfo struct {
	Name               string `bson:"name"`
	Key                bson.D `bson:"key"`
	ExpireAfterSeconds *int64 `bson:"expireAfterSeconds"`
}

func listIndexInfos(ctx context.Context, collection *mongo.Collection) (indexes []indexInfo, retErr error) {
	cursor, err := collection.Indexes().List(ctx)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err := cursor.Close(ctx); err != nil {
			retErr = errors.Join(retErr, fmt.Errorf("close index cursor: %w", err))
		}
	}()

	if err := cursor.All(ctx, &indexes); err != nil {
		return nil, err
	}
	return indexes, nil
}

func hasIndexKey(indexes []indexInfo, fields ...string) bool {
	for _, index := range indexes {
		if indexKeyEquals(index.Key, fields...) {
			return true
		}
	}
	return false
}

// indexKeyEquals reports whether key is exactly the ascending index over
// fields, in that order.
func indexKeyEquals(key bson.D, fields ...string) bool {
	if len(key) != len(fields) {
		return false
	}
	for i, element := range key {
		if element.Key != fields[i] {
			return false
		}
		if order, ok := extractInt64(element.Value); !ok || order != 1 {
			return false
		}
	}
	return true
}

func listCollectionIndexes(ctx context.Context, collection *mongo.Collection) (indexes []bson.M, retErr error) {
	cursor, err := collection.Indexes().List(ctx)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err := cursor.Close(ctx); err != nil {
			retErr = errors.Join(retErr, fmt.Errorf("close collection index cursor: %w", err))
		}
	}()

	if err := cursor.All(ctx, &indexes); err != nil {
		return nil, err
	}

	return indexes, nil
}

func hasSingleFieldIndex(rawKey interface{}, field string) bool {
	switch key := rawKey.(type) {
	case bson.M:
		if len(key) != 1 {
			return false
		}
		value, ok := key[field]
		if !ok {
			return false
		}
		order, ok := extractInt64(value)
		return ok && order == 1
	case bson.D:
		if len(key) != 1 {
			return false
		}
		order, ok := extractInt64(key[0].Value)
		return key[0].Key == field && ok && order == 1
	default:
		return false
	}
}

func extractInt64(value interface{}) (int64, bool) {
	switch v := value.(type) {
	case int:
		return int64(v), true
	case int32:
		return int64(v), true
	case int64:
		return v, true
	case float64:
		return int64(v), true
	default:
		return 0, false
	}
}

// MongoStepBufferTTL resolves the configured TTL for live step buffers. Invalid
// values fall back to the default so service startup remains safe.
func MongoStepBufferTTL(logger *slog.Logger) time.Duration {
	if logger == nil {
		logger = slog.Default()
	}

	raw := strings.TrimSpace(os.Getenv("MONGO_STEP_BUFFER_TTL"))
	if raw == "" {
		return defaultMongoStepBufferTTL
	}

	if duration, err := time.ParseDuration(raw); err == nil && duration > 0 {
		return duration
	}

	if seconds, err := strconv.Atoi(raw); err == nil && seconds > 0 {
		return time.Duration(seconds) * time.Second
	}

	logger.Warn("invalid MONGO_STEP_BUFFER_TTL; using default", "value", raw, "default", defaultMongoStepBufferTTL.String())
	return defaultMongoStepBufferTTL
}

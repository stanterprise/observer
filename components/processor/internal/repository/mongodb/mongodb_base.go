package mongodb

import (
	"log/slog"
	"time"

	db "github.com/stanterprise/observer/internal/database"
	"go.mongodb.org/mongo-driver/mongo"
)

// MongoRepository handles MongoDB operations for live step buffers.
//
// Two buffers are served:
//   - live_steps (steps): the transient per-step collection that replaces the
//     legacy buffer for all new data (see the *LiveStep* methods).
//   - live_step_buffers (collection): the legacy one-document-per-test buffer
//     (see the ActiveTestSteps/UpsertStep* methods). It stays readable so tests
//     in flight at the cutover do not lose steps.
type MongoRepository struct {
	collection *mongo.Collection
	steps      *mongo.Collection
	logger     *slog.Logger

	opts    Options
	gate    *flushGate
	refresh *refreshLimiter

	// now is the clock used for ttl_at deadlines and refresh limiting.
	now func() time.Time
}

// NewMongoRepository creates a repository bound to the legacy live_step_buffers
// collection. The per-step live_steps collection is derived from the same
// database, and the per-step settings come from the environment
// (MONGO_STEP_BUFFER_TTL, HEAVY_FLUSH_CONCURRENCY); an invalid
// HEAVY_FLUSH_CONCURRENCY logs a warning and keeps the default. Services that
// should fail fast on bad configuration call OptionsFromEnv and use
// NewMongoRepositoryWithOptions instead.
func NewMongoRepository(collection *mongo.Collection, logger *slog.Logger) *MongoRepository {
	if logger == nil {
		logger = slog.Default()
	}
	opts, err := OptionsFromEnv(logger)
	if err != nil {
		logger.Warn("invalid live step buffer settings; using defaults", "error", err)
		opts = defaultOptions(logger)
	}
	return NewMongoRepositoryWithOptions(collection, logger, opts)
}

// NewMongoRepositoryWithOptions creates a repository with explicit per-step
// settings. Unset option fields take their defaults.
func NewMongoRepositoryWithOptions(collection *mongo.Collection, logger *slog.Logger, opts Options) *MongoRepository {
	if logger == nil {
		logger = slog.Default()
	}
	opts = opts.withDefaults(logger)

	var steps *mongo.Collection
	if collection != nil {
		steps = collection.Database().Collection(db.LiveStepsCollectionName)
	}

	return &MongoRepository{
		collection: collection,
		steps:      steps,
		logger:     logger,
		opts:       opts,
		gate:       newFlushGate(opts.HeavyFlushConcurrency),
		refresh:    newRefreshLimiter(opts.StepBufferTTL/3, maxRefreshLimiterKeys),
		now:        time.Now,
	}
}

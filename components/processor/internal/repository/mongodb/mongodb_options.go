package mongodb

import (
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"time"

	db "github.com/stanterprise/observer/internal/database"
)

const (
	// EnvHeavyFlushConcurrency bounds how many heavy live-step flushes may hold
	// their decoded step tree in memory at once.
	EnvHeavyFlushConcurrency = "HEAVY_FLUSH_CONCURRENCY"

	// DefaultHeavyFlushConcurrency is the number of concurrent heavy flushes
	// allowed when HEAVY_FLUSH_CONCURRENCY is not set.
	DefaultHeavyFlushConcurrency = 2

	// DefaultHeavyFlushThreshold is the number of step documents above which a
	// flush counts as heavy. A 2,000-step test decodes with about 3 MB of
	// allocations, so flushes up to this size bypass the concurrency gate
	// entirely; a 20,000-step test allocates over 30 MB while it is loaded and
	// marshalled (measured with minimal steps, more with rich payloads).
	DefaultHeavyFlushThreshold = 2000
)

// Options tunes the per-step live buffer of a MongoRepository. Zero values
// select the defaults.
type Options struct {
	// StepBufferTTL is how long a step document lives after its last write or
	// TTL refresh (MONGO_STEP_BUFFER_TTL, default 15m).
	StepBufferTTL time.Duration

	// HeavyFlushConcurrency is the maximum number of concurrent LoadLiveSteps
	// calls holding more than HeavyFlushThreshold steps (HEAVY_FLUSH_CONCURRENCY,
	// default 2).
	HeavyFlushConcurrency int

	// HeavyFlushThreshold is the step-document count above which a flush must
	// pass the heavy-flush gate (default 2,000).
	HeavyFlushThreshold int
}

func defaultOptions(logger *slog.Logger) Options {
	return Options{
		StepBufferTTL:         db.MongoStepBufferTTL(logger),
		HeavyFlushConcurrency: DefaultHeavyFlushConcurrency,
		HeavyFlushThreshold:   DefaultHeavyFlushThreshold,
	}
}

// withDefaults fills every unset field of o with its default.
func (o Options) withDefaults(logger *slog.Logger) Options {
	defaults := defaultOptions(logger)
	if o.StepBufferTTL <= 0 {
		o.StepBufferTTL = defaults.StepBufferTTL
	}
	if o.HeavyFlushConcurrency < 1 {
		o.HeavyFlushConcurrency = defaults.HeavyFlushConcurrency
	}
	if o.HeavyFlushThreshold < 1 {
		o.HeavyFlushThreshold = defaults.HeavyFlushThreshold
	}
	return o
}

// OptionsFromEnv reads MONGO_STEP_BUFFER_TTL (lenient: an invalid value logs a
// warning and keeps the 15m default, as for the legacy buffer) and
// HEAVY_FLUSH_CONCURRENCY (strict: anything but an integer >= 1 is an error so
// a misconfigured processor fails at startup).
func OptionsFromEnv(logger *slog.Logger) (Options, error) {
	if logger == nil {
		logger = slog.Default()
	}
	opts := defaultOptions(logger)

	raw := strings.TrimSpace(os.Getenv(EnvHeavyFlushConcurrency))
	if raw == "" {
		return opts, nil
	}
	concurrency, err := strconv.Atoi(raw)
	if err != nil || concurrency < 1 {
		return Options{}, fmt.Errorf("invalid %s %q: must be an integer >= 1", EnvHeavyFlushConcurrency, raw)
	}
	opts.HeavyFlushConcurrency = concurrency
	return opts, nil
}

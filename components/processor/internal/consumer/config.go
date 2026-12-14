package consumer

import (
	"fmt"
	"strings"
	"time"

	"github.com/stanterprise/observer/internal/partition"
	"github.com/stanterprise/observer/internal/publisher"
)

// Defaults of the partitioned consumer (plan 4.11).
const (
	DefaultWorkers         = 8
	DefaultAckWait         = 15 * time.Second
	DefaultShutdownTimeout = 25 * time.Second
	DefaultHandlerTimeout  = time.Minute
	DefaultMaxDeliver      = 5
)

// DefaultStatsDebounce (stats_scheduler.go) is the default StatsDebounce.
// DefaultRunEndBarrierTimeout (barrier_sweeper.go) is the default RunEndBarrierTimeout.

// DefaultNakSchedule is the text form of defaultNakSchedule, as accepted by
// ParseNakSchedule.
const DefaultNakSchedule = "250ms,1s,5s,15s"

var defaultNakSchedule = []time.Duration{250 * time.Millisecond, time.Second, 5 * time.Second, 15 * time.Second}

// ParseNakSchedule parses a comma-separated list of positive durations such as
// "250ms,1s,5s,15s".
func ParseNakSchedule(s string) ([]time.Duration, error) {
	var out []time.Duration
	for _, part := range strings.Split(s, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			return nil, fmt.Errorf("nak schedule %q: empty entry", s)
		}
		d, err := time.ParseDuration(part)
		if err != nil {
			return nil, fmt.Errorf("nak schedule %q: %w", s, err)
		}
		if d <= 0 {
			return nil, fmt.Errorf("nak schedule %q: %s is not positive", s, part)
		}
		out = append(out, d)
	}
	return out, nil
}

// normalize fills defaults for unset (zero) fields and rejects invalid values.
// Negative values and out-of-range partition counts are errors rather than
// being silently replaced.
func (cfg *NATSConsumerConfig) normalize() error {
	if cfg.URL == "" {
		return fmt.Errorf("NATS URL is required")
	}
	if cfg.StreamName == "" {
		cfg.StreamName = publisher.DefaultStreamName
	}
	if cfg.SubjectPrefix == "" {
		cfg.SubjectPrefix = publisher.DefaultSubjectPrefix
	}
	if cfg.ConsumerName == "" {
		cfg.ConsumerName = "processor"
	}
	if cfg.DLQSubject == "" {
		cfg.DLQSubject = cfg.SubjectPrefix + ".dlq"
	}
	if cfg.BatchSize <= 0 {
		cfg.BatchSize = 10
	}
	if cfg.MaxWait <= 0 {
		cfg.MaxWait = 5 * time.Second
	}
	if cfg.MaxDeliver <= 0 {
		cfg.MaxDeliver = DefaultMaxDeliver
	}
	if cfg.Partitions == 0 {
		cfg.Partitions = partition.DefaultPartitions
	}
	if cfg.Partitions < 1 || cfg.Partitions > partition.MaxPartitions {
		return fmt.Errorf("partitions %d out of range [1, %d]", cfg.Partitions, partition.MaxPartitions)
	}
	if cfg.Workers < 0 {
		return fmt.Errorf("workers %d must be positive", cfg.Workers)
	}
	if cfg.Workers == 0 {
		cfg.Workers = DefaultWorkers
	}
	if cfg.AckWait < 0 {
		return fmt.Errorf("ack wait %s must be positive", cfg.AckWait)
	}
	if cfg.AckWait == 0 {
		cfg.AckWait = DefaultAckWait
	}
	if cfg.ShutdownTimeout < 0 {
		return fmt.Errorf("shutdown timeout %s must be positive", cfg.ShutdownTimeout)
	}
	if cfg.ShutdownTimeout == 0 {
		cfg.ShutdownTimeout = DefaultShutdownTimeout
	}
	if cfg.HandlerTimeout < 0 {
		return fmt.Errorf("handler timeout %s must be positive", cfg.HandlerTimeout)
	}
	if cfg.HandlerTimeout == 0 {
		cfg.HandlerTimeout = DefaultHandlerTimeout
	}
	if cfg.StatsDebounce < 0 {
		return fmt.Errorf("stats debounce %s must be positive", cfg.StatsDebounce)
	}
	if cfg.StatsDebounce == 0 {
		cfg.StatsDebounce = DefaultStatsDebounce
	}
	if cfg.RunEndBarrierTimeout < 0 {
		return fmt.Errorf("run end barrier timeout %s must be positive", cfg.RunEndBarrierTimeout)
	}
	if cfg.RunEndBarrierTimeout == 0 {
		cfg.RunEndBarrierTimeout = DefaultRunEndBarrierTimeout
	}
	if len(cfg.NakSchedule) == 0 {
		cfg.NakSchedule = defaultNakSchedule
	}
	for _, d := range cfg.NakSchedule {
		if d <= 0 {
			return fmt.Errorf("nak schedule entry %s must be positive", d)
		}
	}
	return nil
}

// ReconciliationConfig holds configuration for event reconciliation
type ReconciliationConfig struct {
	// Enabled controls whether reconciliation is active
	Enabled bool

	// MaxBufferSize is the maximum number of events to buffer per run
	MaxBufferSize int

	// InactivityTTL is the duration after last event before triggering reconciliation
	InactivityTTL time.Duration

	// MaxPasses is the maximum number of reconciliation passes to attempt
	MaxPasses int

	// PassDelay is the delay between reconciliation passes
	PassDelay time.Duration

	// CleanupInterval is how often to check for inactive buffers
	CleanupInterval time.Duration
}

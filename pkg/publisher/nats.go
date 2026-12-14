package publisher

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
	"github.com/stanterprise/observer/pkg/partition"
	"github.com/stanterprise/observer/pkg/telemetry"
	"github.com/stanterprise/proto-go/testsystem/v1/events"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

const (
	// DefaultStreamName is the JetStream stream for test events
	DefaultStreamName = "tests_events"
	// DefaultSubjectPrefix is the subject prefix for test events
	DefaultSubjectPrefix = "tests.events.v1"
)

// NATSPublisher wraps a NATS JetStream connection for publishing events
type NATSPublisher struct {
	nc     *nats.Conn
	js     jetstream.JetStream
	logger *slog.Logger
	stream string
	prefix string
	// partitions is the number of event partitions; 0 selects the legacy
	// single-subject-per-type scheme.
	partitions int
}

// NATSConfig holds configuration for NATS publisher
type NATSConfig struct {
	URL           string
	StreamName    string
	SubjectPrefix string
	// Partitions is the number of event partitions (0..partition.MaxPartitions).
	// Zero (the default) publishes to the legacy "<prefix>.<type>" subjects
	// without partition headers. components/ingestion defaults NATS_PARTITIONS to 64.
	Partitions int
}

// ValidatePartitions reports whether n is a usable partition count (0 = legacy).
func ValidatePartitions(n int) error {
	if n < 0 || n > partition.MaxPartitions {
		return fmt.Errorf("partitions %d out of range [0, %d]", n, partition.MaxPartitions)
	}
	return nil
}

// NewNATSPublisher creates a new NATS JetStream publisher
// If logger is nil, a no-op logger is used
func NewNATSPublisher(cfg NATSConfig, logger *slog.Logger) (*NATSPublisher, error) {
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(&noopWriter{}, nil))
	}

	if cfg.URL == "" {
		return nil, fmt.Errorf("NATS URL is required")
	}

	if cfg.StreamName == "" {
		cfg.StreamName = DefaultStreamName
	}

	if cfg.SubjectPrefix == "" {
		cfg.SubjectPrefix = DefaultSubjectPrefix
	}

	if err := ValidatePartitions(cfg.Partitions); err != nil {
		return nil, err
	}

	// Connect to NATS
	nc, err := nats.Connect(cfg.URL, nats.Name("observer-ingestion"))
	if err != nil {
		return nil, fmt.Errorf("connect to NATS: %w", err)
	}

	// Create JetStream context
	js, err := jetstream.New(nc)
	if err != nil {
		nc.Close()
		return nil, fmt.Errorf("create jetstream context: %w", err)
	}

	p := &NATSPublisher{
		nc:     nc,
		js:     js,
		logger: logger,
		stream: cfg.StreamName,
		prefix: cfg.SubjectPrefix,

		partitions: cfg.Partitions,
	}

	// Ensure stream exists
	ensureCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := p.ensureStream(ensureCtx); err != nil {
		nc.Close()
		return nil, fmt.Errorf("ensure stream: %w", err)
	}

	logger.Info("NATS publisher initialized", "url", cfg.URL, "stream", cfg.StreamName, "partitions", cfg.Partitions)
	return p, nil
}

// Partitions returns the configured partition count (0 = legacy subjects).
func (p *NATSPublisher) Partitions() int { return p.partitions }

// ensureStream creates the JetStream stream if it doesn't exist and, in
// partitioned mode, records/validates the partition count on it.
func (p *NATSPublisher) ensureStream(ctx context.Context) error {
	if err := p.createStreamIfMissing(ctx); err != nil {
		return err
	}
	if p.partitions == 0 {
		return nil
	}
	if err := partition.EnsureStreamPartitions(ctx, p.js, p.stream, p.partitions); err != nil {
		var mismatch *partition.MismatchError
		if errors.As(err, &mismatch) {
			return fmt.Errorf("partition configuration mismatch (NATS_PARTITIONS): %w", err)
		}
		return err
	}
	return nil
}

func (p *NATSPublisher) createStreamIfMissing(ctx context.Context) error {
	// Check if stream exists
	_, err := p.js.Stream(ctx, p.stream)
	if err == nil {
		p.logger.Info("stream already exists", "stream", p.stream)
		return nil
	}

	// Create stream with default configuration
	streamCfg := jetstream.StreamConfig{
		Name:        p.stream,
		Subjects:    []string{p.prefix + ".>"},
		Retention:   jetstream.LimitsPolicy, // Use LimitsPolicy to allow multiple independent consumers
		MaxAge:      24 * time.Hour,         // Keep events for 24 hours
		Storage:     jetstream.FileStorage,
		Replicas:    1,
		Description: "Test execution events stream",
	}

	if p.partitions > 0 {
		streamCfg.Metadata = map[string]string{partition.StreamMetaPartitions: strconv.Itoa(p.partitions)}
	}

	_, err = p.js.CreateStream(ctx, streamCfg)
	if err != nil {
		// Another instance may have created it concurrently; the partition
		// check that follows validates its configuration.
		if errors.Is(err, jetstream.ErrStreamNameAlreadyInUse) {
			return nil
		}
		return fmt.Errorf("create stream: %w", err)
	}

	p.logger.Info("stream created", "stream", p.stream)
	return nil
}

// EventType represents the type of event being published
type EventType string

const (
	EventTypeTestBegin   EventType = "test.begin"
	EventTypeTestEnd     EventType = "test.end"
	EventTypeStepBegin   EventType = "step.begin"
	EventTypeStepEnd     EventType = "step.end"
	EventTypeSuiteBegin  EventType = "suite.begin"
	EventTypeSuiteEnd    EventType = "suite.end"
	EventTypeTestFailure EventType = "test.failure"
	EventTypeTestError   EventType = "test.error"
	EventTypeStdOutput   EventType = "stdout"
	EventTypeStdError    EventType = "stderr"
	EventTypeHeartbeat   EventType = "heartbeat"
	EventTypeRunEnd      EventType = "run.end"
	EventTypeRunStart    EventType = "run.start"
)

// Event represents a generic event wrapper for publishing
type Event struct {
	Type      EventType       `json:"type"`
	Timestamp time.Time       `json:"timestamp"`
	Data      json.RawMessage `json:"data"`
}

// Publish publishes an event to NATS JetStream. It records the duration and
// result (ok, duplicate, error) in the ingestion publish metrics.
func (p *NATSPublisher) Publish(ctx context.Context, eventType EventType, data interface{}) error {
	start := time.Now()
	duplicate, err := p.publish(ctx, eventType, data)
	result := telemetry.ResultOK
	switch {
	case err != nil:
		result = telemetry.ResultError
	case duplicate:
		result = telemetry.ResultDuplicate
	}
	telemetry.Ingestion().Published(string(eventType), result, time.Since(start))
	return err
}

// publish does the work of Publish; duplicate reports that the broker dropped
// the message as a duplicate of an earlier publish.
func (p *NATSPublisher) publish(ctx context.Context, eventType EventType, data interface{}) (duplicate bool, err error) {
	// Marshal the data using protobuf JSON marshaler for proto messages
	var dataBytes []byte

	if protoMsg, ok := data.(proto.Message); ok {
		// Use protojson for protobuf messages to handle oneof fields correctly
		dataBytes, err = protojson.MarshalOptions{
			UseProtoNames:   true,
			EmitUnpopulated: false,
		}.Marshal(protoMsg)
	} else {
		// Fall back to standard JSON for non-protobuf messages
		dataBytes, err = json.Marshal(data)
	}

	if err != nil {
		return false, fmt.Errorf("marshal event data: %w", err)
	}

	// Create event wrapper
	event := Event{
		Type:      eventType,
		Timestamp: time.Now(),
		Data:      dataBytes,
	}

	// Marshal the complete event
	eventBytes, err := json.Marshal(event)
	if err != nil {
		return false, fmt.Errorf("marshal event: %w", err)
	}

	rt, err := resolveRoute(p.prefix, p.partitions, eventType, data)
	if err != nil {
		return false, fmt.Errorf("route event: %w", err)
	}

	if rt.kind == partition.RouteFanOut {
		fanoutStart := time.Now()
		err := p.publishRunEndMarkers(ctx, data, eventBytes)
		telemetry.Ingestion().RunEndFanout(time.Since(fanoutStart))
		return false, err
	}

	msg := &nats.Msg{Subject: rt.subject, Header: rt.header(p.partitions), Data: eventBytes}
	ack, err := p.js.PublishMsg(ctx, msg)
	if err != nil {
		return false, fmt.Errorf("publish to NATS: %w", err)
	}

	p.logger.Debug("event published", "subject", rt.subject, "type", eventType, "size", len(eventBytes))
	return ack != nil && ack.Duplicate, nil
}

// publishRunEndMarkers fans the run.end event out to every partition with
// PublishAsync and waits for all acks. Each marker carries a deterministic
// Nats-Msg-Id, so a retry after a partial failure is deduplicated by JetStream
// (a Duplicate PubAck counts as success).
func (p *NATSPublisher) publishRunEndMarkers(ctx context.Context, data interface{}, eventBytes []byte) error {
	req, ok := data.(*events.TestRunEndEventRequest)
	if !ok || req == nil {
		return fmt.Errorf("route event: run.end needs *events.TestRunEndEventRequest, got %T", data)
	}

	futures := make([]jetstream.PubAckFuture, 0, p.partitions)
	var firstErr error
	for i := 0; i < p.partitions; i++ {
		msg := runEndMarker(p.prefix, p.partitions, i, req.GetRunId(), req.GetExecutionId(), eventBytes)
		f, err := p.js.PublishMsgAsync(msg)
		if err != nil {
			firstErr = fmt.Errorf("publish run.end marker to partition %d: %w", i, err)
			break
		}
		futures = append(futures, f)
	}

	failed := 0
	for i, f := range futures {
		select {
		case <-f.Ok():
		case err := <-f.Err():
			failed++
			if firstErr == nil {
				firstErr = fmt.Errorf("run.end marker for partition %d: %w", i, err)
			}
		case <-ctx.Done():
			return fmt.Errorf("waiting for run.end marker acks: %w", ctx.Err())
		}
	}
	if firstErr != nil {
		return fmt.Errorf("publish run.end markers (%d/%d unacknowledged or failed): %w",
			failed+p.partitions-len(futures), p.partitions, firstErr)
	}

	p.logger.Debug("run.end markers published", "run_id", req.GetRunId(), "execution_id", req.GetExecutionId(),
		"partitions", p.partitions, "size", len(eventBytes))
	return nil
}

// Connected reports whether the NATS connection is currently up.
func (p *NATSPublisher) Connected() bool {
	return p != nil && p.nc != nil && p.nc.IsConnected()
}

// Close closes the NATS connection
func (p *NATSPublisher) Close() error {
	if p.nc != nil {
		p.nc.Close()
		p.logger.Info("NATS publisher closed")
	}
	return nil
}

// noopWriter implements io.Writer but drops logs when no logger provided
type noopWriter struct{}

func (n *noopWriter) Write(p []byte) (int, error) { return len(p), nil }

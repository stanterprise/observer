// Package partition is the single shared implementation of Observer's event
// partitioning contract between ingestion (publisher) and the processor
// (consumers): partition keys and their hash, the NATS subject layout, message
// header names, JetStream message ids and the stream-metadata guard that keeps
// both sides on the same partition count.
//
// Subjects below a configurable prefix (for example "tests.events.v1"):
//
//	<prefix>.p<NN>.<type>   keyed events and run.end markers, NN is the partition
//	<prefix>.live.<type>    stdout, stderr and heartbeat (not partitioned)
//	<prefix>.<type>         legacy scheme, kept only while the old backlog drains
//
// A partition key is (run_id, id) where id is the test id (the suite id for
// suite events, empty for run.start). The partition is FNV-1a/32 of
// "<run_id>/<id>" modulo the partition count. The key rules and the hash are
// a wire contract between independently deployed services: changing either
// reroutes in-flight tests to other partitions and breaks per-test ordering.
package partition

import (
	"errors"
	"fmt"
	"slices"
	"strings"
)

const (
	// DefaultPartitions is the partition count used when none is configured.
	DefaultPartitions = 64
	// MaxPartitions is the largest supported partition count.
	MaxPartitions = 1024

	// HeaderPartition carries the partition a message was published to.
	HeaderPartition = "Obs-Partition"
	// HeaderPartitions carries the partition count in effect at publish time.
	HeaderPartitions = "Obs-Partitions"
	// HeaderMsgID is the JetStream de-duplication header (jetstream.MsgIDHeader).
	HeaderMsgID = "Nats-Msg-Id"

	// StreamMetaPartitions is the stream metadata key that records the
	// partition count the stream is used with.
	StreamMetaPartitions = "observer.partitions"
)

// Event types. The values are the wire names used in the event envelope and
// as the trailing subject tokens; they equal internal/event.EventType.
const (
	TypeRunStart    = "run.start"
	TypeRunEnd      = "run.end"
	TypeSuiteBegin  = "suite.begin"
	TypeSuiteEnd    = "suite.end"
	TypeTestBegin   = "test.begin"
	TypeTestEnd     = "test.end"
	TypeTestFailure = "test.failure"
	TypeTestError   = "test.error"
	TypeStepBegin   = "step.begin"
	TypeStepEnd     = "step.end"
	TypeStdout      = "stdout"
	TypeStderr      = "stderr"
	TypeHeartbeat   = "heartbeat"
)

var allTypes = [...]string{
	TypeRunStart, TypeRunEnd,
	TypeSuiteBegin, TypeSuiteEnd,
	TypeTestBegin, TypeTestEnd, TypeTestFailure, TypeTestError,
	TypeStepBegin, TypeStepEnd,
	TypeStdout, TypeStderr, TypeHeartbeat,
}

// AllTypes returns every event type in a stable order. The slice is a copy.
func AllTypes() []string {
	return slices.Clone(allTypes[:])
}

var (
	// ErrUnknownEventType is returned for event types this package does not know.
	ErrUnknownEventType = errors.New("unknown event type")
	// ErrNotKeyed is returned when a partition key is requested for an event
	// type that is fanned out to all partitions or is live.
	ErrNotKeyed = errors.New("event type has no partition key")
	// ErrInvalidMessage is returned for nil or mismatched proto messages and
	// for malformed JSON payloads.
	ErrInvalidMessage = errors.New("invalid event message")
)

// Route says how an event type is placed on the stream.
type Route int

const (
	// RouteKeyed events go to the one partition selected by their Key.
	RouteKeyed Route = iota
	// RouteFanOut events (run.end) are published to every partition.
	RouteFanOut
	// RouteLive events (stdout, stderr, heartbeat) are not partitioned.
	RouteLive
)

func (r Route) String() string {
	switch r {
	case RouteKeyed:
		return "keyed"
	case RouteFanOut:
		return "fanout"
	case RouteLive:
		return "live"
	}
	return "unknown"
}

// RouteOf reports how events of the given type are routed. It returns an
// error wrapping ErrUnknownEventType for types this package does not know.
func RouteOf(eventType string) (Route, error) {
	r, ok := routeOf(eventType)
	if !ok {
		return Route(-1), fmt.Errorf("%w: %q", ErrUnknownEventType, eventType)
	}
	return r, nil
}

func routeOf(eventType string) (Route, bool) {
	switch eventType {
	case TypeRunStart, TypeSuiteBegin, TypeSuiteEnd, TypeTestBegin, TypeTestEnd,
		TypeTestFailure, TypeTestError, TypeStepBegin, TypeStepEnd:
		return RouteKeyed, true
	case TypeRunEnd:
		return RouteFanOut, true
	case TypeStdout, TypeStderr, TypeHeartbeat:
		return RouteLive, true
	}
	return 0, false
}

// Key is the partition key of an event: the run and, except for run.start, the
// test (or suite) the event belongs to. execution_id is deliberately not part
// of it, so retries and shards of one test stay ordered together.
type Key struct {
	RunID string
	ID    string
}

// String returns RunID+"/"+ID, or just RunID when ID is empty. This is the
// string that is hashed.
func (k Key) String() string {
	if k.ID == "" {
		return k.RunID
	}
	return k.RunID + "/" + k.ID
}

// Partition returns the partition of the key among n partitions. It returns 0
// when n <= 0.
func (k Key) Partition(n int) int {
	if n <= 0 {
		return 0
	}
	h := fnvString(fnvOffset32, k.RunID)
	if k.ID != "" {
		h = fnvString(fnvByte(h, '/'), k.ID)
	}
	return int(uint64(h) % uint64(n))
}

// Index returns the partition of an already built key string among n
// partitions. It returns 0 when n <= 0.
func Index(key string, n int) int {
	if n <= 0 {
		return 0
	}
	return int(uint64(fnvString(fnvOffset32, key)) % uint64(n))
}

// FNV-1a, 32 bit. Inlined so hashing a key allocates nothing.
const (
	fnvOffset32 uint32 = 2166136261
	fnvPrime32  uint32 = 16777619
)

func fnvByte(h uint32, c byte) uint32 {
	return (h ^ uint32(c)) * fnvPrime32
}

func fnvString(h uint32, s string) uint32 {
	for i := range len(s) {
		h = fnvByte(h, s[i])
	}
	return h
}

// ExtractTestID extracts the test id from a test case run id. Step events
// carry step.test_case_id in the form "{runId}-{testId}"; this strips the
// "{runId}-" prefix when present and otherwise returns the input unchanged.
//
// Apply it to step events only: test.* events carry the test id itself, and
// stripping there would split ids that merely start with the run id.
func ExtractTestID(testCaseRunID, runID string) string {
	if runID != "" && len(testCaseRunID) > len(runID) &&
		testCaseRunID[len(runID)] == '-' && strings.HasPrefix(testCaseRunID, runID) {
		return testCaseRunID[len(runID)+1:]
	}
	return testCaseRunID
}

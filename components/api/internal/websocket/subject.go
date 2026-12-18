package websocket

import (
	"strings"

	eventmodel "github.com/stanterprise/observer/internal/event"
)

// liveSubjectToken separates the subject prefix from the type of the
// high-volume live events (stdout, stderr, heartbeat).
const liveSubjectToken = "live"

// knownEventTypes are the event types the relay recognises in a subject.
var knownEventTypes = map[eventmodel.EventType]struct{}{
	eventmodel.EventTypeTestBegin:   {},
	eventmodel.EventTypeTestEnd:     {},
	eventmodel.EventTypeStepBegin:   {},
	eventmodel.EventTypeStepEnd:     {},
	eventmodel.EventTypeSuiteBegin:  {},
	eventmodel.EventTypeSuiteEnd:    {},
	eventmodel.EventTypeTestFailure: {},
	eventmodel.EventTypeTestError:   {},
	eventmodel.EventTypeStdOutput:   {},
	eventmodel.EventTypeStdError:    {},
	eventmodel.EventTypeHeartbeat:   {},
	eventmodel.EventTypeRunEnd:      {},
	eventmodel.EventTypeRunStart:    {},
}

// resolveEventType returns the type of an event. The envelope's own type is
// authoritative; the subject is consulted only when the envelope carries none.
// fromSubject reports whether the returned type came from the subject.
func resolveEventType(envelopeType eventmodel.EventType, subject string) (eventType eventmodel.EventType, fromSubject bool) {
	if envelopeType != "" {
		return envelopeType, false
	}
	if t := eventTypeFromSubject(subject); t != "" {
		return t, true
	}
	return "", false
}

// eventTypeFromSubject derives the event type from a stream subject. Three
// schemes coexist while ingestion migrates to partitioned subjects:
//
//	legacy:      <prefix>.<type>          tests.events.v1.test.begin
//	partitioned: <prefix>.p<NN>.<type>    tests.events.v1.p07.test.begin
//	live:        <prefix>.live.<type>     tests.events.v1.live.stdout
//
// Event types contain dots and the prefix is configurable, so the parse never
// counts tokens. It returns "" when the subject does not name an event, such as
// the dead-letter subject that shares the stream.
func eventTypeFromSubject(subject string) eventmodel.EventType {
	tokens := strings.Split(subject, ".")

	// The longest dotted tail that is a known event type wins, whatever the
	// scheme and however many tokens the prefix has.
	for i := range tokens {
		t := eventmodel.EventType(strings.Join(tokens[i:], "."))
		if _, ok := knownEventTypes[t]; ok {
			return t
		}
	}

	// A type this relay does not know yet is still delimited unambiguously by
	// the partition or live token in front of it.
	for i := len(tokens) - 2; i >= 1; i-- {
		if tokens[i] == liveSubjectToken || isPartitionToken(tokens[i]) {
			return eventmodel.EventType(strings.Join(tokens[i+1:], "."))
		}
	}

	return ""
}

// isPartitionToken reports whether token is a partition marker such as p07.
// The digit count is not fixed so that a larger partition count keeps working.
func isPartitionToken(token string) bool {
	if len(token) < 2 || token[0] != 'p' {
		return false
	}
	for i := 1; i < len(token); i++ {
		if token[i] < '0' || token[i] > '9' {
			return false
		}
	}
	return true
}

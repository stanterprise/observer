package partition

import (
	"crypto/sha256"
	"encoding/hex"
	"strconv"
	"strings"

	"google.golang.org/protobuf/proto"
)

// MessageID returns the JetStream message id (the Nats-Msg-Id header) for the
// request message of a durable event, so that a publish retried within the
// stream's de-duplication window is stored once. The id is derived from the
// event type and the deterministic protobuf encoding of the message: the same
// event always gets the same id, any change to it gets another.
//
// ok is false for events that must not be de-duplicated: stdout, stderr and
// heartbeat (identical repeats are legitimate), run.end (its markers use
// RunEndMarkerID) and unknown types, and for nil messages. The encoding is
// stable for one build of the protobuf runtime, which is all that retries
// within a few minutes need; ids are not a storage format.
func MessageID(eventType string, msg proto.Message) (id string, ok bool) {
	if r, known := routeOf(eventType); !known || r != RouteKeyed {
		return "", false
	}
	if msg == nil || !msg.ProtoReflect().IsValid() {
		return "", false
	}
	b, err := proto.MarshalOptions{Deterministic: true}.Marshal(msg)
	if err != nil {
		return "", false
	}
	h := sha256.New()
	h.Write([]byte(eventType))
	h.Write([]byte{0})
	h.Write(b)
	var sum [sha256.Size]byte
	h.Sum(sum[:0])
	return hex.EncodeToString(sum[:16]), true
}

// markerEscaper keeps RunEndMarkerID injective: ':' separates its parts, and
// CR/LF would be rewritten to spaces when the id travels as a NATS header.
var markerEscaper = strings.NewReplacer("%", "%25", ":", "%3A", "\r", "%0D", "\n", "%0A")

// RunEndMarkerID returns the message id of the run.end marker published to
// partition p: "runend:<run>:<exec>:<p>". Ids that contain no '%', ':', CR or
// LF appear in it verbatim; those characters are percent-encoded so that
// distinct (run, execution, partition) triples never share an id.
func RunEndMarkerID(runID, executionID string, p int) string {
	return "runend:" + markerEscaper.Replace(runID) + ":" + markerEscaper.Replace(executionID) + ":" + strconv.Itoa(p)
}

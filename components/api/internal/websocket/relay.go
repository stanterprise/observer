package websocket

import (
	"encoding/json"
	"sync/atomic"

	"github.com/nats-io/nats.go/jetstream"
	eventmodel "github.com/stanterprise/observer/internal/event"
)

// relayMessage converts one stream message into a WebSocket broadcast and
// settles it with the broker. A message is acknowledged once it was forwarded,
// dropped under backpressure or recognised as a duplicate run.end marker. A
// payload that cannot be decoded is terminated, since redelivery cannot fix it.
func (h *Hub) relayMessage(msg jetstream.Msg) {
	var event eventmodel.Event
	if err := json.Unmarshal(msg.Data(), &event); err != nil {
		h.logger.Error("unmarshal event failed", "subject", msg.Subject(), "error", err)
		if termErr := msg.Term(); termErr != nil {
			h.logger.Warn("terminate message failed", "subject", msg.Subject(), "error", termErr)
		}
		return
	}

	// The envelope type is authoritative; the subject only fills it in when
	// the envelope has none.
	var typeFromSubject bool
	event.Type, typeFromSubject = resolveEventType(event.Type, msg.Subject())

	// Ingestion publishes run.end as one marker per partition. Forward the
	// first marker of each execution and acknowledge the rest unrelayed.
	var key runEndKey
	tracked := false
	if event.Type == eventmodel.EventTypeRunEnd {
		key, tracked = runEndKeyFromData(event.Data)
	}
	if tracked && !h.runEnds.claim(key) {
		h.dedupedRunEnds.Add(1)
		h.logger.Debug("duplicate run.end marker skipped",
			"run_id", key.runID,
			"execution_id", key.executionID,
			"subject", msg.Subject())
		h.ack(msg)
		return
	}

	h.logger.Debug("relaying event to WebSocket clients",
		"type", event.Type,
		"timestamp", event.Timestamp)

	// Normalize protobuf data to camelCase before broadcasting
	payload, err := h.normalizeEventData(&event)
	if err != nil {
		h.logger.Error("normalize event data failed", "error", err, "type", event.Type)
		// Fall back to raw data if normalization fails
		payload = msg.Data()
		if typeFromSubject {
			// The raw envelope has no type. Relay it with the resolved one so
			// that clients and the hub's priority filtering can classify it.
			if resolved, marshalErr := json.Marshal(event); marshalErr == nil {
				payload = resolved
			}
		}
	}

	if !h.enqueueBroadcast(payload, event.Type) && tracked {
		// Nothing reached the hub, so let a later marker of this execution be
		// the one that is forwarded.
		h.runEnds.release(key)
	}
	h.ack(msg)
}

// enqueueBroadcast hands payload to the hub loop without blocking. It reports
// false when the broadcast channel was full and the event was dropped.
func (h *Hub) enqueueBroadcast(payload []byte, eventType eventmodel.EventType) bool {
	select {
	case h.broadcast <- payload:
		return true
	default:
		dropped := atomic.AddInt64(&h.droppedBroadcasts, 1)
		if dropped%50 == 0 { // Log every 50th drop to avoid spam
			h.logger.Warn("broadcast channel full, dropping event",
				"type", eventType,
				"total_dropped_broadcasts", dropped)
		}
		return false
	}
}

// ack acknowledges msg. A failed ack only means the broker redelivers the
// message after AckWait, which is harmless for a relay.
func (h *Hub) ack(msg jetstream.Msg) {
	if err := msg.Ack(); err != nil {
		h.logger.Warn("acknowledge message failed", "subject", msg.Subject(), "error", err)
	}
}

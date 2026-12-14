package publisher

import (
	"fmt"
	"strconv"

	"github.com/nats-io/nats.go"
	eventmodel "github.com/stanterprise/observer/internal/event"
	"github.com/stanterprise/observer/internal/partition"
	"google.golang.org/protobuf/proto"
)

// route is the pure routing decision for one event.
type route struct {
	kind      partition.Route
	subject   string // empty for fan-out
	partition int    // -1 for live and legacy subjects
	msgID     string // empty when the event type has no deterministic id
}

// header returns the NATS headers for the message, or nil in legacy mode.
func (r route) header(partitions int) nats.Header {
	if partitions == 0 {
		return nil
	}
	return buildHeader(partitions, r.partition, r.msgID)
}

func buildHeader(partitions, p int, msgID string) nats.Header {
	h := make(nats.Header, 3)
	h[partition.HeaderPartitions] = []string{strconv.Itoa(partitions)}
	if p >= 0 {
		h[partition.HeaderPartition] = []string{strconv.Itoa(p)}
	}
	if msgID != "" {
		h[partition.HeaderMsgID] = []string{msgID}
	}
	return h
}

// resolveRoute decides subject, partition and message id without touching NATS.
// partitions == 0 selects the legacy scheme for every event type.
func resolveRoute(prefix string, partitions int, eventType eventmodel.EventType, data interface{}) (route, error) {
	t := string(eventType)
	if partitions == 0 {
		return route{kind: partition.RouteKeyed, subject: partition.LegacySubject(prefix, t), partition: -1}, nil
	}

	kind, err := partition.RouteOf(t)
	if err != nil {
		return route{}, err
	}
	switch kind {
	case partition.RouteLive:
		return route{kind: kind, subject: partition.LiveSubject(prefix, t), partition: -1}, nil
	case partition.RouteFanOut:
		return route{kind: kind, partition: -1}, nil
	}

	msg, ok := data.(proto.Message)
	if !ok {
		return route{}, fmt.Errorf("%w: %s event needs a protobuf message, got %T", partition.ErrInvalidMessage, t, data)
	}
	key, err := partition.KeyFromProto(t, msg)
	if err != nil {
		return route{}, err
	}
	p := key.Partition(partitions)
	id, _ := partition.MessageID(t, msg)
	return route{kind: kind, subject: partition.Subject(prefix, p, t), partition: p, msgID: id}, nil
}

// runEndMarker builds the run.end marker for partition p.
func runEndMarker(prefix string, partitions, p int, runID, executionID string, payload []byte) *nats.Msg {
	return &nats.Msg{
		Subject: partition.Subject(prefix, p, partition.TypeRunEnd),
		Header:  buildHeader(partitions, p, partition.RunEndMarkerID(runID, executionID, p)),
		Data:    payload,
	}
}

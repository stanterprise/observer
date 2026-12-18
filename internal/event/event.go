package event

import (
	"encoding/json"
	"time"
)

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

type Event struct {
	Type      EventType       `json:"type"`
	Timestamp time.Time       `json:"timestamp"`
	Data      json.RawMessage `json:"data"`
}

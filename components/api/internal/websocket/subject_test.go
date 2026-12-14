package websocket

import (
	"fmt"
	"testing"

	eventmodel "github.com/stanterprise/observer/internal/event"
)

func TestEventTypeFromSubject(t *testing.T) {
	tests := []struct {
		name    string
		subject string
		want    eventmodel.EventType
	}{
		// Legacy scheme: <prefix>.<type>
		{"legacy test.begin", "tests.events.v1.test.begin", eventmodel.EventTypeTestBegin},
		{"legacy test.end", "tests.events.v1.test.end", eventmodel.EventTypeTestEnd},
		{"legacy step.begin", "tests.events.v1.step.begin", eventmodel.EventTypeStepBegin},
		{"legacy run.start", "tests.events.v1.run.start", eventmodel.EventTypeRunStart},
		{"legacy run.end", "tests.events.v1.run.end", eventmodel.EventTypeRunEnd},
		{"legacy stdout", "tests.events.v1.stdout", eventmodel.EventTypeStdOutput},
		{"legacy heartbeat", "tests.events.v1.heartbeat", eventmodel.EventTypeHeartbeat},

		// Partitioned scheme: <prefix>.p<NN>.<type>
		{"partitioned first partition", "tests.events.v1.p00.test.begin", eventmodel.EventTypeTestBegin},
		{"partitioned last partition", "tests.events.v1.p63.step.end", eventmodel.EventTypeStepEnd},
		{"partitioned suite.begin", "tests.events.v1.p05.suite.begin", eventmodel.EventTypeSuiteBegin},
		{"partitioned run.start", "tests.events.v1.p07.run.start", eventmodel.EventTypeRunStart},
		{"partitioned run.end marker", "tests.events.v1.p12.run.end", eventmodel.EventTypeRunEnd},
		{"partitioned test.failure", "tests.events.v1.p31.test.failure", eventmodel.EventTypeTestFailure},

		// Live scheme: <prefix>.live.<type>
		{"live stdout", "tests.events.v1.live.stdout", eventmodel.EventTypeStdOutput},
		{"live stderr", "tests.events.v1.live.stderr", eventmodel.EventTypeStdError},
		{"live heartbeat", "tests.events.v1.live.heartbeat", eventmodel.EventTypeHeartbeat},

		// The prefix is configurable, so the token count must not matter.
		{"short prefix legacy", "observer.test.begin", eventmodel.EventTypeTestBegin},
		{"short prefix partitioned", "observer.p01.test.end", eventmodel.EventTypeTestEnd},
		{"short prefix live", "observer.live.heartbeat", eventmodel.EventTypeHeartbeat},
		{"long prefix legacy", "a.b.c.d.e.run.end", eventmodel.EventTypeRunEnd},
		{"long prefix partitioned", "a.b.c.d.e.p01.test.end", eventmodel.EventTypeTestEnd},
		{"long prefix live", "a.b.c.d.e.live.stderr", eventmodel.EventTypeStdError},
		{"single token prefix", "events.run.end", eventmodel.EventTypeRunEnd},
		{"prefix token that looks like a partition", "tests.p9.run.end", eventmodel.EventTypeRunEnd},
		{"more than two partition digits", "tests.events.v1.p100.test.begin", eventmodel.EventTypeTestBegin},

		// A type unknown to this relay is still delimited by the partition or
		// live token in front of it.
		{"unknown live type", "tests.events.v1.live.run.finalized", "run.finalized"},
		{"unknown partitioned type", "tests.events.v1.p03.something.new", "something.new"},
		{"unknown single token live type", "tests.events.v1.live.metric", "metric"},

		// Subjects that name no event.
		{"empty subject", "", ""},
		{"dead letter subject", "tests.events.v1.dlq", ""},
		{"prefix only", "tests.events.v1", ""},
		{"partition token without a type", "tests.events.v1.p07", ""},
		{"live token without a type", "tests.events.v1.live", ""},
		{"unknown legacy type", "tests.events.v1.unknown", ""},
		{"single token", "test", ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := eventTypeFromSubject(tt.subject); got != tt.want {
				t.Errorf("eventTypeFromSubject(%q) = %q, want %q", tt.subject, got, tt.want)
			}
		})
	}
}

// Every known event type has to resolve in all three subject schemes.
func TestEventTypeFromSubject_AllKnownTypesInAllSchemes(t *testing.T) {
	if len(knownEventTypes) != 13 {
		t.Fatalf("knownEventTypes has %d entries, want 13 (one per eventmodel.EventType constant)", len(knownEventTypes))
	}

	const prefix = "tests.events.v1"
	for typ := range knownEventTypes {
		subjects := map[string]string{
			"legacy":      fmt.Sprintf("%s.%s", prefix, typ),
			"partitioned": fmt.Sprintf("%s.p%02d.%s", prefix, 42, typ),
			"live":        fmt.Sprintf("%s.live.%s", prefix, typ),
		}
		for scheme, subject := range subjects {
			if got := eventTypeFromSubject(subject); got != typ {
				t.Errorf("%s subject %q resolved to %q, want %q", scheme, subject, got, typ)
			}
		}
	}
}

func TestResolveEventType(t *testing.T) {
	tests := []struct {
		name         string
		envelopeType eventmodel.EventType
		subject      string
		wantType     eventmodel.EventType
		wantFromSubj bool
	}{
		{
			name:         "envelope type with legacy subject",
			envelopeType: eventmodel.EventTypeTestBegin,
			subject:      "tests.events.v1.test.begin",
			wantType:     eventmodel.EventTypeTestBegin,
		},
		{
			name:         "envelope type with partitioned subject",
			envelopeType: eventmodel.EventTypeTestEnd,
			subject:      "tests.events.v1.p07.test.end",
			wantType:     eventmodel.EventTypeTestEnd,
		},
		{
			name:         "envelope type with live subject",
			envelopeType: eventmodel.EventTypeStdOutput,
			subject:      "tests.events.v1.live.stdout",
			wantType:     eventmodel.EventTypeStdOutput,
		},
		{
			name:         "envelope type wins over a conflicting subject",
			envelopeType: eventmodel.EventTypeStepBegin,
			subject:      "tests.events.v1.p00.test.begin",
			wantType:     eventmodel.EventTypeStepBegin,
		},
		{
			name:         "envelope type wins over an unresolvable subject",
			envelopeType: eventmodel.EventTypeRunEnd,
			subject:      "tests.events.v1.dlq",
			wantType:     eventmodel.EventTypeRunEnd,
		},
		{
			name:         "envelope type of a type unknown to the relay is kept",
			envelopeType: "run.finalized",
			subject:      "tests.events.v1.live.run.finalized",
			wantType:     "run.finalized",
		},
		{
			name:         "missing envelope type falls back to legacy subject",
			envelopeType: "",
			subject:      "tests.events.v1.suite.begin",
			wantType:     eventmodel.EventTypeSuiteBegin,
			wantFromSubj: true,
		},
		{
			name:         "missing envelope type falls back to partitioned subject",
			envelopeType: "",
			subject:      "tests.events.v1.p63.run.end",
			wantType:     eventmodel.EventTypeRunEnd,
			wantFromSubj: true,
		},
		{
			name:         "missing envelope type falls back to live subject",
			envelopeType: "",
			subject:      "tests.events.v1.live.heartbeat",
			wantType:     eventmodel.EventTypeHeartbeat,
			wantFromSubj: true,
		},
		{
			name:         "missing envelope type with unresolvable subject stays empty",
			envelopeType: "",
			subject:      "tests.events.v1.dlq",
			wantType:     "",
		},
		{
			name:         "missing envelope type and subject stays empty",
			envelopeType: "",
			subject:      "",
			wantType:     "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotType, fromSubject := resolveEventType(tt.envelopeType, tt.subject)
			if gotType != tt.wantType || fromSubject != tt.wantFromSubj {
				t.Errorf("resolveEventType(%q, %q) = (%q, %v), want (%q, %v)",
					tt.envelopeType, tt.subject, gotType, fromSubject, tt.wantType, tt.wantFromSubj)
			}
		})
	}
}

func TestIsPartitionToken(t *testing.T) {
	tests := []struct {
		token string
		want  bool
	}{
		{"p0", true},
		{"p00", true},
		{"p07", true},
		{"p63", true},
		{"p100", true},
		{"p", false},
		{"", false},
		{"live", false},
		{"v1", false},
		{"p0x", false},
		{"P07", false},
		{"07", false},
		{"p-1", false},
		{"p 1", false},
	}

	for _, tt := range tests {
		t.Run(tt.token, func(t *testing.T) {
			if got := isPartitionToken(tt.token); got != tt.want {
				t.Errorf("isPartitionToken(%q) = %v, want %v", tt.token, got, tt.want)
			}
		})
	}
}

package websocket

import (
	"fmt"
	"testing"

	"github.com/stanterprise/observer/pkg/publisher"
)

func TestEventTypeFromSubject(t *testing.T) {
	tests := []struct {
		name    string
		subject string
		want    publisher.EventType
	}{
		// Legacy scheme: <prefix>.<type>
		{"legacy test.begin", "tests.events.v1.test.begin", publisher.EventTypeTestBegin},
		{"legacy test.end", "tests.events.v1.test.end", publisher.EventTypeTestEnd},
		{"legacy step.begin", "tests.events.v1.step.begin", publisher.EventTypeStepBegin},
		{"legacy run.start", "tests.events.v1.run.start", publisher.EventTypeRunStart},
		{"legacy run.end", "tests.events.v1.run.end", publisher.EventTypeRunEnd},
		{"legacy stdout", "tests.events.v1.stdout", publisher.EventTypeStdOutput},
		{"legacy heartbeat", "tests.events.v1.heartbeat", publisher.EventTypeHeartbeat},

		// Partitioned scheme: <prefix>.p<NN>.<type>
		{"partitioned first partition", "tests.events.v1.p00.test.begin", publisher.EventTypeTestBegin},
		{"partitioned last partition", "tests.events.v1.p63.step.end", publisher.EventTypeStepEnd},
		{"partitioned suite.begin", "tests.events.v1.p05.suite.begin", publisher.EventTypeSuiteBegin},
		{"partitioned run.start", "tests.events.v1.p07.run.start", publisher.EventTypeRunStart},
		{"partitioned run.end marker", "tests.events.v1.p12.run.end", publisher.EventTypeRunEnd},
		{"partitioned test.failure", "tests.events.v1.p31.test.failure", publisher.EventTypeTestFailure},

		// Live scheme: <prefix>.live.<type>
		{"live stdout", "tests.events.v1.live.stdout", publisher.EventTypeStdOutput},
		{"live stderr", "tests.events.v1.live.stderr", publisher.EventTypeStdError},
		{"live heartbeat", "tests.events.v1.live.heartbeat", publisher.EventTypeHeartbeat},

		// The prefix is configurable, so the token count must not matter.
		{"short prefix legacy", "observer.test.begin", publisher.EventTypeTestBegin},
		{"short prefix partitioned", "observer.p01.test.end", publisher.EventTypeTestEnd},
		{"short prefix live", "observer.live.heartbeat", publisher.EventTypeHeartbeat},
		{"long prefix legacy", "a.b.c.d.e.run.end", publisher.EventTypeRunEnd},
		{"long prefix partitioned", "a.b.c.d.e.p01.test.end", publisher.EventTypeTestEnd},
		{"long prefix live", "a.b.c.d.e.live.stderr", publisher.EventTypeStdError},
		{"single token prefix", "events.run.end", publisher.EventTypeRunEnd},
		{"prefix token that looks like a partition", "tests.p9.run.end", publisher.EventTypeRunEnd},
		{"more than two partition digits", "tests.events.v1.p100.test.begin", publisher.EventTypeTestBegin},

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
		t.Fatalf("knownEventTypes has %d entries, want 13 (one per publisher.EventType constant)", len(knownEventTypes))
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
		envelopeType publisher.EventType
		subject      string
		wantType     publisher.EventType
		wantFromSubj bool
	}{
		{
			name:         "envelope type with legacy subject",
			envelopeType: publisher.EventTypeTestBegin,
			subject:      "tests.events.v1.test.begin",
			wantType:     publisher.EventTypeTestBegin,
		},
		{
			name:         "envelope type with partitioned subject",
			envelopeType: publisher.EventTypeTestEnd,
			subject:      "tests.events.v1.p07.test.end",
			wantType:     publisher.EventTypeTestEnd,
		},
		{
			name:         "envelope type with live subject",
			envelopeType: publisher.EventTypeStdOutput,
			subject:      "tests.events.v1.live.stdout",
			wantType:     publisher.EventTypeStdOutput,
		},
		{
			name:         "envelope type wins over a conflicting subject",
			envelopeType: publisher.EventTypeStepBegin,
			subject:      "tests.events.v1.p00.test.begin",
			wantType:     publisher.EventTypeStepBegin,
		},
		{
			name:         "envelope type wins over an unresolvable subject",
			envelopeType: publisher.EventTypeRunEnd,
			subject:      "tests.events.v1.dlq",
			wantType:     publisher.EventTypeRunEnd,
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
			wantType:     publisher.EventTypeSuiteBegin,
			wantFromSubj: true,
		},
		{
			name:         "missing envelope type falls back to partitioned subject",
			envelopeType: "",
			subject:      "tests.events.v1.p63.run.end",
			wantType:     publisher.EventTypeRunEnd,
			wantFromSubj: true,
		},
		{
			name:         "missing envelope type falls back to live subject",
			envelopeType: "",
			subject:      "tests.events.v1.live.heartbeat",
			wantType:     publisher.EventTypeHeartbeat,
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

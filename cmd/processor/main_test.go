package main

import (
	"testing"
	"time"
)

func validRaw() rawConfig {
	return rawConfig{
		url: "nats://x", stream: "s", subjectPrefix: "tests.events.v1", consumer: "processor", dlqSubject: "dlq",
		maxDeliver: "5", ackWait: "15s", partitions: "64", workers: "8",
		nakSchedule: "250ms,1s,5s,15s", legacyDrain: "true",
		shutdownTimeout: "25s", handlerTimeout: "1m", statsDebounce: "1s",
		barrierTimeout: "2m",
	}
}

func TestBuildConsumerConfigUsesCustomSubjectPrefix(t *testing.T) {
	for _, tt := range []struct {
		name       string
		dlqSubject string
		wantDLQ    string
	}{
		{name: "default DLQ", wantDLQ: "custom.events.dlq"},
		{name: "explicit DLQ", dlqSubject: "custom.deadletters", wantDLQ: "custom.deadletters"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			raw := validRaw()
			raw.subjectPrefix = "custom.events"
			raw.dlqSubject = tt.dlqSubject

			cfg, err := buildConsumerConfig(raw)
			if err != nil {
				t.Fatal(err)
			}
			if cfg.SubjectPrefix != "custom.events" || cfg.DLQSubject != tt.wantDLQ {
				t.Fatalf("subject prefix = %q, DLQ subject = %q; want custom.events and %s", cfg.SubjectPrefix, cfg.DLQSubject, tt.wantDLQ)
			}
		})
	}
}

func TestBuildConsumerConfig(t *testing.T) {
	cfg, err := buildConsumerConfig(validRaw())
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Partitions != 64 || cfg.Workers != 8 || !cfg.LegacyDrain || len(cfg.NakSchedule) != 4 || cfg.StatsDebounce != time.Second || cfg.RunEndBarrierTimeout != 2*time.Minute {
		t.Fatalf("unexpected config %+v", cfg)
	}

	bad := map[string]func(*rawConfig){
		"partitions nan":        func(r *rawConfig) { r.partitions = "abc" },
		"partitions zero":       func(r *rawConfig) { r.partitions = "0" },
		"partitions too many":   func(r *rawConfig) { r.partitions = "100000" },
		"workers negative":      func(r *rawConfig) { r.workers = "-1" },
		"ack wait":              func(r *rawConfig) { r.ackWait = "15" },
		"schedule":              func(r *rawConfig) { r.nakSchedule = "1s,x" },
		"legacy drain":          func(r *rawConfig) { r.legacyDrain = "maybe" },
		"shutdown":              func(r *rawConfig) { r.shutdownTimeout = "0s" },
		"stats debounce nan":    func(r *rawConfig) { r.statsDebounce = "fast" },
		"stats debounce zero":   func(r *rawConfig) { r.statsDebounce = "0s" },
		"stats debounce neg":    func(r *rawConfig) { r.statsDebounce = "-1s" },
		"stats debounce bare":   func(r *rawConfig) { r.statsDebounce = "1" },
		"barrier timeout nan":   func(r *rawConfig) { r.barrierTimeout = "soon" },
		"barrier timeout 0":     func(r *rawConfig) { r.barrierTimeout = "0s" },
		"barrier timeout neg":   func(r *rawConfig) { r.barrierTimeout = "-2m" },
		"barrier timeout raw":   func(r *rawConfig) { r.barrierTimeout = "120" },
		"barrier timeout empty": func(r *rawConfig) { r.barrierTimeout = "" },
	}
	for name, mutate := range bad {
		t.Run(name, func(t *testing.T) {
			r := validRaw()
			mutate(&r)
			if _, err := buildConsumerConfig(r); err == nil {
				t.Fatal("expected error")
			}
		})
	}
}

package consumer

import (
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestParseNakSchedule(t *testing.T) {
	got, err := ParseNakSchedule(" 250ms, 1s,5s ,15s")
	if err != nil {
		t.Fatal(err)
	}
	want := []time.Duration{250 * time.Millisecond, time.Second, 5 * time.Second, 15 * time.Second}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for _, bad := range []string{"", "1s,,2s", "abc", "1s,-2s", "0s", "5"} {
		if _, err := ParseNakSchedule(bad); err == nil {
			t.Errorf("ParseNakSchedule(%q) succeeded, want error", bad)
		}
	}
	if def, err := ParseNakSchedule(DefaultNakSchedule); err != nil || !reflect.DeepEqual(def, defaultNakSchedule) {
		t.Fatalf("DefaultNakSchedule = %v, %v; want %v", def, err, defaultNakSchedule)
	}
}

func TestNATSConsumerConfigNormalize(t *testing.T) {
	t.Run("defaults", func(t *testing.T) {
		cfg := NATSConsumerConfig{URL: "nats://x"}
		if err := cfg.normalize(); err != nil {
			t.Fatal(err)
		}
		if cfg.Partitions != 64 || cfg.Workers != 8 || cfg.AckWait != 15*time.Second ||
			cfg.ShutdownTimeout != 25*time.Second || cfg.MaxDeliver != 5 ||
			cfg.ConsumerName != "processor" || cfg.SubjectPrefix != "tests.events.v1" ||
			cfg.DLQSubject != "tests.events.v1.dlq" || cfg.LegacyDrain ||
			!reflect.DeepEqual(cfg.NakSchedule, defaultNakSchedule) {
			t.Fatalf("unexpected defaults: %+v", cfg)
		}
	})
	t.Run("custom subject prefix derives DLQ subject", func(t *testing.T) {
		cfg := NATSConsumerConfig{URL: "nats://x", SubjectPrefix: "custom.events"}
		if err := cfg.normalize(); err != nil {
			t.Fatal(err)
		}
		if cfg.DLQSubject != "custom.events.dlq" {
			t.Fatalf("DLQSubject = %q, want custom.events.dlq", cfg.DLQSubject)
		}
	})
	tests := []struct {
		name    string
		mutate  func(*NATSConsumerConfig)
		wantErr string
	}{
		{"no url", func(c *NATSConsumerConfig) { c.URL = "" }, "URL"},
		{"partitions too many", func(c *NATSConsumerConfig) { c.Partitions = 5000 }, "partitions"},
		{"partitions negative", func(c *NATSConsumerConfig) { c.Partitions = -1 }, "partitions"},
		{"workers negative", func(c *NATSConsumerConfig) { c.Workers = -2 }, "workers"},
		{"ack wait negative", func(c *NATSConsumerConfig) { c.AckWait = -time.Second }, "ack wait"},
		{"shutdown negative", func(c *NATSConsumerConfig) { c.ShutdownTimeout = -time.Second }, "shutdown"},
		{"handler negative", func(c *NATSConsumerConfig) { c.HandlerTimeout = -time.Second }, "handler"},
		{"schedule entry", func(c *NATSConsumerConfig) { c.NakSchedule = []time.Duration{time.Second, 0} }, "nak schedule"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := NATSConsumerConfig{URL: "nats://x"}
			tt.mutate(&cfg)
			err := cfg.normalize()
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("err = %v, want containing %q", err, tt.wantErr)
			}
		})
	}
}

func TestConsumerConfigs(t *testing.T) {
	cfg := engineConfig{ConsumerName: "processor", Prefix: "tests.events.v1", AckWait: 15 * time.Second, MaxDeliver: 5}
	pc := partitionConsumerConfig(cfg, 7)
	if pc.Durable != "processor-p07" || pc.FilterSubject != "tests.events.v1.p07.>" ||
		pc.MaxAckPending != 1 || pc.MaxDeliver != -1 || pc.AckWait != 15*time.Second ||
		len(pc.BackOff) != 0 || len(pc.FilterSubjects) != 0 {
		t.Fatalf("unexpected partition consumer config: %+v", pc)
	}
	if partitionDurable("processor", 63) != "processor-p63" || partitionDurable("x", 123) != "x-p123" {
		t.Fatal("unexpected durable names")
	}
	lc := legacyConsumerConfig(cfg)
	if lc.Durable != "processor" || lc.FilterSubject != "" || lc.MaxDeliver != 5 || lc.MaxAckPending != 1 {
		t.Fatalf("unexpected legacy consumer config: %+v", lc)
	}
	if len(lc.FilterSubjects) == 0 {
		t.Fatal("legacy durable must be narrowed with FilterSubjects")
	}
	for _, s := range lc.FilterSubjects {
		if strings.Contains(s, ".p0") || strings.Contains(s, ".>") || strings.Contains(s, ".live.") {
			t.Fatalf("legacy filter %q would match partitioned or live subjects", s)
		}
	}
}

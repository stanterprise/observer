package consumer

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"net"
	"syscall"
	"testing"
	"time"
)

type sqlStateErr string

func (e sqlStateErr) Error() string    { return "sql error " + string(e) }
func (e sqlStateErr) SQLState() string { return string(e) }

type httpStatusErr int

func (e httpStatusErr) Error() string       { return fmt.Sprintf("HTTP %d", e) }
func (e httpStatusErr) HTTPStatusCode() int { return int(e) }

func TestClassifyError(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want failureClass
	}{
		{"permanent", permanent("bad envelope"), classPermanent},
		{"wrapped permanent", fmt.Errorf("outer: %w", permanent("bad")), classPermanent},
		{"permanent beats infra cause", &permanentError{err: context.DeadlineExceeded}, classPermanent},
		{"deadline", fmt.Errorf("flush: %w", context.DeadlineExceeded), classInfra},
		{"canceled", context.Canceled, classInfra},
		{"net op error", &net.OpError{Op: "dial", Err: errors.New("boom")}, classInfra},
		{"econnrefused", fmt.Errorf("dial: %w", syscall.ECONNREFUSED), classInfra},
		{"bad conn", driver.ErrBadConn, classInfra},
		{"deadlock", fmt.Errorf("upsert: %w", sqlStateErr("40P01")), classInfra},
		{"serialization", sqlStateErr("40001"), classInfra},
		{"connection exception", sqlStateErr("08006"), classInfra},
		{"insufficient resources", sqlStateErr("53300"), classInfra},
		{"admin shutdown", sqlStateErr("57P01"), classInfra},
		{"unique violation is data", sqlStateErr("23505"), classData},
		{"syntax is data", sqlStateErr("42601"), classData},
		{"pool exhausted text", errors.New("pgxpool: connection pool exhausted"), classInfra},
		{"mongo server selection", errors.New("server selection error: context deadline"), classInfra},
		{"S3 throttled", httpStatusErr(429), classInfra},
		{"S3 unavailable", httpStatusErr(503), classInfra},
		{"S3 bad request", httpStatusErr(400), classData},
		{"unmarshal is data", errors.New("unmarshal test begin event: proto: syntax error (unexpected end of input)"), classData},
		{"unknown is data", errors.New("something unexpected"), classData},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := classifyError(tt.err); got != tt.want {
				t.Fatalf("classifyError(%v) = %v, want %v", tt.err, got, tt.want)
			}
		})
	}
}

func TestPlanSettlement(t *testing.T) {
	ms := time.Millisecond
	def := defaultNakSchedule // 250ms, 1s, 5s, 15s
	tests := []struct {
		name      string
		class     failureClass
		delivered uint64
		schedule  []time.Duration
		want      settlement
	}{
		{"data 1st", classData, 1, def, settlement{settleRetry, 250 * ms}},
		{"data 2nd", classData, 2, def, settlement{settleRetry, time.Second}},
		{"data 3rd", classData, 3, def, settlement{settleRetry, 5 * time.Second}},
		{"data 4th goes to DLQ", classData, 4, def, settlement{kind: settleDLQAck}},
		{"data far beyond", classData, 99, def, settlement{kind: settleDLQAck}},
		{"data single entry retries once", classData, 1, []time.Duration{50 * ms}, settlement{settleRetry, 50 * ms}},
		{"data single entry then DLQ", classData, 2, []time.Duration{50 * ms}, settlement{kind: settleDLQAck}},
		{"data zero delivered treated as first", classData, 0, def, settlement{settleRetry, 250 * ms}},
		{"infra 1st skips fast entry", classInfra, 1, def, settlement{settleRetry, time.Second}},
		{"infra 2nd", classInfra, 2, def, settlement{settleRetry, 5 * time.Second}},
		{"infra 3rd capped", classInfra, 3, def, settlement{settleRetry, 15 * time.Second}},
		{"infra never DLQs", classInfra, 100000, def, settlement{settleRetry, 15 * time.Second}},
		{"infra single entry", classInfra, 7, []time.Duration{50 * ms}, settlement{settleRetry, 50 * ms}},
		{"permanent", classPermanent, 1, def, settlement{kind: settleDLQTerm}},
		{"empty schedule uses default", classData, 1, nil, settlement{settleRetry, 250 * ms}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := planSettlement(tt.class, tt.delivered, tt.schedule); got != tt.want {
				t.Fatalf("got %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestPlanLegacySettlement(t *testing.T) {
	tests := []struct {
		name      string
		class     failureClass
		delivered uint64
		want      settlement
	}{
		{"first failure retries at once", classData, 1, settlement{kind: settleRetry}},
		{"infra retries too", classInfra, 4, settlement{kind: settleRetry}},
		{"max deliver reached", classData, 5, settlement{kind: settleDLQAck}},
		{"infra also dead-lettered at max", classInfra, 5, settlement{kind: settleDLQAck}},
		{"permanent", classPermanent, 1, settlement{kind: settleDLQTerm}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := planLegacySettlement(tt.class, tt.delivered, 5); got != tt.want {
				t.Fatalf("got %+v, want %+v", got, tt.want)
			}
		})
	}
}

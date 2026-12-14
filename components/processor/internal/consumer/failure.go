package consumer

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"net"
	"strings"
	"syscall"
	"time"

	"github.com/aws/smithy-go"
	"go.mongodb.org/mongo-driver/mongo"

	"github.com/stanterprise/observer/components/processor/internal/repository/mongodb"
)

// failureClass decides how a failed message is settled (plan 4.3).
type failureClass int

const (
	// classData covers constraint violations and unexpected state. The
	// message is retried on the NAK schedule and dead-lettered afterwards.
	classData failureClass = iota
	// classInfra covers outages of PostgreSQL, MongoDB or the network. The
	// message is retried forever so that an outage never loses events.
	classInfra
	// classPermanent covers messages that can never succeed. They are
	// dead-lettered immediately.
	classPermanent
)

func (c failureClass) String() string {
	switch c {
	case classData:
		return "data"
	case classInfra:
		return "infrastructure"
	case classPermanent:
		return "permanent"
	}
	return "unknown"
}

// permanentError marks an error as not retryable.
type permanentError struct{ err error }

func (e *permanentError) Error() string { return e.err.Error() }
func (e *permanentError) Unwrap() error { return e.err }

func permanent(format string, args ...any) error {
	return &permanentError{err: fmt.Errorf(format, args...)}
}

// classifyError maps a handler or decoding error to a failureClass. Errors it
// does not recognise are data errors: they get a bounded number of retries.
func classifyError(err error) failureClass {
	var perm *permanentError
	switch {
	case err == nil:
		return classData
	case errors.As(err, &perm), errors.Is(err, mongodb.ErrInvalidArgument):
		return classPermanent
	case isInfraError(err):
		return classInfra
	}
	return classData
}

// infraMessages are fragments of errors that drivers surface without a typed
// cause.
var infraMessages = []string{
	"connection refused",
	"connection reset",
	"broken pipe",
	"bad connection",
	"driver: bad connection",
	"connection pool",
	"pool exhausted",
	"too many clients",
	"too many connections",
	"server selection error",
	"no reachable servers",
	"i/o timeout",
	"failed to connect",
	"conn closed",
	"closed pool",
}

func isInfraError(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) ||
		errors.Is(err, sql.ErrConnDone) || errors.Is(err, driver.ErrBadConn) ||
		errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.EPIPE) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return true
	}
	var sqlState interface{ SQLState() string }
	if errors.As(err, &sqlState) && infraSQLState(sqlState.SQLState()) {
		return true
	}
	if mongo.IsNetworkError(err) || mongo.IsTimeout(err) {
		return true
	}
	var responseError interface{ HTTPStatusCode() int }
	if errors.As(err, &responseError) {
		code := responseError.HTTPStatusCode()
		if code == 408 || code == 429 || code >= 500 {
			return true
		}
	}
	var apiError smithy.APIError
	if errors.As(err, &apiError) {
		switch strings.ToLower(apiError.ErrorCode()) {
		case "slowdown", "requesttimeout", "internalerror", "internalfailure",
			"serviceunavailable", "throttling", "throttlingexception",
			"toomanyrequestsexception", "priorrequestnotcomplete",
			"requestlimitexceeded", "requestthrottled", "bandwidthlimitexceeded":
			return true
		}
	}
	msg := strings.ToLower(err.Error())
	for _, frag := range infraMessages {
		if strings.Contains(msg, frag) {
			return true
		}
	}
	return false
}

// infraSQLState reports whether a PostgreSQL SQLSTATE denotes a transient
// condition: deadlock (40P01), serialization failure (40001), connection
// exceptions (class 08), insufficient resources (class 53) and operator
// intervention such as a failover shutdown (57P01 to 57P03).
func infraSQLState(code string) bool {
	switch {
	case code == "40P01", code == "40001":
		return true
	case strings.HasPrefix(code, "08"), strings.HasPrefix(code, "53"):
		return true
	case code == "57P01", code == "57P02", code == "57P03":
		return true
	}
	return false
}

// settleKind is what to do with a failed message.
type settleKind int

const (
	settleRetry   settleKind = iota // NakWithDelay(delay)
	settleDLQAck                    // publish to the DLQ, then Ack
	settleDLQTerm                   // publish to the DLQ, then Term
)

// settlement is the outcome of planSettlement.
type settlement struct {
	kind  settleKind
	delay time.Duration
}

// planSettlement decides how to settle a message that failed with class on its
// delivered-th delivery (1 on the first). The schedule's last entry is the
// delay cap of infrastructure errors. Data errors use the entries before it,
// one retry each, and are dead-lettered after the last of those; with a single
// entry that entry serves both purposes. Infrastructure errors start at the
// second entry (the first is the fast retry for data races) and are never
// dead-lettered.
func planSettlement(class failureClass, delivered uint64, schedule []time.Duration) settlement {
	if len(schedule) == 0 {
		schedule = defaultNakSchedule
	}
	if delivered < 1 {
		delivered = 1
	}
	switch class {
	case classPermanent:
		return settlement{kind: settleDLQTerm}
	case classInfra:
		idx := min(delivered, uint64(len(schedule)-1))
		return settlement{kind: settleRetry, delay: schedule[idx]}
	}
	data := schedule
	if len(schedule) > 1 {
		data = schedule[:len(schedule)-1]
	}
	if delivered > uint64(len(data)) {
		return settlement{kind: settleDLQAck}
	}
	return settlement{kind: settleRetry, delay: data[delivered-1]}
}

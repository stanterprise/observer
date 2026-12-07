package telemetry

import (
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel"
)

const (
	// sdkErrorInterval is how long a repeat of an SDK error is suppressed.
	sdkErrorInterval = time.Minute
	// maxSDKErrors bounds the number of distinct error messages remembered.
	maxSDKErrors = 64
)

// sdkErrors receives the errors reported by the OpenTelemetry SDK, for example
// a failed OTLP export.
var sdkErrors = &sdkErrorHandler{seen: make(map[string]*sdkErrorState)}

// sdkErrorHandler logs SDK errors. The SDK reports the same failure on every
// export interval for as long as it lasts, so a repeat of a message is
// suppressed for a minute and counted into the next log line.
type sdkErrorHandler struct {
	logger atomic.Pointer[slog.Logger]
	once   sync.Once

	mu   sync.Mutex
	seen map[string]*sdkErrorState
}

type sdkErrorState struct {
	logged     time.Time
	suppressed int
}

// use makes logger the destination of the errors (nil selects slog.Default)
// and, the first time, installs the handler as the global OpenTelemetry error
// handler. The previous handler cannot be restored: the OpenTelemetry global
// has no way to read it.
func (h *sdkErrorHandler) use(logger *slog.Logger) {
	h.logger.Store(logger)
	h.once.Do(func() { otel.SetErrorHandler(h) })
}

// Handle implements otel.ErrorHandler.
func (h *sdkErrorHandler) Handle(err error) {
	if err == nil {
		return
	}
	msg := err.Error()
	now := time.Now()

	h.mu.Lock()
	state := h.seen[msg]
	if state != nil && now.Sub(state.logged) < sdkErrorInterval {
		state.suppressed++
		h.mu.Unlock()
		return
	}
	suppressed := 0
	if state == nil {
		if len(h.seen) >= maxSDKErrors {
			clear(h.seen)
		}
		state = new(sdkErrorState)
		h.seen[msg] = state
	} else {
		suppressed = state.suppressed
	}
	state.logged, state.suppressed = now, 0
	h.mu.Unlock()

	logger := h.logger.Load()
	if logger == nil {
		logger = slog.Default()
	}
	attrs := []any{"error", err}
	if suppressed > 0 {
		attrs = append(attrs, "suppressed_repeats", suppressed)
	}
	logger.Warn("OpenTelemetry error", attrs...)
}

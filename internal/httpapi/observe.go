package httpapi

import (
	"context"
	"net/http"
	"time"

	"github.com/jveko/trellis/internal/telemetry"
)

type telemetryEventKey struct{}

func withTelemetryEvent(ctx context.Context, ev *telemetry.Event) context.Context {
	return context.WithValue(ctx, telemetryEventKey{}, ev)
}

func telemetryEventFromContext(ctx context.Context) *telemetry.Event {
	if ctx == nil {
		return nil
	}
	ev, _ := ctx.Value(telemetryEventKey{}).(*telemetry.Event)
	return ev
}

func setProviderUsed(ctx context.Context, providerUsed string) {
	if ev := telemetryEventFromContext(ctx); ev != nil {
		ev.ProviderUsed = providerUsed
	}
}

// recordTelemetryAPIError records the typed error metadata from a writeAPIError
// envelope on the request's telemetry event.
func recordTelemetryAPIError(ctx context.Context, code string, status, retryAfter, providerErrors int, providerRateLimited bool) {
	ev := telemetryEventFromContext(ctx)
	if ev == nil {
		return
	}
	if ev.Error == "" {
		ev.Error = code
	}
	ev.ErrorCode = code
	ev.RetryAfterSeconds = retryAfter
	ev.ProviderErrors = providerErrors
	ev.RateLimited = code == "rate_limited" || code == "quota_exceeded" ||
		status == http.StatusTooManyRequests || providerRateLimited
}

// captureWriter records the response status and byte count while preserving
// streaming support.
type captureWriter struct {
	w      http.ResponseWriter
	status int
	bytes  int
}

func (cw *captureWriter) Header() http.Header {
	return cw.w.Header()
}

func (cw *captureWriter) WriteHeader(status int) {
	if cw.status == 0 {
		cw.status = status
	}
	cw.w.WriteHeader(status)
}

func (cw *captureWriter) Write(p []byte) (int, error) {
	if cw.status == 0 {
		cw.status = http.StatusOK
	}
	n, err := cw.w.Write(p)
	cw.bytes += n
	return n, err
}

func (cw *captureWriter) Flush() {
	if flusher, ok := cw.w.(http.Flusher); ok {
		flusher.Flush()
	}
}

func (cw *captureWriter) Unwrap() http.ResponseWriter {
	return cw.w
}

// validRequestID reports whether id is acceptable as an inbound request ID:
// 1-128 characters drawn from [A-Za-z0-9._-].
func validRequestID(id string) bool {
	if len(id) < 1 || len(id) > 128 {
		return false
	}
	for i := range len(id) {
		switch c := id[i]; {
		case c >= 'A' && c <= 'Z':
		case c >= 'a' && c <= 'z':
		case c >= '0' && c <= '9':
		case c == '.', c == '_', c == '-':
		default:
			return false
		}
	}
	return true
}

func (s *Server) finishTelemetry(cw *captureWriter, ev *telemetry.Event, start time.Time) {
	if s.opts.Telemetry == nil || ev == nil {
		return
	}
	status := cw.status
	if status == 0 {
		status = http.StatusOK
	}
	ev.Status = status
	ev.BytesOut = cw.bytes
	ev.LatencyMS = float64(time.Since(start)) / float64(time.Millisecond)
	ev.CostUSD = telemetry.EstimateCost(ev.ProviderUsed, s.opts.Costs)
	if ev.Path == "/mcp" && status < http.StatusBadRequest {
		return
	}
	s.opts.Telemetry.Enqueue(*ev)
}

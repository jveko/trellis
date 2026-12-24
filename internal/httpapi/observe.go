package httpapi

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/jveko/trellis/internal/extract"
	"github.com/jveko/trellis/internal/provider"
	"github.com/jveko/trellis/internal/search"
	"github.com/jveko/trellis/internal/telemetry"
)

type errorHinter interface {
	Hint() string
}

// errorHint prefers a typed error's actionable hint over a generic fallback.
func errorHint(err error, fallback string) string {
	var hinter errorHinter
	if errors.As(err, &hinter) {
		if hint := strings.TrimSpace(hinter.Hint()); hint != "" {
			return hint
		}
	}
	return fallback
}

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
func recordTelemetryAPIError(ctx context.Context, code, message, details string, status, retryAfter, providerErrors int, providerRateLimited bool) {
	ev := telemetryEventFromContext(ctx)
	if ev == nil {
		return
	}
	if message == "" {
		message = code
	}
	ev.Error = telemetry.TruncateMessage(message, telemetry.MaxErrorMessageRunes)
	ev.ErrorCode = code
	ev.ProviderErrors = providerErrors
	ev.ProviderErrorDetails = details
	ev.RetryAfterSeconds = retryAfter
	ev.RateLimited = code == "rate_limited" || code == "quota_exceeded" ||
		status == http.StatusTooManyRequests || providerRateLimited
}

// recordTelemetryProviderIssues records provider failures on a successful or
// partially degraded response without marking the request itself as failed.
func recordTelemetryProviderIssues(ctx context.Context, providerErrors int, details string) {
	ev := telemetryEventFromContext(ctx)
	if ev == nil || (providerErrors <= 0 && details == "") {
		return
	}
	if providerErrors > 0 {
		ev.ProviderErrors = providerErrors
	}
	if details != "" {
		ev.ProviderErrorDetails = details
	}
}

func searchProviderFailures(errors []search.ProviderError) []telemetry.ProviderFailure {
	if len(errors) == 0 {
		return nil
	}
	failures := make([]telemetry.ProviderFailure, 0, len(errors))
	for i := range errors {
		pe := &errors[i]
		failures = append(failures, telemetry.ProviderFailure{
			Provider:          pe.Provider,
			Code:              string(pe.Code),
			StatusCode:        pe.StatusCode,
			RetryAfterSeconds: pe.RetryAfterSeconds,
		})
	}
	return failures
}

func attemptsProviderFailures(attempts []provider.ErrorInfo) []telemetry.ProviderFailure {
	if len(attempts) == 0 {
		return nil
	}
	failures := make([]telemetry.ProviderFailure, 0, len(attempts))
	for i := range attempts {
		failures = append(failures, providerFailureFromInfo(attempts[i], ""))
	}
	return failures
}

func providerFailureFromInfo(info provider.ErrorInfo, fallbackProvider string) telemetry.ProviderFailure {
	name := info.Provider
	if name == "" {
		name = fallbackProvider
	}
	return telemetry.ProviderFailure{
		Provider:          name,
		Code:              string(info.Code),
		StatusCode:        info.StatusCode,
		RetryAfterSeconds: info.RetryAfterSeconds,
	}
}

// extractProviderFailures summarizes per-URL extraction errors without URLs.
// Per-URL attempts are preferred when recorded.
func extractProviderFailures(errors []extract.URLError) []telemetry.ProviderFailure {
	if len(errors) == 0 {
		return nil
	}
	failures := make([]telemetry.ProviderFailure, 0, len(errors))
	for i := range errors {
		ue := &errors[i]
		if len(ue.Attempts) > 0 {
			for j := range ue.Attempts {
				failures = append(failures, providerFailureFromInfo(ue.Attempts[j], ue.Provider))
			}
			continue
		}
		failures = append(failures, telemetry.ProviderFailure{
			Provider:          ue.Provider,
			Code:              string(ue.Code),
			StatusCode:        ue.StatusCode,
			RetryAfterSeconds: ue.RetryAfterSeconds,
		})
	}
	return failures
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

// finishTelemetry finalizes the request event, enqueues it when telemetry is
// enabled, and emits one structured log record for failed or degraded
// requests.
func (s *Server) finishTelemetry(cw *captureWriter, ev *telemetry.Event, start time.Time, panicked any, panicStack string) {
	if ev == nil {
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
	if s.opts.Telemetry != nil && (ev.Path != "/mcp" || status >= http.StatusBadRequest) {
		s.opts.Telemetry.Enqueue(*ev)
	}
	if s.opts.Logger == nil {
		return
	}
	failed := panicked != nil || status >= http.StatusBadRequest || ev.Error != "" || ev.ErrorCode != "" || ev.ProviderErrors > 0
	if !failed {
		return
	}
	message := "request failed"
	level := slog.LevelWarn
	switch {
	case panicked != nil:
		message = "panic serving request"
		level = slog.LevelError
	case status < http.StatusBadRequest && ev.ProviderErrors > 0:
		message = "request completed with provider errors"
	}
	if status >= http.StatusInternalServerError || ev.ErrorCode == "internal_error" {
		level = slog.LevelError
	}
	args := make([]any, 0, 28)
	args = append(args,
		"request_id", ev.RequestID,
		"method", ev.Method,
		"path", ev.Path,
		"status", status,
		"latency_ms", ev.LatencyMS,
	)
	if ev.TokenID > 0 {
		args = append(args, "token_id", ev.TokenID)
	}
	if ev.ErrorCode != "" {
		args = append(args, "error_code", ev.ErrorCode)
	}
	if ev.Error != "" {
		args = append(args, "error", ev.Error)
	}
	if ev.ProviderUsed != "" {
		args = append(args, "provider_used", ev.ProviderUsed)
	}
	if ev.ProviderErrors > 0 {
		args = append(args, "provider_errors", ev.ProviderErrors)
	}
	if ev.ProviderErrorDetails != "" {
		args = append(args, "provider_error_details", ev.ProviderErrorDetails)
	}
	if panicked != nil {
		args = append(args, "panic", panicked, "stack", panicStack)
	}
	s.opts.Logger.Log(context.Background(), level, message, args...)
}

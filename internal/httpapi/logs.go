package httpapi

import (
	"context"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/jveko/trellis/internal/reqid"
	"github.com/jveko/trellis/internal/store"
)

const (
	defaultLogsSince = 24 * time.Hour
	defaultLogsLimit = 20
	maxLogsLimit     = 1000
)

// RequestLogReader queries persisted request telemetry for the stats and
// errors admin endpoints.
type RequestLogReader interface {
	RequestStats(time.Time) ([]store.RequestStat, error)
	RequestLogs(store.RequestLogFilter) ([]store.RequestLogEntry, error)
	RequestLogErrorBreakdown(time.Duration) (map[string]int64, error)
	RequestLogRateLimitedCount(time.Duration) (int64, error)
	RequestLogProviderErrorCount(time.Duration) (int64, error)
}

type statsBreakdownEnvelope struct {
	ErrorCodes          map[string]int64 `json:"error_codes"`
	RateLimitedRequests int64            `json:"rate_limited_requests"`
	ProviderErrors      int64            `json:"provider_errors"`
}

type statsEnvelope struct {
	Since     string                 `json:"since"`
	Stats     []store.RequestStat    `json:"stats"`
	Breakdown statsBreakdownEnvelope `json:"breakdown"`
}

type errorsEnvelope struct {
	Since   string                  `json:"since"`
	Limit   int                     `json:"limit"`
	Entries []store.RequestLogEntry `json:"entries"`
}

// handleStats serves GET /v1/stats with aggregated request telemetry and an
// error breakdown for the requested window.
func (s *Server) handleStats(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	since, message := parseLogsSince(r.URL.Query())
	if message != "" {
		writeError(ctx, w, http.StatusBadRequest, "invalid_request", message)
		return
	}
	cutoff := time.Now().Add(-since)
	stats, err := s.opts.RequestLogs.RequestStats(cutoff)
	if err != nil {
		s.writeLogsError(ctx, w, err)
		return
	}
	errorCodes, err := s.opts.RequestLogs.RequestLogErrorBreakdown(since)
	if err != nil {
		s.writeLogsError(ctx, w, err)
		return
	}
	rateLimited, err := s.opts.RequestLogs.RequestLogRateLimitedCount(since)
	if err != nil {
		s.writeLogsError(ctx, w, err)
		return
	}
	providerErrors, err := s.opts.RequestLogs.RequestLogProviderErrorCount(since)
	if err != nil {
		s.writeLogsError(ctx, w, err)
		return
	}
	if stats == nil {
		stats = []store.RequestStat{}
	}
	if errorCodes == nil {
		errorCodes = map[string]int64{}
	}
	writeAdminJSON(w, http.StatusOK, statsEnvelope{
		Since: since.String(),
		Stats: stats,
		Breakdown: statsBreakdownEnvelope{
			ErrorCodes:          errorCodes,
			RateLimitedRequests: rateLimited,
			ProviderErrors:      providerErrors,
		},
	})
}

// handleErrors serves GET /v1/errors with filtered failed or degraded request
// log rows for the requested window.
func (s *Server) handleErrors(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	q := r.URL.Query()
	since, message := parseLogsSince(q)
	if message != "" {
		writeError(ctx, w, http.StatusBadRequest, "invalid_request", message)
		return
	}
	limit, message := parseLogsLimit(q)
	if message != "" {
		writeError(ctx, w, http.StatusBadRequest, "invalid_request", message)
		return
	}
	statusRaw := q.Get("status")
	minStatus, maxStatus, ok := parseStatusFilter(statusRaw)
	if !ok || (q.Has("status") && statusRaw == "") {
		writeError(ctx, w, http.StatusBadRequest, "invalid_request", "status must be an HTTP status code 100-599 or a class like 4xx or 5xx")
		return
	}
	entries, err := s.opts.RequestLogs.RequestLogs(store.RequestLogFilter{
		Since:      time.Now().Add(-since),
		Limit:      limit,
		ErrorCode:  q.Get("code"),
		Path:       q.Get("path"),
		Tool:       q.Get("tool"),
		Provider:   q.Get("provider"),
		MinStatus:  minStatus,
		MaxStatus:  maxStatus,
		FailedOnly: true,
	})
	if err != nil {
		s.writeLogsError(ctx, w, err)
		return
	}
	if entries == nil {
		entries = []store.RequestLogEntry{}
	}
	writeAdminJSON(w, http.StatusOK, errorsEnvelope{
		Since:   since.String(),
		Limit:   limit,
		Entries: entries,
	})
}

func (s *Server) writeLogsError(ctx context.Context, w http.ResponseWriter, err error) {
	if s.opts.Logger != nil {
		s.opts.Logger.Error("request log query failed", "request_id", reqid.FromContext(ctx), "error", err)
	}
	writeError(ctx, w, http.StatusInternalServerError, "internal_error", "internal server error")
}

func parseLogsSince(q url.Values) (time.Duration, string) {
	const invalid = "since must be a positive duration like 24h"
	if !q.Has("since") {
		return defaultLogsSince, ""
	}
	raw := q.Get("since")
	if raw == "" {
		return 0, invalid
	}
	since, err := time.ParseDuration(raw)
	if err != nil || since <= 0 {
		return 0, invalid
	}
	return since, ""
}

func parseLogsLimit(q url.Values) (int, string) {
	const invalid = "limit must be an integer between 1 and 1000"
	if !q.Has("limit") {
		return defaultLogsLimit, ""
	}
	raw := q.Get("limit")
	if raw == "" {
		return 0, invalid
	}
	limit, err := strconv.Atoi(raw)
	if err != nil || limit < 1 || limit > maxLogsLimit {
		return 0, invalid
	}
	return limit, ""
}

func parseStatusFilter(raw string) (minStatus, maxStatus int, ok bool) {
	if raw == "" {
		return 0, 0, true
	}
	lower := strings.ToLower(raw)
	if len(lower) == 3 && lower[1:] == "xx" && lower[0] >= '1' && lower[0] <= '5' {
		base := int(lower[0]-'0') * 100
		return base, base + 99, true
	}
	status, err := strconv.Atoi(lower)
	if err != nil || status < 100 || status > 599 {
		return 0, 0, false
	}
	return status, status, true
}

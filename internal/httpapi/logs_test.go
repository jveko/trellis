package httpapi

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/jveko/trellis/internal/store"
	"github.com/jveko/trellis/internal/tokenauth"
)

var _ RequestLogReader = (*stubRequestLogs)(nil)

type stubRequestLogs struct {
	statsFn          func(time.Time) ([]store.RequestStat, error)
	logsFn           func(store.RequestLogFilter) ([]store.RequestLogEntry, error)
	breakdownFn      func(time.Duration) (map[string]int64, error)
	rateLimitedFn    func(time.Duration) (int64, error)
	providerErrorsFn func(time.Duration) (int64, error)

	statsCalls          []time.Time
	logsFilters         []store.RequestLogFilter
	breakdownCalls      []time.Duration
	rateLimitedCalls    []time.Duration
	providerErrorsCalls []time.Duration
}

func (s *stubRequestLogs) RequestStats(since time.Time) ([]store.RequestStat, error) {
	s.statsCalls = append(s.statsCalls, since)
	if s.statsFn != nil {
		return s.statsFn(since)
	}
	return []store.RequestStat{}, nil
}

func (s *stubRequestLogs) RequestLogs(filter store.RequestLogFilter) ([]store.RequestLogEntry, error) {
	s.logsFilters = append(s.logsFilters, filter)
	if s.logsFn != nil {
		return s.logsFn(filter)
	}
	return []store.RequestLogEntry{}, nil
}

func (s *stubRequestLogs) RequestLogErrorBreakdown(since time.Duration) (map[string]int64, error) {
	s.breakdownCalls = append(s.breakdownCalls, since)
	if s.breakdownFn != nil {
		return s.breakdownFn(since)
	}
	return map[string]int64{}, nil
}

func (s *stubRequestLogs) RequestLogRateLimitedCount(since time.Duration) (int64, error) {
	s.rateLimitedCalls = append(s.rateLimitedCalls, since)
	if s.rateLimitedFn != nil {
		return s.rateLimitedFn(since)
	}
	return 0, nil
}

func (s *stubRequestLogs) RequestLogProviderErrorCount(since time.Duration) (int64, error) {
	s.providerErrorsCalls = append(s.providerErrorsCalls, since)
	if s.providerErrorsFn != nil {
		return s.providerErrorsFn(since)
	}
	return 0, nil
}

func (s *stubRequestLogs) totalCalls() int {
	return len(s.statsCalls) + len(s.logsFilters) + len(s.breakdownCalls) +
		len(s.rateLimitedCalls) + len(s.providerErrorsCalls)
}

func TestLogsAdminRoutesRequireAdmin(t *testing.T) {
	t.Parallel()

	paths := []string{"/v1/stats", "/v1/errors"}

	st, _ := openTestStore(t)
	standard, err := st.CreateTokenWithRole("standard", store.TokenRoleStandard, 0, 0)
	if err != nil {
		t.Fatalf("CreateTokenWithRole(standard): %v", err)
	}
	adminTok, err := st.CreateTokenWithRole("admin", store.TokenRoleAdmin, 0, 0)
	if err != nil {
		t.Fatalf("CreateTokenWithRole(admin): %v", err)
	}

	for _, requireAuth := range []bool{false, true} {
		for _, path := range paths {
			t.Run(path+"_require_auth_"+strconvBool(requireAuth), func(t *testing.T) {
				g := tokenauth.NewGuard(st, requireAuth, 0, 0)
				cases := []struct {
					name    string
					bearer  string
					status  int
					code    string
					message string
					wwwAuth string
				}{
					{name: "no_token", status: http.StatusUnauthorized, code: "unauthorized", message: "missing API token", wwwAuth: "Bearer"},
					{name: "standard_token", bearer: standard.Token, status: http.StatusForbidden, code: "admin_required", message: "admin access required"},
					{name: "admin_token", bearer: adminTok.Token, status: http.StatusOK},
				}
				for _, tc := range cases {
					t.Run(tc.name, func(t *testing.T) {
						logs := &stubRequestLogs{}
						srv := New(Options{Auth: g, RequestLogs: logs})
						headers := map[string]string{}
						if tc.bearer != "" {
							headers["Authorization"] = "Bearer " + tc.bearer
						}
						rec := serveWithHeaders(t, srv, http.MethodGet, path, nil, headers)
						assertNoStore(t, rec)
						if tc.status == http.StatusOK {
							assertJSONResponse(t, rec, http.StatusOK)
							if logs.totalCalls() == 0 {
								t.Errorf("%s did not call RequestLogs", path)
							}
							return
						}
						eb := assertErrorResponse(t, rec, tc.status, tc.code)
						if eb.Message != tc.message {
							t.Errorf("message = %q, want %q", eb.Message, tc.message)
						}
						if got := rec.Header().Get("WWW-Authenticate"); got != tc.wwwAuth {
							t.Errorf("WWW-Authenticate = %q, want %q", got, tc.wwwAuth)
						}
						if logs.totalCalls() != 0 {
							t.Errorf("%s called RequestLogs on denied request", path)
						}
					})
				}
			})
		}
	}

	t.Run("nil_reader_returns_404", func(t *testing.T) {
		g := tokenauth.NewGuard(st, false, 0, 0)
		srv := New(Options{Auth: g})
		for _, path := range paths {
			rec := serveWithHeaders(t, srv, http.MethodGet, path, nil, map[string]string{
				"Authorization": "Bearer " + adminTok.Token,
			})
			assertErrorResponse(t, rec, http.StatusNotFound, "not_found")
			assertNoStore(t, rec)
		}
	})

	t.Run("nil_auth_returns_404", func(t *testing.T) {
		srv := New(Options{RequestLogs: &stubRequestLogs{}})
		for _, path := range paths {
			rec := serveWithHeaders(t, srv, http.MethodGet, path, nil, nil)
			assertErrorResponse(t, rec, http.StatusNotFound, "not_found")
			assertNoStore(t, rec)
		}
	})

	t.Run("method_not_allowed", func(t *testing.T) {
		g := tokenauth.NewGuard(st, false, 0, 0)
		for _, path := range paths {
			for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodDelete} {
				t.Run(path+"_"+method, func(t *testing.T) {
					logs := &stubRequestLogs{}
					srv := New(Options{Auth: g, RequestLogs: logs})
					rec := serveWithHeaders(t, srv, method, path, nil, map[string]string{
						"Authorization": "Bearer " + adminTok.Token,
					})
					assertErrorResponse(t, rec, http.StatusMethodNotAllowed, "method_not_allowed")
					if got := rec.Header().Get("Allow"); got != "GET" {
						t.Errorf("Allow = %q, want GET", got)
					}
					assertNoStore(t, rec)
					if logs.totalCalls() != 0 {
						t.Errorf("%s %s called RequestLogs", method, path)
					}
				})
			}
		}
	})
}

func strconvBool(v bool) string {
	if v {
		return "true"
	}
	return "false"
}

func TestStatsEndpoint(t *testing.T) {
	t.Parallel()

	st, _ := openTestStore(t)
	adminTok, err := st.CreateTokenWithRole("admin", store.TokenRoleAdmin, 0, 0)
	if err != nil {
		t.Fatalf("CreateTokenWithRole(admin): %v", err)
	}
	guard := tokenauth.NewGuard(st, false, 0, 0)

	getStats := func(t *testing.T, logs *stubRequestLogs, target string) *httptest.ResponseRecorder {
		t.Helper()
		srv := New(Options{Auth: guard, RequestLogs: logs})
		return serveWithHeaders(t, srv, http.MethodGet, target, nil, map[string]string{
			"Authorization": "Bearer " + adminTok.Token,
		})
	}

	t.Run("default_window_and_shape", func(t *testing.T) {
		logs := &stubRequestLogs{
			statsFn: func(time.Time) ([]store.RequestStat, error) {
				return []store.RequestStat{{
					Dimension:    "all",
					Name:         "*",
					Requests:     3,
					Errors:       1,
					AvgLatencyMS: 12.5,
					P95LatencyMS: 20,
					TotalCostUSD: 0.25,
					TotalBytes:   1024,
				}}, nil
			},
			breakdownFn: func(time.Duration) (map[string]int64, error) {
				return map[string]int64{"rate_limited": 2}, nil
			},
			rateLimitedFn:    func(time.Duration) (int64, error) { return 3, nil },
			providerErrorsFn: func(time.Duration) (int64, error) { return 4, nil },
		}
		before := time.Now()
		rec := getStats(t, logs, "/v1/stats")
		assertJSONResponse(t, rec, http.StatusOK)
		assertNoStore(t, rec)

		const want = `{"since":"24h0m0s","stats":[{"dimension":"all","name":"*","requests":3,"errors":1,"avg_latency_ms":12.5,"p95_latency_ms":20,"total_cost_usd":0.25,"total_bytes":1024}],"breakdown":{"error_codes":{"rate_limited":2},"rate_limited_requests":3,"provider_errors":4}}`
		if got := rec.Body.String(); got != want {
			t.Errorf("body = %s\nwant  = %s", got, want)
		}
		if len(logs.statsCalls) != 1 {
			t.Fatalf("RequestStats calls = %d, want 1", len(logs.statsCalls))
		}
		cutoff := logs.statsCalls[0]
		low := before.Add(-24*time.Hour - time.Second)
		high := time.Now().Add(-24*time.Hour + time.Second)
		if cutoff.Before(low) || cutoff.After(high) {
			t.Errorf("RequestStats cutoff = %v, want about %v", cutoff, before.Add(-24*time.Hour))
		}
		wantDur := 24 * time.Hour
		if len(logs.breakdownCalls) != 1 || logs.breakdownCalls[0] != wantDur {
			t.Errorf("breakdown calls = %v, want [%v]", logs.breakdownCalls, wantDur)
		}
		if len(logs.rateLimitedCalls) != 1 || logs.rateLimitedCalls[0] != wantDur {
			t.Errorf("rate limited calls = %v, want [%v]", logs.rateLimitedCalls, wantDur)
		}
		if len(logs.providerErrorsCalls) != 1 || logs.providerErrorsCalls[0] != wantDur {
			t.Errorf("provider error calls = %v, want [%v]", logs.providerErrorsCalls, wantDur)
		}
	})

	t.Run("custom_since", func(t *testing.T) {
		logs := &stubRequestLogs{}
		before := time.Now()
		rec := getStats(t, logs, "/v1/stats?since=1h30m")
		assertJSONResponse(t, rec, http.StatusOK)
		var got statsEnvelope
		decodeBody(t, rec.Body.Bytes(), &got)
		if got.Since != "1h30m0s" {
			t.Errorf("since = %q, want 1h30m0s", got.Since)
		}
		if len(logs.statsCalls) != 1 {
			t.Fatalf("RequestStats calls = %d, want 1", len(logs.statsCalls))
		}
		cutoff := logs.statsCalls[0]
		low := before.Add(-90*time.Minute - time.Second)
		high := time.Now().Add(-90*time.Minute + time.Second)
		if cutoff.Before(low) || cutoff.After(high) {
			t.Errorf("RequestStats cutoff = %v, want about %v", cutoff, before.Add(-90*time.Minute))
		}
		if len(logs.breakdownCalls) != 1 || logs.breakdownCalls[0] != 90*time.Minute {
			t.Errorf("breakdown calls = %v, want [1h30m0s]", logs.breakdownCalls)
		}
	})

	t.Run("empty_renders_arrays_and_object", func(t *testing.T) {
		logs := &stubRequestLogs{
			statsFn:     func(time.Time) ([]store.RequestStat, error) { return nil, nil },
			breakdownFn: func(time.Duration) (map[string]int64, error) { return nil, nil },
		}
		rec := getStats(t, logs, "/v1/stats?since=168h")
		assertJSONResponse(t, rec, http.StatusOK)
		const want = `{"since":"168h0m0s","stats":[],"breakdown":{"error_codes":{},"rate_limited_requests":0,"provider_errors":0}}`
		if got := rec.Body.String(); got != want {
			t.Errorf("body = %s\nwant  = %s", got, want)
		}
	})

	t.Run("invalid_since", func(t *testing.T) {
		logs := &stubRequestLogs{}
		for _, query := range []string{"?since=abc", "?since=0", "?since=-1h", "?since="} {
			t.Run(query, func(t *testing.T) {
				rec := getStats(t, logs, "/v1/stats"+query)
				eb := assertErrorResponse(t, rec, http.StatusBadRequest, "invalid_request")
				if eb.Message != "since must be a positive duration like 24h" {
					t.Errorf("message = %q", eb.Message)
				}
			})
		}
		if logs.totalCalls() != 0 {
			t.Errorf("RequestLogs called on invalid since: %d calls", logs.totalCalls())
		}
	})

	t.Run("store_error_is_500", func(t *testing.T) {
		logs := &stubRequestLogs{
			logsFn: nil,
			statsFn: func(time.Time) ([]store.RequestStat, error) {
				return nil, errors.New("boom")
			},
		}
		rec := getStats(t, logs, "/v1/stats")
		assertErrorResponse(t, rec, http.StatusInternalServerError, "internal_error")
	})

	t.Run("breakdown_error_is_500", func(t *testing.T) {
		logs := &stubRequestLogs{
			breakdownFn: func(time.Duration) (map[string]int64, error) {
				return nil, errors.New("boom")
			},
		}
		rec := getStats(t, logs, "/v1/stats")
		assertErrorResponse(t, rec, http.StatusInternalServerError, "internal_error")
	})
}

func TestErrorsEndpoint(t *testing.T) {
	t.Parallel()

	st, _ := openTestStore(t)
	adminTok, err := st.CreateTokenWithRole("admin", store.TokenRoleAdmin, 0, 0)
	if err != nil {
		t.Fatalf("CreateTokenWithRole(admin): %v", err)
	}
	guard := tokenauth.NewGuard(st, false, 0, 0)

	getErrors := func(t *testing.T, logs *stubRequestLogs, target string) *httptest.ResponseRecorder {
		t.Helper()
		srv := New(Options{Auth: guard, RequestLogs: logs})
		return serveWithHeaders(t, srv, http.MethodGet, target, nil, map[string]string{
			"Authorization": "Bearer " + adminTok.Token,
		})
	}

	t.Run("defaults_empty_entries", func(t *testing.T) {
		logs := &stubRequestLogs{
			logsFn: func(store.RequestLogFilter) ([]store.RequestLogEntry, error) { return nil, nil },
		}
		before := time.Now()
		rec := getErrors(t, logs, "/v1/errors")
		assertJSONResponse(t, rec, http.StatusOK)
		assertNoStore(t, rec)
		const want = `{"since":"24h0m0s","limit":20,"entries":[]}`
		if got := rec.Body.String(); got != want {
			t.Errorf("body = %s\nwant  = %s", got, want)
		}
		if len(logs.logsFilters) != 1 {
			t.Fatalf("RequestLogs calls = %d, want 1", len(logs.logsFilters))
		}
		f := logs.logsFilters[0]
		if f.Limit != 20 || !f.FailedOnly || f.ErrorCode != "" || f.Path != "" || f.Tool != "" || f.Provider != "" || f.MinStatus != 0 || f.MaxStatus != 0 {
			t.Errorf("filter = %+v", f)
		}
		low := before.Add(-24*time.Hour - time.Second)
		high := time.Now().Add(-24*time.Hour + time.Second)
		if f.Since.Before(low) || f.Since.After(high) {
			t.Errorf("since = %v, want about %v", f.Since, before.Add(-24*time.Hour))
		}
	})

	t.Run("all_filters_and_entries", func(t *testing.T) {
		entry := store.RequestLogEntry{
			ID:        7,
			Timestamp: time.Date(2026, 12, 23, 0, 0, 0, 0, time.UTC),
			RequestID: "req-1",
			Method:    "GET",
			Path:      "/v1/search",
			Tool:      "search",
			Status:    502,
			ErrorCode: "provider_error",
			Error:     "upstream failed",
		}
		logs := &stubRequestLogs{
			logsFn: func(store.RequestLogFilter) ([]store.RequestLogEntry, error) {
				return []store.RequestLogEntry{entry}, nil
			},
		}
		rec := getErrors(t, logs, "/v1/errors?since=48h&limit=50&status=5xx&code=provider_error&path=/v1/search&tool=search&provider=tav")
		assertJSONResponse(t, rec, http.StatusOK)
		var got struct {
			Since   string                  `json:"since"`
			Limit   int                     `json:"limit"`
			Entries []store.RequestLogEntry `json:"entries"`
		}
		decodeBody(t, rec.Body.Bytes(), &got)
		if got.Since != "48h0m0s" || got.Limit != 50 || len(got.Entries) != 1 || got.Entries[0].ID != 7 {
			t.Errorf("body = %+v", got)
		}
		if len(logs.logsFilters) != 1 {
			t.Fatalf("RequestLogs calls = %d, want 1", len(logs.logsFilters))
		}
		f := logs.logsFilters[0]
		if f.Limit != 50 || f.ErrorCode != "provider_error" || f.Path != "/v1/search" || f.Tool != "search" ||
			f.Provider != "tav" || f.MinStatus != 500 || f.MaxStatus != 599 || !f.FailedOnly {
			t.Errorf("filter = %+v", f)
		}
	})

	t.Run("status_parsing", func(t *testing.T) {
		cases := []struct {
			query string
			min   int
			max   int
		}{
			{query: "?status=404", min: 404, max: 404},
			{query: "?status=429", min: 429, max: 429},
			{query: "?status=4xx", min: 400, max: 499},
			{query: "?status=5XX", min: 500, max: 599},
			{query: "?status=1xx", min: 100, max: 199},
		}
		for _, tc := range cases {
			t.Run(tc.query, func(t *testing.T) {
				logs := &stubRequestLogs{}
				rec := getErrors(t, logs, "/v1/errors"+tc.query)
				assertJSONResponse(t, rec, http.StatusOK)
				if len(logs.logsFilters) != 1 {
					t.Fatalf("RequestLogs calls = %d, want 1", len(logs.logsFilters))
				}
				f := logs.logsFilters[0]
				if f.MinStatus != tc.min || f.MaxStatus != tc.max {
					t.Errorf("status range = %d..%d, want %d..%d", f.MinStatus, f.MaxStatus, tc.min, tc.max)
				}
			})
		}
	})

	t.Run("invalid_queries", func(t *testing.T) {
		cases := []string{
			"?since=abc",
			"?since=0",
			"?since=",
			"?limit=0",
			"?limit=1001",
			"?limit=abc",
			"?limit=",
			"?status=99",
			"?status=600",
			"?status=abc",
			"?status=6xx",
			"?status=4x",
			"?status=",
		}
		for _, query := range cases {
			t.Run(query, func(t *testing.T) {
				logs := &stubRequestLogs{}
				rec := getErrors(t, logs, "/v1/errors"+query)
				assertErrorResponse(t, rec, http.StatusBadRequest, "invalid_request")
				if logs.totalCalls() != 0 {
					t.Errorf("RequestLogs called on invalid query: %d calls", logs.totalCalls())
				}
			})
		}
	})

	t.Run("store_error_is_500", func(t *testing.T) {
		logs := &stubRequestLogs{
			logsFn: func(store.RequestLogFilter) ([]store.RequestLogEntry, error) {
				return nil, errors.New("boom")
			},
		}
		rec := getErrors(t, logs, "/v1/errors")
		assertErrorResponse(t, rec, http.StatusInternalServerError, "internal_error")
	})
}

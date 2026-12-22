package provider_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/jveko/trellis/internal/health"
	"github.com/jveko/trellis/internal/keypool"
	"github.com/jveko/trellis/internal/provider"
)

func TestDoWithKeysExtractsUpstreamMetadata(t *testing.T) {
	tests := []struct {
		name      string
		status    int
		body      string
		header    string
		wantCode  provider.ErrorCode
		wantUp    string
		wantReqID string
		wantParam string
		wantRetry bool
	}{
		{
			name:      "nested error object",
			status:    http.StatusBadRequest,
			body:      `{"error":{"code":"invalid_query","type":"invalid_request_error","param":"q","request_id":"req_nested"},"request_id":"req_root"}`,
			wantCode:  provider.ErrorCodeInvalidRequest,
			wantUp:    "invalid_query",
			wantReqID: "req_nested",
			wantParam: "q",
		},
		{
			name:      "nested detail object",
			status:    http.StatusBadRequest,
			body:      `{"detail":{"code":"detail_code","param":"detail_param"},"request_id":"req_detail"}`,
			wantCode:  provider.ErrorCodeInvalidRequest,
			wantUp:    "detail_code",
			wantReqID: "req_detail",
			wantParam: "detail_param",
		},
		{
			name:      "fastapi validation detail array type is not an upstream code",
			status:    http.StatusUnprocessableEntity,
			body:      `{"detail":[{"type":"string_too_long","loc":["body","country"],"msg":"String should have at most 2 characters","input":"USA"}]}`,
			wantCode:  provider.ErrorCodeInvalidRequest,
			wantUp:    "",
			wantParam: "country",
		},
		{
			name:      "fastapi validation detail array code field is preserved",
			status:    http.StatusUnprocessableEntity,
			body:      `{"detail":[{"code":"bad_country","type":"string_too_long","loc":["body","country"],"msg":"String should have at most 2 characters"}]}`,
			wantCode:  provider.ErrorCodeInvalidRequest,
			wantUp:    "bad_country",
			wantParam: "country",
		},
		{
			name:      "fastapi nested location path",
			status:    http.StatusBadRequest,
			body:      `{"detail":[{"type":"missing","loc":["body","items",0,"name"],"msg":"Field required"}]}`,
			wantCode:  provider.ErrorCodeInvalidRequest,
			wantUp:    "",
			wantParam: "items.0.name",
		},
		{
			name:      "flat body fields and header request id",
			status:    http.StatusTooManyRequests,
			body:      `{"code":"upstream_busy","type":"rate_limit","parameter":"limit"}`,
			header:    "hdr-req-123",
			wantCode:  provider.ErrorCodeRateLimited,
			wantUp:    "upstream_busy",
			wantReqID: "hdr-req-123",
			wantParam: "limit",
			wantRetry: true,
		},
		{
			name:      "nested error type fallback and requestId camelCase",
			status:    http.StatusInternalServerError,
			body:      `{"error":{"type":"server_error"},"requestId":"req_flat"}`,
			wantCode:  provider.ErrorCodeUpstreamUnavailable,
			wantUp:    "server_error",
			wantReqID: "req_flat",
			wantRetry: true,
		},
		{
			name:     "top-level tag is upstream code",
			status:   http.StatusBadRequest,
			body:     `{"tag":"INVALID_REQUEST","message":"bad input"}`,
			wantCode: provider.ErrorCodeInvalidRequest,
			wantUp:   "INVALID_REQUEST",
		},
		{
			name:     "flat error string with message is upstream code",
			status:   http.StatusBadRequest,
			body:     `{"error":"invalid_query","message":"query must not be empty"}`,
			wantCode: provider.ErrorCodeInvalidRequest,
			wantUp:   "invalid_query",
		},
		{
			name:     "flat error string without message is not upstream code",
			status:   http.StatusBadRequest,
			body:     `{"error":"query is invalid"}`,
			wantCode: provider.ErrorCodeInvalidRequest,
			wantUp:   "",
		},
		{
			name:      "errors array title is upstream code",
			status:    http.StatusTooManyRequests,
			body:      `{"errors":[{"title":"RATE_LIMITED","message":"Too many requests"}]}`,
			wantCode:  provider.ErrorCodeRateLimited,
			wantUp:    "RATE_LIMITED",
			wantRetry: true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.header != "" {
					w.Header().Set("X-Request-ID", tc.header)
				}
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer srv.Close()

			pool := keypool.New([]string{"meta-key"})
			var out testOut
			err := provider.DoWithKeysOpts(context.Background(), "metadata-test", srv.Client(), pool, provider.DoOptions{
				DisableBackoff: true,
			}, jsonGET(srv.URL, nil), &out)
			var httpErr *provider.HTTPError
			if !errors.As(err, &httpErr) {
				t.Fatalf("error = %v, want *provider.HTTPError", err)
			}
			if httpErr.UpstreamCode != tc.wantUp || httpErr.RequestID != tc.wantReqID || httpErr.Param != tc.wantParam {
				t.Fatalf("HTTPError metadata = (%q, %q, %q), want (%q, %q, %q)",
					httpErr.UpstreamCode, httpErr.RequestID, httpErr.Param, tc.wantUp, tc.wantReqID, tc.wantParam)
			}
			info := provider.ClassifyError(err)
			if info.Code != tc.wantCode || info.Retryable != tc.wantRetry {
				t.Fatalf("ClassifyError() = %+v, want code=%s retryable=%v", info, tc.wantCode, tc.wantRetry)
			}
			if info.UpstreamCode != tc.wantUp || info.RequestID != tc.wantReqID || info.Param != tc.wantParam {
				t.Fatalf("ErrorInfo metadata = (%q, %q, %q), want (%q, %q, %q)",
					info.UpstreamCode, info.RequestID, info.Param, tc.wantUp, tc.wantReqID, tc.wantParam)
			}
			wantDocs := provider.ErrorsDocsURL + "#" + string(tc.wantCode)
			if info.DocsURL != wantDocs {
				t.Fatalf("DocsURL = %q, want %q", info.DocsURL, wantDocs)
			}
		})
	}
}

func TestDoWithKeysExtractsJSONErrorEnvelopeText(t *testing.T) {
	tests := []struct {
		name     string
		body     string
		wantBody string
	}{
		{name: "detail nested error", body: `{"detail":{"error":"quota exhausted"}}`, wantBody: "quota exhausted"},
		{name: "detail nested message", body: `{"detail":{"message":"validation failed"}}`, wantBody: "validation failed"},
		{name: "fastapi validation array first msg", body: `{"detail":[{"type":"missing","loc":["body","country"],"msg":"Field required","input":null},{"type":"int_parsing","loc":["body","count"],"msg":"second error"}]}`, wantBody: "Field required"},
		{name: "detail string", body: `{"detail":"bad parameter"}`, wantBody: "bad parameter"},
		{name: "error object message", body: `{"error":{"message":"invalid key"}}`, wantBody: "invalid key"},
		{name: "error string", body: `{"error":"query is invalid"}`, wantBody: "query is invalid"},
		{name: "root message preferred over error string", body: `{"error":"invalid_query","message":"query is required"}`, wantBody: "query is required"},
		{name: "errors array message", body: `{"errors":[{"title":"RATE_LIMITED","message":"Too many requests"}]}`, wantBody: "Too many requests"},
		{name: "errors array title fallback", body: `{"errors":[{"title":"Rate limit exceeded"}]}`, wantBody: "Rate limit exceeded"},
		{name: "message string", body: `{"message":"slow down"}`, wantBody: "slow down"},
		{name: "plain text unchanged", body: "plain upstream failure", wantBody: "plain upstream failure"},
		{name: "malformed JSON unchanged", body: `{not json`, wantBody: `{not json`},
		{name: "unknown JSON shape unchanged", body: `{"code":"x"}`, wantBody: `{"code":"x"}`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer srv.Close()

			pool := keypool.New([]string{"body-key"})
			var out testOut
			err := provider.DoWithKeys(context.Background(), "body-text-test", srv.Client(), pool, jsonGET(srv.URL, nil), &out)
			var httpErr *provider.HTTPError
			if !errors.As(err, &httpErr) {
				t.Fatalf("error = %v, want *provider.HTTPError", err)
			}
			if httpErr.Body != tc.wantBody {
				t.Fatalf("HTTPError.Body = %q, want %q", httpErr.Body, tc.wantBody)
			}
		})
	}
}

func TestClassifyHTTPErrorUsesAgentSetFieldsAndRedactsBodySecrets(t *testing.T) {
	info := provider.ClassifyError(&provider.HTTPError{
		Provider:     "agentprov",
		Status:       http.StatusTooManyRequests,
		Body:         `{"error":{"code":"body_code","param":"body_param"},"request_id":"body_req"}`,
		Retryable:    true,
		UpstreamCode: "agent_code",
		RequestID:    "agent_req",
		Param:        "agent_param",
	})
	if info.Code != provider.ErrorCodeRateLimited {
		t.Fatalf("Code = %q, want %q", info.Code, provider.ErrorCodeRateLimited)
	}
	if info.UpstreamCode != "agent_code" || info.RequestID != "agent_req" || info.Param != "agent_param" {
		t.Fatalf("metadata = (%q, %q, %q), want agent-set fields", info.UpstreamCode, info.RequestID, info.Param)
	}
	if info.DocsURL != provider.ErrorsDocsURL+"#rate_limited" {
		t.Fatalf("DocsURL = %q", info.DocsURL)
	}

	const secret = "sk-meta-secret-123"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = fmt.Fprintf(w, `{"error":{"code":"invalid","param":"q"},"request_id":"req-%s"}`, secret)
	}))
	defer srv.Close()
	pool := keypool.New([]string{secret})
	var out testOut
	err := provider.DoWithKeys(context.Background(), "metadata-secret", srv.Client(), pool, jsonGET(srv.URL, nil), &out)
	var httpErr *provider.HTTPError
	if !errors.As(err, &httpErr) {
		t.Fatalf("error = %v, want *provider.HTTPError", err)
	}
	info = provider.ClassifyError(err)
	if strings.Contains(info.RequestID, secret) || !strings.Contains(info.RequestID, "[redacted]") {
		t.Fatalf("RequestID = %q, want redacted secret", info.RequestID)
	}
	joined := strings.Join([]string{err.Error(), info.ErrorText(), info.UpstreamCode, info.RequestID, info.Param}, " ")
	if strings.Contains(joined, secret) {
		t.Fatalf("metadata leaked API key: %q", joined)
	}
}

func TestHTTPErrorSentinelErrors(t *testing.T) {
	tests := []struct {
		name string
		err  *provider.HTTPError
		want error
	}{
		{name: "429 rate limit", err: &provider.HTTPError{Status: http.StatusTooManyRequests, Retryable: true}, want: provider.ErrRateLimited},
		{name: "402 quota", err: &provider.HTTPError{Status: http.StatusPaymentRequired}, want: provider.ErrQuotaExhausted},
		{name: "432 quota", err: &provider.HTTPError{Status: 432}, want: provider.ErrQuotaExhausted},
		{name: "429 terminal quota body", err: &provider.HTTPError{Status: http.StatusTooManyRequests, Body: "quota_limited"}, want: provider.ErrQuotaExhausted},
		{name: "434 live capacity", err: &provider.HTTPError{Status: 434, Retryable: true}, want: provider.ErrRateLimited},
		{name: "circuit open body", err: &provider.HTTPError{Status: http.StatusServiceUnavailable, Body: "circuit open; retry after 5s"}, want: provider.ErrCircuitOpen},
		{name: "500 upstream unavailable", err: &provider.HTTPError{Status: http.StatusInternalServerError, Retryable: true}, want: provider.ErrUpstreamUnavailable},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if !errors.Is(tc.err, tc.want) {
				t.Fatalf("errors.Is(%+v, %v) = false, want true", tc.err, tc.want)
			}
		})
	}
	if errors.Is(&provider.HTTPError{Status: http.StatusBadRequest}, provider.ErrRateLimited) {
		t.Fatal("400 unexpectedly matches ErrRateLimited")
	}
	t.Run("non-retryable target errors do not unwrap to retryable sentinels", func(t *testing.T) {
		for _, err := range []*provider.HTTPError{
			{Status: http.StatusInternalServerError, Body: "target failed", Retryable: false},
			{Status: http.StatusServiceUnavailable, Body: "target unavailable", Retryable: false},
			{Status: http.StatusTooManyRequests, Body: "target throttled", Retryable: false},
			{Status: 434, Body: "target capacity", Retryable: false},
		} {
			if errors.Is(err, provider.ErrUpstreamUnavailable) ||
				errors.Is(err, provider.ErrRateLimited) {
				t.Fatalf("non-retryable error %+v unexpectedly unwraps to retryable sentinel", err)
			}
		}
	})

	t.Run("classify direct sentinels", func(t *testing.T) {
		cases := []struct {
			err  error
			code provider.ErrorCode
		}{
			{err: provider.ErrNoKeys, code: provider.ErrorCodeNotConfigured},
			{err: provider.ErrRateLimited, code: provider.ErrorCodeRateLimited},
			{err: provider.ErrQuotaExhausted, code: provider.ErrorCodeQuotaExceeded},
			{err: provider.ErrCircuitOpen, code: provider.ErrorCodeCircuitOpen},
			{err: provider.ErrUpstreamUnavailable, code: provider.ErrorCodeUpstreamUnavailable},
		}
		for _, tc := range cases {
			info := provider.ClassifyError(tc.err)
			if info.Code != tc.code || info.DocsURL != provider.ErrorsDocsURL+"#"+string(tc.code) {
				t.Fatalf("ClassifyError(%v) = %+v, want code=%s", tc.err, info, tc.code)
			}
		}
	})

	t.Run("do with keys paths unwrap sentinels", func(t *testing.T) {
		var out testOut
		err := provider.DoWithKeys(context.Background(), "sentinel-nokeys", &http.Client{}, keypool.New(nil), func(context.Context, string) (*http.Request, error) {
			return nil, errors.New("unreachable")
		}, &out)
		if !errors.Is(err, provider.ErrNoKeys) {
			t.Fatalf("no-key error = %v, want ErrNoKeys", err)
		}

		statusCases := []struct {
			name     string
			provider string
			status   int
			want     error
		}{
			{name: "429", provider: "sentinel-429", status: http.StatusTooManyRequests, want: provider.ErrRateLimited},
			{name: "402", provider: "firecrawl", status: http.StatusPaymentRequired, want: provider.ErrQuotaExhausted},
			{name: "500", provider: "sentinel-500", status: http.StatusInternalServerError, want: provider.ErrUpstreamUnavailable},
		}
		for _, tc := range statusCases {
			t.Run(tc.name, func(t *testing.T) {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.WriteHeader(tc.status)
					_, _ = io.WriteString(w, "upstream error")
				}))
				defer srv.Close()
				pool := keypool.New([]string{"k"})
				err := provider.DoWithKeys(context.Background(), tc.provider, srv.Client(), pool, jsonGET(srv.URL, nil), &out)
				if !errors.Is(err, tc.want) {
					t.Fatalf("error = %v, want %v", err, tc.want)
				}
			})
		}

		breaker := health.NewCircuitBreaker()
		for range 5 {
			breaker.RecordFailure()
		}
		pool := keypool.New([]string{"k"})
		err = provider.DoWithKeysOpts(context.Background(), "sentinel-circuit", &http.Client{}, pool, provider.DoOptions{
			Breaker: breaker,
		}, func(context.Context, string) (*http.Request, error) {
			return nil, errors.New("should not build request")
		}, &out)
		if !errors.Is(err, provider.ErrCircuitOpen) {
			t.Fatalf("circuit error = %v, want ErrCircuitOpen", err)
		}
	})
}

func TestDoWithKeysBackoffOnServerErrors(t *testing.T) {
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = io.WriteString(w, "upstream down")
	}))
	defer srv.Close()

	pool := keypool.New([]string{"k1", "k2", "k3"})
	var out testOut
	start := time.Now()
	err := provider.DoWithKeysOpts(context.Background(), "backoff-500", srv.Client(), pool, provider.DoOptions{
		BackoffBase: 60 * time.Millisecond,
	}, jsonGET(srv.URL, nil), &out)
	elapsed := time.Since(start)
	var httpErr *provider.HTTPError
	if !errors.As(err, &httpErr) || httpErr.Status != http.StatusInternalServerError {
		t.Fatalf("error = %v, want HTTPError 500", err)
	}
	if got := requests.Load(); got != 3 {
		t.Fatalf("server requests = %d, want 3", got)
	}
	if elapsed < 45*time.Millisecond {
		t.Fatalf("elapsed = %v, want backoff delays between attempts", elapsed)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("elapsed = %v, want bounded backoff", elapsed)
	}

	t.Run("disabled backoff skips delay", func(t *testing.T) {
		var localRequests atomic.Int32
		localSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			localRequests.Add(1)
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, "down")
		}))
		defer localSrv.Close()
		localPool := keypool.New([]string{"k1", "k2", "k3"})
		start := time.Now()
		err := provider.DoWithKeysOpts(context.Background(), "backoff-disabled", localSrv.Client(), localPool, provider.DoOptions{
			BackoffBase:    500 * time.Millisecond,
			DisableBackoff: true,
		}, jsonGET(localSrv.URL, nil), &out)
		elapsed := time.Since(start)
		if !errors.As(err, &httpErr) || httpErr.Status != http.StatusInternalServerError {
			t.Fatalf("error = %v, want HTTPError 500", err)
		}
		if got := localRequests.Load(); got != 3 {
			t.Fatalf("server requests = %d, want 3", got)
		}
		if elapsed >= 300*time.Millisecond {
			t.Fatalf("elapsed = %v, want no backoff delay", elapsed)
		}
	})

	t.Run("context aware backoff returns early", func(t *testing.T) {
		var localRequests atomic.Int32
		localSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			localRequests.Add(1)
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, "down")
		}))
		defer localSrv.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
		defer cancel()
		localPool := keypool.New([]string{"k1", "k2", "k3"})
		start := time.Now()
		err := provider.DoWithKeysOpts(ctx, "backoff-context", localSrv.Client(), localPool, provider.DoOptions{
			BackoffBase: 500 * time.Millisecond,
		}, jsonGET(localSrv.URL, nil), &out)
		elapsed := time.Since(start)
		if !errors.As(err, &httpErr) || httpErr.Status != http.StatusInternalServerError {
			t.Fatalf("error = %v, want HTTPError 500", err)
		}
		if elapsed >= 300*time.Millisecond {
			t.Fatalf("elapsed = %v, want early return on context expiry", elapsed)
		}
		if got := localRequests.Load(); got != 1 {
			t.Fatalf("server requests = %d, want 1 before context expiry", got)
		}
	})

	t.Run("transport errors back off", func(t *testing.T) {
		var calls atomic.Int32
		client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			calls.Add(1)
			return nil, errors.New("temporary transport failure")
		})}
		localPool := keypool.New([]string{"k1", "k2", "k3"})
		start := time.Now()
		err := provider.DoWithKeysOpts(context.Background(), "backoff-transport", client, localPool, provider.DoOptions{
			BackoffBase: 40 * time.Millisecond,
		}, func(ctx context.Context, key string) (*http.Request, error) {
			return http.NewRequestWithContext(ctx, http.MethodGet, "http://127.0.0.1:1/unused", nil)
		}, &out)
		elapsed := time.Since(start)
		if err == nil {
			t.Fatal("error = nil, want transport error")
		}
		if got := calls.Load(); got != 3 {
			t.Fatalf("transport calls = %d, want 3", got)
		}
		if elapsed < 25*time.Millisecond {
			t.Fatalf("elapsed = %v, want transport backoff delays", elapsed)
		}
	})
}

func TestDoWithKeysTeamCooldown(t *testing.T) {
	const name = "team-cooldown-test"
	provider.ResetTeamCooldown(name)
	defer provider.ResetTeamCooldown(name)

	var (
		requests atomic.Int32
		succeed  atomic.Bool
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if succeed.Load() {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"value":"ok"}`)
			return
		}
		w.Header().Set("Retry-After", "30")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, "slow down")
	}))
	defer srv.Close()

	pool := keypool.New([]string{"k1", "k2"})
	var out testOut
	err := provider.DoWithKeysOpts(context.Background(), name, srv.Client(), pool, provider.DoOptions{
		TeamCooldown: true,
	}, jsonGET(srv.URL, nil), &out)
	var httpErr *provider.HTTPError
	if !errors.As(err, &httpErr) {
		t.Fatalf("error = %v, want *provider.HTTPError", err)
	}
	if httpErr.Status != http.StatusTooManyRequests || !httpErr.Retryable || httpErr.RetryAfter != 30*time.Second {
		t.Fatalf("HTTPError = %+v, want retryable 429 with 30s RetryAfter", *httpErr)
	}
	if !errors.Is(err, provider.ErrRateLimited) {
		t.Fatalf("error = %v, want ErrRateLimited", err)
	}
	if got := requests.Load(); got != 1 {
		t.Fatalf("server requests = %d, want 1 (team limit stops attempts)", got)
	}
	if got := pool.Available(); got != 1 {
		t.Fatalf("Available() = %d, want 1 (only current key cooled)", got)
	}

	// A second call on the same provider pool must be blocked by the
	// provider-wide cooldown instead of rotating keys to bypass the team quota.
	start := time.Now()
	err = provider.DoWithKeysOpts(context.Background(), name, srv.Client(), pool, provider.DoOptions{
		TeamCooldown: true,
	}, jsonGET(srv.URL, nil), &out)
	elapsed := time.Since(start)
	if !errors.As(err, &httpErr) {
		t.Fatalf("second error = %v, want *provider.HTTPError", err)
	}
	if httpErr.Status != http.StatusTooManyRequests || !httpErr.Retryable || httpErr.RetryAfter <= 0 || httpErr.RetryAfter > 30*time.Second {
		t.Fatalf("second HTTPError = %+v, want retryable 429 with positive RetryAfter <= 30s", *httpErr)
	}
	if !strings.Contains(httpErr.Body, "team cooldown") {
		t.Fatalf("second HTTPError.Body = %q, want team cooldown message", httpErr.Body)
	}
	if got := requests.Load(); got != 1 {
		t.Fatalf("server requests after team cooldown = %d, want 1", got)
	}
	if elapsed >= 300*time.Millisecond {
		t.Fatalf("second call elapsed = %v, want immediate team cooldown error", elapsed)
	}

	provider.ResetTeamCooldown(name)
	succeed.Store(true)
	thirdPool := keypool.New([]string{"k5", "k6"})
	if err := provider.DoWithKeysOpts(context.Background(), name, srv.Client(), thirdPool, provider.DoOptions{
		TeamCooldown: true,
	}, jsonGET(srv.URL, nil), &out); err != nil {
		t.Fatalf("third call after ResetTeamCooldown error = %v, want nil", err)
	}
	if out.Value != "ok" {
		t.Fatalf("out.Value = %q, want ok", out.Value)
	}
	if got := requests.Load(); got != 2 {
		t.Fatalf("server requests after reset = %d, want 2", got)
	}
}

func TestDoWithKeysTeamCooldownOnExhaustion(t *testing.T) {
	const name = "team-cooldown-exhausted"
	provider.ResetTeamCooldown(name)
	defer provider.ResetTeamCooldown(name)

	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusPaymentRequired)
		_, _ = io.WriteString(w, "out of credits")
	}))
	defer srv.Close()

	pool := keypool.New([]string{"k1", "k2"})
	var out testOut
	err := provider.DoWithKeysOpts(context.Background(), name, srv.Client(), pool, provider.DoOptions{
		TeamCooldown: true,
	}, jsonGET(srv.URL, nil), &out)
	if !errors.Is(err, provider.ErrQuotaExhausted) {
		t.Fatalf("error = %v, want ErrQuotaExhausted", err)
	}
	if got := requests.Load(); got != 1 {
		t.Fatalf("server requests = %d, want 1", got)
	}
	err = provider.DoWithKeysOpts(context.Background(), name, srv.Client(), pool, provider.DoOptions{
		TeamCooldown: true,
	}, jsonGET(srv.URL, nil), &out)
	var httpErr *provider.HTTPError
	if !errors.As(err, &httpErr) || httpErr.Status != http.StatusTooManyRequests || !httpErr.Retryable {
		t.Fatalf("second error = %v, want retryable 429 team cooldown", err)
	}
	if got := requests.Load(); got != 1 {
		t.Fatalf("server requests after exhausted team cooldown = %d, want 1", got)
	}
}

func TestPacingConcurrencyAndRateLimits(t *testing.T) {
	const name = "pacing-test-provider"
	provider.ResetProviderPacingForTest()
	defer provider.ResetProviderPacingForTest()
	// A 2-key pool scales the per-key concurrency cap of 1 to 2.
	provider.SetProviderPacingForTest(name, 1000, 100, 1)

	var active, peak atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cur := active.Add(1)
		for {
			old := peak.Load()
			if cur <= old || peak.CompareAndSwap(old, cur) {
				break
			}
		}
		time.Sleep(10 * time.Millisecond)
		active.Add(-1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"value":"ok"}`)
	}))
	defer srv.Close()

	pool := keypool.New([]string{"k1", "k2"})
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var out testOut
			errs <- provider.DoWithKeys(context.Background(), name, srv.Client(), pool, jsonGET(srv.URL, nil), &out)
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("DoWithKeys() error = %v, want nil", err)
		}
	}
	if got := peak.Load(); got > 2 {
		t.Fatalf("peak concurrent requests = %d, want <= 2 (per-key cap 1 x 2 keys)", got)
	}
}

func TestPacingTokenBucketWaits(t *testing.T) {
	const name = "pacing-rate-test"
	provider.ResetProviderPacingForTest()
	defer provider.ResetProviderPacingForTest()
	provider.SetProviderPacingForTest(name, 25, 1, 8)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"value":"ok"}`)
	}))
	defer srv.Close()
	pool := keypool.New([]string{"k1"})
	var out testOut
	if err := provider.DoWithKeys(context.Background(), name, srv.Client(), pool, jsonGET(srv.URL, nil), &out); err != nil {
		t.Fatalf("first DoWithKeys() error = %v", err)
	}
	start := time.Now()
	if err := provider.DoWithKeys(context.Background(), name, srv.Client(), pool, jsonGET(srv.URL, nil), &out); err != nil {
		t.Fatalf("second DoWithKeys() error = %v", err)
	}
	elapsed := time.Since(start)
	if elapsed < 20*time.Millisecond {
		t.Fatalf("second call elapsed = %v, want token bucket refill wait (~40ms)", elapsed)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("second call elapsed = %v, want bounded wait", elapsed)
	}
}

func TestDefaultKeylessPacingPolicies(t *testing.T) {
	provider.ResetProviderPacingForTest()
	defer provider.ResetProviderPacingForTest()
	provider.EnablePacing()

	t.Run("jina-keyless burst is one", func(t *testing.T) {
		release, err := provider.AcquireSlot(context.Background(), "jina-keyless")
		if err != nil {
			t.Fatalf("first AcquireSlot(jina-keyless) error = %v", err)
		}
		release()
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()
		release, err = provider.AcquireSlot(ctx, "jina-keyless")
		if release != nil {
			release()
		}
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("second AcquireSlot(jina-keyless) error = %v, want DeadlineExceeded for a 1-request burst at 20 RPM", err)
		}
	})

	t.Run("arxiv uses default pacing instead of a shared keyless policy", func(t *testing.T) {
		for i := range 4 {
			ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
			release, err := provider.AcquireSlot(ctx, "arxiv")
			cancel()
			if err != nil {
				t.Fatalf("AcquireSlot(arxiv) call %d error = %v, want immediate slot", i, err)
			}
			release()
		}
	})

	t.Run("native burst is five at five per second", func(t *testing.T) {
		provider.ResetProviderPacingForTest()
		provider.EnablePacing()
		for i := range 5 {
			release, err := provider.AcquireSlot(context.Background(), "native")
			if err != nil {
				t.Fatalf("AcquireSlot(native) call %d error = %v, want immediate slot", i, err)
			}
			release()
		}
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()
		release, err := provider.AcquireSlot(ctx, "native")
		if release != nil {
			release()
		}
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("sixth AcquireSlot(native) error = %v, want DeadlineExceeded for burst 5 at 5/s", err)
		}
	})

	t.Run("native concurrency is eight", func(t *testing.T) {
		provider.ResetProviderPacingForTest()
		provider.DisablePacing()
		defer provider.EnablePacing()
		releases := make([]func(), 0, 8)
		defer func() {
			for _, release := range releases {
				release()
			}
		}()
		for i := range 8 {
			release, err := provider.AcquireSlot(context.Background(), "native")
			if err != nil {
				t.Fatalf("AcquireSlot(native) call %d error = %v", i, err)
			}
			releases = append(releases, release)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()
		release, err := provider.AcquireSlot(ctx, "native")
		if release != nil {
			release()
		}
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("ninth AcquireSlot(native) error = %v, want DeadlineExceeded for concurrency 8", err)
		}
	})
}

func TestAcquireSlotConcurrencyAndCancellation(t *testing.T) {
	const name = "acquire-slot-test"
	provider.ResetProviderPacingForTest()
	defer provider.ResetProviderPacingForTest()
	provider.SetProviderPacingForTest(name, 1000, 100, 2)

	var active, peak atomic.Int32
	var wg sync.WaitGroup
	for range 6 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			release, err := provider.AcquireSlot(context.Background(), name)
			if err != nil {
				return
			}
			cur := active.Add(1)
			for {
				old := peak.Load()
				if cur <= old || peak.CompareAndSwap(old, cur) {
					break
				}
			}
			time.Sleep(8 * time.Millisecond)
			active.Add(-1)
			release()
		}()
	}
	wg.Wait()
	if got := peak.Load(); got > 2 {
		t.Fatalf("peak AcquireSlot concurrency = %d, want <= 2", got)
	}

	// Fill the semaphore with a blocked context to confirm cancellation.
	provider.SetProviderPacingForTest(name, 1000, 100, 1)
	release, err := provider.AcquireSlot(context.Background(), name)
	if err != nil {
		t.Fatalf("AcquireSlot() error = %v", err)
	}
	defer release()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := provider.AcquireSlot(ctx, name); !errors.Is(err, context.Canceled) {
		t.Fatalf("AcquireSlot(canceled) error = %v, want context.Canceled", err)
	}
}

func TestAcquireSlotForPoolSharesDoWithKeysPacing(t *testing.T) {
	const name = "acquire-slot-pool-test"
	provider.ResetProviderPacingForTest()
	defer provider.ResetProviderPacingForTest()

	t.Run("token bucket is shared per pool", func(t *testing.T) {
		provider.ResetProviderPacingForTest()
		provider.SetProviderPacingForTest(name, 25, 1, 8)

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"value":"ok"}`)
		}))
		defer srv.Close()

		pool := keypool.New([]string{"k1"})
		otherPool := keypool.New([]string{"k2"})
		release, err := provider.AcquireSlotForPool(context.Background(), name, pool)
		if err != nil {
			t.Fatalf("first AcquireSlotForPool() error = %v", err)
		}
		release()

		start := time.Now()
		var out testOut
		if err := provider.DoWithKeys(context.Background(), name, srv.Client(), pool, jsonGET(srv.URL, nil), &out); err != nil {
			t.Fatalf("DoWithKeys() error = %v", err)
		}
		elapsed := time.Since(start)
		if elapsed < 20*time.Millisecond {
			t.Fatalf("DoWithKeys() elapsed = %v, want shared per-pool token refill wait (~40ms)", elapsed)
		}
		if elapsed > 2*time.Second {
			t.Fatalf("DoWithKeys() elapsed = %v, want bounded wait", elapsed)
		}

		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancel()
		release, err = provider.AcquireSlotForPool(ctx, name, otherPool)
		if err != nil {
			t.Fatalf("AcquireSlotForPool(otherPool) error = %v, want immediate slot from a separate pool bucket", err)
		}
		release()
	})

	t.Run("concurrency semaphore is shared with DoWithKeys", func(t *testing.T) {
		provider.ResetProviderPacingForTest()
		provider.SetProviderPacingForTest(name, 1000, 100, 1)

		var requests atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requests.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"value":"ok"}`)
		}))
		defer srv.Close()

		pool := keypool.New([]string{"k1"})
		release, err := provider.AcquireSlotForPool(context.Background(), name, pool)
		if err != nil {
			t.Fatalf("AcquireSlotForPool() error = %v", err)
		}
		defer release()

		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		var out testOut
		err = provider.DoWithKeys(ctx, name, srv.Client(), pool, jsonGET(srv.URL, nil), &out)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("DoWithKeys() while slot held error = %v, want DeadlineExceeded", err)
		}
		if got := requests.Load(); got != 0 {
			t.Fatalf("server requests = %d, want 0 while concurrency slot is held", got)
		}

		release()
		again, err := provider.AcquireSlotForPool(context.Background(), name, pool)
		if err != nil {
			t.Fatalf("AcquireSlotForPool() after release error = %v", err)
		}
		again()
	})

	t.Run("canceled context returns context.Canceled", func(t *testing.T) {
		provider.ResetProviderPacingForTest()
		provider.SetProviderPacingForTest(name, 1000, 100, 1)
		pool := keypool.New([]string{"k1"})
		release, err := provider.AcquireSlotForPool(context.Background(), name, pool)
		if err != nil {
			t.Fatalf("AcquireSlotForPool() error = %v", err)
		}
		defer release()
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if _, err := provider.AcquireSlotForPool(ctx, name, pool); !errors.Is(err, context.Canceled) {
			t.Fatalf("AcquireSlotForPool(canceled) error = %v, want context.Canceled", err)
		}
	})
}

func TestDoWithKeysKeyQuotaRotatesWithoutTeamCooldown(t *testing.T) {
	for _, status := range []int{http.StatusPaymentRequired, http.StatusTooManyRequests} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			t.Parallel()
			name := fmt.Sprintf("key-quota-%d", status)
			provider.ResetTeamCooldown(name)
			defer provider.ResetTeamCooldown(name)

			var (
				mu    sync.Mutex
				seen  []string
				calls atomic.Int32
			)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				key := r.Header.Get("X-Test-Key")
				mu.Lock()
				seen = append(seen, key)
				mu.Unlock()
				if key == "k1" {
					if status == http.StatusTooManyRequests {
						w.Header().Set("Retry-After", "1")
					}
					w.WriteHeader(status)
					_, _ = io.WriteString(w, `{"code":"API_KEY_BUDGET_EXCEEDED","error":"key budget exhausted"}`)
					return
				}
				_, _ = io.WriteString(w, `{"value":"ok"}`)
			}))
			defer srv.Close()

			pool := keypool.New([]string{"k1", "k2"})
			rec := &keyRecorder{}
			var out testOut
			err := provider.DoWithKeysOpts(context.Background(), name, srv.Client(), pool, provider.DoOptions{
				TeamCooldown: true,
				KeyQuota: func(gotStatus int, body []byte) bool {
					return gotStatus == status && strings.Contains(string(body), "API_KEY_BUDGET_EXCEEDED")
				},
			}, jsonGET(srv.URL, rec), &out)
			if err != nil {
				t.Fatalf("DoWithKeysOpts() error = %v, want nil after rotating to second key", err)
			}
			if out.Value != "ok" {
				t.Fatalf("out.Value = %q, want ok", out.Value)
			}
			if got := calls.Load(); got != 2 {
				t.Fatalf("server requests = %d, want 2 (key quota must rotate keys)", got)
			}
			if got := rec.snapshot(); !equalStrings(got, []string{"k1", "k2"}) {
				t.Fatalf("request keys = %v, want [k1 k2]", got)
			}
			if got := pool.Failures(0); got != 0 {
				t.Fatalf("Failures(0) = %d, want 0 (key quota exhausts without strike)", got)
			}
			if got := pool.Available(); got != 1 {
				t.Fatalf("Available() = %d, want 1 (only first key exhausted)", got)
			}
			mu.Lock()
			gotSeen := append([]string(nil), seen...)
			mu.Unlock()
			if !equalStrings(gotSeen, []string{"k1", "k2"}) {
				t.Fatalf("server observed keys = %v, want [k1 k2]", gotSeen)
			}
		})
	}
}

func TestDoWithKeysTerminalCooldown(t *testing.T) {
	t.Run("rate limit terminal applies key and team cooldowns once", func(t *testing.T) {
		t.Parallel()
		const name = "terminal-cooldown-429"
		provider.ResetTeamCooldown(name)
		defer provider.ResetTeamCooldown(name)

		var (
			requests   atomic.Int32
			hookCalls  atomic.Int32
			seenStatus atomic.Int32
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requests.Add(1)
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, "spend_cap_exceeded")
		}))
		defer srv.Close()

		pool := keypool.New([]string{"k1", "k2"})
		var out testOut
		opts := provider.DoOptions{
			TeamCooldown: true,
			RateLimitTerminal: func(status int, body []byte) bool {
				return status == http.StatusTooManyRequests && strings.Contains(string(body), "spend_cap_exceeded")
			},
			TerminalCooldown: func(status int, body []byte) (time.Duration, time.Duration) {
				hookCalls.Add(1)
				seenStatus.Store(int32(status))
				return 5 * time.Second, 2 * time.Second
			},
		}
		err := provider.DoWithKeysOpts(context.Background(), name, srv.Client(), pool, opts, jsonGET(srv.URL, nil), &out)
		var httpErr *provider.HTTPError
		if !errors.As(err, &httpErr) {
			t.Fatalf("error = %v, want *provider.HTTPError", err)
		}
		if httpErr.Status != http.StatusTooManyRequests || httpErr.Retryable || httpErr.RetryAfter != 0 {
			t.Fatalf("HTTPError = %+v, want non-retryable terminal 429 without RetryAfter", *httpErr)
		}
		if got := hookCalls.Load(); got != 1 {
			t.Fatalf("TerminalCooldown calls = %d, want 1", got)
		}
		if got := seenStatus.Load(); got != http.StatusTooManyRequests {
			t.Fatalf("TerminalCooldown status = %d, want 429", got)
		}
		if got := requests.Load(); got != 1 {
			t.Fatalf("server requests = %d, want 1 (terminal must not rotate)", got)
		}
		if got := pool.Failures(0); got != 0 {
			t.Fatalf("Failures(0) = %d, want 0 (no strike)", got)
		}
		if got := pool.Available(); got != 1 {
			t.Fatalf("Available() = %d, want 1 (current key exhausted, no strike)", got)
		}

		err = provider.DoWithKeysOpts(context.Background(), name, srv.Client(), pool, opts, jsonGET(srv.URL, nil), &out)
		if !errors.As(err, &httpErr) {
			t.Fatalf("second error = %v, want *provider.HTTPError", err)
		}
		if httpErr.Status != http.StatusTooManyRequests || !httpErr.Retryable ||
			!strings.Contains(httpErr.Body, "team cooldown") {
			t.Fatalf("second HTTPError = %+v, want retryable 429 team cooldown", *httpErr)
		}
		if got := requests.Load(); got != 1 {
			t.Fatalf("server requests after team cooldown = %d, want 1", got)
		}
		if got := hookCalls.Load(); got != 1 {
			t.Fatalf("TerminalCooldown calls after team cooldown = %d, want 1", got)
		}
	})

	t.Run("forbidden terminal applies team cooldown without key strike", func(t *testing.T) {
		t.Parallel()
		const name = "terminal-cooldown-403"
		provider.ResetTeamCooldown(name)
		defer provider.ResetTeamCooldown(name)

		var (
			requests  atomic.Int32
			hookCalls atomic.Int32
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requests.Add(1)
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, "account restricted")
		}))
		defer srv.Close()

		pool := keypool.New([]string{"k1", "k2"})
		var out testOut
		opts := provider.DoOptions{
			TeamCooldown:      true,
			ForbiddenTerminal: true,
			TerminalCooldown: func(status int, body []byte) (time.Duration, time.Duration) {
				hookCalls.Add(1)
				return 5 * time.Minute, 0
			},
		}
		err := provider.DoWithKeysOpts(context.Background(), name, srv.Client(), pool, opts, jsonGET(srv.URL, nil), &out)
		var httpErr *provider.HTTPError
		if !errors.As(err, &httpErr) || httpErr.Status != http.StatusForbidden || httpErr.Retryable {
			t.Fatalf("error = %v, want non-retryable 403 HTTPError", err)
		}
		if got := requests.Load(); got != 1 {
			t.Fatalf("server requests = %d, want 1", got)
		}
		if got := hookCalls.Load(); got != 1 {
			t.Fatalf("TerminalCooldown calls = %d, want 1", got)
		}
		if got := pool.Failures(0); got != 0 {
			t.Fatalf("Failures(0) = %d, want 0", got)
		}
		if got := pool.Available(); got != 2 {
			t.Fatalf("Available() = %d, want 2 (team cooldown must not cool keys)", got)
		}
		err = provider.DoWithKeysOpts(context.Background(), name, srv.Client(), pool, opts, jsonGET(srv.URL, nil), &out)
		if !errors.As(err, &httpErr) || httpErr.Status != http.StatusTooManyRequests ||
			!strings.Contains(httpErr.Body, "team cooldown") {
			t.Fatalf("second error = %v, want 429 team cooldown", err)
		}
		if got := requests.Load(); got != 1 {
			t.Fatalf("server requests after team cooldown = %d, want 1", got)
		}
	})

	t.Run("non-terminal responses do not call TerminalCooldown", func(t *testing.T) {
		t.Parallel()
		var (
			requests  atomic.Int32
			hookCalls atomic.Int32
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requests.Add(1)
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, "key invalid")
		}))
		defer srv.Close()

		pool := keypool.New([]string{"k1", "k2"})
		var out testOut
		err := provider.DoWithKeysOpts(context.Background(), "terminal-cooldown-none", srv.Client(), pool, provider.DoOptions{
			TerminalCooldown: func(status int, body []byte) (time.Duration, time.Duration) {
				hookCalls.Add(1)
				return time.Minute, time.Minute
			},
		}, jsonGET(srv.URL, nil), &out)
		var httpErr *provider.HTTPError
		if !errors.As(err, &httpErr) || httpErr.Status != http.StatusForbidden {
			t.Fatalf("error = %v, want 403 HTTPError after key rotation", err)
		}
		if got := hookCalls.Load(); got != 0 {
			t.Fatalf("TerminalCooldown calls = %d, want 0 for non-terminal 403", got)
		}
		if got := requests.Load(); got != 2 {
			t.Fatalf("server requests = %d, want 2 (default 403 rotates keys)", got)
		}
	})
}

func TestDoWithKeysResponseErrorBreakerAccounting(t *testing.T) {
	t.Run("effective 500 status records breaker failures", func(t *testing.T) {
		t.Parallel()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, `{"value":"ok"}`)
		}))
		defer srv.Close()

		breaker := health.NewCircuitBreaker()
		for i := range 5 {
			pool := keypool.New([]string{"k"})
			var out testOut
			err := provider.DoWithKeysOpts(context.Background(), "response-error-500", srv.Client(), pool, provider.DoOptions{
				MaxAttempts:    1,
				Breaker:        breaker,
				DisableBackoff: true,
				ResponseError: func() *provider.HTTPError {
					return &provider.HTTPError{Provider: "response-error-500", Status: http.StatusInternalServerError, Body: "envelope failure", Retryable: true}
				},
			}, jsonGET(srv.URL, nil), &out)
			var httpErr *provider.HTTPError
			if !errors.As(err, &httpErr) || httpErr.Status != http.StatusInternalServerError || !httpErr.Retryable {
				t.Fatalf("call %d error = %v, want retryable 500 HTTPError", i, err)
			}
		}
		if breaker.State() != "open" {
			t.Fatalf("breaker.State() = %q, want open after five effective 500s", breaker.State())
		}
	})

	t.Run("effective 429 status releases half-open probe", func(t *testing.T) {
		t.Parallel()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, `{"value":"ok"}`)
		}))
		defer srv.Close()

		breaker := health.NewCircuitBreaker()
		breaker.Restore(health.BreakerSnapshot{
			State:               "open",
			ConsecutiveFailures: 5,
			OpenedAt:            time.Now().Add(-11 * time.Second),
		})
		pool := keypool.New([]string{"k", "k2"})
		var out testOut
		err := provider.DoWithKeysOpts(context.Background(), "response-error-429", srv.Client(), pool, provider.DoOptions{
			MaxAttempts:    1,
			Breaker:        breaker,
			DisableBackoff: true,
			ResponseError: func() *provider.HTTPError {
				return &provider.HTTPError{Provider: "response-error-429", Status: http.StatusTooManyRequests, Body: "envelope rate limit", Retryable: true}
			},
		}, jsonGET(srv.URL, nil), &out)
		if err == nil {
			t.Fatal("error = nil, want envelope error")
		}
		if breaker.State() != "half-open" {
			t.Fatalf("breaker.State() = %q, want half-open (probe released, not recorded as success)", breaker.State())
		}
	})

	t.Run("status zero releases half-open probe and is preserved", func(t *testing.T) {
		t.Parallel()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, `{"value":"ok"}`)
		}))
		defer srv.Close()

		breaker := health.NewCircuitBreaker()
		breaker.Restore(health.BreakerSnapshot{
			State:               "open",
			ConsecutiveFailures: 5,
			OpenedAt:            time.Now().Add(-11 * time.Second),
		})
		var hookStatus atomic.Int32
		hookStatus.Store(-1)
		pool := keypool.New([]string{"k"})
		var out testOut
		err := provider.DoWithKeysOpts(context.Background(), "response-error-zero", srv.Client(), pool, provider.DoOptions{
			MaxAttempts:    1,
			Breaker:        breaker,
			DisableBackoff: true,
			AuthFailure: func(status int, body []byte) bool {
				hookStatus.Store(int32(status))
				return false
			},
			ResponseError: func() *provider.HTTPError {
				return &provider.HTTPError{Provider: "response-error-zero", Body: "envelope failed"}
			},
		}, jsonGET(srv.URL, nil), &out)
		var httpErr *provider.HTTPError
		if !errors.As(err, &httpErr) {
			t.Fatalf("error = %v, want *provider.HTTPError", err)
		}
		if httpErr.Status != 0 || httpErr.Body != "envelope failed" || httpErr.Retryable {
			t.Fatalf("HTTPError = %+v, want non-retryable status 0 envelope failure", *httpErr)
		}
		if got := hookStatus.Load(); got != 0 {
			t.Fatalf("AuthFailure status = %d, want actual envelope status 0", got)
		}
		if breaker.State() != "half-open" {
			t.Fatalf("breaker.State() = %q, want half-open (probe released)", breaker.State())
		}
		if ok, _ := breaker.Allow(); !ok {
			t.Fatal("half-open probe was not released")
		}
		breaker.ReleaseProbe()
		if got := pool.Available(); got != 1 {
			t.Fatalf("pool.Available() = %d, want 1", got)
		}
	})

	t.Run("effective 2xx status releases half-open probe without success", func(t *testing.T) {
		t.Parallel()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, `{"value":"ok"}`)
		}))
		defer srv.Close()

		breaker := health.NewCircuitBreaker()
		breaker.Restore(health.BreakerSnapshot{
			State:               "open",
			ConsecutiveFailures: 5,
			OpenedAt:            time.Now().Add(-11 * time.Second),
		})
		pool := keypool.New([]string{"k"})
		var out testOut
		err := provider.DoWithKeysOpts(context.Background(), "response-error-200", srv.Client(), pool, provider.DoOptions{
			MaxAttempts:    1,
			Breaker:        breaker,
			DisableBackoff: true,
			ResponseError: func() *provider.HTTPError {
				return &provider.HTTPError{Provider: "response-error-200", Status: http.StatusOK, Body: "envelope failed"}
			},
		}, jsonGET(srv.URL, nil), &out)
		var httpErr *provider.HTTPError
		if !errors.As(err, &httpErr) || httpErr.Status != http.StatusOK {
			t.Fatalf("error = %v, want HTTPError with status 200", err)
		}
		if breaker.State() != "half-open" {
			t.Fatalf("breaker.State() = %q, want half-open (2xx envelope error must not record success)", breaker.State())
		}
		if ok, _ := breaker.Allow(); !ok {
			t.Fatal("half-open probe was not released")
		}
		breaker.ReleaseProbe()
	})
}

func TestDoWithKeysServerErrorRetryAfter(t *testing.T) {
	t.Run("retry-after header is surfaced on 5xx and 504 errors", func(t *testing.T) {
		t.Parallel()
		for _, status := range []int{http.StatusInternalServerError, http.StatusGatewayTimeout} {
			t.Run(http.StatusText(status), func(t *testing.T) {
				t.Parallel()
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Retry-After", "2")
					w.WriteHeader(status)
					_, _ = io.WriteString(w, "upstream down")
				}))
				defer srv.Close()

				pool := keypool.New([]string{"k"})
				var out testOut
				err := provider.DoWithKeysOpts(context.Background(), fmt.Sprintf("retry-after-%d", status), srv.Client(), pool, provider.DoOptions{
					MaxAttempts:    1,
					DisableBackoff: true,
				}, jsonGET(srv.URL, nil), &out)
				var httpErr *provider.HTTPError
				if !errors.As(err, &httpErr) {
					t.Fatalf("error = %v, want *provider.HTTPError", err)
				}
				if httpErr.Status != status || !httpErr.Retryable || httpErr.RetryAfter != 2*time.Second {
					t.Fatalf("HTTPError = %+v, want retryable %d with RetryAfter 2s", *httpErr, status)
				}
			})
		}
	})

	t.Run("retry-after header extends retry backoff", func(t *testing.T) {
		t.Parallel()
		var requests atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requests.Add(1)
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, "upstream down")
		}))
		defer srv.Close()

		pool := keypool.New([]string{"k1", "k2"})
		var out testOut
		start := time.Now()
		err := provider.DoWithKeysOpts(context.Background(), "retry-after-backoff", srv.Client(), pool, provider.DoOptions{
			BackoffBase: time.Millisecond,
		}, jsonGET(srv.URL, nil), &out)
		elapsed := time.Since(start)
		var httpErr *provider.HTTPError
		if !errors.As(err, &httpErr) || httpErr.Status != http.StatusInternalServerError ||
			httpErr.RetryAfter != time.Second {
			t.Fatalf("error = %v, want HTTPError 500 with RetryAfter 1s", err)
		}
		if got := requests.Load(); got != 2 {
			t.Fatalf("server requests = %d, want 2", got)
		}
		if elapsed < 900*time.Millisecond {
			t.Fatalf("elapsed = %v, want backoff honoring Retry-After 1s", elapsed)
		}
		if elapsed > 3*time.Second {
			t.Fatalf("elapsed = %v, want bounded Retry-After backoff", elapsed)
		}
	})
}

func TestDoWithKeysResponseRetryAfterHook(t *testing.T) {
	t.Run("cooldown statuses use body hook when headers are absent", func(t *testing.T) {
		t.Parallel()
		tests := []struct {
			name         string
			providerName string
			status       int
			wantRetry    time.Duration
		}{
			{name: "429", providerName: "hook-429", status: http.StatusTooManyRequests, wantRetry: 3 * time.Second},
			{name: "402 exhausted", providerName: "exa", status: http.StatusPaymentRequired, wantRetry: 4 * time.Second},
			{name: "432 exhausted", providerName: "tavily", status: 432, wantRetry: 4 * time.Second},
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				body := `{"retry_after_seconds":4}`
				var (
					hookCalls  atomic.Int32
					hookStatus atomic.Int32
					hookBody   atomic.Value
				)
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.WriteHeader(tc.status)
					_, _ = io.WriteString(w, body)
				}))
				defer srv.Close()

				pool := keypool.New([]string{"k1"})
				var out testOut
				err := provider.DoWithKeysOpts(context.Background(), tc.providerName, srv.Client(), pool, provider.DoOptions{
					MaxAttempts:    1,
					DisableBackoff: true,
					ResponseRetryAfter: func(status int, got []byte) time.Duration {
						hookCalls.Add(1)
						hookStatus.Store(int32(status))
						hookBody.Store(string(got))
						return tc.wantRetry
					},
				}, jsonGET(srv.URL, nil), &out)
				var httpErr *provider.HTTPError
				if !errors.As(err, &httpErr) {
					t.Fatalf("error = %v, want *provider.HTTPError", err)
				}
				if httpErr.Status != tc.status || !httpErr.Retryable || httpErr.RetryAfter != tc.wantRetry {
					t.Fatalf("HTTPError = %+v, want status %d retryable with RetryAfter %v", *httpErr, tc.status, tc.wantRetry)
				}
				if got := hookCalls.Load(); got != 1 {
					t.Fatalf("ResponseRetryAfter calls = %d, want 1", got)
				}
				if got := int(hookStatus.Load()); got != tc.status {
					t.Fatalf("ResponseRetryAfter status = %d, want %d", got, tc.status)
				}
				if got, _ := hookBody.Load().(string); got != body {
					t.Fatalf("ResponseRetryAfter body = %q, want %q", got, body)
				}
				if got := pool.Available(); got != 0 {
					t.Fatalf("Available() = %d, want 0 (key cooled by hook retry-after)", got)
				}
			})
		}
	})

	t.Run("timeouts and 5xx surface and honor body hook", func(t *testing.T) {
		t.Parallel()
		for _, status := range []int{http.StatusRequestTimeout, http.StatusGatewayTimeout} {
			t.Run(http.StatusText(status), func(t *testing.T) {
				t.Parallel()
				var requests atomic.Int32
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					requests.Add(1)
					w.WriteHeader(status)
					_, _ = io.WriteString(w, `{"retry_after_seconds":1}`)
				}))
				defer srv.Close()

				pool := keypool.New([]string{"k1", "k2"})
				var out testOut
				start := time.Now()
				err := provider.DoWithKeysOpts(context.Background(), fmt.Sprintf("hook-timeout-%d", status), srv.Client(), pool, provider.DoOptions{
					BackoffBase: time.Millisecond,
					ResponseRetryAfter: func(status int, body []byte) time.Duration {
						if status >= 400 && strings.Contains(string(body), "retry_after_seconds") {
							return 120 * time.Millisecond
						}
						return 0
					},
				}, jsonGET(srv.URL, nil), &out)
				elapsed := time.Since(start)
				var httpErr *provider.HTTPError
				if !errors.As(err, &httpErr) {
					t.Fatalf("error = %v, want *provider.HTTPError", err)
				}
				if httpErr.Status != status || !httpErr.Retryable || httpErr.RetryAfter != 120*time.Millisecond {
					t.Fatalf("HTTPError = %+v, want retryable %d with RetryAfter 120ms", *httpErr, status)
				}
				if got := requests.Load(); got != 2 {
					t.Fatalf("server requests = %d, want 2", got)
				}
				if elapsed < 90*time.Millisecond || elapsed > 3*time.Second {
					t.Fatalf("elapsed = %v, want backoff honoring hook RetryAfter 120ms", elapsed)
				}
			})
		}

		t.Run("5xx hook retry-after extends backoff", func(t *testing.T) {
			t.Parallel()
			var requests atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if requests.Add(1) == 1 {
					w.WriteHeader(http.StatusInternalServerError)
					_, _ = io.WriteString(w, `{"retry_after_seconds":1}`)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"value":"ok"}`)
			}))
			defer srv.Close()

			pool := keypool.New([]string{"k1", "k2"})
			var out testOut
			start := time.Now()
			err := provider.DoWithKeysOpts(context.Background(), "hook-5xx-backoff", srv.Client(), pool, provider.DoOptions{
				BackoffBase: time.Millisecond,
				ResponseRetryAfter: func(status int, body []byte) time.Duration {
					if status == http.StatusInternalServerError && strings.Contains(string(body), "retry_after_seconds") {
						return 150 * time.Millisecond
					}
					return 0
				},
			}, jsonGET(srv.URL, nil), &out)
			elapsed := time.Since(start)
			if err != nil {
				t.Fatalf("DoWithKeysOpts() error = %v, want nil", err)
			}
			if out.Value != "ok" {
				t.Fatalf("out.Value = %q, want ok", out.Value)
			}
			if got := requests.Load(); got != 2 {
				t.Fatalf("server requests = %d, want 2", got)
			}
			if elapsed < 120*time.Millisecond || elapsed > 3*time.Second {
				t.Fatalf("elapsed = %v, want backoff honoring hook RetryAfter 150ms", elapsed)
			}
		})
	})

	t.Run("header and response error hints take precedence over hook", func(t *testing.T) {
		t.Parallel()
		t.Run("retry-after header wins", func(t *testing.T) {
			t.Parallel()
			var hookCalls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Retry-After", "2")
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = io.WriteString(w, `{"retry_after_seconds":30}`)
			}))
			defer srv.Close()

			pool := keypool.New([]string{"k"})
			var out testOut
			err := provider.DoWithKeysOpts(context.Background(), "hook-header-precedence", srv.Client(), pool, provider.DoOptions{
				MaxAttempts: 1,
				ResponseRetryAfter: func(status int, body []byte) time.Duration {
					hookCalls.Add(1)
					return 30 * time.Second
				},
			}, jsonGET(srv.URL, nil), &out)
			var httpErr *provider.HTTPError
			if !errors.As(err, &httpErr) || httpErr.RetryAfter != 2*time.Second {
				t.Fatalf("error = %v, want HTTPError with RetryAfter 2s", err)
			}
			if got := hookCalls.Load(); got != 0 {
				t.Fatalf("ResponseRetryAfter calls = %d, want 0 when Retry-After header present", got)
			}
		})

		t.Run("response error RetryAfter wins", func(t *testing.T) {
			t.Parallel()
			var hookCalls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"value":"ok","retry_after_seconds":30}`)
			}))
			defer srv.Close()

			pool := keypool.New([]string{"k"})
			var out testOut
			err := provider.DoWithKeysOpts(context.Background(), "hook-envelope-precedence", srv.Client(), pool, provider.DoOptions{
				MaxAttempts: 1,
				ResponseError: func() *provider.HTTPError {
					return &provider.HTTPError{
						Status:     http.StatusTooManyRequests,
						Body:       "slow down",
						Retryable:  true,
						RetryAfter: 5 * time.Second,
					}
				},
				ResponseRetryAfter: func(status int, body []byte) time.Duration {
					hookCalls.Add(1)
					return 30 * time.Second
				},
			}, jsonGET(srv.URL, nil), &out)
			var httpErr *provider.HTTPError
			if !errors.As(err, &httpErr) || httpErr.RetryAfter != 5*time.Second {
				t.Fatalf("error = %v, want HTTPError with RetryAfter 5s", err)
			}
			if got := hookCalls.Load(); got != 0 {
				t.Fatalf("ResponseRetryAfter calls = %d, want 0 when ResponseError has RetryAfter", got)
			}
		})

		t.Run("zero hook result falls back to default cooldown", func(t *testing.T) {
			t.Parallel()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = io.WriteString(w, "slow down")
			}))
			defer srv.Close()

			pool := keypool.New([]string{"k"})
			var out testOut
			err := provider.DoWithKeysOpts(context.Background(), "hook-zero-fallback", srv.Client(), pool, provider.DoOptions{
				MaxAttempts:     1,
				DefaultCooldown: 2 * time.Second,
				ResponseRetryAfter: func(status int, body []byte) time.Duration {
					return 0
				},
			}, jsonGET(srv.URL, nil), &out)
			var httpErr *provider.HTTPError
			if !errors.As(err, &httpErr) || httpErr.RetryAfter != 2*time.Second {
				t.Fatalf("error = %v, want HTTPError with default RetryAfter 2s", err)
			}
		})
	})
}

type cancelingReadBody struct {
	cancel context.CancelFunc
}

func (b cancelingReadBody) Read([]byte) (int, error) {
	b.cancel()
	return 0, io.ErrUnexpectedEOF
}

func (cancelingReadBody) Close() error { return nil }

func TestDoWithKeysCallerCancellationDuringBodyRead(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       cancelingReadBody{cancel: cancel},
			Request:    req,
		}, nil
	})}

	breaker := health.NewCircuitBreaker()
	breaker.Restore(health.BreakerSnapshot{
		State:               "open",
		ConsecutiveFailures: 5,
		OpenedAt:            time.Now().Add(-11 * time.Second),
	})
	pool := keypool.New([]string{"k1"})
	var out testOut
	err := provider.DoWithKeysOpts(ctx, "cancel-read-test", client, pool, provider.DoOptions{
		MaxAttempts:    1,
		Breaker:        breaker,
		DisableBackoff: true,
	}, jsonGET("http://example.invalid/cancel-read", nil), &out)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want wrapped context.Canceled", err)
	}
	if errors.Is(err, io.ErrUnexpectedEOF) || strings.Contains(err.Error(), "read response") {
		t.Fatalf("error = %v, want wrapped context error instead of read error", err)
	}
	if breaker.State() != "half-open" {
		t.Fatalf("breaker.State() = %q, want half-open (canceled read must not record breaker failure)", breaker.State())
	}
	if ok, _ := breaker.Allow(); !ok {
		t.Fatal("half-open probe was not released")
	}
	breaker.ReleaseProbe()
	if got := pool.Failures(0); got != 0 {
		t.Fatalf("Failures(0) = %d, want 0", got)
	}
}

func TestDoWithKeysRequestTimeoutBackoff(t *testing.T) {
	t.Parallel()

	t.Run("408 honors Retry-After before rotating keys", func(t *testing.T) {
		t.Parallel()
		var requests atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if requests.Add(1) == 1 {
				w.Header().Set("Retry-After", "1")
				w.WriteHeader(http.StatusRequestTimeout)
				_, _ = io.WriteString(w, "timed out")
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"value":"ok"}`)
		}))
		defer srv.Close()

		pool := keypool.New([]string{"k1", "k2"})
		var out testOut
		start := time.Now()
		err := provider.DoWithKeysOpts(context.Background(), "timeout-408-retry-after", srv.Client(), pool, provider.DoOptions{
			BackoffBase: time.Millisecond,
		}, jsonGET(srv.URL, nil), &out)
		elapsed := time.Since(start)
		if err != nil {
			t.Fatalf("DoWithKeysOpts() error = %v", err)
		}
		if out.Value != "ok" {
			t.Fatalf("out.Value = %q, want ok", out.Value)
		}
		if got := requests.Load(); got != 2 {
			t.Fatalf("server requests = %d, want 2", got)
		}
		if elapsed < 900*time.Millisecond {
			t.Fatalf("elapsed = %v, want 408 backoff honoring Retry-After 1s", elapsed)
		}
		if elapsed > 3*time.Second {
			t.Fatalf("elapsed = %v, want bounded Retry-After backoff", elapsed)
		}
	})

	t.Run("408 honors BackoffBase without Retry-After", func(t *testing.T) {
		t.Parallel()
		var requests atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if requests.Add(1) == 1 {
				w.WriteHeader(http.StatusRequestTimeout)
				_, _ = io.WriteString(w, "timed out")
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"value":"ok"}`)
		}))
		defer srv.Close()

		pool := keypool.New([]string{"k1", "k2"})
		var out testOut
		start := time.Now()
		err := provider.DoWithKeysOpts(context.Background(), "timeout-408-backoff-base", srv.Client(), pool, provider.DoOptions{
			BackoffBase: 120 * time.Millisecond,
		}, jsonGET(srv.URL, nil), &out)
		elapsed := time.Since(start)
		if err != nil {
			t.Fatalf("DoWithKeysOpts() error = %v", err)
		}
		if got := requests.Load(); got != 2 {
			t.Fatalf("server requests = %d, want 2", got)
		}
		if elapsed < 100*time.Millisecond {
			t.Fatalf("elapsed = %v, want 408 inter-attempt backoff", elapsed)
		}
		if elapsed > 2*time.Second {
			t.Fatalf("elapsed = %v, want bounded backoff", elapsed)
		}
	})
}

func TestDoWithKeysResponseErrorRedactsKeyAndTruncatesBody(t *testing.T) {
	t.Parallel()
	const secret = "sk-envelope-secret-987"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"value":"ok"}`)
	}))
	defer srv.Close()

	longBody := "upstream rejected key " + secret + " " + strings.Repeat("é", 300)
	pool := keypool.New([]string{secret})
	var out testOut
	err := provider.DoWithKeysOpts(context.Background(), "response-error-redact", srv.Client(), pool, provider.DoOptions{
		MaxAttempts:    1,
		DisableBackoff: true,
		ResponseError: func() *provider.HTTPError {
			return &provider.HTTPError{
				Provider:     "response-error-redact",
				Status:       http.StatusInternalServerError,
				Body:         longBody,
				UpstreamCode: "code " + secret,
				RequestID:    "req-" + secret,
				Param:        secret,
			}
		},
	}, jsonGET(srv.URL, nil), &out)
	if err == nil {
		t.Fatal("error = nil, want envelope error")
	}
	if strings.Contains(err.Error(), secret) {
		t.Fatalf("error leaked API key: %v", err)
	}
	var httpErr *provider.HTTPError
	if !errors.As(err, &httpErr) {
		t.Fatalf("error = %v, want *provider.HTTPError", err)
	}
	if httpErr.UpstreamCode != "code [redacted]" || httpErr.RequestID != "req-[redacted]" || httpErr.Param != "[redacted]" {
		t.Fatalf("metadata = code %q request %q param %q, want redacted", httpErr.UpstreamCode, httpErr.RequestID, httpErr.Param)
	}
	if !strings.HasPrefix(httpErr.Body, "upstream rejected key [redacted] ") {
		t.Fatalf("HTTPError.Body = %q, want redacted prefix", httpErr.Body)
	}
	if !strings.HasSuffix(httpErr.Body, "...") || !utf8.ValidString(httpErr.Body) {
		t.Fatalf("HTTPError.Body = %q, want rune-safe truncated body with ellipsis", httpErr.Body)
	}
	if got := utf8.RuneCountInString(strings.TrimSuffix(httpErr.Body, "...")); got != 240 {
		t.Fatalf("HTTPError.Body rune count = %d, want 240", got)
	}
}

type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = ' '
	}
	return len(p), nil
}

func TestDoWithKeysOversizeSuccessResponse(t *testing.T) {
	t.Parallel()
	const limit = 8 << 20
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(io.LimitReader(zeroReader{}, limit+1)),
			Request:    req,
		}, nil
	})}
	pool := keypool.New([]string{"k"})
	var out testOut
	err := provider.DoWithKeysOpts(context.Background(), "oversize", client, pool, provider.DoOptions{
		MaxAttempts: 1,
	}, jsonGET("http://example.invalid/oversize", nil), &out)
	if err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("error = %v, want explicit oversize error", err)
	}
	if got := pool.Available(); got != 1 {
		t.Fatalf("Available() = %d, want 1 (oversize error must not cool keys)", got)
	}
}

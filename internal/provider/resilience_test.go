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
			name:      "type fallback and requestId camelCase",
			status:    http.StatusInternalServerError,
			body:      `{"error":{"type":"server_error"},"requestId":"req_flat"}`,
			wantCode:  provider.ErrorCodeUpstreamUnavailable,
			wantUp:    "server_error",
			wantReqID: "req_flat",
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
		{name: "429 rate limit", err: &provider.HTTPError{Status: http.StatusTooManyRequests}, want: provider.ErrRateLimited},
		{name: "402 quota", err: &provider.HTTPError{Status: http.StatusPaymentRequired}, want: provider.ErrQuotaExhausted},
		{name: "432 quota", err: &provider.HTTPError{Status: 432}, want: provider.ErrQuotaExhausted},
		{name: "429 terminal quota body", err: &provider.HTTPError{Status: http.StatusTooManyRequests, Body: "quota_limited"}, want: provider.ErrQuotaExhausted},
		{name: "434 live capacity", err: &provider.HTTPError{Status: 434}, want: provider.ErrRateLimited},
		{name: "circuit open body", err: &provider.HTTPError{Status: http.StatusServiceUnavailable, Body: "circuit open; retry after 5s"}, want: provider.ErrCircuitOpen},
		{name: "500 upstream unavailable", err: &provider.HTTPError{Status: http.StatusInternalServerError}, want: provider.ErrUpstreamUnavailable},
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
	provider.SetProviderPacingForTest(name, 1000, 100, 2)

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
		t.Fatalf("peak concurrent requests = %d, want <= 2", got)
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

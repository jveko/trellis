package provider_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/jveko/trellis/internal/health"
	"github.com/jveko/trellis/internal/keypool"
	"github.com/jveko/trellis/internal/provider"
	"github.com/jveko/trellis/internal/reqid"
)

type testOut struct {
	Value string `json:"value"`
}

type keyRecorder struct {
	mu   sync.Mutex
	keys []string
}

func (r *keyRecorder) add(key string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.keys = append(r.keys, key)
}

func (r *keyRecorder) snapshot() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]string, len(r.keys))
	copy(out, r.keys)
	return out
}

func jsonGET(endpoint string, rec *keyRecorder) func(context.Context, string) (*http.Request, error) {
	return func(ctx context.Context, key string) (*http.Request, error) {
		if rec != nil {
			rec.add(key)
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("X-Test-Key", key)
		return req, nil
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type failingBody struct{}

func (failingBody) Read([]byte) (int, error) { return 0, errors.New("read boom") }
func (failingBody) Close() error             { return nil }

func TestDoWithKeysFailoverTable(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name         string
		statuses     []int
		retryAfter   string
		wantFailures uint32
		wantCooled   bool
	}{
		{name: "429 then success", statuses: []int{http.StatusTooManyRequests, http.StatusOK}, retryAfter: "120", wantFailures: 0, wantCooled: true},
		{name: "401 then success", statuses: []int{http.StatusUnauthorized, http.StatusOK}, wantFailures: 1, wantCooled: true},
		{name: "403 then success", statuses: []int{http.StatusForbidden, http.StatusOK}, wantFailures: 1, wantCooled: true},
		{name: "500 then success", statuses: []int{http.StatusInternalServerError, http.StatusOK}, wantFailures: 0},
		{name: "502 then success", statuses: []int{http.StatusBadGateway, http.StatusOK}, wantFailures: 0},
		{name: "408 then success", statuses: []int{http.StatusRequestTimeout, http.StatusOK}, wantFailures: 0},
		{name: "504 then success", statuses: []int{http.StatusGatewayTimeout, http.StatusOK}, wantFailures: 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var (
				mu       sync.Mutex
				attempt  int
				gotKeys  []string
				requests int
			)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				gotKeys = append(gotKeys, r.Header.Get("X-Test-Key"))
				i := attempt
				attempt++
				requests++
				mu.Unlock()
				if i < len(tc.statuses)-1 {
					if tc.retryAfter != "" {
						w.Header().Set("Retry-After", tc.retryAfter)
					}
					w.WriteHeader(tc.statuses[i])
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"value":"ok"}`)
			}))
			defer srv.Close()

			rec := &keyRecorder{}
			pool := keypool.New([]string{"key-1", "key-2"})
			var out testOut
			err := provider.DoWithKeys(context.Background(), "testprov", srv.Client(), pool, jsonGET(srv.URL, rec), &out)
			if err != nil {
				t.Fatalf("DoWithKeys() error = %v, want nil", err)
			}
			if out.Value != "ok" {
				t.Fatalf("out.Value = %q, want %q", out.Value, "ok")
			}
			mu.Lock()
			reqs := requests
			srvKeys := append([]string(nil), gotKeys...)
			mu.Unlock()
			if reqs != 2 {
				t.Fatalf("server saw %d requests, want 2", reqs)
			}
			wantKeys := []string{"key-1", "key-2"}
			if got := rec.snapshot(); !equalStrings(got, wantKeys) {
				t.Fatalf("request builder keys = %v, want %v", got, wantKeys)
			}
			if !equalStrings(srvKeys, wantKeys) {
				t.Fatalf("server observed keys = %v, want %v", srvKeys, wantKeys)
			}
			if got := pool.Failures(0); got != tc.wantFailures {
				t.Fatalf("Failures(0) = %d, want %d", got, tc.wantFailures)
			}
			if got := pool.Failures(1); got != 0 {
				t.Fatalf("Failures(1) = %d, want 0 after success", got)
			}
			wantAvailable := 2
			if tc.wantCooled {
				wantAvailable = 1
			}
			if got := pool.Available(); got != wantAvailable {
				t.Fatalf("Available() = %d, want %d", got, wantAvailable)
			}
			if tc.wantCooled {
				// The penalized first key must be cooling down, so the next
				// Acquire skips it and hands back the second key.
				if _, key, ok := pool.Acquire(); !ok || key != "key-2" {
					t.Fatalf("Acquire after failover = (%q, %v), want (key-2, true)", key, ok)
				}
			}
		})
	}
}

func TestDoWithKeysFailoverTransportError(t *testing.T) {
	t.Parallel()
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"value":"ok"}`)
	}))
	defer srv.Close()

	base := srv.Client().Transport
	if base == nil {
		base = http.DefaultTransport
	}
	var calls atomic.Int32
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if calls.Add(1) == 1 {
			return nil, errors.New("temporary transport failure")
		}
		return base.RoundTrip(req)
	})}
	rec := &keyRecorder{}
	pool := keypool.New([]string{"key-1", "key-2"})
	var out testOut
	err := provider.DoWithKeys(context.Background(), "testprov", client, pool, jsonGET(srv.URL, rec), &out)
	if err != nil {
		t.Fatalf("DoWithKeys() error = %v, want nil", err)
	}
	if out.Value != "ok" {
		t.Fatalf("out.Value = %q, want ok", out.Value)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("transport calls = %d, want 2", got)
	}
	if got := rec.snapshot(); !equalStrings(got, []string{"key-1", "key-2"}) {
		t.Fatalf("request builder keys = %v, want [key-1 key-2]", got)
	}
	if got := pool.Failures(0); got != 0 {
		t.Fatalf("Failures(0) after transport error = %d, want 0", got)
	}
	if got := pool.Available(); got != 2 {
		t.Fatalf("Available() = %d, want 2 (transport failures must not cool keys)", got)
	}
}

func TestDoWithKeysFailoverReadError(t *testing.T) {
	t.Parallel()
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"value":"ok"}`)
	}))
	defer srv.Close()

	base := srv.Client().Transport
	if base == nil {
		base = http.DefaultTransport
	}
	var calls atomic.Int32
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if calls.Add(1) == 1 {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       failingBody{},
				Request:    req,
			}, nil
		}
		return base.RoundTrip(req)
	})}
	rec := &keyRecorder{}
	pool := keypool.New([]string{"key-1", "key-2"})
	var out testOut
	err := provider.DoWithKeys(context.Background(), "testprov", client, pool, jsonGET(srv.URL, rec), &out)
	if err != nil {
		t.Fatalf("DoWithKeys() error = %v, want nil", err)
	}
	if out.Value != "ok" {
		t.Fatalf("out.Value = %q, want ok", out.Value)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("transport calls = %d, want 2", got)
	}
	if got := rec.snapshot(); !equalStrings(got, []string{"key-1", "key-2"}) {
		t.Fatalf("request builder keys = %v, want [key-1 key-2]", got)
	}
	if got := requests.Load(); got != 1 {
		t.Fatalf("server requests = %d, want 1", got)
	}
	if got := pool.Failures(0); got != 0 {
		t.Fatalf("Failures(0) after read error = %d, want 0", got)
	}
	if got := pool.Available(); got != 2 {
		t.Fatalf("Available() = %d, want 2 (read failures must not cool keys)", got)
	}
}

func TestDoWithKeys429RetryAfterHeader(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name         string
		retryAfter   string
		minWait      time.Duration
		maxWait      time.Duration
		bodyContains string
	}{
		{name: "seconds", retryAfter: "120", minWait: 100 * time.Second, maxWait: 120 * time.Second},
		{name: "no header falls back", retryAfter: "", minWait: 55 * time.Second, maxWait: 60 * time.Second},
		{name: "invalid header falls back", retryAfter: "nonsense", minWait: 55 * time.Second, maxWait: 60 * time.Second},
		{name: "zero header falls back", retryAfter: "0", minWait: 55 * time.Second, maxWait: 60 * time.Second},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.retryAfter != "" {
					w.Header().Set("Retry-After", tc.retryAfter)
				}
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = io.WriteString(w, "slow down")
			}))
			defer srv.Close()

			pool := keypool.New([]string{"secret-key"})
			var out testOut
			err := provider.DoWithKeys(context.Background(), "testprov", srv.Client(), pool, jsonGET(srv.URL, nil), &out)
			var httpErr *provider.HTTPError
			if !errors.As(err, &httpErr) {
				t.Fatalf("error = %v, want *provider.HTTPError", err)
			}
			if httpErr.Status != http.StatusTooManyRequests || !httpErr.Retryable || httpErr.Provider != "testprov" {
				t.Fatalf("HTTPError = %+v, want status 429 retryable provider testprov", *httpErr)
			}
			if strings.Contains(err.Error(), "secret-key") {
				t.Fatalf("error leaked API key: %v", err)
			}
			wait := pool.RetryAfter()
			if wait <= tc.minWait || wait > tc.maxWait {
				t.Fatalf("RetryAfter() = %v, want in (%v, %v]", wait, tc.minWait, tc.maxWait)
			}
			if got := pool.Failures(0); got != 0 {
				t.Fatalf("Failures(0) after 429 = %d, want 0", got)
			}
		})
	}
}

func TestDoWithKeysRateLimitRetriesAfterCooldown(t *testing.T) {
	t.Parallel()
	var (
		mu       sync.Mutex
		requests int
		srvKeys  []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests++
		srvKeys = append(srvKeys, r.Header.Get("X-Test-Key"))
		n := requests
		mu.Unlock()
		if n == 1 {
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, "slow down")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"value":"ok"}`)
	}))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	pool := keypool.New([]string{"k1"})
	var out testOut
	start := time.Now()
	err := provider.DoWithKeysOpts(ctx, "testprov", srv.Client(), pool, provider.DoOptions{}, jsonGET(srv.URL, nil), &out)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("DoWithKeysOpts() error = %v, want nil", err)
	}
	if out.Value != "ok" {
		t.Fatalf("out.Value = %q, want ok", out.Value)
	}
	mu.Lock()
	gotRequests := requests
	gotKeys := append([]string(nil), srvKeys...)
	mu.Unlock()
	if gotRequests != 2 {
		t.Fatalf("server requests = %d, want 2", gotRequests)
	}
	if !equalStrings(gotKeys, []string{"k1", "k1"}) {
		t.Fatalf("server keys = %v, want [k1 k1]", gotKeys)
	}
	if elapsed < 800*time.Millisecond {
		t.Fatalf("elapsed = %v, want >= 800ms waiting for cooldown", elapsed)
	}
	if elapsed > 3*time.Second {
		t.Fatalf("elapsed = %v, want < 3s", elapsed)
	}
	if got := pool.Failures(0); got != 0 {
		t.Fatalf("Failures(0) = %d, want 0", got)
	}
	if got := pool.Available(); got != 1 {
		t.Fatalf("Available() = %d, want 1 after successful retry", got)
	}
	if wait := pool.RetryAfter(); wait != 0 {
		t.Fatalf("RetryAfter() = %v, want 0 after successful retry", wait)
	}
	if idx, key, ok := pool.Acquire(); !ok || idx != 0 || key != "k1" {
		t.Fatalf("Acquire after success = (%d, %q, %v), want (0, k1, true)", idx, key, ok)
	}
}

func TestDoWithKeysRateLimitReturnsWhenBudgetInsufficient(t *testing.T) {
	t.Parallel()
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Header().Set("Retry-After", "5")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, "slow down")
	}))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	pool := keypool.New([]string{"k1"})
	var out testOut
	start := time.Now()
	err := provider.DoWithKeysOpts(ctx, "testprov", srv.Client(), pool, provider.DoOptions{}, jsonGET(srv.URL, nil), &out)
	elapsed := time.Since(start)
	var httpErr *provider.HTTPError
	if !errors.As(err, &httpErr) {
		t.Fatalf("error = %v, want *provider.HTTPError", err)
	}
	if httpErr.Status != http.StatusTooManyRequests || !httpErr.Retryable || httpErr.RetryAfter != 5*time.Second {
		t.Fatalf("HTTPError = %+v, want retryable 429 with RetryAfter 5s", *httpErr)
	}
	if got := requests.Load(); got != 1 {
		t.Fatalf("server requests = %d, want 1", got)
	}
	if elapsed >= 2*time.Second {
		t.Fatalf("elapsed = %v, want immediate return with insufficient budget", elapsed)
	}
	if got := pool.Failures(0); got != 0 {
		t.Fatalf("Failures(0) = %d, want 0 for rate-limited key", got)
	}
	if got := pool.Available(); got != 0 {
		t.Fatalf("Available() = %d, want 0 while key is cooling", got)
	}
}

func TestDoWithKeysRateLimitRetriesAllKeysAcrossRounds(t *testing.T) {
	t.Parallel()
	var (
		mu       sync.Mutex
		requests int
		srvKeys  []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests++
		srvKeys = append(srvKeys, r.Header.Get("X-Test-Key"))
		n := requests
		mu.Unlock()
		if n <= 2 {
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, "slow down")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"value":"ok"}`)
	}))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	pool := keypool.New([]string{"k1", "k2"})
	var out testOut
	start := time.Now()
	err := provider.DoWithKeysOpts(ctx, "testprov", srv.Client(), pool, provider.DoOptions{}, jsonGET(srv.URL, nil), &out)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("DoWithKeysOpts() error = %v, want nil", err)
	}
	if out.Value != "ok" {
		t.Fatalf("out.Value = %q, want ok", out.Value)
	}
	mu.Lock()
	gotRequests := requests
	gotKeys := append([]string(nil), srvKeys...)
	mu.Unlock()
	if gotRequests != 3 {
		t.Fatalf("server requests = %d, want 3 (both keys in round one, then retry)", gotRequests)
	}
	if !equalStrings(gotKeys, []string{"k1", "k2", "k1"}) {
		t.Fatalf("server keys = %v, want [k1 k2 k1]", gotKeys)
	}
	if elapsed < 800*time.Millisecond {
		t.Fatalf("elapsed = %v, want >= 800ms waiting for cooldown", elapsed)
	}
	if elapsed > 3*time.Second {
		t.Fatalf("elapsed = %v, want < 3s", elapsed)
	}
	for i := range 2 {
		if got := pool.Failures(i); got != 0 {
			t.Fatalf("Failures(%d) = %d, want 0", i, got)
		}
	}
	if got := pool.Available(); got < 1 {
		t.Fatalf("Available() = %d, want at least 1 after successful retry", got)
	}
	if wait := pool.RetryAfter(); wait != 0 {
		t.Fatalf("RetryAfter() = %v, want 0 after successful retry", wait)
	}
}

func TestDoWithKeysExhausted402DoesNotRetryWithBudget(t *testing.T) {
	t.Parallel()
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Header().Set("Retry-After", "1")
		w.WriteHeader(http.StatusPaymentRequired)
		_, _ = io.WriteString(w, "out of credits")
	}))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	pool := keypool.New([]string{"k1"})
	var out testOut
	start := time.Now()
	err := provider.DoWithKeysOpts(ctx, "firecrawl", srv.Client(), pool, provider.DoOptions{}, jsonGET(srv.URL, nil), &out)
	elapsed := time.Since(start)
	var httpErr *provider.HTTPError
	if !errors.As(err, &httpErr) {
		t.Fatalf("error = %v, want *provider.HTTPError", err)
	}
	if httpErr.Status != http.StatusPaymentRequired || !httpErr.Retryable {
		t.Fatalf("HTTPError = %+v, want retryable 402", *httpErr)
	}
	if got := requests.Load(); got != 1 {
		t.Fatalf("server requests = %d, want 1 (exhaustion must not retry)", got)
	}
	if elapsed >= 400*time.Millisecond {
		t.Fatalf("elapsed = %v, want immediate return for 402 even with context budget", elapsed)
	}
	if got := pool.Failures(0); got != 0 {
		t.Fatalf("Failures(0) = %d, want 0 for exhausted key", got)
	}
	if got := pool.Available(); got != 0 {
		t.Fatalf("Available() = %d, want 0 for exhausted key", got)
	}
}

func TestDoWithKeysMaxThreeAttemptsWithFiveKeys(t *testing.T) {
	t.Parallel()
	var requests atomic.Int32
	var mu sync.Mutex
	var gotKeys []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		mu.Lock()
		gotKeys = append(gotKeys, r.Header.Get("X-Test-Key"))
		mu.Unlock()
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = io.WriteString(w, "upstream down")
	}))
	defer srv.Close()

	rec := &keyRecorder{}
	pool := keypool.New([]string{"k1", "k2", "k3", "k4", "k5"})
	var out testOut
	err := provider.DoWithKeys(context.Background(), "testprov", srv.Client(), pool, jsonGET(srv.URL, rec), &out)
	var httpErr *provider.HTTPError
	if !errors.As(err, &httpErr) {
		t.Fatalf("error = %v, want *provider.HTTPError", err)
	}
	if httpErr.Status != http.StatusInternalServerError || !httpErr.Retryable {
		t.Fatalf("HTTPError = %+v, want retryable 500", *httpErr)
	}
	if got := requests.Load(); got != 3 {
		t.Fatalf("server requests = %d, want 3", got)
	}
	if got := rec.snapshot(); !equalStrings(got, []string{"k1", "k2", "k3"}) {
		t.Fatalf("request builder keys = %v, want [k1 k2 k3]", got)
	}
	mu.Lock()
	srvKeys := append([]string(nil), gotKeys...)
	mu.Unlock()
	if !equalStrings(srvKeys, []string{"k1", "k2", "k3"}) {
		t.Fatalf("server observed keys = %v, want [k1 k2 k3]", srvKeys)
	}
	for i := range 5 {
		if got := pool.Failures(i); got != 0 {
			t.Fatalf("Failures(%d) = %d, want 0 after server errors", i, got)
		}
	}
	if got := pool.Available(); got != 5 {
		t.Fatalf("Available() = %d, want 5 (5xx must not cool keys)", got)
	}
	for _, wantKey := range []string{"k4", "k5", "k1"} {
		if _, key, ok := pool.Acquire(); !ok || key != wantKey {
			t.Fatalf("Acquire after capped attempts = (%q, %v), want (%s, true)", key, ok, wantKey)
		}
	}
}

func TestDoWithKeysSingleKeyAttemptsOnce(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name          string
		status        int
		wantFailures  uint32
		wantAvailable int
	}{
		{name: "429", status: http.StatusTooManyRequests, wantFailures: 0, wantAvailable: 0},
		{name: "401", status: http.StatusUnauthorized, wantFailures: 1, wantAvailable: 0},
		{name: "403", status: http.StatusForbidden, wantFailures: 1, wantAvailable: 0},
		{name: "500", status: http.StatusInternalServerError, wantFailures: 0, wantAvailable: 1},
		{name: "408", status: http.StatusRequestTimeout, wantFailures: 0, wantAvailable: 1},
		{name: "504", status: http.StatusGatewayTimeout, wantFailures: 0, wantAvailable: 1},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var requests atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, "nope")
			}))
			defer srv.Close()

			rec := &keyRecorder{}
			pool := keypool.New([]string{"only-secret"})
			var out testOut
			err := provider.DoWithKeys(context.Background(), "testprov", srv.Client(), pool, jsonGET(srv.URL, rec), &out)
			var httpErr *provider.HTTPError
			if !errors.As(err, &httpErr) {
				t.Fatalf("error = %v, want *provider.HTTPError", err)
			}
			if httpErr.Status != tc.status || !httpErr.Retryable || httpErr.Provider != "testprov" {
				t.Fatalf("HTTPError = %+v, want status %d retryable testprov", *httpErr, tc.status)
			}
			if got := requests.Load(); got != 1 {
				t.Fatalf("server requests = %d, want 1", got)
			}
			if got := rec.snapshot(); !equalStrings(got, []string{"only-secret"}) {
				t.Fatalf("request builder keys = %v, want [only-secret]", got)
			}
			if strings.Contains(err.Error(), "only-secret") {
				t.Fatalf("error leaked API key: %v", err)
			}
			if got := pool.Failures(0); got != tc.wantFailures {
				t.Fatalf("Failures(0) = %d, want %d", got, tc.wantFailures)
			}
			if got := pool.Available(); got != tc.wantAvailable {
				t.Fatalf("Available() = %d, want %d", got, tc.wantAvailable)
			}
		})
	}
}

func TestDoWithKeysNonAuth4xxDoesNotRetry(t *testing.T) {
	t.Parallel()
	tests := []int{http.StatusBadRequest, http.StatusNotFound, http.StatusUnprocessableEntity}
	for _, status := range tests {
		t.Run(http.StatusText(status), func(t *testing.T) {
			t.Parallel()
			var requests atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				w.WriteHeader(status)
				_, _ = io.WriteString(w, "bad request body")
			}))
			defer srv.Close()

			rec := &keyRecorder{}
			pool := keypool.New([]string{"k1", "k2", "k3"})
			var out testOut
			err := provider.DoWithKeys(context.Background(), "testprov", srv.Client(), pool, jsonGET(srv.URL, rec), &out)
			var httpErr *provider.HTTPError
			if !errors.As(err, &httpErr) {
				t.Fatalf("error = %v, want *provider.HTTPError", err)
			}
			if httpErr.Status != status || httpErr.Retryable {
				t.Fatalf("HTTPError = %+v, want non-retryable status %d", *httpErr, status)
			}
			if got := requests.Load(); got != 1 {
				t.Fatalf("server requests = %d, want 1", got)
			}
			if got := rec.snapshot(); !equalStrings(got, []string{"k1"}) {
				t.Fatalf("request builder keys = %v, want [k1]", got)
			}
			if got := pool.Failures(0); got != 0 {
				t.Fatalf("Failures(0) = %d, want 0 after permanent 4xx", got)
			}
			if got := pool.Available(); got != 3 {
				t.Fatalf("Available() = %d, want 3 after permanent 4xx", got)
			}
			// k1 must not have been cooled: after k2 and k3, round-robin returns k1.
			var gotAcquire []string
			for range 3 {
				_, key, ok := pool.Acquire()
				if !ok {
					t.Fatal("Acquire returned ok=false")
				}
				gotAcquire = append(gotAcquire, key)
			}
			if !equalStrings(gotAcquire, []string{"k2", "k3", "k1"}) {
				t.Fatalf("Acquire sequence = %v, want [k2 k3 k1]", gotAcquire)
			}
		})
	}
}

func TestDoWithKeysDecodeError(t *testing.T) {
	t.Parallel()
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "this is not json")
	}))
	defer srv.Close()

	const secret = "sk-secret-decode"
	rec := &keyRecorder{}
	pool := keypool.New([]string{secret, "second-secret"})
	var out testOut
	err := provider.DoWithKeys(context.Background(), "testprov", srv.Client(), pool, jsonGET(srv.URL, rec), &out)
	if err == nil {
		t.Fatal("DoWithKeys() error = nil, want decode error")
	}
	if !strings.Contains(err.Error(), "decode response") {
		t.Fatalf("error = %v, want decode response error", err)
	}
	if strings.Contains(err.Error(), secret) || strings.Contains(err.Error(), "second-secret") {
		t.Fatalf("error leaked API key: %v", err)
	}
	if got := requests.Load(); got != 1 {
		t.Fatalf("server requests = %d, want 1 (decode errors are not retried)", got)
	}
}

func TestDoWithKeysErrorsNeverContainAPIKeys(t *testing.T) {
	t.Parallel()
	const secret = "sk-live-supersecret"
	tests := []struct {
		name  string
		build func(t *testing.T) (*http.Client, func(context.Context, string) (*http.Request, error))
	}{
		{
			name: "401 body",
			build: func(t *testing.T) (*http.Client, func(context.Context, string) (*http.Request, error)) {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.WriteHeader(http.StatusUnauthorized)
					_, _ = io.WriteString(w, "unauthorized")
				}))
				t.Cleanup(srv.Close)
				return srv.Client(), jsonGET(srv.URL, nil)
			},
		},
		{
			name: "500 body",
			build: func(t *testing.T) (*http.Client, func(context.Context, string) (*http.Request, error)) {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.WriteHeader(http.StatusInternalServerError)
					_, _ = io.WriteString(w, "internal server error")
				}))
				t.Cleanup(srv.Close)
				return srv.Client(), jsonGET(srv.URL, nil)
			},
		},
		{
			name: "429 body",
			build: func(t *testing.T) (*http.Client, func(context.Context, string) (*http.Request, error)) {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.WriteHeader(http.StatusTooManyRequests)
					_, _ = io.WriteString(w, "rate limited")
				}))
				t.Cleanup(srv.Close)
				return srv.Client(), jsonGET(srv.URL, nil)
			},
		},
		{
			name: "400 body",
			build: func(t *testing.T) (*http.Client, func(context.Context, string) (*http.Request, error)) {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.WriteHeader(http.StatusBadRequest)
					_, _ = io.WriteString(w, "bad request")
				}))
				t.Cleanup(srv.Close)
				return srv.Client(), jsonGET(srv.URL, nil)
			},
		},
		{
			name: "decode",
			build: func(t *testing.T) (*http.Client, func(context.Context, string) (*http.Request, error)) {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					_, _ = io.WriteString(w, "not json")
				}))
				t.Cleanup(srv.Close)
				return srv.Client(), jsonGET(srv.URL, nil)
			},
		},
		{
			name: "transport",
			build: func(t *testing.T) (*http.Client, func(context.Context, string) (*http.Request, error)) {
				client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
					return nil, errors.New("dial failed")
				})}
				return client, jsonGET("http://example.invalid/", nil)
			},
		},
		{
			name: "request builder",
			build: func(t *testing.T) (*http.Client, func(context.Context, string) (*http.Request, error)) {
				return &http.Client{}, func(context.Context, string) (*http.Request, error) {
					return nil, errors.New("build failed")
				}
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			client, newReq := tc.build(t)
			pool := keypool.New([]string{secret})
			var out testOut
			err := provider.DoWithKeys(context.Background(), "testprov", client, pool, newReq, &out)
			if err == nil {
				t.Fatal("DoWithKeys() error = nil, want error")
			}
			if strings.Contains(err.Error(), secret) {
				t.Fatalf("error leaked API key: %v", err)
			}
			if strings.Contains(err.Error(), "supersecret") {
				t.Fatalf("error leaked API key fragment: %v", err)
			}
		})
	}
}

func TestRedactKeySanitizesAndTruncates(t *testing.T) {
	t.Parallel()
	const secret = "sk-helper-secret"
	got := provider.RedactKey("  upstream rejected "+secret+" and "+secret+"  ", secret)
	if got != "upstream rejected [redacted] and [redacted]" {
		t.Fatalf("RedactKey() = %q, want redacted trimmed text", got)
	}
	if strings.Contains(got, secret) {
		t.Fatalf("RedactKey() leaked API key: %q", got)
	}

	long := strings.Repeat("é", 300)
	got = provider.RedactKey(long, secret)
	if !utf8.ValidString(got) {
		t.Fatalf("RedactKey() produced invalid UTF-8: %q", got)
	}
	if !strings.HasSuffix(got, "...") {
		t.Fatalf("RedactKey() = %q, want ellipsis suffix", got)
	}
	if count := utf8.RuneCountInString(strings.TrimSuffix(got, "...")); count != 240 {
		t.Fatalf("RedactKey() rune count = %d, want 240", count)
	}
}

func TestDoWithKeysRedactsEchoedAPIKeyFromErrorBody(t *testing.T) {
	t.Parallel()
	const secret = "sk-echo-secret-123"
	tests := []struct {
		name      string
		status    int
		retryable bool
	}{
		{name: "401 unauthorized", status: http.StatusUnauthorized, retryable: true},
		{name: "429 rate limited", status: http.StatusTooManyRequests, retryable: true},
		{name: "500 server error", status: http.StatusInternalServerError, retryable: true},
		{name: "400 default non-retryable", status: http.StatusBadRequest, retryable: false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, "upstream rejected key "+secret+" (again "+secret+")")
			}))
			defer srv.Close()

			pool := keypool.New([]string{secret})
			var out testOut
			err := provider.DoWithKeys(context.Background(), "testprov", srv.Client(), pool, jsonGET(srv.URL, nil), &out)
			if err == nil {
				t.Fatal("DoWithKeys() error = nil, want error")
			}
			if strings.Contains(err.Error(), secret) {
				t.Fatalf("error leaked echoed API key: %v", err)
			}
			if !strings.Contains(err.Error(), "[redacted]") {
				t.Fatalf("error = %v, want redacted marker", err)
			}
			var httpErr *provider.HTTPError
			if !errors.As(err, &httpErr) {
				t.Fatalf("error = %v, want *provider.HTTPError", err)
			}
			if httpErr.Status != tc.status || httpErr.Retryable != tc.retryable {
				t.Fatalf("HTTPError = %+v, want status %d retryable %v", *httpErr, tc.status, tc.retryable)
			}
			wantBody := "upstream rejected key [redacted] (again [redacted])"
			if httpErr.Body != wantBody {
				t.Fatalf("HTTPError.Body = %q, want %q", httpErr.Body, wantBody)
			}
		})
	}
}

func TestDoWithKeysContextCancellationMapsToContextError(t *testing.T) {
	t.Parallel()
	t.Run("canceled", func(t *testing.T) {
		t.Parallel()
		var requests atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requests.Add(1)
			_, _ = io.WriteString(w, `{"value":"ok"}`)
		}))
		defer srv.Close()
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		pool := keypool.New([]string{"k1"})
		var out testOut
		err := provider.DoWithKeys(ctx, "testprov", srv.Client(), pool, jsonGET(srv.URL, nil), &out)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("error = %v, want context.Canceled", err)
		}
		if !strings.Contains(err.Error(), "testprov") {
			t.Fatalf("error = %v, want provider name", err)
		}
		if got := requests.Load(); got != 0 {
			t.Fatalf("server requests = %d, want 0", got)
		}
	})
	t.Run("deadline exceeded", func(t *testing.T) {
		t.Parallel()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, `{"value":"ok"}`)
		}))
		defer srv.Close()
		ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
		defer cancel()
		pool := keypool.New([]string{"k1"})
		var out testOut
		err := provider.DoWithKeys(ctx, "testprov", srv.Client(), pool, jsonGET(srv.URL, nil), &out)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("error = %v, want context.DeadlineExceeded", err)
		}
	})
}

func TestDoWithKeysAllKeysCooling(t *testing.T) {
	t.Parallel()
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		_, _ = io.WriteString(w, `{"value":"ok"}`)
	}))
	defer srv.Close()

	pool := keypool.New([]string{"cooling-secret"})
	pool.Cool(0, time.Minute)
	var out testOut
	err := provider.DoWithKeys(context.Background(), "testprov", srv.Client(), pool, jsonGET(srv.URL, nil), &out)
	var httpErr *provider.HTTPError
	if !errors.As(err, &httpErr) {
		t.Fatalf("error = %v, want *provider.HTTPError", err)
	}
	if httpErr.Status != http.StatusTooManyRequests || !httpErr.Retryable || !strings.Contains(httpErr.Body, "cooling") {
		t.Fatalf("HTTPError = %+v, want retryable 429 cooling message", *httpErr)
	}
	if httpErr.RetryAfter <= 55*time.Second || httpErr.RetryAfter > time.Minute {
		t.Fatalf("HTTPError.RetryAfter = %v, want in (55s, 1m]", httpErr.RetryAfter)
	}
	if got := requests.Load(); got != 0 {
		t.Fatalf("server requests = %d, want 0", got)
	}
}

func TestDoWithKeysPoolEmptiedByAdminReturnsNoKeys(t *testing.T) {
	t.Parallel()
	pool := keypool.New([]string{"admin-key-1", "admin-key-2"})
	var requests atomic.Int32
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		requests.Add(1)
		pool.Sync(nil)
		return &http.Response{
			StatusCode: http.StatusTooManyRequests,
			Header:     make(http.Header),
			Body:       io.NopCloser(strings.NewReader(`{"error":"rate limited"}`)),
			Request:    r,
		}, nil
	})}
	var out testOut
	err := provider.DoWithKeysOpts(context.Background(), "testprov", client, pool, provider.DoOptions{MaxAttempts: 2},
		func(ctx context.Context, key string) (*http.Request, error) {
			return http.NewRequestWithContext(ctx, http.MethodGet, "https://example.invalid/test", nil)
		}, &out)
	if !errors.Is(err, provider.ErrNoKeys) {
		t.Fatalf("error = %v, want provider.ErrNoKeys", err)
	}
	var httpErr *provider.HTTPError
	if errors.As(err, &httpErr) {
		t.Fatalf("error = %v, must not be an HTTPError", err)
	}
	if got := requests.Load(); got != 1 {
		t.Fatalf("server requests = %d, want 1", got)
	}
}

func TestDoWithKeysConfigurationErrors(t *testing.T) {
	t.Parallel()
	var out testOut
	if err := provider.DoWithKeys(context.Background(), "testprov", nil, keypool.New([]string{"k"}), func(context.Context, string) (*http.Request, error) {
		t.Fatal("request builder must not be called without a client")
		return nil, nil
	}, &out); err == nil || !strings.Contains(err.Error(), "HTTP client") {
		t.Fatalf("nil client error = %v, want HTTP client error", err)
	}
	for _, pool := range []*keypool.Pool{nil, keypool.New(nil), keypool.New([]string{"", " "})} {
		err := provider.DoWithKeys(context.Background(), "testprov", &http.Client{}, pool, func(context.Context, string) (*http.Request, error) {
			t.Fatal("request builder must not be called without keys")
			return nil, nil
		}, &out)
		if err == nil || !strings.Contains(err.Error(), "no API keys") {
			t.Fatalf("empty pool error = %v, want no API keys error", err)
		}
	}
}

func TestTruncate(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		in        string
		max       int
		want      string
		truncated bool
	}{
		{name: "under limit", in: "héllo", max: 10, want: "héllo", truncated: false},
		{name: "exact boundary", in: "héllo", max: 5, want: "héllo", truncated: false},
		{name: "ascii cut", in: "hello world", max: 5, want: "hello", truncated: true},
		{name: "multibyte cut", in: "aé€😀z", max: 3, want: "aé€", truncated: true},
		{name: "trailing spaces trimmed on cut", in: "abc   def", max: 3, want: "abc", truncated: true},
		{name: "trailing whitespace removed", in: "abc   ", max: 3, want: "abc", truncated: true},
		{name: "one multibyte rune", in: "éa", max: 1, want: "é", truncated: true},
		{name: "zero max returns input", in: "hello", max: 0, want: "hello", truncated: false},
		{name: "negative max returns input", in: "hello", max: -2, want: "hello", truncated: false},
		{name: "empty input", in: "", max: 5, want: "", truncated: false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, truncated := provider.Truncate(tc.in, tc.max)
			if got != tc.want || truncated != tc.truncated {
				t.Fatalf("Truncate(%q, %d) = (%q, %v), want (%q, %v)", tc.in, tc.max, got, truncated, tc.want, tc.truncated)
			}
			if !utf8.ValidString(got) {
				t.Fatalf("Truncate(%q, %d) produced invalid UTF-8: %q", tc.in, tc.max, got)
			}
		})
	}
}

func TestValidateURL(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		raw     string
		want    string
		wantErr string
	}{
		{name: "strips fragment", raw: "https://example.com/page#section", want: "https://example.com/page"},
		{name: "trims whitespace and fragment", raw: "  http://example.com/a?b=1#frag  ", want: "http://example.com/a?b=1"},
		{name: "empty", raw: "", wantErr: "must not be empty"},
		{name: "whitespace only", raw: "   ", wantErr: "must not be empty"},
		{name: "relative path", raw: "/relative/path", wantErr: "scheme"},
		{name: "bare host", raw: "example.com/page", wantErr: "scheme"},
		{name: "ftp scheme", raw: "ftp://example.com/file", wantErr: "scheme"},
		{name: "javascript scheme", raw: "javascript:alert(1)", wantErr: "scheme"},
		{name: "missing host", raw: "https:///path", wantErr: "host"},
		{name: "credentials", raw: "https://user:pass@example.com/", wantErr: "credentials"},
		{name: "username only", raw: "https://user@example.com/", wantErr: "credentials"},
		{name: "malformed ipv6", raw: "http://[::1", wantErr: "invalid url"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := provider.ValidateURL(tc.raw)
			if tc.wantErr != "" {
				if err == nil {
					t.Fatalf("ValidateURL(%q) error = nil, want error containing %q", tc.raw, tc.wantErr)
				}
				if !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("ValidateURL(%q) error = %v, want containing %q", tc.raw, err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("ValidateURL(%q) error = %v, want nil", tc.raw, err)
			}
			if got != tc.want {
				t.Fatalf("ValidateURL(%q) = %q, want %q", tc.raw, got, tc.want)
			}
		})
	}
}

func TestNormalizeURL(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		raw  string
		want string
		ok   bool
	}{
		{name: "host case default https port trailing slash", raw: "HTTPS://Example.COM:443/", want: "https://example.com", ok: true},
		{name: "http default port and path", raw: "http://Example.com:80/Path/", want: "http://example.com/Path", ok: true},
		{name: "non-default port kept", raw: "http://example.com:8080/a/", want: "http://example.com:8080/a", ok: true},
		{name: "fragment dropped", raw: "https://example.com/a#frag", want: "https://example.com/a", ok: true},
		{name: "tracking params stripped and sorted", raw: "https://example.com/x?utm_source=n&b=2&a=1&fbclid=z&gclid=q&ref=r&ref_url=u&ref_src=s&UTM_Medium=m&mc_cid=1&keep=yes", want: "https://example.com/x?a=1&b=2&keep=yes&ref=r&ref_url=u", ok: true},
		{name: "only tracking leaves no query", raw: "https://example.com/x?utm_campaign=c", want: "https://example.com/x", ok: true},
		{name: "whitespace trimmed", raw: "  https://example.com/a  ", want: "https://example.com/a", ok: true},
		{name: "nested trailing slashes trimmed", raw: "https://example.com/a/b//", want: "https://example.com/a/b", ok: true},
		{name: "query order normalized", raw: "https://example.com/?b=2&a=1", want: "https://example.com?a=1&b=2", ok: true},
		{name: "ipv6 default port", raw: "https://[::1]:443/", want: "https://[::1]", ok: true},
		{name: "ipv6 non-default port", raw: "https://[::1]:8443/x/", want: "https://[::1]:8443/x", ok: true},
		{name: "ftp rejected", raw: "ftp://example.com/x", ok: false},
		{name: "relative rejected", raw: "/path", ok: false},
		{name: "empty rejected", raw: "", ok: false},
		{name: "missing host rejected", raw: "https:///path", ok: false},
		{name: "malformed rejected", raw: "http://[::1", ok: false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, ok := provider.NormalizeURL(tc.raw)
			if ok != tc.ok {
				t.Fatalf("NormalizeURL(%q) ok = %v, want %v (got %q)", tc.raw, ok, tc.ok, got)
			}
			if !ok {
				if got != "" {
					t.Fatalf("NormalizeURL(%q) = %q on failure, want empty", tc.raw, got)
				}
				return
			}
			if got != tc.want {
				t.Fatalf("NormalizeURL(%q) = %q, want %q", tc.raw, got, tc.want)
			}
			again, ok := provider.NormalizeURL(got)
			if !ok || again != got {
				t.Fatalf("NormalizeURL is not idempotent for %q: %q -> (%q, %v)", got, tc.raw, again, ok)
			}
		})
	}

	t.Run("distinct paths remain distinct", func(t *testing.T) {
		t.Parallel()
		a, okA := provider.NormalizeURL("https://example.com/a")
		b, okB := provider.NormalizeURL("https://example.com/b")
		c, okC := provider.NormalizeURL("https://example.com/A")
		if !okA || !okB || !okC {
			t.Fatalf("normalize failed: okA=%v okB=%v okC=%v", okA, okB, okC)
		}
		if a == b || a == c {
			t.Fatalf("distinct paths collapsed: a=%q b=%q c=%q", a, b, c)
		}
	})

	t.Run("equivalent URLs dedupe to same key", func(t *testing.T) {
		t.Parallel()
		u1, ok1 := provider.NormalizeURL("HTTPS://Example.com:443/path/?utm_source=a&b=2&a=1#x")
		u2, ok2 := provider.NormalizeURL("https://example.com/path?a=1&b=2")
		if !ok1 || !ok2 || u1 != u2 {
			t.Fatalf("NormalizeURL mismatch: %q (%v) vs %q (%v)", u1, ok1, u2, ok2)
		}
	})
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestStringListUnmarshalJSON(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		input   string
		want    provider.StringList
		wantErr bool
	}{
		{name: "string trimmed", input: `"  hello  "`, want: provider.StringList{"hello"}},
		{name: "empty string", input: `"   "`, want: nil},
		{name: "null", input: `null`, want: nil},
		{name: "padded null", input: ` null `, want: nil},
		{name: "empty data", input: ``, want: nil},
		{name: "array trims and drops empties", input: `[" a ", "", "  ", "b"]`, want: provider.StringList{"a", "b"}},
		{name: "empty array", input: `[]`, want: provider.StringList{}},
		{name: "invalid json", input: `{`, wantErr: true},
		{name: "number", input: `123`, wantErr: true},
		{name: "array with number", input: `["a", 1]`, wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var got provider.StringList
			err := got.UnmarshalJSON([]byte(tc.input))
			if tc.wantErr {
				if err == nil {
					t.Fatalf("UnmarshalJSON(%q) error = nil, want error", tc.input)
				}
				return
			}
			if err != nil {
				t.Fatalf("UnmarshalJSON(%q) error = %v", tc.input, err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("UnmarshalJSON(%q) = %#v, want %#v", tc.input, got, tc.want)
			}
		})
	}
}

func TestIsExhaustedStatus(t *testing.T) {
	t.Parallel()
	tests := []struct {
		provider string
		status   int
		want     bool
	}{
		{provider: "firecrawl", status: http.StatusPaymentRequired, want: true},
		{provider: "firecrawl", status: http.StatusTooManyRequests, want: true},
		{provider: "firecrawl", status: http.StatusInternalServerError, want: false},
		{provider: "exa", status: http.StatusPaymentRequired, want: true},
		{provider: "exa", status: http.StatusTooManyRequests, want: true},
		{provider: "exa", status: http.StatusBadGateway, want: false},
		{provider: "tavily", status: http.StatusTooManyRequests, want: true},
		{provider: "tavily", status: 432, want: true},
		{provider: "tavily", status: 433, want: true},
		{provider: "tavily", status: http.StatusPaymentRequired, want: false},
		{provider: "tavily", status: http.StatusInternalServerError, want: false},
		{provider: "other", status: http.StatusPaymentRequired, want: true},
		{provider: "other", status: http.StatusTooManyRequests, want: true},
		{provider: "other", status: http.StatusBadRequest, want: false},
	}
	for _, tc := range tests {
		t.Run(fmt.Sprintf("%s/%d", tc.provider, tc.status), func(t *testing.T) {
			t.Parallel()
			if got := provider.IsExhaustedStatus(tc.provider, tc.status); got != tc.want {
				t.Fatalf("IsExhaustedStatus(%q, %d) = %v, want %v", tc.provider, tc.status, got, tc.want)
			}
		})
	}
}

func TestDoWithKeysExhaustionStatusesCoolWithoutFailStrikes(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		provider string
		status   int
	}{
		{name: "firecrawl 402", provider: "firecrawl", status: http.StatusPaymentRequired},
		{name: "exa 402", provider: "exa", status: http.StatusPaymentRequired},
		{name: "tavily 432", provider: "tavily", status: 432},
		{name: "tavily 433", provider: "tavily", status: 433},
		{name: "tavily 429", provider: "tavily", status: http.StatusTooManyRequests},
		{name: "default 402", provider: "other", status: http.StatusPaymentRequired},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var requests atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, "rate limited")
			}))
			defer srv.Close()

			pool := keypool.New([]string{"secret-key"})
			var out testOut
			err := provider.DoWithKeys(context.Background(), tc.provider, srv.Client(), pool, jsonGET(srv.URL, nil), &out)
			var httpErr *provider.HTTPError
			if !errors.As(err, &httpErr) {
				t.Fatalf("error = %v, want *provider.HTTPError", err)
			}
			if httpErr.Status != tc.status || !httpErr.Retryable || httpErr.Provider != tc.provider {
				t.Fatalf("HTTPError = %+v, want status %d retryable provider %s", *httpErr, tc.status, tc.provider)
			}
			if httpErr.RetryAfter != 60*time.Second {
				t.Fatalf("HTTPError.RetryAfter = %v, want 60s", httpErr.RetryAfter)
			}
			if got := requests.Load(); got != 1 {
				t.Fatalf("server requests = %d, want 1", got)
			}
			if got := pool.Failures(0); got != 0 {
				t.Fatalf("Failures(0) = %d, want 0 for exhausted status", got)
			}
			if got := pool.Available(); got != 0 {
				t.Fatalf("Available() = %d, want 0", got)
			}
			if wait := pool.RetryAfter(); wait <= 55*time.Second || wait > 60*time.Second {
				t.Fatalf("RetryAfter() = %v, want in (55s, 60s]", wait)
			}
		})
	}
}

func TestDoWithKeysOptionsMaxAttempts(t *testing.T) {
	t.Parallel()

	t.Run("caps attempts by MaxAttempts", func(t *testing.T) {
		t.Parallel()
		var requests atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requests.Add(1)
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, "down")
		}))
		defer srv.Close()

		pool := keypool.New([]string{"k1", "k2", "k3", "k4", "k5"})
		var out testOut
		err := provider.DoWithKeysOpts(context.Background(), "testprov", srv.Client(), pool, provider.DoOptions{
			MaxAttempts: 2,
		}, jsonGET(srv.URL, nil), &out)
		var httpErr *provider.HTTPError
		if !errors.As(err, &httpErr) || httpErr.Status != http.StatusInternalServerError {
			t.Fatalf("error = %v, want HTTPError 500", err)
		}
		if got := requests.Load(); got != 2 {
			t.Fatalf("server requests = %d, want 2", got)
		}
		for i := range 5 {
			if got := pool.Failures(i); got != 0 {
				t.Fatalf("Failures(%d) = %d, want 0 after server errors", i, got)
			}
		}
		if got := pool.Available(); got != 5 {
			t.Fatalf("Available() = %d, want 5", got)
		}
		if _, key, ok := pool.Acquire(); !ok || key != "k3" {
			t.Fatalf("next Acquire = (%q, %v), want (k3, true)", key, ok)
		}
	})

	t.Run("caps attempts by pool length", func(t *testing.T) {
		t.Parallel()
		var requests atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requests.Add(1)
			w.WriteHeader(http.StatusBadGateway)
			_, _ = io.WriteString(w, "down")
		}))
		defer srv.Close()

		pool := keypool.New([]string{"k1", "k2"})
		var out testOut
		err := provider.DoWithKeysOpts(context.Background(), "testprov", srv.Client(), pool, provider.DoOptions{
			MaxAttempts: 10,
		}, jsonGET(srv.URL, nil), &out)
		var httpErr *provider.HTTPError
		if !errors.As(err, &httpErr) || httpErr.Status != http.StatusBadGateway {
			t.Fatalf("error = %v, want HTTPError 502", err)
		}
		if got := requests.Load(); got != 2 {
			t.Fatalf("server requests = %d, want 2", got)
		}
		for i := range 2 {
			if got := pool.Failures(i); got != 0 {
				t.Fatalf("Failures(%d) = %d, want 0 after server errors", i, got)
			}
		}
		if got := pool.Available(); got != 2 {
			t.Fatalf("Available() = %d, want 2", got)
		}
	})
}

func TestDoWithKeysStopOnTimeout(t *testing.T) {
	t.Parallel()

	for _, status := range []int{http.StatusRequestTimeout, http.StatusGatewayTimeout} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			t.Run("stop on timeout returns without next key or key strike", func(t *testing.T) {
				t.Parallel()
				var requests atomic.Int32
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					requests.Add(1)
					w.WriteHeader(status)
					_, _ = io.WriteString(w, "timed out")
				}))
				defer srv.Close()

				pool := keypool.New([]string{"k1", "k2"})
				var out testOut
				err := provider.DoWithKeysOpts(context.Background(), "testprov", srv.Client(), pool, provider.DoOptions{
					MaxAttempts:   3,
					StopOnTimeout: true,
				}, jsonGET(srv.URL, nil), &out)
				var httpErr *provider.HTTPError
				if !errors.As(err, &httpErr) {
					t.Fatalf("error = %v, want *provider.HTTPError", err)
				}
				if httpErr.Status != status || httpErr.Retryable || httpErr.Body != "timed out" {
					t.Fatalf("HTTPError = %+v, want non-retryable %d timeout", *httpErr, status)
				}
				info := provider.ClassifyError(err)
				if info.Code != provider.ErrorCodeTimeout || info.Retryable {
					t.Fatalf("ClassifyError() = %+v, want non-retryable timeout", info)
				}
				if got := requests.Load(); got != 1 {
					t.Fatalf("server requests = %d, want 1", got)
				}
				if got := pool.Failures(0); got != 0 {
					t.Fatalf("Failures(0) = %d, want 0", got)
				}
				if got := pool.Failures(1); got != 0 {
					t.Fatalf("Failures(1) = %d, want 0", got)
				}
				if got := pool.Available(); got != 2 {
					t.Fatalf("Available() = %d, want 2", got)
				}
			})

			t.Run("default retries on next key without key strikes", func(t *testing.T) {
				t.Parallel()
				var requests atomic.Int32
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					requests.Add(1)
					w.WriteHeader(status)
					_, _ = io.WriteString(w, "timed out")
				}))
				defer srv.Close()

				pool := keypool.New([]string{"k1", "k2"})
				var out testOut
				err := provider.DoWithKeys(context.Background(), "testprov", srv.Client(), pool, jsonGET(srv.URL, nil), &out)
				var httpErr *provider.HTTPError
				if !errors.As(err, &httpErr) {
					t.Fatalf("error = %v, want *provider.HTTPError", err)
				}
				if httpErr.Status != status || !httpErr.Retryable {
					t.Fatalf("HTTPError = %+v, want retryable %d", *httpErr, status)
				}
				info := provider.ClassifyError(err)
				if info.Code != provider.ErrorCodeTimeout || !info.Retryable {
					t.Fatalf("ClassifyError() = %+v, want retryable timeout", info)
				}
				if got := requests.Load(); got != 2 {
					t.Fatalf("server requests = %d, want 2", got)
				}
				for i := range 2 {
					if got := pool.Failures(i); got != 0 {
						t.Fatalf("Failures(%d) = %d, want 0", i, got)
					}
				}
				if got := pool.Available(); got != 2 {
					t.Fatalf("Available() = %d, want 2", got)
				}
			})
		})
	}
}

func TestDoWithKeysBreakerOpenReturns503WithoutRequest(t *testing.T) {
	t.Parallel()
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		_, _ = io.WriteString(w, `{"value":"ok"}`)
	}))
	defer srv.Close()

	breaker := health.NewCircuitBreaker()
	for range 5 {
		breaker.RecordFailure()
	}
	if breaker.State() != "open" {
		t.Fatalf("breaker.State() = %q, want open", breaker.State())
	}
	pool := keypool.New([]string{"k1", "k2"})
	var out testOut
	err := provider.DoWithKeysOpts(context.Background(), "testprov", srv.Client(), pool, provider.DoOptions{
		Breaker: breaker,
	}, jsonGET(srv.URL, nil), &out)
	var httpErr *provider.HTTPError
	if !errors.As(err, &httpErr) {
		t.Fatalf("error = %v, want *provider.HTTPError", err)
	}
	if httpErr.Status != http.StatusServiceUnavailable || !httpErr.Retryable ||
		!strings.Contains(httpErr.Body, "circuit open") {
		t.Fatalf("HTTPError = %+v, want retryable 503 circuit open", *httpErr)
	}
	if httpErr.RetryAfter <= 9*time.Second || httpErr.RetryAfter > 10*time.Second {
		t.Fatalf("HTTPError.RetryAfter = %v, want in (9s, 10s]", httpErr.RetryAfter)
	}
	if got := requests.Load(); got != 0 {
		t.Fatalf("server requests = %d, want 0", got)
	}
	if got := pool.Failures(0); got != 0 {
		t.Fatalf("Failures(0) = %d, want 0", got)
	}
	if got := pool.Available(); got != 2 {
		t.Fatalf("Available() = %d, want 2", got)
	}
}

func TestDoWithKeysBreakerRecordsOutcomes(t *testing.T) {
	t.Parallel()

	t.Run("five failures open breaker and block next call", func(t *testing.T) {
		t.Parallel()
		var requests atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requests.Add(1)
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, "boom")
		}))
		defer srv.Close()

		breaker := health.NewCircuitBreaker()
		for i := range 5 {
			pool := keypool.New([]string{fmt.Sprintf("k%d", i)})
			var out testOut
			err := provider.DoWithKeysOpts(context.Background(), "testprov", srv.Client(), pool, provider.DoOptions{
				MaxAttempts: 1,
				Breaker:     breaker,
			}, jsonGET(srv.URL, nil), &out)
			var httpErr *provider.HTTPError
			if !errors.As(err, &httpErr) || httpErr.Status != http.StatusInternalServerError {
				t.Fatalf("call %d error = %v, want HTTPError 500", i, err)
			}
		}
		if breaker.State() != "open" {
			t.Fatalf("breaker.State() = %q, want open", breaker.State())
		}
		if got := requests.Load(); got != 5 {
			t.Fatalf("server requests = %d, want 5", got)
		}
		pool := keypool.New([]string{"fresh"})
		var out testOut
		err := provider.DoWithKeysOpts(context.Background(), "testprov", srv.Client(), pool, provider.DoOptions{
			Breaker: breaker,
		}, jsonGET(srv.URL, nil), &out)
		var httpErr *provider.HTTPError
		if !errors.As(err, &httpErr) || httpErr.Status != http.StatusServiceUnavailable {
			t.Fatalf("error = %v, want HTTPError 503", err)
		}
		if got := requests.Load(); got != 5 {
			t.Fatalf("server requests after circuit open = %d, want 5", got)
		}
	})

	t.Run("success resets consecutive failures", func(t *testing.T) {
		t.Parallel()
		var status atomic.Int32
		status.Store(http.StatusInternalServerError)
		var requests atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requests.Add(1)
			code := int(status.Load())
			w.WriteHeader(code)
			if code == http.StatusOK {
				_, _ = io.WriteString(w, `{"value":"ok"}`)
				return
			}
			_, _ = io.WriteString(w, "boom")
		}))
		defer srv.Close()

		breaker := health.NewCircuitBreaker()
		call := func(t *testing.T) error {
			t.Helper()
			pool := keypool.New([]string{"k"})
			var out testOut
			return provider.DoWithKeysOpts(context.Background(), "testprov", srv.Client(), pool, provider.DoOptions{
				MaxAttempts: 1,
				Breaker:     breaker,
			}, jsonGET(srv.URL, nil), &out)
		}
		for range 4 {
			if err := call(t); err == nil {
				t.Fatal("expected error on 500")
			}
		}
		if breaker.State() != "closed" {
			t.Fatalf("state after 4 failures = %q, want closed", breaker.State())
		}
		status.Store(http.StatusOK)
		if err := call(t); err != nil {
			t.Fatalf("success call error = %v", err)
		}
		if breaker.State() != "closed" {
			t.Fatalf("state after success = %q, want closed", breaker.State())
		}
		status.Store(http.StatusInternalServerError)
		for range 4 {
			if err := call(t); err == nil {
				t.Fatal("expected error on 500")
			}
		}
		if breaker.State() != "closed" {
			t.Fatalf("state after reset + 4 failures = %q, want closed", breaker.State())
		}
		if err := call(t); err == nil {
			t.Fatal("expected error on 5th failure")
		}
		if breaker.State() != "open" {
			t.Fatalf("state after 5 consecutive failures = %q, want open", breaker.State())
		}
	})

	t.Run("neutral 503 does not open breaker", func(t *testing.T) {
		t.Parallel()
		var requests atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requests.Add(1)
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, "unavailable")
		}))
		defer srv.Close()

		breaker := health.NewCircuitBreaker()
		for range 5 {
			pool := keypool.New([]string{"k"})
			var out testOut
			err := provider.DoWithKeysOpts(context.Background(), "testprov", srv.Client(), pool, provider.DoOptions{
				MaxAttempts: 1,
				Breaker:     breaker,
			}, jsonGET(srv.URL, nil), &out)
			var httpErr *provider.HTTPError
			if !errors.As(err, &httpErr) || httpErr.Status != http.StatusServiceUnavailable {
				t.Fatalf("error = %v, want HTTPError 503", err)
			}
		}
		if breaker.State() != "closed" {
			t.Fatalf("breaker.State() = %q, want closed after neutral 503s", breaker.State())
		}
		if got := requests.Load(); got != 5 {
			t.Fatalf("server requests = %d, want 5", got)
		}
	})

	t.Run("rate limits and account errors do not open breaker", func(t *testing.T) {
		t.Parallel()
		for _, status := range []int{
			http.StatusTooManyRequests,
			http.StatusPaymentRequired,
			http.StatusForbidden,
		} {
			t.Run(http.StatusText(status), func(t *testing.T) {
				t.Parallel()
				var requests atomic.Int32
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					requests.Add(1)
					w.WriteHeader(status)
					_, _ = io.WriteString(w, "account or rate-limit status")
				}))
				defer srv.Close()

				breaker := health.NewCircuitBreaker()
				for range 5 {
					pool := keypool.New([]string{"k"})
					var out testOut
					err := provider.DoWithKeysOpts(context.Background(), "testprov", srv.Client(), pool, provider.DoOptions{
						MaxAttempts: 1,
						Breaker:     breaker,
					}, jsonGET(srv.URL, nil), &out)
					if err == nil {
						t.Fatalf("DoWithKeysOpts() error = nil for status %d, want error", status)
					}
				}
				if breaker.State() != "closed" {
					t.Fatalf("breaker.State() = %q, want closed after neutral %ds", breaker.State(), status)
				}
				if got := requests.Load(); got != 5 {
					t.Fatalf("server requests = %d, want 5", got)
				}
			})
		}
	})
}

func TestDoWithKeysHalfOpenProbeReleasedWhenAllKeysCooling(t *testing.T) {
	t.Parallel()
	breaker := health.NewCircuitBreaker()
	breaker.Restore(health.BreakerSnapshot{
		State:               "open",
		ConsecutiveFailures: 5,
		OpenedAt:            time.Now().Add(-11 * time.Second),
	})
	pool := keypool.New([]string{"k1"})
	pool.Exhaust(0, time.Minute)
	if got := pool.Available(); got != 0 {
		t.Fatalf("Available() = %d, want 0 with exhausted key", got)
	}
	var requests atomic.Int32
	client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		requests.Add(1)
		return nil, errors.New("unexpected transport call")
	})}
	buildCalls := 0
	var out testOut
	do := func() error {
		return provider.DoWithKeysOpts(context.Background(), "testprov", client, pool, provider.DoOptions{
			MaxAttempts: 1,
			Breaker:     breaker,
		}, func(ctx context.Context, key string) (*http.Request, error) {
			buildCalls++
			return http.NewRequestWithContext(ctx, http.MethodGet, "http://127.0.0.1:1/unused", nil)
		}, &out)
	}
	for attempt := range 2 {
		err := do()
		var httpErr *provider.HTTPError
		if !errors.As(err, &httpErr) {
			t.Fatalf("attempt %d error = %v, want *provider.HTTPError", attempt, err)
		}
		if httpErr.Status != http.StatusTooManyRequests || !httpErr.Retryable ||
			!strings.Contains(httpErr.Body, "all API keys are cooling down") {
			t.Fatalf("attempt %d HTTPError = %+v, want retryable 429 all API keys cooling", attempt, *httpErr)
		}
		if httpErr.RetryAfter <= 0 {
			t.Fatalf("attempt %d HTTPError.RetryAfter = %v, want positive", attempt, httpErr.RetryAfter)
		}
	}
	if got := requests.Load(); got != 0 {
		t.Fatalf("server requests = %d, want 0", got)
	}
	if buildCalls != 0 {
		t.Fatalf("newRequest calls = %d, want 0", buildCalls)
	}
}

func TestDoWithKeysHalfOpenProbeReleasedOnRequestBuildError(t *testing.T) {
	t.Parallel()
	breaker := health.NewCircuitBreaker()
	breaker.Restore(health.BreakerSnapshot{
		State:               "open",
		ConsecutiveFailures: 5,
		OpenedAt:            time.Now().Add(-11 * time.Second),
	})
	pool := keypool.New([]string{"k1"})
	var requests atomic.Int32
	client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		requests.Add(1)
		return nil, errors.New("unexpected transport call")
	})}
	buildErr := errors.New("build boom")
	buildCalls := 0
	var out testOut
	err := provider.DoWithKeysOpts(context.Background(), "testprov", client, pool, provider.DoOptions{
		MaxAttempts: 1,
		Breaker:     breaker,
	}, func(context.Context, string) (*http.Request, error) {
		buildCalls++
		return nil, buildErr
	}, &out)
	if err == nil || !errors.Is(err, buildErr) || !strings.Contains(err.Error(), "build request") {
		t.Fatalf("error = %v, want wrapped build error", err)
	}
	if buildCalls != 1 {
		t.Fatalf("newRequest calls = %d, want 1", buildCalls)
	}
	if got := requests.Load(); got != 0 {
		t.Fatalf("server requests = %d, want 0", got)
	}
	if ok, retryAfter := breaker.Allow(); !ok || retryAfter != 0 {
		t.Fatalf("breaker.Allow() after build error = (%v, %v), want (true, 0) probe available", ok, retryAfter)
	}
}

func TestDoWithKeysAuthFailureClassifier(t *testing.T) {
	t.Parallel()

	classifier := func(status int, body []byte) bool {
		return status == http.StatusUnprocessableEntity &&
			strings.Contains(strings.ToLower(string(body)), "subscription_token_invalid")
	}

	t.Run("matching auth failure marks key failed and rotates", func(t *testing.T) {
		t.Parallel()
		var (
			mu       sync.Mutex
			gotKeys  []string
			attempts int
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			gotKeys = append(gotKeys, r.Header.Get("X-Test-Key"))
			attempts++
			n := attempts
			mu.Unlock()
			if n == 1 {
				w.WriteHeader(http.StatusUnprocessableEntity)
				_, _ = io.WriteString(w, `{"error":{"code":"SUBSCRIPTION_TOKEN_INVALID"}}`)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"value":"ok"}`)
		}))
		defer srv.Close()

		rec := &keyRecorder{}
		pool := keypool.New([]string{"key-1", "key-2"})
		var out testOut
		err := provider.DoWithKeysOpts(context.Background(), "testprov", srv.Client(), pool, provider.DoOptions{
			AuthFailure: classifier,
		}, jsonGET(srv.URL, rec), &out)
		if err != nil {
			t.Fatalf("DoWithKeysOpts() error = %v, want nil", err)
		}
		if out.Value != "ok" {
			t.Fatalf("out.Value = %q, want ok", out.Value)
		}
		mu.Lock()
		srvKeys := append([]string(nil), gotKeys...)
		mu.Unlock()
		wantKeys := []string{"key-1", "key-2"}
		if !equalStrings(rec.snapshot(), wantKeys) || !equalStrings(srvKeys, wantKeys) {
			t.Fatalf("keys builder=%v server=%v, want %v", rec.snapshot(), srvKeys, wantKeys)
		}
		if got := pool.Failures(0); got != 1 {
			t.Fatalf("Failures(0) = %d, want 1 after matching auth failure", got)
		}
		if got := pool.Failures(1); got != 0 {
			t.Fatalf("Failures(1) = %d, want 0 after success", got)
		}
		if got := pool.Available(); got != 1 {
			t.Fatalf("Available() = %d, want 1", got)
		}
		if _, key, ok := pool.Acquire(); !ok || key != "key-2" {
			t.Fatalf("Acquire after auth failure = (%q, %v), want (key-2, true)", key, ok)
		}
	})

	t.Run("non-matching body stays non-retryable without key penalty", func(t *testing.T) {
		t.Parallel()
		var requests atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requests.Add(1)
			w.WriteHeader(http.StatusUnprocessableEntity)
			_, _ = io.WriteString(w, `{"error":"query is invalid"}`)
		}))
		defer srv.Close()

		rec := &keyRecorder{}
		pool := keypool.New([]string{"key-1", "key-2"})
		var out testOut
		err := provider.DoWithKeysOpts(context.Background(), "testprov", srv.Client(), pool, provider.DoOptions{
			AuthFailure: classifier,
		}, jsonGET(srv.URL, rec), &out)
		var httpErr *provider.HTTPError
		if !errors.As(err, &httpErr) {
			t.Fatalf("error = %v, want *provider.HTTPError", err)
		}
		if httpErr.Status != http.StatusUnprocessableEntity || httpErr.Retryable {
			t.Fatalf("HTTPError = %+v, want non-retryable 422", *httpErr)
		}
		if got := requests.Load(); got != 1 {
			t.Fatalf("server requests = %d, want 1", got)
		}
		if got := rec.snapshot(); !equalStrings(got, []string{"key-1"}) {
			t.Fatalf("request builder keys = %v, want [key-1]", got)
		}
		if got := pool.Failures(0); got != 0 {
			t.Fatalf("Failures(0) = %d, want 0 for non-matching body", got)
		}
		if got := pool.Available(); got != 2 {
			t.Fatalf("Available() = %d, want 2 for non-matching body", got)
		}
	})
}

func TestDoWithKeysForbiddenTerminalDoesNotRetryOrFailKey(t *testing.T) {
	t.Parallel()
	var (
		mu       sync.Mutex
		gotKeys  []string
		requests int
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		gotKeys = append(gotKeys, r.Header.Get("X-Test-Key"))
		requests++
		mu.Unlock()
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, "forbidden")
	}))
	defer srv.Close()

	rec := &keyRecorder{}
	pool := keypool.New([]string{"k1", "k2"})
	var out testOut
	err := provider.DoWithKeysOpts(context.Background(), "testprov", srv.Client(), pool, provider.DoOptions{
		ForbiddenTerminal: true,
	}, jsonGET(srv.URL, rec), &out)
	var httpErr *provider.HTTPError
	if !errors.As(err, &httpErr) {
		t.Fatalf("error = %v, want *provider.HTTPError", err)
	}
	if httpErr.Provider != "testprov" || httpErr.Status != http.StatusForbidden || httpErr.Retryable {
		t.Fatalf("HTTPError = %+v, want non-retryable 403", *httpErr)
	}
	if httpErr.Body != "forbidden" {
		t.Fatalf("HTTPError.Body = %q, want forbidden", httpErr.Body)
	}
	mu.Lock()
	got := requests
	srvKeys := append([]string(nil), gotKeys...)
	mu.Unlock()
	if got != 1 {
		t.Fatalf("server requests = %d, want 1 (403 terminal must not rotate)", got)
	}
	if !equalStrings(rec.snapshot(), []string{"k1"}) || !equalStrings(srvKeys, []string{"k1"}) {
		t.Fatalf("keys builder=%v server=%v, want [k1]", rec.snapshot(), srvKeys)
	}
	if got := pool.Failures(0); got != 0 {
		t.Fatalf("Failures(0) = %d, want 0 for terminal 403", got)
	}
	if got := pool.Failures(1); got != 0 {
		t.Fatalf("Failures(1) = %d, want 0 for terminal 403", got)
	}
	if got := pool.Available(); got != 2 {
		t.Fatalf("Available() = %d, want 2 for terminal 403", got)
	}
}

func TestDoWithKeysDefaultCooldownUsedWhenNoRetryAfter(t *testing.T) {
	t.Parallel()

	t.Run("retries after default cooldown within budget", func(t *testing.T) {
		t.Parallel()
		var (
			mu       sync.Mutex
			requests int
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			requests++
			n := requests
			mu.Unlock()
			if n == 1 {
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = io.WriteString(w, "slow down")
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"value":"ok"}`)
		}))
		defer srv.Close()

		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		pool := keypool.New([]string{"k1"})
		var out testOut
		start := time.Now()
		err := provider.DoWithKeysOpts(ctx, "testprov", srv.Client(), pool, provider.DoOptions{
			DefaultCooldown: time.Second,
		}, jsonGET(srv.URL, nil), &out)
		elapsed := time.Since(start)
		if err != nil {
			t.Fatalf("DoWithKeysOpts() error = %v, want nil", err)
		}
		if out.Value != "ok" {
			t.Fatalf("out.Value = %q, want ok", out.Value)
		}
		mu.Lock()
		gotRequests := requests
		mu.Unlock()
		if gotRequests != 2 {
			t.Fatalf("server requests = %d, want 2", gotRequests)
		}
		if elapsed < 800*time.Millisecond {
			t.Fatalf("elapsed = %v, want >= 800ms waiting for default cooldown", elapsed)
		}
		if got := pool.Failures(0); got != 0 {
			t.Fatalf("Failures(0) = %d, want 0 for rate-limited key", got)
		}
	})

	t.Run("reports default cooldown on exhausted error", func(t *testing.T) {
		t.Parallel()
		var requests atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requests.Add(1)
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, "slow down")
		}))
		defer srv.Close()

		pool := keypool.New([]string{"secret-key"})
		var out testOut
		err := provider.DoWithKeysOpts(context.Background(), "testprov", srv.Client(), pool, provider.DoOptions{
			DefaultCooldown: 2 * time.Second,
		}, jsonGET(srv.URL, nil), &out)
		var httpErr *provider.HTTPError
		if !errors.As(err, &httpErr) {
			t.Fatalf("error = %v, want *provider.HTTPError", err)
		}
		if httpErr.Status != http.StatusTooManyRequests || !httpErr.Retryable || httpErr.RetryAfter != 2*time.Second {
			t.Fatalf("HTTPError = %+v, want retryable 429 with RetryAfter 2s", *httpErr)
		}
		if got := requests.Load(); got != 1 {
			t.Fatalf("server requests = %d, want 1", got)
		}
		if got := pool.Failures(0); got != 0 {
			t.Fatalf("Failures(0) = %d, want 0", got)
		}
		if wait := pool.RetryAfter(); wait <= 0 || wait > 2*time.Second {
			t.Fatalf("RetryAfter() = %v, want in (0, 2s]", wait)
		}
	})
}

func TestDoWithKeysRetryAfterUnixHeader(t *testing.T) {
	t.Parallel()
	now := time.Now()
	tests := []struct {
		name    string
		header  string
		minWait time.Duration
		maxWait time.Duration
	}{
		{
			name:    "future epoch parsed as wait",
			header:  strconv.FormatInt(now.Add(30*time.Second).Unix(), 10),
			minWait: 20 * time.Second,
			maxWait: 30 * time.Second,
		},
		{
			name:    "far future capped at max cooldown",
			header:  strconv.FormatInt(now.Add(2*time.Hour).Unix(), 10),
			minWait: 10 * time.Minute,
			maxWait: 10 * time.Minute,
		},
		{
			name:    "expired epoch falls back to default cooldown",
			header:  strconv.FormatInt(now.Add(-time.Minute).Unix(), 10),
			minWait: 2 * time.Second,
			maxWait: 2 * time.Second,
		},
		{
			name:    "small delta seconds parsed as wait",
			header:  "30",
			minWait: 30 * time.Second,
			maxWait: 30 * time.Second,
		},
		{
			name:    "value above cooldown bound but below epoch falls back to default",
			header:  "700",
			minWait: 2 * time.Second,
			maxWait: 2 * time.Second,
		},
		{
			name:    "sub-epoch timestamp falls back to default cooldown",
			header:  "999999999",
			minWait: 2 * time.Second,
			maxWait: 2 * time.Second,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var requests atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				w.Header().Set("X-RateLimit-Reset", tc.header)
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = io.WriteString(w, "slow down")
			}))
			defer srv.Close()

			pool := keypool.New([]string{"secret-key"})
			var out testOut
			err := provider.DoWithKeysOpts(context.Background(), "testprov", srv.Client(), pool, provider.DoOptions{
				RetryAfterUnixHeader: "X-RateLimit-Reset",
				DefaultCooldown:      2 * time.Second,
			}, jsonGET(srv.URL, nil), &out)
			var httpErr *provider.HTTPError
			if !errors.As(err, &httpErr) {
				t.Fatalf("error = %v, want *provider.HTTPError", err)
			}
			if httpErr.Status != http.StatusTooManyRequests || !httpErr.Retryable {
				t.Fatalf("HTTPError = %+v, want retryable 429", *httpErr)
			}
			if httpErr.RetryAfter < tc.minWait || httpErr.RetryAfter > tc.maxWait {
				t.Fatalf("HTTPError.RetryAfter = %v, want in [%v, %v]", httpErr.RetryAfter, tc.minWait, tc.maxWait)
			}
			if got := requests.Load(); got != 1 {
				t.Fatalf("server requests = %d, want 1", got)
			}
			if got := pool.Failures(0); got != 0 {
				t.Fatalf("Failures(0) = %d, want 0 after 429", got)
			}
			if wait := pool.RetryAfter(); wait <= 0 || wait > tc.maxWait {
				t.Fatalf("RetryAfter() = %v, want in (0, %v]", wait, tc.maxWait)
			}
		})
	}
}

func TestDoWithKeysRateLimitTerminal(t *testing.T) {
	t.Parallel()
	terminal := func(status int, body []byte) bool {
		return status == http.StatusTooManyRequests && strings.Contains(string(body), "quota_limited")
	}
	tests := []struct {
		name     string
		body     string
		terminal bool
	}{
		{name: "matching body is terminal without penalty", body: "quota_limited", terminal: true},
		{name: "non-matching body remains retryable", body: "slow down", terminal: false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var requests atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer srv.Close()

			pool := keypool.New([]string{"k1", "k2"})
			var out testOut
			err := provider.DoWithKeysOpts(context.Background(), "testprov", srv.Client(), pool, provider.DoOptions{
				RateLimitTerminal: terminal,
				DefaultCooldown:   time.Second,
			}, jsonGET(srv.URL, nil), &out)
			var httpErr *provider.HTTPError
			if !errors.As(err, &httpErr) {
				t.Fatalf("error = %v, want *provider.HTTPError", err)
			}
			if httpErr.Status != http.StatusTooManyRequests || httpErr.Retryable != !tc.terminal {
				t.Fatalf("HTTPError = %+v, want 429 retryable=%v", *httpErr, !tc.terminal)
			}
			wantRequests := int32(1)
			if !tc.terminal {
				wantRequests = 2
			}
			if got := requests.Load(); got != wantRequests {
				t.Fatalf("server requests = %d, want %d", got, wantRequests)
			}
			for i := range 2 {
				if got := pool.Failures(i); got != 0 {
					t.Fatalf("Failures(%d) = %d, want 0 after 429", i, got)
				}
			}
			if tc.terminal {
				if httpErr.RetryAfter != 0 {
					t.Fatalf("HTTPError.RetryAfter = %v, want 0 for terminal 429", httpErr.RetryAfter)
				}
				if got := pool.Available(); got != 2 {
					t.Fatalf("Available() = %d, want 2 (terminal 429 must not cool keys)", got)
				}
			} else if got := pool.Available(); got != 0 {
				t.Fatalf("Available() = %d, want 0 (retryable 429 must cool keys)", got)
			}
		})
	}
}

func TestDoWithKeysRetryAfterHeader(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		header string
		want   time.Duration
	}{
		{name: "first comma value wins", header: "2, 5", want: 2 * time.Second},
		{name: "first comma value not last", header: "5, 2", want: 5 * time.Second},
		{name: "caps at max cooldown", header: "99999", want: 10 * time.Minute},
		{name: "invalid falls back to default", header: "nonsense", want: 60 * time.Second},
		{name: "zero first value falls back to default", header: "0, 5", want: 60 * time.Second},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var requests atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				w.Header().Set("X-RateLimit-Reset", tc.header)
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = io.WriteString(w, "slow down")
			}))
			defer srv.Close()

			pool := keypool.New([]string{"secret-key"})
			var out testOut
			err := provider.DoWithKeysOpts(context.Background(), "testprov", srv.Client(), pool, provider.DoOptions{
				RetryAfterHeader: "X-RateLimit-Reset",
			}, jsonGET(srv.URL, nil), &out)
			var httpErr *provider.HTTPError
			if !errors.As(err, &httpErr) {
				t.Fatalf("error = %v, want *provider.HTTPError", err)
			}
			if httpErr.Status != http.StatusTooManyRequests || !httpErr.Retryable {
				t.Fatalf("HTTPError = %+v, want retryable 429", *httpErr)
			}
			if httpErr.RetryAfter != tc.want {
				t.Fatalf("HTTPError.RetryAfter = %v, want %v", httpErr.RetryAfter, tc.want)
			}
			if got := requests.Load(); got != 1 {
				t.Fatalf("server requests = %d, want 1", got)
			}
			if got := pool.Failures(0); got != 0 {
				t.Fatalf("Failures(0) = %d, want 0 after 429", got)
			}
			wait := pool.RetryAfter()
			if wait <= 0 || wait > tc.want {
				t.Fatalf("RetryAfter() = %v, want in (0, %v]", wait, tc.want)
			}
		})
	}
}

func TestClassifyErrorTable(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name           string
		err            error
		wantCode       provider.ErrorCode
		wantRetryable  bool
		wantRetryAfter int
		wantStatus     int
		wantMessage    string
		wantHint       bool
	}{
		{
			name:          "400 validation",
			err:           &provider.HTTPError{Provider: "tavily", Status: 400, Retryable: true},
			wantCode:      provider.ErrorCodeInvalidRequest,
			wantRetryable: false,
			wantStatus:    400,
			wantMessage:   "HTTP 400 request validation failed",
			wantHint:      true,
		},
		{
			name:          "401 authentication",
			err:           &provider.HTTPError{Provider: "tavily", Status: 401, Retryable: true},
			wantCode:      provider.ErrorCodeAuthenticationFailed,
			wantRetryable: false,
			wantStatus:    401,
			wantMessage:   "HTTP 401 authentication failed (invalid or revoked API key)",
			wantHint:      true,
		},
		{
			name:          "402 credits exhausted",
			err:           &provider.HTTPError{Provider: "tavily", Status: 402, Retryable: true},
			wantCode:      provider.ErrorCodeQuotaExceeded,
			wantRetryable: false,
			wantStatus:    402,
			wantMessage:   "HTTP 402 credits exhausted",
			wantHint:      true,
		},
		{
			name:          "403 permission denied",
			err:           &provider.HTTPError{Provider: "tavily", Status: 403, Retryable: true},
			wantCode:      provider.ErrorCodePermissionDenied,
			wantRetryable: false,
			wantStatus:    403,
			wantMessage:   "HTTP 403 permission denied",
			wantHint:      true,
		},
		{
			name:          "408 timeout",
			err:           &provider.HTTPError{Provider: "tavily", Status: 408, Retryable: true},
			wantCode:      provider.ErrorCodeTimeout,
			wantRetryable: true,
			wantStatus:    408,
			wantMessage:   "HTTP 408 request timed out",
			wantHint:      true,
		},
		{
			name:          "504 timeout",
			err:           &provider.HTTPError{Provider: "tavily", Status: 504, Retryable: true},
			wantCode:      provider.ErrorCodeTimeout,
			wantRetryable: true,
			wantStatus:    504,
			wantMessage:   "HTTP 504 request timed out",
			wantHint:      true,
		},
		{
			name:          "504 timeout stop-on-timeout non-retryable",
			err:           &provider.HTTPError{Provider: "tavily", Status: 504, Retryable: false},
			wantCode:      provider.ErrorCodeTimeout,
			wantRetryable: false,
			wantStatus:    504,
			wantMessage:   "HTTP 504 request timed out",
			wantHint:      true,
		},
		{
			name:          "422 validation",
			err:           &provider.HTTPError{Provider: "tavily", Status: 422, Retryable: true},
			wantCode:      provider.ErrorCodeInvalidRequest,
			wantRetryable: false,
			wantStatus:    422,
			wantMessage:   "HTTP 422 request validation failed",
			wantHint:      true,
		},
		{
			name: "429 rate limit with retry-after",
			err: &provider.HTTPError{
				Provider:   "tavily",
				Status:     429,
				Retryable:  true,
				RetryAfter: 30 * time.Second,
			},
			wantCode:       provider.ErrorCodeRateLimited,
			wantRetryable:  true,
			wantRetryAfter: 30,
			wantStatus:     429,
			wantMessage:    "HTTP 429 rate limit exceeded",
			wantHint:       true,
		},
		{
			name: "429 keys cooling down",
			err: &provider.HTTPError{
				Provider:   "tavily",
				Status:     429,
				Body:       "all API keys are cooling down",
				Retryable:  true,
				RetryAfter: 15 * time.Second,
			},
			wantCode:       provider.ErrorCodeRateLimited,
			wantRetryable:  true,
			wantRetryAfter: 15,
			wantStatus:     429,
			wantMessage:    "HTTP 429 rate limited: all configured API keys are cooling down",
			wantHint:       true,
		},
		{
			name: "429 terminal quota body",
			err: &provider.HTTPError{
				Provider:   "tavily",
				Status:     429,
				Body:       "quota_limited",
				Retryable:  true,
				RetryAfter: 30 * time.Second,
			},
			wantCode:       provider.ErrorCodeQuotaExceeded,
			wantRetryable:  false,
			wantRetryAfter: 30,
			wantStatus:     429,
			wantMessage:    "HTTP 429 quota or plan limit exceeded",
			wantHint:       true,
		},
		{
			name:          "429 terminal spend cap",
			err:           &provider.HTTPError{Provider: "tavily", Status: 429, Body: "spend_cap_exceeded", Retryable: true},
			wantCode:      provider.ErrorCodeQuotaExceeded,
			wantRetryable: false,
			wantStatus:    429,
			wantMessage:   "HTTP 429 quota or plan limit exceeded",
			wantHint:      true,
		},
		{
			name:          "429 request rate limit body stays retryable",
			err:           &provider.HTTPError{Provider: "tavily", Status: 429, Body: "request_rate_limit_exceeded", Retryable: true},
			wantCode:      provider.ErrorCodeRateLimited,
			wantRetryable: true,
			wantStatus:    429,
			wantMessage:   "HTTP 429 rate limit exceeded",
			wantHint:      true,
		},
		{
			name:          "429 terminal index daily limit",
			err:           &provider.HTTPError{Provider: "tavily", Status: 429, Body: "index_daily_limit", Retryable: true},
			wantCode:      provider.ErrorCodeQuotaExceeded,
			wantRetryable: false,
			wantStatus:    429,
			wantMessage:   "HTTP 429 quota or plan limit exceeded",
			wantHint:      true,
		},
		{
			name:          "429 terminal daily research index limit",
			err:           &provider.HTTPError{Provider: "tavily", Status: 429, Body: "daily research index limit", Retryable: true},
			wantCode:      provider.ErrorCodeQuotaExceeded,
			wantRetryable: false,
			wantStatus:    429,
			wantMessage:   "HTTP 429 quota or plan limit exceeded",
			wantHint:      true,
		},
		{
			name:          "432 plan limit",
			err:           &provider.HTTPError{Provider: "tavily", Status: 432, Retryable: true},
			wantCode:      provider.ErrorCodeQuotaExceeded,
			wantRetryable: false,
			wantStatus:    432,
			wantMessage:   "HTTP 432 plan or usage limit exceeded",
			wantHint:      true,
		},
		{
			name:          "433 usage limit",
			err:           &provider.HTTPError{Provider: "tavily", Status: 433, Retryable: true},
			wantCode:      provider.ErrorCodeQuotaExceeded,
			wantRetryable: false,
			wantStatus:    433,
			wantMessage:   "HTTP 433 plan or usage limit exceeded",
			wantHint:      true,
		},
		{
			name: "434 live-content capacity",
			err: &provider.HTTPError{
				Provider:   "tavily",
				Status:     434,
				Retryable:  true,
				RetryAfter: 5 * time.Second,
			},
			wantCode:       provider.ErrorCodeRateLimited,
			wantRetryable:  true,
			wantRetryAfter: 5,
			wantStatus:     434,
			wantMessage:    "HTTP 434 live-content capacity temporarily unavailable",
			wantHint:       true,
		},
		{
			name:          "404 not found",
			err:           &provider.HTTPError{Provider: "tavily", Status: 404, Retryable: true},
			wantCode:      provider.ErrorCodeNotFound,
			wantRetryable: false,
			wantStatus:    404,
			wantMessage:   "HTTP 404 provider endpoint or resource not found",
			wantHint:      true,
		},
		{
			name:          "500 upstream unavailable",
			err:           &provider.HTTPError{Provider: "tavily", Status: 500, Retryable: true},
			wantCode:      provider.ErrorCodeUpstreamUnavailable,
			wantRetryable: true,
			wantStatus:    500,
			wantMessage:   "HTTP 500 provider temporarily unavailable",
			wantHint:      true,
		},
		{
			name: "503 circuit open",
			err: &provider.HTTPError{
				Provider:   "tavily",
				Status:     503,
				Body:       "circuit open; retry after 10s",
				Retryable:  true,
				RetryAfter: 10 * time.Second,
			},
			wantCode:       provider.ErrorCodeCircuitOpen,
			wantRetryable:  true,
			wantRetryAfter: 10,
			wantStatus:     503,
			wantMessage:    "HTTP 503 circuit open after repeated provider failures",
			wantHint:       true,
		},
		{
			name:          "status 0 no usable content",
			err:           &provider.HTTPError{Provider: "exa", Status: 0, Body: "empty content", Retryable: true},
			wantCode:      provider.ErrorCodeNoContent,
			wantRetryable: false,
			wantStatus:    0,
			wantMessage:   "no usable content returned",
			wantHint:      true,
		},
		{
			name:          "status 0 unsupported content",
			err:           &provider.HTTPError{Provider: "native", Status: 0, Body: "unsupported content type"},
			wantCode:      provider.ErrorCodeNoContent,
			wantRetryable: false,
			wantStatus:    0,
			wantMessage:   "no usable content returned",
			wantHint:      true,
		},
		{
			name:          "500 explicit non-retryable target error",
			err:           &provider.HTTPError{Provider: "native", Status: 500, Body: "target failed", Retryable: false},
			wantCode:      provider.ErrorCodeUpstreamUnavailable,
			wantRetryable: false,
			wantStatus:    500,
			wantMessage:   "HTTP 500 provider temporarily unavailable",
			wantHint:      true,
		},
		{
			name:          "429 explicit non-retryable target error",
			err:           &provider.HTTPError{Provider: "native", Status: 429, Body: "target throttled", Retryable: false},
			wantCode:      provider.ErrorCodeRateLimited,
			wantRetryable: false,
			wantStatus:    429,
			wantMessage:   "HTTP 429 rate limit exceeded",
			wantHint:      true,
		},
		{
			name:          "context deadline",
			err:           context.DeadlineExceeded,
			wantCode:      provider.ErrorCodeTimeout,
			wantRetryable: true,
			wantStatus:    0,
			wantMessage:   "request timed out",
			wantHint:      true,
		},
		{
			name:          "context canceled",
			err:           context.Canceled,
			wantCode:      provider.ErrorCodeCanceled,
			wantRetryable: false,
			wantStatus:    0,
			wantMessage:   "request canceled",
			wantHint:      true,
		},
		{
			name:          "blocked private address",
			err:           fmt.Errorf("native: blocked private address: %w", provider.ErrBlockedAddress),
			wantCode:      provider.ErrorCodeInvalidRequest,
			wantRetryable: false,
			wantStatus:    0,
			wantMessage:   "blocked private or non-public target address",
			wantHint:      true,
		},
		{
			name:          "domain not allowed",
			err:           fmt.Errorf("native: domain not allowed: %w", provider.ErrDomainNotAllowed),
			wantCode:      provider.ErrorCodeInvalidRequest,
			wantRetryable: false,
			wantStatus:    0,
			wantMessage:   "target domain not allowed by provider domain policy",
			wantHint:      true,
		},
		{
			name:          "unknown raw error",
			err:           errors.New("mystery\nupstream\tglitch"),
			wantCode:      provider.ErrorCodeUnknown,
			wantRetryable: false,
			wantStatus:    0,
			wantMessage:   "mystery upstream glitch",
			wantHint:      false,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			info := provider.ClassifyError(tc.err)
			if info.Code != tc.wantCode || info.Retryable != tc.wantRetryable ||
				info.RetryAfterSeconds != tc.wantRetryAfter || info.StatusCode != tc.wantStatus ||
				info.Message != tc.wantMessage {
				t.Fatalf("ClassifyError() = %+v, want code=%s retryable=%v retryAfter=%d status=%d message=%q",
					info, tc.wantCode, tc.wantRetryable, tc.wantRetryAfter, tc.wantStatus, tc.wantMessage)
			}
			if (info.Hint != "") != tc.wantHint {
				t.Fatalf("Hint = %q, want non-empty=%v", info.Hint, tc.wantHint)
			}
			text := info.ErrorText()
			if !strings.Contains(text, tc.wantMessage) {
				t.Fatalf("ErrorText() = %q, want message %q", text, tc.wantMessage)
			}
			if tc.wantHint && !strings.Contains(text, info.Hint) {
				t.Fatalf("ErrorText() = %q, want hint %q", text, info.Hint)
			}
		})
	}
}

func TestClassifyErrorNeverLeaksAPIKeys(t *testing.T) {
	t.Parallel()
	const secret = "sk-live-classify-secret"
	tests := []struct {
		name   string
		status int
	}{
		{name: "400 bad request", status: http.StatusBadRequest},
		{name: "401 unauthorized", status: http.StatusUnauthorized},
		{name: "429 rate limited", status: http.StatusTooManyRequests},
		{name: "500 server error", status: http.StatusInternalServerError},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, "upstream rejected key "+secret)
			}))
			defer srv.Close()

			pool := keypool.New([]string{secret})
			var out testOut
			err := provider.DoWithKeys(context.Background(), "testprov", srv.Client(), pool, jsonGET(srv.URL, nil), &out)
			if err == nil {
				t.Fatal("DoWithKeys() error = nil, want error")
			}
			info := provider.ClassifyError(err)
			text := info.ErrorText()
			if strings.Contains(text, secret) || strings.Contains(text, "classify-secret") {
				t.Fatalf("friendly error leaked API key: %q", text)
			}
			if !strings.Contains(text, "[redacted]") {
				t.Fatalf("friendly error = %q, want redacted marker", text)
			}
			if info.Message == "" || info.Hint == "" {
				t.Fatalf("ErrorInfo = %+v, want friendly message and hint", info)
			}
		})
	}
}

func TestDoWithKeysRateLimitContinuesWithReadyKeys(t *testing.T) {
	t.Parallel()
	var (
		mu       sync.Mutex
		requests int
		srvKeys  []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests++
		n := requests
		srvKeys = append(srvKeys, r.Header.Get("X-Test-Key"))
		mu.Unlock()
		if n <= 3 {
			w.Header().Set("Retry-After", "5")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, "slow down")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"value":"ok"}`)
	}))
	defer srv.Close()

	pool := keypool.New([]string{"k1", "k2", "k3", "k4", "k5"})
	var out testOut
	start := time.Now()
	err := provider.DoWithKeys(context.Background(), "ready-keys-test", srv.Client(), pool, jsonGET(srv.URL, nil), &out)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("DoWithKeys() error = %v, want nil", err)
	}
	if out.Value != "ok" {
		t.Fatalf("out.Value = %q, want ok", out.Value)
	}
	if elapsed >= 2*time.Second {
		t.Fatalf("elapsed = %v, want immediate retry using ready keys without waiting for 5s cooldown", elapsed)
	}
	mu.Lock()
	gotRequests := requests
	gotKeys := append([]string(nil), srvKeys...)
	mu.Unlock()
	if gotRequests != 4 {
		t.Fatalf("server requests = %d, want 4 (3 rate-limited keys then key 4)", gotRequests)
	}
	if !equalStrings(gotKeys, []string{"k1", "k2", "k3", "k4"}) {
		t.Fatalf("server keys = %v, want [k1 k2 k3 k4]", gotKeys)
	}
	for i := range 3 {
		if got := pool.Failures(i); got != 0 {
			t.Fatalf("Failures(%d) = %d, want 0 for rate-limited key", i, got)
		}
	}
	if got := pool.Available(); got != 2 {
		t.Fatalf("Available() = %d, want 2 (keys 4 and 5 ready)", got)
	}
}

func TestDoWithKeys504BackoffWhenNotStopping(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		opts    provider.DoOptions
		wantMin time.Duration
		wantMax time.Duration
	}{
		{
			name:    "backoff applied",
			opts:    provider.DoOptions{BackoffBase: 80 * time.Millisecond},
			wantMin: 50 * time.Millisecond,
			wantMax: 2 * time.Second,
		},
		{
			name:    "backoff disabled",
			opts:    provider.DoOptions{BackoffBase: 500 * time.Millisecond, DisableBackoff: true},
			wantMax: 300 * time.Millisecond,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var requests atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				w.WriteHeader(http.StatusGatewayTimeout)
				_, _ = io.WriteString(w, "timed out")
			}))
			defer srv.Close()

			pool := keypool.New([]string{"k1", "k2"})
			var out testOut
			start := time.Now()
			err := provider.DoWithKeysOpts(context.Background(), "backoff-504-test", srv.Client(), pool, tc.opts, jsonGET(srv.URL, nil), &out)
			elapsed := time.Since(start)
			var httpErr *provider.HTTPError
			if !errors.As(err, &httpErr) || httpErr.Status != http.StatusGatewayTimeout || !httpErr.Retryable {
				t.Fatalf("error = %v, want retryable HTTPError 504", err)
			}
			if got := requests.Load(); got != 2 {
				t.Fatalf("server requests = %d, want 2", got)
			}
			if elapsed < tc.wantMin {
				t.Fatalf("elapsed = %v, want >= %v", elapsed, tc.wantMin)
			}
			if elapsed >= tc.wantMax {
				t.Fatalf("elapsed = %v, want < %v", elapsed, tc.wantMax)
			}
		})
	}
}

func TestDoWithKeysRetryAfterOverflow(t *testing.T) {
	t.Parallel()
	for _, value := range []string{"999999999999", "999999999999999999", "99999999999999999999999"} {
		t.Run(value, func(t *testing.T) {
			t.Parallel()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Retry-After", value)
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = io.WriteString(w, "slow down")
			}))
			defer srv.Close()

			pool := keypool.New([]string{"k1"})
			var out testOut
			err := provider.DoWithKeys(context.Background(), "overflow-429-test", srv.Client(), pool, jsonGET(srv.URL, nil), &out)
			var httpErr *provider.HTTPError
			if !errors.As(err, &httpErr) {
				t.Fatalf("error = %v, want *provider.HTTPError", err)
			}
			if httpErr.RetryAfter != 10*time.Minute {
				t.Fatalf("RetryAfter = %v, want clamp to 10m", httpErr.RetryAfter)
			}
		})
	}
}

func TestErrorDetailsTruncateMultibyteRuneSafe(t *testing.T) {
	t.Parallel()

	t.Run("body snippet", func(t *testing.T) {
		t.Parallel()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, strings.Repeat("é", 300))
		}))
		defer srv.Close()

		pool := keypool.New([]string{"k1"})
		var out testOut
		err := provider.DoWithKeys(context.Background(), "snippet-test", srv.Client(), pool, jsonGET(srv.URL, nil), &out)
		var httpErr *provider.HTTPError
		if !errors.As(err, &httpErr) {
			t.Fatalf("error = %v, want *provider.HTTPError", err)
		}
		if !utf8.ValidString(httpErr.Body) {
			t.Fatalf("Body is not valid UTF-8: %q", httpErr.Body)
		}
		if got := utf8.RuneCountInString(httpErr.Body); got != 243 {
			t.Fatalf("Body rune count = %d, want 243 (240 runes plus ...)", got)
		}
		if !strings.HasSuffix(httpErr.Body, "é...") {
			t.Fatalf("Body = %q, want rune-safe suffix", httpErr.Body)
		}
	})

	t.Run("compact detail", func(t *testing.T) {
		t.Parallel()
		info := provider.ClassifyError(errors.New("native: " + strings.Repeat("é", 300)))
		if !utf8.ValidString(info.Message) {
			t.Fatalf("Message is not valid UTF-8: %q", info.Message)
		}
		if !strings.HasSuffix(info.Message, "é...") {
			t.Fatalf("Message = %q, want rune-safe suffix", info.Message)
		}
	})

	t.Run("metadata value", func(t *testing.T) {
		t.Parallel()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":{"code":"bad"},"request_id":"`+strings.Repeat("é", 200)+`"}`)
		}))
		defer srv.Close()

		pool := keypool.New([]string{"k1"})
		var out testOut
		err := provider.DoWithKeys(context.Background(), "metadata-runes-test", srv.Client(), pool, jsonGET(srv.URL, nil), &out)
		var httpErr *provider.HTTPError
		if !errors.As(err, &httpErr) {
			t.Fatalf("error = %v, want *provider.HTTPError", err)
		}
		if !utf8.ValidString(httpErr.RequestID) {
			t.Fatalf("RequestID is not valid UTF-8: %q", httpErr.RequestID)
		}
		if got := utf8.RuneCountInString(httpErr.RequestID); got != 128 {
			t.Fatalf("RequestID rune count = %d, want 128", got)
		}
	})
}

func TestHealthStatusIsHealthyRecoversAfterSuccessfulRecord(t *testing.T) {
	t.Parallel()
	tracker := health.NewTracker()
	tracker.Record("exa", true, 100*time.Millisecond)
	tracker.RecordProviderError("exa", "quota_exceeded", http.StatusPaymentRequired, "HTTP 402 credits exhausted")

	status := provider.HealthStatus{Name: "exa", Status: provider.HealthOK}
	if details := tracker.Details("exa"); !details.QuotaExhaustedAt.IsZero() {
		quota := details.QuotaExhaustedAt
		status.QuotaExhaustedAt = &quota
	}
	if status.IsHealthy() {
		t.Fatal("IsHealthy() = true with quota exhaustion, want false")
	}

	tracker.Record("exa", true, 100*time.Millisecond)
	if details := tracker.Details("exa"); !details.QuotaExhaustedAt.IsZero() {
		t.Fatalf("QuotaExhaustedAt = %v after success, want zero", details.QuotaExhaustedAt)
	}
	status.QuotaExhaustedAt = nil
	if !status.IsHealthy() {
		t.Fatal("IsHealthy() = false after successful record, want true")
	}
}

func TestCountryCode(t *testing.T) {
	t.Parallel()
	tests := []struct {
		raw  string
		want string
	}{
		{raw: "US", want: "US"},
		{raw: "us", want: "US"},
		{raw: " de ", want: "DE"},
		{raw: "ZZ", want: "ZZ"},
		{raw: "zz", want: "ZZ"},
		{raw: "uk", want: "GB"},
		{raw: "GB", want: "GB"},
		{raw: "united states", want: "US"},
		{raw: "Germany", want: "DE"},
		{raw: "", want: ""},
		{raw: "12", want: ""},
		{raw: "u1", want: ""},
		{raw: "USA", want: ""},
		{raw: "éé", want: ""},
	}
	for _, tc := range tests {
		t.Run(tc.raw, func(t *testing.T) {
			t.Parallel()
			if got := provider.CountryCode(tc.raw); got != tc.want {
				t.Fatalf("CountryCode(%q) = %q, want %q", tc.raw, got, tc.want)
			}
		})
	}
}

type providerLogCapture struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (c *providerLogCapture) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.Write(p)
}

func (c *providerLogCapture) String() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.String()
}

func newProviderLogCapture() (*slog.Logger, *providerLogCapture) {
	capture := &providerLogCapture{}
	return slog.New(slog.NewJSONHandler(capture, &slog.HandlerOptions{Level: slog.LevelDebug})), capture
}

func providerLogRecords(t *testing.T, capture *providerLogCapture) []map[string]any {
	t.Helper()
	raw := capture.String()
	records := make([]map[string]any, 0)
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("unmarshal log line %q: %v", line, err)
		}
		records = append(records, rec)
	}
	return records
}

func requireProviderLogRecord(t *testing.T, records []map[string]any, msg string) map[string]any {
	t.Helper()
	for _, rec := range records {
		if rec["msg"] == msg {
			return rec
		}
	}
	t.Fatalf("log record %q not found in %v", msg, records)
	return nil
}

func providerLogString(t *testing.T, rec map[string]any, key string) string {
	t.Helper()
	value, ok := rec[key]
	if !ok {
		t.Fatalf("log field %q missing from %v", key, rec)
	}
	text, ok := value.(string)
	if !ok {
		t.Fatalf("log field %q = %#v, want string", key, value)
	}
	return text
}

func providerLogNumber(t *testing.T, rec map[string]any, key string) float64 {
	t.Helper()
	value, ok := rec[key]
	if !ok {
		t.Fatalf("log field %q missing from %v", key, rec)
	}
	number, ok := value.(float64)
	if !ok {
		t.Fatalf("log field %q = %#v, want number", key, value)
	}
	return number
}

func TestProviderLogging(t *testing.T) {
	t.Parallel()

	t.Run("rate_limit_and_team_cooldown_warn", func(t *testing.T) {
		t.Parallel()
		const name = "logger-team-cooldown"
		provider.ResetTeamCooldown(name)
		defer provider.ResetTeamCooldown(name)

		var requests atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requests.Add(1)
			w.Header().Set("Retry-After", "30")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, "slow down")
		}))
		defer srv.Close()

		const (
			key1 = "secret-provider-key-1"
			key2 = "secret-provider-key-2"
		)
		pool := keypool.New([]string{key1, key2})
		logger, logs := newProviderLogCapture()
		var out testOut
		ctx := reqid.With(context.Background(), "provider-req-1")
		err := provider.DoWithKeysOpts(ctx, name, srv.Client(), pool, provider.DoOptions{
			TeamCooldown: true,
			Logger:       logger,
		}, jsonGET(srv.URL, nil), &out)
		var httpErr *provider.HTTPError
		if !errors.As(err, &httpErr) {
			t.Fatalf("error = %v, want *provider.HTTPError", err)
		}
		if httpErr.Status != http.StatusTooManyRequests || !httpErr.Retryable || httpErr.RetryAfter != 30*time.Second {
			t.Fatalf("HTTPError = %+v, want retryable 429 with 30s RetryAfter", *httpErr)
		}
		if got := requests.Load(); got != 1 {
			t.Fatalf("server requests = %d, want 1", got)
		}
		records := providerLogRecords(t, logs)
		rateLimit := requireProviderLogRecord(t, records, "provider rate limited; cooling key")
		if level := providerLogString(t, rateLimit, "level"); level != "WARN" {
			t.Errorf("cooling key level = %q, want WARN", level)
		}
		if got := providerLogString(t, rateLimit, "provider"); got != name {
			t.Errorf("cooling key provider = %q, want %q", got, name)
		}
		if got := providerLogNumber(t, rateLimit, "status"); got != http.StatusTooManyRequests {
			t.Errorf("cooling key status = %v, want 429", got)
		}
		if got := providerLogNumber(t, rateLimit, "cooldown"); got != float64(30*time.Second) {
			t.Errorf("cooling key cooldown = %v, want 30s", got)
		}
		if got := providerLogString(t, rateLimit, "request_id"); got != "provider-req-1" {
			t.Errorf("cooling key request_id = %q, want provider-req-1", got)
		}
		team := requireProviderLogRecord(t, records, "provider team cooldown")
		if level := providerLogString(t, team, "level"); level != "WARN" {
			t.Errorf("team cooldown level = %q, want WARN", level)
		}
		if got := providerLogString(t, team, "provider"); got != name {
			t.Errorf("team cooldown provider = %q, want %q", got, name)
		}
		if got := providerLogNumber(t, team, "cooldown"); got != float64(30*time.Second) {
			t.Errorf("team cooldown cooldown = %v, want 30s", got)
		}

		ctx2 := reqid.With(context.Background(), "provider-req-2")
		err = provider.DoWithKeysOpts(ctx2, name, srv.Client(), pool, provider.DoOptions{
			TeamCooldown: true,
			Logger:       logger,
		}, jsonGET(srv.URL, nil), &out)
		if !errors.As(err, &httpErr) || httpErr.Status != http.StatusTooManyRequests || !strings.Contains(httpErr.Body, "team cooldown") {
			t.Fatalf("second error = %v, want team cooldown 429", err)
		}
		if got := requests.Load(); got != 1 {
			t.Fatalf("server requests after team cooldown = %d, want 1", got)
		}
		active := requireProviderLogRecord(t, providerLogRecords(t, logs), "provider team cooldown active")
		if level := providerLogString(t, active, "level"); level != "DEBUG" {
			t.Errorf("team cooldown active level = %q, want DEBUG", level)
		}
		if got := providerLogString(t, active, "provider"); got != name {
			t.Errorf("team cooldown active provider = %q, want %q", got, name)
		}
		if got := providerLogNumber(t, active, "cooldown"); got <= 0 {
			t.Errorf("team cooldown active cooldown = %v, want > 0", got)
		}
		if got := providerLogString(t, active, "request_id"); got != "provider-req-2" {
			t.Errorf("team cooldown active request_id = %q, want provider-req-2", got)
		}
		raw := logs.String()
		for _, secret := range []string{key1, key2} {
			if strings.Contains(raw, secret) {
				t.Errorf("provider logs leaked key %q: %s", secret, raw)
			}
		}
	})

	t.Run("circuit_open_denial_warns", func(t *testing.T) {
		t.Parallel()
		const name = "logger-circuit-open"
		var requests atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requests.Add(1)
			_, _ = io.WriteString(w, `{"value":"ok"}`)
		}))
		defer srv.Close()

		breaker := health.NewCircuitBreaker()
		for range 5 {
			breaker.RecordFailure()
		}
		const secret = "secret-circuit-key"
		pool := keypool.New([]string{secret})
		logger, logs := newProviderLogCapture()
		var out testOut
		ctx := reqid.With(context.Background(), "circuit-req-1")
		err := provider.DoWithKeysOpts(ctx, name, srv.Client(), pool, provider.DoOptions{
			Breaker: breaker,
			Logger:  logger,
		}, jsonGET(srv.URL, nil), &out)
		var httpErr *provider.HTTPError
		if !errors.As(err, &httpErr) || httpErr.Status != http.StatusServiceUnavailable || !httpErr.Retryable {
			t.Fatalf("error = %v, want retryable 503 circuit open", err)
		}
		if got := requests.Load(); got != 0 {
			t.Fatalf("server requests = %d, want 0", got)
		}
		rec := requireProviderLogRecord(t, providerLogRecords(t, logs), "provider circuit open")
		if level := providerLogString(t, rec, "level"); level != "WARN" {
			t.Errorf("level = %q, want WARN", level)
		}
		if got := providerLogString(t, rec, "provider"); got != name {
			t.Errorf("provider = %q, want %q", got, name)
		}
		if got := providerLogNumber(t, rec, "retry_after"); got <= 0 {
			t.Errorf("retry_after = %v, want > 0", got)
		}
		if got := providerLogString(t, rec, "request_id"); got != "circuit-req-1" {
			t.Errorf("request_id = %q, want circuit-req-1", got)
		}
		if raw := logs.String(); strings.Contains(raw, secret) {
			t.Errorf("provider logs leaked key %q: %s", secret, raw)
		}
	})

	t.Run("key_rejection_rotates_debug", func(t *testing.T) {
		t.Parallel()
		const name = "logger-key-reject"
		const (
			badKey  = "secret-bad-key"
			goodKey = "secret-good-key"
		)
		var requests atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requests.Add(1)
			if r.Header.Get("X-Test-Key") == badKey {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = io.WriteString(w, "invalid key")
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"value":"ok"}`)
		}))
		defer srv.Close()

		pool := keypool.New([]string{badKey, goodKey})
		logger, logs := newProviderLogCapture()
		var out testOut
		ctx := reqid.With(context.Background(), "reject-req-1")
		err := provider.DoWithKeysOpts(ctx, name, srv.Client(), pool, provider.DoOptions{
			Logger: logger,
		}, jsonGET(srv.URL, nil), &out)
		if err != nil {
			t.Fatalf("DoWithKeysOpts() error = %v, want nil", err)
		}
		if out.Value != "ok" || requests.Load() != 2 {
			t.Fatalf("out.Value=%q requests=%d, want ok/2", out.Value, requests.Load())
		}
		rec := requireProviderLogRecord(t, providerLogRecords(t, logs), "provider key rejected; rotating key")
		if level := providerLogString(t, rec, "level"); level != "DEBUG" {
			t.Errorf("level = %q, want DEBUG", level)
		}
		if got := providerLogString(t, rec, "provider"); got != name {
			t.Errorf("provider = %q, want %q", got, name)
		}
		if got := providerLogNumber(t, rec, "status"); got != http.StatusUnauthorized {
			t.Errorf("status = %v, want 401", got)
		}
		if got := providerLogNumber(t, rec, "attempt"); got != 1 {
			t.Errorf("attempt = %v, want 1", got)
		}
		if got := providerLogString(t, rec, "request_id"); got != "reject-req-1" {
			t.Errorf("request_id = %q, want reject-req-1", got)
		}
		raw := logs.String()
		for _, secret := range []string{badKey, goodKey} {
			if strings.Contains(raw, secret) {
				t.Errorf("provider logs leaked key %q: %s", secret, raw)
			}
		}
	})

	t.Run("retryable_5xx_logs_retry_debug", func(t *testing.T) {
		t.Parallel()
		const name = "logger-retry-5xx"
		var requests atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if requests.Add(1) == 1 {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = io.WriteString(w, "upstream down")
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"value":"ok"}`)
		}))
		defer srv.Close()

		const (
			key1 = "secret-retry-key-1"
			key2 = "secret-retry-key-2"
		)
		pool := keypool.New([]string{key1, key2})
		logger, logs := newProviderLogCapture()
		var out testOut
		ctx := reqid.With(context.Background(), "retry-5xx-req-1")
		err := provider.DoWithKeysOpts(ctx, name, srv.Client(), pool, provider.DoOptions{
			DisableBackoff: true,
			Logger:         logger,
		}, jsonGET(srv.URL, nil), &out)
		if err != nil {
			t.Fatalf("DoWithKeysOpts() error = %v, want nil", err)
		}
		if out.Value != "ok" || requests.Load() != 2 {
			t.Fatalf("out.Value=%q requests=%d, want ok/2", out.Value, requests.Load())
		}
		rec := requireProviderLogRecord(t, providerLogRecords(t, logs), "provider upstream error; retrying")
		if level := providerLogString(t, rec, "level"); level != "DEBUG" {
			t.Errorf("level = %q, want DEBUG", level)
		}
		if got := providerLogString(t, rec, "provider"); got != name {
			t.Errorf("provider = %q, want %q", got, name)
		}
		if got := providerLogNumber(t, rec, "status"); got != http.StatusInternalServerError {
			t.Errorf("status = %v, want 500", got)
		}
		if got := providerLogNumber(t, rec, "attempt"); got != 1 {
			t.Errorf("attempt = %v, want 1", got)
		}
		if got := providerLogString(t, rec, "request_id"); got != "retry-5xx-req-1" {
			t.Errorf("request_id = %q, want retry-5xx-req-1", got)
		}
		raw := logs.String()
		for _, secret := range []string{key1, key2} {
			if strings.Contains(raw, secret) {
				t.Errorf("provider logs leaked key %q: %s", secret, raw)
			}
		}
	})

	t.Run("retryable_transport_logs_retry_debug", func(t *testing.T) {
		t.Parallel()
		const name = "logger-retry-transport"
		var calls atomic.Int32
		client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if calls.Add(1) == 1 {
				return nil, errors.New("temporary transport failure")
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Status:     "200 OK",
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(`{"value":"ok"}`)),
				Request:    req,
			}, nil
		})}
		const (
			key1 = "secret-transport-key-1"
			key2 = "secret-transport-key-2"
		)
		pool := keypool.New([]string{key1, key2})
		logger, logs := newProviderLogCapture()
		var out testOut
		ctx := reqid.With(context.Background(), "retry-transport-req-1")
		err := provider.DoWithKeysOpts(ctx, name, client, pool, provider.DoOptions{
			DisableBackoff: true,
			Logger:         logger,
		}, func(ctx context.Context, key string) (*http.Request, error) {
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://example.invalid/test", nil)
			if err != nil {
				return nil, err
			}
			req.Header.Set("X-Test-Key", key)
			return req, nil
		}, &out)
		if err != nil {
			t.Fatalf("DoWithKeysOpts() error = %v, want nil", err)
		}
		if out.Value != "ok" || calls.Load() != 2 {
			t.Fatalf("out.Value=%q calls=%d, want ok/2", out.Value, calls.Load())
		}
		rec := requireProviderLogRecord(t, providerLogRecords(t, logs), "provider request failed; retrying")
		if level := providerLogString(t, rec, "level"); level != "DEBUG" {
			t.Errorf("level = %q, want DEBUG", level)
		}
		if got := providerLogString(t, rec, "provider"); got != name {
			t.Errorf("provider = %q, want %q", got, name)
		}
		if got := providerLogNumber(t, rec, "attempt"); got != 1 {
			t.Errorf("attempt = %v, want 1", got)
		}
		if got := providerLogString(t, rec, "request_id"); got != "retry-transport-req-1" {
			t.Errorf("request_id = %q, want retry-transport-req-1", got)
		}
		raw := logs.String()
		for _, secret := range []string{key1, key2} {
			if strings.Contains(raw, secret) {
				t.Errorf("provider logs leaked key %q: %s", secret, raw)
			}
		}
	})
}

func TestDoWithKeysLateSuccessDoesNotClearNewerCooldown(t *testing.T) {
	t.Parallel()
	const providerName = "late-success-race-test"
	var (
		releaseA = make(chan struct{})
		arrivedA = make(chan struct{})
		onceA    sync.Once
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/slow":
			onceA.Do(func() { close(arrivedA) })
			<-releaseA
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"value":"ok"}`)
		default:
			w.Header().Set("Retry-After", "60")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, "slow down")
		}
	}))
	defer srv.Close()

	pool := keypool.New([]string{"only-key"})
	build := func(path string) func(context.Context, string) (*http.Request, error) {
		return func(ctx context.Context, _ string) (*http.Request, error) {
			return http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+path, nil)
		}
	}
	var outA, outB testOut
	doneA := make(chan error, 1)
	go func() {
		doneA <- provider.DoWithKeysOpts(context.Background(), providerName, srv.Client(), pool,
			provider.DoOptions{MaxAttempts: 1}, build("/slow"), &outA)
	}()
	<-arrivedA

	errB := provider.DoWithKeysOpts(context.Background(), providerName, srv.Client(), pool,
		provider.DoOptions{MaxAttempts: 1}, build("/rate-limited"), &outB)
	availWhileCooling := pool.Available()
	retryWhileCooling := pool.RetryAfter()

	close(releaseA)
	errA := <-doneA
	availAfterSuccess := pool.Available()
	retryAfterSuccess := pool.RetryAfter()

	if errB == nil || !errors.As(errB, new(*provider.HTTPError)) {
		t.Fatalf("second request error = %v, want 429 HTTP error", errB)
	}
	if availWhileCooling != 0 {
		t.Fatalf("Available() = %d while cooldown set, want 0", availWhileCooling)
	}
	if retryWhileCooling <= 0 || retryWhileCooling > time.Minute {
		t.Fatalf("RetryAfter() = %v while cooldown set, want (0, 1m]", retryWhileCooling)
	}
	if errA != nil {
		t.Fatalf("in-flight request error = %v, want nil", errA)
	}
	if outA.Value != "ok" {
		t.Fatalf("in-flight out.Value = %q, want ok", outA.Value)
	}
	if availAfterSuccess != 0 {
		t.Fatalf("Available() = %d after late success, want 0 (newer cooldown must survive)", availAfterSuccess)
	}
	if retryAfterSuccess <= 0 || retryAfterSuccess > time.Minute {
		t.Fatalf("RetryAfter() = %v after late success, want (0, 1m]", retryAfterSuccess)
	}
}

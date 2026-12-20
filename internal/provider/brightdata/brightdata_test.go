package brightdata_test

import (
	"context"
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jveko/trellis/internal/provider"
	"github.com/jveko/trellis/internal/provider/brightdata"
)

type envelope struct {
	StatusCode int               `json:"status_code"`
	Headers    map[string]string `json:"headers,omitempty"`
	Body       string            `json:"body"`
}

func writeJSON(t *testing.T, w http.ResponseWriter, value any) {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Errorf("marshal value: %v", err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(data)
}

func decodeBody(t *testing.T, r *http.Request) map[string]any {
	t.Helper()
	data, err := io.ReadAll(r.Body)
	if err != nil {
		t.Errorf("read body: %v", err)
		return nil
	}
	var out map[string]any
	if err := json.Unmarshal(data, &out); err != nil {
		t.Errorf("decode body: %v", err)
		return nil
	}
	return out
}

func TestStatusAndCapabilities(t *testing.T) {
	t.Parallel()
	p := brightdata.New(brightdata.Config{APIKeys: []string{"k1", "k2"}, Zone: "zone"})
	if p.Name() != "brightdata" {
		t.Fatalf("Name() = %q, want brightdata", p.Name())
	}
	caps := p.Capabilities()
	if !caps.Has(provider.CapExtract) {
		t.Fatalf("Capabilities() missing extract: %v", caps)
	}
	for _, unwanted := range []provider.Capability{provider.CapSearch, provider.CapAnswer, provider.CapNewsTopic, provider.CapSocial} {
		if caps.Has(unwanted) {
			t.Fatalf("Capabilities() = %v, want only extract", caps)
		}
	}
	if got := p.AvailableKeys(); got != 2 {
		t.Fatalf("AvailableKeys() = %d, want 2", got)
	}
	if got := p.CircuitState(); got != "closed" {
		t.Fatalf("CircuitState() = %q, want closed", got)
	}
}

func TestExtractRequestAndMapping(t *testing.T) {
	t.Parallel()
	const targetURL = "https://example.com/page"

	t.Run("request shape auth and envelope mapping", func(t *testing.T) {
		t.Parallel()
		var (
			gotBody map[string]any
			gotMeth string
			gotPath string
			gotAuth string
			gotCT   string
			gotAcc  string
			done    = make(chan struct{})
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			defer close(done)
			gotMeth = r.Method
			gotPath = r.URL.Path
			gotAuth = r.Header.Get("Authorization")
			gotCT = r.Header.Get("Content-Type")
			gotAcc = r.Header.Get("Accept")
			gotBody = decodeBody(t, r)
			writeJSON(t, w, envelope{
				StatusCode: http.StatusOK,
				Headers:    map[string]string{"content-type": "text/html"},
				Body:       "# Title\ncontent",
			})
		}))
		defer srv.Close()

		p := brightdata.New(brightdata.Config{
			APIKeys: []string{"bd-key"},
			BaseURL: srv.URL + "/",
			Client:  srv.Client(),
			Zone:    "web_unlocker1",
		})
		res, err := p.Extract(context.Background(), provider.ExtractQuery{URL: targetURL})
		if err != nil {
			t.Fatalf("Extract() error = %v", err)
		}
		<-done
		if gotMeth != http.MethodPost || gotPath != "/request" {
			t.Fatalf("request = %s %s, want POST /request", gotMeth, gotPath)
		}
		if gotAuth != "Bearer bd-key" {
			t.Fatalf("Authorization = %q, want Bearer bd-key", gotAuth)
		}
		if gotCT != "application/json" || gotAcc != "application/json" {
			t.Fatalf("headers Content-Type=%q Accept=%q", gotCT, gotAcc)
		}
		wantBody := map[string]any{
			"zone":        "web_unlocker1",
			"url":         targetURL,
			"format":      "json",
			"method":      "GET",
			"data_format": "markdown",
			"render":      "true",
		}
		if !reflect.DeepEqual(gotBody, wantBody) {
			t.Fatalf("request body = %#v, want %#v", gotBody, wantBody)
		}
		want := provider.ExtractResult{
			URL:      targetURL,
			Content:  "# Title\ncontent",
			Provider: "brightdata",
		}
		if !reflect.DeepEqual(res, want) {
			t.Fatalf("Extract() = %+v, want %+v", res, want)
		}
	})

	t.Run("extract options ignored", func(t *testing.T) {
		t.Parallel()
		var (
			gotBody map[string]any
			done    = make(chan struct{})
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			defer close(done)
			gotBody = decodeBody(t, r)
			writeJSON(t, w, envelope{StatusCode: http.StatusOK, Body: "content"})
		}))
		defer srv.Close()

		p := brightdata.New(brightdata.Config{
			APIKeys: []string{"bd-key"},
			BaseURL: srv.URL,
			Client:  srv.Client(),
			Zone:    "zone",
		})
		res, err := p.Extract(context.Background(), provider.ExtractQuery{
			URL:             targetURL,
			Formats:         []string{"html"},
			OnlyMainContent: true,
			ForceFresh:      true,
		})
		if err != nil {
			t.Fatalf("Extract() error = %v", err)
		}
		<-done
		if gotBody["data_format"] != "markdown" || gotBody["format"] != "json" ||
			gotBody["method"] != "GET" || gotBody["render"] != "true" {
			t.Fatalf("request body = %#v, want fixed Web Unlocker markdown request", gotBody)
		}
		if res.Content != "content" {
			t.Fatalf("Content = %q, want content", res.Content)
		}
	})

	t.Run("truncation", func(t *testing.T) {
		t.Parallel()
		longContent := strings.Repeat("x", 8005)
		tests := []struct {
			name          string
			maxChars      int
			body          string
			wantContent   string
			wantTruncated bool
		}{
			{name: "default max chars 8000", maxChars: 0, body: longContent, wantContent: strings.Repeat("x", 8000), wantTruncated: true},
			{name: "explicit max chars", maxChars: 5, body: "abcdef", wantContent: "abcde", wantTruncated: true},
			{name: "exact boundary not truncated", maxChars: 6, body: "abcdef", wantContent: "abcdef", wantTruncated: false},
			{name: "shorter than limit not truncated", maxChars: 100, body: "short", wantContent: "short", wantTruncated: false},
			{name: "rune safe", maxChars: 3, body: "héllo", wantContent: "hél", wantTruncated: true},
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					writeJSON(t, w, envelope{StatusCode: http.StatusOK, Body: tc.body})
				}))
				defer srv.Close()

				p := brightdata.New(brightdata.Config{
					APIKeys: []string{"bd-key"},
					BaseURL: srv.URL,
					Client:  srv.Client(),
					Zone:    "zone",
				})
				res, err := p.Extract(context.Background(), provider.ExtractQuery{URL: targetURL, MaxChars: tc.maxChars})
				if err != nil {
					t.Fatalf("Extract() error = %v", err)
				}
				if res.Content != tc.wantContent || res.Truncated != tc.wantTruncated {
					t.Fatalf("Content=%q Truncated=%v, want %q %v", res.Content, res.Truncated, tc.wantContent, tc.wantTruncated)
				}
			})
		}
	})

	t.Run("empty content errors", func(t *testing.T) {
		t.Parallel()
		tests := []struct {
			name     string
			response string
		}{
			{name: "empty object", response: `{}`},
			{name: "empty body", response: `{"status_code":200,"body":""}`},
			{name: "whitespace body", response: `{"status_code":200,"body":" \n\t "}`},
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, tc.response)
				}))
				defer srv.Close()

				p := brightdata.New(brightdata.Config{
					APIKeys: []string{"bd-key"},
					BaseURL: srv.URL,
					Client:  srv.Client(),
					Zone:    "zone",
				})
				_, err := p.Extract(context.Background(), provider.ExtractQuery{URL: targetURL})
				var httpErr *provider.HTTPError
				if !errors.As(err, &httpErr) {
					t.Fatalf("error = %v, want *provider.HTTPError", err)
				}
				if httpErr.Provider != "brightdata" || httpErr.Status != 0 || httpErr.Retryable || httpErr.Body != "empty content" {
					t.Fatalf("HTTPError = %+v, want brightdata status 0 body %q", *httpErr, "empty content")
				}
			})
		}
	})
}

func TestExtractTargetStatusErrors(t *testing.T) {
	t.Parallel()
	const targetURL = "https://example.com/page"
	tests := []struct {
		name     string
		response envelope
		wantBody string
	}{
		{
			name:     "target 403 includes body",
			response: envelope{StatusCode: http.StatusForbidden, Body: "blocked"},
			wantBody: "target HTTP 403: blocked",
		},
		{
			name:     "target 404 without body",
			response: envelope{StatusCode: http.StatusNotFound, Body: ""},
			wantBody: "target HTTP 404",
		},
		{
			name:     "target 404 whitespace body",
			response: envelope{StatusCode: http.StatusNotFound, Body: " \n "},
			wantBody: "target HTTP 404",
		},
		{
			name:     "target 500 includes body",
			response: envelope{StatusCode: http.StatusInternalServerError, Body: "upstream failed"},
			wantBody: "target HTTP 500: upstream failed",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var (
				mu    sync.Mutex
				auths []string
			)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				auths = append(auths, r.Header.Get("Authorization"))
				mu.Unlock()
				writeJSON(t, w, tc.response)
			}))
			defer srv.Close()

			p := brightdata.New(brightdata.Config{
				APIKeys: []string{"bd-first", "bd-second"},
				BaseURL: srv.URL,
				Client:  srv.Client(),
				Zone:    "zone",
			})
			_, err := p.Extract(context.Background(), provider.ExtractQuery{URL: targetURL})
			var httpErr *provider.HTTPError
			if !errors.As(err, &httpErr) {
				t.Fatalf("error = %v, want *provider.HTTPError", err)
			}
			if httpErr.Provider != "brightdata" || httpErr.Status != 0 || httpErr.Retryable || httpErr.Body != tc.wantBody {
				t.Fatalf("HTTPError = %+v, want brightdata status 0 body %q", *httpErr, tc.wantBody)
			}
			mu.Lock()
			gotAuths := append([]string(nil), auths...)
			mu.Unlock()
			if !reflect.DeepEqual(gotAuths, []string{"Bearer bd-first"}) {
				t.Fatalf("Authorization sequence = %v, want only first key", gotAuths)
			}
			if got := p.AvailableKeys(); got != 2 {
				t.Fatalf("AvailableKeys() = %d, want 2 (target error must not penalize key)", got)
			}
		})
	}
}

func TestExtractMissingZone(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		zone string
	}{
		{name: "empty", zone: ""},
		{name: "whitespace", zone: " \t "},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				w.WriteHeader(http.StatusInternalServerError)
			}))
			defer srv.Close()

			p := brightdata.New(brightdata.Config{
				APIKeys: []string{"bd-key"},
				BaseURL: srv.URL,
				Client:  srv.Client(),
				Zone:    tc.zone,
			})
			_, err := p.Extract(context.Background(), provider.ExtractQuery{URL: "https://example.com/page"})
			var httpErr *provider.HTTPError
			if !errors.As(err, &httpErr) {
				t.Fatalf("error = %v, want *provider.HTTPError", err)
			}
			if httpErr.Provider != "brightdata" || httpErr.Status != 0 || httpErr.Retryable || httpErr.Body != "zone is not configured" {
				t.Fatalf("HTTPError = %+v, want brightdata zone configuration error", *httpErr)
			}
			if got := calls.Load(); got != 0 {
				t.Fatalf("server calls = %d, want 0", got)
			}
		})
	}
}

func TestExtractKeyFailoverAndTerminalOuterStatus(t *testing.T) {
	t.Parallel()
	const targetURL = "https://example.com/page"

	t.Run("401 rotates to next key", func(t *testing.T) {
		t.Parallel()
		var (
			mu      sync.Mutex
			auths   []string
			attempt int
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			auths = append(auths, r.Header.Get("Authorization"))
			attempt++
			n := attempt
			mu.Unlock()
			if n == 1 {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = io.WriteString(w, "bad key")
				return
			}
			writeJSON(t, w, envelope{StatusCode: http.StatusOK, Body: "ok"})
		}))
		defer srv.Close()

		p := brightdata.New(brightdata.Config{
			APIKeys: []string{"bd-first", "bd-second"},
			BaseURL: srv.URL,
			Client:  srv.Client(),
			Zone:    "zone",
		})
		res, err := p.Extract(context.Background(), provider.ExtractQuery{URL: targetURL})
		if err != nil {
			t.Fatalf("Extract() error = %v", err)
		}
		if res.Content != "ok" {
			t.Fatalf("Content = %q, want ok", res.Content)
		}
		mu.Lock()
		gotAuths := append([]string(nil), auths...)
		mu.Unlock()
		if !reflect.DeepEqual(gotAuths, []string{"Bearer bd-first", "Bearer bd-second"}) {
			t.Fatalf("Authorization sequence = %v, want [Bearer bd-first Bearer bd-second]", gotAuths)
		}
	})

	t.Run("403 is terminal without key rotation", func(t *testing.T) {
		t.Parallel()
		var (
			mu    sync.Mutex
			auths []string
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			auths = append(auths, r.Header.Get("Authorization"))
			mu.Unlock()
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, "unknown zone")
		}))
		defer srv.Close()

		p := brightdata.New(brightdata.Config{
			APIKeys: []string{"bd-first", "bd-second"},
			BaseURL: srv.URL,
			Client:  srv.Client(),
			Zone:    "zone",
		})
		_, err := p.Extract(context.Background(), provider.ExtractQuery{URL: targetURL})
		var httpErr *provider.HTTPError
		if !errors.As(err, &httpErr) {
			t.Fatalf("error = %v, want *provider.HTTPError", err)
		}
		if httpErr.Provider != "brightdata" || httpErr.Status != http.StatusForbidden || httpErr.Retryable {
			t.Fatalf("HTTPError = %+v, want non-retryable brightdata 403", *httpErr)
		}
		mu.Lock()
		gotAuths := append([]string(nil), auths...)
		mu.Unlock()
		if !reflect.DeepEqual(gotAuths, []string{"Bearer bd-first"}) {
			t.Fatalf("Authorization sequence = %v, want only first key", gotAuths)
		}
		if got := p.AvailableKeys(); got != 2 {
			t.Fatalf("AvailableKeys() = %d, want 2 (403 must not penalize key)", got)
		}
	})

	t.Run("400 is terminal without key rotation", func(t *testing.T) {
		t.Parallel()
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, "invalid url")
		}))
		defer srv.Close()

		p := brightdata.New(brightdata.Config{
			APIKeys: []string{"bd-first", "bd-second"},
			BaseURL: srv.URL,
			Client:  srv.Client(),
			Zone:    "zone",
		})
		_, err := p.Extract(context.Background(), provider.ExtractQuery{URL: targetURL})
		var httpErr *provider.HTTPError
		if !errors.As(err, &httpErr) {
			t.Fatalf("error = %v, want *provider.HTTPError", err)
		}
		if httpErr.Provider != "brightdata" || httpErr.Status != http.StatusBadRequest || httpErr.Retryable {
			t.Fatalf("HTTPError = %+v, want non-retryable brightdata 400", *httpErr)
		}
		if got := calls.Load(); got != 1 {
			t.Fatalf("server calls = %d, want 1", got)
		}
	})

	t.Run("500 rotates to next key", func(t *testing.T) {
		t.Parallel()
		var (
			mu      sync.Mutex
			auths   []string
			attempt int
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			auths = append(auths, r.Header.Get("Authorization"))
			attempt++
			n := attempt
			mu.Unlock()
			if n == 1 {
				w.WriteHeader(http.StatusBadGateway)
				_, _ = io.WriteString(w, "upstream down")
				return
			}
			writeJSON(t, w, envelope{StatusCode: http.StatusOK, Body: "recovered"})
		}))
		defer srv.Close()

		p := brightdata.New(brightdata.Config{
			APIKeys: []string{"bd-first", "bd-second"},
			BaseURL: srv.URL,
			Client:  srv.Client(),
			Zone:    "zone",
		})
		res, err := p.Extract(context.Background(), provider.ExtractQuery{URL: targetURL})
		if err != nil {
			t.Fatalf("Extract() error = %v", err)
		}
		if res.Content != "recovered" {
			t.Fatalf("Content = %q, want recovered", res.Content)
		}
		mu.Lock()
		gotAuths := append([]string(nil), auths...)
		mu.Unlock()
		if !reflect.DeepEqual(gotAuths, []string{"Bearer bd-first", "Bearer bd-second"}) {
			t.Fatalf("Authorization sequence = %v, want [Bearer bd-first Bearer bd-second]", gotAuths)
		}
	})
}

func TestExtract429RetryAndCooldown(t *testing.T) {
	t.Parallel()
	const targetURL = "https://example.com/page"

	t.Run("retries after default one second cooldown", func(t *testing.T) {
		t.Parallel()
		var (
			mu      sync.Mutex
			auths   []string
			attempt int
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			auths = append(auths, r.Header.Get("Authorization"))
			attempt++
			n := attempt
			mu.Unlock()
			if n == 1 {
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = io.WriteString(w, "rate limited")
				return
			}
			writeJSON(t, w, envelope{StatusCode: http.StatusOK, Body: "throttled ok"})
		}))
		defer srv.Close()

		p := brightdata.New(brightdata.Config{
			APIKeys: []string{"bd-key"},
			BaseURL: srv.URL,
			Client:  srv.Client(),
			Zone:    "zone",
		})
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		start := time.Now()
		res, err := p.Extract(ctx, provider.ExtractQuery{URL: targetURL})
		elapsed := time.Since(start)
		if err != nil {
			t.Fatalf("Extract() error = %v", err)
		}
		if res.Content != "throttled ok" {
			t.Fatalf("Content = %q, want throttled ok", res.Content)
		}
		if elapsed < 900*time.Millisecond {
			t.Fatalf("elapsed = %v, want at least ~1s cooldown", elapsed)
		}
		mu.Lock()
		gotAuths := append([]string(nil), auths...)
		mu.Unlock()
		if !reflect.DeepEqual(gotAuths, []string{"Bearer bd-key", "Bearer bd-key"}) {
			t.Fatalf("Authorization sequence = %v, want same key retried", gotAuths)
		}
	})

	t.Run("returns retryable 429 with default cooldown when deadline is short", func(t *testing.T) {
		t.Parallel()
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, "rate limited")
		}))
		defer srv.Close()

		p := brightdata.New(brightdata.Config{
			APIKeys: []string{"bd-key"},
			BaseURL: srv.URL,
			Client:  srv.Client(),
			Zone:    "zone",
		})
		ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		defer cancel()
		_, err := p.Extract(ctx, provider.ExtractQuery{URL: targetURL})
		var httpErr *provider.HTTPError
		if !errors.As(err, &httpErr) {
			t.Fatalf("error = %v, want *provider.HTTPError", err)
		}
		if httpErr.Provider != "brightdata" || httpErr.Status != http.StatusTooManyRequests ||
			!httpErr.Retryable || httpErr.RetryAfter != time.Second {
			t.Fatalf("HTTPError = %+v, want retryable brightdata 429 with 1s cooldown", *httpErr)
		}
		if got := calls.Load(); got != 1 {
			t.Fatalf("server calls = %d, want 1", got)
		}
	})
}

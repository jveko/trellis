package apify_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jveko/trellis/internal/keypool"
	"github.com/jveko/trellis/internal/provider"
	"github.com/jveko/trellis/internal/provider/apify"
)

func writeResponse(w http.ResponseWriter, body string) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = io.WriteString(w, body)
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestStatusAndCapabilities(t *testing.T) {
	t.Parallel()
	p := apify.New(apify.Config{APIKeys: []string{"k1", "k2"}})
	if p.Name() != "apify" {
		t.Fatalf("Name() = %q, want apify", p.Name())
	}
	caps := p.Capabilities()
	if !caps.Has(provider.CapExtract) {
		t.Fatalf("Capabilities() missing %q: %v", provider.CapExtract, caps)
	}
	for _, unwanted := range []provider.Capability{
		provider.CapSearch,
		provider.CapAnswer,
		provider.CapNewsTopic,
		provider.CapSocial,
	} {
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

func TestDefaultBaseURL(t *testing.T) {
	t.Parallel()
	var gotURL *url.URL
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		u := *r.URL
		gotURL = &u
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body: io.NopCloser(strings.NewReader(
				`[{"crawl":{"requestStatus":"handled","httpStatusCode":200},"metadata":{"url":"https://example.com/page"},"markdown":"ok"}]`,
			)),
			Request: r,
		}, nil
	})}
	p := apify.New(apify.Config{APIKeys: []string{"apify-key"}, Client: client})
	res, err := p.Extract(context.Background(), provider.ExtractQuery{URL: "https://example.com/page"})
	if err != nil {
		t.Fatalf("Extract() error = %v", err)
	}
	if res.Content != "ok" {
		t.Fatalf("Content = %q, want ok", res.Content)
	}
	if gotURL == nil {
		t.Fatal("no request was made")
	}
	if gotURL.Scheme != "https" || gotURL.Host != "rag-web-browser.apify.actor" || gotURL.Path != "/search" {
		t.Fatalf("request URL = %s, want https://rag-web-browser.apify.actor/search", gotURL)
	}
}

func TestExtractRequestAndMapping(t *testing.T) {
	t.Parallel()

	t.Run("GET path query escaping auth and metadata mapping", func(t *testing.T) {
		t.Parallel()
		const targetURL = "https://example.com/page?q=hello world&x=1"
		var (
			gotMethod string
			gotPath   string
			gotRaw    string
			gotQuery  url.Values
			gotAuth   string
			gotAccept string
			done      = make(chan struct{})
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			defer close(done)
			gotMethod = r.Method
			gotPath = r.URL.Path
			gotRaw = r.URL.RawQuery
			gotQuery = r.URL.Query()
			gotAuth = r.Header.Get("Authorization")
			gotAccept = r.Header.Get("Accept")
			writeResponse(w, `[{"crawl":{`+
				`"httpStatusCode":200,"httpStatusMessage":"OK",`+
				`"loadedAt":"2026-12-21T10:00:00.000Z","requestStatus":"handled"},`+
				`"metadata":{`+
				`"url":"https://example.com/canonical-target",`+
				`"title":"Example Title",`+
				`"description":"Example description",`+
				`"languageCode":"en",`+
				`"canonicalUrl":"https://example.com/canonical",`+
				`"headers":{"content-type":"text/html"}},`+
				`"markdown":"# Heading\n\nBody"}]`)
		}))
		defer srv.Close()

		p := apify.New(apify.Config{
			APIKeys: []string{"apify-key"},
			BaseURL: srv.URL + "/actor/",
			Client:  srv.Client(),
		})
		res, err := p.Extract(context.Background(), provider.ExtractQuery{URL: targetURL})
		if err != nil {
			t.Fatalf("Extract() error = %v", err)
		}
		<-done
		if gotMethod != http.MethodGet {
			t.Fatalf("method = %q, want GET", gotMethod)
		}
		if gotPath != "/actor/search" {
			t.Fatalf("path = %q, want /actor/search", gotPath)
		}
		if gotAuth != "Bearer apify-key" {
			t.Fatalf("Authorization = %q, want Bearer apify-key", gotAuth)
		}
		if gotAccept != "application/json" {
			t.Fatalf("Accept = %q, want application/json", gotAccept)
		}
		if gotQuery.Get("query") != targetURL {
			t.Fatalf("query param = %q, want %q", gotQuery.Get("query"), targetURL)
		}
		if !strings.Contains(gotRaw, "query="+url.QueryEscape(targetURL)) {
			t.Fatalf("raw query = %q, want escaped query for %q", gotRaw, targetURL)
		}
		if values := gotQuery["outputFormats"]; len(values) != 1 || values[0] != "markdown" {
			t.Fatalf("outputFormats = %v, want [markdown]", values)
		}
		if gotQuery.Get("scrapingTool") != "browser-playwright" {
			t.Fatalf("scrapingTool = %q, want browser-playwright", gotQuery.Get("scrapingTool"))
		}
		if gotQuery.Get("requestTimeoutSecs") != "30" {
			t.Fatalf("requestTimeoutSecs = %q, want 30", gotQuery.Get("requestTimeoutSecs"))
		}
		if len(gotQuery) != 4 {
			t.Fatalf("query params = %v, want only the four expected params", gotQuery)
		}
		want := provider.ExtractResult{
			URL:         "https://example.com/canonical-target",
			Title:       "Example Title",
			Description: "Example description",
			Language:    "en",
			Content:     "# Heading\n\nBody",
			Provider:    "apify",
		}
		if !reflect.DeepEqual(res, want) {
			t.Fatalf("Extract() = %+v, want %+v", res, want)
		}
	})

	t.Run("metadata URL falls back to query URL", func(t *testing.T) {
		t.Parallel()
		const targetURL = "https://example.com/page"
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			writeResponse(w, `[{"crawl":{"requestStatus":"handled","httpStatusCode":200},"metadata":{"title":"T"},"markdown":"content"}]`)
		}))
		defer srv.Close()
		p := apify.New(apify.Config{APIKeys: []string{"apify-key"}, BaseURL: srv.URL, Client: srv.Client()})
		res, err := p.Extract(context.Background(), provider.ExtractQuery{URL: targetURL})
		if err != nil {
			t.Fatalf("Extract() error = %v", err)
		}
		if res.URL != targetURL {
			t.Fatalf("URL = %q, want %q", res.URL, targetURL)
		}
		if res.Title != "T" || res.Provider != "apify" {
			t.Fatalf("result = %+v", res)
		}
	})

	t.Run("truncation", func(t *testing.T) {
		t.Parallel()
		tests := []struct {
			name          string
			maxChars      int
			content       string
			wantContent   string
			wantTruncated bool
		}{
			{
				name:          "default truncates at 8000",
				maxChars:      0,
				content:       strings.Repeat("a", 8001),
				wantContent:   strings.Repeat("a", 8000),
				wantTruncated: true,
			},
			{
				name:          "default keeps exactly 8000",
				maxChars:      0,
				content:       strings.Repeat("a", 8000),
				wantContent:   strings.Repeat("a", 8000),
				wantTruncated: false,
			},
			{
				name:          "custom limit truncates",
				maxChars:      5,
				content:       "abcdef",
				wantContent:   "abcde",
				wantTruncated: true,
			},
			{
				name:          "custom exact boundary is not truncated",
				maxChars:      6,
				content:       "abcdef",
				wantContent:   "abcdef",
				wantTruncated: false,
			},
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				body := fmt.Sprintf(`[{"crawl":{"requestStatus":"handled","httpStatusCode":200},"metadata":{"url":"https://example.com/page"},"markdown":%q}]`, tc.content)
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					writeResponse(w, body)
				}))
				defer srv.Close()
				p := apify.New(apify.Config{APIKeys: []string{"apify-key"}, BaseURL: srv.URL, Client: srv.Client()})
				res, err := p.Extract(context.Background(), provider.ExtractQuery{URL: "https://example.com/page", MaxChars: tc.maxChars})
				if err != nil {
					t.Fatalf("Extract() error = %v", err)
				}
				if res.Content != tc.wantContent || res.Truncated != tc.wantTruncated {
					t.Fatalf("Content len=%d Truncated=%v, want len=%d %v", len(res.Content), res.Truncated, len(tc.wantContent), tc.wantTruncated)
				}
			})
		}
	})
}

func TestExtractEmptyAndFailedCrawl(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name        string
		response    string
		wantErr     bool
		wantBody    string
		contains    []string
		wantContent string
	}{
		{
			name:     "empty array",
			response: `[]`,
			wantErr:  true,
			wantBody: "empty content",
		},
		{
			name:     "missing markdown and crawl",
			response: `[{"metadata":{"title":"T"}}]`,
			wantErr:  true,
			wantBody: "empty content",
		},
		{
			name:     "whitespace markdown with crawl details",
			response: `[{"crawl":{"requestStatus":"handled","httpStatusCode":200,"httpStatusMessage":"OK"},"metadata":{"url":"https://example.com/page"},"markdown":"  \n\t "}]`,
			wantErr:  true,
			wantBody: "empty content: requestStatus=handled, httpStatusCode=200 (OK)",
		},
		{
			name:     "failed crawl",
			response: `[{"crawl":{"requestStatus":"failed","httpStatusCode":502,"httpStatusMessage":"Bad Gateway"},"metadata":{},"markdown":""}]`,
			wantErr:  true,
			wantBody: "empty content: requestStatus=failed, httpStatusCode=502 (Bad Gateway)",
		},
		{
			name:     "failed crawl with status message omitted",
			response: `[{"crawl":{"requestStatus":"failed","httpStatusCode":500},"metadata":{},"markdown":""}]`,
			wantErr:  true,
			wantBody: "empty content: requestStatus=failed, httpStatusCode=500",
		},
		{
			name:        "failed crawl still returns non-empty markdown",
			response:    `[{"crawl":{"requestStatus":"failed","httpStatusCode":502},"metadata":{"url":"https://example.com/page","title":"T"},"markdown":"usable content"}]`,
			wantContent: "usable content",
		},
		{
			name:     "non-array response is a decode failure",
			response: `{"error":"unexpected format"}`,
			wantErr:  true,
			contains: []string{"decode response"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				writeResponse(w, tc.response)
			}))
			defer srv.Close()
			pool := keypool.New([]string{"apify-first", "apify-second"})
			p := apify.New(apify.Config{Keys: pool, BaseURL: srv.URL, Client: srv.Client()})
			res, err := p.Extract(context.Background(), provider.ExtractQuery{URL: "https://example.com/page"})
			if tc.wantErr {
				if err == nil {
					t.Fatalf("Extract() error = nil, want error")
				}
				if res.Content != "" {
					t.Fatalf("Content = %q on failure, want empty", res.Content)
				}
				if tc.wantBody != "" {
					var httpErr *provider.HTTPError
					if !errors.As(err, &httpErr) {
						t.Fatalf("error = %v, want *provider.HTTPError", err)
					}
					if httpErr.Provider != "apify" || httpErr.Status != 0 || httpErr.Retryable || httpErr.Body != tc.wantBody {
						t.Fatalf("HTTPError = %+v, want apify status 0 body %q", *httpErr, tc.wantBody)
					}
				}
				if len(tc.contains) > 0 {
					for _, want := range tc.contains {
						if !strings.Contains(err.Error(), want) {
							t.Fatalf("error = %v, want containing %q", err, want)
						}
					}
				}
			} else {
				if err != nil {
					t.Fatalf("Extract() error = %v", err)
				}
				if res.Content != tc.wantContent {
					t.Fatalf("Content = %q, want %q", res.Content, tc.wantContent)
				}
			}
			if got := p.AvailableKeys(); got != 2 {
				t.Fatalf("AvailableKeys() = %d, want 2 (200 response must not penalize key)", got)
			}
		})
	}
}

func TestExtract401Failover(t *testing.T) {
	t.Parallel()
	var (
		mu    sync.Mutex
		auths []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		auths = append(auths, r.Header.Get("Authorization"))
		n := len(auths)
		mu.Unlock()
		if n == 1 {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, "invalid token")
			return
		}
		writeResponse(w, `[{"crawl":{"requestStatus":"handled","httpStatusCode":200},"metadata":{"url":"https://example.com/page"},"markdown":"ok"}]`)
	}))
	defer srv.Close()

	pool := keypool.New([]string{"apify-first", "apify-second"})
	p := apify.New(apify.Config{Keys: pool, BaseURL: srv.URL, Client: srv.Client()})
	res, err := p.Extract(context.Background(), provider.ExtractQuery{URL: "https://example.com/page"})
	if err != nil {
		t.Fatalf("Extract() error = %v", err)
	}
	if res.Content != "ok" {
		t.Fatalf("Content = %q, want ok", res.Content)
	}
	mu.Lock()
	gotAuths := append([]string(nil), auths...)
	mu.Unlock()
	want := []string{"Bearer apify-first", "Bearer apify-second"}
	if !reflect.DeepEqual(gotAuths, want) {
		t.Fatalf("Authorization sequence = %v, want %v", gotAuths, want)
	}
	if got := pool.Failures(0); got != 1 {
		t.Fatalf("Failures(0) = %d, want 1 after 401", got)
	}
	if got := pool.Failures(1); got != 0 {
		t.Fatalf("Failures(1) = %d, want 0 after success", got)
	}
	if got := p.AvailableKeys(); got != 1 {
		t.Fatalf("AvailableKeys() = %d, want 1 (first key cooling down)", got)
	}
}

func TestExtract429And5xxRetry(t *testing.T) {
	t.Parallel()

	t.Run("429 fails over to next key", func(t *testing.T) {
		t.Parallel()
		var (
			mu    sync.Mutex
			auths []string
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			auths = append(auths, r.Header.Get("Authorization"))
			n := len(auths)
			mu.Unlock()
			if n == 1 {
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = io.WriteString(w, "platform capacity")
				return
			}
			writeResponse(w, `[{"crawl":{"requestStatus":"handled","httpStatusCode":200},"metadata":{"url":"https://example.com/page"},"markdown":"ok"}]`)
		}))
		defer srv.Close()

		pool := keypool.New([]string{"apify-first", "apify-second"})
		p := apify.New(apify.Config{Keys: pool, BaseURL: srv.URL, Client: srv.Client()})
		res, err := p.Extract(context.Background(), provider.ExtractQuery{URL: "https://example.com/page"})
		if err != nil {
			t.Fatalf("Extract() error = %v", err)
		}
		if res.Content != "ok" {
			t.Fatalf("Content = %q, want ok", res.Content)
		}
		mu.Lock()
		gotAuths := append([]string(nil), auths...)
		mu.Unlock()
		want := []string{"Bearer apify-first", "Bearer apify-second"}
		if !reflect.DeepEqual(gotAuths, want) {
			t.Fatalf("Authorization sequence = %v, want %v", gotAuths, want)
		}
		if got := pool.Failures(0); got != 0 {
			t.Fatalf("Failures(0) = %d, want 0 (429 exhausts cooldown, not strikes)", got)
		}
		if got := p.AvailableKeys(); got != 1 {
			t.Fatalf("AvailableKeys() = %d, want 1 after 429 cooldown", got)
		}
	})

	t.Run("5xx fails over to next key", func(t *testing.T) {
		t.Parallel()
		for _, status := range []int{http.StatusInternalServerError, http.StatusBadGateway, http.StatusServiceUnavailable} {
			t.Run(fmt.Sprintf("HTTP %d", status), func(t *testing.T) {
				t.Parallel()
				var (
					mu    sync.Mutex
					auths []string
				)
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					mu.Lock()
					auths = append(auths, r.Header.Get("Authorization"))
					n := len(auths)
					mu.Unlock()
					if n == 1 {
						w.WriteHeader(status)
						_, _ = io.WriteString(w, "upstream error")
						return
					}
					writeResponse(w, `[{"crawl":{"requestStatus":"handled","httpStatusCode":200},"metadata":{"url":"https://example.com/page"},"markdown":"ok"}]`)
				}))
				defer srv.Close()

				pool := keypool.New([]string{"apify-first", "apify-second"})
				p := apify.New(apify.Config{Keys: pool, BaseURL: srv.URL, Client: srv.Client()})
				res, err := p.Extract(context.Background(), provider.ExtractQuery{URL: "https://example.com/page"})
				if err != nil {
					t.Fatalf("Extract() error = %v", err)
				}
				if res.Content != "ok" {
					t.Fatalf("Content = %q, want ok", res.Content)
				}
				mu.Lock()
				gotAuths := append([]string(nil), auths...)
				mu.Unlock()
				want := []string{"Bearer apify-first", "Bearer apify-second"}
				if !reflect.DeepEqual(gotAuths, want) {
					t.Fatalf("Authorization sequence = %v, want %v", gotAuths, want)
				}
				if got := p.AvailableKeys(); got != 1 {
					t.Fatalf("AvailableKeys() = %d, want 1 after key failure cooldown", got)
				}
			})
		}
	})

	t.Run("single key 429 uses default one second cooldown", func(t *testing.T) {
		t.Parallel()
		var (
			mu       sync.Mutex
			requests int
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			requests++
			mu.Unlock()
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, "platform capacity")
		}))
		defer srv.Close()

		p := apify.New(apify.Config{APIKeys: []string{"apify-first"}, BaseURL: srv.URL, Client: srv.Client()})
		_, err := p.Extract(context.Background(), provider.ExtractQuery{URL: "https://example.com/page"})
		var httpErr *provider.HTTPError
		if !errors.As(err, &httpErr) {
			t.Fatalf("error = %v, want *provider.HTTPError", err)
		}
		if httpErr.Provider != "apify" || httpErr.Status != http.StatusTooManyRequests || !httpErr.Retryable {
			t.Fatalf("HTTPError = %+v, want retryable apify 429", *httpErr)
		}
		if httpErr.RetryAfter != time.Second {
			t.Fatalf("RetryAfter = %v, want 1s default cooldown", httpErr.RetryAfter)
		}
		mu.Lock()
		gotRequests := requests
		mu.Unlock()
		if gotRequests != 1 {
			t.Fatalf("requests = %d, want 1 (no context budget to wait)", gotRequests)
		}
		if got := p.AvailableKeys(); got != 0 {
			t.Fatalf("AvailableKeys() = %d, want 0 while key is cooling", got)
		}
	})

	t.Run("single key 5xx returns retryable error", func(t *testing.T) {
		t.Parallel()
		var (
			mu       sync.Mutex
			requests int
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			requests++
			mu.Unlock()
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, "upstream down")
		}))
		defer srv.Close()

		p := apify.New(apify.Config{APIKeys: []string{"apify-first"}, BaseURL: srv.URL, Client: srv.Client()})
		_, err := p.Extract(context.Background(), provider.ExtractQuery{URL: "https://example.com/page"})
		var httpErr *provider.HTTPError
		if !errors.As(err, &httpErr) {
			t.Fatalf("error = %v, want *provider.HTTPError", err)
		}
		if httpErr.Provider != "apify" || httpErr.Status != http.StatusServiceUnavailable || !httpErr.Retryable {
			t.Fatalf("HTTPError = %+v, want retryable apify 503", *httpErr)
		}
		mu.Lock()
		gotRequests := requests
		mu.Unlock()
		if gotRequests != 1 {
			t.Fatalf("requests = %d, want 1 with a single key", gotRequests)
		}
	})
}

func TestExtract402Exhausted(t *testing.T) {
	t.Parallel()

	t.Run("fails over to next key and cools exhausted key", func(t *testing.T) {
		t.Parallel()
		var (
			mu    sync.Mutex
			auths []string
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			auths = append(auths, r.Header.Get("Authorization"))
			n := len(auths)
			mu.Unlock()
			if n == 1 {
				w.WriteHeader(http.StatusPaymentRequired)
				_, _ = io.WriteString(w, "free usage exceeded")
				return
			}
			writeResponse(w, `[{"crawl":{"requestStatus":"handled","httpStatusCode":200},"metadata":{"url":"https://example.com/page"},"markdown":"ok"}]`)
		}))
		defer srv.Close()

		pool := keypool.New([]string{"apify-first", "apify-second"})
		p := apify.New(apify.Config{Keys: pool, BaseURL: srv.URL, Client: srv.Client()})
		res, err := p.Extract(context.Background(), provider.ExtractQuery{URL: "https://example.com/page"})
		if err != nil {
			t.Fatalf("Extract() error = %v", err)
		}
		if res.Content != "ok" {
			t.Fatalf("Content = %q, want ok", res.Content)
		}
		mu.Lock()
		gotAuths := append([]string(nil), auths...)
		mu.Unlock()
		want := []string{"Bearer apify-first", "Bearer apify-second"}
		if !reflect.DeepEqual(gotAuths, want) {
			t.Fatalf("Authorization sequence = %v, want %v", gotAuths, want)
		}
		for i := range 2 {
			if got := pool.Failures(i); got != 0 {
				t.Fatalf("Failures(%d) = %d, want 0 after 402 exhaustion", i, got)
			}
		}
		if got := p.AvailableKeys(); got != 1 {
			t.Fatalf("AvailableKeys() = %d, want 1 after 402 exhaustion", got)
		}
	})

	t.Run("single key 402 returns retryable exhausted error", func(t *testing.T) {
		t.Parallel()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusPaymentRequired)
			_, _ = io.WriteString(w, "free usage exceeded")
		}))
		defer srv.Close()

		p := apify.New(apify.Config{APIKeys: []string{"apify-first"}, BaseURL: srv.URL, Client: srv.Client()})
		_, err := p.Extract(context.Background(), provider.ExtractQuery{URL: "https://example.com/page"})
		var httpErr *provider.HTTPError
		if !errors.As(err, &httpErr) {
			t.Fatalf("error = %v, want *provider.HTTPError", err)
		}
		if httpErr.Provider != "apify" || httpErr.Status != http.StatusPaymentRequired || !httpErr.Retryable {
			t.Fatalf("HTTPError = %+v, want retryable apify 402", *httpErr)
		}
		if httpErr.RetryAfter != 60*time.Second {
			t.Fatalf("RetryAfter = %v, want 60s exhausted cooldown", httpErr.RetryAfter)
		}
		if got := p.AvailableKeys(); got != 0 {
			t.Fatalf("AvailableKeys() = %d, want 0 after 402 exhaustion", got)
		}
	})
}

func TestExtractTerminalStatuses(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name          string
		status        int
		wantRetryable bool
		wantFails     uint32
		wantAvailable int
	}{
		{name: "403 forbidden terminal", status: http.StatusForbidden, wantRetryable: false, wantFails: 0, wantAvailable: 2},
		{name: "404 not found terminal", status: http.StatusNotFound, wantRetryable: false, wantFails: 0, wantAvailable: 2},
		{name: "408 timeout stops without rotation", status: http.StatusRequestTimeout, wantRetryable: false, wantFails: 1, wantAvailable: 1},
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
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, "terminal")
			}))
			defer srv.Close()

			pool := keypool.New([]string{"apify-first", "apify-second"})
			p := apify.New(apify.Config{Keys: pool, BaseURL: srv.URL, Client: srv.Client()})
			_, err := p.Extract(context.Background(), provider.ExtractQuery{URL: "https://example.com/page"})
			var httpErr *provider.HTTPError
			if !errors.As(err, &httpErr) {
				t.Fatalf("error = %v, want *provider.HTTPError", err)
			}
			if httpErr.Provider != "apify" || httpErr.Status != tc.status || httpErr.Retryable != tc.wantRetryable {
				t.Fatalf("HTTPError = %+v, want apify status %d retryable %v", *httpErr, tc.status, tc.wantRetryable)
			}
			mu.Lock()
			gotAuths := append([]string(nil), auths...)
			mu.Unlock()
			if !reflect.DeepEqual(gotAuths, []string{"Bearer apify-first"}) {
				t.Fatalf("Authorization sequence = %v, want only first key", gotAuths)
			}
			if got := pool.Failures(0); got != tc.wantFails {
				t.Fatalf("Failures(0) = %d, want %d", got, tc.wantFails)
			}
			if got := p.AvailableKeys(); got != tc.wantAvailable {
				t.Fatalf("AvailableKeys() = %d, want %d", got, tc.wantAvailable)
			}
		})
	}
}

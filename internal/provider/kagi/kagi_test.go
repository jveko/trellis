package kagi_test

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
	"testing"
	"time"

	"github.com/jveko/trellis/internal/provider"
	"github.com/jveko/trellis/internal/provider/kagi"
)

type searchFiltersBody struct {
	Region string `json:"region"`
	After  string `json:"after"`
	Before string `json:"before"`
}

type searchLensBody struct {
	SitesIncluded []string `json:"sites_included"`
	SitesExcluded []string `json:"sites_excluded"`
	TimeRelative  string   `json:"time_relative"`
}

type searchRequestBody struct {
	Query    string             `json:"query"`
	Format   string             `json:"format"`
	Workflow string             `json:"workflow"`
	Limit    int                `json:"limit"`
	Filters  *searchFiltersBody `json:"filters"`
	Lens     *searchLensBody    `json:"lens"`
}

type extractRequestBody struct {
	Pages []struct {
		URL string `json:"url"`
	} `json:"pages"`
	Format string `json:"format"`
}

func captureSearch(t *testing.T, query provider.SearchQuery) (searchRequestBody, map[string]any) {
	t.Helper()
	var (
		mu    sync.Mutex
		got   searchRequestBody
		raw   map[string]any
		calls int
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read body: %v", err)
		}
		var body searchRequestBody
		var rawBody map[string]any
		if err := json.Unmarshal(data, &body); err != nil {
			t.Errorf("decode body: %v", err)
		}
		if err := json.Unmarshal(data, &rawBody); err != nil {
			t.Errorf("decode raw body: %v", err)
		}
		mu.Lock()
		got = body
		raw = rawBody
		calls++
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"data":{"search":[]}}`)
	}))
	defer srv.Close()

	p := kagi.New(kagi.Config{APIKeys: []string{"kagi-key"}, BaseURL: srv.URL, Client: srv.Client()})
	if _, err := p.Search(context.Background(), query); err != nil {
		t.Fatalf("Search() error = %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if calls != 1 {
		t.Fatalf("requests = %d, want 1", calls)
	}
	return got, raw
}

func TestStatusAndCapabilities(t *testing.T) {
	t.Parallel()
	p := kagi.New(kagi.Config{APIKeys: []string{"k1", "k2"}})
	if p.Name() != "kagi" {
		t.Fatalf("Name() = %q, want kagi", p.Name())
	}
	caps := p.Capabilities()
	for _, want := range []provider.Capability{provider.CapSearch, provider.CapExtract} {
		if !caps.Has(want) {
			t.Fatalf("Capabilities() missing %q: %v", want, caps)
		}
	}
	if caps.Has(provider.CapAnswer) || caps.Has(provider.CapNewsTopic) || caps.Has(provider.CapSocial) {
		t.Fatalf("Capabilities() = %v, want only search/extract", caps)
	}
	if got := p.AvailableKeys(); got != 2 {
		t.Fatalf("AvailableKeys() = %d, want 2", got)
	}
	if got := p.CircuitState(); got != "closed" {
		t.Fatalf("CircuitState() = %q, want closed", got)
	}
	if kagi.DefaultBaseURL != "https://kagi.com/api/v1" {
		t.Fatalf("DefaultBaseURL = %q", kagi.DefaultBaseURL)
	}
}

func TestSearchRequestAndMapping(t *testing.T) {
	t.Parallel()
	var (
		mu       sync.Mutex
		gotBody  searchRequestBody
		rawBody  []byte
		gotAuth  string
		gotCT    string
		gotAcc   string
		gotPath  string
		gotMeth  string
		gotCalls int
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read body: %v", err)
		}
		var body searchRequestBody
		if err := json.Unmarshal(data, &body); err != nil {
			t.Errorf("decode body: %v", err)
		}
		mu.Lock()
		gotMeth = r.Method
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		gotCT = r.Header.Get("Content-Type")
		gotAcc = r.Header.Get("Accept")
		gotBody = body
		rawBody = append([]byte(nil), data...)
		gotCalls++
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"meta":{"id":"m1"},"data":{"search":[`+
			`{"url":"https://one.test","title":"One","snippet":"first snippet","time":"2026-02-03T10:00:00Z","props":{"x":1}},`+
			`{"url":"https://two.test","title":null,"snippet":"second","time":"2026-01-05T08:30:00Z"},`+
			`{"url":"","title":"NoURL","snippet":"third","time":null}`+
			`],"direct_answer":["ignored"]}}`)
	}))
	defer srv.Close()

	p := kagi.New(kagi.Config{
		APIKeys: []string{"kagi-key"},
		BaseURL: srv.URL + "/",
		Client:  srv.Client(),
	})
	out, err := p.Search(context.Background(), provider.SearchQuery{
		Query:          "golang concurrency",
		MaxResults:     5,
		Mode:           "search",
		Intent:         "research",
		IncludeContent: true,
		IncludeAnswer:  true,
		IncludeDomains: []string{"go.dev", "pkg.go.dev"},
		ExcludeDomains: []string{"spam.test"},
		FromDate:       "2026-01-01",
		ToDate:         "2026-02-01",
		TimeRange:      "week",
		Country:        "United States",
	})
	if err != nil {
		t.Fatalf("Search() error = %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if gotCalls != 1 {
		t.Fatalf("requests = %d, want 1", gotCalls)
	}
	if gotMeth != http.MethodPost || gotPath != "/search" {
		t.Fatalf("request = %s %s, want POST /search", gotMeth, gotPath)
	}
	if gotAuth != "Bearer kagi-key" {
		t.Fatalf("Authorization = %q, want Bearer kagi-key", gotAuth)
	}
	if gotCT != "application/json" || gotAcc != "application/json" {
		t.Fatalf("headers Content-Type=%q Accept=%q", gotCT, gotAcc)
	}
	if gotBody.Query != "golang concurrency" || gotBody.Format != "json" ||
		gotBody.Workflow != "search" || gotBody.Limit != 5 || gotBody.Filters == nil || gotBody.Lens == nil {
		t.Fatalf("request body = %+v", gotBody)
	}
	if gotBody.Filters.Region != "US" || gotBody.Filters.After != "2026-01-01" ||
		gotBody.Filters.Before != "2026-02-01" {
		t.Fatalf("filters = %+v", *gotBody.Filters)
	}
	if !reflect.DeepEqual(gotBody.Lens.SitesIncluded, []string{"go.dev", "pkg.go.dev"}) ||
		!reflect.DeepEqual(gotBody.Lens.SitesExcluded, []string{"spam.test"}) ||
		gotBody.Lens.TimeRelative != "week" {
		t.Fatalf("lens = %+v", *gotBody.Lens)
	}
	raw := string(rawBody)
	for _, forbidden := range []string{"includeDomains", "include_domains", "exclude_domains", "safe_search", "timeout", "to_date"} {
		if strings.Contains(raw, forbidden) {
			t.Fatalf("raw body = %s, must not contain %q", rawBody, forbidden)
		}
	}
	if len(out.Results) != 3 {
		t.Fatalf("len(Results) = %d, want 3", len(out.Results))
	}
	first := out.Results[0]
	if first.Title != "One" || first.URL != "https://one.test" || first.Snippet != "first snippet" ||
		first.Content != "" || first.Published != "2026-02-03T10:00:00Z" ||
		first.Provider != "kagi" || first.Source != "web" {
		t.Fatalf("result[0] = %+v", first)
	}
	second := out.Results[1]
	if second.Title != "" || second.URL != "https://two.test" || second.Snippet != "second" ||
		second.Published != "2026-01-05T08:30:00Z" {
		t.Fatalf("result[1] = %+v", second)
	}
	third := out.Results[2]
	if third.URL != "" || third.Title != "NoURL" || third.Published != "" {
		t.Fatalf("result[2] = %+v", third)
	}
	if out.Answer != "" {
		t.Fatalf("Answer = %q, want empty", out.Answer)
	}
	if len(out.Citations) != 2 {
		t.Fatalf("len(Citations) = %d, want 2", len(out.Citations))
	}
	if out.Citations[0] != (provider.Citation{Title: "One", URL: "https://one.test"}) ||
		out.Citations[1] != (provider.Citation{Title: "", URL: "https://two.test"}) {
		t.Fatalf("citations = %+v", out.Citations)
	}
}

func TestSearchWorkflowAndLimit(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name       string
		mode       string
		intent     string
		maxResults int
		wantFlow   string
		wantLimit  int
	}{
		{name: "defaults", wantFlow: "search", wantLimit: 10},
		{name: "explicit limit", maxResults: 5, wantFlow: "search", wantLimit: 5},
		{name: "clamp high", maxResults: 150, wantFlow: "search", wantLimit: 20},
		{name: "boundary high", maxResults: 20, wantFlow: "search", wantLimit: 20},
		{name: "negative defaults", maxResults: -3, wantFlow: "search", wantLimit: 10},
		{name: "mode news", mode: "news", wantFlow: "news", wantLimit: 10},
		{name: "mode news trimmed", mode: " NEWS ", wantFlow: "news", wantLimit: 10},
		{name: "intent news", intent: "news", wantFlow: "news", wantLimit: 10},
		{name: "intent status", intent: "Status", wantFlow: "news", wantLimit: 10},
		{name: "other mode searches", mode: "videos", intent: "research", wantFlow: "search", wantLimit: 10},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			body, _ := captureSearch(t, provider.SearchQuery{
				Query:      "kagi query",
				Mode:       tc.mode,
				Intent:     tc.intent,
				MaxResults: tc.maxResults,
			})
			if body.Query != "kagi query" || body.Format != "json" ||
				body.Workflow != tc.wantFlow || body.Limit != tc.wantLimit {
				t.Fatalf("body = %+v, want workflow=%q limit=%d", body, tc.wantFlow, tc.wantLimit)
			}
		})
	}
}

func TestSearchFiltersAndLens(t *testing.T) {
	t.Parallel()
	t.Run("all filters and lens", func(t *testing.T) {
		t.Parallel()
		body, _ := captureSearch(t, provider.SearchQuery{
			Query:          "q",
			Country:        "United States",
			FromDate:       "2026-01-01",
			ToDate:         "2026-12-31",
			TimeRange:      "week",
			IncludeDomains: []string{"go.dev"},
			ExcludeDomains: []string{"spam.test"},
		})
		if body.Filters == nil || body.Filters.Region != "US" || body.Filters.After != "2026-01-01" ||
			body.Filters.Before != "2026-12-31" {
			t.Fatalf("filters = %+v", body.Filters)
		}
		if body.Lens == nil || !reflect.DeepEqual(body.Lens.SitesIncluded, []string{"go.dev"}) ||
			!reflect.DeepEqual(body.Lens.SitesExcluded, []string{"spam.test"}) ||
			body.Lens.TimeRelative != "week" {
			t.Fatalf("lens = %+v", body.Lens)
		}
	})

	t.Run("omits empty filters and lens", func(t *testing.T) {
		t.Parallel()
		body, raw := captureSearch(t, provider.SearchQuery{Query: "q"})
		if body.Filters != nil {
			t.Fatalf("Filters = %+v, want nil", *body.Filters)
		}
		if body.Lens != nil {
			t.Fatalf("Lens = %+v, want nil", *body.Lens)
		}
		if _, ok := raw["filters"]; ok {
			t.Fatalf("raw body has filters: %v", raw)
		}
		if _, ok := raw["lens"]; ok {
			t.Fatalf("raw body has lens: %v", raw)
		}
	})

	t.Run("invalid country dates and unsupported time range omitted", func(t *testing.T) {
		t.Parallel()
		body, raw := captureSearch(t, provider.SearchQuery{
			Query:     "q",
			Country:   "Atlantis",
			FromDate:  "2026-13-99",
			ToDate:    "not-a-date",
			TimeRange: "year",
		})
		if body.Filters != nil || body.Lens != nil {
			t.Fatalf("body = %+v, want nil filters/lens", body)
		}
		if _, ok := raw["filters"]; ok {
			t.Fatalf("raw body has filters: %v", raw)
		}
		if _, ok := raw["lens"]; ok {
			t.Fatalf("raw body has lens: %v", raw)
		}
	})

	t.Run("time ranges", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			raw  string
			want string
		}{
			{raw: "day", want: "day"},
			{raw: "WEEK", want: "week"},
			{raw: "month", want: "month"},
			{raw: "year", want: ""},
			{raw: "all", want: ""},
		} {
			body, _ := captureSearch(t, provider.SearchQuery{Query: "q", TimeRange: tc.raw})
			got := ""
			if body.Lens != nil {
				got = body.Lens.TimeRelative
			}
			if got != tc.want {
				t.Fatalf("TimeRange %q -> time_relative %q, want %q", tc.raw, got, tc.want)
			}
		}
	})

	t.Run("country code passes through", func(t *testing.T) {
		t.Parallel()
		body, _ := captureSearch(t, provider.SearchQuery{Query: "q", Country: "de"})
		if body.Filters == nil || body.Filters.Region != "DE" {
			t.Fatalf("filters = %+v", body.Filters)
		}
	})
}

func TestSearchKeyFailover(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name       string
		status     int
		body       string
		wantStatus int
	}{
		{
			name:       "401 auth rotate",
			status:     http.StatusUnauthorized,
			body:       `{"errors":[{"message":"Invalid API key"}]}`,
			wantStatus: http.StatusUnauthorized,
		},
		{
			name:       "500 server error rotate",
			status:     http.StatusInternalServerError,
			body:       `{"error":"upstream failure"}`,
			wantStatus: http.StatusInternalServerError,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var (
				mu       sync.Mutex
				auths    []string
				attempts int
			)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				attempts++
				n := attempts
				auths = append(auths, r.Header.Get("Authorization"))
				mu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				if n == 1 {
					w.WriteHeader(tc.status)
					_, _ = io.WriteString(w, tc.body)
					return
				}
				_, _ = io.WriteString(w, `{"data":{"search":[{"url":"https://ok.test","title":"OK","snippet":"fine","time":"2026-01-01T00:00:00Z"}]}}`)
			}))
			defer srv.Close()

			p := kagi.New(kagi.Config{
				APIKeys: []string{"bad-key", "good-key"},
				BaseURL: srv.URL,
				Client:  srv.Client(),
			})
			out, err := p.Search(context.Background(), provider.SearchQuery{Query: "q"})
			if err != nil {
				t.Fatalf("Search() error = %v", err)
			}
			mu.Lock()
			defer mu.Unlock()
			if attempts != 2 {
				t.Fatalf("attempts = %d, want 2", attempts)
			}
			if !reflect.DeepEqual(auths, []string{"Bearer bad-key", "Bearer good-key"}) {
				t.Fatalf("auths = %v", auths)
			}
			if len(out.Results) != 1 || out.Results[0].URL != "https://ok.test" {
				t.Fatalf("results = %+v", out.Results)
			}
		})
	}

	t.Run("429 rate limit triggers team cooldown without rotating keys", func(t *testing.T) {
		t.Parallel()
		var (
			mu       sync.Mutex
			auths    []string
			attempts int
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			attempts++
			auths = append(auths, r.Header.Get("Authorization"))
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, `{"error":"rate limit exceeded"}`)
		}))
		defer srv.Close()

		p := kagi.New(kagi.Config{
			APIKeys: []string{"bad-key", "good-key"},
			BaseURL: srv.URL,
			Client:  srv.Client(),
		})
		_, err := p.Search(context.Background(), provider.SearchQuery{Query: "q"})
		var httpErr *provider.HTTPError
		if !errors.As(err, &httpErr) {
			t.Fatalf("Search() error = %v, want *provider.HTTPError", err)
		}
		if httpErr.Provider != "kagi" || httpErr.Status != http.StatusTooManyRequests ||
			!httpErr.Retryable || httpErr.RetryAfter != time.Second {
			t.Fatalf("HTTPError = %+v, want retryable kagi 429 with RetryAfter 1s", *httpErr)
		}
		if !errors.Is(err, provider.ErrRateLimited) {
			t.Fatalf("errors.Is(err, ErrRateLimited) = false for %v", err)
		}
		if info := provider.ClassifyError(err); info.Code != provider.ErrorCodeRateLimited {
			t.Fatalf("classified error = %+v, want rate_limited", info)
		}
		mu.Lock()
		gotAttempts := attempts
		gotAuths := append([]string(nil), auths...)
		mu.Unlock()
		if gotAttempts != 1 || !reflect.DeepEqual(gotAuths, []string{"Bearer bad-key"}) {
			t.Fatalf("attempts = %d auths = %v, want one request with bad-key", gotAttempts, gotAuths)
		}
		if got := p.AvailableKeys(); got != 1 {
			t.Fatalf("AvailableKeys() = %d, want 1 (first key cooling, second ready)", got)
		}

		_, err = p.Search(context.Background(), provider.SearchQuery{Query: "q"})
		if !errors.As(err, &httpErr) {
			t.Fatalf("follow-up Search() error = %v, want *provider.HTTPError", err)
		}
		if httpErr.Status != http.StatusTooManyRequests || !httpErr.Retryable ||
			!strings.Contains(httpErr.Body, "provider team cooldown active") ||
			httpErr.RetryAfter <= 0 || httpErr.RetryAfter > time.Second {
			t.Fatalf("follow-up HTTPError = %+v, want 429 team cooldown with RetryAfter in (0, 1s]", *httpErr)
		}
		mu.Lock()
		gotAttempts = attempts
		mu.Unlock()
		if gotAttempts != 1 {
			t.Fatalf("attempts after follow-up = %d, want 1", gotAttempts)
		}
	})
}

func TestSearchTerminalAndRetryableErrors(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name         string
		keys         []string
		status       int
		body         string
		wantStatus   int
		wantRetry    bool
		wantRequests int
		wantBody     string
		wantCooldown time.Duration
	}{
		{
			name:         "400 validation terminal no rotation",
			keys:         []string{"k1", "k2"},
			status:       http.StatusBadRequest,
			body:         `{"error":"invalid query"}`,
			wantStatus:   http.StatusBadRequest,
			wantRequests: 1,
			wantBody:     "invalid query",
		},
		{
			name:         "401 auth retryable",
			keys:         []string{"k1"},
			status:       http.StatusUnauthorized,
			body:         `{"errors":[{"message":"Invalid API key"}]}`,
			wantStatus:   http.StatusUnauthorized,
			wantRetry:    true,
			wantRequests: 1,
			wantBody:     "Invalid API key",
		},
		{
			name:         "403 ip allowlist terminal no rotation",
			keys:         []string{"k1", "k2"},
			status:       http.StatusForbidden,
			body:         `{"error":"IP address not allowed"}`,
			wantStatus:   http.StatusForbidden,
			wantRequests: 1,
			wantBody:     "IP address not allowed",
		},
		{
			name:         "429 rate limit retryable with one second cooldown",
			keys:         []string{"k1"},
			status:       http.StatusTooManyRequests,
			body:         `{"error":"usage credit exhausted"}`,
			wantStatus:   http.StatusTooManyRequests,
			wantRetry:    true,
			wantRequests: 1,
			wantBody:     "usage credit exhausted",
			wantCooldown: time.Second,
		},
		{
			name:         "500 server error rotates keys",
			keys:         []string{"k1", "k2"},
			status:       http.StatusInternalServerError,
			body:         `{"error":"upstream boom"}`,
			wantStatus:   http.StatusInternalServerError,
			wantRetry:    true,
			wantRequests: 2,
			wantBody:     "upstream boom",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var (
				mu       sync.Mutex
				requests int
			)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				requests++
				mu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer srv.Close()

			p := kagi.New(kagi.Config{APIKeys: tc.keys, BaseURL: srv.URL, Client: srv.Client()})
			_, err := p.Search(context.Background(), provider.SearchQuery{Query: "q"})
			if err == nil {
				t.Fatal("Search() error = nil, want HTTPError")
			}
			var httpErr *provider.HTTPError
			if !errors.As(err, &httpErr) {
				t.Fatalf("error = %v, want *provider.HTTPError", err)
			}
			if httpErr.Provider != "kagi" || httpErr.Status != tc.wantStatus ||
				httpErr.Retryable != tc.wantRetry || httpErr.RetryAfter != tc.wantCooldown {
				t.Fatalf("HTTPError = %+v, want status=%d retryable=%v cooldown=%v",
					*httpErr, tc.wantStatus, tc.wantRetry, tc.wantCooldown)
			}
			if !strings.Contains(httpErr.Body, tc.wantBody) {
				t.Fatalf("HTTPError.Body = %q, want containing %q", httpErr.Body, tc.wantBody)
			}
			for _, key := range tc.keys {
				if strings.Contains(err.Error(), key) {
					t.Fatalf("error leaks API key %q: %v", key, err)
				}
			}
			mu.Lock()
			defer mu.Unlock()
			if requests != tc.wantRequests {
				t.Fatalf("requests = %d, want %d", requests, tc.wantRequests)
			}
		})
	}
}

func TestSearchErrorEnvelopeOnSuccess(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"error":"search quota exhausted"}`)
	}))
	defer srv.Close()

	p := kagi.New(kagi.Config{APIKeys: []string{"kagi-key"}, BaseURL: srv.URL, Client: srv.Client()})
	_, err := p.Search(context.Background(), provider.SearchQuery{Query: "q"})
	if err == nil {
		t.Fatal("Search() error = nil, want envelope error")
	}
	var httpErr *provider.HTTPError
	if !errors.As(err, &httpErr) {
		t.Fatalf("error = %v, want *provider.HTTPError", err)
	}
	if httpErr.Provider != "kagi" || httpErr.Body != "search quota exhausted" {
		t.Fatalf("HTTPError = %+v", *httpErr)
	}
}

func TestExtractRequestShapeAndMapping(t *testing.T) {
	t.Parallel()
	var (
		mu      sync.Mutex
		gotBody extractRequestBody
		gotAuth string
		gotCT   string
		gotAcc  string
		gotPath string
		gotMeth string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read body: %v", err)
		}
		var body extractRequestBody
		if err := json.Unmarshal(data, &body); err != nil {
			t.Errorf("decode body: %v", err)
		}
		mu.Lock()
		gotMeth = r.Method
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		gotCT = r.Header.Get("Content-Type")
		gotAcc = r.Header.Get("Accept")
		gotBody = body
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"meta":{},"data":[`+
			`{"url":"https://other.test","markdown":"other content","title":"Other"},`+
			`{"url":"https://target.test","markdown":"# Title\n\nBody","title":"Should Not Appear"},`+
			`{"url":"https://third.test","markdown":"third content"}`+
			`],"errors":[]}`)
	}))
	defer srv.Close()

	p := kagi.New(kagi.Config{APIKeys: []string{"kagi-key"}, BaseURL: srv.URL + "/", Client: srv.Client()})
	out, err := p.Extract(context.Background(), provider.ExtractQuery{
		URL:             "https://target.test",
		Formats:         []string{"markdown"},
		OnlyMainContent: true,
		ForceFresh:      true,
	})
	if err != nil {
		t.Fatalf("Extract() error = %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if gotMeth != http.MethodPost || gotPath != "/extract" {
		t.Fatalf("request = %s %s, want POST /extract", gotMeth, gotPath)
	}
	if gotAuth != "Bearer kagi-key" {
		t.Fatalf("Authorization = %q", gotAuth)
	}
	if gotCT != "application/json" || gotAcc != "application/json" {
		t.Fatalf("headers Content-Type=%q Accept=%q", gotCT, gotAcc)
	}
	if len(gotBody.Pages) != 1 || gotBody.Pages[0].URL != "https://target.test" || gotBody.Format != "json" {
		t.Fatalf("request body = %+v", gotBody)
	}
	if out.URL != "https://target.test" || out.Title != "" ||
		out.Content != "# Title\n\nBody" || out.Truncated || out.Provider != "kagi" {
		t.Fatalf("ExtractResult = %+v", out)
	}
}

func TestExtractFallbackAndTruncation(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name          string
		queryURL      string
		maxChars      int
		response      string
		wantURL       string
		wantContent   string
		wantTruncated bool
	}{
		{
			name:        "falls back to first item",
			queryURL:    "https://missing.test",
			response:    `{"data":[{"url":"https://first.test","markdown":"first body"}]}`,
			wantURL:     "https://first.test",
			wantContent: "first body",
		},
		{
			name:        "empty item URL falls back to query URL",
			queryURL:    "https://query.test",
			response:    `{"data":[{"url":"","markdown":"body"}]}`,
			wantURL:     "https://query.test",
			wantContent: "body",
		},
		{
			name:          "explicit max chars truncates runes",
			queryURL:      "https://u.test",
			maxChars:      5,
			response:      `{"data":[{"url":"https://u.test","markdown":"ééééééé"}]}`,
			wantURL:       "https://u.test",
			wantContent:   "ééééé",
			wantTruncated: true,
		},
		{
			name:          "default max chars is 8000",
			queryURL:      "https://u.test",
			response:      `{"data":[{"url":"https://u.test","markdown":"` + strings.Repeat("x", 8001) + `"}]}`,
			wantURL:       "https://u.test",
			wantContent:   strings.Repeat("x", 8000),
			wantTruncated: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, tc.response)
			}))
			defer srv.Close()

			p := kagi.New(kagi.Config{APIKeys: []string{"kagi-key"}, BaseURL: srv.URL, Client: srv.Client()})
			out, err := p.Extract(context.Background(), provider.ExtractQuery{
				URL:      tc.queryURL,
				MaxChars: tc.maxChars,
			})
			if err != nil {
				t.Fatalf("Extract() error = %v", err)
			}
			if out.URL != tc.wantURL || out.Content != tc.wantContent ||
				out.Truncated != tc.wantTruncated || out.Title != "" || out.Provider != "kagi" {
				t.Fatalf("ExtractResult = %+v (content len %d), want url=%q truncated=%v",
					out, len(out.Content), tc.wantURL, tc.wantTruncated)
			}
		})
	}
}

func TestExtractErrorCases(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		response string
		wantBody string
	}{
		{
			name:     "item error wins even with markdown",
			response: `{"data":[{"url":"https://u.test","markdown":"partial","error":"blocked by robots"}]}`,
			wantBody: "blocked by robots",
		},
		{
			name:     "empty markdown",
			response: `{"data":[{"url":"https://u.test","markdown":"  \n\t"}]}`,
			wantBody: "empty content",
		},
		{
			name:     "top level errors when no data",
			response: `{"errors":["page unavailable"]}`,
			wantBody: "page unavailable",
		},
		{
			name:     "top level error object when no data",
			response: `{"error":{"message":"unsupported URL"}}`,
			wantBody: "unsupported URL",
		},
		{
			name:     "no data no errors",
			response: `{"data":[]}`,
			wantBody: "empty content",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, tc.response)
			}))
			defer srv.Close()

			p := kagi.New(kagi.Config{APIKeys: []string{"kagi-key"}, BaseURL: srv.URL, Client: srv.Client()})
			_, err := p.Extract(context.Background(), provider.ExtractQuery{URL: "https://u.test"})
			if err == nil {
				t.Fatal("Extract() error = nil, want HTTPError")
			}
			var httpErr *provider.HTTPError
			if !errors.As(err, &httpErr) {
				t.Fatalf("error = %v, want *provider.HTTPError", err)
			}
			if httpErr.Provider != "kagi" || httpErr.Status != 0 || httpErr.Body != tc.wantBody {
				t.Fatalf("HTTPError = %+v, want provider=kagi status=0 body=%q", *httpErr, tc.wantBody)
			}
		})
	}
}

func TestExtractAuthAndFailureHandling(t *testing.T) {
	t.Parallel()
	t.Run("401 rotates keys then succeeds", func(t *testing.T) {
		t.Parallel()
		var (
			mu       sync.Mutex
			auths    []string
			attempts int
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			attempts++
			n := attempts
			auths = append(auths, r.Header.Get("Authorization"))
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			if n == 1 {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = io.WriteString(w, `{"errors":[{"message":"Invalid API key"}]}`)
				return
			}
			_, _ = io.WriteString(w, `{"data":[{"url":"https://u.test","markdown":"extracted"}]}`)
		}))
		defer srv.Close()

		p := kagi.New(kagi.Config{
			APIKeys: []string{"bad-key", "good-key"},
			BaseURL: srv.URL,
			Client:  srv.Client(),
		})
		out, err := p.Extract(context.Background(), provider.ExtractQuery{URL: "https://u.test"})
		if err != nil {
			t.Fatalf("Extract() error = %v", err)
		}
		mu.Lock()
		defer mu.Unlock()
		if attempts != 2 || !reflect.DeepEqual(auths, []string{"Bearer bad-key", "Bearer good-key"}) {
			t.Fatalf("attempts=%d auths=%v", attempts, auths)
		}
		if out.Content != "extracted" || out.Provider != "kagi" {
			t.Fatalf("ExtractResult = %+v", out)
		}
	})

	cases := []struct {
		name         string
		keys         []string
		status       int
		body         string
		wantStatus   int
		wantRetry    bool
		wantRequests int
		wantCooldown time.Duration
	}{
		{
			name:         "403 forbidden terminal no rotation",
			keys:         []string{"k1", "k2"},
			status:       http.StatusForbidden,
			body:         `{"error":"IP not allowed"}`,
			wantStatus:   http.StatusForbidden,
			wantRequests: 1,
		},
		{
			name:         "408 timeout stops without rotation",
			keys:         []string{"k1", "k2"},
			status:       http.StatusRequestTimeout,
			body:         `{"error":"timeout"}`,
			wantStatus:   http.StatusRequestTimeout,
			wantRequests: 1,
		},
		{
			name:         "429 retryable one second cooldown",
			keys:         []string{"k1"},
			status:       http.StatusTooManyRequests,
			body:         `{"error":"rate limited"}`,
			wantStatus:   http.StatusTooManyRequests,
			wantRetry:    true,
			wantRequests: 1,
			wantCooldown: time.Second,
		},
		{
			name:         "401 caps attempts at two",
			keys:         []string{"k1", "k2", "k3"},
			status:       http.StatusUnauthorized,
			body:         `{"errors":["bad key"]}`,
			wantStatus:   http.StatusUnauthorized,
			wantRetry:    true,
			wantRequests: 2,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var (
				mu       sync.Mutex
				requests int
			)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				requests++
				mu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer srv.Close()

			p := kagi.New(kagi.Config{APIKeys: tc.keys, BaseURL: srv.URL, Client: srv.Client()})
			_, err := p.Extract(context.Background(), provider.ExtractQuery{URL: "https://u.test"})
			if err == nil {
				t.Fatal("Extract() error = nil, want HTTPError")
			}
			var httpErr *provider.HTTPError
			if !errors.As(err, &httpErr) {
				t.Fatalf("error = %v, want *provider.HTTPError", err)
			}
			if httpErr.Provider != "kagi" || httpErr.Status != tc.wantStatus ||
				httpErr.Retryable != tc.wantRetry || httpErr.RetryAfter != tc.wantCooldown {
				t.Fatalf("HTTPError = %+v, want status=%d retryable=%v cooldown=%v",
					*httpErr, tc.wantStatus, tc.wantRetry, tc.wantCooldown)
			}
			mu.Lock()
			defer mu.Unlock()
			if requests != tc.wantRequests {
				t.Fatalf("requests = %d, want %d", requests, tc.wantRequests)
			}
		})
	}
}

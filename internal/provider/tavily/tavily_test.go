package tavily_test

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

	"github.com/jveko/trellis/internal/keypool"
	"github.com/jveko/trellis/internal/provider"
	"github.com/jveko/trellis/internal/provider/tavily"
)

type searchRequestBody struct {
	APIKey               string   `json:"api_key"`
	Query                string   `json:"query"`
	MaxResults           int      `json:"max_results"`
	SearchDepth          string   `json:"search_depth"`
	Topic                string   `json:"topic"`
	IncludeAnswer        bool     `json:"include_answer"`
	IncludeRawContent    bool     `json:"include_raw_content"`
	IncludePublishedDate bool     `json:"include_published_date"`
	IncludeDomains       []string `json:"include_domains"`
	ExcludeDomains       []string `json:"exclude_domains"`
	Country              string   `json:"country"`
	ExactMatch           bool     `json:"exact_match"`
	TimeRange            string   `json:"time_range"`
	StartDate            string   `json:"start_date"`
	EndDate              string   `json:"end_date"`
	MaxAgeHours          *int     `json:"max_age_hours"`
}

type extractRequestBody struct {
	APIKey          string   `json:"api_key"`
	URLs            []string `json:"urls"`
	Format          string   `json:"format"`
	ExtractDepth    string   `json:"extract_depth"`
	Query           string   `json:"query"`
	ChunksPerSource int      `json:"chunks_per_source"`
}

func decodeRequest[T any](t *testing.T, r *http.Request, out *T) {
	t.Helper()
	data, err := io.ReadAll(r.Body)
	if err != nil {
		t.Errorf("read body: %v", err)
		return
	}
	if err := json.Unmarshal(data, out); err != nil {
		t.Errorf("decode body: %v", err)
	}
}

func TestExtractAdvancedOptions(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		query      provider.ExtractQuery
		wantDepth  string
		wantQuery  string
		wantChunks int
		omitFields []string
	}{
		{
			name:       "advanced depth query and max chunks",
			query:      provider.ExtractQuery{URL: "https://x.test", Depth: " ADVANCED ", Query: " summarize ", ChunksPerSource: 9},
			wantDepth:  "advanced",
			wantQuery:  "summarize",
			wantChunks: 5,
		},
		{
			name:       "unknown depth falls back to basic and keeps valid chunks",
			query:      provider.ExtractQuery{URL: "https://x.test", Depth: "deep", Query: "q", ChunksPerSource: 1},
			wantDepth:  "basic",
			wantQuery:  "q",
			wantChunks: 1,
		},
		{
			name:       "chunks ignored without query",
			query:      provider.ExtractQuery{URL: "https://x.test", ChunksPerSource: 3},
			wantDepth:  "basic",
			omitFields: []string{"query", "chunks_per_source"},
		},
		{
			name:       "whitespace query omits query and chunks",
			query:      provider.ExtractQuery{URL: "https://x.test", Query: "   ", ChunksPerSource: 4},
			wantDepth:  "basic",
			omitFields: []string{"query", "chunks_per_source"},
		},
		{
			name:       "default payload omits advanced fields",
			query:      provider.ExtractQuery{URL: "https://x.test"},
			wantDepth:  "basic",
			omitFields: []string{"query", "chunks_per_source"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var (
				gotBody extractRequestBody
				rawBody []byte
			)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				data, err := io.ReadAll(r.Body)
				if err != nil {
					t.Errorf("read body: %v", err)
				} else if err := json.Unmarshal(data, &gotBody); err != nil {
					t.Errorf("decode body: %v", err)
				}
				rawBody = append([]byte(nil), data...)
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"results":[{"url":"https://x.test","raw_content":"ok"}]}`)
			}))
			defer srv.Close()
			p := tavily.New(tavily.Config{APIKeys: []string{"tok-1"}, BaseURL: srv.URL, Client: srv.Client()})
			res, err := p.Extract(context.Background(), tc.query)
			if err != nil {
				t.Fatalf("Extract() error = %v", err)
			}
			if gotBody.ExtractDepth != tc.wantDepth || gotBody.Query != tc.wantQuery ||
				gotBody.ChunksPerSource != tc.wantChunks || len(gotBody.URLs) != 1 ||
				gotBody.URLs[0] != "https://x.test" || gotBody.Format != "markdown" {
				t.Fatalf("request body = %+v", gotBody)
			}
			for _, field := range tc.omitFields {
				if strings.Contains(string(rawBody), `"`+field+`"`) {
					t.Fatalf("raw body = %s, must omit %s", rawBody, field)
				}
			}
			if res.Content != "ok" || res.Provider != "tavily" {
				t.Fatalf("result = %+v", res)
			}
		})
	}
}

func TestMapRequestResponseAndErrors(t *testing.T) {
	t.Parallel()
	const targetURL = "https://example.com"
	type mapRequestBody struct {
		URL          string `json:"url"`
		Instructions string `json:"instructions"`
		MaxDepth     int    `json:"max_depth"`
		MaxBreadth   int    `json:"max_breadth"`
		Limit        int    `json:"limit"`
	}

	t.Run("default request and flexible result decoding", func(t *testing.T) {
		t.Parallel()
		var (
			gotBody mapRequestBody
			rawBody []byte
			method  string
			path    string
			auth    string
			ct      string
			accept  string
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			method, path = r.Method, r.URL.Path
			auth, ct, accept = r.Header.Get("Authorization"), r.Header.Get("Content-Type"), r.Header.Get("Accept")
			data, err := io.ReadAll(r.Body)
			if err != nil {
				t.Errorf("read body: %v", err)
			} else if err := json.Unmarshal(data, &gotBody); err != nil {
				t.Errorf("decode body: %v", err)
			}
			rawBody = append([]byte(nil), data...)
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"base_url":"https://example.com","results":[`+
				`"https://example.com/a",`+
				`{"url":"https://example.com/b","title":"B","description":"second"},`+
				`"",{"url":"  "},123,{"title":"no-url"},`+
				`" https://example.com/c "]}`)
		}))
		defer srv.Close()
		p := tavily.New(tavily.Config{APIKeys: []string{"tok-1"}, BaseURL: srv.URL, Client: srv.Client()})
		results, err := p.Map(context.Background(), provider.MapQuery{URL: targetURL})
		if err != nil {
			t.Fatalf("Map() error = %v", err)
		}
		if method != http.MethodPost || path != "/map" {
			t.Fatalf("request = %s %s, want POST /map", method, path)
		}
		if auth != "Bearer tok-1" || ct != "application/json" || accept != "application/json" {
			t.Fatalf("headers auth=%q ct=%q accept=%q", auth, ct, accept)
		}
		if gotBody.URL != targetURL || gotBody.Instructions != "" || gotBody.Limit != 50 ||
			gotBody.MaxDepth != 1 || gotBody.MaxBreadth != 20 {
			t.Fatalf("request body = %+v, want default map payload", gotBody)
		}
		if strings.Contains(string(rawBody), `"instructions"`) {
			t.Fatalf("raw body = %s, must omit instructions", rawBody)
		}
		want := []provider.MapResult{
			{URL: "https://example.com/a"},
			{URL: "https://example.com/b", Title: "B", Description: "second"},
			{URL: "https://example.com/c"},
		}
		if !reflect.DeepEqual(results, want) {
			t.Fatalf("results = %+v, want %+v", results, want)
		}
	})

	t.Run("instructions limit clamp and slicing", func(t *testing.T) {
		t.Parallel()
		tests := []struct {
			name             string
			query            provider.MapQuery
			wantInstructions string
			wantLimit        int
			wantURLs         []string
		}{
			{
				name:             "trims instructions and clamps max results",
				query:            provider.MapQuery{URL: targetURL, Query: " find pricing ", MaxResults: 500},
				wantInstructions: "find pricing",
				wantLimit:        100,
				wantURLs:         []string{"https://e.test/1", "https://e.test/2", "https://e.test/3"},
			},
			{
				name:      "explicit limit slices after skipping empties",
				query:     provider.MapQuery{URL: targetURL, MaxResults: 2},
				wantLimit: 2,
				wantURLs:  []string{"https://e.test/1", "https://e.test/2"},
			},
			{
				name:      "negative limit defaults to 50",
				query:     provider.MapQuery{URL: targetURL, MaxResults: -1},
				wantLimit: 50,
				wantURLs:  []string{"https://e.test/1", "https://e.test/2", "https://e.test/3"},
			},
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				var gotBody mapRequestBody
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					decodeRequest(t, r, &gotBody)
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, `{"results":["https://e.test/1","",`+
						`{"url":"https://e.test/2"},{"url":"https://e.test/3"}]}`)
				}))
				defer srv.Close()
				p := tavily.New(tavily.Config{APIKeys: []string{"tok-1"}, BaseURL: srv.URL, Client: srv.Client()})
				results, err := p.Map(context.Background(), tc.query)
				if err != nil {
					t.Fatalf("Map() error = %v", err)
				}
				if gotBody.URL != targetURL || gotBody.Instructions != tc.wantInstructions ||
					gotBody.Limit != tc.wantLimit || gotBody.MaxDepth != 1 || gotBody.MaxBreadth != 20 {
					t.Fatalf("request body = %+v", gotBody)
				}
				gotURLs := make([]string, 0, len(results))
				for _, result := range results {
					gotURLs = append(gotURLs, result.URL)
				}
				if !reflect.DeepEqual(gotURLs, tc.wantURLs) {
					t.Fatalf("result URLs = %v, want %v", gotURLs, tc.wantURLs)
				}
			})
		}
	})

	t.Run("error envelope returns HTTPError", func(t *testing.T) {
		t.Parallel()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"error":"bad map request"}`)
		}))
		defer srv.Close()
		p := tavily.New(tavily.Config{APIKeys: []string{"tok-1"}, BaseURL: srv.URL, Client: srv.Client()})
		_, err := p.Map(context.Background(), provider.MapQuery{URL: targetURL})
		var httpErr *provider.HTTPError
		if !errors.As(err, &httpErr) {
			t.Fatalf("error = %v, want *provider.HTTPError", err)
		}
		if httpErr.Provider != "tavily" || httpErr.Status != 0 || httpErr.Retryable || httpErr.Body != "bad map request" {
			t.Fatalf("HTTPError = %+v, want tavily status 0 body bad map request", *httpErr)
		}
	})

	t.Run("rate limit triggers team cooldown without rotating keys", func(t *testing.T) {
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
				_, _ = io.WriteString(w, "rate limited")
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"results":["https://e.test/ok"]}`)
		}))
		defer srv.Close()
		p := tavily.New(tavily.Config{APIKeys: []string{"tok-first", "tok-second"}, BaseURL: srv.URL, Client: srv.Client()})
		_, err := p.Map(context.Background(), provider.MapQuery{URL: targetURL})
		var httpErr *provider.HTTPError
		if !errors.As(err, &httpErr) {
			t.Fatalf("Map() error = %v, want *provider.HTTPError", err)
		}
		if httpErr.Provider != "tavily" || httpErr.Status != http.StatusTooManyRequests ||
			!httpErr.Retryable || httpErr.RetryAfter != 2*time.Second {
			t.Fatalf("HTTPError = %+v, want retryable tavily 429 with 2s default cooldown", *httpErr)
		}
		if !errors.Is(err, provider.ErrRateLimited) {
			t.Fatalf("errors.Is(err, ErrRateLimited) = false for %v", err)
		}
		if info := provider.ClassifyError(err); info.Code != provider.ErrorCodeRateLimited {
			t.Fatalf("classified error = %+v, want rate_limited", info)
		}
		mu.Lock()
		gotAuths := append([]string(nil), auths...)
		mu.Unlock()
		if wantAuths := []string{"Bearer tok-first"}; !reflect.DeepEqual(gotAuths, wantAuths) {
			t.Fatalf("Authorization sequence = %v, want %v (team cooldown must stop key rotation)", gotAuths, wantAuths)
		}
		if got := p.AvailableKeys(); got != 1 {
			t.Fatalf("AvailableKeys() = %d, want 1 (first key cooling, second ready)", got)
		}

		_, err = p.Map(context.Background(), provider.MapQuery{URL: targetURL})
		if !errors.As(err, &httpErr) {
			t.Fatalf("follow-up Map() error = %v, want *provider.HTTPError", err)
		}
		if httpErr.Status != http.StatusTooManyRequests || !httpErr.Retryable ||
			!strings.Contains(httpErr.Body, "provider team cooldown active") ||
			httpErr.RetryAfter <= 0 || httpErr.RetryAfter > 2*time.Second {
			t.Fatalf("follow-up HTTPError = %+v, want 429 team cooldown with RetryAfter in (0, 2s]", *httpErr)
		}
		mu.Lock()
		gotAuths = append([]string(nil), auths...)
		mu.Unlock()
		if len(gotAuths) != 1 {
			t.Fatalf("follow-up Authorization sequence = %v, want no additional upstream request", gotAuths)
		}
	})

	t.Run("500 server error still fails over to next key", func(t *testing.T) {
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
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = io.WriteString(w, "upstream down")
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"results":["https://e.test/ok"]}`)
		}))
		defer srv.Close()
		p := tavily.New(tavily.Config{APIKeys: []string{"tok-first", "tok-second"}, BaseURL: srv.URL, Client: srv.Client()})
		results, err := p.Map(context.Background(), provider.MapQuery{URL: targetURL})
		if err != nil {
			t.Fatalf("Map() error = %v", err)
		}
		if len(results) != 1 || results[0].URL != "https://e.test/ok" {
			t.Fatalf("results = %+v, want one result", results)
		}
		mu.Lock()
		gotAuths := append([]string(nil), auths...)
		mu.Unlock()
		wantAuths := []string{"Bearer tok-first", "Bearer tok-second"}
		if !reflect.DeepEqual(gotAuths, wantAuths) {
			t.Fatalf("Authorization sequence = %v, want %v", gotAuths, wantAuths)
		}
	})
}

func TestStatusAndCapabilities(t *testing.T) {
	t.Parallel()
	p := tavily.New(tavily.Config{APIKeys: []string{"k1", "k2"}})
	if p.Name() != "tavily" {
		t.Fatalf("Name() = %q, want tavily", p.Name())
	}
	caps := p.Capabilities()
	for _, want := range []provider.Capability{
		provider.CapSearch, provider.CapExtract, provider.CapAnswer, provider.CapNewsTopic,
	} {
		if !caps.Has(want) {
			t.Fatalf("Capabilities() missing %q: %v", want, caps)
		}
	}
	if caps.Has(provider.CapSocial) {
		t.Fatalf("Capabilities() unexpectedly has social: %v", caps)
	}
	if got := p.AvailableKeys(); got != 2 {
		t.Fatalf("AvailableKeys() = %d, want 2", got)
	}
	if got := p.CircuitState(); got != "closed" {
		t.Fatalf("CircuitState() = %q, want closed", got)
	}
}

func TestSearchRequestAndMapping(t *testing.T) {
	t.Parallel()

	t.Run("explicit options and mapping", func(t *testing.T) {
		t.Parallel()
		var (
			gotBody searchRequestBody
			gotAuth string
			gotCT   string
			gotAcc  string
			gotPath string
			gotMeth string
			done    = make(chan struct{})
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			defer close(done)
			gotMeth = r.Method
			gotPath = r.URL.Path
			gotAuth = r.Header.Get("Authorization")
			gotCT = r.Header.Get("Content-Type")
			gotAcc = r.Header.Get("Accept")
			data, err := io.ReadAll(r.Body)
			if err != nil {
				t.Errorf("read body: %v", err)
			} else if err := json.Unmarshal(data, &gotBody); err != nil {
				t.Errorf("decode body: %v", err)
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"answer":"synth answer","results":[`+
				`{"title":"Go","url":"https://go.test","content":"snippet text","raw_content":"raw text","score":0.75,"published_date":"2026-01-02"},`+
				`{"title":"No URL","url":"","content":"only snippet"}]}`)
		}))
		defer srv.Close()

		p := tavily.New(tavily.Config{
			APIKeys: []string{"tok-1"},
			BaseURL: srv.URL + "/",
			Client:  srv.Client(),
		})
		out, err := p.Search(context.Background(), provider.SearchQuery{
			Query:          "golang",
			MaxResults:     5,
			SearchDepth:    "advanced",
			TavilyTopic:    "news",
			IncludeAnswer:  true,
			IncludeContent: true,
			IncludeDomains: []string{"go.dev", "pkg.go.dev"},
			ExcludeDomains: []string{"spam.test"},
			Country:        "US",
			ExactMatch:     true,
			TimeRange:      "week",
			FromDate:       "2026-01-01",
			ToDate:         "2026-02-01",
		})
		if err != nil {
			t.Fatalf("Search() error = %v", err)
		}
		<-done
		if gotMeth != http.MethodPost || gotPath != "/search" {
			t.Fatalf("request = %s %s, want POST /search", gotMeth, gotPath)
		}
		if gotCT != "application/json" || gotAcc != "application/json" {
			t.Fatalf("headers Content-Type=%q Accept=%q", gotCT, gotAcc)
		}
		if gotAuth != "Bearer tok-1" {
			t.Fatalf("Authorization = %q, want Bearer tok-1", gotAuth)
		}
		if gotBody.APIKey != "" {
			t.Fatalf("api_key = %q, want omitted from body", gotBody.APIKey)
		}
		if gotBody.Query != "golang" || gotBody.MaxResults != 5 || gotBody.SearchDepth != "advanced" ||
			gotBody.Topic != "news" || !gotBody.IncludeAnswer || !gotBody.IncludeRawContent ||
			!gotBody.IncludePublishedDate ||
			!reflect.DeepEqual(gotBody.IncludeDomains, []string{"go.dev", "pkg.go.dev"}) ||
			!reflect.DeepEqual(gotBody.ExcludeDomains, []string{"spam.test"}) ||
			gotBody.Country != "" || !gotBody.ExactMatch || gotBody.TimeRange != "week" ||
			gotBody.StartDate != "2026-01-01" || gotBody.EndDate != "2026-02-01" ||
			gotBody.MaxAgeHours != nil {
			t.Fatalf("request body = %+v", gotBody)
		}
		if out.Answer != "synth answer" {
			t.Fatalf("Answer = %q, want synth answer", out.Answer)
		}
		if len(out.Results) != 2 {
			t.Fatalf("len(Results) = %d, want 2", len(out.Results))
		}
		first := out.Results[0]
		if first.Title != "Go" || first.URL != "https://go.test" || first.Snippet != "snippet text" ||
			first.Content != "raw text" || first.Published != "2026-01-02" || first.Score != 0.75 ||
			first.Provider != "tavily" || first.Source != "web" {
			t.Fatalf("result[0] = %+v", first)
		}
		if out.Results[1].Content != "" || out.Results[1].Snippet != "only snippet" {
			t.Fatalf("result[1] = %+v, want no content and snippet preserved", out.Results[1])
		}
		if len(out.Citations) != 1 || out.Citations[0].Title != "Go" || out.Citations[0].URL != "https://go.test" {
			t.Fatalf("Citations = %+v, want only non-empty URL citation", out.Citations)
		}
	})

	t.Run("defaults and raw content omitted when IncludeContent false", func(t *testing.T) {
		t.Parallel()
		var (
			gotBody searchRequestBody
			gotAuth string
			rawBody []byte
			done    = make(chan struct{})
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			defer close(done)
			gotAuth = r.Header.Get("Authorization")
			data, err := io.ReadAll(r.Body)
			if err != nil {
				t.Errorf("read body: %v", err)
			} else if err := json.Unmarshal(data, &gotBody); err != nil {
				t.Errorf("decode body: %v", err)
			}
			rawBody = append([]byte(nil), data...)
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"results":[{"title":"Go","url":"https://go.test","content":"snippet","raw_content":"raw should be dropped"}]}`)
		}))
		defer srv.Close()

		p := tavily.New(tavily.Config{
			APIKeys: []string{"tok-1"},
			BaseURL: srv.URL,
			Client:  srv.Client(),
		})
		out, err := p.Search(context.Background(), provider.SearchQuery{Query: "golang"})
		if err != nil {
			t.Fatalf("Search() error = %v", err)
		}
		<-done
		if gotAuth != "Bearer tok-1" {
			t.Fatalf("Authorization = %q, want Bearer tok-1", gotAuth)
		}
		if gotBody.APIKey != "" || gotBody.Query != "golang" || gotBody.MaxResults != 10 ||
			gotBody.SearchDepth != "basic" || gotBody.Topic != "general" ||
			gotBody.IncludeAnswer || gotBody.IncludeRawContent || !gotBody.IncludePublishedDate ||
			gotBody.Country != "" || gotBody.MaxAgeHours != nil {
			t.Fatalf("default request body = %+v", gotBody)
		}
		if strings.Contains(string(rawBody), "api_key") {
			t.Fatalf("raw body = %s, must omit api_key", rawBody)
		}
		if strings.Contains(string(rawBody), "max_age_hours") {
			t.Fatalf("raw body = %s, must omit max_age_hours without ForceFresh", rawBody)
		}
		if len(out.Results) != 1 || out.Results[0].Content != "" || out.Results[0].Snippet != "snippet" {
			t.Fatalf("Results = %+v, want raw_content dropped and snippet kept", out.Results)
		}
	})
}

func TestSearchMultiKeyFailoverAndNoKeyLeak(t *testing.T) {
	t.Parallel()

	t.Run("429 triggers team cooldown without rotating keys", func(t *testing.T) {
		t.Parallel()
		var (
			mu   sync.Mutex
			keys []string
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			keys = append(keys, r.Header.Get("Authorization"))
			n := len(keys)
			mu.Unlock()
			if n == 1 {
				w.Header().Set("Retry-After", "60")
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = io.WriteString(w, `{"detail":"rate limited"}`)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"results":[{"title":"T","url":"https://x.test","content":"c"}]}`)
		}))
		defer srv.Close()

		p := tavily.New(tavily.Config{
			APIKeys: []string{"tok-first", "tok-second"},
			BaseURL: srv.URL,
			Client:  srv.Client(),
		})
		_, err := p.Search(context.Background(), provider.SearchQuery{Query: "q"})
		var httpErr *provider.HTTPError
		if !errors.As(err, &httpErr) {
			t.Fatalf("Search() error = %v, want *provider.HTTPError", err)
		}
		if httpErr.Provider != "tavily" || httpErr.Status != http.StatusTooManyRequests ||
			!httpErr.Retryable || httpErr.RetryAfter != 60*time.Second {
			t.Fatalf("HTTPError = %+v, want retryable tavily 429 with RetryAfter 60s", *httpErr)
		}
		if !errors.Is(err, provider.ErrRateLimited) {
			t.Fatalf("errors.Is(err, ErrRateLimited) = false for %v", err)
		}
		if info := provider.ClassifyError(err); info.Code != provider.ErrorCodeRateLimited {
			t.Fatalf("classified error = %+v, want rate_limited", info)
		}
		mu.Lock()
		gotKeys := append([]string(nil), keys...)
		mu.Unlock()
		if want := []string{"Bearer tok-first"}; !reflect.DeepEqual(gotKeys, want) {
			t.Fatalf("Authorization sequence = %v, want %v (team cooldown must stop key rotation)", gotKeys, want)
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
			httpErr.RetryAfter <= 0 || httpErr.RetryAfter > 60*time.Second {
			t.Fatalf("follow-up HTTPError = %+v, want 429 team cooldown with RetryAfter in (0, 60s]", *httpErr)
		}
		mu.Lock()
		gotKeys = append([]string(nil), keys...)
		mu.Unlock()
		if len(gotKeys) != 1 {
			t.Fatalf("follow-up Authorization sequence = %v, want no additional upstream request", gotKeys)
		}
	})

	t.Run("401 and 500 still fail over to next key", func(t *testing.T) {
		t.Parallel()
		tests := []struct {
			name   string
			status int
			body   string
		}{
			{name: "401 unauthorized", status: http.StatusUnauthorized, body: "unauthorized"},
			{name: "500 server error", status: http.StatusInternalServerError, body: "upstream down"},
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				var (
					mu   sync.Mutex
					keys []string
				)
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					mu.Lock()
					keys = append(keys, r.Header.Get("Authorization"))
					n := len(keys)
					mu.Unlock()
					if n == 1 {
						w.WriteHeader(tc.status)
						_, _ = io.WriteString(w, tc.body)
						return
					}
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, `{"results":[{"title":"T","url":"https://x.test","content":"c"}]}`)
				}))
				defer srv.Close()

				p := tavily.New(tavily.Config{
					APIKeys: []string{"tok-first", "tok-second"},
					BaseURL: srv.URL,
					Client:  srv.Client(),
				})
				out, err := p.Search(context.Background(), provider.SearchQuery{Query: "q"})
				if err != nil {
					t.Fatalf("Search() error = %v", err)
				}
				if len(out.Results) != 1 || out.Results[0].URL != "https://x.test" {
					t.Fatalf("Results = %+v, want one x.test result", out.Results)
				}
				mu.Lock()
				gotKeys := append([]string(nil), keys...)
				mu.Unlock()
				if want := []string{"Bearer tok-first", "Bearer tok-second"}; !reflect.DeepEqual(gotKeys, want) {
					t.Fatalf("Authorization sequence = %v, want %v", gotKeys, want)
				}
				if got := p.AvailableKeys(); got != 1 {
					t.Fatalf("AvailableKeys() = %d, want 1 after first key rotation", got)
				}
			})
		}
	})

	t.Run("error does not leak key", func(t *testing.T) {
		t.Parallel()
		const secret = "tavily-secret-key"
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, "invalid credentials for "+secret)
		}))
		defer srv.Close()
		p := tavily.New(tavily.Config{
			APIKeys: []string{secret},
			BaseURL: srv.URL,
			Client:  srv.Client(),
		})
		_, err := p.Search(context.Background(), provider.SearchQuery{Query: "q"})
		if err == nil {
			t.Fatal("Search() error = nil, want error")
		}
		var httpErr *provider.HTTPError
		if !errors.As(err, &httpErr) || httpErr.Status != http.StatusUnauthorized {
			t.Fatalf("error = %v, want HTTPError 401", err)
		}
		if strings.Contains(err.Error(), secret) {
			t.Fatalf("error leaked API key: %v", err)
		}
		if !strings.Contains(err.Error(), "[redacted]") {
			t.Fatalf("error = %v, want redacted marker", err)
		}
	})
}

func TestExtractFormats(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		formats []string
		want    string
	}{
		{name: "default is markdown", formats: nil, want: "markdown"},
		{name: "markdown", formats: []string{"markdown"}, want: "markdown"},
		{name: "md alias trims and lowercases", formats: []string{" MD "}, want: "markdown"},
		{name: "text", formats: []string{"text"}, want: "text"},
		{name: "html maps to text", formats: []string{"html"}, want: "text"},
		{name: "unknown falls back to markdown", formats: []string{"pdf"}, want: "markdown"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var (
				gotBody extractRequestBody
				gotAuth string
				rawBody []byte
				done    = make(chan struct{})
			)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				defer close(done)
				if r.URL.Path != "/extract" || r.Method != http.MethodPost {
					t.Errorf("request = %s %s, want POST /extract", r.Method, r.URL.Path)
				}
				gotAuth = r.Header.Get("Authorization")
				data, err := io.ReadAll(r.Body)
				if err != nil {
					t.Errorf("read body: %v", err)
				} else if err := json.Unmarshal(data, &gotBody); err != nil {
					t.Errorf("decode body: %v", err)
				}
				rawBody = append([]byte(nil), data...)
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"results":[{"url":"https://x.test","raw_content":"ok"}]}`)
			}))
			defer srv.Close()

			p := tavily.New(tavily.Config{
				APIKeys: []string{"tok-1"},
				BaseURL: srv.URL,
				Client:  srv.Client(),
			})
			res, err := p.Extract(context.Background(), provider.ExtractQuery{
				URL:     "https://x.test",
				Formats: tc.formats,
			})
			if err != nil {
				t.Fatalf("Extract() error = %v", err)
			}
			<-done
			if gotAuth != "Bearer tok-1" {
				t.Fatalf("Authorization = %q, want Bearer tok-1", gotAuth)
			}
			if gotBody.APIKey != "" || gotBody.ExtractDepth != "basic" ||
				len(gotBody.URLs) != 1 || gotBody.URLs[0] != "https://x.test" ||
				gotBody.Format != tc.want {
				t.Fatalf("request body = %+v, want format %q", gotBody, tc.want)
			}
			if strings.Contains(string(rawBody), "api_key") {
				t.Fatalf("raw body = %s, must omit api_key", rawBody)
			}
			if res.Content != "ok" || res.Provider != "tavily" {
				t.Fatalf("Extract() = %+v", res)
			}
		})
	}
}

func TestExtractMappingAndTruncation(t *testing.T) {
	t.Parallel()
	const rawURL = "https://example.com/page"
	tests := []struct {
		name          string
		maxChars      int
		response      string
		wantURL       string
		wantTitle     string
		wantContent   string
		wantTruncated bool
	}{
		{
			name:     "markdown heading title and truncation",
			maxChars: 5,
			response: `{"results":[{"url":"https://final.example.com/page","raw_content":"# My Title\n\nabcdef"}]}`,
			wantURL:  "https://final.example.com/page", wantTitle: "My Title",
			wantContent: "# My", wantTruncated: true,
		},
		{
			name:     "content field fallback and URL fallback",
			maxChars: 100,
			response: `{"results":[{"url":"","content":"plain content"}]}`,
			wantURL:  rawURL, wantTitle: "", wantContent: "plain content", wantTruncated: false,
		},
		{
			name:     "exact length not truncated",
			maxChars: 6,
			response: `{"results":[{"url":"https://final.example.com/page","raw_content":"abcdef"}]}`,
			wantURL:  "https://final.example.com/page", wantTitle: "",
			wantContent: "abcdef", wantTruncated: false,
		},
		{
			name:     "default max chars 8000",
			maxChars: 0,
			response: `{"results":[{"url":"https://final.example.com/page","raw_content":"` + strings.Repeat("x", 8001) + `"}]}`,
			wantURL:  "https://final.example.com/page", wantTitle: "",
			wantContent: strings.Repeat("x", 8000), wantTruncated: true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var (
				gotBody extractRequestBody
				gotAuth string
				done    = make(chan struct{})
			)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				defer close(done)
				gotAuth = r.Header.Get("Authorization")
				data, err := io.ReadAll(r.Body)
				if err != nil {
					t.Errorf("read body: %v", err)
				} else if err := json.Unmarshal(data, &gotBody); err != nil {
					t.Errorf("decode body: %v", err)
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, tc.response)
			}))
			defer srv.Close()

			p := tavily.New(tavily.Config{
				APIKeys: []string{"tok-1"},
				BaseURL: srv.URL,
				Client:  srv.Client(),
			})
			res, err := p.Extract(context.Background(), provider.ExtractQuery{URL: rawURL, MaxChars: tc.maxChars})
			if err != nil {
				t.Fatalf("Extract() error = %v", err)
			}
			<-done
			if gotAuth != "Bearer tok-1" {
				t.Fatalf("Authorization = %q, want Bearer tok-1", gotAuth)
			}
			if gotBody.APIKey != "" || gotBody.Format != "markdown" || gotBody.ExtractDepth != "basic" ||
				len(gotBody.URLs) != 1 || gotBody.URLs[0] != rawURL {
				t.Fatalf("request body = %+v", gotBody)
			}
			if res.URL != tc.wantURL || res.Title != tc.wantTitle || res.Content != tc.wantContent ||
				res.Truncated != tc.wantTruncated || res.Provider != "tavily" {
				t.Fatalf("Extract() = %+v, want url=%q title=%q content len=%d truncated=%v",
					res, tc.wantURL, tc.wantTitle, len(tc.wantContent), tc.wantTruncated)
			}
		})
	}
}

func TestExtract429TriggersTeamCooldown(t *testing.T) {
	t.Parallel()
	var (
		mu   sync.Mutex
		keys []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		keys = append(keys, r.Header.Get("Authorization"))
		n := len(keys)
		mu.Unlock()
		if n == 1 {
			w.Header().Set("Retry-After", "60")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, "rate limited")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"results":[{"url":"https://x.test","raw_content":"ok content"}]}`)
	}))
	defer srv.Close()

	p := tavily.New(tavily.Config{
		APIKeys: []string{"tok-first", "tok-second"},
		BaseURL: srv.URL,
		Client:  srv.Client(),
	})
	_, err := p.Extract(context.Background(), provider.ExtractQuery{URL: "https://x.test", MaxChars: 100})
	var httpErr *provider.HTTPError
	if !errors.As(err, &httpErr) {
		t.Fatalf("Extract() error = %v, want *provider.HTTPError", err)
	}
	if httpErr.Provider != "tavily" || httpErr.Status != http.StatusTooManyRequests ||
		!httpErr.Retryable || httpErr.RetryAfter != 60*time.Second {
		t.Fatalf("HTTPError = %+v, want retryable tavily 429 with RetryAfter 60s", *httpErr)
	}
	if !errors.Is(err, provider.ErrRateLimited) {
		t.Fatalf("errors.Is(err, ErrRateLimited) = false for %v", err)
	}
	mu.Lock()
	gotKeys := append([]string(nil), keys...)
	mu.Unlock()
	if want := []string{"Bearer tok-first"}; !reflect.DeepEqual(gotKeys, want) {
		t.Fatalf("Authorization sequence = %v, want %v (team cooldown must stop key rotation)", gotKeys, want)
	}
	if got := p.AvailableKeys(); got != 1 {
		t.Fatalf("AvailableKeys() = %d, want 1 (first key cooling, second ready)", got)
	}

	_, err = p.Extract(context.Background(), provider.ExtractQuery{URL: "https://x.test", MaxChars: 100})
	if !errors.As(err, &httpErr) {
		t.Fatalf("follow-up Extract() error = %v, want *provider.HTTPError", err)
	}
	if httpErr.Status != http.StatusTooManyRequests || !httpErr.Retryable ||
		!strings.Contains(httpErr.Body, "provider team cooldown active") ||
		httpErr.RetryAfter <= 0 || httpErr.RetryAfter > 60*time.Second {
		t.Fatalf("follow-up HTTPError = %+v, want 429 team cooldown with RetryAfter in (0, 60s]", *httpErr)
	}
	mu.Lock()
	gotKeys = append([]string(nil), keys...)
	mu.Unlock()
	if len(gotKeys) != 1 {
		t.Fatalf("follow-up Authorization sequence = %v, want no additional upstream request", gotKeys)
	}
}

func TestExtractMultiKeyFailoverOn500(t *testing.T) {
	t.Parallel()
	var (
		mu   sync.Mutex
		keys []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		keys = append(keys, r.Header.Get("Authorization"))
		n := len(keys)
		mu.Unlock()
		if n == 1 {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, "upstream down")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"results":[{"url":"https://x.test","raw_content":"ok content"}]}`)
	}))
	defer srv.Close()

	p := tavily.New(tavily.Config{
		APIKeys: []string{"tok-first", "tok-second"},
		BaseURL: srv.URL,
		Client:  srv.Client(),
	})
	res, err := p.Extract(context.Background(), provider.ExtractQuery{URL: "https://x.test", MaxChars: 100})
	if err != nil {
		t.Fatalf("Extract() error = %v", err)
	}
	if res.Content != "ok content" || res.Provider != "tavily" {
		t.Fatalf("Extract() = %+v", res)
	}
	mu.Lock()
	gotKeys := append([]string(nil), keys...)
	mu.Unlock()
	if !reflect.DeepEqual(gotKeys, []string{"Bearer tok-first", "Bearer tok-second"}) {
		t.Fatalf("Authorization sequence = %v, want [Bearer tok-first Bearer tok-second]", gotKeys)
	}
	if got := p.AvailableKeys(); got != 1 {
		t.Fatalf("AvailableKeys() = %d, want 1 after first key rotation", got)
	}
}

func TestExtractErrorsAndRedaction(t *testing.T) {
	t.Parallel()
	const secret = "tok-secret-123"
	tests := []struct {
		name      string
		response  string
		wantBody  string
		wantNotIn string
	}{
		{
			name:      "failed results redacts key",
			response:  `{"results":[],"failed_results":[{"url":"https://x.test","error":"rejected key tok-secret-123"}]}`,
			wantBody:  "rejected key [redacted]",
			wantNotIn: secret,
		},
		{
			name:     "no results and no failures",
			response: `{"results":[]}`,
			wantBody: "no results",
		},
		{
			name:     "empty raw content",
			response: `{"results":[{"url":"https://x.test","raw_content":"  \n\t "}]}`,
			wantBody: "empty content",
		},
		{
			name:     "failed result with blank error falls back",
			response: `{"results":[],"failed_results":[{"url":"https://x.test","error":"   "}]}`,
			wantBody: "no results",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, tc.response)
			}))
			defer srv.Close()

			p := tavily.New(tavily.Config{
				APIKeys: []string{secret},
				BaseURL: srv.URL,
				Client:  srv.Client(),
			})
			_, err := p.Extract(context.Background(), provider.ExtractQuery{URL: "https://x.test", MaxChars: 100})
			if err == nil {
				t.Fatal("Extract() error = nil, want error")
			}
			var httpErr *provider.HTTPError
			if !errors.As(err, &httpErr) {
				t.Fatalf("error = %v, want *provider.HTTPError", err)
			}
			if httpErr.Provider != "tavily" || httpErr.Status != 0 || httpErr.Body != tc.wantBody {
				t.Fatalf("HTTPError = %+v, want provider tavily status 0 body %q", *httpErr, tc.wantBody)
			}
			if tc.wantNotIn != "" && strings.Contains(err.Error(), tc.wantNotIn) {
				t.Fatalf("error leaked API key: %v", err)
			}
		})
	}
}

func TestSearchCountryNormalization(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		topic   string
		country string
		want    string
	}{
		{name: "US code for general topic", topic: "general", country: "US", want: "united states"},
		{name: "full name for general topic", topic: "general", country: "united states", want: "united states"},
		{name: "default topic general normalizes code", country: "US", want: "united states"},
		{name: "trims and lowercases code", topic: "general", country: "  us  ", want: "united states"},
		{name: "news topic omits country", topic: "news", country: "US", want: ""},
		{name: "finance topic omits country", topic: "finance", country: "US", want: ""},
		{name: "unknown code omitted", topic: "general", country: "ZZ", want: ""},
		{name: "empty country omitted", topic: "general", country: "", want: ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var (
				gotBody searchRequestBody
				rawBody []byte
				done    = make(chan struct{})
			)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				defer close(done)
				data, err := io.ReadAll(r.Body)
				if err != nil {
					t.Errorf("read body: %v", err)
				} else if err := json.Unmarshal(data, &gotBody); err != nil {
					t.Errorf("decode body: %v", err)
				}
				rawBody = append([]byte(nil), data...)
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"results":[]}`)
			}))
			defer srv.Close()

			p := tavily.New(tavily.Config{
				APIKeys: []string{"tok-1"},
				BaseURL: srv.URL,
				Client:  srv.Client(),
			})
			if _, err := p.Search(context.Background(), provider.SearchQuery{
				Query:       "q",
				TavilyTopic: tc.topic,
				Country:     tc.country,
			}); err != nil {
				t.Fatalf("Search() error = %v", err)
			}
			<-done
			if gotBody.Country != tc.want {
				t.Fatalf("country = %q, want %q (body %+v)", gotBody.Country, tc.want, gotBody)
			}
			if tc.want == "" {
				if strings.Contains(string(rawBody), `"country"`) {
					t.Fatalf("raw body = %s, must omit country", rawBody)
				}
			} else if !strings.Contains(string(rawBody), `"country":"`+tc.want+`"`) {
				t.Fatalf("raw body = %s, want country %q", rawBody, tc.want)
			}
		})
	}
}

func TestSearchForceFreshMaxAgeHours(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		forceFresh bool
		wantSent   bool
	}{
		{name: "false omits max_age_hours", forceFresh: false, wantSent: false},
		{name: "true sends max_age_hours zero", forceFresh: true, wantSent: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var (
				gotBody searchRequestBody
				rawBody []byte
				done    = make(chan struct{})
			)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				defer close(done)
				data, err := io.ReadAll(r.Body)
				if err != nil {
					t.Errorf("read body: %v", err)
				} else if err := json.Unmarshal(data, &gotBody); err != nil {
					t.Errorf("decode body: %v", err)
				}
				rawBody = append([]byte(nil), data...)
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"results":[]}`)
			}))
			defer srv.Close()

			p := tavily.New(tavily.Config{
				APIKeys: []string{"tok-1"},
				BaseURL: srv.URL,
				Client:  srv.Client(),
			})
			if _, err := p.Search(context.Background(), provider.SearchQuery{
				Query:      "q",
				ForceFresh: tc.forceFresh,
			}); err != nil {
				t.Fatalf("Search() error = %v", err)
			}
			<-done
			if tc.wantSent {
				if gotBody.MaxAgeHours == nil || *gotBody.MaxAgeHours != 0 {
					t.Fatalf("max_age_hours = %v, want pointer to 0", gotBody.MaxAgeHours)
				}
				if !strings.Contains(string(rawBody), `"max_age_hours":0`) {
					t.Fatalf("raw body = %s, want max_age_hours 0", rawBody)
				}
				return
			}
			if gotBody.MaxAgeHours != nil {
				t.Fatalf("max_age_hours = %d, want omitted", *gotBody.MaxAgeHours)
			}
			if strings.Contains(string(rawBody), "max_age_hours") {
				t.Fatalf("raw body = %s, must omit max_age_hours", rawBody)
			}
		})
	}
}

func TestSearchDateValidation(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		from      string
		to        string
		wantStart string
		wantEnd   string
	}{
		{name: "valid dates preserved", from: "2026-01-01", to: "2026-02-01", wantStart: "2026-01-01", wantEnd: "2026-02-01"},
		{name: "invalid dates omitted", from: "2026-13-40", to: "not-a-date", wantStart: "", wantEnd: ""},
		{name: "mixed valid start invalid end", from: "2026-01-01", to: "2026-02-30", wantStart: "2026-01-01", wantEnd: ""},
		{name: "valid dates trimmed", from: " 2026-01-01 ", to: "\t2026-02-01\n", wantStart: "2026-01-01", wantEnd: "2026-02-01"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var (
				gotBody searchRequestBody
				rawBody []byte
				done    = make(chan struct{})
			)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				defer close(done)
				data, err := io.ReadAll(r.Body)
				if err != nil {
					t.Errorf("read body: %v", err)
				} else if err := json.Unmarshal(data, &gotBody); err != nil {
					t.Errorf("decode body: %v", err)
				}
				rawBody = append([]byte(nil), data...)
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"results":[]}`)
			}))
			defer srv.Close()

			p := tavily.New(tavily.Config{
				APIKeys: []string{"tok-1"},
				BaseURL: srv.URL,
				Client:  srv.Client(),
			})
			if _, err := p.Search(context.Background(), provider.SearchQuery{
				Query:    "q",
				FromDate: tc.from,
				ToDate:   tc.to,
			}); err != nil {
				t.Fatalf("Search() error = %v", err)
			}
			<-done
			if gotBody.StartDate != tc.wantStart || gotBody.EndDate != tc.wantEnd {
				t.Fatalf("start_date=%q end_date=%q, want %q/%q", gotBody.StartDate, gotBody.EndDate, tc.wantStart, tc.wantEnd)
			}
			if tc.wantStart == "" && strings.Contains(string(rawBody), `"start_date"`) {
				t.Fatalf("raw body = %s, must omit start_date", rawBody)
			}
			if tc.wantStart != "" && !strings.Contains(string(rawBody), `"start_date":"`+tc.wantStart+`"`) {
				t.Fatalf("raw body = %s, want start_date %q", rawBody, tc.wantStart)
			}
			if tc.wantEnd == "" && strings.Contains(string(rawBody), `"end_date"`) {
				t.Fatalf("raw body = %s, must omit end_date", rawBody)
			}
			if tc.wantEnd != "" && !strings.Contains(string(rawBody), `"end_date":"`+tc.wantEnd+`"`) {
				t.Fatalf("raw body = %s, want end_date %q", rawBody, tc.wantEnd)
			}
		})
	}
}

func TestSearch434CapacityFailover(t *testing.T) {
	t.Parallel()

	t.Run("two keys 434 triggers team cooldown without failure strikes", func(t *testing.T) {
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
				w.WriteHeader(434)
				_, _ = io.WriteString(w, `{"detail":"capacity exhausted"}`)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"results":[{"title":"T","url":"https://t.test","content":"ok"}]}`)
		}))
		defer srv.Close()

		pool := keypool.New([]string{"tok-first", "tok-second"})
		p := tavily.New(tavily.Config{
			Keys:    pool,
			BaseURL: srv.URL,
			Client:  srv.Client(),
		})
		_, err := p.Search(context.Background(), provider.SearchQuery{Query: "q"})
		var httpErr *provider.HTTPError
		if !errors.As(err, &httpErr) {
			t.Fatalf("Search() error = %v, want *provider.HTTPError", err)
		}
		if httpErr.Provider != "tavily" || httpErr.Status != 434 || !httpErr.Retryable ||
			httpErr.RetryAfter != 5*time.Second {
			t.Fatalf("HTTPError = %+v, want retryable tavily 434 with 5s cooldown", *httpErr)
		}
		if !errors.Is(err, provider.ErrRateLimited) {
			t.Fatalf("errors.Is(err, ErrRateLimited) = false for %v", err)
		}
		if info := provider.ClassifyError(err); info.Code != provider.ErrorCodeRateLimited {
			t.Fatalf("classified error = %+v, want rate_limited", info)
		}
		mu.Lock()
		gotAuths := append([]string(nil), auths...)
		mu.Unlock()
		if want := []string{"Bearer tok-first"}; !reflect.DeepEqual(gotAuths, want) {
			t.Fatalf("Authorization sequence = %v, want %v (team cooldown must stop key rotation)", gotAuths, want)
		}
		if got := pool.Failures(0); got != 0 {
			t.Fatalf("Failures(0) = %d, want 0 after 434 capacity error", got)
		}
		if got := pool.Failures(1); got != 0 {
			t.Fatalf("Failures(1) = %d, want 0", got)
		}
		if got := pool.Available(); got != 1 {
			t.Fatalf("Available() = %d, want 1 (first key cooling, second ready)", got)
		}

		_, err = p.Search(context.Background(), provider.SearchQuery{Query: "q"})
		if !errors.As(err, &httpErr) {
			t.Fatalf("follow-up Search() error = %v, want *provider.HTTPError", err)
		}
		if httpErr.Status != http.StatusTooManyRequests || !httpErr.Retryable ||
			!strings.Contains(httpErr.Body, "provider team cooldown active") ||
			httpErr.RetryAfter <= 0 || httpErr.RetryAfter > 5*time.Second {
			t.Fatalf("follow-up HTTPError = %+v, want 429 team cooldown with RetryAfter in (0, 5s]", *httpErr)
		}
		mu.Lock()
		gotAuths = append([]string(nil), auths...)
		mu.Unlock()
		if len(gotAuths) != 1 {
			t.Fatalf("follow-up Authorization sequence = %v, want no additional upstream request", gotAuths)
		}
	})

	t.Run("single key 434 is retryable with 5s cooldown and no failure strike", func(t *testing.T) {
		t.Parallel()
		var requests int
		var mu sync.Mutex
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			requests++
			mu.Unlock()
			w.WriteHeader(434)
			_, _ = io.WriteString(w, `{"detail":"capacity exhausted"}`)
		}))
		defer srv.Close()

		pool := keypool.New([]string{"tok-only"})
		p := tavily.New(tavily.Config{
			Keys:    pool,
			BaseURL: srv.URL,
			Client:  srv.Client(),
		})
		_, err := p.Search(context.Background(), provider.SearchQuery{Query: "q"})
		var httpErr *provider.HTTPError
		if !errors.As(err, &httpErr) {
			t.Fatalf("error = %v, want *provider.HTTPError", err)
		}
		if httpErr.Provider != "tavily" || httpErr.Status != 434 || !httpErr.Retryable {
			t.Fatalf("HTTPError = %+v, want retryable tavily 434", *httpErr)
		}
		if httpErr.RetryAfter != 5*time.Second {
			t.Fatalf("HTTPError.RetryAfter = %v, want 5s", httpErr.RetryAfter)
		}
		mu.Lock()
		gotRequests := requests
		mu.Unlock()
		if gotRequests != 1 {
			t.Fatalf("server requests = %d, want 1", gotRequests)
		}
		if got := pool.Failures(0); got != 0 {
			t.Fatalf("Failures(0) = %d, want 0", got)
		}
		if got := p.AvailableKeys(); got != 0 {
			t.Fatalf("AvailableKeys() = %d, want 0 while cooling", got)
		}
		wait := pool.RetryAfter()
		if wait <= 0 || wait > 5*time.Second {
			t.Fatalf("RetryAfter() = %v, want in (0, 5s]", wait)
		}
	})
}

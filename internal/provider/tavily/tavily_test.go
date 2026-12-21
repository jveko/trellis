package tavily_test

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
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
		URL           string `json:"url"`
		Instructions  string `json:"instructions"`
		MaxDepth      int    `json:"max_depth"`
		MaxBreadth    int    `json:"max_breadth"`
		Limit         int    `json:"limit"`
		AllowExternal bool   `json:"allow_external"`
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
			gotBody.MaxDepth != 1 || gotBody.MaxBreadth != 50 || gotBody.AllowExternal {
			t.Fatalf("request body = %+v, want default map payload with max_breadth scaled from limit and allow_external=false", gotBody)
		}
		if strings.Contains(string(rawBody), `"instructions"`) {
			t.Fatalf("raw body = %s, must omit instructions", rawBody)
		}
		if !strings.Contains(string(rawBody), `"allow_external":false`) {
			t.Fatalf("raw body = %s, want allow_external false", rawBody)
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

	t.Run("instructions limit breadth scaling and slicing", func(t *testing.T) {
		t.Parallel()
		tests := []struct {
			name             string
			query            provider.MapQuery
			wantInstructions string
			wantLimit        int
			wantBreadth      int
			wantURLs         []string
		}{
			{
				name:             "trims instructions and honors limit above 100",
				query:            provider.MapQuery{URL: targetURL, Query: " find pricing ", MaxResults: 500},
				wantInstructions: "find pricing",
				wantLimit:        500,
				wantBreadth:      500,
				wantURLs:         []string{"https://e.test/1", "https://e.test/2", "https://e.test/3"},
			},
			{
				name:        "breadth clamps at 500 for very large limit",
				query:       provider.MapQuery{URL: targetURL, MaxResults: 1200},
				wantLimit:   1200,
				wantBreadth: 500,
				wantURLs:    []string{"https://e.test/1", "https://e.test/2", "https://e.test/3"},
			},
			{
				name:        "explicit small limit slices and keeps minimum breadth 20",
				query:       provider.MapQuery{URL: targetURL, MaxResults: 2},
				wantLimit:   2,
				wantBreadth: 20,
				wantURLs:    []string{"https://e.test/1", "https://e.test/2"},
			},
			{
				name:        "negative limit defaults to 50 and scales breadth",
				query:       provider.MapQuery{URL: targetURL, MaxResults: -1},
				wantLimit:   50,
				wantBreadth: 50,
				wantURLs:    []string{"https://e.test/1", "https://e.test/2", "https://e.test/3"},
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
					gotBody.Limit != tc.wantLimit || gotBody.MaxDepth != 1 ||
					gotBody.MaxBreadth != tc.wantBreadth || gotBody.AllowExternal {
					t.Fatalf("request body = %+v, want limit=%d breadth=%d", gotBody, tc.wantLimit, tc.wantBreadth)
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

	t.Run("include subdomains never enables external domains", func(t *testing.T) {
		t.Parallel()
		var (
			gotBody mapRequestBody
			rawBody []byte
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			data, err := io.ReadAll(r.Body)
			if err != nil {
				t.Errorf("read body: %v", err)
			} else if err := json.Unmarshal(data, &gotBody); err != nil {
				t.Errorf("decode body: %v", err)
			}
			rawBody = data
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"results":["https://example.com/a"]}`)
		}))
		defer srv.Close()
		p := tavily.New(tavily.Config{APIKeys: []string{"tok-1"}, BaseURL: srv.URL, Client: srv.Client()})
		if _, err := p.Map(context.Background(), provider.MapQuery{URL: targetURL, IncludeSubdomains: true}); err != nil {
			t.Fatalf("Map() error = %v", err)
		}
		if gotBody.AllowExternal {
			t.Fatalf("allow_external = true, must remain false when IncludeSubdomains is set")
		}
		if !strings.Contains(string(rawBody), `"allow_external":false`) {
			t.Fatalf("raw body = %s, want explicit allow_external false", rawBody)
		}
	})

	t.Run("400 FastAPI detail envelope returns HTTPError", func(t *testing.T) {
		t.Parallel()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"detail":{"error":"[400] No starting url provided"}}`)
		}))
		defer srv.Close()
		p := tavily.New(tavily.Config{APIKeys: []string{"tok-1"}, BaseURL: srv.URL, Client: srv.Client()})
		_, err := p.Map(context.Background(), provider.MapQuery{URL: targetURL})
		var httpErr *provider.HTTPError
		if !errors.As(err, &httpErr) {
			t.Fatalf("error = %v, want *provider.HTTPError", err)
		}
		if httpErr.Provider != "tavily" || httpErr.Status != http.StatusBadRequest || httpErr.Retryable ||
			httpErr.Body != "[400] No starting url provided" {
			t.Fatalf("HTTPError = %+v, want tavily 400 body from FastAPI detail envelope", *httpErr)
		}
		if info := provider.ClassifyError(err); info.Code != provider.ErrorCodeInvalidRequest || info.Retryable {
			t.Fatalf("classified error = %+v, want non-retryable invalid_request", info)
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
		provider.CapSearch, provider.CapExtract, provider.CapMap, provider.CapAnswer, provider.CapNewsTopic,
	} {
		if !caps.Has(want) {
			t.Fatalf("Capabilities() missing %q: %v", want, caps)
		}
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

func TestSearchDepthTopicAndMaxResultsValidation(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		depth      string
		topic      string
		maxResults int
		wantDepth  string
		wantTopic  string
		wantMax    int
	}{
		{name: "defaults", wantDepth: "basic", wantTopic: "general", wantMax: 10},
		{name: "trims and lowercases valid depth", depth: " ADVANCED ", topic: " News ", wantDepth: "advanced", wantTopic: "news", wantMax: 10},
		{name: "fast depth", depth: "Fast", wantDepth: "fast", wantTopic: "general", wantMax: 10},
		{name: "ultra-fast depth", depth: "ULTRA-FAST", wantDepth: "ultra-fast", wantTopic: "general", wantMax: 10},
		{name: "invalid depth falls back to basic", depth: "deep", wantDepth: "basic", wantTopic: "general", wantMax: 10},
		{name: "invalid topic falls back to general", topic: "sports", wantDepth: "basic", wantTopic: "general", wantMax: 10},
		{name: "finance topic normalized", topic: "FINANCE", wantDepth: "basic", wantTopic: "finance", wantMax: 10},
		{name: "negative max defaults", maxResults: -5, wantDepth: "basic", wantTopic: "general", wantMax: 10},
		{name: "within max preserved", maxResults: 7, wantDepth: "basic", wantTopic: "general", wantMax: 7},
		{name: "at max preserved", maxResults: 20, wantDepth: "basic", wantTopic: "general", wantMax: 20},
		{name: "above max clamped", maxResults: 100, wantDepth: "basic", wantTopic: "general", wantMax: 20},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var gotBody searchRequestBody
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				decodeRequest(t, r, &gotBody)
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"results":[]}`)
			}))
			defer srv.Close()
			p := tavily.New(tavily.Config{APIKeys: []string{"tok-1"}, BaseURL: srv.URL, Client: srv.Client()})
			if _, err := p.Search(context.Background(), provider.SearchQuery{
				Query:       "q",
				SearchDepth: tc.depth,
				TavilyTopic: tc.topic,
				MaxResults:  tc.maxResults,
			}); err != nil {
				t.Fatalf("Search() error = %v", err)
			}
			if gotBody.SearchDepth != tc.wantDepth || gotBody.Topic != tc.wantTopic || gotBody.MaxResults != tc.wantMax {
				t.Fatalf("depth=%q topic=%q max_results=%d, want %q/%q/%d",
					gotBody.SearchDepth, gotBody.Topic, gotBody.MaxResults,
					tc.wantDepth, tc.wantTopic, tc.wantMax)
			}
		})
	}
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
			name          string
			status        int
			body          string
			wantAvailable int
		}{
			{name: "401 unauthorized", status: http.StatusUnauthorized, body: "unauthorized", wantAvailable: 1},
			{name: "500 server error", status: http.StatusInternalServerError, body: "upstream down", wantAvailable: 2},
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
				if got := p.AvailableKeys(); got != tc.wantAvailable {
					t.Fatalf("AvailableKeys() = %d, want %d after first key rotation", got, tc.wantAvailable)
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
		{name: "unsupported html falls back to markdown", formats: []string{"html"}, want: "markdown"},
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
			name:     "raw content and URL fallback",
			maxChars: 100,
			response: `{"results":[{"url":"","raw_content":"plain content"}]}`,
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
	if got := p.AvailableKeys(); got != 2 {
		t.Fatalf("AvailableKeys() = %d, want 2 (5xx does not strike keys)", got)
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
		wantCode  provider.ErrorCode
	}{
		{
			name:      "failed results redacts key and is no content",
			response:  `{"results":[],"failed_results":[{"url":"https://x.test","error":"rejected key tok-secret-123"}]}`,
			wantBody:  "no usable content: rejected key [redacted]",
			wantNotIn: secret,
			wantCode:  provider.ErrorCodeNoContent,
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
		{
			name:      "failed result skips blank error and redacts next",
			response:  `{"results":[],"failed_results":[{"url":"https://x.test","error":"   "},{"url":"https://y.test","error":"rejected key tok-secret-123"}]}`,
			wantBody:  "no usable content: rejected key [redacted]",
			wantNotIn: secret,
			wantCode:  provider.ErrorCodeNoContent,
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
			if tc.wantCode != "" {
				if info := provider.ClassifyError(err); info.Code != tc.wantCode || info.Retryable {
					t.Fatalf("classified error = %+v, want non-retryable %q", info, tc.wantCode)
				}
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
		{name: "UK maps to united kingdom", topic: "general", country: "UK", want: "united kingdom"},
		{name: "CZ code maps to czech republic", topic: "general", country: "CZ", want: "czech republic"},
		{name: "czechia name maps to czech republic", topic: "general", country: "czechia", want: "czech republic"},
		{name: "czech republic name accepted", topic: "general", country: "Czech Republic", want: "czech republic"},
		{name: "Serbia code maps to serbia", topic: "general", country: "RS", want: "serbia"},
		{name: "Serbia name maps to serbia", topic: "general", country: "Serbia", want: "serbia"},
		{name: "Morocco code maps to morocco", topic: "general", country: "MA", want: "morocco"},
		{name: "Morocco name maps to morocco", topic: "general", country: "Morocco", want: "morocco"},
		{name: "Algeria name maps to algeria", topic: "general", country: "Algeria", want: "algeria"},
		{name: "Oman code maps to oman", topic: "general", country: "OM", want: "oman"},
		{name: "Afghanistan name maps to afghanistan", topic: "general", country: "Afghanistan", want: "afghanistan"},
		{name: "multi-word name maps", topic: "general", country: "  Bosnia   and Herzegovina ", want: "bosnia and herzegovina"},
		{name: "Cape Verde code maps to cape verde", topic: "general", country: "CV", want: "cape verde"},
		{name: "South Sudan code maps to south sudan", topic: "general", country: "SS", want: "south sudan"},
		{name: "HK code omitted", topic: "general", country: "HK", want: ""},
		{name: "hong kong name omitted", topic: "general", country: "hong kong", want: ""},
		{name: "ISO country absent from Tavily enum omitted", topic: "general", country: "AG", want: ""},
		{name: "ISO name absent from Tavily enum omitted", topic: "general", country: "Antigua and Barbuda", want: ""},
		{name: "Vatican City omitted", topic: "general", country: "Vatican City", want: ""},
		{name: "news topic omits country", topic: "news", country: "US", want: ""},
		{name: "finance topic omits country", topic: "finance", country: "US", want: ""},
		{name: "normalized general topic keeps country", topic: " General ", country: "US", want: "united states"},
		{name: "normalized news topic omits country", topic: " News ", country: "US", want: ""},
		{name: "unknown code omitted", topic: "general", country: "ZZ", want: ""},
		{name: "unknown multi-char name omitted", topic: "general", country: "Atlantis", want: ""},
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

func TestSearchTimeRangeNormalization(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		input string
		want  string
	}{
		{name: "day", input: "day", want: "day"},
		{name: "d alias", input: "d", want: "day"},
		{name: "D alias trims and lowercases", input: " D ", want: "day"},
		{name: "week", input: " WEEK ", want: "week"},
		{name: "w alias", input: "w", want: "week"},
		{name: "month", input: "Month", want: "month"},
		{name: "m alias", input: "m", want: "month"},
		{name: "year", input: "year", want: "year"},
		{name: "y alias", input: "y", want: "year"},
		{name: "invalid dropped", input: "decade", want: ""},
		{name: "empty dropped", input: "  ", want: ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var (
				gotBody searchRequestBody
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
				_, _ = io.WriteString(w, `{"results":[]}`)
			}))
			defer srv.Close()
			p := tavily.New(tavily.Config{APIKeys: []string{"tok-1"}, BaseURL: srv.URL, Client: srv.Client()})
			if _, err := p.Search(context.Background(), provider.SearchQuery{
				Query:     "q",
				TimeRange: tc.input,
			}); err != nil {
				t.Fatalf("Search() error = %v", err)
			}
			if gotBody.TimeRange != tc.want {
				t.Fatalf("time_range = %q, want %q", gotBody.TimeRange, tc.want)
			}
			if tc.want == "" {
				if strings.Contains(string(rawBody), `"time_range"`) {
					t.Fatalf("raw body = %s, must omit time_range", rawBody)
				}
			} else if !strings.Contains(string(rawBody), `"time_range":"`+tc.want+`"`) {
				t.Fatalf("raw body = %s, want time_range %q", rawBody, tc.want)
			}
		})
	}
}

func TestSearchDomainNormalizationAndLimits(t *testing.T) {
	t.Parallel()

	t.Run("normalizes dedupes and removes overlaps", func(t *testing.T) {
		t.Parallel()
		var gotBody searchRequestBody
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			decodeRequest(t, r, &gotBody)
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"results":[]}`)
		}))
		defer srv.Close()
		p := tavily.New(tavily.Config{APIKeys: []string{"tok-1"}, BaseURL: srv.URL, Client: srv.Client()})
		if _, err := p.Search(context.Background(), provider.SearchQuery{
			Query: "q",
			IncludeDomains: []string{
				" Example.COM ", "https://go.dev/path?q=1", "example.com",
				"*.Sub.Example.org.", "keep.test", "drop.test", "",
			},
			ExcludeDomains: []string{
				"DROP.test.", "drop.test", "exclude.test", "https://exclude2.test/path",
			},
		}); err != nil {
			t.Fatalf("Search() error = %v", err)
		}
		wantInclude := []string{"example.com", "go.dev", "sub.example.org", "keep.test"}
		wantExclude := []string{"drop.test", "exclude.test", "exclude2.test"}
		if !reflect.DeepEqual(gotBody.IncludeDomains, wantInclude) {
			t.Fatalf("include_domains = %v, want %v", gotBody.IncludeDomains, wantInclude)
		}
		if !reflect.DeepEqual(gotBody.ExcludeDomains, wantExclude) {
			t.Fatalf("exclude_domains = %v, want %v", gotBody.ExcludeDomains, wantExclude)
		}
	})

	t.Run("clamps include and exclude counts", func(t *testing.T) {
		t.Parallel()
		var gotBody searchRequestBody
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			decodeRequest(t, r, &gotBody)
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"results":[]}`)
		}))
		defer srv.Close()
		include := make([]string, 350)
		for i := range include {
			include[i] = fmt.Sprintf("inc%d.test", i)
		}
		exclude := make([]string, 200)
		for i := range exclude {
			exclude[i] = fmt.Sprintf("exc%d.test", i)
		}
		p := tavily.New(tavily.Config{APIKeys: []string{"tok-1"}, BaseURL: srv.URL, Client: srv.Client()})
		if _, err := p.Search(context.Background(), provider.SearchQuery{
			Query:          "q",
			IncludeDomains: include,
			ExcludeDomains: exclude,
		}); err != nil {
			t.Fatalf("Search() error = %v", err)
		}
		if len(gotBody.IncludeDomains) != 300 || gotBody.IncludeDomains[0] != "inc0.test" ||
			gotBody.IncludeDomains[299] != "inc299.test" {
			t.Fatalf("include_domains len=%d first=%q last=%q, want 300 preserving order",
				len(gotBody.IncludeDomains), firstOrEmpty(gotBody.IncludeDomains), lastOrEmpty(gotBody.IncludeDomains))
		}
		if len(gotBody.ExcludeDomains) != 150 || gotBody.ExcludeDomains[0] != "exc0.test" ||
			gotBody.ExcludeDomains[149] != "exc149.test" {
			t.Fatalf("exclude_domains len=%d first=%q last=%q, want 150 preserving order",
				len(gotBody.ExcludeDomains), firstOrEmpty(gotBody.ExcludeDomains), lastOrEmpty(gotBody.ExcludeDomains))
		}
	})
}

func firstOrEmpty(values []string) string {
	if len(values) == 0 {
		return ""
	}
	return values[0]
}

func lastOrEmpty(values []string) string {
	if len(values) == 0 {
		return ""
	}
	return values[len(values)-1]
}

func TestSearchPublishedDateNormalization(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"results":[`+
			`{"url":"https://a.test","published_date":"Fri, 02 Jan 2026 15:04:05 GMT"},`+
			`{"url":"https://b.test","published_date":"Sat, 03 Jan 2026 15:04:05 +0000"},`+
			`{"url":"https://c.test","published_date":"4 Jan 2026 15:04:05 GMT"},`+
			`{"url":"https://d.test","published_date":"2026-01-05"},`+
			`{"url":"https://e.test","published_date":"unknown date"}]}`)
	}))
	defer srv.Close()
	p := tavily.New(tavily.Config{APIKeys: []string{"tok-1"}, BaseURL: srv.URL, Client: srv.Client()})
	out, err := p.Search(context.Background(), provider.SearchQuery{Query: "q"})
	if err != nil {
		t.Fatalf("Search() error = %v", err)
	}
	want := []string{"2026-01-02", "2026-01-03", "2026-01-04", "2026-01-05", "unknown date"}
	if len(out.Results) != len(want) {
		t.Fatalf("len(Results) = %d, want %d", len(out.Results), len(want))
	}
	for i := range want {
		if out.Results[i].Published != want[i] {
			t.Fatalf("Results[%d].Published = %q, want %q", i, out.Results[i].Published, want[i])
		}
	}
}

func TestForbiddenDoesNotBurnKeyStrikes(t *testing.T) {
	t.Parallel()
	var requests int
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests++
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, `{"detail":"forbidden target"}`)
	}))
	defer srv.Close()
	pool := keypool.New([]string{"tok-1", "tok-2"})
	p := tavily.New(tavily.Config{Keys: pool, BaseURL: srv.URL, Client: srv.Client()})
	calls := []struct {
		name string
		run  func() error
	}{
		{name: "search", run: func() error { _, err := p.Search(context.Background(), provider.SearchQuery{Query: "q"}); return err }},
		{name: "extract", run: func() error {
			_, err := p.Extract(context.Background(), provider.ExtractQuery{URL: "https://x.test"})
			return err
		}},
		{name: "map", run: func() error {
			_, err := p.Map(context.Background(), provider.MapQuery{URL: "https://x.test"})
			return err
		}},
	}
	for _, call := range calls {
		err := call.run()
		var httpErr *provider.HTTPError
		if !errors.As(err, &httpErr) {
			t.Fatalf("%s error = %v, want *provider.HTTPError", call.name, err)
		}
		if httpErr.Provider != "tavily" || httpErr.Status != http.StatusForbidden || httpErr.Retryable {
			t.Fatalf("%s HTTPError = %+v, want non-retryable tavily 403", call.name, *httpErr)
		}
		if info := provider.ClassifyError(err); info.Code != provider.ErrorCodePermissionDenied {
			t.Fatalf("%s classified error = %+v, want permission_denied", call.name, info)
		}
	}
	mu.Lock()
	gotRequests := requests
	mu.Unlock()
	if gotRequests != len(calls) {
		t.Fatalf("server requests = %d, want %d (one per endpoint, no retries)", gotRequests, len(calls))
	}
	for i := range 2 {
		if got := pool.Failures(i); got != 0 {
			t.Fatalf("Failures(%d) = %d, want 0 after 403", i, got)
		}
	}
	if got := p.AvailableKeys(); got != 2 {
		t.Fatalf("AvailableKeys() = %d, want 2 after 403", got)
	}
}

func TestSearch434ForceFreshCacheFallback(t *testing.T) {
	t.Parallel()

	t.Run("retries once without max_age_hours and succeeds", func(t *testing.T) {
		t.Parallel()
		var (
			mu           sync.Mutex
			requests     int
			firstBody    searchRequestBody
			secondBody   searchRequestBody
			firstHasAge  bool
			secondHasAge bool
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var body searchRequestBody
			decodeRequest(t, r, &body)
			mu.Lock()
			requests++
			n := requests
			switch n {
			case 1:
				firstBody = body
				firstHasAge = body.MaxAgeHours != nil
			case 2:
				secondBody = body
				secondHasAge = body.MaxAgeHours != nil
			}
			mu.Unlock()
			if n == 1 {
				w.WriteHeader(434)
				_, _ = io.WriteString(w, `{"detail":"capacity exhausted"}`)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"results":[{"title":"Cached","url":"https://c.test","content":"cached"}]}`)
		}))
		defer srv.Close()
		pool := keypool.New([]string{"tok-1"})
		p := tavily.New(tavily.Config{Keys: pool, BaseURL: srv.URL, Client: srv.Client()})
		out, err := p.Search(context.Background(), provider.SearchQuery{Query: "q", ForceFresh: true})
		if err != nil {
			t.Fatalf("Search() error = %v, want cached fallback success", err)
		}
		if len(out.Results) != 1 || out.Results[0].Title != "Cached" {
			t.Fatalf("Results = %+v, want cached result", out.Results)
		}
		mu.Lock()
		gotRequests, gotFirstHasAge, gotSecondHasAge := requests, firstHasAge, secondHasAge
		gotFirst, gotSecond := firstBody, secondBody
		mu.Unlock()
		if gotRequests != 2 {
			t.Fatalf("server requests = %d, want 2", gotRequests)
		}
		if !gotFirstHasAge || gotFirst.MaxAgeHours == nil || *gotFirst.MaxAgeHours != 0 {
			t.Fatalf("first request max_age_hours = %v, want 0", gotFirst.MaxAgeHours)
		}
		if gotSecondHasAge {
			t.Fatalf("second request max_age_hours = %v, want omitted", *gotSecond.MaxAgeHours)
		}
		if got := pool.Failures(0); got != 0 {
			t.Fatalf("Failures(0) = %d, want 0", got)
		}
		if got := p.AvailableKeys(); got != 1 {
			t.Fatalf("AvailableKeys() = %d, want 1", got)
		}
	})

	t.Run("second 434 reports retryable capacity error", func(t *testing.T) {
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
		pool := keypool.New([]string{"tok-1"})
		p := tavily.New(tavily.Config{Keys: pool, BaseURL: srv.URL, Client: srv.Client()})
		_, err := p.Search(context.Background(), provider.SearchQuery{Query: "q", ForceFresh: true})
		var httpErr *provider.HTTPError
		if !errors.As(err, &httpErr) {
			t.Fatalf("error = %v, want *provider.HTTPError", err)
		}
		if httpErr.Status != 434 || !httpErr.Retryable {
			t.Fatalf("HTTPError = %+v, want retryable 434", *httpErr)
		}
		mu.Lock()
		gotRequests := requests
		mu.Unlock()
		if gotRequests != 2 {
			t.Fatalf("server requests = %d, want 2 (one forced, one cached fallback)", gotRequests)
		}
	})
}

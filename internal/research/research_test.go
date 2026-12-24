package research_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
	"unicode/utf8"

	"github.com/jveko/trellis/internal/cursor"
	"github.com/jveko/trellis/internal/extract"
	"github.com/jveko/trellis/internal/provider"
	"github.com/jveko/trellis/internal/research"
	"github.com/jveko/trellis/internal/search"
)

type stubSearcher struct {
	fn func(context.Context, search.Request) (*search.Response, error)

	mu    sync.Mutex
	calls []search.Request
}

func (s *stubSearcher) Search(ctx context.Context, req search.Request) (*search.Response, error) {
	s.mu.Lock()
	s.calls = append(s.calls, req)
	s.mu.Unlock()
	if s.fn != nil {
		return s.fn(ctx, req)
	}
	return &search.Response{
		Query:        req.Query,
		ProviderUsed: "tavily",
		Results:      []provider.SearchResult{},
	}, nil
}

func (s *stubSearcher) Calls() []search.Request {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]search.Request(nil), s.calls...)
}

type extractCall struct {
	url  string
	opts extract.ExtractOptions
}

type stubExtractor struct {
	fn func(context.Context, string, extract.ExtractOptions) (provider.ExtractResult, error)

	mu    sync.Mutex
	calls []extractCall
}

func goodScrapedContent(url string) string {
	return strings.Repeat("Scraped readable body content for "+url+". ", 4)
}

func (s *stubExtractor) ExtractOne(ctx context.Context, url string, opts extract.ExtractOptions) (provider.ExtractResult, error) {
	s.mu.Lock()
	s.calls = append(s.calls, extractCall{url: url, opts: opts})
	s.mu.Unlock()
	if s.fn != nil {
		return s.fn(ctx, url, opts)
	}
	return provider.ExtractResult{URL: url, Title: "Title for " + url, Content: goodScrapedContent(url)}, nil
}

func (s *stubExtractor) Calls() []extractCall {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]extractCall(nil), s.calls...)
}

func resultFor(url string) provider.SearchResult {
	return provider.SearchResult{
		Title:   "Title " + url,
		URL:     url,
		Snippet: "Snippet for " + url,
	}
}

func webResultsResponse(urls ...string) *search.Response {
	results := make([]provider.SearchResult, len(urls))
	for i, url := range urls {
		results[i] = resultFor(url)
	}
	return &search.Response{ProviderUsed: "tavily", Results: results}
}

func TestResearchValidationEmptyQuery(t *testing.T) {
	t.Parallel()
	searcher := &stubSearcher{}
	extractor := &stubExtractor{}
	agg := research.NewAggregator(searcher, extractor)
	for _, query := range []string{"", "   ", "\n\t"} {
		resp, err := agg.Research(context.Background(), research.Request{Query: query})
		if resp != nil {
			t.Fatalf("query %q response = %+v, want nil", query, resp)
		}
		if !errors.Is(err, research.ErrEmptyQuery) {
			t.Fatalf("query %q error = %v, want ErrEmptyQuery", query, err)
		}
	}
	if len(searcher.Calls()) != 0 {
		t.Fatalf("searcher calls = %d, want 0", len(searcher.Calls()))
	}
	if len(extractor.Calls()) != 0 {
		t.Fatalf("extractor calls = %d, want 0", len(extractor.Calls()))
	}
}

func TestResearchRejectsSocialMode(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		mode     string
		wantMode string
		wantMsg  string
	}{
		{name: "social", mode: "social", wantMode: "social", wantMsg: "social research is not available"},
		{name: "social uppercase", mode: " SOCIAL ", wantMode: "social", wantMsg: "social research is not available"},
		{name: "unknown mode", mode: "instant", wantMode: "instant", wantMsg: `unsupported research mode "instant"`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			searcher := &stubSearcher{}
			extractor := &stubExtractor{}
			agg := research.NewAggregator(searcher, extractor)
			resp, err := agg.Research(context.Background(), research.Request{Query: "q", Mode: tc.mode})
			if resp != nil {
				t.Fatalf("response = %+v, want nil", resp)
			}
			if !errors.Is(err, research.ErrUnsupportedMode) {
				t.Fatalf("error = %v, want ErrUnsupportedMode", err)
			}
			var modeErr *research.ModeError
			if !errors.As(err, &modeErr) || modeErr.Mode != tc.wantMode {
				t.Fatalf("error = %v, want *research.ModeError mode %q", err, tc.wantMode)
			}
			if !strings.Contains(err.Error(), tc.wantMsg) {
				t.Fatalf("error = %q, want message containing %q", err.Error(), tc.wantMsg)
			}
			if len(searcher.Calls()) != 0 || len(extractor.Calls()) != 0 {
				t.Fatalf("calls searcher=%d extractor=%d, want 0/0", len(searcher.Calls()), len(extractor.Calls()))
			}
		})
	}
}

func TestResearchRejectsInvalidStrategy(t *testing.T) {
	t.Parallel()
	cases := []string{"max", "maximum", "bogus", " MAX "}
	for _, strategy := range cases {
		t.Run(strategy, func(t *testing.T) {
			t.Parallel()
			searcher := &stubSearcher{}
			extractor := &stubExtractor{}
			agg := research.NewAggregator(searcher, extractor)
			resp, err := agg.Research(context.Background(), research.Request{Query: "q", Strategy: strategy})
			if resp != nil {
				t.Fatalf("response = %+v, want nil", resp)
			}
			if !errors.Is(err, research.ErrInvalidStrategy) {
				t.Fatalf("error = %v, want ErrInvalidStrategy", err)
			}
			var strategyErr *research.StrategyError
			wantStrategy := strings.ToLower(strings.TrimSpace(strategy))
			if !errors.As(err, &strategyErr) || strategyErr.Strategy != wantStrategy {
				t.Fatalf("error = %v, want *research.StrategyError strategy %q", err, wantStrategy)
			}
			if len(searcher.Calls()) != 0 || len(extractor.Calls()) != 0 {
				t.Fatalf("calls searcher=%d extractor=%d, want 0/0", len(searcher.Calls()), len(extractor.Calls()))
			}
		})
	}
}

func TestResearchRequestDefaultsAndPassThrough(t *testing.T) {
	t.Parallel()

	t.Run("defaults", func(t *testing.T) {
		t.Parallel()
		searcher := &stubSearcher{}
		extractor := &stubExtractor{}
		agg := research.NewAggregator(searcher, extractor)
		resp, err := agg.Research(context.Background(), research.Request{Query: "  trimmed query  "})
		if err != nil {
			t.Fatalf("Research() error = %v", err)
		}
		calls := searcher.Calls()
		if len(calls) != 1 {
			t.Fatalf("searcher calls = %d, want 1", len(calls))
		}
		req := calls[0]
		if req.Query != "trimmed query" || req.Mode != "web" || req.Intent != "auto" ||
			req.Strategy != "balanced" || req.MaxResults != 5 {
			t.Fatalf("web request = %+v", req)
		}
		if req.IncludeAnswer == nil || !*req.IncludeAnswer {
			t.Fatalf("IncludeAnswer = %v, want pointer to true", req.IncludeAnswer)
		}
		if len(req.IncludeDomains) != 0 || len(req.ExcludeDomains) != 0 ||
			req.FromDate != "" || req.ToDate != "" {
			t.Fatalf("web request had unexpected filters: %+v", req)
		}
		if resp.Query != "trimmed query" || len(resp.WebResults) != 0 ||
			len(resp.ScrapedPages) != 0 || len(resp.Citations) != 0 {
			t.Fatalf("response = %+v", resp)
		}
		if resp.Evidence == nil || !strSliceEqual(resp.Evidence.ProvidersConsulted, []string{"tavily"}) {
			t.Fatalf("evidence = %+v, want providers [tavily]", resp.Evidence)
		}
		if len(extractor.Calls()) != 0 {
			t.Fatalf("extractor calls = %d, want 0 for empty web results", len(extractor.Calls()))
		}
	})

	t.Run("passes fields to web search", func(t *testing.T) {
		t.Parallel()
		searcher := &stubSearcher{}
		extractor := &stubExtractor{}
		agg := research.NewAggregator(searcher, extractor)
		_, err := agg.Research(context.Background(), research.Request{
			Query:          "  q  ",
			Mode:           "news",
			Intent:         "comparison",
			Strategy:       "verify",
			WebMaxResults:  7,
			IncludeDomains: provider.StringList{"in.test"},
			ExcludeDomains: provider.StringList{"out.test"},
			FromDate:       "2025-01-01",
			ToDate:         "2025-02-01",
		})
		if err != nil {
			t.Fatalf("Research() error = %v", err)
		}
		calls := searcher.Calls()
		if len(calls) != 1 {
			t.Fatalf("searcher calls = %d, want 1", len(calls))
		}
		web := calls[0]
		if web.Query != "q" || web.Mode != "news" || web.Intent != "comparison" ||
			web.Strategy != "verify" || web.MaxResults != 7 ||
			!strSliceEqual(web.IncludeDomains, []string{"in.test"}) ||
			!strSliceEqual(web.ExcludeDomains, []string{"out.test"}) ||
			web.FromDate != "2025-01-01" || web.ToDate != "2025-02-01" {
			t.Fatalf("web request = %+v", web)
		}
		if web.IncludeAnswer == nil || !*web.IncludeAnswer {
			t.Fatalf("web IncludeAnswer = %v, want true", web.IncludeAnswer)
		}
	})

	t.Run("mode auto maps to web and strategy clamps", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			name      string
			mode      string
			strategy  string
			wantMode  string
			wantStrat string
		}{
			{name: "empty mode and strategy", mode: "", strategy: "", wantMode: "web", wantStrat: "balanced"},
			{name: "auto mode and strategy", mode: "auto", strategy: "auto", wantMode: "web", wantStrat: "balanced"},
			{name: "fast clamps to balanced", mode: "", strategy: "fast", wantMode: "web", wantStrat: "balanced"},
			{name: "deep clamps to balanced", mode: "", strategy: "deep", wantMode: "web", wantStrat: "balanced"},
			{name: "verify stays verify", mode: "", strategy: "verify", wantMode: "web", wantStrat: "verify"},
			{name: "balanced stays balanced", mode: "", strategy: "balanced", wantMode: "web", wantStrat: "balanced"},
			{name: "explicit mode passes through", mode: "docs", strategy: "", wantMode: "docs", wantStrat: "balanced"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				searcher := &stubSearcher{}
				agg := research.NewAggregator(searcher, &stubExtractor{})
				if _, err := agg.Research(context.Background(), research.Request{
					Query:    "q",
					Mode:     tc.mode,
					Strategy: tc.strategy,
				}); err != nil {
					t.Fatalf("Research() error = %v", err)
				}
				calls := searcher.Calls()
				if len(calls) != 1 {
					t.Fatalf("calls = %d, want 1", len(calls))
				}
				if calls[0].Mode != tc.wantMode || calls[0].Strategy != tc.wantStrat {
					t.Fatalf("mode=%q strategy=%q, want mode=%q strategy=%q", calls[0].Mode, calls[0].Strategy, tc.wantMode, tc.wantStrat)
				}
			})
		}
	})
}

func strSliceEqual(a, b []string) bool {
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

func TestResearchBoundsDefaultsAndClamps(t *testing.T) {
	t.Parallel()

	t.Run("web max results default and clamp", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			name  string
			input int
			want  int
		}{
			{name: "zero defaults to 5", input: 0, want: 5},
			{name: "negative defaults to 5", input: -3, want: 5},
			{name: "minimum explicit", input: 1, want: 1},
			{name: "explicit", input: 3, want: 3},
			{name: "over max clamps to 20", input: 25, want: 20},
			{name: "at max", input: 20, want: 20},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				searcher := &stubSearcher{}
				agg := research.NewAggregator(searcher, &stubExtractor{})
				if _, err := agg.Research(context.Background(), research.Request{Query: "q", WebMaxResults: tc.input}); err != nil {
					t.Fatalf("Research() error = %v", err)
				}
				calls := searcher.Calls()
				if len(calls) != 1 {
					t.Fatalf("calls = %d, want 1", len(calls))
				}
				if calls[0].MaxResults != tc.want {
					t.Fatalf("web MaxResults = %d, want %d", calls[0].MaxResults, tc.want)
				}
			})
		}
	})

	t.Run("scrape top n default negative and clamp", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			name    string
			input   int
			numURLs int
			wantN   int
		}{
			{name: "zero defaults to 1", input: 0, numURLs: 3, wantN: 1},
			{name: "negative defaults to 1", input: -2, numURLs: 3, wantN: 1},
			{name: "explicit minimum 1", input: 1, numURLs: 3, wantN: 1},
			{name: "explicit 2", input: 2, numURLs: 3, wantN: 2},
			{name: "over max clamps to 10", input: 50, numURLs: 12, wantN: 10},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				urls := make([]string, tc.numURLs)
				for i := range urls {
					urls[i] = fmt.Sprintf("https://site.test/%d", i)
				}
				searcher := &stubSearcher{fn: func(_ context.Context, req search.Request) (*search.Response, error) {
					return webResultsResponse(urls...), nil
				}}
				extractor := &stubExtractor{}
				agg := research.NewAggregator(searcher, extractor)
				resp, err := agg.Research(context.Background(), research.Request{
					Query:      "q",
					ScrapeTopN: tc.input,
					PageSize:   10,
				})
				if err != nil {
					t.Fatalf("Research() error = %v", err)
				}
				calls := extractor.Calls()
				if len(calls) != tc.wantN {
					t.Fatalf("extractor calls = %d, want %d", len(calls), tc.wantN)
				}
				if len(resp.ScrapedPages) != tc.wantN {
					t.Fatalf("scraped pages = %d, want %d", len(resp.ScrapedPages), tc.wantN)
				}
				seen := make(map[string]bool, len(calls))
				for _, c := range calls {
					seen[c.url] = true
				}
				for i := range tc.wantN {
					if !seen[urls[i]] {
						t.Fatalf("extractor did not receive target %q; saw %v", urls[i], seen)
					}
					if resp.ScrapedPages[i].URL != urls[i] {
						t.Fatalf("scraped page %d URL = %q, want %q", i, resp.ScrapedPages[i].URL, urls[i])
					}
				}
				if tc.wantN < len(urls) {
					for i := tc.wantN; i < len(urls); i++ {
						if seen[urls[i]] {
							t.Fatalf("extractor scraped beyond top N: %q", urls[i])
						}
					}
				}
			})
		}
	})
}

func TestResearchFailClosedAndEmptySERP(t *testing.T) {
	t.Parallel()

	t.Run("empty successful SERP is success", func(t *testing.T) {
		t.Parallel()
		searcher := &stubSearcher{fn: func(_ context.Context, req search.Request) (*search.Response, error) {
			return &search.Response{Query: req.Query, ProviderUsed: "tavily", Results: []provider.SearchResult{}}, nil
		}}
		extractor := &stubExtractor{}
		agg := research.NewAggregator(searcher, extractor)
		resp, err := agg.Research(context.Background(), research.Request{Query: "q"})
		if err != nil {
			t.Fatalf("Research() error = %v, want nil for empty SERP", err)
		}
		if resp == nil {
			t.Fatal("response = nil")
		}
		if len(resp.WebResults) != 0 ||
			len(resp.ScrapedPages) != 0 || len(resp.Citations) != 0 {
			t.Fatalf("response = %+v, want empty results", resp)
		}
		if resp.Evidence == nil || !strSliceEqual(resp.Evidence.ProvidersConsulted, []string{"tavily"}) {
			t.Fatalf("evidence = %+v, want providers [tavily]", resp.Evidence)
		}
		if len(extractor.Calls()) != 0 {
			t.Fatalf("extractor calls = %d, want 0", len(extractor.Calls()))
		}
	})

	t.Run("search errors are wrapped with typed errors preserved", func(t *testing.T) {
		t.Parallel()
		allFailed := &search.AllFailedError{Errors: []search.ProviderError{{
			Provider:  "exa",
			Message:   "Search is temporarily unavailable.",
			Error:     "timeout",
			Code:      provider.ErrorCodeTimeout,
			Retryable: true,
		}}}
		cases := []struct {
			name   string
			webErr error
		}{
			{name: "plain web error", webErr: errors.New("web down")},
			{name: "web timeout", webErr: context.DeadlineExceeded},
			{name: "all failed", webErr: allFailed},
			{name: "no providers", webErr: search.ErrNoProviders},
			{name: "unknown provider", webErr: &search.UnknownProviderError{Name: "social"}},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				searcher := &stubSearcher{fn: func(_ context.Context, _ search.Request) (*search.Response, error) {
					return nil, tc.webErr
				}}
				extractor := &stubExtractor{}
				agg := research.NewAggregator(searcher, extractor)
				resp, err := agg.Research(context.Background(), research.Request{Query: "q"})
				if err == nil {
					t.Fatalf("Research() error = nil, want failure; resp=%+v", resp)
				}
				if resp != nil {
					t.Fatalf("response = %+v, want nil", resp)
				}
				if !errors.Is(err, tc.webErr) || !strings.Contains(err.Error(), "research search") {
					t.Fatalf("error = %v, want wrapped %v", err, tc.webErr)
				}
				if len(extractor.Calls()) != 0 {
					t.Fatalf("extractor calls = %d, want 0", len(extractor.Calls()))
				}
			})
		}
	})

	t.Run("partial search provider errors are surfaced", func(t *testing.T) {
		t.Parallel()
		providerErrs := []search.ProviderError{{
			Provider:          "exa",
			Message:           "Search is temporarily unavailable.",
			Error:             "timeout",
			Code:              provider.ErrorCodeTimeout,
			Hint:              "retry later",
			Retryable:         true,
			RetryAfterSeconds: 2,
		}}
		searcher := &stubSearcher{fn: func(_ context.Context, req search.Request) (*search.Response, error) {
			return &search.Response{
				Query:          req.Query,
				ProviderUsed:   "tavily",
				Results:        []provider.SearchResult{resultFor("https://a.test")},
				ProviderErrors: providerErrs,
			}, nil
		}}
		agg := research.NewAggregator(searcher, &stubExtractor{})
		resp, err := agg.Research(context.Background(), research.Request{Query: "q"})
		if err != nil {
			t.Fatalf("Research() error = %v", err)
		}
		if len(resp.ProviderErrors) != 1 || resp.ProviderErrors[0].Provider != "exa" ||
			resp.ProviderErrors[0].Code != provider.ErrorCodeTimeout || resp.ProviderErrors[0].RetryAfterSeconds != 2 {
			t.Fatalf("ProviderErrors = %+v, want copied exa timeout", resp.ProviderErrors)
		}
		providerErrs[0].Provider = "mutated"
		if resp.ProviderErrors[0].Provider != "exa" {
			t.Fatalf("ProviderErrors aliased search response: %+v", resp.ProviderErrors)
		}
		if resp.Evidence == nil || resp.Evidence.Partial || resp.Evidence.Summary != "" {
			t.Fatalf("evidence = %+v, want non-partial without summary", resp.Evidence)
		}
	})

	t.Run("providers consulted dedupes and skips blanks", func(t *testing.T) {
		t.Parallel()
		searcher := &stubSearcher{fn: func(_ context.Context, req search.Request) (*search.Response, error) {
			return &search.Response{
				Query:        req.Query,
				ProviderUsed: "tavily",
				Results: []provider.SearchResult{
					{Title: "A", URL: "https://a.test", Snippet: "s", Provider: "exa"},
					{Title: "B", URL: "https://b.test", Snippet: "s", Provider: "  "},
					{Title: "C", URL: "https://c.test", Snippet: "s", Provider: "parallel"},
					{Title: "D", URL: "https://d.test", Snippet: "s", Provider: "tavily"},
					{Title: "E", URL: "https://e.test", Snippet: "s", Provider: "exa"},
				},
			}, nil
		}}
		extractor := &stubExtractor{}
		agg := research.NewAggregator(searcher, extractor)
		resp, err := agg.Research(context.Background(), research.Request{Query: "q"})
		if err != nil {
			t.Fatalf("Research() error = %v", err)
		}
		if len(resp.WebResults) != 5 {
			t.Fatalf("web results = %d, want 5", len(resp.WebResults))
		}
		if resp.Evidence == nil || !strSliceEqual(resp.Evidence.ProvidersConsulted, []string{"tavily", "exa", "parallel"}) {
			t.Fatalf("providers consulted = %+v, want [tavily exa parallel]", resp.Evidence)
		}
	})
}

func TestResearchProvidersConsultedCompositeLabels(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name            string
		providerUsed    string
		resultProviders []string
		want            []string
	}{
		{
			name:            "blended label splits and merges results",
			providerUsed:    "blended(tavily+firecrawl)",
			resultProviders: []string{"exa"},
			want:            []string{"tavily", "firecrawl", "exa"},
		},
		{
			name:            "verify label dedupes against results",
			providerUsed:    "verify(tavily+firecrawl+exa)",
			resultProviders: []string{"tavily", "firecrawl"},
			want:            []string{"tavily", "firecrawl", "exa"},
		},
		{
			name:         "max label splits providers",
			providerUsed: "max(exa+parallel)",
			want:         []string{"exa", "parallel"},
		},
		{
			name:            "repeated provider dedupe",
			providerUsed:    "blended(tavily+tavily)",
			resultProviders: []string{"tavily"},
			want:            []string{"tavily"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			results := make([]provider.SearchResult, len(tc.resultProviders))
			for i, name := range tc.resultProviders {
				results[i] = provider.SearchResult{
					Title:    "Result",
					URL:      fmt.Sprintf("https://r.test/%d", i),
					Snippet:  "snippet",
					Provider: name,
				}
			}
			searcher := &stubSearcher{fn: func(_ context.Context, req search.Request) (*search.Response, error) {
				return &search.Response{
					Query:        req.Query,
					ProviderUsed: tc.providerUsed,
					Results:      results,
				}, nil
			}}
			agg := research.NewAggregator(searcher, &stubExtractor{})
			resp, err := agg.Research(context.Background(), research.Request{Query: "q"})
			if err != nil {
				t.Fatalf("Research() error = %v", err)
			}
			if resp.Evidence == nil || !strSliceEqual(resp.Evidence.ProvidersConsulted, tc.want) {
				t.Fatalf("providers consulted = %+v, want %v", resp.Evidence, tc.want)
			}
		})
	}
}

func TestResearchScrapeTargetsDedupeAndOrder(t *testing.T) {
	t.Parallel()
	webResults := []provider.SearchResult{
		{Title: "A first", URL: "https://a.test/page?utm_source=x", Snippet: "s1"},
		{Title: "A duplicate", URL: "https://A.test/page/", Snippet: "s2"},
		{Title: "No URL", URL: "", Snippet: "s3"},
		{Title: "B", URL: "https://b.test/page", Snippet: "sb"},
		{Title: "C", URL: "https://c.test/page", Snippet: "sc"},
	}
	searcher := &stubSearcher{fn: func(_ context.Context, req search.Request) (*search.Response, error) {
		return &search.Response{Query: req.Query, ProviderUsed: "tavily", Results: webResults}, nil
	}}
	extractor := &stubExtractor{fn: func(_ context.Context, url string, _ extract.ExtractOptions) (provider.ExtractResult, error) {
		switch url {
		case "https://a.test/page?utm_source=x":
			return provider.ExtractResult{
				URL:     "https://redirect.test/a",
				Title:   "Redirected A",
				Content: "Content for the redirected first page " + strings.Repeat("body ", 20),
			}, nil
		case "https://b.test/page":
			return provider.ExtractResult{
				Title:   "B page",
				Content: "Content for the second page " + strings.Repeat("body ", 20),
			}, nil
		default:
			return provider.ExtractResult{URL: url, Title: "Unexpected", Content: goodScrapedContent(url)}, nil
		}
	}}
	agg := research.NewAggregator(searcher, extractor)
	resp, err := agg.Research(context.Background(), research.Request{Query: "q", ScrapeTopN: 2})
	if err != nil {
		t.Fatalf("Research() error = %v", err)
	}
	if len(resp.WebResults) != len(webResults) {
		t.Fatalf("web results = %d, want %d untouched", len(resp.WebResults), len(webResults))
	}
	calls := extractor.Calls()
	if len(calls) != 2 {
		t.Fatalf("extractor calls = %d, want 2", len(calls))
	}
	seen := map[string]bool{}
	for _, c := range calls {
		seen[c.url] = true
		if c.opts.MaxChars != 50000 {
			t.Fatalf("extract MaxChars = %d, want 50000", c.opts.MaxChars)
		}
		if c.opts.OnlyMainContent == nil || !*c.opts.OnlyMainContent {
			t.Fatalf("OpenMainContent = %v, want true", c.opts.OnlyMainContent)
		}
	}
	if !seen["https://a.test/page?utm_source=x"] || !seen["https://b.test/page"] || len(seen) != 2 {
		t.Fatalf("scraped targets = %v, want deduped first two URLs", seen)
	}
	if len(resp.ScrapedPages) != 2 {
		t.Fatalf("scraped pages = %d, want 2", len(resp.ScrapedPages))
	}
	if resp.ScrapedPages[0].URL != "https://redirect.test/a" || resp.ScrapedPages[0].Title != "Redirected A" ||
		!strings.HasPrefix(resp.ScrapedPages[0].Content, "Content for the redirected first page") ||
		resp.ScrapedPages[0].Excerpt == "" {
		t.Fatalf("scraped[0] = %+v", resp.ScrapedPages[0])
	}
	if resp.ScrapedPages[1].URL != "https://b.test/page" || resp.ScrapedPages[1].Title != "B page" ||
		!strings.HasPrefix(resp.ScrapedPages[1].Content, "Content for the second page") ||
		resp.ScrapedPages[1].Excerpt == "" {
		t.Fatalf("scraped[1] = %+v", resp.ScrapedPages[1])
	}
	wantCitations := []provider.Citation{
		{Title: "A first", URL: "https://a.test/page?utm_source=x", Snippet: "s1"},
		{Title: "B", URL: "https://b.test/page", Snippet: "sb"},
		{Title: "C", URL: "https://c.test/page", Snippet: "sc"},
	}
	if len(resp.Citations) != len(wantCitations) {
		t.Fatalf("citations = %+v, want %+v", resp.Citations, wantCitations)
	}
	for i, want := range wantCitations {
		if resp.Citations[i] != want {
			t.Fatalf("citations[%d] = %+v, want %+v", i, resp.Citations[i], want)
		}
	}
}

type stubResearchExtractProvider struct {
	name string
	fn   func(context.Context, provider.ExtractQuery) (provider.ExtractResult, error)
}

func (s *stubResearchExtractProvider) Name() string { return s.name }

func (s *stubResearchExtractProvider) Extract(ctx context.Context, q provider.ExtractQuery) (provider.ExtractResult, error) {
	return s.fn(ctx, q)
}

func TestResearchMaxPageCharsCapsScrapedContent(t *testing.T) {
	t.Parallel()
	content := strings.Repeat("readable body content ", 20)
	urls := makeURLs(1)
	searcher := &stubSearcher{fn: func(_ context.Context, req search.Request) (*search.Response, error) {
		return webResultsResponse(urls...), nil
	}}
	ext := extract.NewAggregator([]provider.ExtractProvider{
		&stubResearchExtractProvider{name: "hosted", fn: func(_ context.Context, q provider.ExtractQuery) (provider.ExtractResult, error) {
			return provider.ExtractResult{URL: q.URL, Title: "Page", Content: content}, nil
		}},
	}, time.Second, 0, 16)
	agg := research.NewAggregator(searcher, ext)
	resp, err := agg.Research(context.Background(), research.Request{
		Query:        "q",
		ScrapeTopN:   1,
		MaxPageChars: 60,
	})
	if err != nil {
		t.Fatalf("Research() error = %v", err)
	}
	if len(resp.ScrapedPages) != 1 {
		t.Fatalf("scraped pages = %d, want 1", len(resp.ScrapedPages))
	}
	page := resp.ScrapedPages[0]
	if page.Error != "" || !page.Truncated || utf8.RuneCountInString(page.Content) != 60 {
		t.Fatalf("scraped page = %+v (content runes %d), want 60-rune truncated content",
			page, utf8.RuneCountInString(page.Content))
	}
}

func TestResearchMaxPageChars(t *testing.T) {
	t.Parallel()
	urls := makeURLs(2)
	cases := []struct {
		name      string
		requested int
		wantMax   int
	}{
		{"default when omitted", 0, 50000},
		{"default when negative", -100, 50000},
		{"custom cap", 1200, 1200},
		{"custom cap at limit", 50000, 50000},
		{"clamped above limit", 50001, 50000},
		{"clamped far above limit", 200000, 50000},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			searcher := &stubSearcher{fn: func(_ context.Context, req search.Request) (*search.Response, error) {
				return webResultsResponse(urls...), nil
			}}
			extractor := &stubExtractor{fn: func(_ context.Context, url string, opts extract.ExtractOptions) (provider.ExtractResult, error) {
				return provider.ExtractResult{
					URL:       url,
					Title:     "Page",
					Content:   goodScrapedContent(url),
					Truncated: url == urls[0],
				}, nil
			}}
			agg := research.NewAggregator(searcher, extractor)
			resp, err := agg.Research(context.Background(), research.Request{
				Query:        "q",
				ScrapeTopN:   2,
				MaxPageChars: tc.requested,
			})
			if err != nil {
				t.Fatalf("Research() error = %v", err)
			}
			calls := extractor.Calls()
			if len(calls) != 2 {
				t.Fatalf("extractor calls = %d, want 2", len(calls))
			}
			for _, call := range calls {
				if call.opts.MaxChars != tc.wantMax {
					t.Fatalf("extract MaxChars = %d, want %d", call.opts.MaxChars, tc.wantMax)
				}
			}
			if len(resp.ScrapedPages) != 2 {
				t.Fatalf("scraped pages = %d, want 2", len(resp.ScrapedPages))
			}
			if !resp.ScrapedPages[0].Truncated || resp.ScrapedPages[1].Truncated {
				t.Fatalf("truncated flags = [%v, %v], want [true, false] from provider result",
					resp.ScrapedPages[0].Truncated, resp.ScrapedPages[1].Truncated)
			}
		})
	}
}

func TestResearchScrapeConcurrencyAndErrors(t *testing.T) {
	t.Parallel()
	u1 := "https://site.test/one"
	u2 := "https://site.test/two"
	u3 := "https://site.test/three"
	urls := []string{u1, u2, u3}
	entered := make(chan string, 3)
	release := map[string]chan struct{}{
		u1: make(chan struct{}),
		u2: make(chan struct{}),
		u3: make(chan struct{}),
	}
	var (
		releaseMu sync.Mutex
		released  = make(map[string]bool)
	)
	releaseOne := func(u string) {
		releaseMu.Lock()
		if released[u] {
			releaseMu.Unlock()
			return
		}
		released[u] = true
		ch := release[u]
		releaseMu.Unlock()
		close(ch)
	}
	defer func() {
		for u := range release {
			releaseOne(u)
		}
	}()

	searcher := &stubSearcher{fn: func(_ context.Context, req search.Request) (*search.Response, error) {
		return webResultsResponse(urls...), nil
	}}
	extractor := &stubExtractor{fn: func(_ context.Context, url string, _ extract.ExtractOptions) (provider.ExtractResult, error) {
		entered <- url
		<-release[url]
		if url == u3 {
			return provider.ExtractResult{}, errors.New("failed\n\tbad " + strings.Repeat("é", 300))
		}
		return provider.ExtractResult{
			URL:     url,
			Title:   "Title " + url,
			Content: strings.Repeat("é", 300) + " " + strings.Repeat("word ", 20),
		}, nil
	}}
	agg := research.NewAggregator(searcher, extractor)
	type outcome struct {
		resp *research.Response
		err  error
	}
	done := make(chan outcome, 1)
	go func() {
		resp, err := agg.Research(context.Background(), research.Request{Query: "q", ScrapeTopN: 3})
		done <- outcome{resp, err}
	}()
	started := map[string]bool{}
	for range release {
		select {
		case u := <-entered:
			started[u] = true
		case <-time.After(2 * time.Second):
			t.Fatal("scrape targets did not start concurrently")
		}
	}
	if len(started) != 3 {
		t.Fatalf("started targets = %v, want all 3", started)
	}
	for _, u := range []string{u3, u2, u1} {
		releaseOne(u)
	}
	out := <-done
	if out.err != nil {
		t.Fatalf("Research() error = %v", out.err)
	}
	if len(out.resp.ScrapedPages) != 3 {
		t.Fatalf("scraped pages = %d, want 3", len(out.resp.ScrapedPages))
	}
	for i, u := range urls {
		page := out.resp.ScrapedPages[i]
		if page.URL != u {
			t.Fatalf("scraped[%d].URL = %q, want %q", i, page.URL, u)
		}
	}
	for i := range 2 {
		page := out.resp.ScrapedPages[i]
		if page.Error != "" || page.Title != "Title "+urls[i] || !strings.HasPrefix(page.Content, strings.Repeat("é", 300)) || page.Excerpt == "" {
			t.Fatalf("scraped[%d] = %+v, want successful page", i, page)
		}
	}
	failed := out.resp.ScrapedPages[2]
	if failed.Content != "" || failed.Title != "" || failed.Excerpt != "" {
		t.Fatalf("failed page has content/title/excerpt: %+v", failed)
	}
	if !strings.HasPrefix(failed.Error, "failed") || !strings.Contains(failed.Error, "bad") {
		t.Fatalf("failed page error = %q", failed.Error)
	}
	if strings.ContainsAny(failed.Error, "\r\n\t") || !utf8.ValidString(failed.Error) {
		t.Fatalf("failed page error not sanitized: %q", failed.Error)
	}
	if n := utf8.RuneCountInString(failed.Error); n == 0 || n > 256 {
		t.Fatalf("failed page error has %d runes, want 1..256", n)
	}
}

func TestResearchExcerptBoundary(t *testing.T) {
	t.Parallel()
	longSpaceContent := strings.Repeat("x", 100) + " " + strings.Repeat("y", 100) + " " + strings.Repeat("z", 200)
	trailingSpaceContent := strings.Repeat("a", 100) + "   " + strings.Repeat("b", 100) + "   " + strings.Repeat("c", 200)
	cases := []struct {
		name    string
		content string
		want    string
	}{
		{name: "empty", content: "", want: ""},
		{name: "short unchanged", content: "short content text", want: "short content text"},
		{name: "exactly 300 unicode runes unchanged", content: strings.Repeat("é", 300), want: strings.Repeat("é", 300)},
		{name: "over 300 unicode runes no whitespace", content: strings.Repeat("é", 350), want: strings.Repeat("é", 300) + "..."},
		{name: "word boundary drops partial word", content: longSpaceContent, want: strings.Repeat("x", 100) + " " + strings.Repeat("y", 100) + "..."},
		{name: "trims trailing whitespace run at boundary", content: trailingSpaceContent, want: strings.Repeat("a", 100) + "   " + strings.Repeat("b", 100) + "..."},
		{
			name:    "multibyte whitespace boundary stays valid utf8",
			content: strings.Repeat("a", 299) + "\u00a0more content after non-breaking space",
			want:    strings.Repeat("a", 299) + "...",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			const pageURL = "https://site.test/page"
			searcher := &stubSearcher{fn: func(_ context.Context, req search.Request) (*search.Response, error) {
				return webResultsResponse(pageURL), nil
			}}
			extractor := &stubExtractor{fn: func(_ context.Context, url string, _ extract.ExtractOptions) (provider.ExtractResult, error) {
				return provider.ExtractResult{URL: url, Title: "Page", Content: tc.content}, nil
			}}
			agg := research.NewAggregator(searcher, extractor)
			resp, err := agg.Research(context.Background(), research.Request{Query: "q", ScrapeTopN: 1})
			if err != nil {
				t.Fatalf("Research() error = %v", err)
			}
			if len(resp.ScrapedPages) != 1 {
				t.Fatalf("scraped pages = %d, want 1", len(resp.ScrapedPages))
			}
			page := resp.ScrapedPages[0]
			if page.Excerpt != tc.want {
				t.Fatalf("excerpt = %q (runes %d), want %q (runes %d)",
					page.Excerpt, utf8.RuneCountInString(page.Excerpt), tc.want, utf8.RuneCountInString(tc.want))
			}
			if !utf8.ValidString(page.Excerpt) {
				t.Fatalf("excerpt is not valid UTF-8: %q", page.Excerpt)
			}
			if page.Content != tc.content {
				t.Fatalf("content = %q, want original preserved", page.Content)
			}
		})
	}
}

func TestResearchCitationsDedupe(t *testing.T) {
	t.Parallel()
	webResults := []provider.SearchResult{
		{Title: "A1", URL: "https://a.test/page?utm_source=web", Snippet: "s1"},
		{Title: "A2", URL: "https://A.test/page/", Snippet: "s2"},
		{Title: "Empty", URL: "", Snippet: "s3"},
		{Title: "B", URL: "https://b.test/x", Snippet: "sb"},
	}
	searcher := &stubSearcher{fn: func(_ context.Context, req search.Request) (*search.Response, error) {
		return &search.Response{Query: req.Query, ProviderUsed: "tavily", Results: webResults}, nil
	}}
	extractor := &stubExtractor{}
	agg := research.NewAggregator(searcher, extractor)
	resp, err := agg.Research(context.Background(), research.Request{
		Query:      "q",
		ScrapeTopN: 1,
	})
	if err != nil {
		t.Fatalf("Research() error = %v", err)
	}
	want := []provider.Citation{
		{Title: "A1", URL: "https://a.test/page?utm_source=web", Snippet: "s1"},
		{Title: "B", URL: "https://b.test/x", Snippet: "sb"},
	}
	if len(resp.Citations) != len(want) {
		t.Fatalf("citations = %+v, want %+v", resp.Citations, want)
	}
	for i := range want {
		if resp.Citations[i] != want[i] {
			t.Fatalf("citations[%d] = %+v, want %+v", i, resp.Citations[i], want[i])
		}
	}
}

func TestResearchWebAnswerAndCitationsPropagation(t *testing.T) {
	t.Parallel()

	webResults := []provider.SearchResult{
		{Title: "A Title", URL: "https://a.test/page?utm_source=news", Snippet: "A snippet", Provider: "exa"},
		{Title: "B Title", URL: "https://b.test/page", Snippet: "B snippet", Provider: "exa"},
	}
	providerCitations := []provider.Citation{
		{Title: "Provider A", URL: "https://A.test/page/", Snippet: "provider a"},
		{Title: "Provider C", URL: "https://c.test/extra", Snippet: "provider c"},
		{Title: "Provider A Duplicate", URL: "https://a.test/page?utm_source=dup", Snippet: "dup"},
		{Title: "Provider Blank", URL: "", Snippet: "blank"},
	}
	wantCitations := []provider.Citation{
		{Title: "Provider A", URL: "https://A.test/page/", Snippet: "provider a"},
		{Title: "Provider C", URL: "https://c.test/extra", Snippet: "provider c"},
		{Title: "B Title", URL: "https://b.test/page", Snippet: "B snippet"},
	}
	assertCitations := func(t *testing.T, got, want []provider.Citation) {
		t.Helper()
		if len(got) != len(want) {
			t.Fatalf("citations = %+v, want %+v", got, want)
		}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("citation[%d] = %+v, want %+v", i, got[i], want[i])
			}
		}
	}
	newSearcher := func() *stubSearcher {
		return &stubSearcher{fn: func(_ context.Context, req search.Request) (*search.Response, error) {
			return &search.Response{
				Query:        req.Query,
				ProviderUsed: "exa",
				Results:      webResults,
				Citations:    providerCitations,
				Answer:       "Provider answer [1]",
			}, nil
		}}
	}

	t.Run("fresh response propagates provider answer and merges citations", func(t *testing.T) {
		t.Parallel()
		searcher := newSearcher()
		agg := research.NewAggregator(searcher, &stubExtractor{})
		resp, err := agg.Research(context.Background(), research.Request{Query: "q"})
		if err != nil {
			t.Fatalf("Research() error = %v", err)
		}
		if resp.Answer != "Provider answer [1]" {
			t.Fatalf("Answer = %q, want provider answer", resp.Answer)
		}
		assertCitations(t, resp.Citations, wantCitations)
		if len(resp.WebResults) != 2 {
			t.Fatalf("WebResults = %d, want 2", len(resp.WebResults))
		}
		calls := searcher.Calls()
		if len(calls) != 1 || calls[0].IncludeAnswer == nil || !*calls[0].IncludeAnswer {
			t.Fatalf("search requests = %+v, want IncludeAnswer pointer to true", calls)
		}
	})

	t.Run("continuation preserves citations and omits provider answer", func(t *testing.T) {
		t.Parallel()
		const secret = "research-answer-continuation-secret"
		searcher := newSearcher()
		agg := research.NewAggregatorWithOptions(searcher, &stubExtractor{}, research.Options{
			CursorSecret: secret,
			PageSize:     1,
		})
		first, err := agg.Research(context.Background(), research.Request{Query: "q", ScrapeTopN: 2})
		if err != nil {
			t.Fatalf("first Research() error = %v", err)
		}
		if first.Answer != "Provider answer [1]" {
			t.Fatalf("page1 Answer = %q, want provider answer", first.Answer)
		}
		assertCitations(t, first.Citations, wantCitations)
		if first.Pagination == nil || !first.Pagination.HasMore || first.Pagination.Cursor == "" {
			t.Fatalf("page1 Pagination = %+v, want cursor and has_more", first.Pagination)
		}

		second, err := agg.Research(context.Background(), research.Request{
			Query:  "q",
			Cursor: first.Pagination.Cursor,
		})
		if err != nil {
			t.Fatalf("continuation Research() error = %v", err)
		}
		if second.Answer != "" {
			t.Fatalf("continuation Answer = %q, want omitted", second.Answer)
		}
		assertCitations(t, second.Citations, first.Citations)
		if calls := len(searcher.Calls()); calls != 1 {
			t.Fatalf("searcher calls = %d, want 1 (continuation uses cache)", calls)
		}
	})
}

func TestResearchCallerCancellation(t *testing.T) {
	t.Parallel()

	t.Run("cancel during web search returns context error", func(t *testing.T) {
		t.Parallel()
		entered := make(chan struct{}, 1)
		searcher := &stubSearcher{fn: func(ctx context.Context, _ search.Request) (*search.Response, error) {
			entered <- struct{}{}
			<-ctx.Done()
			return nil, ctx.Err()
		}}
		extractor := &stubExtractor{}
		agg := research.NewAggregator(searcher, extractor)
		ctx, cancel := context.WithCancel(context.Background())
		type outcome struct {
			resp *research.Response
			err  error
		}
		done := make(chan outcome, 1)
		go func() {
			resp, err := agg.Research(ctx, research.Request{Query: "q"})
			done <- outcome{resp, err}
		}()
		select {
		case <-entered:
		case <-time.After(2 * time.Second):
			t.Fatal("web search was not called")
		}
		cancel()
		var out outcome
		select {
		case out = <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("Research did not return after caller cancellation")
		}
		if out.resp != nil {
			t.Fatalf("response = %+v, want nil", out.resp)
		}
		if !errors.Is(out.err, context.Canceled) {
			t.Fatalf("error = %v, want context.Canceled", out.err)
		}
	})

	t.Run("cancel during scrape returns context error", func(t *testing.T) {
		t.Parallel()
		const pageURL = "https://site.test/page"
		entered := make(chan struct{}, 1)
		searcher := &stubSearcher{fn: func(_ context.Context, req search.Request) (*search.Response, error) {
			return webResultsResponse(pageURL), nil
		}}
		extractor := &stubExtractor{fn: func(ctx context.Context, _ string, _ extract.ExtractOptions) (provider.ExtractResult, error) {
			entered <- struct{}{}
			<-ctx.Done()
			return provider.ExtractResult{}, ctx.Err()
		}}
		agg := research.NewAggregator(searcher, extractor)
		ctx, cancel := context.WithCancel(context.Background())
		type outcome struct {
			resp *research.Response
			err  error
		}
		done := make(chan outcome, 1)
		go func() {
			resp, err := agg.Research(ctx, research.Request{Query: "q", ScrapeTopN: 1})
			done <- outcome{resp, err}
		}()
		select {
		case <-entered:
		case <-time.After(2 * time.Second):
			t.Fatal("extractor was not called")
		}
		cancel()
		var out outcome
		select {
		case out = <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("Research did not return after caller cancellation")
		}
		if out.resp != nil {
			t.Fatalf("response = %+v, want nil", out.resp)
		}
		if !errors.Is(out.err, context.Canceled) {
			t.Fatalf("error = %v, want context.Canceled", out.err)
		}
	})
}

func TestResearchCallerCancellationAndDeadlineRace(t *testing.T) {
	t.Parallel()

	const pageURL = "https://site.test/page"

	t.Run("cancel racing after successful web search", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			callerCtx, cancel := context.WithCancel(t.Context())
			defer cancel()
			searcher := &stubSearcher{fn: func(ctx context.Context, _ search.Request) (*search.Response, error) {
				cancel()
				<-ctx.Done()
				return webResultsResponse(pageURL), nil
			}}
			extractor := &stubExtractor{}
			agg := research.NewAggregator(searcher, extractor)
			resp, err := agg.Research(callerCtx, research.Request{Query: "q", ScrapeTopN: 1})
			if resp != nil {
				t.Fatalf("response = %+v, want nil on caller cancellation", resp)
			}
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("error = %v, want context.Canceled", err)
			}
			if len(extractor.Calls()) != 0 {
				t.Fatalf("extractor calls = %d, want 0", len(extractor.Calls()))
			}
		})
	})

	t.Run("parent deadline racing after successful web search", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			callerCtx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
			defer cancel()
			searcher := &stubSearcher{fn: func(ctx context.Context, _ search.Request) (*search.Response, error) {
				<-ctx.Done()
				return webResultsResponse(pageURL), nil
			}}
			extractor := &stubExtractor{}
			agg := research.NewAggregator(searcher, extractor)
			resp, err := agg.Research(callerCtx, research.Request{Query: "q", ScrapeTopN: 1})
			if resp != nil {
				t.Fatalf("response = %+v, want nil on caller deadline", resp)
			}
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("error = %v, want context.DeadlineExceeded", err)
			}
			if len(extractor.Calls()) != 0 {
				t.Fatalf("extractor calls = %d, want 0", len(extractor.Calls()))
			}
		})
	})

	t.Run("cancel racing during scrape", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			callerCtx, cancel := context.WithCancel(t.Context())
			defer cancel()
			entered := make(chan struct{}, 1)
			searcher := &stubSearcher{fn: func(_ context.Context, _ search.Request) (*search.Response, error) {
				return webResultsResponse(pageURL), nil
			}}
			extractor := &stubExtractor{fn: func(ctx context.Context, url string, _ extract.ExtractOptions) (provider.ExtractResult, error) {
				entered <- struct{}{}
				<-ctx.Done()
				return provider.ExtractResult{URL: url, Content: goodScrapedContent(url)}, nil
			}}
			agg := research.NewAggregator(searcher, extractor)
			type outcome struct {
				resp *research.Response
				err  error
			}
			done := make(chan outcome, 1)
			go func() {
				resp, err := agg.Research(callerCtx, research.Request{Query: "q", ScrapeTopN: 1})
				done <- outcome{resp, err}
			}()
			<-entered
			cancel()
			out := <-done
			if out.resp != nil {
				t.Fatalf("response = %+v, want nil on caller cancellation during scrape", out.resp)
			}
			if !errors.Is(out.err, context.Canceled) {
				t.Fatalf("error = %v, want context.Canceled", out.err)
			}
		})
	})

	t.Run("parent deadline racing during scrape", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			// The deadline is longer than the reserve plus minimum scrape budget
			// so scraping starts before the caller's deadline expires.
			callerCtx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
			defer cancel()
			searcher := &stubSearcher{fn: func(_ context.Context, _ search.Request) (*search.Response, error) {
				return webResultsResponse(pageURL), nil
			}}
			extractor := &stubExtractor{fn: func(_ context.Context, url string, _ extract.ExtractOptions) (provider.ExtractResult, error) {
				<-callerCtx.Done()
				return provider.ExtractResult{URL: url, Content: goodScrapedContent(url)}, nil
			}}
			agg := research.NewAggregator(searcher, extractor)
			resp, err := agg.Research(callerCtx, research.Request{Query: "q", ScrapeTopN: 1})
			if resp != nil {
				t.Fatalf("response = %+v, want nil on caller deadline during scrape", resp)
			}
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("error = %v, want context.DeadlineExceeded", err)
			}
			if calls := len(extractor.Calls()); calls != 1 {
				t.Fatalf("extractor calls = %d, want 1", calls)
			}
		})
	})
}

func TestResearchOuterBudgetTimeoutError(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		searcher := &stubSearcher{fn: func(ctx context.Context, _ search.Request) (*search.Response, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		}}
		extractor := &stubExtractor{}
		agg := research.NewAggregator(searcher, extractor)
		resp, err := agg.Research(t.Context(), research.Request{Query: "q"})
		if resp != nil {
			t.Fatalf("response = %+v, want nil on research timeout", resp)
		}
		if err == nil {
			t.Fatal("error = nil, want research budget timeout error")
		}
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("error = %v, want errors.Is(context.DeadlineExceeded)", err)
		}
		if err.Error() != "Research timed out after 60s" {
			t.Fatalf("error message = %q, want %q", err.Error(), "Research timed out after 60s")
		}
		if len(extractor.Calls()) != 0 {
			t.Fatalf("extractor calls = %d, want 0", len(extractor.Calls()))
		}
	})
}

type synthCall struct {
	query     string
	citations []provider.Citation
}

type stubSynthesizer struct {
	fn func(context.Context, string, []provider.Citation) (string, error)

	mu    sync.Mutex
	calls []synthCall
}

func (s *stubSynthesizer) Synthesize(ctx context.Context, query string, citations []provider.Citation) (string, error) {
	s.mu.Lock()
	s.calls = append(s.calls, synthCall{query: query, citations: append([]provider.Citation(nil), citations...)})
	s.mu.Unlock()
	if s.fn != nil {
		return s.fn(ctx, query, citations)
	}
	return "Synthesized answer [1].", nil
}

func (s *stubSynthesizer) Calls() []synthCall {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]synthCall, len(s.calls))
	for i, call := range s.calls {
		out[i] = synthCall{query: call.query, citations: append([]provider.Citation(nil), call.citations...)}
	}
	return out
}

func makeURLs(count int) []string {
	urls := make([]string, count)
	for i := range urls {
		urls[i] = fmt.Sprintf("https://pages.test/%02d", i+1)
	}
	return urls
}

func pageURLs(pages []research.ScrapedPage) []string {
	urls := make([]string, len(pages))
	for i, page := range pages {
		urls[i] = page.URL
	}
	return urls
}

func decodeResearchCursor(t *testing.T, secret, token string) cursor.Payload {
	t.Helper()
	payload, err := cursor.NewSigner(secret, time.Hour).Decode(token)
	if err != nil {
		t.Fatalf("decode cursor %q: %v", token, err)
	}
	return payload
}

func encodeResearchCursor(t *testing.T, secret string, payload cursor.Payload) string {
	t.Helper()
	token, err := cursor.NewSigner(secret, time.Hour).Encode(payload)
	if err != nil {
		t.Fatalf("encode cursor: %v", err)
	}
	return token
}

func TestResearchPartialScrapeTimeoutSummary(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		const pageURL = "https://site.test/slow"
		searcher := &stubSearcher{fn: func(_ context.Context, req search.Request) (*search.Response, error) {
			return webResultsResponse(pageURL), nil
		}}
		extractor := &stubExtractor{fn: func(ctx context.Context, url string, _ extract.ExtractOptions) (provider.ExtractResult, error) {
			<-ctx.Done()
			return provider.ExtractResult{}, ctx.Err()
		}}
		agg := research.NewAggregator(searcher, extractor)
		resp, err := agg.Research(context.Background(), research.Request{Query: "q", ScrapeTopN: 1})
		if err != nil {
			t.Fatalf("Research() error = %v", err)
		}
		if resp.Evidence == nil || !resp.Evidence.Partial {
			t.Fatalf("evidence = %+v, want partial evidence", resp.Evidence)
		}
		if strings.Contains(resp.Evidence.Summary, "without scrapes") {
			t.Fatalf("summary = %q, want partial scrape wording without 'without scrapes'", resp.Evidence.Summary)
		}
		if !strings.Contains(resp.Evidence.Summary, "partial scrapes") {
			t.Fatalf("summary = %q, want accurate partial scrape summary", resp.Evidence.Summary)
		}
		if len(resp.ScrapedPages) != 1 || resp.ScrapedPages[0].URL != pageURL ||
			resp.ScrapedPages[0].ErrorCode != provider.ErrorCodeTimeout {
			t.Fatalf("scraped pages = %+v, want timed out page for %s", resp.ScrapedPages, pageURL)
		}
	})
}

func TestResearchPaginationContinuationValidation(t *testing.T) {
	t.Parallel()
	const (
		secret = "research-cursor-validation-secret"
		hint   = "when paginating, send only cursor and optionally the matching query"
	)
	urls := makeURLs(7)
	searcher := &stubSearcher{fn: func(_ context.Context, req search.Request) (*search.Response, error) {
		return webResultsResponse(urls...), nil
	}}
	extractor := &stubExtractor{}
	agg := research.NewAggregatorWithOptions(searcher, extractor, research.Options{CursorSecret: secret})
	fresh, err := agg.Research(context.Background(), research.Request{Query: "q", ScrapeTopN: 7})
	if err != nil {
		t.Fatalf("fresh Research() error = %v", err)
	}
	if fresh.Pagination == nil || fresh.Pagination.Cursor == "" {
		t.Fatalf("Pagination = %+v, want cursor", fresh.Pagination)
	}
	token := fresh.Pagination.Cursor

	assertContinuationErr := func(t *testing.T, req research.Request, wantParam, wantMessage string) {
		t.Helper()
		resp, err := agg.Research(context.Background(), req)
		if resp != nil {
			t.Fatalf("response = %+v, want nil", resp)
		}
		var contErr *research.InvalidContinuationError
		if !errors.As(err, &contErr) {
			t.Fatalf("error = %v (%T), want *research.InvalidContinuationError", err, err)
		}
		if contErr.Param != wantParam || contErr.Message != wantMessage ||
			contErr.Error() != wantMessage || contErr.Hint() != hint {
			t.Fatalf("InvalidContinuationError = %+v hint=%q, want param=%q message=%q hint=%q",
				contErr, contErr.Hint(), wantParam, wantMessage, hint)
		}
	}

	fieldCases := []struct {
		name string
		mut  func(*research.Request)
	}{
		{"web_max_results", func(r *research.Request) { r.WebMaxResults = 3 }},
		{"scrape_top_n", func(r *research.Request) { r.ScrapeTopN = 2 }},
		{"mode", func(r *research.Request) { r.Mode = "news" }},
		{"invalid mode", func(r *research.Request) { r.Mode = "social" }},
		{"intent", func(r *research.Request) { r.Intent = "exploratory" }},
		{"strategy", func(r *research.Request) { r.Strategy = "verify" }},
		{"include_domains", func(r *research.Request) { r.IncludeDomains = provider.StringList{"a.example"} }},
		{"exclude_domains", func(r *research.Request) { r.ExcludeDomains = provider.StringList{"b.example"} }},
		{"from_date", func(r *research.Request) { r.FromDate = "2025-01-01" }},
		{"to_date", func(r *research.Request) { r.ToDate = "2025-02-01" }},
		{"page_size", func(r *research.Request) { r.PageSize = 2 }},
		{"max_page_chars", func(r *research.Request) { r.MaxPageChars = 1200 }},
	}
	for _, tc := range fieldCases {
		t.Run(tc.name, func(t *testing.T) {
			req := research.Request{Cursor: token}
			tc.mut(&req)
			wantParam := tc.name
			if tc.name == "invalid mode" {
				wantParam = "mode"
			}
			assertContinuationErr(t, req, wantParam, wantParam+" cannot be combined with cursor")
		})
	}

	t.Run("synthesize rejection precedes field validation", func(t *testing.T) {
		resp, err := agg.Research(context.Background(), research.Request{
			Cursor:     token,
			Synthesize: true,
			Mode:       "social",
			Strategy:   "bogus",
		})
		if resp != nil {
			t.Fatalf("response = %+v, want nil", resp)
		}
		if !errors.Is(err, research.ErrSynthesizeWithCursor) {
			t.Fatalf("error = %v, want ErrSynthesizeWithCursor", err)
		}
	})

	t.Run("mismatched query rejected", func(t *testing.T) {
		assertContinuationErr(t,
			research.Request{Cursor: token, Query: "different query"},
			"query", "cursor does not match query")
	})

	t.Run("mismatched query rejected before page cache lookup", func(t *testing.T) {
		payload := decodeResearchCursor(t, secret, token)
		payload.CacheKey = "missing-cache-key"
		missingToken := encodeResearchCursor(t, secret, payload)
		resp, err := agg.Research(context.Background(), research.Request{Cursor: missingToken, Query: "different query"})
		if resp != nil {
			t.Fatalf("response = %+v, want nil", resp)
		}
		var contErr *research.InvalidContinuationError
		if !errors.As(err, &contErr) || contErr.Param != "query" {
			t.Fatalf("error = %v (%T), want query InvalidContinuationError before cache lookup", err, err)
		}
		if resp, err := agg.Research(context.Background(), research.Request{Cursor: missingToken}); resp != nil || !errors.Is(err, research.ErrCursorExpired) {
			t.Fatalf("cache-miss continuation = %+v, %v; want ErrCursorExpired", resp, err)
		}
	})

	validCases := []struct {
		name  string
		query string
	}{
		{"cursor only", ""},
		{"matching query", "q"},
		{"trimmed matching query", "  q  "},
	}
	for _, tc := range validCases {
		t.Run("valid continuation "+tc.name, func(t *testing.T) {
			resp, err := agg.Research(context.Background(), research.Request{Cursor: token, Query: tc.query})
			if err != nil {
				t.Fatalf("valid continuation error = %v", err)
			}
			if resp == nil || len(resp.ScrapedPages) != 2 {
				t.Fatalf("valid continuation = %+v, want 2 scraped pages", resp)
			}
			if got := pageURLs(resp.ScrapedPages); !strSliceEqual(got, urls[5:]) {
				t.Fatalf("continuation URLs = %v, want %v", got, urls[5:])
			}
		})
	}
	if len(searcher.Calls()) != 1 || len(extractor.Calls()) != 7 {
		t.Fatalf("calls searcher=%d extractor=%d, want 1/7", len(searcher.Calls()), len(extractor.Calls()))
	}
}

func TestResearchPaginationDefaultAndCursorContinuation(t *testing.T) {
	t.Parallel()
	const secret = "research-pagination-secret"
	urls := makeURLs(7)
	results := make([]provider.SearchResult, len(urls))
	for i, url := range urls {
		results[i] = resultFor(url)
		results[i].Provider = "exa"
	}
	searcher := &stubSearcher{fn: func(_ context.Context, req search.Request) (*search.Response, error) {
		return &search.Response{Query: req.Query, ProviderUsed: "tavily", Results: results}, nil
	}}
	extractor := &stubExtractor{}
	agg := research.NewAggregatorWithOptions(searcher, extractor, research.Options{CursorSecret: secret})

	resp1, err := agg.Research(context.Background(), research.Request{Query: "q", ScrapeTopN: 7})
	if err != nil {
		t.Fatalf("first Research() error = %v", err)
	}
	if resp1.Query != "q" || len(resp1.WebResults) != 7 {
		t.Fatalf("page1 query/web results = %q/%d, want q/7", resp1.Query, len(resp1.WebResults))
	}
	if len(resp1.ScrapedPages) != 5 {
		t.Fatalf("page1 scraped pages = %d, want 5", len(resp1.ScrapedPages))
	}
	if got := pageURLs(resp1.ScrapedPages); !strSliceEqual(got, urls[:5]) {
		t.Fatalf("page1 URLs = %v, want %v", got, urls[:5])
	}
	if resp1.Pagination == nil {
		t.Fatal("page1 Pagination = nil, want page 1 metadata")
	}
	if resp1.Pagination.Page != 1 || resp1.Pagination.PageSize != 5 ||
		resp1.Pagination.Total != 7 ||
		!resp1.Pagination.HasMore || resp1.Pagination.Cursor == "" {
		t.Fatalf("page1 Pagination = %+v, want page 1 size 5 total 7 has_more true cursor", resp1.Pagination)
	}
	if resp1.Evidence == nil || !strSliceEqual(resp1.Evidence.ProvidersConsulted, []string{"tavily", "exa"}) {
		t.Fatalf("page1 evidence = %+v, want [tavily exa]", resp1.Evidence)
	}
	cursorToken := resp1.Pagination.Cursor
	payload := decodeResearchCursor(t, secret, cursorToken)
	if payload.Query != "q" || payload.Page != 2 || payload.PageSize != 5 ||
		payload.CacheKey == "" || payload.IssuedAt <= 0 {
		t.Fatalf("cursor payload = %+v, want query q page 2 size 5 cache key issued at", payload)
	}

	resp2, err := agg.Research(context.Background(), research.Request{Query: "q", Cursor: cursorToken})
	if err != nil {
		t.Fatalf("continuation Research() error = %v", err)
	}
	if resp2.Query != "q" {
		t.Fatalf("continuation Query = %q, want q", resp2.Query)
	}
	if len(resp2.ScrapedPages) != 2 {
		t.Fatalf("continuation scraped pages = %d, want 2", len(resp2.ScrapedPages))
	}
	if got := pageURLs(resp2.ScrapedPages); !strSliceEqual(got, urls[5:]) {
		t.Fatalf("continuation URLs = %v, want %v", got, urls[5:])
	}
	if resp2.Pagination == nil || resp2.Pagination.Page != 2 || resp2.Pagination.PageSize != 5 ||
		resp2.Pagination.Total != 7 ||
		resp2.Pagination.HasMore || resp2.Pagination.Cursor != "" {
		t.Fatalf("continuation Pagination = %+v, want final page 2 size 5 total 7 no more", resp2.Pagination)
	}
	if resp2.WebResults == nil {
		t.Fatal("continuation WebResults = nil, want non-nil empty slice for JSON []")
	}
	if len(resp2.WebResults) != 0 || len(resp2.Citations) != 7 || resp2.Answer != "" {
		t.Fatalf("continuation web results/citations/answer = %d/%d/%q, want 0/7/empty", len(resp2.WebResults), len(resp2.Citations), resp2.Answer)
	}
	if resp2.Evidence == nil || !strSliceEqual(resp2.Evidence.ProvidersConsulted, []string{"tavily", "exa"}) {
		t.Fatalf("continuation evidence = %+v, want providers retained", resp2.Evidence)
	}
	for i := range resp1.Citations {
		if resp2.Citations[i] != resp1.Citations[i] {
			t.Fatalf("continuation citation[%d] = %+v, want %+v", i, resp2.Citations[i], resp1.Citations[i])
		}
	}

	resp3, err := agg.Research(context.Background(), research.Request{Cursor: cursorToken})
	if err != nil {
		t.Fatalf("empty-query continuation error = %v", err)
	}
	if got := pageURLs(resp3.ScrapedPages); !strSliceEqual(got, urls[5:]) {
		t.Fatalf("empty-query continuation URLs = %v, want %v", got, urls[5:])
	}
	if len(searcher.Calls()) != 1 {
		t.Fatalf("searcher calls = %d, want 1 (continuations use cache)", len(searcher.Calls()))
	}
	if len(extractor.Calls()) != 7 {
		t.Fatalf("extractor calls = %d, want 7 (continuations do not scrape)", len(extractor.Calls()))
	}
}

func TestResearchPaginationCursorChainAndSizes(t *testing.T) {
	t.Parallel()
	const secret = "research-chain-secret"

	newPagedAgg := func(urls []string, opts research.Options) (*research.Aggregator, *stubSearcher, *stubExtractor) {
		searcher := &stubSearcher{fn: func(_ context.Context, req search.Request) (*search.Response, error) {
			return webResultsResponse(urls...), nil
		}}
		extractor := &stubExtractor{}
		return research.NewAggregatorWithOptions(searcher, extractor, opts), searcher, extractor
	}

	t.Run("chain reuses issued time and walks all pages", func(t *testing.T) {
		t.Parallel()
		urls := makeURLs(8)
		agg, searcher, extractor := newPagedAgg(urls, research.Options{CursorSecret: secret})
		resp1, err := agg.Research(context.Background(), research.Request{Query: "q", ScrapeTopN: 8, PageSize: 3})
		if err != nil {
			t.Fatalf("page1 error = %v", err)
		}
		if got := pageURLs(resp1.ScrapedPages); !strSliceEqual(got, urls[:3]) {
			t.Fatalf("page1 URLs = %v, want %v", got, urls[:3])
		}
		if resp1.Pagination == nil || resp1.Pagination.Page != 1 || resp1.Pagination.PageSize != 3 ||
			!resp1.Pagination.HasMore || resp1.Pagination.Cursor == "" {
			t.Fatalf("page1 Pagination = %+v", resp1.Pagination)
		}
		payload1 := decodeResearchCursor(t, secret, resp1.Pagination.Cursor)
		if payload1.Page != 2 || payload1.PageSize != 3 || payload1.Query != "q" {
			t.Fatalf("cursor1 payload = %+v", payload1)
		}

		resp2, err := agg.Research(context.Background(), research.Request{Query: "q", Cursor: resp1.Pagination.Cursor})
		if err != nil {
			t.Fatalf("page2 error = %v", err)
		}
		if got := pageURLs(resp2.ScrapedPages); !strSliceEqual(got, urls[3:6]) {
			t.Fatalf("page2 URLs = %v, want %v", got, urls[3:6])
		}
		if resp2.Pagination == nil || resp2.Pagination.Page != 2 || resp2.Pagination.PageSize != 3 ||
			!resp2.Pagination.HasMore || resp2.Pagination.Cursor == "" {
			t.Fatalf("page2 Pagination = %+v", resp2.Pagination)
		}
		payload2 := decodeResearchCursor(t, secret, resp2.Pagination.Cursor)
		if payload2.Page != 3 || payload2.PageSize != 3 ||
			payload2.Query != payload1.Query || payload2.CacheKey != payload1.CacheKey ||
			payload2.IssuedAt != payload1.IssuedAt {
			t.Fatalf("cursor2 payload = %+v, want page 3 reused issued time from %+v", payload2, payload1)
		}

		resp3, err := agg.Research(context.Background(), research.Request{Query: "q", Cursor: resp2.Pagination.Cursor})
		if err != nil {
			t.Fatalf("page3 error = %v", err)
		}
		if got := pageURLs(resp3.ScrapedPages); !strSliceEqual(got, urls[6:]) {
			t.Fatalf("page3 URLs = %v, want %v", got, urls[6:])
		}
		if resp3.Pagination == nil || resp3.Pagination.Page != 3 || resp3.Pagination.PageSize != 3 ||
			resp3.Pagination.HasMore || resp3.Pagination.Cursor != "" {
			t.Fatalf("page3 Pagination = %+v, want final page 3", resp3.Pagination)
		}
		if len(searcher.Calls()) != 1 || len(extractor.Calls()) != 8 {
			t.Fatalf("calls searcher=%d extractor=%d, want 1/8", len(searcher.Calls()), len(extractor.Calls()))
		}
	})

	t.Run("page size defaults options and request clamps", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			name          string
			opts          research.Options
			scrapeTopN    int
			requestPage   int
			wantPageLen   int
			wantPageSize  int
			wantHasPaging bool
		}{
			{name: "default page size five", scrapeTopN: 8, wantPageLen: 5, wantPageSize: 5, wantHasPaging: true},
			{name: "aggregator option page size three", opts: research.Options{PageSize: 3}, scrapeTopN: 8, wantPageLen: 3, wantPageSize: 3, wantHasPaging: true},
			{name: "request overrides aggregator option", opts: research.Options{PageSize: 3}, scrapeTopN: 6, requestPage: 2, wantPageLen: 2, wantPageSize: 2, wantHasPaging: true},
			{name: "negative request uses default", scrapeTopN: 7, requestPage: -4, wantPageLen: 5, wantPageSize: 5, wantHasPaging: true},
			{name: "page size one paginates", scrapeTopN: 3, requestPage: 1, wantPageLen: 1, wantPageSize: 1, wantHasPaging: true},
			{name: "page size ten covers ten without pagination", scrapeTopN: 10, requestPage: 10, wantPageLen: 10, wantPageSize: 0, wantHasPaging: false},
			{name: "request over max clamps to ten", scrapeTopN: 10, requestPage: 99, wantPageLen: 10, wantPageSize: 0, wantHasPaging: false},
			{name: "aggregator option over max clamps to ten", opts: research.Options{PageSize: 50}, scrapeTopN: 10, wantPageLen: 10, wantPageSize: 0, wantHasPaging: false},
			{name: "scrape top n within page size no pagination", scrapeTopN: 4, wantPageLen: 4, wantPageSize: 0, wantHasPaging: false},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				urls := makeURLs(tc.scrapeTopN)
				opts := tc.opts
				opts.CursorSecret = secret
				agg, _, _ := newPagedAgg(urls, opts)
				resp, err := agg.Research(context.Background(), research.Request{
					Query:      "q",
					ScrapeTopN: tc.scrapeTopN,
					PageSize:   tc.requestPage,
				})
				if err != nil {
					t.Fatalf("Research() error = %v", err)
				}
				if len(resp.ScrapedPages) != tc.wantPageLen {
					t.Fatalf("scraped pages = %d, want %d", len(resp.ScrapedPages), tc.wantPageLen)
				}
				if !tc.wantHasPaging {
					if resp.Pagination != nil {
						t.Fatalf("Pagination = %+v, want nil", resp.Pagination)
					}
					return
				}
				if resp.Pagination == nil || resp.Pagination.Page != 1 ||
					resp.Pagination.PageSize != tc.wantPageSize || !resp.Pagination.HasMore ||
					resp.Pagination.Cursor == "" {
					t.Fatalf("Pagination = %+v, want page 1 size %d has_more cursor", resp.Pagination, tc.wantPageSize)
				}
				if got := pageURLs(resp.ScrapedPages); !strSliceEqual(got, urls[:tc.wantPageLen]) {
					t.Fatalf("page URLs = %v, want %v", got, urls[:tc.wantPageLen])
				}
			})
		}
	})

	t.Run("continuation clamps forged oversized page size", func(t *testing.T) {
		t.Parallel()
		urls := makeURLs(10)
		agg, searcher, extractor := newPagedAgg(urls, research.Options{CursorSecret: secret})
		resp, err := agg.Research(context.Background(), research.Request{Query: "q", ScrapeTopN: 10})
		if err != nil {
			t.Fatalf("Research() error = %v", err)
		}
		if resp.Pagination == nil || resp.Pagination.Cursor == "" {
			t.Fatalf("Pagination = %+v, want cursor", resp.Pagination)
		}
		payload := decodeResearchCursor(t, secret, resp.Pagination.Cursor)
		forged := payload
		forged.Page = 2
		forged.PageSize = 15
		forged.IssuedAt = time.Now().UnixMilli()
		token := encodeResearchCursor(t, secret, forged)
		page, err := agg.Research(context.Background(), research.Request{Cursor: token})
		if err != nil {
			t.Fatalf("forged continuation error = %v", err)
		}
		if page.Pagination == nil || page.Pagination.Page != 2 || page.Pagination.PageSize != 10 ||
			page.Pagination.HasMore || page.Pagination.Cursor != "" {
			t.Fatalf("forged Pagination = %+v, want page 2 clamped size 10 final", page.Pagination)
		}
		if len(page.ScrapedPages) != 0 {
			t.Fatalf("forged page scraped pages = %d, want 0 beyond cached total", len(page.ScrapedPages))
		}
		if len(searcher.Calls()) != 1 || len(extractor.Calls()) != 10 {
			t.Fatalf("calls searcher=%d extractor=%d, want 1/10", len(searcher.Calls()), len(extractor.Calls()))
		}
	})
}

func TestResearchPaginationCursorErrors(t *testing.T) {
	t.Parallel()
	const secret = "research-error-secret"
	urls := makeURLs(7)
	searcher := &stubSearcher{fn: func(_ context.Context, req search.Request) (*search.Response, error) {
		return webResultsResponse(urls...), nil
	}}
	extractor := &stubExtractor{}
	agg := research.NewAggregatorWithOptions(searcher, extractor, research.Options{CursorSecret: secret})
	fresh, err := agg.Research(context.Background(), research.Request{Query: "q", ScrapeTopN: 7})
	if err != nil {
		t.Fatalf("fresh Research() error = %v", err)
	}
	if fresh.Pagination == nil || fresh.Pagination.Cursor == "" {
		t.Fatalf("Pagination = %+v, want cursor", fresh.Pagination)
	}
	token := fresh.Pagination.Cursor
	payload := decodeResearchCursor(t, secret, token)

	checkErr := func(t *testing.T, req research.Request, want error) {
		t.Helper()
		resp, err := agg.Research(context.Background(), req)
		if resp != nil {
			t.Fatalf("response = %+v, want nil", resp)
		}
		if !errors.Is(err, want) {
			t.Fatalf("error = %v, want %v", err, want)
		}
	}

	checkErr(t, research.Request{Cursor: "not-a-cursor"}, research.ErrInvalidCursor)
	checkErr(t, research.Request{Cursor: "abc"}, research.ErrInvalidCursor)

	tampered := []byte(token)
	if tampered[0] == 'A' {
		tampered[0] = 'B'
	} else {
		tampered[0] = 'A'
	}
	checkErr(t, research.Request{Cursor: string(tampered)}, research.ErrInvalidCursor)

	if resp, err := agg.Research(context.Background(), research.Request{Query: "different query", Cursor: token}); resp != nil {
		t.Fatalf("query-mismatch response = %+v, want nil", resp)
	} else {
		var contErr *research.InvalidContinuationError
		if !errors.As(err, &contErr) || contErr.Param != "query" || contErr.Message != "cursor does not match query" {
			t.Fatalf("query-mismatch error = %v (%T), want query InvalidContinuationError", err, err)
		}
	}

	badPageSize := payload
	badPageSize.PageSize = 0
	checkErr(t, research.Request{Cursor: encodeResearchCursor(t, secret, badPageSize)}, research.ErrInvalidCursor)
	badCacheKey := payload
	badCacheKey.CacheKey = ""
	checkErr(t, research.Request{Cursor: encodeResearchCursor(t, secret, badCacheKey)}, research.ErrInvalidCursor)

	otherSecret := research.NewAggregatorWithOptions(
		&stubSearcher{fn: func(_ context.Context, req search.Request) (*search.Response, error) {
			return webResultsResponse(urls...), nil
		}},
		&stubExtractor{},
		research.Options{CursorSecret: "different-secret"},
	)
	if resp, err := otherSecret.Research(context.Background(), research.Request{Cursor: token}); resp != nil || !errors.Is(err, research.ErrInvalidCursor) {
		t.Fatalf("wrong-secret continuation = %+v, %v; want ErrInvalidCursor", resp, err)
	}

	expired := payload
	expired.IssuedAt = time.Now().Add(-2 * time.Hour).UnixMilli()
	checkErr(t, research.Request{Cursor: encodeResearchCursor(t, secret, expired)}, research.ErrCursorExpired)

	cacheMissSearcher := &stubSearcher{}
	cacheMissExtractor := &stubExtractor{}
	cacheMissAgg := research.NewAggregatorWithOptions(cacheMissSearcher, cacheMissExtractor, research.Options{CursorSecret: secret})
	if resp, err := cacheMissAgg.Research(context.Background(), research.Request{Cursor: token}); resp != nil || !errors.Is(err, research.ErrCursorExpired) {
		t.Fatalf("cache-miss continuation = %+v, %v; want ErrCursorExpired", resp, err)
	}
	if len(cacheMissSearcher.Calls()) != 0 || len(cacheMissExtractor.Calls()) != 0 {
		t.Fatalf("cache-miss calls searcher=%d extractor=%d, want 0/0", len(cacheMissSearcher.Calls()), len(cacheMissExtractor.Calls()))
	}
	if len(searcher.Calls()) != 1 || len(extractor.Calls()) != 7 {
		t.Fatalf("original calls searcher=%d extractor=%d, want 1/7", len(searcher.Calls()), len(extractor.Calls()))
	}
}

func TestResearchNoPaginationForSmallPage(t *testing.T) {
	t.Parallel()
	urls := makeURLs(4)
	searcher := &stubSearcher{fn: func(_ context.Context, req search.Request) (*search.Response, error) {
		return webResultsResponse(urls...), nil
	}}
	extractor := &stubExtractor{}
	agg := research.NewAggregator(searcher, extractor)
	for call := range 2 {
		resp, err := agg.Research(context.Background(), research.Request{Query: "q", ScrapeTopN: 4})
		if err != nil {
			t.Fatalf("call %d error = %v", call, err)
		}
		if len(resp.ScrapedPages) != 4 {
			t.Fatalf("call %d scraped pages = %d, want 4", call, len(resp.ScrapedPages))
		}
		if resp.Pagination != nil {
			t.Fatalf("call %d Pagination = %+v, want nil when within page size", call, resp.Pagination)
		}
	}
	if len(searcher.Calls()) != 2 || len(extractor.Calls()) != 8 {
		t.Fatalf("calls searcher=%d extractor=%d, want 2/8 fresh executions", len(searcher.Calls()), len(extractor.Calls()))
	}
}

func TestResearchSynthesize(t *testing.T) {
	t.Parallel()

	t.Run("valid answer captures deduped sources", func(t *testing.T) {
		t.Parallel()
		webResults := []provider.SearchResult{
			{Title: "A", URL: "https://a.test/1?utm_source=x", Snippet: "sa"},
			{Title: "A dup", URL: "https://a.test/1/", Snippet: "dupe"},
			{Title: "B", URL: "https://b.test/2", Snippet: "sb"},
		}
		searcher := &stubSearcher{fn: func(_ context.Context, req search.Request) (*search.Response, error) {
			return &search.Response{Query: req.Query, ProviderUsed: "tavily", Results: webResults}, nil
		}}
		synth := &stubSynthesizer{fn: func(context.Context, string, []provider.Citation) (string, error) {
			return "  Answer based on [1] and [2].  ", nil
		}}
		agg := research.NewAggregatorWithOptions(searcher, &stubExtractor{}, research.Options{Synthesizer: synth})
		resp, err := agg.Research(context.Background(), research.Request{Query: "q", Synthesize: true})
		if err != nil {
			t.Fatalf("Research() error = %v", err)
		}
		if resp.Answer != "Answer based on [1] and [2]." {
			t.Fatalf("Answer = %q, want trimmed synthesized answer", resp.Answer)
		}
		if resp.Pagination != nil {
			t.Fatalf("Pagination = %+v, want nil for single page", resp.Pagination)
		}
		wantCitations := []provider.Citation{
			{Title: "A", URL: "https://a.test/1?utm_source=x", Snippet: "sa"},
			{Title: "B", URL: "https://b.test/2", Snippet: "sb"},
		}
		if len(resp.Citations) != len(wantCitations) {
			t.Fatalf("response citations = %+v, want %+v", resp.Citations, wantCitations)
		}
		for i := range wantCitations {
			if resp.Citations[i] != wantCitations[i] {
				t.Fatalf("citation[%d] = %+v, want %+v", i, resp.Citations[i], wantCitations[i])
			}
		}
		calls := synth.Calls()
		if len(calls) != 1 || calls[0].query != "q" {
			t.Fatalf("synth calls = %+v, want one call for q", calls)
		}
		wantSynthCitations := []provider.Citation{
			{
				Title:   "A",
				URL:     "https://a.test/1?utm_source=x",
				Snippet: "sa",
				Content: strings.TrimSpace(goodScrapedContent("https://a.test/1?utm_source=x")),
			},
			{Title: "B", URL: "https://b.test/2", Snippet: "sb"},
		}
		if len(calls[0].citations) != len(wantSynthCitations) {
			t.Fatalf("synth citations = %+v, want %+v", calls[0].citations, wantSynthCitations)
		}
		for i := range wantSynthCitations {
			if calls[0].citations[i] != wantSynthCitations[i] {
				t.Fatalf("synth citation[%d] = %+v, want %+v", i, calls[0].citations[i], wantSynthCitations[i])
			}
		}
	})

	t.Run("enriches from scraped page then web result content", func(t *testing.T) {
		t.Parallel()
		webResults := []provider.SearchResult{
			{Title: "A", URL: "https://a.test/1", Snippet: "sa", Content: "web result content A"},
			{Title: "B", URL: "https://b.test/2", Snippet: "sb", Content: "  web result content B  "},
			{Title: "C", URL: "https://c.test/3", Snippet: "sc"},
		}
		searcher := &stubSearcher{fn: func(_ context.Context, req search.Request) (*search.Response, error) {
			return &search.Response{Query: req.Query, ProviderUsed: "tavily", Results: webResults}, nil
		}}
		extractor := &stubExtractor{fn: func(_ context.Context, url string, _ extract.ExtractOptions) (provider.ExtractResult, error) {
			return provider.ExtractResult{
				URL:     url,
				Title:   "Scraped A",
				Content: "scraped content A",
			}, nil
		}}
		synth := &stubSynthesizer{fn: func(context.Context, string, []provider.Citation) (string, error) {
			return "Answer cites [1] and [2].", nil
		}}
		agg := research.NewAggregatorWithOptions(searcher, extractor, research.Options{Synthesizer: synth})
		resp, err := agg.Research(context.Background(), research.Request{Query: "q", Synthesize: true})
		if err != nil {
			t.Fatalf("Research() error = %v", err)
		}
		if resp.Answer != "Answer cites [1] and [2]." {
			t.Fatalf("Answer = %q, want synthesized answer", resp.Answer)
		}
		wantRespCitations := []provider.Citation{
			{Title: "A", URL: "https://a.test/1", Snippet: "sa"},
			{Title: "B", URL: "https://b.test/2", Snippet: "sb"},
			{Title: "C", URL: "https://c.test/3", Snippet: "sc"},
		}
		if len(resp.Citations) != len(wantRespCitations) {
			t.Fatalf("response citations = %+v, want %+v", resp.Citations, wantRespCitations)
		}
		for i := range wantRespCitations {
			if resp.Citations[i] != wantRespCitations[i] {
				t.Fatalf("citation[%d] = %+v, want %+v", i, resp.Citations[i], wantRespCitations[i])
			}
		}
		calls := synth.Calls()
		if len(calls) != 1 {
			t.Fatalf("synth calls = %d, want 1", len(calls))
		}
		wantSynthCitations := []provider.Citation{
			{Title: "A", URL: "https://a.test/1", Snippet: "sa", Content: "scraped content A"},
			{Title: "B", URL: "https://b.test/2", Snippet: "sb", Content: "web result content B"},
			{Title: "C", URL: "https://c.test/3", Snippet: "sc"},
		}
		if len(calls[0].citations) != len(wantSynthCitations) {
			t.Fatalf("synth citations = %+v, want %+v", calls[0].citations, wantSynthCitations)
		}
		for i := range wantSynthCitations {
			if calls[0].citations[i] != wantSynthCitations[i] {
				t.Fatalf("synth citation[%d] = %+v, want %+v", i, calls[0].citations[i], wantSynthCitations[i])
			}
		}
		if got := extractor.Calls(); len(got) != 1 || got[0].url != "https://a.test/1" {
			t.Fatalf("extractor calls = %+v, want only first web result", got)
		}
	})

	t.Run("excerpt fallback when scraped content is blank", func(t *testing.T) {
		t.Parallel()
		const pageURL = "https://a.test/blank"
		searcher := &stubSearcher{fn: func(_ context.Context, req search.Request) (*search.Response, error) {
			return &search.Response{
				Query:        req.Query,
				ProviderUsed: "tavily",
				Results: []provider.SearchResult{
					{Title: "A", URL: pageURL, Snippet: "sa", Content: "web result content"},
				},
			}, nil
		}}
		extractor := &stubExtractor{fn: func(_ context.Context, url string, _ extract.ExtractOptions) (provider.ExtractResult, error) {
			return provider.ExtractResult{
				URL:     url,
				Title:   "Blank",
				Content: strings.Repeat(" ", 350),
			}, nil
		}}
		synth := &stubSynthesizer{fn: func(context.Context, string, []provider.Citation) (string, error) {
			return "Answer [1].", nil
		}}
		agg := research.NewAggregatorWithOptions(searcher, extractor, research.Options{Synthesizer: synth})
		resp, err := agg.Research(context.Background(), research.Request{Query: "q", Synthesize: true})
		if err != nil {
			t.Fatalf("Research() error = %v", err)
		}
		if len(resp.ScrapedPages) != 1 {
			t.Fatalf("scraped pages = %d, want 1", len(resp.ScrapedPages))
		}
		if resp.ScrapedPages[0].Excerpt != "..." || strings.TrimSpace(resp.ScrapedPages[0].Content) != "" {
			t.Fatalf("scraped page = %+v, want blank content with ... excerpt", resp.ScrapedPages[0])
		}
		if resp.Citations[0] != (provider.Citation{Title: "A", URL: pageURL, Snippet: "sa"}) {
			t.Fatalf("response citation = %+v, want snippet-only citation", resp.Citations[0])
		}
		calls := synth.Calls()
		if len(calls) != 1 || len(calls[0].citations) != 1 {
			t.Fatalf("synth calls = %+v, want one call with one citation", calls)
		}
		if got := calls[0].citations[0].Content; got != "..." {
			t.Fatalf("synth citation content = %q, want excerpt fallback %q", got, "...")
		}
	})

	t.Run("synthesis runs under research deadline", func(t *testing.T) {
		t.Parallel()
		var (
			hasDeadline bool
			remaining   time.Duration
			ctxErr      error
		)
		searcher := &stubSearcher{fn: func(_ context.Context, req search.Request) (*search.Response, error) {
			return webResultsResponse("https://a.test/1"), nil
		}}
		synth := &stubSynthesizer{fn: func(ctx context.Context, _ string, _ []provider.Citation) (string, error) {
			deadline, ok := ctx.Deadline()
			hasDeadline = ok
			if ok {
				remaining = time.Until(deadline)
			}
			ctxErr = ctx.Err()
			return "Answer [1].", nil
		}}
		agg := research.NewAggregatorWithOptions(searcher, &stubExtractor{}, research.Options{Synthesizer: synth})
		resp, err := agg.Research(context.Background(), research.Request{Query: "q", Synthesize: true})
		if err != nil {
			t.Fatalf("Research() error = %v", err)
		}
		if resp.Answer != "Answer [1]." {
			t.Fatalf("Answer = %q, want Answer [1].", resp.Answer)
		}
		if !hasDeadline {
			t.Fatal("synthesizer context has no deadline, want research budget deadline")
		}
		if remaining <= 30*time.Second || remaining > 60*time.Second {
			t.Fatalf("synthesizer deadline remaining = %v, want in (30s, 60s]", remaining)
		}
		if ctxErr != nil {
			t.Fatalf("synthesizer context error = %v, want nil", ctxErr)
		}
	})

	t.Run("parent cancellation inside synthesis returns context error", func(t *testing.T) {
		t.Parallel()
		callerCtx, cancel := context.WithCancel(context.Background())
		defer cancel()
		var synthCtxErr error
		searcher := &stubSearcher{fn: func(_ context.Context, req search.Request) (*search.Response, error) {
			return webResultsResponse("https://a.test/1"), nil
		}}
		synth := &stubSynthesizer{fn: func(ctx context.Context, _ string, _ []provider.Citation) (string, error) {
			cancel()
			synthCtxErr = ctx.Err()
			return "", ctx.Err()
		}}
		agg := research.NewAggregatorWithOptions(searcher, &stubExtractor{}, research.Options{Synthesizer: synth})
		resp, err := agg.Research(callerCtx, research.Request{Query: "q", Synthesize: true})
		if resp != nil {
			t.Fatalf("response = %+v, want nil on cancellation", resp)
		}
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("error = %v, want wrapped context.Canceled", err)
		}
		if synthCtxErr != context.Canceled {
			t.Fatalf("synthesizer context error after parent cancel = %v, want context.Canceled", synthCtxErr)
		}
	})

	t.Run("sources capped at twenty", func(t *testing.T) {
		t.Parallel()
		results := make([]provider.SearchResult, 24)
		for i := range results {
			results[i] = provider.SearchResult{
				Title:   fmt.Sprintf("Title %d", i),
				URL:     fmt.Sprintf("https://many.test/%d", i),
				Snippet: fmt.Sprintf("Snippet %d", i),
			}
		}
		searcher := &stubSearcher{fn: func(_ context.Context, req search.Request) (*search.Response, error) {
			return &search.Response{Query: req.Query, ProviderUsed: "tavily", Results: results}, nil
		}}
		synth := &stubSynthesizer{fn: func(context.Context, string, []provider.Citation) (string, error) {
			return "Answer cites [20].", nil
		}}
		agg := research.NewAggregatorWithOptions(searcher, &stubExtractor{}, research.Options{Synthesizer: synth})
		resp, err := agg.Research(context.Background(), research.Request{Query: "q", Synthesize: true})
		if err != nil {
			t.Fatalf("Research() error = %v", err)
		}
		if resp.Answer != "Answer cites [20]." {
			t.Fatalf("Answer = %q, want capped citation source answer", resp.Answer)
		}
		calls := synth.Calls()
		if len(calls) != 1 || len(calls[0].citations) != 20 {
			t.Fatalf("synth citations = %d, want 20", len(calls[0].citations))
		}
		if calls[0].citations[0].URL != "https://many.test/0" ||
			calls[0].citations[19].URL != "https://many.test/19" {
			t.Fatalf("synth citations bounds = %q..%q", calls[0].citations[0].URL, calls[0].citations[19].URL)
		}
	})

	t.Run("nil synthesizer returns unavailable error before search", func(t *testing.T) {
		t.Parallel()
		searcher := &stubSearcher{fn: func(_ context.Context, req search.Request) (*search.Response, error) {
			return &search.Response{Query: req.Query, ProviderUsed: "tavily", Results: []provider.SearchResult{}}, nil
		}}
		extractor := &stubExtractor{}
		agg := research.NewAggregator(searcher, extractor)
		resp, err := agg.Research(context.Background(), research.Request{Query: "q", Synthesize: true})
		if resp != nil {
			t.Fatalf("response = %+v, want nil", resp)
		}
		if !errors.Is(err, research.ErrSynthesisUnavailable) || !strings.Contains(err.Error(), "research synthesis is not configured") {
			t.Fatalf("error = %v, want ErrSynthesisUnavailable with not configured hint", err)
		}
		if len(searcher.Calls()) != 0 || len(extractor.Calls()) != 0 {
			t.Fatalf("calls searcher=%d extractor=%d, want 0/0 before synthesis preflight error", len(searcher.Calls()), len(extractor.Calls()))
		}
	})

	t.Run("invalid citations rejected without answer", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			name     string
			answer   string
			wantPart string
		}{
			{name: "no markers", answer: "no citation markers here", wantPart: "no citation markers"},
			{name: "out of range high", answer: "bad [3]", wantPart: "outside source range 1..2"},
			{name: "zero index", answer: "bad [0]", wantPart: "outside source range 1..2"},
			{name: "non numeric marker", answer: "bad [x]", wantPart: "no citation markers"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				searcher := &stubSearcher{fn: func(_ context.Context, req search.Request) (*search.Response, error) {
					return webResultsResponse("https://a.test/1", "https://b.test/2"), nil
				}}
				synth := &stubSynthesizer{fn: func(context.Context, string, []provider.Citation) (string, error) {
					return tc.answer, nil
				}}
				agg := research.NewAggregatorWithOptions(searcher, &stubExtractor{}, research.Options{Synthesizer: synth})
				resp, err := agg.Research(context.Background(), research.Request{Query: "q", Synthesize: true})
				if resp != nil {
					t.Fatalf("response = %+v, want nil", resp)
				}
				if err == nil || !strings.Contains(err.Error(), "synthesis citations invalid") ||
					!strings.Contains(err.Error(), tc.wantPart) {
					t.Fatalf("error = %v, want synthesis citations invalid with %q", err, tc.wantPart)
				}
			})
		}
	})

	t.Run("synthesis provider error is wrapped", func(t *testing.T) {
		t.Parallel()
		sentinel := errors.New("vendor boom")
		searcher := &stubSearcher{fn: func(_ context.Context, req search.Request) (*search.Response, error) {
			return webResultsResponse("https://a.test/1"), nil
		}}
		synth := &stubSynthesizer{fn: func(context.Context, string, []provider.Citation) (string, error) {
			return "", sentinel
		}}
		agg := research.NewAggregatorWithOptions(searcher, &stubExtractor{}, research.Options{Synthesizer: synth})
		resp, err := agg.Research(context.Background(), research.Request{Query: "q", Synthesize: true})
		if resp != nil {
			t.Fatalf("response = %+v, want nil", resp)
		}
		if err == nil || !errors.Is(err, sentinel) || !strings.Contains(err.Error(), "research synthesis failed") {
			t.Fatalf("error = %v, want wrapped synthesis failure", err)
		}
	})

	t.Run("cursor with synthesize rejected without calling synthesizer", func(t *testing.T) {
		t.Parallel()
		const secret = "synth-cursor-secret"
		urls := makeURLs(7)
		searcher := &stubSearcher{fn: func(_ context.Context, req search.Request) (*search.Response, error) {
			return webResultsResponse(urls...), nil
		}}
		synth := &stubSynthesizer{}
		agg := research.NewAggregatorWithOptions(searcher, &stubExtractor{}, research.Options{
			CursorSecret: secret,
			Synthesizer:  synth,
		})
		fresh, err := agg.Research(context.Background(), research.Request{Query: "q", ScrapeTopN: 7})
		if err != nil {
			t.Fatalf("fresh Research() error = %v", err)
		}
		if fresh.Pagination == nil || fresh.Pagination.Cursor == "" {
			t.Fatalf("Pagination = %+v, want cursor", fresh.Pagination)
		}
		resp, err := agg.Research(context.Background(), research.Request{
			Cursor:     fresh.Pagination.Cursor,
			Synthesize: true,
		})
		if resp != nil {
			t.Fatalf("response = %+v, want nil", resp)
		}
		if !errors.Is(err, research.ErrSynthesizeWithCursor) {
			t.Fatalf("error = %v, want ErrSynthesizeWithCursor", err)
		}
		if len(synth.Calls()) != 0 {
			t.Fatalf("synth calls = %d, want 0", len(synth.Calls()))
		}
	})

	t.Run("pagination keeps answer on page one and omits on continuation", func(t *testing.T) {
		t.Parallel()
		const secret = "synth-page-secret"
		urls := makeURLs(7)
		searcher := &stubSearcher{fn: func(_ context.Context, req search.Request) (*search.Response, error) {
			return webResultsResponse(urls...), nil
		}}
		synth := &stubSynthesizer{fn: func(context.Context, string, []provider.Citation) (string, error) {
			return "  Cited answer [1].  ", nil
		}}
		agg := research.NewAggregatorWithOptions(searcher, &stubExtractor{}, research.Options{
			CursorSecret: secret,
			Synthesizer:  synth,
		})
		resp1, err := agg.Research(context.Background(), research.Request{
			Query:      "q",
			ScrapeTopN: 7,
			Synthesize: true,
		})
		if err != nil {
			t.Fatalf("page1 Research() error = %v", err)
		}
		if resp1.Answer != "Cited answer [1]." {
			t.Fatalf("page1 Answer = %q, want cited answer", resp1.Answer)
		}
		if resp1.Pagination == nil || !resp1.Pagination.HasMore || resp1.Pagination.Cursor == "" {
			t.Fatalf("page1 Pagination = %+v, want has_more cursor", resp1.Pagination)
		}
		resp2, err := agg.Research(context.Background(), research.Request{
			Query:  "q",
			Cursor: resp1.Pagination.Cursor,
		})
		if err != nil {
			t.Fatalf("continuation Research() error = %v", err)
		}
		if resp2.Answer != "" {
			t.Fatalf("continuation Answer = %q, want omitted", resp2.Answer)
		}
		if len(resp2.ScrapedPages) != 2 || resp2.Pagination == nil || resp2.Pagination.HasMore {
			t.Fatalf("continuation pages/pagination = %d/%+v, want final 2 pages", len(resp2.ScrapedPages), resp2.Pagination)
		}
		if len(synth.Calls()) != 1 {
			t.Fatalf("synth calls = %d, want 1 (continuation must not re-synthesize)", len(synth.Calls()))
		}
	})
}

func TestResearchProgress(t *testing.T) {
	t.Parallel()

	t.Run("fresh reports steps zero through three", func(t *testing.T) {
		t.Parallel()
		pageURL := "https://site.test/page"
		searcher := &stubSearcher{fn: func(_ context.Context, req search.Request) (*search.Response, error) {
			return webResultsResponse(pageURL), nil
		}}
		agg := research.NewAggregator(searcher, &stubExtractor{})
		var events []research.Progress
		_, err := agg.Research(context.Background(), research.Request{
			Query:      "q",
			ScrapeTopN: 1,
			OnProgress: func(p research.Progress) { events = append(events, p) },
		})
		if err != nil {
			t.Fatalf("Research() error = %v", err)
		}
		if len(events) != 4 {
			t.Fatalf("progress events = %+v, want 4", events)
		}
		for i, event := range events {
			if event.Step != i || event.Total != 3 || event.Message == "" {
				t.Fatalf("event[%d] = %+v, want step %d total 3 non-empty message", i, event, i)
			}
		}
	})

	t.Run("continuation reports completion only", func(t *testing.T) {
		t.Parallel()
		const secret = "progress-secret"
		urls := makeURLs(7)
		searcher := &stubSearcher{fn: func(_ context.Context, req search.Request) (*search.Response, error) {
			return webResultsResponse(urls...), nil
		}}
		agg := research.NewAggregatorWithOptions(searcher, &stubExtractor{}, research.Options{CursorSecret: secret})
		fresh, err := agg.Research(context.Background(), research.Request{Query: "q", ScrapeTopN: 7})
		if err != nil {
			t.Fatalf("fresh Research() error = %v", err)
		}
		if fresh.Pagination == nil || fresh.Pagination.Cursor == "" {
			t.Fatalf("Pagination = %+v, want cursor", fresh.Pagination)
		}
		var events []research.Progress
		_, err = agg.Research(context.Background(), research.Request{
			Cursor:     fresh.Pagination.Cursor,
			OnProgress: func(p research.Progress) { events = append(events, p) },
		})
		if err != nil {
			t.Fatalf("continuation Research() error = %v", err)
		}
		if len(events) != 1 || events[0].Step != 3 || events[0].Total != 3 || events[0].Message == "" {
			t.Fatalf("continuation progress = %+v, want single completion event", events)
		}
	})
}

func TestResearchPaginationConcurrentPages(t *testing.T) {
	t.Parallel()
	const secret = "concurrent-secret"
	const workers = 6
	urls := makeURLs(7)
	searcher := &stubSearcher{fn: func(_ context.Context, req search.Request) (*search.Response, error) {
		return webResultsResponse(urls...), nil
	}}
	extractor := &stubExtractor{}
	agg := research.NewAggregatorWithOptions(searcher, extractor, research.Options{CursorSecret: secret})

	type outcome struct {
		resp *research.Response
		err  error
	}
	freshOut := make([]outcome, workers)
	var wg sync.WaitGroup
	for i := range workers {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			resp, err := agg.Research(context.Background(), research.Request{Query: "same query", ScrapeTopN: 7})
			freshOut[i] = outcome{resp: resp, err: err}
		}(i)
	}
	wg.Wait()
	cursors := make([]string, workers)
	for i, out := range freshOut {
		if out.err != nil {
			t.Fatalf("fresh[%d] error = %v", i, out.err)
		}
		if len(out.resp.ScrapedPages) != 5 || out.resp.Pagination == nil ||
			out.resp.Pagination.Page != 1 || out.resp.Pagination.PageSize != 5 ||
			!out.resp.Pagination.HasMore || out.resp.Pagination.Cursor == "" {
			t.Fatalf("fresh[%d] response = %+v", i, out.resp)
		}
		cursors[i] = out.resp.Pagination.Cursor
	}

	contOut := make([]outcome, workers)
	for i := range workers {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			resp, err := agg.Research(context.Background(), research.Request{Query: "same query", Cursor: cursors[i]})
			contOut[i] = outcome{resp: resp, err: err}
		}(i)
	}
	wg.Wait()
	for i, out := range contOut {
		if out.err != nil {
			t.Fatalf("continuation[%d] error = %v", i, out.err)
		}
		if len(out.resp.ScrapedPages) != 2 || out.resp.Pagination == nil ||
			out.resp.Pagination.Page != 2 || out.resp.Pagination.PageSize != 5 ||
			out.resp.Pagination.HasMore {
			t.Fatalf("continuation[%d] response = %+v", i, out.resp)
		}
		if out.resp.Evidence == nil || !strSliceEqual(out.resp.Evidence.ProvidersConsulted, []string{"tavily"}) {
			t.Fatalf("continuation[%d] evidence = %+v, want [tavily]", i, out.resp.Evidence)
		}
	}
	if len(searcher.Calls()) != workers {
		t.Fatalf("searcher calls = %d, want %d fresh calls", len(searcher.Calls()), workers)
	}
	if len(extractor.Calls()) != workers*7 {
		t.Fatalf("extractor calls = %d, want %d fresh scrapes", len(extractor.Calls()), workers*7)
	}
}

func TestResearchSmallPageDoesNotOverwritePageCache(t *testing.T) {
	t.Parallel()
	const secret = "no-cache-secret"
	urls := makeURLs(7)
	var mu sync.Mutex
	calls := 0
	searcher := &stubSearcher{fn: func(_ context.Context, req search.Request) (*search.Response, error) {
		mu.Lock()
		calls++
		n := calls
		mu.Unlock()
		if n == 1 {
			return webResultsResponse(urls...), nil
		}
		return webResultsResponse(urls[:4]...), nil
	}}
	extractor := &stubExtractor{}
	agg := research.NewAggregatorWithOptions(searcher, extractor, research.Options{CursorSecret: secret})

	first, err := agg.Research(context.Background(), research.Request{Query: "q", ScrapeTopN: 7, PageSize: 3})
	if err != nil {
		t.Fatalf("first Research() error = %v", err)
	}
	if len(first.ScrapedPages) != 3 || first.Pagination == nil || first.Pagination.Cursor == "" {
		t.Fatalf("first response pages/pagination = %d/%+v", len(first.ScrapedPages), first.Pagination)
	}
	token := first.Pagination.Cursor

	// Same research basis, but this time the result fits in the requested page
	// size, so it must not touch the cached full response for that basis.
	second, err := agg.Research(context.Background(), research.Request{Query: "q", ScrapeTopN: 7, PageSize: 10})
	if err != nil {
		t.Fatalf("second Research() error = %v", err)
	}
	if len(second.ScrapedPages) != 4 || second.Pagination != nil {
		t.Fatalf("second response pages/pagination = %d/%+v, want 4 pages without pagination",
			len(second.ScrapedPages), second.Pagination)
	}

	cont, err := agg.Research(context.Background(), research.Request{Query: "q", Cursor: token})
	if err != nil {
		t.Fatalf("continuation error = %v", err)
	}
	if got := pageURLs(cont.ScrapedPages); !strSliceEqual(got, urls[3:6]) {
		t.Fatalf("continuation URLs = %v, want %v (cached full response must remain intact)", got, urls[3:6])
	}
	if cont.Pagination == nil || cont.Pagination.Page != 2 || cont.Pagination.PageSize != 3 ||
		!cont.Pagination.HasMore || cont.Pagination.Cursor == "" {
		t.Fatalf("continuation Pagination = %+v, want page 2 size 3 has_more cursor", cont.Pagination)
	}
	if len(searcher.Calls()) != 2 || len(extractor.Calls()) != 11 {
		t.Fatalf("calls searcher=%d extractor=%d, want 2/11", len(searcher.Calls()), len(extractor.Calls()))
	}
}

func TestResearchFreshRerunSnapshotsAreIsolated(t *testing.T) {
	t.Parallel()
	const secret = "snapshot-isolation-secret"
	urlsA := makeURLs(7)
	urlsB := makeURLs(7)
	for i := range urlsB {
		urlsB[i] = fmt.Sprintf("https://rerun.test/%02d", i+1)
	}
	var (
		mu     sync.Mutex
		active = urlsA
	)
	searcher := &stubSearcher{fn: func(_ context.Context, req search.Request) (*search.Response, error) {
		mu.Lock()
		urls := append([]string(nil), active...)
		mu.Unlock()
		return &search.Response{Query: req.Query, ProviderUsed: "tavily", Results: webResultsResponse(urls...).Results}, nil
	}}
	extractor := &stubExtractor{}
	agg := research.NewAggregatorWithOptions(searcher, extractor, research.Options{CursorSecret: secret})

	first, err := agg.Research(context.Background(), research.Request{Query: "same query", ScrapeTopN: 7})
	if err != nil {
		t.Fatalf("first Research() error = %v", err)
	}
	if first.Pagination == nil || first.Pagination.Cursor == "" ||
		len(first.ScrapedPages) != 5 {
		t.Fatalf("first response pages/pagination = %d/%+v, want 5 pages with cursor",
			len(first.ScrapedPages), first.Pagination)
	}
	if got := pageURLs(first.ScrapedPages); !strSliceEqual(got, urlsA[:5]) {
		t.Fatalf("first page URLs = %v, want %v", got, urlsA[:5])
	}

	mu.Lock()
	active = urlsB
	mu.Unlock()

	second, err := agg.Research(context.Background(), research.Request{Query: "same query", ScrapeTopN: 7})
	if err != nil {
		t.Fatalf("second Research() error = %v", err)
	}
	if second.Pagination == nil || second.Pagination.Cursor == "" ||
		len(second.ScrapedPages) != 5 {
		t.Fatalf("second response pages/pagination = %d/%+v, want 5 pages with cursor",
			len(second.ScrapedPages), second.Pagination)
	}
	if got := pageURLs(second.ScrapedPages); !strSliceEqual(got, urlsB[:5]) {
		t.Fatalf("second page URLs = %v, want %v", got, urlsB[:5])
	}

	firstPayload := decodeResearchCursor(t, secret, first.Pagination.Cursor)
	secondPayload := decodeResearchCursor(t, secret, second.Pagination.Cursor)
	if firstPayload.CacheKey == secondPayload.CacheKey {
		t.Fatalf("fresh rerun reused cache key %q, want isolated snapshot keys", firstPayload.CacheKey)
	}
	if firstPayload.Page != 2 || secondPayload.Page != 2 ||
		firstPayload.Query != "same query" || secondPayload.Query != "same query" {
		t.Fatalf("cursor payloads = %+v and %+v, want page 2 same query", firstPayload, secondPayload)
	}

	firstCont, err := agg.Research(context.Background(), research.Request{
		Query:  "same query",
		Cursor: first.Pagination.Cursor,
	})
	if err != nil {
		t.Fatalf("first continuation error = %v", err)
	}
	if got := pageURLs(firstCont.ScrapedPages); !strSliceEqual(got, urlsA[5:]) {
		t.Fatalf("first continuation URLs = %v, want %v", got, urlsA[5:])
	}
	if firstCont.Pagination == nil || firstCont.Pagination.Page != 2 || firstCont.Pagination.HasMore {
		t.Fatalf("first continuation Pagination = %+v, want final page 2", firstCont.Pagination)
	}

	secondCont, err := agg.Research(context.Background(), research.Request{
		Query:  "same query",
		Cursor: second.Pagination.Cursor,
	})
	if err != nil {
		t.Fatalf("second continuation error = %v", err)
	}
	if got := pageURLs(secondCont.ScrapedPages); !strSliceEqual(got, urlsB[5:]) {
		t.Fatalf("second continuation URLs = %v, want %v", got, urlsB[5:])
	}
	if secondCont.Pagination == nil || secondCont.Pagination.Page != 2 || secondCont.Pagination.HasMore {
		t.Fatalf("second continuation Pagination = %+v, want final page 2", secondCont.Pagination)
	}

	if len(searcher.Calls()) != 2 || len(extractor.Calls()) != 14 {
		t.Fatalf("calls searcher=%d extractor=%d, want 2/14", len(searcher.Calls()), len(extractor.Calls()))
	}
}

func TestResearchScrapedPageMetadata(t *testing.T) {
	t.Parallel()
	const pageURL = "https://site.test/meta"
	warnings := []string{"content truncated", "partial robots"}
	searcher := &stubSearcher{fn: func(_ context.Context, req search.Request) (*search.Response, error) {
		return webResultsResponse(pageURL), nil
	}}
	extractor := &stubExtractor{fn: func(_ context.Context, url string, _ extract.ExtractOptions) (provider.ExtractResult, error) {
		return provider.ExtractResult{
			URL:       url,
			Title:     "Meta",
			Content:   goodScrapedContent(url),
			Provider:  "firecrawl",
			Truncated: true,
			Warnings:  warnings,
		}, nil
	}}
	agg := research.NewAggregator(searcher, extractor)
	resp, err := agg.Research(context.Background(), research.Request{Query: "q", ScrapeTopN: 1})
	if err != nil {
		t.Fatalf("Research() error = %v", err)
	}
	if len(resp.ScrapedPages) != 1 {
		t.Fatalf("scraped pages = %d, want 1", len(resp.ScrapedPages))
	}
	page := resp.ScrapedPages[0]
	if page.Provider != "firecrawl" || !page.Truncated {
		t.Fatalf("scraped metadata = provider %q truncated %v, want firecrawl/true", page.Provider, page.Truncated)
	}
	if !strSliceEqual(page.Warnings, []string{"content truncated", "partial robots"}) {
		t.Fatalf("warnings = %v, want copied extract warnings", page.Warnings)
	}
	warnings[0] = "mutated"
	if !strSliceEqual(page.Warnings, []string{"content truncated", "partial robots"}) {
		t.Fatalf("warnings aliased extract result: %v", page.Warnings)
	}
	if resp.Evidence == nil || resp.Evidence.Partial {
		t.Fatalf("evidence = %+v, want non-partial", resp.Evidence)
	}
}

func TestResearchPartialScrapeBudgetPagination(t *testing.T) {
	t.Parallel()
	const secret = "partial-budget-secret"
	urls := makeURLs(7)
	providerErrs := []search.ProviderError{{
		Provider:  "exa",
		Message:   "Search is temporarily unavailable.",
		Error:     "timeout",
		Code:      provider.ErrorCodeTimeout,
		Retryable: true,
	}}
	searcher := &stubSearcher{fn: func(_ context.Context, req search.Request) (*search.Response, error) {
		resp := webResultsResponse(urls...)
		resp.ProviderErrors = providerErrs
		return resp, nil
	}}
	extractor := &stubExtractor{}
	agg := research.NewAggregatorWithOptions(searcher, extractor, research.Options{CursorSecret: secret})

	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	resp1, err := agg.Research(ctx, research.Request{Query: "q", ScrapeTopN: 7})
	if err != nil {
		t.Fatalf("fresh Research() error = %v", err)
	}
	if len(extractor.Calls()) != 0 {
		t.Fatalf("extractor calls = %d, want 0 when scrape budget is exhausted", len(extractor.Calls()))
	}
	if len(resp1.ScrapedPages) != 5 {
		t.Fatalf("page1 scraped pages = %d, want 5", len(resp1.ScrapedPages))
	}
	for i, page := range resp1.ScrapedPages {
		if page.URL != urls[i] || page.Error != "Scrape skipped: research time budget nearly exhausted" ||
			page.ErrorCode != provider.ErrorCodeTimeout || !page.Retryable {
			t.Fatalf("page1 scraped[%d] = %+v, want skipped timeout page for %q", i, page, urls[i])
		}
	}
	if resp1.Evidence == nil || !resp1.Evidence.Partial || resp1.Evidence.Summary == "" ||
		!strSliceEqual(resp1.Evidence.ProvidersConsulted, []string{"tavily"}) {
		t.Fatalf("page1 evidence = %+v, want partial evidence with summary and tavily", resp1.Evidence)
	}
	if len(resp1.Citations) != 7 || len(resp1.ProviderErrors) != 1 {
		t.Fatalf("page1 citations/provider errors = %d/%d, want 7/1", len(resp1.Citations), len(resp1.ProviderErrors))
	}
	if resp1.Pagination == nil || resp1.Pagination.Page != 1 || resp1.Pagination.PageSize != 5 ||
		resp1.Pagination.Total != 7 || !resp1.Pagination.HasMore || resp1.Pagination.Cursor == "" {
		t.Fatalf("page1 Pagination = %+v, want page 1 size 5 total 7 has_more cursor", resp1.Pagination)
	}

	resp2, err := agg.Research(context.Background(), research.Request{
		Query:  "q",
		Cursor: resp1.Pagination.Cursor,
	})
	if err != nil {
		t.Fatalf("continuation Research() error = %v", err)
	}
	if len(resp2.ScrapedPages) != 2 {
		t.Fatalf("page2 scraped pages = %d, want 2", len(resp2.ScrapedPages))
	}
	for i, page := range resp2.ScrapedPages {
		wantURL := urls[5+i]
		if page.URL != wantURL || page.ErrorCode != provider.ErrorCodeTimeout {
			t.Fatalf("page2 scraped[%d] = %+v, want skipped timeout page for %q", i, page, wantURL)
		}
	}
	if resp2.Evidence == nil || !resp2.Evidence.Partial || resp2.Evidence.Summary != resp1.Evidence.Summary ||
		!strSliceEqual(resp2.Evidence.ProvidersConsulted, []string{"tavily"}) {
		t.Fatalf("page2 evidence = %+v, want partial evidence preserved from page1 %+v", resp2.Evidence, resp1.Evidence)
	}
	if len(resp2.Citations) != 7 || len(resp2.ProviderErrors) != 1 {
		t.Fatalf("page2 citations/provider errors = %d/%d, want preserved 7/1", len(resp2.Citations), len(resp2.ProviderErrors))
	}
	if resp2.Pagination == nil || resp2.Pagination.Page != 2 || resp2.Pagination.PageSize != 5 ||
		resp2.Pagination.Total != 7 || resp2.Pagination.HasMore || resp2.Pagination.Cursor != "" {
		t.Fatalf("page2 Pagination = %+v, want final page 2 size 5 total 7 no more", resp2.Pagination)
	}
	if len(searcher.Calls()) != 1 || len(extractor.Calls()) != 0 {
		t.Fatalf("calls searcher=%d extractor=%d, want 1/0", len(searcher.Calls()), len(extractor.Calls()))
	}
}

func TestResearchCursorIsShortOpaque(t *testing.T) {
	t.Parallel()
	urls := makeURLs(3)
	searcher := &stubSearcher{fn: func(_ context.Context, req search.Request) (*search.Response, error) {
		return webResultsResponse(urls...), nil
	}}
	agg := research.NewAggregator(searcher, &stubExtractor{})
	first, err := agg.Research(context.Background(), research.Request{Query: "short cursor query", ScrapeTopN: 3, PageSize: 1})
	if err != nil {
		t.Fatalf("Research() error = %v", err)
	}
	if first.Pagination == nil || first.Pagination.Cursor == "" {
		t.Fatalf("Pagination = %+v, want cursor", first.Pagination)
	}
	token := first.Pagination.Cursor
	if len(token) != 32 || strings.ContainsAny(token, ". ") {
		t.Fatalf("cursor = %q (len %d), want 32-char opaque token", token, len(token))
	}
	if strings.Contains(token, "short") || strings.Contains(token, "cursor") {
		t.Fatalf("cursor %q leaks query text", token)
	}
	next, err := agg.Research(context.Background(), research.Request{Cursor: token})
	if err != nil {
		t.Fatalf("continuation error = %v", err)
	}
	if next.Pagination == nil || next.Pagination.Page != 2 || len(next.ScrapedPages) != 1 {
		t.Fatalf("continuation = %+v, want page 2 with one scraped page", next)
	}
}

func TestResearchPrefersAnswerCitationsAndEnrichesMetadata(t *testing.T) {
	t.Parallel()
	searcher := &stubSearcher{fn: func(_ context.Context, req search.Request) (*search.Response, error) {
		return &search.Response{
			Query:        req.Query,
			ProviderUsed: "tavily",
			Answer:       "Official answer [1].",
			Citations: []provider.Citation{
				{URL: "https://www.cited.test/release", Title: "Cited Release"},
			},
			Results: []provider.SearchResult{
				{URL: "https://web.test/page", Title: "Web Page", Snippet: "web snippet", Provider: "tavily"},
				{URL: "https://cited.test/release?ref=weeklyfoo", Title: "Cited Result", Snippet: "official snippet", Provider: "tavily"},
			},
		}, nil
	}}
	extractor := &stubExtractor{fn: func(_ context.Context, url string, _ extract.ExtractOptions) (provider.ExtractResult, error) {
		return provider.ExtractResult{URL: url, Title: "Scraped", Content: goodScrapedContent(url), Provider: "parallel"}, nil
	}}
	agg := research.NewAggregator(searcher, extractor)
	resp, err := agg.Research(context.Background(), research.Request{Query: "q", ScrapeTopN: 2})
	if err != nil {
		t.Fatalf("Research() error = %v", err)
	}
	calls := extractor.Calls()
	if len(calls) != 2 {
		t.Fatalf("scrape calls = %+v, want 2 targets", calls)
	}
	scraped := make([]string, len(resp.ScrapedPages))
	for i := range resp.ScrapedPages {
		scraped[i] = resp.ScrapedPages[i].URL
	}
	if !strSliceEqual(scraped, []string{"https://www.cited.test/release", "https://web.test/page"}) {
		t.Fatalf("scraped pages = %v, want answer-cited URL first then web result", scraped)
	}
	if len(resp.Citations) == 0 || resp.Citations[0].URL != "https://www.cited.test/release" || resp.Citations[0].Snippet != "official snippet" {
		t.Fatalf("citations = %+v, want cited citation enriched with matching result snippet", resp.Citations)
	}
	if len(resp.Citations) != 2 {
		t.Fatalf("citations = %+v, want tracking duplicate deduped", resp.Citations)
	}
}

func TestResearchFiltersCitationsByDomainAndRemapsAnswer(t *testing.T) {
	t.Parallel()
	searcher := &stubSearcher{fn: func(_ context.Context, req search.Request) (*search.Response, error) {
		return &search.Response{
			Query:        req.Query,
			ProviderUsed: "tavily",
			Results: []provider.SearchResult{
				{URL: "https://go.dev/ref", Title: "Go", Snippet: "s", Provider: "tavily"},
			},
			Answer: "Go 1.27 facts [1][2][3].",
			Citations: []provider.Citation{
				{URL: "https://go.dev/ref", Title: "Go"},
				{URL: "https://uradical.io/post", Title: "Outside"},
				{URL: "https://go.dev/blog/release", Title: "Go Blog"},
			},
		}, nil
	}}
	extractor := &stubExtractor{fn: func(_ context.Context, url string, _ extract.ExtractOptions) (provider.ExtractResult, error) {
		return provider.ExtractResult{URL: url, Title: "Go", Content: goodScrapedContent(url), Provider: "parallel"}, nil
	}}
	agg := research.NewAggregator(searcher, extractor)
	resp, err := agg.Research(context.Background(), research.Request{
		Query:          "go release",
		IncludeDomains: provider.StringList{"go.dev"},
	})
	if err != nil {
		t.Fatalf("Research() error = %v", err)
	}
	if len(resp.Citations) != 2 || resp.Citations[0].URL != "https://go.dev/ref" || resp.Citations[1].URL != "https://go.dev/blog/release" {
		t.Fatalf("citations = %+v, want only go.dev citations", resp.Citations)
	}
	if resp.Answer != "Go 1.27 facts [1][2]." {
		t.Fatalf("answer = %q, want remapped markers", resp.Answer)
	}
	if resp.Evidence == nil || !strSliceEqual(resp.Evidence.ProvidersConsulted, []string{"tavily", "parallel"}) {
		t.Fatalf("providers consulted = %+v, want [tavily parallel]", resp.Evidence)
	}
}

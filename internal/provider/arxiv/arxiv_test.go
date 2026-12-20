package arxiv_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jveko/trellis/internal/health"
	"github.com/jveko/trellis/internal/provider"
	"github.com/jveko/trellis/internal/provider/arxiv"
)

const atomHeader = `<?xml version="1.0" encoding="UTF-8"?>
<feed xmlns="http://www.w3.org/2005/Atom" xmlns:opensearch="http://a9.com/-/spec/opensearch/1.1/" xmlns:arxiv="http://arxiv.org/schemas/atom">`

func TestStatusAndCapabilities(t *testing.T) {
	t.Parallel()
	p := arxiv.New(arxiv.Config{MinInterval: time.Millisecond})
	if got := p.Name(); got != "arxiv" {
		t.Fatalf("Name() = %q, want arxiv", got)
	}
	caps := p.Capabilities()
	if len(caps) != 1 || !caps.Has(provider.CapSearch) {
		t.Fatalf("Capabilities() = %v, want only search", caps)
	}
	if got := p.AvailableKeys(); got != 0 {
		t.Fatalf("AvailableKeys() = %d, want 0", got)
	}
	if got := p.CircuitState(); got != "closed" {
		t.Fatalf("CircuitState() = %q, want closed", got)
	}
}

func TestSearchRequestParameters(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name        string
		baseURL     func(srvURL string) string
		query       provider.SearchQuery
		wantSearch  string
		wantMax     string
		wantUA      string
		wantSortBy  string
		wantStartAt string
	}{
		{
			name:        "defaults",
			baseURL:     func(u string) string { return u },
			query:       provider.SearchQuery{Query: "quantum gravity"},
			wantSearch:  "all:quantum gravity",
			wantMax:     "10",
			wantUA:      "Trellis/1.0 (+https://github.com/jveko/trellis)",
			wantSortBy:  "relevance",
			wantStartAt: "0",
		},
		{
			name:        "full endpoint base url",
			baseURL:     func(u string) string { return u + "/api/query/" },
			query:       provider.SearchQuery{Query: "q", MaxResults: 25},
			wantSearch:  "all:q",
			wantMax:     "20",
			wantUA:      "Trellis/1.0 (+https://github.com/jveko/trellis)",
			wantSortBy:  "relevance",
			wantStartAt: "0",
		},
		{
			name:        "negative count defaults",
			baseURL:     func(u string) string { return u },
			query:       provider.SearchQuery{Query: "q", MaxResults: -3},
			wantSearch:  "all:q",
			wantMax:     "10",
			wantUA:      "Trellis/1.0 (+https://github.com/jveko/trellis)",
			wantSortBy:  "relevance",
			wantStartAt: "0",
		},
		{
			name:       "single explicit count",
			baseURL:    func(u string) string { return u },
			query:      provider.SearchQuery{Query: "q", MaxResults: 1},
			wantSearch: "all:q", wantMax: "1",
			wantUA: "Trellis/1.0 (+https://github.com/jveko/trellis)", wantSortBy: "relevance", wantStartAt: "0",
		},
		{
			name:    "date range with full bounds",
			baseURL: func(u string) string { return u },
			query: provider.SearchQuery{
				Query:    "agents",
				FromDate: "2024-01-15",
				ToDate:   "2024-12-31",
			},
			wantSearch: "all:agents AND submittedDate:[202401150000 TO 202412312359]",
			wantMax:    "10", wantUA: "Trellis/1.0 (+https://github.com/jveko/trellis)", wantSortBy: "relevance", wantStartAt: "0",
		},
		{
			name:       "from date only uses open end",
			baseURL:    func(u string) string { return u },
			query:      provider.SearchQuery{Query: "agents", FromDate: "2024-01-15"},
			wantSearch: "all:agents AND submittedDate:[202401150000 TO 299912312359]",
			wantMax:    "10", wantUA: "Trellis/1.0 (+https://github.com/jveko/trellis)", wantSortBy: "relevance", wantStartAt: "0",
		},
		{
			name:       "to date only uses open start",
			baseURL:    func(u string) string { return u },
			query:      provider.SearchQuery{Query: "agents", ToDate: "2024-12-31"},
			wantSearch: "all:agents AND submittedDate:[197001010000 TO 202412312359]",
			wantMax:    "10", wantUA: "Trellis/1.0 (+https://github.com/jveko/trellis)", wantSortBy: "relevance", wantStartAt: "0",
		},
		{
			name:       "invalid dates ignored",
			baseURL:    func(u string) string { return u },
			query:      provider.SearchQuery{Query: "agents", FromDate: "2024-13-40", ToDate: "yesterday"},
			wantSearch: "all:agents",
			wantMax:    "10", wantUA: "Trellis/1.0 (+https://github.com/jveko/trellis)", wantSortBy: "relevance", wantStartAt: "0",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var (
				mu       sync.Mutex
				gotPath  string
				gotQuery map[string]string
				gotUA    string
			)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				gotPath = r.URL.Path
				gotUA = r.Header.Get("User-Agent")
				gotQuery = map[string]string{}
				for key := range r.URL.Query() {
					gotQuery[key] = r.URL.Query().Get(key)
				}
				mu.Unlock()
				w.Header().Set("Content-Type", "application/atom+xml")
				_, _ = w.Write([]byte(atomHeader + `<opensearch:totalResults>0</opensearch:totalResults></feed>`))
			}))
			defer srv.Close()

			p := arxiv.New(arxiv.Config{
				BaseURL:     tc.baseURL(srv.URL),
				Client:      srv.Client(),
				MinInterval: time.Millisecond,
			})
			out, err := p.Search(context.Background(), tc.query)
			if err != nil {
				t.Fatalf("Search() error = %v", err)
			}
			if len(out.Results) != 0 || len(out.Citations) != 0 {
				t.Fatalf("empty feed produced results=%v citations=%v", out.Results, out.Citations)
			}
			mu.Lock()
			defer mu.Unlock()
			if gotPath != "/api/query" {
				t.Fatalf("path = %q, want /api/query", gotPath)
			}
			if gotQuery["search_query"] != tc.wantSearch {
				t.Fatalf("search_query = %q, want %q", gotQuery["search_query"], tc.wantSearch)
			}
			if gotQuery["max_results"] != tc.wantMax {
				t.Fatalf("max_results = %q, want %q", gotQuery["max_results"], tc.wantMax)
			}
			if gotQuery["start"] != tc.wantStartAt {
				t.Fatalf("start = %q, want %q", gotQuery["start"], tc.wantStartAt)
			}
			if gotQuery["sortBy"] != tc.wantSortBy {
				t.Fatalf("sortBy = %q, want %q", gotQuery["sortBy"], tc.wantSortBy)
			}
			if gotUA != tc.wantUA {
				t.Fatalf("User-Agent = %q, want %q", gotUA, tc.wantUA)
			}
		})
	}
}

func TestSearchResponseMapping(t *testing.T) {
	t.Parallel()
	const feed = atomHeader + `<opensearch:totalResults>4</opensearch:totalResults>
  <entry>
    <id>http://arxiv.org/abs/2612.29426v1</id>
    <title>  A   Study
      of   Agents  </title>
    <published>2026-12-17T18:58:04Z</published>
    <updated>2026-12-18T10:00:00Z</updated>
    <link href="https://arxiv.org/abs/2612.29426v1" rel="alternate" type="text/html"/>
    <summary>  First line
       second line.  </summary>
    <author><name>Ada  Lovelace</name></author>
    <author><name>Alan Turing</name></author>
    <arxiv:doi>10.1000/xyz</arxiv:doi>
  </entry>
  <entry>
    <id>http://arxiv.org/abs/hep-th/9901001v2</id>
    <title>ID fallback with version</title>
    <published>1999-01-01T00:00:00Z</published>
    <summary>Summary A</summary>
    <author><name>Solo Author</name></author>
  </entry>
  <entry>
    <id>https://arxiv.org/abs/2401.00001v3</id>
    <title>Alternate link preferred</title>
    <link href="https://arxiv.org/abs/2401.00001v3" rel="alternate" type="text/html"/>
    <link href="https://arxiv.org/pdf/2401.00001" rel="related" type="application/pdf"/>
    <summary>Summary B</summary>
    <author><name>One</name></author>
    <author><name>Two</name></author>
  </entry>
  <entry>
    <title>Missing URL is skipped</title>
    <summary>No link or id</summary>
  </entry>
</feed>`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/atom+xml")
		_, _ = w.Write([]byte(feed))
	}))
	defer srv.Close()

	p := arxiv.New(arxiv.Config{BaseURL: srv.URL, Client: srv.Client(), MinInterval: time.Millisecond})
	out, err := p.Search(context.Background(), provider.SearchQuery{Query: "agents", MaxResults: 10})
	if err != nil {
		t.Fatalf("Search() error = %v", err)
	}
	wantResults := []provider.SearchResult{
		{
			Title:     "A Study of Agents",
			URL:       "https://arxiv.org/abs/2612.29426",
			Snippet:   "First line second line.",
			Published: "2026-12-17T18:58:04Z",
			Author:    "Ada Lovelace, Alan Turing",
			Provider:  "arxiv",
			Source:    "web",
		},
		{
			Title:     "ID fallback with version",
			URL:       "https://arxiv.org/abs/hep-th/9901001",
			Snippet:   "Summary A",
			Published: "1999-01-01T00:00:00Z",
			Author:    "Solo Author",
			Provider:  "arxiv",
			Source:    "web",
		},
		{
			Title:     "Alternate link preferred",
			URL:       "https://arxiv.org/abs/2401.00001",
			Snippet:   "Summary B",
			Published: "",
			Author:    "One, Two",
			Provider:  "arxiv",
			Source:    "web",
		},
	}
	if !reflect.DeepEqual(out.Results, wantResults) {
		t.Fatalf("Results = %+v\nwant %+v", out.Results, wantResults)
	}
	wantCitations := []provider.Citation{
		{Title: "A Study of Agents", URL: "https://arxiv.org/abs/2612.29426"},
		{Title: "ID fallback with version", URL: "https://arxiv.org/abs/hep-th/9901001"},
		{Title: "Alternate link preferred", URL: "https://arxiv.org/abs/2401.00001"},
	}
	if !reflect.DeepEqual(out.Citations, wantCitations) {
		t.Fatalf("Citations = %+v, want %+v", out.Citations, wantCitations)
	}
}

func TestSearchRespectsMaxResultsOnFeed(t *testing.T) {
	t.Parallel()
	const feed = atomHeader + `<entry><id>https://arxiv.org/abs/2401.00001</id><title>One</title></entry>
<entry><id>https://arxiv.org/abs/2401.00002</id><title>Two</title></entry>
<entry><id>https://arxiv.org/abs/2401.00003</id><title>Three</title></entry></feed>`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(feed))
	}))
	defer srv.Close()
	p := arxiv.New(arxiv.Config{BaseURL: srv.URL, Client: srv.Client(), MinInterval: time.Millisecond})
	out, err := p.Search(context.Background(), provider.SearchQuery{Query: "q", MaxResults: 2})
	if err != nil {
		t.Fatalf("Search() error = %v", err)
	}
	if len(out.Results) != 2 || len(out.Citations) != 2 {
		t.Fatalf("len(Results)=%d len(Citations)=%d, want 2", len(out.Results), len(out.Citations))
	}
}

func TestSearchHTTPErrors(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name          string
		status        int
		retryAfter    string
		body          string
		wantRetryable bool
		wantRetry     time.Duration
		wantBodyPart  string
	}{
		{
			name:          "bad request is not retryable",
			status:        http.StatusBadRequest,
			body:          `<?xml version="1.0"?><feed><entry><title>Error</title><summary>bad query</summary></entry></feed>`,
			wantRetryable: false,
			wantBodyPart:  "bad query",
		},
		{
			name:          "server error is retryable",
			status:        http.StatusInternalServerError,
			body:          "upstream exploded",
			wantRetryable: true,
			wantBodyPart:  "upstream exploded",
		},
		{
			name:          "rate limit parses retry after",
			status:        http.StatusTooManyRequests,
			retryAfter:    "7",
			body:          "slow down",
			wantRetryable: true,
			wantRetry:     7 * time.Second,
			wantBodyPart:  "slow down",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.retryAfter != "" {
					w.Header().Set("Retry-After", tc.retryAfter)
				}
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()
			p := arxiv.New(arxiv.Config{BaseURL: srv.URL, Client: srv.Client(), MinInterval: time.Millisecond})
			_, err := p.Search(context.Background(), provider.SearchQuery{Query: "q"})
			if err == nil {
				t.Fatal("Search() error = nil, want HTTPError")
			}
			var httpErr *provider.HTTPError
			if !errors.As(err, &httpErr) {
				t.Fatalf("error = %T %v, want *provider.HTTPError", err, err)
			}
			if httpErr.Provider != "arxiv" || httpErr.Status != tc.status {
				t.Fatalf("HTTPError = %+v, want provider arxiv status %d", httpErr, tc.status)
			}
			if httpErr.Retryable != tc.wantRetryable {
				t.Fatalf("Retryable = %v, want %v", httpErr.Retryable, tc.wantRetryable)
			}
			if httpErr.RetryAfter != tc.wantRetry {
				t.Fatalf("RetryAfter = %v, want %v", httpErr.RetryAfter, tc.wantRetry)
			}
			if !strings.Contains(httpErr.Body, tc.wantBodyPart) {
				t.Fatalf("Body = %q, want to contain %q", httpErr.Body, tc.wantBodyPart)
			}
		})
	}
}

func TestSearchErrorFeedOn200(t *testing.T) {
	t.Parallel()
	const feed = atomHeader + `<entry>
    <id>http://arxiv.org/api/errors#incorrect_id_format_for_1234</id>
    <title>Error</title>
    <summary>malformed id: 1234</summary>
  </entry></feed>`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/atom+xml")
		_, _ = w.Write([]byte(feed))
	}))
	defer srv.Close()
	p := arxiv.New(arxiv.Config{BaseURL: srv.URL, Client: srv.Client(), MinInterval: time.Millisecond})
	_, err := p.Search(context.Background(), provider.SearchQuery{Query: "q"})
	if err == nil {
		t.Fatal("Search() error = nil, want error feed HTTPError")
	}
	var httpErr *provider.HTTPError
	if !errors.As(err, &httpErr) {
		t.Fatalf("error = %T %v, want *provider.HTTPError", err, err)
	}
	if httpErr.Status != http.StatusBadRequest || httpErr.Retryable {
		t.Fatalf("HTTPError = %+v, want status 400 non-retryable", httpErr)
	}
	if httpErr.Body != "malformed id: 1234" {
		t.Fatalf("Body = %q, want malformed id: 1234", httpErr.Body)
	}
}

func TestSearchMalformedXML(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`<feed><entry>`))
	}))
	defer srv.Close()
	p := arxiv.New(arxiv.Config{BaseURL: srv.URL, Client: srv.Client(), MinInterval: time.Millisecond})
	if _, err := p.Search(context.Background(), provider.SearchQuery{Query: "q"}); err == nil {
		t.Fatal("Search() error = nil, want decode error")
	}
}

func TestCircuitBreakerOpens(t *testing.T) {
	t.Parallel()
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte("boom"))
	}))
	defer srv.Close()
	breaker := health.NewCircuitBreaker()
	p := arxiv.New(arxiv.Config{
		BaseURL:     srv.URL,
		Client:      srv.Client(),
		Breaker:     breaker,
		MinInterval: time.Millisecond,
	})
	for i := range 5 {
		if _, err := p.Search(context.Background(), provider.SearchQuery{Query: "q"}); err == nil {
			t.Fatalf("attempt %d: error = nil, want 500", i)
		}
	}
	if got := p.CircuitState(); got != "open" {
		t.Fatalf("CircuitState() = %q, want open", got)
	}
	_, err := p.Search(context.Background(), provider.SearchQuery{Query: "q"})
	var httpErr *provider.HTTPError
	if !errors.As(err, &httpErr) {
		t.Fatalf("open-circuit error = %T %v, want *provider.HTTPError", err, err)
	}
	if httpErr.Retryable == false || !strings.Contains(httpErr.Body, "circuit open") {
		t.Fatalf("HTTPError = %+v, want retryable circuit open", httpErr)
	}
	if calls != 5 {
		t.Fatalf("server calls = %d, want 5 (open circuit must not call upstream)", calls)
	}
}

func TestMinIntervalPacing(t *testing.T) {
	t.Parallel()
	const interval = 60 * time.Millisecond
	var (
		mu         sync.Mutex
		arrivalSet = map[int]time.Time{}
		count      int
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		count++
		arrivalSet[count] = time.Now()
		mu.Unlock()
		_, _ = w.Write([]byte(atomHeader + `</feed>`))
	}))
	defer srv.Close()
	p := arxiv.New(arxiv.Config{BaseURL: srv.URL, Client: srv.Client(), MinInterval: interval})
	for range 2 {
		if _, err := p.Search(context.Background(), provider.SearchQuery{Query: "q"}); err != nil {
			t.Fatalf("Search() error = %v", err)
		}
	}
	mu.Lock()
	first, second := arrivalSet[1], arrivalSet[2]
	mu.Unlock()
	if delta := second.Sub(first); delta < interval-15*time.Millisecond {
		t.Fatalf("request spacing = %v, want at least ~%v", delta, interval)
	}
}

func TestMinIntervalRespectsContextCancellation(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(atomHeader + `</feed>`))
	}))
	defer srv.Close()
	p := arxiv.New(arxiv.Config{
		BaseURL:     srv.URL,
		Client:      srv.Client(),
		MinInterval: 5 * time.Second,
	})
	if _, err := p.Search(context.Background(), provider.SearchQuery{Query: "q"}); err != nil {
		t.Fatalf("first Search() error = %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := p.Search(ctx, provider.SearchQuery{Query: "q"})
	if err == nil {
		t.Fatal("second Search() error = nil, want context error")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("error = %v, want context deadline exceeded", err)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("cancellation took %v, should not wait full interval", elapsed)
	}
}

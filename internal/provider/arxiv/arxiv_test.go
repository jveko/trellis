package arxiv_test

import (
	"bytes"
	"context"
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
	"unicode/utf8"

	"github.com/jveko/trellis/internal/health"
	"github.com/jveko/trellis/internal/provider"
	"github.com/jveko/trellis/internal/provider/arxiv"
)

const maxTestResponseBytes = 8 << 20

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
		wantIDList  string
		wantMax     string
		wantUA      string
		wantSortBy  string
		wantStartAt string
	}{
		{
			name:        "defaults",
			baseURL:     func(u string) string { return u },
			query:       provider.SearchQuery{Query: "quantum gravity"},
			wantSearch:  "all:quantum AND all:gravity",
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
			wantSearch: "(all:agents) AND submittedDate:[202401150000 TO 202412312359]",
			wantMax:    "10", wantUA: "Trellis/1.0 (+https://github.com/jveko/trellis)", wantSortBy: "relevance", wantStartAt: "0",
		},
		{
			name:       "from date only uses open end",
			baseURL:    func(u string) string { return u },
			query:      provider.SearchQuery{Query: "agents", FromDate: "2024-01-15"},
			wantSearch: "(all:agents) AND submittedDate:[202401150000 TO 299912312359]",
			wantMax:    "10", wantUA: "Trellis/1.0 (+https://github.com/jveko/trellis)", wantSortBy: "relevance", wantStartAt: "0",
		},
		{
			name:       "to date only uses open start",
			baseURL:    func(u string) string { return u },
			query:      provider.SearchQuery{Query: "agents", ToDate: "2024-12-31"},
			wantSearch: "(all:agents) AND submittedDate:[197001010000 TO 202412312359]",
			wantMax:    "10", wantUA: "Trellis/1.0 (+https://github.com/jveko/trellis)", wantSortBy: "relevance", wantStartAt: "0",
		},
		{
			name:       "invalid dates ignored",
			baseURL:    func(u string) string { return u },
			query:      provider.SearchQuery{Query: "agents", FromDate: "2024-13-40", ToDate: "yesterday"},
			wantSearch: "all:agents",
			wantMax:    "10", wantUA: "Trellis/1.0 (+https://github.com/jveko/trellis)", wantSortBy: "relevance", wantStartAt: "0",
		},
		{
			name:    "reversed date range is ignored",
			baseURL: func(u string) string { return u },
			query: provider.SearchQuery{
				Query:    "agents",
				FromDate: "2024-12-31",
				ToDate:   "2024-01-15",
			},
			wantSearch: "all:agents",
			wantMax:    "10", wantUA: "Trellis/1.0 (+https://github.com/jveko/trellis)", wantSortBy: "relevance", wantStartAt: "0",
		},
		{
			name:    "explicit dates take precedence over time range",
			baseURL: func(u string) string { return u },
			query: provider.SearchQuery{
				Query:     "agents",
				TimeRange: "week",
				FromDate:  "2024-01-15",
				ToDate:    "2024-12-31",
			},
			wantSearch: "(all:agents) AND submittedDate:[202401150000 TO 202412312359]",
			wantMax:    "10", wantUA: "Trellis/1.0 (+https://github.com/jveko/trellis)", wantSortBy: "relevance", wantStartAt: "0",
		},
		{
			name:       "user quoted phrase is preserved and joined with AND",
			baseURL:    func(u string) string { return u },
			query:      provider.SearchQuery{Query: `quantum "gravity wave"`},
			wantSearch: `all:quantum AND all:"gravity wave"`,
			wantMax:    "10", wantUA: "Trellis/1.0 (+https://github.com/jveko/trellis)", wantSortBy: "relevance", wantStartAt: "0",
		},
		{
			name:       "single quoted phrase remains a phrase",
			baseURL:    func(u string) string { return u },
			query:      provider.SearchQuery{Query: `"quantum gravity"`},
			wantSearch: `all:"quantum gravity"`,
			wantMax:    "10", wantUA: "Trellis/1.0 (+https://github.com/jveko/trellis)", wantSortBy: "relevance", wantStartAt: "0",
		},
		{
			name:       "unmatched quote is sanitized into plain terms",
			baseURL:    func(u string) string { return u },
			query:      provider.SearchQuery{Query: `quantum "gravity`},
			wantSearch: `all:quantum AND all:gravity`,
			wantMax:    "10", wantUA: "Trellis/1.0 (+https://github.com/jveko/trellis)", wantSortBy: "relevance", wantStartAt: "0",
		},
		{
			name:       "unmatched quote with whitespace splits into plain terms",
			baseURL:    func(u string) string { return u },
			query:      provider.SearchQuery{Query: `foo "bar baz`},
			wantSearch: `all:foo AND all:bar AND all:baz`,
			wantMax:    "10", wantUA: "Trellis/1.0 (+https://github.com/jveko/trellis)", wantSortBy: "relevance", wantStartAt: "0",
		},
		{
			name:       "leading unmatched quote with whitespace splits into plain terms",
			baseURL:    func(u string) string { return u },
			query:      provider.SearchQuery{Query: `"gravity wave`},
			wantSearch: `all:gravity AND all:wave`,
			wantMax:    "10", wantUA: "Trellis/1.0 (+https://github.com/jveko/trellis)", wantSortBy: "relevance", wantStartAt: "0",
		},
		{
			name:       "field syntax colon is quoted",
			baseURL:    func(u string) string { return u },
			query:      provider.SearchQuery{Query: "title:gravity"},
			wantSearch: `all:"title:gravity"`,
			wantMax:    "10", wantUA: "Trellis/1.0 (+https://github.com/jveko/trellis)", wantSortBy: "relevance", wantStartAt: "0",
		},
		{
			name:       "parentheses and boolean token are quoted",
			baseURL:    func(u string) string { return u },
			query:      provider.SearchQuery{Query: "(gravity OR dark)"},
			wantSearch: `all:"(gravity OR dark)"`,
			wantMax:    "10", wantUA: "Trellis/1.0 (+https://github.com/jveko/trellis)", wantSortBy: "relevance", wantStartAt: "0",
		},
		{
			name:       "brackets are quoted",
			baseURL:    func(u string) string { return u },
			query:      provider.SearchQuery{Query: "a [b]"},
			wantSearch: `all:"a [b]"`,
			wantMax:    "10", wantUA: "Trellis/1.0 (+https://github.com/jveko/trellis)", wantSortBy: "relevance", wantStartAt: "0",
		},
		{
			name:       "boolean AND token is quoted",
			baseURL:    func(u string) string { return u },
			query:      provider.SearchQuery{Query: "cats AND dogs"},
			wantSearch: `all:"cats AND dogs"`,
			wantMax:    "10", wantUA: "Trellis/1.0 (+https://github.com/jveko/trellis)", wantSortBy: "relevance", wantStartAt: "0",
		},
		{
			name:       "boolean ANDNOT token is quoted",
			baseURL:    func(u string) string { return u },
			query:      provider.SearchQuery{Query: "cats ANDNOT dogs"},
			wantSearch: `all:"cats ANDNOT dogs"`,
			wantMax:    "10", wantUA: "Trellis/1.0 (+https://github.com/jveko/trellis)", wantSortBy: "relevance", wantStartAt: "0",
		},
		{
			name:       "quoted boolean query combines with date clause",
			baseURL:    func(u string) string { return u },
			query:      provider.SearchQuery{Query: "agents OR robots", FromDate: "2024-01-15"},
			wantSearch: `(all:"agents OR robots") AND submittedDate:[202401150000 TO 299912312359]`,
			wantMax:    "10", wantUA: "Trellis/1.0 (+https://github.com/jveko/trellis)", wantSortBy: "relevance", wantStartAt: "0",
		},
		{
			name:       "lowercase and remains a simple keyword",
			baseURL:    func(u string) string { return u },
			query:      provider.SearchQuery{Query: "research and development"},
			wantSearch: "all:research AND all:and AND all:development",
			wantMax:    "10", wantUA: "Trellis/1.0 (+https://github.com/jveko/trellis)", wantSortBy: "relevance", wantStartAt: "0",
		},
		{name: "wildcard asterisk is quoted", baseURL: func(u string) string { return u }, query: provider.SearchQuery{Query: "quant*um"}, wantSearch: `all:"quant*um"`, wantMax: "10", wantUA: "Trellis/1.0 (+https://github.com/jveko/trellis)", wantSortBy: "relevance", wantStartAt: "0"},
		{name: "wildcard question mark is quoted", baseURL: func(u string) string { return u }, query: provider.SearchQuery{Query: "why?"}, wantSearch: `all:"why?"`, wantMax: "10", wantUA: "Trellis/1.0 (+https://github.com/jveko/trellis)", wantSortBy: "relevance", wantStartAt: "0"},
		{name: "braces are quoted", baseURL: func(u string) string { return u }, query: provider.SearchQuery{Query: "{a}"}, wantSearch: `all:"{a}"`, wantMax: "10", wantUA: "Trellis/1.0 (+https://github.com/jveko/trellis)", wantSortBy: "relevance", wantStartAt: "0"},
		{name: "tilde is quoted", baseURL: func(u string) string { return u }, query: provider.SearchQuery{Query: "~gravity"}, wantSearch: `all:"~gravity"`, wantMax: "10", wantUA: "Trellis/1.0 (+https://github.com/jveko/trellis)", wantSortBy: "relevance", wantStartAt: "0"},
		{name: "caret is quoted", baseURL: func(u string) string { return u }, query: provider.SearchQuery{Query: "1^2"}, wantSearch: `all:"1^2"`, wantMax: "10", wantUA: "Trellis/1.0 (+https://github.com/jveko/trellis)", wantSortBy: "relevance", wantStartAt: "0"},
		{name: "bang is quoted", baseURL: func(u string) string { return u }, query: provider.SearchQuery{Query: "hello!"}, wantSearch: `all:"hello!"`, wantMax: "10", wantUA: "Trellis/1.0 (+https://github.com/jveko/trellis)", wantSortBy: "relevance", wantStartAt: "0"},
		{name: "plus is quoted", baseURL: func(u string) string { return u }, query: provider.SearchQuery{Query: "C++"}, wantSearch: `all:"C++"`, wantMax: "10", wantUA: "Trellis/1.0 (+https://github.com/jveko/trellis)", wantSortBy: "relevance", wantStartAt: "0"},
		{name: "minus is quoted", baseURL: func(u string) string { return u }, query: provider.SearchQuery{Query: "self-attention"}, wantSearch: `all:"self-attention"`, wantMax: "10", wantUA: "Trellis/1.0 (+https://github.com/jveko/trellis)", wantSortBy: "relevance", wantStartAt: "0"},
		{name: "backslash is sanitized to a space", baseURL: func(u string) string { return u }, query: provider.SearchQuery{Query: `a\b`}, wantSearch: `all:a AND all:b`, wantMax: "10", wantUA: "Trellis/1.0 (+https://github.com/jveko/trellis)", wantSortBy: "relevance", wantStartAt: "0"},
		{
			name:       "bare arxiv id uses id_list",
			baseURL:    func(u string) string { return u },
			query:      provider.SearchQuery{Query: "2401.12345"},
			wantIDList: "2401.12345", wantMax: "10", wantUA: "Trellis/1.0 (+https://github.com/jveko/trellis)", wantSortBy: "relevance", wantStartAt: "0",
		},
		{
			name:       "prefixed versioned arxiv id uses id_list",
			baseURL:    func(u string) string { return u },
			query:      provider.SearchQuery{Query: "arXiv:2401.12345v2"},
			wantIDList: "2401.12345v2", wantMax: "10", wantUA: "Trellis/1.0 (+https://github.com/jveko/trellis)", wantSortBy: "relevance", wantStartAt: "0",
		},
		{
			name:       "old style versioned arxiv id preserves version suffix",
			baseURL:    func(u string) string { return u },
			query:      provider.SearchQuery{Query: "hep-th/9901001v2"},
			wantIDList: "hep-th/9901001v2", wantMax: "10", wantUA: "Trellis/1.0 (+https://github.com/jveko/trellis)", wantSortBy: "relevance", wantStartAt: "0",
		},
		{
			name:       "hyphenated old style subject class is stripped",
			baseURL:    func(u string) string { return u },
			query:      provider.SearchQuery{Query: "cond-mat.mes-hall/0101001"},
			wantIDList: "cond-mat/0101001", wantMax: "10", wantUA: "Trellis/1.0 (+https://github.com/jveko/trellis)", wantSortBy: "relevance", wantStartAt: "0",
		},
		{
			name:       "subject class is stripped and version preserved",
			baseURL:    func(u string) string { return u },
			query:      provider.SearchQuery{Query: "arXiv:math.GT/0309136v2"},
			wantIDList: "math/0309136v2", wantMax: "10", wantUA: "Trellis/1.0 (+https://github.com/jveko/trellis)", wantSortBy: "relevance", wantStartAt: "0",
		},
		{
			name:       "old style subject class without version is stripped",
			baseURL:    func(u string) string { return u },
			query:      provider.SearchQuery{Query: "math.GT/0309136"},
			wantIDList: "math/0309136", wantMax: "10", wantUA: "Trellis/1.0 (+https://github.com/jveko/trellis)", wantSortBy: "relevance", wantStartAt: "0",
		},
		{
			name:       "boolean NOT token is quoted",
			baseURL:    func(u string) string { return u },
			query:      provider.SearchQuery{Query: "cats NOT dogs"},
			wantSearch: `all:"cats NOT dogs"`,
			wantMax:    "10", wantUA: "Trellis/1.0 (+https://github.com/jveko/trellis)", wantSortBy: "relevance", wantStartAt: "0",
		},
		{
			name:       "ampersand is quoted",
			baseURL:    func(u string) string { return u },
			query:      provider.SearchQuery{Query: "cats & dogs"},
			wantSearch: `all:"cats & dogs"`,
			wantMax:    "10", wantUA: "Trellis/1.0 (+https://github.com/jveko/trellis)", wantSortBy: "relevance", wantStartAt: "0",
		},
		{
			name:       "pipe is quoted",
			baseURL:    func(u string) string { return u },
			query:      provider.SearchQuery{Query: "cats | dogs"},
			wantSearch: `all:"cats | dogs"`,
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
			if tc.wantIDList != "" {
				if gotQuery["id_list"] != tc.wantIDList {
					t.Fatalf("id_list = %q, want %q", gotQuery["id_list"], tc.wantIDList)
				}
				if gotQuery["search_query"] != "" {
					t.Fatalf("search_query = %q, want omitted when id_list is set", gotQuery["search_query"])
				}
			} else {
				if gotQuery["id_list"] != "" {
					t.Fatalf("id_list = %q, want omitted for keyword query", gotQuery["id_list"])
				}
				if gotQuery["search_query"] != tc.wantSearch {
					t.Fatalf("search_query = %q, want %q", gotQuery["search_query"], tc.wantSearch)
				}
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
			URL:       "https://arxiv.org/abs/2612.29426v1",
			Snippet:   "First line second line.",
			Published: "2026-12-17T18:58:04Z",
			Author:    "Ada Lovelace, Alan Turing",
			Provider:  "arxiv",
			Source:    "web",
		},
		{
			Title:     "ID fallback with version",
			URL:       "https://arxiv.org/abs/hep-th/9901001v2",
			Snippet:   "Summary A",
			Published: "1999-01-01T00:00:00Z",
			Author:    "Solo Author",
			Provider:  "arxiv",
			Source:    "web",
		},
		{
			Title:     "Alternate link preferred",
			URL:       "https://arxiv.org/abs/2401.00001v3",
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
		{Title: "A Study of Agents", URL: "https://arxiv.org/abs/2612.29426v1"},
		{Title: "ID fallback with version", URL: "https://arxiv.org/abs/hep-th/9901001v2"},
		{Title: "Alternate link preferred", URL: "https://arxiv.org/abs/2401.00001v3"},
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

func TestSearchTimeRangeWindow(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		timeRange string
		start     func(time.Time) time.Time
	}{
		{name: "day", timeRange: "day", start: func(now time.Time) time.Time { return now.Add(-24 * time.Hour) }},
		{name: "week", timeRange: " WEEK ", start: func(now time.Time) time.Time { return now.Add(-7 * 24 * time.Hour) }},
		{name: "month", timeRange: "month", start: func(now time.Time) time.Time { return clampedRangeStart(now, 0, -1) }},
		{name: "year", timeRange: "year", start: func(now time.Time) time.Time { return clampedRangeStart(now, -1, 0) }},
		{name: "invalid ignored", timeRange: "decade"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var (
				mu       sync.Mutex
				gotQuery string
			)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				gotQuery = r.URL.Query().Get("search_query")
				mu.Unlock()
				_, _ = w.Write([]byte(atomHeader + `</feed>`))
			}))
			defer srv.Close()
			p := arxiv.New(arxiv.Config{BaseURL: srv.URL, Client: srv.Client(), MinInterval: time.Millisecond})
			before := time.Now().UTC()
			if _, err := p.Search(context.Background(), provider.SearchQuery{Query: "agents", TimeRange: tc.timeRange}); err != nil {
				t.Fatalf("Search() error = %v", err)
			}
			after := time.Now().UTC()
			mu.Lock()
			query := gotQuery
			mu.Unlock()
			if tc.start == nil {
				if query != "all:agents" {
					t.Fatalf("search_query = %q, want no date clause for invalid time_range", query)
				}
				return
			}
			const prefix = "(all:agents) AND submittedDate:["
			if !strings.HasPrefix(query, prefix) || !strings.HasSuffix(query, "]") {
				t.Fatalf("search_query = %q, want grouped query with submittedDate range", query)
			}
			inner := strings.TrimSuffix(strings.TrimPrefix(query, prefix), "]")
			parts := strings.Split(inner, " TO ")
			if len(parts) != 2 {
				t.Fatalf("submittedDate = %q, want FROM TO TO", inner)
			}
			gotFrom := strings.TrimSuffix(parts[0], "0000")
			gotTo := strings.TrimSuffix(parts[1], "2359")
			wantFrom := map[string]bool{
				tc.start(before).Format("20060102"): true,
				tc.start(after).Format("20060102"):  true,
			}
			wantTo := map[string]bool{
				before.Format("20060102"): true,
				after.Format("20060102"):  true,
			}
			if !wantFrom[gotFrom] || !wantTo[gotTo] {
				t.Fatalf("submittedDate = %s TO %s, want from %v to %v", gotFrom, gotTo, wantFrom, wantTo)
			}
		})
	}
}

func TestSearchNon2xxErrorBody(t *testing.T) {
	t.Parallel()

	t.Run("atom error feed summary extracted", func(t *testing.T) {
		t.Parallel()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(atomHeader + `<entry>` +
				`<id>http://arxiv.org/api/errors#bad_id</id>` +
				`<title>Error</title><summary>  invalid id list  </summary>` +
				`</entry></feed>`))
		}))
		defer srv.Close()
		p := arxiv.New(arxiv.Config{BaseURL: srv.URL, Client: srv.Client(), MinInterval: time.Millisecond})
		_, err := p.Search(context.Background(), provider.SearchQuery{Query: "q"})
		var httpErr *provider.HTTPError
		if !errors.As(err, &httpErr) {
			t.Fatalf("error = %T %v, want *provider.HTTPError", err, err)
		}
		if httpErr.Status != http.StatusBadRequest || httpErr.Body != "invalid id list" {
			t.Fatalf("HTTPError = %+v, want 400 body %q", *httpErr, "invalid id list")
		}
	})

	t.Run("multibyte error summary truncated rune safe", func(t *testing.T) {
		t.Parallel()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(atomHeader + `<entry>` +
				`<id>http://arxiv.org/api/errors#bad_id</id>` +
				`<title>Error</title><summary>` + strings.Repeat("é", 300) + `</summary>` +
				`</entry></feed>`))
		}))
		defer srv.Close()
		p := arxiv.New(arxiv.Config{BaseURL: srv.URL, Client: srv.Client(), MinInterval: time.Millisecond})
		_, err := p.Search(context.Background(), provider.SearchQuery{Query: "q"})
		var httpErr *provider.HTTPError
		if !errors.As(err, &httpErr) {
			t.Fatalf("error = %T %v, want *provider.HTTPError", err, err)
		}
		if !utf8.ValidString(httpErr.Body) {
			t.Fatalf("Body is not valid UTF-8: %q", httpErr.Body)
		}
		if !strings.HasSuffix(httpErr.Body, "é...") {
			t.Fatalf("Body = %q, want rune-safe truncation suffix", httpErr.Body)
		}
		if got := utf8.RuneCountInString(httpErr.Body); got != 243 {
			t.Fatalf("Body rune count = %d, want 243 (240 runes plus ...)", got)
		}
	})
}

func TestSearchAuthorCap(t *testing.T) {
	t.Parallel()
	var feed strings.Builder
	feed.WriteString(atomHeader)
	feed.WriteString(`<entry><id>https://arxiv.org/abs/2401.00001</id><title>Big Team</title><summary>S</summary>`)
	for i := range 300 {
		fmt.Fprintf(&feed, "<author><name>Author %03d — Ünïcode</name></author>", i)
	}
	feed.WriteString(`</entry></feed>`)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(feed.String()))
	}))
	defer srv.Close()
	p := arxiv.New(arxiv.Config{BaseURL: srv.URL, Client: srv.Client(), MinInterval: time.Millisecond})
	out, err := p.Search(context.Background(), provider.SearchQuery{Query: "q"})
	if err != nil {
		t.Fatalf("Search() error = %v", err)
	}
	if len(out.Results) != 1 {
		t.Fatalf("len(Results) = %d, want 1", len(out.Results))
	}
	author := out.Results[0].Author
	if !utf8.ValidString(author) {
		t.Fatalf("Author is not valid UTF-8: %q", author)
	}
	if got := utf8.RuneCountInString(author); got > 500 {
		t.Fatalf("Author rune count = %d, want <= 500", got)
	}
	if !strings.HasPrefix(author, "Author 000") || !strings.HasSuffix(author, " et al.") {
		t.Fatalf("Author = %q, want capped list starting with first author and ending et al.", author)
	}
	if strings.Contains(author, "Author 299") || strings.Count(author, "Author ") >= 300 {
		t.Fatalf("Author = %q, want omitted tail authors", author)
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
		{
			name:          "rate limit clamps huge retry after",
			status:        http.StatusTooManyRequests,
			retryAfter:    "99999999999999999999",
			body:          "slow down",
			wantRetryable: true,
			wantRetry:     10 * time.Minute,
			wantBodyPart:  "slow down",
		},
		{
			name:          "rate limit clamps overflowed retry after",
			status:        http.StatusTooManyRequests,
			retryAfter:    "999999999999",
			body:          "slow down",
			wantRetryable: true,
			wantRetry:     10 * time.Minute,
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

func TestSearchErrorFeedOn200MatchesPathWithoutFragment(t *testing.T) {
	t.Parallel()
	const feed = atomHeader + `<entry>
    <id>https://arxiv.org/api/errors</id>
    <title>Error</title>
    <summary>invalid search query</summary>
  </entry></feed>`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/atom+xml")
		_, _ = w.Write([]byte(feed))
	}))
	defer srv.Close()
	p := arxiv.New(arxiv.Config{BaseURL: srv.URL, Client: srv.Client(), MinInterval: time.Millisecond})
	_, err := p.Search(context.Background(), provider.SearchQuery{Query: "q"})
	var httpErr *provider.HTTPError
	if !errors.As(err, &httpErr) {
		t.Fatalf("error = %T %v, want *provider.HTTPError", err, err)
	}
	if httpErr.Status != http.StatusBadRequest || httpErr.Retryable || httpErr.Body != "invalid search query" {
		t.Fatalf("HTTPError = %+v, want 400 non-retryable invalid search query", httpErr)
	}
}

func TestSearchErrorFeedOn200ScansAllEntries(t *testing.T) {
	t.Parallel()
	const feed = atomHeader + `<entry>
    <id>https://arxiv.org/abs/2401.00001</id>
    <title>Normal result first</title>
    <summary>Should not hide the error entry</summary>
  </entry>
  <entry>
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
	var httpErr *provider.HTTPError
	if !errors.As(err, &httpErr) {
		t.Fatalf("error = %T %v, want *provider.HTTPError", err, err)
	}
	if httpErr.Status != http.StatusBadRequest || httpErr.Retryable || httpErr.Body != "malformed id: 1234" {
		t.Fatalf("HTTPError = %+v, want 400 non-retryable malformed id: 1234", httpErr)
	}
}

type arxivReadErrorBody struct{}

func (arxivReadErrorBody) Read([]byte) (int, error) { return 0, errors.New("read boom") }
func (arxivReadErrorBody) Close() error             { return nil }

type arxivRoundTripFunc func(*http.Request) (*http.Response, error)

func (f arxivRoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestSearchReadErrorRecordsBreakerFailure(t *testing.T) {
	t.Parallel()
	client := &http.Client{Transport: arxivRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     make(http.Header),
			Body:       arxivReadErrorBody{},
			Request:    req,
		}, nil
	})}
	breaker := health.NewCircuitBreaker()
	p := arxiv.New(arxiv.Config{
		BaseURL:     "https://example.invalid",
		Client:      client,
		Breaker:     breaker,
		MinInterval: time.Millisecond,
	})
	for i := range 5 {
		_, err := p.Search(context.Background(), provider.SearchQuery{Query: "q"})
		if err == nil || !strings.Contains(err.Error(), "read response") {
			t.Fatalf("call %d error = %v, want read response error", i+1, err)
		}
	}
	if got := p.CircuitState(); got != "open" {
		t.Fatalf("CircuitState() = %q, want open after 5 read failures", got)
	}
}

func clampedRangeStart(now time.Time, years, months int) time.Time {
	targetYear := now.Year() + years
	targetMonth := now.Month() + time.Month(months)
	for targetMonth < time.January {
		targetMonth += 12
		targetYear--
	}
	for targetMonth > time.December {
		targetMonth -= 12
		targetYear++
	}
	day := now.Day()
	lastDay := time.Date(targetYear, targetMonth+1, 0, 0, 0, 0, 0, time.UTC).Day()
	if day > lastDay {
		day = lastDay
	}
	return time.Date(targetYear, targetMonth, day, now.Hour(), now.Minute(), now.Second(), now.Nanosecond(), now.Location())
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

type arxivCancelReadBody struct {
	cancel context.CancelFunc
}

func (b arxivCancelReadBody) Read([]byte) (int, error) {
	b.cancel()
	return 0, context.Canceled
}
func (arxivCancelReadBody) Close() error { return nil }

func TestSearchResponseSizeAndReadCancellation(t *testing.T) {
	t.Parallel()

	t.Run("oversized 2xx releases half-open probe before success accounting", func(t *testing.T) {
		t.Parallel()
		payload := make([]byte, maxTestResponseBytes+1)
		client := &http.Client{Transport: arxivRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       io.NopCloser(bytes.NewReader(payload)),
				Request:    req,
			}, nil
		})}
		breaker := health.NewCircuitBreaker()
		breaker.Restore(health.BreakerSnapshot{
			State:               "open",
			ConsecutiveFailures: 5,
			OpenedAt:            time.Now().Add(-11 * time.Second),
		})
		p := arxiv.New(arxiv.Config{
			BaseURL:     "https://example.invalid",
			Client:      client,
			Breaker:     breaker,
			MinInterval: time.Millisecond,
		})
		_, err := p.Search(context.Background(), provider.SearchQuery{Query: "q"})
		if err == nil || err.Error() != "arxiv: response body exceeds 8388608 bytes" {
			t.Fatalf("Search() error = %v, want response body exceeds max bytes", err)
		}
		if got := p.CircuitState(); got != "half-open" {
			t.Fatalf("CircuitState() = %q, want half-open (probe released, not recorded as success)", got)
		}
		if ok, _ := breaker.Allow(); !ok {
			t.Fatal("Allow() after oversized response = false, want released half-open probe")
		}
	})

	t.Run("oversized non-2xx is truncated instead of rejected", func(t *testing.T) {
		t.Parallel()
		payload := bytes.Repeat([]byte("x"), maxTestResponseBytes+1)
		client := &http.Client{Transport: arxivRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusInternalServerError,
				Header:     make(http.Header),
				Body:       io.NopCloser(bytes.NewReader(payload)),
				Request:    req,
			}, nil
		})}
		p := arxiv.New(arxiv.Config{
			BaseURL:     "https://example.invalid",
			Client:      client,
			MinInterval: time.Millisecond,
		})
		_, err := p.Search(context.Background(), provider.SearchQuery{Query: "q"})
		var httpErr *provider.HTTPError
		if !errors.As(err, &httpErr) {
			t.Fatalf("Search() error = %v, want *provider.HTTPError", err)
		}
		if httpErr.Status != http.StatusInternalServerError {
			t.Fatalf("HTTPError = %+v, want status 500", *httpErr)
		}
		if strings.Contains(err.Error(), "exceeds") {
			t.Fatalf("Search() error = %q, want truncated non-2xx body not size rejection", err)
		}
		if len(httpErr.Body) != 240 || !strings.HasPrefix(httpErr.Body, "xxx") {
			t.Fatalf("HTTPError body = %q, want truncated snippet", httpErr.Body)
		}
	})

	t.Run("canceled body read releases half-open probe", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		client := &http.Client{Transport: arxivRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     make(http.Header),
				Body:       arxivCancelReadBody{cancel: cancel},
				Request:    req,
			}, nil
		})}
		breaker := health.NewCircuitBreaker()
		breaker.Restore(health.BreakerSnapshot{
			State:               "open",
			ConsecutiveFailures: 5,
			OpenedAt:            time.Now().Add(-11 * time.Second),
		})
		p := arxiv.New(arxiv.Config{
			BaseURL:     "https://example.invalid",
			Client:      client,
			Breaker:     breaker,
			MinInterval: time.Millisecond,
		})
		_, err := p.Search(ctx, provider.SearchQuery{Query: "q"})
		if !errors.Is(err, context.Canceled) || err.Error() != "arxiv: context canceled" {
			t.Fatalf("Search() error = %v, want wrapped context.Canceled", err)
		}
		if got := p.CircuitState(); got != "half-open" {
			t.Fatalf("CircuitState() = %q, want half-open (probe released without failure)", got)
		}
		if ok, _ := breaker.Allow(); !ok {
			t.Fatal("Allow() after canceled read = false, want released half-open probe")
		}
	})
}

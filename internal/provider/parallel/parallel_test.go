package parallel_test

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
	"github.com/jveko/trellis/internal/provider/parallel"
)

type searchRequestBody struct {
	SearchQueries []string `json:"search_queries"`
	Objective     string   `json:"objective"`
	Mode          string   `json:"mode"`
	MaxCharsTotal int      `json:"max_chars_total"`
	Advanced      struct {
		MaxResults   int    `json:"max_results"`
		Location     string `json:"location"`
		SourcePolicy struct {
			IncludeDomains []string `json:"include_domains"`
			ExcludeDomains []string `json:"exclude_domains"`
			AfterDate      string   `json:"after_date"`
		} `json:"source_policy"`
		FetchPolicy *struct {
			MaxAgeSeconds        int  `json:"max_age_seconds"`
			DisableCacheFallback bool `json:"disable_cache_fallback"`
		} `json:"fetch_policy"`
	} `json:"advanced_settings"`
}

type extractRequestBody struct {
	URLs      []string `json:"urls"`
	Objective string   `json:"objective"`
	Advanced  struct {
		ExcerptSettings struct {
			MaxCharsPerResult int `json:"max_chars_per_result"`
		} `json:"excerpt_settings"`
		FullContent struct {
			MaxCharsPerResult int `json:"max_chars_per_result"`
		} `json:"full_content"`
		FetchPolicy *struct {
			MaxAgeSeconds        int  `json:"max_age_seconds"`
			DisableCacheFallback bool `json:"disable_cache_fallback"`
		} `json:"fetch_policy"`
	} `json:"advanced_settings"`
}

func TestStatusAndCapabilities(t *testing.T) {
	t.Parallel()
	p := parallel.New(parallel.Config{APIKeys: []string{"k1", "k2"}})
	if p.Name() != "parallel" {
		t.Fatalf("Name() = %q, want parallel", p.Name())
	}
	caps := p.Capabilities()
	for _, want := range []provider.Capability{provider.CapSearch, provider.CapExtract} {
		if !caps.Has(want) {
			t.Fatalf("Capabilities() missing %q: %v", want, caps)
		}
	}
	if caps.Has(provider.CapAnswer) || caps.Has(provider.CapNewsTopic) {
		t.Fatalf("Capabilities() = %v, want only search/extract", caps)
	}
	if got := p.AvailableKeys(); got != 2 {
		t.Fatalf("AvailableKeys() = %d, want 2", got)
	}
	if got := p.CircuitState(); got != "closed" {
		t.Fatalf("CircuitState() = %q, want closed", got)
	}
	if parallel.DefaultBaseURL != "https://api.parallel.ai" {
		t.Fatalf("DefaultBaseURL = %q", parallel.DefaultBaseURL)
	}
}

func TestSearchRequestAndMapping(t *testing.T) {
	t.Parallel()
	var (
		gotBody searchRequestBody
		rawBody []byte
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
		gotAuth = r.Header.Get("x-api-key")
		gotCT = r.Header.Get("Content-Type")
		gotAcc = r.Header.Get("Accept")
		if gotAuthorization := r.Header.Get("Authorization"); gotAuthorization != "" {
			t.Errorf("Authorization header = %q, must not be set", gotAuthorization)
		}
		data, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read body: %v", err)
		} else if err := json.Unmarshal(data, &gotBody); err != nil {
			t.Errorf("decode body: %v", err)
		}
		rawBody = append([]byte(nil), data...)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"search_id":"s1","results":[`+
			`{"url":"https://one.test","title":"One","publish_date":"2026-02-03","excerpts":["first","second"]},`+
			`{"url":"https://two.test","title":null,"publish_date":null,"excerpts":["only"]},`+
			`{"url":"","title":"NoURL","publish_date":"2026-01-01","excerpts":[]}`+
			`],"warnings":[],"usage":{"queries":1}}`)
	}))
	defer srv.Close()

	p := parallel.New(parallel.Config{
		APIKeys: []string{"par-key"},
		BaseURL: srv.URL + "/",
		Client:  srv.Client(),
	})
	out, err := p.Search(context.Background(), provider.SearchQuery{
		Query:          "golang concurrency",
		MaxResults:     5,
		IncludeContent: true,
		IncludeAnswer:  true,
		IncludeDomains: []string{"go.dev"},
		ExcludeDomains: []string{"spam.test"},
		FromDate:       "2026-01-01",
		ToDate:         "2026-02-01",
		TimeRange:      "week",
		Country:        "United States",
	})
	if err != nil {
		t.Fatalf("Search() error = %v", err)
	}
	<-done
	if gotMeth != http.MethodPost || gotPath != "/v1/search" {
		t.Fatalf("request = %s %s, want POST /v1/search", gotMeth, gotPath)
	}
	if gotAuth != "par-key" {
		t.Fatalf("x-api-key = %q, want par-key", gotAuth)
	}
	if gotCT != "application/json" || gotAcc != "application/json" {
		t.Fatalf("headers Content-Type=%q Accept=%q", gotCT, gotAcc)
	}
	if !reflect.DeepEqual(gotBody.SearchQueries, []string{"golang concurrency"}) ||
		gotBody.Advanced.MaxResults != 5 ||
		gotBody.MaxCharsTotal != 50000 ||
		gotBody.Advanced.Location != "us" ||
		!reflect.DeepEqual(gotBody.Advanced.SourcePolicy.IncludeDomains, []string{"go.dev"}) ||
		!reflect.DeepEqual(gotBody.Advanced.SourcePolicy.ExcludeDomains, []string{"spam.test"}) ||
		gotBody.Advanced.SourcePolicy.AfterDate != "2026-01-01" {
		t.Fatalf("request body = %+v", gotBody)
	}
	raw := string(rawBody)
	for _, forbidden := range []string{"to_date", "time_range", "2026-02-01"} {
		if strings.Contains(raw, forbidden) {
			t.Fatalf("raw body = %s, must not contain %q", rawBody, forbidden)
		}
	}
	var top map[string]any
	if err := json.Unmarshal(rawBody, &top); err != nil {
		t.Fatalf("decode raw top level: %v", err)
	}
	for _, forbidden := range []string{"query", "max_results", "excerpts", "to_date", "time_range", "objective"} {
		if _, ok := top[forbidden]; ok {
			t.Fatalf("raw body has top-level %q: %s", forbidden, rawBody)
		}
	}
	if len(out.Results) != 3 {
		t.Fatalf("len(Results) = %d, want 3", len(out.Results))
	}
	first := out.Results[0]
	if first.Title != "One" || first.URL != "https://one.test" || first.Snippet != "first\n\nsecond" ||
		first.Content != "first\n\nsecond" || first.Published != "2026-02-03" ||
		first.Provider != "parallel" || first.Source != "web" {
		t.Fatalf("result[0] = %+v", first)
	}
	second := out.Results[1]
	if second.Title != "" || second.Snippet != "only" || second.Content != "only" ||
		second.Published != "" || second.Provider != "parallel" || second.Source != "web" {
		t.Fatalf("result[1] = %+v", second)
	}
	if out.Results[2].URL != "" || out.Results[2].Snippet != "" || out.Results[2].Content != "" {
		t.Fatalf("result[2] = %+v", out.Results[2])
	}
	if len(out.Citations) != 2 {
		t.Fatalf("len(Citations) = %d, want 2 non-empty URLs", len(out.Citations))
	}
	if out.Citations[0] != (provider.Citation{Title: "One", URL: "https://one.test"}) ||
		out.Citations[1] != (provider.Citation{Title: "", URL: "https://two.test"}) {
		t.Fatalf("Citations = %+v", out.Citations)
	}
	if out.Answer != "" {
		t.Fatalf("Answer = %q, want empty (Parallel returns no answer)", out.Answer)
	}
}

func TestSearchContentOmittedWhenNotRequested(t *testing.T) {
	t.Parallel()
	var (
		gotBody searchRequestBody
		rawBody []byte
		done    = make(chan struct{})
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(done)
		data, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(data, &gotBody)
		rawBody = append([]byte(nil), data...)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"results":[{"url":"https://a.test","title":"A","excerpts":["x","y"]}]}`)
	}))
	defer srv.Close()
	p := parallel.New(parallel.Config{APIKeys: []string{"k"}, BaseURL: srv.URL, Client: srv.Client()})
	out, err := p.Search(context.Background(), provider.SearchQuery{Query: "q"})
	if err != nil {
		t.Fatalf("Search() error = %v", err)
	}
	<-done
	if gotBody.MaxCharsTotal != 0 {
		t.Fatalf("max_chars_total = %d, want omitted", gotBody.MaxCharsTotal)
	}
	if strings.Contains(string(rawBody), "max_chars_total") {
		t.Fatalf("raw body = %s, must omit max_chars_total", rawBody)
	}
	if len(out.Results) != 1 || out.Results[0].Snippet != "x\n\ny" || out.Results[0].Content != "" {
		t.Fatalf("Results = %+v, want snippet only without content", out.Results)
	}
}

func TestSearchModeMapping(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		depth string
		want  string
	}{
		{name: "empty defaults fast", depth: "", want: "fast"},
		{name: "default defaults fast", depth: "default", want: "fast"},
		{name: "unknown defaults fast", depth: "weird", want: "fast"},
		{name: "turbo", depth: "turbo", want: "turbo"},
		{name: "fast", depth: "fast", want: "fast"},
		{name: "ultra-fast maps fast", depth: "ultra-fast", want: "fast"},
		{name: "basic", depth: "basic", want: "basic"},
		{name: "advanced", depth: "advanced", want: "advanced"},
		{name: "bare deep maps advanced", depth: "deep", want: "advanced"},
		{name: "deep prefix maps advanced", depth: "deep-research", want: "advanced"},
		{name: "normalized case", depth: " Turbo ", want: "turbo"},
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
				data, _ := io.ReadAll(r.Body)
				_ = json.Unmarshal(data, &gotBody)
				rawBody = append([]byte(nil), data...)
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"results":[]}`)
			}))
			defer srv.Close()
			p := parallel.New(parallel.Config{APIKeys: []string{"k"}, BaseURL: srv.URL, Client: srv.Client()})
			if _, err := p.Search(context.Background(), provider.SearchQuery{Query: "q", SearchDepth: tc.depth}); err != nil {
				t.Fatalf("Search() error = %v", err)
			}
			<-done
			if gotBody.Mode != tc.want {
				t.Fatalf("mode = %q, want %q", gotBody.Mode, tc.want)
			}
			if !strings.Contains(string(rawBody), `"mode":"`+tc.want+`"`) {
				t.Fatalf("raw body = %s, want explicit mode %q", rawBody, tc.want)
			}
		})
	}
}

func TestSearchTurboDowngradesWithPathPrefixes(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		include  []string
		exclude  []string
		wantMode string
	}{
		{name: "turbo without paths stays turbo", include: []string{"example.com"}, wantMode: "turbo"},
		{name: "turbo include path downgrades to fast", include: []string{"example.com/docs"}, wantMode: "fast"},
		{name: "turbo exclude path downgrades to fast", exclude: []string{"example.com/private/"}, wantMode: "fast"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var (
				gotBody searchRequestBody
				done    = make(chan struct{})
			)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				defer close(done)
				data, _ := io.ReadAll(r.Body)
				_ = json.Unmarshal(data, &gotBody)
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"results":[]}`)
			}))
			defer srv.Close()
			p := parallel.New(parallel.Config{APIKeys: []string{"k"}, BaseURL: srv.URL, Client: srv.Client()})
			if _, err := p.Search(context.Background(), provider.SearchQuery{
				Query:          "q",
				SearchDepth:    "turbo",
				IncludeDomains: tc.include,
				ExcludeDomains: tc.exclude,
			}); err != nil {
				t.Fatalf("Search() error = %v", err)
			}
			<-done
			if gotBody.Mode != tc.wantMode {
				t.Fatalf("mode = %q, want %q", gotBody.Mode, tc.wantMode)
			}
		})
	}
}

func TestSearchMaxResultsDefaultAndClamp(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		input int
		want  int
	}{
		{name: "zero defaults", input: 0, want: 10},
		{name: "negative defaults", input: -3, want: 10},
		{name: "within range", input: 7, want: 7},
		{name: "one", input: 1, want: 1},
		{name: "at max", input: 20, want: 20},
		{name: "clamped high", input: 50, want: 20},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var (
				gotBody searchRequestBody
				done    = make(chan struct{})
			)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				defer close(done)
				data, _ := io.ReadAll(r.Body)
				_ = json.Unmarshal(data, &gotBody)
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"results":[]}`)
			}))
			defer srv.Close()
			p := parallel.New(parallel.Config{APIKeys: []string{"k"}, BaseURL: srv.URL, Client: srv.Client()})
			if _, err := p.Search(context.Background(), provider.SearchQuery{Query: "q", MaxResults: tc.input}); err != nil {
				t.Fatalf("Search() error = %v", err)
			}
			<-done
			if gotBody.Advanced.MaxResults != tc.want {
				t.Fatalf("advanced_settings.max_results = %d, want %d", gotBody.Advanced.MaxResults, tc.want)
			}
		})
	}
}

func TestSearchQueryTruncation(t *testing.T) {
	t.Parallel()
	var (
		gotBody searchRequestBody
		done    = make(chan struct{})
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(done)
		data, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(data, &gotBody)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"results":[]}`)
	}))
	defer srv.Close()
	longQuery := strings.Repeat("é", 6000)
	p := parallel.New(parallel.Config{APIKeys: []string{"k"}, BaseURL: srv.URL, Client: srv.Client()})
	if _, err := p.Search(context.Background(), provider.SearchQuery{Query: longQuery}); err != nil {
		t.Fatalf("Search() error = %v", err)
	}
	<-done
	if len(gotBody.SearchQueries) != 1 || len([]rune(gotBody.SearchQueries[0])) != 200 {
		t.Fatalf("search_queries = %d entries of %d runes, want 1 of 200", len(gotBody.SearchQueries), len([]rune(gotBody.SearchQueries[0])))
	}
}

func TestSearchQueryAndObjective(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name          string
		query         string
		wantQuery     string
		wantObjective string
		checkCompact  bool
	}{
		{
			name:          "short keyword query omits duplicate objective",
			query:         "golang concurrency",
			wantQuery:     "golang concurrency",
			wantObjective: "",
		},
		{
			name:          "padded short query trims and omits duplicate objective",
			query:         "  golang concurrency  ",
			wantQuery:     "golang concurrency",
			wantObjective: "",
		},
		{
			name:          "internal whitespace duplicate objective omitted",
			query:         "golang   concurrency",
			wantQuery:     "golang concurrency",
			wantObjective: "",
		},
		{
			name:          "stopword-only query falls back to bounded words",
			query:         "the and of to in on with the and",
			wantObjective: "the and of to in on with the and",
			checkCompact:  true,
		},
		{
			name:          "long sentence sends original objective and compact keywords",
			query:         "What is the latest guidance on deploying Go services with graceful shutdown and observability in production environments?",
			wantObjective: "What is the latest guidance on deploying Go services with graceful shutdown and observability in production environments?",
			checkCompact:  true,
		},
		{
			name:          "long query truncates objective and query separately",
			query:         strings.Repeat("word ", 1100),
			wantObjective: strings.Repeat("word ", 1000),
			checkCompact:  true,
		},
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
				data, _ := io.ReadAll(r.Body)
				_ = json.Unmarshal(data, &gotBody)
				rawBody = append([]byte(nil), data...)
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"results":[]}`)
			}))
			defer srv.Close()
			p := parallel.New(parallel.Config{APIKeys: []string{"k"}, BaseURL: srv.URL, Client: srv.Client()})
			if _, err := p.Search(context.Background(), provider.SearchQuery{Query: tc.query}); err != nil {
				t.Fatalf("Search() error = %v", err)
			}
			<-done
			if len(gotBody.SearchQueries) != 1 {
				t.Fatalf("search_queries = %v, want one query", gotBody.SearchQueries)
			}
			gotQuery := gotBody.SearchQueries[0]
			if tc.checkCompact {
				if gotQuery == "" || len([]rune(gotQuery)) > 200 || len(strings.Fields(gotQuery)) > 6 {
					t.Fatalf("compact search query = %q (%d runes, %d words), want non-empty <=200 runes and <=6 words",
						gotQuery, len([]rune(gotQuery)), len(strings.Fields(gotQuery)))
				}
				if gotQuery == tc.wantObjective {
					t.Fatalf("search query and objective are identical (%q)", gotQuery)
				}
			} else if gotQuery != tc.wantQuery {
				t.Fatalf("search_queries[0] = %q, want %q", gotQuery, tc.wantQuery)
			}
			if len([]rune(gotBody.Objective)) > 5000 {
				t.Fatalf("objective has %d runes, want <=5000", len([]rune(gotBody.Objective)))
			}
			if gotBody.Objective != tc.wantObjective {
				// For the very long repeated word case, compare a bounded prefix
				// to avoid noisy failure output.
				gotPrefix := gotBody.Objective
				if len(gotPrefix) > 80 {
					gotPrefix = gotPrefix[:80]
				}
				t.Fatalf("objective prefix = %q (len %d), want len %d", gotPrefix, len([]rune(gotBody.Objective)), len([]rune(tc.wantObjective)))
			}
			if tc.wantObjective == "" {
				if strings.Contains(string(rawBody), `"objective"`) {
					t.Fatalf("raw body = %s, must omit duplicate objective", rawBody)
				}
			} else if !strings.Contains(string(rawBody), `"objective":`) {
				t.Fatalf("raw body = %s, want objective", rawBody)
			}
		})
	}
}

func TestSearchForceFreshFetchPolicy(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		forceFresh bool
		wantSent   bool
	}{
		{name: "false omits search fetch policy", forceFresh: false, wantSent: false},
		{name: "true sends search fetch policy", forceFresh: true, wantSent: true},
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
				data, _ := io.ReadAll(r.Body)
				_ = json.Unmarshal(data, &gotBody)
				rawBody = append([]byte(nil), data...)
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"results":[]}`)
			}))
			defer srv.Close()
			p := parallel.New(parallel.Config{APIKeys: []string{"k"}, BaseURL: srv.URL, Client: srv.Client()})
			if _, err := p.Search(context.Background(), provider.SearchQuery{
				Query:      "q",
				ForceFresh: tc.forceFresh,
			}); err != nil {
				t.Fatalf("Search() error = %v", err)
			}
			<-done
			if tc.wantSent {
				if gotBody.Advanced.FetchPolicy == nil ||
					gotBody.Advanced.FetchPolicy.MaxAgeSeconds != 600 ||
					!gotBody.Advanced.FetchPolicy.DisableCacheFallback {
					t.Fatalf("fetch_policy = %+v, want max_age_seconds 600 disable_cache_fallback true", gotBody.Advanced.FetchPolicy)
				}
				if !strings.Contains(string(rawBody), `"fetch_policy":{`) {
					t.Fatalf("raw body = %s, want nested fetch_policy", rawBody)
				}
				if strings.Contains(string(rawBody), `"fetch_policy":{`) && !strings.Contains(string(rawBody), `"advanced_settings":{`) {
					t.Fatalf("raw body = %s, want fetch_policy under advanced_settings", rawBody)
				}
				return
			}
			if gotBody.Advanced.FetchPolicy != nil || strings.Contains(string(rawBody), "fetch_policy") {
				t.Fatalf("raw body = %s, must omit fetch_policy", rawBody)
			}
		})
	}
}

func TestSearchLocationValidation(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		country string
		want    string
	}{
		{name: "documented US code", country: "US", want: "us"},
		{name: "country name normalized", country: "United States", want: "us"},
		{name: "UK alias maps to gb", country: "UK", want: "gb"},
		{name: "documented JP", country: "jp", want: "jp"},
		{name: "unsupported SG code dropped", country: "SG", want: ""},
		{name: "unsupported name dropped", country: "Singapore", want: ""},
		{name: "unknown code dropped", country: "ZZ", want: ""},
		{name: "empty omitted", country: "", want: ""},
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
				data, _ := io.ReadAll(r.Body)
				_ = json.Unmarshal(data, &gotBody)
				rawBody = append([]byte(nil), data...)
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"results":[]}`)
			}))
			defer srv.Close()
			p := parallel.New(parallel.Config{APIKeys: []string{"k"}, BaseURL: srv.URL, Client: srv.Client()})
			if _, err := p.Search(context.Background(), provider.SearchQuery{
				Query:   "q",
				Country: tc.country,
			}); err != nil {
				t.Fatalf("Search() error = %v", err)
			}
			<-done
			if gotBody.Advanced.Location != tc.want {
				t.Fatalf("location = %q, want %q", gotBody.Advanced.Location, tc.want)
			}
			if tc.want == "" && strings.Contains(string(rawBody), `"location"`) {
				t.Fatalf("raw body = %s, must omit unsupported location", rawBody)
			}
		})
	}
}

func TestSearchSourcePolicyDomainCapAndDate(t *testing.T) {
	t.Parallel()
	includes := make([]string, 150)
	excludes := make([]string, 100)
	for i := range includes {
		includes[i] = fmt.Sprintf("inc%d.test", i)
	}
	for i := range excludes {
		excludes[i] = fmt.Sprintf("exc%d.test", i)
	}
	var (
		gotBody searchRequestBody
		rawBody []byte
		done    = make(chan struct{})
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(done)
		data, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(data, &gotBody)
		rawBody = append([]byte(nil), data...)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"results":[]}`)
	}))
	defer srv.Close()
	p := parallel.New(parallel.Config{APIKeys: []string{"k"}, BaseURL: srv.URL, Client: srv.Client()})
	if _, err := p.Search(context.Background(), provider.SearchQuery{
		Query:          "q",
		IncludeDomains: includes,
		ExcludeDomains: excludes,
		FromDate:       "2026-13-40",
	}); err != nil {
		t.Fatalf("Search() error = %v", err)
	}
	<-done
	if len(gotBody.Advanced.SourcePolicy.IncludeDomains) != 100 || len(gotBody.Advanced.SourcePolicy.ExcludeDomains) != 100 {
		t.Fatalf("domains include=%d exclude=%d, want 100/100 split capped to 200 combined",
			len(gotBody.Advanced.SourcePolicy.IncludeDomains), len(gotBody.Advanced.SourcePolicy.ExcludeDomains))
	}
	if len(gotBody.Advanced.SourcePolicy.IncludeDomains)+len(gotBody.Advanced.SourcePolicy.ExcludeDomains) != 200 {
		t.Fatalf("combined domains = %d, want 200",
			len(gotBody.Advanced.SourcePolicy.IncludeDomains)+len(gotBody.Advanced.SourcePolicy.ExcludeDomains))
	}
	if gotBody.Advanced.SourcePolicy.AfterDate != "" || strings.Contains(string(rawBody), "after_date") {
		t.Fatalf("after_date = %q, raw = %s, want omitted for invalid date", gotBody.Advanced.SourcePolicy.AfterDate, rawBody)
	}
	if !reflect.DeepEqual(gotBody.Advanced.SourcePolicy.IncludeDomains[:3], includes[:3]) {
		t.Fatalf("include domains = %v, want prefix of input", gotBody.Advanced.SourcePolicy.IncludeDomains[:3])
	}
	if !reflect.DeepEqual(gotBody.Advanced.SourcePolicy.ExcludeDomains[:3], excludes[:3]) {
		t.Fatalf("exclude domains = %v, want prefix of input", gotBody.Advanced.SourcePolicy.ExcludeDomains[:3])
	}
}

func TestSearchSourcePolicyNormalization(t *testing.T) {
	t.Parallel()
	var (
		gotBody searchRequestBody
		done    = make(chan struct{})
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(done)
		data, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(data, &gotBody)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"results":[]}`)
	}))
	defer srv.Close()
	p := parallel.New(parallel.Config{APIKeys: []string{"k"}, BaseURL: srv.URL, Client: srv.Client()})
	if _, err := p.Search(context.Background(), provider.SearchQuery{
		Query: "q",
		IncludeDomains: []string{
			" https://Example.COM:443/path?x=1 ",
			"go.dev/",
			"",
			"go.dev",
			"http://sub.go.dev/docs",
			"bad domain",
			"*.Example.com/docs/*",
			"reddit.com/r/LocalLLaMA",
			" HTTPS://Docs.Example.org/API/* ",
			".GOV",
			"https://user@example.com",
			"example.com:notaport",
			"https://Site.Test/a/./b/../c/",
			"site.test/.",
			"site.test//docs//",
			"site.test/Docs/",
		},
		ExcludeDomains: []string{
			"HTTPS://Spam.Test/a/b",
			" https://Spam.Test/a/b ",
			"spam.test",
		},
	}); err != nil {
		t.Fatalf("Search() error = %v", err)
	}
	<-done
	wantInclude := []string{
		"example.com/path",
		"go.dev",
		"sub.go.dev/docs",
		"*.example.com/docs/*",
		"reddit.com/r/LocalLLaMA",
		"docs.example.org/API/*",
		".gov",
		"site.test/a/c",
		"site.test",
		"site.test/docs",
		"site.test/Docs",
	}
	wantExclude := []string{"spam.test/a/b", "spam.test"}
	if !reflect.DeepEqual(gotBody.Advanced.SourcePolicy.IncludeDomains, wantInclude) ||
		!reflect.DeepEqual(gotBody.Advanced.SourcePolicy.ExcludeDomains, wantExclude) {
		t.Fatalf("source_policy include=%v exclude=%v, want %v/%v",
			gotBody.Advanced.SourcePolicy.IncludeDomains, gotBody.Advanced.SourcePolicy.ExcludeDomains,
			wantInclude, wantExclude)
	}
}

func TestSearchSourcePolicyRemovesOverlappingIncludes(t *testing.T) {
	t.Parallel()
	var (
		gotBody searchRequestBody
		done    = make(chan struct{})
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(done)
		data, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(data, &gotBody)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"results":[]}`)
	}))
	defer srv.Close()
	p := parallel.New(parallel.Config{APIKeys: []string{"k"}, BaseURL: srv.URL, Client: srv.Client()})
	if _, err := p.Search(context.Background(), provider.SearchQuery{
		Query: "q",
		IncludeDomains: []string{
			"https://Spam.Test/a/b",
			"go.dev",
			"spam.test",
		},
		ExcludeDomains: []string{
			"HTTPS://SPAM.TEST/a/b",
			" spam.test ",
		},
	}); err != nil {
		t.Fatalf("Search() error = %v", err)
	}
	<-done
	wantInclude := []string{"go.dev"}
	wantExclude := []string{"spam.test/a/b", "spam.test"}
	if !reflect.DeepEqual(gotBody.Advanced.SourcePolicy.IncludeDomains, wantInclude) ||
		!reflect.DeepEqual(gotBody.Advanced.SourcePolicy.ExcludeDomains, wantExclude) {
		t.Fatalf("source_policy include=%v exclude=%v, want %v/%v (exclude wins on normalized overlaps)",
			gotBody.Advanced.SourcePolicy.IncludeDomains, gotBody.Advanced.SourcePolicy.ExcludeDomains,
			wantInclude, wantExclude)
	}
}

func TestSearchSourcePolicyKeepsExcludesBeyondCombinedCap(t *testing.T) {
	t.Parallel()
	makeDomains := func(prefix string, n int) []string {
		out := make([]string, n)
		for i := range out {
			out[i] = fmt.Sprintf("%s%d.test", prefix, i)
		}
		return out
	}
	tests := []struct {
		name         string
		include      []string
		exclude      []string
		wantInclude  int
		wantExclude  int
		wantExcEqual bool
	}{
		{
			name:         "many includes keep all excludes",
			include:      makeDomains("inc", 250),
			exclude:      makeDomains("exc", 50),
			wantInclude:  150,
			wantExclude:  50,
			wantExcEqual: true,
		},
		{
			name:        "single include yields capacity to long exclude list",
			include:     []string{"inc0.test"},
			exclude:     makeDomains("exc", 250),
			wantInclude: 0,
			wantExclude: 200,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var (
				gotBody searchRequestBody
				done    = make(chan struct{})
			)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				defer close(done)
				data, _ := io.ReadAll(r.Body)
				_ = json.Unmarshal(data, &gotBody)
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"results":[]}`)
			}))
			defer srv.Close()
			p := parallel.New(parallel.Config{APIKeys: []string{"k"}, BaseURL: srv.URL, Client: srv.Client()})
			if _, err := p.Search(context.Background(), provider.SearchQuery{
				Query:          "q",
				IncludeDomains: tc.include,
				ExcludeDomains: tc.exclude,
			}); err != nil {
				t.Fatalf("Search() error = %v", err)
			}
			<-done
			if len(gotBody.Advanced.SourcePolicy.IncludeDomains) != tc.wantInclude ||
				len(gotBody.Advanced.SourcePolicy.ExcludeDomains) != tc.wantExclude {
				t.Fatalf("domains include=%d exclude=%d, want %d/%d",
					len(gotBody.Advanced.SourcePolicy.IncludeDomains),
					len(gotBody.Advanced.SourcePolicy.ExcludeDomains),
					tc.wantInclude, tc.wantExclude)
			}
			if tc.wantExcEqual && !reflect.DeepEqual(gotBody.Advanced.SourcePolicy.ExcludeDomains, tc.exclude) {
				t.Fatalf("exclude domains = %v, want all input excludes", gotBody.Advanced.SourcePolicy.ExcludeDomains)
			}
			if tc.wantExclude > 0 && !reflect.DeepEqual(gotBody.Advanced.SourcePolicy.ExcludeDomains, tc.exclude[:tc.wantExclude]) {
				t.Fatalf("exclude domains = %v, want prefix of input excludes", gotBody.Advanced.SourcePolicy.ExcludeDomains)
			}
		})
	}
}

func TestSearchOmitsEmptySourcePolicyAndLocation(t *testing.T) {
	t.Parallel()
	var (
		rawBody []byte
		done    = make(chan struct{})
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(done)
		data, _ := io.ReadAll(r.Body)
		rawBody = append([]byte(nil), data...)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"results":[]}`)
	}))
	defer srv.Close()
	p := parallel.New(parallel.Config{APIKeys: []string{"k"}, BaseURL: srv.URL, Client: srv.Client()})
	if _, err := p.Search(context.Background(), provider.SearchQuery{Query: "q", Country: "ZZ"}); err != nil {
		t.Fatalf("Search() error = %v", err)
	}
	<-done
	for _, forbidden := range []string{"source_policy", "location"} {
		if strings.Contains(string(rawBody), forbidden) {
			t.Fatalf("raw body = %s, must omit %q", rawBody, forbidden)
		}
	}
}

func TestSearchKeyFailoverOn401(t *testing.T) {
	t.Parallel()
	var (
		mu    sync.Mutex
		auths []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		auths = append(auths, r.Header.Get("x-api-key"))
		n := len(auths)
		mu.Unlock()
		if n == 1 {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, "invalid key")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"results":[{"url":"https://ok.test","title":"OK","excerpts":["ok"]}]}`)
	}))
	defer srv.Close()
	p := parallel.New(parallel.Config{
		APIKeys: []string{"par-first", "par-second"},
		BaseURL: srv.URL,
		Client:  srv.Client(),
	})
	out, err := p.Search(context.Background(), provider.SearchQuery{Query: "q"})
	if err != nil {
		t.Fatalf("Search() error = %v", err)
	}
	if len(out.Results) != 1 || out.Results[0].URL != "https://ok.test" {
		t.Fatalf("Results = %+v, want one result", out.Results)
	}
	mu.Lock()
	gotAuths := append([]string(nil), auths...)
	mu.Unlock()
	if !reflect.DeepEqual(gotAuths, []string{"par-first", "par-second"}) {
		t.Fatalf("x-api-key sequence = %v, want [par-first par-second]", gotAuths)
	}
	if got := p.AvailableKeys(); got != 1 {
		t.Fatalf("AvailableKeys() = %d, want 1 after 401 rotates and cools the failed key", got)
	}
}

func TestSearchErrorStatuses(t *testing.T) {
	t.Parallel()
	t.Run("402 cools keys and rotates without strikes", func(t *testing.T) {
		t.Parallel()
		var (
			mu      sync.Mutex
			auths   []string
			lastKey string
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			auths = append(auths, r.Header.Get("x-api-key"))
			lastKey = r.Header.Get("x-api-key")
			mu.Unlock()
			w.WriteHeader(http.StatusPaymentRequired)
			_, _ = io.WriteString(w, "no credits for "+r.Header.Get("x-api-key"))
		}))
		defer srv.Close()
		pool := keypool.New([]string{"par-key-1", "par-key-2"})
		p := parallel.New(parallel.Config{
			Keys:    pool,
			BaseURL: srv.URL,
			Client:  srv.Client(),
		})
		_, err := p.Search(context.Background(), provider.SearchQuery{Query: "q"})
		if err == nil {
			t.Fatal("Search() error = nil, want error")
		}
		var httpErr *provider.HTTPError
		if !errors.As(err, &httpErr) {
			t.Fatalf("error = %v, want *provider.HTTPError", err)
		}
		if httpErr.Provider != "parallel" || httpErr.Status != http.StatusPaymentRequired ||
			!httpErr.Retryable || httpErr.RetryAfter != 60*time.Second {
			t.Fatalf("HTTPError = %+v, want retryable parallel 402 with 60s cooldown", *httpErr)
		}
		if !errors.Is(err, provider.ErrQuotaExhausted) {
			t.Fatalf("errors.Is(err, ErrQuotaExhausted) = false for %v", err)
		}
		if info := provider.ClassifyError(err); info.Code != provider.ErrorCodeQuotaExceeded {
			t.Fatalf("classified error = %+v, want quota_exceeded", info)
		}
		mu.Lock()
		secret := lastKey
		gotAuths := append([]string(nil), auths...)
		mu.Unlock()
		if strings.Contains(err.Error(), secret) {
			t.Fatalf("error leaked API key: %v", err)
		}
		if want := []string{"par-key-1", "par-key-2"}; !reflect.DeepEqual(gotAuths, want) {
			t.Fatalf("x-api-key sequence = %v, want %v", gotAuths, want)
		}
		if got := p.AvailableKeys(); got != 0 {
			t.Fatalf("AvailableKeys() = %d, want 0 (both keys cooling)", got)
		}
		for i := range 2 {
			if got := pool.Failures(i); got != 0 {
				t.Fatalf("Failures(%d) = %d, want 0 (quota exhaustion is not a strike)", i, got)
			}
		}
	})

	t.Run("402 on first key rotates to healthy second key", func(t *testing.T) {
		t.Parallel()
		var (
			mu    sync.Mutex
			auths []string
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			auths = append(auths, r.Header.Get("x-api-key"))
			n := len(auths)
			mu.Unlock()
			if n == 1 {
				w.WriteHeader(http.StatusPaymentRequired)
				_, _ = io.WriteString(w, "no credits")
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"results":[{"url":"https://ok.test","title":"OK","excerpts":["ok"]}]}`)
		}))
		defer srv.Close()
		p := parallel.New(parallel.Config{
			APIKeys: []string{"par-key-1", "par-key-2"},
			BaseURL: srv.URL,
			Client:  srv.Client(),
		})
		out, err := p.Search(context.Background(), provider.SearchQuery{Query: "q"})
		if err != nil {
			t.Fatalf("Search() error = %v, want rotation past 402", err)
		}
		if len(out.Results) != 1 || out.Results[0].URL != "https://ok.test" {
			t.Fatalf("Results = %+v, want one result", out.Results)
		}
		mu.Lock()
		gotAuths := append([]string(nil), auths...)
		mu.Unlock()
		if want := []string{"par-key-1", "par-key-2"}; !reflect.DeepEqual(gotAuths, want) {
			t.Fatalf("x-api-key sequence = %v, want %v", gotAuths, want)
		}
		if got := p.AvailableKeys(); got != 1 {
			t.Fatalf("AvailableKeys() = %d, want 1 (first key cooling, second ready)", got)
		}
	})

	t.Run("422 is terminal", func(t *testing.T) {
		t.Parallel()
		var (
			requests int
			mu       sync.Mutex
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			requests++
			mu.Unlock()
			w.WriteHeader(http.StatusUnprocessableEntity)
			_, _ = io.WriteString(w, `{"error":{"message":"bad request"}}`)
		}))
		defer srv.Close()
		p := parallel.New(parallel.Config{
			APIKeys: []string{"par-key-1", "par-key-2"},
			BaseURL: srv.URL,
			Client:  srv.Client(),
		})
		_, err := p.Search(context.Background(), provider.SearchQuery{Query: "q"})
		if err == nil {
			t.Fatal("Search() error = nil, want error")
		}
		var httpErr *provider.HTTPError
		if !errors.As(err, &httpErr) {
			t.Fatalf("error = %v, want *provider.HTTPError", err)
		}
		if httpErr.Status != http.StatusUnprocessableEntity || httpErr.Retryable {
			t.Fatalf("HTTPError = %+v, want terminal 422", *httpErr)
		}
		mu.Lock()
		gotRequests := requests
		mu.Unlock()
		if gotRequests != 1 {
			t.Fatalf("requests = %d, want 1 for terminal 422", gotRequests)
		}
		if got := p.AvailableKeys(); got != 2 {
			t.Fatalf("AvailableKeys() = %d, want 2 (422 must not penalize keys)", got)
		}
	})
}

func TestForbiddenTerminalNoKeyRotation(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		call func(*parallel.Provider) error
	}{
		{
			name: "search",
			call: func(p *parallel.Provider) error {
				_, err := p.Search(context.Background(), provider.SearchQuery{Query: "q"})
				return err
			},
		},
		{
			name: "extract",
			call: func(p *parallel.Provider) error {
				_, err := p.Extract(context.Background(), provider.ExtractQuery{URL: "https://example.com/page"})
				return err
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var (
				mu       sync.Mutex
				keys     []string
				requests int
			)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				keys = append(keys, r.Header.Get("x-api-key"))
				requests++
				mu.Unlock()
				w.WriteHeader(http.StatusForbidden)
				_, _ = io.WriteString(w, "forbidden")
			}))
			defer srv.Close()

			p := parallel.New(parallel.Config{
				APIKeys: []string{"par-first", "par-second"},
				BaseURL: srv.URL,
				Client:  srv.Client(),
			})
			err := tc.call(p)
			var httpErr *provider.HTTPError
			if !errors.As(err, &httpErr) {
				t.Fatalf("error = %v, want *provider.HTTPError", err)
			}
			if httpErr.Provider != "parallel" || httpErr.Status != http.StatusForbidden || httpErr.Retryable {
				t.Fatalf("HTTPError = %+v, want non-retryable parallel 403", *httpErr)
			}
			mu.Lock()
			gotKeys := append([]string(nil), keys...)
			gotRequests := requests
			mu.Unlock()
			if gotRequests != 1 || !reflect.DeepEqual(gotKeys, []string{"par-first"}) {
				t.Fatalf("requests = %d keys = %v, want single request with first key", gotRequests, gotKeys)
			}
			if got := p.AvailableKeys(); got != 2 {
				t.Fatalf("AvailableKeys() = %d, want 2 (403 must not penalize keys)", got)
			}
		})
	}
}

func TestExtract402CoolsKeyAndRotates(t *testing.T) {
	t.Parallel()
	var (
		mu       sync.Mutex
		keys     []string
		requests int
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests++
		n := requests
		keys = append(keys, r.Header.Get("x-api-key"))
		mu.Unlock()
		if n == 1 {
			w.WriteHeader(http.StatusPaymentRequired)
			_, _ = io.WriteString(w, "no credits")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"results":[{"url":"https://example.com/page","title":"T","full_content":"body"}]}`)
	}))
	defer srv.Close()
	p := parallel.New(parallel.Config{
		APIKeys: []string{"par-first", "par-second"},
		BaseURL: srv.URL,
		Client:  srv.Client(),
	})
	res, err := p.Extract(context.Background(), provider.ExtractQuery{URL: "https://example.com/page"})
	if err != nil {
		t.Fatalf("Extract() error = %v, want rotation past 402", err)
	}
	if res.Content != "body" {
		t.Fatalf("Content = %q, want body", res.Content)
	}
	mu.Lock()
	gotRequests, gotKeys := requests, append([]string(nil), keys...)
	mu.Unlock()
	if gotRequests != 2 || !reflect.DeepEqual(gotKeys, []string{"par-first", "par-second"}) {
		t.Fatalf("requests = %d keys = %v, want 2 requests with [par-first par-second]", gotRequests, gotKeys)
	}
	if got := p.AvailableKeys(); got != 1 {
		t.Fatalf("AvailableKeys() = %d, want 1 (first key cooling, second ready)", got)
	}
}

func TestExtractRequestShapeAndMapping(t *testing.T) {
	t.Parallel()
	const rawURL = "https://example.com/page"
	tests := []struct {
		name          string
		query         string
		maxChars      int
		forceFresh    bool
		response      string
		wantMax       int
		wantURL       string
		wantTitle     string
		wantContent   string
		wantTruncated bool
		wantWarnings  []string
	}{
		{
			name:        "forwards objective and prefers final_url",
			query:       "  focus on pricing  ",
			maxChars:    100,
			response:    `{"results":[{"url":"https://example.com/page","final_url":"https://example.com/landed","title":"Moved","full_content":"body"}]}`,
			wantMax:     116,
			wantURL:     "https://example.com/landed",
			wantTitle:   "Moved",
			wantContent: "body",
		},
		{
			name:          "default max chars selects matching URL",
			maxChars:      0,
			wantMax:       8016,
			response:      `{"results":[{"url":"https://other.example.com/","title":"Other","full_content":"other"},{"url":"https://example.com/page","title":"Matching","publish_date":"2026-02-01","excerpts":["ex"],"full_content":"  full body  "}],"warnings":[{"type":"warning","message":"w1"},{"type":"warning","message":"Neither objective nor search_queries were provided, provide at least one to increase the relevance of excerpts."}]}`,
			wantURL:       rawURL,
			wantTitle:     "Matching",
			wantContent:   "full body",
			wantTruncated: false,
			wantWarnings:  []string{"w1"},
		},
		{
			name:        "excerpts fallback",
			maxChars:    100,
			wantMax:     116,
			response:    `{"results":[{"url":"https://example.com/page","title":"Ex","excerpts":["one","two"],"full_content":"   "}]}`,
			wantURL:     rawURL,
			wantTitle:   "Ex",
			wantContent: "one\n\ntwo",
		},
		{
			name:          "truncates to max chars",
			maxChars:      4,
			wantMax:       20,
			response:      `{"results":[{"url":"https://example.com/page","title":"T","full_content":"abcdef"}]}`,
			wantURL:       rawURL,
			wantTitle:     "T",
			wantContent:   "abcd",
			wantTruncated: true,
		},
		{
			name:          "upstream response filling probe cap is marked truncated",
			maxChars:      100,
			wantMax:       116,
			response:      `{"results":[{"url":"https://example.com/page","title":"T","full_content":"` + strings.Repeat("a", 116) + `"}]}`,
			wantURL:       rawURL,
			wantTitle:     "T",
			wantContent:   strings.Repeat("a", 100),
			wantTruncated: true,
		},
		{
			name:        "no matching URL uses first result",
			maxChars:    100,
			wantMax:     116,
			response:    `{"results":[{"url":"https://other.example.com/","title":"First","full_content":"first text"}]}`,
			wantURL:     "https://other.example.com/",
			wantTitle:   "First",
			wantContent: "first text",
		},
		{
			name:        "empty result URL falls back to query URL",
			maxChars:    100,
			wantMax:     116,
			response:    `{"results":[{"url":"","title":"No URL","full_content":"body"}]}`,
			wantURL:     rawURL,
			wantTitle:   "No URL",
			wantContent: "body",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var (
				gotBody extractRequestBody
				rawBody []byte
				gotAuth string
				gotCT   string
				gotAcc  string
				gotPath string
				gotMeth string
				done    = make(chan struct{})
			)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				defer close(done)
				gotMeth, gotPath = r.Method, r.URL.Path
				gotAuth = r.Header.Get("x-api-key")
				gotCT = r.Header.Get("Content-Type")
				gotAcc = r.Header.Get("Accept")
				data, err := io.ReadAll(r.Body)
				if err != nil {
					t.Errorf("read body: %v", err)
				} else if err := json.Unmarshal(data, &gotBody); err != nil {
					t.Errorf("decode body: %v", err)
				}
				rawBody = append([]byte(nil), data...)
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, tc.response)
			}))
			defer srv.Close()
			p := parallel.New(parallel.Config{
				APIKeys: []string{"par-key"},
				BaseURL: srv.URL,
				Client:  srv.Client(),
			})
			res, err := p.Extract(context.Background(), provider.ExtractQuery{
				URL:        rawURL,
				Query:      tc.query,
				MaxChars:   tc.maxChars,
				ForceFresh: tc.forceFresh,
			})
			if err != nil {
				t.Fatalf("Extract() error = %v", err)
			}
			<-done
			if gotMeth != http.MethodPost || gotPath != "/v1/extract" {
				t.Fatalf("request = %s %s, want POST /v1/extract", gotMeth, gotPath)
			}
			if gotAuth != "par-key" {
				t.Fatalf("x-api-key = %q, want par-key", gotAuth)
			}
			if gotCT != "application/json" || gotAcc != "application/json" {
				t.Fatalf("headers Content-Type=%q Accept=%q", gotCT, gotAcc)
			}
			if !reflect.DeepEqual(gotBody.URLs, []string{rawURL}) {
				t.Fatalf("urls = %v, want [%s]", gotBody.URLs, rawURL)
			}
			if wantObjective := strings.TrimSpace(tc.query); gotBody.Objective != wantObjective {
				t.Fatalf("objective = %q, want %q", gotBody.Objective, wantObjective)
			}
			if tc.query == "" && strings.Contains(string(rawBody), `"objective"`) {
				t.Fatalf("raw body = %s, must omit objective", rawBody)
			}
			if gotBody.Advanced.FullContent.MaxCharsPerResult != tc.wantMax {
				t.Fatalf("full_content.max_chars_per_result = %d, want %d",
					gotBody.Advanced.FullContent.MaxCharsPerResult, tc.wantMax)
			}
			if gotBody.Advanced.ExcerptSettings.MaxCharsPerResult != 2000 {
				t.Fatalf("excerpt_settings.max_chars_per_result = %d, want 2000",
					gotBody.Advanced.ExcerptSettings.MaxCharsPerResult)
			}
			raw := string(rawBody)
			for _, forbidden := range []string{`"excerpts"`, `"full_content"`, `"fetch_policy"`} {
				if strings.Contains(raw, forbidden) && !strings.Contains(raw, `"advanced_settings"`) {
					t.Fatalf("raw body = %s, unexpected %q", rawBody, forbidden)
				}
			}
			// Ensure only the nested advanced_settings fields exist at top level.
			var top map[string]any
			if err := json.Unmarshal(rawBody, &top); err != nil {
				t.Fatalf("decode raw top level: %v", err)
			}
			if _, ok := top["excerpts"]; ok {
				t.Fatalf("raw body has top-level excerpts: %s", rawBody)
			}
			if _, ok := top["full_content"]; ok {
				t.Fatalf("raw body has top-level full_content: %s", rawBody)
			}
			if _, ok := top["fetch_policy"]; ok {
				t.Fatalf("raw body has top-level fetch_policy: %s", rawBody)
			}
			if gotBody.Advanced.FetchPolicy != nil {
				t.Fatalf("fetch_policy = %+v, want omitted when ForceFresh false", *gotBody.Advanced.FetchPolicy)
			}
			if res.URL != tc.wantURL || res.Title != tc.wantTitle || res.Provider != "parallel" ||
				res.Content != tc.wantContent || res.Truncated != tc.wantTruncated ||
				!reflect.DeepEqual(res.Warnings, tc.wantWarnings) {
				t.Fatalf("Extract() = %+v, want url=%q title=%q content=%q truncated=%v warnings=%v",
					res, tc.wantURL, tc.wantTitle, tc.wantContent, tc.wantTruncated, tc.wantWarnings)
			}
		})
	}
}

func TestExtractForceFreshFetchPolicy(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		forceFresh bool
		wantSent   bool
	}{
		{name: "false omits fetch policy", forceFresh: false, wantSent: false},
		{name: "true sends fetch policy", forceFresh: true, wantSent: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var (
				gotBody extractRequestBody
				rawBody []byte
				done    = make(chan struct{})
			)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				defer close(done)
				data, _ := io.ReadAll(r.Body)
				_ = json.Unmarshal(data, &gotBody)
				rawBody = append([]byte(nil), data...)
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"results":[{"url":"https://example.com/page","title":"T","full_content":"ok"}]}`)
			}))
			defer srv.Close()
			p := parallel.New(parallel.Config{APIKeys: []string{"k"}, BaseURL: srv.URL, Client: srv.Client()})
			if _, err := p.Extract(context.Background(), provider.ExtractQuery{
				URL:        "https://example.com/page",
				ForceFresh: tc.forceFresh,
			}); err != nil {
				t.Fatalf("Extract() error = %v", err)
			}
			<-done
			if tc.wantSent {
				if gotBody.Advanced.FetchPolicy == nil ||
					gotBody.Advanced.FetchPolicy.MaxAgeSeconds != 600 ||
					!gotBody.Advanced.FetchPolicy.DisableCacheFallback {
					t.Fatalf("fetch_policy = %+v, want max_age_seconds 600 disable_cache_fallback true", gotBody.Advanced.FetchPolicy)
				}
				if !strings.Contains(string(rawBody), `"max_age_seconds":600`) ||
					!strings.Contains(string(rawBody), `"disable_cache_fallback":true`) {
					t.Fatalf("raw body = %s, want fetch policy values", rawBody)
				}
				return
			}
			if gotBody.Advanced.FetchPolicy != nil || strings.Contains(string(rawBody), "fetch_policy") {
				t.Fatalf("raw body = %s, must omit fetch_policy", rawBody)
			}
		})
	}
}

func TestExtractEmptyContentAndPerURLErrorMapping(t *testing.T) {
	t.Parallel()
	const rawURL = "https://example.com/page"
	tests := []struct {
		name     string
		response string
		wantBody string
	}{
		{
			name:     "matching error content",
			response: `{"results":[],"errors":[{"url":"https://example.com/page","error_type":"fetch_error","http_status_code":403,"content":"blocked by site"}]}`,
			wantBody: "blocked by site",
		},
		{
			name:     "matching error falls back to type",
			response: `{"results":[],"errors":[{"url":"https://example.com/page","error_type":"timeout","http_status_code":504,"content":"  "}]}`,
			wantBody: "timeout",
		},
		{
			name:     "result with empty content and matching error",
			response: `{"results":[{"url":"https://example.com/page","title":"T","full_content":"  ","excerpts":[" "]}],"errors":[{"url":"https://example.com/page","error_type":"empty","content":"no body"}]}`,
			wantBody: "no body",
		},
		{
			name:     "no results empty content",
			response: `{"results":[]}`,
			wantBody: "empty content",
		},
		{
			name:     "result without content",
			response: `{"results":[{"url":"https://example.com/page","title":"T"}]}`,
			wantBody: "empty content",
		},
		{
			name:     "unrelated error with empty result",
			response: `{"results":[],"errors":[{"url":"https://other.test","error_type":"other","content":"other failure"}]}`,
			wantBody: "other failure",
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
			p := parallel.New(parallel.Config{APIKeys: []string{"parallel-test-key"}, BaseURL: srv.URL, Client: srv.Client()})
			_, err := p.Extract(context.Background(), provider.ExtractQuery{URL: rawURL, MaxChars: 100})
			if err == nil {
				t.Fatal("Extract() error = nil, want error")
			}
			var httpErr *provider.HTTPError
			if !errors.As(err, &httpErr) {
				t.Fatalf("error = %v, want *provider.HTTPError", err)
			}
			if httpErr.Provider != "parallel" || httpErr.Status != 0 ||
				httpErr.Body != tc.wantBody || httpErr.Retryable {
				t.Fatalf("HTTPError = %+v, want provider parallel status 0 body %q", *httpErr, tc.wantBody)
			}
		})
	}
}

func TestExtractErrorRedactsActiveKey(t *testing.T) {
	t.Parallel()
	const secret = "par-secret-123"
	tests := []struct {
		name     string
		response string
		wantBody string
	}{
		{
			name:     "error content",
			response: `{"results":[],"errors":[{"url":"https://example.com/page","error_type":"fetch_error","http_status_code":403,"content":"rejected key ` + secret + `"}]}`,
			wantBody: "rejected key [redacted]",
		},
		{
			name:     "error type fallback",
			response: `{"results":[],"errors":[{"url":"https://example.com/page","error_type":"rejected ` + secret + `","http_status_code":403}]}`,
			wantBody: "rejected [redacted]",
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
			p := parallel.New(parallel.Config{APIKeys: []string{secret}, BaseURL: srv.URL, Client: srv.Client()})
			_, err := p.Extract(context.Background(), provider.ExtractQuery{URL: "https://example.com/page", MaxChars: 100})
			if err == nil {
				t.Fatal("Extract() error = nil, want error")
			}
			if strings.Contains(err.Error(), secret) {
				t.Fatalf("error leaked API key: %v", err)
			}
			var httpErr *provider.HTTPError
			if !errors.As(err, &httpErr) {
				t.Fatalf("error = %v, want *provider.HTTPError", err)
			}
			if httpErr.Body != tc.wantBody {
				t.Fatalf("HTTPError.Body = %q, want %q", httpErr.Body, tc.wantBody)
			}
		})
	}
}

func TestExtractWarningsRedactActiveKey(t *testing.T) {
	t.Parallel()
	const secret = "par-secret-warning"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"results":[{"url":"https://example.com/page","title":"T","full_content":"ok"}],`+
			`"warnings":[{"type":"warning","message":"message leaked `+secret+`"},{"type":"type leaked `+secret+`","message":"  "}],`+
			`"errors":[{"url":"https://other.test/a","error_type":"fetch_error","content":"other content leaked `+secret+`"},`+
			`{"url":"https://other.test/b","error_type":"other type leaked `+secret+`","content":"  "}]}`)
	}))
	defer srv.Close()
	p := parallel.New(parallel.Config{APIKeys: []string{secret}, BaseURL: srv.URL, Client: srv.Client()})
	res, err := p.Extract(context.Background(), provider.ExtractQuery{URL: "https://example.com/page", MaxChars: 100})
	if err != nil {
		t.Fatalf("Extract() error = %v", err)
	}
	want := []string{
		"message leaked [redacted]",
		"type leaked [redacted]",
		"other content leaked [redacted]",
		"other type leaked [redacted]",
	}
	if !reflect.DeepEqual(res.Warnings, want) {
		t.Fatalf("Warnings = %v, want %v", res.Warnings, want)
	}
	if strings.Contains(strings.Join(res.Warnings, " "), secret) {
		t.Fatalf("Warnings leaked API key: %v", res.Warnings)
	}
}

func TestExtractKeyFailoverOn401(t *testing.T) {
	t.Parallel()
	var (
		mu    sync.Mutex
		auths []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		auths = append(auths, r.Header.Get("x-api-key"))
		n := len(auths)
		mu.Unlock()
		if n == 1 {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, "bad key")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"results":[{"url":"https://example.com/page","title":"T","full_content":"ok"}]}`)
	}))
	defer srv.Close()
	p := parallel.New(parallel.Config{
		APIKeys: []string{"par-first", "par-second"},
		BaseURL: srv.URL,
		Client:  srv.Client(),
	})
	res, err := p.Extract(context.Background(), provider.ExtractQuery{URL: "https://example.com/page", MaxChars: 100})
	if err != nil {
		t.Fatalf("Extract() error = %v", err)
	}
	if res.Content != "ok" || res.Provider != "parallel" {
		t.Fatalf("Extract() = %+v", res)
	}
	mu.Lock()
	gotAuths := append([]string(nil), auths...)
	mu.Unlock()
	if !reflect.DeepEqual(gotAuths, []string{"par-first", "par-second"}) {
		t.Fatalf("x-api-key sequence = %v, want [par-first par-second]", gotAuths)
	}
}

func TestExtractAdvertisesOnlyMarkdownFormat(t *testing.T) {
	t.Parallel()
	info, ok := provider.ProviderInfoByName("parallel")
	if !ok {
		t.Fatal("parallel missing from provider registry")
	}
	if !reflect.DeepEqual(info.ExtractCaps.Formats, []provider.ExtractFormat{provider.FormatMarkdown}) {
		t.Fatalf("parallel ExtractCaps.Formats = %v, want [markdown]", info.ExtractCaps.Formats)
	}
	var (
		rawBody []byte
		done    = make(chan struct{})
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(done)
		rawBody, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"results":[{"url":"https://example.com/page","title":"T","full_content":"markdown body"}]}`)
	}))
	defer srv.Close()
	p := parallel.New(parallel.Config{APIKeys: []string{"k"}, BaseURL: srv.URL, Client: srv.Client()})
	res, err := p.Extract(context.Background(), provider.ExtractQuery{
		URL:      "https://example.com/page",
		Formats:  []string{"text"},
		MaxChars: 100,
	})
	if err != nil {
		t.Fatalf("Extract() error = %v", err)
	}
	<-done
	if res.Content != "markdown body" {
		t.Fatalf("Content = %q, want markdown body", res.Content)
	}
	for _, forbidden := range []string{`"formats"`, `"format"`} {
		if strings.Contains(string(rawBody), forbidden) {
			t.Fatalf("raw body = %s, must not claim unsupported %s", rawBody, forbidden)
		}
	}
}

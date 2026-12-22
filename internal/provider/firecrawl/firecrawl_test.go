package firecrawl_test

import (
	"context"
	"encoding/json/jsontext"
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

	"github.com/jveko/trellis/internal/health"
	"github.com/jveko/trellis/internal/keypool"
	"github.com/jveko/trellis/internal/provider"
	"github.com/jveko/trellis/internal/provider/firecrawl"
)

type scrapeOptionsBody struct {
	Formats          []string `json:"formats"`
	OnlyMainContent  bool     `json:"onlyMainContent"`
	OnlyCleanContent bool     `json:"onlyCleanContent"`
	MaxAge           int64    `json:"maxAge"`
	StoreInCache     bool     `json:"storeInCache"`
	Proxy            string   `json:"proxy"`
}

type dateRangeBody struct {
	From string `json:"from"`
	To   string `json:"to"`
}

type searchRequestBody struct {
	Query          string             `json:"query"`
	Limit          int                `json:"limit"`
	Sources        []string           `json:"sources"`
	Categories     []string           `json:"categories"`
	IncludeDomains []string           `json:"includeDomains"`
	ExcludeDomains []string           `json:"excludeDomains"`
	Date           *dateRangeBody     `json:"date"`
	TBS            string             `json:"tbs"`
	Country        string             `json:"country"`
	ScrapeOptions  *scrapeOptionsBody `json:"scrapeOptions"`
}

type scrapeRequestBody struct {
	URL              string   `json:"url"`
	Formats          []string `json:"formats"`
	OnlyMainContent  bool     `json:"onlyMainContent"`
	OnlyCleanContent bool     `json:"onlyCleanContent"`
	MaxAge           int64    `json:"maxAge"`
	StoreInCache     bool     `json:"storeInCache"`
	Proxy            string   `json:"proxy"`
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

func TestStatusAndCapabilities(t *testing.T) {
	t.Parallel()
	p := firecrawl.New(firecrawl.Config{APIKeys: []string{"k1", "k2"}})
	if p.Name() != "firecrawl" {
		t.Fatalf("Name() = %q, want firecrawl", p.Name())
	}
	caps := p.Capabilities()
	for _, want := range []provider.Capability{provider.CapSearch, provider.CapExtract, provider.CapMap} {
		if !caps.Has(want) {
			t.Fatalf("Capabilities() missing %q: %v", want, caps)
		}
	}
	if caps.Has(provider.CapAnswer) || caps.Has(provider.CapNewsTopic) {
		t.Fatalf("Capabilities() = %v, want search/extract/map only", caps)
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

	t.Run("default web search and response mapping", func(t *testing.T) {
		t.Parallel()
		var (
			gotBody searchRequestBody
			gotAuth string
			gotCT   string
			gotAcc  string
			gotMeth string
			gotPath string
			done    = make(chan struct{})
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			defer close(done)
			gotMeth = r.Method
			gotPath = r.URL.Path
			gotAuth = r.Header.Get("Authorization")
			gotCT = r.Header.Get("Content-Type")
			gotAcc = r.Header.Get("Accept")
			decodeRequest(t, r, &gotBody)
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"data":{`+
				`"web":[`+
				`{"title":"W1","url":"https://w1.test","description":"desc1","markdown":"md1"},`+
				`{"title":"W2","url":"https://w2.test","description":"","markdown":"md2"},`+
				`{"title":"NoURL","url":"","description":"x"},`+
				`{"title":"BadURL","url":"javascript:alert(1)","description":"bad"}],`+
				`"news":[`+
				`{"title":"N1","url":"https://n1.test","description":"descN1","snippet":"","date":"2026-01-02","markdown":"mdN1"},`+
				`{"title":"N2","url":"https://n2.test","snippet":"snipN2","description":"descN2","date":"2026-01-03","markdown":"mdN2"}]}}`)
		}))
		defer srv.Close()

		p := firecrawl.New(firecrawl.Config{
			APIKeys: []string{"fc-key"},
			BaseURL: srv.URL + "/",
			Client:  srv.Client(),
		})
		out, err := p.Search(context.Background(), provider.SearchQuery{
			Query:      "golang news",
			MaxResults: 5,
			Country:    "US",
		})
		if err != nil {
			t.Fatalf("Search() error = %v", err)
		}
		<-done
		if gotMeth != http.MethodPost || gotPath != "/v2/search" {
			t.Fatalf("request = %s %s, want POST /v2/search", gotMeth, gotPath)
		}
		if gotAuth != "Bearer fc-key" {
			t.Fatalf("Authorization = %q, want Bearer fc-key", gotAuth)
		}
		if gotCT != "application/json" || gotAcc != "application/json" {
			t.Fatalf("headers Content-Type=%q Accept=%q", gotCT, gotAcc)
		}
		if gotBody.Query != "golang news" || gotBody.Limit != 5 ||
			!reflect.DeepEqual(gotBody.Sources, []string{"web"}) ||
			len(gotBody.Categories) != 0 || gotBody.TBS != "" || gotBody.Country != "US" ||
			gotBody.ScrapeOptions != nil {
			t.Fatalf("request body = %+v", gotBody)
		}
		want := []provider.SearchResult{
			{Title: "W1", URL: "https://w1.test", Snippet: "desc1", Provider: "firecrawl", Source: "web"},
			{Title: "W2", URL: "https://w2.test", Snippet: "md2", Provider: "firecrawl", Source: "web"},
			{Title: "N1", URL: "https://n1.test", Snippet: "descN1", Published: "2026-01-02", Provider: "firecrawl", Source: "news"},
			{Title: "N2", URL: "https://n2.test", Snippet: "snipN2", Published: "2026-01-03", Provider: "firecrawl", Source: "news"},
		}
		if !reflect.DeepEqual(out.Results, want) {
			t.Fatalf("Results = %+v, want %+v", out.Results, want)
		}
		wantCitations := []provider.Citation{
			{Title: "W1", URL: "https://w1.test"},
			{Title: "W2", URL: "https://w2.test"},
			{Title: "N1", URL: "https://n1.test"},
			{Title: "N2", URL: "https://n2.test"},
		}
		if !reflect.DeepEqual(out.Citations, wantCitations) {
			t.Fatalf("Citations = %+v, want %+v", out.Citations, wantCitations)
		}
	})

	t.Run("include content force fresh sources categories and tbs", func(t *testing.T) {
		t.Parallel()
		var (
			gotBody searchRequestBody
			done    = make(chan struct{})
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			defer close(done)
			decodeRequest(t, r, &gotBody)
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"data":{`+
				`"web":[{"title":"W","url":"https://w.test","description":"d","markdown":"# md"}],`+
				`"news":[{"title":"N","url":"https://n.test","snippet":"sn","date":"2026-03-04","markdown":"news md"}]}}`)
		}))
		defer srv.Close()

		p := firecrawl.New(firecrawl.Config{
			APIKeys: []string{"fc-key"},
			BaseURL: srv.URL,
			Client:  srv.Client(),
		})
		out, err := p.Search(context.Background(), provider.SearchQuery{
			Query:               "q",
			MaxResults:          3,
			IncludeContent:      true,
			ForceFresh:          true,
			FirecrawlSources:    []string{"news", "web"},
			FirecrawlCategories: []string{"developer"},
			TimeRange:           "week",
			ExcludeDomains:      []string{"bad.com"},
		})
		if err != nil {
			t.Fatalf("Search() error = %v", err)
		}
		<-done
		if gotBody.Query != "q" || gotBody.Limit != 3 ||
			!reflect.DeepEqual(gotBody.Sources, []string{"news", "web"}) ||
			!reflect.DeepEqual(gotBody.Categories, []string{"developer"}) ||
			!reflect.DeepEqual(gotBody.ExcludeDomains, []string{"bad.com"}) ||
			len(gotBody.IncludeDomains) != 0 || gotBody.TBS != "qdr:w" {
			t.Fatalf("request body = %+v", gotBody)
		}
		wantOpts := &scrapeOptionsBody{
			Formats:         []string{"markdown"},
			OnlyMainContent: true,
			MaxAge:          0,
			StoreInCache:    false,
			Proxy:           "auto",
		}
		if !reflect.DeepEqual(gotBody.ScrapeOptions, wantOpts) {
			t.Fatalf("scrapeOptions = %+v, want %+v", gotBody.ScrapeOptions, wantOpts)
		}
		if len(out.Results) != 2 {
			t.Fatalf("len(Results) = %d, want 2", len(out.Results))
		}
		if out.Results[0].Content != "# md" || out.Results[0].Snippet != "d" {
			t.Fatalf("web result = %+v", out.Results[0])
		}
		if out.Results[1].Content != "news md" || out.Results[1].Snippet != "sn" || out.Results[1].Published != "2026-03-04" {
			t.Fatalf("news result = %+v", out.Results[1])
		}
	})

	t.Run("cached scrape options when force fresh false", func(t *testing.T) {
		t.Parallel()
		var (
			gotBody searchRequestBody
			done    = make(chan struct{})
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			defer close(done)
			decodeRequest(t, r, &gotBody)
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"data":{"web":[],"news":[]}}`)
		}))
		defer srv.Close()

		p := firecrawl.New(firecrawl.Config{
			APIKeys: []string{"fc-key"},
			BaseURL: srv.URL,
			Client:  srv.Client(),
		})
		if _, err := p.Search(context.Background(), provider.SearchQuery{Query: "q", IncludeContent: true}); err != nil {
			t.Fatalf("Search() error = %v", err)
		}
		<-done
		if gotBody.Limit != 10 {
			t.Fatalf("Limit = %d, want default 10", gotBody.Limit)
		}
		wantOpts := &scrapeOptionsBody{
			Formats:         []string{"markdown"},
			OnlyMainContent: true,
			MaxAge:          172_800_000,
			StoreInCache:    true,
			Proxy:           "auto",
		}
		if !reflect.DeepEqual(gotBody.ScrapeOptions, wantOpts) {
			t.Fatalf("scrapeOptions = %+v, want %+v", gotBody.ScrapeOptions, wantOpts)
		}
	})
}

func TestSearchTimeFilterResolution(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		q        provider.SearchQuery
		wantTBS  string
		wantFrom string
		wantTo   string
	}{
		{name: "day", q: provider.SearchQuery{TimeRange: "day"}, wantTBS: "qdr:d"},
		{name: "week", q: provider.SearchQuery{TimeRange: "week"}, wantTBS: "qdr:w"},
		{name: "month", q: provider.SearchQuery{TimeRange: "month"}, wantTBS: "qdr:m"},
		{name: "year", q: provider.SearchQuery{TimeRange: "year"}, wantTBS: "qdr:y"},
		{name: "from date", q: provider.SearchQuery{FromDate: "2026-01-05"}, wantFrom: "2026-01-05"},
		{name: "to date", q: provider.SearchQuery{ToDate: "2026-12-31"}, wantTo: "2026-12-31"},
		{
			name:     "date range",
			q:        provider.SearchQuery{FromDate: "2026-01-05", ToDate: "2026-12-31"},
			wantFrom: "2026-01-05",
			wantTo:   "2026-12-31",
		},
		{name: "invalid date ignored", q: provider.SearchQuery{FromDate: "not-a-date"}},
		{name: "impossible date ignored", q: provider.SearchQuery{FromDate: "2026-02-31"}},
		{name: "trailing garbage ignored", q: provider.SearchQuery{FromDate: "2026-01-05garbage"}},
		{
			name:   "invalid from date keeps valid to date",
			q:      provider.SearchQuery{FromDate: "2026-02-31", ToDate: "2026-03-01"},
			wantTo: "2026-03-01",
		},
		{
			name:     "RFC3339 tail keeps date",
			q:        provider.SearchQuery{FromDate: "2026-01-05T12:30:00Z"},
			wantFrom: "2026-01-05",
		},
		{
			name:     "empty seconds timestamp keeps date",
			q:        provider.SearchQuery{FromDate: "2026-01-05T12:30Z"},
			wantFrom: "2026-01-05",
		},
		{
			name:     "inverted dates are swapped",
			q:        provider.SearchQuery{FromDate: "2026-12-31", ToDate: "2026-01-05"},
			wantFrom: "2026-01-05",
			wantTo:   "2026-12-31",
		},
		{
			name:    "time range wins over dates",
			q:       provider.SearchQuery{TimeRange: "week", FromDate: "2026-01-05"},
			wantTBS: "qdr:w",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var (
				gotBody searchRequestBody
				rawBody string
				done    = make(chan struct{})
			)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				defer close(done)
				data, _ := io.ReadAll(r.Body)
				rawBody = string(data)
				if err := json.Unmarshal(data, &gotBody); err != nil {
					t.Errorf("decode body: %v", err)
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"data":{"web":[],"news":[]}}`)
			}))
			defer srv.Close()

			p := firecrawl.New(firecrawl.Config{
				APIKeys: []string{"fc-key"},
				BaseURL: srv.URL,
				Client:  srv.Client(),
			})
			q := tc.q
			q.Query = "q"
			if _, err := p.Search(context.Background(), q); err != nil {
				t.Fatalf("Search() error = %v", err)
			}
			<-done
			if gotBody.TBS != tc.wantTBS {
				t.Fatalf("tbs = %q, want %q", gotBody.TBS, tc.wantTBS)
			}
			gotFrom, gotTo := "", ""
			if gotBody.Date != nil {
				gotFrom, gotTo = gotBody.Date.From, gotBody.Date.To
			}
			if gotFrom != tc.wantFrom || gotTo != tc.wantTo {
				t.Fatalf("date = {%q,%q}, want {%q,%q} (body=%s)",
					gotFrom, gotTo, tc.wantFrom, tc.wantTo, rawBody)
			}
			if tc.wantTBS == "" && strings.Contains(rawBody, `"tbs"`) {
				t.Fatalf("raw body = %s, must not combine tbs with custom dates", rawBody)
			}
			if tc.wantFrom == "" && tc.wantTo == "" && strings.Contains(rawBody, `"date"`) {
				t.Fatalf("raw body = %s, must omit empty date filter", rawBody)
			}
		})
	}
}

func TestSearchDomainFiltersSingleRequest(t *testing.T) {
	t.Parallel()

	t.Run("sends includeDomains and excludeDomains in one request without query rewriting", func(t *testing.T) {
		t.Parallel()
		var (
			mu       sync.Mutex
			requests int
			gotBody  searchRequestBody
			rawBody  []byte
			gotMeth  string
			gotPath  string
			done     = make(chan struct{})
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
			mu.Lock()
			requests++
			gotMeth = r.Method
			gotPath = r.URL.Path
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"data":{"web":[`+
				`{"title":"A1","url":"https://a1.test","description":"a1"},`+
				`{"title":"A2","url":"https://a2.test","description":"a2"}]}}`)
		}))
		defer srv.Close()

		p := firecrawl.New(firecrawl.Config{
			APIKeys: []string{"fc-key"},
			BaseURL: srv.URL,
			Client:  srv.Client(),
		})
		out, err := p.Search(context.Background(), provider.SearchQuery{
			Query:          "query",
			MaxResults:     3,
			IncludeDomains: []string{"a.com", "b.com"},
			ExcludeDomains: []string{"bad.com"},
		})
		if err != nil {
			t.Fatalf("Search() error = %v", err)
		}
		<-done
		mu.Lock()
		gotRequests := requests
		method, path := gotMeth, gotPath
		mu.Unlock()
		if gotRequests != 1 {
			t.Fatalf("requests = %d, want 1 (domain filters must not fan out)", gotRequests)
		}
		if method != http.MethodPost || path != "/v2/search" {
			t.Fatalf("request = %s %s, want POST /v2/search", method, path)
		}
		if gotBody.Query != "query" {
			t.Fatalf("query = %q, want unchanged query (no site: rewriting)", gotBody.Query)
		}
		if strings.Contains(string(rawBody), "site:") {
			t.Fatalf("raw body = %s, must not rewrite query with site:", rawBody)
		}
		if !reflect.DeepEqual(gotBody.IncludeDomains, []string{"a.com", "b.com"}) {
			t.Fatalf("includeDomains = %v, want [a.com b.com]", gotBody.IncludeDomains)
		}
		if !reflect.DeepEqual(gotBody.ExcludeDomains, []string{"bad.com"}) {
			t.Fatalf("excludeDomains = %v, want [bad.com]", gotBody.ExcludeDomains)
		}
		if gotBody.Limit != 3 || !reflect.DeepEqual(gotBody.Sources, []string{"web"}) {
			t.Fatalf("request body = %+v", gotBody)
		}
		want := []provider.SearchResult{
			{Title: "A1", URL: "https://a1.test", Snippet: "a1", Provider: "firecrawl", Source: "web"},
			{Title: "A2", URL: "https://a2.test", Snippet: "a2", Provider: "firecrawl", Source: "web"},
		}
		if !reflect.DeepEqual(out.Results, want) {
			t.Fatalf("Results = %+v, want %+v", out.Results, want)
		}
	})

	t.Run("normalizes hostnames drops invalid paths and resolves overlap", func(t *testing.T) {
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
			_, _ = io.WriteString(w, `{"data":{"web":[]}}`)
		}))
		defer srv.Close()

		p := firecrawl.New(firecrawl.Config{
			APIKeys: []string{"fc-key"},
			BaseURL: srv.URL,
			Client:  srv.Client(),
		})
		if _, err := p.Search(context.Background(), provider.SearchQuery{
			Query: "q",
			IncludeDomains: []string{
				" HTTPS://Example.COM ",
				"example.com",
				"www.Example.com/",
				"https://Path.Test/docs",
				"bad domain",
				"",
				"docs.example.com",
				"*.Wild.Test",
			},
			ExcludeDomains: []string{
				"Example.com",
				"https://SPAM.TEST:443",
				"spam.test",
				"https://bad.test/page",
				"www.example.com/path",
			},
		}); err != nil {
			t.Fatalf("Search() error = %v", err)
		}
		<-done
		// Exclude wins for exact duplicates, so example.com is dropped from
		// include. The leading "*." wildcard is stripped from plain hostnames.
		wantInclude := []string{"www.example.com", "docs.example.com", "wild.test"}
		wantExclude := []string{"example.com", "spam.test"}
		if !reflect.DeepEqual(gotBody.IncludeDomains, wantInclude) ||
			!reflect.DeepEqual(gotBody.ExcludeDomains, wantExclude) {
			t.Fatalf("domains include=%v exclude=%v, want %v/%v",
				gotBody.IncludeDomains, gotBody.ExcludeDomains, wantInclude, wantExclude)
		}
		if strings.Contains(string(rawBody), "path.test") || strings.Contains(string(rawBody), "bad domain") ||
			strings.Contains(string(rawBody), "bad.test") {
			t.Fatalf("raw body = %s, must not include invalid or path-bearing domains", rawBody)
		}
	})

	t.Run("upstream error propagates without domain retries", func(t *testing.T) {
		t.Parallel()
		var (
			mu       sync.Mutex
			requests int
			gotAuth  string
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			requests++
			gotAuth = r.Header.Get("Authorization")
			mu.Unlock()
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, "upstream down")
		}))
		defer srv.Close()

		p := firecrawl.New(firecrawl.Config{
			APIKeys: []string{"fc-key"},
			BaseURL: srv.URL,
			Client:  srv.Client(),
		})
		_, err := p.Search(context.Background(), provider.SearchQuery{
			Query:          "query",
			IncludeDomains: []string{"a.com", "b.com"},
		})
		var httpErr *provider.HTTPError
		if !errors.As(err, &httpErr) {
			t.Fatalf("error = %v, want *provider.HTTPError", err)
		}
		if httpErr.Provider != "firecrawl" || httpErr.Status != http.StatusInternalServerError || !httpErr.Retryable {
			t.Fatalf("HTTPError = %+v, want retryable firecrawl 500", *httpErr)
		}
		mu.Lock()
		gotRequests, auth := requests, gotAuth
		mu.Unlock()
		if gotRequests != 1 {
			t.Fatalf("requests = %d, want 1", gotRequests)
		}
		if auth != "Bearer fc-key" {
			t.Fatalf("Authorization = %q, want Bearer fc-key", auth)
		}
	})
}

func TestSearchDeveloperCategoryRequest(t *testing.T) {
	t.Parallel()
	var (
		gotMeth   string
		gotPath   string
		gotAuth   string
		gotAccept string
		gotBody   searchRequestBody
		rawBody   []byte
		done      = make(chan struct{})
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(done)
		gotMeth = r.Method
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		gotAccept = r.Header.Get("Accept")
		data, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read body: %v", err)
		} else if err := json.Unmarshal(data, &gotBody); err != nil {
			t.Errorf("decode body: %v", err)
		}
		rawBody = append([]byte(nil), data...)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"data":{"web":[`+
			`{"title":"T1","url":"https://gh.test/1","description":"s1"},`+
			`{"title":"T2","url":"https://gh.test/2","description":"s2"}]}}`)
	}))
	defer srv.Close()

	p := firecrawl.New(firecrawl.Config{
		APIKeys: []string{"fc-key"},
		BaseURL: srv.URL,
		Client:  srv.Client(),
	})
	out, err := p.Search(context.Background(), provider.SearchQuery{
		Query:               "repo",
		MaxResults:          2,
		FirecrawlCategories: []string{"developer"},
		ExcludeDomains:      []string{"no.com"},
	})
	if err != nil {
		t.Fatalf("Search() error = %v", err)
	}
	<-done
	if gotMeth != http.MethodPost || gotPath != "/v2/search" {
		t.Fatalf("request = %s %s, want POST /v2/search", gotMeth, gotPath)
	}
	if gotAuth != "Bearer fc-key" || gotAccept != "application/json" {
		t.Fatalf("headers Authorization=%q Accept=%q", gotAuth, gotAccept)
	}
	if gotBody.Query != "repo" || gotBody.Limit != 2 ||
		!reflect.DeepEqual(gotBody.Sources, []string{"web"}) ||
		!reflect.DeepEqual(gotBody.Categories, []string{"developer"}) ||
		!reflect.DeepEqual(gotBody.ExcludeDomains, []string{"no.com"}) {
		t.Fatalf("request body = %+v", gotBody)
	}
	if strings.Contains(string(rawBody), "site:") {
		t.Fatalf("raw body = %s, must not rewrite query with site:", rawBody)
	}
	if !strings.Contains(string(rawBody), `"categories":["developer"]`) {
		t.Fatalf("raw body = %s, want categories [developer]", rawBody)
	}
	want := []provider.SearchResult{
		{Title: "T1", URL: "https://gh.test/1", Snippet: "s1", Provider: "firecrawl", Source: "web"},
		{Title: "T2", URL: "https://gh.test/2", Snippet: "s2", Provider: "firecrawl", Source: "web"},
	}
	if !reflect.DeepEqual(out.Results, want) {
		t.Fatalf("Results = %+v, want %+v", out.Results, want)
	}
	wantCitations := []provider.Citation{
		{Title: "T1", URL: "https://gh.test/1"},
		{Title: "T2", URL: "https://gh.test/2"},
	}
	if !reflect.DeepEqual(out.Citations, wantCitations) {
		t.Fatalf("Citations = %+v, want %+v", out.Citations, wantCitations)
	}
}

func TestSearchCategoryForwarding(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name         string
		categories   []string
		wantCategory []string
	}{
		{name: "docs leaves categories unfiltered", categories: nil, wantCategory: nil},
		{name: "resource leaves categories unfiltered", categories: nil, wantCategory: nil},
		{name: "tutorial leaves categories unfiltered", categories: nil, wantCategory: nil},
		{name: "empty categories omitted", categories: []string{}, wantCategory: nil},
		{name: "pdf sends pdf category", categories: []string{"pdf"}, wantCategory: []string{"pdf"}},
		{name: "github sends developer category", categories: []string{"developer"}, wantCategory: []string{"developer"}},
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
				_, _ = io.WriteString(w, `{"data":{"web":[]}}`)
			}))
			defer srv.Close()

			p := firecrawl.New(firecrawl.Config{
				APIKeys: []string{"fc-key"},
				BaseURL: srv.URL,
				Client:  srv.Client(),
			})
			if _, err := p.Search(context.Background(), provider.SearchQuery{
				Query:               "q",
				FirecrawlCategories: tc.categories,
			}); err != nil {
				t.Fatalf("Search() error = %v", err)
			}
			<-done
			if !reflect.DeepEqual(gotBody.Categories, tc.wantCategory) {
				t.Fatalf("categories = %v, want %v", gotBody.Categories, tc.wantCategory)
			}
			if tc.wantCategory == nil {
				if strings.Contains(string(rawBody), `"categories"`) {
					t.Fatalf("raw body = %s, must omit categories", rawBody)
				}
				return
			}
			if !strings.Contains(string(rawBody), `"categories":["`+tc.wantCategory[0]+`"]`) {
				t.Fatalf("raw body = %s, want categories %v", rawBody, tc.wantCategory)
			}
		})
	}
}

func TestExtractRequestAndMapping(t *testing.T) {
	t.Parallel()
	const targetURL = "https://example.com/page"

	t.Run("default scrape request and metadata mapping", func(t *testing.T) {
		t.Parallel()
		var (
			gotBody scrapeRequestBody
			gotAuth string
			gotCT   string
			gotAcc  string
			gotMeth string
			gotPath string
			done    = make(chan struct{})
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			defer close(done)
			gotMeth = r.Method
			gotPath = r.URL.Path
			gotAuth = r.Header.Get("Authorization")
			gotCT = r.Header.Get("Content-Type")
			gotAcc = r.Header.Get("Accept")
			decodeRequest(t, r, &gotBody)
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"data":{"markdown":"# Title\ncontent","metadata":{`+
				`"title":"Page Title","description":"Desc","language":"en",`+
				`"sourceURL":"https://source.test/page","url":"https://url.test/page"}}}`)
		}))
		defer srv.Close()

		p := firecrawl.New(firecrawl.Config{
			APIKeys: []string{"fc-key"},
			BaseURL: srv.URL,
			Client:  srv.Client(),
		})
		res, err := p.Extract(context.Background(), provider.ExtractQuery{
			URL:             targetURL,
			OnlyMainContent: true,
		})
		if err != nil {
			t.Fatalf("Extract() error = %v", err)
		}
		<-done
		if gotMeth != http.MethodPost || gotPath != "/v2/scrape" {
			t.Fatalf("request = %s %s, want POST /v2/scrape", gotMeth, gotPath)
		}
		if gotAuth != "Bearer fc-key" || gotCT != "application/json" || gotAcc != "application/json" {
			t.Fatalf("headers Authorization=%q Content-Type=%q Accept=%q", gotAuth, gotCT, gotAcc)
		}
		wantBody := scrapeRequestBody{
			URL:             targetURL,
			Formats:         []string{"markdown"},
			OnlyMainContent: true,
			MaxAge:          172_800_000,
			StoreInCache:    true,
			Proxy:           "auto",
		}
		if !reflect.DeepEqual(gotBody, wantBody) {
			t.Fatalf("request body = %+v, want %+v", gotBody, wantBody)
		}
		want := provider.ExtractResult{
			URL:         "https://url.test/page",
			Title:       "Page Title",
			Description: "Desc",
			Language:    "en",
			Content:     "# Title\ncontent",
			Provider:    "firecrawl",
		}
		if !reflect.DeepEqual(res, want) {
			t.Fatalf("Extract() = %+v, want %+v", res, want)
		}
	})

	t.Run("metadata string array and mixed fields", func(t *testing.T) {
		t.Parallel()
		tests := []struct {
			name      string
			metadata  string
			wantTitle string
			wantDesc  string
			wantLang  string
		}{
			{
				name:      "string fields",
				metadata:  `{"title":"Page Title","description":"Desc","language":"en"}`,
				wantTitle: "Page Title",
				wantDesc:  "Desc",
				wantLang:  "en",
			},
			{
				name:      "array fields join non-empty values",
				metadata:  `{"title":["Page","Docs"],"description":["First",""," Second "],"language":["en","fr"]}`,
				wantTitle: "Page, Docs",
				wantDesc:  "First, Second",
				wantLang:  "en, fr",
			},
			{
				name:      "mixed string and array fields",
				metadata:  `{"title":"Page Title","description":["Desc One","Desc Two"],"language":"en"}`,
				wantTitle: "Page Title",
				wantDesc:  "Desc One, Desc Two",
				wantLang:  "en",
			},
			{
				name:      "empty array fields become empty",
				metadata:  `{"title":[],"description":[""," "],"language":""}`,
				wantTitle: "",
				wantDesc:  "",
				wantLang:  "",
			},
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				response := `{"data":{"markdown":"body","metadata":` + tc.metadata + `}}`
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, response)
				}))
				defer srv.Close()
				p := firecrawl.New(firecrawl.Config{
					APIKeys: []string{"fc-key"},
					BaseURL: srv.URL,
					Client:  srv.Client(),
				})
				res, err := p.Extract(context.Background(), provider.ExtractQuery{URL: targetURL})
				if err != nil {
					t.Fatalf("Extract() error = %v", err)
				}
				if res.Title != tc.wantTitle || res.Description != tc.wantDesc || res.Language != tc.wantLang {
					t.Fatalf("Extract() title=%q description=%q language=%q, want %q/%q/%q",
						res.Title, res.Description, res.Language, tc.wantTitle, tc.wantDesc, tc.wantLang)
				}
			})
		}
	})

	t.Run("force fresh custom formats and no main content", func(t *testing.T) {
		t.Parallel()
		var (
			gotBody  scrapeRequestBody
			response = `{"data":{"markdown":"abc","metadata":{"url":"https://url.test/page"}}}`
			done     = make(chan struct{})
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			defer close(done)
			decodeRequest(t, r, &gotBody)
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, response)
		}))
		defer srv.Close()

		p := firecrawl.New(firecrawl.Config{
			APIKeys: []string{"fc-key"},
			BaseURL: srv.URL,
			Client:  srv.Client(),
		})
		res, err := p.Extract(context.Background(), provider.ExtractQuery{
			URL:             targetURL,
			Formats:         []string{"html", "markdown"},
			OnlyMainContent: false,
			ForceFresh:      true,
		})
		if err != nil {
			t.Fatalf("Extract() error = %v", err)
		}
		<-done
		wantBody := scrapeRequestBody{
			URL:              targetURL,
			Formats:          []string{"html", "markdown"},
			OnlyMainContent:  false,
			OnlyCleanContent: false,
			MaxAge:           0,
			StoreInCache:     false,
			Proxy:            "auto",
		}
		if !reflect.DeepEqual(gotBody, wantBody) {
			t.Fatalf("request body = %+v, want %+v", gotBody, wantBody)
		}
		if res.URL != "https://url.test/page" {
			t.Fatalf("URL = %q, want metadata url fallback", res.URL)
		}
	})

	t.Run("metadata URL fallback chain", func(t *testing.T) {
		t.Parallel()
		tests := []struct {
			name     string
			metadata string
			wantURL  string
		}{
			{name: "url preferred", metadata: `{"sourceURL":"https://source.test/page","url":"https://url.test/page"}`, wantURL: "https://url.test/page"},
			{name: "sourceURL fallback", metadata: `{"sourceURL":"https://source.test/page"}`, wantURL: "https://source.test/page"},
			{name: "query URL fallback", metadata: `{}`, wantURL: targetURL},
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				response := `{"data":{"markdown":"x","metadata":` + tc.metadata + `}}`
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, response)
				}))
				defer srv.Close()
				p := firecrawl.New(firecrawl.Config{
					APIKeys: []string{"fc-key"},
					BaseURL: srv.URL,
					Client:  srv.Client(),
				})
				res, err := p.Extract(context.Background(), provider.ExtractQuery{URL: targetURL})
				if err != nil {
					t.Fatalf("Extract() error = %v", err)
				}
				if res.URL != tc.wantURL {
					t.Fatalf("URL = %q, want %q", res.URL, tc.wantURL)
				}
			})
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
			{name: "zero does not truncate", maxChars: 0, content: strings.Repeat("x", 20), wantContent: strings.Repeat("x", 20), wantTruncated: false},
			{name: "exact boundary not truncated", maxChars: 6, content: "abcdef", wantContent: "abcdef", wantTruncated: false},
			{name: "truncates", maxChars: 5, content: "abcdef", wantContent: "abcde", wantTruncated: true},
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				response := `{"data":{"markdown":"` + tc.content + `"}}`
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, response)
				}))
				defer srv.Close()
				p := firecrawl.New(firecrawl.Config{
					APIKeys: []string{"fc-key"},
					BaseURL: srv.URL,
					Client:  srv.Client(),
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
}

func TestExtractMarkdownJSONFallback(t *testing.T) {
	t.Parallel()
	const targetURL = "https://example.com/page"

	t.Run("markdown wins over json", func(t *testing.T) {
		t.Parallel()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"data":{"markdown":"md content","json":{"a":1}}}`)
		}))
		defer srv.Close()
		p := firecrawl.New(firecrawl.Config{APIKeys: []string{"fc-key"}, BaseURL: srv.URL, Client: srv.Client()})
		res, err := p.Extract(context.Background(), provider.ExtractQuery{URL: targetURL})
		if err != nil {
			t.Fatalf("Extract() error = %v", err)
		}
		if res.Content != "md content" {
			t.Fatalf("Content = %q, want md content", res.Content)
		}
		if string(res.JSON) != `{"a":1}` {
			t.Fatalf("JSON = %s, want {\"a\":1}", res.JSON)
		}
	})

	tests := []struct {
		name        string
		jsonField   string
		wantContent string
		wantJSON    string
		wantErr     bool
	}{
		{name: "object", jsonField: `{"json":{"a":1,"b":"x"}}`, wantContent: `{"a":1,"b":"x"}`, wantJSON: `{"a":1,"b":"x"}`},
		{name: "array", jsonField: `{"json":[1,2]}`, wantContent: `[1,2]`, wantJSON: `[1,2]`},
		{name: "true", jsonField: `{"json":true}`, wantContent: "true", wantJSON: "true"},
		{name: "non-empty string", jsonField: `{"json":"hi"}`, wantContent: `"hi"`, wantJSON: `"hi"`},
		{name: "non-zero number", jsonField: `{"json":5}`, wantContent: "5", wantJSON: "5"},
		{name: "false is falsy", jsonField: `{"json":false}`, wantErr: true},
		{name: "zero is falsy", jsonField: `{"json":0}`, wantErr: true},
		{name: "empty string is falsy", jsonField: `{"json":""}`, wantErr: true},
		{name: "null is falsy", jsonField: `{"json":null}`, wantErr: true},
		{name: "missing json is empty", jsonField: ``, wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			response := `{"data":{"markdown":""}}`
			if tc.jsonField != "" {
				// jsonField is a fragment like `{"json":...}`; splice its body
				// into the data object.
				response = `{"data":{"markdown":"",` + strings.TrimSuffix(strings.TrimPrefix(tc.jsonField, "{"), "}") + `}}`
			}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, response)
			}))
			defer srv.Close()
			p := firecrawl.New(firecrawl.Config{APIKeys: []string{"fc-key"}, BaseURL: srv.URL, Client: srv.Client()})
			res, err := p.Extract(context.Background(), provider.ExtractQuery{URL: targetURL})
			if tc.wantErr {
				var httpErr *provider.HTTPError
				if !errors.As(err, &httpErr) || httpErr.Provider != "firecrawl" ||
					httpErr.Status != 0 || httpErr.Body != "empty content" {
					t.Fatalf("error = %v, want firecrawl empty content HTTPError", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("Extract() error = %v", err)
			}
			if res.Content != tc.wantContent {
				t.Fatalf("Content = %q, want %q", res.Content, tc.wantContent)
			}
			if string(res.JSON) != tc.wantJSON {
				t.Fatalf("JSON = %s, want %s", res.JSON, tc.wantJSON)
			}
			if res.Provider != "firecrawl" {
				t.Fatalf("Provider = %q, want firecrawl", res.Provider)
			}
		})
	}
}

func TestExtractWarningPlumbing(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		response string
		want     []string
	}{
		{
			name:     "data warning plumbed",
			response: `{"success":true,"data":{"markdown":"body","warning":"Some formats timed out","metadata":{}}}`,
			want:     []string{"Some formats timed out"},
		},
		{
			name:     "top level warning fallback",
			response: `{"success":true,"warning":"Upstream notice","data":{"markdown":"body","metadata":{}}}`,
			want:     []string{"Upstream notice"},
		},
		{
			name:     "blank data warning falls back to top level warning",
			response: `{"success":true,"warning":"Upstream notice","data":{"markdown":"body","warning":"   ","metadata":{}}}`,
			want:     []string{"Upstream notice"},
		},
		{
			name:     "blank warning omitted",
			response: `{"success":true,"data":{"markdown":"body","warning":"   ","metadata":{}}}`,
		},
		{
			name:     "data warning redacts active key",
			response: `{"success":true,"data":{"markdown":"body","warning":"retry with fc-key","metadata":{}}}`,
			want:     []string{"retry with [redacted]"},
		},
		{
			name:     "top level warning redacts active key",
			response: `{"success":true,"warning":"retry with fc-key","data":{"markdown":"body","metadata":{}}}`,
			want:     []string{"retry with [redacted]"},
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
			p := firecrawl.New(firecrawl.Config{
				APIKeys: []string{"fc-key"},
				BaseURL: srv.URL,
				Client:  srv.Client(),
			})
			res, err := p.Extract(context.Background(), provider.ExtractQuery{URL: "https://example.com/page"})
			if err != nil {
				t.Fatalf("Extract() error = %v", err)
			}
			if !reflect.DeepEqual(res.Warnings, tc.want) {
				t.Fatalf("Warnings = %v, want %v", res.Warnings, tc.want)
			}
		})
	}
}

func TestPost200ErrorsRedactActiveKey(t *testing.T) {
	t.Parallel()
	const secret = "fc-secret-123"
	tests := []struct {
		name      string
		response  string
		call      func(*firecrawl.Provider) error
		wantPlain string
	}{
		{
			name:     "search envelope error",
			response: `{"success":false,"error":"rejected key ` + secret + `"}`,
			call: func(p *firecrawl.Provider) error {
				_, err := p.Search(context.Background(), provider.SearchQuery{Query: "q"})
				return err
			},
			wantPlain: "rejected key [redacted]",
		},
		{
			name:     "extract envelope error",
			response: `{"success":false,"error":"rejected key ` + secret + `"}`,
			call: func(p *firecrawl.Provider) error {
				_, err := p.Extract(context.Background(), provider.ExtractQuery{URL: "https://example.com/page"})
				return err
			},
			wantPlain: "rejected key [redacted]",
		},
		{
			name:     "extract metadata error",
			response: `{"success":true,"data":{"markdown":"","metadata":{"statusCode":500,"error":"target rejected key ` + secret + `"}}}`,
			call: func(p *firecrawl.Provider) error {
				_, err := p.Extract(context.Background(), provider.ExtractQuery{URL: "https://example.com/page"})
				return err
			},
			wantPlain: "target returned HTTP 500: target rejected key [redacted]",
		},
		{
			name:     "map envelope error",
			response: `{"success":false,"error":"rejected key ` + secret + `"}`,
			call: func(p *firecrawl.Provider) error {
				_, err := p.Map(context.Background(), provider.MapQuery{URL: "https://example.com/page"})
				return err
			},
			wantPlain: "rejected key [redacted]",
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
			p := firecrawl.New(firecrawl.Config{APIKeys: []string{secret}, BaseURL: srv.URL, Client: srv.Client()})
			err := tc.call(p)
			if err == nil {
				t.Fatal("call error = nil, want error")
			}
			if strings.Contains(err.Error(), secret) {
				t.Fatalf("error leaked API key: %v", err)
			}
			var httpErr *provider.HTTPError
			if !errors.As(err, &httpErr) {
				t.Fatalf("error = %v, want *provider.HTTPError", err)
			}
			if httpErr.Body != tc.wantPlain {
				t.Fatalf("HTTPError.Body = %q, want %q", httpErr.Body, tc.wantPlain)
			}
		})
	}
}

func TestExtractEmptyContentError(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		response string
	}{
		{name: "whitespace markdown no json", response: `{"data":{"markdown":"  \n\t "}}`},
		{name: "no markdown no json", response: `{"data":{}}`},
		{name: "falsy json boolean", response: `{"data":{"markdown":"","json":false}}`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, tc.response)
			}))
			defer srv.Close()
			p := firecrawl.New(firecrawl.Config{APIKeys: []string{"fc-key"}, BaseURL: srv.URL, Client: srv.Client()})
			_, err := p.Extract(context.Background(), provider.ExtractQuery{URL: "https://example.com/page"})
			var httpErr *provider.HTTPError
			if !errors.As(err, &httpErr) || httpErr.Provider != "firecrawl" ||
				httpErr.Status != 0 || httpErr.Body != "empty content" {
				t.Fatalf("error = %v, want firecrawl empty content HTTPError", err)
			}
		})
	}
}

func TestSearch429RetryAfterAndTerminal(t *testing.T) {
	t.Parallel()

	t.Run("Retry-After 429 cools key and retries after cooldown", func(t *testing.T) {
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
				w.Header().Set("Retry-After", "1")
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = io.WriteString(w, "slow down")
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"data":{"web":[{"title":"OK","url":"https://ok.test","description":"ok"}]}}`)
		}))
		defer srv.Close()

		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		p := firecrawl.New(firecrawl.Config{
			APIKeys: []string{"fc-key"},
			BaseURL: srv.URL,
			Client:  srv.Client(),
		})
		if _, err := p.Search(ctx, provider.SearchQuery{Query: "q"}); err != nil {
			t.Fatalf("Search() error = %v, want success after cooldown retry", err)
		}
		mu.Lock()
		gotRequests := requests
		mu.Unlock()
		if gotRequests != 2 {
			t.Fatalf("server requests = %d, want 2 (429 then retry after cooldown)", gotRequests)
		}
		if got := p.AvailableKeys(); got != 1 {
			t.Fatalf("AvailableKeys() = %d, want 1 after successful retry", got)
		}
	})

	tests := []struct {
		name string
		body string
	}{
		{name: "INDEX_DAILY_LIMIT", body: `{"error":"INDEX_DAILY_LIMIT"}`},
		{name: "daily research index limit", body: `{"error":"Daily research index limit reached"}`},
	}
	for _, tc := range tests {
		t.Run(tc.name+" is terminal without key penalty", func(t *testing.T) {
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
				_, _ = io.WriteString(w, tc.body)
			}))
			defer srv.Close()

			pool := keypool.New([]string{"fc-first", "fc-second"})
			p := firecrawl.New(firecrawl.Config{
				Keys:    pool,
				BaseURL: srv.URL,
				Client:  srv.Client(),
			})
			_, err := p.Search(context.Background(), provider.SearchQuery{Query: "q"})
			var httpErr *provider.HTTPError
			if !errors.As(err, &httpErr) {
				t.Fatalf("error = %v, want *provider.HTTPError", err)
			}
			if httpErr.Provider != "firecrawl" || httpErr.Status != http.StatusTooManyRequests ||
				httpErr.Retryable || httpErr.RetryAfter != 0 {
				t.Fatalf("HTTPError = %+v, want non-retryable firecrawl 429", *httpErr)
			}
			mu.Lock()
			gotRequests := requests
			mu.Unlock()
			if gotRequests != 1 {
				t.Fatalf("requests = %d, want 1 for terminal 429", gotRequests)
			}
			for i := range 2 {
				if got := pool.Failures(i); got != 0 {
					t.Fatalf("Failures(%d) = %d, want 0 for terminal 429", i, got)
				}
			}
			if got := p.AvailableKeys(); got != 2 {
				t.Fatalf("AvailableKeys() = %d, want 2 for terminal 429", got)
			}
		})
	}
}

func TestSearchMultiKeyFailoverOn401And500(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name          string
		status        int
		body          string
		wantAvailable int
	}{
		{name: "401 unauthorized rotates keys", status: http.StatusUnauthorized, body: "unauthorized", wantAvailable: 1},
		{name: "500 server error rotates keys without key penalty", status: http.StatusInternalServerError, body: "upstream down", wantAvailable: 2},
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
				n := len(auths)
				mu.Unlock()
				if n == 1 {
					w.WriteHeader(tc.status)
					_, _ = io.WriteString(w, tc.body)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"data":{"web":[{"title":"T","url":"https://t.test","description":"ok"}]}}`)
			}))
			defer srv.Close()

			p := firecrawl.New(firecrawl.Config{
				APIKeys: []string{"fc-first", "fc-second"},
				BaseURL: srv.URL,
				Client:  srv.Client(),
			})
			out, err := p.Search(context.Background(), provider.SearchQuery{Query: "q"})
			if err != nil {
				t.Fatalf("Search() error = %v", err)
			}
			if len(out.Results) != 1 || out.Results[0].URL != "https://t.test" {
				t.Fatalf("Results = %+v, want one result", out.Results)
			}
			mu.Lock()
			gotAuths := append([]string(nil), auths...)
			mu.Unlock()
			want := []string{"Bearer fc-first", "Bearer fc-second"}
			if !reflect.DeepEqual(gotAuths, want) {
				t.Fatalf("Authorization sequence = %v, want %v", gotAuths, want)
			}
			if got := p.AvailableKeys(); got != tc.wantAvailable {
				t.Fatalf("AvailableKeys() = %d, want %d after status %d rotation", got, tc.wantAvailable, tc.status)
			}
		})
	}
}

func Test402CoolsKeyAndRotates(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		call func(*firecrawl.Provider) error
	}{
		{
			name: "search",
			call: func(p *firecrawl.Provider) error {
				_, err := p.Search(context.Background(), provider.SearchQuery{Query: "q"})
				return err
			},
		},
		{
			name: "extract",
			call: func(p *firecrawl.Provider) error {
				_, err := p.Extract(context.Background(), provider.ExtractQuery{URL: "https://example.com/page"})
				return err
			},
		},
		{
			name: "map",
			call: func(p *firecrawl.Provider) error {
				_, err := p.Map(context.Background(), provider.MapQuery{URL: "https://example.com/page"})
				return err
			},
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
				w.WriteHeader(http.StatusPaymentRequired)
				_, _ = io.WriteString(w, "no credits")
			}))
			defer srv.Close()

			pool := keypool.New([]string{"fc-first", "fc-second"})
			p := firecrawl.New(firecrawl.Config{
				Keys:    pool,
				BaseURL: srv.URL,
				Client:  srv.Client(),
			})
			err := tc.call(p)
			var httpErr *provider.HTTPError
			if !errors.As(err, &httpErr) {
				t.Fatalf("error = %v, want *provider.HTTPError", err)
			}
			if httpErr.Provider != "firecrawl" || httpErr.Status != http.StatusPaymentRequired ||
				httpErr.Body != "no credits" || !httpErr.Retryable || httpErr.RetryAfter != 60*time.Second {
				t.Fatalf("HTTPError = %+v, want retryable firecrawl 402 with 60s cooldown", *httpErr)
			}
			if !errors.Is(err, provider.ErrQuotaExhausted) {
				t.Fatalf("errors.Is(err, ErrQuotaExhausted) = false for %v", err)
			}
			if info := provider.ClassifyError(err); info.Code != provider.ErrorCodeQuotaExceeded {
				t.Fatalf("classified error = %+v, want quota_exceeded", info)
			}
			mu.Lock()
			gotAuths := append([]string(nil), auths...)
			mu.Unlock()
			if want := []string{"Bearer fc-first", "Bearer fc-second"}; !reflect.DeepEqual(gotAuths, want) {
				t.Fatalf("Authorization sequence = %v, want %v (both keys tried and cooled)", gotAuths, want)
			}
			if got := pool.Failures(0); got != 0 {
				t.Fatalf("Failures(0) = %d, want 0 (quota exhaustion is not a strike)", got)
			}
			if got := pool.Failures(1); got != 0 {
				t.Fatalf("Failures(1) = %d, want 0 (quota exhaustion is not a strike)", got)
			}
			if got := p.AvailableKeys(); got != 0 {
				t.Fatalf("AvailableKeys() = %d, want 0 (both keys cooling)", got)
			}

			err = tc.call(p)
			if !errors.As(err, &httpErr) {
				t.Fatalf("follow-up error = %v, want *provider.HTTPError", err)
			}
			if httpErr.Status != http.StatusTooManyRequests || !httpErr.Retryable ||
				!strings.Contains(httpErr.Body, "all API keys are cooling down") ||
				strings.Contains(httpErr.Body, "team cooldown") {
				t.Fatalf("follow-up HTTPError = %+v, want 429 all keys cooling without team cooldown", *httpErr)
			}
			mu.Lock()
			gotAuths = append([]string(nil), auths...)
			mu.Unlock()
			if len(gotAuths) != 2 {
				t.Fatalf("follow-up Authorization sequence = %v, want no additional upstream request", gotAuths)
			}
		})
	}
}

func TestSearch402RotatesToHealthyKey(t *testing.T) {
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
			_, _ = io.WriteString(w, "no credits")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"success":true,"data":{"web":[{"title":"T","url":"https://t.test","description":"d"}]}}`)
	}))
	defer srv.Close()

	pool := keypool.New([]string{"fc-first", "fc-second"})
	p := firecrawl.New(firecrawl.Config{Keys: pool, BaseURL: srv.URL, Client: srv.Client()})
	out, err := p.Search(context.Background(), provider.SearchQuery{Query: "q"})
	if err != nil {
		t.Fatalf("Search() error = %v, want rotation past 402", err)
	}
	if len(out.Results) != 1 || out.Results[0].URL != "https://t.test" {
		t.Fatalf("Results = %+v, want one result", out.Results)
	}
	mu.Lock()
	gotAuths := append([]string(nil), auths...)
	mu.Unlock()
	if want := []string{"Bearer fc-first", "Bearer fc-second"}; !reflect.DeepEqual(gotAuths, want) {
		t.Fatalf("Authorization sequence = %v, want %v", gotAuths, want)
	}
	if got := p.AvailableKeys(); got != 1 {
		t.Fatalf("AvailableKeys() = %d, want 1 (first key cooling, second ready)", got)
	}
}

func TestExtractFormatNormalization(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		formats []string
		want    []string
	}{
		{name: "nil defaults to markdown", formats: nil, want: []string{"markdown"}},
		{name: "empty defaults to markdown", formats: []string{}, want: []string{"markdown"}},
		{name: "text maps to markdown", formats: []string{"text"}, want: []string{"markdown"}},
		{name: "md alias maps to markdown", formats: []string{" MD "}, want: []string{"markdown"}},
		{name: "markdown only", formats: []string{"markdown"}, want: []string{"markdown"}},
		{name: "html appends markdown", formats: []string{"html"}, want: []string{"html", "markdown"}},
		{name: "trims lowercases and appends markdown", formats: []string{" HTML "}, want: []string{"html", "markdown"}},
		{name: "dedupes collapsed formats and keeps markdown once", formats: []string{"markdown", "md", "text", "html", "HTML"}, want: []string{"markdown", "html"}},
		{name: "unknown dropped and markdown defaults", formats: []string{"pdf"}, want: []string{"markdown"}},
		{name: "documented case-sensitive formats preserved", formats: []string{"rawHtml"}, want: []string{"rawHtml", "markdown"}},
		{
			name:    "mixed documented formats keep case order and drop unsupported",
			formats: []string{"rawHtml", "HTML", "MD", "text", "phoneNumbers", "changeTracking", "rawBase64", "pdf", "markdown", "rawhtml"},
			want:    []string{"rawHtml", "html", "markdown", "phoneNumbers", "changeTracking", "rawBase64"},
		},
		{name: "lowercase rawhtml is not accepted as canonical rawHtml", formats: []string{"rawhtml", "pdf"}, want: []string{"markdown"}},
		{name: "blank entries ignored", formats: []string{"", "  ", "text"}, want: []string{"markdown"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var (
				gotBody scrapeRequestBody
				done    = make(chan struct{})
			)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				defer close(done)
				decodeRequest(t, r, &gotBody)
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"data":{"markdown":"ok"}}`)
			}))
			defer srv.Close()

			p := firecrawl.New(firecrawl.Config{
				APIKeys: []string{"fc-key"},
				BaseURL: srv.URL,
				Client:  srv.Client(),
			})
			if _, err := p.Extract(context.Background(), provider.ExtractQuery{
				URL:     "https://example.com/page",
				Formats: tc.formats,
			}); err != nil {
				t.Fatalf("Extract() error = %v", err)
			}
			<-done
			if !reflect.DeepEqual(gotBody.Formats, tc.want) {
				t.Fatalf("formats = %v, want %v", gotBody.Formats, tc.want)
			}
		})
	}
}

func TestSearch200FailureResponses(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name        string
		response    string
		wantErr     bool
		wantBody    string
		wantResults int
	}{
		{
			name:     "success false without error",
			response: `{"success":false}`,
			wantErr:  true,
			wantBody: "request unsuccessful",
		},
		{
			name:     "success false with error",
			response: `{"success":false,"error":"bad input"}`,
			wantErr:  true,
			wantBody: "bad input",
		},
		{
			name:     "error with success true",
			response: `{"success":true,"error":"partial error"}`,
			wantErr:  true,
			wantBody: "partial error",
		},
		{
			name:        "success true returns results",
			response:    `{"success":true,"data":{"web":[{"title":"T","url":"https://t.test","description":"d"}]}}`,
			wantResults: 1,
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
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, tc.response)
			}))
			defer srv.Close()

			p := firecrawl.New(firecrawl.Config{
				APIKeys: []string{"fc-first", "fc-second"},
				BaseURL: srv.URL,
				Client:  srv.Client(),
			})
			out, err := p.Search(context.Background(), provider.SearchQuery{Query: "q"})
			if tc.wantErr {
				var httpErr *provider.HTTPError
				if !errors.As(err, &httpErr) {
					t.Fatalf("error = %v, want *provider.HTTPError", err)
				}
				if httpErr.Provider != "firecrawl" || httpErr.Status != 0 || httpErr.Retryable || httpErr.Body != tc.wantBody {
					t.Fatalf("HTTPError = %+v, want firecrawl status 0 body %q", *httpErr, tc.wantBody)
				}
				if len(out.Results) != 0 {
					t.Fatalf("Results = %+v, want none on failure", out.Results)
				}
			} else {
				if err != nil {
					t.Fatalf("Search() error = %v, want nil", err)
				}
				if len(out.Results) != tc.wantResults {
					t.Fatalf("len(Results) = %d, want %d", len(out.Results), tc.wantResults)
				}
			}
			mu.Lock()
			gotAuths := append([]string(nil), auths...)
			mu.Unlock()
			if !reflect.DeepEqual(gotAuths, []string{"Bearer fc-first"}) {
				t.Fatalf("Authorization sequence = %v, want [Bearer fc-first]", gotAuths)
			}
			if got := p.AvailableKeys(); got != 2 {
				t.Fatalf("AvailableKeys() = %d, want 2 (200 failure must not penalize key)", got)
			}
		})
	}
}

func TestExtract200FailureResponses(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		response   string
		wantErr    bool
		wantBody   string
		wantResult string
	}{
		{
			name:     "success false without error",
			response: `{"success":false}`,
			wantErr:  true,
			wantBody: "request unsuccessful",
		},
		{
			name:     "success false with error",
			response: `{"success":false,"error":"scrape failed"}`,
			wantErr:  true,
			wantBody: "scrape failed",
		},
		{
			name:     "error with success true",
			response: `{"success":true,"error":"error body"}`,
			wantErr:  true,
			wantBody: "error body",
		},
		{
			name:     "metadata status code 404 fails despite markdown",
			response: `{"success":true,"data":{"markdown":"Not Found","metadata":{"statusCode":404}}}`,
			wantErr:  true,
			wantBody: "target returned HTTP 404",
		},
		{
			name:     "metadata status code 403 with error message",
			response: `{"success":true,"data":{"markdown":"Forbidden","metadata":{"statusCode":403,"error":"Access denied"}}}`,
			wantErr:  true,
			wantBody: "target returned HTTP 403: Access denied",
		},
		{
			name:     "metadata status code 500 fails despite markdown",
			response: `{"success":true,"data":{"markdown":"Server Error","metadata":{"statusCode":500}}}`,
			wantErr:  true,
			wantBody: "target returned HTTP 500",
		},
		{
			name:       "metadata error with success status and content is ignored",
			response:   `{"success":true,"data":{"markdown":"cached","metadata":{"statusCode":200,"error":"scan failed"}}}`,
			wantResult: "cached",
		},
		{
			name:     "metadata error with success status and empty content fails",
			response: `{"success":true,"data":{"markdown":"","metadata":{"statusCode":200,"error":"scan failed"}}}`,
			wantErr:  true,
			wantBody: "scan failed",
		},
		{
			name:       "success true returns content",
			response:   `{"success":true,"data":{"markdown":"ok"}}`,
			wantResult: "ok",
		},
		{
			name:       "metadata 200 and null error remains success",
			response:   `{"success":true,"data":{"markdown":"ok","metadata":{"statusCode":200,"error":null}}}`,
			wantResult: "ok",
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
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, tc.response)
			}))
			defer srv.Close()

			p := firecrawl.New(firecrawl.Config{
				APIKeys: []string{"fc-first", "fc-second"},
				BaseURL: srv.URL,
				Client:  srv.Client(),
			})
			res, err := p.Extract(context.Background(), provider.ExtractQuery{URL: "https://example.com/page"})
			if tc.wantErr {
				var httpErr *provider.HTTPError
				if !errors.As(err, &httpErr) {
					t.Fatalf("error = %v, want *provider.HTTPError", err)
				}
				if httpErr.Provider != "firecrawl" || httpErr.Status != 0 || httpErr.Retryable || httpErr.Body != tc.wantBody {
					t.Fatalf("HTTPError = %+v, want firecrawl status 0 body %q", *httpErr, tc.wantBody)
				}
				if res.Content != "" {
					t.Fatalf("Content = %q on failure, want empty", res.Content)
				}
			} else {
				if err != nil {
					t.Fatalf("Extract() error = %v, want nil", err)
				}
				if res.Content != tc.wantResult {
					t.Fatalf("Content = %q, want %q", res.Content, tc.wantResult)
				}
			}
			mu.Lock()
			gotAuths := append([]string(nil), auths...)
			mu.Unlock()
			if !reflect.DeepEqual(gotAuths, []string{"Bearer fc-first"}) {
				t.Fatalf("Authorization sequence = %v, want [Bearer fc-first]", gotAuths)
			}
			if got := p.AvailableKeys(); got != 2 {
				t.Fatalf("AvailableKeys() = %d, want 2 (200 failure must not penalize key)", got)
			}
		})
	}
}

func TestHTTP200EnvelopeFailureSkipsSuccessAccounting(t *testing.T) {
	t.Parallel()
	calls := []struct {
		name string
		call func(*firecrawl.Provider) error
	}{
		{
			name: "search",
			call: func(p *firecrawl.Provider) error {
				_, err := p.Search(context.Background(), provider.SearchQuery{Query: "q"})
				return err
			},
		},
		{
			name: "extract",
			call: func(p *firecrawl.Provider) error {
				_, err := p.Extract(context.Background(), provider.ExtractQuery{URL: "https://example.com/page"})
				return err
			},
		},
		{
			name: "map",
			call: func(p *firecrawl.Provider) error {
				_, err := p.Map(context.Background(), provider.MapQuery{URL: "https://example.com/page"})
				return err
			},
		},
	}
	for _, tc := range calls {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"success":false,"error":"rejected"}`)
			}))
			defer srv.Close()

			pool := keypool.NewWithOptions([]keypool.Key{
				{Value: "fc-first", Fails: 1},
				{Value: "fc-second"},
			}, keypool.Options{})
			breaker := health.NewCircuitBreaker()
			breaker.Restore(health.BreakerSnapshot{
				State:               "open",
				ConsecutiveFailures: 5,
				OpenedAt:            time.Now().Add(-11 * time.Second),
			})
			p := firecrawl.New(firecrawl.Config{
				Keys:    pool,
				Breaker: breaker,
				BaseURL: srv.URL,
				Client:  srv.Client(),
			})
			err := tc.call(p)
			var httpErr *provider.HTTPError
			if !errors.As(err, &httpErr) || httpErr.Status != 0 || httpErr.Body != "rejected" {
				t.Fatalf("error = %v, want firecrawl status 0 envelope error", err)
			}
			if got := pool.Failures(0); got != 1 {
				t.Fatalf("Failures(0) = %d, want 1 (envelope failure must not reset key state)", got)
			}
			if got := breaker.State(); got != "half-open" {
				t.Fatalf("CircuitState() = %q, want half-open (probe released, not recorded as success)", got)
			}
			if ok, _ := breaker.Allow(); !ok {
				t.Fatal("Allow() after envelope failure = false, want released half-open probe")
			}
		})
	}
}

func TestHTTP200InsufficientCreditsMapsTo402(t *testing.T) {
	t.Parallel()
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"success":false,"error":"insufficient_credits"}`)
	}))
	defer srv.Close()
	pool := keypool.New([]string{"fc-first", "fc-second"})
	p := firecrawl.New(firecrawl.Config{Keys: pool, BaseURL: srv.URL, Client: srv.Client()})
	_, err := p.Search(context.Background(), provider.SearchQuery{Query: "q"})
	var httpErr *provider.HTTPError
	if !errors.As(err, &httpErr) {
		t.Fatalf("error = %v, want *provider.HTTPError", err)
	}
	if httpErr.Status != http.StatusPaymentRequired || !httpErr.Retryable ||
		httpErr.RetryAfter != 60*time.Second || httpErr.Body != "insufficient_credits" {
		t.Fatalf("HTTPError = %+v, want retryable 402 with 60s cooldown and body", *httpErr)
	}
	if calls != 2 {
		t.Fatalf("requests = %d, want 2 (both keys rotated on envelope 402)", calls)
	}
	if got := p.AvailableKeys(); got != 0 {
		t.Fatalf("AvailableKeys() = %d, want 0 (both keys cooling)", got)
	}
}

func TestExtractJSONSchemaFormatsAndResponse(t *testing.T) {
	t.Parallel()
	const targetURL = "https://example.com/page"
	schema := jsontext.Value(`{"type":"object","properties":{"title":{"type":"string"}}}`)

	type jsonScrapeBody struct {
		URL              string           `json:"url"`
		Formats          []jsontext.Value `json:"formats"`
		OnlyMainContent  bool             `json:"onlyMainContent"`
		OnlyCleanContent bool             `json:"onlyCleanContent"`
		MaxAge           int64            `json:"maxAge"`
	}
	type jsonFormatBody struct {
		Type   string         `json:"type"`
		Schema jsontext.Value `json:"schema"`
		Prompt string         `json:"prompt"`
	}
	doExtract := func(t *testing.T, q provider.ExtractQuery, response string) (jsonScrapeBody, []byte, provider.ExtractResult, error) {
		t.Helper()
		var (
			gotBody jsonScrapeBody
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
			_, _ = io.WriteString(w, response)
		}))
		defer srv.Close()
		p := firecrawl.New(firecrawl.Config{APIKeys: []string{"fc-key"}, BaseURL: srv.URL, Client: srv.Client()})
		q.URL = targetURL
		res, err := p.Extract(context.Background(), q)
		return gotBody, rawBody, res, err
	}

	t.Run("schema and prompt send json format only and preserve raw json", func(t *testing.T) {
		t.Parallel()
		got, rawBody, res, err := doExtract(t, provider.ExtractQuery{
			MaxChars:        5,
			OnlyMainContent: true,
			Schema:          schema,
			Prompt:          "Extract title",
		}, `{"success":true,"data":{"json":{"title":"Hello"},"metadata":{"title":"Doc"}}}`)
		if err != nil {
			t.Fatalf("Extract() error = %v", err)
		}
		if got.URL != targetURL || !got.OnlyMainContent || got.OnlyCleanContent || got.MaxAge != 172_800_000 {
			t.Fatalf("request body = %+v", got)
		}
		if len(got.Formats) != 1 {
			t.Fatalf("formats = %s, want only json format", got.Formats)
		}
		var format jsonFormatBody
		if err := json.Unmarshal(got.Formats[0], &format); err != nil {
			t.Fatalf("decode format: %v (%s)", err, got.Formats[0])
		}
		if format.Type != "json" || format.Prompt != "Extract title" || string(format.Schema) != string(schema) {
			t.Fatalf("format = %+v, want json schema/prompt", format)
		}
		if strings.Contains(string(rawBody), `"markdown"`) {
			t.Fatalf("raw body = %s, must not request markdown", rawBody)
		}
		if string(res.JSON) != `{"title":"Hello"}` {
			t.Fatalf("JSON = %s, want raw response json", res.JSON)
		}
		if res.Content != `{"title":"Hello"}` || res.Truncated {
			t.Fatalf("Content=%q Truncated=%v, want compact JSON content intact", res.Content, res.Truncated)
		}
		if res.Title != "Doc" || res.Provider != "firecrawl" {
			t.Fatalf("result = %+v", res)
		}
	})

	t.Run("formats json with prompt only accepts legacy extract", func(t *testing.T) {
		t.Parallel()
		got, rawBody, res, err := doExtract(t, provider.ExtractQuery{
			Formats: []string{"json"},
			Prompt:  "List items",
		}, `{"data":{"extract":{"items": [1, 2]}}}`)
		if err != nil {
			t.Fatalf("Extract() error = %v", err)
		}
		if len(got.Formats) != 1 {
			t.Fatalf("formats = %s, want only json format", got.Formats)
		}
		var format jsonFormatBody
		if err := json.Unmarshal(got.Formats[0], &format); err != nil {
			t.Fatalf("decode format: %v", err)
		}
		if format.Type != "json" || len(format.Schema) != 0 || format.Prompt != "List items" {
			t.Fatalf("format = %+v, want json prompt without schema", format)
		}
		if strings.Contains(string(rawBody), `"schema"`) || strings.Contains(string(rawBody), `"markdown"`) {
			t.Fatalf("raw body = %s, must omit schema and markdown", rawBody)
		}
		if string(res.JSON) != `{"items": [1, 2]}` {
			t.Fatalf("JSON = %s, want raw legacy extract json", res.JSON)
		}
		if res.Content != `{"items":[1,2]}` {
			t.Fatalf("Content = %q, want compact JSON fallback", res.Content)
		}
	})

	t.Run("markdown plus json truncates markdown but keeps json", func(t *testing.T) {
		t.Parallel()
		got, _, res, err := doExtract(t, provider.ExtractQuery{
			Formats:  []string{"markdown", "json"},
			MaxChars: 3,
			Schema:   schema,
		}, `{"data":{"markdown":"abcdef","json":{"a":1}}}`)
		if err != nil {
			t.Fatalf("Extract() error = %v", err)
		}
		if len(got.Formats) != 2 || string(got.Formats[0]) != `"markdown"` {
			t.Fatalf("formats = %s, want markdown string then json object", got.Formats)
		}
		var format jsonFormatBody
		if err := json.Unmarshal(got.Formats[1], &format); err != nil {
			t.Fatalf("decode format: %v", err)
		}
		if format.Type != "json" || string(format.Schema) != string(schema) {
			t.Fatalf("format[1] = %+v, want json with schema", format)
		}
		if res.Content != "abc" || !res.Truncated {
			t.Fatalf("Content=%q Truncated=%v, want truncated markdown", res.Content, res.Truncated)
		}
		if string(res.JSON) != `{"a":1}` {
			t.Fatalf("JSON = %s, want untruncated raw json", res.JSON)
		}
	})

	t.Run("schema requested with empty response returns empty content error", func(t *testing.T) {
		t.Parallel()
		_, _, _, err := doExtract(t, provider.ExtractQuery{Schema: schema}, `{"data":{"markdown":"  "}}`)
		var httpErr *provider.HTTPError
		if !errors.As(err, &httpErr) || httpErr.Provider != "firecrawl" ||
			httpErr.Status != 0 || httpErr.Body != "empty content" {
			t.Fatalf("error = %v, want firecrawl empty content HTTPError", err)
		}
	})
}

func TestMapRequestResponseFallbackAndErrors(t *testing.T) {
	t.Parallel()
	const targetURL = "https://example.com/docs"
	type mapRequestBody struct {
		URL               string `json:"url"`
		Search            string `json:"search"`
		Limit             int    `json:"limit"`
		IncludeSubdomains bool   `json:"includeSubdomains"`
		IgnoreCache       bool   `json:"ignoreCache"`
	}
	linksResponse := `{"success":true,"data":{"links":[` +
		`{"url":"https://example.com/a","title":"A","description":"first"},` +
		`{"url":"","title":"skip"},` +
		`{"url":"https://example.com/b","title":"B"},` +
		`{"url":"https://example.com/c","title":"C"}]}}`

	t.Run("default request and data links mapping", func(t *testing.T) {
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
			_, _ = io.WriteString(w, linksResponse)
		}))
		defer srv.Close()
		p := firecrawl.New(firecrawl.Config{APIKeys: []string{"fc-key"}, BaseURL: srv.URL, Client: srv.Client()})
		results, err := p.Map(context.Background(), provider.MapQuery{URL: targetURL})
		if err != nil {
			t.Fatalf("Map() error = %v", err)
		}
		if method != http.MethodPost || path != "/v2/map" {
			t.Fatalf("request = %s %s, want POST /v2/map", method, path)
		}
		if auth != "Bearer fc-key" || ct != "application/json" || accept != "application/json" {
			t.Fatalf("headers auth=%q ct=%q accept=%q", auth, ct, accept)
		}
		if gotBody.URL != targetURL || gotBody.Search != "" || gotBody.Limit != 25 ||
			gotBody.IncludeSubdomains || gotBody.IgnoreCache {
			t.Fatalf("request body = %+v, want default map request", gotBody)
		}
		for _, omitted := range []string{"search", "ignoreCache"} {
			if strings.Contains(string(rawBody), `"`+omitted+`"`) {
				t.Fatalf("raw body = %s, must omit %s", rawBody, omitted)
			}
		}
		if !strings.Contains(string(rawBody), `"includeSubdomains":false`) {
			t.Fatalf("raw body = %s, must send explicit includeSubdomains false", rawBody)
		}
		want := []provider.MapResult{
			{URL: "https://example.com/a", Title: "A", Description: "first"},
			{URL: "https://example.com/b", Title: "B"},
			{URL: "https://example.com/c", Title: "C"},
		}
		if !reflect.DeepEqual(results, want) {
			t.Fatalf("results = %+v, want %+v", results, want)
		}
	})

	t.Run("validates URLs before consuming limit slots", func(t *testing.T) {
		t.Parallel()
		response := `{"success":true,"data":{"links":[` +
			`{"url":"javascript:alert(1)","title":"bad"},` +
			`{"url":"https://user:pass@example.com/cred","title":"cred"},` +
			`{"url":"  https://example.com/a  ","title":"A"},` +
			`{"url":"","title":"skip"},` +
			`{"url":"https://example.com/b","title":"B"},` +
			`{"url":"https://example.com/c","title":"C"}]}}`
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, response)
		}))
		defer srv.Close()
		p := firecrawl.New(firecrawl.Config{APIKeys: []string{"fc-key"}, BaseURL: srv.URL, Client: srv.Client()})
		results, err := p.Map(context.Background(), provider.MapQuery{URL: targetURL, MaxResults: 2})
		if err != nil {
			t.Fatalf("Map() error = %v", err)
		}
		want := []provider.MapResult{
			{URL: "https://example.com/a", Title: "A"},
			{URL: "https://example.com/b", Title: "B"},
		}
		if !reflect.DeepEqual(results, want) {
			t.Fatalf("results = %+v, want %+v", results, want)
		}
	})

	t.Run("custom query flags limit clamp and slicing", func(t *testing.T) {
		t.Parallel()
		tests := []struct {
			name       string
			query      provider.MapQuery
			wantLimit  int
			wantSearch string
			wantInc    bool
			wantIgnore bool
			wantURLs   []string
		}{
			{
				name: "clamps max results and passes flags",
				query: provider.MapQuery{
					URL: targetURL, Query: "api", MaxResults: 500, IncludeSubdomains: true, ForceFresh: true,
				},
				wantLimit: 100, wantSearch: "api", wantInc: true, wantIgnore: true,
				wantURLs: []string{"https://example.com/a", "https://example.com/b", "https://example.com/c"},
			},
			{
				name:      "explicit limit slices results",
				query:     provider.MapQuery{URL: targetURL, MaxResults: 2},
				wantLimit: 2,
				wantURLs:  []string{"https://example.com/a", "https://example.com/b"},
			},
			{
				name:      "negative limit defaults to 25",
				query:     provider.MapQuery{URL: targetURL, MaxResults: -3},
				wantLimit: 25,
				wantURLs:  []string{"https://example.com/a", "https://example.com/b", "https://example.com/c"},
			},
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				var gotBody mapRequestBody
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					decodeRequest(t, r, &gotBody)
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, linksResponse)
				}))
				defer srv.Close()
				p := firecrawl.New(firecrawl.Config{APIKeys: []string{"fc-key"}, BaseURL: srv.URL, Client: srv.Client()})
				results, err := p.Map(context.Background(), tc.query)
				if err != nil {
					t.Fatalf("Map() error = %v", err)
				}
				if gotBody.URL != targetURL || gotBody.Limit != tc.wantLimit ||
					gotBody.Search != tc.wantSearch || gotBody.IncludeSubdomains != tc.wantInc ||
					gotBody.IgnoreCache != tc.wantIgnore {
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

	t.Run("fallback response shapes", func(t *testing.T) {
		t.Parallel()
		tests := []struct {
			name     string
			response string
			wantURLs []string
		}{
			{
				name:     "top level links",
				response: `{"links":[{"url":"https://example.com/top","title":"Top"}]}`,
				wantURLs: []string{"https://example.com/top"},
			},
			{
				name:     "data array",
				response: `{"data":[{"url":"https://example.com/arr","title":"Arr","description":"d"}]}`,
				wantURLs: []string{"https://example.com/arr"},
			},
			{
				name:     "top level fallback when data links empty",
				response: `{"success":true,"data":{"links":[]},"links":[{"url":"https://example.com/top"}]}`,
				wantURLs: []string{"https://example.com/top"},
			},
			{
				name:     "empty success",
				response: `{"success":true,"data":{"links":[]}}`,
				wantURLs: []string{},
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
				p := firecrawl.New(firecrawl.Config{APIKeys: []string{"fc-key"}, BaseURL: srv.URL, Client: srv.Client()})
				results, err := p.Map(context.Background(), provider.MapQuery{URL: targetURL})
				if err != nil {
					t.Fatalf("Map() error = %v", err)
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

	t.Run("non-success responses are HTTPErrors without key penalty", func(t *testing.T) {
		t.Parallel()
		tests := []struct {
			name     string
			response string
			wantBody string
		}{
			{name: "success false with error", response: `{"success":false,"error":"boom"}`, wantBody: "boom"},
			{name: "success false without error", response: `{"success":false}`, wantBody: "request unsuccessful"},
			{name: "error with success true", response: `{"success":true,"error":"partial"}`, wantBody: "partial"},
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
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, tc.response)
				}))
				defer srv.Close()
				p := firecrawl.New(firecrawl.Config{
					APIKeys: []string{"fc-first", "fc-second"},
					BaseURL: srv.URL,
					Client:  srv.Client(),
				})
				_, err := p.Map(context.Background(), provider.MapQuery{URL: targetURL})
				var httpErr *provider.HTTPError
				if !errors.As(err, &httpErr) {
					t.Fatalf("error = %v, want *provider.HTTPError", err)
				}
				if httpErr.Provider != "firecrawl" || httpErr.Status != 0 || httpErr.Retryable || httpErr.Body != tc.wantBody {
					t.Fatalf("HTTPError = %+v, want firecrawl status 0 body %q", *httpErr, tc.wantBody)
				}
				mu.Lock()
				gotAuths := append([]string(nil), auths...)
				mu.Unlock()
				if !reflect.DeepEqual(gotAuths, []string{"Bearer fc-first"}) {
					t.Fatalf("Authorization sequence = %v, want only first key", gotAuths)
				}
				if got := p.AvailableKeys(); got != 2 {
					t.Fatalf("AvailableKeys() = %d, want 2", got)
				}
			})
		}
	})

	t.Run("429 terminal rate limit does not rotate keys", func(t *testing.T) {
		t.Parallel()
		var (
			mu    sync.Mutex
			auths []string
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			auths = append(auths, r.Header.Get("Authorization"))
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, `{"error":"index_daily_limit"}`)
		}))
		defer srv.Close()
		p := firecrawl.New(firecrawl.Config{
			APIKeys: []string{"fc-first", "fc-second"},
			BaseURL: srv.URL,
			Client:  srv.Client(),
		})
		_, err := p.Map(context.Background(), provider.MapQuery{URL: targetURL})
		var httpErr *provider.HTTPError
		if !errors.As(err, &httpErr) {
			t.Fatalf("error = %v, want *provider.HTTPError", err)
		}
		if httpErr.Provider != "firecrawl" || httpErr.Status != http.StatusTooManyRequests || httpErr.Retryable {
			t.Fatalf("HTTPError = %+v, want non-retryable terminal 429", *httpErr)
		}
		mu.Lock()
		gotAuths := append([]string(nil), auths...)
		mu.Unlock()
		if !reflect.DeepEqual(gotAuths, []string{"Bearer fc-first"}) {
			t.Fatalf("Authorization sequence = %v, want only first key", gotAuths)
		}
		if got := p.AvailableKeys(); got != 2 {
			t.Fatalf("AvailableKeys() = %d, want 2", got)
		}
	})
}

func Test403TerminalNoKeyRotation(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		call func(*firecrawl.Provider) error
	}{
		{
			name: "search",
			call: func(p *firecrawl.Provider) error {
				_, err := p.Search(context.Background(), provider.SearchQuery{Query: "q"})
				return err
			},
		},
		{
			name: "extract",
			call: func(p *firecrawl.Provider) error {
				_, err := p.Extract(context.Background(), provider.ExtractQuery{URL: "https://example.com/page"})
				return err
			},
		},
		{
			name: "map",
			call: func(p *firecrawl.Provider) error {
				_, err := p.Map(context.Background(), provider.MapQuery{URL: "https://example.com/page"})
				return err
			},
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
				w.WriteHeader(http.StatusForbidden)
				_, _ = io.WriteString(w, "forbidden")
			}))
			defer srv.Close()

			pool := keypool.New([]string{"fc-first", "fc-second"})
			p := firecrawl.New(firecrawl.Config{
				Keys:    pool,
				BaseURL: srv.URL,
				Client:  srv.Client(),
			})
			err := tc.call(p)
			var httpErr *provider.HTTPError
			if !errors.As(err, &httpErr) {
				t.Fatalf("error = %v, want *provider.HTTPError", err)
			}
			if httpErr.Provider != "firecrawl" || httpErr.Status != http.StatusForbidden || httpErr.Retryable {
				t.Fatalf("HTTPError = %+v, want non-retryable firecrawl 403", *httpErr)
			}
			mu.Lock()
			gotAuths := append([]string(nil), auths...)
			mu.Unlock()
			if !reflect.DeepEqual(gotAuths, []string{"Bearer fc-first"}) {
				t.Fatalf("Authorization sequence = %v, want only first key (no fallback)", gotAuths)
			}
			if got := pool.Failures(0); got != 0 {
				t.Fatalf("Failures(0) = %d, want 0 for terminal 403", got)
			}
			if got := pool.Failures(1); got != 0 {
				t.Fatalf("Failures(1) = %d, want 0 for terminal 403", got)
			}
			if got := p.AvailableKeys(); got != 2 {
				t.Fatalf("AvailableKeys() = %d, want 2 for terminal 403", got)
			}
		})
	}
}

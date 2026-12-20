package serpapi_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jveko/trellis/internal/keypool"
	"github.com/jveko/trellis/internal/provider"
	"github.com/jveko/trellis/internal/provider/serpapi"
)

func TestStatusAndCapabilities(t *testing.T) {
	t.Parallel()
	p := serpapi.New(serpapi.Config{APIKeys: []string{"k1"}})
	if p.Name() != "serpapi" {
		t.Fatalf("Name() = %q, want serpapi", p.Name())
	}
	caps := p.Capabilities()
	if len(caps) != 1 || !caps.Has(provider.CapSearch) {
		t.Fatalf("Capabilities() = %v, want only search", caps)
	}
	if got := p.AvailableKeys(); got != 1 {
		t.Fatalf("AvailableKeys() = %d, want 1", got)
	}
	if got := p.CircuitState(); got != "closed" {
		t.Fatalf("CircuitState() = %q, want closed", got)
	}
}

func TestSearchRequestMapping(t *testing.T) {
	t.Parallel()
	const query = "go lang & more"
	var (
		mu          sync.Mutex
		gotMethod   string
		gotPath     string
		gotAccept   string
		gotValues   url.Values
		requestDone = make(chan struct{})
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(requestDone)
		mu.Lock()
		gotMethod = r.Method
		gotPath = r.URL.Path
		gotAccept = r.Header.Get("Accept")
		gotValues = r.URL.Query()
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"search_metadata":{"status":"Success"},"organic_results":[]}`))
	}))
	defer srv.Close()

	p := serpapi.New(serpapi.Config{
		APIKeys: []string{"serpapi-key"},
		BaseURL: srv.URL + "/",
		Client:  srv.Client(),
	})
	if _, err := p.Search(context.Background(), provider.SearchQuery{Query: query}); err != nil {
		t.Fatalf("Search() error = %v", err)
	}
	<-requestDone

	mu.Lock()
	defer mu.Unlock()
	if gotMethod != http.MethodGet {
		t.Fatalf("method = %s, want GET", gotMethod)
	}
	if gotPath != "/search" {
		t.Fatalf("path = %s, want /search", gotPath)
	}
	if gotAccept != "application/json" {
		t.Fatalf("Accept = %q, want application/json", gotAccept)
	}
	want := url.Values{
		"engine":  {"google"},
		"q":       {query},
		"output":  {"json"},
		"api_key": {"serpapi-key"},
		"start":   {"0"},
	}
	if !reflect.DeepEqual(gotValues, want) {
		t.Fatalf("query = %v, want %v", gotValues, want)
	}
}

func TestSearchQueryParameters(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name        string
		query       provider.SearchQuery
		wantGL      string
		wantTBM     string
		wantTBS     string
		wantNFPR    string
		wantStart   string
		wantQuery   string
		wantAPIKey  string
		absentParam []string
	}{
		{
			name:        "defaults",
			query:       provider.SearchQuery{Query: "go lang & more"},
			wantStart:   "0",
			wantQuery:   "go lang & more",
			wantAPIKey:  "serpapi-key",
			absentParam: []string{"gl", "tbm", "tbs", "nfpr", "num", "hl", "no_cache"},
		},
		{
			name:       "country code normalized to lowercase ISO",
			query:      provider.SearchQuery{Query: "q", Country: "US"},
			wantGL:     "us",
			wantStart:  "0",
			wantQuery:  "q",
			wantAPIKey: "serpapi-key",
		},
		{
			name:       "country name normalized to lowercase ISO",
			query:      provider.SearchQuery{Query: "q", Country: "United States"},
			wantGL:     "us",
			wantStart:  "0",
			wantQuery:  "q",
			wantAPIKey: "serpapi-key",
		},
		{
			name:        "unknown country omitted",
			query:       provider.SearchQuery{Query: "q", Country: "ZZ"},
			wantStart:   "0",
			wantQuery:   "q",
			wantAPIKey:  "serpapi-key",
			absentParam: []string{"gl"},
		},
		{
			name:       "news mode sets tbm nws",
			query:      provider.SearchQuery{Query: "q", Mode: "news"},
			wantTBM:    "nws",
			wantStart:  "0",
			wantQuery:  "q",
			wantAPIKey: "serpapi-key",
		},
		{
			name:       "news intent sets tbm nws",
			query:      provider.SearchQuery{Query: "q", Intent: "news"},
			wantTBM:    "nws",
			wantStart:  "0",
			wantQuery:  "q",
			wantAPIKey: "serpapi-key",
		},
		{
			name:       "status intent sets tbm nws",
			query:      provider.SearchQuery{Query: "q", Intent: "status"},
			wantTBM:    "nws",
			wantStart:  "0",
			wantQuery:  "q",
			wantAPIKey: "serpapi-key",
		},
		{
			name:       "time range day",
			query:      provider.SearchQuery{Query: "q", TimeRange: "day"},
			wantTBS:    "qdr:d",
			wantStart:  "0",
			wantQuery:  "q",
			wantAPIKey: "serpapi-key",
		},
		{
			name:       "time range week",
			query:      provider.SearchQuery{Query: "q", TimeRange: "week"},
			wantTBS:    "qdr:w",
			wantStart:  "0",
			wantQuery:  "q",
			wantAPIKey: "serpapi-key",
		},
		{
			name:       "time range month",
			query:      provider.SearchQuery{Query: "q", TimeRange: "month"},
			wantTBS:    "qdr:m",
			wantStart:  "0",
			wantQuery:  "q",
			wantAPIKey: "serpapi-key",
		},
		{
			name:       "time range year",
			query:      provider.SearchQuery{Query: "q", TimeRange: "year"},
			wantTBS:    "qdr:y",
			wantStart:  "0",
			wantQuery:  "q",
			wantAPIKey: "serpapi-key",
		},
		{
			name:       "date range maps to cdr",
			query:      provider.SearchQuery{Query: "q", FromDate: "2026-01-05", ToDate: "2026-02-01"},
			wantTBS:    "cdr:1,cd_min:01/05/2026,cd_max:02/01/2026",
			wantStart:  "0",
			wantQuery:  "q",
			wantAPIKey: "serpapi-key",
		},
		{
			name:       "time range wins over dates",
			query:      provider.SearchQuery{Query: "q", TimeRange: "week", FromDate: "2026-01-05", ToDate: "2026-02-01"},
			wantTBS:    "qdr:w",
			wantStart:  "0",
			wantQuery:  "q",
			wantAPIKey: "serpapi-key",
		},
		{
			name:        "invalid date range omitted",
			query:       provider.SearchQuery{Query: "q", FromDate: "not-a-date", ToDate: "2026-02-01"},
			wantStart:   "0",
			wantQuery:   "q",
			wantAPIKey:  "serpapi-key",
			absentParam: []string{"tbs"},
		},
		{
			name:        "partial date range omitted",
			query:       provider.SearchQuery{Query: "q", FromDate: "2026-01-05"},
			wantStart:   "0",
			wantQuery:   "q",
			wantAPIKey:  "serpapi-key",
			absentParam: []string{"tbs"},
		},
		{
			name:       "exact match sets nfpr",
			query:      provider.SearchQuery{Query: "go lang", ExactMatch: true},
			wantNFPR:   "1",
			wantStart:  "0",
			wantQuery:  "go lang",
			wantAPIKey: "serpapi-key",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var (
				mu       sync.Mutex
				gotValue url.Values
			)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				gotValue = r.URL.Query()
				mu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"search_metadata":{"status":"Success"},"organic_results":[]}`))
			}))
			defer srv.Close()

			p := serpapi.New(serpapi.Config{
				APIKeys: []string{"serpapi-key"},
				BaseURL: srv.URL,
				Client:  srv.Client(),
			})
			if _, err := p.Search(context.Background(), tc.query); err != nil {
				t.Fatalf("Search() error = %v", err)
			}
			mu.Lock()
			values := gotValue
			mu.Unlock()
			if got := values.Get("engine"); got != "google" {
				t.Fatalf("engine = %q, want google", got)
			}
			if got := values.Get("q"); got != tc.wantQuery {
				t.Fatalf("q = %q, want %q", got, tc.wantQuery)
			}
			if got := values.Get("output"); got != "json" {
				t.Fatalf("output = %q, want json", got)
			}
			if got := values.Get("api_key"); got != tc.wantAPIKey {
				t.Fatalf("api_key = %q, want %q", got, tc.wantAPIKey)
			}
			if got := values.Get("start"); got != tc.wantStart {
				t.Fatalf("start = %q, want %q", got, tc.wantStart)
			}
			if got := values.Get("gl"); got != tc.wantGL {
				t.Fatalf("gl = %q, want %q", got, tc.wantGL)
			}
			if tc.wantGL == "" && values.Has("gl") {
				t.Fatalf("gl present = %v, want omitted", values["gl"])
			}
			if got := values.Get("tbm"); got != tc.wantTBM {
				t.Fatalf("tbm = %q, want %q", got, tc.wantTBM)
			}
			if tc.wantTBM == "" && values.Has("tbm") {
				t.Fatalf("tbm present = %v, want omitted", values["tbm"])
			}
			if got := values.Get("tbs"); got != tc.wantTBS {
				t.Fatalf("tbs = %q, want %q", got, tc.wantTBS)
			}
			if tc.wantTBS == "" && values.Has("tbs") {
				t.Fatalf("tbs present = %v, want omitted", values["tbs"])
			}
			if got := values.Get("nfpr"); got != tc.wantNFPR {
				t.Fatalf("nfpr = %q, want %q", got, tc.wantNFPR)
			}
			if tc.wantNFPR == "" && values.Has("nfpr") {
				t.Fatalf("nfpr present = %v, want omitted", values["nfpr"])
			}
			for _, param := range tc.absentParam {
				if values.Has(param) {
					t.Fatalf("%s present = %v, want omitted", param, values[param])
				}
			}
		})
	}
}

func TestSearchPaginationDedupeAndSlice(t *testing.T) {
	t.Parallel()

	t.Run("more than ten pages second request and slices", func(t *testing.T) {
		t.Parallel()
		var (
			mu     sync.Mutex
			starts []string
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			start := r.URL.Query().Get("start")
			mu.Lock()
			starts = append(starts, start)
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			if start == "0" {
				_, _ = w.Write([]byte(`{"search_metadata":{"status":"Success"},"organic_results":[` +
					`{"title":"P0-0","link":"https://p0-0.test","snippet":"s0"},` +
					`{"title":"P0-1","link":"https://p0-1.test","snippet":"s1"},` +
					`{"title":"P0-2","link":"https://p0-2.test","snippet":"s2"},` +
					`{"title":"P0-3","link":"https://p0-3.test","snippet":"s3"},` +
					`{"title":"P0-4","link":"https://p0-4.test","snippet":"s4"},` +
					`{"title":"P0-5","link":"https://p0-5.test","snippet":"s5"},` +
					`{"title":"P0-6","link":"https://p0-6.test","snippet":"s6"},` +
					`{"title":"P0-7","link":"https://p0-7.test","snippet":"s7"},` +
					`{"title":"P0-8","link":"https://p0-8.test","snippet":"s8"},` +
					`{"title":"P0-9","link":"https://p0-9.test","snippet":"s9"}]}`))
				return
			}
			_, _ = w.Write([]byte(`{"search_metadata":{"status":"Success"},"organic_results":[` +
				`{"title":"DUP","link":"https://p0-0.test","snippet":"dup"},` +
				`{"title":"P1-10","link":"https://p1-10.test","snippet":"s10"},` +
				`{"title":"P1-11","link":"https://p1-11.test","snippet":"s11"},` +
				`{"title":"P1-12","link":"https://p1-12.test","snippet":"s12"}]}`))
		}))
		defer srv.Close()

		p := serpapi.New(serpapi.Config{
			APIKeys: []string{"serpapi-key"},
			BaseURL: srv.URL,
			Client:  srv.Client(),
		})
		out, err := p.Search(context.Background(), provider.SearchQuery{Query: "q", MaxResults: 12})
		if err != nil {
			t.Fatalf("Search() error = %v", err)
		}
		mu.Lock()
		gotStarts := append([]string(nil), starts...)
		mu.Unlock()
		if !reflect.DeepEqual(gotStarts, []string{"0", "10"}) {
			t.Fatalf("start sequence = %v, want [0 10]", gotStarts)
		}
		if len(out.Results) != 12 {
			t.Fatalf("len(Results) = %d, want 12", len(out.Results))
		}
		if out.Results[0].URL != "https://p0-0.test" {
			t.Fatalf("Results[0].URL = %q, want first page item", out.Results[0].URL)
		}
		if out.Results[10].URL != "https://p1-10.test" || out.Results[11].URL != "https://p1-11.test" {
			t.Fatalf("tail Results = %+v, want p1-10 and p1-11", out.Results[10:])
		}
		seen := make(map[string]struct{}, len(out.Results))
		for _, result := range out.Results {
			if _, dup := seen[result.URL]; dup {
				t.Fatalf("duplicate URL %q in Results", result.URL)
			}
			seen[result.URL] = struct{}{}
		}
		if len(out.Citations) != 12 {
			t.Fatalf("len(Citations) = %d, want 12", len(out.Citations))
		}
	})

	t.Run("capped at twenty with two requests", func(t *testing.T) {
		t.Parallel()
		var (
			mu     sync.Mutex
			starts []string
		)
		page := func(prefix string) string {
			var b strings.Builder
			b.WriteString(`{"search_metadata":{"status":"Success"},"organic_results":[`)
			for i := range 10 {
				if i > 0 {
					b.WriteString(",")
				}
				id := prefix + strconv.Itoa(i)
				b.WriteString(`{"title":"`)
				b.WriteString(id)
				b.WriteString(`","link":"https://`)
				b.WriteString(id)
				b.WriteString(`.test","snippet":"s"}`)
			}
			b.WriteString(`]}`)
			return b.String()
		}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			start := r.URL.Query().Get("start")
			mu.Lock()
			starts = append(starts, start)
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			if start == "0" {
				_, _ = w.Write([]byte(page("p0")))
				return
			}
			_, _ = w.Write([]byte(page("p1")))
		}))
		defer srv.Close()

		p := serpapi.New(serpapi.Config{
			APIKeys: []string{"serpapi-key"},
			BaseURL: srv.URL,
			Client:  srv.Client(),
		})
		out, err := p.Search(context.Background(), provider.SearchQuery{Query: "q", MaxResults: 25})
		if err != nil {
			t.Fatalf("Search() error = %v", err)
		}
		mu.Lock()
		gotStarts := append([]string(nil), starts...)
		mu.Unlock()
		if !reflect.DeepEqual(gotStarts, []string{"0", "10"}) {
			t.Fatalf("start sequence = %v, want [0 10]", gotStarts)
		}
		if len(out.Results) != 20 {
			t.Fatalf("len(Results) = %d, want 20", len(out.Results))
		}
	})

	t.Run("ten or fewer makes one request", func(t *testing.T) {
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
			_, _ = w.Write([]byte(`{"search_metadata":{"status":"Success"},"organic_results":[]}`))
		}))
		defer srv.Close()

		p := serpapi.New(serpapi.Config{
			APIKeys: []string{"serpapi-key"},
			BaseURL: srv.URL,
			Client:  srv.Client(),
		})
		if _, err := p.Search(context.Background(), provider.SearchQuery{Query: "q", MaxResults: 10}); err != nil {
			t.Fatalf("Search() error = %v", err)
		}
		mu.Lock()
		gotRequests := requests
		mu.Unlock()
		if gotRequests != 1 {
			t.Fatalf("requests = %d, want 1", gotRequests)
		}
	})
}

func TestSearchResponseMapping(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{` +
			`"search_metadata":{"status":"Success"},` +
			`"answer_box":{"snippet":"answer snippet","result":"answer result","answer":"answer answer","title":"AB","link":"https://ab.test"},` +
			`"knowledge_graph":{"description":"kg desc","title":"KG"},` +
			`"organic_results":[` +
			`{"title":"Organic 1","link":"https://o1.test","snippet":"snip1","date":"2026-01-01","source":"Example","author":"Jane Doe","position":1},` +
			`{"title":"No Link","link":"","snippet":"snip2","date":"2026-01-02"}` +
			`],` +
			`"news_results":[` +
			`{"title":"News 1","link":"https://n1.test","snippet":"news snip","date":"2026-02-01","source":"BBC"},` +
			`{"title":"News 2","link":"https://n2.test","snippet":"news snip 2","published_at":"2026-02-02","source":"CNN"},` +
			`{"title":"News 3","link":"https://n3.test","snippet":"news snip 3","iso_date":"2026-02-03"}` +
			`]}`))
	}))
	defer srv.Close()

	p := serpapi.New(serpapi.Config{
		APIKeys: []string{"serpapi-key"},
		BaseURL: srv.URL,
		Client:  srv.Client(),
	})
	out, err := p.Search(context.Background(), provider.SearchQuery{Query: "q", IncludeAnswer: true})
	if err != nil {
		t.Fatalf("Search() error = %v", err)
	}
	want := []provider.SearchResult{
		{
			Title:     "Organic 1",
			URL:       "https://o1.test",
			Snippet:   "snip1",
			Published: "2026-01-01",
			Author:    "Jane Doe",
			Provider:  "serpapi",
			Source:    "web",
		},
		{
			Title:     "No Link",
			URL:       "",
			Snippet:   "snip2",
			Published: "2026-01-02",
			Provider:  "serpapi",
			Source:    "web",
		},
		{
			Title:     "News 1",
			URL:       "https://n1.test",
			Snippet:   "news snip",
			Published: "2026-02-01",
			Provider:  "serpapi",
			Source:    "news",
		},
		{
			Title:     "News 2",
			URL:       "https://n2.test",
			Snippet:   "news snip 2",
			Published: "2026-02-02",
			Provider:  "serpapi",
			Source:    "news",
		},
		{
			Title:     "News 3",
			URL:       "https://n3.test",
			Snippet:   "news snip 3",
			Published: "2026-02-03",
			Provider:  "serpapi",
			Source:    "news",
		},
	}
	if !reflect.DeepEqual(out.Results, want) {
		t.Fatalf("Results = %+v, want %+v", out.Results, want)
	}
	wantCitations := []provider.Citation{
		{Title: "Organic 1", URL: "https://o1.test"},
		{Title: "News 1", URL: "https://n1.test"},
		{Title: "News 2", URL: "https://n2.test"},
		{Title: "News 3", URL: "https://n3.test"},
	}
	if !reflect.DeepEqual(out.Citations, wantCitations) {
		t.Fatalf("Citations = %+v, want %+v", out.Citations, wantCitations)
	}
	if out.Answer != "answer snippet" {
		t.Fatalf("Answer = %q, want %q", out.Answer, "answer snippet")
	}
}

func TestSearchAnswerSelection(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name          string
		includeAnswer bool
		body          string
		wantAnswer    string
	}{
		{
			name:          "include answer uses snippet",
			includeAnswer: true,
			body:          `{"search_metadata":{"status":"Success"},"answer_box":{"snippet":"S","result":"R","answer":"A"}}`,
			wantAnswer:    "S",
		},
		{
			name:          "include answer falls back to result",
			includeAnswer: true,
			body:          `{"search_metadata":{"status":"Success"},"answer_box":{"result":"R","answer":"A"}}`,
			wantAnswer:    "R",
		},
		{
			name:          "include answer falls back to answer",
			includeAnswer: true,
			body:          `{"search_metadata":{"status":"Success"},"answer_box":{"answer":"A"}}`,
			wantAnswer:    "A",
		},
		{
			name:          "include answer falls back to knowledge graph",
			includeAnswer: true,
			body:          `{"search_metadata":{"status":"Success"},"knowledge_graph":{"description":"KG desc","title":"KG"}}`,
			wantAnswer:    "KG desc",
		},
		{
			name:          "without include answer uses knowledge graph",
			includeAnswer: false,
			body:          `{"search_metadata":{"status":"Success"},"answer_box":{"snippet":"S"},"knowledge_graph":{"description":"KG desc"}}`,
			wantAnswer:    "KG desc",
		},
		{
			name:          "without include answer and no knowledge graph is empty",
			includeAnswer: false,
			body:          `{"search_metadata":{"status":"Success"},"answer_box":{"snippet":"S"}}`,
			wantAnswer:    "",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()
			p := serpapi.New(serpapi.Config{
				APIKeys: []string{"serpapi-key"},
				BaseURL: srv.URL,
				Client:  srv.Client(),
			})
			out, err := p.Search(context.Background(), provider.SearchQuery{Query: "q", IncludeAnswer: tc.includeAnswer})
			if err != nil {
				t.Fatalf("Search() error = %v", err)
			}
			if out.Answer != tc.wantAnswer {
				t.Fatalf("Answer = %q, want %q", out.Answer, tc.wantAnswer)
			}
		})
	}
}

func TestSearchEmptyResults(t *testing.T) {
	t.Parallel()
	for _, body := range []string{
		`{"search_metadata":{"status":"Success"},"error":"Google hasn't returned any results for this query."}`,
		`{"search_metadata":{"status":"Success"},"organic_results":[],"news_results":[]}`,
		`{}`,
	} {
		t.Run(body, func(t *testing.T) {
			t.Parallel()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(body))
			}))
			defer srv.Close()
			p := serpapi.New(serpapi.Config{
				APIKeys: []string{"serpapi-key"},
				BaseURL: srv.URL,
				Client:  srv.Client(),
			})
			out, err := p.Search(context.Background(), provider.SearchQuery{Query: "nothing"})
			if err != nil {
				t.Fatalf("Search() error = %v, want nil", err)
			}
			if len(out.Results) != 0 || len(out.Citations) != 0 {
				t.Fatalf("output = %+v, want empty results and citations", out)
			}
		})
	}
}

func TestSearch200StatusError(t *testing.T) {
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
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"search_metadata":{"status":"Error"},"error":"Unable to fetch results"}`))
	}))
	defer srv.Close()
	pool := keypool.New([]string{"serpapi-first", "serpapi-second"})
	p := serpapi.New(serpapi.Config{
		Keys:    pool,
		BaseURL: srv.URL,
		Client:  srv.Client(),
	})
	_, err := p.Search(context.Background(), provider.SearchQuery{Query: "q"})
	var httpErr *provider.HTTPError
	if !errors.As(err, &httpErr) {
		t.Fatalf("error = %v, want *provider.HTTPError", err)
	}
	if httpErr.Provider != "serpapi" || httpErr.Status != 0 || !httpErr.Retryable {
		t.Fatalf("HTTPError = %+v, want retryable serpapi status 0", *httpErr)
	}
	if httpErr.Body != "Unable to fetch results" {
		t.Fatalf("HTTPError.Body = %q, want %q", httpErr.Body, "Unable to fetch results")
	}
	mu.Lock()
	gotRequests := requests
	mu.Unlock()
	if gotRequests != 1 {
		t.Fatalf("requests = %d, want 1", gotRequests)
	}
}

func TestSearch401Failover(t *testing.T) {
	t.Parallel()
	var (
		mu   sync.Mutex
		keys []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := r.URL.Query().Get("api_key")
		mu.Lock()
		keys = append(keys, key)
		n := len(keys)
		mu.Unlock()
		if n == 1 {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"Invalid API key"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"search_metadata":{"status":"Success"},"organic_results":[{"title":"T","link":"https://t.test","snippet":"ok"}]}`))
	}))
	defer srv.Close()
	pool := keypool.New([]string{"serpapi-first", "serpapi-second"})
	p := serpapi.New(serpapi.Config{
		Keys:    pool,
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
	gotKeys := append([]string(nil), keys...)
	mu.Unlock()
	if !reflect.DeepEqual(gotKeys, []string{"serpapi-first", "serpapi-second"}) {
		t.Fatalf("api_key sequence = %v, want [serpapi-first serpapi-second]", gotKeys)
	}
	if got := pool.Failures(0); got != 1 {
		t.Fatalf("Failures(0) = %d, want 1 after 401", got)
	}
	if got := pool.Failures(1); got != 0 {
		t.Fatalf("Failures(1) = %d, want 0", got)
	}
	if got := p.AvailableKeys(); got != 1 {
		t.Fatalf("AvailableKeys() = %d, want 1 after key rotation", got)
	}
}

func TestSearchTerminalStatuses(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		status     int
		body       string
		wantStatus int
	}{
		{name: "400 validation terminal", status: http.StatusBadRequest, body: `{"error":"Invalid query"}`, wantStatus: http.StatusBadRequest},
		{name: "403 account terminal", status: http.StatusForbidden, body: `{"error":"Your account is inactive"}`, wantStatus: http.StatusForbidden},
		{name: "410 terminal", status: http.StatusGone, body: `{"error":"Gone"}`, wantStatus: http.StatusGone},
	}
	for _, tc := range tests {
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
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()
			pool := keypool.New([]string{"serpapi-first", "serpapi-second"})
			p := serpapi.New(serpapi.Config{
				Keys:    pool,
				BaseURL: srv.URL,
				Client:  srv.Client(),
			})
			_, err := p.Search(context.Background(), provider.SearchQuery{Query: "q"})
			var httpErr *provider.HTTPError
			if !errors.As(err, &httpErr) {
				t.Fatalf("error = %v, want *provider.HTTPError", err)
			}
			if httpErr.Provider != "serpapi" || httpErr.Status != tc.wantStatus || httpErr.Retryable {
				t.Fatalf("HTTPError = %+v, want non-retryable serpapi %d", *httpErr, tc.wantStatus)
			}
			mu.Lock()
			gotRequests := requests
			mu.Unlock()
			if gotRequests != 1 {
				t.Fatalf("requests = %d, want 1 for terminal %d", gotRequests, tc.status)
			}
			for i := range 2 {
				if got := pool.Failures(i); got != 0 {
					t.Fatalf("Failures(%d) = %d, want 0 for terminal %d", i, got, tc.status)
				}
			}
			if got := p.AvailableKeys(); got != 2 {
				t.Fatalf("AvailableKeys() = %d, want 2 for terminal %d", got, tc.status)
			}
		})
	}
}

func TestSearch5xxRetry(t *testing.T) {
	t.Parallel()
	var (
		mu   sync.Mutex
		keys []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := r.URL.Query().Get("api_key")
		mu.Lock()
		keys = append(keys, key)
		n := len(keys)
		mu.Unlock()
		if n == 1 {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":"Internal server error"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"search_metadata":{"status":"Success"},"organic_results":[{"title":"T","link":"https://t.test","snippet":"ok"}]}`))
	}))
	defer srv.Close()
	pool := keypool.New([]string{"serpapi-first", "serpapi-second"})
	p := serpapi.New(serpapi.Config{
		Keys:    pool,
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
	gotKeys := append([]string(nil), keys...)
	mu.Unlock()
	if !reflect.DeepEqual(gotKeys, []string{"serpapi-first", "serpapi-second"}) {
		t.Fatalf("api_key sequence = %v, want [serpapi-first serpapi-second]", gotKeys)
	}
	if got := pool.Failures(0); got != 1 {
		t.Fatalf("Failures(0) = %d, want 1 after 5xx", got)
	}
	if got := pool.Failures(1); got != 0 {
		t.Fatalf("Failures(1) = %d, want 0", got)
	}
}

func TestSearch429RunOutOfSearchesTerminal(t *testing.T) {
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
		_, _ = w.Write([]byte(`{"error":"Your plan has run out of searches"}`))
	}))
	defer srv.Close()
	pool := keypool.New([]string{"serpapi-first", "serpapi-second"})
	p := serpapi.New(serpapi.Config{
		Keys:    pool,
		BaseURL: srv.URL,
		Client:  srv.Client(),
	})
	_, err := p.Search(context.Background(), provider.SearchQuery{Query: "q"})
	var httpErr *provider.HTTPError
	if !errors.As(err, &httpErr) {
		t.Fatalf("error = %v, want *provider.HTTPError", err)
	}
	if httpErr.Provider != "serpapi" || httpErr.Status != http.StatusTooManyRequests ||
		httpErr.Retryable || httpErr.RetryAfter != 0 {
		t.Fatalf("HTTPError = %+v, want non-retryable serpapi 429", *httpErr)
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
}

func TestSearch429ThroughputRetryable(t *testing.T) {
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
		_, _ = w.Write([]byte(`{"error":"Too many requests"}`))
	}))
	defer srv.Close()
	pool := keypool.New([]string{"serpapi-first", "serpapi-second"})
	p := serpapi.New(serpapi.Config{
		Keys:    pool,
		BaseURL: srv.URL,
		Client:  srv.Client(),
	})
	_, err := p.Search(context.Background(), provider.SearchQuery{Query: "q"})
	var httpErr *provider.HTTPError
	if !errors.As(err, &httpErr) {
		t.Fatalf("error = %v, want *provider.HTTPError", err)
	}
	if httpErr.Provider != "serpapi" || httpErr.Status != http.StatusTooManyRequests ||
		!httpErr.Retryable || httpErr.RetryAfter != time.Second {
		t.Fatalf("HTTPError = %+v, want retryable serpapi 429 with RetryAfter 1s", *httpErr)
	}
	mu.Lock()
	gotRequests := requests
	mu.Unlock()
	if gotRequests != 2 {
		t.Fatalf("requests = %d, want 2 (both keys tried)", gotRequests)
	}
	for i := range 2 {
		if got := pool.Failures(i); got != 0 {
			t.Fatalf("Failures(%d) = %d, want 0 after 429", i, got)
		}
	}
	if wait := pool.RetryAfter(); wait <= 0 || wait > time.Second {
		t.Fatalf("RetryAfter() = %v, want in (0, 1s]", wait)
	}
}

package semanticscholar_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/jveko/trellis/internal/provider"
	"github.com/jveko/trellis/internal/provider/semanticscholar"
)

const wantFields = "title,url,abstract,publicationDate,year,authors,externalIds"

type capturedRequest struct {
	method string
	path   string
	query  url.Values
	apiKey string
	hasKey bool
	accept string
}

type requestCapture struct {
	mu       sync.Mutex
	requests []capturedRequest
}

func (c *requestCapture) record(r *http.Request) {
	c.mu.Lock()
	defer c.mu.Unlock()
	_, hasKey := r.Header["X-Api-Key"]
	c.requests = append(c.requests, capturedRequest{
		method: r.Method,
		path:   r.URL.Path,
		query:  r.URL.Query(),
		apiKey: r.Header.Get("x-api-key"),
		hasKey: hasKey,
		accept: r.Header.Get("Accept"),
	})
}

func (c *requestCapture) all() []capturedRequest {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]capturedRequest, len(c.requests))
	copy(out, c.requests)
	return out
}

func httpErrorFrom(t *testing.T, err error) *provider.HTTPError {
	t.Helper()
	var httpErr *provider.HTTPError
	if !errors.As(err, &httpErr) {
		t.Fatalf("error = %v (%T), want *provider.HTTPError", err, err)
	}
	return httpErr
}

func TestStatusAndCapabilities(t *testing.T) {
	t.Parallel()
	p := semanticscholar.New(semanticscholar.Config{APIKeys: []string{"k1", "k2"}})
	if got := p.Name(); got != "semantic_scholar" {
		t.Fatalf("Name() = %q, want semantic_scholar", got)
	}
	caps := p.Capabilities()
	if !caps.Has(provider.CapSearch) {
		t.Fatalf("Capabilities() missing search: %v", caps)
	}
	for _, unwanted := range []provider.Capability{provider.CapExtract, provider.CapAnswer, provider.CapNewsTopic, provider.CapSocial} {
		if caps.Has(unwanted) {
			t.Fatalf("Capabilities() = %v, must not include %q", caps, unwanted)
		}
	}
	if got := p.AvailableKeys(); got != 2 {
		t.Fatalf("AvailableKeys() = %d, want 2", got)
	}
	if got := p.CircuitState(); got != "closed" {
		t.Fatalf("CircuitState() = %q, want closed", got)
	}

	keyless := semanticscholar.New(semanticscholar.Config{})
	if got := keyless.AvailableKeys(); got != 0 {
		t.Fatalf("keyless AvailableKeys() = %d, want 0", got)
	}
}

func TestSearchRequestAndMapping(t *testing.T) {
	t.Parallel()

	var (
		cap  requestCapture
		done = make(chan struct{})
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(done)
		cap.record(r)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"total":"4","offset":0,"next":null,"data":[`+
			`{"paperId":"p1","title":"Paper One","url":"https://papers.test/one","abstract":"Abstract one","tldr":{"text":"TLDR one"},"publicationDate":"2024-05-06","year":2024,"authors":[{"name":"Ada Lovelace"},{"name":"Grace Hopper"}],"externalIds":{"DOI":"10.1000/p1","ArXiv":"2401.00001"}},`+
			`{"paperId":"p2","title":"Paper Two","url":"","abstract":"","tldr":{"text":"TLDR two"},"year":2023,"authors":[]},`+
			`{"paperId":"p3","title":"Paper Three","url":"","abstract":"Abstract three","tldr":{"text":"TLDR ignored"},"publicationDate":"","year":2022,"authors":[{"name":"Solo Author"}],"externalIds":{"DOI":"10.1000/p3"}},`+
			`{"paperId":"","title":"Paper Four","url":"","abstract":"","tldr":{"text":""},"year":0,"authors":[]}`+
			`]}`)
	}))
	defer srv.Close()

	p := semanticscholar.New(semanticscholar.Config{
		APIKeys: []string{"test-key"},
		BaseURL: srv.URL + "/",
		Client:  srv.Client(),
	})
	out, err := p.Search(context.Background(), provider.SearchQuery{
		Query:      "quantum-hyphen terms",
		MaxResults: 42,
		FromDate:   "2024-01-02",
		ToDate:     "2025-03-04",
	})
	if err != nil {
		t.Fatalf("Search() error = %v", err)
	}
	<-done

	requests := cap.all()
	if len(requests) != 1 {
		t.Fatalf("request count = %d, want 1", len(requests))
	}
	got := requests[0]
	if got.method != http.MethodGet || got.path != "/graph/v1/paper/search" {
		t.Fatalf("request = %s %s, want GET /graph/v1/paper/search", got.method, got.path)
	}
	if got.query.Get("query") != "quantum-hyphen terms" {
		t.Fatalf("query = %q, want quantum-hyphen terms", got.query.Get("query"))
	}
	if got.query.Get("limit") != "42" {
		t.Fatalf("limit = %q, want 42", got.query.Get("limit"))
	}
	if got.query.Get("fields") != wantFields {
		t.Fatalf("fields = %q, want %q", got.query.Get("fields"), wantFields)
	}
	if got.query.Get("publicationDateOrYear") != "2024-01-02:2025-03-04" {
		t.Fatalf("publicationDateOrYear = %q, want 2024-01-02:2025-03-04", got.query.Get("publicationDateOrYear"))
	}
	if got.query.Has("offset") {
		t.Fatalf("query includes offset: %v", got.query)
	}
	if got.apiKey != "test-key" {
		t.Fatalf("x-api-key = %q, want test-key", got.apiKey)
	}
	if got.accept != "application/json" {
		t.Fatalf("Accept = %q, want application/json", got.accept)
	}

	if out.Answer != "" {
		t.Fatalf("Answer = %q, want empty", out.Answer)
	}
	if len(out.Results) != 4 {
		t.Fatalf("len(Results) = %d, want 4", len(out.Results))
	}
	wantResults := []provider.SearchResult{
		{
			Title:     "Paper One",
			URL:       "https://papers.test/one",
			Snippet:   "Abstract one",
			Published: "2024-05-06",
			Author:    "Ada Lovelace, Grace Hopper",
			Provider:  "semantic_scholar",
			Source:    "web",
		},
		{
			Title:     "Paper Two",
			URL:       "https://www.semanticscholar.org/paper/p2",
			Snippet:   "TLDR two",
			Published: "2023",
			Provider:  "semantic_scholar",
			Source:    "web",
		},
		{
			Title:     "Paper Three",
			URL:       "https://doi.org/10.1000/p3",
			Snippet:   "Abstract three",
			Published: "2022",
			Author:    "Solo Author",
			Provider:  "semantic_scholar",
			Source:    "web",
		},
		{
			Title:    "Paper Four",
			Provider: "semantic_scholar",
			Source:   "web",
		},
	}
	if !reflect.DeepEqual(out.Results, wantResults) {
		t.Fatalf("Results = %+v, want %+v", out.Results, wantResults)
	}
	wantCitations := []provider.Citation{
		{Title: "Paper One", URL: "https://papers.test/one"},
		{Title: "Paper Two", URL: "https://www.semanticscholar.org/paper/p2"},
		{Title: "Paper Three", URL: "https://doi.org/10.1000/p3"},
	}
	if !reflect.DeepEqual(out.Citations, wantCitations) {
		t.Fatalf("Citations = %+v, want %+v", out.Citations, wantCitations)
	}
}

func TestSearchQueryParameters(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		query      provider.SearchQuery
		wantLimit  string
		wantWindow string
	}{
		{
			name:      "default limit",
			query:     provider.SearchQuery{Query: "graph"},
			wantLimit: "10",
		},
		{
			name:      "negative limit uses default",
			query:     provider.SearchQuery{Query: "graph", MaxResults: -3},
			wantLimit: "10",
		},
		{
			name:      "upper clamp",
			query:     provider.SearchQuery{Query: "graph", MaxResults: 250},
			wantLimit: "100",
		},
		{
			name:       "from date only",
			query:      provider.SearchQuery{Query: "graph", FromDate: "2024-01-02"},
			wantLimit:  "10",
			wantWindow: "2024-01-02:",
		},
		{
			name:       "to date only",
			query:      provider.SearchQuery{Query: "graph", ToDate: "2024-12-31"},
			wantLimit:  "10",
			wantWindow: ":2024-12-31",
		},
		{
			name:       "both dates",
			query:      provider.SearchQuery{Query: "graph", FromDate: "2024-01-02", ToDate: "2024-12-31"},
			wantLimit:  "10",
			wantWindow: "2024-01-02:2024-12-31",
		},
		{
			name:      "invalid dates omitted",
			query:     provider.SearchQuery{Query: "graph", FromDate: "2024-13-40", ToDate: "not-a-date"},
			wantLimit: "10",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var (
				cap  requestCapture
				done = make(chan struct{})
			)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				defer close(done)
				cap.record(r)
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"data":[]}`)
			}))
			defer srv.Close()

			p := semanticscholar.New(semanticscholar.Config{
				APIKeys: []string{"key"},
				BaseURL: srv.URL,
				Client:  srv.Client(),
			})
			if _, err := p.Search(context.Background(), tt.query); err != nil {
				t.Fatalf("Search() error = %v", err)
			}
			<-done

			requests := cap.all()
			if len(requests) != 1 {
				t.Fatalf("request count = %d, want 1", len(requests))
			}
			got := requests[0].query
			if got.Get("limit") != tt.wantLimit {
				t.Fatalf("limit = %q, want %q", got.Get("limit"), tt.wantLimit)
			}
			if got.Get("fields") != wantFields {
				t.Fatalf("fields = %q, want %q", got.Get("fields"), wantFields)
			}
			if tt.wantWindow == "" {
				if got.Has("publicationDateOrYear") {
					t.Fatalf("publicationDateOrYear = %q, want omitted", got.Get("publicationDateOrYear"))
				}
			} else if got.Get("publicationDateOrYear") != tt.wantWindow {
				t.Fatalf("publicationDateOrYear = %q, want %q", got.Get("publicationDateOrYear"), tt.wantWindow)
			}
			if got.Has("offset") {
				t.Fatalf("query includes offset: %v", got)
			}
		})
	}
}

func TestKeylessDirectRequest(t *testing.T) {
	t.Parallel()
	var (
		cap  requestCapture
		done = make(chan struct{})
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(done)
		cap.record(r)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"data":[{"paperId":"p1","title":"Keyless Paper","url":"https://keyless.test/paper"}]}`)
	}))
	defer srv.Close()

	p := semanticscholar.New(semanticscholar.Config{
		BaseURL: srv.URL,
		Client:  srv.Client(),
	})
	if got := p.AvailableKeys(); got != 0 {
		t.Fatalf("AvailableKeys() = %d, want 0", got)
	}
	out, err := p.Search(context.Background(), provider.SearchQuery{Query: "keyless"})
	if err != nil {
		t.Fatalf("Search() error = %v", err)
	}
	<-done

	requests := cap.all()
	if len(requests) != 1 {
		t.Fatalf("request count = %d, want 1", len(requests))
	}
	if requests[0].hasKey || requests[0].apiKey != "" {
		t.Fatalf("keyless request carried x-api-key: hasKey=%v value=%q", requests[0].hasKey, requests[0].apiKey)
	}
	if len(out.Results) != 1 || out.Results[0].Title != "Keyless Paper" {
		t.Fatalf("Results = %+v, want Keyless Paper", out.Results)
	}
}

func TestKeyRotatesOnForbidden(t *testing.T) {
	t.Parallel()
	var (
		mu   sync.Mutex
		keys []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := r.Header.Get("x-api-key")
		mu.Lock()
		keys = append(keys, key)
		mu.Unlock()
		if key == "k1" {
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, `{"error":"invalid API key"}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"data":[{"paperId":"p1","title":"Second Key","url":"https://ok.test"}]}`)
	}))
	defer srv.Close()

	p := semanticscholar.New(semanticscholar.Config{
		APIKeys: []string{"k1", "k2"},
		BaseURL: srv.URL,
		Client:  srv.Client(),
	})
	out, err := p.Search(context.Background(), provider.SearchQuery{Query: "rotate"})
	if err != nil {
		t.Fatalf("Search() error = %v", err)
	}
	mu.Lock()
	gotKeys := append([]string(nil), keys...)
	mu.Unlock()
	if !reflect.DeepEqual(gotKeys, []string{"k1", "k2"}) {
		t.Fatalf("attempted keys = %v, want [k1 k2]", gotKeys)
	}
	if len(out.Results) != 1 || out.Results[0].Title != "Second Key" {
		t.Fatalf("Results = %+v, want Second Key", out.Results)
	}
}

func TestTerminalClientErrors(t *testing.T) {
	t.Parallel()
	for _, status := range []int{http.StatusBadRequest, http.StatusNotFound} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			t.Parallel()
			var (
				cap  requestCapture
				done = make(chan struct{})
			)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				defer close(done)
				cap.record(r)
				w.WriteHeader(status)
				_, _ = io.WriteString(w, `{"error":"rejected"}`)
			}))
			defer srv.Close()

			p := semanticscholar.New(semanticscholar.Config{
				APIKeys: []string{"k1", "k2"},
				BaseURL: srv.URL,
				Client:  srv.Client(),
			})
			_, err := p.Search(context.Background(), provider.SearchQuery{Query: "terminal"})
			<-done
			httpErr := httpErrorFrom(t, err)
			if httpErr.Status != status {
				t.Fatalf("HTTPError status = %d, want %d", httpErr.Status, status)
			}
			if httpErr.Retryable {
				t.Fatalf("HTTPError = %+v, want non-retryable", *httpErr)
			}
			if got := len(cap.all()); got != 1 {
				t.Fatalf("request count = %d, want 1 (terminal must not rotate)", got)
			}
		})
	}
}

func TestRateLimitHandling(t *testing.T) {
	t.Parallel()

	t.Run("keyed rotates to next key", func(t *testing.T) {
		t.Parallel()
		var (
			mu   sync.Mutex
			keys []string
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			key := r.Header.Get("x-api-key")
			mu.Lock()
			keys = append(keys, key)
			mu.Unlock()
			if key == "k1" {
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = io.WriteString(w, `{"error":"rate limited"}`)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"data":[{"paperId":"p1","title":"After Limit","url":"https://ok.test"}]}`)
		}))
		defer srv.Close()

		p := semanticscholar.New(semanticscholar.Config{
			APIKeys: []string{"k1", "k2"},
			BaseURL: srv.URL,
			Client:  srv.Client(),
		})
		out, err := p.Search(context.Background(), provider.SearchQuery{Query: "limit"})
		if err != nil {
			t.Fatalf("Search() error = %v", err)
		}
		mu.Lock()
		gotKeys := append([]string(nil), keys...)
		mu.Unlock()
		if !reflect.DeepEqual(gotKeys, []string{"k1", "k2"}) {
			t.Fatalf("attempted keys = %v, want [k1 k2]", gotKeys)
		}
		if len(out.Results) != 1 || out.Results[0].Title != "After Limit" {
			t.Fatalf("Results = %+v, want After Limit", out.Results)
		}
	})

	t.Run("keyed returns retryable cooldown", func(t *testing.T) {
		t.Parallel()
		var (
			cap  requestCapture
			done = make(chan struct{})
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			defer close(done)
			cap.record(r)
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, `{"error":"rate limited"}`)
		}))
		defer srv.Close()

		p := semanticscholar.New(semanticscholar.Config{
			APIKeys: []string{"k1"},
			BaseURL: srv.URL,
			Client:  srv.Client(),
		})
		_, err := p.Search(context.Background(), provider.SearchQuery{Query: "limit"})
		<-done
		httpErr := httpErrorFrom(t, err)
		if httpErr.Status != http.StatusTooManyRequests || !httpErr.Retryable || httpErr.RetryAfter != time.Second {
			t.Fatalf("HTTPError = %+v, want retryable 429 with 1s cooldown", *httpErr)
		}
		if got := len(cap.all()); got != 1 {
			t.Fatalf("request count = %d, want 1", got)
		}
	})

	t.Run("keyless returns retryable cooldown", func(t *testing.T) {
		t.Parallel()
		var (
			cap  requestCapture
			done = make(chan struct{})
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			defer close(done)
			cap.record(r)
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, `{"error":"rate limited"}`)
		}))
		defer srv.Close()

		p := semanticscholar.New(semanticscholar.Config{
			BaseURL: srv.URL,
			Client:  srv.Client(),
		})
		_, err := p.Search(context.Background(), provider.SearchQuery{Query: "limit"})
		<-done
		httpErr := httpErrorFrom(t, err)
		if httpErr.Status != http.StatusTooManyRequests || !httpErr.Retryable || httpErr.RetryAfter != time.Second {
			t.Fatalf("HTTPError = %+v, want retryable 429 with 1s cooldown", *httpErr)
		}
		if got := len(cap.all()); got != 1 {
			t.Fatalf("request count = %d, want 1 (keyless direct must not retry)", got)
		}
	})
}

func TestServerErrorRetries(t *testing.T) {
	t.Parallel()

	t.Run("rotates to next key after 500", func(t *testing.T) {
		t.Parallel()
		var (
			mu   sync.Mutex
			keys []string
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			key := r.Header.Get("x-api-key")
			mu.Lock()
			keys = append(keys, key)
			mu.Unlock()
			if key == "k1" {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = io.WriteString(w, `{"error":"upstream"}`)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"data":[{"paperId":"p1","title":"Recovered","url":"https://ok.test"}]}`)
		}))
		defer srv.Close()

		p := semanticscholar.New(semanticscholar.Config{
			APIKeys: []string{"k1", "k2"},
			BaseURL: srv.URL,
			Client:  srv.Client(),
		})
		out, err := p.Search(context.Background(), provider.SearchQuery{Query: "retry"})
		if err != nil {
			t.Fatalf("Search() error = %v", err)
		}
		mu.Lock()
		gotKeys := append([]string(nil), keys...)
		mu.Unlock()
		if !reflect.DeepEqual(gotKeys, []string{"k1", "k2"}) {
			t.Fatalf("attempted keys = %v, want [k1 k2]", gotKeys)
		}
		if len(out.Results) != 1 || out.Results[0].Title != "Recovered" {
			t.Fatalf("Results = %+v, want Recovered", out.Results)
		}
	})

	t.Run("caps attempts and returns retryable 5xx", func(t *testing.T) {
		t.Parallel()
		var cap requestCapture
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			cap.record(r)
			w.WriteHeader(http.StatusBadGateway)
			_, _ = io.WriteString(w, `{"error":"upstream down"}`)
		}))
		defer srv.Close()

		p := semanticscholar.New(semanticscholar.Config{
			APIKeys: []string{"k1", "k2", "k3", "k4"},
			BaseURL: srv.URL,
			Client:  srv.Client(),
		})
		_, err := p.Search(context.Background(), provider.SearchQuery{Query: "retry"})
		httpErr := httpErrorFrom(t, err)
		if httpErr.Status != http.StatusBadGateway || !httpErr.Retryable {
			t.Fatalf("HTTPError = %+v, want retryable 502", *httpErr)
		}
		if got := len(cap.all()); got != 3 {
			t.Fatalf("request count = %d, want 3 (MaxAttempts)", got)
		}
	})

	t.Run("keyless returns retryable 5xx without retry", func(t *testing.T) {
		t.Parallel()
		var (
			cap  requestCapture
			done = make(chan struct{})
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			defer close(done)
			cap.record(r)
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, `{"error":"busy"}`)
		}))
		defer srv.Close()

		p := semanticscholar.New(semanticscholar.Config{
			BaseURL: srv.URL,
			Client:  srv.Client(),
		})
		_, err := p.Search(context.Background(), provider.SearchQuery{Query: "retry"})
		<-done
		httpErr := httpErrorFrom(t, err)
		if httpErr.Status != http.StatusServiceUnavailable || !httpErr.Retryable {
			t.Fatalf("HTTPError = %+v, want retryable 503", *httpErr)
		}
		if got := len(cap.all()); got != 1 {
			t.Fatalf("request count = %d, want 1 (keyless direct must not retry)", got)
		}
	})
}

package linkup_test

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
	"github.com/jveko/trellis/internal/provider/linkup"
)

type searchRequestBody struct {
	Q                      string   `json:"q"`
	Depth                  string   `json:"depth"`
	OutputType             string   `json:"outputType"`
	IncludeInlineCitations *bool    `json:"includeInlineCitations"`
	MaxResults             int      `json:"maxResults"`
	IncludeDomains         []string `json:"includeDomains"`
	ExcludeDomains         []string `json:"excludeDomains"`
	FromDate               string   `json:"fromDate"`
	ToDate                 string   `json:"toDate"`
	IncludeImages          *bool    `json:"includeImages"`
}

type fetchRequestBody struct {
	URL               string `json:"url"`
	Mode              string `json:"mode"`
	RenderJS          *bool  `json:"renderJs"`
	IncludeRawContent *bool  `json:"includeRawContent"`
}

func TestStatusAndCapabilities(t *testing.T) {
	t.Parallel()
	p := linkup.New(linkup.Config{APIKeys: []string{"k1", "k2"}})
	if p.Name() != "linkup" {
		t.Fatalf("Name() = %q, want linkup", p.Name())
	}
	caps := p.Capabilities()
	if len(caps) != 2 || !caps.Has(provider.CapSearch) || !caps.Has(provider.CapExtract) {
		t.Fatalf("Capabilities() = %v, want search and extract only", caps)
	}
	if got := p.AvailableKeys(); got != 2 {
		t.Fatalf("AvailableKeys() = %d, want 2", got)
	}
	if got := p.CircuitState(); got != "closed" {
		t.Fatalf("CircuitState() = %q, want closed", got)
	}
}

func TestSearchResultsRequestAndMapping(t *testing.T) {
	t.Parallel()

	t.Run("request shape and include content", func(t *testing.T) {
		t.Parallel()
		var (
			gotMethod string
			gotPath   string
			gotAuth   string
			gotCT     string
			gotAccept string
			gotBody   searchRequestBody
			rawBody   []byte
			done      = make(chan struct{})
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			defer close(done)
			gotMethod = r.Method
			gotPath = r.URL.Path
			gotAuth = r.Header.Get("Authorization")
			gotCT = r.Header.Get("Content-Type")
			gotAccept = r.Header.Get("Accept")
			data, err := io.ReadAll(r.Body)
			if err != nil {
				t.Errorf("read body: %v", err)
			} else if err := json.Unmarshal(data, &gotBody); err != nil {
				t.Errorf("decode body: %v", err)
			}
			rawBody = append([]byte(nil), data...)
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"answer":"ignored","sources":[{"name":"Ignored","url":"https://ignored.test","snippet":"ignored"}],"results":[`+
				`{"type":"text","name":"One","url":"https://one.test","content":"content one","publishedAt":"2026-01-02"},`+
				`{"type":"image","name":"Img","url":"https://img.test"},`+
				`{"type":"text","name":"Two","url":"https://two.test","content":"content two"},`+
				`{"type":"text","name":"NoURL","url":"","content":"no url"}]}`)
		}))
		defer srv.Close()

		p := linkup.New(linkup.Config{
			APIKeys: []string{"linkup-key"},
			BaseURL: srv.URL + "/",
			Client:  srv.Client(),
		})
		out, err := p.Search(context.Background(), provider.SearchQuery{
			Query:          "golang concurrency",
			MaxResults:     5,
			SearchDepth:    "deep",
			IncludeContent: true,
			IncludeDomains: []string{"go.dev"},
			ExcludeDomains: []string{"spam.test"},
			FromDate:       "2026-01-01",
			ToDate:         "2026-02-01",
		})
		if err != nil {
			t.Fatalf("Search() error = %v", err)
		}
		<-done
		if gotMethod != http.MethodPost || gotPath != "/v1/search" {
			t.Fatalf("request = %s %s, want POST /v1/search", gotMethod, gotPath)
		}
		if gotAuth != "Bearer linkup-key" {
			t.Fatalf("Authorization = %q, want Bearer linkup-key", gotAuth)
		}
		if gotCT != "application/json" || gotAccept != "application/json" {
			t.Fatalf("headers Content-Type=%q Accept=%q", gotCT, gotAccept)
		}
		if gotBody.Q != "golang concurrency" || gotBody.Depth != "deep" || gotBody.OutputType != "searchResults" ||
			gotBody.MaxResults != 5 ||
			!reflect.DeepEqual(gotBody.IncludeDomains, []string{"go.dev"}) ||
			!reflect.DeepEqual(gotBody.ExcludeDomains, []string{"spam.test"}) ||
			gotBody.FromDate != "2026-01-01" || gotBody.ToDate != "2026-02-01" {
			t.Fatalf("request body = %+v", gotBody)
		}
		if gotBody.IncludeInlineCitations != nil {
			t.Fatalf("includeInlineCitations = %v, want omitted for searchResults", *gotBody.IncludeInlineCitations)
		}
		if gotBody.IncludeImages == nil || *gotBody.IncludeImages {
			t.Fatalf("includeImages = %v, want explicit false", gotBody.IncludeImages)
		}
		raw := string(rawBody)
		if strings.Contains(raw, "maxTokensPerSnippet") {
			t.Fatalf("raw body = %s, must omit maxTokensPerSnippet", rawBody)
		}
		if len(out.Results) != 3 {
			t.Fatalf("len(Results) = %d, want 3 text results", len(out.Results))
		}
		wantResults := []provider.SearchResult{
			{Title: "One", URL: "https://one.test", Snippet: "content one", Content: "content one", Published: "2026-01-02", Provider: "linkup", Source: "web"},
			{Title: "Two", URL: "https://two.test", Snippet: "content two", Content: "content two", Provider: "linkup", Source: "web"},
			{Title: "NoURL", URL: "", Snippet: "no url", Content: "no url", Provider: "linkup", Source: "web"},
		}
		for i, want := range wantResults {
			if !reflect.DeepEqual(out.Results[i], want) {
				t.Fatalf("result[%d] = %+v, want %+v", i, out.Results[i], want)
			}
		}
		wantCitations := []provider.Citation{
			{Title: "One", URL: "https://one.test"},
			{Title: "Two", URL: "https://two.test"},
		}
		if !reflect.DeepEqual(out.Citations, wantCitations) {
			t.Fatalf("Citations = %+v, want %+v", out.Citations, wantCitations)
		}
		if out.Answer != "" {
			t.Fatalf("Answer = %q, want empty for searchResults", out.Answer)
		}
	})

	t.Run("include content false keeps snippet only", func(t *testing.T) {
		t.Parallel()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"results":[{"type":"text","name":"T","url":"https://t.test","content":"snippet only"}]}`)
		}))
		defer srv.Close()

		p := linkup.New(linkup.Config{APIKeys: []string{"linkup-key"}, BaseURL: srv.URL, Client: srv.Client()})
		out, err := p.Search(context.Background(), provider.SearchQuery{Query: "q"})
		if err != nil {
			t.Fatalf("Search() error = %v", err)
		}
		if len(out.Results) != 1 {
			t.Fatalf("len(Results) = %d, want 1", len(out.Results))
		}
		if out.Results[0].Snippet != "snippet only" || out.Results[0].Content != "" {
			t.Fatalf("result = %+v, want snippet only with empty content", out.Results[0])
		}
	})

	t.Run("sourced answer mapping", func(t *testing.T) {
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
			_, _ = io.WriteString(w, `{"answer":"Final answer [1]","sources":[`+
				`{"name":"S1","url":"https://s1.test","snippet":"snip one","publishedAt":"2026-03-04"},`+
				`{"name":"S2","url":"https://s2.test","snippet":"snip two"},`+
				`{"name":"NoURL","url":"","snippet":"no url"}]}`)
		}))
		defer srv.Close()

		p := linkup.New(linkup.Config{APIKeys: []string{"linkup-key"}, BaseURL: srv.URL, Client: srv.Client()})
		out, err := p.Search(context.Background(), provider.SearchQuery{
			Query:         "what happened",
			IncludeAnswer: true,
		})
		if err != nil {
			t.Fatalf("Search() error = %v", err)
		}
		<-done
		if gotBody.OutputType != "sourcedAnswer" {
			t.Fatalf("outputType = %q, want sourcedAnswer", gotBody.OutputType)
		}
		if gotBody.IncludeInlineCitations == nil || !*gotBody.IncludeInlineCitations {
			t.Fatalf("includeInlineCitations = %v, want true", gotBody.IncludeInlineCitations)
		}
		if !strings.Contains(string(rawBody), `"includeInlineCitations":true`) {
			t.Fatalf("raw body = %s, want includeInlineCitations true", rawBody)
		}
		if out.Answer != "Final answer [1]" {
			t.Fatalf("Answer = %q, want Final answer [1]", out.Answer)
		}
		if len(out.Results) != 3 {
			t.Fatalf("len(Results) = %d, want 3 sources", len(out.Results))
		}
		wantResults := []provider.SearchResult{
			{Title: "S1", URL: "https://s1.test", Snippet: "snip one", Content: "snip one", Published: "2026-03-04", Provider: "linkup", Source: "web"},
			{Title: "S2", URL: "https://s2.test", Snippet: "snip two", Content: "snip two", Provider: "linkup", Source: "web"},
			{Title: "NoURL", URL: "", Snippet: "no url", Content: "no url", Provider: "linkup", Source: "web"},
		}
		for i, want := range wantResults {
			if !reflect.DeepEqual(out.Results[i], want) {
				t.Fatalf("result[%d] = %+v, want %+v", i, out.Results[i], want)
			}
		}
		wantCitations := []provider.Citation{
			{Title: "S1", URL: "https://s1.test"},
			{Title: "S2", URL: "https://s2.test"},
		}
		if !reflect.DeepEqual(out.Citations, wantCitations) {
			t.Fatalf("Citations = %+v, want %+v", out.Citations, wantCitations)
		}
	})
}

func TestSearchDepthMapping(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name        string
		searchDepth string
		strategy    string
		wantDepth   string
	}{
		{name: "deep", searchDepth: "deep", wantDepth: "deep"},
		{name: "fast", searchDepth: "fast", wantDepth: "fast"},
		{name: "flash", searchDepth: "flash", wantDepth: "flash"},
		{name: "standard", searchDepth: "standard", wantDepth: "standard"},
		{name: "explicit depth wins over fast strategy", searchDepth: "flash", strategy: "fast", wantDepth: "flash"},
		{name: "fast strategy fallback", strategy: "fast", wantDepth: "fast"},
		{name: "default standard", wantDepth: "standard"},
		{name: "invalid depth defaults to standard", searchDepth: "turbo", wantDepth: "standard"},
		{name: "structured depth rejected", searchDepth: "structured", wantDepth: "standard"},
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
				data, err := io.ReadAll(r.Body)
				if err != nil {
					t.Errorf("read body: %v", err)
				} else if err := json.Unmarshal(data, &gotBody); err != nil {
					t.Errorf("decode body: %v", err)
				}
				_, _ = io.WriteString(w, `{"results":[]}`)
			}))
			defer srv.Close()

			p := linkup.New(linkup.Config{APIKeys: []string{"linkup-key"}, BaseURL: srv.URL, Client: srv.Client()})
			if _, err := p.Search(context.Background(), provider.SearchQuery{
				Query:       "q",
				SearchDepth: tc.searchDepth,
				Strategy:    tc.strategy,
			}); err != nil {
				t.Fatalf("Search() error = %v", err)
			}
			<-done
			if gotBody.Depth != tc.wantDepth {
				t.Fatalf("depth = %q, want %q", gotBody.Depth, tc.wantDepth)
			}
		})
	}
}

func TestSearchMaxResultsClamping(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		maxInput int
		want     int
	}{
		{name: "negative defaults to 10", maxInput: -5, want: 10},
		{name: "zero defaults to 10", maxInput: 0, want: 10},
		{name: "minimum preserved", maxInput: 1, want: 1},
		{name: "explicit 10", maxInput: 10, want: 10},
		{name: "maximum preserved", maxInput: 20, want: 20},
		{name: "above max clamps to 20", maxInput: 21, want: 20},
		{name: "far above max clamps to 20", maxInput: 100, want: 20},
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
				data, err := io.ReadAll(r.Body)
				if err != nil {
					t.Errorf("read body: %v", err)
				} else if err := json.Unmarshal(data, &gotBody); err != nil {
					t.Errorf("decode body: %v", err)
				}
				_, _ = io.WriteString(w, `{"results":[]}`)
			}))
			defer srv.Close()

			p := linkup.New(linkup.Config{APIKeys: []string{"linkup-key"}, BaseURL: srv.URL, Client: srv.Client()})
			if _, err := p.Search(context.Background(), provider.SearchQuery{Query: "q", MaxResults: tc.maxInput}); err != nil {
				t.Fatalf("Search() error = %v", err)
			}
			<-done
			if gotBody.MaxResults != tc.want {
				t.Fatalf("maxResults = %d, want %d", gotBody.MaxResults, tc.want)
			}
		})
	}
}

func TestSearchOptionalFields(t *testing.T) {
	t.Parallel()
	domains := make([]string, 150)
	for i := range domains {
		domains[i] = string(rune('a'+i%26)) + ".test"
	}
	domains[0] = "first.test"
	domains[99] = "hundredth.test"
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
		_, _ = io.WriteString(w, `{"results":[]}`)
	}))
	defer srv.Close()

	p := linkup.New(linkup.Config{APIKeys: []string{"linkup-key"}, BaseURL: srv.URL, Client: srv.Client()})
	if _, err := p.Search(context.Background(), provider.SearchQuery{
		Query:          "q",
		IncludeDomains: domains,
		ExcludeDomains: []string{"spam.test", "bad.test"},
	}); err != nil {
		t.Fatalf("Search() error = %v", err)
	}
	<-done
	if len(gotBody.IncludeDomains) != 100 {
		t.Fatalf("len(includeDomains) = %d, want 100", len(gotBody.IncludeDomains))
	}
	if gotBody.IncludeDomains[0] != "first.test" || gotBody.IncludeDomains[99] != "hundredth.test" {
		t.Fatalf("includeDomains = %v..., want first 100 preserved", gotBody.IncludeDomains[:2])
	}
	if !reflect.DeepEqual(gotBody.ExcludeDomains, []string{"spam.test", "bad.test"}) {
		t.Fatalf("excludeDomains = %v, want preserved", gotBody.ExcludeDomains)
	}
	if gotBody.IncludeImages == nil || *gotBody.IncludeImages {
		t.Fatalf("includeImages = %v, want explicit false", gotBody.IncludeImages)
	}
	raw := string(rawBody)
	if strings.Contains(raw, "maxTokensPerSnippet") {
		t.Fatalf("raw body = %s, must omit maxTokensPerSnippet", rawBody)
	}
	if strings.Contains(raw, "includeInlineCitations") {
		t.Fatalf("raw body = %s, must omit includeInlineCitations when false", rawBody)
	}
}

func TestSearchDateValidation(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		from     string
		to       string
		wantFrom string
		wantTo   string
	}{
		{name: "valid range", from: "2026-01-01", to: "2026-02-01", wantFrom: "2026-01-01", wantTo: "2026-02-01"},
		{name: "trimmed valid range", from: " 2026-01-01 ", to: "\t2026-02-01\n", wantFrom: "2026-01-01", wantTo: "2026-02-01"},
		{name: "from only", from: "2026-01-01", wantFrom: "2026-01-01"},
		{name: "to only", to: "2026-02-01", wantTo: "2026-02-01"},
		{name: "invalid dates omitted", from: "2026-13-40", to: "not-a-date"},
		{name: "invalid from keeps valid to", from: "nope", to: "2026-02-01", wantTo: "2026-02-01"},
		{name: "equal dates omit both", from: "2026-02-01", to: "2026-02-01"},
		{name: "from after to omits both", from: "2026-03-01", to: "2026-02-01"},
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
				_, _ = io.WriteString(w, `{"results":[]}`)
			}))
			defer srv.Close()

			p := linkup.New(linkup.Config{APIKeys: []string{"linkup-key"}, BaseURL: srv.URL, Client: srv.Client()})
			if _, err := p.Search(context.Background(), provider.SearchQuery{
				Query:    "q",
				FromDate: tc.from,
				ToDate:   tc.to,
			}); err != nil {
				t.Fatalf("Search() error = %v", err)
			}
			<-done
			if gotBody.FromDate != tc.wantFrom || gotBody.ToDate != tc.wantTo {
				t.Fatalf("fromDate=%q toDate=%q, want %q/%q", gotBody.FromDate, gotBody.ToDate, tc.wantFrom, tc.wantTo)
			}
			raw := string(rawBody)
			if tc.wantFrom == "" && strings.Contains(raw, `"fromDate"`) {
				t.Fatalf("raw body = %s, must omit fromDate", rawBody)
			}
			if tc.wantFrom != "" && !strings.Contains(raw, `"fromDate":"`+tc.wantFrom+`"`) {
				t.Fatalf("raw body = %s, want fromDate %q", rawBody, tc.wantFrom)
			}
			if tc.wantTo == "" && strings.Contains(raw, `"toDate"`) {
				t.Fatalf("raw body = %s, must omit toDate", rawBody)
			}
			if tc.wantTo != "" && !strings.Contains(raw, `"toDate":"`+tc.wantTo+`"`) {
				t.Fatalf("raw body = %s, want toDate %q", rawBody, tc.wantTo)
			}
		})
	}
}

func TestSearchKeyFailover(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		status int
		body   string
	}{
		{
			name:   "401 rotates keys",
			status: http.StatusUnauthorized,
			body:   `{"statusCode":401,"error":{"code":"UNAUTHORIZED","message":"invalid key","details":[]}}`,
		},
		{
			name:   "402 exhausts key",
			status: http.StatusPaymentRequired,
			body:   `{"statusCode":402,"error":{"code":"X402_PAYMENT_REQUIRED","message":"payment required","details":[]}}`,
		},
		{
			name:   "429 exhausts key",
			status: http.StatusTooManyRequests,
			body:   `{"statusCode":429,"error":{"code":"RATE_LIMITED","message":"rate limited","details":[]}}`,
		},
		{
			name:   "500 rotates keys",
			status: http.StatusInternalServerError,
			body:   `{"statusCode":500,"error":{"code":"INTERNAL","message":"server error","details":[]}}`,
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
				n := len(auths)
				mu.Unlock()
				if n == 1 {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(tc.status)
					_, _ = io.WriteString(w, tc.body)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"results":[{"type":"text","name":"T","url":"https://t.test","content":"ok"}]}`)
			}))
			defer srv.Close()

			p := linkup.New(linkup.Config{
				APIKeys: []string{"linkup-first", "linkup-second"},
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
			want := []string{"Bearer linkup-first", "Bearer linkup-second"}
			if !reflect.DeepEqual(gotAuths, want) {
				t.Fatalf("Authorization sequence = %v, want %v", gotAuths, want)
			}
			if got := p.AvailableKeys(); got != 1 {
				t.Fatalf("AvailableKeys() = %d, want 1 after first key penalty", got)
			}
		})
	}
}

func TestSearch429DefaultCooldown(t *testing.T) {
	t.Parallel()
	body := `{"statusCode":429,"error":{"code":"RATE_LIMITED","message":"rate limited","details":[]}}`
	var (
		mu       sync.Mutex
		requests int
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests++
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("x-ratelimit-reset", "30")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, body)
	}))
	defer srv.Close()

	p := linkup.New(linkup.Config{APIKeys: []string{"linkup-key"}, BaseURL: srv.URL, Client: srv.Client()})
	_, err := p.Search(context.Background(), provider.SearchQuery{Query: "q"})
	var httpErr *provider.HTTPError
	if !errors.As(err, &httpErr) {
		t.Fatalf("error = %v, want *provider.HTTPError", err)
	}
	if httpErr.Provider != "linkup" || httpErr.Status != http.StatusTooManyRequests ||
		!httpErr.Retryable || httpErr.RetryAfter != time.Second || httpErr.Body != body {
		t.Fatalf("HTTPError = %+v, want retryable linkup 429 with 1s default cooldown", *httpErr)
	}
	mu.Lock()
	gotRequests := requests
	mu.Unlock()
	if gotRequests != 1 {
		t.Fatalf("requests = %d, want 1", gotRequests)
	}
	if got := p.AvailableKeys(); got != 0 {
		t.Fatalf("AvailableKeys() = %d, want 0 while cooling down", got)
	}
}

func TestExtractRequestAndMapping(t *testing.T) {
	t.Parallel()
	var (
		gotMethod string
		gotPath   string
		gotAuth   string
		gotCT     string
		gotAccept string
		gotBody   fetchRequestBody
		rawBody   []byte
		done      = make(chan struct{})
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(done)
		gotMethod = r.Method
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		gotCT = r.Header.Get("Content-Type")
		gotAccept = r.Header.Get("Accept")
		data, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read body: %v", err)
		} else if err := json.Unmarshal(data, &gotBody); err != nil {
			t.Errorf("decode body: %v", err)
		}
		rawBody = append([]byte(nil), data...)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"markdown":"# Title\n\nBody","favicon":"https://example.com/favicon.ico",`+
			`"contentType":"text/html","rawContent":"<html></html>","data":{},"images":[]}`)
	}))
	defer srv.Close()

	p := linkup.New(linkup.Config{APIKeys: []string{"linkup-key"}, BaseURL: srv.URL + "/", Client: srv.Client()})
	res, err := p.Extract(context.Background(), provider.ExtractQuery{
		URL:             "https://example.com/page",
		Formats:         []string{"html", "json"},
		OnlyMainContent: true,
		ForceFresh:      true,
	})
	if err != nil {
		t.Fatalf("Extract() error = %v", err)
	}
	<-done
	if gotMethod != http.MethodPost || gotPath != "/v1/fetch" {
		t.Fatalf("request = %s %s, want POST /v1/fetch", gotMethod, gotPath)
	}
	if gotAuth != "Bearer linkup-key" {
		t.Fatalf("Authorization = %q, want Bearer linkup-key", gotAuth)
	}
	if gotCT != "application/json" || gotAccept != "application/json" {
		t.Fatalf("headers Content-Type=%q Accept=%q", gotCT, gotAccept)
	}
	if gotBody.URL != "https://example.com/page" || gotBody.Mode != "standard" {
		t.Fatalf("request body = %+v", gotBody)
	}
	if gotBody.RenderJS == nil || !*gotBody.RenderJS {
		t.Fatalf("renderJs = %v, want explicit true", gotBody.RenderJS)
	}
	if gotBody.IncludeRawContent == nil || *gotBody.IncludeRawContent {
		t.Fatalf("includeRawContent = %v, want explicit false", gotBody.IncludeRawContent)
	}
	raw := string(rawBody)
	for _, forbidden := range []string{"onlyMainContent", "forceFresh", "formats"} {
		if strings.Contains(raw, forbidden) {
			t.Fatalf("raw body = %s, must not send %q", rawBody, forbidden)
		}
	}
	want := provider.ExtractResult{
		URL:      "https://example.com/page",
		Content:  "# Title\n\nBody",
		Provider: "linkup",
	}
	if !reflect.DeepEqual(res, want) {
		t.Fatalf("Extract() = %+v, want %+v", res, want)
	}
}

func TestExtractTruncation(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name          string
		maxChars      int
		markdown      string
		wantContent   string
		wantTruncated bool
	}{
		{
			name:          "default 8000 truncates",
			maxChars:      0,
			markdown:      strings.Repeat("a", 8005),
			wantContent:   strings.Repeat("a", 8000),
			wantTruncated: true,
		},
		{
			name:          "explicit max chars truncates",
			maxChars:      5,
			markdown:      "abcdefgh",
			wantContent:   "abcde",
			wantTruncated: true,
		},
		{
			name:          "explicit max chars no truncation",
			maxChars:      20,
			markdown:      "short",
			wantContent:   "short",
			wantTruncated: false,
		},
		{
			name:          "unicode truncates by rune",
			maxChars:      3,
			markdown:      "héllo",
			wantContent:   "hél",
			wantTruncated: true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			payload, err := json.Marshal(map[string]string{"markdown": tc.markdown})
			if err != nil {
				t.Fatalf("marshal response: %v", err)
			}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write(payload)
			}))
			defer srv.Close()

			p := linkup.New(linkup.Config{APIKeys: []string{"linkup-key"}, BaseURL: srv.URL, Client: srv.Client()})
			res, err := p.Extract(context.Background(), provider.ExtractQuery{
				URL:      "https://example.com/long",
				MaxChars: tc.maxChars,
			})
			if err != nil {
				t.Fatalf("Extract() error = %v", err)
			}
			if res.Content != tc.wantContent || res.Truncated != tc.wantTruncated {
				t.Fatalf("Content len=%d Truncated=%v, want len=%d Truncated=%v",
					len(res.Content), res.Truncated, len(tc.wantContent), tc.wantTruncated)
			}
			if res.URL != "https://example.com/long" || res.Title != "" || res.Provider != "linkup" {
				t.Fatalf("Extract() = %+v, want URL/title/provider mapping", res)
			}
		})
	}
}

func TestExtractEmptyContent(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		response string
	}{
		{name: "empty markdown", response: `{"markdown":""}`},
		{name: "whitespace markdown", response: `{"markdown":"  \n\t "}`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, tc.response)
			}))
			defer srv.Close()

			p := linkup.New(linkup.Config{APIKeys: []string{"linkup-key"}, BaseURL: srv.URL, Client: srv.Client()})
			res, err := p.Extract(context.Background(), provider.ExtractQuery{URL: "https://example.com/page"})
			var httpErr *provider.HTTPError
			if !errors.As(err, &httpErr) {
				t.Fatalf("error = %v, want *provider.HTTPError", err)
			}
			if httpErr.Provider != "linkup" || httpErr.Status != 0 || httpErr.Retryable || httpErr.Body != "empty content" {
				t.Fatalf("HTTPError = %+v, want linkup empty content", *httpErr)
			}
			if res.Content != "" {
				t.Fatalf("Content = %q on failure, want empty", res.Content)
			}
			if got := p.AvailableKeys(); got != 1 {
				t.Fatalf("AvailableKeys() = %d, want 1 (empty content must not penalize key)", got)
			}
		})
	}
}

func TestExtractTimeoutStopsWithoutRotation(t *testing.T) {
	t.Parallel()
	var (
		mu    sync.Mutex
		auths []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		auths = append(auths, r.Header.Get("Authorization"))
		mu.Unlock()
		w.WriteHeader(http.StatusRequestTimeout)
		_, _ = io.WriteString(w, `{"statusCode":408,"error":{"code":"TIMEOUT","message":"timed out","details":[]}}`)
	}))
	defer srv.Close()

	p := linkup.New(linkup.Config{
		APIKeys: []string{"linkup-first", "linkup-second"},
		BaseURL: srv.URL,
		Client:  srv.Client(),
	})
	_, err := p.Extract(context.Background(), provider.ExtractQuery{URL: "https://example.com/page"})
	var httpErr *provider.HTTPError
	if !errors.As(err, &httpErr) {
		t.Fatalf("error = %v, want *provider.HTTPError", err)
	}
	if httpErr.Provider != "linkup" || httpErr.Status != http.StatusRequestTimeout || httpErr.Retryable {
		t.Fatalf("HTTPError = %+v, want non-retryable linkup 408", *httpErr)
	}
	mu.Lock()
	gotAuths := append([]string(nil), auths...)
	mu.Unlock()
	if !reflect.DeepEqual(gotAuths, []string{"Bearer linkup-first"}) {
		t.Fatalf("Authorization sequence = %v, want single first-key request", gotAuths)
	}
}

func TestExtractKeyFailover401(t *testing.T) {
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
		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"statusCode":401,"error":{"code":"UNAUTHORIZED","message":"invalid key","details":[]}}`)
			return
		}
		_, _ = io.WriteString(w, `{"markdown":"ok"}`)
	}))
	defer srv.Close()

	p := linkup.New(linkup.Config{
		APIKeys: []string{"linkup-first", "linkup-second"},
		BaseURL: srv.URL,
		Client:  srv.Client(),
	})
	res, err := p.Extract(context.Background(), provider.ExtractQuery{URL: "https://example.com/page"})
	if err != nil {
		t.Fatalf("Extract() error = %v", err)
	}
	if res.Content != "ok" {
		t.Fatalf("Content = %q, want ok", res.Content)
	}
	mu.Lock()
	gotAuths := append([]string(nil), auths...)
	mu.Unlock()
	want := []string{"Bearer linkup-first", "Bearer linkup-second"}
	if !reflect.DeepEqual(gotAuths, want) {
		t.Fatalf("Authorization sequence = %v, want %v", gotAuths, want)
	}
}

func TestForbiddenTerminalNoKeyRotation(t *testing.T) {
	t.Parallel()
	body := `{"statusCode":403,"error":{"code":"FORBIDDEN","message":"forbidden","details":[]}}`
	tests := []struct {
		name string
		call func(*linkup.Provider) error
	}{
		{
			name: "search",
			call: func(p *linkup.Provider) error {
				_, err := p.Search(context.Background(), provider.SearchQuery{Query: "q"})
				return err
			},
		},
		{
			name: "extract",
			call: func(p *linkup.Provider) error {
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
				auths    []string
				requests int
			)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				auths = append(auths, r.Header.Get("Authorization"))
				requests++
				mu.Unlock()
				w.WriteHeader(http.StatusForbidden)
				_, _ = io.WriteString(w, body)
			}))
			defer srv.Close()

			p := linkup.New(linkup.Config{
				APIKeys: []string{"linkup-first", "linkup-second"},
				BaseURL: srv.URL,
				Client:  srv.Client(),
			})
			err := tc.call(p)
			var httpErr *provider.HTTPError
			if !errors.As(err, &httpErr) {
				t.Fatalf("error = %v, want *provider.HTTPError", err)
			}
			if httpErr.Provider != "linkup" || httpErr.Status != http.StatusForbidden ||
				httpErr.Retryable || httpErr.Body != body {
				t.Fatalf("HTTPError = %+v, want non-retryable linkup 403", *httpErr)
			}
			mu.Lock()
			gotAuths := append([]string(nil), auths...)
			gotRequests := requests
			mu.Unlock()
			if gotRequests != 1 || !reflect.DeepEqual(gotAuths, []string{"Bearer linkup-first"}) {
				t.Fatalf("requests = %d auths = %v, want single first-key request", gotRequests, gotAuths)
			}
			if got := p.AvailableKeys(); got != 2 {
				t.Fatalf("AvailableKeys() = %d, want 2 (403 must not penalize keys)", got)
			}
		})
	}
}

func TestSearchErrorEnvelopeHandling(t *testing.T) {
	t.Parallel()
	validationBody := `{"statusCode":400,"error":{"code":"VALIDATION_ERROR","message":"bad depth","details":[{"field":"depth","message":"invalid"}]}}`
	notFoundBody := `{"statusCode":404,"error":{"code":"NOT_FOUND","message":"route not found","details":[]}}`
	tests := []struct {
		name        string
		status      int
		body        string
		wantStatus  int
		wantBody    string
		wantRetry   bool
		wantAvail   int
		wantRequest int
	}{
		{
			name:        "400 validation is terminal",
			status:      http.StatusBadRequest,
			body:        validationBody,
			wantStatus:  http.StatusBadRequest,
			wantBody:    validationBody,
			wantRetry:   false,
			wantAvail:   2,
			wantRequest: 1,
		},
		{
			name:        "404 is terminal",
			status:      http.StatusNotFound,
			body:        notFoundBody,
			wantStatus:  http.StatusNotFound,
			wantBody:    notFoundBody,
			wantRetry:   false,
			wantAvail:   2,
			wantRequest: 1,
		},
		{
			name:        "500 retries both keys",
			status:      http.StatusInternalServerError,
			body:        `{"statusCode":500,"error":{"code":"INTERNAL","message":"boom","details":[]}}`,
			wantStatus:  http.StatusInternalServerError,
			wantBody:    `{"statusCode":500,"error":{"code":"INTERNAL","message":"boom","details":[]}}`,
			wantRetry:   true,
			wantAvail:   0,
			wantRequest: 2,
		},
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
				_, _ = io.WriteString(w, tc.body)
			}))
			defer srv.Close()

			p := linkup.New(linkup.Config{
				APIKeys: []string{"linkup-first", "linkup-second"},
				BaseURL: srv.URL,
				Client:  srv.Client(),
			})
			_, err := p.Search(context.Background(), provider.SearchQuery{Query: "q"})
			var httpErr *provider.HTTPError
			if !errors.As(err, &httpErr) {
				t.Fatalf("error = %v, want *provider.HTTPError", err)
			}
			if httpErr.Provider != "linkup" || httpErr.Status != tc.wantStatus ||
				httpErr.Body != tc.wantBody || httpErr.Retryable != tc.wantRetry {
				t.Fatalf("HTTPError = %+v, want provider linkup status %d body %q retryable %v",
					*httpErr, tc.wantStatus, tc.wantBody, tc.wantRetry)
			}
			mu.Lock()
			gotRequests := requests
			mu.Unlock()
			if gotRequests != tc.wantRequest {
				t.Fatalf("requests = %d, want %d", gotRequests, tc.wantRequest)
			}
			if got := p.AvailableKeys(); got != tc.wantAvail {
				t.Fatalf("AvailableKeys() = %d, want %d", got, tc.wantAvail)
			}
		})
	}
}

func TestExtractValidationErrorTerminal(t *testing.T) {
	t.Parallel()
	body := `{"statusCode":400,"error":{"code":"VALIDATION_ERROR","message":"invalid url","details":[{"field":"url","message":"bad"}]}}`
	var (
		mu       sync.Mutex
		requests int
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests++
		mu.Unlock()
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, body)
	}))
	defer srv.Close()

	p := linkup.New(linkup.Config{
		APIKeys: []string{"linkup-first", "linkup-second"},
		BaseURL: srv.URL,
		Client:  srv.Client(),
	})
	_, err := p.Extract(context.Background(), provider.ExtractQuery{URL: "not-a-url"})
	var httpErr *provider.HTTPError
	if !errors.As(err, &httpErr) {
		t.Fatalf("error = %v, want *provider.HTTPError", err)
	}
	if httpErr.Provider != "linkup" || httpErr.Status != http.StatusBadRequest ||
		httpErr.Retryable || httpErr.Body != body {
		t.Fatalf("HTTPError = %+v, want terminal linkup 400", *httpErr)
	}
	mu.Lock()
	gotRequests := requests
	mu.Unlock()
	if gotRequests != 1 {
		t.Fatalf("requests = %d, want 1", gotRequests)
	}
	if got := p.AvailableKeys(); got != 2 {
		t.Fatalf("AvailableKeys() = %d, want 2 (400 must not penalize keys)", got)
	}
}

func TestErrorBodyRedactionAndTruncation(t *testing.T) {
	t.Parallel()

	t.Run("secret redacted", func(t *testing.T) {
		t.Parallel()
		const secret = "linkup-secret-key"
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"statusCode":400,"error":{"code":"VALIDATION_ERROR","message":"bad key `+secret+`","details":[]}}`)
		}))
		defer srv.Close()

		p := linkup.New(linkup.Config{APIKeys: []string{secret}, BaseURL: srv.URL, Client: srv.Client()})
		_, err := p.Search(context.Background(), provider.SearchQuery{Query: "q"})
		var httpErr *provider.HTTPError
		if !errors.As(err, &httpErr) {
			t.Fatalf("error = %v, want *provider.HTTPError", err)
		}
		if strings.Contains(err.Error(), secret) || strings.Contains(httpErr.Body, secret) {
			t.Fatalf("error leaked API key: %v", err)
		}
		if !strings.Contains(httpErr.Body, "[redacted]") {
			t.Fatalf("HTTPError.Body = %q, want redacted secret", httpErr.Body)
		}
	})

	t.Run("long body truncated", func(t *testing.T) {
		t.Parallel()
		long := strings.Repeat("x", 400)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, long)
		}))
		defer srv.Close()

		p := linkup.New(linkup.Config{APIKeys: []string{"linkup-key"}, BaseURL: srv.URL, Client: srv.Client()})
		_, err := p.Search(context.Background(), provider.SearchQuery{Query: "q"})
		var httpErr *provider.HTTPError
		if !errors.As(err, &httpErr) {
			t.Fatalf("error = %v, want *provider.HTTPError", err)
		}
		if len(httpErr.Body) != 243 || !strings.HasSuffix(httpErr.Body, "...") {
			t.Fatalf("HTTPError.Body len=%d = %q, want 240 chars plus ellipsis", len(httpErr.Body), httpErr.Body)
		}
	})
}

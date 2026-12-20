package perplexity_test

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
	"sync/atomic"
	"testing"
	"time"

	"github.com/jveko/trellis/internal/keypool"
	"github.com/jveko/trellis/internal/provider"
	"github.com/jveko/trellis/internal/provider/perplexity"
)

var (
	_ provider.SearchProvider  = (*perplexity.Provider)(nil)
	_ provider.ExtractProvider = (*perplexity.Provider)(nil)
	_ provider.StatusProvider  = (*perplexity.Provider)(nil)
)

type searchRequestBody struct {
	Query                  string   `json:"query"`
	MaxResults             int      `json:"max_results"`
	MaxTokensPerPage       int      `json:"max_tokens_per_page"`
	SearchType             string   `json:"search_type"`
	Country                string   `json:"country"`
	SearchDomainFilter     []string `json:"search_domain_filter"`
	SearchRecencyFilter    string   `json:"search_recency_filter"`
	SearchAfterDateFilter  string   `json:"search_after_date_filter"`
	SearchBeforeDateFilter string   `json:"search_before_date_filter"`
}

type capturedSearch struct {
	method      string
	path        string
	auth        string
	contentType string
	accept      string
	body        searchRequestBody
	raw         []byte
	calls       int
}

func runSearchCapture(t *testing.T, response string, q provider.SearchQuery) (capturedSearch, provider.SearchOutput, error) {
	t.Helper()
	var (
		mu  sync.Mutex
		got capturedSearch
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read body: %v", err)
		}
		var body searchRequestBody
		decodeErr := json.Unmarshal(data, &body)
		if decodeErr != nil {
			t.Errorf("decode body: %v", decodeErr)
		}
		mu.Lock()
		got.calls++
		got.method = r.Method
		got.path = r.URL.Path
		got.auth = r.Header.Get("Authorization")
		got.contentType = r.Header.Get("Content-Type")
		got.accept = r.Header.Get("Accept")
		got.body = body
		got.raw = append([]byte(nil), data...)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, response)
	}))
	defer srv.Close()

	p := perplexity.New(perplexity.Config{
		APIKeys: []string{"perp-key"},
		BaseURL: srv.URL + "/",
		Client:  srv.Client(),
	})
	out, err := p.Search(context.Background(), q)
	mu.Lock()
	defer mu.Unlock()
	return got, out, err
}

func TestStatusAndCapabilities(t *testing.T) {
	t.Parallel()
	p := perplexity.New(perplexity.Config{APIKeys: []string{"k1", "k2"}})
	if p.Name() != "perplexity" {
		t.Fatalf("Name() = %q, want perplexity", p.Name())
	}
	if perplexity.DefaultBaseURL != "https://api.perplexity.ai" {
		t.Fatalf("DefaultBaseURL = %q, want https://api.perplexity.ai", perplexity.DefaultBaseURL)
	}
	caps := p.Capabilities()
	if len(caps) != 2 || !caps.Has(provider.CapSearch) || !caps.Has(provider.CapExtract) {
		t.Fatalf("Capabilities() = %v, want search and extract", caps)
	}
	for _, other := range []provider.Capability{provider.CapAnswer, provider.CapNewsTopic, provider.CapSocial} {
		if caps.Has(other) {
			t.Fatalf("Capabilities() = %v, must not include %q", caps, other)
		}
	}
	if got := p.AvailableKeys(); got != 2 {
		t.Fatalf("AvailableKeys() = %d, want 2", got)
	}
	if got := p.CircuitState(); got != "closed" {
		t.Fatalf("CircuitState() = %q, want closed", got)
	}
}

func TestSearchRequestShape(t *testing.T) {
	t.Parallel()

	t.Run("explicit options", func(t *testing.T) {
		t.Parallel()
		got, out, err := runSearchCapture(t, `{"id":"req1","results":[],"server_time":"2026-12-20T00:00:00Z"}`, provider.SearchQuery{
			Query:           "golang",
			MaxResults:      5,
			SearchDepth:     " FAST ",
			Country:         "united states",
			IncludeDomains:  []string{"https://www.go.dev", " http://example.com ", "", "   "},
			ExcludeDomains:  []string{"https://www.spam.test", ""},
			FromDate:        "2026-01-05",
			ToDate:          "2026-02-01",
			IncludeAnswer:   true,
			IncludeContent:  true,
			ExactMatch:      true,
			Mode:            "news",
			Intent:          "news",
			ForceFresh:      true,
			AllowedXHandles: []string{"ignored"},
		})
		if err != nil {
			t.Fatalf("Search() error = %v", err)
		}
		if got.calls != 1 {
			t.Fatalf("request count = %d, want 1", got.calls)
		}
		if got.method != http.MethodPost || got.path != "/search" {
			t.Fatalf("request = %s %s, want POST /search", got.method, got.path)
		}
		if got.auth != "Bearer perp-key" {
			t.Fatalf("Authorization = %q, want Bearer perp-key", got.auth)
		}
		if got.contentType != "application/json" || got.accept != "application/json" {
			t.Fatalf("headers Content-Type=%q Accept=%q", got.contentType, got.accept)
		}
		wantBody := searchRequestBody{
			Query:                  "golang",
			MaxResults:             5,
			MaxTokensPerPage:       4096,
			SearchType:             "fast",
			Country:                "US",
			SearchDomainFilter:     []string{"go.dev", "example.com", "-spam.test"},
			SearchAfterDateFilter:  "01/05/2026",
			SearchBeforeDateFilter: "02/01/2026",
		}
		if !reflect.DeepEqual(got.body, wantBody) {
			t.Fatalf("request body = %+v, want %+v", got.body, wantBody)
		}
		raw := string(got.raw)
		for _, field := range []string{
			`"snapshot"`, `"last_updated"`, `"search_depth"`, `"include_answer"`,
			`"include_content"`, `"exact_match"`, `"mode"`, `"intent"`, `"force_fresh"`,
		} {
			if strings.Contains(raw, field) {
				t.Fatalf("raw body = %s, must not contain %s", raw, field)
			}
		}
		if out.Answer != "" || len(out.Results) != 0 || len(out.Citations) != 0 {
			t.Fatalf("output = %+v, want empty results/citations/answer", out)
		}
		if !strings.Contains(raw, `"max_tokens_per_page":4096`) {
			t.Fatalf("raw body = %s, want max_tokens_per_page 4096", raw)
		}
	})

	t.Run("max results default and clamp", func(t *testing.T) {
		t.Parallel()
		tests := []struct {
			name   string
			input  int
			wanted int
		}{
			{name: "zero defaults to 10", input: 0, wanted: 10},
			{name: "negative defaults to 10", input: -3, wanted: 10},
			{name: "explicit value", input: 5, wanted: 5},
			{name: "minimum", input: 1, wanted: 1},
			{name: "limit", input: 20, wanted: 20},
			{name: "above limit clamps to 20", input: 25, wanted: 20},
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				got, _, err := runSearchCapture(t, `{"results":[]}`, provider.SearchQuery{
					Query:      "q",
					MaxResults: tc.input,
				})
				if err != nil {
					t.Fatalf("Search() error = %v", err)
				}
				if got.body.MaxResults != tc.wanted {
					t.Fatalf("max_results = %d, want %d", got.body.MaxResults, tc.wanted)
				}
				if got.body.MaxTokensPerPage != 4096 {
					t.Fatalf("max_tokens_per_page = %d, want 4096", got.body.MaxTokensPerPage)
				}
			})
		}
	})

	t.Run("search depth mapping", func(t *testing.T) {
		t.Parallel()
		tests := []struct {
			name      string
			depth     string
			wantValue string
		}{
			{name: "fast", depth: "fast", wantValue: "fast"},
			{name: "fast trimmed uppercase", depth: " FAST ", wantValue: "fast"},
			{name: "ultra-fast maps to fast", depth: "ultra-fast", wantValue: "fast"},
			{name: "ultra-fast trimmed", depth: "\tUltra-Fast\n", wantValue: "fast"},
			{name: "deep omitted", depth: "deep", wantValue: ""},
			{name: "empty omitted", depth: "", wantValue: ""},
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				got, _, err := runSearchCapture(t, `{"results":[]}`, provider.SearchQuery{
					Query:       "q",
					SearchDepth: tc.depth,
				})
				if err != nil {
					t.Fatalf("Search() error = %v", err)
				}
				if got.body.SearchType != tc.wantValue {
					t.Fatalf("search_type = %q, want %q", got.body.SearchType, tc.wantValue)
				}
				raw := string(got.raw)
				if tc.wantValue == "" {
					if strings.Contains(raw, `"search_type"`) {
						t.Fatalf("raw body = %s, must omit search_type", raw)
					}
				} else if !strings.Contains(raw, `"search_type":"`+tc.wantValue+`"`) {
					t.Fatalf("raw body = %s, want search_type %q", raw, tc.wantValue)
				}
			})
		}
	})

	t.Run("country normalization", func(t *testing.T) {
		t.Parallel()
		tests := []struct {
			name    string
			country string
			want    string
		}{
			{name: "code kept", country: "US", want: "US"},
			{name: "lowercase code", country: "us", want: "US"},
			{name: "full name", country: "united states", want: "US"},
			{name: "trimmed full name", country: "  United States  ", want: "US"},
			{name: "united kingdom maps to GB", country: "united kingdom", want: "GB"},
			{name: "unknown code omitted", country: "ZZ", want: ""},
			{name: "all omitted", country: "all", want: ""},
			{name: "empty omitted", country: "", want: ""},
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				got, _, err := runSearchCapture(t, `{"results":[]}`, provider.SearchQuery{
					Query:   "q",
					Country: tc.country,
				})
				if err != nil {
					t.Fatalf("Search() error = %v", err)
				}
				if got.body.Country != tc.want {
					t.Fatalf("country = %q, want %q", got.body.Country, tc.want)
				}
				raw := string(got.raw)
				if tc.want == "" {
					if strings.Contains(raw, `"country"`) {
						t.Fatalf("raw body = %s, must omit country", raw)
					}
				} else if !strings.Contains(raw, `"country":"`+tc.want+`"`) {
					t.Fatalf("raw body = %s, want country %q", raw, tc.want)
				}
			})
		}
	})

	t.Run("domain filter cleaning", func(t *testing.T) {
		t.Parallel()
		got, _, err := runSearchCapture(t, `{"results":[]}`, provider.SearchQuery{
			Query: "q",
			IncludeDomains: []string{
				"https://www.go.dev",
				"http://example.com",
				"www.sub.test",
				"  https://UPPER.TEST  ",
				"",
				"   ",
				strings.Repeat("a", 254) + ".test",
			},
			ExcludeDomains: []string{
				"https://www.spam.test",
				"http://bad.test",
				"",
				"-already.test",
			},
		})
		if err != nil {
			t.Fatalf("Search() error = %v", err)
		}
		want := []string{"go.dev", "example.com", "sub.test", "UPPER.TEST", "-spam.test", "-bad.test", "-already.test"}
		if !reflect.DeepEqual(got.body.SearchDomainFilter, want) {
			t.Fatalf("search_domain_filter = %#v, want %#v", got.body.SearchDomainFilter, want)
		}
	})

	t.Run("domain filter caps at 200 entries", func(t *testing.T) {
		t.Parallel()
		include := make([]string, 150)
		for i := range include {
			include[i] = fmt.Sprintf("inc%d.test", i)
		}
		exclude := make([]string, 100)
		for i := range exclude {
			exclude[i] = fmt.Sprintf("exc%d.test", i)
		}
		got, _, err := runSearchCapture(t, `{"results":[]}`, provider.SearchQuery{
			Query:          "q",
			IncludeDomains: include,
			ExcludeDomains: exclude,
		})
		if err != nil {
			t.Fatalf("Search() error = %v", err)
		}
		if len(got.body.SearchDomainFilter) != 200 {
			t.Fatalf("len(search_domain_filter) = %d, want 200", len(got.body.SearchDomainFilter))
		}
		if got.body.SearchDomainFilter[0] != "inc0.test" || got.body.SearchDomainFilter[149] != "inc149.test" {
			t.Fatalf("include entries = %q ... %q", got.body.SearchDomainFilter[0], got.body.SearchDomainFilter[149])
		}
		if got.body.SearchDomainFilter[150] != "-exc0.test" || got.body.SearchDomainFilter[199] != "-exc49.test" {
			t.Fatalf("exclude entries = %q ... %q", got.body.SearchDomainFilter[150], got.body.SearchDomainFilter[199])
		}
		for _, entry := range got.body.SearchDomainFilter {
			if entry == "-exc50.test" {
				t.Fatalf("filter contains entry beyond cap: %q", entry)
			}
		}
	})

	t.Run("date conversion", func(t *testing.T) {
		t.Parallel()
		tests := []struct {
			name       string
			from       string
			to         string
			wantAfter  string
			wantBefore string
		}{
			{name: "range", from: "2026-01-05", to: "2026-02-01", wantAfter: "01/05/2026", wantBefore: "02/01/2026"},
			{name: "single digit components", from: "2026-03-04", to: "2026-12-31", wantAfter: "03/04/2026", wantBefore: "12/31/2026"},
			{name: "from only", from: "2026-01-05", wantAfter: "01/05/2026"},
			{name: "to only", to: "2026-01-05", wantBefore: "01/05/2026"},
			{name: "trimmed", from: " 2026-01-05 ", to: "\t2026-01-06\n", wantAfter: "01/05/2026", wantBefore: "01/06/2026"},
			{name: "invalid omitted", from: "2026-13-40", to: "not-a-date"},
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				got, _, err := runSearchCapture(t, `{"results":[]}`, provider.SearchQuery{
					Query:    "q",
					FromDate: tc.from,
					ToDate:   tc.to,
				})
				if err != nil {
					t.Fatalf("Search() error = %v", err)
				}
				if got.body.SearchAfterDateFilter != tc.wantAfter || got.body.SearchBeforeDateFilter != tc.wantBefore {
					t.Fatalf("after=%q before=%q, want %q/%q",
						got.body.SearchAfterDateFilter, got.body.SearchBeforeDateFilter, tc.wantAfter, tc.wantBefore)
				}
				raw := string(got.raw)
				if tc.wantAfter == "" && strings.Contains(raw, `"search_after_date_filter"`) {
					t.Fatalf("raw body = %s, must omit search_after_date_filter", raw)
				}
				if tc.wantBefore == "" && strings.Contains(raw, `"search_before_date_filter"`) {
					t.Fatalf("raw body = %s, must omit search_before_date_filter", raw)
				}
			})
		}
	})

	t.Run("time range maps and overrides dates", func(t *testing.T) {
		t.Parallel()
		tests := []struct {
			name     string
			rangeRaw string
			wanted   string
		}{
			{name: "day", rangeRaw: "day", wanted: "day"},
			{name: "week", rangeRaw: "week", wanted: "week"},
			{name: "month", rangeRaw: "month", wanted: "month"},
			{name: "year", rangeRaw: "year", wanted: "year"},
			{name: "trimmed lowercase", rangeRaw: "  MONTH ", wanted: "month"},
			{name: "unknown omitted", rangeRaw: "decade", wanted: ""},
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				got, _, err := runSearchCapture(t, `{"results":[]}`, provider.SearchQuery{
					Query:     "q",
					TimeRange: tc.rangeRaw,
					FromDate:  "2026-01-05",
					ToDate:    "2026-02-01",
				})
				if err != nil {
					t.Fatalf("Search() error = %v", err)
				}
				if got.body.SearchRecencyFilter != tc.wanted {
					t.Fatalf("search_recency_filter = %q, want %q", got.body.SearchRecencyFilter, tc.wanted)
				}
				raw := string(got.raw)
				if tc.wanted == "" {
					if strings.Contains(raw, `"search_recency_filter"`) {
						t.Fatalf("raw body = %s, must omit unknown recency filter", raw)
					}
					if got.body.SearchAfterDateFilter != "01/05/2026" || got.body.SearchBeforeDateFilter != "02/01/2026" {
						t.Fatalf("dates = %q/%q, want dates retained for unknown recency",
							got.body.SearchAfterDateFilter, got.body.SearchBeforeDateFilter)
					}
					return
				}
				if !strings.Contains(raw, `"search_recency_filter":"`+tc.wanted+`"`) {
					t.Fatalf("raw body = %s, want search_recency_filter %q", raw, tc.wanted)
				}
				if got.body.SearchAfterDateFilter != "" || got.body.SearchBeforeDateFilter != "" {
					t.Fatalf("dates = %q/%q, must be omitted when recency is set",
						got.body.SearchAfterDateFilter, got.body.SearchBeforeDateFilter)
				}
				if strings.Contains(raw, "search_after_date_filter") || strings.Contains(raw, "search_before_date_filter") {
					t.Fatalf("raw body = %s, must omit date filters when recency is set", raw)
				}
			})
		}
	})

	t.Run("long query truncated to byte cap", func(t *testing.T) {
		t.Parallel()
		long := strings.Repeat("é", 5000) // 10000 bytes, within rune limit but over byte cap
		got, _, err := runSearchCapture(t, `{"results":[]}`, provider.SearchQuery{Query: long})
		if err != nil {
			t.Fatalf("Search() error = %v", err)
		}
		if len(got.body.Query) > 8192 {
			t.Fatalf("len(query) = %d bytes, want <= 8192", len(got.body.Query))
		}
		if len(got.body.Query) != 8192 || !strings.HasPrefix(long, got.body.Query) {
			t.Fatalf("query length = %d, want valid 8192-byte prefix", len(got.body.Query))
		}
		if strings.ToValidUTF8(got.body.Query, "") != got.body.Query {
			t.Fatalf("truncated query is not valid UTF-8")
		}
	})
}

func TestResponseMapping(t *testing.T) {
	t.Parallel()
	response := `{
		"id":"abc",
		"server_time":"2026-12-20T00:00:00Z",
		"results":[
			{"title":"DateWins","url":"https://a.test","snippet":"sa","date":"2026-01-02","last_updated":"2026-02-03"},
			{"title":"LastUpdated","url":"https://b.test","snippet":"sb","date":null,"last_updated":"2026-03-04"},
			{"title":"EmptyDate","url":"https://c.test","snippet":"sc","date":"","last_updated":"2026-04-05"},
			{"title":"NoDates","url":"https://d.test","snippet":"sd","date":null,"last_updated":null},
			{"title":"NoURL","url":"","snippet":"se"}
		]
	}`
	got, out, err := runSearchCapture(t, response, provider.SearchQuery{
		Query:          "q",
		IncludeAnswer:  true,
		IncludeContent: true,
	})
	if err != nil {
		t.Fatalf("Search() error = %v", err)
	}
	if got.calls != 1 {
		t.Fatalf("request count = %d, want 1 (no extra answer request)", got.calls)
	}
	wantResults := []provider.SearchResult{
		{Title: "DateWins", URL: "https://a.test", Snippet: "sa", Published: "2026-01-02", Provider: "perplexity", Source: "web"},
		{Title: "LastUpdated", URL: "https://b.test", Snippet: "sb", Published: "2026-03-04", Provider: "perplexity", Source: "web"},
		{Title: "EmptyDate", URL: "https://c.test", Snippet: "sc", Published: "2026-04-05", Provider: "perplexity", Source: "web"},
		{Title: "NoDates", URL: "https://d.test", Snippet: "sd", Provider: "perplexity", Source: "web"},
		{Title: "NoURL", URL: "", Snippet: "se", Provider: "perplexity", Source: "web"},
	}
	if !reflect.DeepEqual(out.Results, wantResults) {
		t.Fatalf("Results = %+v, want %+v", out.Results, wantResults)
	}
	wantCitations := []provider.Citation{
		{Title: "DateWins", URL: "https://a.test"},
		{Title: "LastUpdated", URL: "https://b.test"},
		{Title: "EmptyDate", URL: "https://c.test"},
		{Title: "NoDates", URL: "https://d.test"},
	}
	if !reflect.DeepEqual(out.Citations, wantCitations) {
		t.Fatalf("Citations = %+v, want %+v", out.Citations, wantCitations)
	}
	if out.Answer != "" {
		t.Fatalf("Answer = %q, want empty", out.Answer)
	}
	for _, result := range out.Results {
		if result.Content != "" {
			t.Fatalf("result %q Content = %q, want empty", result.Title, result.Content)
		}
	}
}

func TestErrorStatuses(t *testing.T) {
	t.Parallel()

	t.Run("401 rotates keys", func(t *testing.T) {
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
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = io.WriteString(w, "unauthorized")
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"results":[{"title":"T","url":"https://t.test","snippet":"ok"}]}`)
		}))
		defer srv.Close()

		pool := keypool.New([]string{"perp-first", "perp-second"})
		p := perplexity.New(perplexity.Config{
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
		gotAuths := append([]string(nil), auths...)
		mu.Unlock()
		if want := []string{"Bearer perp-first", "Bearer perp-second"}; !reflect.DeepEqual(gotAuths, want) {
			t.Fatalf("Authorization sequence = %v, want %v", gotAuths, want)
		}
		if got := pool.Failures(0); got != 1 {
			t.Fatalf("Failures(0) = %d, want 1 after 401", got)
		}
		if got := pool.Failures(1); got != 0 {
			t.Fatalf("Failures(1) = %d, want 0", got)
		}
		if got := p.AvailableKeys(); got != 1 {
			t.Fatalf("AvailableKeys() = %d, want 1 after 401 rotation", got)
		}
	})

	t.Run("402 triggers team cooldown without trying all keys", func(t *testing.T) {
		t.Parallel()
		var (
			mu       sync.Mutex
			auths    []string
			requests atomic.Int32
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requests.Add(1)
			mu.Lock()
			auths = append(auths, r.Header.Get("Authorization"))
			mu.Unlock()
			w.WriteHeader(http.StatusPaymentRequired)
			_, _ = io.WriteString(w, "no credits")
		}))
		defer srv.Close()

		pool := keypool.New([]string{"perp-first", "perp-second"})
		p := perplexity.New(perplexity.Config{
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
		if httpErr.Provider != "perplexity" || httpErr.Status != http.StatusPaymentRequired ||
			httpErr.Body != "no credits" || !httpErr.Retryable {
			t.Fatalf("HTTPError = %+v, want retryable perplexity 402", *httpErr)
		}
		if httpErr.RetryAfter != 60*time.Second {
			t.Fatalf("HTTPError.RetryAfter = %v, want 60s", httpErr.RetryAfter)
		}
		if !errors.Is(err, provider.ErrQuotaExhausted) {
			t.Fatalf("errors.Is(err, ErrQuotaExhausted) = false for %v", err)
		}
		if info := provider.ClassifyError(err); info.Code != provider.ErrorCodeQuotaExceeded {
			t.Fatalf("classified error = %+v, want quota_exceeded", info)
		}
		if got := requests.Load(); got != 1 {
			t.Fatalf("requests = %d, want 1 (team cooldown must stop key rotation)", got)
		}
		mu.Lock()
		gotAuths := append([]string(nil), auths...)
		mu.Unlock()
		if want := []string{"Bearer perp-first"}; !reflect.DeepEqual(gotAuths, want) {
			t.Fatalf("Authorization sequence = %v, want %v", gotAuths, want)
		}
		if got := pool.Failures(0); got != 0 {
			t.Fatalf("Failures(0) = %d, want 0 after 402", got)
		}
		if got := pool.Failures(1); got != 0 {
			t.Fatalf("Failures(1) = %d, want 0 after 402", got)
		}
		if got := p.AvailableKeys(); got != 1 {
			t.Fatalf("AvailableKeys() = %d, want 1 (first key cooling, second ready)", got)
		}

		_, err = p.Search(context.Background(), provider.SearchQuery{Query: "q"})
		if !errors.As(err, &httpErr) {
			t.Fatalf("follow-up Search() error = %v, want *provider.HTTPError", err)
		}
		if httpErr.Status != http.StatusTooManyRequests || !httpErr.Retryable ||
			!strings.Contains(httpErr.Body, "provider team cooldown active") || httpErr.RetryAfter <= 0 {
			t.Fatalf("follow-up HTTPError = %+v, want 429 team cooldown with RetryAfter", *httpErr)
		}
		if info := provider.ClassifyError(err); info.Code != provider.ErrorCodeRateLimited {
			t.Fatalf("follow-up classified error = %+v, want rate_limited", info)
		}
		if got := requests.Load(); got != 1 {
			t.Fatalf("requests after follow-up = %d, want 1", got)
		}
	})

	for _, tc := range []struct {
		name   string
		status int
		body   string
	}{
		{name: "400 terminal", status: http.StatusBadRequest, body: `{"error":"bad request"}`},
		{name: "422 terminal", status: http.StatusUnprocessableEntity, body: `{"error":"invalid filter"}`},
	} {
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
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer srv.Close()

			pool := keypool.New([]string{"perp-first", "perp-second"})
			p := perplexity.New(perplexity.Config{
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
			if httpErr.Provider != "perplexity" || httpErr.Status != tc.status ||
				httpErr.Body != tc.body || httpErr.Retryable {
				t.Fatalf("HTTPError = %+v, want non-retryable perplexity %d", *httpErr, tc.status)
			}
			mu.Lock()
			gotAuths := append([]string(nil), auths...)
			mu.Unlock()
			if want := []string{"Bearer perp-first"}; !reflect.DeepEqual(gotAuths, want) {
				t.Fatalf("Authorization sequence = %v, want %v", gotAuths, want)
			}
			if got := pool.Failures(0); got != 0 {
				t.Fatalf("Failures(0) = %d, want 0 for terminal status", got)
			}
			if got := p.AvailableKeys(); got != 2 {
				t.Fatalf("AvailableKeys() = %d, want 2 for terminal status", got)
			}
		})
	}

	t.Run("429 Retry-After", func(t *testing.T) {
		t.Parallel()
		var requests atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requests.Add(1)
			w.Header().Set("Retry-After", "2")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, "slow down")
		}))
		defer srv.Close()

		pool := keypool.New([]string{"perp-key"})
		p := perplexity.New(perplexity.Config{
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
		if httpErr.Provider != "perplexity" || httpErr.Status != http.StatusTooManyRequests || !httpErr.Retryable {
			t.Fatalf("HTTPError = %+v, want retryable perplexity 429", *httpErr)
		}
		if httpErr.RetryAfter != 2*time.Second {
			t.Fatalf("HTTPError.RetryAfter = %v, want 2s from Retry-After", httpErr.RetryAfter)
		}
		if got := requests.Load(); got != 1 {
			t.Fatalf("requests = %d, want 1", got)
		}
		if got := pool.Failures(0); got != 0 {
			t.Fatalf("Failures(0) = %d, want 0 after 429", got)
		}
		if wait := pool.RetryAfter(); wait <= 0 || wait > 2*time.Second {
			t.Fatalf("RetryAfter() = %v, want in (0, 2s]", wait)
		}
	})

	t.Run("429 request_rate_limit_exceeded is terminal", func(t *testing.T) {
		t.Parallel()
		var requests atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requests.Add(1)
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, `{"error":"request_rate_limit_exceeded"}`)
		}))
		defer srv.Close()

		pool := keypool.New([]string{"perp-first", "perp-second"})
		p := perplexity.New(perplexity.Config{
			Keys:    pool,
			BaseURL: srv.URL,
			Client:  srv.Client(),
		})
		_, err := p.Search(context.Background(), provider.SearchQuery{Query: "q"})
		var httpErr *provider.HTTPError
		if !errors.As(err, &httpErr) {
			t.Fatalf("error = %v, want *provider.HTTPError", err)
		}
		if httpErr.Provider != "perplexity" || httpErr.Status != http.StatusTooManyRequests ||
			httpErr.Retryable || httpErr.RetryAfter != 0 {
			t.Fatalf("HTTPError = %+v, want non-retryable perplexity 429", *httpErr)
		}
		if got := requests.Load(); got != 1 {
			t.Fatalf("requests = %d, want 1 for terminal 429", got)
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

func TestNoAPIKeyHealth(t *testing.T) {
	t.Parallel()
	for _, keys := range [][]string{nil, {}, {"", "   "}} {
		t.Run(fmt.Sprintf("%v", keys), func(t *testing.T) {
			t.Parallel()
			p := perplexity.New(perplexity.Config{APIKeys: keys})
			if got := p.Name(); got != "perplexity" {
				t.Fatalf("Name() = %q, want perplexity", got)
			}
			if got := p.AvailableKeys(); got != 0 {
				t.Fatalf("AvailableKeys() = %d, want 0", got)
			}
			if got := p.CircuitState(); got != "closed" {
				t.Fatalf("CircuitState() = %q, want closed", got)
			}
			_, err := p.Search(context.Background(), provider.SearchQuery{Query: "q"})
			if err == nil {
				t.Fatal("Search() error = nil, want no-keys error")
			}
			if !strings.Contains(err.Error(), "no API keys configured") {
				t.Fatalf("Search() error = %v, want no API keys configured", err)
			}
			_, err = p.Extract(context.Background(), provider.ExtractQuery{URL: "https://example.com"})
			if err == nil {
				t.Fatal("Extract() error = nil, want no-keys error")
			}
			if !strings.Contains(err.Error(), "no API keys configured") {
				t.Fatalf("Extract() error = %v, want no API keys configured", err)
			}
		})
	}
}

type extractRequestBody struct {
	URLs          []string `json:"urls"`
	Formats       []string `json:"formats"`
	MaxAgeSeconds *int     `json:"max_age_seconds"`
	TimeoutMS     int      `json:"timeout_ms"`
}

type capturedExtract struct {
	method      string
	path        string
	auth        string
	contentType string
	accept      string
	body        extractRequestBody
	raw         []byte
	calls       int
}

func runExtractWithContext(t *testing.T, ctx context.Context, response string, q provider.ExtractQuery) (capturedExtract, provider.ExtractResult, error) {
	t.Helper()
	var (
		mu  sync.Mutex
		got capturedExtract
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read body: %v", err)
		}
		var body extractRequestBody
		decodeErr := json.Unmarshal(data, &body)
		if decodeErr != nil {
			t.Errorf("decode body: %v", decodeErr)
		}
		mu.Lock()
		got.calls++
		got.method = r.Method
		got.path = r.URL.Path
		got.auth = r.Header.Get("Authorization")
		got.contentType = r.Header.Get("Content-Type")
		got.accept = r.Header.Get("Accept")
		got.body = body
		got.raw = append([]byte(nil), data...)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, response)
	}))
	defer srv.Close()

	p := perplexity.New(perplexity.Config{
		APIKeys: []string{"perp-key"},
		BaseURL: srv.URL + "/",
		Client:  srv.Client(),
	})
	out, err := p.Extract(ctx, q)
	mu.Lock()
	defer mu.Unlock()
	return got, out, err
}

func runExtractCapture(t *testing.T, response string, q provider.ExtractQuery) (capturedExtract, provider.ExtractResult, error) {
	t.Helper()
	return runExtractWithContext(t, context.Background(), response, q)
}

func TestExtractRequestShape(t *testing.T) {
	t.Parallel()

	const okResponse = `{"request_id":"r1","results":[{"url":"https://example.com/a","status":{"type":"ok"},"metadata":{"title":"T"},"markdown":"# Hi"}]}`

	t.Run("request shape and defaults", func(t *testing.T) {
		t.Parallel()
		got, out, err := runExtractCapture(t, okResponse, provider.ExtractQuery{
			URL:             "https://example.com/a",
			MaxChars:        50,
			OnlyMainContent: true,
		})
		if err != nil {
			t.Fatalf("Extract() error = %v", err)
		}
		if got.calls != 1 {
			t.Fatalf("request count = %d, want 1", got.calls)
		}
		if got.method != http.MethodPost || got.path != "/v1/context" {
			t.Fatalf("request = %s %s, want POST /v1/context", got.method, got.path)
		}
		if got.auth != "Bearer perp-key" {
			t.Fatalf("Authorization = %q, want Bearer perp-key", got.auth)
		}
		if got.contentType != "application/json" || got.accept != "application/json" {
			t.Fatalf("headers Content-Type=%q Accept=%q", got.contentType, got.accept)
		}
		if !reflect.DeepEqual(got.body.URLs, []string{"https://example.com/a"}) {
			t.Fatalf("urls = %#v, want requested URL", got.body.URLs)
		}
		if !reflect.DeepEqual(got.body.Formats, []string{"markdown"}) {
			t.Fatalf("formats = %#v, want [markdown]", got.body.Formats)
		}
		if got.body.MaxAgeSeconds != nil {
			t.Fatalf("max_age_seconds = %v, want omitted", *got.body.MaxAgeSeconds)
		}
		if got.body.TimeoutMS != 120000 {
			t.Fatalf("timeout_ms = %d, want 120000 default", got.body.TimeoutMS)
		}
		raw := string(got.raw)
		for _, field := range []string{`"only_main_content"`, `"max_chars"`, `"max_age_seconds"`} {
			if strings.Contains(raw, field) {
				t.Fatalf("raw body = %s, must not contain %s", raw, field)
			}
		}
		if out.Content != "# Hi" || out.Provider != "perplexity" {
			t.Fatalf("output = %+v, want mapped content", out)
		}
	})

	t.Run("format normalization", func(t *testing.T) {
		t.Parallel()
		tests := []struct {
			name    string
			formats []string
			want    []string
		}{
			{name: "nil defaults to markdown", want: []string{"markdown"}},
			{name: "text maps to markdown", formats: []string{"text", "md"}, want: []string{"markdown"}},
			{name: "markdown kept", formats: []string{"markdown"}, want: []string{"markdown"}},
			{name: "html adds html", formats: []string{"html"}, want: []string{"markdown", "html"}},
			{name: "differs case and whitespace", formats: []string{" HTML ", "MD"}, want: []string{"markdown", "html"}},
			{name: "mixed formats", formats: []string{"text", "html", "markdown"}, want: []string{"markdown", "html"}},
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				got, _, err := runExtractCapture(t, okResponse, provider.ExtractQuery{
					URL:     "https://example.com/a",
					Formats: tc.formats,
				})
				if err != nil {
					t.Fatalf("Extract() error = %v", err)
				}
				if !reflect.DeepEqual(got.body.Formats, tc.want) {
					t.Fatalf("formats = %#v, want %#v", got.body.Formats, tc.want)
				}
			})
		}
	})

	t.Run("force fresh sends zero max age", func(t *testing.T) {
		t.Parallel()
		got, _, err := runExtractCapture(t, okResponse, provider.ExtractQuery{
			URL:        "https://example.com/a",
			ForceFresh: true,
		})
		if err != nil {
			t.Fatalf("Extract() error = %v", err)
		}
		if got.body.MaxAgeSeconds == nil || *got.body.MaxAgeSeconds != 0 {
			t.Fatalf("max_age_seconds = %v, want pointer to 0", got.body.MaxAgeSeconds)
		}
		if raw := string(got.raw); !strings.Contains(raw, `"max_age_seconds":0`) {
			t.Fatalf("raw body = %s, want max_age_seconds 0", raw)
		}
	})

	t.Run("timeout derived from deadline", func(t *testing.T) {
		t.Parallel()
		tests := []struct {
			name    string
			timeout time.Duration
			min     int
			max     int
		}{
			{name: "no deadline defaults to 120000", timeout: 0, min: 120000, max: 120000},
			{name: "short deadline clamps to 1000", timeout: 100 * time.Millisecond, min: 1000, max: 1000},
			{name: "long deadline clamps to 120000", timeout: 10 * time.Minute, min: 120000, max: 120000},
			{name: "deadline tracks remaining budget", timeout: 10 * time.Second, min: 8500, max: 9999},
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				ctx := context.Background()
				if tc.timeout > 0 {
					var cancel context.CancelFunc
					ctx, cancel = context.WithTimeout(ctx, tc.timeout)
					defer cancel()
				}
				got, _, err := runExtractWithContext(t, ctx, okResponse, provider.ExtractQuery{URL: "https://example.com/a"})
				if err != nil {
					t.Fatalf("Extract() error = %v", err)
				}
				if got.body.TimeoutMS < tc.min || got.body.TimeoutMS > tc.max {
					t.Fatalf("timeout_ms = %d, want in [%d, %d]", got.body.TimeoutMS, tc.min, tc.max)
				}
			})
		}
	})
}

func TestExtractResponseMapping(t *testing.T) {
	t.Parallel()

	t.Run("selects matching url and maps metadata", func(t *testing.T) {
		t.Parallel()
		response := `{
			"request_id":"req1",
			"results":[
				{"url":"https://other.test/x","status":{"type":"ok"},"metadata":{"title":"Other"},"markdown":"other"},
				{"url":"https://example.com/a","status":{"type":"ok","status_code":200},"metadata":{"source_url":"https://canonical.test/a","title":"Page Title","description":"Page description","language":"en","author":"Author","published_date":"2026-01-01","origin":"live"},"markdown":"# Body","html":"<h1>Body</h1>","links":["https://link.test"],"highlights":["hl"]}
			],
			"usage":{"tokens":10}
		}`
		_, out, err := runExtractCapture(t, response, provider.ExtractQuery{URL: "https://example.com/a"})
		if err != nil {
			t.Fatalf("Extract() error = %v", err)
		}
		want := provider.ExtractResult{
			URL:         "https://example.com/a",
			Title:       "Page Title",
			Description: "Page description",
			Language:    "en",
			Content:     "# Body",
			Provider:    "perplexity",
		}
		if !reflect.DeepEqual(out, want) {
			t.Fatalf("result = %+v, want %+v", out, want)
		}
	})

	t.Run("falls back to first result and html content", func(t *testing.T) {
		t.Parallel()
		response := `{
			"results":[
				{"url":"https://redirected.test/a","status":{"type":"ok"},"metadata":{"title":"Redirected","description":"Desc","language":"fr","origin":"live"},"markdown":"  \n","html":"<p>Fallback</p>"}
			]
		}`
		_, out, err := runExtractCapture(t, response, provider.ExtractQuery{URL: "https://example.com/a"})
		if err != nil {
			t.Fatalf("Extract() error = %v", err)
		}
		if out.URL != "https://example.com/a" {
			t.Fatalf("URL = %q, want requested URL", out.URL)
		}
		if out.Content != "<p>Fallback</p>" {
			t.Fatalf("Content = %q, want html fallback", out.Content)
		}
		if out.Title != "Redirected" || out.Description != "Desc" || out.Language != "fr" {
			t.Fatalf("metadata mapping = %+v", out)
		}
		if len(out.Warnings) != 0 {
			t.Fatalf("Warnings = %v, want none for live origin", out.Warnings)
		}
	})

	t.Run("cached origin adds warning", func(t *testing.T) {
		t.Parallel()
		response := `{"results":[{"url":"https://example.com/a","status":{"type":"ok"},"metadata":{"title":"T","origin":"cached"},"markdown":"body"}]}`
		_, out, err := runExtractCapture(t, response, provider.ExtractQuery{URL: "https://example.com/a"})
		if err != nil {
			t.Fatalf("Extract() error = %v", err)
		}
		if !reflect.DeepEqual(out.Warnings, []string{"cached"}) {
			t.Fatalf("Warnings = %v, want [cached]", out.Warnings)
		}
	})

	t.Run("default truncation at 8000 chars", func(t *testing.T) {
		t.Parallel()
		body := strings.Repeat("a", 9000)
		response := fmt.Sprintf(`{"results":[{"url":"https://example.com/a","status":{"type":"ok"},"metadata":{"title":"T"},"markdown":%q}]}`, body)
		_, out, err := runExtractCapture(t, response, provider.ExtractQuery{URL: "https://example.com/a"})
		if err != nil {
			t.Fatalf("Extract() error = %v", err)
		}
		if !out.Truncated || len(out.Content) != 8000 {
			t.Fatalf("Truncated=%v len(Content)=%d, want true and 8000", out.Truncated, len(out.Content))
		}
		if out.Content != body[:8000] {
			t.Fatal("Content is not the expected 8000-char prefix")
		}
	})

	t.Run("custom MaxChars truncates", func(t *testing.T) {
		t.Parallel()
		response := `{"results":[{"url":"https://example.com/a","status":{"type":"ok"},"metadata":{"title":"T"},"markdown":"hello world"}]}`
		_, out, err := runExtractCapture(t, response, provider.ExtractQuery{URL: "https://example.com/a", MaxChars: 5})
		if err != nil {
			t.Fatalf("Extract() error = %v", err)
		}
		if out.Content != "hello" || !out.Truncated {
			t.Fatalf("Content=%q Truncated=%v, want hello/true", out.Content, out.Truncated)
		}
		_, out, err = runExtractCapture(t, response, provider.ExtractQuery{URL: "https://example.com/a", MaxChars: 100})
		if err != nil {
			t.Fatalf("Extract() error = %v", err)
		}
		if out.Content != "hello world" || out.Truncated {
			t.Fatalf("Content=%q Truncated=%v, want full content/false", out.Content, out.Truncated)
		}
	})
}

func TestExtractContentErrors(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		status  string
		message string
	}{
		{name: "not_modified", status: "not_modified"},
		{name: "blocked", status: "blocked", message: "blocked by robots"},
		{name: "crawl_timeout", status: "crawl_timeout", message: "timed out"},
		{name: "no_content", status: "no_content"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			response := fmt.Sprintf(`{"results":[{"url":"https://example.com/a","status":{"type":%q,"message":%q,"status_code":500},"metadata":{},"markdown":"some content"}]}`, tc.status, tc.message)
			got, _, err := runExtractCapture(t, response, provider.ExtractQuery{URL: "https://example.com/a"})
			if err == nil {
				t.Fatal("Extract() error = nil, want status failure")
			}
			if got.calls != 1 {
				t.Fatalf("request count = %d, want 1", got.calls)
			}
			var httpErr *provider.HTTPError
			if !errors.As(err, &httpErr) {
				t.Fatalf("error = %v, want *provider.HTTPError", err)
			}
			if httpErr.Provider != "perplexity" || httpErr.Status != 0 || httpErr.Retryable {
				t.Fatalf("HTTPError = %+v, want non-retryable perplexity status error", *httpErr)
			}
			if !strings.Contains(httpErr.Body, tc.status) {
				t.Fatalf("HTTPError.Body = %q, want status type %q", httpErr.Body, tc.status)
			}
			if tc.message != "" && !strings.Contains(httpErr.Body, tc.message) {
				t.Fatalf("HTTPError.Body = %q, want message %q", httpErr.Body, tc.message)
			}
		})
	}

	t.Run("empty content", func(t *testing.T) {
		t.Parallel()
		for _, response := range []string{
			`{"results":[{"url":"https://example.com/a","status":{"type":"ok"},"metadata":{},"markdown":"","html":""}]}`,
			`{"results":[{"url":"https://example.com/a","status":{"type":"ok"},"metadata":{},"markdown":"  \n","html":"\t"}]}`,
		} {
			_, _, err := runExtractCapture(t, response, provider.ExtractQuery{URL: "https://example.com/a"})
			var httpErr *provider.HTTPError
			if !errors.As(err, &httpErr) {
				t.Fatalf("error = %v, want *provider.HTTPError", err)
			}
			if httpErr.Provider != "perplexity" || httpErr.Retryable || !strings.Contains(httpErr.Body, "empty content") {
				t.Fatalf("HTTPError = %+v, want empty content error", *httpErr)
			}
		}
	})

	t.Run("no results", func(t *testing.T) {
		t.Parallel()
		_, _, err := runExtractCapture(t, `{"results":[]}`, provider.ExtractQuery{URL: "https://example.com/a"})
		var httpErr *provider.HTTPError
		if !errors.As(err, &httpErr) {
			t.Fatalf("error = %v, want *provider.HTTPError", err)
		}
		if httpErr.Provider != "perplexity" || httpErr.Retryable || !strings.Contains(httpErr.Body, "no results") {
			t.Fatalf("HTTPError = %+v, want no results error", *httpErr)
		}
	})
}

func TestExtractErrorStatuses(t *testing.T) {
	t.Parallel()

	const okResponse = `{"results":[{"url":"https://example.com/a","status":{"type":"ok"},"metadata":{"title":"T"},"markdown":"body"}]}`

	t.Run("401 rotates keys", func(t *testing.T) {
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
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = io.WriteString(w, `{"error":{"type":"invalid_api_key"}}`)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, okResponse)
		}))
		defer srv.Close()

		pool := keypool.New([]string{"perp-first", "perp-second"})
		p := perplexity.New(perplexity.Config{Keys: pool, BaseURL: srv.URL, Client: srv.Client()})
		out, err := p.Extract(context.Background(), provider.ExtractQuery{URL: "https://example.com/a"})
		if err != nil {
			t.Fatalf("Extract() error = %v", err)
		}
		if out.Content != "body" {
			t.Fatalf("Content = %q, want body", out.Content)
		}
		mu.Lock()
		gotAuths := append([]string(nil), auths...)
		mu.Unlock()
		if want := []string{"Bearer perp-first", "Bearer perp-second"}; !reflect.DeepEqual(gotAuths, want) {
			t.Fatalf("Authorization sequence = %v, want %v", gotAuths, want)
		}
		if got := pool.Failures(0); got != 1 {
			t.Fatalf("Failures(0) = %d, want 1 after 401", got)
		}
		if got := pool.Failures(1); got != 0 {
			t.Fatalf("Failures(1) = %d, want 0", got)
		}
	})

	t.Run("401 stops after two attempts", func(t *testing.T) {
		t.Parallel()
		var (
			mu    sync.Mutex
			auths []string
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			auths = append(auths, r.Header.Get("Authorization"))
			mu.Unlock()
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, "unauthorized")
		}))
		defer srv.Close()

		pool := keypool.New([]string{"k1", "k2", "k3"})
		p := perplexity.New(perplexity.Config{Keys: pool, BaseURL: srv.URL, Client: srv.Client()})
		_, err := p.Extract(context.Background(), provider.ExtractQuery{URL: "https://example.com/a"})
		var httpErr *provider.HTTPError
		if !errors.As(err, &httpErr) || httpErr.Status != http.StatusUnauthorized {
			t.Fatalf("error = %v, want 401 HTTPError", err)
		}
		mu.Lock()
		gotAuths := append([]string(nil), auths...)
		mu.Unlock()
		if want := []string{"Bearer k1", "Bearer k2"}; !reflect.DeepEqual(gotAuths, want) {
			t.Fatalf("Authorization sequence = %v, want %v", gotAuths, want)
		}
	})

	t.Run("429 triggers team cooldown without rotating keys", func(t *testing.T) {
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
				w.Header().Set("Retry-After", "2")
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = io.WriteString(w, "slow down")
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, okResponse)
		}))
		defer srv.Close()

		pool := keypool.New([]string{"perp-first", "perp-second"})
		p := perplexity.New(perplexity.Config{Keys: pool, BaseURL: srv.URL, Client: srv.Client()})
		_, err := p.Extract(context.Background(), provider.ExtractQuery{URL: "https://example.com/a"})
		var httpErr *provider.HTTPError
		if !errors.As(err, &httpErr) {
			t.Fatalf("Extract() error = %v, want *provider.HTTPError", err)
		}
		if httpErr.Provider != "perplexity" || httpErr.Status != http.StatusTooManyRequests ||
			!httpErr.Retryable || httpErr.RetryAfter != 2*time.Second {
			t.Fatalf("HTTPError = %+v, want retryable perplexity 429 with 2s RetryAfter", *httpErr)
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
		if want := []string{"Bearer perp-first"}; !reflect.DeepEqual(gotAuths, want) {
			t.Fatalf("Authorization sequence = %v, want %v (team cooldown must stop key rotation)", gotAuths, want)
		}
		if got := p.AvailableKeys(); got != 1 {
			t.Fatalf("AvailableKeys() = %d, want 1 (first key cooling, second ready)", got)
		}

		_, err = p.Extract(context.Background(), provider.ExtractQuery{URL: "https://example.com/a"})
		if !errors.As(err, &httpErr) {
			t.Fatalf("follow-up Extract() error = %v, want *provider.HTTPError", err)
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

	t.Run("429 request_rate_limit_exceeded is terminal", func(t *testing.T) {
		t.Parallel()
		var requests atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requests.Add(1)
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, `{"error":{"type":"request_rate_limit_exceeded","message":"too many"}}`)
		}))
		defer srv.Close()

		pool := keypool.New([]string{"perp-first", "perp-second"})
		p := perplexity.New(perplexity.Config{Keys: pool, BaseURL: srv.URL, Client: srv.Client()})
		_, err := p.Extract(context.Background(), provider.ExtractQuery{URL: "https://example.com/a"})
		var httpErr *provider.HTTPError
		if !errors.As(err, &httpErr) {
			t.Fatalf("error = %v, want *provider.HTTPError", err)
		}
		if httpErr.Provider != "perplexity" || httpErr.Status != http.StatusTooManyRequests ||
			httpErr.Retryable || httpErr.RetryAfter != 0 || !strings.Contains(httpErr.Body, "request_rate_limit_exceeded") {
			t.Fatalf("HTTPError = %+v, want terminal 429 with detail", *httpErr)
		}
		if got := requests.Load(); got != 1 {
			t.Fatalf("requests = %d, want 1 for terminal 429", got)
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

	t.Run("403 terminal", func(t *testing.T) {
		t.Parallel()
		var requests atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requests.Add(1)
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, `{"error":{"type":"product_not_allowed"}}`)
		}))
		defer srv.Close()

		pool := keypool.New([]string{"perp-first", "perp-second"})
		p := perplexity.New(perplexity.Config{Keys: pool, BaseURL: srv.URL, Client: srv.Client()})
		_, err := p.Extract(context.Background(), provider.ExtractQuery{URL: "https://example.com/a"})
		var httpErr *provider.HTTPError
		if !errors.As(err, &httpErr) {
			t.Fatalf("error = %v, want *provider.HTTPError", err)
		}
		if httpErr.Provider != "perplexity" || httpErr.Status != http.StatusForbidden || httpErr.Retryable {
			t.Fatalf("HTTPError = %+v, want non-retryable 403", *httpErr)
		}
		if got := requests.Load(); got != 1 {
			t.Fatalf("requests = %d, want 1 for terminal 403", got)
		}
		for i := range 2 {
			if got := pool.Failures(i); got != 0 {
				t.Fatalf("Failures(%d) = %d, want 0 for terminal 403", i, got)
			}
		}
		if got := p.AvailableKeys(); got != 2 {
			t.Fatalf("AvailableKeys() = %d, want 2 for terminal 403", got)
		}
	})

	t.Run("400 terminal", func(t *testing.T) {
		t.Parallel()
		var requests atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requests.Add(1)
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":{"type":"invalid_request","message":"bad url"}}`)
		}))
		defer srv.Close()

		pool := keypool.New([]string{"perp-first", "perp-second"})
		p := perplexity.New(perplexity.Config{Keys: pool, BaseURL: srv.URL, Client: srv.Client()})
		_, err := p.Extract(context.Background(), provider.ExtractQuery{URL: "https://example.com/a"})
		var httpErr *provider.HTTPError
		if !errors.As(err, &httpErr) {
			t.Fatalf("error = %v, want *provider.HTTPError", err)
		}
		if httpErr.Provider != "perplexity" || httpErr.Status != http.StatusBadRequest || httpErr.Retryable {
			t.Fatalf("HTTPError = %+v, want non-retryable 400", *httpErr)
		}
		if got := requests.Load(); got != 1 {
			t.Fatalf("requests = %d, want 1 for terminal 400", got)
		}
		if got := p.AvailableKeys(); got != 2 {
			t.Fatalf("AvailableKeys() = %d, want 2 for terminal 400", got)
		}
	})

	t.Run("408 stops on timeout", func(t *testing.T) {
		t.Parallel()
		var requests atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requests.Add(1)
			w.WriteHeader(http.StatusRequestTimeout)
			_, _ = io.WriteString(w, "timeout")
		}))
		defer srv.Close()

		pool := keypool.New([]string{"perp-first", "perp-second"})
		p := perplexity.New(perplexity.Config{Keys: pool, BaseURL: srv.URL, Client: srv.Client()})
		_, err := p.Extract(context.Background(), provider.ExtractQuery{URL: "https://example.com/a"})
		var httpErr *provider.HTTPError
		if !errors.As(err, &httpErr) {
			t.Fatalf("error = %v, want *provider.HTTPError", err)
		}
		if httpErr.Provider != "perplexity" || httpErr.Status != http.StatusRequestTimeout || httpErr.Retryable {
			t.Fatalf("HTTPError = %+v, want non-retryable 408", *httpErr)
		}
		if got := requests.Load(); got != 1 {
			t.Fatalf("requests = %d, want 1 for stopped timeout", got)
		}
	})

	t.Run("500 retries next key", func(t *testing.T) {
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
				_, _ = io.WriteString(w, "oops")
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, okResponse)
		}))
		defer srv.Close()

		pool := keypool.New([]string{"perp-first", "perp-second"})
		p := perplexity.New(perplexity.Config{Keys: pool, BaseURL: srv.URL, Client: srv.Client()})
		out, err := p.Extract(context.Background(), provider.ExtractQuery{URL: "https://example.com/a"})
		if err != nil {
			t.Fatalf("Extract() error = %v", err)
		}
		if out.Content != "body" {
			t.Fatalf("Content = %q, want body", out.Content)
		}
		mu.Lock()
		gotAuths := append([]string(nil), auths...)
		mu.Unlock()
		if want := []string{"Bearer perp-first", "Bearer perp-second"}; !reflect.DeepEqual(gotAuths, want) {
			t.Fatalf("Authorization sequence = %v, want %v", gotAuths, want)
		}
	})
}

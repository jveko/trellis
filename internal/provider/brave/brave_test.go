package brave_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jveko/trellis/internal/keypool"
	"github.com/jveko/trellis/internal/provider"
	"github.com/jveko/trellis/internal/provider/brave"
)

func TestStatusAndCapabilities(t *testing.T) {
	t.Parallel()
	p := brave.New(brave.Config{APIKeys: []string{"k1"}})
	if p.Name() != "brave" {
		t.Fatalf("Name() = %q, want brave", p.Name())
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

func TestSearchRequestMappingAndCount(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		maxInput  int
		wantCount string
	}{
		{name: "explicit count", maxInput: 5, wantCount: "5"},
		{name: "default count", maxInput: 0, wantCount: "10"},
		{name: "minimum count", maxInput: 1, wantCount: "1"},
		{name: "at max count", maxInput: 20, wantCount: "20"},
		{name: "above max clamps to 20", maxInput: 25, wantCount: "20"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			const query = "go lang & more"
			var (
				gotToken       string
				gotQuery       string
				gotCount       string
				gotDecorations string
				gotMethod      string
				gotPath        string
				gotAccept      string
				done           = make(chan struct{})
			)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				defer close(done)
				gotMethod = r.Method
				gotPath = r.URL.Path
				gotToken = r.Header.Get("X-Subscription-Token")
				gotAccept = r.Header.Get("Accept")
				gotQuery = r.URL.Query().Get("q")
				gotCount = r.URL.Query().Get("count")
				gotDecorations = r.URL.Query().Get("text_decorations")
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"web":{"results":[` +
					`{"title":"A","url":"https://a.test","description":"desc a","page_age":"2026-01-01"},` +
					`{"title":"B","url":"https://b.test","description":"desc b","age":"2 days ago"},` +
					`{"title":"C","url":"https://c.test","description":"desc c"},` +
					`{"title":"NoURL","url":"","description":"desc d"}]}}`))
			}))
			defer srv.Close()

			p := brave.New(brave.Config{
				APIKeys: []string{"brave-key"},
				BaseURL: srv.URL + "/",
				Client:  srv.Client(),
			})
			out, err := p.Search(context.Background(), provider.SearchQuery{Query: query, MaxResults: tc.maxInput})
			if err != nil {
				t.Fatalf("Search() error = %v", err)
			}
			<-done
			if gotMethod != http.MethodGet {
				t.Fatalf("method = %s, want GET", gotMethod)
			}
			if gotPath != "/res/v1/web/search" {
				t.Fatalf("path = %s, want /res/v1/web/search", gotPath)
			}
			if gotToken != "brave-key" {
				t.Fatalf("X-Subscription-Token = %q, want brave-key", gotToken)
			}
			if gotAccept != "application/json" {
				t.Fatalf("Accept = %q, want application/json", gotAccept)
			}
			if gotQuery != query {
				t.Fatalf("q param = %q, want %q", gotQuery, query)
			}
			if gotCount != tc.wantCount {
				t.Fatalf("count param = %q, want %q", gotCount, tc.wantCount)
			}
			if gotDecorations != "false" {
				t.Fatalf("text_decorations = %q, want false", gotDecorations)
			}
			if len(out.Results) != 4 {
				t.Fatalf("len(Results) = %d, want 4", len(out.Results))
			}
			want := []provider.SearchResult{
				{Title: "A", URL: "https://a.test", Snippet: "desc a", Published: "2026-01-01", Provider: "brave", Source: "web"},
				{Title: "B", URL: "https://b.test", Snippet: "desc b", Published: "2 days ago", Provider: "brave", Source: "web"},
				{Title: "C", URL: "https://c.test", Snippet: "desc c", Provider: "brave", Source: "web"},
				{Title: "NoURL", URL: "", Snippet: "desc d", Provider: "brave", Source: "web"},
			}
			for i, w := range want {
				got := out.Results[i]
				if !reflect.DeepEqual(got, w) {
					t.Fatalf("result[%d] = %+v, want %+v", i, got, w)
				}
			}
			wantCitations := []provider.Citation{
				{Title: "A", URL: "https://a.test"},
				{Title: "B", URL: "https://b.test"},
				{Title: "C", URL: "https://c.test"},
			}
			if !reflect.DeepEqual(out.Citations, wantCitations) {
				t.Fatalf("Citations = %+v, want %+v", out.Citations, wantCitations)
			}
		})
	}
}

func TestSearchQueryParameters(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name          string
		query         provider.SearchQuery
		wantQuery     string
		wantCount     string
		wantFreshness string
		wantCountry   string
	}{
		{
			name:      "defaults encode query and disable decorations",
			query:     provider.SearchQuery{Query: "go lang & more"},
			wantQuery: "go lang & more",
			wantCount: "10",
		},
		{
			name:      "count above max clamps to 20",
			query:     provider.SearchQuery{Query: "q", MaxResults: 25},
			wantQuery: "q",
			wantCount: "20",
		},
		{
			name:      "count minimum preserved",
			query:     provider.SearchQuery{Query: "q", MaxResults: 1},
			wantQuery: "q",
			wantCount: "1",
		},
		{
			name:          "time range day maps to pd",
			query:         provider.SearchQuery{Query: "q", TimeRange: "day"},
			wantQuery:     "q",
			wantFreshness: "pd",
		},
		{
			name:          "time range week maps to pw",
			query:         provider.SearchQuery{Query: "q", TimeRange: "week"},
			wantQuery:     "q",
			wantFreshness: "pw",
		},
		{
			name:          "time range month maps to pm",
			query:         provider.SearchQuery{Query: "q", TimeRange: "month"},
			wantQuery:     "q",
			wantFreshness: "pm",
		},
		{
			name:          "time range year maps to py",
			query:         provider.SearchQuery{Query: "q", TimeRange: "year"},
			wantQuery:     "q",
			wantFreshness: "py",
		},
		{
			name:          "date range freshness",
			query:         provider.SearchQuery{Query: "q", FromDate: "2026-01-05", ToDate: "2026-02-01"},
			wantQuery:     "q",
			wantFreshness: "2026-01-05to2026-02-01",
		},
		{
			name:          "time range wins over dates",
			query:         provider.SearchQuery{Query: "q", TimeRange: "week", FromDate: "2026-01-05", ToDate: "2026-02-01"},
			wantQuery:     "q",
			wantFreshness: "pw",
		},
		{
			name:      "invalid date range omitted",
			query:     provider.SearchQuery{Query: "q", FromDate: "not-a-date", ToDate: "2026-02-01"},
			wantQuery: "q",
		},
		{
			name:      "partial date range omitted",
			query:     provider.SearchQuery{Query: "q", FromDate: "2026-01-05"},
			wantQuery: "q",
		},
		{
			name:        "country code normalized to ISO",
			query:       provider.SearchQuery{Query: "q", Country: "us"},
			wantQuery:   "q",
			wantCountry: "US",
		},
		{
			name:        "country name normalized to ISO",
			query:       provider.SearchQuery{Query: "q", Country: "United States"},
			wantQuery:   "q",
			wantCountry: "US",
		},
		{
			name:        "country ALL preserved",
			query:       provider.SearchQuery{Query: "q", Country: "all"},
			wantQuery:   "q",
			wantCountry: "ALL",
		},
		{
			name:      "unknown country omitted",
			query:     provider.SearchQuery{Query: "q", Country: "ZZ"},
			wantQuery: "q",
		},
		{
			name:      "exact match wraps query in quotes",
			query:     provider.SearchQuery{Query: "go lang", ExactMatch: true},
			wantQuery: `"go lang"`,
		},
		{
			name:      "exact match does not double quote",
			query:     provider.SearchQuery{Query: `"go lang"`, ExactMatch: true},
			wantQuery: `"go lang"`,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			wantCount := tc.wantCount
			if wantCount == "" {
				wantCount = "10"
			}
			var (
				gotValues url.Values
				done      = make(chan struct{})
			)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				defer close(done)
				gotValues = r.URL.Query()
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"web":{"results":[]}}`))
			}))
			defer srv.Close()

			p := brave.New(brave.Config{
				APIKeys: []string{"brave-key"},
				BaseURL: srv.URL,
				Client:  srv.Client(),
			})
			if _, err := p.Search(context.Background(), tc.query); err != nil {
				t.Fatalf("Search() error = %v", err)
			}
			<-done
			if got := gotValues.Get("q"); got != tc.wantQuery {
				t.Fatalf("q = %q, want %q", got, tc.wantQuery)
			}
			if got := gotValues.Get("count"); got != wantCount {
				t.Fatalf("count = %q, want %q", got, wantCount)
			}
			if got := gotValues.Get("text_decorations"); got != "false" {
				t.Fatalf("text_decorations = %q, want false", got)
			}
			if got := gotValues.Get("freshness"); got != tc.wantFreshness {
				t.Fatalf("freshness = %q, want %q", got, tc.wantFreshness)
			}
			if tc.wantFreshness == "" && gotValues.Has("freshness") {
				t.Fatalf("freshness present = %v, want omitted", gotValues["freshness"])
			}
			if got := gotValues.Get("country"); got != tc.wantCountry {
				t.Fatalf("country = %q, want %q", got, tc.wantCountry)
			}
			if tc.wantCountry == "" && gotValues.Has("country") {
				t.Fatalf("country present = %v, want omitted", gotValues["country"])
			}
		})
	}
}

func TestSearchEmptyResults(t *testing.T) {
	t.Parallel()
	for _, body := range []string{`{"web":{"results":[]}}`, `{}`} {
		t.Run(body, func(t *testing.T) {
			t.Parallel()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(body))
			}))
			defer srv.Close()
			p := brave.New(brave.Config{
				APIKeys: []string{"brave-key"},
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

func TestSearchMultiKeyFailoverOn401And500(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name         string
		status       int
		body         string
		wantFailures uint32
	}{
		{name: "401 unauthorized rotates with failure strike", status: http.StatusUnauthorized, body: "unauthorized", wantFailures: 1},
		{name: "500 server error rotates with failure strike", status: http.StatusInternalServerError, body: "upstream down", wantFailures: 1},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var (
				mu     sync.Mutex
				tokens []string
			)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				tokens = append(tokens, r.Header.Get("X-Subscription-Token"))
				n := len(tokens)
				mu.Unlock()
				if n == 1 {
					w.WriteHeader(tc.status)
					_, _ = w.Write([]byte(tc.body))
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"web":{"results":[{"title":"T","url":"https://t.test","description":"ok"}]}}`))
			}))
			defer srv.Close()

			pool := keypool.New([]string{"brave-first", "brave-second"})
			p := brave.New(brave.Config{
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
			gotTokens := append([]string(nil), tokens...)
			mu.Unlock()
			want := []string{"brave-first", "brave-second"}
			if !reflect.DeepEqual(gotTokens, want) {
				t.Fatalf("X-Subscription-Token sequence = %v, want %v", gotTokens, want)
			}
			if got := pool.Failures(0); got != tc.wantFailures {
				t.Fatalf("Failures(0) = %d, want %d", got, tc.wantFailures)
			}
			if got := pool.Failures(1); got != 0 {
				t.Fatalf("Failures(1) = %d, want 0", got)
			}
			if got := p.AvailableKeys(); got != 1 {
				t.Fatalf("AvailableKeys() = %d, want 1 after key rotation", got)
			}
		})
	}
}

func TestSearch402TriggersTeamCooldown(t *testing.T) {
	t.Parallel()
	var (
		mu     sync.Mutex
		tokens []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		tokens = append(tokens, r.Header.Get("X-Subscription-Token"))
		n := len(tokens)
		mu.Unlock()
		if n == 1 {
			w.WriteHeader(http.StatusPaymentRequired)
			_, _ = w.Write([]byte("no credits"))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"web":{"results":[{"title":"T","url":"https://t.test","description":"ok"}]}}`))
	}))
	defer srv.Close()

	pool := keypool.New([]string{"brave-first", "brave-second"})
	p := brave.New(brave.Config{
		Keys:    pool,
		BaseURL: srv.URL,
		Client:  srv.Client(),
	})
	_, err := p.Search(context.Background(), provider.SearchQuery{Query: "q"})
	var httpErr *provider.HTTPError
	if !errors.As(err, &httpErr) {
		t.Fatalf("Search() error = %v, want *provider.HTTPError", err)
	}
	if httpErr.Provider != "brave" || httpErr.Status != http.StatusPaymentRequired ||
		httpErr.Body != "no credits" || !httpErr.Retryable || httpErr.RetryAfter != 60*time.Second {
		t.Fatalf("HTTPError = %+v, want retryable brave 402 with 60s cooldown", *httpErr)
	}
	if !errors.Is(err, provider.ErrQuotaExhausted) {
		t.Fatalf("errors.Is(err, ErrQuotaExhausted) = false for %v", err)
	}
	if info := provider.ClassifyError(err); info.Code != provider.ErrorCodeQuotaExceeded {
		t.Fatalf("classified error = %+v, want quota_exceeded", info)
	}
	mu.Lock()
	gotTokens := append([]string(nil), tokens...)
	mu.Unlock()
	if want := []string{"brave-first"}; !reflect.DeepEqual(gotTokens, want) {
		t.Fatalf("X-Subscription-Token sequence = %v, want %v (team cooldown must stop key rotation)", gotTokens, want)
	}
	for i := range 2 {
		if got := pool.Failures(i); got != 0 {
			t.Fatalf("Failures(%d) = %d, want 0 after 402", i, got)
		}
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
	mu.Lock()
	gotTokens = append([]string(nil), tokens...)
	mu.Unlock()
	if len(gotTokens) != 1 {
		t.Fatalf("follow-up X-Subscription-Token sequence = %v, want no additional upstream request", gotTokens)
	}
}

func TestSearch422SubscriptionTokenInvalidFailover(t *testing.T) {
	t.Parallel()
	var (
		mu     sync.Mutex
		tokens []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		tokens = append(tokens, r.Header.Get("X-Subscription-Token"))
		n := len(tokens)
		mu.Unlock()
		if n == 1 {
			w.WriteHeader(http.StatusUnprocessableEntity)
			_, _ = w.Write([]byte(`{"error":{"code":"SUBSCRIPTION_TOKEN_INVALID","message":"subscription token invalid"}}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"web":{"results":[{"title":"T","url":"https://t.test","description":"ok"}]}}`))
	}))
	defer srv.Close()

	pool := keypool.New([]string{"brave-first", "brave-second"})
	p := brave.New(brave.Config{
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
	gotTokens := append([]string(nil), tokens...)
	mu.Unlock()
	want := []string{"brave-first", "brave-second"}
	if !reflect.DeepEqual(gotTokens, want) {
		t.Fatalf("X-Subscription-Token sequence = %v, want %v", gotTokens, want)
	}
	if got := pool.Failures(0); got != 1 {
		t.Fatalf("Failures(0) = %d, want 1 after invalid subscription token", got)
	}
	if got := p.AvailableKeys(); got != 1 {
		t.Fatalf("AvailableKeys() = %d, want 1", got)
	}
}

func TestSearch422UnrelatedBodyIsTerminal(t *testing.T) {
	t.Parallel()
	var (
		mu     sync.Mutex
		tokens []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		tokens = append(tokens, r.Header.Get("X-Subscription-Token"))
		mu.Unlock()
		w.WriteHeader(http.StatusUnprocessableEntity)
		_, _ = w.Write([]byte(`{"error":"query is too complex"}`))
	}))
	defer srv.Close()

	pool := keypool.New([]string{"brave-first", "brave-second"})
	p := brave.New(brave.Config{
		Keys:    pool,
		BaseURL: srv.URL,
		Client:  srv.Client(),
	})
	_, err := p.Search(context.Background(), provider.SearchQuery{Query: "q"})
	var httpErr *provider.HTTPError
	if !errors.As(err, &httpErr) {
		t.Fatalf("error = %v, want *provider.HTTPError", err)
	}
	if httpErr.Provider != "brave" || httpErr.Status != http.StatusUnprocessableEntity || httpErr.Retryable {
		t.Fatalf("HTTPError = %+v, want non-retryable brave 422", *httpErr)
	}
	mu.Lock()
	gotTokens := append([]string(nil), tokens...)
	mu.Unlock()
	if !reflect.DeepEqual(gotTokens, []string{"brave-first"}) {
		t.Fatalf("X-Subscription-Token sequence = %v, want only first key", gotTokens)
	}
	if got := pool.Failures(0); got != 0 {
		t.Fatalf("Failures(0) = %d, want 0 for unrelated 422", got)
	}
	if got := p.AvailableKeys(); got != 2 {
		t.Fatalf("AvailableKeys() = %d, want 2 for unrelated 422", got)
	}
}

func TestSearch429RateLimitResetHeader(t *testing.T) {
	t.Parallel()
	var requests int
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests++
		mu.Unlock()
		w.Header().Set("X-RateLimit-Reset", "2, 2")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte("slow down"))
	}))
	defer srv.Close()

	pool := keypool.New([]string{"brave-key"})
	p := brave.New(brave.Config{
		Keys:    pool,
		BaseURL: srv.URL,
		Client:  srv.Client(),
	})
	_, err := p.Search(context.Background(), provider.SearchQuery{Query: "q"})
	var httpErr *provider.HTTPError
	if !errors.As(err, &httpErr) {
		t.Fatalf("error = %v, want *provider.HTTPError", err)
	}
	if httpErr.Provider != "brave" || httpErr.Status != http.StatusTooManyRequests || !httpErr.Retryable {
		t.Fatalf("HTTPError = %+v, want retryable brave 429", *httpErr)
	}
	if httpErr.RetryAfter != 2*time.Second {
		t.Fatalf("HTTPError.RetryAfter = %v, want 2s from X-RateLimit-Reset", httpErr.RetryAfter)
	}
	if httpErr.RetryAfter >= 60*time.Second {
		t.Fatalf("HTTPError.RetryAfter = %v, want shorter than default 60s", httpErr.RetryAfter)
	}
	mu.Lock()
	gotRequests := requests
	mu.Unlock()
	if gotRequests != 1 {
		t.Fatalf("requests = %d, want 1", gotRequests)
	}
	if got := pool.Failures(0); got != 0 {
		t.Fatalf("Failures(0) = %d, want 0 after 429", got)
	}
	wait := pool.RetryAfter()
	if wait <= 0 || wait > 2*time.Second {
		t.Fatalf("RetryAfter() = %v, want in (0, 2s]", wait)
	}
}

func TestSearch429QuotaTerminalVsRateLimited(t *testing.T) {
	t.Parallel()

	t.Run("QUOTA_LIMITED is terminal without key penalty", func(t *testing.T) {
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
			_, _ = w.Write([]byte(`{"error":{"code":"QUOTA_LIMITED"}}`))
		}))
		defer srv.Close()

		pool := keypool.New([]string{"brave-first", "brave-second"})
		p := brave.New(brave.Config{
			Keys:    pool,
			BaseURL: srv.URL,
			Client:  srv.Client(),
		})
		_, err := p.Search(context.Background(), provider.SearchQuery{Query: "q"})
		var httpErr *provider.HTTPError
		if !errors.As(err, &httpErr) {
			t.Fatalf("error = %v, want *provider.HTTPError", err)
		}
		if httpErr.Provider != "brave" || httpErr.Status != http.StatusTooManyRequests ||
			httpErr.Retryable || httpErr.RetryAfter != 0 {
			t.Fatalf("HTTPError = %+v, want non-retryable brave 429", *httpErr)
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

	t.Run("RATE_LIMITED remains retryable with default cooldown", func(t *testing.T) {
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
			_, _ = w.Write([]byte(`{"error":{"code":"RATE_LIMITED"}}`))
		}))
		defer srv.Close()

		pool := keypool.New([]string{"brave-first", "brave-second"})
		p := brave.New(brave.Config{
			Keys:    pool,
			BaseURL: srv.URL,
			Client:  srv.Client(),
		})
		_, err := p.Search(context.Background(), provider.SearchQuery{Query: "q"})
		var httpErr *provider.HTTPError
		if !errors.As(err, &httpErr) {
			t.Fatalf("error = %v, want *provider.HTTPError", err)
		}
		if httpErr.Provider != "brave" || httpErr.Status != http.StatusTooManyRequests ||
			!httpErr.Retryable || httpErr.RetryAfter != time.Second {
			t.Fatalf("HTTPError = %+v, want retryable brave 429 with RetryAfter 1s", *httpErr)
		}
		if !errors.Is(err, provider.ErrRateLimited) {
			t.Fatalf("errors.Is(err, ErrRateLimited) = false for %v", err)
		}
		mu.Lock()
		gotRequests := requests
		mu.Unlock()
		if gotRequests != 1 {
			t.Fatalf("requests = %d, want 1 (team cooldown must not try the next key)", gotRequests)
		}
		for i := range 2 {
			if got := pool.Failures(i); got != 0 {
				t.Fatalf("Failures(%d) = %d, want 0 after 429", i, got)
			}
		}
		if got := p.AvailableKeys(); got != 1 {
			t.Fatalf("AvailableKeys() = %d, want 1 (first key cooling, second ready)", got)
		}
		if wait := pool.RetryAfter(); wait != 0 {
			t.Fatalf("RetryAfter() = %v, want 0 because the second key stays available", wait)
		}
		_, err = p.Search(context.Background(), provider.SearchQuery{Query: "q"})
		if !errors.As(err, &httpErr) {
			t.Fatalf("follow-up Search() error = %v, want *provider.HTTPError", err)
		}
		if httpErr.Status != http.StatusTooManyRequests || !httpErr.Retryable ||
			!strings.Contains(httpErr.Body, "provider team cooldown active") ||
			httpErr.RetryAfter <= 0 || httpErr.RetryAfter > time.Second {
			t.Fatalf("follow-up HTTPError = %+v, want 429 team cooldown with RetryAfter in (0, 1s]", *httpErr)
		}
		mu.Lock()
		gotRequests = requests
		mu.Unlock()
		if gotRequests != 1 {
			t.Fatalf("requests after follow-up = %d, want 1 (team cooldown active)", gotRequests)
		}
	})
}

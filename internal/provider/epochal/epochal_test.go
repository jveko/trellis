package epochal_test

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
	"github.com/jveko/trellis/internal/provider/epochal"
)

type searchRequestBody struct {
	Query           string   `json:"query"`
	NumResults      int      `json:"num_results"`
	Domains         []string `json:"domains"`
	ExcludeDomains  []string `json:"exclude_domains"`
	Location        string   `json:"location"`
	PublishedAfter  string   `json:"published_after"`
	PublishedBefore string   `json:"published_before"`
	Categories      []string `json:"categories"`
	IncludeText     bool     `json:"include_text"`
}

type fetchRequestBody struct {
	URL           string `json:"url"`
	MaxCharacters int    `json:"max_characters"`
}

func TestStatusAndCapabilities(t *testing.T) {
	t.Parallel()
	p := epochal.New(epochal.Config{APIKeys: []string{"k1", "k2"}})
	if p.Name() != "epochal" {
		t.Fatalf("Name() = %q, want epochal", p.Name())
	}
	caps := p.Capabilities()
	for _, want := range []provider.Capability{provider.CapSearch, provider.CapExtract} {
		if !caps.Has(want) {
			t.Fatalf("Capabilities() missing %q: %v", want, caps)
		}
	}
	if caps.Has(provider.CapAnswer) || caps.Has(provider.CapNewsTopic) || caps.Has(provider.CapSocial) {
		t.Fatalf("Capabilities() = %v, want only search/extract", caps)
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

	t.Run("explicit options headers body and result mapping", func(t *testing.T) {
		t.Parallel()
		var (
			gotBody searchRequestBody
			rawBody []byte
			gotKey  string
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
			gotKey = r.Header.Get("x-api-key")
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
			_, _ = io.WriteString(w, `{"request_id":"req-1","results":[`+
				`{"title":"Epochal","url":"https://epochal.test","snippet":"snip","text":"body text","published_at":"2026-02-03T04:05:06Z","domain":"epochal.test","language":"en"},`+
				`{"title":"Fallback","url":"https://fallback.test","snippet":"","text":"fallback text","published_at":"2026-02-04"},`+
				`{"title":"NoURL","url":"","snippet":"no url","text":"ignored text"},`+
				`{"title":"SnippetOnly","url":"https://snippet.test","snippet":"keep me","text":"","published_at":"2026-02-05"}]}`)
		}))
		defer srv.Close()

		p := epochal.New(epochal.Config{
			APIKeys: []string{"epochal-key"},
			BaseURL: srv.URL + "/",
			Client:  srv.Client(),
		})
		out, err := p.Search(context.Background(), provider.SearchQuery{
			Query:          "golang",
			MaxResults:     5,
			Mode:           "news",
			IncludeContent: true,
			IncludeDomains: []string{"go.dev"},
			ExcludeDomains: []string{"spam.test"},
			FromDate:       "2026-01-01",
			ToDate:         "2026-02-01",
			Country:        "united states",
		})
		if err != nil {
			t.Fatalf("Search() error = %v", err)
		}
		<-done
		if gotMeth != http.MethodPost || gotPath != "/v1/search" {
			t.Fatalf("request = %s %s, want POST /v1/search", gotMeth, gotPath)
		}
		if gotKey != "epochal-key" {
			t.Fatalf("x-api-key = %q, want epochal-key", gotKey)
		}
		if gotCT != "application/json" || gotAcc != "application/json" {
			t.Fatalf("headers Content-Type=%q Accept=%q", gotCT, gotAcc)
		}
		if gotBody.Query != "golang" || gotBody.NumResults != 5 ||
			!reflect.DeepEqual(gotBody.Domains, []string{"go.dev"}) ||
			!reflect.DeepEqual(gotBody.ExcludeDomains, []string{"spam.test"}) ||
			gotBody.Location != "US" ||
			gotBody.PublishedAfter != "2026-01-01T00:00:00Z" ||
			gotBody.PublishedBefore != "2026-02-01T23:59:59Z" ||
			!reflect.DeepEqual(gotBody.Categories, []string{"news"}) ||
			!gotBody.IncludeText {
			t.Fatalf("request body = %+v", gotBody)
		}
		raw := string(rawBody)
		for _, wantSub := range []string{
			`"query":"golang"`,
			`"num_results":5`,
			`"domains":["go.dev"]`,
			`"exclude_domains":["spam.test"]`,
			`"location":"US"`,
			`"published_after":"2026-01-01T00:00:00Z"`,
			`"published_before":"2026-02-01T23:59:59Z"`,
			`"categories":["news"]`,
			`"include_text":true`,
		} {
			if !strings.Contains(raw, wantSub) {
				t.Fatalf("raw body = %s, want %s", rawBody, wantSub)
			}
		}
		if len(out.Results) != 4 {
			t.Fatalf("len(Results) = %d, want 4", len(out.Results))
		}
		first := out.Results[0]
		if first.Title != "Epochal" || first.URL != "https://epochal.test" || first.Snippet != "snip" ||
			first.Content != "body text" || first.Published != "2026-02-03T04:05:06Z" ||
			first.Provider != "epochal" || first.Source != "web" {
			t.Fatalf("result[0] = %+v", first)
		}
		if second := out.Results[1]; second.Snippet != "fallback text" || second.Content != "fallback text" ||
			second.Published != "2026-02-04" {
			t.Fatalf("result[1] = %+v, want text snippet fallback and content", second)
		}
		if third := out.Results[2]; third.Snippet != "no url" || third.Content != "ignored text" {
			t.Fatalf("result[2] = %+v, want snippet preserved and text content", third)
		}
		if fourth := out.Results[3]; fourth.Snippet != "keep me" || fourth.Content != "" {
			t.Fatalf("result[3] = %+v, want snippet and empty content", fourth)
		}
		if len(out.Citations) != 3 {
			t.Fatalf("len(Citations) = %d, want 3 non-empty URLs", len(out.Citations))
		}
		for i, want := range []provider.Citation{
			{Title: "Epochal", URL: "https://epochal.test"},
			{Title: "Fallback", URL: "https://fallback.test"},
			{Title: "SnippetOnly", URL: "https://snippet.test"},
		} {
			if out.Citations[i] != want {
				t.Fatalf("Citation[%d] = %+v, want %+v", i, out.Citations[i], want)
			}
		}
	})

	t.Run("defaults omit optional fields and without include content", func(t *testing.T) {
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
			_, _ = io.WriteString(w, `{"results":[{"title":"T","url":"https://t.test","snippet":"snippet text","text":"full text"}]}`)
		}))
		defer srv.Close()

		p := epochal.New(epochal.Config{APIKeys: []string{"epochal-key"}, BaseURL: srv.URL, Client: srv.Client()})
		out, err := p.Search(context.Background(), provider.SearchQuery{Query: "q"})
		if err != nil {
			t.Fatalf("Search() error = %v", err)
		}
		<-done
		if gotBody.Query != "q" || gotBody.NumResults != 10 ||
			gotBody.Domains != nil || gotBody.ExcludeDomains != nil || gotBody.Location != "" ||
			gotBody.PublishedAfter != "" || gotBody.PublishedBefore != "" ||
			gotBody.Categories != nil || gotBody.IncludeText {
			t.Fatalf("request body = %+v, want query q num_results 10 and optional fields omitted", gotBody)
		}
		raw := string(rawBody)
		for _, field := range []string{
			"domains", "exclude_domains", "location", "published_after",
			"published_before", "categories",
		} {
			if strings.Contains(raw, `"`+field+`"`) {
				t.Fatalf("raw body = %s, must omit %s", rawBody, field)
			}
		}
		if len(out.Results) != 1 {
			t.Fatalf("len(Results) = %d, want 1", len(out.Results))
		}
		if res := out.Results[0]; res.Snippet != "snippet text" || res.Content != "" {
			t.Fatalf("result = %+v, want snippet preserved and content omitted without include_content", res)
		}
	})
}

func TestSearchMaxResultsDefaultsAndClamp(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		maxInput  int
		wantCount int
	}{
		{name: "zero uses default", maxInput: 0, wantCount: 10},
		{name: "negative uses default", maxInput: -5, wantCount: 10},
		{name: "one stays one", maxInput: 1, wantCount: 1},
		{name: "limit stays limit", maxInput: 20, wantCount: 20},
		{name: "above limit clamps to 20", maxInput: 21, wantCount: 20},
		{name: "large clamps to 20", maxInput: 100, wantCount: 20},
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
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"results":[]}`)
			}))
			defer srv.Close()

			p := epochal.New(epochal.Config{APIKeys: []string{"epochal-key"}, BaseURL: srv.URL, Client: srv.Client()})
			if _, err := p.Search(context.Background(), provider.SearchQuery{Query: "q", MaxResults: tc.maxInput}); err != nil {
				t.Fatalf("Search() error = %v", err)
			}
			<-done
			if gotBody.NumResults != tc.wantCount {
				t.Fatalf("num_results = %d, want %d", gotBody.NumResults, tc.wantCount)
			}
		})
	}
}

func TestSearchCategories(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name         string
		mode         string
		intent       string
		wantCategory bool
	}{
		{name: "plain search omits categories", mode: "web", intent: "factual", wantCategory: false},
		{name: "mode news", mode: "news", wantCategory: true},
		{name: "intent news", intent: "news", wantCategory: true},
		{name: "intent status", intent: "status", wantCategory: true},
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
				_, _ = io.WriteString(w, `{"results":[]}`)
			}))
			defer srv.Close()

			p := epochal.New(epochal.Config{APIKeys: []string{"epochal-key"}, BaseURL: srv.URL, Client: srv.Client()})
			if _, err := p.Search(context.Background(), provider.SearchQuery{Query: "q", Mode: tc.mode, Intent: tc.intent}); err != nil {
				t.Fatalf("Search() error = %v", err)
			}
			<-done
			raw := string(rawBody)
			if tc.wantCategory {
				if !reflect.DeepEqual(gotBody.Categories, []string{"news"}) || !strings.Contains(raw, `"categories":["news"]`) {
					t.Fatalf("categories = %v raw=%s, want [news]", gotBody.Categories, rawBody)
				}
				return
			}
			if gotBody.Categories != nil || strings.Contains(raw, `"categories"`) {
				t.Fatalf("categories = %v raw=%s, want omitted", gotBody.Categories, rawBody)
			}
		})
	}
}

func TestSearchDateNormalization(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		from       string
		to         string
		wantAfter  string
		wantBefore string
	}{
		{
			name:       "date range uses start and end of day",
			from:       "2026-01-01",
			to:         "2026-02-01",
			wantAfter:  "2026-01-01T00:00:00Z",
			wantBefore: "2026-02-01T23:59:59Z",
		},
		{
			name:       "RFC3339 passes through in UTC",
			from:       "2026-03-04T05:06:07Z",
			to:         "2026-03-04T05:06:07Z",
			wantAfter:  "2026-03-04T05:06:07Z",
			wantBefore: "2026-03-04T05:06:07Z",
		},
		{
			name:       "RFC3339 offsets convert to UTC",
			from:       "2026-03-04T05:06:07+02:00",
			to:         "2026-03-04T05:06:07-02:00",
			wantAfter:  "2026-03-04T03:06:07Z",
			wantBefore: "2026-03-04T07:06:07Z",
		},
		{
			name:       "invalid dates omitted",
			from:       "2026-13-40",
			to:         "not-a-date",
			wantAfter:  "",
			wantBefore: "",
		},
		{
			name:       "from date only",
			from:       "2026-01-05",
			wantAfter:  "2026-01-05T00:00:00Z",
			wantBefore: "",
		},
		{
			name:       "to date only",
			to:         "2026-01-05",
			wantAfter:  "",
			wantBefore: "2026-01-05T23:59:59Z",
		},
		{
			name:       "dates trimmed",
			from:       " 2026-01-05 ",
			to:         "\t2026-01-06\n",
			wantAfter:  "2026-01-05T00:00:00Z",
			wantBefore: "2026-01-06T23:59:59Z",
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
				data, err := io.ReadAll(r.Body)
				if err != nil {
					t.Errorf("read body: %v", err)
				} else if err := json.Unmarshal(data, &gotBody); err != nil {
					t.Errorf("decode body: %v", err)
				}
				rawBody = append([]byte(nil), data...)
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"results":[]}`)
			}))
			defer srv.Close()

			p := epochal.New(epochal.Config{APIKeys: []string{"epochal-key"}, BaseURL: srv.URL, Client: srv.Client()})
			if _, err := p.Search(context.Background(), provider.SearchQuery{Query: "q", FromDate: tc.from, ToDate: tc.to}); err != nil {
				t.Fatalf("Search() error = %v", err)
			}
			<-done
			if gotBody.PublishedAfter != tc.wantAfter || gotBody.PublishedBefore != tc.wantBefore {
				t.Fatalf("published_after=%q published_before=%q, want %q/%q",
					gotBody.PublishedAfter, gotBody.PublishedBefore, tc.wantAfter, tc.wantBefore)
			}
			raw := string(rawBody)
			if tc.wantAfter == "" {
				if strings.Contains(raw, `"published_after"`) {
					t.Fatalf("raw body = %s, must omit published_after", rawBody)
				}
			} else if !strings.Contains(raw, `"published_after":"`+tc.wantAfter+`"`) {
				t.Fatalf("raw body = %s, want published_after %q", rawBody, tc.wantAfter)
			}
			if tc.wantBefore == "" {
				if strings.Contains(raw, `"published_before"`) {
					t.Fatalf("raw body = %s, must omit published_before", rawBody)
				}
			} else if !strings.Contains(raw, `"published_before":"`+tc.wantBefore+`"`) {
				t.Fatalf("raw body = %s, want published_before %q", rawBody, tc.wantBefore)
			}
		})
	}
}

func TestSearchCountryNormalization(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		country string
		want    string
	}{
		{name: "US stays US", country: "US", want: "US"},
		{name: "lowercase code normalized", country: "us", want: "US"},
		{name: "full name maps to code", country: "united states", want: "US"},
		{name: "trimmed full name maps to code", country: "  United States  ", want: "US"},
		{name: "united kingdom maps to GB", country: "united kingdom", want: "GB"},
		{name: "unknown code omitted", country: "ZZ", want: ""},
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
				data, err := io.ReadAll(r.Body)
				if err != nil {
					t.Errorf("read body: %v", err)
				} else if err := json.Unmarshal(data, &gotBody); err != nil {
					t.Errorf("decode body: %v", err)
				}
				rawBody = append([]byte(nil), data...)
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"results":[]}`)
			}))
			defer srv.Close()

			p := epochal.New(epochal.Config{APIKeys: []string{"epochal-key"}, BaseURL: srv.URL, Client: srv.Client()})
			if _, err := p.Search(context.Background(), provider.SearchQuery{Query: "q", Country: tc.country}); err != nil {
				t.Fatalf("Search() error = %v", err)
			}
			<-done
			if gotBody.Location != tc.want {
				t.Fatalf("location = %q, want %q", gotBody.Location, tc.want)
			}
			raw := string(rawBody)
			if tc.want == "" {
				if strings.Contains(raw, `"location"`) {
					t.Fatalf("raw body = %s, must omit location", rawBody)
				}
			} else if !strings.Contains(raw, `"location":"`+tc.want+`"`) {
				t.Fatalf("raw body = %s, want location %q", rawBody, tc.want)
			}
		})
	}
}

func TestSearchErrors(t *testing.T) {
	t.Parallel()

	t.Run("402 exhausts key and triggers team cooldown", func(t *testing.T) {
		t.Parallel()
		var (
			mu       sync.Mutex
			requests int
			keys     []string
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			requests++
			keys = append(keys, r.Header.Get("x-api-key"))
			mu.Unlock()
			w.WriteHeader(http.StatusPaymentRequired)
			_, _ = io.WriteString(w, "no credits")
		}))
		defer srv.Close()

		p := epochal.New(epochal.Config{
			APIKeys: []string{"epochal-first", "epochal-second"},
			BaseURL: srv.URL,
			Client:  srv.Client(),
		})
		_, err := p.Search(context.Background(), provider.SearchQuery{Query: "q"})
		var httpErr *provider.HTTPError
		if !errors.As(err, &httpErr) {
			t.Fatalf("Search() error = %v, want *provider.HTTPError", err)
		}
		if httpErr.Provider != "epochal" || httpErr.Status != http.StatusPaymentRequired ||
			httpErr.Body != "no credits" || !httpErr.Retryable || httpErr.RetryAfter != 60*time.Second {
			t.Fatalf("HTTPError = %+v, want retryable epochal 402 with 60s cooldown", *httpErr)
		}
		if !errors.Is(err, provider.ErrQuotaExhausted) {
			t.Fatalf("errors.Is(err, ErrQuotaExhausted) = false for %v", err)
		}
		if info := provider.ClassifyError(err); info.Code != provider.ErrorCodeQuotaExceeded {
			t.Fatalf("classified error = %+v, want quota_exceeded", info)
		}
		mu.Lock()
		gotRequests, gotKeys := requests, append([]string(nil), keys...)
		mu.Unlock()
		if gotRequests != 1 || !reflect.DeepEqual(gotKeys, []string{"epochal-first"}) {
			t.Fatalf("requests = %d keys = %v, want single request with first key (team cooldown must stop rotation)", gotRequests, gotKeys)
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
		gotRequests = requests
		mu.Unlock()
		if gotRequests != 1 {
			t.Fatalf("follow-up requests = %d, want no additional upstream request", gotRequests)
		}
	})

	t.Run("422 terminal preserves upstream code and does not retry", func(t *testing.T) {
		t.Parallel()
		const body = `{"error":{"code":"query_refused","message":"query refused"},"request_id":"req-422"}`
		var (
			mu       sync.Mutex
			requests int
			keys     []string
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			requests++
			keys = append(keys, r.Header.Get("x-api-key"))
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnprocessableEntity)
			_, _ = io.WriteString(w, body)
		}))
		defer srv.Close()

		p := epochal.New(epochal.Config{
			APIKeys: []string{"epochal-secret-1", "epochal-secret-2"},
			BaseURL: srv.URL,
			Client:  srv.Client(),
		})
		_, err := p.Search(context.Background(), provider.SearchQuery{Query: "q"})
		var httpErr *provider.HTTPError
		if !errors.As(err, &httpErr) {
			t.Fatalf("Search() error = %v, want *provider.HTTPError", err)
		}
		if httpErr.Provider != "epochal" || httpErr.Status != http.StatusUnprocessableEntity ||
			httpErr.Retryable || httpErr.UpstreamCode != "query_refused" || httpErr.RequestID != "req-422" {
			t.Fatalf("HTTPError = %+v, want non-retryable epochal 422 upstream_code query_refused request_id req-422", *httpErr)
		}
		if !strings.Contains(httpErr.Body, "query_refused") {
			t.Fatalf("HTTPError.Body = %q, want upstream error detail preserved", httpErr.Body)
		}
		if info := provider.ClassifyError(err); info.Code != provider.ErrorCodeInvalidRequest || info.UpstreamCode != "query_refused" || info.Retryable {
			t.Fatalf("classified error = %+v, want non-retryable invalid_request with upstream_code query_refused", info)
		}
		if strings.Contains(err.Error(), "epochal-secret") {
			t.Fatalf("error leaked API key: %v", err)
		}
		mu.Lock()
		gotRequests, gotKeys := requests, append([]string(nil), keys...)
		mu.Unlock()
		if gotRequests != 1 || !reflect.DeepEqual(gotKeys, []string{"epochal-secret-1"}) {
			t.Fatalf("requests = %d keys = %v, want single request with first key", gotRequests, gotKeys)
		}
		if got := p.AvailableKeys(); got != 2 {
			t.Fatalf("AvailableKeys() = %d, want 2 (422 must not penalize keys)", got)
		}
	})

	t.Run("429 honors Retry-After and default cooldown", func(t *testing.T) {
		t.Parallel()
		tests := []struct {
			name       string
			retryAfter string
			want       time.Duration
		}{
			{name: "Retry-After seconds", retryAfter: "7", want: 7 * time.Second},
			{name: "missing Retry-After uses default cooldown", retryAfter: "", want: time.Second},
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
					if tc.retryAfter != "" {
						w.Header().Set("Retry-After", tc.retryAfter)
					}
					w.WriteHeader(http.StatusTooManyRequests)
					_, _ = io.WriteString(w, "slow down")
				}))
				defer srv.Close()

				p := epochal.New(epochal.Config{
					APIKeys: []string{"epochal-first", "epochal-second"},
					BaseURL: srv.URL,
					Client:  srv.Client(),
				})
				_, err := p.Search(context.Background(), provider.SearchQuery{Query: "q"})
				var httpErr *provider.HTTPError
				if !errors.As(err, &httpErr) {
					t.Fatalf("Search() error = %v, want *provider.HTTPError", err)
				}
				if httpErr.Provider != "epochal" || httpErr.Status != http.StatusTooManyRequests ||
					httpErr.Body != "slow down" || !httpErr.Retryable || httpErr.RetryAfter != tc.want {
					t.Fatalf("HTTPError = %+v, want retryable epochal 429 with RetryAfter %v", *httpErr, tc.want)
				}
				if !errors.Is(err, provider.ErrRateLimited) {
					t.Fatalf("errors.Is(err, ErrRateLimited) = false for %v", err)
				}
				if info := provider.ClassifyError(err); info.Code != provider.ErrorCodeRateLimited ||
					info.RetryAfterSeconds != int(tc.want/time.Second) {
					t.Fatalf("classified error = %+v, want rate_limited retry_after %ds", info, int(tc.want/time.Second))
				}
				mu.Lock()
				gotRequests := requests
				mu.Unlock()
				if gotRequests != 1 {
					t.Fatalf("requests = %d, want 1 (team cooldown must stop rotation)", gotRequests)
				}
				if got := p.AvailableKeys(); got != 1 {
					t.Fatalf("AvailableKeys() = %d, want 1 while first key cooling down", got)
				}
			})
		}
	})

	t.Run("400 is non-retryable and keeps keys healthy", func(t *testing.T) {
		t.Parallel()
		var (
			mu       sync.Mutex
			requests int
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			requests++
			mu.Unlock()
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, "bad query")
		}))
		defer srv.Close()

		p := epochal.New(epochal.Config{
			APIKeys: []string{"epochal-first", "epochal-second"},
			BaseURL: srv.URL,
			Client:  srv.Client(),
		})
		_, err := p.Search(context.Background(), provider.SearchQuery{Query: "q"})
		var httpErr *provider.HTTPError
		if !errors.As(err, &httpErr) {
			t.Fatalf("Search() error = %v, want *provider.HTTPError", err)
		}
		if httpErr.Provider != "epochal" || httpErr.Status != http.StatusBadRequest ||
			httpErr.Body != "bad query" || httpErr.Retryable {
			t.Fatalf("HTTPError = %+v, want non-retryable epochal 400", *httpErr)
		}
		if info := provider.ClassifyError(err); info.Code != provider.ErrorCodeInvalidRequest || info.Retryable {
			t.Fatalf("classified error = %+v, want non-retryable invalid_request", info)
		}
		mu.Lock()
		gotRequests := requests
		mu.Unlock()
		if gotRequests != 1 {
			t.Fatalf("requests = %d, want 1 (400 must not retry or rotate keys)", gotRequests)
		}
		if got := p.AvailableKeys(); got != 2 {
			t.Fatalf("AvailableKeys() = %d, want 2 (400 must not penalize keys)", got)
		}
	})
}

func TestExtractRequestHeadersAndMaxChars(t *testing.T) {
	t.Parallel()
	const queryURL = "https://request.example/page"
	tests := []struct {
		name       string
		maxInput   int
		forceFresh bool
		wantMax    int
		wantCache  string
	}{
		{name: "zero uses default max chars", maxInput: 0, forceFresh: false, wantMax: 8000, wantCache: "max-age=0"},
		{name: "negative uses default max chars", maxInput: -5, forceFresh: false, wantMax: 8000, wantCache: "max-age=0"},
		{name: "explicit max chars", maxInput: 1234, forceFresh: false, wantMax: 1234, wantCache: "max-age=0"},
		{name: "force fresh sends no-store", maxInput: 100, forceFresh: true, wantMax: 100, wantCache: "no-store"},
		{name: "exact max chars limit", maxInput: 1_000_000, forceFresh: false, wantMax: 1_000_000, wantCache: "max-age=0"},
		{name: "above limit clamps", maxInput: 1_000_001, forceFresh: false, wantMax: 1_000_000, wantCache: "max-age=0"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var (
				gotBody  fetchRequestBody
				gotKey   string
				gotCT    string
				gotAcc   string
				gotCache string
				gotMeth  string
				gotPath  string
				done     = make(chan struct{})
			)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				defer close(done)
				gotMeth = r.Method
				gotPath = r.URL.Path
				gotKey = r.Header.Get("x-api-key")
				gotCT = r.Header.Get("Content-Type")
				gotAcc = r.Header.Get("Accept")
				gotCache = r.Header.Get("Cache-Control")
				data, err := io.ReadAll(r.Body)
				if err != nil {
					t.Errorf("read body: %v", err)
				} else if err := json.Unmarshal(data, &gotBody); err != nil {
					t.Errorf("decode body: %v", err)
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"status":"success","url":"https://request.example/page","content":"ok"}`)
			}))
			defer srv.Close()

			p := epochal.New(epochal.Config{APIKeys: []string{"epochal-key"}, BaseURL: srv.URL, Client: srv.Client()})
			res, err := p.Extract(context.Background(), provider.ExtractQuery{
				URL:        queryURL,
				MaxChars:   tc.maxInput,
				ForceFresh: tc.forceFresh,
			})
			if err != nil {
				t.Fatalf("Extract() error = %v", err)
			}
			<-done
			if gotMeth != http.MethodPost || gotPath != "/v1/fetch" {
				t.Fatalf("request = %s %s, want POST /v1/fetch", gotMeth, gotPath)
			}
			if gotKey != "epochal-key" {
				t.Fatalf("x-api-key = %q, want epochal-key", gotKey)
			}
			if gotCT != "application/json" || gotAcc != "application/json" {
				t.Fatalf("headers Content-Type=%q Accept=%q", gotCT, gotAcc)
			}
			if gotCache != tc.wantCache {
				t.Fatalf("Cache-Control = %q, want %q", gotCache, tc.wantCache)
			}
			if gotBody.URL != queryURL || gotBody.MaxCharacters != tc.wantMax {
				t.Fatalf("request body = %+v, want url %q max_characters %d", gotBody, queryURL, tc.wantMax)
			}
			if res.Provider != "epochal" || res.Content != "ok" {
				t.Fatalf("Extract() = %+v, want provider epochal content ok", res)
			}
		})
	}
}

func TestExtractMappingAndTruncation(t *testing.T) {
	t.Parallel()
	const queryURL = "https://request.example/page"
	tests := []struct {
		name          string
		maxInput      int
		response      string
		wantURL       string
		wantContent   string
		wantLanguage  string
		wantTruncated bool
	}{
		{
			name:          "final_url preferred with metadata",
			maxInput:      100,
			response:      `{"status":"success","url":"https://request.example/page","final_url":"https://final.example/page","title":"Page Title","description":"Page description","language":"en","content":"hello world","truncated":false}`,
			wantURL:       "https://final.example/page",
			wantContent:   "hello world",
			wantLanguage:  "en",
			wantTruncated: false,
		},
		{
			name:          "empty final_url falls back to url",
			maxInput:      100,
			response:      `{"status":"success","url":"https://redirect.example/page","final_url":"","title":"Page Title","description":"Page description","language":"fr","content":"bonjour","truncated":false}`,
			wantURL:       "https://redirect.example/page",
			wantContent:   "bonjour",
			wantLanguage:  "fr",
			wantTruncated: false,
		},
		{
			name:          "missing response urls fall back to query url",
			maxInput:      100,
			response:      `{"status":"success","url":"","final_url":"","title":"Page Title","description":"Page description","language":"de","content":"hallo","truncated":false}`,
			wantURL:       queryURL,
			wantContent:   "hallo",
			wantLanguage:  "de",
			wantTruncated: false,
		},
		{
			name:          "local truncation to max chars",
			maxInput:      4,
			response:      `{"status":"success","final_url":"https://final.example/page","title":"Page Title","description":"Page description","language":"en","content":"abcdef","truncated":false}`,
			wantURL:       "https://final.example/page",
			wantContent:   "abcd",
			wantLanguage:  "en",
			wantTruncated: true,
		},
		{
			name:          "server truncated flag propagates",
			maxInput:      100,
			response:      `{"status":"success","final_url":"https://final.example/page","title":"Page Title","description":"Page description","language":"en","content":"short","truncated":true}`,
			wantURL:       "https://final.example/page",
			wantContent:   "short",
			wantLanguage:  "en",
			wantTruncated: true,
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

			p := epochal.New(epochal.Config{APIKeys: []string{"epochal-key"}, BaseURL: srv.URL, Client: srv.Client()})
			res, err := p.Extract(context.Background(), provider.ExtractQuery{URL: queryURL, MaxChars: tc.maxInput})
			if err != nil {
				t.Fatalf("Extract() error = %v", err)
			}
			if res.URL != tc.wantURL || res.Title != "Page Title" || res.Description != "Page description" ||
				res.Language != tc.wantLanguage || res.Content != tc.wantContent ||
				res.Truncated != tc.wantTruncated || res.Provider != "epochal" {
				t.Fatalf("Extract() = %+v, want url=%q title=Page Title description=Page description language=%q content=%q truncated=%v provider=epochal",
					res, tc.wantURL, tc.wantLanguage, tc.wantContent, tc.wantTruncated)
			}
		})
	}
}

func TestExtractErrors(t *testing.T) {
	t.Parallel()

	t.Run("status error page_error is terminal without retry", func(t *testing.T) {
		t.Parallel()
		tests := []struct {
			name     string
			response string
			wantBody string
		}{
			{
				name:     "site status and message",
				response: `{"status":"error","page_error":{"http_status_code":404,"message":"Not Found"}}`,
				wantBody: "page HTTP 404: Not Found",
			},
			{
				name:     "message without http status",
				response: `{"status":"error","page_error":{"message":"blocked by robots"}}`,
				wantBody: "blocked by robots",
			},
			{
				name:     "error status without page_error",
				response: `{"status":"error"}`,
				wantBody: "fetch failed",
			},
			{
				name:     "non-success status with page_error",
				response: `{"status":"failed","page_error":{"http_status_code":503,"message":"upstream unavailable"}}`,
				wantBody: "page HTTP 503: upstream unavailable",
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
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, tc.response)
				}))
				defer srv.Close()

				p := epochal.New(epochal.Config{
					APIKeys: []string{"epochal-first", "epochal-second"},
					BaseURL: srv.URL,
					Client:  srv.Client(),
				})
				res, err := p.Extract(context.Background(), provider.ExtractQuery{URL: "https://example.com/page", MaxChars: 100})
				var httpErr *provider.HTTPError
				if !errors.As(err, &httpErr) {
					t.Fatalf("Extract() error = %v, want *provider.HTTPError", err)
				}
				if httpErr.Provider != "epochal" || httpErr.Status != 0 ||
					httpErr.Retryable || httpErr.Body != tc.wantBody {
					t.Fatalf("HTTPError = %+v, want non-retryable epochal status 0 body %q", *httpErr, tc.wantBody)
				}
				if res.Content != "" {
					t.Fatalf("Content = %q on failure, want empty", res.Content)
				}
				mu.Lock()
				gotRequests := requests
				mu.Unlock()
				if gotRequests != 1 {
					t.Fatalf("requests = %d, want 1 (page error must not retry or rotate keys)", gotRequests)
				}
				if got := p.AvailableKeys(); got != 2 {
					t.Fatalf("AvailableKeys() = %d, want 2 (page error must not penalize keys)", got)
				}
			})
		}
	})

	t.Run("empty content is a no-content error", func(t *testing.T) {
		t.Parallel()
		tests := []struct {
			name     string
			response string
		}{
			{name: "empty string", response: `{"status":"success","content":""}`},
			{name: "whitespace only", response: `{"status":"success","content":"  \n\t "}`},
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
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, tc.response)
				}))
				defer srv.Close()

				p := epochal.New(epochal.Config{
					APIKeys: []string{"epochal-first", "epochal-second"},
					BaseURL: srv.URL,
					Client:  srv.Client(),
				})
				res, err := p.Extract(context.Background(), provider.ExtractQuery{URL: "https://example.com/page", MaxChars: 100})
				var httpErr *provider.HTTPError
				if !errors.As(err, &httpErr) {
					t.Fatalf("Extract() error = %v, want *provider.HTTPError", err)
				}
				if httpErr.Provider != "epochal" || httpErr.Status != 0 ||
					httpErr.Retryable || httpErr.Body != "empty content" {
					t.Fatalf("HTTPError = %+v, want non-retryable epochal empty content error", *httpErr)
				}
				if res.Content != "" {
					t.Fatalf("Content = %q on failure, want empty", res.Content)
				}
				if info := provider.ClassifyError(err); info.Code != provider.ErrorCodeNoContent || info.Retryable {
					t.Fatalf("classified error = %+v, want non-retryable no_usable_content", info)
				}
				mu.Lock()
				gotRequests := requests
				mu.Unlock()
				if gotRequests != 1 {
					t.Fatalf("requests = %d, want 1 (empty content must not retry)", gotRequests)
				}
				if got := p.AvailableKeys(); got != 2 {
					t.Fatalf("AvailableKeys() = %d, want 2 (empty content must not penalize keys)", got)
				}
			})
		}
	})
}

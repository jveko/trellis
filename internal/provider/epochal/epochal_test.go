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

	"github.com/jveko/trellis/internal/health"
	"github.com/jveko/trellis/internal/keypool"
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

func testMonthsAgo(now time.Time, months int) time.Time {
	target := time.Date(now.Year(), now.Month()-time.Month(months), 1,
		now.Hour(), now.Minute(), now.Second(), now.Nanosecond(), now.Location())
	day := now.Day()
	if last := target.AddDate(0, 1, -1).Day(); day > last {
		day = last
	}
	return time.Date(target.Year(), target.Month(), day,
		now.Hour(), now.Minute(), now.Second(), now.Nanosecond(), now.Location())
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
	if caps.Has(provider.CapAnswer) || caps.Has(provider.CapNewsTopic) {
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
			to:         "2026-03-05T05:06:07Z",
			wantAfter:  "2026-03-04T05:06:07Z",
			wantBefore: "2026-03-05T05:06:07Z",
		},
		{
			name:       "inverted dates are swapped",
			from:       "2026-02-01",
			to:         "2026-01-01",
			wantAfter:  "2026-01-01T00:00:00Z",
			wantBefore: "2026-02-01T23:59:59Z",
		},
		{
			name:       "equal instants are omitted because before must be later",
			from:       "2026-03-04T05:06:07Z",
			to:         "2026-03-04T05:06:07Z",
			wantAfter:  "",
			wantBefore: "",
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
		{name: "unknown two-letter code accepted uppercased", country: "zz", want: "ZZ"},
		{name: "unknown name omitted", country: "atlantis", want: ""},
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

	t.Run("402 cools the key and rotates without team cooldown", func(t *testing.T) {
		t.Parallel()
		var (
			mu       sync.Mutex
			requests int
			keys     []string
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
			_, _ = io.WriteString(w, `{"results":[{"title":"T","url":"https://t.test","snippet":"ok"}]}`)
		}))
		defer srv.Close()

		p := epochal.New(epochal.Config{
			APIKeys: []string{"epochal-first", "epochal-second"},
			BaseURL: srv.URL,
			Client:  srv.Client(),
		})
		out, err := p.Search(context.Background(), provider.SearchQuery{Query: "q"})
		if err != nil {
			t.Fatalf("first Search() error = %v, want rotation past 402", err)
		}
		if len(out.Results) != 1 || out.Results[0].URL != "https://t.test" {
			t.Fatalf("Results = %+v, want one result", out.Results)
		}
		if got := p.AvailableKeys(); got != 1 {
			t.Fatalf("AvailableKeys() = %d, want 1 (first key cooling, second ready)", got)
		}

		if _, err := p.Search(context.Background(), provider.SearchQuery{Query: "q"}); err != nil {
			t.Fatalf("follow-up Search() error = %v, want no team cooldown", err)
		}
		mu.Lock()
		gotRequests, gotKeys := requests, append([]string(nil), keys...)
		mu.Unlock()
		if want := []string{"epochal-first", "epochal-second", "epochal-second"}; gotRequests != 3 || !reflect.DeepEqual(gotKeys, want) {
			t.Fatalf("requests = %d keys = %v, want 3 requests with %v", gotRequests, gotKeys, want)
		}
	})

	t.Run("403 is terminal with team cooldown and does not penalize keys", func(t *testing.T) {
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
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, "forbidden")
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
		if httpErr.Provider != "epochal" || httpErr.Status != http.StatusForbidden ||
			httpErr.Body != "forbidden" || httpErr.Retryable {
			t.Fatalf("HTTPError = %+v, want non-retryable terminal epochal 403", *httpErr)
		}
		if info := provider.ClassifyError(err); info.Code != provider.ErrorCodePermissionDenied || info.Retryable {
			t.Fatalf("classified error = %+v, want non-retryable permission_denied", info)
		}
		if got := p.AvailableKeys(); got != 2 {
			t.Fatalf("AvailableKeys() = %d, want 2 (terminal 403 must not penalize or cool keys)", got)
		}

		_, err = p.Search(context.Background(), provider.SearchQuery{Query: "q"})
		if !errors.As(err, &httpErr) {
			t.Fatalf("follow-up Search() error = %v, want *provider.HTTPError", err)
		}
		if httpErr.Status != http.StatusTooManyRequests || !httpErr.Retryable ||
			!strings.Contains(httpErr.Body, "provider team cooldown active") ||
			httpErr.RetryAfter <= 0 || httpErr.RetryAfter > 5*time.Minute {
			t.Fatalf("follow-up HTTPError = %+v, want 429 team cooldown within 5m", *httpErr)
		}
		mu.Lock()
		gotRequests, gotKeys := requests, append([]string(nil), keys...)
		mu.Unlock()
		if gotRequests != 1 || !reflect.DeepEqual(gotKeys, []string{"epochal-first"}) {
			t.Fatalf("requests = %d keys = %v, want single request with first key", gotRequests, gotKeys)
		}
	})

	t.Run("401 strikes the key and rotates to the next key", func(t *testing.T) {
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
			n := requests
			mu.Unlock()
			if n == 1 {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = io.WriteString(w, "invalid api key")
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"results":[]}`)
		}))
		defer srv.Close()

		p := epochal.New(epochal.Config{
			APIKeys: []string{"epochal-first", "epochal-second"},
			BaseURL: srv.URL,
			Client:  srv.Client(),
		})
		if _, err := p.Search(context.Background(), provider.SearchQuery{Query: "q"}); err != nil {
			t.Fatalf("Search() error = %v, want rotation past 401", err)
		}
		mu.Lock()
		gotRequests, gotKeys := requests, append([]string(nil), keys...)
		mu.Unlock()
		if gotRequests != 2 || !reflect.DeepEqual(gotKeys, []string{"epochal-first", "epochal-second"}) {
			t.Fatalf("requests = %d keys = %v, want rotation to second key after 401", gotRequests, gotKeys)
		}
		if got := p.AvailableKeys(); got != 1 {
			t.Fatalf("AvailableKeys() = %d, want 1 (401 must strike and cool the first key)", got)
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
		if httpErr.Body != "query refused" {
			t.Fatalf("HTTPError.Body = %q, want readable upstream error message", httpErr.Body)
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
			{name: "missing Retry-After uses 10s default cooldown", retryAfter: "", want: 10 * time.Second},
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
				if gotRequests != 2 {
					t.Fatalf("requests = %d, want 2 (both keys attempted and cooled)", gotRequests)
				}
				if got := p.AvailableKeys(); got != 0 {
					t.Fatalf("AvailableKeys() = %d, want 0 while both keys are cooling", got)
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
		{name: "force fresh sends no-store and stale-if-error hint", maxInput: 100, forceFresh: true, wantMax: 100, wantCache: "no-store, stale-if-error=0"},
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
				response: `{"request_id":"req-fetch","status":"error","page_error":{"http_status_code":404,"message":"Not Found"}}`,
				wantBody: "page HTTP 404: Not Found",
			},
			{
				name:     "message without http status",
				response: `{"request_id":"req-fetch","status":"error","page_error":{"message":"blocked by robots"}}`,
				wantBody: "blocked by robots",
			},
			{
				name:     "error status without page_error",
				response: `{"request_id":"req-fetch","status":"error"}`,
				wantBody: "fetch failed",
			},
			{
				name:     "non-success status with page_error",
				response: `{"request_id":"req-fetch","status":"failed","page_error":{"http_status_code":503,"message":"upstream unavailable"}}`,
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
					httpErr.Retryable || httpErr.Body != tc.wantBody || httpErr.RequestID != "req-fetch" {
					t.Fatalf("HTTPError = %+v, want non-retryable epochal status 0 body %q request id req-fetch", *httpErr, tc.wantBody)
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

	t.Run("http error preserves upstream code and request id", func(t *testing.T) {
		t.Parallel()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, `{"error":{"type":"url_not_allowed","message":"This URL can't be fetched.","request_id":"req-403"}}`)
		}))
		defer srv.Close()

		p := epochal.New(epochal.Config{
			APIKeys: []string{"epochal-first", "epochal-second"},
			BaseURL: srv.URL,
			Client:  srv.Client(),
		})
		_, err := p.Extract(context.Background(), provider.ExtractQuery{URL: "https://example.com/page", MaxChars: 100})
		var httpErr *provider.HTTPError
		if !errors.As(err, &httpErr) {
			t.Fatalf("Extract() error = %v, want *provider.HTTPError", err)
		}
		if httpErr.Provider != "epochal" || httpErr.Status != http.StatusForbidden || httpErr.Retryable ||
			httpErr.UpstreamCode != "url_not_allowed" || httpErr.RequestID != "req-403" {
			t.Fatalf("HTTPError = %+v, want non-retryable epochal 403 with upstream code and request id", *httpErr)
		}
		if got := p.AvailableKeys(); got != 2 {
			t.Fatalf("AvailableKeys() = %d, want 2 (403 terminal must not penalize keys)", got)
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

func TestSearchTimeRangeMapping(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name            string
		timeRange       string
		from            string
		to              string
		offset          func(time.Time) time.Time
		wantAfterExact  string
		wantBeforeExact string
		wantAfterEmpty  bool
		wantBeforeEmpty bool
		wantBeforeNow   bool
	}{
		{
			name:          "day maps to relative window ending now",
			timeRange:     "day",
			offset:        func(now time.Time) time.Time { return now.Add(-24 * time.Hour) },
			wantBeforeNow: true,
		},
		{
			name:          "week maps to relative window ending now",
			timeRange:     "week",
			offset:        func(now time.Time) time.Time { return now.Add(-7 * 24 * time.Hour) },
			wantBeforeNow: true,
		},
		{
			name:          "month maps to relative window ending now",
			timeRange:     "month",
			offset:        func(now time.Time) time.Time { return testMonthsAgo(now, 1) },
			wantBeforeNow: true,
		},
		{
			name:          "year maps to relative window ending now",
			timeRange:     "year",
			offset:        func(now time.Time) time.Time { return testMonthsAgo(now, 12) },
			wantBeforeNow: true,
		},
		{
			name:            "FromDate absolute wins over TimeRange",
			timeRange:       "week",
			from:            "2026-01-01",
			wantAfterExact:  "2026-01-01T00:00:00Z",
			wantBeforeEmpty: true,
		},
		{
			name:            "ToDate overrides the relative upper bound",
			timeRange:       "week",
			to:              "2099-01-01",
			offset:          func(now time.Time) time.Time { return now.Add(-7 * 24 * time.Hour) },
			wantBeforeExact: "2099-01-01T23:59:59Z",
		},
		{
			name:            "older absolute ToDate drops conflicting relative window",
			timeRange:       "week",
			to:              "2020-01-01",
			wantAfterEmpty:  true,
			wantBeforeExact: "2020-01-01T23:59:59Z",
		},
		{
			name:            "unknown time range omitted",
			timeRange:       "decade",
			wantAfterEmpty:  true,
			wantBeforeEmpty: true,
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
			before := time.Now().UTC()
			if _, err := p.Search(context.Background(), provider.SearchQuery{
				Query:     "q",
				TimeRange: tc.timeRange,
				FromDate:  tc.from,
				ToDate:    tc.to,
			}); err != nil {
				t.Fatalf("Search() error = %v", err)
			}
			after := time.Now().UTC()
			<-done

			if tc.wantAfterExact != "" && gotBody.PublishedAfter != tc.wantAfterExact {
				t.Fatalf("published_after = %q, want %q", gotBody.PublishedAfter, tc.wantAfterExact)
			}
			if tc.wantAfterEmpty && gotBody.PublishedAfter != "" {
				t.Fatalf("published_after = %q, want omitted", gotBody.PublishedAfter)
			}
			if tc.wantBeforeExact != "" && gotBody.PublishedBefore != tc.wantBeforeExact {
				t.Fatalf("published_before = %q, want %q", gotBody.PublishedBefore, tc.wantBeforeExact)
			}
			if tc.wantBeforeEmpty && gotBody.PublishedBefore != "" {
				t.Fatalf("published_before = %q, want omitted", gotBody.PublishedBefore)
			}
			if tc.offset != nil {
				parsed, err := time.Parse(time.RFC3339, gotBody.PublishedAfter)
				if err != nil {
					t.Fatalf("published_after = %q, want RFC3339: %v", gotBody.PublishedAfter, err)
				}
				earliest := tc.offset(before).Add(-2 * time.Second)
				latest := tc.offset(after).Add(2 * time.Second)
				if parsed.Before(earliest) || parsed.After(latest) {
					t.Fatalf("published_after = %q, want within [%s, %s]",
						gotBody.PublishedAfter, earliest.Format(time.RFC3339), latest.Format(time.RFC3339))
				}
			}
			if tc.wantBeforeNow {
				parsed, err := time.Parse(time.RFC3339, gotBody.PublishedBefore)
				if err != nil {
					t.Fatalf("published_before = %q, want RFC3339: %v", gotBody.PublishedBefore, err)
				}
				if parsed.Before(before.Add(-2*time.Second)) || parsed.After(after.Add(2*time.Second)) {
					t.Fatalf("published_before = %q, want effective upper bound around now", gotBody.PublishedBefore)
				}
			}
		})
	}
}

func TestSearchDomainNormalization(t *testing.T) {
	t.Parallel()

	t.Run("normalizes entries removes overlap and drops invalid", func(t *testing.T) {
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
		_, err := p.Search(context.Background(), provider.SearchQuery{
			Query: "q",
			IncludeDomains: []string{
				"  HTTPS://Go.Dev/docs/  ",
				"go.dev/docs",
				"example.com",
				"",
				"   ",
				"not a domain",
				"ftp://bad.test",
				"bad..test",
				".leading.test",
				"trailing.test..",
				"-hyphen.test",
				"*.wild.test",
				"portsite.test:8080/path?x=1#frag",
			},
			ExcludeDomains: []string{
				"Go.Dev/docs",
				"Spam.Test",
				"https://spam.test/",
				"*spam*",
				"bad..test",
				"example.com:9999/a/b/?x=1",
			},
		})
		if err != nil {
			t.Fatalf("Search() error = %v", err)
		}
		<-done
		wantInclude := []string{"go.dev/docs", "example.com", "portsite.test/path"}
		wantExclude := []string{"spam.test", "*spam*"}
		if !reflect.DeepEqual(gotBody.Domains, wantInclude) {
			t.Fatalf("domains = %v, want %v", gotBody.Domains, wantInclude)
		}
		if !reflect.DeepEqual(gotBody.ExcludeDomains, wantExclude) {
			t.Fatalf("exclude_domains = %v, want %v", gotBody.ExcludeDomains, wantExclude)
		}
	})

	t.Run("literal include overlaps wildcard exclude", func(t *testing.T) {
		t.Parallel()
		tests := []struct {
			name        string
			include     string
			exclude     string
			wantExclude []string
		}{
			{
				name:        "wildcard exclude covers included subdomain",
				include:     "docs.example.com",
				exclude:     "*.example.com",
				wantExclude: nil,
			},
			{
				name:        "wildcard exclude covers included subdomain path",
				include:     "docs.example.com/api",
				exclude:     "*.example.com",
				wantExclude: nil,
			},
			{
				name:        "wildcard exclude path overlaps included path",
				include:     "docs.example.com/api",
				exclude:     "*.example.com/api",
				wantExclude: nil,
			},
			{
				name:        "disjoint wildcard exclude path stays",
				include:     "docs.example.com/docs",
				exclude:     "*.example.com/api",
				wantExclude: []string{"*.example.com/api"},
			},
			{
				name:        "unrelated wildcard exclude stays",
				include:     "docs.example.com",
				exclude:     "*.other.test",
				wantExclude: []string{"*.other.test"},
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
				if _, err := p.Search(context.Background(), provider.SearchQuery{
					Query:          "q",
					IncludeDomains: []string{tc.include},
					ExcludeDomains: []string{tc.exclude},
				}); err != nil {
					t.Fatalf("Search() error = %v", err)
				}
				<-done
				if !reflect.DeepEqual(gotBody.Domains, []string{tc.include}) {
					t.Fatalf("domains = %v, want [%s]", gotBody.Domains, tc.include)
				}
				if !reflect.DeepEqual(gotBody.ExcludeDomains, tc.wantExclude) {
					t.Fatalf("exclude_domains = %v, want %v", gotBody.ExcludeDomains, tc.wantExclude)
				}
			})
		}
	})

	t.Run("caps combined include and exclude at 200 entries", func(t *testing.T) {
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

		var include, exclude []string
		for i := range 250 {
			label := strings.Repeat("a", i/26+1) + string(rune('a'+i%26))
			excludeLabel := strings.Repeat("b", i/26+1) + string(rune('a'+i%26))
			include = append(include, label+".test")
			exclude = append(exclude, excludeLabel+".test")
		}
		p := epochal.New(epochal.Config{APIKeys: []string{"epochal-key"}, BaseURL: srv.URL, Client: srv.Client()})
		if _, err := p.Search(context.Background(), provider.SearchQuery{
			Query:          "q",
			IncludeDomains: include,
			ExcludeDomains: exclude,
		}); err != nil {
			t.Fatalf("Search() error = %v", err)
		}
		<-done
		if len(gotBody.Domains)+len(gotBody.ExcludeDomains) != 200 {
			t.Fatalf("combined domains = %d, want 200", len(gotBody.Domains)+len(gotBody.ExcludeDomains))
		}
		if len(gotBody.Domains) != 100 || len(gotBody.ExcludeDomains) != 100 {
			t.Fatalf("include=%d exclude=%d, want 100/100", len(gotBody.Domains), len(gotBody.ExcludeDomains))
		}
	})
}

func TestSearchQueryTruncation(t *testing.T) {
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
	longQuery := strings.Repeat("é", 1500)
	if _, err := p.Search(context.Background(), provider.SearchQuery{Query: longQuery}); err != nil {
		t.Fatalf("Search() error = %v", err)
	}
	<-done
	if got := gotBody.Query; len([]rune(got)) != 1000 || got != strings.Repeat("é", 1000) {
		t.Fatalf("query length = %d runes, want 1000-rune prefix", len([]rune(got)))
	}
}

func TestSearchIncludeTextBoundAndSnippet(t *testing.T) {
	t.Parallel()
	var (
		gotBody searchRequestBody
		done    = make(chan struct{})
	)
	body := strings.Repeat("a", 60_000)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(done)
		data, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read body: %v", err)
		} else if err := json.Unmarshal(data, &gotBody); err != nil {
			t.Errorf("decode body: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"results":[`+
			`{"title":"Long","url":"https://long.test","snippet":"","text":"`+body+`"},`+
			`{"title":"LongSnippet","url":"https://snippet.test","snippet":"`+strings.Repeat("s", 1000)+`","text":""}]}`)
	}))
	defer srv.Close()

	p := epochal.New(epochal.Config{APIKeys: []string{"epochal-key"}, BaseURL: srv.URL, Client: srv.Client()})
	out, err := p.Search(context.Background(), provider.SearchQuery{Query: "q", IncludeContent: true})
	if err != nil {
		t.Fatalf("Search() error = %v", err)
	}
	<-done
	if !gotBody.IncludeText {
		t.Fatal("include_text = false, want true")
	}
	if len(out.Results) != 2 {
		t.Fatalf("len(Results) = %d, want 2", len(out.Results))
	}
	first := out.Results[0]
	if len([]rune(first.Content)) != 50_000 {
		t.Fatalf("content runes = %d, want 50000", len([]rune(first.Content)))
	}
	if first.Snippet == "" || len([]rune(first.Snippet)) > 300 || first.Snippet == first.Content ||
		!strings.HasPrefix(first.Content, first.Snippet) {
		t.Fatalf("snippet = %q (runes %d), want short prefix excerpt of content", first.Snippet, len([]rune(first.Snippet)))
	}
	second := out.Results[1]
	if len([]rune(second.Snippet)) != 300 {
		t.Fatalf("second snippet runes = %d, want 300", len([]rune(second.Snippet)))
	}
}

func TestExtractStaleSourceWarning(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		source   string
		wantWarn bool
	}{
		{name: "live source has no warning", source: "live", wantWarn: false},
		{name: "cached source within accepted age has no warning", source: "cached", wantWarn: false},
		{name: "stale source warns", source: "stale", wantWarn: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"status":"success","source":"`+tc.source+`","url":"https://example.com/page","content":"ok"}`)
			}))
			defer srv.Close()

			p := epochal.New(epochal.Config{APIKeys: []string{"epochal-key"}, BaseURL: srv.URL, Client: srv.Client()})
			res, err := p.Extract(context.Background(), provider.ExtractQuery{URL: "https://example.com/page", MaxChars: 100})
			if err != nil {
				t.Fatalf("Extract() error = %v", err)
			}
			if !tc.wantWarn {
				if len(res.Warnings) != 0 {
					t.Fatalf("Warnings = %v, want none", res.Warnings)
				}
				return
			}
			if len(res.Warnings) != 1 || !strings.Contains(strings.ToLower(res.Warnings[0]), "stale") ||
				!strings.Contains(strings.ToLower(res.Warnings[0]), "cache") {
				t.Fatalf("Warnings = %v, want clear stale-cache warning", res.Warnings)
			}
			if res.Content != "ok" {
				t.Fatalf("Content = %q, want stale content returned with warning", res.Content)
			}
		})
	}
}

func TestExtract402CoolsKeyWithoutTeamCooldown(t *testing.T) {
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
		if requests == 1 {
			w.WriteHeader(http.StatusPaymentRequired)
			_, _ = io.WriteString(w, "no credits")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"status":"success","final_url":"https://example.com/page","content":"ok"}`)
	}))
	defer srv.Close()

	p := epochal.New(epochal.Config{
		APIKeys: []string{"epochal-first", "epochal-second"},
		BaseURL: srv.URL,
		Client:  srv.Client(),
	})
	res, err := p.Extract(context.Background(), provider.ExtractQuery{URL: "https://example.com/page", MaxChars: 100})
	if err != nil {
		t.Fatalf("first Extract() error = %v, want rotation past 402", err)
	}
	if res.Content != "ok" {
		t.Fatalf("Content = %q, want ok", res.Content)
	}
	if got := p.AvailableKeys(); got != 1 {
		t.Fatalf("AvailableKeys() = %d, want 1 (first key cooling, second ready)", got)
	}
	if _, err := p.Extract(context.Background(), provider.ExtractQuery{URL: "https://example.com/page", MaxChars: 100}); err != nil {
		t.Fatalf("follow-up Extract() error = %v, want no team cooldown", err)
	}
	mu.Lock()
	gotRequests, gotKeys := requests, append([]string(nil), keys...)
	mu.Unlock()
	if want := []string{"epochal-first", "epochal-second", "epochal-second"}; gotRequests != 3 || !reflect.DeepEqual(gotKeys, want) {
		t.Fatalf("requests = %d keys = %v, want 3 requests with %v", gotRequests, gotKeys, want)
	}
}

func TestExtract403TerminalWithTeamCooldown(t *testing.T) {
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
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, "terminal")
	}))
	defer srv.Close()

	p := epochal.New(epochal.Config{
		APIKeys: []string{"epochal-first", "epochal-second"},
		BaseURL: srv.URL,
		Client:  srv.Client(),
	})
	_, err := p.Extract(context.Background(), provider.ExtractQuery{URL: "https://example.com/page", MaxChars: 100})
	var httpErr *provider.HTTPError
	if !errors.As(err, &httpErr) {
		t.Fatalf("Extract() error = %v, want *provider.HTTPError", err)
	}
	if httpErr.Provider != "epochal" || httpErr.Status != http.StatusForbidden || httpErr.Retryable {
		t.Fatalf("HTTPError = %+v, want non-retryable terminal epochal 403", *httpErr)
	}
	if got := p.AvailableKeys(); got != 2 {
		t.Fatalf("AvailableKeys() = %d, want 2 (terminal 403 must not penalize keys)", got)
	}
	_, err = p.Extract(context.Background(), provider.ExtractQuery{URL: "https://example.com/page", MaxChars: 100})
	if !errors.As(err, &httpErr) {
		t.Fatalf("follow-up Extract() error = %v, want *provider.HTTPError", err)
	}
	if httpErr.Status != http.StatusTooManyRequests || !httpErr.Retryable ||
		!strings.Contains(httpErr.Body, "provider team cooldown active") {
		t.Fatalf("follow-up HTTPError = %+v, want 429 team cooldown", *httpErr)
	}
	mu.Lock()
	gotRequests, gotKeys := requests, append([]string(nil), keys...)
	mu.Unlock()
	if gotRequests != 1 || !reflect.DeepEqual(gotKeys, []string{"epochal-first"}) {
		t.Fatalf("requests = %d keys = %v, want single request with first key", gotRequests, gotKeys)
	}
}

func TestExtractEnvelopeFailureSkipsSuccessAccounting(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"request_id":"req-fetch","status":"error","page_error":{"http_status_code":404,"message":"Not Found"}}`)
	}))
	defer srv.Close()

	pool := keypool.NewWithOptions([]keypool.Key{
		{Value: "epochal-first", Fails: 1},
		{Value: "epochal-second"},
	}, keypool.Options{})
	breaker := health.NewCircuitBreaker()
	breaker.Restore(health.BreakerSnapshot{
		State:               "open",
		ConsecutiveFailures: 5,
		OpenedAt:            time.Now().Add(-11 * time.Second),
	})
	p := epochal.New(epochal.Config{
		Keys:    pool,
		Breaker: breaker,
		BaseURL: srv.URL,
		Client:  srv.Client(),
	})
	_, err := p.Extract(context.Background(), provider.ExtractQuery{URL: "https://example.com/page", MaxChars: 100})
	var httpErr *provider.HTTPError
	if !errors.As(err, &httpErr) || httpErr.Status != 0 || httpErr.Body != "page HTTP 404: Not Found" {
		t.Fatalf("error = %v, want neutral epochal envelope error", err)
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
}

func TestExtractEnvelopeErrorRedactsAPIKey(t *testing.T) {
	t.Parallel()
	const secret = "epochal-super-secret-key"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"request_id":"req-`+secret+`","status":"error",`+
			`"page_error":{"http_status_code":403,"message":"blocked key `+secret+`"}}`)
	}))
	defer srv.Close()

	p := epochal.New(epochal.Config{APIKeys: []string{secret}, BaseURL: srv.URL, Client: srv.Client()})
	_, err := p.Extract(context.Background(), provider.ExtractQuery{URL: "https://example.com/page", MaxChars: 100})
	if err == nil {
		t.Fatal("Extract() error = nil, want error")
	}
	var httpErr *provider.HTTPError
	if !errors.As(err, &httpErr) {
		t.Fatalf("Extract() error = %v, want *provider.HTTPError", err)
	}
	for name, value := range map[string]string{
		"error":        err.Error(),
		"Body":         httpErr.Body,
		"RequestID":    httpErr.RequestID,
		"UpstreamCode": httpErr.UpstreamCode,
	} {
		if strings.Contains(value, secret) {
			t.Fatalf("%s leaked API key: %q", name, value)
		}
	}
	if !strings.Contains(httpErr.Body, "page HTTP 403:") || !strings.Contains(httpErr.Body, "[redacted]") {
		t.Fatalf("HTTPError.Body = %q, want status details and redaction marker", httpErr.Body)
	}
	if !strings.HasPrefix(httpErr.RequestID, "req-") {
		t.Fatalf("HTTPError.RequestID = %q, want non-secret metadata preserved", httpErr.RequestID)
	}
}

func TestExtractStaleWarningRedactsAPIKey(t *testing.T) {
	t.Parallel()
	const secret = "epochal-super-secret-key"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"request_id":"req-ok","status":"success","source":"stale-`+secret+`",`+
			`"url":"https://example.com/page","title":"Page","content":"body"}`)
	}))
	defer srv.Close()

	p := epochal.New(epochal.Config{APIKeys: []string{secret}, BaseURL: srv.URL, Client: srv.Client()})
	res, err := p.Extract(context.Background(), provider.ExtractQuery{URL: "https://example.com/page", MaxChars: 100})
	if err != nil {
		t.Fatalf("Extract() error = %v", err)
	}
	if len(res.Warnings) != 1 {
		t.Fatalf("Warnings = %v, want one stale warning", res.Warnings)
	}
	if strings.Contains(res.Warnings[0], secret) {
		t.Fatalf("stale warning leaked API key: %q", res.Warnings[0])
	}
	if !strings.Contains(res.Warnings[0], "[redacted]") {
		t.Fatalf("stale warning = %q, want redaction marker", res.Warnings[0])
	}
}

package you_test

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jveko/trellis/internal/provider"
	"github.com/jveko/trellis/internal/provider/you"
)

type searchRequestBody struct {
	Query           string   `json:"query"`
	Count           int      `json:"count"`
	Freshness       string   `json:"freshness"`
	Country         string   `json:"country"`
	IncludeDomains  []string `json:"include_domains"`
	ExcludeDomains  []string `json:"exclude_domains"`
	BoostDomains    []string `json:"boost_domains"`
	StrictOperators bool     `json:"strict_operators"`
	Extraction      struct {
		ExtractionMode   string `json:"extraction_mode"`
		ExtractionSource string `json:"extraction_source"`
		FullPage         *struct {
			ExtractionFormats []string `json:"extraction_formats"`
		} `json:"full_page"`
		Highlights *struct {
			TotalMaxTokens int `json:"total_max_tokens"`
		} `json:"highlights"`
	} `json:"extraction"`
}

type extractRequestBody struct {
	URL      string `json:"url"`
	FullPage struct {
		ExtractionFormats []string `json:"extraction_formats"`
	} `json:"full_page"`
	ExtractionSource string `json:"extraction_source"`
}

func TestStatusAndCapabilities(t *testing.T) {
	t.Parallel()
	p := you.New(you.Config{APIKeys: []string{"k1", "k2"}})
	if p.Name() != "you" {
		t.Fatalf("Name() = %q, want you", p.Name())
	}
	caps := p.Capabilities()
	for _, want := range []provider.Capability{provider.CapSearch, provider.CapExtract} {
		if !caps.Has(want) {
			t.Fatalf("Capabilities() missing %q: %v", want, caps)
		}
	}
	for _, unwanted := range []provider.Capability{provider.CapAnswer, provider.CapNewsTopic} {
		if caps.Has(unwanted) {
			t.Fatalf("Capabilities() = %v, want only search/extract", caps)
		}
	}
	if got := p.AvailableKeys(); got != 2 {
		t.Fatalf("AvailableKeys() = %d, want 2", got)
	}
	if got := p.CircuitState(); got != "closed" {
		t.Fatalf("CircuitState() = %q, want closed", got)
	}
}

func TestSearchRequestAndCount(t *testing.T) {
	t.Parallel()

	t.Run("explicit options and headers", func(t *testing.T) {
		t.Parallel()
		var (
			gotBody searchRequestBody
			rawBody []byte
			gotKey  string
			gotAuth string
			gotCT   string
			gotPath string
			gotMeth string
			done    = make(chan struct{})
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			defer close(done)
			gotMeth = r.Method
			gotPath = r.URL.Path
			gotKey = r.Header.Get("X-API-Key")
			gotAuth = r.Header.Get("Authorization")
			gotCT = r.Header.Get("Content-Type")
			data, err := io.ReadAll(r.Body)
			if err != nil {
				t.Errorf("read body: %v", err)
			} else if err := json.Unmarshal(data, &gotBody); err != nil {
				t.Errorf("decode body: %v", err)
			}
			rawBody = append([]byte(nil), data...)
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"results":{"web":[]}}`)
		}))
		defer srv.Close()

		p := you.New(you.Config{
			APIKeys: []string{"you-key"},
			BaseURL: srv.URL + "/",
			Client:  srv.Client(),
		})
		_, err := p.Search(context.Background(), provider.SearchQuery{
			Query:          "golang",
			MaxResults:     5,
			IncludeContent: true,
			IncludeDomains: []string{"go.dev"},
			ExcludeDomains: []string{"spam.test"},
			FromDate:       "2026-01-01",
			ToDate:         "2026-02-01",
			Country:        "US",
		})
		if err != nil {
			t.Fatalf("Search() error = %v", err)
		}
		<-done
		if gotMeth != http.MethodPost || gotPath != "/v1/search" {
			t.Fatalf("request = %s %s, want POST /v1/search", gotMeth, gotPath)
		}
		if gotKey != "you-key" {
			t.Fatalf("X-API-Key = %q, want you-key", gotKey)
		}
		if gotAuth != "" {
			t.Fatalf("Authorization = %q, must not use Bearer auth", gotAuth)
		}
		if gotCT != "application/json" {
			t.Fatalf("Content-Type = %q, want application/json", gotCT)
		}
		if gotBody.Query != "golang" || gotBody.Count != 5 ||
			gotBody.Freshness != "2026-01-01to2026-02-01" ||
			gotBody.Country != "US" {
			t.Fatalf("request body = %+v", gotBody)
		}
		if !reflect.DeepEqual(gotBody.IncludeDomains, []string{"go.dev"}) {
			t.Fatalf("include_domains = %v, want [go.dev] (strict allowlist wins over exclude)", gotBody.IncludeDomains)
		}
		if gotBody.ExcludeDomains != nil {
			t.Fatalf("exclude_domains = %v, want omitted when include_domains is set", gotBody.ExcludeDomains)
		}
		if gotBody.BoostDomains != nil {
			t.Fatalf("boost_domains = %v, want omitted (never downgrade include domains to boost)", gotBody.BoostDomains)
		}
		if gotBody.StrictOperators {
			t.Fatalf("strict_operators = %v, want false by default", gotBody.StrictOperators)
		}
		ext := gotBody.Extraction
		if ext.ExtractionMode != "full_page" || ext.ExtractionSource != "blend" ||
			ext.Highlights != nil || ext.FullPage == nil ||
			!reflect.DeepEqual(ext.FullPage.ExtractionFormats, []string{"markdown"}) {
			t.Fatalf("extraction = %+v, want full_page blend markdown", ext)
		}
		raw := string(rawBody)
		if !strings.Contains(raw, `"include_domains":["go.dev"]`) {
			t.Fatalf("raw body = %s, want include_domains allowlist", rawBody)
		}
		if strings.Contains(raw, `"exclude_domains"`) || strings.Contains(raw, `"boost_domains"`) {
			t.Fatalf("raw body = %s, must omit exclude_domains and boost_domains", rawBody)
		}
		if strings.Contains(raw, `"strict_operators"`) {
			t.Fatalf("raw body = %s, must omit strict_operators when false", rawBody)
		}
		if !strings.Contains(raw, `"extraction_source":"blend"`) {
			t.Fatalf("raw body = %s, want extraction_source blend", rawBody)
		}
	})

	t.Run("domain list modes", func(t *testing.T) {
		t.Parallel()
		tests := []struct {
			name    string
			include []string
			exclude []string
			wantInc []string
			wantExc []string
			wantBst []string
		}{
			{
				name:    "include only",
				include: []string{"go.dev", "golang.org"},
				wantInc: []string{"go.dev", "golang.org"},
			},
			{
				name:    "exclude only",
				exclude: []string{"spam.test"},
				wantExc: []string{"spam.test"},
			},
			{
				name:    "both keep include allowlist and drop exclude",
				include: []string{"go.dev"},
				exclude: []string{"spam.test"},
				wantInc: []string{"go.dev"},
			},
			{
				name:    "blank-only include falls through to exclude",
				include: []string{"", "   ", "\t"},
				exclude: []string{" spam.test ", "spam.test", "keep.test"},
				wantExc: []string{"spam.test", "keep.test"},
			},
			{
				name:    "include trims filters and dedupes",
				include: []string{" go.dev ", "go.dev", "", "golang.org"},
				exclude: []string{"spam.test"},
				wantInc: []string{"go.dev", "golang.org"},
			},
			{
				name:    "exclude trims filters and dedupes",
				exclude: []string{" spam.test ", "spam.test", "", "other.test"},
				wantExc: []string{"spam.test", "other.test"},
			},
			{
				name: "none omitted",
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
					_, _ = io.WriteString(w, `{"results":{"web":[]}}`)
				}))
				defer srv.Close()

				p := you.New(you.Config{
					APIKeys: []string{"you-key"},
					BaseURL: srv.URL,
					Client:  srv.Client(),
				})
				if _, err := p.Search(context.Background(), provider.SearchQuery{
					Query:          "q",
					IncludeDomains: tc.include,
					ExcludeDomains: tc.exclude,
				}); err != nil {
					t.Fatalf("Search() error = %v", err)
				}
				<-done
				if !reflect.DeepEqual(gotBody.IncludeDomains, tc.wantInc) ||
					!reflect.DeepEqual(gotBody.ExcludeDomains, tc.wantExc) ||
					!reflect.DeepEqual(gotBody.BoostDomains, tc.wantBst) {
					t.Fatalf("domains include=%v exclude=%v boost=%v, want %v/%v/%v",
						gotBody.IncludeDomains, gotBody.ExcludeDomains, gotBody.BoostDomains,
						tc.wantInc, tc.wantExc, tc.wantBst)
				}
				raw := string(rawBody)
				if len(tc.wantInc) == 0 && strings.Contains(raw, `"include_domains"`) {
					t.Fatalf("raw body = %s, must omit include_domains", rawBody)
				}
				if len(tc.wantInc) > 0 && !strings.Contains(raw, `"include_domains"`) {
					t.Fatalf("raw body = %s, want include_domains", rawBody)
				}
				if len(tc.wantExc) == 0 && strings.Contains(raw, `"exclude_domains"`) {
					t.Fatalf("raw body = %s, must omit exclude_domains", rawBody)
				}
				if len(tc.wantBst) == 0 && strings.Contains(raw, `"boost_domains"`) {
					t.Fatalf("raw body = %s, must omit boost_domains", rawBody)
				}
			})
		}
	})

	t.Run("both include and exclude keep include request and post-filter results", func(t *testing.T) {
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
			_, _ = io.WriteString(w, `{"results":{"web":[`+
				`{"url":"https://go.dev/doc","title":"Allowed","description":"a"},`+
				`{"url":"https://spam.test/x","title":"Spam","description":"s"},`+
				`{"url":"https://sub.spam.test/y","title":"SubSpam","description":"s"},`+
				`{"url":"https://evil.test/q","title":"Evil","description":"e"},`+
				`{"url":"https://port.test:8443/x","title":"Port","description":"p"},`+
				`{"url":"https://sub.wildport.test/v","title":"WildPort","description":"w"},`+
				`{"url":"https://nested.go.dev/z","title":"Nested","description":"n"}`+
				`]}}`)
		}))
		defer srv.Close()

		p := you.New(you.Config{
			APIKeys: []string{"you-key"},
			BaseURL: srv.URL,
			Client:  srv.Client(),
		})
		out, err := p.Search(context.Background(), provider.SearchQuery{
			Query:          "q",
			IncludeDomains: []string{"go.dev"},
			ExcludeDomains: []string{" SPAM.test ", "spam.test", "https://*.evil.test", "port.test:8443/docs", "*.wildport.test:443/ignored"},
		})
		if err != nil {
			t.Fatalf("Search() error = %v", err)
		}
		<-done
		if !reflect.DeepEqual(gotBody.IncludeDomains, []string{"go.dev"}) {
			t.Fatalf("include_domains = %v, want [go.dev]", gotBody.IncludeDomains)
		}
		if gotBody.ExcludeDomains != nil {
			t.Fatalf("exclude_domains = %v, want omitted from request when include_domains is set", gotBody.ExcludeDomains)
		}
		raw := string(rawBody)
		if !strings.Contains(raw, `"include_domains":["go.dev"]`) || strings.Contains(raw, `"exclude_domains"`) {
			t.Fatalf("raw body = %s, want include_domains only", rawBody)
		}
		wantURLs := []string{"https://go.dev/doc", "https://nested.go.dev/z"}
		gotURLs := make([]string, 0, len(out.Results))
		for _, result := range out.Results {
			gotURLs = append(gotURLs, result.URL)
		}
		if !reflect.DeepEqual(gotURLs, wantURLs) {
			t.Fatalf("result URLs = %v, want excluded domains filtered locally to %v", gotURLs, wantURLs)
		}
		wantCitations := []provider.Citation{
			{Title: "Allowed", URL: "https://go.dev/doc"},
			{Title: "Nested", URL: "https://nested.go.dev/z"},
		}
		if !reflect.DeepEqual(out.Citations, wantCitations) {
			t.Fatalf("Citations = %+v, want %+v", out.Citations, wantCitations)
		}
	})

	t.Run("domain list caps", func(t *testing.T) {
		t.Parallel()
		run := func(t *testing.T, include, exclude []string) searchRequestBody {
			t.Helper()
			var (
				mu      sync.Mutex
				gotBody searchRequestBody
			)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body searchRequestBody
				data, err := io.ReadAll(r.Body)
				if err != nil {
					t.Errorf("read body: %v", err)
				} else if err := json.Unmarshal(data, &body); err != nil {
					t.Errorf("decode body: %v", err)
				}
				mu.Lock()
				gotBody = body
				mu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"results":{"web":[]}}`)
			}))
			defer srv.Close()

			p := you.New(you.Config{
				APIKeys: []string{"you-key"},
				BaseURL: srv.URL,
				Client:  srv.Client(),
			})
			if _, err := p.Search(context.Background(), provider.SearchQuery{
				Query:          "q",
				IncludeDomains: include,
				ExcludeDomains: exclude,
			}); err != nil {
				t.Fatalf("Search() error = %v", err)
			}
			mu.Lock()
			body := gotBody
			mu.Unlock()
			return body
		}

		t.Run("include cap wins when both supplied", func(t *testing.T) {
			t.Parallel()
			body := run(t, makeSequence("inc", 501), makeSequence("exc", 5001))
			if len(body.IncludeDomains) != 500 {
				t.Fatalf("len(include_domains) = %d, want 500", len(body.IncludeDomains))
			}
			if !reflect.DeepEqual(body.IncludeDomains[:2], []string{"inc-0", "inc-1"}) {
				t.Fatalf("include_domains prefix = %v", body.IncludeDomains[:2])
			}
			if body.ExcludeDomains != nil || body.BoostDomains != nil {
				t.Fatalf("exclude=%v boost=%v, want both omitted when include supplied", body.ExcludeDomains, body.BoostDomains)
			}
		})

		t.Run("exclude-only cap", func(t *testing.T) {
			t.Parallel()
			body := run(t, nil, makeSequence("exc", 5001))
			if len(body.ExcludeDomains) != 5000 {
				t.Fatalf("len(exclude_domains) = %d, want 5000", len(body.ExcludeDomains))
			}
			if !reflect.DeepEqual(body.ExcludeDomains[:2], []string{"exc-0", "exc-1"}) {
				t.Fatalf("exclude_domains prefix = %v", body.ExcludeDomains[:2])
			}
			if body.IncludeDomains != nil || body.BoostDomains != nil {
				t.Fatalf("include=%v boost=%v, want both omitted when exclude only", body.IncludeDomains, body.BoostDomains)
			}
		})

		t.Run("normalizes before cap", func(t *testing.T) {
			t.Parallel()
			include := append([]string{"", "inc-0", " inc-0 "}, makeSequence("inc", 500)...)
			body := run(t, include, nil)
			if len(body.IncludeDomains) != 500 {
				t.Fatalf("len(include_domains) = %d, want 500 after trims/dedupe before cap", len(body.IncludeDomains))
			}
			if !reflect.DeepEqual(body.IncludeDomains[:2], []string{"inc-0", "inc-1"}) ||
				body.IncludeDomains[499] != "inc-499" {
				t.Fatalf("include_domains = %v...%v, want inc-0..inc-499", body.IncludeDomains[:2], body.IncludeDomains[499])
			}
		})
	})

	t.Run("count default clamp and highlights cap", func(t *testing.T) {
		t.Parallel()
		tests := []struct {
			name           string
			maxResults     int
			includeContent bool
			forceFresh     bool
			wantCount      int
		}{
			{name: "default zero", maxResults: 0, wantCount: 10},
			{name: "negative defaults", maxResults: -5, wantCount: 10},
			{name: "minimum one", maxResults: 1, wantCount: 1},
			{name: "highlights at cap", maxResults: 50, wantCount: 50},
			{name: "highlights above cap clamps to 50", maxResults: 75, wantCount: 50},
			{name: "full page preserves above highlights cap", maxResults: 75, includeContent: true, wantCount: 75},
			{name: "force fresh full page preserves above highlights cap", maxResults: 75, forceFresh: true, wantCount: 75},
			{name: "full page above api max clamps to 100", maxResults: 150, includeContent: true, wantCount: 100},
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
					_, _ = io.WriteString(w, `{"results":{"web":[]}}`)
				}))
				defer srv.Close()

				p := you.New(you.Config{
					APIKeys: []string{"you-key"},
					BaseURL: srv.URL,
					Client:  srv.Client(),
				})
				if _, err := p.Search(context.Background(), provider.SearchQuery{
					Query:          "q",
					MaxResults:     tc.maxResults,
					IncludeContent: tc.includeContent,
					ForceFresh:     tc.forceFresh,
				}); err != nil {
					t.Fatalf("Search() error = %v", err)
				}
				<-done
				if gotBody.Count != tc.wantCount {
					t.Fatalf("count = %d, want %d", gotBody.Count, tc.wantCount)
				}
			})
		}
	})

	t.Run("freshness time range and date range", func(t *testing.T) {
		t.Parallel()
		tests := []struct {
			name      string
			timeRange string
			from      string
			to        string
			want      string
		}{
			{name: "day", timeRange: "day", want: "day"},
			{name: "week", timeRange: "week", want: "week"},
			{name: "month", timeRange: "month", want: "month"},
			{name: "year", timeRange: "year", want: "year"},
			{name: "time range trimmed and lowercased", timeRange: " Week ", want: "week"},
			{name: "time range wins over dates", timeRange: "month", from: "2026-01-01", to: "2026-02-01", want: "month"},
			{name: "valid date range", from: "2026-01-01", to: "2026-02-01", want: "2026-01-01to2026-02-01"},
			{name: "trimmed valid date range", from: " 2026-01-05 ", to: "\t2026-01-06\n", want: "2026-01-05to2026-01-06"},
			{name: "invalid date range omitted", from: "2026-13-40", to: "not-a-date", want: ""},
			{name: "from only synthesizes open-ended range", from: "2026-01-05", want: "2026-01-05to2100-12-31"},
			{name: "to only synthesizes open-ended range", to: "2026-01-05", want: "1970-01-01to2026-01-05"},
			{name: "invalid from with valid to uses open start", from: "not-a-date", to: "2026-01-05", want: "1970-01-01to2026-01-05"},
			{name: "unknown time range falls back to dates", timeRange: "decade", from: "2026-01-01", to: "2026-02-01", want: "2026-01-01to2026-02-01"},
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
					_, _ = io.WriteString(w, `{"results":{"web":[]}}`)
				}))
				defer srv.Close()

				p := you.New(you.Config{
					APIKeys: []string{"you-key"},
					BaseURL: srv.URL,
					Client:  srv.Client(),
				})
				if _, err := p.Search(context.Background(), provider.SearchQuery{
					Query:     "q",
					TimeRange: tc.timeRange,
					FromDate:  tc.from,
					ToDate:    tc.to,
				}); err != nil {
					t.Fatalf("Search() error = %v", err)
				}
				<-done
				if gotBody.Freshness != tc.want {
					t.Fatalf("freshness = %q, want %q", gotBody.Freshness, tc.want)
				}
				if tc.want == "" && strings.Contains(string(rawBody), `"freshness"`) {
					t.Fatalf("raw body = %s, must omit freshness", rawBody)
				}
			})
		}
	})

	t.Run("country enum filtering", func(t *testing.T) {
		t.Parallel()
		tests := []struct {
			name    string
			country string
			want    string
		}{
			{name: "US code", country: "US", want: "US"},
			{name: "lowercase normalized", country: "us", want: "US"},
			{name: "full name normalized", country: "United States", want: "US"},
			{name: "supported DE code", country: "de", want: "DE"},
			{name: "supported UK maps to GB", country: "UK", want: "GB"},
			{name: "supported JP", country: "JP", want: "JP"},
			{name: "ALL omitted", country: "ALL", want: ""},
			{name: "unsupported valid ISO omitted", country: "SG", want: ""},
			{name: "unknown omitted", country: "ZZ", want: ""},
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
					_, _ = io.WriteString(w, `{"results":{"web":[]}}`)
				}))
				defer srv.Close()

				p := you.New(you.Config{
					APIKeys: []string{"you-key"},
					BaseURL: srv.URL,
					Client:  srv.Client(),
				})
				if _, err := p.Search(context.Background(), provider.SearchQuery{
					Query:   "q",
					Country: tc.country,
				}); err != nil {
					t.Fatalf("Search() error = %v", err)
				}
				<-done
				if gotBody.Country != tc.want {
					t.Fatalf("country = %q, want %q", gotBody.Country, tc.want)
				}
				if tc.want == "" && strings.Contains(string(rawBody), `"country"`) {
					t.Fatalf("raw body = %s, must omit country", rawBody)
				}
			})
		}
	})

	t.Run("extraction highlights vs full page", func(t *testing.T) {
		t.Parallel()
		tests := []struct {
			name           string
			includeContent bool
			forceFresh     bool
			wantMode       string
			wantSource     string
		}{
			{name: "highlights extraction", wantMode: "highlights"},
			{name: "highlights force fresh switches to full page fetch", forceFresh: true, wantMode: "full_page", wantSource: "fetch"},
			{name: "full page extraction keeps blend", includeContent: true, wantMode: "full_page", wantSource: "blend"},
			{name: "full page force fresh fetches live", includeContent: true, forceFresh: true, wantMode: "full_page", wantSource: "fetch"},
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
					_, _ = io.WriteString(w, `{"results":{"web":[]}}`)
				}))
				defer srv.Close()

				p := you.New(you.Config{
					APIKeys: []string{"you-key"},
					BaseURL: srv.URL,
					Client:  srv.Client(),
				})
				if _, err := p.Search(context.Background(), provider.SearchQuery{
					Query:          "q",
					IncludeContent: tc.includeContent,
					ForceFresh:     tc.forceFresh,
				}); err != nil {
					t.Fatalf("Search() error = %v", err)
				}
				<-done
				raw := string(rawBody)
				if strings.Contains(raw, "crawl_timeout") {
					t.Fatalf("raw body = %s, must not send crawl_timeout", rawBody)
				}
				ext := gotBody.Extraction
				if tc.wantMode == "full_page" {
					if ext.ExtractionMode != "full_page" || ext.ExtractionSource != tc.wantSource ||
						ext.FullPage == nil || !reflect.DeepEqual(ext.FullPage.ExtractionFormats, []string{"markdown"}) ||
						ext.Highlights != nil {
						t.Fatalf("extraction = %+v, want full_page source %q markdown", ext, tc.wantSource)
					}
					if !strings.Contains(raw, `"extraction_source":"`+tc.wantSource+`"`) {
						t.Fatalf("raw body = %s, want extraction_source %q", rawBody, tc.wantSource)
					}
					if strings.Contains(raw, `"highlights"`) {
						t.Fatalf("raw body = %s, must omit highlights", rawBody)
					}
					return
				}
				if ext.ExtractionMode != "highlights" || ext.ExtractionSource != "" ||
					ext.FullPage != nil || ext.Highlights == nil || ext.Highlights.TotalMaxTokens != 8192 {
					t.Fatalf("extraction = %+v, want highlights total_max_tokens 8192", ext)
				}
				if strings.Contains(raw, `"extraction_source"`) {
					t.Fatalf("raw body = %s, must omit extraction_source for highlights", rawBody)
				}
				if strings.Contains(raw, `"full_page"`) {
					t.Fatalf("raw body = %s, must omit full_page for highlights", rawBody)
				}
				if !strings.Contains(raw, `"total_max_tokens":8192`) {
					t.Fatalf("raw body = %s, want total_max_tokens 8192", rawBody)
				}
			})
		}
	})
}

func TestSearchExactMatchStrictOperators(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		exactMatch bool
	}{
		{name: "false omits strict operators", exactMatch: false},
		{name: "true sets strict operators", exactMatch: true},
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
				_, _ = io.WriteString(w, `{"results":{"web":[]}}`)
			}))
			defer srv.Close()
			p := you.New(you.Config{
				APIKeys: []string{"you-key"},
				BaseURL: srv.URL,
				Client:  srv.Client(),
			})
			if _, err := p.Search(context.Background(), provider.SearchQuery{
				Query:      `"AI regulation"`,
				ExactMatch: tc.exactMatch,
			}); err != nil {
				t.Fatalf("Search() error = %v", err)
			}
			<-done
			if gotBody.StrictOperators != tc.exactMatch {
				t.Fatalf("strict_operators = %v, want %v", gotBody.StrictOperators, tc.exactMatch)
			}
			raw := string(rawBody)
			if tc.exactMatch {
				if !strings.Contains(raw, `"strict_operators":true`) {
					t.Fatalf("raw body = %s, want strict_operators true", rawBody)
				}
			} else if strings.Contains(raw, `"strict_operators"`) {
				t.Fatalf("raw body = %s, must omit strict_operators when false", rawBody)
			}
		})
	}
}

func TestSearchResponseMapping(t *testing.T) {
	t.Parallel()

	t.Run("highlights snippets description content page_age and citations", func(t *testing.T) {
		t.Parallel()
		longContent := strings.Repeat("é", 520)
		var (
			mu    sync.Mutex
			calls int
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			calls++
			mu.Unlock()
			if r.Method != http.MethodPost || r.URL.Path != "/v1/search" {
				t.Errorf("request = %s %s, want POST /v1/search", r.Method, r.URL.Path)
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"results":{"web":[`+
				`{"url":"https://one.test","title":"One","description":"desc1","snippets":["s1","s2"],"contents":{"markdown":"# md one","html":"<h1>one</h1>","highlights":["h1","h2"]},"page_age":"2026-02-03"},`+
				`{"url":"https://two.test","title":"Two","description":"desc2","snippets":["a","b"],"contents":{"highlights":[]}},`+
				`{"url":"https://three.test","title":"Three","description":"desc3","snippets":[]},`+
				`{"url":"https://four.test","title":"Four","description":"","contents":{"markdown":"`+longContent+`"}},`+
				`{"url":"","title":"NoURL","description":"desc no url"}`+
				`]},"metadata":{"request_uuid":"req-1"}}`)
		}))
		defer srv.Close()

		p := you.New(you.Config{
			APIKeys: []string{"you-key"},
			BaseURL: srv.URL,
			Client:  srv.Client(),
		})
		out, err := p.Search(context.Background(), provider.SearchQuery{
			Query:          "q",
			MaxResults:     5,
			IncludeContent: true,
			IncludeAnswer:  true,
		})
		if err != nil {
			t.Fatalf("Search() error = %v", err)
		}
		mu.Lock()
		gotCalls := calls
		mu.Unlock()
		if gotCalls != 1 {
			t.Fatalf("HTTP calls = %d, want 1 (no answer request)", gotCalls)
		}
		if out.Answer != "" {
			t.Fatalf("Answer = %q, want empty", out.Answer)
		}
		if len(out.Results) != 5 {
			t.Fatalf("len(Results) = %d, want 5", len(out.Results))
		}
		for i, wantTitle := range []string{"One", "Two", "Three", "Four", "NoURL"} {
			if out.Results[i].Title != wantTitle {
				t.Fatalf("Results[%d].Title = %q, want %q (order must be preserved)", i, out.Results[i].Title, wantTitle)
			}
			if out.Results[i].Provider != "you" || out.Results[i].Source != "web" {
				t.Fatalf("Results[%d] provider/source = %q/%q, want you/web", i, out.Results[i].Provider, out.Results[i].Source)
			}
		}
		first := out.Results[0]
		if first.URL != "https://one.test" || first.Snippet != "h1\n\nh2" ||
			first.Content != "# md one" || first.Published != "2026-02-03" {
			t.Fatalf("Results[0] = %+v", first)
		}
		second := out.Results[1]
		if second.Snippet != "a ... b" || second.Content != "" {
			t.Fatalf("Results[1] = %+v, want snippets fallback and empty content", second)
		}
		third := out.Results[2]
		if third.Snippet != "desc3" || third.Content != "" {
			t.Fatalf("Results[2] = %+v, want description fallback", third)
		}
		fourth := out.Results[3]
		if fourth.Content != longContent || fourth.Snippet != strings.Repeat("é", 500) {
			t.Fatalf("Results[3] content len=%d snippet runes=%d, want full content and 500-rune snippet",
				len([]rune(fourth.Content)), len([]rune(fourth.Snippet)))
		}
		fifth := out.Results[4]
		if fifth.Snippet != "desc no url" {
			t.Fatalf("Results[4] = %+v, want description snippet", fifth)
		}
		wantCitations := []provider.Citation{
			{Title: "One", URL: "https://one.test"},
			{Title: "Two", URL: "https://two.test"},
			{Title: "Three", URL: "https://three.test"},
			{Title: "Four", URL: "https://four.test"},
		}
		if !reflect.DeepEqual(out.Citations, wantCitations) {
			t.Fatalf("Citations = %+v, want %+v", out.Citations, wantCitations)
		}
	})

	t.Run("IncludeContent false leaves content empty and uses highlights", func(t *testing.T) {
		t.Parallel()
		var done = make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			defer close(done)
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"results":{"web":[`+
				`{"url":"https://t.test","title":"T","description":"d","snippets":["s"],"contents":{"markdown":"md body","highlights":["h1","h2"]}}`+
				`]}}`)
		}))
		defer srv.Close()

		p := you.New(you.Config{
			APIKeys: []string{"you-key"},
			BaseURL: srv.URL,
			Client:  srv.Client(),
		})
		out, err := p.Search(context.Background(), provider.SearchQuery{Query: "q"})
		if err != nil {
			t.Fatalf("Search() error = %v", err)
		}
		<-done
		if len(out.Results) != 1 {
			t.Fatalf("len(Results) = %d, want 1", len(out.Results))
		}
		if out.Results[0].Content != "" || out.Results[0].Snippet != "h1\n\nh2" {
			t.Fatalf("Results[0] = %+v, want empty content and highlights snippet", out.Results[0])
		}
	})

	t.Run("ForceFresh without IncludeContent discards full page contents", func(t *testing.T) {
		t.Parallel()
		var (
			mu      sync.Mutex
			gotBody searchRequestBody
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var body searchRequestBody
			data, err := io.ReadAll(r.Body)
			if err != nil {
				t.Errorf("read body: %v", err)
			} else if err := json.Unmarshal(data, &body); err != nil {
				t.Errorf("decode body: %v", err)
			}
			mu.Lock()
			gotBody = body
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"results":{"web":[`+
				`{"url":"https://t.test","title":"T","description":"d","snippets":["s"],"contents":{"markdown":"fresh md body"}}`+
				`]}}`)
		}))
		defer srv.Close()

		p := you.New(you.Config{
			APIKeys: []string{"you-key"},
			BaseURL: srv.URL,
			Client:  srv.Client(),
		})
		out, err := p.Search(context.Background(), provider.SearchQuery{Query: "q", ForceFresh: true})
		if err != nil {
			t.Fatalf("Search() error = %v", err)
		}
		if len(out.Results) != 1 {
			t.Fatalf("len(Results) = %d, want 1", len(out.Results))
		}
		if out.Results[0].Content != "" || out.Results[0].Snippet != "s" {
			t.Fatalf("Results[0] = %+v, want discarded full_page contents and snippets snippet", out.Results[0])
		}
		mu.Lock()
		body := gotBody
		mu.Unlock()
		if body.Extraction.ExtractionMode != "full_page" || body.Extraction.ExtractionSource != "fetch" ||
			body.Extraction.FullPage == nil {
			t.Fatalf("extraction = %+v, want full_page fetch for ForceFresh highlights", body.Extraction)
		}
	})
}

func TestSearchPageAgeNormalization(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"results":{"web":[`+
			`{"url":"https://a.test","title":"a","page_age":"2026-02-03T12:30:45Z"},`+
			`{"url":"https://b.test","title":"b","page_age":"2026-02-03T12:30:45.123456789Z"},`+
			`{"url":"https://c.test","title":"c","page_age":"2026-02-03"},`+
			`{"url":"https://d.test","title":"d","page_age":"2026-02-03T23:59:59+02:00"},`+
			`{"url":"https://e.test","title":"e","page_age":"2026-02-03 12:30:00"},`+
			`{"url":"https://f.test","title":"f","page_age":"not-a-date"},`+
			`{"url":"https://g.test","title":"g","page_age":"2026-13-99"},`+
			`{"url":"https://h.test","title":"h","page_age":""}`+
			`]}}`)
	}))
	defer srv.Close()
	p := you.New(you.Config{
		APIKeys: []string{"you-key"},
		BaseURL: srv.URL,
		Client:  srv.Client(),
	})
	out, err := p.Search(context.Background(), provider.SearchQuery{Query: "q"})
	if err != nil {
		t.Fatalf("Search() error = %v", err)
	}
	got := make([]string, 0, len(out.Results))
	for _, result := range out.Results {
		got = append(got, result.Published)
	}
	want := []string{"2026-02-03", "2026-02-03", "2026-02-03", "2026-02-03", "2026-02-03", "", "", ""}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Published = %v, want %v", got, want)
	}
}

func TestSearchErrors(t *testing.T) {
	t.Parallel()

	t.Run("401 rotates keys", func(t *testing.T) {
		t.Parallel()
		var (
			mu    sync.Mutex
			keys  []string
			calls int
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			keys = append(keys, r.Header.Get("X-API-Key"))
			calls++
			n := calls
			mu.Unlock()
			if n == 1 {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = io.WriteString(w, "bad key")
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"results":{"web":[{"url":"https://t.test","title":"T","description":"ok"}]}}`)
		}))
		defer srv.Close()

		p := you.New(you.Config{
			APIKeys: []string{"you-first", "you-second"},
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
		if !reflect.DeepEqual(gotKeys, []string{"you-first", "you-second"}) {
			t.Fatalf("X-API-Key sequence = %v, want [you-first you-second]", gotKeys)
		}
	})

	t.Run("500 rotates keys", func(t *testing.T) {
		t.Parallel()
		var (
			mu    sync.Mutex
			keys  []string
			calls int
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			keys = append(keys, r.Header.Get("X-API-Key"))
			calls++
			n := calls
			mu.Unlock()
			if n == 1 {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = io.WriteString(w, "upstream down")
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"results":{"web":[{"url":"https://t.test","title":"T","description":"ok"}]}}`)
		}))
		defer srv.Close()

		p := you.New(you.Config{
			APIKeys: []string{"you-first", "you-second"},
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
		if !reflect.DeepEqual(gotKeys, []string{"you-first", "you-second"}) {
			t.Fatalf("X-API-Key sequence = %v, want [you-first you-second]", gotKeys)
		}
		if got := p.AvailableKeys(); got != 2 {
			t.Fatalf("AvailableKeys() = %d, want 2 (500 rotates keys without striking the key)", got)
		}
	})

	t.Run("402 triggers team cooldown without trying all keys", func(t *testing.T) {
		t.Parallel()
		var (
			mu   sync.Mutex
			keys []string
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			keys = append(keys, r.Header.Get("X-API-Key"))
			mu.Unlock()
			w.WriteHeader(http.StatusPaymentRequired)
			_, _ = io.WriteString(w, "no credits")
		}))
		defer srv.Close()

		p := you.New(you.Config{
			APIKeys: []string{"you-first", "you-second"},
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
		if httpErr.Provider != "you" || httpErr.Status != http.StatusPaymentRequired ||
			!httpErr.Retryable || httpErr.RetryAfter != 60*time.Second {
			t.Fatalf("HTTPError = %+v, want retryable provider you status 402 with 60s cooldown", *httpErr)
		}
		if !errors.Is(err, provider.ErrQuotaExhausted) {
			t.Fatalf("errors.Is(err, ErrQuotaExhausted) = false for %v", err)
		}
		if info := provider.ClassifyError(err); info.Code != provider.ErrorCodeQuotaExceeded {
			t.Fatalf("classified error = %+v, want quota_exceeded", info)
		}
		mu.Lock()
		gotKeys := append([]string(nil), keys...)
		mu.Unlock()
		if want := []string{"you-first"}; !reflect.DeepEqual(gotKeys, want) {
			t.Fatalf("X-API-Key sequence = %v, want %v (team cooldown must stop key rotation)", gotKeys, want)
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
		gotKeys = append([]string(nil), keys...)
		mu.Unlock()
		if len(gotKeys) != 1 {
			t.Fatalf("follow-up X-API-Key sequence = %v, want no additional upstream request", gotKeys)
		}
	})

	t.Run("403 rotates to next scoped key", func(t *testing.T) {
		t.Parallel()
		var (
			mu    sync.Mutex
			keys  []string
			calls int
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			keys = append(keys, r.Header.Get("X-API-Key"))
			calls++
			n := calls
			mu.Unlock()
			if n == 1 {
				w.WriteHeader(http.StatusForbidden)
				_, _ = io.WriteString(w, "missing scope")
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"results":{"web":[{"url":"https://t.test","title":"T","description":"ok"}]}}`)
		}))
		defer srv.Close()

		p := you.New(you.Config{
			APIKeys: []string{"you-first", "you-second"},
			BaseURL: srv.URL,
			Client:  srv.Client(),
		})
		out, err := p.Search(context.Background(), provider.SearchQuery{Query: "q"})
		if err != nil {
			t.Fatalf("Search() error = %v", err)
		}
		if len(out.Results) != 1 || out.Results[0].URL != "https://t.test" {
			t.Fatalf("Results = %+v, want one result from second key", out.Results)
		}
		mu.Lock()
		gotKeys := append([]string(nil), keys...)
		mu.Unlock()
		if !reflect.DeepEqual(gotKeys, []string{"you-first", "you-second"}) {
			t.Fatalf("X-API-Key sequence = %v, want [you-first you-second]", gotKeys)
		}
		if got := p.AvailableKeys(); got != 1 {
			t.Fatalf("AvailableKeys() = %d, want 1 (first key cooling, second ready)", got)
		}
	})

	t.Run("403 on all scoped keys tries each and fails", func(t *testing.T) {
		t.Parallel()
		var (
			mu    sync.Mutex
			keys  []string
			calls int
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			keys = append(keys, r.Header.Get("X-API-Key"))
			calls++
			mu.Unlock()
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, "missing scope")
		}))
		defer srv.Close()

		p := you.New(you.Config{
			APIKeys: []string{"you-first", "you-second"},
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
		if httpErr.Provider != "you" || httpErr.Status != http.StatusForbidden {
			t.Fatalf("HTTPError = %+v, want provider you status 403", *httpErr)
		}
		mu.Lock()
		gotKeys := append([]string(nil), keys...)
		gotCalls := calls
		mu.Unlock()
		if gotCalls != 2 || !reflect.DeepEqual(gotKeys, []string{"you-first", "you-second"}) {
			t.Fatalf("requests = %d keys = %v, want both keys tried", gotCalls, gotKeys)
		}
	})

	t.Run("429 triggers team cooldown without rotating keys", func(t *testing.T) {
		t.Parallel()
		var (
			mu    sync.Mutex
			keys  []string
			calls int
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			keys = append(keys, r.Header.Get("X-API-Key"))
			calls++
			n := calls
			mu.Unlock()
			if n == 1 {
				w.Header().Set("Retry-After", "120")
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = io.WriteString(w, "slow down")
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"results":{"web":[{"url":"https://ok.test","title":"OK","description":"ok"}]}}`)
		}))
		defer srv.Close()

		p := you.New(you.Config{
			APIKeys: []string{"you-first", "you-second"},
			BaseURL: srv.URL,
			Client:  srv.Client(),
		})
		_, err := p.Search(context.Background(), provider.SearchQuery{Query: "q"})
		var httpErr *provider.HTTPError
		if !errors.As(err, &httpErr) {
			t.Fatalf("Search() error = %v, want *provider.HTTPError", err)
		}
		if httpErr.Provider != "you" || httpErr.Status != http.StatusTooManyRequests ||
			!httpErr.Retryable || httpErr.RetryAfter != 120*time.Second {
			t.Fatalf("HTTPError = %+v, want retryable you 429 with RetryAfter 120s", *httpErr)
		}
		if !errors.Is(err, provider.ErrRateLimited) {
			t.Fatalf("errors.Is(err, ErrRateLimited) = false for %v", err)
		}
		if info := provider.ClassifyError(err); info.Code != provider.ErrorCodeRateLimited {
			t.Fatalf("classified error = %+v, want rate_limited", info)
		}
		mu.Lock()
		gotKeys := append([]string(nil), keys...)
		gotCalls := calls
		mu.Unlock()
		if gotCalls != 1 || !reflect.DeepEqual(gotKeys, []string{"you-first"}) {
			t.Fatalf("calls = %d keys = %v, want one request with you-first", gotCalls, gotKeys)
		}
		if got := p.AvailableKeys(); got != 1 {
			t.Fatalf("AvailableKeys() = %d, want 1 (first key cooling, second ready)", got)
		}

		_, err = p.Search(context.Background(), provider.SearchQuery{Query: "q"})
		if !errors.As(err, &httpErr) {
			t.Fatalf("follow-up Search() error = %v, want *provider.HTTPError", err)
		}
		if httpErr.Status != http.StatusTooManyRequests || !httpErr.Retryable ||
			!strings.Contains(httpErr.Body, "provider team cooldown active") ||
			httpErr.RetryAfter <= 0 || httpErr.RetryAfter > 120*time.Second {
			t.Fatalf("follow-up HTTPError = %+v, want 429 team cooldown with RetryAfter in (0, 120s]", *httpErr)
		}
		mu.Lock()
		gotCalls = calls
		mu.Unlock()
		if gotCalls != 1 {
			t.Fatalf("HTTP calls after follow-up = %d, want 1", gotCalls)
		}
	})

	t.Run("429 exhausted returns retryable HTTPError and activates team cooldown", func(t *testing.T) {
		t.Parallel()
		var (
			mu    sync.Mutex
			calls int
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			calls++
			mu.Unlock()
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, "rate limited")
		}))
		defer srv.Close()

		p := you.New(you.Config{
			APIKeys: []string{"you-first", "you-second"},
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
		if httpErr.Provider != "you" || httpErr.Status != http.StatusTooManyRequests ||
			!httpErr.Retryable || httpErr.RetryAfter != time.Second {
			t.Fatalf("HTTPError = %+v, want provider you status 429 retryable retryAfter 1s", *httpErr)
		}
		mu.Lock()
		gotCalls := calls
		mu.Unlock()
		if gotCalls != 1 {
			t.Fatalf("HTTP calls = %d, want 1 (team cooldown must stop key rotation)", gotCalls)
		}
		if got := p.AvailableKeys(); got != 1 {
			t.Fatalf("AvailableKeys() = %d, want 1 (first key cooling, second ready)", got)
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
		gotCalls = calls
		mu.Unlock()
		if gotCalls != 1 {
			t.Fatalf("HTTP calls after follow-up = %d, want 1", gotCalls)
		}
	})
}

func TestSearchRateLimitCooldownAndTerminal(t *testing.T) {
	t.Parallel()

	t.Run("X-RateLimit-Reset epoch sets RetryAfter", func(t *testing.T) {
		t.Parallel()
		var (
			mu       sync.Mutex
			requests int
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			requests++
			mu.Unlock()
			w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(time.Now().Add(time.Second).Unix(), 10))
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, "slow down")
		}))
		defer srv.Close()

		p := you.New(you.Config{
			APIKeys: []string{"you-key"},
			BaseURL: srv.URL,
			Client:  srv.Client(),
		})
		_, err := p.Search(context.Background(), provider.SearchQuery{Query: "q"})
		var httpErr *provider.HTTPError
		if !errors.As(err, &httpErr) {
			t.Fatalf("error = %v, want *provider.HTTPError", err)
		}
		if httpErr.Provider != "you" || httpErr.Status != http.StatusTooManyRequests || !httpErr.Retryable {
			t.Fatalf("HTTPError = %+v, want retryable you 429", *httpErr)
		}
		if httpErr.RetryAfter <= 0 || httpErr.RetryAfter > time.Second {
			t.Fatalf("HTTPError.RetryAfter = %v, want in (0, 1s]", httpErr.RetryAfter)
		}
		mu.Lock()
		gotRequests := requests
		mu.Unlock()
		if gotRequests != 1 {
			t.Fatalf("server requests = %d, want 1", gotRequests)
		}
		if got := p.AvailableKeys(); got != 0 {
			t.Fatalf("AvailableKeys() = %d, want 0 while key is cooling", got)
		}
	})

	t.Run("X-RateLimit-Reset epoch beyond budget returns immediately", func(t *testing.T) {
		t.Parallel()
		var (
			mu       sync.Mutex
			requests int
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			requests++
			mu.Unlock()
			w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(time.Now().Add(3*time.Second).Unix(), 10))
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, "slow down")
		}))
		defer srv.Close()

		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		p := you.New(you.Config{
			APIKeys: []string{"you-key"},
			BaseURL: srv.URL,
			Client:  srv.Client(),
		})
		start := time.Now()
		_, err := p.Search(ctx, provider.SearchQuery{Query: "q"})
		elapsed := time.Since(start)
		var httpErr *provider.HTTPError
		if !errors.As(err, &httpErr) {
			t.Fatalf("error = %v, want *provider.HTTPError", err)
		}
		if httpErr.Status != http.StatusTooManyRequests || !httpErr.Retryable {
			t.Fatalf("HTTPError = %+v, want retryable 429", *httpErr)
		}
		if httpErr.RetryAfter <= time.Second || httpErr.RetryAfter > 3*time.Second {
			t.Fatalf("HTTPError.RetryAfter = %v, want in (1s, 3s]", httpErr.RetryAfter)
		}
		mu.Lock()
		gotRequests := requests
		mu.Unlock()
		if gotRequests != 1 {
			t.Fatalf("server requests = %d, want 1 when budget cannot cover reset", gotRequests)
		}
		if elapsed >= time.Second {
			t.Fatalf("elapsed = %v, want immediate return with insufficient budget", elapsed)
		}
	})

	t.Run("X-RateLimit-Reset epoch returns typed 429 without waiting", func(t *testing.T) {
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
				w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(time.Now().Add(2*time.Second).Unix(), 10))
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = io.WriteString(w, "slow down")
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"results":{"web":[{"url":"https://ok.test","title":"OK","description":"ok"}]}}`)
		}))
		defer srv.Close()

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		p := you.New(you.Config{
			APIKeys: []string{"you-key"},
			BaseURL: srv.URL,
			Client:  srv.Client(),
		})
		_, err := p.Search(ctx, provider.SearchQuery{Query: "q"})
		var httpErr *provider.HTTPError
		if !errors.As(err, &httpErr) {
			t.Fatalf("Search() error = %v, want *provider.HTTPError", err)
		}
		if httpErr.Provider != "you" || httpErr.Status != http.StatusTooManyRequests || !httpErr.Retryable {
			t.Fatalf("HTTPError = %+v, want retryable you 429", *httpErr)
		}
		if httpErr.RetryAfter <= 0 || httpErr.RetryAfter > 2*time.Second {
			t.Fatalf("HTTPError.RetryAfter = %v, want in (0, 2s]", httpErr.RetryAfter)
		}
		if info := provider.ClassifyError(err); info.Code != provider.ErrorCodeRateLimited {
			t.Fatalf("classified error = %+v, want rate_limited", info)
		}
		mu.Lock()
		gotRequests := requests
		mu.Unlock()
		if gotRequests != 1 {
			t.Fatalf("server requests = %d, want 1 (team cooldown must not sleep and retry)", gotRequests)
		}
		if got := p.AvailableKeys(); got != 0 {
			t.Fatalf("AvailableKeys() = %d, want 0 while key is cooling", got)
		}

		_, err = p.Search(context.Background(), provider.SearchQuery{Query: "q"})
		if !errors.As(err, &httpErr) {
			t.Fatalf("follow-up Search() error = %v, want *provider.HTTPError", err)
		}
		if httpErr.Status != http.StatusTooManyRequests || !httpErr.Retryable ||
			!strings.Contains(httpErr.Body, "provider team cooldown active") || httpErr.RetryAfter <= 0 {
			t.Fatalf("follow-up HTTPError = %+v, want 429 team cooldown with RetryAfter", *httpErr)
		}
		mu.Lock()
		gotRequests = requests
		mu.Unlock()
		if gotRequests != 1 {
			t.Fatalf("server requests after follow-up = %d, want 1", gotRequests)
		}
	})

	t.Run("spend_cap_exceeded is terminal and exhausts current key", func(t *testing.T) {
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
			keys = append(keys, r.Header.Get("X-API-Key"))
			mu.Unlock()
			if n == 1 {
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = io.WriteString(w, `{"error":"spend_cap_exceeded"}`)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"results":{"web":[{"url":"https://ok.test","title":"OK","description":"ok"}]}}`)
		}))
		defer srv.Close()

		p := you.New(you.Config{
			APIKeys: []string{"you-first", "you-second"},
			BaseURL: srv.URL,
			Client:  srv.Client(),
		})
		_, err := p.Search(context.Background(), provider.SearchQuery{Query: "q"})
		var httpErr *provider.HTTPError
		if !errors.As(err, &httpErr) {
			t.Fatalf("error = %v, want *provider.HTTPError", err)
		}
		if httpErr.Provider != "you" || httpErr.Status != http.StatusTooManyRequests ||
			httpErr.Retryable || httpErr.RetryAfter != 0 {
			t.Fatalf("HTTPError = %+v, want non-retryable you 429 without RetryAfter", *httpErr)
		}
		if info := provider.ClassifyError(err); info.Code != provider.ErrorCodeQuotaExceeded || info.Retryable {
			t.Fatalf("classified error = %+v, want non-retryable quota_exceeded", info)
		}
		mu.Lock()
		gotRequests := requests
		gotKeys := append([]string(nil), keys...)
		mu.Unlock()
		if gotRequests != 1 || !reflect.DeepEqual(gotKeys, []string{"you-first"}) {
			t.Fatalf("requests = %d keys = %v, want one terminal attempt with you-first", gotRequests, gotKeys)
		}
		if got := p.AvailableKeys(); got != 1 {
			t.Fatalf("AvailableKeys() = %d, want 1 (spend_cap_exceeded exhausts current key, not team cooldown)", got)
		}

		out, err := p.Search(context.Background(), provider.SearchQuery{Query: "q"})
		if err != nil {
			t.Fatalf("follow-up Search() error = %v", err)
		}
		if len(out.Results) != 1 || out.Results[0].URL != "https://ok.test" {
			t.Fatalf("follow-up Results = %+v, want one ok.test result", out.Results)
		}
		mu.Lock()
		gotKeys = append([]string(nil), keys...)
		mu.Unlock()
		if want := []string{"you-first", "you-second"}; !reflect.DeepEqual(gotKeys, want) {
			t.Fatalf("X-API-Key sequence = %v, want %v (exhausted key rotates to next key)", gotKeys, want)
		}
	})
}

func TestExtractRequestFormatsAndSource(t *testing.T) {
	t.Parallel()

	t.Run("format normalization and headers", func(t *testing.T) {
		t.Parallel()
		tests := []struct {
			name    string
			formats []string
			want    []string
		}{
			{name: "nil defaults to markdown", formats: nil, want: []string{"markdown"}},
			{name: "empty defaults to markdown", formats: []string{}, want: []string{"markdown"}},
			{name: "blank entries default to markdown", formats: []string{"", "  "}, want: []string{"markdown"}},
			{name: "markdown only", formats: []string{"markdown"}, want: []string{"markdown"}},
			{name: "md alias", formats: []string{" MD "}, want: []string{"markdown"}},
			{name: "text maps to markdown", formats: []string{"text"}, want: []string{"markdown"}},
			{name: "unknown maps to markdown", formats: []string{"pdf"}, want: []string{"markdown"}},
			{name: "html only", formats: []string{"html"}, want: []string{"html"}},
			{name: "html trimmed and lowercased", formats: []string{" HTML "}, want: []string{"html"}},
			{name: "markdown and html dedupe", formats: []string{"markdown", "md", "text", "html", "HTML"}, want: []string{"markdown", "html"}},
			{name: "html before markdown keeps order", formats: []string{"html", "markdown"}, want: []string{"html", "markdown"}},
			{name: "unknown plus html maps to markdown and html", formats: []string{"json", "html"}, want: []string{"markdown", "html"}},
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				var (
					gotBody extractRequestBody
					rawBody []byte
					gotKey  string
					gotAuth string
					gotMeth string
					gotPath string
					done    = make(chan struct{})
				)
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					defer close(done)
					gotMeth = r.Method
					gotPath = r.URL.Path
					gotKey = r.Header.Get("X-API-Key")
					gotAuth = r.Header.Get("Authorization")
					if ct := r.Header.Get("Content-Type"); ct != "application/json" {
						t.Errorf("Content-Type = %q, want application/json", ct)
					}
					data, err := io.ReadAll(r.Body)
					if err != nil {
						t.Errorf("read body: %v", err)
					} else if err := json.Unmarshal(data, &gotBody); err != nil {
						t.Errorf("decode body: %v", err)
					}
					rawBody = append([]byte(nil), data...)
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, `{"url":"https://example.com/page","title":"T","contents":{"full_page":{"markdown":"ok"}}}`)
				}))
				defer srv.Close()

				p := you.New(you.Config{
					APIKeys: []string{"you-key"},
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
				if gotMeth != http.MethodPost || gotPath != "/v1/extract" {
					t.Fatalf("request = %s %s, want POST /v1/extract", gotMeth, gotPath)
				}
				if gotKey != "you-key" {
					t.Fatalf("X-API-Key = %q, want you-key", gotKey)
				}
				if gotAuth != "" {
					t.Fatalf("Authorization = %q, must not use Bearer auth", gotAuth)
				}
				if gotBody.URL != "https://example.com/page" {
					t.Fatalf("url = %q, want page URL", gotBody.URL)
				}
				if !reflect.DeepEqual(gotBody.FullPage.ExtractionFormats, tc.want) {
					t.Fatalf("formats = %v, want %v", gotBody.FullPage.ExtractionFormats, tc.want)
				}
				if gotBody.ExtractionSource != "" {
					t.Fatalf("extraction_source = %q, want omitted", gotBody.ExtractionSource)
				}
				raw := string(rawBody)
				if strings.Contains(raw, `"extraction_source"`) {
					t.Fatalf("raw body = %s, must omit extraction_source", rawBody)
				}
				if strings.Contains(raw, `"timeout"`) {
					t.Fatalf("raw body = %s, must omit timeout", rawBody)
				}
				if !strings.Contains(raw, `"full_page":{"extraction_formats":`) {
					t.Fatalf("raw body = %s, want nested full_page extraction_formats", rawBody)
				}
			})
		}
	})

	t.Run("force fresh sets extraction_source fetch", func(t *testing.T) {
		t.Parallel()
		tests := []struct {
			name       string
			forceFresh bool
			wantSource string
		}{
			{name: "default omits source", forceFresh: false, wantSource: ""},
			{name: "force fresh sends fetch", forceFresh: true, wantSource: "fetch"},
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
					data, err := io.ReadAll(r.Body)
					if err != nil {
						t.Errorf("read body: %v", err)
					} else if err := json.Unmarshal(data, &gotBody); err != nil {
						t.Errorf("decode body: %v", err)
					}
					rawBody = append([]byte(nil), data...)
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, `{"url":"https://example.com/page","title":"T","contents":{"full_page":{"markdown":"ok"}}}`)
				}))
				defer srv.Close()

				p := you.New(you.Config{
					APIKeys: []string{"you-key"},
					BaseURL: srv.URL,
					Client:  srv.Client(),
				})
				if _, err := p.Extract(context.Background(), provider.ExtractQuery{
					URL:        "https://example.com/page",
					ForceFresh: tc.forceFresh,
				}); err != nil {
					t.Fatalf("Extract() error = %v", err)
				}
				<-done
				if gotBody.ExtractionSource != tc.wantSource {
					t.Fatalf("extraction_source = %q, want %q", gotBody.ExtractionSource, tc.wantSource)
				}
				raw := string(rawBody)
				if tc.wantSource == "" {
					if strings.Contains(raw, `"extraction_source"`) {
						t.Fatalf("raw body = %s, must omit extraction_source", rawBody)
					}
				} else if !strings.Contains(raw, `"extraction_source":"fetch"`) {
					t.Fatalf("raw body = %s, want extraction_source fetch", rawBody)
				}
			})
		}
	})
}

func TestExtractResponseMapping(t *testing.T) {
	t.Parallel()
	const rawURL = "https://example.com/page"
	longContent := strings.Repeat("x", 8005)

	t.Run("markdown preferred and url from response", func(t *testing.T) {
		t.Parallel()
		var done = make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			defer close(done)
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"url":"https://final.example.com/page","title":"Final Page",`+
				`"contents":{"full_page":{"markdown":"# Markdown","html":"<p>html</p>"}},`+
				`"metadata":{"site_name":"Example"}}`)
		}))
		defer srv.Close()

		p := you.New(you.Config{APIKeys: []string{"you-key"}, BaseURL: srv.URL, Client: srv.Client()})
		res, err := p.Extract(context.Background(), provider.ExtractQuery{URL: rawURL})
		if err != nil {
			t.Fatalf("Extract() error = %v", err)
		}
		<-done
		if res.URL != "https://final.example.com/page" || res.Title != "Final Page" ||
			res.Content != "# Markdown" || res.Provider != "you" || res.Truncated {
			t.Fatalf("Extract() = %+v", res)
		}
		if res.Description != "" {
			t.Fatalf("Description = %q, want empty", res.Description)
		}
	})

	t.Run("html fallback and request url fallback", func(t *testing.T) {
		t.Parallel()
		var done = make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			defer close(done)
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"url":"","title":"HTML Page",`+
				`"contents":{"full_page":{"markdown":"  \n","html":"<p>html only</p>"}}}`)
		}))
		defer srv.Close()

		p := you.New(you.Config{APIKeys: []string{"you-key"}, BaseURL: srv.URL, Client: srv.Client()})
		res, err := p.Extract(context.Background(), provider.ExtractQuery{URL: rawURL})
		if err != nil {
			t.Fatalf("Extract() error = %v", err)
		}
		<-done
		if res.URL != rawURL || res.Title != "HTML Page" || res.Content != "<p>html only</p>" || res.Provider != "you" {
			t.Fatalf("Extract() = %+v", res)
		}
	})

	t.Run("requested format selects response field", func(t *testing.T) {
		t.Parallel()
		const both = `{"url":"` + rawURL + `","title":"T","contents":{"full_page":{"markdown":"# Markdown","html":"<p>html</p>"}}}`
		const htmlEmpty = `{"url":"` + rawURL + `","title":"T","contents":{"full_page":{"markdown":"# Markdown","html":"  "}}}`
		const markdownEmpty = `{"url":"` + rawURL + `","title":"T","contents":{"full_page":{"markdown":" \n","html":"<p>html</p>"}}}`
		tests := []struct {
			name     string
			formats  []string
			response string
			want     string
		}{
			{name: "default markdown when both present", response: both, want: "# Markdown"},
			{name: "html requested prefers html", formats: []string{"html"}, response: both, want: "<p>html</p>"},
			{name: "html first order prefers html", formats: []string{"html", "markdown"}, response: both, want: "<p>html</p>"},
			{name: "markdown first order prefers markdown", formats: []string{"markdown", "html"}, response: both, want: "# Markdown"},
			{name: "text normalizes to markdown", formats: []string{"text"}, response: both, want: "# Markdown"},
			{name: "html falls back to markdown", formats: []string{"html"}, response: htmlEmpty, want: "# Markdown"},
			{name: "markdown falls back to html", formats: []string{"markdown"}, response: markdownEmpty, want: "<p>html</p>"},
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				var done = make(chan struct{})
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					defer close(done)
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, tc.response)
				}))
				defer srv.Close()
				p := you.New(you.Config{APIKeys: []string{"you-key"}, BaseURL: srv.URL, Client: srv.Client()})
				res, err := p.Extract(context.Background(), provider.ExtractQuery{
					URL:     rawURL,
					Formats: tc.formats,
				})
				if err != nil {
					t.Fatalf("Extract() error = %v", err)
				}
				<-done
				if res.Content != tc.want {
					t.Fatalf("Content = %q, want %q", res.Content, tc.want)
				}
			})
		}
	})

	t.Run("truncation to max chars and rune safety", func(t *testing.T) {
		t.Parallel()
		tests := []struct {
			name          string
			maxChars      int
			response      string
			wantContent   string
			wantTruncated bool
		}{
			{
				name:          "explicit max chars",
				maxChars:      4,
				response:      `{"url":"` + rawURL + `","title":"T","contents":{"full_page":{"markdown":"abcdef"}}}`,
				wantContent:   "abcd",
				wantTruncated: true,
			},
			{
				name:          "default max chars 8000",
				maxChars:      0,
				response:      `{"url":"` + rawURL + `","title":"T","contents":{"full_page":{"markdown":"` + longContent + `"}}}`,
				wantContent:   strings.Repeat("x", 8000),
				wantTruncated: true,
			},
			{
				name:          "below limit not truncated",
				maxChars:      100,
				response:      `{"url":"` + rawURL + `","title":"T","contents":{"full_page":{"markdown":"short"}}}`,
				wantContent:   "short",
				wantTruncated: false,
			},
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				var done = make(chan struct{})
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					defer close(done)
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, tc.response)
				}))
				defer srv.Close()

				p := you.New(you.Config{APIKeys: []string{"you-key"}, BaseURL: srv.URL, Client: srv.Client()})
				res, err := p.Extract(context.Background(), provider.ExtractQuery{URL: rawURL, MaxChars: tc.maxChars})
				if err != nil {
					t.Fatalf("Extract() error = %v", err)
				}
				<-done
				if res.Content != tc.wantContent || res.Truncated != tc.wantTruncated {
					t.Fatalf("Extract() content len=%d truncated=%v, want len=%d truncated=%v",
						len([]rune(res.Content)), res.Truncated, len([]rune(tc.wantContent)), tc.wantTruncated)
				}
			})
		}
	})

	t.Run("empty content errors", func(t *testing.T) {
		t.Parallel()
		tests := []struct {
			name     string
			response string
		}{
			{name: "empty object", response: `{}`},
			{name: "empty full page", response: `{"url":"https://example.com/page","title":"T","contents":{"full_page":{}}}`},
			{name: "whitespace content", response: `{"url":"https://example.com/page","title":"T","contents":{"full_page":{"markdown":" \n\t ","html":""}}}`},
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				var done = make(chan struct{})
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					defer close(done)
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, tc.response)
				}))
				defer srv.Close()

				p := you.New(you.Config{APIKeys: []string{"you-key"}, BaseURL: srv.URL, Client: srv.Client()})
				_, err := p.Extract(context.Background(), provider.ExtractQuery{URL: rawURL})
				if err == nil {
					t.Fatal("Extract() error = nil, want error")
				}
				var httpErr *provider.HTTPError
				if !errors.As(err, &httpErr) {
					t.Fatalf("error = %v, want *provider.HTTPError", err)
				}
				if httpErr.Provider != "you" || httpErr.Status != 0 || httpErr.Body != "empty content" {
					t.Fatalf("HTTPError = %+v, want provider you status 0 body %q", *httpErr, "empty content")
				}
			})
		}
	})
}

func TestExtractErrorsAndFailover(t *testing.T) {
	t.Parallel()
	const rawURL = "https://example.com/page"

	t.Run("402 triggers team cooldown without rotating keys", func(t *testing.T) {
		t.Parallel()
		var (
			mu   sync.Mutex
			keys []string
			n    int
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			keys = append(keys, r.Header.Get("X-API-Key"))
			n++
			attempt := n
			mu.Unlock()
			if attempt == 1 {
				w.WriteHeader(http.StatusPaymentRequired)
				_, _ = io.WriteString(w, "no credits")
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"url":"`+rawURL+`","title":"T","contents":{"full_page":{"markdown":"hello"}}}`)
		}))
		defer srv.Close()

		p := you.New(you.Config{
			APIKeys: []string{"you-first", "you-second"},
			BaseURL: srv.URL,
			Client:  srv.Client(),
		})
		_, err := p.Extract(context.Background(), provider.ExtractQuery{URL: rawURL})
		var httpErr *provider.HTTPError
		if !errors.As(err, &httpErr) {
			t.Fatalf("Extract() error = %v, want *provider.HTTPError", err)
		}
		if httpErr.Provider != "you" || httpErr.Status != http.StatusPaymentRequired ||
			!httpErr.Retryable || httpErr.RetryAfter != 60*time.Second {
			t.Fatalf("HTTPError = %+v, want retryable you 402 with 60s cooldown", *httpErr)
		}
		if !errors.Is(err, provider.ErrQuotaExhausted) {
			t.Fatalf("errors.Is(err, ErrQuotaExhausted) = false for %v", err)
		}
		if info := provider.ClassifyError(err); info.Code != provider.ErrorCodeQuotaExceeded {
			t.Fatalf("classified error = %+v, want quota_exceeded", info)
		}
		mu.Lock()
		gotKeys := append([]string(nil), keys...)
		mu.Unlock()
		if want := []string{"you-first"}; !reflect.DeepEqual(gotKeys, want) {
			t.Fatalf("X-API-Key sequence = %v, want %v (team cooldown must stop key rotation)", gotKeys, want)
		}
		if got := p.AvailableKeys(); got != 1 {
			t.Fatalf("AvailableKeys() = %d, want 1 (first key cooling, second ready)", got)
		}

		_, err = p.Extract(context.Background(), provider.ExtractQuery{URL: rawURL})
		if !errors.As(err, &httpErr) {
			t.Fatalf("follow-up Extract() error = %v, want *provider.HTTPError", err)
		}
		if httpErr.Status != http.StatusTooManyRequests || !httpErr.Retryable ||
			!strings.Contains(httpErr.Body, "provider team cooldown active") || httpErr.RetryAfter <= 0 {
			t.Fatalf("follow-up HTTPError = %+v, want 429 team cooldown with RetryAfter", *httpErr)
		}
		mu.Lock()
		gotKeys = append([]string(nil), keys...)
		mu.Unlock()
		if len(gotKeys) != 1 {
			t.Fatalf("follow-up X-API-Key sequence = %v, want no additional upstream request", gotKeys)
		}
	})

	t.Run("spend_cap_exceeded exhausts current key and rotates on retry", func(t *testing.T) {
		t.Parallel()
		var (
			mu   sync.Mutex
			keys []string
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			keys = append(keys, r.Header.Get("X-API-Key"))
			n := len(keys)
			mu.Unlock()
			if n == 1 {
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = io.WriteString(w, `{"error":"spend_cap_exceeded"}`)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"url":"`+rawURL+`","title":"T","contents":{"full_page":{"markdown":"hello"}}}`)
		}))
		defer srv.Close()

		p := you.New(you.Config{
			APIKeys: []string{"you-first", "you-second"},
			BaseURL: srv.URL,
			Client:  srv.Client(),
		})
		_, err := p.Extract(context.Background(), provider.ExtractQuery{URL: rawURL})
		var httpErr *provider.HTTPError
		if !errors.As(err, &httpErr) {
			t.Fatalf("Extract() error = %v, want *provider.HTTPError", err)
		}
		if httpErr.Status != http.StatusTooManyRequests || httpErr.Retryable {
			t.Fatalf("HTTPError = %+v, want non-retryable 429", *httpErr)
		}
		if got := p.AvailableKeys(); got != 1 {
			t.Fatalf("AvailableKeys() = %d, want 1 after spend_cap_exceeded exhausts current key", got)
		}
		res, err := p.Extract(context.Background(), provider.ExtractQuery{URL: rawURL})
		if err != nil {
			t.Fatalf("follow-up Extract() error = %v", err)
		}
		if res.Content != "hello" {
			t.Fatalf("follow-up Content = %q, want hello", res.Content)
		}
		mu.Lock()
		gotKeys := append([]string(nil), keys...)
		mu.Unlock()
		if want := []string{"you-first", "you-second"}; !reflect.DeepEqual(gotKeys, want) {
			t.Fatalf("X-API-Key sequence = %v, want %v", gotKeys, want)
		}
	})

	t.Run("500 rotates to next key and succeeds", func(t *testing.T) {
		t.Parallel()
		var (
			mu   sync.Mutex
			keys []string
			n    int
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			keys = append(keys, r.Header.Get("X-API-Key"))
			n++
			attempt := n
			mu.Unlock()
			if attempt == 1 {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = io.WriteString(w, "upstream down")
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"url":"`+rawURL+`","title":"T","contents":{"full_page":{"markdown":"hello"}}}`)
		}))
		defer srv.Close()

		p := you.New(you.Config{
			APIKeys: []string{"you-first", "you-second"},
			BaseURL: srv.URL,
			Client:  srv.Client(),
		})
		res, err := p.Extract(context.Background(), provider.ExtractQuery{URL: rawURL})
		if err != nil {
			t.Fatalf("Extract() error = %v", err)
		}
		if res.Content != "hello" {
			t.Fatalf("Content = %q, want hello", res.Content)
		}
		mu.Lock()
		gotKeys := append([]string(nil), keys...)
		mu.Unlock()
		if want := []string{"you-first", "you-second"}; !reflect.DeepEqual(gotKeys, want) {
			t.Fatalf("X-API-Key sequence = %v, want %v", gotKeys, want)
		}
		if got := p.AvailableKeys(); got != 2 {
			t.Fatalf("AvailableKeys() = %d, want 2 (500 rotates keys without striking the key)", got)
		}
	})

	t.Run("422 is terminal without fallback", func(t *testing.T) {
		t.Parallel()
		var (
			mu    sync.Mutex
			keys  []string
			calls int
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			keys = append(keys, r.Header.Get("X-API-Key"))
			calls++
			mu.Unlock()
			w.WriteHeader(http.StatusUnprocessableEntity)
			_, _ = io.WriteString(w, "invalid url")
		}))
		defer srv.Close()

		p := you.New(you.Config{
			APIKeys: []string{"you-first", "you-second"},
			BaseURL: srv.URL,
			Client:  srv.Client(),
		})
		_, err := p.Extract(context.Background(), provider.ExtractQuery{URL: rawURL})
		if err == nil {
			t.Fatal("Extract() error = nil, want error")
		}
		var httpErr *provider.HTTPError
		if !errors.As(err, &httpErr) {
			t.Fatalf("error = %v, want *provider.HTTPError", err)
		}
		if httpErr.Provider != "you" || httpErr.Status != http.StatusUnprocessableEntity || httpErr.Retryable {
			t.Fatalf("HTTPError = %+v, want provider you status 422 non-retryable", *httpErr)
		}
		mu.Lock()
		gotCalls := calls
		gotKeys := append([]string(nil), keys...)
		mu.Unlock()
		if gotCalls != 1 || !reflect.DeepEqual(gotKeys, []string{"you-first"}) {
			t.Fatalf("requests = %d keys = %v, want single request with you-first", gotCalls, gotKeys)
		}
	})

	t.Run("403 rotates to next scoped key", func(t *testing.T) {
		t.Parallel()
		var (
			mu   sync.Mutex
			keys []string
			n    int
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			keys = append(keys, r.Header.Get("X-API-Key"))
			n++
			attempt := n
			mu.Unlock()
			if attempt == 1 {
				w.WriteHeader(http.StatusForbidden)
				_, _ = io.WriteString(w, "missing scope")
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"url":"`+rawURL+`","title":"T","contents":{"full_page":{"markdown":"hello"}}}`)
		}))
		defer srv.Close()

		p := you.New(you.Config{
			APIKeys: []string{"you-first", "you-second"},
			BaseURL: srv.URL,
			Client:  srv.Client(),
		})
		res, err := p.Extract(context.Background(), provider.ExtractQuery{URL: rawURL})
		if err != nil {
			t.Fatalf("Extract() error = %v", err)
		}
		if res.Content != "hello" {
			t.Fatalf("Content = %q, want hello", res.Content)
		}
		mu.Lock()
		gotKeys := append([]string(nil), keys...)
		mu.Unlock()
		if want := []string{"you-first", "you-second"}; !reflect.DeepEqual(gotKeys, want) {
			t.Fatalf("X-API-Key sequence = %v, want %v", gotKeys, want)
		}
		if got := p.AvailableKeys(); got != 1 {
			t.Fatalf("AvailableKeys() = %d, want 1 (first key cooling, second ready)", got)
		}
	})
}

func makeSequence(prefix string, n int) []string {
	out := make([]string, n)
	for i := range n {
		out[i] = fmt.Sprintf("%s-%d", prefix, i)
	}
	return out
}

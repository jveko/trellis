package exa_test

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
	"github.com/jveko/trellis/internal/provider/exa"
)

type searchBodyText struct {
	MaxCharacters int `json:"maxCharacters"`
}

type searchRequestBody struct {
	Query      string `json:"query"`
	NumResults int    `json:"numResults"`
	Type       string `json:"type"`
	Category   string `json:"category"`
	Contents   struct {
		Highlights  bool            `json:"highlights"`
		Text        *searchBodyText `json:"text"`
		MaxAgeHours *int            `json:"maxAgeHours"`
	} `json:"contents"`
	IncludeDomains     []string `json:"includeDomains"`
	ExcludeDomains     []string `json:"excludeDomains"`
	StartPublishedDate string   `json:"startPublishedDate"`
	EndPublishedDate   string   `json:"endPublishedDate"`
	UserLocation       string   `json:"userLocation"`
}

type answerRequestBody struct {
	Query        string `json:"query"`
	UserLocation string `json:"userLocation"`
}

type contentsRequestBody struct {
	URLs []string `json:"urls"`
	Text struct {
		MaxCharacters int `json:"maxCharacters"`
	} `json:"text"`
	MaxAgeHours *int `json:"maxAgeHours"`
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
	p := exa.New(exa.Config{APIKeys: []string{"k1", "k2"}})
	if p.Name() != "exa" {
		t.Fatalf("Name() = %q, want exa", p.Name())
	}
	caps := p.Capabilities()
	for _, want := range []provider.Capability{provider.CapSearch, provider.CapExtract, provider.CapAnswer} {
		if !caps.Has(want) {
			t.Fatalf("Capabilities() missing %q: %v", want, caps)
		}
	}
	if caps.Has(provider.CapNewsTopic) {
		t.Fatalf("Capabilities() = %v, want only search/extract/answer", caps)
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

	t.Run("explicit options and result mapping", func(t *testing.T) {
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
			gotAuth = r.Header.Get("Authorization")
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
			_, _ = io.WriteString(w, `{"results":[`+
				`{"title":"Exa","url":"https://exa.test","highlights":["h1","h2"],"text":"body text","publishedDate":"2026-02-03","author":"Ada Lovelace"},`+
				`{"title":"TextFallback","url":"https://sum.test","text":"text body"},`+
				`{"title":"TextOnly","url":"https://text.test","text":"text only"},`+
				`{"title":"NoURL","url":"","text":"no url"}]}`)
		}))
		defer srv.Close()

		p := exa.New(exa.Config{
			APIKeys: []string{"exa-key"},
			BaseURL: srv.URL + "/",
			Client:  srv.Client(),
		})
		out, err := p.Search(context.Background(), provider.SearchQuery{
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
		if gotMeth != http.MethodPost || gotPath != "/search" {
			t.Fatalf("request = %s %s, want POST /search", gotMeth, gotPath)
		}
		if gotAuth != "Bearer exa-key" {
			t.Fatalf("Authorization = %q, want Bearer exa-key", gotAuth)
		}
		if gotCT != "application/json" || gotAcc != "application/json" {
			t.Fatalf("headers Content-Type=%q Accept=%q", gotCT, gotAcc)
		}
		if gotBody.Query != "golang" || gotBody.NumResults != 5 || gotBody.Type != "" || gotBody.Category != "" ||
			!gotBody.Contents.Highlights || gotBody.Contents.Text == nil ||
			gotBody.Contents.Text.MaxCharacters != 10000 || gotBody.Contents.MaxAgeHours != nil ||
			!reflect.DeepEqual(gotBody.IncludeDomains, []string{"go.dev"}) ||
			!reflect.DeepEqual(gotBody.ExcludeDomains, []string{"spam.test"}) ||
			gotBody.StartPublishedDate != "2026-01-01T00:00:00.000Z" ||
			gotBody.EndPublishedDate != "2026-02-01T23:59:59.999Z" ||
			gotBody.UserLocation != "US" {
			t.Fatalf("request body = %+v", gotBody)
		}
		raw := string(rawBody)
		if strings.Contains(raw, `"type"`) {
			t.Fatalf("raw body = %s, must omit type", rawBody)
		}
		if strings.Contains(raw, `"category"`) {
			t.Fatalf("raw body = %s, must omit category for plain search", rawBody)
		}
		if !strings.Contains(raw, `"startPublishedDate":"2026-01-01T00:00:00.000Z"`) {
			t.Fatalf("raw body = %s, want RFC3339 ms startPublishedDate", rawBody)
		}
		if !strings.Contains(raw, `"endPublishedDate":"2026-02-01T23:59:59.999Z"`) {
			t.Fatalf("raw body = %s, want RFC3339 ms endPublishedDate", rawBody)
		}
		if !strings.Contains(raw, `"userLocation":"US"`) {
			t.Fatalf("raw body = %s, want userLocation US", rawBody)
		}
		if !strings.Contains(raw, `"text":{"maxCharacters":10000}`) {
			t.Fatalf("raw body = %s, want capped contents.text maxCharacters 10000", rawBody)
		}
		if len(out.Results) != 4 {
			t.Fatalf("len(Results) = %d, want 4", len(out.Results))
		}
		first := out.Results[0]
		if first.Title != "Exa" || first.URL != "https://exa.test" || first.Snippet != "h1 ... h2" ||
			first.Content != "body text" || first.Published != "2026-02-03" || first.Author != "Ada Lovelace" ||
			first.Provider != "exa" || first.Source != "web" {
			t.Fatalf("result[0] = %+v", first)
		}
		second := out.Results[1]
		if second.Snippet != "text body" || second.Content != "text body" {
			t.Fatalf("result[1] = %+v, want text fallback snippet and content", second)
		}
		third := out.Results[2]
		if third.Snippet != "text only" || third.Content != "text only" {
			t.Fatalf("result[2] = %+v, want text fallback", third)
		}
		if len(out.Citations) != 3 {
			t.Fatalf("len(Citations) = %d, want 3 non-empty URLs", len(out.Citations))
		}
		for i, want := range []provider.Citation{
			{Title: "Exa", URL: "https://exa.test"},
			{Title: "TextFallback", URL: "https://sum.test"},
			{Title: "TextOnly", URL: "https://text.test"},
		} {
			if out.Citations[i] != want {
				t.Fatalf("Citation[%d] = %+v, want %+v", i, out.Citations[i], want)
			}
		}
	})

	t.Run("fresh search modifiers", func(t *testing.T) {
		t.Parallel()
		tests := []struct {
			name         string
			modify       func(*provider.SearchQuery)
			wantCategory string
			wantMaxAge   bool
			wantResponse string
			wantContent  string
		}{
			{
				name:         "plain search",
				modify:       func(q *provider.SearchQuery) { q.Mode = "web" },
				wantCategory: "",
				wantMaxAge:   false,
				wantResponse: `{"results":[{"title":"T","url":"https://t.test","highlights":["h"],"text":"body"}]}`,
				wantContent:  "",
			},
			{
				name:         "mode news",
				modify:       func(q *provider.SearchQuery) { q.Mode = "news" },
				wantCategory: "news",
				wantMaxAge:   true,
			},
			{
				name:         "intent news",
				modify:       func(q *provider.SearchQuery) { q.Intent = "news" },
				wantCategory: "news",
				wantMaxAge:   true,
			},
			{
				name:         "intent status",
				modify:       func(q *provider.SearchQuery) { q.Intent = "status" },
				wantCategory: "news",
				wantMaxAge:   true,
			},
			{
				name:         "force fresh",
				modify:       func(q *provider.SearchQuery) { q.ForceFresh = true },
				wantCategory: "",
				wantMaxAge:   true,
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
				resp := tc.wantResponse
				if resp == "" {
					resp = `{"results":[]}`
				}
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
					_, _ = io.WriteString(w, resp)
				}))
				defer srv.Close()

				q := provider.SearchQuery{Query: "q"}
				tc.modify(&q)
				p := exa.New(exa.Config{
					APIKeys: []string{"exa-key"},
					BaseURL: srv.URL,
					Client:  srv.Client(),
				})
				out, err := p.Search(context.Background(), q)
				if err != nil {
					t.Fatalf("Search() error = %v", err)
				}
				<-done
				if gotBody.Query != "q" || gotBody.NumResults != 10 ||
					!gotBody.Contents.Highlights || gotBody.Contents.Text != nil ||
					gotBody.Type != "" || gotBody.Category != tc.wantCategory {
					t.Fatalf("request body = %+v, want category %q and no type", gotBody, tc.wantCategory)
				}
				raw := string(rawBody)
				if strings.Contains(raw, `"type"`) || strings.Contains(raw, "fast") {
					t.Fatalf("raw body = %s, must not send deprecated type fast", rawBody)
				}
				if tc.wantCategory == "" {
					if strings.Contains(raw, `"category"`) {
						t.Fatalf("raw body = %s, must omit category", rawBody)
					}
				} else if !strings.Contains(raw, `"category":"`+tc.wantCategory+`"`) {
					t.Fatalf("raw body = %s, want category %q", rawBody, tc.wantCategory)
				}
				if tc.wantMaxAge {
					if gotBody.Contents.MaxAgeHours == nil || *gotBody.Contents.MaxAgeHours != 0 {
						t.Fatalf("contents.maxAgeHours = %v, want 0", gotBody.Contents.MaxAgeHours)
					}
					if !strings.Contains(raw, `"maxAgeHours":0`) {
						t.Fatalf("raw body = %s, want maxAgeHours 0", rawBody)
					}
				} else {
					if gotBody.Contents.MaxAgeHours != nil {
						t.Fatalf("contents.maxAgeHours = %d, want omitted", *gotBody.Contents.MaxAgeHours)
					}
					if strings.Contains(raw, "maxAgeHours") {
						t.Fatalf("raw body = %s, must omit maxAgeHours", rawBody)
					}
				}
				if len(out.Results) == 1 && out.Results[0].Content != tc.wantContent {
					t.Fatalf("Content = %q, want %q when IncludeContent false", out.Results[0].Content, tc.wantContent)
				}
			})
		}
	})
}

func TestSearchLiteAndFreshnessTypeMapping(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name         string
		depth        string
		modify       func(*provider.SearchQuery)
		wantType     string
		wantCategory string
		wantMaxAge   bool
	}{
		{
			name:         "lite news keeps category and omits freshness",
			depth:        "lite",
			modify:       func(q *provider.SearchQuery) { q.Mode = "news" },
			wantType:     "lite",
			wantCategory: "news",
			wantMaxAge:   false,
		},
		{
			name:         "lite news intent keeps category and omits freshness",
			depth:        "lite",
			modify:       func(q *provider.SearchQuery) { q.Intent = "news" },
			wantType:     "lite",
			wantCategory: "news",
			wantMaxAge:   false,
		},
		{
			name:         "lite status intent keeps category and omits freshness",
			depth:        "lite",
			modify:       func(q *provider.SearchQuery) { q.Intent = "status" },
			wantType:     "lite",
			wantCategory: "news",
			wantMaxAge:   false,
		},
		{
			name:       "lite force fresh upgrades to auto with freshness",
			depth:      "lite",
			modify:     func(q *provider.SearchQuery) { q.ForceFresh = true },
			wantType:   "auto",
			wantMaxAge: true,
		},
		{
			name:         "deep-lite keeps freshness",
			depth:        "deep-lite",
			modify:       func(q *provider.SearchQuery) { q.Mode = "news" },
			wantType:     "deep-lite",
			wantCategory: "news",
			wantMaxAge:   true,
		},
		{
			name:       "fast force fresh upgrades to auto with freshness",
			depth:      "fast",
			modify:     func(q *provider.SearchQuery) { q.ForceFresh = true },
			wantType:   "auto",
			wantMaxAge: true,
		},
		{
			name:         "fast news uses auto with freshness",
			depth:        "fast",
			modify:       func(q *provider.SearchQuery) { q.Mode = "news" },
			wantType:     "auto",
			wantCategory: "news",
			wantMaxAge:   true,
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

			q := provider.SearchQuery{Query: "q", SearchDepth: tc.depth}
			tc.modify(&q)
			p := exa.New(exa.Config{
				APIKeys: []string{"exa-key"},
				BaseURL: srv.URL,
				Client:  srv.Client(),
			})
			if _, err := p.Search(context.Background(), q); err != nil {
				t.Fatalf("Search() error = %v", err)
			}
			<-done
			if gotBody.Type != tc.wantType || gotBody.Category != tc.wantCategory {
				t.Fatalf("type=%q category=%q, want %q/%q", gotBody.Type, gotBody.Category, tc.wantType, tc.wantCategory)
			}
			if !strings.Contains(string(rawBody), `"type":"`+tc.wantType+`"`) {
				t.Fatalf("raw body = %s, want type %q", rawBody, tc.wantType)
			}
			raw := string(rawBody)
			if tc.wantCategory == "" {
				if strings.Contains(raw, `"category"`) {
					t.Fatalf("raw body = %s, must omit category", rawBody)
				}
			} else if !strings.Contains(raw, `"category":"`+tc.wantCategory+`"`) {
				t.Fatalf("raw body = %s, want category %q", rawBody, tc.wantCategory)
			}
			if tc.wantMaxAge {
				if gotBody.Contents.MaxAgeHours == nil || *gotBody.Contents.MaxAgeHours != 0 {
					t.Fatalf("contents.maxAgeHours = %v, want 0", gotBody.Contents.MaxAgeHours)
				}
			} else {
				if gotBody.Contents.MaxAgeHours != nil {
					t.Fatalf("contents.maxAgeHours = %d, want omitted", *gotBody.Contents.MaxAgeHours)
				}
				if strings.Contains(raw, "maxAgeHours") {
					t.Fatalf("raw body = %s, must omit maxAgeHours", rawBody)
				}
			}
		})
	}
}

func TestSearchAnswerSoftFail(t *testing.T) {
	t.Parallel()
	searchCitation := provider.Citation{Title: "T", URL: "https://t.test"}
	tests := []struct {
		name          string
		answerStatus  int
		answerBody    string
		wantAnswer    string
		wantCitations []provider.Citation
	}{
		{
			name:         "answer success merges and dedupes citations",
			answerStatus: http.StatusOK,
			answerBody: `{"answer":"exa answer","citations":[` +
				`{"title":"Source","url":"https://source.test"},` +
				`{"title":"Duplicate","url":"https://t.test"},` +
				`{"title":"Source Again","url":"https://source.test"},` +
				`{"title":"No URL","url":""}]}`,
			wantAnswer:    "exa answer",
			wantCitations: []provider.Citation{searchCitation, {Title: "Source", URL: "https://source.test"}},
		},
		{
			name:          "answer failure is soft",
			answerStatus:  http.StatusInternalServerError,
			answerBody:    "boom",
			wantAnswer:    "",
			wantCitations: []provider.Citation{searchCitation},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var (
				mu            sync.Mutex
				paths         []string
				answerAuth    string
				answerRequest int
				answerBody    answerRequestBody
			)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				paths = append(paths, r.URL.Path)
				if r.URL.Path == "/answer" {
					answerRequest++
					answerAuth = r.Header.Get("Authorization")
					data, err := io.ReadAll(r.Body)
					if err != nil {
						t.Errorf("read answer body: %v", err)
					} else if err := json.Unmarshal(data, &answerBody); err != nil {
						t.Errorf("decode answer body: %v", err)
					}
				}
				mu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				if r.URL.Path == "/answer" {
					w.WriteHeader(tc.answerStatus)
					_, _ = io.WriteString(w, tc.answerBody)
					return
				}
				_, _ = io.WriteString(w, `{"results":[{"title":"T","url":"https://t.test","text":"body"}]}`)
			}))
			defer srv.Close()

			p := exa.New(exa.Config{
				APIKeys: []string{"exa-key"},
				BaseURL: srv.URL,
				Client:  srv.Client(),
			})
			out, err := p.Search(context.Background(), provider.SearchQuery{
				Query:         "q",
				Country:       "united states",
				IncludeAnswer: true,
			})
			if err != nil {
				t.Fatalf("Search() error = %v", err)
			}
			mu.Lock()
			gotPaths := append([]string(nil), paths...)
			gotAnswerRequests := answerRequest
			gotAnswerAuth := answerAuth
			gotAnswerBody := answerBody
			mu.Unlock()
			searchPaths, answerPaths := 0, 0
			for _, path := range gotPaths {
				switch path {
				case "/search":
					searchPaths++
				case "/answer":
					answerPaths++
				}
			}
			if searchPaths != 1 || answerPaths != 1 || len(gotPaths) != 2 {
				t.Fatalf("request paths = %v, want one /search and one /answer", gotPaths)
			}
			if gotAnswerRequests != 1 {
				t.Fatalf("/answer requests = %d, want 1", gotAnswerRequests)
			}
			if gotAnswerAuth != "Bearer exa-key" {
				t.Fatalf("/answer Authorization = %q, want Bearer exa-key", gotAnswerAuth)
			}
			if gotAnswerBody.Query != "q" || gotAnswerBody.UserLocation != "US" {
				t.Fatalf("/answer body = %+v, want query q and userLocation US", gotAnswerBody)
			}
			if out.Answer != tc.wantAnswer {
				t.Fatalf("Answer = %q, want %q", out.Answer, tc.wantAnswer)
			}
			if !reflect.DeepEqual(out.Citations, tc.wantCitations) {
				t.Fatalf("Citations = %+v, want %+v", out.Citations, tc.wantCitations)
			}
			if len(out.Results) != 1 || out.Results[0].URL != "https://t.test" {
				t.Fatalf("Results = %+v, want search results preserved", out.Results)
			}
		})
	}
}

func TestSearchRequestsAnswerConcurrently(t *testing.T) {
	t.Parallel()
	answerStarted := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/answer" {
			close(answerStarted)
			_, _ = io.WriteString(w, `{"answer":"parallel answer","citations":[]}`)
			return
		}
		select {
		case <-answerStarted:
		case <-r.Context().Done():
			return
		}
		_, _ = io.WriteString(w, `{"results":[{"title":"T","url":"https://t.test","text":"body"}]}`)
	}))
	defer srv.Close()

	p := exa.New(exa.Config{APIKeys: []string{"exa-key"}, BaseURL: srv.URL, Client: srv.Client()})
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	out, err := p.Search(ctx, provider.SearchQuery{Query: "q", IncludeAnswer: true})
	if err != nil {
		t.Fatalf("Search() error = %v, want concurrent answer and search success", err)
	}
	if out.Answer != "parallel answer" {
		t.Fatalf("Answer = %q, want parallel answer", out.Answer)
	}
	if len(out.Results) != 1 || out.Results[0].URL != "https://t.test" {
		t.Fatalf("Results = %+v, want search results", out.Results)
	}
}

func TestSearchAnswerFailureDoesNotPoisonProvider(t *testing.T) {
	t.Parallel()
	var (
		mu             sync.Mutex
		searchRequests int
		answerRequests int
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		if r.URL.Path == "/answer" {
			answerRequests++
			mu.Unlock()
			w.WriteHeader(http.StatusPaymentRequired)
			_, _ = io.WriteString(w, "no credits")
			return
		}
		searchRequests++
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"results":[{"title":"T","url":"https://t.test","text":"ok"}]}`)
	}))
	defer srv.Close()

	p := exa.New(exa.Config{
		APIKeys: []string{"exa-first", "exa-second"},
		BaseURL: srv.URL,
		Client:  srv.Client(),
	})
	for range 6 {
		out, err := p.Search(context.Background(), provider.SearchQuery{Query: "q", IncludeAnswer: true})
		if err != nil {
			t.Fatalf("Search() error = %v", err)
		}
		if out.Answer != "" || len(out.Results) != 1 {
			t.Fatalf("Search() output = %+v, want search result and empty answer", out)
		}
	}
	if got := p.AvailableKeys(); got != 2 {
		t.Fatalf("AvailableKeys() = %d, want 2 (answer failures must not cool keys)", got)
	}
	if got := p.CircuitState(); got != "closed" {
		t.Fatalf("CircuitState() = %q, want closed (answer failures must not open breaker)", got)
	}
	mu.Lock()
	gotSearches, gotAnswers := searchRequests, answerRequests
	mu.Unlock()
	if gotSearches != 6 || gotAnswers != 6 {
		t.Fatalf("requests search=%d answer=%d, want 6/6", gotSearches, gotAnswers)
	}
}

func TestExtractRequestMappingSelectionAndTruncation(t *testing.T) {
	t.Parallel()
	const rawURL = "https://example.com/page"
	tests := []struct {
		name          string
		maxInput      int
		wantMax       int
		response      string
		wantURL       string
		wantTitle     string
		wantContent   string
		wantTruncated bool
	}{
		{
			name:          "default max chars selects matching URL",
			maxInput:      0,
			wantMax:       8016,
			response:      `{"results":[{"url":"https://other.example.com/","title":"Other","text":"other text"},{"url":"https://example.com/page","title":"Matching Page","text":"abcdef"}]}`,
			wantURL:       rawURL,
			wantTitle:     "Matching Page",
			wantContent:   "abcdef",
			wantTruncated: false,
		},
		{
			name:          "explicit max chars",
			maxInput:      123,
			wantMax:       139,
			response:      `{"results":[{"url":"https://example.com/page","title":"Matching Page","text":"abcdef"}]}`,
			wantURL:       rawURL,
			wantTitle:     "Matching Page",
			wantContent:   "abcdef",
			wantTruncated: false,
		},
		{
			name:          "truncates to max chars",
			maxInput:      4,
			wantMax:       20,
			response:      `{"results":[{"url":"https://example.com/page","title":"Matching Page","text":"abcdef"}]}`,
			wantURL:       rawURL,
			wantTitle:     "Matching Page",
			wantContent:   "abcd",
			wantTruncated: true,
		},
		{
			name:          "upstream response filling probe cap is marked truncated",
			maxInput:      100,
			wantMax:       116,
			response:      `{"results":[{"url":"https://example.com/page","title":"Matching Page","text":"` + strings.Repeat("a", 116) + `"}]}`,
			wantURL:       rawURL,
			wantTitle:     "Matching Page",
			wantContent:   strings.Repeat("a", 100),
			wantTruncated: true,
		},
		{
			name:          "no matching URL uses first result",
			maxInput:      100,
			wantMax:       116,
			response:      `{"results":[{"url":"https://other.example.com/","title":"First","text":"first text"}]}`,
			wantURL:       "https://other.example.com/",
			wantTitle:     "First",
			wantContent:   "first text",
			wantTruncated: false,
		},
		{
			name:          "max chars above documented limit clamps",
			maxInput:      9_000_000,
			wantMax:       5_000_000,
			response:      `{"results":[{"url":"https://example.com/page","title":"Matching Page","text":"abcdef"}]}`,
			wantURL:       rawURL,
			wantTitle:     "Matching Page",
			wantContent:   "abcdef",
			wantTruncated: false,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var (
				gotBody contentsRequestBody
				gotAuth string
				done    = make(chan struct{})
			)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				defer close(done)
				if r.Method != http.MethodPost || r.URL.Path != "/contents" {
					t.Errorf("request = %s %s, want POST /contents", r.Method, r.URL.Path)
				}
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
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, tc.response)
			}))
			defer srv.Close()

			p := exa.New(exa.Config{
				APIKeys: []string{"exa-key"},
				BaseURL: srv.URL,
				Client:  srv.Client(),
			})
			res, err := p.Extract(context.Background(), provider.ExtractQuery{URL: rawURL, MaxChars: tc.maxInput})
			if err != nil {
				t.Fatalf("Extract() error = %v", err)
			}
			<-done
			if gotAuth != "Bearer exa-key" {
				t.Fatalf("Authorization = %q, want Bearer exa-key", gotAuth)
			}
			if len(gotBody.URLs) != 1 || gotBody.URLs[0] != rawURL || gotBody.Text.MaxCharacters != tc.wantMax {
				t.Fatalf("request body = %+v, want urls=[%s] maxCharacters=%d", gotBody, rawURL, tc.wantMax)
			}
			if res.URL != tc.wantURL || res.Title != tc.wantTitle || res.Provider != "exa" ||
				res.Content != tc.wantContent || res.Truncated != tc.wantTruncated {
				t.Fatalf("Extract() = %+v, want url=%q title=%q content=%q truncated=%v",
					res, tc.wantURL, tc.wantTitle, tc.wantContent, tc.wantTruncated)
			}
		})
	}
}

func TestExtractErrors(t *testing.T) {
	t.Parallel()
	const rawURL = "https://example.com/page"
	tests := []struct {
		name          string
		status        int
		response      string
		wantStatus    int
		wantBody      string
		wantRetryable bool
	}{
		{
			name:       "missing results",
			status:     http.StatusOK,
			response:   `{"results":[]}`,
			wantStatus: 0,
			wantBody:   "no results",
		},
		{
			name:       "empty text",
			status:     http.StatusOK,
			response:   `{"results":[{"url":"https://example.com/page","title":"T","text":"  \n "}]}`,
			wantStatus: 0,
			wantBody:   "empty content",
		},
		{
			name:          "unauthorized",
			status:        http.StatusUnauthorized,
			response:      "bad credentials",
			wantStatus:    http.StatusUnauthorized,
			wantBody:      "bad credentials",
			wantRetryable: true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.response)
			}))
			defer srv.Close()
			const secret = "exa-secret-key"
			p := exa.New(exa.Config{
				APIKeys: []string{secret},
				BaseURL: srv.URL,
				Client:  srv.Client(),
			})
			_, err := p.Extract(context.Background(), provider.ExtractQuery{URL: rawURL, MaxChars: 100})
			if err == nil {
				t.Fatal("Extract() error = nil, want error")
			}
			var httpErr *provider.HTTPError
			if !errors.As(err, &httpErr) {
				t.Fatalf("error = %v, want *provider.HTTPError", err)
			}
			if httpErr.Provider != "exa" || httpErr.Status != tc.wantStatus ||
				httpErr.Body != tc.wantBody || httpErr.Retryable != tc.wantRetryable {
				t.Fatalf("HTTPError = %+v, want provider exa status %d body %q retryable %v",
					*httpErr, tc.wantStatus, tc.wantBody, tc.wantRetryable)
			}
			if strings.Contains(err.Error(), secret) {
				t.Fatalf("error leaked API key: %v", err)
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
		{name: "403 team block rotates keys", status: http.StatusForbidden, body: `{"tag":"TEAM_BLOCKED"}`, wantAvailable: 1},
		{name: "500 server error rotates keys without penalizing the key", status: http.StatusInternalServerError, body: "upstream down", wantAvailable: 2},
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
				_, _ = io.WriteString(w, `{"results":[{"title":"T","url":"https://t.test","text":"ok"}]}`)
			}))
			defer srv.Close()

			p := exa.New(exa.Config{
				APIKeys: []string{"exa-first", "exa-second"},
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
			want := []string{"Bearer exa-first", "Bearer exa-second"}
			if !reflect.DeepEqual(gotAuths, want) {
				t.Fatalf("Authorization sequence = %v, want %v", gotAuths, want)
			}
			if got := p.AvailableKeys(); got != tc.wantAvailable {
				t.Fatalf("AvailableKeys() = %d, want %d after first key rotation", got, tc.wantAvailable)
			}
		})
	}
}

func TestSearchNoMoreCredits402RotatesWithoutTeamCooldown(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name        string
		path        string
		successBody string
		call        func(*exa.Provider) error
	}{
		{
			name:        "search",
			path:        "/search",
			successBody: `{"results":[{"title":"T","url":"https://t.test","text":"ok"}]}`,
			call: func(p *exa.Provider) error {
				_, err := p.Search(context.Background(), provider.SearchQuery{Query: "q"})
				return err
			},
		},
		{
			name:        "extract",
			path:        "/contents",
			successBody: `{"results":[{"url":"https://example.com/page","title":"T","text":"ok"}]}`,
			call: func(p *exa.Provider) error {
				_, err := p.Extract(context.Background(), provider.ExtractQuery{URL: "https://example.com/page"})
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
				if r.URL.Path != tc.path {
					t.Errorf("path = %q, want %q", r.URL.Path, tc.path)
					w.WriteHeader(http.StatusNotFound)
					return
				}
				mu.Lock()
				auths = append(auths, r.Header.Get("Authorization"))
				n := len(auths)
				mu.Unlock()
				if n == 1 {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusPaymentRequired)
					_, _ = io.WriteString(w, `{"requestId":"req-402","error":"No more credits","tag":"NO_MORE_CREDITS"}`)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, tc.successBody)
			}))
			defer srv.Close()

			p := exa.New(exa.Config{
				APIKeys: []string{"exa-first", "exa-second"},
				BaseURL: srv.URL,
				Client:  srv.Client(),
			})
			if err := tc.call(p); err != nil {
				t.Fatalf("first call error = %v, want rotation past NO_MORE_CREDITS 402", err)
			}
			if got := p.AvailableKeys(); got != 1 {
				t.Fatalf("AvailableKeys() = %d, want 1 (first key cooling for 60s)", got)
			}
			if err := tc.call(p); err != nil {
				t.Fatalf("follow-up call error = %v, want no team cooldown", err)
			}
			mu.Lock()
			gotAuths := append([]string(nil), auths...)
			mu.Unlock()
			want := []string{"Bearer exa-first", "Bearer exa-second", "Bearer exa-second"}
			if !reflect.DeepEqual(gotAuths, want) {
				t.Fatalf("Authorization sequence = %v, want %v", gotAuths, want)
			}
		})
	}
}

func TestSearch402AllKeysExhaustedReturnsQuotaError(t *testing.T) {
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
		w.WriteHeader(http.StatusPaymentRequired)
		_, _ = io.WriteString(w, `{"requestId":"req-402","error":"No more credits","tag":"NO_MORE_CREDITS"}`)
	}))
	defer srv.Close()

	p := exa.New(exa.Config{
		APIKeys: []string{"exa-first", "exa-second"},
		BaseURL: srv.URL,
		Client:  srv.Client(),
	})
	_, err := p.Search(context.Background(), provider.SearchQuery{Query: "q"})
	var httpErr *provider.HTTPError
	if !errors.As(err, &httpErr) {
		t.Fatalf("Search() error = %v, want *provider.HTTPError", err)
	}
	if httpErr.Provider != "exa" || httpErr.Status != http.StatusPaymentRequired ||
		httpErr.Body != "No more credits" || !httpErr.Retryable || httpErr.RetryAfter != 60*time.Second ||
		httpErr.UpstreamCode != "NO_MORE_CREDITS" || httpErr.RequestID != "req-402" {
		t.Fatalf("HTTPError = %+v, want retryable exa 402 with 60s cooldown and metadata", *httpErr)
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
	if want := []string{"Bearer exa-first", "Bearer exa-second"}; !reflect.DeepEqual(gotAuths, want) {
		t.Fatalf("Authorization sequence = %v, want %v (both keys exhausted)", gotAuths, want)
	}
	if got := p.AvailableKeys(); got != 0 {
		t.Fatalf("AvailableKeys() = %d, want 0 (both keys cooling)", got)
	}

	_, err = p.Search(context.Background(), provider.SearchQuery{Query: "q"})
	if !errors.As(err, &httpErr) {
		t.Fatalf("follow-up Search() error = %v, want *provider.HTTPError", err)
	}
	if httpErr.Status != http.StatusTooManyRequests || !httpErr.Retryable ||
		!strings.Contains(httpErr.Body, "all API keys are cooling down") ||
		strings.Contains(httpErr.Body, "team cooldown") || httpErr.RetryAfter <= 0 {
		t.Fatalf("follow-up HTTPError = %+v, want 429 all keys cooling without team cooldown", *httpErr)
	}
	mu.Lock()
	gotAuths = append([]string(nil), auths...)
	mu.Unlock()
	if len(gotAuths) != 2 {
		t.Fatalf("follow-up Authorization sequence = %v, want no additional upstream request", gotAuths)
	}
}

func TestKeyBudget402RotatesKeyWithoutTeamCooldown(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name        string
		path        string
		successBody string
		call        func(*exa.Provider) error
	}{
		{
			name:        "search",
			path:        "/search",
			successBody: `{"results":[{"title":"T","url":"https://t.test","text":"ok"}]}`,
			call: func(p *exa.Provider) error {
				_, err := p.Search(context.Background(), provider.SearchQuery{Query: "q"})
				return err
			},
		},
		{
			name:        "extract",
			path:        "/contents",
			successBody: `{"results":[{"url":"https://example.com/page","title":"T","text":"ok"}]}`,
			call: func(p *exa.Provider) error {
				_, err := p.Extract(context.Background(), provider.ExtractQuery{URL: "https://example.com/page"})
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
				if r.URL.Path != tc.path {
					t.Errorf("path = %q, want %q", r.URL.Path, tc.path)
					w.WriteHeader(http.StatusNotFound)
					return
				}
				mu.Lock()
				auths = append(auths, r.Header.Get("Authorization"))
				n := len(auths)
				mu.Unlock()
				if n == 1 {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusPaymentRequired)
					_, _ = io.WriteString(w, `{"requestId":"req-budget","error":"API key budget exceeded","tag":"API_KEY_BUDGET_EXCEEDED"}`)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, tc.successBody)
			}))
			defer srv.Close()

			p := exa.New(exa.Config{
				APIKeys: []string{"exa-first", "exa-second"},
				BaseURL: srv.URL,
				Client:  srv.Client(),
			})
			if err := tc.call(p); err != nil {
				t.Fatalf("first call error = %v, want rotation past key budget 402", err)
			}
			if got := p.AvailableKeys(); got != 1 {
				t.Fatalf("AvailableKeys() = %d, want 1 (first key exhausted for 60s)", got)
			}
			if err := tc.call(p); err != nil {
				t.Fatalf("follow-up call error = %v, want no team cooldown", err)
			}
			mu.Lock()
			gotAuths := append([]string(nil), auths...)
			mu.Unlock()
			want := []string{"Bearer exa-first", "Bearer exa-second", "Bearer exa-second"}
			if !reflect.DeepEqual(gotAuths, want) {
				t.Fatalf("Authorization sequence = %v, want %v", gotAuths, want)
			}
		})
	}
}

func TestSearchClampsNumResults(t *testing.T) {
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

	p := exa.New(exa.Config{APIKeys: []string{"exa-key"}, BaseURL: srv.URL, Client: srv.Client()})
	if _, err := p.Search(context.Background(), provider.SearchQuery{Query: "q", MaxResults: 250}); err != nil {
		t.Fatalf("Search() error = %v", err)
	}
	<-done
	if gotBody.NumResults != 100 {
		t.Fatalf("numResults = %d, want clamped 100", gotBody.NumResults)
	}
}

func TestForbiddenTerminalNoKeyRotation(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		call func(*exa.Provider) error
	}{
		{
			name: "search",
			call: func(p *exa.Provider) error {
				_, err := p.Search(context.Background(), provider.SearchQuery{Query: "q"})
				return err
			},
		},
		{
			name: "extract",
			call: func(p *exa.Provider) error {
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
				_, _ = io.WriteString(w, "forbidden")
			}))
			defer srv.Close()

			p := exa.New(exa.Config{
				APIKeys: []string{"exa-first", "exa-second"},
				BaseURL: srv.URL,
				Client:  srv.Client(),
			})
			err := tc.call(p)
			var httpErr *provider.HTTPError
			if !errors.As(err, &httpErr) {
				t.Fatalf("error = %v, want *provider.HTTPError", err)
			}
			if httpErr.Provider != "exa" || httpErr.Status != http.StatusForbidden || httpErr.Retryable {
				t.Fatalf("HTTPError = %+v, want non-retryable exa 403", *httpErr)
			}
			mu.Lock()
			gotAuths := append([]string(nil), auths...)
			gotRequests := requests
			mu.Unlock()
			if gotRequests != 1 || !reflect.DeepEqual(gotAuths, []string{"Bearer exa-first"}) {
				t.Fatalf("requests = %d auths = %v, want single request with first key", gotRequests, gotAuths)
			}
			if got := p.AvailableKeys(); got != 2 {
				t.Fatalf("AvailableKeys() = %d, want 2 (403 must not penalize keys)", got)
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
		{name: "GB code stays GB", country: "GB", want: "GB"},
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

			p := exa.New(exa.Config{
				APIKeys: []string{"exa-key"},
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
			if gotBody.UserLocation != tc.want {
				t.Fatalf("userLocation = %q, want %q", gotBody.UserLocation, tc.want)
			}
			if tc.want == "" {
				if strings.Contains(string(rawBody), `"userLocation"`) {
					t.Fatalf("raw body = %s, must omit userLocation", rawBody)
				}
			} else if !strings.Contains(string(rawBody), `"userLocation":"`+tc.want+`"`) {
				t.Fatalf("raw body = %s, want userLocation %q", rawBody, tc.want)
			}
		})
	}
}

func TestSearchDateNormalization(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		from      string
		to        string
		wantStart string
		wantEnd   string
	}{
		{
			name:      "date range uses start of day and end of day",
			from:      "2026-01-01",
			to:        "2026-02-01",
			wantStart: "2026-01-01T00:00:00.000Z",
			wantEnd:   "2026-02-01T23:59:59.999Z",
		},
		{
			name:      "RFC3339 start and end pass through",
			from:      "2026-03-04T05:06:07Z",
			to:        "2026-03-04T05:06:07Z",
			wantStart: "2026-03-04T05:06:07.000Z",
			wantEnd:   "2026-03-04T05:06:07.000Z",
		},
		{
			name:      "RFC3339 offsets converted to UTC",
			from:      "2026-03-04T05:06:07+02:00",
			to:        "2026-03-04T05:06:07-02:00",
			wantStart: "2026-03-04T03:06:07.000Z",
			wantEnd:   "2026-03-04T07:06:07.000Z",
		},
		{
			name:      "invalid dates omitted",
			from:      "2026-13-40",
			to:        "not-a-date",
			wantStart: "",
			wantEnd:   "",
		},
		{
			name:      "from date only",
			from:      "2026-01-05",
			wantStart: "2026-01-05T00:00:00.000Z",
			wantEnd:   "",
		},
		{
			name:      "to date only",
			to:        "2026-01-05",
			wantStart: "",
			wantEnd:   "2026-01-05T23:59:59.999Z",
		},
		{
			name:      "valid dates trimmed",
			from:      " 2026-01-05 ",
			to:        "\t2026-01-06\n",
			wantStart: "2026-01-05T00:00:00.000Z",
			wantEnd:   "2026-01-06T23:59:59.999Z",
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

			p := exa.New(exa.Config{
				APIKeys: []string{"exa-key"},
				BaseURL: srv.URL,
				Client:  srv.Client(),
			})
			if _, err := p.Search(context.Background(), provider.SearchQuery{
				Query:    "q",
				FromDate: tc.from,
				ToDate:   tc.to,
			}); err != nil {
				t.Fatalf("Search() error = %v", err)
			}
			<-done
			if gotBody.StartPublishedDate != tc.wantStart || gotBody.EndPublishedDate != tc.wantEnd {
				t.Fatalf("startPublishedDate=%q endPublishedDate=%q, want %q/%q",
					gotBody.StartPublishedDate, gotBody.EndPublishedDate, tc.wantStart, tc.wantEnd)
			}
			raw := string(rawBody)
			if tc.wantStart == "" && strings.Contains(raw, `"startPublishedDate"`) {
				t.Fatalf("raw body = %s, must omit startPublishedDate", rawBody)
			}
			if tc.wantStart != "" && !strings.Contains(raw, `"startPublishedDate":"`+tc.wantStart+`"`) {
				t.Fatalf("raw body = %s, want startPublishedDate %q", rawBody, tc.wantStart)
			}
			if tc.wantEnd == "" && strings.Contains(raw, `"endPublishedDate"`) {
				t.Fatalf("raw body = %s, must omit endPublishedDate", rawBody)
			}
			if tc.wantEnd != "" && !strings.Contains(raw, `"endPublishedDate":"`+tc.wantEnd+`"`) {
				t.Fatalf("raw body = %s, want endPublishedDate %q", rawBody, tc.wantEnd)
			}
		})
	}
}

func TestSearchTimeRangeMapping(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		timeRange string
		from      string
		offset    func(time.Time) time.Time
		wantExact string
		wantEmpty bool
	}{
		{
			name:      "day maps to startPublishedDate",
			timeRange: "day",
			offset:    func(now time.Time) time.Time { return now.Add(-24 * time.Hour) },
		},
		{
			name:      "week maps to startPublishedDate",
			timeRange: "week",
			offset:    func(now time.Time) time.Time { return now.Add(-7 * 24 * time.Hour) },
		},
		{
			name:      "month maps to startPublishedDate",
			timeRange: "month",
			offset:    func(now time.Time) time.Time { return testMonthsAgo(now, 1) },
		},
		{
			name:      "year maps to startPublishedDate",
			timeRange: "year",
			offset:    func(now time.Time) time.Time { return testMonthsAgo(now, 12) },
		},
		{
			name:      "FromDate absolute wins over TimeRange",
			timeRange: "week",
			from:      "2026-01-01",
			wantExact: "2026-01-01T00:00:00.000Z",
		},
		{
			name:      "invalid FromDate falls back to TimeRange",
			timeRange: "week",
			from:      "2026-13-40",
			offset:    func(now time.Time) time.Time { return now.Add(-7 * 24 * time.Hour) },
		},
		{
			name:      "unknown time range omitted",
			timeRange: "decade",
			wantEmpty: true,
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

			p := exa.New(exa.Config{
				APIKeys: []string{"exa-key"},
				BaseURL: srv.URL,
				Client:  srv.Client(),
			})
			before := time.Now().UTC()
			if _, err := p.Search(context.Background(), provider.SearchQuery{
				Query:     "q",
				TimeRange: tc.timeRange,
				FromDate:  tc.from,
			}); err != nil {
				t.Fatalf("Search() error = %v", err)
			}
			after := time.Now().UTC()
			<-done

			got := gotBody.StartPublishedDate
			if tc.wantExact != "" {
				if got != tc.wantExact {
					t.Fatalf("startPublishedDate = %q, want %q", got, tc.wantExact)
				}
				return
			}
			if tc.wantEmpty {
				if got != "" {
					t.Fatalf("startPublishedDate = %q, want omitted", got)
				}
				return
			}
			parsed, err := time.Parse(time.RFC3339Nano, got)
			if err != nil {
				t.Fatalf("startPublishedDate = %q, want ISO timestamp: %v", got, err)
			}
			earliest := tc.offset(before).Add(-2 * time.Second)
			latest := tc.offset(after).Add(2 * time.Second)
			if parsed.Before(earliest) || parsed.After(latest) {
				t.Fatalf("startPublishedDate = %q, want within [%s, %s]",
					got, earliest.Format(time.RFC3339Nano), latest.Format(time.RFC3339Nano))
			}
		})
	}
}

func TestSearchDepthTypeMapping(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name           string
		depth          string
		includeContent bool
		wantType       string
	}{
		{name: "empty omits type", depth: "", wantType: ""},
		{name: "unknown omits type", depth: "legacy", wantType: ""},
		{name: "deep", depth: "deep", wantType: "deep"},
		{name: "deep normalizes whitespace and case", depth: " DEEP ", wantType: "deep"},
		{name: "deep-lite", depth: "deep-lite", wantType: "deep-lite"},
		{name: "deep-reasoning maps to deep", depth: "deep-reasoning", includeContent: true, wantType: "deep"},
		{name: "reasoning maps to deep", depth: "reasoning", wantType: "deep"},
		{name: "fast maps to lite", depth: "fast", wantType: "lite"},
		{name: "instant maps to lite", depth: "instant", wantType: "lite"},
		{name: "lite", depth: "lite", wantType: "lite"},
		{name: "auto", depth: "auto", wantType: "auto"},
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
				_, _ = io.WriteString(w, `{"results":[{"title":"T","url":"https://t.test","text":"body","highlights":["h"]}]}`)
			}))
			defer srv.Close()

			p := exa.New(exa.Config{APIKeys: []string{"exa-key"}, BaseURL: srv.URL, Client: srv.Client()})
			out, err := p.Search(context.Background(), provider.SearchQuery{
				Query:          "q",
				SearchDepth:    tc.depth,
				IncludeContent: tc.includeContent,
			})
			if err != nil {
				t.Fatalf("Search() error = %v", err)
			}
			<-done
			if gotBody.Query != "q" || gotBody.NumResults != 10 || gotBody.Type != tc.wantType ||
				!gotBody.Contents.Highlights || gotBody.Category != "" {
				t.Fatalf("request body = %+v, want type %q", gotBody, tc.wantType)
			}
			if tc.includeContent {
				if gotBody.Contents.Text == nil || gotBody.Contents.Text.MaxCharacters != 10000 {
					t.Fatalf("contents.text = %+v, want maxCharacters 10000", gotBody.Contents.Text)
				}
			} else if gotBody.Contents.Text != nil {
				t.Fatalf("contents.text = %+v, want omitted without include_content", gotBody.Contents.Text)
			}
			raw := string(rawBody)
			if tc.wantType == "" {
				if strings.Contains(raw, `"type"`) {
					t.Fatalf("raw body = %s, must omit type", rawBody)
				}
			} else if !strings.Contains(raw, `"type":"`+tc.wantType+`"`) {
				t.Fatalf("raw body = %s, want type %q", rawBody, tc.wantType)
			}
			if len(out.Results) != 1 || out.Results[0].URL != "https://t.test" {
				t.Fatalf("Results = %+v, want mapped result", out.Results)
			}
		})
	}
}

func TestExtractForceFreshMaxAgeHours(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		forceFresh bool
		wantSent   bool
	}{
		{name: "false omits maxAgeHours", forceFresh: false, wantSent: false},
		{name: "true sends maxAgeHours zero", forceFresh: true, wantSent: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var (
				gotBody contentsRequestBody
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
				_, _ = io.WriteString(w, `{"results":[{"url":"https://example.com/page","title":"T","text":"ok"}]}`)
			}))
			defer srv.Close()

			p := exa.New(exa.Config{
				APIKeys: []string{"exa-key"},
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
			if tc.wantSent {
				if gotBody.MaxAgeHours == nil || *gotBody.MaxAgeHours != 0 {
					t.Fatalf("maxAgeHours = %v, want pointer to 0", gotBody.MaxAgeHours)
				}
				if !strings.Contains(string(rawBody), `"maxAgeHours":0`) {
					t.Fatalf("raw body = %s, want top-level maxAgeHours 0", rawBody)
				}
				return
			}
			if gotBody.MaxAgeHours != nil {
				t.Fatalf("maxAgeHours = %d, want omitted", *gotBody.MaxAgeHours)
			}
			if strings.Contains(string(rawBody), "maxAgeHours") {
				t.Fatalf("raw body = %s, must omit maxAgeHours", rawBody)
			}
		})
	}
}

func TestExtractContentsStatuses(t *testing.T) {
	t.Parallel()
	const rawURL = "https://example.com/page"

	t.Run("statuses-only failure returns typed error with tag status source and request id", func(t *testing.T) {
		t.Parallel()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"results":[],"statuses":[`+
				`{"id":"`+rawURL+`","status":"error","source":"cached","error":{"tag":"CRAWL_NOT_FOUND","httpStatusCode":404}}`+
				`],"requestId":"req-statuses"}`)
		}))
		defer srv.Close()

		p := exa.New(exa.Config{APIKeys: []string{"exa-key"}, BaseURL: srv.URL, Client: srv.Client()})
		_, err := p.Extract(context.Background(), provider.ExtractQuery{URL: rawURL, MaxChars: 100})
		var httpErr *provider.HTTPError
		if !errors.As(err, &httpErr) {
			t.Fatalf("Extract() error = %v, want *provider.HTTPError", err)
		}
		if httpErr.Provider != "exa" || httpErr.Status != 0 || httpErr.Retryable ||
			httpErr.UpstreamCode != "CRAWL_NOT_FOUND" || httpErr.RequestID != "req-statuses" {
			t.Fatalf("HTTPError = %+v, want non-retryable exa status 0 with tag CRAWL_NOT_FOUND requestId req-statuses", *httpErr)
		}
		for _, wantSub := range []string{rawURL, "CRAWL_NOT_FOUND", "HTTP 404", "source=cached"} {
			if !strings.Contains(httpErr.Body, wantSub) {
				t.Fatalf("HTTPError.Body = %q, want substring %q", httpErr.Body, wantSub)
			}
		}
		if info := provider.ClassifyError(err); info.Code != provider.ErrorCodeNoContent || info.Retryable ||
			info.UpstreamCode != "CRAWL_NOT_FOUND" || info.RequestID != "req-statuses" {
			t.Fatalf("classified error = %+v, want non-retryable no_usable_content with metadata", info)
		}
	})

	t.Run("empty result prefers statuses error over generic empty content", func(t *testing.T) {
		t.Parallel()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"results":[{"url":"`+rawURL+`","title":"T","text":"  "}],`+
				`"statuses":[{"id":"`+rawURL+`","status":"error","error":{"tag":"CRAWL_TIMEOUT","httpStatusCode":504}}]}`)
		}))
		defer srv.Close()

		p := exa.New(exa.Config{APIKeys: []string{"exa-key"}, BaseURL: srv.URL, Client: srv.Client()})
		_, err := p.Extract(context.Background(), provider.ExtractQuery{URL: rawURL, MaxChars: 100})
		var httpErr *provider.HTTPError
		if !errors.As(err, &httpErr) {
			t.Fatalf("Extract() error = %v, want *provider.HTTPError", err)
		}
		if httpErr.UpstreamCode != "CRAWL_TIMEOUT" || !strings.Contains(httpErr.Body, "HTTP 504") {
			t.Fatalf("HTTPError = %+v, want status error CRAWL_TIMEOUT HTTP 504", *httpErr)
		}
	})

	t.Run("partial result is preserved when another URL has status error", func(t *testing.T) {
		t.Parallel()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"results":[{"url":"https://other.example.com/","title":"Other","text":"partial text"}],`+
				`"statuses":[{"id":"`+rawURL+`","status":"error","error":{"tag":"CRAWL_NOT_FOUND","httpStatusCode":404}}]}`)
		}))
		defer srv.Close()

		p := exa.New(exa.Config{APIKeys: []string{"exa-key"}, BaseURL: srv.URL, Client: srv.Client()})
		res, err := p.Extract(context.Background(), provider.ExtractQuery{URL: rawURL, MaxChars: 100})
		if err != nil {
			t.Fatalf("Extract() error = %v, want partial result success", err)
		}
		if res.URL != "https://other.example.com/" || res.Title != "Other" || res.Content != "partial text" {
			t.Fatalf("Extract() = %+v, want partial result preserved", res)
		}
	})
}

func TestExtractContentsStatusRedactsAPIKey(t *testing.T) {
	t.Parallel()
	const secret = "exa-super-secret-key"
	const rawURL = "https://example.com/page"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"results":[],"statuses":[`+
			`{"id":"`+rawURL+`/`+secret+`","status":"error","source":"`+secret+`",`+
			`"error":{"tag":"TAG-`+secret+`","httpStatusCode":403}}`+
			`],"requestId":"req-`+secret+`"}`)
	}))
	defer srv.Close()

	p := exa.New(exa.Config{APIKeys: []string{secret}, BaseURL: srv.URL, Client: srv.Client()})
	_, err := p.Extract(context.Background(), provider.ExtractQuery{URL: rawURL, MaxChars: 100})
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
		"UpstreamCode": httpErr.UpstreamCode,
		"RequestID":    httpErr.RequestID,
	} {
		if strings.Contains(value, secret) {
			t.Fatalf("%s leaked API key: %q", name, value)
		}
	}
	if !strings.Contains(httpErr.Body, "HTTP 403") || !strings.Contains(httpErr.Body, "[redacted]") {
		t.Fatalf("HTTPError.Body = %q, want status details and redaction marker", httpErr.Body)
	}
	if !strings.HasPrefix(httpErr.UpstreamCode, "TAG-") || !strings.HasPrefix(httpErr.RequestID, "req-") {
		t.Fatalf("HTTPError metadata = %+v, want non-secret metadata preserved", *httpErr)
	}
}

func TestSearchAnswerSharesPoolPacingSlot(t *testing.T) {
	provider.EnablePacing()
	provider.ResetProviderPacingForTest()
	t.Cleanup(func() {
		provider.ResetProviderPacingForTest()
		provider.EnablePacing()
	})
	provider.SetProviderPacingForTest("exa", 0.001, 1, 8)

	var (
		mu       sync.Mutex
		requests int
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests++
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/answer" {
			_, _ = io.WriteString(w, `{"answer":"ok","citations":[]}`)
			return
		}
		_, _ = io.WriteString(w, `{"results":[{"title":"T","url":"https://t.test","text":"ok"}]}`)
	}))
	defer srv.Close()

	p := exa.New(exa.Config{APIKeys: []string{"exa-key"}, BaseURL: srv.URL, Client: srv.Client()})
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	_, err := p.Search(ctx, provider.SearchQuery{Query: "q", IncludeAnswer: true})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Search() error = %v, want context.DeadlineExceeded while waiting for shared pacing token", err)
	}
	mu.Lock()
	gotRequests := requests
	mu.Unlock()
	if gotRequests != 1 {
		t.Fatalf("requests = %d, want 1 (search and answer must share the pool pacing bucket)", gotRequests)
	}
}

func TestSearchAnswerOversizedIsSoftFail(t *testing.T) {
	t.Parallel()
	var (
		mu             sync.Mutex
		answerRequests int
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/answer" {
			mu.Lock()
			answerRequests++
			mu.Unlock()
			_, _ = io.WriteString(w, `{"answer":"oversize","citations":[{"title":"S","url":"https://s.test"}]}`)
			_, _ = io.WriteString(w, strings.Repeat(" ", 8<<20))
			return
		}
		_, _ = io.WriteString(w, `{"results":[{"title":"T","url":"https://t.test","text":"body"}]}`)
	}))
	defer srv.Close()

	p := exa.New(exa.Config{APIKeys: []string{"exa-key"}, BaseURL: srv.URL, Client: srv.Client()})
	out, err := p.Search(context.Background(), provider.SearchQuery{Query: "q", IncludeAnswer: true})
	if err != nil {
		t.Fatalf("Search() error = %v, want soft-failed answer", err)
	}
	if out.Answer != "" {
		t.Fatalf("Answer = %q, want empty for oversized response", out.Answer)
	}
	wantCitations := []provider.Citation{{Title: "T", URL: "https://t.test"}}
	if !reflect.DeepEqual(out.Citations, wantCitations) {
		t.Fatalf("Citations = %+v, want %+v", out.Citations, wantCitations)
	}
	mu.Lock()
	gotAnswers := answerRequests
	mu.Unlock()
	if gotAnswers != 1 {
		t.Fatalf("/answer requests = %d, want 1", gotAnswers)
	}
}

func TestSearchAnswerCancellationDuringRead(t *testing.T) {
	t.Parallel()
	started := make(chan struct{})
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path != "/answer" {
			_, _ = io.WriteString(w, `{"results":[{"title":"T","url":"https://t.test","text":"body"}]}`)
			return
		}
		_, _ = io.WriteString(w, `{"answer":"partial`)
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
		close(started)
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	defer srv.Close()
	defer close(release)

	p := exa.New(exa.Config{APIKeys: []string{"exa-key"}, BaseURL: srv.URL, Client: srv.Client()})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	result := make(chan error, 1)
	go func() {
		_, err := p.Search(ctx, provider.SearchQuery{Query: "q", IncludeAnswer: true})
		result <- err
	}()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for /answer request")
	}
	cancel()
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Search() error = %v, want context.Canceled", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Search() did not return after context cancellation")
	}
}

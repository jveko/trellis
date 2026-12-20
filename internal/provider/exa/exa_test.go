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

type searchRequestBody struct {
	Query      string `json:"query"`
	NumResults int    `json:"numResults"`
	Type       string `json:"type"`
	Category   string `json:"category"`
	Contents   struct {
		Highlights  bool `json:"highlights"`
		Text        bool `json:"text"`
		MaxAgeHours *int `json:"maxAgeHours"`
	} `json:"contents"`
	IncludeDomains     []string `json:"includeDomains"`
	ExcludeDomains     []string `json:"excludeDomains"`
	StartPublishedDate string   `json:"startPublishedDate"`
	EndPublishedDate   string   `json:"endPublishedDate"`
	UserLocation       string   `json:"userLocation"`
}

type contentsRequestBody struct {
	URLs []string `json:"urls"`
	Text struct {
		MaxCharacters int `json:"maxCharacters"`
	} `json:"text"`
	MaxAgeHours *int `json:"maxAgeHours"`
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
	if caps.Has(provider.CapNewsTopic) || caps.Has(provider.CapSocial) {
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
				`{"title":"Exa","url":"https://exa.test","highlights":["h1","h2"],"summary":"sum","text":"body text","publishedDate":"2026-02-03","author":"Ada Lovelace"},`+
				`{"title":"Sum","url":"https://sum.test","summary":"summary only","text":"text body"},`+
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
			!gotBody.Contents.Highlights || !gotBody.Contents.Text || gotBody.Contents.MaxAgeHours != nil ||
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
		if second.Snippet != "summary only" || second.Content != "text body" {
			t.Fatalf("result[1] = %+v, want summary snippet and text content", second)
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
			{Title: "Sum", URL: "https://sum.test"},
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
					!gotBody.Contents.Highlights || gotBody.Contents.Text ||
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

func TestSearchAnswerSoftFail(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name         string
		answerStatus int
		answerBody   string
		wantAnswer   string
	}{
		{name: "answer success", answerStatus: http.StatusOK, answerBody: `{"answer":"exa answer"}`, wantAnswer: "exa answer"},
		{name: "answer failure is soft", answerStatus: http.StatusInternalServerError, answerBody: "boom", wantAnswer: ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var (
				mu            sync.Mutex
				paths         []string
				answerAuth    string
				answerRequest int
			)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				paths = append(paths, r.URL.Path)
				if r.URL.Path == "/answer" {
					answerRequest++
					answerAuth = r.Header.Get("Authorization")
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
			out, err := p.Search(context.Background(), provider.SearchQuery{Query: "q", IncludeAnswer: true})
			if err != nil {
				t.Fatalf("Search() error = %v", err)
			}
			mu.Lock()
			gotPaths := append([]string(nil), paths...)
			gotAnswerRequests := answerRequest
			gotAnswerAuth := answerAuth
			mu.Unlock()
			if !reflect.DeepEqual(gotPaths, []string{"/search", "/answer"}) {
				t.Fatalf("request paths = %v, want [/search /answer]", gotPaths)
			}
			if gotAnswerRequests != 1 {
				t.Fatalf("/answer requests = %d, want 1", gotAnswerRequests)
			}
			if gotAnswerAuth != "Bearer exa-key" {
				t.Fatalf("/answer Authorization = %q, want Bearer exa-key", gotAnswerAuth)
			}
			if out.Answer != tc.wantAnswer {
				t.Fatalf("Answer = %q, want %q", out.Answer, tc.wantAnswer)
			}
			if len(out.Results) != 1 || out.Results[0].URL != "https://t.test" {
				t.Fatalf("Results = %+v, want search results preserved", out.Results)
			}
		})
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
			wantMax:       8000,
			response:      `{"results":[{"url":"https://other.example.com/","title":"Other","text":"other text"},{"url":"https://example.com/page","title":"Matching Page","text":"abcdef"}]}`,
			wantURL:       rawURL,
			wantTitle:     "Matching Page",
			wantContent:   "abcdef",
			wantTruncated: false,
		},
		{
			name:          "explicit max chars",
			maxInput:      123,
			wantMax:       123,
			response:      `{"results":[{"url":"https://example.com/page","title":"Matching Page","text":"abcdef"}]}`,
			wantURL:       rawURL,
			wantTitle:     "Matching Page",
			wantContent:   "abcdef",
			wantTruncated: false,
		},
		{
			name:          "truncates to max chars",
			maxInput:      4,
			wantMax:       4,
			response:      `{"results":[{"url":"https://example.com/page","title":"Matching Page","text":"abcdef"}]}`,
			wantURL:       rawURL,
			wantTitle:     "Matching Page",
			wantContent:   "abcd",
			wantTruncated: true,
		},
		{
			name:          "no matching URL uses first result",
			maxInput:      100,
			wantMax:       100,
			response:      `{"results":[{"url":"https://other.example.com/","title":"First","text":"first text"}]}`,
			wantURL:       "https://other.example.com/",
			wantTitle:     "First",
			wantContent:   "first text",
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
		name   string
		status int
		body   string
	}{
		{name: "401 unauthorized rotates keys", status: http.StatusUnauthorized, body: "unauthorized"},
		{name: "500 server error rotates keys", status: http.StatusInternalServerError, body: "upstream down"},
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
			if got := p.AvailableKeys(); got != 1 {
				t.Fatalf("AvailableKeys() = %d, want 1 after first key rotation", got)
			}
		})
	}
}

func TestSearch402TriggersTeamCooldown(t *testing.T) {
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
		_, _ = io.WriteString(w, `{"results":[{"title":"T","url":"https://t.test","text":"ok"}]}`)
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
		httpErr.Body != "no credits" || !httpErr.Retryable || httpErr.RetryAfter != 60*time.Second {
		t.Fatalf("HTTPError = %+v, want retryable exa 402 with 60s cooldown", *httpErr)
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
	if want := []string{"Bearer exa-first"}; !reflect.DeepEqual(gotAuths, want) {
		t.Fatalf("Authorization sequence = %v, want %v (team cooldown must stop key rotation)", gotAuths, want)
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
	gotAuths = append([]string(nil), auths...)
	mu.Unlock()
	if len(gotAuths) != 1 {
		t.Fatalf("follow-up Authorization sequence = %v, want no additional upstream request", gotAuths)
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
		{name: "deep-reasoning", depth: "deep-reasoning", includeContent: true, wantType: "deep-reasoning"},
		{name: "reasoning alias", depth: "reasoning", wantType: "deep-reasoning"},
		{name: "fast", depth: "fast", wantType: "fast"},
		{name: "instant alias", depth: "instant", wantType: "fast"},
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
				!gotBody.Contents.Highlights || gotBody.Contents.Text != tc.includeContent ||
				gotBody.Category != "" {
				t.Fatalf("request body = %+v, want type %q", gotBody, tc.wantType)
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

package searxng_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jveko/trellis/internal/provider"
	"github.com/jveko/trellis/internal/provider/searxng"
)

var (
	_ provider.SearchProvider = (*searxng.Provider)(nil)
	_ provider.StatusProvider = (*searxng.Provider)(nil)
)

func TestStatusAndCapabilities(t *testing.T) {
	t.Parallel()
	if searxng.DefaultBaseURL != "" {
		t.Fatalf("DefaultBaseURL = %q, want empty", searxng.DefaultBaseURL)
	}
	p := searxng.New(searxng.Config{})
	if p.Name() != "searxng" {
		t.Fatalf("Name() = %q, want searxng", p.Name())
	}
	caps := p.Capabilities()
	if len(caps) != 1 || !caps.Has(provider.CapSearch) {
		t.Fatalf("Capabilities() = %v, want only search", caps)
	}
	if got := p.AvailableKeys(); got != 0 {
		t.Fatalf("AvailableKeys() = %d, want 0", got)
	}
	if got := p.CircuitState(); got != "closed" {
		t.Fatalf("CircuitState() = %q, want closed", got)
	}
}

type capturedRequest struct {
	method     string
	path       string
	accept     string
	username   string
	password   string
	hasAuth    bool
	query      url.Values
	rawQuery   string
	requestURI string
}

type requestLog struct {
	mu       sync.Mutex
	requests []capturedRequest
}

func (l *requestLog) record(r *http.Request) {
	l.mu.Lock()
	defer l.mu.Unlock()
	user, pass, hasAuth := r.BasicAuth()
	l.requests = append(l.requests, capturedRequest{
		method:     r.Method,
		path:       r.URL.Path,
		accept:     r.Header.Get("Accept"),
		username:   user,
		password:   pass,
		hasAuth:    hasAuth,
		query:      r.URL.Query(),
		rawQuery:   r.URL.RawQuery,
		requestURI: r.URL.RequestURI(),
	})
}

func (l *requestLog) all() []capturedRequest {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]capturedRequest, len(l.requests))
	copy(out, l.requests)
	return out
}

func TestSearchRequestParameters(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name          string
		cfg           searxng.Config
		query         provider.SearchQuery
		wantMethod    string
		wantPath      string
		wantQuery     string
		wantFormat    string
		wantCategory  string
		wantLanguage  string
		wantSafe      string
		wantTimeRange string
		wantPage      string
		wantAuth      bool
		wantUser      string
		wantPass      string
	}{
		{
			name:         "defaults",
			query:        provider.SearchQuery{Query: "go lang & more"},
			wantMethod:   http.MethodGet,
			wantPath:     "/search",
			wantQuery:    "go lang & more",
			wantFormat:   "json",
			wantCategory: "general",
			wantPage:     "1",
		},
		{
			name: "configured categories language safesearch time range",
			cfg: searxng.Config{
				Categories: []string{" general ", "science", ""},
				Language:   " en-US ",
				SafeSearch: 2,
			},
			query: provider.SearchQuery{
				Query:     "climate",
				TimeRange: "week",
			},
			wantMethod:    http.MethodGet,
			wantPath:      "/search",
			wantQuery:     "climate",
			wantFormat:    "json",
			wantCategory:  "general,science",
			wantLanguage:  "en-US",
			wantSafe:      "2",
			wantTimeRange: "week",
			wantPage:      "1",
		},
		{
			name: "news mode overrides categories",
			cfg: searxng.Config{
				Categories: []string{"science"},
			},
			query: provider.SearchQuery{
				Query: "election",
				Mode:  "news",
			},
			wantMethod:   http.MethodGet,
			wantPath:     "/search",
			wantQuery:    "election",
			wantFormat:   "json",
			wantCategory: "news",
			wantPage:     "1",
		},
		{
			name: "news source overrides categories",
			cfg: searxng.Config{
				Categories: []string{"science"},
			},
			query: provider.SearchQuery{
				Query:   "election",
				Sources: []string{"web", " News "},
			},
			wantMethod:   http.MethodGet,
			wantPath:     "/search",
			wantQuery:    "election",
			wantFormat:   "json",
			wantCategory: "news",
			wantPage:     "1",
		},
		{
			name: "safesearch one sent",
			cfg: searxng.Config{
				SafeSearch: 1,
			},
			query: provider.SearchQuery{
				Query:     "safe",
				TimeRange: " DAY ",
			},
			wantMethod:    http.MethodGet,
			wantPath:      "/search",
			wantQuery:     "safe",
			wantFormat:    "json",
			wantCategory:  "general",
			wantSafe:      "1",
			wantTimeRange: "day",
			wantPage:      "1",
		},
		{
			name: "invalid safesearch and time range omitted",
			cfg: searxng.Config{
				SafeSearch: 3,
			},
			query: provider.SearchQuery{
				Query:     "q",
				TimeRange: "decade",
			},
			wantMethod:   http.MethodGet,
			wantPath:     "/search",
			wantQuery:    "q",
			wantFormat:   "json",
			wantCategory: "general",
			wantPage:     "1",
		},
		{
			name: "basic auth from credentials",
			cfg: searxng.Config{
				Username: "alice",
				Password: "secret",
			},
			query:        provider.SearchQuery{Query: "auth"},
			wantMethod:   http.MethodGet,
			wantPath:     "/search",
			wantQuery:    "auth",
			wantFormat:   "json",
			wantCategory: "general",
			wantPage:     "1",
			wantAuth:     true,
			wantUser:     "alice",
			wantPass:     "secret",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			log := &requestLog{}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				log.record(r)
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"results":[]}`))
			}))
			defer srv.Close()

			cfg := tc.cfg
			cfg.BaseURL = srv.URL + "/"
			cfg.Client = srv.Client()
			p := searxng.New(cfg)
			if _, err := p.Search(context.Background(), tc.query); err != nil {
				t.Fatalf("Search() error = %v", err)
			}
			requests := log.all()
			if len(requests) != 1 {
				t.Fatalf("requests = %d, want 1", len(requests))
			}
			got := requests[0]
			if got.method != tc.wantMethod {
				t.Fatalf("method = %s, want %s", got.method, tc.wantMethod)
			}
			if got.path != tc.wantPath {
				t.Fatalf("path = %s, want %s", got.path, tc.wantPath)
			}
			if got.accept != "application/json" {
				t.Fatalf("Accept = %q, want application/json", got.accept)
			}
			if got.query.Get("q") != tc.wantQuery {
				t.Fatalf("q = %q, want %q", got.query.Get("q"), tc.wantQuery)
			}
			if got.query.Get("format") != tc.wantFormat {
				t.Fatalf("format = %q, want %q", got.query.Get("format"), tc.wantFormat)
			}
			if got.query.Get("categories") != tc.wantCategory {
				t.Fatalf("categories = %q, want %q", got.query.Get("categories"), tc.wantCategory)
			}
			if got.query.Get("language") != tc.wantLanguage {
				t.Fatalf("language = %q, want %q", got.query.Get("language"), tc.wantLanguage)
			}
			if got.query.Get("safesearch") != tc.wantSafe {
				t.Fatalf("safesearch = %q, want %q", got.query.Get("safesearch"), tc.wantSafe)
			}
			if got.query.Get("time_range") != tc.wantTimeRange {
				t.Fatalf("time_range = %q, want %q", got.query.Get("time_range"), tc.wantTimeRange)
			}
			if got.query.Get("pageno") != tc.wantPage {
				t.Fatalf("pageno = %q, want %q", got.query.Get("pageno"), tc.wantPage)
			}
			if got.hasAuth != tc.wantAuth {
				t.Fatalf("has BasicAuth = %v, want %v", got.hasAuth, tc.wantAuth)
			}
			if tc.wantAuth && (got.username != tc.wantUser || got.password != tc.wantPass) {
				t.Fatalf("basic auth = (%q, %q), want (%q, %q)", got.username, got.password, tc.wantUser, tc.wantPass)
			}
		})
	}
}

func TestSearchEncodesQuery(t *testing.T) {
	t.Parallel()
	log := &requestLog{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		log.record(r)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"results":[]}`))
	}))
	defer srv.Close()

	p := searxng.New(searxng.Config{BaseURL: srv.URL, Client: srv.Client()})
	const query = "a b&c=d/e?f"
	if _, err := p.Search(context.Background(), provider.SearchQuery{Query: query}); err != nil {
		t.Fatalf("Search() error = %v", err)
	}
	got := log.all()
	if len(got) != 1 {
		t.Fatalf("requests = %d, want 1", len(got))
	}
	if got[0].query.Get("q") != query {
		t.Fatalf("decoded q = %q, want %q", got[0].query.Get("q"), query)
	}
	if !strings.Contains(got[0].rawQuery, "q=a+b%26c%3Dd%2Fe%3Ff") {
		t.Fatalf("raw query = %q, want URL-encoded query", got[0].rawQuery)
	}
}

func TestSearchPaginationDedupeAndLimit(t *testing.T) {
	t.Parallel()
	log := &requestLog{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		log.record(r)
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Query().Get("pageno") {
		case "1":
			_, _ = w.Write([]byte(`{"results":[` +
				`{"template":"default.html","title":"A","url":"https://a.test","content":"a","score":1},` +
				`{"template":"default.html","title":"A dup","url":"https://a.test","content":"a2"},` +
				`{"template":"images.html","title":"Img","url":"https://img.test"},` +
				`{"template":"default.html","title":"B","url":"https://b.test","content":"b"}` +
				`]}`))
		case "2":
			_, _ = w.Write([]byte(`{"results":[` +
				`{"template":"default.html","title":"B dup","url":"https://b.test"},` +
				`{"template":"default.html","title":"C","url":"https://c.test","content":"c"},` +
				`{"template":"default.html","title":"D","url":"https://d.test","content":"d"}` +
				`]}`))
		default:
			t.Errorf("unexpected pageno = %q", r.URL.Query().Get("pageno"))
			_, _ = w.Write([]byte(`{"results":[]}`))
		}
	}))
	defer srv.Close()

	p := searxng.New(searxng.Config{
		BaseURL:  srv.URL,
		MaxPages: 5,
		Client:   srv.Client(),
	})
	out, err := p.Search(context.Background(), provider.SearchQuery{Query: "page", MaxResults: 3})
	if err != nil {
		t.Fatalf("Search() error = %v", err)
	}
	want := []provider.SearchResult{
		{Title: "A", URL: "https://a.test", Snippet: "a", Score: 1, Provider: "searxng", Source: "web"},
		{Title: "B", URL: "https://b.test", Snippet: "b", Provider: "searxng", Source: "web"},
		{Title: "C", URL: "https://c.test", Snippet: "c", Provider: "searxng", Source: "web"},
	}
	if !reflect.DeepEqual(out.Results, want) {
		t.Fatalf("Results = %+v, want %+v", out.Results, want)
	}
	wantCitations := []provider.Citation{
		{Title: "A", URL: "https://a.test"},
		{Title: "B", URL: "https://b.test"},
		{Title: "C", URL: "https://c.test"},
	}
	if !reflect.DeepEqual(out.Citations, wantCitations) {
		t.Fatalf("Citations = %+v, want %+v", out.Citations, wantCitations)
	}
	requests := log.all()
	if len(requests) != 2 {
		t.Fatalf("requests = %d, want 2", len(requests))
	}
	if requests[0].query.Get("pageno") != "1" || requests[1].query.Get("pageno") != "2" {
		t.Fatalf("pages = %q, %q, want 1, 2", requests[0].query.Get("pageno"), requests[1].query.Get("pageno"))
	}
}

func TestSearchDefaultMaxPagesAndEmptyPageStop(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name        string
		maxResults  int
		pages       map[string]string
		wantPages   []string
		wantResults int
	}{
		{
			name:       "default max pages is two",
			maxResults: 10,
			pages: map[string]string{
				"1": `{"results":[{"title":"A","url":"https://a.test"}]}`,
				"2": `{"results":[{"title":"B","url":"https://b.test"}]}`,
				"3": `{"results":[{"title":"C","url":"https://c.test"}]}`,
			},
			wantPages:   []string{"1", "2"},
			wantResults: 2,
		},
		{
			name:       "empty first page stops pagination",
			maxResults: 10,
			pages: map[string]string{
				"1": `{"results":[]}`,
				"2": `{"results":[{"title":"B","url":"https://b.test"}]}`,
			},
			wantPages:   []string{"1"},
			wantResults: 0,
		},
		{
			name:       "max results clamps to twenty",
			maxResults: 25,
			pages: map[string]string{
				"1": `{"results":[` +
					`{"title":"1","url":"https://1.test"},{"title":"2","url":"https://2.test"},` +
					`{"title":"3","url":"https://3.test"},{"title":"4","url":"https://4.test"},` +
					`{"title":"5","url":"https://5.test"},{"title":"6","url":"https://6.test"},` +
					`{"title":"7","url":"https://7.test"},{"title":"8","url":"https://8.test"},` +
					`{"title":"9","url":"https://9.test"},{"title":"10","url":"https://10.test"},` +
					`{"title":"11","url":"https://11.test"},{"title":"12","url":"https://12.test"},` +
					`{"title":"13","url":"https://13.test"},{"title":"14","url":"https://14.test"},` +
					`{"title":"15","url":"https://15.test"},{"title":"16","url":"https://16.test"},` +
					`{"title":"17","url":"https://17.test"},{"title":"18","url":"https://18.test"},` +
					`{"title":"19","url":"https://19.test"},{"title":"20","url":"https://20.test"},` +
					`{"title":"21","url":"https://21.test"},{"title":"22","url":"https://22.test"}` +
					`]}`,
			},
			wantPages:   []string{"1"},
			wantResults: 20,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			log := &requestLog{}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				log.record(r)
				w.Header().Set("Content-Type", "application/json")
				body, ok := tc.pages[r.URL.Query().Get("pageno")]
				if !ok {
					t.Errorf("unexpected pageno = %q", r.URL.Query().Get("pageno"))
					body = `{"results":[]}`
				}
				_, _ = w.Write([]byte(body))
			}))
			defer srv.Close()

			p := searxng.New(searxng.Config{BaseURL: srv.URL, Client: srv.Client()})
			out, err := p.Search(context.Background(), provider.SearchQuery{Query: "q", MaxResults: tc.maxResults})
			if err != nil {
				t.Fatalf("Search() error = %v", err)
			}
			if len(out.Results) != tc.wantResults {
				t.Fatalf("len(Results) = %d, want %d", len(out.Results), tc.wantResults)
			}
			requests := log.all()
			gotPages := make([]string, 0, len(requests))
			for _, req := range requests {
				gotPages = append(gotPages, req.query.Get("pageno"))
			}
			if !reflect.DeepEqual(gotPages, tc.wantPages) {
				t.Fatalf("pages = %v, want %v", gotPages, tc.wantPages)
			}
		})
	}
}

func TestSearchResponseMappingAndAnswer(t *testing.T) {
	t.Parallel()
	body := `{` +
		`"results":[` +
		`{"template":"default.html","title":"A","url":"https://a.test","content":"snippet a","score":1.5,"publishedDate":"2026-01-01","pubdate":"2025-12-01"},` +
		`{"template":"","title":"B","url":"https://b.test","content":"snippet b","score":2.25,"pubdate":"2026-02-02"},` +
		`{"template":"news.html","title":"C","url":"https://c.test","content":"snippet c"},` +
		`{"template":"paper.html","title":"Paper","url":"https://paper.test"},` +
		`{"template":"images.html","title":"Image","url":"https://img.test"},` +
		`{"template":"videos.html","title":"Video","url":"https://video.test"},` +
		`{"template":"answer.html","title":"Answer","url":"https://answer.test"},` +
		`{"template":"default.html","title":"","url":"https://notitle.test"},` +
		`{"template":"default.html","title":"No URL","url":"  "}` +
		`],` +
		`"answers":[{"answer":""},{"answer":"first answer"},{"answer":"second answer"}]` +
		`}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()

	p := searxng.New(searxng.Config{BaseURL: srv.URL, Client: srv.Client()})
	out, err := p.Search(context.Background(), provider.SearchQuery{
		Query:         "mapping",
		MaxResults:    10,
		IncludeAnswer: true,
	})
	if err != nil {
		t.Fatalf("Search() error = %v", err)
	}
	wantResults := []provider.SearchResult{
		{Title: "A", URL: "https://a.test", Snippet: "snippet a", Published: "2026-01-01", Score: 1.5, Provider: "searxng", Source: "web"},
		{Title: "B", URL: "https://b.test", Snippet: "snippet b", Published: "2026-02-02", Score: 2.25, Provider: "searxng", Source: "web"},
		{Title: "C", URL: "https://c.test", Snippet: "snippet c", Provider: "searxng", Source: "web"},
		{Title: "Paper", URL: "https://paper.test", Provider: "searxng", Source: "web"},
	}
	if !reflect.DeepEqual(out.Results, wantResults) {
		t.Fatalf("Results = %+v, want %+v", out.Results, wantResults)
	}
	if out.Answer != "first answer" {
		t.Fatalf("Answer = %q, want first answer", out.Answer)
	}
	wantCitations := []provider.Citation{
		{Title: "A", URL: "https://a.test"},
		{Title: "B", URL: "https://b.test"},
		{Title: "C", URL: "https://c.test"},
		{Title: "Paper", URL: "https://paper.test"},
	}
	if !reflect.DeepEqual(out.Citations, wantCitations) {
		t.Fatalf("Citations = %+v, want %+v", out.Citations, wantCitations)
	}

	out, err = p.Search(context.Background(), provider.SearchQuery{Query: "no answer", IncludeAnswer: false})
	if err != nil {
		t.Fatalf("Search() without answer error = %v", err)
	}
	if out.Answer != "" {
		t.Fatalf("Answer = %q, want empty when IncludeAnswer false", out.Answer)
	}
}

func TestSearchEmptyBaseURL(t *testing.T) {
	t.Parallel()
	p := searxng.New(searxng.Config{})
	_, err := p.Search(context.Background(), provider.SearchQuery{Query: "q"})
	if err == nil {
		t.Fatal("Search() error = nil, want base URL configuration error")
	}
	var httpErr *provider.HTTPError
	if errors.As(err, &httpErr) {
		t.Fatalf("Search() error = HTTPError %+v, want configuration error", httpErr)
	}
}

func TestSearchHTTPErrors(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name           string
		status         int
		contentType    string
		header         http.Header
		body           string
		wantStatus     int
		wantRetryable  bool
		wantRetryAfter time.Duration
		wantBody       string
	}{
		{
			name:          "400 json error",
			status:        http.StatusBadRequest,
			contentType:   "application/json",
			body:          `{"error":"missing query parameter"}`,
			wantStatus:    http.StatusBadRequest,
			wantRetryable: false,
			wantBody:      "missing query parameter",
		},
		{
			name:          "403 json disabled html",
			status:        http.StatusForbidden,
			contentType:   "text/html",
			body:          `<!DOCTYPE html><html><body><h1>403 Forbidden</h1><p>JSON format is not enabled. Check settings.yml.</p></body></html>`,
			wantStatus:    http.StatusForbidden,
			wantRetryable: false,
			wantBody:      "JSON format is not enabled",
		},
		{
			name:           "429 retry after seconds",
			status:         http.StatusTooManyRequests,
			contentType:    "text/plain",
			header:         http.Header{"Retry-After": []string{"7"}},
			body:           "slow down",
			wantStatus:     http.StatusTooManyRequests,
			wantRetryable:  true,
			wantRetryAfter: 7 * time.Second,
			wantBody:       "slow down",
		},
		{
			name:          "429 without retry after",
			status:        http.StatusTooManyRequests,
			contentType:   "text/html",
			body:          "<html><body>Too many requests</body></html>",
			wantStatus:    http.StatusTooManyRequests,
			wantRetryable: true,
			wantBody:      "Too many requests",
		},
		{
			name:          "500 retryable",
			status:        http.StatusInternalServerError,
			contentType:   "text/plain",
			body:          "internal error",
			wantStatus:    http.StatusInternalServerError,
			wantRetryable: true,
			wantBody:      "internal error",
		},
		{
			name:          "503 retryable",
			status:        http.StatusServiceUnavailable,
			contentType:   "text/plain",
			body:          "unavailable",
			wantStatus:    http.StatusServiceUnavailable,
			wantRetryable: true,
			wantBody:      "unavailable",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				for key, values := range tc.header {
					for _, value := range values {
						w.Header().Add(key, value)
					}
				}
				w.Header().Set("Content-Type", tc.contentType)
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()

			p := searxng.New(searxng.Config{BaseURL: srv.URL, Client: srv.Client()})
			_, err := p.Search(context.Background(), provider.SearchQuery{Query: "q"})
			if err == nil {
				t.Fatal("Search() error = nil, want HTTPError")
			}
			var httpErr *provider.HTTPError
			if !errors.As(err, &httpErr) {
				t.Fatalf("Search() error = %T %v, want *provider.HTTPError", err, err)
			}
			if httpErr.Provider != "searxng" {
				t.Fatalf("Provider = %q, want searxng", httpErr.Provider)
			}
			if httpErr.Status != tc.wantStatus {
				t.Fatalf("Status = %d, want %d", httpErr.Status, tc.wantStatus)
			}
			if httpErr.Retryable != tc.wantRetryable {
				t.Fatalf("Retryable = %v, want %v", httpErr.Retryable, tc.wantRetryable)
			}
			if httpErr.RetryAfter != tc.wantRetryAfter {
				t.Fatalf("RetryAfter = %v, want %v", httpErr.RetryAfter, tc.wantRetryAfter)
			}
			if !strings.Contains(httpErr.Body, tc.wantBody) {
				t.Fatalf("Body = %q, want substring %q", httpErr.Body, tc.wantBody)
			}
		})
	}
}

func TestSearchBreakerOpensAfterRepeatedFailures(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte("upstream failed"))
	}))
	defer srv.Close()

	p := searxng.New(searxng.Config{BaseURL: srv.URL, Client: srv.Client()})
	for i := range 5 {
		_, err := p.Search(context.Background(), provider.SearchQuery{Query: "q"})
		var httpErr *provider.HTTPError
		if !errors.As(err, &httpErr) || httpErr.Status != http.StatusInternalServerError {
			t.Fatalf("call %d: error = %v, want HTTP 500", i, err)
		}
	}
	if got := p.CircuitState(); got != "open" {
		t.Fatalf("CircuitState() = %q, want open", got)
	}
	before := calls.Load()
	_, err := p.Search(context.Background(), provider.SearchQuery{Query: "q"})
	var httpErr *provider.HTTPError
	if !errors.As(err, &httpErr) {
		t.Fatalf("open circuit error = %T %v, want *provider.HTTPError", err, err)
	}
	if httpErr.Status != http.StatusServiceUnavailable || !httpErr.Retryable {
		t.Fatalf("open circuit HTTPError = %+v, want retryable 503", httpErr)
	}
	if !strings.Contains(httpErr.Body, "circuit open") {
		t.Fatalf("open circuit Body = %q, want circuit open", httpErr.Body)
	}
	if calls.Load() != before {
		t.Fatalf("server calls = %d, want %d while circuit open", calls.Load(), before)
	}
}

package app

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/jveko/trellis/internal/admin"
	"github.com/jveko/trellis/internal/config"
	"github.com/jveko/trellis/internal/extract"
	"github.com/jveko/trellis/internal/provider"
	"github.com/jveko/trellis/internal/research"
	"github.com/jveko/trellis/internal/search"
	"github.com/jveko/trellis/internal/store"
)

const (
	localPageTitle         = "Local Test & Page"
	fallbackScrapeTitle    = "Firecrawl Rendered Title"
	fallbackScrapeMarkdown = "# Firecrawl Rendered Title\n\nThis is fallback scraped content from Firecrawl that is long enough to pass the extraction quality gate and contain useful text for tests."
)

const (
	shortPageHTML = `<!doctype html><html><head><title>Short Page</title></head><body><article><p>Too short.</p></article></body></html>`
	antiBotHTML   = `<!doctype html><html><head><title>Blocked</title></head><body><article><p>Checking your browser before accessing the site. This page contains a challenge and some additional text that would otherwise be long enough to pass the minimum length check for extraction quality.</p></article></body></html>`
)

type upstreamCapture struct {
	Method string
	Path   string
	Query  url.Values
	Header http.Header
	Body   []byte
}

type mockUpstream struct {
	*httptest.Server
	mu         sync.Mutex
	calls      []upstreamCapture
	failStatus int
}

func newMockUpstream(t *testing.T, handler func(http.ResponseWriter, *http.Request, []byte)) *mockUpstream {
	t.Helper()
	m := &mockUpstream{}
	m.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		m.mu.Lock()
		m.calls = append(m.calls, upstreamCapture{
			Method: r.Method,
			Path:   r.URL.Path,
			Query:  r.URL.Query(),
			Header: r.Header.Clone(),
			Body:   body,
		})
		fail := m.failStatus
		m.mu.Unlock()
		if fail != 0 {
			http.Error(w, "upstream failure", fail)
			return
		}
		handler(w, r, body)
	}))
	t.Cleanup(m.Close)
	return m
}

func (m *mockUpstream) setFailStatus(status int) {
	m.mu.Lock()
	m.failStatus = status
	m.mu.Unlock()
}

func (m *mockUpstream) recordedCalls() []upstreamCapture {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]upstreamCapture, len(m.calls))
	copy(out, m.calls)
	return out
}

func (m *mockUpstream) callCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.calls)
}

func callsForPath(calls []upstreamCapture, path string) []upstreamCapture {
	var out []upstreamCapture
	for _, c := range calls {
		if c.Path == path {
			out = append(out, c)
		}
	}
	return out
}

func writeMockJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func tavilyHandler(sharedURL string) func(http.ResponseWriter, *http.Request, []byte) {
	return func(w http.ResponseWriter, r *http.Request, body []byte) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if auth := r.Header.Get("Authorization"); !strings.HasPrefix(auth, "Bearer ") ||
			strings.TrimSpace(strings.TrimPrefix(auth, "Bearer ")) == "" {
			http.Error(w, "missing bearer token", http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/search":
			var req struct {
				APIKey               string `json:"api_key"`
				Query                string `json:"query"`
				MaxResults           int    `json:"max_results"`
				Topic                string `json:"topic"`
				Country              string `json:"country"`
				IncludePublishedDate bool   `json:"include_published_date"`
			}
			if err := json.Unmarshal(body, &req); err != nil || req.APIKey != "" || req.Query == "" ||
				!req.IncludePublishedDate {
				http.Error(w, "bad tavily search request", http.StatusBadRequest)
				return
			}
			if req.Topic == "general" {
				if req.Country != "" && req.Country != strings.ToLower(req.Country) {
					http.Error(w, "bad tavily country", http.StatusBadRequest)
					return
				}
			} else if req.Country != "" {
				http.Error(w, "bad tavily country for non-general topic", http.StatusBadRequest)
				return
			}
			writeMockJSON(w, map[string]any{
				"results": []map[string]any{
					{
						"title":          "Shared Article",
						"url":            sharedURL,
						"content":        "shared transport snippet from tavily",
						"score":          0.9,
						"published_date": "2025-01-02",
					},
					{
						"title":   "Tavily Only",
						"url":     "https://tavily.example/only",
						"content": "tavily only content",
						"score":   0.5,
					},
				},
				"answer": "Tavily answer",
			})
		case "/extract":
			var req struct {
				APIKey string   `json:"api_key"`
				URLs   []string `json:"urls"`
				Format string   `json:"format"`
			}
			if err := json.Unmarshal(body, &req); err != nil || req.APIKey != "" || len(req.URLs) == 0 ||
				req.Format != "markdown" {
				http.Error(w, "bad tavily extract request", http.StatusBadRequest)
				return
			}
			writeMockJSON(w, map[string]any{
				"results": []map[string]any{{
					"url":         req.URLs[0],
					"raw_content": "Tavily extracted content that is long enough to pass the extraction quality gate and prove provider ordering.",
				}},
			})
		case "/map":
			writeMockJSON(w, map[string]any{
				"results": []map[string]any{
					{"url": "https://tavily.example/one", "title": "Tavily Mapped One", "description": "mapped by tavily"},
					{"url": "https://tavily.example/two", "title": "Tavily Mapped Two"},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}
}

func firecrawlHandler(sharedURL, scrapeTitle, scrapeMarkdown string) func(http.ResponseWriter, *http.Request, []byte) {
	return func(w http.ResponseWriter, r *http.Request, body []byte) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
			http.Error(w, "missing bearer token", http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/v2/search":
			var req struct {
				Query          string   `json:"query"`
				Sources        []string `json:"sources"`
				Categories     []string `json:"categories"`
				IncludeDomains []string `json:"includeDomains"`
				ExcludeDomains []string `json:"excludeDomains"`
			}
			if err := json.Unmarshal(body, &req); err != nil || req.Query == "" {
				http.Error(w, "bad firecrawl search request", http.StatusBadRequest)
				return
			}
			for _, category := range req.Categories {
				switch category {
				case "developer", "pdf":
				default:
					http.Error(w, "unsupported firecrawl category", http.StatusBadRequest)
					return
				}
			}
			writeMockJSON(w, map[string]any{
				"data": map[string]any{
					"web": []map[string]any{
						{
							"title":       "Shared Article",
							"url":         sharedURL,
							"description": "shared snippet from firecrawl which is longer",
							"markdown":    "firecrawl shared markdown",
						},
						{
							"title":       "Firecrawl Only",
							"url":         "https://firecrawl.example/only",
							"description": "firecrawl only description",
							"markdown":    "firecrawl only markdown",
						},
					},
					"news": []any{},
				},
			})
		case "/v2/scrape":
			var req struct {
				URL             string `json:"url"`
				OnlyMainContent bool   `json:"onlyMainContent"`
			}
			if err := json.Unmarshal(body, &req); err != nil || req.URL == "" {
				http.Error(w, "bad firecrawl scrape request", http.StatusBadRequest)
				return
			}
			writeMockJSON(w, map[string]any{
				"data": map[string]any{
					"markdown": scrapeMarkdown,
					"metadata": map[string]any{
						"title":       scrapeTitle,
						"description": "Firecrawl description",
						"language":    "en",
						"sourceURL":   req.URL,
					},
				},
			})
		case "/v2/map":
			var req struct {
				URL    string `json:"url"`
				Search string `json:"search"`
				Limit  int    `json:"limit"`
			}
			if err := json.Unmarshal(body, &req); err != nil || req.URL == "" {
				http.Error(w, "bad firecrawl map request", http.StatusBadRequest)
				return
			}
			writeMockJSON(w, map[string]any{
				"success": true,
				"links": []map[string]any{
					{"url": "https://example.com/one", "title": "Mapped One", "description": "first mapped"},
					{"url": "https://example.com/two", "title": "Mapped Two", "description": "second mapped"},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}
}

func exaHandler(sharedURL string) func(http.ResponseWriter, *http.Request, []byte) {
	return func(w http.ResponseWriter, r *http.Request, body []byte) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
			http.Error(w, "missing bearer token", http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/search":
			var req struct {
				Query              string   `json:"query"`
				Category           string   `json:"category"`
				IncludeDomains     []string `json:"includeDomains"`
				ExcludeDomains     []string `json:"excludeDomains"`
				StartPublishedDate string   `json:"startPublishedDate"`
				EndPublishedDate   string   `json:"endPublishedDate"`
				UserLocation       string   `json:"userLocation"`
			}
			if err := json.Unmarshal(body, &req); err != nil || req.Query == "" {
				http.Error(w, "bad exa search request", http.StatusBadRequest)
				return
			}
			if req.Category != "" && req.Category != "news" {
				http.Error(w, "unsupported exa category", http.StatusBadRequest)
				return
			}
			for _, date := range []string{req.StartPublishedDate, req.EndPublishedDate} {
				if date == "" {
					continue
				}
				if _, err := time.Parse(time.RFC3339, date); err != nil {
					http.Error(w, "bad exa date", http.StatusBadRequest)
					return
				}
			}
			if req.UserLocation != "" && req.UserLocation != strings.ToUpper(req.UserLocation) {
				http.Error(w, "bad exa user location", http.StatusBadRequest)
				return
			}
			writeMockJSON(w, map[string]any{
				"results": []map[string]any{
					{
						"title":         "Shared Article",
						"url":           sharedURL,
						"text":          "exa shared text",
						"highlights":    []string{"shared exa highlight"},
						"score":         0.8,
						"publishedDate": "2025-01-03",
					},
					{
						"title":      "Exa Only",
						"url":        "https://exa.example/only",
						"text":       "exa only text",
						"highlights": []string{"exa only highlight"},
						"score":      0.4,
					},
				},
			})
		case "/answer":
			writeMockJSON(w, map[string]any{"answer": "Exa answer"})
		case "/contents":
			writeMockJSON(w, map[string]any{
				"results": []map[string]any{{
					"url":   "https://exa.example/only",
					"title": "Exa Page",
					"text":  "exa extracted content that is long enough for extraction quality checks and assertions",
				}},
			})
		default:
			http.NotFound(w, r)
		}
	}
}

func parallelHandler() func(http.ResponseWriter, *http.Request, []byte) {
	return func(w http.ResponseWriter, r *http.Request, body []byte) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if r.Header.Get("x-api-key") == "" {
			http.Error(w, "missing api key", http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/v1/search":
			var req struct {
				SearchQueries []string `json:"search_queries"`
			}
			if err := json.Unmarshal(body, &req); err != nil || len(req.SearchQueries) == 0 ||
				req.SearchQueries[0] == "" {
				http.Error(w, "bad parallel search request", http.StatusBadRequest)
				return
			}
			writeMockJSON(w, map[string]any{
				"results": []map[string]any{{
					"url":      "https://parallel.example/only",
					"title":    "Parallel Only",
					"excerpts": []string{"parallel snippet"},
				}},
			})
		case "/v1/extract":
			var req struct {
				URLs []string `json:"urls"`
			}
			if err := json.Unmarshal(body, &req); err != nil || len(req.URLs) == 0 || req.URLs[0] == "" {
				http.Error(w, "bad parallel extract request", http.StatusBadRequest)
				return
			}
			writeMockJSON(w, map[string]any{
				"results": []map[string]any{{
					"url":          req.URLs[0],
					"title":        "Parallel Extracted",
					"full_content": "Parallel extracted content that is long enough to pass the extraction quality gate and prove fallback ordering.",
				}},
			})
		default:
			http.NotFound(w, r)
		}
	}
}

func youHandler() func(http.ResponseWriter, *http.Request, []byte) {
	return func(w http.ResponseWriter, r *http.Request, body []byte) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if r.Header.Get("X-API-Key") == "" {
			http.Error(w, "missing api key", http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/v1/search":
			var req struct {
				Query string `json:"query"`
			}
			if err := json.Unmarshal(body, &req); err != nil || req.Query == "" {
				http.Error(w, "bad you search request", http.StatusBadRequest)
				return
			}
			writeMockJSON(w, map[string]any{
				"results": map[string]any{
					"web": []map[string]any{{
						"url":         "https://you.example/only",
						"title":       "You Only",
						"description": "you only description",
					}},
				},
			})
		case "/v1/extract":
			var req struct {
				URL string `json:"url"`
			}
			if err := json.Unmarshal(body, &req); err != nil || req.URL == "" {
				http.Error(w, "bad you extract request", http.StatusBadRequest)
				return
			}
			writeMockJSON(w, map[string]any{
				"url":   req.URL,
				"title": "You Extracted",
				"contents": map[string]any{
					"full_page": map[string]any{
						"markdown": "You extracted content that is long enough to pass the extraction quality gate and prove fallback ordering.",
					},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}
}

func newHTMLPageServer(t *testing.T, pageHTML string) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		hits.Add(1)
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(w, pageHTML)
	}))
	t.Cleanup(srv.Close)
	return srv, &hits
}

func newLocalPageServer(t *testing.T) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	return newHTMLPageServer(t, `<!doctype html><html><head><title>`+localPageTitle+`</title></head><body><article>`+
		`<h1>Extraction Heading</h1><p>This is local page content served over HTTP for the native extractor.</p>`+
		`</article></body></html>`)
}

func loadTestConfig(t *testing.T, env map[string]string) config.Config {
	t.Helper()
	dbPath := env["TRELLIS_DB_PATH"]
	if dbPath == "" {
		dbPath = filepath.Join(t.TempDir(), "trellis.db")
	}
	cfg, err := config.Load(func(key string) string {
		if key == "TRELLIS_DB_PATH" {
			return dbPath
		}
		return env[key]
	})
	if err != nil {
		t.Fatalf("config.Load(%v): %v", env, err)
	}
	if cfg.DBPath != dbPath {
		t.Fatalf("cfg.DBPath = %q, want %q", cfg.DBPath, dbPath)
	}
	return cfg
}

func testLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// openApp builds an App against a test-only database and guarantees Close via
// the returned idempotent function and t.Cleanup.
func openApp(t *testing.T, cfg config.Config, version string) (*App, func()) {
	t.Helper()
	if cfg.DBPath == "" || cfg.DBPath == "trellis.db" {
		cfg.DBPath = filepath.Join(t.TempDir(), "trellis.db")
	}
	application, err := New(cfg, version, testLogger())
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	var once sync.Once
	closeApp := func() {
		once.Do(func() {
			if err := application.Close(); err != nil {
				t.Errorf("App.Close: %v", err)
			}
		})
	}
	t.Cleanup(closeApp)
	return application, closeApp
}

func newTestApp(t *testing.T, cfg config.Config, version string) *App {
	t.Helper()
	application, _ := openApp(t, cfg, version)
	return application
}

func withStore(t *testing.T, path string, fn func(*store.Store)) {
	t.Helper()
	st, err := store.Open(path)
	if err != nil {
		t.Fatalf("store.Open(%q): %v", path, err)
	}
	defer func() {
		if err := st.Close(); err != nil {
			t.Errorf("store.Close: %v", err)
		}
	}()
	fn(st)
}

func listKeys(t *testing.T, path, providerName string) []store.KeyRecord {
	t.Helper()
	var records []store.KeyRecord
	withStore(t, path, func(st *store.Store) {
		var err error
		records, err = st.ListKeys(providerName)
		if err != nil {
			t.Fatalf("ListKeys(%q): %v", providerName, err)
		}
	})
	return records
}

func keyValues(records []store.KeyRecord) []string {
	values := make([]string, len(records))
	for i, record := range records {
		values[i] = record.Key
	}
	return values
}

func findHealthStatus(t *testing.T, statuses []provider.HealthStatus, name string) provider.HealthStatus {
	t.Helper()
	for _, status := range statuses {
		if status.Name == name {
			return status
		}
	}
	t.Fatalf("provider %q missing from health statuses: %+v", name, statuses)
	return provider.HealthStatus{}
}

func allProvidersEnv(tavilyURL, firecrawlURL, exaURL string, allowPrivate bool) map[string]string {
	env := map[string]string{
		"TRELLIS_TAVILY_API_KEY":     "tav-key-1",
		"TRELLIS_TAVILY_API_KEYS":    "tav-key-2,tav-key-3",
		"TRELLIS_TAVILY_BASE_URL":    tavilyURL,
		"TRELLIS_FIRECRAWL_API_KEY":  "fc-key-1",
		"TRELLIS_FIRECRAWL_API_KEYS": "fc-key-2,fc-key-1",
		"TRELLIS_FIRECRAWL_BASE_URL": firecrawlURL,
		"TRELLIS_EXA_API_KEYS":       "exa-key-1,exa-key-2",
		"TRELLIS_EXA_BASE_URL":       exaURL,
	}
	if allowPrivate {
		env["TRELLIS_ALLOW_PRIVATE_IPS"] = "true"
	}
	return env
}

func doJSONRequest(t *testing.T, handler http.Handler, method, target string, body any) *httptest.ResponseRecorder {
	t.Helper()
	return doJSONRequestWithHeaders(t, handler, method, target, body, nil)
}

func doJSONRequestWithHeaders(t *testing.T, handler http.Handler, method, target string, body any, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal request body: %v", err)
		}
		reader = bytes.NewReader(raw)
	}
	req := httptest.NewRequest(method, target, reader)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for key, value := range headers {
		req.Header.Set(key, value)
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

func decodeJSON(t *testing.T, data []byte, dst any) {
	t.Helper()
	if err := json.Unmarshal(data, dst); err != nil {
		t.Fatalf("decode JSON %q: %v", data, err)
	}
}

type apiError struct {
	Error             string                 `json:"error"`
	Code              string                 `json:"code"`
	Message           string                 `json:"message"`
	Status            int                    `json:"status"`
	Retryable         bool                   `json:"retryable"`
	RetryAfterSeconds int                    `json:"retry_after_seconds"`
	Hint              string                 `json:"hint"`
	Param             string                 `json:"param"`
	ProviderErrors    []search.ProviderError `json:"provider_errors"`
}

type healthEnvelope struct {
	Healthy   bool                    `json:"healthy"`
	Providers []provider.HealthStatus `json:"providers"`
}

func assertProviderKeysAbsent(t *testing.T, body []byte) {
	t.Helper()
	for _, key := range []string{
		"tav-key-1", "tav-key-2", "tav-key-3",
		"fc-key-1", "fc-key-2",
		"exa-key-1", "exa-key-2",
		"par-key-1", "you-key-1",
	} {
		if strings.Contains(string(body), key) {
			t.Errorf("response body leaked API key %q: %s", key, body)
		}
	}
}

func findSharedResult(t *testing.T, results []provider.SearchResult) provider.SearchResult {
	t.Helper()
	var found []provider.SearchResult
	for _, res := range results {
		if strings.Contains(res.URL, "shared.example/article") {
			found = append(found, res)
		}
	}
	if len(found) != 1 {
		t.Fatalf("shared result count = %d, want 1; results: %+v", len(found), results)
	}
	return found[0]
}

func findResultByURL(t *testing.T, results []provider.SearchResult, targetURL string) provider.SearchResult {
	t.Helper()
	var found []provider.SearchResult
	for _, res := range results {
		if res.URL == targetURL {
			found = append(found, res)
		}
	}
	if len(found) != 1 {
		t.Fatalf("result count for %q = %d, want 1; results: %+v", targetURL, len(found), results)
	}
	return found[0]
}

func resultTitles(results []provider.SearchResult) map[string]bool {
	titles := make(map[string]bool, len(results))
	for _, res := range results {
		titles[res.Title] = true
	}
	return titles
}

type providerHealthSpec struct {
	name    string
	search  bool
	extract bool
	mapCap  bool
}

// allProviderHealthSpecs lists every provider health entry in the order the
// app reports them.
var allProviderHealthSpecs = []providerHealthSpec{
	{name: "epochal", search: true, extract: true},
	{name: "exa", search: true, extract: true},
	{name: "firecrawl", search: true, extract: true, mapCap: true},
	{name: "parallel", search: true, extract: true},
	{name: "tavily", search: true, extract: true, mapCap: true},
	{name: "you", search: true, extract: true},
	{name: "arxiv", search: true},
	{name: "jina", extract: true},
	{name: "native", extract: true},
}

func expectedNoProviderHealth() []provider.HealthStatus {
	statuses := make([]provider.HealthStatus, 0, len(allProviderHealthSpecs))
	for _, spec := range allProviderHealthSpecs {
		if spec.name == "native" {
			statuses = append(statuses, provider.HealthStatus{
				Name: "native", Configured: true, Status: provider.HealthOK,
				HealthScore: 1, CircuitState: "closed", Extract: true,
			})
			continue
		}
		statuses = append(statuses, provider.HealthStatus{
			Name: spec.name, Status: provider.HealthNotConfigured,
			Search: spec.search, Extract: spec.extract, Map: spec.mapCap,
		})
	}
	return statuses
}

func expectedAllProviderHealth() []provider.HealthStatus {
	configured := map[string]int{
		"tavily":    3,
		"firecrawl": 2,
		"exa":       2,
	}
	statuses := make([]provider.HealthStatus, 0, len(allProviderHealthSpecs))
	for _, spec := range allProviderHealthSpecs {
		if spec.name == "native" {
			statuses = append(statuses, provider.HealthStatus{
				Name: "native", Configured: true, Status: provider.HealthOK,
				HealthScore: 1, CircuitState: "closed", Extract: true,
			})
			continue
		}
		keys, ok := configured[spec.name]
		if !ok {
			statuses = append(statuses, provider.HealthStatus{
				Name: spec.name, Status: provider.HealthNotConfigured,
				Search: spec.search, Extract: spec.extract,
			})
			continue
		}
		statuses = append(statuses, provider.HealthStatus{
			Name: spec.name, Configured: true, AvailableKeys: keys, Status: provider.HealthOK,
			HealthScore: 1, CircuitState: "closed", Search: spec.search, Extract: spec.extract, Map: spec.mapCap,
		})
	}
	return statuses
}

func newAllProviderMocks(t *testing.T, sharedURL string) (tavily, firecrawl, exa *mockUpstream) {
	t.Helper()
	tavily = newMockUpstream(t, tavilyHandler(sharedURL))
	firecrawl = newMockUpstream(t, firecrawlHandler(sharedURL, fallbackScrapeTitle, fallbackScrapeMarkdown))
	exa = newMockUpstream(t, exaHandler(sharedURL))
	return tavily, firecrawl, exa
}

func TestAppNoProviders(t *testing.T) {
	t.Parallel()
	pageSrv, pageHits := newLocalPageServer(t)
	cfg := loadTestConfig(t, map[string]string{"TRELLIS_ALLOW_PRIVATE_IPS": "true"})
	application := newTestApp(t, cfg, "test")
	handler := application.Handler()

	t.Run("health_all_not_configured_except_native_ok", func(t *testing.T) {
		rec := doJSONRequest(t, handler, http.MethodGet, "/v1/health", nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body: %s", rec.Code, rec.Body.Bytes())
		}
		var got healthEnvelope
		decodeJSON(t, rec.Body.Bytes(), &got)
		wantProviders := expectedNoProviderHealth()
		if !got.Healthy {
			t.Error("healthy = false, want true when only not_configured and native ok")
		}
		if !reflect.DeepEqual(got.Providers, wantProviders) {
			t.Errorf("providers = %+v, want %+v", got.Providers, wantProviders)
		}
		assertProviderKeysAbsent(t, rec.Body.Bytes())

		rec = doJSONRequest(t, handler, http.MethodGet, "/v1/providers", nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("providers status = %d, want 200; body: %s", rec.Code, rec.Body.Bytes())
		}
		var raw map[string]any
		decodeJSON(t, rec.Body.Bytes(), &raw)
		if len(raw) != 1 {
			t.Fatalf("providers response keys = %v, want only providers", raw)
		}
		var providersOnly struct {
			Providers []provider.HealthStatus `json:"providers"`
		}
		decodeJSON(t, rec.Body.Bytes(), &providersOnly)
		if !reflect.DeepEqual(providersOnly.Providers, wantProviders) {
			t.Errorf("providers endpoint = %+v, want %+v", providersOnly.Providers, wantProviders)
		}
	})

	t.Run("search_returns_no_providers_with_hint", func(t *testing.T) {
		rec := doJSONRequest(t, handler, http.MethodPost, "/v1/search", map[string]any{"query": "golang"})
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("status = %d, want 503; body: %s", rec.Code, rec.Body.Bytes())
		}
		var got apiError
		decodeJSON(t, rec.Body.Bytes(), &got)
		if got.Error != "no_providers" || got.Code != "no_providers" {
			t.Errorf("error/code = %q/%q, want no_providers/no_providers", got.Error, got.Code)
		}
		if got.Status != http.StatusServiceUnavailable || got.Retryable || got.Hint == "" {
			t.Errorf("typed error status=%d retryable=%v hint=%q, want 503 non-retryable with hint", got.Status, got.Retryable, got.Hint)
		}
		if !strings.Contains(got.Hint, "configure at least one provider API key") {
			t.Errorf("hint = %q, want provider configuration guidance", got.Hint)
		}
		for _, wantSub := range []string{
			"no search providers configured",
			"TRELLIS_EPOCHAL_API_KEY",
			"TRELLIS_EXA_API_KEY",
			"TRELLIS_FIRECRAWL_API_KEY",
			"TRELLIS_PARALLEL_API_KEY",
			"TRELLIS_TAVILY_API_KEY",
			"TRELLIS_YOU_API_KEY",
			"TRELLIS_ARXIV_ENABLED",
		} {
			if !strings.Contains(got.Message, wantSub) {
				t.Errorf("message %q missing %q", got.Message, wantSub)
			}
		}
		for _, removed := range []string{"TRELLIS_XAI_API_KEY", "TRELLIS_BRAVE_API_KEY", "TRELLIS_PERPLEXITY_API_KEY"} {
			if strings.Contains(got.Message, removed) {
				t.Errorf("message %q still mentions removed provider %q", got.Message, removed)
			}
		}
	})

	t.Run("native_extract_works_with_allow_private_ips", func(t *testing.T) {
		pageURL := pageSrv.URL + "/doc#section"
		rec := doJSONRequest(t, handler, http.MethodPost, "/v1/extract", map[string]any{
			"urls":      []string{pageURL},
			"max_chars": 1000,
		})
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body: %s", rec.Code, rec.Body.Bytes())
		}
		var got extract.Response
		decodeJSON(t, rec.Body.Bytes(), &got)
		if len(got.Errors) != 0 || len(got.Results) != 1 {
			t.Fatalf("extract response = %+v", got)
		}
		res := got.Results[0]
		if res.Provider != "native" {
			t.Errorf("provider = %q, want native", res.Provider)
		}
		if wantURL := pageSrv.URL + "/doc"; res.URL != wantURL {
			t.Errorf("url = %q, want %q", res.URL, wantURL)
		}
		if res.Title != localPageTitle {
			t.Errorf("title = %q, want %q", res.Title, localPageTitle)
		}
		for _, wantSub := range []string{"Extraction Heading", "This is local page content served over HTTP for the native extractor."} {
			if !strings.Contains(res.Content, wantSub) {
				t.Errorf("content missing %q: %q", wantSub, res.Content)
			}
		}
		if res.Truncated {
			t.Error("truncated = true, want false for short local page")
		}
		if pageHits.Load() != 1 {
			t.Errorf("local page hits = %d, want 1", pageHits.Load())
		}
	})

	t.Run("native_low_quality_page_rejected", func(t *testing.T) {
		shortSrv, _ := newHTMLPageServer(t, shortPageHTML)
		rec := doJSONRequest(t, handler, http.MethodPost, "/v1/extract", map[string]any{
			"urls":        []string{shortSrv.URL + "/short"},
			"force_fresh": true,
		})
		if rec.Code != http.StatusBadGateway {
			t.Fatalf("status = %d, want 502; body: %s", rec.Code, rec.Body.Bytes())
		}
		var got extract.Response
		decodeJSON(t, rec.Body.Bytes(), &got)
		if len(got.Results) != 0 || len(got.Errors) != 1 {
			t.Fatalf("extract response = %+v", got)
		}
		ue := got.Errors[0]
		if !strings.Contains(ue.Error, "low quality content") ||
			!strings.Contains(ue.Error, "content too short") {
			t.Errorf("extract error = %q, want low quality short content", ue.Error)
		}
		if ue.Code != provider.ErrorCodeNoContent || ue.Retryable || ue.Hint == "" {
			t.Errorf("extract error typed fields code=%q retryable=%v hint=%q, want no_usable_content non-retryable with hint", ue.Code, ue.Retryable, ue.Hint)
		}
		if len(ue.Attempts) != 1 || ue.Attempts[0].Provider != "native" || ue.Attempts[0].Code != provider.ErrorCodeNoContent {
			t.Errorf("extract attempts = %+v, want one native no_usable_content attempt", ue.Attempts)
		}
		var gotErr apiError
		decodeJSON(t, rec.Body.Bytes(), &gotErr)
		if gotErr.Error != "provider_error" || gotErr.Code != "provider_error" || gotErr.Status != http.StatusBadGateway {
			t.Errorf("top-level error = %+v, want provider_error status 502", gotErr)
		}
		if gotErr.Retryable || gotErr.Hint == "" || !strings.Contains(gotErr.Message, "no URL could be extracted") {
			t.Errorf("top-level error message=%q hint=%q retryable=%v", gotErr.Message, gotErr.Hint, gotErr.Retryable)
		}
	})
}

func TestAppAllProviders(t *testing.T) {
	t.Parallel()
	tavily, firecrawl, exa := newAllProviderMocks(t, "https://shared.example/article?utm_source=tavily")
	env := allProvidersEnv(tavily.URL, firecrawl.URL, exa.URL, false)
	env["TRELLIS_PROVIDER_PRIORITY"] = "tavily,firecrawl,exa"
	cfg := loadTestConfig(t, env)
	application := newTestApp(t, cfg, "test")
	handler := application.Handler()

	t.Run("provider_names_and_health", func(t *testing.T) {
		if want := []string{"tavily", "firecrawl", "exa"}; !reflect.DeepEqual(application.SearchProviderNames(), want) {
			t.Errorf("search providers = %v, want %v", application.SearchProviderNames(), want)
		}
		if want := []string{"firecrawl", "exa", "tavily", "native"}; !reflect.DeepEqual(application.ExtractProviderNames(), want) {
			t.Errorf("extract providers = %v, want %v", application.ExtractProviderNames(), want)
		}

		rec := doJSONRequest(t, handler, http.MethodGet, "/v1/health", nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body: %s", rec.Code, rec.Body.Bytes())
		}
		var got healthEnvelope
		decodeJSON(t, rec.Body.Bytes(), &got)
		want := expectedAllProviderHealth()
		if !got.Healthy {
			t.Error("healthy = false, want true")
		}
		if !reflect.DeepEqual(got.Providers, want) {
			t.Errorf("providers = %+v, want %+v", got.Providers, want)
		}
		if direct := application.Health(context.Background()); !reflect.DeepEqual(direct, want) {
			t.Errorf("App.Health = %+v, want %+v", direct, want)
		}
		assertProviderKeysAbsent(t, rec.Body.Bytes())

		rec = doJSONRequest(t, handler, http.MethodGet, "/v1/providers", nil)
		var providersOnly struct {
			Providers []provider.HealthStatus `json:"providers"`
		}
		decodeJSON(t, rec.Body.Bytes(), &providersOnly)
		if !reflect.DeepEqual(providersOnly.Providers, want) {
			t.Errorf("providers endpoint = %+v, want %+v", providersOnly.Providers, want)
		}
	})

	t.Run("fast_explicit_tavily", func(t *testing.T) {
		tavilyBefore := tavily.callCount()
		rec := doJSONRequest(t, handler, http.MethodPost, "/v1/search", map[string]any{
			"query":    "golang",
			"strategy": "fast",
			"provider": "tavily",
		})
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body: %s", rec.Code, rec.Body.Bytes())
		}
		var got search.Response
		decodeJSON(t, rec.Body.Bytes(), &got)
		if got.Query != "golang" || got.ProviderUsed != "tavily" {
			t.Fatalf("response query=%q provider_used=%q", got.Query, got.ProviderUsed)
		}
		if len(got.ProviderErrors) != 0 {
			t.Errorf("provider_errors = %+v, want none", got.ProviderErrors)
		}
		if len(got.Results) != 2 {
			t.Fatalf("results = %d, want 2: %+v", len(got.Results), got.Results)
		}
		titles := resultTitles(got.Results)
		if !titles["Shared Article"] || !titles["Tavily Only"] {
			t.Errorf("result titles = %v, want Shared Article and Tavily Only", titles)
		}
		for _, res := range got.Results {
			if res.Provider != "tavily" || res.Source != "web" {
				t.Errorf("result attribution = %+v, want provider tavily source web", res)
			}
		}
		if got.Answer != "Tavily answer" {
			t.Errorf("answer = %q, want Tavily answer", got.Answer)
		}
		if got.RouteDebug == nil {
			t.Fatalf("route_debug is nil")
		}
		if got.RouteDebug.Intent != "factual" || got.RouteDebug.Strategy != "fast" ||
			got.RouteDebug.Reason != "Explicitly specified tavily" || got.RouteDebug.Fallback {
			t.Errorf("route_debug = %+v", got.RouteDebug)
		}

		if gotCount := tavily.callCount() - tavilyBefore; gotCount != 1 {
			t.Errorf("tavily calls = %d, want 1", gotCount)
		}
		calls := callsForPath(tavily.recordedCalls(), "/search")
		if len(calls) != 1 {
			t.Fatalf("tavily /search calls = %d, want 1", len(calls))
		}
		var tavilyReq struct {
			APIKey               string `json:"api_key"`
			Query                string `json:"query"`
			MaxResults           int    `json:"max_results"`
			IncludePublishedDate bool   `json:"include_published_date"`
		}
		decodeJSON(t, calls[0].Body, &tavilyReq)
		if tavilyReq.APIKey != "" || tavilyReq.Query != "golang" || tavilyReq.MaxResults != 5 ||
			!tavilyReq.IncludePublishedDate {
			t.Errorf("tavily request = %+v, want bearer auth without api_key and include_published_date", tavilyReq)
		}
		if auth := calls[0].Header.Get("Authorization"); !strings.HasPrefix(auth, "Bearer tav-key-") {
			t.Errorf("tavily Authorization = %q, want Bearer tavily key", auth)
		}
		for name, m := range map[string]*mockUpstream{"firecrawl": firecrawl, "exa": exa} {
			if m.callCount() != 0 {
				t.Errorf("%s calls = %d, want 0 for explicit tavily", name, m.callCount())
			}
		}
	})

	t.Run("balanced_blend_dedupes_attributes_and_uses_two_providers", func(t *testing.T) {
		tavilyBefore := tavily.callCount()
		firecrawlBefore := firecrawl.callCount()
		rec := doJSONRequest(t, handler, http.MethodPost, "/v1/search", map[string]any{
			"query":    "golang",
			"strategy": "balanced",
		})
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body: %s", rec.Code, rec.Body.Bytes())
		}
		var got search.Response
		decodeJSON(t, rec.Body.Bytes(), &got)
		if got.ProviderUsed != "blended(tavily+firecrawl)" {
			t.Errorf("provider_used = %q, want blended(tavily+firecrawl)", got.ProviderUsed)
		}
		if len(got.Results) != 3 {
			t.Fatalf("results = %d, want 3: %+v", len(got.Results), got.Results)
		}
		titles := resultTitles(got.Results)
		for _, wantTitle := range []string{"Shared Article", "Tavily Only", "Firecrawl Only"} {
			if !titles[wantTitle] {
				t.Errorf("missing result title %q; got %v", wantTitle, titles)
			}
		}
		for _, unwanted := range []string{"Exa Only"} {
			if titles[unwanted] {
				t.Errorf("unexpected result title %q in balanced tavily+firecrawl results", unwanted)
			}
		}
		shared := findSharedResult(t, got.Results)
		if want := []string{"tavily", "firecrawl"}; !reflect.DeepEqual(shared.CorroboratedBy, want) {
			t.Errorf("shared corroborated_by = %v, want %v", shared.CorroboratedBy, want)
		}
		if shared.Corroboration != 2 {
			t.Errorf("shared corroboration = %d, want 2", shared.Corroboration)
		}
		if shared.Score <= 0 {
			t.Errorf("shared score = %v, want > 0", shared.Score)
		}
		if got.Answer != "Tavily answer" {
			t.Errorf("answer = %q, want Tavily answer from first blended leg", got.Answer)
		}
		if got.RouteDebug == nil || got.RouteDebug.Strategy != "balanced" ||
			got.RouteDebug.Reason != "Blended tavily+firecrawl" {
			t.Errorf("route_debug = %+v", got.RouteDebug)
		}
		if len(got.ProviderErrors) != 0 {
			t.Errorf("provider_errors = %+v, want none", got.ProviderErrors)
		}
		sharedCitations := 0
		for _, citation := range got.Citations {
			if strings.Contains(citation.URL, "shared.example/article") {
				sharedCitations++
			}
		}
		if sharedCitations != 1 {
			t.Errorf("shared citation count = %d, want 1; citations: %+v", sharedCitations, got.Citations)
		}
		if len(got.Citations) != 3 {
			t.Errorf("citation count = %d, want 3", len(got.Citations))
		}

		if gotCount := tavily.callCount() - tavilyBefore; gotCount != 1 {
			t.Errorf("tavily calls delta = %d, want 1", gotCount)
		}
		if gotCount := firecrawl.callCount() - firecrawlBefore; gotCount != 1 {
			t.Errorf("firecrawl calls delta = %d, want 1", gotCount)
		}
		firecrawlCalls := firecrawl.recordedCalls()
		if searchCalls := callsForPath(firecrawlCalls, "/v2/search"); len(searchCalls) != 1 {
			t.Errorf("firecrawl /v2/search calls = %d, want 1", len(searchCalls))
		}
		if exa.callCount() != 0 {
			t.Errorf("unexpected calls exa=%d", exa.callCount())
		}
	})

	t.Run("explicit_exa", func(t *testing.T) {
		before := exa.callCount()
		rec := doJSONRequest(t, handler, http.MethodPost, "/v1/search", map[string]any{
			"query":          "exa query",
			"provider":       "exa",
			"include_answer": false,
		})
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body: %s", rec.Code, rec.Body.Bytes())
		}
		var got search.Response
		decodeJSON(t, rec.Body.Bytes(), &got)
		if got.ProviderUsed != "exa" {
			t.Errorf("provider_used = %q, want exa", got.ProviderUsed)
		}
		if !resultTitles(got.Results)["Exa Only"] {
			t.Errorf("results = %+v, want Exa Only", got.Results)
		}
		if got.Answer != "" {
			t.Errorf("answer = %q, want empty with include_answer=false", got.Answer)
		}
		calls := exa.recordedCalls()
		if len(calls) < before+1 {
			t.Fatalf("exa calls = %d, want at least %d", len(calls), before+1)
		}
		newCalls := calls[before:]
		if len(newCalls) != 1 {
			t.Fatalf("new exa calls = %d, want 1", len(newCalls))
		}
		if newCalls[0].Path != "/search" || newCalls[0].Method != http.MethodPost {
			t.Errorf("exa call = %s %s, want POST /search", newCalls[0].Method, newCalls[0].Path)
		}
		if auth := newCalls[0].Header.Get("Authorization"); !strings.HasPrefix(auth, "Bearer exa-key-") {
			t.Errorf("exa Authorization = %q, want Bearer exa key", auth)
		}
	})

	t.Run("removed_and_social_providers_rejected", func(t *testing.T) {
		beforeTotal := tavily.callCount() + firecrawl.callCount() + exa.callCount()
		for _, tc := range []struct {
			name string
			body map[string]any
			want string
		}{
			{
				name: "removed_brave",
				body: map[string]any{"query": "brave query", "provider": "brave"},
				want: `unknown search provider "brave"`,
			},
			{
				name: "social_mode",
				body: map[string]any{"query": "social query", "mode": "social"},
				want: `unknown search provider "social"`,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				rec := doJSONRequest(t, handler, http.MethodPost, "/v1/search", tc.body)
				if rec.Code != http.StatusBadRequest {
					t.Fatalf("status = %d, want 400; body: %s", rec.Code, rec.Body.Bytes())
				}
				var got apiError
				decodeJSON(t, rec.Body.Bytes(), &got)
				if got.Error != "invalid_request" || got.Code != "invalid_request" || !strings.Contains(got.Message, tc.want) {
					t.Errorf("error = %+v, want invalid_request containing %q", got, tc.want)
				}
			})
		}
		if after := tavily.callCount() + firecrawl.callCount() + exa.callCount(); after != beforeTotal {
			t.Errorf("upstream calls changed from %d to %d for rejected requests", beforeTotal, after)
		}
	})

	t.Run("map_uses_firecrawl", func(t *testing.T) {
		before := len(callsForPath(firecrawl.recordedCalls(), "/v2/map"))
		rec := doJSONRequest(t, handler, http.MethodPost, "/v1/map", map[string]any{
			"url":         "https://example.com",
			"provider":    "firecrawl",
			"query":       "pricing pages",
			"max_results": 2,
		})
		if rec.Code != http.StatusOK {
			t.Fatalf("map status = %d, want 200; body: %s", rec.Code, rec.Body.Bytes())
		}
		var got extract.MapResponse
		decodeJSON(t, rec.Body.Bytes(), &got)
		if got.URL != "https://example.com" || got.Provider != "firecrawl" {
			t.Fatalf("map response url=%q provider=%q, want example/firecrawl", got.URL, got.Provider)
		}
		want := []provider.MapResult{
			{URL: "https://example.com/one", Title: "Mapped One", Description: "first mapped"},
			{URL: "https://example.com/two", Title: "Mapped Two", Description: "second mapped"},
		}
		if !reflect.DeepEqual(got.Results, want) {
			t.Fatalf("map results = %+v, want %+v", got.Results, want)
		}
		mapCalls := callsForPath(firecrawl.recordedCalls(), "/v2/map")
		if len(mapCalls) != before+1 {
			t.Fatalf("firecrawl /v2/map calls = %d, want %d", len(mapCalls), before+1)
		}
		call := mapCalls[len(mapCalls)-1]
		if call.Method != http.MethodPost {
			t.Fatalf("firecrawl map method = %s, want POST", call.Method)
		}
		var payload struct {
			URL    string `json:"url"`
			Search string `json:"search"`
			Limit  int    `json:"limit"`
		}
		decodeJSON(t, call.Body, &payload)
		if payload.URL != "https://example.com" || payload.Search != "pricing pages" || payload.Limit != 2 {
			t.Fatalf("firecrawl map payload = %+v", payload)
		}
		if auth := call.Header.Get("Authorization"); !strings.HasPrefix(auth, "Bearer fc-key-") {
			t.Fatalf("firecrawl map Authorization = %q, want Bearer firecrawl key", auth)
		}
		assertProviderKeysAbsent(t, rec.Body.Bytes())
	})
}

func TestAppMapProvidersIndependentOfExtractPriority(t *testing.T) {
	t.Parallel()

	tavily, firecrawl, exa := newAllProviderMocks(t, "https://shared.example/article")
	env := allProvidersEnv(tavily.URL, firecrawl.URL, exa.URL, false)
	env["TRELLIS_EXTRACT_PRIORITY"] = "native"
	cfg := loadTestConfig(t, env)
	application := newTestApp(t, cfg, "test")
	handler := application.Handler()

	if want := []string{"native"}; !reflect.DeepEqual(application.ExtractProviderNames(), want) {
		t.Fatalf("extract providers = %v, want %v with firecrawl/tavily omitted by extract priority", application.ExtractProviderNames(), want)
	}

	t.Run("firecrawl_map", func(t *testing.T) {
		before := len(callsForPath(firecrawl.recordedCalls(), "/v2/map"))
		rec := doJSONRequest(t, handler, http.MethodPost, "/v1/map", map[string]any{
			"url":         "https://example.com",
			"provider":    "firecrawl",
			"max_results": 2,
		})
		if rec.Code != http.StatusOK {
			t.Fatalf("map status = %d, want 200; body: %s", rec.Code, rec.Body.Bytes())
		}
		var got extract.MapResponse
		decodeJSON(t, rec.Body.Bytes(), &got)
		if got.URL != "https://example.com" || got.Provider != "firecrawl" || len(got.Results) != 2 ||
			got.Results[0].URL != "https://example.com/one" || got.Results[1].URL != "https://example.com/two" {
			t.Fatalf("map response = %+v", got)
		}
		if calls := len(callsForPath(firecrawl.recordedCalls(), "/v2/map")); calls != before+1 {
			t.Fatalf("firecrawl /v2/map calls = %d, want %d", calls, before+1)
		}
	})

	t.Run("tavily_map", func(t *testing.T) {
		before := len(callsForPath(tavily.recordedCalls(), "/map"))
		rec := doJSONRequest(t, handler, http.MethodPost, "/v1/map", map[string]any{
			"url":         "https://tavily.example",
			"provider":    "tavily",
			"max_results": 2,
		})
		if rec.Code != http.StatusOK {
			t.Fatalf("map status = %d, want 200; body: %s", rec.Code, rec.Body.Bytes())
		}
		var got extract.MapResponse
		decodeJSON(t, rec.Body.Bytes(), &got)
		if got.URL != "https://tavily.example" || got.Provider != "tavily" || len(got.Results) != 2 ||
			got.Results[0].URL != "https://tavily.example/one" || got.Results[1].URL != "https://tavily.example/two" {
			t.Fatalf("map response = %+v", got)
		}
		if calls := len(callsForPath(tavily.recordedCalls(), "/map")); calls != before+1 {
			t.Fatalf("tavily /map calls = %d, want %d", calls, before+1)
		}
	})
}

func TestAppSearchProviderNamesFallbackToRegistryPriority(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name     string
		priority []string
	}{
		{name: "nil_priority"},
		{name: "empty_priority", priority: []string{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := loadTestConfig(t, map[string]string{
				"TRELLIS_TAVILY_API_KEY":    "tav-key",
				"TRELLIS_FIRECRAWL_API_KEY": "fc-key",
				"TRELLIS_EXA_API_KEY":       "exa-key",
			})
			cfg.ProviderPriority = tc.priority
			application := newTestApp(t, cfg, "test")

			want := []string{"exa", "firecrawl", "tavily"}
			if got := application.SearchProviderNames(); !reflect.DeepEqual(got, want) {
				t.Errorf("search providers = %v, want %v in registry SearchPriority order", got, want)
			}
		})
	}
}

func TestAppExtractProviderNamesFallbackToRegistryPriority(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name       string
		priority   []string
		wantNames  []string
		wantOmitWn bool
	}{
		{
			name:      "nil_priority",
			wantNames: []string{"firecrawl", "exa", "tavily", "native"},
		},
		{
			name:      "empty_priority",
			priority:  []string{},
			wantNames: []string{"firecrawl", "exa", "tavily", "native"},
		},
		{
			name:       "explicit_omission_warns",
			priority:   []string{"native"},
			wantNames:  []string{"native"},
			wantOmitWn: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tavily, firecrawl, exa := newAllProviderMocks(t, "https://shared.example/article")
			cfg := loadTestConfig(t, allProvidersEnv(tavily.URL, firecrawl.URL, exa.URL, false))
			cfg.ExtractPriority = tc.priority
			var logs bytes.Buffer
			logger := slog.New(slog.NewTextHandler(&logs, nil))
			application, err := New(cfg, "test", logger)
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			if err := application.Close(); err != nil {
				t.Fatalf("Close: %v", err)
			}
			if got := application.ExtractProviderNames(); !reflect.DeepEqual(got, tc.wantNames) {
				t.Errorf("extract providers = %v, want %v", got, tc.wantNames)
			}
			if got := strings.Contains(logs.String(), "omits configured extractor"); got != tc.wantOmitWn {
				t.Errorf("omission warning present = %v, want %v; logs: %s", got, tc.wantOmitWn, logs.String())
			}
		})
	}
}

func TestAppHealthJinaKeylessKeysNeeded(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name              string
		env               map[string]string
		wantAvailableKeys int
	}{
		{
			name:              "keyless_only_stays_ok",
			env:               map[string]string{"TRELLIS_JINA_KEYLESS": "true"},
			wantAvailableKeys: 0,
		},
		{
			name: "keyless_with_configured_key_reports_available_keys",
			env: map[string]string{
				"TRELLIS_JINA_KEYLESS": "true",
				"TRELLIS_JINA_API_KEY": "jina-key-1",
			},
			wantAvailableKeys: 1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := loadTestConfig(t, tc.env)
			application := newTestApp(t, cfg, "test")
			status := findHealthStatus(t, application.Health(context.Background()), "jina")
			if !status.Configured || !status.Extract {
				t.Errorf("jina health configured=%v extract=%v, want true/true", status.Configured, status.Extract)
			}
			if status.Status != provider.HealthOK || status.AvailableKeys != tc.wantAvailableKeys {
				t.Errorf("jina health status=%q available_keys=%d, want %q/%d",
					status.Status, status.AvailableKeys, provider.HealthOK, tc.wantAvailableKeys)
			}
		})
	}
}

func TestAppHealthJinaKeylessWithDisabledStoredKey(t *testing.T) {
	t.Parallel()
	dbPath := filepath.Join(t.TempDir(), "trellis.db")
	cfg := loadTestConfig(t, map[string]string{
		"TRELLIS_DB_PATH":      dbPath,
		"TRELLIS_JINA_KEYLESS": "true",
		"TRELLIS_JINA_API_KEY": "jina-key-1",
	})
	_, closeFirst := openApp(t, cfg, "test")
	closeFirst()
	withStore(t, dbPath, func(st *store.Store) {
		records, err := st.ListKeys("jina")
		if err != nil {
			t.Fatalf("ListKeys(jina): %v", err)
		}
		if len(records) != 1 {
			t.Fatalf("jina keys = %d, want 1", len(records))
		}
		if _, err := st.SetActive(records[0].ID, false); err != nil {
			t.Fatalf("SetActive(false): %v", err)
		}
	})

	application := newTestApp(t, cfg, "test")
	status := findHealthStatus(t, application.Health(context.Background()), "jina")
	if !status.Configured || !status.Extract {
		t.Errorf("jina health configured=%v extract=%v, want true/true", status.Configured, status.Extract)
	}
	if status.Status != provider.HealthOK || status.AvailableKeys != 0 {
		t.Errorf("jina health status=%q available_keys=%d, want %q/0", status.Status, status.AvailableKeys, provider.HealthOK)
	}
	if !status.IsHealthy() {
		t.Errorf("jina health = %+v, want healthy keyless operation with disabled stored keys", status)
	}
}

func TestAppPriorityRoutingDefaultAndOverride(t *testing.T) {
	t.Parallel()

	t.Run("default_priority_routes_normal_search_to_exa", func(t *testing.T) {
		tavily, firecrawl, exa := newAllProviderMocks(t, "https://shared.example/article?utm_source=tavily")
		cfg := loadTestConfig(t, allProvidersEnv(tavily.URL, firecrawl.URL, exa.URL, false))
		application := newTestApp(t, cfg, "test")

		rec := doJSONRequest(t, application.Handler(), http.MethodPost, "/v1/search", map[string]any{"query": "golang"})
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body: %s", rec.Code, rec.Body.Bytes())
		}
		var got search.Response
		decodeJSON(t, rec.Body.Bytes(), &got)
		if got.ProviderUsed != "exa" {
			t.Errorf("provider_used = %q, want exa", got.ProviderUsed)
		}
		if got.RouteDebug == nil || got.RouteDebug.Reason != "Benchmark priority provider" || got.RouteDebug.Fallback {
			t.Errorf("route_debug = %+v, want priority provider reason without fallback", got.RouteDebug)
		}
		if gotCalls := len(callsForPath(exa.recordedCalls(), "/search")); gotCalls != 1 {
			t.Errorf("exa /search calls = %d, want 1", gotCalls)
		}
		for name, m := range map[string]*mockUpstream{"tavily": tavily, "firecrawl": firecrawl} {
			if m.callCount() != 0 {
				t.Errorf("%s calls = %d, want 0 under default priority", name, m.callCount())
			}
		}
	})

	t.Run("explicit_priority_overrides_default_order", func(t *testing.T) {
		tavily, firecrawl, exa := newAllProviderMocks(t, "https://shared.example/article?utm_source=tavily")
		env := allProvidersEnv(tavily.URL, firecrawl.URL, exa.URL, false)
		env["TRELLIS_PROVIDER_PRIORITY"] = "tavily,firecrawl,exa"
		cfg := loadTestConfig(t, env)
		application := newTestApp(t, cfg, "test")

		rec := doJSONRequest(t, application.Handler(), http.MethodPost, "/v1/search", map[string]any{"query": "golang"})
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body: %s", rec.Code, rec.Body.Bytes())
		}
		var got search.Response
		decodeJSON(t, rec.Body.Bytes(), &got)
		if got.ProviderUsed != "tavily" {
			t.Errorf("provider_used = %q, want tavily", got.ProviderUsed)
		}
		if got.RouteDebug == nil || got.RouteDebug.Reason != "Benchmark priority provider" || got.RouteDebug.Fallback {
			t.Errorf("route_debug = %+v, want priority provider reason without fallback", got.RouteDebug)
		}
		if tavily.callCount() != 1 {
			t.Errorf("tavily calls = %d, want 1", tavily.callCount())
		}
		for name, m := range map[string]*mockUpstream{"firecrawl": firecrawl, "exa": exa} {
			if m.callCount() != 0 {
				t.Errorf("%s calls = %d, want 0 under explicit priority", name, m.callCount())
			}
		}
	})
}

func TestAppPartialProviderFailure(t *testing.T) {
	t.Parallel()
	tavily, firecrawl, exa := newAllProviderMocks(t, "https://shared.example/article?utm_source=tavily")
	firecrawl.setFailStatus(http.StatusInternalServerError)
	env := allProvidersEnv(tavily.URL, firecrawl.URL, exa.URL, false)
	env["TRELLIS_PROVIDER_PRIORITY"] = "tavily,firecrawl,exa"
	cfg := loadTestConfig(t, env)
	application := newTestApp(t, cfg, "test")

	rec := doJSONRequest(t, application.Handler(), http.MethodPost, "/v1/search", map[string]any{
		"query":    "golang",
		"strategy": "balanced",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body: %s", rec.Code, rec.Body.Bytes())
	}
	var got search.Response
	decodeJSON(t, rec.Body.Bytes(), &got)
	if got.Query != "golang" {
		t.Errorf("query = %q, want golang", got.Query)
	}
	if got.ProviderUsed != "blended(tavily+firecrawl)" {
		t.Errorf("provider_used = %q, want blended(tavily+firecrawl)", got.ProviderUsed)
	}
	if len(got.ProviderErrors) != 1 {
		t.Fatalf("provider_errors = %+v, want exactly 1", got.ProviderErrors)
	}
	if pe := got.ProviderErrors[0]; pe.Provider != "firecrawl" || !strings.Contains(pe.Error, "HTTP 500") ||
		pe.Code != provider.ErrorCodeUpstreamUnavailable || !pe.Retryable || pe.StatusCode != http.StatusInternalServerError || pe.Hint == "" {
		t.Errorf("provider error = %+v, want firecrawl typed HTTP 500 upstream_unavailable retryable", pe)
	}
	if len(got.Results) != 2 {
		t.Fatalf("results = %d, want 2: %+v", len(got.Results), got.Results)
	}
	shared := findSharedResult(t, got.Results)
	if want := []string{"tavily"}; !reflect.DeepEqual(shared.CorroboratedBy, want) {
		t.Errorf("shared corroborated_by = %v, want %v", shared.CorroboratedBy, want)
	}
	if shared.Corroboration != 1 {
		t.Errorf("shared corroboration = %d, want 1", shared.Corroboration)
	}
	if resultTitles(got.Results)["Firecrawl Only"] {
		t.Errorf("failed provider result leaked into response: %+v", got.Results)
	}
	if len(callsForPath(tavily.recordedCalls(), "/search")) != 1 {
		t.Errorf("tavily /search calls = %d, want 1", len(callsForPath(tavily.recordedCalls(), "/search")))
	}
	if firecrawl.callCount() == 0 {
		t.Error("firecrawl upstream was not called")
	}
	if exa.callCount() != 0 {
		t.Errorf("unexpected calls exa=%d", exa.callCount())
	}
	assertProviderKeysAbsent(t, rec.Body.Bytes())
}

func TestAppHealthReportsProviderErrorDetails(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name              string
		status            int
		wantCode          string
		wantErrorSub      string
		wantRateLimitHits int64
		wantRateLimitedAt bool
	}{
		{
			name:              "429 writes rate limited details",
			status:            http.StatusTooManyRequests,
			wantCode:          string(provider.ErrorCodeRateLimited),
			wantErrorSub:      "HTTP 429 rate limit exceeded",
			wantRateLimitHits: 1,
			wantRateLimitedAt: true,
		},
		{
			name:         "500 writes upstream failure details",
			status:       http.StatusInternalServerError,
			wantCode:     string(provider.ErrorCodeUpstreamUnavailable),
			wantErrorSub: "HTTP 500 provider temporarily unavailable",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			mock := newMockUpstream(t, func(http.ResponseWriter, *http.Request, []byte) {})
			mock.setFailStatus(tc.status)
			cfg := loadTestConfig(t, map[string]string{
				"TRELLIS_TAVILY_API_KEY":  "tav-key-detail",
				"TRELLIS_TAVILY_BASE_URL": mock.URL,
			})
			application := newTestApp(t, cfg, "test")
			handler := application.Handler()
			rec := doJSONRequest(t, handler, http.MethodPost, "/v1/search", map[string]any{
				"query":    "golang",
				"provider": "tavily",
				"strategy": "fast",
			})
			if rec.Code != http.StatusBadGateway {
				t.Fatalf("search status = %d, want 502; body: %s", rec.Code, rec.Body.Bytes())
			}
			var searchErr apiError
			decodeJSON(t, rec.Body.Bytes(), &searchErr)
			if len(searchErr.ProviderErrors) != 1 {
				t.Fatalf("provider_errors = %+v, want 1", searchErr.ProviderErrors)
			}
			if pe := searchErr.ProviderErrors[0]; pe.Code != provider.ErrorCode(tc.wantCode) || pe.StatusCode != tc.status {
				t.Fatalf("provider error = %+v, want code %s status %d", pe, tc.wantCode, tc.status)
			}

			healthResp := fetchHealth(t, handler)
			status := findHealthStatus(t, healthResp.Providers, "tavily")
			if !status.Configured || status.LastErrorCode != tc.wantCode || status.LastStatusCode != tc.status {
				t.Fatalf("health = %+v, want configured with last_error_code %s status %d", status, tc.wantCode, tc.status)
			}
			if status.LastError == "" || !strings.Contains(status.LastError, tc.wantErrorSub) {
				t.Fatalf("health last_error = %q, want substring %q", status.LastError, tc.wantErrorSub)
			}
			if status.LastErrorAt == nil || status.RateLimitCount != tc.wantRateLimitHits ||
				status.TotalRequests != 1 || status.ErrorCount != 1 {
				t.Fatalf("health detail counters = %+v, want last_error_at set, total=1 errors=1 rate_limits=%d",
					status, tc.wantRateLimitHits)
			}
			if (status.RateLimitedAt != nil) != tc.wantRateLimitedAt {
				t.Fatalf("health rate_limited_at = %v, want set=%v", status.RateLimitedAt, tc.wantRateLimitedAt)
			}
			if status.QuotaExhaustedAt != nil {
				t.Fatalf("health quota_exhausted_at = %v, want nil", status.QuotaExhaustedAt)
			}
		})
	}
}

func TestAppAllProvidersFail(t *testing.T) {
	t.Parallel()
	tavily, firecrawl, exa := newAllProviderMocks(t, "https://shared.example/article?utm_source=tavily")
	for _, m := range []*mockUpstream{tavily, firecrawl, exa} {
		m.setFailStatus(http.StatusInternalServerError)
	}
	cfg := loadTestConfig(t, allProvidersEnv(tavily.URL, firecrawl.URL, exa.URL, false))
	application := newTestApp(t, cfg, "test")

	rec := doJSONRequest(t, application.Handler(), http.MethodPost, "/v1/search", map[string]any{
		"query": "everyone fails",
	})
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502; body: %s", rec.Code, rec.Body.Bytes())
	}
	var got apiError
	decodeJSON(t, rec.Body.Bytes(), &got)
	if got.Error != "provider_error" || got.Code != "provider_error" {
		t.Errorf("error/code = %q/%q, want provider_error/provider_error", got.Error, got.Code)
	}
	if got.Status != http.StatusBadGateway || !got.Retryable || got.Hint == "" {
		t.Errorf("typed error status=%d retryable=%v hint=%q, want 502 retryable with hint", got.Status, got.Retryable, got.Hint)
	}
	if !strings.Contains(got.Hint, "trellis_health") {
		t.Errorf("hint = %q, want trellis_health guidance", got.Hint)
	}
	for _, wantSub := range []string{"all search providers failed", "tavily", "exa", "firecrawl", "HTTP 500"} {
		if !strings.Contains(got.Message, wantSub) {
			t.Errorf("message %q missing %q", got.Message, wantSub)
		}
	}
	if len(got.ProviderErrors) != 3 {
		t.Fatalf("provider_errors = %+v, want 3", got.ProviderErrors)
	}
	seenProviders := make(map[string]bool, len(got.ProviderErrors))
	for _, pe := range got.ProviderErrors {
		seenProviders[pe.Provider] = true
		if pe.Code != provider.ErrorCodeUpstreamUnavailable || !pe.Retryable ||
			pe.StatusCode != http.StatusInternalServerError || pe.Hint == "" ||
			pe.Message != "HTTP 500 provider temporarily unavailable" {
			t.Errorf("provider error = %+v, want typed upstream_unavailable HTTP 500", pe)
		}
	}
	for _, name := range []string{"tavily", "firecrawl", "exa"} {
		if !seenProviders[name] {
			t.Errorf("provider_errors missing %q: %+v", name, got.ProviderErrors)
		}
	}
	assertProviderKeysAbsent(t, rec.Body.Bytes())
}

func TestAppExtractAllProvidersFailTypedError(t *testing.T) {
	t.Parallel()
	mock := newMockUpstream(t, firecrawlHandler("https://shared.example/article", fallbackScrapeTitle, fallbackScrapeMarkdown))
	mock.setFailStatus(http.StatusInternalServerError)
	cfg := loadTestConfig(t, map[string]string{
		"TRELLIS_FIRECRAWL_API_KEY":  "fc-key-1",
		"TRELLIS_FIRECRAWL_BASE_URL": mock.URL,
	})
	application := newTestApp(t, cfg, "test")

	rec := doJSONRequest(t, application.Handler(), http.MethodPost, "/v1/extract", map[string]any{
		"urls":        []string{"https://example.com/article"},
		"provider":    "firecrawl",
		"force_fresh": true,
	})
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("extract status = %d, want 502; body: %s", rec.Code, rec.Body.Bytes())
	}
	var got extract.Response
	decodeJSON(t, rec.Body.Bytes(), &got)
	if len(got.Results) != 0 || len(got.Errors) != 1 {
		t.Fatalf("extract response = %+v, want one error and no results", got)
	}
	ue := got.Errors[0]
	if ue.URL != "https://example.com/article" || ue.Provider != "firecrawl" ||
		ue.Code != provider.ErrorCodeUpstreamUnavailable || !ue.Retryable ||
		ue.StatusCode != http.StatusInternalServerError || ue.Hint == "" || !strings.Contains(ue.Error, "HTTP 500") {
		t.Errorf("extract url error = %+v, want typed firecrawl upstream_unavailable HTTP 500", ue)
	}
	if len(ue.Attempts) != 1 || ue.Attempts[0].Provider != "firecrawl" ||
		ue.Attempts[0].Code != provider.ErrorCodeUpstreamUnavailable ||
		ue.Attempts[0].StatusCode != http.StatusInternalServerError ||
		!ue.Attempts[0].Retryable || ue.Attempts[0].Hint == "" {
		t.Errorf("extract attempts = %+v, want one typed firecrawl HTTP 500 attempt", ue.Attempts)
	}
	var gotErr apiError
	decodeJSON(t, rec.Body.Bytes(), &gotErr)
	if gotErr.Error != "provider_error" || gotErr.Code != "provider_error" ||
		gotErr.Status != http.StatusBadGateway || !gotErr.Retryable ||
		gotErr.Message != "no URL could be extracted" || gotErr.Hint == "" {
		t.Errorf("top-level extract error = %+v, want retryable provider_error status 502 with hint", gotErr)
	}
	if mock.callCount() != 1 {
		t.Errorf("firecrawl upstream calls = %d, want 1", mock.callCount())
	}
}

func TestAppExtractFallbackForLowQualityPages(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		html string
	}{
		{"short_page", shortPageHTML},
		{"anti_bot_page", antiBotHTML},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pageSrv, pageHits := newHTMLPageServer(t, tc.html)
			firecrawl := newMockUpstream(t, firecrawlHandler("https://shared.example/article", fallbackScrapeTitle, fallbackScrapeMarkdown))
			cfg := loadTestConfig(t, map[string]string{
				"TRELLIS_FIRECRAWL_API_KEY":  "fc-key-1",
				"TRELLIS_FIRECRAWL_BASE_URL": firecrawl.URL,
				"TRELLIS_ALLOW_PRIVATE_IPS":  "true",
			})
			application := newTestApp(t, cfg, "test")
			pageURL := pageSrv.URL + "/doc"
			rec := doJSONRequest(t, application.Handler(), http.MethodPost, "/v1/extract", map[string]any{
				"urls":        []string{pageURL},
				"max_chars":   1000,
				"force_fresh": true,
			})
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200; body: %s", rec.Code, rec.Body.Bytes())
			}
			var got extract.Response
			decodeJSON(t, rec.Body.Bytes(), &got)
			if len(got.Errors) != 0 || len(got.Results) != 1 {
				t.Fatalf("extract response = %+v", got)
			}
			res := got.Results[0]
			if res.Provider != "firecrawl" {
				t.Errorf("provider = %q, want firecrawl fallback", res.Provider)
			}
			if res.URL != pageURL {
				t.Errorf("url = %q, want %q", res.URL, pageURL)
			}
			if res.Title != fallbackScrapeTitle {
				t.Errorf("title = %q, want %q", res.Title, fallbackScrapeTitle)
			}
			if !strings.Contains(res.Content, "fallback scraped content from Firecrawl") {
				t.Errorf("content = %q, want fallback firecrawl content", res.Content)
			}
			if pageHits.Load() != 0 {
				t.Errorf("local page hits = %d, want 0 (native is last-resort after hosted extractors)", pageHits.Load())
			}
			scrapeCalls := callsForPath(firecrawl.recordedCalls(), "/v2/scrape")
			if len(scrapeCalls) != 1 {
				t.Fatalf("firecrawl /v2/scrape calls = %d, want 1", len(scrapeCalls))
			}
			if searchCalls := callsForPath(firecrawl.recordedCalls(), "/v2/search"); len(searchCalls) != 0 {
				t.Errorf("firecrawl /v2/search calls = %d, want 0", len(searchCalls))
			}
			var scrapeReq struct {
				URL             string   `json:"url"`
				Formats         []string `json:"formats"`
				OnlyMainContent bool     `json:"onlyMainContent"`
			}
			decodeJSON(t, scrapeCalls[0].Body, &scrapeReq)
			if scrapeReq.URL != pageURL || !scrapeReq.OnlyMainContent || !reflect.DeepEqual(scrapeReq.Formats, []string{"markdown"}) {
				t.Errorf("firecrawl scrape request = %+v", scrapeReq)
			}
		})
	}
}

func TestAppExtractProviderOrderFirecrawlBeforeTavily(t *testing.T) {
	t.Parallel()
	pageSrv, pageHits := newHTMLPageServer(t, shortPageHTML)
	tavily := newMockUpstream(t, tavilyHandler("https://shared.example/article"))
	firecrawl := newMockUpstream(t, firecrawlHandler("https://shared.example/article", fallbackScrapeTitle, fallbackScrapeMarkdown))
	cfg := loadTestConfig(t, map[string]string{
		"TRELLIS_TAVILY_API_KEY":     "tav-key-1",
		"TRELLIS_TAVILY_BASE_URL":    tavily.URL,
		"TRELLIS_FIRECRAWL_API_KEY":  "fc-key-1",
		"TRELLIS_FIRECRAWL_BASE_URL": firecrawl.URL,
		"TRELLIS_ALLOW_PRIVATE_IPS":  "true",
	})
	application := newTestApp(t, cfg, "test")
	pageURL := pageSrv.URL + "/short"
	rec := doJSONRequest(t, application.Handler(), http.MethodPost, "/v1/extract", map[string]any{
		"urls":        []string{pageURL},
		"max_chars":   1000,
		"force_fresh": true,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body: %s", rec.Code, rec.Body.Bytes())
	}
	var got extract.Response
	decodeJSON(t, rec.Body.Bytes(), &got)
	if len(got.Errors) != 0 || len(got.Results) != 1 {
		t.Fatalf("extract response = %+v", got)
	}
	res := got.Results[0]
	if res.Provider != "firecrawl" || res.Title != fallbackScrapeTitle ||
		!strings.Contains(res.Content, "fallback scraped content from Firecrawl") {
		t.Errorf("extract result = %+v, want firecrawl result before tavily", res)
	}
	if pageHits.Load() != 0 {
		t.Errorf("local page hits = %d, want 0 (native is last-resort after firecrawl)", pageHits.Load())
	}
	if calls := callsForPath(firecrawl.recordedCalls(), "/v2/scrape"); len(calls) != 1 {
		t.Errorf("firecrawl /v2/scrape calls = %d, want 1", len(calls))
	}
	if calls := callsForPath(tavily.recordedCalls(), "/extract"); len(calls) != 0 {
		t.Errorf("tavily /extract calls = %d, want 0 when firecrawl succeeds first", len(calls))
	}
}

func TestAppNewProvidersSearchWiringAndExtractFallbackOrder(t *testing.T) {
	t.Parallel()
	pageSrv, pageHits := newHTMLPageServer(t, shortPageHTML)
	tavily, firecrawl, exa := newAllProviderMocks(t, "https://shared.example/article")
	parallelMock := newMockUpstream(t, parallelHandler())
	youMock := newMockUpstream(t, youHandler())

	env := allProvidersEnv(tavily.URL, firecrawl.URL, exa.URL, true)
	env["TRELLIS_PARALLEL_API_KEY"] = "par-key-1"
	env["TRELLIS_PARALLEL_BASE_URL"] = parallelMock.URL
	env["TRELLIS_YOU_API_KEY"] = "you-key-1"
	env["TRELLIS_YOU_BASE_URL"] = youMock.URL
	cfg := loadTestConfig(t, env)
	application := newTestApp(t, cfg, "test")
	handler := application.Handler()

	t.Run("provider_names_include_new_providers", func(t *testing.T) {
		if want := []string{"exa", "firecrawl", "parallel", "tavily", "you"}; !reflect.DeepEqual(application.SearchProviderNames(), want) {
			t.Errorf("search providers = %v, want %v", application.SearchProviderNames(), want)
		}
		if want := []string{"firecrawl", "parallel", "you", "exa", "tavily", "native"}; !reflect.DeepEqual(application.ExtractProviderNames(), want) {
			t.Errorf("extract providers = %v, want %v", application.ExtractProviderNames(), want)
		}
	})

	t.Run("health_reports_new_providers_configured", func(t *testing.T) {
		rec := doJSONRequest(t, handler, http.MethodGet, "/v1/health", nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body: %s", rec.Code, rec.Body.Bytes())
		}
		var got healthEnvelope
		decodeJSON(t, rec.Body.Bytes(), &got)
		if !got.Healthy {
			t.Error("healthy = false, want true when all providers configured")
		}
		for _, tc := range []struct {
			name    string
			search  bool
			extract bool
		}{
			{name: "parallel", search: true, extract: true},
			{name: "you", search: true, extract: true},
		} {
			status := findHealthStatus(t, got.Providers, tc.name)
			want := provider.HealthStatus{
				Name: tc.name, Configured: true, AvailableKeys: 1, Status: provider.HealthOK,
				HealthScore: 1, CircuitState: "closed", Search: tc.search, Extract: tc.extract,
			}
			if !reflect.DeepEqual(status, want) {
				t.Errorf("health %s = %+v, want %+v", tc.name, status, want)
			}
		}
		assertProviderKeysAbsent(t, rec.Body.Bytes())
	})

	t.Run("explicit_search_uses_configured_new_provider_endpoints", func(t *testing.T) {
		cases := []struct {
			provider  string
			mock      *mockUpstream
			wantTitle string
			header    string
			wantKey   string
			path      string
		}{
			{provider: "parallel", mock: parallelMock, wantTitle: "Parallel Only", header: "x-api-key", wantKey: "par-key-1", path: "/v1/search"},
			{provider: "you", mock: youMock, wantTitle: "You Only", header: "X-API-Key", wantKey: "you-key-1", path: "/v1/search"},
		}
		for _, tc := range cases {
			t.Run(tc.provider, func(t *testing.T) {
				before := len(tc.mock.recordedCalls())
				rec := doJSONRequest(t, handler, http.MethodPost, "/v1/search", map[string]any{
					"query":          tc.provider + " query",
					"provider":       tc.provider,
					"include_answer": false,
				})
				if rec.Code != http.StatusOK {
					t.Fatalf("status = %d, want 200; body: %s", rec.Code, rec.Body.Bytes())
				}
				var got search.Response
				decodeJSON(t, rec.Body.Bytes(), &got)
				if got.ProviderUsed != tc.provider {
					t.Errorf("provider_used = %q, want %q", got.ProviderUsed, tc.provider)
				}
				if !resultTitles(got.Results)[tc.wantTitle] {
					t.Errorf("results = %+v, want title %q", got.Results, tc.wantTitle)
				}
				calls := tc.mock.recordedCalls()
				if len(calls) != before+1 {
					t.Fatalf("%s calls = %d, want %d", tc.provider, len(calls), before+1)
				}
				call := calls[before]
				if call.Method != http.MethodPost || call.Path != tc.path {
					t.Errorf("%s call = %s %s, want POST %s", tc.provider, call.Method, call.Path, tc.path)
				}
				if gotKey := call.Header.Get(tc.header); gotKey != tc.wantKey {
					t.Errorf("%s %s = %q, want %q", tc.provider, tc.header, gotKey, tc.wantKey)
				}
				assertProviderKeysAbsent(t, rec.Body.Bytes())
			})
		}
	})

	t.Run("extract_fallback_order_includes_new_providers", func(t *testing.T) {
		steps := []struct {
			failNext     *mockUpstream
			wantProvider string
			wantExtract  *mockUpstream
			wantPath     string
			wantContent  string
		}{
			{
				failNext:     firecrawl,
				wantProvider: "parallel",
				wantExtract:  parallelMock,
				wantPath:     "/v1/extract",
				wantContent:  "Parallel extracted content",
			},
			{
				failNext:     parallelMock,
				wantProvider: "you",
				wantExtract:  youMock,
				wantPath:     "/v1/extract",
				wantContent:  "You extracted content",
			},
			{
				failNext:     youMock,
				wantProvider: "exa",
				wantExtract:  exa,
				wantPath:     "/contents",
				wantContent:  "exa extracted content",
			},
			{
				failNext:     exa,
				wantProvider: "tavily",
				wantExtract:  tavily,
				wantPath:     "/extract",
				wantContent:  "Tavily extracted content",
			},
		}
		order := []string{"parallel", "you", "exa", "tavily"}
		extractEndpoints := map[string]struct {
			mock *mockUpstream
			path string
		}{
			"parallel": {mock: parallelMock, path: "/v1/extract"},
			"you":      {mock: youMock, path: "/v1/extract"},
			"exa":      {mock: exa, path: "/contents"},
			"tavily":   {mock: tavily, path: "/extract"},
		}
		extractCalls := func(m *mockUpstream, path string) int {
			return len(callsForPath(m.recordedCalls(), path))
		}

		for _, step := range steps {
			t.Run(step.wantProvider, func(t *testing.T) {
				step.failNext.setFailStatus(http.StatusInternalServerError)
				hitsBefore := pageHits.Load()
				callsBefore := extractCalls(step.wantExtract, step.wantPath)
				rec := doJSONRequest(t, handler, http.MethodPost, "/v1/extract", map[string]any{
					"urls":        []string{pageSrv.URL + "/short"},
					"max_chars":   1000,
					"force_fresh": true,
				})
				if rec.Code != http.StatusOK {
					t.Fatalf("status = %d, want 200; body: %s", rec.Code, rec.Body.Bytes())
				}
				var got extract.Response
				decodeJSON(t, rec.Body.Bytes(), &got)
				if len(got.Errors) != 0 || len(got.Results) != 1 {
					t.Fatalf("extract response = %+v", got)
				}
				res := got.Results[0]
				if res.Provider != step.wantProvider {
					t.Errorf("provider = %q, want %q", res.Provider, step.wantProvider)
				}
				if !strings.Contains(res.Content, step.wantContent) {
					t.Errorf("content = %q, want to contain %q", res.Content, step.wantContent)
				}
				if gotHits := pageHits.Load() - hitsBefore; gotHits != 0 {
					t.Errorf("local page hits delta = %d, want 0 (native last-resort not reached)", gotHits)
				}
				if gotCalls := extractCalls(step.wantExtract, step.wantPath) - callsBefore; gotCalls != 1 {
					t.Errorf("%s extract calls delta = %d, want 1", step.wantProvider, gotCalls)
				}
				seenTarget := false
				for _, name := range order {
					if name == step.wantProvider {
						seenTarget = true
						continue
					}
					if !seenTarget {
						continue
					}
					endpoint := extractEndpoints[name]
					if calls := extractCalls(endpoint.mock, endpoint.path); calls != 0 {
						t.Errorf("%s extract calls = %d, want 0 before %s succeeds", name, calls, step.wantProvider)
					}
				}
			})
		}
	})
}

func TestAppExtractProviderSingularAndPlural(t *testing.T) {
	t.Parallel()
	pageSrv, pageHits := newLocalPageServer(t)
	firecrawl := newMockUpstream(t, firecrawlHandler("https://shared.example/article", fallbackScrapeTitle, fallbackScrapeMarkdown))
	cfg := loadTestConfig(t, map[string]string{
		"TRELLIS_FIRECRAWL_API_KEY":  "fc-key-1",
		"TRELLIS_FIRECRAWL_BASE_URL": firecrawl.URL,
		"TRELLIS_ALLOW_PRIVATE_IPS":  "true",
	})
	application := newTestApp(t, cfg, "test")
	handler := application.Handler()
	pageURL := pageSrv.URL + "/doc"

	cases := []struct {
		name         string
		selector     map[string]any
		wantProvider string
		wantTitle    string
		wantContent  string
		wantHits     int32
		wantScrapes  int
	}{
		{
			name:         "singular_provider_firecrawl",
			selector:     map[string]any{"provider": "firecrawl"},
			wantProvider: "firecrawl",
			wantTitle:    fallbackScrapeTitle,
			wantContent:  "fallback scraped content from Firecrawl",
			wantHits:     0,
			wantScrapes:  1,
		},
		{
			name:         "plural_providers_firecrawl",
			selector:     map[string]any{"providers": []string{"firecrawl"}},
			wantProvider: "firecrawl",
			wantTitle:    fallbackScrapeTitle,
			wantContent:  "fallback scraped content from Firecrawl",
			wantHits:     0,
			wantScrapes:  1,
		},
		{
			name:         "singular_provider_native",
			selector:     map[string]any{"provider": "native"},
			wantProvider: "native",
			wantTitle:    localPageTitle,
			wantContent:  "Extraction Heading",
			wantHits:     1,
			wantScrapes:  0,
		},
		{
			name:         "plural_providers_native",
			selector:     map[string]any{"providers": []string{"native"}},
			wantProvider: "native",
			wantTitle:    localPageTitle,
			wantContent:  "Extraction Heading",
			wantHits:     1,
			wantScrapes:  0,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			hitsBefore := pageHits.Load()
			scrapesBefore := len(callsForPath(firecrawl.recordedCalls(), "/v2/scrape"))
			body := map[string]any{
				"urls":        []string{pageURL},
				"max_chars":   1000,
				"force_fresh": true,
			}
			for key, value := range tc.selector {
				body[key] = value
			}
			rec := doJSONRequest(t, handler, http.MethodPost, "/v1/extract", body)
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200; body: %s", rec.Code, rec.Body.Bytes())
			}
			var got extract.Response
			decodeJSON(t, rec.Body.Bytes(), &got)
			if len(got.Errors) != 0 || len(got.Results) != 1 {
				t.Fatalf("extract response = %+v", got)
			}
			res := got.Results[0]
			if res.Provider != tc.wantProvider {
				t.Errorf("provider = %q, want %q", res.Provider, tc.wantProvider)
			}
			if res.Title != tc.wantTitle {
				t.Errorf("title = %q, want %q", res.Title, tc.wantTitle)
			}
			if !strings.Contains(res.Content, tc.wantContent) {
				t.Errorf("content = %q, want to contain %q", res.Content, tc.wantContent)
			}
			if gotHits := pageHits.Load() - hitsBefore; gotHits != tc.wantHits {
				t.Errorf("local page hits delta = %d, want %d", gotHits, tc.wantHits)
			}
			gotScrapes := len(callsForPath(firecrawl.recordedCalls(), "/v2/scrape")) - scrapesBefore
			if gotScrapes != tc.wantScrapes {
				t.Errorf("firecrawl scrapes delta = %d, want %d", gotScrapes, tc.wantScrapes)
			}
		})
	}
}

func TestAppResearch(t *testing.T) {
	t.Parallel()
	pageSrv, pageHits := newLocalPageServer(t)
	sharedURL := pageSrv.URL + "/doc"
	tavily, firecrawl, exa := newAllProviderMocks(t, sharedURL)
	env := allProvidersEnv(tavily.URL, firecrawl.URL, exa.URL, true)
	env["TRELLIS_PROVIDER_PRIORITY"] = "tavily,firecrawl,exa"
	cfg := loadTestConfig(t, env)
	application := newTestApp(t, cfg, "test")

	rec := doJSONRequest(t, application.Handler(), http.MethodPost, "/v1/research", map[string]any{
		"query":           "golang research",
		"web_max_results": 5,
		"scrape_top_n":    1,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body: %s", rec.Code, rec.Body.Bytes())
	}
	var got research.Response
	decodeJSON(t, rec.Body.Bytes(), &got)
	if got.Query != "golang research" {
		t.Errorf("query = %q, want golang research", got.Query)
	}

	sharedWeb := findResultByURL(t, got.WebResults, sharedURL)
	if want := []string{"tavily", "firecrawl"}; !reflect.DeepEqual(sharedWeb.CorroboratedBy, want) {
		t.Errorf("web corroborated_by = %v, want %v", sharedWeb.CorroboratedBy, want)
	}
	if len(got.WebResults) != 3 {
		t.Errorf("web results = %d, want 3: %+v", len(got.WebResults), got.WebResults)
	}
	if len(got.ScrapedPages) != 1 {
		t.Fatalf("scraped pages = %d, want 1: %+v", len(got.ScrapedPages), got.ScrapedPages)
	}
	page := got.ScrapedPages[0]
	if page.URL != sharedURL {
		t.Errorf("scraped page url = %q, want %q", page.URL, sharedURL)
	}
	if page.Title != fallbackScrapeTitle {
		t.Errorf("scraped page title = %q, want hosted extractor title %q", page.Title, fallbackScrapeTitle)
	}
	if page.Error != "" {
		t.Errorf("scraped page error = %q, want empty", page.Error)
	}
	if !strings.Contains(page.Content, "fallback scraped content from Firecrawl") {
		t.Errorf("scraped page content = %q, want hosted extractor content", page.Content)
	}
	if page.Provider != "firecrawl" {
		t.Errorf("scraped page provider = %q, want firecrawl", page.Provider)
	}
	if page.Excerpt == "" {
		t.Error("scraped page excerpt is empty")
	}
	if pageHits.Load() != 0 {
		t.Errorf("local page hits = %d, want 0 (hosted extractor first)", pageHits.Load())
	}

	sharedCitations := 0
	for _, citation := range got.Citations {
		if citation.URL == sharedURL {
			sharedCitations++
		}
	}
	if sharedCitations != 1 {
		t.Errorf("shared citation count = %d, want 1; citations: %+v", sharedCitations, got.Citations)
	}
	if len(got.Citations) != 3 {
		t.Errorf("citation count = %d, want 3: %+v", len(got.Citations), got.Citations)
	}
	if got.Evidence == nil {
		t.Fatalf("evidence is nil")
	}
	if want := []string{"tavily", "firecrawl"}; !reflect.DeepEqual(got.Evidence.ProvidersConsulted, want) {
		t.Errorf("evidence providers consulted = %v, want real provider names %v", got.Evidence.ProvidersConsulted, want)
	}

	if exa.callCount() != 0 {
		t.Errorf("unexpected calls exa=%d", exa.callCount())
	}
	if len(callsForPath(tavily.recordedCalls(), "/search")) != 1 {
		t.Errorf("tavily /search calls = %d, want 1", len(callsForPath(tavily.recordedCalls(), "/search")))
	}
	if len(callsForPath(firecrawl.recordedCalls(), "/v2/search")) != 1 {
		t.Errorf("firecrawl /v2/search calls = %d, want 1", len(callsForPath(firecrawl.recordedCalls(), "/v2/search")))
	}
}

func mcpResultText(t *testing.T, res *sdk.CallToolResult) string {
	t.Helper()
	if len(res.Content) == 0 {
		t.Fatalf("CallToolResult.Content is empty")
	}
	var b strings.Builder
	for _, content := range res.Content {
		tc, ok := content.(*sdk.TextContent)
		if !ok {
			t.Fatalf("content type = %T, want *sdk.TextContent", content)
		}
		b.WriteString(tc.Text)
	}
	return b.String()
}

func decodeStructuredContent[T any](t *testing.T, res *sdk.CallToolResult) T {
	t.Helper()
	if res.StructuredContent == nil {
		t.Fatalf("StructuredContent is nil")
	}
	raw, err := json.Marshal(res.StructuredContent)
	if err != nil {
		t.Fatalf("marshal StructuredContent: %v", err)
	}
	var out T
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal StructuredContent %s: %v", raw, err)
	}
	return out
}

func TestAppMCPConfiguredProviderSchemas(t *testing.T) {
	t.Parallel()

	type providerSchema struct {
		Enum []string `json:"enum"`
	}
	type toolSchema struct {
		Name        string `json:"name"`
		Description string `json:"description"`
		InputSchema struct {
			Properties map[string]providerSchema `json:"properties"`
		} `json:"inputSchema"`
	}
	listTools := func(t *testing.T, env map[string]string) map[string]toolSchema {
		t.Helper()
		application := newTestApp(t, loadTestConfig(t, env), "mcp-schema-test")
		rec := doJSONRequestWithHeaders(t, application.Handler(), http.MethodPost, "/mcp", map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"method":  "tools/list",
			"params":  map[string]any{},
		}, map[string]string{"Accept": "application/json, text/event-stream"})
		if rec.Code != http.StatusOK {
			t.Fatalf("POST /mcp status = %d, want 200; body: %s", rec.Code, rec.Body.Bytes())
		}
		var response struct {
			Result struct {
				Tools []toolSchema `json:"tools"`
			} `json:"result"`
		}
		decodeJSON(t, rec.Body.Bytes(), &response)
		out := make(map[string]toolSchema, len(response.Result.Tools))
		for _, tool := range response.Result.Tools {
			out[tool.Name] = tool
		}
		return out
	}

	unconfigured := listTools(t, nil)
	if got, want := unconfigured["search"].InputSchema.Properties["provider"].Enum, []string{"auto"}; !reflect.DeepEqual(got, want) {
		t.Errorf("search provider enum = %v, want %v with no keys", got, want)
	}
	if got, want := unconfigured["extract_url"].InputSchema.Properties["provider"].Enum, []string{"auto", "native"}; !reflect.DeepEqual(got, want) {
		t.Errorf("extract provider enum = %v, want %v with no keys", got, want)
	}
	if got, want := unconfigured["trellis_map"].InputSchema.Properties["provider"].Enum, []string{"auto"}; !reflect.DeepEqual(got, want) {
		t.Errorf("map provider enum = %v, want %v with no keys", got, want)
	}
	if !strings.Contains(unconfigured["extract_url"].Description, "currently unavailable") ||
		!strings.Contains(unconfigured["trellis_map"].Description, "currently unavailable") {
		t.Errorf("unconfigured descriptions missing unavailable notes: extract=%q map=%q",
			unconfigured["extract_url"].Description, unconfigured["trellis_map"].Description)
	}

	tavilyOnly := listTools(t, map[string]string{"TRELLIS_TAVILY_API_KEY": "tav-key-1"})
	if got, want := tavilyOnly["search"].InputSchema.Properties["provider"].Enum, []string{"auto", "tavily"}; !reflect.DeepEqual(got, want) {
		t.Errorf("search provider enum = %v, want %v with tavily key", got, want)
	}
	if got, want := tavilyOnly["extract_url"].InputSchema.Properties["provider"].Enum, []string{"auto", "tavily", "native"}; !reflect.DeepEqual(got, want) {
		t.Errorf("extract provider enum = %v, want %v with tavily key", got, want)
	}
	if got, want := tavilyOnly["trellis_map"].InputSchema.Properties["provider"].Enum, []string{"auto", "tavily"}; !reflect.DeepEqual(got, want) {
		t.Errorf("map provider enum = %v, want %v with tavily key", got, want)
	}
}

func TestAppMCPOverHTTP(t *testing.T) {
	t.Parallel()
	tavily, firecrawl, exa := newAllProviderMocks(t, "https://shared.example/article?utm_source=tavily")
	cfg := loadTestConfig(t, allProvidersEnv(tavily.URL, firecrawl.URL, exa.URL, false))
	application := newTestApp(t, cfg, "mcp-test")

	httpSrv := httptest.NewServer(application.Handler())
	t.Cleanup(httpSrv.Close)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)

	client := sdk.NewClient(&sdk.Implementation{Name: "trellis-app-test", Version: "1.0.0"}, nil)
	session, err := client.Connect(ctx, &sdk.StreamableClientTransport{
		Endpoint:             httpSrv.URL + "/mcp",
		DisableStandaloneSSE: true,
	}, nil)
	if err != nil {
		t.Fatalf("MCP HTTP connect: %v", err)
	}
	t.Cleanup(func() { _ = session.Close() })

	tools, err := session.ListTools(ctx, &sdk.ListToolsParams{})
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	toolNames := make(map[string]bool, len(tools.Tools))
	for _, tool := range tools.Tools {
		toolNames[tool.Name] = true
	}
	for _, want := range []string{"search", "extract_url", "trellis_map", "research", "trellis_health"} {
		if !toolNames[want] {
			t.Errorf("tools missing %q: %v", want, toolNames)
		}
	}
	if len(tools.Tools) != 5 {
		t.Errorf("tool count = %d, want 5", len(tools.Tools))
	}

	searchRes, err := session.CallTool(ctx, &sdk.CallToolParams{
		Name: "search",
		Arguments: map[string]any{
			"query":    "mcp composed search",
			"strategy": "fast",
			"provider": "tavily",
		},
	})
	if err != nil {
		t.Fatalf("CallTool search: %v", err)
	}
	if searchRes.IsError {
		t.Fatalf("search tool error: %s", mcpResultText(t, searchRes))
	}
	gotSearch := decodeStructuredContent[search.Response](t, searchRes)
	if gotSearch.Query != "mcp composed search" || gotSearch.ProviderUsed != "tavily" {
		t.Errorf("search query=%q provider_used=%q", gotSearch.Query, gotSearch.ProviderUsed)
	}
	if len(gotSearch.Results) != 2 {
		t.Fatalf("search results = %d, want 2: %+v", len(gotSearch.Results), gotSearch.Results)
	}
	if !resultTitles(gotSearch.Results)["Tavily Only"] {
		t.Errorf("search results = %+v, want Tavily Only", gotSearch.Results)
	}
	if text := mcpResultText(t, searchRes); !strings.Contains(text, "https://shared.example/article") {
		t.Errorf("search content missing result URL:\n%s", text)
	}
	tavilyCalls := callsForPath(tavily.recordedCalls(), "/search")
	if len(tavilyCalls) != 1 {
		t.Fatalf("tavily /search calls = %d, want 1", len(tavilyCalls))
	}
	var tavilyReq struct {
		APIKey               string `json:"api_key"`
		Query                string `json:"query"`
		IncludePublishedDate bool   `json:"include_published_date"`
	}
	decodeJSON(t, tavilyCalls[0].Body, &tavilyReq)
	if tavilyReq.APIKey != "" || tavilyReq.Query != "mcp composed search" || !tavilyReq.IncludePublishedDate {
		t.Errorf("tavily request = %+v, want bearer auth without api_key and query", tavilyReq)
	}
	if auth := tavilyCalls[0].Header.Get("Authorization"); !strings.HasPrefix(auth, "Bearer tav-key-") {
		t.Errorf("tavily Authorization = %q, want Bearer tavily key", auth)
	}
	if firecrawl.callCount() != 0 || exa.callCount() != 0 {
		t.Errorf("unexpected calls firecrawl=%d exa=%d",
			firecrawl.callCount(), exa.callCount())
	}

	healthRes, err := session.CallTool(ctx, &sdk.CallToolParams{
		Name:      "trellis_health",
		Arguments: map[string]any{},
	})
	if err != nil {
		t.Fatalf("CallTool health: %v", err)
	}
	if healthRes.IsError {
		t.Fatalf("health tool error: %s", mcpResultText(t, healthRes))
	}
	gotHealth := decodeStructuredContent[healthEnvelope](t, healthRes)
	if !gotHealth.Healthy {
		t.Error("MCP health healthy = false, want true")
	}
	wantHealth := expectedAllProviderHealth()
	for i := range wantHealth {
		if wantHealth[i].Name == "tavily" {
			wantHealth[i].TotalRequests = 1
		}
	}
	if !reflect.DeepEqual(gotHealth.Providers, wantHealth) {
		t.Fatalf("MCP health providers = %+v, want %+v", gotHealth.Providers, wantHealth)
	}
	healthText := mcpResultText(t, healthRes)
	for _, wantSub := range []string{
		"## Health: Trellis",
		"✅ **tavily**: ok (3 keys)",
		"**Healthy:** Yes",
	} {
		if !strings.Contains(healthText, wantSub) {
			t.Errorf("health content missing %q:\n%s", wantSub, healthText)
		}
	}
}

func fetchHealth(t *testing.T, handler http.Handler) healthEnvelope {
	t.Helper()
	rec := doJSONRequest(t, handler, http.MethodGet, "/v1/health", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("health status = %d, want 200; body: %s", rec.Code, rec.Body.Bytes())
	}
	var envelope healthEnvelope
	decodeJSON(t, rec.Body.Bytes(), &envelope)
	return envelope
}

func TestAppStoreKeySeedingAndPreservation(t *testing.T) {
	t.Parallel()

	t.Run("seeds_env_keys_and_preserves_existing_state", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "trellis.db")
		cfg := loadTestConfig(t, map[string]string{
			"TRELLIS_DB_PATH":         dbPath,
			"TRELLIS_TAVILY_API_KEY":  "tav-key-1",
			"TRELLIS_TAVILY_API_KEYS": "tav-key-2,tav-key-3",
		})

		application, closeApp := openApp(t, cfg, "test")
		records := listKeys(t, dbPath, "tavily")
		if got, want := keyValues(records), []string{"tav-key-1", "tav-key-2", "tav-key-3"}; !reflect.DeepEqual(got, want) {
			t.Fatalf("seeded keys = %v, want %v", got, want)
		}
		for _, record := range records {
			if record.Provider != "tavily" {
				t.Errorf("provider = %q, want tavily", record.Provider)
			}
			if record.Key == "" || record.Label != "" {
				t.Errorf("record = %+v, want plain key with empty default label", record)
			}
			if !record.Active || record.FailureCount != 0 || !record.CooldownUntil.IsZero() {
				t.Errorf("fresh record state = %+v, want active failure_count=0 no cooldown", record)
			}
			if record.CreatedAt.IsZero() || record.UpdatedAt.IsZero() {
				t.Errorf("record timestamps = created %v updated %v, want non-zero", record.CreatedAt, record.UpdatedAt)
			}
		}

		health := fetchHealth(t, application.Handler())
		status := findHealthStatus(t, health.Providers, "tavily")
		if !status.Configured || status.AvailableKeys != 3 || status.Status != provider.HealthOK {
			t.Errorf("tavily health = %+v, want configured with 3 available keys and ok", status)
		}
		closeApp()

		// Mutate persisted state while the app is stopped, then ensure restart
		// imports env keys insert-only without duplicating or resetting rows.
		future := time.Now().Add(time.Hour).UTC().Truncate(time.Millisecond)
		withStore(t, dbPath, func(st *store.Store) {
			current, err := st.ListKeys("tavily")
			if err != nil {
				t.Fatalf("ListKeys: %v", err)
			}
			if len(current) != 3 {
				t.Fatalf("keys before mutation = %d, want 3", len(current))
			}
			if _, err := st.SetActive(current[1].ID, false); err != nil {
				t.Fatalf("SetActive(false): %v", err)
			}
			if err := st.UpdateKeyStateByID(current[2].ID, 2, future); err != nil {
				t.Fatalf("UpdateKeyStateByID: %v", err)
			}
		})

		restarted := newTestApp(t, cfg, "test")
		after := listKeys(t, dbPath, "tavily")
		if len(after) != 3 {
			t.Fatalf("keys after restart = %d, want 3", len(after))
		}
		if got, want := keyValues(after), []string{"tav-key-1", "tav-key-2", "tav-key-3"}; !reflect.DeepEqual(got, want) {
			t.Fatalf("keys after restart = %v, want %v", got, want)
		}
		if !after[0].Active || after[0].FailureCount != 0 || !after[0].CooldownUntil.IsZero() {
			t.Errorf("untouched key state changed: %+v", after[0])
		}
		if after[1].Active {
			t.Errorf("disabled key became active after env re-import: %+v", after[1])
		}
		if !after[2].Active || after[2].FailureCount != 2 || after[2].CooldownUntil.UnixMilli() != future.UnixMilli() {
			t.Errorf("persisted key state = %+v, want active failure_count=2 cooldown=%v", after[2], future)
		}

		health = fetchHealth(t, restarted.Handler())
		status = findHealthStatus(t, health.Providers, "tavily")
		if !status.Configured || status.AvailableKeys != 1 || status.Status != provider.HealthOK {
			t.Errorf("tavily health after restart = %+v, want configured with 1 available key and ok", status)
		}
	})

	t.Run("disabled_key_not_loaded", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "trellis.db")
		mock := newMockUpstream(t, tavilyHandler("https://shared.example/article"))
		cfg := loadTestConfig(t, map[string]string{
			"TRELLIS_DB_PATH":         dbPath,
			"TRELLIS_TAVILY_API_KEY":  "tav-key-disabled",
			"TRELLIS_TAVILY_BASE_URL": mock.URL,
		})

		_, closeFirst := openApp(t, cfg, "test")
		closeFirst()
		withStore(t, dbPath, func(st *store.Store) {
			records, err := st.ListKeys("tavily")
			if err != nil {
				t.Fatalf("ListKeys: %v", err)
			}
			if len(records) != 1 {
				t.Fatalf("seeded keys = %d, want 1", len(records))
			}
			if _, err := st.SetActive(records[0].ID, false); err != nil {
				t.Fatalf("SetActive(false): %v", err)
			}
		})

		application := newTestApp(t, cfg, "test")
		if got := application.SearchProviderNames(); !reflect.DeepEqual(got, []string{"tavily"}) {
			t.Errorf("search providers = %v, want [tavily] configured from existing rows", got)
		}

		health := fetchHealth(t, application.Handler())
		if health.Healthy {
			t.Error("healthy = true, want false when all keys are disabled")
		}
		status := findHealthStatus(t, health.Providers, "tavily")
		if !status.Configured || status.AvailableKeys != 0 || status.Status != provider.HealthNoHealthyKeys {
			t.Errorf("tavily health = %+v, want configured available_keys=0 no_healthy_keys", status)
		}

		records := listKeys(t, dbPath, "tavily")
		if len(records) != 1 || records[0].Active {
			t.Errorf("store records = %+v, want one disabled key preserved", records)
		}

		rec := doJSONRequest(t, application.Handler(), http.MethodPost, "/v1/search", map[string]any{
			"query":    "golang",
			"provider": "tavily",
			"strategy": "fast",
		})
		if rec.Code != http.StatusBadGateway {
			t.Fatalf("search status = %d, want 502; body: %s", rec.Code, rec.Body.Bytes())
		}
		var got apiError
		decodeJSON(t, rec.Body.Bytes(), &got)
		if got.Error != "provider_error" || got.Code != "provider_error" || got.Status != http.StatusBadGateway || got.Retryable {
			t.Errorf("search error = %+v, want non-retryable provider_error status 502", got)
		}
		if !strings.Contains(got.Message, "provider is not configured with an API key") || got.Hint == "" {
			t.Errorf("search error message=%q hint=%q, want friendly unconfigured-provider guidance", got.Message, got.Hint)
		}
		if len(got.ProviderErrors) != 1 {
			t.Fatalf("provider_errors = %+v, want exactly 1", got.ProviderErrors)
		}
		pe := got.ProviderErrors[0]
		if pe.Provider != "tavily" || pe.Code != provider.ErrorCodeNotConfigured || pe.Retryable ||
			pe.StatusCode != 0 || pe.Message != "provider is not configured with an API key" ||
			pe.Hint != "set the provider API key or disable/remove this provider" {
			t.Errorf("provider error = %+v, want typed not_configured disabled-key error", pe)
		}
		if mock.callCount() != 0 {
			t.Errorf("upstream calls = %d, want 0 for disabled key", mock.callCount())
		}
	})
}

func TestAppKeyExhaustionPersistsAcrossRestart(t *testing.T) {
	t.Parallel()
	dbPath := filepath.Join(t.TempDir(), "trellis.db")
	mock := newMockUpstream(t, func(w http.ResponseWriter, _ *http.Request, _ []byte) {
		w.Header().Set("Retry-After", "600")
		http.Error(w, "rate limited", http.StatusTooManyRequests)
	})
	cfg := loadTestConfig(t, map[string]string{
		"TRELLIS_DB_PATH":         dbPath,
		"TRELLIS_TAVILY_API_KEY":  "tav-key-429",
		"TRELLIS_TAVILY_BASE_URL": mock.URL,
	})

	application, closeApp := openApp(t, cfg, "test")
	rec := doJSONRequest(t, application.Handler(), http.MethodPost, "/v1/search", map[string]any{
		"query":    "golang",
		"provider": "tavily",
		"strategy": "fast",
	})
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("first search status = %d, want 502; body: %s", rec.Code, rec.Body.Bytes())
	}
	var got apiError
	decodeJSON(t, rec.Body.Bytes(), &got)
	if got.Error != "provider_error" || got.Code != "provider_error" || got.Status != http.StatusBadGateway ||
		!got.Retryable || got.RetryAfterSeconds != 600 || got.Hint == "" {
		t.Errorf("first search error = %+v, want retryable typed provider_error with 600s retry-after", got)
	}
	if len(got.ProviderErrors) != 1 {
		t.Fatalf("first search provider_errors = %+v, want exactly 1", got.ProviderErrors)
	}
	if pe := got.ProviderErrors[0]; pe.Provider != "tavily" || pe.Code != provider.ErrorCodeRateLimited ||
		!pe.Retryable || pe.StatusCode != http.StatusTooManyRequests || pe.RetryAfterSeconds != 600 || pe.Hint == "" {
		t.Errorf("first search provider error = %+v, want typed tavily rate_limited HTTP 429", pe)
	}
	if mock.callCount() != 1 {
		t.Fatalf("upstream calls = %d, want 1 (team cooldown stops retries after first 429)", mock.callCount())
	}

	records := listKeys(t, dbPath, "tavily")
	if len(records) != 1 {
		t.Fatalf("store keys = %d, want 1", len(records))
	}
	record := records[0]
	if record.Key != "tav-key-429" || !record.Active {
		t.Errorf("stored key = %+v, want active tav-key-429", record)
	}
	if record.FailureCount != 0 {
		t.Errorf("exhaustion failure_count = %d, want unchanged 0", record.FailureCount)
	}
	if record.CooldownUntil.IsZero() || !record.CooldownUntil.After(time.Now()) {
		t.Errorf("exhaustion cooldown_until = %v, want a future persisted cooldown", record.CooldownUntil)
	}
	closeApp()

	// Restart with an attempt timeout shorter than the persisted cooldown so the
	// cooling key blocks upstream calls instead of waiting out the cooldown.
	restartCfg := loadTestConfig(t, map[string]string{
		"TRELLIS_DB_PATH":         dbPath,
		"TRELLIS_SEARCH_TIMEOUT":  "200ms",
		"TRELLIS_TAVILY_API_KEY":  "tav-key-429",
		"TRELLIS_TAVILY_BASE_URL": mock.URL,
	})
	restarted, closeRestarted := openApp(t, restartCfg, "test")
	defer closeRestarted()
	health := fetchHealth(t, restarted.Handler())
	if health.Healthy {
		t.Error("healthy = true after restart with exhausted key, want false")
	}
	status := findHealthStatus(t, health.Providers, "tavily")
	if !status.Configured || status.AvailableKeys != 0 || status.Status != provider.HealthNoHealthyKeys {
		t.Errorf("tavily health after restart = %+v, want configured available_keys=0 no_healthy_keys", status)
	}

	callsBefore := mock.callCount()
	rec = doJSONRequest(t, restarted.Handler(), http.MethodPost, "/v1/search", map[string]any{
		"query":    "golang",
		"provider": "tavily",
		"strategy": "fast",
	})
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("post-restart search status = %d, want 502; body: %s", rec.Code, rec.Body.Bytes())
	}
	decodeJSON(t, rec.Body.Bytes(), &got)
	if got.Error != "provider_error" || got.Code != "provider_error" || got.Status != http.StatusBadGateway ||
		!got.Retryable || !strings.Contains(got.Message, "cooling down") || got.Hint == "" {
		t.Errorf("post-restart error = %+v, want retryable typed provider_error cooling down", got)
	}
	if len(got.ProviderErrors) != 1 {
		t.Fatalf("post-restart provider_errors = %+v, want exactly 1", got.ProviderErrors)
	}
	if pe := got.ProviderErrors[0]; pe.Provider != "tavily" || pe.Code != provider.ErrorCodeRateLimited ||
		!pe.Retryable || pe.StatusCode != http.StatusTooManyRequests || pe.RetryAfterSeconds <= 0 || pe.Hint == "" {
		t.Errorf("post-restart provider error = %+v, want typed cooling rate_limited error", pe)
	}
	if mock.callCount() != callsBefore {
		t.Errorf("upstream calls after restart = %d, want unchanged %d", mock.callCount(), callsBefore)
	}
}

func TestAppKeyFailureStrikePersistsAndEnvReimportPreserves(t *testing.T) {
	t.Parallel()
	dbPath := filepath.Join(t.TempDir(), "trellis.db")
	mock := newMockUpstream(t, tavilyHandler("https://shared.example/article"))
	// Only credential/auth failures strike keys; provider 5xx faults must not.
	mock.setFailStatus(http.StatusUnauthorized)
	cfg := loadTestConfig(t, map[string]string{
		"TRELLIS_DB_PATH":         dbPath,
		"TRELLIS_TAVILY_API_KEY":  "tav-key-fail",
		"TRELLIS_TAVILY_BASE_URL": mock.URL,
	})

	application, closeApp := openApp(t, cfg, "test")
	rec := doJSONRequest(t, application.Handler(), http.MethodPost, "/v1/search", map[string]any{
		"query":    "golang",
		"provider": "tavily",
		"strategy": "fast",
	})
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("search status = %d, want 502; body: %s", rec.Code, rec.Body.Bytes())
	}
	var got apiError
	decodeJSON(t, rec.Body.Bytes(), &got)
	if got.Error != "provider_error" || got.Code != "provider_error" || got.Status != http.StatusBadGateway || got.Hint == "" {
		t.Errorf("search error = %+v, want typed provider_error status 502", got)
	}
	if len(got.ProviderErrors) != 1 {
		t.Fatalf("provider_errors = %+v, want exactly 1", got.ProviderErrors)
	}
	if pe := got.ProviderErrors[0]; pe.Provider != "tavily" || pe.Code != provider.ErrorCodeAuthenticationFailed ||
		pe.StatusCode != http.StatusUnauthorized || pe.Hint == "" {
		t.Errorf("provider error = %+v, want typed tavily authentication_failed HTTP 401", pe)
	}
	if mock.callCount() != 1 {
		t.Fatalf("upstream calls = %d, want 1", mock.callCount())
	}

	records := listKeys(t, dbPath, "tavily")
	if len(records) != 1 {
		t.Fatalf("store keys = %d, want 1", len(records))
	}
	record := records[0]
	if record.Key != "tav-key-fail" || !record.Active {
		t.Errorf("stored key = %+v, want active tav-key-fail", record)
	}
	if record.FailureCount != 1 {
		t.Errorf("failure_count = %d, want 1", record.FailureCount)
	}
	if record.CooldownUntil.IsZero() {
		t.Error("cooldown_until = zero, want failure cooldown persisted")
	}
	savedCooldown := record.CooldownUntil.UnixMilli()
	closeApp()

	newTestApp(t, cfg, "test")
	after := listKeys(t, dbPath, "tavily")
	if len(after) != 1 {
		t.Fatalf("store keys after env re-import = %d, want 1", len(after))
	}
	if after[0].Key != "tav-key-fail" || !after[0].Active {
		t.Errorf("store key after re-import = %+v, want active tav-key-fail", after[0])
	}
	if after[0].FailureCount != 1 {
		t.Errorf("failure_count after env re-import = %d, want 1 preserved", after[0].FailureCount)
	}
	if after[0].CooldownUntil.UnixMilli() != savedCooldown {
		t.Errorf("cooldown after env re-import = %v, want %v preserved", after[0].CooldownUntil, time.UnixMilli(savedCooldown).UTC())
	}
}

func TestAppKeySuccessClearsPersistedState(t *testing.T) {
	t.Parallel()
	dbPath := filepath.Join(t.TempDir(), "trellis.db")
	withStore(t, dbPath, func(st *store.Store) {
		record, err := st.AddKey("tavily", "tav-key-clear", "")
		if err != nil {
			t.Fatalf("AddKey: %v", err)
		}
		if err := st.UpdateKeyStateByID(record.ID, 1, time.Time{}); err != nil {
			t.Fatalf("UpdateKeyStateByID: %v", err)
		}
	})

	mock := newMockUpstream(t, tavilyHandler("https://shared.example/article?utm_source=tavily"))
	cfg := loadTestConfig(t, map[string]string{
		"TRELLIS_DB_PATH":         dbPath,
		"TRELLIS_TAVILY_API_KEY":  "tav-key-clear",
		"TRELLIS_TAVILY_BASE_URL": mock.URL,
	})
	application := newTestApp(t, cfg, "test")
	before := listKeys(t, dbPath, "tavily")
	if len(before) != 1 || before[0].FailureCount != 1 {
		t.Fatalf("pre-search state = %+v, want one key with failure_count=1", before)
	}

	rec := doJSONRequest(t, application.Handler(), http.MethodPost, "/v1/search", map[string]any{
		"query":    "golang",
		"provider": "tavily",
		"strategy": "fast",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("search status = %d, want 200; body: %s", rec.Code, rec.Body.Bytes())
	}
	var got search.Response
	decodeJSON(t, rec.Body.Bytes(), &got)
	if got.ProviderUsed != "tavily" || len(got.Results) != 2 {
		t.Errorf("search response provider_used=%q results=%d, want tavily 2 results", got.ProviderUsed, len(got.Results))
	}
	if mock.callCount() != 1 {
		t.Errorf("upstream calls = %d, want 1", mock.callCount())
	}

	after := listKeys(t, dbPath, "tavily")
	if len(after) != 1 {
		t.Fatalf("store keys after success = %d, want 1", len(after))
	}
	if after[0].FailureCount != 0 || !after[0].CooldownUntil.IsZero() || !after[0].Active {
		t.Errorf("post-success state = %+v, want active failure_count=0 no cooldown", after[0])
	}
}

func TestAppStatePersistenceAcrossRestart(t *testing.T) {
	t.Parallel()
	dbPath := filepath.Join(t.TempDir(), "trellis.db")
	mock := newMockUpstream(t, tavilyHandler("https://shared.example/article"))
	mock.setFailStatus(http.StatusInternalServerError)
	cfg := loadTestConfig(t, map[string]string{
		"TRELLIS_DB_PATH":         dbPath,
		"TRELLIS_TAVILY_API_KEYS": "key-1,key-2,key-3,key-4,key-5,key-6,key-7,key-8,key-9,key-10",
		"TRELLIS_TAVILY_BASE_URL": mock.URL,
	})

	application, closeApp := openApp(t, cfg, "test")
	for i := range 5 {
		rec := doJSONRequest(t, application.Handler(), http.MethodPost, "/v1/search", map[string]any{
			"query":    "golang",
			"provider": "tavily",
			"strategy": "fast",
		})
		if rec.Code != http.StatusBadGateway {
			t.Fatalf("failure search %d status = %d, want 502; body: %s", i+1, rec.Code, rec.Body.Bytes())
		}
		var got apiError
		decodeJSON(t, rec.Body.Bytes(), &got)
		if got.Error != "provider_error" {
			t.Fatalf("failure search %d error = %q, want provider_error", i+1, got.Error)
		}
	}

	health := fetchHealth(t, application.Handler())
	status := findHealthStatus(t, health.Providers, "tavily")
	if status.CircuitState != "open" {
		t.Fatalf("tavily circuit_state = %q, want open after repeated failures", status.CircuitState)
	}
	if status.HealthScore <= 0 || status.HealthScore >= 1 {
		t.Fatalf("tavily health_score = %v, want persisted nonzero degraded score", status.HealthScore)
	}
	savedScore := status.HealthScore

	if err := application.FlushState(); err != nil {
		t.Fatalf("FlushState: %v", err)
	}
	closeApp()

	withStore(t, dbPath, func(st *store.Store) {
		states, err := st.LoadProviderStates()
		if err != nil {
			t.Fatalf("LoadProviderStates: %v", err)
		}
		var found *store.ProviderState
		for i := range states {
			if states[i].Provider == "tavily" {
				found = &states[i]
			}
		}
		if found == nil {
			t.Fatalf("provider_state missing tavily: %+v", states)
		}
		if found.HealthJSON == "" || found.BreakerJSON == "" {
			t.Errorf("tavily persisted state is empty: %+v", *found)
		}
		if !strings.Contains(found.BreakerJSON, `"state":"open"`) {
			t.Errorf("tavily breaker_json = %s, want open state", found.BreakerJSON)
		}
	})

	restarted := newTestApp(t, cfg, "test")
	health = fetchHealth(t, restarted.Handler())
	status = findHealthStatus(t, health.Providers, "tavily")
	if status.CircuitState != "open" {
		t.Errorf("restored tavily circuit_state = %q, want open", status.CircuitState)
	}
	if math.Abs(status.HealthScore-savedScore) > 1e-9 {
		t.Errorf("restored tavily health_score = %v, want %v", status.HealthScore, savedScore)
	}

	callsBefore := mock.callCount()
	rec := doJSONRequest(t, restarted.Handler(), http.MethodPost, "/v1/search", map[string]any{
		"query":    "golang",
		"provider": "tavily",
		"strategy": "fast",
	})
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("post-restart search status = %d, want 502; body: %s", rec.Code, rec.Body.Bytes())
	}
	var got apiError
	decodeJSON(t, rec.Body.Bytes(), &got)
	if got.Error != "provider_error" || got.Code != "provider_error" || got.Status != http.StatusBadGateway ||
		!got.Retryable || got.Hint == "" || !strings.Contains(got.Message, "circuit open") {
		t.Errorf("post-restart error = %+v, want retryable typed provider_error circuit open", got)
	}
	if len(got.ProviderErrors) != 1 {
		t.Fatalf("post-restart provider_errors = %+v, want exactly 1", got.ProviderErrors)
	}
	if pe := got.ProviderErrors[0]; pe.Provider != "tavily" || pe.Code != provider.ErrorCodeCircuitOpen ||
		!pe.Retryable || pe.StatusCode != http.StatusServiceUnavailable || pe.RetryAfterSeconds <= 0 ||
		!strings.Contains(pe.Hint, "half-open") {
		t.Errorf("post-restart provider error = %+v, want typed tavily circuit_open HTTP 503", pe)
	}
	if mock.callCount() != callsBefore {
		t.Errorf("upstream calls after restart = %d, want unchanged %d", mock.callCount(), callsBefore)
	}
}

func TestAppRequestLogTelemetryFlushedOnClose(t *testing.T) {
	t.Parallel()
	dbPath := filepath.Join(t.TempDir(), "trellis.db")
	mock := newMockUpstream(t, tavilyHandler("https://shared.example/article"))
	cfg := loadTestConfig(t, map[string]string{
		"TRELLIS_DB_PATH":         dbPath,
		"TRELLIS_TAVILY_API_KEY":  "tav-key-1",
		"TRELLIS_TAVILY_BASE_URL": mock.URL,
		"TRELLIS_TAVILY_COST":     "0.0125",
	})
	application, closeApp := openApp(t, cfg, "test")
	rec := doJSONRequest(t, application.Handler(), http.MethodPost, "/v1/search", map[string]any{
		"query":    "golang",
		"provider": "tavily",
		"strategy": "fast",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("search status = %d, want 200; body: %s", rec.Code, rec.Body.Bytes())
	}
	closeApp()

	withStore(t, dbPath, func(st *store.Store) {
		stats, err := st.RequestStats(time.Now().Add(-time.Hour))
		if err != nil {
			t.Fatalf("RequestStats: %v", err)
		}
		find := func(dimension, name string) store.RequestStat {
			for _, stat := range stats {
				if stat.Dimension == dimension && stat.Name == name {
					return stat
				}
			}
			t.Fatalf("request stat %s/%s missing: %+v", dimension, name, stats)
			return store.RequestStat{}
		}
		all := find("all", "*")
		if all.Requests != 1 || all.Errors != 0 {
			t.Errorf("all stat = %+v, want 1 request 0 errors", all)
		}
		pathStat := find("path", "/v1/search")
		if pathStat.Requests != 1 || math.Abs(pathStat.TotalCostUSD-0.0125) > 1e-9 {
			t.Errorf("path stat = %+v, want 1 request cost 0.0125", pathStat)
		}
		providerStat := find("provider", "tavily")
		if providerStat.Requests != 1 || math.Abs(providerStat.TotalCostUSD-0.0125) > 1e-9 {
			t.Errorf("provider stat = %+v, want 1 request cost 0.0125", providerStat)
		}
	})
}

func TestAppMCPTelemetryWiring(t *testing.T) {
	t.Parallel()
	dbPath := filepath.Join(t.TempDir(), "trellis.db")
	var token store.TokenRecord
	withStore(t, dbPath, func(st *store.Store) {
		var err error
		token, err = st.CreateToken("mcp-telemetry-client", 0, 0)
		if err != nil {
			t.Fatalf("CreateToken: %v", err)
		}
	})
	cfg := loadTestConfig(t, map[string]string{
		"TRELLIS_DB_PATH":      dbPath,
		"TRELLIS_REQUIRE_AUTH": "true",
	})
	application, closeApp := openApp(t, cfg, "test")
	handler := application.Handler()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Header.Set("Authorization", "Bearer "+token.Token)
		r.Header.Set("X-Request-ID", "app-mcp-telemetry-1")
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	client := sdk.NewClient(&sdk.Implementation{Name: "trellis-app-telemetry-test", Version: "1.0.0"}, nil)
	session, err := client.Connect(ctx, &sdk.StreamableClientTransport{
		Endpoint:             srv.URL + "/mcp",
		DisableStandaloneSSE: true,
	}, nil)
	if err != nil {
		t.Fatalf("MCP HTTP connect: %v", err)
	}
	healthRes, err := session.CallTool(ctx, &sdk.CallToolParams{
		Name:      "trellis_health",
		Arguments: map[string]any{},
	})
	if err != nil {
		t.Fatalf("CallTool health: %v", err)
	}
	if healthRes.IsError {
		t.Fatalf("health tool error: %s", mcpResultText(t, healthRes))
	}
	if got := decodeStructuredContent[healthEnvelope](t, healthRes); !got.Healthy {
		t.Error("MCP health healthy = false, want true")
	}
	if err := session.Close(); err != nil {
		t.Fatalf("session.Close: %v", err)
	}
	closeApp()

	withStore(t, dbPath, func(st *store.Store) {
		stats, err := st.RequestStats(time.Now().Add(-time.Hour))
		if err != nil {
			t.Fatalf("RequestStats: %v", err)
		}
		find := func(dimension, name string) store.RequestStat {
			for _, stat := range stats {
				if stat.Dimension == dimension && stat.Name == name {
					return stat
				}
			}
			t.Fatalf("request stat %s/%s missing: %+v", dimension, name, stats)
			return store.RequestStat{}
		}
		healthStat := find("tool", "trellis_health")
		if healthStat.Requests != 1 || healthStat.Errors != 0 {
			t.Errorf("tool/trellis_health stat = %+v, want 1 request 0 errors", healthStat)
		}
		// The single MCP row carries path /mcp; the HTTP middleware's 2xx /mcp
		// event must be suppressed so the count is 1 rather than 2.
		pathStat := find("path", "/mcp")
		if pathStat.Requests != 1 || pathStat.Errors != 0 {
			t.Errorf("path/mcp stat = %+v, want 1 request 0 errors", pathStat)
		}
		if all := find("all", "*"); all.Requests != 1 {
			t.Errorf("all stat = %+v, want 1 request", all)
		}
	})

	rows := readAppRequestLog(t, dbPath)
	if len(rows) != 1 {
		t.Fatalf("request_log rows = %d, want 1: %+v", len(rows), rows)
	}
	row := rows[0]
	if row.Method != "MCP" || row.Path != "/mcp" || row.Tool != "trellis_health" || row.Status != 200 {
		t.Errorf("row method=%q path=%q tool=%q status=%d, want MCP /mcp trellis_health 200",
			row.Method, row.Path, row.Tool, row.Status)
	}
	if row.TokenID != token.ID {
		t.Errorf("row token_id = %d, want %d", row.TokenID, token.ID)
	}
	if row.RequestID != "app-mcp-telemetry-1" {
		t.Errorf("row request_id = %q, want app-mcp-telemetry-1", row.RequestID)
	}
	if row.ProviderUsed != "" || row.Error != "" || row.CostUSD != 0 {
		t.Errorf("row provider_used=%q error=%q cost=%v, want empty and zero", row.ProviderUsed, row.Error, row.CostUSD)
	}
}

func TestAppMCPTelemetryRecordsProviderCost(t *testing.T) {
	t.Parallel()
	dbPath := filepath.Join(t.TempDir(), "trellis.db")
	mock := newMockUpstream(t, tavilyHandler("https://shared.example/article"))
	cfg := loadTestConfig(t, map[string]string{
		"TRELLIS_DB_PATH":         dbPath,
		"TRELLIS_TAVILY_API_KEY":  "tav-key-1",
		"TRELLIS_TAVILY_BASE_URL": mock.URL,
		"TRELLIS_TAVILY_COST":     "0.0125",
	})
	application, closeApp := openApp(t, cfg, "test")
	srv := httptest.NewServer(application.Handler())
	t.Cleanup(srv.Close)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	client := sdk.NewClient(&sdk.Implementation{Name: "trellis-app-cost-test", Version: "1.0.0"}, nil)
	session, err := client.Connect(ctx, &sdk.StreamableClientTransport{
		Endpoint:             srv.URL + "/mcp",
		DisableStandaloneSSE: true,
	}, nil)
	if err != nil {
		t.Fatalf("MCP HTTP connect: %v", err)
	}
	searchRes, err := session.CallTool(ctx, &sdk.CallToolParams{
		Name: "search",
		Arguments: map[string]any{
			"query":    "mcp cost wiring",
			"strategy": "fast",
			"provider": "tavily",
		},
	})
	if err != nil {
		t.Fatalf("CallTool search: %v", err)
	}
	if searchRes.IsError {
		t.Fatalf("search tool error: %s", mcpResultText(t, searchRes))
	}
	if got := decodeStructuredContent[search.Response](t, searchRes); got.ProviderUsed != "tavily" {
		t.Errorf("search provider_used = %q, want tavily", got.ProviderUsed)
	}
	if err := session.Close(); err != nil {
		t.Fatalf("session.Close: %v", err)
	}
	closeApp()

	withStore(t, dbPath, func(st *store.Store) {
		stats, err := st.RequestStats(time.Now().Add(-time.Hour))
		if err != nil {
			t.Fatalf("RequestStats: %v", err)
		}
		var providerStat *store.RequestStat
		for i := range stats {
			if stats[i].Dimension == "provider" && stats[i].Name == "tavily" {
				providerStat = &stats[i]
				break
			}
		}
		if providerStat == nil {
			t.Fatalf("provider/tavily stat missing: %+v", stats)
		}
		if providerStat.Requests != 1 || math.Abs(providerStat.TotalCostUSD-0.0125) > 1e-9 {
			t.Errorf("provider/tavily stat = %+v, want 1 request cost 0.0125", *providerStat)
		}
	})
	rows := readAppRequestLog(t, dbPath)
	if len(rows) != 1 {
		t.Fatalf("request_log rows = %d, want 1: %+v", len(rows), rows)
	}
	row := rows[0]
	if row.Method != "MCP" || row.Path != "/mcp" || row.Tool != "search" || row.Status != 200 {
		t.Errorf("row method=%q path=%q tool=%q status=%d, want MCP /mcp search 200",
			row.Method, row.Path, row.Tool, row.Status)
	}
	if row.ProviderUsed != "tavily" || math.Abs(row.CostUSD-0.0125) > 1e-9 {
		t.Errorf("row provider_used=%q cost=%v, want tavily 0.0125", row.ProviderUsed, row.CostUSD)
	}
}

type appRequestLogRow struct {
	RequestID    string
	TokenID      int64
	Method       string
	Path         string
	Tool         string
	ProviderUsed string
	Status       int
	CostUSD      float64
	Error        string
}

func readAppRequestLog(t *testing.T, path string) []appRequestLogRow {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("sql.Open(%q): %v", path, err)
	}
	defer func() {
		if err := db.Close(); err != nil {
			t.Errorf("sql.DB.Close: %v", err)
		}
	}()
	rows, err := db.Query(`SELECT request_id, token_id, method, path, tool, provider_used, status, cost_usd, error
		FROM request_log ORDER BY id`)
	if err != nil {
		t.Fatalf("query request_log: %v", err)
	}
	defer func() {
		if err := rows.Close(); err != nil {
			t.Errorf("rows.Close: %v", err)
		}
	}()
	var out []appRequestLogRow
	for rows.Next() {
		var row appRequestLogRow
		if err := rows.Scan(&row.RequestID, &row.TokenID, &row.Method, &row.Path, &row.Tool,
			&row.ProviderUsed, &row.Status, &row.CostUSD, &row.Error); err != nil {
			t.Fatalf("scan request_log row: %v", err)
		}
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate request_log rows: %v", err)
	}
	return out
}

func TestAppAuthTokenWiringAndRateLimit(t *testing.T) {
	t.Parallel()

	t.Run("bearer_token_allows_and_missing_token_401", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "trellis.db")
		var token store.TokenRecord
		withStore(t, dbPath, func(st *store.Store) {
			var err error
			token, err = st.CreateToken("app-client", 0, 0)
			if err != nil {
				t.Fatalf("CreateToken: %v", err)
			}
		})
		mock := newMockUpstream(t, tavilyHandler("https://shared.example/article"))
		cfg := loadTestConfig(t, map[string]string{
			"TRELLIS_DB_PATH":         dbPath,
			"TRELLIS_REQUIRE_AUTH":    "true",
			"TRELLIS_TAVILY_API_KEY":  "tav-key-1",
			"TRELLIS_TAVILY_BASE_URL": mock.URL,
		})
		application := newTestApp(t, cfg, "test")
		handler := application.Handler()

		rec := doJSONRequest(t, handler, http.MethodGet, "/healthz", nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("/healthz status = %d, want 200", rec.Code)
		}

		uiReq := httptest.NewRequest(http.MethodGet, "/", nil)
		uiRec := httptest.NewRecorder()
		handler.ServeHTTP(uiRec, uiReq)
		if uiRec.Code != http.StatusOK {
			t.Fatalf("unauthenticated console status = %d, want 200; body: %s", uiRec.Code, uiRec.Body.Bytes())
		}
		if got := uiRec.Header().Get("Content-Type"); !strings.HasPrefix(got, "text/html") {
			t.Errorf("console Content-Type = %q, want text/html", got)
		}
		if !strings.Contains(uiRec.Body.String(), `id="root"`) {
			t.Errorf("console shell missing root mount: %.200s", uiRec.Body.String())
		}

		rec = doJSONRequestWithHeaders(t, handler, http.MethodPost, "/v1/search", map[string]any{"query": "golang"}, map[string]string{
			"X-Request-ID": "app-auth-unauthorized",
		})
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("unauthenticated search status = %d, want 401; body: %s", rec.Code, rec.Body.Bytes())
		}
		var gotErr apiError
		decodeJSON(t, rec.Body.Bytes(), &gotErr)
		if gotErr.Error != "unauthorized" || gotErr.Code != "unauthorized" ||
			gotErr.Status != http.StatusUnauthorized || gotErr.Retryable {
			t.Errorf("unauthenticated error = %+v, want non-retryable typed unauthorized 401", gotErr)
		}
		if got := rec.Header().Get("WWW-Authenticate"); got != "Bearer" {
			t.Errorf("WWW-Authenticate = %q, want Bearer", got)
		}
		if got := rec.Header().Get("X-Request-ID"); got != "app-auth-unauthorized" {
			t.Errorf("X-Request-ID = %q, want app-auth-unauthorized", got)
		}
		if mock.callCount() != 0 {
			t.Errorf("upstream calls = %d, want 0 for unauthenticated request", mock.callCount())
		}

		rec = doJSONRequestWithHeaders(t, handler, http.MethodPost, "/v1/search", map[string]any{"query": "golang"}, map[string]string{
			"Authorization": "Bearer " + token.Token,
			"X-Request-ID":  "app-auth-allowed",
		})
		if rec.Code != http.StatusOK {
			t.Fatalf("authenticated search status = %d, want 200; body: %s", rec.Code, rec.Body.Bytes())
		}
		var got search.Response
		decodeJSON(t, rec.Body.Bytes(), &got)
		if got.ProviderUsed != "tavily" {
			t.Errorf("provider_used = %q, want tavily", got.ProviderUsed)
		}
		if mock.callCount() != 1 {
			t.Errorf("upstream calls = %d, want 1", mock.callCount())
		}
	})

	t.Run("token_rpm_limit_returns_429", func(t *testing.T) {
		dbPath := filepath.Join(t.TempDir(), "trellis.db")
		var token store.TokenRecord
		withStore(t, dbPath, func(st *store.Store) {
			var err error
			token, err = st.CreateToken("rate-client", 0, 0)
			if err != nil {
				t.Fatalf("CreateToken: %v", err)
			}
		})
		mock := newMockUpstream(t, tavilyHandler("https://shared.example/article"))
		cfg := loadTestConfig(t, map[string]string{
			"TRELLIS_DB_PATH":         dbPath,
			"TRELLIS_REQUIRE_AUTH":    "true",
			"TRELLIS_TOKEN_RPM":       "1",
			"TRELLIS_TAVILY_API_KEY":  "tav-key-1",
			"TRELLIS_TAVILY_BASE_URL": mock.URL,
		})
		application := newTestApp(t, cfg, "test")
		handler := application.Handler()
		headers := map[string]string{"Authorization": "Bearer " + token.Token}

		first := doJSONRequestWithHeaders(t, handler, http.MethodPost, "/v1/search", map[string]any{"query": "golang"}, headers)
		if first.Code != http.StatusOK {
			t.Fatalf("first search status = %d, want 200; body: %s", first.Code, first.Body.Bytes())
		}
		second := doJSONRequestWithHeaders(t, handler, http.MethodPost, "/v1/search", map[string]any{"query": "golang"}, headers)
		if second.Code != http.StatusTooManyRequests {
			t.Fatalf("second search status = %d, want 429; body: %s", second.Code, second.Body.Bytes())
		}
		var gotErr apiError
		decodeJSON(t, second.Body.Bytes(), &gotErr)
		if gotErr.Error != "rate_limited" || gotErr.Code != "rate_limited" ||
			gotErr.Status != http.StatusTooManyRequests || !gotErr.Retryable {
			t.Errorf("rate limit error = %+v, want retryable typed rate_limited 429", gotErr)
		}
		retryAfter := second.Header().Get("Retry-After")
		if retryAfter == "" || retryAfter == "0" {
			t.Errorf("Retry-After = %q, want positive seconds", retryAfter)
		}
		if mock.callCount() != 1 {
			t.Errorf("upstream calls = %d, want 1", mock.callCount())
		}
	})
}

func TestAppRouteEndpointWithConfiguredProviders(t *testing.T) {
	t.Parallel()
	tavily, firecrawl, exa := newAllProviderMocks(t, "https://shared.example/article")
	cfg := loadTestConfig(t, allProvidersEnv(tavily.URL, firecrawl.URL, exa.URL, false))
	application := newTestApp(t, cfg, "test")
	handler := application.Handler()

	t.Run("post_max_strategy_explanation", func(t *testing.T) {
		rec := doJSONRequest(t, handler, http.MethodPost, "/v1/route", map[string]any{
			"query":    "golang",
			"strategy": "max",
		})
		if rec.Code != http.StatusOK {
			t.Fatalf("route status = %d, want 200; body: %s", rec.Code, rec.Body.Bytes())
		}
		var got search.RouteExplanation
		decodeJSON(t, rec.Body.Bytes(), &got)
		if got.Query != "golang" || got.Strategy != "max" || got.Provider != "max" {
			t.Errorf("route explanation query=%q strategy=%q provider=%q", got.Query, got.Strategy, got.Provider)
		}
		if !got.IncludeContent {
			t.Error("include_content = false, want true for max strategy")
		}
		wantBlend := []string{"exa", "firecrawl", "tavily"}
		if !reflect.DeepEqual(got.BlendProviders, wantBlend) {
			t.Errorf("blend_providers = %v, want %v", got.BlendProviders, wantBlend)
		}
		if len(got.Providers) != 3 {
			t.Fatalf("providers = %d, want 3: %+v", len(got.Providers), got.Providers)
		}
		for _, p := range got.Providers {
			if !p.Search || !p.Eligible {
				t.Errorf("provider %q = %+v, want search enabled and eligible", p.Name, p)
			}
		}
	})

	t.Run("get_explicit_provider_explanation", func(t *testing.T) {
		rec := doJSONRequest(t, handler, http.MethodGet, "/v1/route?q=golang&provider=exa", nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("route status = %d, want 200; body: %s", rec.Code, rec.Body.Bytes())
		}
		var got search.RouteExplanation
		decodeJSON(t, rec.Body.Bytes(), &got)
		if got.Provider != "exa" {
			t.Errorf("provider = %q, want exa", got.Provider)
		}
		if got.Reason != "Explicitly specified exa" {
			t.Errorf("reason = %q, want Explicitly specified exa", got.Reason)
		}
		if got.IncludeContent {
			t.Error("include_content = true, want false")
		}
		if len(got.FallbackChain) == 0 || got.FallbackChain[0] != "exa" {
			t.Errorf("fallback_chain = %v, want exa first", got.FallbackChain)
		}
	})
}

func TestAppExtractMaxTotalCharsDefault(t *testing.T) {
	t.Parallel()
	longText := strings.Repeat("Long extraction content sentence for total character limit. ", 60)
	pageSrv, _ := newHTMLPageServer(t, `<!doctype html><html><head><title>Long Page</title></head><body><article><h1>Long Heading</h1><p>`+longText+`</p></article></body></html>`)
	cfg := loadTestConfig(t, map[string]string{
		"TRELLIS_ALLOW_PRIVATE_IPS":       "true",
		"TRELLIS_EXTRACT_MAX_TOTAL_CHARS": "1000",
	})
	application := newTestApp(t, cfg, "test")
	rec := doJSONRequest(t, application.Handler(), http.MethodPost, "/v1/extract", map[string]any{
		"urls":        []string{pageSrv.URL + "/one", pageSrv.URL + "/two"},
		"max_chars":   5000,
		"force_fresh": true,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("extract status = %d, want 200; body: %s", rec.Code, rec.Body.Bytes())
	}
	var got extract.Response
	decodeJSON(t, rec.Body.Bytes(), &got)
	if len(got.Errors) != 0 || len(got.Results) != 2 {
		t.Fatalf("extract response = %+v, want two results no errors", got)
	}
	var combined int
	for _, res := range got.Results {
		combined += len([]rune(res.Content))
	}
	if combined > 1000 || combined == 0 {
		t.Errorf("combined content runes = %d, want (0, 1000] from cfg default", combined)
	}
	first, second := got.Results[0], got.Results[1]
	if first.Content == "" || !first.Truncated {
		t.Errorf("first result content_len=%d truncated=%v, want non-empty truncated", len(first.Content), first.Truncated)
	}
	if second.Content != "" || !second.Truncated {
		t.Errorf("second result content=%q truncated=%v, want empty truncated", second.Content, second.Truncated)
	}
}

func TestAppExtractSafetyAndSchemaValidation(t *testing.T) {
	t.Parallel()
	application := newTestApp(t, loadTestConfig(t, nil), "test")

	t.Run("private URL rejected before providers", func(t *testing.T) {
		rec := doJSONRequest(t, application.Handler(), http.MethodPost, "/v1/extract", map[string]any{
			"urls": []string{"http://127.0.0.1/"},
		})
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("extract status = %d, want 400; body: %s", rec.Code, rec.Body.Bytes())
		}
		var got apiError
		decodeJSON(t, rec.Body.Bytes(), &got)
		if got.Code != "invalid_request" || got.Param != "urls" || got.Retryable {
			t.Errorf("error = %+v, want non-retryable invalid_request param urls", got)
		}
		if !strings.Contains(got.Hint, "TRELLIS_ALLOW_PRIVATE_IPS") {
			t.Errorf("hint = %q, want TRELLIS_ALLOW_PRIVATE_IPS guidance", got.Hint)
		}
	})

	t.Run("localhost map target rejected", func(t *testing.T) {
		rec := doJSONRequest(t, application.Handler(), http.MethodPost, "/v1/map", map[string]any{
			"url": "http://localhost/",
		})
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("map status = %d, want 400; body: %s", rec.Code, rec.Body.Bytes())
		}
		var got apiError
		decodeJSON(t, rec.Body.Bytes(), &got)
		if got.Code != "invalid_request" || got.Param != "url" || got.Retryable {
			t.Errorf("error = %+v, want non-retryable invalid_request param url", got)
		}
	})

	t.Run("scalar schema rejected", func(t *testing.T) {
		rec := doJSONRequest(t, application.Handler(), http.MethodPost, "/v1/extract", map[string]any{
			"urls":   []string{"https://example.com/"},
			"schema": "not-json-schema",
		})
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("extract status = %d, want 400; body: %s", rec.Code, rec.Body.Bytes())
		}
		var got apiError
		decodeJSON(t, rec.Body.Bytes(), &got)
		if got.Code != "invalid_request" || got.Param != "schema" || got.Retryable ||
			!strings.Contains(got.Message, "JSON Schema object or boolean") {
			t.Errorf("error = %+v, want non-retryable invalid_request param schema", got)
		}
	})

	t.Run("boolean schema accepted then capability gated", func(t *testing.T) {
		rec := doJSONRequest(t, application.Handler(), http.MethodPost, "/v1/extract", map[string]any{
			"urls":   []string{"https://example.com/"},
			"schema": true,
		})
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("extract status = %d, want 503; body: %s", rec.Code, rec.Body.Bytes())
		}
		var got apiError
		decodeJSON(t, rec.Body.Bytes(), &got)
		if got.Code != "no_providers" || got.Retryable || !strings.Contains(got.Hint, "firecrawl") {
			t.Errorf("error = %+v, want non-retryable no_providers with Firecrawl hint", got)
		}
	})
}

func TestAppNativeAllowedDomains(t *testing.T) {
	t.Parallel()

	t.Run("disallowed_host_blocked", func(t *testing.T) {
		pageSrv, pageHits := newLocalPageServer(t)
		cfg := loadTestConfig(t, map[string]string{
			"TRELLIS_ALLOW_PRIVATE_IPS":      "true",
			"TRELLIS_NATIVE_ALLOWED_DOMAINS": "allowed.example",
		})
		application := newTestApp(t, cfg, "test")
		rec := doJSONRequest(t, application.Handler(), http.MethodPost, "/v1/extract", map[string]any{
			"urls":        []string{pageSrv.URL + "/doc"},
			"max_chars":   1000,
			"force_fresh": true,
		})
		if rec.Code != http.StatusBadGateway {
			t.Fatalf("extract status = %d, want 502; body: %s", rec.Code, rec.Body.Bytes())
		}
		var got extract.Response
		decodeJSON(t, rec.Body.Bytes(), &got)
		if len(got.Results) != 0 || len(got.Errors) != 1 {
			t.Fatalf("extract response = %+v, want one error and no results", got)
		}
		if !strings.Contains(got.Errors[0].Error, "domain not allowed") {
			t.Errorf("extract error = %q, want domain not allowed", got.Errors[0].Error)
		}
		if pageHits.Load() != 0 {
			t.Errorf("local page hits = %d, want 0 for blocked host", pageHits.Load())
		}
	})

	t.Run("allowed_host_extracts", func(t *testing.T) {
		pageSrv, pageHits := newLocalPageServer(t)
		parsed, err := url.Parse(pageSrv.URL)
		if err != nil {
			t.Fatalf("parse page url: %v", err)
		}
		cfg := loadTestConfig(t, map[string]string{
			"TRELLIS_ALLOW_PRIVATE_IPS":      "true",
			"TRELLIS_NATIVE_ALLOWED_DOMAINS": parsed.Hostname(),
		})
		application := newTestApp(t, cfg, "test")
		rec := doJSONRequest(t, application.Handler(), http.MethodPost, "/v1/extract", map[string]any{
			"urls":        []string{pageSrv.URL + "/doc"},
			"max_chars":   1000,
			"force_fresh": true,
		})
		if rec.Code != http.StatusOK {
			t.Fatalf("extract status = %d, want 200; body: %s", rec.Code, rec.Body.Bytes())
		}
		var got extract.Response
		decodeJSON(t, rec.Body.Bytes(), &got)
		if len(got.Errors) != 0 || len(got.Results) != 1 {
			t.Fatalf("extract response = %+v, want one result", got)
		}
		if got.Results[0].Provider != "native" || !strings.Contains(got.Results[0].Content, "local page content") {
			t.Errorf("extract result = %+v, want native local page content", got.Results[0])
		}
		if pageHits.Load() != 1 {
			t.Errorf("local page hits = %d, want 1", pageHits.Load())
		}
	})
}

func TestAppResearchSynthesisUnavailable(t *testing.T) {
	t.Parallel()

	t.Run("synthesize_true_returns_503_configuration_unavailable", func(t *testing.T) {
		pageSrv, _ := newLocalPageServer(t)
		tavily := newMockUpstream(t, tavilyHandler(pageSrv.URL+"/doc"))
		cfg := loadTestConfig(t, map[string]string{
			"TRELLIS_TAVILY_API_KEY":    "tav-key-1",
			"TRELLIS_TAVILY_BASE_URL":   tavily.URL,
			"TRELLIS_ALLOW_PRIVATE_IPS": "true",
		})
		application := newTestApp(t, cfg, "test")
		rec := doJSONRequest(t, application.Handler(), http.MethodPost, "/v1/research", map[string]any{
			"query":        "research synthesis",
			"scrape_top_n": 1,
			"synthesize":   true,
		})
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("research status = %d, want 503; body: %s", rec.Code, rec.Body.Bytes())
		}
		var got apiError
		decodeJSON(t, rec.Body.Bytes(), &got)
		if got.Error != "synthesis_unavailable" || got.Code != "synthesis_unavailable" ||
			got.Status != http.StatusServiceUnavailable || got.Retryable {
			t.Errorf("typed error = %+v, want non-retryable synthesis_unavailable 503", got)
		}
		if !strings.Contains(got.Message, "research synthesis unavailable") ||
			!strings.Contains(got.Message, "configuration") && !strings.Contains(got.Message, "not configured") {
			t.Errorf("error message = %q, want unavailable/configuration guidance", got.Message)
		}
		if got.Hint != "research synthesis is not configured; set synthesize=false" {
			t.Errorf("hint = %q, want configuration unavailable guidance", got.Hint)
		}
		if strings.Contains(got.Message, "xAI") || strings.Contains(got.Hint, "XAI") {
			t.Errorf("synthesis error still references removed xAI: message=%q hint=%q", got.Message, got.Hint)
		}
	})

	t.Run("all_search_providers_failed_returns_typed_502", func(t *testing.T) {
		tavily := newMockUpstream(t, tavilyHandler("https://shared.example/article"))
		tavily.setFailStatus(http.StatusInternalServerError)
		cfg := loadTestConfig(t, map[string]string{
			"TRELLIS_TAVILY_API_KEY":  "tav-key-1",
			"TRELLIS_TAVILY_BASE_URL": tavily.URL,
		})
		application := newTestApp(t, cfg, "test")
		rec := doJSONRequest(t, application.Handler(), http.MethodPost, "/v1/research", map[string]any{
			"query": "all providers fail research",
		})
		if rec.Code != http.StatusBadGateway {
			t.Fatalf("research status = %d, want 502; body: %s", rec.Code, rec.Body.Bytes())
		}
		var got apiError
		decodeJSON(t, rec.Body.Bytes(), &got)
		if got.Error != "provider_error" || got.Code != "provider_error" || got.Status != http.StatusBadGateway ||
			!strings.Contains(got.Message, "all search providers failed") {
			t.Errorf("research error = %+v, want typed provider_error status 502 all providers failed", got)
		}
		if mockCalls := tavily.callCount(); mockCalls != 1 {
			t.Errorf("tavily upstream calls = %d, want 1", mockCalls)
		}
	})
}

func TestAppMaxStrategyEndToEnd(t *testing.T) {
	t.Parallel()
	pageSrv, pageHits := newLocalPageServer(t)
	sharedURL := pageSrv.URL + "/shared"
	tavilyOnlyURL := pageSrv.URL + "/tavily-only"
	firecrawlOnlyURL := pageSrv.URL + "/firecrawl-only"

	tavilyMock := newMockUpstream(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		if r.Method != http.MethodPost || r.URL.Path != "/search" {
			http.NotFound(w, r)
			return
		}
		if auth := r.Header.Get("Authorization"); !strings.HasPrefix(auth, "Bearer ") ||
			strings.TrimSpace(strings.TrimPrefix(auth, "Bearer ")) == "" {
			http.Error(w, "missing bearer token", http.StatusUnauthorized)
			return
		}
		var req struct {
			APIKey               string `json:"api_key"`
			Query                string `json:"query"`
			IncludePublishedDate bool   `json:"include_published_date"`
		}
		if err := json.Unmarshal(body, &req); err != nil || req.APIKey != "" || req.Query == "" ||
			!req.IncludePublishedDate {
			http.Error(w, "bad tavily request", http.StatusBadRequest)
			return
		}
		writeMockJSON(w, map[string]any{
			"results": []map[string]any{
				{"title": "Shared Max Article", "url": sharedURL, "content": "shared snippet from tavily", "score": 0.9},
				{"title": "Tavily Only Max", "url": tavilyOnlyURL, "content": "tavily only content", "score": 0.5},
			},
		})
	})
	firecrawlMock := newMockUpstream(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		if r.Method != http.MethodPost || r.URL.Path != "/v2/search" {
			http.NotFound(w, r)
			return
		}
		if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
			http.Error(w, "missing bearer token", http.StatusUnauthorized)
			return
		}
		var req struct {
			Query          string   `json:"query"`
			Sources        []string `json:"sources"`
			Categories     []string `json:"categories"`
			IncludeDomains []string `json:"includeDomains"`
			ExcludeDomains []string `json:"excludeDomains"`
		}
		if err := json.Unmarshal(body, &req); err != nil || req.Query == "" {
			http.Error(w, "bad firecrawl request", http.StatusBadRequest)
			return
		}
		writeMockJSON(w, map[string]any{
			"data": map[string]any{
				"web": []map[string]any{
					{"title": "Shared Max Article", "url": sharedURL, "description": "shared snippet from firecrawl", "markdown": "firecrawl shared markdown"},
					{"title": "Firecrawl Only Max", "url": firecrawlOnlyURL, "description": "firecrawl only snippet", "markdown": "firecrawl only markdown"},
				},
				"news": []any{},
			},
		})
	})

	cfg := loadTestConfig(t, map[string]string{
		"TRELLIS_TAVILY_API_KEY":     "tav-key-1",
		"TRELLIS_TAVILY_BASE_URL":    tavilyMock.URL,
		"TRELLIS_FIRECRAWL_API_KEY":  "fc-key-1",
		"TRELLIS_FIRECRAWL_BASE_URL": firecrawlMock.URL,
		"TRELLIS_ALLOW_PRIVATE_IPS":  "true",
	})
	application := newTestApp(t, cfg, "test")
	rec := doJSONRequest(t, application.Handler(), http.MethodPost, "/v1/search", map[string]any{
		"query":    "golang max",
		"strategy": "max",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("search status = %d, want 200; body: %s", rec.Code, rec.Body.Bytes())
	}
	var got search.Response
	decodeJSON(t, rec.Body.Bytes(), &got)
	if got.ProviderUsed != "max(firecrawl+tavily)" {
		t.Errorf("provider_used = %q, want max(firecrawl+tavily)", got.ProviderUsed)
	}
	if got.RouteDebug == nil || got.RouteDebug.Strategy != "max" {
		t.Errorf("route_debug = %+v, want strategy max", got.RouteDebug)
	}
	shared := findResultByURL(t, got.Results, sharedURL)
	if shared.Corroboration != 2 || !reflect.DeepEqual(shared.CorroboratedBy, []string{"firecrawl", "tavily"}) {
		t.Errorf("shared result corroboration = %d by %v, want 2 by [firecrawl tavily]", shared.Corroboration, shared.CorroboratedBy)
	}
	if !strings.Contains(shared.Content, "This is local page content served over HTTP") {
		t.Errorf("shared result content = %q, want scraped local page content", shared.Content)
	}
	if pageHits.Load() == 0 {
		t.Error("local page hits = 0, want content scrape during max strategy")
	}
	if gotCount := len(callsForPath(tavilyMock.recordedCalls(), "/search")); gotCount != 1 {
		t.Errorf("tavily /search calls = %d, want 1", gotCount)
	}
	if gotCount := len(callsForPath(firecrawlMock.recordedCalls(), "/v2/search")); gotCount != 1 {
		t.Errorf("firecrawl /v2/search calls = %d, want 1", gotCount)
	}
}

func TestAppMCPRejectsInvalidOrigin(t *testing.T) {
	t.Parallel()
	cfg := loadTestConfig(t, nil)
	application := newTestApp(t, cfg, "origin-test")
	handler := application.Handler()

	for _, origin := range []string{"https://evil.example", "null"} {
		rec := doJSONRequestWithHeaders(t, handler, http.MethodPost, "/mcp", map[string]any{}, map[string]string{
			"Origin": origin,
		})
		if rec.Code != http.StatusForbidden {
			t.Errorf("POST /mcp with Origin %q status = %d, want 403; body: %s", origin, rec.Code, rec.Body.Bytes())
		}
	}
}

type appLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *appLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *appLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestAppDiscardCorruptProviderState(t *testing.T) {
	t.Parallel()
	dbPath := filepath.Join(t.TempDir(), "trellis.db")
	withStore(t, dbPath, func(st *store.Store) {
		if err := st.SaveProviderStates([]store.ProviderState{
			{Provider: "tavily", HealthJSON: "{not-json", BreakerJSON: "{broken", UpdatedAt: time.Now()},
			{Provider: "firecrawl", HealthJSON: "not-json", UpdatedAt: time.Now()},
		}); err != nil {
			t.Fatalf("SaveProviderStates: %v", err)
		}
	})
	cfg := loadTestConfig(t, map[string]string{
		"TRELLIS_DB_PATH":        dbPath,
		"TRELLIS_TAVILY_API_KEY": "tav-key-corrupt-state",
	})
	var logs appLogBuffer
	logger := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	application, err := New(cfg, "test", logger)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() {
		if err := application.Close(); err != nil {
			t.Errorf("App.Close: %v", err)
		}
	})
	text := logs.String()
	if got := strings.Count(text, "discard corrupt provider health state"); got != 2 {
		t.Errorf("corrupt health warnings = %d, want 2; logs:\n%s", got, text)
	}
	if got := strings.Count(text, "discard corrupt provider breaker state"); got != 1 {
		t.Errorf("corrupt breaker warnings = %d, want 1; logs:\n%s", got, text)
	}
	for _, want := range []string{"provider=tavily", "provider=firecrawl"} {
		if !strings.Contains(text, want) {
			t.Errorf("logs missing %q:\n%s", want, text)
		}
	}
	status := findHealthStatus(t, application.Health(context.Background()), "tavily")
	if status.Status != provider.HealthOK {
		t.Errorf("tavily status = %q, want %q after discarding corrupt health state", status.Status, provider.HealthOK)
	}
	if status.CircuitState == "open" {
		t.Errorf("tavily circuit_state = %q, want non-open after discarding corrupt breaker state", status.CircuitState)
	}
}

func TestAppMCPLoggerWiring(t *testing.T) {
	t.Parallel()
	tavily := newMockUpstream(t, tavilyHandler("https://shared.example/article"))
	tavily.setFailStatus(http.StatusInternalServerError)
	cfg := loadTestConfig(t, map[string]string{
		"TRELLIS_DB_PATH":         filepath.Join(t.TempDir(), "trellis.db"),
		"TRELLIS_TAVILY_API_KEY":  "tav-key-mcp-log",
		"TRELLIS_TAVILY_BASE_URL": tavily.URL,
	})
	var logs appLogBuffer
	logger := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	application, err := New(cfg, "mcp-log-test", logger)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() {
		if err := application.Close(); err != nil {
			t.Errorf("App.Close: %v", err)
		}
	})
	httpSrv := httptest.NewServer(application.Handler())
	t.Cleanup(httpSrv.Close)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	client := sdk.NewClient(&sdk.Implementation{Name: "trellis-app-test", Version: "1.0.0"}, nil)
	session, err := client.Connect(ctx, &sdk.StreamableClientTransport{
		Endpoint:             httpSrv.URL + "/mcp",
		DisableStandaloneSSE: true,
	}, nil)
	if err != nil {
		t.Fatalf("MCP HTTP connect: %v", err)
	}
	t.Cleanup(func() { _ = session.Close() })

	res, err := session.CallTool(ctx, &sdk.CallToolParams{
		Name: "search",
		Arguments: map[string]any{
			"query":    "mcp logger wiring",
			"provider": "tavily",
			"strategy": "fast",
		},
	})
	if err != nil {
		t.Fatalf("CallTool: %v", err)
	}
	if !res.IsError {
		t.Fatalf(" IsError = false, want provider failure")
	}
	text := logs.String()
	for _, want := range []string{"MCP tool failed", "tool=search", "error_code=provider_error", "search provider attempt failed"} {
		if !strings.Contains(text, want) {
			t.Errorf("app logs missing %q:\n%s", want, text)
		}
	}
}

type adminKeyEnvelope struct {
	Key admin.KeyView `json:"key"`
}

type adminTokenEnvelope struct {
	Token admin.TokenView `json:"token"`
}

func containsName(names []string, want string) bool {
	for _, name := range names {
		if name == want {
			return true
		}
	}
	return false
}

func TestAppRuntimeKeyAddEnablesProvider(t *testing.T) {
	t.Parallel()
	mock := newMockUpstream(t, tavilyHandler("https://shared.example/article"))
	cfg := loadTestConfig(t, map[string]string{
		"TRELLIS_TAVILY_BASE_URL": mock.URL,
	})
	application := newTestApp(t, cfg, "test")
	handler := application.Handler()
	adminToken, err := application.store.CreateTokenWithRole("admin", store.TokenRoleAdmin, 0, 0)
	if err != nil {
		t.Fatalf("CreateTokenWithRole: %v", err)
	}
	authHeaders := map[string]string{"Authorization": "Bearer " + adminToken.Token}

	status := findHealthStatus(t, fetchHealth(t, handler).Providers, "tavily")
	if status.Configured || status.Status != provider.HealthNotConfigured {
		t.Fatalf("initial tavily health = %+v, want unconfigured not_configured", status)
	}
	if containsName(application.SearchProviderNames(), "tavily") {
		t.Fatalf("SearchProviderNames = %v, want tavily excluded before key add", application.SearchProviderNames())
	}
	rec := doJSONRequest(t, handler, http.MethodPost, "/v1/search", map[string]any{"query": "golang"})
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("auto search before key add status = %d, want 503; body: %s", rec.Code, rec.Body.Bytes())
	}

	rec = doJSONRequestWithHeaders(t, handler, http.MethodPost, "/v1/keys", map[string]any{
		"provider": "tavily",
		"key":      "tvly-runtime-123456",
		"label":    "runtime",
	}, authHeaders)
	if rec.Code != http.StatusCreated {
		t.Fatalf("add key status = %d, want 201; body: %s", rec.Code, rec.Body.Bytes())
	}
	if strings.Contains(rec.Body.String(), "tvly-runtime-123456") {
		t.Fatalf("add key response leaked raw key: %s", rec.Body.Bytes())
	}
	var created adminKeyEnvelope
	decodeJSON(t, rec.Body.Bytes(), &created)
	keyView := created.Key
	if keyView.ID <= 0 || keyView.Provider != "tavily" || keyView.Label != "runtime" ||
		!keyView.Active || keyView.Source != "managed" || keyView.Masked == "" {
		t.Fatalf("created key view = %+v, want active managed tavily key with mask", keyView)
	}

	status = findHealthStatus(t, fetchHealth(t, handler).Providers, "tavily")
	if !status.Configured || status.Status != provider.HealthOK || status.AvailableKeys != 1 {
		t.Fatalf("tavily health after key add = %+v, want configured ok available_keys=1", status)
	}
	if !containsName(application.SearchProviderNames(), "tavily") {
		t.Fatalf("SearchProviderNames = %v, want tavily included after key add", application.SearchProviderNames())
	}

	rec = doJSONRequest(t, handler, http.MethodPost, "/v1/search", map[string]any{
		"query":    "golang",
		"provider": "tavily",
		"strategy": "fast",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("search status = %d, want 200; body: %s", rec.Code, rec.Body.Bytes())
	}
	var searchResp search.Response
	decodeJSON(t, rec.Body.Bytes(), &searchResp)
	if searchResp.ProviderUsed != "tavily" || len(searchResp.Results) != 2 {
		t.Fatalf("search response provider_used=%q results=%d, want tavily 2 results", searchResp.ProviderUsed, len(searchResp.Results))
	}
	calls := mock.recordedCalls()
	if len(calls) != 1 {
		t.Fatalf("upstream calls = %d, want 1", len(calls))
	}
	if got := calls[0].Header.Get("Authorization"); got != "Bearer tvly-runtime-123456" {
		t.Errorf("upstream Authorization = %q, want runtime key", got)
	}

	keyPath := fmt.Sprintf("/v1/keys/%d", keyView.ID)
	rec = doJSONRequestWithHeaders(t, handler, http.MethodPatch, keyPath, map[string]any{"active": false}, authHeaders)
	if rec.Code != http.StatusOK {
		t.Fatalf("disable key status = %d, want 200; body: %s", rec.Code, rec.Body.Bytes())
	}
	var patched adminKeyEnvelope
	decodeJSON(t, rec.Body.Bytes(), &patched)
	if patched.Key.Active {
		t.Fatalf("disabled key view active = true, want false")
	}

	status = findHealthStatus(t, fetchHealth(t, handler).Providers, "tavily")
	if !status.Configured || status.Status != provider.HealthNoHealthyKeys || status.AvailableKeys != 0 {
		t.Fatalf("tavily health after disable = %+v, want configured no_healthy_keys available_keys=0", status)
	}
	rec = doJSONRequest(t, handler, http.MethodPost, "/v1/search", map[string]any{
		"query":       "golang",
		"provider":    "tavily",
		"strategy":    "fast",
		"force_fresh": true,
	})
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("explicit disabled-key search status = %d, want 502; body: %s", rec.Code, rec.Body.Bytes())
	}
	var gotErr apiError
	decodeJSON(t, rec.Body.Bytes(), &gotErr)
	if gotErr.Error != "provider_error" || gotErr.Code != "provider_error" ||
		len(gotErr.ProviderErrors) != 1 ||
		gotErr.ProviderErrors[0].Provider != "tavily" ||
		gotErr.ProviderErrors[0].Code != provider.ErrorCodeNotConfigured {
		t.Fatalf("disabled-key search error = %+v, want provider_error with tavily not_configured", gotErr)
	}
	if mock.callCount() != 1 {
		t.Errorf("upstream calls = %d, want 1 without calling upstream for disabled key", mock.callCount())
	}

	rec = doJSONRequestWithHeaders(t, handler, http.MethodDelete, keyPath, nil, authHeaders)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("delete key status = %d, want 204; body: %s", rec.Code, rec.Body.Bytes())
	}
	if rec.Body.Len() != 0 {
		t.Errorf("delete key body length = %d, want empty", rec.Body.Len())
	}
	status = findHealthStatus(t, fetchHealth(t, handler).Providers, "tavily")
	if status.Configured || status.Status != provider.HealthNotConfigured {
		t.Fatalf("tavily health after delete = %+v, want unconfigured not_configured", status)
	}
	if containsName(application.SearchProviderNames(), "tavily") {
		t.Fatalf("SearchProviderNames = %v, want tavily excluded after key delete", application.SearchProviderNames())
	}
	rec = doJSONRequest(t, handler, http.MethodPost, "/v1/search", map[string]any{"query": "golang"})
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("auto search after key delete status = %d, want 503; body: %s", rec.Code, rec.Body.Bytes())
	}
}

func TestAppRuntimeExtractKeyActivation(t *testing.T) {
	t.Parallel()
	mock := newMockUpstream(t, firecrawlHandler("https://shared.example/article", fallbackScrapeTitle, fallbackScrapeMarkdown))
	cfg := loadTestConfig(t, map[string]string{
		"TRELLIS_FIRECRAWL_BASE_URL": mock.URL,
	})
	application := newTestApp(t, cfg, "test")
	handler := application.Handler()
	adminToken, err := application.store.CreateTokenWithRole("admin", store.TokenRoleAdmin, 0, 0)
	if err != nil {
		t.Fatalf("CreateTokenWithRole: %v", err)
	}
	authHeaders := map[string]string{"Authorization": "Bearer " + adminToken.Token}

	if got := application.ExtractProviderNames(); !reflect.DeepEqual(got, []string{"native"}) {
		t.Fatalf("ExtractProviderNames = %v, want [native] before key add", got)
	}
	status := findHealthStatus(t, fetchHealth(t, handler).Providers, "firecrawl")
	if status.Configured || status.Status != provider.HealthNotConfigured {
		t.Fatalf("initial firecrawl health = %+v, want unconfigured not_configured", status)
	}

	rec := doJSONRequestWithHeaders(t, handler, http.MethodPost, "/v1/keys", map[string]any{
		"provider": "firecrawl",
		"key":      "fc-runtime-key-123456",
		"label":    "runtime",
	}, authHeaders)
	if rec.Code != http.StatusCreated {
		t.Fatalf("add firecrawl key status = %d, want 201; body: %s", rec.Code, rec.Body.Bytes())
	}
	status = findHealthStatus(t, fetchHealth(t, handler).Providers, "firecrawl")
	if !status.Configured || status.Status != provider.HealthOK || status.AvailableKeys != 1 {
		t.Fatalf("firecrawl health after key add = %+v, want configured ok available_keys=1", status)
	}
	if got := application.ExtractProviderNames(); !reflect.DeepEqual(got, []string{"firecrawl", "native"}) {
		t.Fatalf("ExtractProviderNames = %v, want [firecrawl native] after key add", got)
	}

	rec = doJSONRequest(t, handler, http.MethodPost, "/v1/extract", map[string]any{
		"urls":      []string{"https://example.com/article"},
		"provider":  "firecrawl",
		"max_chars": 1000,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("extract status = %d, want 200; body: %s", rec.Code, rec.Body.Bytes())
	}
	var got extract.Response
	decodeJSON(t, rec.Body.Bytes(), &got)
	if len(got.Errors) != 0 || len(got.Results) != 1 {
		t.Fatalf("extract response = %+v, want one successful result", got)
	}
	res := got.Results[0]
	if res.Provider != "firecrawl" || res.Title != fallbackScrapeTitle ||
		!strings.Contains(res.Content, "fallback scraped content from Firecrawl") {
		t.Errorf("extract result = %+v, want firecrawl scraped content", res)
	}
	if calls := callsForPath(mock.recordedCalls(), "/v2/scrape"); len(calls) != 1 {
		t.Errorf("firecrawl /v2/scrape calls = %d, want 1", len(calls))
	}
}

func TestAppEnvSourcedKeyDeleteBlockedDisablePersists(t *testing.T) {
	t.Parallel()
	dbPath := filepath.Join(t.TempDir(), "trellis.db")
	mock := newMockUpstream(t, tavilyHandler("https://shared.example/article"))
	cfg := loadTestConfig(t, map[string]string{
		"TRELLIS_DB_PATH":         dbPath,
		"TRELLIS_TAVILY_API_KEY":  "env-key-123456",
		"TRELLIS_TAVILY_BASE_URL": mock.URL,
	})
	application, closeApp := openApp(t, cfg, "test")
	handler := application.Handler()
	adminToken, err := application.store.CreateTokenWithRole("admin", store.TokenRoleAdmin, 0, 0)
	if err != nil {
		t.Fatalf("CreateTokenWithRole: %v", err)
	}
	authHeaders := map[string]string{"Authorization": "Bearer " + adminToken.Token}

	rec := doJSONRequestWithHeaders(t, handler, http.MethodGet, "/v1/keys", nil, authHeaders)
	if rec.Code != http.StatusOK {
		t.Fatalf("list keys status = %d, want 200; body: %s", rec.Code, rec.Body.Bytes())
	}
	if strings.Contains(rec.Body.String(), "env-key-123456") {
		t.Fatalf("list keys leaked raw env key: %s", rec.Body.Bytes())
	}
	var list admin.KeyList
	decodeJSON(t, rec.Body.Bytes(), &list)
	if len(list.Keys) != 1 {
		t.Fatalf("keys = %+v, want one env key", list.Keys)
	}
	keyView := list.Keys[0]
	if keyView.Provider != "tavily" || keyView.Source != "env" || !keyView.Active || keyView.Masked == "" {
		t.Fatalf("env key view = %+v, want active tavily env key", keyView)
	}
	wantProviders := []string{"epochal", "exa", "firecrawl", "parallel", "tavily", "you", "jina"}
	gotProviders := make([]string, 0, len(list.Providers))
	for _, opt := range list.Providers {
		gotProviders = append(gotProviders, opt.Name)
		if opt.Name == "tavily" {
			wantVars := []string{"TRELLIS_TAVILY_API_KEY", "TRELLIS_TAVILY_API_KEYS"}
			if !reflect.DeepEqual(opt.EnvVars, wantVars) {
				t.Errorf("tavily env vars = %v, want %v", opt.EnvVars, wantVars)
			}
		}
	}
	if !reflect.DeepEqual(gotProviders, wantProviders) {
		t.Errorf("provider metadata order = %v, want %v", gotProviders, wantProviders)
	}

	keyPath := fmt.Sprintf("/v1/keys/%d", keyView.ID)
	rec = doJSONRequestWithHeaders(t, handler, http.MethodDelete, keyPath, nil, authHeaders)
	if rec.Code != http.StatusConflict {
		t.Fatalf("delete env key status = %d, want 409; body: %s", rec.Code, rec.Body.Bytes())
	}
	var gotErr apiError
	decodeJSON(t, rec.Body.Bytes(), &gotErr)
	if gotErr.Error != "env_managed_key" || gotErr.Code != "env_managed_key" || gotErr.Status != http.StatusConflict {
		t.Fatalf("delete env key error = %+v, want env_managed_key 409", gotErr)
	}

	rec = doJSONRequestWithHeaders(t, handler, http.MethodPatch, keyPath, map[string]any{"active": false}, authHeaders)
	if rec.Code != http.StatusOK {
		t.Fatalf("disable env key status = %d, want 200; body: %s", rec.Code, rec.Body.Bytes())
	}
	closeApp()

	reopened, closeReopened := openApp(t, cfg, "test")
	status := findHealthStatus(t, reopened.Health(context.Background()), "tavily")
	if !status.Configured || status.Status != provider.HealthNoHealthyKeys || status.AvailableKeys != 0 {
		t.Fatalf("tavily health after reopen = %+v, want configured no_healthy_keys available_keys=0", status)
	}
	rec = doJSONRequestWithHeaders(t, reopened.Handler(), http.MethodGet, "/v1/keys", nil, authHeaders)
	if rec.Code != http.StatusOK {
		t.Fatalf("list keys after reopen status = %d, want 200; body: %s", rec.Code, rec.Body.Bytes())
	}
	var reopenedList admin.KeyList
	decodeJSON(t, rec.Body.Bytes(), &reopenedList)
	if len(reopenedList.Keys) != 1 {
		t.Fatalf("reopened keys = %+v, want one key", reopenedList.Keys)
	}
	if reopenedList.Keys[0].Active || reopenedList.Keys[0].Source != "env" {
		t.Fatalf("reopened key = %+v, want inactive env key preserved", reopenedList.Keys[0])
	}
	closeReopened()

	cfgNoEnv := loadTestConfig(t, map[string]string{
		"TRELLIS_DB_PATH":         dbPath,
		"TRELLIS_TAVILY_BASE_URL": mock.URL,
	})
	withoutEnv := newTestApp(t, cfgNoEnv, "test")
	rec = doJSONRequestWithHeaders(t, withoutEnv.Handler(), http.MethodGet, "/v1/keys", nil, authHeaders)
	if rec.Code != http.StatusOK {
		t.Fatalf("list keys without env status = %d, want 200; body: %s", rec.Code, rec.Body.Bytes())
	}
	var managedList admin.KeyList
	decodeJSON(t, rec.Body.Bytes(), &managedList)
	if len(managedList.Keys) != 1 || managedList.Keys[0].Source != "managed" || managedList.Keys[0].Active {
		t.Fatalf("keys without env = %+v, want single inactive managed key", managedList.Keys)
	}
}

func TestAppJinaKeylessDynamicKeyState(t *testing.T) {
	t.Parallel()
	cfg := loadTestConfig(t, map[string]string{"TRELLIS_JINA_KEYLESS": "true"})
	application := newTestApp(t, cfg, "test")
	handler := application.Handler()
	adminToken, err := application.store.CreateTokenWithRole("admin", store.TokenRoleAdmin, 0, 0)
	if err != nil {
		t.Fatalf("CreateTokenWithRole: %v", err)
	}
	authHeaders := map[string]string{"Authorization": "Bearer " + adminToken.Token}

	status := findHealthStatus(t, fetchHealth(t, handler).Providers, "jina")
	if !status.Configured || status.Status != provider.HealthOK || status.AvailableKeys != 0 {
		t.Fatalf("initial jina health = %+v, want configured ok available_keys=0", status)
	}

	rec := doJSONRequestWithHeaders(t, handler, http.MethodPost, "/v1/keys", map[string]any{
		"provider": "jina",
		"key":      "jina-runtime-key-1234",
		"label":    "runtime",
	}, authHeaders)
	if rec.Code != http.StatusCreated {
		t.Fatalf("add jina key status = %d, want 201; body: %s", rec.Code, rec.Body.Bytes())
	}
	var created adminKeyEnvelope
	decodeJSON(t, rec.Body.Bytes(), &created)
	if created.Key.ID <= 0 {
		t.Fatalf("created jina key view = %+v, want positive id", created.Key)
	}
	status = findHealthStatus(t, fetchHealth(t, handler).Providers, "jina")
	if !status.Configured || status.Status != provider.HealthOK || status.AvailableKeys != 1 {
		t.Fatalf("jina health after add = %+v, want configured ok available_keys=1", status)
	}

	keyPath := fmt.Sprintf("/v1/keys/%d", created.Key.ID)
	rec = doJSONRequestWithHeaders(t, handler, http.MethodPatch, keyPath, map[string]any{"active": false}, authHeaders)
	if rec.Code != http.StatusOK {
		t.Fatalf("disable jina key status = %d, want 200; body: %s", rec.Code, rec.Body.Bytes())
	}
	status = findHealthStatus(t, fetchHealth(t, handler).Providers, "jina")
	if !status.Configured || status.Status != provider.HealthOK || status.AvailableKeys != 0 {
		t.Fatalf("jina health after disable = %+v, want configured ok available_keys=0", status)
	}

	rec = doJSONRequestWithHeaders(t, handler, http.MethodDelete, keyPath, nil, authHeaders)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("delete jina key status = %d, want 204; body: %s", rec.Code, rec.Body.Bytes())
	}
	status = findHealthStatus(t, fetchHealth(t, handler).Providers, "jina")
	if !status.Configured || status.Status != provider.HealthOK || status.AvailableKeys != 0 {
		t.Fatalf("jina health after delete = %+v, want configured ok available_keys=0", status)
	}
}

func TestAppAdminTokenRevocationAndRole(t *testing.T) {
	t.Parallel()
	dbPath := filepath.Join(t.TempDir(), "trellis.db")
	var adminToken store.TokenRecord
	withStore(t, dbPath, func(st *store.Store) {
		var err error
		adminToken, err = st.CreateTokenWithRole("bootstrap-admin", store.TokenRoleAdmin, 0, 0)
		if err != nil {
			t.Fatalf("CreateTokenWithRole: %v", err)
		}
	})
	mock := newMockUpstream(t, tavilyHandler("https://shared.example/article"))
	cfg := loadTestConfig(t, map[string]string{
		"TRELLIS_DB_PATH":         dbPath,
		"TRELLIS_REQUIRE_AUTH":    "true",
		"TRELLIS_TAVILY_API_KEY":  "tav-key-1",
		"TRELLIS_TAVILY_BASE_URL": mock.URL,
	})
	application := newTestApp(t, cfg, "test")
	handler := application.Handler()
	adminHeaders := map[string]string{"Authorization": "Bearer " + adminToken.Token}

	rec := doJSONRequestWithHeaders(t, handler, http.MethodPost, "/v1/tokens", map[string]any{"name": "agent"}, adminHeaders)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create standard token status = %d, want 201; body: %s", rec.Code, rec.Body.Bytes())
	}
	var created admin.TokenCreateResult
	decodeJSON(t, rec.Body.Bytes(), &created)
	if created.Token == "" || created.TokenMeta.ID <= 0 || created.TokenMeta.Role != store.TokenRoleStandard || !created.TokenMeta.Active {
		t.Fatalf("created token = %+v, want active standard token", created)
	}
	stdHeaders := map[string]string{"Authorization": "Bearer " + created.Token}

	rec = doJSONRequestWithHeaders(t, handler, http.MethodPost, "/v1/search", map[string]any{
		"query":    "golang",
		"provider": "tavily",
		"strategy": "fast",
	}, stdHeaders)
	if rec.Code != http.StatusOK {
		t.Fatalf("standard token search status = %d, want 200; body: %s", rec.Code, rec.Body.Bytes())
	}
	rec = doJSONRequestWithHeaders(t, handler, http.MethodGet, "/v1/tokens", nil, stdHeaders)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("standard token list tokens status = %d, want 403; body: %s", rec.Code, rec.Body.Bytes())
	}
	var forbidden apiError
	decodeJSON(t, rec.Body.Bytes(), &forbidden)
	if forbidden.Error != "admin_required" || forbidden.Code != "admin_required" {
		t.Fatalf("standard token admin error = %+v, want admin_required", forbidden)
	}

	stdTokenPath := fmt.Sprintf("/v1/tokens/%d", created.TokenMeta.ID)
	rec = doJSONRequestWithHeaders(t, handler, http.MethodPatch, stdTokenPath, map[string]any{"active": false}, adminHeaders)
	if rec.Code != http.StatusOK {
		t.Fatalf("disable standard token status = %d, want 200; body: %s", rec.Code, rec.Body.Bytes())
	}
	var disabled adminTokenEnvelope
	decodeJSON(t, rec.Body.Bytes(), &disabled)
	if disabled.Token.Active {
		t.Fatalf("disabled token active = true, want false")
	}
	rec = doJSONRequestWithHeaders(t, handler, http.MethodPost, "/v1/search", map[string]any{
		"query":    "golang",
		"provider": "tavily",
		"strategy": "fast",
	}, stdHeaders)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("disabled token search status = %d, want 401; body: %s", rec.Code, rec.Body.Bytes())
	}
	var revoked apiError
	decodeJSON(t, rec.Body.Bytes(), &revoked)
	if revoked.Error != "unauthorized" || revoked.Code != "unauthorized" {
		t.Fatalf("revoked token error = %+v, want unauthorized", revoked)
	}

	adminPath := fmt.Sprintf("/v1/tokens/%d", adminToken.ID)
	rec = doJSONRequestWithHeaders(t, handler, http.MethodDelete, adminPath, nil, adminHeaders)
	if rec.Code != http.StatusConflict {
		t.Fatalf("delete current admin status = %d, want 409; body: %s", rec.Code, rec.Body.Bytes())
	}
	var currentErr apiError
	decodeJSON(t, rec.Body.Bytes(), &currentErr)
	if currentErr.Error != "cannot_modify_current_token" || currentErr.Code != "cannot_modify_current_token" {
		t.Fatalf("delete current admin error = %+v, want cannot_modify_current_token", currentErr)
	}

	rec = doJSONRequestWithHeaders(t, handler, http.MethodPost, "/v1/tokens", map[string]any{
		"name": "second-admin",
		"role": "admin",
	}, adminHeaders)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create second admin status = %d, want 201; body: %s", rec.Code, rec.Body.Bytes())
	}
	var secondAdmin admin.TokenCreateResult
	decodeJSON(t, rec.Body.Bytes(), &secondAdmin)
	if secondAdmin.Token == "" || secondAdmin.TokenMeta.Role != store.TokenRoleAdmin || !secondAdmin.TokenMeta.Active {
		t.Fatalf("second admin = %+v, want active admin token", secondAdmin)
	}
	secondHeaders := map[string]string{"Authorization": "Bearer " + secondAdmin.Token}

	rec = doJSONRequestWithHeaders(t, handler, http.MethodGet, "/v1/tokens", nil, secondHeaders)
	if rec.Code != http.StatusOK {
		t.Fatalf("second admin list tokens status = %d, want 200; body: %s", rec.Code, rec.Body.Bytes())
	}
	var tokenList admin.TokenList
	decodeJSON(t, rec.Body.Bytes(), &tokenList)
	if tokenList.Defaults.RPMLimit != cfg.TokenRPMLimit || tokenList.Defaults.DailyLimit != cfg.TokenDailyLimit {
		t.Errorf("token defaults = %+v, want rpm=%d daily=%d", tokenList.Defaults, cfg.TokenRPMLimit, cfg.TokenDailyLimit)
	}
	foundCurrent := false
	for _, view := range tokenList.Tokens {
		if view.ID == secondAdmin.TokenMeta.ID {
			foundCurrent = view.IsCurrent && view.Role == store.TokenRoleAdmin && view.Active
		}
		if view.ID == created.TokenMeta.ID && view.Active {
			t.Errorf("standard token view = %+v, want inactive after disable", view)
		}
	}
	if !foundCurrent {
		t.Errorf("second admin token missing or not current in list: %+v", tokenList.Tokens)
	}

	rec = doJSONRequestWithHeaders(t, handler, http.MethodDelete, adminPath, nil, secondHeaders)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("second admin delete first admin status = %d, want 204; body: %s", rec.Code, rec.Body.Bytes())
	}
	rec = doJSONRequestWithHeaders(t, handler, http.MethodGet, "/v1/tokens", nil, adminHeaders)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("deleted admin token status = %d, want 401; body: %s", rec.Code, rec.Body.Bytes())
	}
	secondPath := fmt.Sprintf("/v1/tokens/%d", secondAdmin.TokenMeta.ID)
	rec = doJSONRequestWithHeaders(t, handler, http.MethodPatch, secondPath, map[string]any{"active": false}, secondHeaders)
	if rec.Code != http.StatusConflict {
		t.Fatalf("self-disable last admin status = %d, want 409; body: %s", rec.Code, rec.Body.Bytes())
	}
	var selfErr apiError
	decodeJSON(t, rec.Body.Bytes(), &selfErr)
	if selfErr.Error != "cannot_modify_current_token" || selfErr.Code != "cannot_modify_current_token" {
		t.Fatalf("self-disable last admin error = %+v, want cannot_modify_current_token", selfErr)
	}
	rec = doJSONRequestWithHeaders(t, handler, http.MethodPost, "/v1/search", map[string]any{
		"query":    "golang",
		"provider": "tavily",
		"strategy": "fast",
	}, secondHeaders)
	if rec.Code != http.StatusOK {
		t.Fatalf("second admin search status = %d, want 200; body: %s", rec.Code, rec.Body.Bytes())
	}
}

func testEnvAdminToken(seed byte) string {
	raw := make([]byte, 32)
	for i := range raw {
		raw[i] = seed + byte(i)
	}
	return "tok-" + base64.RawURLEncoding.EncodeToString(raw)
}

func TestAppEnvAdminTokenGrantsAdminAccess(t *testing.T) {
	t.Parallel()
	token := testEnvAdminToken(7)
	cfg := loadTestConfig(t, map[string]string{
		"TRELLIS_REQUIRE_AUTH": "true",
		"TRELLIS_ADMIN_TOKEN":  token,
	})
	application := newTestApp(t, cfg, "test")
	handler := application.Handler()
	headers := map[string]string{"Authorization": "Bearer " + token}

	for _, path := range []string{"/v1/keys", "/v1/tokens"} {
		rec := doJSONRequestWithHeaders(t, handler, http.MethodGet, path, nil, headers)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s with env admin token status = %d, want 200; body: %s", path, rec.Code, rec.Body.Bytes())
		}
	}
	rec := doJSONRequestWithHeaders(t, handler, http.MethodGet, "/v1/tokens", nil, headers)
	var list admin.TokenList
	decodeJSON(t, rec.Body.Bytes(), &list)
	if len(list.Tokens) != 1 {
		t.Fatalf("ListTokens() = %+v, want one env admin token", list.Tokens)
	}
	got := list.Tokens[0]
	if got.Name != "env-admin" || got.Role != store.TokenRoleAdmin || !got.Active || got.Source != "env" {
		t.Fatalf("env admin token view = %+v", got)
	}
}

func TestAppEnvAdminReconcileKeepsManagedAdmin(t *testing.T) {
	t.Parallel()
	dbPath := filepath.Join(t.TempDir(), "trellis.db")
	firstEnv := testEnvAdminToken(1)
	secondEnv := testEnvAdminToken(2)

	cfgA := loadTestConfig(t, map[string]string{
		"TRELLIS_DB_PATH":      dbPath,
		"TRELLIS_REQUIRE_AUTH": "true",
		"TRELLIS_ADMIN_TOKEN":  firstEnv,
	})
	appA, closeA := openApp(t, cfgA, "test")
	handlerA := appA.Handler()
	createRec := doJSONRequestWithHeaders(t, handlerA, http.MethodPost, "/v1/tokens",
		map[string]any{"name": "ui-admin", "role": "admin"},
		map[string]string{"Authorization": "Bearer " + firstEnv})
	if createRec.Code != http.StatusCreated {
		t.Fatalf("POST /v1/tokens status = %d, want 201; body: %s", createRec.Code, createRec.Body.Bytes())
	}
	var created admin.TokenCreateResult
	decodeJSON(t, createRec.Body.Bytes(), &created)
	if created.Token == "" || created.TokenMeta.Role != store.TokenRoleAdmin || created.TokenMeta.Source != "managed" {
		t.Fatalf("created token = %+v, want managed admin", created)
	}
	closeA()

	cfgB := loadTestConfig(t, map[string]string{
		"TRELLIS_DB_PATH":      dbPath,
		"TRELLIS_REQUIRE_AUTH": "true",
		"TRELLIS_ADMIN_TOKEN":  secondEnv,
	})
	appB, closeB := openApp(t, cfgB, "test")
	defer closeB()
	handlerB := appB.Handler()

	managedHeaders := map[string]string{"Authorization": "Bearer " + created.Token}
	if rec := doJSONRequestWithHeaders(t, handlerB, http.MethodGet, "/v1/keys", nil, managedHeaders); rec.Code != http.StatusOK {
		t.Fatalf("GET /v1/keys with managed admin after env boot status = %d, want 200; body: %s", rec.Code, rec.Body.Bytes())
	}
	listRec := doJSONRequestWithHeaders(t, handlerB, http.MethodGet, "/v1/tokens", nil, managedHeaders)
	if listRec.Code != http.StatusOK {
		t.Fatalf("GET /v1/tokens with managed admin after env boot status = %d, want 200; body: %s", listRec.Code, listRec.Body.Bytes())
	}
	var list admin.TokenList
	decodeJSON(t, listRec.Body.Bytes(), &list)
	managed := findAppTokenView(t, list, created.TokenMeta.ID)
	if managed.Source != "managed" || !managed.Active || managed.Role != store.TokenRoleAdmin {
		t.Fatalf("managed admin after unrelated env boot = %+v, want active managed admin", managed)
	}
	activeEnv := 0
	for _, view := range list.Tokens {
		if view.Source == "env" && view.Active {
			activeEnv++
			if view.Name != "env-admin" || view.Role != store.TokenRoleAdmin {
				t.Fatalf("active env token view = %+v", view)
			}
		}
	}
	if activeEnv != 1 {
		t.Fatalf("active env admin tokens = %d, want 1 in %+v", activeEnv, list.Tokens)
	}
	oldHeaders := map[string]string{"Authorization": "Bearer " + firstEnv}
	if rec := doJSONRequestWithHeaders(t, handlerB, http.MethodGet, "/v1/keys", nil, oldHeaders); rec.Code != http.StatusUnauthorized {
		t.Fatalf("GET /v1/keys with rotated env token status = %d, want 401; body: %s", rec.Code, rec.Body.Bytes())
	}
}

func findAppTokenView(t *testing.T, list admin.TokenList, id int64) admin.TokenView {
	t.Helper()
	for _, view := range list.Tokens {
		if view.ID == id {
			return view
		}
	}
	t.Fatalf("token %d not found in %+v", id, list.Tokens)
	return admin.TokenView{}
}

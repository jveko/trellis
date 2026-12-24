package httpapi

import (
	"bytes"
	"context"
	"database/sql"
	stdjson "encoding/json"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jveko/trellis/internal/extract"
	"github.com/jveko/trellis/internal/provider"
	"github.com/jveko/trellis/internal/reqid"
	"github.com/jveko/trellis/internal/research"
	"github.com/jveko/trellis/internal/search"
	"github.com/jveko/trellis/internal/store"
	"github.com/jveko/trellis/internal/telemetry"
	"github.com/jveko/trellis/internal/tokenauth"
)

type searchFunc func(context.Context, search.Request) (*search.Response, error)

func (f searchFunc) Search(ctx context.Context, req search.Request) (*search.Response, error) {
	return f(ctx, req)
}

type extractFunc func(context.Context, extract.Request) (*extract.Response, error)

func (f extractFunc) Extract(ctx context.Context, req extract.Request) (*extract.Response, error) {
	return f(ctx, req)
}

type mapFunc func(context.Context, extract.MapRequest) (*extract.MapResponse, error)

func (f mapFunc) Map(ctx context.Context, req extract.MapRequest) (*extract.MapResponse, error) {
	return f(ctx, req)
}

type researchFunc func(context.Context, research.Request) (*research.Response, error)

func (f researchFunc) Research(ctx context.Context, req research.Request) (*research.Response, error) {
	return f(ctx, req)
}

type researchExtractFunc func(context.Context, string, extract.ExtractOptions) (provider.ExtractResult, error)

func (f researchExtractFunc) ExtractOne(ctx context.Context, url string, opts extract.ExtractOptions) (provider.ExtractResult, error) {
	return f(ctx, url, opts)
}

type routeExplainerFunc func(context.Context, search.Request) (*search.RouteExplanation, error)

func (f routeExplainerFunc) Explain(ctx context.Context, req search.Request) (*search.RouteExplanation, error) {
	return f(ctx, req)
}

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func captureLogs() (*slog.Logger, *bytes.Buffer) {
	var buf bytes.Buffer
	return slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})), &buf
}

type capturedLogRecord struct {
	Level                string  `json:"level"`
	Msg                  string  `json:"msg"`
	RequestID            string  `json:"request_id"`
	Method               string  `json:"method"`
	Path                 string  `json:"path"`
	Status               int     `json:"status"`
	LatencyMS            float64 `json:"latency_ms"`
	TokenID              int64   `json:"token_id"`
	ErrorCode            string  `json:"error_code"`
	Error                string  `json:"error"`
	ProviderUsed         string  `json:"provider_used"`
	ProviderErrors       int     `json:"provider_errors"`
	ProviderErrorDetails string  `json:"provider_error_details"`
	Panic                string  `json:"panic"`
	Stack                string  `json:"stack"`
}

func readLogRecords(t *testing.T, buf *bytes.Buffer) []capturedLogRecord {
	t.Helper()
	raw := strings.TrimSpace(buf.String())
	if raw == "" {
		return nil
	}
	lines := strings.Split(raw, "\n")
	out := make([]capturedLogRecord, 0, len(lines))
	for _, line := range lines {
		var rec capturedLogRecord
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("decode log record %q: %v", line, err)
		}
		out = append(out, rec)
	}
	return out
}

type errorBody struct {
	Error             string                 `json:"error"`
	Code              string                 `json:"code"`
	Message           string                 `json:"message"`
	Status            int                    `json:"status"`
	Retryable         bool                   `json:"retryable"`
	RetryAfterSeconds int                    `json:"retry_after_seconds"`
	Hint              string                 `json:"hint"`
	Param             string                 `json:"param"`
	RequestID         string                 `json:"request_id"`
	ProviderErrors    []search.ProviderError `json:"provider_errors"`
}

type wrappedTestError struct {
	prefix string
	err    error
}

func (e wrappedTestError) Error() string { return e.prefix + ": " + e.err.Error() }
func (e wrappedTestError) Unwrap() error { return e.err }

func decodeBody(t *testing.T, body []byte, dst any) {
	t.Helper()
	if err := json.Unmarshal(body, dst); err != nil {
		t.Fatalf("decode JSON %q: %v", body, err)
	}
}

func assertJSONResponse(t *testing.T, rec *httptest.ResponseRecorder, wantStatus int) {
	t.Helper()
	if rec.Code != wantStatus {
		t.Fatalf("status = %d, want %d; body: %s", rec.Code, wantStatus, rec.Body.Bytes())
	}
	if got := rec.Header().Get("Content-Type"); got != "application/json; charset=utf-8" {
		t.Errorf("Content-Type = %q, want %q", got, "application/json; charset=utf-8")
	}
	wantLen := strconv.Itoa(rec.Body.Len())
	if got := rec.Header().Get("Content-Length"); got != wantLen {
		t.Errorf("Content-Length = %q, body length = %d", got, rec.Body.Len())
	}
}

func serve(t *testing.T, handler http.Handler, method, target string, body io.Reader) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, target, body)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

func assertErrorResponse(t *testing.T, rec *httptest.ResponseRecorder, wantStatus int, wantCode string) errorBody {
	t.Helper()
	assertJSONResponse(t, rec, wantStatus)
	var eb errorBody
	decodeBody(t, rec.Body.Bytes(), &eb)
	if eb.Error != wantCode {
		t.Fatalf("error code = %q, want %q; body: %s", eb.Error, wantCode, rec.Body.Bytes())
	}
	if eb.Code != wantCode {
		t.Fatalf("typed code = %q, want %q; body: %s", eb.Code, wantCode, rec.Body.Bytes())
	}
	if eb.Status != wantStatus {
		t.Fatalf("typed status = %d, want %d; body: %s", eb.Status, wantStatus, rec.Body.Bytes())
	}
	if eb.Message == "" {
		t.Fatalf("error message is empty; body: %s", rec.Body.Bytes())
	}
	return eb
}

func assertNoRawControlChars(t *testing.T, data []byte) {
	t.Helper()
	for i, b := range data {
		if b < 0x20 {
			t.Fatalf("JSON contains raw control byte 0x%02x at offset %d: %q", b, i, data)
		}
	}
}

func assertSemanticEqualJSON(t *testing.T, got, want []byte) {
	t.Helper()
	var gotVal, wantVal any
	decodeBody(t, got, &gotVal)
	decodeBody(t, want, &wantVal)
	if !reflect.DeepEqual(gotVal, wantVal) {
		t.Fatalf("JSON mismatch:\n got: %s\nwant: %s", got, want)
	}
}

func TestHealthzAndLive(t *testing.T) {
	t.Parallel()
	srv := New(Options{})

	for _, path := range []string{"/healthz", "/live"} {
		for _, method := range []string{http.MethodGet, http.MethodHead} {
			t.Run(path+"_"+method, func(t *testing.T) {
				rec := serve(t, srv, method, path, nil)
				assertJSONResponse(t, rec, http.StatusOK)
				var got struct {
					Status string `json:"status"`
				}
				decodeBody(t, rec.Body.Bytes(), &got)
				if got.Status != "ok" {
					t.Fatalf("status = %q, want %q", got.Status, "ok")
				}
			})
		}

		for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete} {
			t.Run(path+"_"+method+"_method_not_allowed", func(t *testing.T) {
				rec := serve(t, srv, method, path, nil)
				if got := rec.Header().Get("Allow"); got != "GET, HEAD" {
					t.Errorf("Allow = %q, want %q", got, "GET, HEAD")
				}
				eb := assertErrorResponse(t, rec, http.StatusMethodNotAllowed, "method_not_allowed")
				if eb.Message != "method not allowed" {
					t.Errorf("message = %q, want %q", eb.Message, "method not allowed")
				}
			})
		}
	}
}

func TestHealthAndProviders(t *testing.T) {
	t.Parallel()

	healthyStatuses := []provider.HealthStatus{
		{Name: "tavily", Configured: true, AvailableKeys: 2, Status: provider.HealthOK, HealthScore: 1, CircuitState: "closed", Search: true, Extract: true},
		{Name: "native", Configured: true, Status: provider.HealthOK, CircuitState: "closed", Extract: true},
		{Name: "exa", Configured: false, Status: provider.HealthNotConfigured, Search: true},
	}

	t.Run("health_healthy", func(t *testing.T) {
		srv := New(Options{Health: func(context.Context) []provider.HealthStatus { return healthyStatuses }})
		rec := serve(t, srv, http.MethodGet, "/v1/health", nil)
		assertJSONResponse(t, rec, http.StatusOK)
		var got struct {
			Healthy   bool                    `json:"healthy"`
			Providers []provider.HealthStatus `json:"providers"`
		}
		decodeBody(t, rec.Body.Bytes(), &got)
		if !got.Healthy {
			t.Error("healthy = false, want true when all providers are ok or not_configured")
		}
		if !reflect.DeepEqual(got.Providers, healthyStatuses) {
			t.Errorf("providers = %+v, want %+v", got.Providers, healthyStatuses)
		}
	})

	t.Run("health_unhealthy_when_no_healthy_keys", func(t *testing.T) {
		statuses := []provider.HealthStatus{
			{Name: "tavily", Configured: true, Status: provider.HealthNoHealthyKeys, Search: true},
			{Name: "native", Configured: true, Status: provider.HealthOK, Extract: true},
		}
		srv := New(Options{Health: func(context.Context) []provider.HealthStatus { return statuses }})
		rec := serve(t, srv, http.MethodGet, "/v1/health", nil)
		assertJSONResponse(t, rec, http.StatusOK)
		var got struct {
			Healthy   bool                    `json:"healthy"`
			Providers []provider.HealthStatus `json:"providers"`
		}
		decodeBody(t, rec.Body.Bytes(), &got)
		if got.Healthy {
			t.Error("healthy = true, want false when a provider reports no_healthy_keys")
		}
		if !reflect.DeepEqual(got.Providers, statuses) {
			t.Errorf("providers = %+v, want %+v", got.Providers, statuses)
		}
	})

	t.Run("providers_shape_only", func(t *testing.T) {
		srv := New(Options{Health: func(context.Context) []provider.HealthStatus { return healthyStatuses }})
		rec := serve(t, srv, http.MethodGet, "/v1/providers", nil)
		assertJSONResponse(t, rec, http.StatusOK)

		var raw map[string]any
		decodeBody(t, rec.Body.Bytes(), &raw)
		if len(raw) != 1 {
			t.Fatalf("providers response keys = %v, want only providers", raw)
		}
		if _, ok := raw["providers"]; !ok {
			t.Fatalf("providers response missing providers key: %s", rec.Body.Bytes())
		}
		if _, ok := raw["healthy"]; ok {
			t.Errorf("providers response must not include healthy: %s", rec.Body.Bytes())
		}
		var got struct {
			Providers []provider.HealthStatus `json:"providers"`
		}
		decodeBody(t, rec.Body.Bytes(), &got)
		if !reflect.DeepEqual(got.Providers, healthyStatuses) {
			t.Errorf("providers = %+v, want %+v", got.Providers, healthyStatuses)
		}
	})

	t.Run("empty_health", func(t *testing.T) {
		srv := New(Options{})
		rec := serve(t, srv, http.MethodGet, "/v1/health", nil)
		assertJSONResponse(t, rec, http.StatusOK)
		if got, want := rec.Body.String(), `{"healthy":true,"providers":[]}`; got != want {
			t.Fatalf("body = %s, want %s", got, want)
		}
		rec = serve(t, srv, http.MethodGet, "/v1/providers", nil)
		assertJSONResponse(t, rec, http.StatusOK)
		if got, want := rec.Body.String(), `{"providers":[]}`; got != want {
			t.Fatalf("body = %s, want %s", got, want)
		}
	})

	for _, path := range []string{"/v1/health", "/v1/providers"} {
		for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodDelete} {
			t.Run(path+"_"+method+"_method_not_allowed", func(t *testing.T) {
				srv := New(Options{})
				rec := serve(t, srv, method, path, nil)
				if got := rec.Header().Get("Allow"); got != "GET" {
					t.Errorf("Allow = %q, want %q", got, "GET")
				}
				assertErrorResponse(t, rec, http.StatusMethodNotAllowed, "method_not_allowed")
			})
		}
	}
}

func TestMCPDelegationAndNotFound(t *testing.T) {
	t.Parallel()

	t.Run("mcp_delegates_request", func(t *testing.T) {
		var gotMethod, gotPath, gotQuery, gotBody string
		srv := New(Options{MCPHandler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			gotMethod = r.Method
			gotPath = r.URL.Path
			gotQuery = r.URL.RawQuery
			gotBody = string(body)
			w.Header().Set("X-Marker", "delegated")
			w.WriteHeader(http.StatusAccepted)
			_, _ = io.WriteString(w, "mcp-marker")
		})})
		rec := serve(t, srv, http.MethodPost, "/mcp?session=abc", strings.NewReader(`{"jsonrpc":"2.0"}`))
		if rec.Code != http.StatusAccepted {
			t.Fatalf("status = %d, want %d", rec.Code, http.StatusAccepted)
		}
		if got := rec.Header().Get("X-Marker"); got != "delegated" {
			t.Errorf("X-Marker = %q, want %q", got, "delegated")
		}
		if got := rec.Body.String(); got != "mcp-marker" {
			t.Errorf("body = %q, want %q", got, "mcp-marker")
		}
		if gotMethod != http.MethodPost || gotPath != "/mcp" || gotQuery != "session=abc" || gotBody != `{"jsonrpc":"2.0"}` {
			t.Errorf("delegate saw method=%q path=%q query=%q body=%q", gotMethod, gotPath, gotQuery, gotBody)
		}
	})

	t.Run("mcp_nil_handler_returns_404", func(t *testing.T) {
		srv := New(Options{})
		rec := serve(t, srv, http.MethodPost, "/mcp", strings.NewReader(`{}`))
		eb := assertErrorResponse(t, rec, http.StatusNotFound, "not_found")
		if eb.Message != "not found" {
			t.Errorf("message = %q, want %q", eb.Message, "not found")
		}
	})

	for _, tc := range []struct {
		method string
		target string
	}{
		{http.MethodGet, "/unknown"},
		{http.MethodPost, "/v1/unknown"},
		{http.MethodGet, "/v1/search/extra"},
	} {
		t.Run("not_found_"+tc.method+"_"+tc.target, func(t *testing.T) {
			srv := New(Options{})
			rec := serve(t, srv, tc.method, tc.target, nil)
			eb := assertErrorResponse(t, rec, http.StatusNotFound, "not_found")
			if eb.Message != "not found" {
				t.Errorf("message = %q, want %q", eb.Message, "not found")
			}
		})
	}
}

func testSearchResponse(query string) *search.Response {
	return &search.Response{
		Query:        query,
		ProviderUsed: "tavily",
		Results: []provider.SearchResult{{
			Title:          "Result Title",
			URL:            "https://example.com/result",
			Snippet:        "result snippet",
			Score:          0.75,
			Source:         "web",
			Provider:       "tavily",
			Corroboration:  2,
			CorroboratedBy: []string{"tavily", "firecrawl"},
		}},
		Answer: "synthesized answer",
		Citations: []provider.Citation{{
			Title:   "Result Title",
			URL:     "https://example.com/result",
			Snippet: "result snippet",
			Score:   0.75,
		}},
		RouteDebug: &search.RouteDebug{
			Intent:   "factual",
			Strategy: "fast",
			Reason:   "Explicitly specified tavily",
		},
		ProviderErrors: []search.ProviderError{{Provider: "firecrawl", Error: "HTTP 500"}},
	}
}

func TestSearchPost(t *testing.T) {
	t.Parallel()

	t.Run("parses_request_and_encodes_response", func(t *testing.T) {
		cases := []struct {
			name string
			body string
			want search.Request
		}{
			{
				name: "all_fields_string_shapes",
				body: `{
					"query":"full query",
					"mode":"news",
					"intent":"status",
					"strategy":"verify",
					"provider":"tavily",
					"providers":["tavily","exa"],
					"max_results":7,
					"include_domains":"a.example",
					"exclude_domains":["b.example","c.example"],
					"from_date":"2025-01-01",
					"to_date":"2025-12-31",
					"time_range":"month",
					"country":"US",
					"exact_match":true,
					"search_depth":"advanced",
					"force_fresh":true,
					"include_content":true,
					"include_answer":false,
					"response_format":"full"
				}`,
				want: search.Request{
					Query:          "full query",
					Mode:           "news",
					Intent:         "status",
					Strategy:       "verify",
					Provider:       "tavily",
					Providers:      []string{"tavily", "exa"},
					MaxResults:     7,
					IncludeDomains: provider.StringList{"a.example"},
					ExcludeDomains: provider.StringList{"b.example", "c.example"},
					FromDate:       "2025-01-01",
					ToDate:         "2025-12-31",
					TimeRange:      "month",
					Country:        "US",
					ExactMatch:     true,
					SearchDepth:    "advanced",
					ForceFresh:     true,
					IncludeContent: true,
					IncludeAnswer:  new(false),
					ResponseFormat: "full",
				},
			},
			{
				name: "all_fields_array_shapes",
				body: `{
					"query":"array shapes",
					"providers":["tavily"],
					"include_domains":["a.example"],
					"exclude_domains":"b.example"
				}`,
				want: search.Request{
					Query:          "array shapes",
					Providers:      []string{"tavily"},
					IncludeDomains: provider.StringList{"a.example"},
					ExcludeDomains: provider.StringList{"b.example"},
				},
			},
			{
				name: "minimal_query_only",
				body: `{"query":"minimal"}`,
				want: search.Request{Query: "minimal"},
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				var gotReq search.Request
				srv := New(Options{
					Searcher: searchFunc(func(_ context.Context, req search.Request) (*search.Response, error) {
						gotReq = req
						return testSearchResponse(req.Query), nil
					}),
				})
				rec := serve(t, srv, http.MethodPost, "/v1/search", strings.NewReader(tc.body))
				assertJSONResponse(t, rec, http.StatusOK)
				if !reflect.DeepEqual(gotReq, tc.want) {
					t.Errorf("request = %+v, want %+v", gotReq, tc.want)
				}
				var got search.Response
				decodeBody(t, rec.Body.Bytes(), &got)
				if want := testSearchResponse(tc.want.Query); !reflect.DeepEqual(&got, want) {
					t.Errorf("response = %+v, want %+v", got, want)
				}
			})
		}
	})

	t.Run("invalid_json", func(t *testing.T) {
		bodies := []string{
			``,
			`{"query":`,
			`{"query":123}`,
			`{"max_results":"many"}`,
			`{"exact_match":"yes"}`,
			`not json`,
		}
		for _, body := range bodies {
			called := false
			srv := New(Options{Searcher: searchFunc(func(context.Context, search.Request) (*search.Response, error) {
				called = true
				return &search.Response{}, nil
			})})
			rec := serve(t, srv, http.MethodPost, "/v1/search", strings.NewReader(body))
			eb := assertErrorResponse(t, rec, http.StatusBadRequest, "invalid_json")
			if eb.Message != "invalid JSON request body" {
				t.Errorf("body %q: message = %q", body, eb.Message)
			}
			if called {
				t.Errorf("body %q: searcher must not be called", body)
			}
		}
	})

	t.Run("nil_searcher_and_method_not_allowed", func(t *testing.T) {
		srv := New(Options{})
		rec := serve(t, srv, http.MethodPost, "/v1/search", strings.NewReader(`{"query":"x"}`))
		assertErrorResponse(t, rec, http.StatusServiceUnavailable, "unavailable")
		rec = serve(t, srv, http.MethodGet, "/v1/search?q=x", nil)
		assertErrorResponse(t, rec, http.StatusServiceUnavailable, "unavailable")

		rec = serve(t, srv, http.MethodDelete, "/v1/search", nil)
		if got := rec.Header().Get("Allow"); got != "GET, POST" {
			t.Errorf("Allow = %q, want %q", got, "GET, POST")
		}
		assertErrorResponse(t, rec, http.StatusMethodNotAllowed, "method_not_allowed")
	})
}

func TestBodyLimit(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name   string
		target string
		body   []byte
		build  func(call func()) Options
	}{
		{
			name:   "search",
			target: "/v1/search",
			body:   []byte(`{"query":"boundary"}`),
			build: func(call func()) Options {
				return Options{Searcher: searchFunc(func(context.Context, search.Request) (*search.Response, error) {
					call()
					return &search.Response{Query: "boundary", Results: []provider.SearchResult{}}, nil
				})}
			},
		},
		{
			name:   "extract",
			target: "/v1/extract",
			body:   []byte(`{"urls":["https://a.example/"]}`),
			build: func(call func()) Options {
				return Options{Extractor: extractFunc(func(context.Context, extract.Request) (*extract.Response, error) {
					call()
					return &extract.Response{Results: []provider.ExtractResult{}}, nil
				})}
			},
		},
		{
			name:   "research",
			target: "/v1/research",
			body:   []byte(`{"query":"boundary"}`),
			build: func(call func()) Options {
				return Options{Researcher: researchFunc(func(context.Context, research.Request) (*research.Response, error) {
					call()
					return &research.Response{Query: "boundary", WebResults: []provider.SearchResult{}}, nil
				})}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			max := int64(len(tc.body))
			over := append(append([]byte{}, tc.body...), ' ')

			t.Run("exact_known_length", func(t *testing.T) {
				calls := 0
				opts := tc.build(func() { calls++ })
				opts.MaxBodyBytes = max
				srv := New(opts)
				req := httptest.NewRequest(http.MethodPost, tc.target, bytes.NewReader(tc.body))
				req.ContentLength = max
				rec := httptest.NewRecorder()
				srv.ServeHTTP(rec, req)
				assertJSONResponse(t, rec, http.StatusOK)
				if calls != 1 {
					t.Errorf("calls = %d, want 1", calls)
				}
			})

			t.Run("exact_unknown_length", func(t *testing.T) {
				calls := 0
				opts := tc.build(func() { calls++ })
				opts.MaxBodyBytes = max
				srv := New(opts)
				req := httptest.NewRequest(http.MethodPost, tc.target, bytes.NewReader(tc.body))
				req.ContentLength = -1
				rec := httptest.NewRecorder()
				srv.ServeHTTP(rec, req)
				assertJSONResponse(t, rec, http.StatusOK)
				if calls != 1 {
					t.Errorf("calls = %d, want 1", calls)
				}
			})

			for _, mode := range []struct {
				name string
				body []byte
				cl   int64
			}{
				{"over_known_length", over, int64(len(over))},
				{"over_unknown_length", over, -1},
				{"declared_over_limit", tc.body, max + 1},
			} {
				t.Run(mode.name, func(t *testing.T) {
					calls := 0
					opts := tc.build(func() { calls++ })
					opts.MaxBodyBytes = max
					srv := New(opts)
					req := httptest.NewRequest(http.MethodPost, tc.target, bytes.NewReader(mode.body))
					req.ContentLength = mode.cl
					rec := httptest.NewRecorder()
					srv.ServeHTTP(rec, req)
					assertErrorResponse(t, rec, http.StatusRequestEntityTooLarge, "payload_too_large")
					if calls != 0 {
						t.Errorf("calls = %d, want 0", calls)
					}
				})
			}
		})
	}
}

func TestSearchGet(t *testing.T) {
	t.Parallel()

	t.Run("parses_all_params", func(t *testing.T) {
		var gotReq search.Request
		srv := New(Options{
			Searcher: searchFunc(func(_ context.Context, req search.Request) (*search.Response, error) {
				gotReq = req
				return testSearchResponse(req.Query), nil
			}),
		})
		values := url.Values{
			"q":               {"primary"},
			"query":           {"ignored"},
			"mode":            {"news"},
			"intent":          {"status"},
			"strategy":        {"verify"},
			"provider":        {"tavily"},
			"providers":       {" tavily ,,exa", "parallel"},
			"include_domains": {"a.example, b.example", "c.example"},
			"exclude_domains": {"d.example"},
			"from_date":       {"2025-01-01"},
			"to_date":         {"2025-12-31"},
			"time_range":      {"month"},
			"country":         {"US"},
			"exact_match":     {"true"},
			"search_depth":    {"advanced"},
			"force_fresh":     {"1"},
			"include_content": {"true"},
			"include_answer":  {"false"},
			"response_format": {"full"},
			"max_results":     {"7"},
		}
		rec := serve(t, srv, http.MethodGet, "/v1/search?"+values.Encode(), nil)
		assertJSONResponse(t, rec, http.StatusOK)

		want := search.Request{
			Query:          "primary",
			Mode:           "news",
			Intent:         "status",
			Strategy:       "verify",
			Provider:       "tavily",
			Providers:      []string{"tavily", "exa", "parallel"},
			MaxResults:     7,
			IncludeDomains: provider.StringList{"a.example", "b.example", "c.example"},
			ExcludeDomains: provider.StringList{"d.example"},
			FromDate:       "2025-01-01",
			ToDate:         "2025-12-31",
			TimeRange:      "month",
			Country:        "US",
			ExactMatch:     true,
			SearchDepth:    "advanced",
			ForceFresh:     true,
			IncludeContent: true,
			IncludeAnswer:  new(false),
			ResponseFormat: "full",
		}
		if !reflect.DeepEqual(gotReq, want) {
			t.Errorf("request = %+v, want %+v", gotReq, want)
		}
		var got search.Response
		decodeBody(t, rec.Body.Bytes(), &got)
		if wantResp := testSearchResponse("primary"); !reflect.DeepEqual(&got, wantResp) {
			t.Errorf("response = %+v, want %+v", got, wantResp)
		}
	})

	t.Run("query_alias", func(t *testing.T) {
		cases := []struct {
			name   string
			target string
			want   search.Request
		}{
			{"q_only", "/v1/search?q=hello", search.Request{Query: "hello"}},
			{"query_only", "/v1/search?query=fallback", search.Request{Query: "fallback"}},
			{"q_wins_over_query", "/v1/search?q=primary&query=ignored", search.Request{Query: "primary"}},
			{"include_answer_omitted_is_nil", "/v1/search?q=minimal", search.Request{Query: "minimal"}},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				var gotReq search.Request
				srv := New(Options{
					Searcher: searchFunc(func(_ context.Context, req search.Request) (*search.Response, error) {
						gotReq = req
						return &search.Response{Query: req.Query, Results: []provider.SearchResult{}}, nil
					}),
				})
				rec := serve(t, srv, http.MethodGet, tc.target, nil)
				assertJSONResponse(t, rec, http.StatusOK)
				if !reflect.DeepEqual(gotReq, tc.want) {
					t.Errorf("request = %+v, want %+v", gotReq, tc.want)
				}
			})
		}
	})

	t.Run("invalid_query_params", func(t *testing.T) {
		cases := []struct {
			query       string
			wantMessage string
		}{
			{"max_results=abc", "max_results must be an integer"},
			{"exact_match=maybe", "exact_match must be a boolean"},
			{"force_fresh=maybe", "force_fresh must be a boolean"},
			{"include_content=maybe", "include_content must be a boolean"},
			{"include_answer=maybe", "include_answer must be a boolean"},
		}
		for _, tc := range cases {
			t.Run(tc.query, func(t *testing.T) {
				called := false
				srv := New(Options{Searcher: searchFunc(func(context.Context, search.Request) (*search.Response, error) {
					called = true
					return &search.Response{}, nil
				})})
				rec := serve(t, srv, http.MethodGet, "/v1/search?q=x&"+tc.query, nil)
				eb := assertErrorResponse(t, rec, http.StatusBadRequest, "invalid_request")
				if eb.Message != tc.wantMessage {
					t.Errorf("message = %q, want %q", eb.Message, tc.wantMessage)
				}
				if called {
					t.Error("searcher must not be called for invalid query parameters")
				}
			})
		}
	})
}

func TestSearchErrorMapping(t *testing.T) {
	t.Parallel()

	allFailedErrors := []search.ProviderError{
		{Provider: "tavily", Message: "tavily rate limited", Error: "HTTP 429", Code: provider.ErrorCodeRateLimited, Hint: "wait a minute", Retryable: true, RetryAfterSeconds: 45, StatusCode: 429},
		{Provider: "firecrawl", Message: "firecrawl unavailable", Error: "HTTP 503", Code: provider.ErrorCodeUpstreamUnavailable, Hint: "retry later", Retryable: false, RetryAfterSeconds: 10, StatusCode: 503},
	}
	wrappedFailedErrors := []search.ProviderError{
		{Provider: "firecrawl", Message: "firecrawl unavailable", Error: "HTTP 503", Code: provider.ErrorCodeUpstreamUnavailable, Hint: "retry later", Retryable: false, StatusCode: 503},
	}
	cases := []struct {
		name             string
		err              error
		wantStatus       int
		wantCode         string
		wantMessage      string
		messageSub       string
		forbidSub        string
		wantHint         string
		wantRetryable    bool
		wantRetryAfter   int
		wantProviderErrs []search.ProviderError
	}{
		{
			name:          "empty_query",
			err:           search.ErrEmptyQuery,
			wantStatus:    http.StatusBadRequest,
			wantCode:      "invalid_request",
			wantMessage:   search.ErrEmptyQuery.Error(),
			wantHint:      "provide a non-empty query string",
			wantRetryable: false,
		},
		{
			name:          "unknown_provider",
			err:           &search.UnknownProviderError{Name: "nope"},
			wantStatus:    http.StatusBadRequest,
			wantCode:      "invalid_request",
			messageSub:    `unknown search provider "nope"`,
			wantHint:      "use one of the configured provider names (call trellis_health or GET /v1/health to see them)",
			wantRetryable: false,
		},
		{
			name:          "wrapped_unknown_provider",
			err:           wrappedTestError{prefix: "select", err: &search.UnknownProviderError{Name: "wrapped"}},
			wantStatus:    http.StatusBadRequest,
			wantCode:      "invalid_request",
			messageSub:    `"wrapped"`,
			wantHint:      "use one of the configured provider names (call trellis_health or GET /v1/health to see them)",
			wantRetryable: false,
		},
		{
			name:          "no_providers",
			err:           search.ErrNoProviders,
			wantStatus:    http.StatusServiceUnavailable,
			wantCode:      "no_providers",
			wantMessage:   search.ErrNoProviders.Error(),
			wantHint:      "configure at least one provider API key, then retry or call trellis_health",
			wantRetryable: false,
		},
		{
			name:             "all_failed",
			err:              &search.AllFailedError{Errors: allFailedErrors},
			wantStatus:       http.StatusBadGateway,
			wantCode:         "provider_error",
			messageSub:       "tavily: HTTP 429",
			wantHint:         "call trellis_health to inspect provider status, retry with strategy=fast, or specify a provider",
			wantRetryable:    true,
			wantRetryAfter:   10,
			wantProviderErrs: allFailedErrors,
		},
		{
			name:             "wrapped_all_failed",
			err:              wrappedTestError{prefix: "run", err: &search.AllFailedError{Errors: wrappedFailedErrors}},
			wantStatus:       http.StatusBadGateway,
			wantCode:         "provider_error",
			messageSub:       "firecrawl: HTTP 503",
			wantHint:         "call trellis_health to inspect provider status, retry with strategy=fast, or specify a provider",
			wantRetryable:    false,
			wantRetryAfter:   0,
			wantProviderErrs: wrappedFailedErrors,
		},
		{
			name:          "deadline_exceeded",
			err:           fmt.Errorf("upstream: %w", context.DeadlineExceeded),
			wantStatus:    http.StatusGatewayTimeout,
			wantCode:      "timeout",
			wantMessage:   "search timed out",
			wantHint:      "retry with strategy=fast, fewer results, or a specific provider",
			wantRetryable: true,
		},
		{
			name:          "canceled",
			err:           context.Canceled,
			wantStatus:    http.StatusGatewayTimeout,
			wantCode:      "canceled",
			wantMessage:   "request canceled",
			wantHint:      "retry the request if the result is still needed",
			wantRetryable: true,
		},
		{
			name:          "generic_error_hides_details",
			err:           errors.New("dial tcp: secret-token-leak"),
			wantStatus:    http.StatusInternalServerError,
			wantCode:      "internal_error",
			wantMessage:   "internal server error",
			forbidSub:     "secret-token-leak",
			wantRetryable: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := New(Options{
				Logger: discardLogger(),
				Searcher: searchFunc(func(context.Context, search.Request) (*search.Response, error) {
					return nil, tc.err
				}),
			})
			rec := serve(t, srv, http.MethodPost, "/v1/search", strings.NewReader(`{"query":"x"}`))
			eb := assertErrorResponse(t, rec, tc.wantStatus, tc.wantCode)
			if tc.wantMessage != "" && eb.Message != tc.wantMessage {
				t.Errorf("message = %q, want %q", eb.Message, tc.wantMessage)
			}
			if tc.messageSub != "" && !strings.Contains(eb.Message, tc.messageSub) {
				t.Errorf("message = %q, want substring %q", eb.Message, tc.messageSub)
			}
			if tc.forbidSub != "" && strings.Contains(rec.Body.String(), tc.forbidSub) {
				t.Errorf("body leaked internal error detail: %s", rec.Body.String())
			}
			if eb.Hint != tc.wantHint {
				t.Errorf("hint = %q, want %q", eb.Hint, tc.wantHint)
			}
			if eb.Retryable != tc.wantRetryable {
				t.Errorf("retryable = %v, want %v", eb.Retryable, tc.wantRetryable)
			}
			if eb.RetryAfterSeconds != tc.wantRetryAfter {
				t.Errorf("retry_after_seconds = %d, want %d", eb.RetryAfterSeconds, tc.wantRetryAfter)
			}
			if len(tc.wantProviderErrs) == 0 {
				if len(eb.ProviderErrors) != 0 {
					t.Errorf("provider_errors = %+v, want none", eb.ProviderErrors)
				}
			} else if !reflect.DeepEqual(eb.ProviderErrors, tc.wantProviderErrs) {
				t.Errorf("provider_errors = %+v, want %+v", eb.ProviderErrors, tc.wantProviderErrs)
			}
		})
	}
}

func TestExtractPost(t *testing.T) {
	t.Parallel()

	t.Run("parses_request_and_encodes_response", func(t *testing.T) {
		cases := []struct {
			name string
			body string
			want extract.Request
		}{
			{
				name: "all_fields",
				body: `{
					"urls":["https://a.example/","https://b.example/"],
					"provider":"firecrawl",
					"providers":["native","firecrawl"],
					"max_chars":120,
					"max_total_chars":9000,
					"concise":true,
					"formats":"markdown",
					"only_main_content":false,
					"force_fresh":true
				}`,
				want: extract.Request{
					URLs:            []string{"https://a.example/", "https://b.example/"},
					Provider:        "firecrawl",
					Providers:       provider.StringList{"native", "firecrawl"},
					MaxChars:        120,
					MaxTotalChars:   9000,
					Concise:         true,
					Formats:         provider.StringList{"markdown"},
					OnlyMainContent: new(false),
					ForceFresh:      true,
				},
			},
			{
				name: "string_and_array_shapes",
				body: `{
					"urls":["https://c.example/"],
					"providers":"native",
					"formats":["markdown","text"],
					"only_main_content":true
				}`,
				want: extract.Request{
					URLs:            []string{"https://c.example/"},
					Providers:       provider.StringList{"native"},
					Formats:         provider.StringList{"markdown", "text"},
					OnlyMainContent: new(true),
				},
			},
			{
				name: "minimal_urls_only",
				body: `{"urls":["https://d.example/"]}`,
				want: extract.Request{URLs: []string{"https://d.example/"}},
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				var gotReq extract.Request
				srv := New(Options{
					Extractor: extractFunc(func(_ context.Context, req extract.Request) (*extract.Response, error) {
						gotReq = req
						return &extract.Response{Results: []provider.ExtractResult{{
							URL:      req.URLs[0],
							Title:    "Page",
							Content:  "body",
							Provider: "native",
						}}}, nil
					}),
				})
				rec := serve(t, srv, http.MethodPost, "/v1/extract", strings.NewReader(tc.body))
				assertJSONResponse(t, rec, http.StatusOK)
				if !reflect.DeepEqual(gotReq, tc.want) {
					t.Errorf("request = %+v, want %+v", gotReq, tc.want)
				}
				if tc.want.OnlyMainContent == nil && gotReq.OnlyMainContent != nil {
					t.Errorf("only_main_content = %v, want nil", *gotReq.OnlyMainContent)
				}
				var got extract.Response
				decodeBody(t, rec.Body.Bytes(), &got)
				if len(got.Results) != 1 || got.Results[0].URL != tc.want.URLs[0] {
					t.Errorf("response = %+v", got)
				}
			})
		}
	})

	t.Run("invalid_json", func(t *testing.T) {
		bodies := []string{
			`{"urls":`,
			`{"urls":"not-an-array"}`,
			`{"urls":["https://a.example/"],"max_chars":"x"}`,
			`{"urls":["https://a.example/"],"max_total_chars":"x"}`,
			`{"urls":["https://a.example/"],"concise":"maybe"}`,
			`{"urls":["https://a.example/"],"only_main_content":"maybe"}`,
		}
		for _, body := range bodies {
			called := false
			srv := New(Options{Extractor: extractFunc(func(context.Context, extract.Request) (*extract.Response, error) {
				called = true
				return &extract.Response{}, nil
			})})
			rec := serve(t, srv, http.MethodPost, "/v1/extract", strings.NewReader(body))
			eb := assertErrorResponse(t, rec, http.StatusBadRequest, "invalid_json")
			if eb.Message != "invalid JSON request body" {
				t.Errorf("body %q: message = %q", body, eb.Message)
			}
			if called {
				t.Errorf("body %q: extractor must not be called", body)
			}
		}
	})

	t.Run("nil_extractor_and_method_not_allowed", func(t *testing.T) {
		srv := New(Options{})
		rec := serve(t, srv, http.MethodPost, "/v1/extract", strings.NewReader(`{"urls":["https://a.example/"]}`))
		assertErrorResponse(t, rec, http.StatusServiceUnavailable, "unavailable")
		rec = serve(t, srv, http.MethodGet, "/v1/extract?url=https://a.example/", nil)
		assertErrorResponse(t, rec, http.StatusServiceUnavailable, "unavailable")

		rec = serve(t, srv, http.MethodPut, "/v1/extract", nil)
		if got := rec.Header().Get("Allow"); got != "GET, POST" {
			t.Errorf("Allow = %q, want %q", got, "GET, POST")
		}
		assertErrorResponse(t, rec, http.StatusMethodNotAllowed, "method_not_allowed")
	})
}

func TestExtractGet(t *testing.T) {
	t.Parallel()

	t.Run("parses_repeated_urls_and_params", func(t *testing.T) {
		var gotReq extract.Request
		srv := New(Options{
			Extractor: extractFunc(func(_ context.Context, req extract.Request) (*extract.Response, error) {
				gotReq = req
				return &extract.Response{Results: []provider.ExtractResult{}}, nil
			}),
		})
		target := "/v1/extract?" + url.Values{
			"url":               {"https://a.example/page", "   ", " https://b.example/doc "},
			"provider":          {"firecrawl"},
			"providers":         {"native,tavily", "exa"},
			"formats":           {"markdown, text"},
			"max_chars":         {"50"},
			"max_total_chars":   {"4000"},
			"concise":           {"true"},
			"only_main_content": {"false"},
			"force_fresh":       {"true"},
		}.Encode()
		rec := serve(t, srv, http.MethodGet, target, nil)
		assertJSONResponse(t, rec, http.StatusOK)

		want := extract.Request{
			URLs:            []string{"https://a.example/page", "https://b.example/doc"},
			Provider:        "firecrawl",
			Providers:       provider.StringList{"native", "tavily", "exa"},
			Formats:         provider.StringList{"markdown", "text"},
			MaxChars:        50,
			MaxTotalChars:   4000,
			Concise:         true,
			OnlyMainContent: new(false),
			ForceFresh:      true,
		}
		if !reflect.DeepEqual(gotReq, want) {
			t.Errorf("request = %+v, want %+v", gotReq, want)
		}
		if gotReq.OnlyMainContent == nil || *gotReq.OnlyMainContent {
			t.Errorf("OnlyMainContent = %v, want pointer to false", gotReq.OnlyMainContent)
		}
	})

	t.Run("optional_only_main_content", func(t *testing.T) {
		cases := []struct {
			name   string
			target string
			want   *bool
		}{
			{"absent_is_nil", "/v1/extract?url=https://a.example/", nil},
			{"true_pointer", "/v1/extract?url=https://a.example/&only_main_content=true", new(true)},
			{"false_pointer", "/v1/extract?url=https://a.example/&only_main_content=false", new(false)},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				var got extract.Request
				srv := New(Options{
					Extractor: extractFunc(func(_ context.Context, req extract.Request) (*extract.Response, error) {
						got = req
						return &extract.Response{Results: []provider.ExtractResult{}}, nil
					}),
				})
				rec := serve(t, srv, http.MethodGet, tc.target, nil)
				assertJSONResponse(t, rec, http.StatusOK)
				if tc.want == nil {
					if got.OnlyMainContent != nil {
						t.Errorf("OnlyMainContent = %v, want nil", *got.OnlyMainContent)
					}
				} else if got.OnlyMainContent == nil || *got.OnlyMainContent != *tc.want {
					t.Errorf("OnlyMainContent = %v, want %v", got.OnlyMainContent, *tc.want)
				}
			})
		}
	})

	t.Run("invalid_query_params", func(t *testing.T) {
		cases := []struct {
			query       string
			wantMessage string
			wantParam   string
		}{
			{"max_chars=nope", "max_chars must be an integer", ""},
			{"max_total_chars=nope", "max_total_chars must be an integer", ""},
			{"schema=not-json", "schema must be a valid JSON value", "schema"},
			{"concise=maybe", "concise must be a boolean", ""},
			{"only_main_content=maybe", "only_main_content must be a boolean", ""},
			{"force_fresh=maybe", "force_fresh must be a boolean", ""},
		}
		for _, tc := range cases {
			t.Run(tc.query, func(t *testing.T) {
				called := false
				srv := New(Options{
					Extractor: extractFunc(func(context.Context, extract.Request) (*extract.Response, error) {
						called = true
						return &extract.Response{}, nil
					}),
				})
				rec := serve(t, srv, http.MethodGet, "/v1/extract?url=https://a.example/&"+tc.query, nil)
				eb := assertErrorResponse(t, rec, http.StatusBadRequest, "invalid_request")
				if eb.Message != tc.wantMessage {
					t.Errorf("message = %q, want %q", eb.Message, tc.wantMessage)
				}
				if eb.Param != tc.wantParam {
					t.Errorf("param = %q, want %q", eb.Param, tc.wantParam)
				}
				if called {
					t.Error("extractor must not be called for invalid query parameters")
				}
			})
		}
	})
}

func TestExtractErrorMapping(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name          string
		err           error
		wantStatus    int
		wantCode      string
		wantMessage   string
		messageSub    string
		forbidSub     string
		wantHint      string
		wantParam     string
		wantRetryable bool
	}{
		{
			name:          "invalid_request",
			err:           &extract.InvalidRequestError{Param: "urls", Message: "at least one url is required"},
			wantStatus:    http.StatusBadRequest,
			wantCode:      "invalid_request",
			wantMessage:   "at least one url is required",
			wantHint:      "use 1-20 valid http(s) URLs and an extractor name from auto, firecrawl, parallel, you, exa, epochal, tavily, jina, native",
			wantParam:     "urls",
			wantRetryable: false,
		},
		{
			name:          "schema_invalid_request",
			err:           &extract.InvalidRequestError{Param: "schema", Message: "schema must be a JSON Schema object or boolean", HintText: "provide a JSON Schema object or boolean schema (true/false)"},
			wantStatus:    http.StatusBadRequest,
			wantCode:      "invalid_request",
			wantMessage:   "schema must be a JSON Schema object or boolean",
			wantHint:      "provide a JSON Schema object or boolean schema (true/false)",
			wantParam:     "schema",
			wantRetryable: false,
		},
		{
			name:          "wrapped_invalid_request",
			err:           wrappedTestError{prefix: "bad input", err: &extract.InvalidRequestError{Message: "invalid url"}},
			wantStatus:    http.StatusBadRequest,
			wantCode:      "invalid_request",
			messageSub:    "invalid url",
			wantHint:      "use 1-20 valid http(s) URLs and an extractor name from auto, firecrawl, parallel, you, exa, epochal, tavily, jina, native",
			wantRetryable: false,
		},
		{
			name:          "unknown_provider",
			err:           &extract.UnknownProviderError{Name: "nope"},
			wantStatus:    http.StatusBadRequest,
			wantCode:      "invalid_request",
			messageSub:    `unknown extract provider "nope"`,
			wantHint:      "use 1-20 valid http(s) URLs and an extractor name from auto, firecrawl, parallel, you, exa, epochal, tavily, jina, native",
			wantRetryable: false,
		},
		{
			name:          "no_providers",
			err:           extract.ErrNoProviders,
			wantStatus:    http.StatusServiceUnavailable,
			wantCode:      "no_providers",
			wantMessage:   extract.ErrNoProviders.Error(),
			wantHint:      "configure an extraction provider key or ensure native extraction is available",
			wantRetryable: false,
		},
		{
			name:          "canceled",
			err:           context.Canceled,
			wantStatus:    http.StatusGatewayTimeout,
			wantCode:      "canceled",
			wantMessage:   "request canceled",
			wantHint:      "retry the request if the result is still needed",
			wantRetryable: true,
		},
		{
			name:          "deadline_exceeded",
			err:           fmt.Errorf("upstream: %w", context.DeadlineExceeded),
			wantStatus:    http.StatusGatewayTimeout,
			wantCode:      "timeout",
			messageSub:    "context deadline exceeded",
			wantHint:      "retry with fewer URLs or a longer TRELLIS_EXTRACT_TIMEOUT",
			wantRetryable: true,
		},
		{
			name:          "generic_error_hides_details",
			err:           errors.New("secret extract failure detail"),
			wantStatus:    http.StatusInternalServerError,
			wantCode:      "internal_error",
			wantMessage:   "internal server error",
			forbidSub:     "secret extract failure detail",
			wantHint:      "retry later; if the problem persists, check server logs and /v1/health",
			wantRetryable: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := New(Options{
				Logger: discardLogger(),
				Extractor: extractFunc(func(context.Context, extract.Request) (*extract.Response, error) {
					return nil, tc.err
				}),
			})
			rec := serve(t, srv, http.MethodPost, "/v1/extract", strings.NewReader(`{"urls":["https://a.example/"]}`))
			eb := assertErrorResponse(t, rec, tc.wantStatus, tc.wantCode)
			if tc.wantMessage != "" && eb.Message != tc.wantMessage {
				t.Errorf("message = %q, want %q", eb.Message, tc.wantMessage)
			}
			if tc.messageSub != "" && !strings.Contains(eb.Message, tc.messageSub) {
				t.Errorf("message = %q, want substring %q", eb.Message, tc.messageSub)
			}
			if tc.forbidSub != "" && strings.Contains(rec.Body.String(), tc.forbidSub) {
				t.Errorf("body leaked internal error detail: %s", rec.Body.String())
			}
			if eb.Hint != tc.wantHint {
				t.Errorf("hint = %q, want %q", eb.Hint, tc.wantHint)
			}
			if eb.Retryable != tc.wantRetryable {
				t.Errorf("retryable = %v, want %v", eb.Retryable, tc.wantRetryable)
			}
			if eb.Param != tc.wantParam {
				t.Errorf("param = %q, want %q", eb.Param, tc.wantParam)
			}
			if len(eb.ProviderErrors) != 0 {
				t.Errorf("provider_errors = %+v, want none", eb.ProviderErrors)
			}
		})
	}
}

func TestExtractResponseStatus(t *testing.T) {
	t.Parallel()

	partialAttempts := []provider.ErrorInfo{
		{
			Provider:          "tavily",
			Message:           "rate limited",
			Detail:            "HTTP 429",
			Code:              provider.ErrorCodeRateLimited,
			Hint:              "retry after cooldown",
			Retryable:         true,
			RetryAfterSeconds: 8,
			StatusCode:        429,
		},
		{
			Provider:  "native",
			Message:   "page returned not found",
			Code:      provider.ErrorCodeNotFound,
			Retryable: false,
		},
	}
	cases := []struct {
		name           string
		resp           *extract.Response
		wantStatus     int
		wantErrors     int
		wantResult     int
		wantTopError   bool
		wantRetryable  bool
		wantRetryAfter int
	}{
		{
			name: "empty_results_with_errors_is_502",
			resp: &extract.Response{
				Results: []provider.ExtractResult{},
				Errors: []extract.URLError{{
					URL:        "https://a.example/",
					Message:    "page not found",
					Error:      "native: HTTP 404",
					Provider:   "native",
					Code:       provider.ErrorCodeNotFound,
					Hint:       "check the URL",
					Retryable:  false,
					StatusCode: 404,
				}},
			},
			wantStatus:   http.StatusBadGateway,
			wantErrors:   1,
			wantTopError: true,
		},
		{
			name: "all_failed_retryable_uses_minimum_retry_after",
			resp: &extract.Response{
				Results: []provider.ExtractResult{},
				Errors: []extract.URLError{
					{
						URL:               "https://a.example/",
						Message:           "rate limited",
						Error:             "tavily: HTTP 429",
						Provider:          "tavily",
						Code:              provider.ErrorCodeRateLimited,
						Hint:              "wait before retrying",
						Retryable:         true,
						RetryAfterSeconds: 30,
						StatusCode:        429,
						Attempts:          partialAttempts,
					},
					{
						URL:               "https://b.example/",
						Message:           "upstream unavailable",
						Error:             "firecrawl: HTTP 503",
						Provider:          "firecrawl",
						Code:              provider.ErrorCodeUpstreamUnavailable,
						Hint:              "retry later",
						Retryable:         false,
						RetryAfterSeconds: 7,
						StatusCode:        503,
					},
				},
			},
			wantStatus:     http.StatusBadGateway,
			wantErrors:     2,
			wantTopError:   true,
			wantRetryable:  true,
			wantRetryAfter: 7,
		},
		{
			name: "partial_results_with_errors_is_200",
			resp: &extract.Response{
				Results: []provider.ExtractResult{{
					URL:      "https://ok.example/",
					Content:  "fine",
					Provider: "native",
					Warnings: []string{"instruction_override", "system_prompt_probe"},
				}},
				Errors: []extract.URLError{{
					URL:        "https://bad.example/",
					Message:    "page not found",
					Error:      "native: HTTP 404",
					Provider:   "native",
					Code:       provider.ErrorCodeNotFound,
					Hint:       "check the URL",
					Retryable:  false,
					StatusCode: 404,
					Attempts:   partialAttempts,
				}},
			},
			wantStatus: http.StatusOK,
			wantErrors: 1,
			wantResult: 1,
		},
		{
			name:       "empty_results_without_errors_is_200",
			resp:       &extract.Response{Results: []provider.ExtractResult{}},
			wantStatus: http.StatusOK,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := New(Options{
				Extractor: extractFunc(func(context.Context, extract.Request) (*extract.Response, error) {
					return tc.resp, nil
				}),
			})
			rec := serve(t, srv, http.MethodPost, "/v1/extract", strings.NewReader(`{"urls":["https://a.example/"]}`))
			assertJSONResponse(t, rec, tc.wantStatus)
			var got extract.Response
			decodeBody(t, rec.Body.Bytes(), &got)
			if len(got.Results) != tc.wantResult {
				t.Errorf("results = %d, want %d", len(got.Results), tc.wantResult)
			}
			if len(got.Errors) != tc.wantErrors {
				t.Errorf("errors = %d, want %d", len(got.Errors), tc.wantErrors)
			}
			if !reflect.DeepEqual(&got, tc.resp) {
				t.Errorf("response = %+v, want %+v", got, tc.resp)
			}

			var envelope errorBody
			decodeBody(t, rec.Body.Bytes(), &envelope)
			if tc.wantTopError {
				if envelope.Error != "provider_error" || envelope.Code != "provider_error" {
					t.Errorf("top-level error/code = %q/%q, want provider_error/provider_error", envelope.Error, envelope.Code)
				}
				if envelope.Message != "no URL could be extracted" {
					t.Errorf("top-level message = %q, want no URL could be extracted", envelope.Message)
				}
				if envelope.Status != http.StatusBadGateway {
					t.Errorf("top-level status = %d, want %d", envelope.Status, http.StatusBadGateway)
				}
				if envelope.Hint != "check the per-URL errors and provider health, or retry only the failed URLs" {
					t.Errorf("top-level hint = %q", envelope.Hint)
				}
				if envelope.Retryable != tc.wantRetryable {
					t.Errorf("top-level retryable = %v, want %v", envelope.Retryable, tc.wantRetryable)
				}
				if envelope.RetryAfterSeconds != tc.wantRetryAfter {
					t.Errorf("top-level retry_after_seconds = %d, want %d", envelope.RetryAfterSeconds, tc.wantRetryAfter)
				}
			} else {
				var raw map[string]any
				decodeBody(t, rec.Body.Bytes(), &raw)
				for _, key := range []string{"error", "code", "message", "status", "hint", "retryable", "retry_after_seconds"} {
					if _, ok := raw[key]; ok {
						t.Errorf("successful/partial response unexpectedly includes top-level %q: %s", key, rec.Body.Bytes())
					}
				}
			}
		})
	}
}

func TestResearchPost(t *testing.T) {
	t.Parallel()

	t.Run("parses_request_and_encodes_response", func(t *testing.T) {
		cases := []struct {
			name string
			body string
			want research.Request
		}{
			{
				name: "all_fields_string_shapes",
				body: `{
					"query":"research query",
					"web_max_results":8,
					"scrape_top_n":2,
					"mode":"research",
					"intent":"exploratory",
					"strategy":"verify",
					"include_domains":"a.example",
					"exclude_domains":["b.example"],
					"from_date":"2025-01-01",
					"to_date":"2025-02-01",
					"cursor":"cursor-1",
					"page_size":3,
					"max_page_chars":1200,
					"synthesize":true
				}`,
				want: research.Request{
					Query:          "research query",
					WebMaxResults:  8,
					ScrapeTopN:     2,
					Mode:           "research",
					Intent:         "exploratory",
					Strategy:       "verify",
					IncludeDomains: provider.StringList{"a.example"},
					ExcludeDomains: provider.StringList{"b.example"},
					FromDate:       "2025-01-01",
					ToDate:         "2025-02-01",
					Cursor:         "cursor-1",
					PageSize:       3,
					MaxPageChars:   1200,
					Synthesize:     true,
				},
			},
			{
				name: "all_fields_array_shapes",
				body: `{
					"query":"research arrays",
					"include_domains":["a.example","b.example"],
					"exclude_domains":"c.example"
				}`,
				want: research.Request{
					Query:          "research arrays",
					IncludeDomains: provider.StringList{"a.example", "b.example"},
					ExcludeDomains: provider.StringList{"c.example"},
				},
			},
			{
				name: "minimal_query_only",
				body: `{"query":"min"}`,
				want: research.Request{Query: "min"},
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				var gotReq research.Request
				srv := New(Options{
					Researcher: researchFunc(func(_ context.Context, req research.Request) (*research.Response, error) {
						gotReq = req
						return testResearchResponse(req.Query), nil
					}),
				})
				rec := serve(t, srv, http.MethodPost, "/v1/research", strings.NewReader(tc.body))
				assertJSONResponse(t, rec, http.StatusOK)
				if !reflect.DeepEqual(gotReq, tc.want) {
					t.Errorf("request = %+v, want %+v", gotReq, tc.want)
				}
				var got research.Response
				decodeBody(t, rec.Body.Bytes(), &got)
				if want := testResearchResponse(tc.want.Query); !reflect.DeepEqual(&got, want) {
					t.Errorf("response = %+v, want %+v", got, want)
				}
			})
		}
	})

	t.Run("invalid_json", func(t *testing.T) {
		bodies := []string{
			`{"query":`,
			`{"query":123}`,
			`{"query":"x","web_max_results":"many"}`,
			`{"query":"x","page_size":"many"}`,
			`{"query":"x","synthesize":"yes"}`,
		}
		for _, body := range bodies {
			called := false
			srv := New(Options{Researcher: researchFunc(func(context.Context, research.Request) (*research.Response, error) {
				called = true
				return &research.Response{}, nil
			})})
			rec := serve(t, srv, http.MethodPost, "/v1/research", strings.NewReader(body))
			eb := assertErrorResponse(t, rec, http.StatusBadRequest, "invalid_json")
			if eb.Message != "invalid JSON request body" {
				t.Errorf("body %q: message = %q", body, eb.Message)
			}
			if called {
				t.Errorf("body %q: researcher must not be called", body)
			}
		}
	})

	t.Run("invalid_max_page_chars", func(t *testing.T) {
		cases := []struct {
			body        string
			wantMessage string
		}{
			{`{"query":"x","max_page_chars":"many"}`, "max_page_chars must be an integer"},
			{`{"query":"x","max_page_chars":1.5}`, "max_page_chars must be an integer"},
			{`{"query":"x","max_page_chars":true}`, "max_page_chars must be an integer"},
			{`{"query":"x","max_page_chars":[100]}`, "max_page_chars must be an integer"},
			{`{"query":"x","max_page_chars":0}`, "max_page_chars must be between 1 and 50000"},
			{`{"query":"x","max_page_chars":-1}`, "max_page_chars must be between 1 and 50000"},
			{`{"query":"x","max_page_chars":50001}`, "max_page_chars must be between 1 and 50000"},
		}
		for _, tc := range cases {
			called := false
			srv := New(Options{Researcher: researchFunc(func(context.Context, research.Request) (*research.Response, error) {
				called = true
				return &research.Response{}, nil
			})})
			rec := serve(t, srv, http.MethodPost, "/v1/research", strings.NewReader(tc.body))
			eb := assertErrorResponse(t, rec, http.StatusBadRequest, "invalid_request")
			if eb.Message != tc.wantMessage {
				t.Errorf("body %q: message = %q, want %q", tc.body, eb.Message, tc.wantMessage)
			}
			if eb.Param != "max_page_chars" {
				t.Errorf("body %q: param = %q, want max_page_chars", tc.body, eb.Param)
			}
			if called {
				t.Errorf("body %q: researcher must not be called", tc.body)
			}
		}
	})

	t.Run("nil_researcher_and_method_not_allowed", func(t *testing.T) {
		srv := New(Options{})
		rec := serve(t, srv, http.MethodPost, "/v1/research", strings.NewReader(`{"query":"x"}`))
		assertErrorResponse(t, rec, http.StatusServiceUnavailable, "unavailable")
		rec = serve(t, srv, http.MethodGet, "/v1/research?q=x", nil)
		assertErrorResponse(t, rec, http.StatusServiceUnavailable, "unavailable")

		rec = serve(t, srv, http.MethodPatch, "/v1/research", nil)
		if got := rec.Header().Get("Allow"); got != "GET, POST" {
			t.Errorf("Allow = %q, want %q", got, "GET, POST")
		}
		assertErrorResponse(t, rec, http.StatusMethodNotAllowed, "method_not_allowed")
	})
}

func testResearchResponse(query string) *research.Response {
	return &research.Response{
		Query: query,
		WebResults: []provider.SearchResult{{
			Title:    "Web Result",
			URL:      "https://web.example/result",
			Snippet:  "web snippet",
			Provider: "tavily",
		}},
		ScrapedPages: []research.ScrapedPage{{
			URL:       "https://web.example/result",
			Title:     "Web Result",
			Content:   "scraped page content",
			Excerpt:   "scraped...",
			Provider:  "firecrawl",
			Truncated: true,
			Warnings:  []string{"instruction_override"},
		}},
		Citations: []provider.Citation{{
			Title: "Web Result",
			URL:   "https://web.example/result",
		}},
		ProviderErrors: []search.ProviderError{{
			Provider: "you",
			Message:  "you rate limited",
			Error:    "HTTP 429",
			Code:     provider.ErrorCodeRateLimited,
		}},
		Evidence: &research.Evidence{
			Summary:            "research summary",
			ProvidersConsulted: []string{"tavily", "firecrawl"},
			Partial:            true,
		},
		Pagination: &research.Pagination{
			Page:     1,
			PageSize: 2,
			HasMore:  true,
			Total:    7,
			Cursor:   "cursor-1",
		},
		Answer: "research answer",
	}
}

func TestResearchProviderUsedFallback(t *testing.T) {
	t.Parallel()
	resp := &research.Response{
		WebResults: []provider.SearchResult{{Provider: "tavily"}},
		ScrapedPages: []research.ScrapedPage{
			{URL: "https://a.example/one", Provider: "native"},
			{URL: "https://a.example/two", Provider: "firecrawl"},
		},
	}
	if got := researchProviderUsed(resp); got != "tavily" {
		t.Errorf("researchProviderUsed fallback = %q, want tavily (search providers only)", got)
	}
	resp.Evidence = &research.Evidence{ProvidersConsulted: []string{"exa", "jina"}}
	if got := researchProviderUsed(resp); got != "exa+jina" {
		t.Errorf("researchProviderUsed evidence = %q, want exa+jina", got)
	}
}

func TestResearchGet(t *testing.T) {
	t.Parallel()

	t.Run("parses_all_params", func(t *testing.T) {
		var gotReq research.Request
		srv := New(Options{
			Researcher: researchFunc(func(_ context.Context, req research.Request) (*research.Response, error) {
				gotReq = req
				return testResearchResponse(req.Query), nil
			}),
		})
		values := url.Values{
			"q":               {"primary"},
			"query":           {"ignored"},
			"web_max_results": {"8"},
			"scrape_top_n":    {"2"},
			"mode":            {"research"},
			"intent":          {"exploratory"},
			"strategy":        {"verify"},
			"include_domains": {"a.example,b.example", "c.example"},
			"exclude_domains": {"d.example"},
			"from_date":       {"2025-01-01"},
			"to_date":         {"2025-02-01"},
			"cursor":          {"cursor-1"},
			"page_size":       {"4"},
			"max_page_chars":  {"1200"},
			"synthesize":      {"true"},
		}
		rec := serve(t, srv, http.MethodGet, "/v1/research?"+values.Encode(), nil)
		assertJSONResponse(t, rec, http.StatusOK)

		want := research.Request{
			Query:          "primary",
			WebMaxResults:  8,
			ScrapeTopN:     2,
			Mode:           "research",
			Intent:         "exploratory",
			Strategy:       "verify",
			IncludeDomains: provider.StringList{"a.example", "b.example", "c.example"},
			ExcludeDomains: provider.StringList{"d.example"},
			FromDate:       "2025-01-01",
			ToDate:         "2025-02-01",
			Cursor:         "cursor-1",
			PageSize:       4,
			MaxPageChars:   1200,
			Synthesize:     true,
		}
		if !reflect.DeepEqual(gotReq, want) {
			t.Errorf("request = %+v, want %+v", gotReq, want)
		}
		var got research.Response
		decodeBody(t, rec.Body.Bytes(), &got)
		if wantResp := testResearchResponse("primary"); !reflect.DeepEqual(&got, wantResp) {
			t.Errorf("response = %+v, want %+v", got, wantResp)
		}
	})

	t.Run("query_alias", func(t *testing.T) {
		var gotReq research.Request
		srv := New(Options{
			Researcher: researchFunc(func(_ context.Context, req research.Request) (*research.Response, error) {
				gotReq = req
				return &research.Response{Query: req.Query, WebResults: []provider.SearchResult{}}, nil
			}),
		})
		rec := serve(t, srv, http.MethodGet, "/v1/research?query=fallback", nil)
		assertJSONResponse(t, rec, http.StatusOK)
		if gotReq.Query != "fallback" {
			t.Errorf("query = %q, want fallback", gotReq.Query)
		}
	})

	t.Run("invalid_query_params", func(t *testing.T) {
		cases := []struct {
			query       string
			wantMessage string
			wantParam   string
		}{
			{"web_max_results=abc", "web_max_results must be an integer", ""},
			{"scrape_top_n=abc", "scrape_top_n must be an integer", ""},
			{"page_size=abc", "page_size must be an integer", ""},
			{"max_page_chars=abc", "max_page_chars must be an integer", "max_page_chars"},
			{"max_page_chars=0", "max_page_chars must be between 1 and 50000", "max_page_chars"},
			{"max_page_chars=-5", "max_page_chars must be between 1 and 50000", "max_page_chars"},
			{"max_page_chars=50001", "max_page_chars must be between 1 and 50000", "max_page_chars"},
			{"synthesize=maybe", "synthesize must be a boolean", ""},
		}
		for _, tc := range cases {
			t.Run(tc.query, func(t *testing.T) {
				called := false
				srv := New(Options{
					Researcher: researchFunc(func(context.Context, research.Request) (*research.Response, error) {
						called = true
						return &research.Response{}, nil
					}),
				})
				rec := serve(t, srv, http.MethodGet, "/v1/research?q=x&"+tc.query, nil)
				eb := assertErrorResponse(t, rec, http.StatusBadRequest, "invalid_request")
				if eb.Message != tc.wantMessage {
					t.Errorf("message = %q, want %q", eb.Message, tc.wantMessage)
				}
				if eb.Param != tc.wantParam {
					t.Errorf("param = %q, want %q", eb.Param, tc.wantParam)
				}
				if called {
					t.Error("researcher must not be called for invalid query parameters")
				}
			})
		}
	})
}

func TestResearchContinuationQueryMismatchHTTP(t *testing.T) {
	t.Parallel()
	const secret = "http-research-continuation-secret"
	results := make([]provider.SearchResult, 7)
	for i := range results {
		url := fmt.Sprintf("https://pages.test/%02d", i+1)
		results[i] = provider.SearchResult{Title: fmt.Sprintf("Page %d", i+1), URL: url, Snippet: "snippet"}
	}
	searchCalls := 0
	searcher := searchFunc(func(_ context.Context, req search.Request) (*search.Response, error) {
		searchCalls++
		return &search.Response{Query: req.Query, ProviderUsed: "tavily", Results: results}, nil
	})
	extractor := researchExtractFunc(func(_ context.Context, url string, _ extract.ExtractOptions) (provider.ExtractResult, error) {
		return provider.ExtractResult{
			URL:     url,
			Title:   "Page",
			Content: "Scraped content for " + url + " " + strings.Repeat("body ", 20),
		}, nil
	})
	agg := research.NewAggregatorWithOptions(searcher, extractor, research.Options{CursorSecret: secret})
	srv := New(Options{Researcher: agg})

	rec := serve(t, srv, http.MethodPost, "/v1/research", strings.NewReader(`{"query":"alpha","scrape_top_n":7}`))
	assertJSONResponse(t, rec, http.StatusOK)
	var first research.Response
	decodeBody(t, rec.Body.Bytes(), &first)
	if first.Pagination == nil || first.Pagination.Cursor == "" {
		t.Fatalf("first response pagination = %+v, want cursor", first.Pagination)
	}
	cursorToken := first.Pagination.Cursor
	if searchCalls != 1 {
		t.Fatalf("search calls = %d, want 1", searchCalls)
	}

	rec = serve(t, srv, http.MethodPost, "/v1/research", strings.NewReader(`{"query":"beta","cursor":"`+cursorToken+`"}`))
	eb := assertErrorResponse(t, rec, http.StatusBadRequest, "invalid_request")
	if eb.Param != "query" {
		t.Errorf("param = %q, want query", eb.Param)
	}
	if eb.Message != "cursor does not match query" {
		t.Errorf("message = %q, want cursor does not match query", eb.Message)
	}
	if eb.Hint != "when paginating, send only cursor and optionally the matching query" {
		t.Errorf("hint = %q, want continuation hint", eb.Hint)
	}
	if eb.Retryable {
		t.Error("retryable = true, want false")
	}
	if searchCalls != 1 {
		t.Errorf("search calls after invalid continuation = %d, want 1", searchCalls)
	}
}

func TestResearchErrorMapping(t *testing.T) {
	t.Parallel()

	researchAllFailed := &search.AllFailedError{Errors: []search.ProviderError{
		{Provider: "tavily", Message: "tavily rate limited", Error: "HTTP 429", Code: provider.ErrorCodeRateLimited, Hint: "wait a minute", Retryable: true, RetryAfterSeconds: 20, StatusCode: 429},
		{Provider: "firecrawl", Message: "firecrawl unavailable", Error: "HTTP 503", Code: provider.ErrorCodeUpstreamUnavailable, Hint: "retry later", Retryable: false, RetryAfterSeconds: 5, StatusCode: 503},
	}}
	cases := []struct {
		name             string
		err              error
		wantStatus       int
		wantCode         string
		messageSub       string
		wantHint         string
		wantParam        string
		wantRetryable    bool
		wantRetryAfter   int
		wantProviderErrs []search.ProviderError
	}{
		{
			name:          "timed_out_message",
			err:           errors.New("Research timed out after 60s"),
			wantStatus:    http.StatusGatewayTimeout,
			wantCode:      "timeout",
			messageSub:    "timed out",
			wantHint:      "retry with fewer results or lower scrape_top_n",
			wantRetryable: true,
		},
		{
			name:          "deadline_exceeded",
			err:           fmt.Errorf("upstream: %w", context.DeadlineExceeded),
			wantStatus:    http.StatusGatewayTimeout,
			wantCode:      "timeout",
			messageSub:    "deadline exceeded",
			wantHint:      "retry with fewer results or lower scrape_top_n",
			wantRetryable: true,
		},
		{
			name:          "empty_query",
			err:           research.ErrEmptyQuery,
			wantStatus:    http.StatusBadRequest,
			wantCode:      "invalid_request",
			messageSub:    "query must not be empty",
			wantHint:      "provide a non-empty query string",
			wantRetryable: false,
		},
		{
			name:          "wrapped_empty_query",
			err:           wrappedTestError{prefix: "research", err: research.ErrEmptyQuery},
			wantStatus:    http.StatusBadRequest,
			wantCode:      "invalid_request",
			messageSub:    "query must not be empty",
			wantHint:      "provide a non-empty query string",
			wantRetryable: false,
		},
		{
			name:          "unsupported_mode_social",
			err:           &research.ModeError{Mode: "social"},
			wantStatus:    http.StatusBadRequest,
			wantCode:      "invalid_request",
			messageSub:    "social research is not available",
			wantHint:      "use one of: auto, web, news, docs, research, github, pdf",
			wantRetryable: false,
		},
		{
			name:          "unsupported_mode_other",
			err:           &research.ModeError{Mode: "bogus"},
			wantStatus:    http.StatusBadRequest,
			wantCode:      "invalid_request",
			messageSub:    `unsupported research mode "bogus"`,
			wantHint:      "use one of: auto, web, news, docs, research, github, pdf",
			wantRetryable: false,
		},
		{
			name:          "invalid_strategy",
			err:           &research.StrategyError{Strategy: "bogus"},
			wantStatus:    http.StatusBadRequest,
			wantCode:      "invalid_request",
			messageSub:    `invalid research strategy "bogus"`,
			wantHint:      "use strategy=auto, fast, balanced, verify, or deep",
			wantRetryable: false,
		},
		{
			name:          "synthesize_with_cursor",
			err:           research.ErrSynthesizeWithCursor,
			wantStatus:    http.StatusBadRequest,
			wantCode:      "invalid_request",
			messageSub:    "cannot synthesize with cursor",
			wantHint:      "start a new research request without a cursor or omit synthesize",
			wantRetryable: false,
		},
		{
			name:          "invalid_continuation_field",
			err:           &research.InvalidContinuationError{Param: "mode", Message: "mode cannot be combined with cursor", HintText: "when paginating, send only cursor and optionally the matching query"},
			wantStatus:    http.StatusBadRequest,
			wantCode:      "invalid_request",
			messageSub:    "mode cannot be combined with cursor",
			wantHint:      "when paginating, send only cursor and optionally the matching query",
			wantParam:     "mode",
			wantRetryable: false,
		},
		{
			name:          "wrapped_invalid_continuation_query",
			err:           wrappedTestError{prefix: "continue", err: &research.InvalidContinuationError{Param: "query", Message: "cursor does not match query", HintText: "when paginating, send only cursor and optionally the matching query"}},
			wantStatus:    http.StatusBadRequest,
			wantCode:      "invalid_request",
			messageSub:    "cursor does not match query",
			wantHint:      "when paginating, send only cursor and optionally the matching query",
			wantParam:     "query",
			wantRetryable: false,
		},
		{
			name:          "provider_error",
			err:           errors.New("Research failed: all search providers unavailable"),
			wantStatus:    http.StatusBadGateway,
			wantCode:      "provider_error",
			messageSub:    "all search providers unavailable",
			wantHint:      "",
			wantRetryable: false,
		},
		{
			name:             "all_failed_with_provider_errors",
			err:              researchAllFailed,
			wantStatus:       http.StatusBadGateway,
			wantCode:         "provider_error",
			messageSub:       "tavily: HTTP 429",
			wantHint:         "call trellis_health to inspect provider status, retry with strategy=fast, or specify a provider",
			wantRetryable:    true,
			wantRetryAfter:   5,
			wantProviderErrs: researchAllFailed.Errors,
		},
		{
			name:          "invalid_cursor",
			err:           research.ErrInvalidCursor,
			wantStatus:    http.StatusBadRequest,
			wantCode:      "invalid_cursor",
			messageSub:    "invalid cursor",
			wantHint:      "start a new research request without a cursor",
			wantRetryable: false,
		},
		{
			name:          "wrapped_invalid_cursor",
			err:           wrappedTestError{prefix: "continue", err: research.ErrInvalidCursor},
			wantStatus:    http.StatusBadRequest,
			wantCode:      "invalid_cursor",
			messageSub:    "invalid cursor",
			wantHint:      "start a new research request without a cursor",
			wantRetryable: false,
		},
		{
			name:          "cursor_expired",
			err:           research.ErrCursorExpired,
			wantStatus:    http.StatusGone,
			wantCode:      "cursor_expired",
			messageSub:    "cursor expired",
			wantHint:      "cursor expired; rerun research without a cursor",
			wantRetryable: false,
		},
		{
			name:          "synthesis_unavailable",
			err:           fmt.Errorf("%w: research synthesis is not configured", research.ErrSynthesisUnavailable),
			wantStatus:    http.StatusServiceUnavailable,
			wantCode:      "synthesis_unavailable",
			messageSub:    "research synthesis unavailable",
			wantHint:      "research synthesis is not configured; set synthesize=false",
			wantRetryable: false,
		},
		{
			name:          "search_no_providers",
			err:           fmt.Errorf("research search: %w", search.ErrNoProviders),
			wantStatus:    http.StatusServiceUnavailable,
			wantCode:      "no_providers",
			messageSub:    "no search providers configured",
			wantHint:      "configure at least one provider API key, then retry or call trellis_health",
			wantRetryable: false,
		},
		{
			name:          "search_unknown_provider",
			err:           wrappedTestError{prefix: "research search", err: &search.UnknownProviderError{Name: "bogus"}},
			wantStatus:    http.StatusBadRequest,
			wantCode:      "invalid_request",
			messageSub:    `unknown search provider "bogus"`,
			wantHint:      "use one of the configured provider names (call trellis_health or GET /v1/health to see them)",
			wantRetryable: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := New(Options{
				Researcher: researchFunc(func(context.Context, research.Request) (*research.Response, error) {
					return nil, tc.err
				}),
			})
			rec := serve(t, srv, http.MethodPost, "/v1/research", strings.NewReader(`{"query":"x"}`))
			eb := assertErrorResponse(t, rec, tc.wantStatus, tc.wantCode)
			if !strings.Contains(eb.Message, tc.messageSub) {
				t.Errorf("message = %q, want substring %q", eb.Message, tc.messageSub)
			}
			if eb.Hint != tc.wantHint {
				t.Errorf("hint = %q, want %q", eb.Hint, tc.wantHint)
			}
			if eb.Param != tc.wantParam {
				t.Errorf("param = %q, want %q", eb.Param, tc.wantParam)
			}
			if eb.Retryable != tc.wantRetryable {
				t.Errorf("retryable = %v, want %v", eb.Retryable, tc.wantRetryable)
			}
			if eb.RetryAfterSeconds != tc.wantRetryAfter {
				t.Errorf("retry_after_seconds = %d, want %d", eb.RetryAfterSeconds, tc.wantRetryAfter)
			}
			if len(tc.wantProviderErrs) == 0 {
				if len(eb.ProviderErrors) != 0 {
					t.Errorf("provider_errors = %+v, want none", eb.ProviderErrors)
				}
			} else if !reflect.DeepEqual(eb.ProviderErrors, tc.wantProviderErrs) {
				t.Errorf("provider_errors = %+v, want %+v", eb.ProviderErrors, tc.wantProviderErrs)
			}
		})
	}
}

func TestGenericErrorEnvelopeFields(t *testing.T) {
	t.Parallel()

	noopSearcher := searchFunc(func(context.Context, search.Request) (*search.Response, error) {
		return &search.Response{Results: []provider.SearchResult{}}, nil
	})
	cases := []struct {
		name          string
		build         func() *Server
		method        string
		target        string
		body          string
		wantStatus    int
		wantCode      string
		wantRetryable bool
	}{
		{
			name:       "invalid_json",
			build:      func() *Server { return New(Options{Searcher: noopSearcher}) },
			method:     http.MethodPost,
			target:     "/v1/search",
			body:       `{"query":`,
			wantStatus: http.StatusBadRequest,
			wantCode:   "invalid_json",
		},
		{
			name:       "invalid_query_parameter",
			build:      func() *Server { return New(Options{Searcher: noopSearcher}) },
			method:     http.MethodGet,
			target:     "/v1/search?q=x&max_results=abc",
			wantStatus: http.StatusBadRequest,
			wantCode:   "invalid_request",
		},
		{
			name:       "payload_too_large",
			build:      func() *Server { return New(Options{Searcher: noopSearcher, MaxBodyBytes: 4}) },
			method:     http.MethodPost,
			target:     "/v1/search",
			body:       `{"query":"too large"}`,
			wantStatus: http.StatusRequestEntityTooLarge,
			wantCode:   "payload_too_large",
		},
		{
			name:       "method_not_allowed",
			build:      func() *Server { return New(Options{}) },
			method:     http.MethodDelete,
			target:     "/v1/search",
			wantStatus: http.StatusMethodNotAllowed,
			wantCode:   "method_not_allowed",
		},
		{
			name:       "not_found",
			build:      func() *Server { return New(Options{}) },
			method:     http.MethodGet,
			target:     "/v1/unknown",
			wantStatus: http.StatusNotFound,
			wantCode:   "not_found",
		},
		{
			name:          "service_unavailable_is_not_retryable",
			build:         func() *Server { return New(Options{}) },
			method:        http.MethodGet,
			target:        "/v1/search?q=x",
			wantStatus:    http.StatusServiceUnavailable,
			wantCode:      "unavailable",
			wantRetryable: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var body io.Reader
			if tc.body != "" {
				body = strings.NewReader(tc.body)
			}
			rec := serve(t, tc.build(), tc.method, tc.target, body)
			assertJSONResponse(t, rec, tc.wantStatus)
			var raw struct {
				Error     *string `json:"error"`
				Code      *string `json:"code"`
				Message   *string `json:"message"`
				Status    *int    `json:"status"`
				Retryable *bool   `json:"retryable"`
				Hint      *string `json:"hint"`
			}
			decodeBody(t, rec.Body.Bytes(), &raw)
			if raw.Error == nil || *raw.Error != tc.wantCode {
				t.Errorf("error = %v, want %q; body: %s", raw.Error, tc.wantCode, rec.Body.Bytes())
			}
			if raw.Code == nil || *raw.Code != tc.wantCode {
				t.Errorf("code = %v, want %q; body: %s", raw.Code, tc.wantCode, rec.Body.Bytes())
			}
			if raw.Message == nil || *raw.Message == "" {
				t.Errorf("message = %v, want non-empty; body: %s", raw.Message, rec.Body.Bytes())
			}
			if raw.Status == nil || *raw.Status != tc.wantStatus {
				t.Errorf("status = %v, want %d; body: %s", raw.Status, tc.wantStatus, rec.Body.Bytes())
			}
			if raw.Retryable == nil || *raw.Retryable != tc.wantRetryable {
				t.Errorf("retryable = %v, want %v; body: %s", raw.Retryable, tc.wantRetryable, rec.Body.Bytes())
			}
			if raw.Hint != nil {
				t.Errorf("hint = %q, want omitted; body: %s", *raw.Hint, rec.Body.Bytes())
			}
		})
	}
}

func TestErrorRetryability(t *testing.T) {
	t.Parallel()

	t.Run("deterministic_503_is_not_retryable", func(t *testing.T) {
		cases := []struct {
			name       string
			srv        *Server
			method     string
			target     string
			body       string
			wantStatus int
			wantCode   string
		}{
			{
				name:       "route_unavailable",
				srv:        New(Options{}),
				method:     http.MethodGet,
				target:     "/v1/route?q=x",
				wantStatus: http.StatusServiceUnavailable,
				wantCode:   "unavailable",
			},
			{
				name:       "map_unavailable",
				srv:        New(Options{}),
				method:     http.MethodPost,
				target:     "/v1/map",
				body:       `{"url":"https://a.example/"}`,
				wantStatus: http.StatusServiceUnavailable,
				wantCode:   "unavailable",
			},
			{
				name: "map_no_providers",
				srv: New(Options{Mapper: mapFunc(func(context.Context, extract.MapRequest) (*extract.MapResponse, error) {
					return nil, extract.ErrNoProviders
				})}),
				method:     http.MethodPost,
				target:     "/v1/map",
				body:       `{"url":"https://a.example/"}`,
				wantStatus: http.StatusServiceUnavailable,
				wantCode:   "no_providers",
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				var body io.Reader
				if tc.body != "" {
					body = strings.NewReader(tc.body)
				}
				rec := serve(t, tc.srv, tc.method, tc.target, body)
				eb := assertErrorResponse(t, rec, tc.wantStatus, tc.wantCode)
				if eb.Retryable {
					t.Errorf("retryable = true, want false; body: %s", rec.Body.Bytes())
				}
			})
		}
	})

	t.Run("transient_timeout_is_retryable", func(t *testing.T) {
		srv := New(Options{Searcher: searchFunc(func(context.Context, search.Request) (*search.Response, error) {
			return nil, context.DeadlineExceeded
		})})
		rec := serve(t, srv, http.MethodPost, "/v1/search", strings.NewReader(`{"query":"x"}`))
		eb := assertErrorResponse(t, rec, http.StatusGatewayTimeout, "timeout")
		if !eb.Retryable {
			t.Error("timeout retryable = false, want true")
		}
	})
}

func TestPanicAfterResponseStarted(t *testing.T) {
	t.Parallel()
	srv := New(Options{
		Logger: discardLogger(),
		MCPHandler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusAccepted)
			_, _ = w.Write([]byte("partial"))
			panic("late panic")
		}),
	})
	rec := serve(t, srv, http.MethodPost, "/mcp", strings.NewReader(`{}`))
	if rec.Code != http.StatusAccepted {
		t.Errorf("status = %d, want 202", rec.Code)
	}
	if got := rec.Body.String(); got != "partial" {
		t.Errorf("body = %q, want partial response untouched", got)
	}
}

func TestCaptureWriterUnwrap(t *testing.T) {
	t.Parallel()
	base := httptest.NewRecorder()
	cw := &captureWriter{w: base}
	if got := cw.Unwrap(); got != base {
		t.Errorf("Unwrap() = %v, want underlying writer", got)
	}
}

func TestPanicRecovery(t *testing.T) {
	t.Parallel()

	logger := discardLogger()

	cases := []struct {
		name       string
		panicValue string
		build      func(logger *slog.Logger) *Server
		method     string
		target     string
		body       string
	}{
		{
			name:       "searcher_panic",
			panicValue: "search boom detail",
			build: func(logger *slog.Logger) *Server {
				return New(Options{Logger: logger, Searcher: searchFunc(func(context.Context, search.Request) (*search.Response, error) {
					panic("search boom detail")
				})})
			},
			method: http.MethodPost,
			target: "/v1/search",
			body:   `{"query":"x"}`,
		},
		{
			name:       "extractor_panic",
			panicValue: "extract boom detail",
			build: func(logger *slog.Logger) *Server {
				return New(Options{Logger: logger, Extractor: extractFunc(func(context.Context, extract.Request) (*extract.Response, error) {
					panic("extract boom detail")
				})})
			},
			method: http.MethodPost,
			target: "/v1/extract",
			body:   `{"urls":["https://a.example/"]}`,
		},
		{
			name:       "researcher_panic",
			panicValue: "research boom detail",
			build: func(logger *slog.Logger) *Server {
				return New(Options{Logger: logger, Researcher: researchFunc(func(context.Context, research.Request) (*research.Response, error) {
					panic("research boom detail")
				})})
			},
			method: http.MethodPost,
			target: "/v1/research",
			body:   `{"query":"x"}`,
		},
		{
			name:       "mcp_handler_panic",
			panicValue: "mcp boom detail",
			build: func(logger *slog.Logger) *Server {
				return New(Options{Logger: logger, MCPHandler: http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
					panic("mcp boom detail")
				})})
			},
			method: http.MethodPost,
			target: "/mcp",
			body:   `{}`,
		},
		{
			name:       "health_panic",
			panicValue: "health boom detail",
			build: func(logger *slog.Logger) *Server {
				return New(Options{Logger: logger, Health: func(context.Context) []provider.HealthStatus {
					panic("health boom detail")
				}})
			},
			method: http.MethodGet,
			target: "/v1/health",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := tc.build(logger)
			var body io.Reader
			if tc.body != "" {
				body = strings.NewReader(tc.body)
			}
			rec := serve(t, srv, tc.method, tc.target, body)
			eb := assertErrorResponse(t, rec, http.StatusInternalServerError, "internal_error")
			if eb.Message != "internal server error" {
				t.Errorf("message = %q, want %q", eb.Message, "internal server error")
			}
			if strings.Contains(rec.Body.String(), tc.panicValue) {
				t.Errorf("panic detail leaked: %s", rec.Body.String())
			}
		})
	}
}

// --- encoder parity ---

type parityRouteDebug struct {
	Intent   string `json:"intent"`
	Strategy string `json:"strategy"`
	Reason   string `json:"reason"`
	Fallback *bool  `json:"fallback,omitempty"`
}

type parityMapResult struct {
	URL         string `json:"url"`
	Title       string `json:"title,omitempty"`
	Description string `json:"description,omitempty"`
}

type parityMapResponse struct {
	URL      string            `json:"url"`
	Provider string            `json:"provider"`
	Results  []parityMapResult `json:"results"`
}

func toParityMapResponse(resp *extract.MapResponse) parityMapResponse {
	out := parityMapResponse{
		URL:      resp.URL,
		Provider: resp.Provider,
		Results:  make([]parityMapResult, len(resp.Results)),
	}
	for i, r := range resp.Results {
		out.Results[i] = parityMapResult{URL: r.URL, Title: r.Title, Description: r.Description}
	}
	return out
}

type paritySearchResult struct {
	Title          string   `json:"title"`
	URL            string   `json:"url"`
	Snippet        string   `json:"snippet,omitempty"`
	Content        string   `json:"content,omitempty"`
	Published      string   `json:"published,omitempty"`
	Author         string   `json:"author,omitempty"`
	Score          *float64 `json:"score,omitempty"`
	Source         string   `json:"source,omitempty"`
	Provider       string   `json:"provider,omitempty"`
	Corroboration  *int     `json:"corroboration,omitempty"`
	CorroboratedBy []string `json:"corroborated_by,omitempty"`
}

func toParitySearchResult(r provider.SearchResult) paritySearchResult {
	out := paritySearchResult{
		Title:          r.Title,
		URL:            r.URL,
		Snippet:        r.Snippet,
		Content:        r.Content,
		Published:      r.Published,
		Author:         r.Author,
		Source:         r.Source,
		Provider:       r.Provider,
		CorroboratedBy: r.CorroboratedBy,
	}
	if r.Score != 0 {
		out.Score = new(r.Score)
	}
	if r.Corroboration != 0 {
		out.Corroboration = new(r.Corroboration)
	}
	return out
}

type parityCitation struct {
	Title   string   `json:"title"`
	URL     string   `json:"url"`
	Snippet string   `json:"snippet,omitempty"`
	Content string   `json:"content,omitempty"`
	Score   *float64 `json:"score,omitempty"`
}

func toParityCitation(c provider.Citation) parityCitation {
	out := parityCitation{Title: c.Title, URL: c.URL, Snippet: c.Snippet, Content: c.Content}
	if c.Score != 0 {
		out.Score = new(c.Score)
	}
	return out
}

type paritySearchProviderError struct {
	Provider          string             `json:"provider"`
	Message           string             `json:"message"`
	Error             string             `json:"error"`
	Code              provider.ErrorCode `json:"code"`
	Hint              string             `json:"hint,omitempty"`
	Detail            string             `json:"detail,omitempty"`
	Retryable         bool               `json:"retryable"`
	RetryAfterSeconds *int               `json:"retry_after_seconds,omitempty"`
	StatusCode        *int               `json:"status_code,omitempty"`
	UpstreamCode      string             `json:"upstream_code,omitempty"`
	RequestID         string             `json:"request_id,omitempty"`
	Param             string             `json:"param,omitempty"`
	DocsURL           string             `json:"docs_url,omitempty"`
}

func toParitySearchProviderErrors(errs []search.ProviderError) []paritySearchProviderError {
	out := make([]paritySearchProviderError, len(errs))
	for i, e := range errs {
		out[i] = paritySearchProviderError{
			Provider:     e.Provider,
			Message:      e.Message,
			Error:        e.Error,
			Code:         e.Code,
			Hint:         e.Hint,
			Detail:       e.Detail,
			Retryable:    e.Retryable,
			UpstreamCode: e.UpstreamCode,
			RequestID:    e.RequestID,
			Param:        e.Param,
			DocsURL:      e.DocsURL,
		}
		if e.RetryAfterSeconds != 0 {
			out[i].RetryAfterSeconds = new(e.RetryAfterSeconds)
		}
		if e.StatusCode != 0 {
			out[i].StatusCode = new(e.StatusCode)
		}
	}
	return out
}

type paritySearchResponse struct {
	Query          string                      `json:"query"`
	ProviderUsed   string                      `json:"provider_used"`
	Results        []paritySearchResult        `json:"results"`
	Answer         string                      `json:"answer,omitempty"`
	Citations      []parityCitation            `json:"citations,omitempty"`
	RouteDebug     *parityRouteDebug           `json:"route_debug,omitempty"`
	ProviderErrors []paritySearchProviderError `json:"provider_errors,omitempty"`
}

func toParitySearchResponse(resp *search.Response) paritySearchResponse {
	out := paritySearchResponse{
		Query:        resp.Query,
		ProviderUsed: resp.ProviderUsed,
		Results:      make([]paritySearchResult, len(resp.Results)),
		Answer:       resp.Answer,
	}
	for i, r := range resp.Results {
		out.Results[i] = toParitySearchResult(r)
	}
	if len(resp.Citations) > 0 {
		out.Citations = make([]parityCitation, len(resp.Citations))
		for i, c := range resp.Citations {
			out.Citations[i] = toParityCitation(c)
		}
	}
	if len(resp.ProviderErrors) > 0 {
		out.ProviderErrors = toParitySearchProviderErrors(resp.ProviderErrors)
	}
	if resp.RouteDebug != nil {
		out.RouteDebug = &parityRouteDebug{
			Intent:   resp.RouteDebug.Intent,
			Strategy: resp.RouteDebug.Strategy,
			Reason:   resp.RouteDebug.Reason,
		}
		if resp.RouteDebug.Fallback {
			out.RouteDebug.Fallback = new(true)
		}
	}
	return out
}

type parityExtractResult struct {
	URL         string             `json:"url"`
	Title       string             `json:"title,omitempty"`
	Description string             `json:"description,omitempty"`
	Language    string             `json:"language,omitempty"`
	Content     string             `json:"content"`
	JSON        stdjson.RawMessage `json:"json,omitempty"`
	Truncated   *bool              `json:"truncated,omitempty"`
	Provider    string             `json:"provider"`
	Warnings    []string           `json:"warnings,omitempty"`
}

type parityExtractAttempt struct {
	Provider          string             `json:"provider,omitempty"`
	Message           string             `json:"message"`
	Detail            string             `json:"detail,omitempty"`
	Code              provider.ErrorCode `json:"code"`
	Hint              string             `json:"hint,omitempty"`
	Retryable         bool               `json:"retryable"`
	RetryAfterSeconds *int               `json:"retry_after_seconds,omitempty"`
	StatusCode        *int               `json:"status_code,omitempty"`
	UpstreamCode      string             `json:"upstream_code,omitempty"`
	RequestID         string             `json:"request_id,omitempty"`
	Param             string             `json:"param,omitempty"`
	DocsURL           string             `json:"docs_url,omitempty"`
}

func toParityExtractAttempts(attempts []provider.ErrorInfo) []parityExtractAttempt {
	out := make([]parityExtractAttempt, len(attempts))
	for i, a := range attempts {
		out[i] = parityExtractAttempt{
			Provider:     a.Provider,
			Message:      a.Message,
			Detail:       a.Detail,
			Code:         a.Code,
			Hint:         a.Hint,
			Retryable:    a.Retryable,
			UpstreamCode: a.UpstreamCode,
			RequestID:    a.RequestID,
			Param:        a.Param,
			DocsURL:      a.DocsURL,
		}
		if a.RetryAfterSeconds != 0 {
			out[i].RetryAfterSeconds = new(a.RetryAfterSeconds)
		}
		if a.StatusCode != 0 {
			out[i].StatusCode = new(a.StatusCode)
		}
	}
	return out
}

type parityExtractError struct {
	URL               string                 `json:"url"`
	Message           string                 `json:"message"`
	Error             string                 `json:"error"`
	Provider          string                 `json:"provider,omitempty"`
	Code              provider.ErrorCode     `json:"code"`
	Hint              string                 `json:"hint,omitempty"`
	Retryable         bool                   `json:"retryable"`
	RetryAfterSeconds *int                   `json:"retry_after_seconds,omitempty"`
	StatusCode        *int                   `json:"status_code,omitempty"`
	Attempts          []parityExtractAttempt `json:"attempts,omitempty"`
}

type parityExtractResponse struct {
	Results           []parityExtractResult `json:"results"`
	Errors            []parityExtractError  `json:"errors,omitempty"`
	Error             string                `json:"error,omitempty"`
	Code              string                `json:"code,omitempty"`
	Message           string                `json:"message,omitempty"`
	Status            *int                  `json:"status,omitempty"`
	Hint              string                `json:"hint,omitempty"`
	Retryable         *bool                 `json:"retryable,omitempty"`
	RetryAfterSeconds *int                  `json:"retry_after_seconds,omitempty"`
	DocsURL           string                `json:"docs_url,omitempty"`
}

func toParityExtractResponse(resp *extract.Response) parityExtractResponse {
	out := parityExtractResponse{Results: make([]parityExtractResult, len(resp.Results))}
	for i, r := range resp.Results {
		pr := parityExtractResult{
			URL:         r.URL,
			Title:       r.Title,
			Description: r.Description,
			Language:    r.Language,
			Content:     r.Content,
			JSON:        r.JSON,
			Provider:    r.Provider,
		}
		if r.Truncated {
			pr.Truncated = new(true)
		}
		if len(r.Warnings) > 0 {
			pr.Warnings = append([]string(nil), r.Warnings...)
		}
		out.Results[i] = pr
	}
	if len(resp.Errors) > 0 {
		out.Errors = make([]parityExtractError, len(resp.Errors))
		for i, e := range resp.Errors {
			pe := parityExtractError{
				URL:       e.URL,
				Message:   e.Message,
				Error:     e.Error,
				Provider:  e.Provider,
				Code:      e.Code,
				Hint:      e.Hint,
				Retryable: e.Retryable,
			}
			if e.RetryAfterSeconds != 0 {
				pe.RetryAfterSeconds = new(e.RetryAfterSeconds)
			}
			if e.StatusCode != 0 {
				pe.StatusCode = new(e.StatusCode)
			}
			if len(e.Attempts) > 0 {
				pe.Attempts = toParityExtractAttempts(e.Attempts)
			}
			out.Errors[i] = pe
		}
	}
	if len(resp.Results) == 0 && len(resp.Errors) > 0 {
		retryable := false
		retryAfter := 0
		for i := range resp.Errors {
			if resp.Errors[i].Retryable {
				retryable = true
			}
			if r := resp.Errors[i].RetryAfterSeconds; r > 0 && (retryAfter == 0 || r < retryAfter) {
				retryAfter = r
			}
		}
		out.Error = "provider_error"
		out.Code = "provider_error"
		out.Message = "no URL could be extracted"
		out.Status = new(http.StatusBadGateway)
		out.Hint = "check the per-URL errors and provider health, or retry only the failed URLs"
		out.Retryable = new(retryable)
		if retryAfter > 0 {
			out.RetryAfterSeconds = new(retryAfter)
		}
		docsURL := provider.ErrorsDocsURL
		for i := range resp.Errors {
			if resp.Errors[i].Code != "" {
				docsURL = provider.ErrorsDocsURL + "#" + string(resp.Errors[i].Code)
				break
			}
		}
		out.DocsURL = docsURL
	}
	return out
}

type parityScrapedPage struct {
	URL               string             `json:"url"`
	Title             string             `json:"title,omitempty"`
	Content           string             `json:"content,omitempty"`
	Excerpt           string             `json:"excerpt,omitempty"`
	Provider          string             `json:"provider,omitempty"`
	Truncated         *bool              `json:"truncated,omitempty"`
	Warnings          []string           `json:"warnings,omitempty"`
	Error             string             `json:"error,omitempty"`
	ErrorCode         provider.ErrorCode `json:"error_code,omitempty"`
	ErrorHint         string             `json:"error_hint,omitempty"`
	Retryable         *bool              `json:"retryable,omitempty"`
	RetryAfterSeconds *int               `json:"retry_after_seconds,omitempty"`
}

type parityEvidence struct {
	Summary            string   `json:"summary,omitempty"`
	ProvidersConsulted []string `json:"providers_consulted,omitempty"`
	Partial            *bool    `json:"partial,omitempty"`
}

type parityPagination struct {
	Page     int     `json:"page"`
	PageSize int     `json:"page_size"`
	HasMore  bool    `json:"has_more"`
	Total    *int    `json:"total,omitempty"`
	Cursor   *string `json:"cursor,omitempty"`
}

type parityResearchResponse struct {
	Query          string                      `json:"query"`
	WebResults     []paritySearchResult        `json:"web_results"`
	ScrapedPages   []parityScrapedPage         `json:"scraped_pages,omitempty"`
	Citations      []parityCitation            `json:"citations,omitempty"`
	ProviderErrors []paritySearchProviderError `json:"provider_errors,omitempty"`
	Evidence       *parityEvidence             `json:"evidence,omitzero"`
	Pagination     *parityPagination           `json:"pagination,omitempty"`
	Answer         string                      `json:"answer,omitempty"`
}

func toParityResearchResponse(resp *research.Response) parityResearchResponse {
	out := parityResearchResponse{
		Query:      resp.Query,
		WebResults: make([]paritySearchResult, len(resp.WebResults)),
	}
	for i, r := range resp.WebResults {
		out.WebResults[i] = toParitySearchResult(r)
	}
	if len(resp.ScrapedPages) > 0 {
		out.ScrapedPages = make([]parityScrapedPage, len(resp.ScrapedPages))
		for i, page := range resp.ScrapedPages {
			out.ScrapedPages[i] = parityScrapedPage{
				URL:       page.URL,
				Title:     page.Title,
				Content:   page.Content,
				Excerpt:   page.Excerpt,
				Provider:  page.Provider,
				Error:     page.Error,
				ErrorCode: page.ErrorCode,
				ErrorHint: page.ErrorHint,
			}
			if page.Truncated {
				out.ScrapedPages[i].Truncated = new(true)
			}
			if len(page.Warnings) > 0 {
				out.ScrapedPages[i].Warnings = append([]string(nil), page.Warnings...)
			}
			if page.Retryable {
				out.ScrapedPages[i].Retryable = new(true)
			}
			if page.RetryAfterSeconds != 0 {
				out.ScrapedPages[i].RetryAfterSeconds = new(page.RetryAfterSeconds)
			}
		}
	}
	if len(resp.Citations) > 0 {
		out.Citations = make([]parityCitation, len(resp.Citations))
		for i, c := range resp.Citations {
			out.Citations[i] = toParityCitation(c)
		}
	}
	if len(resp.ProviderErrors) > 0 {
		out.ProviderErrors = toParitySearchProviderErrors(resp.ProviderErrors)
	}
	if resp.Evidence != nil {
		ev := &parityEvidence{Summary: resp.Evidence.Summary}
		if len(resp.Evidence.ProvidersConsulted) > 0 {
			ev.ProvidersConsulted = append([]string(nil), resp.Evidence.ProvidersConsulted...)
		}
		if resp.Evidence.Partial {
			ev.Partial = new(true)
		}
		out.Evidence = ev
	}
	if resp.Pagination != nil {
		pg := &parityPagination{
			Page:     resp.Pagination.Page,
			PageSize: resp.Pagination.PageSize,
			HasMore:  resp.Pagination.HasMore,
		}
		if resp.Pagination.Total > 0 {
			pg.Total = new(resp.Pagination.Total)
		}
		if resp.Pagination.Cursor != "" {
			pg.Cursor = new(resp.Pagination.Cursor)
		}
		out.Pagination = pg
	}
	out.Answer = resp.Answer
	return out
}

type parityProviderExplanation struct {
	Name         string  `json:"name"`
	Search       bool    `json:"search"`
	Extract      bool    `json:"extract"`
	Healthy      bool    `json:"healthy"`
	HealthScore  float64 `json:"health_score"`
	CircuitState *string `json:"circuit_state,omitempty"`
	CostPerCall  float64 `json:"cost_per_call"`
	Weight       float64 `json:"weight"`
	Eligible     bool    `json:"eligible"`
}

type parityRouteExplanation struct {
	Query          string                      `json:"query"`
	Intent         string                      `json:"intent"`
	Strategy       string                      `json:"strategy"`
	Provider       string                      `json:"provider"`
	Reason         string                      `json:"reason"`
	IncludeContent bool                        `json:"include_content"`
	BlendProviders []string                    `json:"blend_providers,omitempty"`
	FallbackChain  []string                    `json:"fallback_chain,omitempty"`
	Providers      []parityProviderExplanation `json:"providers"`
}

func toParityRouteExplanation(explanation *search.RouteExplanation) parityRouteExplanation {
	out := parityRouteExplanation{
		Query:          explanation.Query,
		Intent:         explanation.Intent,
		Strategy:       explanation.Strategy,
		Provider:       explanation.Provider,
		Reason:         explanation.Reason,
		IncludeContent: explanation.IncludeContent,
		Providers:      make([]parityProviderExplanation, len(explanation.Providers)),
	}
	if len(explanation.BlendProviders) > 0 {
		out.BlendProviders = append([]string(nil), explanation.BlendProviders...)
	}
	if len(explanation.FallbackChain) > 0 {
		out.FallbackChain = append([]string(nil), explanation.FallbackChain...)
	}
	for i, p := range explanation.Providers {
		pp := parityProviderExplanation{
			Name:        p.Name,
			Search:      p.Search,
			Extract:     p.Extract,
			Healthy:     p.Healthy,
			HealthScore: p.HealthScore,
			CostPerCall: p.CostPerCall,
			Weight:      p.Weight,
			Eligible:    p.Eligible,
		}
		if p.CircuitState != "" {
			pp.CircuitState = new(p.CircuitState)
		}
		out.Providers[i] = pp
	}
	return out
}

type parityHealthStatus struct {
	Name          string   `json:"name"`
	Configured    bool     `json:"configured"`
	AvailableKeys int      `json:"available_keys"`
	Status        string   `json:"status"`
	HealthScore   *float64 `json:"health_score,omitempty"`
	CircuitState  string   `json:"circuit_state,omitempty"`
	Search        *bool    `json:"search,omitempty"`
	Extract       *bool    `json:"extract,omitempty"`
	Map           *bool    `json:"map,omitempty"`
}

func toParityHealthStatus(s provider.HealthStatus) parityHealthStatus {
	out := parityHealthStatus{
		Name:          s.Name,
		Configured:    s.Configured,
		AvailableKeys: s.AvailableKeys,
		Status:        s.Status,
		CircuitState:  s.CircuitState,
	}
	if s.HealthScore != 0 {
		out.HealthScore = new(s.HealthScore)
	}
	if s.Search {
		out.Search = new(true)
	}
	if s.Extract {
		out.Extract = new(true)
	}
	if s.Map {
		out.Map = new(true)
	}
	return out
}

type parityHealthResponse struct {
	Healthy   bool                 `json:"healthy"`
	Providers []parityHealthStatus `json:"providers"`
}

type parityProvidersResponse struct {
	Providers []parityHealthStatus `json:"providers"`
}

func parityStatuses(statuses []provider.HealthStatus) []parityHealthStatus {
	out := make([]parityHealthStatus, len(statuses))
	for i, s := range statuses {
		out[i] = toParityHealthStatus(s)
	}
	return out
}

type parityError struct {
	Error   string `json:"error"`
	Message string `json:"message"`
}

type parityAPIError struct {
	Error             string `json:"error"`
	Code              string `json:"code"`
	Message           string `json:"message"`
	Status            *int   `json:"status,omitempty"`
	Retryable         bool   `json:"retryable"`
	RetryAfterSeconds *int   `json:"retry_after_seconds,omitempty"`
	Hint              string `json:"hint,omitempty"`
	RequestID         string `json:"request_id,omitempty"`
	Param             string `json:"param,omitempty"`
	DocsURL           string `json:"docs_url,omitempty"`
	UpstreamCode      string `json:"upstream_code,omitempty"`
	ProviderErrors    any    `json:"provider_errors,omitempty"`
	Attempts          any    `json:"attempts,omitempty"`
}

func toParityAPIError(e apiErrorEnvelope) parityAPIError {
	code := e.Code
	if code == "" {
		code = "internal_error"
	}
	out := parityAPIError{
		Error:        code,
		Code:         code,
		Message:      e.Message,
		Retryable:    e.Retryable,
		Hint:         e.Hint,
		RequestID:    e.RequestID,
		Param:        e.Param,
		DocsURL:      e.DocsURL,
		UpstreamCode: e.UpstreamCode,
	}
	if e.Status != 0 {
		out.Status = new(e.Status)
	}
	if e.RetryAfterSeconds != 0 {
		out.RetryAfterSeconds = new(e.RetryAfterSeconds)
	}
	if len(e.ProviderErrors) > 0 {
		out.ProviderErrors = toParitySearchProviderErrors(e.ProviderErrors)
	} else if len(e.Attempts) > 0 {
		out.Attempts = toParityExtractAttempts(e.Attempts)
	}
	return out
}

func assertEncoderParity(t *testing.T, got []byte, want any) {
	t.Helper()
	wantJSON, err := json.Marshal(want)
	if err != nil {
		t.Fatalf("marshal reference: %v", err)
	}
	assertNoRawControlChars(t, got)
	assertSemanticEqualJSON(t, got, wantJSON)
}

func TestAppendFloatNonFinite(t *testing.T) {
	t.Parallel()
	for _, v := range []float64{math.NaN(), math.Inf(1), math.Inf(-1)} {
		if got := string(appendFloat(nil, v)); got != "null" {
			t.Errorf("appendFloat(%v) = %q, want null", v, got)
		}
	}
	if got := string(appendFloat(nil, 1.25)); got != "1.25" {
		t.Errorf("appendFloat(1.25) = %q, want 1.25", got)
	}
}

func TestTelemetryRateLimitedIndependentOfRetryAfter(t *testing.T) {
	t.Parallel()
	ev := &telemetry.Event{}
	ctx := withTelemetryEvent(context.Background(), ev)
	recordTelemetryAPIError(ctx, "rate_limited", "rate limited", "tavily=rate_limited(status=429,retry_after=10s)",
		http.StatusBadRequest, 10, 1, false)
	if !ev.RateLimited {
		t.Error("rate_limited code without retry_after must set RateLimited")
	}
	if ev.Error != "rate limited" || ev.ErrorCode != "rate_limited" ||
		ev.ProviderErrorDetails != "tavily=rate_limited(status=429,retry_after=10s)" ||
		ev.ProviderErrors != 1 || ev.RetryAfterSeconds != 10 {
		t.Errorf("recorded event = %+v, want message/code/details/provider errors/retry after", ev)
	}

	ev = &telemetry.Event{}
	ctx = withTelemetryEvent(context.Background(), ev)
	recordTelemetryAPIError(ctx, "other", "other failure", "", http.StatusTooManyRequests, 0, 0, false)
	if !ev.RateLimited {
		t.Error("429 status without retry_after must set RateLimited")
	}
	if ev.Error != "other failure" || ev.ErrorCode != "other" || ev.ProviderErrorDetails != "" {
		t.Errorf("recorded event = %+v, want Error=message and ErrorCode=code", ev)
	}

	ev = &telemetry.Event{}
	ctx = withTelemetryEvent(context.Background(), ev)
	recordTelemetryAPIError(ctx, "fallback_code", "", "", http.StatusBadRequest, 0, 0, false)
	if ev.Error != "fallback_code" || ev.ErrorCode != "fallback_code" {
		t.Errorf("empty message event = %+v, want Error fallback to code", ev)
	}
}

func TestEncoderParity(t *testing.T) {
	t.Parallel()

	special := "quote \" backslash \\ newline \n tab \t cr \r ctrl \x01 \x1f html <b>&amp;</b> unicode 日本語 🚀"

	t.Run("search_response", func(t *testing.T) {
		cases := []struct {
			name string
			resp *search.Response
		}{
			{
				name: "empty_results",
				resp: &search.Response{
					Query:          "plain query",
					Results:        []provider.SearchResult{},
					ProviderErrors: []search.ProviderError{},
				},
			},
			{
				name: "optional_zero_fields_and_scores",
				resp: &search.Response{
					Query: "",
					Results: []provider.SearchResult{
						{Title: "Only Title And URL", URL: "https://example.com/plain"},
						{Title: "Empty corroboration list", URL: "https://example.com/empty-corr", CorroboratedBy: []string{}},
						{
							Title:          "All Fields",
							URL:            "https://example.com/full",
							Snippet:        "snippet",
							Content:        "content",
							Published:      "2025-12-31",
							Author:         "Author",
							Score:          0.75,
							Source:         "web",
							Provider:       "tavily",
							Corroboration:  2,
							CorroboratedBy: []string{"tavily", "exa"},
						},
						{Title: "Tiny score", URL: "https://example.com/tiny", Score: 1.0 / 60.0},
						{Title: "Whole score", URL: "https://example.com/whole", Score: 1},
						{Title: "Negative score", URL: "https://example.com/neg", Score: -2.5},
					},
				},
			},
			{
				name: "route_debug_only_fallback",
				resp: &search.Response{
					Query:      "fallback only",
					Results:    []provider.SearchResult{},
					RouteDebug: &search.RouteDebug{},
				},
			},
			{
				name: "answer_citations_route_debug_provider_errors",
				resp: &search.Response{
					Query:        "rich query",
					ProviderUsed: "blended(tavily+firecrawl)",
					Results: []provider.SearchResult{{
						Title:          "Rich Result",
						URL:            "https://example.com/rich",
						Snippet:        "rich snippet",
						Score:          0.5,
						Provider:       "firecrawl",
						Source:         "web",
						Corroboration:  2,
						CorroboratedBy: []string{"tavily", "firecrawl"},
					}},
					Answer: "synthesized answer",
					Citations: []provider.Citation{
						{Title: "Rich Result", URL: "https://example.com/rich", Snippet: "rich snippet", Content: "citation content", Score: 0.5},
						{Title: "Second", URL: "https://example.com/second"},
					},
					RouteDebug: &search.RouteDebug{
						Intent:   "factual",
						Strategy: "balanced",
						Reason:   "Blended tavily+firecrawl",
						Fallback: true,
					},
					ProviderErrors: []search.ProviderError{
						{
							Provider:          "firecrawl",
							Message:           "Firecrawl is temporarily unavailable",
							Error:             "HTTP 500",
							Code:              provider.ErrorCodeUpstreamUnavailable,
							Hint:              "retry in a moment",
							Retryable:         true,
							RetryAfterSeconds: 5,
							StatusCode:        500,
						},
						{
							Provider:  "exa",
							Message:   "Exa is not configured",
							Error:     "missing API key",
							Code:      provider.ErrorCodeNotConfigured,
							Retryable: false,
						},
					},
				},
			},
			{
				name: "special_strings",
				resp: &search.Response{
					Query:        special,
					ProviderUsed: special,
					Results: []provider.SearchResult{{
						Title:          special,
						URL:            "https://example.com/q?a=1&b=2",
						Snippet:        special,
						Content:        special,
						Published:      special,
						Author:         special,
						Score:          0.123456789,
						Source:         special,
						Provider:       special,
						Corroboration:  3,
						CorroboratedBy: []string{special, "tavily"},
					}},
					Answer:    special,
					Citations: []provider.Citation{{Title: special, URL: "https://example.com/q?a=1&b=2", Snippet: special, Content: special, Score: 0.5}},
					RouteDebug: &search.RouteDebug{
						Intent:   special,
						Strategy: special,
						Reason:   special,
						Fallback: true,
					},
					ProviderErrors: []search.ProviderError{{
						Provider:          special,
						Message:           special,
						Error:             special,
						Code:              provider.ErrorCode(special),
						Hint:              special,
						Retryable:         true,
						RetryAfterSeconds: 9,
						StatusCode:        503,
					}},
				},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				got := appendSearchResponse(nil, tc.resp)
				assertEncoderParity(t, got, toParitySearchResponse(tc.resp))
			})
		}
	})

	t.Run("map_response", func(t *testing.T) {
		cases := []struct {
			name string
			resp *extract.MapResponse
		}{
			{
				name: "empty_results",
				resp: &extract.MapResponse{URL: "https://example.com", Provider: "firecrawl", Results: []provider.MapResult{}},
			},
			{
				name: "omits_empty_optional_fields",
				resp: &extract.MapResponse{
					URL:      "https://example.com",
					Provider: "tavily",
					Results: []provider.MapResult{
						{URL: "https://example.com/plain"},
						{URL: "https://example.com/full", Title: "Title", Description: special},
					},
				},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				got := appendMapResponse(nil, tc.resp)
				assertEncoderParity(t, got, toParityMapResponse(tc.resp))
			})
		}
	})

	t.Run("extract_response", func(t *testing.T) {
		cases := []struct {
			name string
			resp *extract.Response
		}{
			{
				name: "empty_results",
				resp: &extract.Response{Results: []provider.ExtractResult{}, Errors: []extract.URLError{}},
			},
			{
				name: "omitted_optional_fields",
				resp: &extract.Response{Results: []provider.ExtractResult{{
					URL:      "https://example.com/plain",
					Content:  "body",
					Provider: "native",
				}}},
			},
			{
				name: "all_fields_and_special_characters",
				resp: &extract.Response{
					Results: []provider.ExtractResult{
						{
							URL:         "https://example.com/full",
							Title:       special,
							Description: special,
							Language:    "ja",
							Content:     special,
							JSON:        stdjson.RawMessage(`{"title":"ok","items":[1,2]}`),
							Truncated:   true,
							Provider:    "tavily",
							Warnings:    []string{special, "instruction_override"},
						},
						{
							URL:       "https://example.com/second",
							Content:   "second body",
							Truncated: false,
							Provider:  "exa",
							Warnings:  []string{},
						},
					},
					Errors: []extract.URLError{
						{
							URL:               "https://example.com/fail",
							Message:           special,
							Error:             special,
							Provider:          "tavily",
							Code:              provider.ErrorCodeUpstreamUnavailable,
							Hint:              special,
							Retryable:         true,
							RetryAfterSeconds: 7,
							StatusCode:        503,
							Attempts: []provider.ErrorInfo{
								{
									Provider:          "tavily",
									Message:           special,
									Detail:            "HTTP 503",
									Code:              provider.ErrorCodeUpstreamUnavailable,
									Hint:              "retry later",
									Retryable:         true,
									RetryAfterSeconds: 9,
									StatusCode:        503,
									UpstreamCode:      "UPSTREAM_BUSY",
									RequestID:         "provider-req-3",
									Param:             "url",
									DocsURL:           "https://docs.example/errors#upstream_unavailable",
								},
								{
									Provider:  "",
									Message:   "no provider left",
									Code:      provider.ErrorCodeUnknown,
									Retryable: false,
								},
							},
						},
						{URL: "https://example.com/404", Message: "not found", Error: "native: HTTP 404", Code: provider.ErrorCodeNotFound},
					},
				},
			},
			{
				name: "all_failed_omits_optional_fields",
				resp: &extract.Response{
					Results: []provider.ExtractResult{},
					Errors: []extract.URLError{
						{URL: "https://example.com/fail", Message: "failed", Error: "native: HTTP 404", Code: provider.ErrorCodeNotFound},
					},
				},
			},
			{
				name: "all_failed_retryable_uses_minimum_retry_after",
				resp: &extract.Response{
					Results: []provider.ExtractResult{},
					Errors: []extract.URLError{
						{URL: "https://a.example/", Message: "rate limited", Error: "HTTP 429", Code: provider.ErrorCodeRateLimited, Retryable: true, RetryAfterSeconds: 45, StatusCode: 429},
						{URL: "https://b.example/", Message: "unavailable", Error: "HTTP 503", Code: provider.ErrorCodeUpstreamUnavailable, Retryable: false, RetryAfterSeconds: 12, StatusCode: 503},
					},
				},
			},
			{
				name: "warnings_only_optional_fields",
				resp: &extract.Response{Results: []provider.ExtractResult{{
					URL:      "https://example.com/warn",
					Content:  "body",
					Provider: "native",
					Warnings: []string{"instruction_override", "system_prompt_probe"},
				}}},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				got := appendExtractResponse(nil, tc.resp)
				assertEncoderParity(t, got, toParityExtractResponse(tc.resp))
			})
		}
	})

	t.Run("research_response", func(t *testing.T) {
		cases := []struct {
			name string
			resp *research.Response
		}{
			{
				name: "empty_results",
				resp: &research.Response{Query: "empty", WebResults: []provider.SearchResult{}},
			},
			{
				name: "optional_zero_fields_and_empty_evidence",
				resp: &research.Response{
					Query:      "optional",
					WebResults: []provider.SearchResult{{Title: "Only Web", URL: "https://example.com/web"}},
					Evidence:   &research.Evidence{},
				},
			},
			{
				name: "evidence_providers_only",
				resp: &research.Response{
					Query:      "providers only",
					WebResults: []provider.SearchResult{},
					Evidence:   &research.Evidence{ProvidersConsulted: []string{"tavily", "exa"}},
				},
			},
			{
				name: "evidence_summary_only",
				resp: &research.Response{
					Query:      "summary only",
					WebResults: []provider.SearchResult{},
					Evidence:   &research.Evidence{Summary: "partial result"},
				},
			},
			{
				name: "evidence_partial_only",
				resp: &research.Response{
					Query:      "partial evidence",
					WebResults: []provider.SearchResult{},
					Evidence:   &research.Evidence{Partial: true},
				},
			},
			{
				name: "pagination_with_cursor",
				resp: &research.Response{
					Query:      "paged",
					WebResults: []provider.SearchResult{},
					Pagination: &research.Pagination{Page: 1, PageSize: 5, HasMore: true, Cursor: "cursor-abc"},
				},
			},
			{
				name: "pagination_final_page_omits_empty_cursor",
				resp: &research.Response{
					Query:      "last page",
					WebResults: []provider.SearchResult{},
					Pagination: &research.Pagination{Page: 2, PageSize: 5, HasMore: false},
				},
			},
			{
				name: "answer_and_pagination",
				resp: &research.Response{
					Query:      "synthesized",
					WebResults: []provider.SearchResult{},
					Pagination: &research.Pagination{Page: 1, PageSize: 2, HasMore: true, Cursor: "cursor-next"},
					Answer:     "Synthesized cited answer [1]",
				},
			},
			{
				name: "all_fields_and_special_characters",
				resp: &research.Response{
					Query: special,
					WebResults: []provider.SearchResult{{
						Title:    special,
						URL:      "https://example.com/web",
						Snippet:  special,
						Provider: "tavily",
					}},
					ScrapedPages: []research.ScrapedPage{
						{
							URL:       "https://example.com/web",
							Title:     special,
							Content:   special,
							Excerpt:   special,
							Provider:  special,
							Truncated: true,
							Warnings:  []string{special, "warn"},
						},
						{
							URL:               "https://example.com/error",
							Provider:          "native",
							Error:             special,
							ErrorCode:         provider.ErrorCodeUpstreamUnavailable,
							ErrorHint:         special,
							Retryable:         true,
							RetryAfterSeconds: 3,
						},
					},
					Citations: []provider.Citation{{Title: special, URL: "https://example.com/web", Snippet: special, Content: special, Score: 0.5}},
					ProviderErrors: []search.ProviderError{{
						Provider:          special,
						Message:           special,
						Error:             special,
						Code:              provider.ErrorCodeRateLimited,
						Hint:              special,
						Detail:            special,
						Retryable:         true,
						RetryAfterSeconds: 4,
						StatusCode:        429,
						UpstreamCode:      special,
						RequestID:         special,
						Param:             special,
						DocsURL:           special,
					}},
					Evidence: &research.Evidence{
						Summary:            special,
						ProvidersConsulted: []string{special, "firecrawl"},
						Partial:            true,
					},
					Pagination: &research.Pagination{Page: 2, PageSize: 3, HasMore: true, Total: 9, Cursor: special},
					Answer:     special,
				},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				got := appendResearchResponse(nil, tc.resp)
				assertEncoderParity(t, got, toParityResearchResponse(tc.resp))
			})
		}
	})

	t.Run("route_explanation", func(t *testing.T) {
		cases := []struct {
			name        string
			explanation *search.RouteExplanation
		}{
			{
				name: "minimal_omits_optional_fields",
				explanation: &search.RouteExplanation{
					Query:    "plain query",
					Intent:   "factual",
					Strategy: "fast",
					Provider: "tavily",
					Reason:   "Explicitly specified tavily",
				},
			},
			{
				name: "all_fields_and_providers",
				explanation: &search.RouteExplanation{
					Query:          "rich query",
					Intent:         "comparison",
					Strategy:       "verify",
					Provider:       "blended(tavily+firecrawl)",
					Reason:         "Verify tavily+firecrawl — corroboration counts attached",
					IncludeContent: true,
					BlendProviders: []string{"tavily", "firecrawl"},
					FallbackChain:  []string{"tavily", "exa", "firecrawl"},
					Providers: []search.ProviderExplanation{
						{Name: "tavily", Search: true, Extract: true, Healthy: true, HealthScore: 0.9, CircuitState: "closed", CostPerCall: 0.01, Weight: 1.2, Eligible: true},
						{Name: "native", Search: false, Extract: true, Healthy: true, HealthScore: 1, CostPerCall: 0, Weight: 1, Eligible: false},
					},
				},
			},
			{
				name: "special_strings_and_zero_values",
				explanation: &search.RouteExplanation{
					Query:          special,
					Intent:         special,
					Strategy:       special,
					Provider:       special,
					Reason:         special,
					IncludeContent: false,
					BlendProviders: []string{special},
					FallbackChain:  []string{special},
					Providers: []search.ProviderExplanation{
						{Name: special, Search: true, Extract: false, Healthy: false, HealthScore: 0.123456789, CircuitState: special, CostPerCall: -2.5, Weight: 1.5, Eligible: true},
					},
				},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				got := appendRouteExplanation(nil, tc.explanation)
				assertEncoderParity(t, got, toParityRouteExplanation(tc.explanation))
				if len(tc.explanation.Providers) > 0 {
					assertEncoderParity(t, got, tc.explanation)
				}
			})
		}
	})

	t.Run("health_and_providers_response", func(t *testing.T) {
		cases := []struct {
			name     string
			statuses []provider.HealthStatus
		}{
			{name: "empty", statuses: []provider.HealthStatus{}},
			{
				name: "healthy_mixed",
				statuses: []provider.HealthStatus{
					{Name: "tavily", Configured: true, AvailableKeys: 2, Status: provider.HealthOK, HealthScore: 0.87, CircuitState: "closed", Search: true, Extract: true, Map: true},
					{Name: "firecrawl", Configured: false, Status: provider.HealthNotConfigured, Search: true, Extract: true, Map: true},
					{Name: "native", Configured: true, Status: provider.HealthOK, CircuitState: "half-open", Extract: true},
				},
			},
			{
				name: "unhealthy_no_healthy_keys",
				statuses: []provider.HealthStatus{
					{Name: "tavily", Configured: true, AvailableKeys: 0, Status: provider.HealthNoHealthyKeys, HealthScore: 0.1, CircuitState: "open", Search: true, Extract: true},
					{Name: "native", Configured: true, Status: provider.HealthOK, CircuitState: "closed", Extract: true},
				},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				healthy := provider.HealthyStatuses(tc.statuses)
				gotHealth := appendHealthResponse(nil, tc.statuses)
				assertEncoderParity(t, gotHealth, parityHealthResponse{
					Healthy:   healthy,
					Providers: parityStatuses(tc.statuses),
				})
				gotProviders := appendProvidersResponse(nil, tc.statuses)
				assertEncoderParity(t, gotProviders, parityProvidersResponse{
					Providers: parityStatuses(tc.statuses),
				})
			})
		}
	})

	t.Run("error_response", func(t *testing.T) {
		cases := []struct {
			name    string
			code    string
			message string
		}{
			{name: "plain", code: "invalid_request", message: "missing query"},
			{name: "special_characters", code: "weird\"code\\", message: special},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				got := appendError(nil, tc.code, tc.message)
				assertEncoderParity(t, got, parityError{Error: tc.code, Message: tc.message})
			})
		}
	})

	t.Run("api_error_envelope", func(t *testing.T) {
		cases := []struct {
			name string
			e    apiErrorEnvelope
		}{
			{
				name: "empty_code_defaults_to_internal_error",
				e:    apiErrorEnvelope{Message: "boom"},
			},
			{
				name: "minimal_with_status_and_retryable_false",
				e: apiErrorEnvelope{
					Code:    "invalid_request",
					Message: "missing query",
					Status:  http.StatusBadRequest,
				},
			},
			{
				name: "full_with_hint_retry_and_provider_errors",
				e: apiErrorEnvelope{
					Code:              "provider_error",
					Message:           "all search providers failed",
					Hint:              "call trellis_health",
					Status:            http.StatusBadGateway,
					Retryable:         true,
					RetryAfterSeconds: 10,
					ProviderErrors: []search.ProviderError{{
						Provider:          "tavily",
						Message:           "rate limited",
						Error:             "HTTP 429",
						Code:              provider.ErrorCodeRateLimited,
						Hint:              "retry later",
						Retryable:         true,
						RetryAfterSeconds: 10,
						StatusCode:        429,
					}},
				},
			},
			{
				name: "attempts_omit_empty_provider",
				e: apiErrorEnvelope{
					Code:    "provider_error",
					Message: "all providers failed",
					Status:  http.StatusBadGateway,
					Attempts: []provider.ErrorInfo{{
						Message:   "no provider left",
						Code:      provider.ErrorCodeUnknown,
						Retryable: false,
					}},
				},
			},
			{
				name: "enriched_with_attempts",
				e: apiErrorEnvelope{
					Code:              "provider_error",
					Message:           "all map providers failed",
					Hint:              "retry later",
					RequestID:         "req-123",
					Param:             "url",
					DocsURL:           "https://docs.example/errors",
					UpstreamCode:      "RATE_LIMIT",
					Status:            http.StatusBadGateway,
					Retryable:         true,
					RetryAfterSeconds: 8,
					Attempts: []provider.ErrorInfo{{
						Provider:          "firecrawl",
						Message:           "HTTP 429 rate limit exceeded",
						Code:              provider.ErrorCodeRateLimited,
						Retryable:         true,
						RetryAfterSeconds: 8,
						StatusCode:        429,
						UpstreamCode:      "RATE_LIMIT",
						RequestID:         "provider-req-4",
						Param:             "url",
						DocsURL:           "https://docs.example/errors#rate_limited",
					}},
				},
			},
			{
				name: "special_characters",
				e: apiErrorEnvelope{
					Code:              special,
					Message:           special,
					Hint:              special,
					Status:            http.StatusGatewayTimeout,
					Retryable:         true,
					RetryAfterSeconds: 2,
					ProviderErrors: []search.ProviderError{{
						Provider: special,
						Message:  special,
						Error:    special,
						Code:     provider.ErrorCode(special),
						Hint:     special,
					}},
				},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				got := appendAPIError(nil, tc.e)
				assertEncoderParity(t, got, toParityAPIError(tc.e))
			})
		}
	})
}

func TestJSONStringRoundTrip(t *testing.T) {
	t.Parallel()

	cases := []string{
		"",
		"plain",
		`quote " backslash \`,
		"line\nfeed\rcarriage\ttab",
		"control \x00\x01\x1f\x7f",
		"<script>alert('x')</script> & \"amp\"",
		"日本語 🚀 \u2028\u2029",
	}
	for _, in := range cases {
		t.Run(strconv.Quote(in), func(t *testing.T) {
			got := appendJSONString(nil, in)
			assertNoRawControlChars(t, got)
			var out string
			if err := json.Unmarshal(got, &out); err != nil {
				t.Fatalf("appendJSONString(%q) produced invalid JSON %q: %v", in, got, err)
			}
			if out != in {
				t.Errorf("round trip = %q, want %q (encoded: %q)", in, out, got)
			}
		})
	}
}

func TestRequestIDs(t *testing.T) {
	t.Parallel()

	newServer := func(contextID *string) *Server {
		return New(Options{Searcher: searchFunc(func(ctx context.Context, req search.Request) (*search.Response, error) {
			*contextID = reqid.FromContext(ctx)
			return &search.Response{Query: req.Query, Results: []provider.SearchResult{}}, nil
		})})
	}
	doSearch := func(t *testing.T, srv *Server, inboundID string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/v1/search", strings.NewReader(`{"query":"x"}`))
		if inboundID != "" {
			req.Header.Set("X-Request-ID", inboundID)
		}
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}

	t.Run("missing_header_generates_and_propagates", func(t *testing.T) {
		var contextID string
		srv := newServer(&contextID)
		rec := doSearch(t, srv, "")
		assertJSONResponse(t, rec, http.StatusOK)
		header := rec.Header().Get("X-Request-ID")
		if header == "" {
			t.Fatal("X-Request-ID header is empty, want generated ID")
		}
		if contextID != header {
			t.Errorf("context request ID = %q, want header %q", contextID, header)
		}
	})

	t.Run("valid_inbound_echoed", func(t *testing.T) {
		ids := []string{
			"a",
			"req-123_ABC.xyz",
			"A" + strings.Repeat("b", 127),
		}
		for _, id := range ids {
			t.Run(id, func(t *testing.T) {
				var contextID string
				srv := newServer(&contextID)
				rec := doSearch(t, srv, id)
				assertJSONResponse(t, rec, http.StatusOK)
				if got := rec.Header().Get("X-Request-ID"); got != id {
					t.Errorf("X-Request-ID = %q, want inbound %q", got, id)
				}
				if contextID != id {
					t.Errorf("context request ID = %q, want %q", contextID, id)
				}
			})
		}
	})

	t.Run("invalid_inbound_replaced", func(t *testing.T) {
		ids := []string{
			"bad id",
			"a/b",
			"plus+sign",
			"id\u00e9",
			strings.Repeat("a", 129),
		}
		for _, id := range ids {
			t.Run(id, func(t *testing.T) {
				var contextID string
				srv := newServer(&contextID)
				rec := doSearch(t, srv, id)
				assertJSONResponse(t, rec, http.StatusOK)
				header := rec.Header().Get("X-Request-ID")
				if header == "" {
					t.Fatal("X-Request-ID header is empty, want generated ID")
				}
				if header == id {
					t.Errorf("X-Request-ID = %q, want invalid inbound ID replaced", header)
				}
				if contextID != header {
					t.Errorf("context request ID = %q, want header %q", contextID, header)
				}
			})
		}
	})

	t.Run("error_responses_include_request_id", func(t *testing.T) {
		srv := New(Options{Searcher: searchFunc(func(context.Context, search.Request) (*search.Response, error) {
			return nil, search.ErrEmptyQuery
		})})
		req := httptest.NewRequest(http.MethodPost, "/v1/search", strings.NewReader(`{"query":"x"}`))
		req.Header.Set("X-Request-ID", "invalid id")
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		assertErrorResponse(t, rec, http.StatusBadRequest, "invalid_request")
		if got := rec.Header().Get("X-Request-ID"); got == "" || got == "invalid id" {
			t.Errorf("X-Request-ID = %q, want generated replacement", got)
		}

		rec = serve(t, New(Options{}), http.MethodGet, "/missing", nil)
		assertErrorResponse(t, rec, http.StatusNotFound, "not_found")
		if got := rec.Header().Get("X-Request-ID"); got == "" {
			t.Error("404 response missing generated X-Request-ID")
		}
	})
}

func TestAuthGating(t *testing.T) {
	t.Parallel()

	guard := tokenauth.NewGuard(nil, true, 0, 0)

	t.Run("public_health_paths_bypass_auth", func(t *testing.T) {
		srv := New(Options{Auth: guard})
		for _, path := range []string{"/healthz", "/live"} {
			for _, method := range []string{http.MethodGet, http.MethodHead} {
				rec := serve(t, srv, method, path, nil)
				assertJSONResponse(t, rec, http.StatusOK)
				if got := rec.Header().Get("WWW-Authenticate"); got != "" {
					t.Errorf("%s %s WWW-Authenticate = %q, want empty", method, path, got)
				}
			}
		}
	})

	t.Run("protected_paths_return_401_with_bearer_challenge", func(t *testing.T) {
		srv := New(Options{Auth: guard})
		routes := []struct {
			method string
			target string
			body   string
		}{
			{http.MethodPost, "/mcp", `{}`},
			{http.MethodGet, "/v1/route?q=x", ""},
			{http.MethodPost, "/v1/route", `{"query":"x"}`},
			{http.MethodGet, "/v1/health", ""},
			{http.MethodGet, "/v1/providers", ""},
			{http.MethodGet, "/v1/search?q=x", ""},
			{http.MethodPost, "/v1/search", `{"query":"x"}`},
			{http.MethodGet, "/v1/extract?url=https://a.example/", ""},
			{http.MethodPost, "/v1/extract", `{"urls":["https://a.example/"]}`},
			{http.MethodGet, "/v1/research?q=x", ""},
			{http.MethodPost, "/v1/research", `{"query":"x"}`},
		}
		for _, tc := range routes {
			t.Run(tc.method+"_"+tc.target, func(t *testing.T) {
				var body io.Reader
				if tc.body != "" {
					body = strings.NewReader(tc.body)
				}
				rec := serve(t, srv, tc.method, tc.target, body)
				eb := assertErrorResponse(t, rec, http.StatusUnauthorized, "unauthorized")
				if eb.Message != "missing API token" {
					t.Errorf("message = %q, want %q", eb.Message, "missing API token")
				}
				if got := rec.Header().Get("WWW-Authenticate"); got != "Bearer" {
					t.Errorf("WWW-Authenticate = %q, want Bearer", got)
				}
				if got := rec.Header().Get("Retry-After"); got != "" {
					t.Errorf("Retry-After = %q, want empty on 401", got)
				}
				if got := rec.Header().Get("X-Request-ID"); got == "" {
					t.Error("401 response missing X-Request-ID")
				}
			})
		}
	})

	t.Run("invalid_bearer_token_unauthorized", func(t *testing.T) {
		srv := New(Options{Auth: guard})
		req := httptest.NewRequest(http.MethodGet, "/v1/health", nil)
		req.Header.Set("Authorization", "Bearer not-a-token")
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		eb := assertErrorResponse(t, rec, http.StatusUnauthorized, "unauthorized")
		if eb.Message != "invalid API token" {
			t.Errorf("message = %q, want %q", eb.Message, "invalid API token")
		}
		if got := rec.Header().Get("WWW-Authenticate"); got != "Bearer" {
			t.Errorf("WWW-Authenticate = %q, want Bearer", got)
		}
	})

	t.Run("unknown_paths_return_404_without_auth_challenge", func(t *testing.T) {
		srv := New(Options{Auth: guard})
		paths := []string{
			"/unknown",
			"/.DS_Store",
			"/.anthropic/config.json",
			"/.hg/store",
			"/v1/unknown",
			"/v1/search/extra",
			"/v1/keysx",
		}
		for i, target := range paths {
			t.Run(target, func(t *testing.T) {
				req := httptest.NewRequest(http.MethodGet, target, nil)
				req.Header.Set("X-Request-ID", fmt.Sprintf("scanner-%d", i))
				rec := httptest.NewRecorder()
				srv.ServeHTTP(rec, req)
				eb := assertErrorResponse(t, rec, http.StatusNotFound, "not_found")
				if eb.Message != "not found" {
					t.Errorf("message = %q, want %q", eb.Message, "not found")
				}
				if eb.Retryable {
					t.Error("unknown path retryable = true, want false")
				}
				if got := rec.Header().Get("WWW-Authenticate"); got != "" {
					t.Errorf("WWW-Authenticate = %q, want empty", got)
				}
				wantID := fmt.Sprintf("scanner-%d", i)
				if got := rec.Header().Get("X-Request-ID"); got != wantID {
					t.Errorf("X-Request-ID = %q, want %q", got, wantID)
				}
				if eb.RequestID != wantID {
					t.Errorf("body request_id = %q, want %q", eb.RequestID, wantID)
				}
			})
		}
	})
}

func openTestStore(t *testing.T) (*store.Store, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "trellis.db")
	st, err := store.Open(path)
	if err != nil {
		t.Fatalf("store.Open(%q): %v", path, err)
	}
	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Errorf("store.Close: %v", err)
		}
	})
	return st, path
}

func TestAuthTokenContextAndLimits(t *testing.T) {
	t.Parallel()

	st, _ := openTestStore(t)
	token, err := st.CreateToken("client", 0, 0)
	if err != nil {
		t.Fatalf("CreateToken(client): %v", err)
	}
	guard := tokenauth.NewGuard(st, true, 0, 0)

	var (
		gotTokenID   int64
		gotRequestID string
		calls        int
	)
	srv := New(Options{
		Auth: guard,
		Searcher: searchFunc(func(ctx context.Context, req search.Request) (*search.Response, error) {
			calls++
			gotTokenID = tokenauth.TokenIDFromContext(ctx)
			gotRequestID = reqid.FromContext(ctx)
			return &search.Response{Query: req.Query, Results: []provider.SearchResult{}}, nil
		}),
	})
	doSearch := func(t *testing.T, bearer, requestID string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/v1/search", strings.NewReader(`{"query":"x"}`))
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		if requestID != "" {
			req.Header.Set("X-Request-ID", requestID)
		}
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		return rec
	}

	t.Run("token_id_and_request_id_propagate_to_handler", func(t *testing.T) {
		rec := doSearch(t, token.Token, "auth-request-1")
		assertJSONResponse(t, rec, http.StatusOK)
		if gotTokenID != token.ID {
			t.Errorf("context token ID = %d, want %d", gotTokenID, token.ID)
		}
		if gotRequestID != "auth-request-1" {
			t.Errorf("context request ID = %q, want auth-request-1", gotRequestID)
		}
		if got := rec.Header().Get("X-Request-ID"); got != "auth-request-1" {
			t.Errorf("X-Request-ID = %q, want auth-request-1", got)
		}
	})

	t.Run("unauthenticated_request_401", func(t *testing.T) {
		callsBefore := calls
		rec := doSearch(t, "", "no-auth-req")
		eb := assertErrorResponse(t, rec, http.StatusUnauthorized, "unauthorized")
		if eb.Message != "missing API token" {
			t.Errorf("message = %q, want missing API token", eb.Message)
		}
		if got := rec.Header().Get("WWW-Authenticate"); got != "Bearer" {
			t.Errorf("WWW-Authenticate = %q, want Bearer", got)
		}
		if got := rec.Header().Get("X-Request-ID"); got != "no-auth-req" {
			t.Errorf("X-Request-ID = %q, want no-auth-req", got)
		}
		if calls != callsBefore {
			t.Error("searcher called for unauthorized request")
		}
	})

	t.Run("rate_limit_429_sets_retry_after", func(t *testing.T) {
		rateToken, err := st.CreateToken("rate-limited", 1, 0)
		if err != nil {
			t.Fatalf("CreateToken(rate-limited): %v", err)
		}
		callsBefore := calls
		first := doSearch(t, rateToken.Token, "rate-1")
		assertJSONResponse(t, first, http.StatusOK)
		if calls != callsBefore+1 {
			t.Errorf("searcher calls = %d, want %d", calls, callsBefore+1)
		}
		if gotTokenID != rateToken.ID {
			t.Errorf("context token ID = %d, want %d", gotTokenID, rateToken.ID)
		}

		second := doSearch(t, rateToken.Token, "rate-2")
		eb := assertErrorResponse(t, second, http.StatusTooManyRequests, "rate_limited")
		if !strings.Contains(eb.Message, "rate limit exceeded") {
			t.Errorf("message = %q, want rate limit exceeded", eb.Message)
		}
		if !eb.Retryable {
			t.Error("429 response retryable = false, want true")
		}
		retryAfter, err := strconv.Atoi(second.Header().Get("Retry-After"))
		if err != nil || retryAfter <= 0 {
			t.Errorf("Retry-After = %q, want positive integer seconds", second.Header().Get("Retry-After"))
		}
		if got := second.Header().Get("X-Request-ID"); got != "rate-2" {
			t.Errorf("429 X-Request-ID = %q, want rate-2", got)
		}
		if got := second.Header().Get("WWW-Authenticate"); got != "" {
			t.Errorf("429 WWW-Authenticate = %q, want empty", got)
		}
		if calls != callsBefore+1 {
			t.Errorf("searcher called for rate-limited request: calls = %d", calls)
		}
	})

	t.Run("daily_quota_429_sets_retry_after", func(t *testing.T) {
		dailyToken, err := st.CreateToken("daily-limited", 0, 1)
		if err != nil {
			t.Fatalf("CreateToken(daily-limited): %v", err)
		}
		callsBefore := calls
		first := doSearch(t, dailyToken.Token, "daily-1")
		assertJSONResponse(t, first, http.StatusOK)

		second := doSearch(t, dailyToken.Token, "daily-2")
		eb := assertErrorResponse(t, second, http.StatusTooManyRequests, "quota_exceeded")
		if !strings.Contains(eb.Message, "daily request quota exceeded") {
			t.Errorf("message = %q, want daily quota exceeded", eb.Message)
		}
		if !eb.Retryable {
			t.Error("quota 429 response retryable = false, want true")
		}
		retryAfter, err := strconv.Atoi(second.Header().Get("Retry-After"))
		if err != nil || retryAfter <= 0 {
			t.Errorf("Retry-After = %q, want positive integer seconds", second.Header().Get("Retry-After"))
		}
		if calls != callsBefore+1 {
			t.Errorf("searcher called for daily-limited request: calls = %d", calls)
		}
	})
}

func testRouteExplanation() *search.RouteExplanation {
	return &search.RouteExplanation{
		Query:          "route query",
		Intent:         "comparison",
		Strategy:       "verify",
		Provider:       "blended(tavily+firecrawl)",
		Reason:         "Verify tavily+firecrawl — corroboration counts attached",
		IncludeContent: true,
		BlendProviders: []string{"tavily", "firecrawl"},
		FallbackChain:  []string{"tavily", "exa", "firecrawl"},
		Providers: []search.ProviderExplanation{
			{Name: "tavily", Search: true, Extract: true, Healthy: true, HealthScore: 0.9, CircuitState: "closed", CostPerCall: 0.01, Weight: 1.2, Eligible: true},
			{Name: "native", Search: false, Extract: true, Healthy: true, HealthScore: 1, CostPerCall: 0, Weight: 1, Eligible: false},
		},
	}
}

func TestRouteEndpoint(t *testing.T) {
	t.Parallel()

	t.Run("get_parses_query_and_encodes_explanation", func(t *testing.T) {
		var gotReq search.Request
		explanation := testRouteExplanation()
		srv := New(Options{RouteExplainer: routeExplainerFunc(func(_ context.Context, req search.Request) (*search.RouteExplanation, error) {
			gotReq = req
			return explanation, nil
		})})
		values := url.Values{
			"q":               {"route query"},
			"mode":            {"news"},
			"intent":          {"status"},
			"strategy":        {"verify"},
			"provider":        {"tavily"},
			"providers":       {"tavily,exa"},
			"max_results":     {"7"},
			"search_depth":    {"advanced"},
			"include_content": {"true"},
			"include_domains": {"a.example"},
			"exclude_domains": {"b.example"},
		}
		rec := serve(t, srv, http.MethodGet, "/v1/route?"+values.Encode(), nil)
		assertJSONResponse(t, rec, http.StatusOK)

		want := search.Request{
			Query:          "route query",
			Mode:           "news",
			Intent:         "status",
			Strategy:       "verify",
			Provider:       "tavily",
			Providers:      []string{"tavily", "exa"},
			MaxResults:     7,
			SearchDepth:    "advanced",
			IncludeContent: true,
			IncludeDomains: provider.StringList{"a.example"},
			ExcludeDomains: provider.StringList{"b.example"},
		}
		if !reflect.DeepEqual(gotReq, want) {
			t.Errorf("explain request = %+v, want %+v", gotReq, want)
		}
		assertEncoderParity(t, rec.Body.Bytes(), toParityRouteExplanation(explanation))
	})

	t.Run("post_parses_body_and_encodes_minimal_explanation", func(t *testing.T) {
		var gotReq search.Request
		explanation := &search.RouteExplanation{
			Query:    "route post",
			Intent:   "factual",
			Strategy: "max",
			Provider: "max",
			Reason:   "Maximum: all providers + corroboration + content scrape",
		}
		srv := New(Options{RouteExplainer: routeExplainerFunc(func(_ context.Context, req search.Request) (*search.RouteExplanation, error) {
			gotReq = req
			return explanation, nil
		})})
		rec := serve(t, srv, http.MethodPost, "/v1/route", strings.NewReader(`{
			"query":"route post",
			"intent":"factual",
			"strategy":"max",
			"providers":["tavily","firecrawl"],
			"include_content":true
		}`))
		assertJSONResponse(t, rec, http.StatusOK)

		want := search.Request{
			Query:          "route post",
			Intent:         "factual",
			Strategy:       "max",
			Providers:      []string{"tavily", "firecrawl"},
			IncludeContent: true,
		}
		if !reflect.DeepEqual(gotReq, want) {
			t.Errorf("explain request = %+v, want %+v", gotReq, want)
		}

		var raw map[string]any
		decodeBody(t, rec.Body.Bytes(), &raw)
		if v, ok := raw["include_content"]; !ok || v != false {
			t.Errorf("include_content = %v (present=%v), want false", v, ok)
		}
		for _, key := range []string{"sources", "blend_providers", "fallback_chain"} {
			if _, ok := raw[key]; ok {
				t.Errorf("minimal explanation unexpectedly includes %q: %s", key, rec.Body.Bytes())
			}
		}
		providers, ok := raw["providers"].([]any)
		if !ok || len(providers) != 0 {
			t.Errorf("providers = %v, want empty array", raw["providers"])
		}
		assertEncoderParity(t, rec.Body.Bytes(), toParityRouteExplanation(explanation))
	})

	t.Run("nil_explainer_returns_503", func(t *testing.T) {
		srv := New(Options{})
		rec := serve(t, srv, http.MethodGet, "/v1/route?q=x", nil)
		eb := assertErrorResponse(t, rec, http.StatusServiceUnavailable, "unavailable")
		if eb.Message != "route explanation is not configured" {
			t.Errorf("message = %q, want route explanation is not configured", eb.Message)
		}
		rec = serve(t, srv, http.MethodPost, "/v1/route", strings.NewReader(`{"query":"x"}`))
		eb = assertErrorResponse(t, rec, http.StatusServiceUnavailable, "unavailable")
		if eb.Message != "route explanation is not configured" {
			t.Errorf("message = %q, want route explanation is not configured", eb.Message)
		}
	})

	t.Run("invalid_query_params_do_not_call_explainer", func(t *testing.T) {
		called := false
		srv := New(Options{RouteExplainer: routeExplainerFunc(func(context.Context, search.Request) (*search.RouteExplanation, error) {
			called = true
			return &search.RouteExplanation{}, nil
		})})
		rec := serve(t, srv, http.MethodGet, "/v1/route?q=x&max_results=abc", nil)
		eb := assertErrorResponse(t, rec, http.StatusBadRequest, "invalid_request")
		if eb.Message != "max_results must be an integer" {
			t.Errorf("message = %q, want max_results must be an integer", eb.Message)
		}
		if called {
			t.Error("explainer called for invalid query parameters")
		}
	})

	t.Run("method_not_allowed", func(t *testing.T) {
		srv := New(Options{})
		rec := serve(t, srv, http.MethodDelete, "/v1/route", nil)
		if got := rec.Header().Get("Allow"); got != "GET, POST" {
			t.Errorf("Allow = %q, want GET, POST", got)
		}
		assertErrorResponse(t, rec, http.StatusMethodNotAllowed, "method_not_allowed")
	})

	t.Run("explain_error_mapping", func(t *testing.T) {
		cases := []struct {
			name       string
			err        error
			wantStatus int
			wantCode   string
			messageSub string
			forbidSub  string
		}{
			{
				name:       "empty_query",
				err:        search.ErrEmptyQuery,
				wantStatus: http.StatusBadRequest,
				wantCode:   "invalid_request",
				messageSub: "query must not be empty",
			},
			{
				name:       "unknown_provider",
				err:        &search.UnknownProviderError{Name: "nope"},
				wantStatus: http.StatusBadRequest,
				wantCode:   "invalid_request",
				messageSub: `unknown search provider "nope"`,
			},
			{
				name:       "no_providers",
				err:        search.ErrNoProviders,
				wantStatus: http.StatusServiceUnavailable,
				wantCode:   "no_providers",
				messageSub: "no search providers configured",
			},
			{
				name: "all_failed",
				err: &search.AllFailedError{Errors: []search.ProviderError{
					{Provider: "tavily", Error: "HTTP 500"},
				}},
				wantStatus: http.StatusBadGateway,
				wantCode:   "provider_error",
				messageSub: "tavily: HTTP 500",
			},
			{
				name:       "deadline_exceeded",
				err:        fmt.Errorf("upstream: %w", context.DeadlineExceeded),
				wantStatus: http.StatusGatewayTimeout,
				wantCode:   "timeout",
				messageSub: "search timed out",
			},
			{
				name:       "generic_error_hides_details",
				err:        errors.New("secret route failure detail"),
				wantStatus: http.StatusInternalServerError,
				wantCode:   "internal_error",
				messageSub: "internal server error",
				forbidSub:  "secret route failure detail",
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				srv := New(Options{
					Logger: discardLogger(),
					RouteExplainer: routeExplainerFunc(func(context.Context, search.Request) (*search.RouteExplanation, error) {
						return nil, tc.err
					}),
				})
				rec := serve(t, srv, http.MethodPost, "/v1/route", strings.NewReader(`{"query":"x"}`))
				eb := assertErrorResponse(t, rec, tc.wantStatus, tc.wantCode)
				if !strings.Contains(eb.Message, tc.messageSub) {
					t.Errorf("message = %q, want substring %q", eb.Message, tc.messageSub)
				}
				if tc.forbidSub != "" && strings.Contains(rec.Body.String(), tc.forbidSub) {
					t.Errorf("body leaked internal error detail: %s", rec.Body.String())
				}
			})
		}
	})
}

func spinFor(d time.Duration) {
	start := time.Now()
	for time.Since(start) < d {
	}
}

type requestLogRow struct {
	RequestID            string
	TokenID              int64
	Method               string
	Path                 string
	Tool                 string
	ProviderUsed         string
	Status               int
	LatencyMS            float64
	BytesOut             int
	CostUSD              float64
	Error                string
	ErrorCode            string
	RateLimited          bool
	RetryAfterSeconds    int
	ProviderErrors       int
	ProviderErrorDetails string
}

func openTelemetryEnv(t *testing.T) (*store.Store, string, *telemetry.Logger) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "trellis.db")
	st, err := store.Open(path)
	if err != nil {
		t.Fatalf("store.Open(%q): %v", path, err)
	}
	logger := telemetry.NewLogger(st, time.Hour, discardLogger())
	t.Cleanup(func() {
		if err := logger.Close(); err != nil {
			t.Errorf("telemetry.Close: %v", err)
		}
		if err := st.Close(); err != nil {
			t.Errorf("store.Close: %v", err)
		}
	})
	return st, path, logger
}

func readRequestLogRows(t *testing.T, path string) []requestLogRow {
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
	rows, err := db.Query(`SELECT request_id, token_id, method, path, tool, provider_used, status, latency_ms,
		bytes_out, cost_usd, error, error_code, rate_limited, retry_after_seconds, provider_errors, provider_error_details
		FROM request_log ORDER BY id`)
	if err != nil {
		t.Fatalf("query request_log: %v", err)
	}
	defer func() {
		if err := rows.Close(); err != nil {
			t.Errorf("rows.Close: %v", err)
		}
	}()
	var out []requestLogRow
	for rows.Next() {
		var row requestLogRow
		var rateLimited int
		if err := rows.Scan(&row.RequestID, &row.TokenID, &row.Method, &row.Path, &row.Tool,
			&row.ProviderUsed, &row.Status, &row.LatencyMS, &row.BytesOut, &row.CostUSD, &row.Error,
			&row.ErrorCode, &rateLimited, &row.RetryAfterSeconds, &row.ProviderErrors,
			&row.ProviderErrorDetails); err != nil {
			t.Fatalf("scan request_log row: %v", err)
		}
		row.RateLimited = rateLimited != 0
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate request_log rows: %v", err)
	}
	return out
}

func TestTelemetryEvents(t *testing.T) {
	t.Parallel()

	t.Run("api_requests_record_fields", func(t *testing.T) {
		st, path, logger := openTelemetryEnv(t)
		token, err := st.CreateToken("telemetry-client", 100, 0)
		if err != nil {
			t.Fatalf("CreateToken: %v", err)
		}
		guard := tokenauth.NewGuard(st, true, 0, 0)
		costs := map[string]float64{"tavily": 0.1, "firecrawl": 0.25, "exa": 0.2}
		srv := New(Options{
			Auth:      guard,
			Telemetry: logger,
			Costs:     costs,
			Searcher: searchFunc(func(_ context.Context, req search.Request) (*search.Response, error) {
				spinFor(time.Millisecond)
				return &search.Response{
					Query:        req.Query,
					ProviderUsed: "blended(tavily+firecrawl)",
					Results: []provider.SearchResult{{
						Title: "R", URL: "https://a.example/", Provider: "firecrawl",
					}},
				}, nil
			}),
			Extractor: extractFunc(func(_ context.Context, req extract.Request) (*extract.Response, error) {
				spinFor(time.Millisecond)
				return &extract.Response{Results: []provider.ExtractResult{{
					URL: req.URLs[0], Content: "body", Provider: "firecrawl",
				}}}, nil
			}),
			Researcher: researchFunc(func(_ context.Context, req research.Request) (*research.Response, error) {
				spinFor(time.Millisecond)
				return &research.Response{
					Query:      req.Query,
					WebResults: []provider.SearchResult{},
					Evidence:   &research.Evidence{ProvidersConsulted: []string{"tavily", "exa"}},
				}, nil
			}),
			RouteExplainer: routeExplainerFunc(func(_ context.Context, req search.Request) (*search.RouteExplanation, error) {
				spinFor(time.Millisecond)
				return &search.RouteExplanation{Query: req.Query, Provider: "tavily"}, nil
			}),
		})
		do := func(method, target, body, requestID string) *httptest.ResponseRecorder {
			var reader io.Reader
			if body != "" {
				reader = strings.NewReader(body)
			}
			req := httptest.NewRequest(method, target, reader)
			req.Header.Set("Authorization", "Bearer "+token.Token)
			req.Header.Set("X-Request-ID", requestID)
			rec := httptest.NewRecorder()
			srv.ServeHTTP(rec, req)
			return rec
		}
		searchRec := do(http.MethodPost, "/v1/search", `{"query":"golang"}`, "req-search")
		assertJSONResponse(t, searchRec, http.StatusOK)
		extractRec := do(http.MethodPost, "/v1/extract", `{"urls":["https://a.example/"]}`, "req-extract")
		assertJSONResponse(t, extractRec, http.StatusOK)
		researchRec := do(http.MethodPost, "/v1/research", `{"query":"golang"}`, "req-research")
		assertJSONResponse(t, researchRec, http.StatusOK)
		routeRec := do(http.MethodGet, "/v1/route?q=route+query", "", "req-route")
		assertJSONResponse(t, routeRec, http.StatusOK)

		if err := logger.Close(); err != nil {
			t.Fatalf("telemetry.Close: %v", err)
		}
		rows := readRequestLogRows(t, path)
		if len(rows) != 4 {
			t.Fatalf("request_log rows = %d, want 4: %+v", len(rows), rows)
		}
		type wantRow struct {
			method       string
			path         string
			providerUsed string
			bytes        int
			cost         float64
		}
		want := map[string]wantRow{
			"req-search": {
				method: http.MethodPost, path: "/v1/search", providerUsed: "blended(tavily+firecrawl)",
				bytes: searchRec.Body.Len(), cost: 0.35,
			},
			"req-extract": {
				method: http.MethodPost, path: "/v1/extract", providerUsed: "firecrawl",
				bytes: extractRec.Body.Len(), cost: 0.25,
			},
			"req-research": {
				method: http.MethodPost, path: "/v1/research", providerUsed: "tavily+exa",
				bytes: researchRec.Body.Len(), cost: 0.3,
			},
			"req-route": {
				method: http.MethodGet, path: "/v1/route", providerUsed: "tavily",
				bytes: routeRec.Body.Len(), cost: 0.1,
			},
		}
		seen := make(map[string]bool, len(rows))
		for _, row := range rows {
			w, ok := want[row.RequestID]
			if !ok {
				t.Errorf("unexpected request log row request_id=%q: %+v", row.RequestID, row)
				continue
			}
			seen[row.RequestID] = true
			if row.TokenID != token.ID {
				t.Errorf("%s token_id = %d, want %d", row.RequestID, row.TokenID, token.ID)
			}
			if row.Method != w.method {
				t.Errorf("%s method = %q, want %q", row.RequestID, row.Method, w.method)
			}
			if row.Path != w.path {
				t.Errorf("%s path = %q, want %q", row.RequestID, row.Path, w.path)
			}
			if row.Tool != "" {
				t.Errorf("%s tool = %q, want empty", row.RequestID, row.Tool)
			}
			if row.ProviderUsed != w.providerUsed {
				t.Errorf("%s provider_used = %q, want %q", row.RequestID, row.ProviderUsed, w.providerUsed)
			}
			if row.Status != http.StatusOK {
				t.Errorf("%s status = %d, want 200", row.RequestID, row.Status)
			}
			if row.BytesOut != w.bytes {
				t.Errorf("%s bytes_out = %d, want %d", row.RequestID, row.BytesOut, w.bytes)
			}
			if row.LatencyMS <= 0 {
				t.Errorf("%s latency_ms = %v, want > 0", row.RequestID, row.LatencyMS)
			}
			if math.Abs(row.CostUSD-w.cost) > 1e-9 {
				t.Errorf("%s cost_usd = %v, want %v", row.RequestID, row.CostUSD, w.cost)
			}
			if row.Error != "" {
				t.Errorf("%s error = %q, want empty", row.RequestID, row.Error)
			}
		}
		if len(seen) != len(want) {
			t.Errorf("recorded request IDs = %v, want %v", seen, want)
		}
	})

	t.Run("mcp_2xx_suppressed", func(t *testing.T) {
		_, path, logger := openTelemetryEnv(t)
		logLogger, logBuf := captureLogs()
		srv := New(Options{
			Logger:    logLogger,
			Telemetry: logger,
			MCPHandler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, "ok")
			}),
		})
		rec := serve(t, srv, http.MethodPost, "/mcp", strings.NewReader(`{}`))
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200", rec.Code)
		}
		if err := logger.Close(); err != nil {
			t.Fatalf("telemetry.Close: %v", err)
		}
		if rows := readRequestLogRows(t, path); len(rows) != 0 {
			t.Fatalf("request_log rows = %d, want 0 for successful /mcp: %+v", len(rows), rows)
		}
		if records := readLogRecords(t, logBuf); len(records) != 0 {
			t.Fatalf("log records = %+v, want none for successful /mcp", records)
		}
	})

	t.Run("mcp_401_and_500_logged", func(t *testing.T) {
		st, path, logger := openTelemetryEnv(t)
		token, err := st.CreateToken("mcp-telemetry", 100, 0)
		if err != nil {
			t.Fatalf("CreateToken: %v", err)
		}
		guard := tokenauth.NewGuard(st, true, 0, 0)
		logLogger, logBuf := captureLogs()
		srv := New(Options{
			Auth:      guard,
			Logger:    logLogger,
			Telemetry: logger,
			MCPHandler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				spinFor(time.Millisecond)
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = io.WriteString(w, `{"error":"boom"}`)
			}),
		})

		req401 := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{}`))
		req401.Header.Set("X-Request-ID", "mcp-401")
		rec401 := httptest.NewRecorder()
		srv.ServeHTTP(rec401, req401)
		assertErrorResponse(t, rec401, http.StatusUnauthorized, "unauthorized")

		req500 := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{}`))
		req500.Header.Set("Authorization", "Bearer "+token.Token)
		req500.Header.Set("X-Request-ID", "mcp-500")
		rec500 := httptest.NewRecorder()
		srv.ServeHTTP(rec500, req500)
		if rec500.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, want 500", rec500.Code)
		}

		if err := logger.Close(); err != nil {
			t.Fatalf("telemetry.Close: %v", err)
		}
		rows := readRequestLogRows(t, path)
		if len(rows) != 2 {
			t.Fatalf("request_log rows = %d, want 2: %+v", len(rows), rows)
		}
		byRequest := make(map[string]requestLogRow, len(rows))
		for _, row := range rows {
			byRequest[row.RequestID] = row
		}
		row401, ok := byRequest["mcp-401"]
		if !ok {
			t.Fatalf("missing row for mcp-401: %+v", rows)
		}
		if row401.Path != "/mcp" || row401.Method != http.MethodPost || row401.Status != http.StatusUnauthorized ||
			row401.Error != "missing API token" || row401.ErrorCode != "unauthorized" ||
			row401.TokenID != 0 || row401.ProviderErrors != 0 || row401.ProviderErrorDetails != "" {
			t.Errorf("401 row = %+v", row401)
		}
		if row401.BytesOut != rec401.Body.Len() || row401.LatencyMS <= 0 {
			t.Errorf("401 row bytes=%d latency=%v, want %d and > 0", row401.BytesOut, row401.LatencyMS, rec401.Body.Len())
		}
		row500, ok := byRequest["mcp-500"]
		if !ok {
			t.Fatalf("missing row for mcp-500: %+v", rows)
		}
		if row500.Path != "/mcp" || row500.Method != http.MethodPost || row500.Status != http.StatusInternalServerError ||
			row500.TokenID != token.ID || row500.Error != "" || row500.ErrorCode != "" {
			t.Errorf("500 row = %+v", row500)
		}
		if row500.BytesOut != rec500.Body.Len() || row500.LatencyMS <= 0 {
			t.Errorf("500 row bytes=%d latency=%v, want %d and > 0", row500.BytesOut, row500.LatencyMS, rec500.Body.Len())
		}

		records := readLogRecords(t, logBuf)
		if len(records) != 2 {
			t.Fatalf("log records = %+v, want 2 failed /mcp records", records)
		}
		logByRequest := make(map[string]capturedLogRecord, len(records))
		for _, rec := range records {
			logByRequest[rec.RequestID] = rec
		}
		log401, ok := logByRequest["mcp-401"]
		if !ok {
			t.Fatalf("missing log record for mcp-401: %+v", records)
		}
		if log401.Level != "WARN" || log401.Msg != "request failed" || log401.Method != http.MethodPost ||
			log401.Path != "/mcp" || log401.Status != http.StatusUnauthorized ||
			log401.ErrorCode != "unauthorized" || log401.Error != "missing API token" ||
			log401.ProviderErrors != 0 || log401.ProviderErrorDetails != "" || log401.LatencyMS <= 0 {
			t.Errorf("401 log record = %+v", log401)
		}
		log500, ok := logByRequest["mcp-500"]
		if !ok {
			t.Fatalf("missing log record for mcp-500: %+v", records)
		}
		if log500.Level != "ERROR" || log500.Msg != "request failed" || log500.Method != http.MethodPost ||
			log500.Path != "/mcp" || log500.Status != http.StatusInternalServerError ||
			log500.ErrorCode != "" || log500.Error != "" || log500.LatencyMS <= 0 {
			t.Errorf("500 log record = %+v", log500)
		}
	})

	t.Run("unknown_paths_skip_telemetry_and_admin", func(t *testing.T) {
		st, path, logger := openTelemetryEnv(t)
		guard := tokenauth.NewGuard(st, true, 0, 0)
		logLogger, logBuf := captureLogs()
		stub := &stubAdmin{}
		srv := New(Options{
			Auth:      guard,
			Admin:     stub,
			Logger:    logLogger,
			Telemetry: logger,
		})
		for i, target := range []string{"/unknown", "/.DS_Store", "/.anthropic/config.json", "/.hg/store", "/v1/unknown"} {
			req := httptest.NewRequest(http.MethodGet, target, nil)
			req.Header.Set("X-Request-ID", fmt.Sprintf("noise-%d", i))
			rec := httptest.NewRecorder()
			srv.ServeHTTP(rec, req)
			assertErrorResponse(t, rec, http.StatusNotFound, "not_found")
			if got := rec.Header().Get("WWW-Authenticate"); got != "" {
				t.Errorf("%s WWW-Authenticate = %q, want empty", target, got)
			}
		}
		if err := logger.Close(); err != nil {
			t.Fatalf("telemetry.Close: %v", err)
		}
		if rows := readRequestLogRows(t, path); len(rows) != 0 {
			t.Fatalf("request_log rows = %d, want 0 for unknown paths: %+v", len(rows), rows)
		}
		if records := readLogRecords(t, logBuf); len(records) != 0 {
			t.Fatalf("log records = %+v, want none for unknown paths", records)
		}
		if stub.listKeysCalls != 0 || len(stub.listTokensActors) != 0 {
			t.Errorf("admin called for unknown paths: %+v", stub)
		}
	})

	t.Run("panic_recovery_500_logged", func(t *testing.T) {
		_, path, logger := openTelemetryEnv(t)
		logLogger, logBuf := captureLogs()
		srv := New(Options{
			Telemetry: logger,
			Logger:    logLogger,
			Searcher: searchFunc(func(context.Context, search.Request) (*search.Response, error) {
				spinFor(time.Millisecond)
				panic("telemetry panic")
			}),
		})
		req := httptest.NewRequest(http.MethodPost, "/v1/search", strings.NewReader(`{"query":"x"}`))
		req.Header.Set("X-Request-ID", "panic-req")
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		assertErrorResponse(t, rec, http.StatusInternalServerError, "internal_error")
		if got := rec.Header().Get("X-Request-ID"); got != "panic-req" {
			t.Errorf("X-Request-ID = %q, want panic-req", got)
		}
		if err := logger.Close(); err != nil {
			t.Fatalf("telemetry.Close: %v", err)
		}
		rows := readRequestLogRows(t, path)
		if len(rows) != 1 {
			t.Fatalf("request_log rows = %d, want 1: %+v", len(rows), rows)
		}
		row := rows[0]
		if row.RequestID != "panic-req" || row.Path != "/v1/search" || row.Method != http.MethodPost ||
			row.Status != http.StatusInternalServerError || row.Error != "internal server error" ||
			row.ErrorCode != "internal_error" || row.ProviderUsed != "" || row.TokenID != 0 {
			t.Errorf("panic row = %+v", row)
		}
		if row.BytesOut != rec.Body.Len() || row.LatencyMS <= 0 {
			t.Errorf("panic row bytes=%d latency=%v, want %d and > 0", row.BytesOut, row.LatencyMS, rec.Body.Len())
		}

		records := readLogRecords(t, logBuf)
		if len(records) != 1 {
			t.Fatalf("log records = %+v, want 1 panic record", records)
		}
		logRec := records[0]
		if logRec.Level != "ERROR" || logRec.Msg != "panic serving request" ||
			logRec.RequestID != "panic-req" || logRec.Method != http.MethodPost || logRec.Path != "/v1/search" ||
			logRec.Status != http.StatusInternalServerError || logRec.ErrorCode != "internal_error" ||
			logRec.Error != "internal server error" || logRec.Panic != "telemetry panic" ||
			logRec.LatencyMS <= 0 {
			t.Errorf("panic log record = %+v", logRec)
		}
		if !strings.Contains(logRec.Stack, "goroutine") || !strings.Contains(logRec.Stack, "panic") {
			t.Errorf("panic stack = %q, want goroutine and panic frames", logRec.Stack)
		}
	})
}

func TestHTTPRequestLogging(t *testing.T) {
	t.Parallel()

	t.Run("validation_error_warns_with_message_and_code", func(t *testing.T) {
		_, path, telLogger := openTelemetryEnv(t)
		logLogger, logBuf := captureLogs()
		srv := New(Options{
			Logger:    logLogger,
			Telemetry: telLogger,
			Searcher: searchFunc(func(context.Context, search.Request) (*search.Response, error) {
				return nil, search.ErrEmptyQuery
			}),
		})
		req := httptest.NewRequest(http.MethodPost, "/v1/search", strings.NewReader(`{"query":""}`))
		req.Header.Set("X-Request-ID", "log-validation")
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		eb := assertErrorResponse(t, rec, http.StatusBadRequest, "invalid_request")
		if eb.Message != "query must not be empty" {
			t.Fatalf("response message = %q, want query must not be empty", eb.Message)
		}
		if err := telLogger.Close(); err != nil {
			t.Fatalf("telemetry.Close: %v", err)
		}

		records := readLogRecords(t, logBuf)
		if len(records) != 1 {
			t.Fatalf("log records = %+v, want 1 validation record", records)
		}
		logRec := records[0]
		if logRec.Level != "WARN" || logRec.Msg != "request failed" ||
			logRec.RequestID != "log-validation" || logRec.Method != http.MethodPost ||
			logRec.Path != "/v1/search" || logRec.Status != http.StatusBadRequest ||
			logRec.ErrorCode != "invalid_request" || logRec.Error != "query must not be empty" ||
			logRec.ProviderErrors != 0 || logRec.ProviderErrorDetails != "" || logRec.LatencyMS <= 0 {
			t.Errorf("validation log record = %+v", logRec)
		}

		rows := readRequestLogRows(t, path)
		if len(rows) != 1 {
			t.Fatalf("request_log rows = %+v, want 1", rows)
		}
		row := rows[0]
		if row.RequestID != "log-validation" || row.Method != http.MethodPost || row.Path != "/v1/search" ||
			row.Status != http.StatusBadRequest || row.Error != "query must not be empty" ||
			row.ErrorCode != "invalid_request" || row.ProviderErrors != 0 ||
			row.ProviderErrorDetails != "" || row.RateLimited {
			t.Errorf("validation request row = %+v", row)
		}
	})

	t.Run("provider_all_failed_logs_error_with_details", func(t *testing.T) {
		_, path, telLogger := openTelemetryEnv(t)
		logLogger, logBuf := captureLogs()
		const secret = "sk-live-secret-provider-key"
		srv := New(Options{
			Logger:    logLogger,
			Telemetry: telLogger,
			Searcher: searchFunc(func(context.Context, search.Request) (*search.Response, error) {
				return nil, &search.AllFailedError{Errors: []search.ProviderError{{
					Provider:          "tavily",
					Message:           "upstream rejected credential " + secret,
					Error:             "HTTP 429",
					Code:              provider.ErrorCodeRateLimited,
					Retryable:         true,
					RetryAfterSeconds: 27,
					StatusCode:        429,
				}}}
			}),
		})
		req := httptest.NewRequest(http.MethodPost, "/v1/search", strings.NewReader(`{"query":"x"}`))
		req.Header.Set("X-Request-ID", "log-allfailed")
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		assertErrorResponse(t, rec, http.StatusBadGateway, "provider_error")
		if err := telLogger.Close(); err != nil {
			t.Fatalf("telemetry.Close: %v", err)
		}

		const details = "tavily=rate_limited(status=429,retry_after=27s)"
		const wantError = "all search providers failed: tavily: HTTP 429"
		records := readLogRecords(t, logBuf)
		if len(records) != 1 {
			t.Fatalf("log records = %+v, want 1 all-failed record", records)
		}
		logRec := records[0]
		if logRec.Level != "ERROR" || logRec.Msg != "request failed" ||
			logRec.RequestID != "log-allfailed" || logRec.Method != http.MethodPost ||
			logRec.Path != "/v1/search" || logRec.Status != http.StatusBadGateway ||
			logRec.ErrorCode != "provider_error" || logRec.Error != wantError ||
			logRec.ProviderErrors != 1 || logRec.ProviderErrorDetails != details || logRec.LatencyMS <= 0 {
			t.Errorf("all-failed log record = %+v", logRec)
		}
		if strings.Contains(logBuf.String(), secret) {
			t.Errorf("log output leaked provider credential: %s", logBuf.String())
		}

		rows := readRequestLogRows(t, path)
		if len(rows) != 1 {
			t.Fatalf("request_log rows = %+v, want 1", rows)
		}
		row := rows[0]
		if row.RequestID != "log-allfailed" || row.Status != http.StatusBadGateway ||
			row.Error != wantError || row.ErrorCode != "provider_error" ||
			row.ProviderErrors != 1 || row.ProviderErrorDetails != details ||
			!row.RateLimited || row.RetryAfterSeconds != 27 {
			t.Errorf("all-failed request row = %+v", row)
		}
		if strings.Contains(row.Error, secret) || strings.Contains(row.ProviderErrorDetails, secret) {
			t.Errorf("telemetry row leaked provider credential: %+v", row)
		}
	})

	t.Run("partial_search_logs_warn_with_provider_errors", func(t *testing.T) {
		_, path, telLogger := openTelemetryEnv(t)
		logLogger, logBuf := captureLogs()
		srv := New(Options{
			Logger:    logLogger,
			Telemetry: telLogger,
			Searcher: searchFunc(func(context.Context, search.Request) (*search.Response, error) {
				return &search.Response{
					Query:        "x",
					ProviderUsed: "blended(tavily+exa)",
					Results: []provider.SearchResult{{
						Title: "ok", URL: "https://ok.example/", Provider: "tavily",
					}},
					ProviderErrors: []search.ProviderError{{
						Provider: "exa", Message: "timed out", Error: "timeout",
						Code: provider.ErrorCodeTimeout, Retryable: true,
					}},
				}, nil
			}),
		})
		req := httptest.NewRequest(http.MethodPost, "/v1/search", strings.NewReader(`{"query":"x"}`))
		req.Header.Set("X-Request-ID", "log-partial-search")
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		assertJSONResponse(t, rec, http.StatusOK)
		if err := telLogger.Close(); err != nil {
			t.Fatalf("telemetry.Close: %v", err)
		}

		records := readLogRecords(t, logBuf)
		if len(records) != 1 {
			t.Fatalf("log records = %+v, want 1 partial search record", records)
		}
		logRec := records[0]
		if logRec.Level != "WARN" || logRec.Msg != "request completed with provider errors" ||
			logRec.RequestID != "log-partial-search" || logRec.Method != http.MethodPost ||
			logRec.Path != "/v1/search" || logRec.Status != http.StatusOK ||
			logRec.ErrorCode != "" || logRec.Error != "" ||
			logRec.ProviderUsed != "blended(tavily+exa)" ||
			logRec.ProviderErrors != 1 || logRec.ProviderErrorDetails != "exa=timeout" || logRec.LatencyMS <= 0 {
			t.Errorf("partial search log record = %+v", logRec)
		}

		rows := readRequestLogRows(t, path)
		if len(rows) != 1 {
			t.Fatalf("request_log rows = %+v, want 1", rows)
		}
		row := rows[0]
		if row.RequestID != "log-partial-search" || row.Path != "/v1/search" || row.Status != http.StatusOK ||
			row.ProviderUsed != "blended(tavily+exa)" || row.Error != "" || row.ErrorCode != "" ||
			row.ProviderErrors != 1 || row.ProviderErrorDetails != "exa=timeout" || row.RateLimited {
			t.Errorf("partial search request row = %+v", row)
		}
	})

	t.Run("partial_extract_and_research_record_provider_details", func(t *testing.T) {
		_, path, telLogger := openTelemetryEnv(t)
		logLogger, logBuf := captureLogs()
		srv := New(Options{
			Logger:    logLogger,
			Telemetry: telLogger,
			Extractor: extractFunc(func(context.Context, extract.Request) (*extract.Response, error) {
				return &extract.Response{
					Results: []provider.ExtractResult{{
						URL: "https://ok.example/", Content: "fine", Provider: "native",
					}},
					Errors: []extract.URLError{{
						URL:               "https://private.example/secret-page",
						Message:           "failed",
						Error:             "tavily: HTTP 429",
						Provider:          "tavily",
						Code:              provider.ErrorCodeRateLimited,
						Retryable:         true,
						RetryAfterSeconds: 8,
						StatusCode:        429,
						Attempts: []provider.ErrorInfo{
							{Provider: "tavily", Message: "rate limited", Code: provider.ErrorCodeRateLimited, Retryable: true, RetryAfterSeconds: 8, StatusCode: 429},
							{Provider: "native", Message: "not found", Code: provider.ErrorCodeNotFound, StatusCode: 404},
						},
					}},
				}, nil
			}),
			Researcher: researchFunc(func(context.Context, research.Request) (*research.Response, error) {
				return &research.Response{
					Query: "q",
					WebResults: []provider.SearchResult{{
						Title: "R", URL: "https://ok.example/", Provider: "tavily",
					}},
					ProviderErrors: []search.ProviderError{{
						Provider:          "tavily",
						Message:           "rate limited",
						Error:             "HTTP 429",
						Code:              provider.ErrorCodeRateLimited,
						Retryable:         true,
						RetryAfterSeconds: 20,
						StatusCode:        429,
					}},
					ScrapedPages: []research.ScrapedPage{{
						URL:               "https://private.example/secret-research",
						Provider:          "firecrawl",
						Error:             "timed out",
						ErrorCode:         provider.ErrorCodeTimeout,
						RetryAfterSeconds: 3,
					}},
				}, nil
			}),
		})
		extractReq := httptest.NewRequest(http.MethodPost, "/v1/extract", strings.NewReader(`{"urls":["https://ok.example/"]}`))
		extractReq.Header.Set("X-Request-ID", "log-partial-extract")
		extractRec := httptest.NewRecorder()
		srv.ServeHTTP(extractRec, extractReq)
		assertJSONResponse(t, extractRec, http.StatusOK)

		researchReq := httptest.NewRequest(http.MethodPost, "/v1/research", strings.NewReader(`{"query":"q"}`))
		researchReq.Header.Set("X-Request-ID", "log-partial-research")
		researchRec := httptest.NewRecorder()
		srv.ServeHTTP(researchRec, researchReq)
		assertJSONResponse(t, researchRec, http.StatusOK)

		if err := telLogger.Close(); err != nil {
			t.Fatalf("telemetry.Close: %v", err)
		}
		const extractDetails = "tavily=rate_limited(status=429,retry_after=8s); native=not_found(status=404)"
		const researchDetails = "tavily=rate_limited(status=429,retry_after=20s); firecrawl=timeout(retry_after=3s)"

		records := readLogRecords(t, logBuf)
		if len(records) != 2 {
			t.Fatalf("log records = %+v, want 2 partial provider records", records)
		}
		logByRequest := make(map[string]capturedLogRecord, len(records))
		for _, rec := range records {
			logByRequest[rec.RequestID] = rec
		}
		extractLog, ok := logByRequest["log-partial-extract"]
		if !ok {
			t.Fatalf("missing extract log record: %+v", records)
		}
		if extractLog.Level != "WARN" || extractLog.Msg != "request completed with provider errors" ||
			extractLog.Method != http.MethodPost || extractLog.Path != "/v1/extract" ||
			extractLog.Status != http.StatusOK || extractLog.ErrorCode != "" || extractLog.Error != "" ||
			extractLog.ProviderErrors != 1 || extractLog.ProviderErrorDetails != extractDetails {
			t.Errorf("partial extract log record = %+v", extractLog)
		}
		researchLog, ok := logByRequest["log-partial-research"]
		if !ok {
			t.Fatalf("missing research log record: %+v", records)
		}
		if researchLog.Level != "WARN" || researchLog.Msg != "request completed with provider errors" ||
			researchLog.Method != http.MethodPost || researchLog.Path != "/v1/research" ||
			researchLog.Status != http.StatusOK || researchLog.ErrorCode != "" ||
			researchLog.ProviderErrors != 2 || researchLog.ProviderErrorDetails != researchDetails {
			t.Errorf("partial research log record = %+v", researchLog)
		}
		if strings.Contains(logBuf.String(), "private.example") {
			t.Errorf("log output leaked page URLs: %s", logBuf.String())
		}

		rows := readRequestLogRows(t, path)
		if len(rows) != 2 {
			t.Fatalf("request_log rows = %+v, want 2", rows)
		}
		rowByRequest := make(map[string]requestLogRow, len(rows))
		for _, row := range rows {
			rowByRequest[row.RequestID] = row
		}
		extractRow, ok := rowByRequest["log-partial-extract"]
		if !ok {
			t.Fatalf("missing extract telemetry row: %+v", rows)
		}
		if extractRow.Status != http.StatusOK || extractRow.Error != "" || extractRow.ErrorCode != "" ||
			extractRow.ProviderErrors != 1 || extractRow.ProviderErrorDetails != extractDetails {
			t.Errorf("partial extract telemetry row = %+v", extractRow)
		}
		researchRow, ok := rowByRequest["log-partial-research"]
		if !ok {
			t.Fatalf("missing research telemetry row: %+v", rows)
		}
		if researchRow.Status != http.StatusOK || researchRow.Error != "" || researchRow.ErrorCode != "" ||
			researchRow.ProviderErrors != 2 || researchRow.ProviderErrorDetails != researchDetails {
			t.Errorf("partial research telemetry row = %+v", researchRow)
		}
	})
}

func TestMapEndpoint(t *testing.T) {
	t.Parallel()

	t.Run("post_parses_fields_and_encodes_response", func(t *testing.T) {
		var gotReq extract.MapRequest
		srv := New(Options{Mapper: mapFunc(func(_ context.Context, req extract.MapRequest) (*extract.MapResponse, error) {
			gotReq = req
			return &extract.MapResponse{
				URL:      req.URL,
				Provider: "firecrawl",
				Results: []provider.MapResult{
					{URL: "https://a.example/one", Title: "One", Description: "First"},
					{URL: "https://a.example/two"},
				},
			}, nil
		})})
		rec := serve(t, srv, http.MethodPost, "/v1/map", strings.NewReader(`{
			"url":"https://a.example/",
			"query":"docs",
			"provider":"firecrawl",
			"providers":["firecrawl","tavily"],
			"max_results":12,
			"include_subdomains":true,
			"force_fresh":true
		}`))
		assertJSONResponse(t, rec, http.StatusOK)
		wantReq := extract.MapRequest{
			URL:               "https://a.example/",
			Query:             "docs",
			Provider:          "firecrawl",
			Providers:         provider.StringList{"firecrawl", "tavily"},
			MaxResults:        12,
			IncludeSubdomains: true,
			ForceFresh:        true,
		}
		if !reflect.DeepEqual(gotReq, wantReq) {
			t.Errorf("map request = %+v, want %+v", gotReq, wantReq)
		}
		var got extract.MapResponse
		decodeBody(t, rec.Body.Bytes(), &got)
		if got.URL != "https://a.example/" || got.Provider != "firecrawl" || len(got.Results) != 2 ||
			got.Results[0].URL != "https://a.example/one" || got.Results[0].Title != "One" || got.Results[0].Description != "First" ||
			got.Results[1].URL != "https://a.example/two" {
			t.Errorf("map response = %+v", got)
		}
		raw := rec.Body.String()
		if !strings.Contains(raw, `"results":[{"url":"https://a.example/one","title":"One","description":"First"}`) {
			t.Errorf("raw map response shape = %s", raw)
		}
	})

	t.Run("get_parses_query_params", func(t *testing.T) {
		var gotReq extract.MapRequest
		srv := New(Options{Mapper: mapFunc(func(_ context.Context, req extract.MapRequest) (*extract.MapResponse, error) {
			gotReq = req
			return &extract.MapResponse{URL: req.URL, Provider: "tavily", Results: []provider.MapResult{}}, nil
		})})
		target := "/v1/map?" + url.Values{
			"url":                {"https://a.example/"},
			"q":                  {"api"},
			"provider":           {"tavily"},
			"providers":          {"firecrawl,tavily"},
			"max_results":        {"8"},
			"include_subdomains": {"true"},
			"force_fresh":        {"true"},
		}.Encode()
		rec := serve(t, srv, http.MethodGet, target, nil)
		assertJSONResponse(t, rec, http.StatusOK)
		wantReq := extract.MapRequest{
			URL:               "https://a.example/",
			Query:             "api",
			Provider:          "tavily",
			Providers:         provider.StringList{"firecrawl", "tavily"},
			MaxResults:        8,
			IncludeSubdomains: true,
			ForceFresh:        true,
		}
		if !reflect.DeepEqual(gotReq, wantReq) {
			t.Errorf("map request = %+v, want %+v", gotReq, wantReq)
		}
	})

	t.Run("unavailable_missing_url_and_method", func(t *testing.T) {
		srv := New(Options{})
		rec := serve(t, srv, http.MethodPost, "/v1/map", strings.NewReader(`{"url":"https://a.example/"}`))
		assertErrorResponse(t, rec, http.StatusServiceUnavailable, "unavailable")

		called := false
		srv = New(Options{Mapper: mapFunc(func(context.Context, extract.MapRequest) (*extract.MapResponse, error) {
			called = true
			return &extract.MapResponse{}, nil
		})})
		rec = serve(t, srv, http.MethodGet, "/v1/map?q=missing", nil)
		assertErrorResponse(t, rec, http.StatusBadRequest, "invalid_request")
		rec = serve(t, srv, http.MethodGet, "/v1/map?url=https://a.example/&max_results=abc", nil)
		assertErrorResponse(t, rec, http.StatusBadRequest, "invalid_request")
		rec = serve(t, srv, http.MethodDelete, "/v1/map", nil)
		if got := rec.Header().Get("Allow"); got != "GET, POST" {
			t.Errorf("Allow = %q, want GET, POST", got)
		}
		assertErrorResponse(t, rec, http.StatusMethodNotAllowed, "method_not_allowed")
		if called {
			t.Fatal("mapper must not be called for invalid requests")
		}
	})

	t.Run("typed_errors_and_retry_after", func(t *testing.T) {
		srv := New(Options{Mapper: mapFunc(func(_ context.Context, req extract.MapRequest) (*extract.MapResponse, error) {
			switch req.Provider {
			case "invalid":
				return nil, &extract.InvalidRequestError{Message: "invalid url"}
			case "unknown":
				return nil, &extract.UnknownProviderError{Name: "bogus"}
			default:
				return nil, &extract.MapError{Attempts: []provider.ErrorInfo{{
					Provider:          "firecrawl",
					Message:           "HTTP 429 rate limit exceeded",
					Code:              provider.ErrorCodeRateLimited,
					Hint:              "retry later",
					Retryable:         true,
					RetryAfterSeconds: 9,
					StatusCode:        429,
					UpstreamCode:      "RATE_LIMIT",
					RequestID:         "upstream-1",
					Param:             "url",
					DocsURL:           "https://docs.example/errors#rate_limited",
				}}}
			}
		})})
		rec := serve(t, srv, http.MethodPost, "/v1/map", strings.NewReader(`{"url":"https://a.example/","provider":"invalid"}`))
		assertErrorResponse(t, rec, http.StatusBadRequest, "invalid_request")
		rec = serve(t, srv, http.MethodPost, "/v1/map", strings.NewReader(`{"url":"https://a.example/","provider":"unknown"}`))
		assertErrorResponse(t, rec, http.StatusBadRequest, "invalid_request")

		req := httptest.NewRequest(http.MethodPost, "/v1/map", strings.NewReader(`{"url":"https://a.example/","provider":"firecrawl"}`))
		req.Header.Set("X-Request-ID", "map-req-1")
		rec = httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		assertJSONResponse(t, rec, http.StatusBadGateway)
		if got := rec.Header().Get("Retry-After"); got != "9" {
			t.Errorf("Retry-After = %q, want 9", got)
		}
		var env struct {
			Error             string               `json:"error"`
			Code              string               `json:"code"`
			Message           string               `json:"message"`
			Status            int                  `json:"status"`
			Retryable         bool                 `json:"retryable"`
			RetryAfterSeconds int                  `json:"retry_after_seconds"`
			Hint              string               `json:"hint"`
			RequestID         string               `json:"request_id"`
			UpstreamCode      string               `json:"upstream_code"`
			Param             string               `json:"param"`
			DocsURL           string               `json:"docs_url"`
			Attempts          []provider.ErrorInfo `json:"attempts"`
			ProviderErrors    []provider.ErrorInfo `json:"provider_errors"`
		}
		decodeBody(t, rec.Body.Bytes(), &env)
		if env.Error != "provider_error" || env.Code != "provider_error" || env.Status != http.StatusBadGateway ||
			!env.Retryable || env.RetryAfterSeconds != 9 || env.Hint == "" || env.Message == "" {
			t.Errorf("map error envelope = %+v", env)
		}
		if env.UpstreamCode != "RATE_LIMIT" || env.Param != "url" || env.DocsURL != "https://docs.example/errors#rate_limited" {
			t.Errorf("map top-level enrichment = %+v", env)
		}
		if env.RequestID != "map-req-1" || rec.Header().Get("X-Request-ID") != env.RequestID {
			t.Errorf("request_id = %q, header = %q, want map-req-1", env.RequestID, rec.Header().Get("X-Request-ID"))
		}
		if len(env.ProviderErrors) != 0 {
			t.Errorf("map error provider_errors = %+v, want omitted in favor of attempts", env.ProviderErrors)
		}
		if strings.Contains(rec.Body.String(), `"provider_errors"`) {
			t.Errorf("map error JSON unexpectedly includes provider_errors: %s", rec.Body.Bytes())
		}
		if len(env.Attempts) != 1 {
			t.Fatalf("map error attempts = %+v, want 1 attempt", env.Attempts)
		}
		attempt := env.Attempts[0]
		if attempt.Provider != "firecrawl" || attempt.UpstreamCode != "RATE_LIMIT" || attempt.RequestID != "upstream-1" ||
			attempt.Param != "url" || attempt.DocsURL != "https://docs.example/errors#rate_limited" ||
			attempt.RetryAfterSeconds != 9 || attempt.StatusCode != 429 || !attempt.Retryable {
			t.Errorf("map attempt = %+v", attempt)
		}
	})
}

func TestExtractSchemaPromptDepth(t *testing.T) {
	t.Parallel()

	t.Run("post_passes_fields_and_encodes_raw_json", func(t *testing.T) {
		var gotReq extract.Request
		srv := New(Options{Extractor: extractFunc(func(_ context.Context, req extract.Request) (*extract.Response, error) {
			gotReq = req
			return &extract.Response{Results: []provider.ExtractResult{{
				URL:      req.URLs[0],
				Content:  "body",
				Provider: "firecrawl",
				JSON:     stdjson.RawMessage(`{"title":"Hello","tags":["a"]}`),
			}}}, nil
		})})
		rec := serve(t, srv, http.MethodPost, "/v1/extract", strings.NewReader(`{
			"urls":["https://a.example/"],
			"schema":{"type":"object","properties":{"title":{"type":"string"}}},
			"prompt":"Extract the title",
			"extraction_depth":"advanced"
		}`))
		assertJSONResponse(t, rec, http.StatusOK)
		if gotReq.Prompt != "Extract the title" || gotReq.ExtractionDepth != "advanced" ||
			!strings.Contains(string(gotReq.Schema), `"title"`) {
			t.Errorf("extract request = %+v (schema %s)", gotReq, gotReq.Schema)
		}
		if !strings.Contains(rec.Body.String(), `"json":{"title":"Hello","tags":["a"]}`) {
			t.Errorf("response body missing raw json object: %s", rec.Body.String())
		}
		var decoded struct {
			Results []struct {
				JSON map[string]any `json:"json"`
			} `json:"results"`
		}
		decodeBody(t, rec.Body.Bytes(), &decoded)
		if len(decoded.Results) != 1 || decoded.Results[0].JSON["title"] != "Hello" {
			t.Errorf("decoded json field = %+v", decoded)
		}
	})

	t.Run("get_passes_fields_and_validates_schema", func(t *testing.T) {
		var gotReq extract.Request
		srv := New(Options{Extractor: extractFunc(func(_ context.Context, req extract.Request) (*extract.Response, error) {
			gotReq = req
			return &extract.Response{Results: []provider.ExtractResult{}}, nil
		})})
		target := "/v1/extract?" + url.Values{
			"url":              {"https://a.example/"},
			"prompt":           {"summarize"},
			"extraction_depth": {"deep"},
			"schema":           {`{"type":"object"}`},
		}.Encode()
		rec := serve(t, srv, http.MethodGet, target, nil)
		assertJSONResponse(t, rec, http.StatusOK)
		if gotReq.Prompt != "summarize" || gotReq.ExtractionDepth != "deep" || string(gotReq.Schema) != `{"type":"object"}` {
			t.Errorf("GET extract request = %+v schema=%s", gotReq, gotReq.Schema)
		}

		called := false
		srv = New(Options{Extractor: extractFunc(func(context.Context, extract.Request) (*extract.Response, error) {
			called = true
			return &extract.Response{}, nil
		})})
		rec = serve(t, srv, http.MethodGet, "/v1/extract?url=https://a.example/&schema=%7Binvalid", nil)
		assertErrorResponse(t, rec, http.StatusBadRequest, "invalid_request")
		if called {
			t.Fatal("extractor must not be called for invalid schema")
		}
	})

	t.Run("all_failed_sets_retry_after_and_request_id", func(t *testing.T) {
		srv := New(Options{Extractor: extractFunc(func(context.Context, extract.Request) (*extract.Response, error) {
			return &extract.Response{Errors: []extract.URLError{{
				URL:               "https://a.example/",
				Message:           "rate limited",
				Error:             "HTTP 429",
				Code:              provider.ErrorCodeRateLimited,
				Retryable:         true,
				RetryAfterSeconds: 4,
			}}}, nil
		})})
		req := httptest.NewRequest(http.MethodPost, "/v1/extract", strings.NewReader(`{"urls":["https://a.example/"]}`))
		req.Header.Set("X-Request-ID", "extract-req-1")
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		assertJSONResponse(t, rec, http.StatusBadGateway)
		if got := rec.Header().Get("Retry-After"); got != "4" {
			t.Errorf("Retry-After = %q, want 4", got)
		}
		var env struct {
			RequestID         string `json:"request_id"`
			RetryAfterSeconds int    `json:"retry_after_seconds"`
		}
		decodeBody(t, rec.Body.Bytes(), &env)
		if env.RequestID != "extract-req-1" || env.RetryAfterSeconds != 4 {
			t.Errorf("extract top-level error = %+v", env)
		}
	})
}

func TestHTTPErrorEnrichmentFromProviderInfo(t *testing.T) {
	t.Parallel()

	srv := New(Options{Researcher: researchFunc(func(context.Context, research.Request) (*research.Response, error) {
		return nil, &provider.HTTPError{
			Provider:     "tavily",
			Status:       http.StatusTooManyRequests,
			Body:         "slow down",
			Retryable:    true,
			RetryAfter:   6 * time.Second,
			UpstreamCode: "RATE_LIMIT",
			RequestID:    "upstream-req-9",
			Param:        "query",
		}
	})})
	req := httptest.NewRequest(http.MethodPost, "/v1/research", strings.NewReader(`{"query":"x"}`))
	req.Header.Set("X-Request-ID", "research-req-1")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	assertJSONResponse(t, rec, http.StatusBadGateway)
	if got := rec.Header().Get("Retry-After"); got != "6" {
		t.Errorf("Retry-After = %q, want 6", got)
	}
	var env struct {
		Error             string `json:"error"`
		RequestID         string `json:"request_id"`
		Param             string `json:"param"`
		DocsURL           string `json:"docs_url"`
		UpstreamCode      string `json:"upstream_code"`
		RetryAfterSeconds int    `json:"retry_after_seconds"`
		Retryable         bool   `json:"retryable"`
	}
	decodeBody(t, rec.Body.Bytes(), &env)
	if env.Error != "provider_error" || env.RequestID != "research-req-1" || env.Param != "query" ||
		env.UpstreamCode != "RATE_LIMIT" || env.RetryAfterSeconds != 6 || !env.Retryable {
		t.Errorf("enriched research error = %+v", env)
	}
	if env.DocsURL == "" || !strings.Contains(env.DocsURL, "docs/errors.md#rate_limited") {
		t.Errorf("docs_url = %q, want docs link for rate_limited", env.DocsURL)
	}
	if got := rec.Header().Get("X-Request-ID"); got != env.RequestID {
		t.Errorf("X-Request-ID = %q, body request_id = %q", got, env.RequestID)
	}
}

func TestHTTPTelemetryExtractNestedAttemptRateLimit(t *testing.T) {
	t.Parallel()
	_, path, logger := openTelemetryEnv(t)
	srv := New(Options{
		Telemetry: logger,
		Extractor: extractFunc(func(context.Context, extract.Request) (*extract.Response, error) {
			return &extract.Response{Errors: []extract.URLError{{
				URL:               "https://a.example/",
				Message:           "all extraction providers failed for one or more URLs",
				Error:             "tavily: HTTP 429",
				Code:              provider.ErrorCodeExtractFailed,
				Retryable:         true,
				RetryAfterSeconds: 4,
				Attempts: []provider.ErrorInfo{{
					Provider:          "tavily",
					Message:           "HTTP 429 rate limit exceeded",
					Code:              provider.ErrorCodeRateLimited,
					Retryable:         true,
					RetryAfterSeconds: 4,
					StatusCode:        429,
				}},
			}}}, nil
		}),
	})
	req := httptest.NewRequest(http.MethodPost, "/v1/extract", strings.NewReader(`{"urls":["https://a.example/"]}`))
	req.Header.Set("X-Request-ID", "nested-attempt-1")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("extract status = %d, want 502", rec.Code)
	}
	if err := logger.Close(); err != nil {
		t.Fatalf("telemetry.Close: %v", err)
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	defer func() { _ = db.Close() }()
	var (
		errorCode   string
		rateLimited int
		retryAfter  int
		providers   int
	)
	if err := db.QueryRow(`SELECT error_code, rate_limited, retry_after_seconds, provider_errors
		FROM request_log WHERE request_id = 'nested-attempt-1'`).
		Scan(&errorCode, &rateLimited, &retryAfter, &providers); err != nil {
		t.Fatalf("query request_log: %v", err)
	}
	if errorCode != "provider_error" || rateLimited != 1 || retryAfter != 4 || providers != 1 {
		t.Errorf("HTTP nested-attempt error row = code:%q rate_limited:%d retry_after:%d provider_errors:%d",
			errorCode, rateLimited, retryAfter, providers)
	}
}

func TestHTTPTelemetryErrorObservability(t *testing.T) {
	t.Parallel()
	st, path, logger := openTelemetryEnv(t)
	srv := New(Options{
		Telemetry: logger,
		Searcher: searchFunc(func(context.Context, search.Request) (*search.Response, error) {
			return nil, &search.AllFailedError{Errors: []search.ProviderError{{
				Provider:          "tavily",
				Message:           "HTTP 429 rate limit exceeded",
				Error:             "HTTP 429",
				Code:              provider.ErrorCodeRateLimited,
				Retryable:         true,
				RetryAfterSeconds: 12,
				StatusCode:        429,
			}}}
		}),
		Extractor: extractFunc(func(context.Context, extract.Request) (*extract.Response, error) {
			return &extract.Response{Errors: []extract.URLError{{
				URL:               "https://a.example/",
				Message:           "rate limited",
				Error:             "HTTP 429",
				Code:              provider.ErrorCodeRateLimited,
				Retryable:         true,
				RetryAfterSeconds: 5,
			}}}, nil
		}),
	})
	req := httptest.NewRequest(http.MethodPost, "/v1/search", strings.NewReader(`{"query":"x"}`))
	req.Header.Set("X-Request-ID", "telemetry-err-1")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("search status = %d, want 502", rec.Code)
	}
	req = httptest.NewRequest(http.MethodPost, "/v1/extract", strings.NewReader(`{"urls":["https://a.example/"]}`))
	req.Header.Set("X-Request-ID", "telemetry-err-2")
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("extract status = %d, want 502", rec.Code)
	}
	if err := logger.Close(); err != nil {
		t.Fatalf("telemetry.Close: %v", err)
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	defer func() { _ = db.Close() }()
	rows, err := db.Query(`SELECT request_id, error_code, rate_limited, retry_after_seconds, provider_errors
		FROM request_log ORDER BY id`)
	if err != nil {
		t.Fatalf("query request_log: %v", err)
	}
	defer func() { _ = rows.Close() }()
	type logRow struct {
		requestID   string
		errorCode   string
		rateLimited bool
		retryAfter  int
		providers   int
	}
	var got []logRow
	for rows.Next() {
		var row logRow
		var rateLimited int
		if err := rows.Scan(&row.requestID, &row.errorCode, &rateLimited, &row.retryAfter, &row.providers); err != nil {
			t.Fatalf("scan request_log: %v", err)
		}
		row.rateLimited = rateLimited != 0
		got = append(got, row)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate request_log: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("request_log rows = %+v, want 2", got)
	}
	if got[0].requestID != "telemetry-err-1" || got[0].errorCode != "provider_error" || !got[0].rateLimited ||
		got[0].retryAfter != 12 || got[0].providers != 1 {
		t.Errorf("search error row = %+v", got[0])
	}
	if got[1].requestID != "telemetry-err-2" || got[1].errorCode != "provider_error" || !got[1].rateLimited ||
		got[1].retryAfter != 5 || got[1].providers != 1 {
		t.Errorf("extract error row = %+v", got[1])
	}
	breakdown, err := st.RequestLogErrorBreakdown(time.Hour)
	if err != nil {
		t.Fatalf("RequestLogErrorBreakdown: %v", err)
	}
	if breakdown["provider_error"] != 2 {
		t.Errorf("error breakdown = %+v, want provider_error=2", breakdown)
	}
	rateLimited, err := st.RequestLogRateLimitedCount(time.Hour)
	if err != nil || rateLimited != 2 {
		t.Errorf("RequestLogRateLimitedCount = (%d, %v), want (2, nil)", rateLimited, err)
	}
	totalProviderErrors, err := st.RequestLogProviderErrorCount(time.Hour)
	if err != nil || totalProviderErrors != 2 {
		t.Errorf("RequestLogProviderErrorCount = (%d, %v), want (2, nil)", totalProviderErrors, err)
	}
}

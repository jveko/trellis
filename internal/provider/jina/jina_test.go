package jina_test

import (
	"context"
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jveko/trellis/internal/keypool"
	"github.com/jveko/trellis/internal/provider"
	"github.com/jveko/trellis/internal/provider/jina"
)

type extractRequestBody struct {
	URL         string `json:"url"`
	RespondWith string `json:"respondWith"`
}

type capturedRequest struct {
	method     string
	path       string
	requestURI string
	header     http.Header
	body       extractRequestBody
}

type requestLog struct {
	mu    sync.Mutex
	auths []string
	n     int
}

func (l *requestLog) add(r *http.Request) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.auths = append(l.auths, r.Header.Get("Authorization"))
	l.n++
	return l.n
}

func (l *requestLog) count() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.n
}

func (l *requestLog) authorizations() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.auths...)
}

func writeJSON(w http.ResponseWriter, body string) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = io.WriteString(w, body)
}

func newCaptureServer(t *testing.T, response string) (*httptest.Server, func() capturedRequest) {
	t.Helper()
	var (
		mu  sync.Mutex
		got capturedRequest
		has bool
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read body: %v", err)
		}
		var body extractRequestBody
		if err := json.Unmarshal(data, &body); err != nil {
			t.Errorf("decode body: %v", err)
		}
		mu.Lock()
		got = capturedRequest{
			method:     r.Method,
			path:       r.URL.Path,
			requestURI: r.RequestURI,
			header:     r.Header.Clone(),
			body:       body,
		}
		has = true
		mu.Unlock()
		writeJSON(w, response)
	}))
	return srv, func() capturedRequest {
		mu.Lock()
		defer mu.Unlock()
		if !has {
			t.Fatal("server did not receive a request")
		}
		return got
	}
}

func assertEmptyContentError(t *testing.T, err error) {
	t.Helper()
	var httpErr *provider.HTTPError
	if !errors.As(err, &httpErr) {
		t.Fatalf("error = %v, want *provider.HTTPError", err)
	}
	if httpErr.Provider != "jina" || httpErr.Status != 0 || httpErr.Body != "empty content" {
		t.Fatalf("HTTPError = %+v, want jina status 0 body %q", *httpErr, "empty content")
	}
	if httpErr.Retryable || httpErr.RetryAfter != 0 {
		t.Fatalf("HTTPError = %+v, want non-retryable without cooldown", *httpErr)
	}
}

func TestStatusAndCapabilities(t *testing.T) {
	t.Parallel()

	p := jina.New(jina.Config{APIKeys: []string{"k1", "k2"}})
	if got := p.Name(); got != "jina" {
		t.Fatalf("Name() = %q, want jina", got)
	}
	if jina.DefaultBaseURL != "https://r.jina.ai" {
		t.Fatalf("DefaultBaseURL = %q, want https://r.jina.ai", jina.DefaultBaseURL)
	}
	caps := p.Capabilities()
	if len(caps) != 1 || caps[0] != provider.CapExtract {
		t.Fatalf("Capabilities() = %v, want exactly [%q]", caps, provider.CapExtract)
	}
	if caps.Has(provider.CapSearch) {
		t.Fatalf("Capabilities() = %v, must not include search", caps)
	}
	if got := p.AvailableKeys(); got != 2 {
		t.Fatalf("AvailableKeys() = %d, want 2", got)
	}
	if got := p.CircuitState(); got != "closed" {
		t.Fatalf("CircuitState() = %q, want closed", got)
	}

	t.Run("AvailableKeys reflects ready pooled keys", func(t *testing.T) {
		t.Parallel()
		pool := keypool.New([]string{"k1", "k2"})
		pool.Cool(0, time.Minute)
		p := jina.New(jina.Config{Keys: pool})
		if got := p.AvailableKeys(); got != 1 {
			t.Fatalf("AvailableKeys() = %d, want 1 with one cooling key", got)
		}
	})

	t.Run("keyless and empty pools report zero keys", func(t *testing.T) {
		t.Parallel()
		tests := []struct {
			name string
			cfg  jina.Config
		}{
			{name: "empty config", cfg: jina.Config{}},
			{name: "keyless", cfg: jina.Config{Keyless: true}},
			{name: "keyless empty slice", cfg: jina.Config{APIKeys: []string{}, Keyless: true}},
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				p := jina.New(tc.cfg)
				if got := p.AvailableKeys(); got != 0 {
					t.Fatalf("AvailableKeys() = %d, want 0", got)
				}
				if got := p.CircuitState(); got != "closed" {
					t.Fatalf("CircuitState() = %q, want closed", got)
				}
			})
		}
	})
}

func TestExtractRequestShape(t *testing.T) {
	t.Parallel()

	t.Run("keyed request headers body and path", func(t *testing.T) {
		t.Parallel()
		srv, captured := newCaptureServer(t, `{"code":200,"status":20000,"data":{"content":"ok"}}`)
		defer srv.Close()
		p := jina.New(jina.Config{
			APIKeys: []string{"jina-key"},
			BaseURL: srv.URL + "/",
			Client:  srv.Client(),
		})
		out, err := p.Extract(context.Background(), provider.ExtractQuery{URL: "https://example.com/page"})
		if err != nil {
			t.Fatalf("Extract() error = %v", err)
		}
		if out.Content != "ok" {
			t.Fatalf("Content = %q, want ok", out.Content)
		}
		got := captured()
		if got.method != http.MethodPost {
			t.Fatalf("method = %q, want POST", got.method)
		}
		if got.path != "/" || got.requestURI != "/" {
			t.Fatalf("path = %q request URI = %q, want / (no double slash)", got.path, got.requestURI)
		}
		if got.body.URL != "https://example.com/page" || got.body.RespondWith != "content" {
			t.Fatalf("body = %+v, want url and respondWith content", got.body)
		}
		if auth := got.header.Get("Authorization"); auth != "Bearer jina-key" {
			t.Fatalf("Authorization = %q, want Bearer jina-key", auth)
		}
		if ct := got.header.Get("Content-Type"); ct != "application/json" {
			t.Fatalf("Content-Type = %q, want application/json", ct)
		}
		if accept := got.header.Get("Accept"); accept != "application/json" {
			t.Fatalf("Accept = %q, want application/json", accept)
		}
		if respondWith := got.header.Get("X-Respond-With"); respondWith != "content" {
			t.Fatalf("X-Respond-With = %q, want content", respondWith)
		}
		if values := got.header.Values("X-No-Cache"); len(values) != 0 {
			t.Fatalf("X-No-Cache = %v, want absent", values)
		}
	})

	t.Run("formats map to respondWith", func(t *testing.T) {
		t.Parallel()
		tests := []struct {
			name    string
			formats []string
			want    string
		}{
			{name: "nil defaults to content", formats: nil, want: "content"},
			{name: "empty defaults to content", formats: []string{}, want: "content"},
			{name: "content", formats: []string{"content"}, want: "content"},
			{name: "markdown", formats: []string{"markdown"}, want: "markdown"},
			{name: "md alias", formats: []string{"md"}, want: "markdown"},
			{name: "md alias normalized", formats: []string{" MD "}, want: "markdown"},
			{name: "html", formats: []string{"html"}, want: "html"},
			{name: "html normalized", formats: []string{" HTML "}, want: "html"},
			{name: "text", formats: []string{"text"}, want: "text"},
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				srv, captured := newCaptureServer(t, `{"code":200,"status":20000,"data":{"content":"ok"}}`)
				defer srv.Close()
				p := jina.New(jina.Config{APIKeys: []string{"jina-key"}, BaseURL: srv.URL, Client: srv.Client()})
				if _, err := p.Extract(context.Background(), provider.ExtractQuery{
					URL:     "https://example.com/doc",
					Formats: tc.formats,
				}); err != nil {
					t.Fatalf("Extract() error = %v", err)
				}
				got := captured()
				if got.body.RespondWith != tc.want {
					t.Fatalf("body respondWith = %q, want %q", got.body.RespondWith, tc.want)
				}
				if got.header.Get("X-Respond-With") != tc.want {
					t.Fatalf("X-Respond-With = %q, want %q", got.header.Get("X-Respond-With"), tc.want)
				}
				if got.body.URL != "https://example.com/doc" {
					t.Fatalf("body url = %q, want https://example.com/doc", got.body.URL)
				}
			})
		}
	})

	t.Run("ForceFresh sets X-No-Cache", func(t *testing.T) {
		t.Parallel()
		srv, captured := newCaptureServer(t, `{"code":200,"status":20000,"data":{"content":"ok"}}`)
		defer srv.Close()
		p := jina.New(jina.Config{APIKeys: []string{"jina-key"}, BaseURL: srv.URL, Client: srv.Client()})
		if _, err := p.Extract(context.Background(), provider.ExtractQuery{
			URL:        "https://example.com/fresh",
			ForceFresh: true,
		}); err != nil {
			t.Fatalf("Extract() error = %v", err)
		}
		if got := captured().header.Get("X-No-Cache"); got != "true" {
			t.Fatalf("X-No-Cache = %q, want true", got)
		}
	})
}

func TestKeylessAndAuthGating(t *testing.T) {
	t.Parallel()

	t.Run("keyless succeeds without Authorization", func(t *testing.T) {
		t.Parallel()
		srv, captured := newCaptureServer(t, `{"code":200,"status":20000,"data":{"content":"public body"}}`)
		defer srv.Close()
		p := jina.New(jina.Config{Keyless: true, BaseURL: srv.URL, Client: srv.Client()})
		out, err := p.Extract(context.Background(), provider.ExtractQuery{URL: "https://example.com/page"})
		if err != nil {
			t.Fatalf("Extract() error = %v", err)
		}
		if out.Content != "public body" || out.Provider != "jina" {
			t.Fatalf("result = %+v, want keyless content from jina", out)
		}
		if values := captured().header.Values("Authorization"); len(values) != 0 {
			t.Fatalf("Authorization headers = %v, want absent", values)
		}
	})

	t.Run("keys take precedence over Keyless", func(t *testing.T) {
		t.Parallel()
		srv, captured := newCaptureServer(t, `{"code":200,"status":20000,"data":{"content":"keyed body"}}`)
		defer srv.Close()
		p := jina.New(jina.Config{
			APIKeys: []string{"pool-key"},
			Keyless: true,
			BaseURL: srv.URL,
			Client:  srv.Client(),
		})
		if _, err := p.Extract(context.Background(), provider.ExtractQuery{URL: "https://example.com/page"}); err != nil {
			t.Fatalf("Extract() error = %v", err)
		}
		if got := captured().header.Get("Authorization"); got != "Bearer pool-key" {
			t.Fatalf("Authorization = %q, want Bearer pool-key", got)
		}
	})

	t.Run("no keys and not keyless returns configuration error", func(t *testing.T) {
		t.Parallel()
		var log requestLog
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			log.add(r)
			writeJSON(w, `{"code":200,"status":20000,"data":{"content":"should not happen"}}`)
		}))
		defer srv.Close()
		p := jina.New(jina.Config{BaseURL: srv.URL, Client: srv.Client()})
		_, err := p.Extract(context.Background(), provider.ExtractQuery{URL: "https://example.com/page"})
		if err == nil {
			t.Fatal("Extract() error = nil, want configuration error")
		}
		if !strings.Contains(err.Error(), "jina: no API keys configured") {
			t.Fatalf("error = %q, want jina: no API keys configured", err)
		}
		if got := log.count(); got != 0 {
			t.Fatalf("requests = %d, want 0", got)
		}
	})
}

func TestExtractResponseMapping(t *testing.T) {
	t.Parallel()

	t.Run("full envelope mapping", func(t *testing.T) {
		t.Parallel()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, `{"code":200,"status":20000,"data":{`+
				`"title":"Example Title",`+
				`"description":"Example description",`+
				`"content":"# Body content",`+
				`"finalUrl":"https://final.example/page",`+
				`"url":"https://requested.example/page",`+
				`"warning":"target returned a soft error",`+
				`"metadata":{"lang":"en"}}}`)
		}))
		defer srv.Close()
		p := jina.New(jina.Config{APIKeys: []string{"jina-key"}, BaseURL: srv.URL, Client: srv.Client()})
		out, err := p.Extract(context.Background(), provider.ExtractQuery{URL: "https://input.example/page"})
		if err != nil {
			t.Fatalf("Extract() error = %v", err)
		}
		if out.URL != "https://final.example/page" {
			t.Fatalf("URL = %q, want finalUrl https://final.example/page", out.URL)
		}
		if out.Title != "Example Title" {
			t.Fatalf("Title = %q, want Example Title", out.Title)
		}
		if out.Description != "Example description" {
			t.Fatalf("Description = %q, want Example description", out.Description)
		}
		if out.Language != "en" {
			t.Fatalf("Language = %q, want en", out.Language)
		}
		if out.Content != "# Body content" {
			t.Fatalf("Content = %q, want # Body content", out.Content)
		}
		if out.Provider != "jina" {
			t.Fatalf("Provider = %q, want jina", out.Provider)
		}
		if out.Truncated {
			t.Fatal("Truncated = true, want false")
		}
		if len(out.Warnings) != 1 || out.Warnings[0] != "target returned a soft error" {
			t.Fatalf("Warnings = %v, want [target returned a soft error]", out.Warnings)
		}
	})

	t.Run("URL preference and absent warnings", func(t *testing.T) {
		t.Parallel()
		tests := []struct {
			name string
			data string
			want string
		}{
			{name: "finalUrl wins over url", data: `{"content":"ok","finalUrl":"https://final.test","url":"https://intermediate.test"}`, want: "https://final.test"},
			{name: "falls back to url", data: `{"content":"ok","url":"https://intermediate.test"}`, want: "https://intermediate.test"},
			{name: "falls back to query url", data: `{"content":"ok"}`, want: "https://queried.test"},
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					writeJSON(w, `{"code":200,"status":20000,"data":`+tc.data+`}`)
				}))
				defer srv.Close()
				p := jina.New(jina.Config{APIKeys: []string{"jina-key"}, BaseURL: srv.URL, Client: srv.Client()})
				out, err := p.Extract(context.Background(), provider.ExtractQuery{URL: "https://queried.test"})
				if err != nil {
					t.Fatalf("Extract() error = %v", err)
				}
				if out.URL != tc.want {
					t.Fatalf("URL = %q, want %q", out.URL, tc.want)
				}
				if len(out.Warnings) != 0 {
					t.Fatalf("Warnings = %v, want empty", out.Warnings)
				}
			})
		}
	})

	t.Run("text fallback", func(t *testing.T) {
		t.Parallel()
		tests := []struct {
			name    string
			formats []string
			data    string
			want    string
			wantErr bool
		}{
			{
				name:    "text mode uses data.text when content empty",
				formats: []string{"text"},
				data:    `{"content":"","text":"plain body"}`,
				want:    "plain body",
			},
			{
				name:    "text mode uses data.text when content whitespace",
				formats: []string{"text"},
				data:    `{"content":" \n\t ","text":"plain body"}`,
				want:    "plain body",
			},
			{
				name:    "text mode prefers content when present",
				formats: []string{"text"},
				data:    `{"content":"rich body","text":"plain body"}`,
				want:    "rich body",
			},
			{
				name:    "content mode does not fall back to text",
				formats: nil,
				data:    `{"content":"","text":"plain body"}`,
				wantErr: true,
			},
			{
				name:    "explicit content format does not fall back to text",
				formats: []string{"content"},
				data:    `{"content":"","text":"plain body"}`,
				wantErr: true,
			},
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					writeJSON(w, `{"code":200,"status":20000,"data":`+tc.data+`}`)
				}))
				defer srv.Close()
				p := jina.New(jina.Config{APIKeys: []string{"jina-key"}, BaseURL: srv.URL, Client: srv.Client()})
				out, err := p.Extract(context.Background(), provider.ExtractQuery{
					URL:     "https://example.com/page",
					Formats: tc.formats,
				})
				if tc.wantErr {
					assertEmptyContentError(t, err)
					return
				}
				if err != nil {
					t.Fatalf("Extract() error = %v", err)
				}
				if out.Content != tc.want {
					t.Fatalf("Content = %q, want %q", out.Content, tc.want)
				}
			})
		}
	})

	t.Run("empty content errors", func(t *testing.T) {
		t.Parallel()
		tests := []struct {
			name     string
			formats  []string
			response string
		}{
			{name: "nil data", response: `{"code":200,"status":20000,"data":null}`},
			{name: "missing data", response: `{"code":200,"status":20000}`},
			{name: "empty data object", response: `{"code":200,"status":20000,"data":{}}`},
			{name: "whitespace content", response: `{"code":200,"status":20000,"data":{"content":"  \n\t "}}`},
			{
				name:     "text mode whitespace content and text",
				formats:  []string{"text"},
				response: `{"code":200,"status":20000,"data":{"content":" \n ","text":"\t "}}`,
			},
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					writeJSON(w, tc.response)
				}))
				defer srv.Close()
				p := jina.New(jina.Config{APIKeys: []string{"jina-key"}, BaseURL: srv.URL, Client: srv.Client()})
				out, err := p.Extract(context.Background(), provider.ExtractQuery{
					URL:     "https://example.com/page",
					Formats: tc.formats,
				})
				if err == nil {
					t.Fatalf("Extract() result = %+v, want empty content error", out)
				}
				assertEmptyContentError(t, err)
			})
		}
	})

	t.Run("truncation", func(t *testing.T) {
		t.Parallel()
		tests := []struct {
			name          string
			content       string
			maxChars      int
			wantContent   string
			wantTruncated bool
		}{
			{
				name:          "default truncates beyond 8000",
				content:       strings.Repeat("a", 8001),
				wantContent:   strings.Repeat("a", 8000),
				wantTruncated: true,
			},
			{
				name:          "default keeps exactly 8000",
				content:       strings.Repeat("a", 8000),
				wantContent:   strings.Repeat("a", 8000),
				wantTruncated: false,
			},
			{
				name:          "explicit MaxChars truncates",
				content:       "0123456789ABCDEF",
				maxChars:      10,
				wantContent:   "0123456789",
				wantTruncated: true,
			},
			{
				name:          "explicit MaxChars exact boundary",
				content:       "0123456789",
				maxChars:      10,
				wantContent:   "0123456789",
				wantTruncated: false,
			},
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					writeJSON(w, `{"code":200,"status":20000,"data":{"content":"`+tc.content+`"}}`)
				}))
				defer srv.Close()
				p := jina.New(jina.Config{APIKeys: []string{"jina-key"}, BaseURL: srv.URL, Client: srv.Client()})
				out, err := p.Extract(context.Background(), provider.ExtractQuery{
					URL:      "https://example.com/long",
					MaxChars: tc.maxChars,
				})
				if err != nil {
					t.Fatalf("Extract() error = %v", err)
				}
				if out.Content != tc.wantContent {
					t.Fatalf("Content = %q (len %d), want len %d", out.Content, len(out.Content), len(tc.wantContent))
				}
				if out.Truncated != tc.wantTruncated {
					t.Fatalf("Truncated = %v, want %v", out.Truncated, tc.wantTruncated)
				}
			})
		}
	})
}

func TestEnvelopeErrorMapping(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name          string
		response      string
		wantStatus    int
		wantBody      string
		wantRetryable bool
	}{
		{
			name:       "readable message preferred",
			response:   `{"code":422,"message":"short","readableMessage":"Readable reason","name":"Validation"}`,
			wantStatus: 422,
			wantBody:   "Readable reason",
		},
		{
			name:       "message fallback",
			response:   `{"code":400,"message":"bad request","name":"Bad"}`,
			wantStatus: 400,
			wantBody:   "bad request",
		},
		{
			name:       "name fallback",
			response:   `{"code":404,"name":"NotFound"}`,
			wantStatus: 404,
			wantBody:   "NotFound",
		},
		{
			name:          "default body and retryable 500",
			response:      `{"code":500}`,
			wantStatus:    500,
			wantBody:      "request failed",
			wantRetryable: true,
		},
		{
			name:          "retryable 429",
			response:      `{"code":429,"message":"slow down"}`,
			wantStatus:    429,
			wantBody:      "slow down",
			wantRetryable: true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				writeJSON(w, tc.response)
			}))
			defer srv.Close()
			p := jina.New(jina.Config{APIKeys: []string{"jina-key"}, BaseURL: srv.URL, Client: srv.Client()})
			_, err := p.Extract(context.Background(), provider.ExtractQuery{URL: "https://example.com/page"})
			var httpErr *provider.HTTPError
			if !errors.As(err, &httpErr) {
				t.Fatalf("error = %v, want *provider.HTTPError", err)
			}
			if httpErr.Provider != "jina" || httpErr.Status != tc.wantStatus ||
				httpErr.Body != tc.wantBody || httpErr.Retryable != tc.wantRetryable {
				t.Fatalf("HTTPError = %+v, want jina status %d body %q retryable %v",
					*httpErr, tc.wantStatus, tc.wantBody, tc.wantRetryable)
			}
		})
	}
}

func TestExtractSoftTargetErrors(t *testing.T) {
	t.Parallel()

	t.Run("target 404 with content and warning succeeds", func(t *testing.T) {
		t.Parallel()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			writeJSON(w, `{"code":200,"status":20000,"data":{`+
				`"httpStatus":404,`+
				`"httpStatusText":"Not Found",`+
				`"content":"soft 404 body",`+
				`"warning":"target returned HTTP 404"}}`)
		}))
		defer srv.Close()
		p := jina.New(jina.Config{APIKeys: []string{"jina-key"}, BaseURL: srv.URL, Client: srv.Client()})
		out, err := p.Extract(context.Background(), provider.ExtractQuery{URL: "https://example.com/missing"})
		if err != nil {
			t.Fatalf("Extract() error = %v, want soft target error to succeed", err)
		}
		if out.Content != "soft 404 body" {
			t.Fatalf("Content = %q, want soft 404 body", out.Content)
		}
		if out.URL != "https://example.com/missing" {
			t.Fatalf("URL = %q, want query URL fallback", out.URL)
		}
		if out.Provider != "jina" {
			t.Fatalf("Provider = %q, want jina", out.Provider)
		}
		if len(out.Warnings) != 1 || out.Warnings[0] != "target returned HTTP 404" {
			t.Fatalf("Warnings = %v, want [target returned HTTP 404]", out.Warnings)
		}
	})

	t.Run("target 404 with empty content errors", func(t *testing.T) {
		t.Parallel()
		tests := []struct {
			name    string
			content string
		}{
			{name: "empty content", content: ""},
			{name: "whitespace content", content: "   "},
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					writeJSON(w, `{"code":200,"status":20000,"data":{`+
						`"httpStatus":404,`+
						`"content":"`+tc.content+`",`+
						`"warning":"target returned HTTP 404"}}`)
				}))
				defer srv.Close()
				p := jina.New(jina.Config{APIKeys: []string{"jina-key"}, BaseURL: srv.URL, Client: srv.Client()})
				out, err := p.Extract(context.Background(), provider.ExtractQuery{URL: "https://example.com/missing"})
				if err == nil {
					t.Fatalf("Extract() result = %+v, want empty content error", out)
				}
				assertEmptyContentError(t, err)
			})
		}
	})
}

func TestExtractHTTPErrorHandling(t *testing.T) {
	t.Parallel()

	t.Run("401 rotates to second key and succeeds", func(t *testing.T) {
		t.Parallel()
		var log requestLog
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if log.add(r) == 1 {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = io.WriteString(w, "bad key")
				return
			}
			writeJSON(w, `{"code":200,"status":20000,"data":{"content":"recovered"}}`)
		}))
		defer srv.Close()
		p := jina.New(jina.Config{APIKeys: []string{"first", "second"}, BaseURL: srv.URL, Client: srv.Client()})
		out, err := p.Extract(context.Background(), provider.ExtractQuery{URL: "https://example.com/page"})
		if err != nil {
			t.Fatalf("Extract() error = %v", err)
		}
		if out.Content != "recovered" {
			t.Fatalf("Content = %q, want recovered", out.Content)
		}
		want := []string{"Bearer first", "Bearer second"}
		if got := log.authorizations(); !slices.Equal(got, want) {
			t.Fatalf("Authorization sequence = %v, want %v", got, want)
		}
	})

	t.Run("terminal client errors do not retry or penalize keys", func(t *testing.T) {
		t.Parallel()
		tests := []struct {
			name   string
			status int
		}{
			{name: "403 Forbidden", status: http.StatusForbidden},
			{name: "409 Conflict", status: http.StatusConflict},
			{name: "413 Request Entity Too Large", status: http.StatusRequestEntityTooLarge},
			{name: "422 Unprocessable Entity", status: http.StatusUnprocessableEntity},
			{name: "451 Unavailable For Legal Reasons", status: http.StatusUnavailableForLegalReasons},
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				var log requestLog
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					log.add(r)
					w.WriteHeader(tc.status)
					_, _ = io.WriteString(w, "terminal failure")
				}))
				defer srv.Close()
				pool := keypool.New([]string{"first", "second"})
				p := jina.New(jina.Config{Keys: pool, BaseURL: srv.URL, Client: srv.Client()})
				_, err := p.Extract(context.Background(), provider.ExtractQuery{URL: "https://example.com/page"})
				var httpErr *provider.HTTPError
				if !errors.As(err, &httpErr) {
					t.Fatalf("error = %v, want *provider.HTTPError", err)
				}
				if httpErr.Provider != "jina" || httpErr.Status != tc.status || httpErr.Retryable {
					t.Fatalf("HTTPError = %+v, want non-retryable jina %d", *httpErr, tc.status)
				}
				if got := log.count(); got != 1 {
					t.Fatalf("requests = %d, want 1", got)
				}
				if got := p.AvailableKeys(); got != 2 {
					t.Fatalf("AvailableKeys() = %d, want 2 (no key penalty)", got)
				}
				for i := range 2 {
					if got := pool.Failures(i); got != 0 {
						t.Fatalf("Failures(%d) = %d, want 0 (no key penalty)", i, got)
					}
				}
			})
		}
	})

	t.Run("402 rotates to second key and marks first unavailable", func(t *testing.T) {
		t.Parallel()
		var log requestLog
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if log.add(r) == 1 {
				w.WriteHeader(http.StatusPaymentRequired)
				_, _ = io.WriteString(w, "insufficient credits")
				return
			}
			writeJSON(w, `{"code":200,"status":20000,"data":{"content":"recovered"}}`)
		}))
		defer srv.Close()
		p := jina.New(jina.Config{APIKeys: []string{"first", "second"}, BaseURL: srv.URL, Client: srv.Client()})
		out, err := p.Extract(context.Background(), provider.ExtractQuery{URL: "https://example.com/page"})
		if err != nil {
			t.Fatalf("Extract() error = %v", err)
		}
		if out.Content != "recovered" {
			t.Fatalf("Content = %q, want recovered", out.Content)
		}
		want := []string{"Bearer first", "Bearer second"}
		if got := log.authorizations(); !slices.Equal(got, want) {
			t.Fatalf("Authorization sequence = %v, want %v", got, want)
		}
		if got := p.AvailableKeys(); got != 1 {
			t.Fatalf("AvailableKeys() = %d, want 1 after first key is exhausted", got)
		}
	})

	t.Run("5xx rotates to second key", func(t *testing.T) {
		t.Parallel()
		tests := []struct {
			name   string
			status int
		}{
			{name: "500 Internal Server Error", status: http.StatusInternalServerError},
			{name: "503 Service Unavailable", status: http.StatusServiceUnavailable},
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				var log requestLog
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if log.add(r) == 1 {
						w.WriteHeader(tc.status)
						_, _ = io.WriteString(w, "server down")
						return
					}
					writeJSON(w, `{"code":200,"status":20000,"data":{"content":"recovered"}}`)
				}))
				defer srv.Close()
				p := jina.New(jina.Config{APIKeys: []string{"first", "second"}, BaseURL: srv.URL, Client: srv.Client()})
				out, err := p.Extract(context.Background(), provider.ExtractQuery{URL: "https://example.com/page"})
				if err != nil {
					t.Fatalf("Extract() error = %v", err)
				}
				if out.Content != "recovered" {
					t.Fatalf("Content = %q, want recovered", out.Content)
				}
				want := []string{"Bearer first", "Bearer second"}
				if got := log.authorizations(); !slices.Equal(got, want) {
					t.Fatalf("Authorization sequence = %v, want %v", got, want)
				}
			})
		}
	})

	t.Run("5xx returns retryable when every key fails", func(t *testing.T) {
		t.Parallel()
		tests := []struct {
			name   string
			status int
		}{
			{name: "500 Internal Server Error", status: http.StatusInternalServerError},
			{name: "503 Service Unavailable", status: http.StatusServiceUnavailable},
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				var log requestLog
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					log.add(r)
					w.WriteHeader(tc.status)
					_, _ = io.WriteString(w, "upstream unavailable")
				}))
				defer srv.Close()
				p := jina.New(jina.Config{APIKeys: []string{"first", "second"}, BaseURL: srv.URL, Client: srv.Client()})
				_, err := p.Extract(context.Background(), provider.ExtractQuery{URL: "https://example.com/page"})
				var httpErr *provider.HTTPError
				if !errors.As(err, &httpErr) {
					t.Fatalf("error = %v, want *provider.HTTPError", err)
				}
				if httpErr.Provider != "jina" || httpErr.Status != tc.status || !httpErr.Retryable {
					t.Fatalf("HTTPError = %+v, want retryable jina %d", *httpErr, tc.status)
				}
				if got := log.count(); got != 2 {
					t.Fatalf("requests = %d, want 2", got)
				}
				if got := p.AvailableKeys(); got != 0 {
					t.Fatalf("AvailableKeys() = %d, want 0 after both keys fail", got)
				}
			})
		}
	})

	t.Run("429 with Retry-After returns retryable without budget", func(t *testing.T) {
		t.Parallel()
		var log requestLog
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			log.add(r)
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, "slow down")
		}))
		defer srv.Close()
		p := jina.New(jina.Config{APIKeys: []string{"only"}, BaseURL: srv.URL, Client: srv.Client()})
		_, err := p.Extract(context.Background(), provider.ExtractQuery{URL: "https://example.com/page"})
		var httpErr *provider.HTTPError
		if !errors.As(err, &httpErr) {
			t.Fatalf("error = %v, want *provider.HTTPError", err)
		}
		if httpErr.Provider != "jina" || httpErr.Status != http.StatusTooManyRequests ||
			!httpErr.Retryable || httpErr.RetryAfter != time.Second {
			t.Fatalf("HTTPError = %+v, want retryable jina 429 with RetryAfter 1s", *httpErr)
		}
		if got := log.count(); got != 1 {
			t.Fatalf("requests = %d, want 1", got)
		}
		if got := p.AvailableKeys(); got != 0 {
			t.Fatalf("AvailableKeys() = %d, want 0 during cooldown", got)
		}
	})

	t.Run("429 with Retry-After retries within budget", func(t *testing.T) {
		t.Parallel()
		var log requestLog
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if log.add(r) == 1 {
				w.Header().Set("Retry-After", "1")
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = io.WriteString(w, "slow down")
				return
			}
			writeJSON(w, `{"code":200,"status":20000,"data":{"content":"after wait"}}`)
		}))
		defer srv.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
		defer cancel()
		p := jina.New(jina.Config{APIKeys: []string{"only"}, BaseURL: srv.URL, Client: srv.Client()})
		start := time.Now()
		out, err := p.Extract(ctx, provider.ExtractQuery{URL: "https://example.com/page"})
		elapsed := time.Since(start)
		if err != nil {
			t.Fatalf("Extract() error = %v, want nil after retry", err)
		}
		if out.Content != "after wait" {
			t.Fatalf("Content = %q, want after wait", out.Content)
		}
		if got := log.count(); got != 2 {
			t.Fatalf("requests = %d, want 2", got)
		}
		if elapsed < 800*time.Millisecond {
			t.Fatalf("elapsed = %v, want >= 800ms waiting for Retry-After", elapsed)
		}
		if got := p.AvailableKeys(); got != 1 {
			t.Fatalf("AvailableKeys() = %d, want 1 after successful retry", got)
		}
	})

	t.Run("429 without Retry-After uses 5s default", func(t *testing.T) {
		t.Parallel()
		var log requestLog
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			log.add(r)
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, "slow down")
		}))
		defer srv.Close()
		p := jina.New(jina.Config{APIKeys: []string{"only"}, BaseURL: srv.URL, Client: srv.Client()})
		_, err := p.Extract(context.Background(), provider.ExtractQuery{URL: "https://example.com/page"})
		var httpErr *provider.HTTPError
		if !errors.As(err, &httpErr) {
			t.Fatalf("error = %v, want *provider.HTTPError", err)
		}
		if httpErr.Provider != "jina" || httpErr.Status != http.StatusTooManyRequests ||
			!httpErr.Retryable || httpErr.RetryAfter != 5*time.Second {
			t.Fatalf("HTTPError = %+v, want retryable jina 429 with RetryAfter 5s", *httpErr)
		}
		if got := log.count(); got != 1 {
			t.Fatalf("requests = %d, want 1", got)
		}
		if got := p.AvailableKeys(); got != 0 {
			t.Fatalf("AvailableKeys() = %d, want 0 during cooldown", got)
		}
	})
}

func TestKeylessRateLimitRetryAfter(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name           string
		retryAfter     string
		body           string
		wantRetryAfter time.Duration
	}{
		{
			name:           "Retry-After header seconds",
			retryAfter:     "1",
			body:           "slow down",
			wantRetryAfter: time.Second,
		},
		{
			name:           "Retry-After header wins over body",
			retryAfter:     "1",
			body:           `{"retryAfter":9}`,
			wantRetryAfter: time.Second,
		},
		{
			name:           "JSON body retryAfter",
			body:           `{"retryAfter":1}`,
			wantRetryAfter: time.Second,
		},
		{
			name:           "nested JSON data retryAfter",
			body:           `{"data":{"retryAfter":1}}`,
			wantRetryAfter: time.Second,
		},
		{
			name:           "defaults to 5s without hints",
			body:           "rate limited",
			wantRetryAfter: 5 * time.Second,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var log requestLog
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				log.add(r)
				if tc.retryAfter != "" {
					w.Header().Set("Retry-After", tc.retryAfter)
				}
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer srv.Close()
			p := jina.New(jina.Config{Keyless: true, BaseURL: srv.URL, Client: srv.Client()})
			_, err := p.Extract(context.Background(), provider.ExtractQuery{URL: "https://example.com/page"})
			var httpErr *provider.HTTPError
			if !errors.As(err, &httpErr) {
				t.Fatalf("error = %v, want *provider.HTTPError", err)
			}
			if httpErr.Provider != "jina" || httpErr.Status != http.StatusTooManyRequests ||
				!httpErr.Retryable || httpErr.RetryAfter != tc.wantRetryAfter {
				t.Fatalf("HTTPError = %+v, want retryable jina 429 with RetryAfter %v", *httpErr, tc.wantRetryAfter)
			}
			if got := log.count(); got != 1 {
				t.Fatalf("requests = %d, want 1 (keyless 429 is not retried)", got)
			}
		})
	}
}

func TestKeylessCircuitOpensAfterRepeatedFailures(t *testing.T) {
	t.Parallel()
	var log requestLog
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		log.add(r)
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = io.WriteString(w, "boom")
	}))
	defer srv.Close()
	p := jina.New(jina.Config{Keyless: true, BaseURL: srv.URL, Client: srv.Client()})
	for i := range 5 {
		_, err := p.Extract(context.Background(), provider.ExtractQuery{URL: "https://example.com/page"})
		var httpErr *provider.HTTPError
		if !errors.As(err, &httpErr) || httpErr.Status != http.StatusInternalServerError {
			t.Fatalf("failure %d error = %v, want jina 500 HTTPError", i+1, err)
		}
	}
	if got := p.CircuitState(); got != "open" {
		t.Fatalf("CircuitState() = %q, want open after 5 failures", got)
	}
	requestsBefore := log.count()
	_, err := p.Extract(context.Background(), provider.ExtractQuery{URL: "https://example.com/page"})
	var httpErr *provider.HTTPError
	if !errors.As(err, &httpErr) || httpErr.Provider != "jina" ||
		httpErr.Status != http.StatusServiceUnavailable || !httpErr.Retryable || httpErr.RetryAfter <= 0 {
		t.Fatalf("open-circuit error = %v, want retryable jina 503 with RetryAfter", err)
	}
	if got := log.count(); got != requestsBefore {
		t.Fatalf("requests after open circuit = %d, want %d", got, requestsBefore)
	}
}

package nimble_test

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

	"github.com/jveko/trellis/internal/keypool"
	"github.com/jveko/trellis/internal/provider"
	"github.com/jveko/trellis/internal/provider/nimble"
)

type extractRequestBody struct {
	URL             string   `json:"url"`
	Formats         []string `json:"formats"`
	Render          bool     `json:"render"`
	RequestTimeout  int      `json:"request_timeout"`
	MarkdownBackend string   `json:"markdown_backend"`
}

func decodeRequest[T any](t *testing.T, r *http.Request, out *T) {
	t.Helper()
	data, err := io.ReadAll(r.Body)
	if err != nil {
		t.Errorf("read body: %v", err)
		return
	}
	if err := json.Unmarshal(data, out); err != nil {
		t.Errorf("decode body: %v", err)
	}
}

func TestStatusAndCapabilities(t *testing.T) {
	t.Parallel()
	p := nimble.New(nimble.Config{APIKeys: []string{"k1", "k2"}})
	if p.Name() != "nimble" {
		t.Fatalf("Name() = %q, want nimble", p.Name())
	}
	caps := p.Capabilities()
	if !caps.Has(provider.CapExtract) {
		t.Fatalf("Capabilities() missing %q: %v", provider.CapExtract, caps)
	}
	for _, unwanted := range []provider.Capability{provider.CapSearch, provider.CapAnswer, provider.CapNewsTopic, provider.CapSocial} {
		if caps.Has(unwanted) {
			t.Fatalf("Capabilities() = %v, want only extract", caps)
		}
	}
	if got := p.AvailableKeys(); got != 2 {
		t.Fatalf("AvailableKeys() = %d, want 2", got)
	}
	if got := p.CircuitState(); got != "closed" {
		t.Fatalf("CircuitState() = %q, want closed", got)
	}
}

func TestExtractRequestAndMapping(t *testing.T) {
	t.Parallel()
	const targetURL = "https://example.com/page"

	t.Run("default request and response mapping", func(t *testing.T) {
		t.Parallel()
		var (
			gotBody extractRequestBody
			gotAuth string
			gotCT   string
			gotAcc  string
			gotMeth string
			gotPath string
			done    = make(chan struct{})
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			defer close(done)
			gotMeth = r.Method
			gotPath = r.URL.Path
			gotAuth = r.Header.Get("Authorization")
			gotCT = r.Header.Get("Content-Type")
			gotAcc = r.Header.Get("Accept")
			decodeRequest(t, r, &gotBody)
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"task_id":"t1","url":"https://redirect.test/page","status":"success",`+
				`"status_code":200,"warnings":["slow render","partial"],`+
				`"data":{"markdown":"# Title\ncontent","html":"<h1>Title</h1>"}}`)
		}))
		defer srv.Close()

		p := nimble.New(nimble.Config{
			APIKeys: []string{"nimble-key"},
			BaseURL: srv.URL,
			Client:  srv.Client(),
		})
		res, err := p.Extract(context.Background(), provider.ExtractQuery{
			URL:             targetURL,
			OnlyMainContent: true,
		})
		if err != nil {
			t.Fatalf("Extract() error = %v", err)
		}
		<-done
		if gotMeth != http.MethodPost || gotPath != "/v2/extract" {
			t.Fatalf("request = %s %s, want POST /v2/extract", gotMeth, gotPath)
		}
		if gotAuth != "Bearer nimble-key" || gotCT != "application/json" || gotAcc != "application/json" {
			t.Fatalf("headers Authorization=%q Content-Type=%q Accept=%q", gotAuth, gotCT, gotAcc)
		}
		wantBody := extractRequestBody{
			URL:             targetURL,
			Formats:         []string{"markdown"},
			Render:          true,
			RequestTimeout:  60000,
			MarkdownBackend: "main_content",
		}
		if !reflect.DeepEqual(gotBody, wantBody) {
			t.Fatalf("request body = %+v, want %+v", gotBody, wantBody)
		}
		want := provider.ExtractResult{
			URL:      targetURL,
			Content:  "# Title\ncontent",
			Provider: "nimble",
			Warnings: []string{"slow render", "partial"},
		}
		if !reflect.DeepEqual(res, want) {
			t.Fatalf("Extract() = %+v, want %+v", res, want)
		}
	})

	t.Run("custom formats and full page backend", func(t *testing.T) {
		t.Parallel()
		var (
			gotBody extractRequestBody
			done    = make(chan struct{})
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			defer close(done)
			decodeRequest(t, r, &gotBody)
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"status":"success","data":{"markdown":"abc"}}`)
		}))
		defer srv.Close()

		p := nimble.New(nimble.Config{
			APIKeys: []string{"nimble-key"},
			BaseURL: srv.URL,
			Client:  srv.Client(),
		})
		if _, err := p.Extract(context.Background(), provider.ExtractQuery{
			URL:             targetURL,
			Formats:         []string{"html", "text", "markdown", "HTML"},
			OnlyMainContent: false,
		}); err != nil {
			t.Fatalf("Extract() error = %v", err)
		}
		<-done
		want := extractRequestBody{
			URL:             targetURL,
			Formats:         []string{"html", "markdown"},
			Render:          true,
			RequestTimeout:  60000,
			MarkdownBackend: "full_page",
		}
		if !reflect.DeepEqual(gotBody, want) {
			t.Fatalf("request body = %+v, want %+v", gotBody, want)
		}
	})
}

func TestExtractFormatNormalization(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		formats []string
		want    []string
	}{
		{name: "nil defaults to markdown", formats: nil, want: []string{"markdown"}},
		{name: "empty defaults to markdown", formats: []string{}, want: []string{"markdown"}},
		{name: "markdown kept", formats: []string{"markdown"}, want: []string{"markdown"}},
		{name: "text maps to markdown", formats: []string{"text"}, want: []string{"markdown"}},
		{name: "md alias maps to markdown", formats: []string{" MD "}, want: []string{"markdown"}},
		{name: "unknown maps to markdown", formats: []string{"json"}, want: []string{"markdown"}},
		{name: "html requested", formats: []string{" HTML "}, want: []string{"html"}},
		{name: "html and markdown deduped", formats: []string{"html", "md", "text", "HTML", "markdown"}, want: []string{"html", "markdown"}},
		{name: "markdown then html preserves order", formats: []string{"markdown", "html"}, want: []string{"markdown", "html"}},
		{name: "blank entries ignored", formats: []string{"", "  ", "text"}, want: []string{"markdown"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var (
				gotBody extractRequestBody
				done    = make(chan struct{})
			)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				defer close(done)
				decodeRequest(t, r, &gotBody)
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"status":"success","data":{"markdown":"ok"}}`)
			}))
			defer srv.Close()

			p := nimble.New(nimble.Config{
				APIKeys: []string{"nimble-key"},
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
			if !reflect.DeepEqual(gotBody.Formats, tc.want) {
				t.Fatalf("formats = %v, want %v", gotBody.Formats, tc.want)
			}
		})
	}
}

func TestExtractContentSelectionAndTruncation(t *testing.T) {
	t.Parallel()
	const targetURL = "https://example.com/page"

	t.Run("markdown preferred then html fallback", func(t *testing.T) {
		t.Parallel()
		tests := []struct {
			name     string
			response string
			want     string
		}{
			{
				name:     "markdown preferred",
				response: `{"status":"success","data":{"markdown":"md","html":"<p>html</p>"}}`,
				want:     "md",
			},
			{
				name:     "html fallback when markdown empty",
				response: `{"status":"success","data":{"markdown":"","html":"<p>html</p>"}}`,
				want:     "<p>html</p>",
			},
			{
				name:     "html fallback when markdown whitespace",
				response: `{"status":"success","data":{"markdown":" \n\t ","html":"<p>html</p>"}}`,
				want:     "<p>html</p>",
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
				p := nimble.New(nimble.Config{APIKeys: []string{"k"}, BaseURL: srv.URL, Client: srv.Client()})
				res, err := p.Extract(context.Background(), provider.ExtractQuery{URL: targetURL})
				if err != nil {
					t.Fatalf("Extract() error = %v", err)
				}
				if res.Content != tc.want {
					t.Fatalf("Content = %q, want %q", res.Content, tc.want)
				}
			})
		}
	})

	t.Run("truncation and default limit", func(t *testing.T) {
		t.Parallel()
		tests := []struct {
			name          string
			maxChars      int
			content       string
			wantContent   string
			wantTruncated bool
		}{
			{name: "explicit limit exact boundary", maxChars: 6, content: "abcdef", wantContent: "abcdef", wantTruncated: false},
			{name: "explicit limit truncates", maxChars: 5, content: "abcdef", wantContent: "abcde", wantTruncated: true},
			{
				name:          "default limit truncates to 8000",
				maxChars:      0,
				content:       strings.Repeat("x", 8005),
				wantContent:   strings.Repeat("x", 8000),
				wantTruncated: true,
			},
			{
				name:          "default limit keeps 8000",
				maxChars:      0,
				content:       strings.Repeat("y", 8000),
				wantContent:   strings.Repeat("y", 8000),
				wantTruncated: false,
			},
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				response := `{"status":"success","data":{"markdown":"` + tc.content + `"}}`
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, response)
				}))
				defer srv.Close()
				p := nimble.New(nimble.Config{APIKeys: []string{"k"}, BaseURL: srv.URL, Client: srv.Client()})
				res, err := p.Extract(context.Background(), provider.ExtractQuery{URL: targetURL, MaxChars: tc.maxChars})
				if err != nil {
					t.Fatalf("Extract() error = %v", err)
				}
				if res.Content != tc.wantContent || res.Truncated != tc.wantTruncated {
					t.Fatalf("Content len=%d Truncated=%v, want len=%d %v", len(res.Content), res.Truncated, len(tc.wantContent), tc.wantTruncated)
				}
			})
		}
	})
}

func TestExtractNonSuccessStatusAndEmptyContent(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		response string
		wantBody string
	}{
		{name: "skipped", response: `{"status":"skipped"}`, wantBody: "skipped"},
		{name: "fatal", response: `{"status":"fatal","msg":"unreachable"}`, wantBody: "fatal: unreachable"},
		{name: "error", response: `{"status":"error","msg":"upstream failed"}`, wantBody: "error: upstream failed"},
		{name: "postponed", response: `{"status":"postponed"}`, wantBody: "postponed"},
		{name: "ignored", response: `{"status":"ignored"}`, wantBody: "ignored"},
		{name: "rejected", response: `{"status":"rejected","msg":"robots"}`, wantBody: "rejected: robots"},
		{name: "blocked", response: `{"status":"blocked"}`, wantBody: "blocked"},
		{name: "missing status", response: `{"msg":"no status"}`, wantBody: "request failed: no status"},
		{name: "success empty data", response: `{"status":"success","data":{}}`, wantBody: "empty content"},
		{name: "success whitespace markdown", response: `{"status":"success","data":{"markdown":"  \n\t "}}`, wantBody: "empty content"},
		{name: "success whitespace html", response: `{"status":"success","data":{"html":"   "}}`, wantBody: "empty content"},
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
				mu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, tc.response)
			}))
			defer srv.Close()

			p := nimble.New(nimble.Config{
				APIKeys: []string{"nimble-first", "nimble-second"},
				BaseURL: srv.URL,
				Client:  srv.Client(),
			})
			res, err := p.Extract(context.Background(), provider.ExtractQuery{URL: "https://example.com/page"})
			var httpErr *provider.HTTPError
			if !errors.As(err, &httpErr) {
				t.Fatalf("error = %v, want *provider.HTTPError", err)
			}
			if httpErr.Provider != "nimble" || httpErr.Status != 0 || httpErr.Retryable || httpErr.Body != tc.wantBody {
				t.Fatalf("HTTPError = %+v, want nimble status 0 body %q", *httpErr, tc.wantBody)
			}
			if res.Content != "" {
				t.Fatalf("Content = %q on failure, want empty", res.Content)
			}
			mu.Lock()
			gotAuths := append([]string(nil), auths...)
			mu.Unlock()
			if !reflect.DeepEqual(gotAuths, []string{"Bearer nimble-first"}) {
				t.Fatalf("Authorization sequence = %v, want only first key", gotAuths)
			}
			if got := p.AvailableKeys(); got != 2 {
				t.Fatalf("AvailableKeys() = %d, want 2 (200 failure must not penalize key)", got)
			}
		})
	}
}

func TestExtractKeyFailoverOn401And429(t *testing.T) {
	t.Parallel()

	t.Run("401 rotates to next key", func(t *testing.T) {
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
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = io.WriteString(w, `{"status":"failed","msg":"bad key"}`)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"status":"success","data":{"markdown":"ok"}}`)
		}))
		defer srv.Close()

		p := nimble.New(nimble.Config{
			APIKeys: []string{"nimble-first", "nimble-second"},
			BaseURL: srv.URL,
			Client:  srv.Client(),
		})
		res, err := p.Extract(context.Background(), provider.ExtractQuery{URL: "https://example.com/page"})
		if err != nil {
			t.Fatalf("Extract() error = %v", err)
		}
		if res.Content != "ok" {
			t.Fatalf("Content = %q, want ok", res.Content)
		}
		mu.Lock()
		gotAuths := append([]string(nil), auths...)
		mu.Unlock()
		want := []string{"Bearer nimble-first", "Bearer nimble-second"}
		if !reflect.DeepEqual(gotAuths, want) {
			t.Fatalf("Authorization sequence = %v, want %v", gotAuths, want)
		}
	})

	t.Run("429 rotates to next key without waiting", func(t *testing.T) {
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
				w.Header().Set("Retry-After", "60")
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = io.WriteString(w, `{"status":"failed","msg":"rate limited"}`)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"status":"success","data":{"markdown":"ok"}}`)
		}))
		defer srv.Close()

		p := nimble.New(nimble.Config{
			APIKeys: []string{"nimble-first", "nimble-second"},
			BaseURL: srv.URL,
			Client:  srv.Client(),
		})
		start := time.Now()
		res, err := p.Extract(context.Background(), provider.ExtractQuery{URL: "https://example.com/page"})
		if err != nil {
			t.Fatalf("Extract() error = %v", err)
		}
		if time.Since(start) > 2*time.Second {
			t.Fatalf("Extract() waited for rate limit despite healthy second key")
		}
		if res.Content != "ok" {
			t.Fatalf("Content = %q, want ok", res.Content)
		}
		mu.Lock()
		gotAuths := append([]string(nil), auths...)
		mu.Unlock()
		want := []string{"Bearer nimble-first", "Bearer nimble-second"}
		if !reflect.DeepEqual(gotAuths, want) {
			t.Fatalf("Authorization sequence = %v, want %v", gotAuths, want)
		}
		if got := p.AvailableKeys(); got != 1 {
			t.Fatalf("AvailableKeys() = %d, want 1 after 429 cooldown", got)
		}
	})

	t.Run("429 Retry-After retries within budget with single key", func(t *testing.T) {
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
				w.Header().Set("Retry-After", "1")
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = io.WriteString(w, `{"status":"failed","msg":"rate limited"}`)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"status":"success","data":{"markdown":"ok"}}`)
		}))
		defer srv.Close()

		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		p := nimble.New(nimble.Config{
			APIKeys: []string{"nimble-key"},
			BaseURL: srv.URL,
			Client:  srv.Client(),
		})
		start := time.Now()
		res, err := p.Extract(ctx, provider.ExtractQuery{URL: "https://example.com/page"})
		elapsed := time.Since(start)
		if err != nil {
			t.Fatalf("Extract() error = %v, want nil", err)
		}
		if res.Content != "ok" {
			t.Fatalf("Content = %q, want ok", res.Content)
		}
		mu.Lock()
		gotRequests := requests
		mu.Unlock()
		if gotRequests != 2 {
			t.Fatalf("requests = %d, want 2", gotRequests)
		}
		if elapsed < 800*time.Millisecond {
			t.Fatalf("elapsed = %v, want >= 800ms waiting for Retry-After", elapsed)
		}
	})
}

func TestExtract402ExhaustedFailover(t *testing.T) {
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
			_, _ = io.WriteString(w, `{"status":"failed","msg":"free allowance exhausted"}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"status":"success","data":{"markdown":"ok"}}`)
	}))
	defer srv.Close()

	p := nimble.New(nimble.Config{
		APIKeys: []string{"nimble-first", "nimble-second"},
		BaseURL: srv.URL,
		Client:  srv.Client(),
	})
	res, err := p.Extract(context.Background(), provider.ExtractQuery{URL: "https://example.com/page"})
	if err != nil {
		t.Fatalf("Extract() error = %v", err)
	}
	if res.Content != "ok" {
		t.Fatalf("Content = %q, want ok", res.Content)
	}
	mu.Lock()
	gotAuths := append([]string(nil), auths...)
	mu.Unlock()
	want := []string{"Bearer nimble-first", "Bearer nimble-second"}
	if !reflect.DeepEqual(gotAuths, want) {
		t.Fatalf("Authorization sequence = %v, want %v", gotAuths, want)
	}
	if got := p.AvailableKeys(); got != 1 {
		t.Fatalf("AvailableKeys() = %d, want 1 after 402 exhaustion", got)
	}
}

func TestExtract403TerminalNoKeyRotation(t *testing.T) {
	t.Parallel()
	var (
		mu    sync.Mutex
		auths []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		auths = append(auths, r.Header.Get("Authorization"))
		mu.Unlock()
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, `{"status":"failed","msg":"permission denied"}`)
	}))
	defer srv.Close()

	pool := keypool.New([]string{"nimble-first", "nimble-second"})
	p := nimble.New(nimble.Config{
		Keys:    pool,
		BaseURL: srv.URL,
		Client:  srv.Client(),
	})
	_, err := p.Extract(context.Background(), provider.ExtractQuery{URL: "https://example.com/page"})
	var httpErr *provider.HTTPError
	if !errors.As(err, &httpErr) {
		t.Fatalf("error = %v, want *provider.HTTPError", err)
	}
	if httpErr.Provider != "nimble" || httpErr.Status != http.StatusForbidden || httpErr.Retryable {
		t.Fatalf("HTTPError = %+v, want non-retryable nimble 403", *httpErr)
	}
	mu.Lock()
	gotAuths := append([]string(nil), auths...)
	mu.Unlock()
	if !reflect.DeepEqual(gotAuths, []string{"Bearer nimble-first"}) {
		t.Fatalf("Authorization sequence = %v, want only first key", gotAuths)
	}
	for i := range 2 {
		if got := pool.Failures(i); got != 0 {
			t.Fatalf("Failures(%d) = %d, want 0 for terminal 403", i, got)
		}
	}
	if got := p.AvailableKeys(); got != 2 {
		t.Fatalf("AvailableKeys() = %d, want 2 for terminal 403", got)
	}
}

func TestExtractValidationStatusesTerminal(t *testing.T) {
	t.Parallel()
	for _, status := range []int{http.StatusBadRequest, http.StatusUnprocessableEntity} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			t.Parallel()
			var (
				mu    sync.Mutex
				auths []string
			)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				auths = append(auths, r.Header.Get("Authorization"))
				mu.Unlock()
				w.WriteHeader(status)
				_, _ = io.WriteString(w, `{"status":"failed","msg":"invalid url"}`)
			}))
			defer srv.Close()

			p := nimble.New(nimble.Config{
				APIKeys: []string{"nimble-first", "nimble-second"},
				BaseURL: srv.URL,
				Client:  srv.Client(),
			})
			_, err := p.Extract(context.Background(), provider.ExtractQuery{URL: "https://example.com/page"})
			var httpErr *provider.HTTPError
			if !errors.As(err, &httpErr) {
				t.Fatalf("error = %v, want *provider.HTTPError", err)
			}
			if httpErr.Provider != "nimble" || httpErr.Status != status || httpErr.Retryable {
				t.Fatalf("HTTPError = %+v, want non-retryable nimble %d", *httpErr, status)
			}
			mu.Lock()
			gotAuths := append([]string(nil), auths...)
			mu.Unlock()
			if !reflect.DeepEqual(gotAuths, []string{"Bearer nimble-first"}) {
				t.Fatalf("Authorization sequence = %v, want only first key", gotAuths)
			}
			if got := p.AvailableKeys(); got != 2 {
				t.Fatalf("AvailableKeys() = %d, want 2 for terminal validation error", got)
			}
		})
	}
}

func TestExtractRetryableServerErrors(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		status int
	}{
		{name: "500", status: http.StatusInternalServerError},
		{name: "501", status: http.StatusNotImplemented},
		{name: "555", status: 555},
	}
	for _, tc := range tests {
		status := tc.status
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var (
				mu    sync.Mutex
				auths []string
			)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				auths = append(auths, r.Header.Get("Authorization"))
				mu.Unlock()
				w.WriteHeader(status)
				_, _ = io.WriteString(w, `{"status":"failed","msg":"upstream failed"}`)
			}))
			defer srv.Close()

			p := nimble.New(nimble.Config{
				APIKeys: []string{"nimble-first", "nimble-second"},
				BaseURL: srv.URL,
				Client:  srv.Client(),
			})
			_, err := p.Extract(context.Background(), provider.ExtractQuery{URL: "https://example.com/page"})
			var httpErr *provider.HTTPError
			if !errors.As(err, &httpErr) {
				t.Fatalf("error = %v, want *provider.HTTPError", err)
			}
			if httpErr.Provider != "nimble" || httpErr.Status != status || !httpErr.Retryable {
				t.Fatalf("HTTPError = %+v, want retryable nimble %d", *httpErr, status)
			}
			mu.Lock()
			gotAuths := append([]string(nil), auths...)
			mu.Unlock()
			want := []string{"Bearer nimble-first", "Bearer nimble-second"}
			if !reflect.DeepEqual(gotAuths, want) {
				t.Fatalf("Authorization sequence = %v, want %v", gotAuths, want)
			}
		})
	}
}

package newapi_test

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jveko/trellis/internal/provider"
	"github.com/jveko/trellis/internal/provider/newapi"
)

type chatCompletionsBody struct {
	Model    string `json:"model"`
	Messages []struct {
		Role    string `json:"role"`
		Content string `json:"content"`
	} `json:"messages"`
	Temperature float64 `json:"temperature"`
	MaxTokens   int     `json:"max_tokens"`
	Stream      bool    `json:"stream"`
}

func TestDefaultsAndStatus(t *testing.T) {
	t.Parallel()
	if newapi.DefaultBaseURL != "https://ai.porsed.com/v1" {
		t.Fatalf("DefaultBaseURL = %q, want https://ai.porsed.com/v1", newapi.DefaultBaseURL)
	}
	if newapi.DefaultModel != "gpt-6.1-sol" {
		t.Fatalf("DefaultModel = %q, want gpt-6.1-sol", newapi.DefaultModel)
	}
	p := newapi.New(newapi.Config{APIKeys: []string{"k1", "k2"}})
	if p.Name() != "newapi" {
		t.Fatalf("Name() = %q, want newapi", p.Name())
	}
	if caps := p.Capabilities(); len(caps) != 0 {
		t.Fatalf("Capabilities() = %v, want empty", caps)
	}
	if got := p.AvailableKeys(); got != 2 {
		t.Fatalf("AvailableKeys() = %d, want 2", got)
	}
	if got := p.CircuitState(); got != "closed" {
		t.Fatalf("CircuitState() = %q, want closed", got)
	}
}

func TestSynthesizeRequestAndPrompt(t *testing.T) {
	t.Parallel()
	var (
		gotBody chatCompletionsBody
		rawBody []byte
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
		data, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read body: %v", err)
		}
		rawBody = data
		if err := json.Unmarshal(data, &gotBody); err != nil {
			t.Errorf("decode body: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"total_tokens":10}}`)
	}))
	defer srv.Close()

	longContent := strings.Repeat("z", 1300)
	citations := []provider.Citation{
		{Title: "First Source", URL: "https://a.test/1", Content: "content one"},
		{Title: "Second Source", URL: "https://b.test/2", Snippet: "snippet two"},
		{Title: "Long Source", URL: "https://c.test/3", Content: longContent},
		{Title: "Both Fields", URL: "https://d.test/4", Content: "content wins", Snippet: "snippet loses"},
	}
	p := newapi.New(newapi.Config{
		APIKeys: []string{"newapi-key"},
		BaseURL: srv.URL + "/v1/",
		Client:  srv.Client(),
		Model:   "custom-model",
	})
	answer, err := p.Synthesize(context.Background(), "  what happened?  ", citations)
	if err != nil {
		t.Fatalf("Synthesize() error = %v", err)
	}
	<-done
	if answer != "ok" {
		t.Fatalf("Synthesize() answer = %q, want ok", answer)
	}
	if gotMeth != http.MethodPost || gotPath != "/v1/chat/completions" {
		t.Fatalf("request = %s %s, want POST /v1/chat/completions", gotMeth, gotPath)
	}
	if gotAuth != "Bearer newapi-key" || gotCT != "application/json" || gotAcc != "application/json" {
		t.Fatalf("headers Authorization=%q Content-Type=%q Accept=%q", gotAuth, gotCT, gotAcc)
	}
	if gotBody.Model != "custom-model" {
		t.Fatalf("model = %q, want custom-model", gotBody.Model)
	}
	if gotBody.Temperature != 0 || gotBody.MaxTokens != 4096 || gotBody.Stream {
		t.Fatalf("temperature=%v max_tokens=%d stream=%v, want 0/4096/false", gotBody.Temperature, gotBody.MaxTokens, gotBody.Stream)
	}
	for _, want := range []string{`"temperature":0`, `"max_tokens":4096`, `"stream":false`} {
		if !strings.Contains(string(rawBody), want) {
			t.Fatalf("raw body = %s, want %s", rawBody, want)
		}
	}
	if len(gotBody.Messages) != 1 || gotBody.Messages[0].Role != "user" {
		t.Fatalf("messages = %+v, want single user message", gotBody.Messages)
	}
	prompt := gotBody.Messages[0].Content
	for _, want := range []string{
		"Question: what happened?",
		"[1] First Source — https://a.test/1",
		"content one",
		"[2] Second Source — https://b.test/2",
		"snippet two",
		"[3] Long Source — https://c.test/3",
		"[4] Both Fields — https://d.test/4",
		"content wins",
		"using ONLY these sources",
		"Cite every claim with [i]",
		strings.Repeat("z", 1200),
	} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("prompt missing %q:\n%s", want, prompt)
		}
	}
	if strings.Contains(prompt, "snippet loses") {
		t.Fatalf("prompt used snippet instead of content:\n%s", prompt)
	}
	if strings.Contains(prompt, strings.Repeat("z", 1201)) {
		t.Fatal("prompt did not truncate long source content to 1200 runes")
	}
}

func TestSynthesizeDefaultModel(t *testing.T) {
	t.Parallel()
	var gotModel string
	done := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(done)
		data, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read body: %v", err)
		}
		var body chatCompletionsBody
		if err := json.Unmarshal(data, &body); err != nil {
			t.Errorf("decode body: %v", err)
		}
		gotModel = body.Model
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"ok"},"finish_reason":"stop"}]}`)
	}))
	defer srv.Close()

	p := newapi.New(newapi.Config{
		APIKeys: []string{"k"},
		BaseURL: srv.URL + "/v1",
		Client:  srv.Client(),
	})
	if _, err := p.Synthesize(context.Background(), "q", []provider.Citation{{Title: "T", URL: "https://a.test"}}); err != nil {
		t.Fatalf("Synthesize() error = %v", err)
	}
	<-done
	if gotModel != newapi.DefaultModel {
		t.Fatalf("model = %q, want %q", gotModel, newapi.DefaultModel)
	}
}

func TestSynthesizeResponseForms(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		response string
		want     string
		wantErr  string
	}{
		{
			name:     "content trimmed",
			response: `{"choices":[{"message":{"role":"assistant","content":"  Answer [1].  "},"finish_reason":"stop"}],"usage":{"total_tokens":12}}`,
			want:     "Answer [1].",
		},
		{
			name:     "citation markers pass through unchanged",
			response: `{"choices":[{"message":{"role":"assistant","content":"Facts [1] and [2]."},"finish_reason":"stop"}]}`,
			want:     "Facts [1] and [2].",
		},
		{
			name:     "empty response",
			response: `{}`,
			wantErr:  "newapi: empty synthesis",
		},
		{
			name:     "empty choices",
			response: `{"choices":[]}`,
			wantErr:  "newapi: empty synthesis",
		},
		{
			name:     "whitespace content",
			response: `{"choices":[{"message":{"content":"   \n  "},"finish_reason":"stop"}]}`,
			wantErr:  "newapi: empty synthesis",
		},
		{
			name:     "truncated response",
			response: `{"choices":[{"message":{"content":"partial answer"},"finish_reason":"length"}]}`,
			wantErr:  "newapi: synthesis truncated (finish_reason=length)",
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
			p := newapi.New(newapi.Config{
				APIKeys: []string{"k"},
				BaseURL: srv.URL,
				Client:  srv.Client(),
			})
			answer, err := p.Synthesize(context.Background(), "q", []provider.Citation{
				{Title: "T", URL: "https://a.test"},
			})
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("Synthesize() error = %v, want %q", err, tc.wantErr)
				}
				if answer != "" {
					t.Fatalf("Synthesize() answer = %q on error, want empty", answer)
				}
				return
			}
			if err != nil {
				t.Fatalf("Synthesize() error = %v", err)
			}
			if answer != tc.want {
				t.Fatalf("Synthesize() answer = %q, want %q", answer, tc.want)
			}
		})
	}
}

func TestSynthesizeCapsSourcesAt20(t *testing.T) {
	t.Parallel()
	var prompt string
	done := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(done)
		data, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read body: %v", err)
		}
		var body chatCompletionsBody
		if err := json.Unmarshal(data, &body); err != nil {
			t.Errorf("decode body: %v", err)
		}
		if len(body.Messages) == 1 {
			prompt = body.Messages[0].Content
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"ok"},"finish_reason":"stop"}]}`)
	}))
	defer srv.Close()

	citations := make([]provider.Citation, 21)
	for i := range citations {
		citations[i] = provider.Citation{
			Title: fmt.Sprintf("Source%d", i+1),
			URL:   fmt.Sprintf("https://s%d.test", i+1),
		}
	}
	p := newapi.New(newapi.Config{
		APIKeys: []string{"k"},
		BaseURL: srv.URL,
		Client:  srv.Client(),
	})
	if _, err := p.Synthesize(context.Background(), "q", citations); err != nil {
		t.Fatalf("Synthesize() error = %v", err)
	}
	<-done
	if !strings.Contains(prompt, "[20] Source20 — https://s20.test") {
		t.Fatalf("prompt missing 20th source:\n%s", prompt)
	}
	if strings.Contains(prompt, "Source21") || strings.Contains(prompt, "[21]") {
		t.Fatalf("prompt included source beyond cap:\n%s", prompt)
	}
}

func TestSynthesize401Failover(t *testing.T) {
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
			_, _ = io.WriteString(w, `{"error":{"message":"invalid api key"}}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"ok"},"finish_reason":"stop"}]}`)
	}))
	defer srv.Close()

	p := newapi.New(newapi.Config{
		APIKeys: []string{"key-first", "key-second"},
		BaseURL: srv.URL,
		Client:  srv.Client(),
	})
	answer, err := p.Synthesize(context.Background(), "q", []provider.Citation{{Title: "T", URL: "https://a.test"}})
	if err != nil {
		t.Fatalf("Synthesize() error = %v", err)
	}
	if answer != "ok" {
		t.Fatalf("Synthesize() answer = %q, want ok", answer)
	}
	mu.Lock()
	gotAuths := append([]string(nil), auths...)
	mu.Unlock()
	want := []string{"Bearer key-first", "Bearer key-second"}
	if !reflect.DeepEqual(gotAuths, want) {
		t.Fatalf("Authorization sequence = %v, want %v", gotAuths, want)
	}
}

func TestSynthesize429AndRetryAfter(t *testing.T) {
	t.Parallel()

	t.Run("single key default cooldown", func(t *testing.T) {
		t.Parallel()
		var requests int
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requests++
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, "rate limited")
		}))
		defer srv.Close()

		p := newapi.New(newapi.Config{
			APIKeys: []string{"key-first"},
			BaseURL: srv.URL,
			Client:  srv.Client(),
		})
		_, err := p.Synthesize(context.Background(), "q", []provider.Citation{{Title: "T", URL: "https://a.test"}})
		var httpErr *provider.HTTPError
		if !errors.As(err, &httpErr) {
			t.Fatalf("error = %v, want *provider.HTTPError", err)
		}
		if httpErr.Status != http.StatusTooManyRequests || !httpErr.Retryable || httpErr.RetryAfter != time.Second {
			t.Fatalf("HTTPError = %+v, want retryable 429 with 1s default cooldown", *httpErr)
		}
		if requests != 1 {
			t.Fatalf("requests = %d, want 1", requests)
		}
		if got := p.AvailableKeys(); got != 0 {
			t.Fatalf("AvailableKeys() = %d, want 0 after cooling", got)
		}
	})

	t.Run("retry-after header sets cooldown", func(t *testing.T) {
		t.Parallel()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Retry-After", "7")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, "rate limited")
		}))
		defer srv.Close()

		p := newapi.New(newapi.Config{
			APIKeys: []string{"key-first"},
			BaseURL: srv.URL,
			Client:  srv.Client(),
		})
		_, err := p.Synthesize(context.Background(), "q", []provider.Citation{{Title: "T", URL: "https://a.test"}})
		var httpErr *provider.HTTPError
		if !errors.As(err, &httpErr) {
			t.Fatalf("error = %v, want *provider.HTTPError", err)
		}
		if httpErr.Status != http.StatusTooManyRequests || !httpErr.Retryable || httpErr.RetryAfter.Seconds() != 7 {
			t.Fatalf("HTTPError = %+v, want retryable 429 with 7s RetryAfter", *httpErr)
		}
	})

	t.Run("429 fails over to second key immediately", func(t *testing.T) {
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
				_, _ = io.WriteString(w, "rate limited")
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"ok"},"finish_reason":"stop"}]}`)
		}))
		defer srv.Close()

		p := newapi.New(newapi.Config{
			APIKeys: []string{"key-first", "key-second"},
			BaseURL: srv.URL,
			Client:  srv.Client(),
		})
		answer, err := p.Synthesize(context.Background(), "q", []provider.Citation{{Title: "T", URL: "https://a.test"}})
		if err != nil {
			t.Fatalf("Synthesize() error = %v", err)
		}
		if answer != "ok" {
			t.Fatalf("Synthesize() answer = %q, want ok", answer)
		}
		mu.Lock()
		gotAuths := append([]string(nil), auths...)
		mu.Unlock()
		want := []string{"Bearer key-first", "Bearer key-second"}
		if !reflect.DeepEqual(gotAuths, want) {
			t.Fatalf("Authorization sequence = %v, want %v", gotAuths, want)
		}
		if got := p.AvailableKeys(); got != 1 {
			t.Fatalf("AvailableKeys() = %d, want 1 after 429 cooling", got)
		}
	})
}

func TestSynthesize403TerminalNoKeyRotation(t *testing.T) {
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
		_, _ = io.WriteString(w, `{"error":{"message":"insufficient_user_quota"}}`)
	}))
	defer srv.Close()

	p := newapi.New(newapi.Config{
		APIKeys: []string{"key-first", "key-second"},
		BaseURL: srv.URL,
		Client:  srv.Client(),
	})
	_, err := p.Synthesize(context.Background(), "q", []provider.Citation{{Title: "T", URL: "https://a.test"}})
	var httpErr *provider.HTTPError
	if !errors.As(err, &httpErr) {
		t.Fatalf("error = %v, want *provider.HTTPError", err)
	}
	if httpErr.Provider != "newapi" || httpErr.Status != http.StatusForbidden || httpErr.Retryable {
		t.Fatalf("HTTPError = %+v, want non-retryable newapi 403", *httpErr)
	}
	if !strings.Contains(httpErr.Body, "insufficient_user_quota") {
		t.Fatalf("HTTPError body = %q, want upstream error message", httpErr.Body)
	}
	mu.Lock()
	gotAuths := append([]string(nil), auths...)
	gotRequests := requests
	mu.Unlock()
	if gotRequests != 1 || !reflect.DeepEqual(gotAuths, []string{"Bearer key-first"}) {
		t.Fatalf("requests = %d auths = %v, want single request with first key", gotRequests, gotAuths)
	}
	if got := p.AvailableKeys(); got != 2 {
		t.Fatalf("AvailableKeys() = %d, want 2 (403 must not penalize keys)", got)
	}
}

func TestSynthesize5xxRetriesNextKey(t *testing.T) {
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
		if n <= 2 {
			w.WriteHeader(http.StatusBadGateway)
			_, _ = io.WriteString(w, "upstream error")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"ok"},"finish_reason":"stop"}]}`)
	}))
	defer srv.Close()

	p := newapi.New(newapi.Config{
		APIKeys: []string{"key-first", "key-second", "key-third"},
		BaseURL: srv.URL,
		Client:  srv.Client(),
	})
	answer, err := p.Synthesize(context.Background(), "q", []provider.Citation{{Title: "T", URL: "https://a.test"}})
	if err != nil {
		t.Fatalf("Synthesize() error = %v", err)
	}
	if answer != "ok" {
		t.Fatalf("Synthesize() answer = %q, want ok", answer)
	}
	mu.Lock()
	gotAuths := append([]string(nil), auths...)
	mu.Unlock()
	want := []string{"Bearer key-first", "Bearer key-second", "Bearer key-third"}
	if !reflect.DeepEqual(gotAuths, want) {
		t.Fatalf("Authorization sequence = %v, want %v", gotAuths, want)
	}
}

func TestSynthesizeNoKeys(t *testing.T) {
	t.Parallel()
	p := newapi.New(newapi.Config{})
	if got := p.AvailableKeys(); got != 0 {
		t.Fatalf("AvailableKeys() = %d, want 0", got)
	}
	if got := p.CircuitState(); got != "closed" {
		t.Fatalf("CircuitState() = %q, want closed", got)
	}
	_, err := p.Synthesize(context.Background(), "q", []provider.Citation{{Title: "T", URL: "https://a.test"}})
	if err == nil || !strings.Contains(err.Error(), "no API keys configured") {
		t.Fatalf("Synthesize() error = %v, want no API keys configured", err)
	}
}

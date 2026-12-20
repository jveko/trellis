// Package nimble implements the Nimble extraction provider.
package nimble

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/jveko/trellis/internal/health"
	"github.com/jveko/trellis/internal/keypool"
	"github.com/jveko/trellis/internal/provider"
)

const (
	// DefaultBaseURL is the production Nimble API endpoint.
	DefaultBaseURL = "https://api.nimbleway.com"

	defaultMaxChars      = 8000
	requestTimeoutMillis = 60000
)

// Config configures a Nimble provider.
type Config struct {
	APIKeys       []string
	BaseURL       string
	Client        *http.Client
	ReenableAfter time.Duration
	Keys          *keypool.Pool
	Breaker       *health.CircuitBreaker
}

// Provider extracts readable web content with the Nimble API.
type Provider struct {
	baseURL string
	client  *http.Client
	keys    *keypool.Pool
	breaker *health.CircuitBreaker
}

// New builds a Nimble provider from cfg.
func New(cfg Config) *Provider {
	base := strings.TrimRight(cfg.BaseURL, "/")
	if base == "" {
		base = DefaultBaseURL
	}
	client := cfg.Client
	if client == nil {
		client = provider.NewHTTPClient()
	}
	pool := cfg.Keys
	if pool == nil {
		pool = keypool.NewWithReenable(cfg.APIKeys, cfg.ReenableAfter)
	}
	breaker := cfg.Breaker
	if breaker == nil {
		breaker = health.NewCircuitBreaker()
	}
	return &Provider{
		baseURL: base,
		client:  client,
		keys:    pool,
		breaker: breaker,
	}
}

// Name returns the provider name.
func (p *Provider) Name() string { return "nimble" }

// Capabilities reports the provider's supported product capabilities.
func (p *Provider) Capabilities() provider.Capabilities {
	return provider.Capabilities{provider.CapExtract}
}

// AvailableKeys reports how many API keys are currently ready.
func (p *Provider) AvailableKeys() int { return p.keys.Available() }

// CircuitState reports the current circuit breaker state.
func (p *Provider) CircuitState() string { return p.breaker.State() }

type extractRequest struct {
	URL             string   `json:"url"`
	Formats         []string `json:"formats"`
	Render          bool     `json:"render"`
	RequestTimeout  int      `json:"request_timeout"`
	MarkdownBackend string   `json:"markdown_backend"`
}

type extractResponse struct {
	TaskID     string   `json:"task_id"`
	URL        string   `json:"url"`
	Status     string   `json:"status"`
	StatusCode int      `json:"status_code"`
	Msg        string   `json:"msg"`
	Warnings   []string `json:"warnings"`
	Data       struct {
		Markdown string `json:"markdown"`
		HTML     string `json:"html"`
	} `json:"data"`
}

func normalizeNimbleFormats(formats []string) []string {
	out := make([]string, 0, 2)
	seen := make(map[string]struct{}, 2)
	add := func(format string) {
		if _, dup := seen[format]; dup {
			return
		}
		seen[format] = struct{}{}
		out = append(out, format)
	}
	for _, raw := range formats {
		format := strings.ToLower(strings.TrimSpace(raw))
		if format == "" {
			continue
		}
		if format == "html" {
			add("html")
			continue
		}
		add("markdown")
	}
	if len(out) == 0 {
		out = append(out, "markdown")
	}
	return out
}

// Extract extracts readable content for one URL with Nimble.
func (p *Provider) Extract(ctx context.Context, q provider.ExtractQuery) (provider.ExtractResult, error) {
	backend := "full_page"
	if q.OnlyMainContent {
		backend = "main_content"
	}
	body, err := json.Marshal(extractRequest{
		URL:             q.URL,
		Formats:         normalizeNimbleFormats(q.Formats),
		Render:          true,
		RequestTimeout:  requestTimeoutMillis,
		MarkdownBackend: backend,
	})
	if err != nil {
		return provider.ExtractResult{}, fmt.Errorf("nimble: encode request: %w", err)
	}
	var resp extractResponse
	err = provider.DoWithKeysOpts(ctx, p.Name(), p.client, p.keys, provider.DoOptions{
		MaxAttempts:       2,
		StopOnTimeout:     true,
		Breaker:           p.breaker,
		ForbiddenTerminal: true,
		DefaultCooldown:   time.Second,
	}, func(ctx context.Context, key string) (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.baseURL+"/v2/extract", bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json")
		return req, nil
	}, &resp)
	if err != nil {
		return provider.ExtractResult{}, err
	}
	if resp.Status != "success" {
		detail := resp.Status
		if detail == "" {
			detail = "request failed"
		}
		if msg := strings.TrimSpace(resp.Msg); msg != "" {
			detail += ": " + msg
		}
		return provider.ExtractResult{}, &provider.HTTPError{Provider: p.Name(), Body: detail}
	}

	content := resp.Data.Markdown
	if strings.TrimSpace(content) == "" {
		content = resp.Data.HTML
	}
	if strings.TrimSpace(content) == "" {
		return provider.ExtractResult{}, &provider.HTTPError{Provider: p.Name(), Body: "empty content"}
	}
	maxChars := q.MaxChars
	if maxChars <= 0 {
		maxChars = defaultMaxChars
	}
	content, truncated := provider.Truncate(content, maxChars)
	return provider.ExtractResult{
		URL:       q.URL,
		Content:   content,
		Truncated: truncated,
		Provider:  p.Name(),
		Warnings:  resp.Warnings,
	}, nil
}

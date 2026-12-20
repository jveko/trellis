// Package apify implements the Apify rag-web-browser extract provider.
package apify

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/jveko/trellis/internal/health"
	"github.com/jveko/trellis/internal/keypool"
	"github.com/jveko/trellis/internal/provider"
)

const (
	// DefaultBaseURL is the production Apify rag-web-browser Server Actor
	// standby endpoint.
	DefaultBaseURL = "https://rag-web-browser.apify.actor"

	defaultMaxChars    = 8000
	extractMaxAttempts = 2
	requestTimeoutSecs = 30
	scrapingTool       = "browser-playwright"
)

// Config configures an Apify provider.
type Config struct {
	APIKeys       []string
	BaseURL       string
	Client        *http.Client
	ReenableAfter time.Duration
	Keys          *keypool.Pool
	Breaker       *health.CircuitBreaker
}

// Provider extracts readable content through the Apify rag-web-browser Actor.
type Provider struct {
	baseURL string
	client  *http.Client
	keys    *keypool.Pool
	breaker *health.CircuitBreaker
}

// New builds an Apify provider from cfg.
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
func (p *Provider) Name() string { return "apify" }

// Capabilities reports the provider's supported product capabilities.
func (p *Provider) Capabilities() provider.Capabilities {
	return provider.Capabilities{provider.CapExtract}
}

// AvailableKeys reports how many API keys are currently ready.
func (p *Provider) AvailableKeys() int { return p.keys.Available() }

// CircuitState reports the current circuit breaker state.
func (p *Provider) CircuitState() string { return p.breaker.State() }

type crawlInfo struct {
	HTTPStatusCode    int    `json:"httpStatusCode"`
	HTTPStatusMessage string `json:"httpStatusMessage"`
	LoadedAt          string `json:"loadedAt"`
	RequestStatus     string `json:"requestStatus"`
}

type metadataInfo struct {
	URL          string `json:"url"`
	Title        string `json:"title"`
	Description  string `json:"description"`
	LanguageCode string `json:"languageCode"`
	CanonicalURL string `json:"canonicalUrl"`
}

type searchItem struct {
	Crawl    crawlInfo    `json:"crawl"`
	Metadata metadataInfo `json:"metadata"`
	Markdown string       `json:"markdown"`
}

func emptyContentBody(item searchItem) string {
	parts := make([]string, 0, 2)
	if status := strings.TrimSpace(item.Crawl.RequestStatus); status != "" {
		parts = append(parts, "requestStatus="+status)
	}
	if item.Crawl.HTTPStatusCode != 0 {
		httpStatus := fmt.Sprintf("httpStatusCode=%d", item.Crawl.HTTPStatusCode)
		if msg := strings.TrimSpace(item.Crawl.HTTPStatusMessage); msg != "" {
			httpStatus += " (" + msg + ")"
		}
		parts = append(parts, httpStatus)
	}
	if len(parts) == 0 {
		return "empty content"
	}
	return "empty content: " + strings.Join(parts, ", ")
}

// Extract fetches readable markdown for one URL with the Apify
// rag-web-browser Server Actor.
func (p *Provider) Extract(ctx context.Context, q provider.ExtractQuery) (provider.ExtractResult, error) {
	maxChars := q.MaxChars
	if maxChars <= 0 {
		maxChars = defaultMaxChars
	}
	params := url.Values{}
	params.Set("query", q.URL)
	params.Set("outputFormats", "markdown")
	params.Set("scrapingTool", scrapingTool)
	params.Set("requestTimeoutSecs", fmt.Sprintf("%d", requestTimeoutSecs))
	endpoint := p.baseURL + "/search?" + params.Encode()

	var resp []searchItem
	err := provider.DoWithKeysOpts(ctx, p.Name(), p.client, p.keys, provider.DoOptions{
		MaxAttempts:       extractMaxAttempts,
		StopOnTimeout:     true,
		Breaker:           p.breaker,
		ForbiddenTerminal: true,
		DefaultCooldown:   time.Second,
	}, func(ctx context.Context, key string) (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Accept", "application/json")
		return req, nil
	}, &resp)
	if err != nil {
		return provider.ExtractResult{}, err
	}
	if len(resp) == 0 {
		return provider.ExtractResult{}, &provider.HTTPError{Provider: p.Name(), Body: "empty content"}
	}
	item := resp[0]
	if strings.TrimSpace(item.Markdown) == "" {
		return provider.ExtractResult{}, &provider.HTTPError{Provider: p.Name(), Body: emptyContentBody(item)}
	}
	content, truncated := provider.Truncate(item.Markdown, maxChars)
	resultURL := item.Metadata.URL
	if resultURL == "" {
		resultURL = q.URL
	}
	return provider.ExtractResult{
		URL:         resultURL,
		Title:       item.Metadata.Title,
		Description: item.Metadata.Description,
		Language:    item.Metadata.LanguageCode,
		Content:     content,
		Truncated:   truncated,
		Provider:    p.Name(),
	}, nil
}

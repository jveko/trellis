// Package brightdata implements the Bright Data Web Unlocker extraction
// provider.
package brightdata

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
	// DefaultBaseURL is the production Bright Data API endpoint.
	DefaultBaseURL = "https://ub.api.brightdata.com"

	defaultMaxChars    = 8000
	extractMaxAttempts = 2
)

// Config configures a Bright Data provider.
type Config struct {
	APIKeys       []string
	BaseURL       string
	Client        *http.Client
	ReenableAfter time.Duration
	Keys          *keypool.Pool
	Breaker       *health.CircuitBreaker
	Zone          string
}

// Provider extracts readable content through Bright Data's Web Unlocker API.
type Provider struct {
	baseURL string
	zone    string
	client  *http.Client
	keys    *keypool.Pool
	breaker *health.CircuitBreaker
}

// New builds a Bright Data provider from cfg.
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
		zone:    strings.TrimSpace(cfg.Zone),
		client:  client,
		keys:    pool,
		breaker: breaker,
	}
}

// Name returns the provider name.
func (p *Provider) Name() string { return "brightdata" }

// Capabilities reports the provider's supported product capabilities.
func (p *Provider) Capabilities() provider.Capabilities {
	return provider.Capabilities{provider.CapExtract}
}

// AvailableKeys reports how many API keys are currently ready.
func (p *Provider) AvailableKeys() int { return p.keys.Available() }

// CircuitState returns the provider's circuit breaker state.
func (p *Provider) CircuitState() string { return p.breaker.State() }

type extractRequest struct {
	Zone       string `json:"zone"`
	URL        string `json:"url"`
	Format     string `json:"format"`
	Method     string `json:"method"`
	DataFormat string `json:"data_format"`
	Render     string `json:"render"`
}

type extractResponse struct {
	StatusCode int    `json:"status_code"`
	Body       string `json:"body"`
}

// Extract fetches readable markdown for one URL with Bright Data Web Unlocker.
func (p *Provider) Extract(ctx context.Context, q provider.ExtractQuery) (provider.ExtractResult, error) {
	if p.zone == "" {
		return provider.ExtractResult{}, &provider.HTTPError{
			Provider: p.Name(),
			Body:     "zone is not configured",
		}
	}
	payload, err := json.Marshal(extractRequest{
		Zone:       p.zone,
		URL:        q.URL,
		Format:     "json",
		Method:     http.MethodGet,
		DataFormat: "markdown",
		Render:     "true",
	})
	if err != nil {
		return provider.ExtractResult{}, fmt.Errorf("brightdata: encode request: %w", err)
	}
	var resp extractResponse
	err = provider.DoWithKeysOpts(ctx, p.Name(), p.client, p.keys, provider.DoOptions{
		MaxAttempts:       extractMaxAttempts,
		StopOnTimeout:     true,
		Breaker:           p.breaker,
		ForbiddenTerminal: true,
		DefaultCooldown:   time.Second,
	}, func(ctx context.Context, key string) (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.baseURL+"/request", bytes.NewReader(payload))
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
	if resp.StatusCode >= http.StatusBadRequest {
		body := strings.TrimSpace(resp.Body)
		if body == "" {
			return provider.ExtractResult{}, &provider.HTTPError{
				Provider: p.Name(),
				Body:     fmt.Sprintf("target HTTP %d", resp.StatusCode),
			}
		}
		return provider.ExtractResult{}, &provider.HTTPError{
			Provider: p.Name(),
			Body:     fmt.Sprintf("target HTTP %d: %s", resp.StatusCode, body),
		}
	}
	content := resp.Body
	if strings.TrimSpace(content) == "" {
		return provider.ExtractResult{}, &provider.HTTPError{
			Provider: p.Name(),
			Body:     "empty content",
		}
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
	}, nil
}

// Package newapi implements the New API OpenAI-compatible synthesis provider.
package newapi

import (
	"net/http"
	"strings"
	"time"

	"github.com/jveko/trellis/internal/health"
	"github.com/jveko/trellis/internal/keypool"
	"github.com/jveko/trellis/internal/provider"
)

const (
	// DefaultBaseURL is the production New API OpenAI-compatible endpoint.
	DefaultBaseURL = "https://ai.porsed.com/v1"
	// DefaultModel is the default model used for synthesis.
	DefaultModel       = "gpt-6.1-sol"
	synthesisMaxTokens = 4096
)

// Config configures a New API provider.
type Config struct {
	APIKeys       []string
	BaseURL       string
	Client        *http.Client
	Model         string
	ReenableAfter time.Duration
	Keys          *keypool.Pool
	Breaker       *health.CircuitBreaker
}

// Provider synthesizes cited answers through a New API OpenAI-compatible
// chat completions endpoint.
type Provider struct {
	baseURL string
	client  *http.Client
	model   string
	keys    *keypool.Pool
	breaker *health.CircuitBreaker
}

// New builds a New API provider from cfg.
func New(cfg Config) *Provider {
	base := strings.TrimRight(cfg.BaseURL, "/")
	if base == "" {
		base = DefaultBaseURL
	}
	client := cfg.Client
	if client == nil {
		client = provider.NewHTTPClient()
	}
	model := cfg.Model
	if model == "" {
		model = DefaultModel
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
		model:   model,
		keys:    pool,
		breaker: breaker,
	}
}

// Name returns the provider name.
func (p *Provider) Name() string { return "newapi" }

// Capabilities reports the provider's supported product capabilities.
func (p *Provider) Capabilities() provider.Capabilities { return nil }

// AvailableKeys reports how many API keys are currently ready.
func (p *Provider) AvailableKeys() int { return p.keys.Available() }

// CircuitState reports the current circuit breaker state.
func (p *Provider) CircuitState() string { return p.breaker.State() }

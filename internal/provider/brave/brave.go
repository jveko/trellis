// Package brave implements the Brave web search provider.
package brave

import (
	"context"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/jveko/trellis/internal/health"
	"github.com/jveko/trellis/internal/keypool"
	"github.com/jveko/trellis/internal/provider"
)

const (
	// DefaultBaseURL is the production Brave Search API endpoint.
	DefaultBaseURL    = "https://api.search.brave.com"
	defaultMaxResults = 10
	searchMaxAttempts = 3
)

// Config configures a Brave provider.
type Config struct {
	APIKeys       []string
	BaseURL       string
	Client        *http.Client
	ReenableAfter time.Duration
	Keys          *keypool.Pool
	Breaker       *health.CircuitBreaker
}

// Provider queries the Brave web search API.
type Provider struct {
	baseURL string
	client  *http.Client
	keys    *keypool.Pool
	breaker *health.CircuitBreaker
}

// New builds a Brave provider from cfg.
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
func (p *Provider) Name() string { return "brave" }

// Capabilities returns the product capabilities Brave supports.
func (p *Provider) Capabilities() provider.Capabilities {
	return provider.Capabilities{provider.CapSearch}
}

// AvailableKeys reports how many API keys are currently ready.
func (p *Provider) AvailableKeys() int { return p.keys.Available() }

// CircuitState returns the provider's circuit breaker state.
func (p *Provider) CircuitState() string { return p.breaker.State() }

type searchResponse struct {
	Web struct {
		Results []searchItem `json:"results"`
	} `json:"web"`
}

type searchItem struct {
	Title       string `json:"title"`
	URL         string `json:"url"`
	Description string `json:"description"`
	PageAge     string `json:"page_age"`
	Age         string `json:"age"`
}

func braveInvalidKey(status int, body []byte) bool {
	if status != http.StatusUnprocessableEntity {
		return false
	}
	lower := strings.ToLower(string(body))
	return strings.Contains(lower, "subscription_token_invalid") || strings.Contains(lower, "token_invalid")
}

func braveQuotaTerminal(status int, body []byte) bool {
	if status != http.StatusTooManyRequests {
		return false
	}
	return strings.Contains(strings.ToLower(string(body)), "quota_limited")
}

func braveQuery(q provider.SearchQuery, count int) url.Values {
	values := url.Values{}
	query := q.Query
	if q.ExactMatch && !strings.HasPrefix(strings.TrimSpace(query), "\"") {
		query = "\"" + query + "\""
	}
	values.Set("q", query)
	values.Set("count", strconv.Itoa(count))
	values.Set("text_decorations", "false")
	if country := strings.ToUpper(strings.TrimSpace(q.Country)); country == "ALL" {
		values.Set("country", "ALL")
	} else if code := provider.CountryCode(q.Country); code != "" {
		values.Set("country", code)
	}
	switch strings.ToLower(strings.TrimSpace(q.TimeRange)) {
	case "day":
		values.Set("freshness", "pd")
	case "week":
		values.Set("freshness", "pw")
	case "month":
		values.Set("freshness", "pm")
	case "year":
		values.Set("freshness", "py")
	}
	if values.Get("freshness") == "" {
		from := provider.ValidDate(q.FromDate)
		to := provider.ValidDate(q.ToDate)
		if from != "" && to != "" {
			values.Set("freshness", from+"to"+to)
		}
	}
	return values
}

// Search performs a Brave web search.
func (p *Provider) Search(ctx context.Context, q provider.SearchQuery) (provider.SearchOutput, error) {
	count := q.MaxResults
	if count <= 0 {
		count = defaultMaxResults
	}
	if count > 20 {
		count = 20
	}
	endpoint := p.baseURL + "/res/v1/web/search?" + braveQuery(q, count).Encode()
	var resp searchResponse
	err := provider.DoWithKeysOpts(ctx, p.Name(), p.client, p.keys, provider.DoOptions{
		TeamCooldown:      true,
		MaxAttempts:       searchMaxAttempts,
		Breaker:           p.breaker,
		RetryAfterHeader:  "X-RateLimit-Reset",
		DefaultCooldown:   time.Second,
		RateLimitTerminal: braveQuotaTerminal,
		AuthFailure:       braveInvalidKey,
	}, func(ctx context.Context, key string) (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("X-Subscription-Token", key)
		req.Header.Set("Accept", "application/json")
		return req, nil
	}, &resp)
	if err != nil {
		return provider.SearchOutput{}, err
	}
	results := make([]provider.SearchResult, 0, len(resp.Web.Results))
	citations := make([]provider.Citation, 0, len(resp.Web.Results))
	for _, item := range resp.Web.Results {
		published := item.PageAge
		if published == "" {
			published = item.Age
		}
		results = append(results, provider.SearchResult{
			Title:     item.Title,
			URL:       item.URL,
			Snippet:   item.Description,
			Published: published,
			Provider:  p.Name(),
			Source:    "web",
		})
		if item.URL != "" {
			citations = append(citations, provider.Citation{
				Title: item.Title,
				URL:   item.URL,
			})
		}
	}
	return provider.SearchOutput{
		Results:   results,
		Citations: citations,
	}, nil
}

// Package kagi implements the Kagi Search and Extract API provider.
package kagi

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
	// DefaultBaseURL is the production Kagi API endpoint.
	DefaultBaseURL     = "https://kagi.com/api/v1"
	defaultMaxResults  = 10
	maxSearchResults   = 20
	defaultMaxChars    = 8000
	searchMaxAttempts  = 3
	extractMaxAttempts = 2
)

// Config configures a Kagi provider.
type Config struct {
	APIKeys       []string
	BaseURL       string
	Client        *http.Client
	ReenableAfter time.Duration
	Keys          *keypool.Pool
	Breaker       *health.CircuitBreaker
}

// Provider queries the Kagi Search and Extract APIs.
type Provider struct {
	baseURL string
	client  *http.Client
	keys    *keypool.Pool
	breaker *health.CircuitBreaker
}

// New builds a Kagi provider from cfg.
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
func (p *Provider) Name() string { return "kagi" }

// Capabilities returns the product capabilities Kagi supports.
func (p *Provider) Capabilities() provider.Capabilities {
	return provider.Capabilities{
		provider.CapSearch,
		provider.CapExtract,
	}
}

// AvailableKeys reports how many API keys are currently ready.
func (p *Provider) AvailableKeys() int { return p.keys.Available() }

// CircuitState returns the provider's circuit breaker state.
func (p *Provider) CircuitState() string { return p.breaker.State() }

type searchFilters struct {
	Region string `json:"region,omitempty"`
	After  string `json:"after,omitempty"`
	Before string `json:"before,omitempty"`
}

type searchLens struct {
	SitesIncluded []string `json:"sites_included,omitempty"`
	SitesExcluded []string `json:"sites_excluded,omitempty"`
	TimeRelative  string   `json:"time_relative,omitempty"`
}

type searchRequest struct {
	Query    string         `json:"query"`
	Format   string         `json:"format"`
	Workflow string         `json:"workflow"`
	Limit    int            `json:"limit"`
	Filters  *searchFilters `json:"filters,omitempty"`
	Lens     *searchLens    `json:"lens,omitempty"`
}

type searchResponse struct {
	Error  any `json:"error"`
	Errors any `json:"errors"`
	Data   struct {
		Search []searchItem `json:"search"`
	} `json:"data"`
}

type searchItem struct {
	URL     string `json:"url"`
	Title   string `json:"title"`
	Snippet string `json:"snippet"`
	Time    string `json:"time"`
}

// Search performs a Kagi web search.
func (p *Provider) Search(ctx context.Context, q provider.SearchQuery) (provider.SearchOutput, error) {
	payload := searchRequest{
		Query:    q.Query,
		Format:   "json",
		Workflow: searchWorkflow(q),
		Limit:    clampMaxResults(q.MaxResults),
		Filters:  buildFilters(q),
		Lens:     buildLens(q),
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return provider.SearchOutput{}, fmt.Errorf("kagi: encode request: %w", err)
	}
	var resp searchResponse
	err = provider.DoWithKeysOpts(ctx, p.Name(), p.client, p.keys, provider.DoOptions{
		TeamCooldown:      true,
		MaxAttempts:       searchMaxAttempts,
		Breaker:           p.breaker,
		ForbiddenTerminal: true,
		DefaultCooldown:   time.Second,
	}, func(ctx context.Context, key string) (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.baseURL+"/search", bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json")
		return req, nil
	}, &resp)
	if err != nil {
		return provider.SearchOutput{}, err
	}
	if msg := envelopeText(resp.Error, resp.Errors); msg != "" {
		return provider.SearchOutput{}, &provider.HTTPError{Provider: p.Name(), Body: msg}
	}
	results := make([]provider.SearchResult, 0, len(resp.Data.Search))
	citations := make([]provider.Citation, 0, len(resp.Data.Search))
	for _, item := range resp.Data.Search {
		results = append(results, provider.SearchResult{
			Title:     item.Title,
			URL:       item.URL,
			Snippet:   item.Snippet,
			Published: item.Time,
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

func searchWorkflow(q provider.SearchQuery) string {
	mode := strings.ToLower(strings.TrimSpace(q.Mode))
	intent := strings.ToLower(strings.TrimSpace(q.Intent))
	if mode == "news" || intent == "news" || intent == "status" {
		return "news"
	}
	return "search"
}

func clampMaxResults(n int) int {
	if n <= 0 {
		return defaultMaxResults
	}
	if n > maxSearchResults {
		return maxSearchResults
	}
	return n
}

func buildFilters(q provider.SearchQuery) *searchFilters {
	filters := searchFilters{
		Region: provider.CountryCode(q.Country),
		After:  provider.ValidDate(q.FromDate),
		Before: provider.ValidDate(q.ToDate),
	}
	if filters == (searchFilters{}) {
		return nil
	}
	return &filters
}

func buildLens(q provider.SearchQuery) *searchLens {
	lens := searchLens{
		TimeRelative: timeRelative(q.TimeRange),
	}
	if len(q.IncludeDomains) > 0 {
		lens.SitesIncluded = append([]string(nil), q.IncludeDomains...)
	}
	if len(q.ExcludeDomains) > 0 {
		lens.SitesExcluded = append([]string(nil), q.ExcludeDomains...)
	}
	if len(lens.SitesIncluded) == 0 && len(lens.SitesExcluded) == 0 && lens.TimeRelative == "" {
		return nil
	}
	return &lens
}

func timeRelative(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "day":
		return "day"
	case "week":
		return "week"
	case "month":
		return "month"
	default:
		return ""
	}
}

type extractPage struct {
	URL string `json:"url"`
}

type extractRequest struct {
	Pages  []extractPage `json:"pages"`
	Format string        `json:"format"`
}

type extractResponse struct {
	Error  any           `json:"error"`
	Errors any           `json:"errors"`
	Data   []extractItem `json:"data"`
}

type extractItem struct {
	URL      string `json:"url"`
	Markdown string `json:"markdown"`
	Error    string `json:"error"`
}

// Extract fetches readable content for one URL from Kagi.
func (p *Provider) Extract(ctx context.Context, q provider.ExtractQuery) (provider.ExtractResult, error) {
	maxChars := q.MaxChars
	if maxChars <= 0 {
		maxChars = defaultMaxChars
	}
	body, err := json.Marshal(extractRequest{
		Pages:  []extractPage{{URL: q.URL}},
		Format: "json",
	})
	if err != nil {
		return provider.ExtractResult{}, fmt.Errorf("kagi: encode request: %w", err)
	}
	var resp extractResponse
	err = provider.DoWithKeysOpts(ctx, p.Name(), p.client, p.keys, provider.DoOptions{
		TeamCooldown:      true,
		MaxAttempts:       extractMaxAttempts,
		StopOnTimeout:     true,
		Breaker:           p.breaker,
		ForbiddenTerminal: true,
		DefaultCooldown:   time.Second,
	}, func(ctx context.Context, key string) (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.baseURL+"/extract", bytes.NewReader(body))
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
	var chosen *extractItem
	for i := range resp.Data {
		if resp.Data[i].URL == q.URL {
			chosen = &resp.Data[i]
			break
		}
	}
	if chosen == nil && len(resp.Data) > 0 {
		chosen = &resp.Data[0]
	}
	if chosen == nil {
		msg := envelopeText(resp.Error, resp.Errors)
		if msg == "" {
			msg = "empty content"
		}
		return provider.ExtractResult{}, &provider.HTTPError{Provider: p.Name(), Body: msg}
	}
	if msg := strings.TrimSpace(chosen.Error); msg != "" {
		return provider.ExtractResult{}, &provider.HTTPError{Provider: p.Name(), Body: msg}
	}
	if strings.TrimSpace(chosen.Markdown) == "" {
		return provider.ExtractResult{}, &provider.HTTPError{Provider: p.Name(), Body: "empty content"}
	}
	content, truncated := provider.Truncate(chosen.Markdown, maxChars)
	resultURL := chosen.URL
	if resultURL == "" {
		resultURL = q.URL
	}
	return provider.ExtractResult{
		URL:       resultURL,
		Content:   content,
		Truncated: truncated,
		Provider:  p.Name(),
	}, nil
}

func envelopeText(values ...any) string {
	var parts []string
	for _, value := range values {
		if msg := errorMessage(value); msg != "" {
			parts = append(parts, msg)
		}
	}
	return strings.Join(parts, "; ")
}

func errorMessage(value any) string {
	switch v := value.(type) {
	case nil:
		return ""
	case string:
		return strings.TrimSpace(v)
	case []any:
		var parts []string
		for _, item := range v {
			if msg := errorMessage(item); msg != "" {
				parts = append(parts, msg)
			}
		}
		return strings.Join(parts, "; ")
	case map[string]any:
		for _, key := range []string{"message", "error", "detail", "title", "reason"} {
			if msg := errorMessage(v[key]); msg != "" {
				return msg
			}
		}
		return strings.TrimSpace(fmt.Sprint(v))
	default:
		return strings.TrimSpace(fmt.Sprint(v))
	}
}

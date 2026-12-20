// Package epochal implements the Epochal live search and fetch provider.
package epochal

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
	// DefaultBaseURL is the production Epochal API endpoint.
	DefaultBaseURL     = "https://api.epochal.com"
	defaultMaxResults  = 10
	maxResultsLimit    = 20
	defaultMaxChars    = 8000
	maxFetchCharacters = 1_000_000
	searchMaxAttempts  = 3
	extractMaxAttempts = 2
)

// Config configures an Epochal provider.
type Config struct {
	APIKeys       []string
	BaseURL       string
	Client        *http.Client
	ReenableAfter time.Duration
	Keys          *keypool.Pool
	Breaker       *health.CircuitBreaker
}

// Provider queries the Epochal live search and fetch APIs.
type Provider struct {
	baseURL string
	client  *http.Client
	keys    *keypool.Pool
	breaker *health.CircuitBreaker
}

// New builds an Epochal provider from cfg.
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
func (p *Provider) Name() string { return "epochal" }

// Capabilities returns the product capabilities Epochal supports.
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

type searchRequest struct {
	Query           string   `json:"query"`
	NumResults      int      `json:"num_results"`
	Domains         []string `json:"domains,omitempty"`
	ExcludeDomains  []string `json:"exclude_domains,omitempty"`
	Location        string   `json:"location,omitempty"`
	PublishedAfter  string   `json:"published_after,omitempty"`
	PublishedBefore string   `json:"published_before,omitempty"`
	Categories      []string `json:"categories,omitempty"`
	IncludeText     bool     `json:"include_text,omitempty"`
}

type searchResponse struct {
	RequestID string       `json:"request_id"`
	Results   []searchItem `json:"results"`
}

type searchItem struct {
	Title       string `json:"title"`
	URL         string `json:"url"`
	Snippet     string `json:"snippet"`
	Text        string `json:"text"`
	PublishedAt string `json:"published_at"`
	Domain      string `json:"domain"`
	Language    string `json:"language"`
}

// Search performs an Epochal live web search.
func (p *Provider) Search(ctx context.Context, q provider.SearchQuery) (provider.SearchOutput, error) {
	numResults := q.MaxResults
	if numResults <= 0 {
		numResults = defaultMaxResults
	}
	if numResults > maxResultsLimit {
		numResults = maxResultsLimit
	}
	payload := searchRequest{
		Query:           q.Query,
		NumResults:      numResults,
		Domains:         q.IncludeDomains,
		ExcludeDomains:  q.ExcludeDomains,
		Location:        provider.CountryCode(q.Country),
		PublishedAfter:  epochalTimestamp(q.FromDate, false),
		PublishedBefore: epochalTimestamp(q.ToDate, true),
		Categories:      epochalCategories(q.Mode, q.Intent),
		IncludeText:     q.IncludeContent,
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return provider.SearchOutput{}, fmt.Errorf("epochal: encode request: %w", err)
	}
	var resp searchResponse
	err = provider.DoWithKeysOpts(ctx, p.Name(), p.client, p.keys, provider.DoOptions{
		TeamCooldown:      true,
		MaxAttempts:       searchMaxAttempts,
		Breaker:           p.breaker,
		ForbiddenTerminal: true,
		DefaultCooldown:   time.Second,
	}, func(ctx context.Context, key string) (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.baseURL+"/v1/search", bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		req.Header.Set("x-api-key", key)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json")
		return req, nil
	}, &resp)
	if err != nil {
		return provider.SearchOutput{}, err
	}
	results := make([]provider.SearchResult, 0, len(resp.Results))
	citations := make([]provider.Citation, 0, len(resp.Results))
	for _, item := range resp.Results {
		snippet := item.Snippet
		content := ""
		if q.IncludeContent {
			content = item.Text
			if snippet == "" {
				snippet = item.Text
			}
		}
		results = append(results, provider.SearchResult{
			Title:     item.Title,
			URL:       item.URL,
			Snippet:   snippet,
			Content:   content,
			Published: item.PublishedAt,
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

func epochalCategories(mode, intent string) []string {
	if mode == "news" || intent == "news" || intent == "status" {
		return []string{"news"}
	}
	return nil
}

func epochalTimestamp(raw string, endOfDay bool) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if t, err := time.Parse(time.RFC3339, raw); err == nil {
		return t.UTC().Format(time.RFC3339)
	}
	t, err := time.Parse("2006-01-02", raw)
	if err != nil {
		return ""
	}
	if endOfDay {
		t = t.Add(23*time.Hour + 59*time.Minute + 59*time.Second)
	}
	return t.UTC().Format(time.RFC3339)
}

type fetchRequest struct {
	URL           string `json:"url"`
	MaxCharacters int    `json:"max_characters"`
}

type fetchPageError struct {
	HTTPStatusCode *int   `json:"http_status_code"`
	Message        string `json:"message"`
}

type fetchResponse struct {
	RequestID   string          `json:"request_id"`
	Status      string          `json:"status"`
	PageError   *fetchPageError `json:"page_error"`
	URL         string          `json:"url"`
	FinalURL    string          `json:"final_url"`
	Title       string          `json:"title"`
	Description string          `json:"description"`
	Author      string          `json:"author"`
	PublishedAt string          `json:"published_at"`
	Language    string          `json:"language"`
	Content     string          `json:"content"`
	Truncated   bool            `json:"truncated"`
}

// Extract fetches readable content for one URL from the Epochal Fetch API.
func (p *Provider) Extract(ctx context.Context, q provider.ExtractQuery) (provider.ExtractResult, error) {
	maxChars := q.MaxChars
	if maxChars <= 0 {
		maxChars = defaultMaxChars
	}
	if maxChars > maxFetchCharacters {
		maxChars = maxFetchCharacters
	}
	body, err := json.Marshal(fetchRequest{
		URL:           q.URL,
		MaxCharacters: maxChars,
	})
	if err != nil {
		return provider.ExtractResult{}, fmt.Errorf("epochal: encode request: %w", err)
	}
	cacheControl := "max-age=0"
	if q.ForceFresh {
		cacheControl = "no-store"
	}
	var resp fetchResponse
	err = provider.DoWithKeysOpts(ctx, p.Name(), p.client, p.keys, provider.DoOptions{
		TeamCooldown:      true,
		MaxAttempts:       extractMaxAttempts,
		StopOnTimeout:     true,
		Breaker:           p.breaker,
		ForbiddenTerminal: true,
		DefaultCooldown:   time.Second,
	}, func(ctx context.Context, key string) (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.baseURL+"/v1/fetch", bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		req.Header.Set("x-api-key", key)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json")
		req.Header.Set("Cache-Control", cacheControl)
		return req, nil
	}, &resp)
	if err != nil {
		return provider.ExtractResult{}, err
	}
	if resp.Status != "" && resp.Status != "success" {
		msg := "fetch failed"
		if resp.PageError != nil {
			switch {
			case resp.PageError.HTTPStatusCode != nil && *resp.PageError.HTTPStatusCode > 0:
				msg = fmt.Sprintf("page HTTP %d: %s", *resp.PageError.HTTPStatusCode, resp.PageError.Message)
			case strings.TrimSpace(resp.PageError.Message) != "":
				msg = resp.PageError.Message
			}
		}
		return provider.ExtractResult{}, &provider.HTTPError{Provider: p.Name(), Body: msg}
	}
	if strings.TrimSpace(resp.Content) == "" {
		return provider.ExtractResult{}, &provider.HTTPError{Provider: p.Name(), Body: "empty content"}
	}
	content, truncated := provider.Truncate(resp.Content, maxChars)
	if resp.Truncated {
		truncated = true
	}
	resultURL := resp.FinalURL
	if resultURL == "" {
		resultURL = resp.URL
	}
	if resultURL == "" {
		resultURL = q.URL
	}
	return provider.ExtractResult{
		URL:         resultURL,
		Title:       resp.Title,
		Description: resp.Description,
		Language:    resp.Language,
		Content:     content,
		Truncated:   truncated,
		Provider:    p.Name(),
	}, nil
}

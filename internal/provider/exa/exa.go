// Package exa implements the Exa search and extract provider.
package exa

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
	// DefaultBaseURL is the production Exa API endpoint.
	DefaultBaseURL     = "https://api.exa.ai"
	defaultMaxResults  = 10
	defaultMaxChars    = 8000
	searchMaxAttempts  = 3
	extractMaxAttempts = 2
)

// Config configures an Exa provider.
type Config struct {
	APIKeys       []string
	BaseURL       string
	Client        *http.Client
	ReenableAfter time.Duration
	Keys          *keypool.Pool
	Breaker       *health.CircuitBreaker
}

// Provider queries the Exa search and contents APIs.
type Provider struct {
	baseURL string
	client  *http.Client
	keys    *keypool.Pool
	breaker *health.CircuitBreaker
}

// New builds an Exa provider from cfg.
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
func (p *Provider) Name() string { return "exa" }

// Capabilities returns the product capabilities Exa supports.
func (p *Provider) Capabilities() provider.Capabilities {
	return provider.Capabilities{
		provider.CapSearch,
		provider.CapExtract,
		provider.CapAnswer,
	}
}

// AvailableKeys reports how many API keys are currently ready.
func (p *Provider) AvailableKeys() int { return p.keys.Available() }

// CircuitState returns the provider's circuit breaker state.
func (p *Provider) CircuitState() string { return p.breaker.State() }

type textContents struct {
	MaxCharacters int `json:"maxCharacters"`
}

type searchContents struct {
	Highlights  bool `json:"highlights"`
	Text        bool `json:"text,omitempty"`
	MaxAgeHours *int `json:"maxAgeHours,omitempty"`
}

type searchRequest struct {
	Query              string         `json:"query"`
	NumResults         int            `json:"numResults"`
	Type               string         `json:"type,omitempty"`
	Category           string         `json:"category,omitempty"`
	Contents           searchContents `json:"contents"`
	IncludeDomains     []string       `json:"includeDomains,omitempty"`
	ExcludeDomains     []string       `json:"excludeDomains,omitempty"`
	StartPublishedDate string         `json:"startPublishedDate,omitempty"`
	EndPublishedDate   string         `json:"endPublishedDate,omitempty"`
	UserLocation       string         `json:"userLocation,omitempty"`
}

type searchResponse struct {
	Results []searchItem `json:"results"`
}

type searchItem struct {
	Title         string   `json:"title"`
	URL           string   `json:"url"`
	Text          string   `json:"text"`
	Summary       string   `json:"summary"`
	Highlights    []string `json:"highlights"`
	PublishedDate string   `json:"publishedDate"`
	Author        string   `json:"author"`
}

// Search performs an Exa web search.
func (p *Provider) Search(ctx context.Context, q provider.SearchQuery) (provider.SearchOutput, error) {
	numResults := q.MaxResults
	if numResults <= 0 {
		numResults = defaultMaxResults
	}
	contents := searchContents{Highlights: true, Text: q.IncludeContent}
	if q.Mode == "news" || q.Intent == "news" || q.Intent == "status" || q.ForceFresh {
		var zero int
		contents.MaxAgeHours = &zero
	}
	category := ""
	if q.Mode == "news" || q.Intent == "news" || q.Intent == "status" {
		category = "news"
	}
	payload := searchRequest{
		Query:              q.Query,
		NumResults:         numResults,
		Type:               exaSearchType(q.SearchDepth),
		Category:           category,
		Contents:           contents,
		IncludeDomains:     q.IncludeDomains,
		ExcludeDomains:     q.ExcludeDomains,
		StartPublishedDate: exaPublishedDate(q.FromDate, false),
		EndPublishedDate:   exaPublishedDate(q.ToDate, true),
		UserLocation:       provider.CountryCode(q.Country),
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return provider.SearchOutput{}, fmt.Errorf("exa: encode request: %w", err)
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
	results := make([]provider.SearchResult, 0, len(resp.Results))
	citations := make([]provider.Citation, 0, len(resp.Results))
	for _, item := range resp.Results {
		snippet := strings.Join(item.Highlights, " ... ")
		if snippet == "" {
			snippet = item.Summary
		}
		if snippet == "" {
			snippet = item.Text
		}
		content := ""
		if q.IncludeContent {
			content = item.Text
		}
		results = append(results, provider.SearchResult{
			Title:     item.Title,
			URL:       item.URL,
			Snippet:   snippet,
			Content:   content,
			Published: item.PublishedDate,
			Author:    item.Author,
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
	output := provider.SearchOutput{
		Results:   results,
		Citations: citations,
	}
	if q.IncludeAnswer {
		output.Answer = p.answer(ctx, q.Query)
	}
	return output, nil
}

func exaSearchType(depth string) string {
	switch strings.ToLower(strings.TrimSpace(depth)) {
	case "deep":
		return "deep"
	case "deep-lite":
		return "deep-lite"
	case "deep-reasoning", "reasoning":
		return "deep-reasoning"
	case "fast", "instant":
		return "fast"
	case "lite":
		return "lite"
	case "auto":
		return "auto"
	default:
		return ""
	}
}

func exaPublishedDate(raw string, endOfDay bool) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if t, err := time.Parse(time.RFC3339, raw); err == nil {
		return t.UTC().Format("2006-01-02T15:04:05.000Z")
	}
	t, err := time.Parse("2006-01-02", raw)
	if err != nil {
		return ""
	}
	if endOfDay {
		t = t.Add(23*time.Hour + 59*time.Minute + 59*time.Second + 999*time.Millisecond)
	}
	return t.UTC().Format("2006-01-02T15:04:05.000Z")
}

type answerRequest struct {
	Query string `json:"query"`
}

type answerResponse struct {
	Answer string `json:"answer"`
}

func (p *Provider) answer(ctx context.Context, query string) string {
	body, err := json.Marshal(answerRequest{Query: query})
	if err != nil {
		return ""
	}
	var resp answerResponse
	err = provider.DoWithKeysOpts(ctx, p.Name(), p.client, p.keys, provider.DoOptions{
		TeamCooldown:      true,
		MaxAttempts:       searchMaxAttempts,
		Breaker:           p.breaker,
		ForbiddenTerminal: true,
		DefaultCooldown:   time.Second,
	}, func(ctx context.Context, key string) (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.baseURL+"/answer", bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json")
		return req, nil
	}, &resp)
	if err != nil {
		return ""
	}
	return resp.Answer
}

type contentsRequest struct {
	URLs        []string     `json:"urls"`
	Text        textContents `json:"text"`
	MaxAgeHours *int         `json:"maxAgeHours,omitempty"`
}

type contentsResponse struct {
	Results []contentItem `json:"results"`
}

type contentItem struct {
	URL   string `json:"url"`
	Title string `json:"title"`
	Text  string `json:"text"`
}

// Extract fetches readable content for one URL from Exa contents.
func (p *Provider) Extract(ctx context.Context, q provider.ExtractQuery) (provider.ExtractResult, error) {
	maxChars := q.MaxChars
	if maxChars <= 0 {
		maxChars = defaultMaxChars
	}
	var maxAgeHours *int
	if q.ForceFresh {
		zero := 0
		maxAgeHours = &zero
	}
	body, err := json.Marshal(contentsRequest{
		URLs:        []string{q.URL},
		Text:        textContents{MaxCharacters: maxChars},
		MaxAgeHours: maxAgeHours,
	})
	if err != nil {
		return provider.ExtractResult{}, fmt.Errorf("exa: encode request: %w", err)
	}
	var resp contentsResponse
	err = provider.DoWithKeysOpts(ctx, p.Name(), p.client, p.keys, provider.DoOptions{
		TeamCooldown:      true,
		MaxAttempts:       extractMaxAttempts,
		StopOnTimeout:     true,
		Breaker:           p.breaker,
		ForbiddenTerminal: true,
		DefaultCooldown:   time.Second,
	}, func(ctx context.Context, key string) (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.baseURL+"/contents", bytes.NewReader(body))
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
	if len(resp.Results) == 0 {
		return provider.ExtractResult{}, &provider.HTTPError{Provider: p.Name(), Body: "no results"}
	}
	chosen := resp.Results[0]
	for _, item := range resp.Results {
		if item.URL == q.URL {
			chosen = item
			break
		}
	}
	if strings.TrimSpace(chosen.Text) == "" {
		return provider.ExtractResult{}, &provider.HTTPError{Provider: p.Name(), Body: "empty content"}
	}
	content, truncated := provider.Truncate(chosen.Text, maxChars)
	resultURL := chosen.URL
	if resultURL == "" {
		resultURL = q.URL
	}
	return provider.ExtractResult{
		URL:       resultURL,
		Title:     chosen.Title,
		Content:   content,
		Truncated: truncated,
		Provider:  p.Name(),
	}, nil
}

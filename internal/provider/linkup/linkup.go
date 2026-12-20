// Package linkup implements the Linkup search and fetch provider.
package linkup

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
	// DefaultBaseURL is the production Linkup API endpoint.
	DefaultBaseURL     = "https://api.linkup.so"
	defaultMaxResults  = 10
	maxResultsLimit    = 20
	maxIncludeDomains  = 100
	defaultMaxChars    = 8000
	searchMaxAttempts  = 3
	extractMaxAttempts = 2
)

// Config configures a Linkup provider.
type Config struct {
	APIKeys       []string
	BaseURL       string
	Client        *http.Client
	ReenableAfter time.Duration
	Keys          *keypool.Pool
	Breaker       *health.CircuitBreaker
}

// Provider queries the Linkup search and fetch APIs.
type Provider struct {
	baseURL string
	client  *http.Client
	keys    *keypool.Pool
	breaker *health.CircuitBreaker
}

// New builds a Linkup provider from cfg.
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
func (p *Provider) Name() string { return "linkup" }

// Capabilities reports the provider's supported product capabilities.
func (p *Provider) Capabilities() provider.Capabilities {
	return provider.Capabilities{provider.CapSearch, provider.CapExtract}
}

// AvailableKeys reports how many API keys are currently ready.
func (p *Provider) AvailableKeys() int { return p.keys.Available() }

// CircuitState reports the current circuit breaker state.
func (p *Provider) CircuitState() string { return p.breaker.State() }

type searchRequest struct {
	Q                      string   `json:"q"`
	Depth                  string   `json:"depth"`
	OutputType             string   `json:"outputType"`
	IncludeInlineCitations *bool    `json:"includeInlineCitations,omitempty"`
	MaxResults             int      `json:"maxResults"`
	IncludeDomains         []string `json:"includeDomains,omitempty"`
	ExcludeDomains         []string `json:"excludeDomains,omitempty"`
	FromDate               string   `json:"fromDate,omitempty"`
	ToDate                 string   `json:"toDate,omitempty"`
	IncludeImages          bool     `json:"includeImages"`
}

type searchResponse struct {
	Results []searchItem `json:"results"`
	Answer  string       `json:"answer"`
	Sources []sourceItem `json:"sources"`
}

type searchItem struct {
	Type        string `json:"type"`
	Name        string `json:"name"`
	URL         string `json:"url"`
	Content     string `json:"content"`
	PublishedAt string `json:"publishedAt"`
}

type sourceItem struct {
	Name        string `json:"name"`
	URL         string `json:"url"`
	Snippet     string `json:"snippet"`
	Content     string `json:"content"`
	PublishedAt string `json:"publishedAt"`
}

func resolveDepth(q provider.SearchQuery) string {
	switch depth := strings.ToLower(strings.TrimSpace(q.SearchDepth)); depth {
	case "deep", "fast", "flash", "standard":
		return depth
	}
	if strings.TrimSpace(q.Strategy) == "fast" {
		return "fast"
	}
	return "standard"
}

// Search performs a Linkup web search.
func (p *Provider) Search(ctx context.Context, q provider.SearchQuery) (provider.SearchOutput, error) {
	maxResults := q.MaxResults
	if maxResults <= 0 {
		maxResults = defaultMaxResults
	}
	if maxResults > maxResultsLimit {
		maxResults = maxResultsLimit
	}
	includeDomains := q.IncludeDomains
	if len(includeDomains) > maxIncludeDomains {
		includeDomains = includeDomains[:maxIncludeDomains]
	}
	fromDate := provider.ValidDate(q.FromDate)
	toDate := provider.ValidDate(q.ToDate)
	if fromDate != "" && toDate != "" && fromDate >= toDate {
		fromDate = ""
		toDate = ""
	}
	outputType := "searchResults"
	var includeInlineCitations *bool
	if q.IncludeAnswer {
		outputType = "sourcedAnswer"
		includeInlineCitations = &q.IncludeAnswer
	}
	payload := searchRequest{
		Q:                      q.Query,
		Depth:                  resolveDepth(q),
		OutputType:             outputType,
		IncludeInlineCitations: includeInlineCitations,
		MaxResults:             maxResults,
		IncludeDomains:         includeDomains,
		ExcludeDomains:         q.ExcludeDomains,
		FromDate:               fromDate,
		ToDate:                 toDate,
		IncludeImages:          false,
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return provider.SearchOutput{}, fmt.Errorf("linkup: encode request: %w", err)
	}
	var resp searchResponse
	err = provider.DoWithKeysOpts(ctx, p.Name(), p.client, p.keys, provider.DoOptions{
		MaxAttempts:       searchMaxAttempts,
		Breaker:           p.breaker,
		ForbiddenTerminal: true,
		DefaultCooldown:   time.Second,
	}, func(ctx context.Context, key string) (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.baseURL+"/v1/search", bytes.NewReader(body))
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

	results := make([]provider.SearchResult, 0, len(resp.Results)+len(resp.Sources))
	citations := make([]provider.Citation, 0, len(resp.Results)+len(resp.Sources))
	if q.IncludeAnswer {
		for _, src := range resp.Sources {
			text := src.Snippet
			if text == "" {
				text = src.Content
			}
			results = append(results, provider.SearchResult{
				Title:     src.Name,
				URL:       src.URL,
				Snippet:   text,
				Content:   text,
				Published: src.PublishedAt,
				Provider:  p.Name(),
				Source:    "web",
			})
			if src.URL != "" {
				citations = append(citations, provider.Citation{
					Title: src.Name,
					URL:   src.URL,
				})
			}
		}
		return provider.SearchOutput{
			Results:   results,
			Answer:    resp.Answer,
			Citations: citations,
		}, nil
	}
	for _, item := range resp.Results {
		if item.Type != "" && !strings.EqualFold(strings.TrimSpace(item.Type), "text") {
			continue
		}
		content := ""
		if q.IncludeContent {
			content = item.Content
		}
		results = append(results, provider.SearchResult{
			Title:     item.Name,
			URL:       item.URL,
			Snippet:   item.Content,
			Content:   content,
			Published: item.PublishedAt,
			Provider:  p.Name(),
			Source:    "web",
		})
		if item.URL != "" {
			citations = append(citations, provider.Citation{
				Title: item.Name,
				URL:   item.URL,
			})
		}
	}
	return provider.SearchOutput{
		Results:   results,
		Citations: citations,
	}, nil
}

type fetchRequest struct {
	URL               string `json:"url"`
	Mode              string `json:"mode"`
	RenderJS          bool   `json:"renderJs"`
	IncludeRawContent bool   `json:"includeRawContent"`
}

type fetchResponse struct {
	Markdown    string `json:"markdown"`
	Favicon     string `json:"favicon"`
	ContentType string `json:"contentType"`
	RawContent  string `json:"rawContent"`
}

// Extract fetches readable Markdown content for one URL with Linkup.
func (p *Provider) Extract(ctx context.Context, q provider.ExtractQuery) (provider.ExtractResult, error) {
	body, err := json.Marshal(fetchRequest{
		URL:               q.URL,
		Mode:              "standard",
		RenderJS:          true,
		IncludeRawContent: false,
	})
	if err != nil {
		return provider.ExtractResult{}, fmt.Errorf("linkup: encode request: %w", err)
	}
	var resp fetchResponse
	err = provider.DoWithKeysOpts(ctx, p.Name(), p.client, p.keys, provider.DoOptions{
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
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json")
		return req, nil
	}, &resp)
	if err != nil {
		return provider.ExtractResult{}, err
	}
	if strings.TrimSpace(resp.Markdown) == "" {
		return provider.ExtractResult{}, &provider.HTTPError{Provider: p.Name(), Body: "empty content"}
	}
	maxChars := q.MaxChars
	if maxChars <= 0 {
		maxChars = defaultMaxChars
	}
	content, truncated := provider.Truncate(resp.Markdown, maxChars)
	return provider.ExtractResult{
		URL:       q.URL,
		Content:   content,
		Truncated: truncated,
		Provider:  p.Name(),
	}, nil
}

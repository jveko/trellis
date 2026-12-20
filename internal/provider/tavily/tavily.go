// Package tavily implements the Tavily search and extract provider.
package tavily

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"net/http"
	"strings"
	"time"

	"github.com/jveko/trellis/internal/health"
	"github.com/jveko/trellis/internal/keypool"
	"github.com/jveko/trellis/internal/provider"
)

const (
	// DefaultBaseURL is the production Tavily API endpoint.
	DefaultBaseURL     = "https://api.tavily.com"
	defaultMaxResults  = 10
	defaultMaxChars    = 8000
	searchMaxAttempts  = 3
	extractMaxAttempts = 2
	defaultMapResults  = 50
	maxMapResults      = 100
)

// Config configures a Tavily provider.
type Config struct {
	APIKeys       []string
	BaseURL       string
	Client        *http.Client
	ReenableAfter time.Duration
	Keys          *keypool.Pool
	Breaker       *health.CircuitBreaker
}

// Provider queries the Tavily search and extract APIs.
type Provider struct {
	baseURL string
	client  *http.Client
	keys    *keypool.Pool
	breaker *health.CircuitBreaker
}

// New builds a Tavily provider from cfg.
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
func (p *Provider) Name() string { return "tavily" }

// Capabilities returns the product capabilities Tavily supports.
func (p *Provider) Capabilities() provider.Capabilities {
	return provider.Capabilities{
		provider.CapSearch,
		provider.CapExtract,
		provider.CapAnswer,
		provider.CapNewsTopic,
	}
}

// AvailableKeys reports how many API keys are currently ready.
func (p *Provider) AvailableKeys() int { return p.keys.Available() }

// CircuitState returns the provider's circuit breaker state.
func (p *Provider) CircuitState() string { return p.breaker.State() }

type searchRequest struct {
	Query                string   `json:"query"`
	MaxResults           int      `json:"max_results"`
	SearchDepth          string   `json:"search_depth"`
	Topic                string   `json:"topic"`
	IncludeAnswer        bool     `json:"include_answer"`
	IncludeRawContent    bool     `json:"include_raw_content"`
	IncludePublishedDate bool     `json:"include_published_date"`
	IncludeDomains       []string `json:"include_domains,omitempty"`
	ExcludeDomains       []string `json:"exclude_domains,omitempty"`
	Country              string   `json:"country,omitempty"`
	ExactMatch           bool     `json:"exact_match,omitempty"`
	TimeRange            string   `json:"time_range,omitempty"`
	StartDate            string   `json:"start_date,omitempty"`
	EndDate              string   `json:"end_date,omitempty"`
	MaxAgeHours          *int     `json:"max_age_hours,omitempty"`
}

type searchResponse struct {
	Results []searchItem `json:"results"`
	Answer  string       `json:"answer"`
}

type searchItem struct {
	Title         string  `json:"title"`
	URL           string  `json:"url"`
	Content       string  `json:"content"`
	RawContent    string  `json:"raw_content"`
	Score         float64 `json:"score"`
	PublishedDate string  `json:"published_date"`
}

// Search performs a Tavily web search.
func (p *Provider) Search(ctx context.Context, q provider.SearchQuery) (provider.SearchOutput, error) {
	maxResults := q.MaxResults
	if maxResults <= 0 {
		maxResults = defaultMaxResults
	}
	searchDepth := q.SearchDepth
	if searchDepth == "" {
		searchDepth = "basic"
	}
	topic := q.TavilyTopic
	if topic == "" {
		topic = "general"
	}
	country := ""
	if topic == "general" {
		country = provider.CountryName(q.Country)
	}
	var maxAgeHours *int
	if q.ForceFresh {
		zero := 0
		maxAgeHours = &zero
	}
	payload := searchRequest{
		Query:                q.Query,
		MaxResults:           maxResults,
		SearchDepth:          searchDepth,
		Topic:                topic,
		IncludeAnswer:        q.IncludeAnswer,
		IncludeRawContent:    q.IncludeContent,
		IncludePublishedDate: true,
		IncludeDomains:       q.IncludeDomains,
		ExcludeDomains:       q.ExcludeDomains,
		Country:              country,
		ExactMatch:           q.ExactMatch,
		TimeRange:            q.TimeRange,
		StartDate:            provider.ValidDate(q.FromDate),
		EndDate:              provider.ValidDate(q.ToDate),
		MaxAgeHours:          maxAgeHours,
	}
	var resp searchResponse
	err := provider.DoWithKeysOpts(ctx, p.Name(), p.client, p.keys, provider.DoOptions{
		TeamCooldown:    true,
		MaxAttempts:     searchMaxAttempts,
		Breaker:         p.breaker,
		DefaultCooldown: 2 * time.Second,
	}, func(ctx context.Context, key string) (*http.Request, error) {
		body, err := json.Marshal(payload)
		if err != nil {
			return nil, err
		}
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
		content := ""
		if q.IncludeContent {
			content = item.RawContent
		}
		results = append(results, provider.SearchResult{
			Title:     item.Title,
			URL:       item.URL,
			Snippet:   item.Content,
			Content:   content,
			Published: item.PublishedDate,
			Score:     item.Score,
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
		Answer:    resp.Answer,
		Citations: citations,
	}, nil
}

type extractRequest struct {
	URLs            []string `json:"urls"`
	Format          string   `json:"format"`
	ExtractDepth    string   `json:"extract_depth"`
	Query           string   `json:"query,omitempty"`
	ChunksPerSource int      `json:"chunks_per_source,omitzero"`
}

type extractResponse struct {
	Results       []extractItem `json:"results"`
	FailedResults []failedItem  `json:"failed_results"`
}

type extractItem struct {
	URL        string `json:"url"`
	RawContent string `json:"raw_content"`
	Content    string `json:"content"`
}

type failedItem struct {
	URL   string `json:"url"`
	Error string `json:"error"`
}

func formatFrom(formats []string) string {
	if len(formats) > 0 {
		switch strings.ToLower(strings.TrimSpace(formats[0])) {
		case "markdown", "md":
			return "markdown"
		case "text", "html":
			return "text"
		}
	}
	return "markdown"
}

// Extract fetches readable content for one URL from Tavily.
func (p *Provider) Extract(ctx context.Context, q provider.ExtractQuery) (provider.ExtractResult, error) {
	maxChars := q.MaxChars
	if maxChars <= 0 {
		maxChars = defaultMaxChars
	}
	depth := strings.ToLower(strings.TrimSpace(q.Depth))
	if depth != "advanced" {
		depth = "basic"
	}
	payload := extractRequest{
		URLs:         []string{q.URL},
		Format:       formatFrom(q.Formats),
		ExtractDepth: depth,
	}
	if query := strings.TrimSpace(q.Query); query != "" {
		payload.Query = query
		if q.ChunksPerSource > 0 {
			payload.ChunksPerSource = min(q.ChunksPerSource, 5)
		}
	}
	var resp extractResponse
	var usedKey string
	err := provider.DoWithKeysOpts(ctx, p.Name(), p.client, p.keys, provider.DoOptions{
		TeamCooldown:    true,
		MaxAttempts:     extractMaxAttempts,
		StopOnTimeout:   true,
		Breaker:         p.breaker,
		DefaultCooldown: 2 * time.Second,
	}, func(ctx context.Context, key string) (*http.Request, error) {
		usedKey = key
		body, err := json.Marshal(payload)
		if err != nil {
			return nil, err
		}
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
	detail := failedDetail(resp.FailedResults, usedKey)
	if len(resp.Results) == 0 {
		if detail == "" {
			detail = "no results"
		}
		return provider.ExtractResult{}, &provider.HTTPError{Provider: p.Name(), Body: detail}
	}
	first := resp.Results[0]
	content := first.RawContent
	if content == "" {
		content = first.Content
	}
	if strings.TrimSpace(content) == "" {
		if detail == "" {
			detail = "empty content"
		}
		return provider.ExtractResult{}, &provider.HTTPError{Provider: p.Name(), Body: detail}
	}
	title := ""
	if firstLine, _, _ := strings.Cut(content, "\n"); strings.HasPrefix(strings.TrimSpace(firstLine), "# ") {
		title = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(firstLine), "# "))
	}
	truncatedContent, truncated := provider.Truncate(content, maxChars)
	resultURL := first.URL
	if resultURL == "" {
		resultURL = q.URL
	}
	return provider.ExtractResult{
		URL:       resultURL,
		Title:     title,
		Content:   truncatedContent,
		Truncated: truncated,
		Provider:  p.Name(),
	}, nil
}

type mapRequest struct {
	URL          string `json:"url"`
	Instructions string `json:"instructions,omitempty"`
	MaxDepth     int    `json:"max_depth"`
	MaxBreadth   int    `json:"max_breadth"`
	Limit        int    `json:"limit"`
}

type mapResponse struct {
	Results []jsontext.Value `json:"results"`
	BaseURL string           `json:"base_url"`
	Error   string           `json:"error"`
}

type mapEnvelope struct {
	URL         string `json:"url"`
	Title       string `json:"title"`
	Description string `json:"description"`
}

func decodeMapItem(raw jsontext.Value) (provider.MapResult, bool) {
	switch raw.Kind() {
	case jsontext.KindString:
		var url string
		if err := json.Unmarshal(raw, &url); err != nil {
			return provider.MapResult{}, false
		}
		url = strings.TrimSpace(url)
		if url == "" {
			return provider.MapResult{}, false
		}
		return provider.MapResult{URL: url}, true
	case jsontext.KindBeginObject:
		var item mapEnvelope
		if err := json.Unmarshal(raw, &item); err != nil {
			return provider.MapResult{}, false
		}
		url := strings.TrimSpace(item.URL)
		if url == "" {
			return provider.MapResult{}, false
		}
		return provider.MapResult{URL: url, Title: item.Title, Description: item.Description}, true
	default:
		return provider.MapResult{}, false
	}
}

// Map discovers URLs for a site with Tavily.
func (p *Provider) Map(ctx context.Context, q provider.MapQuery) ([]provider.MapResult, error) {
	limit := q.MaxResults
	if limit <= 0 {
		limit = defaultMapResults
	}
	if limit > maxMapResults {
		limit = maxMapResults
	}
	payload := mapRequest{
		URL:          q.URL,
		Instructions: strings.TrimSpace(q.Query),
		MaxDepth:     1,
		MaxBreadth:   20,
		Limit:        limit,
	}
	var resp mapResponse
	err := provider.DoWithKeysOpts(ctx, p.Name(), p.client, p.keys, provider.DoOptions{
		TeamCooldown:    true,
		MaxAttempts:     extractMaxAttempts,
		StopOnTimeout:   true,
		Breaker:         p.breaker,
		DefaultCooldown: 2 * time.Second,
	}, func(ctx context.Context, key string) (*http.Request, error) {
		body, err := json.Marshal(payload)
		if err != nil {
			return nil, err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.baseURL+"/map", bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json")
		return req, nil
	}, &resp)
	if err != nil {
		return nil, err
	}
	if resp.Error != "" {
		return nil, &provider.HTTPError{Provider: p.Name(), Body: resp.Error}
	}
	results := make([]provider.MapResult, 0, min(len(resp.Results), limit))
	for _, raw := range resp.Results {
		if len(results) >= limit {
			break
		}
		if item, ok := decodeMapItem(raw); ok {
			results = append(results, item)
		}
	}
	return results, nil
}

func failedDetail(failed []failedItem, key string) string {
	if len(failed) == 0 {
		return ""
	}
	detail := strings.TrimSpace(failed[0].Error)
	if detail != "" && key != "" {
		detail = strings.ReplaceAll(detail, key, "[redacted]")
	}
	return detail
}

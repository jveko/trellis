// Package parallel implements the Parallel search and extract provider.
package parallel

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
	// DefaultBaseURL is the production Parallel API endpoint.
	DefaultBaseURL      = "https://api.parallel.ai"
	defaultMaxResults   = 10
	maxSearchResults    = 20
	defaultMaxChars     = 8000
	excerptMaxChars     = 2000
	maxQueryChars       = 200
	maxObjectiveChars   = 5000
	includeContentChars = 50000
	maxDomainEntries    = 200
	searchMaxAttempts   = 3
	extractMaxAttempts  = 2
)

// Config configures a Parallel provider.
type Config struct {
	APIKeys       []string
	BaseURL       string
	Client        *http.Client
	ReenableAfter time.Duration
	Keys          *keypool.Pool
	Breaker       *health.CircuitBreaker
}

// Provider queries the Parallel search and extract APIs.
type Provider struct {
	baseURL string
	client  *http.Client
	keys    *keypool.Pool
	breaker *health.CircuitBreaker
}

// New builds a Parallel provider from cfg.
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
func (p *Provider) Name() string { return "parallel" }

// Capabilities returns the product capabilities Parallel supports.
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

type searchAdvancedSettings struct {
	MaxResults   int                 `json:"max_results"`
	Location     string              `json:"location,omitempty"`
	SourcePolicy *searchSourcePolicy `json:"source_policy,omitempty"`
}

type searchSourcePolicy struct {
	IncludeDomains []string `json:"include_domains,omitempty"`
	ExcludeDomains []string `json:"exclude_domains,omitempty"`
	AfterDate      string   `json:"after_date,omitempty"`
}

type searchRequest struct {
	SearchQueries    []string               `json:"search_queries"`
	Objective        string                 `json:"objective,omitempty"`
	Mode             string                 `json:"mode,omitempty"`
	MaxCharsTotal    int                    `json:"max_chars_total,omitzero"`
	AdvancedSettings searchAdvancedSettings `json:"advanced_settings"`
}

type searchResponse struct {
	Results []searchResultItem `json:"results"`
}

type searchResultItem struct {
	URL         string   `json:"url"`
	Title       string   `json:"title"`
	PublishDate string   `json:"publish_date"`
	Excerpts    []string `json:"excerpts"`
}

// Search performs a Parallel web search.
func (p *Provider) Search(ctx context.Context, q provider.SearchQuery) (provider.SearchOutput, error) {
	maxResults := q.MaxResults
	if maxResults <= 0 {
		maxResults = defaultMaxResults
	} else if maxResults > maxSearchResults {
		maxResults = maxSearchResults
	}
	payload := searchRequest{
		SearchQueries: []string{truncateRunes(q.Query, maxQueryChars)},
		Objective:     truncateRunes(q.Query, maxObjectiveChars),
		Mode:          mapMode(q.SearchDepth),
		AdvancedSettings: searchAdvancedSettings{
			MaxResults:   maxResults,
			Location:     strings.ToLower(provider.CountryCode(q.Country)),
			SourcePolicy: buildSourcePolicy(q),
		},
	}
	if q.IncludeContent {
		payload.MaxCharsTotal = includeContentChars
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return provider.SearchOutput{}, fmt.Errorf("parallel: encode request: %w", err)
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
		snippet := strings.Join(item.Excerpts, "\n\n")
		content := ""
		if q.IncludeContent {
			content = snippet
		}
		results = append(results, provider.SearchResult{
			Title:     item.Title,
			URL:       item.URL,
			Snippet:   snippet,
			Content:   content,
			Published: item.PublishDate,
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

func buildSourcePolicy(q provider.SearchQuery) *searchSourcePolicy {
	var include, exclude []string
	remaining := maxDomainEntries
	if len(q.IncludeDomains) > 0 && remaining > 0 {
		take := len(q.IncludeDomains)
		if take > remaining {
			take = remaining
		}
		include = append([]string(nil), q.IncludeDomains[:take]...)
		remaining -= take
	}
	if len(q.ExcludeDomains) > 0 && remaining > 0 {
		take := len(q.ExcludeDomains)
		if take > remaining {
			take = remaining
		}
		exclude = append([]string(nil), q.ExcludeDomains[:take]...)
	}
	afterDate := provider.ValidDate(q.FromDate)
	if len(include) == 0 && len(exclude) == 0 && afterDate == "" {
		return nil
	}
	return &searchSourcePolicy{
		IncludeDomains: include,
		ExcludeDomains: exclude,
		AfterDate:      afterDate,
	}
}

func mapMode(depth string) string {
	switch d := strings.ToLower(strings.TrimSpace(depth)); {
	case d == "turbo":
		return "turbo"
	case d == "fast" || d == "ultra-fast":
		return "fast"
	case d == "basic":
		return "basic"
	case d == "advanced" || strings.HasPrefix(d, "deep-"):
		return "advanced"
	default:
		return ""
	}
}

func truncateRunes(s string, maxChars int) string {
	if maxChars <= 0 {
		return ""
	}
	count := 0
	for i := range s {
		if count == maxChars {
			return s[:i]
		}
		count++
	}
	return s
}

type excerptSettings struct {
	MaxCharsPerResult int `json:"max_chars_per_result"`
}

type fullContentSettings struct {
	MaxCharsPerResult int `json:"max_chars_per_result"`
}

type fetchPolicy struct {
	MaxAgeSeconds        int  `json:"max_age_seconds"`
	DisableCacheFallback bool `json:"disable_cache_fallback"`
}

type extractAdvancedSettings struct {
	ExcerptSettings excerptSettings     `json:"excerpt_settings"`
	FullContent     fullContentSettings `json:"full_content"`
	FetchPolicy     *fetchPolicy        `json:"fetch_policy,omitempty"`
}

type extractRequest struct {
	URLs             []string                `json:"urls"`
	AdvancedSettings extractAdvancedSettings `json:"advanced_settings"`
}

type extractWarning struct {
	Type    string `json:"type"`
	Message string `json:"message"`
}

type extractResponse struct {
	Results  []extractResultItem `json:"results"`
	Errors   []extractError      `json:"errors"`
	Warnings []extractWarning    `json:"warnings"`
}

type extractResultItem struct {
	URL         string   `json:"url"`
	Title       string   `json:"title"`
	PublishDate string   `json:"publish_date"`
	Excerpts    []string `json:"excerpts"`
	FullContent string   `json:"full_content"`
}

type extractError struct {
	URL            string `json:"url"`
	ErrorType      string `json:"error_type"`
	HTTPStatusCode int    `json:"http_status_code"`
	Content        string `json:"content"`
}

// Extract fetches readable content for one URL from Parallel.
func (p *Provider) Extract(ctx context.Context, q provider.ExtractQuery) (provider.ExtractResult, error) {
	maxChars := q.MaxChars
	if maxChars <= 0 {
		maxChars = defaultMaxChars
	}
	advanced := extractAdvancedSettings{
		ExcerptSettings: excerptSettings{MaxCharsPerResult: excerptMaxChars},
		FullContent:     fullContentSettings{MaxCharsPerResult: maxChars},
	}
	if q.ForceFresh {
		advanced.FetchPolicy = &fetchPolicy{
			MaxAgeSeconds:        600,
			DisableCacheFallback: true,
		}
	}
	body, err := json.Marshal(extractRequest{
		URLs:             []string{q.URL},
		AdvancedSettings: advanced,
	})
	if err != nil {
		return provider.ExtractResult{}, fmt.Errorf("parallel: encode request: %w", err)
	}
	var resp extractResponse
	err = provider.DoWithKeysOpts(ctx, p.Name(), p.client, p.keys, provider.DoOptions{
		MaxAttempts:       extractMaxAttempts,
		StopOnTimeout:     true,
		Breaker:           p.breaker,
		ForbiddenTerminal: true,
		DefaultCooldown:   time.Second,
	}, func(ctx context.Context, key string) (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.baseURL+"/v1/extract", bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		req.Header.Set("x-api-key", key)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json")
		return req, nil
	}, &resp)
	if err != nil {
		return provider.ExtractResult{}, err
	}
	var chosen *extractResultItem
	for i := range resp.Results {
		if resp.Results[i].URL == q.URL {
			chosen = &resp.Results[i]
			break
		}
	}
	if chosen == nil && len(resp.Results) > 0 {
		chosen = &resp.Results[0]
	}
	content := ""
	if chosen != nil {
		content = strings.TrimSpace(chosen.FullContent)
		if content == "" {
			content = strings.TrimSpace(strings.Join(chosen.Excerpts, "\n\n"))
		}
	}
	if content == "" {
		if terr := matchingError(resp.Errors, q.URL); terr != nil {
			msg := strings.TrimSpace(terr.Content)
			if msg == "" {
				msg = strings.TrimSpace(terr.ErrorType)
			}
			if msg == "" {
				msg = "empty content"
			}
			return provider.ExtractResult{}, &provider.HTTPError{Provider: p.Name(), Body: msg}
		}
		return provider.ExtractResult{}, &provider.HTTPError{Provider: p.Name(), Body: "empty content"}
	}
	truncatedContent, truncated := provider.Truncate(content, maxChars)
	resultURL := q.URL
	title := ""
	if chosen != nil {
		if chosen.URL != "" {
			resultURL = chosen.URL
		}
		title = chosen.Title
	}
	var warnings []string
	for _, warning := range resp.Warnings {
		if msg := strings.TrimSpace(warning.Message); msg != "" {
			warnings = append(warnings, msg)
		} else if typ := strings.TrimSpace(warning.Type); typ != "" {
			warnings = append(warnings, typ)
		}
	}
	for _, terr := range resp.Errors {
		if chosen != nil && terr.URL == resultURL {
			continue
		}
		msg := strings.TrimSpace(terr.Content)
		if msg == "" {
			msg = strings.TrimSpace(terr.ErrorType)
		}
		if msg != "" {
			warnings = append(warnings, msg)
		}
	}
	return provider.ExtractResult{
		URL:       resultURL,
		Title:     title,
		Content:   truncatedContent,
		Truncated: truncated,
		Provider:  p.Name(),
		Warnings:  warnings,
	}, nil
}

func matchingError(errs []extractError, url string) *extractError {
	for i := range errs {
		if errs[i].URL == url {
			return &errs[i]
		}
	}
	if len(errs) > 0 {
		return &errs[0]
	}
	return nil
}

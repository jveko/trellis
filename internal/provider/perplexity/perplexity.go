// Package perplexity implements the Perplexity Search and Context API provider.
package perplexity

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jveko/trellis/internal/health"
	"github.com/jveko/trellis/internal/keypool"
	"github.com/jveko/trellis/internal/provider"
)

const (
	// DefaultBaseURL is the production Perplexity API endpoint.
	DefaultBaseURL = "https://api.perplexity.ai"

	defaultMaxResults = 10
	maxResultsLimit   = 20
	maxQueryBytes     = 8192
	maxTokensPerPage  = 4096
	maxDomainEntries  = 200
	maxDomainLength   = 253
	searchMaxAttempts = 3

	defaultExtractMaxChars  = 8000
	extractMaxAttempts      = 2
	contextDefaultTimeoutMS = 120000
	contextMinTimeoutMS     = 1000
	contextTimeoutMargin    = 500 * time.Millisecond
)

// Config configures a Perplexity provider.
type Config struct {
	APIKeys       []string
	BaseURL       string
	Client        *http.Client
	ReenableAfter time.Duration
	Keys          *keypool.Pool
	Breaker       *health.CircuitBreaker
}

// Provider queries the Perplexity Search API.
type Provider struct {
	baseURL string
	client  *http.Client
	keys    *keypool.Pool
	breaker *health.CircuitBreaker
}

// New builds a Perplexity provider from cfg.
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
func (p *Provider) Name() string { return "perplexity" }

// Capabilities returns the product capabilities Perplexity supports.
func (p *Provider) Capabilities() provider.Capabilities {
	return provider.Capabilities{provider.CapSearch, provider.CapExtract}
}

// AvailableKeys reports how many API keys are currently ready.
func (p *Provider) AvailableKeys() int { return p.keys.Available() }

// CircuitState returns the provider's circuit breaker state.
func (p *Provider) CircuitState() string { return p.breaker.State() }

func perplexityTerminalRateLimit(status int, body []byte) bool {
	if status != http.StatusTooManyRequests {
		return false
	}
	return strings.Contains(strings.ToLower(string(body)), "request_rate_limit_exceeded")
}

type searchRequest struct {
	Query                  string   `json:"query"`
	MaxResults             int      `json:"max_results"`
	MaxTokensPerPage       int      `json:"max_tokens_per_page"`
	SearchType             string   `json:"search_type,omitempty"`
	Country                string   `json:"country,omitempty"`
	SearchDomainFilter     []string `json:"search_domain_filter,omitempty"`
	SearchRecencyFilter    string   `json:"search_recency_filter,omitempty"`
	SearchAfterDateFilter  string   `json:"search_after_date_filter,omitempty"`
	SearchBeforeDateFilter string   `json:"search_before_date_filter,omitempty"`
}

type searchResponse struct {
	ID         string       `json:"id"`
	Results    []searchItem `json:"results"`
	ServerTime *string      `json:"server_time"`
}

type searchItem struct {
	Title       string  `json:"title"`
	URL         string  `json:"url"`
	Snippet     string  `json:"snippet"`
	Date        *string `json:"date"`
	LastUpdated *string `json:"last_updated"`
}

// Search performs a Perplexity web search.
func (p *Provider) Search(ctx context.Context, q provider.SearchQuery) (provider.SearchOutput, error) {
	recency := perplexityRecency(q.TimeRange)
	afterDate, beforeDate := "", ""
	if recency == "" {
		afterDate = perplexityDate(q.FromDate)
		beforeDate = perplexityDate(q.ToDate)
	}
	payload := searchRequest{
		Query:                  truncateQuery(q.Query),
		MaxResults:             clampMaxResults(q.MaxResults),
		MaxTokensPerPage:       maxTokensPerPage,
		SearchType:             perplexitySearchType(q.SearchDepth),
		Country:                provider.CountryCode(q.Country),
		SearchDomainFilter:     domainFilter(q.IncludeDomains, q.ExcludeDomains),
		SearchRecencyFilter:    recency,
		SearchAfterDateFilter:  afterDate,
		SearchBeforeDateFilter: beforeDate,
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return provider.SearchOutput{}, fmt.Errorf("perplexity: encode request: %w", err)
	}
	var resp searchResponse
	err = provider.DoWithKeysOpts(ctx, p.Name(), p.client, p.keys, provider.DoOptions{
		TeamCooldown:      true,
		MaxAttempts:       searchMaxAttempts,
		Breaker:           p.breaker,
		DefaultCooldown:   time.Second,
		RateLimitTerminal: perplexityTerminalRateLimit,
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
		published := ""
		if item.Date != nil {
			published = *item.Date
		}
		if published == "" && item.LastUpdated != nil {
			published = *item.LastUpdated
		}
		results = append(results, provider.SearchResult{
			Title:     item.Title,
			URL:       item.URL,
			Snippet:   item.Snippet,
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

type extractRequest struct {
	URLs          []string `json:"urls"`
	Formats       []string `json:"formats"`
	MaxAgeSeconds *int     `json:"max_age_seconds,omitempty"`
	TimeoutMS     int      `json:"timeout_ms"`
}

type contextResponse struct {
	RequestID string          `json:"request_id"`
	Results   []contextResult `json:"results"`
}

type contextResult struct {
	URL      string          `json:"url"`
	Status   contextStatus   `json:"status"`
	Metadata contextMetadata `json:"metadata"`
	Markdown string          `json:"markdown"`
	HTML     string          `json:"html"`
}

type contextStatus struct {
	Type       string `json:"type"`
	StatusCode int    `json:"status_code"`
	Message    string `json:"message"`
}

type contextMetadata struct {
	SourceURL     string `json:"source_url"`
	Title         string `json:"title"`
	Description   string `json:"description"`
	Language      string `json:"language"`
	Author        string `json:"author"`
	PublishedDate string `json:"published_date"`
	Origin        string `json:"origin"`
}

// Extract fetches readable content for one URL from the Perplexity Context API.
func (p *Provider) Extract(ctx context.Context, q provider.ExtractQuery) (provider.ExtractResult, error) {
	maxChars := q.MaxChars
	if maxChars <= 0 {
		maxChars = defaultExtractMaxChars
	}
	var maxAge *int
	if q.ForceFresh {
		zero := 0
		maxAge = &zero
	}
	body, err := json.Marshal(extractRequest{
		URLs:          []string{q.URL},
		Formats:       perplexityExtractFormats(q.Formats),
		MaxAgeSeconds: maxAge,
		TimeoutMS:     perplexityExtractTimeoutMS(ctx),
	})
	if err != nil {
		return provider.ExtractResult{}, fmt.Errorf("perplexity: encode request: %w", err)
	}
	var resp contextResponse
	err = provider.DoWithKeysOpts(ctx, p.Name(), p.client, p.keys, provider.DoOptions{
		TeamCooldown:      true,
		MaxAttempts:       extractMaxAttempts,
		StopOnTimeout:     true,
		Breaker:           p.breaker,
		ForbiddenTerminal: true,
		DefaultCooldown:   time.Second,
		RateLimitTerminal: perplexityTerminalRateLimit,
	}, func(ctx context.Context, key string) (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.baseURL+"/v1/context", bytes.NewReader(body))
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
	chosen := selectContextResult(resp.Results, q.URL)
	if chosen == nil {
		return provider.ExtractResult{}, &provider.HTTPError{Provider: p.Name(), Body: "no results"}
	}
	statusType := strings.TrimSpace(chosen.Status.Type)
	if !strings.EqualFold(statusType, "ok") {
		message := statusType
		if detail := strings.TrimSpace(chosen.Status.Message); detail != "" {
			if message != "" {
				message += ": "
			}
			message += detail
		}
		if message == "" {
			message = "extract failed"
		}
		return provider.ExtractResult{}, &provider.HTTPError{Provider: p.Name(), Body: message}
	}
	content := chosen.Markdown
	if strings.TrimSpace(content) == "" {
		content = chosen.HTML
	}
	if strings.TrimSpace(content) == "" {
		return provider.ExtractResult{}, &provider.HTTPError{Provider: p.Name(), Body: "empty content"}
	}
	content, truncated := provider.Truncate(content, maxChars)
	var warnings []string
	if strings.EqualFold(strings.TrimSpace(chosen.Metadata.Origin), "cached") {
		warnings = append(warnings, "cached")
	}
	return provider.ExtractResult{
		URL:         q.URL,
		Title:       chosen.Metadata.Title,
		Description: chosen.Metadata.Description,
		Language:    chosen.Metadata.Language,
		Content:     content,
		Truncated:   truncated,
		Provider:    p.Name(),
		Warnings:    warnings,
	}, nil
}

func selectContextResult(results []contextResult, queryURL string) *contextResult {
	for i := range results {
		if results[i].URL == queryURL {
			return &results[i]
		}
	}
	if len(results) > 0 {
		return &results[0]
	}
	return nil
}

func perplexityExtractFormats(formats []string) []string {
	hasHTML := false
	for _, raw := range formats {
		if strings.EqualFold(strings.TrimSpace(raw), "html") {
			hasHTML = true
		}
	}
	out := []string{"markdown"}
	if hasHTML {
		out = append(out, "html")
	}
	return out
}

func perplexityExtractTimeoutMS(ctx context.Context) int {
	deadline, ok := ctx.Deadline()
	if !ok {
		return contextDefaultTimeoutMS
	}
	remaining := time.Until(deadline) - contextTimeoutMargin
	if remaining < time.Duration(contextMinTimeoutMS)*time.Millisecond {
		return contextMinTimeoutMS
	}
	if ms := remaining.Milliseconds(); ms < int64(contextDefaultTimeoutMS) {
		return int(ms)
	}
	return contextDefaultTimeoutMS
}

func clampMaxResults(n int) int {
	if n <= 0 {
		return defaultMaxResults
	}
	if n > maxResultsLimit {
		return maxResultsLimit
	}
	return n
}

func perplexitySearchType(depth string) string {
	switch strings.ToLower(strings.TrimSpace(depth)) {
	case "fast", "ultra-fast":
		return "fast"
	default:
		return ""
	}
}

func perplexityRecency(raw string) string {
	switch value := strings.ToLower(strings.TrimSpace(raw)); value {
	case "day", "week", "month", "year":
		return value
	default:
		return ""
	}
}

func perplexityDate(raw string) string {
	valid := provider.ValidDate(raw)
	if valid == "" {
		return ""
	}
	t, err := time.Parse("2006-01-02", valid)
	if err != nil {
		return ""
	}
	return t.Format("01/02/2006")
}

func cleanDomain(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	s = strings.TrimLeft(s, "-")
	lower := strings.ToLower(s)
	switch {
	case strings.HasPrefix(lower, "https://"):
		s = s[len("https://"):]
	case strings.HasPrefix(lower, "http://"):
		s = s[len("http://"):]
	}
	s = strings.TrimLeft(strings.TrimSpace(s), "-")
	if len(s) >= 4 && strings.EqualFold(s[:4], "www.") {
		s = s[4:]
	}
	return strings.TrimSpace(s)
}

func domainFilter(include, exclude []string) []string {
	if len(include) == 0 && len(exclude) == 0 {
		return nil
	}
	filter := make([]string, 0, min(maxDomainEntries, len(include)+len(exclude)))
	appendDomain := func(raw string, negate bool) {
		if len(filter) >= maxDomainEntries {
			return
		}
		domain := cleanDomain(raw)
		if domain == "" {
			return
		}
		entry := domain
		if negate {
			entry = "-" + domain
		}
		if len(entry) > maxDomainLength {
			return
		}
		filter = append(filter, entry)
	}
	for _, raw := range include {
		if len(filter) >= maxDomainEntries {
			break
		}
		appendDomain(raw, false)
	}
	for _, raw := range exclude {
		if len(filter) >= maxDomainEntries {
			break
		}
		appendDomain(raw, true)
	}
	if len(filter) == 0 {
		return nil
	}
	return filter
}

func truncateQuery(query string) string {
	if len(query) <= maxQueryBytes {
		return query
	}
	cut := maxQueryBytes
	for cut > 0 && !utf8.RuneStart(query[cut]) {
		cut--
	}
	return strings.TrimRight(query[:cut], " \t\r\n")
}

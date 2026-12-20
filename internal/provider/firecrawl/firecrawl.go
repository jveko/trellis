// Package firecrawl implements the Firecrawl search and extract provider.
package firecrawl

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/jveko/trellis/internal/health"
	"github.com/jveko/trellis/internal/keypool"
	"github.com/jveko/trellis/internal/provider"
)

const (
	// DefaultBaseURL is the production Firecrawl API endpoint.
	DefaultBaseURL = "https://api.firecrawl.dev"

	defaultMaxResults   = 10
	defaultSearchMaxAge = 172_800_000
	defaultMapResults   = 25
	maxMapResults       = 100
)

// Config configures a Firecrawl provider.
type Config struct {
	APIKeys       []string
	BaseURL       string
	Client        *http.Client
	ReenableAfter time.Duration
	Keys          *keypool.Pool
	Breaker       *health.CircuitBreaker
}

// Provider queries the Firecrawl search, research, and scrape APIs.
type Provider struct {
	baseURL string
	client  *http.Client
	keys    *keypool.Pool
	breaker *health.CircuitBreaker
}

// New builds a Firecrawl provider from cfg.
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
func (p *Provider) Name() string { return "firecrawl" }

// Capabilities reports the provider's supported product capabilities.
func (p *Provider) Capabilities() provider.Capabilities {
	return provider.Capabilities{provider.CapSearch, provider.CapExtract}
}

// AvailableKeys reports how many API keys are currently ready.
func (p *Provider) AvailableKeys() int { return p.keys.Available() }

// CircuitState reports the current circuit breaker state.
func (p *Provider) CircuitState() string { return p.breaker.State() }

type scrapeOptions struct {
	Formats          []string `json:"formats"`
	OnlyMainContent  bool     `json:"onlyMainContent"`
	OnlyCleanContent bool     `json:"onlyCleanContent"`
	MaxAge           int64    `json:"maxAge"`
	StoreInCache     bool     `json:"storeInCache"`
	Proxy            string   `json:"proxy"`
}

func firecrawlTerminalRateLimit(status int, body []byte) bool {
	if status != http.StatusTooManyRequests {
		return false
	}
	lower := strings.ToLower(string(body))
	return strings.Contains(lower, "index_daily_limit") || strings.Contains(lower, "daily research index limit")
}

type searchRequest struct {
	Query          string         `json:"query"`
	Limit          int            `json:"limit"`
	Sources        []string       `json:"sources"`
	Categories     []string       `json:"categories,omitempty"`
	IncludeDomains []string       `json:"includeDomains,omitempty"`
	ExcludeDomains []string       `json:"excludeDomains,omitempty"`
	TBS            string         `json:"tbs,omitempty"`
	Country        string         `json:"country,omitempty"`
	ScrapeOptions  *scrapeOptions `json:"scrapeOptions,omitempty"`
}

type webResult struct {
	Title       string `json:"title"`
	URL         string `json:"url"`
	Description string `json:"description"`
	Markdown    string `json:"markdown"`
}

type newsResult struct {
	Title       string `json:"title"`
	URL         string `json:"url"`
	Description string `json:"description"`
	Snippet     string `json:"snippet"`
	Date        string `json:"date"`
	Markdown    string `json:"markdown"`
}

type searchResponse struct {
	Success *bool  `json:"success"`
	Error   string `json:"error"`
	Data    struct {
		Web  []webResult  `json:"web"`
		News []newsResult `json:"news"`
	} `json:"data"`
}

// Search performs a Firecrawl web search using official domain/category fields.
func (p *Provider) Search(ctx context.Context, q provider.SearchQuery) (provider.SearchOutput, error) {
	maxResults := q.MaxResults
	if maxResults <= 0 {
		maxResults = defaultMaxResults
	}
	tbs := resolveTBS(q)
	sources := q.FirecrawlSources
	if len(sources) == 0 {
		sources = []string{"web"}
	}
	query, _ := provider.Truncate(q.Query, 500)
	reqBody := searchRequest{
		Query:          query,
		Limit:          maxResults,
		Sources:        sources,
		Categories:     q.FirecrawlCategories,
		IncludeDomains: q.IncludeDomains,
		ExcludeDomains: q.ExcludeDomains,
		TBS:            tbs,
		Country:        provider.CountryCode(q.Country),
	}
	if q.IncludeContent {
		maxAge := int64(defaultSearchMaxAge)
		if q.ForceFresh {
			maxAge = 0
		}
		reqBody.ScrapeOptions = &scrapeOptions{
			Formats:          []string{"markdown"},
			OnlyMainContent:  true,
			OnlyCleanContent: true,
			MaxAge:           maxAge,
			StoreInCache:     !q.ForceFresh,
			Proxy:            "auto",
		}
	}
	body, err := json.Marshal(reqBody)
	if err != nil {
		return provider.SearchOutput{}, fmt.Errorf("firecrawl: encode request: %w", err)
	}
	var resp searchResponse
	err = provider.DoWithKeysOpts(ctx, p.Name(), p.client, p.keys, provider.DoOptions{
		TeamCooldown:      true,
		MaxAttempts:       3,
		Breaker:           p.breaker,
		ForbiddenTerminal: true,
		DefaultCooldown:   2 * time.Second,
		RateLimitTerminal: firecrawlTerminalRateLimit,
	}, func(ctx context.Context, key string) (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.baseURL+"/v2/search", bytes.NewReader(body))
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
	if resp.Error != "" || (resp.Success != nil && !*resp.Success) {
		return provider.SearchOutput{}, &provider.HTTPError{Provider: p.Name(), Body: firstNonEmpty(resp.Error, "request unsuccessful")}
	}

	results := make([]provider.SearchResult, 0, len(resp.Data.Web)+len(resp.Data.News))
	for _, item := range resp.Data.Web {
		result := provider.SearchResult{
			Title:    item.Title,
			URL:      item.URL,
			Snippet:  firstNonEmpty(item.Description, item.Markdown),
			Provider: p.Name(),
			Source:   "web",
		}
		if q.IncludeContent {
			result.Content = item.Markdown
		}
		results = append(results, result)
	}
	for _, item := range resp.Data.News {
		result := provider.SearchResult{
			Title:     item.Title,
			URL:       item.URL,
			Snippet:   firstNonEmpty(item.Snippet, item.Description, item.Markdown),
			Published: item.Date,
			Provider:  p.Name(),
			Source:    "web",
		}
		if q.IncludeContent {
			result.Content = item.Markdown
		}
		results = append(results, result)
	}
	citations := make([]provider.Citation, 0, len(results))
	for _, item := range results {
		if item.URL != "" {
			citations = append(citations, provider.Citation{Title: item.Title, URL: item.URL})
		}
	}
	return provider.SearchOutput{Results: results, Citations: citations}, nil
}

type scrapeRequest struct {
	URL              string `json:"url"`
	Formats          []any  `json:"formats"`
	OnlyMainContent  bool   `json:"onlyMainContent"`
	OnlyCleanContent bool   `json:"onlyCleanContent"`
	MaxAge           int64  `json:"maxAge"`
	StoreInCache     bool   `json:"storeInCache"`
	Proxy            string `json:"proxy"`
}

type jsonFormat struct {
	Type   string         `json:"type"`
	Schema jsontext.Value `json:"schema,omitempty"`
	Prompt string         `json:"prompt,omitempty"`
}

type scrapeResponse struct {
	Success *bool  `json:"success"`
	Error   string `json:"error"`
	Data    struct {
		Markdown string         `json:"markdown"`
		JSON     jsontext.Value `json:"json"`
		Extract  jsontext.Value `json:"extract"`
		Metadata struct {
			Title       string `json:"title"`
			Description string `json:"description"`
			Language    string `json:"language"`
			SourceURL   string `json:"sourceURL"`
			URL         string `json:"url"`
		} `json:"metadata"`
	} `json:"data"`
}

func hasJSONFormat(formats []string) bool {
	for _, format := range formats {
		if strings.EqualFold(strings.TrimSpace(format), "json") {
			return true
		}
	}
	return false
}

func buildFirecrawlFormats(formats []string, schema jsontext.Value, prompt string) []any {
	wantJSON := len(schema) > 0 || strings.TrimSpace(prompt) != "" || hasJSONFormat(formats)
	out := make([]string, 0, len(formats)+1)
	seen := make(map[string]struct{}, len(formats)+1)
	add := func(format string) {
		format = strings.ToLower(strings.TrimSpace(format))
		if format == "" || format == "json" {
			return
		}
		if format == "text" || format == "md" {
			format = "markdown"
		}
		if _, dup := seen[format]; dup {
			return
		}
		seen[format] = struct{}{}
		out = append(out, format)
	}
	for _, format := range formats {
		add(format)
	}
	if len(out) == 0 {
		if !wantJSON {
			out = append(out, "markdown")
		}
	} else if _, ok := seen["markdown"]; !ok {
		add("markdown")
	}
	result := make([]any, 0, len(out)+1)
	for _, format := range out {
		result = append(result, format)
	}
	if wantJSON {
		result = append(result, jsonFormat{
			Type:   "json",
			Schema: schema,
			Prompt: strings.TrimSpace(prompt),
		})
	}
	return result
}

// Extract scrapes readable content for one URL with Firecrawl.
func (p *Provider) Extract(ctx context.Context, q provider.ExtractQuery) (provider.ExtractResult, error) {
	formats := buildFirecrawlFormats(q.Formats, q.Schema, q.Prompt)
	maxAge := int64(defaultSearchMaxAge)
	if q.ForceFresh {
		maxAge = 0
	}
	body, err := json.Marshal(scrapeRequest{
		URL:              q.URL,
		Formats:          formats,
		OnlyMainContent:  q.OnlyMainContent,
		OnlyCleanContent: q.OnlyMainContent,
		MaxAge:           maxAge,
		StoreInCache:     !q.ForceFresh,
		Proxy:            "auto",
	})
	if err != nil {
		return provider.ExtractResult{}, fmt.Errorf("firecrawl: encode request: %w", err)
	}
	var resp scrapeResponse
	err = provider.DoWithKeysOpts(ctx, p.Name(), p.client, p.keys, provider.DoOptions{
		TeamCooldown:      true,
		MaxAttempts:       2,
		StopOnTimeout:     true,
		Breaker:           p.breaker,
		ForbiddenTerminal: true,
		DefaultCooldown:   2 * time.Second,
	}, func(ctx context.Context, key string) (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.baseURL+"/v2/scrape", bytes.NewReader(body))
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
	if resp.Error != "" || (resp.Success != nil && !*resp.Success) {
		return provider.ExtractResult{}, &provider.HTTPError{Provider: p.Name(), Body: firstNonEmpty(resp.Error, "request unsuccessful")}
	}

	var rawJSON jsontext.Value
	switch {
	case truthyJSON(resp.Data.JSON):
		rawJSON = append(jsontext.Value(nil), resp.Data.JSON...)
	case truthyJSON(resp.Data.Extract):
		rawJSON = append(jsontext.Value(nil), resp.Data.Extract...)
	}
	content := resp.Data.Markdown
	contentFromJSON := false
	if strings.TrimSpace(content) == "" && len(rawJSON) > 0 {
		compact := append(jsontext.Value(nil), rawJSON...)
		if err := compact.Compact(); err == nil {
			content = string(compact)
			contentFromJSON = true
		}
	}
	if strings.TrimSpace(content) == "" {
		return provider.ExtractResult{}, &provider.HTTPError{Provider: p.Name(), Body: "empty content"}
	}
	truncated := false
	if !contentFromJSON && q.MaxChars > 0 {
		content, truncated = provider.Truncate(content, q.MaxChars)
	}
	resultURL := firstNonEmpty(resp.Data.Metadata.SourceURL, resp.Data.Metadata.URL, q.URL)
	return provider.ExtractResult{
		URL:         resultURL,
		Title:       resp.Data.Metadata.Title,
		Description: resp.Data.Metadata.Description,
		Language:    resp.Data.Metadata.Language,
		Content:     content,
		JSON:        rawJSON,
		Truncated:   truncated,
		Provider:    p.Name(),
	}, nil
}

type mapRequest struct {
	URL               string `json:"url"`
	Search            string `json:"search,omitempty"`
	Limit             int    `json:"limit"`
	IncludeSubdomains bool   `json:"includeSubdomains,omitzero"`
	IgnoreCache       bool   `json:"ignoreCache,omitzero"`
}

type mapLink struct {
	URL         string `json:"url"`
	Title       string `json:"title"`
	Description string `json:"description"`
}

type mapResponse struct {
	Success *bool          `json:"success"`
	Error   string         `json:"error"`
	Data    jsontext.Value `json:"data"`
	Links   []mapLink      `json:"links"`
}

func decodeFirecrawlMapLinks(resp mapResponse) ([]mapLink, error) {
	if len(resp.Data) > 0 {
		switch resp.Data.Kind() {
		case jsontext.KindBeginObject:
			var payload struct {
				Links []mapLink `json:"links"`
			}
			if err := json.Unmarshal(resp.Data, &payload); err != nil {
				return nil, err
			}
			if len(payload.Links) > 0 {
				return payload.Links, nil
			}
		case jsontext.KindBeginArray:
			var links []mapLink
			if err := json.Unmarshal(resp.Data, &links); err != nil {
				return nil, err
			}
			if len(links) > 0 {
				return links, nil
			}
		}
	}
	return resp.Links, nil
}

// Map discovers URLs for a site with Firecrawl.
func (p *Provider) Map(ctx context.Context, q provider.MapQuery) ([]provider.MapResult, error) {
	limit := q.MaxResults
	if limit <= 0 {
		limit = defaultMapResults
	}
	if limit > maxMapResults {
		limit = maxMapResults
	}
	reqBody := mapRequest{
		URL:               q.URL,
		Search:            q.Query,
		Limit:             limit,
		IncludeSubdomains: q.IncludeSubdomains,
		IgnoreCache:       q.ForceFresh,
	}
	body, err := json.Marshal(reqBody)
	if err != nil {
		return nil, fmt.Errorf("firecrawl: encode request: %w", err)
	}
	var resp mapResponse
	err = provider.DoWithKeysOpts(ctx, p.Name(), p.client, p.keys, provider.DoOptions{
		TeamCooldown:      true,
		MaxAttempts:       3,
		Breaker:           p.breaker,
		ForbiddenTerminal: true,
		DefaultCooldown:   2 * time.Second,
		RateLimitTerminal: firecrawlTerminalRateLimit,
	}, func(ctx context.Context, key string) (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.baseURL+"/v2/map", bytes.NewReader(body))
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
	if resp.Error != "" || (resp.Success != nil && !*resp.Success) {
		return nil, &provider.HTTPError{Provider: p.Name(), Body: firstNonEmpty(resp.Error, "request unsuccessful")}
	}
	links, err := decodeFirecrawlMapLinks(resp)
	if err != nil {
		return nil, fmt.Errorf("firecrawl: decode map response: %w", err)
	}
	results := make([]provider.MapResult, 0, min(len(links), limit))
	for _, link := range links {
		if len(results) >= limit {
			break
		}
		if strings.TrimSpace(link.URL) == "" {
			continue
		}
		results = append(results, provider.MapResult{
			URL:         link.URL,
			Title:       link.Title,
			Description: link.Description,
		})
	}
	return results, nil
}

func resolveTBS(q provider.SearchQuery) string {
	switch strings.ToLower(strings.TrimSpace(q.TimeRange)) {
	case "day":
		return "qdr:d"
	case "week":
		return "qdr:w"
	case "month":
		return "qdr:m"
	case "year":
		return "qdr:y"
	}
	minDate := toTBSDate(q.FromDate)
	maxDate := toTBSDate(q.ToDate)
	if minDate == "" && maxDate == "" {
		return ""
	}
	parts := make([]string, 0, 3)
	parts = append(parts, "cdr:1")
	if minDate != "" {
		parts = append(parts, "cd_min:"+minDate)
	}
	if maxDate != "" {
		parts = append(parts, "cd_max:"+maxDate)
	}
	return strings.Join(parts, ",")
}

func toTBSDate(iso string) string {
	s := strings.TrimSpace(iso)
	if len(s) < 10 || s[4] != '-' || s[7] != '-' {
		return ""
	}
	year, monthPart, dayPart := s[:4], s[5:7], s[8:10]
	if !allDigits(year) || !allDigits(monthPart) || !allDigits(dayPart) {
		return ""
	}
	month, _ := strconv.Atoi(monthPart)
	day, _ := strconv.Atoi(dayPart)
	if month < 1 || month > 12 || day < 1 || day > 31 {
		return ""
	}
	return fmt.Sprintf("%d/%d/%s", month, day, year)
}

func allDigits(s string) bool {
	if len(s) == 0 {
		return false
	}
	for i := range len(s) {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}

func truthyJSON(v jsontext.Value) bool {
	switch v.Kind() {
	case jsontext.KindTrue, jsontext.KindBeginObject, jsontext.KindBeginArray:
		return true
	case jsontext.KindString:
		var s string
		return json.Unmarshal(v, &s) == nil && s != ""
	case jsontext.KindNumber:
		var f float64
		return json.Unmarshal(v, &f) == nil && f != 0
	default:
		return false
	}
}

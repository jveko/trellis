// Package firecrawl implements the Firecrawl search and extract provider.
package firecrawl

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"log/slog"
	"net/http"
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
	Logger        *slog.Logger
}

// Provider queries the Firecrawl search, research, and scrape APIs.
type Provider struct {
	baseURL string
	client  *http.Client
	keys    *keypool.Pool
	breaker *health.CircuitBreaker
	logger  *slog.Logger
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
		logger:  cfg.Logger,
	}
}

// Name returns the provider name.
func (p *Provider) Name() string { return "firecrawl" }

// ReportsTargetStatus reports that Firecrawl scrape metadata rejects target
// HTTP error responses itself.
func (p *Provider) ReportsTargetStatus() bool { return true }

// Capabilities reports the provider's supported product capabilities.
func (p *Provider) Capabilities() provider.Capabilities {
	return provider.Capabilities{provider.CapSearch, provider.CapExtract, provider.CapMap}
}

// AvailableKeys reports how many API keys are currently ready.
func (p *Provider) AvailableKeys() int { return p.keys.Available() }

// CircuitState reports the current circuit breaker state.
func (p *Provider) CircuitState() string { return p.breaker.State() }

type scrapeOptions struct {
	Formats         []string `json:"formats"`
	OnlyMainContent bool     `json:"onlyMainContent"`
	MaxAge          int64    `json:"maxAge"`
	StoreInCache    bool     `json:"storeInCache"`
	Proxy           string   `json:"proxy"`
}

// firecrawlKeyQuota treats a 402 payment-required response as key-scoped
// credit exhaustion so the pool can rotate to another key.
func firecrawlKeyQuota(status int, _ []byte) bool {
	return status == http.StatusPaymentRequired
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
	Date           *dateRange     `json:"date,omitempty"`
	TBS            string         `json:"tbs,omitempty"`
	Country        string         `json:"country,omitempty"`
	ScrapeOptions  *scrapeOptions `json:"scrapeOptions,omitempty"`
}

// dateRange is Firecrawl's structured ISO date filter. It cannot be combined
// with tbs.
type dateRange struct {
	From string `json:"from,omitempty"`
	To   string `json:"to,omitempty"`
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
	tbs, date := resolveTimeFilter(q)
	sources := q.FirecrawlSources
	if len(sources) == 0 {
		sources = []string{"web"}
	}
	query, _ := provider.Truncate(q.Query, 500)
	includeDomains, excludeDomains := normalizeDomainFilters(q.IncludeDomains, q.ExcludeDomains)
	reqBody := searchRequest{
		Query:          query,
		Limit:          maxResults,
		Sources:        sources,
		Categories:     q.FirecrawlCategories,
		IncludeDomains: includeDomains,
		ExcludeDomains: excludeDomains,
		Date:           date,
		TBS:            tbs,
		Country:        provider.CountryCode(q.Country),
	}
	if q.IncludeContent {
		maxAge := int64(defaultSearchMaxAge)
		if q.ForceFresh {
			maxAge = 0
		}
		reqBody.ScrapeOptions = &scrapeOptions{
			Formats:         []string{"markdown"},
			OnlyMainContent: true,
			MaxAge:          maxAge,
			StoreInCache:    !q.ForceFresh,
			Proxy:           "auto",
		}
	}
	body, err := json.Marshal(reqBody)
	if err != nil {
		return provider.SearchOutput{}, fmt.Errorf("firecrawl: encode request: %w", err)
	}
	var (
		resp    searchResponse
		usedKey string
	)
	err = provider.DoWithKeysOpts(ctx, p.Name(), p.client, p.keys, provider.DoOptions{
		Logger:            p.logger,
		MaxAttempts:       3,
		Breaker:           p.breaker,
		ForbiddenTerminal: true,
		KeyQuota:          firecrawlKeyQuota,
		DefaultCooldown:   2 * time.Second,
		RateLimitTerminal: firecrawlTerminalRateLimit,
		ResponseError: func() *provider.HTTPError {
			return p.envelopeHTTPError(resp.Success, resp.Error, usedKey)
		},
	}, func(ctx context.Context, key string) (*http.Request, error) {
		usedKey = key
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
	results := make([]provider.SearchResult, 0, len(resp.Data.Web)+len(resp.Data.News))
	for _, item := range resp.Data.Web {
		url := validResultURL(item.URL)
		if url == "" {
			continue
		}
		result := provider.SearchResult{
			Title:    item.Title,
			URL:      url,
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
		url := validResultURL(item.URL)
		if url == "" {
			continue
		}
		result := provider.SearchResult{
			Title:     item.Title,
			URL:       url,
			Snippet:   firstNonEmpty(item.Snippet, item.Description, item.Markdown),
			Published: item.Date,
			Provider:  p.Name(),
			Source:    "news",
		}
		if q.IncludeContent {
			result.Content = item.Markdown
		}
		results = append(results, result)
	}
	citations := make([]provider.Citation, 0, len(results))
	for _, item := range results {
		citations = append(citations, provider.Citation{Title: item.Title, URL: item.URL})
	}
	return provider.SearchOutput{Results: results, Citations: citations}, nil
}

type scrapeRequest struct {
	URL             string `json:"url"`
	Formats         []any  `json:"formats"`
	OnlyMainContent bool   `json:"onlyMainContent"`
	MaxAge          int64  `json:"maxAge"`
	StoreInCache    bool   `json:"storeInCache"`
	Proxy           string `json:"proxy"`
}

// metadataText accepts a metadata field that is either a JSON string or an
// array of strings.
type metadataText string

func (m *metadataText) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || string(trimmed) == "null" {
		*m = ""
		return nil
	}
	var single string
	if err := json.Unmarshal(data, &single); err == nil {
		*m = metadataText(single)
		return nil
	}
	var list []string
	if err := json.Unmarshal(data, &list); err != nil {
		return err
	}
	parts := make([]string, 0, len(list))
	for _, item := range list {
		if item = strings.TrimSpace(item); item != "" {
			parts = append(parts, item)
		}
	}
	*m = metadataText(strings.Join(parts, ", "))
	return nil
}

type jsonFormat struct {
	Type   string         `json:"type"`
	Schema jsontext.Value `json:"schema,omitempty"`
	Prompt string         `json:"prompt,omitempty"`
}

type scrapeResponse struct {
	Success *bool  `json:"success"`
	Error   string `json:"error"`
	Warning string `json:"warning"`
	Data    struct {
		Markdown string         `json:"markdown"`
		JSON     jsontext.Value `json:"json"`
		Extract  jsontext.Value `json:"extract"`
		Warning  string         `json:"warning"`
		Metadata struct {
			Title       metadataText `json:"title"`
			Description metadataText `json:"description"`
			Language    metadataText `json:"language"`
			SourceURL   string       `json:"sourceURL"`
			URL         string       `json:"url"`
			StatusCode  int          `json:"statusCode"`
			Error       metadataText `json:"error"`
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

// firecrawlFormats is the set of documented scrape formats that can be sent as
// plain strings. Case is significant: Firecrawl accepts "rawHtml",
// "rawBase64", "phoneNumbers", and "changeTracking" but not their lowercase
// spellings.
var firecrawlFormats = map[string]struct{}{
	"markdown":       {},
	"summary":        {},
	"html":           {},
	"rawHtml":        {},
	"rawBase64":      {},
	"links":          {},
	"images":         {},
	"emails":         {},
	"phoneNumbers":   {},
	"screenshot":     {},
	"changeTracking": {},
	"branding":       {},
	"product":        {},
	"menu":           {},
	"audio":          {},
	"video":          {},
}

var firecrawlFormatAliases = map[string]string{
	"markdown": "markdown",
	"md":       "markdown",
	"text":     "markdown",
	"html":     "html",
}

func canonicalFirecrawlFormat(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	if _, ok := firecrawlFormats[trimmed]; ok {
		return trimmed
	}
	return firecrawlFormatAliases[strings.ToLower(trimmed)]
}

func buildFirecrawlFormats(formats []string, schema jsontext.Value, prompt string) []any {
	wantJSON := len(schema) > 0 || strings.TrimSpace(prompt) != "" || hasJSONFormat(formats)
	out := make([]string, 0, len(formats)+1)
	seen := make(map[string]struct{}, len(formats)+1)
	add := func(format string) {
		canonical := canonicalFirecrawlFormat(format)
		if canonical == "" {
			return
		}
		if _, dup := seen[canonical]; dup {
			return
		}
		seen[canonical] = struct{}{}
		out = append(out, canonical)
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
		URL:             q.URL,
		Formats:         formats,
		OnlyMainContent: q.OnlyMainContent,
		MaxAge:          maxAge,
		StoreInCache:    !q.ForceFresh,
		Proxy:           "auto",
	})
	if err != nil {
		return provider.ExtractResult{}, fmt.Errorf("firecrawl: encode request: %w", err)
	}
	var (
		resp    scrapeResponse
		usedKey string
	)
	err = provider.DoWithKeysOpts(ctx, p.Name(), p.client, p.keys, provider.DoOptions{
		Logger:            p.logger,
		MaxAttempts:       2,
		StopOnTimeout:     true,
		Breaker:           p.breaker,
		ForbiddenTerminal: true,
		KeyQuota:          firecrawlKeyQuota,
		DefaultCooldown:   2 * time.Second,
		RateLimitTerminal: firecrawlTerminalRateLimit,
		ResponseError: func() *provider.HTTPError {
			return p.envelopeHTTPError(resp.Success, resp.Error, usedKey)
		},
	}, func(ctx context.Context, key string) (*http.Request, error) {
		usedKey = key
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
	// Target-page errors are host-specific, not provider failures: keep them
	// neutral (status 0) instead of routing them through ResponseError, which
	// would affect provider breaker/key health accounting.
	targetErr := provider.RedactKey(scrapeTargetError(resp.Data.Metadata.StatusCode, string(resp.Data.Metadata.Error)), usedKey)
	if targetErr != "" && (resp.Data.Metadata.StatusCode >= 400 || strings.TrimSpace(content) == "") {
		return provider.ExtractResult{}, &provider.HTTPError{
			Provider:     p.Name(),
			Body:         targetErr,
			TargetStatus: resp.Data.Metadata.StatusCode,
		}
	}
	if strings.TrimSpace(content) == "" {
		return provider.ExtractResult{}, &provider.HTTPError{Provider: p.Name(), Body: "empty content"}
	}
	truncated := false
	if !contentFromJSON && q.MaxChars > 0 {
		content, truncated = provider.Truncate(content, q.MaxChars)
	}
	resultURL := firstNonEmpty(resp.Data.Metadata.URL, resp.Data.Metadata.SourceURL, q.URL)
	var warnings []string
	if warning := firstNonEmpty(strings.TrimSpace(resp.Data.Warning), strings.TrimSpace(resp.Warning)); warning != "" {
		warnings = []string{provider.RedactKey(warning, usedKey)}
	}
	return provider.ExtractResult{
		URL:         resultURL,
		Title:       string(resp.Data.Metadata.Title),
		Description: string(resp.Data.Metadata.Description),
		Language:    string(resp.Data.Metadata.Language),
		Content:     content,
		JSON:        rawJSON,
		Truncated:   truncated,
		Provider:    p.Name(),
		Warnings:    warnings,
	}, nil
}

type mapRequest struct {
	URL               string `json:"url"`
	Search            string `json:"search,omitempty"`
	Limit             int    `json:"limit"`
	IncludeSubdomains *bool  `json:"includeSubdomains,omitempty"`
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
	includeSubdomains := q.IncludeSubdomains
	reqBody := mapRequest{
		URL:               q.URL,
		Search:            q.Query,
		Limit:             limit,
		IncludeSubdomains: &includeSubdomains,
		IgnoreCache:       q.ForceFresh,
	}
	body, err := json.Marshal(reqBody)
	if err != nil {
		return nil, fmt.Errorf("firecrawl: encode request: %w", err)
	}
	var (
		resp    mapResponse
		usedKey string
	)
	err = provider.DoWithKeysOpts(ctx, p.Name(), p.client, p.keys, provider.DoOptions{
		Logger:            p.logger,
		MaxAttempts:       3,
		Breaker:           p.breaker,
		ForbiddenTerminal: true,
		KeyQuota:          firecrawlKeyQuota,
		DefaultCooldown:   2 * time.Second,
		RateLimitTerminal: firecrawlTerminalRateLimit,
		ResponseError: func() *provider.HTTPError {
			return p.envelopeHTTPError(resp.Success, resp.Error, usedKey)
		},
	}, func(ctx context.Context, key string) (*http.Request, error) {
		usedKey = key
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
	links, err := decodeFirecrawlMapLinks(resp)
	if err != nil {
		return nil, fmt.Errorf("firecrawl: decode map response: %w", err)
	}
	results := make([]provider.MapResult, 0, min(len(links), limit))
	for _, link := range links {
		if len(results) >= limit {
			break
		}
		url := validResultURL(link.URL)
		if url == "" {
			continue
		}
		results = append(results, provider.MapResult{
			URL:         url,
			Title:       link.Title,
			Description: link.Description,
		})
	}
	return results, nil
}

// envelopeHTTPError inspects a decoded 2xx Firecrawl envelope and returns a
// provider error for success:false/non-empty error responses so shared key and
// breaker success accounting is skipped. Credit-exhaustion envelopes map to
// HTTP 402 so callers classify them as terminal quota failures.
func (p *Provider) envelopeHTTPError(success *bool, errText, key string) *provider.HTTPError {
	if errText == "" && (success == nil || *success) {
		return nil
	}
	msg := provider.RedactKey(firstNonEmpty(strings.TrimSpace(errText), "request unsuccessful"), key)
	status := 0
	lower := strings.ToLower(msg)
	if strings.Contains(lower, "insufficient_credits") || strings.Contains(lower, "insufficient credits") {
		status = http.StatusPaymentRequired
	}
	return &provider.HTTPError{Provider: p.Name(), Status: status, Body: msg}
}

// resolveTimeFilter returns either a relative tbs range or a structured ISO
// date filter. Relative TimeRange values map to tbs qdr codes; custom
// FromDate/ToDate use the structured date field because one-sided custom
// ranges are not representable in tbs. The two fields cannot be combined.
func resolveTimeFilter(q provider.SearchQuery) (string, *dateRange) {
	switch strings.ToLower(strings.TrimSpace(q.TimeRange)) {
	case "day":
		return "qdr:d", nil
	case "week":
		return "qdr:w", nil
	case "month":
		return "qdr:m", nil
	case "year":
		return "qdr:y", nil
	}
	minDate, minOK := parseSearchDate(q.FromDate)
	maxDate, maxOK := parseSearchDate(q.ToDate)
	if !minOK && !maxOK {
		return "", nil
	}
	if minOK && maxOK && minDate.After(maxDate) {
		minDate, maxDate = maxDate, minDate
	}
	dates := &dateRange{}
	if minOK {
		dates.From = minDate.Format("2006-01-02")
	}
	if maxOK {
		dates.To = maxDate.Format("2006-01-02")
	}
	return "", dates
}

func parseSearchDate(iso string) (time.Time, bool) {
	s := strings.TrimSpace(iso)
	if len(s) < 10 {
		return time.Time{}, false
	}
	date, err := time.Parse("2006-01-02", s[:10])
	if err != nil {
		return time.Time{}, false
	}
	if len(s) == 10 {
		return date, true
	}
	for _, layout := range []string{
		"2006-01-02T15:04:05Z07:00",
		"2006-01-02T15:04:05",
		"2006-01-02T15:04Z07:00",
		"2006-01-02T15:04",
		"2006-01-02 15:04:05Z07:00",
		"2006-01-02 15:04",
	} {
		if _, err := time.Parse(layout, s); err == nil {
			return date, true
		}
	}
	return time.Time{}, false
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

// scrapeTargetError returns a failure message when Firecrawl scraped an error
// page instead of the target document. The target status code is the page
// Firecrawl fetched, distinct from the API request status.
func scrapeTargetError(statusCode int, errText string) string {
	errText = strings.TrimSpace(errText)
	switch {
	case statusCode >= 400 && errText != "":
		return fmt.Sprintf("target returned HTTP %d: %s", statusCode, errText)
	case statusCode >= 400:
		return fmt.Sprintf("target returned HTTP %d", statusCode)
	default:
		return errText
	}
}

func validResultURL(raw string) string {
	url := strings.TrimSpace(raw)
	if url == "" {
		return ""
	}
	if _, err := provider.ValidateURL(url); err != nil {
		return ""
	}
	return url
}

// normalizeDomainFilters converts include/exclude entries to lowercase
// hostnames per Firecrawl's hostname-only contract. Scheme, port, a bare
// trailing slash, and a leading "*." wildcard are stripped; entries with
// paths, queries, credentials, or invalid hostnames are dropped. Firecrawl
// rejects exact duplicates across the two lists, so overlapping domains are
// removed from include (exclude wins, matching Firecrawl's precedence).
func normalizeDomainFilters(include, exclude []string) ([]string, []string) {
	include = normalizeDomainList(include)
	exclude = normalizeDomainList(exclude)
	if len(include) == 0 || len(exclude) == 0 {
		return include, exclude
	}
	excluded := make(map[string]struct{}, len(exclude))
	for _, domain := range exclude {
		excluded[domain] = struct{}{}
	}
	filtered := include[:0]
	for _, domain := range include {
		if _, dup := excluded[domain]; dup {
			continue
		}
		filtered = append(filtered, domain)
	}
	if len(filtered) == 0 {
		return nil, exclude
	}
	return filtered, exclude
}

func normalizeDomainList(values []string) []string {
	if len(values) == 0 {
		return nil
	}
	out := make([]string, 0, len(values))
	seen := make(map[string]struct{}, len(values))
	for _, raw := range values {
		host := normalizeFirecrawlHostname(raw)
		if host == "" {
			continue
		}
		if _, dup := seen[host]; dup {
			continue
		}
		seen[host] = struct{}{}
		out = append(out, host)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func normalizeFirecrawlHostname(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if strings.HasPrefix(s, "//") {
		s = s[2:]
	} else if i := strings.Index(s, "://"); i > 0 {
		scheme := strings.ToLower(s[:i])
		if scheme != "http" && scheme != "https" {
			return ""
		}
		s = s[i+3:]
	}
	if i := strings.IndexAny(s, "/?#"); i >= 0 {
		if s[i:] != "/" {
			return ""
		}
		s = s[:i]
	}
	if strings.Contains(s, "@") {
		return ""
	}
	if i := strings.LastIndexByte(s, ':'); i >= 0 {
		if !allDigits(s[i+1:]) {
			return ""
		}
		s = s[:i]
	}
	s = strings.TrimPrefix(s, "*.")
	host := strings.ToLower(strings.TrimSuffix(s, "."))
	if !validFirecrawlHostname(host) {
		return ""
	}
	return host
}

func validFirecrawlHostname(host string) bool {
	if host == "" || len(host) > 253 {
		return false
	}
	for _, label := range strings.Split(host, ".") {
		if label == "" || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for i := range len(label) {
			c := label[i]
			if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' {
				return false
			}
		}
	}
	return true
}

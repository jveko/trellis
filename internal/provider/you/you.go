// Package you implements the You.com search and extract provider.
package you

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/jveko/trellis/internal/health"
	"github.com/jveko/trellis/internal/keypool"
	"github.com/jveko/trellis/internal/provider"
)

const (
	// DefaultBaseURL is the production You.com API endpoint.
	DefaultBaseURL      = "https://ydc-index.io"
	defaultMaxResults   = 10
	maxResultsLimit     = 100
	highlightsMaxCount  = 50
	defaultMaxChars     = 8000
	searchMaxAttempts   = 3
	extractMaxAttempts  = 2
	maxIncludeDomains   = 500
	maxExcludeDomains   = 5000
	terminalKeyCooldown = 60 * time.Second
	snippetContentLen   = 500
	highlightsTokens    = 8192
	// Open-ended freshness bounds used to synthesize a complete
	// YYYY-MM-DDtoYYYY-MM-DD range when only one date bound is supplied.
	youOpenStartDate = "1970-01-01"
	youOpenEndDate   = "2100-12-31"
)

// Config configures a You.com provider.
type Config struct {
	APIKeys       []string
	BaseURL       string
	Client        *http.Client
	ReenableAfter time.Duration
	Keys          *keypool.Pool
	Breaker       *health.CircuitBreaker
	Logger        *slog.Logger
}

// Provider queries the You.com search and extract APIs.
type Provider struct {
	baseURL string
	client  *http.Client
	keys    *keypool.Pool
	breaker *health.CircuitBreaker
	logger  *slog.Logger
}

// New builds a You.com provider from cfg.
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
func (p *Provider) Name() string { return "you" }

// Capabilities returns the product capabilities You.com supports.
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

// youKeyQuota treats a 402 payment-required response as key-scoped credit
// exhaustion so other keys in the pool can serve the request.
func youKeyQuota(status int, _ []byte) bool {
	return status == http.StatusPaymentRequired
}

func youTerminalRateLimit(status int, body []byte) bool {
	if status != http.StatusTooManyRequests {
		return false
	}
	return strings.Contains(strings.ToLower(string(body)), "spend_cap_exceeded")
}

func youTerminalCooldown(status int, body []byte) (team, key time.Duration) {
	if youTerminalRateLimit(status, body) {
		return 0, terminalKeyCooldown
	}
	return 0, 0
}

type fullPageOptions struct {
	ExtractionFormats []string `json:"extraction_formats"`
}

type highlightsOptions struct {
	TotalMaxTokens int `json:"total_max_tokens"`
}

type extractionOptions struct {
	ExtractionMode   string             `json:"extraction_mode"`
	ExtractionSource string             `json:"extraction_source,omitempty"`
	FullPage         *fullPageOptions   `json:"full_page,omitempty"`
	Highlights       *highlightsOptions `json:"highlights,omitempty"`
}

type searchRequest struct {
	Query           string            `json:"query"`
	Count           int               `json:"count"`
	Freshness       string            `json:"freshness,omitempty"`
	Country         string            `json:"country,omitempty"`
	IncludeDomains  []string          `json:"include_domains,omitempty"`
	ExcludeDomains  []string          `json:"exclude_domains,omitempty"`
	StrictOperators bool              `json:"strict_operators,omitzero"`
	Extraction      extractionOptions `json:"extraction"`
}

type searchResponse struct {
	Results searchResults `json:"results"`
}

type searchResults struct {
	Web []searchItem `json:"web"`
}

type searchItemContents struct {
	Markdown   string   `json:"markdown"`
	HTML       string   `json:"html"`
	Highlights []string `json:"highlights"`
}

type searchItem struct {
	URL         string             `json:"url"`
	Title       string             `json:"title"`
	Description string             `json:"description"`
	Snippets    []string           `json:"snippets"`
	Contents    searchItemContents `json:"contents"`
	PageAge     string             `json:"page_age"`
}

// youCountries is the set of country codes accepted by You.com search.
var youCountries = map[string]struct{}{
	"AR": {}, "AU": {}, "AT": {}, "BE": {}, "BR": {}, "CA": {}, "CL": {}, "DK": {},
	"FI": {}, "FR": {}, "DE": {}, "HK": {}, "IN": {}, "ID": {}, "IT": {}, "JP": {},
	"KR": {}, "MY": {}, "MX": {}, "NL": {}, "NZ": {}, "NO": {}, "CN": {}, "PL": {},
	"PT": {}, "PH": {}, "RU": {}, "SA": {}, "ZA": {}, "ES": {}, "SE": {}, "CH": {},
	"TW": {}, "TR": {}, "GB": {}, "US": {},
}

// Search performs a You.com web search.
func (p *Provider) Search(ctx context.Context, q provider.SearchQuery) (provider.SearchOutput, error) {
	payload := searchRequest{
		Query:           q.Query,
		Count:           youCount(q),
		Freshness:       youFreshness(q),
		Country:         youCountry(q.Country),
		StrictOperators: q.ExactMatch,
		Extraction:      youExtraction(q),
	}
	// You.com rejects include_domains combined with exclude_domains. Trim and
	// drop blanks/duplicates before choosing, then cap: a blank-only include
	// list must not suppress a valid exclude list, and when both are supplied
	// keep include_domains in the request (never downgrade include to boost)
	// while locally filtering out excluded domains so exclusions are not lost.
	include := normalizeDomainList(q.IncludeDomains)
	exclude := normalizeDomainList(q.ExcludeDomains)
	excludedDomains := normalizeExcludedDomains(capStrings(exclude, maxExcludeDomains))
	switch {
	case len(include) > 0:
		payload.IncludeDomains = capStrings(include, maxIncludeDomains)
	default:
		if len(exclude) > 0 {
			payload.ExcludeDomains = capStrings(exclude, maxExcludeDomains)
		}
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return provider.SearchOutput{}, fmt.Errorf("you: encode request: %w", err)
	}
	var resp searchResponse
	err = provider.DoWithKeysOpts(ctx, p.Name(), p.client, p.keys, provider.DoOptions{
		Logger:               p.logger,
		MaxAttempts:          searchMaxAttempts,
		Breaker:              p.breaker,
		RetryAfterUnixHeader: "X-RateLimit-Reset",
		DefaultCooldown:      time.Second,
		RateLimitTerminal:    youTerminalRateLimit,
		TerminalCooldown:     youTerminalCooldown,
		KeyQuota:             youKeyQuota,
	}, func(ctx context.Context, key string) (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.baseURL+"/v1/search", bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		req.Header.Set("X-API-Key", key)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json")
		return req, nil
	}, &resp)
	if err != nil {
		return provider.SearchOutput{}, err
	}
	results := make([]provider.SearchResult, 0, len(resp.Results.Web))
	citations := make([]provider.Citation, 0, len(resp.Results.Web))
	for _, item := range resp.Results.Web {
		if excludedURL(item.URL, excludedDomains) {
			continue
		}
		content := ""
		if q.IncludeContent {
			content = item.Contents.Markdown
		}
		snippet := strings.Join(item.Contents.Highlights, "\n\n")
		if snippet == "" {
			snippet = strings.Join(item.Snippets, " ... ")
		}
		if snippet == "" {
			snippet = item.Description
		}
		if snippet == "" && content != "" {
			snippet, _ = provider.Truncate(content, snippetContentLen)
		}
		results = append(results, provider.SearchResult{
			Title:     item.Title,
			URL:       item.URL,
			Snippet:   snippet,
			Content:   content,
			Published: normalizePageAge(item.PageAge),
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

// normalizePageAge canonicalizes You.com's ISO-8601 page_age timestamp to
// YYYY-MM-DD, falling back to a leading date and returning "" when unparseable.
func normalizePageAge(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t.Format("2006-01-02")
	}
	if len(s) >= 10 {
		if _, err := time.Parse("2006-01-02", s[:10]); err == nil {
			return s[:10]
		}
	}
	return ""
}

func youCount(q provider.SearchQuery) int {
	count := q.MaxResults
	if count <= 0 {
		count = defaultMaxResults
	}
	if count > maxResultsLimit {
		count = maxResultsLimit
	}
	if !q.IncludeContent && !q.ForceFresh && count > highlightsMaxCount {
		count = highlightsMaxCount
	}
	return count
}

func youFreshness(q provider.SearchQuery) string {
	switch timeRange := strings.ToLower(strings.TrimSpace(q.TimeRange)); timeRange {
	case "day", "week", "month", "year":
		return timeRange
	}
	from := provider.ValidDate(q.FromDate)
	to := provider.ValidDate(q.ToDate)
	if from == "" && to == "" {
		return ""
	}
	if from == "" {
		from = youOpenStartDate
	}
	if to == "" {
		to = youOpenEndDate
	}
	return from + "to" + to
}

func youCountry(raw string) string {
	code := provider.CountryCode(raw)
	if _, ok := youCountries[code]; !ok {
		return ""
	}
	return code
}

func youExtraction(q provider.SearchQuery) extractionOptions {
	// Highlights cannot select an extraction source, so ForceFresh switches to
	// full_page with fetch to guarantee live content even when the response
	// contents are discarded because IncludeContent is false.
	if q.IncludeContent || q.ForceFresh {
		source := "blend"
		if q.ForceFresh {
			source = "fetch"
		}
		return extractionOptions{
			ExtractionMode:   "full_page",
			ExtractionSource: source,
			FullPage: &fullPageOptions{
				ExtractionFormats: []string{"markdown"},
			},
		}
	}
	return extractionOptions{
		ExtractionMode: "highlights",
		Highlights: &highlightsOptions{
			TotalMaxTokens: highlightsTokens,
		},
	}
}

// normalizeDomainList trims entries, removes blanks, and dedupes while
// preserving input order.
func normalizeDomainList(values []string) []string {
	if len(values) == 0 {
		return nil
	}
	out := make([]string, 0, len(values))
	seen := make(map[string]struct{}, len(values))
	for _, raw := range values {
		domain := strings.TrimSpace(raw)
		if domain == "" {
			continue
		}
		if _, dup := seen[domain]; dup {
			continue
		}
		seen[domain] = struct{}{}
		out = append(out, domain)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func capStrings(values []string, limit int) []string {
	if len(values) > limit {
		return values[:limit]
	}
	return values
}

func normalizeExcludedDomains(values []string) map[string]struct{} {
	if len(values) == 0 {
		return nil
	}
	out := make(map[string]struct{}, len(values))
	for _, raw := range values {
		domain := strings.ToLower(strings.TrimSpace(raw))
		if strings.Contains(domain, "://") {
			if u, err := url.Parse(domain); err == nil {
				domain = u.Hostname()
			} else {
				continue
			}
		} else {
			domain = strings.TrimPrefix(domain, "*.")
			if i := strings.IndexAny(domain, "/?#"); i >= 0 {
				domain = domain[:i]
			}
			domain = strings.TrimPrefix(strings.TrimSpace(domain), "*.")
			if u, err := url.Parse("//" + domain); err == nil {
				domain = u.Hostname()
			}
		}
		domain = strings.TrimPrefix(strings.TrimSpace(domain), "*.")
		domain = strings.TrimSuffix(domain, ".")
		if domain == "" {
			continue
		}
		out[domain] = struct{}{}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func excludedURL(rawURL string, excluded map[string]struct{}) bool {
	if len(excluded) == 0 || strings.TrimSpace(rawURL) == "" {
		return false
	}
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return false
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	for host != "" {
		if _, ok := excluded[host]; ok {
			return true
		}
		if i := strings.IndexByte(host, '.'); i >= 0 {
			host = host[i+1:]
		} else {
			break
		}
	}
	return false
}

type extractRequest struct {
	URL              string          `json:"url"`
	FullPage         fullPageOptions `json:"full_page"`
	ExtractionSource string          `json:"extraction_source,omitempty"`
}

type extractResponse struct {
	URL      string `json:"url"`
	Title    string `json:"title"`
	Contents struct {
		FullPage struct {
			Markdown string `json:"markdown"`
			HTML     string `json:"html"`
		} `json:"full_page"`
	} `json:"contents"`
}

// Extract fetches readable content for one URL from You.com extract.
func (p *Provider) Extract(ctx context.Context, q provider.ExtractQuery) (provider.ExtractResult, error) {
	maxChars := q.MaxChars
	if maxChars <= 0 {
		maxChars = defaultMaxChars
	}
	formats := normalizeFormats(q.Formats)
	payload := extractRequest{
		URL: q.URL,
		FullPage: fullPageOptions{
			ExtractionFormats: formats,
		},
	}
	if q.ForceFresh {
		payload.ExtractionSource = "fetch"
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return provider.ExtractResult{}, fmt.Errorf("you: encode request: %w", err)
	}
	var (
		resp    extractResponse
		usedKey string
	)
	err = provider.DoWithKeysOpts(ctx, p.Name(), p.client, p.keys, provider.DoOptions{
		Logger:               p.logger,
		MaxAttempts:          extractMaxAttempts,
		StopOnTimeout:        true,
		Breaker:              p.breaker,
		RetryAfterUnixHeader: "X-RateLimit-Reset",
		DefaultCooldown:      time.Second,
		RateLimitTerminal:    youTerminalRateLimit,
		TerminalCooldown:     youTerminalCooldown,
		KeyQuota:             youKeyQuota,
	}, func(ctx context.Context, key string) (*http.Request, error) {
		usedKey = key
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.baseURL+"/v1/extract", bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		req.Header.Set("X-API-Key", key)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json")
		return req, nil
	}, &resp)
	if err != nil {
		return provider.ExtractResult{}, err
	}
	content := resp.Contents.FullPage.Markdown
	fallback := resp.Contents.FullPage.HTML
	if formats[0] == "html" {
		content, fallback = fallback, content
	}
	if strings.TrimSpace(content) == "" {
		content = fallback
	}
	if strings.TrimSpace(content) == "" {
		return provider.ExtractResult{}, &provider.HTTPError{Provider: p.Name(), Body: provider.RedactKey("empty content", usedKey)}
	}
	content, truncated := provider.Truncate(content, maxChars)
	resultURL := resp.URL
	if resultURL == "" {
		resultURL = q.URL
	}
	return provider.ExtractResult{
		URL:       resultURL,
		Title:     resp.Title,
		Content:   content,
		Truncated: truncated,
		Provider:  p.Name(),
	}, nil
}

func normalizeFormats(formats []string) []string {
	out := make([]string, 0, len(formats))
	seen := make(map[string]struct{}, len(formats))
	add := func(format string) {
		if _, dup := seen[format]; dup {
			return
		}
		seen[format] = struct{}{}
		out = append(out, format)
	}
	for _, raw := range formats {
		switch strings.ToLower(strings.TrimSpace(raw)) {
		case "":
			continue
		case "html":
			add("html")
		default:
			add("markdown")
		}
	}
	if len(out) == 0 {
		return []string{"markdown"}
	}
	return out
}

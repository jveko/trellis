// Package searxng implements search against a self-hosted SearXNG instance's
// JSON API.
package searxng

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/jveko/trellis/internal/health"
	"github.com/jveko/trellis/internal/provider"
)

const (
	// DefaultBaseURL is empty because SearXNG is self-hosted and must be
	// configured explicitly.
	DefaultBaseURL = ""

	defaultMaxResults = 10
	maxResultsLimit   = 20
	defaultMaxPages   = 2
	maxResponseBytes  = 8 << 20
	maxErrorBodyLen   = 240
	maxRetryAfter     = 10 * time.Minute
)

// Config configures a SearXNG provider.
type Config struct {
	BaseURL    string
	Username   string
	Password   string
	Categories []string
	Language   string
	SafeSearch int
	MaxPages   int
	Client     *http.Client
	Breaker    *health.CircuitBreaker
}

// Provider queries a SearXNG instance's JSON search endpoint.
type Provider struct {
	baseURL    string
	username   string
	password   string
	categories []string
	language   string
	safeSearch int
	maxPages   int
	client     *http.Client
	breaker    *health.CircuitBreaker
}

// New builds a SearXNG provider from cfg.
func New(cfg Config) *Provider {
	client := cfg.Client
	if client == nil {
		client = provider.NewHTTPClient()
	}
	breaker := cfg.Breaker
	if breaker == nil {
		breaker = health.NewCircuitBreaker()
	}
	categories := make([]string, 0, len(cfg.Categories))
	for _, category := range cfg.Categories {
		if category = strings.TrimSpace(category); category != "" {
			categories = append(categories, category)
		}
	}
	maxPages := cfg.MaxPages
	if maxPages <= 0 {
		maxPages = defaultMaxPages
	}
	return &Provider{
		baseURL:    strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/"),
		username:   cfg.Username,
		password:   cfg.Password,
		categories: categories,
		language:   strings.TrimSpace(cfg.Language),
		safeSearch: cfg.SafeSearch,
		maxPages:   maxPages,
		client:     client,
		breaker:    breaker,
	}
}

// Name returns the provider name.
func (p *Provider) Name() string { return "searxng" }

// Capabilities returns the product capabilities SearXNG supports.
func (p *Provider) Capabilities() provider.Capabilities {
	return provider.Capabilities{provider.CapSearch}
}

// AvailableKeys reports zero because SearXNG needs no API keys.
func (p *Provider) AvailableKeys() int { return 0 }

// CircuitState returns the provider's circuit breaker state.
func (p *Provider) CircuitState() string { return p.breaker.State() }

type searchResponse struct {
	Results []searchItem   `json:"results"`
	Answers []searchAnswer `json:"answers"`
}

type searchItem struct {
	Template      string   `json:"template"`
	Title         string   `json:"title"`
	Content       string   `json:"content"`
	URL           string   `json:"url"`
	Engine        string   `json:"engine"`
	Engines       []string `json:"engines"`
	PublishedDate string   `json:"publishedDate"`
	PubDate       string   `json:"pubdate"`
	Score         float64  `json:"score"`
}

type searchAnswer struct {
	Answer string `json:"answer"`
}

type errorResponse struct {
	Error string `json:"error"`
}

func (p *Provider) categoriesParam(q provider.SearchQuery) string {
	if strings.EqualFold(strings.TrimSpace(q.Mode), "news") || hasSource(q.Sources, "news") {
		return "news"
	}
	if len(p.categories) > 0 {
		return strings.Join(p.categories, ",")
	}
	return "general"
}

func hasSource(sources []string, want string) bool {
	for _, source := range sources {
		if strings.EqualFold(strings.TrimSpace(source), want) {
			return true
		}
	}
	return false
}

func (p *Provider) queryValues(q provider.SearchQuery, page int) url.Values {
	values := url.Values{}
	values.Set("q", q.Query)
	values.Set("format", "json")
	values.Set("categories", p.categoriesParam(q))
	if p.language != "" {
		values.Set("language", p.language)
	}
	if p.safeSearch > 0 && p.safeSearch <= 2 {
		values.Set("safesearch", strconv.Itoa(p.safeSearch))
	}
	switch strings.ToLower(strings.TrimSpace(q.TimeRange)) {
	case "day", "week", "month", "year":
		values.Set("time_range", strings.ToLower(strings.TrimSpace(q.TimeRange)))
	}
	values.Set("pageno", strconv.Itoa(page))
	return values
}

// Search performs a SearXNG search across up to MaxPages result pages.
func (p *Provider) Search(ctx context.Context, q provider.SearchQuery) (provider.SearchOutput, error) {
	if p.baseURL == "" {
		return provider.SearchOutput{}, errors.New("searxng: base URL is not configured")
	}
	maxResults := q.MaxResults
	if maxResults <= 0 {
		maxResults = defaultMaxResults
	}
	if maxResults > maxResultsLimit {
		maxResults = maxResultsLimit
	}

	seen := make(map[string]struct{})
	results := make([]provider.SearchResult, 0, maxResults)
	var answer string

	for page := 1; page <= p.maxPages && len(results) < maxResults; page++ {
		resp, err := p.searchPage(ctx, q, page)
		if err != nil {
			return provider.SearchOutput{}, err
		}
		if q.IncludeAnswer && answer == "" {
			for _, item := range resp.Answers {
				if candidate := strings.TrimSpace(item.Answer); candidate != "" {
					answer = candidate
					break
				}
			}
		}
		if len(resp.Results) == 0 {
			break
		}
		for _, item := range resp.Results {
			if len(results) >= maxResults {
				break
			}
			if !usableItem(item) {
				continue
			}
			if _, duplicate := seen[item.URL]; duplicate {
				continue
			}
			seen[item.URL] = struct{}{}
			published := item.PublishedDate
			if published == "" {
				published = item.PubDate
			}
			results = append(results, provider.SearchResult{
				Title:     item.Title,
				URL:       item.URL,
				Snippet:   item.Content,
				Published: published,
				Score:     item.Score,
				Provider:  p.Name(),
				Source:    "web",
			})
		}
	}

	citations := make([]provider.Citation, 0, len(results))
	for _, result := range results {
		if result.URL == "" {
			continue
		}
		citations = append(citations, provider.Citation{
			Title: result.Title,
			URL:   result.URL,
		})
	}
	return provider.SearchOutput{
		Results:   results,
		Answer:    answer,
		Citations: citations,
	}, nil
}

func usableItem(item searchItem) bool {
	if strings.TrimSpace(item.Title) == "" || strings.TrimSpace(item.URL) == "" {
		return false
	}
	template := strings.ToLower(item.Template)
	for _, skip := range []string{"answer", "image", "video"} {
		if strings.Contains(template, skip) {
			return false
		}
	}
	return true
}

func (p *Provider) searchPage(ctx context.Context, q provider.SearchQuery, page int) (searchResponse, error) {
	release, slotErr := provider.AcquireSlot(ctx, p.Name())
	if slotErr != nil {
		return searchResponse{}, fmt.Errorf("searxng: %w", slotErr)
	}
	defer release()

	endpoint := p.baseURL + "/search?" + p.queryValues(q, page).Encode()
	if ok, retryAfter := p.breaker.Allow(); !ok {
		return searchResponse{}, &provider.HTTPError{
			Provider:   p.Name(),
			Status:     http.StatusServiceUnavailable,
			Body:       fmt.Sprintf("circuit open; retry after %ds", int(retryAfter.Seconds()+0.999)),
			Retryable:  true,
			RetryAfter: retryAfter,
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		p.breaker.ReleaseProbe()
		return searchResponse{}, fmt.Errorf("searxng: build request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	if p.username != "" || p.password != "" {
		req.SetBasicAuth(p.username, p.password)
	}
	resp, err := p.client.Do(req)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			p.breaker.ReleaseProbe()
			return searchResponse{}, fmt.Errorf("searxng: %w", ctxErr)
		}
		p.breaker.RecordOutcome(0, true)
		return searchResponse{}, fmt.Errorf("searxng: request failed: %w", err)
	}
	p.breaker.RecordOutcome(resp.StatusCode, false)
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return searchResponse{}, fmt.Errorf("searxng: read response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return searchResponse{}, p.httpError(resp, body)
	}
	var out searchResponse
	if err := json.Unmarshal(body, &out); err != nil {
		return searchResponse{}, fmt.Errorf("searxng: decode response: %w", err)
	}
	return out, nil
}

func (p *Provider) httpError(resp *http.Response, body []byte) *provider.HTTPError {
	status := resp.StatusCode
	message := errorBody(body)
	httpErr := &provider.HTTPError{
		Provider: p.Name(),
		Status:   status,
		Body:     message,
	}
	switch {
	case status == http.StatusTooManyRequests:
		httpErr.Retryable = true
		httpErr.RetryAfter = parseRetryAfter(resp.Header.Get("Retry-After"))
	case status == http.StatusRequestTimeout || status >= 500:
		httpErr.Retryable = true
	}
	return httpErr
}

func errorBody(body []byte) string {
	trimmed := strings.TrimSpace(string(body))
	if strings.HasPrefix(trimmed, "{") {
		var parsed errorResponse
		if err := json.Unmarshal([]byte(trimmed), &parsed); err == nil && strings.TrimSpace(parsed.Error) != "" {
			return truncate(compact(parsed.Error), maxErrorBodyLen)
		}
	}
	return truncate(snippetText(body), maxErrorBodyLen)
}

func compact(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func snippetText(body []byte) string {
	var b strings.Builder
	b.Grow(min(len(body), maxErrorBodyLen))
	prevSpace := false
	for _, r := range string(body) {
		if unicode.IsSpace(r) {
			if b.Len() > 0 {
				prevSpace = true
			}
			continue
		}
		if !unicode.IsPrint(r) {
			continue
		}
		if prevSpace {
			b.WriteByte(' ')
			prevSpace = false
		}
		b.WriteRune(r)
		if b.Len() >= maxErrorBodyLen {
			break
		}
	}
	return strings.TrimSpace(b.String())
}

func truncate(s string, maxLen int) string {
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen] + "..."
}

func parseRetryAfter(value string) time.Duration {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0
	}
	if seconds, err := strconv.Atoi(value); err == nil {
		if seconds <= 0 {
			return 0
		}
		return min(time.Duration(seconds)*time.Second, maxRetryAfter)
	}
	if t, err := http.ParseTime(value); err == nil {
		d := time.Until(t)
		if d <= 0 {
			return 0
		}
		return min(d, maxRetryAfter)
	}
	return 0
}

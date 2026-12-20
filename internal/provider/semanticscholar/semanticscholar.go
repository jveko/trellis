// Package semanticscholar implements the Semantic Scholar paper search
// provider.
package semanticscholar

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/jveko/trellis/internal/health"
	"github.com/jveko/trellis/internal/keypool"
	"github.com/jveko/trellis/internal/provider"
)

const (
	// DefaultBaseURL is the production Semantic Scholar API endpoint.
	DefaultBaseURL = "https://api.semanticscholar.org"

	defaultMaxResults = 10
	maxResultsLimit   = 100
	searchMaxAttempts = 3
	defaultCooldown   = time.Second
	maxResponseBytes  = 8 << 20
	maxErrorBodyLen   = 240

	searchFields = "title,url,abstract,publicationDate,year,authors,externalIds"
)

// Config configures a Semantic Scholar provider.
type Config struct {
	APIKeys       []string
	BaseURL       string
	Client        *http.Client
	ReenableAfter time.Duration
	Keys          *keypool.Pool
	Breaker       *health.CircuitBreaker
}

// Provider queries the Semantic Scholar Graph API.
type Provider struct {
	baseURL string
	client  *http.Client
	keys    *keypool.Pool
	breaker *health.CircuitBreaker
}

// New builds a Semantic Scholar provider from cfg.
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
func (p *Provider) Name() string { return "semantic_scholar" }

// Capabilities returns the product capabilities Semantic Scholar supports.
func (p *Provider) Capabilities() provider.Capabilities {
	return provider.Capabilities{provider.CapSearch}
}

// AvailableKeys reports how many API keys are currently ready.
func (p *Provider) AvailableKeys() int { return p.keys.Available() }

// CircuitState returns the provider's circuit breaker state.
func (p *Provider) CircuitState() string { return p.breaker.State() }

type searchResponse struct {
	Data []searchItem `json:"data"`
}

type searchItem struct {
	PaperID         string      `json:"paperId"`
	Title           string      `json:"title"`
	URL             string      `json:"url"`
	Abstract        string      `json:"abstract"`
	TLDR            tldr        `json:"tldr"`
	PublicationDate string      `json:"publicationDate"`
	Year            int         `json:"year"`
	Authors         []author    `json:"authors"`
	ExternalIDs     externalIDs `json:"externalIds"`
}

type tldr struct {
	Text string `json:"text"`
}

type author struct {
	Name string `json:"name"`
}

type externalIDs struct {
	DOI   string `json:"DOI"`
	ArXiv string `json:"ArXiv"`
}

func publicationDateFilter(fromRaw, toRaw string) string {
	from := provider.ValidDate(fromRaw)
	to := provider.ValidDate(toRaw)
	if from == "" && to == "" {
		return ""
	}
	return from + ":" + to
}

func (p *Provider) newRequest(ctx context.Context, endpoint, key string) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	if key != "" {
		req.Header.Set("x-api-key", key)
	}
	return req, nil
}

func (p *Provider) search(ctx context.Context, endpoint string, out *searchResponse) error {
	if p.keys.Len() > 0 {
		return provider.DoWithKeysOpts(ctx, p.Name(), p.client, p.keys, provider.DoOptions{
			MaxAttempts:     searchMaxAttempts,
			Breaker:         p.breaker,
			AuthFailure:     func(status int, _ []byte) bool { return status == http.StatusForbidden },
			DefaultCooldown: defaultCooldown,
		}, func(ctx context.Context, key string) (*http.Request, error) {
			return p.newRequest(ctx, endpoint, key)
		}, out)
	}
	return p.doKeyless(ctx, endpoint, out)
}

// doKeyless sends one unauthenticated request and accounts for its outcome
// directly with the circuit breaker. Rate limits and upstream failures are
// reported as retryable HTTP errors rather than retried here.
func (p *Provider) doKeyless(ctx context.Context, endpoint string, out *searchResponse) error {
	if ok, retryAfter := p.breaker.Allow(); !ok {
		return &provider.HTTPError{
			Provider:   p.Name(),
			Status:     http.StatusServiceUnavailable,
			Body:       fmt.Sprintf("circuit open; retry after %ds", int(retryAfter.Seconds()+0.999)),
			Retryable:  true,
			RetryAfter: retryAfter,
		}
	}
	req, err := p.newRequest(ctx, endpoint, "")
	if err != nil {
		p.breaker.ReleaseProbe()
		return fmt.Errorf("%s: build request: %w", p.Name(), err)
	}
	resp, err := p.client.Do(req)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			p.breaker.ReleaseProbe()
			return fmt.Errorf("%s: %w", p.Name(), ctxErr)
		}
		p.breaker.RecordOutcome(0, true)
		return fmt.Errorf("%s: request failed: %w", p.Name(), err)
	}
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	_ = resp.Body.Close()
	if readErr != nil {
		p.breaker.RecordOutcome(0, true)
		return fmt.Errorf("%s: read response: %w", p.Name(), readErr)
	}
	p.breaker.RecordOutcome(resp.StatusCode, false)
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		if err := json.Unmarshal(body, out); err != nil {
			return fmt.Errorf("%s: decode response: %w", p.Name(), err)
		}
		return nil
	}
	httpErr := &provider.HTTPError{
		Provider: p.Name(),
		Status:   resp.StatusCode,
		Body:     errorSnippet(body),
	}
	switch {
	case resp.StatusCode == http.StatusTooManyRequests:
		httpErr.Retryable = true
		httpErr.RetryAfter = defaultCooldown
	case resp.StatusCode >= 500:
		httpErr.Retryable = true
	}
	return httpErr
}

func errorSnippet(body []byte) string {
	s := strings.TrimSpace(string(body))
	if len(s) > maxErrorBodyLen {
		s = s[:maxErrorBodyLen] + "..."
	}
	return s
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}

func joinAuthors(authors []author) string {
	names := make([]string, 0, len(authors))
	for _, item := range authors {
		if name := strings.TrimSpace(item.Name); name != "" {
			names = append(names, name)
		}
	}
	return strings.Join(names, ", ")
}

func resultURL(item searchItem) string {
	if raw := strings.TrimSpace(item.URL); raw != "" {
		return raw
	}
	if doi := strings.TrimSpace(item.ExternalIDs.DOI); doi != "" {
		return "https://doi.org/" + doi
	}
	if paperID := strings.TrimSpace(item.PaperID); paperID != "" {
		return "https://www.semanticscholar.org/paper/" + url.PathEscape(paperID)
	}
	return ""
}

func resultPublished(item searchItem) string {
	if item.PublicationDate != "" {
		return item.PublicationDate
	}
	if item.Year > 0 {
		return strconv.Itoa(item.Year)
	}
	return ""
}

// Search performs a Semantic Scholar paper search.
func (p *Provider) Search(ctx context.Context, q provider.SearchQuery) (provider.SearchOutput, error) {
	limit := q.MaxResults
	if limit <= 0 {
		limit = defaultMaxResults
	}
	if limit > maxResultsLimit {
		limit = maxResultsLimit
	}

	values := url.Values{}
	values.Set("query", q.Query)
	values.Set("limit", strconv.Itoa(limit))
	values.Set("fields", searchFields)
	if window := publicationDateFilter(q.FromDate, q.ToDate); window != "" {
		values.Set("publicationDateOrYear", window)
	}
	endpoint := p.baseURL + "/graph/v1/paper/search?" + values.Encode()

	var resp searchResponse
	if err := p.search(ctx, endpoint, &resp); err != nil {
		return provider.SearchOutput{}, err
	}

	capHint := min(len(resp.Data), limit)
	results := make([]provider.SearchResult, 0, capHint)
	citations := make([]provider.Citation, 0, capHint)
	for _, item := range resp.Data {
		if len(results) >= limit {
			break
		}
		link := resultURL(item)
		title := item.Title
		results = append(results, provider.SearchResult{
			Title:     title,
			URL:       link,
			Snippet:   firstNonEmpty(item.Abstract, item.TLDR.Text),
			Published: resultPublished(item),
			Author:    joinAuthors(item.Authors),
			Provider:  p.Name(),
			Source:    "web",
		})
		if link != "" {
			citations = append(citations, provider.Citation{
				Title: title,
				URL:   link,
			})
		}
	}
	return provider.SearchOutput{
		Results:   results,
		Answer:    "",
		Citations: citations,
	}, nil
}

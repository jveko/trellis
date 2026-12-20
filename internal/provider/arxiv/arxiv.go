// Package arxiv implements paper search against the public arXiv Atom API.
package arxiv

import (
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/jveko/trellis/internal/health"
	"github.com/jveko/trellis/internal/provider"
)

const (
	// DefaultBaseURL is the production arXiv API host. Requests go to
	// DefaultBaseURL + "/api/query".
	DefaultBaseURL = "https://export.arxiv.org"

	defaultMaxResults  = 10
	maxResultsLimit    = 20
	maxResponseBytes   = 8 << 20
	maxErrorBodyLen    = 240
	maxRetryAfter      = 10 * time.Minute
	defaultMinInterval = 3 * time.Second
	userAgent          = "Trellis/1.0 (+https://github.com/jveko/trellis)"
)

// Config configures an arXiv provider. BaseURL may be either the API base
// ("https://export.arxiv.org") or the full query endpoint
// ("https://export.arxiv.org/api/query"); the provider appends "/api/query"
// unless the endpoint suffix is already present. MinInterval enforces arXiv's
// courtesy delay between requests and defaults to 3 seconds.
type Config struct {
	BaseURL     string
	Client      *http.Client
	Breaker     *health.CircuitBreaker
	MinInterval time.Duration
}

// Provider queries the public arXiv Atom API without API keys.
type Provider struct {
	baseURL     string
	client      *http.Client
	breaker     *health.CircuitBreaker
	minInterval time.Duration

	mu          sync.Mutex
	lastRequest time.Time
	turn        chan struct{}
}

// New builds an arXiv provider from cfg.
func New(cfg Config) *Provider {
	base := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	base = strings.TrimSuffix(base, "/api/query")
	if base == "" {
		base = DefaultBaseURL
	}
	client := cfg.Client
	if client == nil {
		client = provider.NewHTTPClient()
	}
	breaker := cfg.Breaker
	if breaker == nil {
		breaker = health.NewCircuitBreaker()
	}
	minInterval := cfg.MinInterval
	if minInterval <= 0 {
		minInterval = defaultMinInterval
	}
	return &Provider{
		baseURL:     base,
		client:      client,
		breaker:     breaker,
		minInterval: minInterval,
		turn:        make(chan struct{}, 1),
	}
}

// Name returns the provider name.
func (p *Provider) Name() string { return "arxiv" }

// Capabilities returns the product capabilities arXiv supports.
func (p *Provider) Capabilities() provider.Capabilities {
	return provider.Capabilities{provider.CapSearch}
}

// AvailableKeys reports zero because arXiv needs no API keys.
func (p *Provider) AvailableKeys() int { return 0 }

// CircuitState returns the provider's circuit breaker state.
func (p *Provider) CircuitState() string { return p.breaker.State() }

type atomFeed struct {
	TotalResults string      `xml:"totalResults"`
	Entries      []atomEntry `xml:"entry"`
}

type atomEntry struct {
	ID        string       `xml:"id"`
	Title     string       `xml:"title"`
	Published string       `xml:"published"`
	Updated   string       `xml:"updated"`
	Links     []atomLink   `xml:"link"`
	Summary   string       `xml:"summary"`
	Authors   []atomAuthor `xml:"author"`
	DOI       string       `xml:"doi"`
}

type atomLink struct {
	Href string `xml:"href,attr"`
	Rel  string `xml:"rel,attr"`
	Type string `xml:"type,attr"`
}

type atomAuthor struct {
	Name string `xml:"name"`
}

// Search queries arXiv and maps the Atom feed to provider results.
func (p *Provider) Search(ctx context.Context, q provider.SearchQuery) (provider.SearchOutput, error) {
	maxResults := q.MaxResults
	if maxResults <= 0 {
		maxResults = defaultMaxResults
	}
	if maxResults > maxResultsLimit {
		maxResults = maxResultsLimit
	}

	values := url.Values{}
	values.Set("search_query", "all:"+q.Query+dateClause(q))
	values.Set("start", "0")
	values.Set("max_results", strconv.Itoa(maxResults))
	values.Set("sortBy", "relevance")
	endpoint := p.baseURL + "/api/query?" + values.Encode()

	feed, err := p.fetch(ctx, endpoint)
	if err != nil {
		return provider.SearchOutput{}, err
	}
	return mapFeed(feed, maxResults), nil
}

func dateClause(q provider.SearchQuery) string {
	from := provider.ValidDate(q.FromDate)
	to := provider.ValidDate(q.ToDate)
	if from == "" && to == "" {
		return ""
	}
	if from == "" {
		from = "1970-01-01"
	}
	if to == "" {
		to = "2999-12-31"
	}
	return " AND submittedDate:[" + strings.ReplaceAll(from, "-", "") + "0000 TO " + strings.ReplaceAll(to, "-", "") + "2359]"
}

func (p *Provider) fetch(ctx context.Context, endpoint string) (atomFeed, error) {
	// arXiv asks clients to use one connection at a time and no more than one
	// request every three seconds. Serialize whole requests, then measure the
	// interval from the previous request's completion so upstream arrival
	// spacing cannot collapse under slow responses or retries.
	select {
	case p.turn <- struct{}{}:
		defer func() { <-p.turn }()
	case <-ctx.Done():
		return atomFeed{}, fmt.Errorf("arxiv: %w", ctx.Err())
	}
	if ok, retryAfter := p.breaker.Allow(); !ok {
		return atomFeed{}, &provider.HTTPError{
			Provider:   p.Name(),
			Status:     http.StatusServiceUnavailable,
			Body:       fmt.Sprintf("circuit open; retry after %ds", int(retryAfter.Seconds()+0.999)),
			Retryable:  true,
			RetryAfter: retryAfter,
		}
	}
	if err := p.waitTurn(ctx); err != nil {
		p.breaker.ReleaseProbe()
		return atomFeed{}, fmt.Errorf("arxiv: %w", err)
	}
	defer p.markRequestComplete()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		p.breaker.ReleaseProbe()
		return atomFeed{}, fmt.Errorf("arxiv: build request: %w", err)
	}
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Accept", "application/atom+xml, application/xml;q=0.9, */*;q=0.8")
	resp, err := p.client.Do(req)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			p.breaker.ReleaseProbe()
			return atomFeed{}, fmt.Errorf("arxiv: %w", ctxErr)
		}
		p.breaker.RecordOutcome(0, true)
		return atomFeed{}, fmt.Errorf("arxiv: request failed: %w", err)
	}
	p.breaker.RecordOutcome(resp.StatusCode, false)
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return atomFeed{}, fmt.Errorf("arxiv: read response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return atomFeed{}, p.httpError(resp, body)
	}
	var feed atomFeed
	if err := xml.Unmarshal(body, &feed); err != nil {
		return atomFeed{}, fmt.Errorf("arxiv: decode response: %w", err)
	}
	if len(feed.Entries) > 0 && isErrorEntryID(feed.Entries[0].ID) {
		msg := compact(feed.Entries[0].Summary)
		if msg == "" {
			msg = compact(feed.Entries[0].Title)
		}
		if msg == "" {
			msg = "invalid query"
		}
		return atomFeed{}, &provider.HTTPError{
			Provider:  p.Name(),
			Status:    http.StatusBadRequest,
			Body:      truncate(msg, maxErrorBodyLen),
			Retryable: false,
		}
	}
	return feed, nil
}

func (p *Provider) waitTurn(ctx context.Context) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	p.mu.Lock()
	last := p.lastRequest
	p.mu.Unlock()
	if last.IsZero() {
		return nil
	}
	wait := p.minInterval - time.Since(last)
	if wait <= 0 {
		return nil
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (p *Provider) markRequestComplete() {
	p.mu.Lock()
	p.lastRequest = time.Now()
	p.mu.Unlock()
}

func (p *Provider) httpError(resp *http.Response, body []byte) *provider.HTTPError {
	status := resp.StatusCode
	httpErr := &provider.HTTPError{
		Provider: p.Name(),
		Status:   status,
		Body:     truncate(errorBody(body), maxErrorBodyLen),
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

var versionSuffix = regexp.MustCompile(`v[0-9]+$`)

func mapFeed(feed atomFeed, maxResults int) provider.SearchOutput {
	results := make([]provider.SearchResult, 0, min(len(feed.Entries), maxResults))
	citations := make([]provider.Citation, 0, min(len(feed.Entries), maxResults))
	for _, entry := range feed.Entries {
		if len(results) >= maxResults {
			break
		}
		target := entry.URL()
		if target == "" {
			continue
		}
		title := compact(entry.Title)
		snippet := compact(entry.Summary)
		author := joinAuthors(entry.Authors)
		results = append(results, provider.SearchResult{
			Title:     title,
			URL:       target,
			Snippet:   snippet,
			Published: strings.TrimSpace(entry.Published),
			Author:    author,
			Provider:  "arxiv",
			Source:    "web",
		})
		citations = append(citations, provider.Citation{
			Title: title,
			URL:   target,
		})
	}
	return provider.SearchOutput{Results: results, Citations: citations}
}

func (e atomEntry) URL() string {
	raw := ""
	for _, link := range e.Links {
		if strings.EqualFold(strings.TrimSpace(link.Rel), "alternate") && strings.TrimSpace(link.Href) != "" {
			raw = link.Href
			break
		}
	}
	if raw == "" {
		raw = e.ID
	}
	return normalizeEntryURL(raw)
}

func normalizeEntryURL(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil {
		if strings.HasPrefix(raw, "http://") {
			return "https://" + strings.TrimPrefix(raw, "http://")
		}
		return raw
	}
	if strings.EqualFold(u.Scheme, "http") {
		u.Scheme = "https"
	}
	if strings.HasPrefix(u.Path, "/abs/") {
		u.Path = versionSuffix.ReplaceAllString(u.Path, "")
		u.RawPath = ""
	}
	return u.String()
}

func isErrorEntryID(id string) bool {
	id = strings.TrimSpace(id)
	return strings.HasPrefix(id, "https://arxiv.org/api/errors#") ||
		strings.HasPrefix(id, "http://arxiv.org/api/errors#")
}

func joinAuthors(authors []atomAuthor) string {
	names := make([]string, 0, len(authors))
	for _, author := range authors {
		if name := compact(author.Name); name != "" {
			names = append(names, name)
		}
	}
	return strings.Join(names, ", ")
}

func compact(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func errorBody(body []byte) string {
	return snippetText(body)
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

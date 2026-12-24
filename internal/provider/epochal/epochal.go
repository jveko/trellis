// Package epochal implements the Epochal live search and fetch provider.
package epochal

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"
	"unicode"

	"github.com/jveko/trellis/internal/health"
	"github.com/jveko/trellis/internal/keypool"
	"github.com/jveko/trellis/internal/provider"
)

const (
	// DefaultBaseURL is the production Epochal API endpoint.
	DefaultBaseURL     = "https://api.epochal.com"
	defaultMaxResults  = 10
	maxResultsLimit    = 20
	defaultMaxChars    = 8000
	maxFetchCharacters = 1_000_000
	searchMaxAttempts  = 3
	extractMaxAttempts = 2

	maxQueryRunes       = 1000
	maxDomainEntries    = 200
	maxDomainEntryChars = 2048
	maxIncludeTextRunes = 50_000
	maxSnippetRunes     = 300

	defaultCooldown  = 10 * time.Second
	keyQuotaCooldown = 60 * time.Second
	terminalCooldown = 5 * time.Minute
)

// Config configures an Epochal provider.
type Config struct {
	APIKeys       []string
	BaseURL       string
	Client        *http.Client
	ReenableAfter time.Duration
	Keys          *keypool.Pool
	Breaker       *health.CircuitBreaker
	Logger        *slog.Logger
}

// Provider queries the Epochal live search and fetch APIs.
type Provider struct {
	baseURL string
	client  *http.Client
	keys    *keypool.Pool
	breaker *health.CircuitBreaker
	logger  *slog.Logger
}

// New builds an Epochal provider from cfg.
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
func (p *Provider) Name() string { return "epochal" }

// ReportsTargetStatus reports that Epochal page errors reject target HTTP
// error responses itself.
func (p *Provider) ReportsTargetStatus() bool { return true }

// Capabilities returns the product capabilities Epochal supports.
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

type searchRequest struct {
	Query           string   `json:"query"`
	NumResults      int      `json:"num_results"`
	Domains         []string `json:"domains,omitempty"`
	ExcludeDomains  []string `json:"exclude_domains,omitempty"`
	Location        string   `json:"location,omitempty"`
	PublishedAfter  string   `json:"published_after,omitempty"`
	PublishedBefore string   `json:"published_before,omitempty"`
	Categories      []string `json:"categories,omitempty"`
	IncludeText     bool     `json:"include_text,omitempty"`
}

type searchResponse struct {
	RequestID string       `json:"request_id"`
	Results   []searchItem `json:"results"`
}

type searchItem struct {
	Title       string `json:"title"`
	URL         string `json:"url"`
	Snippet     string `json:"snippet"`
	Text        string `json:"text"`
	PublishedAt string `json:"published_at"`
	Domain      string `json:"domain"`
	Language    string `json:"language"`
}

// Search performs an Epochal live web search.
func (p *Provider) Search(ctx context.Context, q provider.SearchQuery) (provider.SearchOutput, error) {
	numResults := q.MaxResults
	if numResults <= 0 {
		numResults = defaultMaxResults
	}
	if numResults > maxResultsLimit {
		numResults = maxResultsLimit
	}
	query, _ := provider.Truncate(q.Query, maxQueryRunes)
	includeDomains, excludeDomains := normalizeEpochalDomains(q.IncludeDomains, q.ExcludeDomains)
	publishedAfter, publishedBefore := epochalPublishedBounds(q, time.Now().UTC())
	payload := searchRequest{
		Query:           query,
		NumResults:      numResults,
		Domains:         includeDomains,
		ExcludeDomains:  excludeDomains,
		Location:        provider.CountryCode(q.Country),
		PublishedAfter:  publishedAfter,
		PublishedBefore: publishedBefore,
		Categories:      epochalCategories(q.Mode, q.Intent),
		IncludeText:     q.IncludeContent,
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return provider.SearchOutput{}, fmt.Errorf("epochal: encode request: %w", err)
	}
	var resp searchResponse
	err = provider.DoWithKeysOpts(ctx, p.Name(), p.client, p.keys, provider.DoOptions{
		Logger:            p.logger,
		MaxAttempts:       searchMaxAttempts,
		Breaker:           p.breaker,
		ForbiddenTerminal: true,
		KeyQuota:          epochalKeyQuota,
		TerminalCooldown:  epochalTerminalCooldown,
		DefaultCooldown:   defaultCooldown,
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
		snippet := epochalSnippet(item.Snippet)
		content := ""
		if q.IncludeContent {
			content, _ = provider.Truncate(item.Text, maxIncludeTextRunes)
			if snippet == "" {
				snippet = epochalSnippet(content)
			}
		}
		results = append(results, provider.SearchResult{
			Title:     item.Title,
			URL:       item.URL,
			Snippet:   snippet,
			Content:   content,
			Published: item.PublishedAt,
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

func epochalCategories(mode, intent string) []string {
	if mode == "news" || intent == "news" || intent == "status" {
		return []string{"news"}
	}
	return nil
}

func epochalSnippet(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	snippet, _ := provider.Truncate(raw, maxSnippetRunes)
	return strings.TrimSpace(snippet)
}

func epochalParseTime(raw string, endOfDay bool) (time.Time, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}, false
	}
	if t, err := time.Parse(time.RFC3339, raw); err == nil {
		return t.UTC(), true
	}
	t, err := time.Parse("2006-01-02", raw)
	if err != nil {
		return time.Time{}, false
	}
	if endOfDay {
		t = t.Add(23*time.Hour + 59*time.Minute + 59*time.Second)
	}
	return t.UTC(), true
}

func epochalTimeRangeStart(timeRange string, now time.Time) (time.Time, bool) {
	switch strings.ToLower(strings.TrimSpace(timeRange)) {
	case "day":
		return now.Add(-24 * time.Hour), true
	case "week":
		return now.Add(-7 * 24 * time.Hour), true
	case "month":
		return epochalMonthsAgo(now, 1), true
	case "year":
		return epochalMonthsAgo(now, 12), true
	default:
		return time.Time{}, false
	}
}

// epochalMonthsAgo shifts now back by whole months, clamping the day to the
// target month's last day instead of letting time.AddDate overflow into the
// following month (Mar 31 - 1 month is Feb 28/29, not Mar 2/3).
func epochalMonthsAgo(now time.Time, months int) time.Time {
	target := time.Date(now.Year(), now.Month()-time.Month(months), 1,
		now.Hour(), now.Minute(), now.Second(), now.Nanosecond(), now.Location())
	day := now.Day()
	if last := target.AddDate(0, 1, -1).Day(); day > last {
		day = last
	}
	return time.Date(target.Year(), target.Month(), day,
		now.Hour(), now.Minute(), now.Second(), now.Nanosecond(), now.Location())
}

// epochalPublishedBounds resolves absolute dates before relative windows. A
// relative window gets the current time as its upper bound unless ToDate is
// set. Inverted absolute ranges are swapped; a relative lower bound that
// conflicts with an absolute ToDate is dropped so the absolute bound wins; an
// empty absolute range is dropped because Epochal requires published_before to
// be later than published_after.
func epochalPublishedBounds(q provider.SearchQuery, now time.Time) (string, string) {
	fromRaw := strings.TrimSpace(q.FromDate)
	toRaw := strings.TrimSpace(q.ToDate)
	after, afterOK := epochalParseTime(fromRaw, false)
	before, beforeOK := epochalParseTime(toRaw, true)
	relativeAfter := false
	if !afterOK {
		if start, ok := epochalTimeRangeStart(q.TimeRange, now); ok {
			after, afterOK = start, true
			relativeAfter = true
			if !beforeOK {
				before, beforeOK = now, true
			}
		}
	}
	if afterOK && beforeOK && after.After(before) {
		if relativeAfter {
			afterOK = false
		} else if swappedAfter, okAfter := epochalParseTime(toRaw, false); okAfter {
			if swappedBefore, okBefore := epochalParseTime(fromRaw, true); okBefore {
				after, before = swappedAfter, swappedBefore
			} else {
				after, before = before, after
			}
		} else {
			after, before = before, after
		}
	}
	if afterOK && beforeOK && !before.After(after) {
		if relativeAfter {
			afterOK = false
		} else {
			afterOK, beforeOK = false, false
		}
	}
	var afterStr, beforeStr string
	if afterOK {
		afterStr = after.UTC().Format(time.RFC3339)
	}
	if beforeOK {
		beforeStr = before.UTC().Format(time.RFC3339)
	}
	return afterStr, beforeStr
}

type epochalDomain struct {
	entry    string
	host     string
	path     string
	wildcard bool
}

func normalizeEpochalDomains(include, exclude []string) ([]string, []string) {
	inc := normalizeEpochalDomainList(include, false)
	exc := normalizeEpochalDomainList(exclude, true)
	if len(inc) > 0 && len(exc) > 0 {
		filtered := exc[:0]
		for _, entry := range exc {
			if epochalDomainOverlap(entry, inc) {
				continue
			}
			filtered = append(filtered, entry)
		}
		exc = filtered
	}
	inc, exc = capEpochalDomains(inc, exc)
	return epochalDomainStrings(inc), epochalDomainStrings(exc)
}

func normalizeEpochalDomainList(values []string, allowWildcard bool) []epochalDomain {
	if len(values) == 0 {
		return nil
	}
	out := make([]epochalDomain, 0, len(values))
	seen := make(map[string]struct{}, len(values))
	for _, raw := range values {
		entry, ok := parseEpochalDomain(raw, allowWildcard)
		if !ok {
			continue
		}
		if _, dup := seen[entry.entry]; dup {
			continue
		}
		seen[entry.entry] = struct{}{}
		out = append(out, entry)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func parseEpochalDomain(raw string, allowWildcard bool) (epochalDomain, bool) {
	s := strings.TrimSpace(raw)
	if s == "" || len(s) > maxDomainEntryChars || hasEpochalDomainSpace(s) {
		return epochalDomain{}, false
	}
	if strings.HasPrefix(s, "//") {
		s = s[2:]
	} else if idx := strings.Index(s, "://"); idx >= 0 {
		scheme := strings.ToLower(s[:idx])
		if scheme != "http" && scheme != "https" {
			return epochalDomain{}, false
		}
		s = s[idx+3:]
	}
	if i := strings.IndexAny(s, "?#"); i >= 0 {
		s = s[:i]
	}
	if s == "" || strings.HasPrefix(s, "/") {
		return epochalDomain{}, false
	}
	host := s
	path := ""
	if idx := strings.IndexByte(s, '/'); idx >= 0 {
		host = s[:idx]
		path = strings.TrimRight(s[idx:], "/")
	}
	if host == "" || strings.Contains(host, "@") {
		return epochalDomain{}, false
	}
	if idx := strings.LastIndexByte(host, ':'); idx >= 0 {
		if !allASCIIDigits(host[idx+1:]) {
			return epochalDomain{}, false
		}
		host = host[:idx]
	}
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	if !validEpochalHost(host, allowWildcard) {
		return epochalDomain{}, false
	}
	entry := host + path
	if len(entry) > maxDomainEntryChars {
		return epochalDomain{}, false
	}
	return epochalDomain{
		entry:    entry,
		host:     host,
		path:     path,
		wildcard: strings.Contains(host, "*"),
	}, true
}

func hasEpochalDomainSpace(s string) bool {
	for _, r := range s {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return true
		}
	}
	return false
}

func allASCIIDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func validEpochalHost(host string, allowWildcard bool) bool {
	if host == "" || len(host) > maxDomainEntryChars || strings.Contains(host, "..") ||
		strings.HasPrefix(host, ".") || strings.HasSuffix(host, ".") ||
		strings.HasPrefix(host, "-") || strings.HasSuffix(host, "-") {
		return false
	}
	wildcards := 0
	other := 0
	for _, label := range strings.Split(host, ".") {
		if label == "" || len(label) > 63 || strings.HasPrefix(label, "-") || strings.HasSuffix(label, "-") {
			return false
		}
		for _, r := range label {
			switch {
			case r == '*':
				if !allowWildcard {
					return false
				}
				wildcards++
				if wildcards > 2 {
					return false
				}
			case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '-', r == '_':
				other++
			default:
				return false
			}
		}
	}
	if wildcards > 0 && other < 3 {
		return false
	}
	return other > 0
}

func epochalDomainOverlap(entry epochalDomain, includes []epochalDomain) bool {
	for _, inc := range includes {
		if entry.entry == inc.entry {
			return true
		}
		if entry.wildcard || inc.wildcard {
			var hostOverlap bool
			switch {
			case entry.wildcard && inc.wildcard:
				hostOverlap = epochalWildcardMatch(entry.host, inc.host) ||
					epochalWildcardMatch(inc.host, entry.host)
			case entry.wildcard:
				hostOverlap = epochalWildcardMatch(entry.host, inc.host)
			default:
				hostOverlap = epochalWildcardMatch(inc.host, entry.host)
			}
			if hostOverlap && epochalPathsOverlap(inc.path, entry.path) {
				return true
			}
			continue
		}
		if entry.host == inc.host && epochalPathsOverlap(inc.path, entry.path) {
			return true
		}
	}
	return false
}

func epochalPathsOverlap(a, b string) bool {
	return a == b || a == "" || b == "" ||
		strings.HasPrefix(a, b+"/") || strings.HasPrefix(b, a+"/")
}

func epochalWildcardMatch(pattern, value string) bool {
	parts := strings.Split(pattern, "*")
	if len(parts) == 1 {
		return pattern == value
	}
	if !strings.HasPrefix(value, parts[0]) {
		return false
	}
	value = value[len(parts[0]):]
	for _, part := range parts[1 : len(parts)-1] {
		idx := strings.Index(value, part)
		if idx < 0 {
			return false
		}
		value = value[idx+len(part):]
	}
	return strings.HasSuffix(value, parts[len(parts)-1])
}

func capEpochalDomains(include, exclude []epochalDomain) ([]epochalDomain, []epochalDomain) {
	if len(include)+len(exclude) <= maxDomainEntries {
		return include, exclude
	}
	incTake := min(len(include), maxDomainEntries/2)
	excTake := min(len(exclude), maxDomainEntries-incTake)
	remaining := maxDomainEntries - incTake - excTake
	if remaining > 0 && incTake < len(include) {
		extra := min(remaining, len(include)-incTake)
		incTake += extra
		remaining -= extra
	}
	if remaining > 0 && excTake < len(exclude) {
		excTake += min(remaining, len(exclude)-excTake)
	}
	return include[:incTake], exclude[:excTake]
}

func epochalDomainStrings(entries []epochalDomain) []string {
	if len(entries) == 0 {
		return nil
	}
	out := make([]string, len(entries))
	for i, entry := range entries {
		out[i] = entry.entry
	}
	return out
}

// epochalKeyQuota treats a 402 payment-required response as key-scoped credit
// exhaustion so other keys in the pool can serve the request.
func epochalKeyQuota(status int, _ []byte) bool {
	return status == http.StatusPaymentRequired
}

func epochalTerminalCooldown(status int, _ []byte) (team, key time.Duration) {
	switch status {
	case http.StatusPaymentRequired:
		return 0, keyQuotaCooldown
	case http.StatusForbidden:
		return terminalCooldown, 0
	default:
		return 0, 0
	}
}

type fetchRequest struct {
	URL           string `json:"url"`
	MaxCharacters int    `json:"max_characters"`
}

type fetchPageError struct {
	HTTPStatusCode *int   `json:"http_status_code"`
	Message        string `json:"message"`
}

type fetchResponse struct {
	RequestID   string          `json:"request_id"`
	Status      string          `json:"status"`
	PageError   *fetchPageError `json:"page_error"`
	URL         string          `json:"url"`
	FinalURL    string          `json:"final_url"`
	Title       string          `json:"title"`
	Description string          `json:"description"`
	Author      string          `json:"author"`
	PublishedAt string          `json:"published_at"`
	Language    string          `json:"language"`
	Source      string          `json:"source"`
	Content     string          `json:"content"`
	Truncated   bool            `json:"truncated"`
}

// Extract fetches readable content for one URL from the Epochal Fetch API.
func (p *Provider) Extract(ctx context.Context, q provider.ExtractQuery) (provider.ExtractResult, error) {
	maxChars := q.MaxChars
	if maxChars <= 0 {
		maxChars = defaultMaxChars
	}
	if maxChars > maxFetchCharacters {
		maxChars = maxFetchCharacters
	}
	body, err := json.Marshal(fetchRequest{
		URL:           q.URL,
		MaxCharacters: maxChars,
	})
	if err != nil {
		return provider.ExtractResult{}, fmt.Errorf("epochal: encode request: %w", err)
	}
	cacheControl := "max-age=0"
	if q.ForceFresh {
		cacheControl = "no-store, stale-if-error=0"
	}
	var resp fetchResponse
	var activeKey string
	err = provider.DoWithKeysOpts(ctx, p.Name(), p.client, p.keys, provider.DoOptions{
		Logger:            p.logger,
		MaxAttempts:       extractMaxAttempts,
		StopOnTimeout:     true,
		Breaker:           p.breaker,
		ForbiddenTerminal: true,
		KeyQuota:          epochalKeyQuota,
		TerminalCooldown:  epochalTerminalCooldown,
		DefaultCooldown:   defaultCooldown,
		ResponseError: func() *provider.HTTPError {
			return p.fetchEnvelopeHTTPError(resp, activeKey)
		},
	}, func(ctx context.Context, key string) (*http.Request, error) {
		activeKey = key
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.baseURL+"/v1/fetch", bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		req.Header.Set("x-api-key", key)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json")
		req.Header.Set("Cache-Control", cacheControl)
		return req, nil
	}, &resp)
	if err != nil {
		return provider.ExtractResult{}, err
	}
	if strings.TrimSpace(resp.Content) == "" {
		return provider.ExtractResult{}, &provider.HTTPError{Provider: p.Name(), Body: "empty content"}
	}
	content, truncated := provider.Truncate(resp.Content, maxChars)
	if resp.Truncated {
		truncated = true
	}
	resultURL := resp.FinalURL
	if resultURL == "" {
		resultURL = resp.URL
	}
	if resultURL == "" {
		resultURL = q.URL
	}
	var warnings []string
	if epochalStaleSource(resp.Source) {
		warnings = append(warnings, fmt.Sprintf(
			"epochal: fetch served stale cached content (source=%s); the site could not be read, content may be outdated",
			provider.RedactKey(strings.TrimSpace(resp.Source), activeKey),
		))
	}
	return provider.ExtractResult{
		URL:         resultURL,
		Title:       resp.Title,
		Description: resp.Description,
		Language:    resp.Language,
		Content:     content,
		Truncated:   truncated,
		Provider:    p.Name(),
		Warnings:    warnings,
	}, nil
}

// fetchEnvelopeHTTPError inspects a decoded 2xx fetch envelope so non-success
// statuses fail through ResponseError and skip key/breaker success accounting.
// Target-page errors stay neutral (status 0), preserving request metadata and
// redacting the active API key from both body and request id.
func (p *Provider) fetchEnvelopeHTTPError(resp fetchResponse, key string) *provider.HTTPError {
	if resp.Status == "" || resp.Status == "success" {
		return nil
	}
	msg := "fetch failed"
	targetStatus := 0
	if resp.PageError != nil {
		switch {
		case resp.PageError.HTTPStatusCode != nil && *resp.PageError.HTTPStatusCode > 0:
			targetStatus = *resp.PageError.HTTPStatusCode
			msg = fmt.Sprintf("page HTTP %d: %s", targetStatus, resp.PageError.Message)
		case strings.TrimSpace(resp.PageError.Message) != "":
			msg = resp.PageError.Message
		}
	}
	return &provider.HTTPError{
		Provider:     p.Name(),
		Body:         provider.RedactKey(msg, key),
		RequestID:    provider.RedactKey(resp.RequestID, key),
		TargetStatus: targetStatus,
	}
}

func epochalStaleSource(source string) bool {
	return strings.Contains(strings.ToLower(strings.TrimSpace(source)), "stale")
}

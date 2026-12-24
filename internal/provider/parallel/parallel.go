// Package parallel implements the Parallel search and extract provider.
package parallel

import (
	"bytes"
	"context"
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
	// DefaultBaseURL is the production Parallel API endpoint.
	DefaultBaseURL    = "https://api.parallel.ai"
	defaultMaxResults = 10
	maxSearchResults  = 20
	defaultMaxChars   = 8000
	excerptMaxChars   = 2000
	// truncationProbeExtra asks for slightly more than the caller's cap so
	// local truncation can detect that upstream content was clipped.
	truncationProbeExtra = 16
	maxQueryChars        = 200
	maxQueryWords        = 6
	maxObjectiveChars    = 5000
	includeContentChars  = 50000
	maxDomainEntries     = 200
	minFetchMaxAgeSecs   = 600
	searchMaxAttempts    = 3
	extractMaxAttempts   = 2
	// defaultMode avoids Parallel's expensive upstream default ("advanced")
	// when no SearchDepth is provided, favoring latency and cost balance.
	defaultMode = "fast"
)

// Config configures a Parallel provider.
type Config struct {
	APIKeys       []string
	BaseURL       string
	Client        *http.Client
	ReenableAfter time.Duration
	Keys          *keypool.Pool
	Breaker       *health.CircuitBreaker
	Logger        *slog.Logger
}

// Provider queries the Parallel search and extract APIs.
type Provider struct {
	baseURL string
	client  *http.Client
	keys    *keypool.Pool
	breaker *health.CircuitBreaker
	logger  *slog.Logger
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
		logger:  cfg.Logger,
	}
}

// Name returns the provider name.
func (p *Provider) Name() string { return "parallel" }

// ReportsTargetStatus reports that Parallel extraction errors reject target
// HTTP error responses itself.
func (p *Provider) ReportsTargetStatus() bool { return true }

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
	FetchPolicy  *fetchPolicy        `json:"fetch_policy,omitempty"`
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
	compactQuery := compactSearchQuery(q.Query)
	policy := buildSourcePolicy(q)
	mode := mapMode(q.SearchDepth)
	// Parallel's turbo mode does not support path-prefix domain filters.
	// Downgrade to fast so the configured include/exclude paths are honored.
	if mode == "turbo" && sourcePolicyHasPathPrefixes(policy) {
		mode = "fast"
	}
	payload := searchRequest{
		SearchQueries: []string{compactQuery},
		Objective:     searchObjective(q.Query, compactQuery),
		Mode:          mode,
		AdvancedSettings: searchAdvancedSettings{
			MaxResults:   maxResults,
			Location:     parallelLocation(q.Country),
			SourcePolicy: policy,
		},
	}
	if q.ForceFresh {
		payload.AdvancedSettings.FetchPolicy = forceFreshFetchPolicy()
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
		Logger:            p.logger,
		MaxAttempts:       searchMaxAttempts,
		Breaker:           p.breaker,
		ForbiddenTerminal: true,
		KeyQuota:          parallelKeyQuota,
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
	include := normalizeDomains(q.IncludeDomains)
	exclude := normalizeDomains(q.ExcludeDomains)
	if len(exclude) > maxDomainEntries {
		exclude = exclude[:maxDomainEntries]
	}
	include = removeOverlappingDomains(include, exclude)
	include, exclude = capSourceDomains(include, exclude, maxDomainEntries)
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

func sourcePolicyHasPathPrefixes(policy *searchSourcePolicy) bool {
	if policy == nil {
		return false
	}
	for _, domain := range policy.IncludeDomains {
		if strings.ContainsRune(domain, '/') {
			return true
		}
	}
	for _, domain := range policy.ExcludeDomains {
		if strings.ContainsRune(domain, '/') {
			return true
		}
	}
	return false
}

// normalizeDomains trims entries, strips http(s) schemes, lowercases the host,
// and removes duplicates while preserving input order and documented
// domain/path prefix and wildcard syntax.
func normalizeDomains(values []string) []string {
	if len(values) == 0 {
		return nil
	}
	out := make([]string, 0, len(values))
	seen := make(map[string]struct{}, len(values))
	for _, raw := range values {
		domain := normalizeDomain(raw)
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

// normalizeDomain normalizes scheme, host case, a host port, surrounding
// whitespace, query/fragment suffixes, trailing slashes, and dot path
// segments. Path prefixes and their case (case-sensitive upstream), subdomain
// wildcards (*.example.com), and leading-dot domain extensions are preserved
// for Parallel's source policy matcher.
func normalizeDomain(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if strings.HasPrefix(s, "//") {
		s = s[2:]
	} else if i := strings.Index(s, "://"); i > 0 {
		scheme := s[:i]
		if strings.EqualFold(scheme, "http") || strings.EqualFold(scheme, "https") {
			s = s[i+3:]
		}
	}
	if i := strings.IndexAny(s, "?#"); i >= 0 {
		s = s[:i]
	}
	host, path := s, ""
	if i := strings.IndexByte(s, '/'); i >= 0 {
		host, path = s[:i], s[i:]
	}
	host = trimDomainPort(host)
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	if !validParallelDomain(host) {
		return ""
	}
	return host + normalizeParallelPath(path)
}

// normalizeParallelPath canonicalizes a path prefix without touching its
// case: empty and "." segments are dropped, ".." segments are resolved, and
// trailing slashes are removed. Wildcard pattern segments (for example "/*"
// or "/docs/*") are preserved verbatim.
func normalizeParallelPath(path string) string {
	if path == "" || path == "/" {
		return ""
	}
	out := make([]string, 0, strings.Count(path, "/"))
	for _, segment := range strings.Split(path, "/") {
		switch segment {
		case "", ".":
			continue
		case "..":
			if len(out) > 0 {
				out = out[:len(out)-1]
			}
		default:
			out = append(out, segment)
		}
	}
	if len(out) == 0 {
		return ""
	}
	return "/" + strings.Join(out, "/")
}

func trimDomainPort(host string) string {
	i := strings.LastIndexByte(host, ':')
	if i < 0 {
		return host
	}
	port := host[i+1:]
	if port == "" {
		return host
	}
	for j := range len(port) {
		if port[j] < '0' || port[j] > '9' {
			return host
		}
	}
	return host[:i]
}

func validParallelDomain(host string) bool {
	switch {
	case host == "" || len(host) > 253:
		return false
	case strings.HasPrefix(host, "*."):
		host = host[2:]
	case strings.HasPrefix(host, "."):
		host = host[1:]
	}
	if host == "" {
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

// removeOverlappingDomains drops normalized include domains that also appear
// in the exclude list so exclude-wins semantics reach Parallel explicitly and
// overlapping entries never consume cap capacity.
func removeOverlappingDomains(include, exclude []string) []string {
	if len(include) == 0 || len(exclude) == 0 {
		return include
	}
	blocked := make(map[string]struct{}, len(exclude))
	for _, domain := range exclude {
		blocked[domain] = struct{}{}
	}
	out := include[:0]
	for _, domain := range include {
		if _, skip := blocked[domain]; !skip {
			out = append(out, domain)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// capSourceDomains keeps the combined include+exclude count within limit,
// giving excludes priority so a long exclude list is never silently reduced to
// make room for includes. Excludes keep input order; includes fill the
// remaining capacity in input order.
func capSourceDomains(include, exclude []string, limit int) ([]string, []string) {
	if limit <= 0 {
		return nil, nil
	}
	if len(include)+len(exclude) <= limit {
		return include, exclude
	}
	if len(exclude) >= limit {
		return nil, exclude[:limit]
	}
	excTake := len(exclude)
	incTake := min(len(include), limit-excTake)
	var incOut, excOut []string
	if incTake > 0 {
		incOut = include[:incTake]
	}
	if excTake > 0 {
		excOut = exclude[:excTake]
	}
	return incOut, excOut
}

// parallelLocations is Parallel's documented 37-country set for
// advanced_settings.location.
var parallelLocations = map[string]struct{}{
	"ar": {}, "au": {}, "at": {}, "be": {}, "br": {}, "ca": {}, "cl": {}, "cn": {},
	"dk": {}, "fi": {}, "fr": {}, "de": {}, "gr": {}, "hk": {}, "in": {}, "id": {},
	"it": {}, "jp": {}, "my": {}, "mx": {}, "nl": {}, "nz": {}, "no": {}, "ph": {},
	"pl": {}, "pt": {}, "ru": {}, "sa": {}, "za": {}, "kr": {}, "es": {}, "se": {},
	"ch": {}, "tw": {}, "tr": {}, "gb": {}, "us": {},
}

func parallelLocation(raw string) string {
	code := strings.ToLower(provider.CountryCode(raw))
	if _, ok := parallelLocations[code]; !ok {
		return ""
	}
	return code
}

var compactStopWords = map[string]struct{}{
	"a": {}, "an": {}, "and": {}, "are": {}, "as": {}, "at": {}, "be": {}, "been": {},
	"but": {}, "by": {}, "can": {}, "could": {}, "did": {}, "do": {}, "does": {}, "for": {},
	"from": {}, "had": {}, "has": {}, "have": {}, "how": {}, "if": {}, "in": {}, "into": {},
	"is": {}, "it": {}, "may": {}, "might": {}, "must": {}, "no": {}, "not": {}, "of": {},
	"on": {}, "or": {}, "over": {}, "per": {}, "shall": {}, "should": {}, "so": {}, "than": {},
	"that": {}, "the": {}, "then": {}, "these": {}, "this": {}, "those": {}, "to": {}, "under": {},
	"via": {}, "was": {}, "were": {}, "what": {}, "when": {}, "where": {}, "which": {}, "who": {},
	"whom": {}, "why": {}, "will": {}, "with": {}, "would": {},
}

// compactSearchQuery turns a full natural-language request into the short
// keyword query Parallel expects in search_queries (<=200 runes, up to
// maxQueryWords words). Short keyword inputs pass through unchanged.
func compactSearchQuery(raw string) string {
	text := strings.Join(strings.Fields(raw), " ")
	if text == "" {
		return ""
	}
	words := strings.Fields(text)
	if len(words) <= maxQueryWords && !exceedsRunes(text, maxQueryChars) {
		return text
	}
	picked := make([]string, 0, maxQueryWords)
	for _, word := range words {
		cleaned := cleanQueryWord(word)
		if cleaned == "" {
			continue
		}
		if _, stop := compactStopWords[strings.ToLower(cleaned)]; stop {
			continue
		}
		picked = append(picked, cleaned)
		if len(picked) == maxQueryWords {
			break
		}
	}
	if len(picked) == 0 {
		fallback := make([]string, 0, maxQueryWords)
		for _, word := range words {
			cleaned := cleanQueryWord(word)
			if cleaned == "" {
				continue
			}
			fallback = append(fallback, cleaned)
			if len(fallback) == maxQueryWords {
				break
			}
		}
		if len(fallback) > 0 {
			return truncateRunes(strings.Join(fallback, " "), maxQueryChars)
		}
		return truncateRunes(text, maxQueryChars)
	}
	return truncateRunes(strings.Join(picked, " "), maxQueryChars)
}

func cleanQueryWord(word string) string {
	return strings.Trim(word, ".,;:!?\"'()[]{}")
}

// searchObjective returns a goal-style objective distinct from the compact
// keyword query. When the trimmed original is already the same short keyword
// query (ignoring whitespace differences), it is omitted so the API never
// receives duplicate strings.
func searchObjective(raw, compact string) string {
	objective := truncateRunes(strings.TrimSpace(raw), maxObjectiveChars)
	if objective == "" {
		return ""
	}
	if normalized := strings.Join(strings.Fields(objective), " "); normalized == compact {
		return ""
	}
	return objective
}

func exceedsRunes(s string, maxChars int) bool {
	if maxChars <= 0 {
		return s != ""
	}
	count := 0
	for range s {
		if count == maxChars {
			return true
		}
		count++
	}
	return false
}

// mapMode maps Trellis search depths to Parallel modes. Empty and unrecognized
// depths default to "fast" because an omitted mode makes Parallel use its
// expensive "advanced" default.
func mapMode(depth string) string {
	switch d := strings.ToLower(strings.TrimSpace(depth)); {
	case d == "turbo":
		return "turbo"
	case d == "fast" || d == "ultra-fast":
		return "fast"
	case d == "basic":
		return "basic"
	case d == "advanced" || d == "deep" || strings.HasPrefix(d, "deep-"):
		return "advanced"
	default:
		return defaultMode
	}
}

// parallelKeyQuota treats a 402 payment-required response as key-scoped credit
// exhaustion: the key is cooled and the pool rotates to the next key.
func parallelKeyQuota(status int, _ []byte) bool {
	return status == http.StatusPaymentRequired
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

// forceFreshFetchPolicy requests live page fetching at Parallel's minimum
// cached-content age (600s) without falling back to stale cached content.
func forceFreshFetchPolicy() *fetchPolicy {
	return &fetchPolicy{
		MaxAgeSeconds:        minFetchMaxAgeSecs,
		DisableCacheFallback: true,
	}
}

type extractAdvancedSettings struct {
	ExcerptSettings excerptSettings     `json:"excerpt_settings"`
	FullContent     fullContentSettings `json:"full_content"`
	FetchPolicy     *fetchPolicy        `json:"fetch_policy,omitempty"`
}

type extractRequest struct {
	URLs             []string                `json:"urls"`
	Objective        string                  `json:"objective,omitempty"`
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
	FinalURL    string   `json:"final_url"`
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

// Extract fetches readable content for one URL from Parallel. Parallel returns
// its own full_content/excerpts without a caller-selectable format; the
// registry advertises markdown only and Extract intentionally ignores Formats.
func (p *Provider) Extract(ctx context.Context, q provider.ExtractQuery) (provider.ExtractResult, error) {
	maxChars := q.MaxChars
	if maxChars <= 0 {
		maxChars = defaultMaxChars
	}
	advanced := extractAdvancedSettings{
		ExcerptSettings: excerptSettings{MaxCharsPerResult: excerptMaxChars},
		FullContent:     fullContentSettings{MaxCharsPerResult: maxChars + truncationProbeExtra},
	}
	if q.ForceFresh {
		advanced.FetchPolicy = forceFreshFetchPolicy()
	}
	payload := extractRequest{
		URLs:             []string{q.URL},
		AdvancedSettings: advanced,
	}
	if objective := truncateRunes(strings.TrimSpace(q.Query), maxObjectiveChars); objective != "" {
		payload.Objective = objective
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return provider.ExtractResult{}, fmt.Errorf("parallel: encode request: %w", err)
	}
	var (
		resp    extractResponse
		usedKey string
	)
	err = provider.DoWithKeysOpts(ctx, p.Name(), p.client, p.keys, provider.DoOptions{
		Logger:            p.logger,
		MaxAttempts:       extractMaxAttempts,
		StopOnTimeout:     true,
		Breaker:           p.breaker,
		ForbiddenTerminal: true,
		KeyQuota:          parallelKeyQuota,
		DefaultCooldown:   time.Second,
	}, func(ctx context.Context, key string) (*http.Request, error) {
		usedKey = key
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
			return provider.ExtractResult{}, &provider.HTTPError{Provider: p.Name(), Body: provider.RedactKey(msg, usedKey)}
		}
		return provider.ExtractResult{}, &provider.HTTPError{Provider: p.Name(), Body: "empty content"}
	}
	truncatedContent, truncated := provider.Truncate(content, maxChars)
	resultURL := q.URL
	title := ""
	if chosen != nil {
		if finalURL := strings.TrimSpace(chosen.FinalURL); finalURL != "" {
			resultURL = finalURL
		} else if chosen.URL != "" {
			resultURL = chosen.URL
		}
		title = chosen.Title
	}
	var warnings []string
	for _, warning := range resp.Warnings {
		msg := strings.TrimSpace(warning.Message)
		if msg == "" {
			msg = strings.TrimSpace(warning.Type)
		}
		if msg == "" || strings.Contains(strings.ToLower(msg), "neither objective nor search_queries") {
			continue
		}
		warnings = append(warnings, provider.RedactKey(msg, usedKey))
	}
	for _, terr := range resp.Errors {
		if chosen != nil && (terr.URL == resultURL || terr.URL == chosen.URL) {
			continue
		}
		msg := strings.TrimSpace(terr.Content)
		if msg == "" {
			msg = strings.TrimSpace(terr.ErrorType)
		}
		if msg != "" {
			warnings = append(warnings, provider.RedactKey(msg, usedKey))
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

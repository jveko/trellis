// Package search aggregates multiple search providers with routing, caching,
// singleflight deduplication, multi-provider fusion, and content enrichment.
package search

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/jveko/trellis/internal/cache"
	"github.com/jveko/trellis/internal/extract"
	"github.com/jveko/trellis/internal/health"
	"github.com/jveko/trellis/internal/provider"
)

const (
	// DefaultMaxResults is the result count used when a request omits one.
	DefaultMaxResults = 5
	// MaxResultsLimit is the largest accepted result count.
	MaxResultsLimit = 20
	// DefaultTimeout is the per-provider attempt timeout unless overridden.
	DefaultTimeout = 10 * time.Second
)

var (
	// ErrEmptyQuery reports a blank query string.
	ErrEmptyQuery = errors.New("query must not be empty")
	// ErrNoProviders reports that no search providers are configured.
	ErrNoProviders = errors.New("no search providers configured (set " + strings.Join(provider.SearchEnvVars(), ", ") + ")")
)

// UnknownProviderError reports a provider name that is not configured or
// cannot serve search requests.
type UnknownProviderError struct {
	Name    string
	Message string
}

func (e UnknownProviderError) Error() string {
	if e.Message != "" {
		return e.Message
	}
	return fmt.Sprintf("unknown search provider %q", e.Name)
}

// ProviderError records one provider's failure within a partial response.
// Error is a friendly, actionable message; Code/Hint/Retry fields are stable
// typed metadata for agents.
type ProviderError struct {
	Provider          string             `json:"provider"`
	Message           string             `json:"message"`
	Error             string             `json:"error"`
	Code              provider.ErrorCode `json:"code"`
	Hint              string             `json:"hint,omitempty"`
	Detail            string             `json:"detail,omitempty"`
	Retryable         bool               `json:"retryable"`
	RetryAfterSeconds int                `json:"retry_after_seconds,omitempty"`
	StatusCode        int                `json:"status_code,omitempty"`
	UpstreamCode      string             `json:"upstream_code,omitempty"`
	RequestID         string             `json:"request_id,omitempty"`
	Param             string             `json:"param,omitempty"`
	DocsURL           string             `json:"docs_url,omitempty"`
}

// AllFailedError reports that every selected provider failed.
type AllFailedError struct {
	Errors []ProviderError
}

func (e *AllFailedError) Error() string {
	if e == nil || len(e.Errors) == 0 {
		return "all search providers failed"
	}
	parts := make([]string, len(e.Errors))
	for i, pe := range e.Errors {
		parts[i] = pe.Provider + ": " + pe.Error
	}
	return "all search providers failed: " + strings.Join(parts, "; ")
}

// Request is a single aggregated search request.
type Request struct {
	Query          string              `json:"query"`
	Mode           string              `json:"mode,omitempty"`
	Intent         string              `json:"intent,omitempty"`
	Strategy       string              `json:"strategy,omitempty"`
	Provider       string              `json:"provider,omitempty"`
	Providers      []string            `json:"providers,omitempty"`
	MaxResults     int                 `json:"max_results,omitempty"`
	IncludeDomains provider.StringList `json:"include_domains,omitempty"`
	ExcludeDomains provider.StringList `json:"exclude_domains,omitempty"`
	FromDate       string              `json:"from_date,omitempty"`
	ToDate         string              `json:"to_date,omitempty"`
	TimeRange      string              `json:"time_range,omitempty"`
	Country        string              `json:"country,omitempty"`
	ExactMatch     bool                `json:"exact_match,omitempty"`
	SearchDepth    string              `json:"search_depth,omitempty"`
	ForceFresh     bool                `json:"force_fresh,omitempty"`
	IncludeContent bool                `json:"include_content,omitempty"`
	IncludeAnswer  *bool               `json:"include_answer,omitempty"`
	ResponseFormat string              `json:"response_format,omitempty"`
}

// RouteDebug describes how routing selected a provider strategy.
type RouteDebug struct {
	Intent   string `json:"intent"`
	Strategy string `json:"strategy"`
	Reason   string `json:"reason"`
	Fallback bool   `json:"fallback,omitempty"`
}

// Response is the fused result set for a search request.
type Response struct {
	Query          string                  `json:"query"`
	ProviderUsed   string                  `json:"provider_used"`
	Results        []provider.SearchResult `json:"results"`
	Answer         string                  `json:"answer,omitempty"`
	Citations      []provider.Citation     `json:"citations,omitempty"`
	RouteDebug     *RouteDebug             `json:"route_debug,omitempty"`
	ProviderErrors []ProviderError         `json:"provider_errors,omitempty"`
}

// PageExtractor extracts one URL for deep search enrichment.
type PageExtractor interface {
	ExtractOne(ctx context.Context, url string, opts extract.ExtractOptions) (provider.ExtractResult, error)
}

// Options configures an Aggregator.
type Options struct {
	Timeout       time.Duration
	RetryBudget   time.Duration
	CacheTTL      time.Duration
	CacheCapacity int
	Health        *health.Tracker
	Extractor     PageExtractor
	// Weights optionally scales provider fusion weights (default 1.0).
	Weights map[string]float64
	// Costs is informational per-call cost used only by Explain.
	Costs map[string]float64
	// Priority optionally orders search providers strongest-first. Listed
	// providers are tried/selected before unlisted providers in configured order.
	Priority []string
	Logger   *slog.Logger
}

// Aggregator routes requests across configured search providers.
type Aggregator struct {
	providers   []provider.SearchProvider
	lookup      map[string]provider.SearchProvider
	configured  func(string) bool
	timeout     time.Duration
	retryBudget time.Duration
	cacheTTL    time.Duration
	health      *health.Tracker
	extractor   PageExtractor
	weights     map[string]float64
	costs       map[string]float64
	logger      *slog.Logger
	cache       *cache.Cache[*Response]
	group       singleflight.Group

	flightMu sync.Mutex
	flights  map[string]*flightState
}

type flightState struct {
	ctx    context.Context
	cancel context.CancelFunc
	refs   int
}

type searchParams struct {
	query          string
	mode           string
	intent         string
	strategy       string
	provider       string
	providers      []string
	maxResults     int
	includeDomains []string
	excludeDomains []string
	fromDate       string
	toDate         string
	timeRange      string
	country        string
	exactMatch     bool
	searchDepth    string
	forceFresh     bool
	includeContent bool
	includeAnswer  bool
	responseFormat string
}

// NewAggregator builds an aggregator over the configured providers.
func NewAggregator(providers []provider.SearchProvider, opts Options) *Aggregator {
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	tracker := opts.Health
	if tracker == nil {
		tracker = health.NewTracker()
	}
	filtered := make([]provider.SearchProvider, 0, len(providers))
	lookup := make(map[string]provider.SearchProvider, len(providers))
	for _, p := range providers {
		if p == nil {
			continue
		}
		name := strings.ToLower(strings.TrimSpace(p.Name()))
		if name == "" {
			continue
		}
		filtered = append(filtered, p)
		lookup[name] = p
	}
	priority := normalizePriority(opts.Priority)
	if len(priority) == 0 {
		priority = normalizePriority(provider.SearchPriority())
	}
	rank := make(map[string]int, len(priority))
	for i, name := range priority {
		rank[name] = i
	}
	slices.SortStableFunc(filtered, func(a, b provider.SearchProvider) int {
		ra, oka := rank[strings.ToLower(strings.TrimSpace(a.Name()))]
		rb, okb := rank[strings.ToLower(strings.TrimSpace(b.Name()))]
		switch {
		case oka && okb:
			return ra - rb
		case oka:
			return -1
		case okb:
			return 1
		default:
			return 0
		}
	})
	return &Aggregator{
		providers:   filtered,
		lookup:      lookup,
		timeout:     timeout,
		retryBudget: opts.RetryBudget,
		cacheTTL:    opts.CacheTTL,
		health:      tracker,
		extractor:   opts.Extractor,
		weights:     copyProviderValues(opts.Weights),
		costs:       copyProviderValues(opts.Costs),
		logger:      opts.Logger,
		cache:       cache.New[*Response](opts.CacheCapacity),
	}
}

func normalizePriority(raw []string) []string {
	out := make([]string, 0, len(raw))
	seen := make(map[string]struct{}, len(raw))
	for _, name := range raw {
		name = strings.ToLower(strings.TrimSpace(name))
		if name == "" {
			continue
		}
		if _, dup := seen[name]; dup {
			continue
		}
		seen[name] = struct{}{}
		out = append(out, name)
	}
	return out
}

func copyProviderValues(values map[string]float64) map[string]float64 {
	copied := make(map[string]float64, len(values))
	for name, value := range values {
		key := strings.ToLower(strings.TrimSpace(name))
		if key == "" {
			continue
		}
		copied[key] = value
	}
	return copied
}

func (a *Aggregator) providerWeight(name string) float64 {
	if weight, ok := a.weights[strings.ToLower(strings.TrimSpace(name))]; ok && weight > 0 {
		return weight
	}
	return 1.0
}

func (a *Aggregator) providerCost(name string) float64 {
	if cost, ok := a.costs[strings.ToLower(strings.TrimSpace(name))]; ok {
		return cost
	}
	return 0
}

// HealthTracker exposes the runtime provider health tracker.
func (a *Aggregator) HealthTracker() *health.Tracker {
	return a.health
}

// SetConfigured installs a predicate reporting whether a registered provider
// has usable credentials. A nil predicate treats every registered provider as
// configured. Call before serving requests.
func (a *Aggregator) SetConfigured(fn func(string) bool) {
	a.configured = fn
}

func (a *Aggregator) isConfigured(name string) bool {
	if a.configured == nil {
		return true
	}
	return a.configured(strings.ToLower(strings.TrimSpace(name)))
}

func normalizeEnum(value string) string {
	value = strings.ToLower(strings.TrimSpace(value))
	if value == "" {
		return "auto"
	}
	return value
}

func normalizeStrategy(value string) string {
	strategy := normalizeEnum(value)
	if strategy == "maximum" {
		return "max"
	}
	return strategy
}

func normalizeDomainList(domains []string) []string {
	if len(domains) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(domains))
	out := make([]string, 0, len(domains))
	for _, raw := range domains {
		domain := normalizeDomainEntry(raw)
		if domain == "" {
			continue
		}
		if _, dup := seen[domain]; dup {
			continue
		}
		seen[domain] = struct{}{}
		out = append(out, domain)
	}
	slices.Sort(out)
	return out
}

// normalizeDomainEntry trims and lowercases only the scheme and host portion
// of a domain or path-prefixed domain. Paths are case-sensitive upstream, so
// their case and content are preserved.
func normalizeDomainEntry(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	prefix := ""
	rest := s
	if i := strings.Index(s, "://"); i > 0 {
		prefix = strings.ToLower(s[:i+3])
		rest = s[i+3:]
	} else if strings.HasPrefix(s, "//") {
		prefix = s[:2]
		rest = s[2:]
	}
	if i := strings.IndexAny(rest, "/?#"); i >= 0 {
		return prefix + strings.ToLower(rest[:i]) + rest[i:]
	}
	return prefix + strings.ToLower(rest)
}

func normalizeParams(req Request, query string) searchParams {
	query = strings.TrimSpace(query)
	mode := normalizeEnum(req.Mode)
	intent := normalizeEnum(req.Intent)
	strategy := normalizeStrategy(req.Strategy)
	providerName := normalizeEnum(req.Provider)
	responseFormat := normalizeEnum(req.ResponseFormat)

	maxResults := req.MaxResults
	if maxResults <= 0 {
		maxResults = DefaultMaxResults
	} else if maxResults > MaxResultsLimit {
		maxResults = MaxResultsLimit
	}

	includeAnswer := responseFormat != "concise"
	if req.IncludeAnswer != nil {
		includeAnswer = *req.IncludeAnswer
	}
	if responseFormat == "concise" {
		includeAnswer = false
	}

	var requestedProviders []string
	if len(req.Providers) > 0 {
		requestedProviders = make([]string, 0, len(req.Providers))
		for _, raw := range req.Providers {
			name := strings.ToLower(strings.TrimSpace(raw))
			if name != "" {
				requestedProviders = append(requestedProviders, name)
			}
		}
	}

	return searchParams{
		query:          query,
		mode:           mode,
		intent:         intent,
		strategy:       strategy,
		provider:       providerName,
		providers:      requestedProviders,
		maxResults:     maxResults,
		includeDomains: normalizeDomainList(req.IncludeDomains),
		excludeDomains: normalizeDomainList(req.ExcludeDomains),
		fromDate:       strings.TrimSpace(req.FromDate),
		toDate:         strings.TrimSpace(req.ToDate),
		timeRange:      strings.ToLower(strings.TrimSpace(req.TimeRange)),
		country:        strings.ToUpper(strings.TrimSpace(req.Country)),
		exactMatch:     req.ExactMatch,
		searchDepth:    strings.ToLower(strings.TrimSpace(req.SearchDepth)),
		forceFresh:     req.ForceFresh,
		includeContent: req.IncludeContent,
		includeAnswer:  includeAnswer,
		responseFormat: responseFormat,
	}
}

func (a *Aggregator) lookupProvider(name string) (provider.SearchProvider, bool) {
	p, ok := a.lookup[strings.ToLower(strings.TrimSpace(name))]
	return p, ok
}

func supportsSearch(p provider.SearchProvider) bool {
	if status, ok := p.(provider.StatusProvider); ok {
		return status.Capabilities().Has(provider.CapSearch)
	}
	return true
}

func (a *Aggregator) canServe(name string) bool {
	p, ok := a.lookupProvider(name)
	if !ok || !supportsSearch(p) || !a.isConfigured(name) {
		return false
	}
	return true
}

func (a *Aggregator) explicitProviderError(name string) error {
	key := strings.ToLower(strings.TrimSpace(name))
	if info, ok := provider.ProviderInfoByName(key); ok && info.Search {
		return &UnknownProviderError{Name: key, Message: fmt.Sprintf("search provider %q is not configured", key)}
	}
	return &UnknownProviderError{Name: key}
}

func (a *Aggregator) selectExplicitProviders(names []string) ([]provider.SearchProvider, []string, error) {
	wanted := make(map[string]struct{}, len(names))
	for _, raw := range names {
		name := strings.ToLower(strings.TrimSpace(raw))
		if name == "" {
			continue
		}
		p, ok := a.lookupProvider(name)
		if !ok || !supportsSearch(p) || !a.isConfigured(name) {
			return nil, nil, a.explicitProviderError(name)
		}
		wanted[name] = struct{}{}
	}
	if len(wanted) == 0 {
		return nil, nil, nil
	}
	selected := make([]provider.SearchProvider, 0, len(wanted))
	selectedNames := make([]string, 0, len(wanted))
	for _, p := range a.providers {
		key := strings.ToLower(strings.TrimSpace(p.Name()))
		if _, ok := wanted[key]; !ok {
			continue
		}
		selected = append(selected, p)
		selectedNames = append(selectedNames, p.Name())
	}
	if len(selected) == 0 {
		return nil, nil, ErrNoProviders
	}
	return selected, selectedNames, nil
}

func appendKeyField(b *strings.Builder, value string) {
	b.WriteString(strconv.Itoa(len(value)))
	b.WriteByte(':')
	b.WriteString(value)
}

func appendKeyBool(b *strings.Builder, value bool) {
	if value {
		b.WriteByte('1')
	} else {
		b.WriteByte('0')
	}
}

func appendKeySlice(b *strings.Builder, values []string) {
	b.WriteString(strconv.Itoa(len(values)))
	b.WriteByte('[')
	for _, value := range values {
		appendKeyField(b, value)
	}
	b.WriteByte(']')
}

// normalizeProviderList canonicalizes a provider name list for cache keys:
// lowercased, trimmed, deduped, and sorted.
func normalizeProviderList(names []string) []string {
	if len(names) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(names))
	out := make([]string, 0, len(names))
	for _, raw := range names {
		name := strings.ToLower(strings.TrimSpace(raw))
		if name == "" {
			continue
		}
		if _, dup := seen[name]; dup {
			continue
		}
		seen[name] = struct{}{}
		out = append(out, name)
	}
	slices.Sort(out)
	return out
}

func cacheKey(p searchParams, selectedNames []string) string {
	var b strings.Builder
	appendKeyField(&b, p.query)
	appendKeyField(&b, p.mode)
	appendKeyField(&b, p.intent)
	appendKeyField(&b, p.strategy)
	appendKeyField(&b, p.provider)
	appendKeySlice(&b, normalizeProviderList(p.providers))
	appendKeyField(&b, strconv.Itoa(p.maxResults))
	appendKeySlice(&b, normalizeDomainList(p.includeDomains))
	appendKeySlice(&b, normalizeDomainList(p.excludeDomains))
	appendKeyField(&b, p.fromDate)
	appendKeyField(&b, p.toDate)
	appendKeyField(&b, p.timeRange)
	appendKeyField(&b, p.country)
	appendKeyBool(&b, p.exactMatch)
	appendKeyField(&b, p.searchDepth)
	appendKeyBool(&b, p.forceFresh)
	appendKeyBool(&b, p.includeContent)
	appendKeyBool(&b, p.includeAnswer)
	appendKeySlice(&b, normalizeProviderList(selectedNames))
	return b.String()
}

func cloneResponse(resp *Response) *Response {
	if resp == nil {
		return nil
	}
	cloned := *resp
	if resp.Results != nil {
		cloned.Results = make([]provider.SearchResult, len(resp.Results))
		copy(cloned.Results, resp.Results)
		for i := range cloned.Results {
			if resp.Results[i].CorroboratedBy != nil {
				cloned.Results[i].CorroboratedBy = append([]string(nil), resp.Results[i].CorroboratedBy...)
			}
		}
	}
	if resp.Citations != nil {
		cloned.Citations = make([]provider.Citation, len(resp.Citations))
		copy(cloned.Citations, resp.Citations)
	}
	if resp.RouteDebug != nil {
		routeDebug := *resp.RouteDebug
		cloned.RouteDebug = &routeDebug
	}
	if resp.ProviderErrors != nil {
		cloned.ProviderErrors = make([]ProviderError, len(resp.ProviderErrors))
		copy(cloned.ProviderErrors, resp.ProviderErrors)
	}
	return &cloned
}

func (a *Aggregator) acquireFlight(ctx context.Context, key string) *flightState {
	a.flightMu.Lock()
	defer a.flightMu.Unlock()
	if a.flights == nil {
		a.flights = make(map[string]*flightState)
	}
	state := a.flights[key]
	if state == nil {
		workCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
		state = &flightState{ctx: workCtx, cancel: cancel}
		a.flights[key] = state
	}
	state.refs++
	return state
}

func (a *Aggregator) releaseFlight(key string, state *flightState) {
	a.flightMu.Lock()
	defer a.flightMu.Unlock()
	state.refs--
	if state.refs > 0 {
		return
	}
	state.cancel()
	if a.flights[key] == state {
		delete(a.flights, key)
		a.group.Forget(key)
	}
}

func (a *Aggregator) fetch(ctx context.Context, key string, forceFresh bool, run func(context.Context) (*Response, error)) (*Response, error) {
	if !forceFresh {
		if cached, ok := a.cache.Get(key); ok {
			return cloneResponse(cached), nil
		}
	}
	flight := a.acquireFlight(ctx, key)
	resultCh := a.group.DoChan(key, func() (any, error) {
		if !forceFresh {
			if cached, ok := a.cache.Get(key); ok {
				return cloneResponse(cached), nil
			}
		}
		resp, err := run(flight.ctx)
		if err != nil {
			return nil, err
		}
		if !forceFresh && len(resp.ProviderErrors) == 0 {
			a.cache.Set(key, resp, a.cacheTTL)
		}
		return resp, nil
	})
	select {
	case <-ctx.Done():
		a.releaseFlight(key, flight)
		return nil, ctx.Err()
	case result := <-resultCh:
		a.releaseFlight(key, flight)
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		if result.Err != nil {
			return nil, result.Err
		}
		resp, _ := result.Val.(*Response)
		return cloneResponse(resp), nil
	}
}

// Search resolves routing, executes the selected strategy, and returns fused
// results, caching successful responses across callers.
func (a *Aggregator) Search(ctx context.Context, req Request) (*Response, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	query := strings.TrimSpace(req.Query)
	if query == "" {
		return nil, ErrEmptyQuery
	}
	if len(a.providers) == 0 || len(a.providerOrderNames()) == 0 {
		return nil, ErrNoProviders
	}
	p := normalizeParams(req, query)
	if p.mode == "social" {
		return nil, &UnknownProviderError{Name: "social"}
	}

	if p.strategy == "max" {
		resp, err := a.searchMax(ctx, p)
		if err != nil {
			return nil, err
		}
		return finalizeSearchResponse(p, resp), nil
	}

	if len(p.providers) > 0 && p.provider == "auto" {
		selected, names, err := a.selectExplicitProviders(p.providers)
		if err != nil {
			return nil, err
		}
		if len(selected) > 0 {
			intent := resolveIntent(p.query, p.mode, p.intent)
			strategy := resolveStrategy(p.mode, intent, p.strategy)
			if strategy == "verify" {
				p.includeAnswer = false
			}
			keyParams := p
			keyParams.intent = intent
			keyParams.strategy = strategy
			key := cacheKey(keyParams, names)
			resp, err := a.fetch(ctx, key, p.forceFresh, func(workCtx context.Context) (*Response, error) {
				route := routeResult{
					intent:         intent,
					strategy:       strategy,
					includeContent: p.includeContent || strategy == "deep",
				}
				if strategy != "deep" {
					return a.executeExplicit(workCtx, p, intent, strategy, selected, names)
				}
				budgetCtx, cancel := context.WithTimeout(workCtx, searchTotalTimeout)
				defer cancel()
				resp, err := a.executeExplicit(budgetCtx, p, intent, strategy, selected, names)
				if err != nil {
					return nil, err
				}
				return a.finalizeDeep(budgetCtx, route, strings.Join(names, "+"), resp), nil
			})
			if err != nil {
				return nil, err
			}
			return finalizeSearchResponse(p, resp), nil
		}
	}

	route, err := a.routeSearch(p)
	if err != nil {
		return nil, err
	}
	if route.decision.Provider == "" {
		return nil, &AllFailedError{Errors: []ProviderError{noProviderError("unknown")}}
	}
	if route.strategy == "verify" {
		p.includeAnswer = false
	}
	plan := a.planDispatch(p, route)
	keyParams := p
	keyParams.intent = route.intent
	keyParams.strategy = route.strategy
	key := cacheKey(keyParams, plan.selectedNames(route))
	resp, err := a.fetch(ctx, key, p.forceFresh, func(workCtx context.Context) (*Response, error) {
		return a.dispatch(workCtx, p, route, plan)
	})
	if err != nil {
		return nil, err
	}
	return finalizeSearchResponse(p, resp), nil
}

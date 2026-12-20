// Package extract fetches readable page content via multiple providers with
// caching, singleflight deduplication, and bounded concurrency.
package extract

import (
	"bytes"
	"context"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"golang.org/x/sync/singleflight"

	"github.com/jveko/trellis/internal/cache"
	"github.com/jveko/trellis/internal/health"
	"github.com/jveko/trellis/internal/provider"
)

const (
	DefaultMaxChars        = 8000
	DefaultConciseMaxChars = 1200
	MaxCharsLimit          = 200000
	MaxTotalCharsLimit     = 1_000_000
	MaxURLs                = 20
	defaultMapMaxResults   = 25
	mapMaxResultsLimit     = 100

	defaultTimeout = 25 * time.Second
	maxWorkers     = 8
	maxErrorRunes  = 256
	maxTitleRunes  = 100
)

// ErrNoProviders reports that no extract providers are configured.
var ErrNoProviders = errors.New("no extract providers configured")

// InvalidRequestError reports a malformed extract request.
type InvalidRequestError struct {
	Message string
}

func (e InvalidRequestError) Error() string {
	return e.Message
}

// UnknownProviderError reports a provider name that is not configured.
type UnknownProviderError struct {
	Name string
}

func (e UnknownProviderError) Error() string {
	return fmt.Sprintf("unknown extract provider %q", e.Name)
}

// ExtractOptions tunes a single-URL extraction.
type ExtractOptions struct {
	MaxChars        int
	Providers       []string
	Formats         []string
	OnlyMainContent *bool
	ForceFresh      bool
	Schema          json.RawMessage
	Prompt          string
	ExtractionDepth string
}

// Request is a single batch extraction request.
type Request struct {
	URLs            []string            `json:"urls"`
	Provider        string              `json:"provider,omitempty"`
	Providers       provider.StringList `json:"providers,omitempty"`
	MaxChars        int                 `json:"max_chars,omitempty"`
	MaxTotalChars   int                 `json:"max_total_chars,omitempty"`
	Concise         bool                `json:"concise,omitempty"`
	Formats         provider.StringList `json:"formats,omitempty"`
	OnlyMainContent *bool               `json:"only_main_content,omitempty"`
	ForceFresh      bool                `json:"force_fresh,omitempty"`
	Schema          json.RawMessage     `json:"schema,omitempty"`
	Prompt          string              `json:"prompt,omitempty"`
	ExtractionDepth string              `json:"extraction_depth,omitempty"`
}

// URLError records the failure to extract one URL with typed, agent-readable
// metadata.
type URLError struct {
	URL               string               `json:"url"`
	Message           string               `json:"message"`
	Error             string               `json:"error"`
	Provider          string               `json:"provider,omitempty"`
	Code              provider.ErrorCode   `json:"code"`
	Hint              string               `json:"hint,omitempty"`
	Retryable         bool                 `json:"retryable"`
	RetryAfterSeconds int                  `json:"retry_after_seconds,omitempty"`
	StatusCode        int                  `json:"status_code,omitempty"`
	UpstreamCode      string               `json:"upstream_code,omitempty"`
	RequestID         string               `json:"request_id,omitempty"`
	Param             string               `json:"param,omitempty"`
	DocsURL           string               `json:"docs_url,omitempty"`
	Attempts          []provider.ErrorInfo `json:"attempts,omitempty"`
}

// ProviderFailuresError carries the typed per-provider failures for one URL.
type ProviderFailuresError struct {
	Failures []provider.ErrorInfo
	message  string
}

func (e *ProviderFailuresError) Error() string { return e.message }

func newProviderFailures(failures []provider.ErrorInfo) error {
	if len(failures) == 0 {
		return errors.New("no extraction providers available")
	}
	parts := make([]string, 0, len(failures))
	for _, f := range failures {
		name := f.Provider
		text := f.ErrorText()
		if name != "" {
			parts = append(parts, name+": "+text)
		} else {
			parts = append(parts, text)
		}
	}
	return &ProviderFailuresError{Failures: failures, message: sanitizeText(strings.Join(parts, "; "))}
}

// ClassifyError exposes typed classification for errors returned by Extract or
// ExtractOne (useful to callers such as research).
func ClassifyError(err error) provider.ErrorInfo {
	if err == nil {
		return provider.ErrorInfo{}
	}
	var mapErr *MapError
	if errors.As(err, &mapErr) && len(mapErr.Attempts) > 0 {
		info := aggregateFailures(mapErr.Attempts)
		info.Message = "all map providers failed for this URL"
		return info
	}
	var failures *ProviderFailuresError
	if errors.As(err, &failures) && len(failures.Failures) > 0 {
		return aggregateFailures(failures.Failures)
	}
	return provider.ClassifyError(err)
}

func aggregateFailures(failures []provider.ErrorInfo) provider.ErrorInfo {
	info := provider.ErrorInfo{
		Code:      provider.ErrorCodeExtractFailed,
		Message:   "all extraction providers failed for this URL",
		Retryable: false,
	}
	sameCode := true
	sameStatus := true
	firstCode := failures[0].Code
	firstStatus := failures[0].StatusCode
	providers := make([]string, 0, len(failures))
	hints := make([]string, 0, len(failures))
	seenHint := make(map[string]struct{})
	for _, f := range failures {
		if f.Provider != "" {
			providers = append(providers, f.Provider)
		}
		if f.Code != firstCode {
			sameCode = false
		}
		if f.StatusCode != firstStatus {
			sameStatus = false
		}
		info.Retryable = info.Retryable || f.Retryable
		if f.RetryAfterSeconds > info.RetryAfterSeconds {
			info.RetryAfterSeconds = f.RetryAfterSeconds
		}
		if info.DocsURL == "" && f.DocsURL != "" {
			info.DocsURL = f.DocsURL
		}
		if info.UpstreamCode == "" && f.UpstreamCode != "" {
			info.UpstreamCode = f.UpstreamCode
		}
		if info.RequestID == "" && f.RequestID != "" {
			info.RequestID = f.RequestID
		}
		if info.Param == "" && f.Param != "" {
			info.Param = f.Param
		}
		if f.Hint != "" {
			if _, dup := seenHint[f.Hint]; !dup {
				seenHint[f.Hint] = struct{}{}
				hints = append(hints, f.Hint)
			}
		}
	}
	if sameCode {
		info.Code = firstCode
	}
	if sameStatus {
		info.StatusCode = firstStatus
	}
	if len(hints) > 0 {
		info.Hint = strings.Join(hints, "; ")
	} else {
		info.Hint = "check URL accessibility and provider status/keys, or retry with another provider/strategy"
	}
	info.Provider = strings.Join(providers, ",")
	return info
}

func urlErrorFromError(rawURL string, err error) URLError {
	ue := URLError{URL: rawURL}
	var failures *ProviderFailuresError
	if errors.As(err, &failures) && len(failures.Failures) > 0 {
		info := aggregateFailures(failures.Failures)
		ue.Provider = info.Provider
		ue.Message = info.Message
		ue.Code = info.Code
		ue.Hint = info.Hint
		ue.Retryable = info.Retryable
		ue.RetryAfterSeconds = info.RetryAfterSeconds
		ue.StatusCode = info.StatusCode
		ue.UpstreamCode = info.UpstreamCode
		ue.RequestID = info.RequestID
		ue.Param = info.Param
		ue.DocsURL = info.DocsURL
		ue.Attempts = append([]provider.ErrorInfo(nil), failures.Failures...)
		ue.Error = sanitizeText(err.Error())
		return ue
	}
	info := provider.ClassifyError(err)
	ue.Provider = info.Provider
	ue.Message = info.Message
	ue.Code = info.Code
	ue.Hint = info.Hint
	ue.Retryable = info.Retryable
	ue.RetryAfterSeconds = info.RetryAfterSeconds
	ue.StatusCode = info.StatusCode
	ue.UpstreamCode = info.UpstreamCode
	ue.RequestID = info.RequestID
	ue.Param = info.Param
	ue.DocsURL = info.DocsURL
	ue.Error = sanitizeText(info.ErrorText())
	return ue
}

// Response holds the extracted results and per-URL failures for a request.
type Response struct {
	Results []provider.ExtractResult `json:"results"`
	Errors  []URLError               `json:"errors,omitempty"`
}

// MapRequest is a site-map discovery request.
type MapRequest struct {
	URL               string              `json:"url"`
	Query             string              `json:"query,omitempty"`
	Provider          string              `json:"provider,omitempty"`
	Providers         provider.StringList `json:"providers,omitempty"`
	MaxResults        int                 `json:"max_results,omitempty"`
	IncludeSubdomains bool                `json:"include_subdomains,omitempty"`
	ForceFresh        bool                `json:"force_fresh,omitempty"`
}

// MapResponse holds discovered URLs and the provider that served them.
type MapResponse struct {
	URL      string               `json:"url"`
	Provider string               `json:"provider"`
	Results  []provider.MapResult `json:"results"`
}

// MapError carries typed per-provider map failures.
type MapError struct {
	Attempts []provider.ErrorInfo
	message  string
}

func (e *MapError) Error() string {
	if e == nil {
		return "map failed"
	}
	if e.message != "" {
		return e.message
	}
	return "all map providers failed"
}

// Aggregator extracts URLs across configured providers and caches successful
// per-URL results.
type Aggregator struct {
	providers            []provider.ExtractProvider
	byName               map[string]provider.ExtractProvider
	timeout              time.Duration
	retryBudget          time.Duration
	cacheTTL             time.Duration
	cache                *cache.Cache[*provider.ExtractResult]
	group                singleflight.Group
	defaultMaxTotalChars int
	health               *health.Tracker
}

type extractSettings struct {
	maxChars        int
	formats         []string
	onlyMainContent bool
	forceFresh      bool
	schema          json.RawMessage
	prompt          string
	extractionDepth string
}

// NewAggregator builds an aggregator over the configured providers without a
// default aggregate character cap.
func NewAggregator(provs []provider.ExtractProvider, timeout, cacheTTL time.Duration, cacheCapacity int) *Aggregator {
	return NewAggregatorWithDefaults(provs, timeout, cacheTTL, cacheCapacity, 0)
}

// NewAggregatorWithDefaults builds an aggregator over the configured
// providers. defaultMaxTotalChars caps the combined content runes returned by
// a batch request when the request does not set its own max_total_chars.
func NewAggregatorWithDefaults(provs []provider.ExtractProvider, timeout, cacheTTL time.Duration, cacheCapacity, defaultMaxTotalChars int) *Aggregator {
	if timeout <= 0 {
		timeout = defaultTimeout
	}
	if defaultMaxTotalChars <= 0 {
		defaultMaxTotalChars = 0
	} else if defaultMaxTotalChars > MaxTotalCharsLimit {
		defaultMaxTotalChars = MaxTotalCharsLimit
	}
	filtered := make([]provider.ExtractProvider, 0, len(provs))
	byName := make(map[string]provider.ExtractProvider, len(provs))
	for _, p := range provs {
		if p == nil {
			continue
		}
		filtered = append(filtered, p)
		byName[strings.ToLower(strings.TrimSpace(p.Name()))] = p
	}
	return &Aggregator{
		providers:            filtered,
		byName:               byName,
		timeout:              timeout,
		cacheTTL:             cacheTTL,
		cache:                cache.New[*provider.ExtractResult](cacheCapacity),
		defaultMaxTotalChars: defaultMaxTotalChars,
	}
}

// SetHealthTracker attaches a shared health tracker so extractor failures
// populate provider last-error, rate-limit, and quota health details.
func (a *Aggregator) SetHealthTracker(tracker *health.Tracker) {
	a.health = tracker
}

// SetRetryBudget adds a dedicated wait budget to each provider attempt so
// seamless rate-limit waits with Retry-After longer than the base attempt
// timeout can complete when the caller opts in.
func (a *Aggregator) SetRetryBudget(budget time.Duration) {
	if budget < 0 {
		budget = 0
	}
	a.retryBudget = budget
}

// Extract resolves readable content for each requested URL.
func (a *Aggregator) Extract(ctx context.Context, req Request) (*Response, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	urls, err := validateURLs(req.URLs)
	if err != nil {
		return nil, err
	}
	schema, err := validateSchema(req.Schema)
	if err != nil {
		return nil, err
	}
	selected, names, err := a.selectProviders(req.Provider, req.Providers)
	if err != nil {
		return nil, err
	}
	settings := resolveSettings(req.MaxChars, req.Formats, req.OnlyMainContent, req.ForceFresh, req.Concise && req.MaxTotalChars <= 0, schema, req.Prompt, req.ExtractionDepth)

	type outcome struct {
		result provider.ExtractResult
		err    error
	}
	outcomes := make([]outcome, len(urls))
	workers := len(urls)
	if workers > maxWorkers {
		workers = maxWorkers
	}
	jobs := make(chan int)
	var wg sync.WaitGroup
	wg.Add(workers)
	for range workers {
		go func() {
			defer wg.Done()
			for i := range jobs {
				res, err := a.extractOne(ctx, urls[i], settings, selected, names)
				outcomes[i] = outcome{result: res, err: err}
			}
		}()
	}
	for i := range urls {
		jobs <- i
	}
	close(jobs)
	wg.Wait()

	if err := ctx.Err(); err != nil {
		return nil, err
	}

	results := make([]provider.ExtractResult, 0, len(outcomes))
	var urlErrors []URLError
	for i, out := range outcomes {
		if out.err != nil {
			urlErrors = append(urlErrors, urlErrorFromError(urls[i], out.err))
			continue
		}
		results = append(results, out.result)
	}
	maxTotal := req.MaxTotalChars
	if maxTotal <= 0 {
		maxTotal = a.defaultMaxTotalChars
	}
	if maxTotal > MaxTotalCharsLimit {
		maxTotal = MaxTotalCharsLimit
	}
	if maxTotal > 0 {
		applyTotalCharsLimit(results, maxTotal)
	}
	resp := &Response{Results: results}
	if len(urlErrors) > 0 {
		resp.Errors = urlErrors
	}
	return resp, nil
}

// ExtractOne resolves readable content for one URL.
func (a *Aggregator) ExtractOne(ctx context.Context, rawURL string, opts ExtractOptions) (provider.ExtractResult, error) {
	if err := ctx.Err(); err != nil {
		return provider.ExtractResult{}, err
	}

	trimmed := strings.TrimSpace(rawURL)
	valid, err := provider.ValidateURL(trimmed)
	if err != nil {
		return provider.ExtractResult{}, &InvalidRequestError{
			Message: fmt.Sprintf("invalid url %q: %v", trimmed, err),
		}
	}
	schema, err := validateSchema(opts.Schema)
	if err != nil {
		return provider.ExtractResult{}, err
	}
	settings := resolveSettings(opts.MaxChars, opts.Formats, opts.OnlyMainContent, opts.ForceFresh, false, schema, opts.Prompt, opts.ExtractionDepth)
	selected, names, err := a.selectProviders("", opts.Providers)
	if err != nil {
		return provider.ExtractResult{}, err
	}

	res, err := a.extractOne(ctx, valid, settings, selected, names)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return provider.ExtractResult{}, ctxErr
	}
	if err != nil {
		return provider.ExtractResult{}, err
	}
	return res, nil
}

func validateURLs(raws []string) ([]string, error) {
	trimmed := make([]string, 0, len(raws))
	for _, raw := range raws {
		if s := strings.TrimSpace(raw); s != "" {
			trimmed = append(trimmed, s)
		}
	}
	if len(trimmed) == 0 {
		return nil, &InvalidRequestError{Message: "at least one url is required"}
	}
	if len(trimmed) > MaxURLs {
		return nil, &InvalidRequestError{Message: fmt.Sprintf("too many urls: maximum is %d", MaxURLs)}
	}

	urls := make([]string, 0, len(trimmed))
	seen := make(map[string]struct{}, len(trimmed))
	for _, raw := range trimmed {
		valid, err := provider.ValidateURL(raw)
		if err != nil {
			return nil, &InvalidRequestError{Message: fmt.Sprintf("invalid url %q: %v", raw, err)}
		}
		if _, dup := seen[valid]; dup {
			continue
		}
		seen[valid] = struct{}{}
		urls = append(urls, valid)
	}
	return urls, nil
}

func validateSchema(raw json.RawMessage) (json.RawMessage, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, &InvalidRequestError{Message: "schema must be valid JSON"}
	}
	var decoded any
	if err := jsonv2.Unmarshal(trimmed, &decoded); err != nil {
		return nil, &InvalidRequestError{Message: "schema must be valid JSON"}
	}
	out := make(json.RawMessage, len(raw))
	copy(out, raw)
	return out, nil
}

func validJSONPayload(raw json.RawMessage) bool {
	if len(raw) == 0 {
		return false
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return false
	}
	return json.RawMessage(trimmed).IsValid()
}

func compactJSONString(raw json.RawMessage) string {
	compact := append(json.RawMessage(nil), raw...)
	if err := compact.Compact(); err != nil {
		return strings.TrimSpace(string(raw))
	}
	return string(compact)
}

func hasFormat(formats []string, wanted string) bool {
	for _, format := range formats {
		if strings.EqualFold(strings.TrimSpace(format), wanted) {
			return true
		}
	}
	return false
}

func resolveSettings(maxChars int, formats []string, onlyMainContent *bool, forceFresh, concise bool, schema json.RawMessage, prompt, extractionDepth string) extractSettings {
	if maxChars <= 0 {
		if concise {
			maxChars = DefaultConciseMaxChars
		} else {
			maxChars = DefaultMaxChars
		}
	} else if maxChars > MaxCharsLimit {
		maxChars = MaxCharsLimit
	}
	cleanedFormats := make([]string, 0, len(formats)+1)
	for _, format := range formats {
		if format = strings.TrimSpace(format); format != "" {
			cleanedFormats = append(cleanedFormats, format)
		}
	}
	jsonRequested := len(schema) > 0 || strings.TrimSpace(prompt) != ""
	if len(cleanedFormats) == 0 {
		if jsonRequested {
			cleanedFormats = []string{"json"}
		} else {
			cleanedFormats = []string{"markdown"}
		}
	} else if jsonRequested && !hasFormat(cleanedFormats, "json") {
		cleanedFormats = append(cleanedFormats, "json")
	}
	mainContent := true
	if onlyMainContent != nil {
		mainContent = *onlyMainContent
	}
	return extractSettings{
		maxChars:        maxChars,
		formats:         cleanedFormats,
		onlyMainContent: mainContent,
		forceFresh:      forceFresh,
		schema:          schema,
		prompt:          prompt,
		extractionDepth: strings.ToLower(strings.TrimSpace(extractionDepth)),
	}
}

// Map discovers URLs for a site across map-capable providers.
func (a *Aggregator) Map(ctx context.Context, req MapRequest) (*MapResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	trimmed := strings.TrimSpace(req.URL)
	valid, err := provider.ValidateURL(trimmed)
	if err != nil {
		return nil, &InvalidRequestError{
			Message: fmt.Sprintf("invalid url %q: %v", trimmed, err),
		}
	}
	selected, _, err := a.selectMapProviders(req.Provider, req.Providers)
	if err != nil {
		return nil, err
	}
	maxResults := req.MaxResults
	if maxResults <= 0 {
		maxResults = defaultMapMaxResults
	} else if maxResults > mapMaxResultsLimit {
		maxResults = mapMaxResultsLimit
	}
	query := provider.MapQuery{
		URL:               valid,
		Query:             req.Query,
		MaxResults:        maxResults,
		IncludeSubdomains: req.IncludeSubdomains,
		ForceFresh:        req.ForceFresh,
	}
	failures := make([]provider.ErrorInfo, 0, len(selected))
	for _, p := range selected {
		name := p.Name()
		attemptCtx, cancel := context.WithTimeout(ctx, a.timeout+a.retryBudget)
		results, err := p.Map(attemptCtx, query)
		timedOut := errors.Is(attemptCtx.Err(), context.DeadlineExceeded)
		cancel()
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		if err != nil {
			info := provider.ClassifyError(err)
			if timedOut {
				info = provider.ClassifyError(context.DeadlineExceeded)
			}
			info.Provider = name
			if a.health != nil {
				a.health.RecordProviderError(name, string(info.Code), info.StatusCode, info.ErrorText())
			}
			failures = append(failures, info)
			continue
		}
		if results == nil {
			results = []provider.MapResult{}
		}
		return &MapResponse{URL: valid, Provider: name, Results: results}, nil
	}
	if len(failures) == 0 {
		return nil, ErrNoProviders
	}
	return nil, newMapError(failures)
}

func newMapError(attempts []provider.ErrorInfo) error {
	parts := make([]string, 0, len(attempts))
	for _, f := range attempts {
		name := f.Provider
		text := f.ErrorText()
		if name != "" {
			parts = append(parts, name+": "+text)
		} else {
			parts = append(parts, text)
		}
	}
	return &MapError{
		Attempts: append([]provider.ErrorInfo(nil), attempts...),
		message:  sanitizeText("all map providers failed: " + strings.Join(parts, "; ")),
	}
}

func (a *Aggregator) selectMapProviders(providerName string, filter []string) ([]provider.MapProvider, []string, error) {
	if len(a.providers) == 0 {
		return nil, nil, ErrNoProviders
	}
	if name := strings.TrimSpace(providerName); name != "" && !strings.EqualFold(name, "auto") {
		key := strings.ToLower(name)
		p, ok := a.byName[key]
		if !ok {
			return nil, nil, &UnknownProviderError{Name: key}
		}
		mp, ok := p.(provider.MapProvider)
		if !ok {
			return nil, nil, &UnknownProviderError{Name: key}
		}
		return []provider.MapProvider{mp}, []string{mp.Name()}, nil
	}
	wanted := make(map[string]struct{}, len(filter))
	for _, raw := range filter {
		key := strings.ToLower(strings.TrimSpace(raw))
		if key == "" {
			continue
		}
		p, ok := a.byName[key]
		if !ok {
			return nil, nil, &UnknownProviderError{Name: key}
		}
		if _, ok := p.(provider.MapProvider); !ok {
			return nil, nil, &UnknownProviderError{Name: key}
		}
		wanted[key] = struct{}{}
	}
	selected := make([]provider.MapProvider, 0, len(a.providers))
	names := make([]string, 0, len(a.providers))
	for _, p := range a.providers {
		mp, ok := p.(provider.MapProvider)
		if !ok {
			continue
		}
		key := strings.ToLower(strings.TrimSpace(p.Name()))
		if len(wanted) > 0 {
			if _, ok := wanted[key]; !ok {
				continue
			}
		}
		selected = append(selected, mp)
		names = append(names, mp.Name())
	}
	if len(selected) == 0 {
		return nil, nil, ErrNoProviders
	}
	return selected, names, nil
}

func (a *Aggregator) selectProviders(providerName string, filter []string) ([]provider.ExtractProvider, []string, error) {
	if len(a.providers) == 0 {
		return nil, nil, ErrNoProviders
	}
	if name := strings.TrimSpace(providerName); name != "" && !strings.EqualFold(name, "auto") {
		key := strings.ToLower(name)
		p, ok := a.byName[key]
		if !ok {
			return nil, nil, &UnknownProviderError{Name: key}
		}
		return []provider.ExtractProvider{p}, []string{p.Name()}, nil
	}

	wanted := make(map[string]struct{}, len(filter))
	for _, raw := range filter {
		key := strings.ToLower(strings.TrimSpace(raw))
		if key == "" {
			continue
		}
		if _, ok := a.byName[key]; !ok {
			return nil, nil, &UnknownProviderError{Name: key}
		}
		wanted[key] = struct{}{}
	}

	selected := make([]provider.ExtractProvider, 0, len(a.providers))
	names := make([]string, 0, len(a.providers))
	for _, p := range a.providers {
		if len(wanted) > 0 {
			key := strings.ToLower(strings.TrimSpace(p.Name()))
			if _, ok := wanted[key]; !ok {
				continue
			}
		}
		selected = append(selected, p)
		names = append(names, p.Name())
	}
	if len(selected) == 0 {
		return nil, nil, ErrNoProviders
	}
	return selected, names, nil
}

func (a *Aggregator) extractOne(
	ctx context.Context,
	rawURL string,
	settings extractSettings,
	selected []provider.ExtractProvider,
	names []string,
) (provider.ExtractResult, error) {
	key := cacheKey(rawURL, settings, names)
	if !settings.forceFresh {
		if cached, ok := a.cache.Get(key); ok {
			return *cached, nil
		}
	}

	value, err, _ := a.group.Do(key, func() (any, error) {
		if !settings.forceFresh {
			if cached, ok := a.cache.Get(key); ok {
				return cached, nil
			}
		}
		workCtx := context.WithoutCancel(ctx)
		result, err := a.runProviders(workCtx, rawURL, settings, selected)
		if err != nil {
			return nil, err
		}
		if !settings.forceFresh {
			a.cache.Set(key, result, a.cacheTTL)
		}
		return result, nil
	})
	if err != nil {
		return provider.ExtractResult{}, err
	}
	return *value.(*provider.ExtractResult), nil
}

func (a *Aggregator) runProviders(
	ctx context.Context,
	rawURL string,
	settings extractSettings,
	selected []provider.ExtractProvider,
) (*provider.ExtractResult, error) {
	failures := make([]provider.ErrorInfo, 0, len(selected))
	for _, p := range selected {
		name := p.Name()
		attemptCtx, cancel := context.WithTimeout(ctx, a.timeout+a.retryBudget)
		res, err := p.Extract(attemptCtx, provider.ExtractQuery{
			URL:             rawURL,
			MaxChars:        settings.maxChars,
			Formats:         settings.formats,
			OnlyMainContent: settings.onlyMainContent,
			ForceFresh:      settings.forceFresh,
			Depth:           settings.extractionDepth,
			Schema:          settings.schema,
			Prompt:          settings.prompt,
		})
		timedOut := errors.Is(attemptCtx.Err(), context.DeadlineExceeded)
		cancel()

		if err != nil {
			info := provider.ClassifyError(err)
			if timedOut {
				info = provider.ClassifyError(context.DeadlineExceeded)
			}
			info.Provider = name
			if a.health != nil {
				a.health.RecordProviderError(name, string(info.Code), info.StatusCode, info.ErrorText())
			}
			failures = append(failures, info)
			continue
		}
		hasJSON := validJSONPayload(res.JSON)
		if hasJSON && strings.TrimSpace(res.Content) == "" {
			res.Content = compactJSONString(res.JSON)
		}
		targetURL := res.URL
		if targetURL == "" {
			targetURL = rawURL
		}
		if !hasJSON {
			quality := AnalyzeQuality(res.Content, targetURL)
			allowCappedShort := quality.Reason == "content too short" && settings.maxChars > 0 && settings.maxChars < minContentRunes
			if quality.IsAntiBot || strings.TrimSpace(res.Content) == "" || (quality.Score < lowQualityCutoff && !allowCappedShort) {
				failures = append(failures, provider.ErrorInfo{
					Provider: name,
					Code:     provider.ErrorCodeNoContent,
					Message:  "low quality content rejected: " + quality.Reason,
					Hint:     "try another provider/URL or force_fresh; anti-bot, empty, and too-short pages are rejected",
				})
				continue
			}
		}

		res.Provider = name
		res.URL = targetURL
		if !res.Truncated {
			res.Content, res.Truncated = provider.Truncate(res.Content, settings.maxChars)
		}
		if res.Title == "" {
			res.Title = titleFromContent(res.Content)
		}
		res.Warnings = mergeWarnings(res.Warnings, AnalyzeInjection(res.Title+"\n"+res.Content))
		return &res, nil
	}
	return nil, newProviderFailures(failures)
}

func cacheKey(rawURL string, settings extractSettings, names []string) string {
	var b strings.Builder
	b.Grow(len(rawURL) + len(settings.formats)*8 + len(names)*12 + 64)
	write := func(part string) {
		b.WriteString(strconv.Itoa(len(part)))
		b.WriteByte(':')
		b.WriteString(part)
	}
	write(rawURL)
	write(strconv.Itoa(settings.maxChars))
	write(strconv.FormatBool(settings.onlyMainContent))
	write(strconv.FormatBool(settings.forceFresh))
	write(strconv.Itoa(len(settings.formats)))
	for _, format := range settings.formats {
		write(format)
	}
	write(string(settings.schema))
	write(settings.prompt)
	write(settings.extractionDepth)
	write(strconv.Itoa(len(names)))
	for _, name := range names {
		write(name)
	}
	return b.String()
}

// applyTotalCharsLimit caps the combined content runes across results in
// request order. Results that lose content are marked truncated.
func applyTotalCharsLimit(results []provider.ExtractResult, maxTotal int) {
	remaining := maxTotal
	for i := range results {
		if remaining <= 0 {
			results[i].Content = ""
			results[i].Truncated = true
			continue
		}
		if content, did := provider.Truncate(results[i].Content, remaining); did {
			results[i].Content = content
			results[i].Truncated = true
			remaining = 0
			continue
		}
		remaining -= utf8.RuneCountInString(results[i].Content)
	}
}

// mergeWarnings appends added warnings to existing ones, preserving order and
// removing duplicates.
func mergeWarnings(existing, added []string) []string {
	if len(existing) == 0 && len(added) == 0 {
		return existing
	}
	merged := make([]string, 0, len(existing)+len(added))
	seen := make(map[string]struct{}, len(existing)+len(added))
	for _, list := range [][]string{existing, added} {
		for _, warning := range list {
			if warning == "" {
				continue
			}
			if _, dup := seen[warning]; dup {
				continue
			}
			seen[warning] = struct{}{}
			merged = append(merged, warning)
		}
	}
	return merged
}

func titleFromContent(content string) string {
	line, _, _ := strings.Cut(content, "\n")
	line = strings.TrimSpace(line)
	line, _ = provider.Truncate(line, maxTitleRunes)
	return line
}

func sanitizeText(message string) string {
	message = strings.ReplaceAll(message, "\r\n", " ")
	message = strings.Map(func(r rune) rune {
		switch r {
		case '\r', '\n', '\t', '\v', '\f', '\u0085', '\u2028', '\u2029':
			return ' '
		}
		return r
	}, message)
	message = strings.TrimSpace(message)
	message, _ = provider.Truncate(message, maxErrorRunes)
	return message
}

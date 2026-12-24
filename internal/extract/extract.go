// Package extract fetches readable page content via multiple providers with
// caching, singleflight deduplication, and bounded concurrency.
package extract

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"golang.org/x/sync/singleflight"

	"github.com/jveko/trellis/internal/cache"
	"github.com/jveko/trellis/internal/health"
	"github.com/jveko/trellis/internal/provider"
	"github.com/jveko/trellis/internal/reqid"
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

	statusProbeTimeout = 4 * time.Second
)

type targetStatusProbe interface {
	ProbeTargetStatus(ctx context.Context, rawURL string) (int, error)
}

// ErrNoProviders reports that no extract providers are configured.
var ErrNoProviders = errors.New("no extract providers configured")

// InvalidRequestError reports a malformed extract request.
type InvalidRequestError struct {
	Param    string
	Message  string
	HintText string
}

func (e InvalidRequestError) Error() string {
	return e.Message
}

// Hint returns an optional actionable next step for the error.
func (e InvalidRequestError) Hint() string {
	return e.HintText
}

// CapabilityError reports a request whose capability requirements cannot be
// served. Unavailable is true when no configured provider supports the
// requested capability; false when an explicitly selected provider cannot.
type CapabilityError struct {
	Message     string
	HintText    string
	Unavailable bool
}

func (e *CapabilityError) Error() string {
	return e.Message
}

// Hint returns an actionable next step for the missing capability.
func (e *CapabilityError) Hint() string {
	return e.HintText
}

// Unwrap exposes ErrNoProviders for auto-selected requests that cannot be
// served by any configured provider.
func (e *CapabilityError) Unwrap() error {
	if e != nil && e.Unavailable {
		return ErrNoProviders
	}
	return nil
}

// UnknownProviderError reports a provider name that is unknown or not
// configured. When Message is empty, Error distinguishes a known but
// unconfigured registry provider from an unknown name.
type UnknownProviderError struct {
	Name    string
	Message string
}

func (e UnknownProviderError) Error() string {
	if e.Message != "" {
		return e.Message
	}
	if provider.Known(e.Name) {
		return fmt.Sprintf("extract provider %q is not configured", e.Name)
	}
	return fmt.Sprintf("unknown extract provider %q", e.Name)
}

// chainBudget bounds total work for one URL fallback chain. Each provider
// attempt keeps the configured timeout, but a chain cannot stretch to
// len(providers) full attempts; at most two full attempt windows are granted.
func (a *Aggregator) chainBudget() time.Duration {
	budget := a.timeout + a.retryBudget
	if budget <= 0 {
		budget = defaultTimeout
	}
	return 2 * budget
}

// chainContext detaches work from caller cancellation and deadlines so
// singleflight waiters keep sharing it; each waiter enforces its own context
// while the shared chain is bounded only by chainBudget.
func (a *Aggregator) chainContext(parent context.Context) (context.Context, context.CancelFunc) {
	ctx := context.WithoutCancel(parent)
	return context.WithDeadline(ctx, time.Now().Add(a.chainBudget()))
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
		if r := f.RetryAfterSeconds; r > 0 && (info.RetryAfterSeconds == 0 || r < info.RetryAfterSeconds) {
			info.RetryAfterSeconds = r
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
	providers             []provider.ExtractProvider
	byName                map[string]provider.ExtractProvider
	configured            func(string) bool
	timeout               time.Duration
	retryBudget           time.Duration
	cacheTTL              time.Duration
	cache                 *cache.Cache[*provider.ExtractResult]
	group                 singleflight.Group
	inflightMu            sync.Mutex
	inflight              map[string]*inflightChain
	afterSingleflightJoin func()
	defaultMaxTotalChars  int
	health                *health.Tracker
	logger                *slog.Logger
	allowPrivateIPs       bool
	statusProbe           targetStatusProbe
}

// inflightChain tracks the shared provider chain for one singleflight key so
// it is canceled only when the last waiter has left.
type inflightChain struct {
	ctx    context.Context
	cancel context.CancelFunc
	refs   int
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
	var statusProbe targetStatusProbe
	for _, p := range provs {
		if p == nil {
			continue
		}
		filtered = append(filtered, p)
		byName[strings.ToLower(strings.TrimSpace(p.Name()))] = p
		if sp, ok := p.(targetStatusProbe); ok {
			statusProbe = sp
		}
	}
	return &Aggregator{
		providers:            filtered,
		byName:               byName,
		timeout:              timeout,
		cacheTTL:             cacheTTL,
		cache:                cache.New[*provider.ExtractResult](cacheCapacity),
		defaultMaxTotalChars: defaultMaxTotalChars,
		statusProbe:          statusProbe,
	}
}

// SetHealthTracker attaches a shared health tracker so extractor failures
// populate provider last-error, rate-limit, and quota health details.
func (a *Aggregator) SetHealthTracker(tracker *health.Tracker) {
	a.health = tracker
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

// SetLogger attaches a logger for per-provider extract and map attempt
// failure events.
func (a *Aggregator) SetLogger(logger *slog.Logger) {
	a.logger = logger
}

// SetAllowPrivateIPs controls whether extract and map requests may target
// private, loopback, link-local, unspecified, or multicast literal targets and
// localhost hostnames. It defaults to false. Call before serving requests.
func (a *Aggregator) SetAllowPrivateIPs(allow bool) {
	a.allowPrivateIPs = allow
}

func logProviderAttemptFailure(logger *slog.Logger, resource, providerName string, ctx context.Context, info provider.ErrorInfo, latency time.Duration) {
	if logger == nil || ctx.Err() != nil {
		return
	}
	attrs := []any{
		"provider", strings.ToLower(strings.TrimSpace(providerName)),
		"error_code", string(info.Code),
		"status_code", info.StatusCode,
		"retryable", info.Retryable,
		"latency_ms", latency.Milliseconds(),
		"error", info.ErrorText(),
	}
	if info.RetryAfterSeconds > 0 {
		attrs = append(attrs, "retry_after_seconds", info.RetryAfterSeconds)
	}
	if id := reqid.FromContext(ctx); id != "" {
		attrs = append(attrs, "request_id", id)
	}
	msg := resource + " provider attempt failed"
	if info.Code == provider.ErrorCodeNoContent || info.Code == provider.ErrorCodeNoResults {
		logger.Debug(msg, attrs...)
		return
	}
	logger.Warn(msg, attrs...)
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

	urls, err := validateURLs(req.URLs, a.allowPrivateIPs)
	if err != nil {
		return nil, err
	}
	schema, err := validateSchema(req.Schema)
	if err != nil {
		return nil, err
	}
	settings := resolveSettings(req.MaxChars, req.Formats, req.OnlyMainContent, req.ForceFresh, req.Concise && req.MaxTotalChars <= 0, schema, req.Prompt, req.ExtractionDepth)
	selected, names, err := a.selectProviders(req.Provider, req.Providers, settings)
	if err != nil {
		return nil, err
	}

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
	scheduling := true
	for i := range urls {
		select {
		case jobs <- i:
		case <-ctx.Done():
			scheduling = false
		}
		if !scheduling {
			break
		}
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

	valid, err := validateTargetURL(rawURL, a.allowPrivateIPs, "url")
	if err != nil {
		return provider.ExtractResult{}, err
	}
	schema, err := validateSchema(opts.Schema)
	if err != nil {
		return provider.ExtractResult{}, err
	}
	settings := resolveSettings(opts.MaxChars, opts.Formats, opts.OnlyMainContent, opts.ForceFresh, false, schema, opts.Prompt, opts.ExtractionDepth)
	selected, names, err := a.selectProviders("", opts.Providers, settings)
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

func validateTargetURL(raw string, allowPrivate bool, param string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	valid, err := provider.ValidateURL(trimmed)
	if err != nil {
		return "", &InvalidRequestError{
			Param:    param,
			Message:  fmt.Sprintf("invalid url %q: %v", trimmed, err),
			HintText: "provide a valid http(s) URL",
		}
	}
	if !allowPrivate && isNonPublicTargetURL(valid) {
		return "", &InvalidRequestError{
			Param:    param,
			Message:  fmt.Sprintf("url %q targets a private, loopback, link-local, or otherwise non-public host", trimmed),
			HintText: "use a public http(s) URL, or set TRELLIS_ALLOW_PRIVATE_IPS=true to allow private targets",
		}
	}
	return valid, nil
}

// isNonPublicTargetURL rejects literal non-public IPs and localhost hostnames
// without DNS resolution; DNS and dial-time checks stay in providers.
func isNonPublicTargetURL(raw string) bool {
	parsed, err := url.Parse(raw)
	if err != nil {
		return false
	}
	host := strings.TrimSuffix(strings.ToLower(parsed.Hostname()), ".")
	if host == "" {
		return false
	}
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return true
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return false
	}
	addr = addr.Unmap()
	return addr.IsLoopback() || addr.IsPrivate() || addr.IsLinkLocalUnicast() ||
		addr.IsLinkLocalMulticast() || addr.IsUnspecified() || addr.IsMulticast() ||
		addr.IsInterfaceLocalMulticast()
}

func validateURLs(raws []string, allowPrivate bool) ([]string, error) {
	trimmed := make([]string, 0, len(raws))
	for _, raw := range raws {
		if s := strings.TrimSpace(raw); s != "" {
			trimmed = append(trimmed, s)
		}
	}
	if len(trimmed) == 0 {
		return nil, &InvalidRequestError{Param: "urls", Message: "at least one url is required", HintText: "provide 1-20 valid http(s) URLs"}
	}

	urls := make([]string, 0, len(trimmed))
	seen := make(map[string]struct{}, len(trimmed))
	for _, raw := range trimmed {
		valid, err := validateTargetURL(raw, allowPrivate, "urls")
		if err != nil {
			return nil, err
		}
		key, ok := provider.NormalizeURL(valid)
		if !ok {
			key = valid
		}
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		urls = append(urls, valid)
	}
	if len(urls) > MaxURLs {
		return nil, &InvalidRequestError{Param: "urls", Message: fmt.Sprintf("too many urls: maximum is %d", MaxURLs), HintText: fmt.Sprintf("provide at most %d URLs", MaxURLs)}
	}
	return urls, nil
}

func validateSchema(raw json.RawMessage) (json.RawMessage, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, &InvalidRequestError{Param: "schema", Message: "schema must be valid JSON", HintText: "provide a JSON Schema object or boolean schema"}
	}
	var decoded any
	if err := jsonv2.Unmarshal(trimmed, &decoded, jsontext.AllowDuplicateNames(true), jsontext.AllowInvalidUTF8(true)); err != nil {
		return nil, &InvalidRequestError{Param: "schema", Message: "schema must be valid JSON", HintText: "provide a JSON Schema object or boolean schema"}
	}
	switch decoded.(type) {
	case map[string]any, bool:
	default:
		return nil, &InvalidRequestError{Param: "schema", Message: "schema must be a JSON Schema object or boolean", HintText: "provide a JSON Schema object or boolean schema (true/false)"}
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
	return json.Valid(trimmed)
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

// Map discovers URLs for a site across map-capable providers in registry
// order, independent of the extract priority chain.
func (a *Aggregator) Map(ctx context.Context, req MapRequest) (*MapResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	valid, err := validateTargetURL(req.URL, a.allowPrivateIPs, "url")
	if err != nil {
		return nil, err
	}
	selected, _, err := a.selectMapProviders(req.Provider, req.Providers, req)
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
	chainCtx, chainCancel := context.WithTimeout(ctx, a.chainBudget())
	defer chainCancel()
	failures := make([]provider.ErrorInfo, 0, len(selected))
	for _, p := range selected {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		if chainCtx.Err() != nil {
			break
		}
		name := p.Name()
		attemptCtx, cancel := context.WithTimeout(chainCtx, a.timeout+a.retryBudget)
		type mapOutcome struct {
			results []provider.MapResult
			err     error
			elapsed time.Duration
		}
		outcomeCh := make(chan mapOutcome, 1)
		go func() {
			start := time.Now()
			results, err := p.Map(attemptCtx, prepareMapQuery(name, query))
			outcomeCh <- mapOutcome{results: results, err: err, elapsed: time.Since(start)}
		}()
		var (
			results []provider.MapResult
			err     error
			elapsed time.Duration
		)
		select {
		case outcome := <-outcomeCh:
			results, err, elapsed = outcome.results, outcome.err, outcome.elapsed
		case <-ctx.Done():
			cancel()
			return nil, ctx.Err()
		}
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
			logProviderAttemptFailure(a.logger, "map", name, chainCtx, info, elapsed)
			continue
		}
		filtered := filterMapResults(valid, results, maxResults, req.IncludeSubdomains)
		if len(filtered) == 0 {
			info := provider.ErrorInfo{
				Provider: name,
				Code:     provider.ErrorCodeNoContent,
				Message:  "map returned no usable in-scope URLs",
				Hint:     "try another map provider/URL or allow subdomains for broader coverage",
			}
			failures = append(failures, info)
			logProviderAttemptFailure(a.logger, "map", name, chainCtx, info, elapsed)
			continue
		}
		return &MapResponse{URL: valid, Provider: name, Results: filtered}, nil
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, ctxErr
	}
	if len(failures) == 0 {
		if chainErr := chainCtx.Err(); chainErr != nil {
			return nil, chainErr
		}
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

func mapCapsFor(name string) (provider.MapCaps, bool) {
	info, ok := provider.ProviderInfoByName(name)
	if !ok {
		return provider.MapCaps{}, false
	}
	return info.MapCaps, true
}

func prepareMapQuery(name string, query provider.MapQuery) provider.MapQuery {
	caps, known := mapCapsFor(name)
	if !known {
		return query
	}
	if query.Query != "" && !caps.Query {
		query.Query = ""
	}
	if query.IncludeSubdomains && !caps.Subdomains {
		query.IncludeSubdomains = false
	}
	if query.ForceFresh && !caps.ForceFresh {
		query.ForceFresh = false
	}
	return query
}

func missingMapCaps(req MapRequest, caps provider.MapCaps) []string {
	var missing []string
	if req.IncludeSubdomains && !caps.Subdomains {
		missing = append(missing, "include_subdomains")
	}
	if req.ForceFresh && !caps.ForceFresh {
		missing = append(missing, "force_fresh")
	}
	return missing
}

func mapCapabilityHint(missing []string) string {
	return fmt.Sprintf("configure and use a map provider that supports %s such as \"firecrawl\" (TRELLIS_FIRECRAWL_API_KEY), or omit %s", strings.Join(missing, "/"), strings.Join(missing, "/"))
}

func mapProviderEligible(name string, req MapRequest) (bool, []string) {
	caps, known := mapCapsFor(name)
	if !known {
		return true, nil
	}
	missing := missingMapCaps(req, caps)
	return len(missing) == 0, missing
}

func (a *Aggregator) selectMapProviders(providerName string, filter []string, req MapRequest) ([]provider.MapProvider, []string, error) {
	if len(a.providers) == 0 {
		return nil, nil, ErrNoProviders
	}
	if name := strings.TrimSpace(providerName); name != "" && !strings.EqualFold(name, "auto") {
		key := strings.ToLower(name)
		p, ok := a.byName[key]
		if !ok || !a.isConfigured(key) {
			return nil, nil, a.providerLookupError(key, "map")
		}
		mp, ok := p.(provider.MapProvider)
		if !ok {
			return nil, nil, &UnknownProviderError{Name: key, Message: fmt.Sprintf("provider %q does not support map discovery", key)}
		}
		if eligible, missing := mapProviderEligible(mp.Name(), req); !eligible {
			param := ""
			if len(missing) > 0 {
				param = missing[0]
			}
			return nil, nil, &InvalidRequestError{
				Param:    param,
				Message:  fmt.Sprintf("map provider %q does not support %s", mp.Name(), strings.Join(missing, "/")),
				HintText: mapCapabilityHint(missing),
			}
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
		if !ok || !a.isConfigured(key) {
			return nil, nil, a.providerLookupError(key, "map")
		}
		if _, ok := p.(provider.MapProvider); !ok {
			return nil, nil, &UnknownProviderError{Name: key, Message: fmt.Sprintf("provider %q does not support map discovery", key)}
		}
		wanted[key] = struct{}{}
	}
	ordered := a.orderedMapProviders()
	selected := make([]provider.MapProvider, 0, len(ordered))
	names := make([]string, 0, len(ordered))
	skippedCaps := make(map[string]struct{})
	for _, mp := range ordered {
		key := strings.ToLower(strings.TrimSpace(mp.Name()))
		if !a.isConfigured(key) {
			continue
		}
		if len(wanted) > 0 {
			if _, ok := wanted[key]; !ok {
				continue
			}
		}
		if eligible, missing := mapProviderEligible(mp.Name(), req); !eligible {
			for _, m := range missing {
				skippedCaps[m] = struct{}{}
			}
			continue
		}
		selected = append(selected, mp)
		names = append(names, mp.Name())
	}
	if len(selected) == 0 {
		if len(skippedCaps) > 0 {
			missing := make([]string, 0, len(skippedCaps))
			for _, key := range []string{"include_subdomains", "force_fresh"} {
				if _, ok := skippedCaps[key]; ok {
					missing = append(missing, key)
				}
			}
			return nil, nil, &CapabilityError{
				Message:     fmt.Sprintf("no configured map provider supports %s", strings.Join(missing, "/")),
				HintText:    mapCapabilityHint(missing),
				Unavailable: true,
			}
		}
		return nil, nil, ErrNoProviders
	}
	return selected, names, nil
}

// orderedMapProviders returns configured map-capable providers with registry
// map providers first in registry order, followed by custom providers in
// configured order.
func (a *Aggregator) orderedMapProviders() []provider.MapProvider {
	ordered := make([]provider.MapProvider, 0, len(a.providers))
	seen := make(map[string]struct{}, len(a.providers))
	add := func(p provider.ExtractProvider) {
		key := strings.ToLower(strings.TrimSpace(p.Name()))
		if key == "" {
			return
		}
		if _, dup := seen[key]; dup {
			return
		}
		mp, ok := p.(provider.MapProvider)
		if !ok {
			return
		}
		seen[key] = struct{}{}
		ordered = append(ordered, mp)
	}
	for _, name := range provider.MapProviders() {
		key := strings.ToLower(strings.TrimSpace(name))
		if p, ok := a.byName[key]; ok {
			add(p)
		}
	}
	for _, p := range a.providers {
		add(p)
	}
	return ordered
}

// filterMapResults normalizes and deduplicates provider-returned URLs and
// enforces same-host scope, allowing subdomains only when requested.
func filterMapResults(target string, raw []provider.MapResult, maxResults int, includeSubdomains bool) []provider.MapResult {
	parsedTarget, err := url.Parse(target)
	if err != nil {
		return nil
	}
	baseHost := strings.ToLower(parsedTarget.Hostname())
	if baseHost == "" {
		return nil
	}
	out := make([]provider.MapResult, 0, len(raw))
	seen := make(map[string]struct{}, len(raw))
	for _, item := range raw {
		valid, err := provider.ValidateURL(strings.TrimSpace(item.URL))
		if err != nil {
			continue
		}
		parsed, err := url.Parse(valid)
		if err != nil {
			continue
		}
		if !mapHostAllowed(baseHost, strings.ToLower(parsed.Hostname()), includeSubdomains) {
			continue
		}
		key, ok := provider.NormalizeURL(valid)
		if !ok {
			key = valid
		}
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		item.URL = key
		out = append(out, item)
		if maxResults > 0 && len(out) >= maxResults {
			break
		}
	}
	return out
}

func mapHostAllowed(baseHost, candidate string, includeSubdomains bool) bool {
	if baseHost == "" || candidate == "" {
		return false
	}
	base := stripWWWHost(baseHost)
	cand := stripWWWHost(candidate)
	if cand == base {
		return true
	}
	return includeSubdomains && strings.HasSuffix(cand, "."+base)
}

func stripWWWHost(host string) string {
	if rest, ok := strings.CutPrefix(host, "www."); ok && strings.Contains(rest, ".") {
		return rest
	}
	return host
}

type capabilityRequirements struct {
	schema bool
	prompt bool
	json   bool
}

func requirementsFor(settings extractSettings) capabilityRequirements {
	return capabilityRequirements{
		schema: len(settings.schema) > 0,
		prompt: strings.TrimSpace(settings.prompt) != "",
		json:   hasFormat(settings.formats, "json"),
	}
}

func (r capabilityRequirements) missing(caps provider.ExtractCaps) []string {
	var missing []string
	if r.schema && !caps.Schema {
		missing = append(missing, "schema")
	}
	if r.prompt && !caps.Prompt {
		missing = append(missing, "prompt")
	}
	if r.json && !caps.HasFormat(provider.FormatJSON) {
		missing = append(missing, "json")
	}
	return missing
}

func (r capabilityRequirements) requestedMissing() []string {
	return r.missing(provider.ExtractCaps{})
}

func capabilityRequirementLabel(missing []string) string {
	var hasSchema, hasPrompt, hasJSON bool
	for _, m := range missing {
		switch m {
		case "schema":
			hasSchema = true
		case "prompt":
			hasPrompt = true
		case "json":
			hasJSON = true
		}
	}
	var parts []string
	if hasSchema {
		parts = append(parts, "schema")
	}
	if hasPrompt {
		parts = append(parts, "prompt")
	}
	if hasJSON && !hasSchema && !hasPrompt {
		parts = append(parts, "json format")
	}
	if len(parts) == 0 {
		return "requested capabilities"
	}
	return strings.Join(parts, "/")
}

func capabilityHint(missing []string) string {
	return fmt.Sprintf("configure and use \"firecrawl\" with TRELLIS_FIRECRAWL_API_KEY for %s extraction, or retry without schema/prompt/json", capabilityRequirementLabel(missing))
}

func providerSupportsRequirements(name string, reqs capabilityRequirements) (bool, []string) {
	info, ok := provider.ProviderInfoByName(name)
	if !ok {
		// Custom providers (for example test doubles) have no registry caps;
		// leave them eligible rather than guessing their capabilities.
		return true, nil
	}
	missing := reqs.missing(info.ExtractCaps)
	return len(missing) == 0, missing
}

func (a *Aggregator) providerLookupError(key, kind string) error {
	if info, ok := provider.ProviderInfoByName(key); ok {
		if kind == "map" && !info.Map {
			return &UnknownProviderError{Name: key, Message: fmt.Sprintf("provider %q does not support map discovery", key)}
		}
		if kind != "map" && !info.Extract {
			return &UnknownProviderError{Name: key, Message: fmt.Sprintf("provider %q does not support extract", key)}
		}
		hint := "configure this provider's API key or omit the provider to use the fallback chain"
		if kind == "map" {
			hint = "configure this map provider's API key (Firecrawl or Tavily), or omit the provider to use the configured map providers"
		}
		return &CapabilityError{
			Message:     fmt.Sprintf("%s provider %q is not configured", kind, key),
			HintText:    hint,
			Unavailable: true,
		}
	}
	if kind == "map" {
		return &UnknownProviderError{Name: key, Message: fmt.Sprintf("unknown map provider %q", key)}
	}
	return &UnknownProviderError{Name: key}
}

func (a *Aggregator) selectProviders(providerName string, filter []string, settings extractSettings) ([]provider.ExtractProvider, []string, error) {
	if len(a.providers) == 0 {
		return nil, nil, ErrNoProviders
	}
	reqs := requirementsFor(settings)
	if name := strings.TrimSpace(providerName); name != "" && !strings.EqualFold(name, "auto") {
		key := strings.ToLower(name)
		p, ok := a.byName[key]
		if !ok || !a.isConfigured(key) {
			return nil, nil, a.providerLookupError(key, "extract")
		}
		if eligible, missing := providerSupportsRequirements(p.Name(), reqs); !eligible {
			param := ""
			if len(missing) > 0 {
				param = missing[0]
			}
			return nil, nil, &InvalidRequestError{
				Param:    param,
				Message:  fmt.Sprintf("extract provider %q does not support %s", p.Name(), capabilityRequirementLabel(missing)),
				HintText: capabilityHint(missing),
			}
		}
		return []provider.ExtractProvider{p}, []string{p.Name()}, nil
	}

	wanted := make(map[string]struct{}, len(filter))
	for _, raw := range filter {
		key := strings.ToLower(strings.TrimSpace(raw))
		if key == "" {
			continue
		}
		if _, ok := a.byName[key]; !ok || !a.isConfigured(key) {
			return nil, nil, a.providerLookupError(key, "extract")
		}
		wanted[key] = struct{}{}
	}

	selected := make([]provider.ExtractProvider, 0, len(a.providers))
	names := make([]string, 0, len(a.providers))
	for _, p := range a.providers {
		key := strings.ToLower(strings.TrimSpace(p.Name()))
		if !a.isConfigured(key) {
			continue
		}
		if len(wanted) > 0 {
			if _, ok := wanted[key]; !ok {
				continue
			}
		}
		if eligible, _ := providerSupportsRequirements(p.Name(), reqs); !eligible {
			continue
		}
		selected = append(selected, p)
		names = append(names, p.Name())
	}
	if len(selected) == 0 {
		if missing := reqs.requestedMissing(); len(missing) > 0 {
			return nil, nil, &CapabilityError{
				Message:     fmt.Sprintf("no configured extract provider supports %s", capabilityRequirementLabel(missing)),
				HintText:    capabilityHint(missing),
				Unavailable: true,
			}
		}
		return nil, nil, ErrNoProviders
	}
	return selected, names, nil
}

// prepareExtractQuery translates unsupported soft options best-effort and
// reports warnings instead of claiming behavior the provider cannot honor.
func (a *Aggregator) prepareExtractQuery(name, rawURL string, settings extractSettings) (provider.ExtractQuery, []string) {
	q := provider.ExtractQuery{
		URL:             rawURL,
		MaxChars:        settings.maxChars,
		Formats:         settings.formats,
		OnlyMainContent: settings.onlyMainContent,
		ForceFresh:      settings.forceFresh,
		Depth:           settings.extractionDepth,
		Schema:          settings.schema,
		Prompt:          settings.prompt,
	}
	info, known := provider.ProviderInfoByName(name)
	if !known {
		return q, nil
	}
	caps := info.ExtractCaps
	var warnings []string
	if len(caps.Formats) > 0 {
		formats, formatWarnings := translateFormats(name, settings.formats, caps)
		if len(formats) > 0 {
			q.Formats = formats
		}
		warnings = append(warnings, formatWarnings...)
	}
	if !settings.onlyMainContent && !caps.FullPage {
		q.OnlyMainContent = true
		warnings = append(warnings, fmt.Sprintf("provider %q does not support full_page; only main content may be returned", name))
	}
	if settings.forceFresh && !caps.ForceFresh {
		q.ForceFresh = false
		warnings = append(warnings, fmt.Sprintf("provider %q does not support force_fresh; cached upstream content may be returned", name))
	}
	if settings.extractionDepth != "" && !caps.Depth {
		q.Depth = ""
		warnings = append(warnings, fmt.Sprintf("provider %q does not support extraction_depth; using default depth", name))
	}
	return q, warnings
}

func canonicalExtractFormat(raw string) string {
	format := strings.ToLower(strings.TrimSpace(raw))
	if format == "md" {
		return string(provider.FormatMarkdown)
	}
	return format
}

func fallbackExtractFormat(wanted string, caps provider.ExtractCaps) string {
	if wanted == "json" {
		return ""
	}
	var preferences []string
	switch wanted {
	case "html":
		preferences = []string{"markdown", "text"}
	case "text":
		preferences = []string{"markdown", "html"}
	case "markdown":
		preferences = []string{"text", "html"}
	default:
		preferences = []string{"markdown", "text", "html"}
	}
	for _, pref := range preferences {
		if caps.HasFormat(provider.ExtractFormat(pref)) {
			return pref
		}
	}
	for _, existing := range caps.Formats {
		format := strings.ToLower(string(existing))
		if format != "" && format != "json" {
			return format
		}
	}
	return ""
}

func translateFormats(name string, requested []string, caps provider.ExtractCaps) ([]string, []string) {
	out := make([]string, 0, len(requested))
	seen := make(map[string]struct{}, len(requested))
	add := func(format string) {
		if format == "" {
			return
		}
		if _, dup := seen[format]; dup {
			return
		}
		seen[format] = struct{}{}
		out = append(out, format)
	}
	var warnings []string
	for _, raw := range requested {
		format := canonicalExtractFormat(raw)
		if format == "" {
			continue
		}
		if caps.HasFormat(provider.ExtractFormat(format)) {
			add(format)
			continue
		}
		fallback := fallbackExtractFormat(format, caps)
		if fallback == "" {
			warnings = append(warnings, fmt.Sprintf("provider %q does not support format %q; format omitted", name, format))
			continue
		}
		warnings = append(warnings, fmt.Sprintf("provider %q does not support format %q; using %q instead", name, format, fallback))
		add(fallback)
	}
	return out, warnings
}

func (a *Aggregator) extractOne(
	ctx context.Context,
	rawURL string,
	settings extractSettings,
	selected []provider.ExtractProvider,
	names []string,
) (provider.ExtractResult, error) {
	if err := ctx.Err(); err != nil {
		return provider.ExtractResult{}, err
	}
	key := cacheKey(rawURL, settings, names)
	if !settings.forceFresh {
		if cached, ok := a.cache.Get(key); ok {
			return *cached, nil
		}
	}

	state := a.acquireFlight(key, ctx)
	defer a.releaseFlight(key, state)
	resultCh := a.group.DoChan(key, func() (any, error) {
		defer a.finishFlight(key, state)
		if !settings.forceFresh {
			if cached, ok := a.cache.Get(key); ok {
				return cached, nil
			}
		}
		result, err := a.runProviders(state.ctx, rawURL, settings, selected)
		if err != nil {
			return nil, err
		}
		if !settings.forceFresh {
			a.cache.Set(key, result, a.cacheTTL)
		}
		return result, nil
	})
	if a.afterSingleflightJoin != nil {
		a.afterSingleflightJoin()
	}
	select {
	case res := <-resultCh:
		if res.Err != nil {
			return provider.ExtractResult{}, res.Err
		}
		return *res.Val.(*provider.ExtractResult), nil
	case <-ctx.Done():
		return provider.ExtractResult{}, ctx.Err()
	}
}

func (a *Aggregator) acquireFlight(key string, parent context.Context) *inflightChain {
	a.inflightMu.Lock()
	defer a.inflightMu.Unlock()
	if state := a.inflight[key]; state != nil {
		state.refs++
		return state
	}
	ctx, cancel := a.chainContext(parent)
	state := &inflightChain{ctx: ctx, cancel: cancel, refs: 1}
	if a.inflight == nil {
		a.inflight = make(map[string]*inflightChain)
	}
	a.inflight[key] = state
	return state
}

func (a *Aggregator) releaseFlight(key string, state *inflightChain) {
	a.inflightMu.Lock()
	state.refs--
	if state.refs > 0 {
		a.inflightMu.Unlock()
		return
	}
	forgot := false
	if a.inflight[key] == state {
		delete(a.inflight, key)
		forgot = true
	}
	state.cancel()
	if forgot {
		// Forget before releasing inflightMu so a fresh caller cannot register a
		// new flight and rejoin the canceled singleflight call in the window
		// between deleting the map entry and forgetting the group key.
		a.group.Forget(key)
	}
	a.inflightMu.Unlock()
}

func (a *Aggregator) finishFlight(key string, state *inflightChain) {
	a.inflightMu.Lock()
	if a.inflight[key] == state {
		delete(a.inflight, key)
	}
	a.inflightMu.Unlock()
	state.cancel()
}

func (a *Aggregator) runProviders(
	chainCtx context.Context,
	rawURL string,
	settings extractSettings,
	selected []provider.ExtractProvider,
) (*provider.ExtractResult, error) {
	if a.statusProbe != nil && needsStatusProbe(selected) {
		probeCtx, cancel := context.WithTimeout(chainCtx, statusProbeTimeout)
		status, err := a.statusProbe.ProbeTargetStatus(probeCtx, rawURL)
		cancel()
		if err == nil && (status == http.StatusNotFound || status == http.StatusGone) {
			info := provider.ErrorInfo{
				Provider: "native",
				Code:     provider.ErrorCodeNotFound,
				Message:  fmt.Sprintf("status preflight: target returned HTTP %d", status),
				Hint:     "verify the URL; not-found pages are rejected by status preflight before running hosted extractors",
			}
			return nil, newProviderFailures([]provider.ErrorInfo{info})
		}
	}
	failures := make([]provider.ErrorInfo, 0, len(selected))
	schemaRequested := len(settings.schema) > 0
	for _, p := range selected {
		if err := chainCtx.Err(); err != nil {
			if len(failures) == 0 {
				return nil, err
			}
			break
		}
		name := p.Name()
		query, capabilityWarnings := a.prepareExtractQuery(name, rawURL, settings)
		attemptCtx, cancel := context.WithTimeout(chainCtx, a.timeout+a.retryBudget)
		start := time.Now()
		res, err := p.Extract(attemptCtx, query)
		latency := time.Since(start)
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
			logProviderAttemptFailure(a.logger, "extract", name, chainCtx, info, latency)
			continue
		}
		hasJSON := validJSONPayload(res.JSON)
		if len(res.JSON) > 0 && !hasJSON {
			res.JSON = nil
			capabilityWarnings = append(capabilityWarnings, "unusable JSON output discarded")
		}
		if schemaRequested && !hasJSON {
			info := provider.ErrorInfo{
				Provider: name,
				Code:     provider.ErrorCodeNoContent,
				Message:  "schema extraction returned no JSON",
				Hint:     "try another schema-capable provider such as firecrawl or retry with another URL",
			}
			failures = append(failures, info)
			logProviderAttemptFailure(a.logger, "extract", name, chainCtx, info, latency)
			continue
		}
		if hasJSON && strings.TrimSpace(res.Content) == "" {
			res.Content = compactJSONString(res.JSON)
		}
		targetURL := res.URL
		if targetURL == "" {
			targetURL = rawURL
		}
		if !hasJSON && isSoftNotFoundPage(res.Title, res.Content) {
			info := provider.ErrorInfo{
				Provider: name,
				Code:     provider.ErrorCodeNotFound,
				Message:  "soft 404 page rejected: extracted page reports not found",
				Hint:     "verify the URL is correct or try another URL/provider; not-found error pages are rejected",
			}
			failures = append(failures, info)
			logProviderAttemptFailure(a.logger, "extract", name, chainCtx, info, latency)
			continue
		}
		if !hasJSON {
			quality := AnalyzeQuality(res.Content, targetURL)
			runeLen := utf8.RuneCountInString(strings.TrimSpace(res.Content))
			allowCappedShort := quality.Reason == "content too short" &&
				settings.maxChars > 0 && (res.Truncated || runeLen >= settings.maxChars)
			if quality.IsAntiBot || strings.TrimSpace(res.Content) == "" || (quality.Score < lowQualityCutoff && !allowCappedShort) {
				info := provider.ErrorInfo{
					Provider: name,
					Code:     provider.ErrorCodeNoContent,
					Message:  "low quality content rejected: " + quality.Reason,
					Hint:     "try another provider/URL or force_fresh; anti-bot, empty, and too-short pages are rejected",
				}
				failures = append(failures, info)
				logProviderAttemptFailure(a.logger, "extract", name, chainCtx, info, latency)
				continue
			}
		}

		res.Provider = name
		res.URL = targetURL
		if content, did := provider.Truncate(res.Content, settings.maxChars); did {
			res.Content = content
			res.Truncated = true
		}
		if strings.TrimSpace(res.Content) == "" {
			info := provider.ErrorInfo{
				Provider: name,
				Code:     provider.ErrorCodeNoContent,
				Message:  "low quality content rejected: content empty after truncation",
				Hint:     "try another provider/URL or force_fresh; anti-bot, empty, and too-short pages are rejected",
			}
			failures = append(failures, info)
			logProviderAttemptFailure(a.logger, "extract", name, chainCtx, info, latency)
			continue
		}
		if res.Title == "" {
			res.Title = titleFromContent(res.Content)
		}
		res.Warnings = mergeWarnings(res.Warnings, capabilityWarnings)
		scanText := strings.Join([]string{res.Title, res.Description, res.Content, string(res.JSON)}, "\n")
		res.Warnings = mergeWarnings(res.Warnings, AnalyzeInjection(scanText))
		return &res, nil
	}
	return nil, newProviderFailures(failures)
}

func needsStatusProbe(selected []provider.ExtractProvider) bool {
	for _, p := range selected {
		if p == nil || strings.EqualFold(strings.TrimSpace(p.Name()), "native") {
			continue
		}
		if aware, ok := p.(provider.TargetStatusAware); ok && aware.ReportsTargetStatus() {
			continue
		}
		return true
	}
	return false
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

// applyTotalCharsLimit caps the combined content and JSON runes across results
// in request order. JSON is never partially truncated: when it does not fit
// the remaining budget it is dropped with a warning and Truncated marker.
func applyTotalCharsLimit(results []provider.ExtractResult, maxTotal int) {
	remaining := maxTotal
	for i := range results {
		r := &results[i]
		hasJSON := validJSONPayload(r.JSON)
		if len(r.JSON) > 0 && !hasJSON {
			r.JSON = nil
			r.Warnings = mergeWarnings(r.Warnings, []string{"unusable JSON output discarded"})
		}
		if hasJSON {
			jsonRunes := utf8.RuneCountInString(string(r.JSON))
			if jsonRunes > remaining {
				r.JSON = nil
				r.Truncated = true
				r.Warnings = mergeWarnings(r.Warnings, []string{"dropped JSON output: max_total_chars budget exceeded"})
			} else {
				remaining -= jsonRunes
			}
		}
		if remaining <= 0 {
			hadContent := strings.TrimSpace(r.Content) != ""
			r.Content = ""
			if hadContent {
				r.Truncated = true
			}
			continue
		}
		if content, did := provider.Truncate(r.Content, remaining); did {
			r.Content = content
			r.Truncated = true
			remaining -= utf8.RuneCountInString(content)
			if remaining < 0 {
				remaining = 0
			}
			continue
		}
		remaining -= utf8.RuneCountInString(r.Content)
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

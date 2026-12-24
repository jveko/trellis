// Package provider defines the search and extraction provider contracts and
// the shared, key-pooling HTTP machinery.
package provider

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"math/rand/v2"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jveko/trellis/internal/health"
	"github.com/jveko/trellis/internal/keypool"
	"github.com/jveko/trellis/internal/reqid"
)

// HTTPError is a sanitized upstream failure. It never contains credentials.
type HTTPError struct {
	Provider     string
	Status       int
	Body         string
	Retryable    bool
	RetryAfter   time.Duration
	UpstreamCode string
	RequestID    string
	Param        string
	// TargetStatus is set when the upstream reported an HTTP error from the
	// target page itself (rather than from the provider API). It lets
	// classification produce safe target-oriented guidance without making
	// provider retry/breaker logic treat the target status as an API fault.
	TargetStatus int
}

// Unwrap maps an HTTPError to the matching typed sentinel so callers can use
// errors.Is without parsing messages or bodies.
func (e *HTTPError) Unwrap() error {
	if e == nil {
		return nil
	}
	lower := strings.ToLower(e.Body)
	switch {
	case strings.Contains(lower, "circuit open"):
		return ErrCircuitOpen
	case e.Status == http.StatusPaymentRequired, e.Status == 432, e.Status == 433:
		return ErrQuotaExhausted
	case e.Status == http.StatusTooManyRequests:
		if isTerminalQuotaBody(lower) {
			return ErrQuotaExhausted
		}
		if e.Retryable {
			return ErrRateLimited
		}
		return nil
	case e.Status == 434:
		if e.Retryable {
			return ErrRateLimited
		}
		return nil
	case e.Status >= 500 && e.Retryable:
		return ErrUpstreamUnavailable
	default:
		return nil
	}
}

func (e *HTTPError) Error() string {
	switch {
	case e.Status == 0:
		return fmt.Sprintf("%s: %s", e.Provider, e.Body)
	case e.Body == "":
		return fmt.Sprintf("%s: HTTP %d", e.Provider, e.Status)
	default:
		return fmt.Sprintf("%s: HTTP %d: %s", e.Provider, e.Status, e.Body)
	}
}

// IsExhaustedStatus reports whether an HTTP status means credit exhaustion or
// rate limiting for the named provider (mysearch EXHAUSTED_STATUS table).
func IsExhaustedStatus(providerName string, status int) bool {
	switch providerName {
	case "firecrawl", "exa", "epochal", "parallel", "you":
		return status == http.StatusPaymentRequired || status == http.StatusTooManyRequests
	case "tavily":
		return status == http.StatusTooManyRequests || status == 432 || status == 433
	default:
		return status == http.StatusPaymentRequired || status == http.StatusTooManyRequests
	}
}

const (
	defaultMaxAttempts       = 3
	maxRateLimitRetries      = 3
	maxResponseBytes         = 8 << 20
	maxErrorBodyLen          = 240
	defaultRateLimitCooldown = 60 * time.Second
	exhaustedCooldown        = 60 * time.Second
	maxCooldown              = 10 * time.Minute
	defaultBackoffBase       = 50 * time.Millisecond
	maxBackoff               = time.Second
)

// pacingPolicy bounds proactive request pacing for one provider. ratePerSec is
// the token refill rate, burst is the bucket capacity, and concurrency caps
// in-flight HTTP requests across the process.
type pacingPolicy struct {
	ratePerSec  float64
	burst       float64
	concurrency int
}

var defaultPacingPolicy = pacingPolicy{ratePerSec: 20, burst: 20, concurrency: 16}

const (
	// maxPacingKeyScale bounds the per-pool pacing multiplier for large key
	// sets, and maxPacingConcurrency bounds total in-flight provider calls.
	maxPacingKeyScale    = 8
	maxPacingConcurrency = 64
)

var defaultPacingPolicies = map[string]pacingPolicy{
	"firecrawl": {ratePerSec: 10.0 / 60.0, burst: 10, concurrency: 2},
	"exa":       {ratePerSec: 10, burst: 10, concurrency: 8},
	"epochal":   {ratePerSec: 10, burst: 10, concurrency: 8},
	"tavily":    {ratePerSec: 100.0 / 60.0, burst: 100, concurrency: 8},
	"you":       {ratePerSec: 10, burst: 10, concurrency: 8},
	"parallel":  {ratePerSec: 600.0 / 60.0, burst: 600, concurrency: 16},
	"jina":      {ratePerSec: 500.0 / 60.0, burst: 500, concurrency: 4},
	// Keyless Jina shares a 20 RPM window with no extra burst: starting the
	// bucket at 1 spaces requests so a batch cannot exhaust the window at once.
	"jina-keyless": {ratePerSec: 20.0 / 60.0, burst: 1, concurrency: 2},
	"native":       {ratePerSec: 5, burst: 5, concurrency: 8},
}

type teamCooldownKey struct {
	pool *keypool.Pool
	name string
}

var (
	pacingDisabled atomic.Bool
	pacingMu       sync.RWMutex
	pacingOverride = map[string]pacingPolicy{}
	pacingBuckets  = map[pacingBucketKey]*pacingBucket{}
	pacingBucketMu sync.Mutex
	semaphores     = map[semaphoreKey]chan struct{}{}
	semaphoreMu    sync.Mutex
	teamCooldownMu sync.Mutex
	teamCooldowns  = map[teamCooldownKey]time.Time{}
)

func normalizeProviderName(name string) string {
	return strings.ToLower(strings.TrimSpace(name))
}

// scalePacingPolicy multiplies a per-key pacing policy by the pool's key
// count (up to maxPacingKeyScale) and caps total in-flight concurrency.
func scalePacingPolicy(policy pacingPolicy, keys int) pacingPolicy {
	if keys < 1 {
		return policy
	}
	scale := min(keys, maxPacingKeyScale)
	policy.ratePerSec *= float64(scale)
	policy.burst *= float64(scale)
	policy.concurrency = min(policy.concurrency*scale, maxPacingConcurrency)
	return policy
}

func providerPacingPolicy(name string) pacingPolicy {
	key := normalizeProviderName(name)
	pacingMu.RLock()
	override, ok := pacingOverride[key]
	pacingMu.RUnlock()
	if ok {
		return override
	}
	if policy, ok := defaultPacingPolicies[key]; ok {
		return policy
	}
	return defaultPacingPolicy
}

// DisablePacing turns off token-bucket rate waits (concurrency limits remain
// enforced). It is intended for tests and tightly controlled batch runs.
func DisablePacing() { pacingDisabled.Store(true) }

// EnablePacing restores token-bucket pacing (the default).
func EnablePacing() { pacingDisabled.Store(false) }

// SetProviderPacingForTest overrides one provider's pacing policy at runtime.
// ratePerSecond is tokens per second, burst is bucket capacity (at least 1),
// and concurrency caps in-flight requests. Call ResetProviderPacingForTest when
// done to restore the production policy.
func SetProviderPacingForTest(name string, ratePerSecond float64, burst, concurrency int) {
	if ratePerSecond <= 0 {
		ratePerSecond = defaultPacingPolicy.ratePerSec
	}
	if burst < 1 {
		burst = 1
	}
	if concurrency < 1 {
		concurrency = 1
	}
	key := normalizeProviderName(name)
	pacingMu.Lock()
	pacingOverride[key] = pacingPolicy{ratePerSec: ratePerSecond, burst: float64(burst), concurrency: concurrency}
	pacingMu.Unlock()
}

// ResetProviderPacingForTest clears pacing overrides and runtime pacing state.
func ResetProviderPacingForTest() {
	pacingMu.Lock()
	pacingOverride = map[string]pacingPolicy{}
	pacingMu.Unlock()
	pacingBucketMu.Lock()
	pacingBuckets = map[pacingBucketKey]*pacingBucket{}
	pacingBucketMu.Unlock()
	semaphoreMu.Lock()
	semaphores = map[semaphoreKey]chan struct{}{}
	semaphoreMu.Unlock()
}

type pacingBucketKey struct {
	pool  *keypool.Pool
	name  string
	rate  float64
	burst float64
}

type pacingBucket struct {
	mu     sync.Mutex
	tokens float64
	last   time.Time
}

// take consumes one token from the bucket, waiting context-aware for a refill
// when the bucket is empty.
func (b *pacingBucket) take(ctx context.Context, ratePerSec, burst float64) error {
	if ratePerSec <= 0 || burst < 1 {
		return nil
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		b.mu.Lock()
		now := time.Now()
		if b.last.IsZero() {
			b.last = now
			b.tokens = burst
		}
		if elapsed := now.Sub(b.last).Seconds(); elapsed > 0 {
			b.tokens = math.Min(burst, b.tokens+elapsed*ratePerSec)
			b.last = now
		}
		if b.tokens >= 1 {
			b.tokens--
			b.mu.Unlock()
			return nil
		}
		wait := time.Duration((1 - b.tokens) / ratePerSec * float64(time.Second))
		b.mu.Unlock()
		if wait < time.Millisecond {
			wait = time.Millisecond
		}
		timer := time.NewTimer(wait)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		}
	}
}

func takePacingToken(ctx context.Context, name string, pool *keypool.Pool, policy pacingPolicy) error {
	if !pacingDisabled.Load() {
		key := pacingBucketKey{
			pool:  pool,
			name:  normalizeProviderName(name),
			rate:  policy.ratePerSec,
			burst: policy.burst,
		}
		pacingBucketMu.Lock()
		bucket := pacingBuckets[key]
		if bucket == nil {
			bucket = &pacingBucket{}
			pacingBuckets[key] = bucket
		}
		pacingBucketMu.Unlock()
		if err := bucket.take(ctx, policy.ratePerSec, policy.burst); err != nil {
			return err
		}
	}
	return nil
}

type semaphoreKey struct {
	name        string
	concurrency int
}

func semaphoreFor(name string, concurrency int) chan struct{} {
	if concurrency < 1 {
		concurrency = 1
	}
	key := semaphoreKey{name: normalizeProviderName(name), concurrency: concurrency}
	semaphoreMu.Lock()
	defer semaphoreMu.Unlock()
	sem := semaphores[key]
	if sem == nil {
		sem = make(chan struct{}, concurrency)
		semaphores[key] = sem
	}
	return sem
}

func acquireSemaphore(ctx context.Context, name string, concurrency int) (func(), error) {
	sem := semaphoreFor(name, concurrency)
	select {
	case sem <- struct{}{}:
		var once sync.Once
		return func() { once.Do(func() { <-sem }) }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func acquireRequestSlot(ctx context.Context, name string, pool *keypool.Pool) (func(), error) {
	return AcquireSlotForPool(ctx, name, pool)
}

// AcquireSlot reserves one paced concurrency slot for a keyless provider call
// (for providers such as keyless Jina or native that do not use a
// keypool.Pool). Keyless pacing uses a process-wide bucket per provider name,
// separate from per-pool buckets used by DoWithKeysOpts. The returned release
// func must be called when the request finishes.
func AcquireSlot(ctx context.Context, providerName string) (func(), error) {
	return AcquireSlotForPool(ctx, providerName, nil)
}

// AcquireSlotForPool reserves one paced concurrency slot sharing the per-pool
// pacing bucket and per-provider concurrency semaphore used by DoWithKeysOpts
// for pool. It is intended for providers that manage key acquisition
// themselves while still honoring the same pacing as pooled calls. The
// returned release func must be called when the request finishes.
func AcquireSlotForPool(ctx context.Context, providerName string, pool *keypool.Pool) (func(), error) {
	if ctx == nil {
		ctx = context.Background()
	}
	policy := providerPacingPolicy(providerName)
	if pool != nil {
		policy = scalePacingPolicy(policy, pool.Len())
	}
	if err := takePacingToken(ctx, providerName, pool, policy); err != nil {
		return nil, err
	}
	return acquireSemaphore(ctx, providerName, policy.concurrency)
}

func activeTeamCooldown(name string, pool *keypool.Pool) time.Duration {
	key := teamCooldownKey{pool: pool, name: normalizeProviderName(name)}
	teamCooldownMu.Lock()
	defer teamCooldownMu.Unlock()
	until := teamCooldowns[key]
	if until.IsZero() {
		return 0
	}
	remaining := time.Until(until)
	if remaining <= 0 {
		delete(teamCooldowns, key)
		return 0
	}
	return remaining
}

func recordTeamCooldown(name string, pool *keypool.Pool, cooldown time.Duration) {
	if cooldown <= 0 {
		return
	}
	key := teamCooldownKey{pool: pool, name: normalizeProviderName(name)}
	until := time.Now().Add(cooldown)
	teamCooldownMu.Lock()
	if until.After(teamCooldowns[key]) {
		teamCooldowns[key] = until
	}
	teamCooldownMu.Unlock()
}

// ResetTeamCooldown clears provider-wide cooldowns for name (or all
// provider-wide cooldowns when name is empty). Cooldowns are scoped per key
// pool so each running provider instance enforces its team quota without
// parallel instances or tests interfering.
func ResetTeamCooldown(providerName string) {
	key := normalizeProviderName(providerName)
	teamCooldownMu.Lock()
	if key == "" {
		teamCooldowns = map[teamCooldownKey]time.Time{}
	} else {
		for existing := range teamCooldowns {
			if existing.name == key {
				delete(teamCooldowns, existing)
			}
		}
	}
	teamCooldownMu.Unlock()
}

func teamCooldownError(name string, wait time.Duration) *HTTPError {
	if wait < time.Millisecond {
		wait = time.Millisecond
	}
	return &HTTPError{
		Provider:   name,
		Status:     http.StatusTooManyRequests,
		Body:       fmt.Sprintf("provider team cooldown active; retry after %ds", int(math.Ceil(wait.Seconds()))),
		Retryable:  true,
		RetryAfter: wait,
	}
}

func backoffDelay(attempt int, opts DoOptions) time.Duration {
	if opts.DisableBackoff {
		return 0
	}
	base := opts.BackoffBase
	if base <= 0 {
		base = defaultBackoffBase
	}
	delay := base
	for range attempt {
		if delay >= maxBackoff {
			delay = maxBackoff
			break
		}
		delay *= 2
	}
	if delay > maxBackoff {
		delay = maxBackoff
	}
	// Positive jitter in [0, delay/2] keeps the nominal base delay as a
	// minimum while still spreading retries. The final delay respects the cap.
	if extra := delay / 2; extra > 0 {
		delay += time.Duration(rand.Int64N(int64(extra) + 1))
	}
	if delay > maxBackoff {
		delay = maxBackoff
	}
	return delay
}

// sleepBackoff waits before the next attempt; false means the context ended.
func sleepBackoff(ctx context.Context, attempt int, opts DoOptions) bool {
	return sleepBackoffAfter(ctx, attempt, opts, 0)
}

// sleepBackoffAfter waits the exponential backoff delay or retryAfter when the
// server supplied a longer Retry-After hint. DisableBackoff skips the wait
// entirely. False means the context ended.
func sleepBackoffAfter(ctx context.Context, attempt int, opts DoOptions, retryAfter time.Duration) bool {
	if opts.DisableBackoff {
		return ctx.Err() == nil
	}
	delay := backoffDelay(attempt, opts)
	if retryAfter > delay {
		delay = retryAfter
	}
	if delay <= 0 {
		return ctx.Err() == nil
	}
	if ctx.Err() != nil {
		return false
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-ctx.Done():
		return false
	}
}

// newHTTPError builds a sanitized HTTPError and extracts upstream metadata
// from JSON bodies and common request-id response headers.
func newHTTPError(name string, status int, body []byte, key string, header http.Header, retryable bool, retryAfter time.Duration) *HTTPError {
	err := &HTTPError{
		Provider:   name,
		Status:     status,
		Body:       bodySnippet(body, key),
		Retryable:  retryable,
		RetryAfter: retryAfter,
	}
	upstreamCode, requestID, param := extractBodyMetadata(string(body))
	if requestID == "" {
		requestID = requestIDFromHeader(header)
	}
	err.UpstreamCode = redactMetadata(upstreamCode, key)
	err.RequestID = redactMetadata(requestID, key)
	err.Param = redactMetadata(param, key)
	return err
}

func requestIDFromHeader(header http.Header) string {
	if header == nil {
		return ""
	}
	for _, name := range []string{"X-Request-ID", "Request-ID", "X-Trace-ID", "X-Amzn-Requestid"} {
		if value := strings.TrimSpace(header.Get(name)); value != "" {
			return value
		}
	}
	return ""
}

func redactMetadata(value, secret string) string {
	if value == "" {
		return ""
	}
	if secret != "" {
		value = strings.ReplaceAll(value, secret, "[redacted]")
	}
	return sanitizeMetadataValue(value)
}

// RedactKey removes every occurrence of key from text and truncates the result
// to the shared error-body limit using rune-safe body snippet semantics.
// Adapters use it to sanitize provider-supplied messages surfaced from 2xx
// response envelopes before returning them as errors.
func RedactKey(text, key string) string {
	text = strings.TrimSpace(text)
	if key != "" {
		text = strings.ReplaceAll(text, key, "[redacted]")
	}
	if truncated, cut := Truncate(text, maxErrorBodyLen); cut {
		text = truncated + "..."
	}
	return text
}

// NewHTTPClient returns the shared client used for provider API requests. It
// keeps a large idle connection pool and prefers HTTP/2 so fan-out reuses
// connections instead of reconnecting per request.
func NewHTTPClient() *http.Client {
	transport := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           (&net.Dialer{Timeout: 3 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          256,
		MaxIdleConnsPerHost:   32,
		MaxConnsPerHost:       64,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   3 * time.Second,
		ExpectContinueTimeout: time.Second,
		ReadBufferSize:        32 << 10,
		WriteBufferSize:       32 << 10,
	}
	return &http.Client{Transport: transport}
}

func requestLogAttrs(ctx context.Context, attrs []any) []any {
	if id := reqid.FromContext(ctx); id != "" {
		attrs = append(attrs, "request_id", id)
	}
	return attrs
}

func logWarn(ctx context.Context, logger *slog.Logger, msg string, attrs ...any) {
	if logger == nil {
		return
	}
	logger.Warn(msg, requestLogAttrs(ctx, attrs)...)
}

func logDebug(ctx context.Context, logger *slog.Logger, msg string, attrs ...any) {
	if logger == nil {
		return
	}
	logger.Debug(msg, requestLogAttrs(ctx, attrs)...)
}

// DoOptions tunes key rotation and breaker integration for one provider call.
type DoOptions struct {
	// MaxAttempts caps how many keys are tried (default 3).
	MaxAttempts int
	// StopOnTimeout makes a 408 or 504 return immediately instead of trying
	// another key (extract fails over to the next provider instead).
	StopOnTimeout bool
	// Breaker is an optional per-provider circuit breaker.
	Breaker *health.CircuitBreaker
	// ForbiddenTerminal makes 403 a non-retryable, non-key-penalizing error.
	ForbiddenTerminal bool
	// RetryAfterHeader optionally names an alternate rate-limit reset header
	// whose first comma-separated value is delta seconds (for example Brave's
	// X-RateLimit-Reset).
	RetryAfterHeader string
	// RetryAfterUnixHeader optionally names an alternate rate-limit reset
	// header whose first value is Unix epoch seconds (for example You.com's
	// X-RateLimit-Reset).
	RetryAfterUnixHeader string
	// DefaultCooldown overrides the fallback cooldown when a 429 response has
	// no usable retry header (default 60s).
	DefaultCooldown time.Duration
	// RateLimitTerminal classifies a 429 response as a terminal quota/plan
	// stop that must not be retried or cooled.
	RateLimitTerminal func(status int, body []byte) bool
	// KeyQuota reports whether an exhausted/quota status (402/429/432/433)
	// applies only to the current key. Returning true exhausts the current key
	// and continues key rotation without recording a team cooldown.
	KeyQuota func(status int, body []byte) bool
	// TerminalCooldown reports cooldowns for terminal responses intercepted by
	// RateLimitTerminal or ForbiddenTerminal before returning the terminal
	// error. A positive team duration records a provider-pool cooldown when a
	// pool exists; a positive key duration exhausts the current key without a
	// strike. No key strike is recorded and the hook is never double-applied.
	TerminalCooldown func(status int, body []byte) (team, key time.Duration)
	// AuthFailure optionally classifies provider-specific auth failures
	// (for example Brave 422 SUBSCRIPTION_TOKEN_INVALID or xAI 400 bad key).
	AuthFailure func(status int, body []byte) bool
	// TeamCooldown is an opt-in for pools whose keys share one provider team
	// or account limit: a 429/exhausted response then cools down the whole
	// provider name (not just the current key) and stops retrying so callers
	// can fail over to another provider. Key-per-account pools leave it false
	// so only the affected key is cooled and rotated.
	TeamCooldown bool
	// BackoffBase overrides the base delay for 5xx/transport/read exponential
	// backoff between key attempts (0 uses the default 50ms).
	BackoffBase time.Duration
	// DisableBackoff turns off inter-attempt 5xx/transport/read backoff.
	DisableBackoff bool
	// ResponseError optionally inspects a decoded 2xx response before success
	// accounting (for providers that report failures inside HTTP-200
	// envelopes). Returning non-nil skips key/breaker success and applies the
	// returned HTTPError's effective status through the normal error path.
	ResponseError func() *HTTPError
	// ResponseRetryAfter optionally extracts a retry delay from an error
	// response status and body (for providers that return retry hints inside
	// the JSON envelope). It is consulted for 429/exhausted cooldowns and
	// 408/504/5xx retry backoff when no header or ResponseError RetryAfter hint
	// is present.
	ResponseRetryAfter func(status int, body []byte) time.Duration
	// Logger receives provider retry, cooldown, and circuit-breaker events.
	Logger *slog.Logger
}

// DoWithKeys sends a provider request using pooled API keys with default
// options (up to three keys, circuit breaker optional).
func DoWithKeys[T any](
	ctx context.Context,
	name string,
	client *http.Client,
	keys *keypool.Pool,
	newRequest func(context.Context, string) (*http.Request, error),
	out *T,
) error {
	return DoWithKeysOpts(ctx, name, client, keys, DoOptions{}, newRequest, out)
}

// DoWithKeysOpts sends a provider request using pooled API keys. It rotates to
// the next key on rate limits, credit exhaustion, auth failures, timeouts, and
// 5xx/transport errors. Requests are paced by a per-provider token bucket keyed
// by pool and a process-wide per-provider concurrency semaphore. Only
// credential/auth faults strike a key's failure count (2^fails seconds,
// disabled for the re-enable window after three strikes); 429 and exhausted
// statuses cool a key for 60s (or Retry-After) without a strike, while 5xx,
// transport, read, and timeout failures rotate keys and back off (5xx,
// transport, and read errors exponentially with jitter) without penalizing the
// key. Success resets failure count and cooldown. With TeamCooldown a
// provider-wide cooldown blocks further attempts and subsequent calls until it
// expires.
func DoWithKeysOpts[T any](
	ctx context.Context,
	name string,
	client *http.Client,
	keys *keypool.Pool,
	opts DoOptions,
	newRequest func(context.Context, string) (*http.Request, error),
	out *T,
) error {
	if client == nil {
		return fmt.Errorf("%s: HTTP client is not configured", name)
	}
	if keys == nil || keys.Len() == 0 {
		return fmt.Errorf("%s: %w", name, ErrNoKeys)
	}
	attempts := opts.MaxAttempts
	if attempts <= 0 {
		attempts = defaultMaxAttempts
	}
	if attempts > keys.Len() {
		attempts = keys.Len()
	}
	breaker := opts.Breaker
	rateLimitRetries := 0
	for {
		if wait := activeTeamCooldown(name, keys); wait > 0 {
			logDebug(ctx, opts.Logger, "provider team cooldown active", "provider", name, "cooldown", wait)
			return teamCooldownError(name, wait)
		}
		var lastErr error
	attemptsLoop:
		for attempt := range attempts {
			if wait := activeTeamCooldown(name, keys); wait > 0 {
				logDebug(ctx, opts.Logger, "provider team cooldown active", "provider", name, "cooldown", wait)
				return teamCooldownError(name, wait)
			}
			if breaker != nil {
				if ok, retryAfter := breaker.Allow(); !ok {
					logWarn(ctx, opts.Logger, "provider circuit open", "provider", name, "retry_after", retryAfter)
					if lastErr != nil {
						return lastErr
					}
					return &HTTPError{
						Provider:   name,
						Status:     http.StatusServiceUnavailable,
						Body:       fmt.Sprintf("circuit open; retry after %ds", int(retryAfter.Seconds()+0.999)),
						Retryable:  true,
						RetryAfter: retryAfter,
					}
				}
			}
			idx, key, version, ok := keys.AcquireLease()
			if !ok {
				if breaker != nil {
					breaker.ReleaseProbe()
				}
				if keys.Len() == 0 {
					return fmt.Errorf("%s: %w", name, ErrNoKeys)
				}
				if lastErr == nil {
					wait := keys.RetryAfter()
					logDebug(ctx, opts.Logger, "provider keys cooling down", "provider", name, "retry_after", wait)
					lastErr = &HTTPError{
						Provider:   name,
						Status:     http.StatusTooManyRequests,
						Body:       "all API keys are cooling down",
						Retryable:  true,
						RetryAfter: wait,
					}
				}
				break attemptsLoop
			}
			req, err := newRequest(ctx, key)
			if err != nil {
				if breaker != nil {
					breaker.ReleaseProbe()
				}
				return fmt.Errorf("%s: build request: %w", name, err)
			}
			release, err := acquireRequestSlot(ctx, name, keys)
			if err != nil {
				if breaker != nil {
					breaker.ReleaseProbe()
				}
				if ctxErr := ctx.Err(); ctxErr != nil {
					return fmt.Errorf("%s: %w", name, ctxErr)
				}
				return fmt.Errorf("%s: acquire request slot: %w", name, err)
			}
			resp, err := client.Do(req)
			if err != nil {
				release()
				if ctxErr := ctx.Err(); ctxErr != nil {
					if breaker != nil {
						breaker.ReleaseProbe()
					}
					return fmt.Errorf("%s: %w", name, ctxErr)
				}
				if breaker != nil {
					breaker.RecordOutcome(0, true)
				}
				lastErr = fmt.Errorf("%s: request failed: %w", name, err)
				if attempt+1 < attempts {
					if !sleepBackoff(ctx, attempt, opts) {
						return lastErr
					}
					logDebug(ctx, opts.Logger, "provider request failed; retrying", "provider", name, "attempt", attempt+1)
				}
				continue
			}
			body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
			_ = resp.Body.Close()
			release()
			if readErr != nil {
				if ctxErr := ctx.Err(); ctxErr != nil {
					if breaker != nil {
						breaker.ReleaseProbe()
					}
					return fmt.Errorf("%s: %w", name, ctxErr)
				}
				if breaker != nil {
					breaker.RecordOutcome(0, true)
				}
				lastErr = fmt.Errorf("%s: read response: %w", name, readErr)
				if attempt+1 < attempts {
					if !sleepBackoff(ctx, attempt, opts) {
						return lastErr
					}
					logDebug(ctx, opts.Logger, "provider request failed; retrying", "provider", name, "attempt", attempt+1)
				}
				continue
			}
			if len(body) > maxResponseBytes {
				if resp.StatusCode >= 200 && resp.StatusCode < 300 {
					if breaker != nil {
						breaker.ReleaseProbe()
					}
					return fmt.Errorf("%s: response body exceeds %d bytes", name, maxResponseBytes)
				}
				body = body[:maxResponseBytes]
			}
			effectiveStatus := resp.StatusCode
			var responseErr *HTTPError
			if effectiveStatus >= 200 && effectiveStatus < 300 {
				if err := json.Unmarshal(body, out); err != nil {
					if breaker != nil {
						breaker.ReleaseProbe()
					}
					return fmt.Errorf("%s: decode response: %w", name, err)
				}
				if opts.ResponseError != nil {
					if envelopeErr := opts.ResponseError(); envelopeErr != nil {
						responseErr = envelopeErr
						effectiveStatus = envelopeErr.Status
					}
				}
			}
			if breaker != nil {
				if responseErr != nil {
					if effectiveStatus >= 500 && effectiveStatus != http.StatusServiceUnavailable {
						breaker.RecordOutcome(effectiveStatus, false)
					} else {
						breaker.ReleaseProbe()
					}
				} else {
					breaker.RecordOutcome(effectiveStatus, false)
				}
			}
			errorFor := func(status int, retryable bool, retryAfter time.Duration) *HTTPError {
				if responseErr != nil {
					e := *responseErr
					e.Provider = name
					if status != 0 {
						e.Status = status
					}
					e.Retryable = retryable
					if retryAfter > 0 {
						e.RetryAfter = retryAfter
					}
					e.Body = RedactKey(e.Body, key)
					e.UpstreamCode = redactMetadata(e.UpstreamCode, key)
					e.RequestID = redactMetadata(e.RequestID, key)
					e.Param = redactMetadata(e.Param, key)
					return &e
				}
				return newHTTPError(name, status, body, key, resp.Header, retryable, retryAfter)
			}
			if responseErr == nil && effectiveStatus >= 200 && effectiveStatus < 300 {
				keys.SuccessLease(idx, version)
				return nil
			}
			applyTerminalCooldown := func() {
				if opts.TerminalCooldown == nil {
					return
				}
				teamCooldown, keyCooldown := opts.TerminalCooldown(effectiveStatus, body)
				if teamCooldown > 0 {
					recordTeamCooldown(name, keys, teamCooldown)
				}
				if keyCooldown > 0 {
					keys.Exhaust(idx, keyCooldown)
				}
			}
			keyQuota := opts.KeyQuota != nil &&
				IsExhaustedStatus(name, effectiveStatus) &&
				opts.KeyQuota(effectiveStatus, body)
			switch {
			case opts.AuthFailure != nil && opts.AuthFailure(effectiveStatus, body):
				keys.FailLease(idx, version)
				logDebug(ctx, opts.Logger, "provider key rejected; rotating key", "provider", name, "status", effectiveStatus, "attempt", attempt+1)
				lastErr = errorFor(effectiveStatus, true, 0)
			case keyQuota:
				var cooldown time.Duration
				if effectiveStatus == http.StatusTooManyRequests {
					cooldown = rateLimitCooldown(opts, resp.Header, responseErr, effectiveStatus, body)
				} else if opts.TerminalCooldown != nil {
					if _, keyCooldown := opts.TerminalCooldown(effectiveStatus, body); keyCooldown > 0 {
						cooldown = keyCooldown
					} else {
						cooldown = exhaustedCooldownFor(opts, resp.Header, responseErr, effectiveStatus, body)
					}
				} else {
					cooldown = exhaustedCooldownFor(opts, resp.Header, responseErr, effectiveStatus, body)
				}
				keys.Exhaust(idx, cooldown)
				logWarn(ctx, opts.Logger, "provider rate limited; cooling key", "provider", name, "status", effectiveStatus, "cooldown", cooldown)
				lastErr = errorFor(effectiveStatus, true, cooldown)
			case opts.RateLimitTerminal != nil && opts.RateLimitTerminal(effectiveStatus, body):
				applyTerminalCooldown()
				return errorFor(effectiveStatus, false, 0)
			case effectiveStatus == http.StatusTooManyRequests:
				cooldown := rateLimitCooldown(opts, resp.Header, responseErr, effectiveStatus, body)
				keys.Exhaust(idx, cooldown)
				logWarn(ctx, opts.Logger, "provider rate limited; cooling key", "provider", name, "status", effectiveStatus, "cooldown", cooldown)
				lastErr = errorFor(effectiveStatus, true, cooldown)
				if opts.TeamCooldown {
					recordTeamCooldown(name, keys, cooldown)
					logWarn(ctx, opts.Logger, "provider team cooldown", "provider", name, "cooldown", cooldown)
					return lastErr
				}
			case name == "tavily" && effectiveStatus == 434:
				cooldown := 5 * time.Second
				keys.Exhaust(idx, cooldown)
				logWarn(ctx, opts.Logger, "provider rate limited; cooling key", "provider", name, "status", effectiveStatus, "cooldown", cooldown)
				lastErr = errorFor(effectiveStatus, true, cooldown)
				if opts.TeamCooldown {
					recordTeamCooldown(name, keys, cooldown)
					logWarn(ctx, opts.Logger, "provider team cooldown", "provider", name, "cooldown", cooldown)
					return lastErr
				}
			case IsExhaustedStatus(name, effectiveStatus):
				cooldown := exhaustedCooldownFor(opts, resp.Header, responseErr, effectiveStatus, body)
				keys.Exhaust(idx, cooldown)
				logWarn(ctx, opts.Logger, "provider rate limited; cooling key", "provider", name, "status", effectiveStatus, "cooldown", cooldown)
				lastErr = errorFor(effectiveStatus, true, cooldown)
				if opts.TeamCooldown {
					recordTeamCooldown(name, keys, cooldown)
					logWarn(ctx, opts.Logger, "provider team cooldown", "provider", name, "cooldown", cooldown)
					return lastErr
				}
			case effectiveStatus == http.StatusRequestTimeout || effectiveStatus == http.StatusGatewayTimeout:
				retryAfter := retryAfterFromResponse(opts, resp.Header, responseErr, effectiveStatus, body)
				err := errorFor(effectiveStatus, !opts.StopOnTimeout, retryAfter)
				if opts.StopOnTimeout {
					return err
				}
				lastErr = err
				if attempt+1 < attempts {
					if !sleepBackoffAfter(ctx, attempt, opts, retryAfter) {
						return lastErr
					}
					attrs := []any{"provider", name, "status", effectiveStatus, "attempt", attempt + 1}
					if retryAfter > 0 {
						attrs = append(attrs, "retry_after", retryAfter)
					}
					logDebug(ctx, opts.Logger, "provider upstream error; retrying", attrs...)
				}
			case effectiveStatus == http.StatusUnauthorized:
				keys.FailLease(idx, version)
				logDebug(ctx, opts.Logger, "provider key rejected; rotating key", "provider", name, "status", effectiveStatus, "attempt", attempt+1)
				lastErr = errorFor(effectiveStatus, true, 0)
			case effectiveStatus == http.StatusForbidden:
				if opts.ForbiddenTerminal {
					applyTerminalCooldown()
					return errorFor(effectiveStatus, false, 0)
				}
				keys.FailLease(idx, version)
				logDebug(ctx, opts.Logger, "provider key rejected; rotating key", "provider", name, "status", effectiveStatus, "attempt", attempt+1)
				lastErr = errorFor(effectiveStatus, true, 0)
			case effectiveStatus >= 500:
				retryAfter := retryAfterFromResponse(opts, resp.Header, responseErr, effectiveStatus, body)
				lastErr = errorFor(effectiveStatus, true, retryAfter)
				if attempt+1 < attempts {
					if !sleepBackoffAfter(ctx, attempt, opts, retryAfter) {
						return lastErr
					}
					attrs := []any{"provider", name, "status", effectiveStatus, "attempt", attempt + 1}
					if retryAfter > 0 {
						attrs = append(attrs, "retry_after", retryAfter)
					}
					logDebug(ctx, opts.Logger, "provider upstream error; retrying", attrs...)
				}
			default:
				return errorFor(effectiveStatus, false, 0)
			}
		}
		if lastErr == nil {
			return fmt.Errorf("%s: no attempt succeeded", name)
		}
		var httpErr *HTTPError
		isRateLimited := errors.As(lastErr, &httpErr) && httpErr.Retryable &&
			(httpErr.Status == http.StatusTooManyRequests || (name == "tavily" && httpErr.Status == 434))
		if !isRateLimited || rateLimitRetries >= maxRateLimitRetries {
			return lastErr
		}
		if keys.Available() > 0 {
			rateLimitRetries++
			continue
		}
		wait := keys.RetryAfter()
		if wait <= 0 && httpErr.RetryAfter > 0 {
			wait = httpErr.RetryAfter
		}
		if !waitForRetry(ctx, wait) {
			return lastErr
		}
		rateLimitRetries++
	}
}

// waitForRetry waits for a provider rate-limit cooldown when the caller's
// context has enough remaining budget; it returns false immediately when no
// deadline is set or the wait would exhaust it.
func waitForRetry(ctx context.Context, wait time.Duration) bool {
	if wait <= 0 {
		return false
	}
	deadline, ok := ctx.Deadline()
	if !ok || time.Until(deadline) <= wait {
		return false
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-ctx.Done():
		return false
	}
}

// responseRetryAfter asks the provider hook for a body-derived retry delay and
// clamps it to the shared maximum cooldown.
func responseRetryAfter(opts DoOptions, status int, body []byte) time.Duration {
	if opts.ResponseRetryAfter == nil {
		return 0
	}
	retryAfter := opts.ResponseRetryAfter(status, body)
	if retryAfter <= 0 {
		return 0
	}
	return min(retryAfter, maxCooldown)
}

// retryAfterFromResponse resolves a retry delay from Retry-After, a 2xx
// envelope HTTPError, or the provider ResponseRetryAfter hook.
func retryAfterFromResponse(opts DoOptions, header http.Header, responseErr *HTTPError, status int, body []byte) time.Duration {
	if retryAfter := parseRetryAfter(header.Get("Retry-After"), 0); retryAfter > 0 {
		return retryAfter
	}
	if responseErr != nil && responseErr.RetryAfter > 0 {
		return min(responseErr.RetryAfter, maxCooldown)
	}
	return responseRetryAfter(opts, status, body)
}

// exhaustedCooldownFor resolves the cooldown for a quota-exhausted response,
// honoring response retry hints before falling back to exhaustedCooldown.
func exhaustedCooldownFor(opts DoOptions, header http.Header, responseErr *HTTPError, status int, body []byte) time.Duration {
	if cooldown := retryAfterFromResponse(opts, header, responseErr, status, body); cooldown > 0 {
		return cooldown
	}
	return exhaustedCooldown
}

// rateLimitCooldown resolves the per-key cooldown for a 429 response from the
// standard Retry-After header, optional alternate headers, response envelope
// RetryAfter, ResponseRetryAfter, DefaultCooldown, or the 60s fallback.
func rateLimitCooldown(opts DoOptions, header http.Header, responseErr *HTTPError, status int, body []byte) time.Duration {
	cooldown := parseRetryAfter(header.Get("Retry-After"), 0)
	if cooldown <= 0 && opts.RetryAfterHeader != "" {
		cooldown = parseRateLimitReset(header.Get(opts.RetryAfterHeader))
	}
	if cooldown <= 0 && opts.RetryAfterUnixHeader != "" {
		cooldown = parseRateLimitResetUnix(header.Get(opts.RetryAfterUnixHeader))
	}
	if cooldown <= 0 && responseErr != nil && responseErr.RetryAfter > 0 {
		cooldown = min(responseErr.RetryAfter, maxCooldown)
	}
	if cooldown <= 0 {
		cooldown = responseRetryAfter(opts, status, body)
	}
	if cooldown <= 0 {
		cooldown = opts.DefaultCooldown
	}
	if cooldown <= 0 {
		cooldown = defaultRateLimitCooldown
	}
	return cooldown
}

func parseRateLimitReset(value string) time.Duration {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0
	}
	first := strings.TrimSpace(strings.SplitN(value, ",", 2)[0])
	seconds, err := strconv.ParseInt(first, 10, 64)
	if err != nil {
		if errors.Is(err, strconv.ErrRange) && !strings.HasPrefix(first, "-") {
			return maxCooldown
		}
		return 0
	}
	if seconds <= 0 {
		return 0
	}
	if seconds >= int64(maxCooldown/time.Second) {
		return maxCooldown
	}
	return time.Duration(seconds) * time.Second
}

func parseRateLimitResetUnix(value string) time.Duration {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0
	}
	first := strings.TrimSpace(strings.SplitN(value, ",", 2)[0])
	raw, err := strconv.ParseInt(first, 10, 64)
	if err != nil {
		if errors.Is(err, strconv.ErrRange) && !strings.HasPrefix(first, "-") {
			return maxCooldown
		}
		return 0
	}
	if raw <= 0 {
		return 0
	}
	// Treat modern Unix epochs as absolute timestamps; small values below the
	// max cooldown are clearly delta seconds. Anything in between is neither a
	// plausible epoch nor a bounded delta, so ignore it and let the caller fall
	// back to its configured/default cooldown.
	const minPlausibleUnixEpoch = 1_000_000_000
	if raw >= minPlausibleUnixEpoch {
		if raw > time.Now().Unix()+int64(maxCooldown/time.Second) {
			return maxCooldown
		}
		d := time.Until(time.Unix(raw, 0))
		if d <= 0 {
			return 0
		}
		return min(d, maxCooldown)
	}
	if raw < int64(maxCooldown/time.Second) {
		return time.Duration(raw) * time.Second
	}
	return 0
}

func parseRetryAfter(value string, fallback time.Duration) time.Duration {
	value = strings.TrimSpace(value)
	if value == "" {
		return fallback
	}
	if seconds, err := strconv.ParseInt(value, 10, 64); err == nil {
		if seconds <= 0 {
			return fallback
		}
		if seconds >= int64(maxCooldown/time.Second) {
			return maxCooldown
		}
		return time.Duration(seconds) * time.Second
	} else if errors.Is(err, strconv.ErrRange) && !strings.HasPrefix(value, "-") {
		return maxCooldown
	}
	if t, err := http.ParseTime(value); err == nil {
		d := time.Until(t)
		if d <= 0 {
			return fallback
		}
		return min(d, maxCooldown)
	}
	return fallback
}

func bodySnippet(body []byte, secret string) string {
	s := strings.TrimSpace(string(body))
	if text := extractErrorText(s); text != "" {
		s = text
	}
	if secret != "" {
		s = strings.ReplaceAll(s, secret, "[redacted]")
	}
	if truncated, cut := Truncate(s, maxErrorBodyLen); cut {
		s = truncated + "..."
	}
	return s
}

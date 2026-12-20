// Package provider defines the search and extraction provider contracts and
// the shared, key-pooling HTTP machinery.
package provider

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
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
		return ErrRateLimited
	case e.Status == 434:
		return ErrRateLimited
	case e.Status >= 500:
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
	case "firecrawl", "exa", "epochal", "brave", "parallel", "perplexity", "you":
		return status == http.StatusPaymentRequired || status == http.StatusTooManyRequests
	case "tavily":
		return status == http.StatusTooManyRequests || status == 432 || status == 433
	case "xai":
		return status == http.StatusTooManyRequests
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

var defaultPacingPolicies = map[string]pacingPolicy{
	"firecrawl":        {ratePerSec: 10.0 / 60.0, burst: 10, concurrency: 2},
	"exa":              {ratePerSec: 10, burst: 10, concurrency: 8},
	"epochal":          {ratePerSec: 10, burst: 10, concurrency: 8},
	"tavily":           {ratePerSec: 100.0 / 60.0, burst: 100, concurrency: 8},
	"you":              {ratePerSec: 10, burst: 10, concurrency: 8},
	"parallel":         {ratePerSec: 600.0 / 60.0, burst: 600, concurrency: 16},
	"brave":            {ratePerSec: 50, burst: 50, concurrency: 16},
	"perplexity":       {ratePerSec: 50, burst: 50, concurrency: 16},
	"xai":              {ratePerSec: 10, burst: 50, concurrency: 8},
	"linkup":           {ratePerSec: 10, burst: 10, concurrency: 8},
	"kagi":             {ratePerSec: 10, burst: 20, concurrency: 8},
	"serper":           {ratePerSec: 50, burst: 50, concurrency: 16},
	"serpapi":          {ratePerSec: 50.0 / 3600.0, burst: 50, concurrency: 4},
	"jina":             {ratePerSec: 500.0 / 60.0, burst: 500, concurrency: 4},
	"nimble":           {ratePerSec: 20, burst: 40, concurrency: 4},
	"brightdata":       {ratePerSec: 10, burst: 10, concurrency: 8},
	"apify":            {ratePerSec: 10, burst: 20, concurrency: 8},
	"newapi":           {ratePerSec: 1, burst: 120, concurrency: 8},
	"semantic_scholar": {ratePerSec: 1, burst: 3, concurrency: 2},
	"pubmed":           {ratePerSec: 10, burst: 20, concurrency: 4},
	"arxiv":            {ratePerSec: 1.0 / 3.0, burst: 3, concurrency: 1},
	"searxng":          {ratePerSec: 50, burst: 50, concurrency: 8},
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
	policy := providerPacingPolicy(name)
	if err := takePacingToken(ctx, name, pool, policy); err != nil {
		return nil, err
	}
	return acquireSemaphore(ctx, name, policy.concurrency)
}

// AcquireSlot reserves one paced concurrency slot for a keyless provider call
// (for providers such as native or searxng that do not use a keypool.Pool).
// Keyless pacing uses a process-wide bucket per provider name, separate from
// per-pool buckets used by DoWithKeysOpts. The returned release func must be
// called when the request finishes.
func AcquireSlot(ctx context.Context, providerName string) (func(), error) {
	if ctx == nil {
		ctx = context.Background()
	}
	policy := providerPacingPolicy(providerName)
	if err := takePacingToken(ctx, providerName, nil, policy); err != nil {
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
	delay := backoffDelay(attempt, opts)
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

// DoOptions tunes key rotation and breaker integration for one provider call.
type DoOptions struct {
	// MaxAttempts caps how many keys are tried (default 3).
	MaxAttempts int
	// StopOnTimeout makes a 408 return immediately instead of trying another
	// key (extract fails over to the next provider instead).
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
	// AuthFailure optionally classifies provider-specific auth failures
	// (for example Brave 422 SUBSCRIPTION_TOKEN_INVALID or xAI 400 bad key).
	AuthFailure func(status int, body []byte) bool
	// TeamCooldown makes a 429/exhausted response cool down the whole provider
	// name (not just the current key) and stop retrying so callers can fail
	// over to another provider. Further calls return 429 immediately until the
	// team cooldown expires. Default false preserves per-key failover.
	TeamCooldown bool
	// BackoffBase overrides the base delay for 5xx/transport/read exponential
	// backoff between key attempts (0 uses the default 50ms).
	BackoffBase time.Duration
	// DisableBackoff turns off inter-attempt 5xx/transport/read backoff.
	DisableBackoff bool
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
// by pool and a process-wide per-provider concurrency semaphore. 429 and
// exhausted statuses cool a key for 60s (or Retry-After); other failures
// increment the key's failure count (2^fails seconds, disabled for the
// re-enable window after three strikes) and 5xx/transport/read failures back off
// exponentially with jitter between attempts. Success resets failure count and
// cooldown. With TeamCooldown a provider-wide cooldown blocks further attempts
// and subsequent calls until it expires.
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
		if opts.TeamCooldown {
			if wait := activeTeamCooldown(name, keys); wait > 0 {
				return teamCooldownError(name, wait)
			}
		}
		var lastErr error
	attemptsLoop:
		for attempt := range attempts {
			if opts.TeamCooldown {
				if wait := activeTeamCooldown(name, keys); wait > 0 {
					return teamCooldownError(name, wait)
				}
			}
			if breaker != nil {
				if ok, retryAfter := breaker.Allow(); !ok {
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
			idx, key, ok := keys.Acquire()
			if !ok {
				if breaker != nil {
					breaker.ReleaseProbe()
				}
				if lastErr == nil {
					lastErr = &HTTPError{
						Provider:   name,
						Status:     http.StatusTooManyRequests,
						Body:       "all API keys are cooling down",
						Retryable:  true,
						RetryAfter: keys.RetryAfter(),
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
				keys.Fail(idx)
				lastErr = fmt.Errorf("%s: request failed: %w", name, err)
				if attempt+1 < attempts && !sleepBackoff(ctx, attempt, opts) {
					return lastErr
				}
				continue
			}
			body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
			_ = resp.Body.Close()
			release()
			if readErr != nil {
				if breaker != nil {
					breaker.RecordOutcome(0, true)
				}
				keys.Fail(idx)
				lastErr = fmt.Errorf("%s: read response: %w", name, readErr)
				if attempt+1 < attempts && !sleepBackoff(ctx, attempt, opts) {
					return lastErr
				}
				continue
			}
			if breaker != nil {
				breaker.RecordOutcome(resp.StatusCode, false)
			}
			switch {
			case resp.StatusCode >= 200 && resp.StatusCode < 300:
				if err := json.Unmarshal(body, out); err != nil {
					return fmt.Errorf("%s: decode response: %w", name, err)
				}
				keys.Success(idx)
				return nil
			case opts.AuthFailure != nil && opts.AuthFailure(resp.StatusCode, body):
				keys.Fail(idx)
				lastErr = newHTTPError(name, resp.StatusCode, body, key, resp.Header, true, 0)
			case opts.RateLimitTerminal != nil && opts.RateLimitTerminal(resp.StatusCode, body):
				return newHTTPError(name, resp.StatusCode, body, key, resp.Header, false, 0)
			case resp.StatusCode == http.StatusTooManyRequests:
				cooldown := parseRetryAfter(resp.Header.Get("Retry-After"), 0)
				if cooldown <= 0 && opts.RetryAfterHeader != "" {
					cooldown = parseRateLimitReset(resp.Header.Get(opts.RetryAfterHeader))
				}
				if cooldown <= 0 && opts.RetryAfterUnixHeader != "" {
					cooldown = parseRateLimitResetUnix(resp.Header.Get(opts.RetryAfterUnixHeader))
				}
				if cooldown <= 0 {
					cooldown = opts.DefaultCooldown
				}
				if cooldown <= 0 {
					cooldown = defaultRateLimitCooldown
				}
				keys.Exhaust(idx, cooldown)
				lastErr = newHTTPError(name, resp.StatusCode, body, key, resp.Header, true, cooldown)
				if opts.TeamCooldown {
					recordTeamCooldown(name, keys, cooldown)
					return lastErr
				}
			case name == "tavily" && resp.StatusCode == 434:
				cooldown := 5 * time.Second
				keys.Exhaust(idx, cooldown)
				lastErr = newHTTPError(name, resp.StatusCode, body, key, resp.Header, true, cooldown)
				if opts.TeamCooldown {
					recordTeamCooldown(name, keys, cooldown)
					return lastErr
				}
			case IsExhaustedStatus(name, resp.StatusCode):
				keys.Exhaust(idx, exhaustedCooldown)
				lastErr = newHTTPError(name, resp.StatusCode, body, key, resp.Header, true, exhaustedCooldown)
				if opts.TeamCooldown {
					recordTeamCooldown(name, keys, exhaustedCooldown)
					return lastErr
				}
			case resp.StatusCode == http.StatusRequestTimeout:
				keys.Fail(idx)
				err := newHTTPError(name, resp.StatusCode, body, key, resp.Header, !opts.StopOnTimeout, 0)
				if opts.StopOnTimeout {
					return err
				}
				lastErr = err
			case resp.StatusCode == http.StatusUnauthorized:
				keys.Fail(idx)
				lastErr = newHTTPError(name, resp.StatusCode, body, key, resp.Header, true, 0)
			case resp.StatusCode == http.StatusForbidden:
				if opts.ForbiddenTerminal {
					return newHTTPError(name, resp.StatusCode, body, key, resp.Header, false, 0)
				}
				keys.Fail(idx)
				lastErr = newHTTPError(name, resp.StatusCode, body, key, resp.Header, true, 0)
			case resp.StatusCode >= 500:
				keys.Fail(idx)
				lastErr = newHTTPError(name, resp.StatusCode, body, key, resp.Header, true, 0)
				if attempt+1 < attempts && !sleepBackoff(ctx, attempt, opts) {
					return lastErr
				}
			default:
				return newHTTPError(name, resp.StatusCode, body, key, resp.Header, false, 0)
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

func parseRateLimitReset(value string) time.Duration {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0
	}
	first := strings.TrimSpace(strings.SplitN(value, ",", 2)[0])
	seconds, err := strconv.Atoi(first)
	if err != nil || seconds <= 0 {
		return 0
	}
	d := time.Duration(seconds) * time.Second
	if d > maxCooldown {
		return maxCooldown
	}
	return d
}

func parseRateLimitResetUnix(value string) time.Duration {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0
	}
	first := strings.TrimSpace(strings.SplitN(value, ",", 2)[0])
	raw, err := strconv.ParseInt(first, 10, 64)
	if err != nil || raw <= 0 {
		return 0
	}
	var d time.Duration
	if raw >= 1_000_000_000 {
		d = time.Until(time.Unix(raw, 0))
	} else {
		d = time.Duration(raw) * time.Second
	}
	if d <= 0 {
		return 0
	}
	if d > maxCooldown {
		return maxCooldown
	}
	return d
}

func parseRetryAfter(value string, fallback time.Duration) time.Duration {
	value = strings.TrimSpace(value)
	if value == "" {
		return fallback
	}
	if seconds, err := strconv.Atoi(value); err == nil {
		if seconds <= 0 {
			return fallback
		}
		return min(time.Duration(seconds)*time.Second, maxCooldown)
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
	if secret != "" {
		s = strings.ReplaceAll(s, secret, "[redacted]")
	}
	if len(s) > maxErrorBodyLen {
		s = s[:maxErrorBodyLen] + "..."
	}
	return s
}

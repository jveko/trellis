package health

import (
	"math"
	"sync"
	"time"
)

const (
	defaultFailureThreshold = 5
	defaultHalfOpenAfter    = 10 * time.Second
	defaultCooldown         = 30 * time.Second
)

type breakerState int

const (
	breakerClosed breakerState = iota
	breakerOpen
	breakerHalfOpen
)

// CircuitBreaker is a per-provider, process-local circuit breaker: closed
// allows all requests, open denies until halfOpenAfter elapses, and half-open
// allows a single probe whose success closes the circuit.
type CircuitBreaker struct {
	mu                  sync.Mutex
	failureThreshold    int
	halfOpenAfter       time.Duration
	cooldown            time.Duration
	state               breakerState
	consecutiveFailures int
	openedAt            time.Time
	probeInFlight       bool
	now                 func() time.Time
}

// NewCircuitBreaker builds a breaker with mysearch defaults: 5 consecutive
// failures open it, probes are allowed after 10s, cooldown is 30s.
func NewCircuitBreaker() *CircuitBreaker {
	return &CircuitBreaker{
		failureThreshold: defaultFailureThreshold,
		halfOpenAfter:    defaultHalfOpenAfter,
		cooldown:         defaultCooldown,
		now:              time.Now,
	}
}

// Allow reports whether a request may proceed, and when denied the remaining
// open window. Open transitions to half-open after halfOpenAfter; half-open
// admits exactly one in-flight probe.
func (b *CircuitBreaker) Allow() (bool, time.Duration) {
	b.mu.Lock()
	defer b.mu.Unlock()
	switch b.state {
	case breakerClosed:
		return true, 0
	case breakerOpen:
		elapsed := b.now().Sub(b.openedAt)
		if elapsed < b.halfOpenAfter {
			return false, b.halfOpenAfter - elapsed
		}
		b.state = breakerHalfOpen
		b.probeInFlight = false
	}
	if b.probeInFlight {
		return false, b.halfOpenAfter
	}
	b.probeInFlight = true
	return true, 0
}

// RecordSuccess closes the circuit and resets consecutive failures.
func (b *CircuitBreaker) RecordSuccess() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.state = breakerClosed
	b.consecutiveFailures = 0
	b.openedAt = time.Time{}
	b.probeInFlight = false
}

// RecordFailure increments consecutive failures and opens the circuit at the
// threshold (re-stamping openedAt when already open).
func (b *CircuitBreaker) RecordFailure() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.consecutiveFailures++
	b.probeInFlight = false
	if b.consecutiveFailures >= b.failureThreshold {
		b.state = breakerOpen
		b.openedAt = b.now()
		return
	}
	b.state = breakerClosed
}

// RecordOutcome updates the breaker for one HTTP attempt. Only provider-side
// faults count: transport failures and 5xx responses other than 503. Rate
// limits (429), account/quota errors (402/403), and client errors are neutral
// and release a half-open probe without counting either way; 2xx successes
// close the breaker and reset its failure count.
func (b *CircuitBreaker) RecordOutcome(status int, transportErr bool) {
	switch {
	case transportErr || (status >= 500 && status != 503):
		b.RecordFailure()
	case status >= 200 && status < 300:
		b.RecordSuccess()
	default:
		b.ReleaseProbe()
	}
}

// ReleaseProbe releases a half-open probe without recording success or failure.
func (b *CircuitBreaker) ReleaseProbe() {
	b.mu.Lock()
	b.probeInFlight = false
	b.mu.Unlock()
}

// State returns the stored breaker state: "closed", "open", or "half-open".
func (b *CircuitBreaker) State() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	switch b.state {
	case breakerOpen:
		return "open"
	case breakerHalfOpen:
		return "half-open"
	default:
		return "closed"
	}
}

// RetryAfterSeconds returns the remaining open window rounded up in seconds,
// or zero when the breaker is not open.
func (b *CircuitBreaker) RetryAfterSeconds() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.state != breakerOpen {
		return 0
	}
	remaining := b.halfOpenAfter - b.now().Sub(b.openedAt)
	if remaining <= 0 {
		return 0
	}
	return int(math.Ceil(remaining.Seconds()))
}

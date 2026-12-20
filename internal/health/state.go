package health

import "time"

// TrackerEntry is a JSON-serializable snapshot of one provider's health stats.
type TrackerEntry struct {
	Successes        int       `json:"successes"`
	Failures         int       `json:"failures"`
	TotalLatencyMS   float64   `json:"total_latency_ms"`
	LastUpdated      time.Time `json:"last_updated,omitempty"`
	LastError        string    `json:"last_error,omitempty"`
	LastErrorCode    string    `json:"last_error_code,omitempty"`
	LastErrorAt      time.Time `json:"last_error_at,omitempty"`
	RateLimitedAt    time.Time `json:"rate_limited_at,omitempty"`
	QuotaExhaustedAt time.Time `json:"quota_exhausted_at,omitempty"`
	LastStatusCode   int       `json:"last_status_code,omitempty"`
	TotalRequests    int64     `json:"total_requests,omitempty"`
	ErrorCount       int64     `json:"error_count,omitempty"`
	RateLimitCount   int64     `json:"rate_limit_count,omitempty"`
}

// Snapshot returns a point-in-time copy of all provider stats.
func (t *Tracker) Snapshot() map[string]TrackerEntry {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make(map[string]TrackerEntry, len(t.stats))
	for name, h := range t.stats {
		out[name] = TrackerEntry{
			Successes:        h.successCount,
			Failures:         h.failureCount,
			TotalLatencyMS:   h.totalLatencyMs,
			LastUpdated:      h.lastUpdated,
			LastError:        h.lastError,
			LastErrorCode:    h.lastErrorCode,
			LastErrorAt:      h.lastErrorAt,
			RateLimitedAt:    h.rateLimitedAt,
			QuotaExhaustedAt: h.quotaExhaustedAt,
			LastStatusCode:   h.lastStatusCode,
			TotalRequests:    h.totalRequests,
			ErrorCount:       h.errorCount,
			RateLimitCount:   h.rateLimitCount,
		}
	}
	return out
}

// Restore replaces tracker stats from a snapshot.
func (t *Tracker) Restore(snapshot map[string]TrackerEntry) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.stats = make(map[string]*providerHealth, len(snapshot))
	for name, entry := range snapshot {
		t.stats[name] = &providerHealth{
			successCount:     entry.Successes,
			failureCount:     entry.Failures,
			totalLatencyMs:   entry.TotalLatencyMS,
			lastUpdated:      entry.LastUpdated,
			lastError:        entry.LastError,
			lastErrorCode:    entry.LastErrorCode,
			lastErrorAt:      entry.LastErrorAt,
			rateLimitedAt:    entry.RateLimitedAt,
			quotaExhaustedAt: entry.QuotaExhaustedAt,
			lastStatusCode:   entry.LastStatusCode,
			totalRequests:    entry.TotalRequests,
			errorCount:       entry.ErrorCount,
			rateLimitCount:   entry.RateLimitCount,
		}
	}
}

// BreakerSnapshot is a JSON-serializable circuit breaker state.
type BreakerSnapshot struct {
	State               string    `json:"state"`
	ConsecutiveFailures int       `json:"consecutive_failures"`
	OpenedAt            time.Time `json:"opened_at,omitempty"`
}

// Snapshot returns the breaker's current state.
func (b *CircuitBreaker) Snapshot() BreakerSnapshot {
	b.mu.Lock()
	defer b.mu.Unlock()
	snap := BreakerSnapshot{
		State:               "closed",
		ConsecutiveFailures: b.consecutiveFailures,
	}
	switch b.state {
	case breakerOpen:
		snap.State = "open"
		snap.OpenedAt = b.openedAt
	case breakerHalfOpen:
		snap.State = "half-open"
		snap.OpenedAt = b.openedAt
	}
	return snap
}

// Restore replaces the breaker state from a snapshot. Unknown values reset to
// closed, and half-open snapshots restore to open (so a fresh probe is needed).
func (b *CircuitBreaker) Restore(snap BreakerSnapshot) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.probeInFlight = false
	if snap.ConsecutiveFailures < 0 {
		snap.ConsecutiveFailures = 0
	}
	b.consecutiveFailures = snap.ConsecutiveFailures
	switch snap.State {
	case "open":
		b.state = breakerOpen
		b.openedAt = snap.OpenedAt
		if b.openedAt.IsZero() {
			b.openedAt = b.now()
		}
	case "half-open":
		b.state = breakerOpen
		b.openedAt = snap.OpenedAt
		if b.openedAt.IsZero() {
			b.openedAt = b.now()
		}
	default:
		b.state = breakerClosed
		b.openedAt = time.Time{}
	}
}

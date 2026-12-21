// Package health provides process-local provider health scoring and circuit
// breaking, ported from mysearch's health-score.ts and circuit-breaker.ts.
package health

import (
	"strings"
	"sync"
	"time"
)

const (
	healthWindowSize         = 100
	minRequestsForScoring    = 5
	healthExclusionThreshold = 0.3
	latencyFastMs            = 500
	latencySlowMs            = 5000
	latencySpanMs            = latencySlowMs - latencyFastMs
	maxLastErrorLen          = 512
)

type providerHealth struct {
	successCount     int
	failureCount     int
	totalLatencyMs   float64
	lastUpdated      time.Time
	lastError        string
	lastErrorCode    string
	lastErrorAt      time.Time
	rateLimitedAt    time.Time
	quotaExhaustedAt time.Time
	lastStatusCode   int
	totalRequests    int64
	errorCount       int64
	rateLimitCount   int64
}

// Tracker records rolling provider outcomes and exposes a 0..1 health score.
type Tracker struct {
	mu    sync.Mutex
	stats map[string]*providerHealth
}

// NewTracker builds an empty tracker. Providers with fewer than five samples
// score 1.0 (cold-start protection).
func NewTracker() *Tracker {
	return &Tracker{stats: make(map[string]*providerHealth)}
}

// Record adds one provider outcome with its latency.
func (t *Tracker) Record(provider string, success bool, latency time.Duration) {
	t.mu.Lock()
	defer t.mu.Unlock()
	h := t.ensureLocked(provider)
	if h.successCount+h.failureCount >= healthWindowSize {
		h.successCount /= 2
		h.failureCount /= 2
		h.totalLatencyMs /= 2
	}
	now := time.Now()
	if success {
		h.successCount++
		h.quotaExhaustedAt = time.Time{}
	} else {
		h.failureCount++
		h.errorCount++
		h.lastErrorAt = now
	}
	h.totalRequests++
	h.totalLatencyMs += float64(latency) / float64(time.Millisecond)
	h.lastUpdated = now
}

func (t *Tracker) ensureLocked(provider string) *providerHealth {
	h := t.stats[provider]
	if h == nil {
		h = &providerHealth{}
		t.stats[provider] = h
	}
	return h
}

// RecordProviderError enriches a provider's health state with typed failure
// details from provider.ClassifyError. code uses the stable provider error code
// strings ("rate_limited", "quota_exceeded", ...). It records last-error fields
// and rate-limit/quota timestamps and increments RateLimitCount for
// "rate_limited", but does not change request/error counters or health scores;
// call Record for outcome scoring. Keeping the signature string-based avoids an
// import cycle because the provider package imports health.
func (t *Tracker) RecordProviderError(provider, code string, statusCode int, message string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	h := t.ensureLocked(provider)
	now := time.Now()
	message = strings.TrimSpace(message)
	if truncated, cut := truncateRunes(message, maxLastErrorLen); cut {
		message = strings.TrimSpace(truncated)
	}
	h.lastError = message
	h.lastErrorCode = strings.TrimSpace(code)
	h.lastErrorAt = now
	h.lastStatusCode = statusCode
	switch strings.ToLower(strings.TrimSpace(code)) {
	case "rate_limited":
		h.rateLimitCount++
		h.rateLimitedAt = now
	case "quota_exceeded":
		h.quotaExhaustedAt = now
	}
	h.lastUpdated = now
}

// truncateRunes cuts s to at most max runes without splitting a multi-byte
// rune. It reports whether anything was removed.
func truncateRunes(s string, max int) (string, bool) {
	if max <= 0 {
		return s, false
	}
	count := 0
	for i := range s {
		if count == max {
			return s[:i], true
		}
		count++
	}
	return s, false
}

// ProviderDetails is a snapshot of the detailed operational state tracked for
// one provider, suitable for populating provider.HealthStatus in the app layer.
type ProviderDetails struct {
	LastError        string
	LastErrorCode    string
	LastErrorAt      time.Time
	RateLimitedAt    time.Time
	QuotaExhaustedAt time.Time
	LastStatusCode   int
	TotalRequests    int64
	ErrorCount       int64
	RateLimitCount   int64
}

// Details returns the current detailed tracking state for provider.
func (t *Tracker) Details(provider string) ProviderDetails {
	t.mu.Lock()
	defer t.mu.Unlock()
	h := t.stats[provider]
	if h == nil {
		return ProviderDetails{}
	}
	return ProviderDetails{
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

// Score returns the composite score: 0.5*successRate + 0.3*latencyScore +
// 0.2*availability. Unknown or cold providers score 1.0.
func (t *Tracker) Score(provider string) float64 {
	t.mu.Lock()
	h := t.stats[provider]
	if h == nil {
		t.mu.Unlock()
		return 1
	}
	successes, failures, totalLatency := h.successCount, h.failureCount, h.totalLatencyMs
	t.mu.Unlock()

	total := successes + failures
	if total < minRequestsForScoring {
		return 1
	}
	successRate := float64(successes) / float64(total)
	avgLatency := totalLatency / float64(total)
	latencyScore := 1 - (avgLatency-latencyFastMs)/latencySpanMs
	if latencyScore < 0 {
		latencyScore = 0
	} else if latencyScore > 1 {
		latencyScore = 1
	}
	availability := 0.0
	if successRate > 0 {
		availability = 1
	}
	return 0.5*successRate + 0.3*latencyScore + 0.2*availability
}

// Healthy reports whether the provider is at or above the routing threshold.
func (t *Tracker) Healthy(provider string) bool {
	return t.Score(provider) >= healthExclusionThreshold
}

// ClampWeight clamps a health multiplier into [0.3, 1.0] for blend weights.
func (t *Tracker) ClampWeight(provider string) float64 {
	score := t.Score(provider)
	if score < healthExclusionThreshold {
		return healthExclusionThreshold
	}
	if score > 1 {
		return 1
	}
	return score
}

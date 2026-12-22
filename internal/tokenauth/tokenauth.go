// Package tokenauth authenticates API tokens and enforces per-token rate and
// daily quota limits in memory.
package tokenauth

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/jveko/trellis/internal/store"
)

const (
	tokenCacheTTL      = 60 * time.Second
	negativeCacheTTL   = 5 * time.Second
	tokenCacheCleanGap = 5 * time.Minute
	touchInterval      = time.Minute
)

// AuthResult is the outcome of authorizing one HTTP request.
type AuthResult struct {
	Allowed    bool
	TokenID    int64
	Role       string
	Status     int
	Code       string
	Message    string
	RetryAfter int
}

type tokenCacheEntry struct {
	record  store.TokenRecord
	found   bool
	expires time.Time
}

type rateWindow struct {
	windowStart time.Time
	count       int
}

type dailyWindow struct {
	date  string
	count int
}

// Guard authenticates tokens from a store and enforces RPM and daily quotas.
type Guard struct {
	store        *store.Store
	requireAuth  bool
	defaultRPM   int
	defaultDaily int
	now          func() time.Time

	// afterStoreRead is an unexported test seam invoked after a store lookup
	// and before the result is cached.
	afterStoreRead func()

	mu        sync.Mutex
	epoch     uint64
	cache     map[string]tokenCacheEntry
	rates     map[int64]*rateWindow
	daily     map[int64]*dailyWindow
	touches   map[int64]time.Time
	lastSweep time.Time
}

// NewGuard creates a Guard. When requireAuth is false every request is allowed
// with TokenID zero. defaultRPM and defaultDaily apply to tokens with no
// per-token limit set.
func NewGuard(st *store.Store, requireAuth bool, defaultRPM, defaultDaily int) *Guard {
	if defaultRPM < 0 {
		defaultRPM = 0
	}
	if defaultDaily < 0 {
		defaultDaily = 0
	}
	return &Guard{
		store:        st,
		requireAuth:  requireAuth,
		defaultRPM:   defaultRPM,
		defaultDaily: defaultDaily,
		now:          time.Now,
		cache:        make(map[string]tokenCacheEntry),
		rates:        make(map[int64]*rateWindow),
		daily:        make(map[int64]*dailyWindow),
		touches:      make(map[int64]time.Time),
	}
}

// RequireAuth reports whether the Guard rejects requests without valid tokens.
func (g *Guard) RequireAuth() bool {
	return g != nil && g.requireAuth
}

// Authorize authenticates r and enforces the token's rate and daily limits.
func (g *Guard) Authorize(r *http.Request) AuthResult {
	if g == nil {
		return unauthorized("invalid API token")
	}
	if !g.requireAuth {
		return AuthResult{Allowed: true, TokenID: 0, Status: http.StatusOK}
	}
	token := extractToken(r)
	if token == "" {
		return unauthorized("missing API token")
	}
	record, found := g.lookup(token)
	if !found || !record.Active {
		return unauthorized("invalid API token")
	}
	now := g.now().UTC()
	res := g.checkLimits(record, now)
	if res.Allowed {
		g.touch(record.ID, now)
	}
	return res
}

// AuthorizeAdmin authenticates r and requires an active admin token. Admin
// authorization is enforced even when requireAuth is false.
func (g *Guard) AuthorizeAdmin(r *http.Request) AuthResult {
	if g == nil {
		return unauthorized("invalid API token")
	}
	token := extractToken(r)
	if token == "" {
		return unauthorized("missing API token")
	}
	record, found := g.lookup(token)
	if !found || !record.Active {
		return unauthorized("invalid API token")
	}
	if record.Role != store.TokenRoleAdmin {
		return AuthResult{
			Allowed: false,
			TokenID: record.ID,
			Role:    record.Role,
			Status:  http.StatusForbidden,
			Code:    "admin_required",
			Message: "admin access required",
		}
	}
	now := g.now().UTC()
	res := g.checkLimits(record, now)
	if res.Allowed {
		g.touch(record.ID, now)
	}
	return res
}

// Identify reports the token identity on r without enforcing rate or daily
// limits. A missing token is allowed anonymously.
func (g *Guard) Identify(r *http.Request) AuthResult {
	if g == nil {
		return AuthResult{Allowed: true, Status: http.StatusOK}
	}
	token := extractToken(r)
	if token == "" {
		return AuthResult{Allowed: true, Status: http.StatusOK}
	}
	record, found := g.lookup(token)
	if !found || !record.Active {
		return unauthorized("invalid API token")
	}
	return AuthResult{
		Allowed: true,
		TokenID: record.ID,
		Role:    record.Role,
		Status:  http.StatusOK,
	}
}

// InvalidateTokens clears cached token lookups so role or active state changes
// take effect on the next request. Rate and daily windows are preserved.
func (g *Guard) InvalidateTokens() {
	if g == nil {
		return
	}
	g.mu.Lock()
	g.epoch++
	g.cache = make(map[string]tokenCacheEntry)
	g.mu.Unlock()
}

func (g *Guard) checkLimits(record store.TokenRecord, now time.Time) AuthResult {
	rpm := record.RPMLimit
	if rpm <= 0 {
		rpm = g.defaultRPM
	}
	dailyLimit := record.DailyLimit
	if dailyLimit <= 0 {
		dailyLimit = g.defaultDaily
	}

	g.mu.Lock()
	defer g.mu.Unlock()

	var rw *rateWindow
	if rpm > 0 {
		windowStart := now.Truncate(time.Minute)
		rw = g.rates[record.ID]
		if rw == nil || !rw.windowStart.Equal(windowStart) {
			rw = &rateWindow{windowStart: windowStart}
			g.rates[record.ID] = rw
		}
		if rw.count >= rpm {
			retry := ceilSeconds(windowStart.Add(time.Minute).Sub(now))
			return AuthResult{
				Allowed:    false,
				TokenID:    record.ID,
				Role:       record.Role,
				Status:     http.StatusTooManyRequests,
				Code:       "rate_limited",
				Message:    fmt.Sprintf("rate limit exceeded; retry after %ds", retry),
				RetryAfter: retry,
			}
		}
	}

	var dw *dailyWindow
	if dailyLimit > 0 {
		date := now.Format("2006-01-02")
		dw = g.daily[record.ID]
		if dw == nil || dw.date != date {
			dw = &dailyWindow{date: date}
			g.daily[record.ID] = dw
		}
		if dw.count >= dailyLimit {
			midnight := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC).Add(24 * time.Hour)
			retry := ceilSeconds(midnight.Sub(now))
			return AuthResult{
				Allowed:    false,
				TokenID:    record.ID,
				Role:       record.Role,
				Status:     http.StatusTooManyRequests,
				Code:       "quota_exceeded",
				Message:    "daily request quota exceeded; resets at UTC midnight",
				RetryAfter: retry,
			}
		}
	}

	if rw != nil {
		rw.count++
	}
	if dw != nil {
		dw.count++
	}
	return AuthResult{Allowed: true, TokenID: record.ID, Role: record.Role, Status: http.StatusOK}
}

func (g *Guard) touch(id int64, now time.Time) {
	g.mu.Lock()
	if last, ok := g.touches[id]; ok && now.Sub(last) < touchInterval {
		g.mu.Unlock()
		return
	}
	g.touches[id] = now
	g.mu.Unlock()
	if g.store != nil {
		_ = g.store.TouchToken(id, now)
	}
}

func (g *Guard) lookup(token string) (store.TokenRecord, bool) {
	now := time.Now()
	g.mu.Lock()
	epoch := g.epoch
	if entry, ok := g.cache[token]; ok && now.Before(entry.expires) {
		g.mu.Unlock()
		return entry.record, entry.found
	}
	g.mu.Unlock()

	if g.store == nil {
		g.cacheStore(token, store.TokenRecord{}, false, negativeCacheTTL, now, epoch)
		return store.TokenRecord{}, false
	}

	record, err := g.store.TokenByValue(token)
	if g.afterStoreRead != nil {
		g.afterStoreRead()
	}
	if err != nil {
		if errors.Is(err, store.ErrTokenNotFound) {
			g.cacheStore(token, store.TokenRecord{}, false, negativeCacheTTL, now, epoch)
		}
		return store.TokenRecord{}, false
	}
	g.cacheStore(token, record, true, tokenCacheTTL, now, epoch)
	return record, true
}

func (g *Guard) cacheStore(token string, record store.TokenRecord, found bool, ttl time.Duration, now time.Time, epoch uint64) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.epoch != epoch {
		return
	}
	g.cache[token] = tokenCacheEntry{record: record, found: found, expires: now.Add(ttl)}
	if now.Sub(g.lastSweep) >= tokenCacheCleanGap {
		g.lastSweep = now
		for key, entry := range g.cache {
			if !now.Before(entry.expires) {
				delete(g.cache, key)
			}
		}
		for id, last := range g.touches {
			if now.Sub(last) >= 10*time.Minute {
				delete(g.touches, id)
			}
		}
	}
}

func extractToken(r *http.Request) string {
	if r == nil {
		return ""
	}
	if v := strings.TrimSpace(r.Header.Get("Authorization")); v != "" {
		if parts := strings.Fields(v); len(parts) >= 2 && strings.EqualFold(parts[0], "bearer") {
			if token := strings.TrimSpace(parts[1]); token != "" {
				return token
			}
		}
	}
	if v := strings.TrimSpace(r.Header.Get("x-api-key")); v != "" {
		return v
	}
	if v := strings.TrimSpace(r.Header.Get("x-mcp-token")); v != "" {
		return v
	}
	return ""
}

func unauthorized(message string) AuthResult {
	return AuthResult{
		Allowed: false,
		TokenID: 0,
		Status:  http.StatusUnauthorized,
		Code:    "unauthorized",
		Message: message,
	}
}

func ceilSeconds(d time.Duration) int {
	if d <= 0 {
		return 1
	}
	s := int(math.Ceil(d.Seconds()))
	if s < 1 {
		return 1
	}
	return s
}

type tokenIDKey struct{}

// WithTokenID stores the authenticated token id in ctx.
func WithTokenID(ctx context.Context, id int64) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, tokenIDKey{}, id)
}

// TokenIDFromContext returns the authenticated token id, or zero when absent.
func TokenIDFromContext(ctx context.Context) int64 {
	if ctx == nil {
		return 0
	}
	id, _ := ctx.Value(tokenIDKey{}).(int64)
	return id
}

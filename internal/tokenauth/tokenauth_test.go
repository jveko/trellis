package tokenauth

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/jveko/trellis/internal/store"
)

func openTestStore(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("store.Open(:memory:) error = %v", err)
	}
	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Errorf("store.Close() error = %v", err)
		}
	})
	return st
}

func newTestGuard(t *testing.T, requireAuth bool, defaultRPM, defaultDaily int) (*Guard, *store.Store) {
	t.Helper()
	st := openTestStore(t)
	return NewGuard(st, requireAuth, defaultRPM, defaultDaily), st
}

func mustCreateToken(t *testing.T, st *store.Store, name string, rpm, daily int) store.TokenRecord {
	t.Helper()
	rec, err := st.CreateToken(name, rpm, daily)
	if err != nil {
		t.Fatalf("CreateToken(%q) error = %v", name, err)
	}
	return rec
}

func mustCreateAdminToken(t *testing.T, st *store.Store, name string) store.TokenRecord {
	t.Helper()
	rec, err := st.CreateTokenWithRole(name, store.TokenRoleAdmin, 0, 0)
	if err != nil {
		t.Fatalf("CreateTokenWithRole(%q, admin) error = %v", name, err)
	}
	return rec
}

func requestWithAuth(value string) *http.Request {
	r := httptest.NewRequest(http.MethodGet, "/v1/search", nil)
	if value != "" {
		r.Header.Set("Authorization", value)
	}
	return r
}

func requestWithHeader(name, value string) *http.Request {
	r := httptest.NewRequest(http.MethodGet, "/v1/search", nil)
	if name != "" {
		r.Header.Set(name, value)
	}
	return r
}

func TestAuthorizeDisabledAllowsEverything(t *testing.T) {
	t.Parallel()
	guard, _ := newTestGuard(t, false, 1, 1)
	for i, r := range []*http.Request{
		nil,
		httptest.NewRequest(http.MethodGet, "/", nil),
		requestWithAuth("Bearer tok-invalid"),
	} {
		res := guard.Authorize(r)
		if !res.Allowed || res.TokenID != 0 || res.Status != http.StatusOK {
			t.Fatalf("Authorize[%d] = %+v, want allowed with token id 0 and status 200", i, res)
		}
	}
	// Limits are not enforced when auth is disabled.
	for i := range 5 {
		if res := guard.Authorize(httptest.NewRequest(http.MethodGet, "/", nil)); !res.Allowed {
			t.Fatalf("Authorize call %d = %+v, want allowed", i, res)
		}
	}
}

func TestAuthorizeInvalidAndMissingTokens(t *testing.T) {
	t.Parallel()
	guard, st := newTestGuard(t, true, 0, 0)
	tok := mustCreateToken(t, st, "primary", 0, 0)

	unauthorizedTests := []struct {
		name        string
		headers     map[string]string
		wantMessage string
	}{
		{name: "no headers", headers: nil, wantMessage: "missing API token"},
		{name: "non-bearer authorization", headers: map[string]string{"Authorization": "Basic abc"}, wantMessage: "missing API token"},
		{name: "bearer without value", headers: map[string]string{"Authorization": "Bearer"}, wantMessage: "missing API token"},
		{name: "blank x-api-key", headers: map[string]string{"x-api-key": "   "}, wantMessage: "missing API token"},
		{name: "unknown bearer", headers: map[string]string{"Authorization": "Bearer tok-missing"}, wantMessage: "invalid API token"},
		{name: "unknown x-api-key", headers: map[string]string{"x-api-key": "tok-missing"}, wantMessage: "invalid API token"},
		{name: "unknown x-mcp-token", headers: map[string]string{"x-mcp-token": "tok-missing"}, wantMessage: "invalid API token"},
	}
	for _, tc := range unauthorizedTests {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, "/", nil)
			for name, value := range tc.headers {
				r.Header.Set(name, value)
			}
			res := guard.Authorize(r)
			if res.Allowed || res.Status != http.StatusUnauthorized || res.Code != "unauthorized" ||
				res.Message != tc.wantMessage || res.TokenID != 0 || res.RetryAfter != 0 {
				t.Fatalf("Authorize() = %+v, want 401 unauthorized with message %q", res, tc.wantMessage)
			}
		})
	}

	headerSources := []struct {
		name   string
		header string
		value  string
	}{
		{name: "authorization bearer", header: "Authorization", value: "Bearer " + tok.Token},
		{name: "authorization bearer lowercase", header: "Authorization", value: "bearer " + tok.Token},
		{name: "authorization bearer extra spaces", header: "Authorization", value: "Bearer   " + tok.Token},
		{name: "x-api-key", header: "x-api-key", value: tok.Token},
		{name: "x-mcp-token", header: "x-mcp-token", value: tok.Token},
		{name: "non-bearer falls back to x-api-key", header: "x-api-key", value: tok.Token},
	}
	for _, tc := range headerSources {
		t.Run(tc.name, func(t *testing.T) {
			r := requestWithHeader(tc.header, tc.value)
			if tc.name == "non-bearer falls back to x-api-key" {
				r.Header.Set("Authorization", "Basic abc")
			}
			res := guard.Authorize(r)
			if !res.Allowed || res.TokenID != tok.ID || res.Status != http.StatusOK {
				t.Fatalf("Authorize() = %+v, want allowed token id %d", res, tok.ID)
			}
		})
	}
}

func TestAuthorizeInactiveTokenRejected(t *testing.T) {
	t.Parallel()
	guard, st := newTestGuard(t, true, 0, 0)
	tok := mustCreateToken(t, st, "inactive", 0, 0)
	if _, err := st.SetTokenActive(tok.ID, false); err != nil {
		t.Fatalf("SetTokenActive(false) error = %v", err)
	}
	res := guard.Authorize(requestWithAuth("Bearer " + tok.Token))
	if res.Allowed || res.Status != http.StatusUnauthorized || res.Code != "unauthorized" ||
		res.Message != "invalid API token" || res.TokenID != 0 {
		t.Fatalf("Authorize(inactive) = %+v, want 401 unauthorized", res)
	}

	if _, err := st.SetTokenActive(tok.ID, true); err != nil {
		t.Fatalf("SetTokenActive(true) error = %v", err)
	}
	// Fresh guard avoids the cached inactive record.
	fresh := NewGuard(st, true, 0, 0)
	if res := fresh.Authorize(requestWithAuth("Bearer " + tok.Token)); !res.Allowed || res.TokenID != tok.ID {
		t.Fatalf("Authorize(reenabled) = %+v, want allowed token id %d", res, tok.ID)
	}
}

func TestAuthorizeRateLimitIntegration(t *testing.T) {
	t.Parallel()
	guard, st := newTestGuard(t, true, 0, 0)
	tok := mustCreateToken(t, st, "limited", 1, 0)
	req := requestWithAuth("Bearer " + tok.Token)
	// Seed the current fixed window as exhausted, retrying only if the wall
	// clock crosses a minute boundary between seeding and the call.
	for attempt := range 5 {
		now := time.Now().UTC()
		guard.mu.Lock()
		guard.rates[tok.ID] = &rateWindow{windowStart: now.Truncate(time.Minute), count: 1}
		guard.mu.Unlock()
		res := guard.Authorize(req)
		if res.Allowed {
			if attempt == 4 {
				t.Fatal("Authorize() remained allowed despite exhausted rate window")
			}
			continue
		}
		if res.Status != http.StatusTooManyRequests || res.Code != "rate_limited" ||
			res.TokenID != tok.ID || res.RetryAfter < 1 || res.RetryAfter > 60 {
			t.Fatalf("Authorize(rate limited) = %+v, want 429 rate_limited token %d retry 1..60", res, tok.ID)
		}
		return
	}
}

func TestCheckLimitsPerTokenRPMWindow(t *testing.T) {
	t.Parallel()
	guard := NewGuard(nil, true, 100, 0)
	record := store.TokenRecord{ID: 7, RPMLimit: 2}
	now := time.Date(2026, 5, 1, 12, 0, 30, 0, time.UTC)

	for i := range 2 {
		res := guard.checkLimits(record, now)
		if !res.Allowed || res.TokenID != 7 || res.Status != http.StatusOK {
			t.Fatalf("checkLimits call %d = %+v, want allowed token 7", i, res)
		}
	}
	res := guard.checkLimits(record, now)
	if res.Allowed || res.TokenID != 7 || res.Status != http.StatusTooManyRequests ||
		res.Code != "rate_limited" || res.RetryAfter != 30 || res.Message == "" {
		t.Fatalf("checkLimits #3 = %+v, want 429 rate_limited retry 30", res)
	}

	// Ceiling of the remaining window: 0.8s remaining reports 1s.
	res = guard.checkLimits(record, now.Add(29*time.Second+200*time.Millisecond))
	if res.Allowed || res.Code != "rate_limited" || res.RetryAfter != 1 {
		t.Fatalf("checkLimits near window end = %+v, want rate_limited retry 1", res)
	}

	// A new minute resets the fixed window.
	nextMinute := time.Date(2026, 5, 1, 12, 1, 0, 0, time.UTC)
	for i := range 2 {
		res = guard.checkLimits(record, nextMinute)
		if !res.Allowed || res.TokenID != 7 {
			t.Fatalf("checkLimits new window call %d = %+v, want allowed", i, res)
		}
	}
	res = guard.checkLimits(record, nextMinute)
	if res.Allowed || res.Code != "rate_limited" || res.RetryAfter != 60 {
		t.Fatalf("checkLimits new window #3 = %+v, want rate_limited retry 60", res)
	}

	// Counters are per token id.
	other := store.TokenRecord{ID: 8, RPMLimit: 2}
	res = guard.checkLimits(other, now)
	if !res.Allowed || res.TokenID != 8 {
		t.Fatalf("checkLimits(other token) = %+v, want allowed token 8", res)
	}
}

func TestCheckLimitsDefaultRPMFallbackAndUnlimited(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 5, 1, 12, 0, 30, 0, time.UTC)
	record := store.TokenRecord{ID: 3, RPMLimit: 0, DailyLimit: 0}

	guard := NewGuard(nil, true, 2, 0)
	for i := range 2 {
		if res := guard.checkLimits(record, now); !res.Allowed {
			t.Fatalf("default rpm call %d = %+v, want allowed", i, res)
		}
	}
	res := guard.checkLimits(record, now)
	if res.Allowed || res.Code != "rate_limited" || res.RetryAfter != 30 || res.TokenID != 3 {
		t.Fatalf("default rpm #3 = %+v, want rate_limited retry 30", res)
	}

	unlimited := NewGuard(nil, true, 0, 0)
	for i := range 100 {
		if res := unlimited.checkLimits(record, now); !res.Allowed {
			t.Fatalf("unlimited rpm call %d = %+v, want allowed", i, res)
		}
	}

	negativeDefaults := NewGuard(nil, true, -5, -5)
	for i := range 10 {
		if res := negativeDefaults.checkLimits(record, now); !res.Allowed {
			t.Fatalf("negative default clamp call %d = %+v, want allowed", i, res)
		}
	}
}

func TestCheckLimitsPerTokenDailyQuota(t *testing.T) {
	t.Parallel()
	guard := NewGuard(nil, true, 0, 0)
	record := store.TokenRecord{ID: 9, DailyLimit: 2}
	now := time.Date(2026, 5, 1, 23, 59, 30, 0, time.UTC)

	for i := range 2 {
		res := guard.checkLimits(record, now)
		if !res.Allowed || res.TokenID != 9 {
			t.Fatalf("checkLimits daily call %d = %+v, want allowed", i, res)
		}
	}
	res := guard.checkLimits(record, now)
	if res.Allowed || res.TokenID != 9 || res.Status != http.StatusTooManyRequests ||
		res.Code != "quota_exceeded" || res.RetryAfter != 30 || res.Message == "" {
		t.Fatalf("checkLimits daily #3 = %+v, want 429 quota_exceeded retry 30", res)
	}
	// 0.5s before midnight rounds up to 1s.
	res = guard.checkLimits(record, now.Add(29*time.Second+500*time.Millisecond))
	if res.Allowed || res.Code != "quota_exceeded" || res.RetryAfter != 1 {
		t.Fatalf("checkLimits daily near midnight = %+v, want quota_exceeded retry 1", res)
	}
	// UTC midnight resets the daily counter.
	nextDay := time.Date(2026, 5, 2, 0, 0, 0, 0, time.UTC)
	if res = guard.checkLimits(record, nextDay); !res.Allowed {
		t.Fatalf("checkLimits after UTC midnight = %+v, want allowed", res)
	}
	if res = guard.checkLimits(record, nextDay); !res.Allowed {
		t.Fatalf("checkLimits after UTC midnight #2 = %+v, want allowed", res)
	}
	res = guard.checkLimits(record, nextDay)
	if res.Allowed || res.Code != "quota_exceeded" || res.RetryAfter != 86400 {
		t.Fatalf("checkLimits new day #3 = %+v, want quota_exceeded retry 86400", res)
	}
}

func TestCheckLimitsDefaultDailyFallbackAndUnlimited(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	record := store.TokenRecord{ID: 4, DailyLimit: 0}

	guard := NewGuard(nil, true, 0, 1)
	if res := guard.checkLimits(record, now); !res.Allowed {
		t.Fatalf("default daily call 1 = %+v, want allowed", res)
	}
	res := guard.checkLimits(record, now)
	if res.Allowed || res.Code != "quota_exceeded" || res.TokenID != 4 || res.RetryAfter != 43200 {
		t.Fatalf("default daily call 2 = %+v, want quota_exceeded retry 43200", res)
	}

	unlimited := NewGuard(nil, true, 0, 0)
	for i := range 100 {
		if res := unlimited.checkLimits(record, now); !res.Allowed {
			t.Fatalf("unlimited daily call %d = %+v, want allowed", i, res)
		}
	}
}

func TestCheckLimitsDailyCheckedWhenRPMConfigured(t *testing.T) {
	t.Parallel()
	guard := NewGuard(nil, true, 100, 0)
	record := store.TokenRecord{ID: 5, RPMLimit: 100, DailyLimit: 1}
	now := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	if res := guard.checkLimits(record, now); !res.Allowed {
		t.Fatalf("first request = %+v, want allowed", res)
	}
	res := guard.checkLimits(record, now)
	if res.Allowed || res.Code != "quota_exceeded" || res.RetryAfter != 43200 {
		t.Fatalf("second request = %+v, want quota_exceeded before rate limit", res)
	}
}

func TestCheckLimitsConcurrent(t *testing.T) {
	t.Parallel()
	guard := NewGuard(nil, true, 0, 0)
	record := store.TokenRecord{ID: 1, RPMLimit: 10}
	now := time.Date(2026, 5, 1, 12, 0, 30, 0, time.UTC)
	const workers = 20
	results := make([]AuthResult, workers)
	var wg sync.WaitGroup
	for i := range workers {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			results[i] = guard.checkLimits(record, now)
		}(i)
	}
	wg.Wait()
	var allowed, limited int
	for i, res := range results {
		if res.TokenID != 1 {
			t.Fatalf("result[%d].TokenID = %d, want 1", i, res.TokenID)
		}
		switch {
		case res.Allowed:
			allowed++
		case res.Status == http.StatusTooManyRequests && res.Code == "rate_limited" && res.RetryAfter >= 1:
			limited++
		default:
			t.Fatalf("result[%d] = %+v, want allowed or 429 rate_limited", i, res)
		}
	}
	if allowed != 10 || limited != 10 {
		t.Fatalf("allowed=%d limited=%d, want 10 each", allowed, limited)
	}
}

func TestAuthorizeConcurrent(t *testing.T) {
	t.Parallel()
	guard, st := newTestGuard(t, true, 0, 0)
	tok := mustCreateToken(t, st, "concurrent", 0, 0)
	const (
		workers = 16
		calls   = 20
	)
	var (
		wg       sync.WaitGroup
		mu       sync.Mutex
		failures []AuthResult
	)
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req := requestWithAuth("Bearer " + tok.Token)
			for range calls {
				res := guard.Authorize(req)
				if !res.Allowed || res.TokenID != tok.ID {
					mu.Lock()
					failures = append(failures, res)
					mu.Unlock()
					return
				}
			}
		}()
	}
	wg.Wait()
	if len(failures) > 0 {
		t.Fatalf("concurrent Authorize failures (first): %+v", failures[0])
	}
}

func TestTokenIDContextHelpers(t *testing.T) {
	t.Parallel()
	if got := TokenIDFromContext(context.Background()); got != 0 {
		t.Fatalf("TokenIDFromContext(background) = %d, want 0", got)
	}
	ctx := WithTokenID(context.Background(), 42)
	if got := TokenIDFromContext(ctx); got != 42 {
		t.Fatalf("TokenIDFromContext() = %d, want 42", got)
	}
	overwritten := WithTokenID(ctx, 99)
	if got := TokenIDFromContext(overwritten); got != 99 {
		t.Fatalf("TokenIDFromContext(overwritten) = %d, want 99", got)
	}
}

func TestNilGuardRejects(t *testing.T) {
	t.Parallel()
	var guard *Guard
	res := guard.Authorize(httptest.NewRequest(http.MethodGet, "/", nil))
	if res.Allowed || res.Status != http.StatusUnauthorized || res.Code != "unauthorized" || res.TokenID != 0 {
		t.Fatalf("nil Guard.Authorize() = %+v, want 401 unauthorized", res)
	}
}

func TestAuthorizeAdminRequiresAdminEvenWhenAuthDisabled(t *testing.T) {
	t.Parallel()
	guard, st := newTestGuard(t, false, 0, 0)
	admin := mustCreateAdminToken(t, st, "admin")
	standard := mustCreateToken(t, st, "standard", 0, 0)
	inactiveAdmin := mustCreateAdminToken(t, st, "inactive-admin")
	mustCreateAdminToken(t, st, "spare-admin")
	if _, err := st.SetTokenActive(inactiveAdmin.ID, false); err != nil {
		t.Fatalf("SetTokenActive(inactive admin) error = %v", err)
	}

	res := guard.AuthorizeAdmin(requestWithAuth("Bearer " + admin.Token))
	if !res.Allowed || res.TokenID != admin.ID || res.Role != store.TokenRoleAdmin || res.Status != http.StatusOK {
		t.Fatalf("AuthorizeAdmin(admin) = %+v, want allowed admin token id %d", res, admin.ID)
	}

	res = guard.AuthorizeAdmin(requestWithAuth("Bearer " + standard.Token))
	if res.Allowed || res.Status != http.StatusForbidden || res.Code != "admin_required" ||
		res.Message != "admin access required" || res.TokenID != standard.ID || res.Role != store.TokenRoleStandard {
		t.Fatalf("AuthorizeAdmin(standard) = %+v, want 403 admin_required token id %d", res, standard.ID)
	}

	unauthorizedTests := []struct {
		name    string
		request *http.Request
	}{
		{name: "no token", request: httptest.NewRequest(http.MethodGet, "/", nil)},
		{name: "invalid token", request: requestWithAuth("Bearer tok-invalid")},
		{name: "inactive admin", request: requestWithAuth("Bearer " + inactiveAdmin.Token)},
	}
	for _, tc := range unauthorizedTests {
		t.Run(tc.name, func(t *testing.T) {
			res := guard.AuthorizeAdmin(tc.request)
			if res.Allowed || res.Status != http.StatusUnauthorized || res.Code != "unauthorized" ||
				res.TokenID != 0 || res.Role != "" {
				t.Fatalf("AuthorizeAdmin() = %+v, want 401 unauthorized with empty token id and role", res)
			}
		})
	}
}

func TestAuthorizeAdminAppliesLimits(t *testing.T) {
	t.Parallel()
	guard, st := newTestGuard(t, true, 0, 0)
	fixed := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	guard.now = func() time.Time { return fixed }
	admin, err := st.CreateTokenWithRole("limited-admin", store.TokenRoleAdmin, 1, 0)
	if err != nil {
		t.Fatalf("CreateTokenWithRole(limited-admin) error = %v", err)
	}
	req := requestWithAuth("Bearer " + admin.Token)

	first := guard.AuthorizeAdmin(req)
	if !first.Allowed || first.TokenID != admin.ID || first.Role != store.TokenRoleAdmin {
		t.Fatalf("first AuthorizeAdmin() = %+v, want allowed admin token id %d", first, admin.ID)
	}

	second := guard.AuthorizeAdmin(req)
	if second.Allowed || second.TokenID != admin.ID || second.Role != store.TokenRoleAdmin ||
		second.Status != http.StatusTooManyRequests || second.Code != "rate_limited" || second.RetryAfter <= 0 {
		t.Fatalf("second AuthorizeAdmin() = %+v, want 429 rate_limited admin token id %d with RetryAfter > 0", second, admin.ID)
	}

	regular := guard.Authorize(req)
	if regular.TokenID != admin.ID || regular.Role != store.TokenRoleAdmin {
		t.Fatalf("Authorize() after admin limit = %+v, want token id %d and role admin", regular, admin.ID)
	}
}

func TestIdentify(t *testing.T) {
	t.Parallel()
	for _, requireAuth := range []bool{false, true} {
		label := "false"
		if requireAuth {
			label = "true"
		}
		t.Run("requireAuth="+label, func(t *testing.T) {
			guard, st := newTestGuard(t, requireAuth, 0, 0)
			standard := mustCreateToken(t, st, "standard", 0, 0)
			admin := mustCreateAdminToken(t, st, "admin")
			inactive := mustCreateToken(t, st, "inactive", 0, 0)
			if _, err := st.SetTokenActive(inactive.ID, false); err != nil {
				t.Fatalf("SetTokenActive(false) error = %v", err)
			}

			res := guard.Identify(httptest.NewRequest(http.MethodGet, "/", nil))
			if !res.Allowed || res.TokenID != 0 || res.Role != "" || res.Status != http.StatusOK {
				t.Fatalf("Identify(no token) = %+v, want allowed anonymous status 200", res)
			}

			for _, tc := range []struct {
				name string
				rec  store.TokenRecord
				role string
			}{
				{name: "standard", rec: standard, role: store.TokenRoleStandard},
				{name: "admin", rec: admin, role: store.TokenRoleAdmin},
			} {
				t.Run(tc.name, func(t *testing.T) {
					res := guard.Identify(requestWithAuth("Bearer " + tc.rec.Token))
					if !res.Allowed || res.TokenID != tc.rec.ID || res.Role != tc.role || res.Status != http.StatusOK {
						t.Fatalf("Identify(%s) = %+v, want allowed token id %d role %q", tc.name, res, tc.rec.ID, tc.role)
					}
				})
			}

			unauthorizedTests := []struct {
				name    string
				request *http.Request
			}{
				{name: "invalid", request: requestWithAuth("Bearer tok-invalid")},
				{name: "inactive", request: requestWithAuth("Bearer " + inactive.Token)},
			}
			for _, tc := range unauthorizedTests {
				t.Run(tc.name, func(t *testing.T) {
					res := guard.Identify(tc.request)
					if res.Allowed || res.Status != http.StatusUnauthorized || res.Code != "unauthorized" ||
						res.Message != "invalid API token" || res.TokenID != 0 || res.Role != "" {
						t.Fatalf("Identify(%s) = %+v, want 401 unauthorized", tc.name, res)
					}
				})
			}

			limited := mustCreateToken(t, st, "identify-limited", 1, 1)
			limitedReq := requestWithAuth("Bearer " + limited.Token)
			for i := range 3 {
				res := guard.Identify(limitedReq)
				if !res.Allowed || res.TokenID != limited.ID || res.Role != store.TokenRoleStandard || res.Status != http.StatusOK {
					t.Fatalf("Identify(limited call %d) = %+v, want allowed standard token id %d status 200", i, res, limited.ID)
				}
			}
			guard.mu.Lock()
			rateSeen := guard.rates[limited.ID] != nil
			dailySeen := guard.daily[limited.ID] != nil
			guard.mu.Unlock()
			if rateSeen || dailySeen {
				t.Fatalf("Identify incremented quota windows (rate=%v daily=%v), want none", rateSeen, dailySeen)
			}
			if requireAuth {
				if res := guard.Authorize(limitedReq); !res.Allowed || res.TokenID != limited.ID {
					t.Fatalf("Authorize(limited after Identify) = %+v, want allowed token id %d", res, limited.ID)
				}
			}
		})
	}
}

func TestInvalidateTokensImmediateRevocation(t *testing.T) {
	t.Parallel()
	guard, st := newTestGuard(t, true, 0, 0)
	tok := mustCreateToken(t, st, "revoked", 0, 0)
	req := requestWithAuth("Bearer " + tok.Token)

	if res := guard.Authorize(req); !res.Allowed || res.TokenID != tok.ID {
		t.Fatalf("Authorize() before deactivation = %+v, want allowed token id %d", res, tok.ID)
	}
	if _, err := st.SetTokenActive(tok.ID, false); err != nil {
		t.Fatalf("SetTokenActive(false) error = %v", err)
	}
	if res := guard.Authorize(req); !res.Allowed {
		t.Fatalf("Authorize() with cached active record = %+v, want allowed (60s cache)", res)
	}

	guard.InvalidateTokens()

	res := guard.Authorize(req)
	if res.Allowed || res.Status != http.StatusUnauthorized || res.Code != "unauthorized" ||
		res.Message != "invalid API token" || res.TokenID != 0 {
		t.Fatalf("Authorize() after InvalidateTokens() = %+v, want 401 unauthorized", res)
	}
}

func TestInvalidateTokensDuringLookupDoesNotRestoreRevokedToken(t *testing.T) {
	t.Parallel()
	guard, st := newTestGuard(t, true, 0, 0)
	tok := mustCreateToken(t, st, "raced-revoked", 0, 0)
	req := requestWithAuth("Bearer " + tok.Token)

	// Simulate deactivation and cache invalidation after an in-flight lookup
	// has read the active record from the store but before it caches it.
	guard.afterStoreRead = func() {
		if _, err := st.SetTokenActive(tok.ID, false); err != nil {
			t.Fatalf("SetTokenActive(false) error = %v", err)
		}
		guard.InvalidateTokens()
	}
	first := guard.Authorize(req)
	guard.afterStoreRead = nil
	if !first.Allowed || first.TokenID != tok.ID {
		t.Fatalf("in-flight Authorize() = %+v, want allowed token id %d", first, tok.ID)
	}

	res := guard.Authorize(req)
	if res.Allowed || res.Status != http.StatusUnauthorized || res.Code != "unauthorized" ||
		res.Message != "invalid API token" || res.TokenID != 0 {
		t.Fatalf("Authorize() after concurrent invalidation = %+v, want 401 unauthorized", res)
	}
}

func TestSampledTouchToken(t *testing.T) {
	t.Parallel()
	guard, st := newTestGuard(t, true, 0, 0)
	tok := mustCreateToken(t, st, "sampled", 0, 0)
	current := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	guard.now = func() time.Time { return current }
	req := requestWithAuth("Bearer " + tok.Token)

	lastUsed := func() int64 {
		t.Helper()
		rec, err := st.TokenByValue(tok.Token)
		if err != nil {
			t.Fatalf("TokenByValue() error = %v", err)
		}
		return rec.LastUsedAt.UnixMilli()
	}

	if res := guard.Authorize(req); !res.Allowed {
		t.Fatalf("Authorize(T0) = %+v, want allowed", res)
	}
	if got := lastUsed(); got != current.UnixMilli() {
		t.Fatalf("last used after first Authorize = %d, want %d", got, current.UnixMilli())
	}

	sentinel := current.Add(-time.Hour)
	if err := st.TouchToken(tok.ID, sentinel); err != nil {
		t.Fatalf("TouchToken(sentinel) error = %v", err)
	}
	if got := lastUsed(); got != sentinel.UnixMilli() {
		t.Fatalf("last used after sentinel = %d, want %d", got, sentinel.UnixMilli())
	}

	current = current.Add(30 * time.Second)
	if res := guard.Authorize(req); !res.Allowed {
		t.Fatalf("Authorize(T0+30s) = %+v, want allowed", res)
	}
	if got := lastUsed(); got != sentinel.UnixMilli() {
		t.Fatalf("last used after T0+30s = %d, want untouched sentinel %d", got, sentinel.UnixMilli())
	}

	current = current.Add(31 * time.Second)
	if res := guard.Authorize(req); !res.Allowed {
		t.Fatalf("Authorize(T0+61s) = %+v, want allowed", res)
	}
	if got := lastUsed(); got != current.UnixMilli() {
		t.Fatalf("last used after T0+61s = %d, want %d", got, current.UnixMilli())
	}
}

func TestRequireAuthGetter(t *testing.T) {
	t.Parallel()
	required, _ := newTestGuard(t, true, 0, 0)
	if !required.RequireAuth() {
		t.Fatal("RequireAuth() on requireAuth=true guard = false, want true")
	}
	open, _ := newTestGuard(t, false, 0, 0)
	if open.RequireAuth() {
		t.Fatal("RequireAuth() on requireAuth=false guard = true, want false")
	}
	var nilGuard *Guard
	if nilGuard.RequireAuth() {
		t.Fatal("RequireAuth() on nil guard = true, want false")
	}
}

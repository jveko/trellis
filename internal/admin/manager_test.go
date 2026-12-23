package admin_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jveko/trellis/internal/admin"
	"github.com/jveko/trellis/internal/keypool"
	"github.com/jveko/trellis/internal/reqid"
	"github.com/jveko/trellis/internal/store"
	"github.com/jveko/trellis/internal/tokenauth"
)

var testProviders = []string{"tavily", "exa"}

func openStore(t *testing.T) *store.Store {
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

// setupManager builds a manager with pools whose OnChange callbacks persist
// state through the manager once it has been constructed.
func setupManager(t *testing.T, mutate func(*admin.Options)) (*admin.Manager, *store.Store, *tokenauth.Guard, map[string]*keypool.Pool) {
	t.Helper()
	st := openStore(t)
	guard := tokenauth.NewGuard(st, true, 60, 0)
	var mgr *admin.Manager
	pools := make(map[string]*keypool.Pool, len(testProviders))
	for _, name := range testProviders {
		provider := name
		pools[provider] = keypool.NewWithOptions(nil, keypool.Options{
			OnChange: func(handle int, _ int64, _ string, _ uint32, _ time.Time) {
				if mgr != nil {
					mgr.PersistKeyState(provider, handle)
				}
			},
		})
	}
	opts := admin.Options{
		Store:          st,
		Guard:          guard,
		KeyedProviders: append([]string(nil), testProviders...),
		EnvVars: map[string][]string{
			"tavily": {"TRELLIS_TAVILY_API_KEY", "TRELLIS_TAVILY_API_KEYS"},
			"exa":    {"TRELLIS_EXA_API_KEY", "TRELLIS_EXA_API_KEYS"},
		},
		Pools:        pools,
		DefaultRPM:   60,
		DefaultDaily: 0,
	}
	if mutate != nil {
		mutate(&opts)
	}
	m, err := admin.New(opts)
	if err != nil {
		t.Fatalf("admin.New() error = %v", err)
	}
	mgr = m
	return m, st, guard, pools
}

func parseTimestamp(t *testing.T, value string) time.Time {
	t.Helper()
	if !strings.HasSuffix(value, "Z") {
		t.Fatalf("timestamp %q is not UTC RFC3339", value)
	}
	parsed, err := time.Parse(time.RFC3339, value)
	if err != nil {
		t.Fatalf("time.Parse(%q) error = %v", value, err)
	}
	return parsed
}

func findKeyView(t *testing.T, list admin.KeyList, id int64) admin.KeyView {
	t.Helper()
	for _, view := range list.Keys {
		if view.ID == id {
			return view
		}
	}
	t.Fatalf("key %d not found in %+v", id, list.Keys)
	return admin.KeyView{}
}

func findTokenView(t *testing.T, list admin.TokenList, id int64) admin.TokenView {
	t.Helper()
	for _, view := range list.Tokens {
		if view.ID == id {
			return view
		}
	}
	t.Fatalf("token %d not found in %+v", id, list.Tokens)
	return admin.TokenView{}
}

func TestKeyLifecycleAndMasking(t *testing.T) {
	mgr, st, _, pools := setupManager(t, nil)
	ctx := context.Background()
	actor := int64(1)

	if mgr.HasKeys("tavily") {
		t.Fatalf("HasKeys(tavily) = true before any key was added")
	}
	if _, err := mgr.AddKey(ctx, actor, "unknown", "tvly-secret-key-1234", ""); !errors.Is(err, admin.ErrInvalidProvider) {
		t.Fatalf("AddKey(unknown provider) error = %v, want ErrInvalidProvider", err)
	}
	if _, err := mgr.AddKey(ctx, actor, "", "tvly-secret-key-1234", ""); !errors.Is(err, admin.ErrInvalidProvider) {
		t.Fatalf("AddKey(empty provider) error = %v, want ErrInvalidProvider", err)
	}

	longKey := strings.Repeat("k", 1025)
	for _, key := range []string{"", "   ", "a b", "a\nb", "a\tb", "a\x00b", "abc\x7fdef", longKey} {
		if _, err := mgr.AddKey(ctx, actor, "tavily", key, ""); !errors.Is(err, admin.ErrInvalidKey) {
			t.Fatalf("AddKey(key=%q) error = %v, want ErrInvalidKey", key, err)
		}
	}
	for _, label := range []string{strings.Repeat("l", 65), "bad\nlabel", "bad\x7flabel"} {
		if _, err := mgr.AddKey(ctx, actor, "tavily", "tvly-invalid-label-key", label); !errors.Is(err, admin.ErrInvalidLabel) {
			t.Fatalf("AddKey(label=%q) error = %v, want ErrInvalidLabel", label, err)
		}
	}

	const key = "tvly-secret-key-1234"
	view, err := mgr.AddKey(ctx, actor, " TAVILY ", key, " primary ")
	if err != nil {
		t.Fatalf("AddKey() error = %v", err)
	}
	if view.ID <= 0 {
		t.Fatalf("AddKey() ID = %d, want positive", view.ID)
	}
	if view.Provider != "tavily" || view.Label != "primary" || view.Masked != "••••1234" {
		t.Fatalf("AddKey() view = %+v, want provider tavily, label primary, masked ••••1234", view)
	}
	if !view.Active || !view.Available || view.Source != "managed" || view.FailureCount != 0 {
		t.Fatalf("AddKey() view = %+v, want active, available, managed, zero failures", view)
	}
	if view.CooldownUntil != nil {
		t.Fatalf("AddKey() CooldownUntil = %v, want nil", *view.CooldownUntil)
	}
	parseTimestamp(t, view.CreatedAt)
	parseTimestamp(t, view.UpdatedAt)
	if !mgr.HasKeys("tavily") || !mgr.HasKeys(" TAVILY ") {
		t.Fatalf("HasKeys(tavily) = false after adding a key")
	}
	if mgr.HasKeys("exa") {
		t.Fatalf("HasKeys(exa) = true before adding an exa key")
	}
	if pools["tavily"].Len() != 1 {
		t.Fatalf("tavily pool Len() = %d, want 1", pools["tavily"].Len())
	}

	list, err := mgr.ListKeys()
	if err != nil {
		t.Fatalf("ListKeys() error = %v", err)
	}
	if len(list.Providers) != 2 || list.Providers[0].Name != "tavily" || list.Providers[1].Name != "exa" {
		t.Fatalf("ListKeys() Providers = %+v, want keyed order tavily, exa", list.Providers)
	}
	if got := list.Providers[0].EnvVars; len(got) != 2 || got[0] != "TRELLIS_TAVILY_API_KEY" || got[1] != "TRELLIS_TAVILY_API_KEYS" {
		t.Fatalf("ListKeys() tavily EnvVars = %v", got)
	}
	if got := findKeyView(t, list, view.ID); got.Masked != "••••1234" || got.Label != "primary" {
		t.Fatalf("ListKeys() view = %+v", got)
	}

	// Masking: last 4 runes only for >= 12, full mask for shorter keys.
	if short, err := mgr.AddKey(ctx, actor, "exa", "short-key", ""); err != nil || short.Masked != "••••" {
		t.Fatalf("AddKey(short) = (%+v, %v), want masked ••••", short, err)
	}
	for _, tc := range []struct {
		key  string
		want string
	}{
		{"12345678901", "••••"},
		{"123456789012", "••••9012"},
		{strings.Repeat("a", 1024), "••••aaaa"},
	} {
		got, err := mgr.AddKey(ctx, actor, "exa", tc.key, "")
		if err != nil {
			t.Fatalf("AddKey(len=%d) error = %v", len(tc.key), err)
		}
		if got.Masked != tc.want {
			t.Fatalf("AddKey(len=%d) Masked = %q, want %q", len(tc.key), got.Masked, tc.want)
		}
	}
	label64 := strings.Repeat("b", 64)
	labelView, err := mgr.AddKey(ctx, actor, "exa", "exa-key-1234", label64)
	if err != nil {
		t.Fatalf("AddKey(64-rune label) error = %v", err)
	}
	if labelView.Label != label64 || labelView.Masked != "••••1234" {
		t.Fatalf("AddKey(64-rune label) = %+v", labelView)
	}

	list, err = mgr.ListKeys()
	if err != nil {
		t.Fatalf("ListKeys() error = %v", err)
	}
	raw, err := json.Marshal(list)
	if err != nil {
		t.Fatalf("json.Marshal(KeyList) error = %v", err)
	}
	encoded := string(raw)
	for _, secret := range []string{key, "short-key", "12345678901", "123456789012", strings.Repeat("a", 1024), "exa-key-1234"} {
		if strings.Contains(encoded, secret) {
			t.Fatalf("KeyList JSON leaked raw key: %s", encoded)
		}
	}
	if !strings.Contains(encoded, "••••1234") {
		t.Fatalf("KeyList JSON missing masked key: %s", encoded)
	}

	disabled, err := mgr.SetKeyActive(ctx, actor, view.ID, false)
	if err != nil {
		t.Fatalf("SetKeyActive(false) error = %v", err)
	}
	if disabled.Active || disabled.Available {
		t.Fatalf("SetKeyActive(false) view = %+v, want inactive and unavailable", disabled)
	}
	if pools["tavily"].Len() != 0 {
		t.Fatalf("tavily pool Len() = %d after disable, want 0", pools["tavily"].Len())
	}
	if !mgr.HasKeys("tavily") {
		t.Fatalf("HasKeys(tavily) = false after disabling the only key")
	}
	list, err = mgr.ListKeys()
	if err != nil {
		t.Fatalf("ListKeys() error = %v", err)
	}
	if got := findKeyView(t, list, view.ID); got.Active || got.Available {
		t.Fatalf("ListKeys() view after disable = %+v, want inactive", got)
	}

	enabled, err := mgr.SetKeyActive(ctx, actor, view.ID, true)
	if err != nil {
		t.Fatalf("SetKeyActive(true) error = %v", err)
	}
	if !enabled.Active || !enabled.Available {
		t.Fatalf("SetKeyActive(true) view = %+v, want active and available", enabled)
	}
	if pools["tavily"].Len() != 1 {
		t.Fatalf("tavily pool Len() = %d after enable, want 1", pools["tavily"].Len())
	}

	if _, err := mgr.AddKey(ctx, actor, "tavily", key, "duplicate"); !errors.Is(err, store.ErrDuplicateKey) {
		t.Fatalf("AddKey(duplicate) error = %v, want store.ErrDuplicateKey", err)
	}

	if err := mgr.DeleteKey(ctx, actor, view.ID); err != nil {
		t.Fatalf("DeleteKey() error = %v", err)
	}
	if pools["tavily"].Len() != 0 {
		t.Fatalf("tavily pool Len() = %d after delete, want 0", pools["tavily"].Len())
	}
	if mgr.HasKeys("tavily") {
		t.Fatalf("HasKeys(tavily) = true after deleting the only key")
	}
	if _, err := st.KeyByID(view.ID); !errors.Is(err, store.ErrKeyNotFound) {
		t.Fatalf("KeyByID() after delete error = %v, want store.ErrKeyNotFound", err)
	}
	if err := mgr.DeleteKey(ctx, actor, view.ID); !errors.Is(err, store.ErrKeyNotFound) {
		t.Fatalf("DeleteKey() repeat error = %v, want store.ErrKeyNotFound", err)
	}
	if _, err := mgr.SetKeyActive(ctx, actor, view.ID, true); !errors.Is(err, store.ErrKeyNotFound) {
		t.Fatalf("SetKeyActive() deleted error = %v, want store.ErrKeyNotFound", err)
	}
}

func TestEnvKeySourceAndDeleteBlocked(t *testing.T) {
	const envKey = "tvly-env-managed-1234"
	mgr, st, _, pools := setupManager(t, func(opts *admin.Options) {
		if _, err := opts.Store.AddKey("tavily", envKey, ""); err != nil {
			t.Fatalf("seed AddKey() error = %v", err)
		}
		opts.EnvKeys = map[string][]string{" TAVILY ": {" " + envKey + " "}}
	})
	ctx := context.Background()
	if !mgr.HasKeys("tavily") {
		t.Fatalf("HasKeys(tavily) = false, want seeded from store records")
	}

	list, err := mgr.ListKeys()
	if err != nil {
		t.Fatalf("ListKeys() error = %v", err)
	}
	if len(list.Keys) != 1 {
		t.Fatalf("ListKeys() keys = %+v, want 1", list.Keys)
	}
	envView := list.Keys[0]
	if envView.Source != "env" || envView.Masked != "••••1234" {
		t.Fatalf("env key view = %+v, want source env and masked ••••1234", envView)
	}

	if err := mgr.DeleteKey(ctx, 1, envView.ID); !errors.Is(err, admin.ErrEnvManagedKey) {
		t.Fatalf("DeleteKey(env key) error = %v, want ErrEnvManagedKey", err)
	}
	if _, err := st.KeyByID(envView.ID); err != nil {
		t.Fatalf("env key row should remain: %v", err)
	}
	if rows, err := st.ListKeys("tavily"); err != nil || len(rows) != 1 {
		t.Fatalf("ListKeys() after blocked delete = (%d rows, %v), want 1 row", len(rows), err)
	}

	disabled, err := mgr.SetKeyActive(ctx, 1, envView.ID, false)
	if err != nil {
		t.Fatalf("SetKeyActive(env key, false) error = %v", err)
	}
	if disabled.Active || disabled.Source != "env" {
		t.Fatalf("SetKeyActive(env key, false) view = %+v, want inactive env source", disabled)
	}
	if rec, err := st.KeyByID(envView.ID); err != nil || rec.Active {
		t.Fatalf("env key store row = (%+v, %v), want inactive", rec, err)
	}
	if pools["tavily"].Len() != 0 {
		t.Fatalf("tavily pool Len() = %d, want 0", pools["tavily"].Len())
	}

	managed, err := mgr.AddKey(ctx, 1, "tavily", "tvly-managed-key-5678", "")
	if err != nil {
		t.Fatalf("AddKey(managed) error = %v", err)
	}
	if managed.Source != "managed" || managed.Masked != "••••5678" {
		t.Fatalf("managed key view = %+v, want source managed", managed)
	}
}

func TestTokenLifecycleAndEffectiveLimits(t *testing.T) {
	mgr, st, _, _ := setupManager(t, nil)
	ctx := context.Background()
	actor := int64(999)

	name64 := strings.Repeat("a", 64)
	invalid := []struct {
		name string
		req  admin.TokenCreateRequest
		want error
	}{
		{"empty name", admin.TokenCreateRequest{}, admin.ErrInvalidName},
		{"whitespace name", admin.TokenCreateRequest{Name: "   "}, admin.ErrInvalidName},
		{"long name", admin.TokenCreateRequest{Name: strings.Repeat("n", 65)}, admin.ErrInvalidName},
		{"control name", admin.TokenCreateRequest{Name: "bad\nname"}, admin.ErrInvalidName},
		{"invalid role", admin.TokenCreateRequest{Name: "agent", Role: "owner"}, admin.ErrInvalidRole},
		{"negative rpm", admin.TokenCreateRequest{Name: "agent", RPMLimit: -1}, admin.ErrInvalidLimit},
		{"negative daily", admin.TokenCreateRequest{Name: "agent", DailyLimit: -1}, admin.ErrInvalidLimit},
		{"rpm too large", admin.TokenCreateRequest{Name: "agent", RPMLimit: 1_000_001}, admin.ErrInvalidLimit},
		{"daily too large", admin.TokenCreateRequest{Name: "agent", DailyLimit: 1_000_001}, admin.ErrInvalidLimit},
	}
	for _, tc := range invalid {
		if _, err := mgr.CreateToken(ctx, actor, tc.req); !errors.Is(err, tc.want) {
			t.Fatalf("CreateToken(%s) error = %v, want %v", tc.name, err, tc.want)
		}
	}

	defaultResult, err := mgr.CreateToken(ctx, actor, admin.TokenCreateRequest{Name: "default-agent"})
	if err != nil {
		t.Fatalf("CreateToken(default) error = %v", err)
	}
	meta := defaultResult.TokenMeta
	if defaultResult.Token == "" || !strings.HasPrefix(defaultResult.Token, "tok-") {
		t.Fatalf("CreateToken() token = %q, want tok- prefix", defaultResult.Token)
	}
	if meta.ID <= 0 || meta.Name != "default-agent" || meta.Role != store.TokenRoleStandard || !meta.Active {
		t.Fatalf("CreateToken(default) meta = %+v", meta)
	}
	if meta.RPMLimit != 0 || meta.DailyLimit != 0 || meta.EffectiveRPMLimit != 60 || meta.EffectiveDailyLimit != 0 {
		t.Fatalf("CreateToken(default) limits = %+v, want raw 0/0 and effective 60/0", meta)
	}
	if meta.IsCurrent {
		t.Fatalf("CreateToken() TokenMeta.IsCurrent = true, want false")
	}
	if meta.LastUsedAt != nil {
		t.Fatalf("CreateToken() LastUsedAt = %v, want nil", *meta.LastUsedAt)
	}
	parseTimestamp(t, meta.CreatedAt)
	parseTimestamp(t, meta.UpdatedAt)
	if rec, err := st.TokenByValue(defaultResult.Token); err != nil || rec.ID != meta.ID || rec.Role != store.TokenRoleStandard {
		t.Fatalf("TokenByValue(default) = (%+v, %v)", rec, err)
	}

	limitedResult, err := mgr.CreateToken(ctx, actor, admin.TokenCreateRequest{Name: "limited-agent", RPMLimit: 7, DailyLimit: 7})
	if err != nil {
		t.Fatalf("CreateToken(limited) error = %v", err)
	}
	if got := limitedResult.TokenMeta; got.RPMLimit != 7 || got.DailyLimit != 7 || got.EffectiveRPMLimit != 7 || got.EffectiveDailyLimit != 7 {
		t.Fatalf("CreateToken(limited) limits = %+v, want raw and effective 7/7", got)
	}

	maxResult, err := mgr.CreateToken(ctx, actor, admin.TokenCreateRequest{Name: name64, Role: " standard ", RPMLimit: 1_000_000, DailyLimit: 1_000_000})
	if err != nil {
		t.Fatalf("CreateToken(max limits) error = %v", err)
	}
	if got := maxResult.TokenMeta; got.Name != name64 || got.Role != store.TokenRoleStandard || got.EffectiveRPMLimit != 1_000_000 || got.EffectiveDailyLimit != 1_000_000 {
		t.Fatalf("CreateToken(max limits) meta = %+v", got)
	}

	adminResult, err := mgr.CreateToken(ctx, actor, admin.TokenCreateRequest{Name: "operator", Role: " ADMIN "})
	if err != nil {
		t.Fatalf("CreateToken(admin) error = %v", err)
	}
	if adminResult.TokenMeta.Role != store.TokenRoleAdmin {
		t.Fatalf("CreateToken(admin) role = %q, want admin", adminResult.TokenMeta.Role)
	}
	if rec, err := st.TokenByValue(adminResult.Token); err != nil || rec.Role != store.TokenRoleAdmin {
		t.Fatalf("TokenByValue(admin) = (%+v, %v)", rec, err)
	}
	adminID := adminResult.TokenMeta.ID

	list, err := mgr.ListTokens(adminID)
	if err != nil {
		t.Fatalf("ListTokens() error = %v", err)
	}
	if list.Defaults.RPMLimit != 60 || list.Defaults.DailyLimit != 0 {
		t.Fatalf("ListTokens() Defaults = %+v, want 60/0", list.Defaults)
	}
	if len(list.Tokens) != 4 {
		t.Fatalf("ListTokens() token count = %d, want 4", len(list.Tokens))
	}
	if got := findTokenView(t, list, defaultResult.TokenMeta.ID); got.RPMLimit != 0 || got.DailyLimit != 0 || got.EffectiveRPMLimit != 60 || got.EffectiveDailyLimit != 0 || got.IsCurrent {
		t.Fatalf("ListTokens() default view = %+v", got)
	}
	if got := findTokenView(t, list, limitedResult.TokenMeta.ID); got.EffectiveRPMLimit != 7 || got.EffectiveDailyLimit != 7 || got.IsCurrent {
		t.Fatalf("ListTokens() limited view = %+v", got)
	}
	if got := findTokenView(t, list, adminID); !got.IsCurrent {
		t.Fatalf("ListTokens(actor=%d) admin view = %+v, want is_current", adminID, got)
	}
	currentCount := 0
	for _, view := range list.Tokens {
		if view.IsCurrent {
			currentCount++
		}
	}
	if currentCount != 1 {
		t.Fatalf("ListTokens() current count = %d, want 1", currentCount)
	}
	anonList, err := mgr.ListTokens(0)
	if err != nil {
		t.Fatalf("ListTokens(0) error = %v", err)
	}
	for _, view := range anonList.Tokens {
		if view.IsCurrent {
			t.Fatalf("ListTokens(0) view %d is_current = true, want false", view.ID)
		}
	}

	usedAt := time.Date(2026, 2, 3, 4, 5, 6, 0, time.UTC)
	if err := st.TouchToken(defaultResult.TokenMeta.ID, usedAt); err != nil {
		t.Fatalf("TouchToken() error = %v", err)
	}
	list, err = mgr.ListTokens(adminID)
	if err != nil {
		t.Fatalf("ListTokens() error = %v", err)
	}
	usedView := findTokenView(t, list, defaultResult.TokenMeta.ID)
	if usedView.LastUsedAt == nil {
		t.Fatalf("ListTokens() LastUsedAt = nil, want timestamp")
	}
	if parsed := parseTimestamp(t, *usedView.LastUsedAt); !parsed.Equal(usedAt) {
		t.Fatalf("ListTokens() LastUsedAt = %v, want %v", parsed, usedAt)
	}
	if got := findTokenView(t, list, limitedResult.TokenMeta.ID); got.LastUsedAt != nil {
		t.Fatalf("ListTokens() unused LastUsedAt = %v, want nil", *got.LastUsedAt)
	}

	raw, err := json.Marshal(list)
	if err != nil {
		t.Fatalf("json.Marshal(TokenList) error = %v", err)
	}
	encoded := string(raw)
	for _, secret := range []string{defaultResult.Token, limitedResult.Token, maxResult.Token, adminResult.Token} {
		if strings.Contains(encoded, secret) {
			t.Fatalf("TokenList JSON leaked raw token: %s", encoded)
		}
	}
	if !strings.Contains(encoded, `"last_used_at":null`) {
		t.Fatalf("TokenList JSON missing null last_used_at: %s", encoded)
	}

	// Current token cannot be disabled or deleted.
	if _, err := mgr.SetTokenActive(ctx, defaultResult.TokenMeta.ID, defaultResult.TokenMeta.ID, false); !errors.Is(err, admin.ErrCurrentToken) {
		t.Fatalf("SetTokenActive(self) error = %v, want ErrCurrentToken", err)
	}
	if err := mgr.DeleteToken(ctx, defaultResult.TokenMeta.ID, defaultResult.TokenMeta.ID); !errors.Is(err, admin.ErrCurrentToken) {
		t.Fatalf("DeleteToken(self) error = %v, want ErrCurrentToken", err)
	}
	if rec, err := st.TokenByValue(defaultResult.Token); err != nil || !rec.Active {
		t.Fatalf("self-protected token = (%+v, %v), want active", rec, err)
	}

	// Last active admin token cannot be disabled or deleted by another actor.
	otherActor := defaultResult.TokenMeta.ID
	if _, err := mgr.SetTokenActive(ctx, otherActor, adminID, false); !errors.Is(err, store.ErrLastAdminToken) {
		t.Fatalf("SetTokenActive(last admin) error = %v, want store.ErrLastAdminToken", err)
	}
	if err := mgr.DeleteToken(ctx, otherActor, adminID); !errors.Is(err, store.ErrLastAdminToken) {
		t.Fatalf("DeleteToken(last admin) error = %v, want store.ErrLastAdminToken", err)
	}
	if rec, err := st.TokenByValue(adminResult.Token); err != nil || !rec.Active {
		t.Fatalf("last admin token = (%+v, %v), want active", rec, err)
	}

	disabled, err := mgr.SetTokenActive(ctx, adminID, limitedResult.TokenMeta.ID, false)
	if err != nil {
		t.Fatalf("SetTokenActive(other, false) error = %v", err)
	}
	if disabled.Active || disabled.IsCurrent {
		t.Fatalf("SetTokenActive(other, false) view = %+v, want inactive and not current", disabled)
	}
	enabled, err := mgr.SetTokenActive(ctx, adminID, limitedResult.TokenMeta.ID, true)
	if err != nil {
		t.Fatalf("SetTokenActive(other, true) error = %v", err)
	}
	if !enabled.Active || enabled.IsCurrent {
		t.Fatalf("SetTokenActive(other, true) view = %+v, want active and not current", enabled)
	}
	if err := mgr.DeleteToken(ctx, adminID, limitedResult.TokenMeta.ID); err != nil {
		t.Fatalf("DeleteToken(other) error = %v", err)
	}
	if err := mgr.DeleteToken(ctx, adminID, limitedResult.TokenMeta.ID); !errors.Is(err, store.ErrTokenNotFound) {
		t.Fatalf("DeleteToken() repeat error = %v, want store.ErrTokenNotFound", err)
	}
	if _, err := mgr.SetTokenActive(ctx, adminID, limitedResult.TokenMeta.ID, false); !errors.Is(err, store.ErrTokenNotFound) {
		t.Fatalf("SetTokenActive() deleted error = %v, want store.ErrTokenNotFound", err)
	}
	if _, err := mgr.SetTokenActive(ctx, adminID, 424242, false); !errors.Is(err, store.ErrTokenNotFound) {
		t.Fatalf("SetTokenActive() missing error = %v, want store.ErrTokenNotFound", err)
	}
	if err := mgr.DeleteToken(ctx, adminID, 424242); !errors.Is(err, store.ErrTokenNotFound) {
		t.Fatalf("DeleteToken() missing error = %v, want store.ErrTokenNotFound", err)
	}

	// A custom MaxTokenLimit bounds requested limits.
	smallMgr, _, _, _ := setupManager(t, func(opts *admin.Options) {
		opts.MaxTokenLimit = 10
	})
	if _, err := smallMgr.CreateToken(ctx, 0, admin.TokenCreateRequest{Name: "small", RPMLimit: 11}); !errors.Is(err, admin.ErrInvalidLimit) {
		t.Fatalf("CreateToken(custom max exceeded) error = %v, want ErrInvalidLimit", err)
	}
	if res, err := smallMgr.CreateToken(ctx, 0, admin.TokenCreateRequest{Name: "small", RPMLimit: 10}); err != nil || res.TokenMeta.EffectiveRPMLimit != 10 {
		t.Fatalf("CreateToken(custom max) = (%+v, %v), want limit 10", res, err)
	}
}

func TestManagerInvalidatesGuardCache(t *testing.T) {
	mgr, st, guard, _ := setupManager(t, nil)
	ctx := context.Background()

	created, err := mgr.CreateToken(ctx, 0, admin.TokenCreateRequest{Name: "agent"})
	if err != nil {
		t.Fatalf("CreateToken() error = %v", err)
	}
	adminRec, err := st.CreateTokenWithRole("ops", store.TokenRoleAdmin, 0, 0)
	if err != nil {
		t.Fatalf("CreateTokenWithRole(admin) error = %v", err)
	}
	authorize := func(token string) tokenauth.AuthResult {
		req := httptest.NewRequest(http.MethodGet, "/v1/search", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		return guard.Authorize(req)
	}
	if res := authorize(created.Token); !res.Allowed || res.TokenID != created.TokenMeta.ID {
		t.Fatalf("Authorize() before disable = %+v, want allowed for token %d", res, created.TokenMeta.ID)
	}

	view, err := mgr.SetTokenActive(ctx, adminRec.ID, created.TokenMeta.ID, false)
	if err != nil {
		t.Fatalf("SetTokenActive(false) error = %v", err)
	}
	if view.Active {
		t.Fatalf("SetTokenActive(false) view = %+v, want inactive", view)
	}
	if res := authorize(created.Token); res.Allowed || res.Status != http.StatusUnauthorized || res.Code != "unauthorized" {
		t.Fatalf("Authorize() after disable = %+v, want 401 unauthorized", res)
	}

	second, err := mgr.CreateToken(ctx, 0, admin.TokenCreateRequest{Name: "second"})
	if err != nil {
		t.Fatalf("CreateToken(second) error = %v", err)
	}
	if res := authorize(second.Token); !res.Allowed || res.TokenID != second.TokenMeta.ID {
		t.Fatalf("Authorize() before delete = %+v, want allowed", res)
	}
	if err := mgr.DeleteToken(ctx, adminRec.ID, second.TokenMeta.ID); err != nil {
		t.Fatalf("DeleteToken() error = %v", err)
	}
	if res := authorize(second.Token); res.Allowed || res.Status != http.StatusUnauthorized || res.Code != "unauthorized" {
		t.Fatalf("Authorize() after delete = %+v, want 401 unauthorized", res)
	}
}

func TestPersistKeyStateAndStaleHandle(t *testing.T) {
	mgr, st, _, pools := setupManager(t, nil)
	ctx := context.Background()
	const key = "tvly-persist-state-1234"

	view, err := mgr.AddKey(ctx, 1, "tavily", key, "primary")
	if err != nil {
		t.Fatalf("AddKey() error = %v", err)
	}
	pool := pools["tavily"]
	handle, value, ok := pool.Acquire()
	if !ok || value != key {
		t.Fatalf("Acquire() = (%d, %q, %v), want key %q", handle, value, ok, key)
	}
	list, err := mgr.ListKeys()
	if err != nil {
		t.Fatalf("ListKeys() error = %v", err)
	}
	fresh := findKeyView(t, list, view.ID)
	if fresh.CooldownUntil != nil || !fresh.Available || fresh.FailureCount != 0 {
		t.Fatalf("fresh key view = %+v, want nil cooldown, available, zero failures", fresh)
	}

	// Drive the live pool state: a 1h cooldown plus two failure strikes.
	before := time.Now().UTC()
	pool.Cool(handle, time.Hour)
	pool.Fail(handle)
	pool.Fail(handle)
	after := time.Now().UTC()

	mgr.PersistKeyState("tavily", handle)
	rec, err := st.KeyByID(view.ID)
	if err != nil {
		t.Fatalf("KeyByID() error = %v", err)
	}
	if rec.FailureCount != 2 || rec.CooldownUntil.Before(before.Add(time.Hour-time.Second)) || rec.CooldownUntil.After(after.Add(time.Hour+time.Second)) {
		t.Fatalf("persisted state = failures %d cooldown %v, want 2 and cooldown near %v", rec.FailureCount, rec.CooldownUntil, before.Add(time.Hour))
	}
	list, err = mgr.ListKeys()
	if err != nil {
		t.Fatalf("ListKeys() error = %v", err)
	}
	cooling := findKeyView(t, list, view.ID)
	if cooling.CooldownUntil == nil || cooling.Available || cooling.FailureCount != 2 {
		t.Fatalf("cooling key view = %+v, want non-nil cooldown, unavailable, 2 failures", cooling)
	}
	if parsed := parseTimestamp(t, *cooling.CooldownUntil); parsed.Before(before.Add(time.Hour-time.Second)) || parsed.After(after.Add(time.Hour+time.Second)) {
		t.Fatalf("CooldownUntil = %v, want near %v", parsed, before.Add(time.Hour))
	}

	if err := mgr.DeleteKey(ctx, 1, view.ID); err != nil {
		t.Fatalf("DeleteKey() error = %v", err)
	}
	if _, err := st.KeyByID(view.ID); !errors.Is(err, store.ErrKeyNotFound) {
		t.Fatalf("KeyByID() after delete error = %v, want store.ErrKeyNotFound", err)
	}
	mgr.PersistKeyState("tavily", handle)
	if _, err := st.KeyByID(view.ID); !errors.Is(err, store.ErrKeyNotFound) {
		t.Fatalf("stale PersistKeyState error = %v, want row to stay deleted", err)
	}
	if pool.Len() != 0 {
		t.Fatalf("pool Len() = %d after delete, want 0", pool.Len())
	}

	readded, err := mgr.AddKey(ctx, 1, "tavily", key, "again")
	if err != nil {
		t.Fatalf("AddKey(re-add) error = %v", err)
	}
	if readded.ID == view.ID {
		t.Fatalf("re-added key reused id %d", readded.ID)
	}
	pool.Fail(handle)
	mgr.PersistKeyState("tavily", handle)
	rec, err = st.KeyByID(readded.ID)
	if err != nil {
		t.Fatalf("KeyByID(re-added) error = %v", err)
	}
	if rec.FailureCount != 0 || !rec.CooldownUntil.IsZero() {
		t.Fatalf("stale handle persisted failures=%d cooldown=%v, want 0 and zero", rec.FailureCount, rec.CooldownUntil)
	}
	if _, err := st.KeyByID(view.ID); !errors.Is(err, store.ErrKeyNotFound) {
		t.Fatalf("stale handle resurrected old row: %v", err)
	}

	newHandle, newValue, ok := pool.Acquire()
	if !ok || newValue != key {
		t.Fatalf("Acquire() after re-add = (%d, %q, %v), want key %q", newHandle, newValue, ok, key)
	}
	if newHandle == handle {
		t.Fatalf("re-added key handle = old handle %d, want fresh handle", handle)
	}
	pool.Fail(newHandle)
	rec, err = st.KeyByID(readded.ID)
	if err != nil {
		t.Fatalf("KeyByID(re-added) error = %v", err)
	}
	if rec.FailureCount != 1 || rec.CooldownUntil.IsZero() {
		t.Fatalf("callback state = failures %d cooldown %v, want 1 and non-zero cooldown", rec.FailureCount, rec.CooldownUntil)
	}
	pool.Fail(newHandle)
	mgr.PersistKeyState("tavily", newHandle)
	rec, err = st.KeyByID(readded.ID)
	if err != nil {
		t.Fatalf("KeyByID(re-added) error = %v", err)
	}
	if rec.FailureCount != 2 || rec.CooldownUntil.IsZero() {
		t.Fatalf("direct persisted state = failures %d cooldown %v, want 2 and non-zero cooldown", rec.FailureCount, rec.CooldownUntil)
	}
	pool.Success(newHandle)
	rec, err = st.KeyByID(readded.ID)
	if err != nil {
		t.Fatalf("KeyByID(re-added) error = %v", err)
	}
	if rec.FailureCount != 0 || !rec.CooldownUntil.IsZero() {
		t.Fatalf("success state = failures %d cooldown %v, want 0 and zero", rec.FailureCount, rec.CooldownUntil)
	}

	mgr.PersistKeyState("unknown", 0)
	mgr.PersistKeyState("tavily", 9999)
}

func TestReenablingActiveKeyResetsPoolState(t *testing.T) {
	mgr, st, _, pools := setupManager(t, nil)
	ctx := context.Background()
	const key = "tvly-active-reset-1234"

	added, err := mgr.AddKey(ctx, 1, "tavily", key, "primary")
	if err != nil {
		t.Fatalf("AddKey() error = %v", err)
	}
	pool := pools["tavily"]
	handle, value, ok := pool.Acquire()
	if !ok || value != key {
		t.Fatalf("Acquire() = (%d, %q, %v), want key %q", handle, value, ok, key)
	}

	// Drive the live key into failure/cooldown state through the pool callback.
	pool.Fail(handle)
	if got := pool.Failures(handle); got != 1 {
		t.Fatalf("pool.Failures(handle) = %d after Fail, want 1", got)
	}
	if got := pool.Available(); got != 0 {
		t.Fatalf("pool.Available() = %d after Fail, want 0", got)
	}
	rec, err := st.KeyByID(added.ID)
	if err != nil {
		t.Fatalf("KeyByID() error = %v", err)
	}
	if rec.FailureCount != 1 || rec.CooldownUntil.IsZero() {
		t.Fatalf("store state after Fail = failures %d cooldown %v, want 1 and non-zero", rec.FailureCount, rec.CooldownUntil)
	}
	list, err := mgr.ListKeys()
	if err != nil {
		t.Fatalf("ListKeys() error = %v", err)
	}
	if got := findKeyView(t, list, added.ID); got.Available || got.FailureCount != 1 || got.CooldownUntil == nil {
		t.Fatalf("cooling view = %+v, want unavailable, 1 failure, non-nil cooldown", got)
	}

	// Enabling an already-active key resets both the stored record and the
	// retained live pool slot.
	view, err := mgr.SetKeyActive(ctx, 1, added.ID, true)
	if err != nil {
		t.Fatalf("SetKeyActive(already active, true) error = %v", err)
	}
	if !view.Active || !view.Available || view.FailureCount != 0 || view.CooldownUntil != nil {
		t.Fatalf("SetKeyActive(already active, true) view = %+v, want active, available, failures 0, nil cooldown", view)
	}
	if got := pool.Available(); got != 1 {
		t.Fatalf("pool.Available() = %d after re-enable, want 1", got)
	}
	if got := pool.Failures(handle); got != 0 {
		t.Fatalf("pool.Failures(handle) = %d after re-enable, want 0", got)
	}
	if !pool.IsActiveHandle(handle) || pool.Len() != 1 {
		t.Fatalf("pool membership after re-enable: active=%v len=%d, want handle %d active and len 1", pool.IsActiveHandle(handle), pool.Len(), handle)
	}
	rec, err = st.KeyByID(added.ID)
	if err != nil || rec.FailureCount != 0 || !rec.CooldownUntil.IsZero() {
		t.Fatalf("store state after re-enable = (%+v, %v), want failures 0 and zero cooldown", rec, err)
	}
	list, err = mgr.ListKeys()
	if err != nil {
		t.Fatalf("ListKeys() error = %v", err)
	}
	if got := findKeyView(t, list, added.ID); !got.Available || got.FailureCount != 0 || got.CooldownUntil != nil {
		t.Fatalf("view after re-enable = %+v, want available, 0 failures, nil cooldown", got)
	}

	// A later callback starts from zero rather than resurrecting old strikes.
	pool.Fail(handle)
	if got := pool.Failures(handle); got != 1 {
		t.Fatalf("pool.Failures(handle) after re-enable + Fail = %d, want 1", got)
	}
	rec, err = st.KeyByID(added.ID)
	if err != nil || rec.FailureCount != 1 {
		t.Fatalf("store state after re-enable + Fail = (%+v, %v), want failure_count 1", rec, err)
	}
}

func TestPersistKeyStateAfterReEnableDoesNotResurrectState(t *testing.T) {
	mgr, st, _, pools := setupManager(t, nil)
	ctx := context.Background()
	const key = "tvly-reenable-race-1234"

	added, err := mgr.AddKey(ctx, 1, "tavily", key, "primary")
	if err != nil {
		t.Fatalf("AddKey() error = %v", err)
	}
	pool := pools["tavily"]
	handle, value, ok := pool.Acquire()
	if !ok || value != key {
		t.Fatalf("Acquire() = (%d, %q, %v), want key %q", handle, value, ok, key)
	}

	// Put the slot and its row into failure/cooling state.
	pool.Cool(handle, time.Hour)
	pool.Fail(handle)
	rec, err := st.KeyByID(added.ID)
	if err != nil {
		t.Fatalf("KeyByID() error = %v", err)
	}
	_, prevFails, prevCooldown, ok := pool.State(handle)
	if !ok || prevFails != 1 || prevCooldown.IsZero() {
		t.Fatalf("State(handle) = (_, %d, %v, %v), want failures 1 and non-zero cooldown", prevFails, prevCooldown, ok)
	}
	if rec.FailureCount != 1 || rec.CooldownUntil.IsZero() {
		t.Fatalf("store state before re-enable = failures %d cooldown %v, want 1 and non-zero", rec.FailureCount, rec.CooldownUntil)
	}

	// Re-enabling the key resets both the DB row and the live slot.
	view, err := mgr.SetKeyActive(ctx, 1, added.ID, true)
	if err != nil {
		t.Fatalf("SetKeyActive(true) error = %v", err)
	}
	if !view.Available || view.FailureCount != 0 || view.CooldownUntil != nil {
		t.Fatalf("SetKeyActive(true) view = %+v, want available with zero failures and nil cooldown", view)
	}

	// A late callback must not resurrect the pre-reset state; PersistKeyState
	// reads the live slot rather than any snapshot the callback carried.
	mgr.PersistKeyState("tavily", handle)

	rec, err = st.KeyByID(added.ID)
	if err != nil {
		t.Fatalf("KeyByID() after late callback error = %v", err)
	}
	if rec.FailureCount != 0 || !rec.CooldownUntil.IsZero() {
		t.Fatalf("store state after late callback = failures %d cooldown %v, want 0 and zero", rec.FailureCount, rec.CooldownUntil)
	}
	if got := pool.Failures(handle); got != 0 {
		t.Fatalf("pool.Failures(handle) after late callback = %d, want 0", got)
	}
	if got := pool.Available(); got != 1 {
		t.Fatalf("pool.Available() after late callback = %d, want 1", got)
	}
	if _, fails, cooldown, ok := pool.State(handle); !ok || fails != 0 || !cooldown.IsZero() {
		t.Fatalf("pool.State(handle) after late callback = (_, %d, %v, %v), want 0 failures and zero cooldown", fails, cooldown, ok)
	}
	list, err := mgr.ListKeys()
	if err != nil {
		t.Fatalf("ListKeys() error = %v", err)
	}
	if got := findKeyView(t, list, added.ID); !got.Available || got.FailureCount != 0 || got.CooldownUntil != nil {
		t.Fatalf("view after late callback = %+v, want available, 0 failures, nil cooldown", got)
	}
}

func TestNewValidationAndSeeding(t *testing.T) {
	if _, err := admin.New(admin.Options{}); err == nil {
		t.Fatalf("New(nil store) error = nil, want error")
	}
	st := openStore(t)
	if _, err := admin.New(admin.Options{Store: st, KeyedProviders: []string{"tavily"}}); err == nil {
		t.Fatalf("New(missing pool) error = nil, want error")
	}
	if _, err := admin.New(admin.Options{
		Store:          st,
		KeyedProviders: []string{"tavily"},
		Pools:          map[string]*keypool.Pool{"tavily": nil},
	}); err == nil {
		t.Fatalf("New(nil pool) error = nil, want error")
	}
	if _, err := st.AddKey("tavily", "tvly-existing-key-1234", ""); err != nil {
		t.Fatalf("seed tavily AddKey() error = %v", err)
	}
	if _, err := st.AddKey("exa", "exa-existing-key-1234", ""); err != nil {
		t.Fatalf("seed exa AddKey() error = %v", err)
	}
	mgr, err := admin.New(admin.Options{
		Store:          st,
		KeyedProviders: []string{"exa", "tavily", "firecrawl"},
		EnvVars:        map[string][]string{"tavily": {"TRELLIS_TAVILY_API_KEY"}},
		Pools: map[string]*keypool.Pool{
			"tavily":    keypool.NewWithOptions(nil, keypool.Options{}),
			"exa":       keypool.NewWithOptions(nil, keypool.Options{}),
			"firecrawl": keypool.NewWithOptions(nil, keypool.Options{}),
		},
	})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	if !mgr.HasKeys("tavily") || !mgr.HasKeys("exa") {
		t.Fatalf("HasKeys() = tavily:%v exa:%v, want both true from seeded rows", mgr.HasKeys("tavily"), mgr.HasKeys("exa"))
	}
	if mgr.HasKeys("firecrawl") || mgr.HasKeys("unknown") || mgr.HasKeys("   ") {
		t.Fatalf("HasKeys() = firecrawl:%v unknown:%v blank:%v, want false", mgr.HasKeys("firecrawl"), mgr.HasKeys("unknown"), mgr.HasKeys("   "))
	}
	if !mgr.HasKeys(" TAVILY ") {
		t.Fatalf("HasKeys(\" TAVILY \") = false, want true")
	}
	list, err := mgr.ListKeys()
	if err != nil {
		t.Fatalf("ListKeys() error = %v", err)
	}
	if len(list.Providers) != 3 || list.Providers[0].Name != "exa" || list.Providers[1].Name != "tavily" || list.Providers[2].Name != "firecrawl" {
		t.Fatalf("ListKeys() Providers = %+v, want exa, tavily, firecrawl order", list.Providers)
	}
	if got := list.Providers[1].EnvVars; len(got) != 1 || got[0] != "TRELLIS_TAVILY_API_KEY" {
		t.Fatalf("tavily EnvVars = %v", got)
	}
	if got := list.Providers[0].EnvVars; got == nil || len(got) != 0 {
		t.Fatalf("exa EnvVars = %v, want non-nil empty slice", got)
	}
}

func TestEmptyListCollectionsEncodeAsArrays(t *testing.T) {
	mgr, _, _, _ := setupManager(t, func(opts *admin.Options) {
		opts.EnvVars = map[string][]string{"tavily": {"TRELLIS_TAVILY_API_KEY"}}
	})
	keys, err := mgr.ListKeys()
	if err != nil {
		t.Fatalf("ListKeys() error = %v", err)
	}
	if keys.Keys == nil || len(keys.Keys) != 0 {
		t.Fatalf("ListKeys() keys = %#v, want non-nil empty slice", keys.Keys)
	}
	keyJSON, err := json.Marshal(keys)
	if err != nil {
		t.Fatalf("json.Marshal(KeyList) error = %v", err)
	}
	if !strings.Contains(string(keyJSON), `"keys":[]`) {
		t.Fatalf("KeyList JSON keys encoded as null: %s", keyJSON)
	}
	if !strings.Contains(string(keyJSON), `"env_vars":[]`) {
		t.Fatalf("KeyList JSON empty env_vars encoded as null: %s", keyJSON)
	}

	tokens, err := mgr.ListTokens(0)
	if err != nil {
		t.Fatalf("ListTokens() error = %v", err)
	}
	if tokens.Tokens == nil || len(tokens.Tokens) != 0 {
		t.Fatalf("ListTokens() tokens = %#v, want non-nil empty slice", tokens.Tokens)
	}
	tokenJSON, err := json.Marshal(tokens)
	if err != nil {
		t.Fatalf("json.Marshal(TokenList) error = %v", err)
	}
	if !strings.Contains(string(tokenJSON), `"tokens":[]`) {
		t.Fatalf("TokenList JSON tokens encoded as null: %s", tokenJSON)
	}
	if !strings.Contains(string(tokenJSON), `"defaults":{"rpm_limit":60,"daily_limit":0}`) {
		t.Fatalf("TokenList JSON defaults = %s", tokenJSON)
	}
}

func TestAuditLogsExcludeSecrets(t *testing.T) {
	var logs bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	var actor int64
	mgr, _, _, _ := setupManager(t, func(opts *admin.Options) {
		opts.Logger = logger
		rec, err := opts.Store.CreateTokenWithRole("ops", store.TokenRoleAdmin, 0, 0)
		if err != nil {
			t.Fatalf("seed admin token error = %v", err)
		}
		actor = rec.ID
	})
	ctx := reqid.With(context.Background(), "req-audit-1")
	const (
		secretKey   = "tvly-audit-secret-key-9876"
		secretLabel = "TOP-SECRET-LABEL"
		tokenName   = "secret-token-name"
	)

	view, err := mgr.AddKey(ctx, actor, "tavily", secretKey, secretLabel)
	if err != nil {
		t.Fatalf("AddKey() error = %v", err)
	}
	if _, err := mgr.SetKeyActive(ctx, actor, view.ID, false); err != nil {
		t.Fatalf("SetKeyActive(false) error = %v", err)
	}
	if _, err := mgr.SetKeyActive(ctx, actor, view.ID, true); err != nil {
		t.Fatalf("SetKeyActive(true) error = %v", err)
	}
	if err := mgr.DeleteKey(ctx, actor, view.ID); err != nil {
		t.Fatalf("DeleteKey() error = %v", err)
	}
	created, err := mgr.CreateToken(ctx, actor, admin.TokenCreateRequest{Name: tokenName})
	if err != nil {
		t.Fatalf("CreateToken() error = %v", err)
	}
	if _, err := mgr.SetTokenActive(ctx, actor, created.TokenMeta.ID, false); err != nil {
		t.Fatalf("SetTokenActive(false) error = %v", err)
	}
	if _, err := mgr.SetTokenActive(ctx, actor, created.TokenMeta.ID, true); err != nil {
		t.Fatalf("SetTokenActive(true) error = %v", err)
	}
	if err := mgr.DeleteToken(ctx, actor, created.TokenMeta.ID); err != nil {
		t.Fatalf("DeleteToken() error = %v", err)
	}

	out := logs.String()
	for _, secret := range []string{secretKey, secretLabel, created.Token} {
		if strings.Contains(out, secret) {
			t.Fatalf("audit logs leaked %q: %s", secret, out)
		}
	}
	wantActions := []string{"key.add", "key.disable", "key.enable", "key.remove", "token.create", "token.disable", "token.enable", "token.remove"}
	gotActions := make(map[string]bool, len(wantActions))
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		if line == "" {
			continue
		}
		var entry map[string]any
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			t.Fatalf("log line is not JSON: %v (%s)", err, line)
		}
		if entry["msg"] != "admin mutation" {
			t.Fatalf("log msg = %v, want admin mutation", entry["msg"])
		}
		if entry["request_id"] != "req-audit-1" {
			t.Fatalf("log request_id = %v, want req-audit-1", entry["request_id"])
		}
		if entry["actor_token_id"] != float64(actor) {
			t.Fatalf("log actor_token_id = %v, want %d", entry["actor_token_id"], actor)
		}
		if entry["outcome"] != "ok" {
			t.Fatalf("log outcome = %v, want ok", entry["outcome"])
		}
		action, _ := entry["action"].(string)
		gotActions[action] = true
	}
	for _, action := range wantActions {
		if !gotActions[action] {
			t.Fatalf("audit logs missing action %q: %s", action, out)
		}
	}
}

func TestTokenViewSourceManagedAndEnv(t *testing.T) {
	mgr, st, _, _ := setupManager(t, nil)
	ctx := context.Background()

	created, err := mgr.CreateToken(ctx, 0, admin.TokenCreateRequest{Name: "managed-token"})
	if err != nil {
		t.Fatalf("CreateToken() error = %v", err)
	}
	if created.TokenMeta.Source != "managed" {
		t.Fatalf("CreateToken() Source = %q, want managed", created.TokenMeta.Source)
	}
	list, err := mgr.ListTokens(0)
	if err != nil {
		t.Fatalf("ListTokens() error = %v", err)
	}
	if got := findTokenView(t, list, created.TokenMeta.ID); got.Source != "managed" {
		t.Fatalf("ListTokens() managed Source = %q, want managed", got.Source)
	}
	if _, err := mgr.CreateToken(ctx, 0, admin.TokenCreateRequest{Name: "managed-admin", Role: "admin"}); err != nil {
		t.Fatalf("CreateToken(admin) error = %v", err)
	}

	if _, err := st.ReconcileEnvAdminToken("tok-env-admin-for-test"); err != nil {
		t.Fatalf("ReconcileEnvAdminToken() error = %v", err)
	}
	list, err = mgr.ListTokens(0)
	if err != nil {
		t.Fatalf("ListTokens() after reconcile error = %v", err)
	}
	var envView admin.TokenView
	for _, view := range list.Tokens {
		if view.Source == "env" {
			envView = view
			break
		}
	}
	if envView.ID == 0 || envView.Name != "env-admin" || envView.Role != store.TokenRoleAdmin ||
		!envView.Active || envView.Source != "env" {
		t.Fatalf("env token view = %+v, want active env-sourced admin", envView)
	}
	if got := findTokenView(t, list, created.TokenMeta.ID); got.Source != "managed" || !got.Active {
		t.Fatalf("managed token view after env reconcile = %+v, want active managed", got)
	}
	if _, err := mgr.SetTokenActive(ctx, 0, envView.ID, false); !errors.Is(err, store.ErrEnvManagedToken) {
		t.Fatalf("SetTokenActive(env, false) error = %v, want ErrEnvManagedToken", err)
	}
	if err := mgr.DeleteToken(ctx, 0, envView.ID); !errors.Is(err, store.ErrEnvManagedToken) {
		t.Fatalf("DeleteToken(env) error = %v, want ErrEnvManagedToken", err)
	}
}

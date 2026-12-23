package admin

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/jveko/trellis/internal/keypool"
	"github.com/jveko/trellis/internal/reqid"
	"github.com/jveko/trellis/internal/store"
	"github.com/jveko/trellis/internal/tokenauth"
)

const defaultMaxTokenLimit = 1_000_000

// Options configures a Manager. KeyedProviders lists the providers that accept
// API keys; each must have a non-nil pool in Pools. EnvKeys maps providers to
// key values sourced from environment configuration; those keys are reported
// as env-sourced and cannot be deleted.
type Options struct {
	Store          *store.Store
	Guard          *tokenauth.Guard
	Logger         *slog.Logger
	KeyedProviders []string
	EnvVars        map[string][]string
	EnvKeys        map[string][]string
	Pools          map[string]*keypool.Pool
	DefaultRPM     int
	DefaultDaily   int
	MaxTokenLimit  int
}

// Manager serializes key and token mutations and keeps the store, live key
// pools, and auth guard cache consistent.
type Manager struct {
	mu            sync.Mutex
	store         *store.Store
	guard         *tokenauth.Guard
	logger        *slog.Logger
	keyed         map[string]struct{}
	keyedOrder    []string
	envVars       map[string][]string
	envKeys       map[string]map[string]struct{}
	pools         map[string]*keypool.Pool
	hasKeys       map[string]int
	defaultRPM    int
	defaultDaily  int
	maxTokenLimit int
	now           func() time.Time
}

// New validates opts and builds a Manager seeded with the store's current key
// counts per provider.
func New(opts Options) (*Manager, error) {
	if opts.Store == nil {
		return nil, errors.New("admin: store is required")
	}
	m := &Manager{
		store:         opts.Store,
		guard:         opts.Guard,
		logger:        opts.Logger,
		keyed:         make(map[string]struct{}, len(opts.KeyedProviders)),
		envVars:       make(map[string][]string, len(opts.EnvVars)),
		envKeys:       make(map[string]map[string]struct{}, len(opts.EnvKeys)),
		pools:         make(map[string]*keypool.Pool, len(opts.Pools)),
		hasKeys:       make(map[string]int),
		defaultRPM:    opts.DefaultRPM,
		defaultDaily:  opts.DefaultDaily,
		maxTokenLimit: opts.MaxTokenLimit,
		now:           time.Now,
	}
	if m.maxTokenLimit <= 0 {
		m.maxTokenLimit = defaultMaxTokenLimit
	}
	for name, pool := range opts.Pools {
		normalized := normalizeName(name)
		if normalized == "" || pool == nil {
			continue
		}
		m.pools[normalized] = pool
	}
	for _, raw := range opts.KeyedProviders {
		name := normalizeName(raw)
		if name == "" {
			return nil, errors.New("admin: keyed provider name must not be empty")
		}
		if _, ok := m.keyed[name]; ok {
			continue
		}
		if m.pools[name] == nil {
			return nil, fmt.Errorf("admin: missing key pool for provider %q", name)
		}
		m.keyed[name] = struct{}{}
		m.keyedOrder = append(m.keyedOrder, name)
	}
	for provider, vars := range opts.EnvVars {
		name := normalizeName(provider)
		if name == "" {
			continue
		}
		copied := make([]string, len(vars))
		copy(copied, vars)
		m.envVars[name] = copied
	}
	for provider, keys := range opts.EnvKeys {
		name := normalizeName(provider)
		if name == "" {
			continue
		}
		set := m.envKeys[name]
		if set == nil {
			set = make(map[string]struct{}, len(keys))
			m.envKeys[name] = set
		}
		for _, raw := range keys {
			key := strings.TrimSpace(raw)
			if key == "" {
				continue
			}
			set[key] = struct{}{}
		}
	}
	records, err := opts.Store.ListKeys("")
	if err != nil {
		return nil, fmt.Errorf("admin: load keys: %w", err)
	}
	for _, rec := range records {
		m.hasKeys[rec.Provider]++
	}
	return m, nil
}

func normalizeName(v string) string {
	return strings.ToLower(strings.TrimSpace(v))
}

// HasKeys reports whether any stored key record exists for provider, including
// disabled records.
func (m *Manager) HasKeys(provider string) bool {
	name := normalizeName(provider)
	if name == "" {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.hasKeys[name] > 0
}

// PersistKeyState persists the live rotation state of the key identified by an
// active pool handle. The state is read from the pool under its lock instead of
// trusting a callback snapshot, so a late callback after a concurrent reset
// cannot resurrect stale state. Inactive, unknown, and record-less (ID 0)
// handles are ignored.
func (m *Manager) PersistKeyState(provider string, handle int) {
	provider = normalizeName(provider)
	m.mu.Lock()
	defer m.mu.Unlock()
	pool := m.pools[provider]
	if pool == nil {
		return
	}
	keyID, fails, cooldownUntil, ok := pool.State(handle)
	if !ok || keyID == 0 {
		return
	}
	if err := m.store.UpdateKeyStateByID(keyID, int(fails), cooldownUntil); err != nil && m.logger != nil {
		m.logger.Warn("persist key state failed", "provider", provider, "key_id", keyID, "error", err)
	}
}

func (m *Manager) validateProvider(raw string) (string, error) {
	name := normalizeName(raw)
	if _, ok := m.keyed[name]; !ok {
		return "", ErrInvalidProvider
	}
	return name, nil
}

func validateKey(raw string) (string, error) {
	key := strings.TrimSpace(raw)
	if key == "" || len(key) > 1024 {
		return "", ErrInvalidKey
	}
	for _, r := range key {
		if unicode.IsControl(r) || unicode.IsSpace(r) {
			return "", ErrInvalidKey
		}
	}
	return key, nil
}

func validateLabel(raw string) (string, error) {
	label := strings.TrimSpace(raw)
	if utf8.RuneCountInString(label) > 64 {
		return "", ErrInvalidLabel
	}
	for _, r := range label {
		if unicode.IsControl(r) {
			return "", ErrInvalidLabel
		}
	}
	return label, nil
}

func validateTokenName(raw string) (string, error) {
	name := strings.TrimSpace(raw)
	if name == "" || utf8.RuneCountInString(name) > 64 {
		return "", ErrInvalidName
	}
	for _, r := range name {
		if unicode.IsControl(r) {
			return "", ErrInvalidName
		}
	}
	return name, nil
}

func normalizeRole(raw string) (string, error) {
	role := strings.ToLower(strings.TrimSpace(raw))
	if role == "" {
		role = store.TokenRoleStandard
	}
	if role != store.TokenRoleStandard && role != store.TokenRoleAdmin {
		return "", ErrInvalidRole
	}
	return role, nil
}

func (m *Manager) validateLimit(limit int) error {
	if limit < 0 || limit > m.maxTokenLimit {
		return ErrInvalidLimit
	}
	return nil
}

func (m *Manager) isEnvKey(provider, key string) bool {
	set, ok := m.envKeys[normalizeName(provider)]
	if !ok {
		return false
	}
	_, ok = set[key]
	return ok
}

// refreshPoolLocked reconciles a provider's live pool with the store's active
// key records. Callers must hold m.mu.
func (m *Manager) refreshPoolLocked(provider string) error {
	pool := m.pools[provider]
	if pool == nil {
		return nil
	}
	records, err := m.store.ActiveKeys(provider)
	if err != nil {
		return err
	}
	keys := make([]keypool.Key, 0, len(records))
	for _, rec := range records {
		var fails uint32
		if rec.FailureCount > 0 {
			fails = uint32(rec.FailureCount)
		}
		keys = append(keys, keypool.Key{
			ID:            rec.ID,
			Value:         rec.Key,
			Fails:         fails,
			CooldownUntil: rec.CooldownUntil,
		})
	}
	pool.Sync(keys)
	return nil
}

func (m *Manager) keyView(rec store.KeyRecord) KeyView {
	source := "managed"
	if m.isEnvKey(rec.Provider, rec.Key) {
		source = "env"
	}
	available := rec.Active && (rec.CooldownUntil.IsZero() || !rec.CooldownUntil.After(m.now()))
	return KeyView{
		ID:            rec.ID,
		Provider:      rec.Provider,
		Label:         rec.Label,
		Masked:        maskSecret(rec.Key),
		Active:        rec.Active,
		Available:     available,
		Source:        source,
		FailureCount:  rec.FailureCount,
		CooldownUntil: nullableTime(rec.CooldownUntil),
		CreatedAt:     formatTime(rec.CreatedAt),
		UpdatedAt:     formatTime(rec.UpdatedAt),
	}
}

func (m *Manager) tokenView(rec store.TokenRecord, actor int64) TokenView {
	effectiveRPM := rec.RPMLimit
	if effectiveRPM == 0 {
		effectiveRPM = m.defaultRPM
	}
	effectiveDaily := rec.DailyLimit
	if effectiveDaily == 0 {
		effectiveDaily = m.defaultDaily
	}
	source := "managed"
	if rec.Source == "env" {
		source = "env"
	}
	return TokenView{
		ID:                  rec.ID,
		Name:                rec.Name,
		Role:                rec.Role,
		Active:              rec.Active,
		Source:              source,
		RPMLimit:            rec.RPMLimit,
		DailyLimit:          rec.DailyLimit,
		EffectiveRPMLimit:   effectiveRPM,
		EffectiveDailyLimit: effectiveDaily,
		CreatedAt:           formatTime(rec.CreatedAt),
		UpdatedAt:           formatTime(rec.UpdatedAt),
		LastUsedAt:          nullableTime(rec.LastUsedAt),
		IsCurrent:           actor != 0 && rec.ID == actor,
	}
}

func (m *Manager) audit(ctx context.Context, action string, actor int64, attrs ...any) {
	if m.logger == nil {
		return
	}
	base := []any{
		"action", action,
		"actor_token_id", actor,
		"request_id", reqid.FromContext(ctx),
		"outcome", "ok",
	}
	m.logger.Info("admin mutation", append(base, attrs...)...)
}

// ListKeys returns all provider key records with provider metadata. Raw key
// values are never included.
func (m *Manager) ListKeys() (KeyList, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	records, err := m.store.ListKeys("")
	if err != nil {
		return KeyList{}, err
	}
	views := make([]KeyView, 0, len(records))
	for _, rec := range records {
		views = append(views, m.keyView(rec))
	}
	providers := make([]ProviderOption, 0, len(m.keyedOrder))
	for _, name := range m.keyedOrder {
		vars := append([]string{}, m.envVars[name]...)
		providers = append(providers, ProviderOption{Name: name, EnvVars: vars})
	}
	return KeyList{Keys: views, Providers: providers}, nil
}

// AddKey validates and stores a new key, reconciles the live pool, and returns
// its secret-free view.
func (m *Manager) AddKey(ctx context.Context, actor int64, provider, key, label string) (KeyView, error) {
	prov, err := m.validateProvider(provider)
	if err != nil {
		return KeyView{}, err
	}
	key, err = validateKey(key)
	if err != nil {
		return KeyView{}, err
	}
	label, err = validateLabel(label)
	if err != nil {
		return KeyView{}, err
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	rec, err := m.store.AddKey(prov, key, label)
	if err != nil {
		return KeyView{}, err
	}
	m.hasKeys[prov]++
	if err := m.refreshPoolLocked(prov); err != nil {
		return KeyView{}, err
	}
	view := m.keyView(rec)
	m.audit(ctx, "key.add", actor, "provider", prov, "key_id", rec.ID)
	return view, nil
}

// SetKeyActive enables or disables a key, reconciles the live pool, and
// returns its secret-free view.
func (m *Manager) SetKeyActive(ctx context.Context, actor, id int64, active bool) (KeyView, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, err := m.store.SetActive(id, active)
	if err != nil {
		return KeyView{}, err
	}
	if err := m.refreshPoolLocked(rec.Provider); err != nil {
		return KeyView{}, err
	}
	if active {
		// Sync retains rotation state for an already-active slot, while the
		// store reset it; mirror the reset into the live pool.
		if pool := m.pools[rec.Provider]; pool != nil {
			pool.ResetState(rec.ID)
		}
	}
	view := m.keyView(rec)
	action := "key.disable"
	if active {
		action = "key.enable"
	}
	m.audit(ctx, action, actor, "provider", rec.Provider, "key_id", rec.ID)
	return view, nil
}

// DeleteKey removes a managed key and reconciles the live pool. Keys sourced
// from environment configuration cannot be deleted.
func (m *Manager) DeleteKey(ctx context.Context, actor, id int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, err := m.store.KeyByID(id)
	if err != nil {
		return err
	}
	if m.isEnvKey(rec.Provider, rec.Key) {
		return ErrEnvManagedKey
	}
	if err := m.store.DeleteKey(id); err != nil {
		return err
	}
	if m.hasKeys[rec.Provider] > 0 {
		m.hasKeys[rec.Provider]--
	}
	if err := m.refreshPoolLocked(rec.Provider); err != nil {
		return err
	}
	m.audit(ctx, "key.remove", actor, "provider", rec.Provider, "key_id", id)
	return nil
}

// ListTokens returns all token metadata with effective limits and manager
// defaults. Raw token values are never included.
func (m *Manager) ListTokens(actor int64) (TokenList, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	records, err := m.store.ListTokens()
	if err != nil {
		return TokenList{}, err
	}
	views := make([]TokenView, 0, len(records))
	for _, rec := range records {
		views = append(views, m.tokenView(rec, actor))
	}
	return TokenList{
		Tokens: views,
		Defaults: TokenDefaults{
			RPMLimit:   m.defaultRPM,
			DailyLimit: m.defaultDaily,
		},
	}, nil
}

// CreateToken validates the request, creates a token, and returns its
// plaintext value once alongside secret-free metadata.
func (m *Manager) CreateToken(ctx context.Context, actor int64, req TokenCreateRequest) (TokenCreateResult, error) {
	name, err := validateTokenName(req.Name)
	if err != nil {
		return TokenCreateResult{}, err
	}
	role, err := normalizeRole(req.Role)
	if err != nil {
		return TokenCreateResult{}, err
	}
	if err := m.validateLimit(req.RPMLimit); err != nil {
		return TokenCreateResult{}, err
	}
	if err := m.validateLimit(req.DailyLimit); err != nil {
		return TokenCreateResult{}, err
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	rec, err := m.store.CreateTokenWithRole(name, role, req.RPMLimit, req.DailyLimit)
	if err != nil {
		return TokenCreateResult{}, err
	}
	result := TokenCreateResult{
		Token:     rec.Token,
		TokenMeta: m.tokenView(rec, 0),
	}
	m.audit(ctx, "token.create", actor, "role", role, "token_id", rec.ID)
	return result, nil
}

// SetTokenActive enables or disables a token and invalidates cached auth
// lookups. The current request's token cannot be modified.
func (m *Manager) SetTokenActive(ctx context.Context, actor, id int64, active bool) (TokenView, error) {
	if actor != 0 && id == actor {
		return TokenView{}, ErrCurrentToken
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, err := m.store.SetTokenActive(id, active)
	if err != nil {
		return TokenView{}, err
	}
	if m.guard != nil {
		m.guard.InvalidateTokens()
	}
	view := m.tokenView(rec, actor)
	action := "token.disable"
	if active {
		action = "token.enable"
	}
	m.audit(ctx, action, actor, "role", rec.Role, "token_id", rec.ID)
	return view, nil
}

// DeleteToken removes a token and invalidates cached auth lookups. The current
// request's token cannot be deleted.
func (m *Manager) DeleteToken(ctx context.Context, actor, id int64) error {
	if actor != 0 && id == actor {
		return ErrCurrentToken
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.store.DeleteToken(id); err != nil {
		return err
	}
	if m.guard != nil {
		m.guard.InvalidateTokens()
	}
	m.audit(ctx, "token.remove", actor, "token_id", id)
	return nil
}

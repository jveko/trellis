// Package admin provides the key and token management service used by the
// admin API. It owns validation, secret-free DTOs, live pool reconciliation,
// auth cache invalidation, and audit logging.
package admin

import (
	"errors"
	"time"
)

// Sentinel errors surfaced to management callers. Store errors such as
// store.ErrDuplicateKey, store.ErrKeyNotFound, store.ErrTokenNotFound, and
// store.ErrLastAdminToken pass through unchanged.
var (
	ErrInvalidProvider = errors.New("invalid provider")
	ErrInvalidKey      = errors.New("invalid key")
	ErrInvalidLabel    = errors.New("invalid label")
	ErrInvalidName     = errors.New("invalid token name")
	ErrInvalidRole     = errors.New("invalid token role")
	ErrInvalidLimit    = errors.New("invalid token limit")
	ErrEnvManagedKey   = errors.New("environment-managed key cannot be deleted")
	ErrCurrentToken    = errors.New("cannot modify current token")
)

// KeyView is the secret-free representation of one provider key.
type KeyView struct {
	ID            int64   `json:"id"`
	Provider      string  `json:"provider"`
	Label         string  `json:"label"`
	Masked        string  `json:"masked"`
	Active        bool    `json:"active"`
	Available     bool    `json:"available"`
	Source        string  `json:"source"`
	FailureCount  int     `json:"failure_count"`
	CooldownUntil *string `json:"cooldown_until"`
	CreatedAt     string  `json:"created_at"`
	UpdatedAt     string  `json:"updated_at"`
}

// ProviderOption describes one key-capable provider and its env vars.
type ProviderOption struct {
	Name    string   `json:"name"`
	EnvVars []string `json:"env_vars"`
}

// KeyList is the provider key listing with provider metadata.
type KeyList struct {
	Keys      []KeyView        `json:"keys"`
	Providers []ProviderOption `json:"providers"`
}

// TokenView is the secret-free representation of one API token.
type TokenView struct {
	ID                  int64   `json:"id"`
	Name                string  `json:"name"`
	Role                string  `json:"role"`
	Active              bool    `json:"active"`
	Source              string  `json:"source"`
	RPMLimit            int     `json:"rpm_limit"`
	DailyLimit          int     `json:"daily_limit"`
	EffectiveRPMLimit   int     `json:"effective_rpm_limit"`
	EffectiveDailyLimit int     `json:"effective_daily_limit"`
	CreatedAt           string  `json:"created_at"`
	UpdatedAt           string  `json:"updated_at"`
	LastUsedAt          *string `json:"last_used_at"`
	IsCurrent           bool    `json:"is_current"`
}

// TokenDefaults reports the server-wide default token limits.
type TokenDefaults struct {
	RPMLimit   int `json:"rpm_limit"`
	DailyLimit int `json:"daily_limit"`
}

// TokenList is the token listing with manager defaults.
type TokenList struct {
	Tokens   []TokenView   `json:"tokens"`
	Defaults TokenDefaults `json:"defaults"`
}

// TokenCreateRequest is the input for creating a new API token.
type TokenCreateRequest struct {
	Name       string `json:"name"`
	Role       string `json:"role"`
	RPMLimit   int    `json:"rpm_limit"`
	DailyLimit int    `json:"daily_limit"`
}

// TokenCreateResult carries the plaintext token shown once at creation and
// its secret-free metadata.
type TokenCreateResult struct {
	Token     string    `json:"token"`
	TokenMeta TokenView `json:"token_meta"`
}

const (
	maskPrefix       = "••••"
	maskVisibleRunes = 4
	maskMinRunes     = 12
)

// formatTime renders t as RFC3339 in UTC.
func formatTime(t time.Time) string {
	return t.UTC().Format(time.RFC3339)
}

// nullableTime renders t as RFC3339 UTC, or nil when t is zero.
func nullableTime(t time.Time) *string {
	if t.IsZero() {
		return nil
	}
	s := formatTime(t)
	return &s
}

// maskSecret hides a key except its last four runes when it is at least 12
// runes long; shorter keys are fully masked.
func maskSecret(v string) string {
	runes := []rune(v)
	if len(runes) < maskMinRunes {
		return maskPrefix
	}
	return maskPrefix + string(runes[len(runes)-maskVisibleRunes:])
}

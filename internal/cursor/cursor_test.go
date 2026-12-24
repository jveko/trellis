package cursor

import (
	"encoding/base64"
	"errors"
	"strings"
	"testing"
	"time"
)

func fixedSigner(secret string, maxAge time.Duration, current *time.Time) *Signer {
	s := NewSigner(secret, maxAge)
	s.now = func() time.Time { return *current }
	return s
}

func TestEncodeDecodeRoundTrip(t *testing.T) {
	t.Parallel()
	now := time.UnixMilli(1_800_000_000_123).UTC()
	s := fixedSigner("test-secret", 0, &now)

	payload := Payload{
		Query:    "golang 并发 search",
		Page:     3,
		PageSize: 7,
		CacheKey: "cache-key-42",
	}
	token, err := s.Encode(payload)
	if err != nil {
		t.Fatalf("Encode() error = %v", err)
	}
	if len(token) != 32 || strings.Contains(token, ".") {
		t.Fatalf("token = %q (len %d), want 32-char opaque token without separators", token, len(token))
	}
	if strings.Contains(token, "golang") {
		t.Fatalf("token %q leaks query text", token)
	}
	rawToken, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil || len(rawToken) != tokenBytes {
		t.Fatalf("decoded token len = %d (err %v), want %d", len(rawToken), err, tokenBytes)
	}
	got, err := s.Decode(token)
	if err != nil {
		t.Fatalf("Decode() error = %v", err)
	}
	want := payload
	want.IssuedAt = now.UnixMilli()
	if got != want {
		t.Fatalf("Decode() = %+v, want %+v", got, want)
	}
	if trimmed, err := s.Decode("  " + token + "\n"); err != nil || trimmed != want {
		t.Fatalf("Decode(trimmed) = (%+v, %v), want %+v", trimmed, err, want)
	}

	explicit := Payload{
		Query:    "explicit time",
		Page:     1,
		PageSize: 5,
		CacheKey: "k",
		IssuedAt: now.Add(-30 * time.Second).UnixMilli(),
	}
	explicitToken, err := s.Encode(explicit)
	if err != nil {
		t.Fatalf("Encode(explicit) error = %v", err)
	}
	gotExplicit, err := s.Decode(explicitToken)
	if err != nil {
		t.Fatalf("Decode(explicit) error = %v", err)
	}
	if gotExplicit != explicit {
		t.Fatalf("Decode(explicit) = %+v, want %+v", gotExplicit, explicit)
	}
}

func TestDecodeRejectsTamperedAndMalformedTokens(t *testing.T) {
	t.Parallel()
	now := time.UnixMilli(1_800_000_000_000).UTC()
	s := fixedSigner("test-secret", 0, &now)
	valid, err := s.Encode(Payload{Query: "golang search", Page: 1, PageSize: 5, CacheKey: "k"})
	if err != nil {
		t.Fatalf("Encode() error = %v", err)
	}
	raw, err := base64.RawURLEncoding.DecodeString(valid)
	if err != nil {
		t.Fatalf("decode valid token: %v", err)
	}
	tamperedID := append([]byte(nil), raw...)
	tamperedID[0] ^= 1
	tamperedMAC := append([]byte(nil), raw...)
	tamperedMAC[len(tamperedMAC)-1] ^= 1
	other := fixedSigner("different-secret", 0, &now)
	otherToken, err := other.Encode(Payload{Query: "q", Page: 1, PageSize: 5, CacheKey: "k"})
	if err != nil {
		t.Fatalf("Encode(other secret) error = %v", err)
	}

	tests := []struct {
		name  string
		token string
	}{
		{name: "empty", token: ""},
		{name: "whitespace", token: "   "},
		{name: "invalid base64", token: "not-a-valid-token!"},
		{name: "too short", token: base64.RawURLEncoding.EncodeToString(raw[:len(raw)-1])},
		{name: "too long", token: base64.RawURLEncoding.EncodeToString(append(append([]byte(nil), raw...), 0))},
		{name: "extra dot", token: valid + "."},
		{name: "tampered id", token: base64.RawURLEncoding.EncodeToString(tamperedID)},
		{name: "tampered mac", token: base64.RawURLEncoding.EncodeToString(tamperedMAC)},
		{name: "different secret", token: otherToken},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if _, err := s.Decode(tc.token); !errors.Is(err, ErrInvalid) {
				t.Fatalf("Decode(%q) error = %v, want ErrInvalid", tc.token, err)
			}
		})
	}
}

func TestDecodeValidatesRequiredPayloadFields(t *testing.T) {
	t.Parallel()
	now := time.UnixMilli(1_800_000_000_000).UTC()
	s := fixedSigner("test-secret", 0, &now)
	tests := []struct {
		name    string
		payload Payload
	}{
		{name: "page zero", payload: Payload{Query: "q", Page: 0, PageSize: 5, CacheKey: "k"}},
		{name: "page negative", payload: Payload{Query: "q", Page: -1, PageSize: 5, CacheKey: "k"}},
		{name: "page size zero", payload: Payload{Query: "q", Page: 1, PageSize: 0, CacheKey: "k"}},
		{name: "empty cache key", payload: Payload{Query: "q", Page: 1, PageSize: 5, CacheKey: ""}},
		{name: "non-positive issued at", payload: Payload{Query: "q", Page: 1, PageSize: 5, CacheKey: "k", IssuedAt: -1}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			token, err := s.Encode(tc.payload)
			if err != nil {
				t.Fatalf("Encode() error = %v", err)
			}
			if _, err := s.Decode(token); !errors.Is(err, ErrInvalid) {
				t.Fatalf("Decode() error = %v, want ErrInvalid", err)
			}
		})
	}
}

func TestDecodeAgeBoundaries(t *testing.T) {
	t.Parallel()
	issued := time.UnixMilli(1_800_000_000_000).UTC()
	current := issued
	s := fixedSigner("test-secret", 0, &current)
	if s.maxAge != 2*time.Minute {
		t.Fatalf("default maxAge = %v, want 2m", s.maxAge)
	}
	token, err := s.Encode(Payload{Query: "q", Page: 1, PageSize: 5, CacheKey: "k"})
	if err != nil {
		t.Fatalf("Encode() error = %v", err)
	}

	accepted := []struct {
		name string
		now  time.Time
	}{
		{name: "at issue time", now: issued},
		{name: "just under max age", now: issued.Add(2*time.Minute - time.Millisecond)},
		{name: "exactly max age", now: issued.Add(2 * time.Minute)},
		{name: "future within 10s", now: issued.Add(-5 * time.Second)},
		{name: "exactly 10s future", now: issued.Add(-10 * time.Second)},
	}
	for _, tc := range accepted {
		t.Run(tc.name, func(t *testing.T) {
			current = tc.now
			got, err := s.Decode(token)
			if err != nil {
				t.Fatalf("Decode() error = %v, want nil", err)
			}
			if got.Query != "q" || got.IssuedAt != issued.UnixMilli() {
				t.Fatalf("Decode() = %+v", got)
			}
		})
	}

	expired := []struct {
		name string
		now  time.Time
	}{
		{name: "one ms past max age", now: issued.Add(2*time.Minute + time.Millisecond)},
		{name: "well past max age", now: issued.Add(time.Hour)},
		{name: "future beyond tolerance", now: issued.Add(-10*time.Second - time.Millisecond)},
	}
	for _, tc := range expired {
		t.Run(tc.name, func(t *testing.T) {
			current = tc.now
			if _, err := s.Decode(token); !errors.Is(err, ErrExpired) {
				t.Fatalf("Decode() error = %v, want ErrExpired", err)
			}
		})
	}
}

func TestSignerMaxAgeDefaultsAndCustom(t *testing.T) {
	t.Parallel()
	for _, maxAge := range []time.Duration{0, -time.Second} {
		if s := NewSigner("secret", maxAge); s.maxAge != 2*time.Minute {
			t.Fatalf("NewSigner(maxAge=%v).maxAge = %v, want 2m", maxAge, s.maxAge)
		}
	}
	issued := time.UnixMilli(1_800_000_000_000).UTC()
	current := issued
	s := fixedSigner("secret", 5*time.Second, &current)
	if s.maxAge != 5*time.Second {
		t.Fatalf("maxAge = %v, want 5s", s.maxAge)
	}
	token, err := s.Encode(Payload{Query: "q", Page: 1, PageSize: 5, CacheKey: "k"})
	if err != nil {
		t.Fatalf("Encode() error = %v", err)
	}
	current = issued.Add(5 * time.Second)
	if _, err := s.Decode(token); err != nil {
		t.Fatalf("Decode(at maxAge) error = %v, want nil", err)
	}
	current = issued.Add(5*time.Second + time.Millisecond)
	if _, err := s.Decode(token); !errors.Is(err, ErrExpired) {
		t.Fatalf("Decode(past maxAge) error = %v, want ErrExpired", err)
	}
}

func TestEmptySecretSignerWorksAndIsUnique(t *testing.T) {
	t.Parallel()
	now := time.UnixMilli(1_800_000_000_000).UTC()
	s1 := fixedSigner("", 0, &now)
	s2 := fixedSigner("", 0, &now)
	if len(s1.secret) != 32 || len(s2.secret) != 32 {
		t.Fatalf("generated secret lengths = %d, %d, want 32 bytes", len(s1.secret), len(s2.secret))
	}
	token, err := s1.Encode(Payload{Query: "q", Page: 1, PageSize: 5, CacheKey: "k"})
	if err != nil {
		t.Fatalf("Encode() error = %v", err)
	}
	if _, err := s1.Decode(token); err != nil {
		t.Fatalf("Decode(same signer) error = %v", err)
	}
	if _, err := s2.Decode(token); !errors.Is(err, ErrInvalid) {
		t.Fatalf("Decode(other random signer) error = %v, want ErrInvalid", err)
	}

	shared1 := fixedSigner("shared", 0, &now)
	shared2 := fixedSigner("shared", 0, &now)
	sharedToken, err := shared1.Encode(Payload{Query: "q", Page: 1, PageSize: 5, CacheKey: "k"})
	if err != nil {
		t.Fatalf("Encode(shared) error = %v", err)
	}
	if _, err := shared2.Decode(sharedToken); err != nil {
		t.Fatalf("Decode(matching secret) error = %v, want nil", err)
	}
}

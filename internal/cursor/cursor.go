// Package cursor encodes and verifies HMAC-signed pagination cursors.
package cursor

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

var (
	// ErrInvalid is returned for malformed, tampered, or mismatched cursors.
	ErrInvalid = errors.New("invalid cursor")
	// ErrExpired is returned when a cursor is older than the signer max age.
	ErrExpired = errors.New("cursor expired")
)

// Payload is the signed cursor content.
type Payload struct {
	Query    string `json:"q"`
	Page     int    `json:"p"`
	PageSize int    `json:"s"`
	CacheKey string `json:"k"`
	IssuedAt int64  `json:"t"` // unix milliseconds
}

// Signer signs and verifies cursors with HMAC-SHA256.
type Signer struct {
	secret []byte
	maxAge time.Duration
	now    func() time.Time
}

// NewSigner builds a signer. An empty secret generates a random 32-byte key,
// making cursors valid for this process lifetime only.
func NewSigner(secret string, maxAge time.Duration) *Signer {
	key := []byte(secret)
	if len(key) == 0 {
		key = make([]byte, 32)
		_, _ = rand.Read(key)
	}
	if maxAge <= 0 {
		maxAge = 2 * time.Minute
	}
	return &Signer{secret: key, maxAge: maxAge, now: time.Now}
}

// Encode signs payload and returns a URL-safe token. A zero IssuedAt is
// stamped with the current time.
func (s *Signer) Encode(payload Payload) (string, error) {
	if payload.IssuedAt == 0 {
		payload.IssuedAt = s.now().UnixMilli()
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	mac := hmac.New(sha256.New, s.secret)
	mac.Write(raw)
	signature := mac.Sum(nil)
	return base64.RawURLEncoding.EncodeToString(raw) + "." + base64.RawURLEncoding.EncodeToString(signature), nil
}

// Decode verifies the signature and age and returns the payload.
func (s *Signer) Decode(token string) (Payload, error) {
	var payload Payload
	body, sigText, ok := strings.Cut(strings.TrimSpace(token), ".")
	if !ok || body == "" || sigText == "" {
		return payload, ErrInvalid
	}
	raw, err := base64.RawURLEncoding.DecodeString(body)
	if err != nil {
		return payload, ErrInvalid
	}
	signature, err := base64.RawURLEncoding.DecodeString(sigText)
	if err != nil {
		return payload, ErrInvalid
	}
	mac := hmac.New(sha256.New, s.secret)
	mac.Write(raw)
	if !hmac.Equal(signature, mac.Sum(nil)) {
		return payload, ErrInvalid
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return payload, ErrInvalid
	}
	if payload.Page < 1 || payload.PageSize < 1 || payload.CacheKey == "" || payload.IssuedAt <= 0 {
		return payload, ErrInvalid
	}
	age := s.now().Sub(time.UnixMilli(payload.IssuedAt))
	if age > s.maxAge || age < -10*time.Second {
		return payload, ErrExpired
	}
	return payload, nil
}

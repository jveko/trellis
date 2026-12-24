// Package cursor encodes and verifies short, process-local pagination cursors.
package cursor

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"strings"
	"sync"
	"time"
)

var (
	// ErrInvalid is returned for malformed, tampered, or mismatched cursors.
	ErrInvalid = errors.New("invalid cursor")
	// ErrExpired is returned when a cursor is older than the signer max age or
	// its process-local cursor state is no longer present.
	ErrExpired = errors.New("cursor expired")
)

const (
	tokenIDBytes  = 16
	tokenMACBytes = 8
	tokenBytes    = tokenIDBytes + tokenMACBytes
	maxEntries    = 4096
)

// Payload is the cursor state referenced by the short opaque cursor token.
type Payload struct {
	Query    string `json:"q"`
	Page     int    `json:"p"`
	PageSize int    `json:"s"`
	CacheKey string `json:"k"`
	IssuedAt int64  `json:"t"` // unix milliseconds
}

// Signer authenticates short opaque cursor tokens with HMAC-SHA256 and keeps
// their payloads in process-local memory. Cursors are 32-character base64url
// tokens: a 16-byte random ID plus an 8-byte truncated HMAC.
type Signer struct {
	secret []byte
	maxAge time.Duration
	now    func() time.Time
}

// NewSigner builds a signer. An empty secret generates a random 32-byte key.
// Cursor payloads live in process-local memory either way, so cursors are
// valid only in the process that issued them.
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

type cursorEntry struct {
	payload Payload
	seq     uint64
}

type cursorRegistry struct {
	mu      sync.Mutex
	seq     uint64
	entries map[[tokenIDBytes]byte]cursorEntry
}

var registry = &cursorRegistry{entries: make(map[[tokenIDBytes]byte]cursorEntry)}

func (r *cursorRegistry) put(id [tokenIDBytes]byte, payload Payload) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.seq++
	if _, exists := r.entries[id]; !exists && len(r.entries) >= maxEntries {
		var evictID [tokenIDBytes]byte
		var evictSeq uint64
		first := true
		for key, entry := range r.entries {
			if first || entry.seq < evictSeq {
				evictID, evictSeq, first = key, entry.seq, false
			}
		}
		if !first {
			delete(r.entries, evictID)
		}
	}
	r.entries[id] = cursorEntry{payload: payload, seq: r.seq}
}

func (r *cursorRegistry) get(id [tokenIDBytes]byte) (Payload, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	entry, ok := r.entries[id]
	if !ok {
		return Payload{}, false
	}
	return entry.payload, true
}

func (r *cursorRegistry) delete(id [tokenIDBytes]byte) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.entries, id)
}

func (s *Signer) tokenMAC(id []byte) []byte {
	mac := hmac.New(sha256.New, s.secret)
	mac.Write([]byte("trellis-cursor-v1\x00"))
	mac.Write(id)
	sum := mac.Sum(nil)
	out := make([]byte, tokenMACBytes)
	copy(out, sum[:tokenMACBytes])
	return out
}

// Encode authenticates a payload and returns a short URL-safe opaque token. A
// zero IssuedAt is stamped with the current time.
func (s *Signer) Encode(payload Payload) (string, error) {
	if payload.IssuedAt == 0 {
		payload.IssuedAt = s.now().UnixMilli()
	}
	var id [tokenIDBytes]byte
	if _, err := rand.Read(id[:]); err != nil {
		return "", err
	}
	registry.put(id, payload)
	var raw [tokenBytes]byte
	copy(raw[:tokenIDBytes], id[:])
	copy(raw[tokenIDBytes:], s.tokenMAC(id[:]))
	return base64.RawURLEncoding.EncodeToString(raw[:]), nil
}

// Decode authenticates a short opaque token, resolves its process-local state,
// and validates the payload and max age.
func (s *Signer) Decode(token string) (Payload, error) {
	var payload Payload
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimSpace(token))
	if err != nil || len(raw) != tokenBytes {
		return payload, ErrInvalid
	}
	var id [tokenIDBytes]byte
	copy(id[:], raw[:tokenIDBytes])
	if !hmac.Equal(raw[tokenIDBytes:], s.tokenMAC(id[:])) {
		return payload, ErrInvalid
	}
	payload, ok := registry.get(id)
	if !ok {
		return Payload{}, ErrExpired
	}
	if payload.Page < 1 || payload.PageSize < 1 || payload.CacheKey == "" || payload.IssuedAt <= 0 {
		registry.delete(id)
		return Payload{}, ErrInvalid
	}
	age := s.now().Sub(time.UnixMilli(payload.IssuedAt))
	if age > s.maxAge || age < -10*time.Second {
		registry.delete(id)
		return Payload{}, ErrExpired
	}
	return payload, nil
}

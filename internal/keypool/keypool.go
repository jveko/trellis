// Package keypool rotates provider API keys and tracks cooldowns and failure
// strikes. A single-key pool behaves like a plain single-key client.
package keypool

import (
	"strings"
	"sync/atomic"
	"time"
)

const (
	maxConsecutiveFailures = 3
	defaultReenableAfter   = 24 * time.Hour
	maxFailureCooldown     = time.Hour
)

// Key is one key with optional restored rotation state.
type Key struct {
	Value         string
	Fails         uint32
	CooldownUntil time.Time
}

// Options configures a Pool. OnChange is invoked with the key value and its
// new failure count/cooldown after state transitions (never under a lock).
type Options struct {
	ReenableAfter time.Duration
	OnChange      func(key string, fails uint32, cooldownUntil time.Time)
}

// Pool is a lock-free round-robin pool of API keys with per-key cooldowns and
// consecutive-failure tracking.
type Pool struct {
	keys          []string
	next          atomic.Uint64
	cooldownUntil []atomic.Int64
	failures      []atomic.Uint32
	now           func() time.Time
	reenableAfter time.Duration
	onChange      func(key string, fails uint32, cooldownUntil time.Time)
}

// New builds a pool with a 24h re-enable window after three strikes.
func New(keys []string) *Pool {
	return NewWithReenable(keys, defaultReenableAfter)
}

// NewWithReenable builds a pool whose keys are disabled for reenableAfter
// after maxConsecutiveFailures failure outcomes.
func NewWithReenable(keys []string, reenableAfter time.Duration) *Pool {
	keyList := make([]Key, 0, len(keys))
	for _, key := range keys {
		keyList = append(keyList, Key{Value: key})
	}
	return NewWithOptions(keyList, Options{ReenableAfter: reenableAfter})
}

// NewWithOptions builds a pool from keys with optional restored state and a
// state-change callback for persistence.
func NewWithOptions(keys []Key, opts Options) *Pool {
	reenableAfter := opts.ReenableAfter
	if reenableAfter <= 0 {
		reenableAfter = defaultReenableAfter
	}
	p := &Pool{
		reenableAfter: reenableAfter,
		onChange:      opts.OnChange,
		now:           time.Now,
	}
	seen := make(map[string]struct{}, len(keys))
	states := make([]Key, 0, len(keys))
	for _, key := range keys {
		value := strings.TrimSpace(key.Value)
		if value == "" {
			continue
		}
		if _, ok := seen[value]; ok {
			continue
		}
		seen[value] = struct{}{}
		key.Value = value
		states = append(states, key)
	}
	p.keys = make([]string, len(states))
	p.cooldownUntil = make([]atomic.Int64, len(states))
	p.failures = make([]atomic.Uint32, len(states))
	for i, key := range states {
		p.keys[i] = key.Value
		if key.Fails > 0 {
			p.failures[i].Store(key.Fails)
		}
		if !key.CooldownUntil.IsZero() {
			p.cooldownUntil[i].Store(key.CooldownUntil.UnixNano())
		}
	}
	return p
}

// Len reports the number of keys in the pool.
func (p *Pool) Len() int { return len(p.keys) }

// Available reports how many keys are currently ready (not cooling down).
func (p *Pool) Available() int {
	now := p.now().UnixNano()
	count := 0
	for i := range p.keys {
		if p.cooldownUntil[i].Load() <= now {
			count++
		}
	}
	return count
}

// Acquire returns the next ready key using round-robin order. ok is false when
// the pool is empty or every key is cooling down.
func (p *Pool) Acquire() (idx int, key string, ok bool) {
	n := len(p.keys)
	if n == 0 {
		return 0, "", false
	}
	start := int((p.next.Add(1) - 1) % uint64(n))
	now := p.now().UnixNano()
	for i := range n {
		idx = (start + i) % n
		if p.cooldownUntil[idx].Load() <= now {
			return idx, p.keys[idx], true
		}
	}
	return 0, "", false
}

func (p *Pool) cool(idx int, d time.Duration) bool {
	if idx < 0 || idx >= len(p.keys) || d <= 0 {
		return false
	}
	until := p.now().Add(d).UnixNano()
	slot := &p.cooldownUntil[idx]
	for {
		cur := slot.Load()
		if cur >= until {
			return false
		}
		if slot.CompareAndSwap(cur, until) {
			return true
		}
	}
}

func (p *Pool) notify(idx int) {
	if p.onChange == nil || idx < 0 || idx >= len(p.keys) {
		return
	}
	var cooldown time.Time
	if until := p.cooldownUntil[idx].Load(); until > 0 {
		cooldown = time.Unix(0, until).UTC()
	}
	p.onChange(p.keys[idx], p.failures[idx].Load(), cooldown)
}

// Cool marks the key at idx unavailable for d without changing its failure
// count. It never shortens an existing cooldown.
func (p *Pool) Cool(idx int, d time.Duration) {
	if p.cool(idx, d) {
		p.notify(idx)
	}
}

// Exhaust marks a key rate-limited or out of credits for d. The failure count
// is left untouched (mirrors mysearch's report('exhausted')).
func (p *Pool) Exhaust(idx int, d time.Duration) {
	if p.cool(idx, d) {
		p.notify(idx)
	}
}

// Fail records one failure outcome for the key at idx. Failures cool the key
// for 2^fails seconds; after three consecutive failures the key is disabled
// for the pool's re-enable window and its strike count resets.
func (p *Pool) Fail(idx int) {
	if idx < 0 || idx >= len(p.keys) {
		return
	}
	fails := p.failures[idx].Add(1)
	if fails >= maxConsecutiveFailures {
		p.failures[idx].Store(0)
		p.cool(idx, p.reenableAfter)
		p.notify(idx)
		return
	}
	cooldown := min(time.Duration(1<<fails)*time.Second, maxFailureCooldown)
	p.cool(idx, cooldown)
	p.notify(idx)
}

// Success clears any cooldown and failure count on the key at idx.
func (p *Pool) Success(idx int) {
	if idx < 0 || idx >= len(p.keys) {
		return
	}
	prevFails := p.failures[idx].Swap(0)
	prevCooldown := p.cooldownUntil[idx].Swap(0)
	if (prevFails != 0 || prevCooldown != 0) && p.onChange != nil {
		p.notify(idx)
	}
}

// Failures reports the current consecutive failure count for the key at idx.
func (p *Pool) Failures(idx int) uint32 {
	if idx < 0 || idx >= len(p.keys) {
		return 0
	}
	return p.failures[idx].Load()
}

// RetryAfter returns the shortest remaining cooldown across all keys, or zero
// when at least one key is ready.
func (p *Pool) RetryAfter() time.Duration {
	now := p.now().UnixNano()
	var minWait int64
	for i := range p.keys {
		until := p.cooldownUntil[i].Load()
		if until <= now {
			return 0
		}
		if wait := until - now; minWait == 0 || wait < minWait {
			minWait = wait
		}
	}
	return time.Duration(minWait)
}

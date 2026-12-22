// Package keypool rotates provider API keys and tracks cooldowns and failure
// strikes. A single-key pool behaves like a plain single-key client.
package keypool

import (
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	maxConsecutiveFailures = 3
	defaultReenableAfter   = 24 * time.Hour
	maxFailureCooldown     = time.Hour
)

// Key is one key with optional restored rotation state. ID is the store
// record ID, or 0 for test/non-DB keys.
type Key struct {
	ID            int64
	Value         string
	Fails         uint32
	CooldownUntil time.Time
}

// Options configures a Pool. OnChange is invoked with the key's stable handle,
// record ID, value and new failure count/cooldown after state transitions
// (never under a lock).
type Options struct {
	ReenableAfter time.Duration
	OnChange      func(handle int, keyID int64, key string, fails uint32, cooldownUntil time.Time)
}

// slot is one stable handle's mutable state. slots is append-only so handles
// are never reused; active, key, and version are guarded by Pool.mu, while
// failures and cooldownUntil are accessed atomically.
type slot struct {
	id            int64
	key           string
	active        bool
	failures      atomic.Uint32
	cooldownUntil atomic.Int64
	version       uint64
}

// Pool is a round-robin pool of API keys with per-key cooldowns and
// consecutive-failure tracking. Membership can be reconciled live with Sync
// while handles remain stable. State transitions are serialized and
// version-gated so late in-flight reports cannot overwrite newer state.
type Pool struct {
	mu            sync.RWMutex
	slots         []*slot // index = stable handle, append-only
	active        []int   // active handles in ascending handle order
	next          atomic.Uint64
	now           func() time.Time
	reenableAfter time.Duration
	onChange      func(handle int, keyID int64, key string, fails uint32, cooldownUntil time.Time)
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
	states := normalizeKeys(keys)
	p.slots = make([]*slot, 0, len(states))
	p.active = make([]int, 0, len(states))
	for i, key := range states {
		s := &slot{id: key.ID, key: key.Value, active: true}
		if key.Fails > 0 {
			s.failures.Store(key.Fails)
		}
		if !key.CooldownUntil.IsZero() {
			s.cooldownUntil.Store(key.CooldownUntil.UnixNano())
		}
		p.slots = append(p.slots, s)
		p.active = append(p.active, i)
	}
	return p
}

// normalizeKeys trims values, skips empty ones and dedupes by value preserving
// the first occurrence.
func normalizeKeys(keys []Key) []Key {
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
	return states
}

// Sync reconciles the active key set with keys. Retained slots keep their
// handle and rotation state; active slots missing from keys are tombstoned;
// new keys are appended with fresh handles. It never invokes OnChange.
func (p *Pool) Sync(keys []Key) {
	states := normalizeKeys(keys)

	p.mu.Lock()
	defer p.mu.Unlock()

	idIndex := make(map[int64]int, len(p.active))
	valueIndex := make(map[string]int, len(p.active))
	for _, handle := range p.active {
		s := p.slots[handle]
		if s.id != 0 {
			idIndex[s.id] = handle
		} else {
			valueIndex[s.key] = handle
		}
	}

	retained := make(map[int]bool, len(states))
	for _, key := range states {
		var handle int
		var found bool
		if key.ID != 0 {
			handle, found = idIndex[key.ID]
		} else {
			handle, found = valueIndex[key.Value]
		}
		if found {
			// Retained slots keep handle and rotation state, but reflect any
			// value update from the store.
			p.slots[handle].key = key.Value
			retained[handle] = true
			continue
		}
		s := &slot{id: key.ID, key: key.Value, active: true}
		if key.Fails > 0 {
			s.failures.Store(key.Fails)
		}
		if !key.CooldownUntil.IsZero() {
			s.cooldownUntil.Store(key.CooldownUntil.UnixNano())
		}
		p.slots = append(p.slots, s)
	}

	for _, handle := range p.active {
		if !retained[handle] {
			p.slots[handle].active = false
		}
	}

	p.active = p.active[:0]
	for handle, s := range p.slots {
		if s.active {
			p.active = append(p.active, handle)
		}
	}
}

// ResetState clears the failure count and cooldown of the active slot whose
// record ID matches id, keeping its handle, membership, and key unchanged. It
// bumps the slot's state version so leases acquired before the reset cannot
// reapply stale state, and it never invokes OnChange. Zero, unknown, and
// removed IDs are no-ops.
func (p *Pool) ResetState(id int64) {
	if id == 0 {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, handle := range p.active {
		s := p.slots[handle]
		if s.id != id {
			continue
		}
		s.failures.Store(0)
		s.cooldownUntil.Store(0)
		s.version++
		return
	}
}

// IsActiveHandle reports whether handle currently refers to an active key.
func (p *Pool) IsActiveHandle(handle int) bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return handle >= 0 && handle < len(p.slots) && p.slots[handle].active
}

// State reports the current record ID, failure count and cooldown of the
// active slot at handle. ok is false for inactive or out-of-range handles. It
// reads the live slot under RLock and never invokes OnChange.
func (p *Pool) State(handle int) (id int64, fails uint32, cooldownUntil time.Time, ok bool) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if handle < 0 || handle >= len(p.slots) || !p.slots[handle].active {
		return 0, 0, time.Time{}, false
	}
	s := p.slots[handle]
	if until := s.cooldownUntil.Load(); until > 0 {
		cooldownUntil = time.Unix(0, until).UTC()
	}
	return s.id, s.failures.Load(), cooldownUntil, true
}

// Len reports the number of active keys in the pool.
func (p *Pool) Len() int {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return len(p.active)
}

// Available reports how many active keys are currently ready (not cooling
// down).
func (p *Pool) Available() int {
	p.mu.RLock()
	defer p.mu.RUnlock()
	now := p.now().UnixNano()
	count := 0
	for _, handle := range p.active {
		if p.slots[handle].cooldownUntil.Load() <= now {
			count++
		}
	}
	return count
}

// Acquire returns the next ready key using round-robin order. The returned
// handle is a stable slot handle. ok is false when the pool has no active keys
// or every active key is cooling down.
func (p *Pool) Acquire() (handle int, key string, ok bool) {
	handle, key, _, ok = p.AcquireLease()
	return handle, key, ok
}

// AcquireLease returns the next ready key plus the key's state version. Pass
// the version to SuccessLease or FailLease so a report that arrives after a
// newer transition (such as a 429 cooldown recorded while the request was in
// flight) is ignored.
func (p *Pool) AcquireLease() (handle int, key string, version uint64, ok bool) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	n := len(p.active)
	if n == 0 {
		return 0, "", 0, false
	}
	start := int((p.next.Add(1) - 1) % uint64(n))
	now := p.now().UnixNano()
	for i := range n {
		h := p.active[(start+i)%n]
		s := p.slots[h]
		if s.cooldownUntil.Load() <= now {
			return h, s.key, s.version, true
		}
	}
	return 0, "", 0, false
}

func (p *Pool) coolSlot(s *slot, d time.Duration) bool {
	if d <= 0 {
		return false
	}
	until := p.now().Add(d).UnixNano()
	for {
		cur := s.cooldownUntil.Load()
		if cur >= until {
			return false
		}
		if s.cooldownUntil.CompareAndSwap(cur, until) {
			return true
		}
	}
}

func (p *Pool) coolState(handle int, d time.Duration) bool {
	if d <= 0 {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if handle < 0 || handle >= len(p.slots) || !p.slots[handle].active {
		return false
	}
	s := p.slots[handle]
	if !p.coolSlot(s, d) {
		return false
	}
	s.version++
	return true
}

func (p *Pool) notify(handle int) {
	if p.onChange == nil {
		return
	}
	p.mu.RLock()
	if handle < 0 || handle >= len(p.slots) || !p.slots[handle].active {
		p.mu.RUnlock()
		return
	}
	s := p.slots[handle]
	keyID, key, fails := s.id, s.key, s.failures.Load()
	var cooldown time.Time
	if until := s.cooldownUntil.Load(); until > 0 {
		cooldown = time.Unix(0, until).UTC()
	}
	p.mu.RUnlock()
	p.onChange(handle, keyID, key, fails, cooldown)
}

// Cool marks the key at handle unavailable for d without changing its failure
// count. It never shortens an existing cooldown. Inactive handles are ignored.
func (p *Pool) Cool(handle int, d time.Duration) {
	if p.coolState(handle, d) {
		p.notify(handle)
	}
}

// Exhaust marks a key rate-limited or out of credits for d. The failure count
// is left untouched (mirrors mysearch's report('exhausted')). Inactive handles
// are ignored.
func (p *Pool) Exhaust(handle int, d time.Duration) {
	if p.coolState(handle, d) {
		p.notify(handle)
	}
}

// Fail records one failure outcome for the key at handle. Failures cool the
// key for 2^fails seconds; after three consecutive failures the key is disabled
// for the pool's re-enable window and its strike count resets. Inactive handles
// are ignored.
func (p *Pool) Fail(handle int) {
	if p.fail(handle, nil) {
		p.notify(handle)
	}
}

// FailLease records a failure only when the key's state version still matches
// the version returned by AcquireLease. A newer transition wins over a stale
// in-flight report.
func (p *Pool) FailLease(handle int, version uint64) {
	if p.fail(handle, &version) {
		p.notify(handle)
	}
}

func (p *Pool) fail(handle int, version *uint64) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if handle < 0 || handle >= len(p.slots) || !p.slots[handle].active {
		return false
	}
	s := p.slots[handle]
	if version != nil && s.version != *version {
		return false
	}
	fails := s.failures.Load() + 1
	if fails >= maxConsecutiveFailures {
		s.failures.Store(0)
		p.coolSlot(s, p.reenableAfter)
	} else {
		s.failures.Store(fails)
		cooldown := min(time.Duration(1<<fails)*time.Second, maxFailureCooldown)
		p.coolSlot(s, cooldown)
	}
	s.version++
	return true
}

// Success clears any cooldown and failure count on the key at handle. Inactive
// handles are ignored.
func (p *Pool) Success(handle int) {
	if p.success(handle, nil) {
		p.notify(handle)
	}
}

// SuccessLease clears failure and cooldown state only when the key's state
// version still matches the version returned by AcquireLease. A late success
// therefore cannot erase a cooldown or strikes recorded while the request was
// in flight.
func (p *Pool) SuccessLease(handle int, version uint64) {
	if p.success(handle, &version) {
		p.notify(handle)
	}
}

func (p *Pool) success(handle int, version *uint64) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if handle < 0 || handle >= len(p.slots) || !p.slots[handle].active {
		return false
	}
	s := p.slots[handle]
	if version != nil && s.version != *version {
		return false
	}
	prevFails := s.failures.Load()
	prevCooldown := s.cooldownUntil.Load()
	if prevFails == 0 && prevCooldown == 0 {
		return false
	}
	s.failures.Store(0)
	s.cooldownUntil.Store(0)
	s.version++
	return true
}

// Failures reports the current consecutive failure count for the key at
// handle, or 0 for inactive or out-of-range handles.
func (p *Pool) Failures(handle int) uint32 {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if handle < 0 || handle >= len(p.slots) || !p.slots[handle].active {
		return 0
	}
	return p.slots[handle].failures.Load()
}

// RetryAfter returns the shortest remaining cooldown across all active keys,
// or zero when at least one key is ready or the pool has no active keys.
func (p *Pool) RetryAfter() time.Duration {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if len(p.active) == 0 {
		return 0
	}
	now := p.now().UnixNano()
	var minWait int64
	for _, handle := range p.active {
		until := p.slots[handle].cooldownUntil.Load()
		if until <= now {
			return 0
		}
		if wait := until - now; minWait == 0 || wait < minWait {
			minWait = wait
		}
	}
	return time.Duration(minWait)
}

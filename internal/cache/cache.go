// Package cache provides a sharded, TTL-bounded in-memory cache for immutable
// values. Sharding keeps lock contention low under concurrent agent traffic.
package cache

import (
	"sync"
	"time"
)

const (
	shardCount = 64
	shardMask  = shardCount - 1
)

type entry[V any] struct {
	value   V
	expires int64
}

type shard[V any] struct {
	mu    sync.RWMutex
	items map[string]entry[V]
}

// Cache is a fixed-capacity sharded cache. Callers must not mutate cached
// values after storing them.
type Cache[V any] struct {
	shards   [shardCount]shard[V]
	perShard int
	now      func() time.Time
}

// New returns a cache holding roughly capacity entries.
func New[V any](capacity int) *Cache[V] {
	if capacity <= 0 {
		capacity = 4096
	}
	perShard := capacity / shardCount
	if perShard < 1 {
		perShard = 1
	}
	c := &Cache[V]{perShard: perShard, now: time.Now}
	for i := range c.shards {
		c.shards[i].items = make(map[string]entry[V])
	}
	return c
}

func hashKey(key string) uint64 {
	const (
		offset64 = 14695981039346656037
		prime64  = 1099511628211
	)
	h := uint64(offset64)
	for i := 0; i < len(key); i++ {
		h ^= uint64(key[i])
		h *= prime64
	}
	return h
}

// Get returns the cached value when present and unexpired.
func (c *Cache[V]) Get(key string) (V, bool) {
	s := &c.shards[hashKey(key)&shardMask]
	now := c.now().UnixNano()
	s.mu.RLock()
	e, ok := s.items[key]
	s.mu.RUnlock()
	if !ok || e.expires <= now {
		var zero V
		return zero, false
	}
	return e.value, true
}

// Set stores value under key for ttl. Non-positive ttl disables caching.
func (c *Cache[V]) Set(key string, value V, ttl time.Duration) {
	if ttl <= 0 {
		return
	}
	s := &c.shards[hashKey(key)&shardMask]
	now := c.now()
	expires := now.Add(ttl).UnixNano()
	s.mu.Lock()
	if _, exists := s.items[key]; !exists && len(s.items) >= c.perShard {
		var evict string
		for k, e := range s.items {
			if e.expires <= now.UnixNano() {
				evict = k
				break
			}
			if evict == "" {
				evict = k
			}
		}
		if evict != "" {
			delete(s.items, evict)
		}
	}
	s.items[key] = entry[V]{value: value, expires: expires}
	s.mu.Unlock()
}

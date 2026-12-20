package cache

import (
	"fmt"
	"strconv"
	"sync"
	"testing"
	"time"
)

func TestGetSetTTLWithFakeClock(t *testing.T) {
	t.Parallel()
	now := time.Unix(1_000, 0)
	c := New[string](128)
	c.now = func() time.Time { return now }

	c.Set("k", "v", time.Minute)
	if got, ok := c.Get("k"); !ok || got != "v" {
		t.Fatalf("Get() = (%q, %v), want (v, true)", got, ok)
	}

	now = now.Add(time.Minute - time.Nanosecond)
	if got, ok := c.Get("k"); !ok || got != "v" {
		t.Fatalf("Get() 1ns before expiry = (%q, %v), want (v, true)", got, ok)
	}

	now = now.Add(time.Nanosecond)
	if got, ok := c.Get("k"); ok || got != "" {
		t.Fatalf("Get() at expiry = (%q, %v), want (\"\", false)", got, ok)
	}
}

func TestNonPositiveTTLNotCached(t *testing.T) {
	t.Parallel()
	now := time.Unix(2_000, 0)
	c := New[int](64)
	c.now = func() time.Time { return now }

	for _, ttl := range []time.Duration{0, -time.Nanosecond, -time.Minute} {
		key := "ttl-" + ttl.String()
		c.Set(key, 42, ttl)
		if got, ok := c.Get(key); ok {
			t.Fatalf("Get(%q) = %d, true after Set with ttl %v; want miss", key, got, ttl)
		}
	}
}

func keysInShard(shard uint64, n int) []string {
	keys := make([]string, 0, n)
	for i := 0; len(keys) < n; i++ {
		key := "key-" + strconv.Itoa(i)
		if hashKey(key)&shardMask == shard {
			keys = append(keys, key)
		}
	}
	return keys
}

func TestCapacityEvictionPerShard(t *testing.T) {
	t.Parallel()

	t.Run("shard capacity one evicts previous entry", func(t *testing.T) {
		t.Parallel()
		now := time.Unix(3_000, 0)
		c := New[int](64) // exactly one entry per shard
		c.now = func() time.Time { return now }
		keys := keysInShard(0, 2)

		c.Set(keys[0], 1, time.Minute)
		if got, ok := c.Get(keys[0]); !ok || got != 1 {
			t.Fatalf("Get(%q) = (%d, %v), want (1, true)", keys[0], got, ok)
		}
		c.Set(keys[1], 2, time.Minute)
		if _, ok := c.Get(keys[0]); ok {
			t.Fatalf("Get(%q) still hit after shard capacity eviction", keys[0])
		}
		if got, ok := c.Get(keys[1]); !ok || got != 2 {
			t.Fatalf("Get(%q) = (%d, %v), want (2, true)", keys[1], got, ok)
		}
	})

	t.Run("full shard evicts expired entry first", func(t *testing.T) {
		t.Parallel()
		now := time.Unix(4_000, 0)
		c := New[int](128) // two entries per shard
		c.now = func() time.Time { return now }
		keys := keysInShard(0, 3)

		c.Set(keys[0], 1, time.Second)
		c.Set(keys[1], 2, time.Hour)
		now = now.Add(2 * time.Second)
		c.Set(keys[2], 3, time.Hour)

		if _, ok := c.Get(keys[0]); ok {
			t.Fatalf("expired key %q was not evicted", keys[0])
		}
		if got, ok := c.Get(keys[1]); !ok || got != 2 {
			t.Fatalf("live key %q = (%d, %v), want (2, true)", keys[1], got, ok)
		}
		if got, ok := c.Get(keys[2]); !ok || got != 3 {
			t.Fatalf("new key %q = (%d, %v), want (3, true)", keys[2], got, ok)
		}
	})

	t.Run("full shard without expired entries keeps size bounded", func(t *testing.T) {
		t.Parallel()
		now := time.Unix(5_000, 0)
		c := New[int](128) // two entries per shard
		c.now = func() time.Time { return now }
		keys := keysInShard(0, 3)

		c.Set(keys[0], 1, time.Hour)
		c.Set(keys[1], 2, time.Hour)
		c.Set(keys[2], 3, time.Hour)

		live := 0
		for i, key := range keys {
			if got, ok := c.Get(key); ok {
				if got != i+1 {
					t.Fatalf("Get(%q) = %d, want %d", key, got, i+1)
				}
				live++
			}
		}
		if live != 2 {
			t.Fatalf("%d live entries in shard, want 2", live)
		}
		if _, ok := c.Get(keys[2]); !ok {
			t.Fatalf("newest key %q was evicted instead of an older entry", keys[2])
		}
	})

	t.Run("updating existing key does not evict", func(t *testing.T) {
		t.Parallel()
		now := time.Unix(6_000, 0)
		c := New[int](64) // one entry per shard
		c.now = func() time.Time { return now }
		key := keysInShard(0, 1)[0]

		c.Set(key, 1, time.Hour)
		c.Set(key, 2, time.Hour)
		if got, ok := c.Get(key); !ok || got != 2 {
			t.Fatalf("Get(%q) = (%d, %v), want (2, true)", key, got, ok)
		}
	})
}

func TestConcurrentGetSet(t *testing.T) {
	t.Parallel()
	c := New[string](4096)
	c.now = func() time.Time { return time.Unix(7_000, 0) }

	const (
		workers = 8
		iters   = 200
	)
	var wg sync.WaitGroup
	errCh := make(chan string, workers)
	for w := range workers {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := range iters {
				key := fmt.Sprintf("w%d-k%d", w, i%16)
				want := fmt.Sprintf("v%d-%d", w, i%16)
				c.Set(key, want, time.Minute)
				if got, ok := c.Get(key); ok && got != want {
					select {
					case errCh <- fmt.Sprintf("Get(%q) = %q, want %q", key, got, want):
					default:
					}
					return
				}
				// Each worker may read keys written by others; any hit must
				// return the intact value written for that key.
				otherW := (w + 1) % workers
				other := fmt.Sprintf("w%d-k%d", otherW, i%16)
				wantOther := fmt.Sprintf("v%d-%d", otherW, i%16)
				if got, ok := c.Get(other); ok && got != wantOther {
					select {
					case errCh <- fmt.Sprintf("Get(%q) = %q, want %q", other, got, wantOther):
					default:
					}
					return
				}
			}
		}(w)
	}
	wg.Wait()
	close(errCh)
	for msg := range errCh {
		t.Fatal(msg)
	}
}

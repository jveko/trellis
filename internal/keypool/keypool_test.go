package keypool

import (
	"sync"
	"testing"
	"time"
)

func TestNewTrimsDedupesPreservingOrder(t *testing.T) {
	t.Parallel()
	p := New([]string{"  first ", "", "second", "first", "\tsecond\n", "  ", "third"})
	if p.Len() != 3 {
		t.Fatalf("Len() = %d, want 3", p.Len())
	}
	want := []string{"first", "second", "third"}
	for i, w := range want {
		idx, key, ok := p.Acquire()
		if !ok {
			t.Fatalf("Acquire #%d failed", i)
		}
		if idx != i || key != w {
			t.Fatalf("Acquire #%d = (%d, %q), want (%d, %q)", i, idx, key, i, w)
		}
	}
}

func TestAcquireRoundRobin(t *testing.T) {
	t.Parallel()

	t.Run("single key", func(t *testing.T) {
		t.Parallel()
		p := New([]string{"only"})
		for i := range 4 {
			idx, key, ok := p.Acquire()
			if !ok || idx != 0 || key != "only" {
				t.Fatalf("Acquire #%d = (%d, %q, %v), want (0, \"only\", true)", i, idx, key, ok)
			}
		}
	})

	t.Run("three keys", func(t *testing.T) {
		t.Parallel()
		p := New([]string{"a", "b", "c"})
		want := []struct {
			idx int
			key string
		}{{0, "a"}, {1, "b"}, {2, "c"}, {0, "a"}, {1, "b"}}
		for i, w := range want {
			idx, key, ok := p.Acquire()
			if !ok || idx != w.idx || key != w.key {
				t.Fatalf("Acquire #%d = (%d, %q, %v), want (%d, %q, true)", i, idx, key, ok, w.idx, w.key)
			}
		}
	})
}

func TestAcquireEmptyPool(t *testing.T) {
	t.Parallel()
	for _, keys := range [][]string{nil, {}, {"", "   ", "\t"}} {
		p := New(keys)
		if p.Len() != 0 {
			t.Fatalf("Len() = %d for %v, want 0", p.Len(), keys)
		}
		idx, key, ok := p.Acquire()
		if ok || idx != 0 || key != "" {
			t.Fatalf("Acquire() = (%d, %q, %v), want (0, \"\", false)", idx, key, ok)
		}
		if got := p.RetryAfter(); got != 0 {
			t.Fatalf("RetryAfter() = %v on empty pool, want 0", got)
		}
	}
}

func TestCooldownSkipsRetryAfterExpiryAndSuccess(t *testing.T) {
	t.Parallel()

	t.Run("cool skips key during round robin and expiry restores", func(t *testing.T) {
		t.Parallel()
		now := time.Unix(2_000, 0)
		newPool := func(keys []string) *Pool {
			p := New(keys)
			p.now = func() time.Time { return now }
			return p
		}
		p := newPool([]string{"a", "b", "c"})
		if idx, key, ok := p.Acquire(); !ok || idx != 0 || key != "a" {
			t.Fatalf("initial Acquire = (%d, %q, %v)", idx, key, ok)
		}
		p.Cool(0, 10*time.Second)
		if got := p.RetryAfter(); got != 0 {
			t.Fatalf("RetryAfter() = %v while other keys ready, want 0", got)
		}
		if idx, key, ok := p.Acquire(); !ok || idx != 1 || key != "b" {
			t.Fatalf("Acquire after cooling a = (%d, %q, %v), want (1, b, true)", idx, key, ok)
		}
		if idx, key, ok := p.Acquire(); !ok || idx != 2 || key != "c" {
			t.Fatalf("Acquire = (%d, %q, %v), want (2, c, true)", idx, key, ok)
		}
		if idx, key, ok := p.Acquire(); !ok || idx != 1 || key != "b" {
			t.Fatalf("Acquire should skip cooled a = (%d, %q, %v), want (1, b, true)", idx, key, ok)
		}

		p1 := newPool([]string{"a"})
		p1.Cool(0, 10*time.Second)
		if _, _, ok := p1.Acquire(); ok {
			t.Fatal("single key should be unavailable during cooldown")
		}
		now = now.Add(10*time.Second - time.Nanosecond)
		if _, _, ok := p1.Acquire(); ok {
			t.Fatal("key should still be cooling 1ns before expiry")
		}
		if got := p1.RetryAfter(); got != time.Nanosecond {
			t.Fatalf("RetryAfter() = %v, want 1ns", got)
		}
		now = now.Add(time.Nanosecond)
		if idx, key, ok := p1.Acquire(); !ok || idx != 0 || key != "a" {
			t.Fatalf("Acquire at exact expiry = (%d, %q, %v), want (0, a, true)", idx, key, ok)
		}
	})

	t.Run("retry after returns shortest remaining across all keys", func(t *testing.T) {
		t.Parallel()
		now := time.Unix(3_000, 0)
		p := New([]string{"a", "b", "c"})
		p.now = func() time.Time { return now }
		p.Cool(0, 10*time.Second)
		p.Cool(1, 5*time.Second)
		p.Cool(2, 20*time.Second)
		if got := p.RetryAfter(); got != 5*time.Second {
			t.Fatalf("RetryAfter() = %v, want 5s", got)
		}
		now = now.Add(4 * time.Second)
		if got := p.RetryAfter(); got != time.Second {
			t.Fatalf("RetryAfter() = %v after 4s, want 1s", got)
		}
		now = now.Add(time.Second)
		if got := p.RetryAfter(); got != 0 {
			t.Fatalf("RetryAfter() = %v once b expired, want 0", got)
		}
		if _, key, ok := p.Acquire(); !ok || key != "b" {
			t.Fatalf("Acquire after b expiry = key %q ok=%v, want b", key, ok)
		}
	})

	t.Run("success clears cooldown", func(t *testing.T) {
		t.Parallel()
		now := time.Unix(4_000, 0)
		p := New([]string{"a"})
		p.now = func() time.Time { return now }
		p.Cool(0, 30*time.Second)
		if got := p.RetryAfter(); got != 30*time.Second {
			t.Fatalf("RetryAfter() = %v, want 30s", got)
		}
		if _, _, ok := p.Acquire(); ok {
			t.Fatal("key should be cooling")
		}
		p.Success(0)
		if got := p.RetryAfter(); got != 0 {
			t.Fatalf("RetryAfter() after Success = %v, want 0", got)
		}
		if idx, key, ok := p.Acquire(); !ok || idx != 0 || key != "a" {
			t.Fatalf("Acquire after Success = (%d, %q, %v), want (0, a, true)", idx, key, ok)
		}
	})

	t.Run("cool never shortens cooldown", func(t *testing.T) {
		t.Parallel()
		now := time.Unix(5_000, 0)
		p := New([]string{"a"})
		p.now = func() time.Time { return now }
		p.Cool(0, 30*time.Second)
		p.Cool(0, 5*time.Second)
		if got := p.RetryAfter(); got != 30*time.Second {
			t.Fatalf("RetryAfter() = %v after shorter Cool, want 30s", got)
		}
		now = now.Add(10 * time.Second)
		if got := p.RetryAfter(); got != 20*time.Second {
			t.Fatalf("RetryAfter() = %v after 10s, want 20s", got)
		}
	})

	t.Run("invalid cool and success are ignored", func(t *testing.T) {
		t.Parallel()
		p := New([]string{"a"})
		p.now = func() time.Time { return time.Unix(6_000, 0) }
		p.Cool(-1, time.Minute)
		p.Cool(1, time.Minute)
		p.Cool(0, 0)
		p.Cool(0, -time.Second)
		p.Success(-1)
		p.Success(1)
		if got := p.RetryAfter(); got != 0 {
			t.Fatalf("RetryAfter() = %v, want 0", got)
		}
		if _, key, ok := p.Acquire(); !ok || key != "a" {
			t.Fatalf("Acquire = (%q, %v), want (a, true)", key, ok)
		}
	})
}

func TestAcquireConcurrentRoundRobinIsExact(t *testing.T) {
	t.Parallel()
	const (
		keyCount = 3
		workers  = 9
		perCall  = 100
	)
	p := New([]string{"a", "b", "c"})
	var counts [keyCount]int
	var mu sync.Mutex
	var wg sync.WaitGroup
	errCh := make(chan string, workers)
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			local := make([]int, 0, perCall)
			for range perCall {
				idx, key, ok := p.Acquire()
				if !ok {
					errCh <- "Acquire returned ok=false on uncooled pool"
					return
				}
				if idx < 0 || idx >= keyCount {
					errCh <- "Acquire returned out-of-range index"
					return
				}
				wantKey := []string{"a", "b", "c"}[idx]
				if key != wantKey {
					errCh <- "Acquire key/index mismatch"
					return
				}
				local = append(local, idx)
			}
			mu.Lock()
			for _, idx := range local {
				counts[idx]++
			}
			mu.Unlock()
		}()
	}
	wg.Wait()
	close(errCh)
	for msg := range errCh {
		t.Fatal(msg)
	}
	want := workers * perCall / keyCount
	for idx, got := range counts {
		if got != want {
			t.Fatalf("key %d acquired %d times, want %d", idx, got, want)
		}
	}
}

func TestConcurrentAcquireCoolSuccessRetryAfter(t *testing.T) {
	t.Parallel()
	p := New([]string{"a", "b", "c"})
	now := time.Unix(5_000, 0)
	p.now = func() time.Time { return now }

	var wg sync.WaitGroup
	errCh := make(chan string, 12)
	for worker := range 6 {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := range 300 {
				switch (worker + i) % 4 {
				case 0:
					idx, key, ok := p.Acquire()
					if ok {
						if idx < 0 || idx >= p.Len() {
							errCh <- "out of range index"
							return
						}
						if key == "" {
							errCh <- "empty key"
							return
						}
					}
				case 1:
					p.Cool((worker+i)%p.Len(), time.Duration(i%5+1)*time.Millisecond)
				case 2:
					p.Success((worker + i) % p.Len())
				case 3:
					if d := p.RetryAfter(); d < 0 || d > time.Hour {
						errCh <- "implausible RetryAfter"
						return
					}
				}
			}
		}(worker)
	}
	wg.Wait()
	close(errCh)
	for msg := range errCh {
		t.Fatal(msg)
	}
}

func TestAvailableCountsOnlyReadyKeys(t *testing.T) {
	t.Parallel()
	now := time.Unix(10_000, 0)
	p := New([]string{"a", "b", "c"})
	p.now = func() time.Time { return now }
	if got := p.Available(); got != 3 {
		t.Fatalf("Available() = %d, want 3", got)
	}
	p.Cool(0, 10*time.Second)
	p.Cool(2, 5*time.Second)
	if got := p.Available(); got != 1 {
		t.Fatalf("Available() with two keys cooling = %d, want 1", got)
	}
	now = now.Add(5 * time.Second)
	if got := p.Available(); got != 2 {
		t.Fatalf("Available() after shorter cooldown = %d, want 2", got)
	}
	now = now.Add(5 * time.Second)
	if got := p.Available(); got != 3 {
		t.Fatalf("Available() after all cooldowns expired = %d, want 3", got)
	}
	if got := New(nil).Available(); got != 0 {
		t.Fatalf("Available() on empty pool = %d, want 0", got)
	}
}

func TestExhaustCoolsWithoutChangingFailures(t *testing.T) {
	t.Parallel()
	now := time.Unix(11_000, 0)
	p := New([]string{"a"})
	p.now = func() time.Time { return now }
	p.Fail(0)
	if got := p.Failures(0); got != 1 {
		t.Fatalf("Failures() after Fail = %d, want 1", got)
	}
	now = now.Add(time.Second)
	p.Exhaust(0, 10*time.Second)
	if got := p.Failures(0); got != 1 {
		t.Fatalf("Failures() after Exhaust = %d, want 1", got)
	}
	if got := p.Available(); got != 0 {
		t.Fatalf("Available() = %d, want 0", got)
	}
	if got := p.RetryAfter(); got != 10*time.Second {
		t.Fatalf("RetryAfter() = %v, want 10s", got)
	}
	now = now.Add(10 * time.Second)
	if got := p.Available(); got != 1 {
		t.Fatalf("Available() after exhaust expiry = %d, want 1", got)
	}
}

func TestFailIncrementsAndCoolsExponentially(t *testing.T) {
	t.Parallel()
	now := time.Unix(12_000, 0)
	p := New([]string{"a"})
	p.now = func() time.Time { return now }

	p.Fail(0)
	if got := p.Failures(0); got != 1 {
		t.Fatalf("Failures() after first Fail = %d, want 1", got)
	}
	if got := p.RetryAfter(); got != 2*time.Second {
		t.Fatalf("RetryAfter() after first Fail = %v, want 2s", got)
	}
	p.Fail(0)
	if got := p.Failures(0); got != 2 {
		t.Fatalf("Failures() after second Fail = %d, want 2", got)
	}
	if got := p.RetryAfter(); got != 4*time.Second {
		t.Fatalf("RetryAfter() after second Fail = %v, want 4s", got)
	}
	now = now.Add(4 * time.Second)
	if got := p.Available(); got != 1 {
		t.Fatalf("Available() after cooldown expiry = %d, want 1", got)
	}
}

func TestThreeFailuresDisableForReenableWindow(t *testing.T) {
	t.Parallel()
	const reenable = 24 * time.Hour
	now := time.Unix(13_000, 0)
	p := NewWithReenable([]string{"a"}, reenable)
	p.now = func() time.Time { return now }

	p.Fail(0)
	p.Fail(0)
	p.Fail(0)
	if got := p.Failures(0); got != 0 {
		t.Fatalf("Failures() after three strikes = %d, want 0", got)
	}
	if got := p.Available(); got != 0 {
		t.Fatalf("Available() while disabled = %d, want 0", got)
	}
	if got := p.RetryAfter(); got != reenable {
		t.Fatalf("RetryAfter() while disabled = %v, want %v", got, reenable)
	}
	if _, _, ok := p.Acquire(); ok {
		t.Fatal("Acquire() succeeded while key disabled")
	}

	now = now.Add(reenable - time.Nanosecond)
	if got := p.Available(); got != 0 {
		t.Fatalf("Available() 1ns before re-enable = %d, want 0", got)
	}
	if got := p.RetryAfter(); got != time.Nanosecond {
		t.Fatalf("RetryAfter() 1ns before re-enable = %v, want 1ns", got)
	}
	now = now.Add(time.Nanosecond)
	if got := p.Available(); got != 1 {
		t.Fatalf("Available() at re-enable = %d, want 1", got)
	}
	if got := p.Failures(0); got != 0 {
		t.Fatalf("Failures() at re-enable = %d, want 0", got)
	}
	if idx, key, ok := p.Acquire(); !ok || idx != 0 || key != "a" {
		t.Fatalf("Acquire() after re-enable = (%d, %q, %v), want (0, a, true)", idx, key, ok)
	}
}

func TestSuccessClearsFailuresAndCooldown(t *testing.T) {
	t.Parallel()
	now := time.Unix(14_000, 0)
	p := New([]string{"a"})
	p.now = func() time.Time { return now }

	p.Fail(0)
	p.Fail(0)
	if got := p.Failures(0); got != 2 {
		t.Fatalf("Failures() = %d, want 2", got)
	}
	if got := p.RetryAfter(); got != 4*time.Second {
		t.Fatalf("RetryAfter() = %v, want 4s", got)
	}
	p.Success(0)
	if got := p.Failures(0); got != 0 {
		t.Fatalf("Failures() after Success = %d, want 0", got)
	}
	if got := p.RetryAfter(); got != 0 {
		t.Fatalf("RetryAfter() after Success = %v, want 0", got)
	}
	if got := p.Available(); got != 1 {
		t.Fatalf("Available() after Success = %d, want 1", got)
	}
	p.Fail(0)
	if got := p.Failures(0); got != 1 {
		t.Fatalf("Failures() after Success then Fail = %d, want 1", got)
	}
	if got := p.RetryAfter(); got != 2*time.Second {
		t.Fatalf("RetryAfter() after Success then Fail = %v, want 2s", got)
	}
}

func TestNewWithOptionsRestoresState(t *testing.T) {
	t.Parallel()
	now := time.Unix(20_000, 0).UTC()
	until := now.Add(5 * time.Second)
	callbackCalls := 0
	p := NewWithOptions([]Key{
		{Value: "  a  "},
		{Value: "b", Fails: 2, CooldownUntil: until},
		{Value: "c", Fails: 1, CooldownUntil: now.Add(-time.Hour)},
		{Value: "a", Fails: 9, CooldownUntil: now.Add(time.Hour)},
		{Value: "   "},
	}, Options{
		ReenableAfter: 12 * time.Hour,
		OnChange: func(int, int64, string, uint32, time.Time) {
			callbackCalls++
		},
	})
	p.now = func() time.Time { return now }

	if callbackCalls != 0 {
		t.Fatalf("OnChange called %d times during construction, want 0", callbackCalls)
	}
	if got := p.Len(); got != 3 {
		t.Fatalf("Len() = %d, want 3", got)
	}
	if got := p.Failures(0); got != 0 {
		t.Fatalf("Failures(0) = %d, want 0 (duplicate later state ignored)", got)
	}
	if got := p.Failures(1); got != 2 {
		t.Fatalf("Failures(1) = %d, want restored 2", got)
	}
	if got := p.Failures(2); got != 1 {
		t.Fatalf("Failures(2) = %d, want restored 1", got)
	}
	if got := p.Available(); got != 2 {
		t.Fatalf("Available() = %d, want 2 (a and expired-cooldown c ready)", got)
	}
	if idx, key, ok := p.Acquire(); !ok || idx != 0 || key != "a" {
		t.Fatalf("Acquire #1 = (%d, %q, %v), want (0, a, true)", idx, key, ok)
	}
	if idx, key, ok := p.Acquire(); !ok || idx != 2 || key != "c" {
		t.Fatalf("Acquire #2 = (%d, %q, %v), want (2, c, true)", idx, key, ok)
	}
	if idx, key, ok := p.Acquire(); !ok || idx != 2 || key != "c" {
		t.Fatalf("Acquire #3 = (%d, %q, %v), want (2, c, true)", idx, key, ok)
	}
	if idx, key, ok := p.Acquire(); !ok || idx != 0 || key != "a" {
		t.Fatalf("Acquire #4 = (%d, %q, %v), want (0, a, true)", idx, key, ok)
	}

	now = now.Add(5 * time.Second)
	if got := p.Available(); got != 3 {
		t.Fatalf("Available() after restored cooldown expiry = %d, want 3", got)
	}
	// Restored Fails=2 means the next failure is the third strike.
	p.Fail(1)
	if got := p.Failures(1); got != 0 {
		t.Fatalf("Failures(1) after third strike = %d, want 0", got)
	}
	p.Cool(0, 24*time.Hour)
	p.Cool(2, 24*time.Hour)
	if got := p.RetryAfter(); got != 12*time.Hour {
		t.Fatalf("RetryAfter() after disabled key = %v, want 12h", got)
	}
	now = now.Add(12 * time.Hour)
	if got := p.Available(); got != 1 {
		t.Fatalf("Available() after re-enable window = %d, want 1", got)
	}
	if got := p.Failures(1); got != 0 {
		t.Fatalf("Failures(1) at re-enable = %d, want 0", got)
	}
}

type keyChange struct {
	handle   int
	keyID    int64
	key      string
	fails    uint32
	cooldown time.Time
}

func changeEqual(got, want keyChange) bool {
	if got.handle != want.handle || got.keyID != want.keyID ||
		got.key != want.key || got.fails != want.fails {
		return false
	}
	if want.cooldown.IsZero() {
		return got.cooldown.IsZero()
	}
	return got.cooldown.Equal(want.cooldown) && got.cooldown.Location() == time.UTC
}

func TestNewWithOptionsOnChange(t *testing.T) {
	t.Parallel()
	base := time.Date(2026, 1, 2, 3, 4, 5, 0, time.FixedZone("TST", 3600))
	now := base
	var (
		changes []keyChange
		p       *Pool
	)
	p = NewWithOptions([]Key{{Value: "a"}}, Options{
		ReenableAfter: 12 * time.Hour,
		OnChange: func(handle int, keyID int64, key string, fails uint32, cooldown time.Time) {
			// Reentrant read proves the callback is not invoked under a lock.
			_ = p.Available()
			changes = append(changes, keyChange{handle: handle, keyID: keyID, key: key, fails: fails, cooldown: cooldown})
		},
	})
	p.now = func() time.Time { return now }

	expectedCount := 0
	expectChange := func(step string, want keyChange) {
		t.Helper()
		expectedCount++
		if len(changes) != expectedCount {
			t.Fatalf("%s: changes = %+v, want %d callbacks", step, changes, expectedCount)
		}
		if got := changes[len(changes)-1]; !changeEqual(got, want) {
			t.Fatalf("%s: change = %+v, want %+v", step, got, want)
		}
	}
	expectNoNew := func(step string) {
		t.Helper()
		if len(changes) != expectedCount {
			t.Fatalf("%s: changes = %+v, want no new callback (count %d)", step, changes, expectedCount)
		}
	}

	p.Cool(0, 10*time.Second)
	expectChange("Cool", keyChange{key: "a", fails: 0, cooldown: base.Add(10 * time.Second).UTC()})
	p.Cool(0, 5*time.Second)
	expectNoNew("Cool shorter does not shorten")
	p.Cool(0, 30*time.Second)
	expectChange("Cool extend", keyChange{key: "a", fails: 0, cooldown: base.Add(30 * time.Second).UTC()})
	p.Exhaust(0, 45*time.Second)
	expectChange("Exhaust", keyChange{key: "a", fails: 0, cooldown: base.Add(45 * time.Second).UTC()})

	p.Cool(-1, time.Hour)
	p.Cool(1, time.Hour)
	p.Cool(0, 0)
	p.Cool(0, -time.Second)
	p.Success(-1)
	p.Success(1)
	expectNoNew("invalid indices and non-positive durations")

	p.Success(0)
	expectChange("Success clears state", keyChange{key: "a", fails: 0, cooldown: time.Time{}})
	p.Success(0)
	expectNoNew("Success with no state change")

	p.Fail(0)
	expectChange("Fail 1", keyChange{key: "a", fails: 1, cooldown: base.Add(2 * time.Second).UTC()})
	p.Exhaust(0, 5*time.Minute)
	expectChange("Exhaust preserves failures", keyChange{key: "a", fails: 1, cooldown: base.Add(5 * time.Minute).UTC()})
	p.Success(0)
	expectChange("Success after Fail", keyChange{key: "a", fails: 0, cooldown: time.Time{}})

	p.Fail(0)
	expectChange("Fail 1 for strikes", keyChange{key: "a", fails: 1, cooldown: base.Add(2 * time.Second).UTC()})
	p.Fail(0)
	expectChange("Fail 2 for strikes", keyChange{key: "a", fails: 2, cooldown: base.Add(4 * time.Second).UTC()})
	p.Fail(0)
	expectChange("Fail 3 disables with reset fails", keyChange{key: "a", fails: 0, cooldown: base.Add(12 * time.Hour).UTC()})
}

func TestPoolSyncMembershipPreservesState(t *testing.T) {
	t.Parallel()
	now := time.Unix(30_000, 0)
	p := NewWithOptions([]Key{
		{Value: "A", ID: 1},
		{Value: "B", ID: 2},
	}, Options{})
	p.now = func() time.Time { return now }

	idxA, key, ok := p.Acquire()
	if !ok || key != "A" {
		t.Fatalf("Acquire() = (%d, %q, %v), want A", idxA, key, ok)
	}
	idxB, _, ok := p.Acquire()
	if !ok || idxB == idxA {
		t.Fatalf("second Acquire() = (%d, _, %v), want a distinct handle", idxB, ok)
	}
	p.Fail(idxA)
	if got := p.Failures(idxA); got != 1 {
		t.Fatalf("Failures(idxA) = %d, want 1", got)
	}
	now = now.Add(2 * time.Second)

	p.Sync([]Key{
		{Value: "A", ID: 1, Fails: 9, CooldownUntil: now.Add(time.Hour)},
		{Value: "B", ID: 2},
		{Value: "C", ID: 3},
	})
	if got := p.Len(); got != 3 {
		t.Fatalf("Len() after Sync = %d, want 3", got)
	}
	if got := p.Failures(idxA); got != 1 {
		t.Fatalf("Failures(idxA) after Sync = %d, want preserved 1", got)
	}
	if got := p.Available(); got != 3 {
		t.Fatalf("Available() after Sync = %d, want 3 (retained slot ignores incoming cooldown)", got)
	}

	// Round-robin continues over active slots in handle order; all three keys
	// are served once per cycle and the new C handle is usable.
	seen := make(map[string]int)
	firstCycle := make([]string, 0, 3)
	handleC := -1
	for i := range 6 {
		handle, key, ok := p.Acquire()
		if !ok {
			t.Fatalf("Acquire #%d after Sync failed", i)
		}
		if i < 3 {
			firstCycle = append(firstCycle, key)
		} else if key != firstCycle[i%3] {
			t.Fatalf("Acquire #%d = %q, want cycle repeat %q", i, key, firstCycle[i%3])
		}
		seen[key]++
		switch handle {
		case idxA:
			if key != "A" {
				t.Fatalf("handle %d = %q, want A", handle, key)
			}
		case idxB:
			if key != "B" {
				t.Fatalf("handle %d = %q, want B", handle, key)
			}
		default:
			if key != "C" {
				t.Fatalf("new handle %d = %q, want C", handle, key)
			}
			if !p.IsActiveHandle(handle) {
				t.Fatalf("IsActiveHandle(%d) for C = false, want true", handle)
			}
			handleC = handle
		}
	}
	for _, k := range []string{"A", "B", "C"} {
		if seen[k] != 2 {
			t.Fatalf("key %q acquired %d times in 6 calls, want 2", k, seen[k])
		}
	}

	// Sync to only C: A and B become inert tombstones.
	p.Sync([]Key{{Value: "C", ID: 3}})
	if got := p.Len(); got != 1 {
		t.Fatalf("Len() after shrink = %d, want 1", got)
	}
	if p.IsActiveHandle(idxA) || p.IsActiveHandle(idxB) {
		t.Fatal("removed A/B handles still report active")
	}
	if !p.IsActiveHandle(handleC) {
		t.Fatalf("IsActiveHandle(%d) for C = false, want true", handleC)
	}
	for i := range 5 {
		h, key, ok := p.Acquire()
		if !ok || h != handleC || key != "C" {
			t.Fatalf("Acquire #%d after shrink = (%d, %q, %v), want (%d, C, true)", i, h, key, ok, handleC)
		}
	}

	p.Sync(nil)
	if got := p.Len(); got != 0 {
		t.Fatalf("Len() after Sync(nil) = %d, want 0", got)
	}
	if _, _, ok := p.Acquire(); ok {
		t.Fatal("Acquire() on emptied pool succeeded")
	}
	if got := p.Available(); got != 0 {
		t.Fatalf("Available() after Sync(nil) = %d, want 0", got)
	}
	if got := p.RetryAfter(); got != 0 {
		t.Fatalf("RetryAfter() after Sync(nil) = %v, want 0", got)
	}

	p.Sync([]Key{{Value: "A", ID: 1}})
	if got := p.Len(); got != 1 {
		t.Fatalf("Len() after re-adding A = %d, want 1", got)
	}
	newA, key, ok := p.Acquire()
	if !ok || key != "A" {
		t.Fatalf("Acquire() for re-added A = (%d, %q, %v), want A", newA, key, ok)
	}
	if newA == idxA {
		t.Fatalf("re-added A reused old handle %d", idxA)
	}
	if got := p.Failures(newA); got != 0 {
		t.Fatalf("Failures(new A) = %d, want fresh 0", got)
	}
}

func TestPoolRemovedHandleIsInert(t *testing.T) {
	t.Parallel()
	var calls []keyChange
	p := NewWithOptions([]Key{
		{Value: "A", ID: 1},
		{Value: "B", ID: 2},
	}, Options{
		OnChange: func(handle int, keyID int64, key string, fails uint32, cooldown time.Time) {
			calls = append(calls, keyChange{handle: handle, keyID: keyID, key: key, fails: fails, cooldown: cooldown})
		},
	})
	p.Sync([]Key{{Value: "B", ID: 2}})
	if !p.IsActiveHandle(1) {
		t.Fatal("B should remain active after removing A")
	}
	if p.IsActiveHandle(0) {
		t.Fatal("A handle 0 should be inactive after removal")
	}

	p.Fail(0)
	p.Success(0)
	p.Cool(0, time.Minute)
	p.Exhaust(0, time.Hour)
	if len(calls) != 0 {
		t.Fatalf("inactive handle fired %d callbacks: %+v, want 0", len(calls), calls)
	}
	if got := p.Failures(0); got != 0 {
		t.Fatalf("Failures(removed) = %d, want 0", got)
	}
	if got := p.RetryAfter(); got != 0 {
		t.Fatalf("RetryAfter() = %v with active ready B, want 0", got)
	}

	p.Sync([]Key{{Value: "B", ID: 2}, {Value: "A", ID: 1}})
	if got := p.Len(); got != 2 {
		t.Fatalf("Len() after re-add = %d, want 2", got)
	}
	var reA int
	for i := range 2 {
		h, key, ok := p.Acquire()
		if !ok {
			t.Fatalf("Acquire #%d failed", i)
		}
		if key == "A" {
			reA = h
		}
	}
	if reA == 0 {
		t.Fatal("re-added A reused old handle 0")
	}
	if !p.IsActiveHandle(reA) || p.IsActiveHandle(0) {
		t.Fatalf("active state wrong: newA=%v oldA=%v", p.IsActiveHandle(reA), p.IsActiveHandle(0))
	}
	if got := p.Failures(reA); got != 0 {
		t.Fatalf("Failures(re-added A) = %d, want 0 (no old state)", got)
	}
	if got := p.Failures(0); got != 0 {
		t.Fatalf("Failures(old handle) = %d, want 0", got)
	}
	if len(calls) != 0 {
		t.Fatalf("Sync/re-add fired %d callbacks, want 0", len(calls))
	}
}

func TestPoolRoundRobinAfterTombstones(t *testing.T) {
	t.Parallel()
	now := time.Unix(40_000, 0)
	p := New([]string{"a", "b", "c"})
	p.now = func() time.Time { return now }
	p.Sync([]Key{{Value: "b"}, {Value: "c"}})

	counts := make(map[int]int, 2)
	for i := range 100 {
		handle, key, ok := p.Acquire()
		if !ok {
			t.Fatalf("Acquire #%d failed", i)
		}
		if handle == 0 {
			t.Fatalf("Acquire #%d returned tombstoned handle 0", i)
		}
		wantKey := map[int]string{1: "b", 2: "c"}[handle]
		if key != wantKey {
			t.Fatalf("Acquire #%d = (%d, %q), want (%d, %q)", i, handle, key, handle, wantKey)
		}
		counts[handle]++
	}
	if counts[1] != 50 || counts[2] != 50 {
		t.Fatalf("acquire distribution = %v, want exactly 50/50 across handles 1 and 2", counts)
	}

	// Tombstones must not count as available or contribute to RetryAfter.
	p.Cool(0, time.Hour) // no-op on removed slot
	p.Cool(1, time.Hour)
	if got := p.Available(); got != 1 {
		t.Fatalf("Available() with b cooling = %d, want 1", got)
	}
	if got := p.RetryAfter(); got != 0 {
		t.Fatalf("RetryAfter() with ready c = %v, want 0", got)
	}
	p.Cool(2, time.Hour)
	if got := p.Available(); got != 0 {
		t.Fatalf("Available() with b,c cooling = %d, want 0", got)
	}
	if got := p.RetryAfter(); got != time.Hour {
		t.Fatalf("RetryAfter() with b,c cooling = %v, want 1h (tombstone ignored)", got)
	}
}

func TestPoolOnChangeCarriesHandleAndRecordID(t *testing.T) {
	t.Parallel()
	base := time.Date(2026, 2, 3, 4, 5, 6, 0, time.FixedZone("TST", 3600))
	now := base
	var (
		changes []keyChange
		p       *Pool
	)
	p = NewWithOptions([]Key{
		{Value: "a", ID: 101},
		{Value: "b", ID: 202},
	}, Options{
		ReenableAfter: 24 * time.Hour,
		OnChange: func(handle int, keyID int64, key string, fails uint32, cooldown time.Time) {
			// Reentrant read proves the callback runs outside the pool lock.
			_ = p.Available()
			changes = append(changes, keyChange{handle: handle, keyID: keyID, key: key, fails: fails, cooldown: cooldown})
		},
	})
	p.now = func() time.Time { return now }

	expectCount := 0
	expectChange := func(step string, want keyChange) {
		t.Helper()
		expectCount++
		if len(changes) != expectCount {
			t.Fatalf("%s: changes = %+v, want %d callbacks", step, changes, expectCount)
		}
		if got := changes[len(changes)-1]; !changeEqual(got, want) {
			t.Fatalf("%s: change = %+v, want %+v", step, got, want)
		}
	}
	if len(changes) != 0 {
		t.Fatalf("OnChange called %d times during construction, want 0", len(changes))
	}

	p.Fail(0)
	expectChange("Fail 1", keyChange{handle: 0, keyID: 101, key: "a", fails: 1, cooldown: base.Add(2 * time.Second).UTC()})
	p.Fail(0)
	expectChange("Fail 2", keyChange{handle: 0, keyID: 101, key: "a", fails: 2, cooldown: base.Add(4 * time.Second).UTC()})
	p.Fail(0)
	expectChange("Fail 3", keyChange{handle: 0, keyID: 101, key: "a", fails: 0, cooldown: base.Add(24 * time.Hour).UTC()})

	p.Success(0)
	expectChange("Success clears", keyChange{handle: 0, keyID: 101, key: "a"})
	p.Success(0)
	if len(changes) != expectCount {
		t.Fatalf("Success without state change fired callback: %+v", changes)
	}

	p.Cool(1, 10*time.Second)
	expectChange("Cool b", keyChange{handle: 1, keyID: 202, key: "b", cooldown: base.Add(10 * time.Second).UTC()})

	// Removing b makes its handle inert: no callbacks and no state changes.
	p.Sync([]Key{{Value: "a", ID: 101}})
	if len(changes) != expectCount {
		t.Fatalf("Sync fired callback: %+v", changes)
	}
	p.Cool(1, time.Hour)
	p.Fail(1)
	p.Exhaust(1, time.Hour)
	p.Success(1)
	if len(changes) != expectCount {
		t.Fatalf("inactive handle fired callbacks: %+v", changes)
	}
	if got := p.Failures(1); got != 0 {
		t.Fatalf("Failures(removed b) = %d, want 0", got)
	}
}

func TestPoolStateReportsLiveSlot(t *testing.T) {
	t.Parallel()
	now := time.Unix(50_000, 0)
	p := NewWithOptions([]Key{
		{Value: "a", ID: 11},
		{Value: "b", ID: 22},
	}, Options{ReenableAfter: time.Hour})
	p.now = func() time.Time { return now }

	id, fails, cooldown, ok := p.State(0)
	if !ok || id != 11 || fails != 0 || !cooldown.IsZero() {
		t.Fatalf("State(0) = (%d, %d, %v, %v), want (11, 0, zero, true)", id, fails, cooldown, ok)
	}

	p.Fail(1)
	wantCooldown := now.Add(2 * time.Second).UTC()
	id, fails, cooldown, ok = p.State(1)
	if !ok || id != 22 || fails != 1 || !cooldown.Equal(wantCooldown) || cooldown.Location() != time.UTC {
		t.Fatalf("State(1) after Fail = (%d, %d, %v, %v), want (22, 1, %v UTC, true)", id, fails, cooldown, ok, wantCooldown)
	}

	p.Cool(1, 15*time.Second)
	_, fails, cooldown, ok = p.State(1)
	wantCooldown = now.Add(15 * time.Second).UTC()
	if !ok || fails != 1 || !cooldown.Equal(wantCooldown) {
		t.Fatalf("State(1) after Cool = (_, %d, %v, %v), want (1, %v, true)", fails, cooldown, ok, wantCooldown)
	}

	p.Success(1)
	id, fails, cooldown, ok = p.State(1)
	if !ok || id != 22 || fails != 0 || !cooldown.IsZero() {
		t.Fatalf("State(1) after Success = (%d, %d, %v, %v), want (22, 0, zero, true)", id, fails, cooldown, ok)
	}

	p.Sync([]Key{{Value: "a", ID: 11}})
	if _, _, _, ok := p.State(1); ok {
		t.Fatalf("State(1) for removed handle ok = true, want false")
	}
	for _, handle := range []int{-1, 2, 99} {
		if _, _, _, ok := p.State(handle); ok {
			t.Fatalf("State(%d) ok = true, want false", handle)
		}
	}
}

func TestPoolConcurrentSyncAndAcquire(t *testing.T) {
	t.Parallel()
	keySets := [][]Key{
		{{Value: "k1", ID: 1}, {Value: "k2", ID: 2}},
		{{Value: "k1", ID: 1}},
		nil,
	}
	p := NewWithOptions(keySets[0], Options{})
	errCh := make(chan string, 16)
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for worker := range 6 {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := 0; ; i++ {
				select {
				case <-stop:
					return
				default:
				}
				switch (worker + i) % 4 {
				case 0:
					handle, key, ok := p.Acquire()
					if ok {
						if key != "k1" && key != "k2" {
							errCh <- "Acquire returned unexpected key"
							return
						}
						if handle < 0 {
							errCh <- "Acquire returned negative handle"
							return
						}
					}
				case 1:
					handle, _, ok := p.Acquire()
					if ok {
						p.Success(handle)
					}
				case 2:
					handle, _, ok := p.Acquire()
					if ok {
						p.Fail(handle)
					}
				case 3:
					_ = p.Failures((worker + i) % 3)
					_ = p.Available()
					_ = p.RetryAfter()
				}
			}
		}(worker)
	}

	for i := range 300 {
		p.Sync(keySets[i%len(keySets)])
	}
	p.Sync(keySets[1])
	close(stop)
	wg.Wait()
	close(errCh)
	for msg := range errCh {
		t.Fatal(msg)
	}
	if got := p.Len(); got != 1 {
		t.Fatalf("Len() after final Sync = %d, want 1", got)
	}
}

func TestResetStateClearsActiveSlotWithoutMembershipChange(t *testing.T) {
	t.Parallel()
	base := time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)
	var callbacks int
	p := NewWithOptions([]Key{
		{ID: 10, Value: "a"},
		{ID: 0, Value: "b"},
		{ID: 20, Value: "c"},
	}, Options{
		OnChange: func(int, int64, string, uint32, time.Time) {
			callbacks++
		},
	})
	p.now = func() time.Time { return base }

	p.Fail(0)
	if got := p.Failures(0); got != 1 {
		t.Fatalf("Failures(0) = %d, want 1", got)
	}
	if got := p.Available(); got != 2 {
		t.Fatalf("Available() = %d, want 2 while one key cools", got)
	}
	if got := callbacks; got != 1 {
		t.Fatalf("callbacks = %d after Fail, want 1", got)
	}

	p.ResetState(10)
	if got := p.Failures(0); got != 0 {
		t.Fatalf("Failures(0) after ResetState = %d, want 0", got)
	}
	if got := p.Available(); got != 3 {
		t.Fatalf("Available() after ResetState = %d, want 3", got)
	}
	if got := p.Len(); got != 3 {
		t.Fatalf("Len() after ResetState = %d, want 3", got)
	}
	if !p.IsActiveHandle(0) {
		t.Fatalf("IsActiveHandle(0) = false after ResetState")
	}
	if got := callbacks; got != 1 {
		t.Fatalf("callbacks = %d after ResetState, want 1 (no notification)", got)
	}
	handle, key, ok := p.Acquire()
	if !ok || handle != 0 || key != "a" {
		t.Fatalf("Acquire() after ResetState = (%d, %q, %v), want (0, \"a\", true)", handle, key, ok)
	}

	// Cooldown without failures (Cool) is cleared as well.
	p.Cool(0, time.Minute)
	if got := p.Available(); got != 2 {
		t.Fatalf("Available() while a cooling = %d, want 2", got)
	}
	p.ResetState(10)
	if got := p.Available(); got != 3 {
		t.Fatalf("Available() after ResetState(Cool) = %d, want 3", got)
	}
	if got := callbacks; got != 2 {
		t.Fatalf("callbacks = %d after Cool, want 2", got)
	}

	// Zero and unknown IDs are no-ops; in particular ID 0 must not match a
	// zero-ID key.
	p.Fail(1)
	if got := p.Failures(1); got != 1 {
		t.Fatalf("Failures(1) = %d, want 1", got)
	}
	before := callbacks
	p.ResetState(0)
	p.ResetState(999)
	if got := p.Failures(1); got != 1 {
		t.Fatalf("Failures(1) after ResetState(0) = %d, want 1 (zero ID is a no-op)", got)
	}
	if got := callbacks; got != before {
		t.Fatalf("callbacks = %d after no-op resets, want %d", got, before)
	}

	// Removed slots are not reset or resurrected by their old record ID.
	p.Sync([]Key{{ID: 0, Value: "b"}, {ID: 20, Value: "c"}})
	if got := p.Len(); got != 2 {
		t.Fatalf("Len() after Sync = %d, want 2", got)
	}
	p.ResetState(10)
	if got := p.Len(); got != 2 {
		t.Fatalf("Len() after ResetState(removed ID) = %d, want 2", got)
	}
	if p.IsActiveHandle(0) {
		t.Fatalf("IsActiveHandle(0) = true after Sync removed ID 10 and ResetState")
	}
}

func TestSuccessLeaseIgnoresNewerCooldownAndStrikes(t *testing.T) {
	t.Parallel()
	now := time.Unix(5_000, 0)
	p := New([]string{"a"})
	p.now = func() time.Time { return now }

	idx, _, version, ok := p.AcquireLease()
	if !ok || idx != 0 {
		t.Fatalf("AcquireLease() = (%d, %v), want (0, true)", idx, ok)
	}
	p.Exhaust(idx, time.Minute)
	p.SuccessLease(idx, version)
	if got := p.Available(); got != 0 {
		t.Fatalf("Available() = %d after stale success, want 0 (cooldown preserved)", got)
	}
	if got := p.RetryAfter(); got != time.Minute {
		t.Fatalf("RetryAfter() = %v after stale success, want 1m", got)
	}

	now = now.Add(time.Minute)
	idx2, _, version2, ok := p.AcquireLease()
	if !ok || idx2 != idx {
		t.Fatalf("AcquireLease() after expiry = (%d, %v), want (%d, true)", idx2, ok, idx)
	}
	if version2 == version {
		t.Fatalf("version did not change across cooldown transition")
	}
	p.SuccessLease(idx2, version2)
	if got := p.Available(); got != 1 {
		t.Fatalf("Available() = %d after fresh success, want 1", got)
	}

	// A late success must also not clear the three-strike disable window.
	p2 := New([]string{"a"})
	idx, _, stale, ok := p2.AcquireLease()
	if !ok || idx != 0 {
		t.Fatalf("AcquireLease() = (%d, %v), want (0, true)", idx, ok)
	}
	p2.Fail(idx)
	p2.Fail(idx)
	p2.Fail(idx)
	p2.SuccessLease(idx, stale)
	if got := p2.Available(); got != 0 {
		t.Fatalf("Available() = %d after stale success on disabled key, want 0", got)
	}
	if got := p2.RetryAfter(); got <= 0 {
		t.Fatalf("RetryAfter() = %v after stale success on disabled key, want > 0", got)
	}
}

func TestFailLeaseIgnoresStateChangedAfterAcquire(t *testing.T) {
	t.Parallel()
	now := time.Unix(6_000, 0)
	p := New([]string{"a"})
	p.now = func() time.Time { return now }

	idx, _, version, ok := p.AcquireLease()
	if !ok || idx != 0 {
		t.Fatalf("AcquireLease() = (%d, %v), want (0, true)", idx, ok)
	}
	p.Cool(idx, time.Minute)
	p.FailLease(idx, version)
	if got := p.Failures(idx); got != 0 {
		t.Fatalf("Failures(0) = %d after stale failure, want 0", got)
	}
	if got := p.RetryAfter(); got != time.Minute {
		t.Fatalf("RetryAfter() = %v after stale failure, want 1m", got)
	}
	p.Fail(idx)
	if got := p.Failures(idx); got != 1 {
		t.Fatalf("Failures(0) = %d after fresh failure, want 1", got)
	}
}

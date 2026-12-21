package health

import (
	"strconv"
	"testing"
	"time"
)

func newTestBreaker(now *time.Time) *CircuitBreaker {
	b := NewCircuitBreaker()
	b.now = func() time.Time { return *now }
	return b
}

func TestCircuitBreakerOpensAfterFiveConsecutiveFailures(t *testing.T) {
	t.Parallel()
	now := time.Unix(100, 0)
	b := newTestBreaker(&now)
	if b.State() != "closed" {
		t.Fatalf("initial State() = %q, want closed", b.State())
	}
	if ok, retryAfter := b.Allow(); !ok || retryAfter != 0 {
		t.Fatalf("Allow() closed = (%v, %v), want (true, 0)", ok, retryAfter)
	}
	for i := 1; i <= 4; i++ {
		b.RecordFailure()
		if b.State() != "closed" {
			t.Fatalf("State() after %d failures = %q, want closed", i, b.State())
		}
		if ok, _ := b.Allow(); !ok {
			t.Fatalf("Allow() after %d failures = false, want true", i)
		}
	}
	b.RecordFailure()
	if b.State() != "open" {
		t.Fatalf("State() after 5 failures = %q, want open", b.State())
	}
	ok, retryAfter := b.Allow()
	if ok || retryAfter != 10*time.Second {
		t.Fatalf("Allow() open = (%v, %v), want (false, 10s)", ok, retryAfter)
	}
	now = now.Add(9 * time.Second)
	ok, retryAfter = b.Allow()
	if ok || retryAfter != time.Second {
		t.Fatalf("Allow() with 1s left = (%v, %v), want (false, 1s)", ok, retryAfter)
	}
}

func TestCircuitBreakerHalfOpenAdmitsSingleProbe(t *testing.T) {
	t.Parallel()
	now := time.Unix(200, 0)
	b := newTestBreaker(&now)
	for range 5 {
		b.RecordFailure()
	}
	now = now.Add(10 * time.Second)
	ok, retryAfter := b.Allow()
	if !ok || retryAfter != 0 {
		t.Fatalf("Allow() at half-open threshold = (%v, %v), want (true, 0)", ok, retryAfter)
	}
	if b.State() != "half-open" {
		t.Fatalf("State() after probe admission = %q, want half-open", b.State())
	}
	ok, retryAfter = b.Allow()
	if ok || retryAfter != 10*time.Second {
		t.Fatalf("Allow() with probe in flight = (%v, %v), want (false, 10s)", ok, retryAfter)
	}
	b.RecordSuccess()
	if b.State() != "closed" {
		t.Fatalf("State() after RecordSuccess = %q, want closed", b.State())
	}
	if ok, _ := b.Allow(); !ok {
		t.Fatal("Allow() after RecordSuccess = false, want true")
	}
	// RecordSuccess reset the failure count: four more failures must not open.
	for range 4 {
		b.RecordFailure()
	}
	if b.State() != "closed" {
		t.Fatalf("State() after 4 failures post-reset = %q, want closed", b.State())
	}
}

func TestCircuitBreakerHalfOpenFailureAndOpenRefailureReopen(t *testing.T) {
	t.Parallel()
	now := time.Unix(300, 0)
	b := newTestBreaker(&now)
	for range 5 {
		b.RecordFailure()
	}
	if b.State() != "open" {
		t.Fatalf("State() = %q, want open", b.State())
	}

	t.Run("open failure re-stamps openedAt", func(t *testing.T) {
		now = now.Add(5 * time.Second)
		b.RecordFailure()
		if b.State() != "open" {
			t.Fatalf("State() = %q, want open", b.State())
		}
		if got := b.RetryAfterSeconds(); got != 10 {
			t.Fatalf("RetryAfterSeconds() after re-stamp = %d, want 10", got)
		}
		if ok, retryAfter := b.Allow(); ok || retryAfter != 10*time.Second {
			t.Fatalf("Allow() after re-stamp = (%v, %v), want (false, 10s)", ok, retryAfter)
		}
	})

	t.Run("half-open probe failure reopens", func(t *testing.T) {
		now = now.Add(10 * time.Second)
		if ok, _ := b.Allow(); !ok {
			t.Fatal("Allow() = false, want half-open probe allowed")
		}
		if b.State() != "half-open" {
			t.Fatalf("State() = %q, want half-open", b.State())
		}
		now = now.Add(3 * time.Second)
		b.RecordFailure()
		if b.State() != "open" {
			t.Fatalf("State() after half-open failure = %q, want open", b.State())
		}
		if got := b.RetryAfterSeconds(); got != 10 {
			t.Fatalf("RetryAfterSeconds() after reopen = %d, want 10", got)
		}
		if ok, retryAfter := b.Allow(); ok || retryAfter != 10*time.Second {
			t.Fatalf("Allow() after reopen = (%v, %v), want (false, 10s)", ok, retryAfter)
		}
	})
}

func TestCircuitBreakerRecordOutcomeRules(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name         string
		status       int
		transportErr bool
		want         string // "failure", "success", "neutral"
	}{
		{name: "transport error", status: 0, transportErr: true, want: "failure"},
		{name: "transport error overrides 2xx", status: 200, transportErr: true, want: "failure"},
		{name: "500 failure", status: 500, want: "failure"},
		{name: "501 failure", status: 501, want: "failure"},
		{name: "502 failure", status: 502, want: "failure"},
		{name: "504 failure", status: 504, want: "failure"},
		{name: "503 neutral", status: 503, want: "neutral"},
		{name: "429 rate limit neutral", status: 429, want: "neutral"},
		{name: "402 quota neutral", status: 402, want: "neutral"},
		{name: "403 forbidden neutral", status: 403, want: "neutral"},
		{name: "400 neutral", status: 400, want: "neutral"},
		{name: "404 neutral", status: 404, want: "neutral"},
		{name: "408 neutral", status: 408, want: "neutral"},
		{name: "200 success", status: 200, want: "success"},
		{name: "204 success", status: 204, want: "success"},
		{name: "299 success", status: 299, want: "success"},
		{name: "302 neutral", status: 302, want: "neutral"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			now := time.Unix(400, 0)
			b := newTestBreaker(&now)
			for range 4 {
				b.RecordFailure()
			}
			b.RecordOutcome(tc.status, tc.transportErr)
			switch tc.want {
			case "failure":
				if b.State() != "open" {
					t.Fatalf("State() after failure outcome = %q, want open", b.State())
				}
			case "success":
				if b.State() != "closed" {
					t.Fatalf("State() after success outcome = %q, want closed", b.State())
				}
				b.RecordFailure()
				if b.State() != "closed" {
					t.Fatalf("State() after one failure following success = %q, want closed (count reset)", b.State())
				}
			case "neutral":
				if b.State() != "closed" {
					t.Fatalf("State() after neutral outcome = %q, want closed", b.State())
				}
				b.RecordFailure()
				if b.State() != "open" {
					t.Fatalf("State() after neutral outcome + failure = %q, want open (prior 4 failures preserved)", b.State())
				}
			}
		})
	}
}

func TestCircuitBreakerNeutralOutcomesReleaseHalfOpenProbe(t *testing.T) {
	t.Parallel()
	for _, status := range []int{429, 402, 403, 503, 400, 404} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			t.Parallel()
			now := time.Unix(500, 0)
			b := newTestBreaker(&now)
			for range 5 {
				b.RecordFailure()
			}
			now = now.Add(10 * time.Second)
			if ok, _ := b.Allow(); !ok {
				t.Fatal("first half-open probe denied")
			}
			if ok, _ := b.Allow(); ok {
				t.Fatal("second concurrent half-open probe allowed")
			}
			b.RecordOutcome(status, false)
			if b.State() != "half-open" {
				t.Fatalf("State() = %q, want half-open after neutral outcome", b.State())
			}
			if ok, _ := b.Allow(); !ok {
				t.Fatalf("Allow() after neutral %d did not release probe", status)
			}
			if ok, _ := b.Allow(); ok {
				t.Fatal("second probe allowed while first in flight")
			}
			b.RecordSuccess()
			if b.State() != "closed" {
				t.Fatalf("State() = %q, want closed", b.State())
			}
		})
	}
}

func TestCircuitBreakerStateAndRetryAfterSeconds(t *testing.T) {
	t.Parallel()
	now := time.Unix(600, 0)
	b := newTestBreaker(&now)
	if b.State() != "closed" || b.RetryAfterSeconds() != 0 {
		t.Fatalf("initial State=%q RetryAfterSeconds=%d, want closed 0", b.State(), b.RetryAfterSeconds())
	}
	for range 5 {
		b.RecordFailure()
	}
	if b.State() != "open" {
		t.Fatalf("State() = %q, want open", b.State())
	}
	if got := b.RetryAfterSeconds(); got != 10 {
		t.Fatalf("RetryAfterSeconds() = %d, want 10", got)
	}
	now = now.Add(3500 * time.Millisecond)
	if got := b.RetryAfterSeconds(); got != 7 {
		t.Fatalf("RetryAfterSeconds() after 3.5s = %d, want 7 (ceil 6.5)", got)
	}
	now = now.Add(5600 * time.Millisecond)
	if got := b.RetryAfterSeconds(); got != 1 {
		t.Fatalf("RetryAfterSeconds() after 9.1s = %d, want 1 (ceil 0.9)", got)
	}
	now = now.Add(900 * time.Millisecond)
	if got := b.RetryAfterSeconds(); got != 0 {
		t.Fatalf("RetryAfterSeconds() after 10s = %d, want 0", got)
	}
	if ok, _ := b.Allow(); !ok {
		t.Fatal("Allow() = false at 10s, want half-open probe")
	}
	if b.State() != "half-open" {
		t.Fatalf("State() = %q, want half-open", b.State())
	}
	if got := b.RetryAfterSeconds(); got != 0 {
		t.Fatalf("RetryAfterSeconds() in half-open = %d, want 0", got)
	}
	b.RecordSuccess()
	if b.State() != "closed" {
		t.Fatalf("State() after success = %q, want closed", b.State())
	}
	if got := b.RetryAfterSeconds(); got != 0 {
		t.Fatalf("RetryAfterSeconds() in closed = %d, want 0", got)
	}
}

func TestCircuitBreakerSnapshotRestoreClosed(t *testing.T) {
	t.Parallel()
	now := time.Unix(700, 0)
	b := newTestBreaker(&now)
	for range 3 {
		b.RecordFailure()
	}
	snap := b.Snapshot()
	if snap.State != "closed" || snap.ConsecutiveFailures != 3 || !snap.OpenedAt.IsZero() {
		t.Fatalf("closed Snapshot() = %+v, want closed/3 failures/zero openedAt", snap)
	}

	targetNow := time.Unix(800, 0)
	target := newTestBreaker(&targetNow)
	for range 5 {
		target.RecordFailure()
	}
	if target.State() != "open" {
		t.Fatalf("target State() = %q, want open before restore", target.State())
	}
	target.Restore(snap)
	if target.State() != "closed" {
		t.Fatalf("State() after restoring closed snapshot = %q, want closed", target.State())
	}
	if ok, retryAfter := target.Allow(); !ok || retryAfter != 0 {
		t.Fatalf("Allow() after closed restore = (%v, %v), want (true, 0)", ok, retryAfter)
	}
	// Consecutive failures restored as 3: one more stays closed, two opens.
	target.RecordFailure()
	if target.State() != "closed" {
		t.Fatalf("State() after 4th failure = %q, want closed", target.State())
	}
	target.RecordFailure()
	if target.State() != "open" {
		t.Fatalf("State() after 5th failure = %q, want open", target.State())
	}
	if got := target.Snapshot(); got.ConsecutiveFailures != 5 || got.State != "open" {
		t.Fatalf("Snapshot() after reopened = %+v, want open/5 failures", got)
	}
}

func TestCircuitBreakerSnapshotRestoreOpenPreservesOpenedAt(t *testing.T) {
	t.Parallel()
	now := time.Unix(900, 0)
	b := newTestBreaker(&now)
	for range 5 {
		b.RecordFailure()
	}
	snap := b.Snapshot()
	if snap.State != "open" || snap.ConsecutiveFailures != 5 || !snap.OpenedAt.Equal(now) {
		t.Fatalf("open Snapshot() = %+v, want open/5 failures/openedAt %v", snap, now)
	}

	targetNow := now.Add(3 * time.Second)
	target := newTestBreaker(&targetNow)
	target.RecordSuccess()
	target.Restore(snap)
	if target.State() != "open" {
		t.Fatalf("State() after restoring open snapshot = %q, want open", target.State())
	}
	if got := target.RetryAfterSeconds(); got != 7 {
		t.Fatalf("RetryAfterSeconds() = %d, want 7 (openedAt preserved)", got)
	}
	if ok, retryAfter := target.Allow(); ok || retryAfter != 7*time.Second {
		t.Fatalf("Allow() = (%v, %v), want (false, 7s)", ok, retryAfter)
	}
	if got := target.Snapshot(); got.State != "open" || got.ConsecutiveFailures != 5 || !got.OpenedAt.Equal(now) {
		t.Fatalf("Snapshot() after restore = %+v, want original open snapshot", got)
	}
	targetNow = now.Add(10 * time.Second)
	if ok, retryAfter := target.Allow(); !ok || retryAfter != 0 {
		t.Fatalf("Allow() at openedAt+10s = (%v, %v), want (true, 0)", ok, retryAfter)
	}
	if target.State() != "half-open" {
		t.Fatalf("State() after probe admission = %q, want half-open", target.State())
	}
}

func TestCircuitBreakerRestoreHalfOpenReopensAndAdmitsFreshProbe(t *testing.T) {
	t.Parallel()
	now := time.Unix(1000, 0)
	b := newTestBreaker(&now)
	for range 5 {
		b.RecordFailure()
	}
	now = now.Add(10 * time.Second)
	if ok, _ := b.Allow(); !ok {
		t.Fatal("Allow() = false, want initial half-open probe admitted")
	}
	if b.State() != "half-open" {
		t.Fatalf("State() = %q, want half-open", b.State())
	}
	if ok, _ := b.Allow(); ok {
		t.Fatal("second probe allowed while first in flight")
	}
	snap := b.Snapshot()
	if snap.State != "half-open" || snap.ConsecutiveFailures != 5 || !snap.OpenedAt.Equal(time.Unix(1000, 0)) {
		t.Fatalf("half-open Snapshot() = %+v, want half-open/5 failures/openedAt 1000", snap)
	}

	b.Restore(snap)
	if b.State() != "open" {
		t.Fatalf("State() after restoring half-open snapshot = %q, want open", b.State())
	}
	if ok, retryAfter := b.Allow(); !ok || retryAfter != 0 {
		t.Fatalf("Allow() after half-open restore = (%v, %v), want fresh probe admitted (true, 0)", ok, retryAfter)
	}
	if b.State() != "half-open" {
		t.Fatalf("State() after fresh probe = %q, want half-open", b.State())
	}
	if ok, retryAfter := b.Allow(); ok || retryAfter != 10*time.Second {
		t.Fatalf("Allow() while fresh probe in flight = (%v, %v), want (false, 10s)", ok, retryAfter)
	}
}

func TestCircuitBreakerRestoreUnknownStateZeroOpenedAtAndNegativeFailures(t *testing.T) {
	t.Parallel()
	now := time.Unix(1100, 0)
	b := newTestBreaker(&now)
	for range 5 {
		b.RecordFailure()
	}

	// Restoring open with zero openedAt stamps openedAt with now.
	b.Restore(BreakerSnapshot{State: "open", ConsecutiveFailures: 5})
	if b.State() != "open" {
		t.Fatalf("State() after open restore with zero openedAt = %q, want open", b.State())
	}
	if got := b.RetryAfterSeconds(); got != 10 {
		t.Fatalf("RetryAfterSeconds() = %d, want 10", got)
	}
	if ok, retryAfter := b.Allow(); ok || retryAfter != 10*time.Second {
		t.Fatalf("Allow() = (%v, %v), want (false, 10s)", ok, retryAfter)
	}

	// Same for half-open snapshots with zero openedAt: reopened with fresh window.
	b.Restore(BreakerSnapshot{State: "half-open", ConsecutiveFailures: 5})
	if b.State() != "open" {
		t.Fatalf("State() after half-open restore with zero openedAt = %q, want open", b.State())
	}
	if ok, retryAfter := b.Allow(); ok || retryAfter != 10*time.Second {
		t.Fatalf("Allow() = (%v, %v), want (false, 10s)", ok, retryAfter)
	}

	// Unknown state resets to closed but preserves consecutive failures.
	b.Restore(BreakerSnapshot{State: "bogus", ConsecutiveFailures: 2})
	if b.State() != "closed" {
		t.Fatalf("State() after unknown restore = %q, want closed", b.State())
	}
	if ok, _ := b.Allow(); !ok {
		t.Fatal("Allow() after unknown restore = false, want true")
	}
	for range 2 {
		b.RecordFailure()
	}
	if b.State() != "closed" {
		t.Fatalf("State() after 4 total failures = %q, want closed", b.State())
	}
	b.RecordFailure()
	if b.State() != "open" {
		t.Fatalf("State() after 5 total failures = %q, want open", b.State())
	}

	// Negative consecutive failures clamp to zero.
	b.Restore(BreakerSnapshot{State: "closed", ConsecutiveFailures: -7})
	for range 4 {
		b.RecordFailure()
	}
	if b.State() != "closed" {
		t.Fatalf("State() after 4 failures following negative restore = %q, want closed", b.State())
	}
	b.RecordFailure()
	if b.State() != "open" {
		t.Fatalf("State() after 5 failures following negative restore = %q, want open", b.State())
	}
}

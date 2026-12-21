package health

import (
	"encoding/json/v2"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"
)

func TestTrackerSuccessClearsQuotaExhaustedAndPersists(t *testing.T) {
	t.Parallel()
	tr := NewTracker()
	tr.Record("p", true, 100*time.Millisecond)
	tr.RecordProviderError("p", "rate_limited", 429, "HTTP 429 rate limit exceeded")
	tr.RecordProviderError("p", "quota_exceeded", 402, "HTTP 402 credits exhausted")
	if tr.Details("p").QuotaExhaustedAt.IsZero() {
		t.Fatal("QuotaExhaustedAt = zero, want set after quota_exceeded")
	}

	// Quota exhaustion survives persistence until a successful call proves the
	// quota is usable again.
	raw, err := json.Marshal(tr.Snapshot())
	if err != nil {
		t.Fatalf("Marshal(Snapshot()) error = %v", err)
	}
	var persisted map[string]TrackerEntry
	if err := json.Unmarshal(raw, &persisted); err != nil {
		t.Fatalf("Unmarshal(snapshot) error = %v", err)
	}
	restored := NewTracker()
	restored.Restore(persisted)
	if restored.Details("p").QuotaExhaustedAt.IsZero() {
		t.Fatal("persisted QuotaExhaustedAt = zero before success, want set")
	}

	tr.Record("p", true, 100*time.Millisecond)
	details := tr.Details("p")
	if !details.QuotaExhaustedAt.IsZero() {
		t.Fatalf("QuotaExhaustedAt = %v after success, want zero", details.QuotaExhaustedAt)
	}
	if details.RateLimitedAt.IsZero() || details.LastErrorAt.IsZero() {
		t.Fatal("success cleared RateLimitedAt/LastErrorAt, want preserved")
	}
	if details.LastError != "HTTP 402 credits exhausted" || details.LastErrorCode != "quota_exceeded" || details.LastStatusCode != 402 {
		t.Fatalf("Details(p) = %+v, want last error fields preserved", details)
	}
	if details.TotalRequests != 2 || details.ErrorCount != 0 || details.RateLimitCount != 1 {
		t.Fatalf("Details(p) counters = total=%d errors=%d rateLimits=%d, want 2/0/1",
			details.TotalRequests, details.ErrorCount, details.RateLimitCount)
	}

	raw, err = json.Marshal(tr.Snapshot())
	if err != nil {
		t.Fatalf("Marshal(Snapshot()) after success error = %v", err)
	}
	persisted = nil
	if err := json.Unmarshal(raw, &persisted); err != nil {
		t.Fatalf("Unmarshal(snapshot) after success error = %v", err)
	}
	restored = NewTracker()
	restored.Restore(persisted)
	restoredDetails := restored.Details("p")
	if !restoredDetails.QuotaExhaustedAt.IsZero() {
		t.Fatalf("persisted QuotaExhaustedAt = %v after success, want zero", restoredDetails.QuotaExhaustedAt)
	}
	if restoredDetails.RateLimitedAt.IsZero() || restoredDetails.LastErrorCode != "quota_exceeded" {
		t.Fatalf("persisted Details(p) = %+v, want non-quota fields preserved", restoredDetails)
	}
}

func TestTrackerProviderErrorDetailsAndCounters(t *testing.T) {
	t.Parallel()
	tr := NewTracker()
	tr.Record("p", true, 100*time.Millisecond)
	tr.Record("p", true, 100*time.Millisecond)
	tr.Record("p", false, 200*time.Millisecond)
	scoreBefore := tr.Score("p")

	tr.RecordProviderError("p", "rate_limited", 429, "HTTP 429 rate limit exceeded")
	details := tr.Details("p")
	if details.LastError != "HTTP 429 rate limit exceeded" || details.LastErrorCode != "rate_limited" || details.LastStatusCode != 429 {
		t.Fatalf("Details(p) = %+v, want rate-limited error details", details)
	}
	if details.LastErrorAt.IsZero() || details.RateLimitedAt.IsZero() {
		t.Fatalf("Details(p) timestamps = (%v, %v), want non-zero", details.LastErrorAt, details.RateLimitedAt)
	}
	if !details.QuotaExhaustedAt.IsZero() {
		t.Fatalf("QuotaExhaustedAt = %v, want zero", details.QuotaExhaustedAt)
	}
	if details.TotalRequests != 3 || details.ErrorCount != 1 || details.RateLimitCount != 1 {
		t.Fatalf("Details(p) counters = total=%d errors=%d rateLimits=%d, want 3/1/1",
			details.TotalRequests, details.ErrorCount, details.RateLimitCount)
	}
	if got := tr.Score("p"); !almostEqual(got, scoreBefore) {
		t.Fatalf("Score(p) after RecordProviderError = %v, want unchanged %v", got, scoreBefore)
	}

	tr.RecordProviderError("p", "quota_exceeded", 402, "HTTP 402 credits exhausted")
	details = tr.Details("p")
	if details.LastErrorCode != "quota_exceeded" || details.LastStatusCode != 402 ||
		details.LastError != "HTTP 402 credits exhausted" {
		t.Fatalf("Details(p) after quota = %+v", details)
	}
	if details.QuotaExhaustedAt.IsZero() {
		t.Fatal("QuotaExhaustedAt = zero, want set after quota_exceeded")
	}
	if details.RateLimitCount != 1 {
		t.Fatalf("RateLimitCount after quota = %d, want 1", details.RateLimitCount)
	}
	if got := tr.Score("p"); !almostEqual(got, scoreBefore) {
		t.Fatalf("Score(p) after quota detail = %v, want unchanged %v", got, scoreBefore)
	}

	snap := tr.Snapshot()["p"]
	if snap.LastError != "HTTP 402 credits exhausted" || snap.LastErrorCode != "quota_exceeded" ||
		snap.LastStatusCode != 402 || snap.TotalRequests != 3 || snap.ErrorCount != 1 || snap.RateLimitCount != 1 ||
		snap.QuotaExhaustedAt.IsZero() || snap.RateLimitedAt.IsZero() || snap.LastErrorAt.IsZero() {
		t.Fatalf("snapshot entry = %+v, want detailed error state", snap)
	}

	restored := NewTracker()
	restored.Restore(tr.Snapshot())
	restoredDetails := restored.Details("p")
	if restoredDetails.LastError != details.LastError ||
		restoredDetails.LastErrorCode != details.LastErrorCode ||
		!restoredDetails.LastErrorAt.Equal(details.LastErrorAt) ||
		!restoredDetails.RateLimitedAt.Equal(details.RateLimitedAt) ||
		!restoredDetails.QuotaExhaustedAt.Equal(details.QuotaExhaustedAt) ||
		restoredDetails.LastStatusCode != details.LastStatusCode ||
		restoredDetails.TotalRequests != details.TotalRequests ||
		restoredDetails.ErrorCount != details.ErrorCount ||
		restoredDetails.RateLimitCount != details.RateLimitCount {
		t.Fatalf("restored Details(p) = %+v, want %+v", restoredDetails, details)
	}
	if got := restored.Score("p"); !almostEqual(got, scoreBefore) {
		t.Fatalf("restored Score(p) = %v, want %v", got, scoreBefore)
	}
}

func TestTrackerConcurrentErrorDetails(t *testing.T) {
	t.Parallel()
	tr := NewTracker()
	var wg sync.WaitGroup
	for i := range 20 {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if i%2 == 0 {
				tr.Record("p", true, 100*time.Millisecond)
				return
			}
			tr.Record("p", false, 100*time.Millisecond)
			tr.RecordProviderError("p", "rate_limited", 429, "HTTP 429 rate limit exceeded")
		}(i)
	}
	wg.Wait()
	details := tr.Details("p")
	if details.TotalRequests != 20 || details.ErrorCount != 10 || details.RateLimitCount != 10 {
		t.Fatalf("Details(p) counters = total=%d errors=%d rateLimits=%d, want 20/10/10",
			details.TotalRequests, details.ErrorCount, details.RateLimitCount)
	}
	if details.LastErrorCode != "rate_limited" || details.LastStatusCode != 429 || details.LastError == "" {
		t.Fatalf("Details(p) = %+v, want last error details", details)
	}
	_ = tr.Snapshot()
}

func TestRecordProviderErrorTruncatesMultibyteMessageRuneSafe(t *testing.T) {
	t.Parallel()
	tr := NewTracker()
	tr.RecordProviderError("p", "rate_limited", 429, strings.Repeat("é", maxLastErrorLen+20))
	details := tr.Details("p")
	if !utf8.ValidString(details.LastError) {
		t.Fatalf("LastError is not valid UTF-8: %q", details.LastError)
	}
	if got := utf8.RuneCountInString(details.LastError); got != maxLastErrorLen {
		t.Fatalf("LastError rune count = %d, want %d", got, maxLastErrorLen)
	}
}

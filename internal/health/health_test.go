package health

import (
	"math"
	"testing"
	"time"
)

func almostEqual(got, want float64) bool {
	return math.Abs(got-want) <= 1e-9
}

func record(t *testing.T, tr *Tracker, provider string, successes, failures int, latency time.Duration) {
	t.Helper()
	for range successes {
		tr.Record(provider, true, latency)
	}
	for range failures {
		tr.Record(provider, false, latency)
	}
}

func TestTrackerColdStartAndMinimumSamples(t *testing.T) {
	t.Parallel()
	tr := NewTracker()
	if got := tr.Score("unknown"); got != 1 {
		t.Fatalf("Score(unknown) = %v, want 1", got)
	}
	if !tr.Healthy("unknown") {
		t.Fatal("Healthy(unknown) = false, want true")
	}
	if got := tr.ClampWeight("unknown"); got != 1 {
		t.Fatalf("ClampWeight(unknown) = %v, want 1", got)
	}

	record(t, tr, "p", 0, 4, 5*time.Second)
	if got := tr.Score("p"); got != 1 {
		t.Fatalf("Score after 4 samples = %v, want 1", got)
	}
	tr.Record("p", false, 5*time.Second)
	if got := tr.Score("p"); got != 0 {
		t.Fatalf("Score after 5 failures at slow latency = %v, want 0", got)
	}
	if tr.Healthy("p") {
		t.Fatal("Healthy(p) = true after score 0, want false")
	}
}

func TestScoreFormulaComponents(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		successes int
		failures  int
		latency   time.Duration
		want      float64
	}{
		{name: "all successes at fast latency", successes: 5, latency: 500 * time.Millisecond, want: 1},
		{name: "fast latency clamped below 500ms", successes: 5, latency: 100 * time.Millisecond, want: 1},
		{name: "success rate weighted at 500ms", successes: 3, failures: 2, latency: 500 * time.Millisecond, want: 0.5*0.6 + 0.3 + 0.2},
		{name: "latency midpoint 2750ms", successes: 5, latency: 2750 * time.Millisecond, want: 0.5 + 0.3*0.5 + 0.2},
		{name: "slow latency clamped at 5000ms", successes: 5, latency: 5000 * time.Millisecond, want: 0.5 + 0.2},
		{name: "slow latency clamped above 5000ms", successes: 5, latency: 10 * time.Second, want: 0.5 + 0.2},
		{name: "all failures lose availability", successes: 0, failures: 5, latency: 500 * time.Millisecond, want: 0.3},
		{name: "all failures slow latency", successes: 0, failures: 5, latency: 2750 * time.Millisecond, want: 0.3 * 0.5},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tr := NewTracker()
			record(t, tr, "p", tc.successes, tc.failures, tc.latency)
			if got := tr.Score("p"); !almostEqual(got, tc.want) {
				t.Fatalf("Score() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestRollingWindowHalvesAt100Samples(t *testing.T) {
	t.Parallel()

	t.Run("sample 101 halves previous window", func(t *testing.T) {
		t.Parallel()
		tr := NewTracker()
		record(t, tr, "p", 100, 0, 500*time.Millisecond)
		tr.Record("p", false, 500*time.Millisecond)
		// Existing 100 successes halve to 50, then the new failure is added:
		// 50 successes / 51 total.
		want := 0.5*(50.0/51.0) + 0.3 + 0.2
		if got := tr.Score("p"); !almostEqual(got, want) {
			t.Fatalf("Score() after 100 successes + 1 failure = %v, want %v", got, want)
		}
	})

	t.Run("sample 100 does not halve", func(t *testing.T) {
		t.Parallel()
		tr := NewTracker()
		record(t, tr, "p", 99, 0, 500*time.Millisecond)
		tr.Record("p", false, 500*time.Millisecond)
		want := 0.5*(99.0/100.0) + 0.3 + 0.2
		if got := tr.Score("p"); !almostEqual(got, want) {
			t.Fatalf("Score() after 99 successes + 1 failure = %v, want %v", got, want)
		}
	})
}

func TestHealthyThresholdAndClampWeight(t *testing.T) {
	t.Parallel()

	t.Run("exact threshold 0.3 is healthy", func(t *testing.T) {
		t.Parallel()
		tr := NewTracker()
		record(t, tr, "p", 0, 5, 500*time.Millisecond)
		if got := tr.Score("p"); !almostEqual(got, 0.3) {
			t.Fatalf("Score() = %v, want 0.3", got)
		}
		if !tr.Healthy("p") {
			t.Fatal("Healthy() at score 0.3 = false, want true")
		}
		if got := tr.ClampWeight("p"); !almostEqual(got, 0.3) {
			t.Fatalf("ClampWeight() = %v, want 0.3", got)
		}
	})

	t.Run("just below threshold is unhealthy and clamped to 0.3", func(t *testing.T) {
		t.Parallel()
		tr := NewTracker()
		record(t, tr, "p", 0, 5, 600*time.Millisecond)
		score := tr.Score("p")
		if score >= 0.3 {
			t.Fatalf("Score() = %v, want < 0.3", score)
		}
		if tr.Healthy("p") {
			t.Fatalf("Healthy() with score %v = true, want false", score)
		}
		if got := tr.ClampWeight("p"); !almostEqual(got, 0.3) {
			t.Fatalf("ClampWeight() = %v, want 0.3", got)
		}
	})

	t.Run("healthy score is returned unchanged", func(t *testing.T) {
		t.Parallel()
		tr := NewTracker()
		record(t, tr, "p", 3, 2, 500*time.Millisecond)
		if got, want := tr.Score("p"), 0.8; !almostEqual(got, want) {
			t.Fatalf("Score() = %v, want %v", got, want)
		}
		if got, want := tr.ClampWeight("p"), 0.8; !almostEqual(got, want) {
			t.Fatalf("ClampWeight() = %v, want %v", got, want)
		}
	})
}

func TestTrackerSnapshotRestoreRoundTrip(t *testing.T) {
	t.Parallel()
	tr := NewTracker()
	record(t, tr, "tavily", 3, 2, 500*time.Millisecond)
	record(t, tr, "exa", 0, 5, 600*time.Millisecond)
	scoreTavily := tr.Score("tavily")
	scoreExa := tr.Score("exa")

	snap := tr.Snapshot()
	if len(snap) != 2 {
		t.Fatalf("Snapshot() len = %d, want 2", len(snap))
	}
	tavilyEntry := snap["tavily"]
	if tavilyEntry.Successes != 3 || tavilyEntry.Failures != 2 ||
		!almostEqual(tavilyEntry.TotalLatencyMS, 2500) || tavilyEntry.LastUpdated.IsZero() {
		t.Fatalf("tavily snapshot = %+v, want 3 successes, 2 failures, 2500ms", tavilyEntry)
	}
	exaEntry := snap["exa"]
	if exaEntry.Successes != 0 || exaEntry.Failures != 5 ||
		!almostEqual(exaEntry.TotalLatencyMS, 3000) || exaEntry.LastUpdated.IsZero() {
		t.Fatalf("exa snapshot = %+v, want 0 successes, 5 failures, 3000ms", exaEntry)
	}

	// Snapshot is a copy: mutating it must not change the tracker.
	snap["tavily"] = TrackerEntry{Successes: 100}
	if got := tr.Score("tavily"); !almostEqual(got, scoreTavily) {
		t.Fatalf("Score(tavily) after mutating snapshot = %v, want %v", got, scoreTavily)
	}

	restored := NewTracker()
	restored.Record("stale", false, 5*time.Second)
	if len(restored.Snapshot()) != 1 {
		t.Fatalf("restored setup Snapshot() len = %d, want 1", len(restored.Snapshot()))
	}
	restored.Restore(tr.Snapshot())
	if got := len(restored.Snapshot()); got != 2 {
		t.Fatalf("Snapshot() after Restore len = %d, want 2 (replaces existing stats)", got)
	}
	if _, ok := restored.Snapshot()["stale"]; ok {
		t.Fatal("Restore() kept pre-existing stale provider stats")
	}
	if got := restored.Score("tavily"); !almostEqual(got, scoreTavily) {
		t.Fatalf("restored Score(tavily) = %v, want %v", got, scoreTavily)
	}
	if got := restored.Score("exa"); !almostEqual(got, scoreExa) {
		t.Fatalf("restored Score(exa) = %v, want %v", got, scoreExa)
	}
	if got := restored.Score("unknown"); got != 1 {
		t.Fatalf("restored Score(unknown) = %v, want 1", got)
	}
}

func TestTrackerSnapshotPreservesRollingWindow(t *testing.T) {
	t.Parallel()
	tr := NewTracker()
	record(t, tr, "p", 100, 0, 500*time.Millisecond)
	snap := tr.Snapshot()
	if entry := snap["p"]; entry.Successes != 100 || entry.Failures != 0 {
		t.Fatalf("snapshot at 100 samples = %+v, want 100 successes", entry)
	}
	restored := NewTracker()
	restored.Restore(snap)

	// Both trackers should halve the restored 100-sample window on the next
	// sample and add the new failure: 50 successes / 51 total.
	tr.Record("p", false, 500*time.Millisecond)
	restored.Record("p", false, 500*time.Millisecond)
	want := 0.5*(50.0/51.0) + 0.3 + 0.2
	if got := tr.Score("p"); !almostEqual(got, want) {
		t.Fatalf("original Score() = %v, want %v", got, want)
	}
	if got := restored.Score("p"); !almostEqual(got, want) {
		t.Fatalf("restored Score() = %v, want %v", got, want)
	}
	entry := restored.Snapshot()["p"]
	if entry.Successes != 50 || entry.Failures != 1 || !almostEqual(entry.TotalLatencyMS, 25500) {
		t.Fatalf("restored snapshot after rolling window = %+v, want 50 successes, 1 failure, 25500ms", entry)
	}
}

func TestTrackerRestoreEmptySnapshotClears(t *testing.T) {
	t.Parallel()
	tr := NewTracker()
	record(t, tr, "p", 0, 5, 5*time.Second)
	if tr.Score("p") != 0 {
		t.Fatalf("Score(p) = %v, want 0 before restore", tr.Score("p"))
	}
	tr.Restore(nil)
	if snap := tr.Snapshot(); len(snap) != 0 {
		t.Fatalf("Snapshot() after Restore(nil) = %+v, want empty", snap)
	}
	if got := tr.Score("p"); got != 1 {
		t.Fatalf("Score(p) after Restore(nil) = %v, want cold-start 1", got)
	}
	record(t, tr, "q", 5, 0, 500*time.Millisecond)
	tr.Restore(map[string]TrackerEntry{})
	if snap := tr.Snapshot(); len(snap) != 0 {
		t.Fatalf("Snapshot() after Restore(empty) = %+v, want empty", snap)
	}
}

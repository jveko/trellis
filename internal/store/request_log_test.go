package store_test

import (
	"database/sql"
	"fmt"
	"math"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jveko/trellis/internal/store"
)

func TestInsertRequestLogsEmpty(t *testing.T) {
	t.Parallel()
	st := openMemory(t)
	if err := st.InsertRequestLogs(nil); err != nil {
		t.Fatalf("InsertRequestLogs(nil) error = %v", err)
	}
	if err := st.InsertRequestLogs([]store.RequestLogEntry{}); err != nil {
		t.Fatalf("InsertRequestLogs(empty) error = %v", err)
	}
	stats, err := st.RequestStats(time.Time{})
	if err != nil {
		t.Fatalf("RequestStats() error = %v", err)
	}
	if len(stats) != 0 {
		t.Fatalf("RequestStats() on empty log = %+v, want empty", stats)
	}
}

func TestPruneRequestLogsRetentionAndMaxRows(t *testing.T) {
	t.Parallel()

	insert := func(t *testing.T, st *store.Store, paths []string, ts time.Time) {
		t.Helper()
		entries := make([]store.RequestLogEntry, len(paths))
		for i, path := range paths {
			entries[i] = store.RequestLogEntry{
				Timestamp: ts,
				Path:      path,
				Status:    200,
				LatencyMS: 10,
				BytesOut:  1,
				CostUSD:   0.001,
			}
		}
		if err := st.InsertRequestLogs(entries); err != nil {
			t.Fatalf("InsertRequestLogs() error = %v", err)
		}
	}

	t.Run("retention deletes only old rows", func(t *testing.T) {
		t.Parallel()
		st := openMemory(t)
		old := time.Now().Add(-72 * time.Hour).UTC()
		recent := time.Now().UTC()
		insert(t, st, []string{"/old1", "/old2"}, old)
		insert(t, st, []string{"/new1", "/new2"}, recent)

		deleted, err := st.PruneRequestLogs(24*time.Hour, 0)
		if err != nil {
			t.Fatalf("PruneRequestLogs() error = %v", err)
		}
		if deleted != 2 {
			t.Fatalf("PruneRequestLogs() deleted = %d, want 2", deleted)
		}
		stats, err := st.RequestStats(time.Time{})
		if err != nil {
			t.Fatalf("RequestStats() error = %v", err)
		}
		all, ok := statFor(stats, "all", "*")
		if !ok || all.Requests != 2 {
			t.Fatalf("all stats = (%+v, %v), want 2 requests", all, ok)
		}
		if _, ok := statFor(stats, "path", "/old1"); ok {
			t.Fatal("old path /old1 survived retention prune")
		}
		for _, path := range []string{"/new1", "/new2"} {
			if _, ok := statFor(stats, "path", path); !ok {
				t.Fatalf("recent path %q missing after retention prune", path)
			}
		}
		deleted, err = st.PruneRequestLogs(24*time.Hour, 0)
		if err != nil || deleted != 0 {
			t.Fatalf("second PruneRequestLogs() = (%d, %v), want (0, nil)", deleted, err)
		}
	})

	t.Run("maxRows keeps newest rows by id", func(t *testing.T) {
		t.Parallel()
		st := openMemory(t)
		recent := time.Now().UTC()
		insert(t, st, []string{"/p1", "/p2", "/p3", "/p4", "/p5"}, recent)

		deleted, err := st.PruneRequestLogs(0, 3)
		if err != nil {
			t.Fatalf("PruneRequestLogs() error = %v", err)
		}
		if deleted != 2 {
			t.Fatalf("PruneRequestLogs() deleted = %d, want 2", deleted)
		}
		stats, err := st.RequestStats(time.Time{})
		if err != nil {
			t.Fatalf("RequestStats() error = %v", err)
		}
		all, ok := statFor(stats, "all", "*")
		if !ok || all.Requests != 3 {
			t.Fatalf("all stats = (%+v, %v), want 3 requests", all, ok)
		}
		for _, path := range []string{"/p1", "/p2"} {
			if _, ok := statFor(stats, "path", path); ok {
				t.Fatalf("oldest path %q survived maxRows prune", path)
			}
		}
		for _, path := range []string{"/p3", "/p4", "/p5"} {
			if _, ok := statFor(stats, "path", path); !ok {
				t.Fatalf("newest path %q missing after maxRows prune", path)
			}
		}
		deleted, err = st.PruneRequestLogs(0, 10)
		if err != nil || deleted != 0 {
			t.Fatalf("PruneRequestLogs(cap above count) = (%d, %v), want (0, nil)", deleted, err)
		}
	})

	t.Run("combined retention then maxRows", func(t *testing.T) {
		t.Parallel()
		st := openMemory(t)
		old := time.Now().Add(-72 * time.Hour).UTC()
		recent := time.Now().UTC()
		insert(t, st, []string{"/old1", "/old2"}, old)
		insert(t, st, []string{"/r1", "/r2", "/r3"}, recent)

		deleted, err := st.PruneRequestLogs(24*time.Hour, 2)
		if err != nil {
			t.Fatalf("PruneRequestLogs() error = %v", err)
		}
		if deleted != 3 {
			t.Fatalf("PruneRequestLogs() deleted = %d, want 3 (2 old + 1 over cap)", deleted)
		}
		stats, err := st.RequestStats(time.Time{})
		if err != nil {
			t.Fatalf("RequestStats() error = %v", err)
		}
		for _, path := range []string{"/old1", "/old2", "/r1"} {
			if _, ok := statFor(stats, "path", path); ok {
				t.Fatalf("pruned path %q still present", path)
			}
		}
		for _, path := range []string{"/r2", "/r3"} {
			if _, ok := statFor(stats, "path", path); !ok {
				t.Fatalf("kept path %q missing", path)
			}
		}
	})

	t.Run("non-positive values disable pruning", func(t *testing.T) {
		t.Parallel()
		st := openMemory(t)
		old := time.Now().Add(-72 * time.Hour).UTC()
		insert(t, st, []string{"/old", "/recent"}, old)
		for _, tc := range []struct {
			retention time.Duration
			maxRows   int
		}{
			{retention: 0, maxRows: 0},
			{retention: -time.Hour, maxRows: -5},
			{retention: 0, maxRows: -1},
			{retention: -time.Minute, maxRows: 0},
		} {
			deleted, err := st.PruneRequestLogs(tc.retention, tc.maxRows)
			if err != nil {
				t.Fatalf("PruneRequestLogs(%v, %d) error = %v", tc.retention, tc.maxRows, err)
			}
			if deleted != 0 {
				t.Fatalf("PruneRequestLogs(%v, %d) deleted = %d, want 0", tc.retention, tc.maxRows, deleted)
			}
		}
		stats, err := st.RequestStats(time.Time{})
		if err != nil {
			t.Fatalf("RequestStats() error = %v", err)
		}
		all, ok := statFor(stats, "all", "*")
		if !ok || all.Requests != 2 {
			t.Fatalf("all stats = (%+v, %v), want 2 rows untouched", all, ok)
		}
	})
}

func statFor(stats []store.RequestStat, dimension, name string) (store.RequestStat, bool) {
	for _, stat := range stats {
		if stat.Dimension == dimension && stat.Name == name {
			return stat, true
		}
	}
	return store.RequestStat{}, false
}

func costAlmostEqual(got, want float64) bool {
	return math.Abs(got-want) <= 1e-9
}

func TestRequestStatsDimensionsAndSince(t *testing.T) {
	t.Parallel()
	st := openMemory(t)
	base := time.Unix(1_800_000_000, 0).UTC()
	old := base.Add(-time.Hour)
	entries := []store.RequestLogEntry{
		{
			Timestamp: old, RequestID: "old", Path: "/old", Tool: "oldtool", ProviderUsed: "brave",
			Status: 500, LatencyMS: 9999, BytesOut: 999, CostUSD: 9, Error: "old failure",
		},
		{
			Timestamp: base, RequestID: "r1", Path: "/v1/search", Tool: "search", ProviderUsed: "tavily",
			Status: 200, LatencyMS: 100, BytesOut: 10, CostUSD: 0.01,
		},
		{
			Timestamp: base.Add(time.Second), RequestID: "r2", Path: "/v1/search", Tool: "search", ProviderUsed: "tavily",
			Status: 500, LatencyMS: 300, BytesOut: 20, CostUSD: 0.02, Error: "upstream failed",
		},
		{
			Timestamp: base.Add(2 * time.Second), RequestID: "r3", Path: "/v1/research", Tool: "research", ProviderUsed: "xai",
			Status: 200, LatencyMS: 500, BytesOut: 30, CostUSD: 0.03, Error: "partial warning",
		},
		{
			Timestamp: base.Add(3 * time.Second), RequestID: "r4", Path: "/v1/health", Tool: "", ProviderUsed: "",
			Status: 200, LatencyMS: 700, BytesOut: 40, CostUSD: 0, Error: "",
		},
	}
	if err := st.InsertRequestLogs(entries); err != nil {
		t.Fatalf("InsertRequestLogs() error = %v", err)
	}

	stats, err := st.RequestStats(base)
	if err != nil {
		t.Fatalf("RequestStats(since) error = %v", err)
	}
	if len(stats) != 9 {
		t.Fatalf("RequestStats() len = %d, want 9: %+v", len(stats), stats)
	}
	for i := 1; i < len(stats); i++ {
		prev, cur := stats[i-1], stats[i]
		if prev.Dimension > cur.Dimension || (prev.Dimension == cur.Dimension && prev.Name >= cur.Name) {
			t.Fatalf("stats not sorted at %d: (%s, %s) before (%s, %s)",
				i, prev.Dimension, prev.Name, cur.Dimension, cur.Name)
		}
	}

	want := []store.RequestStat{
		{Dimension: "all", Name: "*", Requests: 4, Errors: 2, AvgLatencyMS: 400, P95LatencyMS: 700, TotalCostUSD: 0.06, TotalBytes: 100},
		{Dimension: "path", Name: "/v1/health", Requests: 1, Errors: 0, AvgLatencyMS: 700, P95LatencyMS: 700, TotalCostUSD: 0, TotalBytes: 40},
		{Dimension: "path", Name: "/v1/research", Requests: 1, Errors: 1, AvgLatencyMS: 500, P95LatencyMS: 500, TotalCostUSD: 0.03, TotalBytes: 30},
		{Dimension: "path", Name: "/v1/search", Requests: 2, Errors: 1, AvgLatencyMS: 200, P95LatencyMS: 300, TotalCostUSD: 0.03, TotalBytes: 30},
		{Dimension: "provider", Name: "none", Requests: 1, Errors: 0, AvgLatencyMS: 700, P95LatencyMS: 700, TotalCostUSD: 0, TotalBytes: 40},
		{Dimension: "provider", Name: "tavily", Requests: 2, Errors: 1, AvgLatencyMS: 200, P95LatencyMS: 300, TotalCostUSD: 0.03, TotalBytes: 30},
		{Dimension: "provider", Name: "xai", Requests: 1, Errors: 1, AvgLatencyMS: 500, P95LatencyMS: 500, TotalCostUSD: 0.03, TotalBytes: 30},
		{Dimension: "tool", Name: "research", Requests: 1, Errors: 1, AvgLatencyMS: 500, P95LatencyMS: 500, TotalCostUSD: 0.03, TotalBytes: 30},
		{Dimension: "tool", Name: "search", Requests: 2, Errors: 1, AvgLatencyMS: 200, P95LatencyMS: 300, TotalCostUSD: 0.03, TotalBytes: 30},
	}
	for _, wantStat := range want {
		got, ok := statFor(stats, wantStat.Dimension, wantStat.Name)
		if !ok {
			t.Fatalf("stat (%s, %s) missing from %+v", wantStat.Dimension, wantStat.Name, stats)
		}
		if got.Requests != wantStat.Requests || got.Errors != wantStat.Errors ||
			!costAlmostEqual(got.AvgLatencyMS, wantStat.AvgLatencyMS) ||
			!costAlmostEqual(got.P95LatencyMS, wantStat.P95LatencyMS) ||
			!costAlmostEqual(got.TotalCostUSD, wantStat.TotalCostUSD) ||
			got.TotalBytes != wantStat.TotalBytes {
			t.Fatalf("stat (%s, %s) = %+v, want %+v", wantStat.Dimension, wantStat.Name, got, wantStat)
		}
	}
	if _, ok := statFor(stats, "tool", ""); ok {
		t.Fatal("empty tool produced a tool dimension stat")
	}
	if _, ok := statFor(stats, "path", "/old"); ok {
		t.Fatal("row older than since appeared in stats")
	}
	if _, ok := statFor(stats, "provider", "brave"); ok {
		t.Fatal("old row provider appeared in stats")
	}

	allStats, err := st.RequestStats(time.Time{})
	if err != nil {
		t.Fatalf("RequestStats(zero) error = %v", err)
	}
	all, ok := statFor(allStats, "all", "*")
	if !ok || all.Requests != 5 || all.Errors != 3 || all.TotalBytes != 1099 {
		t.Fatalf("all stats without since = (%+v, %v), want 5 requests/3 errors/1099 bytes", all, ok)
	}
	if _, ok := statFor(allStats, "path", "/old"); !ok {
		t.Fatal("old row missing from stats with zero since")
	}

	future, err := st.RequestStats(base.Add(2 * time.Hour))
	if err != nil {
		t.Fatalf("RequestStats(future) error = %v", err)
	}
	if len(future) != 0 {
		t.Fatalf("RequestStats(future) = %+v, want empty", future)
	}
}

func TestRequestStatsP95Latency(t *testing.T) {
	t.Parallel()
	st := openMemory(t)
	entries := make([]store.RequestLogEntry, 0, 20)
	for i := range 20 {
		// Insert out of order so the accumulator must sort before picking P95.
		latency := float64((i*7)%20 + 1)
		entries = append(entries, store.RequestLogEntry{
			Timestamp:    time.UnixMilli(1_800_000_000_000 + int64(i)).UTC(),
			Path:         "/v1/search",
			Tool:         "search",
			ProviderUsed: "tavily",
			Status:       200,
			LatencyMS:    latency,
		})
	}
	if err := st.InsertRequestLogs(entries); err != nil {
		t.Fatalf("InsertRequestLogs() error = %v", err)
	}
	stats, err := st.RequestStats(time.Time{})
	if err != nil {
		t.Fatalf("RequestStats() error = %v", err)
	}
	all, ok := statFor(stats, "all", "*")
	if !ok {
		t.Fatal("all stat missing")
	}
	if all.Requests != 20 || all.Errors != 0 {
		t.Fatalf("all requests=%d errors=%d, want 20 and 0", all.Requests, all.Errors)
	}
	if !costAlmostEqual(all.AvgLatencyMS, 10.5) {
		t.Fatalf("AvgLatencyMS = %v, want 10.5", all.AvgLatencyMS)
	}
	// ceil(0.95*20)=19 -> 19th smallest latency in 1..20 is 19 (max is 20).
	if !costAlmostEqual(all.P95LatencyMS, 19) {
		t.Fatalf("P95LatencyMS = %v, want 19", all.P95LatencyMS)
	}
}

func TestInsertRequestLogsConcurrent(t *testing.T) {
	t.Parallel()
	st := openMemory(t)
	const (
		workers   = 8
		batchSize = 5
	)
	ts := time.Now().UTC()
	var (
		wg    sync.WaitGroup
		mu    sync.Mutex
		perrs []string
	)
	for w := range workers {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			entries := make([]store.RequestLogEntry, batchSize)
			for i := range batchSize {
				entries[i] = store.RequestLogEntry{
					Timestamp:    ts,
					RequestID:    fmt.Sprintf("w%d-%d", w, i),
					Path:         "/v1/search",
					Tool:         "search",
					ProviderUsed: "tavily",
					Status:       200,
					LatencyMS:    10,
					BytesOut:     1,
				}
			}
			if err := st.InsertRequestLogs(entries); err != nil {
				mu.Lock()
				perrs = append(perrs, fmt.Sprintf("worker %d: %v", w, err))
				mu.Unlock()
			}
		}(w)
	}
	wg.Wait()
	if len(perrs) > 0 {
		t.Fatalf("concurrent InsertRequestLogs failed:\n%s", strings.Join(perrs, "\n"))
	}
	stats, err := st.RequestStats(time.Time{})
	if err != nil {
		t.Fatalf("RequestStats() error = %v", err)
	}
	all, ok := statFor(stats, "all", "*")
	if !ok || all.Requests != workers*batchSize {
		t.Fatalf("all stats = (%+v, %v), want %d requests", all, ok, workers*batchSize)
	}
}

func TestRequestLogV3MigrationAndErrorQueries(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "v2.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	ddl := []string{
		`CREATE TABLE schema_migrations (
			version INTEGER PRIMARY KEY,
			applied_at INTEGER NOT NULL
		)`,
		`INSERT INTO schema_migrations (version, applied_at) VALUES (2, 1)`,
		`CREATE TABLE api_tokens (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			token TEXT NOT NULL UNIQUE,
			name TEXT NOT NULL,
			active INTEGER NOT NULL DEFAULT 1,
			rpm_limit INTEGER NOT NULL DEFAULT 0,
			daily_limit INTEGER NOT NULL DEFAULT 0,
			created_at INTEGER NOT NULL,
			updated_at INTEGER NOT NULL,
			last_used_at INTEGER NOT NULL DEFAULT 0
		)`,
		`CREATE TABLE provider_state (
			provider TEXT PRIMARY KEY,
			health_json TEXT NOT NULL,
			breaker_json TEXT NOT NULL,
			updated_at INTEGER NOT NULL
		)`,
		`CREATE TABLE request_log (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			ts INTEGER NOT NULL,
			request_id TEXT NOT NULL DEFAULT '',
			token_id INTEGER NOT NULL DEFAULT 0,
			method TEXT NOT NULL DEFAULT '',
			path TEXT NOT NULL DEFAULT '',
			tool TEXT NOT NULL DEFAULT '',
			provider_used TEXT NOT NULL DEFAULT '',
			status INTEGER NOT NULL DEFAULT 0,
			latency_ms REAL NOT NULL DEFAULT 0,
			bytes_out INTEGER NOT NULL DEFAULT 0,
			cost_usd REAL NOT NULL DEFAULT 0,
			error TEXT NOT NULL DEFAULT ''
		)`,
		`INSERT INTO request_log (ts, request_id, method, path, status, error)
			VALUES (1000, 'legacy-req', 'GET', '/v1/search', 200, '')`,
	}
	for _, stmt := range ddl {
		if _, err := db.Exec(stmt); err != nil {
			_ = db.Close()
			t.Fatalf("setup v2 schema: %v", err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatalf("db.Close: %v", err)
	}

	st, err := store.Open(path)
	if err != nil {
		t.Fatalf("store.Open(v2 db): %v", err)
	}
	defer func() {
		if err := st.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	}()

	const details = "tavily=rate_limited(status=429,retry_after=11s); firecrawl=timeout"
	if err := st.InsertRequestLogs([]store.RequestLogEntry{{
		Timestamp:            time.Now().UTC(),
		RequestID:            "err-req-1",
		Method:               "POST",
		Path:                 "/v1/search",
		Status:               502,
		ErrorCode:            "provider_error",
		RateLimited:          true,
		RetryAfterSeconds:    11,
		ProviderErrors:       2,
		ProviderErrorDetails: details,
	}}); err != nil {
		t.Fatalf("InsertRequestLogs after migration: %v", err)
	}
	verifyDB, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("sql.Open verify: %v", err)
	}
	defer func() { _ = verifyDB.Close() }()
	var requestID, errorCode, providerDetails string
	var rateLimited, retryAfter, providerErrors int
	if err := verifyDB.QueryRow(`SELECT request_id, error_code, rate_limited, retry_after_seconds, provider_errors, provider_error_details
		FROM request_log WHERE request_id = 'err-req-1'`).
		Scan(&requestID, &errorCode, &rateLimited, &retryAfter, &providerErrors, &providerDetails); err != nil {
		t.Fatalf("query migrated row: %v", err)
	}
	if requestID != "err-req-1" || errorCode != "provider_error" || rateLimited != 1 || retryAfter != 11 ||
		providerErrors != 2 || providerDetails != details {
		t.Errorf("persisted error row = request_id:%q error_code:%q rate_limited:%d retry_after:%d provider_errors:%d details:%q",
			requestID, errorCode, rateLimited, retryAfter, providerErrors, providerDetails)
	}
	var legacyCount int
	if err := verifyDB.QueryRow(`SELECT COUNT(*) FROM request_log WHERE request_id = 'legacy-req'`).Scan(&legacyCount); err != nil || legacyCount != 1 {
		t.Errorf("legacy row count = (%d, %v), want 1", legacyCount, err)
	}

	breakdown, err := st.RequestLogErrorBreakdown(time.Hour)
	if err != nil {
		t.Fatalf("RequestLogErrorBreakdown: %v", err)
	}
	if len(breakdown) != 1 || breakdown["provider_error"] != 1 {
		t.Errorf("breakdown = %+v, want provider_error=1", breakdown)
	}
	if n, err := st.RequestLogRateLimitedCount(time.Hour); err != nil || n != 1 {
		t.Errorf("RequestLogRateLimitedCount = (%d, %v), want (1, nil)", n, err)
	}
	if n, err := st.RequestLogProviderErrorCount(time.Hour); err != nil || n != 2 {
		t.Errorf("RequestLogProviderErrorCount = (%d, %v), want (2, nil)", n, err)
	}
	oldBreakdown, err := st.RequestLogErrorBreakdown(-time.Second)
	if err != nil || len(oldBreakdown) != 1 {
		t.Errorf("non-positive since breakdown = (%+v, %v), want all rows", oldBreakdown, err)
	}
}

func TestRequestLogV4MigrationPreservesRowsAndAddsDetails(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "v3.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	ddl := []string{
		`CREATE TABLE schema_migrations (
			version INTEGER PRIMARY KEY,
			applied_at INTEGER NOT NULL
		)`,
		`INSERT INTO schema_migrations (version, applied_at) VALUES (1, 1)`,
		`INSERT INTO schema_migrations (version, applied_at) VALUES (2, 1)`,
		`INSERT INTO schema_migrations (version, applied_at) VALUES (3, 1)`,
		`CREATE TABLE api_tokens (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			token TEXT NOT NULL UNIQUE,
			name TEXT NOT NULL,
			active INTEGER NOT NULL DEFAULT 1,
			rpm_limit INTEGER NOT NULL DEFAULT 0,
			daily_limit INTEGER NOT NULL DEFAULT 0,
			created_at INTEGER NOT NULL,
			updated_at INTEGER NOT NULL,
			last_used_at INTEGER NOT NULL DEFAULT 0
		)`,
		`CREATE TABLE request_log (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			ts INTEGER NOT NULL,
			request_id TEXT NOT NULL DEFAULT '',
			token_id INTEGER NOT NULL DEFAULT 0,
			method TEXT NOT NULL DEFAULT '',
			path TEXT NOT NULL DEFAULT '',
			tool TEXT NOT NULL DEFAULT '',
			provider_used TEXT NOT NULL DEFAULT '',
			status INTEGER NOT NULL DEFAULT 0,
			latency_ms REAL NOT NULL DEFAULT 0,
			bytes_out INTEGER NOT NULL DEFAULT 0,
			cost_usd REAL NOT NULL DEFAULT 0,
			error TEXT NOT NULL DEFAULT '',
			error_code TEXT NOT NULL DEFAULT '',
			rate_limited INTEGER NOT NULL DEFAULT 0,
			retry_after_seconds INTEGER NOT NULL DEFAULT 0,
			provider_errors INTEGER NOT NULL DEFAULT 0
		)`,
		`INSERT INTO request_log (ts, request_id, method, path, status, error, error_code, rate_limited, retry_after_seconds, provider_errors)
			VALUES (1800000000000, 'v3-req', 'POST', '/v1/search', 429, 'rate limited', 'rate_limited', 1, 9, 2)`,
	}
	for _, stmt := range ddl {
		if _, err := db.Exec(stmt); err != nil {
			_ = db.Close()
			t.Fatalf("setup v3 schema: %v", err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatalf("db.Close: %v", err)
	}

	st, err := store.Open(path)
	if err != nil {
		t.Fatalf("store.Open(v3 db): %v", err)
	}
	defer func() {
		if err := st.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	}()

	verifyDB, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("sql.Open verify: %v", err)
	}
	defer func() { _ = verifyDB.Close() }()
	exists, err := requestLogColumnExistsForTest(verifyDB, "provider_error_details")
	if err != nil {
		t.Fatalf("inspect provider_error_details column: %v", err)
	}
	if !exists {
		t.Fatal("request_log missing provider_error_details column after v4 migration")
	}
	var maxVersion int
	if err := verifyDB.QueryRow(`SELECT MAX(version) FROM schema_migrations`).Scan(&maxVersion); err != nil {
		t.Fatalf("query max schema version: %v", err)
	}
	if maxVersion != 5 {
		t.Errorf("max schema version = %d, want 5", maxVersion)
	}
	var requestID, errorMsg, errorCode, details string
	var rateLimited, retryAfter, providerErrors int
	if err := verifyDB.QueryRow(`SELECT request_id, error, error_code, rate_limited, retry_after_seconds,
		provider_errors, provider_error_details FROM request_log WHERE request_id = 'v3-req'`).
		Scan(&requestID, &errorMsg, &errorCode, &rateLimited, &retryAfter, &providerErrors, &details); err != nil {
		t.Fatalf("query migrated legacy row: %v", err)
	}
	if requestID != "v3-req" || errorMsg != "rate limited" || errorCode != "rate_limited" ||
		rateLimited != 1 || retryAfter != 9 || providerErrors != 2 || details != "" {
		t.Errorf("migrated row = id:%q error:%q code:%q rate_limited:%d retry_after:%d provider_errors:%d details:%q",
			requestID, errorMsg, errorCode, rateLimited, retryAfter, providerErrors, details)
	}

	const wantDetails = "tavily=rate_limited(status=429,retry_after=9s)"
	if err := st.InsertRequestLogs([]store.RequestLogEntry{{
		Timestamp:            time.UnixMilli(1800000001000).UTC(),
		RequestID:            "v4-req",
		Method:               "POST",
		Path:                 "/v1/search",
		ProviderUsed:         "blended(tavily+firecrawl)",
		Status:               502,
		Error:                "all search providers failed",
		ErrorCode:            "provider_error",
		ProviderErrors:       1,
		ProviderErrorDetails: wantDetails,
	}}); err != nil {
		t.Fatalf("InsertRequestLogs after v4 migration: %v", err)
	}
	rows, err := st.RequestLogs(store.RequestLogFilter{Provider: "tavily", Limit: 10})
	if err != nil {
		t.Fatalf("RequestLogs: %v", err)
	}
	if len(rows) != 1 || rows[0].RequestID != "v4-req" || rows[0].ProviderErrorDetails != wantDetails {
		t.Fatalf("RequestLogs after v4 migration = %+v, want v4-req with details %q", rows, wantDetails)
	}
}

func requestLogColumnExistsForTest(db *sql.DB, column string) (bool, error) {
	rows, err := db.Query(`PRAGMA table_info(request_log)`)
	if err != nil {
		return false, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var (
			cid    int
			name   string
			typ    string
			notNil int
			dflt   sql.NullString
			pk     int
		)
		if err := rows.Scan(&cid, &name, &typ, &notNil, &dflt, &pk); err != nil {
			return false, err
		}
		if name == column {
			return true, nil
		}
	}
	return false, rows.Err()
}

func TestRequestLogsOrderingAndLimit(t *testing.T) {
	t.Parallel()
	st := openMemory(t)
	base := time.UnixMilli(1_800_000_000_000).UTC()
	entries := make([]store.RequestLogEntry, 25)
	for i := range entries {
		entries[i] = store.RequestLogEntry{
			Timestamp: base.Add(time.Duration(i) * time.Second),
			RequestID: fmt.Sprintf("req-%02d", i),
			Path:      "/v1/search",
			Status:    200,
		}
	}
	if err := st.InsertRequestLogs(entries); err != nil {
		t.Fatalf("InsertRequestLogs: %v", err)
	}

	got, err := st.RequestLogs(store.RequestLogFilter{})
	if err != nil {
		t.Fatalf("RequestLogs(default limit): %v", err)
	}
	if got == nil {
		t.Fatal("RequestLogs() returned nil slice")
	}
	if len(got) != 20 {
		t.Fatalf("RequestLogs(default limit) len = %d, want 20", len(got))
	}
	for i, want := range []int{24, 23, 22, 21, 20, 19, 18, 17, 16, 15, 14, 13, 12, 11, 10, 9, 8, 7, 6, 5} {
		if got[i].RequestID != fmt.Sprintf("req-%02d", want) {
			t.Fatalf("row %d request_id = %q, want req-%02d", i, got[i].RequestID, want)
		}
	}

	limited, err := st.RequestLogs(store.RequestLogFilter{Limit: 3})
	if err != nil {
		t.Fatalf("RequestLogs(limit=3): %v", err)
	}
	if len(limited) != 3 {
		t.Fatalf("RequestLogs(limit=3) len = %d, want 3", len(limited))
	}
	for i, want := range []int{24, 23, 22} {
		if limited[i].RequestID != fmt.Sprintf("req-%02d", want) {
			t.Fatalf("limited row %d request_id = %q, want req-%02d", i, limited[i].RequestID, want)
		}
	}

	all, err := st.RequestLogs(store.RequestLogFilter{Limit: 100})
	if err != nil {
		t.Fatalf("RequestLogs(limit=100): %v", err)
	}
	if len(all) != 25 || all[0].RequestID != "req-24" || all[24].RequestID != "req-00" {
		t.Fatalf("RequestLogs(limit=100) = len %d first %q last %q", len(all), all[0].RequestID, all[len(all)-1].RequestID)
	}
}

func TestRequestLogsFiltersAndRoundTrip(t *testing.T) {
	t.Parallel()
	st := openMemory(t)
	base := time.Unix(1_800_000_000, 0).UTC()
	entries := []store.RequestLogEntry{
		{
			Timestamp: base, RequestID: "ok-search", TokenID: 7, Method: "POST", Path: "/v1/search",
			Tool: "search", ProviderUsed: "blended(tavily+firecrawl)", Status: 200,
			LatencyMS: 12.5, BytesOut: 100, CostUSD: 0.015,
		},
		{
			Timestamp: base.Add(time.Second), RequestID: "status-500", Method: "POST", Path: "/v1/search",
			Tool: "search", ProviderUsed: "tavily", Status: 500, Error: "internal server error",
			ErrorCode: "internal_error",
		},
		{
			Timestamp: base.Add(2 * time.Second), RequestID: "error-message-only", Method: "POST", Path: "/v1/research",
			Tool: "research", ProviderUsed: "exa", Status: 200, Error: "partial warning",
		},
		{
			Timestamp: base.Add(3 * time.Second), RequestID: "error-code-only", Method: "POST", Path: "/v1/extract",
			Tool: "extract", ProviderUsed: "native", Status: 200, ErrorCode: "timeout",
		},
		{
			Timestamp: base.Add(4 * time.Second), RequestID: "partial-provider", Method: "POST", Path: "/v1/search",
			Tool: "search", ProviderUsed: "blended(tavily+exa)", Status: 200, ProviderErrors: 2,
			ProviderErrorDetails: "tavily=timeout; exa=rate_limited(status=429,retry_after=5s)",
		},
		{
			Timestamp: base.Add(5 * time.Second), RequestID: "full-fields", TokenID: 42, Method: "PUT",
			Path: "/v1/extract", Tool: "extract", ProviderUsed: "blended(tavily+firecrawl)", Status: 502,
			LatencyMS: 250.75, BytesOut: 2048, CostUSD: 0.05,
			Error: "extraction failed for all requested URLs", ErrorCode: "provider_error",
			RateLimited: true, RetryAfterSeconds: 27, ProviderErrors: 3,
			ProviderErrorDetails: "tavily=rate_limited(status=429,retry_after=27s); firecrawl=timeout",
		},
		{
			Timestamp: base.Add(6 * time.Second), RequestID: "ok-health", Method: "GET", Path: "/v1/health",
			Status: 200,
		},
		{
			Timestamp: base.Add(7 * time.Second), RequestID: "not-found", Method: "GET", Path: "/v1/unknown",
			Status: 404, Error: "not found", ErrorCode: "not_found",
		},
	}
	if err := st.InsertRequestLogs(entries); err != nil {
		t.Fatalf("InsertRequestLogs: %v", err)
	}
	ids := func(rows []store.RequestLogEntry) []string {
		out := make([]string, len(rows))
		for i, row := range rows {
			out[i] = row.RequestID
		}
		return out
	}
	query := func(filter store.RequestLogFilter) []store.RequestLogEntry {
		t.Helper()
		if filter.Limit == 0 {
			filter.Limit = 100
		}
		rows, err := st.RequestLogs(filter)
		if err != nil {
			t.Fatalf("RequestLogs(%+v): %v", filter, err)
		}
		if rows == nil {
			t.Fatalf("RequestLogs(%+v) returned nil slice", filter)
		}
		return rows
	}
	assertIDs := func(name string, got []store.RequestLogEntry, want ...string) {
		t.Helper()
		gotIDs := ids(got)
		if strings.Join(gotIDs, ",") != strings.Join(want, ",") {
			t.Errorf("%s request IDs = %v, want %v", name, gotIDs, want)
		}
	}

	assertIDs("FailedOnly", query(store.RequestLogFilter{FailedOnly: true}),
		"not-found", "full-fields", "partial-provider", "error-code-only", "error-message-only", "status-500")
	assertIDs("Since", query(store.RequestLogFilter{Since: base.Add(4 * time.Second)}),
		"not-found", "ok-health", "full-fields", "partial-provider")
	assertIDs("ErrorCode exact", query(store.RequestLogFilter{ErrorCode: "provider_error"}), "full-fields")
	assertIDs("ErrorCode substring excluded", query(store.RequestLogFilter{ErrorCode: "provider"}), []string{}...)
	assertIDs("Path exact", query(store.RequestLogFilter{Path: "/v1/search"}),
		"partial-provider", "status-500", "ok-search")
	assertIDs("Path substring excluded", query(store.RequestLogFilter{Path: "/v1/sea"}), []string{}...)
	assertIDs("Tool exact", query(store.RequestLogFilter{Tool: "extract"}), "full-fields", "error-code-only")
	assertIDs("Tool substring excluded", query(store.RequestLogFilter{Tool: "ext"}), []string{}...)
	assertIDs("Provider substring matches blended", query(store.RequestLogFilter{Provider: "tavily"}),
		"full-fields", "partial-provider", "status-500", "ok-search")
	assertIDs("Provider substring firecrawl", query(store.RequestLogFilter{Provider: "firecrawl"}),
		"full-fields", "ok-search")
	assertIDs("status range", query(store.RequestLogFilter{MinStatus: 400, MaxStatus: 500}),
		"not-found", "status-500")
	assertIDs("max status", query(store.RequestLogFilter{MaxStatus: 300}),
		"ok-health", "partial-provider", "error-code-only", "error-message-only", "ok-search")
	assertIDs("min status", query(store.RequestLogFilter{MinStatus: 500}), "full-fields", "status-500")
	assertIDs("no matches", query(store.RequestLogFilter{ErrorCode: "does_not_exist"}))

	rows := query(store.RequestLogFilter{ErrorCode: "provider_error"})
	if len(rows) != 1 {
		t.Fatalf("full fields query len = %d, want 1", len(rows))
	}
	got := rows[0]
	if got.ID <= 0 || !got.Timestamp.Equal(base.Add(5*time.Second)) || got.RequestID != "full-fields" ||
		got.TokenID != 42 || got.Method != "PUT" || got.Path != "/v1/extract" || got.Tool != "extract" ||
		got.ProviderUsed != "blended(tavily+firecrawl)" || got.Status != 502 ||
		!costAlmostEqual(got.LatencyMS, 250.75) || got.BytesOut != 2048 ||
		!costAlmostEqual(got.CostUSD, 0.05) || got.Error != "extraction failed for all requested URLs" ||
		got.ErrorCode != "provider_error" || !got.RateLimited || got.RetryAfterSeconds != 27 ||
		got.ProviderErrors != 3 ||
		got.ProviderErrorDetails != "tavily=rate_limited(status=429,retry_after=27s); firecrawl=timeout" {
		t.Errorf("round-trip full-fields = %+v", got)
	}
	empty := query(store.RequestLogFilter{ErrorCode: "does_not_exist"})
	if empty == nil || len(empty) != 0 {
		t.Errorf("no-match rows = %#v, want non-nil empty slice", empty)
	}
}

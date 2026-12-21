package telemetry_test

import (
	"database/sql"
	"fmt"
	"io"
	"log/slog"
	"math"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jveko/trellis/internal/store"
	"github.com/jveko/trellis/internal/telemetry"
	_ "modernc.org/sqlite"
)

func costAlmostEqual(got, want float64) bool {
	return math.Abs(got-want) <= 1e-12
}

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func openTempStore(t *testing.T) (string, *store.Store) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "telemetry.db")
	st, err := store.Open(path)
	if err != nil {
		t.Fatalf("store.Open(%q) error = %v", path, err)
	}
	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Errorf("store.Close() error = %v", err)
		}
	})
	return path, st
}

func TestEstimateCost(t *testing.T) {
	t.Parallel()
	costs := map[string]float64{
		"tavily":    0.01,
		"firecrawl": 0.005,
		"exa":       0.004,
		"parallel":  0.003,
		"you":       0.02,
	}
	tests := []struct {
		name string
		used string
		want float64
	}{
		{name: "single", used: "tavily", want: 0.01},
		{name: "single trimmed and case insensitive", used: "  TAVILY  ", want: 0.01},
		{name: "blended two", used: "blended(tavily+you)", want: 0.03},
		{name: "blended three", used: "blended(tavily+firecrawl+exa)", want: 0.019},
		{name: "blended comma separated", used: "blended(tavily, exa)", want: 0.014},
		{name: "verify", used: "verify(tavily+firecrawl+exa)", want: 0.019},
		{name: "max", used: "max(tavily+you+parallel)", want: 0.033},
		{name: "hybrid word contributes nothing", used: "hybrid", want: 0},
		{name: "native plus firecrawl", used: "native+firecrawl", want: 0.005},
		{name: "plus joined", used: "tavily+you", want: 0.03},
		{name: "dedupe repeated provider", used: "blended(tavily+tavily+you)", want: 0.03},
		{name: "hybrid overlap only counts providers", used: "hybrid+tavily", want: 0.01},
		{name: "skips native error timeout", used: "blended(native+error+timeout+tavily)", want: 0.01},
		{name: "unknown provider", used: "unknown", want: 0},
		{name: "unknown composite", used: "blended(unknown+other)", want: 0},
		{name: "native only", used: "native", want: 0},
		{name: "empty", used: "", want: 0},
		{name: "whitespace", used: "   ", want: 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := telemetry.EstimateCost(tc.used, costs); !costAlmostEqual(got, tc.want) {
				t.Fatalf("EstimateCost(%q) = %v, want %v", tc.used, got, tc.want)
			}
		})
	}
	if got := telemetry.EstimateCost("tavily", nil); got != 0 {
		t.Fatalf("EstimateCost with nil costs = %v, want 0", got)
	}
	if got := telemetry.EstimateCost("tavily", map[string]float64{}); got != 0 {
		t.Fatalf("EstimateCost with empty costs = %v, want 0", got)
	}
}

func TestLoggerCloseFlushesAndPersistsEventsInOrder(t *testing.T) {
	t.Parallel()
	path, st := openTempStore(t)
	logger := telemetry.NewLogger(st, time.Hour, discardLogger())
	t.Cleanup(func() { _ = logger.Close() })

	const total = 150 // crosses the 128-event batch boundary
	base := time.UnixMilli(1_800_000_000_000).UTC()
	events := make([]telemetry.Event, total)
	for i := range total {
		status := 200
		errMsg := ""
		if i%3 == 0 {
			status = 500
			errMsg = fmt.Sprintf("err-%d", i)
		}
		tool := fmt.Sprintf("tool-%d", i%2)
		if i%4 == 0 {
			tool = ""
		}
		providerUsed := "tavily"
		if i%5 == 0 {
			providerUsed = ""
		}
		method := "GET"
		if i%2 == 1 {
			method = "POST"
		}
		events[i] = telemetry.Event{
			Timestamp:    base.Add(time.Duration(i) * time.Millisecond),
			RequestID:    fmt.Sprintf("req-%03d", i),
			TokenID:      int64(i + 1),
			Method:       method,
			Path:         fmt.Sprintf("/v1/path/%d", i%3),
			Tool:         tool,
			ProviderUsed: providerUsed,
			Status:       status,
			LatencyMS:    float64(100 + i),
			BytesOut:     1000 + i,
			CostUSD:      0.001 * float64(i),
			Error:        errMsg,
		}
		logger.Enqueue(events[i])
	}
	if err := logger.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}

	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("sql.Open() error = %v", err)
	}
	defer func() { _ = db.Close() }()
	rows, err := db.Query(`SELECT ts, request_id, token_id, method, path, tool, provider_used,
		status, latency_ms, bytes_out, cost_usd, error FROM request_log ORDER BY id`)
	if err != nil {
		t.Fatalf("query request_log: %v", err)
	}
	defer func() { _ = rows.Close() }()

	count := 0
	for rows.Next() {
		var (
			ts                                            int64
			requestID, method, path, tool, provider, errs string
			tokenID, status, bytesOut                     int
			latency, cost                                 float64
		)
		if err := rows.Scan(&ts, &requestID, &tokenID, &method, &path, &tool, &provider,
			&status, &latency, &bytesOut, &cost, &errs); err != nil {
			t.Fatalf("scan row %d: %v", count, err)
		}
		if count >= total {
			t.Fatalf("unexpected extra row %d: %s", count, requestID)
		}
		want := events[count]
		if ts != want.Timestamp.UnixMilli() {
			t.Fatalf("row %d ts = %d, want %d", count, ts, want.Timestamp.UnixMilli())
		}
		if requestID != want.RequestID || int64(tokenID) != want.TokenID || method != want.Method ||
			path != want.Path || tool != want.Tool || provider != want.ProviderUsed ||
			status != want.Status || !costAlmostEqual(latency, want.LatencyMS) ||
			bytesOut != want.BytesOut || !costAlmostEqual(cost, want.CostUSD) || errs != want.Error {
			t.Fatalf("row %d = {id:%s token:%d method:%s path:%s tool:%s provider:%s status:%d latency:%v bytes:%d cost:%v err:%q}, want %+v",
				count, requestID, tokenID, method, path, tool, provider, status, latency, bytesOut, cost, errs, want)
		}
		count++
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate request_log: %v", err)
	}
	if count != total {
		t.Fatalf("persisted rows = %d, want %d", count, total)
	}
}

func TestLoggerFillsZeroTimestamp(t *testing.T) {
	t.Parallel()
	path, st := openTempStore(t)
	logger := telemetry.NewLogger(st, time.Hour, discardLogger())
	t.Cleanup(func() { _ = logger.Close() })
	before := time.Now().Add(-time.Second).UnixMilli()
	logger.Enqueue(telemetry.Event{
		RequestID: "zero-ts",
		Path:      "/v1/search",
		Tool:      "search",
		Status:    200,
	})
	if err := logger.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	after := time.Now().Add(time.Second).UnixMilli()

	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("sql.Open() error = %v", err)
	}
	defer func() { _ = db.Close() }()
	var ts int64
	if err := db.QueryRow(`SELECT ts FROM request_log WHERE request_id = 'zero-ts'`).Scan(&ts); err != nil {
		t.Fatalf("query zero-ts row: %v", err)
	}
	if ts < before || ts > after {
		t.Fatalf("persisted ts = %d, want current time in [%d, %d]", ts, before, after)
	}
}

func TestLoggerFlushesOnInterval(t *testing.T) {
	t.Parallel()
	_, st := openTempStore(t)
	logger := telemetry.NewLogger(st, 5*time.Millisecond, discardLogger())
	t.Cleanup(func() { _ = logger.Close() })
	logger.Enqueue(telemetry.Event{
		Timestamp: time.UnixMilli(1_800_000_000_000).UTC(),
		RequestID: "interval",
		Path:      "/v1/interval",
		Status:    200,
		LatencyMS: 12,
	})

	deadline := time.After(3 * time.Second)
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for {
		stats, err := st.RequestStats(time.Time{})
		if err != nil {
			t.Fatalf("RequestStats() error = %v", err)
		}
		if len(stats) > 0 {
			var found bool
			for _, stat := range stats {
				if stat.Dimension == "all" && stat.Name == "*" {
					found = true
					if stat.Requests != 1 {
						t.Fatalf("all requests = %d, want 1", stat.Requests)
					}
				}
			}
			if !found {
				t.Fatalf("stats missing all dimension: %+v", stats)
			}
			break
		}
		select {
		case <-ticker.C:
		case <-deadline:
			t.Fatalf("timed out waiting for interval flush; stats = %+v", stats)
		}
	}
	if err := logger.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
}

func TestLoggerEnqueueAfterCloseIsSafeAndDropped(t *testing.T) {
	t.Parallel()
	_, st := openTempStore(t)
	logger := telemetry.NewLogger(st, time.Hour, discardLogger())
	if err := logger.Close(); err != nil {
		t.Fatalf("first Close() error = %v", err)
	}
	logger.Enqueue(telemetry.Event{
		Timestamp: time.UnixMilli(1_800_000_000_000).UTC(),
		RequestID: "after-close",
		Path:      "/v1/search",
		Status:    200,
	})
	logger.Enqueue(telemetry.Event{RequestID: "after-close-2", Path: "/v1/search", Status: 200})
	if err := logger.Close(); err != nil {
		t.Fatalf("second Close() error = %v, want nil", err)
	}
	stats, err := st.RequestStats(time.Time{})
	if err != nil {
		t.Fatalf("RequestStats() error = %v", err)
	}
	if len(stats) != 0 {
		t.Fatalf("RequestStats() after closed enqueue = %+v, want empty", stats)
	}
}

func TestLoggerCloseReturnsFlushError(t *testing.T) {
	t.Parallel()
	_, st := openTempStore(t)
	logger := telemetry.NewLogger(st, time.Hour, discardLogger())
	logger.Enqueue(telemetry.Event{
		Timestamp: time.UnixMilli(1_800_000_000_000).UTC(),
		RequestID: "flush-fail",
		Path:      "/v1/search",
		Status:    200,
	})
	if err := st.Close(); err != nil {
		t.Fatalf("store.Close() error = %v", err)
	}
	err := logger.Close()
	if err == nil {
		t.Fatal("Close() error = nil, want flush error after store closed")
	}
	if !strings.Contains(err.Error(), "request log") && !strings.Contains(err.Error(), "sql") {
		t.Fatalf("Close() error = %v, want wrapped flush error", err)
	}
}

func TestLoggerPersistsErrorObservabilityFields(t *testing.T) {
	t.Parallel()
	path, st := openTempStore(t)
	logger := telemetry.NewLogger(st, time.Hour, discardLogger())
	logger.Enqueue(telemetry.Event{
		Timestamp:         time.Now().UTC(),
		RequestID:         "obs-req",
		Method:            "POST",
		Path:              "/v1/search",
		Status:            502,
		Error:             "provider_error",
		ErrorCode:         "provider_error",
		RateLimited:       true,
		RetryAfterSeconds: 13,
		ProviderErrors:    2,
	})
	if err := logger.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	defer func() { _ = db.Close() }()
	var errorCode string
	var rateLimited, retryAfter, providerErrors int
	if err := db.QueryRow(`SELECT error_code, rate_limited, retry_after_seconds, provider_errors
		FROM request_log WHERE request_id = 'obs-req'`).Scan(&errorCode, &rateLimited, &retryAfter, &providerErrors); err != nil {
		t.Fatalf("query request_log: %v", err)
	}
	if errorCode != "provider_error" || rateLimited != 1 || retryAfter != 13 || providerErrors != 2 {
		t.Errorf("persisted observability fields = code:%q rate_limited:%d retry_after:%d provider_errors:%d",
			errorCode, rateLimited, retryAfter, providerErrors)
	}
}

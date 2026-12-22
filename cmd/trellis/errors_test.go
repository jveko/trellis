package main

import (
	"encoding/json"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jveko/trellis/internal/store"
)

func TestParseStatusFilter(t *testing.T) {
	tests := []struct {
		name     string
		raw      string
		wantMin  int
		wantMax  int
		wantErr  bool
		wantText string
	}{
		{name: "empty", raw: "", wantMin: 0, wantMax: 0},
		{name: "blank", raw: "   ", wantMin: 0, wantMax: 0},
		{name: "exact", raw: "404", wantMin: 404, wantMax: 404},
		{name: "exact trimmed", raw: " 502 ", wantMin: 502, wantMax: 502},
		{name: "4xx class", raw: "4xx", wantMin: 400, wantMax: 499},
		{name: "5xx class uppercase", raw: "5XX", wantMin: 500, wantMax: 599},
		{name: "3xx class", raw: "3xx", wantMin: 300, wantMax: 399},
		{name: "letters", raw: "abc", wantErr: true, wantText: "invalid status"},
		{name: "too short", raw: "99", wantErr: true, wantText: "invalid status"},
		{name: "below range", raw: "099", wantErr: true, wantText: "invalid status"},
		{name: "above range", raw: "600", wantErr: true, wantText: "invalid status"},
		{name: "bad class prefix", raw: "0xx", wantErr: true, wantText: "invalid status"},
		{name: "partial class", raw: "20x", wantErr: true, wantText: "invalid status"},
		{name: "non-digit exact", raw: "4x4", wantErr: true, wantText: "invalid status"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			minStatus, maxStatus, err := parseStatusFilter(tc.raw)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("parseStatusFilter(%q) error = nil, want error", tc.raw)
				}
				if !strings.Contains(err.Error(), tc.wantText) {
					t.Errorf("parseStatusFilter(%q) error = %q, want substring %q", tc.raw, err, tc.wantText)
				}
				return
			}
			if err != nil {
				t.Fatalf("parseStatusFilter(%q) error = %v", tc.raw, err)
			}
			if minStatus != tc.wantMin || maxStatus != tc.wantMax {
				t.Errorf("parseStatusFilter(%q) = (%d, %d), want (%d, %d)",
					tc.raw, minStatus, maxStatus, tc.wantMin, tc.wantMax)
			}
		})
	}
}

func TestRunErrorsValidation(t *testing.T) {
	cases := []struct {
		name    string
		args    []string
		wantErr string
	}{
		{name: "zero since", args: []string{"-since", "0s"}, wantErr: "since must be greater than zero"},
		{name: "negative since", args: []string{"-since", "-1h"}, wantErr: "since must be greater than zero"},
		{name: "zero limit", args: []string{"-limit", "0"}, wantErr: "limit must be between 1 and 1000"},
		{name: "limit over max", args: []string{"-limit", "1001"}, wantErr: "limit must be between 1 and 1000"},
		{name: "invalid status text", args: []string{"-status", "abc"}, wantErr: "invalid status"},
		{name: "invalid status range", args: []string{"-status", "600"}, wantErr: "invalid status"},
		{name: "invalid status class", args: []string{"-status", "0xx"}, wantErr: "invalid status"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dbPath := filepath.Join(t.TempDir(), "trellis.db")
			err := runErrors(dbPath, tc.args)
			if err == nil {
				t.Fatalf("runErrors(%v) error = nil, want error", tc.args)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("runErrors(%v) error = %q, want substring %q", tc.args, err, tc.wantErr)
			}
		})
	}
}

func seedErrorsCLIRequestLogs(t *testing.T, path string) {
	t.Helper()
	now := time.Now().UTC()
	entries := []store.RequestLogEntry{
		{
			Timestamp: now.Add(-3 * time.Hour), RequestID: "req-3h", Method: "POST", Path: "/v1/search", Tool: "search",
			ProviderUsed: "tavily", Status: 429, LatencyMS: 55, Error: "Error [rate_limited]: slow down",
			ErrorCode: "rate_limited", RateLimited: true, RetryAfterSeconds: 5,
		},
		{
			Timestamp: now, RequestID: "req-success", Method: "POST", Path: "/v1/search", Tool: "search",
			ProviderUsed: "tavily", Status: 200, LatencyMS: 10, BytesOut: 100, CostUSD: 0.01,
		},
		{
			Timestamp: now, RequestID: "req-partial", Method: "POST", Path: "/v1/search", Tool: "search",
			ProviderUsed: "blended(tavily+firecrawl)", Status: 200, LatencyMS: 42.5, BytesOut: 200, CostUSD: 0.02,
			ProviderErrors: 1, ProviderErrorDetails: "tavily=rate_limited(status=429,retry_after=7s)",
		},
		{
			Timestamp: now, RequestID: "req-400", Method: "POST", Path: "/v1/search", Tool: "search",
			Status: 400, LatencyMS: 25.25, Error: "Error [invalid_request]: bad query", ErrorCode: "invalid_request",
		},
		{
			Timestamp: now, RequestID: "req-502", Method: "MCP", Path: "/mcp", Tool: "search",
			ProviderUsed: "tavily+firecrawl", Status: 502, LatencyMS: 123.4, BytesOut: 300, CostUSD: 0.03,
			Error: "Error [provider_error]: all search providers failed", ErrorCode: "provider_error",
			ProviderErrors: 2, ProviderErrorDetails: "tavily=upstream_unavailable(status=500); firecrawl=timeout",
			RateLimited: true, RetryAfterSeconds: 12,
		},
		{
			Timestamp: now, RequestID: "req-research", Method: "MCP", Path: "/mcp", Tool: "research",
			Status: 503, LatencyMS: 88, Error: "Error [no_providers]: no research providers configured",
			ErrorCode: "no_providers",
		},
		{
			Timestamp: now.Add(-48 * time.Hour), RequestID: "req-old", Method: "POST", Path: "/v1/search", Tool: "search",
			Status: 500, LatencyMS: 999, Error: "internal boom", ErrorCode: "internal_error",
		},
	}
	st, err := store.Open(path)
	if err != nil {
		t.Fatalf("store.Open(%q): %v", path, err)
	}
	if err := st.InsertRequestLogs(entries); err != nil {
		_ = st.Close()
		t.Fatalf("InsertRequestLogs: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("store.Close: %v", err)
	}
}

func assertLineWith(t *testing.T, output, prefix, value string) {
	t.Helper()
	for _, line := range strings.Split(output, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, prefix) && strings.Contains(trimmed, value) {
			return
		}
	}
	t.Errorf("output missing line prefix %q with value %q:\n%s", prefix, value, output)
}

func TestRunErrorsTextOutput(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "trellis.db")
	seedErrorsCLIRequestLogs(t, dbPath)

	out, err := captureStdout(t, func() error { return runErrors(dbPath, nil) })
	if err != nil {
		t.Fatalf("runErrors() error = %v", err)
	}
	if !strings.Contains(out, "Recent request errors (last 24h0m0s)") {
		t.Errorf("output missing header:\n%s", out)
	}
	for _, id := range []string{"req-research", "req-502", "req-400", "req-partial", "req-3h"} {
		idx := strings.Index(out, id)
		if idx < 0 {
			t.Errorf("output missing request id %q:\n%s", id, out)
		}
	}
	if strings.Index(out, "req-research") > strings.Index(out, "req-502") ||
		strings.Index(out, "req-502") > strings.Index(out, "req-400") ||
		strings.Index(out, "req-400") > strings.Index(out, "req-partial") ||
		strings.Index(out, "req-partial") > strings.Index(out, "req-3h") {
		t.Errorf("errors not ordered newest first:\n%s", out)
	}
	for _, excluded := range []string{"req-success", "req-old"} {
		if strings.Contains(out, excluded) {
			t.Errorf("output unexpectedly contains %q:\n%s", excluded, out)
		}
	}
	assertLineWith(t, out, "time:", "T")
	assertLineWith(t, out, "request_id:", "req-502")
	assertLineWith(t, out, "method:", "MCP")
	assertLineWith(t, out, "path:", "/mcp")
	assertLineWith(t, out, "tool:", "research")
	assertLineWith(t, out, "status:", "502")
	assertLineWith(t, out, "error_code:", "provider_error")
	assertLineWith(t, out, "provider_used:", "tavily+firecrawl")
	assertLineWith(t, out, "latency_ms:", "123.4")
	assertLineWith(t, out, "provider_errors:", "2")
	assertLineWith(t, out, "error:", "Error [provider_error]: all search providers failed")
	assertLineWith(t, out, "providers:", "tavily=upstream_unavailable(status=500); firecrawl=timeout")
	assertLineWith(t, out, "providers:", "tavily=rate_limited(status=429,retry_after=7s)")
}

func TestRunErrorsEmptyState(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "trellis.db")

	out, err := captureStdout(t, func() error { return runErrors(dbPath, []string{"-since", "1h"}) })
	if err != nil {
		t.Fatalf("runErrors() error = %v", err)
	}
	if !strings.Contains(out, "Recent request errors (last 1h0m0s)") ||
		!strings.Contains(out, "No failed requests found in the last 1h0m0s.") {
		t.Errorf("empty state output = %q", out)
	}

	jsonOut, err := captureStdout(t, func() error { return runErrors(dbPath, []string{"-json"}) })
	if err != nil {
		t.Fatalf("runErrors(-json) error = %v", err)
	}
	if strings.TrimSpace(jsonOut) != "[]" {
		t.Errorf("empty JSON output = %q, want []", jsonOut)
	}
}

func TestRunErrorsJSONOutput(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "trellis.db")
	seedErrorsCLIRequestLogs(t, dbPath)

	out, err := captureStdout(t, func() error { return runErrors(dbPath, []string{"-json"}) })
	if err != nil {
		t.Fatalf("runErrors(-json) error = %v", err)
	}
	for _, key := range []string{`"provider_error_details":`, `"error_code":`, `"provider_used":`, `"request_id":`} {
		if !strings.Contains(out, key) {
			t.Errorf("JSON output missing snake_case key %s:\n%s", key, out)
		}
	}
	for _, bad := range []string{`"ProviderErrorDetails"`, `"ErrorCode"`, `"ProviderUsed"`} {
		if strings.Contains(out, bad) {
			t.Errorf("JSON output contains non-snake_case key %s:\n%s", bad, out)
		}
	}
	var rows []store.RequestLogEntry
	if err := json.Unmarshal([]byte(out), &rows); err != nil {
		t.Fatalf("unmarshal JSON output: %v\n%s", err, out)
	}
	wantIDs := []string{"req-research", "req-502", "req-400", "req-partial", "req-3h"}
	gotIDs := make([]string, len(rows))
	for i := range rows {
		gotIDs[i] = rows[i].RequestID
	}
	if !reflect.DeepEqual(gotIDs, wantIDs) {
		t.Fatalf("JSON row ids = %v, want %v", gotIDs, wantIDs)
	}
	byID := make(map[string]store.RequestLogEntry, len(rows))
	for _, row := range rows {
		byID[row.RequestID] = row
	}
	d := byID["req-502"]
	if d.Tool != "search" || d.Method != "MCP" || d.Path != "/mcp" || d.Status != 502 ||
		d.ErrorCode != "provider_error" || d.ProviderErrors != 2 ||
		d.ProviderErrorDetails != "tavily=upstream_unavailable(status=500); firecrawl=timeout" ||
		d.ProviderUsed != "tavily+firecrawl" || !d.RateLimited || d.RetryAfterSeconds != 12 ||
		d.LatencyMS != 123.4 || d.Error != "Error [provider_error]: all search providers failed" {
		t.Errorf("req-502 row = %+v", d)
	}
	b := byID["req-partial"]
	if b.Status != 200 || b.Error != "" || b.ErrorCode != "" || b.ProviderErrors != 1 ||
		b.ProviderErrorDetails != "tavily=rate_limited(status=429,retry_after=7s)" ||
		b.ProviderUsed != "blended(tavily+firecrawl)" || b.Tool != "search" || b.Path != "/v1/search" {
		t.Errorf("req-partial row = %+v", b)
	}
	if b.Timestamp.IsZero() || d.Timestamp.IsZero() {
		t.Errorf("timestamps missing: partial=%v error=%v", b.Timestamp, d.Timestamp)
	}
}

func TestRunErrorsFilters(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "trellis.db")
	seedErrorsCLIRequestLogs(t, dbPath)

	cases := []struct {
		name    string
		args    []string
		wantIDs []string
	}{
		{name: "status exact", args: []string{"-status", "502"}, wantIDs: []string{"req-502"}},
		{name: "status 4xx class", args: []string{"-status", "4xx"}, wantIDs: []string{"req-400", "req-3h"}},
		{name: "status 5xx class", args: []string{"-status", "5XX"}, wantIDs: []string{"req-research", "req-502"}},
		{name: "error code", args: []string{"-code", "invalid_request"}, wantIDs: []string{"req-400"}},
		{name: "path", args: []string{"-path", "/v1/search"}, wantIDs: []string{"req-400", "req-partial", "req-3h"}},
		{name: "tool", args: []string{"-tool", "research"}, wantIDs: []string{"req-research"}},
		{name: "provider substring", args: []string{"-provider", "firecrawl"}, wantIDs: []string{"req-502", "req-partial"}},
		{name: "since window", args: []string{"-since", "1h"}, wantIDs: []string{"req-research", "req-502", "req-400", "req-partial"}},
		{name: "limit", args: []string{"-limit", "2"}, wantIDs: []string{"req-research", "req-502"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			args := append(append([]string{}, tc.args...), "-json")
			out, err := captureStdout(t, func() error { return runErrors(dbPath, args) })
			if err != nil {
				t.Fatalf("runErrors(%v) error = %v", args, err)
			}
			var rows []store.RequestLogEntry
			if err := json.Unmarshal([]byte(out), &rows); err != nil {
				t.Fatalf("unmarshal JSON output: %v\n%s", err, out)
			}
			gotIDs := make([]string, len(rows))
			for i := range rows {
				gotIDs[i] = rows[i].RequestID
			}
			if !reflect.DeepEqual(gotIDs, tc.wantIDs) {
				t.Errorf("runErrors(%v) ids = %v, want %v", args, gotIDs, tc.wantIDs)
			}
		})
	}
}

func TestRunErrorsCommandDispatch(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "trellis.db")
	t.Setenv("TRELLIS_DB_PATH", dbPath)
	out, err := captureStdout(t, func() error { return run([]string{"errors", "-json", "-since", "1h"}) })
	if err != nil {
		t.Fatalf("run(errors) error = %v", err)
	}
	if strings.TrimSpace(out) != "[]" {
		t.Errorf("run(errors -json) output = %q, want []", out)
	}
}

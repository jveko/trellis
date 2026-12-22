package store

import (
	"context"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"
)

// RequestLogEntry is one persisted API request log row.
type RequestLogEntry struct {
	ID                   int64     `json:"id"`
	Timestamp            time.Time `json:"timestamp"`
	RequestID            string    `json:"request_id"`
	TokenID              int64     `json:"token_id"`
	Method               string    `json:"method"`
	Path                 string    `json:"path"`
	Tool                 string    `json:"tool"`
	ProviderUsed         string    `json:"provider_used"`
	Status               int       `json:"status"`
	LatencyMS            float64   `json:"latency_ms"`
	BytesOut             int       `json:"bytes_out"`
	CostUSD              float64   `json:"cost_usd"`
	Error                string    `json:"error"`
	ErrorCode            string    `json:"error_code"`
	RateLimited          bool      `json:"rate_limited"`
	RetryAfterSeconds    int       `json:"retry_after_seconds"`
	ProviderErrors       int       `json:"provider_errors"`
	ProviderErrorDetails string    `json:"provider_error_details"`
}

// RequestStat aggregates request log rows for one dimension and value.
type RequestStat struct {
	Dimension    string  `json:"dimension"`
	Name         string  `json:"name"`
	Requests     int64   `json:"requests"`
	Errors       int64   `json:"errors"`
	AvgLatencyMS float64 `json:"avg_latency_ms"`
	P95LatencyMS float64 `json:"p95_latency_ms"`
	TotalCostUSD float64 `json:"total_cost_usd"`
	TotalBytes   int64   `json:"total_bytes"`
}

// InsertRequestLogs inserts a batch of request log rows in one transaction.
func (s *Store) InsertRequestLogs(entries []RequestLogEntry) error {
	if len(entries) == 0 {
		return nil
	}
	tx, err := s.db.BeginTx(context.Background(), nil)
	if err != nil {
		return fmt.Errorf("begin request log insert: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	stmt, err := tx.PrepareContext(context.Background(), `INSERT INTO request_log
		(ts, request_id, token_id, method, path, tool, provider_used, status, latency_ms, bytes_out, cost_usd, error,
		 error_code, rate_limited, retry_after_seconds, provider_errors, provider_error_details)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)
	if err != nil {
		return fmt.Errorf("prepare request log insert: %w", err)
	}
	defer func() { _ = stmt.Close() }()
	for _, entry := range entries {
		rateLimited := 0
		if entry.RateLimited {
			rateLimited = 1
		}
		if _, err := stmt.ExecContext(context.Background(), toMillis(entry.Timestamp), entry.RequestID, entry.TokenID,
			entry.Method, entry.Path, entry.Tool, entry.ProviderUsed, entry.Status, entry.LatencyMS,
			entry.BytesOut, entry.CostUSD, entry.Error, entry.ErrorCode, rateLimited,
			entry.RetryAfterSeconds, entry.ProviderErrors, entry.ProviderErrorDetails); err != nil {
			return fmt.Errorf("insert request log: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit request log insert: %w", err)
	}
	return nil
}

// RequestLogFilter narrows and bounds request log queries. Zero fields do not
// filter; Limit <= 0 defaults to 20 rows.
type RequestLogFilter struct {
	Since      time.Time
	Limit      int
	ErrorCode  string
	Path       string
	Tool       string
	Provider   string
	MinStatus  int
	MaxStatus  int
	FailedOnly bool
}

// RequestLogs returns request log rows matching filter, newest first.
func (s *Store) RequestLogs(filter RequestLogFilter) ([]RequestLogEntry, error) {
	limit := filter.Limit
	if limit <= 0 {
		limit = 20
	}
	where := make([]string, 0, 8)
	args := make([]any, 0, 9)
	if !filter.Since.IsZero() {
		where = append(where, "ts >= ?")
		args = append(args, toMillis(filter.Since))
	}
	if filter.ErrorCode != "" {
		where = append(where, "error_code = ?")
		args = append(args, filter.ErrorCode)
	}
	if filter.Path != "" {
		where = append(where, "path = ?")
		args = append(args, filter.Path)
	}
	if filter.Tool != "" {
		where = append(where, "tool = ?")
		args = append(args, filter.Tool)
	}
	if filter.Provider != "" {
		where = append(where, "instr(provider_used, ?) > 0")
		args = append(args, filter.Provider)
	}
	if filter.MinStatus > 0 {
		where = append(where, "status >= ?")
		args = append(args, filter.MinStatus)
	}
	if filter.MaxStatus > 0 {
		where = append(where, "status <= ?")
		args = append(args, filter.MaxStatus)
	}
	if filter.FailedOnly {
		where = append(where, "(status >= 400 OR error != '' OR error_code != '' OR provider_errors > 0)")
	}
	var query strings.Builder
	query.WriteString(`SELECT id, ts, request_id, token_id, method, path, tool, provider_used, status, latency_ms, bytes_out,
		cost_usd, error, error_code, rate_limited, retry_after_seconds, provider_errors, provider_error_details
		FROM request_log`)
	if len(where) > 0 {
		query.WriteString(" WHERE ")
		query.WriteString(strings.Join(where, " AND "))
	}
	query.WriteString(" ORDER BY id DESC LIMIT ?")
	args = append(args, limit)

	rows, err := s.db.QueryContext(context.Background(), query.String(), args...)
	if err != nil {
		return nil, fmt.Errorf("query request logs: %w", err)
	}
	defer func() { _ = rows.Close() }()

	entries := make([]RequestLogEntry, 0)
	for rows.Next() {
		var (
			entry       RequestLogEntry
			ts          int64
			rateLimited int
		)
		if err := rows.Scan(&entry.ID, &ts, &entry.RequestID, &entry.TokenID, &entry.Method, &entry.Path,
			&entry.Tool, &entry.ProviderUsed, &entry.Status, &entry.LatencyMS, &entry.BytesOut, &entry.CostUSD,
			&entry.Error, &entry.ErrorCode, &rateLimited, &entry.RetryAfterSeconds, &entry.ProviderErrors,
			&entry.ProviderErrorDetails); err != nil {
			return nil, fmt.Errorf("scan request log: %w", err)
		}
		entry.Timestamp = fromMillis(ts)
		entry.RateLimited = rateLimited != 0
		entries = append(entries, entry)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate request logs: %w", err)
	}
	return entries, nil
}

// PruneRequestLogs deletes rows older than retention and then the oldest rows
// beyond maxRows, returning the total number of deleted rows. Non-positive
// retention or maxRows disables the corresponding prune step.
func (s *Store) PruneRequestLogs(retention time.Duration, maxRows int) (int64, error) {
	tx, err := s.db.BeginTx(context.Background(), nil)
	if err != nil {
		return 0, fmt.Errorf("begin request log prune: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	var deleted int64
	if retention > 0 {
		cutoff := toMillis(time.Now().Add(-retention))
		res, err := tx.ExecContext(context.Background(), `DELETE FROM request_log WHERE ts < ?`, cutoff)
		if err != nil {
			return 0, fmt.Errorf("prune request log by age: %w", err)
		}
		if n, err := res.RowsAffected(); err == nil {
			deleted += n
		}
	}
	if maxRows > 0 {
		res, err := tx.ExecContext(context.Background(), `DELETE FROM request_log WHERE id <= (
			SELECT id FROM request_log ORDER BY id DESC LIMIT 1 OFFSET ?
		)`, maxRows)
		if err != nil {
			return 0, fmt.Errorf("prune request log by row cap: %w", err)
		}
		if n, err := res.RowsAffected(); err == nil {
			deleted += n
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("commit request log prune: %w", err)
	}
	return deleted, nil
}

type requestAccumulator struct {
	requests   int64
	errors     int64
	latencies  []float64
	totalCost  float64
	totalBytes int64
}

func (a *requestAccumulator) add(status int, latencyMS float64, bytesOut int, costUSD float64, errMsg string) {
	a.requests++
	if status >= 400 || errMsg != "" {
		a.errors++
	}
	a.latencies = append(a.latencies, latencyMS)
	a.totalCost += costUSD
	a.totalBytes += int64(bytesOut)
}

func (a *requestAccumulator) stat(dimension, name string) RequestStat {
	n := len(a.latencies)
	var avg, p95 float64
	if n > 0 {
		var sum float64
		for _, v := range a.latencies {
			sum += v
		}
		avg = sum / float64(n)
		sort.Float64s(a.latencies)
		idx := int(math.Ceil(0.95*float64(n))) - 1
		if idx < 0 {
			idx = 0
		}
		if idx >= n {
			idx = n - 1
		}
		p95 = a.latencies[idx]
	}
	return RequestStat{
		Dimension:    dimension,
		Name:         name,
		Requests:     a.requests,
		Errors:       a.errors,
		AvgLatencyMS: avg,
		P95LatencyMS: p95,
		TotalCostUSD: a.totalCost,
		TotalBytes:   a.totalBytes,
	}
}

// RequestStats aggregates request log rows with timestamp >= since across the
// "all", "path", "tool", and "provider" dimensions.
func (s *Store) RequestStats(since time.Time) ([]RequestStat, error) {
	rows, err := s.db.QueryContext(context.Background(), `SELECT path, tool, provider_used, status, latency_ms, bytes_out, cost_usd, error
		FROM request_log WHERE ts >= ?`, toMillis(since))
	if err != nil {
		return nil, fmt.Errorf("query request log for stats: %w", err)
	}
	defer func() { _ = rows.Close() }()

	all := &requestAccumulator{}
	paths := make(map[string]*requestAccumulator)
	tools := make(map[string]*requestAccumulator)
	providers := make(map[string]*requestAccumulator)

	for rows.Next() {
		var (
			path, tool, provider, errMsg string
			status                       int
			latency                      float64
			bytesOut                     int
			cost                         float64
		)
		if err := rows.Scan(&path, &tool, &provider, &status, &latency, &bytesOut, &cost, &errMsg); err != nil {
			return nil, fmt.Errorf("scan request log for stats: %w", err)
		}
		all.add(status, latency, bytesOut, cost, errMsg)

		acc := paths[path]
		if acc == nil {
			acc = &requestAccumulator{}
			paths[path] = acc
		}
		acc.add(status, latency, bytesOut, cost, errMsg)

		if tool != "" {
			acc = tools[tool]
			if acc == nil {
				acc = &requestAccumulator{}
				tools[tool] = acc
			}
			acc.add(status, latency, bytesOut, cost, errMsg)
		}

		providerName := provider
		if providerName == "" {
			providerName = "none"
		}
		acc = providers[providerName]
		if acc == nil {
			acc = &requestAccumulator{}
			providers[providerName] = acc
		}
		acc.add(status, latency, bytesOut, cost, errMsg)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate request log for stats: %w", err)
	}

	stats := make([]RequestStat, 0, 1+len(paths)+len(tools)+len(providers))
	if all.requests > 0 {
		stats = append(stats, all.stat("all", "*"))
	}
	for name, acc := range paths {
		stats = append(stats, acc.stat("path", name))
	}
	for name, acc := range tools {
		stats = append(stats, acc.stat("tool", name))
	}
	for name, acc := range providers {
		stats = append(stats, acc.stat("provider", name))
	}
	sort.Slice(stats, func(i, j int) bool {
		if stats[i].Dimension != stats[j].Dimension {
			return stats[i].Dimension < stats[j].Dimension
		}
		return stats[i].Name < stats[j].Name
	})
	return stats, nil
}

// RequestLogErrorBreakdown counts non-empty error codes in request log rows at
// or after now-since. A non-positive since includes all rows.
func (s *Store) RequestLogErrorBreakdown(since time.Duration) (map[string]int64, error) {
	cutoff := int64(0)
	if since > 0 {
		cutoff = toMillis(time.Now().Add(-since))
	}
	rows, err := s.db.QueryContext(context.Background(), `SELECT error_code, COUNT(*)
		FROM request_log WHERE ts >= ? AND error_code != '' GROUP BY error_code ORDER BY error_code`, cutoff)
	if err != nil {
		return nil, fmt.Errorf("query request log error breakdown: %w", err)
	}
	defer func() { _ = rows.Close() }()
	out := make(map[string]int64)
	for rows.Next() {
		var (
			code  string
			count int64
		)
		if err := rows.Scan(&code, &count); err != nil {
			return nil, fmt.Errorf("scan request log error breakdown: %w", err)
		}
		out[code] = count
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate request log error breakdown: %w", err)
	}
	return out, nil
}

// RequestLogRateLimitedCount counts request log rows flagged as rate limited at
// or after now-since. A non-positive since includes all rows.
func (s *Store) RequestLogRateLimitedCount(since time.Duration) (int64, error) {
	cutoff := int64(0)
	if since > 0 {
		cutoff = toMillis(time.Now().Add(-since))
	}
	var count int64
	if err := s.db.QueryRowContext(context.Background(),
		`SELECT COUNT(*) FROM request_log WHERE ts >= ? AND rate_limited != 0`, cutoff).Scan(&count); err != nil {
		return 0, fmt.Errorf("count rate limited request log rows: %w", err)
	}
	return count, nil
}

// RequestLogProviderErrorCount sums provider_errors across rows at or after
// now-since. A non-positive since includes all rows.
func (s *Store) RequestLogProviderErrorCount(since time.Duration) (int64, error) {
	cutoff := int64(0)
	if since > 0 {
		cutoff = toMillis(time.Now().Add(-since))
	}
	var count int64
	if err := s.db.QueryRowContext(context.Background(),
		`SELECT COALESCE(SUM(provider_errors), 0) FROM request_log WHERE ts >= ?`, cutoff).Scan(&count); err != nil {
		return 0, fmt.Errorf("sum provider errors in request log: %w", err)
	}
	return count, nil
}

package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/jveko/trellis/internal/store"
)

func runErrors(dbPath string, args []string) error {
	fs := flag.NewFlagSet("errors", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	since := fs.Duration("since", 24*time.Hour, "time window (e.g. 1h, 24h, 168h)")
	limit := fs.Int("limit", 20, "maximum number of request logs to return (1-1000)")
	status := fs.String("status", "", "filter by status code (e.g. 429) or class (4xx, 5xx)")
	code := fs.String("code", "", "filter by exact error code")
	path := fs.String("path", "", "filter by exact request path")
	tool := fs.String("tool", "", "filter by exact MCP tool name")
	provider := fs.String("provider", "", "filter by provider name substring")
	asJSON := fs.Bool("json", false, "output failed request logs as JSON")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if *since <= 0 {
		return fmt.Errorf("since must be greater than zero")
	}
	if *limit < 1 || *limit > 1000 {
		return fmt.Errorf("limit must be between 1 and 1000")
	}
	minStatus, maxStatus, err := parseStatusFilter(*status)
	if err != nil {
		return err
	}

	st, err := store.Open(dbPath)
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }()

	rows, err := st.RequestLogs(store.RequestLogFilter{
		Since:      time.Now().Add(-*since),
		Limit:      *limit,
		ErrorCode:  *code,
		Path:       *path,
		Tool:       *tool,
		Provider:   *provider,
		MinStatus:  minStatus,
		MaxStatus:  maxStatus,
		FailedOnly: true,
	})
	if err != nil {
		return err
	}
	if rows == nil {
		rows = []store.RequestLogEntry{}
	}
	if *asJSON {
		encoded, err := json.MarshalIndent(rows, "", "  ")
		if err != nil {
			return err
		}
		_, _ = fmt.Fprintln(os.Stdout, string(encoded))
		return nil
	}

	w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	_, _ = fmt.Fprintf(w, "Recent request errors (last %s)\n", since.Round(time.Second))
	if len(rows) == 0 {
		_, _ = fmt.Fprintf(w, "No failed requests found in the last %s.\n", since.Round(time.Second))
		return w.Flush()
	}
	for i, row := range rows {
		if i > 0 {
			_, _ = fmt.Fprintln(w)
		}
		_, _ = fmt.Fprintf(w, "time:\t%s\n", row.Timestamp.UTC().Format(time.RFC3339))
		_, _ = fmt.Fprintf(w, "request_id:\t%s\n", orDash(row.RequestID))
		_, _ = fmt.Fprintf(w, "method:\t%s\n", orDash(row.Method))
		_, _ = fmt.Fprintf(w, "path:\t%s\n", orDash(row.Path))
		if row.Tool != "" {
			_, _ = fmt.Fprintf(w, "tool:\t%s\n", row.Tool)
		}
		_, _ = fmt.Fprintf(w, "status:\t%d\n", row.Status)
		_, _ = fmt.Fprintf(w, "error_code:\t%s\n", orDash(row.ErrorCode))
		_, _ = fmt.Fprintf(w, "provider_used:\t%s\n", orDash(row.ProviderUsed))
		_, _ = fmt.Fprintf(w, "latency_ms:\t%.1f\n", row.LatencyMS)
		_, _ = fmt.Fprintf(w, "provider_errors:\t%d\n", row.ProviderErrors)
		if row.Error != "" {
			_, _ = fmt.Fprintf(w, "  error: %s\n", row.Error)
		}
		if row.ProviderErrorDetails != "" {
			_, _ = fmt.Fprintf(w, "  providers: %s\n", row.ProviderErrorDetails)
		}
	}
	return w.Flush()
}

func parseStatusFilter(raw string) (int, int, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, 0, nil
	}
	if len(s) == 3 && s[0] >= '1' && s[0] <= '5' &&
		(s[1] == 'x' || s[1] == 'X') &&
		(s[2] == 'x' || s[2] == 'X') {
		base := int(s[0]-'0') * 100
		return base, base + 99, nil
	}
	if len(s) == 3 {
		for i := range len(s) {
			if s[i] < '0' || s[i] > '9' {
				return 0, 0, fmt.Errorf("invalid status %q: use 100-599 or a class like 4xx or 5xx", raw)
			}
		}
		code, err := strconv.Atoi(s)
		if err == nil && code >= 100 && code <= 599 {
			return code, code, nil
		}
	}
	return 0, 0, fmt.Errorf("invalid status %q: use 100-599 or a class like 4xx or 5xx", raw)
}

func orDash(value string) string {
	if value == "" {
		return "-"
	}
	return value
}

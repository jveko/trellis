package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"sort"
	"text/tabwriter"
	"time"

	"github.com/jveko/trellis/internal/store"
)

func runStats(dbPath string, args []string) error {
	fs := flag.NewFlagSet("stats", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	since := fs.Duration("since", 24*time.Hour, "time window (e.g. 1h, 24h, 168h)")
	asJSON := fs.Bool("json", false, "output raw stats as JSON")
	breakdown := fs.Bool("breakdown", false, "include error-code, rate-limit, and provider-error breakdown")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if *since <= 0 {
		return fmt.Errorf("since must be greater than zero")
	}
	st, err := store.Open(dbPath)
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }()

	stats, err := st.RequestStats(time.Now().Add(-*since))
	if err != nil {
		return err
	}
	var (
		errorCodes     map[string]int64
		rateLimited    int64
		providerErrors int64
	)
	if *breakdown {
		if errorCodes, err = st.RequestLogErrorBreakdown(*since); err != nil {
			return err
		}
		if rateLimited, err = st.RequestLogRateLimitedCount(*since); err != nil {
			return err
		}
		if providerErrors, err = st.RequestLogProviderErrorCount(*since); err != nil {
			return err
		}
	}
	if *asJSON {
		if *breakdown {
			payload := struct {
				Stats          []store.RequestStat `json:"stats"`
				ErrorCodes     map[string]int64    `json:"error_codes"`
				RateLimited    int64               `json:"rate_limited_requests"`
				ProviderErrors int64               `json:"provider_errors"`
			}{Stats: stats, ErrorCodes: errorCodes, RateLimited: rateLimited, ProviderErrors: providerErrors}
			encoded, err := json.MarshalIndent(payload, "", "  ")
			if err != nil {
				return err
			}
			_, _ = fmt.Fprintln(os.Stdout, string(encoded))
			return nil
		}
		encoded, err := json.MarshalIndent(stats, "", "  ")
		if err != nil {
			return err
		}
		_, _ = fmt.Fprintln(os.Stdout, string(encoded))
		return nil
	}

	w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	_, _ = fmt.Fprintf(w, "Request stats (last %s)\n", since.Round(time.Second))
	_, _ = fmt.Fprintln(w, "DIMENSION\tNAME\tREQUESTS\tERRORS\tAVG_MS\tP95_MS\tCOST_USD\tBYTES")
	for _, s := range stats {
		_, _ = fmt.Fprintf(w, "%s\t%s\t%d\t%d\t%.1f\t%.1f\t%.6f\t%d\n",
			s.Dimension, s.Name, s.Requests, s.Errors, s.AvgLatencyMS, s.P95LatencyMS, s.TotalCostUSD, s.TotalBytes)
	}
	if *breakdown {
		_, _ = fmt.Fprintf(w, "\nRate limited requests: %d\nProvider errors: %d\nError codes:\n", rateLimited, providerErrors)
		names := make([]string, 0, len(errorCodes))
		for name := range errorCodes {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			_, _ = fmt.Fprintf(w, "  %s\t%d\n", name, errorCodes[name])
		}
	}
	return w.Flush()
}

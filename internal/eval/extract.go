package eval

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"
)

// ExtractCase is one URL evaluated against every configured extractor.
type ExtractCase struct {
	ID      string `json:"id"`
	URL     string `json:"url"`
	Stratum string `json:"stratum,omitempty"`
}

// ExtractObservation is one extractor's result for one extract case. Success
// is true only when the extractor returned non-empty content. ErrorCode,
// HTTPStatus, and Retryable carry typed error information for failures.
type ExtractObservation struct {
	CaseID       string    `json:"case_id"`
	Extractor    string    `json:"extractor"`
	URL          string    `json:"url"`
	Success      bool      `json:"success"`
	ContentRunes int       `json:"content_runes"`
	LatencyMS    float64   `json:"latency_ms"`
	Error        string    `json:"error,omitempty"`
	ErrorCode    string    `json:"error_code,omitempty"`
	HTTPStatus   int       `json:"http_status,omitempty"`
	Retryable    bool      `json:"retryable,omitempty"`
	Timestamp    time.Time `json:"timestamp"`
}

// ExtractMetrics aggregates one extractor's results.
type ExtractMetrics struct {
	Requests         int     `json:"requests"`
	Successes        int     `json:"successes"`
	Errors           int     `json:"errors"`
	SuccessRate      float64 `json:"success_rate"`
	MeanContentRunes float64 `json:"mean_content_runes"`
	P50LatencyMS     float64 `json:"p50_latency_ms"`
	P95LatencyMS     float64 `json:"p95_latency_ms"`
}

// ExtractorReport is one extractor's metrics.
type ExtractorReport struct {
	Extractor string `json:"extractor"`
	ExtractMetrics
}

// ExtractorRank is one extractor's ranking row, ordered strongest-first by
// success rate, then content length, then latency. Costs are never used.
type ExtractorRank struct {
	Rank             int     `json:"rank"`
	Extractor        string  `json:"extractor"`
	SuccessRate      float64 `json:"success_rate"`
	MeanContentRunes float64 `json:"mean_content_runes"`
	P50LatencyMS     float64 `json:"p50_latency_ms"`
	P95LatencyMS     float64 `json:"p95_latency_ms"`
	Successes        int     `json:"successes"`
	Requests         int     `json:"requests"`
	Errors           int     `json:"errors"`
}

// ExtractReport is the complete extraction comparison over a URL set.
type ExtractReport struct {
	Cases      int               `json:"cases"`
	Extractors []ExtractorReport `json:"extractors"`
	Ranking    []ExtractorRank   `json:"ranking"`
}

// LoadExtractCases reads JSONL extract cases from r, rejecting blank ids,
// blank URLs, and duplicate ids.
func LoadExtractCases(r io.Reader) ([]ExtractCase, error) {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 64*1024), maxJSONLLineBytes)

	cases := make([]ExtractCase, 0)
	seen := make(map[string]struct{})
	lineNo := 0
	for scanner.Scan() {
		lineNo++
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var c ExtractCase
		if err := json.Unmarshal([]byte(line), &c); err != nil {
			return nil, fmt.Errorf("extract case line %d: %w", lineNo, err)
		}
		if strings.TrimSpace(c.ID) == "" {
			return nil, fmt.Errorf("extract case line %d: id is required", lineNo)
		}
		if strings.TrimSpace(c.URL) == "" {
			return nil, fmt.Errorf("extract case line %d: url is required", lineNo)
		}
		if _, dup := seen[c.ID]; dup {
			return nil, fmt.Errorf("extract case line %d: duplicate id %q", lineNo, c.ID)
		}
		seen[c.ID] = struct{}{}
		cases = append(cases, c)
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("read extract cases: %w", err)
	}
	if len(cases) == 0 {
		return nil, ErrNoCases
	}
	return cases, nil
}

// LoadExtractObservations reads JSONL extraction observations from r,
// validating required fields and rejecting duplicate (case, extractor) pairs.
func LoadExtractObservations(r io.Reader) ([]ExtractObservation, error) {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 64*1024), maxJSONLLineBytes)

	observations := make([]ExtractObservation, 0)
	type key struct {
		caseID    string
		extractor string
	}
	seen := make(map[key]struct{})
	lineNo := 0
	for scanner.Scan() {
		lineNo++
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var obs ExtractObservation
		if err := json.Unmarshal([]byte(line), &obs); err != nil {
			return nil, fmt.Errorf("extract observation line %d: %w", lineNo, err)
		}
		if strings.TrimSpace(obs.CaseID) == "" {
			return nil, fmt.Errorf("extract observation line %d: case_id is required", lineNo)
		}
		extractor := normalizePolicyName(obs.Extractor)
		if extractor == "" {
			return nil, fmt.Errorf("extract observation line %d: extractor is required", lineNo)
		}
		obs.Extractor = extractor
		k := key{caseID: obs.CaseID, extractor: extractor}
		if _, dup := seen[k]; dup {
			return nil, fmt.Errorf("extract observation line %d: duplicate observation for case %q extractor %q", lineNo, obs.CaseID, extractor)
		}
		seen[k] = struct{}{}
		observations = append(observations, obs)
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("read extract observations: %w", err)
	}
	return observations, nil
}

// WriteExtractObservationsJSONL writes one compact JSON observation per line.
func WriteExtractObservationsJSONL(w io.Writer, observations []ExtractObservation) error {
	buffered := bufio.NewWriter(w)
	for _, obs := range observations {
		data, err := json.Marshal(obs)
		if err != nil {
			return fmt.Errorf("encode extract observation %q/%q: %w", obs.CaseID, obs.Extractor, err)
		}
		if _, err := buffered.Write(data); err != nil {
			return err
		}
		if err := buffered.WriteByte('\n'); err != nil {
			return err
		}
	}
	return buffered.Flush()
}

// ComputeExtractReport scores extraction observations against cases. Each
// extractor is evaluated over every case; a missing observation counts as a
// failure with no latency and zero content. MeanContentRunes averages content
// length over successful extractions only. Ranking orders by success rate,
// then mean content runes, then P95 latency, P50 latency, and extractor name;
// costs are never consulted.
func ComputeExtractReport(cases []ExtractCase, observations []ExtractObservation) (*ExtractReport, error) {
	caseIndex := make(map[string]int, len(cases))
	for i := range cases {
		id := cases[i].ID
		if strings.TrimSpace(id) == "" {
			return nil, fmt.Errorf("extract case %d: id is required", i)
		}
		if _, dup := caseIndex[id]; dup {
			return nil, fmt.Errorf("duplicate extract case id %q", id)
		}
		caseIndex[id] = i
	}

	type key struct {
		caseID    string
		extractor string
	}
	byExtractor := make(map[string]map[string]ExtractObservation)
	seen := make(map[key]struct{})
	for i, raw := range observations {
		extractor := normalizePolicyName(raw.Extractor)
		if extractor == "" {
			return nil, fmt.Errorf("extract observation %d: extractor is required", i)
		}
		if strings.TrimSpace(raw.CaseID) == "" {
			return nil, fmt.Errorf("extract observation %d: case_id is required", i)
		}
		if _, ok := caseIndex[raw.CaseID]; !ok {
			return nil, fmt.Errorf("extract observation %d: unknown case_id %q", i, raw.CaseID)
		}
		k := key{caseID: raw.CaseID, extractor: extractor}
		if _, dup := seen[k]; dup {
			return nil, fmt.Errorf("duplicate extract observation for case %q extractor %q", raw.CaseID, extractor)
		}
		seen[k] = struct{}{}
		byCase := byExtractor[extractor]
		if byCase == nil {
			byCase = make(map[string]ExtractObservation)
			byExtractor[extractor] = byCase
		}
		raw.Extractor = extractor
		byCase[raw.CaseID] = raw
	}

	names := make([]string, 0, len(byExtractor))
	for name := range byExtractor {
		names = append(names, name)
	}
	slices.Sort(names)

	report := &ExtractReport{
		Cases:      len(cases),
		Extractors: make([]ExtractorReport, 0, len(names)),
	}
	for _, name := range names {
		byCase := byExtractor[name]
		m := ExtractMetrics{Requests: len(cases)}
		latencies := make([]float64, 0, len(cases))
		contentSum := 0.0
		for i := range cases {
			obs, ok := byCase[cases[i].ID]
			if !ok {
				m.Errors++
				continue
			}
			latencies = append(latencies, obs.LatencyMS)
			if obs.Success {
				m.Successes++
				contentSum += float64(obs.ContentRunes)
			} else {
				m.Errors++
			}
		}
		m.SuccessRate = ratio(m.Successes, len(cases))
		if m.Successes > 0 {
			m.MeanContentRunes = contentSum / float64(m.Successes)
		}
		if len(latencies) > 0 {
			m.P50LatencyMS = Percentile(latencies, 50)
			m.P95LatencyMS = Percentile(latencies, 95)
		}
		report.Extractors = append(report.Extractors, ExtractorReport{Extractor: name, ExtractMetrics: m})
	}
	report.Ranking = RankExtractors(report)
	return report, nil
}

// RankExtractors orders extractors strongest-first by success rate, then mean
// content runes, then lower P95 and P50 latency, then extractor name for
// determinism. Costs are never used.
func RankExtractors(report *ExtractReport) []ExtractorRank {
	if report == nil {
		return nil
	}
	ranks := make([]ExtractorRank, 0, len(report.Extractors))
	for _, er := range report.Extractors {
		ranks = append(ranks, ExtractorRank{
			Extractor:        er.Extractor,
			SuccessRate:      er.SuccessRate,
			MeanContentRunes: er.MeanContentRunes,
			P50LatencyMS:     er.P50LatencyMS,
			P95LatencyMS:     er.P95LatencyMS,
			Successes:        er.Successes,
			Requests:         er.Requests,
			Errors:           er.Errors,
		})
	}
	slices.SortStableFunc(ranks, func(a, b ExtractorRank) int {
		if a.SuccessRate != b.SuccessRate {
			if a.SuccessRate > b.SuccessRate {
				return -1
			}
			return 1
		}
		if a.MeanContentRunes != b.MeanContentRunes {
			if a.MeanContentRunes > b.MeanContentRunes {
				return -1
			}
			return 1
		}
		if a.P95LatencyMS != b.P95LatencyMS {
			if a.P95LatencyMS < b.P95LatencyMS {
				return -1
			}
			return 1
		}
		if a.P50LatencyMS != b.P50LatencyMS {
			if a.P50LatencyMS < b.P50LatencyMS {
				return -1
			}
			return 1
		}
		return strings.Compare(strings.ToLower(a.Extractor), strings.ToLower(b.Extractor))
	})
	for i := range ranks {
		ranks[i].Rank = i + 1
	}
	return ranks
}

// FormatExtractMarkdown renders a deterministic Markdown extraction report
// with an extractor ranking table and a per-extractor metrics table.
func FormatExtractMarkdown(report *ExtractReport) string {
	if report == nil {
		return ""
	}
	var b strings.Builder
	b.WriteString("# Trellis Extract Eval Report\n\n")
	fmt.Fprintf(&b, "Cases: %d\n\n", report.Cases)

	b.WriteString("## Extractor Ranking\n\n")
	b.WriteString("| Rank | Extractor | Success Rate | Mean Content Runes | P50 ms | P95 ms | Successes | Requests | Errors |\n")
	b.WriteString("|---:|---|---:|---:|---:|---:|---:|---:|---:|\n")
	for _, r := range report.Ranking {
		fmt.Fprintf(&b, "| %d | %s | %.4f | %.1f | %.1f | %.1f | %d | %d | %d |\n",
			r.Rank, r.Extractor, r.SuccessRate, r.MeanContentRunes, r.P50LatencyMS, r.P95LatencyMS,
			r.Successes, r.Requests, r.Errors)
	}
	b.WriteString("\n## Extractors\n\n")
	b.WriteString("| Extractor | Requests | Successes | Errors | Success Rate | Mean Content Runes | P50 ms | P95 ms |\n")
	b.WriteString("|---|---:|---:|---:|---:|---:|---:|---:|\n")
	for _, e := range report.Extractors {
		fmt.Fprintf(&b, "| %s | %d | %d | %d | %.4f | %.1f | %.1f | %.1f |\n",
			e.Extractor, e.Requests, e.Successes, e.Errors, e.SuccessRate, e.MeanContentRunes,
			e.P50LatencyMS, e.P95LatencyMS)
	}
	return b.String()
}

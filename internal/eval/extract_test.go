package eval_test

import (
	"bytes"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jveko/trellis/internal/eval"
)

func TestLoadExtractCases(t *testing.T) {
	t.Parallel()
	valid := `{"id":"e1","url":"https://example.com/a","stratum":"docs"}` + "\n\n" +
		`{"id":"e2","url":"https://example.com/b"}` + "\n"
	cases, err := eval.LoadExtractCases(strings.NewReader(valid))
	if err != nil {
		t.Fatalf("LoadExtractCases() error = %v", err)
	}
	if len(cases) != 2 || cases[0].ID != "e1" || cases[0].URL != "https://example.com/a" || cases[0].Stratum != "docs" {
		t.Fatalf("cases = %+v, want e1/e2", cases)
	}

	bad := []struct {
		name     string
		input    string
		wantPart string
	}{
		{name: "no cases", input: "\n \n", wantPart: "no cases found"},
		{name: "blank id", input: `{"id":" ","url":"https://example.com"}` + "\n", wantPart: "id is required"},
		{name: "blank url", input: `{"id":"e1","url":" "}` + "\n", wantPart: "url is required"},
		{name: "duplicate id", input: `{"id":"e1","url":"https://a.test"}` + "\n" + `{"id":"e1","url":"https://b.test"}` + "\n", wantPart: "duplicate id"},
		{name: "malformed", input: "{bad\n", wantPart: "extract case line 1"},
	}
	for _, tc := range bad {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := eval.LoadExtractCases(strings.NewReader(tc.input))
			if err == nil || !strings.Contains(err.Error(), tc.wantPart) {
				t.Fatalf("error = %v, want substring %q", err, tc.wantPart)
			}
		})
	}
}

func TestComputeExtractReportAndRanking(t *testing.T) {
	t.Parallel()
	fixed := time.Date(2025, 1, 2, 3, 4, 5, 0, time.UTC)
	cases := []eval.ExtractCase{
		{ID: "e1", URL: "https://example.com/a", Stratum: "docs"},
		{ID: "e2", URL: "https://example.com/b", Stratum: "docs"},
	}
	observations := []eval.ExtractObservation{
		{CaseID: "e1", Extractor: "alpha", URL: "https://example.com/a", Success: true, ContentRunes: 100, LatencyMS: 10, Timestamp: fixed},
		{CaseID: "e2", Extractor: "alpha", URL: "https://example.com/b", Success: false, LatencyMS: 30, Error: "boom", ErrorCode: "not_found", HTTPStatus: 404, Timestamp: fixed},
		{CaseID: "e1", Extractor: "beta", URL: "https://example.com/a", Success: true, ContentRunes: 50, LatencyMS: 20, Timestamp: fixed},
		{CaseID: "e2", Extractor: "beta", URL: "https://example.com/b", Success: true, ContentRunes: 150, LatencyMS: 40, Timestamp: fixed},
	}
	report, err := eval.ComputeExtractReport(cases, observations)
	if err != nil {
		t.Fatalf("ComputeExtractReport() error = %v", err)
	}
	if report.Cases != 2 || len(report.Extractors) != 2 || len(report.Ranking) != 2 {
		t.Fatalf("report = %+v, want 2 cases and 2 extractors", report)
	}
	byName := make(map[string]eval.ExtractorReport, len(report.Extractors))
	for _, er := range report.Extractors {
		byName[er.Extractor] = er
	}
	alpha := byName["alpha"]
	if alpha.Requests != 2 || alpha.Successes != 1 || alpha.Errors != 1 {
		t.Fatalf("alpha counts = %+v, want 2/1/1", alpha)
	}
	assertNear(t, "alpha success rate", alpha.SuccessRate, 0.5, 1e-12)
	assertNear(t, "alpha mean content", alpha.MeanContentRunes, 100, 1e-12)
	assertNear(t, "alpha p50", alpha.P50LatencyMS, 10, 1e-12)
	assertNear(t, "alpha p95", alpha.P95LatencyMS, 30, 1e-12)

	beta := byName["beta"]
	if beta.Requests != 2 || beta.Successes != 2 || beta.Errors != 0 {
		t.Fatalf("beta counts = %+v, want 2/2/0", beta)
	}
	assertNear(t, "beta success rate", beta.SuccessRate, 1, 1e-12)
	assertNear(t, "beta mean content", beta.MeanContentRunes, 100, 1e-12)

	if report.Ranking[0].Extractor != "beta" || report.Ranking[0].Rank != 1 ||
		report.Ranking[1].Extractor != "alpha" || report.Ranking[1].Rank != 2 {
		t.Fatalf("ranking = %+v, want beta then alpha", report.Ranking)
	}

	md := eval.FormatExtractMarkdown(report)
	if md != eval.FormatExtractMarkdown(report) {
		t.Fatal("FormatExtractMarkdown not deterministic")
	}
	if eval.FormatExtractMarkdown(nil) != "" {
		t.Fatal("FormatExtractMarkdown(nil) != empty")
	}
	for _, want := range []string{
		"# Trellis Extract Eval Report\n\nCases: 2\n\n",
		"## Extractor Ranking\n\n",
		"| Rank | Extractor | Success Rate | Mean Content Runes | P50 ms | P95 ms | Successes | Requests | Errors |",
		"| 1 | beta | 1.0000 | 100.0 | 20.0 | 40.0 | 2 | 2 | 0 |",
		"| 2 | alpha | 0.5000 | 100.0 | 10.0 | 30.0 | 1 | 2 | 1 |",
		"## Extractors\n\n",
	} {
		if !strings.Contains(md, want) {
			t.Fatalf("markdown missing %q:\n%s", want, md)
		}
	}
}

func TestComputeExtractReportMissingObservationCountsFailure(t *testing.T) {
	t.Parallel()
	cases := []eval.ExtractCase{{ID: "e1", URL: "https://example.com/a"}}
	observations := []eval.ExtractObservation{
		{CaseID: "e1", Extractor: "alpha", URL: "https://example.com/a", Success: false, Error: "failed"},
	}
	report, err := eval.ComputeExtractReport(cases, observations)
	if err != nil {
		t.Fatalf("ComputeExtractReport() error = %v", err)
	}
	if len(report.Extractors) != 1 {
		t.Fatalf("extractors = %+v, want alpha", report.Extractors)
	}
	alpha := report.Extractors[0]
	if alpha.Requests != 1 || alpha.Successes != 0 || alpha.Errors != 1 || alpha.SuccessRate != 0 {
		t.Fatalf("alpha = %+v, want one failure", alpha)
	}
}

func TestComputeExtractReportValidation(t *testing.T) {
	t.Parallel()
	bad := []struct {
		name         string
		cases        []eval.ExtractCase
		observations []eval.ExtractObservation
		wantPart     string
	}{
		{
			name:     "blank case id",
			cases:    []eval.ExtractCase{{ID: " ", URL: "https://example.com"}},
			wantPart: "id is required",
		},
		{
			name:     "duplicate case id",
			cases:    []eval.ExtractCase{{ID: "e1", URL: "https://a.test"}, {ID: "e1", URL: "https://b.test"}},
			wantPart: "duplicate extract case id",
		},
		{
			name:         "blank extractor",
			cases:        []eval.ExtractCase{{ID: "e1", URL: "https://a.test"}},
			observations: []eval.ExtractObservation{{CaseID: "e1", Extractor: "  "}},
			wantPart:     "extractor is required",
		},
		{
			name:         "blank case id observation",
			cases:        []eval.ExtractCase{{ID: "e1", URL: "https://a.test"}},
			observations: []eval.ExtractObservation{{Extractor: "alpha"}},
			wantPart:     "case_id is required",
		},
		{
			name:         "unknown case id",
			cases:        []eval.ExtractCase{{ID: "e1", URL: "https://a.test"}},
			observations: []eval.ExtractObservation{{CaseID: "missing", Extractor: "alpha"}},
			wantPart:     "unknown case_id",
		},
		{
			name:  "duplicate observation",
			cases: []eval.ExtractCase{{ID: "e1", URL: "https://a.test"}},
			observations: []eval.ExtractObservation{
				{CaseID: "e1", Extractor: "alpha"},
				{CaseID: "e1", Extractor: " ALPHA "},
			},
			wantPart: "duplicate extract observation",
		},
	}
	for _, tc := range bad {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			report, err := eval.ComputeExtractReport(tc.cases, tc.observations)
			if report != nil {
				t.Fatalf("report = %+v, want nil", report)
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantPart) {
				t.Fatalf("error = %v, want substring %q", err, tc.wantPart)
			}
		})
	}
}

func TestRankExtractorsTieBreaks(t *testing.T) {
	t.Parallel()
	report := &eval.ExtractReport{Extractors: []eval.ExtractorReport{
		{Extractor: "alpha", ExtractMetrics: eval.ExtractMetrics{SuccessRate: 0.5, MeanContentRunes: 100, P95LatencyMS: 50, P50LatencyMS: 20}},
		{Extractor: "beta", ExtractMetrics: eval.ExtractMetrics{SuccessRate: 0.5, MeanContentRunes: 200, P95LatencyMS: 90, P50LatencyMS: 90}},
		{Extractor: "gamma", ExtractMetrics: eval.ExtractMetrics{SuccessRate: 0.5, MeanContentRunes: 100, P95LatencyMS: 40, P50LatencyMS: 30}},
		{Extractor: "delta", ExtractMetrics: eval.ExtractMetrics{SuccessRate: 0.5, MeanContentRunes: 100, P95LatencyMS: 50, P50LatencyMS: 10}},
	}}
	ranks := eval.RankExtractors(report)
	want := []string{"beta", "gamma", "delta", "alpha"}
	if len(ranks) != len(want) {
		t.Fatalf("len(ranks) = %d, want %d", len(ranks), len(want))
	}
	for i, name := range want {
		if ranks[i].Extractor != name || ranks[i].Rank != i+1 {
			t.Fatalf("ranks[%d] = %+v, want %q rank %d", i, ranks[i], name, i+1)
		}
	}
	if eval.RankExtractors(nil) != nil {
		t.Fatal("RankExtractors(nil) != nil")
	}
}

func TestExtractObservationsJSONLRoundtripAndValidation(t *testing.T) {
	t.Parallel()
	fixed := time.Date(2025, 1, 2, 3, 4, 5, 0, time.UTC)
	obs := []eval.ExtractObservation{
		{CaseID: "e1", Extractor: "native", URL: "https://example.com", Success: true, ContentRunes: 42, LatencyMS: 5, Timestamp: fixed},
		{CaseID: "e2", Extractor: "native", URL: "https://example.com/x", Success: false, Error: "HTTP 404", ErrorCode: "not_found", HTTPStatus: 404, Timestamp: fixed},
	}
	var buf bytes.Buffer
	if err := eval.WriteExtractObservationsJSONL(&buf, obs); err != nil {
		t.Fatalf("WriteExtractObservationsJSONL() error = %v", err)
	}
	loaded, err := eval.LoadExtractObservations(&buf)
	if err != nil {
		t.Fatalf("LoadExtractObservations() error = %v", err)
	}
	if len(loaded) != 2 || !loaded[0].Success || loaded[0].ContentRunes != 42 || loaded[1].ErrorCode != "not_found" || loaded[1].HTTPStatus != 404 {
		t.Fatalf("loaded = %+v, want roundtrip", loaded)
	}

	dup := strings.Join([]string{
		`{"case_id":"e1","extractor":"native"}`,
		`{"case_id":"e1","extractor":" NATIVE "}`,
	}, "\n")
	if _, err := eval.LoadExtractObservations(strings.NewReader(dup)); err == nil || !strings.Contains(err.Error(), "duplicate observation") {
		t.Fatalf("duplicate load error = %v, want duplicate observation", err)
	}
	if _, err := eval.LoadExtractObservations(strings.NewReader(`{"case_id":"e1"}` + "\n")); err == nil || !strings.Contains(err.Error(), "extractor is required") {
		t.Fatalf("missing extractor error = %v, want extractor is required", err)
	}
	if _, err := eval.LoadExtractObservations(strings.NewReader(`{"extractor":"native"}` + "\n")); err == nil || !strings.Contains(err.Error(), "case_id is required") {
		t.Fatalf("missing case error = %v, want case_id is required", err)
	}
	if _, err := eval.LoadExtractObservations(strings.NewReader("{bad\n")); err == nil || !strings.Contains(err.Error(), "extract observation line 1") {
		t.Fatalf("malformed error = %v, want line error", err)
	}
	if _, err := eval.LoadExtractObservations(strings.NewReader("")); err != nil && !errors.Is(err, eval.ErrNoCases) {
		t.Fatalf("empty observations error = %v, want nil or no cases", err)
	}
}

package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jveko/trellis/internal/eval"
	"github.com/jveko/trellis/internal/provider"
)

func TestRunExtractModeEndToEnd(t *testing.T) {
	clearProviderEnv(t)
	t.Setenv("TRELLIS_ALLOW_PRIVATE_IPS", "true")

	contentServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/good" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte(`<!doctype html><html><head><title>Good Page</title></head><body><article><p>` +
			strings.Repeat("Readable native extraction content. ", 10) + `</p></article></body></html>`))
	}))
	defer contentServer.Close()

	firecrawlSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v2/scrape" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"success":true,"data":{"markdown":"# Firecrawl Title\n\n` +
			strings.Repeat("Firecrawl extracted markdown content. ", 8) +
			`","metadata":{"title":"Firecrawl Title","sourceURL":"https://example.com"}}}`))
	}))
	defer firecrawlSrv.Close()

	t.Setenv("TRELLIS_FIRECRAWL_API_KEY", "firecrawl-test-key")
	t.Setenv("TRELLIS_FIRECRAWL_BASE_URL", firecrawlSrv.URL)

	dir := t.TempDir()
	casesPath := writeTestFile(t, dir, "extract.jsonl", strings.Join([]string{
		`{"id":"x1","url":"` + contentServer.URL + `/good","stratum":"docs"}`,
		`{"id":"x2","url":"` + contentServer.URL + `/missing","stratum":"docs"}`,
	}, "\n")+"\n")
	outPath := filepath.Join(dir, "extract-obs.jsonl")
	reportPath := filepath.Join(dir, "extract-report.json")

	err := silently(t, func() error {
		return run([]string{
			"-extract-cases", casesPath,
			"-out", outPath,
			"-report", reportPath,
			"-format", "json",
			"-concurrency", "2",
			"-timeout", "5s",
		})
	})
	if err != nil {
		t.Fatalf("run(extract) error = %v", err)
	}

	raw, err := os.ReadFile(reportPath)
	if err != nil {
		t.Fatalf("read extract report: %v", err)
	}
	var report eval.ExtractReport
	if err := json.Unmarshal(raw, &report); err != nil {
		t.Fatalf("unmarshal extract report: %v", err)
	}
	if report.Cases != 2 || len(report.Extractors) != 2 || len(report.Ranking) != 2 {
		t.Fatalf("extract report = %+v, want 2 cases and 2 extractors", report)
	}
	byName := make(map[string]eval.ExtractorReport, len(report.Extractors))
	for _, er := range report.Extractors {
		byName[er.Extractor] = er
	}
	firecrawl := byName["firecrawl"]
	if firecrawl.Requests != 2 || firecrawl.Successes != 2 || firecrawl.Errors != 0 || firecrawl.SuccessRate != 1 {
		t.Fatalf("firecrawl = %+v, want 2/2 success", firecrawl)
	}
	if firecrawl.MeanContentRunes <= 0 {
		t.Fatalf("firecrawl mean content runes = %v, want > 0", firecrawl.MeanContentRunes)
	}
	native := byName["native"]
	if native.Requests != 2 || native.Successes != 1 || native.Errors != 1 || native.SuccessRate != 0.5 {
		t.Fatalf("native = %+v, want 1/2 success", native)
	}
	if report.Ranking[0].Extractor != "firecrawl" || report.Ranking[0].Rank != 1 ||
		report.Ranking[1].Extractor != "native" || report.Ranking[1].Rank != 2 {
		t.Fatalf("ranking = %+v, want firecrawl then native", report.Ranking)
	}

	obsFile, err := os.Open(outPath)
	if err != nil {
		t.Fatalf("open extract observations: %v", err)
	}
	observations, err := eval.LoadExtractObservations(obsFile)
	_ = obsFile.Close()
	if err != nil {
		t.Fatalf("LoadExtractObservations() error = %v", err)
	}
	if len(observations) != 4 {
		t.Fatalf("observations = %d, want 4", len(observations))
	}
	var sawNativeFailure, sawNativeSuccess, sawFirecrawlSuccess bool
	for _, obs := range observations {
		switch {
		case obs.Extractor == "native" && obs.CaseID == "x2":
			sawNativeFailure = true
			if obs.Success || obs.Error == "" || obs.ErrorCode != "not_found" || obs.HTTPStatus != 404 {
				t.Fatalf("native x2 observation = %+v, want typed HTTP 404 failure", obs)
			}
		case obs.Extractor == "native" && obs.CaseID == "x1":
			sawNativeSuccess = true
			if !obs.Success || obs.ContentRunes <= 0 || obs.Error != "" {
				t.Fatalf("native x1 observation = %+v, want success with content", obs)
			}
		case obs.Extractor == "firecrawl" && obs.CaseID == "x1":
			sawFirecrawlSuccess = true
			if !obs.Success || obs.ContentRunes <= 0 {
				t.Fatalf("firecrawl x1 observation = %+v, want success with content", obs)
			}
		}
	}
	if !sawNativeFailure || !sawNativeSuccess || !sawFirecrawlSuccess {
		t.Fatalf("observations = %+v, want native success/failure and firecrawl success", observations)
	}

	// Markdown report rendering works in extract mode too.
	mdPath := filepath.Join(dir, "extract-report.md")
	err = silently(t, func() error {
		return run([]string{
			"-extract-cases", casesPath,
			"-report", mdPath,
			"-format", "markdown",
			"-providers", "native",
			"-stratum", "docs",
			"-limit", "2",
			"-concurrency", "1",
			"-timeout", "5s",
		})
	})
	if err != nil {
		t.Fatalf("run(extract markdown) error = %v", err)
	}
	md, err := os.ReadFile(mdPath)
	if err != nil {
		t.Fatalf("read markdown report: %v", err)
	}
	if !strings.Contains(string(md), "# Trellis Extract Eval Report") ||
		!strings.Contains(string(md), "| 1 | native | 0.5000 |") {
		t.Fatalf("markdown extract report missing expected content:\n%s", md)
	}
}

func TestRunExtractModeStratumFilter(t *testing.T) {
	clearProviderEnv(t)
	t.Setenv("TRELLIS_ALLOW_PRIVATE_IPS", "true")

	contentServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte(`<!doctype html><html><head><title>Good Page</title></head><body><article><p>` +
			strings.Repeat("Readable native extraction content. ", 10) + `</p></article></body></html>`))
	}))
	defer contentServer.Close()

	dir := t.TempDir()
	casesPath := writeTestFile(t, dir, "extract.jsonl", strings.Join([]string{
		`{"id":"r1","url":"` + contentServer.URL + `/a","stratum":"research"}`,
		`{"id":"d1","url":"` + contentServer.URL + `/b","stratum":"docs"}`,
	}, "\n")+"\n")
	outPath := filepath.Join(dir, "extract-obs.jsonl")
	reportPath := filepath.Join(dir, "extract-report.json")

	err := silently(t, func() error {
		return run([]string{
			"-extract-cases", casesPath,
			"-out", outPath,
			"-report", reportPath,
			"-format", "json",
			"-providers", "native",
			"-stratum", "docs",
			"-concurrency", "1",
			"-timeout", "5s",
		})
	})
	if err != nil {
		t.Fatalf("run() error = %v", err)
	}
	raw, err := os.ReadFile(reportPath)
	if err != nil {
		t.Fatalf("read report: %v", err)
	}
	var report eval.ExtractReport
	if err := json.Unmarshal(raw, &report); err != nil {
		t.Fatalf("unmarshal report: %v", err)
	}
	if report.Cases != 1 {
		t.Fatalf("report cases = %d, want 1", report.Cases)
	}
	obsFile, err := os.Open(outPath)
	if err != nil {
		t.Fatalf("open observations: %v", err)
	}
	observations, err := eval.LoadExtractObservations(obsFile)
	_ = obsFile.Close()
	if err != nil {
		t.Fatalf("LoadExtractObservations() error = %v", err)
	}
	if len(observations) != 1 || observations[0].CaseID != "d1" {
		t.Fatalf("observations = %+v, want only docs case d1", observations)
	}
}

func TestRunExtractModeValidation(t *testing.T) {
	clearProviderEnv(t)
	dir := t.TempDir()
	extractPath := writeTestFile(t, dir, "extract.jsonl", `{"id":"x1","url":"https://example.com"}`+"\n")
	casesPath := writeTestFile(t, dir, "cases.jsonl", `{"id":"c1","query":"q"}`+"\n")

	tests := []struct {
		name     string
		args     []string
		wantPart string
	}{
		{
			name:     "cases combined",
			args:     []string{"-extract-cases", extractPath, "-cases", casesPath},
			wantPart: "-cases cannot be combined with -extract-cases",
		},
		{
			name:     "observations combined",
			args:     []string{"-extract-cases", extractPath, "-observations", extractPath},
			wantPart: "-observations cannot be combined with -extract-cases",
		},
		{
			name:     "judge combined",
			args:     []string{"-extract-cases", extractPath, "-judge-model", "judge"},
			wantPart: "-judge-model is not supported with -extract-cases",
		},
		{
			name:     "priority combined",
			args:     []string{"-extract-cases", extractPath, "-priority-out", filepath.Join(dir, "priority.txt")},
			wantPart: "-priority-out is not supported with -extract-cases",
		},
		{
			name:     "unknown extractor",
			args:     []string{"-extract-cases", extractPath, "-providers", "bogus"},
			wantPart: `unknown extractor "bogus"`,
		},
		{
			name:     "removed extractor rejected",
			args:     []string{"-extract-cases", extractPath, "-providers", "perplexity"},
			wantPart: `unknown extractor "perplexity"`,
		},
		{
			name:     "no matching stratum",
			args:     []string{"-extract-cases", extractPath, "-stratum", "research"},
			wantPart: `no extract cases match stratum "research"`,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			clearProviderEnv(t)
			err := silently(t, func() error { return run(tc.args) })
			if err == nil || !strings.Contains(err.Error(), tc.wantPart) {
				t.Fatalf("run() error = %v, want substring %q", err, tc.wantPart)
			}
		})
	}
}

func TestClassifyExtractError(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		err       error
		wantCode  string
		wantRetry bool
	}{
		{name: "invalid url", err: errors.New("native: invalid url"), wantCode: "invalid_url"},
		{name: "empty content", err: &provider.HTTPError{Provider: "tavily", Body: "empty content"}, wantCode: "no_usable_content"},
		{name: "not found", err: &provider.HTTPError{Provider: "native", Status: http.StatusNotFound, Body: "not found"}, wantCode: "not_found"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			code, _, retry := classifyExtractError(tc.err)
			if code != tc.wantCode || retry != tc.wantRetry {
				t.Fatalf("classifyExtractError(%v) = code %q retry %v, want %q/%v", tc.err, code, retry, tc.wantCode, tc.wantRetry)
			}
		})
	}
}

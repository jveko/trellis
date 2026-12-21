package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jveko/trellis/internal/eval"
)

func silently(t *testing.T, fn func() error) error {
	t.Helper()
	devNull, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		t.Fatalf("open dev null: %v", err)
	}
	oldStdout := os.Stdout
	os.Stdout = devNull
	defer func() {
		os.Stdout = oldStdout
		_ = devNull.Close()
	}()
	return fn()
}

func writeTestFile(t *testing.T, dir, name, content string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", name, err)
	}
	return path
}

func TestRunReplayObservationsOffline(t *testing.T) {
	clearProviderEnv(t)
	t.Setenv("TRELLIS_TAVILY_COST", "2")
	t.Setenv("TRELLIS_EXA_COST", "1")
	t.Setenv("TRELLIS_PROVIDER_PRIORITY", "")

	dir := t.TempDir()
	casesPath := writeTestFile(t, dir, "cases.jsonl", strings.Join([]string{
		`{"id":"c1","query":"q1","stratum":"docs","gold_urls":[{"url":"https://gold.test/1","grade":1}],"max_results":10}`,
		`{"id":"c2","query":"q2","stratum":"research","gold_urls":[{"url":"https://gold.test/2","grade":1}],"max_results":10}`,
	}, "\n")+"\n")
	observationsPath := writeTestFile(t, dir, "observations.jsonl", strings.Join([]string{
		`{"case_id":"c1","provider":"tavily","items":[{"url":"https://gold.test/1","title":"Gold 1"}],"latency_ms":100,"timestamp":"2025-01-02T03:04:05Z"}`,
		`{"case_id":"c1","provider":"exa","items":[{"url":"https://wrong.test/x","title":"Wrong"}],"latency_ms":50,"timestamp":"2025-01-02T03:04:05Z"}`,
		`{"case_id":"c2","provider":"exa","items":[{"url":"https://gold.test/2","title":"Gold 2"}],"latency_ms":70,"timestamp":"2025-01-02T03:04:05Z"}`,
		`{"case_id":"c2","provider":"trellis_routed","items":[{"url":"https://gold.test/2","title":"Gold 2"}],"provider_used":"exa","latency_ms":60,"timestamp":"2025-01-02T03:04:05Z"}`,
	}, "\n")+"\n")
	reportPath := filepath.Join(dir, "report.json")
	priorityPath := filepath.Join(dir, "priority.txt")

	err := silently(t, func() error {
		return run([]string{
			"-cases", casesPath,
			"-observations", observationsPath,
			"-report", reportPath,
			"-format", "json",
			"-priority-out", priorityPath,
		})
	})
	if err != nil {
		t.Fatalf("run() error = %v", err)
	}

	priority, err := os.ReadFile(priorityPath)
	if err != nil {
		t.Fatalf("read priority: %v", err)
	}
	// Both providers have NDCG/MRR/Recall 0.5 over the two evaluated cases
	// (tavily has a missing c2 observation); exa wins the lower-P95 tie-break.
	if got, want := string(priority), "exa,tavily\n"; got != want {
		t.Fatalf("priority = %q, want %q", got, want)
	}

	raw, err := os.ReadFile(reportPath)
	if err != nil {
		t.Fatalf("read report: %v", err)
	}
	var report eval.Report
	if err := json.Unmarshal(raw, &report); err != nil {
		t.Fatalf("unmarshal report: %v", err)
	}
	if report.Cases != 2 || len(report.Ranking) != 2 {
		t.Fatalf("report = cases %d ranking %+v, want 2 cases and 2 ranks", report.Cases, report.Ranking)
	}
	if report.Ranking[0].Provider != "exa" || report.Ranking[1].Provider != "tavily" {
		t.Fatalf("ranking = %+v, want exa then tavily", report.Ranking)
	}
	byPolicy := make(map[string]eval.PolicyReport, len(report.Policies))
	for _, pr := range report.Policies {
		byPolicy[pr.Policy] = pr
	}
	tavily := byPolicy["tavily"].Metrics
	if tavily.Requests != 1 || tavily.Errors != 0 {
		t.Fatalf("tavily metrics = %+v, want 1 request 0 errors", tavily)
	}
	// One recorded tavily observation costs 2 over two evaluated cases.
	if tavily.CostPerCase != 1 {
		t.Fatalf("tavily cost per case = %v, want 1", tavily.CostPerCase)
	}
	exa := byPolicy["exa"].Metrics
	if exa.Requests != 2 || exa.CostPerCase != 1 {
		t.Fatalf("exa metrics = %+v, want 2 requests and cost/case 1", exa)
	}
}

func TestRunReplayStratumFilter(t *testing.T) {
	clearProviderEnv(t)
	dir := t.TempDir()
	casesPath := writeTestFile(t, dir, "cases.jsonl", strings.Join([]string{
		`{"id":"c1","query":"q1","stratum":"docs","gold_urls":[{"url":"https://gold.test/1"}]}`,
		`{"id":"c2","query":"q2","stratum":"research","gold_urls":[{"url":"https://gold.test/2"}]}`,
	}, "\n")+"\n")
	observationsPath := writeTestFile(t, dir, "observations.jsonl", strings.Join([]string{
		`{"case_id":"c1","provider":"tavily","items":[{"url":"https://gold.test/1"}],"latency_ms":10,"timestamp":"2025-01-02T03:04:05Z"}`,
		`{"case_id":"c2","provider":"tavily","items":[{"url":"https://gold.test/2"}],"latency_ms":10,"timestamp":"2025-01-02T03:04:05Z"}`,
	}, "\n")+"\n")
	reportPath := filepath.Join(dir, "report.json")
	err := silently(t, func() error {
		return run([]string{
			"-cases", casesPath,
			"-observations", observationsPath,
			"-stratum", "docs",
			"-report", reportPath,
			"-format", "json",
		})
	})
	if err != nil {
		t.Fatalf("run() error = %v", err)
	}
	raw, err := os.ReadFile(reportPath)
	if err != nil {
		t.Fatalf("read report: %v", err)
	}
	var report eval.Report
	if err := json.Unmarshal(raw, &report); err != nil {
		t.Fatalf("unmarshal report: %v", err)
	}
	if report.Cases != 1 {
		t.Fatalf("report cases = %d, want 1", report.Cases)
	}
	var foundTavily bool
	for _, pr := range report.Policies {
		if pr.Policy == "tavily" {
			foundTavily = true
			if pr.Requests != 1 || pr.NDCG10 != 1 {
				t.Fatalf("tavily metrics = %+v, want 1 request and NDCG 1", pr.Metrics)
			}
		}
	}
	if !foundTavily {
		t.Fatalf("report policies = %+v, want tavily", report.Policies)
	}
}

func TestRunReplayStratumFilterPreservesExcludedCaseLookup(t *testing.T) {
	clearProviderEnv(t)
	dir := t.TempDir()
	// Put the excluded case first so an in-place filter would overwrite it in
	// the backing array before observation validation.
	casesPath := writeTestFile(t, dir, "cases.jsonl", strings.Join([]string{
		`{"id":"c1","query":"q1","stratum":"research","gold_urls":[{"url":"https://gold.test/1"}]}`,
		`{"id":"c2","query":"q2","stratum":"docs","gold_urls":[{"url":"https://gold.test/2"}]}`,
	}, "\n")+"\n")
	observationsPath := writeTestFile(t, dir, "observations.jsonl", strings.Join([]string{
		`{"case_id":"c1","provider":"tavily","items":[{"url":"https://gold.test/1"}],"latency_ms":10,"timestamp":"2025-01-02T03:04:05Z"}`,
		`{"case_id":"c2","provider":"tavily","items":[{"url":"https://gold.test/2"}],"latency_ms":10,"timestamp":"2025-01-02T03:04:05Z"}`,
	}, "\n")+"\n")
	reportPath := filepath.Join(dir, "report.json")
	err := silently(t, func() error {
		return run([]string{
			"-cases", casesPath,
			"-observations", observationsPath,
			"-stratum", "docs",
			"-report", reportPath,
			"-format", "json",
		})
	})
	if err != nil {
		t.Fatalf("run() error = %v", err)
	}
	raw, err := os.ReadFile(reportPath)
	if err != nil {
		t.Fatalf("read report: %v", err)
	}
	var report eval.Report
	if err := json.Unmarshal(raw, &report); err != nil {
		t.Fatalf("unmarshal report: %v", err)
	}
	if report.Cases != 1 {
		t.Fatalf("report cases = %d, want 1", report.Cases)
	}
	for _, pr := range report.Policies {
		if pr.Policy == "tavily" && (pr.Requests != 1 || pr.NDCG10 != 1) {
			t.Fatalf("tavily metrics = %+v, want 1 request and NDCG 1", pr.Metrics)
		}
	}
}

func TestRunReplayProviderFilter(t *testing.T) {
	clearProviderEnv(t)
	dir := t.TempDir()
	casesPath := writeTestFile(t, dir, "cases.jsonl",
		`{"id":"c1","query":"q1","gold_urls":[{"url":"https://gold.test/1"}]}`+"\n")
	observationsPath := writeTestFile(t, dir, "observations.jsonl", strings.Join([]string{
		`{"case_id":"c1","provider":"tavily","items":[{"url":"https://gold.test/1"}],"latency_ms":10,"timestamp":"2025-01-02T03:04:05Z"}`,
		`{"case_id":"c1","provider":"exa","items":[{"url":"https://gold.test/1"}],"latency_ms":20,"timestamp":"2025-01-02T03:04:05Z"}`,
		`{"case_id":"c1","provider":"trellis_routed","provider_used":"tavily","items":[{"url":"https://gold.test/1"}],"latency_ms":15,"timestamp":"2025-01-02T03:04:05Z"}`,
	}, "\n")+"\n")
	reportPath := filepath.Join(dir, "report.json")
	err := silently(t, func() error {
		return run([]string{
			"-cases", casesPath,
			"-observations", observationsPath,
			"-providers", "tavily",
			"-report", reportPath,
			"-format", "json",
		})
	})
	if err != nil {
		t.Fatalf("run() error = %v", err)
	}
	raw, err := os.ReadFile(reportPath)
	if err != nil {
		t.Fatalf("read report: %v", err)
	}
	var report eval.Report
	if err := json.Unmarshal(raw, &report); err != nil {
		t.Fatalf("unmarshal report: %v", err)
	}
	byPolicy := make(map[string]eval.PolicyReport, len(report.Policies))
	for _, pr := range report.Policies {
		byPolicy[pr.Policy] = pr
	}
	if _, ok := byPolicy["tavily"]; !ok {
		t.Fatalf("policies = %+v, want tavily selected by -providers", report.Policies)
	}
	if _, ok := byPolicy["exa"]; ok {
		t.Fatalf("policies = %+v, want exa filtered out by -providers", report.Policies)
	}
	if _, ok := byPolicy[eval.PolicyTrellisRouted]; !ok {
		t.Fatalf("policies = %+v, want trellis_routed retained", report.Policies)
	}
	if len(report.Ranking) != 1 || report.Ranking[0].Provider != "tavily" {
		t.Fatalf("ranking = %+v, want only tavily", report.Ranking)
	}
}

func TestRunReplayValidation(t *testing.T) {
	clearProviderEnv(t)
	dir := t.TempDir()
	validCasesPath := writeTestFile(t, dir, "cases.jsonl", strings.Join([]string{
		`{"id":"c1","query":"q1","gold_urls":[{"url":"https://gold.test/1"}]}`,
		`{"id":"c2","query":"q2","gold_urls":[{"url":"https://gold.test/2"}]}`,
	}, "\n")+"\n")

	tests := []struct {
		name         string
		casesPath    string
		observations string
		extraArgs    []string
		wantPart     string
	}{
		{
			name:         "unknown observation case",
			casesPath:    validCasesPath,
			observations: `{"case_id":"missing","provider":"tavily","items":[],"timestamp":"2025-01-02T03:04:05Z"}` + "\n",
			wantPart:     "unknown case_id",
		},
		{
			name:      "duplicate observation",
			casesPath: validCasesPath,
			observations: strings.Join([]string{
				`{"case_id":"c1","provider":"tavily","items":[],"timestamp":"2025-01-02T03:04:05Z"}`,
				`{"case_id":"c1","provider":" TAVILY ","items":[],"timestamp":"2025-01-02T03:04:05Z"}`,
			}, "\n") + "\n",
			wantPart: "duplicate observation",
		},
		{
			name:         "duplicate case id",
			casesPath:    writeTestFile(t, dir, "dup-cases.jsonl", `{"id":"c1","query":"q1"}`+"\n"+`{"id":"c1","query":"q2"}`+"\n"),
			observations: `{"case_id":"c1","provider":"tavily","items":[],"timestamp":"2025-01-02T03:04:05Z"}` + "\n",
			wantPart:     "duplicate id",
		},
		{
			name:         "out rejected in replay",
			casesPath:    validCasesPath,
			observations: `{"case_id":"c1","provider":"tavily","items":[],"timestamp":"2025-01-02T03:04:05Z"}` + "\n",
			extraArgs:    []string{"-out", filepath.Join(dir, "out.jsonl")},
			wantPart:     "-out cannot be used with -observations",
		},
		{
			name:         "judge rejected in replay",
			casesPath:    validCasesPath,
			observations: `{"case_id":"c1","provider":"tavily","items":[],"timestamp":"2025-01-02T03:04:05Z"}` + "\n",
			extraArgs:    []string{"-judge-model", "judge"},
			wantPart:     "-judge-model is not supported with -observations",
		},
		{
			name:         "unknown provider rejected in replay",
			casesPath:    validCasesPath,
			observations: `{"case_id":"c1","provider":"tavily","items":[],"timestamp":"2025-01-02T03:04:05Z"}` + "\n",
			extraArgs:    []string{"-providers", "bogus"},
			wantPart:     `unknown provider "bogus"`,
		},
		{
			name:         "blank provider list rejected in replay",
			casesPath:    validCasesPath,
			observations: `{"case_id":"c1","provider":"tavily","items":[],"timestamp":"2025-01-02T03:04:05Z"}` + "\n",
			extraArgs:    []string{"-providers", " , "},
			wantPart:     "-providers must name at least one provider",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			clearProviderEnv(t)
			obsPath := writeTestFile(t, dir, "obs-"+strings.ReplaceAll(tc.name, " ", "-")+".jsonl", tc.observations)
			args := []string{"-cases", tc.casesPath, "-observations", obsPath, "-format", "json"}
			args = append(args, tc.extraArgs...)
			err := silently(t, func() error { return run(args) })
			if err == nil || !strings.Contains(err.Error(), tc.wantPart) {
				t.Fatalf("run() error = %v, want substring %q", err, tc.wantPart)
			}
		})
	}
}

func TestRunReplayMissingObservationAllowed(t *testing.T) {
	clearProviderEnv(t)
	dir := t.TempDir()
	casesPath := writeTestFile(t, dir, "cases.jsonl", strings.Join([]string{
		`{"id":"c1","query":"q1","gold_urls":[{"url":"https://gold.test/1"}]}`,
		`{"id":"c2","query":"q2","gold_urls":[{"url":"https://gold.test/2"}]}`,
	}, "\n")+"\n")
	observationsPath := writeTestFile(t, dir, "observations.jsonl",
		`{"case_id":"c1","provider":"tavily","items":[{"url":"https://gold.test/1"}],"latency_ms":10,"timestamp":"2025-01-02T03:04:05Z"}`+"\n")
	reportPath := filepath.Join(dir, "report.json")
	err := silently(t, func() error {
		return run([]string{"-cases", casesPath, "-observations", observationsPath, "-format", "json", "-report", reportPath})
	})
	if err != nil {
		t.Fatalf("run() error = %v", err)
	}
	raw, err := os.ReadFile(reportPath)
	if err != nil {
		t.Fatalf("read report: %v", err)
	}
	var report eval.Report
	if err := json.Unmarshal(raw, &report); err != nil {
		t.Fatalf("unmarshal report: %v", err)
	}
	for _, pr := range report.Policies {
		if pr.Policy != "tavily" {
			continue
		}
		if pr.Requests != 1 || pr.NDCG10 != 0.5 {
			t.Fatalf("tavily metrics = %+v, want 1 request and NDCG 0.5", pr.Metrics)
		}
		return
	}
	t.Fatalf("report policies = %+v, want tavily", report.Policies)
}

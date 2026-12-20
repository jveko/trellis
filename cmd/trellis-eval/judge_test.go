package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jveko/trellis/internal/eval"
	"github.com/jveko/trellis/internal/provider"
)

func ranked(urls ...string) []provider.SearchResult {
	items := make([]provider.SearchResult, len(urls))
	for i, url := range urls {
		items[i] = provider.SearchResult{URL: url, Title: url, Snippet: "snippet"}
	}
	return items
}

func TestResolveJudgeConfig(t *testing.T) {
	t.Parallel()
	env := func(values map[string]string) func(string) string {
		return func(key string) string { return values[key] }
	}
	cfg, err := resolveJudgeConfig("", "", time.Second, env(nil))
	if err != nil || cfg.Model != "" {
		t.Fatalf("disabled resolveJudgeConfig() = %+v, %v; want zero config and nil", cfg, err)
	}
	cfg, err = resolveJudgeConfig(" judge-model ", " https://flag.example/v1/ ", 5*time.Second, env(map[string]string{
		"TRELLIS_NEWAPI_BASE_URL": "https://env.example/v1",
		"TRELLIS_NEWAPI_API_KEY":  "trellis-key",
		"NEWAPI_API_KEY":          "newapi-key",
	}))
	if err != nil {
		t.Fatalf("resolveJudgeConfig(flag) error = %v", err)
	}
	if cfg.Model != "judge-model" || cfg.BaseURL != "https://flag.example/v1" || cfg.APIKey != "trellis-key" || cfg.Timeout != 5*time.Second {
		t.Fatalf("flag config = %+v, want flag base and TRELLIS key", cfg)
	}
	cfg, err = resolveJudgeConfig("judge-model", "", time.Second, env(map[string]string{
		"TRELLIS_NEWAPI_BASE_URL": "https://env.example/v1/",
		"NEWAPI_API_KEY":          "newapi-key",
	}))
	if err != nil {
		t.Fatalf("resolveJudgeConfig(env) error = %v", err)
	}
	if cfg.BaseURL != "https://env.example/v1" || cfg.APIKey != "newapi-key" {
		t.Fatalf("env config = %+v, want env base and NEWAPI key", cfg)
	}
	cfg, err = resolveJudgeConfig("judge-model", "", time.Second, env(map[string]string{"TRELLIS_NEWAPI_API_KEY": "key"}))
	if err != nil {
		t.Fatalf("resolveJudgeConfig(default) error = %v", err)
	}
	if cfg.BaseURL != defaultJudgeBaseURL {
		t.Fatalf("default base URL = %q, want %q", cfg.BaseURL, defaultJudgeBaseURL)
	}
	if _, err := resolveJudgeConfig("judge-model", "", time.Second, env(nil)); err == nil || !strings.Contains(err.Error(), "NEWAPI_API_KEY") {
		t.Fatalf("missing key error = %v, want NEWAPI_API_KEY requirement", err)
	}
	if _, err := resolveJudgeConfig("judge-model", "::bad", time.Second, env(map[string]string{"NEWAPI_API_KEY": "key"})); err == nil || !strings.Contains(err.Error(), "invalid judge base URL") {
		t.Fatalf("bad base URL error = %v, want invalid judge base URL", err)
	}
	if _, err := resolveJudgeConfig("judge-model", "", -time.Second, env(map[string]string{"NEWAPI_API_KEY": "key"})); err == nil || !strings.Contains(err.Error(), "invalid judge timeout") {
		t.Fatalf("bad timeout error = %v, want invalid judge timeout", err)
	}
}

func TestParseJudgeScore(t *testing.T) {
	t.Parallel()
	valid := []struct {
		name    string
		content string
		want    float64
	}{
		{name: "plain json", content: `{"score": 0.75}`, want: 0.75},
		{name: "fenced json", content: "```json\n{\"score\": 1}\n```", want: 1},
		{name: "prose around json", content: `Score: {"score": 0.4} ok`, want: 0.4},
		{name: "clamped high", content: `{"score": 1.5}`, want: 1},
		{name: "clamped low", content: `{"score": -2}`, want: 0},
	}
	for _, tc := range valid {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := parseJudgeScore(tc.content)
			if err != nil {
				t.Fatalf("parseJudgeScore(%q) error = %v", tc.content, err)
			}
			if math.Abs(got-tc.want) > 1e-12 {
				t.Fatalf("parseJudgeScore(%q) = %v, want %v", tc.content, got, tc.want)
			}
		})
	}
	invalid := []string{"", "not json", `{"other": 1}`, `{"score": "high"}`}
	for _, content := range invalid {
		if _, err := parseJudgeScore(content); err == nil {
			t.Fatalf("parseJudgeScore(%q) error = nil, want error", content)
		}
	}
}

func TestApplyJudgeFailureDoesNotAbort(t *testing.T) {
	t.Parallel()
	judgeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "judge unavailable", http.StatusInternalServerError)
	}))
	defer judgeSrv.Close()

	fixed := time.Date(2025, 1, 2, 3, 4, 5, 0, time.UTC)
	j := newLLMJudge(judgeConfig{
		Model:   "judge-test",
		BaseURL: judgeSrv.URL,
		APIKey:  "judge-key",
		Timeout: time.Second,
	})
	cases := []eval.Case{{ID: "c1", Query: "q1"}}
	observations := []eval.Observation{
		{CaseID: "c1", Provider: "alpha", Items: ranked("https://a.test/1"), Timestamp: fixed},
		{CaseID: "c1", Provider: "beta", Error: "provider failed", Timestamp: fixed},
		{CaseID: "c1", Provider: "trellis_routed", Items: ranked("https://a.test/1"), Timestamp: fixed},
	}
	applyJudge(cases, observations, j, 2)
	if observations[0].JudgeScore != nil || !strings.Contains(observations[0].JudgeError, "HTTP 500") {
		t.Fatalf("alpha observation = %+v, want failed judge error", observations[0])
	}
	if observations[1].JudgeScore != nil || observations[1].JudgeError != "" {
		t.Fatalf("error observation = %+v, want untouched", observations[1])
	}
	if observations[2].JudgeScore != nil || !strings.Contains(observations[2].JudgeError, "HTTP 500") {
		t.Fatalf("routed observation = %+v, want failed judge error", observations[2])
	}
	report, err := eval.ComputeReport(cases, observations, nil)
	if err != nil {
		t.Fatalf("ComputeReport() error = %v", err)
	}
	for _, pr := range report.Policies {
		if pr.JudgeCases != 0 || pr.JudgeScore != 0 {
			t.Fatalf("policy %q judge metrics = cases %d score %v, want 0/0", pr.Policy, pr.JudgeCases, pr.JudgeScore)
		}
	}
}

func TestRunSearchWithJudgeEndToEnd(t *testing.T) {
	clearProviderEnv(t)
	t.Setenv("TRELLIS_PROVIDER_PRIORITY", "")
	t.Setenv("NEWAPI_API_KEY", "")

	goldURL := "https://gold.test/answer"
	tavilySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/search" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"results":[{"title":"Gold","url":"` + goldURL + `","content":"gold content"}],"answer":"Paris"}`))
	}))
	defer tavilySrv.Close()

	var mu sync.Mutex
	var judgeAuth string
	var judgeBody judgeChatRequest
	judgeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/chat/completions" {
			http.NotFound(w, r)
			return
		}
		body, _ := io.ReadAll(r.Body)
		var decoded judgeChatRequest
		_ = json.Unmarshal(body, &decoded)
		mu.Lock()
		judgeAuth = r.Header.Get("Authorization")
		judgeBody = decoded
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte("{\"choices\":[{\"message\":{\"content\":\"```json\\n{\\\"score\\\":0.8}\\n```\"}}]}"))
	}))
	defer judgeSrv.Close()

	t.Setenv("TRELLIS_TAVILY_API_KEY", "tavily-test-key")
	t.Setenv("TRELLIS_TAVILY_BASE_URL", tavilySrv.URL)
	t.Setenv("TRELLIS_NEWAPI_API_KEY", "judge-test-key")

	dir := t.TempDir()
	casesPath := writeTestFile(t, dir, "cases.jsonl",
		`{"id":"c1","query":"population of Tokyo","gold_urls":[{"url":"`+goldURL+`"}],"gold_answer":"Paris","max_results":10}`+"\n")
	outPath := filepath.Join(dir, "observations.jsonl")
	reportPath := filepath.Join(dir, "report.json")

	err := silently(t, func() error {
		return run([]string{
			"-cases", casesPath,
			"-out", outPath,
			"-report", reportPath,
			"-format", "json",
			"-providers", "tavily",
			"-concurrency", "1",
			"-timeout", "5s",
			"-judge-model", "judge-test",
			"-judge-base-url", judgeSrv.URL,
			"-judge-timeout", "5s",
		})
	})
	if err != nil {
		t.Fatalf("run(judge) error = %v", err)
	}

	mu.Lock()
	gotAuth, gotBody := judgeAuth, judgeBody
	mu.Unlock()
	if gotAuth != "Bearer judge-test-key" {
		t.Fatalf("judge Authorization = %q, want Bearer judge-test-key", gotAuth)
	}
	if gotBody.Model != "judge-test" || len(gotBody.Messages) != 2 {
		t.Fatalf("judge request = %+v, want model and 2 messages", gotBody)
	}
	userContent := gotBody.Messages[1].Content
	if !strings.Contains(gotBody.Messages[0].Content, "JSON object") ||
		!strings.Contains(userContent, "population of Tokyo") ||
		!strings.Contains(userContent, goldURL) ||
		!strings.Contains(userContent, `"gold_answer":"Paris"`) {
		t.Fatalf("judge prompt messages = %+v, want rubric and case context", gotBody.Messages)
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
	for _, name := range []string{"tavily", "trellis_routed"} {
		m := byPolicy[name].Metrics
		if m.JudgeCases != 1 {
			t.Fatalf("%s judge cases = %d, want 1", name, m.JudgeCases)
		}
		if math.Abs(m.JudgeScore-0.8) > 1e-12 {
			t.Fatalf("%s judge score = %v, want 0.8", name, m.JudgeScore)
		}
	}
	if oracle := byPolicy["oracle"].Metrics; oracle.JudgeCases != 0 || oracle.JudgeScore != 0 {
		t.Fatalf("oracle judge = cases %d score %v, want 0/0", oracle.JudgeCases, oracle.JudgeScore)
	}

	obsFile, err := os.Open(outPath)
	if err != nil {
		t.Fatalf("open observations: %v", err)
	}
	observations, err := eval.LoadObservations(obsFile)
	_ = obsFile.Close()
	if err != nil {
		t.Fatalf("LoadObservations() error = %v", err)
	}
	if len(observations) != 2 {
		t.Fatalf("observations = %d, want 2 (tavily, trellis_routed)", len(observations))
	}
	for _, obs := range observations {
		if obs.JudgeScore == nil || math.Abs(*obs.JudgeScore-0.8) > 1e-12 {
			t.Fatalf("observation %+v missing judge score 0.8", obs)
		}
	}
}

func TestApplyJudgeSkipsOracleAndUnknownCase(t *testing.T) {
	t.Parallel()
	judgeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"{\"score\":0.5}"}}]}`))
	}))
	defer judgeSrv.Close()
	j := newLLMJudge(judgeConfig{Model: "m", BaseURL: judgeSrv.URL, APIKey: "k", Timeout: time.Second})
	cases := []eval.Case{{ID: "c1", Query: "q"}}
	observations := []eval.Observation{
		{CaseID: "c1", Provider: eval.PolicyOracle, Items: ranked("https://a.test")},
		{CaseID: "missing", Provider: "alpha", Items: ranked("https://a.test")},
	}
	applyJudge(cases, observations, j, 1)
	if observations[0].JudgeScore != nil || observations[0].JudgeError != "" {
		t.Fatalf("oracle observation = %+v, want skipped", observations[0])
	}
	if observations[1].JudgeScore != nil || !strings.Contains(observations[1].JudgeError, "unknown case_id") {
		t.Fatalf("unknown case observation = %+v, want unknown case_id error", observations[1])
	}

	// A canceled/deadline context returns a typed timeout error rather than
	// hanging or crashing.
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(200 * time.Millisecond)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"{\"score\":0.5}"}}]}`))
	}))
	defer slow.Close()
	timeoutJudge := newLLMJudge(judgeConfig{Model: "m", BaseURL: slow.URL, APIKey: "k", Timeout: 10 * time.Millisecond})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	if _, err := timeoutJudge.score(ctx, cases[0], eval.Observation{Items: ranked("https://a.test")}); err == nil || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("timeout judge error = %v, want deadline exceeded", err)
	}
}

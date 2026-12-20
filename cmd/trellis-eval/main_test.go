package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jveko/trellis/internal/config"
	"github.com/jveko/trellis/internal/eval"
	"github.com/jveko/trellis/internal/provider"
)

func TestNormalizedStratum(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		raw  string
		want string
	}{
		{name: "empty", raw: "", want: "default"},
		{name: "spaces", raw: "   ", want: "default"},
		{name: "tabs and newlines", raw: "\t\n ", want: "default"},
		{name: "trimmed label", raw: " docs ", want: "docs"},
		{name: "already normalized", raw: "docs", want: "docs"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := normalizedStratum(tc.raw); got != tc.want {
				t.Fatalf("normalizedStratum(%q) = %q, want %q", tc.raw, got, tc.want)
			}
		})
	}
}

func TestRunStratumFilter(t *testing.T) {
	clearProviderEnv(t)

	cases := []struct {
		name        string
		casesJSONL  string
		stratum     string
		wantMatched bool
	}{
		{
			name:        "default matches blank stratum",
			casesJSONL:  `{"id":"a","query":"q","stratum":""}` + "\n",
			stratum:     "default",
			wantMatched: true,
		},
		{
			name:        "default does not match whitespace stratum",
			casesJSONL:  `{"id":"a","query":"q","stratum":" docs "}` + "\n",
			stratum:     "default",
			wantMatched: false,
		},
		{
			name:        "docs trims case stratum",
			casesJSONL:  `{"id":"a","query":"q","stratum":" docs "}` + "\n",
			stratum:     "docs",
			wantMatched: true,
		},
		{
			name:        "whitespace request matches docs stratum",
			casesJSONL:  `{"id":"a","query":"q","stratum":"docs"}` + "\n",
			stratum:     " docs ",
			wantMatched: true,
		},
		{
			name:        "docs does not match blank stratum",
			casesJSONL:  `{"id":"a","query":"q","stratum":""}` + "\n",
			stratum:     "docs",
			wantMatched: false,
		},
		{
			name:        "multiple normalized docs strata match",
			casesJSONL:  `{"id":"a","query":"q","stratum":" docs "}` + "\n" + `{"id":"b","query":"q","stratum":"docs"}` + "\n",
			stratum:     "docs",
			wantMatched: true,
		},
		{
			name:        "no matching stratum",
			casesJSONL:  `{"id":"a","query":"q","stratum":"news"}` + "\n",
			stratum:     "docs",
			wantMatched: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clearProviderEnv(t)
			path := filepath.Join(t.TempDir(), "cases.jsonl")
			if err := os.WriteFile(path, []byte(tc.casesJSONL), 0o644); err != nil {
				t.Fatalf("write cases: %v", err)
			}
			err := run([]string{"-cases", path, "-stratum", tc.stratum})
			if tc.wantMatched {
				if err == nil || !strings.Contains(err.Error(), "no providers with API keys configured") {
					t.Fatalf("run() error = %v, want provider configuration error after matching cases", err)
				}
				return
			}
			want := `no cases match stratum "` + tc.stratum + `"`
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("run() error = %v, want %q", err, want)
			}
		})
	}
}

func clearProviderEnv(t *testing.T) {
	t.Helper()
	for _, name := range []string{"TAVILY", "FIRECRAWL", "EXA", "EPOCHAL", "XAI", "BRAVE", "PARALLEL", "PERPLEXITY", "YOU"} {
		t.Setenv("TRELLIS_"+name+"_API_KEY", "")
		t.Setenv("TRELLIS_"+name+"_API_KEYS", "")
	}
}

type captureSearchProvider struct {
	name   string
	query  provider.SearchQuery
	output provider.SearchOutput
}

func (p *captureSearchProvider) Name() string { return p.name }

func (p *captureSearchProvider) Search(_ context.Context, q provider.SearchQuery) (provider.SearchOutput, error) {
	p.query = q
	return p.output, nil
}

func TestExecuteJobBaselineQuery(t *testing.T) {
	t.Parallel()
	stub := &captureSearchProvider{
		name: "tavily",
		output: provider.SearchOutput{
			Results: []provider.SearchResult{{Title: "t", URL: "https://example.com"}},
			Answer:  "answer",
		},
	}
	obs := executeJob(
		bakeOffJob{caseIndex: 0, policy: "tavily", provider: stub},
		eval.Case{ID: "case-1", Query: "q"},
		5,
		nil,
		time.Second,
	)

	if stub.query.Query != "q" {
		t.Fatalf("SearchQuery.Query = %q, want q", stub.query.Query)
	}
	if stub.query.MaxResults != 5 {
		t.Fatalf("SearchQuery.MaxResults = %d, want 5", stub.query.MaxResults)
	}
	if !stub.query.IncludeAnswer {
		t.Fatal("SearchQuery.IncludeAnswer = false, want true")
	}
	if !reflect.DeepEqual(stub.query.Sources, []string{"web"}) {
		t.Fatalf("SearchQuery.Sources = %v, want [web]", stub.query.Sources)
	}
	if obs.CaseID != "case-1" || obs.Provider != "tavily" || obs.Error != "" {
		t.Fatalf("observation identity = %+v, want case-1/tavily/no error", obs)
	}
	if len(obs.Items) != 1 || obs.Items[0].URL != "https://example.com" {
		t.Fatalf("observation items = %+v, want stub result", obs.Items)
	}
	if obs.Answer != "answer" {
		t.Fatalf("observation answer = %q, want answer", obs.Answer)
	}
}

func TestBuildProvidersIsolatesInstances(t *testing.T) {
	t.Parallel()
	cfg := config.Config{
		KeyReenableAfter:  time.Hour,
		XaiModel:          "grok-test",
		Tavily:            config.ProviderConfig{APIKeys: []string{"tavily-key"}},
		Firecrawl:         config.ProviderConfig{APIKeys: []string{"firecrawl-key"}},
		Exa:               config.ProviderConfig{APIKeys: []string{"exa-key"}},
		Epochal:           config.ProviderConfig{APIKeys: []string{"epochal-key"}},
		Xai:               config.ProviderConfig{APIKeys: []string{"xai-key"}},
		Brave:             config.ProviderConfig{APIKeys: []string{"brave-key"}},
		Parallel:          config.ProviderConfig{APIKeys: []string{"parallel-key"}},
		Perplexity:        config.ProviderConfig{APIKeys: []string{"perplexity-key"}},
		You:               config.ProviderConfig{APIKeys: []string{"you-key"}},
		Linkup:            config.ProviderConfig{APIKeys: []string{"linkup-key"}},
		Kagi:              config.ProviderConfig{APIKeys: []string{"kagi-key"}},
		Serper:            config.ProviderConfig{APIKeys: []string{"serper-key"}},
		SerpAPI:           config.ProviderConfig{APIKeys: []string{"serpapi-key"}},
		Searxng:           config.ProviderConfig{BaseURL: "https://searx.test"},
		ArxivEnabled:      true,
		SemanticScholar:   config.ProviderConfig{APIKeys: []string{"s2-key"}},
		PubmedEnabled:     true,
		SearxngCategories: []string{"general"},
	}
	baseline, err := buildProviders(cfg, knownProviders)
	if err != nil {
		t.Fatalf("first buildProviders() error = %v", err)
	}
	routed, err := buildProviders(cfg, knownProviders)
	if err != nil {
		t.Fatalf("second buildProviders() error = %v", err)
	}
	if len(baseline) != len(knownProviders) || len(routed) != len(knownProviders) {
		t.Fatalf("provider counts baseline=%d routed=%d, want %d each", len(baseline), len(routed), len(knownProviders))
	}
	for i, wantName := range knownProviders {
		if baseline[i].Name() != wantName || routed[i].Name() != wantName {
			t.Fatalf("provider[%d] names baseline=%q routed=%q, want %q", i, baseline[i].Name(), routed[i].Name(), wantName)
		}
		basePtr := reflect.ValueOf(baseline[i]).Pointer()
		routedPtr := reflect.ValueOf(routed[i]).Pointer()
		if basePtr == routedPtr {
			t.Fatalf("provider[%d] %q shared instance between baseline and routed (%#x)", i, wantName, basePtr)
		}
	}
}

func TestRunPriorityOutEndToEnd(t *testing.T) {
	clearProviderEnv(t)
	t.Setenv("TRELLIS_PROVIDER_PRIORITY", "")

	goldURL := "https://gold.test/answer"
	tavilySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/search" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"results":[{"title":"Wrong","url":"https://wrong.test/x","content":"distractor content"}],"answer":"wrong"}`))
	}))
	defer tavilySrv.Close()
	exaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/search":
			_, _ = w.Write([]byte(`{"results":[{"title":"Gold","url":"` + goldURL + `","text":"gold snippet","highlights":["gold snippet"]}]}`))
		case "/answer":
			_, _ = w.Write([]byte(`{"answer":"Paris"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer exaSrv.Close()

	t.Setenv("TRELLIS_TAVILY_API_KEY", "tavily-test-key")
	t.Setenv("TRELLIS_TAVILY_BASE_URL", tavilySrv.URL)
	t.Setenv("TRELLIS_EXA_API_KEY", "exa-test-key")
	t.Setenv("TRELLIS_EXA_BASE_URL", exaSrv.URL)

	dir := t.TempDir()
	casesPath := filepath.Join(dir, "cases.jsonl")
	outPath := filepath.Join(dir, "observations.jsonl")
	reportPath := filepath.Join(dir, "report.json")
	priorityPath := filepath.Join(dir, "priority.txt")
	casesJSONL := `{"id":"c1","query":"population of Tokyo","gold_urls":[{"url":"` + goldURL + `"}]}` + "\n"
	if err := os.WriteFile(casesPath, []byte(casesJSONL), 0o644); err != nil {
		t.Fatalf("write cases: %v", err)
	}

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
	if err := run([]string{
		"-cases", casesPath,
		"-out", outPath,
		"-report", reportPath,
		"-format", "json",
		"-priority-out", priorityPath,
		"-providers", "tavily,exa",
		"-concurrency", "1",
		"-timeout", "5s",
	}); err != nil {
		t.Fatalf("run() error = %v", err)
	}

	priorityData, err := os.ReadFile(priorityPath)
	if err != nil {
		t.Fatalf("read priority: %v", err)
	}
	if got, want := string(priorityData), "exa,tavily\n"; got != want {
		t.Fatalf("priority file = %q, want %q", got, want)
	}

	reportData, err := os.ReadFile(reportPath)
	if err != nil {
		t.Fatalf("read report: %v", err)
	}
	var report eval.Report
	if err := json.Unmarshal(reportData, &report); err != nil {
		t.Fatalf("unmarshal report: %v", err)
	}
	if len(report.Ranking) != 2 || report.Ranking[0].Provider != "exa" || report.Ranking[0].Rank != 1 ||
		report.Ranking[1].Provider != "tavily" || report.Ranking[1].Rank != 2 {
		t.Fatalf("report.Ranking = %+v, want exa then tavily", report.Ranking)
	}
	var rankedNames []string
	for _, rank := range report.Ranking {
		rankedNames = append(rankedNames, rank.Provider)
	}
	if got, want := strings.Join(rankedNames, ",")+"\n", string(priorityData); got != want {
		t.Fatalf("report ranking order = %q, priority file = %q, want match", got, want)
	}

	obsData, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatalf("read observations: %v", err)
	}
	observations, err := eval.LoadObservations(strings.NewReader(string(obsData)))
	if err != nil {
		t.Fatalf("LoadObservations() error = %v", err)
	}
	if len(observations) != 3 {
		t.Fatalf("observations = %d, want 3 (exa, tavily, trellis_routed)", len(observations))
	}
	byPolicy := make(map[string]eval.Observation, len(observations))
	for _, obs := range observations {
		byPolicy[obs.Provider] = obs
	}
	for _, name := range []string{"exa", "tavily", "trellis_routed"} {
		obs, ok := byPolicy[name]
		if !ok {
			t.Fatalf("missing %q observation in %+v", name, observations)
		}
		if obs.CaseID != "c1" || obs.Error != "" {
			t.Fatalf("%s observation = %+v, want case c1 with no error", name, obs)
		}
	}
	exaObs := byPolicy["exa"]
	if len(exaObs.Items) != 1 || exaObs.Items[0].URL != goldURL {
		t.Fatalf("exa items = %+v, want gold URL %q", exaObs.Items, goldURL)
	}
}

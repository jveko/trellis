// Command trellis-eval runs an offline provider bake-off: it fans a fixed
// case set out to every configured provider plus the Trellis routed policy,
// records raw results/latency/errors as JSONL observations, and prints or
// writes a scored comparison report.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/jveko/trellis/internal/config"
	"github.com/jveko/trellis/internal/eval"
	"github.com/jveko/trellis/internal/provider"
	"github.com/jveko/trellis/internal/provider/arxiv"
	"github.com/jveko/trellis/internal/provider/brave"
	"github.com/jveko/trellis/internal/provider/epochal"
	"github.com/jveko/trellis/internal/provider/exa"
	"github.com/jveko/trellis/internal/provider/firecrawl"
	"github.com/jveko/trellis/internal/provider/kagi"
	"github.com/jveko/trellis/internal/provider/linkup"
	"github.com/jveko/trellis/internal/provider/parallel"
	"github.com/jveko/trellis/internal/provider/perplexity"
	"github.com/jveko/trellis/internal/provider/pubmed"
	"github.com/jveko/trellis/internal/provider/searxng"
	"github.com/jveko/trellis/internal/provider/semanticscholar"
	"github.com/jveko/trellis/internal/provider/serpapi"
	"github.com/jveko/trellis/internal/provider/serper"
	"github.com/jveko/trellis/internal/provider/tavily"
	"github.com/jveko/trellis/internal/provider/xai"
	"github.com/jveko/trellis/internal/provider/you"
	"github.com/jveko/trellis/internal/search"
)

const (
	xaiTimeoutFloor = 25 * time.Second
	minMaxResults   = 1
	maxMaxResults   = 20
)

var knownProviders = []string{"tavily", "firecrawl", "exa", "epochal", "xai", "brave", "parallel", "perplexity", "you", "linkup", "kagi", "serper", "serpapi", "searxng", "arxiv", "semantic_scholar", "pubmed"}

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "trellis-eval:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	var (
		casesPath        string
		observationsPath string
		extractCasesPath string
		outPath          string
		reportPath       string
		priorityOut      string
		format           string
		providersCSV     string
		concurrency      int
		timeout          time.Duration
		stratum          string
		limit            int
		k                int
		judgeModel       string
		judgeBaseURL     string
		judgeTimeout     time.Duration
	)
	fs := flag.NewFlagSet("trellis-eval", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	fs.StringVar(&casesPath, "cases", "", "path to cases JSONL (required unless -extract-cases)")
	fs.StringVar(&observationsPath, "observations", "", "replay existing observations JSONL offline (no provider calls)")
	fs.StringVar(&extractCasesPath, "extract-cases", "", "path to extract cases JSONL (enables extraction evaluation mode)")
	fs.StringVar(&outPath, "out", "", "path to write observations JSONL")
	fs.StringVar(&reportPath, "report", "", "path to write the report")
	fs.StringVar(&priorityOut, "priority-out", "", "path to write benchmark-ranked provider priority (comma-separated)")
	fs.StringVar(&format, "format", "markdown", "report format: json|markdown")
	fs.StringVar(&providersCSV, "providers", "", "comma-separated provider/extractor names (default: all configured)")
	fs.IntVar(&concurrency, "concurrency", 4, "maximum concurrent provider/extractor/judge jobs")
	fs.DurationVar(&timeout, "timeout", 10*time.Second, "per-provider timeout (xai floor 25s)")
	fs.StringVar(&stratum, "stratum", "", "only run cases in this stratum")
	fs.IntVar(&limit, "limit", 0, "maximum cases to run (0 = all)")
	fs.IntVar(&k, "k", 10, "results requested per query when a case omits max_results")
	fs.StringVar(&judgeModel, "judge-model", "", "optional OpenAI-compatible judge model (empty disables)")
	fs.StringVar(&judgeBaseURL, "judge-base-url", "", "judge API base URL (default TRELLIS_NEWAPI_BASE_URL or https://ai.porsed.com/v1)")
	fs.DurationVar(&judgeTimeout, "judge-timeout", defaultJudgeTimeout, "per-observation judge timeout")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected arguments: %s", strings.Join(fs.Args(), " "))
	}

	format = strings.ToLower(strings.TrimSpace(format))
	if format != "markdown" && format != "json" {
		return fmt.Errorf("invalid -format %q (want json or markdown)", format)
	}
	if concurrency < 1 {
		return fmt.Errorf("invalid -concurrency %d (must be >= 1)", concurrency)
	}
	if timeout <= 0 {
		return fmt.Errorf("invalid -timeout %s (must be > 0)", timeout)
	}
	if limit < 0 {
		return fmt.Errorf("invalid -limit %d (must be >= 0)", limit)
	}
	if k < minMaxResults {
		return fmt.Errorf("invalid -k %d (must be >= %d)", k, minMaxResults)
	}
	if k > maxMaxResults {
		k = maxMaxResults
	}

	if strings.TrimSpace(extractCasesPath) != "" {
		if strings.TrimSpace(casesPath) != "" {
			return errors.New("-cases cannot be combined with -extract-cases")
		}
		if strings.TrimSpace(observationsPath) != "" {
			return errors.New("-observations cannot be combined with -extract-cases")
		}
		if strings.TrimSpace(judgeModel) != "" {
			return errors.New("-judge-model is not supported with -extract-cases")
		}
		if strings.TrimSpace(priorityOut) != "" {
			return errors.New("-priority-out is not supported with -extract-cases")
		}
		return runExtractMode(extractModeOptions{
			extractPath:  extractCasesPath,
			outPath:      outPath,
			reportPath:   reportPath,
			format:       format,
			providersCSV: providersCSV,
			concurrency:  concurrency,
			timeout:      timeout,
			stratum:      stratum,
			limit:        limit,
		})
	}

	if strings.TrimSpace(casesPath) == "" {
		return errors.New("-cases is required")
	}
	replay := strings.TrimSpace(observationsPath) != ""
	if replay {
		if strings.TrimSpace(judgeModel) != "" {
			return errors.New("-judge-model is not supported with -observations (replay is offline)")
		}
		if strings.TrimSpace(outPath) != "" {
			return errors.New("-out cannot be used with -observations")
		}
	}

	allCases, err := loadCasesFile(casesPath)
	if err != nil {
		return err
	}
	cases := allCases
	filtered := false
	if strings.TrimSpace(stratum) != "" {
		wantStratum := normalizedStratum(stratum)
		kept := cases[:0]
		for _, c := range cases {
			if normalizedStratum(c.Stratum) == wantStratum {
				kept = append(kept, c)
			}
		}
		cases = kept
		filtered = true
		if len(cases) == 0 {
			return fmt.Errorf("no cases match stratum %q", stratum)
		}
	}
	if limit > 0 && len(cases) > limit {
		cases = cases[:limit]
		filtered = true
	}
	if len(cases) == 0 {
		return eval.ErrNoCases
	}

	cfg, err := config.FromEnv()
	if err != nil {
		return err
	}

	if replay {
		observations, err := loadObservationsFile(observationsPath)
		if err != nil {
			return err
		}
		knownCases := make(map[string]struct{}, len(allCases))
		for _, c := range allCases {
			knownCases[c.ID] = struct{}{}
		}
		for i, obs := range observations {
			if _, ok := knownCases[obs.CaseID]; !ok {
				return fmt.Errorf("observation %d: unknown case_id %q", i, obs.CaseID)
			}
		}
		if filtered {
			selected := make(map[string]struct{}, len(cases))
			for _, c := range cases {
				selected[c.ID] = struct{}{}
			}
			kept := observations[:0]
			for _, obs := range observations {
				if _, ok := selected[obs.CaseID]; ok {
					kept = append(kept, obs)
				}
			}
			observations = kept
		}
		report, err := eval.ComputeReport(cases, observations, cfg.ProviderCosts)
		if err != nil {
			return err
		}
		return emitSearchReport(report, format, reportPath, priorityOut)
	}

	judgeCfg, err := resolveJudgeConfig(judgeModel, judgeBaseURL, judgeTimeout, os.Getenv)
	if err != nil {
		return err
	}
	var judge *llmJudge
	if judgeCfg.Model != "" {
		judge = newLLMJudge(judgeCfg)
	}

	names, err := selectProviderNames(providersCSV, cfg)
	if err != nil {
		return err
	}
	baselineProviders, err := buildProviders(cfg, names)
	if err != nil {
		return err
	}
	routedProviders, err := buildProviders(cfg, names)
	if err != nil {
		return err
	}

	effectiveMax := make([]int, len(cases))
	for i := range cases {
		if cases[i].MaxResultsExplicit() {
			effectiveMax[i] = cases[i].MaxResults
		} else {
			effectiveMax[i] = k
		}
		effectiveMax[i] = clampInt(effectiveMax[i], minMaxResults, maxMaxResults)
	}

	aggregator := search.NewAggregator(routedProviders, search.Options{
		Timeout:   timeout,
		CacheTTL:  0,
		Extractor: nil,
		Priority:  cfg.ProviderPriority,
	})

	observations := runBakeOff(cases, effectiveMax, baselineProviders, aggregator, timeout, concurrency)
	if judge != nil {
		applyJudge(cases, observations, judge, concurrency)
	}

	report, err := eval.ComputeReport(cases, observations, cfg.ProviderCosts)
	if err != nil {
		return err
	}
	if outPath != "" {
		if err := writeObservationsFile(outPath, observations); err != nil {
			return err
		}
	}
	return emitSearchReport(report, format, reportPath, priorityOut)
}

func emitSearchReport(report *eval.Report, format, reportPath, priorityOut string) error {
	if priorityOut != "" {
		names := make([]string, 0, len(report.Ranking))
		for _, rank := range report.Ranking {
			names = append(names, rank.Provider)
		}
		if err := os.WriteFile(priorityOut, []byte(strings.Join(names, ",")+"\n"), 0o644); err != nil {
			return fmt.Errorf("write priority: %w", err)
		}
	}
	var rendered []byte
	var err error
	switch format {
	case "json":
		rendered, err = renderJSON(report)
		if err != nil {
			return err
		}
	default:
		rendered = []byte(eval.FormatMarkdown(report))
	}
	return emitRendered(rendered, reportPath)
}

func renderJSON(value any) ([]byte, error) {
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(data, '\n'), nil
}

func emitRendered(rendered []byte, reportPath string) error {
	if reportPath != "" {
		if err := os.WriteFile(reportPath, rendered, 0o644); err != nil {
			return fmt.Errorf("write report: %w", err)
		}
	}
	if _, err := os.Stdout.Write(rendered); err != nil {
		return err
	}
	return nil
}

func loadObservationsFile(path string) ([]eval.Observation, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open observations: %w", err)
	}
	defer func() { _ = f.Close() }()
	observations, err := eval.LoadObservations(f)
	if err != nil {
		return nil, fmt.Errorf("load observations: %w", err)
	}
	return observations, nil
}

func normalizedStratum(raw string) string {
	if trimmed := strings.TrimSpace(raw); trimmed != "" {
		return trimmed
	}
	return "default"
}

func loadCasesFile(path string) ([]eval.Case, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open cases: %w", err)
	}
	defer func() { _ = f.Close() }()
	cases, err := eval.LoadCases(f)
	if err != nil {
		return nil, fmt.Errorf("load cases: %w", err)
	}
	return cases, nil
}

func selectProviderNames(csv string, cfg config.Config) ([]string, error) {
	if strings.TrimSpace(csv) == "" {
		return configuredProviderNames(cfg), nil
	}
	wanted := make(map[string]struct{})
	for _, raw := range strings.Split(csv, ",") {
		name := strings.ToLower(strings.TrimSpace(raw))
		if name == "" {
			continue
		}
		if !isKnownProvider(name) {
			return nil, fmt.Errorf("unknown provider %q", name)
		}
		wanted[name] = struct{}{}
	}
	if len(wanted) == 0 {
		return nil, errors.New("-providers must name at least one provider")
	}
	out := make([]string, 0, len(wanted))
	for _, name := range knownProviders {
		if _, ok := wanted[name]; ok {
			out = append(out, name)
		}
	}
	return out, nil
}

func configuredProviderNames(cfg config.Config) []string {
	out := make([]string, 0, len(knownProviders))
	for _, name := range knownProviders {
		if len(providerKeys(cfg, name)) > 0 {
			out = append(out, name)
		}
	}
	return out
}

func providerKeys(cfg config.Config, name string) []string {
	switch name {
	case "tavily":
		return cfg.Tavily.APIKeys
	case "firecrawl":
		return cfg.Firecrawl.APIKeys
	case "exa":
		return cfg.Exa.APIKeys
	case "epochal":
		return cfg.Epochal.APIKeys
	case "xai":
		return cfg.Xai.APIKeys
	case "brave":
		return cfg.Brave.APIKeys
	case "parallel":
		return cfg.Parallel.APIKeys
	case "perplexity":
		return cfg.Perplexity.APIKeys
	case "you":
		return cfg.You.APIKeys
	case "linkup":
		return cfg.Linkup.APIKeys
	case "kagi":
		return cfg.Kagi.APIKeys
	case "serper":
		return cfg.Serper.APIKeys
	case "serpapi":
		return cfg.SerpAPI.APIKeys
	case "searxng":
		if strings.TrimSpace(cfg.Searxng.BaseURL) != "" {
			return []string{"keyless"}
		}
		return nil
	case "arxiv":
		if cfg.ArxivEnabled {
			return []string{"keyless"}
		}
		return nil
	case "semantic_scholar":
		return cfg.SemanticScholar.APIKeys
	case "pubmed":
		if cfg.PubmedEnabled {
			if len(cfg.Pubmed.APIKeys) > 0 {
				return cfg.Pubmed.APIKeys
			}
			return []string{"keyless"}
		}
		return nil
	default:
		return nil
	}
}

func isKnownProvider(name string) bool {
	for _, known := range knownProviders {
		if name == known {
			return true
		}
	}
	return false
}

func buildProviders(cfg config.Config, names []string) ([]provider.SearchProvider, error) {
	client := provider.NewHTTPClient()
	out := make([]provider.SearchProvider, 0, len(names))
	for _, name := range names {
		switch name {
		case "tavily":
			if len(cfg.Tavily.APIKeys) == 0 {
				continue
			}
			out = append(out, tavily.New(tavily.Config{
				APIKeys:       cfg.Tavily.APIKeys,
				BaseURL:       cfg.Tavily.BaseURL,
				Client:        client,
				ReenableAfter: cfg.KeyReenableAfter,
			}))
		case "firecrawl":
			if len(cfg.Firecrawl.APIKeys) == 0 {
				continue
			}
			out = append(out, firecrawl.New(firecrawl.Config{
				APIKeys:       cfg.Firecrawl.APIKeys,
				BaseURL:       cfg.Firecrawl.BaseURL,
				Client:        client,
				ReenableAfter: cfg.KeyReenableAfter,
			}))
		case "exa":
			if len(cfg.Exa.APIKeys) == 0 {
				continue
			}
			out = append(out, exa.New(exa.Config{
				APIKeys:       cfg.Exa.APIKeys,
				BaseURL:       cfg.Exa.BaseURL,
				Client:        client,
				ReenableAfter: cfg.KeyReenableAfter,
			}))
		case "epochal":
			if len(cfg.Epochal.APIKeys) == 0 {
				continue
			}
			out = append(out, epochal.New(epochal.Config{
				APIKeys:       cfg.Epochal.APIKeys,
				BaseURL:       cfg.Epochal.BaseURL,
				Client:        client,
				ReenableAfter: cfg.KeyReenableAfter,
			}))
		case "xai":
			if len(cfg.Xai.APIKeys) == 0 {
				continue
			}
			out = append(out, xai.New(xai.Config{
				APIKeys:       cfg.Xai.APIKeys,
				BaseURL:       cfg.Xai.BaseURL,
				Client:        client,
				Model:         cfg.XaiModel,
				ReenableAfter: cfg.KeyReenableAfter,
			}))
		case "brave":
			if len(cfg.Brave.APIKeys) == 0 {
				continue
			}
			out = append(out, brave.New(brave.Config{
				APIKeys:       cfg.Brave.APIKeys,
				BaseURL:       cfg.Brave.BaseURL,
				Client:        client,
				ReenableAfter: cfg.KeyReenableAfter,
			}))
		case "parallel":
			if len(cfg.Parallel.APIKeys) == 0 {
				continue
			}
			out = append(out, parallel.New(parallel.Config{
				APIKeys:       cfg.Parallel.APIKeys,
				BaseURL:       cfg.Parallel.BaseURL,
				Client:        client,
				ReenableAfter: cfg.KeyReenableAfter,
			}))
		case "perplexity":
			if len(cfg.Perplexity.APIKeys) == 0 {
				continue
			}
			out = append(out, perplexity.New(perplexity.Config{
				APIKeys:       cfg.Perplexity.APIKeys,
				BaseURL:       cfg.Perplexity.BaseURL,
				Client:        client,
				ReenableAfter: cfg.KeyReenableAfter,
			}))
		case "you":
			if len(cfg.You.APIKeys) == 0 {
				continue
			}
			out = append(out, you.New(you.Config{
				APIKeys:       cfg.You.APIKeys,
				BaseURL:       cfg.You.BaseURL,
				Client:        client,
				ReenableAfter: cfg.KeyReenableAfter,
			}))
		case "linkup":
			if len(cfg.Linkup.APIKeys) == 0 {
				continue
			}
			out = append(out, linkup.New(linkup.Config{
				APIKeys:       cfg.Linkup.APIKeys,
				BaseURL:       cfg.Linkup.BaseURL,
				Client:        client,
				ReenableAfter: cfg.KeyReenableAfter,
			}))
		case "kagi":
			if len(cfg.Kagi.APIKeys) == 0 {
				continue
			}
			out = append(out, kagi.New(kagi.Config{
				APIKeys:       cfg.Kagi.APIKeys,
				BaseURL:       cfg.Kagi.BaseURL,
				Client:        client,
				ReenableAfter: cfg.KeyReenableAfter,
			}))
		case "serper":
			if len(cfg.Serper.APIKeys) == 0 {
				continue
			}
			out = append(out, serper.New(serper.Config{
				APIKeys:       cfg.Serper.APIKeys,
				BaseURL:       cfg.Serper.BaseURL,
				Client:        client,
				ReenableAfter: cfg.KeyReenableAfter,
			}))
		case "serpapi":
			if len(cfg.SerpAPI.APIKeys) == 0 {
				continue
			}
			out = append(out, serpapi.New(serpapi.Config{
				APIKeys:       cfg.SerpAPI.APIKeys,
				BaseURL:       cfg.SerpAPI.BaseURL,
				Client:        client,
				ReenableAfter: cfg.KeyReenableAfter,
			}))
		case "searxng":
			if strings.TrimSpace(cfg.Searxng.BaseURL) == "" {
				continue
			}
			out = append(out, searxng.New(searxng.Config{
				BaseURL:    cfg.Searxng.BaseURL,
				Username:   cfg.SearxngUsername,
				Password:   cfg.SearxngPassword,
				Categories: cfg.SearxngCategories,
				Language:   cfg.SearxngLanguage,
				SafeSearch: cfg.SearxngSafeSearch,
				MaxPages:   cfg.SearxngMaxPages,
				Client:     client,
			}))
		case "arxiv":
			if !cfg.ArxivEnabled {
				continue
			}
			out = append(out, arxiv.New(arxiv.Config{BaseURL: cfg.Arxiv.BaseURL, Client: client}))
		case "semantic_scholar":
			if len(cfg.SemanticScholar.APIKeys) == 0 {
				continue
			}
			out = append(out, semanticscholar.New(semanticscholar.Config{
				APIKeys:       cfg.SemanticScholar.APIKeys,
				BaseURL:       cfg.SemanticScholar.BaseURL,
				Client:        client,
				ReenableAfter: cfg.KeyReenableAfter,
			}))
		case "pubmed":
			if !cfg.PubmedEnabled {
				continue
			}
			out = append(out, pubmed.New(pubmed.Config{
				APIKeys:       cfg.Pubmed.APIKeys,
				BaseURL:       cfg.Pubmed.BaseURL,
				Client:        client,
				ReenableAfter: cfg.KeyReenableAfter,
				Tool:          cfg.PubmedTool,
				Email:         cfg.PubmedEmail,
			}))
		}
	}
	if len(out) == 0 {
		return nil, errors.New("no providers with API keys configured (set TRELLIS_<NAME>_API_KEY or enable TRELLIS_ARXIV_ENABLED, TRELLIS_PUBMED_ENABLED, TRELLIS_SEARXNG_BASE_URL)")
	}
	return out, nil
}

type bakeOffJob struct {
	caseIndex int
	policy    string
	provider  provider.SearchProvider
}

func runBakeOff(cases []eval.Case, effectiveMax []int, providers []provider.SearchProvider, aggregator *search.Aggregator, timeout time.Duration, concurrency int) []eval.Observation {
	jobs := make([]bakeOffJob, 0, len(cases)*(len(providers)+1))
	for i := range cases {
		for _, p := range providers {
			jobs = append(jobs, bakeOffJob{caseIndex: i, policy: p.Name(), provider: p})
		}
		jobs = append(jobs, bakeOffJob{caseIndex: i, policy: eval.PolicyTrellisRouted})
	}

	observations := make([]eval.Observation, len(jobs))
	workers := concurrency
	if workers > len(jobs) {
		workers = len(jobs)
	}
	if workers < 1 {
		return observations
	}

	jobCh := make(chan int)
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for idx := range jobCh {
				job := jobs[idx]
				observations[idx] = executeJob(job, cases[job.caseIndex], effectiveMax[job.caseIndex], aggregator, timeout)
			}
		}()
	}
	for i := range jobs {
		jobCh <- i
	}
	close(jobCh)
	wg.Wait()
	return observations
}

func executeJob(job bakeOffJob, c eval.Case, maxResults int, aggregator *search.Aggregator, timeout time.Duration) eval.Observation {
	if job.policy == eval.PolicyTrellisRouted {
		start := time.Now()
		resp, err := aggregator.Search(context.Background(), search.Request{
			Query:      c.Query,
			MaxResults: maxResults,
		})
		latency := elapsedMS(start)
		obs := eval.Observation{
			CaseID:    c.ID,
			Provider:  eval.PolicyTrellisRouted,
			LatencyMS: latency,
			Timestamp: time.Now().UTC(),
		}
		if err != nil {
			obs.Error = err.Error()
			return obs
		}
		obs.Items = resp.Results
		obs.Answer = resp.Answer
		obs.ProviderUsed = resp.ProviderUsed
		return obs
	}

	attemptTimeout := timeout
	if strings.EqualFold(job.policy, "xai") && attemptTimeout < xaiTimeoutFloor {
		attemptTimeout = xaiTimeoutFloor
	}
	ctx, cancel := context.WithTimeout(context.Background(), attemptTimeout)
	defer cancel()
	start := time.Now()
	out, err := job.provider.Search(ctx, provider.SearchQuery{
		Query:         c.Query,
		MaxResults:    maxResults,
		IncludeAnswer: true,
		Sources:       provider.StringList{"web"},
	})
	latency := elapsedMS(start)
	obs := eval.Observation{
		CaseID:    c.ID,
		Provider:  job.policy,
		LatencyMS: latency,
		Timestamp: time.Now().UTC(),
	}
	if err != nil {
		obs.Error = err.Error()
		return obs
	}
	obs.Items = out.Results
	obs.Answer = out.Answer
	return obs
}

func elapsedMS(start time.Time) float64 {
	return float64(time.Since(start)) / float64(time.Millisecond)
}

func writeObservationsFile(path string, observations []eval.Observation) error {
	f, err := os.Create(path)
	if err != nil {
		return fmt.Errorf("create observations: %w", err)
	}
	if err := eval.WriteObservationsJSONL(f, observations); err != nil {
		_ = f.Close()
		return fmt.Errorf("write observations: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("close observations: %w", err)
	}
	return nil
}

func clampInt(value, minValue, maxValue int) int {
	if value < minValue {
		return minValue
	}
	if value > maxValue {
		return maxValue
	}
	return value
}

package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/jveko/trellis/internal/config"
	"github.com/jveko/trellis/internal/eval"
	"github.com/jveko/trellis/internal/provider"
	"github.com/jveko/trellis/internal/provider/apify"
	"github.com/jveko/trellis/internal/provider/brightdata"
	"github.com/jveko/trellis/internal/provider/epochal"
	"github.com/jveko/trellis/internal/provider/exa"
	"github.com/jveko/trellis/internal/provider/firecrawl"
	"github.com/jveko/trellis/internal/provider/jina"
	"github.com/jveko/trellis/internal/provider/kagi"
	"github.com/jveko/trellis/internal/provider/linkup"
	"github.com/jveko/trellis/internal/provider/native"
	"github.com/jveko/trellis/internal/provider/nimble"
	"github.com/jveko/trellis/internal/provider/parallel"
	"github.com/jveko/trellis/internal/provider/perplexity"
	"github.com/jveko/trellis/internal/provider/tavily"
	"github.com/jveko/trellis/internal/provider/you"
)

const (
	defaultExtractMaxChars = 8000
	nativeExtractorName    = "native"
)

// knownExtractors lists extractor names in construction/display order. Native
// is always included; API extractors are added when configured.
var knownExtractors = []string{"native", "firecrawl", "parallel", "you", "nimble", "brightdata", "jina", "exa", "epochal", "tavily", "apify", "linkup", "kagi", "perplexity"}

type namedExtractor struct {
	name      string
	extractor provider.ExtractProvider
}

type extractModeOptions struct {
	extractPath  string
	outPath      string
	reportPath   string
	format       string
	providersCSV string
	concurrency  int
	timeout      time.Duration
	stratum      string
	limit        int
}

func runExtractMode(opts extractModeOptions) error {
	cases, err := loadExtractCasesFile(opts.extractPath)
	if err != nil {
		return err
	}
	if strings.TrimSpace(opts.stratum) != "" {
		wantStratum := normalizedStratum(opts.stratum)
		filtered := cases[:0]
		for _, c := range cases {
			if normalizedStratum(c.Stratum) == wantStratum {
				filtered = append(filtered, c)
			}
		}
		cases = filtered
		if len(cases) == 0 {
			return fmt.Errorf("no extract cases match stratum %q", opts.stratum)
		}
	}
	if opts.limit > 0 && len(cases) > opts.limit {
		cases = cases[:opts.limit]
	}
	if len(cases) == 0 {
		return eval.ErrNoCases
	}

	cfg, err := config.FromEnv()
	if err != nil {
		return err
	}
	extractors, err := buildExtractors(cfg, opts.providersCSV)
	if err != nil {
		return err
	}
	observations := runExtractBakeOff(cases, extractors, opts.timeout, opts.concurrency)
	report, err := eval.ComputeExtractReport(cases, observations)
	if err != nil {
		return err
	}
	if opts.outPath != "" {
		if err := writeExtractObservationsFile(opts.outPath, observations); err != nil {
			return err
		}
	}
	var rendered []byte
	switch opts.format {
	case "json":
		rendered, err = renderJSON(report)
		if err != nil {
			return err
		}
	default:
		rendered = []byte(eval.FormatExtractMarkdown(report))
	}
	if err := emitRendered(rendered, opts.reportPath); err != nil {
		return err
	}
	return nil
}

func loadExtractCasesFile(path string) ([]eval.ExtractCase, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open extract cases: %w", err)
	}
	defer func() { _ = f.Close() }()
	cases, err := eval.LoadExtractCases(f)
	if err != nil {
		return nil, fmt.Errorf("load extract cases: %w", err)
	}
	return cases, nil
}

// buildExtractors constructs native plus every configured API extractor that
// supports extraction, using the same provider config and constructors as the
// server. When providersCSV is non-empty it filters API extractors by name;
// native is always included.
func buildExtractors(cfg config.Config, providersCSV string) ([]namedExtractor, error) {
	wanted, err := selectExtractorNames(providersCSV)
	if err != nil {
		return nil, err
	}
	include := func(name string) bool {
		if name == nativeExtractorName {
			return true
		}
		if wanted == nil {
			return true
		}
		_, ok := wanted[name]
		return ok
	}

	client := provider.NewHTTPClient()
	out := make([]namedExtractor, 0, len(knownExtractors))
	if include(nativeExtractorName) {
		out = append(out, namedExtractor{
			name: nativeExtractorName,
			extractor: native.New(native.Config{
				AllowPrivateIPs: cfg.AllowPrivateIPs,
				AllowedDomains:  cfg.NativeAllowedDomains,
			}),
		})
	}
	if include("firecrawl") && len(cfg.Firecrawl.APIKeys) > 0 {
		out = append(out, namedExtractor{
			name: "firecrawl",
			extractor: firecrawl.New(firecrawl.Config{
				APIKeys:       cfg.Firecrawl.APIKeys,
				BaseURL:       cfg.Firecrawl.BaseURL,
				Client:        client,
				ReenableAfter: cfg.KeyReenableAfter,
			}),
		})
	}
	if include("parallel") && len(cfg.Parallel.APIKeys) > 0 {
		out = append(out, namedExtractor{
			name: "parallel",
			extractor: parallel.New(parallel.Config{
				APIKeys:       cfg.Parallel.APIKeys,
				BaseURL:       cfg.Parallel.BaseURL,
				Client:        client,
				ReenableAfter: cfg.KeyReenableAfter,
			}),
		})
	}
	if include("you") && len(cfg.You.APIKeys) > 0 {
		out = append(out, namedExtractor{
			name: "you",
			extractor: you.New(you.Config{
				APIKeys:       cfg.You.APIKeys,
				BaseURL:       cfg.You.BaseURL,
				Client:        client,
				ReenableAfter: cfg.KeyReenableAfter,
			}),
		})
	}
	if include("exa") && len(cfg.Exa.APIKeys) > 0 {
		out = append(out, namedExtractor{
			name: "exa",
			extractor: exa.New(exa.Config{
				APIKeys:       cfg.Exa.APIKeys,
				BaseURL:       cfg.Exa.BaseURL,
				Client:        client,
				ReenableAfter: cfg.KeyReenableAfter,
			}),
		})
	}
	if include("epochal") && len(cfg.Epochal.APIKeys) > 0 {
		out = append(out, namedExtractor{
			name: "epochal",
			extractor: epochal.New(epochal.Config{
				APIKeys:       cfg.Epochal.APIKeys,
				BaseURL:       cfg.Epochal.BaseURL,
				Client:        client,
				ReenableAfter: cfg.KeyReenableAfter,
			}),
		})
	}
	if include("tavily") && len(cfg.Tavily.APIKeys) > 0 {
		out = append(out, namedExtractor{
			name: "tavily",
			extractor: tavily.New(tavily.Config{
				APIKeys:       cfg.Tavily.APIKeys,
				BaseURL:       cfg.Tavily.BaseURL,
				Client:        client,
				ReenableAfter: cfg.KeyReenableAfter,
			}),
		})
	}
	if include("perplexity") && len(cfg.Perplexity.APIKeys) > 0 {
		out = append(out, namedExtractor{
			name: "perplexity",
			extractor: perplexity.New(perplexity.Config{
				APIKeys:       cfg.Perplexity.APIKeys,
				BaseURL:       cfg.Perplexity.BaseURL,
				Client:        client,
				ReenableAfter: cfg.KeyReenableAfter,
			}),
		})
	}
	if include("nimble") && len(cfg.Nimble.APIKeys) > 0 {
		out = append(out, namedExtractor{
			name: "nimble",
			extractor: nimble.New(nimble.Config{
				APIKeys:       cfg.Nimble.APIKeys,
				BaseURL:       cfg.Nimble.BaseURL,
				Client:        client,
				ReenableAfter: cfg.KeyReenableAfter,
			}),
		})
	}
	if include("brightdata") && len(cfg.BrightData.APIKeys) > 0 && strings.TrimSpace(cfg.BrightDataZone) != "" {
		out = append(out, namedExtractor{
			name: "brightdata",
			extractor: brightdata.New(brightdata.Config{
				APIKeys:       cfg.BrightData.APIKeys,
				BaseURL:       cfg.BrightData.BaseURL,
				Client:        client,
				ReenableAfter: cfg.KeyReenableAfter,
				Zone:          cfg.BrightDataZone,
			}),
		})
	}
	if include("jina") && (len(cfg.Jina.APIKeys) > 0 || cfg.JinaKeyless) {
		out = append(out, namedExtractor{
			name: "jina",
			extractor: jina.New(jina.Config{
				APIKeys:       cfg.Jina.APIKeys,
				BaseURL:       cfg.Jina.BaseURL,
				Client:        client,
				ReenableAfter: cfg.KeyReenableAfter,
				Keyless:       cfg.JinaKeyless,
			}),
		})
	}
	if include("apify") && len(cfg.Apify.APIKeys) > 0 {
		out = append(out, namedExtractor{
			name: "apify",
			extractor: apify.New(apify.Config{
				APIKeys:       cfg.Apify.APIKeys,
				BaseURL:       cfg.Apify.BaseURL,
				Client:        client,
				ReenableAfter: cfg.KeyReenableAfter,
			}),
		})
	}
	if include("linkup") && len(cfg.Linkup.APIKeys) > 0 {
		out = append(out, namedExtractor{
			name: "linkup",
			extractor: linkup.New(linkup.Config{
				APIKeys:       cfg.Linkup.APIKeys,
				BaseURL:       cfg.Linkup.BaseURL,
				Client:        client,
				ReenableAfter: cfg.KeyReenableAfter,
			}),
		})
	}
	if include("kagi") && len(cfg.Kagi.APIKeys) > 0 {
		out = append(out, namedExtractor{
			name: "kagi",
			extractor: kagi.New(kagi.Config{
				APIKeys:       cfg.Kagi.APIKeys,
				BaseURL:       cfg.Kagi.BaseURL,
				Client:        client,
				ReenableAfter: cfg.KeyReenableAfter,
			}),
		})
	}
	return out, nil
}

func selectExtractorNames(csv string) (map[string]struct{}, error) {
	if strings.TrimSpace(csv) == "" {
		return nil, nil
	}
	wanted := make(map[string]struct{})
	for _, raw := range strings.Split(csv, ",") {
		name := strings.ToLower(strings.TrimSpace(raw))
		if name == "" {
			continue
		}
		if !isKnownExtractor(name) {
			return nil, fmt.Errorf("unknown extractor %q", name)
		}
		wanted[name] = struct{}{}
	}
	if len(wanted) == 0 {
		return nil, errors.New("-providers must name at least one extractor")
	}
	return wanted, nil
}

func isKnownExtractor(name string) bool {
	for _, known := range knownExtractors {
		if name == known {
			return true
		}
	}
	return false
}

type extractJob struct {
	caseIndex int
	extractor namedExtractor
}

func runExtractBakeOff(cases []eval.ExtractCase, extractors []namedExtractor, timeout time.Duration, concurrency int) []eval.ExtractObservation {
	jobs := make([]extractJob, 0, len(cases)*len(extractors))
	for i := range cases {
		for _, ex := range extractors {
			jobs = append(jobs, extractJob{caseIndex: i, extractor: ex})
		}
	}
	observations := make([]eval.ExtractObservation, len(jobs))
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
				observations[idx] = executeExtractJob(cases[job.caseIndex], job.extractor, timeout)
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

func executeExtractJob(c eval.ExtractCase, ex namedExtractor, timeout time.Duration) eval.ExtractObservation {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	start := time.Now()
	result, err := ex.extractor.Extract(ctx, provider.ExtractQuery{
		URL:             c.URL,
		MaxChars:        defaultExtractMaxChars,
		Formats:         []string{"markdown"},
		OnlyMainContent: true,
	})
	latency := elapsedMS(start)
	obs := eval.ExtractObservation{
		CaseID:    c.ID,
		Extractor: ex.name,
		URL:       c.URL,
		LatencyMS: latency,
		Timestamp: time.Now().UTC(),
	}
	if err != nil {
		code, status, retryable := classifyExtractError(err)
		obs.Error = err.Error()
		obs.ErrorCode = code
		obs.HTTPStatus = status
		obs.Retryable = retryable
		return obs
	}
	content := result.Content
	if strings.TrimSpace(content) == "" {
		obs.Error = "empty content"
		obs.ErrorCode = "empty_content"
		return obs
	}
	obs.Success = true
	obs.ContentRunes = utf8.RuneCountInString(content)
	return obs
}

func classifyExtractError(err error) (code string, status int, retryable bool) {
	if err == nil {
		return "", 0, false
	}
	switch {
	case errors.Is(err, native.ErrBlockedAddress):
		return "blocked_address", 0, false
	case errors.Is(err, native.ErrDomainNotAllowed):
		return "domain_not_allowed", 0, false
	}
	info := provider.ClassifyError(err)
	code = string(info.Code)
	if code == "" {
		code = string(provider.ErrorCodeUnknown)
	}
	if info.Code == provider.ErrorCodeUnknown {
		lower := strings.ToLower(err.Error())
		if strings.Contains(lower, "invalid url") || strings.Contains(lower, "url scheme") || strings.Contains(lower, "url must") {
			code = "invalid_url"
		}
	}
	return code, info.StatusCode, info.Retryable
}

func writeExtractObservationsFile(path string, observations []eval.ExtractObservation) error {
	f, err := os.Create(path)
	if err != nil {
		return fmt.Errorf("create extract observations: %w", err)
	}
	if err := eval.WriteExtractObservationsJSONL(f, observations); err != nil {
		_ = f.Close()
		return fmt.Errorf("write extract observations: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("close extract observations: %w", err)
	}
	return nil
}

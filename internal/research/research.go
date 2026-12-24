// Package research orchestrates web search with top-page extraction under a
// single wall-clock budget.
package research

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"

	"github.com/jveko/trellis/internal/cache"
	"github.com/jveko/trellis/internal/cursor"
	"github.com/jveko/trellis/internal/extract"
	"github.com/jveko/trellis/internal/provider"
	"github.com/jveko/trellis/internal/search"
)

var (
	// ErrInvalidCursor is returned when a pagination cursor is malformed or
	// does not match the request query.
	ErrInvalidCursor = errors.New("invalid cursor")
	// ErrCursorExpired is returned when a cursor or its cached page snapshot
	// has expired.
	ErrCursorExpired = errors.New("cursor expired")
	// ErrSynthesisUnavailable is returned when synthesis is requested without
	// a configured synthesizer.
	ErrSynthesisUnavailable = errors.New("research synthesis unavailable")
	// ErrEmptyQuery is returned when a fresh request has a blank query.
	ErrEmptyQuery = errors.New("query must not be empty")
	// ErrUnsupportedMode is returned when a fresh request asks for a mode that
	// research does not support. ModeError unwraps to this sentinel.
	ErrUnsupportedMode = errors.New("unsupported research mode")
	// ErrInvalidStrategy is returned when a fresh request asks for a strategy
	// that research does not support. StrategyError unwraps to this sentinel.
	ErrInvalidStrategy = errors.New("invalid research strategy")
	// ErrSynthesizeWithCursor is returned when a paginated continuation also
	// requests synthesis.
	ErrSynthesizeWithCursor = errors.New("cannot synthesize with cursor")
)

// ModeError reports a research mode that is not available.
type ModeError struct {
	Mode string
}

func (e *ModeError) Error() string {
	if e.Mode == "social" {
		return "social research is not available"
	}
	return fmt.Sprintf("unsupported research mode %q", e.Mode)
}

// Unwrap exposes ErrUnsupportedMode for errors.Is.
func (e *ModeError) Unwrap() error { return ErrUnsupportedMode }

// StrategyError reports a research strategy that is not available.
type StrategyError struct {
	Strategy string
}

func (e *StrategyError) Error() string {
	return fmt.Sprintf("invalid research strategy %q", e.Strategy)
}

// Unwrap exposes ErrInvalidStrategy for errors.Is.
func (e *StrategyError) Unwrap() error { return ErrInvalidStrategy }

// InvalidContinuationError reports a continuation request that combines a
// cursor with fields that only apply to fresh research calls.
type InvalidContinuationError struct {
	Param    string
	Message  string
	HintText string
}

func (e *InvalidContinuationError) Error() string {
	if e == nil {
		return ""
	}
	return e.Message
}

// Hint returns the actionable next step for an invalid continuation request.
func (e *InvalidContinuationError) Hint() string {
	if e == nil {
		return ""
	}
	return e.HintText
}

const continuationHint = "when paginating, send only cursor and optionally the matching query"

func validateContinuationFields(req Request) error {
	fields := []struct {
		name string
		set  bool
	}{
		{"web_max_results", req.WebMaxResults != 0},
		{"scrape_top_n", req.ScrapeTopN != 0},
		{"mode", req.Mode != ""},
		{"intent", req.Intent != ""},
		{"strategy", req.Strategy != ""},
		{"include_domains", len(req.IncludeDomains) > 0},
		{"exclude_domains", len(req.ExcludeDomains) > 0},
		{"from_date", req.FromDate != ""},
		{"to_date", req.ToDate != ""},
		{"page_size", req.PageSize != 0},
		{"max_page_chars", req.MaxPageChars != 0},
	}
	for _, field := range fields {
		if field.set {
			return &InvalidContinuationError{
				Param:    field.name,
				Message:  field.name + " cannot be combined with cursor",
				HintText: continuationHint,
			}
		}
	}
	return nil
}

const (
	defaultWebMaxResults = 5
	maxWebResults        = 20
	defaultScrapeTopN    = 1
	maxScrapeTopN        = 10

	researchBudget    = 60 * time.Second
	researchReserve   = 2 * time.Second
	minScrapeBudget   = 5 * time.Second
	scrapeConcurrency = 4
	scrapeMaxChars    = 50000
	excerptMaxRunes   = 300
	maxErrorRunes     = 256

	researchTimeoutError         = "Research timed out after 60s"
	researchTimeoutSummary       = "Research timed out after 60s; returning web results without scrapes"
	researchPartialScrapeSummary = "Research timed out after 60s; returning web results with partial scrapes"
	scrapeSkippedError           = "Scrape skipped: research time budget nearly exhausted"
	scrapeSkippedSummary         = "Research time budget nearly exhausted; some pages were not scraped"
	scrapePhaseTimeoutError      = "Scrape timed out under research budget"

	defaultPageSize          = 5
	minPageSize              = 1
	maxPageSize              = 10
	defaultPageCacheCapacity = 128
	cursorTTL                = 120 * time.Second
	pageCacheTTL             = 120 * time.Second
	maxSynthesisSources      = 20
	progressTotal            = 3
	progressStepSearching    = 0
	progressStepScraping     = 1
	progressStepEvidence     = 2
	progressStepComplete     = 3
	progressMessageSearching = "Searching web"
	progressMessageScraping  = "Scraping top pages"
	progressMessageEvidence  = "Building evidence"
	progressMessageComplete  = "Research complete"
)

// researchDeadlineError preserves the stable research timeout message while
// allowing errors.Is(err, context.DeadlineExceeded) for callers.
type researchDeadlineError struct{}

func (researchDeadlineError) Error() string { return researchTimeoutError }
func (researchDeadlineError) Unwrap() error { return context.DeadlineExceeded }

// Searcher runs one aggregated search leg.
type Searcher interface {
	Search(ctx context.Context, req search.Request) (*search.Response, error)
}

// Extractor extracts readable content for a single URL.
type Extractor interface {
	ExtractOne(ctx context.Context, url string, opts extract.ExtractOptions) (provider.ExtractResult, error)
}

// Progress reports research pipeline progress to an optional callback.
type Progress struct {
	Step    int
	Total   int
	Message string
}

// Synthesizer turns a query and its source citations into a cited answer.
type Synthesizer interface {
	Synthesize(ctx context.Context, query string, citations []provider.Citation) (string, error)
}

// Options configures optional aggregator behavior.
type Options struct {
	PageSize      int
	CursorSecret  string
	CacheCapacity int
	Synthesizer   Synthesizer
}

// Pagination describes slice position and continuation for scraped pages.
type Pagination struct {
	Page     int    `json:"page" jsonschema:"Current page number (1-based)."`
	PageSize int    `json:"page_size" jsonschema:"Scraped pages per results page."`
	HasMore  bool   `json:"has_more" jsonschema:"True when more scraped pages remain."`
	Total    int    `json:"total,omitempty" jsonschema:"Total scraped pages across all pages."`
	Cursor   string `json:"cursor,omitempty" jsonschema:"Short opaque 32-character continuation token (valid 120s); pass verbatim as cursor."`
}

// Request describes a multi-source research request.
type Request struct {
	Query          string              `json:"query"`
	WebMaxResults  int                 `json:"web_max_results,omitempty"`
	ScrapeTopN     int                 `json:"scrape_top_n,omitempty"`
	Mode           string              `json:"mode,omitempty"`
	Intent         string              `json:"intent,omitempty"`
	Strategy       string              `json:"strategy,omitempty"`
	IncludeDomains provider.StringList `json:"include_domains,omitempty"`
	ExcludeDomains provider.StringList `json:"exclude_domains,omitempty"`
	FromDate       string              `json:"from_date,omitempty"`
	ToDate         string              `json:"to_date,omitempty"`
	Cursor         string              `json:"cursor,omitempty"`
	PageSize       int                 `json:"page_size,omitempty"`
	MaxPageChars   int                 `json:"max_page_chars,omitempty"`
	Synthesize     bool                `json:"synthesize,omitempty"`
	OnProgress     func(Progress)      `json:"-"`
}

// ScrapedPage is the extracted content or failure for one target URL.
type ScrapedPage struct {
	URL               string             `json:"url" jsonschema:"Scraped page URL."`
	Title             string             `json:"title,omitempty"`
	Content           string             `json:"content,omitempty" jsonschema:"Full provider content up to scrape limit."`
	Excerpt           string             `json:"excerpt,omitempty"`
	Provider          string             `json:"provider,omitempty"`
	Truncated         bool               `json:"truncated,omitempty" jsonschema:"True when provider content hit max_chars."`
	Warnings          []string           `json:"warnings,omitempty"`
	Error             string             `json:"error,omitempty"`
	ErrorCode         provider.ErrorCode `json:"error_code,omitempty" jsonschema:"Typed scrape failure code when scraping failed."`
	ErrorHint         string             `json:"error_hint,omitempty" jsonschema:"Actionable hint for scrape failure."`
	Retryable         bool               `json:"retryable,omitempty"`
	RetryAfterSeconds int                `json:"retry_after_seconds,omitempty"`
}

// Evidence summarizes how the research response was produced.
type Evidence struct {
	Summary            string   `json:"summary,omitempty"`
	ProvidersConsulted []string `json:"providers_consulted,omitempty"`
	Partial            bool     `json:"partial,omitempty"`
}

// Response is the combined research payload.
type Response struct {
	Query          string                  `json:"query"`
	WebResults     []provider.SearchResult `json:"web_results"`
	ScrapedPages   []ScrapedPage           `json:"scraped_pages,omitempty"`
	Citations      []provider.Citation     `json:"citations,omitempty"`
	ProviderErrors []search.ProviderError  `json:"provider_errors,omitempty"`
	Evidence       *Evidence               `json:"evidence,omitempty"`
	Pagination     *Pagination             `json:"pagination,omitempty"`
	Answer         string                  `json:"answer,omitempty"`
}

// Aggregator coordinates search and extraction for research requests.
type Aggregator struct {
	searcher    Searcher
	extractor   Extractor
	signer      *cursor.Signer
	pageCache   *cache.Cache[*Response]
	pageSize    int
	synthesizer Synthesizer
}

// NewAggregator builds a research aggregator over a searcher and extractor
// with default pagination and no synthesizer.
func NewAggregator(searcher Searcher, extractor Extractor) *Aggregator {
	return NewAggregatorWithOptions(searcher, extractor, Options{})
}

// NewAggregatorWithOptions builds a research aggregator with pagination,
// cursor signing, page caching, and optional synthesis.
func NewAggregatorWithOptions(searcher Searcher, extractor Extractor, opts Options) *Aggregator {
	pageSize := defaultPageSize
	if opts.PageSize > 0 {
		pageSize = clampPageSize(opts.PageSize)
	}
	capacity := opts.CacheCapacity
	if capacity <= 0 {
		capacity = defaultPageCacheCapacity
	}
	return &Aggregator{
		searcher:    searcher,
		extractor:   extractor,
		signer:      cursor.NewSigner(opts.CursorSecret, cursorTTL),
		pageCache:   cache.New[*Response](capacity),
		pageSize:    pageSize,
		synthesizer: opts.Synthesizer,
	}
}

// Research runs web search, then extracts the top web pages within the
// remaining budget.
func (a *Aggregator) Research(ctx context.Context, req Request) (*Response, error) {
	if req.Cursor != "" {
		if req.Synthesize {
			return nil, ErrSynthesizeWithCursor
		}
		if err := validateContinuationFields(req); err != nil {
			return nil, err
		}
		return a.continueResearch(req)
	}
	query := strings.TrimSpace(req.Query)
	if query == "" {
		return nil, ErrEmptyQuery
	}
	mode, err := normalizeResearchMode(req.Mode)
	if err != nil {
		return nil, err
	}
	strategy, err := normalizeResearchStrategy(req.Strategy)
	if err != nil {
		return nil, err
	}
	if req.Synthesize && a.synthesizer == nil {
		return nil, fmt.Errorf("%w: research synthesis is not configured", ErrSynthesisUnavailable)
	}

	pageSize := a.resolvePageSize(req.PageSize)
	maxPageChars := resolveMaxPageChars(req.MaxPageChars)

	webMax := req.WebMaxResults
	if webMax <= 0 {
		webMax = defaultWebMaxResults
	}
	if webMax > maxWebResults {
		webMax = maxWebResults
	}
	scrapeTopN := req.ScrapeTopN
	if scrapeTopN <= 0 {
		scrapeTopN = defaultScrapeTopN
	}
	if scrapeTopN > maxScrapeTopN {
		scrapeTopN = maxScrapeTopN
	}

	intent := orAuto(req.Intent)
	webMode := mode
	if webMode == "auto" {
		webMode = "web"
	}

	reportProgress(req, progressStepSearching, progressMessageSearching)

	outerCtx, cancel := context.WithTimeout(ctx, researchBudget)
	defer cancel()
	deadline, _ := outerCtx.Deadline()

	webReq := search.Request{
		Query:          query,
		Mode:           webMode,
		Intent:         intent,
		Strategy:       strategy,
		MaxResults:     webMax,
		IncludeAnswer:  new(true),
		IncludeDomains: req.IncludeDomains,
		ExcludeDomains: req.ExcludeDomains,
		FromDate:       req.FromDate,
		ToDate:         req.ToDate,
	}

	webResp, err := a.searcher.Search(outerCtx, webReq)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		if outerCtx.Err() != nil {
			return nil, researchDeadlineError{}
		}
		return nil, fmt.Errorf("research search: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if webResp == nil {
		webResp = &search.Response{
			Query:   query,
			Results: []provider.SearchResult{},
		}
	}
	webResults := nonNilResults(webResp)

	basis := researchBasis{
		Query:          query,
		Mode:           mode,
		Intent:         intent,
		Strategy:       strategy,
		IncludeDomains: []string(req.IncludeDomains),
		ExcludeDomains: []string(req.ExcludeDomains),
		FromDate:       req.FromDate,
		ToDate:         req.ToDate,
		WebMax:         webMax,
		ScrapeTopN:     scrapeTopN,
	}
	finish := func(full *Response) (*Response, error) {
		full = finalizeResearchCitationFilters(full, req.IncludeDomains, req.ExcludeDomains)
		resp, err := a.paginate(full, basis, pageSize)
		if err != nil {
			return nil, err
		}
		reportProgress(req, progressStepComplete, progressMessageComplete)
		return resp, nil
	}

	if outerCtx.Err() != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		if errors.Is(outerCtx.Err(), context.DeadlineExceeded) {
			return finish(buildResponse(query, webResp, nil, researchTimeoutSummary, true))
		}
		return nil, outerCtx.Err()
	}

	deduped := dedupeWebResults(webResults)
	targets := buildScrapeTargets(webResp, deduped, req.IncludeDomains, req.ExcludeDomains, scrapeTopN)

	reportProgress(req, progressStepScraping, progressMessageScraping)

	var scrapedPages []ScrapedPage
	partial := false
	summary := ""
	if len(targets) > 0 {
		remaining := time.Until(deadline) - researchReserve
		if remaining < minScrapeBudget {
			partial = true
			summary = scrapeSkippedSummary
			scrapedPages = make([]ScrapedPage, len(targets))
			for i, target := range targets {
				scrapedPages[i] = ScrapedPage{URL: target, Error: scrapeSkippedError, ErrorCode: provider.ErrorCodeTimeout, ErrorHint: "reduce scrape_top_n or retry later", Retryable: true}
			}
		} else {
			pages, scrapePartial, err := a.scrapeTargets(ctx, outerCtx, targets, remaining, maxPageChars)
			if err != nil {
				return nil, err
			}
			scrapedPages = pages
			if scrapePartial {
				partial = true
				summary = researchPartialScrapeSummary
			}
			if outerCtx.Err() != nil {
				if ctxErr := ctx.Err(); ctxErr != nil {
					return nil, ctxErr
				}
				if errors.Is(outerCtx.Err(), context.DeadlineExceeded) {
					return finish(buildResponse(query, webResp, scrapedPages, researchPartialScrapeSummary, true))
				}
				return nil, outerCtx.Err()
			}
		}
	}

	reportProgress(req, progressStepEvidence, progressMessageEvidence)

	full := buildResponse(query, webResp, scrapedPages, summary, partial)
	if req.Synthesize {
		if err := a.applySynthesis(outerCtx, query, full); err != nil {
			return nil, err
		}
	}
	return finish(full)
}

func (a *Aggregator) scrapeTargets(
	ctx, outerCtx context.Context,
	targets []string,
	budget time.Duration,
	maxPageChars int,
) ([]ScrapedPage, bool, error) {
	scrapeCtx, cancel := context.WithTimeout(outerCtx, budget)
	defer cancel()

	pages := make([]ScrapedPage, len(targets))
	filled := make([]bool, len(targets))
	sem := make(chan struct{}, scrapeConcurrency)
	results := make(chan scrapeResult, len(targets))

	for i, target := range targets {
		go func(i int, target string) {
			select {
			case sem <- struct{}{}:
			case <-scrapeCtx.Done():
				results <- scrapeResult{index: i, page: ScrapedPage{URL: target, Error: scrapePhaseTimeoutError, ErrorCode: provider.ErrorCodeTimeout, ErrorHint: "reduce scrape_top_n or retry later", Retryable: true}}
				return
			}
			defer func() { <-sem }()
			results <- scrapeResult{index: i, page: a.scrapeOne(ctx, outerCtx, scrapeCtx, target, maxPageChars)}
		}(i, target)
	}

	for remaining := len(targets); remaining > 0; {
		select {
		case result := <-results:
			if !filled[result.index] {
				pages[result.index] = result.page
				filled[result.index] = true
				remaining--
			}
			if err := ctx.Err(); err != nil {
				return nil, false, err
			}
		case <-ctx.Done():
			return nil, false, ctx.Err()
		case <-outerCtx.Done():
			if err := ctx.Err(); err != nil {
				return nil, false, err
			}
			return completedScrapedPages(pages, filled), true, nil
		}
	}
	if scrapeCtx.Err() == context.DeadlineExceeded && outerCtx.Err() == nil {
		return pages, true, nil
	}
	return pages, false, nil
}

type scrapeResult struct {
	index int
	page  ScrapedPage
}

func (a *Aggregator) scrapeOne(parentCtx, outerCtx, scrapeCtx context.Context, target string, maxPageChars int) ScrapedPage {
	opts := extract.ExtractOptions{
		MaxChars:        maxPageChars,
		OnlyMainContent: new(true),
	}
	result, err := a.extractor.ExtractOne(scrapeCtx, target, opts)
	if err != nil {
		if scrapeCtx.Err() == context.DeadlineExceeded && outerCtx.Err() == nil && parentCtx.Err() == nil {
			return ScrapedPage{URL: target, Error: scrapePhaseTimeoutError, ErrorCode: provider.ErrorCodeTimeout, ErrorHint: "reduce scrape_top_n or retry later", Retryable: true}
		}
		info := extract.ClassifyError(err)
		msg := sanitizeError(err)
		if msg == "" {
			msg = info.ErrorText()
		}
		if msg == "" {
			msg = "extraction failed"
		}
		return ScrapedPage{
			URL:               target,
			Error:             msg,
			ErrorCode:         info.Code,
			ErrorHint:         info.Hint,
			Retryable:         info.Retryable,
			RetryAfterSeconds: info.RetryAfterSeconds,
		}
	}
	pageURL := result.URL
	if pageURL == "" {
		pageURL = target
	}
	return ScrapedPage{
		URL:       pageURL,
		Title:     result.Title,
		Content:   result.Content,
		Excerpt:   buildExcerpt(result.Content, excerptMaxRunes),
		Provider:  result.Provider,
		Truncated: result.Truncated,
		Warnings:  cloneSlice(result.Warnings),
	}
}

func completedScrapedPages(pages []ScrapedPage, filled []bool) []ScrapedPage {
	out := make([]ScrapedPage, 0, len(pages))
	for i, ok := range filled {
		if ok {
			out = append(out, pages[i])
		}
	}
	return out
}

func buildResponse(
	query string,
	webResp *search.Response,
	scraped []ScrapedPage,
	summary string,
	partial bool,
) *Response {
	webResults := nonNilResults(webResp)
	citations := buildCitations(webResults)
	var answer string
	if webResp != nil {
		answer = webResp.Answer
		if len(webResp.Citations) > 0 {
			citations = search.DedupeCitations(webResp.Citations, citations)
		}
	}
	citations = enrichCitationSnippets(citations, webResults)
	resp := &Response{
		Query:        query,
		WebResults:   webResults,
		ScrapedPages: scraped,
		Citations:    citations,
		Answer:       answer,
		Evidence: &Evidence{
			Summary:            summary,
			ProvidersConsulted: collectProviders(webResp, scraped),
			Partial:            partial,
		},
	}
	if webResp != nil {
		resp.ProviderErrors = cloneSlice(webResp.ProviderErrors)
	}
	return resp
}

func nonNilResults(resp *search.Response) []provider.SearchResult {
	if resp == nil || resp.Results == nil {
		return []provider.SearchResult{}
	}
	return resp.Results
}

// buildScrapeTargets prefers answer-cited URLs that pass the request's domain
// filters, then fills remaining slots from the deduplicated web results.
func buildScrapeTargets(webResp *search.Response, results []provider.SearchResult, include, exclude provider.StringList, limit int) []string {
	if limit <= 0 {
		return nil
	}
	targets := make([]string, 0, limit)
	seen := make(map[string]struct{}, limit)
	add := func(raw string) {
		if len(targets) >= limit {
			return
		}
		raw = strings.TrimSpace(raw)
		if raw == "" {
			return
		}
		if _, err := provider.ValidateURL(raw); err != nil {
			return
		}
		key := search.CanonicalCitationKey(raw)
		if _, dup := seen[key]; dup {
			return
		}
		seen[key] = struct{}{}
		targets = append(targets, raw)
	}
	if webResp != nil && len(webResp.Citations) > 0 {
		kept, _ := search.FilterCitationsByDomains(webResp.Citations, []string(include), []string(exclude))
		for i := range kept {
			add(kept[i].URL)
		}
	}
	for i := range results {
		add(results[i].URL)
	}
	return targets
}

func dedupeWebResults(results []provider.SearchResult) []provider.SearchResult {
	if len(results) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(results))
	out := make([]provider.SearchResult, 0, len(results))
	for _, result := range results {
		if result.URL != "" {
			key := normalizedURLKey(result.URL)
			if _, dup := seen[key]; dup {
				continue
			}
			seen[key] = struct{}{}
		}
		out = append(out, result)
	}
	return out
}

func normalizedURLKey(raw string) string {
	if key, ok := provider.NormalizeURL(raw); ok {
		return key
	}
	return raw
}

func enrichCitationSnippets(citations []provider.Citation, webResults []provider.SearchResult) []provider.Citation {
	if len(citations) == 0 || len(webResults) == 0 {
		return citations
	}
	byURL := make(map[string]*provider.SearchResult, len(webResults))
	for i := range webResults {
		if webResults[i].URL != "" {
			byURL[search.CanonicalCitationKey(webResults[i].URL)] = &webResults[i]
		}
	}
	for i := range citations {
		if citations[i].URL == "" {
			continue
		}
		result, ok := byURL[search.CanonicalCitationKey(citations[i].URL)]
		if !ok {
			continue
		}
		if citations[i].Title == "" {
			citations[i].Title = result.Title
		}
		if citations[i].Snippet == "" {
			citations[i].Snippet = result.Snippet
		}
	}
	return citations
}

func buildCitations(webResults []provider.SearchResult) []provider.Citation {
	seen := make(map[string]struct{}, len(webResults))
	var citations []provider.Citation
	for _, result := range webResults {
		if result.URL == "" {
			continue
		}
		key := normalizedURLKey(result.URL)
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		citations = append(citations, provider.Citation{
			Title:   result.Title,
			URL:     result.URL,
			Snippet: result.Snippet,
		})
	}
	return citations
}

func finalizeResearchCitationFilters(resp *Response, include, exclude provider.StringList) *Response {
	if resp == nil || len(resp.Citations) == 0 || (len(include) == 0 && len(exclude) == 0) {
		return resp
	}
	kept, remap := search.FilterCitationsByDomains(resp.Citations, include, exclude)
	if len(kept) != len(resp.Citations) {
		resp.Answer = search.RemapAnswerCitations(resp.Answer, len(resp.Citations), remap)
	}
	resp.Citations = kept
	return resp
}

func collectProviders(webResp *search.Response, scraped []ScrapedPage) []string {
	providers := make([]string, 0, 4)
	seen := make(map[string]struct{}, 4)
	add := func(name string) {
		name = strings.ToLower(strings.TrimSpace(name))
		if name == "" {
			return
		}
		if _, dup := seen[name]; dup {
			return
		}
		seen[name] = struct{}{}
		providers = append(providers, name)
	}
	addLabel := func(label string) {
		label = strings.TrimSpace(label)
		if label == "" {
			return
		}
		if open := strings.IndexByte(label, '('); open >= 0 && strings.HasSuffix(label, ")") {
			label = label[open+1 : len(label)-1]
		}
		for _, part := range strings.Split(label, "+") {
			add(part)
		}
	}
	if webResp != nil {
		addLabel(webResp.ProviderUsed)
		for _, result := range webResp.Results {
			addLabel(result.Provider)
		}
	}
	for i := range scraped {
		addLabel(scraped[i].Provider)
	}
	return providers
}

func orAuto(value string) string {
	if value = strings.TrimSpace(value); value == "" {
		return "auto"
	}
	return value
}

func normalizedEnum(value string) string {
	value = strings.ToLower(strings.TrimSpace(value))
	if value == "" {
		return "auto"
	}
	return value
}

func normalizeResearchMode(raw string) (string, error) {
	mode := normalizedEnum(raw)
	switch mode {
	case "auto", "web", "news", "docs", "research", "github", "pdf":
		return mode, nil
	default:
		return "", &ModeError{Mode: mode}
	}
}

func normalizeResearchStrategy(raw string) (string, error) {
	strategy := normalizedEnum(raw)
	switch strategy {
	case "auto", "fast", "deep":
		return "balanced", nil
	case "balanced", "verify":
		return strategy, nil
	default:
		return "", &StrategyError{Strategy: strategy}
	}
}

func buildExcerpt(content string, maxLen int) string {
	if content == "" || maxLen <= 0 {
		return content
	}
	count := 0
	cutByte := len(content)
	for i := range content {
		if count == maxLen {
			cutByte = i
			break
		}
		count++
	}
	if cutByte == len(content) {
		return content
	}
	head := content[:cutByte]
	if lastSpace := strings.LastIndexFunc(head, unicode.IsSpace); lastSpace >= 0 {
		head = strings.TrimRightFunc(head[:lastSpace], unicode.IsSpace)
	}
	return head + "..."
}

func reportProgress(req Request, step int, message string) {
	if req.OnProgress == nil {
		return
	}
	req.OnProgress(Progress{Step: step, Total: progressTotal, Message: message})
}

func (a *Aggregator) resolvePageSize(requested int) int {
	if requested > 0 {
		return clampPageSize(requested)
	}
	if a.pageSize > 0 {
		return clampPageSize(a.pageSize)
	}
	return defaultPageSize
}

func resolveMaxPageChars(requested int) int {
	if requested <= 0 || requested > scrapeMaxChars {
		return scrapeMaxChars
	}
	return requested
}

func clampPageSize(size int) int {
	if size < minPageSize {
		return minPageSize
	}
	if size > maxPageSize {
		return maxPageSize
	}
	return size
}

func sanitizeError(err error) string {
	if err == nil {
		return ""
	}
	msg := err.Error()
	msg = strings.NewReplacer("\r\n", " ", "\n", " ", "\r", " ", "\t", " ").Replace(msg)
	msg = strings.TrimSpace(msg)
	msg, _ = provider.Truncate(msg, maxErrorRunes)
	return msg
}

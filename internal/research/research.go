// Package research orchestrates concurrent web and social search with
// top-page extraction under a single wall-clock budget.
package research

import (
	"context"
	"errors"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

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
)

const (
	defaultWebMaxResults = 5
	maxWebResults        = 20
	maxSocialResults     = 10
	defaultScrapeTopN    = 1
	maxScrapeTopN        = 10

	researchBudget    = 60 * time.Second
	researchReserve   = 2 * time.Second
	minScrapeBudget   = 5 * time.Second
	socialSoftTimeout = 8 * time.Second
	scrapeConcurrency = 4
	scrapeMaxChars    = 50000
	excerptMaxRunes   = 300
	maxErrorRunes     = 256

	providerErrorSentinel   = "error"
	providerTimeoutSentinel = "timeout"
	providerEmptySentinel   = "empty"

	researchTimeoutError    = "Research timed out after 60s"
	researchTimeoutSummary  = "Research timed out after 60s; returning web/social without scrapes"
	scrapeSkippedError      = "Scrape skipped: research time budget nearly exhausted"
	scrapePhaseTimeoutError = "Scrape timed out under research budget"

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
	progressMessageSearching = "Searching web and social"
	progressMessageScraping  = "Scraping top pages"
	progressMessageEvidence  = "Building evidence"
	progressMessageComplete  = "Research complete"
)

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
	Page     int    `json:"page"`
	PageSize int    `json:"page_size"`
	HasMore  bool   `json:"has_more"`
	Cursor   string `json:"cursor,omitempty"`
}

// Request describes a multi-source research request.
type Request struct {
	Query            string              `json:"query"`
	WebMaxResults    int                 `json:"web_max_results,omitempty"`
	SocialMaxResults int                 `json:"social_max_results,omitempty"`
	ScrapeTopN       int                 `json:"scrape_top_n,omitempty"`
	Mode             string              `json:"mode,omitempty"`
	Intent           string              `json:"intent,omitempty"`
	Strategy         string              `json:"strategy,omitempty"`
	IncludeDomains   provider.StringList `json:"include_domains,omitempty"`
	ExcludeDomains   provider.StringList `json:"exclude_domains,omitempty"`
	AllowedXHandles  provider.StringList `json:"allowed_x_handles,omitempty"`
	ExcludedXHandles provider.StringList `json:"excluded_x_handles,omitempty"`
	FromDate         string              `json:"from_date,omitempty"`
	ToDate           string              `json:"to_date,omitempty"`
	Cursor           string              `json:"cursor,omitempty"`
	PageSize         int                 `json:"page_size,omitempty"`
	Synthesize       bool                `json:"synthesize,omitempty"`
	OnProgress       func(Progress)      `json:"-"`
}

// ScrapedPage is the extracted content or failure for one target URL.
type ScrapedPage struct {
	URL               string             `json:"url"`
	Title             string             `json:"title,omitempty"`
	Content           string             `json:"content,omitempty"`
	Excerpt           string             `json:"excerpt,omitempty"`
	Error             string             `json:"error,omitempty"`
	ErrorCode         provider.ErrorCode `json:"error_code,omitempty"`
	ErrorHint         string             `json:"error_hint,omitempty"`
	Retryable         bool               `json:"retryable,omitempty"`
	RetryAfterSeconds int                `json:"retry_after_seconds,omitempty"`
}

// Evidence summarizes how the research response was produced.
type Evidence struct {
	Summary            string   `json:"summary,omitempty"`
	ProvidersConsulted []string `json:"providers_consulted,omitempty"`
}

// Response is the combined research payload.
type Response struct {
	Query         string                  `json:"query"`
	WebResults    []provider.SearchResult `json:"web_results"`
	SocialResults []provider.SearchResult `json:"social_results,omitempty"`
	ScrapedPages  []ScrapedPage           `json:"scraped_pages,omitempty"`
	Citations     []provider.Citation     `json:"citations,omitempty"`
	Evidence      *Evidence               `json:"evidence,omitempty"`
	Pagination    *Pagination             `json:"pagination,omitempty"`
	Answer        string                  `json:"answer,omitempty"`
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

// Research runs web and social search concurrently, then extracts the top web
// pages within the remaining budget.
func (a *Aggregator) Research(ctx context.Context, req Request) (*Response, error) {
	if req.Cursor != "" {
		return a.continueResearch(req)
	}
	query := strings.TrimSpace(req.Query)
	if query == "" {
		return nil, errors.New("query must not be empty")
	}
	pageSize := a.resolvePageSize(req.PageSize)

	webMax := req.WebMaxResults
	if webMax <= 0 {
		webMax = defaultWebMaxResults
	}
	if webMax > maxWebResults {
		webMax = maxWebResults
	}
	socialMax := req.SocialMaxResults
	if socialMax < 0 {
		socialMax = 0
	}
	if socialMax > maxSocialResults {
		socialMax = maxSocialResults
	}
	scrapeTopN := req.ScrapeTopN
	if scrapeTopN <= 0 {
		scrapeTopN = defaultScrapeTopN
	}
	if scrapeTopN > maxScrapeTopN {
		scrapeTopN = maxScrapeTopN
	}

	mode := orAuto(req.Mode)
	intent := orAuto(req.Intent)
	strategy := clampStrategy(orAuto(req.Strategy))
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
		Sources:        provider.StringList{"web"},
		MaxResults:     webMax,
		IncludeAnswer:  new(true),
		IncludeDomains: req.IncludeDomains,
		ExcludeDomains: req.ExcludeDomains,
		FromDate:       req.FromDate,
		ToDate:         req.ToDate,
	}

	webCh := make(chan legOutcome, 1)
	go func() {
		resp, err := a.searcher.Search(outerCtx, webReq)
		webCh <- classifyLeg(ctx, outerCtx, query, resp, err)
	}()

	var socialCh chan legOutcome
	var socialCtx context.Context
	var socialCancel context.CancelFunc
	if socialMax > 0 {
		socialReq := search.Request{
			Query:            query,
			Mode:             "social",
			Intent:           "status",
			Strategy:         "fast",
			Sources:          provider.StringList{"x"},
			MaxResults:       socialMax,
			AllowedXHandles:  req.AllowedXHandles,
			ExcludedXHandles: req.ExcludedXHandles,
			FromDate:         req.FromDate,
			ToDate:           req.ToDate,
		}
		socialCtx, socialCancel = context.WithTimeout(outerCtx, socialSoftTimeout)
		socialCh = make(chan legOutcome, 1)
		go func() {
			resp, err := a.searcher.Search(socialCtx, socialReq)
			out := classifyLeg(ctx, outerCtx, query, resp, err)
			if out.failed && ctx.Err() == nil && outerCtx.Err() == nil &&
				socialCtx.Err() == context.DeadlineExceeded {
				out = legOutcome{resp: failedSearchResponse(query, providerTimeoutSentinel), failed: true}
			}
			socialCh <- out
		}()
	}
	defer func() {
		if socialCancel != nil {
			socialCancel()
		}
	}()

	var webOut legOutcome
	var webReady bool
	select {
	case webOut = <-webCh:
		webReady = true
	case <-outerCtx.Done():
		select {
		case webOut = <-webCh:
			webReady = true
		default:
		}
	}
	if !webReady {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return nil, errors.New(researchTimeoutError)
	}
	if webOut.callerErr != nil {
		return nil, webOut.callerErr
	}
	if webOut.outerExpired {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return nil, errors.New(researchTimeoutError)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	webResp := webOut.resp

	var socialResp *search.Response
	if socialMax > 0 {
		var socialOut legOutcome
		var socialReady bool
		select {
		case socialOut = <-socialCh:
			socialReady = true
		case <-socialCtx.Done():
			select {
			case socialOut = <-socialCh:
				socialReady = true
			default:
			}
		}
		if !socialReady {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if outerCtx.Err() != nil {
				reportProgress(req, progressStepComplete, progressMessageComplete)
				return partialResponse(query, webResp, nil, nil), nil
			}
			socialResp = failedSearchResponse(query, providerTimeoutSentinel)
		} else {
			if socialOut.callerErr != nil {
				return nil, socialOut.callerErr
			}
			if socialOut.outerExpired {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				reportProgress(req, progressStepComplete, progressMessageComplete)
				return partialResponse(query, webResp, nil, nil), nil
			}
			socialResp = socialOut.resp
		}
		socialCancel()
		socialCancel = nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	webResults := nonNilResults(webResp)
	var socialResults []provider.SearchResult
	if socialResp != nil {
		socialResults = nonNilResults(socialResp)
	}

	consulted := make([]*search.Response, 0, 2)
	consulted = append(consulted, webResp)
	if socialResp != nil {
		consulted = append(consulted, socialResp)
	}
	allFailed := true
	for _, leg := range consulted {
		if !isFailedLeg(leg) {
			allFailed = false
			break
		}
	}
	if allFailed && len(webResults) == 0 && len(socialResults) == 0 {
		return nil, errors.New("Research failed: all search providers unavailable")
	}

	if outerCtx.Err() != nil {
		reportProgress(req, progressStepComplete, progressMessageComplete)
		return partialResponse(query, webResp, socialResp, nil), nil
	}

	deduped := dedupeWebResults(webResults)
	targets := make([]string, 0, scrapeTopN)
	for _, result := range deduped {
		if len(targets) >= scrapeTopN {
			break
		}
		if result.URL != "" {
			targets = append(targets, result.URL)
		}
	}

	reportProgress(req, progressStepScraping, progressMessageScraping)

	var scrapedPages []ScrapedPage
	if len(targets) > 0 {
		remaining := time.Until(deadline) - researchReserve
		if remaining < minScrapeBudget {
			scrapedPages = make([]ScrapedPage, len(targets))
			for i, target := range targets {
				scrapedPages[i] = ScrapedPage{URL: target, Error: scrapeSkippedError, ErrorCode: provider.ErrorCodeTimeout, ErrorHint: "reduce scrape_top_n or retry later", Retryable: true}
			}
		} else {
			pages, partial, err := a.scrapeTargets(ctx, outerCtx, targets, remaining)
			if err != nil {
				return nil, err
			}
			if partial {
				reportProgress(req, progressStepComplete, progressMessageComplete)
				return partialResponse(query, webResp, socialResp, pages), nil
			}
			scrapedPages = pages
		}
	}

	reportProgress(req, progressStepEvidence, progressMessageEvidence)

	full := &Response{
		Query:         query,
		WebResults:    webResults,
		SocialResults: socialResults,
		ScrapedPages:  scrapedPages,
		Citations:     buildCitations(webResults, socialResults),
		Evidence: &Evidence{
			ProvidersConsulted: collectProviders(webResp, socialResp),
		},
	}
	if req.Synthesize {
		if err := a.applySynthesis(outerCtx, query, full); err != nil {
			return nil, err
		}
	}
	resp, err := a.paginate(full, researchBasis{
		Query:            query,
		Mode:             mode,
		Intent:           intent,
		Strategy:         strategy,
		IncludeDomains:   []string(req.IncludeDomains),
		ExcludeDomains:   []string(req.ExcludeDomains),
		AllowedXHandles:  []string(req.AllowedXHandles),
		ExcludedXHandles: []string(req.ExcludedXHandles),
		FromDate:         req.FromDate,
		ToDate:           req.ToDate,
		WebMax:           webMax,
		SocialMax:        socialMax,
		ScrapeTopN:       scrapeTopN,
	}, pageSize)
	if err != nil {
		return nil, err
	}
	reportProgress(req, progressStepComplete, progressMessageComplete)
	return resp, nil
}

type legOutcome struct {
	resp         *search.Response
	failed       bool
	callerErr    error
	outerExpired bool
}

func classifyLeg(parentCtx, outerCtx context.Context, query string, resp *search.Response, err error) legOutcome {
	if err != nil {
		if parentCtx.Err() != nil {
			return legOutcome{callerErr: parentCtx.Err()}
		}
		if outerCtx.Err() != nil {
			return legOutcome{outerExpired: true}
		}
		sentinel := providerErrorSentinel
		if errors.Is(err, context.DeadlineExceeded) {
			sentinel = providerTimeoutSentinel
		}
		return legOutcome{resp: failedSearchResponse(query, sentinel), failed: true}
	}
	if resp == nil {
		resp = &search.Response{
			Query:        query,
			ProviderUsed: providerEmptySentinel,
			Results:      []provider.SearchResult{},
		}
	}
	return legOutcome{resp: resp}
}

func failedSearchResponse(query, sentinel string) *search.Response {
	return &search.Response{
		Query:        query,
		ProviderUsed: sentinel,
		Results:      []provider.SearchResult{},
	}
}

func (a *Aggregator) scrapeTargets(
	ctx, outerCtx context.Context,
	targets []string,
	budget time.Duration,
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
			results <- scrapeResult{index: i, page: a.scrapeOne(ctx, outerCtx, scrapeCtx, target)}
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
	return pages, false, nil
}

type scrapeResult struct {
	index int
	page  ScrapedPage
}

func (a *Aggregator) scrapeOne(parentCtx, outerCtx, scrapeCtx context.Context, target string) ScrapedPage {
	opts := extract.ExtractOptions{
		MaxChars:        scrapeMaxChars,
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
		URL:     pageURL,
		Title:   result.Title,
		Content: result.Content,
		Excerpt: buildExcerpt(result.Content, excerptMaxRunes),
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

func partialResponse(query string, webResp, socialResp *search.Response, scraped []ScrapedPage) *Response {
	webResults := nonNilResults(webResp)
	var socialResults []provider.SearchResult
	if socialResp != nil {
		socialResults = nonNilResults(socialResp)
	}
	return &Response{
		Query:         query,
		WebResults:    webResults,
		SocialResults: socialResults,
		ScrapedPages:  scraped,
		Citations:     buildCitations(webResults, socialResults),
		Evidence: &Evidence{
			Summary:            researchTimeoutSummary,
			ProvidersConsulted: collectProviders(webResp, socialResp),
		},
	}
}

func nonNilResults(resp *search.Response) []provider.SearchResult {
	if resp == nil || resp.Results == nil {
		return []provider.SearchResult{}
	}
	return resp.Results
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

func buildCitations(webResults, socialResults []provider.SearchResult) []provider.Citation {
	seen := make(map[string]struct{}, len(webResults)+len(socialResults))
	var citations []provider.Citation
	for _, list := range [][]provider.SearchResult{webResults, socialResults} {
		for _, result := range list {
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
	}
	return citations
}

func collectProviders(webResp, socialResp *search.Response) []string {
	providers := make([]string, 0, 4)
	seen := make(map[string]struct{}, 4)
	add := func(name string) {
		name = strings.TrimSpace(name)
		if name == "" || isProviderSentinel(name) {
			return
		}
		if _, dup := seen[name]; dup {
			return
		}
		seen[name] = struct{}{}
		providers = append(providers, name)
	}
	for _, leg := range []*search.Response{webResp, socialResp} {
		if leg == nil {
			continue
		}
		add(leg.ProviderUsed)
		for _, result := range leg.Results {
			add(result.Provider)
		}
	}
	return providers
}

func isFailedLeg(resp *search.Response) bool {
	if resp == nil {
		return true
	}
	return resp.ProviderUsed == providerErrorSentinel || resp.ProviderUsed == providerTimeoutSentinel
}

func isProviderSentinel(name string) bool {
	return name == providerErrorSentinel || name == providerTimeoutSentinel || name == providerEmptySentinel
}

func orAuto(value string) string {
	if value = strings.TrimSpace(value); value == "" {
		return "auto"
	}
	return value
}

func clampStrategy(strategy string) string {
	switch strategy {
	case "auto", "fast", "deep":
		return "balanced"
	default:
		return strategy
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
		cut := lastSpace
		for cut >= 0 {
			r, size := utf8.DecodeLastRuneInString(head[:cut+1])
			if !unicode.IsSpace(r) {
				break
			}
			cut -= size
		}
		head = head[:cut+1]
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

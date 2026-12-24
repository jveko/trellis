package search

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/jveko/trellis/internal/extract"
	"github.com/jveko/trellis/internal/provider"
	"github.com/jveko/trellis/internal/reqid"
)

const (
	blendSoftDeadline    = 3500 * time.Millisecond
	searchTotalTimeout   = 60 * time.Second
	deepScrapeCount      = 3
	maxScrapeCount       = 5
	scrapeMaxConcurrency = 5
	deepScrapeMaxChars   = 50000
	maxErrorChars        = 256
	noResultsCode        = provider.ErrorCode("no_results")
)

var errNoResults = errors.New("provider returned no results")

func baseWeight(index int) float64 {
	if index == 0 {
		return 1.0
	}
	return 0.7
}

type dispatchKind int

const (
	dispatchSingle dispatchKind = iota
	dispatchBlend
	dispatchVerify
	dispatchDeep
)

type dispatchPlan struct {
	kind           dispatchKind
	blendProviders []string
}

func (p dispatchPlan) selectedNames(route routeResult) []string {
	switch p.kind {
	case dispatchBlend, dispatchVerify, dispatchDeep:
		return p.blendProviders
	default:
		if route.decision.Provider == "" {
			return nil
		}
		return []string{route.decision.Provider}
	}
}

func (a *Aggregator) planDispatch(p searchParams, route routeResult) dispatchPlan {
	if a.shouldBlendWebProviders(p.provider, route.decision.Provider, route.strategy) {
		names := a.webBlendCandidates(route.strategy, route.decision.Provider)
		switch route.strategy {
		case "verify":
			return dispatchPlan{kind: dispatchVerify, blendProviders: names}
		case "deep":
			return dispatchPlan{kind: dispatchDeep, blendProviders: names}
		default:
			return dispatchPlan{kind: dispatchBlend, blendProviders: names}
		}
	}
	return dispatchPlan{kind: dispatchSingle}
}

func (a *Aggregator) dispatch(ctx context.Context, p searchParams, route routeResult, plan dispatchPlan) (*Response, error) {
	if route.strategy == "deep" {
		budgetCtx, cancel := context.WithTimeout(ctx, searchTotalTimeout)
		defer cancel()
		ctx = budgetCtx
	}
	var (
		resp  *Response
		err   error
		label string
	)
	switch plan.kind {
	case dispatchVerify:
		resp, err = a.executeBlend(ctx, p, route, plan.blendProviders, p.maxResults, true)
		label = strings.Join(plan.blendProviders, "+")
	case dispatchDeep, dispatchBlend:
		resp, err = a.executeBlend(ctx, p, route, plan.blendProviders, p.maxResults, false)
		label = strings.Join(plan.blendProviders, "+")
	default:
		resp, err = a.executeSingle(ctx, p, route.intent, route.strategy, route.decision, p.maxResults, p.includeAnswer, p.includeContent || route.includeContent)
		if resp != nil {
			label = resp.ProviderUsed
		}
	}
	if err != nil {
		return nil, err
	}
	if route.strategy == "deep" {
		return a.finalizeDeep(ctx, route, label, resp), nil
	}
	return resp, nil
}

func classifySearchError(err error, timedOut bool) provider.ErrorInfo {
	if errors.Is(err, errNoResults) {
		return provider.ErrorInfo{
			Code:      noResultsCode,
			Message:   "provider returned no results",
			Retryable: false,
			DocsURL:   provider.ErrorsDocsURL + "#" + string(noResultsCode),
		}
	}
	if timedOut {
		return provider.ClassifyError(context.DeadlineExceeded)
	}
	return provider.ClassifyError(err)
}

func newProviderError(providerName string, err error, timedOut bool) ProviderError {
	info := classifySearchError(err, timedOut)
	errText := info.ErrorText()
	if len([]rune(errText)) > maxErrorChars*2 {
		errText, _ = provider.Truncate(errText, maxErrorChars*2)
	}
	return ProviderError{
		Provider:          providerName,
		Message:           info.Message,
		Error:             errText,
		Code:              info.Code,
		Hint:              info.Hint,
		Detail:            info.Detail,
		Retryable:         info.Retryable,
		RetryAfterSeconds: info.RetryAfterSeconds,
		StatusCode:        info.StatusCode,
		UpstreamCode:      info.UpstreamCode,
		RequestID:         info.RequestID,
		Param:             info.Param,
		DocsURL:           info.DocsURL,
	}
}

type fallbackLeg struct {
	name     string
	provider provider.SearchProvider
}

func (a *Aggregator) attemptTimeout() time.Duration {
	timeout := a.timeout
	if a.retryBudget > 0 {
		timeout += a.retryBudget
	}
	return timeout
}

func (a *Aggregator) callProvider(
	ctx context.Context,
	name string,
	p provider.SearchProvider,
	q provider.SearchQuery,
) (out provider.SearchOutput, actual string, err error, timedOut bool) {
	attemptCtx, cancel := context.WithTimeout(ctx, a.attemptTimeout())
	defer cancel()
	start := time.Now()
	out, err = p.Search(attemptCtx, q)
	if err == nil && len(out.Results) == 0 {
		err = errNoResults
	}
	elapsed := time.Since(start)
	actual = p.Name()

	deadline := errors.Is(attemptCtx.Err(), context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded)
	if err != nil && deadline {
		timedOut = true
	}
	if err == nil {
		a.health.Record(strings.ToLower(actual), true, elapsed)
	} else if !errors.Is(ctx.Err(), context.Canceled) {
		lower := strings.ToLower(actual)
		a.health.Record(lower, false, elapsed)
		info := classifySearchError(err, timedOut)
		a.health.RecordProviderError(lower, string(info.Code), info.StatusCode, info.ErrorText())
		if a.logger != nil && ctx.Err() == nil {
			errText, _ := provider.Truncate(info.ErrorText(), maxErrorChars*2)
			attrs := []any{
				"provider", lower,
				"error_code", string(info.Code),
				"status_code", info.StatusCode,
				"retryable", info.Retryable,
				"latency_ms", elapsed.Milliseconds(),
				"error", errText,
			}
			if info.RetryAfterSeconds > 0 {
				attrs = append(attrs, "retry_after_seconds", info.RetryAfterSeconds)
			}
			if id := reqid.FromContext(ctx); id != "" {
				attrs = append(attrs, "request_id", id)
			}
			if errors.Is(err, errNoResults) {
				a.logger.Debug("search provider attempt failed", attrs...)
			} else {
				a.logger.Warn("search provider attempt failed", attrs...)
			}
		}
	}
	return out, actual, err, timedOut
}

func deriveCitations(results []provider.SearchResult) []provider.Citation {
	derived := make([]provider.Citation, 0, len(results))
	for _, result := range results {
		if strings.TrimSpace(result.URL) == "" {
			continue
		}
		derived = append(derived, provider.Citation{
			Title:   result.Title,
			URL:     result.URL,
			Snippet: result.Snippet,
		})
	}
	return derived
}

// providerCitations filters provider-supplied citations to valid URLs and
// derives citations from results only when no valid provider citation remains.
func providerCitations(citations []provider.Citation, results []provider.SearchResult) []provider.Citation {
	cleaned := DedupeCitations(citations)
	if len(cleaned) > 0 {
		return cleaned
	}
	return DedupeCitations(deriveCitations(results))
}

func (a *Aggregator) singleSuccess(
	p searchParams,
	intent, strategy string,
	decision routeDecision,
	maxResults int,
	includeAnswer bool,
	actual string,
	out provider.SearchOutput,
) *Response {
	n := len(out.Results)
	if n > maxResults {
		n = maxResults
	}
	results := make([]provider.SearchResult, n)
	copy(results, out.Results[:n])

	for i := range results {
		if results[i].Provider == "" {
			results[i].Provider = actual
		}
		if results[i].Source == "" {
			results[i].Source = "web"
		}
	}

	answer := ""
	if includeAnswer && p.responseFormat != "concise" && supportsAnswer(actual) && strings.TrimSpace(out.Answer) != "" {
		answer = out.Answer
	}
	citations := providerCitations(out.Citations, results)
	return &Response{
		Query:        p.query,
		ProviderUsed: actual,
		Results:      results,
		Answer:       answer,
		Citations:    citations,
		RouteDebug: &RouteDebug{
			Intent:   intent,
			Strategy: strategy,
			Reason:   decision.Reason,
			Fallback: !strings.EqualFold(actual, decision.Provider),
		},
	}
}

func (a *Aggregator) executeSingle(
	ctx context.Context,
	p searchParams,
	intent, strategy string,
	decision routeDecision,
	maxResults int,
	includeAnswer, includeContent bool,
) (*Response, error) {
	if decision.Provider == "" {
		return nil, &AllFailedError{Errors: []ProviderError{noProviderError("unknown")}}
	}

	budgetCtx, cancelBudget := context.WithTimeout(ctx, searchTotalTimeout)
	defer cancelBudget()

	chain := a.fallbackChain(decision.Provider)
	available := make([]fallbackLeg, 0, len(chain))
	for _, name := range chain {
		if prov, ok := a.lookupProvider(name); ok && supportsSearch(prov) && a.isConfigured(name) {
			available = append(available, fallbackLeg{name: strings.ToLower(name), provider: prov})
		}
	}
	if len(available) == 0 {
		return nil, &AllFailedError{Errors: []ProviderError{noProviderError(decision.Provider)}}
	}

	providerErrors := make([]ProviderError, 0, len(available))
	for _, leg := range available {
		q := buildSearchQuery(p, intent, strategy, p.mode, leg.name, maxResults, includeAnswer, includeContent)
		out, actual, err, timedOut := a.callProvider(budgetCtx, leg.name, leg.provider, q)
		if err == nil {
			resp := a.singleSuccess(p, intent, strategy, decision, maxResults, includeAnswer, actual, out)
			// Quality-first auto routing: when the primary provider cannot
			// produce an answer, request one from the first healthy
			// answer-capable provider in priority order. Explicit provider
			// selections stay untouched.
			if includeAnswer && p.responseFormat != "concise" && strings.TrimSpace(resp.Answer) == "" &&
				p.provider == "auto" && len(p.providers) == 0 {
				a.enrichSingleAnswer(budgetCtx, p, intent, strategy, maxResults, actual, resp)
			}
			return resp, nil
		}
		providerErrors = append(providerErrors, newProviderError(leg.name, err, timedOut))
	}
	return nil, &AllFailedError{Errors: providerErrors}
}

// answerEnrichTimeout bounds the optional answer-enrichment call made after a
// primary single-provider search succeeds.
const answerEnrichTimeout = 8 * time.Second

func (a *Aggregator) enrichSingleAnswer(
	ctx context.Context,
	p searchParams,
	intent, strategy string,
	maxResults int,
	primary string,
	resp *Response,
) {
	primary = strings.ToLower(strings.TrimSpace(primary))
	for _, name := range a.autoOrderNames() {
		name = strings.ToLower(name)
		if name == primary || !supportsAnswer(name) || !a.canServe(name) || !a.health.Healthy(name) {
			continue
		}
		prov, ok := a.lookupProvider(name)
		if !ok || !supportsSearch(prov) {
			continue
		}
		answerCtx, cancel := context.WithTimeout(ctx, answerEnrichTimeout)
		out, _, err, _ := a.callProvider(
			answerCtx,
			name,
			prov,
			buildSearchQuery(p, intent, strategy, p.mode, name, maxResults, true, false),
		)
		cancel()
		if err != nil || strings.TrimSpace(out.Answer) == "" {
			continue
		}
		resp.Answer = out.Answer
		cites := providerCitations(out.Citations, out.Results)
		if len(cites) > 0 {
			resp.Citations = DedupeCitations(cites, resp.Citations)
		}
		return
	}
}

// fuseAndDedupe fuses all ranked lists unbounded, removes near-duplicates, and
// only then truncates to maxResults so fuzzy dedupe cannot shrink the result
// count below the requested limit when enough unique items exist.
func fuseAndDedupe(lists []RankedList, maxResults int) []provider.SearchResult {
	fused := ReciprocalRankFusion(lists, 0)
	fused = FuzzyDedupe(fused, 0)
	if maxResults > 0 && len(fused) > maxResults {
		fused = fused[:maxResults]
	}
	if fused == nil {
		fused = []provider.SearchResult{}
	}
	return fused
}

type directLegOutcome struct {
	name     string
	actual   string
	out      provider.SearchOutput
	ok       bool
	timedOut bool
	err      error
}

func (a *Aggregator) callDirect(ctx context.Context, name string, q provider.SearchQuery) directLegOutcome {
	prov, ok := a.lookupProvider(name)
	if !ok || !supportsSearch(prov) || !a.isConfigured(name) {
		return directLegOutcome{name: name, err: fmt.Errorf("provider %q is not available", name)}
	}
	out, actual, err, timedOut := a.callProvider(ctx, name, prov, q)
	return directLegOutcome{name: name, actual: actual, out: out, ok: err == nil, timedOut: timedOut, err: err}
}

func (a *Aggregator) callDirectSoft(ctx context.Context, name string, q provider.SearchQuery) directLegOutcome {
	legCtx, cancel := context.WithTimeout(ctx, blendSoftDeadline)
	defer cancel()
	return a.callDirect(legCtx, name, q)
}

func (a *Aggregator) runDirectLegs(ctx context.Context, names []string, queries []provider.SearchQuery) []directLegOutcome {
	outcomes := make([]directLegOutcome, len(names))
	var wg sync.WaitGroup
	for i := range names {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			outcomes[i] = a.callDirectSoft(ctx, names[i], queries[i])
		}(i)
	}
	wg.Wait()
	return outcomes
}

func (a *Aggregator) runDirectLegsMax(ctx context.Context, names []string, queries []provider.SearchQuery) []directLegOutcome {
	outcomes := make([]directLegOutcome, len(names))
	var wg sync.WaitGroup
	for i := range names {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			outcomes[i] = a.callDirect(ctx, names[i], queries[i])
		}(i)
	}
	wg.Wait()
	return outcomes
}

// multiLegCitationsWithPriority places the answer-producing leg's citations
// first so answer citation markers stay aligned with the response citations.
func multiLegCitationsWithPriority(legs []directLegOutcome, priority int) []provider.Citation {
	citationLists := make([][]provider.Citation, 0, len(legs))
	addLeg := func(i int) {
		if i < 0 || i >= len(legs) || !legs[i].ok {
			return
		}
		citationLists = append(citationLists, providerCitations(legs[i].out.Citations, legs[i].out.Results))
	}
	if priority >= 0 && priority < len(legs) {
		addLeg(priority)
	}
	for i := range legs {
		if i != priority {
			addLeg(i)
		}
	}
	return DedupeCitations(citationLists...)
}

func collectLegErrors(legs []directLegOutcome) ([]ProviderError, int) {
	perrs := make([]ProviderError, 0, len(legs))
	okCount := 0
	for _, leg := range legs {
		if leg.ok {
			okCount++
			continue
		}
		perrs = append(perrs, newProviderError(leg.name, leg.err, leg.timedOut))
	}
	return perrs, okCount
}

func (a *Aggregator) executeExplicit(
	ctx context.Context,
	p searchParams,
	intent, strategy string,
	selected []provider.SearchProvider,
	names []string,
) (*Response, error) {
	maxResults := p.maxResults
	includeContent := p.includeContent || strategy == "deep"
	queries := make([]provider.SearchQuery, len(selected))
	for i := range selected {
		lowerName := strings.ToLower(strings.TrimSpace(names[i]))
		queries[i] = buildSearchQuery(p, intent, strategy, p.mode, lowerName, maxResults, p.includeAnswer, includeContent)
	}
	legs := a.runDirectLegs(ctx, names, queries)
	perrs, okCount := collectLegErrors(legs)
	if okCount == 0 {
		if len(perrs) == 0 {
			perrs = append(perrs, noProviderError("explicit"))
		}
		return nil, &AllFailedError{Errors: perrs}
	}

	lists := make([]RankedList, len(legs))
	for i, leg := range legs {
		weight := baseWeight(i) * a.providerWeight(leg.name) * a.health.ClampWeight(strings.ToLower(leg.name))
		var items []provider.SearchResult
		if leg.ok {
			items = leg.out.Results
		}
		lists[i] = RankedList{Provider: leg.name, Items: items, Weight: weight}
	}
	fused := fuseAndDedupe(lists, maxResults)

	answer := ""
	answerLeg := -1
	if p.includeAnswer && p.responseFormat != "concise" {
		for i, leg := range legs {
			if leg.ok && supportsAnswer(leg.name) && strings.TrimSpace(leg.out.Answer) != "" {
				answer = leg.out.Answer
				answerLeg = i
				break
			}
		}
	}

	label := strings.Join(names, "+")
	providerUsed := label
	if len(names) > 1 {
		providerUsed = "blended(" + label + ")"
	}
	return &Response{
		Query:        p.query,
		ProviderUsed: providerUsed,
		Results:      fused,
		Answer:       answer,
		Citations:    multiLegCitationsWithPriority(legs, answerLeg),
		RouteDebug:   &RouteDebug{Intent: intent, Strategy: strategy, Reason: "Explicit providers"},
		ProviderErrors: func() []ProviderError {
			if len(perrs) == 0 {
				return nil
			}
			return perrs
		}(),
	}, nil
}

func (a *Aggregator) executeBlend(
	ctx context.Context,
	p searchParams,
	route routeResult,
	names []string,
	maxResults int,
	verify bool,
) (*Response, error) {
	includeAnswer := false
	if !verify {
		includeAnswer = p.includeAnswer
	}
	includeContent := p.includeContent || route.includeContent
	queries := make([]provider.SearchQuery, len(names))
	for i, name := range names {
		queries[i] = buildSearchQuery(p, route.intent, route.strategy, p.mode, name, maxResults, includeAnswer, includeContent)
	}
	legs := a.runDirectLegs(ctx, names, queries)
	perrs, okCount := collectLegErrors(legs)
	if okCount == 0 {
		if len(perrs) == 0 {
			perrs = append(perrs, noProviderError("blended"))
		}
		return nil, &AllFailedError{Errors: perrs}
	}

	lists := make([]RankedList, len(legs))
	for i, leg := range legs {
		weight := baseWeight(i) * a.providerWeight(names[i]) * a.health.ClampWeight(strings.ToLower(names[i]))
		var items []provider.SearchResult
		if leg.ok {
			items = leg.out.Results
		}
		lists[i] = RankedList{Provider: names[i], Items: items, Weight: weight}
	}

	fused := fuseAndDedupe(lists, maxResults)

	label := strings.Join(names, "+")
	var answer string
	answerLeg := -1
	providerUsed := "blended(" + label + ")"
	reason := "Blended " + label
	if verify {
		providerUsed = "verify(" + label + ")"
		reason = "Verify " + label + " — corroboration counts attached"
	} else if includeAnswer && p.responseFormat != "concise" {
		for i, leg := range legs {
			if leg.ok && supportsAnswer(leg.name) && strings.TrimSpace(leg.out.Answer) != "" {
				answer = leg.out.Answer
				answerLeg = i
				break
			}
		}
	}

	var providerErrors []ProviderError
	if len(perrs) > 0 {
		providerErrors = perrs
	}
	return &Response{
		Query:          p.query,
		ProviderUsed:   providerUsed,
		Results:        fused,
		Answer:         answer,
		Citations:      multiLegCitationsWithPriority(legs, answerLeg),
		RouteDebug:     &RouteDebug{Intent: route.intent, Strategy: route.strategy, Reason: reason},
		ProviderErrors: providerErrors,
	}, nil
}

func (a *Aggregator) finalizeDeep(ctx context.Context, route routeResult, label string, resp *Response) *Response {
	a.scrapeDeep(ctx, resp.Results, deepScrapeCount)
	reason := "Deep " + label + " + content scrape"
	if resp.RouteDebug != nil {
		resp.RouteDebug.Reason = reason
	} else {
		resp.RouteDebug = &RouteDebug{Intent: route.intent, Strategy: route.strategy, Reason: reason}
	}
	return resp
}

func (a *Aggregator) scrapeDeep(ctx context.Context, items []provider.SearchResult, maxCount int) {
	if a.extractor == nil || len(items) == 0 || maxCount <= 0 {
		return
	}
	count := len(items)
	if count > maxCount {
		count = maxCount
	}
	concurrency := count
	if concurrency > scrapeMaxConcurrency {
		concurrency = scrapeMaxConcurrency
	}
	onlyMainContent := true
	opts := extract.ExtractOptions{
		MaxChars:        deepScrapeMaxChars,
		OnlyMainContent: &onlyMainContent,
	}
	contents := make([]string, count)
	sem := make(chan struct{}, concurrency)
	var wg sync.WaitGroup
	for i := range count {
		url := strings.TrimSpace(items[i].URL)
		if url == "" {
			continue
		}
		wg.Add(1)
		go func(index int, target string) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			result, err := a.extractor.ExtractOne(ctx, target, opts)
			if err != nil {
				return
			}
			if strings.TrimSpace(result.Content) != "" {
				contents[index] = result.Content
			}
		}(i, url)
	}
	wg.Wait()
	for i := range count {
		if contents[i] != "" {
			items[i].Content = contents[i]
		}
	}
}

// searchMax resolves and caches maximum-quality requests. Providers plural
// selects an explicit subset. A singular Provider is validated; arxiv is added
// to the default all-provider selection only when explicitly requested as the
// singular provider (other singular providers remain informational).
func (a *Aggregator) searchMax(ctx context.Context, p searchParams) (*Response, error) {
	intent := resolveIntent(p.query, p.mode, p.intent)
	selected, names, err := a.maxSelection(p)
	if err != nil {
		return nil, err
	}
	keyParams := p
	keyParams.intent = intent
	keyParams.strategy = "max"
	key := cacheKey(keyParams, names)
	return a.fetch(ctx, key, p.forceFresh, func(workCtx context.Context) (*Response, error) {
		return a.executeMax(workCtx, p, intent, selected, names)
	})
}

func (a *Aggregator) maxSelection(p searchParams) ([]provider.SearchProvider, []string, error) {
	if p.provider != "auto" {
		if _, err := a.resolveExplicitProvider(p); err != nil {
			return nil, nil, err
		}
	}
	if len(p.providers) > 0 {
		selected, names, err := a.selectExplicitProviders(p.providers)
		if err != nil {
			return nil, nil, err
		}
		if len(selected) == 0 {
			return nil, nil, ErrNoProviders
		}
		return selected, names, nil
	}
	names := a.providerOrderNames()
	includeArxiv := p.provider == "arxiv" || (len(names) == 1 && names[0] == "arxiv")
	selected := make([]provider.SearchProvider, 0, len(names))
	outNames := make([]string, 0, len(names))
	for _, name := range names {
		if name == "arxiv" && !includeArxiv {
			continue
		}
		prov, ok := a.lookupProvider(name)
		if !ok || !supportsSearch(prov) || !a.isConfigured(name) {
			continue
		}
		selected = append(selected, prov)
		outNames = append(outNames, name)
	}
	if len(selected) == 0 {
		return nil, nil, ErrNoProviders
	}
	return selected, outNames, nil
}

func (a *Aggregator) executeMax(
	ctx context.Context,
	p searchParams,
	intent string,
	selected []provider.SearchProvider,
	names []string,
) (*Response, error) {
	budgetCtx, cancelBudget := context.WithTimeout(ctx, searchTotalTimeout)
	defer cancelBudget()

	maxResults := p.maxResults
	queries := make([]provider.SearchQuery, len(selected))
	for i := range selected {
		lowerName := strings.ToLower(strings.TrimSpace(names[i]))
		queries[i] = buildSearchQuery(p, intent, "max", p.mode, lowerName, maxResults, p.includeAnswer, true)
	}

	legs := a.runDirectLegsMax(budgetCtx, names, queries)
	perrs, okCount := collectLegErrors(legs)
	if okCount == 0 {
		if len(perrs) == 0 {
			perrs = append(perrs, noProviderError("max"))
		}
		return nil, &AllFailedError{Errors: perrs}
	}

	lists := make([]RankedList, len(legs))
	for i, leg := range legs {
		var items []provider.SearchResult
		if leg.ok {
			items = leg.out.Results
		}
		weight := baseWeight(i) * a.providerWeight(names[i]) * a.health.ClampWeight(strings.ToLower(names[i]))
		lists[i] = RankedList{Provider: names[i], Items: items, Weight: weight}
	}
	fused := fuseAndDedupe(lists, maxResults)

	answer := ""
	answerLeg := -1
	if p.includeAnswer && p.responseFormat != "concise" {
		for i, leg := range legs {
			if leg.ok && supportsAnswer(leg.name) && strings.TrimSpace(leg.out.Answer) != "" {
				answer = leg.out.Answer
				answerLeg = i
				break
			}
		}
	}

	a.scrapeDeep(budgetCtx, fused, maxScrapeCount)

	var providerErrors []ProviderError
	if len(perrs) > 0 {
		providerErrors = perrs
	}
	label := strings.Join(names, "+")
	return &Response{
		Query:          p.query,
		ProviderUsed:   "max(" + label + ")",
		Results:        fused,
		Answer:         answer,
		Citations:      multiLegCitationsWithPriority(legs, answerLeg),
		RouteDebug:     &RouteDebug{Intent: intent, Strategy: "max", Reason: "Maximum: all providers + corroboration + content scrape"},
		ProviderErrors: providerErrors,
	}, nil
}

func noProviderError(name string) ProviderError {
	return ProviderError{
		Provider:  name,
		Message:   "no search provider is available for this request",
		Error:     "no search provider is available for this request",
		Code:      provider.ErrorCodeNotConfigured,
		Hint:      "call trellis_health to inspect provider status; configure a provider API key, use strategy=fast, or specify a configured provider",
		Retryable: false,
	}
}

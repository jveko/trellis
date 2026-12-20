package search

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jveko/trellis/internal/extract"
	"github.com/jveko/trellis/internal/provider"
)

const (
	providerHedgeDelay   = 500 * time.Millisecond
	blendSoftDeadline    = 3500 * time.Millisecond
	searchTotalTimeout   = 60 * time.Second
	xaiTimeoutFloor      = 25 * time.Second
	deepScrapeCount      = 3
	maxScrapeCount       = 5
	scrapeMaxConcurrency = 5
	deepScrapeMaxChars   = 50000
	maxErrorChars        = 256
)

func baseWeight(index int) float64 {
	if index == 0 {
		return 1.0
	}
	return 0.7
}

type dispatchKind int

const (
	dispatchSingle dispatchKind = iota
	dispatchHybrid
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
	case dispatchHybrid:
		if len(p.blendProviders) > 0 {
			return p.blendProviders
		}
		return []string{"tavily", "xai"}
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
	if route.decision.Provider == "hybrid" {
		return dispatchPlan{kind: dispatchHybrid, blendProviders: []string{a.preferredWebProvider(), "xai"}}
	}
	sources := route.decision.Sources
	if len(sources) == 0 {
		sources = p.sources
	}
	if a.shouldBlendWebProviders(p.provider, route.decision.Provider, sources, route.strategy, route.intent) {
		names := a.webBlendCandidates(route.strategy, route.intent, route.decision.Provider)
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
	switch plan.kind {
	case dispatchHybrid:
		return a.executeHybrid(ctx, p, route)
	case dispatchVerify:
		return a.executeBlend(ctx, p, route, plan.blendProviders, p.maxResults, true)
	case dispatchDeep:
		return a.executeDeep(ctx, p, route, plan.blendProviders)
	case dispatchBlend:
		return a.executeBlend(ctx, p, route, plan.blendProviders, p.maxResults, false)
	default:
		return a.executeSingle(ctx, p, route.intent, route.strategy, route.decision, p.maxResults, p.includeAnswer, p.includeContent || route.includeContent, len(a.priority) == 0)
	}
}

func newProviderError(providerName string, err error, timedOut bool) ProviderError {
	var info provider.ErrorInfo
	if timedOut {
		info = provider.ClassifyError(context.DeadlineExceeded)
	} else {
		info = provider.ClassifyError(err)
	}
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

func (a *Aggregator) fallbackChain(name string) []string {
	if len(a.priority) == 0 {
		return defaultFallbackChain(name)
	}
	lower := strings.ToLower(strings.TrimSpace(name))
	out := []string{name}
	seen := map[string]struct{}{lower: {}}
	for _, candidate := range a.providerOrderNames() {
		if _, dup := seen[candidate]; dup {
			continue
		}
		seen[candidate] = struct{}{}
		out = append(out, candidate)
	}
	return out
}

func defaultFallbackChain(name string) []string {
	switch name {
	case "tavily":
		return []string{"tavily", "exa", "firecrawl", "parallel", "perplexity", "brave", "you"}
	case "firecrawl":
		return []string{"firecrawl", "exa", "tavily", "parallel", "perplexity", "brave", "you"}
	case "exa":
		return []string{"exa", "firecrawl", "tavily", "parallel", "perplexity", "brave", "you"}
	case "epochal":
		return []string{"epochal", "exa", "firecrawl", "tavily", "parallel", "perplexity", "brave", "you"}
	case "xai":
		return []string{"xai"}
	case "brave":
		return []string{"brave", "tavily", "exa", "firecrawl", "parallel", "perplexity", "you"}
	case "parallel":
		return []string{"parallel", "exa", "firecrawl", "perplexity", "tavily", "brave", "you"}
	case "perplexity":
		return []string{"perplexity", "exa", "firecrawl", "parallel", "tavily", "brave", "you"}
	case "you":
		return []string{"you", "firecrawl", "exa", "parallel", "perplexity", "tavily", "brave"}
	default:
		return []string{name}
	}
}

type fallbackLeg struct {
	name     string
	provider provider.SearchProvider
}

func (a *Aggregator) attemptTimeout(name string) time.Duration {
	timeout := a.timeout
	if strings.EqualFold(name, "xai") && timeout < xaiTimeoutFloor {
		timeout = xaiTimeoutFloor
	}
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
	attemptCtx, cancel := context.WithTimeout(ctx, a.attemptTimeout(name))
	defer cancel()
	start := time.Now()
	out, err = p.Search(attemptCtx, q)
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
		info := provider.ClassifyError(err)
		if timedOut {
			info = provider.ClassifyError(context.DeadlineExceeded)
		}
		a.health.RecordProviderError(lower, string(info.Code), info.StatusCode, info.ErrorText())
	}
	return out, actual, err, timedOut
}

func deriveSingleCitations(results []provider.SearchResult) []provider.Citation {
	var derived []provider.Citation
	for _, result := range results {
		if result.URL == "" {
			continue
		}
		derived = append(derived, provider.Citation{Title: result.Title, URL: result.URL})
	}
	return DedupeCitations(derived)
}

func defaultResultSource(sources []string) string {
	if containsString(sources, "x") && !containsString(sources, "web") {
		return "x"
	}
	return "web"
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

	sources := decision.Sources
	if len(sources) == 0 {
		sources = p.sources
	}
	defaultSource := defaultResultSource(sources)
	for i := range results {
		if results[i].Provider == "" {
			results[i].Provider = actual
		}
		if results[i].Source == "" {
			results[i].Source = defaultSource
		}
	}

	answer := ""
	if includeAnswer && p.responseFormat != "concise" {
		answer = out.Answer
	}
	citations := out.Citations
	if len(citations) == 0 {
		citations = deriveSingleCitations(results)
	}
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
	includeAnswer, includeContent, hedge bool,
) (*Response, error) {
	if decision.Provider == "" {
		return nil, &AllFailedError{Errors: []ProviderError{noProviderError("unknown")}}
	}

	budgetCtx, cancelBudget := context.WithTimeout(ctx, searchTotalTimeout)
	defer cancelBudget()

	chain := a.fallbackChain(decision.Provider)
	available := make([]fallbackLeg, 0, len(chain))
	for _, name := range chain {
		if prov, ok := a.lookupProvider(name); ok && supportsSearch(prov) {
			available = append(available, fallbackLeg{name: strings.ToLower(name), provider: prov})
		}
	}
	if len(available) == 0 {
		return nil, &AllFailedError{Errors: []ProviderError{noProviderError(decision.Provider)}}
	}

	q := buildSearchQuery(p, intent, strategy, p.mode, decision, maxResults, includeAnswer, includeContent)

	if len(available) == 1 || !hedge {
		providerErrors := make([]ProviderError, 0, len(available))
		for _, leg := range available {
			out, actual, err, timedOut := a.callProvider(budgetCtx, leg.name, leg.provider, q)
			if err == nil {
				return a.singleSuccess(p, intent, strategy, decision, maxResults, includeAnswer, actual, out), nil
			}
			providerErrors = append(providerErrors, newProviderError(leg.name, err, timedOut))
		}
		return nil, &AllFailedError{Errors: providerErrors}
	}

	primary := available[0]
	secondary := available[1]
	rest := available[2:]

	hctx, cancelHedge := context.WithCancel(budgetCtx)
	defer cancelHedge()

	type hedgeResult struct {
		leg      fallbackLeg
		out      provider.SearchOutput
		actual   string
		err      error
		timedOut bool
	}
	resultsCh := make(chan hedgeResult, 2)
	startLeg := func(leg fallbackLeg) {
		go func() {
			out, actual, err, timedOut := a.callProvider(hctx, leg.name, leg.provider, q)
			resultsCh <- hedgeResult{leg: leg, out: out, actual: actual, err: err, timedOut: timedOut}
		}()
	}

	startLeg(primary)
	timer := time.NewTimer(providerHedgeDelay)
	defer timer.Stop()
	timerCh := timer.C
	secondaryStarted := false
	primaryDone := false
	secondaryDone := false
	var primaryErr, secondaryErr *ProviderError

	for {
		select {
		case res := <-resultsCh:
			if res.leg.name == primary.name && !primaryDone {
				if res.err == nil {
					cancelHedge()
					return a.singleSuccess(p, intent, strategy, decision, maxResults, includeAnswer, res.actual, res.out), nil
				}
				primaryDone = true
				pe := newProviderError(res.leg.name, res.err, res.timedOut)
				primaryErr = &pe
				if !secondaryStarted {
					if timerCh != nil {
						timer.Stop()
						timerCh = nil
					}
					secondaryStarted = true
					startLeg(secondary)
				}
				if secondaryDone {
					goto restPhase
				}
			} else if res.leg.name == secondary.name && !secondaryDone {
				if res.err == nil {
					cancelHedge()
					return a.singleSuccess(p, intent, strategy, decision, maxResults, includeAnswer, res.actual, res.out), nil
				}
				secondaryDone = true
				pe := newProviderError(res.leg.name, res.err, res.timedOut)
				secondaryErr = &pe
				if primaryDone {
					goto restPhase
				}
			}
		case <-timerCh:
			timerCh = nil
			if !secondaryStarted && !primaryDone {
				secondaryStarted = true
				startLeg(secondary)
			}
		}
	}

restPhase:
	cancelHedge()
	providerErrors := make([]ProviderError, 0, len(available))
	if primaryErr != nil {
		providerErrors = append(providerErrors, *primaryErr)
	}
	if secondaryErr != nil {
		providerErrors = append(providerErrors, *secondaryErr)
	}
	for _, leg := range rest {
		out, actual, err, timedOut := a.callProvider(budgetCtx, leg.name, leg.provider, q)
		if err == nil {
			return a.singleSuccess(p, intent, strategy, decision, maxResults, includeAnswer, actual, out), nil
		}
		providerErrors = append(providerErrors, newProviderError(leg.name, err, timedOut))
	}
	return nil, &AllFailedError{Errors: providerErrors}
}

func providerErrorsFrom(err error, fallbackProvider string) []ProviderError {
	if err == nil {
		return nil
	}
	var allFailed *AllFailedError
	if errors.As(err, &allFailed) && len(allFailed.Errors) > 0 {
		return append([]ProviderError(nil), allFailed.Errors...)
	}
	return []ProviderError{newProviderError(fallbackProvider, err, errors.Is(err, context.DeadlineExceeded))}
}

type multiLegResult struct {
	response *Response
	errs     []ProviderError
	ok       bool
}

func (a *Aggregator) executeHybrid(ctx context.Context, p searchParams, route routeResult) (*Response, error) {
	maxResults := p.maxResults
	preferredWeb := a.preferredWebProvider()
	var web, social multiLegResult
	var wg sync.WaitGroup
	wg.Add(2)

	go func() {
		defer wg.Done()
		pWeb := p
		pWeb.sources = []string{"web"}
		decision := routeDecision{Provider: preferredWeb, Reason: "Hybrid web search", Sources: []string{"web"}}
		resp, err := a.executeSingle(ctx, pWeb, route.intent, route.strategy, decision, maxResults, p.includeAnswer, p.includeContent, false)
		if err != nil {
			web = multiLegResult{errs: providerErrorsFrom(err, preferredWeb)}
			return
		}
		web = multiLegResult{response: resp, ok: true}
	}()

	go func() {
		defer wg.Done()
		pSocial := p
		pSocial.mode = "social"
		pSocial.sources = []string{"x"}
		socialMax := maxResults
		if socialMax > 5 {
			socialMax = 5
		}
		decision := routeDecision{Provider: "xai", Reason: "Hybrid social search", Sources: []string{"x"}}
		resp, err := a.executeSingle(ctx, pSocial, "status", "fast", decision, socialMax, p.includeAnswer, p.includeContent, false)
		if err != nil {
			social = multiLegResult{errs: providerErrorsFrom(err, "xai")}
			return
		}
		social = multiLegResult{response: resp, ok: true}
	}()

	wg.Wait()

	if !web.ok && !social.ok {
		perrs := make([]ProviderError, 0, len(web.errs)+len(social.errs))
		perrs = append(perrs, web.errs...)
		perrs = append(perrs, social.errs...)
		if len(perrs) == 0 {
			perrs = append(perrs, ProviderError{Provider: "hybrid", Message: "hybrid search failed: web and social providers unavailable", Error: "hybrid search failed: web and social providers unavailable", Code: provider.ErrorCodeUpstreamUnavailable, Hint: "call trellis_health and retry with strategy=fast or a specific provider", Retryable: true})
		}
		return nil, &AllFailedError{Errors: perrs}
	}

	webProvider := preferredWeb
	var webItems []provider.SearchResult
	var webAnswer string
	if web.ok {
		if web.response.ProviderUsed != "" {
			webProvider = web.response.ProviderUsed
		}
		webItems = web.response.Results
		webAnswer = web.response.Answer
	}
	socialProvider := "xai"
	var socialItems []provider.SearchResult
	if social.ok {
		if social.response.ProviderUsed != "" {
			socialProvider = social.response.ProviderUsed
		}
		socialItems = social.response.Results
	}

	webWeight := baseWeight(0) * a.providerWeight(webProvider) * a.health.ClampWeight(strings.ToLower(webProvider))
	socialWeight := baseWeight(1) * a.providerWeight(socialProvider) * a.health.ClampWeight(strings.ToLower(socialProvider))
	lists := []RankedList{
		{Provider: webProvider, Items: webItems, Weight: webWeight},
		{Provider: socialProvider, Items: socialItems, Weight: socialWeight},
	}
	merged := fuseAndDedupe(lists, maxResults)

	answer := ""
	if p.includeAnswer && p.responseFormat != "concise" && web.ok {
		answer = webAnswer
	}
	citationLists := make([][]provider.Citation, 0, 2)
	if web.ok {
		citationLists = append(citationLists, web.response.Citations)
	}
	if social.ok {
		citationLists = append(citationLists, social.response.Citations)
	}
	citations := DedupeCitations(citationLists...)

	var providerErrors []ProviderError
	if !web.ok {
		providerErrors = append(providerErrors, web.errs...)
	}
	if !social.ok {
		providerErrors = append(providerErrors, social.errs...)
	}

	return &Response{
		Query:          p.query,
		ProviderUsed:   "hybrid",
		Results:        merged,
		Answer:         answer,
		Citations:      citations,
		RouteDebug:     &RouteDebug{Intent: route.intent, Strategy: route.strategy, Reason: "Hybrid web + social"},
		ProviderErrors: providerErrors,
	}, nil
}

func fuseAndDedupe(lists []RankedList, maxResults int) []provider.SearchResult {
	fused := ReciprocalRankFusion(lists, maxResults)
	fused = FuzzyDedupe(fused, 0)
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
	if !ok || !supportsSearch(prov) {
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

func multiLegCitations(legs []directLegOutcome) []provider.Citation {
	citationLists := make([][]provider.Citation, 0, len(legs))
	for _, leg := range legs {
		if !leg.ok {
			continue
		}
		if len(leg.out.Citations) > 0 {
			citationLists = append(citationLists, leg.out.Citations)
			continue
		}
		derived := make([]provider.Citation, 0, len(leg.out.Results))
		for _, result := range leg.out.Results {
			if result.URL == "" {
				continue
			}
			derived = append(derived, provider.Citation{
				Title:   result.Title,
				URL:     result.URL,
				Snippet: result.Snippet,
			})
		}
		citationLists = append(citationLists, derived)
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
	queries := make([]provider.SearchQuery, len(selected))
	for i := range selected {
		name := names[i]
		lowerName := strings.ToLower(name)
		decision := routeDecision{
			Provider:    lowerName,
			Reason:      "Explicit providers",
			TavilyTopic: explicitTavilyTopic(lowerName, p.mode, intent),
			Sources:     p.sources,
		}
		queries[i] = buildSearchQuery(p, intent, strategy, p.mode, decision, maxResults, p.includeAnswer, p.includeContent)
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
	if p.includeAnswer && p.responseFormat != "concise" {
		for _, leg := range legs {
			if leg.ok {
				answer = leg.out.Answer
				break
			}
		}
	}

	label := strings.Join(names, "+")
	return &Response{
		Query:        p.query,
		ProviderUsed: "blended(" + label + ")",
		Results:      fused,
		Answer:       answer,
		Citations:    multiLegCitations(legs),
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
	queries := make([]provider.SearchQuery, len(names))
	for i, name := range names {
		decision := route.decision
		decision.Provider = name
		decision.Reason = "Blended[" + strconv.Itoa(i) + "]: " + name
		queries[i] = buildSearchQuery(p, route.intent, route.strategy, p.mode, decision, maxResults, includeAnswer, false)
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

	var fused []provider.SearchResult
	if verify {
		fused = CorroborationFusion(lists, maxResults)
	} else {
		fused = ReciprocalRankFusion(lists, maxResults)
	}
	fused = FuzzyDedupe(fused, 0)
	if fused == nil {
		fused = []provider.SearchResult{}
	}

	label := strings.Join(names, "+")
	var answer string
	providerUsed := "blended(" + label + ")"
	reason := "Blended " + label
	if verify {
		providerUsed = "verify(" + label + ")"
		reason = "Verify " + label + " — corroboration counts attached"
	} else if includeAnswer && p.responseFormat != "concise" && len(legs) > 0 && legs[0].ok {
		answer = legs[0].out.Answer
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
		Citations:      multiLegCitations(legs),
		RouteDebug:     &RouteDebug{Intent: route.intent, Strategy: route.strategy, Reason: reason},
		ProviderErrors: providerErrors,
	}, nil
}

func (a *Aggregator) executeDeep(ctx context.Context, p searchParams, route routeResult, names []string) (*Response, error) {
	resp, err := a.executeBlend(ctx, p, route, names, p.maxResults, false)
	if err != nil {
		return nil, err
	}
	a.scrapeDeep(ctx, resp.Results, deepScrapeCount)
	label := strings.Join(names, "+")
	reason := "Deep " + label + " + content scrape"
	if resp.RouteDebug != nil {
		resp.RouteDebug.Reason = reason
	} else {
		resp.RouteDebug = &RouteDebug{Intent: route.intent, Strategy: route.strategy, Reason: reason}
	}
	return resp, nil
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

// searchMax resolves and caches maximum-quality requests. A singular Provider
// is validated but ignored unless Providers plural selects an explicit subset.
func (a *Aggregator) searchMax(ctx context.Context, p searchParams) (*Response, error) {
	intent := resolveIntent(p.query, p.mode, p.intent, p.sources)
	selected, names, err := a.maxSelection(p, intent)
	if err != nil {
		return nil, err
	}
	key := cacheKey(p, names)
	return a.fetch(ctx, key, p.forceFresh, func(workCtx context.Context) (*Response, error) {
		return a.executeMax(workCtx, p, intent, selected, names)
	})
}

func (a *Aggregator) maxSelection(p searchParams, intent string) ([]provider.SearchProvider, []string, error) {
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
	if p.provider != "auto" {
		if _, err := a.resolveExplicitProvider(p, intent, p.sources); err != nil {
			return nil, nil, err
		}
	}
	selected := make([]provider.SearchProvider, 0, len(a.providers))
	names := make([]string, 0, len(a.providers))
	for _, prov := range a.providers {
		if !supportsSearch(prov) {
			continue
		}
		selected = append(selected, prov)
		names = append(names, prov.Name())
	}
	if len(selected) == 0 {
		return nil, nil, ErrNoProviders
	}
	return selected, names, nil
}

func maxTavilyTopic(providerName, mode, intent, query string) string {
	switch {
	case mode == "news" || intent == "news" || intent == "status":
		return "news"
	case isFinanceQuery(query):
		return "finance"
	default:
		return explicitTavilyTopic(providerName, mode, intent)
	}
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
		name := names[i]
		lowerName := strings.ToLower(strings.TrimSpace(name))
		decision := routeDecision{
			Provider:            lowerName,
			Reason:              "Maximum",
			TavilyTopic:         maxTavilyTopic(lowerName, p.mode, intent, p.query),
			FirecrawlCategories: firecrawlCategories(p.mode, intent),
			Sources:             p.sources,
		}
		queries[i] = buildSearchQuery(p, intent, "max", p.mode, decision, maxResults, p.includeAnswer, true)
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
	fused := CorroborationFusion(lists, 0)
	fused = FuzzyDedupe(fused, 0)
	if len(fused) > maxResults {
		fused = fused[:maxResults]
	}
	if fused == nil {
		fused = []provider.SearchResult{}
	}

	answer := ""
	if p.includeAnswer && p.responseFormat != "concise" {
		for _, leg := range legs {
			if leg.ok && leg.out.Answer != "" {
				answer = leg.out.Answer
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
		Citations:      multiLegCitations(legs),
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

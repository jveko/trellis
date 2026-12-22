package search

import (
	"regexp"
	"strings"

	"github.com/jveko/trellis/internal/provider"
)

var (
	newsPatterns = []*regexp.Regexp{
		regexp.MustCompile(`\bjust now\b`),
		regexp.MustCompile(`\blatest\b`),
		regexp.MustCompile(`\bnews\b`),
		regexp.MustCompile(`\bupdate\b`),
		regexp.MustCompile(`\brelease\b`),
		regexp.MustCompile(`\bannounc`),
		regexp.MustCompile(`\bbreaking\b`),
	}
	newsNegativePatterns = []*regexp.Regexp{
		regexp.MustCompile(`\bbreaking change\b`),
		regexp.MustCompile(`\blatest version\b`),
		regexp.MustCompile(`\bupdate.*(?:npm|pip|yarn|pnpm)\b`),
	}
	comparisonPatterns = []*regexp.Regexp{
		regexp.MustCompile(`\bvs\.?\b`),
		regexp.MustCompile(`\bversus\b`),
		regexp.MustCompile(`\bcompare\b`),
		regexp.MustCompile(`\bdifference\b`),
		regexp.MustCompile(`\bwhich is better\b`),
		regexp.MustCompile(`\bpros and cons\b`),
	}
	tutorialPatterns = []*regexp.Regexp{
		regexp.MustCompile(`\bhow to\b`),
		regexp.MustCompile(`\bguide\b`),
		regexp.MustCompile(`\btutorial\b`),
		regexp.MustCompile(`\bgetting started\b`),
		regexp.MustCompile(`\bstep by step\b`),
		regexp.MustCompile(`\bwalkthrough\b`),
	}
	docsPatterns = []*regexp.Regexp{
		regexp.MustCompile(`\bdocs\b`),
		regexp.MustCompile(`\bdocumentation\b`),
		regexp.MustCompile(`\bapi\b`),
		regexp.MustCompile(`\bpricing\b`),
		regexp.MustCompile(`\breadme\b`),
		regexp.MustCompile(`\breference\b`),
		regexp.MustCompile(`\bspec\b`),
	}
	statusPatterns = []*regexp.Regexp{
		regexp.MustCompile(`\bstatus\b`),
		regexp.MustCompile(`\bincident\b`),
		regexp.MustCompile(`\boutage\b`),
		regexp.MustCompile(`\brelease\b`),
		regexp.MustCompile(`\broadmap\b`),
		regexp.MustCompile(`\bchangelog\b`),
	}
	exploratoryPatterns = []*regexp.Regexp{
		regexp.MustCompile(`\bwhy\b`),
		regexp.MustCompile(`\bimpact\b`),
		regexp.MustCompile(`\banalysis\b`),
		regexp.MustCompile(`\btrend\b`),
		regexp.MustCompile(`\becosystem\b`),
		regexp.MustCompile(`\bfuture\b`),
	}
	financePatterns = []*regexp.Regexp{
		regexp.MustCompile(`(?i)\bstock\b`),
		regexp.MustCompile(`(?i)\bfinancial markets?\b`),
		regexp.MustCompile(`(?i)\bearnings\b`),
		regexp.MustCompile(`(?i)\bticker\b`),
		regexp.MustCompile(`(?i)\bnasdaq\b`),
		regexp.MustCompile(`(?i)\bs&p\s*500\b`),
		regexp.MustCompile(`(?i)\bsec filing\b`),
		regexp.MustCompile(`(?i)\bcrypto\b`),
		regexp.MustCompile(`(?i)\bbitcoin\b`),
		regexp.MustCompile(`(?i)\bforex\b`),
		regexp.MustCompile(`(?i)\bipo\b`),
		regexp.MustCompile(`(?i)\bdividend\b`),
		regexp.MustCompile(`(?i)\bequities\b`),
		regexp.MustCompile(`(?i)\bbond yield\b`),
		regexp.MustCompile(`(?i)\bshare price\b`),
		regexp.MustCompile(`(?i)\bmarket cap\b`),
	}
)

type routeDecision struct {
	Provider string
	Reason   string
}

type routeResult struct {
	decision       routeDecision
	intent         string
	strategy       string
	includeContent bool
}

func matchesAny(patterns []*regexp.Regexp, query string) bool {
	for _, pattern := range patterns {
		if pattern.MatchString(query) {
			return true
		}
	}
	return false
}

// resolveIntent detects the query intent using explicit intent, mode
// overrides, and keyword patterns in the reference order.
func resolveIntent(query, mode, intent string) string {
	if intent != "auto" {
		return intent
	}
	switch mode {
	case "news":
		return "news"
	case "docs", "github", "pdf":
		return "resource"
	case "research":
		return "exploratory"
	}
	queryLower := strings.ToLower(query)
	if matchesAny(newsPatterns, queryLower) && !matchesAny(newsNegativePatterns, queryLower) {
		return "news"
	}
	if matchesAny(comparisonPatterns, queryLower) {
		return "comparison"
	}
	if matchesAny(tutorialPatterns, queryLower) {
		return "tutorial"
	}
	if matchesAny(docsPatterns, queryLower) {
		return "resource"
	}
	if matchesAny(statusPatterns, queryLower) {
		return "status"
	}
	if matchesAny(exploratoryPatterns, queryLower) {
		return "exploratory"
	}
	return "factual"
}

// resolveStrategy chooses how much evidence to gather for a request.
func resolveStrategy(mode, intent, strategy string) string {
	if strategy == "maximum" {
		strategy = "max"
	}
	if strategy != "auto" {
		return strategy
	}
	if mode == "research" {
		return "deep"
	}
	if intent == "comparison" || intent == "exploratory" {
		return "verify"
	}
	if mode == "docs" || mode == "github" || mode == "pdf" || intent == "resource" || intent == "tutorial" {
		return "balanced"
	}
	return "fast"
}

// firecrawlCategories maps mode to valid Firecrawl categories. Developer
// replaces the removed github category; documentation queries stay unfiltered
// so they are not restricted to academic research sources.
func firecrawlCategories(mode string) []string {
	switch mode {
	case "github":
		return []string{"developer"}
	case "pdf":
		return []string{"pdf"}
	default:
		return nil
	}
}

// isFinanceQuery reports whether the query looks like a markets/finance query.
func isFinanceQuery(query string) bool {
	return matchesAny(financePatterns, query)
}

// resolveTopic derives the news/finance/general topic for every search leg.
func resolveTopic(mode, intent, query string) string {
	switch {
	case mode == "news" || intent == "news" || intent == "status":
		return "news"
	case isFinanceQuery(query):
		return "finance"
	default:
		return "general"
	}
}

func containsString(list []string, target string) bool {
	for _, item := range list {
		if item == target {
			return true
		}
	}
	return false
}

// supportsAnswer reports whether the provider's registry contract honors
// answer synthesis. Unknown provider names (for example test stubs) default to
// allowing answers.
func supportsAnswer(name string) bool {
	info, ok := provider.ProviderInfoByName(name)
	if !ok {
		return true
	}
	return info.SearchCaps.Answer
}

// supportsContent reports whether the provider's registry contract honors
// inline content. Unknown provider names (for example test stubs) default to
// allowing content.
func supportsContent(name string) bool {
	info, ok := provider.ProviderInfoByName(name)
	if !ok {
		return true
	}
	return info.SearchCaps.Content
}

func (a *Aggregator) resolveExplicitProvider(p searchParams) (routeDecision, error) {
	providerName := p.provider
	if !a.canServe(providerName) {
		return routeDecision{}, &UnknownProviderError{Name: providerName}
	}
	return routeDecision{
		Provider: providerName,
		Reason:   "Explicitly specified " + providerName,
	}, nil
}

func providerDisplayName(name string) string {
	if name == "" {
		return ""
	}
	return strings.ToUpper(name[:1]) + name[1:]
}

func (a *Aggregator) resolveContentProvider() (routeDecision, bool) {
	firecrawlConfigured := a.canServe("firecrawl")
	if firecrawlConfigured && supportsContent("firecrawl") && a.health.Healthy("firecrawl") {
		return routeDecision{
			Provider: "firecrawl",
			Reason:   "Request needs content, prefer Firecrawl search + scrape",
		}, true
	}
	for _, name := range a.autoOrderNames() {
		if !a.canServe(name) || !supportsContent(name) || !a.health.Healthy(name) {
			continue
		}
		reason := "Firecrawl not configured, content query falls back to " + providerDisplayName(name)
		if firecrawlConfigured {
			reason = "Firecrawl unavailable, content query falls back to " + providerDisplayName(name)
		}
		return routeDecision{Provider: name, Reason: reason}, true
	}
	return routeDecision{}, false
}

// providerOrderNames returns configured search-capable provider names in
// effective priority order. NewAggregator sorts providers by the effective
// priority list (Options.Priority or provider.SearchPriority()), so configured
// order already reflects priority while unlisted providers keep their relative
// registration order.
func (a *Aggregator) providerOrderNames() []string {
	names := make([]string, 0, len(a.providers))
	seen := make(map[string]struct{}, len(a.providers))
	for _, p := range a.providers {
		if !supportsSearch(p) {
			continue
		}
		name := strings.ToLower(strings.TrimSpace(p.Name()))
		if name == "" || !a.isConfigured(name) {
			continue
		}
		if _, dup := seen[name]; dup {
			continue
		}
		seen[name] = struct{}{}
		names = append(names, name)
	}
	return names
}

// autoOrderNames returns automatic routing candidates in priority order.
// arXiv is excluded whenever another search provider is configured; it is only
// selectable automatically when it is the sole configured search provider.
func (a *Aggregator) autoOrderNames() []string {
	names := a.providerOrderNames()
	hasNonArxiv := false
	for _, name := range names {
		if name != "arxiv" {
			hasNonArxiv = true
			break
		}
	}
	if !hasNonArxiv {
		return names
	}
	out := make([]string, 0, len(names))
	for _, name := range names {
		if name == "arxiv" {
			continue
		}
		out = append(out, name)
	}
	return out
}

func (a *Aggregator) fallbackChain(name string) []string {
	name = strings.ToLower(strings.TrimSpace(name))
	chain := make([]string, 0, len(a.providers))
	if name != "" {
		chain = append(chain, name)
	}
	seen := make(map[string]struct{}, len(a.providers))
	if name != "" {
		seen[name] = struct{}{}
	}
	for _, candidate := range a.autoOrderNames() {
		if _, dup := seen[candidate]; dup {
			continue
		}
		seen[candidate] = struct{}{}
		chain = append(chain, candidate)
	}
	return chain
}

func (a *Aggregator) priorityRouteDecision() (routeDecision, bool) {
	for _, candidate := range a.autoOrderNames() {
		if a.canServe(candidate) && a.health.Healthy(candidate) {
			return routeDecision{
				Provider: candidate,
				Reason:   "Benchmark priority provider",
			}, true
		}
	}
	return routeDecision{}, false
}

func (a *Aggregator) routeFallback() routeDecision {
	candidates := a.autoOrderNames()
	bestProvider := ""
	bestScore := -1.0
	for _, name := range candidates {
		if !a.canServe(name) {
			continue
		}
		if a.health.Healthy(name) {
			return routeDecision{
				Provider: name,
				Reason:   "Fallback — selected available provider",
			}
		}
		score := a.health.Score(name)
		if score > bestScore {
			bestScore = score
			bestProvider = name
		}
	}
	if bestProvider != "" {
		return routeDecision{
			Provider: bestProvider,
			Reason:   "Fallback — degraded mode, highest health score",
		}
	}
	return routeDecision{
		Provider: "",
		Reason:   "No provider available — all candidates failed",
	}
}

func (a *Aggregator) routeSearch(p searchParams) (routeResult, error) {
	intent := resolveIntent(p.query, p.mode, p.intent)
	strategy := resolveStrategy(p.mode, intent, p.strategy)
	wantsContent := strategy == "deep" || p.includeContent

	if p.provider != "auto" {
		decision, err := a.resolveExplicitProvider(p)
		if err != nil {
			return routeResult{}, err
		}
		return routeResult{
			decision:       decision,
			intent:         intent,
			strategy:       strategy,
			includeContent: p.includeContent || strategy == "deep",
		}, nil
	}

	if wantsContent {
		if decision, ok := a.resolveContentProvider(); ok {
			return routeResult{
				decision:       decision,
				intent:         intent,
				strategy:       strategy,
				includeContent: true,
			}, nil
		}
	}

	if decision, ok := a.priorityRouteDecision(); ok {
		return routeResult{
			decision:       decision,
			intent:         intent,
			strategy:       strategy,
			includeContent: wantsContent,
		}, nil
	}

	return routeResult{
		decision:       a.routeFallback(),
		intent:         intent,
		strategy:       strategy,
		includeContent: wantsContent,
	}, nil
}

// webBlendCandidates returns the ordered healthy web-search providers for a
// blended strategy: top two by priority for balanced/deep, top three for
// verify. Deep and verify runs retain the resolved content decision provider
// when it is outside the top slots.
func (a *Aggregator) webBlendCandidates(strategy, decision string) []string {
	names := make([]string, 0, len(a.providers))
	for _, name := range a.autoOrderNames() {
		if !a.canServe(name) || !a.health.Healthy(name) {
			continue
		}
		names = append(names, name)
	}
	if len(names) == 0 {
		return nil
	}
	limit := 2
	if strategy == "verify" {
		limit = 3
	}
	if (strategy == "deep" || strategy == "verify") && decision != "" && a.canServe(decision) && a.health.Healthy(decision) {
		hasDecision := false
		top := min(limit, len(names))
		for _, name := range names[:top] {
			if name == decision {
				hasDecision = true
				break
			}
		}
		if !hasDecision {
			names = append([]string{names[0], decision}, names[1:]...)
		}
	}
	if len(names) > limit {
		names = names[:limit]
	}
	return names
}

func (a *Aggregator) shouldBlendWebProviders(requestedProvider, decisionProvider, strategy string) bool {
	if requestedProvider != "auto" {
		return false
	}
	names := a.webBlendCandidates(strategy, decisionProvider)
	if len(names) < 2 {
		return false
	}
	switch strategy {
	case "verify", "deep":
		return true
	case "balanced":
		return containsString(names, decisionProvider)
	default:
		return false
	}
}

func buildSearchQuery(
	p searchParams,
	intent, strategy, mode, providerName string,
	maxResults int,
	includeAnswer, includeContent bool,
) provider.SearchQuery {
	topic := resolveTopic(mode, intent, p.query)
	categories := firecrawlCategories(mode)
	firecrawlSources := []string{"web"}
	if topic == "news" {
		firecrawlSources = []string{"news"}
	}
	return provider.SearchQuery{
		Query:               p.query,
		MaxResults:          maxResults,
		Mode:                mode,
		Intent:              intent,
		Strategy:            strategy,
		IncludeDomains:      p.includeDomains,
		ExcludeDomains:      p.excludeDomains,
		FromDate:            p.fromDate,
		ToDate:              p.toDate,
		TimeRange:           p.timeRange,
		Country:             p.country,
		ExactMatch:          p.exactMatch,
		SearchDepth:         p.searchDepth,
		ForceFresh:          p.forceFresh,
		IncludeContent:      includeContent && supportsContent(providerName),
		IncludeAnswer:       includeAnswer && p.responseFormat != "concise" && supportsAnswer(providerName),
		TavilyTopic:         topic,
		FirecrawlCategories: categories,
		FirecrawlSources:    firecrawlSources,
	}
}

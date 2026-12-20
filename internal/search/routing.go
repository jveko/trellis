package search

import (
	"regexp"
	"slices"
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
		regexp.MustCompile(`(?i)\bstock market\b`),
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
	Provider            string
	Reason              string
	TavilyTopic         string
	FirecrawlCategories []string
	Sources             []string
}

type routeResult struct {
	decision       routeDecision
	intent         string
	strategy       string
	includeContent bool
}

type routeRule struct {
	priority            int
	provider            string
	reason              string
	tavilyTopic         string
	firecrawlCategories []string
	sources             []string
	matchMode           string
	matchIntent         string
	matchSources        []string
}

// routeTable is kept in descending priority order, preserving the reference
// table's stable ordering among equal-priority rules.
var routeTable = []routeRule{
	{priority: 100, provider: "xai", reason: "Social search", matchSources: []string{"x"}, matchMode: "social"},
	{priority: 90, provider: "tavily", reason: "News search", tavilyTopic: "news", matchMode: "news"},
	{priority: 85, provider: "tavily", reason: "Document discovery", matchMode: "docs"},
	{priority: 85, provider: "tavily", reason: "GitHub document discovery", matchMode: "github"},
	{priority: 85, provider: "tavily", reason: "PDF document discovery", matchMode: "pdf"},
	{priority: 85, provider: "tavily", reason: "News search (auto-detected)", tavilyTopic: "news", matchIntent: "news"},
	{priority: 85, provider: "tavily", reason: "Status search", tavilyTopic: "news", matchIntent: "status"},
	{priority: 80, provider: "firecrawl", reason: "Document search", matchMode: "docs"},
	{priority: 70, provider: "tavily", reason: "Resource discovery", matchIntent: "resource"},
	{priority: 60, provider: "tavily", reason: "AI answer", matchIntent: "factual"},
	{priority: 50, provider: "tavily", reason: "Research", matchMode: "research"},
	{priority: 40, provider: "firecrawl", reason: "GitHub document fetch", firecrawlCategories: []string{"developer"}, matchMode: "github"},
	{priority: 10, provider: "tavily", reason: "Default web search", matchSources: []string{"web"}},
}

func matchesAny(patterns []*regexp.Regexp, query string) bool {
	for _, pattern := range patterns {
		if pattern.MatchString(query) {
			return true
		}
	}
	return false
}

// resolveIntent detects the query intent using mode overrides, source
// overrides, and keyword patterns in the reference order.
func resolveIntent(query, mode, intent string, sources []string) string {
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
	if len(sources) == 1 && sources[0] == "x" {
		return "status"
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
func resolveStrategy(mode, intent, strategy string, sources []string) string {
	if strategy == "maximum" {
		strategy = "max"
	}
	if strategy != "auto" {
		return strategy
	}
	if containsString(sources, "web") && containsString(sources, "x") {
		return "balanced"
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
func firecrawlCategories(mode, intent string) []string {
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

// resolveTavilyTopic picks the Tavily topic: explicit news wins, then finance
// keyword detection, then general.
func resolveTavilyTopic(decision routeDecision, query string) string {
	if decision.TavilyTopic == "news" {
		return "news"
	}
	if decision.TavilyTopic == "finance" {
		return "finance"
	}
	if isFinanceQuery(query) {
		return "finance"
	}
	if decision.TavilyTopic != "" {
		return decision.TavilyTopic
	}
	return "general"
}

func explicitTavilyTopic(providerName, mode, intent string) string {
	if providerName == "tavily" && (mode == "news" || intent == "news" || intent == "status") {
		return "news"
	}
	return "general"
}

func containsString(list []string, target string) bool {
	for _, item := range list {
		if item == target {
			return true
		}
	}
	return false
}

func sourcesOverlap(a, b []string) bool {
	for _, item := range a {
		if containsString(b, item) {
			return true
		}
	}
	return false
}

func (a *Aggregator) resolveExplicitProvider(p searchParams, intent string, sources []string) (routeDecision, error) {
	raw := p.provider
	providerName := raw
	if raw == "social" {
		providerName = "xai"
	}
	if !a.canServe(providerName) {
		return routeDecision{}, &UnknownProviderError{Name: providerName}
	}

	decision := routeDecision{
		Provider:    providerName,
		Reason:      "Explicitly specified " + providerName,
		TavilyTopic: explicitTavilyTopic(providerName, p.mode, intent),
		Sources:     sources,
	}
	if raw == "social" {
		decision.Reason += " (social alias)"
	}
	if providerName == "firecrawl" {
		decision.FirecrawlCategories = firecrawlCategories(p.mode, intent)
	}
	return decision, nil
}

func (a *Aggregator) resolveContentProvider(mode, intent string, sources []string) (routeDecision, bool) {
	if !a.canServe("firecrawl") && a.canServe("exa") {
		return routeDecision{
			Provider: "exa",
			Reason:   "Firecrawl not configured, content query falls back to Exa",
			Sources:  sources,
		}, true
	}
	if !a.canServe("firecrawl") && a.canServe("epochal") {
		return routeDecision{
			Provider: "epochal",
			Reason:   "Firecrawl not configured, content query falls back to Epochal",
			Sources:  sources,
		}, true
	}
	if a.canServe("firecrawl") {
		return routeDecision{
			Provider:            "firecrawl",
			Reason:              "Request needs content, prefer Firecrawl search + scrape",
			FirecrawlCategories: firecrawlCategories(mode, intent),
			Sources:             sources,
		}, true
	}
	return routeDecision{}, false
}

func (a *Aggregator) routeTableMatch(mode, intent string, sources []string) (routeDecision, bool) {
	for _, rule := range routeTable {
		if rule.matchMode != "" && mode != rule.matchMode {
			continue
		}
		if rule.matchIntent != "" && intent != rule.matchIntent {
			continue
		}
		if len(rule.matchSources) > 0 && !sourcesOverlap(rule.matchSources, sources) {
			continue
		}
		if !a.canServe(rule.provider) || !a.health.Healthy(rule.provider) {
			continue
		}
		decisionSources := rule.sources
		if len(decisionSources) == 0 {
			decisionSources = sources
		}
		return routeDecision{
			Provider:            rule.provider,
			Reason:              rule.reason,
			TavilyTopic:         rule.tavilyTopic,
			FirecrawlCategories: rule.firecrawlCategories,
			Sources:             decisionSources,
		}, true
	}
	return routeDecision{}, false
}

func (a *Aggregator) providerOrderNames() []string {
	names := make([]string, 0, len(a.providers))
	seen := make(map[string]struct{}, len(a.providers))
	for _, p := range a.providers {
		if !supportsSearch(p) {
			continue
		}
		name := strings.ToLower(strings.TrimSpace(p.Name()))
		if name == "" {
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

func (a *Aggregator) orderNames(names []string) []string {
	if len(a.priority) == 0 || len(names) < 2 {
		return names
	}
	pos := make(map[string]int, len(a.providers))
	for i, p := range a.providers {
		pos[strings.ToLower(strings.TrimSpace(p.Name()))] = i
	}
	ordered := append([]string(nil), names...)
	slices.SortStableFunc(ordered, func(x, y string) int {
		px, okx := pos[strings.ToLower(strings.TrimSpace(x))]
		py, oky := pos[strings.ToLower(strings.TrimSpace(y))]
		switch {
		case okx && oky:
			return px - py
		case okx:
			return -1
		case oky:
			return 1
		default:
			return 0
		}
	})
	return ordered
}

func (a *Aggregator) preferredWebProvider() string {
	if len(a.priority) > 0 {
		for _, p := range a.providers {
			name := strings.ToLower(strings.TrimSpace(p.Name()))
			if name == "" || name == "xai" || !supportsSearch(p) {
				continue
			}
			if a.health.Healthy(name) {
				return name
			}
		}
	}
	if a.canServe("tavily") {
		return "tavily"
	}
	for _, p := range a.providers {
		name := strings.ToLower(strings.TrimSpace(p.Name()))
		if name != "" && name != "xai" && supportsSearch(p) {
			return name
		}
	}
	return "tavily"
}

func (a *Aggregator) priorityRouteDecision(p searchParams, strategy, intent string, sources []string) (routeDecision, bool) {
	if len(a.priority) == 0 || strategy == "verify" {
		return routeDecision{}, false
	}
	name := ""
	for _, candidate := range a.providerOrderNames() {
		if a.canServe(candidate) && a.health.Healthy(candidate) {
			name = candidate
			break
		}
	}
	if name == "" {
		return routeDecision{}, false
	}
	decision := routeDecision{
		Provider: name,
		Reason:   "Benchmark priority provider",
		Sources:  sources,
	}
	switch name {
	case "tavily":
		decision.TavilyTopic = explicitTavilyTopic(name, p.mode, intent)
		if isFinanceQuery(p.query) && decision.TavilyTopic == "general" {
			decision.TavilyTopic = "finance"
		}
	case "firecrawl":
		decision.FirecrawlCategories = firecrawlCategories(p.mode, intent)
	}
	return decision, true
}

func (a *Aggregator) routeFallback(mode, intent string, sources []string) routeDecision {
	candidates := []string{"tavily", "exa", "epochal", "firecrawl", "parallel", "perplexity", "brave", "you", "xai"}
	if len(a.priority) > 0 {
		candidates = a.providerOrderNames()
	}
	for _, name := range candidates {
		if a.canServe(name) && a.health.Healthy(name) {
			return routeDecision{
				Provider: name,
				Reason:   "Fallback — selected available provider",
				Sources:  sources,
			}
		}
	}

	bestProvider := ""
	bestScore := -1.0
	for _, name := range candidates {
		if !a.canServe(name) {
			continue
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
			Sources:  sources,
		}
	}
	return routeDecision{
		Provider: "",
		Reason:   "No provider available — all candidates failed",
		Sources:  sources,
	}
}

func (a *Aggregator) routeSearch(p searchParams) (routeResult, error) {
	sources := p.sources
	intent := resolveIntent(p.query, p.mode, p.intent, sources)
	strategy := resolveStrategy(p.mode, intent, p.strategy, sources)
	if strategy == "max" {
		return routeResult{
			decision: routeDecision{
				Provider: "max",
				Reason:   "Maximum: all providers + corroboration + content scrape",
				Sources:  sources,
			},
			intent:         intent,
			strategy:       "max",
			includeContent: true,
		}, nil
	}
	wantsContent := strategy == "deep" || p.includeContent

	if p.provider != "auto" {
		decision, err := a.resolveExplicitProvider(p, intent, sources)
		if err != nil {
			return routeResult{}, err
		}
		return routeResult{decision: decision, intent: intent, strategy: strategy}, nil
	}

	if containsString(sources, "web") && containsString(sources, "x") {
		return routeResult{
			decision: routeDecision{Provider: "hybrid", Reason: "Request both web and X results", Sources: sources},
			intent:   intent,
			strategy: strategy,
		}, nil
	}

	if p.mode == "social" || containsString(sources, "x") {
		return routeResult{
			decision: routeDecision{Provider: "xai", Reason: "Social sentiment / X search better suited for xAI", Sources: []string{"x"}},
			intent:   intent,
			strategy: strategy,
		}, nil
	}

	if len(p.allowedXHandles) > 0 || len(p.excludedXHandles) > 0 {
		return routeResult{
			decision: routeDecision{Provider: "xai", Reason: "X handle filter conditions detected", Sources: []string{"x"}},
			intent:   intent,
			strategy: strategy,
		}, nil
	}

	if wantsContent {
		if decision, ok := a.resolveContentProvider(p.mode, intent, sources); ok {
			return routeResult{decision: decision, intent: intent, strategy: strategy, includeContent: true}, nil
		}
	}

	if decision, ok := a.priorityRouteDecision(p, strategy, intent, sources); ok {
		return routeResult{decision: decision, intent: intent, strategy: strategy}, nil
	}

	if decision, ok := a.routeTableMatch(p.mode, intent, sources); ok {
		return routeResult{decision: decision, intent: intent, strategy: strategy}, nil
	}

	return routeResult{decision: a.routeFallback(p.mode, intent, sources), intent: intent, strategy: strategy}, nil
}

// webBlendCandidates returns the ordered web-search providers for a blended
// strategy. With an explicit benchmark priority list the list follows priority
// order (and health); for deep runs the resolved content decision provider is
// retained when it is outside the top priority pair. Without a priority list
// the historical Tavily/Firecrawl/Exa blend is preserved.
func (a *Aggregator) webBlendCandidates(strategy, intent, decision string) []string {
	if len(a.priority) == 0 {
		legacy := getLegacyBlendProviders(strategy, intent, a.canServe)
		filtered := make([]string, 0, len(legacy))
		for _, name := range legacy {
			if a.canServe(name) {
				filtered = append(filtered, name)
			}
		}
		return a.orderNames(filtered)
	}
	names := make([]string, 0, 3)
	for _, name := range a.providerOrderNames() {
		if name == "" || name == "xai" || !a.canServe(name) || !a.health.Healthy(name) {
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
	if strategy == "deep" && decision != "" && decision != "hybrid" && a.canServe(decision) && decision != "xai" && a.health.Healthy(decision) && len(names) > 0 {
		hasDecision := false
		for _, name := range names[:min(limit, len(names))] {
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

func (a *Aggregator) shouldBlendWebProviders(requestedProvider, decisionProvider string, sources []string, strategy, intent string) bool {
	if requestedProvider != "auto" || containsString(sources, "x") {
		return false
	}
	names := a.webBlendCandidates(strategy, intent, decisionProvider)
	if len(names) < 2 {
		return false
	}
	switch strategy {
	case "verify", "deep":
		return true
	case "balanced":
		for _, name := range names {
			if name == decisionProvider {
				return true
			}
		}
		return false
	default:
		return false
	}
}

// getLegacyBlendProviders returns the ordered provider list for an aggregator
// with no explicit priority list.
func getLegacyBlendProviders(strategy, intent string, canServe func(string) bool) []string {
	switch strategy {
	case "verify":
		providers := []string{"tavily", "firecrawl"}
		if canServe("exa") {
			providers = append(providers, "exa")
		}
		return providers
	case "deep":
		if (intent == "exploratory" || intent == "comparison") && canServe("exa") {
			return []string{"tavily", "exa"}
		}
		return []string{"tavily", "firecrawl"}
	default:
		return []string{"tavily", "firecrawl"}
	}
}

func buildSearchQuery(
	p searchParams,
	intent, strategy, mode string,
	decision routeDecision,
	maxResults int,
	includeAnswer, includeContent bool,
) provider.SearchQuery {
	sources := decision.Sources
	if len(sources) == 0 {
		sources = p.sources
	}
	topic := resolveTavilyTopic(decision, p.query)
	categories := firecrawlCategories(mode, intent)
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
		Sources:             sources,
		IncludeDomains:      p.includeDomains,
		ExcludeDomains:      p.excludeDomains,
		AllowedXHandles:     p.allowedXHandles,
		ExcludedXHandles:    p.excludedXHandles,
		FromDate:            p.fromDate,
		ToDate:              p.toDate,
		TimeRange:           p.timeRange,
		Country:             p.country,
		ExactMatch:          p.exactMatch,
		SearchDepth:         p.searchDepth,
		ForceFresh:          p.forceFresh,
		IncludeContent:      includeContent,
		IncludeAnswer:       includeAnswer,
		TavilyTopic:         topic,
		FirecrawlCategories: categories,
		FirecrawlSources:    firecrawlSources,
	}
}

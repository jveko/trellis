package search

import (
	"context"
	"slices"
	"strings"

	"github.com/jveko/trellis/internal/provider"
)

// ProviderExplanation describes one configured provider's routing inputs and
// capabilities without executing a search.
type ProviderExplanation struct {
	Name         string  `json:"name"`
	Search       bool    `json:"search"`
	Extract      bool    `json:"extract"`
	Healthy      bool    `json:"healthy"`
	HealthScore  float64 `json:"health_score"`
	CircuitState string  `json:"circuit_state,omitempty"`
	CostPerCall  float64 `json:"cost_per_call"`
	Weight       float64 `json:"weight"`
	Eligible     bool    `json:"eligible"`
}

// RouteExplanation is the non-executing routing decision for one request.
type RouteExplanation struct {
	Query          string                `json:"query"`
	Intent         string                `json:"intent"`
	Strategy       string                `json:"strategy"`
	Provider       string                `json:"provider"`
	Reason         string                `json:"reason"`
	Sources        []string              `json:"sources,omitempty"`
	IncludeContent bool                  `json:"include_content"`
	BlendProviders []string              `json:"blend_providers,omitempty"`
	FallbackChain  []string              `json:"fallback_chain,omitempty"`
	Providers      []ProviderExplanation `json:"providers"`
}

// Explain resolves routing for req without executing providers or touching the
// cache. ctx is only checked for early cancellation.
func (a *Aggregator) Explain(ctx context.Context, req Request) (*RouteExplanation, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	query := strings.TrimSpace(req.Query)
	if query == "" {
		return nil, ErrEmptyQuery
	}
	if len(a.providers) == 0 {
		return nil, ErrNoProviders
	}
	p := normalizeParams(req, query)
	intent := resolveIntent(p.query, p.mode, p.intent, p.sources)
	strategy := resolveStrategy(p.mode, intent, p.strategy, p.sources)
	sources := append([]string(nil), p.sources...)
	slices.Sort(sources)

	if p.strategy == "max" {
		_, names, err := a.maxSelection(p, intent)
		if err != nil {
			return nil, err
		}
		return &RouteExplanation{
			Query:          p.query,
			Intent:         intent,
			Strategy:       "max",
			Provider:       "max",
			Reason:         "Maximum: all providers + corroboration + content scrape",
			Sources:        sources,
			IncludeContent: true,
			BlendProviders: names,
			Providers:      a.providerExplanations(nameSet(names)),
		}, nil
	}

	if len(p.providers) > 0 {
		_, names, err := a.selectExplicitProviders(p.providers)
		if err != nil {
			return nil, err
		}
		if len(names) == 0 {
			return nil, ErrNoProviders
		}
		return &RouteExplanation{
			Query:          p.query,
			Intent:         intent,
			Strategy:       strategy,
			Provider:       "blended(" + strings.Join(names, "+") + ")",
			Reason:         "Explicit providers",
			Sources:        sources,
			IncludeContent: p.includeContent,
			BlendProviders: names,
			Providers:      a.providerExplanations(nameSet(names)),
		}, nil
	}

	route, err := a.routeSearch(p)
	if err != nil {
		return nil, err
	}
	explanation := &RouteExplanation{
		Query:          p.query,
		Intent:         route.intent,
		Strategy:       route.strategy,
		Provider:       route.decision.Provider,
		Reason:         route.decision.Reason,
		Sources:        sources,
		IncludeContent: route.includeContent || p.includeContent,
	}
	if route.decision.Provider == "" {
		explanation.Providers = a.providerExplanations(nil)
		return explanation, nil
	}
	if route.decision.Provider == "hybrid" {
		explanation.Provider = "hybrid"
		explanation.Reason = route.decision.Reason
		explanation.Providers = a.providerExplanations(nil)
		return explanation, nil
	}

	decisionSources := route.decision.Sources
	if len(decisionSources) == 0 {
		decisionSources = p.sources
	}
	if a.shouldBlendWebProviders(p.provider, route.decision.Provider, decisionSources, route.strategy, route.intent) {
		names := a.webBlendCandidates(route.strategy, route.intent, route.decision.Provider)
		label := strings.Join(names, "+")
		explanation.BlendProviders = names
		switch route.strategy {
		case "verify":
			explanation.Reason = "Verify " + label + " — corroboration counts attached"
		case "deep":
			explanation.Reason = "Deep " + label + " + content scrape"
		default:
			explanation.Reason = "Blended " + label
		}
		explanation.Providers = a.providerExplanations(nil)
		return explanation, nil
	}

	chain := a.fallbackChain(route.decision.Provider)
	filtered := make([]string, 0, len(chain))
	for _, name := range chain {
		if a.canServe(name) {
			filtered = append(filtered, name)
		}
	}
	explanation.FallbackChain = filtered
	explanation.Providers = a.providerExplanations(nil)
	return explanation, nil
}

func nameSet(names []string) map[string]struct{} {
	set := make(map[string]struct{}, len(names))
	for _, name := range names {
		set[strings.ToLower(strings.TrimSpace(name))] = struct{}{}
	}
	return set
}

// providerExplanations builds one entry per configured provider. When selected
// is non-nil, eligibility is restricted to those selected provider names.
func (a *Aggregator) providerExplanations(selected map[string]struct{}) []ProviderExplanation {
	entries := make([]ProviderExplanation, 0, len(a.providers))
	for _, prov := range a.providers {
		name := strings.TrimSpace(prov.Name())
		key := strings.ToLower(name)
		searchCap := supportsSearch(prov)
		extractCap := false
		circuitState := "closed"
		if status, ok := prov.(provider.StatusProvider); ok {
			caps := status.Capabilities()
			searchCap = caps.Has(provider.CapSearch)
			extractCap = caps.Has(provider.CapExtract)
			if state := status.CircuitState(); state != "" {
				circuitState = state
			}
		}
		eligible := searchCap
		if selected != nil {
			_, ok := selected[key]
			eligible = searchCap && ok
		}
		entries = append(entries, ProviderExplanation{
			Name:         name,
			Search:       searchCap,
			Extract:      extractCap,
			Healthy:      a.health.Healthy(key),
			HealthScore:  a.health.Score(key),
			CircuitState: circuitState,
			CostPerCall:  a.providerCost(key),
			Weight:       a.providerWeight(key),
			Eligible:     eligible,
		})
	}
	return entries
}

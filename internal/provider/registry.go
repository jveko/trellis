package provider

import "strings"

// ProviderInfo describes one supported provider adapter. The registry is the
// single source for provider names, capabilities, env prefixes, and default
// ordering; config validation, MCP schemas, health, and the eval harness derive
// their provider lists from it.
type ProviderInfo struct {
	Name        string
	Env         string
	Keyless     bool
	Search      bool
	Extract     bool
	Map         bool
	SearchRank  int
	ExtractRank int
	SearchCaps  SearchCaps
	ExtractCaps ExtractCaps
	MapCaps     MapCaps
}

// registry is ordered by default search priority where SearchRank is set.
var registry = []ProviderInfo{
	{
		Name: "epochal", Env: "EPOCHAL", Search: true, Extract: true, SearchRank: 1, ExtractRank: 5,
		SearchCaps:  SearchCaps{TimeRange: true, Content: true, Domains: true},
		ExtractCaps: ExtractCaps{Formats: []ExtractFormat{FormatMarkdown}, ForceFresh: true},
	},
	{
		Name: "exa", Env: "EXA", Search: true, Extract: true, SearchRank: 2, ExtractRank: 4,
		SearchCaps:  SearchCaps{TimeRange: true, ForceFresh: true, Answer: true, Content: true, Domains: true},
		ExtractCaps: ExtractCaps{Formats: []ExtractFormat{FormatMarkdown, FormatText}, ForceFresh: true},
	},
	{
		Name: "firecrawl", Env: "FIRECRAWL", Search: true, Extract: true, Map: true, SearchRank: 3, ExtractRank: 1,
		SearchCaps:  SearchCaps{TimeRange: true, ForceFresh: true, Content: true, Domains: true},
		ExtractCaps: ExtractCaps{Formats: []ExtractFormat{FormatMarkdown, FormatJSON}, Schema: true, Prompt: true, FullPage: true, ForceFresh: true},
		MapCaps:     MapCaps{Subdomains: true, Query: true, ForceFresh: true},
	},
	{
		Name: "parallel", Env: "PARALLEL", Search: true, Extract: true, SearchRank: 4, ExtractRank: 2,
		SearchCaps:  SearchCaps{ForceFresh: true, Content: true, Domains: true},
		ExtractCaps: ExtractCaps{Formats: []ExtractFormat{FormatMarkdown}, ForceFresh: true},
	},
	{
		Name: "tavily", Env: "TAVILY", Search: true, Extract: true, Map: true, SearchRank: 5, ExtractRank: 6,
		SearchCaps:  SearchCaps{TimeRange: true, ForceFresh: true, Answer: true, Content: true, Domains: true, ExactMatch: true},
		ExtractCaps: ExtractCaps{Formats: []ExtractFormat{FormatMarkdown, FormatText}, Depth: true},
		MapCaps:     MapCaps{Query: true},
	},
	{
		Name: "you", Env: "YOU", Search: true, Extract: true, SearchRank: 6, ExtractRank: 3,
		SearchCaps:  SearchCaps{TimeRange: true, ForceFresh: true, Content: true, Domains: true, ExactMatch: true},
		ExtractCaps: ExtractCaps{Formats: []ExtractFormat{FormatMarkdown, FormatHTML}, ForceFresh: true},
	},
	{
		Name: "arxiv", Env: "ARXIV", Keyless: true, Search: true, SearchRank: 7,
		SearchCaps: SearchCaps{TimeRange: true},
	},
	{
		Name: "jina", Env: "JINA", Keyless: true, Extract: true, ExtractRank: 7,
		ExtractCaps: ExtractCaps{Formats: []ExtractFormat{FormatMarkdown, FormatHTML, FormatText}, ForceFresh: true},
	},
	{
		Name: "native", Env: "", Keyless: true, Extract: true,
		ExtractCaps: ExtractCaps{Formats: []ExtractFormat{FormatText}},
	},
}

// removedProviders lists adapters removed in the lineup slim-down. Provider
// environment variables naming them are ignored silently; priority lists that
// still name them skip the entry with a startup warning.
var removedProviders = map[string]struct{}{
	"apify":            {},
	"brave":            {},
	"brightdata":       {},
	"kagi":             {},
	"linkup":           {},
	"newapi":           {},
	"nimble":           {},
	"perplexity":       {},
	"pubmed":           {},
	"searxng":          {},
	"semantic_scholar": {},
	"serper":           {},
	"serpapi":          {},
	"xai":              {},
}

// cloneProviderInfo returns a copy safe for callers to mutate, including the
// Formats slice nested in ExtractCaps.
func cloneProviderInfo(info ProviderInfo) ProviderInfo {
	if info.ExtractCaps.Formats != nil {
		info.ExtractCaps.Formats = append([]ExtractFormat(nil), info.ExtractCaps.Formats...)
	}
	return info
}

// Registry returns a copy of the supported provider metadata in default order.
func Registry() []ProviderInfo {
	out := make([]ProviderInfo, len(registry))
	for i, info := range registry {
		out[i] = cloneProviderInfo(info)
	}
	return out
}

// ProviderInfoByName looks up a supported provider by name.
func ProviderInfoByName(name string) (ProviderInfo, bool) {
	name = strings.ToLower(strings.TrimSpace(name))
	for _, info := range registry {
		if info.Name == name {
			return cloneProviderInfo(info), true
		}
	}
	return ProviderInfo{}, false
}

// Known reports whether name is a supported provider.
func Known(name string) bool {
	_, ok := ProviderInfoByName(name)
	return ok
}

// IsRemoved reports whether name belonged to a provider removed in the
// lineup slim-down.
func IsRemoved(name string) bool {
	_, ok := removedProviders[strings.ToLower(strings.TrimSpace(name))]
	return ok
}

// SearchPriority returns search-capable provider names in default priority
// order.
func SearchPriority() []string {
	names := make([]string, 0, len(registry))
	for rank := 1; rank <= len(registry); rank++ {
		for _, info := range registry {
			if info.Search && info.SearchRank == rank {
				names = append(names, info.Name)
			}
		}
	}
	return names
}

// ExtractPriority returns extract-capable provider names in default fallback
// order after the built-in native extractor.
func ExtractPriority() []string {
	names := make([]string, 0, len(registry))
	for rank := 1; rank <= len(registry); rank++ {
		for _, info := range registry {
			if info.Extract && info.Name != "native" && info.ExtractRank == rank {
				names = append(names, info.Name)
			}
		}
	}
	return names
}

// MapProviders returns map-capable provider names in default order.
func MapProviders() []string {
	names := make([]string, 0, 2)
	for _, info := range registry {
		if info.Map {
			names = append(names, info.Name)
		}
	}
	return names
}

// KeyedProviders returns provider names that accept API keys, including
// keyless-capable providers such as jina that also support keys.
func KeyedProviders() []string {
	names := make([]string, 0, len(registry))
	for _, info := range registry {
		if info.Env != "" && info.Name != "arxiv" {
			names = append(names, info.Name)
		}
	}
	return names
}

// SearchEnvVars returns the env vars that enable a search provider, for
// no-provider configuration hints.
func SearchEnvVars() []string {
	names := make([]string, 0, len(registry))
	for _, info := range registry {
		if !info.Search {
			continue
		}
		if info.Name == "arxiv" {
			names = append(names, "TRELLIS_ARXIV_ENABLED")
			continue
		}
		if info.Env != "" {
			names = append(names, "TRELLIS_"+info.Env+"_API_KEY")
		}
	}
	return names
}

package mcp

import (
	"fmt"
	"reflect"

	"github.com/google/jsonschema-go/jsonschema"

	"github.com/jveko/trellis/internal/extract"
)

var (
	searchModeValues     = []string{"auto", "web", "news", "social", "docs", "research", "github", "pdf"}
	searchIntentValues   = []string{"auto", "factual", "status", "comparison", "tutorial", "exploratory", "news", "resource"}
	searchStrategyValues = []string{"auto", "fast", "balanced", "verify", "deep", "max"}
	searchProviderValues = []string{"auto", "tavily", "firecrawl", "exa", "epochal", "xai", "brave", "parallel", "perplexity", "you", "linkup", "kagi", "serper", "serpapi", "searxng", "arxiv", "semantic_scholar", "pubmed", "social"}
	sourceValues         = []string{"web", "x"}
	timeRangeValues      = []string{"day", "week", "month", "year"}
	searchDepthValues    = []string{"basic", "advanced", "fast", "ultra-fast", "auto", "lite", "deep", "deep-lite", "deep-reasoning", "instant"}
	responseFormatValues = []string{"auto", "concise", "full"}
	extractProviderVals  = []string{"auto", "native", "firecrawl", "parallel", "you", "exa", "epochal", "tavily", "perplexity", "linkup", "kagi", "jina", "nimble", "brightdata", "apify"}
	mapProviderVals      = []string{"auto", "firecrawl", "tavily"}
	mapProviderItemVals  = []string{"firecrawl", "tavily"}
	researchStrategyVals = []string{"auto", "fast", "balanced", "verify", "deep"}
)

func schemaFor[T any]() *jsonschema.Schema {
	schema, err := jsonschema.ForType(reflect.TypeFor[T](), &jsonschema.ForOptions{})
	if err != nil {
		panic(fmt.Sprintf("mcp: build input schema for %T: %v", *new(T), err))
	}
	return schema
}

func setEnum(schema *jsonschema.Schema, field string, values []string) {
	prop, ok := schema.Properties[field]
	if !ok {
		panic(fmt.Sprintf("mcp: input schema missing property %q", field))
	}
	prop.Enum = stringEnum(values)
}

func setItemEnum(schema *jsonschema.Schema, field string, values []string) {
	prop, ok := schema.Properties[field]
	if !ok {
		panic(fmt.Sprintf("mcp: input schema missing property %q", field))
	}
	if prop.Items == nil {
		panic(fmt.Sprintf("mcp: input schema property %q has no items schema", field))
	}
	prop.Items.Enum = stringEnum(values)
}

func stringEnum(values []string) []any {
	enum := make([]any, len(values))
	for i, v := range values {
		enum[i] = v
	}
	return enum
}

func buildSearchInputSchema() *jsonschema.Schema {
	schema := schemaFor[searchInput]()
	setEnum(schema, "mode", searchModeValues)
	setEnum(schema, "intent", searchIntentValues)
	setEnum(schema, "strategy", searchStrategyValues)
	setEnum(schema, "provider", searchProviderValues)
	setItemEnum(schema, "sources", sourceValues)
	setEnum(schema, "time_range", timeRangeValues)
	setEnum(schema, "search_depth", searchDepthValues)
	setEnum(schema, "response_format", responseFormatValues)
	return schema
}

func buildExtractInputSchema() *jsonschema.Schema {
	schema := schemaFor[extractURLInput]()
	setEnum(schema, "provider", extractProviderVals)
	return schema
}

// buildExtractOutputSchema derives the extract.Response schema but allows the
// provider JSON field to hold any raw JSON value (object, array, or scalar).
func buildExtractOutputSchema() *jsonschema.Schema {
	schema := schemaFor[extract.Response]()
	results, ok := schema.Properties["results"]
	if !ok || results.Items == nil || results.Items.Properties == nil {
		return schema
	}
	if _, ok := results.Items.Properties["json"]; ok {
		results.Items.Properties["json"] = &jsonschema.Schema{}
	}
	return schema
}

func buildMapInputSchema() *jsonschema.Schema {
	schema := schemaFor[mapInput]()
	setEnum(schema, "provider", mapProviderVals)
	setItemEnum(schema, "providers", mapProviderItemVals)
	return schema
}

func buildResearchInputSchema() *jsonschema.Schema {
	schema := schemaFor[researchInput]()
	setEnum(schema, "mode", searchModeValues)
	setEnum(schema, "intent", searchIntentValues)
	setEnum(schema, "strategy", researchStrategyVals)
	return schema
}

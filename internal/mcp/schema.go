package mcp

import (
	"fmt"
	"reflect"

	"github.com/google/jsonschema-go/jsonschema"

	"github.com/jveko/trellis/internal/extract"
	"github.com/jveko/trellis/internal/provider"
	"github.com/jveko/trellis/internal/research"
	"github.com/jveko/trellis/internal/search"
)

var (
	searchModeValues     = []string{"auto", "web", "news", "docs", "research", "github", "pdf"}
	searchIntentValues   = []string{"auto", "factual", "status", "comparison", "tutorial", "exploratory", "news", "resource"}
	searchStrategyValues = []string{"auto", "fast", "balanced", "verify", "deep", "max"}
	timeRangeValues      = []string{"day", "week", "month", "year"}
	searchDepthValues    = []string{"basic", "advanced", "fast", "ultra-fast", "auto", "lite", "deep", "deep-lite", "deep-reasoning", "instant"}
	responseFormatValues = []string{"auto", "concise", "full"}
	researchStrategyVals = []string{"auto", "fast", "balanced", "verify", "deep"}
	extractionDepthVals  = []string{"auto", "basic", "advanced", "deep"}
	datePattern          = `^[0-9]{4}-[0-9]{2}-[0-9]{2}$`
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

func setBounds(schema *jsonschema.Schema, field string, minimum, maximum *int) {
	prop, ok := schema.Properties[field]
	if !ok {
		panic(fmt.Sprintf("mcp: input schema missing property %q", field))
	}
	if minimum != nil {
		v := float64(*minimum)
		prop.Minimum = &v
	}
	if maximum != nil {
		v := float64(*maximum)
		prop.Maximum = &v
	}
}

func setBoundsRange(schema *jsonschema.Schema, field string, minimum, maximum int) {
	setBounds(schema, field, &minimum, &maximum)
}

func setMaxItems(schema *jsonschema.Schema, field string, maximum int) {
	prop, ok := schema.Properties[field]
	if !ok {
		panic(fmt.Sprintf("mcp: input schema missing property %q", field))
	}
	prop.MaxItems = &maximum
}

func setPattern(schema *jsonschema.Schema, field, pattern string) {
	prop, ok := schema.Properties[field]
	if !ok {
		panic(fmt.Sprintf("mcp: input schema missing property %q", field))
	}
	prop.Pattern = pattern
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

func searchProviderValues() []string {
	return append([]string{"auto"}, provider.SearchPriority()...)
}

func extractProviderValues() []string {
	return append(append([]string{"auto"}, provider.ExtractPriority()...), "native")
}

func extractProviderChainValues() []string {
	return append(provider.ExtractPriority(), "native")
}

func mapProviderValues() []string {
	return append([]string{"auto"}, provider.MapProviders()...)
}

func buildSearchInputSchema() *jsonschema.Schema {
	schema := schemaFor[searchInput]()
	setEnum(schema, "mode", searchModeValues)
	setEnum(schema, "intent", searchIntentValues)
	setEnum(schema, "strategy", searchStrategyValues)
	setEnum(schema, "provider", searchProviderValues())
	setItemEnum(schema, "providers", provider.SearchPriority())
	setEnum(schema, "time_range", timeRangeValues)
	setEnum(schema, "search_depth", searchDepthValues)
	setEnum(schema, "response_format", responseFormatValues)
	setBoundsRange(schema, "max_results", 1, search.MaxResultsLimit)
	setPattern(schema, "from_date", datePattern)
	setPattern(schema, "to_date", datePattern)
	return schema
}

// withToolErrorOutputSchema advertises both the successful structured output
// and the typed tool error payload so isError responses still conform to the
// published output schema.
func withToolErrorOutputSchema(success *jsonschema.Schema) *jsonschema.Schema {
	return &jsonschema.Schema{
		AnyOf: []*jsonschema.Schema{
			success,
			schemaFor[toolErrorPayload](),
		},
	}
}

func buildExtractInputSchema() *jsonschema.Schema {
	schema := schemaFor[extractURLInput]()
	setEnum(schema, "provider", extractProviderValues())
	setItemEnum(schema, "providers", extractProviderChainValues())
	setEnum(schema, "extraction_depth", extractionDepthVals)
	setMaxItems(schema, "urls", extract.MaxURLs)
	setBoundsRange(schema, "max_chars", 1, extract.MaxCharsLimit)
	setBoundsRange(schema, "max_total_chars", 1, extract.MaxTotalCharsLimit)
	return schema
}

func buildSearchOutputSchema() *jsonschema.Schema {
	return withToolErrorOutputSchema(schemaFor[search.Response]())
}

// buildExtractOutputSchema derives the extract.Response schema but allows the
// provider JSON field to hold any raw JSON value (object, array, or scalar).
func buildExtractOutputSchema() *jsonschema.Schema {
	schema := schemaFor[extract.Response]()
	results, ok := schema.Properties["results"]
	if ok && results.Items != nil && results.Items.Properties != nil {
		if _, ok := results.Items.Properties["json"]; ok {
			results.Items.Properties["json"] = &jsonschema.Schema{}
		}
	}
	return withToolErrorOutputSchema(schema)
}

func buildMapOutputSchema() *jsonschema.Schema {
	return withToolErrorOutputSchema(schemaFor[extract.MapResponse]())
}

func buildResearchOutputSchema() *jsonschema.Schema {
	return withToolErrorOutputSchema(schemaFor[research.Response]())
}

func buildHealthOutputSchema() *jsonschema.Schema {
	return withToolErrorOutputSchema(schemaFor[HealthResult]())
}

func buildMapInputSchema() *jsonschema.Schema {
	schema := schemaFor[mapInput]()
	setEnum(schema, "provider", mapProviderValues())
	setItemEnum(schema, "providers", provider.MapProviders())
	setBoundsRange(schema, "max_results", 1, 100)
	return schema
}

func buildResearchInputSchema() *jsonschema.Schema {
	schema := schemaFor[researchInput]()
	setEnum(schema, "mode", searchModeValues)
	setEnum(schema, "intent", searchIntentValues)
	setEnum(schema, "strategy", researchStrategyVals)
	setBoundsRange(schema, "web_max_results", 1, 20)
	setBoundsRange(schema, "scrape_top_n", 1, 10)
	setBoundsRange(schema, "page_size", 1, 10)
	setPattern(schema, "from_date", datePattern)
	setPattern(schema, "to_date", datePattern)
	return schema
}

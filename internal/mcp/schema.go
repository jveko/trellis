package mcp

import (
	"encoding/json"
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
	if len(values) == 0 {
		prop.Enum = nil
		return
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

func setPattern(schema *jsonschema.Schema, field, pattern string) {
	prop, ok := schema.Properties[field]
	if !ok {
		panic(fmt.Sprintf("mcp: input schema missing property %q", field))
	}
	prop.Pattern = pattern
}

func setMinLength(schema *jsonschema.Schema, field string, minimum int) {
	prop, ok := schema.Properties[field]
	if !ok {
		panic(fmt.Sprintf("mcp: input schema missing property %q", field))
	}
	prop.MinLength = &minimum
}

func setBooleanType(schema *jsonschema.Schema, field string) {
	prop, ok := schema.Properties[field]
	if !ok {
		panic(fmt.Sprintf("mcp: input schema missing property %q", field))
	}
	prop.Type = "boolean"
	prop.Types = nil
}

func setDefault(schema *jsonschema.Schema, field, rawJSON string) {
	prop, ok := schema.Properties[field]
	if !ok {
		panic(fmt.Sprintf("mcp: input schema missing property %q", field))
	}
	prop.Default = json.RawMessage(rawJSON)
}

func setExamples(schema *jsonschema.Schema, field string, examples ...any) {
	prop, ok := schema.Properties[field]
	if !ok {
		panic(fmt.Sprintf("mcp: input schema missing property %q", field))
	}
	prop.Examples = examples
}

// setStringOrArray publishes a schema that accepts either one string or an
// array of strings, matching provider.StringList JSON decoding.
func setStringOrArray(schema *jsonschema.Schema, field string, itemEnum []string, maxItems int) {
	prop, ok := schema.Properties[field]
	if !ok {
		panic(fmt.Sprintf("mcp: input schema missing property %q", field))
	}
	str := &jsonschema.Schema{Type: "string"}
	arr := &jsonschema.Schema{Type: "array", Items: &jsonschema.Schema{Type: "string"}}
	if len(itemEnum) > 0 {
		str.Enum = stringEnum(itemEnum)
		arr.Items.Enum = stringEnum(itemEnum)
	}
	if maxItems > 0 {
		arr.MaxItems = &maxItems
	}
	prop.Type = ""
	prop.Types = nil
	prop.Items = nil
	prop.ItemsArray = nil
	prop.Enum = nil
	prop.MaxItems = nil
	prop.AnyOf = []*jsonschema.Schema{str, arr}
}

func setRequireAnyOf(schema *jsonschema.Schema, fields ...string) {
	anyOf := make([]*jsonschema.Schema, len(fields))
	for i, field := range fields {
		anyOf[i] = &jsonschema.Schema{Required: []string{field}}
	}
	schema.AnyOf = anyOf
}

func stringEnum(values []string) []any {
	enum := make([]any, len(values))
	for i, v := range values {
		enum[i] = v
	}
	return enum
}

func providerConfigured(configured func(string) bool, name string) bool {
	if configured == nil {
		return true
	}
	return configured(name)
}

func configuredProviders(names []string, configured func(string) bool) []string {
	out := make([]string, 0, len(names))
	for _, name := range names {
		if providerConfigured(configured, name) {
			out = append(out, name)
		}
	}
	return out
}

func searchProviderValues(configured func(string) bool) []string {
	return append([]string{"auto"}, configuredProviders(provider.SearchPriority(), configured)...)
}

func extractProviderValues(configured func(string) bool) []string {
	return append(append([]string{"auto"}, configuredProviders(provider.ExtractPriority(), configured)...), "native")
}

func extractProviderChainValues(configured func(string) bool) []string {
	return append(configuredProviders(provider.ExtractPriority(), configured), "native")
}

func mapProviderValues(configured func(string) bool) []string {
	return append([]string{"auto"}, configuredProviders(provider.MapProviders(), configured)...)
}

func buildSearchInputSchema(configured func(string) bool) *jsonschema.Schema {
	schema := schemaFor[searchInput]()
	setEnum(schema, "mode", searchModeValues)
	setEnum(schema, "intent", searchIntentValues)
	setEnum(schema, "strategy", searchStrategyValues)
	setEnum(schema, "provider", searchProviderValues(configured))
	setStringOrArray(schema, "providers", configuredProviders(provider.SearchPriority(), configured), 20)
	setEnum(schema, "time_range", timeRangeValues)
	setEnum(schema, "search_depth", searchDepthValues)
	setEnum(schema, "response_format", responseFormatValues)
	setBoundsRange(schema, "max_results", 1, search.MaxResultsLimit)
	setPattern(schema, "from_date", datePattern)
	setPattern(schema, "to_date", datePattern)
	setStringOrArray(schema, "include_domains", nil, 200)
	setStringOrArray(schema, "exclude_domains", nil, 200)
	setMinLength(schema, "query", 1)
	setBooleanType(schema, "include_answer")
	setDefault(schema, "strategy", `"auto"`)
	setDefault(schema, "max_results", `5`)
	setDefault(schema, "response_format", `"auto"`)
	setExamples(schema, "query", "Go 1.27 release notes")
	setExamples(schema, "providers", []string{"exa", "tavily"}, "exa")
	setExamples(schema, "include_domains", []string{"go.dev"}, "go.dev")
	setExamples(schema, "from_date", "2026-01-01")
	setExamples(schema, "to_date", "2026-12-31")
	setExamples(schema, "country", "us")
	setExamples(schema, "search_depth", "advanced")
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

func buildExtractInputSchema(configured func(string) bool) *jsonschema.Schema {
	schema := schemaFor[extractURLInput]()
	setEnum(schema, "provider", extractProviderValues(configured))
	setStringOrArray(schema, "providers", extractProviderChainValues(configured), 20)
	setEnum(schema, "extraction_depth", extractionDepthVals)
	setStringOrArray(schema, "urls", nil, extract.MaxURLs)
	setStringOrArray(schema, "formats", nil, 10)
	setBoundsRange(schema, "max_chars", 1, extract.MaxCharsLimit)
	setBoundsRange(schema, "max_total_chars", 1, extract.MaxTotalCharsLimit)
	setBooleanType(schema, "only_main_content")
	setRequireAnyOf(schema, "url", "urls")
	setDefault(schema, "only_main_content", `true`)
	setDefault(schema, "max_chars", `8000`)
	setExamples(schema, "url", "https://example.com")
	setExamples(schema, "urls", []string{"https://example.com", "https://go.dev/doc/"}, "https://example.com")
	setExamples(schema, "formats", []string{"markdown"}, "markdown")
	setExamples(schema, "extraction_depth", "basic")
	setExamples(schema, "prompt", "Extract the title and publish date")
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

func buildMapInputSchema(configured func(string) bool) *jsonschema.Schema {
	schema := schemaFor[mapInput]()
	setEnum(schema, "provider", mapProviderValues(configured))
	setStringOrArray(schema, "providers", configuredProviders(provider.MapProviders(), configured), 10)
	setBoundsRange(schema, "max_results", 1, 100)
	setMinLength(schema, "url", 1)
	setDefault(schema, "max_results", `25`)
	setExamples(schema, "url", "https://go.dev")
	setExamples(schema, "query", "docs")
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
	setStringOrArray(schema, "include_domains", nil, 200)
	setStringOrArray(schema, "exclude_domains", nil, 200)
	setRequireAnyOf(schema, "query", "cursor")
	setDefault(schema, "web_max_results", `5`)
	setDefault(schema, "scrape_top_n", `1`)
	setExamples(schema, "query", "Go 1.27 release notes")
	setExamples(schema, "include_domains", []string{"go.dev"}, "go.dev")
	setExamples(schema, "from_date", "2026-01-01")
	setExamples(schema, "to_date", "2026-12-31")
	setExamples(schema, "page_size", 2)
	return schema
}

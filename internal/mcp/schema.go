package mcp

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"

	"github.com/google/jsonschema-go/jsonschema"

	"github.com/jveko/trellis/internal/extract"
	"github.com/jveko/trellis/internal/provider"
	"github.com/jveko/trellis/internal/research"
	"github.com/jveko/trellis/internal/search"
)

var (
	searchModeValues     = []string{"auto", "web", "news", "docs", "github", "pdf"}
	researchModeValues   = []string{"auto", "web", "news", "docs", "research", "github", "pdf"}
	searchIntentValues   = []string{"auto", "factual", "status", "comparison", "tutorial", "exploratory", "news", "resource"}
	searchStrategyValues = []string{"auto", "fast", "balanced", "verify"}
	timeRangeValues      = []string{"day", "week", "month", "year"}
	researchStrategyVals = []string{"auto", "balanced", "verify"}
	extractionDepthVals  = []string{"auto", "basic", "advanced", "deep"}
	datePattern          = `^[0-9]{4}-[0-9]{2}-[0-9]{2}$`
)

// stringOrArrayFieldsByTool identifies request fields published as a
// string-or-array anyOf schema so validation errors can use truthful combined
// wording instead of the first branch's string wording.
var stringOrArrayFieldsByTool = map[string]map[string]struct{}{
	"search": {
		"providers":       {},
		"include_domains": {},
		"exclude_domains": {},
	},
	"extract_url": {
		"urls":      {},
		"formats":   {},
		"providers": {},
	},
	"trellis_map": {
		"providers": {},
	},
	"research": {
		"include_domains": {},
		"exclude_domains": {},
	},
}

func isStringOrArrayField(tool, field string) bool {
	fields, ok := stringOrArrayFieldsByTool[tool]
	if !ok || field == "" {
		return false
	}
	_, ok = fields[field]
	return ok
}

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

func setMinItems(schema *jsonschema.Schema, field string, minimum int) {
	prop, ok := schema.Properties[field]
	if !ok {
		panic(fmt.Sprintf("mcp: input schema missing property %q", field))
	}
	if prop.Items != nil || prop.Type == "array" {
		prop.MinItems = &minimum
		return
	}
	for _, branch := range prop.AnyOf {
		if branch.Type == "array" {
			branch.MinItems = &minimum
			return
		}
	}
	panic(fmt.Sprintf("mcp: input schema property %q is not an array or string-or-array", field))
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

// effectiveProviderSets resolves the configured provider names in tool order.
// A nil Options.ProviderSets falls back to registry priority filtered by
// Configured, with native appended last for extract.
func effectiveProviderSets(opts Options) ProviderSets {
	if opts.ProviderSets == nil {
		return ProviderSets{
			Search:  configuredProviders(provider.SearchPriority(), opts.Configured),
			Extract: append(configuredProviders(provider.ExtractPriority(), opts.Configured), "native"),
			Map:     configuredProviders(provider.MapProviders(), opts.Configured),
		}
	}
	sets := ProviderSets{
		Search: append([]string{}, opts.ProviderSets.Search...),
		Map:    append([]string{}, opts.ProviderSets.Map...),
	}
	for _, name := range opts.ProviderSets.Extract {
		name = strings.TrimSpace(name)
		if name == "" || strings.EqualFold(name, "native") {
			continue
		}
		sets.Extract = append(sets.Extract, name)
	}
	sets.Extract = append(sets.Extract, "native")
	return sets
}

func searchProviderValues(sets ProviderSets) []string {
	return append([]string{"auto"}, sets.Search...)
}

func extractProviderValues(sets ProviderSets) []string {
	return append([]string{"auto"}, sets.Extract...)
}

func extractProviderChainValues(sets ProviderSets) []string {
	return append([]string{}, sets.Extract...)
}

func mapProviderValues(sets ProviderSets) []string {
	return append([]string{"auto"}, sets.Map...)
}

func setProviderExamples(schema *jsonschema.Schema, field string, names []string) {
	switch {
	case len(names) == 0:
		return
	case len(names) == 1:
		setExamples(schema, field, names[0])
	default:
		setExamples(schema, field, []string{names[0], names[1]}, names[0])
	}
}

func extractSupportsSchema(sets ProviderSets) bool {
	for _, name := range sets.Extract {
		info, ok := provider.ProviderInfoByName(name)
		if ok && info.ExtractCaps.Schema {
			return true
		}
	}
	return false
}

// mapCapabilitySupport reports whether any effective configured map provider
// supports the optional capabilities. Unknown provider names are treated as
// capable so a custom provider is not rejected by schema metadata alone.
func mapCapabilitySupport(sets ProviderSets) (subdomains, forceFresh bool) {
	for _, name := range sets.Map {
		info, ok := provider.ProviderInfoByName(name)
		if !ok {
			return true, true
		}
		if info.MapCaps.Subdomains {
			subdomains = true
		}
		if info.MapCaps.ForceFresh {
			forceFresh = true
		}
	}
	return subdomains, forceFresh
}

func buildSearchInputSchema(sets ProviderSets) *jsonschema.Schema {
	schema := schemaFor[searchInput]()
	setEnum(schema, "mode", searchModeValues)
	setEnum(schema, "intent", searchIntentValues)
	setEnum(schema, "strategy", searchStrategyValues)
	setEnum(schema, "provider", searchProviderValues(sets))
	setStringOrArray(schema, "providers", sets.Search, 20)
	setEnum(schema, "time_range", timeRangeValues)
	setBoundsRange(schema, "max_results", 1, search.MaxResultsLimit)
	setPattern(schema, "from_date", datePattern)
	setPattern(schema, "to_date", datePattern)
	setStringOrArray(schema, "include_domains", nil, 200)
	setStringOrArray(schema, "exclude_domains", nil, 200)
	setMinLength(schema, "query", 1)
	setBooleanType(schema, "include_answer")
	setDefault(schema, "mode", `"auto"`)
	setDefault(schema, "intent", `"auto"`)
	setDefault(schema, "strategy", `"auto"`)
	setDefault(schema, "provider", `"auto"`)
	setDefault(schema, "max_results", `5`)
	setExamples(schema, "query", "Go 1.27 release notes")
	setProviderExamples(schema, "providers", sets.Search)
	setExamples(schema, "include_domains", []string{"go.dev"}, "go.dev")
	setExamples(schema, "from_date", "2026-01-01")
	setExamples(schema, "to_date", "2026-12-31")
	setExamples(schema, "country", "us")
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

func buildExtractInputSchema(sets ProviderSets) *jsonschema.Schema {
	schema := schemaFor[extractURLInput]()
	setEnum(schema, "provider", extractProviderValues(sets))
	setStringOrArray(schema, "providers", extractProviderChainValues(sets), 20)
	setEnum(schema, "extraction_depth", extractionDepthVals)
	setStringOrArray(schema, "urls", nil, extract.MaxURLs)
	setMinItems(schema, "urls", 1)
	setMinLength(schema, "url", 1)
	setStringOrArray(schema, "formats", nil, 10)
	setBoundsRange(schema, "max_chars", 1, extract.MaxCharsLimit)
	setBoundsRange(schema, "max_total_chars", 1, extract.MaxTotalCharsLimit)
	setBooleanType(schema, "only_main_content")
	setRequireAnyOf(schema, "url", "urls")
	setDefault(schema, "only_main_content", `true`)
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

func buildMapInputSchema(sets ProviderSets) *jsonschema.Schema {
	schema := schemaFor[mapInput]()
	setEnum(schema, "provider", mapProviderValues(sets))
	setStringOrArray(schema, "providers", sets.Map, 10)
	setBoundsRange(schema, "max_results", 1, 100)
	setMinLength(schema, "url", 1)
	setDefault(schema, "provider", `"auto"`)
	setDefault(schema, "max_results", `25`)
	setExamples(schema, "url", "https://go.dev")
	setExamples(schema, "query", "docs")
	return schema
}

func buildResearchInputSchema() *jsonschema.Schema {
	schema := schemaFor[researchInput]()
	setEnum(schema, "mode", researchModeValues)
	setEnum(schema, "intent", searchIntentValues)
	setEnum(schema, "strategy", researchStrategyVals)
	setBoundsRange(schema, "web_max_results", 1, 20)
	setBoundsRange(schema, "scrape_top_n", 1, 10)
	setBoundsRange(schema, "page_size", 1, 10)
	setBoundsRange(schema, "max_page_chars", 1, 50000)
	setPattern(schema, "from_date", datePattern)
	setPattern(schema, "to_date", datePattern)
	setStringOrArray(schema, "include_domains", nil, 200)
	setStringOrArray(schema, "exclude_domains", nil, 200)
	setMinLength(schema, "query", 1)
	setRequireAnyOf(schema, "query", "cursor")
	setDefault(schema, "web_max_results", `5`)
	setDefault(schema, "scrape_top_n", `1`)
	setDefault(schema, "max_page_chars", `8000`)
	setExamples(schema, "query", "Go 1.27 release notes")
	setExamples(schema, "include_domains", []string{"go.dev"}, "go.dev")
	setExamples(schema, "from_date", "2026-01-01")
	setExamples(schema, "to_date", "2026-12-31")
	setExamples(schema, "page_size", 2)
	setExamples(schema, "max_page_chars", 8000)
	return schema
}

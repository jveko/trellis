package provider_test

import (
	"testing"

	"github.com/jveko/trellis/internal/provider"
	"github.com/jveko/trellis/internal/provider/arxiv"
	"github.com/jveko/trellis/internal/provider/epochal"
	"github.com/jveko/trellis/internal/provider/exa"
	"github.com/jveko/trellis/internal/provider/firecrawl"
	"github.com/jveko/trellis/internal/provider/jina"
	"github.com/jveko/trellis/internal/provider/native"
	"github.com/jveko/trellis/internal/provider/parallel"
	"github.com/jveko/trellis/internal/provider/tavily"
	"github.com/jveko/trellis/internal/provider/you"
)

func TestRegistryReturnsIndependentCapabilitySlices(t *testing.T) {
	t.Parallel()

	first := provider.Registry()
	idx := -1
	for i := range first {
		if first[i].Name == "firecrawl" {
			idx = i
			break
		}
	}
	if idx < 0 || len(first[idx].ExtractCaps.Formats) == 0 {
		t.Fatal("Registry() missing firecrawl extract formats")
	}
	original := first[idx].ExtractCaps.Formats[0]

	first[idx].ExtractCaps.Formats[0] = provider.FormatHTML
	if info, ok := provider.ProviderInfoByName("firecrawl"); !ok {
		t.Fatal("ProviderInfoByName(firecrawl) = not found")
	} else if info.ExtractCaps.Formats[0] != original {
		t.Fatalf("ProviderInfoByName formats[0] = %q after mutating Registry(), want %q",
			info.ExtractCaps.Formats[0], original)
	}

	byName, ok := provider.ProviderInfoByName("firecrawl")
	if !ok {
		t.Fatal("ProviderInfoByName(firecrawl) = not found")
	}
	byName.ExtractCaps.Formats[0] = provider.FormatJSON
	if again, ok := provider.ProviderInfoByName("firecrawl"); !ok {
		t.Fatal("ProviderInfoByName(firecrawl) = not found on second lookup")
	} else if again.ExtractCaps.Formats[0] != original {
		t.Fatalf("ProviderInfoByName formats[0] = %q after mutating prior lookup, want %q",
			again.ExtractCaps.Formats[0], original)
	}

	fresh := provider.Registry()
	for _, info := range fresh {
		if info.Name == "firecrawl" {
			if info.ExtractCaps.Formats[0] != original {
				t.Fatalf("fresh Registry() formats[0] = %q, want %q", info.ExtractCaps.Formats[0], original)
			}
			return
		}
	}
	t.Fatal("fresh Registry() missing firecrawl")
}

func TestRegistryCapabilitiesMatchAdapters(t *testing.T) {
	t.Parallel()

	adapters := map[string]any{
		"arxiv":     (*arxiv.Provider)(nil),
		"epochal":   (*epochal.Provider)(nil),
		"exa":       (*exa.Provider)(nil),
		"firecrawl": (*firecrawl.Provider)(nil),
		"jina":      (*jina.Provider)(nil),
		"native":    (*native.Provider)(nil),
		"parallel":  (*parallel.Provider)(nil),
		"tavily":    (*tavily.Provider)(nil),
		"you":       (*you.Provider)(nil),
	}

	registry := provider.Registry()
	for _, info := range registry {
		adapter, ok := adapters[info.Name]
		if !ok {
			t.Errorf("registry provider %q has no adapter entry", info.Name)
			continue
		}
		_, search := adapter.(provider.SearchProvider)
		_, extract := adapter.(provider.ExtractProvider)
		_, mapper := adapter.(provider.MapProvider)
		if search != info.Search {
			t.Errorf("provider %q registry Search=%v, adapter implements SearchProvider=%v", info.Name, info.Search, search)
		}
		if extract != info.Extract {
			t.Errorf("provider %q registry Extract=%v, adapter implements ExtractProvider=%v", info.Name, info.Extract, extract)
		}
		if mapper != info.Map {
			t.Errorf("provider %q registry Map=%v, adapter implements MapProvider=%v", info.Name, info.Map, mapper)
		}
	}
	for name := range adapters {
		if _, ok := provider.ProviderInfoByName(name); !ok {
			t.Errorf("adapter table provider %q is missing from the registry", name)
		}
	}
}

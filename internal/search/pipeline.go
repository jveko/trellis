package search

import (
	"slices"
	"strings"
	"unicode"

	"github.com/jveko/trellis/internal/provider"
)

const (
	fusionK        = 60
	qualitySnippet = 20
	qualityContent = 40
	noURLLimit     = 64
)

// RankedList is one provider's ranked results with its fusion weight.
type RankedList struct {
	Provider string
	Items    []provider.SearchResult
	Weight   float64
}

func normalizeNoURLText(raw string) string {
	if raw == "" {
		return ""
	}
	return strings.ToLower(strings.Join(strings.Fields(raw), " "))
}

func resultKey(item provider.SearchResult) string {
	if item.URL != "" {
		if normalized, ok := provider.NormalizeURL(item.URL); ok && normalized != "" {
			return normalized
		}
		return item.URL
	}
	title := normalizeNoURLText(item.Title)
	snippet := normalizeNoURLText(item.Snippet)
	content := normalizeNoURLText(item.Content)
	if content != "" {
		content, _ = provider.Truncate(content, noURLLimit)
	}
	if title == "" && snippet == "" && content == "" {
		return "__no_url_empty"
	}
	var b strings.Builder
	b.WriteString("__no_url_item_")
	appendKeyField(&b, title)
	appendKeyField(&b, snippet)
	appendKeyField(&b, content)
	return b.String()
}

func itemQuality(item provider.SearchResult) float64 {
	snippetLen := len(strings.TrimSpace(item.Snippet))
	contentLen := len(strings.TrimSpace(item.Content))
	if snippetLen >= qualitySnippet || contentLen >= qualityContent {
		return 1
	}
	return 0.25
}

func itemRichness(item provider.SearchResult) int {
	return len(strings.TrimSpace(item.Snippet)) + len(strings.TrimSpace(item.Content))
}

func fuseLists(lists []RankedList, limit int) []provider.SearchResult {
	type fusionEntry struct {
		score     float64
		item      provider.SearchResult
		providers []string
	}
	entries := make([]fusionEntry, 0)
	indexByKey := make(map[string]int)
	for _, list := range lists {
		for rank, item := range list.Items {
			key := resultKey(item)
			contrib := list.Weight * itemQuality(item) / float64(fusionK+rank)
			idx, exists := indexByKey[key]
			if !exists {
				providers := make([]string, 0, 1)
				if list.Provider != "" {
					providers = append(providers, list.Provider)
				}
				indexByKey[key] = len(entries)
				entries = append(entries, fusionEntry{score: contrib, item: item, providers: providers})
				continue
			}
			entry := &entries[idx]
			entry.score += contrib
			if list.Provider != "" && !containsString(entry.providers, list.Provider) {
				entry.providers = append(entry.providers, list.Provider)
			}
			if itemRichness(item) > itemRichness(entry.item) {
				entry.item = item
			}
		}
	}

	results := make([]provider.SearchResult, 0, len(entries))
	for _, entry := range entries {
		item := entry.item
		item.Score = entry.score
		if item.Provider == "" && len(entry.providers) > 0 {
			item.Provider = entry.providers[0]
		}
		if len(entry.providers) > 0 {
			item.CorroboratedBy = append([]string(nil), entry.providers...)
		} else {
			item.CorroboratedBy = nil
		}
		item.Corroboration = len(entry.providers)
		results = append(results, item)
	}

	slices.SortStableFunc(results, func(a, b provider.SearchResult) int {
		switch {
		case a.Score > b.Score:
			return -1
		case a.Score < b.Score:
			return 1
		default:
			return strings.Compare(a.URL, b.URL)
		}
	})

	if limit > 0 && len(results) > limit {
		results = results[:limit]
	}
	return results
}

// ReciprocalRankFusion merges ranked provider lists by position with
// reciprocal-rank scoring, quality demotion, provider attribution, and
// deterministic score/URL ordering.
func ReciprocalRankFusion(lists []RankedList, limit int) []provider.SearchResult {
	return fuseLists(lists, limit)
}

// CorroborationFusion fuses ranked lists and attaches corroboration counts and
// the contributing provider names to each result. It is a named wrapper over
// the same fusion implementation used by ReciprocalRankFusion.
func CorroborationFusion(lists []RankedList, limit int) []provider.SearchResult {
	return ReciprocalRankFusion(lists, limit)
}

// FuzzyDedupe removes near-duplicate results by exact URL, normalized URL,
// and MinHash content similarity.
func FuzzyDedupe(items []provider.SearchResult, threshold float64) []provider.SearchResult {
	if len(items) < 2 {
		return items
	}
	if threshold <= 0 {
		threshold = defaultSimilarityThreshold
	}

	seenExactURLs := make(map[string]struct{}, len(items))
	seenNormalizedURLs := make(map[string]struct{}, len(items))
	keptSignatures := make([]uint64, 0, len(items)*numHashFunctions)
	keptCount := 0
	result := make([]provider.SearchResult, 0, len(items))

	for _, item := range items {
		url := item.URL
		normalized := ""
		if url != "" {
			if key, ok := provider.NormalizeURL(url); ok && key != "" {
				normalized = key
			} else {
				normalized = url
			}
		}
		if url != "" {
			if _, dup := seenExactURLs[url]; dup {
				continue
			}
		}
		if normalized != "" {
			if _, dup := seenNormalizedURLs[normalized]; dup {
				continue
			}
		}

		signature := computeItemSignature(item)
		duplicate := false
		for i := 0; i < keptCount; i++ {
			other := keptSignatures[i*numHashFunctions : (i+1)*numHashFunctions]
			if jaccardFromSignatures(signature[:], other) >= threshold {
				duplicate = true
				break
			}
		}
		if duplicate {
			continue
		}

		if url != "" {
			seenExactURLs[url] = struct{}{}
		}
		if normalized != "" {
			seenNormalizedURLs[normalized] = struct{}{}
		}
		keptSignatures = append(keptSignatures, signature[:]...)
		keptCount++
		result = append(result, item)
	}
	return result
}

// DedupeCitations keeps the first citation for each normalized URL.
func DedupeCitations(lists ...[]provider.Citation) []provider.Citation {
	var result []provider.Citation
	seen := make(map[string]struct{})
	for _, list := range lists {
		for _, citation := range list {
			if strings.TrimSpace(citation.URL) == "" {
				continue
			}
			key := citation.URL
			if normalized, ok := provider.NormalizeURL(citation.URL); ok && normalized != "" {
				key = normalized
			}
			if _, dup := seen[key]; dup {
				continue
			}
			seen[key] = struct{}{}
			result = append(result, citation)
		}
	}
	return result
}

// BuildExcerpt returns at most maxLen runes of content, dropping a trailing
// partial word when truncated and appending "...".
func BuildExcerpt(content string, maxLen int) string {
	content = strings.TrimSpace(content)
	if content == "" || maxLen <= 0 {
		return ""
	}
	count := 0
	cutIndex := len(content)
	for i := range content {
		if count == maxLen {
			cutIndex = i
			break
		}
		count++
	}
	if cutIndex == len(content) {
		return content
	}
	cut := content[:cutIndex]
	if idx := strings.LastIndexFunc(cut, unicode.IsSpace); idx >= 0 {
		if trimmed := strings.TrimRightFunc(cut[:idx], unicode.IsSpace); trimmed != "" {
			cut = trimmed
		}
	}
	return cut + "..."
}

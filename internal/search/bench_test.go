package search

import (
	"fmt"
	"strings"
	"testing"

	"github.com/jveko/trellis/internal/provider"
)

var benchmarkFuseSink []provider.SearchResult

func BenchmarkFuse(b *testing.B) {
	names := []string{"tavily", "exa", "epochal"}
	const uniqueURLs = 14
	lists := make([]RankedList, len(names))
	for s, name := range names {
		results := make([]provider.SearchResult, 10)
		for i := range results {
			idx := (i + s*3) % uniqueURLs
			results[i] = provider.SearchResult{
				Title:   fmt.Sprintf("Deep Dive Into Distributed Systems: Chapter %d", idx+1),
				URL:     fmt.Sprintf("https://www.example.com/articles/distributed-systems-%d?utm_source=%s&utm_medium=search", idx+1, name),
				Snippet: strings.Repeat(fmt.Sprintf("Chapter %d explains consensus, replication, and failure recovery with practical examples. ", idx+1), 2),
				Score:   1.0 / float64(60+i+1),
			}
		}
		weight := 1.0
		if s > 0 {
			weight = 0.7
		}
		lists[s] = RankedList{Provider: name, Items: results, Weight: weight}
	}

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		fused := ReciprocalRankFusion(lists, 10)
		benchmarkFuseSink = FuzzyDedupe(fused, 0)
	}
}

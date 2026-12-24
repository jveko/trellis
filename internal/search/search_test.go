package search_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/jveko/trellis/internal/extract"
	"github.com/jveko/trellis/internal/health"
	"github.com/jveko/trellis/internal/provider"
	"github.com/jveko/trellis/internal/reqid"
	"github.com/jveko/trellis/internal/search"
)

const fullQualitySnippet = "A sufficiently long snippet text for quality."

type stubProvider struct {
	name string
	fn   func(context.Context, provider.SearchQuery) (provider.SearchOutput, error)

	mu      sync.Mutex
	queries []provider.SearchQuery
}

func (s *stubProvider) Name() string { return s.name }

func (s *stubProvider) Search(ctx context.Context, q provider.SearchQuery) (provider.SearchOutput, error) {
	s.mu.Lock()
	s.queries = append(s.queries, q)
	s.mu.Unlock()
	if s.fn != nil {
		return s.fn(ctx, q)
	}
	return provider.SearchOutput{Results: []provider.SearchResult{fullResult("https://"+s.name+".test/default", s.name)}}, nil
}

func (s *stubProvider) Queries() []provider.SearchQuery {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]provider.SearchQuery(nil), s.queries...)
}

func (s *stubProvider) Calls() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.queries)
}

type capabilityProvider struct {
	*stubProvider
	caps provider.Capabilities
}

func (c *capabilityProvider) Capabilities() provider.Capabilities { return c.caps }
func (c *capabilityProvider) AvailableKeys() int                  { return 1 }
func (c *capabilityProvider) CircuitState() string                { return "closed" }

type extractCall struct {
	url  string
	opts extract.ExtractOptions
}

type stubExtractor struct {
	fn func(context.Context, string, extract.ExtractOptions) (provider.ExtractResult, error)

	mu    sync.Mutex
	calls []extractCall
}

func (s *stubExtractor) ExtractOne(ctx context.Context, url string, opts extract.ExtractOptions) (provider.ExtractResult, error) {
	s.mu.Lock()
	s.calls = append(s.calls, extractCall{url: url, opts: opts})
	s.mu.Unlock()
	if s.fn != nil {
		return s.fn(ctx, url, opts)
	}
	return provider.ExtractResult{URL: url, Content: "extracted content web page body long enough"}, nil
}

func (s *stubExtractor) Calls() []extractCall {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]extractCall(nil), s.calls...)
}

func waitForSearchSingleflightWaiters(t *testing.T, marker string, want int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		buf := make([]byte, 1<<20)
		n := runtime.Stack(buf, true)
		count := 0
		for _, block := range strings.Split(string(buf[:n]), "\n\n") {
			if strings.Contains(block, marker) &&
				strings.Contains(block, "(*Aggregator).fetch") &&
				strings.Contains(block, " [select") &&
				!strings.Contains(block, "(*stubProvider).Search") &&
				!strings.Contains(block, "singleflight.(*Group).doCall") {
				count++
			}
		}
		if count >= want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %d singleflight waiters, saw %d", want, count)
		}
		runtime.Gosched()
	}
}

func fullResult(url, title string) provider.SearchResult {
	return provider.SearchResult{URL: url, Title: title, Snippet: fullQualitySnippet}
}

func normalizedURL(t *testing.T, raw string) string {
	t.Helper()
	key, ok := provider.NormalizeURL(raw)
	if !ok || key == "" {
		t.Fatalf("NormalizeURL(%q) failed", raw)
	}
	return key
}

func assertScore(t *testing.T, name string, got, want float64) {
	t.Helper()
	if math.Abs(got-want) > 1e-12 {
		t.Fatalf("%s score = %.12f, want %.12f", name, got, want)
	}
}

func TestReciprocalRankFusionScoresQualityAndLimit(t *testing.T) {
	t.Parallel()
	snippet19 := strings.Repeat("a", 19)
	content39 := strings.Repeat("b", 39)
	lists := []search.RankedList{{
		Provider: "tavily",
		Weight:   1,
		Items: []provider.SearchResult{
			{URL: "https://a.test/full-snippet", Title: "a", Snippet: strings.Repeat("a", 20)},
			{URL: "https://b.test/thin-snippet", Title: "b", Snippet: snippet19},
			{URL: "https://c.test/full-content", Title: "c", Content: strings.Repeat("c", 40)},
			{URL: "https://d.test/both-under", Title: "d", Snippet: snippet19, Content: content39},
			{URL: "https://e.test/trimmed-under", Title: "e", Snippet: "  short  ", Content: "  " + content39 + "  "},
		},
	}}

	got := search.ReciprocalRankFusion(lists, 10)
	if len(got) != 5 {
		t.Fatalf("len = %d, want 5", len(got))
	}
	wantOrder := []string{
		"https://a.test/full-snippet",  // rank 0, full quality: 1/60
		"https://c.test/full-content",  // rank 2, full quality: 1/62
		"https://b.test/thin-snippet",  // rank 1, thin: .25/61
		"https://d.test/both-under",    // rank 3, thin: .25/63
		"https://e.test/trimmed-under", // rank 4, thin: .25/64
	}
	for i, wantURL := range wantOrder {
		if got[i].URL != wantURL {
			t.Fatalf("result[%d].URL = %q, want %q (order=%v)", i, got[i].URL, wantURL, resultURLs(got))
		}
		if got[i].Provider != "tavily" || got[i].Corroboration != 1 ||
			!slices.Equal(got[i].CorroboratedBy, []string{"tavily"}) {
			t.Fatalf("result[%d] attribution = %+v", i, got[i])
		}
	}
	byURL := map[string]provider.SearchResult{}
	for _, item := range got {
		byURL[item.URL] = item
	}
	assertScore(t, "full snippet rank0", byURL["https://a.test/full-snippet"].Score, 1.0/60)
	assertScore(t, "full content rank2", byURL["https://c.test/full-content"].Score, 1.0/62)
	assertScore(t, "thin snippet rank1", byURL["https://b.test/thin-snippet"].Score, 0.25/61)
	assertScore(t, "both under rank3", byURL["https://d.test/both-under"].Score, 0.25/63)
	assertScore(t, "trimmed under rank4", byURL["https://e.test/trimmed-under"].Score, 0.25/64)

	capped := search.ReciprocalRankFusion(lists, 2)
	if len(capped) != 2 {
		t.Fatalf("len(limit=2) = %d, want 2", len(capped))
	}
	if capped[0].URL != wantOrder[0] || capped[1].URL != wantOrder[1] {
		t.Fatalf("capped order = %v, want first two", resultURLs(capped))
	}
}

func resultURLs(items []provider.SearchResult) []string {
	urls := make([]string, len(items))
	for i, item := range items {
		urls[i] = item.URL
	}
	return urls
}

func TestReciprocalRankFusionCollisionRichnessAndProviderFallback(t *testing.T) {
	t.Parallel()
	longContent := strings.Repeat("richer content ", 10)
	lists := []search.RankedList{
		{
			Provider: "tavily",
			Weight:   1,
			Items: []provider.SearchResult{
				{URL: "https://example.com/page?utm_source=tavily", Title: "First Thin", Snippet: "tiny"},
				{URL: "https://only-t.test/x", Title: "Only T", Snippet: fullQualitySnippet},
			},
		},
		{
			Provider: "firecrawl",
			Weight:   0.7,
			Items: []provider.SearchResult{
				{URL: "https://EXAMPLE.com:443/page/", Title: "Richer Second", Snippet: fullQualitySnippet, Content: longContent},
			},
		},
	}
	got := search.ReciprocalRankFusion(lists, 10)
	if len(got) != 2 {
		t.Fatalf("len = %d, want 2: %+v", len(got), got)
	}
	if got[0].URL != "https://only-t.test/x" {
		t.Fatalf("first URL = %q, want only-t ranking above thin-weighted collision", got[0].URL)
	}
	var shared provider.SearchResult
	for _, item := range got {
		if normalizedURL(t, item.URL) == "https://example.com/page" {
			shared = item
			break
		}
	}
	if shared.URL == "" {
		t.Fatalf("collision result missing: %+v", got)
	}
	if shared.Title != "Richer Second" || shared.Content != longContent || shared.Snippet != fullQualitySnippet {
		t.Fatalf("collision should keep richer item: %+v", shared)
	}
	if shared.Provider != "tavily" {
		t.Fatalf("Provider fallback = %q, want first list provider tavily", shared.Provider)
	}
	if shared.Corroboration != 2 || !slices.Equal(shared.CorroboratedBy, []string{"tavily", "firecrawl"}) {
		t.Fatalf("corroboration = %d %v, want 2 [tavily firecrawl]", shared.Corroboration, shared.CorroboratedBy)
	}
	// First list contributes quality .25 at rank 0; second contributes 1.0 * 0.7 at rank 0.
	assertScore(t, "shared collision", shared.Score, (0.25+0.7)/60)
	assertScore(t, "only t", got[0].Score, 1.0/61)

	t.Run("tie break by URL is deterministic", func(t *testing.T) {
		t.Parallel()
		one := search.RankedList{Provider: "one", Weight: 1, Items: []provider.SearchResult{{URL: "https://b.test/x", Snippet: fullQualitySnippet}}}
		two := search.RankedList{Provider: "two", Weight: 1, Items: []provider.SearchResult{{URL: "https://a.test/x", Snippet: fullQualitySnippet}}}
		for _, lists := range [][]search.RankedList{{one, two}, {two, one}} {
			res := search.ReciprocalRankFusion(lists, 10)
			if len(res) != 2 || res[0].URL != "https://a.test/x" || res[1].URL != "https://b.test/x" {
				t.Fatalf("tie order = %v, want [a b]", resultURLs(res))
			}
		}
	})

	t.Run("preserves explicit item provider", func(t *testing.T) {
		t.Parallel()
		got := search.ReciprocalRankFusion([]search.RankedList{{
			Provider: "alpha",
			Weight:   1,
			Items: []provider.SearchResult{
				{URL: "https://x.test", Title: "X", Provider: "exa", Snippet: fullQualitySnippet},
				{URL: "https://y.test", Title: "Y", Snippet: fullQualitySnippet},
			},
		}}, 10)
		byURL := map[string]provider.SearchResult{}
		for _, item := range got {
			byURL[item.URL] = item
		}
		if byURL["https://x.test"].Provider != "exa" {
			t.Fatalf("explicit provider = %q, want exa", byURL["https://x.test"].Provider)
		}
		if byURL["https://y.test"].Provider != "alpha" {
			t.Fatalf("fallback provider = %q, want alpha", byURL["https://y.test"].Provider)
		}
	})
}

func TestCorroborationFusionUniqueProviderCounts(t *testing.T) {
	t.Parallel()
	lists := []search.RankedList{
		{
			Provider: "tavily",
			Weight:   1,
			Items: []provider.SearchResult{
				{URL: "https://shared.test/page?utm_source=t", Title: "Shared T", Snippet: fullQualitySnippet},
				{URL: "https://SHARED.test/page/", Title: "Shared dup", Snippet: fullQualitySnippet},
				{URL: "https://only-t.test/x", Title: "Only T", Snippet: fullQualitySnippet},
			},
		},
		{
			Provider: "firecrawl",
			Weight:   0.7,
			Items: []provider.SearchResult{
				{URL: "https://shared.test/page/", Title: "Shared FC", Snippet: fullQualitySnippet, Content: strings.Repeat("f", 60)},
				{URL: "https://pair.test/y", Title: "Pair FC", Snippet: fullQualitySnippet},
			},
		},
		{
			Provider: "exa",
			Weight:   0.7,
			Items: []provider.SearchResult{
				{URL: "https://pair.test/y?utm_medium=e", Title: "Pair EXA", Snippet: fullQualitySnippet, Content: strings.Repeat("e", 60)},
			},
		},
	}
	got := search.CorroborationFusion(lists, 10)
	if len(got) != 3 {
		t.Fatalf("len = %d, want 3: %+v", len(got), got)
	}
	byNorm := map[string]provider.SearchResult{}
	for _, item := range got {
		byNorm[normalizedURL(t, item.URL)] = item
	}
	shared := byNorm["https://shared.test/page"]
	if shared.Title != "Shared FC" {
		t.Fatalf("shared item = %+v, want richer firecrawl item", shared)
	}
	if shared.Corroboration != 2 || !slices.Equal(shared.CorroboratedBy, []string{"tavily", "firecrawl"}) {
		t.Fatalf("shared corroboration = %d %v, want 2 [tavily firecrawl]", shared.Corroboration, shared.CorroboratedBy)
	}
	if shared.Provider != "tavily" {
		t.Fatalf("shared Provider fallback = %q, want tavily", shared.Provider)
	}
	assertScore(t, "shared", shared.Score, 1.0/60+1.0/61+0.7/60)

	pair := byNorm["https://pair.test/y"]
	if pair.Corroboration != 2 || !slices.Equal(pair.CorroboratedBy, []string{"firecrawl", "exa"}) {
		t.Fatalf("pair corroboration = %d %v, want 2 [firecrawl exa]", pair.Corroboration, pair.CorroboratedBy)
	}
	assertScore(t, "pair", pair.Score, 0.7/61+0.7/60)
	if pair.Provider != "firecrawl" {
		t.Fatalf("pair Provider fallback = %q, want firecrawl", pair.Provider)
	}

	only := byNorm["https://only-t.test/x"]
	if only.Corroboration != 1 || !slices.Equal(only.CorroboratedBy, []string{"tavily"}) {
		t.Fatalf("only corroboration = %d %v, want 1 [tavily]", only.Corroboration, only.CorroboratedBy)
	}
	assertScore(t, "only", only.Score, 1.0/62)
	if got[0].Title != "Shared FC" || got[1].Title != "Pair EXA" || got[2].Title != "Only T" {
		t.Fatalf("score order = %v", []string{got[0].Title, got[1].Title, got[2].Title})
	}
}

func TestFuzzyDedupe(t *testing.T) {
	t.Parallel()

	t.Run("exact URL keeps first", func(t *testing.T) {
		t.Parallel()
		items := []provider.SearchResult{
			{URL: "https://a.test/x", Title: "First", Snippet: "topic alpha"},
			{URL: "https://a.test/x", Title: "Second", Snippet: "topic beta"},
		}
		got := search.FuzzyDedupe(items, 0.7)
		if len(got) != 1 || got[0].Title != "First" {
			t.Fatalf("got = %+v, want first item", got)
		}
	})

	t.Run("normalized URL keeps first", func(t *testing.T) {
		t.Parallel()
		items := []provider.SearchResult{
			{URL: "https://Example.test/x/?utm_source=feed", Title: "First", Snippet: "topic alpha"},
			{URL: "https://example.test/x#frag", Title: "Second", Snippet: "topic beta"},
		}
		got := search.FuzzyDedupe(items, 0.7)
		if len(got) != 1 || got[0].Title != "First" {
			t.Fatalf("got = %+v, want first item", got)
		}
	})

	t.Run("minhash near duplicate keeps first", func(t *testing.T) {
		t.Parallel()
		long := strings.Repeat("distributed consensus replication and failure recovery practical examples ", 10)
		items := []provider.SearchResult{
			{URL: "https://a.test/story", Title: "Shared Story", Snippet: "short", Content: long},
			{URL: "https://b.test/copy", Title: "Shared Story", Snippet: "short", Content: long},
		}
		got := search.FuzzyDedupe(items, 0)
		if len(got) != 1 || got[0].URL != "https://a.test/story" {
			t.Fatalf("got = %+v, want first URL preserved", got)
		}
	})

	t.Run("distinct items kept", func(t *testing.T) {
		t.Parallel()
		items := []provider.SearchResult{
			{URL: "https://a.test/marine", Title: "Marine biology", Snippet: "Coral reefs and tropical fish ecosystems thrive in warm water."},
			{URL: "https://b.test/castles", Title: "Medieval castles", Snippet: "Stone keeps and drawbridges defended medieval fortifications."},
		}
		got := search.FuzzyDedupe(items, 0.7)
		if len(got) != 2 || got[0].URL != items[0].URL || got[1].URL != items[1].URL {
			t.Fatalf("got = %+v, want both items preserved in order", got)
		}
	})

	t.Run("short and empty text behavior", func(t *testing.T) {
		t.Parallel()
		single := search.FuzzyDedupe([]provider.SearchResult{{URL: "https://a.test"}}, 0.7)
		if len(single) != 1 {
			t.Fatalf("single empty item len = %d, want 1", len(single))
		}
		sameShort := search.FuzzyDedupe([]provider.SearchResult{
			{URL: "https://a.test/1", Title: "Alpha Beta"},
			{URL: "https://b.test/2", Title: "Alpha Beta"},
		}, 0.7)
		if len(sameShort) != 1 || sameShort[0].URL != "https://a.test/1" {
			t.Fatalf("identical short text = %+v, want first only", sameShort)
		}
		distinctShort := search.FuzzyDedupe([]provider.SearchResult{
			{URL: "https://a.test/1", Title: "Alpha Beta"},
			{URL: "https://b.test/2", Title: "Gamma Delta"},
		}, 0.7)
		if len(distinctShort) != 2 {
			t.Fatalf("distinct short text len = %d, want 2", len(distinctShort))
		}
		emptyAndFull := search.FuzzyDedupe([]provider.SearchResult{
			{URL: "https://empty.test"},
			{URL: "https://full.test", Title: "Full Page", Snippet: "rich content snippet here"},
		}, 0.7)
		if len(emptyAndFull) != 2 {
			t.Fatalf("empty and full text len = %d, want 2", len(emptyAndFull))
		}
		emptyDuplicates := search.FuzzyDedupe([]provider.SearchResult{
			{URL: "https://a.test"},
			{URL: "https://b.test"},
		}, 0.7)
		if len(emptyDuplicates) != 1 || emptyDuplicates[0].URL != "https://a.test" {
			t.Fatalf("identical empty text = %+v, want first only", emptyDuplicates)
		}
	})
}

func TestDedupeCitations(t *testing.T) {
	t.Parallel()
	list1 := []provider.Citation{
		{URL: "", Title: "Empty"},
		{URL: "https://example.test/p?utm_source=x", Title: "First", Snippet: "s1"},
		{URL: "https://example.test/p/", Title: "Second", Snippet: "s2"},
	}
	list2 := []provider.Citation{
		{URL: "https://EXAMPLE.test/p#frag", Title: "Third", Snippet: "s3"},
		{URL: "https://www.example.test/p/", Title: "WWW Duplicate", Snippet: "s4"},
		{URL: "https://www.example.test/p?ref=weeklyfoo&utm_source=x", Title: "Tracking Duplicate", Snippet: "s5"},
		{URL: "https://other.test/a", Title: "Other", Snippet: "so"},
	}
	got := search.DedupeCitations(nil, list1, list2, nil)
	want := []provider.Citation{
		{URL: "https://example.test/p?utm_source=x", Title: "First", Snippet: "s1"},
		{URL: "https://other.test/a", Title: "Other", Snippet: "so"},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("DedupeCitations() = %+v, want %+v", got, want)
	}
}

func TestBuildExcerpt(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		content string
		maxLen  int
		want    string
	}{
		{name: "empty", content: "", maxLen: 10, want: ""},
		{name: "zero max length returns empty", content: "hello", maxLen: 0, want: ""},
		{name: "negative max length returns empty", content: "hello", maxLen: -3, want: ""},
		{name: "whitespace only returns empty", content: " \n\t ", maxLen: 10, want: ""},
		{name: "leading whitespace trimmed", content: "  \n hello ", maxLen: 10, want: "hello"},
		{name: "leading whitespace before truncation", content: "  \n hello world", maxLen: 8, want: "hello..."},
		{name: "leading whitespace does not empty excerpt", content: "   abcdefgh", maxLen: 5, want: "abcde..."},
		{name: "short unchanged", content: "hello", maxLen: 10, want: "hello"},
		{name: "exact length unchanged", content: "hello", maxLen: 5, want: "hello"},
		{name: "mid word no space", content: "abcdefghij", maxLen: 4, want: "abcd..."},
		{name: "word boundary drops partial word", content: "hello world", maxLen: 8, want: "hello..."},
		{name: "trailing space before boundary trimmed", content: "alpha beta", maxLen: 6, want: "alpha..."},
		{name: "newline counts as word boundary", content: "hello\nworld", maxLen: 8, want: "hello..."},
		{name: "multibyte rune boundary safe", content: "éééééééééé", maxLen: 5, want: "ééééé..."},
		{name: "exact multibyte rune count unchanged", content: "ééééé", maxLen: 5, want: "ééééé"},
		{name: "emoji rune boundary safe", content: "😀😀😀😀😀😀😀", maxLen: 3, want: "😀😀😀..."},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := search.BuildExcerpt(tc.content, tc.maxLen)
			if got != tc.want {
				t.Fatalf("BuildExcerpt(%q, %d) = %q, want %q", tc.content, tc.maxLen, got, tc.want)
			}
			if !utf8.ValidString(got) {
				t.Fatalf("BuildExcerpt returned invalid UTF-8: %q", got)
			}
		})
	}
}

func TestSearchValidationAndUnknownProviders(t *testing.T) {
	t.Parallel()

	t.Run("empty query", func(t *testing.T) {
		t.Parallel()
		var calls atomic.Int32
		agg := search.NewAggregator([]provider.SearchProvider{
			&stubProvider{name: "alpha", fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
				calls.Add(1)
				return provider.SearchOutput{}, nil
			}},
		}, search.Options{Timeout: time.Second})
		resp, err := agg.Search(context.Background(), search.Request{Query: "   "})
		if !errors.Is(err, search.ErrEmptyQuery) {
			t.Fatalf("error = %v, want ErrEmptyQuery", err)
		}
		if resp != nil {
			t.Fatalf("response = %+v, want nil", resp)
		}
		if calls.Load() != 0 {
			t.Fatalf("provider calls = %d, want 0", calls.Load())
		}
	})

	t.Run("no providers", func(t *testing.T) {
		t.Parallel()
		for _, provs := range [][]provider.SearchProvider{nil, {nil}} {
			agg := search.NewAggregator(provs, search.Options{Timeout: time.Second})
			resp, err := agg.Search(context.Background(), search.Request{Query: "q"})
			if !errors.Is(err, search.ErrNoProviders) {
				t.Fatalf("error = %v, want ErrNoProviders", err)
			}
			if resp != nil {
				t.Fatalf("response = %+v, want nil", resp)
			}
		}
	})

	t.Run("unknown explicit provider and unsupported search capability", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			name string
			req  search.Request
		}{
			{name: "singular unknown", req: search.Request{Query: "q", Provider: " NoPe "}},
			{name: "plural unknown", req: search.Request{Query: "q", Providers: []string{" NoPe "}}},
			{name: "singular unsupported capability", req: search.Request{Query: "q", Provider: "limited"}},
			{name: "plural unsupported capability", req: search.Request{Query: "q", Providers: []string{"limited"}}},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				var alphaCalls, limitedCalls atomic.Int32
				alpha := &stubProvider{name: "alpha", fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
					alphaCalls.Add(1)
					return provider.SearchOutput{}, nil
				}}
				limited := &capabilityProvider{
					stubProvider: &stubProvider{name: "limited", fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
						limitedCalls.Add(1)
						return provider.SearchOutput{}, nil
					}},
					caps: provider.Capabilities{provider.CapExtract},
				}
				agg := search.NewAggregator([]provider.SearchProvider{alpha, limited}, search.Options{Timeout: time.Second})
				resp, err := agg.Search(context.Background(), tc.req)
				if resp != nil {
					t.Fatalf("response = %+v, want nil", resp)
				}
				var unknown *search.UnknownProviderError
				if !errors.As(err, &unknown) {
					t.Fatalf("error = %v, want *UnknownProviderError", err)
				}
				wantName := "nope"
				if tc.req.Provider == "limited" || (len(tc.req.Providers) == 1 && tc.req.Providers[0] == "limited") {
					wantName = "limited"
				}
				if unknown.Name != wantName {
					t.Fatalf("UnknownProviderError.Name = %q, want %q", unknown.Name, wantName)
				}
				if !strings.Contains(err.Error(), `unknown search provider "`+wantName+`"`) {
					t.Fatalf("error = %v, want unknown provider message", err)
				}
				if alphaCalls.Load() != 0 || limitedCalls.Load() != 0 {
					t.Fatalf("calls alpha=%d limited=%d, want 0", alphaCalls.Load(), limitedCalls.Load())
				}
			})
		}
	})

	t.Run("only non-search provider configured fails closed", func(t *testing.T) {
		t.Parallel()
		var calls atomic.Int32
		limited := &capabilityProvider{
			stubProvider: &stubProvider{name: "limited", fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
				calls.Add(1)
				return provider.SearchOutput{}, nil
			}},
			caps: provider.Capabilities{provider.CapExtract},
		}
		agg := search.NewAggregator([]provider.SearchProvider{limited}, search.Options{Timeout: time.Second})
		resp, err := agg.Search(context.Background(), search.Request{Query: "q"})
		if resp != nil {
			t.Fatalf("response = %+v, want nil", resp)
		}
		if !errors.Is(err, search.ErrNoProviders) {
			t.Fatalf("error = %v, want ErrNoProviders", err)
		}
		if calls.Load() != 0 {
			t.Fatalf("calls = %d, want 0", calls.Load())
		}
		exp, err := agg.Explain(context.Background(), search.Request{Query: "q"})
		if exp != nil || !errors.Is(err, search.ErrNoProviders) {
			t.Fatalf("Explain() = %+v, %v; want ErrNoProviders", exp, err)
		}
	})
}

func TestSearchDefaultsAndAnswerHandling(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name           string
		maxResults     int
		responseFormat string
		includeAnswer  *bool
		wantMax        int
		wantAnswerFlag bool
		wantRespAnswer string
	}{
		{name: "defaults", maxResults: 0, wantMax: search.DefaultMaxResults, wantAnswerFlag: true, wantRespAnswer: "provider answer"},
		{name: "negative max defaults", maxResults: -5, wantMax: search.DefaultMaxResults, wantAnswerFlag: true, wantRespAnswer: "provider answer"},
		{name: "explicit max", maxResults: 3, wantMax: 3, wantAnswerFlag: true, wantRespAnswer: "provider answer"},
		{name: "max at limit", maxResults: search.MaxResultsLimit, wantMax: search.MaxResultsLimit, wantAnswerFlag: true, wantRespAnswer: "provider answer"},
		{name: "max clamped", maxResults: 200, wantMax: search.MaxResultsLimit, wantAnswerFlag: true, wantRespAnswer: "provider answer"},
		{name: "json format includes answer", maxResults: 0, responseFormat: "json", wantMax: search.DefaultMaxResults, wantAnswerFlag: true, wantRespAnswer: "provider answer"},
		{name: "concise format suppresses answer", maxResults: 0, responseFormat: "concise", wantMax: search.DefaultMaxResults, wantAnswerFlag: false, wantRespAnswer: ""},
		{name: "explicit include answer false", maxResults: 0, includeAnswer: new(false), wantMax: search.DefaultMaxResults, wantAnswerFlag: false, wantRespAnswer: ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			stub := &stubProvider{name: "tavily", fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
				return provider.SearchOutput{
					Results: []provider.SearchResult{fullResult("https://example.com/result", "Result")},
					Answer:  "provider answer",
				}, nil
			}}
			agg := search.NewAggregator([]provider.SearchProvider{stub}, search.Options{Timeout: time.Second})
			resp, err := agg.Search(context.Background(), search.Request{
				Query:          "q",
				MaxResults:     tc.maxResults,
				ResponseFormat: tc.responseFormat,
				IncludeAnswer:  tc.includeAnswer,
			})
			if err != nil {
				t.Fatalf("Search() error = %v", err)
			}
			queries := stub.Queries()
			if len(queries) != 1 {
				t.Fatalf("queries = %d, want 1", len(queries))
			}
			q := queries[0]
			if q.MaxResults != tc.wantMax {
				t.Fatalf("query MaxResults = %d, want %d", q.MaxResults, tc.wantMax)
			}
			if q.IncludeAnswer != tc.wantAnswerFlag {
				t.Fatalf("query IncludeAnswer = %v, want %v", q.IncludeAnswer, tc.wantAnswerFlag)
			}
			if resp.Answer != tc.wantRespAnswer {
				t.Fatalf("response Answer = %q, want %q", resp.Answer, tc.wantRespAnswer)
			}
			if resp.ProviderUsed != "tavily" {
				t.Fatalf("ProviderUsed = %q, want tavily", resp.ProviderUsed)
			}
		})
	}
}

func TestSearchAnswerEnrichment(t *testing.T) {
	t.Parallel()

	t.Run("auto primary enriches answer and merges deduped citations", func(t *testing.T) {
		t.Parallel()
		epochal := &stubProvider{name: "epochal", fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
			return provider.SearchOutput{Results: []provider.SearchResult{
				{URL: "https://a.test/page?utm_source=epochal", Title: "Primary A", Snippet: "primary a"},
				{URL: "https://b.test/page", Title: "Primary B", Snippet: "primary b"},
			}}, nil
		}}
		exa := &stubProvider{name: "exa", fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
			return provider.SearchOutput{
				Results: []provider.SearchResult{fullResult("https://exa-result.test/page", "Exa Result")},
				Answer:  "exa synthesized answer",
				Citations: []provider.Citation{
					{Title: "Exa A Duplicate", URL: "https://A.test/page/", Snippet: "dup a"},
					{Title: "Exa C", URL: "https://c.test/page", Snippet: "exa c"},
					{Title: "Exa D", URL: "https://d.test/page", Snippet: "exa d"},
				},
			}, nil
		}}
		tavily := &stubProvider{name: "tavily", fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
			return provider.SearchOutput{
				Results: []provider.SearchResult{fullResult("https://tavily.test/page", "Tavily")},
				Answer:  "tavily answer",
			}, nil
		}}
		agg := search.NewAggregator([]provider.SearchProvider{tavily, epochal, exa}, search.Options{
			Timeout:  time.Second,
			Priority: []string{"epochal", "exa", "tavily"},
		})
		resp, err := agg.Search(context.Background(), search.Request{Query: "population of Tokyo"})
		if err != nil {
			t.Fatalf("Search() error = %v", err)
		}
		if resp.ProviderUsed != "epochal" {
			t.Fatalf("ProviderUsed = %q, want epochal", resp.ProviderUsed)
		}
		if resp.Answer != "exa synthesized answer" {
			t.Fatalf("Answer = %q, want exa synthesized answer", resp.Answer)
		}
		if len(resp.Results) != 2 || resp.Results[0].URL != "https://a.test/page?utm_source=epochal" ||
			resp.Results[1].URL != "https://b.test/page" {
			t.Fatalf("results = %+v, want primary epochal results unchanged", resp.Results)
		}
		wantCitations := []provider.Citation{
			{Title: "Exa A Duplicate", URL: "https://A.test/page/", Snippet: "dup a"},
			{Title: "Exa C", URL: "https://c.test/page", Snippet: "exa c"},
			{Title: "Exa D", URL: "https://d.test/page", Snippet: "exa d"},
			{Title: "Primary B", URL: "https://b.test/page", Snippet: "primary b"},
		}
		if !slices.Equal(resp.Citations, wantCitations) {
			t.Fatalf("citations = %+v, want %+v", resp.Citations, wantCitations)
		}
		if len(resp.ProviderErrors) != 0 {
			t.Fatalf("ProviderErrors = %+v, want none", resp.ProviderErrors)
		}
		epochalQueries := epochal.Queries()
		if len(epochalQueries) != 1 || epochalQueries[0].IncludeAnswer {
			t.Fatalf("epochal queries = %+v, want one query with IncludeAnswer false", epochalQueries)
		}
		exaQueries := exa.Queries()
		if len(exaQueries) != 1 || !exaQueries[0].IncludeAnswer || exaQueries[0].IncludeContent {
			t.Fatalf("exa queries = %+v, want one answer query without content", exaQueries)
		}
		if tavily.Calls() != 0 {
			t.Fatalf("tavily calls = %d, want 0 when earlier priority exa answers", tavily.Calls())
		}
	})

	t.Run("blank enrichment citations fall back to derived results", func(t *testing.T) {
		t.Parallel()
		epochal := &stubProvider{name: "epochal", fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
			return provider.SearchOutput{Results: []provider.SearchResult{{
				URL:     "https://primary.test/page",
				Title:   "Primary",
				Snippet: fullQualitySnippet,
			}}}, nil
		}}
		exa := &stubProvider{name: "exa", fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
			return provider.SearchOutput{
				Results: []provider.SearchResult{fullResult("https://exa.test/page", "Exa Result")},
				Answer:  "exa synthesized answer",
				Citations: []provider.Citation{
					{URL: ""},
					{URL: "  "},
				},
			}, nil
		}}
		agg := search.NewAggregator([]provider.SearchProvider{epochal, exa}, search.Options{
			Timeout:  time.Second,
			Priority: []string{"epochal", "exa"},
		})
		resp, err := agg.Search(context.Background(), search.Request{Query: "population of Tokyo"})
		if err != nil {
			t.Fatalf("Search() error = %v", err)
		}
		if resp.ProviderUsed != "epochal" || resp.Answer != "exa synthesized answer" {
			t.Fatalf("response provider/answer = %q/%q, want epochal/exa synthesized answer", resp.ProviderUsed, resp.Answer)
		}
		want := []provider.Citation{
			{Title: "Exa Result", URL: "https://exa.test/page", Snippet: fullQualitySnippet},
			{Title: "Primary", URL: "https://primary.test/page", Snippet: fullQualitySnippet},
		}
		if !slices.Equal(resp.Citations, want) {
			t.Fatalf("Citations = %+v, want %+v", resp.Citations, want)
		}
	})

	t.Run("unhealthy answer provider skipped for next healthy provider", func(t *testing.T) {
		t.Parallel()
		tracker := health.NewTracker()
		for range 5 {
			tracker.Record("exa", false, 5*time.Second)
		}
		if tracker.Healthy("exa") {
			t.Fatal("exa should be unhealthy")
		}
		epochal := &stubProvider{name: "epochal", fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
			return provider.SearchOutput{Results: []provider.SearchResult{fullResult("https://epochal.test/page", "Epochal")}}, nil
		}}
		exa := &stubProvider{name: "exa", fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
			return provider.SearchOutput{Answer: "exa answer"}, nil
		}}
		tavily := &stubProvider{name: "tavily", fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
			return provider.SearchOutput{
				Results:   []provider.SearchResult{fullResult("https://tavily.test/page", "Tavily")},
				Answer:    "tavily answer",
				Citations: []provider.Citation{{Title: "Tavily Cite", URL: "https://tavily.test/cite"}},
			}, nil
		}}
		agg := search.NewAggregator([]provider.SearchProvider{epochal, exa, tavily}, search.Options{
			Timeout:  time.Second,
			Health:   tracker,
			Priority: []string{"epochal", "exa", "tavily"},
		})
		resp, err := agg.Search(context.Background(), search.Request{Query: "population of Tokyo"})
		if err != nil {
			t.Fatalf("Search() error = %v", err)
		}
		if resp.ProviderUsed != "epochal" || resp.Answer != "tavily answer" {
			t.Fatalf("response provider/answer = %q/%q, want epochal/tavily answer", resp.ProviderUsed, resp.Answer)
		}
		if epochal.Calls() != 1 || exa.Calls() != 0 || tavily.Calls() != 1 {
			t.Fatalf("calls epochal=%d exa=%d tavily=%d, want 1/0/1",
				epochal.Calls(), exa.Calls(), tavily.Calls())
		}
		if queries := tavily.Queries(); len(queries) != 1 || !queries[0].IncludeAnswer {
			t.Fatalf("tavily queries = %+v, want one answer query", queries)
		}
	})

	t.Run("explicit singular and plural selections skip enrichment", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			name         string
			req          search.Request
			wantProvider string
		}{
			{name: "explicit singular", req: search.Request{Query: "q", Provider: "epochal"}, wantProvider: "epochal"},
			{name: "explicit plural", req: search.Request{Query: "q", Providers: []string{"epochal"}}, wantProvider: "blended(epochal)"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				epochal := &stubProvider{name: "epochal"}
				exa := &stubProvider{name: "exa", fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
					return provider.SearchOutput{Answer: "exa answer"}, nil
				}}
				agg := search.NewAggregator([]provider.SearchProvider{epochal, exa}, search.Options{
					Timeout:  time.Second,
					Priority: []string{"epochal", "exa"},
				})
				resp, err := agg.Search(context.Background(), tc.req)
				if err != nil {
					t.Fatalf("Search() error = %v", err)
				}
				if resp.ProviderUsed != tc.wantProvider || resp.Answer != "" {
					t.Fatalf("response provider/answer = %q/%q, want %q/empty", resp.ProviderUsed, resp.Answer, tc.wantProvider)
				}
				if epochal.Calls() != 1 || exa.Calls() != 0 {
					t.Fatalf("calls epochal=%d exa=%d, want 1/0", epochal.Calls(), exa.Calls())
				}
			})
		}
	})

	t.Run("enrichment failure keeps primary results with empty answer", func(t *testing.T) {
		t.Parallel()
		epochal := &stubProvider{name: "epochal", fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
			return provider.SearchOutput{Results: []provider.SearchResult{fullResult("https://epochal.test/page", "Epochal")}}, nil
		}}
		exa := &stubProvider{name: "exa", fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
			return provider.SearchOutput{}, errors.New("exa enrichment down")
		}}
		agg := search.NewAggregator([]provider.SearchProvider{epochal, exa}, search.Options{
			Timeout:  time.Second,
			Priority: []string{"epochal", "exa"},
		})
		resp, err := agg.Search(context.Background(), search.Request{Query: "population of Tokyo"})
		if err != nil {
			t.Fatalf("Search() error = %v", err)
		}
		if resp.ProviderUsed != "epochal" || resp.Answer != "" {
			t.Fatalf("response provider/answer = %q/%q, want epochal/empty", resp.ProviderUsed, resp.Answer)
		}
		if len(resp.Results) != 1 || resp.Results[0].URL != "https://epochal.test/page" {
			t.Fatalf("results = %+v, want primary epochal result preserved", resp.Results)
		}
		if len(resp.ProviderErrors) != 0 {
			t.Fatalf("ProviderErrors = %+v, want none for enrichment failure", resp.ProviderErrors)
		}
		if epochal.Calls() != 1 || exa.Calls() != 1 {
			t.Fatalf("calls epochal=%d exa=%d, want 1/1", epochal.Calls(), exa.Calls())
		}
	})

	t.Run("concise response skips enrichment", func(t *testing.T) {
		t.Parallel()
		epochal := &stubProvider{name: "epochal", fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
			return provider.SearchOutput{Results: []provider.SearchResult{fullResult("https://epochal.test/page", "Epochal")}}, nil
		}}
		exa := &stubProvider{name: "exa", fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
			return provider.SearchOutput{Answer: "exa answer"}, nil
		}}
		agg := search.NewAggregator([]provider.SearchProvider{epochal, exa}, search.Options{
			Timeout:  time.Second,
			Priority: []string{"epochal", "exa"},
		})
		resp, err := agg.Search(context.Background(), search.Request{
			Query:          "population of Tokyo",
			ResponseFormat: "concise",
			IncludeAnswer:  new(true),
		})
		if err != nil {
			t.Fatalf("Search() error = %v", err)
		}
		if resp.ProviderUsed != "epochal" || resp.Answer != "" {
			t.Fatalf("response provider/answer = %q/%q, want epochal/empty", resp.ProviderUsed, resp.Answer)
		}
		if epochal.Calls() != 1 || exa.Calls() != 0 {
			t.Fatalf("calls epochal=%d exa=%d, want 1/0", epochal.Calls(), exa.Calls())
		}
		if queries := epochal.Queries(); len(queries) != 1 || queries[0].IncludeAnswer {
			t.Fatalf("epochal queries = %+v, want one query with IncludeAnswer false", queries)
		}
	})

	t.Run("primary answer prevents enrichment", func(t *testing.T) {
		t.Parallel()
		exa := &stubProvider{name: "exa", fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
			return provider.SearchOutput{
				Results: []provider.SearchResult{fullResult("https://exa.test/page", "Exa")},
				Answer:  "primary answer",
			}, nil
		}}
		tavily := &stubProvider{name: "tavily", fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
			return provider.SearchOutput{Answer: "tavily answer"}, nil
		}}
		agg := search.NewAggregator([]provider.SearchProvider{exa, tavily}, search.Options{
			Timeout:  time.Second,
			Priority: []string{"exa", "tavily"},
		})
		resp, err := agg.Search(context.Background(), search.Request{Query: "population of Tokyo"})
		if err != nil {
			t.Fatalf("Search() error = %v", err)
		}
		if resp.ProviderUsed != "exa" || resp.Answer != "primary answer" {
			t.Fatalf("response provider/answer = %q/%q, want exa/primary answer", resp.ProviderUsed, resp.Answer)
		}
		if exa.Calls() != 1 || tavily.Calls() != 0 {
			t.Fatalf("calls exa=%d tavily=%d, want 1/0", exa.Calls(), tavily.Calls())
		}
	})
}

func TestSearchAnswersIgnoreWhitespaceOnly(t *testing.T) {
	t.Parallel()

	t.Run("single explicit treats whitespace answer as empty", func(t *testing.T) {
		t.Parallel()
		stub := &stubProvider{name: "tavily", fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
			return provider.SearchOutput{
				Results: []provider.SearchResult{fullResult("https://tavily.test/a", "Tavily")},
				Answer:  " \n\t ",
			}, nil
		}}
		agg := search.NewAggregator([]provider.SearchProvider{stub}, search.Options{Timeout: time.Second})
		resp, err := agg.Search(context.Background(), search.Request{Query: "q", Provider: "tavily"})
		if err != nil {
			t.Fatalf("Search() error = %v", err)
		}
		if resp.Answer != "" {
			t.Fatalf("Answer = %q, want empty for whitespace-only provider answer", resp.Answer)
		}
	})

	t.Run("single auto enrichment replaces whitespace primary answer", func(t *testing.T) {
		t.Parallel()
		exa := &stubProvider{name: "exa", fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
			return provider.SearchOutput{
				Results: []provider.SearchResult{fullResult("https://exa.test/a", "Exa")},
				Answer:  "   ",
			}, nil
		}}
		tavily := &stubProvider{name: "tavily", fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
			return provider.SearchOutput{
				Results: []provider.SearchResult{fullResult("https://tavily.test/a", "Tavily")},
				Answer:  "tavily answer",
			}, nil
		}}
		agg := search.NewAggregator([]provider.SearchProvider{exa, tavily}, search.Options{
			Timeout:  time.Second,
			Priority: []string{"exa", "tavily"},
		})
		resp, err := agg.Search(context.Background(), search.Request{Query: "population of Tokyo"})
		if err != nil {
			t.Fatalf("Search() error = %v", err)
		}
		if resp.ProviderUsed != "exa" || resp.Answer != "tavily answer" {
			t.Fatalf("response provider/answer = %q/%q, want exa/tavily answer", resp.ProviderUsed, resp.Answer)
		}
	})

	t.Run("explicit plural skips whitespace answer", func(t *testing.T) {
		t.Parallel()
		tavily := &stubProvider{name: "tavily", fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
			return provider.SearchOutput{
				Results: []provider.SearchResult{fullResult("https://tavily.test/a", "Tavily")},
				Answer:  "  \n",
			}, nil
		}}
		exa := &stubProvider{name: "exa", fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
			return provider.SearchOutput{
				Results: []provider.SearchResult{fullResult("https://exa.test/a", "Exa")},
				Answer:  "exa answer",
			}, nil
		}}
		agg := search.NewAggregator([]provider.SearchProvider{tavily, exa}, search.Options{
			Timeout:  time.Second,
			Priority: []string{"tavily", "exa"},
		})
		resp, err := agg.Search(context.Background(), search.Request{Query: "q", Providers: []string{"tavily", "exa"}})
		if err != nil {
			t.Fatalf("Search() error = %v", err)
		}
		if resp.ProviderUsed != "blended(tavily+exa)" || resp.Answer != "exa answer" {
			t.Fatalf("response provider/answer = %q/%q, want blended(tavily+exa)/exa answer", resp.ProviderUsed, resp.Answer)
		}
	})

	t.Run("blend skips whitespace answer", func(t *testing.T) {
		t.Parallel()
		tavily := &stubProvider{name: "tavily", fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
			return provider.SearchOutput{
				Results: []provider.SearchResult{fullResult("https://tavily.test/a", "Tavily")},
				Answer:  "   ",
			}, nil
		}}
		exa := &stubProvider{name: "exa", fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
			return provider.SearchOutput{
				Results: []provider.SearchResult{fullResult("https://exa.test/a", "Exa")},
				Answer:  "exa answer",
			}, nil
		}}
		agg := search.NewAggregator([]provider.SearchProvider{tavily, exa}, search.Options{
			Timeout:  time.Second,
			Priority: []string{"tavily", "exa"},
		})
		resp, err := agg.Search(context.Background(), search.Request{Query: "population of Tokyo", Mode: "docs"})
		if err != nil {
			t.Fatalf("Search() error = %v", err)
		}
		if resp.ProviderUsed != "blended(tavily+exa)" || resp.Answer != "exa answer" {
			t.Fatalf("response provider/answer = %q/%q, want blended(tavily+exa)/exa answer", resp.ProviderUsed, resp.Answer)
		}
	})

	t.Run("max skips whitespace answer", func(t *testing.T) {
		t.Parallel()
		tavily := &stubProvider{name: "tavily", fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
			return provider.SearchOutput{
				Results: []provider.SearchResult{fullResult("https://tavily.test/a", "Tavily")},
				Answer:  " \t\n ",
			}, nil
		}}
		exa := &stubProvider{name: "exa", fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
			return provider.SearchOutput{
				Results: []provider.SearchResult{fullResult("https://exa.test/a", "Exa")},
				Answer:  "exa answer",
			}, nil
		}}
		agg := search.NewAggregator([]provider.SearchProvider{tavily, exa}, search.Options{
			Timeout:  time.Second,
			Priority: []string{"tavily", "exa"},
		})
		resp, err := agg.Search(context.Background(), search.Request{Query: "q", Strategy: "max"})
		if err != nil {
			t.Fatalf("Search() error = %v", err)
		}
		if resp.ProviderUsed != "max(tavily+exa)" || resp.Answer != "exa answer" {
			t.Fatalf("response provider/answer = %q/%q, want max(tavily+exa)/exa answer", resp.ProviderUsed, resp.Answer)
		}
	})
}

func TestSearchParamsPropagationToProviderQuery(t *testing.T) {
	t.Parallel()
	stub := &stubProvider{name: "tavily"}
	agg := search.NewAggregator([]provider.SearchProvider{stub}, search.Options{Timeout: time.Second})
	resp, err := agg.Search(context.Background(), search.Request{
		Query:          "  spaced query  ",
		Mode:           "news",
		Intent:         "comparison",
		Strategy:       "verify",
		Providers:      []string{"tavily"},
		MaxResults:     7,
		IncludeDomains: provider.StringList{"include.test"},
		ExcludeDomains: provider.StringList{"exclude.test"},
		FromDate:       "2025-01-01",
		ToDate:         "2025-12-31",
		TimeRange:      "week",
		Country:        "US",
		ExactMatch:     true,
		SearchDepth:    "advanced",
		IncludeContent: true,
		IncludeAnswer:  new(false),
		ResponseFormat: "json",
		ForceFresh:     true,
	})
	if err != nil {
		t.Fatalf("Search() error = %v", err)
	}
	if resp.Query != "spaced query" {
		t.Fatalf("response Query = %q, want trimmed query", resp.Query)
	}
	queries := stub.Queries()
	if len(queries) != 1 {
		t.Fatalf("queries = %d, want 1", len(queries))
	}
	q := queries[0]
	if q.Query != "spaced query" || q.MaxResults != 7 || q.Mode != "news" ||
		q.Intent != "comparison" || q.Strategy != "verify" {
		t.Fatalf("query basics = %+v", q)
	}
	if !slices.Equal(q.IncludeDomains, []string{"include.test"}) ||
		!slices.Equal(q.ExcludeDomains, []string{"exclude.test"}) {
		t.Fatalf("filters = include:%v exclude:%v",
			q.IncludeDomains, q.ExcludeDomains)
	}
	if q.FromDate != "2025-01-01" || q.ToDate != "2025-12-31" || q.TimeRange != "week" ||
		q.Country != "US" || !q.ExactMatch || q.SearchDepth != "advanced" {
		t.Fatalf("search params = %+v", q)
	}
	if !q.ForceFresh || !q.IncludeContent || q.IncludeAnswer {
		t.Fatalf("flags ForceFresh=%v IncludeContent=%v IncludeAnswer=%v, want true true false",
			q.ForceFresh, q.IncludeContent, q.IncludeAnswer)
	}
	if q.TavilyTopic != "news" || !slices.Equal(q.FirecrawlSources, []string{"news"}) {
		t.Fatalf("routing fields topic=%q firecrawlSources=%v", q.TavilyTopic, q.FirecrawlSources)
	}
}

func TestSearchIncludeContentPropagation(t *testing.T) {
	t.Parallel()

	t.Run("explicit provider includes content", func(t *testing.T) {
		t.Parallel()
		stub := &stubProvider{name: "tavily"}
		agg := search.NewAggregator([]provider.SearchProvider{stub}, search.Options{Timeout: time.Second})
		_, err := agg.Search(context.Background(), search.Request{Query: "q", Provider: "tavily", IncludeContent: true})
		if err != nil {
			t.Fatalf("Search() error = %v", err)
		}
		queries := stub.Queries()
		if len(queries) != 1 || !queries[0].IncludeContent {
			t.Fatalf("queries = %+v, want IncludeContent true", queries)
		}
	})

	t.Run("auto single route includes content", func(t *testing.T) {
		t.Parallel()
		stub := &stubProvider{name: "tavily"}
		agg := search.NewAggregator([]provider.SearchProvider{stub}, search.Options{Timeout: time.Second})
		resp, err := agg.Search(context.Background(), search.Request{Query: "q", IncludeContent: true})
		if err != nil {
			t.Fatalf("Search() error = %v", err)
		}
		if resp.ProviderUsed != "tavily" {
			t.Fatalf("ProviderUsed = %q, want tavily", resp.ProviderUsed)
		}
		queries := stub.Queries()
		if len(queries) != 1 || !queries[0].IncludeContent {
			t.Fatalf("queries = %+v, want IncludeContent true", queries)
		}
	})

	t.Run("blend legs request content for capable providers", func(t *testing.T) {
		t.Parallel()
		tavily := &stubProvider{name: "tavily"}
		firecrawl := &stubProvider{name: "firecrawl"}
		agg := search.NewAggregator([]provider.SearchProvider{tavily, firecrawl}, search.Options{
			Timeout:  time.Second,
			Priority: []string{"tavily", "firecrawl"},
		})
		resp, err := agg.Search(context.Background(), search.Request{
			Query:          "population of Tokyo",
			Mode:           "docs",
			IncludeContent: true,
		})
		if err != nil {
			t.Fatalf("Search() error = %v", err)
		}
		if resp.ProviderUsed != "blended(tavily+firecrawl)" {
			t.Fatalf("ProviderUsed = %q, want blend", resp.ProviderUsed)
		}
		for _, stub := range []*stubProvider{tavily, firecrawl} {
			queries := stub.Queries()
			if len(queries) != 1 {
				t.Fatalf("%s queries = %d, want 1", stub.Name(), len(queries))
			}
			if !queries[0].IncludeContent {
				t.Fatalf("%s query IncludeContent = false, want true for capable blend leg", stub.Name())
			}
		}
	})

	t.Run("blend legs skip content for incapable providers", func(t *testing.T) {
		t.Parallel()
		tavily := &stubProvider{name: "tavily"}
		arxiv := &stubProvider{name: "arxiv"}
		agg := search.NewAggregator([]provider.SearchProvider{tavily, arxiv}, search.Options{
			Timeout:  time.Second,
			Priority: []string{"tavily", "arxiv"},
		})
		if _, err := agg.Search(context.Background(), search.Request{
			Query:          "population of Tokyo",
			Providers:      []string{"tavily", "arxiv"},
			IncludeContent: true,
		}); err != nil {
			t.Fatalf("Search() error = %v", err)
		}
		if qs := tavily.Queries(); len(qs) != 1 || !qs[0].IncludeContent {
			t.Fatalf("tavily queries = %+v, want IncludeContent true", qs)
		}
		if qs := arxiv.Queries(); len(qs) != 1 || qs[0].IncludeContent {
			t.Fatalf("arxiv queries = %+v, want IncludeContent false", qs)
		}
	})
}

func TestSearchRoutingIntentAndStrategy(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name         string
		query        string
		mode         string
		intent       string
		strategy     string
		providers    []string
		wantIntent   string
		wantStrategy string
		wantProvider string
		wantTopic    string
		wantCats     []string
	}{
		{name: "news query", query: "latest AI news", providers: []string{"tavily"}, wantIntent: "news", wantStrategy: "fast", wantProvider: "tavily", wantTopic: "news"},
		{name: "news negative breaking change", query: "latest breaking change in Go", providers: []string{"tavily"}, wantIntent: "factual", wantStrategy: "fast", wantProvider: "tavily", wantTopic: "general"},
		{name: "news negative update npm", query: "update npm packages", providers: []string{"tavily"}, wantIntent: "factual", wantStrategy: "fast", wantProvider: "tavily", wantTopic: "general"},
		{name: "comparison verify", query: "React vs Vue", providers: []string{"tavily"}, wantIntent: "comparison", wantStrategy: "verify", wantProvider: "tavily", wantTopic: "general"},
		{name: "tutorial balanced", query: "how to configure Docker", providers: []string{"tavily"}, wantIntent: "tutorial", wantStrategy: "balanced", wantProvider: "tavily", wantTopic: "general"},
		{name: "resource balanced", query: "Stripe API pricing", providers: []string{"tavily"}, wantIntent: "resource", wantStrategy: "balanced", wantProvider: "tavily", wantTopic: "general"},
		{name: "status topic news", query: "service status outage", providers: []string{"tavily"}, wantIntent: "status", wantStrategy: "fast", wantProvider: "tavily", wantTopic: "news"},
		{name: "exploratory verify", query: "why did the ecosystem shift to Rust", providers: []string{"tavily"}, wantIntent: "exploratory", wantStrategy: "verify", wantProvider: "tavily", wantTopic: "general"},
		{name: "default factual fast", query: "population of Tokyo", providers: []string{"tavily"}, wantIntent: "factual", wantStrategy: "fast", wantProvider: "tavily", wantTopic: "general"},
		{name: "mode news", query: "population of Tokyo", mode: "news", providers: []string{"tavily"}, wantIntent: "news", wantStrategy: "fast", wantProvider: "tavily", wantTopic: "news"},
		{name: "mode docs", query: "population of Tokyo", mode: "docs", providers: []string{"tavily"}, wantIntent: "resource", wantStrategy: "balanced", wantProvider: "tavily", wantTopic: "general"},
		{name: "mode github", query: "population of Tokyo", mode: "github", providers: []string{"tavily"}, wantIntent: "resource", wantStrategy: "balanced", wantProvider: "tavily", wantTopic: "general", wantCats: []string{"developer"}},
		{name: "mode pdf", query: "population of Tokyo", mode: "pdf", providers: []string{"tavily"}, wantIntent: "resource", wantStrategy: "balanced", wantProvider: "tavily", wantTopic: "general", wantCats: []string{"pdf"}},
		{name: "mode research deep", query: "population of Tokyo", mode: "research", providers: []string{"tavily"}, wantIntent: "exploratory", wantStrategy: "deep", wantProvider: "tavily", wantTopic: "general"},
		{name: "explicit intent wins", query: "latest AI news", intent: "tutorial", providers: []string{"tavily"}, wantIntent: "tutorial", wantStrategy: "balanced", wantProvider: "tavily", wantTopic: "general"},
		{name: "explicit strategy wins", query: "population of Tokyo", strategy: "deep", providers: []string{"tavily"}, wantIntent: "factual", wantStrategy: "deep", wantProvider: "tavily", wantTopic: "general"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			stubs := make(map[string]*stubProvider, len(tc.providers))
			provs := make([]provider.SearchProvider, 0, len(tc.providers))
			for _, name := range tc.providers {
				stub := &stubProvider{name: name}
				stubs[name] = stub
				provs = append(provs, stub)
			}
			agg := search.NewAggregator(provs, search.Options{Timeout: time.Second})
			resp, err := agg.Search(context.Background(), search.Request{
				Query:    tc.query,
				Mode:     tc.mode,
				Intent:   tc.intent,
				Strategy: tc.strategy,
			})
			if err != nil {
				t.Fatalf("Search() error = %v", err)
			}
			if resp.ProviderUsed != tc.wantProvider {
				t.Fatalf("ProviderUsed = %q, want %q", resp.ProviderUsed, tc.wantProvider)
			}
			if resp.RouteDebug == nil {
				t.Fatal("RouteDebug = nil")
			}
			if resp.RouteDebug.Intent != tc.wantIntent || resp.RouteDebug.Strategy != tc.wantStrategy {
				t.Fatalf("RouteDebug = %+v, want intent=%q strategy=%q", resp.RouteDebug, tc.wantIntent, tc.wantStrategy)
			}
			stub := stubs[tc.wantProvider]
			if stub == nil {
				t.Fatalf("missing stub for provider %q", tc.wantProvider)
			}
			if stub.Calls() != 1 {
				t.Fatalf("%s calls = %d, want 1", tc.wantProvider, stub.Calls())
			}
			q := stub.Queries()[0]
			if q.Intent != tc.wantIntent || q.Strategy != tc.wantStrategy {
				t.Fatalf("query intent/strategy = %q/%q, want %q/%q", q.Intent, q.Strategy, tc.wantIntent, tc.wantStrategy)
			}
			if q.TavilyTopic != tc.wantTopic {
				t.Fatalf("TavilyTopic = %q, want %q", q.TavilyTopic, tc.wantTopic)
			}
			if !slices.Equal(q.FirecrawlCategories, tc.wantCats) {
				t.Fatalf("FirecrawlCategories = %v, want %v", q.FirecrawlCategories, tc.wantCats)
			}
		})
	}
}

func TestSearchContentRoutingAndFields(t *testing.T) {
	t.Parallel()

	t.Run("only firecrawl selects firecrawl with categories", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			mode     string
			wantCats []string
		}{
			{mode: "docs", wantCats: nil},
			{mode: "github", wantCats: []string{"developer"}},
			{mode: "pdf", wantCats: []string{"pdf"}},
		}
		for _, tc := range cases {
			t.Run(tc.mode, func(t *testing.T) {
				t.Parallel()
				stub := &stubProvider{name: "firecrawl"}
				agg := search.NewAggregator([]provider.SearchProvider{stub}, search.Options{Timeout: time.Second})
				resp, err := agg.Search(context.Background(), search.Request{Query: "population of Tokyo", Mode: tc.mode})
				if err != nil {
					t.Fatalf("Search() error = %v", err)
				}
				if resp.ProviderUsed != "firecrawl" {
					t.Fatalf("ProviderUsed = %q, want firecrawl", resp.ProviderUsed)
				}
				if resp.RouteDebug == nil || resp.RouteDebug.Intent != "resource" || resp.RouteDebug.Strategy != "balanced" {
					t.Fatalf("RouteDebug = %+v, want resource/balanced", resp.RouteDebug)
				}
				queries := stub.Queries()
				if len(queries) != 1 {
					t.Fatalf("queries = %d, want 1", len(queries))
				}
				q := queries[0]
				if q.Mode != tc.mode || q.Intent != "resource" || q.Strategy != "balanced" {
					t.Fatalf("query = %+v", q)
				}
				if !slices.Equal(q.FirecrawlCategories, tc.wantCats) {
					t.Fatalf("FirecrawlCategories = %v, want %v", q.FirecrawlCategories, tc.wantCats)
				}
				if !slices.Equal(q.FirecrawlSources, []string{"web"}) {
					t.Fatalf("FirecrawlSources = %v, want [web]", q.FirecrawlSources)
				}
			})
		}
	})

	t.Run("explicit tavily news topic", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			name  string
			mode  string
			query string
		}{
			{name: "mode news", mode: "news", query: "q"},
			{name: "status intent", query: "service status outage"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				stub := &stubProvider{name: "tavily"}
				agg := search.NewAggregator([]provider.SearchProvider{stub}, search.Options{Timeout: time.Second})
				resp, err := agg.Search(context.Background(), search.Request{
					Query:    tc.query,
					Mode:     tc.mode,
					Provider: "tavily",
				})
				if err != nil {
					t.Fatalf("Search() error = %v", err)
				}
				if resp.ProviderUsed != "tavily" {
					t.Fatalf("ProviderUsed = %q, want tavily", resp.ProviderUsed)
				}
				queries := stub.Queries()
				if len(queries) != 1 {
					t.Fatalf("queries = %d, want 1", len(queries))
				}
				if queries[0].TavilyTopic != "news" {
					t.Fatalf("TavilyTopic = %q, want news", queries[0].TavilyTopic)
				}
			})
		}
	})

	t.Run("explicit firecrawl categories", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			mode     string
			wantCats []string
		}{
			{mode: "docs", wantCats: nil},
			{mode: "github", wantCats: []string{"developer"}},
			{mode: "pdf", wantCats: []string{"pdf"}},
		}
		for _, tc := range cases {
			t.Run(tc.mode, func(t *testing.T) {
				t.Parallel()
				stub := &stubProvider{name: "firecrawl"}
				agg := search.NewAggregator([]provider.SearchProvider{stub}, search.Options{Timeout: time.Second})
				resp, err := agg.Search(context.Background(), search.Request{
					Query:    "q",
					Mode:     tc.mode,
					Provider: "firecrawl",
				})
				if err != nil {
					t.Fatalf("Search() error = %v", err)
				}
				if resp.ProviderUsed != "firecrawl" {
					t.Fatalf("ProviderUsed = %q, want firecrawl", resp.ProviderUsed)
				}
				queries := stub.Queries()
				if len(queries) != 1 || !slices.Equal(queries[0].FirecrawlCategories, tc.wantCats) {
					t.Fatalf("queries = %+v, want categories %v", queries, tc.wantCats)
				}
			})
		}
	})
}

func TestSearchFallbackWhenTavilyUnconfigured(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name      string
		providers []string
		want      string
	}{
		{name: "exa only", providers: []string{"exa"}, want: "exa"},
		{name: "firecrawl only", providers: []string{"firecrawl"}, want: "firecrawl"},
		{name: "candidate order prefers epochal", providers: []string{"exa", "epochal"}, want: "epochal"},
		{name: "candidate order prefers exa over firecrawl", providers: []string{"firecrawl", "exa"}, want: "exa"},
		{name: "candidate order prefers firecrawl over parallel", providers: []string{"parallel", "firecrawl"}, want: "firecrawl"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			stubs := make(map[string]*stubProvider, len(tc.providers))
			provs := make([]provider.SearchProvider, 0, len(tc.providers))
			for _, name := range tc.providers {
				stub := &stubProvider{name: name}
				stubs[name] = stub
				provs = append(provs, stub)
			}
			agg := search.NewAggregator(provs, search.Options{Timeout: time.Second})
			resp, err := agg.Search(context.Background(), search.Request{Query: "population of Tokyo", IncludeAnswer: new(false)})
			if err != nil {
				t.Fatalf("Search() error = %v", err)
			}
			if resp.ProviderUsed != tc.want {
				t.Fatalf("ProviderUsed = %q, want %q", resp.ProviderUsed, tc.want)
			}
			for name, stub := range stubs {
				wantCalls := 0
				if name == tc.want {
					wantCalls = 1
				}
				if stub.Calls() != wantCalls {
					t.Fatalf("%s calls = %d, want %d", name, stub.Calls(), wantCalls)
				}
			}
		})
	}

	t.Run("default query follows registry priority order", func(t *testing.T) {
		t.Parallel()
		exa := &stubProvider{name: "exa"}
		tavily := &stubProvider{name: "tavily"}
		agg := search.NewAggregator([]provider.SearchProvider{exa, tavily}, search.Options{Timeout: time.Second})
		resp, err := agg.Search(context.Background(), search.Request{Query: "population of Tokyo", IncludeAnswer: new(false)})
		if err != nil {
			t.Fatalf("Search() error = %v", err)
		}
		if resp.ProviderUsed != "exa" {
			t.Fatalf("ProviderUsed = %q, want exa", resp.ProviderUsed)
		}
		if exa.Calls() != 1 || tavily.Calls() != 0 {
			t.Fatalf("calls exa=%d tavily=%d, want 1 and 0", exa.Calls(), tavily.Calls())
		}
	})
}

func TestSearchExplicitProviderSelection(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name         string
		provider     string
		stubName     string
		mode         string
		wantProvider string
		wantTopic    string
		wantCats     []string
	}{
		{name: "tavily", provider: "tavily", stubName: "tavily", wantProvider: "tavily", wantTopic: "general"},
		{name: "firecrawl", provider: "firecrawl", stubName: "firecrawl", mode: "docs", wantProvider: "firecrawl", wantTopic: "general"},
		{name: "exa", provider: "exa", stubName: "exa", wantProvider: "exa", wantTopic: "general"},
		{name: "epochal", provider: "epochal", stubName: "epochal", wantProvider: "epochal", wantTopic: "general"},
		{name: "you", provider: "you", stubName: "you", wantProvider: "you", wantTopic: "general"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			stub := &stubProvider{name: tc.stubName}
			agg := search.NewAggregator([]provider.SearchProvider{stub}, search.Options{Timeout: time.Second})
			resp, err := agg.Search(context.Background(), search.Request{
				Query:    "q",
				Mode:     tc.mode,
				Provider: tc.provider,
			})
			if err != nil {
				t.Fatalf("Search() error = %v", err)
			}
			if resp.ProviderUsed != tc.wantProvider {
				t.Fatalf("ProviderUsed = %q, want %q", resp.ProviderUsed, tc.wantProvider)
			}
			if resp.RouteDebug == nil {
				t.Fatal("RouteDebug = nil")
			}
			if stub.Calls() != 1 {
				t.Fatalf("%s calls = %d, want 1", tc.stubName, stub.Calls())
			}
			q := stub.Queries()[0]
			if q.TavilyTopic != tc.wantTopic {
				t.Fatalf("TavilyTopic = %q, want %q", q.TavilyTopic, tc.wantTopic)
			}
			if !slices.Equal(q.FirecrawlCategories, tc.wantCats) {
				t.Fatalf("FirecrawlCategories = %v, want %v", q.FirecrawlCategories, tc.wantCats)
			}
		})
	}
}

func TestSearchExplicitProvidersFanOut(t *testing.T) {
	t.Parallel()

	t.Run("weighted RRF fan-out", func(t *testing.T) {
		t.Parallel()
		tavily := &stubProvider{name: "tavily", fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
			return provider.SearchOutput{Results: []provider.SearchResult{
				{URL: "https://shared.test/page?utm_source=t", Title: "T Shared", Snippet: fullQualitySnippet},
				{URL: "https://t-only.test/x", Title: "T Only", Snippet: fullQualitySnippet},
			}}, nil
		}}
		firecrawl := &stubProvider{name: "firecrawl", fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
			return provider.SearchOutput{Results: []provider.SearchResult{
				{URL: "https://SHARED.test/page/", Title: "F Shared", Snippet: fullQualitySnippet, Content: strings.Repeat("f", 50)},
				{URL: "https://f-only.test/y", Title: "F Only", Snippet: fullQualitySnippet},
			}}, nil
		}}
		agg := search.NewAggregator([]provider.SearchProvider{tavily, firecrawl}, search.Options{
			Timeout:  time.Second,
			Priority: []string{"tavily", "firecrawl"},
		})
		// Request order differs from priority order; priority order drives weight/order.
		resp, err := agg.Search(context.Background(), search.Request{
			Query:     "q",
			Providers: []string{"firecrawl", "tavily"},
		})
		if err != nil {
			t.Fatalf("Search() error = %v", err)
		}
		if resp.ProviderUsed != "blended(tavily+firecrawl)" {
			t.Fatalf("ProviderUsed = %q, want blended(tavily+firecrawl)", resp.ProviderUsed)
		}
		if len(resp.Results) != 3 {
			t.Fatalf("results = %+v, want 3", resp.Results)
		}
		if resp.Results[0].Title != "F Shared" {
			t.Fatalf("shared result = %+v, want richer F Shared", resp.Results[0])
		}
		if resp.Results[0].Provider != "tavily" ||
			resp.Results[0].Corroboration != 2 ||
			!slices.Equal(resp.Results[0].CorroboratedBy, []string{"tavily", "firecrawl"}) {
			t.Fatalf("shared attribution = %+v", resp.Results[0])
		}
		assertScore(t, "explicit shared", resp.Results[0].Score, 1.70/60)
		if resp.Results[1].Title != "T Only" || resp.Results[2].Title != "F Only" {
			t.Fatalf("order = %v, want T Only then F Only", []string{resp.Results[1].Title, resp.Results[2].Title})
		}
		assertScore(t, "explicit t-only", resp.Results[1].Score, 1.0/61)
		assertScore(t, "explicit f-only", resp.Results[2].Score, 0.7/61)
		if tavily.Calls() != 1 || firecrawl.Calls() != 1 {
			t.Fatalf("calls tavily=%d firecrawl=%d, want both 1", tavily.Calls(), firecrawl.Calls())
		}
	})

	t.Run("case-insensitive provider filter ignores blanks", func(t *testing.T) {
		t.Parallel()
		alpha := &stubProvider{name: "alpha"}
		beta := &stubProvider{name: "beta"}
		agg := search.NewAggregator([]provider.SearchProvider{alpha, beta}, search.Options{Timeout: time.Second})
		resp, err := agg.Search(context.Background(), search.Request{
			Query:     "q",
			Providers: []string{" ALPHA ", "", "   "},
		})
		if err != nil {
			t.Fatalf("Search() error = %v", err)
		}
		if resp.ProviderUsed != "blended(alpha)" {
			t.Fatalf("ProviderUsed = %q, want blended(alpha)", resp.ProviderUsed)
		}
		if alpha.Calls() != 1 || beta.Calls() != 0 {
			t.Fatalf("calls alpha=%d beta=%d, want alpha=1 beta=0", alpha.Calls(), beta.Calls())
		}
	})

	t.Run("partial failure records provider error", func(t *testing.T) {
		t.Parallel()
		tavily := &stubProvider{name: "tavily", fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
			return provider.SearchOutput{Results: []provider.SearchResult{fullResult("https://t.test", "T")}}, nil
		}}
		firecrawl := &stubProvider{name: "firecrawl", fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
			return provider.SearchOutput{}, errors.New("fc\nboom")
		}}
		agg := search.NewAggregator([]provider.SearchProvider{tavily, firecrawl}, search.Options{Timeout: time.Second})
		resp, err := agg.Search(context.Background(), search.Request{
			Query:     "q",
			Providers: []string{"tavily", "firecrawl"},
		})
		if err != nil {
			t.Fatalf("Search() error = %v, want partial success", err)
		}
		if len(resp.Results) != 1 || resp.Results[0].URL != "https://t.test" {
			t.Fatalf("results = %+v, want tavily result", resp.Results)
		}
		if len(resp.ProviderErrors) != 1 || resp.ProviderErrors[0] != (search.ProviderError{Provider: "firecrawl", Message: "fc boom", Error: "fc boom", Code: provider.ErrorCodeUnknown, DocsURL: provider.ErrorsDocsURL + "#unknown"}) {
			t.Fatalf("ProviderErrors = %+v", resp.ProviderErrors)
		}
	})

	t.Run("all providers failing returns AllFailedError", func(t *testing.T) {
		t.Parallel()
		tavily := &stubProvider{name: "tavily", fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
			return provider.SearchOutput{}, errors.New("t\nfail")
		}}
		firecrawl := &stubProvider{name: "firecrawl", fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
			return provider.SearchOutput{}, errors.New("f\tfail")
		}}
		agg := search.NewAggregator([]provider.SearchProvider{tavily, firecrawl}, search.Options{
			Timeout:  time.Second,
			Priority: []string{"tavily", "firecrawl"},
		})
		resp, err := agg.Search(context.Background(), search.Request{
			Query:     "q",
			Providers: []string{"tavily", "firecrawl"},
		})
		if resp != nil {
			t.Fatalf("response = %+v, want nil", resp)
		}
		var allFailed *search.AllFailedError
		if !errors.As(err, &allFailed) {
			t.Fatalf("error = %v, want *AllFailedError", err)
		}
		if len(allFailed.Errors) != 2 ||
			allFailed.Errors[0] != (search.ProviderError{Provider: "tavily", Message: "t fail", Error: "t fail", Code: provider.ErrorCodeUnknown, DocsURL: provider.ErrorsDocsURL + "#unknown"}) ||
			allFailed.Errors[1] != (search.ProviderError{Provider: "firecrawl", Message: "f fail", Error: "f fail", Code: provider.ErrorCodeUnknown, DocsURL: provider.ErrorsDocsURL + "#unknown"}) {
			t.Fatalf("errors = %+v", allFailed.Errors)
		}
	})
}

func TestSearchSocialModeRejected(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	tavily := &stubProvider{name: "tavily", fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
		calls.Add(1)
		return provider.SearchOutput{}, nil
	}}
	agg := search.NewAggregator([]provider.SearchProvider{tavily}, search.Options{Timeout: time.Second})
	req := search.Request{Query: "q", Mode: "social"}

	resp, err := agg.Search(context.Background(), req)
	if resp != nil {
		t.Fatalf("Search() response = %+v, want nil", resp)
	}
	var unknown *search.UnknownProviderError
	if !errors.As(err, &unknown) || unknown.Name != "social" {
		t.Fatalf("Search() error = %v, want UnknownProviderError social", err)
	}

	exp, err := agg.Explain(context.Background(), req)
	if exp != nil {
		t.Fatalf("Explain() = %+v, want nil", exp)
	}
	if !errors.As(err, &unknown) || unknown.Name != "social" {
		t.Fatalf("Explain() error = %v, want UnknownProviderError social", err)
	}
	if calls.Load() != 0 {
		t.Fatalf("provider calls = %d, want 0", calls.Load())
	}
}

func TestSearchBalancedBlend(t *testing.T) {
	t.Parallel()

	t.Run("RRF answer first leg and citation dedupe", func(t *testing.T) {
		t.Parallel()
		tavily := &stubProvider{name: "tavily", fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
			return provider.SearchOutput{
				Results: []provider.SearchResult{
					{URL: "https://shared.test/story?utm_source=t", Title: "Shared T", Snippet: "Consensus protocols coordinate replicated state across distributed servers."},
					{URL: "https://tavily-only.test/marine", Title: "Tavily Unique", Snippet: "Marine biology studies coral reef ecosystems in tropical waters."},
				},
				Answer: "tavily answer",
				Citations: []provider.Citation{
					{Title: "Tavily Citation", URL: "https://tavily-only.test/marine"},
				},
			}, nil
		}}
		firecrawl := &stubProvider{name: "firecrawl", fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
			return provider.SearchOutput{
				Results: []provider.SearchResult{
					{URL: "https://SHARED.test/story/", Title: "Shared F", Snippet: "Consensus protocols coordinate replicated state across distributed servers with more detail."},
					{URL: "https://firecrawl-only.test/arch", Title: "Firecrawl Unique", Snippet: "Medieval architecture features stone vaults and flying buttresses."},
				},
				Answer: "firecrawl answer",
				Citations: []provider.Citation{
					{Title: "Dup Citation", URL: "https://tavily-only.test/marine/"},
					{Title: "Firecrawl Citation", URL: "https://firecrawl-only.test/arch"},
				},
			}, nil
		}}
		agg := search.NewAggregator([]provider.SearchProvider{tavily, firecrawl}, search.Options{
			Timeout:  time.Second,
			Priority: []string{"tavily", "firecrawl"},
		})
		resp, err := agg.Search(context.Background(), search.Request{
			Query: "population of Tokyo",
			Mode:  "docs",
		})
		if err != nil {
			t.Fatalf("Search() error = %v", err)
		}
		if resp.ProviderUsed != "blended(tavily+firecrawl)" {
			t.Fatalf("ProviderUsed = %q, want blended(tavily+firecrawl)", resp.ProviderUsed)
		}
		if resp.RouteDebug == nil || resp.RouteDebug.Intent != "resource" || resp.RouteDebug.Strategy != "balanced" {
			t.Fatalf("RouteDebug = %+v, want resource/balanced", resp.RouteDebug)
		}
		if resp.Answer != "tavily answer" {
			t.Fatalf("Answer = %q, want first capable leg answer", resp.Answer)
		}
		if len(resp.ProviderErrors) != 0 {
			t.Fatalf("ProviderErrors = %+v, want none", resp.ProviderErrors)
		}
		if len(resp.Results) != 3 {
			t.Fatalf("results = %+v, want 3", resp.Results)
		}
		if resp.Results[0].Title != "Shared F" || resp.Results[1].Title != "Tavily Unique" || resp.Results[2].Title != "Firecrawl Unique" {
			t.Fatalf("order = [%s %s %s]", resp.Results[0].Title, resp.Results[1].Title, resp.Results[2].Title)
		}
		assertScore(t, "balanced shared", resp.Results[0].Score, 1.70/60)
		assertScore(t, "balanced t-only", resp.Results[1].Score, 1.0/61)
		assertScore(t, "balanced f-only", resp.Results[2].Score, 0.7/61)
		wantCites := []string{"Tavily Citation", "Firecrawl Citation"}
		gotCites := make([]string, len(resp.Citations))
		for i := range resp.Citations {
			gotCites[i] = resp.Citations[i].Title
		}
		if !slices.Equal(gotCites, wantCites) {
			t.Fatalf("citations = %v, want %v", gotCites, wantCites)
		}
		for _, stub := range []*stubProvider{tavily, firecrawl} {
			queries := stub.Queries()
			if len(queries) != 1 || queries[0].Mode != "docs" || queries[0].Intent != "resource" ||
				queries[0].Strategy != "balanced" || queries[0].IncludeContent {
				t.Fatalf("%s query = %+v", stub.Name(), queries)
			}
			wantAnswer := stub.Name() == "tavily"
			if queries[0].IncludeAnswer != wantAnswer {
				t.Fatalf("%s query IncludeAnswer = %v, want %v", stub.Name(), queries[0].IncludeAnswer, wantAnswer)
			}
		}
	})

	t.Run("partial leg failure keeps answer and provider error", func(t *testing.T) {
		t.Parallel()
		tavily := &stubProvider{name: "tavily", fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
			return provider.SearchOutput{
				Results: []provider.SearchResult{fullResult("https://tavily.test/one", "T One")},
				Answer:  "tavily answer",
			}, nil
		}}
		firecrawl := &stubProvider{name: "firecrawl", fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
			return provider.SearchOutput{}, errors.New("fc\nfailed")
		}}
		agg := search.NewAggregator([]provider.SearchProvider{tavily, firecrawl}, search.Options{
			Timeout:  time.Second,
			Priority: []string{"tavily", "firecrawl"},
		})
		resp, err := agg.Search(context.Background(), search.Request{Query: "population of Tokyo", Mode: "docs"})
		if err != nil {
			t.Fatalf("Search() error = %v", err)
		}
		if resp.ProviderUsed != "blended(tavily+firecrawl)" {
			t.Fatalf("ProviderUsed = %q", resp.ProviderUsed)
		}
		if len(resp.Results) != 1 || resp.Results[0].URL != "https://tavily.test/one" {
			t.Fatalf("results = %+v", resp.Results)
		}
		if resp.Answer != "tavily answer" {
			t.Fatalf("Answer = %q, want tavily answer", resp.Answer)
		}
		if len(resp.ProviderErrors) != 1 ||
			resp.ProviderErrors[0] != (search.ProviderError{Provider: "firecrawl", Message: "fc failed", Error: "fc failed", Code: provider.ErrorCodeUnknown, DocsURL: provider.ErrorsDocsURL + "#unknown"}) {
			t.Fatalf("ProviderErrors = %+v", resp.ProviderErrors)
		}
	})

	t.Run("all blend legs fail returns AllFailedError", func(t *testing.T) {
		t.Parallel()
		tavily := &stubProvider{name: "tavily", fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
			return provider.SearchOutput{}, errors.New("t down")
		}}
		firecrawl := &stubProvider{name: "firecrawl", fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
			return provider.SearchOutput{}, errors.New("f down")
		}}
		agg := search.NewAggregator([]provider.SearchProvider{tavily, firecrawl}, search.Options{
			Timeout:  time.Second,
			Priority: []string{"tavily", "firecrawl"},
		})
		resp, err := agg.Search(context.Background(), search.Request{Query: "population of Tokyo", Mode: "docs"})
		if resp != nil {
			t.Fatalf("response = %+v, want nil", resp)
		}
		var allFailed *search.AllFailedError
		if !errors.As(err, &allFailed) {
			t.Fatalf("error = %v, want *AllFailedError", err)
		}
		if len(allFailed.Errors) != 2 ||
			allFailed.Errors[0] != (search.ProviderError{Provider: "tavily", Message: "t down", Error: "t down", Code: provider.ErrorCodeUnknown, DocsURL: provider.ErrorsDocsURL + "#unknown"}) ||
			allFailed.Errors[1] != (search.ProviderError{Provider: "firecrawl", Message: "f down", Error: "f down", Code: provider.ErrorCodeUnknown, DocsURL: provider.ErrorsDocsURL + "#unknown"}) {
			t.Fatalf("errors = %+v", allFailed.Errors)
		}
	})
}

func TestSearchVerifyCorroboration(t *testing.T) {
	t.Parallel()
	tavily := &stubProvider{name: "tavily", fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
		return provider.SearchOutput{
			Results: []provider.SearchResult{
				{URL: "https://shared.test/page?utm_source=t", Title: "Shared T", Snippet: fullQualitySnippet},
				{URL: "https://only-tavily.test/a", Title: "Only Tavily", Snippet: "Marine biology studies coral reef ecosystems in tropical waters."},
			},
			Answer: "tavily answer",
		}, nil
	}}
	firecrawl := &stubProvider{name: "firecrawl", fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
		return provider.SearchOutput{
			Results: []provider.SearchResult{
				{URL: "https://SHARED.test/page/", Title: "Shared FC", Snippet: fullQualitySnippet, Content: strings.Repeat("f", 60)},
				{URL: "https://pair.test/b", Title: "Pair FC", Snippet: "Medieval architecture features stone vaults and flying buttresses."},
			},
			Answer: "firecrawl answer",
		}, nil
	}}
	exa := &stubProvider{name: "exa", fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
		return provider.SearchOutput{
			Results: []provider.SearchResult{
				{URL: "https://shared.test/page#top", Title: "Shared EXA", Snippet: fullQualitySnippet, Content: strings.Repeat("e", 80)},
				{URL: "https://pair.test/b?utm_source=exa", Title: "Pair EXA", Snippet: "Medieval architecture features stone vaults and flying buttresses with detail."},
			},
			Answer: "exa answer",
		}, nil
	}}
	agg := search.NewAggregator([]provider.SearchProvider{tavily, firecrawl, exa}, search.Options{
		Timeout:  time.Second,
		Priority: []string{"tavily", "firecrawl", "exa"},
	})
	resp, err := agg.Search(context.Background(), search.Request{Query: "React vs Vue"})
	if err != nil {
		t.Fatalf("Search() error = %v", err)
	}
	if resp.ProviderUsed != "verify(tavily+firecrawl+exa)" {
		t.Fatalf("ProviderUsed = %q, want verify(tavily+firecrawl+exa)", resp.ProviderUsed)
	}
	if resp.RouteDebug == nil || resp.RouteDebug.Intent != "comparison" || resp.RouteDebug.Strategy != "verify" {
		t.Fatalf("RouteDebug = %+v, want comparison/verify", resp.RouteDebug)
	}
	if resp.Answer != "" {
		t.Fatalf("Answer = %q, want suppressed in verify", resp.Answer)
	}
	if len(resp.Results) != 3 {
		t.Fatalf("results = %+v, want 3", resp.Results)
	}
	if resp.Results[0].Title != "Shared EXA" || resp.Results[1].Title != "Pair EXA" || resp.Results[2].Title != "Only Tavily" {
		t.Fatalf("order = [%s %s %s]", resp.Results[0].Title, resp.Results[1].Title, resp.Results[2].Title)
	}
	byNorm := map[string]provider.SearchResult{}
	for _, item := range resp.Results {
		byNorm[normalizedURL(t, item.URL)] = item
	}
	shared := byNorm["https://shared.test/page"]
	if shared.Corroboration != 3 || !slices.Equal(shared.CorroboratedBy, []string{"tavily", "firecrawl", "exa"}) {
		t.Fatalf("shared corroboration = %d %v", shared.Corroboration, shared.CorroboratedBy)
	}
	if shared.Provider != "tavily" {
		t.Fatalf("shared Provider fallback = %q, want tavily", shared.Provider)
	}
	assertScore(t, "verify shared", shared.Score, 2.4/60)
	pair := byNorm["https://pair.test/b"]
	if pair.Corroboration != 2 || !slices.Equal(pair.CorroboratedBy, []string{"firecrawl", "exa"}) {
		t.Fatalf("pair corroboration = %d %v", pair.Corroboration, pair.CorroboratedBy)
	}
	assertScore(t, "verify pair", pair.Score, 0.7/61+0.7/61)
	only := byNorm["https://only-tavily.test/a"]
	if only.Corroboration != 1 || !slices.Equal(only.CorroboratedBy, []string{"tavily"}) {
		t.Fatalf("only corroboration = %d %v", only.Corroboration, only.CorroboratedBy)
	}
	assertScore(t, "verify only", only.Score, 1.0/61)
	for _, stub := range []*stubProvider{tavily, firecrawl, exa} {
		queries := stub.Queries()
		if len(queries) != 1 || queries[0].IncludeAnswer {
			t.Fatalf("%s query = %+v, want IncludeAnswer false", stub.Name(), queries)
		}
	}
}

func TestSearchVerifySuppressesAnswerAcrossRoutes(t *testing.T) {
	t.Parallel()

	answering := func(name string) *stubProvider {
		return &stubProvider{name: name, fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
			return provider.SearchOutput{
				Results: []provider.SearchResult{fullResult("https://"+name+".test/result", name)},
				Answer:  name + " answer",
			}, nil
		}}
	}
	assertNoAnswer := func(t *testing.T, resp *search.Response, stubs ...*stubProvider) {
		t.Helper()
		if resp.Answer != "" {
			t.Errorf("Answer = %q, want suppressed in verify", resp.Answer)
		}
		if resp.RouteDebug == nil || resp.RouteDebug.Strategy != "verify" {
			t.Errorf("RouteDebug = %+v, want strategy verify", resp.RouteDebug)
		}
		for _, stub := range stubs {
			queries := stub.Queries()
			if len(queries) == 0 {
				t.Errorf("%s was not queried", stub.Name())
				continue
			}
			for _, q := range queries {
				if q.IncludeAnswer {
					t.Errorf("%s query = %+v, want IncludeAnswer false", stub.Name(), q)
				}
			}
		}
	}

	t.Run("explicit singular provider", func(t *testing.T) {
		t.Parallel()
		tavily := answering("tavily")
		firecrawl := answering("firecrawl")
		agg := search.NewAggregator([]provider.SearchProvider{tavily, firecrawl}, search.Options{Timeout: time.Second})
		resp, err := agg.Search(context.Background(), search.Request{
			Query:    "golang runtime scheduling",
			Strategy: "verify",
			Provider: "tavily",
		})
		if err != nil {
			t.Fatalf("Search() error = %v", err)
		}
		if resp.ProviderUsed != "tavily" {
			t.Fatalf("ProviderUsed = %q, want tavily", resp.ProviderUsed)
		}
		assertNoAnswer(t, resp, tavily)
		if firecrawl.Calls() != 0 {
			t.Errorf("firecrawl calls = %d, want 0 for explicit singular provider", firecrawl.Calls())
		}
	})

	t.Run("explicit plural providers", func(t *testing.T) {
		t.Parallel()
		tavily := answering("tavily")
		firecrawl := answering("firecrawl")
		agg := search.NewAggregator([]provider.SearchProvider{tavily, firecrawl}, search.Options{Timeout: time.Second})
		resp, err := agg.Search(context.Background(), search.Request{
			Query:     "React vs Vue",
			Strategy:  "verify",
			Providers: []string{"tavily", "firecrawl"},
		})
		if err != nil {
			t.Fatalf("Search() error = %v", err)
		}
		assertNoAnswer(t, resp, tavily, firecrawl)
		if len(tavily.Queries()) != 1 || len(firecrawl.Queries()) != 1 {
			t.Errorf("queries tavily=%d firecrawl=%d, want 1 each", len(tavily.Queries()), len(firecrawl.Queries()))
		}
	})

	t.Run("auto resolved verify single route", func(t *testing.T) {
		t.Parallel()
		tavily := answering("tavily")
		agg := search.NewAggregator([]provider.SearchProvider{tavily}, search.Options{Timeout: time.Second})
		resp, err := agg.Search(context.Background(), search.Request{Query: "React vs Vue"})
		if err != nil {
			t.Fatalf("Search() error = %v", err)
		}
		if resp.ProviderUsed != "tavily" {
			t.Fatalf("ProviderUsed = %q, want tavily", resp.ProviderUsed)
		}
		assertNoAnswer(t, resp, tavily)
	})

	t.Run("auto resolved verify degraded route", func(t *testing.T) {
		t.Parallel()
		tracker := health.NewTracker()
		for range 5 {
			tracker.Record("tavily", false, 5000*time.Millisecond)
		}
		if tracker.Healthy("tavily") {
			t.Fatal("tavily unexpectedly healthy after failures")
		}
		tavily := answering("tavily")
		agg := search.NewAggregator([]provider.SearchProvider{tavily}, search.Options{
			Timeout: time.Second,
			Health:  tracker,
		})
		resp, err := agg.Search(context.Background(), search.Request{Query: "React vs Vue"})
		if err != nil {
			t.Fatalf("Search() error = %v", err)
		}
		if resp.ProviderUsed != "tavily" {
			t.Fatalf("ProviderUsed = %q, want tavily", resp.ProviderUsed)
		}
		assertNoAnswer(t, resp, tavily)
		if resp.RouteDebug == nil || !strings.Contains(resp.RouteDebug.Reason, "degraded") {
			t.Errorf("RouteDebug = %+v, want degraded fallback route", resp.RouteDebug)
		}
	})
}

func TestSearchDeepEnrichment(t *testing.T) {
	t.Parallel()

	t.Run("scrapes top three merges content and ignores failures", func(t *testing.T) {
		t.Parallel()
		tavily := &stubProvider{name: "tavily", fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
			return provider.SearchOutput{Results: []provider.SearchResult{
				{URL: "https://one.test/a", Title: "One", Snippet: "Distributed consensus algorithms maintain replicated state across nodes."},
				{URL: "https://two.test/b", Title: "Two", Snippet: "Marine biology studies coral reef ecosystems in tropical waters."},
				{URL: "https://four.test/d", Title: "Four", Snippet: "Medieval architecture features stone vaults and flying buttresses."},
			}}, nil
		}}
		firecrawl := &stubProvider{name: "firecrawl", fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
			return provider.SearchOutput{Results: []provider.SearchResult{
				{URL: "https://three.test/c", Title: "Three", Snippet: "Ancient Roman aqueducts transported water across long distances."},
			}}, nil
		}}
		extractor := &stubExtractor{fn: func(_ context.Context, url string, _ extract.ExtractOptions) (provider.ExtractResult, error) {
			switch url {
			case "https://one.test/a":
				return provider.ExtractResult{URL: url, Content: "scraped content one"}, nil
			case "https://two.test/b":
				return provider.ExtractResult{}, errors.New("scrape failed")
			case "https://four.test/d":
				return provider.ExtractResult{URL: url, Content: "scraped content four"}, nil
			default:
				return provider.ExtractResult{URL: url, Content: "unexpected scrape"}, nil
			}
		}}
		agg := search.NewAggregator([]provider.SearchProvider{tavily, firecrawl}, search.Options{
			Timeout:   time.Second,
			Extractor: extractor,
			Priority:  []string{"tavily", "firecrawl"},
		})
		resp, err := agg.Search(context.Background(), search.Request{
			Query: "distributed systems trends",
			Mode:  "research",
		})
		if err != nil {
			t.Fatalf("Search() error = %v", err)
		}
		if resp.ProviderUsed != "blended(tavily+firecrawl)" {
			t.Fatalf("ProviderUsed = %q, want blended(tavily+firecrawl)", resp.ProviderUsed)
		}
		if resp.RouteDebug == nil || resp.RouteDebug.Intent != "exploratory" || resp.RouteDebug.Strategy != "deep" {
			t.Fatalf("RouteDebug = %+v, want exploratory/deep", resp.RouteDebug)
		}
		if !strings.Contains(resp.RouteDebug.Reason, "Deep") {
			t.Fatalf("RouteDebug.Reason = %q, want deep reason", resp.RouteDebug.Reason)
		}
		titles := make([]string, len(resp.Results))
		for i := range resp.Results {
			titles[i] = resp.Results[i].Title
		}
		if !slices.Equal(titles, []string{"One", "Two", "Four", "Three"}) {
			t.Fatalf("result titles = %v, want [One Two Four Three]", titles)
		}
		if resp.Results[0].Content != "scraped content one" || resp.Results[0].Snippet == "" {
			t.Fatalf("result[0] = %+v, want merged content and preserved snippet", resp.Results[0])
		}
		if resp.Results[1].Content != "" {
			t.Fatalf("result[1].Content = %q, want original empty after scrape failure", resp.Results[1].Content)
		}
		if resp.Results[2].Content != "scraped content four" {
			t.Fatalf("result[2].Content = %q, want scraped content four", resp.Results[2].Content)
		}
		if resp.Results[3].Content != "" {
			t.Fatalf("result[3].Content = %q, want unscraped fourth result", resp.Results[3].Content)
		}
		calls := extractor.Calls()
		if len(calls) != 3 {
			t.Fatalf("extractor calls = %d, want 3", len(calls))
		}
		seen := map[string]bool{}
		for _, c := range calls {
			seen[c.url] = true
			if c.opts.MaxChars != 50000 {
				t.Fatalf("extract MaxChars = %d, want 50000", c.opts.MaxChars)
			}
			if c.opts.OnlyMainContent == nil || !*c.opts.OnlyMainContent {
				t.Fatalf("extract OnlyMainContent = %v, want true", c.opts.OnlyMainContent)
			}
		}
		for _, wantURL := range []string{"https://one.test/a", "https://two.test/b", "https://four.test/d"} {
			if !seen[wantURL] {
				t.Fatalf("extractor did not see top-3 URL %q; saw %v", wantURL, seen)
			}
		}
		if seen["https://three.test/c"] {
			t.Fatalf("extractor scraped fourth URL")
		}
	})

	t.Run("exploratory deep prefers tavily and exa when configured", func(t *testing.T) {
		t.Parallel()
		tavily := &stubProvider{name: "tavily", fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
			return provider.SearchOutput{Results: []provider.SearchResult{
				fullResult("https://tavily.test/a", "Tavily A"),
			}}, nil
		}}
		exa := &stubProvider{name: "exa", fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
			return provider.SearchOutput{Results: []provider.SearchResult{
				fullResult("https://exa.test/b", "Exa B"),
			}}, nil
		}}
		agg := search.NewAggregator([]provider.SearchProvider{tavily, exa}, search.Options{
			Timeout:  time.Second,
			Priority: []string{"tavily", "exa"},
		})
		resp, err := agg.Search(context.Background(), search.Request{Query: "population of Tokyo", Mode: "research"})
		if err != nil {
			t.Fatalf("Search() error = %v", err)
		}
		if resp.ProviderUsed != "blended(tavily+exa)" {
			t.Fatalf("ProviderUsed = %q, want blended(tavily+exa)", resp.ProviderUsed)
		}
		if resp.RouteDebug == nil || resp.RouteDebug.Strategy != "deep" {
			t.Fatalf("RouteDebug = %+v, want strategy deep", resp.RouteDebug)
		}
		if tavily.Calls() != 1 || exa.Calls() != 1 {
			t.Fatalf("calls tavily=%d exa=%d, want 1 each", tavily.Calls(), exa.Calls())
		}
	})
}

func TestSearchSingleFallback(t *testing.T) {
	t.Parallel()

	t.Run("primary fails fast starts secondary", func(t *testing.T) {
		t.Parallel()
		tavily := &stubProvider{name: "tavily", fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
			return provider.SearchOutput{}, errors.New("primary down")
		}}
		exa := &stubProvider{name: "exa", fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
			return provider.SearchOutput{Results: []provider.SearchResult{fullResult("https://exa.test/result", "Exa")}}, nil
		}}
		agg := search.NewAggregator([]provider.SearchProvider{tavily, exa}, search.Options{
			Timeout:  time.Second,
			Priority: []string{"tavily", "exa"},
		})
		resp, err := agg.Search(context.Background(), search.Request{Query: "population of Tokyo", IncludeAnswer: new(false)})
		if err != nil {
			t.Fatalf("Search() error = %v", err)
		}
		if resp.ProviderUsed != "exa" || resp.RouteDebug == nil || !resp.RouteDebug.Fallback {
			t.Fatalf("response = %+v, want exa fallback", resp)
		}
		if len(resp.Results) != 1 || resp.Results[0].URL != "https://exa.test/result" {
			t.Fatalf("results = %+v", resp.Results)
		}
		if len(resp.ProviderErrors) != 0 {
			t.Fatalf("ProviderErrors = %+v, want none on success", resp.ProviderErrors)
		}
		if tavily.Calls() != 1 || exa.Calls() != 1 {
			t.Fatalf("calls tavily=%d exa=%d", tavily.Calls(), exa.Calls())
		}
	})

	t.Run("primary success does not call secondary", func(t *testing.T) {
		t.Parallel()
		tavily := &stubProvider{name: "tavily", fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
			return provider.SearchOutput{Results: []provider.SearchResult{fullResult("https://tavily.test/result", "Tavily")}}, nil
		}}
		exa := &stubProvider{name: "exa"}
		agg := search.NewAggregator([]provider.SearchProvider{tavily, exa}, search.Options{
			Timeout:  time.Second,
			Priority: []string{"tavily", "exa"},
		})
		resp, err := agg.Search(context.Background(), search.Request{Query: "population of Tokyo", IncludeAnswer: new(false)})
		if err != nil {
			t.Fatalf("Search() error = %v", err)
		}
		if resp.ProviderUsed != "tavily" || resp.RouteDebug == nil || resp.RouteDebug.Fallback {
			t.Fatalf("response = %+v, want tavily non-fallback", resp)
		}
		if exa.Calls() != 0 {
			t.Fatalf("secondary calls = %d, want 0", exa.Calls())
		}
	})

	t.Run("per attempt timeout falls through to secondary", func(t *testing.T) {
		t.Parallel()
		deadlineRemaining := make(chan time.Duration, 1)
		tavily := &stubProvider{name: "tavily", fn: func(ctx context.Context, _ provider.SearchQuery) (provider.SearchOutput, error) {
			deadline, ok := ctx.Deadline()
			if !ok {
				deadlineRemaining <- -1
			} else {
				deadlineRemaining <- time.Until(deadline)
			}
			<-ctx.Done()
			return provider.SearchOutput{}, ctx.Err()
		}}
		exa := &stubProvider{name: "exa", fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
			return provider.SearchOutput{Results: []provider.SearchResult{fullResult("https://exa.test/timeout-fallback", "Exa")}}, nil
		}}
		agg := search.NewAggregator([]provider.SearchProvider{tavily, exa}, search.Options{
			Timeout:  25 * time.Millisecond,
			Priority: []string{"tavily", "exa"},
		})
		resp, err := agg.Search(context.Background(), search.Request{Query: "population of Tokyo", IncludeAnswer: new(false)})
		if err != nil {
			t.Fatalf("Search() error = %v", err)
		}
		if resp.ProviderUsed != "exa" {
			t.Fatalf("ProviderUsed = %q, want exa", resp.ProviderUsed)
		}
		remaining := <-deadlineRemaining
		if remaining <= 0 || remaining > 200*time.Millisecond {
			t.Fatalf("attempt deadline remaining = %v, want short timeout option", remaining)
		}
	})

	t.Run("all fail sanitized single-line errors including timeout", func(t *testing.T) {
		t.Parallel()
		long := strings.Repeat("é", 400) + "\nline\ttwo\n"
		tavily := &stubProvider{name: "tavily", fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
			return provider.SearchOutput{}, errors.New(long)
		}}
		exa := &stubProvider{name: "exa", fn: func(ctx context.Context, _ provider.SearchQuery) (provider.SearchOutput, error) {
			<-ctx.Done()
			return provider.SearchOutput{}, ctx.Err()
		}}
		agg := search.NewAggregator([]provider.SearchProvider{tavily, exa}, search.Options{
			Timeout:  30 * time.Millisecond,
			Priority: []string{"tavily", "exa"},
		})
		resp, err := agg.Search(context.Background(), search.Request{Query: "population of Tokyo", IncludeAnswer: new(false)})
		if resp != nil {
			t.Fatalf("response = %+v, want nil", resp)
		}
		var allFailed *search.AllFailedError
		if !errors.As(err, &allFailed) {
			t.Fatalf("error = %v, want *AllFailedError", err)
		}
		if len(allFailed.Errors) != 2 {
			t.Fatalf("errors = %+v, want 2", allFailed.Errors)
		}
		tavilyErr := allFailed.Errors[0]
		if tavilyErr.Provider != "tavily" {
			t.Fatalf("first error provider = %q, want tavily", tavilyErr.Provider)
		}
		if !utf8.ValidString(tavilyErr.Error) || strings.ContainsAny(tavilyErr.Error, "\r\n\t") {
			t.Fatalf("sanitized error invalid: %q", tavilyErr.Error)
		}
		if n := utf8.RuneCountInString(tavilyErr.Error); n == 0 || n > 256 {
			t.Fatalf("sanitized error runes = %d, want 1..256", n)
		}
		wantTimeout := search.ProviderError{
			Provider:  "exa",
			Message:   "request timed out",
			Error:     "request timed out — retry later or reduce scope (fewer results/URLs, lower depth)",
			Code:      provider.ErrorCodeTimeout,
			Hint:      "retry later or reduce scope (fewer results/URLs, lower depth)",
			Retryable: true,
			DocsURL:   provider.ErrorsDocsURL + "#timeout",
		}
		if allFailed.Errors[1] != wantTimeout {
			t.Fatalf("second error = %+v, want %+v", allFailed.Errors[1], wantTimeout)
		}
		msg := err.Error()
		if !strings.Contains(msg, "all search providers failed") || !strings.Contains(msg, "timed out") {
			t.Fatalf("error string = %q, want combined failure with timeout", msg)
		}
		if strings.ContainsAny(msg, "\r\n\t") {
			t.Fatalf("error string not single-line: %q", msg)
		}
	})
}

func TestSearchHealthTrackerAndWeights(t *testing.T) {
	t.Parallel()

	t.Run("records failures on injected tracker", func(t *testing.T) {
		t.Parallel()
		tracker := health.NewTracker()
		stub := &stubProvider{name: "tavily", fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
			return provider.SearchOutput{}, errors.New("boom")
		}}
		agg := search.NewAggregator([]provider.SearchProvider{stub}, search.Options{
			Timeout: time.Second,
			Health:  tracker,
		})
		if agg.HealthTracker() != tracker {
			t.Fatal("HealthTracker() did not return injected tracker")
		}
		for i := range 5 {
			if _, err := agg.Search(context.Background(), search.Request{Query: fmt.Sprintf("q%d", i)}); err == nil {
				t.Fatal("expected AllFailedError")
			}
		}
		if score := tracker.Score("tavily"); score >= 1.0 {
			t.Fatalf("Score(tavily) = %v, want degraded below cold-start 1.0", score)
		}
		if weight := tracker.ClampWeight("tavily"); weight >= 1.0 {
			t.Fatalf("ClampWeight(tavily) = %v, want below 1.0 after failures", weight)
		}
	})

	t.Run("blend weights follow health scores", func(t *testing.T) {
		t.Parallel()
		run := func(degradeTavily bool) []string {
			tracker := health.NewTracker()
			if degradeTavily {
				for range 2 {
					tracker.Record("tavily", true, 100*time.Millisecond)
				}
				for range 3 {
					tracker.Record("tavily", false, 5000*time.Millisecond)
				}
			}
			tavily := &stubProvider{name: "tavily", fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
				return provider.SearchOutput{Results: []provider.SearchResult{{
					URL: "https://tavily.test/only", Title: "Tavily Only", Snippet: "Marine biology studies coral reef ecosystems in tropical waters.",
				}}}, nil
			}}
			firecrawl := &stubProvider{name: "firecrawl", fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
				return provider.SearchOutput{Results: []provider.SearchResult{{
					URL: "https://firecrawl.test/only", Title: "Firecrawl Only", Snippet: "Medieval architecture features stone vaults and flying buttresses.",
				}}}, nil
			}}
			agg := search.NewAggregator([]provider.SearchProvider{tavily, firecrawl}, search.Options{
				Timeout:  time.Second,
				Health:   tracker,
				Priority: []string{"tavily", "firecrawl"},
			})
			resp, err := agg.Search(context.Background(), search.Request{Query: "population of Tokyo", Mode: "docs"})
			if err != nil {
				t.Fatalf("Search() error = %v", err)
			}
			if resp.ProviderUsed != "blended(tavily+firecrawl)" {
				t.Fatalf("ProviderUsed = %q, want blend", resp.ProviderUsed)
			}
			urls := resultURLs(resp.Results)
			return urls
		}
		healthy := run(false)
		if !slices.Equal(healthy, []string{"https://tavily.test/only", "https://firecrawl.test/only"}) {
			t.Fatalf("healthy order = %v, want tavily first", healthy)
		}
		degraded := run(true)
		if !slices.Equal(degraded, []string{"https://firecrawl.test/only", "https://tavily.test/only"}) {
			t.Fatalf("degraded order = %v, want firecrawl first after health weighting", degraded)
		}
	})
}

func TestSearchFallbackDegradedPicksHighestScore(t *testing.T) {
	t.Parallel()
	tracker := health.NewTracker()
	recordFailures := func(name string, latency time.Duration) {
		for range 5 {
			tracker.Record(name, false, latency)
		}
	}
	recordFailures("tavily", 5000*time.Millisecond)
	recordFailures("exa", 2500*time.Millisecond)
	recordFailures("firecrawl", 4000*time.Millisecond)
	for _, name := range []string{"tavily", "exa", "firecrawl"} {
		if tracker.Healthy(name) {
			t.Fatalf("%s unexpectedly healthy (score %v)", name, tracker.Score(name))
		}
	}
	if tracker.Score("exa") <= tracker.Score("firecrawl") || tracker.Score("firecrawl") <= tracker.Score("tavily") {
		t.Fatalf("scores exa=%v firecrawl=%v tavily=%v, want exa > firecrawl > tavily",
			tracker.Score("exa"), tracker.Score("firecrawl"), tracker.Score("tavily"))
	}
	tavily := &stubProvider{name: "tavily"}
	exa := &stubProvider{name: "exa"}
	firecrawl := &stubProvider{name: "firecrawl"}
	agg := search.NewAggregator([]provider.SearchProvider{tavily, exa, firecrawl}, search.Options{
		Timeout: time.Second,
		Health:  tracker,
	})
	resp, err := agg.Search(context.Background(), search.Request{Query: "population of Tokyo", IncludeAnswer: new(false)})
	if err != nil {
		t.Fatalf("Search() error = %v", err)
	}
	if resp.ProviderUsed != "exa" {
		t.Fatalf("ProviderUsed = %q, want highest-scoring exa", resp.ProviderUsed)
	}
	if exa.Calls() != 1 || tavily.Calls() != 0 || firecrawl.Calls() != 0 {
		t.Fatalf("calls tavily=%d exa=%d firecrawl=%d, want only exa", tavily.Calls(), exa.Calls(), firecrawl.Calls())
	}
}

func TestSearchCacheAndForceFresh(t *testing.T) {
	t.Parallel()

	t.Run("cache hit avoids recollection and clones response", func(t *testing.T) {
		t.Parallel()
		var calls atomic.Int32
		stub := &stubProvider{name: "tavily", fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
			calls.Add(1)
			return provider.SearchOutput{
				Results:   []provider.SearchResult{fullResult("https://cached.test/page", "Cached Title")},
				Answer:    "cached answer",
				Citations: []provider.Citation{{Title: "Cite", URL: "https://cite.test"}},
			}, nil
		}}
		agg := search.NewAggregator([]provider.SearchProvider{stub}, search.Options{
			Timeout:       time.Second,
			CacheTTL:      time.Minute,
			CacheCapacity: 16,
		})
		req := search.Request{Query: "cache me"}
		resp1, err := agg.Search(context.Background(), req)
		if err != nil {
			t.Fatalf("first Search() error = %v", err)
		}
		resp2, err := agg.Search(context.Background(), req)
		if err != nil {
			t.Fatalf("second Search() error = %v", err)
		}
		if calls.Load() != 1 {
			t.Fatalf("calls = %d, want 1 (cache hit)", calls.Load())
		}
		if resp2.Results[0].Title != "Cached Title" || resp2.Citations[0].Title != "Cite" || resp2.RouteDebug == nil {
			t.Fatalf("cached response = %+v", resp2)
		}
		resp1.Results[0].Title = "mutated"
		resp1.Citations[0].Title = "mutated cite"
		resp1.RouteDebug.Intent = "mutated"
		resp3, err := agg.Search(context.Background(), req)
		if err != nil {
			t.Fatalf("third Search() error = %v", err)
		}
		if calls.Load() != 1 {
			t.Fatalf("calls = %d, want 1", calls.Load())
		}
		if resp3.Results[0].Title != "Cached Title" || resp3.Citations[0].Title != "Cite" ||
			resp3.RouteDebug == nil || resp3.RouteDebug.Intent != "factual" {
			t.Fatalf("cached response was mutated through prior result: %+v", resp3)
		}
	})

	t.Run("force fresh bypasses cache without writing it", func(t *testing.T) {
		t.Parallel()
		var calls atomic.Int32
		stub := &stubProvider{name: "tavily", fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
			n := calls.Add(1)
			return provider.SearchOutput{
				Results: []provider.SearchResult{fullResult(fmt.Sprintf("https://fresh.test/%d", n), fmt.Sprintf("Call %d", n))},
			}, nil
		}}
		agg := search.NewAggregator([]provider.SearchProvider{stub}, search.Options{
			Timeout:       time.Second,
			CacheTTL:      time.Minute,
			CacheCapacity: 16,
		})
		resp1, err := agg.Search(context.Background(), search.Request{Query: "fresh query"})
		if err != nil {
			t.Fatalf("first Search() error = %v", err)
		}
		if resp1.Results[0].Title != "Call 1" {
			t.Fatalf("first title = %q, want Call 1", resp1.Results[0].Title)
		}
		resp2, err := agg.Search(context.Background(), search.Request{Query: "fresh query", ForceFresh: true})
		if err != nil {
			t.Fatalf("force fresh Search() error = %v", err)
		}
		if resp2.Results[0].Title != "Call 2" {
			t.Fatalf("force fresh title = %q, want Call 2", resp2.Results[0].Title)
		}
		resp3, err := agg.Search(context.Background(), search.Request{Query: "fresh query"})
		if err != nil {
			t.Fatalf("cached Search() error = %v", err)
		}
		if resp3.Results[0].Title != "Call 1" {
			t.Fatalf("cached title = %q, want untouched Call 1", resp3.Results[0].Title)
		}
		resp4, err := agg.Search(context.Background(), search.Request{Query: "fresh query", ForceFresh: true})
		if err != nil {
			t.Fatalf("second force fresh Search() error = %v", err)
		}
		if resp4.Results[0].Title != "Call 3" {
			t.Fatalf("second force fresh title = %q, want Call 3", resp4.Results[0].Title)
		}
		if calls.Load() != 3 {
			t.Fatalf("calls = %d, want 3", calls.Load())
		}
	})
}

func TestSearchPartialFailureNotCached(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	tavily := &stubProvider{name: "tavily", fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
		calls.Add(1)
		return provider.SearchOutput{
			Results: []provider.SearchResult{fullResult("https://partial.test/page", "Partial")},
		}, nil
	}}
	firecrawl := &stubProvider{name: "firecrawl", fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
		calls.Add(1)
		return provider.SearchOutput{}, &provider.HTTPError{
			Provider:   "firecrawl",
			Status:     http.StatusTooManyRequests,
			Body:       "slow down",
			Retryable:  true,
			RetryAfter: 30 * time.Second,
		}
	}}
	agg := search.NewAggregator([]provider.SearchProvider{tavily, firecrawl}, search.Options{
		Timeout:       time.Second,
		CacheTTL:      time.Minute,
		CacheCapacity: 16,
		Priority:      []string{"tavily", "firecrawl"},
	})
	req := search.Request{Query: "cache partial", Providers: []string{"tavily", "firecrawl"}}

	fresh, err := agg.Search(context.Background(), req)
	if err != nil {
		t.Fatalf("first Search() error = %v", err)
	}
	if len(fresh.ProviderErrors) != 1 {
		t.Fatalf("fresh ProviderErrors = %+v, want 1", fresh.ProviderErrors)
	}
	if pe := fresh.ProviderErrors[0]; pe.Provider != "firecrawl" || pe.Code != provider.ErrorCodeRateLimited ||
		pe.StatusCode != http.StatusTooManyRequests || !pe.Retryable || pe.RetryAfterSeconds != 30 ||
		pe.DocsURL != provider.ErrorsDocsURL+"#rate_limited" {
		t.Fatalf("fresh ProviderError = %+v, want retryable firecrawl 429 with RetryAfterSeconds 30", pe)
	}

	again, err := agg.Search(context.Background(), req)
	if err != nil {
		t.Fatalf("second Search() error = %v", err)
	}
	if calls.Load() != 4 {
		t.Fatalf("calls = %d, want 4 (partial-failure responses must not be cached)", calls.Load())
	}
	if len(again.ProviderErrors) != 1 {
		t.Fatalf("second ProviderErrors = %+v, want 1", again.ProviderErrors)
	}
	if pe := again.ProviderErrors[0]; !pe.Retryable || pe.RetryAfterSeconds != 30 {
		t.Fatalf("second ProviderError = %+v, want fresh retry hints preserved", pe)
	}

	freshAgain, err := agg.Search(context.Background(), search.Request{
		Query:      req.Query,
		Providers:  req.Providers,
		ForceFresh: true,
	})
	if err != nil {
		t.Fatalf("force fresh Search() error = %v", err)
	}
	if calls.Load() != 6 {
		t.Fatalf("calls after force fresh = %d, want 6", calls.Load())
	}
	if pe := freshAgain.ProviderErrors[0]; !pe.Retryable || pe.RetryAfterSeconds != 30 {
		t.Fatalf("force fresh ProviderError = %+v, want original retry hints preserved", pe)
	}
}

func TestSearchSingleflightCoalesces(t *testing.T) {
	// Not parallel: stack inspection asserts exactly the coalesced callers are
	// waiting, and sequential execution keeps other test goroutines out.
	var calls atomic.Int32
	entered := make(chan struct{}, 8)
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseFn := func() { releaseOnce.Do(func() { close(release) }) }
	defer releaseFn()

	stub := &stubProvider{name: "tavily", fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
		calls.Add(1)
		entered <- struct{}{}
		<-release
		return provider.SearchOutput{Results: []provider.SearchResult{fullResult("https://coalesced.test/page", "Coalesced")}}, nil
	}}
	agg := search.NewAggregator([]provider.SearchProvider{stub}, search.Options{
		Timeout:       5 * time.Second,
		CacheTTL:      0,
		CacheCapacity: 16,
	})
	req := search.Request{Query: "same"}

	type outcome struct {
		resp *search.Response
		err  error
	}
	leaderDone := make(chan outcome, 1)
	go func() {
		resp, err := agg.Search(context.Background(), req)
		leaderDone <- outcome{resp, err}
	}()
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("leader did not enter provider")
	}

	const followers = 3
	followerOut := make([]outcome, followers)
	var wg sync.WaitGroup
	for i := range followers {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			resp, err := agg.Search(context.Background(), req)
			followerOut[i] = outcome{resp, err}
		}(i)
	}
	// The leader's caller goroutine also waits on the singleflight channel, so
	// wait for it plus every follower before releasing the provider.
	waitForSearchSingleflightWaiters(t, "TestSearchSingleflightCoalesces", followers+1)
	releaseFn()

	leader := <-leaderDone
	wg.Wait()
	if leader.err != nil {
		t.Fatalf("leader error = %v", leader.err)
	}
	if len(leader.resp.Results) != 1 || leader.resp.Results[0].URL != "https://coalesced.test/page" {
		t.Fatalf("leader results = %+v", leader.resp.Results)
	}
	for i, out := range followerOut {
		if out.err != nil {
			t.Fatalf("follower %d error = %v", i, out.err)
		}
		if len(out.resp.Results) != 1 || out.resp.Results[0].URL != "https://coalesced.test/page" {
			t.Fatalf("follower %d results = %+v", i, out.resp.Results)
		}
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("provider calls = %d, want 1", got)
	}
}

type explainStatusProvider struct {
	*stubProvider
	caps    provider.Capabilities
	circuit string
	keys    int
}

func (p *explainStatusProvider) Capabilities() provider.Capabilities { return p.caps }
func (p *explainStatusProvider) AvailableKeys() int                  { return p.keys }
func (p *explainStatusProvider) CircuitState() string {
	if p.circuit == "" {
		return "closed"
	}
	return p.circuit
}

func findProviderExplanation(t *testing.T, entries []search.ProviderExplanation, name string) search.ProviderExplanation {
	t.Helper()
	for _, entry := range entries {
		if entry.Name == name {
			return entry
		}
	}
	t.Fatalf("provider explanation %q missing from %+v", name, entries)
	return search.ProviderExplanation{}
}

func TestSearchStrategyMaxFansOutAllSearchProviders(t *testing.T) {
	t.Parallel()
	tracker := health.NewTracker()
	for range 5 {
		tracker.Record("tavily", false, 5000*time.Millisecond)
	}
	if tracker.Healthy("tavily") {
		t.Fatal("tavily should be unhealthy before max search")
	}
	tavily := &stubProvider{name: "tavily", fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
		return provider.SearchOutput{
			Results: []provider.SearchResult{{URL: "https://t.test/a", Title: "Tavily", Snippet: "Distributed consensus protocols coordinate replicated state across servers."}},
			Answer:  "tavily answer",
		}, nil
	}}
	limitedCalls := &atomic.Int32{}
	limited := &capabilityProvider{
		stubProvider: &stubProvider{name: "limited", fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
			limitedCalls.Add(1)
			return provider.SearchOutput{}, nil
		}},
		caps: provider.Capabilities{provider.CapExtract},
	}
	firecrawl := &stubProvider{name: "firecrawl", fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
		return provider.SearchOutput{
			Results: []provider.SearchResult{{URL: "https://f.test/b", Title: "Firecrawl", Snippet: "Marine biology studies coral reef ecosystems in tropical waters."}},
			Answer:  "firecrawl answer",
		}, nil
	}}
	you := &stubProvider{name: "you", fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
		return provider.SearchOutput{
			Results: []provider.SearchResult{{URL: "https://you.test/c", Title: "You", Snippet: "Medieval architecture features stone vaults and flying buttresses."}},
			Answer:  "you answer",
		}, nil
	}}
	agg := search.NewAggregator([]provider.SearchProvider{tavily, limited, firecrawl, you}, search.Options{
		Timeout:  time.Second,
		Health:   tracker,
		Priority: []string{"tavily", "firecrawl", "you"},
	})
	resp, err := agg.Search(context.Background(), search.Request{
		Query:          "latest AI news",
		Mode:           "news",
		Strategy:       "maximum",
		IncludeDomains: provider.StringList{"include.test"},
	})
	if err != nil {
		t.Fatalf("Search() error = %v", err)
	}
	if resp.ProviderUsed != "max(tavily+firecrawl+you)" {
		t.Fatalf("ProviderUsed = %q, want max(tavily+firecrawl+you)", resp.ProviderUsed)
	}
	if resp.RouteDebug == nil || resp.RouteDebug.Intent != "news" || resp.RouteDebug.Strategy != "max" ||
		!strings.Contains(resp.RouteDebug.Reason, "Maximum") {
		t.Fatalf("RouteDebug = %+v, want news/max Maximum reason", resp.RouteDebug)
	}
	if resp.Answer != "tavily answer" {
		t.Fatalf("Answer = %q, want first successful leg answer", resp.Answer)
	}
	if limitedCalls.Load() != 0 {
		t.Fatalf("limited provider calls = %d, want 0 for non-search provider", limitedCalls.Load())
	}
	for _, stub := range []*stubProvider{tavily, firecrawl, you} {
		if stub.Calls() != 1 {
			t.Fatalf("%s calls = %d, want 1", stub.Name(), stub.Calls())
		}
		q := stub.Queries()[0]
		if q.Query != "latest AI news" || q.Mode != "news" || q.Intent != "news" ||
			q.Strategy != "max" || q.MaxResults != search.DefaultMaxResults {
			t.Fatalf("%s query basics = %+v", stub.Name(), q)
		}
		wantAnswer := stub.Name() == "tavily"
		if !q.IncludeContent || q.IncludeAnswer != wantAnswer {
			t.Fatalf("%s IncludeContent=%v IncludeAnswer=%v, want true %v", stub.Name(), q.IncludeContent, q.IncludeAnswer, wantAnswer)
		}
		if !slices.Equal(q.IncludeDomains, []string{"include.test"}) {
			t.Fatalf("%s domains = %v", stub.Name(), q.IncludeDomains)
		}
		if q.TavilyTopic != "news" || !slices.Equal(q.FirecrawlSources, []string{"news"}) ||
			len(q.FirecrawlCategories) != 0 {
			t.Fatalf("%s topic/categories/sources = %q %v %v", stub.Name(), q.TavilyTopic, q.FirecrawlCategories, q.FirecrawlSources)
		}
	}
	if len(resp.Results) != 3 {
		t.Fatalf("results = %+v, want 3", resp.Results)
	}
	wantOrder := []string{"https://f.test/b", "https://you.test/c", "https://t.test/a"}
	if got := resultURLs(resp.Results); !slices.Equal(got, wantOrder) {
		t.Fatalf("result order = %v, want %v", got, wantOrder)
	}
	if len(resp.ProviderErrors) != 0 {
		t.Fatalf("ProviderErrors = %+v, want none", resp.ProviderErrors)
	}
}

func TestSearchStrategyMaxQueryConstruction(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name         string
		query        string
		mode         string
		wantIntent   string
		wantTopic    string
		wantCats     []string
		wantFIRESrcs []string
	}{
		{name: "news mode", query: "q", mode: "news", wantIntent: "news", wantTopic: "news", wantFIRESrcs: []string{"news"}},
		{name: "finance query docs mode", query: "stock market today", mode: "docs", wantIntent: "resource", wantTopic: "finance", wantCats: nil, wantFIRESrcs: []string{"web"}},
		{name: "github mode", query: "q", mode: "github", wantIntent: "resource", wantTopic: "general", wantCats: []string{"developer"}, wantFIRESrcs: []string{"web"}},
		{name: "pdf mode", query: "q", mode: "pdf", wantIntent: "resource", wantTopic: "general", wantCats: []string{"pdf"}, wantFIRESrcs: []string{"web"}},
		{name: "status intent", query: "service status outage", wantIntent: "status", wantTopic: "news", wantFIRESrcs: []string{"news"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			stub := &stubProvider{name: "tavily"}
			agg := search.NewAggregator([]provider.SearchProvider{stub}, search.Options{Timeout: time.Second})
			if _, err := agg.Search(context.Background(), search.Request{
				Query:    tc.query,
				Mode:     tc.mode,
				Strategy: "max",
			}); err != nil {
				t.Fatalf("Search() error = %v", err)
			}
			queries := stub.Queries()
			if len(queries) != 1 {
				t.Fatalf("queries = %d, want 1", len(queries))
			}
			q := queries[0]
			if q.Intent != tc.wantIntent || q.Strategy != "max" || !q.IncludeContent {
				t.Fatalf("query intent/strategy/includeContent = %q/%q/%v, want %q/max/true",
					q.Intent, q.Strategy, q.IncludeContent, tc.wantIntent)
			}
			if q.TavilyTopic != tc.wantTopic {
				t.Fatalf("TavilyTopic = %q, want %q", q.TavilyTopic, tc.wantTopic)
			}
			if !slices.Equal(q.FirecrawlCategories, tc.wantCats) {
				t.Fatalf("FirecrawlCategories = %v, want %v", q.FirecrawlCategories, tc.wantCats)
			}
			if !slices.Equal(q.FirecrawlSources, tc.wantFIRESrcs) {
				t.Fatalf("FirecrawlSources = %v, want %v", q.FirecrawlSources, tc.wantFIRESrcs)
			}
		})
	}
}

func TestSearchStrategyMaxPropagatesRequestFields(t *testing.T) {
	t.Parallel()
	stub := &stubProvider{name: "tavily"}
	agg := search.NewAggregator([]provider.SearchProvider{stub}, search.Options{Timeout: time.Second})
	_, err := agg.Search(context.Background(), search.Request{
		Query:          "  spaced query  ",
		Mode:           "docs",
		Intent:         "comparison",
		Strategy:       "maximum",
		MaxResults:     7,
		IncludeDomains: provider.StringList{"include.test"},
		ExcludeDomains: provider.StringList{"exclude.test"},
		FromDate:       "2025-01-01",
		ToDate:         "2025-12-31",
		TimeRange:      "week",
		Country:        "US",
		ExactMatch:     true,
		SearchDepth:    "advanced",
		IncludeContent: false,
		IncludeAnswer:  new(false),
		ResponseFormat: "json",
		ForceFresh:     true,
	})
	if err != nil {
		t.Fatalf("Search() error = %v", err)
	}
	q := stub.Queries()[0]
	if q.Query != "spaced query" || q.MaxResults != 7 || q.Mode != "docs" ||
		q.Intent != "comparison" || q.Strategy != "max" {
		t.Fatalf("query basics = %+v", q)
	}
	if !slices.Equal(q.IncludeDomains, []string{"include.test"}) ||
		!slices.Equal(q.ExcludeDomains, []string{"exclude.test"}) {
		t.Fatalf("filters = %+v", q)
	}
	if q.FromDate != "2025-01-01" || q.ToDate != "2025-12-31" || q.TimeRange != "week" ||
		q.Country != "US" || !q.ExactMatch || q.SearchDepth != "advanced" || !q.ForceFresh {
		t.Fatalf("search params = %+v", q)
	}
	if !q.IncludeContent || q.IncludeAnswer {
		t.Fatalf("IncludeContent=%v IncludeAnswer=%v, want true false", q.IncludeContent, q.IncludeAnswer)
	}
	if q.TavilyTopic != "general" || len(q.FirecrawlCategories) != 0 ||
		!slices.Equal(q.FirecrawlSources, []string{"web"}) {
		t.Fatalf("routing fields = topic:%q categories:%v sources:%v",
			q.TavilyTopic, q.FirecrawlCategories, q.FirecrawlSources)
	}
}

func TestSearchStrategyMaxProviderSelection(t *testing.T) {
	t.Parallel()

	t.Run("explicit plural subset wins over singular", func(t *testing.T) {
		t.Parallel()
		tavily := &stubProvider{name: "tavily"}
		firecrawl := &stubProvider{name: "firecrawl"}
		exa := &stubProvider{name: "exa"}
		agg := search.NewAggregator([]provider.SearchProvider{tavily, firecrawl, exa}, search.Options{
			Timeout:  time.Second,
			Priority: []string{"tavily", "firecrawl", "exa"},
		})
		resp, err := agg.Search(context.Background(), search.Request{
			Query:     "q",
			Strategy:  "max",
			Provider:  "firecrawl",
			Providers: []string{"exa", "tavily"},
		})
		if err != nil {
			t.Fatalf("Search() error = %v", err)
		}
		if resp.ProviderUsed != "max(tavily+exa)" {
			t.Fatalf("ProviderUsed = %q, want max(tavily+exa)", resp.ProviderUsed)
		}
		if tavily.Calls() != 1 || exa.Calls() != 1 || firecrawl.Calls() != 0 {
			t.Fatalf("calls tavily=%d exa=%d firecrawl=%d, want 1/1/0",
				tavily.Calls(), exa.Calls(), firecrawl.Calls())
		}
	})

	t.Run("singular provider validated but ignored for selection", func(t *testing.T) {
		t.Parallel()
		tavily := &stubProvider{name: "tavily"}
		firecrawl := &stubProvider{name: "firecrawl"}
		exa := &stubProvider{name: "exa"}
		agg := search.NewAggregator([]provider.SearchProvider{tavily, firecrawl, exa}, search.Options{
			Timeout:  time.Second,
			Priority: []string{"tavily", "firecrawl", "exa"},
		})
		resp, err := agg.Search(context.Background(), search.Request{
			Query:    "q",
			Strategy: "max",
			Provider: "exa",
		})
		if err != nil {
			t.Fatalf("Search() error = %v", err)
		}
		if resp.ProviderUsed != "max(tavily+firecrawl+exa)" {
			t.Fatalf("ProviderUsed = %q, want all providers", resp.ProviderUsed)
		}
		if tavily.Calls() != 1 || firecrawl.Calls() != 1 || exa.Calls() != 1 {
			t.Fatalf("calls tavily=%d firecrawl=%d exa=%d, want 1 each",
				tavily.Calls(), firecrawl.Calls(), exa.Calls())
		}
	})

	t.Run("singular unknown rejected", func(t *testing.T) {
		t.Parallel()
		var calls atomic.Int32
		alpha := &stubProvider{name: "alpha", fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
			calls.Add(1)
			return provider.SearchOutput{}, nil
		}}
		agg := search.NewAggregator([]provider.SearchProvider{alpha}, search.Options{Timeout: time.Second})
		resp, err := agg.Search(context.Background(), search.Request{Query: "q", Strategy: "max", Provider: "nope"})
		if resp != nil {
			t.Fatalf("response = %+v, want nil", resp)
		}
		var unknown *search.UnknownProviderError
		if !errors.As(err, &unknown) || unknown.Name != "nope" {
			t.Fatalf("error = %v, want UnknownProviderError nope", err)
		}
		if calls.Load() != 0 {
			t.Fatalf("provider calls = %d, want 0", calls.Load())
		}
	})

	t.Run("plural unknown or unsupported rejected", func(t *testing.T) {
		t.Parallel()
		var alphaCalls, limitedCalls atomic.Int32
		alpha := &stubProvider{name: "alpha", fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
			alphaCalls.Add(1)
			return provider.SearchOutput{}, nil
		}}
		limited := &capabilityProvider{
			stubProvider: &stubProvider{name: "limited", fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
				limitedCalls.Add(1)
				return provider.SearchOutput{}, nil
			}},
			caps: provider.Capabilities{provider.CapExtract},
		}
		agg := search.NewAggregator([]provider.SearchProvider{alpha, limited}, search.Options{Timeout: time.Second})
		cases := []struct {
			name     string
			req      search.Request
			wantName string
		}{
			{name: "unknown", req: search.Request{Query: "q", Strategy: "max", Providers: []string{"alpha", "nope"}}, wantName: "nope"},
			{name: "unsupported", req: search.Request{Query: "q", Strategy: "max", Providers: []string{"limited"}}, wantName: "limited"},
			{name: "singular unsupported", req: search.Request{Query: "q", Strategy: "max", Provider: "limited"}, wantName: "limited"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				resp, err := agg.Search(context.Background(), tc.req)
				if resp != nil {
					t.Fatalf("response = %+v, want nil", resp)
				}
				var unknown *search.UnknownProviderError
				if !errors.As(err, &unknown) || unknown.Name != tc.wantName {
					t.Fatalf("error = %v, want UnknownProviderError %q", err, tc.wantName)
				}
			})
		}
		if alphaCalls.Load() != 0 || limitedCalls.Load() != 0 {
			t.Fatalf("calls alpha=%d limited=%d, want 0", alphaCalls.Load(), limitedCalls.Load())
		}
	})

	t.Run("only non-search provider configured fails with ErrNoProviders", func(t *testing.T) {
		t.Parallel()
		limited := &capabilityProvider{
			stubProvider: &stubProvider{name: "limited"},
			caps:         provider.Capabilities{provider.CapExtract},
		}
		agg := search.NewAggregator([]provider.SearchProvider{limited}, search.Options{Timeout: time.Second})
		resp, err := agg.Search(context.Background(), search.Request{Query: "q", Strategy: "max"})
		if resp != nil {
			t.Fatalf("response = %+v, want nil", resp)
		}
		if !errors.Is(err, search.ErrNoProviders) {
			t.Fatalf("error = %v, want ErrNoProviders", err)
		}
	})
}

func TestSearchStrategyMaxCorroborationAndLimit(t *testing.T) {
	t.Parallel()
	tavily := &stubProvider{name: "tavily", fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
		return provider.SearchOutput{Results: []provider.SearchResult{
			{URL: "https://shared.test/page?utm_source=t", Title: "Shared T", Snippet: fullQualitySnippet},
			{URL: "https://t-uniq.test/a", Title: "Tavily Unique", Snippet: "Distributed consensus protocols coordinate replicated state across servers."},
		}}, nil
	}}
	exa := &stubProvider{name: "exa", fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
		return provider.SearchOutput{Results: []provider.SearchResult{
			{URL: "https://shared.test/page/", Title: "Shared E", Snippet: fullQualitySnippet},
			{URL: "https://e-uniq.test/b", Title: "Exa Unique", Snippet: "Marine biology studies coral reef ecosystems in tropical waters."},
		}}, nil
	}}
	firecrawl := &stubProvider{name: "firecrawl", fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
		return provider.SearchOutput{Results: []provider.SearchResult{
			{URL: "https://shared.test/page?utm_source=f", Title: "Shared FC", Snippet: fullQualitySnippet, Content: strings.Repeat("f", 60)},
			{URL: "https://f-uniq.test/c", Title: "Firecrawl Unique", Snippet: "Medieval architecture features stone vaults and flying buttresses."},
		}}, nil
	}}
	agg := search.NewAggregator([]provider.SearchProvider{tavily, exa, firecrawl}, search.Options{
		Timeout:  time.Second,
		Priority: []string{"tavily", "exa", "firecrawl"},
	})
	resp, err := agg.Search(context.Background(), search.Request{Query: "q", Strategy: "max"})
	if err != nil {
		t.Fatalf("Search() error = %v", err)
	}
	if resp.ProviderUsed != "max(tavily+exa+firecrawl)" {
		t.Fatalf("ProviderUsed = %q", resp.ProviderUsed)
	}
	if len(resp.Results) != 4 {
		t.Fatalf("results = %+v, want 4", resp.Results)
	}
	wantOrder := []string{
		"https://shared.test/page?utm_source=f",
		"https://t-uniq.test/a",
		"https://e-uniq.test/b",
		"https://f-uniq.test/c",
	}
	if got := resultURLs(resp.Results); !slices.Equal(got, wantOrder) {
		t.Fatalf("order = %v, want %v", got, wantOrder)
	}
	shared := resp.Results[0]
	if shared.Title != "Shared FC" || shared.Provider != "tavily" ||
		shared.Corroboration != 3 || !slices.Equal(shared.CorroboratedBy, []string{"tavily", "exa", "firecrawl"}) {
		t.Fatalf("shared result = %+v", shared)
	}
	assertScore(t, "shared", shared.Score, (1.0+0.7+0.7)/60)
	if resp.Results[1].Corroboration != 1 || !slices.Equal(resp.Results[1].CorroboratedBy, []string{"tavily"}) {
		t.Fatalf("tavily unique = %+v", resp.Results[1])
	}
	assertScore(t, "tavily unique", resp.Results[1].Score, 1.0/61)
	assertScore(t, "exa unique", resp.Results[2].Score, 0.7/61)
	assertScore(t, "firecrawl unique", resp.Results[3].Score, 0.7/61)
	if !slices.Equal(resp.Results[2].CorroboratedBy, []string{"exa"}) ||
		!slices.Equal(resp.Results[3].CorroboratedBy, []string{"firecrawl"}) {
		t.Fatalf("unique attribution = %+v / %+v", resp.Results[2], resp.Results[3])
	}

	limited, err := agg.Search(context.Background(), search.Request{Query: "limit query", Strategy: "max", MaxResults: 2})
	if err != nil {
		t.Fatalf("limited Search() error = %v", err)
	}
	if len(limited.Results) != 2 || limited.Results[0].URL != wantOrder[0] || limited.Results[1].URL != wantOrder[1] {
		t.Fatalf("limited results = %v, want first two", resultURLs(limited.Results))
	}
}

func TestSearchStrategyMaxAnswerHandling(t *testing.T) {
	t.Parallel()

	t.Run("first successful non-empty answer wins", func(t *testing.T) {
		t.Parallel()
		tavily := &stubProvider{name: "tavily", fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
			return provider.SearchOutput{}, errors.New("tavily down\nline")
		}}
		exa := &stubProvider{name: "exa", fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
			return provider.SearchOutput{
				Results: []provider.SearchResult{{URL: "https://exa.test/a", Title: "Exa", Snippet: "Marine biology studies coral reef ecosystems in tropical waters."}},
				Answer:  "exa answer",
			}, nil
		}}
		firecrawl := &stubProvider{name: "firecrawl", fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
			return provider.SearchOutput{
				Results: []provider.SearchResult{{URL: "https://firecrawl.test/b", Title: "Firecrawl", Snippet: "Medieval architecture features stone vaults and flying buttresses."}},
				Answer:  "firecrawl answer",
			}, nil
		}}
		agg := search.NewAggregator([]provider.SearchProvider{tavily, exa, firecrawl}, search.Options{
			Timeout:  time.Second,
			Priority: []string{"tavily", "exa", "firecrawl"},
		})
		resp, err := agg.Search(context.Background(), search.Request{Query: "q", Strategy: "max"})
		if err != nil {
			t.Fatalf("Search() error = %v", err)
		}
		if resp.Answer != "exa answer" {
			t.Fatalf("Answer = %q, want exa answer", resp.Answer)
		}
		if len(resp.ProviderErrors) != 1 ||
			resp.ProviderErrors[0] != (search.ProviderError{Provider: "tavily", Message: "tavily down line", Error: "tavily down line", Code: provider.ErrorCodeUnknown, DocsURL: provider.ErrorsDocsURL + "#unknown"}) {
			t.Fatalf("ProviderErrors = %+v", resp.ProviderErrors)
		}
		if len(resp.Results) != 2 {
			t.Fatalf("results = %+v, want 2", resp.Results)
		}
		for _, stub := range []*stubProvider{exa, firecrawl} {
			queries := stub.Queries()
			wantAnswer := stub.Name() == "exa"
			if len(queries) != 1 || queries[0].IncludeAnswer != wantAnswer {
				t.Fatalf("%s queries = %+v, want IncludeAnswer %v", stub.Name(), queries, wantAnswer)
			}
		}
	})

	t.Run("skips empty answer on earlier successful leg", func(t *testing.T) {
		t.Parallel()
		tavily := &stubProvider{name: "tavily", fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
			return provider.SearchOutput{Results: []provider.SearchResult{fullResult("https://tavily.test/a", "Tavily")}}, nil
		}}
		exa := &stubProvider{name: "exa", fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
			return provider.SearchOutput{
				Results: []provider.SearchResult{fullResult("https://exa.test/b", "Exa")},
				Answer:  "exa backup",
			}, nil
		}}
		agg := search.NewAggregator([]provider.SearchProvider{tavily, exa}, search.Options{Timeout: time.Second})
		resp, err := agg.Search(context.Background(), search.Request{Query: "q", Strategy: "max"})
		if err != nil {
			t.Fatalf("Search() error = %v", err)
		}
		if resp.Answer != "exa backup" {
			t.Fatalf("Answer = %q, want exa backup", resp.Answer)
		}
	})

	t.Run("concise and include answer false suppress answer", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			name string
			req  search.Request
		}{
			{name: "concise", req: search.Request{Query: "q", Strategy: "max", ResponseFormat: "concise"}},
			{name: "include answer false", req: search.Request{Query: "q", Strategy: "max", IncludeAnswer: new(false)}},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				stub := &stubProvider{name: "tavily", fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
					return provider.SearchOutput{
						Results: []provider.SearchResult{fullResult("https://tavily.test/a", "Tavily")},
						Answer:  "provider answer",
					}, nil
				}}
				agg := search.NewAggregator([]provider.SearchProvider{stub}, search.Options{Timeout: time.Second})
				req := tc.req
				resp, err := agg.Search(context.Background(), req)
				if err != nil {
					t.Fatalf("Search() error = %v", err)
				}
				if resp.Answer != "" {
					t.Fatalf("Answer = %q, want empty", resp.Answer)
				}
				queries := stub.Queries()
				if len(queries) != 1 || queries[0].IncludeAnswer {
					t.Fatalf("queries = %+v, want IncludeAnswer false", queries)
				}
			})
		}
	})
}

func TestSearchStrategyMaxCitationsAndScrape(t *testing.T) {
	t.Parallel()

	t.Run("citations dedupe explicit and derived", func(t *testing.T) {
		t.Parallel()
		tavily := &stubProvider{name: "tavily", fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
			return provider.SearchOutput{
				Results: []provider.SearchResult{fullResult("https://cite.test/res-t", "Res T")},
				Citations: []provider.Citation{
					{URL: ""},
					{Title: "T1", URL: "https://cite.test/a?utm_source=t", Snippet: "s1"},
				},
			}, nil
		}}
		exa := &stubProvider{name: "exa", fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
			return provider.SearchOutput{
				Results: []provider.SearchResult{fullResult("https://cite.test/res-e", "Res E")},
				Citations: []provider.Citation{
					{Title: "T1 dup", URL: "https://cite.test/a/", Snippet: "dup"},
					{Title: "E2", URL: "https://cite.test/b"},
				},
			}, nil
		}}
		firecrawl := &stubProvider{name: "firecrawl", fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
			return provider.SearchOutput{Results: []provider.SearchResult{
				{Title: "F Result", URL: "https://cite.test/c?utm_source=f", Snippet: "fs"},
				{Title: "Dup B", URL: "https://cite.test/b/", Snippet: "dup"},
			}}, nil
		}}
		agg := search.NewAggregator([]provider.SearchProvider{tavily, exa, firecrawl}, search.Options{
			Timeout:  time.Second,
			Priority: []string{"tavily", "exa", "firecrawl"},
		})
		resp, err := agg.Search(context.Background(), search.Request{Query: "q", Strategy: "max"})
		if err != nil {
			t.Fatalf("Search() error = %v", err)
		}
		want := []provider.Citation{
			{Title: "T1", URL: "https://cite.test/a?utm_source=t", Snippet: "s1"},
			{Title: "E2", URL: "https://cite.test/b"},
			{Title: "F Result", URL: "https://cite.test/c?utm_source=f", Snippet: "fs"},
		}
		if !slices.Equal(resp.Citations, want) {
			t.Fatalf("Citations = %+v, want %+v", resp.Citations, want)
		}
	})

	t.Run("blank provider citations fall back to leg results", func(t *testing.T) {
		t.Parallel()
		tavily := &stubProvider{name: "tavily", fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
			return provider.SearchOutput{
				Results:   []provider.SearchResult{fullResult("https://tavily.test/res", "Tavily Result")},
				Citations: []provider.Citation{{URL: ""}, {URL: "   "}},
			}, nil
		}}
		exa := &stubProvider{name: "exa", fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
			return provider.SearchOutput{
				Results: []provider.SearchResult{fullResult("https://exa.test/res", "Exa Result")},
			}, nil
		}}
		agg := search.NewAggregator([]provider.SearchProvider{tavily, exa}, search.Options{
			Timeout:  time.Second,
			Priority: []string{"tavily", "exa"},
		})
		resp, err := agg.Search(context.Background(), search.Request{Query: "q", Strategy: "max"})
		if err != nil {
			t.Fatalf("Search() error = %v", err)
		}
		want := []provider.Citation{
			{Title: "Tavily Result", URL: "https://tavily.test/res", Snippet: fullQualitySnippet},
			{Title: "Exa Result", URL: "https://exa.test/res", Snippet: fullQualitySnippet},
		}
		if !slices.Equal(resp.Citations, want) {
			t.Fatalf("Citations = %+v, want %+v", resp.Citations, want)
		}
	})

	t.Run("scrapes top five results and ignores failures", func(t *testing.T) {
		t.Parallel()
		const resultCount = 7
		results := make([]provider.SearchResult, resultCount)
		snippets := []string{
			"Distributed consensus protocols coordinate replicated state across servers.",
			"Marine biology studies coral reef ecosystems in tropical waters.",
			"Medieval architecture features stone vaults and flying buttresses.",
			"Ancient Roman aqueducts transported water across long distances.",
			"Renaissance painters developed perspective techniques in Florence.",
			"Quantum computing experiments explore error correction techniques.",
			"Glaciology tracks ice sheet dynamics and alpine glacier retreat.",
		}
		for i := range results {
			results[i] = provider.SearchResult{
				URL:     fmt.Sprintf("https://pages.test/%d", i),
				Title:   fmt.Sprintf("Page %d", i),
				Snippet: snippets[i],
			}
		}
		stub := &stubProvider{name: "tavily", fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
			return provider.SearchOutput{Results: results}, nil
		}}
		extractor := &stubExtractor{fn: func(_ context.Context, url string, _ extract.ExtractOptions) (provider.ExtractResult, error) {
			if url == "https://pages.test/2" {
				return provider.ExtractResult{}, errors.New("scrape failed")
			}
			return provider.ExtractResult{URL: url, Content: "scraped " + url}, nil
		}}
		agg := search.NewAggregator([]provider.SearchProvider{stub}, search.Options{
			Timeout:   time.Second,
			Extractor: extractor,
		})
		resp, err := agg.Search(context.Background(), search.Request{Query: "q", Strategy: "max", MaxResults: 10})
		if err != nil {
			t.Fatalf("Search() error = %v", err)
		}
		if len(resp.Results) != resultCount {
			t.Fatalf("results = %d, want %d", len(resp.Results), resultCount)
		}
		calls := extractor.Calls()
		if len(calls) != 5 {
			t.Fatalf("extractor calls = %d, want 5", len(calls))
		}
		seen := map[string]bool{}
		for _, call := range calls {
			seen[call.url] = true
			if call.opts.MaxChars != 50000 {
				t.Fatalf("scrape MaxChars = %d, want 50000", call.opts.MaxChars)
			}
			if call.opts.OnlyMainContent == nil || !*call.opts.OnlyMainContent {
				t.Fatalf("scrape OnlyMainContent = %v, want true", call.opts.OnlyMainContent)
			}
		}
		for i := range 5 {
			url := fmt.Sprintf("https://pages.test/%d", i)
			if !seen[url] {
				t.Fatalf("extractor did not receive top-5 URL %q; saw %v", url, seen)
			}
			wantContent := "scraped " + url
			if i == 2 {
				wantContent = ""
			}
			if resp.Results[i].Content != wantContent {
				t.Fatalf("result[%d].Content = %q, want %q", i, resp.Results[i].Content, wantContent)
			}
			if resp.Results[i].Snippet != snippets[i] {
				t.Fatalf("result[%d].Snippet changed: %q", i, resp.Results[i].Snippet)
			}
		}
		for _, url := range []string{"https://pages.test/5", "https://pages.test/6"} {
			if seen[url] {
				t.Fatalf("extractor scraped beyond top 5: %q", url)
			}
		}
		for i := 5; i < resultCount; i++ {
			if resp.Results[i].Content != "" {
				t.Fatalf("result[%d].Content = %q, want empty", i, resp.Results[i].Content)
			}
		}
	})
}

func TestSearchStrategyMaxAllFailAndOuterContext(t *testing.T) {
	t.Parallel()

	t.Run("all providers fail returns AllFailedError", func(t *testing.T) {
		t.Parallel()
		tavily := &stubProvider{name: "tavily", fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
			return provider.SearchOutput{}, errors.New("t\nfail")
		}}
		exa := &stubProvider{name: "exa", fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
			return provider.SearchOutput{}, errors.New("e\tfail")
		}}
		firecrawl := &stubProvider{name: "firecrawl", fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
			return provider.SearchOutput{}, errors.New("f fail")
		}}
		agg := search.NewAggregator([]provider.SearchProvider{tavily, exa, firecrawl}, search.Options{
			Timeout:  time.Second,
			Priority: []string{"tavily", "exa", "firecrawl"},
		})
		resp, err := agg.Search(context.Background(), search.Request{Query: "q", Strategy: "max"})
		if resp != nil {
			t.Fatalf("response = %+v, want nil", resp)
		}
		var allFailed *search.AllFailedError
		if !errors.As(err, &allFailed) {
			t.Fatalf("error = %v, want AllFailedError", err)
		}
		want := []search.ProviderError{
			{Provider: "tavily", Message: "t fail", Error: "t fail", Code: provider.ErrorCodeUnknown, DocsURL: provider.ErrorsDocsURL + "#unknown"},
			{Provider: "exa", Message: "e fail", Error: "e fail", Code: provider.ErrorCodeUnknown, DocsURL: provider.ErrorsDocsURL + "#unknown"},
			{Provider: "firecrawl", Message: "f fail", Error: "f fail", Code: provider.ErrorCodeUnknown, DocsURL: provider.ErrorsDocsURL + "#unknown"},
		}
		if !slices.Equal(allFailed.Errors, want) {
			t.Fatalf("errors = %+v, want %+v", allFailed.Errors, want)
		}
		if strings.ContainsAny(err.Error(), "\r\n\t") {
			t.Fatalf("error not single-line: %q", err.Error())
		}
	})

	t.Run("pre-canceled context returns context error without calls", func(t *testing.T) {
		t.Parallel()
		var calls atomic.Int32
		stub := &stubProvider{name: "tavily", fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
			calls.Add(1)
			return provider.SearchOutput{}, nil
		}}
		agg := search.NewAggregator([]provider.SearchProvider{stub}, search.Options{Timeout: time.Second})
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		resp, err := agg.Search(ctx, search.Request{Query: "q", Strategy: "max"})
		if resp != nil {
			t.Fatalf("response = %+v, want nil", resp)
		}
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("error = %v, want context.Canceled", err)
		}
		if calls.Load() != 0 {
			t.Fatalf("provider calls = %d, want 0", calls.Load())
		}
	})

	t.Run("mid-flight cancellation surfaces context error", func(t *testing.T) {
		t.Parallel()
		entered := make(chan struct{}, 1)
		release := make(chan struct{})
		var releaseOnce sync.Once
		releaseFn := func() { releaseOnce.Do(func() { close(release) }) }
		defer releaseFn()
		stub := &stubProvider{name: "tavily", fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
			entered <- struct{}{}
			<-release
			return provider.SearchOutput{Results: []provider.SearchResult{fullResult("https://slow.test/a", "Slow")}}, nil
		}}
		agg := search.NewAggregator([]provider.SearchProvider{stub}, search.Options{Timeout: 5 * time.Second})
		ctx, cancel := context.WithCancel(context.Background())
		type outcome struct {
			resp *search.Response
			err  error
		}
		done := make(chan outcome, 1)
		go func() {
			resp, err := agg.Search(ctx, search.Request{Query: "q", Strategy: "max"})
			done <- outcome{resp, err}
		}()
		select {
		case <-entered:
		case <-time.After(2 * time.Second):
			t.Fatal("provider was not called")
		}
		cancel()
		releaseFn()
		out := <-done
		if out.resp != nil {
			t.Fatalf("response = %+v, want nil", out.resp)
		}
		if !errors.Is(out.err, context.Canceled) {
			t.Fatalf("error = %v, want context.Canceled", out.err)
		}
	})
}

func TestSearchProviderWeights(t *testing.T) {
	t.Parallel()
	check := func(t *testing.T, resp *search.Response, wantOrder []string, wantScores map[string]float64) {
		t.Helper()
		if got := resultURLs(resp.Results); !slices.Equal(got, wantOrder) {
			t.Fatalf("order = %v, want %v", got, wantOrder)
		}
		for _, item := range resp.Results {
			assertScore(t, item.URL, item.Score, wantScores[item.URL])
		}
	}
	snippets := map[string]string{
		"alpha":     "Distributed consensus protocols coordinate replicated state across servers.",
		"beta":      "Marine biology studies coral reef ecosystems in tropical waters.",
		"tavily":    "Medieval architecture features stone vaults and flying buttresses.",
		"firecrawl": "Ancient Roman aqueducts transported water across long distances.",
		"exa":       "Quantum computing experiments explore error correction techniques.",
	}
	newStub := func(name, url string) *stubProvider {
		return &stubProvider{name: name, fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
			return provider.SearchOutput{Results: []provider.SearchResult{{
				URL:     url,
				Title:   name,
				Snippet: snippets[name],
			}}}, nil
		}}
	}

	t.Run("explicit multiplies base weights", func(t *testing.T) {
		t.Parallel()
		run := func(weights map[string]float64) *search.Response {
			alpha := newStub("alpha", "https://alpha.test/only")
			beta := newStub("beta", "https://beta.test/only")
			agg := search.NewAggregator([]provider.SearchProvider{alpha, beta}, search.Options{
				Timeout: time.Second,
				Weights: weights,
			})
			resp, err := agg.Search(context.Background(), search.Request{Query: "q", Providers: []string{"alpha", "beta"}})
			if err != nil {
				t.Fatalf("Search() error = %v", err)
			}
			return resp
		}
		check(t, run(nil),
			[]string{"https://alpha.test/only", "https://beta.test/only"},
			map[string]float64{"https://alpha.test/only": 1.0 / 60, "https://beta.test/only": 0.7 / 60})
		check(t, run(map[string]float64{"beta": 2}),
			[]string{"https://beta.test/only", "https://alpha.test/only"},
			map[string]float64{"https://alpha.test/only": 1.0 / 60, "https://beta.test/only": 1.4 / 60})
	})

	t.Run("blend multiplies base weights", func(t *testing.T) {
		t.Parallel()
		run := func(weights map[string]float64) *search.Response {
			tavily := newStub("tavily", "https://tavily.test/only")
			firecrawl := newStub("firecrawl", "https://firecrawl.test/only")
			agg := search.NewAggregator([]provider.SearchProvider{tavily, firecrawl}, search.Options{
				Timeout:  time.Second,
				Weights:  weights,
				Priority: []string{"tavily", "firecrawl"},
			})
			resp, err := agg.Search(context.Background(), search.Request{Query: "population of Tokyo", Mode: "docs"})
			if err != nil {
				t.Fatalf("Search() error = %v", err)
			}
			if resp.ProviderUsed != "blended(tavily+firecrawl)" {
				t.Fatalf("ProviderUsed = %q, want blended", resp.ProviderUsed)
			}
			return resp
		}
		check(t, run(nil),
			[]string{"https://tavily.test/only", "https://firecrawl.test/only"},
			map[string]float64{"https://tavily.test/only": 1.0 / 60, "https://firecrawl.test/only": 0.7 / 60})
		check(t, run(map[string]float64{"firecrawl": 2}),
			[]string{"https://firecrawl.test/only", "https://tavily.test/only"},
			map[string]float64{"https://tavily.test/only": 1.0 / 60, "https://firecrawl.test/only": 1.4 / 60})
	})

	t.Run("max multiplies base weights", func(t *testing.T) {
		t.Parallel()
		run := func(weights map[string]float64) *search.Response {
			tavily := newStub("tavily", "https://tavily.test/only")
			exa := newStub("exa", "https://exa.test/only")
			firecrawl := newStub("firecrawl", "https://firecrawl.test/only")
			agg := search.NewAggregator([]provider.SearchProvider{tavily, exa, firecrawl}, search.Options{
				Timeout:  time.Second,
				Weights:  weights,
				Priority: []string{"tavily", "exa", "firecrawl"},
			})
			resp, err := agg.Search(context.Background(), search.Request{Query: "q", Strategy: "max"})
			if err != nil {
				t.Fatalf("Search() error = %v", err)
			}
			return resp
		}
		base := map[string]float64{
			"https://tavily.test/only":    1.0 / 60,
			"https://exa.test/only":       0.7 / 60,
			"https://firecrawl.test/only": 0.7 / 60,
		}
		check(t, run(nil),
			[]string{"https://tavily.test/only", "https://exa.test/only", "https://firecrawl.test/only"},
			base)
		check(t, run(map[string]float64{"firecrawl": 3}),
			[]string{"https://firecrawl.test/only", "https://tavily.test/only", "https://exa.test/only"},
			map[string]float64{
				"https://tavily.test/only":    1.0 / 60,
				"https://exa.test/only":       0.7 / 60,
				"https://firecrawl.test/only": 2.1 / 60,
			})
	})
}

func TestSearchStrategyMaxCacheAndForceFresh(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	stub := &stubProvider{name: "tavily", fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
		n := calls.Add(1)
		return provider.SearchOutput{
			Results:   []provider.SearchResult{fullResult(fmt.Sprintf("https://max-cache.test/%d", n), fmt.Sprintf("Call %d", n))},
			Answer:    fmt.Sprintf("answer %d", n),
			Citations: []provider.Citation{{Title: "Cite", URL: "https://cite.test"}},
		}, nil
	}}
	agg := search.NewAggregator([]provider.SearchProvider{stub}, search.Options{
		Timeout:       time.Second,
		CacheTTL:      time.Minute,
		CacheCapacity: 16,
	})
	req := search.Request{Query: "max cache", Strategy: "max"}
	resp1, err := agg.Search(context.Background(), req)
	if err != nil {
		t.Fatalf("first Search() error = %v", err)
	}
	if resp1.Results[0].Title != "Call 1" || resp1.Answer != "answer 1" {
		t.Fatalf("first response = %+v", resp1)
	}
	resp2, err := agg.Search(context.Background(), req)
	if err != nil {
		t.Fatalf("second Search() error = %v", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("calls = %d, want 1 (cache hit)", calls.Load())
	}
	if resp2.Results[0].Title != "Call 1" || resp2.Answer != "answer 1" {
		t.Fatalf("cached response = %+v", resp2)
	}
	alias, err := agg.Search(context.Background(), search.Request{Query: "max cache", Strategy: "maximum"})
	if err != nil {
		t.Fatalf("alias Search() error = %v", err)
	}
	if calls.Load() != 1 || alias.Results[0].Title != "Call 1" {
		t.Fatalf("alias calls=%d title=%q, want cached Call 1", calls.Load(), alias.Results[0].Title)
	}
	resp1.Results[0].Title = "mutated"
	resp1.Answer = "mutated answer"
	resp1.Citations[0].Title = "mutated cite"
	resp1.RouteDebug.Intent = "mutated"
	resp3, err := agg.Search(context.Background(), req)
	if err != nil {
		t.Fatalf("third Search() error = %v", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("calls = %d, want 1", calls.Load())
	}
	if resp3.Results[0].Title != "Call 1" || resp3.Answer != "answer 1" ||
		resp3.Citations[0].Title != "Cite" || resp3.RouteDebug == nil || resp3.RouteDebug.Intent != "factual" {
		t.Fatalf("cached response was mutated: %+v", resp3)
	}
	fresh, err := agg.Search(context.Background(), search.Request{Query: "max cache", Strategy: "max", ForceFresh: true})
	if err != nil {
		t.Fatalf("force fresh Search() error = %v", err)
	}
	if fresh.Results[0].Title != "Call 2" {
		t.Fatalf("force fresh title = %q, want Call 2", fresh.Results[0].Title)
	}
	again, err := agg.Search(context.Background(), req)
	if err != nil {
		t.Fatalf("cached Search() error = %v", err)
	}
	if again.Results[0].Title != "Call 1" {
		t.Fatalf("cached title = %q, want untouched Call 1", again.Results[0].Title)
	}
	fresh2, err := agg.Search(context.Background(), search.Request{Query: "max cache", Strategy: "max", ForceFresh: true})
	if err != nil {
		t.Fatalf("second force fresh Search() error = %v", err)
	}
	if fresh2.Results[0].Title != "Call 3" {
		t.Fatalf("second force fresh title = %q, want Call 3", fresh2.Results[0].Title)
	}
	if calls.Load() != 3 {
		t.Fatalf("calls = %d, want 3", calls.Load())
	}
}

func TestSearchExplainValidation(t *testing.T) {
	t.Parallel()

	t.Run("empty query", func(t *testing.T) {
		t.Parallel()
		agg := search.NewAggregator([]provider.SearchProvider{&stubProvider{name: "tavily"}}, search.Options{Timeout: time.Second})
		exp, err := agg.Explain(context.Background(), search.Request{Query: "   "})
		if exp != nil || !errors.Is(err, search.ErrEmptyQuery) {
			t.Fatalf("Explain() = %+v, %v; want ErrEmptyQuery", exp, err)
		}
	})

	t.Run("no providers", func(t *testing.T) {
		t.Parallel()
		agg := search.NewAggregator(nil, search.Options{Timeout: time.Second})
		exp, err := agg.Explain(context.Background(), search.Request{Query: "q"})
		if exp != nil || !errors.Is(err, search.ErrNoProviders) {
			t.Fatalf("Explain() = %+v, %v; want ErrNoProviders", exp, err)
		}
	})

	t.Run("context canceled", func(t *testing.T) {
		t.Parallel()
		var calls atomic.Int32
		stub := &stubProvider{name: "tavily", fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
			calls.Add(1)
			return provider.SearchOutput{}, nil
		}}
		agg := search.NewAggregator([]provider.SearchProvider{stub}, search.Options{Timeout: time.Second})
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		exp, err := agg.Explain(ctx, search.Request{Query: "q"})
		if exp != nil || !errors.Is(err, context.Canceled) {
			t.Fatalf("Explain() = %+v, %v; want context.Canceled", exp, err)
		}
		if calls.Load() != 0 {
			t.Fatalf("provider calls = %d, want 0", calls.Load())
		}
	})

	t.Run("invalid provider selections", func(t *testing.T) {
		t.Parallel()
		var alphaCalls atomic.Int32
		alpha := &stubProvider{name: "alpha", fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
			alphaCalls.Add(1)
			return provider.SearchOutput{}, nil
		}}
		limited := &capabilityProvider{
			stubProvider: &stubProvider{name: "limited"},
			caps:         provider.Capabilities{provider.CapExtract},
		}
		agg := search.NewAggregator([]provider.SearchProvider{alpha, limited}, search.Options{Timeout: time.Second})
		cases := []struct {
			name     string
			req      search.Request
			wantName string
		}{
			{name: "singular unknown", req: search.Request{Query: "q", Provider: "nope"}, wantName: "nope"},
			{name: "plural unknown", req: search.Request{Query: "q", Providers: []string{"alpha", "nope"}}, wantName: "nope"},
			{name: "singular unsupported", req: search.Request{Query: "q", Provider: "limited"}, wantName: "limited"},
			{name: "plural unsupported", req: search.Request{Query: "q", Providers: []string{"limited"}}, wantName: "limited"},
			{name: "max singular unknown", req: search.Request{Query: "q", Strategy: "max", Provider: "nope"}, wantName: "nope"},
			{name: "max plural unknown", req: search.Request{Query: "q", Strategy: "max", Providers: []string{"nope"}}, wantName: "nope"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				exp, err := agg.Explain(context.Background(), tc.req)
				if exp != nil {
					t.Fatalf("Explain() = %+v, want nil", exp)
				}
				var unknown *search.UnknownProviderError
				if !errors.As(err, &unknown) || unknown.Name != tc.wantName {
					t.Fatalf("error = %v, want UnknownProviderError %q", err, tc.wantName)
				}
			})
		}
		if alphaCalls.Load() != 0 {
			t.Fatalf("alpha calls = %d, want 0", alphaCalls.Load())
		}
	})

	t.Run("max with only non-search provider", func(t *testing.T) {
		t.Parallel()
		limited := &capabilityProvider{
			stubProvider: &stubProvider{name: "limited"},
			caps:         provider.Capabilities{provider.CapExtract},
		}
		agg := search.NewAggregator([]provider.SearchProvider{limited}, search.Options{Timeout: time.Second})
		exp, err := agg.Explain(context.Background(), search.Request{Query: "q", Strategy: "max"})
		if exp != nil || !errors.Is(err, search.ErrNoProviders) {
			t.Fatalf("Explain() = %+v, %v; want ErrNoProviders", exp, err)
		}
	})
}

func TestSearchExplainSingleRoute(t *testing.T) {
	t.Parallel()

	t.Run("default route fallback chain and provider entries", func(t *testing.T) {
		t.Parallel()
		tavily := &stubProvider{name: "tavily"}
		exa := &stubProvider{name: "exa"}
		firecrawl := &stubProvider{name: "firecrawl"}
		you := &stubProvider{name: "you"}
		agg := search.NewAggregator([]provider.SearchProvider{tavily, exa, firecrawl, you}, search.Options{Timeout: time.Second})
		exp, err := agg.Explain(context.Background(), search.Request{Query: "population of Tokyo", IncludeAnswer: new(false)})
		if err != nil {
			t.Fatalf("Explain() error = %v", err)
		}
		if exp.Query != "population of Tokyo" || exp.Intent != "factual" || exp.Strategy != "fast" ||
			exp.Provider != "exa" || exp.Reason != "Benchmark priority provider" {
			t.Fatalf("explanation = %+v", exp)
		}
		if exp.IncludeContent {
			t.Fatalf("IncludeContent = %v, want false", exp.IncludeContent)
		}
		if len(exp.BlendProviders) != 0 {
			t.Fatalf("BlendProviders = %v, want nil", exp.BlendProviders)
		}
		if !slices.Equal(exp.FallbackChain, []string{"exa", "firecrawl", "tavily", "you"}) {
			t.Fatalf("FallbackChain = %v, want [exa firecrawl tavily you]", exp.FallbackChain)
		}
		if len(exp.Providers) != 4 {
			t.Fatalf("Providers = %+v, want 4 entries", exp.Providers)
		}
		wantNames := []string{"exa", "firecrawl", "tavily", "you"}
		for i, name := range wantNames {
			entry := exp.Providers[i]
			if entry.Name != name || !entry.Search || entry.Extract || !entry.Healthy ||
				entry.HealthScore != 1 || entry.CircuitState != "closed" ||
				entry.CostPerCall != 0 || entry.Weight != 1 || !entry.Eligible {
				t.Fatalf("provider entry[%d] = %+v, want default explanation", i, entry)
			}
		}
		for _, stub := range []*stubProvider{tavily, exa, firecrawl, you} {
			if stub.Calls() != 0 {
				t.Fatalf("%s calls = %d, want 0", stub.Name(), stub.Calls())
			}
		}
	})

	t.Run("explicit single include content and fallback chain", func(t *testing.T) {
		t.Parallel()
		stub := &stubProvider{name: "tavily"}
		agg := search.NewAggregator([]provider.SearchProvider{stub}, search.Options{Timeout: time.Second})
		exp, err := agg.Explain(context.Background(), search.Request{
			Query:          "q",
			Provider:       "tavily",
			IncludeContent: true,
		})
		if err != nil {
			t.Fatalf("Explain() error = %v", err)
		}
		if exp.Provider != "tavily" || exp.Reason != "Explicitly specified tavily" ||
			exp.Intent != "factual" || exp.Strategy != "fast" || !exp.IncludeContent {
			t.Fatalf("explanation = %+v", exp)
		}
		if !slices.Equal(exp.FallbackChain, []string{"tavily"}) {
			t.Fatalf("fallback = %v, want [tavily]", exp.FallbackChain)
		}
		if stub.Calls() != 0 {
			t.Fatalf("provider calls = %d, want 0", stub.Calls())
		}
	})

	t.Run("single deep content route includes content", func(t *testing.T) {
		t.Parallel()
		firecrawl := &stubProvider{name: "firecrawl"}
		agg := search.NewAggregator([]provider.SearchProvider{firecrawl}, search.Options{Timeout: time.Second})
		exp, err := agg.Explain(context.Background(), search.Request{Query: "q", Mode: "research"})
		if err != nil {
			t.Fatalf("Explain() error = %v", err)
		}
		if exp.Provider != "firecrawl" || exp.Intent != "exploratory" || exp.Strategy != "deep" ||
			!exp.IncludeContent || exp.Reason != "Request needs content, prefer Firecrawl search + scrape" {
			t.Fatalf("explanation = %+v", exp)
		}
		if !slices.Equal(exp.FallbackChain, []string{"firecrawl"}) || len(exp.BlendProviders) != 0 {
			t.Fatalf("fallback/blend = %v/%v", exp.FallbackChain, exp.BlendProviders)
		}
	})

	t.Run("exa explicit fallback order", func(t *testing.T) {
		t.Parallel()
		stubs := []*stubProvider{
			{name: "tavily"},
			{name: "exa"},
			{name: "firecrawl"},
			{name: "you"},
		}
		provs := make([]provider.SearchProvider, len(stubs))
		for i, stub := range stubs {
			provs[i] = stub
		}
		agg := search.NewAggregator(provs, search.Options{Timeout: time.Second})
		exp, err := agg.Explain(context.Background(), search.Request{Query: "q", Provider: "exa"})
		if err != nil {
			t.Fatalf("Explain() error = %v", err)
		}
		if exp.Provider != "exa" {
			t.Fatalf("Provider = %q, want exa", exp.Provider)
		}
		if !slices.Equal(exp.FallbackChain, []string{"exa", "firecrawl", "tavily", "you"}) {
			t.Fatalf("FallbackChain = %v, want [exa firecrawl tavily you]", exp.FallbackChain)
		}
	})
}

func TestSearchExplainBlendAndMaxRoutes(t *testing.T) {
	t.Parallel()

	t.Run("balanced blend", func(t *testing.T) {
		t.Parallel()
		agg := search.NewAggregator([]provider.SearchProvider{
			&stubProvider{name: "tavily"},
			&stubProvider{name: "firecrawl"},
		}, search.Options{Timeout: time.Second})
		exp, err := agg.Explain(context.Background(), search.Request{Query: "population of Tokyo", Mode: "docs"})
		if err != nil {
			t.Fatalf("Explain() error = %v", err)
		}
		if exp.Intent != "resource" || exp.Strategy != "balanced" || exp.Provider != "firecrawl" ||
			exp.Reason != "Blended firecrawl+tavily" || exp.IncludeContent {
			t.Fatalf("explanation = %+v", exp)
		}
		if !slices.Equal(exp.BlendProviders, []string{"firecrawl", "tavily"}) {
			t.Fatalf("BlendProviders = %v, want [firecrawl tavily]", exp.BlendProviders)
		}
		if len(exp.FallbackChain) != 0 {
			t.Fatalf("FallbackChain = %v, want nil", exp.FallbackChain)
		}
	})

	t.Run("verify blend includes exa", func(t *testing.T) {
		t.Parallel()
		agg := search.NewAggregator([]provider.SearchProvider{
			&stubProvider{name: "tavily"},
			&stubProvider{name: "firecrawl"},
			&stubProvider{name: "exa"},
		}, search.Options{Timeout: time.Second})
		exp, err := agg.Explain(context.Background(), search.Request{Query: "React vs Vue"})
		if err != nil {
			t.Fatalf("Explain() error = %v", err)
		}
		if exp.Intent != "comparison" || exp.Strategy != "verify" || exp.Provider != "exa" ||
			exp.Reason != "Verify exa+firecrawl+tavily — corroboration counts attached" {
			t.Fatalf("explanation = %+v", exp)
		}
		if !slices.Equal(exp.BlendProviders, []string{"exa", "firecrawl", "tavily"}) {
			t.Fatalf("BlendProviders = %v, want [exa firecrawl tavily]", exp.BlendProviders)
		}
	})

	t.Run("deep blend without exa", func(t *testing.T) {
		t.Parallel()
		agg := search.NewAggregator([]provider.SearchProvider{
			&stubProvider{name: "tavily"},
			&stubProvider{name: "firecrawl"},
		}, search.Options{Timeout: time.Second})
		exp, err := agg.Explain(context.Background(), search.Request{Query: "population of Tokyo", Mode: "research"})
		if err != nil {
			t.Fatalf("Explain() error = %v", err)
		}
		if exp.Intent != "exploratory" || exp.Strategy != "deep" || exp.Provider != "firecrawl" ||
			!exp.IncludeContent || exp.Reason != "Deep firecrawl+tavily + content scrape" {
			t.Fatalf("explanation = %+v", exp)
		}
		if !slices.Equal(exp.BlendProviders, []string{"firecrawl", "tavily"}) {
			t.Fatalf("BlendProviders = %v, want [firecrawl tavily]", exp.BlendProviders)
		}
	})

	t.Run("deep exploratory with exa blends tavily and exa", func(t *testing.T) {
		t.Parallel()
		agg := search.NewAggregator([]provider.SearchProvider{
			&stubProvider{name: "tavily"},
			&stubProvider{name: "firecrawl"},
			&stubProvider{name: "exa"},
		}, search.Options{Timeout: time.Second})
		exp, err := agg.Explain(context.Background(), search.Request{Query: "population of Tokyo", Mode: "research"})
		if err != nil {
			t.Fatalf("Explain() error = %v", err)
		}
		if exp.Intent != "exploratory" || exp.Strategy != "deep" || exp.Provider != "firecrawl" ||
			!exp.IncludeContent || exp.Reason != "Deep exa+firecrawl + content scrape" {
			t.Fatalf("explanation = %+v", exp)
		}
		if !slices.Equal(exp.BlendProviders, []string{"exa", "firecrawl"}) {
			t.Fatalf("BlendProviders = %v, want [exa firecrawl]", exp.BlendProviders)
		}
	})

	t.Run("explicit plural providers", func(t *testing.T) {
		t.Parallel()
		agg := search.NewAggregator([]provider.SearchProvider{
			&stubProvider{name: "tavily"},
			&stubProvider{name: "firecrawl"},
			&stubProvider{name: "exa"},
		}, search.Options{Timeout: time.Second})
		exp, err := agg.Explain(context.Background(), search.Request{
			Query:     "q",
			Providers: []string{"exa", "tavily"},
		})
		if err != nil {
			t.Fatalf("Explain() error = %v", err)
		}
		if exp.Provider != "blended(exa+tavily)" || exp.Reason != "Explicit providers" ||
			exp.Intent != "factual" || exp.Strategy != "fast" || exp.IncludeContent {
			t.Fatalf("explanation = %+v", exp)
		}
		if !slices.Equal(exp.BlendProviders, []string{"exa", "tavily"}) {
			t.Fatalf("BlendProviders = %v, want [exa tavily]", exp.BlendProviders)
		}
		if len(exp.Providers) != 3 {
			t.Fatalf("Providers = %+v, want 3 entries", exp.Providers)
		}
		if !findProviderExplanation(t, exp.Providers, "tavily").Eligible ||
			!findProviderExplanation(t, exp.Providers, "exa").Eligible ||
			findProviderExplanation(t, exp.Providers, "firecrawl").Eligible {
			t.Fatalf("eligibility = %+v", exp.Providers)
		}
	})

	t.Run("max all providers and explicit subset", func(t *testing.T) {
		t.Parallel()
		limited := &capabilityProvider{
			stubProvider: &stubProvider{name: "limited"},
			caps:         provider.Capabilities{provider.CapExtract},
		}
		agg := search.NewAggregator([]provider.SearchProvider{
			&stubProvider{name: "tavily"},
			&stubProvider{name: "exa"},
			&stubProvider{name: "firecrawl"},
			limited,
		}, search.Options{Timeout: time.Second})
		exp, err := agg.Explain(context.Background(), search.Request{Query: "q", Strategy: "maximum"})
		if err != nil {
			t.Fatalf("Explain() error = %v", err)
		}
		if exp.Provider != "max" || exp.Strategy != "max" ||
			exp.Reason != "Maximum: all providers + corroboration + content scrape" || !exp.IncludeContent {
			t.Fatalf("explanation = %+v", exp)
		}
		if !slices.Equal(exp.BlendProviders, []string{"exa", "firecrawl", "tavily"}) {
			t.Fatalf("BlendProviders = %v, want all search providers", exp.BlendProviders)
		}
		if len(exp.Providers) != 4 {
			t.Fatalf("Providers = %+v, want 4 entries", exp.Providers)
		}
		if !findProviderExplanation(t, exp.Providers, "tavily").Eligible ||
			!findProviderExplanation(t, exp.Providers, "exa").Eligible ||
			!findProviderExplanation(t, exp.Providers, "firecrawl").Eligible ||
			findProviderExplanation(t, exp.Providers, "limited").Eligible {
			t.Fatalf("eligibility = %+v", exp.Providers)
		}
		if entry := findProviderExplanation(t, exp.Providers, "limited"); entry.Search || !entry.Extract {
			t.Fatalf("limited capabilities = %+v", entry)
		}

		subset, err := agg.Explain(context.Background(), search.Request{
			Query:     "q",
			Strategy:  "max",
			Providers: []string{"exa", "tavily"},
		})
		if err != nil {
			t.Fatalf("subset Explain() error = %v", err)
		}
		if !slices.Equal(subset.BlendProviders, []string{"exa", "tavily"}) {
			t.Fatalf("subset BlendProviders = %v, want [exa tavily]", subset.BlendProviders)
		}
		if !findProviderExplanation(t, subset.Providers, "tavily").Eligible ||
			!findProviderExplanation(t, subset.Providers, "exa").Eligible ||
			findProviderExplanation(t, subset.Providers, "firecrawl").Eligible ||
			findProviderExplanation(t, subset.Providers, "limited").Eligible {
			t.Fatalf("subset eligibility = %+v", subset.Providers)
		}
	})
}

func TestSearchExplainProviderCapabilitiesHealthCostWeight(t *testing.T) {
	t.Parallel()
	tracker := health.NewTracker()
	for range 3 {
		tracker.Record("savvy", true, 500*time.Millisecond)
	}
	for range 2 {
		tracker.Record("savvy", false, 500*time.Millisecond)
	}
	for range 5 {
		tracker.Record("sick", false, 5000*time.Millisecond)
	}
	if got := tracker.Score("savvy"); math.Abs(got-0.8) > 1e-12 {
		t.Fatalf("savvy score = %v, want 0.8", got)
	}
	savvy := &explainStatusProvider{
		stubProvider: &stubProvider{name: "savvy"},
		caps:         provider.Capabilities{provider.CapSearch, provider.CapExtract},
		circuit:      "half-open",
		keys:         2,
	}
	sick := &explainStatusProvider{
		stubProvider: &stubProvider{name: "sick"},
		caps:         provider.Capabilities{provider.CapSearch},
		circuit:      "open",
		keys:         0,
	}
	agg := search.NewAggregator([]provider.SearchProvider{savvy, sick}, search.Options{
		Timeout: time.Second,
		Health:  tracker,
		Weights: map[string]float64{"savvy": 2.5, "sick": 0.5},
		Costs:   map[string]float64{"savvy": 0.25, "sick": 1.5},
	})
	exp, err := agg.Explain(context.Background(), search.Request{Query: "q", Provider: "savvy"})
	if err != nil {
		t.Fatalf("Explain() error = %v", err)
	}
	savvyEntry := findProviderExplanation(t, exp.Providers, "savvy")
	if savvyEntry.Name != "savvy" || !savvyEntry.Search || !savvyEntry.Extract ||
		!savvyEntry.Healthy || math.Abs(savvyEntry.HealthScore-0.8) > 1e-12 ||
		savvyEntry.CircuitState != "half-open" || savvyEntry.CostPerCall != 0.25 ||
		savvyEntry.Weight != 2.5 || !savvyEntry.Eligible {
		t.Fatalf("savvy explanation = %+v", savvyEntry)
	}
	sickEntry := findProviderExplanation(t, exp.Providers, "sick")
	if sickEntry.Name != "sick" || !sickEntry.Search || sickEntry.Extract ||
		sickEntry.Healthy || sickEntry.HealthScore != 0 ||
		sickEntry.CircuitState != "open" || sickEntry.CostPerCall != 1.5 ||
		sickEntry.Weight != 0.5 || !sickEntry.Eligible {
		t.Fatalf("sick explanation = %+v", sickEntry)
	}
	if savvy.Calls() != 0 || sick.Calls() != 0 {
		t.Fatalf("calls savvy=%d sick=%d, want 0", savvy.Calls(), sick.Calls())
	}
}

func TestSearchExplainNoExecutionOrCacheSideEffects(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	stub := &stubProvider{name: "tavily", fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
		n := calls.Add(1)
		return provider.SearchOutput{Results: []provider.SearchResult{fullResult(fmt.Sprintf("https://explain.test/%d", n), fmt.Sprintf("Call %d", n))}}, nil
	}}
	agg := search.NewAggregator([]provider.SearchProvider{stub}, search.Options{
		Timeout:       time.Second,
		CacheTTL:      time.Minute,
		CacheCapacity: 16,
	})
	req := search.Request{Query: "explain cache"}
	for i := range 2 {
		exp, err := agg.Explain(context.Background(), req)
		if err != nil {
			t.Fatalf("Explain()[%d] error = %v", i, err)
		}
		if exp.Provider != "tavily" {
			t.Fatalf("Explain()[%d] Provider = %q, want tavily", i, exp.Provider)
		}
	}
	if calls.Load() != 0 {
		t.Fatalf("provider calls after Explain = %d, want 0", calls.Load())
	}
	resp, err := agg.Search(context.Background(), req)
	if err != nil {
		t.Fatalf("Search() error = %v", err)
	}
	if calls.Load() != 1 || resp.Results[0].Title != "Call 1" {
		t.Fatalf("calls=%d title=%q, want one real provider call (Explain must not write cache)",
			calls.Load(), resp.Results[0].Title)
	}
	if _, err := agg.Explain(context.Background(), req); err != nil {
		t.Fatalf("Explain() after cache error = %v", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("provider calls after Explain post-cache = %d, want 1", calls.Load())
	}
}

func TestSearchProviderPriorityOrdering(t *testing.T) {
	t.Parallel()

	t.Run("explain orders providers and fallback chain by priority", func(t *testing.T) {
		t.Parallel()
		stubs := []*stubProvider{
			{name: "tavily"},
			{name: "firecrawl"},
			{name: "exa"},
			{name: "you"},
		}
		agg := search.NewAggregator([]provider.SearchProvider{stubs[0], stubs[1], stubs[2], stubs[3]}, search.Options{
			Timeout:  time.Second,
			Priority: []string{"you", "exa"},
		})
		exp, err := agg.Explain(context.Background(), search.Request{Query: "population of Tokyo", IncludeAnswer: new(false)})
		if err != nil {
			t.Fatalf("Explain() error = %v", err)
		}
		if exp.Provider != "you" || exp.Reason != "Benchmark priority provider" {
			t.Fatalf("explanation = %+v, want you benchmark priority route", exp)
		}
		wantNames := []string{"you", "exa", "tavily", "firecrawl"}
		if len(exp.Providers) != len(wantNames) {
			t.Fatalf("Providers = %+v, want %d entries", exp.Providers, len(wantNames))
		}
		for i, want := range wantNames {
			if exp.Providers[i].Name != want {
				t.Fatalf("provider[%d] = %q, want %q", i, exp.Providers[i].Name, want)
			}
		}
		if !slices.Equal(exp.FallbackChain, wantNames) {
			t.Fatalf("FallbackChain = %v, want %v", exp.FallbackChain, wantNames)
		}
		for _, stub := range stubs {
			if stub.Calls() != 0 {
				t.Fatalf("%s calls = %d, want 0", stub.Name(), stub.Calls())
			}
		}
	})

	t.Run("explicit plural provider order follows priority", func(t *testing.T) {
		t.Parallel()
		tavily := &stubProvider{name: "tavily", fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
			return provider.SearchOutput{Results: []provider.SearchResult{{
				URL: "https://tavily.test/x", Title: "Tavily",
				Snippet: "Marine biology studies coral reef ecosystems in tropical waters worldwide.",
			}}}, nil
		}}
		firecrawl := &stubProvider{name: "firecrawl"}
		exa := &stubProvider{name: "exa"}
		you := &stubProvider{name: "you", fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
			return provider.SearchOutput{Results: []provider.SearchResult{{
				URL: "https://you.test/x", Title: "You",
				Snippet: "Distributed consensus protocols coordinate replicated state across servers safely.",
			}}}, nil
		}}
		agg := search.NewAggregator([]provider.SearchProvider{tavily, firecrawl, exa, you}, search.Options{
			Timeout:  time.Second,
			Priority: []string{"you", "exa"},
		})
		req := search.Request{Query: "q", Providers: []string{"tavily", "you"}}
		exp, err := agg.Explain(context.Background(), req)
		if err != nil {
			t.Fatalf("Explain() error = %v", err)
		}
		if exp.Provider != "blended(you+tavily)" || exp.Reason != "Explicit providers" ||
			!slices.Equal(exp.BlendProviders, []string{"you", "tavily"}) {
			t.Fatalf("explanation = %+v, want blended(you+tavily)", exp)
		}
		resp, err := agg.Search(context.Background(), req)
		if err != nil {
			t.Fatalf("Search() error = %v", err)
		}
		if resp.ProviderUsed != "blended(you+tavily)" {
			t.Fatalf("ProviderUsed = %q, want blended(you+tavily)", resp.ProviderUsed)
		}
		if got := resultURLs(resp.Results); !slices.Equal(got, []string{"https://you.test/x", "https://tavily.test/x"}) {
			t.Fatalf("result order = %v, want you then tavily", got)
		}
		assertScore(t, "you explicit", resp.Results[0].Score, 1.0/60)
		assertScore(t, "tavily explicit", resp.Results[1].Score, 0.7/60)
		if you.Calls() != 1 || tavily.Calls() != 1 || firecrawl.Calls() != 0 || exa.Calls() != 0 {
			t.Fatalf("calls you=%d tavily=%d firecrawl=%d exa=%d, want 1/1/0/0",
				you.Calls(), tavily.Calls(), firecrawl.Calls(), exa.Calls())
		}
	})

	t.Run("max provider_used follows priority", func(t *testing.T) {
		t.Parallel()
		stubs := []*stubProvider{
			{name: "tavily"},
			{name: "firecrawl"},
			{name: "exa"},
			{name: "you"},
		}
		agg := search.NewAggregator([]provider.SearchProvider{stubs[0], stubs[1], stubs[2], stubs[3]}, search.Options{
			Timeout:  time.Second,
			Priority: []string{"you", "exa"},
		})
		wantNames := []string{"you", "exa", "tavily", "firecrawl"}
		exp, err := agg.Explain(context.Background(), search.Request{Query: "q", Strategy: "max"})
		if err != nil {
			t.Fatalf("Explain() error = %v", err)
		}
		if exp.Provider != "max" || !slices.Equal(exp.BlendProviders, wantNames) {
			t.Fatalf("explanation = %+v, want max blend %v", exp, wantNames)
		}
		for i, want := range wantNames {
			if exp.Providers[i].Name != want {
				t.Fatalf("provider[%d] = %q, want %q", i, exp.Providers[i].Name, want)
			}
		}
		resp, err := agg.Search(context.Background(), search.Request{Query: "q", Strategy: "max"})
		if err != nil {
			t.Fatalf("Search() error = %v", err)
		}
		if resp.ProviderUsed != "max(you+exa+tavily+firecrawl)" {
			t.Fatalf("ProviderUsed = %q, want max(you+exa+tavily+firecrawl)", resp.ProviderUsed)
		}
		for _, stub := range stubs {
			if stub.Calls() != 1 {
				t.Fatalf("%s calls = %d, want 1", stub.Name(), stub.Calls())
			}
		}
	})
}

func TestSearchPriorityAutoRoute(t *testing.T) {
	t.Parallel()
	you := &stubProvider{name: "you", fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
		return provider.SearchOutput{Results: []provider.SearchResult{fullResult("https://you.test/answer", "You")}}, nil
	}}
	tavily := &stubProvider{name: "tavily"}
	agg := search.NewAggregator([]provider.SearchProvider{tavily, you}, search.Options{
		Timeout:  time.Second,
		Priority: []string{"you", "tavily"},
	})
	exp, err := agg.Explain(context.Background(), search.Request{Query: "population of Tokyo", IncludeAnswer: new(false)})
	if err != nil {
		t.Fatalf("Explain() error = %v", err)
	}
	if exp.Provider != "you" || exp.Reason != "Benchmark priority provider" ||
		exp.Intent != "factual" || exp.Strategy != "fast" {
		t.Fatalf("explanation = %+v, want you/factual/fast benchmark priority route", exp)
	}
	if !slices.Equal(exp.FallbackChain, []string{"you", "tavily"}) {
		t.Fatalf("FallbackChain = %v, want [you tavily]", exp.FallbackChain)
	}
	resp, err := agg.Search(context.Background(), search.Request{Query: "population of Tokyo", IncludeAnswer: new(false)})
	if err != nil {
		t.Fatalf("Search() error = %v", err)
	}
	if resp.ProviderUsed != "you" || resp.RouteDebug == nil ||
		resp.RouteDebug.Reason != "Benchmark priority provider" || resp.RouteDebug.Fallback {
		t.Fatalf("response = %+v, want you benchmark priority route", resp)
	}
	if you.Calls() != 1 || tavily.Calls() != 0 {
		t.Fatalf("calls you=%d tavily=%d, want you=1 tavily=0", you.Calls(), tavily.Calls())
	}
}

func TestSearchPriorityDoesNotRaceLowerPriorityProvider(t *testing.T) {
	t.Parallel()
	alpha := &stubProvider{name: "alpha", fn: func(ctx context.Context, _ provider.SearchQuery) (provider.SearchOutput, error) {
		timer := time.NewTimer(700 * time.Millisecond)
		defer timer.Stop()
		select {
		case <-timer.C:
			return provider.SearchOutput{Results: []provider.SearchResult{fullResult("https://alpha.test/result", "Alpha")}}, nil
		case <-ctx.Done():
			return provider.SearchOutput{}, ctx.Err()
		}
	}}
	beta := &stubProvider{name: "beta", fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
		return provider.SearchOutput{Results: []provider.SearchResult{fullResult("https://beta.test/result", "Beta")}}, nil
	}}
	agg := search.NewAggregator([]provider.SearchProvider{beta, alpha}, search.Options{
		Timeout:  2 * time.Second,
		Priority: []string{"alpha", "beta"},
	})
	resp, err := agg.Search(context.Background(), search.Request{Query: "population of Tokyo", IncludeAnswer: new(false)})
	if err != nil {
		t.Fatalf("Search() error = %v", err)
	}
	if resp.ProviderUsed != "alpha" {
		t.Fatalf("ProviderUsed = %q, want alpha", resp.ProviderUsed)
	}
	if len(resp.Results) != 1 || resp.Results[0].URL != "https://alpha.test/result" {
		t.Fatalf("results = %+v, want alpha result", resp.Results)
	}
	if alpha.Calls() != 1 || beta.Calls() != 0 {
		t.Fatalf("calls alpha=%d beta=%d, want alpha=1 beta=0", alpha.Calls(), beta.Calls())
	}
}

func TestSearchPriorityFallback(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var order []string
	record := func(name string) {
		mu.Lock()
		order = append(order, name)
		mu.Unlock()
	}
	you := &stubProvider{name: "you", fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
		record("you")
		return provider.SearchOutput{}, errors.New("you down")
	}}
	tavily := &stubProvider{name: "tavily", fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
		record("tavily")
		return provider.SearchOutput{Results: []provider.SearchResult{fullResult("https://tavily.test/fallback", "Tavily")}}, nil
	}}
	agg := search.NewAggregator([]provider.SearchProvider{tavily, you}, search.Options{
		Timeout:  time.Second,
		Priority: []string{"you", "tavily"},
	})
	resp, err := agg.Search(context.Background(), search.Request{Query: "population of Tokyo", IncludeAnswer: new(false)})
	if err != nil {
		t.Fatalf("Search() error = %v", err)
	}
	if resp.ProviderUsed != "tavily" || resp.RouteDebug == nil ||
		resp.RouteDebug.Reason != "Benchmark priority provider" || !resp.RouteDebug.Fallback {
		t.Fatalf("response = %+v, want tavily fallback from benchmark priority primary", resp)
	}
	if len(resp.Results) != 1 || resp.Results[0].URL != "https://tavily.test/fallback" {
		t.Fatalf("results = %+v, want tavily fallback result", resp.Results)
	}
	if len(resp.ProviderErrors) != 0 {
		t.Fatalf("ProviderErrors = %+v, want none on fallback success", resp.ProviderErrors)
	}
	mu.Lock()
	gotOrder := append([]string(nil), order...)
	mu.Unlock()
	if !slices.Equal(gotOrder, []string{"you", "tavily"}) {
		t.Fatalf("call order = %v, want you then tavily", gotOrder)
	}
	if you.Calls() != 1 || tavily.Calls() != 1 {
		t.Fatalf("calls you=%d tavily=%d, want 1 each", you.Calls(), tavily.Calls())
	}
}

func TestSearchPriorityCapabilityGates(t *testing.T) {
	t.Parallel()

	t.Run("content needs prefer firecrawl then healthy priority content provider", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			name       string
			providers  []string
			priority   []string
			want       string
			wantReason string
		}{
			{
				name:       "firecrawl preferred over priority tavily",
				providers:  []string{"tavily", "firecrawl"},
				priority:   []string{"tavily", "firecrawl"},
				want:       "firecrawl",
				wantReason: "Request needs content, prefer Firecrawl search + scrape",
			},
			{
				name:       "priority content provider when firecrawl absent",
				providers:  []string{"tavily", "exa"},
				priority:   []string{"tavily", "exa"},
				want:       "tavily",
				wantReason: "Firecrawl not configured, content query falls back to Tavily",
			},
			{
				name:       "configured priority picks exa when listed first",
				providers:  []string{"tavily", "exa"},
				priority:   []string{"exa", "tavily"},
				want:       "exa",
				wantReason: "Firecrawl not configured, content query falls back to Exa",
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				stubs := make(map[string]*stubProvider, len(tc.providers))
				provs := make([]provider.SearchProvider, 0, len(tc.providers))
				for _, name := range tc.providers {
					stub := &stubProvider{name: name, fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
						return provider.SearchOutput{Results: []provider.SearchResult{fullResult("https://"+name+".test/result", name)}}, nil
					}}
					stubs[name] = stub
					provs = append(provs, stub)
				}
				agg := search.NewAggregator(provs, search.Options{Timeout: time.Second, Priority: tc.priority})
				req := search.Request{Query: "population of Tokyo", IncludeContent: true, IncludeAnswer: new(false)}
				exp, err := agg.Explain(context.Background(), req)
				if err != nil {
					t.Fatalf("Explain() error = %v", err)
				}
				if exp.Provider != tc.want || exp.Reason != tc.wantReason || !exp.IncludeContent {
					t.Fatalf("explanation = %+v, want provider %q reason %q includeContent", exp, tc.want, tc.wantReason)
				}
				resp, err := agg.Search(context.Background(), req)
				if err != nil {
					t.Fatalf("Search() error = %v", err)
				}
				if resp.ProviderUsed != tc.want {
					t.Fatalf("ProviderUsed = %q, want %q", resp.ProviderUsed, tc.want)
				}
				for name, stub := range stubs {
					wantCalls := 0
					if name == tc.want {
						wantCalls = 1
					}
					if stub.Calls() != wantCalls {
						t.Fatalf("%s calls = %d, want %d", name, stub.Calls(), wantCalls)
					}
				}
				q := stubs[tc.want].Queries()[0]
				if !q.IncludeContent {
					t.Fatalf("%s query IncludeContent = false, want true", tc.want)
				}
			})
		}
	})

	t.Run("deep mode follows priority order while keeping content provider", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			name         string
			providers    []string
			priority     []string
			wantProvider string
			wantBlend    []string
		}{
			{
				name:         "firecrawl content provider replaces second priority slot",
				providers:    []string{"you", "tavily", "firecrawl"},
				priority:     []string{"you", "tavily", "firecrawl"},
				wantProvider: "firecrawl",
				wantBlend:    []string{"you", "firecrawl"},
			},
			{
				name:         "priority content provider leads blend when firecrawl absent",
				providers:    []string{"you", "tavily", "exa"},
				priority:     []string{"you", "tavily", "exa"},
				wantProvider: "you",
				wantBlend:    []string{"you", "tavily"},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				stubs := make(map[string]*stubProvider, len(tc.providers))
				provs := make([]provider.SearchProvider, 0, len(tc.providers))
				for _, name := range tc.providers {
					stub := &stubProvider{name: name}
					stubs[name] = stub
					provs = append(provs, stub)
				}
				agg := search.NewAggregator(provs, search.Options{Timeout: time.Second, Priority: tc.priority})
				req := search.Request{Query: "population of Tokyo", Mode: "research"}
				exp, err := agg.Explain(context.Background(), req)
				if err != nil {
					t.Fatalf("Explain() error = %v", err)
				}
				if exp.Strategy != "deep" || exp.Provider != tc.wantProvider || !exp.IncludeContent ||
					!slices.Equal(exp.BlendProviders, tc.wantBlend) {
					t.Fatalf("explanation = %+v, want deep provider %q blend %v", exp, tc.wantProvider, tc.wantBlend)
				}
				resp, err := agg.Search(context.Background(), req)
				if err != nil {
					t.Fatalf("Search() error = %v", err)
				}
				wantUsed := "blended(" + strings.Join(tc.wantBlend, "+") + ")"
				if resp.ProviderUsed != wantUsed {
					t.Fatalf("ProviderUsed = %q, want %q", resp.ProviderUsed, wantUsed)
				}
				for name, stub := range stubs {
					wantCalls := 0
					if slices.Contains(tc.wantBlend, name) {
						wantCalls = 1
					}
					if stub.Calls() != wantCalls {
						t.Fatalf("%s calls = %d, want %d", name, stub.Calls(), wantCalls)
					}
				}
			})
		}
	})

	t.Run("verify strategy follows priority order up to three providers", func(t *testing.T) {
		t.Parallel()
		you := &stubProvider{name: "you", fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
			return provider.SearchOutput{Results: []provider.SearchResult{fullResult("https://you.test/x", "You")}}, nil
		}}
		tavily := &stubProvider{name: "tavily", fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
			return provider.SearchOutput{
				Results: []provider.SearchResult{
					{URL: "https://shared.test/page?utm_source=t", Title: "Shared T", Snippet: fullQualitySnippet},
					{URL: "https://tavily.test/only", Title: "Tavily Only", Snippet: fullQualitySnippet},
				},
				Answer: "tavily answer",
			}, nil
		}}
		firecrawl := &stubProvider{name: "firecrawl", fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
			return provider.SearchOutput{
				Results: []provider.SearchResult{
					{URL: "https://SHARED.test/page/", Title: "Shared F", Snippet: fullQualitySnippet},
				},
				Answer: "firecrawl answer",
			}, nil
		}}
		agg := search.NewAggregator([]provider.SearchProvider{tavily, firecrawl, you}, search.Options{
			Timeout:  time.Second,
			Priority: []string{"you", "tavily"},
		})
		req := search.Request{Query: "React vs Vue"}
		exp, err := agg.Explain(context.Background(), req)
		if err != nil {
			t.Fatalf("Explain() error = %v", err)
		}
		if exp.Intent != "comparison" || exp.Strategy != "verify" || exp.Provider != "you" ||
			exp.Reason != "Verify you+tavily+firecrawl — corroboration counts attached" ||
			!slices.Equal(exp.BlendProviders, []string{"you", "tavily", "firecrawl"}) || len(exp.FallbackChain) != 0 {
			t.Fatalf("explanation = %+v, want verify blend you+tavily+firecrawl", exp)
		}
		resp, err := agg.Search(context.Background(), req)
		if err != nil {
			t.Fatalf("Search() error = %v", err)
		}
		if resp.ProviderUsed != "verify(you+tavily+firecrawl)" {
			t.Fatalf("ProviderUsed = %q, want verify(you+tavily+firecrawl)", resp.ProviderUsed)
		}
		if resp.Answer != "" {
			t.Fatalf("Answer = %q, want suppressed in verify", resp.Answer)
		}
		if you.Calls() != 1 || tavily.Calls() != 1 || firecrawl.Calls() != 1 {
			t.Fatalf("calls you=%d tavily=%d firecrawl=%d, want 1/1/1",
				you.Calls(), tavily.Calls(), firecrawl.Calls())
		}
		var shared provider.SearchResult
		found := false
		for _, item := range resp.Results {
			if normalizedURL(t, item.URL) == "https://shared.test/page" {
				shared = item
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("results = %+v, want shared result", resp.Results)
		}
		if shared.Corroboration != 2 || !slices.Equal(shared.CorroboratedBy, []string{"tavily", "firecrawl"}) {
			t.Fatalf("shared corroboration = %+v, want tavily+firecrawl count 2", shared)
		}
	})

	t.Run("explicit provider remains selected despite priority", func(t *testing.T) {
		t.Parallel()
		you := &stubProvider{name: "you"}
		tavily := &stubProvider{name: "tavily", fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
			return provider.SearchOutput{Results: []provider.SearchResult{fullResult("https://tavily.test/explicit", "Tavily")}}, nil
		}}
		agg := search.NewAggregator([]provider.SearchProvider{tavily, you}, search.Options{
			Timeout:  time.Second,
			Priority: []string{"you", "tavily"},
		})
		req := search.Request{Query: "population of Tokyo", Provider: "tavily"}
		exp, err := agg.Explain(context.Background(), req)
		if err != nil {
			t.Fatalf("Explain() error = %v", err)
		}
		if exp.Provider != "tavily" || exp.Reason != "Explicitly specified tavily" {
			t.Fatalf("explanation = %+v, want explicit tavily", exp)
		}
		resp, err := agg.Search(context.Background(), req)
		if err != nil {
			t.Fatalf("Search() error = %v", err)
		}
		if resp.ProviderUsed != "tavily" {
			t.Fatalf("ProviderUsed = %q, want tavily", resp.ProviderUsed)
		}
		if tavily.Calls() != 1 || you.Calls() != 0 {
			t.Fatalf("calls tavily=%d you=%d, want tavily=1 you=0", tavily.Calls(), you.Calls())
		}
	})
}

func TestSearchPriorityInfluencedBlends(t *testing.T) {
	t.Parallel()

	newStubs := func(names ...string) ([]provider.SearchProvider, map[string]*stubProvider) {
		stubs := make(map[string]*stubProvider, len(names))
		provs := make([]provider.SearchProvider, 0, len(names))
		for _, name := range names {
			n := name
			stub := &stubProvider{name: n, fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
				return provider.SearchOutput{Results: []provider.SearchResult{fullResult("https://"+n+".test/r", n)}}, nil
			}}
			stubs[n] = stub
			provs = append(provs, stub)
		}
		return provs, stubs
	}

	t.Run("verify follows priority order and selects top three healthy providers", func(t *testing.T) {
		t.Parallel()
		tests := []struct {
			name      string
			providers []string
			priority  []string
			wantBlend []string
		}{
			{
				name:      "priority selects first three providers",
				providers: []string{"tavily", "firecrawl", "exa", "you"},
				priority:  []string{"tavily", "firecrawl", "exa", "you"},
				wantBlend: []string{"tavily", "firecrawl", "exa"},
			},
			{
				name:      "changed priority changes blend order and selection",
				providers: []string{"tavily", "firecrawl", "exa", "you"},
				priority:  []string{"you", "exa", "firecrawl", "tavily"},
				wantBlend: []string{"you", "exa", "firecrawl"},
			},
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				provs, stubs := newStubs(tc.providers...)
				agg := search.NewAggregator(provs, search.Options{Timeout: time.Second, Priority: tc.priority})
				req := search.Request{Query: "React vs Vue"}
				exp, err := agg.Explain(context.Background(), req)
				if err != nil {
					t.Fatalf("Explain() error = %v", err)
				}
				if exp.Strategy != "verify" || !slices.Equal(exp.BlendProviders, tc.wantBlend) ||
					exp.Reason != "Verify "+strings.Join(tc.wantBlend, "+")+" — corroboration counts attached" {
					t.Fatalf("explanation = %+v, want verify blend %v", exp, tc.wantBlend)
				}
				resp, err := agg.Search(context.Background(), req)
				if err != nil {
					t.Fatalf("Search() error = %v", err)
				}
				if wantUsed := "verify(" + strings.Join(tc.wantBlend, "+") + ")"; resp.ProviderUsed != wantUsed {
					t.Fatalf("ProviderUsed = %q, want %q", resp.ProviderUsed, wantUsed)
				}
				for name, stub := range stubs {
					wantCalls := 0
					if slices.Contains(tc.wantBlend, name) {
						wantCalls = 1
					}
					if stub.Calls() != wantCalls {
						t.Fatalf("%s calls = %d, want %d", name, stub.Calls(), wantCalls)
					}
				}
			})
		}
	})

	t.Run("deep blend follows priority while retaining content decision provider", func(t *testing.T) {
		t.Parallel()
		tests := []struct {
			name         string
			providers    []string
			priority     []string
			wantProvider string
			wantBlend    []string
		}{
			{
				name:         "priority pair includes content provider",
				providers:    []string{"tavily", "firecrawl", "you", "exa"},
				priority:     []string{"tavily", "firecrawl", "you", "exa"},
				wantProvider: "firecrawl",
				wantBlend:    []string{"tavily", "firecrawl"},
			},
			{
				name:         "changed priority changes order and retains content provider",
				providers:    []string{"tavily", "firecrawl", "you", "exa"},
				priority:     []string{"you", "exa", "tavily", "firecrawl"},
				wantProvider: "firecrawl",
				wantBlend:    []string{"you", "firecrawl"},
			},
			{
				name:         "priority content provider leads pair when firecrawl absent",
				providers:    []string{"tavily", "you", "exa"},
				priority:     []string{"tavily", "you", "exa"},
				wantProvider: "tavily",
				wantBlend:    []string{"tavily", "you"},
			},
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				provs, stubs := newStubs(tc.providers...)
				agg := search.NewAggregator(provs, search.Options{Timeout: time.Second, Priority: tc.priority})
				req := search.Request{Query: "population of Tokyo", Mode: "research"}
				exp, err := agg.Explain(context.Background(), req)
				if err != nil {
					t.Fatalf("Explain() error = %v", err)
				}
				if exp.Strategy != "deep" || exp.Provider != tc.wantProvider || !exp.IncludeContent ||
					!slices.Equal(exp.BlendProviders, tc.wantBlend) ||
					exp.Reason != "Deep "+strings.Join(tc.wantBlend, "+")+" + content scrape" {
					t.Fatalf("explanation = %+v, want deep provider %q blend %v", exp, tc.wantProvider, tc.wantBlend)
				}
				resp, err := agg.Search(context.Background(), req)
				if err != nil {
					t.Fatalf("Search() error = %v", err)
				}
				if wantUsed := "blended(" + strings.Join(tc.wantBlend, "+") + ")"; resp.ProviderUsed != wantUsed {
					t.Fatalf("ProviderUsed = %q, want %q", resp.ProviderUsed, wantUsed)
				}
				for name, stub := range stubs {
					wantCalls := 0
					if slices.Contains(tc.wantBlend, name) {
						wantCalls = 1
					}
					if stub.Calls() != wantCalls {
						t.Fatalf("%s calls = %d, want %d", name, stub.Calls(), wantCalls)
					}
				}
			})
		}
	})

	t.Run("balanced blends top two only when decision provider is among them", func(t *testing.T) {
		t.Parallel()
		t.Run("decision provider among top two", func(t *testing.T) {
			t.Parallel()
			provs, stubs := newStubs("tavily", "firecrawl", "you")
			agg := search.NewAggregator(provs, search.Options{
				Timeout:  time.Second,
				Priority: []string{"tavily", "firecrawl", "you"},
			})
			req := search.Request{Query: "population of Tokyo", Mode: "docs"}
			exp, err := agg.Explain(context.Background(), req)
			if err != nil {
				t.Fatalf("Explain() error = %v", err)
			}
			if exp.Strategy != "balanced" || exp.Provider != "tavily" ||
				exp.Reason != "Blended tavily+firecrawl" ||
				!slices.Equal(exp.BlendProviders, []string{"tavily", "firecrawl"}) {
				t.Fatalf("explanation = %+v, want balanced tavily+firecrawl", exp)
			}
			resp, err := agg.Search(context.Background(), req)
			if err != nil {
				t.Fatalf("Search() error = %v", err)
			}
			if resp.ProviderUsed != "blended(tavily+firecrawl)" {
				t.Fatalf("ProviderUsed = %q, want blended(tavily+firecrawl)", resp.ProviderUsed)
			}
			if stubs["tavily"].Calls() != 1 || stubs["firecrawl"].Calls() != 1 || stubs["you"].Calls() != 0 {
				t.Fatalf("calls tavily=%d firecrawl=%d you=%d, want 1/1/0",
					stubs["tavily"].Calls(), stubs["firecrawl"].Calls(), stubs["you"].Calls())
			}
		})

		t.Run("content decision provider outside top two stays single", func(t *testing.T) {
			t.Parallel()
			provs, stubs := newStubs("tavily", "firecrawl", "you")
			agg := search.NewAggregator(provs, search.Options{
				Timeout:  time.Second,
				Priority: []string{"tavily", "you", "firecrawl"},
			})
			req := search.Request{Query: "population of Tokyo", Mode: "docs", IncludeContent: true, IncludeAnswer: new(false)}
			exp, err := agg.Explain(context.Background(), req)
			if err != nil {
				t.Fatalf("Explain() error = %v", err)
			}
			if exp.Strategy != "balanced" || exp.Provider != "firecrawl" || !exp.IncludeContent ||
				len(exp.BlendProviders) != 0 ||
				exp.Reason != "Request needs content, prefer Firecrawl search + scrape" {
				t.Fatalf("explanation = %+v, want single firecrawl content route without blend", exp)
			}
			resp, err := agg.Search(context.Background(), req)
			if err != nil {
				t.Fatalf("Search() error = %v", err)
			}
			if resp.ProviderUsed != "firecrawl" {
				t.Fatalf("ProviderUsed = %q, want firecrawl", resp.ProviderUsed)
			}
			if stubs["firecrawl"].Calls() != 1 || stubs["tavily"].Calls() != 0 || stubs["you"].Calls() != 0 {
				t.Fatalf("calls firecrawl=%d tavily=%d you=%d, want 1/0/0",
					stubs["firecrawl"].Calls(), stubs["tavily"].Calls(), stubs["you"].Calls())
			}
		})
	})
}

func TestSearchPriorityBlendOrdering(t *testing.T) {
	t.Parallel()
	tavily := &stubProvider{name: "tavily", fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
		return provider.SearchOutput{
			Results: []provider.SearchResult{{
				URL: "https://tavily.test/only", Title: "Tavily Only",
				Snippet: "Marine biology studies coral reef ecosystems in tropical waters worldwide.",
			}},
			Answer: "tavily answer",
		}, nil
	}}
	firecrawl := &stubProvider{name: "firecrawl", fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
		return provider.SearchOutput{
			Results: []provider.SearchResult{{
				URL: "https://firecrawl.test/only", Title: "Firecrawl Only",
				Snippet: "Medieval architecture features stone vaults and flying buttresses across cathedrals.",
			}},
			Answer: "firecrawl answer",
		}, nil
	}}
	agg := search.NewAggregator([]provider.SearchProvider{tavily, firecrawl}, search.Options{
		Timeout:  time.Second,
		Priority: []string{"firecrawl", "tavily"},
	})
	req := search.Request{Query: "population of Tokyo", Mode: "docs"}
	exp, err := agg.Explain(context.Background(), req)
	if err != nil {
		t.Fatalf("Explain() error = %v", err)
	}
	if exp.Intent != "resource" || exp.Strategy != "balanced" || exp.Provider != "firecrawl" ||
		exp.Reason != "Blended firecrawl+tavily" ||
		!slices.Equal(exp.BlendProviders, []string{"firecrawl", "tavily"}) {
		t.Fatalf("explanation = %+v, want blended firecrawl+tavily", exp)
	}
	resp, err := agg.Search(context.Background(), req)
	if err != nil {
		t.Fatalf("Search() error = %v", err)
	}
	if resp.ProviderUsed != "blended(firecrawl+tavily)" {
		t.Fatalf("ProviderUsed = %q, want blended(firecrawl+tavily)", resp.ProviderUsed)
	}
	if resp.RouteDebug == nil || resp.RouteDebug.Reason != "Blended firecrawl+tavily" ||
		resp.RouteDebug.Intent != "resource" || resp.RouteDebug.Strategy != "balanced" {
		t.Fatalf("RouteDebug = %+v, want resource/balanced blended firecrawl+tavily", resp.RouteDebug)
	}
	if resp.Answer != "tavily answer" {
		t.Fatalf("Answer = %q, want first capable non-empty leg answer (tavily)", resp.Answer)
	}
	if got := resultURLs(resp.Results); !slices.Equal(got, []string{"https://firecrawl.test/only", "https://tavily.test/only"}) {
		t.Fatalf("result order = %v, want firecrawl then tavily", got)
	}
	assertScore(t, "firecrawl blend", resp.Results[0].Score, 1.0/60)
	assertScore(t, "tavily blend", resp.Results[1].Score, 0.7/60)
	for _, stub := range []*stubProvider{tavily, firecrawl} {
		queries := stub.Queries()
		wantAnswer := stub.Name() == "tavily"
		if len(queries) != 1 || queries[0].Mode != "docs" || queries[0].Intent != "resource" ||
			queries[0].Strategy != "balanced" || queries[0].IncludeAnswer != wantAnswer {
			t.Fatalf("%s queries = %+v, want IncludeAnswer %v", stub.Name(), queries, wantAnswer)
		}
	}
}

func TestSearchPriorityHealthFallback(t *testing.T) {
	t.Parallel()

	t.Run("unhealthy priority provider skipped for next healthy priority provider", func(t *testing.T) {
		t.Parallel()
		tracker := health.NewTracker()
		for range 5 {
			tracker.Record("you", false, 5000*time.Millisecond)
		}
		if tracker.Healthy("you") {
			t.Fatal("you should be unhealthy")
		}
		you := &stubProvider{name: "you"}
		tavily := &stubProvider{name: "tavily", fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
			return provider.SearchOutput{Results: []provider.SearchResult{fullResult("https://tavily.test/healthy", "Tavily")}}, nil
		}}
		agg := search.NewAggregator([]provider.SearchProvider{tavily, you}, search.Options{
			Timeout:  time.Second,
			Health:   tracker,
			Priority: []string{"you", "tavily"},
		})
		exp, err := agg.Explain(context.Background(), search.Request{Query: "population of Tokyo", IncludeAnswer: new(false)})
		if err != nil {
			t.Fatalf("Explain() error = %v", err)
		}
		if exp.Provider != "tavily" || exp.Reason != "Benchmark priority provider" {
			t.Fatalf("explanation = %+v, want healthy tavily benchmark priority route", exp)
		}
		resp, err := agg.Search(context.Background(), search.Request{Query: "population of Tokyo", IncludeAnswer: new(false)})
		if err != nil {
			t.Fatalf("Search() error = %v", err)
		}
		if resp.ProviderUsed != "tavily" {
			t.Fatalf("ProviderUsed = %q, want tavily", resp.ProviderUsed)
		}
		if tavily.Calls() != 1 || you.Calls() != 0 {
			t.Fatalf("calls tavily=%d you=%d, want tavily=1 you=0", tavily.Calls(), you.Calls())
		}
	})

	t.Run("degraded fallback ties follow priority order", func(t *testing.T) {
		t.Parallel()
		tracker := health.NewTracker()
		for _, name := range []string{"you", "tavily"} {
			for range 5 {
				tracker.Record(name, false, 5000*time.Millisecond)
			}
			if tracker.Healthy(name) {
				t.Fatalf("%s should be unhealthy", name)
			}
		}
		if tracker.Score("you") != tracker.Score("tavily") {
			t.Fatalf("scores you=%v tavily=%v, want tie", tracker.Score("you"), tracker.Score("tavily"))
		}
		you := &stubProvider{name: "you", fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
			return provider.SearchOutput{Results: []provider.SearchResult{fullResult("https://you.test/fallback", "You")}}, nil
		}}
		tavily := &stubProvider{name: "tavily"}
		agg := search.NewAggregator([]provider.SearchProvider{tavily, you}, search.Options{
			Timeout:  time.Second,
			Health:   tracker,
			Priority: []string{"you", "tavily"},
		})
		exp, err := agg.Explain(context.Background(), search.Request{Query: "population of Tokyo", IncludeAnswer: new(false)})
		if err != nil {
			t.Fatalf("Explain() error = %v", err)
		}
		if exp.Provider != "you" || exp.Reason != "Fallback — degraded mode, highest health score" {
			t.Fatalf("explanation = %+v, want you degraded fallback", exp)
		}
		resp, err := agg.Search(context.Background(), search.Request{Query: "population of Tokyo", IncludeAnswer: new(false)})
		if err != nil {
			t.Fatalf("Search() error = %v", err)
		}
		if resp.ProviderUsed != "you" {
			t.Fatalf("ProviderUsed = %q, want you", resp.ProviderUsed)
		}
		if you.Calls() != 1 || tavily.Calls() != 0 {
			t.Fatalf("calls you=%d tavily=%d, want you=1 tavily=0", you.Calls(), tavily.Calls())
		}
	})
}

func TestSearchDefaultPriorityPlannerAndArxivExclusion(t *testing.T) {
	t.Parallel()

	t.Run("default priority selects registry winner regardless of registration order", func(t *testing.T) {
		t.Parallel()
		exa := &stubProvider{name: "exa"}
		epochal := &stubProvider{name: "epochal"}
		firecrawl := &stubProvider{name: "firecrawl"}
		agg := search.NewAggregator([]provider.SearchProvider{exa, epochal, firecrawl}, search.Options{Timeout: time.Second})
		resp, err := agg.Search(context.Background(), search.Request{Query: "population of Tokyo", IncludeAnswer: new(false)})
		if err != nil {
			t.Fatalf("Search() error = %v", err)
		}
		if resp.ProviderUsed != "epochal" {
			t.Fatalf("ProviderUsed = %q, want epochal", resp.ProviderUsed)
		}
		if epochal.Calls() != 1 || exa.Calls() != 0 || firecrawl.Calls() != 0 {
			t.Fatalf("calls epochal=%d exa=%d firecrawl=%d, want 1/0/0",
				epochal.Calls(), exa.Calls(), firecrawl.Calls())
		}
		exp, err := agg.Explain(context.Background(), search.Request{Query: "population of Tokyo", IncludeAnswer: new(false)})
		if err != nil {
			t.Fatalf("Explain() error = %v", err)
		}
		if exp.Provider != "epochal" || exp.Reason != "Benchmark priority provider" ||
			!slices.Equal(exp.FallbackChain, []string{"epochal", "exa", "firecrawl"}) {
			t.Fatalf("explanation = %+v, want epochal priority route", exp)
		}
	})

	t.Run("arxiv excluded from automatic fallback and cannot mask outage", func(t *testing.T) {
		t.Parallel()
		exa := &stubProvider{name: "exa", fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
			return provider.SearchOutput{}, errors.New("exa down")
		}}
		arxiv := &stubProvider{name: "arxiv"}
		agg := search.NewAggregator([]provider.SearchProvider{exa, arxiv}, search.Options{Timeout: time.Second})
		resp, err := agg.Search(context.Background(), search.Request{Query: "population of Tokyo", IncludeAnswer: new(false)})
		if resp != nil {
			t.Fatalf("response = %+v, want nil", resp)
		}
		var allFailed *search.AllFailedError
		if !errors.As(err, &allFailed) {
			t.Fatalf("error = %v, want AllFailedError", err)
		}
		if len(allFailed.Errors) != 1 || allFailed.Errors[0].Provider != "exa" {
			t.Fatalf("errors = %+v, want only exa failure", allFailed.Errors)
		}
		if arxiv.Calls() != 0 {
			t.Fatalf("arxiv calls = %d, want 0 when another search provider is configured", arxiv.Calls())
		}
		exp, err := agg.Explain(context.Background(), search.Request{Query: "population of Tokyo", IncludeAnswer: new(false)})
		if err != nil {
			t.Fatalf("Explain() error = %v", err)
		}
		if !slices.Equal(exp.FallbackChain, []string{"exa"}) {
			t.Fatalf("FallbackChain = %v, want [exa]", exp.FallbackChain)
		}
	})

	t.Run("arxiv sole configured search provider may be selected", func(t *testing.T) {
		t.Parallel()
		arxiv := &stubProvider{name: "arxiv"}
		agg := search.NewAggregator([]provider.SearchProvider{arxiv}, search.Options{Timeout: time.Second})
		resp, err := agg.Search(context.Background(), search.Request{Query: "population of Tokyo", IncludeAnswer: new(false)})
		if err != nil {
			t.Fatalf("Search() error = %v", err)
		}
		if resp.ProviderUsed != "arxiv" {
			t.Fatalf("ProviderUsed = %q, want arxiv", resp.ProviderUsed)
		}
		if arxiv.Calls() != 1 {
			t.Fatalf("arxiv calls = %d, want 1", arxiv.Calls())
		}
		exp, err := agg.Explain(context.Background(), search.Request{Query: "population of Tokyo", IncludeAnswer: new(false)})
		if err != nil {
			t.Fatalf("Explain() error = %v", err)
		}
		if exp.Provider != "arxiv" || !slices.Equal(exp.FallbackChain, []string{"arxiv"}) {
			t.Fatalf("explanation = %+v, want arxiv route", exp)
		}
	})

	t.Run("arxiv excluded from max unless explicitly requested", func(t *testing.T) {
		t.Parallel()
		newStubs := func() ([]provider.SearchProvider, map[string]*stubProvider) {
			exa := &stubProvider{name: "exa"}
			tavily := &stubProvider{name: "tavily"}
			arxiv := &stubProvider{name: "arxiv"}
			return []provider.SearchProvider{exa, tavily, arxiv}, map[string]*stubProvider{
				"exa": exa, "tavily": tavily, "arxiv": arxiv,
			}
		}

		t.Run("default max excludes arxiv", func(t *testing.T) {
			t.Parallel()
			provs, stubs := newStubs()
			agg := search.NewAggregator(provs, search.Options{Timeout: time.Second})
			exp, err := agg.Explain(context.Background(), search.Request{Query: "q", Strategy: "max"})
			if err != nil {
				t.Fatalf("Explain() error = %v", err)
			}
			if !slices.Equal(exp.BlendProviders, []string{"exa", "tavily"}) {
				t.Fatalf("BlendProviders = %v, want [exa tavily]", exp.BlendProviders)
			}
			resp, err := agg.Search(context.Background(), search.Request{Query: "q", Strategy: "max"})
			if err != nil {
				t.Fatalf("Search() error = %v", err)
			}
			if resp.ProviderUsed != "max(exa+tavily)" {
				t.Fatalf("ProviderUsed = %q, want max(exa+tavily)", resp.ProviderUsed)
			}
			if stubs["arxiv"].Calls() != 0 || stubs["exa"].Calls() != 1 || stubs["tavily"].Calls() != 1 {
				t.Fatalf("calls exa=%d tavily=%d arxiv=%d, want 1/1/0",
					stubs["exa"].Calls(), stubs["tavily"].Calls(), stubs["arxiv"].Calls())
			}
		})

		t.Run("singular provider arxiv includes arxiv in max", func(t *testing.T) {
			t.Parallel()
			provs, stubs := newStubs()
			agg := search.NewAggregator(provs, search.Options{Timeout: time.Second})
			resp, err := agg.Search(context.Background(), search.Request{Query: "q", Strategy: "max", Provider: "arxiv"})
			if err != nil {
				t.Fatalf("Search() error = %v", err)
			}
			if resp.ProviderUsed != "max(exa+tavily+arxiv)" {
				t.Fatalf("ProviderUsed = %q, want max(exa+tavily+arxiv)", resp.ProviderUsed)
			}
			if stubs["arxiv"].Calls() != 1 || stubs["exa"].Calls() != 1 || stubs["tavily"].Calls() != 1 {
				t.Fatalf("calls exa=%d tavily=%d arxiv=%d, want 1/1/1",
					stubs["exa"].Calls(), stubs["tavily"].Calls(), stubs["arxiv"].Calls())
			}
		})

		t.Run("explicit plural subset including arxiv selects arxiv", func(t *testing.T) {
			t.Parallel()
			provs, stubs := newStubs()
			agg := search.NewAggregator(provs, search.Options{Timeout: time.Second})
			resp, err := agg.Search(context.Background(), search.Request{
				Query:     "q",
				Strategy:  "max",
				Providers: []string{"arxiv", "exa"},
			})
			if err != nil {
				t.Fatalf("Search() error = %v", err)
			}
			if resp.ProviderUsed != "max(exa+arxiv)" {
				t.Fatalf("ProviderUsed = %q, want max(exa+arxiv)", resp.ProviderUsed)
			}
			if stubs["arxiv"].Calls() != 1 || stubs["exa"].Calls() != 1 || stubs["tavily"].Calls() != 0 {
				t.Fatalf("calls exa=%d tavily=%d arxiv=%d, want 1/0/1",
					stubs["exa"].Calls(), stubs["tavily"].Calls(), stubs["arxiv"].Calls())
			}
		})
	})

	t.Run("explicit singular arxiv selected despite others configured", func(t *testing.T) {
		t.Parallel()
		exa := &stubProvider{name: "exa"}
		arxiv := &stubProvider{name: "arxiv"}
		agg := search.NewAggregator([]provider.SearchProvider{exa, arxiv}, search.Options{Timeout: time.Second})
		resp, err := agg.Search(context.Background(), search.Request{Query: "q", Provider: "arxiv"})
		if err != nil {
			t.Fatalf("Search() error = %v", err)
		}
		if resp.ProviderUsed != "arxiv" {
			t.Fatalf("ProviderUsed = %q, want arxiv", resp.ProviderUsed)
		}
		if arxiv.Calls() != 1 || exa.Calls() != 0 {
			t.Fatalf("calls arxiv=%d exa=%d, want 1/0", arxiv.Calls(), exa.Calls())
		}
	})
}

func TestSearchBlendAndExplicitAnswerSelection(t *testing.T) {
	t.Parallel()

	resultAnswer := func(name, answer string) *stubProvider {
		snippets := map[string]string{
			"epochal":   "Distributed consensus protocols coordinate replicated state across servers.",
			"exa":       "Marine biology studies coral reef ecosystems in tropical waters.",
			"tavily":    "Medieval architecture features stone vaults and flying buttresses.",
			"firecrawl": "Ancient Roman aqueducts transported water across long distances.",
		}
		snippet := snippets[name]
		if snippet == "" {
			snippet = fullQualitySnippet
		}
		return &stubProvider{name: name, fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
			return provider.SearchOutput{
				Results: []provider.SearchResult{{URL: "https://" + name + ".test/page", Title: name, Snippet: snippet}},
				Answer:  answer,
			}, nil
		}}
	}

	t.Run("blend leg0 empty answer leg1 answered", func(t *testing.T) {
		t.Parallel()
		tavily := resultAnswer("tavily", "")
		exa := resultAnswer("exa", "exa answer")
		agg := search.NewAggregator([]provider.SearchProvider{tavily, exa}, search.Options{
			Timeout:  time.Second,
			Priority: []string{"tavily", "exa"},
		})
		resp, err := agg.Search(context.Background(), search.Request{Query: "population of Tokyo", Mode: "docs"})
		if err != nil {
			t.Fatalf("Search() error = %v", err)
		}
		if resp.ProviderUsed != "blended(tavily+exa)" {
			t.Fatalf("ProviderUsed = %q, want blended(tavily+exa)", resp.ProviderUsed)
		}
		if resp.Answer != "exa answer" {
			t.Fatalf("Answer = %q, want exa answer", resp.Answer)
		}
		for _, stub := range []*stubProvider{tavily, exa} {
			queries := stub.Queries()
			if len(queries) != 1 || !queries[0].IncludeAnswer {
				t.Fatalf("%s queries = %+v, want IncludeAnswer true", stub.Name(), queries)
			}
		}
	})

	t.Run("epochal-first blend ignores incapable leg answer", func(t *testing.T) {
		t.Parallel()
		epochal := resultAnswer("epochal", "epochal answer")
		exa := resultAnswer("exa", "exa answer")
		agg := search.NewAggregator([]provider.SearchProvider{epochal, exa}, search.Options{
			Timeout:  time.Second,
			Priority: []string{"epochal", "exa"},
		})
		resp, err := agg.Search(context.Background(), search.Request{Query: "population of Tokyo", Mode: "docs"})
		if err != nil {
			t.Fatalf("Search() error = %v", err)
		}
		if resp.ProviderUsed != "blended(epochal+exa)" {
			t.Fatalf("ProviderUsed = %q, want blended(epochal+exa)", resp.ProviderUsed)
		}
		if resp.Answer != "exa answer" {
			t.Fatalf("Answer = %q, want exa answer", resp.Answer)
		}
		if got := resultURLs(resp.Results); !slices.Equal(got, []string{"https://epochal.test/page", "https://exa.test/page"}) {
			t.Fatalf("result order = %v, want epochal then exa", got)
		}
		epochalQueries := epochal.Queries()
		exaQueries := exa.Queries()
		if len(epochalQueries) != 1 || epochalQueries[0].IncludeAnswer {
			t.Fatalf("epochal queries = %+v, want IncludeAnswer false", epochalQueries)
		}
		if len(exaQueries) != 1 || !exaQueries[0].IncludeAnswer {
			t.Fatalf("exa queries = %+v, want IncludeAnswer true", exaQueries)
		}
	})

	t.Run("explicit plural leg0 empty leg1 answered", func(t *testing.T) {
		t.Parallel()
		tavily := resultAnswer("tavily", "")
		exa := resultAnswer("exa", "exa answer")
		agg := search.NewAggregator([]provider.SearchProvider{tavily, exa}, search.Options{
			Timeout:  time.Second,
			Priority: []string{"tavily", "exa"},
		})
		resp, err := agg.Search(context.Background(), search.Request{
			Query:     "q",
			Providers: []string{"tavily", "exa"},
		})
		if err != nil {
			t.Fatalf("Search() error = %v", err)
		}
		if resp.ProviderUsed != "blended(tavily+exa)" {
			t.Fatalf("ProviderUsed = %q, want blended(tavily+exa)", resp.ProviderUsed)
		}
		if resp.Answer != "exa answer" {
			t.Fatalf("Answer = %q, want exa answer", resp.Answer)
		}
	})

	t.Run("single incapable provider answer ignored", func(t *testing.T) {
		t.Parallel()
		firecrawl := resultAnswer("firecrawl", "firecrawl answer")
		agg := search.NewAggregator([]provider.SearchProvider{firecrawl}, search.Options{Timeout: time.Second})
		resp, err := agg.Search(context.Background(), search.Request{Query: "q", Provider: "firecrawl"})
		if err != nil {
			t.Fatalf("Search() error = %v", err)
		}
		if resp.Answer != "" {
			t.Fatalf("Answer = %q, want empty for incapable provider", resp.Answer)
		}
		queries := firecrawl.Queries()
		if len(queries) != 1 || queries[0].IncludeAnswer {
			t.Fatalf("firecrawl queries = %+v, want IncludeAnswer false", queries)
		}
	})

	t.Run("explain and search agree on blend include_content", func(t *testing.T) {
		t.Parallel()
		tavily := &stubProvider{name: "tavily"}
		firecrawl := &stubProvider{name: "firecrawl"}
		agg := search.NewAggregator([]provider.SearchProvider{tavily, firecrawl}, search.Options{
			Timeout:  time.Second,
			Priority: []string{"tavily", "firecrawl"},
		})
		req := search.Request{Query: "population of Tokyo", Mode: "docs", IncludeContent: true}
		exp, err := agg.Explain(context.Background(), req)
		if err != nil {
			t.Fatalf("Explain() error = %v", err)
		}
		if !exp.IncludeContent || !slices.Equal(exp.BlendProviders, []string{"tavily", "firecrawl"}) ||
			exp.Reason != "Blended tavily+firecrawl" {
			t.Fatalf("explanation = %+v, want truthful blend with include_content", exp)
		}
		resp, err := agg.Search(context.Background(), req)
		if err != nil {
			t.Fatalf("Search() error = %v", err)
		}
		if resp.ProviderUsed != "blended(tavily+firecrawl)" {
			t.Fatalf("ProviderUsed = %q, want blended(tavily+firecrawl)", resp.ProviderUsed)
		}
		for _, stub := range []*stubProvider{tavily, firecrawl} {
			queries := stub.Queries()
			if len(queries) != 1 || !queries[0].IncludeContent {
				t.Fatalf("%s queries = %+v, want IncludeContent true", stub.Name(), queries)
			}
		}
	})
}

func TestSearchFusionDedupesBeforeTruncatingMaxResults(t *testing.T) {
	t.Parallel()
	dupSnippet := "Identical long snippet about distributed consensus protocols coordinating replicated state across servers."
	results := []provider.SearchResult{
		{URL: "https://dup1.test/story", Title: "Duplicate Story", Snippet: dupSnippet},
		{URL: "https://dup2.test/story", Title: "Duplicate Story", Snippet: dupSnippet},
		{URL: "https://unique1.test/a", Title: "Unique One", Snippet: "Marine biology studies coral reef ecosystems in tropical waters and currents."},
		{URL: "https://unique2.test/b", Title: "Unique Two", Snippet: "Medieval architecture features stone vaults and flying buttresses in cathedrals."},
		{URL: "https://unique3.test/c", Title: "Unique Three", Snippet: "Ancient Roman aqueducts transported water across long distances between cities."},
	}
	newProvider := func() *stubProvider {
		return &stubProvider{name: "tavily", fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
			return provider.SearchOutput{Results: results}, nil
		}}
	}
	cases := []struct {
		name string
		req  search.Request
	}{
		{name: "max", req: search.Request{Query: "q", Strategy: "max", MaxResults: 3}},
		{name: "explicit plural", req: search.Request{Query: "q", Providers: []string{"tavily"}, MaxResults: 3}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			stub := newProvider()
			agg := search.NewAggregator([]provider.SearchProvider{stub}, search.Options{Timeout: time.Second})
			resp, err := agg.Search(context.Background(), tc.req)
			if err != nil {
				t.Fatalf("Search() error = %v", err)
			}
			if len(resp.Results) != 3 {
				t.Fatalf("results = %d (%v), want 3 after dedupe before truncation", len(resp.Results), resultURLs(resp.Results))
			}
			want := []string{"https://dup1.test/story", "https://unique1.test/a", "https://unique2.test/b"}
			if got := resultURLs(resp.Results); !slices.Equal(got, want) {
				t.Fatalf("result order = %v, want %v", got, want)
			}
		})
	}
}

func TestSearchEmptyResultsAreFailures(t *testing.T) {
	t.Parallel()

	empty := func(name string) *stubProvider {
		return &stubProvider{name: name, fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
			return provider.SearchOutput{}, nil
		}}
	}
	wantNoResults := func(name string) search.ProviderError {
		return search.ProviderError{
			Provider: name,
			Message:  "provider returned no results",
			Error:    "provider returned no results",
			Code:     provider.ErrorCode("no_results"),
			DocsURL:  provider.ErrorsDocsURL + "#no_results",
		}
	}

	t.Run("fallback continues past empty results", func(t *testing.T) {
		t.Parallel()
		tavily := empty("tavily")
		exa := &stubProvider{name: "exa", fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
			return provider.SearchOutput{Results: []provider.SearchResult{fullResult("https://exa.test/ok", "Exa")}}, nil
		}}
		agg := search.NewAggregator([]provider.SearchProvider{tavily, exa}, search.Options{
			Timeout:  time.Second,
			Priority: []string{"tavily", "exa"},
		})
		resp, err := agg.Search(context.Background(), search.Request{Query: "population of Tokyo", IncludeAnswer: new(false)})
		if err != nil {
			t.Fatalf("Search() error = %v", err)
		}
		if resp.ProviderUsed != "exa" || resp.RouteDebug == nil || !resp.RouteDebug.Fallback {
			t.Fatalf("response = %+v, want exa fallback", resp)
		}
		if len(resp.Results) != 1 || resp.Results[0].URL != "https://exa.test/ok" {
			t.Fatalf("results = %+v", resp.Results)
		}
		if tavily.Calls() != 1 || exa.Calls() != 1 {
			t.Fatalf("calls tavily=%d exa=%d, want 1/1", tavily.Calls(), exa.Calls())
		}
	})

	t.Run("all empty providers return no_results failures", func(t *testing.T) {
		t.Parallel()
		tavily := empty("tavily")
		exa := empty("exa")
		agg := search.NewAggregator([]provider.SearchProvider{tavily, exa}, search.Options{
			Timeout:  time.Second,
			Priority: []string{"tavily", "exa"},
		})
		resp, err := agg.Search(context.Background(), search.Request{Query: "q"})
		if resp != nil {
			t.Fatalf("response = %+v, want nil", resp)
		}
		var allFailed *search.AllFailedError
		if !errors.As(err, &allFailed) {
			t.Fatalf("error = %v, want AllFailedError", err)
		}
		want := []search.ProviderError{wantNoResults("tavily"), wantNoResults("exa")}
		if !slices.Equal(allFailed.Errors, want) {
			t.Fatalf("errors = %+v, want %+v", allFailed.Errors, want)
		}
	})

	t.Run("blend reports empty leg as no_results", func(t *testing.T) {
		t.Parallel()
		tavily := empty("tavily")
		exa := &stubProvider{name: "exa", fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
			return provider.SearchOutput{Results: []provider.SearchResult{fullResult("https://exa.test/ok", "Exa")}}, nil
		}}
		agg := search.NewAggregator([]provider.SearchProvider{tavily, exa}, search.Options{
			Timeout:  time.Second,
			Priority: []string{"tavily", "exa"},
		})
		resp, err := agg.Search(context.Background(), search.Request{Query: "population of Tokyo", Mode: "docs"})
		if err != nil {
			t.Fatalf("Search() error = %v", err)
		}
		if resp.ProviderUsed != "blended(tavily+exa)" {
			t.Fatalf("ProviderUsed = %q, want blended(tavily+exa)", resp.ProviderUsed)
		}
		if len(resp.ProviderErrors) != 1 || resp.ProviderErrors[0] != wantNoResults("tavily") {
			t.Fatalf("ProviderErrors = %+v, want tavily no_results", resp.ProviderErrors)
		}
		if len(resp.Results) != 1 || resp.Results[0].URL != "https://exa.test/ok" {
			t.Fatalf("results = %+v, want exa result", resp.Results)
		}
	})

	t.Run("arxiv empty does not mask provider error", func(t *testing.T) {
		t.Parallel()
		exa := &stubProvider{name: "exa", fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
			return provider.SearchOutput{}, errors.New("exa outage")
		}}
		arxiv := empty("arxiv")
		agg := search.NewAggregator([]provider.SearchProvider{exa, arxiv}, search.Options{Timeout: time.Second})
		resp, err := agg.Search(context.Background(), search.Request{Query: "q"})
		if resp != nil {
			t.Fatalf("response = %+v, want nil", resp)
		}
		var allFailed *search.AllFailedError
		if !errors.As(err, &allFailed) {
			t.Fatalf("error = %v, want AllFailedError", err)
		}
		if len(allFailed.Errors) != 1 || allFailed.Errors[0].Provider != "exa" {
			t.Fatalf("errors = %+v, want only exa failure", allFailed.Errors)
		}
		if arxiv.Calls() != 0 {
			t.Fatalf("arxiv calls = %d, want 0", arxiv.Calls())
		}
	})

	t.Run("max all empty returns no_results failures", func(t *testing.T) {
		t.Parallel()
		exa := empty("exa")
		tavily := empty("tavily")
		agg := search.NewAggregator([]provider.SearchProvider{exa, tavily}, search.Options{
			Timeout:  time.Second,
			Priority: []string{"exa", "tavily"},
		})
		resp, err := agg.Search(context.Background(), search.Request{Query: "q", Strategy: "max"})
		if resp != nil {
			t.Fatalf("response = %+v, want nil", resp)
		}
		var allFailed *search.AllFailedError
		if !errors.As(err, &allFailed) {
			t.Fatalf("error = %v, want AllFailedError", err)
		}
		want := []search.ProviderError{wantNoResults("exa"), wantNoResults("tavily")}
		if !slices.Equal(allFailed.Errors, want) {
			t.Fatalf("errors = %+v, want %+v", allFailed.Errors, want)
		}
	})
}

func TestSearchPerLegTopicAndCategoryDerivation(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name        string
		query       string
		mode        string
		wantTopic   string
		wantSources []string
		wantCats    []string
	}{
		{name: "mode news blend", query: "q", mode: "news", wantTopic: "news", wantSources: []string{"news"}},
		{name: "mode github blend", query: "q", mode: "github", wantTopic: "general", wantSources: []string{"web"}, wantCats: []string{"developer"}},
		{name: "mode pdf blend", query: "q", mode: "pdf", wantTopic: "general", wantSources: []string{"web"}, wantCats: []string{"pdf"}},
		{name: "finance query blend", query: "stock market today", mode: "docs", wantTopic: "finance", wantSources: []string{"web"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			epochal := &stubProvider{name: "epochal"}
			exa := &stubProvider{name: "exa"}
			agg := search.NewAggregator([]provider.SearchProvider{epochal, exa}, search.Options{
				Timeout:  time.Second,
				Priority: []string{"epochal", "exa"},
			})
			resp, err := agg.Search(context.Background(), search.Request{
				Query:    tc.query,
				Mode:     tc.mode,
				Strategy: "balanced",
			})
			if err != nil {
				t.Fatalf("Search() error = %v", err)
			}
			if resp.ProviderUsed != "blended(epochal+exa)" {
				t.Fatalf("ProviderUsed = %q, want blended(epochal+exa)", resp.ProviderUsed)
			}
			for _, stub := range []*stubProvider{epochal, exa} {
				queries := stub.Queries()
				if len(queries) != 1 {
					t.Fatalf("%s queries = %d, want 1", stub.Name(), len(queries))
				}
				q := queries[0]
				if q.Mode != tc.mode || q.Strategy != "balanced" {
					t.Fatalf("%s query mode/strategy = %q/%q, want %q/balanced", stub.Name(), q.Mode, q.Strategy, tc.mode)
				}
				if q.TavilyTopic != tc.wantTopic {
					t.Fatalf("%s TavilyTopic = %q, want %q", stub.Name(), q.TavilyTopic, tc.wantTopic)
				}
				if !slices.Equal(q.FirecrawlSources, tc.wantSources) {
					t.Fatalf("%s FirecrawlSources = %v, want %v", stub.Name(), q.FirecrawlSources, tc.wantSources)
				}
				if !slices.Equal(q.FirecrawlCategories, tc.wantCats) {
					t.Fatalf("%s FirecrawlCategories = %v, want %v", stub.Name(), q.FirecrawlCategories, tc.wantCats)
				}
			}
		})
	}
}

func TestSearchCacheKeyNormalizesProviderSelection(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	newStub := func(name string) *stubProvider {
		return &stubProvider{name: name, fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
			calls.Add(1)
			return provider.SearchOutput{Results: []provider.SearchResult{fullResult("https://"+name+".test/page", name)}}, nil
		}}
	}
	tavily := newStub("tavily")
	exa := newStub("exa")
	agg := search.NewAggregator([]provider.SearchProvider{tavily, exa}, search.Options{
		Timeout:       time.Second,
		CacheTTL:      time.Minute,
		CacheCapacity: 16,
		Priority:      []string{"tavily", "exa"},
	})
	resp1, err := agg.Search(context.Background(), search.Request{
		Query:     "case cache",
		Providers: []string{"Tavily", "exa"},
	})
	if err != nil {
		t.Fatalf("first Search() error = %v", err)
	}
	resp2, err := agg.Search(context.Background(), search.Request{
		Query:     "case cache",
		Providers: []string{"exa", "TAVILY", "tavily"},
	})
	if err != nil {
		t.Fatalf("second Search() error = %v", err)
	}
	if calls.Load() != 2 {
		t.Fatalf("provider calls = %d, want 2 (one per provider, second request cache hit)", calls.Load())
	}
	if resp1.ProviderUsed != resp2.ProviderUsed {
		t.Fatalf("ProviderUsed first=%q second=%q, want identical cached response", resp1.ProviderUsed, resp2.ProviderUsed)
	}

	singular1, err := agg.Search(context.Background(), search.Request{Query: "singular case", Provider: "TAVILY"})
	if err != nil {
		t.Fatalf("singular first Search() error = %v", err)
	}
	singular2, err := agg.Search(context.Background(), search.Request{Query: "singular case", Provider: "tavily"})
	if err != nil {
		t.Fatalf("singular second Search() error = %v", err)
	}
	if calls.Load() != 3 {
		t.Fatalf("provider calls = %d, want 3 after singular cache reuse", calls.Load())
	}
	if singular1.ProviderUsed != "tavily" || singular2.ProviderUsed != "tavily" {
		t.Fatalf("singular ProviderUsed = %q/%q, want tavily", singular1.ProviderUsed, singular2.ProviderUsed)
	}
}

func TestSearchSingularProviderPrecedenceAndMaxValidation(t *testing.T) {
	t.Parallel()

	t.Run("non-auto singular wins over plural and caches consistently", func(t *testing.T) {
		t.Parallel()
		tavily := &stubProvider{name: "tavily"}
		firecrawl := &stubProvider{name: "firecrawl"}
		agg := search.NewAggregator([]provider.SearchProvider{tavily, firecrawl}, search.Options{
			Timeout:       time.Second,
			CacheTTL:      time.Minute,
			CacheCapacity: 16,
		})
		req := search.Request{
			Query:     "singular precedence",
			Provider:  "tavily",
			Providers: []string{"firecrawl"},
			Strategy:  "fast",
		}
		exp, err := agg.Explain(context.Background(), req)
		if err != nil {
			t.Fatalf("Explain() error = %v", err)
		}
		if exp.Provider != "tavily" || exp.Reason != "Explicitly specified tavily" || len(exp.BlendProviders) != 0 {
			t.Fatalf("Explain() = %+v, want singular tavily without blend", exp)
		}
		if len(exp.FallbackChain) == 0 || exp.FallbackChain[0] != "tavily" {
			t.Fatalf("Explain() fallback chain = %v, want tavily first", exp.FallbackChain)
		}
		resp, err := agg.Search(context.Background(), req)
		if err != nil {
			t.Fatalf("Search() error = %v", err)
		}
		if resp.ProviderUsed != "tavily" {
			t.Fatalf("ProviderUsed = %q, want tavily", resp.ProviderUsed)
		}
		if tavily.Calls() != 1 || firecrawl.Calls() != 0 {
			t.Fatalf("calls tavily=%d firecrawl=%d, want 1/0", tavily.Calls(), firecrawl.Calls())
		}
		cached, err := agg.Search(context.Background(), req)
		if err != nil {
			t.Fatalf("cached Search() error = %v", err)
		}
		if cached.ProviderUsed != "tavily" || tavily.Calls() != 1 || firecrawl.Calls() != 0 {
			t.Fatalf("cached response = %+v calls tavily=%d firecrawl=%d, want tavily with 1/0 calls",
				cached, tavily.Calls(), firecrawl.Calls())
		}

		singularOther := search.Request{Query: "singular precedence", Provider: "firecrawl", Strategy: "fast"}
		otherResp, err := agg.Search(context.Background(), singularOther)
		if err != nil {
			t.Fatalf("other singular Search() error = %v", err)
		}
		if otherResp.ProviderUsed != "firecrawl" || tavily.Calls() != 1 || firecrawl.Calls() != 1 {
			t.Fatalf("other singular response = %+v calls tavily=%d firecrawl=%d, want firecrawl with 1/1 calls",
				otherResp, tavily.Calls(), firecrawl.Calls())
		}

		autoPlural := search.Request{
			Query:     "singular precedence",
			Provider:  "auto",
			Providers: []string{"firecrawl"},
			Strategy:  "fast",
		}
		pluralExp, err := agg.Explain(context.Background(), autoPlural)
		if err != nil {
			t.Fatalf("plural Explain() error = %v", err)
		}
		if pluralExp.Provider != "blended(firecrawl)" || !slices.Equal(pluralExp.BlendProviders, []string{"firecrawl"}) {
			t.Fatalf("plural Explain() = %+v, want blended(firecrawl)", pluralExp)
		}
		pluralResp, err := agg.Search(context.Background(), autoPlural)
		if err != nil {
			t.Fatalf("plural Search() error = %v", err)
		}
		if pluralResp.ProviderUsed != "blended(firecrawl)" {
			t.Fatalf("plural ProviderUsed = %q, want blended(firecrawl)", pluralResp.ProviderUsed)
		}
		if tavily.Calls() != 1 || firecrawl.Calls() != 2 {
			t.Fatalf("calls after auto plural tavily=%d firecrawl=%d, want 1/2", tavily.Calls(), firecrawl.Calls())
		}
	})

	t.Run("bogus singular errors even when plural is valid", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name string
			req  search.Request
		}{
			{name: "non_max", req: search.Request{Query: "q", Provider: "nope", Providers: []string{"tavily"}, Strategy: "fast"}},
			{name: "max", req: search.Request{Query: "q", Provider: "nope", Providers: []string{"tavily"}, Strategy: "max"}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				tavily := &stubProvider{name: "tavily"}
				agg := search.NewAggregator([]provider.SearchProvider{tavily}, search.Options{Timeout: time.Second})
				resp, err := agg.Search(context.Background(), tc.req)
				if resp != nil {
					t.Fatalf("Search() response = %+v, want nil", resp)
				}
				var unknown *search.UnknownProviderError
				if !errors.As(err, &unknown) || unknown.Name != "nope" {
					t.Fatalf("Search() error = %v, want UnknownProviderError nope", err)
				}
				exp, err := agg.Explain(context.Background(), tc.req)
				if exp != nil {
					t.Fatalf("Explain() = %+v, want nil", exp)
				}
				var expUnknown *search.UnknownProviderError
				if !errors.As(err, &expUnknown) || expUnknown.Name != "nope" {
					t.Fatalf("Explain() error = %v, want UnknownProviderError nope", err)
				}
				if tavily.Calls() != 0 {
					t.Fatalf("provider calls = %d, want 0", tavily.Calls())
				}
			})
		}
	})

	t.Run("max singular is validated but ignored for selection", func(t *testing.T) {
		t.Parallel()

		t.Run("all providers selected without plural", func(t *testing.T) {
			t.Parallel()
			exa := &stubProvider{name: "exa"}
			firecrawl := &stubProvider{name: "firecrawl"}
			tavily := &stubProvider{name: "tavily"}
			agg := search.NewAggregator([]provider.SearchProvider{exa, firecrawl, tavily}, search.Options{Timeout: time.Second})
			req := search.Request{Query: "q", Strategy: "max", Provider: "firecrawl"}
			exp, err := agg.Explain(context.Background(), req)
			if err != nil {
				t.Fatalf("Explain() error = %v", err)
			}
			if exp.Provider != "max" || !slices.Equal(exp.BlendProviders, []string{"exa", "firecrawl", "tavily"}) {
				t.Fatalf("Explain() = %+v, want max all providers", exp)
			}
			resp, err := agg.Search(context.Background(), req)
			if err != nil {
				t.Fatalf("Search() error = %v", err)
			}
			if resp.ProviderUsed != "max(exa+firecrawl+tavily)" {
				t.Fatalf("ProviderUsed = %q, want max(exa+firecrawl+tavily)", resp.ProviderUsed)
			}
			if exa.Calls() != 1 || firecrawl.Calls() != 1 || tavily.Calls() != 1 {
				t.Fatalf("calls exa=%d firecrawl=%d tavily=%d, want 1/1/1",
					exa.Calls(), firecrawl.Calls(), tavily.Calls())
			}
		})

		t.Run("plural subset ignores valid singular", func(t *testing.T) {
			t.Parallel()
			exa := &stubProvider{name: "exa"}
			firecrawl := &stubProvider{name: "firecrawl"}
			tavily := &stubProvider{name: "tavily"}
			agg := search.NewAggregator([]provider.SearchProvider{exa, firecrawl, tavily}, search.Options{
				Timeout:       time.Second,
				CacheTTL:      time.Minute,
				CacheCapacity: 16,
			})
			req := search.Request{
				Query:     "max singular ignored",
				Strategy:  "max",
				Provider:  "tavily",
				Providers: []string{"exa", "firecrawl"},
			}
			exp, err := agg.Explain(context.Background(), req)
			if err != nil {
				t.Fatalf("Explain() error = %v", err)
			}
			if exp.Provider != "max" || !slices.Equal(exp.BlendProviders, []string{"exa", "firecrawl"}) {
				t.Fatalf("Explain() = %+v, want max subset [exa firecrawl]", exp)
			}
			resp, err := agg.Search(context.Background(), req)
			if err != nil {
				t.Fatalf("Search() error = %v", err)
			}
			if resp.ProviderUsed != "max(exa+firecrawl)" {
				t.Fatalf("ProviderUsed = %q, want max(exa+firecrawl)", resp.ProviderUsed)
			}
			if exa.Calls() != 1 || firecrawl.Calls() != 1 || tavily.Calls() != 0 {
				t.Fatalf("calls exa=%d firecrawl=%d tavily=%d, want 1/1/0",
					exa.Calls(), firecrawl.Calls(), tavily.Calls())
			}
			cached, err := agg.Search(context.Background(), req)
			if err != nil {
				t.Fatalf("cached Search() error = %v", err)
			}
			if cached.ProviderUsed != "max(exa+firecrawl)" || exa.Calls() != 1 || firecrawl.Calls() != 1 || tavily.Calls() != 0 {
				t.Fatalf("cached response = %+v calls exa=%d firecrawl=%d tavily=%d, want max(exa+firecrawl) with 1/1/0",
					cached, exa.Calls(), firecrawl.Calls(), tavily.Calls())
			}
			after, err := agg.Explain(context.Background(), req)
			if err != nil {
				t.Fatalf("Explain() after cache error = %v", err)
			}
			if after.Provider != "max" || !slices.Equal(after.BlendProviders, []string{"exa", "firecrawl"}) {
				t.Fatalf("Explain() after cache = %+v, want max subset [exa firecrawl]", after)
			}
		})
	})
}

func TestSearchFetchCancellationPreservesSharedWork(t *testing.T) {
	// Not parallel: stack inspection asserts the coalesced follower is waiting.
	var calls atomic.Int32
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseFn := func() { releaseOnce.Do(func() { close(release) }) }
	defer releaseFn()

	stub := &stubProvider{name: "tavily", fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
		calls.Add(1)
		entered <- struct{}{}
		<-release
		return provider.SearchOutput{Results: []provider.SearchResult{fullResult("https://shared-work.test/page", "Shared")}}, nil
	}}
	agg := search.NewAggregator([]provider.SearchProvider{stub}, search.Options{
		Timeout:       5 * time.Second,
		CacheTTL:      time.Minute,
		CacheCapacity: 16,
	})
	req := search.Request{Query: "cancel shared"}

	type outcome struct {
		resp *search.Response
		err  error
	}
	leaderCtx, cancelLeader := context.WithCancel(context.Background())
	leaderDone := make(chan outcome, 1)
	go func() {
		resp, err := agg.Search(leaderCtx, req)
		leaderDone <- outcome{resp, err}
	}()
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("leader did not enter provider")
	}

	followerDone := make(chan outcome, 1)
	go func() {
		resp, err := agg.Search(context.Background(), req)
		followerDone <- outcome{resp, err}
	}()
	// Both the leader caller and the follower wait on the shared flight.
	waitForSearchSingleflightWaiters(t, "TestSearchFetchCancellationPreservesSharedWork", 2)

	cancelLeader()
	select {
	case out := <-leaderDone:
		if out.resp != nil {
			t.Fatalf("leader response = %+v, want nil", out.resp)
		}
		if !errors.Is(out.err, context.Canceled) {
			t.Fatalf("leader error = %v, want context.Canceled", out.err)
		}
	case <-time.After(time.Second):
		t.Fatal("leader did not return promptly after cancellation")
	}

	releaseFn()
	select {
	case out := <-followerDone:
		if out.err != nil {
			t.Fatalf("follower error = %v", out.err)
		}
		if len(out.resp.Results) != 1 || out.resp.Results[0].URL != "https://shared-work.test/page" {
			t.Fatalf("follower results = %+v", out.resp.Results)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("follower did not receive shared result")
	}
	if calls.Load() != 1 {
		t.Fatalf("provider calls = %d, want 1 shared call", calls.Load())
	}
}

func TestSearchHTTPProviderErrorClassification(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		err  error
		want search.ProviderError
	}{
		{
			name: "429 rate limit keeps retry-after metadata",
			err: &provider.HTTPError{
				Provider:   "tavily",
				Status:     429,
				Body:       "too many requests",
				Retryable:  true,
				RetryAfter: 30 * time.Second,
			},
			want: search.ProviderError{
				Provider:          "tavily",
				Message:           "HTTP 429 rate limit exceeded",
				Error:             "HTTP 429 rate limit exceeded (provider detail: too many requests) — retry after 30s; keys rotate automatically and the client waits/retries when timeout budget allows",
				Code:              provider.ErrorCodeRateLimited,
				Hint:              "retry after 30s; keys rotate automatically and the client waits/retries when timeout budget allows",
				Detail:            "too many requests",
				Retryable:         true,
				RetryAfterSeconds: 30,
				StatusCode:        429,
				DocsURL:           provider.ErrorsDocsURL + "#rate_limited",
			},
		},
		{
			name: "429 propagates upstream code request id param and docs url",
			err: &provider.HTTPError{
				Provider:     "tavily",
				Status:       429,
				Body:         `{"error":{"code":"RATE_LIMITED","param":"query"}}`,
				Retryable:    true,
				RetryAfter:   5 * time.Second,
				UpstreamCode: "RATE_LIMITED",
				RequestID:    "req-abc",
				Param:        "query",
			},
			want: search.ProviderError{
				Provider:          "tavily",
				Message:           "HTTP 429 rate limit exceeded",
				Error:             `HTTP 429 rate limit exceeded (provider detail: {"error":{"code":"RATE_LIMITED","param":"query"}}) — retry after 5s; keys rotate automatically and the client waits/retries when timeout budget allows`,
				Code:              provider.ErrorCodeRateLimited,
				Hint:              "retry after 5s; keys rotate automatically and the client waits/retries when timeout budget allows",
				Detail:            `{"error":{"code":"RATE_LIMITED","param":"query"}}`,
				Retryable:         true,
				RetryAfterSeconds: 5,
				StatusCode:        429,
				UpstreamCode:      "RATE_LIMITED",
				RequestID:         "req-abc",
				Param:             "query",
				DocsURL:           provider.ErrorsDocsURL + "#rate_limited",
			},
		},
		{
			name: "500 upstream failure carries friendly message and retryable hint",
			err: &provider.HTTPError{
				Provider:  "tavily",
				Status:    500,
				Retryable: true,
			},
			want: search.ProviderError{
				Provider:   "tavily",
				Message:    "HTTP 500 provider temporarily unavailable",
				Error:      "HTTP 500 provider temporarily unavailable — retry later or use another provider",
				Code:       provider.ErrorCodeUpstreamUnavailable,
				Hint:       "retry later or use another provider",
				Retryable:  true,
				StatusCode: 500,
				DocsURL:    provider.ErrorsDocsURL + "#upstream_unavailable",
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tavily := &stubProvider{name: "tavily", fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
				return provider.SearchOutput{}, tc.err
			}}
			agg := search.NewAggregator([]provider.SearchProvider{tavily}, search.Options{Timeout: time.Second})
			resp, err := agg.Search(context.Background(), search.Request{
				Query:     "q",
				Providers: []string{"tavily"},
			})
			if resp != nil {
				t.Fatalf("response = %+v, want nil", resp)
			}
			var allFailed *search.AllFailedError
			if !errors.As(err, &allFailed) {
				t.Fatalf("error = %v, want *AllFailedError", err)
			}
			if len(allFailed.Errors) != 1 || allFailed.Errors[0] != tc.want {
				t.Fatalf("errors = %+v, want [%+v]", allFailed.Errors, tc.want)
			}
			msg := err.Error()
			if !strings.Contains(msg, "tavily: "+tc.want.Message) || !strings.Contains(msg, tc.want.Hint) {
				t.Fatalf("error string = %q, want friendly provider message and hint", msg)
			}
		})
	}
}

func TestSearchDeepScrapesSingleAndExplicitRoutes(t *testing.T) {
	t.Parallel()

	providerStub := func(name string) *stubProvider {
		snippets := map[string]string{
			"tavily": "Distributed consensus protocols coordinate replicated state across servers reliably.",
			"exa":    "Marine biology studies coral reef ecosystems in tropical waters worldwide.",
		}
		snippet := snippets[name]
		if snippet == "" {
			snippet = fullQualitySnippet
		}
		return &stubProvider{name: name, fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
			return provider.SearchOutput{Results: []provider.SearchResult{{
				URL:     "https://" + name + ".test/page",
				Title:   name,
				Snippet: snippet,
			}}}, nil
		}}
	}
	extractorWithBudgetCheck := func(t *testing.T) *stubExtractor {
		t.Helper()
		return &stubExtractor{fn: func(ctx context.Context, url string, _ extract.ExtractOptions) (provider.ExtractResult, error) {
			deadline, ok := ctx.Deadline()
			if !ok {
				t.Errorf("extract ctx missing deadline for %s", url)
			} else if remaining := time.Until(deadline); remaining <= 0 || remaining > time.Minute {
				t.Errorf("extract deadline remaining = %v, want within 60s budget", remaining)
			}
			return provider.ExtractResult{URL: url, Content: "scraped " + url}, nil
		}}
	}

	t.Run("auto single route scrapes and sets deep reason", func(t *testing.T) {
		t.Parallel()
		tavily := providerStub("tavily")
		extractor := extractorWithBudgetCheck(t)
		agg := search.NewAggregator([]provider.SearchProvider{tavily}, search.Options{
			Timeout:   time.Second,
			Extractor: extractor,
		})
		resp, err := agg.Search(context.Background(), search.Request{Query: "q", Strategy: "deep"})
		if err != nil {
			t.Fatalf("Search() error = %v", err)
		}
		if resp.ProviderUsed != "tavily" {
			t.Fatalf("ProviderUsed = %q, want tavily", resp.ProviderUsed)
		}
		if resp.RouteDebug == nil || resp.RouteDebug.Strategy != "deep" ||
			resp.RouteDebug.Reason != "Deep tavily + content scrape" {
			t.Fatalf("RouteDebug = %+v, want deep reason", resp.RouteDebug)
		}
		if len(resp.Results) != 1 || resp.Results[0].Content != "scraped https://tavily.test/page" {
			t.Fatalf("results = %+v, want scraped content", resp.Results)
		}
		if calls := extractor.Calls(); len(calls) != 1 || calls[0].url != "https://tavily.test/page" {
			t.Fatalf("extractor calls = %+v, want one scrape", calls)
		}
	})

	t.Run("explicit singular provider scrapes and sets deep reason", func(t *testing.T) {
		t.Parallel()
		tavily := providerStub("tavily")
		exa := providerStub("exa")
		extractor := extractorWithBudgetCheck(t)
		agg := search.NewAggregator([]provider.SearchProvider{tavily, exa}, search.Options{
			Timeout:   time.Second,
			Extractor: extractor,
		})
		resp, err := agg.Search(context.Background(), search.Request{
			Query:    "q",
			Provider: "tavily",
			Strategy: "deep",
		})
		if err != nil {
			t.Fatalf("Search() error = %v", err)
		}
		if resp.ProviderUsed != "tavily" {
			t.Fatalf("ProviderUsed = %q, want tavily", resp.ProviderUsed)
		}
		if resp.RouteDebug == nil || resp.RouteDebug.Strategy != "deep" ||
			resp.RouteDebug.Reason != "Deep tavily + content scrape" {
			t.Fatalf("RouteDebug = %+v, want deep reason", resp.RouteDebug)
		}
		if len(resp.Results) != 1 || resp.Results[0].Content != "scraped https://tavily.test/page" {
			t.Fatalf("results = %+v, want scraped content", resp.Results)
		}
		if exa.Calls() != 0 {
			t.Fatalf("exa calls = %d, want 0", exa.Calls())
		}
	})

	t.Run("explicit plural providers scrape and set deep reason", func(t *testing.T) {
		t.Parallel()
		tavily := providerStub("tavily")
		exa := providerStub("exa")
		extractor := extractorWithBudgetCheck(t)
		agg := search.NewAggregator([]provider.SearchProvider{tavily, exa}, search.Options{
			Timeout:   time.Second,
			Extractor: extractor,
			Priority:  []string{"tavily", "exa"},
		})
		resp, err := agg.Search(context.Background(), search.Request{
			Query:     "q",
			Providers: []string{"tavily", "exa"},
			Strategy:  "deep",
		})
		if err != nil {
			t.Fatalf("Search() error = %v", err)
		}
		if resp.ProviderUsed != "blended(tavily+exa)" {
			t.Fatalf("ProviderUsed = %q, want blended(tavily+exa)", resp.ProviderUsed)
		}
		if resp.RouteDebug == nil || resp.RouteDebug.Strategy != "deep" ||
			resp.RouteDebug.Reason != "Deep tavily+exa + content scrape" {
			t.Fatalf("RouteDebug = %+v, want deep reason", resp.RouteDebug)
		}
		if len(resp.Results) != 2 {
			t.Fatalf("results = %d, want 2", len(resp.Results))
		}
		for _, item := range resp.Results {
			if item.Content != "scraped "+item.URL {
				t.Fatalf("result content = %q, want scraped %s", item.Content, item.URL)
			}
		}
		if calls := extractor.Calls(); len(calls) != 2 {
			t.Fatalf("extractor calls = %d, want 2", len(calls))
		}
		for _, stub := range []*stubProvider{tavily, exa} {
			queries := stub.Queries()
			if len(queries) != 1 || !queries[0].IncludeContent {
				t.Fatalf("%s queries = %+v, want IncludeContent true", stub.Name(), queries)
			}
		}
	})
}

func TestSearchSoleCanceledCallerCancelsWork(t *testing.T) {
	type outcome struct {
		resp *search.Response
		err  error
	}

	t.Run("provider work is canceled when last waiter leaves", func(t *testing.T) {
		t.Parallel()
		started := make(chan struct{})
		canceled := make(chan struct{})
		stub := &stubProvider{name: "tavily", fn: func(ctx context.Context, _ provider.SearchQuery) (provider.SearchOutput, error) {
			close(started)
			<-ctx.Done()
			close(canceled)
			return provider.SearchOutput{}, ctx.Err()
		}}
		agg := search.NewAggregator([]provider.SearchProvider{stub}, search.Options{Timeout: 5 * time.Second})
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		done := make(chan outcome, 1)
		go func() {
			resp, err := agg.Search(ctx, search.Request{Query: "sole cancel"})
			done <- outcome{resp, err}
		}()
		select {
		case <-started:
		case <-time.After(2 * time.Second):
			t.Fatal("provider did not start")
		}
		cancel()
		select {
		case out := <-done:
			if out.resp != nil || !errors.Is(out.err, context.Canceled) {
				t.Fatalf("Search() = %+v, %v; want context.Canceled", out.resp, out.err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("Search did not return after cancellation")
		}
		select {
		case <-canceled:
		case <-time.After(2 * time.Second):
			t.Fatal("provider context was not canceled when sole waiter left")
		}
	})

	t.Run("deep scrape work is canceled when last waiter leaves", func(t *testing.T) {
		t.Parallel()
		started := make(chan struct{})
		canceled := make(chan struct{})
		stub := &stubProvider{name: "tavily", fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
			return provider.SearchOutput{Results: []provider.SearchResult{fullResult("https://scrape.test/page", "Page")}}, nil
		}}
		extractor := &stubExtractor{fn: func(ctx context.Context, _ string, _ extract.ExtractOptions) (provider.ExtractResult, error) {
			close(started)
			<-ctx.Done()
			close(canceled)
			return provider.ExtractResult{}, ctx.Err()
		}}
		agg := search.NewAggregator([]provider.SearchProvider{stub}, search.Options{
			Timeout:   5 * time.Second,
			Extractor: extractor,
		})
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		done := make(chan outcome, 1)
		go func() {
			resp, err := agg.Search(ctx, search.Request{Query: "q", Mode: "research"})
			done <- outcome{resp, err}
		}()
		select {
		case <-started:
		case <-time.After(2 * time.Second):
			t.Fatal("extractor did not start")
		}
		cancel()
		select {
		case out := <-done:
			if out.resp != nil || !errors.Is(out.err, context.Canceled) {
				t.Fatalf("Search() = %+v, %v; want context.Canceled", out.resp, out.err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("Search did not return after cancellation")
		}
		select {
		case <-canceled:
		case <-time.After(2 * time.Second):
			t.Fatal("extractor context was not canceled when sole waiter left")
		}
	})
}

func TestSearchContentRoutingRespectsHealth(t *testing.T) {
	t.Parallel()

	markUnhealthy := func(tracker *health.Tracker, name string) {
		for range 5 {
			tracker.Record(name, false, 5*time.Second)
		}
		if tracker.Healthy(name) {
			t.Fatalf("%s should be unhealthy", name)
		}
	}

	t.Run("unhealthy firecrawl falls back to next healthy priority provider", func(t *testing.T) {
		t.Parallel()
		tracker := health.NewTracker()
		markUnhealthy(tracker, "firecrawl")
		firecrawl := &stubProvider{name: "firecrawl"}
		exa := &stubProvider{name: "exa"}
		tavily := &stubProvider{name: "tavily"}
		agg := search.NewAggregator([]provider.SearchProvider{firecrawl, exa, tavily}, search.Options{
			Timeout:  time.Second,
			Health:   tracker,
			Priority: []string{"firecrawl", "exa", "tavily"},
		})
		req := search.Request{Query: "q", IncludeContent: true, IncludeAnswer: new(false)}
		exp, err := agg.Explain(context.Background(), req)
		if err != nil {
			t.Fatalf("Explain() error = %v", err)
		}
		wantReason := "Firecrawl unavailable, content query falls back to Exa"
		if exp.Provider != "exa" || exp.Reason != wantReason || !exp.IncludeContent {
			t.Fatalf("explanation = %+v, want exa reason %q", exp, wantReason)
		}
		resp, err := agg.Search(context.Background(), req)
		if err != nil {
			t.Fatalf("Search() error = %v", err)
		}
		if resp.ProviderUsed != "exa" {
			t.Fatalf("ProviderUsed = %q, want exa", resp.ProviderUsed)
		}
		if firecrawl.Calls() != 0 || exa.Calls() != 1 || tavily.Calls() != 0 {
			t.Fatalf("calls firecrawl=%d exa=%d tavily=%d, want 0/1/0",
				firecrawl.Calls(), exa.Calls(), tavily.Calls())
		}
	})

	t.Run("unhealthy top priority content provider falls to next healthy", func(t *testing.T) {
		t.Parallel()
		tracker := health.NewTracker()
		markUnhealthy(tracker, "tavily")
		tavily := &stubProvider{name: "tavily"}
		exa := &stubProvider{name: "exa"}
		agg := search.NewAggregator([]provider.SearchProvider{tavily, exa}, search.Options{
			Timeout:  time.Second,
			Health:   tracker,
			Priority: []string{"tavily", "exa"},
		})
		req := search.Request{Query: "q", IncludeContent: true, IncludeAnswer: new(false)}
		exp, err := agg.Explain(context.Background(), req)
		if err != nil {
			t.Fatalf("Explain() error = %v", err)
		}
		wantReason := "Firecrawl not configured, content query falls back to Exa"
		if exp.Provider != "exa" || exp.Reason != wantReason || !exp.IncludeContent {
			t.Fatalf("explanation = %+v, want exa reason %q", exp, wantReason)
		}
		resp, err := agg.Search(context.Background(), req)
		if err != nil {
			t.Fatalf("Search() error = %v", err)
		}
		if resp.ProviderUsed != "exa" {
			t.Fatalf("ProviderUsed = %q, want exa", resp.ProviderUsed)
		}
		if tavily.Calls() != 0 || exa.Calls() != 1 {
			t.Fatalf("calls tavily=%d exa=%d, want 0/1", tavily.Calls(), exa.Calls())
		}
	})

	t.Run("no healthy content provider falls through to degraded route", func(t *testing.T) {
		t.Parallel()
		tracker := health.NewTracker()
		markUnhealthy(tracker, "firecrawl")
		markUnhealthy(tracker, "exa")
		firecrawl := &stubProvider{name: "firecrawl"}
		exa := &stubProvider{name: "exa"}
		agg := search.NewAggregator([]provider.SearchProvider{firecrawl, exa}, search.Options{
			Timeout:  time.Second,
			Health:   tracker,
			Priority: []string{"firecrawl", "exa"},
		})
		req := search.Request{Query: "q", IncludeContent: true, IncludeAnswer: new(false)}
		exp, err := agg.Explain(context.Background(), req)
		if err != nil {
			t.Fatalf("Explain() error = %v", err)
		}
		wantReason := "Fallback — degraded mode, highest health score"
		if exp.Provider != "firecrawl" || exp.Reason != wantReason || !exp.IncludeContent {
			t.Fatalf("explanation = %+v, want degraded firecrawl route", exp)
		}
		resp, err := agg.Search(context.Background(), req)
		if err != nil {
			t.Fatalf("Search() error = %v", err)
		}
		if resp.ProviderUsed != "firecrawl" || resp.RouteDebug == nil || resp.RouteDebug.Reason != wantReason {
			t.Fatalf("response = %+v, want degraded firecrawl route", resp)
		}
		if firecrawl.Calls() != 1 || exa.Calls() != 0 {
			t.Fatalf("calls firecrawl=%d exa=%d, want 1/0", firecrawl.Calls(), exa.Calls())
		}
	})
}

func TestSearchVerifyRetainsContentDecisionProvider(t *testing.T) {
	t.Parallel()
	tavily := &stubProvider{name: "tavily"}
	you := &stubProvider{name: "you"}
	exa := &stubProvider{name: "exa"}
	firecrawl := &stubProvider{name: "firecrawl"}
	agg := search.NewAggregator([]provider.SearchProvider{tavily, you, exa, firecrawl}, search.Options{
		Timeout:  time.Second,
		Priority: []string{"tavily", "you", "exa", "firecrawl"},
	})
	req := search.Request{Query: "React vs Vue", IncludeContent: true}
	exp, err := agg.Explain(context.Background(), req)
	if err != nil {
		t.Fatalf("Explain() error = %v", err)
	}
	wantBlend := []string{"tavily", "firecrawl", "you"}
	if exp.Strategy != "verify" || exp.Provider != "firecrawl" || !exp.IncludeContent ||
		!slices.Equal(exp.BlendProviders, wantBlend) ||
		exp.Reason != "Verify tavily+firecrawl+you — corroboration counts attached" {
		t.Fatalf("explanation = %+v, want verify blend %v retaining firecrawl", exp, wantBlend)
	}
	resp, err := agg.Search(context.Background(), req)
	if err != nil {
		t.Fatalf("Search() error = %v", err)
	}
	if resp.ProviderUsed != "verify(tavily+firecrawl+you)" {
		t.Fatalf("ProviderUsed = %q, want verify(tavily+firecrawl+you)", resp.ProviderUsed)
	}
	if resp.RouteDebug == nil || resp.RouteDebug.Reason != exp.Reason {
		t.Fatalf("RouteDebug = %+v, want reason %q", resp.RouteDebug, exp.Reason)
	}
	firecrawlQueries := firecrawl.Queries()
	if len(firecrawlQueries) != 1 || !firecrawlQueries[0].IncludeContent {
		t.Fatalf("firecrawl queries = %+v, want one content query", firecrawlQueries)
	}
	if exa.Calls() != 0 {
		t.Fatalf("exa calls = %d, want 0", exa.Calls())
	}
}

func TestReciprocalRankFusionNoURLCorroboration(t *testing.T) {
	t.Parallel()

	t.Run("same no-url item fuses across providers and ranks", func(t *testing.T) {
		t.Parallel()
		shared := provider.SearchResult{Title: "Shared no URL", Snippet: fullQualitySnippet}
		lists := []search.RankedList{
			{Provider: "tavily", Weight: 1, Items: []provider.SearchResult{shared}},
			{Provider: "exa", Weight: 0.7, Items: []provider.SearchResult{
				{Title: "Other", Snippet: fullQualitySnippet},
				shared,
			}},
		}
		got := search.ReciprocalRankFusion(lists, 10)
		if len(got) != 2 {
			t.Fatalf("results = %d, want 2: %+v", len(got), got)
		}
		if got[0].Title != "Shared no URL" || got[0].Corroboration != 2 ||
			!slices.Equal(got[0].CorroboratedBy, []string{"tavily", "exa"}) {
			t.Fatalf("shared result = %+v, want corroboration 2", got[0])
		}
		assertScore(t, "shared no-url", got[0].Score, 1.0/60+0.7/61)
		if got[1].Title != "Other" || got[1].Corroboration != 1 {
			t.Fatalf("other result = %+v, want corroboration 1", got[1])
		}
	})

	t.Run("no-url content key truncation is utf-8 safe", func(t *testing.T) {
		t.Parallel()
		content := strings.Repeat("€", 40)
		lists := []search.RankedList{
			{Provider: "tavily", Weight: 1, Items: []provider.SearchResult{
				{Title: "Unicode", Snippet: "snippet", Content: content},
			}},
			{Provider: "exa", Weight: 0.7, Items: []provider.SearchResult{
				{Title: "  unicode  ", Snippet: "  SNIPPET ", Content: content},
				{Title: "Other", Snippet: fullQualitySnippet},
			}},
		}
		got := search.ReciprocalRankFusion(lists, 10)
		if len(got) != 2 {
			t.Fatalf("results = %d, want 2: %+v", len(got), got)
		}
		var fused provider.SearchResult
		for _, item := range got {
			if item.Title == "Unicode" || strings.EqualFold(strings.TrimSpace(item.Title), "unicode") {
				fused = item
				break
			}
		}
		if fused.Corroboration != 2 || !slices.Equal(fused.CorroboratedBy, []string{"tavily", "exa"}) {
			t.Fatalf("unicode fusion = %+v, want corroboration 2", fused)
		}
		if !utf8.ValidString(fused.Content) || fused.Content != content {
			t.Fatalf("fused content invalid or changed: %q", fused.Content)
		}
	})

	t.Run("empty placeholder is distinct from content-bearing item", func(t *testing.T) {
		t.Parallel()
		lists := []search.RankedList{{
			Provider: "tavily",
			Weight:   1,
			Items: []provider.SearchResult{
				{},
				{Title: "Content item", Snippet: fullQualitySnippet},
			},
		}}
		got := search.ReciprocalRankFusion(lists, 10)
		if len(got) != 2 {
			t.Fatalf("results = %d, want 2: %+v", len(got), got)
		}
	})
}

func TestSearchSingleCitationsDedupeAndSnippet(t *testing.T) {
	t.Parallel()

	t.Run("provider citations dedupe unconditionally in single mode", func(t *testing.T) {
		t.Parallel()
		stub := &stubProvider{name: "tavily", fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
			return provider.SearchOutput{
				Results: []provider.SearchResult{fullResult("https://result.test/a", "Result")},
				Citations: []provider.Citation{
					{URL: ""},
					{Title: "First", URL: "https://cite.test/a?utm_source=t", Snippet: "s1"},
					{Title: "Dup", URL: "https://CITE.test/a/", Snippet: "dup"},
				},
			}, nil
		}}
		agg := search.NewAggregator([]provider.SearchProvider{stub}, search.Options{Timeout: time.Second})
		resp, err := agg.Search(context.Background(), search.Request{Query: "q", Provider: "tavily"})
		if err != nil {
			t.Fatalf("Search() error = %v", err)
		}
		want := []provider.Citation{{Title: "First", URL: "https://cite.test/a?utm_source=t", Snippet: "s1"}}
		if !slices.Equal(resp.Citations, want) {
			t.Fatalf("Citations = %+v, want %+v", resp.Citations, want)
		}
	})

	t.Run("blank provider citations fall back to derived results", func(t *testing.T) {
		t.Parallel()
		stub := &stubProvider{name: "tavily", fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
			return provider.SearchOutput{
				Results: []provider.SearchResult{{
					URL:     "https://derive.test/blank",
					Title:   "Derived",
					Snippet: fullQualitySnippet,
				}},
				Citations: []provider.Citation{{URL: ""}, {URL: "   "}},
			}, nil
		}}
		agg := search.NewAggregator([]provider.SearchProvider{stub}, search.Options{Timeout: time.Second})
		resp, err := agg.Search(context.Background(), search.Request{Query: "q", Provider: "tavily"})
		if err != nil {
			t.Fatalf("Search() error = %v", err)
		}
		want := []provider.Citation{{
			Title:   "Derived",
			URL:     "https://derive.test/blank",
			Snippet: fullQualitySnippet,
		}}
		if !slices.Equal(resp.Citations, want) {
			t.Fatalf("Citations = %+v, want %+v", resp.Citations, want)
		}
	})

	t.Run("derived single citations include snippet", func(t *testing.T) {
		t.Parallel()
		stub := &stubProvider{name: "tavily", fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
			return provider.SearchOutput{Results: []provider.SearchResult{{
				URL:     "https://derive.test/page",
				Title:   "Derived",
				Snippet: fullQualitySnippet,
			}}}, nil
		}}
		agg := search.NewAggregator([]provider.SearchProvider{stub}, search.Options{Timeout: time.Second})
		resp, err := agg.Search(context.Background(), search.Request{Query: "q", Provider: "tavily"})
		if err != nil {
			t.Fatalf("Search() error = %v", err)
		}
		want := []provider.Citation{{
			Title:   "Derived",
			URL:     "https://derive.test/page",
			Snippet: fullQualitySnippet,
		}}
		if !slices.Equal(resp.Citations, want) {
			t.Fatalf("Citations = %+v, want %+v", resp.Citations, want)
		}
	})
}

func TestSearchDomainListPreservesPathCase(t *testing.T) {
	t.Parallel()
	stub := &stubProvider{name: "tavily"}
	agg := search.NewAggregator([]provider.SearchProvider{stub}, search.Options{
		Timeout:       time.Second,
		CacheTTL:      time.Minute,
		CacheCapacity: 16,
	})
	first, err := agg.Search(context.Background(), search.Request{
		Query:     "path case",
		Providers: []string{"tavily"},
		IncludeDomains: provider.StringList{
			"Example.COM/API/Path",
			"HTTPS://Docs.Test/Docs/",
			"example.com/api/path",
			"example.com/API/Path",
		},
	})
	if err != nil {
		t.Fatalf("first Search() error = %v", err)
	}
	second, err := agg.Search(context.Background(), search.Request{
		Query:     "path case",
		Providers: []string{"tavily"},
		IncludeDomains: provider.StringList{
			"https://docs.test/Docs/",
			"example.com/API/Path",
			"example.com/api/path",
		},
	})
	if err != nil {
		t.Fatalf("second Search() error = %v", err)
	}
	if stub.Calls() != 1 {
		t.Fatalf("provider calls = %d, want 1 cache hit (host/scheme case only differs)", stub.Calls())
	}
	if first.ProviderUsed != second.ProviderUsed {
		t.Fatalf("ProviderUsed first=%q second=%q", first.ProviderUsed, second.ProviderUsed)
	}
	wantInclude := []string{"example.com/API/Path", "example.com/api/path", "https://docs.test/Docs/"}
	if got := stub.Queries()[0].IncludeDomains; !slices.Equal(got, wantInclude) {
		t.Fatalf("IncludeDomains = %v, want %v (path case preserved)", got, wantInclude)
	}

	if _, err := agg.Search(context.Background(), search.Request{
		Query:          "path case",
		Providers:      []string{"tavily"},
		IncludeDomains: provider.StringList{"example.com/api/Path"},
	}); err != nil {
		t.Fatalf("third Search() error = %v", err)
	}
	if stub.Calls() != 2 {
		t.Fatalf("provider calls = %d, want 2 (case-sensitive path must not hit cache)", stub.Calls())
	}
	if got := stub.Queries()[1].IncludeDomains; !slices.Equal(got, []string{"example.com/api/Path"}) {
		t.Fatalf("IncludeDomains = %v, want [example.com/api/Path]", got)
	}
}

func TestSearchCacheKeyNormalizesRequestFields(t *testing.T) {
	t.Parallel()

	t.Run("case, whitespace, duplicate and order normalization", func(t *testing.T) {
		t.Parallel()
		var calls atomic.Int32
		stub := &stubProvider{name: "tavily", fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
			calls.Add(1)
			return provider.SearchOutput{Results: []provider.SearchResult{fullResult("https://norm.test/a", "Norm")}}, nil
		}}
		agg := search.NewAggregator([]provider.SearchProvider{stub}, search.Options{
			Timeout:       time.Second,
			CacheTTL:      time.Minute,
			CacheCapacity: 16,
		})
		first, err := agg.Search(context.Background(), search.Request{
			Query:          "cache normalize",
			Providers:      []string{"tavily"},
			IncludeDomains: provider.StringList{"Example.COM", "docs.test", "example.com", " "},
			ExcludeDomains: provider.StringList{"Spam.Test", "spam.test"},
			FromDate:       " 2025-01-01 ",
			ToDate:         "2025-12-31 ",
			TimeRange:      " Week ",
			Country:        "us",
			SearchDepth:    "ADVANCED",
		})
		if err != nil {
			t.Fatalf("first Search() error = %v", err)
		}
		second, err := agg.Search(context.Background(), search.Request{
			Query:          "cache normalize",
			Providers:      []string{" TAVILY "},
			IncludeDomains: provider.StringList{"DOCS.TEST", " example.com "},
			ExcludeDomains: provider.StringList{"SPAM.TEST"},
			FromDate:       "2025-01-01",
			ToDate:         "2025-12-31",
			TimeRange:      "week",
			Country:        "US",
			SearchDepth:    "advanced",
		})
		if err != nil {
			t.Fatalf("second Search() error = %v", err)
		}
		if calls.Load() != 1 {
			t.Fatalf("provider calls = %d, want 1 cache hit", calls.Load())
		}
		if first.ProviderUsed != second.ProviderUsed {
			t.Fatalf("ProviderUsed first=%q second=%q", first.ProviderUsed, second.ProviderUsed)
		}
		q := stub.Queries()[0]
		if !slices.Equal(q.IncludeDomains, []string{"docs.test", "example.com"}) ||
			!slices.Equal(q.ExcludeDomains, []string{"spam.test"}) {
			t.Fatalf("domains = include:%v exclude:%v, want canonicalized", q.IncludeDomains, q.ExcludeDomains)
		}
		if q.FromDate != "2025-01-01" || q.ToDate != "2025-12-31" || q.TimeRange != "week" ||
			q.Country != "US" || q.SearchDepth != "advanced" {
			t.Fatalf("query fields = %+v, want normalized values", q)
		}
	})

	t.Run("resolved intent and strategy share cache key", func(t *testing.T) {
		t.Parallel()
		var calls atomic.Int32
		stub := &stubProvider{name: "tavily", fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
			calls.Add(1)
			return provider.SearchOutput{Results: []provider.SearchResult{fullResult("https://resolve.test/a", "Resolved")}}, nil
		}}
		agg := search.NewAggregator([]provider.SearchProvider{stub}, search.Options{
			Timeout:       time.Second,
			CacheTTL:      time.Minute,
			CacheCapacity: 16,
		})
		if _, err := agg.Search(context.Background(), search.Request{Query: "React vs Vue"}); err != nil {
			t.Fatalf("first Search() error = %v", err)
		}
		if _, err := agg.Search(context.Background(), search.Request{
			Query:    "React vs Vue",
			Intent:   "comparison",
			Strategy: "verify",
		}); err != nil {
			t.Fatalf("second Search() error = %v", err)
		}
		if calls.Load() != 1 {
			t.Fatalf("provider calls = %d, want 1 cache hit across resolved intent/strategy", calls.Load())
		}
	})

	t.Run("equivalent answer suppression shares cache key", func(t *testing.T) {
		t.Parallel()
		var calls atomic.Int32
		stub := &stubProvider{name: "tavily", fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
			calls.Add(1)
			return provider.SearchOutput{
				Results: []provider.SearchResult{fullResult("https://answer.test/a", "Answer")},
				Answer:  "provider answer",
			}, nil
		}}
		agg := search.NewAggregator([]provider.SearchProvider{stub}, search.Options{
			Timeout:       time.Second,
			CacheTTL:      time.Minute,
			CacheCapacity: 16,
		})
		first, err := agg.Search(context.Background(), search.Request{
			Query:          "answer cache",
			ResponseFormat: "concise",
		})
		if err != nil {
			t.Fatalf("first Search() error = %v", err)
		}
		second, err := agg.Search(context.Background(), search.Request{
			Query:          "answer cache",
			ResponseFormat: "json",
			IncludeAnswer:  new(false),
		})
		if err != nil {
			t.Fatalf("second Search() error = %v", err)
		}
		if calls.Load() != 1 {
			t.Fatalf("provider calls = %d, want 1 cache hit for equivalent answer suppression", calls.Load())
		}
		if first.Answer != "" || second.Answer != "" {
			t.Fatalf("answers = %q/%q, want suppressed", first.Answer, second.Answer)
		}
		if q := stub.Queries()[0]; q.IncludeAnswer {
			t.Fatalf("query IncludeAnswer = %v, want false", q.IncludeAnswer)
		}
	})
}

type searchLogCapture struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (c *searchLogCapture) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.Write(p)
}

func (c *searchLogCapture) String() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.String()
}

func newSearchLogCapture() (*slog.Logger, *searchLogCapture) {
	capture := &searchLogCapture{}
	return slog.New(slog.NewJSONHandler(capture, &slog.HandlerOptions{Level: slog.LevelDebug})), capture
}

func searchLogRecords(t *testing.T, capture *searchLogCapture) []map[string]any {
	t.Helper()
	raw := capture.String()
	records := make([]map[string]any, 0)
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("unmarshal log line %q: %v", line, err)
		}
		records = append(records, rec)
	}
	return records
}

func requireSearchLogRecord(t *testing.T, records []map[string]any, msg string) map[string]any {
	t.Helper()
	for _, rec := range records {
		if rec["msg"] == msg {
			return rec
		}
	}
	t.Fatalf("log record %q not found in %v", msg, records)
	return nil
}

func searchLogString(t *testing.T, rec map[string]any, key string) string {
	t.Helper()
	value, ok := rec[key]
	if !ok {
		t.Fatalf("log field %q missing from %v", key, rec)
	}
	text, ok := value.(string)
	if !ok {
		t.Fatalf("log field %q = %#v, want string", key, value)
	}
	return text
}

func searchLogNumber(t *testing.T, rec map[string]any, key string) float64 {
	t.Helper()
	value, ok := rec[key]
	if !ok {
		t.Fatalf("log field %q missing from %v", key, rec)
	}
	number, ok := value.(float64)
	if !ok {
		t.Fatalf("log field %q = %#v, want number", key, value)
	}
	return number
}

func searchLogBool(t *testing.T, rec map[string]any, key string) bool {
	t.Helper()
	value, ok := rec[key]
	if !ok {
		t.Fatalf("log field %q missing from %v", key, rec)
	}
	flag, ok := value.(bool)
	if !ok {
		t.Fatalf("log field %q = %#v, want bool", key, value)
	}
	return flag
}

func TestSearchProviderAttemptLogging(t *testing.T) {
	t.Parallel()

	t.Run("provider_failure_warns", func(t *testing.T) {
		t.Parallel()
		const query = "secret-query-token-xyz"
		stub := &stubProvider{name: "tavily", fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
			return provider.SearchOutput{}, &provider.HTTPError{
				Provider:   "tavily",
				Status:     http.StatusTooManyRequests,
				Body:       "slow down",
				Retryable:  true,
				RetryAfter: 15 * time.Second,
			}
		}}
		logger, logs := newSearchLogCapture()
		agg := search.NewAggregator([]provider.SearchProvider{stub}, search.Options{
			Timeout: time.Second,
			Logger:  logger,
		})
		ctx := reqid.With(context.Background(), "search-req-1")
		_, err := agg.Search(ctx, search.Request{Query: query, Provider: "tavily", ForceFresh: true})
		var allFailed *search.AllFailedError
		if !errors.As(err, &allFailed) {
			t.Fatalf("error = %v, want *AllFailedError", err)
		}
		rec := requireSearchLogRecord(t, searchLogRecords(t, logs), "search provider attempt failed")
		if got := searchLogString(t, rec, "level"); got != "WARN" {
			t.Errorf("level = %q, want WARN", got)
		}
		if got := searchLogString(t, rec, "provider"); got != "tavily" {
			t.Errorf("provider = %q, want tavily", got)
		}
		if got := searchLogString(t, rec, "error_code"); got != string(provider.ErrorCodeRateLimited) {
			t.Errorf("error_code = %q, want rate_limited", got)
		}
		if got := searchLogNumber(t, rec, "status_code"); got != http.StatusTooManyRequests {
			t.Errorf("status_code = %v, want 429", got)
		}
		if !searchLogBool(t, rec, "retryable") {
			t.Error("retryable = false, want true")
		}
		if got := searchLogNumber(t, rec, "latency_ms"); got < 0 {
			t.Errorf("latency_ms = %v, want >= 0", got)
		}
		if got := searchLogNumber(t, rec, "retry_after_seconds"); got != 15 {
			t.Errorf("retry_after_seconds = %v, want 15", got)
		}
		if got := searchLogString(t, rec, "error"); !strings.Contains(got, "HTTP 429 rate limit exceeded") {
			t.Errorf("error = %q, want rate limit message", got)
		}
		if got := searchLogString(t, rec, "request_id"); got != "search-req-1" {
			t.Errorf("request_id = %q, want search-req-1", got)
		}
		if raw := logs.String(); strings.Contains(raw, query) {
			t.Errorf("search logs leaked query %q: %s", query, raw)
		}
	})

	t.Run("no_results_debugs", func(t *testing.T) {
		t.Parallel()
		const query = "secret-no-results-query"
		stub := &stubProvider{name: "tavily", fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
			return provider.SearchOutput{Results: []provider.SearchResult{}}, nil
		}}
		logger, logs := newSearchLogCapture()
		agg := search.NewAggregator([]provider.SearchProvider{stub}, search.Options{
			Timeout: time.Second,
			Logger:  logger,
		})
		ctx := reqid.With(context.Background(), "search-req-2")
		_, err := agg.Search(ctx, search.Request{Query: query, Provider: "tavily", ForceFresh: true})
		var allFailed *search.AllFailedError
		if !errors.As(err, &allFailed) {
			t.Fatalf("error = %v, want *AllFailedError", err)
		}
		rec := requireSearchLogRecord(t, searchLogRecords(t, logs), "search provider attempt failed")
		if got := searchLogString(t, rec, "level"); got != "DEBUG" {
			t.Errorf("level = %q, want DEBUG", got)
		}
		if got := searchLogString(t, rec, "error_code"); got != "no_results" {
			t.Errorf("error_code = %q, want no_results", got)
		}
		if got := searchLogString(t, rec, "error"); got != "provider returned no results" {
			t.Errorf("error = %q, want provider returned no results", got)
		}
		if got := searchLogString(t, rec, "request_id"); got != "search-req-2" {
			t.Errorf("request_id = %q, want search-req-2", got)
		}
		if raw := logs.String(); strings.Contains(raw, query) {
			t.Errorf("search logs leaked query %q: %s", query, raw)
		}
	})
}

func TestSearchConfiguredPredicateFiltersProviders(t *testing.T) {
	t.Parallel()

	t.Run("all unconfigured returns ErrNoProviders", func(t *testing.T) {
		t.Parallel()
		alpha := &stubProvider{name: "alpha"}
		beta := &stubProvider{name: "beta"}
		agg := search.NewAggregator([]provider.SearchProvider{alpha, beta}, search.Options{Timeout: time.Second})
		agg.SetConfigured(func(string) bool { return false })
		ctx := context.Background()
		if resp, err := agg.Search(ctx, search.Request{Query: "population of Tokyo"}); resp != nil || !errors.Is(err, search.ErrNoProviders) {
			t.Fatalf("Search() = %+v, %v; want ErrNoProviders", resp, err)
		}
		if exp, err := agg.Explain(ctx, search.Request{Query: "population of Tokyo"}); exp != nil || !errors.Is(err, search.ErrNoProviders) {
			t.Fatalf("Explain() = %+v, %v; want ErrNoProviders", exp, err)
		}
		if resp, err := agg.Search(ctx, search.Request{Query: "population of Tokyo", Strategy: "max"}); resp != nil || !errors.Is(err, search.ErrNoProviders) {
			t.Fatalf("max Search() = %+v, %v; want ErrNoProviders", resp, err)
		}
		if alpha.Calls() != 0 || beta.Calls() != 0 {
			t.Fatalf("calls alpha=%d beta=%d, want 0", alpha.Calls(), beta.Calls())
		}
	})

	t.Run("only configured providers participate in routing and explanation", func(t *testing.T) {
		t.Parallel()
		var enabled sync.Map
		enabled.Store("alpha", true)
		tracker := health.NewTracker()
		alpha := &stubProvider{name: "alpha"}
		beta := &stubProvider{name: "beta", fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
			return provider.SearchOutput{}, errors.New("unconfigured beta must not be called")
		}}
		agg := search.NewAggregator([]provider.SearchProvider{alpha, beta}, search.Options{
			Timeout: time.Second,
			Health:  tracker,
		})
		agg.SetConfigured(func(name string) bool {
			v, ok := enabled.Load(name)
			return ok && v.(bool)
		})
		ctx := context.Background()

		resp, err := agg.Search(ctx, search.Request{Query: "population of Tokyo"})
		if err != nil {
			t.Fatalf("Search() error = %v", err)
		}
		if resp.ProviderUsed != "alpha" {
			t.Fatalf("ProviderUsed = %q, want alpha", resp.ProviderUsed)
		}
		if alpha.Calls() != 1 || beta.Calls() != 0 {
			t.Fatalf("calls alpha=%d beta=%d, want alpha=1 beta=0", alpha.Calls(), beta.Calls())
		}

		exp, err := agg.Explain(ctx, search.Request{Query: "population of Tokyo"})
		if err != nil {
			t.Fatalf("Explain() error = %v", err)
		}
		if exp.Provider != "alpha" {
			t.Fatalf("Explain Provider = %q, want alpha", exp.Provider)
		}
		if !slices.Equal(exp.FallbackChain, []string{"alpha"}) {
			t.Fatalf("FallbackChain = %v, want [alpha]", exp.FallbackChain)
		}
		if slices.Contains(exp.BlendProviders, "beta") {
			t.Fatalf("BlendProviders = %v, want no unconfigured beta", exp.BlendProviders)
		}
		if len(exp.Providers) != 1 || exp.Providers[0].Name != "alpha" || !exp.Providers[0].Eligible {
			t.Fatalf("Providers = %+v, want only eligible alpha", exp.Providers)
		}

		maxResp, err := agg.Search(ctx, search.Request{Query: "population of Tokyo", Strategy: "max"})
		if err != nil {
			t.Fatalf("max Search() error = %v", err)
		}
		if maxResp.ProviderUsed != "max(alpha)" {
			t.Fatalf("max ProviderUsed = %q, want max(alpha)", maxResp.ProviderUsed)
		}
		if alpha.Calls() != 2 || beta.Calls() != 0 {
			t.Fatalf("calls after max alpha=%d beta=%d, want alpha=2 beta=0", alpha.Calls(), beta.Calls())
		}
		if _, ok := tracker.Snapshot()["beta"]; ok {
			t.Fatalf("health tracker recorded unconfigured beta: %+v", tracker.Snapshot())
		}
		if details := tracker.Details("beta"); details.TotalRequests != 0 || details.ErrorCount != 0 || details.LastError != "" {
			t.Fatalf("beta health details = %+v, want zero", details)
		}
	})

	t.Run("configured provider with disabled keys is still called", func(t *testing.T) {
		t.Parallel()
		alpha := &stubProvider{name: "alpha", fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
			return provider.SearchOutput{}, fmt.Errorf("alpha: %w", provider.ErrNoKeys)
		}}
		agg := search.NewAggregator([]provider.SearchProvider{alpha}, search.Options{Timeout: time.Second})
		agg.SetConfigured(func(string) bool { return true })
		resp, err := agg.Search(context.Background(), search.Request{Query: "q"})
		if resp != nil {
			t.Fatalf("Search() resp = %+v, want nil", resp)
		}
		var allFailed *search.AllFailedError
		if !errors.As(err, &allFailed) || len(allFailed.Errors) != 1 ||
			allFailed.Errors[0].Provider != "alpha" ||
			allFailed.Errors[0].Code != provider.ErrorCodeNotConfigured {
			t.Fatalf("Search() error = %v, want AllFailedError alpha not_configured", err)
		}
		if alpha.Calls() != 1 {
			t.Fatalf("alpha calls = %d, want 1", alpha.Calls())
		}
	})
}

func TestSearchExplicitProvidersSkipsUnconfigured(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	newAgg := func(t *testing.T, enabled map[string]bool) (*search.Aggregator, *stubProvider, *stubProvider) {
		t.Helper()
		alpha := &stubProvider{name: "alpha"}
		beta := &stubProvider{name: "beta"}
		agg := search.NewAggregator([]provider.SearchProvider{alpha, beta}, search.Options{Timeout: time.Second})
		agg.SetConfigured(func(name string) bool { return enabled[name] })
		return agg, alpha, beta
	}

	t.Run("plural list rejects unconfigured entry before calling any provider", func(t *testing.T) {
		t.Parallel()
		agg, alpha, beta := newAgg(t, map[string]bool{"alpha": true})
		for _, req := range []search.Request{
			{Query: "q", Providers: []string{"alpha", "beta"}},
			{Query: "q", Strategy: "max", Providers: []string{"alpha", "beta"}},
		} {
			_, err := agg.Search(ctx, req)
			var unknown *search.UnknownProviderError
			if !errors.As(err, &unknown) || unknown.Name != "beta" {
				t.Fatalf("Search(%+v) error = %v, want UnknownProviderError beta", req, err)
			}
		}
		_, err := agg.Explain(ctx, search.Request{Query: "q", Providers: []string{"alpha", "beta"}})
		var unknown *search.UnknownProviderError
		if !errors.As(err, &unknown) || unknown.Name != "beta" {
			t.Fatalf("Explain() error = %v, want UnknownProviderError beta", err)
		}
		if alpha.Calls() != 0 || beta.Calls() != 0 {
			t.Fatalf("calls alpha=%d beta=%d, want 0", alpha.Calls(), beta.Calls())
		}
	})

	t.Run("configured filter only works", func(t *testing.T) {
		t.Parallel()
		agg, alpha, beta := newAgg(t, map[string]bool{"alpha": true})
		resp, err := agg.Search(ctx, search.Request{Query: "q", Providers: []string{" ALPHA "}})
		if err != nil {
			t.Fatalf("Search() error = %v", err)
		}
		if resp.ProviderUsed != "blended(alpha)" {
			t.Fatalf("ProviderUsed = %q, want blended(alpha)", resp.ProviderUsed)
		}
		if alpha.Calls() != 1 || beta.Calls() != 0 {
			t.Fatalf("calls alpha=%d beta=%d, want alpha=1 beta=0", alpha.Calls(), beta.Calls())
		}
	})

	t.Run("unconfigured singular and plural selections error while another is configured", func(t *testing.T) {
		t.Parallel()
		agg, alpha, beta := newAgg(t, map[string]bool{"beta": true})
		for _, req := range []search.Request{
			{Query: "q", Provider: "alpha"},
			{Query: "q", Strategy: "max", Provider: "alpha"},
			{Query: "q", Providers: []string{"alpha"}},
			{Query: "q", Strategy: "max", Providers: []string{"alpha"}},
		} {
			_, err := agg.Search(ctx, req)
			var unknown *search.UnknownProviderError
			if !errors.As(err, &unknown) || unknown.Name != "alpha" {
				t.Fatalf("Search(%+v) error = %v, want UnknownProviderError alpha", req, err)
			}
		}
		_, err := agg.Explain(ctx, search.Request{Query: "q", Provider: "alpha"})
		var unknown *search.UnknownProviderError
		if !errors.As(err, &unknown) || unknown.Name != "alpha" {
			t.Fatalf("Explain() error = %v, want UnknownProviderError alpha", err)
		}
		if alpha.Calls() != 0 || beta.Calls() != 0 {
			t.Fatalf("calls alpha=%d beta=%d, want 0", alpha.Calls(), beta.Calls())
		}
	})

	t.Run("configured singular works when sibling is unconfigured", func(t *testing.T) {
		t.Parallel()
		agg, alpha, beta := newAgg(t, map[string]bool{"beta": true})
		resp, err := agg.Search(ctx, search.Request{Query: "q", Provider: "beta"})
		if err != nil {
			t.Fatalf("Search() error = %v", err)
		}
		if resp.ProviderUsed != "beta" {
			t.Fatalf("ProviderUsed = %q, want beta", resp.ProviderUsed)
		}
		if alpha.Calls() != 0 || beta.Calls() != 1 {
			t.Fatalf("calls alpha=%d beta=%d, want alpha=0 beta=1", alpha.Calls(), beta.Calls())
		}
	})
}

func TestFilterCitationsByDomainsAndRemapAnswer(t *testing.T) {
	t.Parallel()
	citations := []provider.Citation{
		{URL: "https://go.dev/ref"},
		{URL: "https://uradical.io/post"},
		{URL: "https://blog.go.dev/release"},
		{URL: "https://uradical.io/other"},
	}
	kept, remap := search.FilterCitationsByDomains(citations, []string{"go.dev"}, nil)
	if len(kept) != 2 || kept[0].URL != "https://go.dev/ref" || kept[1].URL != "https://blog.go.dev/release" {
		t.Fatalf("kept citations = %+v, want go.dev and subdomain", kept)
	}
	if remap[1] != 1 || remap[3] != 2 || len(remap) != 2 {
		t.Fatalf("remap = %v, want {1:1, 3:2}", remap)
	}
	answer := "Go release [1][2][3] and multi [1, 2]."
	got := search.RemapAnswerCitations(answer, len(citations), remap)
	want := "Go release [1][2] and multi [1]."
	if got != want {
		t.Fatalf("remapped answer = %q, want %q", got, want)
	}

	excluded, _ := search.FilterCitationsByDomains(citations, nil, []string{"uradical.io"})
	if len(excluded) != 2 || excluded[0].URL != "https://go.dev/ref" || excluded[1].URL != "https://blog.go.dev/release" {
		t.Fatalf("excluded citations = %+v, want go.dev entries only", excluded)
	}
}

func TestSearchFiltersAnswerCitationsAndRemapsMarkers(t *testing.T) {
	t.Parallel()
	exa := &stubProvider{name: "exa", fn: func(context.Context, provider.SearchQuery) (provider.SearchOutput, error) {
		return provider.SearchOutput{
			Results: []provider.SearchResult{
				{URL: "https://go.dev/ref", Title: "Go", Snippet: fullQualitySnippet},
				{URL: "https://other.test/page", Title: "Other", Snippet: fullQualitySnippet},
			},
			Answer: "Go 1.27 is supported [1][2][3].",
			Citations: []provider.Citation{
				{URL: "https://go.dev/ref", Title: "Go"},
				{URL: "https://other.test/page", Title: "Other"},
				{URL: "https://go.dev/blog/release", Title: "Blog"},
			},
		}, nil
	}}
	agg := search.NewAggregator([]provider.SearchProvider{exa}, search.Options{
		Timeout:  time.Second,
		Priority: []string{"exa"},
	})
	resp, err := agg.Search(context.Background(), search.Request{
		Query:          "go release",
		IncludeDomains: provider.StringList{"go.dev"},
	})
	if err != nil {
		t.Fatalf("Search() error = %v", err)
	}
	if len(resp.Citations) != 2 || resp.Citations[0].URL != "https://go.dev/ref" || resp.Citations[1].URL != "https://go.dev/blog/release" {
		t.Fatalf("citations = %+v, want filtered go.dev citations", resp.Citations)
	}
	if resp.Answer != "Go 1.27 is supported [1][2]." {
		t.Fatalf("answer = %q, want remapped citation markers", resp.Answer)
	}
}

package eval_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"math"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jveko/trellis/internal/eval"
	"github.com/jveko/trellis/internal/provider"
)

func assertNear(t *testing.T, name string, got, want, eps float64) {
	t.Helper()
	if math.IsNaN(got) || math.IsNaN(want) || math.Abs(got-want) > eps {
		t.Fatalf("%s = %.12f, want %.12f (eps %.1e)", name, got, want, eps)
	}
}

func ranked(urls ...string) []provider.SearchResult {
	items := make([]provider.SearchResult, len(urls))
	for i, url := range urls {
		items[i] = provider.SearchResult{URL: url, Title: url, Snippet: "snippet"}
	}
	return items
}

func TestNDCG(t *testing.T) {
	t.Parallel()
	invLog2_3 := 1 / math.Log2(3)

	cases := []struct {
		name   string
		ranked []provider.SearchResult
		gold   []eval.GoldURL
		k      int
		want   float64
	}{
		{
			name:   "no gold returns zero",
			ranked: ranked("https://a.test/1"),
			k:      10,
			want:   0,
		},
		{
			name:   "k zero returns zero",
			ranked: ranked("https://a.test/1"),
			gold:   []eval.GoldURL{{URL: "https://a.test/1", Grade: 1}},
			k:      0,
			want:   0,
		},
		{
			name:   "grade zero gold is not positive",
			ranked: ranked("https://a.test/1"),
			gold:   []eval.GoldURL{{URL: "https://a.test/1", Grade: 0}},
			k:      10,
			want:   0,
		},
		{
			name:   "perfect single result",
			ranked: ranked("https://a.test/1"),
			gold:   []eval.GoldURL{{URL: "https://a.test/1", Grade: 1}},
			k:      10,
			want:   1,
		},
		{
			name:   "graded reversed worked example",
			ranked: ranked("https://b.test/2", "https://a.test/1"),
			gold:   []eval.GoldURL{{URL: "https://a.test/1", Grade: 2}, {URL: "https://b.test/2", Grade: 1}},
			k:      10,
			// DCG = 1/1 + 3/log2(3); IDCG = 3/1 + 1/log2(3).
			want: (1 + 3/math.Log2(3)) / (3 + invLog2_3),
		},
		{
			name:   "k cutoff truncates ideal and ranked",
			ranked: ranked("https://b.test/2", "https://a.test/1"),
			gold:   []eval.GoldURL{{URL: "https://a.test/1", Grade: 2}, {URL: "https://b.test/2", Grade: 1}},
			k:      1,
			// Ranked cutoff keeps b grade1 (gain1); ideal keeps a grade2 (gain3).
			want: 1.0 / 3.0,
		},
		{
			name: "duplicate ranked url contributes only at first occurrence",
			ranked: ranked(
				"https://a.test/x",
				"https://A.test/x/?utm_source=dup",
				"https://b.test/y",
			),
			gold: []eval.GoldURL{{URL: "https://a.test/x", Grade: 1}, {URL: "https://b.test/y", Grade: 1}},
			k:    10,
			// DCG = 1 (a rank0) + 0 (dup rank1) + 1/log2(4) (b rank2).
			// IDCG = 1 + 1/log2(3).
			want: (1 + 0.5) / (1 + invLog2_3),
		},
		{
			name:   "url normalization matches gold",
			ranked: ranked("https://EXAMPLE.test/path/?utm_source=x"),
			gold:   []eval.GoldURL{{URL: "https://example.test/path", Grade: 1}},
			k:      10,
			want:   1,
		},
		{
			name:   "later match excluded by k",
			ranked: ranked("https://irrelevant.test/x", "https://a.test/1"),
			gold:   []eval.GoldURL{{URL: "https://a.test/1", Grade: 1}},
			k:      1,
			want:   0,
		},
		{
			name:   "rank discount at second position",
			ranked: ranked("https://irrelevant.test/x", "https://a.test/1"),
			gold:   []eval.GoldURL{{URL: "https://a.test/1", Grade: 1}},
			k:      2,
			want:   invLog2_3,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := eval.NDCG(tc.ranked, tc.gold, tc.k)
			assertNear(t, "NDCG", got, tc.want, 1e-12)
		})
	}
}

func TestMRR(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		ranked []provider.SearchResult
		gold   []eval.GoldURL
		want   float64
	}{
		{name: "no gold", ranked: ranked("https://a.test/1"), want: 0},
		{name: "no match", ranked: ranked("https://x.test/1"), gold: []eval.GoldURL{{URL: "https://a.test/1", Grade: 1}}, want: 0},
		{name: "rank zero", ranked: ranked("https://a.test/1"), gold: []eval.GoldURL{{URL: "https://a.test/1", Grade: 1}}, want: 1},
		{name: "rank one", ranked: ranked("https://x.test/1", "https://a.test/1"), gold: []eval.GoldURL{{URL: "https://a.test/1", Grade: 2}}, want: 0.5},
		{name: "rank two", ranked: ranked("https://x.test/1", "https://y.test/1", "https://a.test/1"), gold: []eval.GoldURL{{URL: "https://a.test/1", Grade: 1}}, want: 1.0 / 3.0},
		{name: "grade zero not relevant", ranked: ranked("https://a.test/1"), gold: []eval.GoldURL{{URL: "https://a.test/1", Grade: 0}}, want: 0},
		{name: "normalized url match", ranked: ranked("https://x.test/1", "https://A.test/1/?utm_source=x"), gold: []eval.GoldURL{{URL: "https://a.test/1", Grade: 1}}, want: 0.5},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assertNear(t, "MRR", eval.MRR(tc.ranked, tc.gold), tc.want, 1e-12)
		})
	}
}

func TestRecallAtK(t *testing.T) {
	t.Parallel()
	gold := []eval.GoldURL{{URL: "https://a.test/1", Grade: 1}, {URL: "https://b.test/2", Grade: 2}}
	cases := []struct {
		name   string
		ranked []provider.SearchResult
		gold   []eval.GoldURL
		k      int
		want   float64
	}{
		{name: "no relevant gold", ranked: ranked("https://a.test/1"), gold: []eval.GoldURL{{URL: "https://a.test/1", Grade: 0}}, k: 10, want: 0},
		{name: "k zero", ranked: ranked("https://a.test/1"), gold: gold, k: 0, want: 0},
		{name: "both found", ranked: ranked("https://a.test/1", "https://b.test/2"), gold: gold, k: 10, want: 1},
		{name: "half found", ranked: ranked("https://a.test/1", "https://x.test/1"), gold: gold, k: 10, want: 0.5},
		{name: "k cutoff", ranked: ranked("https://a.test/1", "https://b.test/2"), gold: gold, k: 1, want: 0.5},
		{name: "duplicate ranked does not count twice", ranked: ranked("https://a.test/1", "https://a.test/1?utm_source=x"), gold: gold, k: 10, want: 0.5},
		{name: "normalized url found", ranked: ranked("https://A.test/1/?utm_source=x"), gold: gold, k: 10, want: 0.5},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assertNear(t, "RecallAtK", eval.RecallAtK(tc.ranked, tc.gold, tc.k), tc.want, 1e-12)
		})
	}
}

func TestDuplicateRate(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		items []provider.SearchResult
		want  float64
	}{
		{name: "empty", items: nil, want: 0},
		{name: "unique urls", items: ranked("https://a.test/1", "https://b.test/2"), want: 0},
		{name: "normalized duplicate quarter", items: ranked("https://a.test/1", "https://a.test/1?utm_source=x", "https://b.test/2", "https://c.test/3"), want: 0.25},
		{name: "all duplicate half", items: ranked("https://a.test/1", "https://A.test/1/"), want: 0.5},
		{name: "no url items distinct", items: []provider.SearchResult{{Title: "a"}, {Title: "b"}}, want: 0},
		{name: "url and no url unique", items: []provider.SearchResult{{URL: "https://a.test/1"}, {Title: "b"}}, want: 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assertNear(t, "DuplicateRate", eval.DuplicateRate(tc.items), tc.want, 1e-12)
		})
	}
}

func TestPercentile(t *testing.T) {
	t.Parallel()
	values := []float64{4, 1, 3, 2}
	cases := []struct {
		name string
		p    float64
		want float64
	}{
		{name: "p zero gives minimum", p: 0, want: 1},
		{name: "p 25 nearest rank 1", p: 25, want: 1},
		{name: "p 26 nearest rank 2", p: 26, want: 2},
		{name: "p 50 nearest rank 2", p: 50, want: 2},
		{name: "p 75 nearest rank 3", p: 75, want: 3},
		{name: "p 95 nearest rank 4", p: 95, want: 4},
		{name: "p 100 gives maximum", p: 100, want: 4},
		{name: "negative p clamps to zero", p: -10, want: 1},
		{name: "over 100 clamps to maximum", p: 250, want: 4},
		{name: "nan clamps to zero", p: math.NaN(), want: 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assertNear(t, "Percentile", eval.Percentile(values, tc.p), tc.want, 1e-12)
		})
	}
	if eval.Percentile(nil, 50) != 0 {
		t.Fatalf("Percentile(nil) = %v, want 0", eval.Percentile(nil, 50))
	}
	assertNear(t, "single", eval.Percentile([]float64{42}, 95), 42, 1e-12)
	original := []float64{4, 1, 3, 2}
	_ = eval.Percentile(original, 50)
	for i, want := range []float64{4, 1, 3, 2} {
		if original[i] != want {
			t.Fatalf("Percentile mutated input: %v", original)
		}
	}
}

func TestNormalizeAnswerAndCorrectness(t *testing.T) {
	t.Parallel()
	normalizeCases := []struct {
		input string
		want  string
	}{
		{input: "", want: ""},
		{input: "  Hello,   WORLD!!  ", want: "hello world"},
		{input: "Café-Time_42!", want: "café time 42"},
		{input: "a---b", want: "a b"},
		{input: "???", want: ""},
	}
	for _, tc := range normalizeCases {
		if got := eval.NormalizeAnswer(tc.input); got != tc.want {
			t.Fatalf("NormalizeAnswer(%q) = %q, want %q", tc.input, got, tc.want)
		}
	}

	correctCases := []struct {
		name         string
		answer, gold string
		want         bool
	}{
		{name: "case and punctuation", answer: "The Answer!", gold: "the answer", want: true},
		{name: "whitespace collapse", answer: "  Paris,   France ", gold: "paris france", want: true},
		{name: "extra words not exact", answer: "The answer is Paris.", gold: "Paris", want: false},
		{name: "empty answer", answer: "   ", gold: "Paris", want: false},
		{name: "empty gold", answer: "Paris", gold: "", want: false},
		{name: "punctuation-only gold", answer: "Paris", gold: "???", want: false},
	}
	for _, tc := range correctCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := eval.AnswerCorrect(tc.answer, tc.gold); got != tc.want {
				t.Fatalf("AnswerCorrect(%q, %q) = %v, want %v", tc.answer, tc.gold, got, tc.want)
			}
		})
	}

	substringCases := []struct {
		name         string
		answer, gold string
		want         bool
	}{
		{name: "answer contains gold", answer: "The answer is Paris.", gold: "Paris", want: true},
		{name: "gold contains answer", answer: "Paris", gold: "The answer is Paris.", want: true},
		{name: "exact match", answer: "Paris", gold: "paris", want: true},
		{name: "different", answer: "Berlin", gold: "Paris", want: false},
		{name: "empty answer", answer: "???", gold: "Paris", want: false},
		{name: "empty gold", answer: "Paris", gold: "", want: false},
	}
	for _, tc := range substringCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := eval.AnswerSubstringCorrect(tc.answer, tc.gold); got != tc.want {
				t.Fatalf("AnswerSubstringCorrect(%q, %q) = %v, want %v", tc.answer, tc.gold, got, tc.want)
			}
		})
	}
}

func TestLoadCases(t *testing.T) {
	t.Parallel()
	input := strings.Join([]string{
		`{"id":"c1","query":"q1"}`,
		`{"id":"c2","query":"q2","stratum":"fresh","gold_urls":[{"url":"https://a.test/1"},{"url":"https://b.test/2","grade":0},{"url":"https://c.test/3","grade":9},{"url":"https://d.test/4","grade":-2}],"gold_answer":"answer","freshness_class":"fast","max_results":5}`,
		``,
		`{"id":"c3","query":"q3","max_results":0}`,
		`{"id":"c4","query":"q4","max_results":99}`,
		`{"id":"c5","query":"q5","max_results":-3}`,
	}, "\n")
	cases, err := eval.LoadCases(strings.NewReader(input))
	if err != nil {
		t.Fatalf("LoadCases() error = %v", err)
	}
	if len(cases) != 5 {
		t.Fatalf("cases = %d, want 5", len(cases))
	}
	if cases[0].ID != "c1" || cases[0].Query != "q1" || cases[0].MaxResults != 10 || cases[0].MaxResultsExplicit() {
		t.Fatalf("case[0] = %+v, want defaults with max 10 explicit false", cases[0])
	}
	if len(cases[0].GoldURLs) != 0 {
		t.Fatalf("case[0] gold urls = %+v, want none", cases[0].GoldURLs)
	}
	c2 := cases[1]
	if c2.ID != "c2" || c2.Stratum != "fresh" || c2.GoldAnswer != "answer" ||
		c2.FreshnessClass != "fast" || c2.MaxResults != 5 || !c2.MaxResultsExplicit() {
		t.Fatalf("case[1] = %+v", c2)
	}
	wantGrades := []int{1, 0, 3, 0}
	if len(c2.GoldURLs) != len(wantGrades) {
		t.Fatalf("case[1] gold urls = %+v, want 4", c2.GoldURLs)
	}
	for i, grade := range wantGrades {
		if c2.GoldURLs[i].Grade != grade {
			t.Fatalf("gold_urls[%d].Grade = %d, want %d", i, c2.GoldURLs[i].Grade, grade)
		}
	}
	for i, want := range []int{1, 20, 1} {
		c := cases[i+2]
		if c.MaxResults != want || !c.MaxResultsExplicit() {
			t.Fatalf("case[%d] max_results=%d explicit=%v, want %d true", i+2, c.MaxResults, c.MaxResultsExplicit(), want)
		}
	}

	errorCases := []struct {
		name     string
		input    string
		wantPart string
	}{
		{name: "empty input", input: "", wantPart: ""},
		{name: "blank lines", input: "\n  \n\t\n", wantPart: ""},
		{name: "missing id", input: `{"query":"q"}`, wantPart: "id is required"},
		{name: "blank id", input: `{"id":"  ","query":"q"}`, wantPart: "id is required"},
		{name: "missing query", input: `{"id":"c1","query":"  "}`, wantPart: "query is required"},
		{name: "duplicate id", input: "{\"id\":\"c1\",\"query\":\"q\"}\n{\"id\":\"c1\",\"query\":\"q2\"}", wantPart: "duplicate id"},
		{name: "empty gold url", input: `{"id":"c1","query":"q","gold_urls":[{"url":"  "}]}`, wantPart: "url is required"},
		{name: "malformed json", input: `{"id":`, wantPart: "case line 1"},
		{name: "malformed second line", input: "{\"id\":\"c1\",\"query\":\"q\"}\n{", wantPart: "case line 2"},
	}
	for _, tc := range errorCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := eval.LoadCases(strings.NewReader(tc.input))
			if err == nil {
				t.Fatal("LoadCases() error = nil, want error")
			}
			if tc.wantPart == "" {
				if !errors.Is(err, eval.ErrNoCases) {
					t.Fatalf("error = %v, want ErrNoCases", err)
				}
				return
			}
			if !strings.Contains(err.Error(), tc.wantPart) {
				t.Fatalf("error = %v, want substring %q", err, tc.wantPart)
			}
		})
	}

	t.Run("reader error wraps read failure", func(t *testing.T) {
		t.Parallel()
		r := &errorAfterReader{data: "{\"id\":\"c1\",\"query\":\"q\"}\n", err: errors.New("read boom")}
		_, err := eval.LoadCases(r)
		if err == nil || !strings.Contains(err.Error(), "read cases") || !strings.Contains(err.Error(), "read boom") {
			t.Fatalf("error = %v, want wrapped read cases error", err)
		}
	})
}

type errorAfterReader struct {
	data string
	err  error
	done bool
}

func (r *errorAfterReader) Read(p []byte) (int, error) {
	if r.done {
		return 0, r.err
	}
	r.done = true
	n := copy(p, r.data)
	return n, nil
}

func TestLoadObservations(t *testing.T) {
	t.Parallel()
	input := strings.Join([]string{
		``,
		`{"case_id":"c1","provider":" Alpha ","items":[{"url":"https://a.test/1","title":"A"}],"answer":"ans","latency_ms":12.5,"timestamp":"2025-01-02T03:04:05Z","provider_used":"tavily"}`,
		`{"case_id":"c2","provider":"trellis_routed","items":[],"latency_ms":5,"timestamp":"2025-01-02T03:04:05Z","provider_used":"exa"}`,
	}, "\n")
	observations, err := eval.LoadObservations(strings.NewReader(input))
	if err != nil {
		t.Fatalf("LoadObservations() error = %v", err)
	}
	if len(observations) != 2 {
		t.Fatalf("observations = %d, want 2", len(observations))
	}
	first := observations[0]
	if first.CaseID != "c1" || first.Provider != "alpha" || first.Answer != "ans" ||
		first.LatencyMS != 12.5 || first.ProviderUsed != "tavily" || len(first.Items) != 1 ||
		first.Items[0].URL != "https://a.test/1" {
		t.Fatalf("observation[0] = %+v", first)
	}
	wantTime := time.Date(2025, 1, 2, 3, 4, 5, 0, time.UTC)
	if !first.Timestamp.Equal(wantTime) {
		t.Fatalf("timestamp = %v, want %v", first.Timestamp, wantTime)
	}
	if observations[1].CaseID != "c2" || observations[1].Provider != "trellis_routed" || len(observations[1].Items) != 0 {
		t.Fatalf("observation[1] = %+v", observations[1])
	}

	empty, err := eval.LoadObservations(strings.NewReader(""))
	if err != nil || len(empty) != 0 {
		t.Fatalf("empty LoadObservations() = %+v, %v; want empty nil error", empty, err)
	}

	errorCases := []struct {
		name     string
		input    string
		wantPart string
	}{
		{name: "missing case id", input: `{"provider":"alpha"}`, wantPart: "case_id is required"},
		{name: "blank provider", input: `{"case_id":"c1","provider":"  "}`, wantPart: "provider is required"},
		{name: "duplicate after normalization", input: "{\"case_id\":\"c1\",\"provider\":\"alpha\"}\n{\"case_id\":\"c1\",\"provider\":\" ALPHA \"}", wantPart: "duplicate observation"},
		{name: "malformed second line", input: "{\"case_id\":\"c1\",\"provider\":\"alpha\"}\n{", wantPart: "observation line 2"},
	}
	for _, tc := range errorCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := eval.LoadObservations(strings.NewReader(tc.input))
			if err == nil || !strings.Contains(err.Error(), tc.wantPart) {
				t.Fatalf("error = %v, want substring %q", err, tc.wantPart)
			}
		})
	}
}

func TestWriteObservationsJSONLRoundtrip(t *testing.T) {
	t.Parallel()
	fixed := time.Date(2025, 1, 2, 3, 4, 5, 0, time.UTC)
	observations := []eval.Observation{
		{
			CaseID:    "c1",
			Provider:  "alpha",
			Items:     []provider.SearchResult{{URL: "https://a.test/1", Title: "A"}},
			Answer:    "ans",
			LatencyMS: 12.5,
			Timestamp: fixed,
		},
		{
			CaseID:       "c2",
			Provider:     "trellis_routed",
			Items:        nil,
			Error:        "boom",
			LatencyMS:    5,
			Timestamp:    fixed,
			ProviderUsed: "exa",
		},
	}
	var buf bytes.Buffer
	if err := eval.WriteObservationsJSONL(&buf, observations); err != nil {
		t.Fatalf("WriteObservationsJSONL() error = %v", err)
	}
	raw := buf.String()
	lines := strings.Split(strings.TrimSuffix(raw, "\n"), "\n")
	if len(lines) != 2 {
		t.Fatalf("lines = %d, want 2: %q", len(lines), raw)
	}
	if !strings.Contains(lines[1], `"items":[]`) || strings.Contains(lines[1], `"items":null`) {
		t.Fatalf("nil items line = %q, want empty array", lines[1])
	}
	var decoded map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &decoded); err != nil {
		t.Fatalf("line 0 is not JSON: %v", err)
	}
	loaded, err := eval.LoadObservations(strings.NewReader(raw))
	if err != nil {
		t.Fatalf("LoadObservations(roundtrip) error = %v", err)
	}
	if len(loaded) != 2 {
		t.Fatalf("loaded = %d, want 2", len(loaded))
	}
	if loaded[0].CaseID != "c1" || loaded[0].Provider != "alpha" || loaded[0].Answer != "ans" ||
		loaded[0].LatencyMS != 12.5 || !loaded[0].Timestamp.Equal(fixed) ||
		len(loaded[0].Items) != 1 || loaded[0].Items[0].URL != "https://a.test/1" ||
		loaded[0].Items[0].Title != "A" {
		t.Fatalf("loaded[0] = %+v", loaded[0])
	}
	if loaded[1].CaseID != "c2" || loaded[1].Provider != "trellis_routed" ||
		loaded[1].Error != "boom" || loaded[1].LatencyMS != 5 ||
		!loaded[1].Timestamp.Equal(fixed) || loaded[1].ProviderUsed != "exa" ||
		len(loaded[1].Items) != 0 {
		t.Fatalf("loaded[1] = %+v", loaded[1])
	}
}

func policyByNames(t *testing.T, report *eval.Report) map[string]eval.PolicyReport {
	t.Helper()
	out := make(map[string]eval.PolicyReport, len(report.Policies))
	for _, policy := range report.Policies {
		out[policy.Policy] = policy
	}
	return out
}

func TestComputeReportMultiProvider(t *testing.T) {
	t.Parallel()
	fixed := time.Date(2025, 1, 2, 3, 4, 5, 0, time.UTC)
	item := func(url string) provider.SearchResult {
		return provider.SearchResult{URL: url, Title: url, Snippet: "snippet"}
	}
	cases := []eval.Case{
		{
			ID:      "c1",
			Query:   "q1",
			Stratum: "fresh",
			GoldURLs: []eval.GoldURL{
				{URL: "https://a.test/1", Grade: 1},
				{URL: "https://b.test/2", Grade: 1},
			},
		},
		{
			ID:         "c2",
			Query:      "q2",
			Stratum:    "stable",
			GoldURLs:   []eval.GoldURL{{URL: "https://c.test/3", Grade: 1}},
			GoldAnswer: "Paris",
		},
		{
			ID:       "c3",
			Query:    "q3",
			Stratum:  "",
			GoldURLs: []eval.GoldURL{{URL: "https://d.test/4", Grade: 1}},
		},
	}
	observations := []eval.Observation{
		{CaseID: "c1", Provider: "alpha", Items: []provider.SearchResult{item("https://a.test/1")}, LatencyMS: 100, Timestamp: fixed},
		{CaseID: "c2", Provider: "alpha", Error: "boom", LatencyMS: 300, Timestamp: fixed},
		{CaseID: "c1", Provider: "beta", Items: []provider.SearchResult{item("https://a.test/1"), item("https://b.test/2")}, LatencyMS: 200, Timestamp: fixed},
		{CaseID: "c2", Provider: "beta", Items: []provider.SearchResult{item("https://c.test/3")}, Answer: "The answer is Paris.", LatencyMS: 400, Timestamp: fixed},
		{CaseID: "c1", Provider: "trellis_routed", Items: []provider.SearchResult{item("https://a.test/1")}, LatencyMS: 50, Timestamp: fixed, ProviderUsed: "beta"},
		{CaseID: "c2", Provider: "trellis_routed", Items: []provider.SearchResult{item("https://wrong.test/x")}, Answer: "  PARIS! ", LatencyMS: 150, Timestamp: fixed, ProviderUsed: "alpha"},
		{CaseID: "c3", Provider: "trellis_routed", Items: []provider.SearchResult{item("https://d.test/4"), item("https://d.test/4?utm_source=dup")}, LatencyMS: 250, Timestamp: fixed, ProviderUsed: "beta"},
		// Reserved oracle observations must be ignored in favor of the synthesized oracle.
		{CaseID: "c1", Provider: "oracle", Items: []provider.SearchResult{item("https://wrong.test/oracle")}, Error: "should be ignored", LatencyMS: 999, Timestamp: fixed},
	}
	costs := map[string]float64{"alpha": 1, "beta": 4, "trellis_routed": 99}
	report, err := eval.ComputeReport(cases, observations, costs)
	if err != nil {
		t.Fatalf("ComputeReport() error = %v", err)
	}
	if report.Cases != 3 || report.K != eval.MetricK {
		t.Fatalf("report header = cases %d k %d, want 3/%d", report.Cases, report.K, eval.MetricK)
	}
	wantPolicies := []string{"alpha", "beta", "trellis_routed", "oracle"}
	if len(report.Policies) != len(wantPolicies) {
		t.Fatalf("policies = %+v, want %v", report.Policies, wantPolicies)
	}
	for i, name := range wantPolicies {
		if report.Policies[i].Policy != name {
			t.Fatalf("policy[%d] = %q, want %q", i, report.Policies[i].Policy, name)
		}
	}
	if len(report.Ranking) != 2 ||
		report.Ranking[0].Provider != "beta" || report.Ranking[0].Rank != 1 ||
		report.Ranking[1].Provider != "alpha" || report.Ranking[1].Rank != 2 {
		t.Fatalf("ranking = %+v, want beta then alpha", report.Ranking)
	}
	byName := policyByNames(t, report)
	ndcgPartial := 1 / (1 + 1/math.Log2(3))

	alpha := byName["alpha"].Metrics
	if alpha.Requests != 2 || alpha.Errors != 1 {
		t.Fatalf("alpha requests/errors = %d/%d, want 2/1", alpha.Requests, alpha.Errors)
	}
	assertNear(t, "alpha error rate", alpha.ErrorRate, 0.5, 1e-12)
	assertNear(t, "alpha ndcg", alpha.NDCG10, ndcgPartial/3, 1e-12)
	assertNear(t, "alpha mrr", alpha.MRR, 1.0/3, 1e-12)
	assertNear(t, "alpha recall", alpha.Recall10, 0.5/3, 1e-12)
	assertNear(t, "alpha dup rate", alpha.DuplicateRate, 0, 1e-12)
	if alpha.AnswerCases != 1 {
		t.Fatalf("alpha answer cases = %d, want 1", alpha.AnswerCases)
	}
	assertNear(t, "alpha answer accuracy", alpha.AnswerAccuracy, 0, 1e-12)
	assertNear(t, "alpha answer substring", alpha.AnswerSubstringAccuracy, 0, 1e-12)
	assertNear(t, "alpha p50", alpha.P50LatencyMS, 100, 1e-12)
	assertNear(t, "alpha p95", alpha.P95LatencyMS, 300, 1e-12)
	assertNear(t, "alpha cost per case", alpha.CostPerCase, 2.0/3, 1e-12)
	assertNear(t, "alpha cost per correct", alpha.CostPerCorrect, 2, 1e-12)
	assertNear(t, "alpha oracle regret", alpha.OracleRegret, (2-ndcgPartial)/3, 1e-12)

	beta := byName["beta"].Metrics
	if beta.Requests != 2 || beta.Errors != 0 {
		t.Fatalf("beta requests/errors = %d/%d, want 2/0", beta.Requests, beta.Errors)
	}
	assertNear(t, "beta error rate", beta.ErrorRate, 0, 1e-12)
	assertNear(t, "beta ndcg", beta.NDCG10, 2.0/3, 1e-12)
	assertNear(t, "beta mrr", beta.MRR, 2.0/3, 1e-12)
	assertNear(t, "beta recall", beta.Recall10, 2.0/3, 1e-12)
	assertNear(t, "beta dup rate", beta.DuplicateRate, 0, 1e-12)
	if beta.AnswerCases != 1 {
		t.Fatalf("beta answer cases = %d, want 1", beta.AnswerCases)
	}
	assertNear(t, "beta answer accuracy", beta.AnswerAccuracy, 0, 1e-12)
	assertNear(t, "beta answer substring", beta.AnswerSubstringAccuracy, 1, 1e-12)
	assertNear(t, "beta p50", beta.P50LatencyMS, 200, 1e-12)
	assertNear(t, "beta p95", beta.P95LatencyMS, 400, 1e-12)
	assertNear(t, "beta cost per case", beta.CostPerCase, 8.0/3, 1e-12)
	assertNear(t, "beta cost per correct", beta.CostPerCorrect, 4, 1e-12)
	assertNear(t, "beta oracle regret", beta.OracleRegret, 0, 1e-12)

	routed := byName["trellis_routed"].Metrics
	if routed.Requests != 3 || routed.Errors != 0 {
		t.Fatalf("routed requests/errors = %d/%d, want 3/0", routed.Requests, routed.Errors)
	}
	assertNear(t, "routed error rate", routed.ErrorRate, 0, 1e-12)
	assertNear(t, "routed ndcg", routed.NDCG10, (1+ndcgPartial)/3, 1e-12)
	assertNear(t, "routed mrr", routed.MRR, 2.0/3, 1e-12)
	assertNear(t, "routed recall", routed.Recall10, 0.5, 1e-12)
	assertNear(t, "routed dup rate", routed.DuplicateRate, 1.0/6, 1e-12)
	if routed.AnswerCases != 1 {
		t.Fatalf("routed answer cases = %d, want 1", routed.AnswerCases)
	}
	assertNear(t, "routed answer accuracy", routed.AnswerAccuracy, 1, 1e-12)
	assertNear(t, "routed answer substring", routed.AnswerSubstringAccuracy, 1, 1e-12)
	assertNear(t, "routed p50", routed.P50LatencyMS, 150, 1e-12)
	assertNear(t, "routed p95", routed.P95LatencyMS, 250, 1e-12)
	// Costs: beta 4 + alpha 1 + beta 4 = 9 via provider_used, not routed cost 99.
	assertNear(t, "routed cost per case", routed.CostPerCase, 3, 1e-12)
	// Quality: c1 NDCG > 0, c2 correct answer -> 1, c3 NDCG 1 -> 3 correct cases.
	assertNear(t, "routed cost per correct", routed.CostPerCorrect, 3, 1e-12)
	assertNear(t, "routed oracle regret", routed.OracleRegret, (1-ndcgPartial)/3, 1e-12)

	oracle := byName["oracle"].Metrics
	if oracle.Requests != 3 || oracle.Errors != 0 {
		t.Fatalf("oracle requests/errors = %d/%d, want 3/0", oracle.Requests, oracle.Errors)
	}
	assertNear(t, "oracle ndcg", oracle.NDCG10, 2.0/3, 1e-12)
	assertNear(t, "oracle mrr", oracle.MRR, 2.0/3, 1e-12)
	assertNear(t, "oracle recall", oracle.Recall10, 2.0/3, 1e-12)
	assertNear(t, "oracle dup rate", oracle.DuplicateRate, 0, 1e-12)
	if oracle.AnswerCases != 1 {
		t.Fatalf("oracle answer cases = %d, want 1", oracle.AnswerCases)
	}
	assertNear(t, "oracle answer accuracy", oracle.AnswerAccuracy, 0, 1e-12)
	assertNear(t, "oracle answer substring", oracle.AnswerSubstringAccuracy, 1, 1e-12)
	assertNear(t, "oracle p50", oracle.P50LatencyMS, 0, 1e-12)
	assertNear(t, "oracle p95", oracle.P95LatencyMS, 0, 1e-12)
	assertNear(t, "oracle cost per case", oracle.CostPerCase, 0, 1e-12)
	assertNear(t, "oracle cost per correct", oracle.CostPerCorrect, 0, 1e-12)
	assertNear(t, "oracle regret", oracle.OracleRegret, 0, 1e-12)

	for _, policy := range report.Policies {
		if len(policy.Strata) != 3 {
			t.Fatalf("policy %q strata = %+v, want fresh/stable/default", policy.Policy, policy.Strata)
		}
	}
	routedStrata := byName["trellis_routed"].Strata
	fresh := routedStrata["fresh"]
	if fresh.Requests != 1 || fresh.Errors != 0 {
		t.Fatalf("routed fresh requests/errors = %d/%d, want 1/0", fresh.Requests, fresh.Errors)
	}
	assertNear(t, "routed fresh ndcg", fresh.NDCG10, ndcgPartial, 1e-12)
	assertNear(t, "routed fresh mrr", fresh.MRR, 1, 1e-12)
	assertNear(t, "routed fresh recall", fresh.Recall10, 0.5, 1e-12)
	assertNear(t, "routed fresh p50", fresh.P50LatencyMS, 50, 1e-12)
	assertNear(t, "routed fresh p95", fresh.P95LatencyMS, 50, 1e-12)
	assertNear(t, "routed fresh cost per case", fresh.CostPerCase, 4, 1e-12)
	assertNear(t, "routed fresh cost per correct", fresh.CostPerCorrect, 4, 1e-12)
	assertNear(t, "routed fresh regret", fresh.OracleRegret, 1-ndcgPartial, 1e-12)

	stable := routedStrata["stable"]
	if stable.Requests != 1 || stable.AnswerCases != 1 {
		t.Fatalf("routed stable requests/answer cases = %d/%d, want 1/1", stable.Requests, stable.AnswerCases)
	}
	assertNear(t, "routed stable ndcg", stable.NDCG10, 0, 1e-12)
	assertNear(t, "routed stable answer accuracy", stable.AnswerAccuracy, 1, 1e-12)
	assertNear(t, "routed stable answer substring", stable.AnswerSubstringAccuracy, 1, 1e-12)
	assertNear(t, "routed stable p50", stable.P50LatencyMS, 150, 1e-12)
	assertNear(t, "routed stable cost per case", stable.CostPerCase, 1, 1e-12)
	assertNear(t, "routed stable cost per correct", stable.CostPerCorrect, 1, 1e-12)
	assertNear(t, "routed stable regret", stable.OracleRegret, 0, 1e-12)

	defaultStratum := routedStrata["default"]
	if defaultStratum.Requests != 1 || defaultStratum.AnswerCases != 0 {
		t.Fatalf("routed default requests/answer cases = %d/%d, want 1/0", defaultStratum.Requests, defaultStratum.AnswerCases)
	}
	assertNear(t, "routed default ndcg", defaultStratum.NDCG10, 1, 1e-12)
	assertNear(t, "routed default recall", defaultStratum.Recall10, 1, 1e-12)
	assertNear(t, "routed default dup rate", defaultStratum.DuplicateRate, 0.5, 1e-12)
	assertNear(t, "routed default p50", defaultStratum.P50LatencyMS, 250, 1e-12)
	assertNear(t, "routed default cost per case", defaultStratum.CostPerCase, 4, 1e-12)
	assertNear(t, "routed default cost per correct", defaultStratum.CostPerCorrect, 4, 1e-12)
	assertNear(t, "routed default regret", defaultStratum.OracleRegret, 0, 1e-12)

	alphaStable := byName["alpha"].Strata["stable"]
	if alphaStable.Requests != 1 || alphaStable.Errors != 1 || alphaStable.AnswerCases != 1 {
		t.Fatalf("alpha stable requests/errors/answer cases = %d/%d/%d, want 1/1/1",
			alphaStable.Requests, alphaStable.Errors, alphaStable.AnswerCases)
	}
	assertNear(t, "alpha stable error rate", alphaStable.ErrorRate, 1, 1e-12)
	assertNear(t, "alpha stable p50", alphaStable.P50LatencyMS, 300, 1e-12)
	assertNear(t, "alpha stable non-positive correct cases cost per correct", alphaStable.CostPerCorrect, 0, 1e-12)
	assertNear(t, "alpha stable regret", alphaStable.OracleRegret, 1, 1e-12)
}

func TestComputeReportValidation(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name         string
		cases        []eval.Case
		observations []eval.Observation
		wantPart     string
	}{
		{
			name:     "empty case id",
			cases:    []eval.Case{{ID: " ", Query: "q"}},
			wantPart: "id is required",
		},
		{
			name:     "duplicate case id",
			cases:    []eval.Case{{ID: "c1", Query: "q"}, {ID: "c1", Query: "q2"}},
			wantPart: "duplicate case id",
		},
		{
			name:         "missing observation case id",
			cases:        []eval.Case{{ID: "c1", Query: "q"}},
			observations: []eval.Observation{{Provider: "alpha"}},
			wantPart:     "case_id is required",
		},
		{
			name:         "missing observation provider",
			cases:        []eval.Case{{ID: "c1", Query: "q"}},
			observations: []eval.Observation{{CaseID: "c1", Provider: "  "}},
			wantPart:     "provider is required",
		},
		{
			name:         "unknown case id",
			cases:        []eval.Case{{ID: "c1", Query: "q"}},
			observations: []eval.Observation{{CaseID: "missing", Provider: "alpha"}},
			wantPart:     "unknown case_id",
		},
		{
			name:  "duplicate observation after normalization",
			cases: []eval.Case{{ID: "c1", Query: "q"}},
			observations: []eval.Observation{
				{CaseID: "c1", Provider: "alpha"},
				{CaseID: "c1", Provider: " ALPHA "},
			},
			wantPart: "duplicate observation",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			report, err := eval.ComputeReport(tc.cases, tc.observations, nil)
			if report != nil {
				t.Fatalf("report = %+v, want nil", report)
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantPart) {
				t.Fatalf("error = %v, want substring %q", err, tc.wantPart)
			}
		})
	}
}

func TestFormatMarkdown(t *testing.T) {
	t.Parallel()
	fixed := time.Date(2025, 1, 2, 3, 4, 5, 0, time.UTC)
	cases := []eval.Case{{
		ID:         "c1",
		Query:      "q",
		Stratum:    "hard",
		GoldURLs:   []eval.GoldURL{{URL: "https://a.test/1", Grade: 1}},
		GoldAnswer: "Answer",
	}}
	observations := []eval.Observation{{
		CaseID:    "c1",
		Provider:  "alpha",
		Items:     ranked("https://a.test/1"),
		Answer:    "answer",
		LatencyMS: 100,
		Timestamp: fixed,
	}}
	report, err := eval.ComputeReport(cases, observations, map[string]float64{"alpha": 1})
	if err != nil {
		t.Fatalf("ComputeReport() error = %v", err)
	}
	md := eval.FormatMarkdown(report)
	if md2 := eval.FormatMarkdown(report); md != md2 {
		t.Fatalf("FormatMarkdown not deterministic:\n%s\n---\n%s", md, md2)
	}
	if eval.FormatMarkdown(nil) != "" {
		t.Fatal("FormatMarkdown(nil) != empty string")
	}
	mustContain := []string{
		"# Trellis Eval Report\n\nCases: 1\n\nK: 10\n\n",
		"## Policies\n\n",
		"| Policy | Requests | Errors | Error Rate | NDCG@10 | NDCG@10 CI95 | MRR | Recall@10 | Answer Accuracy | Answer Substring | Dup Rate | P50 ms | P95 ms | Cost/Case | Cost/Correct | Oracle Regret | Judge Score |",
		"|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|",
		"| alpha | 1 | 0 | 0.0000 | 1.0000 | 1.0000..1.0000 | 1.0000 | 1.0000 | 1.0000 | 1.0000 | 0.0000 | 100.0 | 100.0 | 1.0000 | 1.0000 | 0.0000 | 0.0000 |",
		"| trellis_routed | 0 | 0 | 0.0000 | 0.0000 | 0.0000..0.0000 | 0.0000 | 0.0000 | 0.0000 | 0.0000 | 0.0000 | 0.0 | 0.0 | 0.0000 | 0.0000 | 1.0000 | 0.0000 |",
		"| oracle | 1 | 0 | 0.0000 | 1.0000 | 1.0000..1.0000 | 1.0000 | 1.0000 | 1.0000 | 1.0000 | 0.0000 | 0.0 | 0.0 | 0.0000 | 0.0000 | 0.0000 | 0.0000 |",
		"## Strata\n",
		"### alpha\n",
		"| Stratum | Requests | Errors | Error Rate | NDCG@10 | NDCG@10 CI95 | MRR | Recall@10 | Answer Accuracy | Dup Rate | P50 ms | P95 ms |",
		"| hard | 1 | 0 | 0.0000 | 1.0000 | 1.0000..1.0000 | 1.0000 | 1.0000 | 1.0000 | 0.0000 | 100.0 | 100.0 |",
		"### oracle\n",
	}
	for _, part := range mustContain {
		if !strings.Contains(md, part) {
			t.Fatalf("FormatMarkdown() missing %q\nfull output:\n%s", part, md)
		}
	}
}

func TestComputeReportRankingJSONAndMarkdown(t *testing.T) {
	t.Parallel()
	fixed := time.Date(2025, 1, 2, 3, 4, 5, 0, time.UTC)
	cases := []eval.Case{{
		ID:       "c1",
		Query:    "q1",
		GoldURLs: []eval.GoldURL{{URL: "https://gold.test/1", Grade: 1}},
	}}
	observations := []eval.Observation{
		{CaseID: "c1", Provider: "alpha", Items: ranked("https://wrong.test/x"), LatencyMS: 300, Timestamp: fixed},
		{CaseID: "c1", Provider: "beta", Items: ranked("https://gold.test/1"), LatencyMS: 100, Timestamp: fixed},
		{CaseID: "c1", Provider: "trellis_routed", Items: ranked("https://gold.test/1"), LatencyMS: 50, Timestamp: fixed, ProviderUsed: "beta"},
	}
	report, err := eval.ComputeReport(cases, observations, map[string]float64{"alpha": 0.01, "beta": 25})
	if err != nil {
		t.Fatalf("ComputeReport() error = %v", err)
	}
	if len(report.Ranking) != 2 ||
		report.Ranking[0].Provider != "beta" || report.Ranking[0].Rank != 1 ||
		report.Ranking[1].Provider != "alpha" || report.Ranking[1].Rank != 2 {
		t.Fatalf("report.Ranking = %+v, want beta then alpha", report.Ranking)
	}
	assertNear(t, "beta ranking score", report.Ranking[0].QualityScore, 0.85, 1e-12)
	assertNear(t, "alpha ranking score", report.Ranking[1].QualityScore, 0, 1e-12)

	raw, err := json.Marshal(report)
	if err != nil {
		t.Fatalf("json.Marshal(report) error = %v", err)
	}
	var decoded struct {
		Ranking []eval.ProviderRank `json:"ranking"`
	}
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("json.Unmarshal(report) error = %v", err)
	}
	if len(decoded.Ranking) != 2 ||
		decoded.Ranking[0].Provider != "beta" || decoded.Ranking[0].Rank != 1 ||
		decoded.Ranking[1].Provider != "alpha" || decoded.Ranking[1].Rank != 2 {
		t.Fatalf("JSON ranking = %+v, want beta then alpha", decoded.Ranking)
	}

	md := eval.FormatMarkdown(report)
	if md != eval.FormatMarkdown(report) {
		t.Fatal("FormatMarkdown(report) not deterministic")
	}
	rankingHeader := "## Provider Ranking\n\n| Rank | Provider | Quality Score | NDCG@10 | NDCG@10 CI95 | MRR | Recall@10 | Answer Accuracy | Error Rate | P95 ms |\n|---:|---|---:|---:|---:|---:|---:|---:|---:|---:|\n"
	betaRow := "| 1 | beta | 0.8500 | 1.0000 | 1.0000..1.0000 | 1.0000 | 1.0000 | 0.0000 | 0.0000 | 100.0 |"
	alphaRow := "| 2 | alpha | 0.0000 | 0.0000 | 0.0000..0.0000 | 0.0000 | 0.0000 | 0.0000 | 0.0000 | 300.0 |"
	policiesHeader := "## Policies\n\n"
	rankIdx := strings.Index(md, "## Provider Ranking")
	betaIdx := strings.Index(md, betaRow)
	alphaIdx := strings.Index(md, alphaRow)
	policiesIdx := strings.Index(md, policiesHeader)
	if rankIdx < 0 || betaIdx < 0 || alphaIdx < 0 || policiesIdx < 0 {
		t.Fatalf("FormatMarkdown() missing ranking section or rows:\n%s", md)
	}
	if !strings.Contains(md, rankingHeader) {
		t.Fatalf("FormatMarkdown() missing ranking header:\n%s", md)
	}
	if rankIdx >= betaIdx || betaIdx >= alphaIdx || alphaIdx >= policiesIdx {
		t.Fatalf("ranking order/indexes rank=%d beta=%d alpha=%d policies=%d, want ranking rows before Policies",
			rankIdx, betaIdx, alphaIdx, policiesIdx)
	}
	rankingSection := md[rankIdx:policiesIdx]
	if strings.Contains(rankingSection, eval.PolicyTrellisRouted) || strings.Contains(rankingSection, eval.PolicyOracle) {
		t.Fatalf("ranking section includes routed/oracle policies:\n%s", rankingSection)
	}
}

func TestRankProvidersQualityScoreAndExclusions(t *testing.T) {
	t.Parallel()
	report := &eval.Report{Policies: []eval.PolicyReport{
		{
			Policy: eval.PolicyTrellisRouted,
			Metrics: eval.Metrics{
				NDCG10: 1, MRR: 1, Recall10: 1, AnswerAccuracy: 1,
			},
		},
		{
			Policy: eval.PolicyOracle,
			Metrics: eval.Metrics{
				NDCG10: 1, MRR: 1, Recall10: 1, AnswerAccuracy: 1,
			},
		},
		{
			Policy: "alpha",
			Metrics: eval.Metrics{
				NDCG10: 0.8, ErrorRate: 0, P95LatencyMS: 10,
				CostPerCase: 0.01, CostPerCorrect: 0.01,
			},
		},
		{
			Policy: "beta",
			Metrics: eval.Metrics{
				NDCG10: 0.6, MRR: 0.9, Recall10: 0.9, AnswerAccuracy: 0.9,
				ErrorRate: 0, P95LatencyMS: 500,
				CostPerCase: 100, CostPerCorrect: 500,
			},
		},
		{
			Policy: "gamma",
			Metrics: eval.Metrics{
				NDCG10: 0.6, MRR: 0.9, Recall10: 0.9, AnswerAccuracy: 0.9,
				ErrorRate: 0.8, P95LatencyMS: 1,
				CostPerCase: 0, CostPerCorrect: 0,
			},
		},
	}}
	ranks := eval.RankProviders(report)
	if len(ranks) != 3 {
		t.Fatalf("len(RankProviders) = %d, want 3 single-provider ranks: %+v", len(ranks), ranks)
	}
	wantOrder := []string{"beta", "alpha", "gamma"}
	for i, want := range wantOrder {
		if ranks[i].Provider != want || ranks[i].Rank != i+1 {
			t.Fatalf("ranks[%d] = %+v, want provider %q rank %d", i, ranks[i], want, i+1)
		}
	}
	assertNear(t, "beta quality", ranks[0].QualityScore, 0.765, 1e-12)
	assertNear(t, "alpha quality", ranks[1].QualityScore, 0.36, 1e-12)
	assertNear(t, "gamma quality", ranks[2].QualityScore, 0.153, 1e-12)
	if ranks[0].NDCG10 != 0.6 || ranks[0].MRR != 0.9 || ranks[0].Recall10 != 0.9 ||
		ranks[0].AnswerAccuracy != 0.9 || ranks[0].ErrorRate != 0 || ranks[0].P95LatencyMS != 500 {
		t.Fatalf("beta rank fields = %+v, want preserved metrics", ranks[0])
	}
	if ranks[2].ErrorRate != 0.8 || ranks[2].P95LatencyMS != 1 {
		t.Fatalf("gamma rank fields = %+v, want error rate 0.8 and p95 1", ranks[2])
	}
	if got := eval.RankProviders(nil); got != nil {
		t.Fatalf("RankProviders(nil) = %+v, want nil", got)
	}
}

func TestRankProvidersTieBreaks(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		policies  []eval.PolicyReport
		wantOrder []string
	}{
		{
			name: "quality score tie breaks by higher ndcg",
			policies: []eval.PolicyReport{
				{Policy: "aaa", Metrics: eval.Metrics{AnswerAccuracy: 0.6, P95LatencyMS: 100}},
				{Policy: "zzz", Metrics: eval.Metrics{NDCG10: 0.1, AnswerAccuracy: 0.3, P95LatencyMS: 100}},
			},
			wantOrder: []string{"zzz", "aaa"},
		},
		{
			name: "quality and ndcg tie breaks by higher mrr",
			policies: []eval.PolicyReport{
				{Policy: "aaa", Metrics: eval.Metrics{AnswerAccuracy: 0.4, P95LatencyMS: 100}},
				{Policy: "zzz", Metrics: eval.Metrics{MRR: 0.3, P95LatencyMS: 100}},
			},
			wantOrder: []string{"zzz", "aaa"},
		},
		{
			name: "quality ndcg and mrr tie breaks by higher recall",
			policies: []eval.PolicyReport{
				{Policy: "aaa", Metrics: eval.Metrics{AnswerAccuracy: 0.4, P95LatencyMS: 100}},
				{Policy: "zzz", Metrics: eval.Metrics{Recall10: 0.3, P95LatencyMS: 100}},
			},
			wantOrder: []string{"zzz", "aaa"},
		},
		{
			name: "quality ndcg mrr and recall tie breaks by lower error rate",
			policies: []eval.PolicyReport{
				{Policy: "aaa", Metrics: eval.Metrics{AnswerAccuracy: 0.2, ErrorRate: 0.5, P95LatencyMS: 100}},
				{Policy: "zzz", Metrics: eval.Metrics{AnswerAccuracy: 0.1, ErrorRate: 0, P95LatencyMS: 100}},
			},
			wantOrder: []string{"zzz", "aaa"},
		},
		{
			name: "all metrics tie breaks by lower p95 latency",
			policies: []eval.PolicyReport{
				{Policy: "aaa", Metrics: eval.Metrics{NDCG10: 0.2, MRR: 0.2, Recall10: 0.2, AnswerAccuracy: 0.2, P95LatencyMS: 200}},
				{Policy: "zzz", Metrics: eval.Metrics{NDCG10: 0.2, MRR: 0.2, Recall10: 0.2, AnswerAccuracy: 0.2, P95LatencyMS: 100}},
			},
			wantOrder: []string{"zzz", "aaa"},
		},
		{
			name: "all metrics and latency tie breaks by provider name",
			policies: []eval.PolicyReport{
				{Policy: "beta", Metrics: eval.Metrics{NDCG10: 0.3, MRR: 0.3, Recall10: 0.3, AnswerAccuracy: 0.3, P95LatencyMS: 50}},
				{Policy: "alpha", Metrics: eval.Metrics{NDCG10: 0.3, MRR: 0.3, Recall10: 0.3, AnswerAccuracy: 0.3, P95LatencyMS: 50}},
			},
			wantOrder: []string{"alpha", "beta"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ranks := eval.RankProviders(&eval.Report{Policies: tc.policies})
			if len(ranks) != len(tc.wantOrder) {
				t.Fatalf("len(ranks) = %d, want %d", len(ranks), len(tc.wantOrder))
			}
			for i, want := range tc.wantOrder {
				if ranks[i].Provider != want || ranks[i].Rank != i+1 {
					t.Fatalf("ranks[%d] = %+v, want provider %q rank %d", i, ranks[i], want, i+1)
				}
			}
			if len(ranks) == 2 {
				assertNear(t, "tied quality score", ranks[0].QualityScore, ranks[1].QualityScore, 1e-12)
			}
		})
	}
}

func TestNDCGConfidenceInterval(t *testing.T) {
	t.Parallel()
	fixed := time.Date(2025, 1, 2, 3, 4, 5, 0, time.UTC)
	item := func(url string) provider.SearchResult {
		return provider.SearchResult{URL: url, Title: url, Snippet: "snippet"}
	}
	cases := []eval.Case{
		{ID: "c1", Query: "q1", GoldURLs: []eval.GoldURL{{URL: "https://a.test/1", Grade: 1}}},
		{ID: "c2", Query: "q2", GoldURLs: []eval.GoldURL{{URL: "https://b.test/2", Grade: 1}}},
		{ID: "c3", Query: "q3", GoldURLs: []eval.GoldURL{{URL: "https://c.test/3", Grade: 1}}},
	}
	observations := []eval.Observation{
		{CaseID: "c1", Provider: "alpha", Items: []provider.SearchResult{item("https://a.test/1")}, LatencyMS: 10, Timestamp: fixed},
		{CaseID: "c2", Provider: "alpha", Items: []provider.SearchResult{item("https://b.test/2")}, LatencyMS: 10, Timestamp: fixed},
		{CaseID: "c3", Provider: "alpha", Items: []provider.SearchResult{item("https://wrong.test/x")}, LatencyMS: 10, Timestamp: fixed},
	}
	report, err := eval.ComputeReport(cases, observations, nil)
	if err != nil {
		t.Fatalf("ComputeReport() error = %v", err)
	}
	byName := policyByNames(t, report)
	alpha := byName["alpha"].Metrics
	assertNear(t, "alpha ndcg", alpha.NDCG10, 2.0/3, 1e-12)
	// Per-case NDCG [1, 1, 0]: sample variance 1/3, SE = 1/3, half-width = 1.96/3.
	assertNear(t, "alpha ci low", alpha.NDCG10CI95Low, 2.0/3-1.96/3, 1e-12)
	assertNear(t, "alpha ci high", alpha.NDCG10CI95High, 1, 1e-12)
	if len(report.Ranking) != 1 || report.Ranking[0].Provider != "alpha" {
		t.Fatalf("ranking = %+v, want alpha", report.Ranking)
	}
	assertNear(t, "ranking ci low", report.Ranking[0].NDCG10CI95Low, alpha.NDCG10CI95Low, 1e-12)
	assertNear(t, "ranking ci high", report.Ranking[0].NDCG10CI95High, alpha.NDCG10CI95High, 1e-12)
}

func TestJudgeScoreMetric(t *testing.T) {
	t.Parallel()
	fixed := time.Date(2025, 1, 2, 3, 4, 5, 0, time.UTC)
	scoreHigh, scoreLow, scoreIgnored := 0.8, 0.2, 0.0
	cases := []eval.Case{
		{ID: "c1", Query: "q1", GoldURLs: []eval.GoldURL{{URL: "https://a.test/1", Grade: 1}}},
		{ID: "c2", Query: "q2", GoldURLs: []eval.GoldURL{{URL: "https://b.test/2", Grade: 1}}},
		{ID: "c3", Query: "q3", GoldURLs: []eval.GoldURL{{URL: "https://c.test/3", Grade: 1}}},
	}
	observations := []eval.Observation{
		{CaseID: "c1", Provider: "alpha", Items: ranked("https://a.test/1"), LatencyMS: 10, Timestamp: fixed, JudgeScore: &scoreHigh},
		{CaseID: "c2", Provider: "alpha", Items: ranked("https://b.test/2"), LatencyMS: 10, Timestamp: fixed, JudgeScore: &scoreLow},
		{CaseID: "c3", Provider: "alpha", Items: ranked("https://c.test/3"), LatencyMS: 10, Timestamp: fixed, JudgeScore: &scoreIgnored, Error: "boom", JudgeError: "judge failed"},
	}
	report, err := eval.ComputeReport(cases, observations, nil)
	if err != nil {
		t.Fatalf("ComputeReport() error = %v", err)
	}
	byName := policyByNames(t, report)
	alpha := byName["alpha"].Metrics
	if alpha.JudgeCases != 2 {
		t.Fatalf("alpha judge cases = %d, want 2", alpha.JudgeCases)
	}
	assertNear(t, "alpha judge score", alpha.JudgeScore, 0.5, 1e-12)

	oracle := byName["oracle"].Metrics
	if oracle.JudgeCases != 0 || oracle.JudgeScore != 0 {
		t.Fatalf("oracle judge = cases %d score %v, want 0/0", oracle.JudgeCases, oracle.JudgeScore)
	}

	md := eval.FormatMarkdown(report)
	if !strings.Contains(md, "| alpha | 3 | 1 |") {
		t.Fatalf("markdown missing alpha policy row:\n%s", md)
	}
	if !strings.Contains(md, "0.5000 |\n") {
		t.Fatalf("markdown missing judge score:\n%s", md)
	}
}

func TestObservationJudgeRoundtrip(t *testing.T) {
	t.Parallel()
	fixed := time.Date(2025, 1, 2, 3, 4, 5, 0, time.UTC)
	score := 0.75
	obs := eval.Observation{
		CaseID:       "c1",
		Provider:     "alpha",
		Items:        ranked("https://a.test/1"),
		LatencyMS:    12.5,
		Timestamp:    fixed,
		ProviderUsed: "alpha",
		JudgeScore:   &score,
	}
	var buf bytes.Buffer
	if err := eval.WriteObservationsJSONL(&buf, []eval.Observation{obs}); err != nil {
		t.Fatalf("WriteObservationsJSONL() error = %v", err)
	}
	loaded, err := eval.LoadObservations(&buf)
	if err != nil {
		t.Fatalf("LoadObservations() error = %v", err)
	}
	if len(loaded) != 1 || loaded[0].JudgeScore == nil {
		t.Fatalf("loaded observations = %+v, want judge score", loaded)
	}
	assertNear(t, "roundtrip judge score", *loaded[0].JudgeScore, 0.75, 1e-12)

	failed := eval.Observation{CaseID: "c2", Provider: "alpha", Timestamp: fixed, JudgeError: "judge: HTTP 500"}
	buf.Reset()
	if err := eval.WriteObservationsJSONL(&buf, []eval.Observation{failed}); err != nil {
		t.Fatalf("WriteObservationsJSONL(failed) error = %v", err)
	}
	if !strings.Contains(buf.String(), `"judge_error":"judge: HTTP 500"`) {
		t.Fatalf("failed observation JSON = %s, want judge_error", buf.String())
	}
	if strings.Contains(buf.String(), "judge_score") {
		t.Fatalf("failed observation JSON = %s, want no judge_score", buf.String())
	}
}

func TestCommittedBenchmarkCases(t *testing.T) {
	t.Parallel()
	f, err := os.Open("../../benchmarks/cases.jsonl")
	if err != nil {
		t.Fatalf("open benchmark cases: %v", err)
	}
	defer func() { _ = f.Close() }()
	cases, err := eval.LoadCases(f)
	if err != nil {
		t.Fatalf("LoadCases(benchmark) error = %v", err)
	}
	if len(cases) < 20 {
		t.Fatalf("benchmark cases = %d, want at least 20", len(cases))
	}
	strata := make(map[string]int)
	answers := 0
	for _, c := range cases {
		strata[strings.TrimSpace(c.Stratum)]++
		if c.MaxResults != 10 {
			t.Fatalf("case %q max_results = %d, want 10", c.ID, c.MaxResults)
		}
		if strings.TrimSpace(c.GoldAnswer) != "" {
			answers++
		}
		if len(c.GoldURLs) == 0 {
			t.Fatalf("case %q has no gold_urls", c.ID)
		}
	}
	for _, want := range []string{"docs", "research", "factual"} {
		if strata[want] == 0 {
			t.Fatalf("benchmark cases missing stratum %q; strata = %v", want, strata)
		}
	}
	if answers < 3 {
		t.Fatalf("benchmark gold_answer cases = %d, want at least 3", answers)
	}
}

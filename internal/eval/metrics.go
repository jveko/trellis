package eval

import (
	"math"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/jveko/trellis/internal/provider"
)

// NDCG computes graded NDCG@k with gain 2^grade - 1 and discount log2(rank+2).
// Ranks are 0-based; duplicate ranked URLs only contribute at their first
// occurrence. Returns 0 when no gold grade is positive.
func NDCG(ranked []provider.SearchResult, gold []GoldURL, k int) float64 {
	if k <= 0 || len(gold) == 0 {
		return 0
	}
	gains := goldGains(gold)
	if len(gains) == 0 {
		return 0
	}

	seen := make(map[string]struct{}, len(ranked))
	dcg := 0.0
	for rank, item := range ranked {
		if rank >= k {
			break
		}
		key := urlKey(item.URL)
		if key == "" {
			continue
		}
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		if grade := gains[key]; grade > 0 {
			dcg += ndcgGain(grade) / math.Log2(float64(rank+2))
		}
	}

	idealGrades := make([]int, 0, len(gains))
	for _, grade := range gains {
		if grade > 0 {
			idealGrades = append(idealGrades, grade)
		}
	}
	slices.Sort(idealGrades)
	slices.Reverse(idealGrades)
	if len(idealGrades) > k {
		idealGrades = idealGrades[:k]
	}
	idcg := 0.0
	for rank, grade := range idealGrades {
		idcg += ndcgGain(grade) / math.Log2(float64(rank+2))
	}
	if idcg <= 0 {
		return 0
	}
	return clampUnit(dcg / idcg)
}

func ndcgGain(grade int) float64 {
	grade = clampInt(grade, minGrade, maxGrade)
	return math.Exp2(float64(grade)) - 1
}

// MRR returns the reciprocal rank of the first relevant (grade >= 1) URL in
// ranked, or 0 when none matches.
func MRR(ranked []provider.SearchResult, gold []GoldURL) float64 {
	relevant := relevantGoldSet(gold)
	if len(relevant) == 0 {
		return 0
	}
	for rank, item := range ranked {
		key := urlKey(item.URL)
		if key == "" {
			continue
		}
		if _, ok := relevant[key]; ok {
			return 1 / float64(rank+1)
		}
	}
	return 0
}

// RecallAtK returns the fraction of distinct relevant gold URLs present in the
// top k ranked results. Returns 0 when there are no relevant gold URLs.
func RecallAtK(ranked []provider.SearchResult, gold []GoldURL, k int) float64 {
	relevant := relevantGoldSet(gold)
	if len(relevant) == 0 || k <= 0 {
		return 0
	}
	found := make(map[string]struct{}, len(relevant))
	for rank, item := range ranked {
		if rank >= k {
			break
		}
		key := urlKey(item.URL)
		if key == "" {
			continue
		}
		if _, ok := relevant[key]; ok {
			found[key] = struct{}{}
		}
	}
	return float64(len(found)) / float64(len(relevant))
}

// NormalizeAnswer lowercases and keeps only alphanumeric tokens joined by a
// single space.
func NormalizeAnswer(s string) string {
	lower := strings.ToLower(s)
	var b strings.Builder
	b.Grow(len(lower))
	pendingSpace := false
	for _, r := range lower {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			if pendingSpace && b.Len() > 0 {
				b.WriteByte(' ')
			}
			b.WriteRune(r)
			pendingSpace = false
			continue
		}
		pendingSpace = true
	}
	return b.String()
}

// AnswerCorrect reports whether answer exactly matches gold after
// NormalizeAnswer. An empty normalized gold answer is never correct.
func AnswerCorrect(answer, gold string) bool {
	goldNorm := NormalizeAnswer(gold)
	if goldNorm == "" {
		return false
	}
	return NormalizeAnswer(answer) == goldNorm
}

// AnswerSubstringCorrect reports whether the normalized answer exactly matches
// gold or contains the normalized gold answer, or vice versa. It is a
// diagnostic for partially correct answer text.
func AnswerSubstringCorrect(answer, gold string) bool {
	goldNorm := NormalizeAnswer(gold)
	if goldNorm == "" {
		return false
	}
	answerNorm := NormalizeAnswer(answer)
	if answerNorm == "" {
		return false
	}
	return answerNorm == goldNorm ||
		strings.Contains(answerNorm, goldNorm) ||
		strings.Contains(goldNorm, answerNorm)
}

// DuplicateRate returns 1 - unique normalized URLs / items. Non-URL items are
// treated as distinct entries; URLs that fail normalization use the raw URL.
// Returns 0 for an empty list.
func DuplicateRate(items []provider.SearchResult) float64 {
	if len(items) == 0 {
		return 0
	}
	seen := make(map[string]struct{}, len(items))
	for i, item := range items {
		key := ""
		switch {
		case item.URL != "":
			if normalized, ok := provider.NormalizeURL(item.URL); ok && normalized != "" {
				key = normalized
			} else {
				key = item.URL
			}
		default:
			key = "#" + strconv.Itoa(i)
		}
		seen[key] = struct{}{}
	}
	return clampUnit(1 - float64(len(seen))/float64(len(items)))
}

// Percentile returns the nearest-rank percentile for p in [0, 100]. Empty
// input yields 0. The input slice is not modified.
func Percentile(values []float64, p float64) float64 {
	if len(values) == 0 {
		return 0
	}
	if math.IsNaN(p) || p < 0 {
		p = 0
	}
	if p > 100 {
		p = 100
	}
	sorted := append([]float64(nil), values...)
	slices.Sort(sorted)
	rank := int(math.Ceil(p / 100 * float64(len(sorted))))
	if rank < 1 {
		rank = 1
	}
	if rank > len(sorted) {
		rank = len(sorted)
	}
	return sorted[rank-1]
}

func goldGains(gold []GoldURL) map[string]int {
	gains := make(map[string]int, len(gold))
	for _, g := range gold {
		key := urlKey(g.URL)
		if key == "" {
			continue
		}
		grade := clampInt(g.Grade, minGrade, maxGrade)
		if existing, ok := gains[key]; !ok || grade > existing {
			gains[key] = grade
		}
	}
	return gains
}

func relevantGoldSet(gold []GoldURL) map[string]struct{} {
	gains := goldGains(gold)
	relevant := make(map[string]struct{}, len(gains))
	for key, grade := range gains {
		if grade >= 1 {
			relevant[key] = struct{}{}
		}
	}
	return relevant
}

func urlKey(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if normalized, ok := provider.NormalizeURL(raw); ok && normalized != "" {
		return normalized
	}
	return raw
}

// ndcgCI95 returns a normal-approximation 95% confidence interval for the
// mean of per-case NDCG values over n cases. sum and sumSq are the sums of the
// values and squared values. The interval is clamped to 0..1; a single case or
// empty set has zero width at the mean.
func ndcgCI95(sum, sumSq float64, n int) (low, high float64) {
	if n <= 0 {
		return 0, 0
	}
	mean := sum / float64(n)
	if n == 1 {
		mean = clampUnit(mean)
		return mean, mean
	}
	variance := (sumSq - float64(n)*mean*mean) / float64(n-1)
	if math.IsNaN(variance) || variance < 0 {
		variance = 0
	}
	half := 1.96 * math.Sqrt(variance/float64(n))
	return clampUnit(mean - half), clampUnit(mean + half)
}

func clampUnit(value float64) float64 {
	if value < 0 {
		return 0
	}
	if value > 1 {
		return 1
	}
	return value
}

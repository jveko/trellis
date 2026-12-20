package eval

import (
	"slices"
	"strings"
)

// ProviderRank is one single-provider baseline's benchmark-derived quality
// ranking. Costs are never used; latency is only a deterministic tie-breaker.
type ProviderRank struct {
	Rank           int     `json:"rank"`
	Provider       string  `json:"provider"`
	QualityScore   float64 `json:"quality_score"`
	NDCG10         float64 `json:"ndcg10"`
	NDCG10CI95Low  float64 `json:"ndcg10_ci95_low"`
	NDCG10CI95High float64 `json:"ndcg10_ci95_high"`
	MRR            float64 `json:"mrr"`
	Recall10       float64 `json:"recall10"`
	AnswerAccuracy float64 `json:"answer_accuracy"`
	ErrorRate      float64 `json:"error_rate"`
	P95LatencyMS   float64 `json:"p95_latency_ms"`
}

// RankProviders orders single-provider policies strongest-first using a
// quality-first score: (0.45*NDCG10 + 0.20*MRR + 0.20*Recall10 +
// 0.15*AnswerAccuracy) * (1 - ErrorRate). Costs are ignored.
func RankProviders(report *Report) []ProviderRank {
	if report == nil {
		return nil
	}
	ranks := make([]ProviderRank, 0, len(report.Policies))
	for i := range report.Policies {
		pr := &report.Policies[i]
		name := strings.ToLower(strings.TrimSpace(pr.Policy))
		if name == "" || name == PolicyTrellisRouted || name == PolicyOracle {
			continue
		}
		m := pr.Metrics
		errorRate := clampUnit(m.ErrorRate)
		quality := (0.45*clampUnit(m.NDCG10) +
			0.20*clampUnit(m.MRR) +
			0.20*clampUnit(m.Recall10) +
			0.15*clampUnit(m.AnswerAccuracy)) * (1 - errorRate)
		ranks = append(ranks, ProviderRank{
			Provider:       pr.Policy,
			QualityScore:   clampUnit(quality),
			NDCG10:         m.NDCG10,
			NDCG10CI95Low:  m.NDCG10CI95Low,
			NDCG10CI95High: m.NDCG10CI95High,
			MRR:            m.MRR,
			Recall10:       m.Recall10,
			AnswerAccuracy: m.AnswerAccuracy,
			ErrorRate:      m.ErrorRate,
			P95LatencyMS:   m.P95LatencyMS,
		})
	}
	slices.SortStableFunc(ranks, func(a, b ProviderRank) int {
		if a.QualityScore != b.QualityScore {
			if a.QualityScore > b.QualityScore {
				return -1
			}
			return 1
		}
		if a.NDCG10 != b.NDCG10 {
			if a.NDCG10 > b.NDCG10 {
				return -1
			}
			return 1
		}
		if a.MRR != b.MRR {
			if a.MRR > b.MRR {
				return -1
			}
			return 1
		}
		if a.Recall10 != b.Recall10 {
			if a.Recall10 > b.Recall10 {
				return -1
			}
			return 1
		}
		if a.ErrorRate != b.ErrorRate {
			if a.ErrorRate < b.ErrorRate {
				return -1
			}
			return 1
		}
		if a.P95LatencyMS != b.P95LatencyMS {
			if a.P95LatencyMS < b.P95LatencyMS {
				return -1
			}
			return 1
		}
		return strings.Compare(strings.ToLower(a.Provider), strings.ToLower(b.Provider))
	})
	for i := range ranks {
		ranks[i].Rank = i + 1
	}
	return ranks
}

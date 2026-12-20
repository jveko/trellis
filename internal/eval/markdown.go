package eval

import (
	"fmt"
	"slices"
	"strings"
)

// FormatMarkdown renders a deterministic Markdown report with a policy
// comparison table and per-stratum breakdown tables.
func FormatMarkdown(report *Report) string {
	if report == nil {
		return ""
	}
	var b strings.Builder
	b.WriteString("# Trellis Eval Report\n\n")
	fmt.Fprintf(&b, "Cases: %d\n\n", report.Cases)
	fmt.Fprintf(&b, "K: %d\n\n", report.K)

	if len(report.Ranking) > 0 {
		b.WriteString("## Provider Ranking\n\n")
		b.WriteString("| Rank | Provider | Quality Score | NDCG@10 | NDCG@10 CI95 | MRR | Recall@10 | Answer Accuracy | Error Rate | P95 ms |\n")
		b.WriteString("|---:|---|---:|---:|---:|---:|---:|---:|---:|---:|\n")
		for _, r := range report.Ranking {
			fmt.Fprintf(&b, "| %d | %s | %.4f | %.4f | %s | %.4f | %.4f | %.4f | %.4f | %.1f |\n",
				r.Rank, r.Provider, r.QualityScore, r.NDCG10, formatCI(r.NDCG10CI95Low, r.NDCG10CI95High),
				r.MRR, r.Recall10, r.AnswerAccuracy, r.ErrorRate, r.P95LatencyMS)
		}
		b.WriteString("\n")
	}

	b.WriteString("## Policies\n\n")
	b.WriteString("| Policy | Requests | Errors | Error Rate | NDCG@10 | NDCG@10 CI95 | MRR | Recall@10 | Answer Accuracy | Answer Substring | Dup Rate | P50 ms | P95 ms | Cost/Case | Cost/Correct | Oracle Regret | Judge Score |\n")
	b.WriteString("|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|\n")
	for i := range report.Policies {
		pr := &report.Policies[i]
		m := pr.Metrics
		fmt.Fprintf(&b, "| %s | %d | %d | %.4f | %.4f | %s | %.4f | %.4f | %.4f | %.4f | %.4f | %.1f | %.1f | %.4f | %.4f | %.4f | %.4f |\n",
			pr.Policy, m.Requests, m.Errors, m.ErrorRate, m.NDCG10, formatCI(m.NDCG10CI95Low, m.NDCG10CI95High),
			m.MRR, m.Recall10, m.AnswerAccuracy, m.AnswerSubstringAccuracy, m.DuplicateRate,
			m.P50LatencyMS, m.P95LatencyMS, m.CostPerCase, m.CostPerCorrect, m.OracleRegret, m.JudgeScore)
	}

	hasStrata := false
	for i := range report.Policies {
		if len(report.Policies[i].Strata) > 0 {
			hasStrata = true
			break
		}
	}
	if hasStrata {
		b.WriteString("\n## Strata\n")
		for i := range report.Policies {
			pr := &report.Policies[i]
			if len(pr.Strata) == 0 {
				continue
			}
			fmt.Fprintf(&b, "\n### %s\n\n", pr.Policy)
			b.WriteString("| Stratum | Requests | Errors | Error Rate | NDCG@10 | NDCG@10 CI95 | MRR | Recall@10 | Answer Accuracy | Dup Rate | P50 ms | P95 ms |\n")
			b.WriteString("|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|\n")
			names := make([]string, 0, len(pr.Strata))
			for name := range pr.Strata {
				names = append(names, name)
			}
			slices.Sort(names)
			for _, name := range names {
				m := pr.Strata[name]
				fmt.Fprintf(&b, "| %s | %d | %d | %.4f | %.4f | %s | %.4f | %.4f | %.4f | %.4f | %.1f | %.1f |\n",
					name, m.Requests, m.Errors, m.ErrorRate, m.NDCG10, formatCI(m.NDCG10CI95Low, m.NDCG10CI95High),
					m.MRR, m.Recall10, m.AnswerAccuracy, m.DuplicateRate, m.P50LatencyMS, m.P95LatencyMS)
			}
		}
	}
	return b.String()
}

func formatCI(low, high float64) string {
	return fmt.Sprintf("%.4f..%.4f", low, high)
}

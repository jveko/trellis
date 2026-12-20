package eval

import (
	"fmt"
	"math"
	"slices"
	"strings"
)

// Metrics holds the scored metrics for one policy over a case set or stratum.
type Metrics struct {
	Requests                int     `json:"requests"`
	Errors                  int     `json:"errors"`
	ErrorRate               float64 `json:"error_rate"`
	NDCG10                  float64 `json:"ndcg10"`
	NDCG10CI95Low           float64 `json:"ndcg10_ci95_low"`
	NDCG10CI95High          float64 `json:"ndcg10_ci95_high"`
	MRR                     float64 `json:"mrr"`
	Recall10                float64 `json:"recall10"`
	AnswerAccuracy          float64 `json:"answer_accuracy"`
	AnswerSubstringAccuracy float64 `json:"answer_substring_accuracy"`
	AnswerCases             int     `json:"answer_cases,omitempty"`
	DuplicateRate           float64 `json:"duplicate_rate"`
	P50LatencyMS            float64 `json:"p50_latency_ms"`
	P95LatencyMS            float64 `json:"p95_latency_ms"`
	CostPerCase             float64 `json:"cost_per_case"`
	CostPerCorrect          float64 `json:"cost_per_correct"`
	OracleRegret            float64 `json:"oracle_regret"`
	JudgeScore              float64 `json:"judge_score,omitempty"`
	JudgeCases              int     `json:"judge_cases,omitempty"`
}

// PolicyReport is one policy's metrics plus per-stratum breakdowns.
type PolicyReport struct {
	Policy string `json:"policy"`
	Metrics
	Strata map[string]Metrics `json:"strata,omitempty"`
}

// Report is the complete comparison over a case set.
type Report struct {
	Cases    int            `json:"cases"`
	K        int            `json:"k"`
	Policies []PolicyReport `json:"policies"`
	Ranking  []ProviderRank `json:"ranking,omitempty"`
}

// ComputeReport scores observations against cases. Single-provider policies
// are derived from observed provider labels; trellis_routed and oracle are
// always included. Oracle is synthesized per case from the highest-quality
// single-provider observation with no latency or cost.
func ComputeReport(cases []Case, observations []Observation, costs map[string]float64) (*Report, error) {
	caseIndex := make(map[string]int, len(cases))
	for i := range cases {
		id := cases[i].ID
		if strings.TrimSpace(id) == "" {
			return nil, fmt.Errorf("case %d: id is required", i)
		}
		if _, dup := caseIndex[id]; dup {
			return nil, fmt.Errorf("duplicate case id %q", id)
		}
		caseIndex[id] = i
	}

	normalizedCosts := make(map[string]float64, len(costs))
	for name, cost := range costs {
		key := normalizePolicyName(name)
		if key != "" {
			normalizedCosts[key] = cost
		}
	}

	obsByPolicy := make(map[string]map[string]Observation)
	type obsKey struct {
		caseID   string
		provider string
	}
	seenObs := make(map[obsKey]struct{})
	singleSet := make(map[string]struct{})
	for i, raw := range observations {
		policy := normalizePolicyName(raw.Provider)
		if policy == "" {
			return nil, fmt.Errorf("observation %d: provider is required", i)
		}
		if strings.TrimSpace(raw.CaseID) == "" {
			return nil, fmt.Errorf("observation %d: case_id is required", i)
		}
		if _, ok := caseIndex[raw.CaseID]; !ok {
			return nil, fmt.Errorf("observation %d: unknown case_id %q", i, raw.CaseID)
		}
		key := obsKey{caseID: raw.CaseID, provider: policy}
		if _, dup := seenObs[key]; dup {
			return nil, fmt.Errorf("duplicate observation for case %q provider %q", raw.CaseID, policy)
		}
		seenObs[key] = struct{}{}
		if policy == PolicyOracle {
			continue
		}
		raw.Provider = policy
		byCase := obsByPolicy[policy]
		if byCase == nil {
			byCase = make(map[string]Observation)
			obsByPolicy[policy] = byCase
		}
		byCase[raw.CaseID] = raw
		if policy != PolicyTrellisRouted {
			singleSet[policy] = struct{}{}
		}
	}

	singleNames := make([]string, 0, len(singleSet))
	for name := range singleSet {
		singleNames = append(singleNames, name)
	}
	slices.Sort(singleNames)

	policyNames := make([]string, 0, len(singleNames)+2)
	policyNames = append(policyNames, singleNames...)
	policyNames = append(policyNames, PolicyTrellisRouted)

	// Per-case quality for every single provider and the routed policy.
	qualities := make(map[string][]float64, len(policyNames))
	for _, name := range policyNames {
		q := make([]float64, len(cases))
		byCase := obsByPolicy[name]
		for i, c := range cases {
			obs, ok := byCase[c.ID]
			q[i] = caseQuality(c, obs, ok)
		}
		qualities[name] = q
	}

	bestSingle := make([]float64, len(cases))
	for i := range cases {
		best := 0.0
		for _, name := range singleNames {
			if q := qualities[name][i]; q > best {
				best = q
			}
		}
		bestSingle[i] = best
	}

	// Synthesize the per-case oracle observation from the first (sorted)
	// single provider achieving the highest quality.
	oracleByCase := make(map[string]Observation)
	oracleQuality := make([]float64, len(cases))
	for i, c := range cases {
		bestQ := 0.0
		found := false
		var chosen Observation
		chosenProvider := ""
		for _, name := range singleNames {
			obs, ok := obsByPolicy[name][c.ID]
			if !ok || obs.Error != "" {
				continue
			}
			q := qualities[name][i]
			if !found || q > bestQ {
				found = true
				bestQ = q
				chosen = obs
				chosenProvider = name
			}
		}
		oracleQuality[i] = bestQ
		if found {
			chosen.Provider = PolicyOracle
			chosen.ProviderUsed = chosenProvider
			chosen.JudgeScore = nil
			chosen.JudgeError = ""
			oracleByCase[c.ID] = chosen
		}
	}
	obsByPolicy[PolicyOracle] = oracleByCase
	qualities[PolicyOracle] = oracleQuality

	policyNames = append(policyNames, PolicyOracle)

	strataIndices := make(map[string][]int)
	for i := range cases {
		name := stratumName(cases[i])
		strataIndices[name] = append(strataIndices[name], i)
	}
	strataNames := make([]string, 0, len(strataIndices))
	for name := range strataIndices {
		strataNames = append(strataNames, name)
	}
	slices.Sort(strataNames)

	allIndices := make([]int, len(cases))
	for i := range allIndices {
		allIndices[i] = i
	}

	report := &Report{
		Cases:    len(cases),
		K:        MetricK,
		Policies: make([]PolicyReport, 0, len(policyNames)),
	}
	for _, name := range policyNames {
		scorer := policyScorer{
			name:     name,
			obs:      obsByPolicy[name],
			quality:  qualities[name],
			costs:    normalizedCosts,
			isOracle: name == PolicyOracle,
		}
		pr := PolicyReport{
			Policy:  name,
			Metrics: computeMetrics(scorer, allIndices, cases, bestSingle),
		}
		if len(strataNames) > 0 {
			pr.Strata = make(map[string]Metrics, len(strataNames))
			for _, stratum := range strataNames {
				pr.Strata[stratum] = computeMetrics(scorer, strataIndices[stratum], cases, bestSingle)
			}
		}
		report.Policies = append(report.Policies, pr)
	}
	report.Ranking = RankProviders(report)
	return report, nil
}

type policyScorer struct {
	name     string
	obs      map[string]Observation
	quality  []float64
	costs    map[string]float64
	isOracle bool
}

func computeMetrics(scorer policyScorer, indices []int, cases []Case, bestSingle []float64) Metrics {
	var m Metrics
	if len(indices) == 0 {
		return m
	}

	latencies := make([]float64, 0, len(indices))
	totalCost := 0.0
	correctCases := 0

	var ndcgSum, ndcgSq, mrrSum, recallSum, dupSum, regretSum float64
	answerCases, answerHits, substringHits := 0, 0, 0
	judgeSum := 0.0
	judgeCases := 0

	for _, i := range indices {
		c := cases[i]
		obs, ok := scorer.obs[c.ID]
		successful := ok && obs.Error == ""
		if scorer.isOracle {
			m.Requests++
		} else if ok {
			m.Requests++
			latencies = append(latencies, obs.LatencyMS)
			totalCost += observationCost(scorer.name, obs, scorer.costs)
			if obs.Error != "" {
				m.Errors++
			}
		}

		ndcgValue := 0.0
		if successful {
			ndcgValue = NDCG(obs.Items, c.GoldURLs, MetricK)
			ndcgSum += ndcgValue
			mrrSum += MRR(obs.Items, c.GoldURLs)
			recallSum += RecallAtK(obs.Items, c.GoldURLs, MetricK)
			dupSum += DuplicateRate(obs.Items)
		}
		ndcgSq += ndcgValue * ndcgValue
		if scorer.quality[i] > 0 {
			correctCases++
		}

		if NormalizeAnswer(c.GoldAnswer) != "" {
			answerCases++
			if successful {
				if AnswerCorrect(obs.Answer, c.GoldAnswer) {
					answerHits++
				}
				if AnswerSubstringCorrect(obs.Answer, c.GoldAnswer) {
					substringHits++
				}
			}
		}

		if successful && !scorer.isOracle && obs.JudgeScore != nil {
			if score := *obs.JudgeScore; !math.IsNaN(score) && !math.IsInf(score, 0) {
				judgeSum += clampUnit(score)
				judgeCases++
			}
		}

		if !scorer.isOracle {
			if diff := bestSingle[i] - scorer.quality[i]; diff > 0 {
				regretSum += diff
			}
		}
	}

	n := float64(len(indices))
	m.ErrorRate = ratio(m.Errors, m.Requests)
	m.NDCG10 = ndcgSum / n
	m.NDCG10CI95Low, m.NDCG10CI95High = ndcgCI95(ndcgSum, ndcgSq, len(indices))
	m.MRR = mrrSum / n
	m.Recall10 = recallSum / n
	m.DuplicateRate = dupSum / n
	m.JudgeCases = judgeCases
	if judgeCases > 0 {
		m.JudgeScore = judgeSum / float64(judgeCases)
	}
	m.AnswerCases = answerCases
	if answerCases > 0 {
		m.AnswerAccuracy = float64(answerHits) / float64(answerCases)
		m.AnswerSubstringAccuracy = float64(substringHits) / float64(answerCases)
	}
	if len(latencies) > 0 {
		m.P50LatencyMS = Percentile(latencies, 50)
		m.P95LatencyMS = Percentile(latencies, 95)
	}
	if !scorer.isOracle {
		m.CostPerCase = totalCost / n
		if correctCases > 0 {
			m.CostPerCorrect = totalCost / float64(correctCases)
		}
		m.OracleRegret = regretSum / n
	}
	return m
}

func observationCost(policy string, obs Observation, costs map[string]float64) float64 {
	if policy == PolicyOracle {
		return 0
	}
	if policy == PolicyTrellisRouted {
		if used := normalizePolicyName(obs.ProviderUsed); used != "" {
			if cost, ok := costs[used]; ok {
				return cost
			}
		}
	}
	if cost, ok := costs[policy]; ok {
		return cost
	}
	if used := normalizePolicyName(obs.ProviderUsed); used != "" {
		if cost, ok := costs[used]; ok {
			return cost
		}
	}
	return 0
}

func caseQuality(c Case, obs Observation, ok bool) float64 {
	if !ok || obs.Error != "" {
		return 0
	}
	if NormalizeAnswer(c.GoldAnswer) != "" && AnswerCorrect(obs.Answer, c.GoldAnswer) {
		return 1
	}
	return NDCG(obs.Items, c.GoldURLs, MetricK)
}

func ratio(part, total int) float64 {
	if total <= 0 {
		return 0
	}
	return float64(part) / float64(total)
}

func stratumName(c Case) string {
	name := strings.TrimSpace(c.Stratum)
	if name == "" {
		return "default"
	}
	return name
}

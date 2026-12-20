// Package eval provides offline scoring and a bake-off harness for Trellis
// search providers. Scoring is pure and deterministic over JSONL cases and
// observations so recorded runs can be replayed without network access.
package eval

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/jveko/trellis/internal/provider"
)

const (
	// MetricK is the ranking cutoff used by the report's NDCG10, Recall10,
	// and per-case quality metrics.
	MetricK = 10
	// PolicyTrellisRouted is the policy label for the Trellis aggregator.
	PolicyTrellisRouted = "trellis_routed"
	// PolicyOracle is the policy label for the per-case best-provider oracle.
	PolicyOracle = "oracle"

	defaultMaxResults = 10
	minMaxResults     = 1
	maxMaxResults     = 20
	defaultGrade      = 1
	minGrade          = 0
	maxGrade          = 3

	maxJSONLLineBytes = 4 << 20
)

// GoldURL is one graded relevant URL for a case. Grade ranges 0..3 and
// defaults to 1 when omitted from JSON.
type GoldURL struct {
	URL   string `json:"url"`
	Grade int    `json:"grade"`
}

// UnmarshalJSON applies the default grade and clamps explicit grades to 0..3.
func (g *GoldURL) UnmarshalJSON(data []byte) error {
	var raw struct {
		URL   string `json:"url"`
		Grade *int   `json:"grade"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	grade := defaultGrade
	if raw.Grade != nil {
		grade = *raw.Grade
	}
	g.URL = raw.URL
	g.Grade = clampInt(grade, minGrade, maxGrade)
	return nil
}

// Case is one evaluation query with optional gold labels. MaxResults defaults
// to 10 and is clamped to 1..20.
type Case struct {
	ID             string    `json:"id"`
	Query          string    `json:"query"`
	Stratum        string    `json:"stratum,omitempty"`
	GoldURLs       []GoldURL `json:"gold_urls,omitempty"`
	GoldAnswer     string    `json:"gold_answer,omitempty"`
	FreshnessClass string    `json:"freshness_class,omitempty"`
	MaxResults     int       `json:"max_results,omitempty"`

	// maxResultsSet records whether JSON supplied max_results, letting the
	// CLI apply its -k default only to cases that omitted the field.
	maxResultsSet bool
}

// UnmarshalJSON applies the default and clamp for max_results.
func (c *Case) UnmarshalJSON(data []byte) error {
	var raw struct {
		ID             string    `json:"id"`
		Query          string    `json:"query"`
		Stratum        string    `json:"stratum"`
		GoldURLs       []GoldURL `json:"gold_urls"`
		GoldAnswer     string    `json:"gold_answer"`
		FreshnessClass string    `json:"freshness_class"`
		MaxResults     *int      `json:"max_results"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	c.ID = raw.ID
	c.Query = raw.Query
	c.Stratum = raw.Stratum
	c.GoldURLs = raw.GoldURLs
	c.GoldAnswer = raw.GoldAnswer
	c.FreshnessClass = raw.FreshnessClass
	c.MaxResults = defaultMaxResults
	c.maxResultsSet = false
	if raw.MaxResults != nil {
		c.MaxResults = clampInt(*raw.MaxResults, minMaxResults, maxMaxResults)
		c.maxResultsSet = true
	}
	return nil
}

// MaxResultsExplicit reports whether JSON supplied max_results for this case.
func (c Case) MaxResultsExplicit() bool { return c.maxResultsSet }

// Observation is one provider or policy result for one case. Provider is the
// policy label: a provider name or trellis_routed. ProviderUsed optionally
// records which upstream provider the routed policy selected (for cost replay).
type Observation struct {
	CaseID       string                  `json:"case_id"`
	Provider     string                  `json:"provider"`
	Items        []provider.SearchResult `json:"items"`
	Answer       string                  `json:"answer,omitempty"`
	LatencyMS    float64                 `json:"latency_ms"`
	Error        string                  `json:"error,omitempty"`
	Timestamp    time.Time               `json:"timestamp"`
	ProviderUsed string                  `json:"provider_used,omitempty"`
	// JudgeScore is the optional LLM judge score in 0..1 for a non-error
	// observation. JudgeError records a failed judge call without discarding
	// the observation.
	JudgeScore *float64 `json:"judge_score,omitempty"`
	JudgeError string   `json:"judge_error,omitempty"`
}

// ErrNoCases reports an empty case file or stream.
var ErrNoCases = errors.New("no cases found")

// LoadCases reads JSONL cases from r, validating required fields, applying
// defaults/clamps, and rejecting duplicate or blank ids.
func LoadCases(r io.Reader) ([]Case, error) {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 64*1024), maxJSONLLineBytes)

	cases := make([]Case, 0)
	seen := make(map[string]struct{})
	lineNo := 0
	for scanner.Scan() {
		lineNo++
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var c Case
		if err := json.Unmarshal([]byte(line), &c); err != nil {
			return nil, fmt.Errorf("case line %d: %w", lineNo, err)
		}
		if err := validateCase(&c); err != nil {
			return nil, fmt.Errorf("case line %d: %w", lineNo, err)
		}
		if _, dup := seen[c.ID]; dup {
			return nil, fmt.Errorf("case line %d: duplicate id %q", lineNo, c.ID)
		}
		seen[c.ID] = struct{}{}
		cases = append(cases, c)
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("read cases: %w", err)
	}
	if len(cases) == 0 {
		return nil, ErrNoCases
	}
	return cases, nil
}

func validateCase(c *Case) error {
	if strings.TrimSpace(c.ID) == "" {
		return errors.New("id is required")
	}
	if strings.TrimSpace(c.Query) == "" {
		return errors.New("query is required")
	}
	if c.MaxResults == 0 {
		c.MaxResults = defaultMaxResults
	}
	c.MaxResults = clampInt(c.MaxResults, minMaxResults, maxMaxResults)
	for i := range c.GoldURLs {
		if strings.TrimSpace(c.GoldURLs[i].URL) == "" {
			return fmt.Errorf("gold_urls[%d]: url is required", i)
		}
		c.GoldURLs[i].Grade = clampInt(c.GoldURLs[i].Grade, minGrade, maxGrade)
	}
	return nil
}

// LoadObservations reads JSONL observations from r, validating required fields
// and rejecting duplicate (case, provider) pairs.
func LoadObservations(r io.Reader) ([]Observation, error) {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 64*1024), maxJSONLLineBytes)

	observations := make([]Observation, 0)
	type key struct {
		caseID   string
		provider string
	}
	seen := make(map[key]struct{})
	lineNo := 0
	for scanner.Scan() {
		lineNo++
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var obs Observation
		if err := json.Unmarshal([]byte(line), &obs); err != nil {
			return nil, fmt.Errorf("observation line %d: %w", lineNo, err)
		}
		if strings.TrimSpace(obs.CaseID) == "" {
			return nil, fmt.Errorf("observation line %d: case_id is required", lineNo)
		}
		providerName := normalizePolicyName(obs.Provider)
		if providerName == "" {
			return nil, fmt.Errorf("observation line %d: provider is required", lineNo)
		}
		obs.Provider = providerName
		k := key{caseID: obs.CaseID, provider: providerName}
		if _, dup := seen[k]; dup {
			return nil, fmt.Errorf("observation line %d: duplicate observation for case %q provider %q", lineNo, obs.CaseID, providerName)
		}
		seen[k] = struct{}{}
		observations = append(observations, obs)
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("read observations: %w", err)
	}
	return observations, nil
}

// WriteObservationsJSONL writes one compact JSON observation per line. Nil
// item slices are emitted as empty arrays.
func WriteObservationsJSONL(w io.Writer, observations []Observation) error {
	buffered := bufio.NewWriter(w)
	for _, obs := range observations {
		if obs.Items == nil {
			obs.Items = []provider.SearchResult{}
		}
		data, err := json.Marshal(obs)
		if err != nil {
			return fmt.Errorf("encode observation %q/%q: %w", obs.CaseID, obs.Provider, err)
		}
		if _, err := buffered.Write(data); err != nil {
			return err
		}
		if err := buffered.WriteByte('\n'); err != nil {
			return err
		}
	}
	return buffered.Flush()
}

func normalizePolicyName(name string) string {
	return strings.ToLower(strings.TrimSpace(name))
}

func clampInt(value, minValue, maxValue int) int {
	if value < minValue {
		return minValue
	}
	if value > maxValue {
		return maxValue
	}
	return value
}

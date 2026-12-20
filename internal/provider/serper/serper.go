// Package serper implements the Serper search provider.
package serper

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/jveko/trellis/internal/health"
	"github.com/jveko/trellis/internal/keypool"
	"github.com/jveko/trellis/internal/provider"
)

const (
	// DefaultBaseURL is the production Serper API endpoint.
	DefaultBaseURL    = "https://google.serper.dev"
	defaultMaxResults = 10
	maxResultsLimit   = 20
	searchMaxAttempts = 3
)

// Config configures a Serper provider.
type Config struct {
	APIKeys       []string
	BaseURL       string
	Client        *http.Client
	ReenableAfter time.Duration
	Keys          *keypool.Pool
	Breaker       *health.CircuitBreaker
}

// Provider queries the Serper search APIs.
type Provider struct {
	baseURL string
	client  *http.Client
	keys    *keypool.Pool
	breaker *health.CircuitBreaker
}

// New builds a Serper provider from cfg.
func New(cfg Config) *Provider {
	base := strings.TrimRight(cfg.BaseURL, "/")
	if base == "" {
		base = DefaultBaseURL
	}
	client := cfg.Client
	if client == nil {
		client = provider.NewHTTPClient()
	}
	pool := cfg.Keys
	if pool == nil {
		pool = keypool.NewWithReenable(cfg.APIKeys, cfg.ReenableAfter)
	}
	breaker := cfg.Breaker
	if breaker == nil {
		breaker = health.NewCircuitBreaker()
	}
	return &Provider{
		baseURL: base,
		client:  client,
		keys:    pool,
		breaker: breaker,
	}
}

// Name returns the provider name.
func (p *Provider) Name() string { return "serper" }

// Capabilities returns the product capabilities Serper supports.
func (p *Provider) Capabilities() provider.Capabilities {
	return provider.Capabilities{provider.CapSearch}
}

// AvailableKeys reports how many API keys are currently ready.
func (p *Provider) AvailableKeys() int { return p.keys.Available() }

// CircuitState returns the provider's circuit breaker state.
func (p *Provider) CircuitState() string { return p.breaker.State() }

type searchRequest struct {
	Query       string `json:"q"`
	Country     string `json:"gl,omitempty"`
	Num         int    `json:"num"`
	Autocorrect *bool  `json:"autocorrect,omitempty"`
	TBS         string `json:"tbs,omitempty"`
}

type searchResponse struct {
	Organic        []searchItem   `json:"organic"`
	News           []searchItem   `json:"news"`
	KnowledgeGraph knowledgeGraph `json:"knowledgeGraph"`
	AnswerBox      answerBox      `json:"answerBox"`
}

type searchItem struct {
	Title   string `json:"title"`
	Link    string `json:"link"`
	Snippet string `json:"snippet"`
	Date    string `json:"date"`
}

type knowledgeGraph struct {
	Description string `json:"description"`
}

type answerBox struct {
	Snippet string `json:"snippet"`
}

// Search performs a Serper web or news search.
func (p *Provider) Search(ctx context.Context, q provider.SearchQuery) (provider.SearchOutput, error) {
	newsMode := serperNewsMode(q)
	path := "/search"
	if newsMode {
		path = "/news"
	}
	var autocorrect *bool
	if q.ExactMatch {
		disabled := false
		autocorrect = &disabled
	}
	payload := searchRequest{
		Query:       q.Query,
		Country:     strings.ToLower(provider.CountryCode(q.Country)),
		Num:         serperNum(q.MaxResults),
		Autocorrect: autocorrect,
		TBS:         serperTBS(q),
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return provider.SearchOutput{}, fmt.Errorf("serper: encode request: %w", err)
	}
	var resp searchResponse
	err = provider.DoWithKeysOpts(ctx, p.Name(), p.client, p.keys, provider.DoOptions{
		MaxAttempts:       searchMaxAttempts,
		Breaker:           p.breaker,
		ForbiddenTerminal: true,
		AuthFailure:       serperAuthFailure,
		DefaultCooldown:   time.Second,
	}, func(ctx context.Context, key string) (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.baseURL+path, bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		req.Header.Set("X-API-KEY", key)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json")
		return req, nil
	}, &resp)
	if err != nil {
		return provider.SearchOutput{}, err
	}
	items := resp.Organic
	if newsMode {
		items = resp.News
	}
	results := make([]provider.SearchResult, 0, len(items))
	citations := make([]provider.Citation, 0, len(items))
	for _, item := range items {
		results = append(results, provider.SearchResult{
			Title:     item.Title,
			URL:       item.Link,
			Snippet:   item.Snippet,
			Published: item.Date,
			Provider:  p.Name(),
			Source:    "web",
		})
		if item.Link != "" {
			citations = append(citations, provider.Citation{
				Title: item.Title,
				URL:   item.Link,
			})
		}
	}
	var answer string
	if q.IncludeAnswer {
		answer = strings.TrimSpace(resp.AnswerBox.Snippet)
		if answer == "" {
			answer = strings.TrimSpace(resp.KnowledgeGraph.Description)
		}
	}
	return provider.SearchOutput{
		Results:   results,
		Answer:    answer,
		Citations: citations,
	}, nil
}

func serperNewsMode(q provider.SearchQuery) bool {
	mode := strings.ToLower(strings.TrimSpace(q.Mode))
	intent := strings.ToLower(strings.TrimSpace(q.Intent))
	if mode == "news" || intent == "news" || intent == "status" {
		return true
	}
	for _, source := range q.Sources {
		if strings.EqualFold(strings.TrimSpace(source), "news") {
			return true
		}
	}
	return false
}

func serperNum(n int) int {
	if n <= 0 {
		return defaultMaxResults
	}
	if n > maxResultsLimit {
		return maxResultsLimit
	}
	return n
}

func serperTBS(q provider.SearchQuery) string {
	switch strings.ToLower(strings.TrimSpace(q.TimeRange)) {
	case "day":
		return "qdr:d"
	case "week":
		return "qdr:w"
	case "month":
		return "qdr:m"
	case "year":
		return "qdr:y"
	}
	from := serperDate(provider.ValidDate(q.FromDate))
	to := serperDate(provider.ValidDate(q.ToDate))
	if from == "" || to == "" {
		return ""
	}
	return "cdr:1,cd_min:" + from + ",cd_max:" + to
}

func serperDate(iso string) string {
	if iso == "" {
		return ""
	}
	t, err := time.Parse("2006-01-02", iso)
	if err != nil {
		return ""
	}
	return t.Format("01/02/2006")
}

func serperAuthFailure(status int, body []byte) bool {
	if status != http.StatusForbidden {
		return false
	}
	return strings.Contains(strings.ToLower(string(body)), "unauthorized")
}

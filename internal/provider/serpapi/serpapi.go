// Package serpapi implements the SerpAPI Google search provider.
package serpapi

import (
	"context"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/jveko/trellis/internal/health"
	"github.com/jveko/trellis/internal/keypool"
	"github.com/jveko/trellis/internal/provider"
)

const (
	// DefaultBaseURL is the production SerpAPI endpoint.
	DefaultBaseURL    = "https://serpapi.com"
	defaultMaxResults = 10
	maxResultsCap     = 20
	pageSize          = 10
	searchMaxAttempts = 3
)

// Config configures a SerpAPI provider.
type Config struct {
	APIKeys       []string
	BaseURL       string
	Client        *http.Client
	ReenableAfter time.Duration
	Keys          *keypool.Pool
	Breaker       *health.CircuitBreaker
}

// Provider queries the SerpAPI search API.
type Provider struct {
	baseURL string
	client  *http.Client
	keys    *keypool.Pool
	breaker *health.CircuitBreaker
}

// New builds a SerpAPI provider from cfg.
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
func (p *Provider) Name() string { return "serpapi" }

// Capabilities returns the product capabilities SerpAPI supports.
func (p *Provider) Capabilities() provider.Capabilities {
	return provider.Capabilities{provider.CapSearch}
}

// AvailableKeys reports how many API keys are currently ready.
func (p *Provider) AvailableKeys() int { return p.keys.Available() }

// CircuitState returns the provider's circuit breaker state.
func (p *Provider) CircuitState() string { return p.breaker.State() }

type searchResponse struct {
	SearchMetadata struct {
		Status string `json:"status"`
	} `json:"search_metadata"`
	Error          string         `json:"error"`
	AnswerBox      answerBox      `json:"answer_box"`
	KnowledgeGraph knowledgeGraph `json:"knowledge_graph"`
	OrganicResults []resultItem   `json:"organic_results"`
	NewsResults    []resultItem   `json:"news_results"`
}

type answerBox struct {
	Snippet string `json:"snippet"`
	Result  string `json:"result"`
	Answer  string `json:"answer"`
	Title   string `json:"title"`
	Link    string `json:"link"`
}

type knowledgeGraph struct {
	Description string `json:"description"`
	Title       string `json:"title"`
}

type resultItem struct {
	Title       string `json:"title"`
	Link        string `json:"link"`
	Snippet     string `json:"snippet"`
	Date        string `json:"date"`
	PublishedAt string `json:"published_at"`
	ISODate     string `json:"iso_date"`
	Source      string `json:"source"`
	Author      string `json:"author"`
	Position    int    `json:"position"`
}

func serpapiQuotaTerminal(status int, body []byte) bool {
	if status != http.StatusTooManyRequests {
		return false
	}
	return strings.Contains(strings.ToLower(string(body)), "run out of searches")
}

func isNewsQuery(q provider.SearchQuery) bool {
	mode := strings.ToLower(strings.TrimSpace(q.Mode))
	intent := strings.ToLower(strings.TrimSpace(q.Intent))
	return mode == "news" || intent == "news" || intent == "status"
}

func serpapiDate(raw string) string {
	valid := provider.ValidDate(raw)
	if valid == "" {
		return ""
	}
	t, err := time.Parse("2006-01-02", valid)
	if err != nil {
		return ""
	}
	return t.Format("01/02/2006")
}

func serpapiQuery(q provider.SearchQuery, start int) url.Values {
	values := url.Values{}
	values.Set("engine", "google")
	values.Set("q", q.Query)
	values.Set("output", "json")
	values.Set("start", strconv.Itoa(start))
	if code := provider.CountryCode(q.Country); code != "" {
		values.Set("gl", strings.ToLower(code))
	}
	if isNewsQuery(q) {
		values.Set("tbm", "nws")
	}
	switch strings.ToLower(strings.TrimSpace(q.TimeRange)) {
	case "day":
		values.Set("tbs", "qdr:d")
	case "week":
		values.Set("tbs", "qdr:w")
	case "month":
		values.Set("tbs", "qdr:m")
	case "year":
		values.Set("tbs", "qdr:y")
	}
	if !values.Has("tbs") {
		from := serpapiDate(q.FromDate)
		to := serpapiDate(q.ToDate)
		if from != "" && to != "" {
			values.Set("tbs", "cdr:1,cd_min:"+from+",cd_max:"+to)
		}
	}
	if q.ExactMatch {
		values.Set("nfpr", "1")
	}
	return values
}

func (p *Provider) searchPage(ctx context.Context, q provider.SearchQuery, start int) (searchResponse, error) {
	query := serpapiQuery(q, start).Encode()
	endpoint := p.baseURL + "/search?" + query
	var resp searchResponse
	err := provider.DoWithKeysOpts(ctx, p.Name(), p.client, p.keys, provider.DoOptions{
		MaxAttempts:       searchMaxAttempts,
		Breaker:           p.breaker,
		ForbiddenTerminal: true,
		DefaultCooldown:   time.Second,
		RateLimitTerminal: serpapiQuotaTerminal,
	}, func(ctx context.Context, key string) (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint+"&api_key="+url.QueryEscape(key), nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Accept", "application/json")
		return req, nil
	}, &resp)
	if err != nil {
		return searchResponse{}, err
	}
	return resp, nil
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}

// Search performs a SerpAPI Google search.
func (p *Provider) Search(ctx context.Context, q provider.SearchQuery) (provider.SearchOutput, error) {
	target := q.MaxResults
	if target <= 0 {
		target = defaultMaxResults
	}
	if target > maxResultsCap {
		target = maxResultsCap
	}
	pages := 1
	if target > pageSize {
		pages = 2
	}

	results := make([]provider.SearchResult, 0, target)
	citations := make([]provider.Citation, 0, target)
	seen := make(map[string]struct{}, target)
	var ans answerBox
	var kg knowledgeGraph

	for page := range pages {
		resp, err := p.searchPage(ctx, q, page*pageSize)
		if err != nil {
			return provider.SearchOutput{}, err
		}
		if strings.EqualFold(strings.TrimSpace(resp.SearchMetadata.Status), "error") {
			msg := strings.TrimSpace(resp.Error)
			if msg == "" {
				msg = "search status Error"
			}
			return provider.SearchOutput{}, &provider.HTTPError{
				Provider:  p.Name(),
				Status:    0,
				Body:      msg,
				Retryable: true,
			}
		}
		if page == 0 {
			ans = resp.AnswerBox
			kg = resp.KnowledgeGraph
		}
		add := func(item resultItem, source string) bool {
			if len(results) >= target {
				return false
			}
			if item.Link != "" {
				if _, dup := seen[item.Link]; dup {
					return true
				}
				seen[item.Link] = struct{}{}
			}
			results = append(results, provider.SearchResult{
				Title:     item.Title,
				URL:       item.Link,
				Snippet:   item.Snippet,
				Published: firstNonEmpty(item.Date, item.PublishedAt, item.ISODate),
				Author:    item.Author,
				Provider:  p.Name(),
				Source:    source,
			})
			if item.Link != "" {
				citations = append(citations, provider.Citation{
					Title: item.Title,
					URL:   item.Link,
				})
			}
			return true
		}
		for _, item := range resp.OrganicResults {
			if !add(item, "web") {
				break
			}
		}
		for _, item := range resp.NewsResults {
			if !add(item, "news") {
				break
			}
		}
	}

	answer := ""
	if q.IncludeAnswer {
		answer = firstNonEmpty(ans.Snippet, ans.Result, ans.Answer)
	}
	if answer == "" {
		answer = kg.Description
	}

	return provider.SearchOutput{
		Results:   results,
		Answer:    answer,
		Citations: citations,
	}, nil
}

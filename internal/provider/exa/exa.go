// Package exa implements the Exa search and extract provider.
package exa

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/jveko/trellis/internal/health"
	"github.com/jveko/trellis/internal/keypool"
	"github.com/jveko/trellis/internal/provider"
)

const (
	// DefaultBaseURL is the production Exa API endpoint.
	DefaultBaseURL         = "https://api.exa.ai"
	defaultMaxResults      = 10
	maxSearchResults       = 100
	defaultMaxChars        = 8000
	maxTextCharacters      = 5_000_000
	truncationProbeExtra   = 16
	searchContentMaxChars  = 10000
	searchMaxAttempts      = 3
	extractMaxAttempts     = 2
	keyBudgetCooldown      = 60 * time.Second
	maxAnswerResponseBytes = 8 << 20
)

// Config configures an Exa provider.
type Config struct {
	APIKeys       []string
	BaseURL       string
	Client        *http.Client
	ReenableAfter time.Duration
	Keys          *keypool.Pool
	Breaker       *health.CircuitBreaker
	Logger        *slog.Logger
}

// Provider queries the Exa search and contents APIs.
type Provider struct {
	baseURL string
	client  *http.Client
	keys    *keypool.Pool
	breaker *health.CircuitBreaker
	logger  *slog.Logger
}

// New builds an Exa provider from cfg.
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
		logger:  cfg.Logger,
	}
}

// Name returns the provider name.
func (p *Provider) Name() string { return "exa" }

// ReportsTargetStatus reports that Exa contents status errors reject target
// HTTP error responses itself.
func (p *Provider) ReportsTargetStatus() bool { return true }

// Capabilities returns the product capabilities Exa supports.
func (p *Provider) Capabilities() provider.Capabilities {
	return provider.Capabilities{
		provider.CapSearch,
		provider.CapExtract,
		provider.CapAnswer,
	}
}

// AvailableKeys reports how many API keys are currently ready.
func (p *Provider) AvailableKeys() int { return p.keys.Available() }

// CircuitState returns the provider's circuit breaker state.
func (p *Provider) CircuitState() string { return p.breaker.State() }

type textContents struct {
	MaxCharacters int `json:"maxCharacters"`
}

type searchContents struct {
	Highlights  bool          `json:"highlights"`
	Text        *textContents `json:"text,omitempty"`
	MaxAgeHours *int          `json:"maxAgeHours,omitempty"`
}

type searchRequest struct {
	Query              string         `json:"query"`
	NumResults         int            `json:"numResults"`
	Type               string         `json:"type,omitempty"`
	Category           string         `json:"category,omitempty"`
	Contents           searchContents `json:"contents"`
	IncludeDomains     []string       `json:"includeDomains,omitempty"`
	ExcludeDomains     []string       `json:"excludeDomains,omitempty"`
	StartPublishedDate string         `json:"startPublishedDate,omitempty"`
	EndPublishedDate   string         `json:"endPublishedDate,omitempty"`
	UserLocation       string         `json:"userLocation,omitempty"`
}

type searchResponse struct {
	Results []searchItem `json:"results"`
}

type searchItem struct {
	Title         string   `json:"title"`
	URL           string   `json:"url"`
	Text          string   `json:"text"`
	Highlights    []string `json:"highlights"`
	PublishedDate string   `json:"publishedDate"`
	Author        string   `json:"author"`
}

// Search performs an Exa web search.
func (p *Provider) Search(ctx context.Context, q provider.SearchQuery) (provider.SearchOutput, error) {
	numResults := q.MaxResults
	if numResults <= 0 {
		numResults = defaultMaxResults
	}
	if numResults > maxSearchResults {
		numResults = maxSearchResults
	}
	category := ""
	freshness := q.Mode == "news" || q.Intent == "news" || q.Intent == "status"
	if freshness {
		category = "news"
	}
	searchType := exaSearchType(q.SearchDepth, freshness, q.ForceFresh)
	contents := searchContents{Highlights: true}
	if q.IncludeContent {
		contents.Text = &textContents{MaxCharacters: searchContentMaxChars}
	}
	if searchType != "lite" && (freshness || q.ForceFresh) {
		var zero int
		contents.MaxAgeHours = &zero
	}
	startPublishedDate := exaPublishedDate(q.FromDate, false)
	if startPublishedDate == "" {
		if relative := exaTimeRangeStart(q.TimeRange, time.Now().UTC()); relative != "" {
			startPublishedDate = relative
		}
	}
	userLocation := provider.CountryCode(q.Country)
	payload := searchRequest{
		Query:              q.Query,
		NumResults:         numResults,
		Type:               searchType,
		Category:           category,
		Contents:           contents,
		IncludeDomains:     q.IncludeDomains,
		ExcludeDomains:     q.ExcludeDomains,
		StartPublishedDate: startPublishedDate,
		EndPublishedDate:   exaPublishedDate(q.ToDate, true),
		UserLocation:       userLocation,
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return provider.SearchOutput{}, fmt.Errorf("exa: encode request: %w", err)
	}
	// /answer is independent of /search; run it alongside the search so the
	// combined latency stays inside blend soft deadlines.
	var (
		answerCh     chan answerOutcome
		cancelAnswer context.CancelFunc
	)
	if q.IncludeAnswer {
		answerCtx, cancel := context.WithCancel(ctx)
		cancelAnswer = cancel
		defer cancel()
		answerCh = make(chan answerOutcome, 1)
		go func() {
			answer, citations, err := p.answer(answerCtx, q.Query, userLocation)
			answerCh <- answerOutcome{answer: answer, citations: citations, err: err}
		}()
	}
	var resp searchResponse
	err = provider.DoWithKeysOpts(ctx, p.Name(), p.client, p.keys, provider.DoOptions{
		Logger:            p.logger,
		MaxAttempts:       searchMaxAttempts,
		Breaker:           p.breaker,
		ForbiddenTerminal: true,
		AuthFailure:       exaAuthFailure,
		KeyQuota:          exaKeyQuota,
		TerminalCooldown:  exaTerminalCooldown,
		DefaultCooldown:   time.Second,
	}, func(ctx context.Context, key string) (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.baseURL+"/search", bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json")
		return req, nil
	}, &resp)
	if err != nil {
		if cancelAnswer != nil {
			cancelAnswer()
			<-answerCh
		}
		return provider.SearchOutput{}, err
	}
	results := make([]provider.SearchResult, 0, len(resp.Results))
	citations := make([]provider.Citation, 0, len(resp.Results))
	for _, item := range resp.Results {
		snippet := strings.Join(item.Highlights, " ... ")
		if snippet == "" {
			snippet = item.Text
		}
		content := ""
		if q.IncludeContent {
			content = item.Text
		}
		results = append(results, provider.SearchResult{
			Title:     item.Title,
			URL:       item.URL,
			Snippet:   snippet,
			Content:   content,
			Published: item.PublishedDate,
			Author:    item.Author,
			Provider:  p.Name(),
			Source:    "web",
		})
		if item.URL != "" {
			citations = append(citations, provider.Citation{
				Title: item.Title,
				URL:   item.URL,
			})
		}
	}
	output := provider.SearchOutput{
		Results:   results,
		Citations: citations,
	}
	if answerCh != nil {
		outcome := <-answerCh
		if outcome.err != nil {
			return provider.SearchOutput{}, outcome.err
		}
		output.Answer = outcome.answer
		output.Citations = appendUniqueCitations(output.Citations, outcome.citations)
	}
	return output, nil
}

type answerOutcome struct {
	answer    string
	citations []provider.Citation
	err       error
}

func appendUniqueCitations(existing, extra []provider.Citation) []provider.Citation {
	seen := make(map[string]struct{}, len(existing)+len(extra))
	for _, item := range existing {
		if item.URL != "" {
			seen[item.URL] = struct{}{}
		}
	}
	for _, item := range extra {
		if item.URL == "" {
			continue
		}
		if _, ok := seen[item.URL]; ok {
			continue
		}
		seen[item.URL] = struct{}{}
		existing = append(existing, item)
	}
	return existing
}

func exaSearchType(depth string, freshness, forceFresh bool) string {
	var searchType string
	switch strings.ToLower(strings.TrimSpace(depth)) {
	case "deep", "deep-reasoning", "reasoning":
		searchType = "deep"
	case "deep-lite":
		searchType = "deep-lite"
	case "fast":
		if freshness || forceFresh {
			searchType = "auto"
		} else {
			searchType = "lite"
		}
	case "instant":
		searchType = "lite"
	case "lite":
		searchType = "lite"
	case "auto":
		searchType = "auto"
	default:
		return ""
	}
	if searchType == "lite" && forceFresh {
		return "auto"
	}
	return searchType
}

// exaKeyQuota reports Exa's 402 payment-required responses as key-scoped
// credit exhaustion. Exa returns NO_MORE_CREDITS for a depleted account and
// API_KEY_BUDGET_EXCEEDED for a key budget; both cool only the selected key so
// the pool rotates to other account keys.
func exaKeyQuota(status int, _ []byte) bool {
	return status == http.StatusPaymentRequired
}

// exaAuthFailure treats an account/team access block as a key fault so the
// pool rotates to other accounts instead of failing the whole request.
func exaAuthFailure(status int, body []byte) bool {
	return status == http.StatusForbidden && bytes.Contains(body, []byte("TEAM_BLOCKED"))
}

func exaTerminalCooldown(status int, body []byte) (team, key time.Duration) {
	if exaKeyQuota(status, body) {
		return 0, keyBudgetCooldown
	}
	return 0, 0
}

func exaPublishedDate(raw string, endOfDay bool) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	if t, err := time.Parse(time.RFC3339, raw); err == nil {
		return t.UTC().Format("2006-01-02T15:04:05.000Z")
	}
	t, err := time.Parse("2006-01-02", raw)
	if err != nil {
		return ""
	}
	if endOfDay {
		t = t.Add(23*time.Hour + 59*time.Minute + 59*time.Second + 999*time.Millisecond)
	}
	return t.UTC().Format("2006-01-02T15:04:05.000Z")
}

func exaTimeRangeStart(timeRange string, now time.Time) string {
	var start time.Time
	switch strings.ToLower(strings.TrimSpace(timeRange)) {
	case "day":
		start = now.Add(-24 * time.Hour)
	case "week":
		start = now.Add(-7 * 24 * time.Hour)
	case "month":
		start = exaMonthsAgo(now, 1)
	case "year":
		start = exaMonthsAgo(now, 12)
	default:
		return ""
	}
	return start.UTC().Format("2006-01-02T15:04:05.000Z")
}

// exaMonthsAgo shifts now back by whole months, clamping the day to the
// target month's last day instead of letting time.AddDate overflow into the
// following month (Mar 31 - 1 month is Feb 28/29, not Mar 2/3).
func exaMonthsAgo(now time.Time, months int) time.Time {
	target := time.Date(now.Year(), now.Month()-time.Month(months), 1,
		now.Hour(), now.Minute(), now.Second(), now.Nanosecond(), now.Location())
	day := now.Day()
	if last := target.AddDate(0, 1, -1).Day(); day > last {
		day = last
	}
	return time.Date(target.Year(), target.Month(), day,
		now.Hour(), now.Minute(), now.Second(), now.Nanosecond(), now.Location())
}

type answerRequest struct {
	Query        string `json:"query"`
	UserLocation string `json:"userLocation,omitempty"`
}

type answerCitation struct {
	Title string `json:"title"`
	URL   string `json:"url"`
}

type answerResponse struct {
	Answer    string           `json:"answer"`
	Citations []answerCitation `json:"citations"`
}

func (p *Provider) answer(ctx context.Context, query, userLocation string) (string, []provider.Citation, error) {
	body, err := json.Marshal(answerRequest{Query: query, UserLocation: userLocation})
	if err != nil {
		return "", nil, nil
	}
	_, key, ok := p.keys.Acquire()
	if !ok {
		return "", nil, nil
	}
	release, err := provider.AcquireSlotForPool(ctx, p.Name(), p.keys)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return "", nil, ctxErr
		}
		return "", nil, err
	}
	defer release()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.baseURL+"/answer", bytes.NewReader(body))
	if err != nil {
		return "", nil, nil
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	resp, err := p.client.Do(req)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return "", nil, ctxErr
		}
		return "", nil, nil
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", nil, nil
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxAnswerResponseBytes+1))
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return "", nil, ctxErr
		}
		return "", nil, nil
	}
	if len(data) > maxAnswerResponseBytes {
		return "", nil, nil
	}
	var out answerResponse
	if err := json.Unmarshal(data, &out); err != nil {
		return "", nil, nil
	}
	citations := make([]provider.Citation, 0, len(out.Citations))
	for _, item := range out.Citations {
		if item.URL == "" {
			continue
		}
		citations = append(citations, provider.Citation{Title: item.Title, URL: item.URL})
	}
	return out.Answer, citations, nil
}

type contentsRequest struct {
	URLs        []string     `json:"urls"`
	Text        textContents `json:"text"`
	MaxAgeHours *int         `json:"maxAgeHours,omitempty"`
}

type contentsStatusError struct {
	Tag            string `json:"tag"`
	HTTPStatusCode int    `json:"httpStatusCode"`
}

type contentsStatus struct {
	ID     string               `json:"id"`
	Status string               `json:"status"`
	Source string               `json:"source"`
	Error  *contentsStatusError `json:"error"`
}

type contentsResponse struct {
	Results   []contentItem    `json:"results"`
	Statuses  []contentsStatus `json:"statuses"`
	RequestID string           `json:"requestId"`
}

type contentItem struct {
	URL   string `json:"url"`
	Title string `json:"title"`
	Text  string `json:"text"`
}

// Extract fetches readable content for one URL from Exa contents.
func (p *Provider) Extract(ctx context.Context, q provider.ExtractQuery) (provider.ExtractResult, error) {
	maxChars := q.MaxChars
	if maxChars <= 0 {
		maxChars = defaultMaxChars
	}
	if maxChars > maxTextCharacters {
		maxChars = maxTextCharacters
	}
	requestedChars := maxChars + truncationProbeExtra
	if requestedChars > maxTextCharacters {
		requestedChars = maxTextCharacters
	}
	var maxAgeHours *int
	if q.ForceFresh {
		zero := 0
		maxAgeHours = &zero
	}
	body, err := json.Marshal(contentsRequest{
		URLs:        []string{q.URL},
		Text:        textContents{MaxCharacters: requestedChars},
		MaxAgeHours: maxAgeHours,
	})
	if err != nil {
		return provider.ExtractResult{}, fmt.Errorf("exa: encode request: %w", err)
	}
	var resp contentsResponse
	var activeKey string
	err = provider.DoWithKeysOpts(ctx, p.Name(), p.client, p.keys, provider.DoOptions{
		Logger:            p.logger,
		MaxAttempts:       extractMaxAttempts,
		StopOnTimeout:     true,
		Breaker:           p.breaker,
		ForbiddenTerminal: true,
		AuthFailure:       exaAuthFailure,
		KeyQuota:          exaKeyQuota,
		TerminalCooldown:  exaTerminalCooldown,
		DefaultCooldown:   time.Second,
	}, func(ctx context.Context, key string) (*http.Request, error) {
		activeKey = key
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.baseURL+"/contents", bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json")
		return req, nil
	}, &resp)
	if err != nil {
		return provider.ExtractResult{}, err
	}
	chosen := selectContentResult(resp.Results, q.URL)
	if chosen == nil {
		if statusErr := contentsStatusFailure(p.Name(), resp.Statuses, resp.RequestID, q.URL, activeKey); statusErr != nil {
			return provider.ExtractResult{}, statusErr
		}
		if len(resp.Results) == 0 {
			return provider.ExtractResult{}, &provider.HTTPError{Provider: p.Name(), Body: "no results"}
		}
		return provider.ExtractResult{}, &provider.HTTPError{Provider: p.Name(), Body: "empty content"}
	}
	content, truncated := provider.Truncate(chosen.Text, maxChars)
	resultURL := chosen.URL
	if resultURL == "" {
		resultURL = q.URL
	}
	return provider.ExtractResult{
		URL:       resultURL,
		Title:     chosen.Title,
		Content:   content,
		Truncated: truncated,
		Provider:  p.Name(),
	}, nil
}

func selectContentResult(results []contentItem, requestedURL string) *contentItem {
	for i := range results {
		item := &results[i]
		if item.URL == requestedURL && strings.TrimSpace(item.Text) != "" {
			return item
		}
	}
	for i := range results {
		item := &results[i]
		if strings.TrimSpace(item.Text) != "" {
			return item
		}
	}
	return nil
}

func contentsStatusFailure(providerName string, statuses []contentsStatus, requestID, requestedURL, activeKey string) *provider.HTTPError {
	var chosen *contentsStatus
	for i := range statuses {
		status := &statuses[i]
		if !contentsStatusFailed(*status) {
			continue
		}
		if chosen == nil || (status.ID != "" && status.ID == requestedURL) {
			chosen = status
		}
	}
	if chosen == nil {
		return nil
	}
	var tag string
	code := 0
	if chosen.Error != nil {
		tag = chosen.Error.Tag
		code = chosen.Error.HTTPStatusCode
	}
	source := chosen.ID
	if source == "" {
		source = requestedURL
	}
	details := make([]string, 0, 3)
	if tag != "" {
		details = append(details, tag)
	} else if chosen.Status != "" {
		details = append(details, chosen.Status)
	}
	if code > 0 {
		details = append(details, fmt.Sprintf("HTTP %d", code))
	}
	if chosen.Source != "" {
		details = append(details, "source="+chosen.Source)
	}
	body := "no usable content"
	if source != "" {
		body += " for " + source
	}
	if len(details) > 0 {
		body += ": " + strings.Join(details, ", ")
	}
	return &provider.HTTPError{
		Provider:     providerName,
		Body:         provider.RedactKey(body, activeKey),
		UpstreamCode: provider.RedactKey(tag, activeKey),
		RequestID:    provider.RedactKey(requestID, activeKey),
	}
}

func contentsStatusFailed(status contentsStatus) bool {
	if status.Error != nil {
		return true
	}
	return strings.EqualFold(strings.TrimSpace(status.Status), "error")
}

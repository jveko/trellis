// Package xai implements the xAI Responses API search provider.
package xai

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/jveko/trellis/internal/health"
	"github.com/jveko/trellis/internal/keypool"
	"github.com/jveko/trellis/internal/provider"
)

const (
	// DefaultBaseURL is the production xAI API endpoint.
	DefaultBaseURL = "https://api.grok.com/v1"
	// DefaultModel is the default xAI model for Responses API calls.
	DefaultModel   = "grok-4.7"
	defaultResults = 10
	maxDomains     = 5
	maxXHandles    = 20
)

// Config configures an xAI provider.
type Config struct {
	APIKeys       []string
	BaseURL       string
	Client        *http.Client
	Model         string
	ReenableAfter time.Duration
	Keys          *keypool.Pool
	Breaker       *health.CircuitBreaker
}

// Provider queries the xAI Responses API.
type Provider struct {
	baseURL string
	client  *http.Client
	model   string
	keys    *keypool.Pool
	breaker *health.CircuitBreaker
}

// New builds an xAI provider from cfg.
func New(cfg Config) *Provider {
	base := strings.TrimRight(cfg.BaseURL, "/")
	if base == "" {
		base = DefaultBaseURL
	}
	client := cfg.Client
	if client == nil {
		client = provider.NewHTTPClient()
	}
	model := cfg.Model
	if model == "" {
		model = DefaultModel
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
		model:   model,
		keys:    pool,
		breaker: breaker,
	}
}

// Name returns the provider name.
func (p *Provider) Name() string { return "xai" }

// Capabilities reports the provider's supported product capabilities.
func (p *Provider) Capabilities() provider.Capabilities {
	return provider.Capabilities{provider.CapSearch, provider.CapSocial}
}

// AvailableKeys reports how many API keys are currently ready.
func (p *Provider) AvailableKeys() int { return p.keys.Available() }

// CircuitState reports the current circuit breaker state.
func (p *Provider) CircuitState() string { return p.breaker.State() }

type searchTool struct {
	Type             string   `json:"type"`
	AllowedDomains   []string `json:"allowed_domains,omitempty"`
	ExcludedDomains  []string `json:"excluded_domains,omitempty"`
	AllowedXHandles  []string `json:"allowed_x_handles,omitempty"`
	ExcludedXHandles []string `json:"excluded_x_handles,omitempty"`
	FromDate         string   `json:"from_date,omitempty"`
	ToDate           string   `json:"to_date,omitempty"`
}

type inputMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type responsesRequest struct {
	Model   string         `json:"model"`
	Input   []inputMessage `json:"input"`
	Tools   []searchTool   `json:"tools"`
	Include []string       `json:"include,omitempty"`
	Store   bool           `json:"store"`
}

type responsesResponse struct {
	OutputText *string        `json:"output_text"`
	Output     jsontext.Value `json:"output"`
	Citations  jsontext.Value `json:"citations"`
}

// Search performs an xAI Responses API search.
func (p *Provider) Search(ctx context.Context, q provider.SearchQuery) (provider.SearchOutput, error) {
	maxResults := q.MaxResults
	if maxResults <= 0 {
		maxResults = defaultResults
	}
	wantsX := slices.Contains(q.Sources, "x")
	wantsWeb := slices.Contains(q.Sources, "web")

	tools := make([]searchTool, 0, 2)
	if wantsWeb {
		tool := searchTool{Type: "web_search"}
		if len(q.IncludeDomains) > 0 {
			tool.AllowedDomains = q.IncludeDomains[:min(maxDomains, len(q.IncludeDomains))]
		} else if len(q.ExcludeDomains) > 0 {
			tool.ExcludedDomains = q.ExcludeDomains[:min(maxDomains, len(q.ExcludeDomains))]
		}
		tools = append(tools, tool)
	}
	if wantsX {
		tool := searchTool{
			Type:     "x_search",
			FromDate: validXSearchDate(q.FromDate),
			ToDate:   validXSearchDate(q.ToDate),
		}
		if allowed := normalizeXHandles(q.AllowedXHandles); len(allowed) > 0 {
			tool.AllowedXHandles = allowed
		} else if excluded := normalizeXHandles(q.ExcludedXHandles); len(excluded) > 0 {
			tool.ExcludedXHandles = excluded
		}
		tools = append(tools, tool)
	}

	reqBody := responsesRequest{
		Model: p.model,
		Input: []inputMessage{{
			Role:    "user",
			Content: buildPrompt(q, maxResults, wantsX, wantsWeb),
		}},
		Tools:   tools,
		Include: []string{"no_inline_citations"},
		Store:   false,
	}
	body, err := json.Marshal(reqBody)
	if err != nil {
		return provider.SearchOutput{}, fmt.Errorf("xai: encode request: %w", err)
	}
	var resp responsesResponse
	err = provider.DoWithKeysOpts(ctx, p.Name(), p.client, p.keys, provider.DoOptions{
		MaxAttempts:       3,
		Breaker:           p.breaker,
		AuthFailure:       xaiInvalidKey,
		ForbiddenTerminal: true,
		DefaultCooldown:   time.Second,
	}, func(ctx context.Context, key string) (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.baseURL+"/responses", bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json")
		return req, nil
	}, &resp)
	if err != nil {
		return provider.SearchOutput{}, err
	}

	answer := extractAnswer(resp)
	citations := extractCitations(resp)
	primarySource := "web"
	if wantsX {
		primarySource = "x"
	}
	results := make([]provider.SearchResult, 0, len(citations))
	for _, citation := range citations {
		results = append(results, provider.SearchResult{
			Provider: p.Name(),
			Source:   primarySource,
			Title:    citation.Title,
			URL:      citation.URL,
		})
	}
	return provider.SearchOutput{
		Results:   results,
		Answer:    answer,
		Citations: citations,
	}, nil
}

func buildPrompt(q provider.SearchQuery, maxResults int, wantsX, wantsWeb bool) string {
	parts := make([]string, 0, 7)
	parts = append(parts, q.Query)
	if wantsX {
		parts = append(parts, "Search on X (Twitter) for recent posts and discussions about this query. Prefer x.com post URLs as sources.")
		if len(q.AllowedXHandles) > 0 {
			parts = append(parts, "Prefer posts from these handles: "+formatHandles(q.AllowedXHandles)+".")
		} else if len(q.ExcludedXHandles) > 0 {
			parts = append(parts, "Ignore posts from these handles: "+formatHandles(q.ExcludedXHandles)+".")
		}
		if q.FromDate != "" || q.ToDate != "" {
			rangeParts := make([]string, 0, 2)
			if q.FromDate != "" {
				rangeParts = append(rangeParts, "from "+q.FromDate)
			}
			if q.ToDate != "" {
				rangeParts = append(rangeParts, "to "+q.ToDate)
			}
			parts = append(parts, "Prefer posts in this date range: "+strings.Join(rangeParts, " ")+".")
		}
		if wantsWeb {
			parts = append(parts, "You may also include relevant web sources when useful.")
		}
	}
	parts = append(parts, fmt.Sprintf("Return up to %d relevant results with concise sourcing.", maxResults))
	return strings.Join(parts, "\n\n")
}

func validXSearchDate(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	t, err := time.Parse("2006-01-02", s)
	if err != nil {
		return ""
	}
	return t.Format("2006-01-02")
}

func xaiInvalidKey(status int, body []byte) bool {
	if status != http.StatusBadRequest {
		return false
	}
	lower := strings.ToLower(string(body))
	return strings.Contains(lower, "api key") &&
		(strings.Contains(lower, "invalid") || strings.Contains(lower, "incorrect"))
}

func normalizeXHandles(raw []string) []string {
	out := make([]string, 0, min(len(raw), maxXHandles))
	seen := make(map[string]struct{}, len(raw))
	for _, handle := range raw {
		handle = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(handle), "@"))
		if handle == "" {
			continue
		}
		key := strings.ToLower(handle)
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, handle)
		if len(out) >= maxXHandles {
			break
		}
	}
	return out
}

func formatHandles(handles []string) string {
	formatted := make([]string, len(handles))
	for i, handle := range handles {
		formatted[i] = "@" + strings.TrimPrefix(handle, "@")
	}
	return strings.Join(formatted, ", ")
}

func extractAnswer(resp responsesResponse) string {
	if resp.OutputText != nil {
		return *resp.OutputText
	}
	if resp.Output.Kind() != jsontext.KindBeginArray {
		return ""
	}
	var items []jsontext.Value
	if err := json.Unmarshal(resp.Output, &items); err != nil {
		return ""
	}
	parts := make([]string, 0, len(items))
	for _, item := range items {
		parts = append(parts, extractItemText(item)...)
	}
	nonEmpty := parts[:0]
	for _, part := range parts {
		if part != "" {
			nonEmpty = append(nonEmpty, part)
		}
	}
	return strings.TrimSpace(strings.Join(nonEmpty, "\n"))
}

func extractItemText(item jsontext.Value) []string {
	switch item.Kind() {
	case jsontext.KindString:
		var text string
		if json.Unmarshal(item, &text) != nil {
			return nil
		}
		return []string{text}
	case jsontext.KindBeginObject:
		var output struct {
			Content jsontext.Value `json:"content"`
		}
		if json.Unmarshal(item, &output) != nil {
			return nil
		}
		return extractContentText(output.Content)
	default:
		return nil
	}
}

func extractContentText(content jsontext.Value) []string {
	switch content.Kind() {
	case jsontext.KindString:
		var text string
		if json.Unmarshal(content, &text) != nil {
			return nil
		}
		return []string{text}
	case jsontext.KindBeginArray:
		var contentParts []jsontext.Value
		if json.Unmarshal(content, &contentParts) != nil {
			return nil
		}
		texts := make([]string, 0, len(contentParts))
		for _, part := range contentParts {
			if part.Kind() != jsontext.KindBeginObject {
				continue
			}
			var parsed struct {
				Text jsontext.Value `json:"text"`
			}
			if json.Unmarshal(part, &parsed) != nil {
				continue
			}
			if text, ok := textFromPart(parsed.Text); ok {
				texts = append(texts, text)
			}
		}
		return texts
	default:
		return nil
	}
}

func textFromPart(text jsontext.Value) (string, bool) {
	switch text.Kind() {
	case jsontext.KindString:
		var s string
		if json.Unmarshal(text, &s) != nil {
			return "", false
		}
		return s, true
	case jsontext.KindBeginObject:
		var parsed struct {
			Value jsontext.Value `json:"value"`
		}
		if json.Unmarshal(text, &parsed) != nil || parsed.Value.Kind() != jsontext.KindString {
			return "", false
		}
		var s string
		if json.Unmarshal(parsed.Value, &s) != nil {
			return "", false
		}
		return s, true
	default:
		return "", false
	}
}

func extractCitations(resp responsesResponse) []provider.Citation {
	citations := make([]provider.Citation, 0)
	seen := make(map[string]struct{})
	add := func(url, title string) {
		if url == "" {
			return
		}
		if _, ok := seen[url]; ok {
			return
		}
		seen[url] = struct{}{}
		citations = append(citations, provider.Citation{Title: title, URL: url})
	}

	if resp.Citations.Kind() == jsontext.KindBeginArray {
		var items []jsontext.Value
		if json.Unmarshal(resp.Citations, &items) == nil {
			for _, item := range items {
				switch item.Kind() {
				case jsontext.KindString:
					var rawURL string
					if json.Unmarshal(item, &rawURL) == nil {
						add(strings.TrimSpace(rawURL), "")
					}
				case jsontext.KindBeginObject:
					var parsed struct {
						URL   string `json:"url"`
						Title string `json:"title"`
					}
					if json.Unmarshal(item, &parsed) == nil {
						add(parsed.URL, parsed.Title)
					}
				}
			}
		}
	}

	if resp.Output.Kind() == jsontext.KindBeginArray {
		var outputItems []jsontext.Value
		if json.Unmarshal(resp.Output, &outputItems) == nil {
			for _, item := range outputItems {
				if item.Kind() != jsontext.KindBeginObject {
					continue
				}
				var output struct {
					Content jsontext.Value `json:"content"`
				}
				if json.Unmarshal(item, &output) != nil || output.Content.Kind() != jsontext.KindBeginArray {
					continue
				}
				var contentParts []jsontext.Value
				if json.Unmarshal(output.Content, &contentParts) != nil {
					continue
				}
				for _, part := range contentParts {
					if part.Kind() != jsontext.KindBeginObject {
						continue
					}
					var parsed struct {
						Annotations jsontext.Value `json:"annotations"`
					}
					if json.Unmarshal(part, &parsed) != nil || parsed.Annotations.Kind() != jsontext.KindBeginArray {
						continue
					}
					var annotations []jsontext.Value
					if json.Unmarshal(parsed.Annotations, &annotations) != nil {
						continue
					}
					for _, annotation := range annotations {
						if annotation.Kind() != jsontext.KindBeginObject {
							continue
						}
						var cited struct {
							Type string `json:"type"`
							URL  string `json:"url"`
						}
						if json.Unmarshal(annotation, &cited) == nil && cited.Type == "url_citation" {
							add(cited.URL, "")
						}
					}
				}
			}
		}
	}
	return citations
}

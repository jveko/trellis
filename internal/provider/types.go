package provider

import (
	"context"
	"encoding/json"
	"strings"
	"time"
)

// Capability describes one product capability of a provider.
type Capability string

const (
	CapSearch    Capability = "search"
	CapExtract   Capability = "extract_content"
	CapAnswer    Capability = "answer"
	CapNewsTopic Capability = "news_topic"
	CapSocial    Capability = "social"
)

// Capabilities is a provider capability list.
type Capabilities []Capability

// Has reports whether the capability list contains cap.
func (c Capabilities) Has(cap Capability) bool {
	for _, existing := range c {
		if existing == cap {
			return true
		}
	}
	return false
}

// StringList accepts either a JSON string or an array of strings, matching
// mysearch's REST string-or-array fields.
type StringList []string

// UnmarshalJSON implements json.Unmarshaler for string-or-array inputs.
func (s *StringList) UnmarshalJSON(data []byte) error {
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "" || trimmed == "null" {
		*s = nil
		return nil
	}
	if trimmed[0] == '"' {
		var single string
		if err := json.Unmarshal(data, &single); err != nil {
			return err
		}
		if single = strings.TrimSpace(single); single == "" {
			*s = nil
		} else {
			*s = StringList{single}
		}
		return nil
	}
	var list []string
	if err := json.Unmarshal(data, &list); err != nil {
		return err
	}
	out := make([]string, 0, len(list))
	for _, item := range list {
		if item = strings.TrimSpace(item); item != "" {
			out = append(out, item)
		}
	}
	*s = out
	return nil
}

// SearchQuery is one provider search request. Routing-derived fields
// (TavilyTopic, FirecrawlCategories, FirecrawlSources) are filled by the
// search engine before dispatching to a provider.
type SearchQuery struct {
	Query               string
	MaxResults          int
	Mode                string
	Intent              string
	Strategy            string
	Sources             []string
	IncludeDomains      []string
	ExcludeDomains      []string
	AllowedXHandles     []string
	ExcludedXHandles    []string
	FromDate            string
	ToDate              string
	TimeRange           string
	Country             string
	ExactMatch          bool
	SearchDepth         string
	ForceFresh          bool
	IncludeContent      bool
	IncludeAnswer       bool
	TavilyTopic         string
	FirecrawlCategories []string
	FirecrawlSources    []string
}

// SearchResult is one result returned by a provider or fused by the engine.
type SearchResult struct {
	Title          string   `json:"title"`
	URL            string   `json:"url"`
	Snippet        string   `json:"snippet,omitempty"`
	Content        string   `json:"content,omitempty"`
	Published      string   `json:"published,omitempty"`
	Author         string   `json:"author,omitempty"`
	Score          float64  `json:"score,omitempty"`
	Source         string   `json:"source,omitempty"`
	Provider       string   `json:"provider,omitempty"`
	Corroboration  int      `json:"corroboration,omitempty"`
	CorroboratedBy []string `json:"corroborated_by,omitempty"`
}

// Citation is a deduplicated source reference.
type Citation struct {
	Title   string  `json:"title"`
	URL     string  `json:"url"`
	Snippet string  `json:"snippet,omitempty"`
	Content string  `json:"content,omitempty"`
	Score   float64 `json:"score,omitempty"`
}

// ExtractQuery is one extraction request for a single URL.
type ExtractQuery struct {
	URL             string
	MaxChars        int
	Formats         []string
	OnlyMainContent bool
	ForceFresh      bool
	Depth           string
	Query           string
	ChunksPerSource int
	Schema          json.RawMessage
	Prompt          string
}

// ExtractResult is readable content extracted from one URL.
type ExtractResult struct {
	URL         string          `json:"url"`
	Title       string          `json:"title,omitempty"`
	Description string          `json:"description,omitempty"`
	Language    string          `json:"language,omitempty"`
	Content     string          `json:"content"`
	JSON        json.RawMessage `json:"json,omitempty"`
	Truncated   bool            `json:"truncated,omitempty"`
	Provider    string          `json:"provider"`
	Warnings    []string        `json:"warnings,omitempty"`
}

// MapQuery is one site-map discovery request.
type MapQuery struct {
	URL               string
	Query             string
	MaxResults        int
	IncludeSubdomains bool
	ForceFresh        bool
}

// MapResult is one discovered URL returned by a map-capable provider.
type MapResult struct {
	URL         string `json:"url"`
	Title       string `json:"title,omitempty"`
	Description string `json:"description,omitempty"`
}

// MapProvider discovers URLs for a site.
type MapProvider interface {
	Name() string
	Map(ctx context.Context, q MapQuery) ([]MapResult, error)
}

// SearchOutput is one provider's search response: ranked results plus an
// optional synthesized answer and citations.
type SearchOutput struct {
	Results   []SearchResult
	Answer    string
	Citations []Citation
}

// SearchProvider queries one upstream search provider.
type SearchProvider interface {
	Name() string
	Search(ctx context.Context, q SearchQuery) (SearchOutput, error)
}

// ExtractProvider extracts readable content from one URL.
type ExtractProvider interface {
	Name() string
	Extract(ctx context.Context, q ExtractQuery) (ExtractResult, error)
}

// StatusProvider exposes provider capabilities and live key/circuit status.
// Providers implement it; test stubs may omit it.
type StatusProvider interface {
	Name() string
	Capabilities() Capabilities
	AvailableKeys() int
	CircuitState() string
}

// Health status values mirror mysearch's health tool.
const (
	HealthOK            = "ok"
	HealthNoHealthyKeys = "no_healthy_keys"
	HealthNotConfigured = "not_configured"
)

// HealthStatus is the public, secret-free status of one provider.
type HealthStatus struct {
	Name             string     `json:"name"`
	Configured       bool       `json:"configured"`
	AvailableKeys    int        `json:"available_keys"`
	Status           string     `json:"status"`
	HealthScore      float64    `json:"health_score,omitempty"`
	CircuitState     string     `json:"circuit_state,omitempty"`
	Search           bool       `json:"search,omitempty"`
	Extract          bool       `json:"extract,omitempty"`
	LastError        string     `json:"last_error,omitempty"`
	LastErrorCode    string     `json:"last_error_code,omitempty"`
	LastErrorAt      *time.Time `json:"last_error_at,omitempty"`
	RateLimitedAt    *time.Time `json:"rate_limited_at,omitempty"`
	QuotaExhaustedAt *time.Time `json:"quota_exhausted_at,omitempty"`
	LastStatusCode   int        `json:"last_status_code,omitempty"`
	TotalRequests    int64      `json:"total_requests,omitempty"`
	ErrorCount       int64      `json:"error_count,omitempty"`
	RateLimitCount   int64      `json:"rate_limit_count,omitempty"`
}

// IsHealthy reports whether the status is ok or legitimately unconfigured.
func (s HealthStatus) IsHealthy() bool {
	return s.Status == HealthOK || s.Status == HealthNotConfigured
}

// HealthyStatuses reports whether every provider status is healthy.
func HealthyStatuses(statuses []HealthStatus) bool {
	for _, status := range statuses {
		if !status.IsHealthy() {
			return false
		}
	}
	return true
}

package httpapi

import (
	"encoding/json/jsontext"
	"math"
	"strconv"
	"time"

	"github.com/jveko/trellis/internal/extract"
	"github.com/jveko/trellis/internal/provider"
	"github.com/jveko/trellis/internal/research"
	"github.com/jveko/trellis/internal/search"
)

// appendJSONString appends s as a JSON string literal. AppendQuote replaces
// invalid UTF-8 with U+FFFD and still produces valid JSON.
func appendJSONString(dst []byte, s string) []byte {
	dst, _ = jsontext.AppendQuote(dst, s)
	return dst
}

func appendFloat(dst []byte, v float64) []byte {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return append(dst, "null"...)
	}
	return strconv.AppendFloat(dst, v, 'g', -1, 64)
}

func appendJSONStrings(dst []byte, values []string) []byte {
	dst = append(dst, '[')
	for i, v := range values {
		if i > 0 {
			dst = append(dst, ',')
		}
		dst = appendJSONString(dst, v)
	}
	return append(dst, ']')
}

func appendError(dst []byte, code, message string) []byte {
	dst = append(dst, `{"error":`...)
	dst = appendJSONString(dst, code)
	dst = append(dst, `,"message":`...)
	dst = appendJSONString(dst, message)
	return append(dst, '}')
}

type apiErrorEnvelope struct {
	Code              string
	Message           string
	Hint              string
	RequestID         string
	Param             string
	DocsURL           string
	UpstreamCode      string
	Status            int
	Retryable         bool
	RetryAfterSeconds int
	ProviderErrors    []search.ProviderError
	Attempts          []provider.ErrorInfo
}

func appendAPIError(dst []byte, e apiErrorEnvelope) []byte {
	code := e.Code
	if code == "" {
		code = "internal_error"
	}
	dst = append(dst, `{"error":`...)
	dst = appendJSONString(dst, code)
	dst = append(dst, `,"code":`...)
	dst = appendJSONString(dst, code)
	dst = append(dst, `,"message":`...)
	dst = appendJSONString(dst, e.Message)
	if e.Status != 0 {
		dst = append(dst, `,"status":`...)
		dst = strconv.AppendInt(dst, int64(e.Status), 10)
	}
	dst = append(dst, `,"retryable":`...)
	dst = strconv.AppendBool(dst, e.Retryable)
	if e.RetryAfterSeconds > 0 {
		dst = append(dst, `,"retry_after_seconds":`...)
		dst = strconv.AppendInt(dst, int64(e.RetryAfterSeconds), 10)
	}
	if e.Hint != "" {
		dst = append(dst, `,"hint":`...)
		dst = appendJSONString(dst, e.Hint)
	}
	if e.RequestID != "" {
		dst = append(dst, `,"request_id":`...)
		dst = appendJSONString(dst, e.RequestID)
	}
	if e.Param != "" {
		dst = append(dst, `,"param":`...)
		dst = appendJSONString(dst, e.Param)
	}
	if e.DocsURL != "" {
		dst = append(dst, `,"docs_url":`...)
		dst = appendJSONString(dst, e.DocsURL)
	}
	if e.UpstreamCode != "" {
		dst = append(dst, `,"upstream_code":`...)
		dst = appendJSONString(dst, e.UpstreamCode)
	}
	if len(e.ProviderErrors) > 0 {
		dst = append(dst, `,"provider_errors":`...)
		dst = appendSearchProviderErrors(dst, e.ProviderErrors)
	} else if len(e.Attempts) > 0 {
		dst = append(dst, `,"attempts":`...)
		dst = appendErrorAttempts(dst, e.Attempts)
	}
	return append(dst, '}')
}

func appendSearchProviderErrors(dst []byte, errors []search.ProviderError) []byte {
	dst = append(dst, '[')
	for i := range errors {
		if i > 0 {
			dst = append(dst, ',')
		}
		pe := &errors[i]
		dst = append(dst, `{"provider":`...)
		dst = appendJSONString(dst, pe.Provider)
		dst = append(dst, `,"message":`...)
		dst = appendJSONString(dst, pe.Message)
		dst = append(dst, `,"error":`...)
		dst = appendJSONString(dst, pe.Error)
		dst = append(dst, `,"code":`...)
		dst = appendJSONString(dst, string(pe.Code))
		if pe.Hint != "" {
			dst = append(dst, `,"hint":`...)
			dst = appendJSONString(dst, pe.Hint)
		}
		if pe.Detail != "" {
			dst = append(dst, `,"detail":`...)
			dst = appendJSONString(dst, pe.Detail)
		}
		dst = append(dst, `,"retryable":`...)
		dst = strconv.AppendBool(dst, pe.Retryable)
		if pe.RetryAfterSeconds > 0 {
			dst = append(dst, `,"retry_after_seconds":`...)
			dst = strconv.AppendInt(dst, int64(pe.RetryAfterSeconds), 10)
		}
		if pe.StatusCode != 0 {
			dst = append(dst, `,"status_code":`...)
			dst = strconv.AppendInt(dst, int64(pe.StatusCode), 10)
		}
		if pe.UpstreamCode != "" {
			dst = append(dst, `,"upstream_code":`...)
			dst = appendJSONString(dst, pe.UpstreamCode)
		}
		if pe.RequestID != "" {
			dst = append(dst, `,"request_id":`...)
			dst = appendJSONString(dst, pe.RequestID)
		}
		if pe.Param != "" {
			dst = append(dst, `,"param":`...)
			dst = appendJSONString(dst, pe.Param)
		}
		if pe.DocsURL != "" {
			dst = append(dst, `,"docs_url":`...)
			dst = appendJSONString(dst, pe.DocsURL)
		}
		dst = append(dst, '}')
	}
	return append(dst, ']')
}

func appendErrorAttempts(dst []byte, attempts []provider.ErrorInfo) []byte {
	dst = append(dst, '[')
	for i := range attempts {
		if i > 0 {
			dst = append(dst, ',')
		}
		a := &attempts[i]
		dst = append(dst, '{')
		if a.Provider != "" {
			dst = append(dst, `"provider":`...)
			dst = appendJSONString(dst, a.Provider)
			dst = append(dst, ',')
		}
		dst = append(dst, `"message":`...)
		dst = appendJSONString(dst, a.Message)
		if a.Detail != "" {
			dst = append(dst, `,"detail":`...)
			dst = appendJSONString(dst, a.Detail)
		}
		dst = append(dst, `,"code":`...)
		dst = appendJSONString(dst, string(a.Code))
		if a.Hint != "" {
			dst = append(dst, `,"hint":`...)
			dst = appendJSONString(dst, a.Hint)
		}
		dst = append(dst, `,"retryable":`...)
		dst = strconv.AppendBool(dst, a.Retryable)
		if a.RetryAfterSeconds > 0 {
			dst = append(dst, `,"retry_after_seconds":`...)
			dst = strconv.AppendInt(dst, int64(a.RetryAfterSeconds), 10)
		}
		if a.StatusCode != 0 {
			dst = append(dst, `,"status_code":`...)
			dst = strconv.AppendInt(dst, int64(a.StatusCode), 10)
		}
		if a.UpstreamCode != "" {
			dst = append(dst, `,"upstream_code":`...)
			dst = appendJSONString(dst, a.UpstreamCode)
		}
		if a.RequestID != "" {
			dst = append(dst, `,"request_id":`...)
			dst = appendJSONString(dst, a.RequestID)
		}
		if a.Param != "" {
			dst = append(dst, `,"param":`...)
			dst = appendJSONString(dst, a.Param)
		}
		if a.DocsURL != "" {
			dst = append(dst, `,"docs_url":`...)
			dst = appendJSONString(dst, a.DocsURL)
		}
		dst = append(dst, '}')
	}
	return append(dst, ']')
}

func appendSearchResult(dst []byte, r *provider.SearchResult) []byte {
	dst = append(dst, `{"title":`...)
	dst = appendJSONString(dst, r.Title)
	dst = append(dst, `,"url":`...)
	dst = appendJSONString(dst, r.URL)
	if r.Snippet != "" {
		dst = append(dst, `,"snippet":`...)
		dst = appendJSONString(dst, r.Snippet)
	}
	if r.Content != "" {
		dst = append(dst, `,"content":`...)
		dst = appendJSONString(dst, r.Content)
	}
	if r.Published != "" {
		dst = append(dst, `,"published":`...)
		dst = appendJSONString(dst, r.Published)
	}
	if r.Author != "" {
		dst = append(dst, `,"author":`...)
		dst = appendJSONString(dst, r.Author)
	}
	if r.Score != 0 {
		dst = append(dst, `,"score":`...)
		dst = appendFloat(dst, r.Score)
	}
	if r.Source != "" {
		dst = append(dst, `,"source":`...)
		dst = appendJSONString(dst, r.Source)
	}
	if r.Provider != "" {
		dst = append(dst, `,"provider":`...)
		dst = appendJSONString(dst, r.Provider)
	}
	if r.Corroboration != 0 {
		dst = append(dst, `,"corroboration":`...)
		dst = strconv.AppendInt(dst, int64(r.Corroboration), 10)
	}
	if len(r.CorroboratedBy) > 0 {
		dst = append(dst, `,"corroborated_by":[`...)
		for i, name := range r.CorroboratedBy {
			if i > 0 {
				dst = append(dst, ',')
			}
			dst = appendJSONString(dst, name)
		}
		dst = append(dst, ']')
	}
	return append(dst, '}')
}

func appendSearchResults(dst []byte, results []provider.SearchResult) []byte {
	dst = append(dst, '[')
	for i := range results {
		if i > 0 {
			dst = append(dst, ',')
		}
		dst = appendSearchResult(dst, &results[i])
	}
	return append(dst, ']')
}

func appendCitation(dst []byte, c *provider.Citation) []byte {
	dst = append(dst, `{"title":`...)
	dst = appendJSONString(dst, c.Title)
	dst = append(dst, `,"url":`...)
	dst = appendJSONString(dst, c.URL)
	if c.Snippet != "" {
		dst = append(dst, `,"snippet":`...)
		dst = appendJSONString(dst, c.Snippet)
	}
	if c.Content != "" {
		dst = append(dst, `,"content":`...)
		dst = appendJSONString(dst, c.Content)
	}
	if c.Score != 0 {
		dst = append(dst, `,"score":`...)
		dst = appendFloat(dst, c.Score)
	}
	return append(dst, '}')
}

func appendCitations(dst []byte, citations []provider.Citation) []byte {
	dst = append(dst, '[')
	for i := range citations {
		if i > 0 {
			dst = append(dst, ',')
		}
		dst = appendCitation(dst, &citations[i])
	}
	return append(dst, ']')
}

func appendSearchResponse(dst []byte, resp *search.Response) []byte {
	dst = append(dst, `{"query":`...)
	dst = appendJSONString(dst, resp.Query)
	dst = append(dst, `,"provider_used":`...)
	dst = appendJSONString(dst, resp.ProviderUsed)
	dst = append(dst, `,"results":`...)
	dst = appendSearchResults(dst, resp.Results)
	if resp.Answer != "" {
		dst = append(dst, `,"answer":`...)
		dst = appendJSONString(dst, resp.Answer)
	}
	if len(resp.Citations) > 0 {
		dst = append(dst, `,"citations":`...)
		dst = appendCitations(dst, resp.Citations)
	}
	if resp.RouteDebug != nil {
		dst = append(dst, `,"route_debug":{"intent":`...)
		dst = appendJSONString(dst, resp.RouteDebug.Intent)
		dst = append(dst, `,"strategy":`...)
		dst = appendJSONString(dst, resp.RouteDebug.Strategy)
		dst = append(dst, `,"reason":`...)
		dst = appendJSONString(dst, resp.RouteDebug.Reason)
		if resp.RouteDebug.Fallback {
			dst = append(dst, `,"fallback":true`...)
		}
		dst = append(dst, '}')
	}
	if len(resp.ProviderErrors) > 0 {
		dst = append(dst, `,"provider_errors":`...)
		dst = appendSearchProviderErrors(dst, resp.ProviderErrors)
	}
	return append(dst, '}')
}

func appendExtractResponse(dst []byte, resp *extract.Response) []byte {
	return appendExtractResponseWithRequestID(dst, resp, "")
}

func appendExtractResponseWithRequestID(dst []byte, resp *extract.Response, requestID string) []byte {
	dst = append(dst, `{"results":[`...)
	for i := range resp.Results {
		if i > 0 {
			dst = append(dst, ',')
		}
		r := &resp.Results[i]
		dst = append(dst, `{"url":`...)
		dst = appendJSONString(dst, r.URL)
		if r.Title != "" {
			dst = append(dst, `,"title":`...)
			dst = appendJSONString(dst, r.Title)
		}
		if r.Description != "" {
			dst = append(dst, `,"description":`...)
			dst = appendJSONString(dst, r.Description)
		}
		if r.Language != "" {
			dst = append(dst, `,"language":`...)
			dst = appendJSONString(dst, r.Language)
		}
		dst = append(dst, `,"content":`...)
		dst = appendJSONString(dst, r.Content)
		if len(r.JSON) > 0 && r.JSON.IsValid() {
			dst = append(dst, `,"json":`...)
			dst = append(dst, r.JSON...)
		}
		if r.Truncated {
			dst = append(dst, `,"truncated":true`...)
		}
		dst = append(dst, `,"provider":`...)
		dst = appendJSONString(dst, r.Provider)
		if len(r.Warnings) > 0 {
			dst = append(dst, `,"warnings":`...)
			dst = appendJSONStrings(dst, r.Warnings)
		}
		dst = append(dst, '}')
	}
	dst = append(dst, ']')
	if len(resp.Errors) > 0 {
		dst = append(dst, `,"errors":[`...)
		for i := range resp.Errors {
			if i > 0 {
				dst = append(dst, ',')
			}
			e := &resp.Errors[i]
			dst = append(dst, `{"url":`...)
			dst = appendJSONString(dst, e.URL)
			dst = append(dst, `,"message":`...)
			dst = appendJSONString(dst, e.Message)
			dst = append(dst, `,"error":`...)
			dst = appendJSONString(dst, e.Error)
			if e.Provider != "" {
				dst = append(dst, `,"provider":`...)
				dst = appendJSONString(dst, e.Provider)
			}
			dst = append(dst, `,"code":`...)
			dst = appendJSONString(dst, string(e.Code))
			if e.Hint != "" {
				dst = append(dst, `,"hint":`...)
				dst = appendJSONString(dst, e.Hint)
			}
			dst = append(dst, `,"retryable":`...)
			dst = strconv.AppendBool(dst, e.Retryable)
			if e.RetryAfterSeconds > 0 {
				dst = append(dst, `,"retry_after_seconds":`...)
				dst = strconv.AppendInt(dst, int64(e.RetryAfterSeconds), 10)
			}
			if e.StatusCode != 0 {
				dst = append(dst, `,"status_code":`...)
				dst = strconv.AppendInt(dst, int64(e.StatusCode), 10)
			}
			if e.UpstreamCode != "" {
				dst = append(dst, `,"upstream_code":`...)
				dst = appendJSONString(dst, e.UpstreamCode)
			}
			if e.RequestID != "" {
				dst = append(dst, `,"request_id":`...)
				dst = appendJSONString(dst, e.RequestID)
			}
			if e.Param != "" {
				dst = append(dst, `,"param":`...)
				dst = appendJSONString(dst, e.Param)
			}
			if e.DocsURL != "" {
				dst = append(dst, `,"docs_url":`...)
				dst = appendJSONString(dst, e.DocsURL)
			}
			if len(e.Attempts) > 0 {
				dst = append(dst, `,"attempts":`...)
				dst = appendErrorAttempts(dst, e.Attempts)
			}
			dst = append(dst, '}')
		}
		dst = append(dst, ']')
	}
	if len(resp.Results) == 0 && len(resp.Errors) > 0 {
		retryable := false
		for i := range resp.Errors {
			if resp.Errors[i].Retryable {
				retryable = true
			}
		}
		retryAfter := extractRetryAfter(resp)
		dst = append(dst, `,"error":"provider_error","code":"provider_error","message":"no URL could be extracted","status":502,"hint":"check the per-URL errors and provider health, or retry only the failed URLs","retryable":`...)
		dst = strconv.AppendBool(dst, retryable)
		if retryAfter > 0 {
			dst = append(dst, `,"retry_after_seconds":`...)
			dst = strconv.AppendInt(dst, int64(retryAfter), 10)
		}
		if requestID != "" {
			dst = append(dst, `,"request_id":`...)
			dst = appendJSONString(dst, requestID)
		}
		docsURL := provider.ErrorsDocsURL
		for i := range resp.Errors {
			if resp.Errors[i].Code != "" {
				docsURL = provider.ErrorsDocsURL + "#" + string(resp.Errors[i].Code)
				break
			}
		}
		dst = append(dst, `,"docs_url":`...)
		dst = appendJSONString(dst, docsURL)
	}
	return append(dst, '}')
}

func appendMapResponse(dst []byte, resp *extract.MapResponse) []byte {
	dst = append(dst, `{"url":`...)
	dst = appendJSONString(dst, resp.URL)
	dst = append(dst, `,"provider":`...)
	dst = appendJSONString(dst, resp.Provider)
	dst = append(dst, `,"results":[`...)
	for i := range resp.Results {
		if i > 0 {
			dst = append(dst, ',')
		}
		r := &resp.Results[i]
		dst = append(dst, `{"url":`...)
		dst = appendJSONString(dst, r.URL)
		if r.Title != "" {
			dst = append(dst, `,"title":`...)
			dst = appendJSONString(dst, r.Title)
		}
		if r.Description != "" {
			dst = append(dst, `,"description":`...)
			dst = appendJSONString(dst, r.Description)
		}
		dst = append(dst, '}')
	}
	return append(dst, `]}`...)
}

func appendResearchResponse(dst []byte, resp *research.Response) []byte {
	dst = append(dst, `{"query":`...)
	dst = appendJSONString(dst, resp.Query)
	dst = append(dst, `,"web_results":`...)
	dst = appendSearchResults(dst, resp.WebResults)
	if len(resp.ScrapedPages) > 0 {
		dst = append(dst, `,"scraped_pages":[`...)
		for i := range resp.ScrapedPages {
			if i > 0 {
				dst = append(dst, ',')
			}
			page := &resp.ScrapedPages[i]
			dst = append(dst, `{"url":`...)
			dst = appendJSONString(dst, page.URL)
			if page.Title != "" {
				dst = append(dst, `,"title":`...)
				dst = appendJSONString(dst, page.Title)
			}
			if page.Content != "" {
				dst = append(dst, `,"content":`...)
				dst = appendJSONString(dst, page.Content)
			}
			if page.Excerpt != "" {
				dst = append(dst, `,"excerpt":`...)
				dst = appendJSONString(dst, page.Excerpt)
			}
			if page.Provider != "" {
				dst = append(dst, `,"provider":`...)
				dst = appendJSONString(dst, page.Provider)
			}
			if page.Truncated {
				dst = append(dst, `,"truncated":true`...)
			}
			if len(page.Warnings) > 0 {
				dst = append(dst, `,"warnings":`...)
				dst = appendJSONStrings(dst, page.Warnings)
			}
			if page.Error != "" {
				dst = append(dst, `,"error":`...)
				dst = appendJSONString(dst, page.Error)
			}
			if page.ErrorCode != "" {
				dst = append(dst, `,"error_code":`...)
				dst = appendJSONString(dst, string(page.ErrorCode))
			}
			if page.ErrorHint != "" {
				dst = append(dst, `,"error_hint":`...)
				dst = appendJSONString(dst, page.ErrorHint)
			}
			if page.Retryable {
				dst = append(dst, `,"retryable":true`...)
			}
			if page.RetryAfterSeconds > 0 {
				dst = append(dst, `,"retry_after_seconds":`...)
				dst = strconv.AppendInt(dst, int64(page.RetryAfterSeconds), 10)
			}
			dst = append(dst, '}')
		}
		dst = append(dst, ']')
	}
	if len(resp.Citations) > 0 {
		dst = append(dst, `,"citations":`...)
		dst = appendCitations(dst, resp.Citations)
	}
	if len(resp.ProviderErrors) > 0 {
		dst = append(dst, `,"provider_errors":`...)
		dst = appendSearchProviderErrors(dst, resp.ProviderErrors)
	}
	if resp.Evidence != nil {
		dst = append(dst, `,"evidence":{`...)
		first := true
		if resp.Evidence.Summary != "" {
			dst = append(dst, `"summary":`...)
			dst = appendJSONString(dst, resp.Evidence.Summary)
			first = false
		}
		if len(resp.Evidence.ProvidersConsulted) > 0 {
			if !first {
				dst = append(dst, ',')
			}
			dst = append(dst, `"providers_consulted":[`...)
			for i, p := range resp.Evidence.ProvidersConsulted {
				if i > 0 {
					dst = append(dst, ',')
				}
				dst = appendJSONString(dst, p)
			}
			dst = append(dst, ']')
			first = false
		}
		if resp.Evidence.Partial {
			if !first {
				dst = append(dst, ',')
			}
			dst = append(dst, `"partial":true`...)
		}
		dst = append(dst, '}')
	}
	if resp.Pagination != nil {
		dst = append(dst, `,"pagination":{"page":`...)
		dst = strconv.AppendInt(dst, int64(resp.Pagination.Page), 10)
		dst = append(dst, `,"page_size":`...)
		dst = strconv.AppendInt(dst, int64(resp.Pagination.PageSize), 10)
		dst = append(dst, `,"has_more":`...)
		dst = strconv.AppendBool(dst, resp.Pagination.HasMore)
		if resp.Pagination.Total > 0 {
			dst = append(dst, `,"total":`...)
			dst = strconv.AppendInt(dst, int64(resp.Pagination.Total), 10)
		}
		if resp.Pagination.Cursor != "" {
			dst = append(dst, `,"cursor":`...)
			dst = appendJSONString(dst, resp.Pagination.Cursor)
		}
		dst = append(dst, '}')
	}
	if resp.Answer != "" {
		dst = append(dst, `,"answer":`...)
		dst = appendJSONString(dst, resp.Answer)
	}
	return append(dst, '}')
}

func appendRouteExplanation(dst []byte, explanation *search.RouteExplanation) []byte {
	dst = append(dst, `{"query":`...)
	dst = appendJSONString(dst, explanation.Query)
	dst = append(dst, `,"intent":`...)
	dst = appendJSONString(dst, explanation.Intent)
	dst = append(dst, `,"strategy":`...)
	dst = appendJSONString(dst, explanation.Strategy)
	dst = append(dst, `,"provider":`...)
	dst = appendJSONString(dst, explanation.Provider)
	dst = append(dst, `,"reason":`...)
	dst = appendJSONString(dst, explanation.Reason)
	dst = append(dst, `,"include_content":`...)
	dst = strconv.AppendBool(dst, explanation.IncludeContent)
	if len(explanation.BlendProviders) > 0 {
		dst = append(dst, `,"blend_providers":`...)
		dst = appendJSONStrings(dst, explanation.BlendProviders)
	}
	if len(explanation.FallbackChain) > 0 {
		dst = append(dst, `,"fallback_chain":`...)
		dst = appendJSONStrings(dst, explanation.FallbackChain)
	}
	dst = append(dst, `,"providers":[`...)
	for i := range explanation.Providers {
		if i > 0 {
			dst = append(dst, ',')
		}
		dst = appendProviderExplanation(dst, &explanation.Providers[i])
	}
	return append(dst, `]}`...)
}

func appendProviderExplanation(dst []byte, p *search.ProviderExplanation) []byte {
	dst = append(dst, `{"name":`...)
	dst = appendJSONString(dst, p.Name)
	dst = append(dst, `,"search":`...)
	dst = strconv.AppendBool(dst, p.Search)
	dst = append(dst, `,"extract":`...)
	dst = strconv.AppendBool(dst, p.Extract)
	dst = append(dst, `,"healthy":`...)
	dst = strconv.AppendBool(dst, p.Healthy)
	dst = append(dst, `,"health_score":`...)
	dst = appendFloat(dst, p.HealthScore)
	if p.CircuitState != "" {
		dst = append(dst, `,"circuit_state":`...)
		dst = appendJSONString(dst, p.CircuitState)
	}
	dst = append(dst, `,"cost_per_call":`...)
	dst = appendFloat(dst, p.CostPerCall)
	dst = append(dst, `,"weight":`...)
	dst = appendFloat(dst, p.Weight)
	dst = append(dst, `,"eligible":`...)
	dst = strconv.AppendBool(dst, p.Eligible)
	return append(dst, '}')
}

func appendHealthStatus(dst []byte, s *provider.HealthStatus) []byte {
	dst = append(dst, `{"name":`...)
	dst = appendJSONString(dst, s.Name)
	dst = append(dst, `,"configured":`...)
	dst = strconv.AppendBool(dst, s.Configured)
	dst = append(dst, `,"available_keys":`...)
	dst = strconv.AppendInt(dst, int64(s.AvailableKeys), 10)
	dst = append(dst, `,"status":`...)
	dst = appendJSONString(dst, s.Status)
	if s.HealthScore != 0 {
		dst = append(dst, `,"health_score":`...)
		dst = appendFloat(dst, s.HealthScore)
	}
	if s.CircuitState != "" {
		dst = append(dst, `,"circuit_state":`...)
		dst = appendJSONString(dst, s.CircuitState)
	}
	if s.Search {
		dst = append(dst, `,"search":true`...)
	}
	if s.Extract {
		dst = append(dst, `,"extract":true`...)
	}
	if s.Map {
		dst = append(dst, `,"map":true`...)
	}
	if s.LastError != "" {
		dst = append(dst, `,"last_error":`...)
		dst = appendJSONString(dst, s.LastError)
	}
	if s.LastErrorCode != "" {
		dst = append(dst, `,"last_error_code":`...)
		dst = appendJSONString(dst, s.LastErrorCode)
	}
	if s.LastErrorAt != nil && !s.LastErrorAt.IsZero() {
		dst = append(dst, `,"last_error_at":`...)
		dst = appendJSONString(dst, s.LastErrorAt.Format(time.RFC3339Nano))
	}
	if s.RateLimitedAt != nil && !s.RateLimitedAt.IsZero() {
		dst = append(dst, `,"rate_limited_at":`...)
		dst = appendJSONString(dst, s.RateLimitedAt.Format(time.RFC3339Nano))
	}
	if s.QuotaExhaustedAt != nil && !s.QuotaExhaustedAt.IsZero() {
		dst = append(dst, `,"quota_exhausted_at":`...)
		dst = appendJSONString(dst, s.QuotaExhaustedAt.Format(time.RFC3339Nano))
	}
	if s.LastStatusCode != 0 {
		dst = append(dst, `,"last_status_code":`...)
		dst = strconv.AppendInt(dst, int64(s.LastStatusCode), 10)
	}
	if s.TotalRequests != 0 {
		dst = append(dst, `,"total_requests":`...)
		dst = strconv.AppendInt(dst, s.TotalRequests, 10)
	}
	if s.ErrorCount != 0 {
		dst = append(dst, `,"error_count":`...)
		dst = strconv.AppendInt(dst, s.ErrorCount, 10)
	}
	if s.RateLimitCount != 0 {
		dst = append(dst, `,"rate_limit_count":`...)
		dst = strconv.AppendInt(dst, s.RateLimitCount, 10)
	}
	return append(dst, '}')
}

func appendHealthStatuses(dst []byte, statuses []provider.HealthStatus) []byte {
	dst = append(dst, '[')
	for i := range statuses {
		if i > 0 {
			dst = append(dst, ',')
		}
		dst = appendHealthStatus(dst, &statuses[i])
	}
	return append(dst, ']')
}

func appendHealthResponse(dst []byte, statuses []provider.HealthStatus) []byte {
	dst = append(dst, `{"healthy":`...)
	dst = strconv.AppendBool(dst, provider.HealthyStatuses(statuses))
	dst = append(dst, `,"providers":`...)
	dst = appendHealthStatuses(dst, statuses)
	return append(dst, '}')
}

func appendProvidersResponse(dst []byte, statuses []provider.HealthStatus) []byte {
	dst = append(dst, `{"providers":`...)
	dst = appendHealthStatuses(dst, statuses)
	return append(dst, '}')
}

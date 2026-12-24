package mcp

import (
	"context"
	"errors"
	"fmt"
	"strings"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/jveko/trellis/internal/extract"
	"github.com/jveko/trellis/internal/provider"
	"github.com/jveko/trellis/internal/research"
	"github.com/jveko/trellis/internal/search"
)

// ToolError is the typed error object returned in structuredContent and
// summarized in the text content of MCP tool error results.
type ToolError struct {
	Code              string                 `json:"code"`
	Message           string                 `json:"message"`
	Hint              string                 `json:"hint,omitempty"`
	Retryable         bool                   `json:"retryable"`
	RetryAfterSeconds int                    `json:"retry_after_seconds,omitempty"`
	ProviderErrors    []search.ProviderError `json:"provider_errors,omitempty"`
	Attempts          []provider.ErrorInfo   `json:"attempts,omitempty"`
	URLErrors         []extract.URLError     `json:"url_errors,omitempty"`
	UpstreamCode      string                 `json:"upstream_code,omitempty"`
	RequestID         string                 `json:"request_id,omitempty"`
	Param             string                 `json:"param,omitempty"`
	DocsURL           string                 `json:"docs_url,omitempty"`
}

type toolErrorPayload struct {
	Error ToolError `json:"error"`
}

const (
	toolSearch   = "search"
	toolExtract  = "extract_url"
	toolMap      = "trellis_map"
	toolResearch = "research"
	toolHealth   = "trellis_health"
)

// toolContext carries the calling tool and its effective configured provider
// sets so hints stay tool-aware and never advertise unconfigured providers.
type toolContext struct {
	tool string
	sets ProviderSets
}

func defaultToolContext(err error) toolContext {
	return toolContext{
		tool: inferTool(err),
		sets: effectiveProviderSets(Options{}),
	}
}

func inferTool(err error) string {
	var mapTool *mapToolError
	var mapErr *extract.MapError
	if errors.As(err, &mapTool) || errors.As(err, &mapErr) || errors.Is(err, errMapNotConfigured) {
		return toolMap
	}
	var searchUnknown *search.UnknownProviderError
	var allFailed *search.AllFailedError
	if errors.As(err, &searchUnknown) || errors.As(err, &allFailed) ||
		errors.Is(err, search.ErrNoProviders) || errors.Is(err, search.ErrEmptyQuery) {
		return toolSearch
	}
	var extractUnknown *extract.UnknownProviderError
	var extractInvalid *extract.InvalidRequestError
	var extractFailures *extract.ProviderFailuresError
	var capabilityErr *extract.CapabilityError
	if errors.As(err, &extractUnknown) || errors.As(err, &extractInvalid) ||
		errors.As(err, &extractFailures) || errors.As(err, &capabilityErr) ||
		errors.Is(err, extract.ErrNoProviders) {
		return toolExtract
	}
	var continuation *research.InvalidContinuationError
	if errors.As(err, &continuation) ||
		errors.Is(err, research.ErrInvalidCursor) || errors.Is(err, research.ErrCursorExpired) ||
		errors.Is(err, research.ErrSynthesisUnavailable) || errors.Is(err, research.ErrEmptyQuery) ||
		errors.Is(err, research.ErrUnsupportedMode) || errors.Is(err, research.ErrInvalidStrategy) ||
		errors.Is(err, research.ErrSynthesizeWithCursor) {
		return toolResearch
	}
	return ""
}

// errMapNotConfigured marks the trellis_map tool being called without a
// configured map aggregator.
var errMapNotConfigured = errors.New("map is not configured")

// mapToolError marks errors raised by the trellis_map tool so provider and
// validation hints can be map-specific while preserving the underlying error
// classification and metadata.
type mapToolError struct {
	err error
}

func (e *mapToolError) Error() string {
	if e == nil || e.err == nil {
		return "map failed"
	}
	return e.err.Error()
}

func (e *mapToolError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.err
}

func classifyToolError(err error) ToolError {
	return classifyToolErrorFor(defaultToolContext(err), err)
}

func classifyToolErrorFor(tc toolContext, err error) ToolError {
	if err == nil {
		return ToolError{}
	}
	var mapTool *mapToolError
	mapCall := errors.As(err, &mapTool)
	if mapCall {
		if mapTool.err == nil {
			err = errors.New("map failed")
		} else {
			err = mapTool.err
		}
		if tc.tool == "" {
			tc.tool = toolMap
		}
	}
	if tc.tool == "" {
		tc.tool = inferTool(err)
	}
	if mapCall && errors.Is(err, errMapNotConfigured) {
		return ToolError{
			Code:      "unavailable",
			Message:   err.Error(),
			Hint:      noProvidersHint(toolMap),
			Retryable: false,
		}
	}
	var allFailed *search.AllFailedError
	if errors.As(err, &allFailed) {
		te := ToolError{
			Code:           "provider_error",
			Message:        allFailed.Error(),
			ProviderErrors: append([]search.ProviderError(nil), allFailed.Errors...),
		}
		for _, pe := range allFailed.Errors {
			if pe.Retryable {
				te.Retryable = true
			}
			if pe.RetryAfterSeconds > 0 && (te.RetryAfterSeconds == 0 || pe.RetryAfterSeconds < te.RetryAfterSeconds) {
				te.RetryAfterSeconds = pe.RetryAfterSeconds
			}
		}
		tool := tc.tool
		if tool == "" {
			tool = toolSearch
		}
		te.Hint = providerErrorHint(tool, te.Retryable)
		return te
	}
	var mapErr *extract.MapError
	if errors.As(err, &mapErr) {
		attempts := append([]provider.ErrorInfo(nil), mapErr.Attempts...)
		te := ToolError{
			Code:     "provider_error",
			Message:  err.Error(),
			Attempts: attempts,
		}
		for _, attempt := range attempts {
			if attempt.Retryable {
				te.Retryable = true
			}
			if attempt.RetryAfterSeconds > 0 && (te.RetryAfterSeconds == 0 || attempt.RetryAfterSeconds < te.RetryAfterSeconds) {
				te.RetryAfterSeconds = attempt.RetryAfterSeconds
			}
		}
		applyAttemptsMetadata(&te, attempts)
		tool := tc.tool
		if tool == "" {
			tool = toolMap
		}
		te.Hint = providerErrorHint(tool, te.Retryable)
		return te
	}
	var continuationErr *research.InvalidContinuationError
	if errors.As(err, &continuationErr) {
		hint := continuationErr.Hint()
		if hint == "" {
			hint = continuationHintFor(continuationErr.Param)
		}
		return ToolError{
			Code:      "invalid_request",
			Message:   continuationErr.Error(),
			Hint:      hint,
			Retryable: false,
			Param:     continuationErr.Param,
		}
	}
	var searchUnknown *search.UnknownProviderError
	var extractUnknown *extract.UnknownProviderError
	var extractInvalid *extract.InvalidRequestError
	var extractFailures *extract.ProviderFailuresError
	var capabilityErr *extract.CapabilityError
	switch {
	case errors.As(err, &capabilityErr):
		code := "invalid_request"
		hint := explicitCapabilityHint(tc.tool, capabilityErr.Hint())
		if capabilityErr.Unavailable {
			code = "no_providers"
			hint = capabilityUnavailableHint(tc.tool)
		}
		return ToolError{
			Code:      code,
			Message:   err.Error(),
			Hint:      hint,
			Retryable: false,
		}
	case errors.Is(err, search.ErrNoProviders), errors.Is(err, extract.ErrNoProviders):
		return ToolError{
			Code:      "no_providers",
			Message:   err.Error(),
			Hint:      noProvidersHint(tc.tool),
			Retryable: false,
		}
	case errors.As(err, &searchUnknown):
		return ToolError{
			Code:      "invalid_request",
			Message:   err.Error(),
			Hint:      unknownProviderHint(toolSearch, tc.sets),
			Retryable: false,
			Param:     "provider",
		}
	case errors.As(err, &extractUnknown):
		return ToolError{
			Code:      "invalid_request",
			Message:   err.Error(),
			Hint:      unknownProviderHint(tc.tool, tc.sets),
			Retryable: false,
			Param:     "provider",
		}
	case errors.As(err, &extractInvalid):
		hint := sanitizeAgentHint(extractInvalid.Hint())
		if hint == "" {
			hint = extractInvalidHint(tc.tool, tc.sets)
		}
		return ToolError{
			Code:      "invalid_request",
			Message:   err.Error(),
			Hint:      hint,
			Retryable: false,
			Param:     extractInvalid.Param,
		}
	case errors.As(err, &extractFailures):
		info := extract.ClassifyError(err)
		te := ToolError{
			Code:              operationCodeForProvider(info.Code),
			Message:           "all extraction providers failed for one or more URLs",
			Retryable:         info.Retryable,
			RetryAfterSeconds: info.RetryAfterSeconds,
			Attempts:          append([]provider.ErrorInfo(nil), extractFailures.Failures...),
		}
		applyErrorInfoMetadata(&te, info)
		applyAttemptsMetadata(&te, extractFailures.Failures)
		if te.Code == "timeout" {
			te.Hint = timeoutHint(toolExtract)
		} else {
			te.Hint = providerErrorHint(toolExtract, te.Retryable)
		}
		return te
	case errors.Is(err, research.ErrInvalidCursor):
		return ToolError{
			Code:      "invalid_cursor",
			Message:   err.Error(),
			Hint:      "start a new research call without cursor",
			Retryable: false,
			Param:     "cursor",
		}
	case errors.Is(err, research.ErrCursorExpired):
		return ToolError{
			Code:      "cursor_expired",
			Message:   err.Error(),
			Hint:      "cursor expired; rerun without cursor",
			Retryable: false,
			Param:     "cursor",
		}
	case errors.Is(err, research.ErrSynthesisUnavailable):
		return ToolError{
			Code:      "synthesis_unavailable",
			Message:   err.Error(),
			Hint:      "synthesis is not available in research; remove synthesize",
			Retryable: false,
			Param:     "synthesize",
		}
	case errors.Is(err, research.ErrEmptyQuery), errors.Is(err, search.ErrEmptyQuery):
		return ToolError{
			Code:      "invalid_request",
			Message:   err.Error(),
			Hint:      "provide a non-empty query string",
			Retryable: false,
			Param:     "query",
		}
	case errors.Is(err, research.ErrUnsupportedMode):
		return ToolError{
			Code:      "invalid_request",
			Message:   err.Error(),
			Hint:      "use one of: auto, web, news, docs, research, github, pdf",
			Retryable: false,
			Param:     "mode",
		}
	case errors.Is(err, research.ErrInvalidStrategy):
		return ToolError{
			Code:      "invalid_request",
			Message:   err.Error(),
			Hint:      "use strategy=auto, balanced, or verify",
			Retryable: false,
			Param:     "strategy",
		}
	case errors.Is(err, research.ErrSynthesizeWithCursor):
		return ToolError{
			Code:      "invalid_request",
			Message:   err.Error(),
			Hint:      "start a new research call without cursor and do not send synthesize",
			Retryable: false,
			Param:     "synthesize",
		}
	case errors.Is(err, context.DeadlineExceeded), isTimeoutError(err):
		return ToolError{
			Code:      "timeout",
			Message:   "request timed out",
			Hint:      timeoutHint(tc.tool),
			Retryable: true,
		}
	case errors.Is(err, context.Canceled):
		return ToolError{
			Code:      "canceled",
			Message:   "request canceled",
			Hint:      "retry the tool call if the result is still needed",
			Retryable: true,
		}
	}
	info := provider.ClassifyError(err)
	te := ToolError{
		Code:              operationCodeForProvider(info.Code),
		Message:           info.ErrorText(),
		Hint:              info.Hint,
		Retryable:         info.Retryable,
		RetryAfterSeconds: info.RetryAfterSeconds,
	}
	applyErrorInfoMetadata(&te, info)
	switch te.Code {
	case "timeout":
		te.Hint = timeoutHint(tc.tool)
	case "no_providers":
		te.Hint = noProvidersHint(tc.tool)
	case "provider_error":
		if tc.tool != "" {
			te.Hint = providerErrorHint(tc.tool, te.Retryable)
		}
	}
	return te
}

func noProvidersHint(tool string) string {
	var providerDesc string
	switch tool {
	case toolMap:
		providerDesc = "a map-capable provider (for example Firecrawl or Tavily)"
	case toolResearch:
		providerDesc = "a search provider for research"
	case toolExtract:
		providerDesc = "an extract provider"
	case toolSearch:
		providerDesc = "a search provider"
	default:
		providerDesc = "a provider"
	}
	return "operator must configure or enable " + providerDesc + "; do not retry unchanged; call trellis_health"
}

func capabilityUnavailableHint(tool string) string {
	switch tool {
	case toolMap:
		return "operator must configure or enable a map-capable provider that supports the request; do not retry unchanged; call trellis_health"
	case toolExtract:
		return "operator must configure or enable an extract provider that supports the request; do not retry unchanged; call trellis_health"
	default:
		return "operator must configure or enable a provider that supports the request; do not retry unchanged; call trellis_health"
	}
}

// sanitizeAgentHint removes operator/deployment-only guidance (TRELLIS_*
// environment variable instructions) from hints shown to tool-calling agents.
func sanitizeAgentHint(rawHint string) string {
	hint := strings.TrimSpace(rawHint)
	if hint == "" {
		return ""
	}
	if !strings.Contains(strings.ToUpper(hint), "TRELLIS_") {
		return hint
	}
	kept := make([]string, 0, 2)
	for _, clause := range strings.FieldsFunc(hint, func(r rune) bool { return r == ',' || r == ';' }) {
		clause = strings.TrimSpace(clause)
		if clause == "" || strings.Contains(strings.ToUpper(clause), "TRELLIS_") {
			continue
		}
		kept = append(kept, clause)
	}
	if len(kept) == 0 {
		return ""
	}
	out := strings.Join(kept, ", ")
	out = strings.TrimPrefix(out, "or ")
	out = strings.TrimPrefix(out, "and ")
	return strings.TrimSpace(strings.TrimRight(out, ".;,"))
}

func explicitCapabilityHint(tool, rawHint string) string {
	if hint := sanitizeAgentHint(rawHint); hint != "" {
		return hint
	}
	if tool == toolMap {
		return "use a configured map provider that supports the requested capability or omit the unsupported field; call trellis_health"
	}
	return "use a configured provider that supports the requested capability or retry without the unsupported capability; call trellis_health"
}

func providerErrorHint(tool string, retryable bool) string {
	switch tool {
	case toolSearch:
		if retryable {
			return "retry with fewer max_results or another configured search provider or strategy; inspect provider_errors"
		}
		return "do not retry unchanged; inspect provider_errors and call trellis_health"
	case toolResearch:
		if retryable {
			return "retry with strategy=balanced or verify, fewer scrape_top_n, web_max_results, or page_size, or later; inspect errors and call trellis_health"
		}
		return "do not retry unchanged; inspect errors and call trellis_health"
	case toolExtract:
		if retryable {
			return "retry the failed URLs or another configured extract provider in the fallback chain; inspect per-URL errors and call trellis_health"
		}
		return "do not retry unchanged; retry only the failed URLs with another configured extract provider in the fallback chain or inspect per-URL errors and call trellis_health"
	case toolMap:
		if retryable {
			return "retry with fewer max_results or another configured map provider; inspect attempts and call trellis_health"
		}
		return "do not retry unchanged; try another configured map provider or inspect attempts and call trellis_health"
	default:
		if retryable {
			return "retry later or inspect provider errors and call trellis_health"
		}
		return "do not retry unchanged; inspect provider errors and call trellis_health"
	}
}

func extractAllFailedHint(retryable bool) string {
	if retryable {
		return "retry the failed URLs or another configured extract provider in the fallback chain; inspect url_errors and call trellis_health"
	}
	return "do not retry unchanged; retry only the failed URLs with another configured extract provider in the fallback chain or inspect url_errors and call trellis_health"
}

// extractAllFailedToolError builds the uniform error envelope for an extract
// request where every URL failed. The code is not_found only when every URL
// failed with not_found; retryability is true when any URL error is retryable
// and retry-after is the smallest positive delay.
func extractAllFailedToolError(urlErrors []extract.URLError) ToolError {
	te := ToolError{
		Code:      "provider_error",
		Message:   "all URLs failed to extract",
		URLErrors: append([]extract.URLError(nil), urlErrors...),
	}
	allNotFound := len(urlErrors) > 0
	for _, urlErr := range urlErrors {
		if urlErr.Code != provider.ErrorCodeNotFound {
			allNotFound = false
		}
		if urlErr.Retryable {
			te.Retryable = true
		}
		if urlErr.RetryAfterSeconds > 0 && (te.RetryAfterSeconds == 0 || urlErr.RetryAfterSeconds < te.RetryAfterSeconds) {
			te.RetryAfterSeconds = urlErr.RetryAfterSeconds
		}
		if te.UpstreamCode == "" && urlErr.UpstreamCode != "" {
			te.UpstreamCode = urlErr.UpstreamCode
		}
		if te.RequestID == "" && urlErr.RequestID != "" {
			te.RequestID = urlErr.RequestID
		}
		if te.Param == "" && urlErr.Param != "" {
			te.Param = urlErr.Param
		}
		if te.DocsURL == "" && urlErr.DocsURL != "" {
			te.DocsURL = urlErr.DocsURL
		}
	}
	if allNotFound {
		te.Code = "not_found"
	}
	te.Hint = extractAllFailedHint(te.Retryable)
	return te
}

func timeoutHint(tool string) string {
	switch tool {
	case toolSearch:
		return "retry with fewer max_results"
	case toolResearch:
		return "retry with fewer scrape_top_n, web_max_results, or page_size"
	case toolExtract:
		return "retry with fewer URLs or a smaller max_chars"
	case toolMap:
		return "retry with fewer max_results"
	default:
		return "retry with a smaller request"
	}
}

func unknownProviderHint(tool string, sets ProviderSets) string {
	var values []string
	switch tool {
	case toolSearch:
		values = searchProviderValues(sets)
	case toolExtract:
		values = extractProviderValues(sets)
	case toolMap:
		values = mapProviderValues(sets)
	default:
		values = []string{"auto"}
	}
	return "provider options: " + strings.Join(values, ", ") + "; call trellis_health to see configured providers"
}

func extractInvalidHint(tool string, sets ProviderSets) string {
	if tool == toolMap {
		return "provider options: " + strings.Join(mapProviderValues(sets), ", ") + "; provide a valid http(s) URL and query"
	}
	return "provider options: " + strings.Join(extractProviderValues(sets), ", ") + "; provide 1-20 valid http(s) URLs and valid formats"
}

func continuationHintFor(param string) string {
	if param == "query" {
		return "repeat the original query or omit query; when paginating, send only cursor and optionally the matching query"
	}
	return "when paginating, send only cursor and optionally the matching query; start a new research call for other changes"
}

func applyErrorInfoMetadata(te *ToolError, info provider.ErrorInfo) {
	if te == nil {
		return
	}
	if te.UpstreamCode == "" {
		te.UpstreamCode = info.UpstreamCode
	}
	if te.RequestID == "" {
		te.RequestID = info.RequestID
	}
	if te.Param == "" {
		te.Param = info.Param
	}
	if te.DocsURL == "" {
		te.DocsURL = info.DocsURL
	}
}

func applyAttemptsMetadata(te *ToolError, attempts []provider.ErrorInfo) {
	if te == nil {
		return
	}
	for i := range attempts {
		applyErrorInfoMetadata(te, attempts[i])
	}
}

func operationCodeForProvider(code provider.ErrorCode) string {
	switch code {
	case provider.ErrorCodeTimeout:
		return "timeout"
	case provider.ErrorCodeCanceled:
		return "canceled"
	case provider.ErrorCodeInvalidRequest, provider.ErrorCodeAuthenticationFailed, provider.ErrorCodePermissionDenied:
		return "provider_error"
	case provider.ErrorCodeNotConfigured:
		return "no_providers"
	default:
		return "provider_error"
	}
}

func toolErrorMessage(te ToolError) string {
	msg := strings.TrimSpace(te.Message)
	if msg == "" {
		msg = "tool execution failed"
	}
	text := "Error [" + te.Code + "]: " + escapeUntrustedDelimiters(msg)
	if len(te.ProviderErrors) > 0 {
		parts := make([]string, 0, min(3, len(te.ProviderErrors)))
		for i := range te.ProviderErrors {
			if i >= 3 {
				break
			}
			pe := &te.ProviderErrors[i]
			part := pe.Provider
			if pe.Code != "" {
				part += "=" + string(pe.Code)
			}
			if pe.RetryAfterSeconds > 0 {
				part += fmt.Sprintf("(retry_after=%ds)", pe.RetryAfterSeconds)
			}
			parts = append(parts, part)
		}
		text += " [providers: " + escapeUntrustedDelimiters(strings.Join(parts, ", ")) + "]"
	}
	if te.Retryable && te.RetryAfterSeconds > 0 {
		text += fmt.Sprintf(" Retry after %ds.", te.RetryAfterSeconds)
	} else if te.Retryable {
		text += " Retryable."
	} else {
		text += " Not retryable."
	}
	if te.UpstreamCode != "" {
		text += " Upstream code: " + escapeUntrustedDelimiters(te.UpstreamCode) + "."
	}
	if te.Param != "" {
		text += " Param: " + escapeUntrustedDelimiters(te.Param) + "."
	}
	if te.RequestID != "" {
		text += " Request ID: " + escapeUntrustedDelimiters(te.RequestID) + "."
	}
	if te.DocsURL != "" {
		text += " Docs: " + escapeUntrustedDelimiters(te.DocsURL) + "."
	}
	if te.Hint != "" && !strings.Contains(msg, te.Hint) {
		text += " Hint: " + escapeUntrustedDelimiters(te.Hint)
	}
	return text
}

func toolResultFromError(te ToolError) *sdk.CallToolResult {
	return &sdk.CallToolResult{
		IsError:           true,
		Content:           []sdk.Content{&sdk.TextContent{Text: toolErrorMessage(te)}},
		StructuredContent: toolErrorPayload{Error: te},
	}
}

func errorToolResult(err error) *sdk.CallToolResult {
	te := classifyToolError(err)
	res := toolResultFromError(te)
	res.SetError(err)
	return res
}

func errorToolResultFor(tc toolContext, err error) *sdk.CallToolResult {
	te := classifyToolErrorFor(tc, err)
	res := toolResultFromError(te)
	res.SetError(err)
	return res
}

func invalidRequestResult(param, message, hint string) *sdk.CallToolResult {
	te := ToolError{
		Code:      "invalid_request",
		Message:   message,
		Hint:      hint,
		Retryable: false,
		Param:     param,
	}
	res := toolResultFromError(te)
	res.SetError(errors.New(message))
	return res
}

func noProvidersResult(param, message, hint string) *sdk.CallToolResult {
	te := ToolError{
		Code:      "no_providers",
		Message:   message,
		Hint:      hint,
		Retryable: false,
		Param:     param,
	}
	res := toolResultFromError(te)
	res.SetError(errors.New(message))
	return res
}

func internalErrorToolResult(err error) *sdk.CallToolResult {
	te := ToolError{
		Code:      "internal_error",
		Message:   "internal error",
		Hint:      "server error; do not retry automatically; check logs and trellis_health",
		Retryable: false,
	}
	res := toolResultFromError(te)
	if err != nil {
		res.SetError(err)
	}
	return res
}

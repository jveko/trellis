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
	UpstreamCode      string                 `json:"upstream_code,omitempty"`
	RequestID         string                 `json:"request_id,omitempty"`
	Param             string                 `json:"param,omitempty"`
	DocsURL           string                 `json:"docs_url,omitempty"`
}

type toolErrorPayload struct {
	Error ToolError `json:"error"`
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
	}
	if mapCall && errors.Is(err, errMapNotConfigured) {
		return ToolError{
			Code:      "unavailable",
			Message:   err.Error(),
			Hint:      "configure a map-capable provider key (Firecrawl or Tavily) or call trellis_health; or use search/extract_url",
			Retryable: false,
		}
	}
	var allFailed *search.AllFailedError
	if errors.As(err, &allFailed) {
		te := ToolError{
			Code:           "provider_error",
			Message:        allFailed.Error(),
			Hint:           "call trellis_health and retry with strategy=fast or a specific provider",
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
		return te
	}
	var mapErr *extract.MapError
	if errors.As(err, &mapErr) {
		attempts := append([]provider.ErrorInfo(nil), mapErr.Attempts...)
		te := ToolError{
			Code:     "provider_error",
			Message:  err.Error(),
			Hint:     "call trellis_health to inspect provider status or retry with another map provider",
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
		return te
	}
	var searchUnknown *search.UnknownProviderError
	var extractUnknown *extract.UnknownProviderError
	var extractInvalid *extract.InvalidRequestError
	var extractFailures *extract.ProviderFailuresError
	var capabilityErr *extract.CapabilityError
	switch {
	case errors.As(err, &capabilityErr):
		code := "invalid_request"
		if capabilityErr.Unavailable {
			code = "no_providers"
		}
		hint := capabilityErr.Hint()
		if hint == "" {
			hint = "configure a provider key or call trellis_health"
			if mapCall {
				hint = "configure a map-capable provider key (Firecrawl or Tavily) or call trellis_health"
			}
		}
		return ToolError{
			Code:      code,
			Message:   err.Error(),
			Hint:      hint,
			Retryable: false,
		}
	case errors.Is(err, search.ErrNoProviders), errors.Is(err, extract.ErrNoProviders):
		hint := "configure a provider key or call trellis_health"
		if mapCall {
			hint = "configure a map-capable provider key (Firecrawl or Tavily) or call trellis_health"
		}
		return ToolError{
			Code:      "no_providers",
			Message:   err.Error(),
			Hint:      hint,
			Retryable: false,
		}
	case errors.As(err, &searchUnknown):
		return ToolError{
			Code:    "invalid_request",
			Message: err.Error(),
			Hint:    "provider options: auto, " + strings.Join(provider.SearchPriority(), ", ") + "; call trellis_health to see configured providers",
		}
	case errors.As(err, &extractUnknown):
		hint := "provider options: auto, " + strings.Join(provider.ExtractPriority(), ", ") + ", native; call trellis_health to see configured providers"
		if mapCall {
			hint = "provider options: auto, " + strings.Join(provider.MapProviders(), ", ") + "; call trellis_health to see configured providers"
		}
		return ToolError{
			Code:    "invalid_request",
			Message: err.Error(),
			Hint:    hint,
		}
	case errors.As(err, &extractInvalid):
		hint := extractInvalid.Hint()
		if hint == "" {
			hint = "provider options: auto, " + strings.Join(provider.ExtractPriority(), ", ") + ", native; provide 1-20 valid http(s) URLs and valid formats"
			if mapCall {
				hint = "provider options: auto, " + strings.Join(provider.MapProviders(), ", ") + "; provide a valid http(s) URL and query"
			}
		}
		return ToolError{
			Code:    "invalid_request",
			Message: err.Error(),
			Hint:    hint,
			Param:   extractInvalid.Param,
		}
	case errors.As(err, &extractFailures):
		info := extract.ClassifyError(err)
		te := ToolError{
			Code:              operationCodeForProvider(info.Code),
			Message:           "all extraction providers failed for one or more URLs",
			Hint:              info.Hint,
			Retryable:         info.Retryable,
			RetryAfterSeconds: info.RetryAfterSeconds,
			Attempts:          append([]provider.ErrorInfo(nil), extractFailures.Failures...),
		}
		applyErrorInfoMetadata(&te, info)
		applyAttemptsMetadata(&te, extractFailures.Failures)
		return te
	case errors.Is(err, research.ErrInvalidCursor):
		return ToolError{
			Code:    "invalid_cursor",
			Message: err.Error(),
			Hint:    "start a new research call without cursor",
		}
	case errors.Is(err, research.ErrCursorExpired):
		return ToolError{
			Code:    "cursor_expired",
			Message: err.Error(),
			Hint:    "cursor expired; rerun without cursor",
		}
	case errors.Is(err, research.ErrSynthesisUnavailable):
		return ToolError{
			Code:      "synthesis_unavailable",
			Message:   err.Error(),
			Hint:      "synthesis is not available in research; remove synthesize",
			Retryable: false,
		}
	case errors.Is(err, research.ErrEmptyQuery), errors.Is(err, search.ErrEmptyQuery):
		return ToolError{
			Code:    "invalid_request",
			Message: err.Error(),
			Hint:    "provide a non-empty query string",
		}
	case errors.Is(err, research.ErrUnsupportedMode):
		return ToolError{
			Code:    "invalid_request",
			Message: err.Error(),
			Hint:    "use one of: auto, web, news, docs, research, github, pdf",
		}
	case errors.Is(err, research.ErrInvalidStrategy):
		return ToolError{
			Code:    "invalid_request",
			Message: err.Error(),
			Hint:    "use strategy=auto, fast, balanced, verify, or deep",
		}
	case errors.Is(err, research.ErrSynthesizeWithCursor):
		return ToolError{
			Code:    "invalid_request",
			Message: err.Error(),
			Hint:    "start a new research call without cursor and do not send synthesize",
		}
	case errors.Is(err, context.DeadlineExceeded), isTimeoutError(err):
		return ToolError{
			Code:      "timeout",
			Message:   "request timed out",
			Hint:      "retry with strategy=fast or fewer results/scraped pages and a longer timeout",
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
	return te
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
	} else if deterministicNotRetryable(te.Code) {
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

func deterministicNotRetryable(code string) bool {
	switch code {
	case "no_providers", "synthesis_unavailable", "unavailable", "invalid_cursor", "cursor_expired", "invalid_request":
		return true
	default:
		return false
	}
}

func errorToolResult(err error) *sdk.CallToolResult {
	te := classifyToolError(err)
	res := &sdk.CallToolResult{
		IsError:           true,
		Content:           []sdk.Content{&sdk.TextContent{Text: toolErrorMessage(te)}},
		StructuredContent: toolErrorPayload{Error: te},
	}
	res.SetError(err)
	return res
}

func internalErrorToolResult(err error) *sdk.CallToolResult {
	te := ToolError{
		Code:    "internal_error",
		Message: "internal error",
		Hint:    "retry later; if the problem persists, check server logs and trellis_health",
	}
	res := &sdk.CallToolResult{
		IsError:           true,
		Content:           []sdk.Content{&sdk.TextContent{Text: toolErrorMessage(te)}},
		StructuredContent: toolErrorPayload{Error: te},
	}
	if err != nil {
		res.SetError(err)
	}
	return res
}

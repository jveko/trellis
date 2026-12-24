package provider

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// ErrorsDocsURL is the stable documentation page for provider error codes.
const ErrorsDocsURL = "https://github.com/jveko/trellis/blob/main/docs/errors.md"

// Sentinel errors for the common typed provider failure classes. HTTPError
// unwraps to the matching sentinel so callers can branch with errors.Is
// without parsing messages.
var (
	ErrNoKeys              = errors.New("no API keys configured")
	ErrRateLimited         = errors.New("provider rate limited")
	ErrQuotaExhausted      = errors.New("provider quota exhausted")
	ErrCircuitOpen         = errors.New("provider circuit open")
	ErrUpstreamUnavailable = errors.New("provider upstream unavailable")
	ErrBlockedAddress      = errors.New("blocked private or non-public target address")
	ErrDomainNotAllowed    = errors.New("target domain not allowed by provider policy")
)

// ErrorCode is a stable machine-readable provider error category exposed to
// agents and HTTP/MCP clients.
type ErrorCode string

const (
	ErrorCodeInvalidRequest       ErrorCode = "invalid_request"
	ErrorCodeAuthenticationFailed ErrorCode = "authentication_failed"
	ErrorCodePermissionDenied     ErrorCode = "permission_denied"
	ErrorCodeQuotaExceeded        ErrorCode = "quota_exceeded"
	ErrorCodeRateLimited          ErrorCode = "rate_limited"
	ErrorCodeNotFound             ErrorCode = "not_found"
	ErrorCodeTimeout              ErrorCode = "timeout"
	ErrorCodeCanceled             ErrorCode = "canceled"
	ErrorCodeUpstreamUnavailable  ErrorCode = "upstream_unavailable"
	ErrorCodeCircuitOpen          ErrorCode = "circuit_open"
	ErrorCodeNoContent            ErrorCode = "no_usable_content"
	ErrorCodeNoResults            ErrorCode = "no_results"
	ErrorCodeExtractFailed        ErrorCode = "extract_failed"
	ErrorCodeNotConfigured        ErrorCode = "not_configured"
	ErrorCodeUnknown              ErrorCode = "unknown"
)

// ErrorInfo is a typed, agent-readable explanation of a provider failure.
type ErrorInfo struct {
	Code              ErrorCode `json:"code"`
	Provider          string    `json:"provider,omitempty"`
	Message           string    `json:"message"`
	Hint              string    `json:"hint,omitempty"`
	Detail            string    `json:"detail,omitempty"`
	Retryable         bool      `json:"retryable"`
	RetryAfterSeconds int       `json:"retry_after_seconds,omitempty"`
	StatusCode        int       `json:"status_code,omitempty"`
	UpstreamCode      string    `json:"upstream_code,omitempty"`
	RequestID         string    `json:"request_id,omitempty"`
	Param             string    `json:"param,omitempty"`
	DocsURL           string    `json:"docs_url,omitempty"`
}

// ErrorText renders the friendly message used in error strings and Markdown
// while structured callers can read the typed fields directly.
func (e ErrorInfo) ErrorText() string {
	msg := strings.TrimSpace(e.Message)
	if msg == "" {
		msg = "request failed"
	}
	if e.Detail != "" && !strings.Contains(msg, e.Detail) {
		msg += " (provider detail: " + e.Detail + ")"
	}
	if e.Hint != "" {
		msg += " — " + e.Hint
	}
	return msg
}

// ClassifyError maps provider/client errors to a stable code, retryability,
// retry hint, and friendly explanation. It never includes API keys.
func ClassifyError(err error) ErrorInfo {
	if err == nil {
		return ErrorInfo{}
	}
	info := classifyError(err)
	if info.Code != "" {
		info.DocsURL = ErrorsDocsURL + "#" + string(info.Code)
	}
	return info
}

func classifyError(err error) ErrorInfo {
	var httpErr *HTTPError
	if errors.As(err, &httpErr) {
		return classifyHTTPError(httpErr)
	}
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return ErrorInfo{
			Code:      ErrorCodeTimeout,
			Message:   "request timed out",
			Hint:      "retry later or reduce scope (fewer results/URLs, lower depth)",
			Retryable: true,
		}
	case errors.Is(err, context.Canceled):
		return ErrorInfo{
			Code:      ErrorCodeCanceled,
			Message:   "request canceled",
			Hint:      "retry if you still need the result",
			Retryable: false,
		}
	case errors.Is(err, ErrNoKeys):
		return ErrorInfo{
			Code:      ErrorCodeNotConfigured,
			Message:   "provider is not configured with an API key",
			Hint:      "set the provider API key or disable/remove this provider",
			Retryable: false,
		}
	case errors.Is(err, ErrCircuitOpen):
		return ErrorInfo{
			Code:      ErrorCodeCircuitOpen,
			Message:   "provider circuit is open after repeated failures",
			Hint:      "wait for the half-open probe or use another provider/strategy",
			Retryable: true,
		}
	case errors.Is(err, ErrQuotaExhausted):
		return ErrorInfo{
			Code:      ErrorCodeQuotaExceeded,
			Message:   "provider quota or plan limit exceeded",
			Hint:      "upgrade the plan or top up the account, or use another provider",
			Retryable: false,
		}
	case errors.Is(err, ErrRateLimited):
		return ErrorInfo{
			Code:      ErrorCodeRateLimited,
			Message:   "provider rate limit exceeded",
			Hint:      "wait for the provider reset window or use another provider",
			Retryable: true,
		}
	case errors.Is(err, ErrUpstreamUnavailable):
		return ErrorInfo{
			Code:      ErrorCodeUpstreamUnavailable,
			Message:   "provider temporarily unavailable",
			Hint:      "retry later or use another provider",
			Retryable: true,
		}
	case errors.Is(err, ErrBlockedAddress):
		return ErrorInfo{
			Code:      ErrorCodeInvalidRequest,
			Message:   "blocked private or non-public target address",
			Hint:      "use a public http(s) URL, or set TRELLIS_ALLOW_PRIVATE_IPS=true only if you trust private targets",
			Retryable: false,
		}
	case errors.Is(err, ErrDomainNotAllowed):
		return ErrorInfo{
			Code:      ErrorCodeInvalidRequest,
			Message:   "target domain not allowed by provider domain policy",
			Hint:      "check TRELLIS_NATIVE_ALLOWED_DOMAINS and allow this host, or use a different URL",
			Retryable: false,
		}
	}
	lower := strings.ToLower(err.Error())
	switch {
	case strings.Contains(lower, "no api keys configured"):
		return ErrorInfo{
			Code:      ErrorCodeNotConfigured,
			Message:   "provider is not configured with an API key",
			Hint:      "set the provider API key or disable/remove this provider",
			Retryable: false,
		}
	case strings.Contains(lower, "circuit open"):
		return ErrorInfo{
			Code:      ErrorCodeCircuitOpen,
			Message:   "provider circuit is open after repeated failures",
			Hint:      "wait for the half-open probe or use another provider/strategy",
			Retryable: true,
		}
	case strings.Contains(lower, "cooling down"):
		return ErrorInfo{
			Code:      ErrorCodeRateLimited,
			Message:   "all configured API keys are cooling down",
			Hint:      "wait for the cooldown or add another key/provider",
			Retryable: true,
		}
	}
	msg := compactDetail(err.Error())
	if msg == "" {
		msg = "request failed"
	}
	return ErrorInfo{Code: ErrorCodeUnknown, Message: msg}
}

func classifyHTTPError(e *HTTPError) ErrorInfo {
	info := ErrorInfo{
		Provider:   e.Provider,
		StatusCode: e.Status,
		Retryable:  e.Retryable,
		Detail:     compactDetail(e.Body),
	}
	bodyUpstream, bodyRequestID, bodyParam := extractBodyMetadata(e.Body)
	info.UpstreamCode = firstMetadataValue(e.UpstreamCode, bodyUpstream)
	info.RequestID = firstMetadataValue(e.RequestID, bodyRequestID)
	info.Param = firstMetadataValue(e.Param, bodyParam)
	if e.RetryAfter > 0 {
		info.RetryAfterSeconds = int((e.RetryAfter + time.Second - 1) / time.Second)
		if info.RetryAfterSeconds < 1 {
			info.RetryAfterSeconds = 1
		}
	}
	if e.TargetStatus > 0 {
		info.Detail = ""
		info.StatusCode = e.TargetStatus
		info.Retryable = e.Retryable
		switch {
		case e.TargetStatus == http.StatusNotFound:
			info.Code = ErrorCodeNotFound
			info.Message = "target returned HTTP 404"
			info.Hint = "verify the URL; the target page was not found"
			info.Retryable = false
		case e.TargetStatus == http.StatusGone:
			info.Code = ErrorCodeNotFound
			info.Message = "target returned HTTP 410"
			info.Hint = "verify the URL; the target page is no longer available"
			info.Retryable = false
		case e.TargetStatus == http.StatusUnauthorized || e.TargetStatus == http.StatusForbidden:
			info.Code = ErrorCodeInvalidRequest
			info.Message = fmt.Sprintf("target returned HTTP %d", e.TargetStatus)
			info.Hint = "the target denied access; try another URL or extraction provider"
			info.Retryable = false
		case e.TargetStatus == http.StatusTooManyRequests:
			info.Code = ErrorCodeRateLimited
			info.Message = "target returned HTTP 429"
			info.Hint = "retry later or use another extraction provider"
		case e.TargetStatus == http.StatusRequestTimeout || e.TargetStatus == http.StatusGatewayTimeout:
			info.Code = ErrorCodeTimeout
			info.Message = fmt.Sprintf("target returned HTTP %d", e.TargetStatus)
			info.Hint = "retry later or use another extraction provider"
		case e.TargetStatus >= 500:
			info.Code = ErrorCodeUpstreamUnavailable
			info.Message = fmt.Sprintf("target returned HTTP %d", e.TargetStatus)
			info.Hint = "retry later or use another extraction provider"
		default:
			info.Code = ErrorCodeInvalidRequest
			info.Message = fmt.Sprintf("target returned HTTP %d", e.TargetStatus)
			info.Hint = "verify the URL; the target rejected the request"
			info.Retryable = false
		}
		return info
	}
	lower := strings.ToLower(e.Body)
	status := e.Status

	switch {
	case status == 0:
		info.Retryable = false
		switch {
		case lower == "":
			info.Code = ErrorCodeUnknown
			info.Message = "provider request failed"
		case strings.Contains(lower, "no results"), strings.Contains(lower, "empty content"),
			strings.Contains(lower, "no usable"), strings.Contains(lower, "empty"),
			strings.Contains(lower, "unsupported content"):
			info.Code = ErrorCodeNoContent
			info.Message = "no usable content returned"
			info.Hint = "try another provider/URL or force_fresh; fallback providers are attempted automatically"
		default:
			info.Code = ErrorCodeUnknown
			info.Message = info.Detail
			info.Detail = ""
		}
	case status == 429 && strings.Contains(lower, "cooling"):
		info.Code = ErrorCodeRateLimited
		info.Message = "HTTP 429 rate limited: all configured API keys are cooling down"
		info.Detail = ""
		info.Retryable = true
		if info.RetryAfterSeconds > 0 {
			info.Hint = fmt.Sprintf("wait %ds or add another API key/provider", info.RetryAfterSeconds)
		} else {
			info.Hint = "wait for the cooldown or add another API key/provider"
		}
	case status == 429:
		if isTerminalQuotaBody(lower) {
			info.Code = ErrorCodeQuotaExceeded
			info.Message = "HTTP 429 quota or plan limit exceeded"
			info.Retryable = false
			info.Hint = "upgrade the plan or raise the quota/limit; retrying this request will not help"
			break
		}
		info.Code = ErrorCodeRateLimited
		info.Message = "HTTP 429 rate limit exceeded"
		info.Retryable = e.Retryable
		if info.RetryAfterSeconds > 0 {
			info.Hint = fmt.Sprintf("retry after %ds; keys rotate automatically and the client waits/retries when timeout budget allows", info.RetryAfterSeconds)
		} else {
			info.Hint = "wait for the provider reset window; keys rotate automatically and the client waits/retries when timeout budget allows"
		}
	case status == 402:
		info.Code = ErrorCodeQuotaExceeded
		info.Message = "HTTP 402 credits exhausted"
		info.Retryable = false
		info.Hint = "top up or upgrade the provider account, or use another provider; do not retry unchanged"
	case status == 432 || status == 433:
		info.Code = ErrorCodeQuotaExceeded
		info.Message = fmt.Sprintf("HTTP %d plan or usage limit exceeded", status)
		info.Retryable = false
		info.Hint = "upgrade the plan or raise the workspace/API-key limit; retrying unchanged will not help"
	case status == 434:
		info.Code = ErrorCodeRateLimited
		info.Message = "HTTP 434 live-content capacity temporarily unavailable"
		info.Retryable = e.Retryable
		info.Hint = "retry shortly, or omit force_fresh to use cached results"
	case status == 401:
		info.Code = ErrorCodeAuthenticationFailed
		info.Message = "HTTP 401 authentication failed (invalid or revoked API key)"
		info.Retryable = false
		info.Hint = "update the key with 'trellis keys' or the provider API key env var; check account status"
	case status == 403:
		info.Code = ErrorCodePermissionDenied
		info.Message = "HTTP 403 permission denied"
		info.Retryable = false
		info.Hint = "check API key scopes, plan entitlements, and account restrictions; retrying unchanged will not help"
	case status == 408 || status == 504:
		info.Code = ErrorCodeTimeout
		info.Message = fmt.Sprintf("HTTP %d request timed out", status)
		info.Retryable = e.Retryable
		info.Hint = "reduce scope (fewer results/URLs, lower depth) or retry later; fallback providers are tried"
	case status == 404:
		info.Code = ErrorCodeNotFound
		info.Message = "HTTP 404 provider endpoint or resource not found"
		info.Retryable = false
		info.Hint = "check the provider base URL, model, and endpoint configuration"
	case status == 400 || status == 422:
		info.Code = ErrorCodeInvalidRequest
		info.Message = fmt.Sprintf("HTTP %d request validation failed", status)
		info.Retryable = false
		info.Hint = "check request fields against provider limits (query length, domains, dates, filters, formats); retrying unchanged will fail"
	case status >= 500:
		if strings.Contains(lower, "circuit open") {
			info.Code = ErrorCodeCircuitOpen
			info.Message = fmt.Sprintf("HTTP %d circuit open after repeated provider failures", status)
			info.Retryable = true
			if info.RetryAfterSeconds > 0 {
				info.Hint = fmt.Sprintf("wait about %ds for the half-open probe or use another provider/strategy", info.RetryAfterSeconds)
			} else {
				info.Hint = "wait for the half-open probe or use another provider/strategy"
			}
		} else {
			info.Code = ErrorCodeUpstreamUnavailable
			info.Message = fmt.Sprintf("HTTP %d provider temporarily unavailable", status)
			info.Retryable = e.Retryable
			info.Hint = "retry later or use another provider"
		}
	default:
		info.Code = ErrorCodeUnknown
		if info.Detail != "" {
			info.Message = fmt.Sprintf("HTTP %d provider error: %s", status, info.Detail)
			info.Detail = ""
		} else {
			info.Message = fmt.Sprintf("HTTP %d provider error", status)
		}
	}
	if info.Code != "" {
		info.DocsURL = ErrorsDocsURL + "#" + string(info.Code)
	}
	return info
}

func isTerminalQuotaBody(lower string) bool {
	for _, marker := range []string{
		"quota_limited",
		"spend_cap_exceeded",
		"index_daily_limit",
		"daily research index limit",
	} {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}

func compactDetail(s string) string {
	s = strings.Join(strings.Fields(strings.TrimSpace(s)), " ")
	if truncated, cut := Truncate(s, maxErrorBodyLen); cut {
		s = truncated + "..."
	}
	return s
}

// extractBodyMetadata pulls machine-readable upstream error fields out of a
// JSON error body without depending on any provider's full schema. It accepts
// common shapes such as {"error":{"code":"...","param":"..."},"request_id":...},
// flat {"code":...,"type":...,"requestId":...} payloads, and FastAPI
// validation envelopes such as
// {"detail":[{"type":"missing","loc":["body","country"],"msg":"Field required"}]}.
func extractBodyMetadata(body string) (upstreamCode, requestID, param string) {
	trimmed := strings.TrimSpace(body)
	if trimmed == "" || !strings.HasPrefix(trimmed, "{") {
		return "", "", ""
	}
	var root map[string]any
	if err := json.Unmarshal([]byte(trimmed), &root); err != nil {
		return "", "", ""
	}
	var errObj map[string]any
	var errorsObj map[string]any
	fastapiDetail := false
	if nested, ok := root["error"].(map[string]any); ok {
		errObj = nested
	} else if nested, ok := root["detail"].(map[string]any); ok {
		errObj = nested
	} else if items, ok := root["detail"].([]any); ok {
		fastapiDetail = true
		for _, item := range items {
			if nested, ok := item.(map[string]any); ok {
				errObj = nested
				break
			}
		}
	}
	if items, ok := root["errors"].([]any); ok {
		for _, item := range items {
			if nested, ok := item.(map[string]any); ok {
				errorsObj = nested
				break
			}
		}
	}
	pick := func(m map[string]any, keys ...string) string {
		if m == nil {
			return ""
		}
		for _, key := range keys {
			if value, ok := m[key].(string); ok && strings.TrimSpace(value) != "" {
				return value
			}
		}
		return ""
	}
	rootErrorCode := ""
	if pick(root, "message") != "" {
		rootErrorCode = pick(root, "error")
	}
	upstreamCode = firstMetadataValue(
		pick(errObj, "code"),
		pick(errorsObj, "code"),
		pick(root, "code"),
		rootErrorCode,
	)
	if upstreamCode == "" && !fastapiDetail {
		upstreamCode = firstMetadataValue(
			pick(errObj, "tag"),
			pick(errorsObj, "title"),
			pick(root, "tag"),
			pick(errorsObj, "type"),
			pick(errObj, "type"),
			pick(root, "type"),
		)
	}
	requestID = firstMetadataValue(
		pick(errObj, "request_id", "requestId", "id"),
		pick(root, "request_id", "requestId", "id"),
	)
	param = firstMetadataValue(
		pick(errObj, "param", "parameter"),
		pick(root, "param", "parameter"),
		paramFromLocation(errObj),
	)
	return sanitizeMetadataValue(upstreamCode), sanitizeMetadataValue(requestID), sanitizeMetadataValue(param)
}

// paramFromLocation derives a request parameter name from a validation
// error's location path, e.g. ["body","country"] -> "country" and
// ["body","filter","country"] -> "filter.country".
func paramFromLocation(errObj map[string]any) string {
	if errObj == nil {
		return ""
	}
	loc, ok := errObj["loc"].([]any)
	if !ok || len(loc) == 0 {
		return ""
	}
	parts := make([]string, 0, len(loc))
	for _, raw := range loc {
		switch value := raw.(type) {
		case string:
			if trimmed := strings.TrimSpace(value); trimmed != "" {
				parts = append(parts, trimmed)
			}
		case float64:
			parts = append(parts, strconv.FormatFloat(value, 'f', -1, 64))
		case int:
			parts = append(parts, strconv.Itoa(value))
		case int64:
			parts = append(parts, strconv.FormatInt(value, 10))
		}
	}
	if len(parts) == 0 {
		return ""
	}
	switch strings.ToLower(parts[0]) {
	case "body", "query", "path", "header", "cookie":
		if len(parts) == 1 {
			return ""
		}
		parts = parts[1:]
	}
	return strings.Join(parts, ".")
}

// extractErrorText returns the human-readable error message from common JSON
// error envelopes ({"detail":{"error":"..."}}, {"detail":"..."},
// {"detail":[{"msg":"..."}]}, {"error":{"message":"..."}}, {"error":"..."},
// {"message":"..."}).
func extractErrorText(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || !strings.HasPrefix(trimmed, "{") {
		return ""
	}
	var root map[string]any
	if err := json.Unmarshal([]byte(trimmed), &root); err != nil {
		return ""
	}
	if detail, ok := root["detail"].(map[string]any); ok {
		if v, ok := detail["error"].(string); ok && strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
		if v, ok := detail["message"].(string); ok && strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	if items, ok := root["detail"].([]any); ok {
		for _, item := range items {
			switch detail := item.(type) {
			case string:
				if trimmed := strings.TrimSpace(detail); trimmed != "" {
					return trimmed
				}
			case map[string]any:
				for _, key := range []string{"msg", "message", "error", "detail"} {
					if v, ok := detail[key].(string); ok && strings.TrimSpace(v) != "" {
						return strings.TrimSpace(v)
					}
				}
			}
		}
	}
	if detail, ok := root["detail"].(string); ok && strings.TrimSpace(detail) != "" {
		return strings.TrimSpace(detail)
	}
	if errObj, ok := root["error"].(map[string]any); ok {
		for _, key := range []string{"message", "error", "detail"} {
			if v, ok := errObj[key].(string); ok && strings.TrimSpace(v) != "" {
				return strings.TrimSpace(v)
			}
		}
	}
	if items, ok := root["errors"].([]any); ok {
		for _, item := range items {
			switch entry := item.(type) {
			case string:
				if trimmed := strings.TrimSpace(entry); trimmed != "" {
					return trimmed
				}
			case map[string]any:
				for _, key := range []string{"message", "title", "error", "detail"} {
					if v, ok := entry[key].(string); ok && strings.TrimSpace(v) != "" {
						return strings.TrimSpace(v)
					}
				}
			}
		}
	}
	if message, ok := root["message"].(string); ok && strings.TrimSpace(message) != "" {
		return strings.TrimSpace(message)
	}
	if errText, ok := root["error"].(string); ok && strings.TrimSpace(errText) != "" {
		return strings.TrimSpace(errText)
	}
	return ""
}

func firstMetadataValue(values ...string) string {
	for _, value := range values {
		if cleaned := sanitizeMetadataValue(value); cleaned != "" {
			return cleaned
		}
	}
	return ""
}

const maxMetadataLen = 128

// sanitizeMetadataValue keeps upstream metadata short and single-line so it is
// safe to expose to agents and persist in logs.
func sanitizeMetadataValue(value string) string {
	value = strings.Join(strings.Fields(strings.TrimSpace(value)), " ")
	if value == "" {
		return ""
	}
	if truncated, cut := Truncate(value, maxMetadataLen); cut {
		value = strings.TrimSpace(truncated)
	}
	return value
}

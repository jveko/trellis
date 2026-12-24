// Package jina implements the Jina Reader extract provider.
package jina

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jveko/trellis/internal/health"
	"github.com/jveko/trellis/internal/keypool"
	"github.com/jveko/trellis/internal/provider"
)

const (
	// DefaultBaseURL is the production Jina Reader endpoint.
	DefaultBaseURL = "https://r.jina.ai"

	defaultMaxChars    = 8000
	defaultCooldown    = 5 * time.Second
	extractMaxAttempts = 2
	maxResponseBytes   = 8 << 20
	maxErrorBodyLen    = 240
	maxCooldown        = 10 * time.Minute
)

// Config configures a Jina Reader provider.
type Config struct {
	APIKeys       []string
	BaseURL       string
	Client        *http.Client
	ReenableAfter time.Duration
	Keys          *keypool.Pool
	Breaker       *health.CircuitBreaker
	Logger        *slog.Logger
	Keyless       bool
}

// Provider extracts readable content through the Jina Reader API.
type Provider struct {
	baseURL string
	client  *http.Client
	keys    *keypool.Pool
	breaker *health.CircuitBreaker
	logger  *slog.Logger
	keyless bool

	keylessCooldownMu    sync.Mutex
	keylessCooldownUntil time.Time
}

// New builds a Jina Reader provider from cfg.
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
		keyless: cfg.Keyless,
	}
}

// Name returns the provider name.
func (p *Provider) Name() string { return "jina" }

// ReportsTargetStatus reports that Jina target 404/410 status handling rejects
// missing pages itself.
func (p *Provider) ReportsTargetStatus() bool { return true }

// Capabilities reports the provider's supported product capabilities.
func (p *Provider) Capabilities() provider.Capabilities {
	return provider.Capabilities{provider.CapExtract}
}

// AvailableKeys reports how many API keys are currently ready. A keyless
// provider has no pooled keys and reports zero.
func (p *Provider) AvailableKeys() int { return p.keys.Available() }

// CircuitState reports the current circuit breaker state.
func (p *Provider) CircuitState() string { return p.breaker.State() }

type extractRequest struct {
	URL string `json:"url"`
}

type extractData struct {
	Title          string  `json:"title"`
	Description    string  `json:"description"`
	URL            string  `json:"url"`
	FinalURL       string  `json:"finalUrl"`
	Content        string  `json:"content"`
	Text           string  `json:"text"`
	HTML           string  `json:"html"`
	Warning        string  `json:"warning"`
	HTTPStatus     int     `json:"httpStatus"`
	HTTPStatusText string  `json:"httpStatusText"`
	RetryAfter     float64 `json:"retryAfter"`
	RetryAfterDate string  `json:"retryAfterDate"`
	Metadata       struct {
		Lang string `json:"lang"`
	} `json:"metadata"`
}

type extractResponse struct {
	Code            int          `json:"code"`
	Status          int          `json:"status"`
	Data            *extractData `json:"data"`
	Name            string       `json:"name"`
	Message         string       `json:"message"`
	ReadableMessage string       `json:"readableMessage"`
	RetryAfter      float64      `json:"retryAfter"`
	RetryAfterDate  string       `json:"retryAfterDate"`
}

// resolveRespondWith maps requested output formats to the Jina Reader mode.
// Jina's default "content" mode returns readability-extracted markdown, so
// markdown/md requests map to content instead of the full-page markdown mode.
// html and text map directly.
func resolveRespondWith(formats []string) string {
	for _, raw := range formats {
		switch strings.ToLower(strings.TrimSpace(raw)) {
		case "html":
			return "html"
		case "text":
			return "text"
		case "markdown", "md", "content":
			return "content"
		}
	}
	return "content"
}

// Extract fetches readable content for one URL with Jina Reader.
func (p *Provider) Extract(ctx context.Context, q provider.ExtractQuery) (provider.ExtractResult, error) {
	respondWith := resolveRespondWith(q.Formats)
	payload, err := json.Marshal(extractRequest{URL: q.URL})
	if err != nil {
		return provider.ExtractResult{}, fmt.Errorf("jina: encode request: %w", err)
	}
	var (
		resp      extractResponse
		activeKey string
	)
	switch {
	case p.keys.Len() > 0:
		err = provider.DoWithKeysOpts(ctx, p.Name(), p.client, p.keys, provider.DoOptions{
			Logger:            p.logger,
			MaxAttempts:       extractMaxAttempts,
			StopOnTimeout:     true,
			Breaker:           p.breaker,
			ForbiddenTerminal: true,
			DefaultCooldown:   defaultCooldown,
			ResponseError: func() *provider.HTTPError {
				return p.envelopeHTTPError(resp, activeKey)
			},
			ResponseRetryAfter: func(_ int, body []byte) time.Duration {
				return parseRetryAfterBody(body)
			},
		}, func(ctx context.Context, key string) (*http.Request, error) {
			activeKey = key
			return p.newRequest(ctx, key, payload, respondWith, q.ForceFresh)
		}, &resp)
		if err != nil {
			return provider.ExtractResult{}, err
		}
	case p.keyless:
		if err := p.doKeyless(ctx, payload, respondWith, q.ForceFresh, &resp); err != nil {
			return provider.ExtractResult{}, err
		}
	default:
		return provider.ExtractResult{}, fmt.Errorf("jina: %w", provider.ErrNoKeys)
	}
	return p.mapResponse(resp, q, respondWith, activeKey)
}

func (p *Provider) newRequest(
	ctx context.Context,
	key string,
	payload []byte,
	respondWith string,
	forceFresh bool,
) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.baseURL+"/", bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("X-Respond-With", respondWith)
	if forceFresh {
		req.Header.Set("X-No-Cache", "true")
	}
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	return req, nil
}

func (p *Provider) keylessCooldown() time.Duration {
	p.keylessCooldownMu.Lock()
	defer p.keylessCooldownMu.Unlock()
	if p.keylessCooldownUntil.IsZero() {
		return 0
	}
	remaining := time.Until(p.keylessCooldownUntil)
	if remaining <= 0 {
		p.keylessCooldownUntil = time.Time{}
		return 0
	}
	return remaining
}

func (p *Provider) setKeylessCooldown(cooldown time.Duration) {
	if cooldown <= 0 {
		return
	}
	until := time.Now().Add(cooldown)
	p.keylessCooldownMu.Lock()
	if until.After(p.keylessCooldownUntil) {
		p.keylessCooldownUntil = until
	}
	p.keylessCooldownMu.Unlock()
}

func keylessCooldownError(wait time.Duration) *provider.HTTPError {
	if wait < time.Millisecond {
		wait = time.Millisecond
	}
	return &provider.HTTPError{
		Provider:   "jina",
		Status:     http.StatusTooManyRequests,
		Body:       fmt.Sprintf("keyless cooldown active; retry after %ds", int(math.Ceil(wait.Seconds()))),
		Retryable:  true,
		RetryAfter: wait,
	}
}

// doKeyless sends one unauthenticated request. Provider-local keyless rate
// limits use a cooldown instead of the circuit breaker so target/keyless
// throttling never opens the process-wide breaker or shortens RetryAfter.
func (p *Provider) doKeyless(
	ctx context.Context,
	payload []byte,
	respondWith string,
	forceFresh bool,
	out *extractResponse,
) error {
	if wait := p.keylessCooldown(); wait > 0 {
		return keylessCooldownError(wait)
	}
	if ok, retryAfter := p.breaker.Allow(); !ok {
		return &provider.HTTPError{
			Provider:   p.Name(),
			Status:     http.StatusServiceUnavailable,
			Body:       fmt.Sprintf("circuit open; retry after %ds", int(retryAfter.Seconds()+0.999)),
			Retryable:  true,
			RetryAfter: retryAfter,
		}
	}
	release, slotErr := provider.AcquireSlot(ctx, "jina-keyless")
	if slotErr != nil {
		p.breaker.ReleaseProbe()
		return fmt.Errorf("jina: %w", slotErr)
	}
	defer release()
	if wait := p.keylessCooldown(); wait > 0 {
		p.breaker.ReleaseProbe()
		return keylessCooldownError(wait)
	}
	req, err := p.newRequest(ctx, "", payload, respondWith, forceFresh)
	if err != nil {
		p.breaker.ReleaseProbe()
		return fmt.Errorf("jina: build request: %w", err)
	}
	resp, err := p.client.Do(req)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			p.breaker.ReleaseProbe()
			return fmt.Errorf("jina: %w", ctxErr)
		}
		p.breaker.RecordOutcome(0, true)
		return fmt.Errorf("jina: request failed: %w", err)
	}
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	_ = resp.Body.Close()
	if readErr != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			p.breaker.ReleaseProbe()
			return fmt.Errorf("jina: %w", ctxErr)
		}
		p.breaker.RecordOutcome(0, true)
		return fmt.Errorf("jina: read response: %w", readErr)
	}
	if len(body) > maxResponseBytes {
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			p.breaker.ReleaseProbe()
			return fmt.Errorf("jina: response body exceeds %d bytes", maxResponseBytes)
		}
		body = body[:maxResponseBytes]
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		if err := json.Unmarshal(body, out); err != nil {
			p.breaker.ReleaseProbe()
			return fmt.Errorf("jina: decode response: %w", err)
		}
		if envErr := p.envelopeHTTPError(*out, ""); envErr != nil {
			if envErr.Status == http.StatusTooManyRequests {
				cooldown := parseRetryAfterHeader(resp.Header.Get("Retry-After"))
				if cooldown <= 0 {
					cooldown = envErr.RetryAfter
				}
				if cooldown <= 0 {
					cooldown = parseRetryAfterBody(body)
				}
				if cooldown <= 0 {
					cooldown = defaultCooldown
				}
				p.setKeylessCooldown(cooldown)
				p.breaker.RecordOutcome(http.StatusTooManyRequests, false)
				envErr.RetryAfter = cooldown
				return envErr
			}
			p.breaker.RecordOutcome(envErr.Status, false)
			return envErr
		}
		p.breaker.RecordOutcome(resp.StatusCode, false)
		return nil
	}
	if resp.StatusCode >= 500 {
		p.breaker.RecordOutcome(resp.StatusCode, false)
	} else {
		// 429/402 and target-specific 4xx responses are not provider health
		// failures; never let them open the process-wide breaker.
		p.breaker.ReleaseProbe()
	}
	httpErr := &provider.HTTPError{
		Provider: p.Name(),
		Status:   resp.StatusCode,
		Body:     bodySnippet(body),
	}
	switch {
	case resp.StatusCode == http.StatusTooManyRequests:
		cooldown := parseRetryAfterHeader(resp.Header.Get("Retry-After"))
		if cooldown <= 0 {
			cooldown = parseRetryAfterBody(body)
		}
		if cooldown <= 0 {
			cooldown = defaultCooldown
		}
		p.setKeylessCooldown(cooldown)
		httpErr.Retryable = true
		httpErr.RetryAfter = cooldown
	case resp.StatusCode >= 500:
		httpErr.Retryable = true
	}
	return httpErr
}

func (p *Provider) envelopeHTTPError(resp extractResponse, key string) *provider.HTTPError {
	if resp.Code < 400 {
		return nil
	}
	body := firstNonEmpty(resp.ReadableMessage, resp.Message, resp.Name, "request failed")
	if key != "" {
		body = provider.RedactKey(body, key)
	}
	return &provider.HTTPError{
		Provider:   p.Name(),
		Status:     resp.Code,
		Body:       body,
		Retryable:  resp.Code == http.StatusTooManyRequests || resp.Code >= 500,
		RetryAfter: envelopeRetryAfter(resp),
	}
}

func envelopeRetryAfter(resp extractResponse) time.Duration {
	seconds := resp.RetryAfter
	date := resp.RetryAfterDate
	if resp.Data != nil {
		if seconds <= 0 {
			seconds = resp.Data.RetryAfter
		}
		if date == "" {
			date = resp.Data.RetryAfterDate
		}
	}
	return retryAfterHints(seconds, date)
}

func (p *Provider) mapResponse(
	resp extractResponse,
	q provider.ExtractQuery,
	respondWith string,
	key string,
) (provider.ExtractResult, error) {
	if envErr := p.envelopeHTTPError(resp, key); envErr != nil {
		return provider.ExtractResult{}, envErr
	}
	if resp.Data == nil {
		return provider.ExtractResult{}, &provider.HTTPError{Provider: p.Name(), Body: "empty content"}
	}
	data := resp.Data
	content := data.Content
	if strings.TrimSpace(content) == "" {
		switch respondWith {
		case "text":
			content = data.Text
		case "html":
			content = data.HTML
		}
	}
	if strings.TrimSpace(content) == "" {
		return provider.ExtractResult{}, &provider.HTTPError{Provider: p.Name(), Body: "empty content"}
	}
	if data.HTTPStatus == http.StatusNotFound || data.HTTPStatus == http.StatusGone {
		return provider.ExtractResult{}, &provider.HTTPError{
			Provider:     p.Name(),
			Status:       data.HTTPStatus,
			Body:         fmt.Sprintf("target returned HTTP %d", data.HTTPStatus),
			TargetStatus: data.HTTPStatus,
		}
	}
	maxChars := q.MaxChars
	if maxChars <= 0 {
		maxChars = defaultMaxChars
	}
	content, truncated := provider.Truncate(content, maxChars)
	var warnings []string
	if warning := provider.RedactKey(data.Warning, key); warning != "" {
		warnings = append(warnings, warning)
	}
	return provider.ExtractResult{
		URL:         firstNonEmpty(data.FinalURL, data.URL, q.URL),
		Title:       data.Title,
		Description: data.Description,
		Language:    data.Metadata.Lang,
		Content:     content,
		Truncated:   truncated,
		Provider:    p.Name(),
		Warnings:    warnings,
	}, nil
}

func parseRetryAfterHeader(value string) time.Duration {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0
	}
	if seconds, err := strconv.ParseInt(value, 10, 64); err == nil {
		if seconds <= 0 {
			return 0
		}
		if seconds >= int64(maxCooldown/time.Second) {
			return maxCooldown
		}
		return time.Duration(seconds) * time.Second
	} else if errors.Is(err, strconv.ErrRange) && !strings.HasPrefix(value, "-") {
		return maxCooldown
	}
	if t, err := http.ParseTime(value); err == nil {
		d := time.Until(t)
		if d <= 0 {
			return 0
		}
		return min(d, maxCooldown)
	}
	return 0
}

type retryAfterBody struct {
	RetryAfter     float64 `json:"retryAfter"`
	RetryAfterDate string  `json:"retryAfterDate"`
	Data           *struct {
		RetryAfter     float64 `json:"retryAfter"`
		RetryAfterDate string  `json:"retryAfterDate"`
	} `json:"data"`
}

func parseRetryAfterBody(body []byte) time.Duration {
	var env retryAfterBody
	if err := json.Unmarshal(body, &env); err != nil {
		return 0
	}
	seconds := env.RetryAfter
	date := env.RetryAfterDate
	if env.Data != nil {
		if seconds <= 0 {
			seconds = env.Data.RetryAfter
		}
		if date == "" {
			date = env.Data.RetryAfterDate
		}
	}
	return retryAfterHints(seconds, date)
}

func retryAfterHints(seconds float64, date string) time.Duration {
	if seconds > 0 {
		if seconds >= maxCooldown.Seconds() {
			return maxCooldown
		}
		d := time.Duration(seconds * float64(time.Second))
		if d > maxCooldown {
			return maxCooldown
		}
		return d
	}
	if date = strings.TrimSpace(date); date != "" {
		if t, err := time.Parse(time.RFC3339, date); err == nil {
			if d := time.Until(t); d > 0 {
				return min(d, maxCooldown)
			}
		}
	}
	return 0
}

func bodySnippet(body []byte) string {
	s := strings.TrimSpace(string(body))
	truncated, cut := provider.Truncate(s, maxErrorBodyLen)
	if cut {
		return truncated + "..."
	}
	return truncated
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}

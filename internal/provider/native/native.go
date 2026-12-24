// Package native fetches and extracts readable text directly from web pages
// without a third-party extraction service.
package native

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"

	"golang.org/x/net/html"

	"github.com/jveko/trellis/internal/health"
	"github.com/jveko/trellis/internal/provider"
)

const (
	defaultUserAgent   = "Trellis/1.0 (+https://github.com/jveko/trellis)"
	defaultMaxChars    = 8000
	defaultMaxBodySize = int64(4 << 20)
	dialTimeout        = 3 * time.Second
	tlsTimeout         = 3 * time.Second
	headerTimeout      = 10 * time.Second
	maxSafeRedirects   = 5
	maxCustomRedirects = 10
)

// ErrBlockedAddress is returned when a target resolves to a non-public address.
var ErrBlockedAddress = errors.New("native: blocked private address")

// ErrDomainNotAllowed is returned when a target host is outside the configured
// allowlist.
var ErrDomainNotAllowed = errors.New("native: domain not allowed")

func blockedAddressError() error {
	return fmt.Errorf("%w: %w", provider.ErrBlockedAddress, ErrBlockedAddress)
}

func domainNotAllowedError() error {
	return fmt.Errorf("%w: %w", provider.ErrDomainNotAllowed, ErrDomainNotAllowed)
}

// Config configures a native extractor.
type Config struct {
	Client          *http.Client
	AllowPrivateIPs bool
	AllowedDomains  []string
	UserAgent       string
	MaxBodyBytes    int64
	Breaker         *health.CircuitBreaker
}

type domainRule struct {
	host     string
	wildcard bool
}

// Provider fetches pages directly over HTTP.
type Provider struct {
	client          *http.Client
	allowPrivateIPs bool
	allowedDomains  []domainRule
	userAgent       string
	maxBodyBytes    int64
	breaker         *health.CircuitBreaker
}

// New builds a native extractor from cfg. When cfg.Client is nil, the provider
// builds a client whose dialer rejects non-public target IPs.
func New(cfg Config) *Provider {
	breaker := cfg.Breaker
	if breaker == nil {
		breaker = health.NewCircuitBreaker()
	}
	p := &Provider{
		allowPrivateIPs: cfg.AllowPrivateIPs,
		allowedDomains:  normalizeAllowedDomains(cfg.AllowedDomains),
		userAgent:       cfg.UserAgent,
		maxBodyBytes:    cfg.MaxBodyBytes,
		breaker:         breaker,
	}
	if p.userAgent == "" {
		p.userAgent = defaultUserAgent
	}
	if p.maxBodyBytes <= 0 {
		p.maxBodyBytes = defaultMaxBodySize
	}
	if cfg.Client != nil {
		if len(p.allowedDomains) > 0 {
			clone := *cfg.Client
			prior := cfg.Client.CheckRedirect
			clone.CheckRedirect = func(req *http.Request, via []*http.Request) error {
				return p.redirectCheck(req, via, maxCustomRedirects, prior)
			}
			p.client = &clone
		} else {
			p.client = cfg.Client
		}
	} else {
		p.client = p.newSafeClient()
	}
	return p
}

func normalizeAllowedDomains(entries []string) []domainRule {
	rules := make([]domainRule, 0, len(entries))
	for _, raw := range entries {
		entry := strings.ToLower(strings.TrimSpace(raw))
		entry = strings.TrimRight(entry, ".")
		if entry == "" {
			continue
		}
		wildcard := strings.HasPrefix(entry, "*.")
		if wildcard {
			entry = strings.TrimPrefix(entry, "*.")
		}
		entry = strings.Trim(entry, ".")
		if entry == "" {
			continue
		}
		rules = append(rules, domainRule{host: entry, wildcard: wildcard})
	}
	return rules
}

func (p *Provider) domainAllowed(host string) bool {
	if len(p.allowedDomains) == 0 {
		return true
	}
	host = strings.ToLower(strings.TrimSpace(host))
	host = strings.TrimRight(host, ".")
	if host == "" {
		return false
	}
	for _, rule := range p.allowedDomains {
		if rule.wildcard {
			if strings.HasSuffix(host, "."+rule.host) {
				return true
			}
			continue
		}
		if host == rule.host || strings.HasSuffix(host, "."+rule.host) {
			return true
		}
	}
	return false
}

func (p *Provider) checkAllowedHost(host string) error {
	if p.domainAllowed(host) {
		return nil
	}
	return domainNotAllowedError()
}

func (p *Provider) checkAllowedURL(raw string) error {
	parsed, err := url.Parse(raw)
	if err != nil {
		return err
	}
	return p.checkAllowedHost(parsed.Hostname())
}

func (p *Provider) redirectCheck(
	req *http.Request,
	via []*http.Request,
	maxRedirects int,
	prior func(*http.Request, []*http.Request) error,
) error {
	if maxRedirects > 0 && len(via) >= maxRedirects {
		return errors.New("native: too many redirects")
	}
	if req.URL.Scheme != "http" && req.URL.Scheme != "https" {
		return errors.New("native: unsupported redirect scheme")
	}
	if err := p.checkAllowedHost(req.URL.Hostname()); err != nil {
		return err
	}
	if prior != nil {
		return prior(req, via)
	}
	return nil
}

// Name returns the provider name.
func (p *Provider) Name() string { return "native" }

// ReportsTargetStatus reports that native extraction rejects target non-2xx
// responses itself.
func (p *Provider) ReportsTargetStatus() bool { return true }

// Capabilities returns the product capabilities the native extractor supports.
func (p *Provider) Capabilities() provider.Capabilities {
	return provider.Capabilities{provider.CapExtract}
}

// AvailableKeys reports zero because the native extractor needs no API keys.
func (p *Provider) AvailableKeys() int { return 0 }

// CircuitState returns the provider's circuit breaker state.
func (p *Provider) CircuitState() string { return p.breaker.State() }

func (p *Provider) newSafeClient() *http.Client {
	transport := &http.Transport{
		Proxy:                 nil,
		DialContext:           p.dialContext,
		ForceAttemptHTTP2:     true,
		TLSHandshakeTimeout:   tlsTimeout,
		ResponseHeaderTimeout: headerTimeout,
		MaxIdleConns:          32,
		MaxIdleConnsPerHost:   4,
		IdleConnTimeout:       30 * time.Second,
		ExpectContinueTimeout: time.Second,
	}
	return &http.Client{
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return p.redirectCheck(req, via, maxSafeRedirects, nil)
		},
	}
}

var nonPublicIPv4Ranges = []*net.IPNet{
	{IP: net.IPv4(0, 0, 0, 0), Mask: net.CIDRMask(8, 32)},       // 0.0.0.0/8 "this network"
	{IP: net.IPv4(100, 64, 0, 0), Mask: net.CIDRMask(10, 32)},   // 100.64.0.0/10 CGNAT
	{IP: net.IPv4(192, 0, 0, 0), Mask: net.CIDRMask(24, 32)},    // 192.0.0.0/24 IETF protocol assignments
	{IP: net.IPv4(192, 0, 2, 0), Mask: net.CIDRMask(24, 32)},    // 192.0.2.0/24 TEST-NET-1
	{IP: net.IPv4(192, 88, 99, 0), Mask: net.CIDRMask(24, 32)},  // 192.88.99.0/24 6to4 relay anycast
	{IP: net.IPv4(198, 18, 0, 0), Mask: net.CIDRMask(15, 32)},   // 198.18.0.0/15 benchmarking
	{IP: net.IPv4(198, 51, 100, 0), Mask: net.CIDRMask(24, 32)}, // 198.51.100.0/24 TEST-NET-2
	{IP: net.IPv4(203, 0, 113, 0), Mask: net.CIDRMask(24, 32)},  // 203.0.113.0/24 TEST-NET-3
	{IP: net.IPv4(240, 0, 0, 0), Mask: net.CIDRMask(4, 32)},     // 240.0.0.0/4 reserved
}

var nonPublicIPv6Ranges = []*net.IPNet{
	{IP: net.ParseIP("::"), Mask: net.CIDRMask(96, 128)},          // ::/96 IPv4-compatible
	{IP: net.ParseIP("64:ff9b::"), Mask: net.CIDRMask(96, 128)},   // 64:ff9b::/96 NAT64
	{IP: net.ParseIP("64:ff9b:1::"), Mask: net.CIDRMask(48, 128)}, // 64:ff9b:1::/48 local-use NAT64
	{IP: net.ParseIP("100::"), Mask: net.CIDRMask(64, 128)},       // 100::/64 discard-only
	{IP: net.ParseIP("100:0:0:1::"), Mask: net.CIDRMask(64, 128)}, // 100:0:0:1::/64 dummy IPv6 prefix
	{IP: net.ParseIP("2001::"), Mask: net.CIDRMask(32, 128)},      // 2001::/32 Teredo
	{IP: net.ParseIP("2001:2::"), Mask: net.CIDRMask(48, 128)},    // 2001:2::/48 benchmarking
	{IP: net.ParseIP("2001:10::"), Mask: net.CIDRMask(28, 128)},   // 2001:10::/28 ORCHID
	{IP: net.ParseIP("2001:20::"), Mask: net.CIDRMask(28, 128)},   // 2001:20::/28 ORCHIDv2
	{IP: net.ParseIP("2001:db8::"), Mask: net.CIDRMask(32, 128)},  // 2001:db8::/32 documentation
	{IP: net.ParseIP("2002::"), Mask: net.CIDRMask(16, 128)},      // 2002::/16 6to4
	{IP: net.ParseIP("3fff::"), Mask: net.CIDRMask(20, 128)},      // 3fff::/20 documentation
	{IP: net.ParseIP("fec0::"), Mask: net.CIDRMask(10, 128)},      // fec0::/10 site-local
}

// 2001::/23 is the IETF Protocol Assignments block. Most of it is not
// globally reachable; only these assigned subranges may be treated as public.
var ietfProtocolAssignments = &net.IPNet{IP: net.ParseIP("2001::"), Mask: net.CIDRMask(23, 128)}

var ietfGlobalRanges = []*net.IPNet{
	{IP: net.ParseIP("2001:1::1"), Mask: net.CIDRMask(128, 128)},   // PCP anycast
	{IP: net.ParseIP("2001:1::2"), Mask: net.CIDRMask(128, 128)},   // TURN anycast
	{IP: net.ParseIP("2001:1::3"), Mask: net.CIDRMask(128, 128)},   // DNS-SD anycast
	{IP: net.ParseIP("2001:3::"), Mask: net.CIDRMask(32, 128)},     // AMT
	{IP: net.ParseIP("2001:4:112::"), Mask: net.CIDRMask(48, 128)}, // AS112-v6
	{IP: net.ParseIP("2001:30::"), Mask: net.CIDRMask(28, 128)},    // Drone Remote ID
}

func inRanges(ip net.IP, ranges []*net.IPNet) bool {
	for _, r := range ranges {
		if r.Contains(ip) {
			return true
		}
	}
	return false
}

func (p *Provider) dialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, errors.New("native: invalid dial address")
	}
	ips, err := resolveIPs(ctx, host)
	if err != nil {
		return nil, fmt.Errorf("native: resolve host: %w", err)
	}
	dialer := &net.Dialer{Timeout: dialTimeout, KeepAlive: 30 * time.Second}
	blocked := false
	var lastErr error
	for _, ip := range ips {
		if !p.allowPrivateIPs && !isPublicIP(ip) {
			blocked = true
			continue
		}
		conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
		if err == nil {
			return conn, nil
		}
		lastErr = err
	}
	if lastErr != nil {
		return nil, lastErr
	}
	if blocked {
		return nil, blockedAddressError()
	}
	return nil, errors.New("native: no addresses for host")
}

func resolveIPs(ctx context.Context, host string) ([]net.IP, error) {
	if ip := net.ParseIP(host); ip != nil {
		return []net.IP{ip}, nil
	}
	addrs, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil {
		return nil, err
	}
	ips := make([]net.IP, 0, len(addrs))
	for _, addr := range addrs {
		if addr.IP != nil {
			ips = append(ips, addr.IP)
		}
	}
	return ips, nil
}

func isPublicIP(ip net.IP) bool {
	if ip == nil {
		return false
	}
	if len(ip) != net.IPv4len && len(ip) != net.IPv6len {
		return false
	}
	if v4 := ip.To4(); v4 != nil {
		ip = v4
		for _, r := range nonPublicIPv4Ranges {
			if r.Contains(ip) {
				return false
			}
		}
	} else {
		if len(ip) == net.IPv6len && (ip[0]&0xfe) == 0xfc {
			return false
		}
		if ietfProtocolAssignments.Contains(ip) && !inRanges(ip, ietfGlobalRanges) {
			return false
		}
		for _, r := range nonPublicIPv6Ranges {
			if r.Contains(ip) {
				return false
			}
		}
	}
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsUnspecified() || ip.IsMulticast() ||
		ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsInterfaceLocalMulticast() {
		return false
	}
	return true
}

// ProbeTargetStatus performs a lightweight HEAD request using the same URL,
// domain, redirect, and private-network policy as Extract. When HEAD reports a
// missing target, it confirms with GET before returning the status so servers
// that mishandle HEAD do not turn valid pages into not-found errors. Errors are
// non-fatal to callers and mean the normal extraction chain should proceed.
func (p *Provider) ProbeTargetStatus(ctx context.Context, rawURL string) (int, error) {
	target, err := provider.ValidateURL(rawURL)
	if err != nil {
		return 0, fmt.Errorf("native: %w", err)
	}
	if err := p.checkAllowedURL(target); err != nil {
		return 0, err
	}
	release, err := provider.AcquireSlot(ctx, p.Name())
	if err != nil {
		return 0, fmt.Errorf("native: acquire slot: %w", err)
	}
	defer release()
	status, err := p.probeStatus(ctx, http.MethodHead, target)
	if err != nil || (status != http.StatusNotFound && status != http.StatusGone) {
		return status, err
	}
	confirmed, confirmErr := p.probeStatus(ctx, http.MethodGet, target)
	if confirmErr != nil {
		return 0, confirmErr
	}
	return confirmed, nil
}

func (p *Provider) probeStatus(ctx context.Context, method, target string) (int, error) {
	req, err := http.NewRequestWithContext(ctx, method, target, nil)
	if err != nil {
		return 0, fmt.Errorf("native: build status request: %w", err)
	}
	req.Header.Set("User-Agent", p.userAgent)
	req.Header.Set("Accept", "text/html,application/xhtml+xml,text/plain")
	resp, err := p.client.Do(req)
	if err != nil {
		return 0, requestError(err)
	}
	defer func() { _ = resp.Body.Close() }()
	return resp.StatusCode, nil
}

// Extract fetches q.URL and returns readable text.
func (p *Provider) Extract(ctx context.Context, q provider.ExtractQuery) (provider.ExtractResult, error) {
	target, err := provider.ValidateURL(q.URL)
	if err != nil {
		return provider.ExtractResult{}, fmt.Errorf("native: %w", err)
	}
	if err := p.checkAllowedURL(target); err != nil {
		return provider.ExtractResult{}, err
	}
	maxChars := q.MaxChars
	if maxChars <= 0 {
		maxChars = defaultMaxChars
	}
	if ok, retryAfter := p.breaker.Allow(); !ok {
		return provider.ExtractResult{}, &provider.HTTPError{
			Provider:   p.Name(),
			Status:     http.StatusServiceUnavailable,
			Body:       fmt.Sprintf("circuit open; retry after %ds", int(retryAfter.Seconds()+0.999)),
			Retryable:  true,
			RetryAfter: retryAfter,
		}
	}
	release, err := provider.AcquireSlot(ctx, p.Name())
	if err != nil {
		p.breaker.ReleaseProbe()
		return provider.ExtractResult{}, fmt.Errorf("native: acquire slot: %w", err)
	}
	defer release()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		p.breaker.ReleaseProbe()
		return provider.ExtractResult{}, fmt.Errorf("native: build request: %w", err)
	}
	req.Header.Set("User-Agent", p.userAgent)
	req.Header.Set("Accept", "text/html,application/xhtml+xml,text/plain")
	resp, err := p.client.Do(req)
	if err != nil {
		// Transport, DNS, redirect, and policy errors are specific to this
		// target; they must not open the process-wide breaker or poison other
		// hosts.
		p.breaker.ReleaseProbe()
		return provider.ExtractResult{}, requestError(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		// Target non-2xx responses are host-specific, not provider failures.
		p.breaker.ReleaseProbe()
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		status := resp.StatusCode
		retryable := status == http.StatusTooManyRequests ||
			status == http.StatusServiceUnavailable ||
			status == http.StatusRequestTimeout
		var retryAfter time.Duration
		if retryable {
			retryAfter = parseRetryAfter(resp.Header.Get("Retry-After"))
		}
		return provider.ExtractResult{}, &provider.HTTPError{
			Provider:   p.Name(),
			Status:     status,
			Body:       snippetText(snippet),
			Retryable:  retryable,
			RetryAfter: retryAfter,
		}
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, p.maxBodyBytes+1))
	if err != nil {
		p.breaker.ReleaseProbe()
		return provider.ExtractResult{}, fmt.Errorf("native: read response: %w", err)
	}
	if int64(len(body)) > p.maxBodyBytes {
		p.breaker.ReleaseProbe()
		return provider.ExtractResult{}, fmt.Errorf("native: response body exceeds %d bytes", p.maxBodyBytes)
	}
	p.breaker.RecordSuccess()
	body = bytes.TrimPrefix(body, []byte{0xEF, 0xBB, 0xBF})

	mediaType, charsetLabel := parseContentTypeHeader(resp.Header.Values("Content-Type"))
	if mediaType != "" && mediaType != "text/plain" &&
		mediaType != "text/html" && mediaType != "application/xhtml+xml" {
		return provider.ExtractResult{}, &provider.HTTPError{
			Provider: p.Name(),
			Body:     "unsupported content type",
		}
	}
	decoded := decodeBody(body, mediaType, charsetLabel)
	isHTML := mediaType == "text/html" || mediaType == "application/xhtml+xml" ||
		(mediaType == "" && looksLikeHTML(decoded))
	isText := mediaType == "text/plain"
	if !isHTML && !isText {
		return provider.ExtractResult{}, &provider.HTTPError{
			Provider: p.Name(),
			Body:     "unsupported content type",
		}
	}

	var title, content string
	var truncated bool
	if isText {
		content, truncated = provider.Truncate(strings.TrimSpace(stripInvisible(string(decoded))), maxChars)
	} else {
		title, content, truncated = extractHTML(decoded, maxChars)
	}
	if strings.TrimSpace(content) == "" {
		return provider.ExtractResult{}, &provider.HTTPError{
			Provider: p.Name(),
			Body:     "empty content",
		}
	}
	return provider.ExtractResult{
		URL:       target,
		Title:     title,
		Content:   content,
		Truncated: truncated,
		Provider:  p.Name(),
	}, nil
}

// parseContentTypeHeader selects the last syntactically valid media type from
// Content-Type header values, including duplicate headers and comma-separated
// values such as "text/html, application/pdf".
func parseContentTypeHeader(values []string) (mediaType, charset string) {
	var lastMediaType, lastCharset string
	for _, raw := range values {
		for _, part := range splitContentTypeValues(raw) {
			mt, cs := parseContentType(part)
			if mt != "" {
				lastMediaType, lastCharset = mt, cs
			}
		}
	}
	if lastMediaType != "" {
		return lastMediaType, lastCharset
	}
	if len(values) > 0 {
		return parseContentType(values[len(values)-1])
	}
	return "", ""
}

// splitContentTypeValues splits a Content-Type value on commas outside quoted
// strings.
func splitContentTypeValues(raw string) []string {
	var parts []string
	start := 0
	inQuote := false
	escaped := false
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if inQuote {
			switch {
			case escaped:
				escaped = false
			case c == '\\':
				escaped = true
			case c == '"':
				inQuote = false
			}
			continue
		}
		switch c {
		case '"':
			inQuote = true
		case ',':
			parts = append(parts, raw[start:i])
			start = i + 1
		}
	}
	return append(parts, raw[start:])
}

// parseContentType extracts the media type and charset. Malformed parameter
// syntax (such as "charset=" or a bare token) falls back to the type prefix
// when it is plausible, or an empty type so body sniffing decides, while
// still salvaging a valid charset parameter from the malformed value.
func parseContentType(raw string) (mediaType, charset string) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", ""
	}
	if mt, params, err := mime.ParseMediaType(raw); err == nil {
		mt = strings.ToLower(strings.TrimSpace(mt))
		if validMediaType(mt) {
			return mt, params["charset"]
		}
	}
	charset = salvageCharsetParam(raw)
	if i := strings.IndexByte(raw, ';'); i > 0 {
		candidate := strings.ToLower(strings.TrimSpace(raw[:i]))
		if validMediaType(candidate) {
			return candidate, charset
		}
	}
	return "", charset
}

// validMediaType reports whether s is a syntactically valid RFC media type
// (type "/" subtype) without parameters.
func validMediaType(s string) bool {
	slash := strings.IndexByte(s, '/')
	if slash <= 0 || slash == len(s)-1 || strings.IndexByte(s[slash+1:], '/') >= 0 {
		return false
	}
	for i := range len(s) {
		c := s[i]
		if c == '/' {
			continue
		}
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') ||
			(c >= '0' && c <= '9') {
			continue
		}
		switch c {
		case '!', '#', '$', '%', '&', '\'', '*', '+', '-', '.', '^', '_', '`', '|', '~':
			continue
		}
		return false
	}
	return true
}

// salvageCharsetParam scans a malformed Content-Type header for a syntactically
// valid charset parameter.
func salvageCharsetParam(raw string) string {
	parts := strings.Split(raw, ";")
	for _, part := range parts[1:] {
		key, value, ok := strings.Cut(part, "=")
		if !ok || !strings.EqualFold(strings.TrimSpace(key), "charset") {
			continue
		}
		value = strings.TrimSpace(value)
		value = strings.Trim(value, `"'`)
		value = strings.TrimSpace(value)
		if validCharsetLabel(value) {
			return value
		}
	}
	return ""
}

func validCharsetLabel(label string) bool {
	if label == "" || len(label) > 40 {
		return false
	}
	for i := range len(label) {
		c := label[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') ||
			(c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.' || c == ':' {
			continue
		}
		return false
	}
	return true
}

// windows1252High maps bytes 0x80-0x9F for windows-1252 (and the WHATWG
// interpretation of ISO-8859-1). Bytes outside this range use Latin-1 identity.
var windows1252High = [32]rune{
	0x20AC, 0x0081, 0x201A, 0x0192, 0x201E, 0x2026, 0x2020, 0x2021,
	0x02C6, 0x2030, 0x0160, 0x2039, 0x0152, 0x008D, 0x017D, 0x008F,
	0x0090, 0x2018, 0x2019, 0x201C, 0x201D, 0x2022, 0x2013, 0x2014,
	0x02DC, 0x2122, 0x0161, 0x203A, 0x0153, 0x009D, 0x017E, 0x0178,
}

// finalizeUTF8 replaces invalid UTF-8 sequences so downstream text extraction
// always works with valid UTF-8.
func finalizeUTF8(body []byte) []byte {
	if utf8.Valid(body) {
		return body
	}
	return []byte(strings.ToValidUTF8(string(body), string(utf8.RuneError)))
}

// decodeBody converts an HTML or plain-text response to UTF-8 using a BOM,
// the Content-Type charset, or an in-body <meta charset> declaration. UTF-8,
// UTF-16 (with BOM or explicit LE/BE label), and windows-1252/ISO-8859-1 are
// converted; unsupported legacy charsets keep valid UTF-8 bytes and replace
// invalid sequences so the result is always valid UTF-8.
func decodeBody(body []byte, mediaType, charsetLabel string) []byte {
	if len(body) == 0 {
		return body
	}
	switch {
	case bytes.HasPrefix(body, []byte{0xFE, 0xFF}):
		return finalizeUTF8(decodeUTF16(body[2:], true))
	case bytes.HasPrefix(body, []byte{0xFF, 0xFE}):
		return finalizeUTF8(decodeUTF16(body[2:], false))
	}
	charset := normalizeCharset(charsetLabel)
	if charset == "" && (mediaType == "" || mediaType == "text/html" || mediaType == "application/xhtml+xml") {
		charset = normalizeCharset(sniffMetaCharset(body))
	}
	switch charset {
	case "":
		if utf8.Valid(body) {
			return body
		}
		return decodeWindows1252(body)
	case "utf-8":
		return finalizeUTF8(body)
	case "windows-1252", "iso-8859-1":
		if utf8.Valid(body) {
			return body
		}
		return decodeWindows1252(body)
	case "utf-16be":
		return finalizeUTF8(decodeUTF16(body, true))
	case "utf-16le":
		return finalizeUTF8(decodeUTF16(body, false))
	default:
		return finalizeUTF8(body)
	}
}

// lookupEncoding implements the WHATWG "get an encoding" label table for the
// encodings this extractor decodes, returning the canonical encoding name.
func lookupEncoding(label string) (string, bool) {
	label = strings.ToLower(strings.TrimSpace(label))
	label = strings.TrimSpace(strings.Trim(label, `"'`))
	switch label {
	case "unicode-1-1-utf-8", "unicode11utf8", "unicode20utf8", "utf-8", "utf8", "x-unicode20utf8":
		return "utf-8", true
	case "ansi_x3.4-1968", "ascii", "cp1252", "cp819", "csisolatin1", "ibm819",
		"iso-8859-1", "iso-ir-100", "iso8859-1", "iso88591", "iso_8859-1",
		"iso_8859-1:1987", "l1", "latin1", "us-ascii", "windows-1252", "x-cp1252":
		return "windows-1252", true
	case "unicodefffe", "utf-16be":
		return "utf-16be", true
	case "csunicode", "iso-10646-ucs-2", "ucs-2", "unicode", "unicodefeff", "utf-16", "utf-16le":
		return "utf-16le", true
	case "x-user-defined":
		return "x-user-defined", true
	default:
		return "", false
	}
}

func normalizeCharset(label string) string {
	if enc, ok := lookupEncoding(label); ok {
		if enc == "x-user-defined" {
			return "windows-1252"
		}
		return enc
	}
	label = strings.ToLower(strings.TrimSpace(label))
	return strings.TrimSpace(strings.Trim(label, `"'`))
}

func decodeWindows1252(body []byte) []byte {
	for _, c := range body {
		if c < 0x80 {
			continue
		}
		var b strings.Builder
		b.Grow(len(body) + len(body)/4)
		for _, c := range body {
			switch {
			case c < 0x80:
				b.WriteByte(c)
			case c < 0xA0:
				b.WriteRune(windows1252High[c-0x80])
			default:
				b.WriteRune(rune(c))
			}
		}
		return []byte(b.String())
	}
	return body
}

func decodeUTF16(body []byte, bigEndian bool) []byte {
	if len(body) == 0 {
		return body
	}
	var b strings.Builder
	b.Grow(len(body))
	i := 0
	for ; i+1 < len(body); i += 2 {
		var unit rune
		if bigEndian {
			unit = rune(body[i])<<8 | rune(body[i+1])
		} else {
			unit = rune(body[i+1])<<8 | rune(body[i])
		}
		if utf16.IsSurrogate(unit) {
			if i+3 < len(body) {
				var next rune
				if bigEndian {
					next = rune(body[i+2])<<8 | rune(body[i+3])
				} else {
					next = rune(body[i+3])<<8 | rune(body[i+2])
				}
				if decoded := utf16.DecodeRune(unit, next); decoded != unicode.ReplacementChar {
					b.WriteRune(decoded)
					i += 2
					continue
				}
			}
			b.WriteRune(unicode.ReplacementChar)
			continue
		}
		b.WriteRune(unit)
	}
	if i < len(body) {
		b.WriteRune(unicode.ReplacementChar)
	}
	return []byte(b.String())
}

func sniffMetaCharset(body []byte) string {
	const scanLimit = 1024
	if len(body) > scanLimit {
		body = body[:scanLimit]
	}
	pos := 0
	for pos < len(body) {
		if body[pos] != '<' {
			pos++
			continue
		}
		if bytes.HasPrefix(body[pos:], []byte("<!--")) {
			idx := bytes.Index(body[pos+2:], []byte("-->"))
			if idx < 0 {
				return ""
			}
			pos = pos + 2 + idx + 3
			continue
		}
		if hasASCIIPrefixFold(body[pos:], "<meta") && pos+5 < len(body) &&
			(isASCIIWhitespace(body[pos+5]) || body[pos+5] == '/') {
			charset, end, abort := scanMetaTag(body, pos+5)
			if abort {
				return ""
			}
			if charset != "" {
				return charset
			}
			pos = end
			continue
		}
		after := pos + 1
		next := after
		if next < len(body) && body[next] == '/' {
			next++
		}
		if next < len(body) && isASCIIAlpha(body[next]) {
			p := next + 1
			for p < len(body) && !isASCIIWhitespace(body[p]) && body[p] != '>' && body[p] != '/' {
				p++
			}
			for {
				_, _, np, found := getHTMLAttribute(body, p)
				p = np
				if !found {
					break
				}
			}
			if p < len(body) {
				p++
			}
			pos = p
			continue
		}
		if after < len(body) && (body[after] == '!' || body[after] == '/' || body[after] == '?') {
			rel := bytes.IndexByte(body[after+1:], '>')
			if rel < 0 {
				return ""
			}
			pos = after + 1 + rel + 1
			continue
		}
		pos++
	}
	return ""
}

func scanMetaTag(body []byte, pos int) (charset string, end int, abort bool) {
	const (
		pragmaNull = iota
		pragmaFalse
		pragmaTrue
	)
	seen := map[string]struct{}{}
	gotPragma := false
	needPragma := pragmaNull
	hasCharset := false
	charsetFailed := false
	for {
		name, value, next, found := getHTMLAttribute(body, pos)
		if !found {
			if next >= len(body) {
				return "", len(body), true
			}
			pos = next
			break
		}
		pos = next
		if _, dup := seen[name]; dup {
			continue
		}
		seen[name] = struct{}{}
		switch name {
		case "http-equiv":
			if value == "content-type" {
				gotPragma = true
			}
		case "content":
			if needPragma == pragmaNull && !hasCharset && !charsetFailed {
				if enc, ok := extractMetaContentCharset(value); ok {
					charset = enc
					hasCharset = true
					needPragma = pragmaTrue
				}
			}
		case "charset":
			needPragma = pragmaFalse
			if enc, ok := lookupEncoding(value); ok {
				charset = enc
				hasCharset = true
				charsetFailed = false
			} else {
				hasCharset = false
				charset = ""
				charsetFailed = true
			}
		}
	}
	end = pos + 1
	if needPragma == pragmaNull || (needPragma == pragmaTrue && !gotPragma) ||
		charsetFailed || !hasCharset {
		return "", end, false
	}
	switch charset {
	case "utf-16be", "utf-16le":
		return "utf-8", end, false
	case "x-user-defined":
		return "windows-1252", end, false
	default:
		return charset, end, false
	}
}

// getHTMLAttribute implements the WHATWG prescan "get an attribute" step on
// body starting at pos. Attribute names and values are ASCII lowercased.
func getHTMLAttribute(body []byte, pos int) (name, value string, next int, ok bool) {
	for pos < len(body) && (isASCIIWhitespace(body[pos]) || body[pos] == '/') {
		pos++
	}
	if pos >= len(body) || body[pos] == '>' {
		return "", "", pos, false
	}
	var nb []byte
	for {
		if pos >= len(body) {
			return "", "", pos, false
		}
		c := body[pos]
		if c == '=' && len(nb) > 0 {
			pos++
			break
		}
		if isASCIIWhitespace(c) {
			for pos < len(body) && isASCIIWhitespace(body[pos]) {
				pos++
			}
			if pos >= len(body) {
				return "", "", pos, false
			}
			if body[pos] != '=' {
				return string(nb), "", pos, true
			}
			pos++
			break
		}
		if c == '/' || c == '>' {
			if len(nb) == 0 {
				return "", "", pos, false
			}
			return string(nb), "", pos, true
		}
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		nb = append(nb, c)
		pos++
	}
	for pos < len(body) && isASCIIWhitespace(body[pos]) {
		pos++
	}
	if pos >= len(body) {
		return "", "", pos, false
	}
	var vb []byte
	c := body[pos]
	if c == '"' || c == '\'' {
		quote := c
		pos++
		for pos < len(body) {
			c = body[pos]
			if c == quote {
				pos++
				return string(nb), string(vb), pos, true
			}
			if c >= 'A' && c <= 'Z' {
				c += 'a' - 'A'
			}
			vb = append(vb, c)
			pos++
		}
		return "", "", pos, false
	}
	if c == '>' {
		return string(nb), "", pos, true
	}
	for pos < len(body) {
		c = body[pos]
		if isASCIIWhitespace(c) || c == '>' {
			return string(nb), string(vb), pos, true
		}
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		vb = append(vb, c)
		pos++
	}
	return "", "", pos, false
}

// extractMetaContentCharset implements the WHATWG algorithm for extracting a
// character encoding from a meta element content attribute.
func extractMetaContentCharset(content string) (string, bool) {
	pos := 0
	for {
		idx := indexASCIIFold([]byte(content[pos:]), "charset")
		if idx < 0 {
			return "", false
		}
		i := pos + idx + len("charset")
		for i < len(content) && isASCIIWhitespace(content[i]) {
			i++
		}
		if i >= len(content) {
			return "", false
		}
		if content[i] != '=' {
			pos = i
			continue
		}
		i++
		for i < len(content) && isASCIIWhitespace(content[i]) {
			i++
		}
		if i >= len(content) {
			return "", false
		}
		switch content[i] {
		case '"', '\'':
			quote := content[i]
			end := strings.IndexByte(content[i+1:], quote)
			if end < 0 {
				return "", false
			}
			return lookupEncoding(content[i+1 : i+1+end])
		default:
			start := i
			for i < len(content) && !isASCIIWhitespace(content[i]) && content[i] != ';' {
				i++
			}
			return lookupEncoding(content[start:i])
		}
	}
}

func hasASCIIPrefixFold(b []byte, prefix string) bool {
	if len(b) < len(prefix) {
		return false
	}
	for i := range len(prefix) {
		c := b[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		if c != prefix[i] {
			return false
		}
	}
	return true
}

func indexASCIIFold(haystack []byte, needle string) int {
	for i := range len(haystack) - len(needle) + 1 {
		matched := true
		for j := range len(needle) {
			c := haystack[i+j]
			if c >= 'A' && c <= 'Z' {
				c += 'a' - 'A'
			}
			if c != needle[j] {
				matched = false
				break
			}
		}
		if matched {
			return i
		}
	}
	return -1
}

func isASCIIAlpha(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

func isASCIIWhitespace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\r' || c == '\n' || c == '\f'
}

const maxRetryAfter = 24 * time.Hour

func parseRetryAfter(value string) time.Duration {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0
	}
	if seconds, err := strconv.ParseInt(value, 10, 64); err == nil {
		if seconds <= 0 {
			return 0
		}
		if seconds >= int64(maxRetryAfter/time.Second) {
			return maxRetryAfter
		}
		return time.Duration(seconds) * time.Second
	} else if errors.Is(err, strconv.ErrRange) && !strings.HasPrefix(value, "-") {
		return maxRetryAfter
	}
	if t, err := http.ParseTime(value); err == nil {
		if d := time.Until(t); d > 0 {
			return min(d, maxRetryAfter)
		}
	}
	return 0
}

func requestError(err error) error {
	if errors.Is(err, ErrBlockedAddress) {
		return blockedAddressError()
	}
	if errors.Is(err, ErrDomainNotAllowed) {
		return domainNotAllowedError()
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("native: %w", err)
	}
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		return fmt.Errorf("native: request failed: %w", urlErr.Err)
	}
	return fmt.Errorf("native: request failed: %w", err)
}

// htmlSniffPatterns is the Mimesniff text/html pattern table. Each pattern
// must be followed by a tag-terminating byte.
var htmlSniffPatterns = []string{
	"<!doctype html",
	"<html",
	"<head",
	"<script",
	"<iframe",
	"<h1",
	"<div",
	"<font",
	"<table",
	"<a",
	"<style",
	"<title",
	"<b",
	"<body",
	"<br",
	"<p",
	"<!--",
}

func looksLikeHTML(body []byte) bool {
	const resourceHeaderLimit = 1445
	if len(body) > resourceHeaderLimit {
		body = body[:resourceHeaderLimit]
	}
	pos := 0
	for pos < len(body) && isASCIIWhitespace(body[pos]) {
		pos++
	}
	head := body[pos:]
	for _, pattern := range htmlSniffPatterns {
		if len(head) <= len(pattern) || !hasASCIIPrefixFold(head, pattern) {
			continue
		}
		if tagBoundaryByte(head[len(pattern)]) {
			return true
		}
	}
	return false
}

func tagBoundaryByte(c byte) bool {
	return isASCIIWhitespace(c) || c == '>' || c == '/'
}

func snippetText(body []byte) string {
	var b strings.Builder
	b.Grow(min(len(body), 240))
	prevSpace := false
	for _, r := range string(body) {
		if unicode.IsSpace(r) {
			if b.Len() > 0 {
				prevSpace = true
			}
			continue
		}
		if !unicode.IsPrint(r) {
			continue
		}
		if prevSpace {
			b.WriteByte(' ')
			prevSpace = false
		}
		b.WriteRune(r)
		if b.Len() >= 240 {
			break
		}
	}
	return strings.TrimSpace(b.String())
}

var blockElements = map[string]struct{}{
	"p": {}, "div": {}, "br": {}, "li": {}, "tr": {}, "header": {},
	"h1": {}, "h2": {}, "h3": {}, "h4": {}, "h5": {}, "h6": {},
	"section": {}, "article": {}, "main": {}, "blockquote": {}, "pre": {},
	"table": {}, "ul": {}, "ol": {}, "hr": {},
	"td": {}, "th": {}, "caption": {}, "dt": {}, "dd": {},
}

var skipElements = map[string]struct{}{
	"script": {}, "style": {}, "noscript": {}, "svg": {}, "nav": {},
	"footer": {}, "aside": {}, "form": {}, "button": {}, "iframe": {}, "template": {},
	"dialog": {}, "select": {}, "option": {}, "canvas": {},
}

type textWriter struct {
	b                strings.Builder
	limit            int
	count            int
	trailingNewlines int
	pendingSpace     bool
	truncated        bool
	stopped          bool
}

func isInvisibleRune(r rune) bool {
	if r == '\u200C' || r == '\u200D' {
		return false
	}
	return unicode.Is(unicode.Cf, r) || (unicode.IsControl(r) && r != '\n' && r != '\t' && r != '\r')
}

func stripInvisible(s string) string {
	s = strings.ToValidUTF8(s, string(utf8.RuneError))
	for i, r := range s {
		if !isInvisibleRune(r) {
			continue
		}
		var b strings.Builder
		b.Grow(len(s))
		b.WriteString(s[:i])
		for _, rr := range s[i:] {
			if !isInvisibleRune(rr) {
				b.WriteRune(rr)
			}
		}
		return b.String()
	}
	return s
}

func (w *textWriter) writeText(s string) {
	for _, r := range s {
		if w.stopped {
			return
		}
		if isInvisibleRune(r) {
			continue
		}
		if unicode.IsSpace(r) {
			if w.b.Len() > 0 {
				w.pendingSpace = true
			}
			continue
		}
		if w.pendingSpace {
			if w.b.Len() > 0 && w.trailingNewlines == 0 {
				if w.count >= w.limit {
					w.truncated = true
					w.stopped = true
					return
				}
				w.b.WriteByte(' ')
				w.count++
			}
			w.pendingSpace = false
		}
		if w.count >= w.limit {
			w.truncated = true
			w.stopped = true
			return
		}
		w.b.WriteRune(r)
		w.count++
		w.trailingNewlines = 0
	}
}

func (w *textWriter) newline() {
	w.pendingSpace = false
	if w.stopped || w.b.Len() == 0 || w.trailingNewlines >= 2 || w.count >= w.limit {
		return
	}
	w.b.WriteByte('\n')
	w.count++
	w.trailingNewlines++
}

func isHidden(n *html.Node) bool {
	for _, attr := range n.Attr {
		switch attr.Key {
		case "hidden":
			return true
		case "aria-hidden":
			if strings.EqualFold(strings.TrimSpace(attr.Val), "true") {
				return true
			}
		}
	}
	return false
}

func walkText(n *html.Node, w *textWriter) {
	if n == nil || w.stopped {
		return
	}
	switch n.Type {
	case html.TextNode:
		w.writeText(n.Data)
	case html.ElementNode:
		if _, skip := skipElements[n.Data]; skip || isHidden(n) {
			return
		}
		_, block := blockElements[n.Data]
		if block {
			w.newline()
		}
		for child := n.FirstChild; child != nil; child = child.NextSibling {
			walkText(child, w)
			if w.stopped {
				break
			}
		}
		if block && n.Data != "br" && n.Data != "hr" {
			w.newline()
		}
	case html.DocumentNode:
		for child := n.FirstChild; child != nil; child = child.NextSibling {
			walkText(child, w)
			if w.stopped {
				break
			}
		}
	}
}

func findElement(n *html.Node, tag string) *html.Node {
	if n == nil {
		return nil
	}
	if n.Type == html.ElementNode {
		if isHidden(n) {
			return nil
		}
		if n.Data == tag {
			return n
		}
	}
	for child := n.FirstChild; child != nil; child = child.NextSibling {
		if found := findElement(child, tag); found != nil {
			return found
		}
	}
	return nil
}

func textContent(n *html.Node) string {
	var b strings.Builder
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if n == nil {
			return
		}
		if n.Type == html.TextNode {
			b.WriteString(n.Data)
			return
		}
		for child := n.FirstChild; child != nil; child = child.NextSibling {
			walk(child)
		}
	}
	walk(n)
	return b.String()
}

func collapseSpace(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func extractHTML(body []byte, maxChars int) (string, string, bool) {
	doc, err := html.Parse(bytes.NewReader(body))
	if err != nil {
		return "", "", false
	}
	title := ""
	if t := findElement(doc, "title"); t != nil {
		title = collapseSpace(stripInvisible(textContent(t)))
	}
	root := findElement(doc, "article")
	if root == nil {
		root = findElement(doc, "main")
	}
	if root == nil {
		root = findElement(doc, "body")
	}
	if root == nil {
		root = doc
	}
	w := textWriter{limit: maxChars}
	w.b.Grow(min(maxChars, 4096))
	walkText(root, &w)
	return title, strings.TrimSpace(stripInvisible(w.b.String())), w.truncated
}

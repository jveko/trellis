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
	"strings"
	"time"
	"unicode"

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
)

// ErrBlockedAddress is returned when a target resolves to a non-public address.
var ErrBlockedAddress = errors.New("native: blocked private address")

// ErrDomainNotAllowed is returned when a target host is outside the configured
// allowlist.
var ErrDomainNotAllowed = errors.New("native: domain not allowed")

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
			maxRedirects := 0
			if prior == nil {
				maxRedirects = 10
			}
			clone.CheckRedirect = func(req *http.Request, via []*http.Request) error {
				return p.redirectCheck(req, via, maxRedirects, prior)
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
	return ErrDomainNotAllowed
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
			return p.redirectCheck(req, via, 5, nil)
		},
	}
}

var cgnatRange = &net.IPNet{IP: net.IPv4(100, 64, 0, 0), Mask: net.CIDRMask(10, 32)}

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
		return nil, ErrBlockedAddress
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
	if v4 := ip.To4(); v4 != nil {
		ip = v4
		if cgnatRange.Contains(ip) {
			return false
		}
	} else if len(ip) == net.IPv6len && (ip[0]&0xfe) == 0xfc {
		return false
	}
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsUnspecified() || ip.IsMulticast() ||
		ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsInterfaceLocalMulticast() {
		return false
	}
	return true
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
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		p.breaker.ReleaseProbe()
		return provider.ExtractResult{}, fmt.Errorf("native: build request: %w", err)
	}
	req.Header.Set("User-Agent", p.userAgent)
	req.Header.Set("Accept", "text/html,application/xhtml+xml,text/plain")
	resp, err := p.client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			p.breaker.ReleaseProbe()
			return provider.ExtractResult{}, requestError(err)
		}
		p.breaker.RecordOutcome(0, true)
		return provider.ExtractResult{}, requestError(err)
	}
	p.breaker.RecordOutcome(resp.StatusCode, false)
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return provider.ExtractResult{}, &provider.HTTPError{
			Provider:  p.Name(),
			Status:    resp.StatusCode,
			Body:      snippetText(snippet),
			Retryable: false,
		}
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, p.maxBodyBytes+1))
	if err != nil {
		return provider.ExtractResult{}, fmt.Errorf("native: read response: %w", err)
	}
	if int64(len(body)) > p.maxBodyBytes {
		return provider.ExtractResult{}, fmt.Errorf("native: response body exceeds %d bytes", p.maxBodyBytes)
	}
	body = bytes.TrimPrefix(body, []byte{0xEF, 0xBB, 0xBF})

	mediaType := ""
	if rawCT := strings.TrimSpace(resp.Header.Get("Content-Type")); rawCT != "" {
		mt, _, err := mime.ParseMediaType(rawCT)
		if err != nil {
			return provider.ExtractResult{}, errors.New("native: unsupported content type")
		}
		mediaType = strings.ToLower(mt)
	}

	var title, content string
	var truncated bool
	switch {
	case mediaType == "text/plain":
		content, truncated = provider.Truncate(strings.TrimSpace(stripInvisible(string(body))), maxChars)
	case mediaType == "text/html" || mediaType == "application/xhtml+xml" || (mediaType == "" && looksLikeHTML(body)):
		title, content, truncated = extractHTML(body, maxChars)
	default:
		return provider.ExtractResult{}, errors.New("native: unsupported content type")
	}
	if strings.TrimSpace(content) == "" {
		return provider.ExtractResult{}, errors.New("native: empty content")
	}
	return provider.ExtractResult{
		URL:       target,
		Title:     title,
		Content:   content,
		Truncated: truncated,
		Provider:  p.Name(),
	}, nil
}

func requestError(err error) error {
	if errors.Is(err, ErrBlockedAddress) {
		return ErrBlockedAddress
	}
	if errors.Is(err, ErrDomainNotAllowed) {
		return ErrDomainNotAllowed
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

func looksLikeHTML(body []byte) bool {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 || trimmed[0] != '<' {
		return false
	}
	if len(trimmed) > 512 {
		trimmed = trimmed[:512]
	}
	head := strings.ToLower(string(trimmed))
	for _, tag := range []string{"<!doctype html", "<html", "<head", "<body", "<article", "<main", "<p", "<div"} {
		if strings.Contains(head, tag) {
			return true
		}
	}
	return false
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
	"p": {}, "div": {}, "br": {}, "li": {}, "tr": {},
	"h1": {}, "h2": {}, "h3": {}, "h4": {}, "h5": {}, "h6": {},
	"section": {}, "article": {}, "main": {}, "blockquote": {}, "pre": {},
	"table": {}, "ul": {}, "ol": {}, "hr": {},
}

var skipElements = map[string]struct{}{
	"script": {}, "style": {}, "noscript": {}, "svg": {}, "nav": {}, "header": {},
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
	return unicode.Is(unicode.Cf, r) || (unicode.IsControl(r) && r != '\n' && r != '\t' && r != '\r')
}

func stripInvisible(s string) string {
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

package native_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/jveko/trellis/internal/provider"
	"github.com/jveko/trellis/internal/provider/native"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func servePage(t *testing.T, contentType, body string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if contentType != "" {
			w.Header().Set("Content-Type", contentType)
		}
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestStatusAndCapabilities(t *testing.T) {
	t.Parallel()
	p := native.New(native.Config{})
	if p.Name() != "native" {
		t.Fatalf("Name() = %q, want native", p.Name())
	}
	caps := p.Capabilities()
	if len(caps) != 1 || !caps.Has(provider.CapExtract) {
		t.Fatalf("Capabilities() = %v, want only extract", caps)
	}
	if got := p.AvailableKeys(); got != 0 {
		t.Fatalf("AvailableKeys() = %d, want 0", got)
	}
	if got := p.CircuitState(); got != "closed" {
		t.Fatalf("CircuitState() = %q, want closed", got)
	}
}

func TestSafeClientBlocksNonPublicAddresses(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("safe client connected to loopback server")
	}))
	defer srv.Close()

	p := native.New(native.Config{})
	targets := []string{
		srv.URL + "/",
		"http://10.0.0.1/",
		"http://[::1]:8080/",
	}
	for _, target := range targets {
		_, err := p.Extract(context.Background(), provider.ExtractQuery{URL: target, MaxChars: 100})
		if !errors.Is(err, native.ErrBlockedAddress) {
			t.Fatalf("Extract(%q) error = %v, want ErrBlockedAddress", target, err)
		}
	}
}

func TestAllowPrivateIPsExtractsHTTPServerPage(t *testing.T) {
	t.Parallel()
	srv := servePage(t, "text/html; charset=utf-8",
		`<html><head><title>Private   Page</title></head><body><article><p>Hello native world!</p></article></body></html>`)

	p := native.New(native.Config{AllowPrivateIPs: true})
	res, err := p.Extract(context.Background(), provider.ExtractQuery{URL: srv.URL + "/page#section"})
	if err != nil {
		t.Fatalf("Extract() error = %v", err)
	}
	if res.URL != srv.URL+"/page" {
		t.Fatalf("URL = %q, want fragment stripped %q", res.URL, srv.URL+"/page")
	}
	if res.Title != "Private Page" || res.Content != "Hello native world!" ||
		res.Provider != "native" || res.Truncated {
		t.Fatalf("Extract() = %+v", res)
	}
}

func TestCustomClientExtractsPage(t *testing.T) {
	t.Parallel()
	var (
		gotUA string
		done  = make(chan struct{})
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(done)
		gotUA = r.Header.Get("User-Agent")
		w.Header().Set("Content-Type", "text/plain")
		_, _ = io.WriteString(w, "custom client content")
	}))
	defer srv.Close()

	p := native.New(native.Config{Client: srv.Client(), UserAgent: "TrellisTest/1.0"})
	res, err := p.Extract(context.Background(), provider.ExtractQuery{URL: srv.URL, MaxChars: 100})
	if err != nil {
		t.Fatalf("Extract() error = %v", err)
	}
	<-done
	if gotUA != "TrellisTest/1.0" {
		t.Fatalf("User-Agent = %q, want TrellisTest/1.0", gotUA)
	}
	if res.Content != "custom client content" || res.Provider != "native" {
		t.Fatalf("Extract() = %+v", res)
	}
}

func TestHTMLSelectionSkippingAndWhitespace(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name           string
		body           string
		wantTitle      string
		wantContent    string
		mustNotContain []string
	}{
		{
			name: "article preferred and skipped elements removed",
			body: `<html><head><title>Page   Title</title><style>.x{color:red}</style></head>
<body>
<nav>NAV_OUTSIDE</nav>
<header>HEADER_OUTSIDE</header>
<main>MAIN_OUTSIDE</main>
<article>
<h1>Heading</h1>
<p>First <b>bold</b> sentence.</p>
<script>SCRIPT_CONTENT</script>
<style>STYLE_CONTENT</style>
<nav>NAV_INSIDE</nav>
<header>HEADER_INSIDE</header>
<footer>FOOTER_INSIDE</footer>
<aside>ASIDE_CONTENT</aside>
<form><button>BUTTON_CONTENT</button></form>
<div aria-hidden="true">ARIA_HIDDEN_CONTENT</div>
<div hidden>HIDDEN_CONTENT</div>
<p>Second   paragraph
with whitespace collapsed.</p>
</article>
<footer>FOOTER_OUTSIDE</footer>
</body></html>`,
			wantTitle: "Page Title",
			wantContent: "Heading\n\nFirst bold sentence.\n\n" +
				"Second paragraph with whitespace collapsed.",
			mustNotContain: []string{
				"NAV_OUTSIDE", "NAV_INSIDE", "HEADER_OUTSIDE", "HEADER_INSIDE",
				"MAIN_OUTSIDE", "SCRIPT_CONTENT", "STYLE_CONTENT", "FOOTER_INSIDE",
				"FOOTER_OUTSIDE", "ASIDE_CONTENT", "BUTTON_CONTENT",
				"ARIA_HIDDEN_CONTENT", "HIDDEN_CONTENT",
			},
		},
		{
			name:           "main selected when no article",
			body:           `<html><head><title>Main Page</title></head><body><nav>NAV</nav><main><p>Main text</p></main><footer>FOOTER</footer></body></html>`,
			wantTitle:      "Main Page",
			wantContent:    "Main text",
			mustNotContain: []string{"NAV", "FOOTER"},
		},
		{
			name:           "body selected when no article or main",
			body:           `<html><head><title> Body   Title </title></head><body><nav>NAV</nav><p>Body text</p><aside>ASIDE</aside></body></html>`,
			wantTitle:      "Body Title",
			wantContent:    "Body text",
			mustNotContain: []string{"NAV", "ASIDE"},
		},
		{
			name:           "hidden article falls back to body",
			body:           `<html><body><article hidden><p>Hidden article text</p></article><p>Visible body text</p></body></html>`,
			wantTitle:      "",
			wantContent:    "Visible body text",
			mustNotContain: []string{"Hidden article text"},
		},
		{
			name: "hard blocks produce blank lines",
			body: `<html><body><article><p>one</p><p>two</p><div>three</div><p>a   b
c</p></article></body></html>`,
			wantTitle:   "",
			wantContent: "one\n\ntwo\n\nthree\n\na b c",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			srv := servePage(t, "text/html; charset=utf-8", tc.body)
			p := native.New(native.Config{Client: srv.Client()})
			res, err := p.Extract(context.Background(), provider.ExtractQuery{URL: srv.URL})
			if err != nil {
				t.Fatalf("Extract() error = %v", err)
			}
			if res.Title != tc.wantTitle {
				t.Fatalf("Title = %q, want %q", res.Title, tc.wantTitle)
			}
			if res.Content != tc.wantContent {
				t.Fatalf("Content = %q, want %q", res.Content, tc.wantContent)
			}
			if res.Truncated || res.Provider != "native" {
				t.Fatalf("Extract() = %+v, want native non-truncated", res)
			}
			for _, forbidden := range tc.mustNotContain {
				if strings.Contains(res.Content, forbidden) {
					t.Fatalf("Content leaked skipped text %q: %q", forbidden, res.Content)
				}
			}
		})
	}
}

func TestHTMLTruncationRuneSafe(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name          string
		content       string
		maxChars      int
		wantContent   string
		wantTruncated bool
	}{
		{
			name:          "cuts multibyte runes on boundary",
			content:       strings.Repeat("aé€😀", 5),
			maxChars:      4,
			wantContent:   "aé€😀",
			wantTruncated: true,
		},
		{
			name:          "exact rune boundary is not truncated",
			content:       "aé€😀",
			maxChars:      4,
			wantContent:   "aé€😀",
			wantTruncated: false,
		},
		{
			name:          "long multibyte content",
			content:       strings.Repeat("é", 20),
			maxChars:      5,
			wantContent:   "ééééé",
			wantTruncated: true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			body := "<html><body><article><p>" + tc.content + "</p></article></body></html>"
			srv := servePage(t, "text/html", body)
			p := native.New(native.Config{Client: srv.Client()})
			res, err := p.Extract(context.Background(), provider.ExtractQuery{URL: srv.URL, MaxChars: tc.maxChars})
			if err != nil {
				t.Fatalf("Extract() error = %v", err)
			}
			if !utf8.ValidString(res.Content) {
				t.Fatalf("Content is not valid UTF-8: %q", res.Content)
			}
			if res.Content != tc.wantContent || res.Truncated != tc.wantTruncated {
				t.Fatalf("Extract() content=%q truncated=%v, want %q truncated=%v",
					res.Content, res.Truncated, tc.wantContent, tc.wantTruncated)
			}
		})
	}
}

func TestTextPlain(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name          string
		body          string
		maxChars      int
		wantContent   string
		wantTruncated bool
	}{
		{name: "trims outer whitespace keeps inner newline", body: "  hello\nworld  ", maxChars: 100, wantContent: "hello\nworld", wantTruncated: false},
		{name: "truncates", body: "abcdef", maxChars: 3, wantContent: "abc", wantTruncated: true},
		{name: "exact length", body: "abc", maxChars: 3, wantContent: "abc", wantTruncated: false},
		{name: "default max chars 8000", body: strings.Repeat("x", 8001), maxChars: 0, wantContent: strings.Repeat("x", 8000), wantTruncated: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			srv := servePage(t, "text/plain; charset=utf-8", tc.body)
			p := native.New(native.Config{Client: srv.Client()})
			res, err := p.Extract(context.Background(), provider.ExtractQuery{URL: srv.URL, MaxChars: tc.maxChars})
			if err != nil {
				t.Fatalf("Extract() error = %v", err)
			}
			if res.Content != tc.wantContent || res.Truncated != tc.wantTruncated || res.Provider != "native" {
				t.Fatalf("Extract() = %+v, want content len %d truncated=%v", res, len(tc.wantContent), tc.wantTruncated)
			}
		})
	}
}

func TestUnsupportedContentType(t *testing.T) {
	t.Parallel()
	for _, ct := range []string{"application/pdf", "image/png", ";;"} {
		t.Run(ct, func(t *testing.T) {
			t.Parallel()
			srv := servePage(t, ct, "payload")
			p := native.New(native.Config{Client: srv.Client()})
			_, err := p.Extract(context.Background(), provider.ExtractQuery{URL: srv.URL, MaxChars: 100})
			if err == nil || !strings.Contains(err.Error(), "unsupported content type") {
				t.Fatalf("Extract() error = %v, want unsupported content type", err)
			}
		})
	}
}

func TestNon2xxReturnsNonRetryableHTTPError(t *testing.T) {
	t.Parallel()
	for _, status := range []int{http.StatusNotFound, http.StatusInternalServerError} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			t.Parallel()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/html")
				w.WriteHeader(status)
				_, _ = io.WriteString(w, "  not\nfound\there  ")
			}))
			defer srv.Close()
			p := native.New(native.Config{Client: srv.Client()})
			_, err := p.Extract(context.Background(), provider.ExtractQuery{URL: srv.URL, MaxChars: 100})
			if err == nil {
				t.Fatal("Extract() error = nil, want error")
			}
			var httpErr *provider.HTTPError
			if !errors.As(err, &httpErr) {
				t.Fatalf("error = %v, want *provider.HTTPError", err)
			}
			if httpErr.Provider != "native" || httpErr.Status != status ||
				httpErr.Retryable || httpErr.Body != "not found here" {
				t.Fatalf("HTTPError = %+v, want non-retryable status %d body %q", *httpErr, status, "not found here")
			}
		})
	}
}

func TestResponseBodyLimit(t *testing.T) {
	t.Parallel()
	t.Run("exact limit accepted", func(t *testing.T) {
		t.Parallel()
		body := "0123456789abcdef"
		srv := servePage(t, "text/plain", body)
		p := native.New(native.Config{Client: srv.Client(), MaxBodyBytes: int64(len(body))})
		res, err := p.Extract(context.Background(), provider.ExtractQuery{URL: srv.URL, MaxChars: 100})
		if err != nil {
			t.Fatalf("Extract() error = %v", err)
		}
		if res.Content != body {
			t.Fatalf("Content = %q, want %q", res.Content, body)
		}
	})
	t.Run("over limit rejected", func(t *testing.T) {
		t.Parallel()
		srv := servePage(t, "text/plain", "0123456789abcdefg")
		p := native.New(native.Config{Client: srv.Client(), MaxBodyBytes: 16})
		_, err := p.Extract(context.Background(), provider.ExtractQuery{URL: srv.URL, MaxChars: 100})
		if err == nil || !strings.Contains(err.Error(), "exceeds 16 bytes") {
			t.Fatalf("Extract() error = %v, want body-limit error", err)
		}
	})
}

func TestEmptyContentError(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		ct   string
		body string
	}{
		{
			name: "html with only skipped elements",
			ct:   "text/html",
			body: `<html><head><title>Only Title</title></head><body><script>var x = 1;</script>  </body></html>`,
		},
		{
			name: "whitespace text plain",
			ct:   "text/plain",
			body: "  \n\t  ",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			srv := servePage(t, tc.ct, tc.body)
			p := native.New(native.Config{Client: srv.Client()})
			_, err := p.Extract(context.Background(), provider.ExtractQuery{URL: srv.URL, MaxChars: 100})
			if err == nil || !strings.Contains(err.Error(), "empty content") {
				t.Fatalf("Extract() error = %v, want empty content error", err)
			}
		})
	}
}

func TestBOMPrefixedHTMLStripped(t *testing.T) {
	t.Parallel()
	srv := servePage(t, "text/html; charset=utf-8",
		"\xef\xbb\xbf  <!DOCTYPE html><html><head><title>BOM   Title</title></head>"+
			"<body><article><p>Clean body text</p></article></body></html>")
	p := native.New(native.Config{Client: srv.Client()})
	res, err := p.Extract(context.Background(), provider.ExtractQuery{URL: srv.URL, MaxChars: 100})
	if err != nil {
		t.Fatalf("Extract() error = %v", err)
	}
	if res.Title != "BOM Title" {
		t.Fatalf("Title = %q, want %q", res.Title, "BOM Title")
	}
	if res.Content != "Clean body text" {
		t.Fatalf("Content = %q, want %q", res.Content, "Clean body text")
	}
	if strings.ContainsRune(res.Content, '\ufeff') || strings.ContainsRune(res.Title, '\ufeff') {
		t.Fatalf("extracted result contains BOM: title=%q content=%q", res.Title, res.Content)
	}
	if res.Provider != "native" || res.Truncated {
		t.Fatalf("Extract() = %+v, want native non-truncated", res)
	}
}

func TestMissingContentTypeSniffsHTML(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name        string
		body        string
		wantContent string
		wantErr     string
	}{
		{
			name:        "html detected from body",
			body:        "  <!DOCTYPE html><html><head><title>Sniffed</title></head><body><p>sniffed body</p></body></html>",
			wantContent: "sniffed body",
		},
		{
			name:        "html detected from BOM-prefixed body",
			body:        "\xef\xbb\xbf  <!DOCTYPE html><html><head><title>Sniffed</title></head><body><p>sniffed body</p></body></html>",
			wantContent: "sniffed body",
		},
		{
			name:    "non-html rejected",
			body:    "plain text body",
			wantErr: "unsupported content type",
		},
		{
			name:    "unknown tag rejected",
			body:    "<not-html>content</not-html>",
			wantErr: "unsupported content type",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			body := tc.body
			client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader(body)),
					Request:    req,
				}, nil
			})}
			p := native.New(native.Config{Client: client})
			res, err := p.Extract(context.Background(), provider.ExtractQuery{URL: "https://example.com/page", MaxChars: 100})
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("Extract() error = %v, want containing %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("Extract() error = %v", err)
			}
			if res.Content != tc.wantContent {
				t.Fatalf("Content = %q, want %q", res.Content, tc.wantContent)
			}
			if res.Title != "Sniffed" {
				t.Fatalf("Title = %q, want Sniffed", res.Title)
			}
		})
	}
}

func TestRedirectLimitsAndScheme(t *testing.T) {
	t.Parallel()
	t.Run("redirect limit", func(t *testing.T) {
		t.Parallel()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "/next", http.StatusFound)
		}))
		defer srv.Close()
		p := native.New(native.Config{AllowPrivateIPs: true})
		_, err := p.Extract(context.Background(), provider.ExtractQuery{URL: srv.URL + "/start", MaxChars: 100})
		if err == nil || !strings.Contains(err.Error(), "too many redirects") {
			t.Fatalf("Extract() error = %v, want redirect limit error", err)
		}
	})
	t.Run("unsupported redirect scheme", func(t *testing.T) {
		t.Parallel()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Location", "ftp://example.com/file")
			w.WriteHeader(http.StatusFound)
		}))
		defer srv.Close()
		p := native.New(native.Config{AllowPrivateIPs: true})
		_, err := p.Extract(context.Background(), provider.ExtractQuery{URL: srv.URL + "/start", MaxChars: 100})
		if err == nil || !strings.Contains(err.Error(), "unsupported redirect scheme") {
			t.Fatalf("Extract() error = %v, want redirect scheme error", err)
		}
	})
}

func TestBreakerOpensAndBlocksRequests(t *testing.T) {
	t.Parallel()
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Header().Set("Content-Type", "text/html")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = io.WriteString(w, "<html><body>error</body></html>")
	}))
	defer srv.Close()

	p := native.New(native.Config{Client: srv.Client()})
	if got := p.CircuitState(); got != "closed" {
		t.Fatalf("initial CircuitState() = %q, want closed", got)
	}
	for i := range 5 {
		_, err := p.Extract(context.Background(), provider.ExtractQuery{URL: srv.URL, MaxChars: 100})
		var httpErr *provider.HTTPError
		if !errors.As(err, &httpErr) || httpErr.Status != http.StatusInternalServerError {
			t.Fatalf("call %d error = %v, want HTTPError 500", i, err)
		}
	}
	if got := p.CircuitState(); got != "open" {
		t.Fatalf("CircuitState() after 5 failures = %q, want open", got)
	}
	if got := requests.Load(); got != 5 {
		t.Fatalf("server requests = %d, want 5", got)
	}

	_, err := p.Extract(context.Background(), provider.ExtractQuery{URL: srv.URL, MaxChars: 100})
	var httpErr *provider.HTTPError
	if !errors.As(err, &httpErr) {
		t.Fatalf("error = %v, want *provider.HTTPError", err)
	}
	if httpErr.Status != http.StatusServiceUnavailable || !httpErr.Retryable ||
		!strings.Contains(httpErr.Body, "circuit open") {
		t.Fatalf("HTTPError = %+v, want retryable 503 circuit open", *httpErr)
	}
	if httpErr.RetryAfter <= 9*time.Second || httpErr.RetryAfter > 10*time.Second {
		t.Fatalf("HTTPError.RetryAfter = %v, want in (9s, 10s]", httpErr.RetryAfter)
	}
	if got := requests.Load(); got != 5 {
		t.Fatalf("server requests after circuit open = %d, want 5", got)
	}
}

func TestBreakerSuccessResetsFailures(t *testing.T) {
	t.Parallel()
	var status atomic.Int32
	status.Store(http.StatusInternalServerError)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		code := int(status.Load())
		w.Header().Set("Content-Type", "text/html")
		w.WriteHeader(code)
		if code == http.StatusOK {
			_, _ = io.WriteString(w, "<html><body><p>ok</p></body></html>")
			return
		}
		_, _ = io.WriteString(w, "<html><body>error</body></html>")
	}))
	defer srv.Close()

	p := native.New(native.Config{Client: srv.Client()})
	call := func(t *testing.T) error {
		t.Helper()
		_, err := p.Extract(context.Background(), provider.ExtractQuery{URL: srv.URL, MaxChars: 100})
		return err
	}
	for range 4 {
		if err := call(t); err == nil {
			t.Fatal("expected error on 500")
		}
	}
	if got := p.CircuitState(); got != "closed" {
		t.Fatalf("CircuitState() after 4 failures = %q, want closed", got)
	}
	status.Store(http.StatusOK)
	if err := call(t); err != nil {
		t.Fatalf("success call error = %v", err)
	}
	status.Store(http.StatusInternalServerError)
	for range 4 {
		if err := call(t); err == nil {
			t.Fatal("expected error on 500")
		}
	}
	if got := p.CircuitState(); got != "closed" {
		t.Fatalf("CircuitState() after reset + 4 failures = %q, want closed", got)
	}
	if err := call(t); err == nil {
		t.Fatal("expected error on 5th consecutive failure")
	}
	if got := p.CircuitState(); got != "open" {
		t.Fatalf("CircuitState() after 5 consecutive failures = %q, want open", got)
	}
}

func TestAllowedDomains(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name        string
		allowed     []string
		target      string
		wantAllowed bool
	}{
		{name: "empty allowlist permits any host", allowed: nil, target: "https://any.example/page", wantAllowed: true},
		{name: "exact host match", allowed: []string{"example.com"}, target: "https://example.com/page", wantAllowed: true},
		{name: "bare domain allows subdomain", allowed: []string{"example.com"}, target: "https://sub.example.com/page", wantAllowed: true},
		{name: "bare domain allows deep subdomain", allowed: []string{"example.com"}, target: "https://a.b.example.com/page", wantAllowed: true},
		{name: "bare domain rejects suffix spoof", allowed: []string{"example.com"}, target: "https://notexample.com/page", wantAllowed: false},
		{name: "wildcard matches subdomain", allowed: []string{"*.example.com"}, target: "https://sub.example.com/page", wantAllowed: true},
		{name: "wildcard matches deep subdomain", allowed: []string{"*.example.com"}, target: "https://a.b.example.com/page", wantAllowed: true},
		{name: "wildcard does not match bare domain", allowed: []string{"*.example.com"}, target: "https://example.com/page", wantAllowed: false},
		{name: "wildcard rejects suffix spoof", allowed: []string{"*.example.com"}, target: "https://notexample.com/page", wantAllowed: false},
		{name: "rule case whitespace and trailing dot normalized", allowed: []string{"  Example.COM. "}, target: "https://sub.EXAMPLE.com./page", wantAllowed: true},
		{name: "multiple rules any match", allowed: []string{"*.example.com", "other.org"}, target: "https://other.org/page", wantAllowed: true},
		{name: "multiple rules none match", allowed: []string{"example.com", "other.org"}, target: "https://third.net/page", wantAllowed: false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var calls atomic.Int32
			client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				calls.Add(1)
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"text/html"}},
					Body:       io.NopCloser(strings.NewReader("<html><body><p>allowed body</p></body></html>")),
					Request:    req,
				}, nil
			})}
			p := native.New(native.Config{Client: client, AllowedDomains: tc.allowed})
			res, err := p.Extract(context.Background(), provider.ExtractQuery{URL: tc.target, MaxChars: 100})
			if tc.wantAllowed {
				if err != nil {
					t.Fatalf("Extract(%q) error = %v, want allowed", tc.target, err)
				}
				if res.Content != "allowed body" || res.Provider != "native" {
					t.Fatalf("Extract(%q) = %+v, want allowed body", tc.target, res)
				}
				if got := calls.Load(); got != 1 {
					t.Fatalf("transport calls = %d, want 1", got)
				}
				return
			}
			if !errors.Is(err, native.ErrDomainNotAllowed) {
				t.Fatalf("Extract(%q) error = %v, want ErrDomainNotAllowed", tc.target, err)
			}
			if got := calls.Load(); got != 0 {
				t.Fatalf("transport calls = %d, want 0 for disallowed domain", got)
			}
		})
	}
}

func TestAllowedDomainsRedirectChecks(t *testing.T) {
	t.Parallel()

	t.Run("redirect to disallowed host rejected", func(t *testing.T) {
		t.Parallel()
		var targetHits atomic.Int32
		target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			targetHits.Add(1)
			w.Header().Set("Content-Type", "text/html")
			_, _ = io.WriteString(w, "<html><body><p>should not be fetched</p></body></html>")
		}))
		defer target.Close()
		targetURL := strings.Replace(target.URL, "127.0.0.1", "localhost", 1)

		source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, targetURL+"/final", http.StatusFound)
		}))
		defer source.Close()

		p := native.New(native.Config{
			Client:         source.Client(),
			AllowedDomains: []string{"127.0.0.1"},
		})
		_, err := p.Extract(context.Background(), provider.ExtractQuery{URL: source.URL + "/start", MaxChars: 100})
		if !errors.Is(err, native.ErrDomainNotAllowed) {
			t.Fatalf("Extract() error = %v, want ErrDomainNotAllowed", err)
		}
		if got := targetHits.Load(); got != 0 {
			t.Fatalf("redirect target hits = %d, want 0", got)
		}
	})

	t.Run("redirect to allowed host succeeds", func(t *testing.T) {
		t.Parallel()
		target := servePage(t, "text/html", `<html><body><p>redirect target</p></body></html>`)
		source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, target.URL+"/final", http.StatusFound)
		}))
		defer source.Close()

		p := native.New(native.Config{
			Client:         source.Client(),
			AllowedDomains: []string{"127.0.0.1"},
		})
		res, err := p.Extract(context.Background(), provider.ExtractQuery{URL: source.URL + "/start", MaxChars: 100})
		if err != nil {
			t.Fatalf("Extract() error = %v", err)
		}
		if res.Content != "redirect target" || res.Provider != "native" {
			t.Fatalf("Extract() = %+v, want redirect target content", res)
		}
	})
}

func TestInvisibleCharactersStripped(t *testing.T) {
	t.Parallel()

	t.Run("html title and content", func(t *testing.T) {
		t.Parallel()
		body := "<html><head><title>Ti\u200Btle\u202E \uFEFFTest</title></head><body><article>" +
			"<p>Hello\u200B\u200C\u200D world\x07\u202E\u2066!</p>" +
			"<p>Emoji 😀 café 日本語</p>" +
			"</article></body></html>"
		srv := servePage(t, "text/html; charset=utf-8", body)
		p := native.New(native.Config{Client: srv.Client()})
		res, err := p.Extract(context.Background(), provider.ExtractQuery{URL: srv.URL, MaxChars: 200})
		if err != nil {
			t.Fatalf("Extract() error = %v", err)
		}
		if res.Title != "Title Test" {
			t.Fatalf("Title = %q, want %q", res.Title, "Title Test")
		}
		const wantContent = "Hello world!\n\nEmoji 😀 café 日本語"
		if res.Content != wantContent {
			t.Fatalf("Content = %q, want %q", res.Content, wantContent)
		}
		for _, r := range []rune{'\u200B', '\u200C', '\u200D', '\uFEFF', '\u202E', '\u2066', '\x07'} {
			if strings.ContainsRune(res.Title, r) || strings.ContainsRune(res.Content, r) {
				t.Fatalf("invisible rune %U survived: title=%q content=%q", r, res.Title, res.Content)
			}
		}
	})

	t.Run("text plain", func(t *testing.T) {
		t.Parallel()
		srv := servePage(t, "text/plain; charset=utf-8", " plain\u200Btext\x07\u202E\u2066 😀 café\uFEFF ")
		p := native.New(native.Config{Client: srv.Client()})
		res, err := p.Extract(context.Background(), provider.ExtractQuery{URL: srv.URL, MaxChars: 200})
		if err != nil {
			t.Fatalf("Extract() error = %v", err)
		}
		const want = "plaintext 😀 café"
		if res.Content != want {
			t.Fatalf("Content = %q, want %q", res.Content, want)
		}
	})
}

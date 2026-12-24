package native_test

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/jveko/trellis/internal/provider"
	"github.com/jveko/trellis/internal/provider/native"
)

func TestMain(m *testing.M) {
	provider.DisablePacing()
	code := m.Run()
	provider.EnablePacing()
	os.Exit(code)
}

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
		"http://0.1.2.3/",
		"http://192.0.0.1/",
		"http://198.18.0.1/",
		"http://192.0.2.1/",
		"http://192.88.99.1/",
		"http://198.51.100.1/",
		"http://203.0.113.1/",
		"http://240.0.0.1/",
		"http://[2001::1]/",
		"http://[2001:db8::1]/",
		"http://[2002::1]/",
		"http://[64:ff9b::1]/",
		"http://[64:ff9b:1::1]/",
		"http://[100::1]/",
		"http://[::127.0.0.1]/",
		"http://[fec0::1]/",
		"http://[2001:2::1]/",
		"http://[2001:10::1]/",
		"http://[2001:20::1]/",
		"http://[3fff::1]/",
	}
	for _, target := range targets {
		_, err := p.Extract(context.Background(), provider.ExtractQuery{URL: target, MaxChars: 100})
		if !errors.Is(err, native.ErrBlockedAddress) || !errors.Is(err, provider.ErrBlockedAddress) {
			t.Fatalf("Extract(%q) error = %v, want native and provider ErrBlockedAddress", target, err)
		}
		info := provider.ClassifyError(err)
		if info.Code != provider.ErrorCodeInvalidRequest || info.Retryable ||
			!strings.Contains(info.Message, "private") ||
			!strings.Contains(info.Hint, "public http(s) URL") ||
			!strings.Contains(info.Hint, "TRELLIS_ALLOW_PRIVATE_IPS") {
			t.Fatalf("ClassifyError(%q) = %+v, want non-retryable invalid_request with private-target hint", target, info)
		}
	}
}

func TestProbeTargetStatus(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name       string
		headStatus int
		getStatus  int
		wantStatus int
		wantMethod []string
	}{
		{name: "head 404 confirmed by get", headStatus: http.StatusNotFound, getStatus: http.StatusNotFound, wantStatus: http.StatusNotFound, wantMethod: []string{http.MethodHead, http.MethodGet}},
		{name: "head 404 but get succeeds", headStatus: http.StatusNotFound, getStatus: http.StatusOK, wantStatus: http.StatusOK, wantMethod: []string{http.MethodHead, http.MethodGet}},
		{name: "head 200 stops", headStatus: http.StatusOK, wantStatus: http.StatusOK, wantMethod: []string{http.MethodHead}},
		{name: "head 405 proceeds", headStatus: http.StatusMethodNotAllowed, wantStatus: http.StatusMethodNotAllowed, wantMethod: []string{http.MethodHead}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			methods := make(chan string, 4)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				methods <- r.Method
				status := tc.headStatus
				if r.Method == http.MethodGet {
					status = tc.getStatus
				}
				w.WriteHeader(status)
			}))
			defer srv.Close()
			p := native.New(native.Config{AllowPrivateIPs: true, Client: srv.Client()})
			got, err := p.ProbeTargetStatus(context.Background(), srv.URL+"/page")
			if err != nil {
				t.Fatalf("ProbeTargetStatus() error = %v", err)
			}
			if got != tc.wantStatus {
				t.Fatalf("ProbeTargetStatus() status = %d, want %d", got, tc.wantStatus)
			}
			var seen []string
			for len(methods) > 0 {
				seen = append(seen, <-methods)
			}
			if len(seen) != len(tc.wantMethod) {
				t.Fatalf("methods = %v, want %v", seen, tc.wantMethod)
			}
			for i := range seen {
				if seen[i] != tc.wantMethod[i] {
					t.Fatalf("methods = %v, want %v", seen, tc.wantMethod)
				}
			}
		})
	}

	t.Run("private target rejected", func(t *testing.T) {
		p := native.New(native.Config{})
		if _, err := p.ProbeTargetStatus(context.Background(), "http://127.0.0.1/private"); err == nil {
			t.Fatal("ProbeTargetStatus() error = nil, want private target rejection")
		}
	})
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
				"HEADER_INSIDE\n\nSecond paragraph with whitespace collapsed.",
			mustNotContain: []string{
				"NAV_OUTSIDE", "NAV_INSIDE", "HEADER_OUTSIDE",
				"MAIN_OUTSIDE", "SCRIPT_CONTENT", "STYLE_CONTENT", "FOOTER_INSIDE",
				"FOOTER_OUTSIDE", "ASIDE_CONTENT", "BUTTON_CONTENT",
				"ARIA_HIDDEN_CONTENT", "HIDDEN_CONTENT",
			},
		},
		{
			name: "article header headline preserved",
			body: `<html><body>
<header>SITE_HEADER_OUTSIDE</header>
<article><header><h1>Article Headline</h1><p>Byline</p></header>
<p>Body text</p></article></body></html>`,
			wantTitle:      "",
			wantContent:    "Article Headline\n\nByline\n\nBody text",
			mustNotContain: []string{"SITE_HEADER_OUTSIDE"},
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
	for _, ct := range []string{"application/pdf", "application/pdf; foo", "image/png", ";;"} {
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

func TestMalformedContentTypeFallsBackToBody(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name        string
		contentType string
		body        string
		wantContent string
	}{
		{
			name:        "empty charset parameter",
			contentType: "text/html; charset=",
			body:        `<!DOCTYPE html><html><body><article><p>visible body</p></article></body></html>`,
			wantContent: "visible body",
		},
		{
			name:        "bare parameter token",
			contentType: "text/html; foo",
			body:        `<!DOCTYPE html><html><body><article><p>visible body</p></article></body></html>`,
			wantContent: "visible body",
		},
		{
			name:        "malformed media type smells off body",
			contentType: "; charset=",
			body:        `<!DOCTYPE html><html><body><p>sniffed body</p></body></html>`,
			wantContent: "sniffed body",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			srv := servePage(t, tc.contentType, tc.body)
			p := native.New(native.Config{Client: srv.Client()})
			res, err := p.Extract(context.Background(), provider.ExtractQuery{URL: srv.URL, MaxChars: 100})
			if err != nil {
				t.Fatalf("Extract() error = %v", err)
			}
			if res.Content != tc.wantContent {
				t.Fatalf("Content = %q, want %q", res.Content, tc.wantContent)
			}
		})
	}
}

func TestMalformedContentTypeSalvagesCharset(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name        string
		contentType string
		body        string
		wantTitle   string
		wantContent string
	}{
		{
			name:        "parameters after malformed bare token salvaged",
			contentType: "text/plain; broken; charset=windows-1252",
			body:        "price \x80 5",
			wantContent: "price € 5",
		},
		{
			name:        "malformed header with trailing token salvages us-ascii charset",
			contentType: "text/html; charset=us-ascii; broken",
			body: "<html><head><title>Caf\xe9</title></head><body><article>" +
				"<p>ol\xe9</p></article></body></html>",
			wantTitle:   "Café",
			wantContent: "olé",
		},
		{
			name:        "quoted charset unclosed still salvaged",
			contentType: `text/html; charset="windows-1252`,
			body: "<html><head><title>Caf\xe9</title></head><body><article>" +
				"<p>ol\xe9</p></article></body></html>",
			wantTitle:   "Café",
			wantContent: "olé",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			srv := servePage(t, tc.contentType, tc.body)
			p := native.New(native.Config{Client: srv.Client()})
			res, err := p.Extract(context.Background(), provider.ExtractQuery{URL: srv.URL, MaxChars: 100})
			if err != nil {
				t.Fatalf("Extract() error = %v", err)
			}
			if res.Title != tc.wantTitle || res.Content != tc.wantContent {
				t.Fatalf("Extract() title=%q content=%q, want title=%q content=%q",
					res.Title, res.Content, tc.wantTitle, tc.wantContent)
			}
			if !utf8.ValidString(res.Title) || !utf8.ValidString(res.Content) {
				t.Fatalf("decoded text is not valid UTF-8: title=%q content=%q", res.Title, res.Content)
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
			wantBody := fmt.Sprintf("target returned HTTP %d", status)
			if httpErr.Provider != "native" || httpErr.Status != status ||
				httpErr.Retryable || httpErr.Body != wantBody || httpErr.TargetStatus != status {
				t.Fatalf("HTTPError = %+v, want non-retryable target status %d body %q", *httpErr, status, wantBody)
			}
			info := provider.ClassifyError(err)
			if info.Retryable {
				t.Fatalf("ClassifyError() = %+v, want non-retryable target error", info)
			}
			if status >= 500 && errors.Is(err, provider.ErrUpstreamUnavailable) {
				t.Fatalf("errors.Is(%v, ErrUpstreamUnavailable) = true, want false for non-retryable target error", err)
			}
		})
	}
}

func TestTargetRetryableStatusesAndRetryAfter(t *testing.T) {
	t.Parallel()
	tests := []struct {
		status       int
		retryAfter   string
		wantRetry    bool
		wantRetryDur time.Duration
		wantInfoCode provider.ErrorCode
	}{
		{status: http.StatusTooManyRequests, retryAfter: "5", wantRetry: true, wantRetryDur: 5 * time.Second, wantInfoCode: provider.ErrorCodeRateLimited},
		{status: http.StatusServiceUnavailable, retryAfter: "3", wantRetry: true, wantRetryDur: 3 * time.Second, wantInfoCode: provider.ErrorCodeUpstreamUnavailable},
		{status: http.StatusRequestTimeout, retryAfter: "2", wantRetry: true, wantRetryDur: 2 * time.Second, wantInfoCode: provider.ErrorCodeTimeout},
		{status: http.StatusInternalServerError, retryAfter: "5", wantRetry: false, wantInfoCode: provider.ErrorCodeUpstreamUnavailable},
		{status: http.StatusNotFound, wantRetry: false, wantInfoCode: provider.ErrorCodeNotFound},
	}
	for _, tc := range tests {
		t.Run(fmt.Sprint(tc.status), func(t *testing.T) {
			t.Parallel()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.retryAfter != "" {
					w.Header().Set("Retry-After", tc.retryAfter)
				}
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, "slow down")
			}))
			defer srv.Close()
			p := native.New(native.Config{Client: srv.Client()})
			_, err := p.Extract(context.Background(), provider.ExtractQuery{URL: srv.URL, MaxChars: 100})
			var httpErr *provider.HTTPError
			if !errors.As(err, &httpErr) {
				t.Fatalf("error = %v, want *provider.HTTPError", err)
			}
			if httpErr.Status != tc.status || httpErr.Retryable != tc.wantRetry {
				t.Fatalf("HTTPError = %+v, want status=%d retryable=%v", *httpErr, tc.status, tc.wantRetry)
			}
			if httpErr.RetryAfter != tc.wantRetryDur {
				t.Fatalf("RetryAfter = %v, want %v", httpErr.RetryAfter, tc.wantRetryDur)
			}
			info := provider.ClassifyError(err)
			if info.Code != tc.wantInfoCode || info.Retryable != tc.wantRetry {
				t.Fatalf("ClassifyError() = %+v, want code=%s retryable=%v", info, tc.wantInfoCode, tc.wantRetry)
			}
		})
	}
}

func TestNoUsableContentClassification(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name        string
		contentType string
		body        string
		wantBody    string
	}{
		{name: "unsupported content type", contentType: "application/pdf", body: "%PDF", wantBody: "unsupported content type"},
		{name: "empty content", contentType: "text/html", body: "<html><body><script>x</script></body></html>", wantBody: "empty content"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			srv := servePage(t, tc.contentType, tc.body)
			p := native.New(native.Config{Client: srv.Client()})
			_, err := p.Extract(context.Background(), provider.ExtractQuery{URL: srv.URL, MaxChars: 100})
			var httpErr *provider.HTTPError
			if !errors.As(err, &httpErr) {
				t.Fatalf("error = %v, want *provider.HTTPError", err)
			}
			if httpErr.Provider != "native" || httpErr.Status != 0 || httpErr.Retryable || httpErr.Body != tc.wantBody {
				t.Fatalf("HTTPError = %+v, want native status 0 body %q", *httpErr, tc.wantBody)
			}
			info := provider.ClassifyError(err)
			if info.Code != provider.ErrorCodeNoContent || info.Retryable {
				t.Fatalf("ClassifyError() = %+v, want non-retryable no_usable_content", info)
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
		{
			name:    "xml pdf and person tags rejected",
			body:    "<pdf><person>Alice</person></pdf>",
			wantErr: "unsupported content type",
		},
		{
			name:        "html tag with attributes accepted",
			body:        `<html lang="en"><head><title>Sniffed</title></head><body><p class="lead">sniffed body</p></body></html>`,
			wantContent: "sniffed body",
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

func TestRedirectCapLimits(t *testing.T) {
	t.Parallel()
	redirectChain := func(t *testing.T, redirects int) *httptest.Server {
		t.Helper()
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n, err := strconv.Atoi(strings.TrimPrefix(r.URL.Path, "/"))
			if err != nil || n >= redirects {
				w.Header().Set("Content-Type", "text/html")
				_, _ = io.WriteString(w, `<html><body><p>redirect done</p></body></html>`)
				return
			}
			http.Redirect(w, r, fmt.Sprintf("/%d", n+1), http.StatusFound)
		}))
	}
	t.Run("built-in safe client caps redirects at 5", func(t *testing.T) {
		t.Parallel()
		okSrv := redirectChain(t, 4)
		defer okSrv.Close()
		p := native.New(native.Config{AllowPrivateIPs: true})
		res, err := p.Extract(context.Background(), provider.ExtractQuery{URL: okSrv.URL + "/0", MaxChars: 100})
		if err != nil {
			t.Fatalf("Extract() error = %v, want success at 4 redirects", err)
		}
		if res.Content != "redirect done" {
			t.Fatalf("Content = %q, want redirect done", res.Content)
		}

		failSrv := redirectChain(t, 5)
		defer failSrv.Close()
		_, err = p.Extract(context.Background(), provider.ExtractQuery{URL: failSrv.URL + "/0", MaxChars: 100})
		if err == nil || !strings.Contains(err.Error(), "too many redirects") {
			t.Fatalf("Extract() error = %v, want redirect cap error at 5 redirects", err)
		}
	})
	t.Run("allowlist-wrapped custom client caps redirects at 10", func(t *testing.T) {
		t.Parallel()
		okSrv := redirectChain(t, 9)
		defer okSrv.Close()
		p := native.New(native.Config{Client: okSrv.Client(), AllowedDomains: []string{"127.0.0.1"}})
		res, err := p.Extract(context.Background(), provider.ExtractQuery{URL: okSrv.URL + "/0", MaxChars: 100})
		if err != nil {
			t.Fatalf("Extract() error = %v, want success at 9 redirects", err)
		}
		if res.Content != "redirect done" {
			t.Fatalf("Content = %q, want redirect done", res.Content)
		}

		failSrv := redirectChain(t, 10)
		defer failSrv.Close()
		p = native.New(native.Config{Client: failSrv.Client(), AllowedDomains: []string{"127.0.0.1"}})
		_, err = p.Extract(context.Background(), provider.ExtractQuery{URL: failSrv.URL + "/0", MaxChars: 100})
		if err == nil || !strings.Contains(err.Error(), "too many redirects") {
			t.Fatalf("Extract() error = %v, want redirect cap error at 10 redirects", err)
		}
	})
}

func TestTargetFailuresDoNotOpenBreakerOrPoisonGoodHost(t *testing.T) {
	t.Parallel()

	t.Run("target 5xx and 4xx", func(t *testing.T) {
		t.Parallel()
		var status atomic.Int32
		status.Store(http.StatusInternalServerError)
		failing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/html")
			w.WriteHeader(int(status.Load()))
			_, _ = io.WriteString(w, "<html><body>error</body></html>")
		}))
		defer failing.Close()
		good := servePage(t, "text/html", `<html><body><p>good host</p></body></html>`)

		p := native.New(native.Config{Client: failing.Client()})
		for i := range 5 {
			_, err := p.Extract(context.Background(), provider.ExtractQuery{URL: failing.URL, MaxChars: 100})
			var httpErr *provider.HTTPError
			if !errors.As(err, &httpErr) || httpErr.Status != http.StatusInternalServerError {
				t.Fatalf("call %d error = %v, want HTTPError 500", i, err)
			}
			if got := p.CircuitState(); got != "closed" {
				t.Fatalf("CircuitState() after call %d = %q, want closed", i+1, got)
			}
		}
		status.Store(http.StatusNotFound)
		_, err := p.Extract(context.Background(), provider.ExtractQuery{URL: failing.URL, MaxChars: 100})
		var httpErr *provider.HTTPError
		if !errors.As(err, &httpErr) || httpErr.Status != http.StatusNotFound {
			t.Fatalf("404 error = %v, want HTTPError 404", err)
		}
		res, err := p.Extract(context.Background(), provider.ExtractQuery{URL: good.URL, MaxChars: 100})
		if err != nil {
			t.Fatalf("good host Extract() error = %v, want success", err)
		}
		if res.Content != "good host" {
			t.Fatalf("good host Content = %q, want \"good host\"", res.Content)
		}
		if got := p.CircuitState(); got != "closed" {
			t.Fatalf("CircuitState() = %q, want closed throughout", got)
		}
	})

	t.Run("transport and DNS failures", func(t *testing.T) {
		t.Parallel()
		good := servePage(t, "text/html", `<html><body><p>good host</p></body></html>`)
		var failing atomic.Bool
		failing.Store(true)
		client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if failing.Load() {
				return nil, errors.New("dial tcp: lookup dead.example: no such host")
			}
			return http.DefaultTransport.RoundTrip(req)
		})}
		p := native.New(native.Config{Client: client})
		for i := range 5 {
			_, err := p.Extract(context.Background(), provider.ExtractQuery{URL: "https://dead.example/page", MaxChars: 100})
			if err == nil {
				t.Fatalf("call %d error = nil, want transport failure", i)
			}
			if got := p.CircuitState(); got != "closed" {
				t.Fatalf("CircuitState() after call %d = %q, want closed", i+1, got)
			}
		}
		failing.Store(false)
		res, err := p.Extract(context.Background(), provider.ExtractQuery{URL: good.URL, MaxChars: 100})
		if err != nil {
			t.Fatalf("good host after transport failures error = %v", err)
		}
		if res.Content != "good host" {
			t.Fatalf("good host Content = %q, want \"good host\"", res.Content)
		}
	})

	t.Run("redirect loop", func(t *testing.T) {
		t.Parallel()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "/next", http.StatusFound)
		}))
		defer srv.Close()
		p := native.New(native.Config{Client: srv.Client()})
		for i := range 5 {
			_, err := p.Extract(context.Background(), provider.ExtractQuery{URL: srv.URL + "/start", MaxChars: 100})
			if err == nil {
				t.Fatalf("call %d error = nil, want redirect failure", i)
			}
			if got := p.CircuitState(); got != "closed" {
				t.Fatalf("CircuitState() after call %d = %q, want closed", i+1, got)
			}
		}
	})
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
			if !errors.Is(err, native.ErrDomainNotAllowed) || !errors.Is(err, provider.ErrDomainNotAllowed) {
				t.Fatalf("Extract(%q) error = %v, want native and provider ErrDomainNotAllowed", tc.target, err)
			}
			info := provider.ClassifyError(err)
			if info.Code != provider.ErrorCodeInvalidRequest || info.Retryable ||
				!strings.Contains(info.Message, "domain") ||
				!strings.Contains(info.Hint, "TRELLIS_NATIVE_ALLOWED_DOMAINS") {
				t.Fatalf("ClassifyError(%q) = %+v, want non-retryable invalid_request with domain hint", tc.target, info)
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

func encodeUTF16Page(s string, bigEndian bool) string {
	units := utf16.Encode([]rune(s))
	buf := make([]byte, 2+2*len(units))
	var order binary.ByteOrder = binary.LittleEndian
	if bigEndian {
		order = binary.BigEndian
		buf[0], buf[1] = 0xFE, 0xFF
	} else {
		buf[0], buf[1] = 0xFF, 0xFE
	}
	for i, unit := range units {
		order.PutUint16(buf[2+2*i:], unit)
	}
	return string(buf)
}

func encodeUTF16NoBOM(s string, bigEndian bool) string {
	units := utf16.Encode([]rune(s))
	buf := make([]byte, 2*len(units))
	var order binary.ByteOrder = binary.LittleEndian
	if bigEndian {
		order = binary.BigEndian
	}
	for i, unit := range units {
		order.PutUint16(buf[2*i:], unit)
	}
	return string(buf)
}

func TestCharsetDecoding(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name        string
		contentType string
		body        string
		wantTitle   string
		wantContent string
	}{
		{
			name:        "windows-1252 from content type",
			contentType: "text/html; charset=windows-1252",
			body: "<html><head><title>Caf\xe9</title></head><body><article>" +
				"<p>na\xefve r\xe9sum\xe9 costs \x80 5</p></article></body></html>",
			wantTitle:   "Café",
			wantContent: "naïve résumé costs € 5",
		},
		{
			name:        "iso-8859-1 meta charset without header charset",
			contentType: "text/html",
			body: "<html><head><meta charset=\"iso-8859-1\"><title>Caf\xe9</title></head>" +
				"<body><article><p>ol\xe9</p></article></body></html>",
			wantTitle:   "Café",
			wantContent: "olé",
		},
		{
			name:        "http-equiv meta charset",
			contentType: "text/html",
			body: "<html><head><meta http-equiv=\"Content-Type\" content=\"text/html; charset=windows-1252\">" +
				"<title>Caf\xe9</title></head><body><article><p>na\xefve</p></article></body></html>",
			wantTitle:   "Café",
			wantContent: "naïve",
		},
		{
			name:        "plain text windows-1252 from content type",
			contentType: "text/plain; charset=windows-1252",
			body:        "price \x80 5",
			wantContent: "price € 5",
		},
		{
			name:        "utf-8 still decoded",
			contentType: "text/html; charset=utf-8",
			body:        "<html><head><title>Café</title></head><body><article><p>日本語 😀</p></article></body></html>",
			wantTitle:   "Café",
			wantContent: "日本語 😀",
		},
		{
			name:        "mislabeled latin1 over valid utf-8 stays utf-8",
			contentType: "text/html; charset=iso-8859-1",
			body: "<html><head><title>Café</title></head><body><article>" +
				"<p>naïve résumé costs € 5</p></article></body></html>",
			wantTitle:   "Café",
			wantContent: "naïve résumé costs € 5",
		},
		{
			name:        "utf-16le with BOM",
			contentType: "text/html",
			body:        encodeUTF16Page("<html><head><title>Café</title></head><body><article><p>olé 😀</p></article></body></html>", false),
			wantTitle:   "Café",
			wantContent: "olé 😀",
		},
		{
			name:        "utf-16 header without BOM decodes little endian",
			contentType: "text/html; charset=utf-16",
			body:        encodeUTF16NoBOM("<html><head><title>Café</title></head><body><article><p>olé 😀</p></article></body></html>", false),
			wantTitle:   "Café",
			wantContent: "olé 😀",
		},
		{
			name:        "unicode label decodes little endian",
			contentType: "text/plain; charset=unicode",
			body:        encodeUTF16NoBOM("price € 5", false),
			wantContent: "price € 5",
		},
		{
			name:        "ucs-2 label decodes little endian",
			contentType: "text/plain; charset=ucs-2",
			body:        encodeUTF16NoBOM("price € 5", false),
			wantContent: "price € 5",
		},
		{
			name:        "utf-16be with BOM",
			contentType: "text/plain",
			body:        encodeUTF16Page("price € 5", true),
			wantContent: "price € 5",
		},
		{
			name:        "iso-10646-ucs-2 label decodes little endian",
			contentType: "text/plain; charset=iso-10646-ucs-2",
			body:        encodeUTF16NoBOM("price € 5", false),
			wantContent: "price € 5",
		},
		{
			name:        "unicodefeff label decodes little endian",
			contentType: "text/plain; charset=unicodefeff",
			body:        encodeUTF16NoBOM("price € 5", false),
			wantContent: "price € 5",
		},
		{
			name:        "cp819 alias decodes windows-1252",
			contentType: "text/plain; charset=cp819",
			body:        "price \x80 5",
			wantContent: "price € 5",
		},
		{
			name:        "utf-16 trailing odd byte becomes replacement rune",
			contentType: "text/plain; charset=utf-16le",
			body:        encodeUTF16NoBOM("abc", false) + "\x41",
			wantContent: "abc\uFFFD",
		},
		{
			name:        "unsupported legacy charset left unchanged",
			contentType: "text/html; charset=shift_jis",
			body:        "<html><head><title>Plain</title></head><body><article><p>ascii body</p></article></body></html>",
			wantTitle:   "Plain",
			wantContent: "ascii body",
		},
		{
			name:        "us-ascii high bytes decode as windows-1252",
			contentType: "text/html; charset=us-ascii",
			body: "<html><head><title>Caf\xe9</title></head><body><article>" +
				"<p>na\xefve r\xe9sum\xe9 costs \x80 5</p></article></body></html>",
			wantTitle:   "Café",
			wantContent: "naïve résumé costs € 5",
		},
		{
			name:        "ascii alias high bytes decode as windows-1252",
			contentType: "text/plain; charset=ascii",
			body:        "Caf\xe9",
			wantContent: "Café",
		},
		{
			name:        "missing charset high bytes fall back to windows-1252",
			contentType: "text/html",
			body: "<html><head><title>Caf\xe9</title></head><body><article>" +
				"<p>ol\xe9</p></article></body></html>",
			wantTitle:   "Café",
			wantContent: "olé",
		},
		{
			name:        "missing charset plain text high bytes",
			contentType: "text/plain",
			body:        "Caf\xe9",
			wantContent: "Café",
		},
		{
			name:        "utf-8 bytes mislabeled as us-ascii stay utf-8",
			contentType: "text/html; charset=us-ascii",
			body:        "<html><head><title>Café</title></head><body><article><p>naïve</p></article></body></html>",
			wantTitle:   "Café",
			wantContent: "naïve",
		},
		{
			name:        "invalid utf-8 title replaced",
			contentType: "text/html; charset=utf-8",
			body:        "<html><head><title>Caf\xe9</title></head><body><article><p>ol\xe9</p></article></body></html>",
			wantTitle:   "Caf\uFFFD",
			wantContent: "ol\uFFFD",
		},
		{
			name:        "unknown legacy charset invalid bytes replaced",
			contentType: "text/html; charset=shift_jis",
			body:        "<html><head><title>Caf\xe9</title></head><body><article><p>ol\xe9</p></article></body></html>",
			wantTitle:   "Caf\uFFFD",
			wantContent: "ol\uFFFD",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			srv := servePage(t, tc.contentType, tc.body)
			p := native.New(native.Config{Client: srv.Client()})
			res, err := p.Extract(context.Background(), provider.ExtractQuery{URL: srv.URL, MaxChars: 200})
			if err != nil {
				t.Fatalf("Extract() error = %v", err)
			}
			if res.Title != tc.wantTitle {
				t.Fatalf("Title = %q, want %q", res.Title, tc.wantTitle)
			}
			if res.Content != tc.wantContent {
				t.Fatalf("Content = %q, want %q", res.Content, tc.wantContent)
			}
			if !utf8.ValidString(res.Title) || !utf8.ValidString(res.Content) {
				t.Fatalf("decoded text is not valid UTF-8: title=%q content=%q", res.Title, res.Content)
			}
		})
	}
}

func Test429DoesNotOpenBreaker(t *testing.T) {
	t.Parallel()
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		w.Header().Set("Content-Type", "text/html")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = io.WriteString(w, "<html><body>slow down</body></html>")
	}))
	defer srv.Close()

	p := native.New(native.Config{Client: srv.Client()})
	for i := range 6 {
		_, err := p.Extract(context.Background(), provider.ExtractQuery{URL: srv.URL, MaxChars: 100})
		var httpErr *provider.HTTPError
		if !errors.As(err, &httpErr) || httpErr.Status != http.StatusTooManyRequests {
			t.Fatalf("call %d error = %v, want HTTPError 429", i, err)
		}
		if got := p.CircuitState(); got != "closed" {
			t.Fatalf("CircuitState() after call %d = %q, want closed", i, got)
		}
	}
	if got := requests.Load(); got != 6 {
		t.Fatalf("server requests = %d, want 6", got)
	}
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
		const wantContent = "Hello\u200C\u200D world!\n\nEmoji 😀 café 日本語"
		if res.Content != wantContent {
			t.Fatalf("Content = %q, want %q", res.Content, wantContent)
		}
		for _, r := range []rune{'\u200B', '\uFEFF', '\u202E', '\u2066', '\x07'} {
			if strings.ContainsRune(res.Title, r) || strings.ContainsRune(res.Content, r) {
				t.Fatalf("invisible rune %U survived: title=%q content=%q", r, res.Title, res.Content)
			}
		}
		for _, r := range []rune{'\u200C', '\u200D'} {
			if !strings.ContainsRune(res.Content, r) {
				t.Fatalf("joiner rune %U was stripped: content=%q", r, res.Content)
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

func TestMetaCharsetPrescan(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name        string
		body        string
		wantTitle   string
		wantContent string
	}{
		{
			name: "comment containing meta is skipped",
			body: `<!-- <meta charset="utf-8"> --><meta charset="windows-1252">` +
				"<html><head><title>Caf\xe9</title></head><body><article><p>ol\xe9</p></article></body></html>",
			wantTitle:   "Café",
			wantContent: "olé",
		},
		{
			name: "meta past 1024 byte prescan limit is ignored",
			body: strings.Repeat(" ", 1100) + `<meta charset="utf-8">` +
				"<html><head><title>Caf\xe9</title></head><body><article><p>ol\xe9</p></article></body></html>",
			wantTitle:   "Café",
			wantContent: "olé",
		},
		{
			name: "invalid charset continues to later meta",
			body: `<meta charset="bogus"><meta charset="utf-8">` +
				"<html><head><title>Caf\xe9</title></head><body><article><p>ol\xe9</p></article></body></html>",
			wantTitle:   "Caf\uFFFD",
			wantContent: "ol\uFFFD",
		},
		{
			name: "content attribute without http-equiv pragma is ignored",
			body: `<meta content="text/html; charset=utf-8">` +
				"<html><head><title>Caf\xe9</title></head><body><article><p>ol\xe9</p></article></body></html>",
			wantTitle:   "Café",
			wantContent: "olé",
		},
		{
			name: "content attribute with http-equiv pragma is honored",
			body: `<meta content="text/html; charset=utf-8" http-equiv="Content-Type">` +
				"<html><head><title>Caf\xe9</title></head><body><article><p>ol\xe9</p></article></body></html>",
			wantTitle:   "Caf\uFFFD",
			wantContent: "ol\uFFFD",
		},
		{
			name: "utf-16 meta charset is treated as utf-8 per prescan",
			body: `<meta charset="utf-16">` +
				"<html><head><title>Caf\xe9</title></head><body><article><p>ol\xe9</p></article></body></html>",
			wantTitle:   "Caf\uFFFD",
			wantContent: "ol\uFFFD",
		},
		{
			name: "invalid tag boundary metadata is ignored",
			body: `<metadata charset="utf-8">` +
				"<html><head><title>Caf\xe9</title></head><body><article><p>ol\xe9</p></article></body></html>",
			wantTitle:   "Café",
			wantContent: "olé",
		},
		{
			name: "slash tag boundary meta is honored",
			body: `<meta/charset=utf-8>` +
				"<html><head><title>Caf\xe9</title></head><body><article><p>ol\xe9</p></article></body></html>",
			wantTitle:   "Caf\uFFFD",
			wantContent: "ol\uFFFD",
		},
		{
			name: "duplicate charset attribute ignores later value",
			body: `<meta charset="utf-8" charset="windows-1252">` +
				"<html><head><title>Caf\xe9</title></head><body><article><p>ol\xe9</p></article></body></html>",
			wantTitle:   "Caf\uFFFD",
			wantContent: "ol\uFFFD",
		},
		{
			name: "x-user-defined meta charset maps to windows-1252",
			body: `<meta charset="x-user-defined">` +
				"<html><head><title>Caf\xe9</title></head><body><article><p>price \x80</p></article></body></html>",
			wantTitle:   "Café",
			wantContent: "price €",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			srv := servePage(t, "text/html", tc.body)
			p := native.New(native.Config{Client: srv.Client()})
			res, err := p.Extract(context.Background(), provider.ExtractQuery{URL: srv.URL, MaxChars: 200})
			if err != nil {
				t.Fatalf("Extract() error = %v", err)
			}
			if res.Title != tc.wantTitle || res.Content != tc.wantContent {
				t.Fatalf("Extract() title=%q content=%q, want title=%q content=%q",
					res.Title, res.Content, tc.wantTitle, tc.wantContent)
			}
		})
	}
}

func TestContentTypeLastValidWins(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name        string
		headers     []string
		body        string
		wantContent string
		wantErr     string
	}{
		{
			name:        "duplicate headers use last",
			headers:     []string{"application/pdf", "text/html"},
			body:        "<html><body><p>last header</p></body></html>",
			wantContent: "last header",
		},
		{
			name:        "comma separated uses last valid",
			headers:     []string{"application/pdf, text/html"},
			body:        "<html><body><p>last value</p></body></html>",
			wantContent: "last value",
		},
		{
			name:    "last comma value unsupported",
			headers: []string{"text/html, application/pdf"},
			body:    "<html><body><p>unsupported</p></body></html>",
			wantErr: "unsupported content type",
		},
		{
			name:        "invalid trailing token keeps previous valid",
			headers:     []string{"text/html; charset=utf-8, not-a-media-type"},
			body:        "<html><body><p>kept</p></body></html>",
			wantContent: "kept",
		},
		{
			name:        "duplicate charset last header wins",
			headers:     []string{"text/plain; charset=us-ascii", "text/plain; charset=utf-8"},
			body:        "\x80",
			wantContent: "\uFFFD",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				header := make(http.Header)
				for _, value := range tc.headers {
					header.Add("Content-Type", value)
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     header,
					Body:       io.NopCloser(strings.NewReader(tc.body)),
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
		})
	}
}

func TestLooksLikeHTMLMimesniffPatternsAndHeaderLimit(t *testing.T) {
	t.Parallel()
	positive := []string{
		"<!DOCTYPE html><html><body><p>ok</p></body></html>",
		"<html><body><p>ok</p></body></html>",
		"<head><title>T</title></head><body><p>ok</p></body>",
		"<script>x()</script><body><p>ok</p></body>",
		"<iframe src=x></iframe><body><p>ok</p></body>",
		"<h1>ok</h1>",
		"<div>ok</div>",
		"<font>ok</font>",
		"<table><tr><td>ok</td></tr></table>",
		"<a href=x>ok</a>",
		"<style>.x{}</style><body><p>ok</p></body>",
		"<title>T</title><body><p>ok</p></body>",
		"<b>ok</b>",
		"<body><p>ok</p></body>",
		"<br><p>ok</p>",
		"<p>ok</p>",
		"<!-- c --><body><p>ok</p></body>",
		" \t\n<HTML><body><p>ok</p></body></HTML>",
		"<html lang=\"en\"><body><p>ok</p></body></html>",
		"<html/><body><p>ok</p></body>",
	}
	for _, body := range positive {
		t.Run("accept "+body[:min(len(body), 24)], func(t *testing.T) {
			t.Parallel()
			client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader(body)),
					Request:    req,
				}, nil
			})}
			p := native.New(native.Config{Client: client})
			if _, err := p.Extract(context.Background(), provider.ExtractQuery{URL: "https://example.com/page", MaxChars: 100}); err != nil {
				t.Fatalf("Extract(%q) error = %v, want html sniff success", body, err)
			}
		})
	}
	negative := []string{
		"<htmlX><body><p>ok</p></body></htmlX>",
		"<paragraph>ok</paragraph>",
		"<h10>ok</h10>",
		"<article>ok</article>",
		strings.Repeat(" ", 1445) + "<p>ok</p>",
	}
	for _, body := range negative {
		t.Run("reject "+body[:min(len(body), 24)], func(t *testing.T) {
			t.Parallel()
			client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader(body)),
					Request:    req,
				}, nil
			})}
			p := native.New(native.Config{Client: client})
			_, err := p.Extract(context.Background(), provider.ExtractQuery{URL: "https://example.com/page", MaxChars: 100})
			if err == nil || !strings.Contains(err.Error(), "unsupported content type") {
				t.Fatalf("Extract(%q) error = %v, want unsupported content type", body, err)
			}
		})
	}
	t.Run("within 1445 byte header limit", func(t *testing.T) {
		t.Parallel()
		body := strings.Repeat(" ", 1435) + "<p>ok</p>"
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
		if err != nil {
			t.Fatalf("Extract() error = %v", err)
		}
		if res.Content != "ok" {
			t.Fatalf("Content = %q, want ok", res.Content)
		}
	})
}

func TestTableAndDefinitionListSeparators(t *testing.T) {
	t.Parallel()
	body := `<html><body><table><caption>Cap</caption><tr><td>A</td><th>B</th></tr></table>` +
		`<dl><dt>Term</dt><dd>Def</dd></dl></body></html>`
	srv := servePage(t, "text/html; charset=utf-8", body)
	p := native.New(native.Config{Client: srv.Client()})
	res, err := p.Extract(context.Background(), provider.ExtractQuery{URL: srv.URL, MaxChars: 100})
	if err != nil {
		t.Fatalf("Extract() error = %v", err)
	}
	const want = "Cap\n\nA\n\nB\n\nTerm\n\nDef"
	if res.Content != want {
		t.Fatalf("Content = %q, want %q", res.Content, want)
	}
}

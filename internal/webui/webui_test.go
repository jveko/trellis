package webui_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/jveko/trellis/internal/webui"
)

func serveUI(t *testing.T, method, target string) *http.Response {
	t.Helper()
	handler := webui.Handler()
	req := httptest.NewRequest(method, target, nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec.Result()
}

func TestHandlerServesIndexAndAssets(t *testing.T) {
	t.Parallel()

	res := serveUI(t, http.MethodGet, "/")
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("GET / status = %d, want 200", res.StatusCode)
	}
	if got := res.Header.Get("Content-Type"); got != "text/html; charset=utf-8" {
		t.Errorf("GET / Content-Type = %q, want text/html", got)
	}
	if got := res.Header.Get("Content-Security-Policy"); !strings.Contains(got, "default-src 'self'") || !strings.Contains(got, "font-src 'self' data:") {
		t.Errorf("Content-Security-Policy = %q, want self-only policy with data fonts", got)
	}
	if got := res.Header.Get("Cache-Control"); got != "no-cache" {
		t.Errorf("GET / Cache-Control = %q, want no-cache", got)
	}
	body, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatalf("read index body: %v", err)
	}
	indexHTML := string(body)
	if !strings.Contains(indexHTML, `id="root"`) {
		t.Fatalf("index.html missing root mount: %.200s", indexHTML)
	}

	assetPattern := regexp.MustCompile(`/assets/[^"]+\.js`)
	assetPath := assetPattern.FindString(indexHTML)
	if assetPath == "" {
		t.Fatalf("index.html has no built JS asset: %.400s", indexHTML)
	}
	assetRes := serveUI(t, http.MethodGet, assetPath)
	defer func() { _ = assetRes.Body.Close() }()
	if assetRes.StatusCode != http.StatusOK {
		t.Fatalf("GET %s status = %d, want 200", assetPath, assetRes.StatusCode)
	}
	if got := assetRes.Header.Get("Content-Type"); got != "text/javascript; charset=utf-8" {
		t.Errorf("asset Content-Type = %q, want text/javascript", got)
	}
	if got := assetRes.Header.Get("Cache-Control"); got != "public, max-age=31536000, immutable" {
		t.Errorf("asset Cache-Control = %q, want immutable", got)
	}

	// Every asset referenced by index.html must be present in the embedded build.
	for _, ref := range regexp.MustCompile(`(?:src|href)="(/[^"]+)"`).FindAllStringSubmatch(indexHTML, -1) {
		if strings.HasPrefix(ref[1], "//") || ref[1] == "/favicon.svg" {
			continue
		}
		asset := serveUI(t, http.MethodGet, ref[1])
		_ = asset.Body.Close()
		if asset.StatusCode != http.StatusOK {
			t.Errorf("referenced asset %s status = %d, want 200", ref[1], asset.StatusCode)
		}
	}
}

func TestHandlerFaviconAndMissing(t *testing.T) {
	t.Parallel()

	res := serveUI(t, http.MethodGet, "/favicon.svg")
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("GET /favicon.svg status = %d, want 200", res.StatusCode)
	}
	if got := res.Header.Get("Content-Type"); got != "image/svg+xml" {
		t.Errorf("favicon Content-Type = %q, want image/svg+xml", got)
	}

	missing := serveUI(t, http.MethodGet, "/assets/does-not-exist.js")
	defer func() { _ = missing.Body.Close() }()
	if missing.StatusCode != http.StatusNotFound {
		t.Fatalf("GET missing asset status = %d, want 404", missing.StatusCode)
	}

	traversal := serveUI(t, http.MethodGet, "/assets/../go.mod")
	defer func() { _ = traversal.Body.Close() }()
	if traversal.StatusCode != http.StatusNotFound {
		t.Fatalf("GET traversal status = %d, want 404", traversal.StatusCode)
	}
}

func TestHandlerRejectsWritesAndHandlesHead(t *testing.T) {
	t.Parallel()

	post := serveUI(t, http.MethodPost, "/")
	defer func() { _ = post.Body.Close() }()
	if post.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("POST / status = %d, want 405", post.StatusCode)
	}
	if got := post.Header.Get("Allow"); got != "GET, HEAD" {
		t.Errorf("Allow = %q, want GET, HEAD", got)
	}

	head := serveUI(t, http.MethodHead, "/")
	defer func() { _ = head.Body.Close() }()
	if head.StatusCode != http.StatusOK {
		t.Fatalf("HEAD / status = %d, want 200", head.StatusCode)
	}
	body, err := io.ReadAll(head.Body)
	if err != nil {
		t.Fatalf("read HEAD body: %v", err)
	}
	if len(body) != 0 {
		t.Errorf("HEAD body length = %d, want 0", len(body))
	}
}

func TestIsUIPath(t *testing.T) {
	t.Parallel()

	uiPaths := []string{"/", "/assets/index.js", "/favicon.svg", "/site.webmanifest", "/robots.txt"}
	for _, p := range uiPaths {
		if !webui.IsUIPath(p) {
			t.Errorf("IsUIPath(%q) = false, want true", p)
		}
	}
	apiPaths := []string{"/v1/health", "/v1/search", "/mcp", "/mcpx", "/assetsx", "/unknown"}
	for _, p := range apiPaths {
		if webui.IsUIPath(p) {
			t.Errorf("IsUIPath(%q) = true, want false", p)
		}
	}
}

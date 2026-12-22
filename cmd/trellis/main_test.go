package main

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestRunHealthcheckSucceedsWithoutConfig(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("healthcheck method = %s, want GET", r.Method)
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	t.Setenv("TRELLIS_LOG_LEVEL", "not-a-level")
	t.Setenv("TRELLIS_HEALTHCHECK_URL", "")

	if err := run([]string{"healthcheck", "-url", srv.URL}); err != nil {
		t.Fatalf("run(healthcheck) error = %v, want nil", err)
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("healthcheck requests = %d, want 1", got)
	}
}

func TestRunHealthcheckRejectsNon200Status(t *testing.T) {
	for _, status := range []int{http.StatusNoContent, http.StatusServiceUnavailable} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(status)
			}))
			defer srv.Close()

			t.Setenv("TRELLIS_HEALTHCHECK_URL", "")

			err := run([]string{"healthcheck", "-url", srv.URL})
			if err == nil {
				t.Fatalf("run(healthcheck) error = nil for status %d, want error", status)
			}
			if !strings.Contains(err.Error(), "healthcheck") {
				t.Fatalf("run(healthcheck) error = %q, want healthcheck prefix", err)
			}
			if !strings.Contains(err.Error(), strconv.Itoa(status)) {
				t.Fatalf("run(healthcheck) error = %q, want status %d", err, status)
			}
		})
	}
}

func TestRunHealthcheckTimeout(t *testing.T) {
	hit := make(chan struct{})
	var once sync.Once
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		once.Do(func() { close(hit) })
		select {
		case <-r.Context().Done():
		case <-time.After(2 * time.Second):
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer srv.Close()

	t.Setenv("TRELLIS_HEALTHCHECK_URL", "")

	err := run([]string{"healthcheck", "-url", srv.URL, "-timeout", "20ms"})
	if err == nil {
		t.Fatal("run(healthcheck) error = nil, want timeout error")
	}
	if !strings.Contains(err.Error(), "healthcheck") {
		t.Fatalf("run(healthcheck) error = %q, want healthcheck prefix", err)
	}
	select {
	case <-hit:
	case <-time.After(time.Second):
		t.Fatal("healthcheck request never reached test server")
	}
}

func TestRunHealthcheckEnvURLAndFlagOverride(t *testing.T) {
	goodHits := make(chan struct{}, 1)
	good := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case goodHits <- struct{}{}:
		default:
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer good.Close()

	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer bad.Close()

	t.Run("env provides default URL", func(t *testing.T) {
		t.Setenv("TRELLIS_HEALTHCHECK_URL", good.URL)
		if err := run([]string{"healthcheck"}); err != nil {
			t.Fatalf("run(healthcheck) error = %v, want nil", err)
		}
		select {
		case <-goodHits:
		default:
			t.Fatal("healthcheck did not call URL from TRELLIS_HEALTHCHECK_URL")
		}
	})

	t.Run("-url flag overrides failing env URL", func(t *testing.T) {
		t.Setenv("TRELLIS_HEALTHCHECK_URL", bad.URL)
		if err := run([]string{"healthcheck", "-url", good.URL}); err != nil {
			t.Fatalf("run(healthcheck -url) error = %v, want nil", err)
		}
		select {
		case <-goodHits:
		default:
			t.Fatal("healthcheck did not call -url target")
		}
	})
}

func TestVersionInfo(t *testing.T) {
	oldVersion, oldCommit, oldBuildDate := version, commit, buildDate
	t.Cleanup(func() {
		version, commit, buildDate = oldVersion, oldCommit, oldBuildDate
	})

	tests := []struct {
		name      string
		version   string
		commit    string
		buildDate string
		want      string
	}{
		{
			name:      "all values",
			version:   "v1.2.3",
			commit:    "abc1234",
			buildDate: "2026-12-21",
			want:      "trellis v1.2.3 (commit abc1234, built 2026-12-21)",
		},
		{
			name:    "missing commit and build date",
			version: "dev",
			want:    "trellis dev (commit unknown, built unknown)",
		},
		{
			name:      "missing commit",
			version:   "dev",
			buildDate: "2026-12-21",
			want:      "trellis dev (commit unknown, built 2026-12-21)",
		},
		{
			name:    "missing build date",
			version: "dev",
			commit:  "abc1234",
			want:    "trellis dev (commit abc1234, built unknown)",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			version, commit, buildDate = tc.version, tc.commit, tc.buildDate
			if got := versionInfo(); got != tc.want {
				t.Fatalf("versionInfo() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestRunVersionPrintsVersionInfo(t *testing.T) {
	oldVersion, oldCommit, oldBuildDate := version, commit, buildDate
	t.Cleanup(func() {
		version, commit, buildDate = oldVersion, oldCommit, oldBuildDate
	})
	version, commit, buildDate = "v9.9.9", "deadbeef", "2026-12-21"

	out, err := captureStdout(t, func() error { return run([]string{"version"}) })
	if err != nil {
		t.Fatalf("run(version) error = %v, want nil", err)
	}
	want := "trellis v9.9.9 (commit deadbeef, built 2026-12-21)\n"
	if out != want {
		t.Fatalf("run(version) output = %q, want %q", out, want)
	}
}

func TestUsageMentionsHealthcheck(t *testing.T) {
	var buf bytes.Buffer
	usage(&buf)
	for _, want := range []string{"healthcheck", "trellis errors"} {
		if !strings.Contains(buf.String(), want) {
			t.Fatalf("usage output = %q, want %q documented", buf.String(), want)
		}
	}
}

func TestSecurityHeaders(t *testing.T) {
	const (
		wantContentTypeOptions = "nosniff"
		wantReferrerPolicy     = "no-referrer"
		wantFrameOptions       = "DENY"
	)
	securityHeaderValues := []struct {
		key  string
		want string
	}{
		{"X-Content-Type-Options", wantContentTypeOptions},
		{"Referrer-Policy", wantReferrerPolicy},
		{"X-Frame-Options", wantFrameOptions},
	}

	tests := []struct {
		name        string
		path        string
		wantNoStore bool
	}{
		{name: "root", path: "/"},
		{name: "healthz", path: "/healthz"},
		{name: "live", path: "/live"},
		{name: "v1 without slash", path: "/v1"},
		{name: "v1 endpoint", path: "/v1/search", wantNoStore: true},
		{name: "v1 nested", path: "/v1/tools/call", wantNoStore: true},
		{name: "mcp exact", path: "/mcp", wantNoStore: true},
		{name: "mcp trailing slash", path: "/mcp/", wantNoStore: true},
		{name: "mcp nested", path: "/mcp/messages", wantNoStore: true},
		{name: "mcp lookalike", path: "/mcpx"},
		{name: "v1 lookalike", path: "/v1x/search"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var called bool
			next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				called = true
				w.WriteHeader(http.StatusCreated)
				_, _ = io.WriteString(w, "ok")
			})

			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, tc.path, nil)
			securityHeaders(next).ServeHTTP(rec, req)

			if !called {
				t.Fatal("securityHeaders did not call next handler")
			}
			res := rec.Result()
			defer func() { _ = res.Body.Close() }()
			if res.StatusCode != http.StatusCreated {
				t.Fatalf("status = %d, want %d", res.StatusCode, http.StatusCreated)
			}
			body, err := io.ReadAll(res.Body)
			if err != nil {
				t.Fatalf("read response body error = %v", err)
			}
			if string(body) != "ok" {
				t.Fatalf("body = %q, want %q", body, "ok")
			}

			for _, h := range securityHeaderValues {
				got := res.Header.Values(h.key)
				if len(got) != 1 || got[0] != h.want {
					t.Fatalf("%s = %#v, want [%q]", h.key, got, h.want)
				}
			}
			gotCacheControl := res.Header.Values("Cache-Control")
			if tc.wantNoStore {
				if len(gotCacheControl) != 1 || gotCacheControl[0] != "no-store" {
					t.Fatalf("Cache-Control = %#v, want [no-store]", gotCacheControl)
				}
			} else if len(gotCacheControl) != 0 {
				t.Fatalf("Cache-Control = %#v, want no header", gotCacheControl)
			}
		})
	}
}

func captureStdout(t *testing.T, fn func() error) (string, error) {
	t.Helper()
	old := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe() error = %v", err)
	}
	os.Stdout = w
	defer func() { os.Stdout = old }()
	defer func() { _ = r.Close() }()

	runErr := fn()
	if err := w.Close(); err != nil {
		t.Fatalf("close stdout pipe error = %v", err)
	}
	out, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("read stdout pipe error = %v", err)
	}
	return string(out), runErr
}

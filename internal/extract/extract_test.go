package extract_test

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/jveko/trellis/internal/extract"
	"github.com/jveko/trellis/internal/health"
	"github.com/jveko/trellis/internal/provider"
	"github.com/jveko/trellis/internal/provider/native"
	"github.com/jveko/trellis/internal/reqid"
)

const goodExtractContent = "Default extracted page content that comfortably exceeds the quality checks and minimum length."

const antiBotExtractContent = "Checking your browser before accessing the site. Cloudflare Ray ID: 1234567890abcdef and more filler text."

type stubExtractProvider struct {
	name string
	fn   func(context.Context, provider.ExtractQuery) (provider.ExtractResult, error)

	mu      sync.Mutex
	queries []provider.ExtractQuery
}

func (s *stubExtractProvider) Name() string { return s.name }

type statusAwareStubExtractProvider struct {
	stubExtractProvider
}

func (s *statusAwareStubExtractProvider) ReportsTargetStatus() bool { return true }

func (s *stubExtractProvider) Extract(ctx context.Context, q provider.ExtractQuery) (provider.ExtractResult, error) {
	s.mu.Lock()
	s.queries = append(s.queries, q)
	s.mu.Unlock()
	if s.fn != nil {
		return s.fn(ctx, q)
	}
	return provider.ExtractResult{URL: q.URL, Content: goodExtractContent}, nil
}

func (s *stubExtractProvider) Queries() []provider.ExtractQuery {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]provider.ExtractQuery(nil), s.queries...)
}

func (s *stubExtractProvider) CallCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.queries)
}

type stubMapProvider struct {
	name  string
	mapFn func(context.Context, provider.MapQuery) ([]provider.MapResult, error)

	mu      sync.Mutex
	queries []provider.MapQuery
}

func (s *stubMapProvider) Name() string { return s.name }

func (s *stubMapProvider) Extract(_ context.Context, q provider.ExtractQuery) (provider.ExtractResult, error) {
	return provider.ExtractResult{URL: q.URL, Content: goodExtractContent}, nil
}

func (s *stubMapProvider) Map(ctx context.Context, q provider.MapQuery) ([]provider.MapResult, error) {
	s.mu.Lock()
	s.queries = append(s.queries, q)
	s.mu.Unlock()
	if s.mapFn != nil {
		return s.mapFn(ctx, q)
	}
	return []provider.MapResult{{URL: q.URL + "/mapped"}}, nil
}

func (s *stubMapProvider) Queries() []provider.MapQuery {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]provider.MapQuery(nil), s.queries...)
}

// cancelOnJoinContext reports no error to the first caller, starts cancelling
// on the second Err call while still returning nil for that call, and reports
// context.Canceled afterward. It exercises the race where a derived chain
// context cancels between a caller-context check and the next loop check.
type cancelOnJoinContext struct {
	done          chan struct{}
	propagationOK chan struct{}
	propagateOnce sync.Once
	mu            sync.Mutex
	errCalls      int
}

func newCancelOnJoinContext() *cancelOnJoinContext {
	return &cancelOnJoinContext{
		done:          make(chan struct{}),
		propagationOK: make(chan struct{}),
	}
}

func (c *cancelOnJoinContext) Deadline() (time.Time, bool) { return time.Time{}, false }
func (c *cancelOnJoinContext) Done() <-chan struct{}       { return c.done }
func (c *cancelOnJoinContext) Value(any) any               { return nil }

func (c *cancelOnJoinContext) Err() error {
	c.mu.Lock()
	c.errCalls++
	call := c.errCalls
	c.mu.Unlock()
	switch call {
	case 1:
		return nil
	case 2:
		close(c.done)
		select {
		case <-c.propagationOK:
		case <-time.After(2 * time.Second):
		}
		time.Sleep(10 * time.Millisecond)
		return nil
	case 3:
		c.propagateOnce.Do(func() { close(c.propagationOK) })
	}
	return context.Canceled
}

// recordExtractSingleflightJoins installs a hook that signals after each caller
// has actually joined the aggregator's singleflight group. Waiting on that
// signal is deterministic; stack inspection could count callers that entered
// extractOne before they had joined the group.
func recordExtractSingleflightJoins(t *testing.T, agg *extract.Aggregator) <-chan struct{} {
	t.Helper()
	joined := make(chan struct{}, 16)
	restore := extract.SetSingleflightJoinHookForTest(agg, func() {
		select {
		case joined <- struct{}{}:
		default:
		}
	})
	t.Cleanup(restore)
	return joined
}

func waitForExtractSingleflightJoins(t *testing.T, joined <-chan struct{}, want int) {
	t.Helper()
	deadline := time.After(2 * time.Second)
	for i := range want {
		select {
		case <-joined:
		case <-deadline:
			t.Fatalf("timed out waiting for %d singleflight joins, saw %d", want, i)
		}
	}
}

func TestExtractValidation(t *testing.T) {
	t.Parallel()

	t.Run("no URLs", func(t *testing.T) {
		t.Parallel()
		var calls atomic.Int32
		agg := extract.NewAggregator([]provider.ExtractProvider{
			&stubExtractProvider{name: "stub", fn: func(context.Context, provider.ExtractQuery) (provider.ExtractResult, error) {
				calls.Add(1)
				return provider.ExtractResult{Content: goodExtractContent}, nil
			}},
		}, time.Second, 0, 16)
		for _, urls := range [][]string{nil, {}, {"", "   "}} {
			resp, err := agg.Extract(context.Background(), extract.Request{URLs: urls})
			if resp != nil {
				t.Fatalf("URLs=%v response = %+v, want nil", urls, resp)
			}
			var inv *extract.InvalidRequestError
			if !errors.As(err, &inv) {
				t.Fatalf("URLs=%v error = %v, want *InvalidRequestError", urls, err)
			}
			if !strings.Contains(inv.Message, "at least one url") {
				t.Fatalf("URLs=%v message = %q, want at least one url", urls, inv.Message)
			}
		}
		if calls.Load() != 0 {
			t.Fatalf("provider calls = %d, want 0", calls.Load())
		}
	})

	t.Run("invalid URLs", func(t *testing.T) {
		t.Parallel()
		badURLs := []string{
			"not-a-url",
			"ftp://example.com/file",
			"https:///nohost",
			"https://user:pass@example.com/",
		}
		for _, raw := range badURLs {
			t.Run(raw, func(t *testing.T) {
				t.Parallel()
				var calls atomic.Int32
				agg := extract.NewAggregator([]provider.ExtractProvider{
					&stubExtractProvider{name: "stub", fn: func(context.Context, provider.ExtractQuery) (provider.ExtractResult, error) {
						calls.Add(1)
						return provider.ExtractResult{Content: goodExtractContent}, nil
					}},
				}, time.Second, 0, 16)
				resp, err := agg.Extract(context.Background(), extract.Request{URLs: []string{raw}})
				if resp != nil {
					t.Fatalf("response = %+v, want nil", resp)
				}
				var inv *extract.InvalidRequestError
				if !errors.As(err, &inv) {
					t.Fatalf("error = %v, want *InvalidRequestError", err)
				}
				if !strings.Contains(inv.Message, "invalid url") {
					t.Fatalf("message = %q, want invalid url", inv.Message)
				}
				if calls.Load() != 0 {
					t.Fatalf("provider calls = %d, want 0", calls.Load())
				}
			})
		}
	})

	t.Run("too many URLs", func(t *testing.T) {
		t.Parallel()
		urls := make([]string, extract.MaxURLs+1)
		for i := range urls {
			urls[i] = fmt.Sprintf("https://example.com/%d", i)
		}
		var calls atomic.Int32
		agg := extract.NewAggregator([]provider.ExtractProvider{
			&stubExtractProvider{name: "stub", fn: func(context.Context, provider.ExtractQuery) (provider.ExtractResult, error) {
				calls.Add(1)
				return provider.ExtractResult{Content: goodExtractContent}, nil
			}},
		}, time.Second, 0, 16)
		resp, err := agg.Extract(context.Background(), extract.Request{URLs: urls})
		if resp != nil {
			t.Fatalf("response = %+v, want nil", resp)
		}
		var inv *extract.InvalidRequestError
		if !errors.As(err, &inv) {
			t.Fatalf("error = %v, want *InvalidRequestError", err)
		}
		if !strings.Contains(inv.Message, "too many urls: maximum is 20") {
			t.Fatalf("message = %q, want too many urls message", inv.Message)
		}
		if calls.Load() != 0 {
			t.Fatalf("provider calls = %d, want 0", calls.Load())
		}
	})

	t.Run("duplicates are deduped before max URLs is enforced", func(t *testing.T) {
		t.Parallel()
		urls := make([]string, 0, extract.MaxURLs+1)
		for i := range extract.MaxURLs {
			urls = append(urls, fmt.Sprintf("https://example.com/%d", i))
		}
		urls = append(urls, "https://EXAMPLE.COM/0#duplicate")
		stub := &stubExtractProvider{name: "stub", fn: func(_ context.Context, q provider.ExtractQuery) (provider.ExtractResult, error) {
			return provider.ExtractResult{URL: q.URL, Content: goodExtractContent}, nil
		}}
		agg := extract.NewAggregator([]provider.ExtractProvider{stub}, time.Second, 0, 32)
		resp, err := agg.Extract(context.Background(), extract.Request{URLs: urls})
		if err != nil {
			t.Fatalf("Extract() error = %v", err)
		}
		if len(resp.Results) != extract.MaxURLs || len(resp.Errors) != 0 {
			t.Fatalf("results=%d errors=%d, want %d results after dedupe", len(resp.Results), len(resp.Errors), extract.MaxURLs)
		}
	})

	t.Run("exactly max URLs allowed", func(t *testing.T) {
		t.Parallel()
		urls := make([]string, extract.MaxURLs)
		for i := range urls {
			urls[i] = fmt.Sprintf("https://example.com/%d", i)
		}
		agg := extract.NewAggregator([]provider.ExtractProvider{
			&stubExtractProvider{name: "stub", fn: func(_ context.Context, q provider.ExtractQuery) (provider.ExtractResult, error) {
				return provider.ExtractResult{URL: q.URL, Content: goodExtractContent}, nil
			}},
		}, time.Second, 0, 32)
		resp, err := agg.Extract(context.Background(), extract.Request{URLs: urls})
		if err != nil {
			t.Fatalf("Extract() error = %v", err)
		}
		if len(resp.Results) != extract.MaxURLs || len(resp.Errors) != 0 {
			t.Fatalf("results=%d errors=%d, want %d results", len(resp.Results), len(resp.Errors), extract.MaxURLs)
		}
	})

	t.Run("dedupe URLs preserves order", func(t *testing.T) {
		t.Parallel()
		stub := &stubExtractProvider{name: "stub", fn: func(_ context.Context, q provider.ExtractQuery) (provider.ExtractResult, error) {
			return provider.ExtractResult{URL: q.URL, Content: "content:" + goodExtractContent}, nil
		}}
		agg := extract.NewAggregator([]provider.ExtractProvider{stub}, time.Second, 0, 16)
		resp, err := agg.Extract(context.Background(), extract.Request{URLs: []string{
			" https://a.test/one ",
			"https://b.test/two",
			"https://a.test/one#frag",
			"https://c.test/three/",
			"https://b.test/two",
		}})
		if err != nil {
			t.Fatalf("Extract() error = %v", err)
		}
		wantURLs := []string{
			"https://a.test/one",
			"https://b.test/two",
			"https://c.test/three/",
		}
		if len(resp.Results) != len(wantURLs) || len(resp.Errors) != 0 {
			t.Fatalf("results=%d errors=%d, want %d results", len(resp.Results), len(resp.Errors), len(wantURLs))
		}
		for i, want := range wantURLs {
			got := resp.Results[i]
			if got.URL != want || got.Provider != "stub" || got.Content != "content:"+goodExtractContent {
				t.Fatalf("results[%d] = %+v, want URL %q", i, got, want)
			}
		}
		queries := stub.Queries()
		if len(queries) != len(wantURLs) {
			t.Fatalf("provider queries = %d, want %d", len(queries), len(wantURLs))
		}
		seen := map[string]int{}
		for _, q := range queries {
			seen[q.URL]++
		}
		for _, want := range wantURLs {
			if seen[want] != 1 {
				t.Fatalf("provider saw %q %d times, want 1", want, seen[want])
			}
		}
	})

	t.Run("unknown provider singular and filter", func(t *testing.T) {
		t.Parallel()
		for _, req := range []extract.Request{
			{URLs: []string{"https://example.com/page"}, Provider: " NoPe "},
			{URLs: []string{"https://example.com/page"}, Providers: []string{" NoPe "}},
		} {
			var calls atomic.Int32
			agg := extract.NewAggregator([]provider.ExtractProvider{
				&stubExtractProvider{name: "alpha", fn: func(context.Context, provider.ExtractQuery) (provider.ExtractResult, error) {
					calls.Add(1)
					return provider.ExtractResult{Content: goodExtractContent}, nil
				}},
			}, time.Second, 0, 16)
			resp, err := agg.Extract(context.Background(), req)
			if resp != nil {
				t.Fatalf("response = %+v, want nil", resp)
			}
			var unknown *extract.UnknownProviderError
			if !errors.As(err, &unknown) {
				t.Fatalf("error = %v, want *UnknownProviderError", err)
			}
			if unknown.Name != "nope" {
				t.Fatalf("UnknownProviderError.Name = %q, want nope", unknown.Name)
			}
			if !strings.Contains(err.Error(), `unknown extract provider "nope"`) {
				t.Fatalf("error = %v, want unknown provider message", err)
			}
			if calls.Load() != 0 {
				t.Fatalf("provider calls = %d, want 0", calls.Load())
			}
		}
	})

	t.Run("no providers", func(t *testing.T) {
		t.Parallel()
		for _, provs := range [][]provider.ExtractProvider{nil, {nil}} {
			agg := extract.NewAggregator(provs, time.Second, 0, 16)
			resp, err := agg.Extract(context.Background(), extract.Request{URLs: []string{"https://example.com/page"}})
			if resp != nil {
				t.Fatalf("response = %+v, want nil", resp)
			}
			if !errors.Is(err, extract.ErrNoProviders) {
				t.Fatalf("error = %v, want ErrNoProviders", err)
			}
		}
	})

	t.Run("singular provider overrides filter and filters are case-insensitive", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			name       string
			provider   string
			providers  []string
			wantCalled string
		}{
			{name: "singular overrides plural", provider: " ALPHA ", providers: []string{"beta"}, wantCalled: "alpha"},
			{name: "auto singular uses plural filter", provider: "AUTO", providers: []string{" BETA "}, wantCalled: "beta"},
			{name: "empty singular uses plural filter", provider: "", providers: []string{"BeTa"}, wantCalled: "beta"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				var alphaCalls, betaCalls atomic.Int32
				alpha := &stubExtractProvider{name: "alpha", fn: func(context.Context, provider.ExtractQuery) (provider.ExtractResult, error) {
					alphaCalls.Add(1)
					return provider.ExtractResult{Content: goodExtractContent}, nil
				}}
				beta := &stubExtractProvider{name: "beta", fn: func(context.Context, provider.ExtractQuery) (provider.ExtractResult, error) {
					betaCalls.Add(1)
					return provider.ExtractResult{Content: goodExtractContent}, nil
				}}
				agg := extract.NewAggregator([]provider.ExtractProvider{alpha, beta}, time.Second, 0, 16)
				req := extract.Request{
					URLs:      []string{"https://example.com/page"},
					Provider:  tc.provider,
					Providers: provider.StringList(tc.providers),
				}
				resp, err := agg.Extract(context.Background(), req)
				if err != nil {
					t.Fatalf("Extract() error = %v", err)
				}
				if len(resp.Results) != 1 || resp.Results[0].Provider != tc.wantCalled {
					t.Fatalf("results = %+v, want provider %q", resp.Results, tc.wantCalled)
				}
				switch tc.wantCalled {
				case "alpha":
					if alphaCalls.Load() != 1 || betaCalls.Load() != 0 {
						t.Fatalf("calls alpha=%d beta=%d, want alpha=1 beta=0", alphaCalls.Load(), betaCalls.Load())
					}
				case "beta":
					if alphaCalls.Load() != 0 || betaCalls.Load() != 1 {
						t.Fatalf("calls alpha=%d beta=%d, want alpha=0 beta=1", alphaCalls.Load(), betaCalls.Load())
					}
				}
			})
		}
	})
}

func TestExtractSettingsDefaultsAndClamp(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name        string
		req         extract.Request
		wantMax     int
		wantFormats []string
		wantMain    bool
		wantFresh   bool
	}{
		{
			name:        "defaults",
			req:         extract.Request{URLs: []string{"https://example.com/page"}},
			wantMax:     extract.DefaultMaxChars,
			wantFormats: []string{"markdown"},
			wantMain:    true,
		},
		{
			name:        "negative max defaults",
			req:         extract.Request{URLs: []string{"https://example.com/page"}, MaxChars: -10},
			wantMax:     extract.DefaultMaxChars,
			wantFormats: []string{"markdown"},
			wantMain:    true,
		},
		{
			name:        "explicit max",
			req:         extract.Request{URLs: []string{"https://example.com/page"}, MaxChars: 50},
			wantMax:     50,
			wantFormats: []string{"markdown"},
			wantMain:    true,
		},
		{
			name:        "max clamped to limit",
			req:         extract.Request{URLs: []string{"https://example.com/page"}, MaxChars: 300000},
			wantMax:     extract.MaxCharsLimit,
			wantFormats: []string{"markdown"},
			wantMain:    true,
		},
		{
			name:        "max at limit",
			req:         extract.Request{URLs: []string{"https://example.com/page"}, MaxChars: extract.MaxCharsLimit},
			wantMax:     extract.MaxCharsLimit,
			wantFormats: []string{"markdown"},
			wantMain:    true,
		},
		{
			name:        "custom formats trimmed",
			req:         extract.Request{URLs: []string{"https://example.com/page"}, Formats: provider.StringList{" html ", "", "text"}},
			wantMax:     extract.DefaultMaxChars,
			wantFormats: []string{"html", "text"},
			wantMain:    true,
		},
		{
			name:        "blank formats default",
			req:         extract.Request{URLs: []string{"https://example.com/page"}, Formats: provider.StringList{" ", ""}},
			wantMax:     extract.DefaultMaxChars,
			wantFormats: []string{"markdown"},
			wantMain:    true,
		},
		{
			name: "only main content false",
			req: extract.Request{
				URLs:            []string{"https://example.com/page"},
				OnlyMainContent: new(false),
			},
			wantMax:     extract.DefaultMaxChars,
			wantFormats: []string{"markdown"},
			wantMain:    false,
		},
		{
			name: "only main content true explicit",
			req: extract.Request{
				URLs:            []string{"https://example.com/page"},
				OnlyMainContent: new(true),
			},
			wantMax:     extract.DefaultMaxChars,
			wantFormats: []string{"markdown"},
			wantMain:    true,
		},
		{
			name:        "force fresh propagated",
			req:         extract.Request{URLs: []string{"https://example.com/page"}, ForceFresh: true},
			wantMax:     extract.DefaultMaxChars,
			wantFormats: []string{"markdown"},
			wantMain:    true,
			wantFresh:   true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			stub := &stubExtractProvider{name: "stub"}
			agg := extract.NewAggregator([]provider.ExtractProvider{stub}, time.Second, 0, 16)
			if _, err := agg.Extract(context.Background(), tc.req); err != nil {
				t.Fatalf("Extract() error = %v", err)
			}
			queries := stub.Queries()
			if len(queries) != 1 {
				t.Fatalf("provider queries = %d, want 1", len(queries))
			}
			q := queries[0]
			if q.URL != "https://example.com/page" {
				t.Fatalf("query URL = %q", q.URL)
			}
			if q.MaxChars != tc.wantMax {
				t.Fatalf("query MaxChars = %d, want %d", q.MaxChars, tc.wantMax)
			}
			if len(q.Formats) != len(tc.wantFormats) {
				t.Fatalf("query Formats = %v, want %v", q.Formats, tc.wantFormats)
			}
			for i := range tc.wantFormats {
				if q.Formats[i] != tc.wantFormats[i] {
					t.Fatalf("query Formats = %v, want %v", q.Formats, tc.wantFormats)
				}
			}
			if q.OnlyMainContent != tc.wantMain {
				t.Fatalf("query OnlyMainContent = %v, want %v", q.OnlyMainContent, tc.wantMain)
			}
			if q.ForceFresh != tc.wantFresh {
				t.Fatalf("query ForceFresh = %v, want %v", q.ForceFresh, tc.wantFresh)
			}
		})
	}
}

func TestExtractProviderFallbackAndQualityGate(t *testing.T) {
	t.Parallel()

	t.Run("sequential fallback rejects errors and low quality", func(t *testing.T) {
		t.Parallel()
		var (
			mu    sync.Mutex
			order []string
		)
		newProv := func(name string, fn func(context.Context, provider.ExtractQuery) (provider.ExtractResult, error)) provider.ExtractProvider {
			return &stubExtractProvider{name: name, fn: func(ctx context.Context, q provider.ExtractQuery) (provider.ExtractResult, error) {
				mu.Lock()
				order = append(order, name)
				mu.Unlock()
				return fn(ctx, q)
			}}
		}
		goodContent := "Good Title Line\n" + strings.Repeat("Detailed body content for the extracted article. ", 3)
		agg := extract.NewAggregator([]provider.ExtractProvider{
			newProv("first", func(context.Context, provider.ExtractQuery) (provider.ExtractResult, error) {
				return provider.ExtractResult{}, errors.New("first failed\nline")
			}),
			newProv("second", func(context.Context, provider.ExtractQuery) (provider.ExtractResult, error) {
				return provider.ExtractResult{Content: antiBotExtractContent}, nil
			}),
			newProv("third", func(context.Context, provider.ExtractQuery) (provider.ExtractResult, error) {
				return provider.ExtractResult{Content: "too short content"}, nil
			}),
			newProv("fourth", func(context.Context, provider.ExtractQuery) (provider.ExtractResult, error) {
				return provider.ExtractResult{Content: "   "}, nil
			}),
			newProv("fifth", func(context.Context, provider.ExtractQuery) (provider.ExtractResult, error) {
				return provider.ExtractResult{
					Content:     goodContent,
					Description: "Page description",
					Language:    "en",
				}, nil
			}),
		}, time.Second, 0, 16)

		resp, err := agg.Extract(context.Background(), extract.Request{
			URLs: []string{"https://example.com/page"},
		})
		if err != nil {
			t.Fatalf("Extract() error = %v", err)
		}
		if len(resp.Errors) != 0 {
			t.Fatalf("Errors = %+v, want none", resp.Errors)
		}
		if len(resp.Results) != 1 {
			t.Fatalf("len(results) = %d, want 1", len(resp.Results))
		}
		got := resp.Results[0]
		if got.Provider != "fifth" || got.URL != "https://example.com/page" ||
			got.Title != "Good Title Line" || got.Description != "Page description" ||
			got.Language != "en" || got.Content != goodContent || got.Truncated {
			t.Fatalf("result = %+v", got)
		}
		mu.Lock()
		gotOrder := append([]string(nil), order...)
		mu.Unlock()
		wantOrder := []string{"first", "second", "third", "fourth", "fifth"}
		if fmt.Sprint(gotOrder) != fmt.Sprint(wantOrder) {
			t.Fatalf("provider order = %v, want %v", gotOrder, wantOrder)
		}
	})

	t.Run("stops at first success", func(t *testing.T) {
		t.Parallel()
		var secondCalls atomic.Int32
		first := &stubExtractProvider{name: "first"}
		second := &stubExtractProvider{name: "second", fn: func(context.Context, provider.ExtractQuery) (provider.ExtractResult, error) {
			secondCalls.Add(1)
			return provider.ExtractResult{Content: goodExtractContent}, nil
		}}
		agg := extract.NewAggregator([]provider.ExtractProvider{first, second}, time.Second, 0, 16)
		resp, err := agg.Extract(context.Background(), extract.Request{URLs: []string{"https://example.com/page"}})
		if err != nil {
			t.Fatalf("Extract() error = %v", err)
		}
		if len(resp.Results) != 1 || resp.Results[0].Provider != "first" {
			t.Fatalf("results = %+v, want first provider", resp.Results)
		}
		if secondCalls.Load() != 0 {
			t.Fatalf("second provider calls = %d, want 0", secondCalls.Load())
		}
	})

	t.Run("all low quality reports low quality errors", func(t *testing.T) {
		t.Parallel()
		agg := extract.NewAggregator([]provider.ExtractProvider{
			&stubExtractProvider{name: "anti", fn: func(context.Context, provider.ExtractQuery) (provider.ExtractResult, error) {
				return provider.ExtractResult{Content: antiBotExtractContent}, nil
			}},
			&stubExtractProvider{name: "short", fn: func(context.Context, provider.ExtractQuery) (provider.ExtractResult, error) {
				return provider.ExtractResult{Content: "tiny"}, nil
			}},
		}, time.Second, 0, 16)
		resp, err := agg.Extract(context.Background(), extract.Request{URLs: []string{"https://example.com/page"}})
		if err != nil {
			t.Fatalf("top-level error = %v, want nil with per-URL error", err)
		}
		if len(resp.Results) != 0 {
			t.Fatalf("Results = %+v, want none", resp.Results)
		}
		if len(resp.Errors) != 1 || resp.Errors[0].URL != "https://example.com/page" {
			t.Fatalf("Errors = %+v, want one URL error", resp.Errors)
		}
		msg := resp.Errors[0].Error
		if !strings.Contains(msg, "low quality content") ||
			!strings.Contains(msg, "cloudflare challenge") ||
			!strings.Contains(msg, "content too short") {
			t.Fatalf("error = %q, want low quality reasons for both providers", msg)
		}
		if strings.ContainsAny(msg, "\r\n\t") || !utf8.ValidString(msg) {
			t.Fatalf("error not sanitized: %q", msg)
		}
	})
}

func TestExtractCappedShortContentQualityGate(t *testing.T) {
	t.Parallel()

	shortProvider := func(content string) *stubExtractProvider {
		return &stubExtractProvider{name: "stub", fn: func(context.Context, provider.ExtractQuery) (provider.ExtractResult, error) {
			return provider.ExtractResult{
				URL:       "https://example.com/page",
				Content:   content,
				Truncated: true,
			}, nil
		}}
	}

	t.Run("short content accepted when max chars caps below minimum", func(t *testing.T) {
		t.Parallel()
		stub := shortProvider("short text")
		agg := extract.NewAggregator([]provider.ExtractProvider{stub}, time.Second, 0, 16)
		resp, err := agg.Extract(context.Background(), extract.Request{
			URLs:     []string{"https://example.com/page"},
			MaxChars: 10,
		})
		if err != nil {
			t.Fatalf("Extract() error = %v", err)
		}
		if len(resp.Errors) != 0 || len(resp.Results) != 1 {
			t.Fatalf("results=%+v errors=%+v, want one result no errors", resp.Results, resp.Errors)
		}
		got := resp.Results[0]
		if got.Content != "short text" || !got.Truncated || got.Provider != "stub" {
			t.Fatalf("result = %+v, want accepted truncated short content", got)
		}
	})

	t.Run("short content rejected when max chars does not explain it", func(t *testing.T) {
		t.Parallel()
		stub := &stubExtractProvider{name: "stub", fn: func(context.Context, provider.ExtractQuery) (provider.ExtractResult, error) {
			return provider.ExtractResult{URL: "https://example.com/page", Content: "short text"}, nil
		}}
		agg := extract.NewAggregator([]provider.ExtractProvider{stub}, time.Second, 0, 16)
		resp, err := agg.Extract(context.Background(), extract.Request{
			URLs:     []string{"https://example.com/page"},
			MaxChars: 60,
		})
		if err != nil {
			t.Fatalf("Extract() error = %v", err)
		}
		if len(resp.Results) != 0 || len(resp.Errors) != 1 {
			t.Fatalf("results=%+v errors=%+v, want one low-quality error", resp.Results, resp.Errors)
		}
		msg := resp.Errors[0].Error
		if !strings.Contains(msg, "low quality content") || !strings.Contains(msg, "content too short") {
			t.Fatalf("error = %q, want low quality content too short", msg)
		}
	})

	t.Run("short content accepted only when cap explains it", func(t *testing.T) {
		t.Parallel()
		stub := &stubExtractProvider{name: "stub", fn: func(context.Context, provider.ExtractQuery) (provider.ExtractResult, error) {
			return provider.ExtractResult{URL: "https://example.com/page", Content: "short content longer than ten characters"}, nil
		}}
		agg := extract.NewAggregator([]provider.ExtractProvider{stub}, time.Second, 0, 16)
		resp, err := agg.Extract(context.Background(), extract.Request{
			URLs:     []string{"https://example.com/page"},
			MaxChars: 10,
		})
		if err != nil {
			t.Fatalf("Extract() error = %v", err)
		}
		if len(resp.Results) != 1 || len(resp.Errors) != 0 {
			t.Fatalf("results=%+v errors=%+v, want capped result", resp.Results, resp.Errors)
		}
		got := resp.Results[0]
		if got.Content != "short cont" || !got.Truncated {
			t.Fatalf("result = %+v, want content capped to ten runes", got)
		}
	})

	t.Run("short content shorter than cap and untruncated is rejected", func(t *testing.T) {
		t.Parallel()
		stub := &stubExtractProvider{name: "stub", fn: func(context.Context, provider.ExtractQuery) (provider.ExtractResult, error) {
			return provider.ExtractResult{URL: "https://example.com/page", Content: "tiny"}, nil
		}}
		agg := extract.NewAggregator([]provider.ExtractProvider{stub}, time.Second, 0, 16)
		resp, err := agg.Extract(context.Background(), extract.Request{
			URLs:     []string{"https://example.com/page"},
			MaxChars: 10,
		})
		if err != nil {
			t.Fatalf("Extract() error = %v", err)
		}
		if len(resp.Results) != 0 || len(resp.Errors) != 1 ||
			!strings.Contains(resp.Errors[0].Error, "content too short") {
			t.Fatalf("results=%+v errors=%+v, want too-short rejection", resp.Results, resp.Errors)
		}
	})

	t.Run("content empty after truncation is rejected", func(t *testing.T) {
		t.Parallel()
		stub := &stubExtractProvider{name: "stub", fn: func(context.Context, provider.ExtractQuery) (provider.ExtractResult, error) {
			return provider.ExtractResult{URL: "https://example.com/page", Content: "   abc"}, nil
		}}
		agg := extract.NewAggregator([]provider.ExtractProvider{stub}, time.Second, 0, 16)
		resp, err := agg.Extract(context.Background(), extract.Request{
			URLs:     []string{"https://example.com/page"},
			MaxChars: 3,
		})
		if err != nil {
			t.Fatalf("Extract() error = %v", err)
		}
		if len(resp.Results) != 0 || len(resp.Errors) != 1 ||
			!strings.Contains(resp.Errors[0].Error, "empty after truncation") {
			t.Fatalf("results=%+v errors=%+v, want empty-after-truncation rejection", resp.Results, resp.Errors)
		}
	})

	t.Run("anti bot content rejected even with small max chars", func(t *testing.T) {
		t.Parallel()
		stub := shortProvider(antiBotExtractContent)
		agg := extract.NewAggregator([]provider.ExtractProvider{stub}, time.Second, 0, 16)
		resp, err := agg.Extract(context.Background(), extract.Request{
			URLs:     []string{"https://example.com/page"},
			MaxChars: 10,
		})
		if err != nil {
			t.Fatalf("Extract() error = %v", err)
		}
		if len(resp.Results) != 0 || len(resp.Errors) != 1 {
			t.Fatalf("results=%+v errors=%+v, want one anti-bot error", resp.Results, resp.Errors)
		}
		msg := resp.Errors[0].Error
		if !strings.Contains(msg, "low quality content") || !strings.Contains(msg, "cloudflare challenge") {
			t.Fatalf("error = %q, want low quality cloudflare challenge", msg)
		}
	})

	t.Run("native provider capped to small max chars returns content", func(t *testing.T) {
		t.Parallel()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(`<!doctype html><html><head><title>Small Cap Page</title></head><body><article><p>This page has plenty of readable content for the native extractor even when capped to ten characters.</p></article></body></html>`))
		}))
		t.Cleanup(srv.Close)
		prov := native.New(native.Config{Client: srv.Client()})
		agg := extract.NewAggregator([]provider.ExtractProvider{prov}, time.Second, 0, 16)
		agg.SetAllowPrivateIPs(true)
		resp, err := agg.Extract(context.Background(), extract.Request{
			URLs:     []string{srv.URL + "/doc"},
			MaxChars: 10,
		})
		if err != nil {
			t.Fatalf("Extract() error = %v", err)
		}
		if len(resp.Errors) != 0 || len(resp.Results) != 1 {
			t.Fatalf("results=%+v errors=%+v, want one native result no errors", resp.Results, resp.Errors)
		}
		got := resp.Results[0]
		if got.Provider != "native" || got.Content == "" || utf8.RuneCountInString(got.Content) > 10 || !got.Truncated {
			t.Fatalf("result = %+v, want capped truncated native content", got)
		}
	})
}

func TestExtractPreflightTargetStatus(t *testing.T) {
	t.Parallel()

	newServer := func(headStatus, getStatus int, headCalls, getCalls *atomic.Int32) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.Method {
			case http.MethodHead:
				headCalls.Add(1)
				w.WriteHeader(headStatus)
			case http.MethodGet:
				getCalls.Add(1)
				if getStatus != 0 && getStatus != http.StatusOK {
					w.WriteHeader(getStatus)
					return
				}
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				_, _ = w.Write([]byte(`<html><head><title>Page</title></head><body><article><p>Readable public page content for the native extractor.</p></article></body></html>`))
			default:
				w.WriteHeader(http.StatusMethodNotAllowed)
			}
		}))
	}

	t.Run("404 rejected before hosted providers", func(t *testing.T) {
		t.Parallel()
		var headCalls, getCalls atomic.Int32
		srv := newServer(http.StatusNotFound, http.StatusNotFound, &headCalls, &getCalls)
		defer srv.Close()
		hosted := &stubExtractProvider{name: "hosted"}
		nativeProv := native.New(native.Config{AllowPrivateIPs: true, Client: srv.Client()})
		agg := extract.NewAggregator([]provider.ExtractProvider{hosted, nativeProv}, time.Second, 0, 16)
		agg.SetAllowPrivateIPs(true)
		resp, err := agg.Extract(context.Background(), extract.Request{URLs: []string{srv.URL + "/missing"}})
		if err != nil {
			t.Fatalf("Extract() error = %v", err)
		}
		if hosted.CallCount() != 0 || headCalls.Load() != 1 || getCalls.Load() != 1 {
			t.Fatalf("hosted calls=%d head=%d get=%d, want hosted 0 head 1 get 1", hosted.CallCount(), headCalls.Load(), getCalls.Load())
		}
		if len(resp.Results) != 0 || len(resp.Errors) != 1 || resp.Errors[0].Code != provider.ErrorCodeNotFound {
			t.Fatalf("results=%+v errors=%+v, want one not_found error", resp.Results, resp.Errors)
		}
		if !strings.Contains(resp.Errors[0].Hint, "before running hosted extractors") {
			t.Fatalf("hint = %q, want preflight rejection hint", resp.Errors[0].Hint)
		}
	})

	t.Run("head 404 but get 200 proceeds", func(t *testing.T) {
		t.Parallel()
		var headCalls, getCalls atomic.Int32
		srv := newServer(http.StatusNotFound, http.StatusOK, &headCalls, &getCalls)
		defer srv.Close()
		hosted := &stubExtractProvider{name: "hosted"}
		nativeProv := native.New(native.Config{AllowPrivateIPs: true, Client: srv.Client()})
		agg := extract.NewAggregator([]provider.ExtractProvider{hosted, nativeProv}, time.Second, 0, 16)
		agg.SetAllowPrivateIPs(true)
		resp, err := agg.Extract(context.Background(), extract.Request{URLs: []string{srv.URL + "/ok"}})
		if err != nil {
			t.Fatalf("Extract() error = %v", err)
		}
		if hosted.CallCount() != 1 || headCalls.Load() != 1 || getCalls.Load() != 1 {
			t.Fatalf("hosted calls=%d head=%d get=%d, want hosted 1 head 1 get 1", hosted.CallCount(), headCalls.Load(), getCalls.Load())
		}
		if len(resp.Errors) != 0 || len(resp.Results) != 1 || resp.Results[0].Provider != "hosted" {
			t.Fatalf("results=%+v errors=%+v, want hosted result", resp.Results, resp.Errors)
		}
	})

	t.Run("head 403 proceeds without get", func(t *testing.T) {
		t.Parallel()
		var headCalls, getCalls atomic.Int32
		srv := newServer(http.StatusForbidden, http.StatusOK, &headCalls, &getCalls)
		defer srv.Close()
		hosted := &stubExtractProvider{name: "hosted"}
		nativeProv := native.New(native.Config{AllowPrivateIPs: true, Client: srv.Client()})
		agg := extract.NewAggregator([]provider.ExtractProvider{hosted, nativeProv}, time.Second, 0, 16)
		agg.SetAllowPrivateIPs(true)
		resp, err := agg.Extract(context.Background(), extract.Request{URLs: []string{srv.URL + "/blocked-head"}})
		if err != nil {
			t.Fatalf("Extract() error = %v", err)
		}
		if hosted.CallCount() != 1 || headCalls.Load() != 1 || getCalls.Load() != 0 {
			t.Fatalf("hosted calls=%d head=%d get=%d, want hosted 1 head 1 get 0", hosted.CallCount(), headCalls.Load(), getCalls.Load())
		}
		if len(resp.Errors) != 0 || len(resp.Results) != 1 {
			t.Fatalf("results=%+v errors=%+v, want hosted result", resp.Results, resp.Errors)
		}
	})

	t.Run("status-aware hosted provider skips preflight", func(t *testing.T) {
		t.Parallel()
		var headCalls, getCalls atomic.Int32
		srv := newServer(http.StatusNotFound, http.StatusNotFound, &headCalls, &getCalls)
		defer srv.Close()
		hosted := &statusAwareStubExtractProvider{stubExtractProvider: stubExtractProvider{name: "hosted"}}
		nativeProv := native.New(native.Config{AllowPrivateIPs: true, Client: srv.Client()})
		agg := extract.NewAggregator([]provider.ExtractProvider{hosted, nativeProv}, time.Second, 0, 16)
		agg.SetAllowPrivateIPs(true)
		resp, err := agg.Extract(context.Background(), extract.Request{URLs: []string{srv.URL + "/status-aware"}})
		if err != nil {
			t.Fatalf("Extract() error = %v", err)
		}
		if hosted.CallCount() != 1 || headCalls.Load() != 0 || getCalls.Load() != 0 {
			t.Fatalf("hosted calls=%d head=%d get=%d, want hosted 1 head 0 get 0", hosted.CallCount(), headCalls.Load(), getCalls.Load())
		}
		if len(resp.Errors) != 0 || len(resp.Results) != 1 {
			t.Fatalf("results=%+v errors=%+v, want hosted result", resp.Results, resp.Errors)
		}
	})

	t.Run("native-only skips preflight", func(t *testing.T) {
		t.Parallel()
		var headCalls, getCalls atomic.Int32
		srv := newServer(http.StatusOK, http.StatusOK, &headCalls, &getCalls)
		defer srv.Close()
		nativeProv := native.New(native.Config{AllowPrivateIPs: true, Client: srv.Client()})
		agg := extract.NewAggregator([]provider.ExtractProvider{nativeProv}, time.Second, 0, 16)
		agg.SetAllowPrivateIPs(true)
		resp, err := agg.Extract(context.Background(), extract.Request{URLs: []string{srv.URL + "/native"}})
		if err != nil {
			t.Fatalf("Extract() error = %v", err)
		}
		if headCalls.Load() != 0 || getCalls.Load() != 1 {
			t.Fatalf("head=%d get=%d, want head 0 get 1", headCalls.Load(), getCalls.Load())
		}
		if len(resp.Errors) != 0 || len(resp.Results) != 1 || resp.Results[0].Provider != "native" {
			t.Fatalf("results=%+v errors=%+v, want native result", resp.Results, resp.Errors)
		}
	})
}

func TestExtractSoftNotFoundQualityGate(t *testing.T) {
	t.Parallel()

	t.Run("short not-found shells rejected as not_found", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			name    string
			title   string
			content string
		}{
			{
				name:    "title 404 not found",
				title:   "404 Not Found",
				content: "The page you requested could not be found. Check the URL and try again.",
			},
			{
				name:    "title page not found",
				title:   "Page not found · Example",
				content: "Sorry, we couldn't find that page. Return to the homepage to keep browsing.",
			},
			{
				name:    "content-only 404 shell",
				content: "404 Not Found\n\nThe page you requested could not be found.",
			},
			{
				name:    "content-only missing page shell",
				content: "Oops! That page doesn't exist or is private. Try searching for something else instead.",
			},
			{
				name:    "exact title shell with neutral body",
				title:   "404 Not Found",
				content: "The requested resource is not available at this address right now.",
			},
			{
				name:    "go.dev style missing file shell",
				title:   " - The Go Programming Language",
				content: "# to, err := human()\n\nopen definitely-not-found: file does not exist\n\nTry searching instead.",
			},
			{
				name:    "net/http default 404 shell",
				content: "404 page not found",
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				stub := &stubExtractProvider{name: "hosted", fn: func(context.Context, provider.ExtractQuery) (provider.ExtractResult, error) {
					return provider.ExtractResult{URL: "https://example.com/missing", Title: tc.title, Content: tc.content}, nil
				}}
				agg := extract.NewAggregator([]provider.ExtractProvider{stub}, time.Second, 0, 16)
				resp, err := agg.Extract(context.Background(), extract.Request{URLs: []string{"https://example.com/missing"}})
				if err != nil {
					t.Fatalf("Extract() error = %v", err)
				}
				if len(resp.Results) != 0 || len(resp.Errors) != 1 {
					t.Fatalf("results=%+v errors=%+v, want one not_found error", resp.Results, resp.Errors)
				}
				ue := resp.Errors[0]
				if ue.Code != provider.ErrorCodeNotFound || ue.Retryable {
					t.Fatalf("error code = %s retryable=%v, want non-retryable not_found", ue.Code, ue.Retryable)
				}
				if !strings.Contains(ue.Error, "soft 404") || !strings.Contains(ue.Hint, "verify the URL") {
					t.Fatalf("error=%q hint=%q, want soft 404 message and verify hint", ue.Error, ue.Hint)
				}
				if len(ue.Attempts) != 1 || ue.Attempts[0].Code != provider.ErrorCodeNotFound ||
					!strings.Contains(ue.Attempts[0].Message, "soft 404") {
					t.Fatalf("attempts = %+v, want one soft 404 not_found attempt", ue.Attempts)
				}
			})
		}
	})

	t.Run("soft 404 tries the next provider", func(t *testing.T) {
		t.Parallel()
		shell := &stubExtractProvider{name: "first", fn: func(context.Context, provider.ExtractQuery) (provider.ExtractResult, error) {
			return provider.ExtractResult{URL: "https://example.com/page", Title: "Page Not Found", Content: "The page you requested could not be found."}, nil
		}}
		good := &stubExtractProvider{name: "second", fn: func(context.Context, provider.ExtractQuery) (provider.ExtractResult, error) {
			return provider.ExtractResult{URL: "https://example.com/page", Content: goodExtractContent}, nil
		}}
		agg := extract.NewAggregator([]provider.ExtractProvider{shell, good}, time.Second, 0, 16)
		resp, err := agg.Extract(context.Background(), extract.Request{URLs: []string{"https://example.com/page"}})
		if err != nil {
			t.Fatalf("Extract() error = %v", err)
		}
		if len(resp.Errors) != 0 || len(resp.Results) != 1 || resp.Results[0].Provider != "second" {
			t.Fatalf("results=%+v errors=%+v, want fallback result from second provider", resp.Results, resp.Errors)
		}
	})

	t.Run("short documentation about HTTP 404 is not rejected", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			name    string
			title   string
			content string
		}{
			{
				name:  "MDN-style title and substantive content",
				title: "404 Not Found - HTTP | MDN",
				content: strings.Repeat(
					"The HTTP 404 Not Found status code indicates that the origin server did not find a current representation for the target resource. "+
						"Servers return it when a client requests a path that has no mapped handler. ",
					2),
			},
			{
				name:  "404 errors explained title and substantive content",
				title: "404 errors explained",
				content: strings.Repeat(
					"A 404 error means the server could not find the requested resource. "+
						"Common causes include broken links, moved documents, and deleted content. ",
					2),
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				stub := &stubExtractProvider{name: "hosted", fn: func(context.Context, provider.ExtractQuery) (provider.ExtractResult, error) {
					return provider.ExtractResult{
						URL:     "https://docs.example.com/404",
						Title:   tc.title,
						Content: tc.content,
					}, nil
				}}
				agg := extract.NewAggregator([]provider.ExtractProvider{stub}, time.Second, 0, 16)
				resp, err := agg.Extract(context.Background(), extract.Request{URLs: []string{"https://docs.example.com/404"}})
				if err != nil {
					t.Fatalf("Extract() error = %v", err)
				}
				if len(resp.Errors) != 0 || len(resp.Results) != 1 || resp.Results[0].Content != tc.content {
					t.Fatalf("results=%+v errors=%+v, want documentation accepted", resp.Results, resp.Errors)
				}
			})
		}
	})

	t.Run("long HTTP 404 documentation is not rejected", func(t *testing.T) {
		t.Parallel()
		content := "404 Not Found\n\n" + strings.Repeat(
			"The HTTP 404 Not Found status code indicates that the origin server did not find a current representation for the target resource. "+
				"Servers and clients should treat this response as a missing resource, and documentation pages often explain it in detail. ",
			20)
		stub := &stubExtractProvider{name: "hosted", fn: func(context.Context, provider.ExtractQuery) (provider.ExtractResult, error) {
			return provider.ExtractResult{
				URL:     "https://docs.example.com/http/404",
				Title:   "HTTP 404 Not Found - HTTP | MDN",
				Content: content,
			}, nil
		}}
		agg := extract.NewAggregator([]provider.ExtractProvider{stub}, time.Second, 0, 16)
		resp, err := agg.Extract(context.Background(), extract.Request{URLs: []string{"https://docs.example.com/http/404"}})
		if err != nil {
			t.Fatalf("Extract() error = %v", err)
		}
		if len(resp.Errors) != 0 || len(resp.Results) != 1 || resp.Results[0].Content != content {
			t.Fatalf("results=%+v errors=%+v, want long documentation accepted", resp.Results, resp.Errors)
		}
	})

	t.Run("short documentation mentioning HTTP 404 is not rejected", func(t *testing.T) {
		t.Parallel()
		content := "HTTP 404 means the requested resource was not found on the server."
		stub := &stubExtractProvider{name: "hosted", fn: func(context.Context, provider.ExtractQuery) (provider.ExtractResult, error) {
			return provider.ExtractResult{URL: "https://docs.example.com/status", Title: "HTTP status codes", Content: content}, nil
		}}
		agg := extract.NewAggregator([]provider.ExtractProvider{stub}, time.Second, 0, 16)
		resp, err := agg.Extract(context.Background(), extract.Request{URLs: []string{"https://docs.example.com/status"}})
		if err != nil {
			t.Fatalf("Extract() error = %v", err)
		}
		if len(resp.Errors) != 0 || len(resp.Results) != 1 {
			t.Fatalf("results=%+v errors=%+v, want short documentation accepted", resp.Results, resp.Errors)
		}
	})
}

func TestExtractTruncationMetadataAndTitleFallback(t *testing.T) {
	t.Parallel()

	t.Run("truncates and preserves metadata", func(t *testing.T) {
		t.Parallel()
		stub := &stubExtractProvider{name: "stub", fn: func(context.Context, provider.ExtractQuery) (provider.ExtractResult, error) {
			return provider.ExtractResult{
				URL:         "https://final.test/page",
				Title:       "Provided Title",
				Description: "A description",
				Language:    "en",
				Content:     strings.Repeat("a", 80),
			}, nil
		}}
		agg := extract.NewAggregator([]provider.ExtractProvider{stub}, time.Second, 0, 16)
		resp, err := agg.Extract(context.Background(), extract.Request{
			URLs:     []string{"https://example.com/page"},
			MaxChars: 10,
		})
		if err != nil {
			t.Fatalf("Extract() error = %v", err)
		}
		if len(resp.Results) != 1 || len(resp.Errors) != 0 {
			t.Fatalf("results=%+v errors=%+v", resp.Results, resp.Errors)
		}
		got := resp.Results[0]
		if got.Content != strings.Repeat("a", 10) || !got.Truncated {
			t.Fatalf("content=%q truncated=%v, want 10 a's and truncated", got.Content, got.Truncated)
		}
		if got.URL != "https://final.test/page" || got.Title != "Provided Title" ||
			got.Description != "A description" || got.Language != "en" || got.Provider != "stub" {
			t.Fatalf("metadata not preserved: %+v", got)
		}
	})

	t.Run("exact max length not truncated", func(t *testing.T) {
		t.Parallel()
		content := strings.Repeat("b", 60)
		stub := &stubExtractProvider{name: "stub", fn: func(context.Context, provider.ExtractQuery) (provider.ExtractResult, error) {
			return provider.ExtractResult{Title: "Exact", Content: content}, nil
		}}
		agg := extract.NewAggregator([]provider.ExtractProvider{stub}, time.Second, 0, 16)
		resp, err := agg.Extract(context.Background(), extract.Request{
			URLs:     []string{"https://example.com/page"},
			MaxChars: 60,
		})
		if err != nil {
			t.Fatalf("Extract() error = %v", err)
		}
		got := resp.Results[0]
		if got.Content != content || got.Truncated {
			t.Fatalf("content=%q truncated=%v, want unchanged untruncated content", got.Content, got.Truncated)
		}
	})

	t.Run("title fallback first line", func(t *testing.T) {
		t.Parallel()
		content := "First Line Title\n" + strings.Repeat("body text ", 10)
		stub := &stubExtractProvider{name: "stub", fn: func(context.Context, provider.ExtractQuery) (provider.ExtractResult, error) {
			return provider.ExtractResult{Content: content}, nil
		}}
		agg := extract.NewAggregator([]provider.ExtractProvider{stub}, time.Second, 0, 16)
		resp, err := agg.Extract(context.Background(), extract.Request{URLs: []string{"https://example.com/page"}})
		if err != nil {
			t.Fatalf("Extract() error = %v", err)
		}
		got := resp.Results[0]
		if got.Title != "First Line Title" || got.Content != content || got.Truncated {
			t.Fatalf("result = %+v, want title from first line", got)
		}
	})

	t.Run("title fallback clamps to 100 runes", func(t *testing.T) {
		t.Parallel()
		longLine := strings.Repeat("é", 120)
		content := longLine + "\n" + strings.Repeat("x", 60)
		stub := &stubExtractProvider{name: "stub", fn: func(context.Context, provider.ExtractQuery) (provider.ExtractResult, error) {
			return provider.ExtractResult{Content: content}, nil
		}}
		agg := extract.NewAggregator([]provider.ExtractProvider{stub}, time.Second, 0, 16)
		resp, err := agg.Extract(context.Background(), extract.Request{URLs: []string{"https://example.com/page"}})
		if err != nil {
			t.Fatalf("Extract() error = %v", err)
		}
		got := resp.Results[0]
		wantTitle := strings.Repeat("é", 100)
		if got.Title != wantTitle || !utf8.ValidString(got.Title) || got.Content != content {
			t.Fatalf("title = %q (runes %d), want 100 runes; content preserved=%v", got.Title, utf8.RuneCountInString(got.Title), got.Content == content)
		}
	})
}

func TestExtractBatchConcurrencyOrderAndErrors(t *testing.T) {
	t.Parallel()
	u1 := "https://example.com/one"
	u2 := "https://example.com/two"
	u3 := "https://example.com/three"
	u4 := "https://example.com/four"
	failures := map[string]string{
		u2: "bad\ntwo",
		u4: "bad four",
	}
	entered := make(chan string, 4)
	release := map[string]chan struct{}{
		u1: make(chan struct{}),
		u2: make(chan struct{}),
		u3: make(chan struct{}),
		u4: make(chan struct{}),
	}
	var (
		releaseMu sync.Mutex
		released  = make(map[string]bool)
	)
	releaseOne := func(u string) {
		releaseMu.Lock()
		if released[u] {
			releaseMu.Unlock()
			return
		}
		released[u] = true
		ch := release[u]
		releaseMu.Unlock()
		close(ch)
	}
	defer func() {
		for u := range release {
			releaseOne(u)
		}
	}()

	var calls atomic.Int32
	agg := extract.NewAggregator([]provider.ExtractProvider{
		&stubExtractProvider{name: "stub", fn: func(_ context.Context, q provider.ExtractQuery) (provider.ExtractResult, error) {
			calls.Add(1)
			url := q.URL
			entered <- url
			<-release[url]
			if msg, ok := failures[url]; ok {
				return provider.ExtractResult{}, errors.New(msg)
			}
			return provider.ExtractResult{URL: url, Content: strings.Repeat("batch content for "+url+" ", 3)}, nil
		}},
	}, time.Second, 0, 16)

	type outcome struct {
		resp *extract.Response
		err  error
	}
	done := make(chan outcome, 1)
	go func() {
		resp, err := agg.Extract(context.Background(), extract.Request{URLs: []string{u1, u2, u3, u4}})
		done <- outcome{resp, err}
	}()

	started := map[string]bool{}
	for range release {
		select {
		case u := <-entered:
			started[u] = true
		case <-time.After(2 * time.Second):
			t.Fatal("batch URLs did not start concurrently")
		}
	}
	if len(started) != 4 {
		t.Fatalf("started URLs = %v, want all 4", started)
	}
	for _, u := range []string{u4, u2, u3, u1} {
		releaseOne(u)
	}
	out := <-done
	if out.err != nil {
		t.Fatalf("Extract() error = %v", out.err)
	}
	if out.resp == nil {
		t.Fatal("response = nil")
	}
	if got := calls.Load(); got != 4 {
		t.Fatalf("provider calls = %d, want 4", got)
	}
	if len(out.resp.Results) != 2 || len(out.resp.Errors) != 2 {
		t.Fatalf("results=%d errors=%d, want 2 results and 2 errors", len(out.resp.Results), len(out.resp.Errors))
	}
	if out.resp.Results[0].URL != u1 || out.resp.Results[0].Content != strings.Repeat("batch content for "+u1+" ", 3) {
		t.Fatalf("results[0] = %+v, want u1 result", out.resp.Results[0])
	}
	if out.resp.Results[1].URL != u3 || out.resp.Results[1].Content != strings.Repeat("batch content for "+u3+" ", 3) {
		t.Fatalf("results[1] = %+v, want u3 result", out.resp.Results[1])
	}
	if out.resp.Errors[0].URL != u2 || out.resp.Errors[0].Error != "stub: bad two" {
		t.Fatalf("errors[0] = %+v, want u2 sanitized error", out.resp.Errors[0])
	}
	if out.resp.Errors[1].URL != u4 || out.resp.Errors[1].Error != "stub: bad four" {
		t.Fatalf("errors[1] = %+v, want u4 error", out.resp.Errors[1])
	}
	for _, ue := range out.resp.Errors {
		if strings.ContainsAny(ue.Error, "\r\n\t") || !utf8.ValidString(ue.Error) {
			t.Fatalf("error not sanitized: %q", ue.Error)
		}
	}
}

func TestExtractCacheAndForceFresh(t *testing.T) {
	t.Parallel()

	t.Run("cache hit avoids provider calls and maxChars changes key", func(t *testing.T) {
		t.Parallel()
		const pageURL = "https://example.com/page"
		full := strings.Repeat("abcdefghij", 5)
		var calls atomic.Int32
		agg := extract.NewAggregator([]provider.ExtractProvider{
			&stubExtractProvider{name: "stub", fn: func(_ context.Context, q provider.ExtractQuery) (provider.ExtractResult, error) {
				calls.Add(1)
				return provider.ExtractResult{URL: q.URL, Content: full}, nil
			}},
		}, time.Second, time.Minute, 64)

		resp1, err := agg.Extract(context.Background(), extract.Request{URLs: []string{pageURL}, MaxChars: 5})
		if err != nil {
			t.Fatalf("first Extract() error = %v", err)
		}
		if got := calls.Load(); got != 1 {
			t.Fatalf("provider calls = %d, want 1", got)
		}
		if len(resp1.Results) != 1 || resp1.Results[0].Content != "abcde" || !resp1.Results[0].Truncated {
			t.Fatalf("first result = %+v, want truncated abcde", resp1.Results)
		}

		resp2, err := agg.Extract(context.Background(), extract.Request{URLs: []string{pageURL}, MaxChars: 5})
		if err != nil {
			t.Fatalf("second Extract() error = %v", err)
		}
		if got := calls.Load(); got != 1 {
			t.Fatalf("provider calls = %d, want 1 (cache hit)", got)
		}
		if len(resp2.Results) != 1 || resp2.Results[0].Content != "abcde" || !resp2.Results[0].Truncated {
			t.Fatalf("cached result = %+v, want abcde", resp2.Results)
		}

		resp3, err := agg.Extract(context.Background(), extract.Request{URLs: []string{pageURL}, MaxChars: 100})
		if err != nil {
			t.Fatalf("third Extract() error = %v", err)
		}
		if got := calls.Load(); got != 2 {
			t.Fatalf("provider calls = %d after maxChars change, want 2", got)
		}
		if len(resp3.Results) != 1 || resp3.Results[0].Content != full || resp3.Results[0].Truncated {
			t.Fatalf("maxChars=100 result = %+v, want full content", resp3.Results)
		}

		if _, err := agg.Extract(context.Background(), extract.Request{URLs: []string{"https://example.com/other"}, MaxChars: 5}); err != nil {
			t.Fatalf("fourth Extract() error = %v", err)
		}
		if got := calls.Load(); got != 3 {
			t.Fatalf("provider calls = %d after URL change, want 3", got)
		}
	})

	t.Run("force fresh bypasses and does not write cache", func(t *testing.T) {
		t.Parallel()
		const pageURL = "https://example.com/page"
		var calls atomic.Int32
		agg := extract.NewAggregator([]provider.ExtractProvider{
			&stubExtractProvider{name: "stub", fn: func(_ context.Context, q provider.ExtractQuery) (provider.ExtractResult, error) {
				n := calls.Add(1)
				return provider.ExtractResult{
					URL:     q.URL,
					Content: strings.Repeat(fmt.Sprintf("generation %d ", n), 10),
				}, nil
			}},
		}, time.Second, time.Minute, 64)

		resp1, err := agg.Extract(context.Background(), extract.Request{URLs: []string{pageURL}})
		if err != nil {
			t.Fatalf("first Extract() error = %v", err)
		}
		if got := resp1.Results[0].Content; !strings.Contains(got, "generation 1 ") {
			t.Fatalf("first content = %q, want generation 1", got)
		}
		if calls.Load() != 1 {
			t.Fatalf("calls = %d, want 1", calls.Load())
		}

		resp2, err := agg.Extract(context.Background(), extract.Request{URLs: []string{pageURL}, ForceFresh: true})
		if err != nil {
			t.Fatalf("force-fresh Extract() error = %v", err)
		}
		if got := resp2.Results[0].Content; !strings.Contains(got, "generation 2 ") {
			t.Fatalf("force-fresh content = %q, want generation 2", got)
		}
		if calls.Load() != 2 {
			t.Fatalf("calls = %d, want 2", calls.Load())
		}

		resp3, err := agg.Extract(context.Background(), extract.Request{URLs: []string{pageURL}})
		if err != nil {
			t.Fatalf("cached Extract() error = %v", err)
		}
		if got := resp3.Results[0].Content; !strings.Contains(got, "generation 1 ") {
			t.Fatalf("cached content = %q, want untouched generation 1", got)
		}
		if calls.Load() != 2 {
			t.Fatalf("calls = %d, want 2 (force fresh did not write cache)", calls.Load())
		}

		resp4, err := agg.Extract(context.Background(), extract.Request{URLs: []string{pageURL}, ForceFresh: true})
		if err != nil {
			t.Fatalf("second force-fresh Extract() error = %v", err)
		}
		if got := resp4.Results[0].Content; !strings.Contains(got, "generation 3 ") {
			t.Fatalf("second force-fresh content = %q, want generation 3", got)
		}
		if calls.Load() != 3 {
			t.Fatalf("calls = %d, want 3", calls.Load())
		}
	})
}

func TestExtractSingleflightCoalesces(t *testing.T) {
	// Not parallel: the singleflight join barrier should only observe this
	// test's callers.
	const pageURL = "https://example.com/page"
	var calls atomic.Int32
	entered := make(chan struct{}, 8)
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseFn := func() { releaseOnce.Do(func() { close(release) }) }
	defer releaseFn()

	agg := extract.NewAggregator([]provider.ExtractProvider{
		&stubExtractProvider{name: "alpha", fn: func(_ context.Context, q provider.ExtractQuery) (provider.ExtractResult, error) {
			calls.Add(1)
			entered <- struct{}{}
			<-release
			return provider.ExtractResult{URL: q.URL, Content: "shared extracted content that is plenty long enough for quality gate."}, nil
		}},
	}, 5*time.Second, 0, 16)
	joined := recordExtractSingleflightJoins(t, agg)
	req := extract.Request{URLs: []string{pageURL}, MaxChars: 100}

	type outcome struct {
		resp *extract.Response
		err  error
	}
	leaderDone := make(chan outcome, 1)
	go func() {
		resp, err := agg.Extract(context.Background(), req)
		leaderDone <- outcome{resp, err}
	}()
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("leader did not enter provider")
	}

	const followers = 3
	followerOut := make([]outcome, followers)
	var wg sync.WaitGroup
	for i := range followers {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			resp, err := agg.Extract(context.Background(), req)
			followerOut[i] = outcome{resp, err}
		}(i)
	}
	waitForExtractSingleflightJoins(t, joined, followers+1)
	releaseFn()

	leader := <-leaderDone
	wg.Wait()
	if leader.err != nil {
		t.Fatalf("leader error = %v", leader.err)
	}
	if len(leader.resp.Results) != 1 || leader.resp.Results[0].Provider != "alpha" ||
		!strings.Contains(leader.resp.Results[0].Content, "shared extracted content") {
		t.Fatalf("leader results = %+v", leader.resp.Results)
	}
	for i, out := range followerOut {
		if out.err != nil {
			t.Fatalf("follower %d error = %v", i, out.err)
		}
		if len(out.resp.Results) != 1 || out.resp.Results[0].Provider != "alpha" ||
			!strings.Contains(out.resp.Results[0].Content, "shared extracted content") {
			t.Fatalf("follower %d results = %+v", i, out.resp.Results)
		}
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("provider calls = %d, want 1", got)
	}
}

func TestExtractSingleflightWaiterLifecycle(t *testing.T) {
	// Not parallel: the singleflight join barrier should only observe this
	// test's callers.
	type outcome struct {
		res provider.ExtractResult
		err error
	}

	t.Run("follower survives short leader deadline", func(t *testing.T) {
		const pageURL = "https://example.com/page"
		entered := make(chan struct{}, 1)
		release := make(chan struct{})
		var releaseOnce sync.Once
		releaseFn := func() { releaseOnce.Do(func() { close(release) }) }
		defer releaseFn()
		var calls atomic.Int32
		agg := extract.NewAggregator([]provider.ExtractProvider{
			&stubExtractProvider{name: "stub", fn: func(ctx context.Context, q provider.ExtractQuery) (provider.ExtractResult, error) {
				calls.Add(1)
				entered <- struct{}{}
				select {
				case <-release:
					return provider.ExtractResult{URL: q.URL, Content: goodExtractContent}, nil
				case <-ctx.Done():
					return provider.ExtractResult{}, ctx.Err()
				}
			}},
		}, 5*time.Second, 0, 16)
		joined := recordExtractSingleflightJoins(t, agg)

		leaderCtx, cancelLeader := context.WithTimeout(context.Background(), 300*time.Millisecond)
		defer cancelLeader()
		leaderDone := make(chan outcome, 1)
		go func() {
			res, err := agg.ExtractOne(leaderCtx, pageURL, extract.ExtractOptions{})
			leaderDone <- outcome{res, err}
		}()
		select {
		case <-entered:
		case <-time.After(2 * time.Second):
			t.Fatal("leader did not enter provider")
		}

		followerDone := make(chan outcome, 1)
		go func() {
			res, err := agg.ExtractOne(context.Background(), pageURL, extract.ExtractOptions{})
			followerDone <- outcome{res, err}
		}()
		waitForExtractSingleflightJoins(t, joined, 2)

		select {
		case leader := <-leaderDone:
			if !errors.Is(leader.err, context.DeadlineExceeded) {
				t.Fatalf("leader error = %v, want context.DeadlineExceeded", leader.err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("leader did not finish at its deadline")
		}
		select {
		case follower := <-followerDone:
			t.Fatalf("follower returned before provider finished: res=%+v err=%v", follower.res, follower.err)
		case <-time.After(100 * time.Millisecond):
		}

		releaseFn()
		select {
		case follower := <-followerDone:
			if follower.err != nil || follower.res.Provider != "stub" || follower.res.Content != goodExtractContent {
				t.Fatalf("follower result = %+v err=%v, want shared success", follower.res, follower.err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("follower did not finish after provider completed")
		}
		if got := calls.Load(); got != 1 {
			t.Fatalf("provider calls = %d, want 1", got)
		}
	})

	t.Run("leader cancel after first provider failure still lets follower fallback", func(t *testing.T) {
		const pageURL = "https://example.com/page"
		entered := make(chan struct{}, 1)
		release := make(chan struct{})
		var releaseOnce sync.Once
		releaseFn := func() { releaseOnce.Do(func() { close(release) }) }
		defer releaseFn()
		var fallbackCalls atomic.Int32
		agg := extract.NewAggregator([]provider.ExtractProvider{
			&stubExtractProvider{name: "first", fn: func(context.Context, provider.ExtractQuery) (provider.ExtractResult, error) {
				entered <- struct{}{}
				<-release
				return provider.ExtractResult{}, errors.New("first failed")
			}},
			&stubExtractProvider{name: "fallback", fn: func(_ context.Context, q provider.ExtractQuery) (provider.ExtractResult, error) {
				fallbackCalls.Add(1)
				return provider.ExtractResult{URL: q.URL, Content: goodExtractContent}, nil
			}},
		}, 5*time.Second, 0, 16)
		joined := recordExtractSingleflightJoins(t, agg)

		leaderCtx, cancelLeader := context.WithCancel(context.Background())
		defer cancelLeader()
		leaderDone := make(chan outcome, 1)
		go func() {
			res, err := agg.ExtractOne(leaderCtx, pageURL, extract.ExtractOptions{})
			leaderDone <- outcome{res, err}
		}()
		select {
		case <-entered:
		case <-time.After(2 * time.Second):
			t.Fatal("first provider was not called")
		}

		followerDone := make(chan outcome, 1)
		go func() {
			res, err := agg.ExtractOne(context.Background(), pageURL, extract.ExtractOptions{})
			followerDone <- outcome{res, err}
		}()
		waitForExtractSingleflightJoins(t, joined, 2)

		cancelLeader()
		select {
		case leader := <-leaderDone:
			if !errors.Is(leader.err, context.Canceled) {
				t.Fatalf("leader error = %v, want context.Canceled", leader.err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("leader did not return after cancellation")
		}

		releaseFn()
		select {
		case follower := <-followerDone:
			if follower.err != nil || follower.res.Provider != "fallback" || follower.res.Content != goodExtractContent {
				t.Fatalf("follower result = %+v err=%v, want fallback success", follower.res, follower.err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("follower did not finish after fallback")
		}
		if got := fallbackCalls.Load(); got != 1 {
			t.Fatalf("fallback calls = %d, want 1", got)
		}
	})

	t.Run("canceled leader lets fresh caller run provider again", func(t *testing.T) {
		const pageURL = "https://example.com/page"
		var calls atomic.Int32
		entered := make(chan struct{}, 1)
		release := make(chan struct{})
		var releaseOnce sync.Once
		releaseFn := func() { releaseOnce.Do(func() { close(release) }) }
		oldProviderDone := make(chan struct{})

		agg := extract.NewAggregator([]provider.ExtractProvider{
			&stubExtractProvider{name: "stub", fn: func(_ context.Context, q provider.ExtractQuery) (provider.ExtractResult, error) {
				if calls.Add(1) == 1 {
					entered <- struct{}{}
					<-release
					close(oldProviderDone)
				}
				return provider.ExtractResult{URL: q.URL, Content: goodExtractContent}, nil
			}},
		}, 5*time.Second, 0, 16)

		defer func() {
			releaseFn()
			select {
			case <-oldProviderDone:
			case <-time.After(2 * time.Second):
				t.Error("old provider call did not finish after release")
			}
		}()

		leaderCtx, cancelLeader := context.WithCancel(context.Background())
		defer cancelLeader()
		leaderDone := make(chan outcome, 1)
		go func() {
			res, err := agg.ExtractOne(leaderCtx, pageURL, extract.ExtractOptions{})
			leaderDone <- outcome{res, err}
		}()
		select {
		case <-entered:
		case <-time.After(2 * time.Second):
			t.Fatal("leader did not enter provider")
		}

		cancelLeader()
		select {
		case leader := <-leaderDone:
			if !errors.Is(leader.err, context.Canceled) {
				t.Fatalf("leader error = %v, want context.Canceled", leader.err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("leader did not return after cancellation")
		}

		freshCtx, cancelFresh := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancelFresh()
		fresh, err := agg.ExtractOne(freshCtx, pageURL, extract.ExtractOptions{})
		if err != nil {
			t.Fatalf("fresh caller error = %v, want success from a new provider call", err)
		}
		if fresh.Provider != "stub" || fresh.Content != goodExtractContent {
			t.Fatalf("fresh caller result = %+v, want stub provider result", fresh)
		}
		if got := calls.Load(); got != 2 {
			t.Fatalf("provider calls = %d, want 2 (fresh caller must not join canceled flight)", got)
		}
	})
}

func TestExtractTimeoutAndCancellation(t *testing.T) {
	t.Parallel()

	t.Run("timed out provider falls through to next provider", func(t *testing.T) {
		t.Parallel()
		slow := &stubExtractProvider{name: "slow", fn: func(ctx context.Context, _ provider.ExtractQuery) (provider.ExtractResult, error) {
			<-ctx.Done()
			return provider.ExtractResult{}, ctx.Err()
		}}
		fast := &stubExtractProvider{name: "fast"}
		agg := extract.NewAggregator([]provider.ExtractProvider{slow, fast}, 200*time.Millisecond, 0, 16)
		resp, err := agg.Extract(context.Background(), extract.Request{URLs: []string{"https://example.com/page"}})
		if err != nil {
			t.Fatalf("Extract() error = %v", err)
		}
		if len(resp.Results) != 1 || resp.Results[0].Provider != "fast" {
			t.Fatalf("results = %+v, want fast provider result", resp.Results)
		}
		if len(resp.Errors) != 0 {
			t.Fatalf("Errors = %+v, want none", resp.Errors)
		}
	})

	t.Run("all providers timeout recorded as per-URL timeout", func(t *testing.T) {
		t.Parallel()
		const pageURL = "https://example.com/page"
		slow := &stubExtractProvider{name: "slow", fn: func(ctx context.Context, _ provider.ExtractQuery) (provider.ExtractResult, error) {
			<-ctx.Done()
			return provider.ExtractResult{}, ctx.Err()
		}}
		agg := extract.NewAggregator([]provider.ExtractProvider{slow}, 200*time.Millisecond, 0, 16)
		resp, err := agg.Extract(context.Background(), extract.Request{URLs: []string{pageURL}})
		if err != nil {
			t.Fatalf("Extract() top-level error = %v, want nil with per-URL error", err)
		}
		if len(resp.Results) != 0 {
			t.Fatalf("Results = %+v, want none", resp.Results)
		}
		if len(resp.Errors) != 1 || resp.Errors[0].URL != pageURL {
			t.Fatalf("Errors = %+v, want one URL error for %s", resp.Errors, pageURL)
		}
		timeoutHint := "retry later or reduce scope (fewer results/URLs, lower depth)"
		ue := resp.Errors[0]
		if ue.Provider != "slow" || ue.Code != provider.ErrorCodeTimeout ||
			ue.Message != "all extraction providers failed for this URL" ||
			ue.Error != "slow: request timed out — "+timeoutHint ||
			ue.Hint != timeoutHint || !ue.Retryable ||
			ue.RetryAfterSeconds != 0 || ue.StatusCode != 0 {
			t.Fatalf("Errors[0] = %+v", ue)
		}
		wantAttempts := []provider.ErrorInfo{
			{
				Code:      provider.ErrorCodeTimeout,
				Provider:  "slow",
				Message:   "request timed out",
				Hint:      timeoutHint,
				Retryable: true,
				DocsURL:   provider.ErrorsDocsURL + "#timeout",
			},
		}
		if !slices.Equal(ue.Attempts, wantAttempts) {
			t.Fatalf("Attempts = %+v, want %+v", ue.Attempts, wantAttempts)
		}
	})

	t.Run("ExtractOne returns sanitized timeout error", func(t *testing.T) {
		t.Parallel()
		slow := &stubExtractProvider{name: "slow", fn: func(ctx context.Context, _ provider.ExtractQuery) (provider.ExtractResult, error) {
			<-ctx.Done()
			return provider.ExtractResult{}, ctx.Err()
		}}
		agg := extract.NewAggregator([]provider.ExtractProvider{slow}, 200*time.Millisecond, 0, 16)
		res, err := agg.ExtractOne(context.Background(), "https://example.com/page", extract.ExtractOptions{})
		if err == nil {
			t.Fatalf("ExtractOne() error = nil, want timeout error; result=%+v", res)
		}
		timeoutHint := "retry later or reduce scope (fewer results/URLs, lower depth)"
		var failures *extract.ProviderFailuresError
		if !errors.As(err, &failures) {
			t.Fatalf("error = %v, want *extract.ProviderFailuresError", err)
		}
		if err.Error() != "slow: request timed out — "+timeoutHint {
			t.Fatalf("error = %q", err.Error())
		}
		info := extract.ClassifyError(err)
		if info.Code != provider.ErrorCodeTimeout ||
			info.Message != "all extraction providers failed for this URL" ||
			info.Hint != timeoutHint || !info.Retryable {
			t.Fatalf("ClassifyError() = %+v", info)
		}
	})

	t.Run("pre-canceled context returns canceled without provider calls", func(t *testing.T) {
		t.Parallel()
		var calls atomic.Int32
		agg := extract.NewAggregator([]provider.ExtractProvider{
			&stubExtractProvider{name: "stub", fn: func(context.Context, provider.ExtractQuery) (provider.ExtractResult, error) {
				calls.Add(1)
				return provider.ExtractResult{Content: goodExtractContent}, nil
			}},
		}, time.Second, 0, 16)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		resp, err := agg.Extract(ctx, extract.Request{URLs: []string{"https://example.com/page"}})
		if resp != nil {
			t.Fatalf("response = %+v, want nil", resp)
		}
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("error = %v, want context.Canceled", err)
		}
		if calls.Load() != 0 {
			t.Fatalf("provider calls = %d, want 0", calls.Load())
		}
	})

	t.Run("cancellation during batch returns context error", func(t *testing.T) {
		t.Parallel()
		entered := make(chan struct{}, 1)
		release := make(chan struct{})
		var releaseOnce sync.Once
		releaseFn := func() { releaseOnce.Do(func() { close(release) }) }
		defer releaseFn()

		agg := extract.NewAggregator([]provider.ExtractProvider{
			&stubExtractProvider{name: "stub", fn: func(_ context.Context, q provider.ExtractQuery) (provider.ExtractResult, error) {
				entered <- struct{}{}
				<-release
				return provider.ExtractResult{URL: q.URL, Content: goodExtractContent}, nil
			}},
		}, time.Second, 0, 16)
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		var resp *extract.Response
		go func() {
			var err error
			resp, err = agg.Extract(ctx, extract.Request{URLs: []string{"https://example.com/page"}})
			done <- err
		}()
		select {
		case <-entered:
		case <-time.After(2 * time.Second):
			t.Fatal("provider was not called")
		}
		cancel()
		releaseFn()
		err := <-done
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("error = %v, want context.Canceled", err)
		}
		if resp != nil {
			t.Fatalf("response = %+v, want nil when caller canceled", resp)
		}
	})

	t.Run("caller cancellation returns promptly without waiting for provider", func(t *testing.T) {
		t.Parallel()
		entered := make(chan struct{}, 1)
		release := make(chan struct{})
		var releaseOnce sync.Once
		releaseFn := func() { releaseOnce.Do(func() { close(release) }) }
		defer releaseFn()

		agg := extract.NewAggregator([]provider.ExtractProvider{
			&stubExtractProvider{name: "stub", fn: func(_ context.Context, q provider.ExtractQuery) (provider.ExtractResult, error) {
				entered <- struct{}{}
				<-release
				return provider.ExtractResult{URL: q.URL, Content: goodExtractContent}, nil
			}},
		}, 5*time.Second, 0, 16)
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() {
			_, err := agg.Extract(ctx, extract.Request{URLs: []string{"https://example.com/page"}})
			done <- err
		}()
		select {
		case <-entered:
		case <-time.After(2 * time.Second):
			t.Fatal("provider was not called")
		}
		cancel()
		select {
		case err := <-done:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("error = %v, want context.Canceled", err)
			}
		case <-time.After(500 * time.Millisecond):
			t.Fatal("Extract did not return promptly after cancellation")
		}
	})

	t.Run("cancellation does not start fallback providers", func(t *testing.T) {
		t.Parallel()
		entered := make(chan struct{}, 1)
		release := make(chan struct{})
		var releaseOnce sync.Once
		releaseFn := func() { releaseOnce.Do(func() { close(release) }) }
		defer releaseFn()
		var fallbackCalls atomic.Int32
		fallbackCalled := make(chan struct{}, 1)

		agg := extract.NewAggregator([]provider.ExtractProvider{
			&stubExtractProvider{name: "first", fn: func(context.Context, provider.ExtractQuery) (provider.ExtractResult, error) {
				entered <- struct{}{}
				<-release
				return provider.ExtractResult{}, errors.New("first failed")
			}},
			&stubExtractProvider{name: "second", fn: func(context.Context, provider.ExtractQuery) (provider.ExtractResult, error) {
				fallbackCalls.Add(1)
				fallbackCalled <- struct{}{}
				return provider.ExtractResult{Content: goodExtractContent}, nil
			}},
		}, 5*time.Second, 0, 16)
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() {
			_, err := agg.Extract(ctx, extract.Request{URLs: []string{"https://example.com/page"}})
			done <- err
		}()
		select {
		case <-entered:
		case <-time.After(2 * time.Second):
			t.Fatal("first provider was not called")
		}
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Fatalf("error = %v, want context.Canceled", err)
		}
		releaseFn()
		select {
		case <-fallbackCalled:
			t.Fatalf("fallback provider called %d times after caller cancellation", fallbackCalls.Load())
		case <-time.After(200 * time.Millisecond):
		}
	})

	t.Run("chain timeout bounds total per-URL provider work", func(t *testing.T) {
		t.Parallel()
		var calls atomic.Int32
		slow := func(name string) provider.ExtractProvider {
			return &stubExtractProvider{name: name, fn: func(ctx context.Context, _ provider.ExtractQuery) (provider.ExtractResult, error) {
				calls.Add(1)
				<-ctx.Done()
				return provider.ExtractResult{}, ctx.Err()
			}}
		}
		agg := extract.NewAggregator([]provider.ExtractProvider{
			slow("first"), slow("second"), slow("third"), slow("fourth"),
		}, 30*time.Millisecond, 0, 16)
		resp, err := agg.Extract(context.Background(), extract.Request{URLs: []string{"https://example.com/page"}})
		if err != nil {
			t.Fatalf("Extract() top-level error = %v, want nil with per-URL error", err)
		}
		if len(resp.Results) != 0 || len(resp.Errors) != 1 {
			t.Fatalf("response = %+v, want one per-URL error", resp)
		}
		if got := calls.Load(); got < 1 || got > 2 {
			t.Fatalf("provider calls = %d, want 1-2 bounded by overall chain budget", got)
		}
	})
}

func TestExtractOneValidationDefaultsProviderFilterAndResult(t *testing.T) {
	t.Parallel()

	t.Run("invalid URLs rejected", func(t *testing.T) {
		t.Parallel()
		var calls atomic.Int32
		stub := &stubExtractProvider{name: "stub", fn: func(context.Context, provider.ExtractQuery) (provider.ExtractResult, error) {
			calls.Add(1)
			return provider.ExtractResult{Content: goodExtractContent}, nil
		}}
		agg := extract.NewAggregator([]provider.ExtractProvider{stub}, time.Second, 0, 16)
		for _, raw := range []string{"not a url", "", "ftp://example.com/x"} {
			res, err := agg.ExtractOne(context.Background(), raw, extract.ExtractOptions{})
			if err == nil {
				t.Fatalf("raw=%q res=%+v, want error", raw, res)
			}
			var inv *extract.InvalidRequestError
			if !errors.As(err, &inv) {
				t.Fatalf("raw=%q error = %v, want *InvalidRequestError", raw, err)
			}
			if !strings.Contains(inv.Message, "invalid url") {
				t.Fatalf("raw=%q message = %q, want invalid url", raw, inv.Message)
			}
		}
		if calls.Load() != 0 {
			t.Fatalf("provider calls = %d, want 0", calls.Load())
		}
	})

	t.Run("no providers", func(t *testing.T) {
		t.Parallel()
		agg := extract.NewAggregator(nil, time.Second, 0, 16)
		if _, err := agg.ExtractOne(context.Background(), "https://example.com/page", extract.ExtractOptions{}); !errors.Is(err, extract.ErrNoProviders) {
			t.Fatalf("error = %v, want ErrNoProviders", err)
		}
	})

	t.Run("unknown provider filter", func(t *testing.T) {
		t.Parallel()
		var calls atomic.Int32
		stub := &stubExtractProvider{name: "alpha", fn: func(context.Context, provider.ExtractQuery) (provider.ExtractResult, error) {
			calls.Add(1)
			return provider.ExtractResult{Content: goodExtractContent}, nil
		}}
		agg := extract.NewAggregator([]provider.ExtractProvider{stub}, time.Second, 0, 16)
		_, err := agg.ExtractOne(context.Background(), "https://example.com/page", extract.ExtractOptions{Providers: []string{" NoPe "}})
		var unknown *extract.UnknownProviderError
		if !errors.As(err, &unknown) || unknown.Name != "nope" {
			t.Fatalf("error = %v, want *UnknownProviderError nope", err)
		}
		if calls.Load() != 0 {
			t.Fatalf("provider calls = %d, want 0", calls.Load())
		}
	})

	t.Run("provider filter case-insensitive", func(t *testing.T) {
		t.Parallel()
		var alphaCalls, betaCalls atomic.Int32
		alpha := &stubExtractProvider{name: "alpha", fn: func(context.Context, provider.ExtractQuery) (provider.ExtractResult, error) {
			alphaCalls.Add(1)
			return provider.ExtractResult{Content: goodExtractContent}, nil
		}}
		beta := &stubExtractProvider{name: "beta", fn: func(context.Context, provider.ExtractQuery) (provider.ExtractResult, error) {
			betaCalls.Add(1)
			return provider.ExtractResult{Content: goodExtractContent}, nil
		}}
		agg := extract.NewAggregator([]provider.ExtractProvider{alpha, beta}, time.Second, 0, 16)
		res, err := agg.ExtractOne(context.Background(), "https://example.com/page", extract.ExtractOptions{Providers: []string{" BETA "}})
		if err != nil {
			t.Fatalf("ExtractOne() error = %v", err)
		}
		if res.Provider != "beta" || betaCalls.Load() != 1 || alphaCalls.Load() != 0 {
			t.Fatalf("result provider=%q alpha=%d beta=%d, want beta only", res.Provider, alphaCalls.Load(), betaCalls.Load())
		}
	})

	t.Run("defaults and result metadata", func(t *testing.T) {
		t.Parallel()
		content := strings.Repeat("Extracted body content for the article. ", 3)
		var (
			mu sync.Mutex
			q  provider.ExtractQuery
		)
		stub := &stubExtractProvider{name: "stub", fn: func(_ context.Context, query provider.ExtractQuery) (provider.ExtractResult, error) {
			mu.Lock()
			q = query
			mu.Unlock()
			return provider.ExtractResult{
				URL:         "https://final.test/page",
				Title:       "Final Title",
				Description: "A description",
				Language:    "de",
				Content:     content,
			}, nil
		}}
		agg := extract.NewAggregator([]provider.ExtractProvider{stub}, time.Second, 0, 16)
		res, err := agg.ExtractOne(context.Background(), " https://example.com/page#frag ", extract.ExtractOptions{})
		if err != nil {
			t.Fatalf("ExtractOne() error = %v", err)
		}
		mu.Lock()
		gotQ := q
		mu.Unlock()
		if gotQ.URL != "https://example.com/page" || gotQ.MaxChars != extract.DefaultMaxChars ||
			len(gotQ.Formats) != 1 || gotQ.Formats[0] != "markdown" ||
			!gotQ.OnlyMainContent || gotQ.ForceFresh {
			t.Fatalf("query = %+v, want defaults and validated URL", gotQ)
		}
		if res.URL != "https://final.test/page" || res.Title != "Final Title" ||
			res.Description != "A description" || res.Language != "de" ||
			res.Content != content || res.Provider != "stub" || res.Truncated {
			t.Fatalf("result = %+v", res)
		}
	})

	t.Run("custom options clamp and propagate", func(t *testing.T) {
		t.Parallel()
		content := strings.Repeat("c", 60)
		stub := &stubExtractProvider{name: "stub", fn: func(context.Context, provider.ExtractQuery) (provider.ExtractResult, error) {
			return provider.ExtractResult{Title: "Title", Content: content}, nil
		}}
		agg := extract.NewAggregator([]provider.ExtractProvider{stub}, time.Second, 0, 16)
		res, err := agg.ExtractOne(context.Background(), "https://example.com/page", extract.ExtractOptions{
			MaxChars:        300000,
			Formats:         []string{" html ", "", "text"},
			OnlyMainContent: new(false),
			ForceFresh:      true,
		})
		if err != nil {
			t.Fatalf("ExtractOne() error = %v", err)
		}
		queries := stub.Queries()
		if len(queries) != 1 {
			t.Fatalf("queries = %d, want 1", len(queries))
		}
		q := queries[0]
		if q.MaxChars != extract.MaxCharsLimit || q.OnlyMainContent || !q.ForceFresh ||
			len(q.Formats) != 2 || q.Formats[0] != "html" || q.Formats[1] != "text" {
			t.Fatalf("query = %+v, want clamped/custom options", q)
		}
		if res.Provider != "stub" || res.Title != "Title" || res.Content != content {
			t.Fatalf("result = %+v", res)
		}
	})

	t.Run("low quality content returns low quality error", func(t *testing.T) {
		t.Parallel()
		stub := &stubExtractProvider{name: "anti", fn: func(context.Context, provider.ExtractQuery) (provider.ExtractResult, error) {
			return provider.ExtractResult{Content: antiBotExtractContent}, nil
		}}
		agg := extract.NewAggregator([]provider.ExtractProvider{stub}, time.Second, 0, 16)
		res, err := agg.ExtractOne(context.Background(), "https://example.com/page", extract.ExtractOptions{})
		if err == nil {
			t.Fatalf("ExtractOne() error = nil, want low quality error; result=%+v", res)
		}
		if !strings.Contains(err.Error(), "low quality content") || !strings.Contains(err.Error(), "cloudflare challenge") {
			t.Fatalf("error = %q, want low quality content reason", err.Error())
		}
	})
}

func TestExtractDefaultMaxTotalChars(t *testing.T) {
	t.Parallel()

	t.Run("default cap applied across ordered results", func(t *testing.T) {
		t.Parallel()
		contentA := strings.Repeat("a", 60)
		contentB := strings.Repeat("b", 60)
		stub := &stubExtractProvider{name: "stub", fn: func(_ context.Context, q provider.ExtractQuery) (provider.ExtractResult, error) {
			if strings.HasSuffix(q.URL, "/one") {
				return provider.ExtractResult{Content: contentA}, nil
			}
			return provider.ExtractResult{Content: contentB}, nil
		}}
		agg := extract.NewAggregatorWithDefaults([]provider.ExtractProvider{stub}, time.Second, 0, 16, 80)
		resp, err := agg.Extract(context.Background(), extract.Request{
			URLs: []string{"https://example.com/one", "https://example.com/two"},
		})
		if err != nil {
			t.Fatalf("Extract() error = %v", err)
		}
		if len(resp.Errors) != 0 || len(resp.Results) != 2 {
			t.Fatalf("results=%+v errors=%+v", resp.Results, resp.Errors)
		}
		if resp.Results[0].Content != contentA || resp.Results[0].Truncated {
			t.Fatalf("result[0] = %+v, want full first content untruncated", resp.Results[0])
		}
		if resp.Results[1].Content != strings.Repeat("b", 20) || !resp.Results[1].Truncated {
			t.Fatalf("result[1] = %+v, want 20 b's truncated", resp.Results[1])
		}
	})

	t.Run("request override bounds and results after budget", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			name          string
			defaultCap    int
			requestCap    int
			numURLs       int
			contentLen    int
			wantLengths   []int
			wantTruncated []bool
		}{
			{
				name:          "request lower than default",
				defaultCap:    500,
				requestCap:    20,
				numURLs:       2,
				contentLen:    60,
				wantLengths:   []int{20, 0},
				wantTruncated: []bool{true, true},
			},
			{
				name:          "exact total boundary not truncated",
				defaultCap:    500,
				requestCap:    120,
				numURLs:       2,
				contentLen:    60,
				wantLengths:   []int{60, 60},
				wantTruncated: []bool{false, false},
			},
			{
				name:          "results after budget empty and truncated",
				defaultCap:    500,
				requestCap:    60,
				numURLs:       3,
				contentLen:    60,
				wantLengths:   []int{60, 0, 0},
				wantTruncated: []bool{false, true, true},
			},
			{
				name:          "zero caps disable aggregate cap",
				defaultCap:    0,
				requestCap:    0,
				numURLs:       2,
				contentLen:    60,
				wantLengths:   []int{60, 60},
				wantTruncated: []bool{false, false},
			},
			{
				name:          "negative request falls back to default",
				defaultCap:    500,
				requestCap:    -1,
				numURLs:       2,
				contentLen:    60,
				wantLengths:   []int{60, 60},
				wantTruncated: []bool{false, false},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				urls := make([]string, tc.numURLs)
				for i := range urls {
					urls[i] = fmt.Sprintf("https://example.com/cap/%d", i)
				}
				stub := &stubExtractProvider{name: "stub", fn: func(_ context.Context, q provider.ExtractQuery) (provider.ExtractResult, error) {
					var idx int
					for i, u := range urls {
						if u == q.URL {
							idx = i
							break
						}
					}
					return provider.ExtractResult{Content: strings.Repeat(string(rune('a'+idx)), tc.contentLen)}, nil
				}}
				agg := extract.NewAggregatorWithDefaults([]provider.ExtractProvider{stub}, time.Second, 0, 16, tc.defaultCap)
				resp, err := agg.Extract(context.Background(), extract.Request{
					URLs:          urls,
					MaxTotalChars: tc.requestCap,
				})
				if err != nil {
					t.Fatalf("Extract() error = %v", err)
				}
				if len(resp.Errors) != 0 || len(resp.Results) != tc.numURLs {
					t.Fatalf("results=%+v errors=%+v", resp.Results, resp.Errors)
				}
				for i := range tc.numURLs {
					want := strings.Repeat(string(rune('a'+i)), tc.wantLengths[i])
					if resp.Results[i].Content != want || resp.Results[i].Truncated != tc.wantTruncated[i] {
						t.Fatalf("result[%d] content len=%d truncated=%v, want len=%d truncated=%v",
							i, utf8.RuneCountInString(resp.Results[i].Content), resp.Results[i].Truncated,
							tc.wantLengths[i], tc.wantTruncated[i])
					}
				}
			})
		}
	})

	t.Run("truncation leftover budget is reused after trailing whitespace trim", func(t *testing.T) {
		t.Parallel()
		first := strings.Repeat("a", 55) + strings.Repeat(" ", 10) + strings.Repeat("b", 35)
		second := strings.Repeat("z", 60)
		stub := &stubExtractProvider{name: "stub", fn: func(_ context.Context, q provider.ExtractQuery) (provider.ExtractResult, error) {
			if strings.HasSuffix(q.URL, "/one") {
				return provider.ExtractResult{Content: first}, nil
			}
			return provider.ExtractResult{Content: second}, nil
		}}
		agg := extract.NewAggregatorWithDefaults([]provider.ExtractProvider{stub}, time.Second, 0, 16, 0)
		resp, err := agg.Extract(context.Background(), extract.Request{
			URLs:          []string{"https://example.com/one", "https://example.com/two"},
			MaxTotalChars: 60,
		})
		if err != nil {
			t.Fatalf("Extract() error = %v", err)
		}
		if len(resp.Results) != 2 || len(resp.Errors) != 0 {
			t.Fatalf("response = %+v", resp)
		}
		if got := resp.Results[0]; got.Content != strings.Repeat("a", 55) || !got.Truncated {
			t.Fatalf("result[0] runes=%d truncated=%v, want 55 a's truncated", utf8.RuneCountInString(got.Content), got.Truncated)
		}
		if got := resp.Results[1]; got.Content != strings.Repeat("z", 5) || !got.Truncated {
			t.Fatalf("result[1] runes=%d truncated=%v, want 5 z's reused leftover budget", utf8.RuneCountInString(got.Content), got.Truncated)
		}
	})

	t.Run("truncates multibyte content by runes", func(t *testing.T) {
		t.Parallel()
		content := strings.Repeat("é", 60)
		stub := &stubExtractProvider{name: "stub", fn: func(context.Context, provider.ExtractQuery) (provider.ExtractResult, error) {
			return provider.ExtractResult{Content: content}, nil
		}}
		agg := extract.NewAggregatorWithDefaults([]provider.ExtractProvider{stub}, time.Second, 0, 16, 70)
		resp, err := agg.Extract(context.Background(), extract.Request{
			URLs: []string{"https://example.com/one", "https://example.com/two"},
		})
		if err != nil {
			t.Fatalf("Extract() error = %v", err)
		}
		if len(resp.Results) != 2 {
			t.Fatalf("results = %+v, want 2", resp.Results)
		}
		if got := resp.Results[0]; got.Content != content || got.Truncated || !utf8.ValidString(got.Content) {
			t.Fatalf("result[0] = %+v, want full valid unicode content", got)
		}
		if got := resp.Results[1]; got.Content != strings.Repeat("é", 10) || !got.Truncated ||
			utf8.RuneCountInString(got.Content) != 10 || !utf8.ValidString(got.Content) {
			t.Fatalf("result[1] runes=%d truncated=%v valid=%v, want 10 é runes truncated valid",
				utf8.RuneCountInString(got.Content), got.Truncated, utf8.ValidString(got.Content))
		}
	})

	t.Run("default and request caps clamp to one million", func(t *testing.T) {
		t.Parallel()
		const chunk = extract.MaxCharsLimit
		big := strings.Repeat("a", chunk)
		urls := make([]string, 6)
		for i := range urls {
			urls[i] = fmt.Sprintf("https://example.com/big/%d", i)
		}
		stub := &stubExtractProvider{name: "stub", fn: func(context.Context, provider.ExtractQuery) (provider.ExtractResult, error) {
			return provider.ExtractResult{Content: big}, nil
		}}
		cases := []struct {
			name       string
			defaultCap int
			reqCap     int
		}{
			{name: "default clamped", defaultCap: 5_000_000, reqCap: 0},
			{name: "request clamped", defaultCap: 0, reqCap: 5_000_000},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				agg := extract.NewAggregatorWithDefaults([]provider.ExtractProvider{stub}, time.Second, 0, 16, tc.defaultCap)
				resp, err := agg.Extract(context.Background(), extract.Request{
					URLs:          urls,
					MaxChars:      extract.MaxCharsLimit,
					MaxTotalChars: tc.reqCap,
				})
				if err != nil {
					t.Fatalf("Extract() error = %v", err)
				}
				if len(resp.Results) != len(urls) {
					t.Fatalf("results = %d, want %d", len(resp.Results), len(urls))
				}
				for i := 0; i < len(urls)-1; i++ {
					if got := resp.Results[i]; got.Content != big || got.Truncated {
						t.Fatalf("result[%d] runes=%d truncated=%v, want full chunk untruncated",
							i, utf8.RuneCountInString(got.Content), got.Truncated)
					}
				}
				last := resp.Results[len(urls)-1]
				if last.Content != "" || !last.Truncated {
					t.Fatalf("last result content len=%d truncated=%v, want empty truncated after 1M budget",
						utf8.RuneCountInString(last.Content), last.Truncated)
				}
			})
		}
	})

	t.Run("ExtractOne unaffected by aggregate default", func(t *testing.T) {
		t.Parallel()
		content := strings.Repeat("q", 60)
		stub := &stubExtractProvider{name: "stub", fn: func(context.Context, provider.ExtractQuery) (provider.ExtractResult, error) {
			return provider.ExtractResult{Content: content}, nil
		}}
		agg := extract.NewAggregatorWithDefaults([]provider.ExtractProvider{stub}, time.Second, 0, 16, 10)
		res, err := agg.ExtractOne(context.Background(), "https://example.com/page", extract.ExtractOptions{})
		if err != nil {
			t.Fatalf("ExtractOne() error = %v", err)
		}
		if res.Content != content || res.Truncated {
			t.Fatalf("ExtractOne result runes=%d truncated=%v, want full content unaffected",
				utf8.RuneCountInString(res.Content), res.Truncated)
		}
		resp, err := agg.Extract(context.Background(), extract.Request{URLs: []string{"https://example.com/page"}})
		if err != nil {
			t.Fatalf("Extract() error = %v", err)
		}
		if len(resp.Results) != 1 || resp.Results[0].Content != strings.Repeat("q", 10) || !resp.Results[0].Truncated {
			t.Fatalf("Extract results = %+v, want default aggregate cap applied", resp.Results)
		}
	})
}

func TestExtractConciseMaxCharsRules(t *testing.T) {
	t.Parallel()
	content := strings.Repeat("x", 1500)
	cases := []struct {
		name           string
		concise        bool
		maxChars       int
		maxTotalChars  int
		wantQueryMax   int
		wantContentLen int
		wantTruncated  bool
	}{
		{
			name:           "concise default uses 1200",
			concise:        true,
			wantQueryMax:   extract.DefaultConciseMaxChars,
			wantContentLen: extract.DefaultConciseMaxChars,
			wantTruncated:  true,
		},
		{
			name:           "explicit max chars overrides concise default",
			concise:        true,
			maxChars:       100,
			wantQueryMax:   100,
			wantContentLen: 100,
			wantTruncated:  true,
		},
		{
			name:           "explicit max chars above concise bound wins",
			concise:        true,
			maxChars:       2000,
			wantQueryMax:   2000,
			wantContentLen: len(content),
			wantTruncated:  false,
		},
		{
			name:           "negative max chars falls back to concise default",
			concise:        true,
			maxChars:       -5,
			wantQueryMax:   extract.DefaultConciseMaxChars,
			wantContentLen: extract.DefaultConciseMaxChars,
			wantTruncated:  true,
		},
		{
			name:           "nonzero max total disables concise default",
			concise:        true,
			maxTotalChars:  10000,
			wantQueryMax:   extract.DefaultMaxChars,
			wantContentLen: len(content),
			wantTruncated:  false,
		},
		{
			name:           "non concise default stays 8000",
			concise:        false,
			wantQueryMax:   extract.DefaultMaxChars,
			wantContentLen: len(content),
			wantTruncated:  false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			stub := &stubExtractProvider{name: "stub", fn: func(context.Context, provider.ExtractQuery) (provider.ExtractResult, error) {
				return provider.ExtractResult{Content: content}, nil
			}}
			agg := extract.NewAggregator([]provider.ExtractProvider{stub}, time.Second, 0, 16)
			resp, err := agg.Extract(context.Background(), extract.Request{
				URLs:          []string{"https://example.com/page"},
				MaxChars:      tc.maxChars,
				MaxTotalChars: tc.maxTotalChars,
				Concise:       tc.concise,
			})
			if err != nil {
				t.Fatalf("Extract() error = %v", err)
			}
			queries := stub.Queries()
			if len(queries) != 1 || queries[0].MaxChars != tc.wantQueryMax {
				t.Fatalf("queries = %+v, want MaxChars %d", queries, tc.wantQueryMax)
			}
			if len(resp.Results) != 1 || len(resp.Errors) != 0 {
				t.Fatalf("results=%+v errors=%+v", resp.Results, resp.Errors)
			}
			got := resp.Results[0]
			if utf8.RuneCountInString(got.Content) != tc.wantContentLen || got.Truncated != tc.wantTruncated {
				t.Fatalf("content runes=%d truncated=%v, want %d/%v",
					utf8.RuneCountInString(got.Content), got.Truncated, tc.wantContentLen, tc.wantTruncated)
			}
		})
	}
}

func TestExtractSchemaOptionsCacheAndValidation(t *testing.T) {
	t.Parallel()
	const pageURL = "https://example.com/page"
	schema := jsontext.Value(`{"type":"object","properties":{"title":{"type":"string"}}}`)

	t.Run("schema prompt and depth propagate with json content fallback", func(t *testing.T) {
		t.Parallel()
		stub := &stubExtractProvider{name: "stub", fn: func(_ context.Context, q provider.ExtractQuery) (provider.ExtractResult, error) {
			return provider.ExtractResult{
				URL:  q.URL,
				JSON: jsontext.Value(`{"title": "Hello"}`),
			}, nil
		}}
		agg := extract.NewAggregator([]provider.ExtractProvider{stub}, time.Second, 0, 16)
		resp, err := agg.Extract(context.Background(), extract.Request{
			URLs:            []string{pageURL},
			Schema:          schema,
			Prompt:          "Extract title",
			ExtractionDepth: " ADVANCED ",
		})
		if err != nil {
			t.Fatalf("Extract() error = %v", err)
		}
		if len(resp.Errors) != 0 || len(resp.Results) != 1 {
			t.Fatalf("results=%+v errors=%+v, want one result", resp.Results, resp.Errors)
		}
		queries := stub.Queries()
		if len(queries) != 1 {
			t.Fatalf("queries = %d, want 1", len(queries))
		}
		q := queries[0]
		if q.URL != pageURL || q.MaxChars != extract.DefaultMaxChars ||
			len(q.Formats) != 1 || q.Formats[0] != "json" ||
			string(q.Schema) != string(schema) || q.Prompt != "Extract title" || q.Depth != "advanced" {
			t.Fatalf("query = %+v, want schema prompt depth and json format", q)
		}
		got := resp.Results[0]
		if string(got.JSON) != `{"title": "Hello"}` {
			t.Fatalf("JSON = %s, want raw json preserved", got.JSON)
		}
		if got.Content != `{"title":"Hello"}` || got.Truncated || got.Provider != "stub" {
			t.Fatalf("result = %+v, want compact json content fallback", got)
		}
	})

	t.Run("prompt alone appends json format and boolean schema is accepted", func(t *testing.T) {
		t.Parallel()
		stub := &stubExtractProvider{name: "stub", fn: func(_ context.Context, q provider.ExtractQuery) (provider.ExtractResult, error) {
			if len(q.Schema) > 0 {
				return provider.ExtractResult{URL: q.URL, JSON: jsontext.Value(`["title"]`)}, nil
			}
			return provider.ExtractResult{URL: q.URL, Content: goodExtractContent}, nil
		}}
		agg := extract.NewAggregator([]provider.ExtractProvider{stub}, time.Second, 0, 16)
		promptResp, err := agg.Extract(context.Background(), extract.Request{
			URLs:            []string{pageURL},
			Formats:         provider.StringList{"markdown"},
			Prompt:          "Summarize",
			ExtractionDepth: " Basic ",
		})
		if err != nil {
			t.Fatalf("Extract(prompt) error = %v", err)
		}
		if len(promptResp.Errors) != 0 || len(promptResp.Results) != 1 {
			t.Fatalf("prompt results=%+v errors=%+v, want success", promptResp.Results, promptResp.Errors)
		}
		booleanSchema := jsontext.Value(`true`)
		schemaResp, err := agg.Extract(context.Background(), extract.Request{
			URLs:   []string{pageURL},
			Schema: booleanSchema,
		})
		if err != nil {
			t.Fatalf("Extract(boolean schema) error = %v", err)
		}
		if len(schemaResp.Errors) != 0 || len(schemaResp.Results) != 1 || string(schemaResp.Results[0].JSON) != `["title"]` {
			t.Fatalf("boolean schema results=%+v errors=%+v, want JSON result", schemaResp.Results, schemaResp.Errors)
		}
		queries := stub.Queries()
		if len(queries) != 2 {
			t.Fatalf("queries = %d, want 2", len(queries))
		}
		if len(queries[0].Formats) != 2 || queries[0].Formats[0] != "markdown" ||
			queries[0].Formats[1] != "json" || queries[0].Prompt != "Summarize" ||
			queries[0].Depth != "basic" || len(queries[0].Schema) != 0 {
			t.Fatalf("prompt query = %+v", queries[0])
		}
		if string(queries[1].Schema) != string(booleanSchema) ||
			len(queries[1].Formats) != 1 || queries[1].Formats[0] != "json" {
			t.Fatalf("boolean schema query = %+v", queries[1])
		}
	})

	t.Run("valid json skips low quality rejection", func(t *testing.T) {
		t.Parallel()
		stub := &stubExtractProvider{name: "stub", fn: func(context.Context, provider.ExtractQuery) (provider.ExtractResult, error) {
			return provider.ExtractResult{
				Content: antiBotExtractContent,
				JSON:    jsontext.Value(`{"ok":true}`),
			}, nil
		}}
		agg := extract.NewAggregator([]provider.ExtractProvider{stub}, time.Second, 0, 16)
		resp, err := agg.Extract(context.Background(), extract.Request{URLs: []string{pageURL}})
		if err != nil {
			t.Fatalf("Extract() error = %v", err)
		}
		if len(resp.Errors) != 0 || len(resp.Results) != 1 {
			t.Fatalf("results=%+v errors=%+v, want JSON result accepted", resp.Results, resp.Errors)
		}
		if got := resp.Results[0]; string(got.JSON) != `{"ok":true}` || got.Content != antiBotExtractContent {
			t.Fatalf("result = %+v", got)
		}
	})

	t.Run("schema without JSON is rejected as no usable content", func(t *testing.T) {
		t.Parallel()
		stub := &stubExtractProvider{name: "stub", fn: func(context.Context, provider.ExtractQuery) (provider.ExtractResult, error) {
			return provider.ExtractResult{Content: antiBotExtractContent}, nil
		}}
		agg := extract.NewAggregator([]provider.ExtractProvider{stub}, time.Second, 0, 16)
		resp, err := agg.Extract(context.Background(), extract.Request{URLs: []string{pageURL}, Schema: schema})
		if err != nil {
			t.Fatalf("Extract() error = %v", err)
		}
		if len(resp.Results) != 0 || len(resp.Errors) != 1 ||
			!strings.Contains(resp.Errors[0].Error, "schema extraction returned no JSON") ||
			resp.Errors[0].Code != provider.ErrorCodeNoContent {
			t.Fatalf("results=%+v errors=%+v, want schema JSON failure", resp.Results, resp.Errors)
		}
	})

	t.Run("duplicate keys accepted in schema and payload JSON", func(t *testing.T) {
		t.Parallel()
		dupSchema := json.RawMessage(`{"type":"object","type":"object","properties":{"title":{"type":"string","type":"string"}}}`)
		dupJSON := json.RawMessage(`{"title":"Hello","title":"World"}`)
		stub := &stubExtractProvider{name: "stub", fn: func(_ context.Context, q provider.ExtractQuery) (provider.ExtractResult, error) {
			return provider.ExtractResult{URL: q.URL, JSON: dupJSON}, nil
		}}
		agg := extract.NewAggregator([]provider.ExtractProvider{stub}, time.Second, 0, 16)
		resp, err := agg.Extract(context.Background(), extract.Request{
			URLs:          []string{pageURL},
			Schema:        dupSchema,
			MaxTotalChars: 100,
		})
		if err != nil {
			t.Fatalf("Extract() error = %v", err)
		}
		if len(resp.Errors) != 0 || len(resp.Results) != 1 {
			t.Fatalf("results=%+v errors=%+v, want duplicate-key JSON accepted", resp.Results, resp.Errors)
		}
		got := resp.Results[0]
		if string(got.JSON) != string(dupJSON) || got.Content != `{"title":"Hello","title":"World"}` {
			t.Fatalf("result = %+v, want duplicate-key JSON preserved and compacted", got)
		}
		queries := stub.Queries()
		if len(queries) != 1 || string(queries[0].Schema) != string(dupSchema) {
			t.Fatalf("queries = %+v, want duplicate-key schema forwarded", queries)
		}
		if _, err := agg.ExtractOne(context.Background(), pageURL, extract.ExtractOptions{Schema: dupSchema}); err != nil {
			t.Fatalf("ExtractOne duplicate schema error = %v", err)
		}
	})

	t.Run("invalid schema rejected before provider calls", func(t *testing.T) {
		t.Parallel()
		tests := []struct {
			name        string
			raw         jsontext.Value
			wantMessage string
		}{
			{name: "malformed", raw: jsontext.Value(`{"type":`), wantMessage: "schema must be valid JSON"},
			{name: "whitespace", raw: jsontext.Value(`   `), wantMessage: "schema must be valid JSON"},
			{name: "null", raw: jsontext.Value(`null`), wantMessage: "schema must be a JSON Schema object or boolean"},
			{name: "array", raw: jsontext.Value(`["title"]`), wantMessage: "schema must be a JSON Schema object or boolean"},
			{name: "string", raw: jsontext.Value(`"object"`), wantMessage: "schema must be a JSON Schema object or boolean"},
			{name: "number", raw: jsontext.Value(`42`), wantMessage: "schema must be a JSON Schema object or boolean"},
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				var calls atomic.Int32
				stub := &stubExtractProvider{name: "stub", fn: func(context.Context, provider.ExtractQuery) (provider.ExtractResult, error) {
					calls.Add(1)
					return provider.ExtractResult{Content: goodExtractContent}, nil
				}}
				agg := extract.NewAggregator([]provider.ExtractProvider{stub}, time.Second, 0, 16)
				resp, err := agg.Extract(context.Background(), extract.Request{URLs: []string{pageURL}, Schema: tc.raw})
				if resp != nil {
					t.Fatalf("Extract() response = %+v, want nil", resp)
				}
				var inv *extract.InvalidRequestError
				if !errors.As(err, &inv) || inv.Message != tc.wantMessage || inv.Param != "schema" {
					t.Fatalf("Extract() error = %v, want invalid schema message %q param schema", err, tc.wantMessage)
				}
				var oneInv *extract.InvalidRequestError
				_, oneErr := agg.ExtractOne(context.Background(), pageURL, extract.ExtractOptions{Schema: tc.raw})
				if !errors.As(oneErr, &oneInv) || oneInv.Message != tc.wantMessage || oneInv.Param != "schema" {
					t.Fatalf("ExtractOne() error = %v, want invalid schema message %q param schema", oneErr, tc.wantMessage)
				}
				if calls.Load() != 0 {
					t.Fatalf("provider calls = %d, want 0", calls.Load())
				}
			})
		}
	})

	t.Run("cache key separates schema prompt and normalized depth", func(t *testing.T) {
		t.Parallel()
		stub := &stubExtractProvider{name: "stub", fn: func(_ context.Context, q provider.ExtractQuery) (provider.ExtractResult, error) {
			return provider.ExtractResult{URL: q.URL, Content: goodExtractContent, JSON: jsontext.Value(`{"ok":true}`)}, nil
		}}
		agg := extract.NewAggregator([]provider.ExtractProvider{stub}, time.Second, time.Minute, 64)
		schemaA := jsontext.Value(`{"type":"object","properties":{"a":{"type":"string"}}}`)
		schemaB := jsontext.Value(`{"type":"object","properties":{"b":{"type":"string"}}}`)
		run := func(schema jsontext.Value, prompt, depth string) {
			t.Helper()
			if _, err := agg.Extract(context.Background(), extract.Request{
				URLs:            []string{pageURL},
				Schema:          schema,
				Prompt:          prompt,
				ExtractionDepth: depth,
			}); err != nil {
				t.Fatalf("Extract() error = %v", err)
			}
		}
		run(schemaA, "p", "")
		if got := stub.CallCount(); got != 1 {
			t.Fatalf("calls = %d, want 1", got)
		}
		run(schemaA, "p", "")
		if got := stub.CallCount(); got != 1 {
			t.Fatalf("calls = %d after cache hit, want 1", got)
		}
		run(schemaB, "p", "")
		if got := stub.CallCount(); got != 2 {
			t.Fatalf("calls = %d after schema change, want 2", got)
		}
		run(schemaA, "q", "")
		if got := stub.CallCount(); got != 3 {
			t.Fatalf("calls = %d after prompt change, want 3", got)
		}
		run(schemaA, "p", "advanced")
		if got := stub.CallCount(); got != 4 {
			t.Fatalf("calls = %d after depth change, want 4", got)
		}
		run(schemaA, "p", " ADVANCED ")
		if got := stub.CallCount(); got != 4 {
			t.Fatalf("calls = %d after normalized depth hit, want 4", got)
		}
		run(nil, "p", "")
		if got := stub.CallCount(); got != 5 {
			t.Fatalf("calls = %d after schema removal, want 5", got)
		}
	})
}

func TestExtractCapabilityNegotiation(t *testing.T) {
	t.Parallel()
	const pageURL = "https://example.com/page"
	schema := jsontext.Value(`{"type":"object","properties":{"title":{"type":"string"}}}`)

	t.Run("hard requirements filter the provider chain for schema prompt and json", func(t *testing.T) {
		t.Parallel()
		run := func(t *testing.T, req extract.Request) (int, int, provider.ExtractQuery, *extract.Response) {
			t.Helper()
			var nativeCalls, firecrawlCalls atomic.Int32
			nativeStub := &stubExtractProvider{name: "native", fn: func(context.Context, provider.ExtractQuery) (provider.ExtractResult, error) {
				nativeCalls.Add(1)
				return provider.ExtractResult{Content: goodExtractContent}, nil
			}}
			fireStub := &stubExtractProvider{name: "firecrawl", fn: func(_ context.Context, q provider.ExtractQuery) (provider.ExtractResult, error) {
				firecrawlCalls.Add(1)
				return provider.ExtractResult{URL: q.URL, JSON: jsontext.Value(`{"title":"Hello","ok":true}`)}, nil
			}}
			agg := extract.NewAggregator([]provider.ExtractProvider{nativeStub, fireStub}, time.Second, 0, 16)
			resp, err := agg.Extract(context.Background(), req)
			if err != nil {
				t.Fatalf("Extract() error = %v", err)
			}
			fireQueries := fireStub.Queries()
			if len(fireQueries) != 1 {
				t.Fatalf("firecrawl queries = %d, want 1", len(fireQueries))
			}
			return int(nativeCalls.Load()), int(firecrawlCalls.Load()), fireQueries[0], resp
		}

		t.Run("schema selects only schema-capable provider", func(t *testing.T) {
			t.Parallel()
			nativeCalls, fireCalls, q, resp := run(t, extract.Request{URLs: []string{pageURL}, Schema: schema})
			if nativeCalls != 0 || fireCalls != 1 {
				t.Fatalf("calls native=%d firecrawl=%d, want 0/1", nativeCalls, fireCalls)
			}
			if string(q.Schema) != string(schema) || len(q.Formats) != 1 || q.Formats[0] != "json" {
				t.Fatalf("query = %+v, want schema and json format", q)
			}
			if len(resp.Errors) != 0 || len(resp.Results) != 1 || resp.Results[0].Provider != "firecrawl" {
				t.Fatalf("response = %+v", resp)
			}
		})

		t.Run("prompt selects only prompt-capable provider", func(t *testing.T) {
			t.Parallel()
			nativeCalls, fireCalls, q, resp := run(t, extract.Request{URLs: []string{pageURL}, Prompt: "Extract title"})
			if nativeCalls != 0 || fireCalls != 1 {
				t.Fatalf("calls native=%d firecrawl=%d, want 0/1", nativeCalls, fireCalls)
			}
			if q.Prompt != "Extract title" || len(q.Formats) != 1 || q.Formats[0] != "json" {
				t.Fatalf("query = %+v, want prompt and json format", q)
			}
			if len(resp.Errors) != 0 || len(resp.Results) != 1 {
				t.Fatalf("response = %+v", resp)
			}
		})

		t.Run("json format selects only json-capable provider", func(t *testing.T) {
			t.Parallel()
			nativeCalls, fireCalls, q, resp := run(t, extract.Request{URLs: []string{pageURL}, Formats: provider.StringList{"json"}})
			if nativeCalls != 0 || fireCalls != 1 {
				t.Fatalf("calls native=%d firecrawl=%d, want 0/1", nativeCalls, fireCalls)
			}
			if len(q.Formats) != 1 || q.Formats[0] != "json" {
				t.Fatalf("query formats = %v, want [json]", q.Formats)
			}
			if len(resp.Errors) != 0 || len(resp.Results) != 1 {
				t.Fatalf("response = %+v", resp)
			}
		})
	})

	t.Run("no eligible configured provider returns actionable client error", func(t *testing.T) {
		t.Parallel()
		var calls atomic.Int32
		nativeStub := &stubExtractProvider{name: "native", fn: func(context.Context, provider.ExtractQuery) (provider.ExtractResult, error) {
			calls.Add(1)
			return provider.ExtractResult{Content: goodExtractContent}, nil
		}}
		agg := extract.NewAggregator([]provider.ExtractProvider{nativeStub}, time.Second, 0, 16)
		for _, tc := range []struct {
			name string
			req  extract.Request
			want string
		}{
			{name: "schema unavailable", req: extract.Request{URLs: []string{pageURL}, Schema: schema}, want: "schema"},
			{name: "prompt unavailable", req: extract.Request{URLs: []string{pageURL}, Prompt: "Summarize"}, want: "prompt"},
			{name: "json format unavailable", req: extract.Request{URLs: []string{pageURL}, Formats: provider.StringList{"json"}}, want: "json format"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				resp, err := agg.Extract(context.Background(), tc.req)
				if resp != nil {
					t.Fatalf("response = %+v, want nil", resp)
				}
				var capErr *extract.CapabilityError
				if !errors.As(err, &capErr) || !errors.Is(err, extract.ErrNoProviders) {
					t.Fatalf("error = %v, want *CapabilityError wrapping ErrNoProviders", err)
				}
				if !strings.Contains(capErr.Message, tc.want) || !strings.Contains(capErr.Hint(), "firecrawl") {
					t.Fatalf("error = %+v, want capability %q and actionable firecrawl hint", capErr, tc.want)
				}
			})
		}
		if calls.Load() != 0 {
			t.Fatalf("native calls = %d, want 0", calls.Load())
		}

		explicitCases := []struct {
			name      string
			req       extract.Request
			wantParam string
		}{
			{
				name:      "schema",
				req:       extract.Request{URLs: []string{pageURL}, Provider: "native", Schema: schema},
				wantParam: "schema",
			},
			{
				name:      "prompt",
				req:       extract.Request{URLs: []string{pageURL}, Provider: "native", Prompt: "Summarize"},
				wantParam: "prompt",
			},
			{
				name:      "json format",
				req:       extract.Request{URLs: []string{pageURL}, Provider: "native", Formats: provider.StringList{"json"}},
				wantParam: "json",
			},
		}
		for _, tc := range explicitCases {
			_, err := agg.Extract(context.Background(), tc.req)
			var inv *extract.InvalidRequestError
			if !errors.As(err, &inv) || inv.Param != tc.wantParam ||
				!strings.Contains(inv.Message, `provider "native"`) ||
				!strings.Contains(inv.Message, tc.wantParam) || !strings.Contains(inv.Hint(), "firecrawl") {
				t.Fatalf("%s explicit error = %v, want param %q capability error", tc.name, err, tc.wantParam)
			}
		}
		var capErr *extract.CapabilityError
		if _, err := agg.ExtractOne(context.Background(), pageURL, extract.ExtractOptions{Schema: schema}); !errors.As(err, &capErr) {
			t.Fatalf("ExtractOne error = %v, want *CapabilityError", err)
		}
	})

	t.Run("known unconfigured provider is distinguished from unknown", func(t *testing.T) {
		t.Parallel()
		agg := extract.NewAggregator([]provider.ExtractProvider{&stubExtractProvider{name: "native"}}, time.Second, 0, 16)
		_, err := agg.Extract(context.Background(), extract.Request{URLs: []string{pageURL}, Provider: "firecrawl"})
		var capErr *extract.CapabilityError
		if !errors.As(err, &capErr) || !errors.Is(err, extract.ErrNoProviders) ||
			!strings.Contains(err.Error(), "not configured") || strings.Contains(err.Error(), "unknown") {
			t.Fatalf("unconfigured error = %v", err)
		}
		_, err = agg.Extract(context.Background(), extract.Request{URLs: []string{pageURL}, Providers: []string{"firecrawl"}})
		if !errors.As(err, &capErr) || !errors.Is(err, extract.ErrNoProviders) || !strings.Contains(err.Error(), "not configured") {
			t.Fatalf("unconfigured filter error = %v", err)
		}
		var unknown *extract.UnknownProviderError
		_, err = agg.Extract(context.Background(), extract.Request{URLs: []string{pageURL}, Provider: "nope"})
		if !errors.As(err, &unknown) || unknown.Name != "nope" ||
			!strings.Contains(err.Error(), `unknown extract provider "nope"`) {
			t.Fatalf("unknown error = %v", err)
		}

		_, err = agg.Extract(context.Background(), extract.Request{URLs: []string{pageURL}, Provider: "arxiv"})
		if !errors.As(err, &unknown) || unknown.Name != "arxiv" ||
			!strings.Contains(err.Error(), "does not support extract") || strings.Contains(err.Error(), "not configured") {
			t.Fatalf("incompatible extract provider error = %v", err)
		}
		_, err = agg.Extract(context.Background(), extract.Request{URLs: []string{pageURL}, Providers: []string{"arxiv"}})
		if !errors.As(err, &unknown) || !strings.Contains(err.Error(), "does not support extract") {
			t.Fatalf("incompatible extract filter error = %v", err)
		}
		_, err = agg.ExtractOne(context.Background(), pageURL, extract.ExtractOptions{Providers: []string{"arxiv"}})
		if !errors.As(err, &unknown) || !strings.Contains(err.Error(), "does not support extract") {
			t.Fatalf("incompatible ExtractOne filter error = %v", err)
		}
	})

	t.Run("soft capability mismatches translate and warn", func(t *testing.T) {
		t.Parallel()
		epochal := &stubExtractProvider{name: "epochal", fn: func(_ context.Context, q provider.ExtractQuery) (provider.ExtractResult, error) {
			return provider.ExtractResult{URL: q.URL, Content: goodExtractContent}, nil
		}}
		agg := extract.NewAggregator([]provider.ExtractProvider{epochal}, time.Second, 0, 16)
		resp, err := agg.Extract(context.Background(), extract.Request{
			URLs:            []string{pageURL},
			Formats:         provider.StringList{"html"},
			OnlyMainContent: new(false),
			ForceFresh:      true,
			ExtractionDepth: "advanced",
		})
		if err != nil {
			t.Fatalf("Extract() error = %v", err)
		}
		if len(resp.Errors) != 0 || len(resp.Results) != 1 {
			t.Fatalf("results=%+v errors=%+v", resp.Results, resp.Errors)
		}
		q := epochal.Queries()[0]
		if len(q.Formats) != 1 || q.Formats[0] != "markdown" || q.Depth != "" || !q.ForceFresh || !q.OnlyMainContent {
			t.Fatalf("query = %+v, want translated formats, cleared depth, supported force_fresh, forced main-only", q)
		}
		warnings := strings.Join(resp.Results[0].Warnings, " | ")
		for _, want := range []string{`format "html"`, `using "markdown"`, "full_page", "extraction_depth"} {
			if !strings.Contains(warnings, want) {
				t.Fatalf("warnings = %q, want %q", warnings, want)
			}
		}
		if strings.Contains(warnings, "force_fresh") {
			t.Fatalf("warnings = %q, force_fresh is supported by epochal", warnings)
		}

		nativeStub := &stubExtractProvider{name: "native", fn: func(_ context.Context, q provider.ExtractQuery) (provider.ExtractResult, error) {
			return provider.ExtractResult{URL: q.URL, Content: goodExtractContent}, nil
		}}
		nativeAgg := extract.NewAggregator([]provider.ExtractProvider{nativeStub}, time.Second, 0, 16)
		nativeResp, err := nativeAgg.Extract(context.Background(), extract.Request{URLs: []string{pageURL}, ForceFresh: true})
		if err != nil {
			t.Fatalf("native Extract() error = %v", err)
		}
		if len(nativeResp.Results) != 1 {
			t.Fatalf("native response = %+v", nativeResp)
		}
		if q := nativeStub.Queries()[0]; q.ForceFresh {
			t.Fatalf("native query ForceFresh = true, want cleared unsupported flag")
		}
		if joined := strings.Join(nativeResp.Results[0].Warnings, " | "); !strings.Contains(joined, "force_fresh") {
			t.Fatalf("native warnings = %q, want force_fresh warning", joined)
		}

		you := &stubExtractProvider{name: "you", fn: func(_ context.Context, q provider.ExtractQuery) (provider.ExtractResult, error) {
			return provider.ExtractResult{URL: q.URL, Content: goodExtractContent}, nil
		}}
		youAgg := extract.NewAggregator([]provider.ExtractProvider{you}, time.Second, 0, 16)
		youResp, err := youAgg.Extract(context.Background(), extract.Request{URLs: []string{pageURL}, Formats: provider.StringList{"text"}})
		if err != nil {
			t.Fatalf("you Extract() error = %v", err)
		}
		if q := you.Queries()[0]; len(q.Formats) != 1 || q.Formats[0] != "markdown" {
			t.Fatalf("you query formats = %v, want translated markdown", q.Formats)
		}
		if len(youResp.Results) != 1 || !strings.Contains(strings.Join(youResp.Results[0].Warnings, " "), `format "text"`) {
			t.Fatalf("you response = %+v, want text format warning", youResp)
		}
	})

	t.Run("schema provider missing JSON fails and continues to next provider", func(t *testing.T) {
		t.Parallel()
		var firstCalls, secondCalls atomic.Int32
		first := &stubExtractProvider{name: "firecrawl", fn: func(context.Context, provider.ExtractQuery) (provider.ExtractResult, error) {
			firstCalls.Add(1)
			return provider.ExtractResult{URL: pageURL, Content: goodExtractContent}, nil
		}}
		second := &stubExtractProvider{name: "firecrawl", fn: func(context.Context, provider.ExtractQuery) (provider.ExtractResult, error) {
			secondCalls.Add(1)
			return provider.ExtractResult{URL: pageURL, JSON: jsontext.Value(`{"title":"fallback"}`)}, nil
		}}
		agg := extract.NewAggregator([]provider.ExtractProvider{first, second}, time.Second, 0, 16)
		resp, err := agg.Extract(context.Background(), extract.Request{URLs: []string{pageURL}, Schema: schema})
		if err != nil {
			t.Fatalf("Extract() error = %v", err)
		}
		if len(resp.Errors) != 0 || len(resp.Results) != 1 || string(resp.Results[0].JSON) != `{"title":"fallback"}` {
			t.Fatalf("response = %+v, want second provider JSON result", resp)
		}
		if firstCalls.Load() != 1 || secondCalls.Load() != 1 {
			t.Fatalf("calls first=%d second=%d, want both once", firstCalls.Load(), secondCalls.Load())
		}

		onlyMissing := &stubExtractProvider{name: "firecrawl", fn: func(context.Context, provider.ExtractQuery) (provider.ExtractResult, error) {
			return provider.ExtractResult{URL: pageURL, Content: goodExtractContent}, nil
		}}
		missingAgg := extract.NewAggregator([]provider.ExtractProvider{onlyMissing}, time.Second, 0, 16)
		missingResp, err := missingAgg.Extract(context.Background(), extract.Request{URLs: []string{pageURL}, Schema: schema})
		if err != nil {
			t.Fatalf("missing Extract() error = %v", err)
		}
		if len(missingResp.Results) != 0 || len(missingResp.Errors) != 1 ||
			!strings.Contains(missingResp.Errors[0].Error, "schema extraction returned no JSON") {
			t.Fatalf("response = %+v, want schema JSON failure error", missingResp)
		}
	})

	t.Run("invalid JSON output is discarded", func(t *testing.T) {
		t.Parallel()
		stub := &stubExtractProvider{name: "stub", fn: func(context.Context, provider.ExtractQuery) (provider.ExtractResult, error) {
			return provider.ExtractResult{URL: pageURL, Content: goodExtractContent, JSON: jsontext.Value(`{"broken"`)}, nil
		}}
		agg := extract.NewAggregator([]provider.ExtractProvider{stub}, time.Second, 0, 16)
		resp, err := agg.Extract(context.Background(), extract.Request{URLs: []string{pageURL}})
		if err != nil {
			t.Fatalf("Extract() error = %v", err)
		}
		if len(resp.Errors) != 0 || len(resp.Results) != 1 {
			t.Fatalf("response = %+v", resp)
		}
		got := resp.Results[0]
		if len(got.JSON) != 0 || got.Content != goodExtractContent ||
			!strings.Contains(strings.Join(got.Warnings, " "), "unusable JSON output discarded") {
			t.Fatalf("result = %+v, want invalid JSON dropped with warning", got)
		}
	})
}

func TestExtractJSONBudgetAndReClamp(t *testing.T) {
	t.Parallel()

	t.Run("re-clamps provider content even when provider marks truncated", func(t *testing.T) {
		t.Parallel()
		stub := &stubExtractProvider{name: "stub", fn: func(context.Context, provider.ExtractQuery) (provider.ExtractResult, error) {
			return provider.ExtractResult{Content: strings.Repeat("x", 100), Truncated: true}, nil
		}}
		agg := extract.NewAggregator([]provider.ExtractProvider{stub}, time.Second, 0, 16)
		resp, err := agg.Extract(context.Background(), extract.Request{URLs: []string{"https://example.com/page"}, MaxChars: 20})
		if err != nil {
			t.Fatalf("Extract() error = %v", err)
		}
		if len(resp.Results) != 1 || resp.Results[0].Content != strings.Repeat("x", 20) || !resp.Results[0].Truncated {
			t.Fatalf("result = %+v, want content re-clamped to 20 runes", resp.Results)
		}
	})

	t.Run("max_total_chars drops JSON that does not fit with warning", func(t *testing.T) {
		t.Parallel()
		stub := &stubExtractProvider{name: "stub", fn: func(context.Context, provider.ExtractQuery) (provider.ExtractResult, error) {
			return provider.ExtractResult{JSON: jsontext.Value(`{"title":"hello world"}`)}, nil
		}}
		agg := extract.NewAggregator([]provider.ExtractProvider{stub}, time.Second, 0, 16)
		resp, err := agg.Extract(context.Background(), extract.Request{
			URLs:          []string{"https://example.com/page"},
			MaxTotalChars: 10,
		})
		if err != nil {
			t.Fatalf("Extract() error = %v", err)
		}
		if len(resp.Results) != 1 || len(resp.Errors) != 0 {
			t.Fatalf("response = %+v", resp)
		}
		got := resp.Results[0]
		if len(got.JSON) != 0 || !got.Truncated || utf8.RuneCountInString(got.Content) != 10 ||
			!strings.Contains(strings.Join(got.Warnings, " "), "dropped JSON output") {
			t.Fatalf("result = %+v, want JSON dropped truncated content warning", got)
		}
	})

	t.Run("fits JSON before truncating content and preserves valid JSON", func(t *testing.T) {
		t.Parallel()
		stub := &stubExtractProvider{name: "stub", fn: func(context.Context, provider.ExtractQuery) (provider.ExtractResult, error) {
			return provider.ExtractResult{Content: strings.Repeat("x", 20), JSON: jsontext.Value(`{"a":1}`)}, nil
		}}
		agg := extract.NewAggregator([]provider.ExtractProvider{stub}, time.Second, 0, 16)
		resp, err := agg.Extract(context.Background(), extract.Request{
			URLs:          []string{"https://example.com/page"},
			MaxTotalChars: 10,
		})
		if err != nil {
			t.Fatalf("Extract() error = %v", err)
		}
		if len(resp.Results) != 1 {
			t.Fatalf("response = %+v", resp)
		}
		got := resp.Results[0]
		if string(got.JSON) != `{"a":1}` || !json.Valid(got.JSON) || got.Content != "xxx" || !got.Truncated {
			t.Fatalf("result = %+v, want valid JSON kept and content truncated to remaining budget", got)
		}
	})

	t.Run("aggregate budget tracks JSON across results", func(t *testing.T) {
		t.Parallel()
		stub := &stubExtractProvider{name: "stub", fn: func(context.Context, provider.ExtractQuery) (provider.ExtractResult, error) {
			return provider.ExtractResult{JSON: jsontext.Value(`{"a":1}`)}, nil
		}}
		agg := extract.NewAggregator([]provider.ExtractProvider{stub}, time.Second, 0, 16)
		resp, err := agg.Extract(context.Background(), extract.Request{
			URLs:          []string{"https://example.com/one", "https://example.com/two"},
			MaxTotalChars: 14,
		})
		if err != nil {
			t.Fatalf("Extract() error = %v", err)
		}
		if len(resp.Results) != 2 {
			t.Fatalf("response = %+v", resp)
		}
		if string(resp.Results[0].JSON) != `{"a":1}` || resp.Results[0].Truncated {
			t.Fatalf("result[0] = %+v, want intact JSON within budget", resp.Results[0])
		}
		second := resp.Results[1]
		if len(second.JSON) != 0 || !second.Truncated ||
			!strings.Contains(strings.Join(second.Warnings, " "), "dropped JSON output") {
			t.Fatalf("result[1] = %+v, want JSON dropped after budget exhausted", second)
		}
	})
}

func TestMapSelectionFilterFailoverAndErrors(t *testing.T) {
	t.Parallel()
	const targetURL = "https://example.com/site"

	t.Run("defaults clamping pass through and result mapping", func(t *testing.T) {
		t.Parallel()
		stub := &stubMapProvider{name: "alpha", mapFn: func(context.Context, provider.MapQuery) ([]provider.MapResult, error) {
			return []provider.MapResult{{URL: "https://example.com/a", Title: "A", Description: "first"}}, nil
		}}
		agg := extract.NewAggregator([]provider.ExtractProvider{stub}, time.Second, 0, 16)
		resp, err := agg.Map(context.Background(), extract.MapRequest{
			URL:               " https://example.com/site#frag ",
			Query:             "docs",
			IncludeSubdomains: true,
			ForceFresh:        true,
		})
		if err != nil {
			t.Fatalf("Map() error = %v", err)
		}
		queries := stub.Queries()
		if len(queries) != 1 {
			t.Fatalf("queries = %d, want 1", len(queries))
		}
		q := queries[0]
		if q.URL != targetURL || q.Query != "docs" || q.MaxResults != 25 ||
			!q.IncludeSubdomains || !q.ForceFresh {
			t.Fatalf("map query = %+v, want defaults and pass-through flags", q)
		}
		want := []provider.MapResult{{URL: "https://example.com/a", Title: "A", Description: "first"}}
		if resp == nil || resp.URL != targetURL || resp.Provider != "alpha" || !slices.Equal(resp.Results, want) {
			t.Fatalf("response = %+v, want mapped result", resp)
		}
		if _, err := agg.Map(context.Background(), extract.MapRequest{URL: targetURL, MaxResults: 500}); err != nil {
			t.Fatalf("Map(clamped) error = %v", err)
		}
		queries = stub.Queries()
		if len(queries) != 2 || queries[1].MaxResults != 100 {
			t.Fatalf("clamped queries = %+v, want second call limit 100", queries)
		}
	})

	t.Run("empty results are a soft failure that tries the next map provider", func(t *testing.T) {
		t.Parallel()
		first := &stubMapProvider{name: "first", mapFn: func(context.Context, provider.MapQuery) ([]provider.MapResult, error) {
			return nil, nil
		}}
		second := &stubMapProvider{name: "second", mapFn: func(context.Context, provider.MapQuery) ([]provider.MapResult, error) {
			return []provider.MapResult{{URL: "https://example.com/page"}}, nil
		}}
		agg := extract.NewAggregator([]provider.ExtractProvider{first, second}, time.Second, 0, 16)
		resp, err := agg.Map(context.Background(), extract.MapRequest{URL: targetURL})
		if err != nil {
			t.Fatalf("Map() error = %v", err)
		}
		if resp == nil || resp.Provider != "second" || len(resp.Results) != 1 || resp.Results[0].URL != "https://example.com/page" {
			t.Fatalf("response = %+v, want second provider result", resp)
		}
		if len(first.Queries()) != 1 || len(second.Queries()) != 1 {
			t.Fatalf("calls first=%d second=%d, want both once", len(first.Queries()), len(second.Queries()))
		}
	})

	t.Run("all empty results return typed MapError attempts", func(t *testing.T) {
		t.Parallel()
		stub := &stubMapProvider{name: "alpha", mapFn: func(context.Context, provider.MapQuery) ([]provider.MapResult, error) {
			return nil, nil
		}}
		agg := extract.NewAggregator([]provider.ExtractProvider{stub}, time.Second, 0, 16)
		resp, err := agg.Map(context.Background(), extract.MapRequest{URL: targetURL})
		if resp != nil {
			t.Fatalf("response = %+v, want nil", resp)
		}
		var mapErr *extract.MapError
		if !errors.As(err, &mapErr) {
			t.Fatalf("error = %v, want *MapError", err)
		}
		if len(mapErr.Attempts) != 1 || mapErr.Attempts[0].Provider != "alpha" ||
			mapErr.Attempts[0].Code != provider.ErrorCodeNoContent ||
			!strings.Contains(err.Error(), "no usable in-scope URLs") {
			t.Fatalf("error = %v attempts=%+v", err, mapErr.Attempts)
		}
	})

	t.Run("map providers follow registry order independent of configured extract order", func(t *testing.T) {
		t.Parallel()
		firecrawlStub := &stubMapProvider{name: "firecrawl", mapFn: func(context.Context, provider.MapQuery) ([]provider.MapResult, error) {
			return []provider.MapResult{{URL: "https://example.com/from-firecrawl"}}, nil
		}}
		tavilyStub := &stubMapProvider{name: "tavily", mapFn: func(context.Context, provider.MapQuery) ([]provider.MapResult, error) {
			return []provider.MapResult{{URL: "https://example.com/from-tavily"}}, nil
		}}
		agg := extract.NewAggregator([]provider.ExtractProvider{tavilyStub, firecrawlStub}, time.Second, 0, 16)
		resp, err := agg.Map(context.Background(), extract.MapRequest{URL: targetURL})
		if err != nil {
			t.Fatalf("Map() error = %v", err)
		}
		if resp == nil || resp.Provider != "firecrawl" || len(resp.Results) != 1 || resp.Results[0].URL != "https://example.com/from-firecrawl" {
			t.Fatalf("response = %+v, want firecrawl first by registry order", resp)
		}
		if len(firecrawlStub.Queries()) != 1 || len(tavilyStub.Queries()) != 0 {
			t.Fatalf("calls firecrawl=%d tavily=%d, want firecrawl only", len(firecrawlStub.Queries()), len(tavilyStub.Queries()))
		}

		agg2 := extract.NewAggregator([]provider.ExtractProvider{tavilyStub, firecrawlStub}, time.Second, 0, 16)
		resp, err = agg2.Map(context.Background(), extract.MapRequest{
			URL:       targetURL,
			Providers: []string{"tavily", "firecrawl"},
		})
		if err != nil {
			t.Fatalf("Map(filtered) error = %v", err)
		}
		if resp == nil || resp.Provider != "firecrawl" {
			t.Fatalf("filtered response = %+v, want firecrawl first by registry order", resp)
		}
	})

	t.Run("map caps skip unsupported force_fresh providers", func(t *testing.T) {
		t.Parallel()
		tavilyStub := &stubMapProvider{name: "tavily"}
		agg := extract.NewAggregator([]provider.ExtractProvider{tavilyStub}, time.Second, 0, 16)
		resp, err := agg.Map(context.Background(), extract.MapRequest{URL: targetURL, ForceFresh: true})
		if resp != nil {
			t.Fatalf("response = %+v, want nil", resp)
		}
		var capErr *extract.CapabilityError
		if !errors.As(err, &capErr) || !strings.Contains(capErr.Message, "force_fresh") || !strings.Contains(capErr.Hint(), "firecrawl") {
			t.Fatalf("error = %v, want actionable capability error", err)
		}
		if len(tavilyStub.Queries()) != 0 {
			t.Fatalf("tavily calls = %d, want 0", len(tavilyStub.Queries()))
		}

		firecrawlStub := &stubMapProvider{name: "firecrawl"}
		agg2 := extract.NewAggregator([]provider.ExtractProvider{tavilyStub, firecrawlStub}, time.Second, 0, 16)
		resp, err = agg2.Map(context.Background(), extract.MapRequest{URL: targetURL, ForceFresh: true})
		if err != nil {
			t.Fatalf("Map(force fresh) error = %v", err)
		}
		if resp == nil || resp.Provider != "firecrawl" {
			t.Fatalf("response = %+v, want firecrawl", resp)
		}
		if len(tavilyStub.Queries()) != 0 || len(firecrawlStub.Queries()) != 1 || !firecrawlStub.Queries()[0].ForceFresh {
			t.Fatalf("queries tavily=%d firecrawl=%+v, want firecrawl force fresh only", len(tavilyStub.Queries()), firecrawlStub.Queries())
		}
	})

	t.Run("map caps reject include_subdomains on tavily and use firecrawl", func(t *testing.T) {
		t.Parallel()
		tavilyStub := &stubMapProvider{name: "tavily"}
		agg := extract.NewAggregator([]provider.ExtractProvider{tavilyStub}, time.Second, 0, 16)
		resp, err := agg.Map(context.Background(), extract.MapRequest{URL: targetURL, IncludeSubdomains: true})
		if resp != nil {
			t.Fatalf("response = %+v, want nil", resp)
		}
		var capErr *extract.CapabilityError
		if !errors.As(err, &capErr) || !strings.Contains(capErr.Message, "include_subdomains") || !strings.Contains(capErr.Hint(), "firecrawl") {
			t.Fatalf("error = %v, want actionable include_subdomains capability error", err)
		}
		if len(tavilyStub.Queries()) != 0 {
			t.Fatalf("tavily calls = %d, want 0", len(tavilyStub.Queries()))
		}

		resp, err = agg.Map(context.Background(), extract.MapRequest{
			URL:               targetURL,
			Provider:          "tavily",
			IncludeSubdomains: true,
		})
		if resp != nil {
			t.Fatalf("explicit response = %+v, want nil", resp)
		}
		var inv *extract.InvalidRequestError
		if !errors.As(err, &inv) || inv.Param != "include_subdomains" ||
			!strings.Contains(inv.Message, "include_subdomains") || !strings.Contains(inv.Hint(), "firecrawl") {
			t.Fatalf("explicit error = %v, want param include_subdomains capability error", err)
		}
		if len(tavilyStub.Queries()) != 0 {
			t.Fatalf("tavily calls after explicit = %d, want 0", len(tavilyStub.Queries()))
		}

		firecrawlStub := &stubMapProvider{name: "firecrawl"}
		agg2 := extract.NewAggregator([]provider.ExtractProvider{tavilyStub, firecrawlStub}, time.Second, 0, 16)
		resp, err = agg2.Map(context.Background(), extract.MapRequest{URL: targetURL, IncludeSubdomains: true})
		if err != nil {
			t.Fatalf("Map(include subdomains) error = %v", err)
		}
		if resp == nil || resp.Provider != "firecrawl" {
			t.Fatalf("response = %+v, want firecrawl", resp)
		}
		if len(tavilyStub.Queries()) != 0 || len(firecrawlStub.Queries()) != 1 || !firecrawlStub.Queries()[0].IncludeSubdomains {
			t.Fatalf("queries tavily=%d firecrawl=%+v, want firecrawl include_subdomains only", len(tavilyStub.Queries()), firecrawlStub.Queries())
		}
	})

	t.Run("map results are deduped and filtered to requested host scope", func(t *testing.T) {
		t.Parallel()
		stub := &stubMapProvider{name: "alpha", mapFn: func(context.Context, provider.MapQuery) ([]provider.MapResult, error) {
			return []provider.MapResult{
				{URL: "https://example.com/a#frag"},
				{URL: "https://example.com/a/"},
				{URL: "https://www.example.com/b", Title: "B"},
				{URL: "https://blog.example.com/c"},
				{URL: "https://external.test/d"},
				{URL: "not-a-url"},
			}, nil
		}}
		agg := extract.NewAggregator([]provider.ExtractProvider{stub}, time.Second, 0, 16)
		resp, err := agg.Map(context.Background(), extract.MapRequest{URL: targetURL})
		if err != nil {
			t.Fatalf("Map() error = %v", err)
		}
		want := []string{"https://example.com/a", "https://www.example.com/b"}
		if resp == nil || len(resp.Results) != len(want) {
			t.Fatalf("response = %+v, want %v", resp, want)
		}
		for i, url := range want {
			if resp.Results[i].URL != url {
				t.Fatalf("results[%d] = %+v, want %q", i, resp.Results[i], url)
			}
		}

		subResp, err := agg.Map(context.Background(), extract.MapRequest{URL: targetURL, IncludeSubdomains: true})
		if err != nil {
			t.Fatalf("Map(include subdomains) error = %v", err)
		}
		wantSub := []string{"https://example.com/a", "https://www.example.com/b", "https://blog.example.com/c"}
		if subResp == nil || len(subResp.Results) != len(wantSub) {
			t.Fatalf("subdomain response = %+v, want %v", subResp, wantSub)
		}
		for i, url := range wantSub {
			if subResp.Results[i].URL != url {
				t.Fatalf("subdomain results[%d] = %+v, want %q", i, subResp.Results[i], url)
			}
		}
	})

	t.Run("deduped map results return normalized URLs", func(t *testing.T) {
		t.Parallel()
		stub := &stubMapProvider{name: "alpha", mapFn: func(context.Context, provider.MapQuery) ([]provider.MapResult, error) {
			return []provider.MapResult{
				{URL: "https://EXAMPLE.com/a/?utm_source=news#frag", Title: "A"},
				{URL: "https://example.com/a/", Title: "duplicate"},
				{URL: "https://example.com/b/?b=2&a=1#top", Title: "B"},
			}, nil
		}}
		agg := extract.NewAggregator([]provider.ExtractProvider{stub}, time.Second, 0, 16)
		resp, err := agg.Map(context.Background(), extract.MapRequest{URL: targetURL})
		if err != nil {
			t.Fatalf("Map() error = %v", err)
		}
		want := []provider.MapResult{
			{URL: "https://example.com/a", Title: "A"},
			{URL: "https://example.com/b?a=1&b=2", Title: "B"},
		}
		if resp == nil || !slices.Equal(resp.Results, want) {
			t.Fatalf("response = %+v, want normalized deduped results %+v", resp, want)
		}
	})

	t.Run("www prefix is not stripped from dotless hosts", func(t *testing.T) {
		t.Parallel()
		stub := &stubMapProvider{name: "alpha", mapFn: func(context.Context, provider.MapQuery) ([]provider.MapResult, error) {
			return []provider.MapResult{
				{URL: "https://www.com/page"},
				{URL: "https://com/other"},
				{URL: "https://sub.www.com/deep"},
			}, nil
		}}
		agg := extract.NewAggregator([]provider.ExtractProvider{stub}, time.Second, 0, 16)
		resp, err := agg.Map(context.Background(), extract.MapRequest{URL: "https://www.com/site"})
		if err != nil {
			t.Fatalf("Map() error = %v", err)
		}
		if resp == nil || len(resp.Results) != 1 || resp.Results[0].URL != "https://www.com/page" {
			t.Fatalf("response = %+v, want only www.com result", resp)
		}
		subResp, err := agg.Map(context.Background(), extract.MapRequest{URL: "https://www.com/site", IncludeSubdomains: true})
		if err != nil {
			t.Fatalf("Map(include subdomains) error = %v", err)
		}
		wantSub := []string{"https://www.com/page", "https://sub.www.com/deep"}
		if subResp == nil || len(subResp.Results) != len(wantSub) {
			t.Fatalf("subdomain response = %+v, want %v", subResp, wantSub)
		}
		for i, want := range wantSub {
			if subResp.Results[i].URL != want {
				t.Fatalf("subdomain results[%d] = %+v, want %q", i, subResp.Results[i], want)
			}
		}
	})

	t.Run("out-of-scope results are a soft failure that falls through", func(t *testing.T) {
		t.Parallel()
		externalOnly := &stubMapProvider{name: "first", mapFn: func(context.Context, provider.MapQuery) ([]provider.MapResult, error) {
			return []provider.MapResult{{URL: "https://external.test/page"}}, nil
		}}
		fallback := &stubMapProvider{name: "second", mapFn: func(context.Context, provider.MapQuery) ([]provider.MapResult, error) {
			return []provider.MapResult{{URL: "https://example.com/ok"}}, nil
		}}
		agg := extract.NewAggregator([]provider.ExtractProvider{externalOnly, fallback}, time.Second, 0, 16)
		resp, err := agg.Map(context.Background(), extract.MapRequest{URL: targetURL})
		if err != nil {
			t.Fatalf("Map() error = %v", err)
		}
		if resp == nil || resp.Provider != "second" || len(resp.Results) != 1 || resp.Results[0].URL != "https://example.com/ok" {
			t.Fatalf("response = %+v, want fallback provider result", resp)
		}
	})

	t.Run("selection and filter", func(t *testing.T) {
		t.Parallel()
		tests := []struct {
			name         string
			req          extract.MapRequest
			wantProvider string
		}{
			{
				name:         "singular overrides plural filter",
				req:          extract.MapRequest{URL: targetURL, Provider: " ALPHA ", Providers: []string{"beta"}},
				wantProvider: "alpha",
			},
			{
				name:         "auto singular uses plural filter",
				req:          extract.MapRequest{URL: targetURL, Provider: "AUTO", Providers: []string{" BETA "}},
				wantProvider: "beta",
			},
			{
				name:         "empty singular uses plural filter case insensitively",
				req:          extract.MapRequest{URL: targetURL, Providers: []string{"Beta"}},
				wantProvider: "beta",
			},
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				alpha := &stubMapProvider{name: "alpha"}
				beta := &stubMapProvider{name: "beta"}
				gamma := &stubExtractProvider{name: "gamma"}
				agg := extract.NewAggregator([]provider.ExtractProvider{alpha, beta, gamma}, time.Second, 0, 16)
				resp, err := agg.Map(context.Background(), tc.req)
				if err != nil {
					t.Fatalf("Map() error = %v", err)
				}
				if resp == nil || resp.Provider != tc.wantProvider {
					t.Fatalf("response = %+v, want provider %q", resp, tc.wantProvider)
				}
				switch tc.wantProvider {
				case "alpha":
					if len(alpha.Queries()) != 1 || len(beta.Queries()) != 0 {
						t.Fatalf("alpha=%d beta=%d, want alpha only", len(alpha.Queries()), len(beta.Queries()))
					}
				case "beta":
					if len(alpha.Queries()) != 0 || len(beta.Queries()) != 1 {
						t.Fatalf("alpha=%d beta=%d, want beta only", len(alpha.Queries()), len(beta.Queries()))
					}
				}
				if gamma.CallCount() != 0 {
					t.Fatalf("gamma extract calls = %d, want 0", gamma.CallCount())
				}
			})
		}
	})

	t.Run("unknown and non-map providers", func(t *testing.T) {
		t.Parallel()
		tests := []struct {
			name     string
			req      extract.MapRequest
			wantName string
		}{
			{name: "unknown singular", req: extract.MapRequest{URL: targetURL, Provider: " NoPe "}, wantName: "nope"},
			{name: "unknown filter", req: extract.MapRequest{URL: targetURL, Providers: []string{" NoPe "}}, wantName: "nope"},
			{name: "non-map singular", req: extract.MapRequest{URL: targetURL, Provider: " gamma "}, wantName: "gamma"},
			{name: "non-map filter", req: extract.MapRequest{URL: targetURL, Providers: []string{"alpha", " GAMMA "}}, wantName: "gamma"},
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				alpha := &stubMapProvider{name: "alpha"}
				gamma := &stubExtractProvider{name: "gamma"}
				agg := extract.NewAggregator([]provider.ExtractProvider{alpha, gamma}, time.Second, 0, 16)
				resp, err := agg.Map(context.Background(), tc.req)
				if resp != nil {
					t.Fatalf("Map() response = %+v, want nil", resp)
				}
				var unknown *extract.UnknownProviderError
				if !errors.As(err, &unknown) || unknown.Name != tc.wantName {
					t.Fatalf("error = %v, want UnknownProviderError %q", err, tc.wantName)
				}
				if len(alpha.Queries()) != 0 || gamma.CallCount() != 0 {
					t.Fatalf("providers called: alpha=%d gamma=%d, want 0", len(alpha.Queries()), gamma.CallCount())
				}
			})
		}

		for _, provs := range [][]provider.ExtractProvider{
			nil,
			{&stubExtractProvider{name: "extract-only"}},
		} {
			agg := extract.NewAggregator(provs, time.Second, 0, 16)
			if _, err := agg.Map(context.Background(), extract.MapRequest{URL: targetURL}); !errors.Is(err, extract.ErrNoProviders) {
				t.Fatalf("providers=%d error = %v, want ErrNoProviders", len(provs), err)
			}
		}

		agg := extract.NewAggregator([]provider.ExtractProvider{&stubExtractProvider{name: "native"}}, time.Second, 0, 16)
		for _, req := range []extract.MapRequest{
			{URL: targetURL, Provider: "exa"},
			{URL: targetURL, Providers: []string{"exa"}},
		} {
			_, err := agg.Map(context.Background(), req)
			var unknown *extract.UnknownProviderError
			if !errors.As(err, &unknown) || !strings.Contains(err.Error(), "does not support map") ||
				strings.Contains(err.Error(), "not configured") {
				t.Fatalf("incompatible map provider error = %v", err)
			}
		}
	})

	t.Run("canceled chain returns context error instead of ErrNoProviders", func(t *testing.T) {
		t.Parallel()
		stub := &stubMapProvider{name: "alpha"}
		agg := extract.NewAggregator([]provider.ExtractProvider{stub}, time.Second, 0, 16)
		ctx := newCancelOnJoinContext()
		resp, err := agg.Map(ctx, extract.MapRequest{URL: targetURL})
		if resp != nil {
			t.Fatalf("Map() response = %+v, want nil", resp)
		}
		if !errors.Is(err, context.Canceled) || errors.Is(err, extract.ErrNoProviders) {
			t.Fatalf("Map() error = %v, want context.Canceled", err)
		}
		if len(stub.Queries()) != 0 {
			t.Fatalf("map provider calls = %d, want 0", len(stub.Queries()))
		}
	})

	t.Run("caller cancellation returns promptly during map", func(t *testing.T) {
		t.Parallel()
		entered := make(chan struct{}, 1)
		release := make(chan struct{})
		var releaseOnce sync.Once
		releaseFn := func() { releaseOnce.Do(func() { close(release) }) }
		defer releaseFn()
		stub := &stubMapProvider{name: "alpha", mapFn: func(context.Context, provider.MapQuery) ([]provider.MapResult, error) {
			entered <- struct{}{}
			<-release
			return nil, nil
		}}
		agg := extract.NewAggregator([]provider.ExtractProvider{stub}, time.Second, 0, 16)
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() {
			_, err := agg.Map(ctx, extract.MapRequest{URL: targetURL})
			done <- err
		}()
		select {
		case <-entered:
		case <-time.After(2 * time.Second):
			t.Fatal("map provider was not called")
		}
		cancel()
		select {
		case err := <-done:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("Map() error = %v, want context.Canceled", err)
			}
		case <-time.After(500 * time.Millisecond):
			t.Fatal("Map did not return promptly after cancellation")
		}
	})

	t.Run("invalid URL rejected before provider calls", func(t *testing.T) {
		t.Parallel()
		stub := &stubMapProvider{name: "alpha"}
		agg := extract.NewAggregator([]provider.ExtractProvider{stub}, time.Second, 0, 16)
		resp, err := agg.Map(context.Background(), extract.MapRequest{URL: "not-a-url"})
		if resp != nil {
			t.Fatalf("Map() response = %+v, want nil", resp)
		}
		var inv *extract.InvalidRequestError
		if !errors.As(err, &inv) || !strings.Contains(inv.Message, "invalid url") {
			t.Fatalf("error = %v, want InvalidRequestError", err)
		}
		if len(stub.Queries()) != 0 {
			t.Fatalf("map provider calls = %d, want 0", len(stub.Queries()))
		}
	})

	t.Run("failover to next map provider", func(t *testing.T) {
		t.Parallel()
		first := &stubMapProvider{name: "first", mapFn: func(context.Context, provider.MapQuery) ([]provider.MapResult, error) {
			return nil, &provider.HTTPError{Provider: "first", Status: http.StatusServiceUnavailable, Body: "down", Retryable: true}
		}}
		second := &stubMapProvider{name: "second", mapFn: func(context.Context, provider.MapQuery) ([]provider.MapResult, error) {
			return []provider.MapResult{{URL: "https://example.com/page"}}, nil
		}}
		agg := extract.NewAggregator([]provider.ExtractProvider{first, second}, time.Second, 0, 16)
		resp, err := agg.Map(context.Background(), extract.MapRequest{URL: targetURL})
		if err != nil {
			t.Fatalf("Map() error = %v", err)
		}
		if resp == nil || resp.Provider != "second" || len(resp.Results) != 1 || resp.Results[0].URL != "https://example.com/page" {
			t.Fatalf("response = %+v, want second provider result", resp)
		}
		if len(first.Queries()) != 1 || len(second.Queries()) != 1 {
			t.Fatalf("calls first=%d second=%d, want both once", len(first.Queries()), len(second.Queries()))
		}
	})

	t.Run("timeout failover", func(t *testing.T) {
		t.Parallel()
		slow := &stubMapProvider{name: "slow", mapFn: func(ctx context.Context, _ provider.MapQuery) ([]provider.MapResult, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		}}
		fast := &stubMapProvider{name: "fast"}
		agg := extract.NewAggregator([]provider.ExtractProvider{slow, fast}, 200*time.Millisecond, 0, 16)
		resp, err := agg.Map(context.Background(), extract.MapRequest{URL: targetURL})
		if err != nil {
			t.Fatalf("Map() error = %v", err)
		}
		if resp == nil || resp.Provider != "fast" {
			t.Fatalf("response = %+v, want fast provider after timeout", resp)
		}
	})

	t.Run("all providers fail returns sanitized MapError with attempts", func(t *testing.T) {
		t.Parallel()
		first := &stubMapProvider{name: "first", mapFn: func(context.Context, provider.MapQuery) ([]provider.MapResult, error) {
			return nil, errors.New("first failed\nline")
		}}
		second := &stubMapProvider{name: "second", mapFn: func(context.Context, provider.MapQuery) ([]provider.MapResult, error) {
			return nil, &provider.HTTPError{
				Provider:   "second",
				Status:     http.StatusTooManyRequests,
				Body:       "slow down",
				Retryable:  true,
				RetryAfter: 30 * time.Second,
			}
		}}
		agg := extract.NewAggregator([]provider.ExtractProvider{first, second}, time.Second, 0, 16)
		resp, err := agg.Map(context.Background(), extract.MapRequest{URL: targetURL})
		if resp != nil {
			t.Fatalf("Map() response = %+v, want nil", resp)
		}
		var mapErr *extract.MapError
		if !errors.As(err, &mapErr) {
			t.Fatalf("error = %v, want *extract.MapError", err)
		}
		if len(mapErr.Attempts) != 2 ||
			mapErr.Attempts[0].Provider != "first" ||
			mapErr.Attempts[1].Provider != "second" ||
			mapErr.Attempts[1].Code != provider.ErrorCodeRateLimited ||
			mapErr.Attempts[1].StatusCode != http.StatusTooManyRequests {
			t.Fatalf("attempts = %+v", mapErr.Attempts)
		}
		msg := err.Error()
		if !strings.Contains(msg, "all map providers failed") ||
			!strings.Contains(msg, "first") || !strings.Contains(msg, "second") ||
			strings.ContainsAny(msg, "\r\n\t") || !utf8.ValidString(msg) {
			t.Fatalf("message = %q, want sanitized summary with both failures", msg)
		}
		info := extract.ClassifyError(err)
		if info.Message != "all map providers failed for this URL" || info.Provider != "first,second" {
			t.Fatalf("ClassifyError = %+v, want map aggregate metadata", info)
		}
	})
}

func TestExtractTypedProviderErrors(t *testing.T) {
	t.Parallel()

	t.Run("mixed timeout and rate limit aggregate typed metadata and attempts", func(t *testing.T) {
		t.Parallel()
		const pageURL = "https://example.com/page"
		slow := &stubExtractProvider{name: "slow", fn: func(ctx context.Context, _ provider.ExtractQuery) (provider.ExtractResult, error) {
			<-ctx.Done()
			return provider.ExtractResult{}, ctx.Err()
		}}
		limited := &stubExtractProvider{name: "limited", fn: func(context.Context, provider.ExtractQuery) (provider.ExtractResult, error) {
			return provider.ExtractResult{}, &provider.HTTPError{
				Provider:   "limited",
				Status:     429,
				Body:       "too many requests",
				Retryable:  true,
				RetryAfter: 30 * time.Second,
			}
		}}
		agg := extract.NewAggregator([]provider.ExtractProvider{slow, limited}, 200*time.Millisecond, 0, 16)
		resp, err := agg.Extract(context.Background(), extract.Request{URLs: []string{pageURL}})
		if err != nil {
			t.Fatalf("Extract() top-level error = %v, want nil with per-URL error", err)
		}
		if len(resp.Results) != 0 || len(resp.Errors) != 1 {
			t.Fatalf("results=%+v errors=%+v, want one per-URL error", resp.Results, resp.Errors)
		}
		timeoutHint := "retry later or reduce scope (fewer results/URLs, lower depth)"
		rateLimitHint := "retry after 30s; keys rotate automatically and the client waits/retries when timeout budget allows"
		ue := resp.Errors[0]
		if ue.URL != pageURL || ue.Provider != "slow,limited" ||
			ue.Code != provider.ErrorCodeExtractFailed ||
			ue.Message != "all extraction providers failed for this URL" ||
			ue.Hint != timeoutHint+"; "+rateLimitHint ||
			!ue.Retryable || ue.RetryAfterSeconds != 30 || ue.StatusCode != 0 {
			t.Fatalf("Errors[0] = %+v", ue)
		}
		if !strings.Contains(ue.Error, "slow: request timed out") ||
			!strings.Contains(ue.Error, "limited: HTTP 429 rate limit exceeded") ||
			!strings.Contains(ue.Error, "retry after 30s") {
			t.Fatalf("Error = %q, want friendly per-provider failures", ue.Error)
		}
		wantAttempts := []provider.ErrorInfo{
			{
				Code:      provider.ErrorCodeTimeout,
				Provider:  "slow",
				Message:   "request timed out",
				Hint:      timeoutHint,
				Retryable: true,
				DocsURL:   provider.ErrorsDocsURL + "#timeout",
			},
			{
				Code:              provider.ErrorCodeRateLimited,
				Provider:          "limited",
				Message:           "HTTP 429 rate limit exceeded",
				Detail:            "too many requests",
				Hint:              rateLimitHint,
				Retryable:         true,
				RetryAfterSeconds: 30,
				StatusCode:        429,
				DocsURL:           provider.ErrorsDocsURL + "#rate_limited",
			},
		}
		if !slices.Equal(ue.Attempts, wantAttempts) {
			t.Fatalf("Attempts = %+v, want %+v", ue.Attempts, wantAttempts)
		}
	})

	t.Run("aggregate failure keeps minimum positive retry_after_seconds", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			name   string
			delays []time.Duration
		}{
			{name: "thirty_then_five", delays: []time.Duration{30 * time.Second, 5 * time.Second}},
			{name: "five_then_thirty", delays: []time.Duration{5 * time.Second, 30 * time.Second}},
			{name: "zero_then_five", delays: []time.Duration{0, 5 * time.Second}},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				providers := make([]provider.ExtractProvider, len(tc.delays))
				for i, delay := range tc.delays {
					providers[i] = &stubExtractProvider{
						name: fmt.Sprintf("limited%d", i),
						fn: func(context.Context, provider.ExtractQuery) (provider.ExtractResult, error) {
							return provider.ExtractResult{}, &provider.HTTPError{
								Provider:   "limited",
								Status:     http.StatusTooManyRequests,
								Body:       "too many requests",
								Retryable:  true,
								RetryAfter: delay,
							}
						},
					}
				}
				agg := extract.NewAggregator(providers, time.Second, 0, 16)
				resp, err := agg.Extract(context.Background(), extract.Request{URLs: []string{"https://example.com/page"}})
				if err != nil {
					t.Fatalf("Extract() top-level error = %v, want nil with per-URL error", err)
				}
				if len(resp.Errors) != 1 {
					t.Fatalf("errors = %+v, want one per-URL error", resp.Errors)
				}
				if got := resp.Errors[0].RetryAfterSeconds; got != 5 {
					t.Fatalf("RetryAfterSeconds = %d, want minimum positive 5", got)
				}
				aggregated := extract.ClassifyError(&extract.ProviderFailuresError{Failures: resp.Errors[0].Attempts})
				if aggregated.RetryAfterSeconds != 5 {
					t.Fatalf("ClassifyError RetryAfterSeconds = %d, want 5", aggregated.RetryAfterSeconds)
				}
			})
		}
	})

	t.Run("quality rejection yields no_usable_content and hint", func(t *testing.T) {
		t.Parallel()
		anti := &stubExtractProvider{name: "anti", fn: func(context.Context, provider.ExtractQuery) (provider.ExtractResult, error) {
			return provider.ExtractResult{Content: antiBotExtractContent}, nil
		}}
		agg := extract.NewAggregator([]provider.ExtractProvider{anti}, time.Second, 0, 16)
		resp, err := agg.Extract(context.Background(), extract.Request{URLs: []string{"https://example.com/page"}})
		if err != nil {
			t.Fatalf("Extract() top-level error = %v, want nil with per-URL error", err)
		}
		if len(resp.Results) != 0 || len(resp.Errors) != 1 {
			t.Fatalf("results=%+v errors=%+v, want one per-URL error", resp.Results, resp.Errors)
		}
		wantHint := "try another provider/URL or force_fresh; anti-bot, empty, and too-short pages are rejected"
		ue := resp.Errors[0]
		if ue.Code != provider.ErrorCodeNoContent ||
			ue.Message != "all extraction providers failed for this URL" ||
			ue.Provider != "anti" || ue.Hint != wantHint ||
			ue.Retryable || ue.RetryAfterSeconds != 0 || ue.StatusCode != 0 {
			t.Fatalf("Errors[0] = %+v", ue)
		}
		wantAttempts := []provider.ErrorInfo{
			{
				Code:     provider.ErrorCodeNoContent,
				Provider: "anti",
				Message:  "low quality content rejected: cloudflare challenge",
				Hint:     wantHint,
			},
		}
		if !slices.Equal(ue.Attempts, wantAttempts) {
			t.Fatalf("Attempts = %+v, want %+v", ue.Attempts, wantAttempts)
		}
		if !strings.Contains(ue.Error, "low quality content rejected: cloudflare challenge") ||
			!strings.Contains(ue.Error, wantHint) {
			t.Fatalf("Error = %q, want quality rejection with hint", ue.Error)
		}
	})
}

type extractLogCapture struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (c *extractLogCapture) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.Write(p)
}

func (c *extractLogCapture) String() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.String()
}

func newExtractLogCapture() (*slog.Logger, *extractLogCapture) {
	capture := &extractLogCapture{}
	return slog.New(slog.NewJSONHandler(capture, &slog.HandlerOptions{Level: slog.LevelDebug})), capture
}

func extractLogRecords(t *testing.T, capture *extractLogCapture) []map[string]any {
	t.Helper()
	raw := capture.String()
	records := make([]map[string]any, 0)
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var rec map[string]any
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("unmarshal log line %q: %v", line, err)
		}
		records = append(records, rec)
	}
	return records
}

func requireExtractLogRecord(t *testing.T, records []map[string]any, msg string) map[string]any {
	t.Helper()
	for _, rec := range records {
		if rec["msg"] == msg {
			return rec
		}
	}
	t.Fatalf("log record %q not found in %v", msg, records)
	return nil
}

func extractLogString(t *testing.T, rec map[string]any, key string) string {
	t.Helper()
	value, ok := rec[key]
	if !ok {
		t.Fatalf("log field %q missing from %v", key, rec)
	}
	text, ok := value.(string)
	if !ok {
		t.Fatalf("log field %q = %#v, want string", key, value)
	}
	return text
}

func extractLogNumber(t *testing.T, rec map[string]any, key string) float64 {
	t.Helper()
	value, ok := rec[key]
	if !ok {
		t.Fatalf("log field %q missing from %v", key, rec)
	}
	number, ok := value.(float64)
	if !ok {
		t.Fatalf("log field %q = %#v, want number", key, value)
	}
	return number
}

func extractLogBool(t *testing.T, rec map[string]any, key string) bool {
	t.Helper()
	value, ok := rec[key]
	if !ok {
		t.Fatalf("log field %q missing from %v", key, rec)
	}
	flag, ok := value.(bool)
	if !ok {
		t.Fatalf("log field %q = %#v, want bool", key, value)
	}
	return flag
}

func TestExtractAndMapPrivateURLPreflight(t *testing.T) {
	t.Parallel()

	nonPublicURLs := []string{
		"http://127.0.0.1/",
		"http://127.1.2.3/",
		"http://[::1]/",
		"http://10.0.0.1/",
		"http://172.16.0.1/",
		"http://192.168.1.1/",
		"http://169.254.169.254/",
		"http://0.0.0.0/",
		"http://[::]/",
		"http://224.0.0.1/",
		"http://[fc00::1]/",
		"http://[fd12::1]/",
		"http://[fe80::1]/",
		"http://[ff02::1]/",
		"http://[::ffff:127.0.0.1]/",
		"http://localhost/",
		"http://LOCALHOST./",
		"http://api.localhost/",
		"http://deep.api.LOCALHOST./",
	}

	t.Run("extract rejects non-public targets before provider calls", func(t *testing.T) {
		t.Parallel()
		for _, target := range nonPublicURLs {
			t.Run(target, func(t *testing.T) {
				t.Parallel()
				stub := &stubExtractProvider{name: "stub"}
				agg := extract.NewAggregator([]provider.ExtractProvider{stub}, time.Second, 0, 16)
				resp, err := agg.Extract(context.Background(), extract.Request{URLs: []string{target}})
				if resp != nil {
					t.Fatalf("Extract() response = %+v, want nil", resp)
				}
				var inv *extract.InvalidRequestError
				if !errors.As(err, &inv) {
					t.Fatalf("Extract() error = %v, want *InvalidRequestError", err)
				}
				if inv.Param != "urls" || inv.Message == "" ||
					!strings.Contains(inv.Hint(), "public") || !strings.Contains(inv.Hint(), "TRELLIS_ALLOW_PRIVATE_IPS") {
					t.Fatalf("Extract() error = %+v, want param urls and actionable public URL hint", inv)
				}
				if stub.CallCount() != 0 {
					t.Fatalf("provider calls = %d, want 0", stub.CallCount())
				}

				_, oneErr := agg.ExtractOne(context.Background(), target, extract.ExtractOptions{})
				var oneInv *extract.InvalidRequestError
				if !errors.As(oneErr, &oneInv) || oneInv.Param != "url" {
					t.Fatalf("ExtractOne() error = %v, want param url InvalidRequestError", oneErr)
				}
				if stub.CallCount() != 0 {
					t.Fatalf("provider calls after ExtractOne = %d, want 0", stub.CallCount())
				}
			})
		}
	})

	t.Run("extract allows public targets by default", func(t *testing.T) {
		t.Parallel()
		for _, target := range []string{"https://example.com/page", "http://93.184.216.34/page"} {
			stub := &stubExtractProvider{name: "stub"}
			agg := extract.NewAggregator([]provider.ExtractProvider{stub}, time.Second, 0, 16)
			resp, err := agg.Extract(context.Background(), extract.Request{URLs: []string{target}})
			if err != nil {
				t.Fatalf("Extract(%q) error = %v", target, err)
			}
			if len(resp.Results) != 1 || len(resp.Errors) != 0 || stub.CallCount() != 1 {
				t.Fatalf("Extract(%q) response = %+v calls=%d, want one result", target, resp, stub.CallCount())
			}
		}
	})

	t.Run("extract allows private targets when enabled", func(t *testing.T) {
		t.Parallel()
		for _, target := range []string{"http://127.0.0.1/page", "http://localhost/page", "http://[::1]/page"} {
			stub := &stubExtractProvider{name: "stub"}
			agg := extract.NewAggregator([]provider.ExtractProvider{stub}, time.Second, 0, 16)
			agg.SetAllowPrivateIPs(true)
			resp, err := agg.Extract(context.Background(), extract.Request{URLs: []string{target}})
			if err != nil {
				t.Fatalf("Extract(%q) error = %v", target, err)
			}
			if len(resp.Results) != 1 || len(resp.Errors) != 0 || stub.CallCount() != 1 {
				t.Fatalf("Extract(%q) response = %+v calls=%d, want one result", target, resp, stub.CallCount())
			}
		}
	})

	t.Run("map rejects non-public targets before provider calls", func(t *testing.T) {
		t.Parallel()
		for _, target := range []string{
			"http://127.0.0.1/site",
			"http://[::1]/site",
			"http://localhost/site",
			"http://sub.localhost/site",
			"http://10.0.0.1/site",
		} {
			stub := &stubMapProvider{name: "alpha"}
			agg := extract.NewAggregator([]provider.ExtractProvider{stub}, time.Second, 0, 16)
			resp, err := agg.Map(context.Background(), extract.MapRequest{URL: target})
			if resp != nil {
				t.Fatalf("Map(%q) response = %+v, want nil", target, resp)
			}
			var inv *extract.InvalidRequestError
			if !errors.As(err, &inv) {
				t.Fatalf("Map(%q) error = %v, want *InvalidRequestError", target, err)
			}
			if inv.Param != "url" || inv.Message == "" ||
				!strings.Contains(inv.Hint(), "public") || !strings.Contains(inv.Hint(), "TRELLIS_ALLOW_PRIVATE_IPS") {
				t.Fatalf("Map(%q) error = %+v, want param url and actionable public URL hint", target, inv)
			}
			if len(stub.Queries()) != 0 {
				t.Fatalf("Map(%q) provider calls = %d, want 0", target, len(stub.Queries()))
			}
		}
	})

	t.Run("map allows private targets when enabled", func(t *testing.T) {
		t.Parallel()
		stub := &stubMapProvider{name: "alpha"}
		agg := extract.NewAggregator([]provider.ExtractProvider{stub}, time.Second, 0, 16)
		agg.SetAllowPrivateIPs(true)
		resp, err := agg.Map(context.Background(), extract.MapRequest{URL: "http://127.0.0.1/site"})
		if err != nil {
			t.Fatalf("Map() error = %v", err)
		}
		if resp == nil || resp.Provider != "alpha" || len(resp.Results) != 1 || len(stub.Queries()) != 1 {
			t.Fatalf("Map() response = %+v calls=%d, want private target result", resp, len(stub.Queries()))
		}
	})
}

func TestExtractAndMapAttemptLogging(t *testing.T) {
	t.Parallel()

	t.Run("extract_failure_warns", func(t *testing.T) {
		t.Parallel()
		const targetURL = "https://secret.example/page?token=abc"
		stub := &stubExtractProvider{name: "firecrawl", fn: func(context.Context, provider.ExtractQuery) (provider.ExtractResult, error) {
			return provider.ExtractResult{}, &provider.HTTPError{
				Provider:   "firecrawl",
				Status:     http.StatusTooManyRequests,
				Body:       "slow down",
				Retryable:  true,
				RetryAfter: 7 * time.Second,
			}
		}}
		agg := extract.NewAggregator([]provider.ExtractProvider{stub}, time.Second, 0, 16)
		logger, logs := newExtractLogCapture()
		agg.SetLogger(logger)
		ctx := reqid.With(context.Background(), "extract-req-1")
		resp, err := agg.Extract(ctx, extract.Request{URLs: []string{targetURL}})
		if err != nil {
			t.Fatalf("Extract() error = %v, want per-URL failure response", err)
		}
		if resp == nil || len(resp.Errors) != 1 {
			t.Fatalf("response = %+v, want one per-URL error", resp)
		}
		rec := requireExtractLogRecord(t, extractLogRecords(t, logs), "extract provider attempt failed")
		if got := extractLogString(t, rec, "level"); got != "WARN" {
			t.Errorf("level = %q, want WARN", got)
		}
		if got := extractLogString(t, rec, "provider"); got != "firecrawl" {
			t.Errorf("provider = %q, want firecrawl", got)
		}
		if got := extractLogString(t, rec, "error_code"); got != string(provider.ErrorCodeRateLimited) {
			t.Errorf("error_code = %q, want rate_limited", got)
		}
		if got := extractLogNumber(t, rec, "status_code"); got != http.StatusTooManyRequests {
			t.Errorf("status_code = %v, want 429", got)
		}
		if !extractLogBool(t, rec, "retryable") {
			t.Error("retryable = false, want true")
		}
		if got := extractLogNumber(t, rec, "latency_ms"); got < 0 {
			t.Errorf("latency_ms = %v, want >= 0", got)
		}
		if got := extractLogNumber(t, rec, "retry_after_seconds"); got != 7 {
			t.Errorf("retry_after_seconds = %v, want 7", got)
		}
		if got := extractLogString(t, rec, "error"); !strings.Contains(got, "HTTP 429 rate limit exceeded") {
			t.Errorf("error = %q, want rate limit message", got)
		}
		if got := extractLogString(t, rec, "request_id"); got != "extract-req-1" {
			t.Errorf("request_id = %q, want extract-req-1", got)
		}
		if raw := logs.String(); strings.Contains(raw, "secret.example") || strings.Contains(raw, "token=abc") {
			t.Errorf("extract logs leaked URL: %s", raw)
		}
	})

	t.Run("extract_no_content_debugs", func(t *testing.T) {
		t.Parallel()
		stub := &stubExtractProvider{name: "first", fn: func(context.Context, provider.ExtractQuery) (provider.ExtractResult, error) {
			return provider.ExtractResult{}, &provider.HTTPError{Provider: "first", Body: "empty content"}
		}}
		agg := extract.NewAggregator([]provider.ExtractProvider{stub}, time.Second, 0, 16)
		logger, logs := newExtractLogCapture()
		agg.SetLogger(logger)
		ctx := reqid.With(context.Background(), "extract-req-2")
		resp, err := agg.Extract(ctx, extract.Request{URLs: []string{"https://example.com/empty"}})
		if err != nil {
			t.Fatalf("Extract() error = %v, want per-URL failure response", err)
		}
		if resp == nil || len(resp.Errors) != 1 {
			t.Fatalf("response = %+v, want one per-URL error", resp)
		}
		rec := requireExtractLogRecord(t, extractLogRecords(t, logs), "extract provider attempt failed")
		if got := extractLogString(t, rec, "level"); got != "DEBUG" {
			t.Errorf("level = %q, want DEBUG", got)
		}
		if got := extractLogString(t, rec, "error_code"); got != string(provider.ErrorCodeNoContent) {
			t.Errorf("error_code = %q, want no_content", got)
		}
		if got := extractLogString(t, rec, "request_id"); got != "extract-req-2" {
			t.Errorf("request_id = %q, want extract-req-2", got)
		}
	})

	t.Run("map_failure_warns", func(t *testing.T) {
		t.Parallel()
		const targetURL = "https://secret-site.example/docs"
		stub := &stubMapProvider{name: "firecrawl", mapFn: func(context.Context, provider.MapQuery) ([]provider.MapResult, error) {
			return nil, &provider.HTTPError{
				Provider:  "firecrawl",
				Status:    http.StatusServiceUnavailable,
				Body:      "down",
				Retryable: true,
			}
		}}
		agg := extract.NewAggregator([]provider.ExtractProvider{stub}, time.Second, 0, 16)
		logger, logs := newExtractLogCapture()
		agg.SetLogger(logger)
		ctx := reqid.With(context.Background(), "map-req-1")
		resp, err := agg.Map(ctx, extract.MapRequest{URL: targetURL})
		if err == nil {
			t.Fatal("Map() error = nil, want failure")
		}
		if resp != nil {
			t.Fatalf("response = %+v, want nil", resp)
		}
		rec := requireExtractLogRecord(t, extractLogRecords(t, logs), "map provider attempt failed")
		if got := extractLogString(t, rec, "level"); got != "WARN" {
			t.Errorf("level = %q, want WARN", got)
		}
		if got := extractLogString(t, rec, "provider"); got != "firecrawl" {
			t.Errorf("provider = %q, want firecrawl", got)
		}
		if got := extractLogString(t, rec, "error_code"); got != string(provider.ErrorCodeUpstreamUnavailable) {
			t.Errorf("error_code = %q, want upstream_unavailable", got)
		}
		if got := extractLogNumber(t, rec, "status_code"); got != http.StatusServiceUnavailable {
			t.Errorf("status_code = %v, want 503", got)
		}
		if !extractLogBool(t, rec, "retryable") {
			t.Error("retryable = false, want true")
		}
		if got := extractLogNumber(t, rec, "latency_ms"); got < 0 {
			t.Errorf("latency_ms = %v, want >= 0", got)
		}
		if got := extractLogString(t, rec, "error"); !strings.Contains(got, "temporarily unavailable") {
			t.Errorf("error = %q, want upstream unavailable message", got)
		}
		if got := extractLogString(t, rec, "request_id"); got != "map-req-1" {
			t.Errorf("request_id = %q, want map-req-1", got)
		}
		if raw := logs.String(); strings.Contains(raw, "secret-site.example") {
			t.Errorf("map logs leaked URL: %s", raw)
		}
	})

	t.Run("map_no_results_debugs", func(t *testing.T) {
		t.Parallel()
		stub := &stubMapProvider{name: "firecrawl", mapFn: func(context.Context, provider.MapQuery) ([]provider.MapResult, error) {
			return nil, nil
		}}
		agg := extract.NewAggregator([]provider.ExtractProvider{stub}, time.Second, 0, 16)
		logger, logs := newExtractLogCapture()
		agg.SetLogger(logger)
		ctx := reqid.With(context.Background(), "map-req-2")
		_, err := agg.Map(ctx, extract.MapRequest{URL: "https://example.com/site"})
		if err == nil {
			t.Fatal("Map() error = nil, want failure")
		}
		rec := requireExtractLogRecord(t, extractLogRecords(t, logs), "map provider attempt failed")
		if got := extractLogString(t, rec, "level"); got != "DEBUG" {
			t.Errorf("level = %q, want DEBUG", got)
		}
		if got := extractLogString(t, rec, "error_code"); got != string(provider.ErrorCodeNoContent) {
			t.Errorf("error_code = %q, want no_content", got)
		}
		if got := extractLogString(t, rec, "error"); !strings.Contains(got, "no usable in-scope URLs") {
			t.Errorf("error = %q, want map no usable URLs message", got)
		}
		if got := extractLogString(t, rec, "request_id"); got != "map-req-2" {
			t.Errorf("request_id = %q, want map-req-2", got)
		}
	})
}

func TestExtractConfiguredPredicateSkipsUnconfigured(t *testing.T) {
	t.Parallel()
	const pageURL = "https://example.com/page"

	newStub := func(name string, calls *atomic.Int32) *stubExtractProvider {
		return &stubExtractProvider{name: name, fn: func(_ context.Context, q provider.ExtractQuery) (provider.ExtractResult, error) {
			calls.Add(1)
			return provider.ExtractResult{URL: q.URL, Content: goodExtractContent}, nil
		}}
	}

	t.Run("auto skips unconfigured providers without health errors", func(t *testing.T) {
		t.Parallel()
		var fireCalls, tavCalls, nativeCalls atomic.Int32
		fire := newStub("firecrawl", &fireCalls)
		tav := newStub("tavily", &tavCalls)
		nativeStub := newStub("native", &nativeCalls)
		tracker := health.NewTracker()
		agg := extract.NewAggregator([]provider.ExtractProvider{fire, tav, nativeStub}, time.Second, 0, 16)
		agg.SetConfigured(func(name string) bool { return name == "native" })
		agg.SetHealthTracker(tracker)
		resp, err := agg.Extract(context.Background(), extract.Request{URLs: []string{pageURL}})
		if err != nil {
			t.Fatalf("Extract() error = %v", err)
		}
		if len(resp.Errors) != 0 || len(resp.Results) != 1 || resp.Results[0].Provider != "native" {
			t.Fatalf("response = %+v, want only native result", resp)
		}
		if fireCalls.Load() != 0 || tavCalls.Load() != 0 || nativeCalls.Load() != 1 {
			t.Fatalf("calls firecrawl=%d tavily=%d native=%d, want 0/0/1", fireCalls.Load(), tavCalls.Load(), nativeCalls.Load())
		}
		snap := tracker.Snapshot()
		for _, name := range []string{"firecrawl", "tavily"} {
			if _, ok := snap[name]; ok {
				t.Fatalf("health tracker recorded unconfigured %s: %+v", name, snap)
			}
			details := tracker.Details(name)
			if details.TotalRequests != 0 || details.ErrorCount != 0 || details.LastError != "" {
				t.Fatalf("%s health details = %+v, want zero", name, details)
			}
		}
	})

	t.Run("explicit unconfigured provider returns not configured", func(t *testing.T) {
		t.Parallel()
		var fireCalls, tavCalls, nativeCalls atomic.Int32
		fire := newStub("firecrawl", &fireCalls)
		tav := newStub("tavily", &tavCalls)
		nativeStub := newStub("native", &nativeCalls)
		agg := extract.NewAggregator([]provider.ExtractProvider{fire, tav, nativeStub}, time.Second, 0, 16)
		agg.SetConfigured(func(name string) bool { return name == "native" })
		resp, err := agg.Extract(context.Background(), extract.Request{URLs: []string{pageURL}, Provider: "firecrawl"})
		if resp != nil {
			t.Fatalf("Extract() response = %+v, want nil", resp)
		}
		var capErr *extract.CapabilityError
		if !errors.As(err, &capErr) || !errors.Is(err, extract.ErrNoProviders) ||
			!strings.Contains(err.Error(), "not configured") || strings.Contains(err.Error(), "unknown") {
			t.Fatalf("Extract() error = %v, want unconfigured capability error", err)
		}
		if fireCalls.Load() != 0 || tavCalls.Load() != 0 || nativeCalls.Load() != 0 {
			t.Fatalf("calls firecrawl=%d tavily=%d native=%d, want 0", fireCalls.Load(), tavCalls.Load(), nativeCalls.Load())
		}
	})

	t.Run("enabling a provider routes auto extraction to it", func(t *testing.T) {
		t.Parallel()
		var fireCalls, tavCalls, nativeCalls atomic.Int32
		fire := newStub("firecrawl", &fireCalls)
		tav := newStub("tavily", &tavCalls)
		nativeStub := newStub("native", &nativeCalls)
		agg := extract.NewAggregator([]provider.ExtractProvider{fire, tav, nativeStub}, time.Second, 0, 16)
		agg.SetConfigured(func(name string) bool { return name == "firecrawl" || name == "native" })
		res, err := agg.ExtractOne(context.Background(), pageURL, extract.ExtractOptions{})
		if err != nil {
			t.Fatalf("ExtractOne() error = %v", err)
		}
		if res.Provider != "firecrawl" {
			t.Fatalf("Provider = %q, want firecrawl", res.Provider)
		}
		if fireCalls.Load() != 1 || tavCalls.Load() != 0 || nativeCalls.Load() != 0 {
			t.Fatalf("calls firecrawl=%d tavily=%d native=%d, want 1/0/0", fireCalls.Load(), tavCalls.Load(), nativeCalls.Load())
		}
	})

	t.Run("filter rejects unconfigured and uses configured", func(t *testing.T) {
		t.Parallel()
		var fireCalls, tavCalls, nativeCalls atomic.Int32
		fire := newStub("firecrawl", &fireCalls)
		tav := newStub("tavily", &tavCalls)
		nativeStub := newStub("native", &nativeCalls)
		agg := extract.NewAggregator([]provider.ExtractProvider{fire, tav, nativeStub}, time.Second, 0, 16)
		agg.SetConfigured(func(name string) bool { return name == "tavily" || name == "native" })
		ctx := context.Background()
		if resp, err := agg.Extract(ctx, extract.Request{URLs: []string{pageURL}, Providers: []string{"firecrawl"}}); resp != nil {
			t.Fatalf("Extract() response = %+v, want nil", resp)
		} else {
			var capErr *extract.CapabilityError
			if !errors.As(err, &capErr) || !errors.Is(err, extract.ErrNoProviders) ||
				!strings.Contains(err.Error(), "not configured") || strings.Contains(err.Error(), "unknown") {
				t.Fatalf("Extract(filter) error = %v, want unconfigured capability error", err)
			}
		}
		_, err := agg.ExtractOne(ctx, pageURL, extract.ExtractOptions{Providers: []string{"firecrawl"}})
		var capErr *extract.CapabilityError
		if !errors.As(err, &capErr) || !errors.Is(err, extract.ErrNoProviders) || !strings.Contains(err.Error(), "not configured") {
			t.Fatalf("ExtractOne(filter) error = %v, want unconfigured capability error", err)
		}
		if fireCalls.Load() != 0 || tavCalls.Load() != 0 || nativeCalls.Load() != 0 {
			t.Fatalf("calls after rejected filters firecrawl=%d tavily=%d native=%d, want 0", fireCalls.Load(), tavCalls.Load(), nativeCalls.Load())
		}
		resp, err := agg.Extract(ctx, extract.Request{URLs: []string{pageURL}, Providers: []string{"tavily"}})
		if err != nil {
			t.Fatalf("Extract(configured filter) error = %v", err)
		}
		if len(resp.Results) != 1 || resp.Results[0].Provider != "tavily" {
			t.Fatalf("response = %+v, want tavily result", resp)
		}
		res, err := agg.ExtractOne(ctx, pageURL, extract.ExtractOptions{Providers: []string{" TAVILY "}})
		if err != nil {
			t.Fatalf("ExtractOne(configured filter) error = %v", err)
		}
		if res.Provider != "tavily" {
			t.Fatalf("Provider = %q, want tavily", res.Provider)
		}
		if fireCalls.Load() != 0 || tavCalls.Load() != 2 || nativeCalls.Load() != 0 {
			t.Fatalf("calls firecrawl=%d tavily=%d native=%d, want 0/2/0", fireCalls.Load(), tavCalls.Load(), nativeCalls.Load())
		}
	})

	t.Run("all unconfigured without native returns ErrNoProviders", func(t *testing.T) {
		t.Parallel()
		var fireCalls, tavCalls atomic.Int32
		fire := newStub("firecrawl", &fireCalls)
		tav := newStub("tavily", &tavCalls)
		agg := extract.NewAggregator([]provider.ExtractProvider{fire, tav}, time.Second, 0, 16)
		agg.SetConfigured(func(string) bool { return false })
		ctx := context.Background()
		if resp, err := agg.Extract(ctx, extract.Request{URLs: []string{pageURL}}); resp != nil || !errors.Is(err, extract.ErrNoProviders) {
			t.Fatalf("Extract() = %+v, %v; want ErrNoProviders", resp, err)
		}
		if _, err := agg.ExtractOne(ctx, pageURL, extract.ExtractOptions{}); !errors.Is(err, extract.ErrNoProviders) {
			t.Fatalf("ExtractOne() error = %v, want ErrNoProviders", err)
		}
		if fireCalls.Load() != 0 || tavCalls.Load() != 0 {
			t.Fatalf("calls firecrawl=%d tavily=%d, want 0", fireCalls.Load(), tavCalls.Load())
		}
	})

	t.Run("configured provider with disabled keys surfaces typed error", func(t *testing.T) {
		t.Parallel()
		var calls atomic.Int32
		fire := &stubExtractProvider{name: "firecrawl", fn: func(context.Context, provider.ExtractQuery) (provider.ExtractResult, error) {
			calls.Add(1)
			return provider.ExtractResult{}, fmt.Errorf("firecrawl: %w", provider.ErrNoKeys)
		}}
		agg := extract.NewAggregator([]provider.ExtractProvider{fire}, time.Second, 0, 16)
		agg.SetConfigured(func(name string) bool { return name == "firecrawl" })
		_, err := agg.ExtractOne(context.Background(), pageURL, extract.ExtractOptions{})
		if err == nil {
			t.Fatal("ExtractOne() error = nil, want typed provider failure")
		}
		var failures *extract.ProviderFailuresError
		if !errors.As(err, &failures) || len(failures.Failures) != 1 ||
			failures.Failures[0].Provider != "firecrawl" ||
			failures.Failures[0].Code != provider.ErrorCodeNotConfigured {
			t.Fatalf("ExtractOne() error = %v, want firecrawl not_configured failure", err)
		}
		if calls.Load() != 1 {
			t.Fatalf("firecrawl calls = %d, want 1", calls.Load())
		}
		if info := extract.ClassifyError(err); info.Code != provider.ErrorCodeNotConfigured {
			t.Fatalf("ClassifyError() = %+v, want not_configured", info)
		}
	})
}

func TestMapConfiguredPredicate(t *testing.T) {
	t.Parallel()
	const targetURL = "https://example.com/site"

	var enabled sync.Map
	setEnabled := func(name string, on bool) { enabled.Store(name, on) }
	isConfigured := func(name string) bool {
		v, ok := enabled.Load(name)
		return ok && v.(bool)
	}

	firecrawl := &stubMapProvider{name: "firecrawl", mapFn: func(context.Context, provider.MapQuery) ([]provider.MapResult, error) {
		return []provider.MapResult{{URL: "https://example.com/from-firecrawl"}}, nil
	}}
	tavily := &stubMapProvider{name: "tavily", mapFn: func(context.Context, provider.MapQuery) ([]provider.MapResult, error) {
		return []provider.MapResult{{URL: "https://example.com/from-tavily"}}, nil
	}}
	agg := extract.NewAggregator([]provider.ExtractProvider{firecrawl, tavily}, time.Second, 0, 16)
	agg.SetConfigured(isConfigured)
	ctx := context.Background()

	setEnabled("firecrawl", false)
	setEnabled("tavily", false)

	if resp, err := agg.Map(ctx, extract.MapRequest{URL: targetURL}); resp != nil || !errors.Is(err, extract.ErrNoProviders) {
		t.Fatalf("Map(all unconfigured) = %+v, %v; want ErrNoProviders", resp, err)
	}
	for _, req := range []extract.MapRequest{
		{URL: targetURL, Provider: "firecrawl"},
		{URL: targetURL, Providers: []string{"firecrawl"}},
		{URL: targetURL, Providers: []string{"firecrawl", "tavily"}},
	} {
		resp, err := agg.Map(ctx, req)
		if resp != nil {
			t.Fatalf("Map(%+v) response = %+v, want nil", req, resp)
		}
		var capErr *extract.CapabilityError
		if !errors.As(err, &capErr) || !errors.Is(err, extract.ErrNoProviders) ||
			!strings.Contains(err.Error(), "not configured") || strings.Contains(err.Error(), "unknown") {
			t.Fatalf("Map(%+v) error = %v, want unconfigured capability error", req, err)
		}
	}
	if len(firecrawl.Queries()) != 0 || len(tavily.Queries()) != 0 {
		t.Fatalf("calls firecrawl=%d tavily=%d, want 0", len(firecrawl.Queries()), len(tavily.Queries()))
	}

	setEnabled("tavily", true)
	resp, err := agg.Map(ctx, extract.MapRequest{URL: targetURL})
	if err != nil {
		t.Fatalf("Map() error = %v", err)
	}
	if resp == nil || resp.Provider != "tavily" || len(resp.Results) != 1 || resp.Results[0].URL != "https://example.com/from-tavily" {
		t.Fatalf("Map() response = %+v, want tavily result", resp)
	}
	if len(firecrawl.Queries()) != 0 || len(tavily.Queries()) != 1 {
		t.Fatalf("calls firecrawl=%d tavily=%d, want 0/1", len(firecrawl.Queries()), len(tavily.Queries()))
	}

	resp, err = agg.Map(ctx, extract.MapRequest{URL: targetURL, Providers: []string{"tavily"}})
	if err != nil {
		t.Fatalf("Map(configured filter) error = %v", err)
	}
	if resp == nil || resp.Provider != "tavily" {
		t.Fatalf("Map(configured filter) response = %+v, want tavily", resp)
	}
	if len(firecrawl.Queries()) != 0 || len(tavily.Queries()) != 2 {
		t.Fatalf("calls firecrawl=%d tavily=%d, want 0/2", len(firecrawl.Queries()), len(tavily.Queries()))
	}

	if _, err := agg.Map(ctx, extract.MapRequest{URL: targetURL, Provider: "firecrawl"}); err == nil {
		t.Fatal("Map(explicit unconfigured firecrawl) error = nil, want UnknownProviderError")
	} else {
		var capErr *extract.CapabilityError
		if !errors.As(err, &capErr) || !errors.Is(err, extract.ErrNoProviders) || !strings.Contains(err.Error(), "not configured") {
			t.Fatalf("Map(explicit unconfigured firecrawl) error = %v, want not configured", err)
		}
	}
	if len(firecrawl.Queries()) != 0 {
		t.Fatalf("firecrawl calls = %d, want 0", len(firecrawl.Queries()))
	}

	setEnabled("firecrawl", true)
	resp, err = agg.Map(ctx, extract.MapRequest{URL: targetURL})
	if err != nil {
		t.Fatalf("Map(both configured) error = %v", err)
	}
	if resp == nil || resp.Provider != "firecrawl" {
		t.Fatalf("Map(both configured) response = %+v, want firecrawl first by registry order", resp)
	}
	if len(firecrawl.Queries()) != 1 || len(tavily.Queries()) != 2 {
		t.Fatalf("calls firecrawl=%d tavily=%d, want 1/2", len(firecrawl.Queries()), len(tavily.Queries()))
	}
}

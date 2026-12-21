package httpapi

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/jveko/trellis/internal/provider"
	"github.com/jveko/trellis/internal/search"
)

var (
	benchmarkEncodedSink []byte
	benchmarkWrittenSink int
)

func benchmarkSearchPayload() *search.Response {
	resp := &search.Response{
		Query:        "how to optimize go http servers",
		ProviderUsed: "blended(tavily+firecrawl)",
		Results:      make([]provider.SearchResult, 10),
		Answer:       "Buffer reuse, streaming response encoding, and bounded concurrency keep Go HTTP services fast.",
		Citations: []provider.Citation{
			{Title: "Go net/http Documentation", URL: "https://pkg.go.dev/net/http", Snippet: "Package http provides HTTP client and server implementations."},
			{Title: "Go GC Guide", URL: "https://tip.golang.org/doc/gc-guide", Score: 0.9},
		},
		RouteDebug: &search.RouteDebug{
			Intent:   "tutorial",
			Strategy: "balanced",
			Reason:   "Blended tavily+firecrawl",
		},
		ProviderErrors: []search.ProviderError{
			{Provider: "firecrawl", Error: "HTTP 503: upstream temporarily unavailable"},
		},
	}
	for i := range resp.Results {
		resp.Results[i] = provider.SearchResult{
			Title:          fmt.Sprintf("Optimizing Go HTTP Servers: Part %d - A Practical Guide", i+1),
			URL:            fmt.Sprintf("https://www.example%d.com/blog/optimizing-go-http-servers-part-%d?utm_source=search", i+1, i+1),
			Snippet:        "In this guide we cover buffer reuse, request parsing, and JSON encoding techniques that reduce allocations and latency in production Go services.",
			Content:        "Content body for search result with enough text to exercise the encoder.",
			Published:      "2025-11-15",
			Author:         "Trellis Bench",
			Score:          1.0 / float64(60+i+1),
			Source:         "web",
			Provider:       "tavily",
			Corroboration:  2,
			CorroboratedBy: []string{"tavily", "firecrawl"},
		}
	}
	return resp
}

func BenchmarkEncodeSearchResponse(b *testing.B) {
	resp := benchmarkSearchPayload()

	b.Run("naive", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			out, err := json.Marshal(resp)
			if err != nil {
				b.Fatal(err)
			}
			n, err := io.Discard.Write(out)
			if err != nil {
				b.Fatal(err)
			}
			benchmarkEncodedSink = out
			benchmarkWrittenSink = n
		}
	})

	b.Run("optimized", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			buf := acquireBuf()
			dst := appendSearchResponse((*buf)[:0], resp)
			n, err := io.Discard.Write(dst)
			if err != nil {
				b.Fatal(err)
			}
			benchmarkEncodedSink = dst
			benchmarkWrittenSink = n
			releaseBuf(buf)
		}
	})
}

type benchResetReader struct {
	data []byte
	off  int
}

func (r *benchResetReader) Read(p []byte) (int, error) {
	if r.off >= len(r.data) {
		return 0, io.EOF
	}
	n := copy(p, r.data[r.off:])
	r.off += n
	return n, nil
}

func (r *benchResetReader) Reset() { r.off = 0 }

type benchResponseWriter struct {
	header  http.Header
	status  int
	written int
}

func newBenchResponseWriter() *benchResponseWriter {
	return &benchResponseWriter{header: make(http.Header, 2)}
}

func (w *benchResponseWriter) Header() http.Header { return w.header }

func (w *benchResponseWriter) WriteHeader(status int) { w.status = status }

func (w *benchResponseWriter) Write(p []byte) (int, error) {
	w.written += len(p)
	return len(p), nil
}

func (w *benchResponseWriter) Reset() {
	w.status = 0
	w.written = 0
	for key := range w.header {
		delete(w.header, key)
	}
}

func BenchmarkHandleSearch(b *testing.B) {
	resp := benchmarkSearchPayload()
	body := []byte(`{"query":"how to optimize go http servers","max_results":10}`)
	srv := New(Options{
		Searcher: searchFunc(func(context.Context, search.Request) (*search.Response, error) {
			return resp, nil
		}),
	})

	reader := &benchResetReader{data: body}
	req := httptest.NewRequest(http.MethodPost, "/v1/search", reader)
	req.ContentLength = int64(len(body))
	w := newBenchResponseWriter()

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		reader.Reset()
		w.Reset()
		srv.ServeHTTP(w, req)
		benchmarkWrittenSink = w.written
	}
}

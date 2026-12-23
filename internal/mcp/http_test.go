package mcp

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestWrapHTTPHandlerJSONRPCFraming(t *testing.T) {
	t.Parallel()

	t.Run("malformed JSON returns parse error", func(t *testing.T) {
		t.Parallel()
		called := false
		handler := WrapHTTPHandler(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
			called = true
		}), 1<<20)
		req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0",`))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if called {
			t.Fatal("next handler called for malformed JSON")
		}
		assertJSONRPCError(t, rec, http.StatusBadRequest, -32700, nil)
	})

	t.Run("missing method returns invalid request with id", func(t *testing.T) {
		t.Parallel()
		called := false
		handler := WrapHTTPHandler(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
			called = true
		}), 1<<20)
		req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":7,"params":{}}`))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if called {
			t.Fatal("next handler called for missing method")
		}
		assertJSONRPCError(t, rec, http.StatusBadRequest, -32600, json.RawMessage("7"))
	})

	t.Run("non-object tools/call params returns invalid params", func(t *testing.T) {
		t.Parallel()
		called := false
		handler := WrapHTTPHandler(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
			called = true
		}), 1<<20)
		req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":"abc","method":"tools/call","params":"not-an-object"}`))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if called {
			t.Fatal("next handler called for invalid params")
		}
		body := assertJSONRPCError(t, rec, http.StatusOK, -32602, json.RawMessage(`"abc"`))
		if strings.Contains(body, "Go value") || strings.Contains(body, "CallToolParamsRaw") {
			t.Fatalf("error leaks Go internal types: %s", body)
		}
	})

	t.Run("unhandled method plain-text error is rewritten", func(t *testing.T) {
		t.Parallel()
		handler := WrapHTTPHandler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, fmt.Sprintf("JSON RPC not handled: %q unsupported", "tools/nope"), http.StatusBadRequest)
		}), 1<<20)
		req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":3,"method":"tools/nope","params":{}}`))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		body := assertJSONRPCError(t, rec, http.StatusBadRequest, -32601, json.RawMessage("3"))
		if !strings.Contains(body, "tools/nope") {
			t.Fatalf("error body = %s, want method name", body)
		}
	})

	t.Run("non-JSONRPC plain-text error is preserved", func(t *testing.T) {
		t.Parallel()
		handler := WrapHTTPHandler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "Accept must contain both", http.StatusBadRequest)
		}), 1<<20)
		req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "Accept must contain both") {
			t.Fatalf("status=%d body=%q, want preserved plain-text 400", rec.Code, rec.Body.String())
		}
	})

	t.Run("valid request passes body through", func(t *testing.T) {
		t.Parallel()
		var gotBody string
		handler := WrapHTTPHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			b, _ := io.ReadAll(r.Body)
			gotBody = string(b)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{}}`))
		}), 1<<20)
		const body = `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`
		req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || gotBody != body {
			t.Fatalf("status=%d body=%q, want 200 with unchanged request body", rec.Code, gotBody)
		}
	})

	t.Run("oversized body passes through for SDK limit handling", func(t *testing.T) {
		t.Parallel()
		var gotLen int
		handler := WrapHTTPHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			b, _ := io.ReadAll(r.Body)
			gotLen = len(b)
			http.Error(w, "request body exceeds limit", http.StatusRequestEntityTooLarge)
		}), 16)
		body := `{"jsonrpc":"2.0","id":1,"method":"tools/list","padding":"` + strings.Repeat("x", 64) + `"}`
		req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusRequestEntityTooLarge || gotLen != len(body) {
			t.Fatalf("status=%d body_len=%d, want 413 with full body forwarded (%d)", rec.Code, gotLen, len(body))
		}
	})
}

func assertJSONRPCError(t *testing.T, rec *httptest.ResponseRecorder, wantStatus, wantCode int, wantID json.RawMessage) string {
	t.Helper()
	if rec.Code != wantStatus {
		t.Fatalf("status = %d, want %d; body=%s", rec.Code, wantStatus, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Fatalf("Content-Type = %q, want application/json", ct)
	}
	var resp struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id"`
		Error   struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode JSON-RPC error %q: %v", rec.Body.String(), err)
	}
	if resp.JSONRPC != "2.0" || resp.Error.Code != wantCode {
		t.Fatalf("response = %+v, want jsonrpc=2.0 code=%d", resp, wantCode)
	}
	if len(wantID) > 0 && string(bytesTrimSpace(resp.ID)) != string(bytesTrimSpace(wantID)) {
		t.Fatalf("id = %s, want %s", resp.ID, wantID)
	}
	return rec.Body.String()
}

func bytesTrimSpace(b []byte) []byte {
	return []byte(strings.TrimSpace(string(b)))
}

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

func TestWrapHTTPHandlerEnvelopeAndBatchNormalization(t *testing.T) {
	t.Parallel()

	t.Run("empty body returns parse error", func(t *testing.T) {
		t.Parallel()
		handler := WrapHTTPHandler(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
			t.Fatal("next handler called for empty body")
		}), 1<<20)
		req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader("  "))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		assertJSONRPCError(t, rec, http.StatusBadRequest, -32700, nil)
	})

	t.Run("missing jsonrpc returns invalid request JSON", func(t *testing.T) {
		t.Parallel()
		handler := WrapHTTPHandler(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
			t.Fatal("next handler called for invalid jsonrpc")
		}), 1<<20)
		req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"id":9,"method":"tools/list"}`))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		assertJSONRPCError(t, rec, http.StatusBadRequest, -32600, json.RawMessage("9"))
	})

	t.Run("missing id returns invalid request JSON", func(t *testing.T) {
		t.Parallel()
		handler := WrapHTTPHandler(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
			t.Fatal("next handler called for missing id")
		}), 1<<20)
		req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","method":"tools/list"}`))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		assertJSONRPCError(t, rec, http.StatusBadRequest, -32600, nil)
	})

	t.Run("tools call missing and null params return invalid params", func(t *testing.T) {
		t.Parallel()
		for _, body := range []string{
			`{"jsonrpc":"2.0","id":1,"method":"tools/call"}`,
			`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":null}`,
		} {
			handler := WrapHTTPHandler(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
				t.Fatal("next handler called for missing tools/call params")
			}), 1<<20)
			req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			assertJSONRPCError(t, rec, http.StatusOK, -32602, json.RawMessage("1"))
		}
	})

	t.Run("tools call bad name and arguments types do not leak Go internals", func(t *testing.T) {
		t.Parallel()
		for _, body := range []string{
			`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":123}}`,
			`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"search","arguments":"oops"}}`,
			`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"search","arguments":[]}}`,
		} {
			handler := WrapHTTPHandler(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
				t.Fatal("next handler called for invalid tools/call params")
			}), 1<<20)
			req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			out := assertJSONRPCError(t, rec, http.StatusOK, -32602, json.RawMessage("2"))
			for _, leak := range []string{"Go value", "Go struct", "mcp.CallToolParams", "json: cannot unmarshal"} {
				if strings.Contains(out, leak) {
					t.Fatalf("error leaks Go internals %q: %s", leak, out)
				}
			}
		}
	})

	t.Run("tools list array params does not leak Go internals", func(t *testing.T) {
		t.Parallel()
		handler := WrapHTTPHandler(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
			t.Fatal("next handler called for tools/list array params")
		}), 1<<20)
		req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":3,"method":"tools/list","params":[]}`))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		out := assertJSONRPCError(t, rec, http.StatusOK, -32602, json.RawMessage("3"))
		if strings.Contains(out, "mcp.ListToolsParams") || strings.Contains(out, "Go value") {
			t.Fatalf("error leaks Go internals: %s", out)
		}
	})

	t.Run("notification with unexpected id is invalid request JSON", func(t *testing.T) {
		t.Parallel()
		handler := WrapHTTPHandler(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
			t.Fatal("next handler called for notification with id")
		}), 1<<20)
		req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":4,"method":"notifications/initialized"}`))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		assertJSONRPCError(t, rec, http.StatusBadRequest, -32600, json.RawMessage("4"))
	})

	t.Run("batch returns per-item JSON-RPC results and errors", func(t *testing.T) {
		t.Parallel()
		next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			var msg map[string]json.RawMessage
			_ = json.Unmarshal(body, &msg)
			var method string
			_ = json.Unmarshal(msg["method"], &method)
			switch method {
			case "tools/list":
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":1,"result":{"tools":[]}}`)
			case "tools/nope":
				http.Error(w, fmt.Sprintf("JSON RPC not handled: %q unsupported", "tools/nope"), http.StatusBadRequest)
			default:
				w.WriteHeader(http.StatusAccepted)
			}
		})
		handler := WrapHTTPHandler(next, 1<<20)
		body := `[{"jsonrpc":"2.0","id":1,"method":"tools/list"},{"jsonrpc":"2.0","id":2,"method":"tools/nope","params":{}},{"jsonrpc":"2.0","method":"notifications/initialized"}]`
		req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
		}
		var responses []struct {
			ID     json.RawMessage `json:"id"`
			Result json.RawMessage `json:"result"`
			Error  *struct {
				Code int `json:"code"`
			} `json:"error"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &responses); err != nil {
			t.Fatalf("decode batch response %q: %v", rec.Body.String(), err)
		}
		if len(responses) != 2 {
			t.Fatalf("batch responses = %d, want 2; body=%s", len(responses), rec.Body.String())
		}
		var sawResult, sawMethodNotFound bool
		for _, resp := range responses {
			if len(resp.Result) > 0 {
				sawResult = true
			}
			if resp.Error != nil && resp.Error.Code == -32601 {
				sawMethodNotFound = true
			}
		}
		if !sawResult || !sawMethodNotFound {
			t.Fatalf("batch response = %s, want tools/list result and -32601 error", rec.Body.String())
		}
	})

	t.Run("batch with invalid envelope item gets per-item invalid request", func(t *testing.T) {
		t.Parallel()
		next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":1,"result":{"tools":[]}}`)
		})
		handler := WrapHTTPHandler(next, 1<<20)
		body := `[{"jsonrpc":"2.0"},{"jsonrpc":"2.0","id":1,"method":"tools/list"}]`
		req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), `"code":-32600`) {
			t.Fatalf("batch body = %s, want -32600 item error", rec.Body.String())
		}
	})

	t.Run("batch rejected for 2025-06-18 and later", func(t *testing.T) {
		t.Parallel()
		handler := WrapHTTPHandler(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
			t.Fatal("next handler called for batch rejected by protocol version")
		}), 1<<20)
		req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`[{"jsonrpc":"2.0","id":1,"method":"tools/list"}]`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("MCP-Protocol-Version", "2025-06-18")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		assertJSONRPCError(t, rec, http.StatusBadRequest, -32600, nil)
	})

	t.Run("batch of notifications returns 202", func(t *testing.T) {
		t.Parallel()
		next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusAccepted)
		})
		handler := WrapHTTPHandler(next, 1<<20)
		req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`[{"jsonrpc":"2.0","method":"notifications/initialized"}]`))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusAccepted || rec.Body.Len() != 0 {
			t.Fatalf("status=%d body=%q, want 202 empty", rec.Code, rec.Body.String())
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

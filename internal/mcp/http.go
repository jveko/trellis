package mcp

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"
)

// WrapHTTPHandler normalizes JSON-RPC envelope errors for the streamable HTTP
// MCP handler. It validates POST JSON bodies before the SDK processes them and
// converts the SDK's plain-text unhandled-method error into a JSON-RPC error
// object.
func WrapHTTPHandler(next http.Handler, maxBodyBytes int64) http.Handler {
	if next == nil {
		return http.NotFoundHandler()
	}
	if maxBodyBytes <= 0 {
		maxBodyBytes = 1 << 20
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || !hasJSONContentType(r.Header.Get("Content-Type")) {
			next.ServeHTTP(w, r)
			return
		}
		body, complete, err := readRequestBody(r, maxBodyBytes)
		if err != nil || !complete {
			next.ServeHTTP(w, r)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		trimmed := bytes.TrimSpace(body)
		if len(trimmed) == 0 {
			next.ServeHTTP(w, r)
			return
		}
		if !json.Valid(body) {
			writeJSONRPCError(w, http.StatusBadRequest, nil, -32700, "parse error: malformed JSON")
			return
		}
		if trimmed[0] != '{' {
			if trimmed[0] == '[' {
				next.ServeHTTP(w, r)
				return
			}
			writeJSONRPCError(w, http.StatusBadRequest, nil, -32600, "invalid request: JSON-RPC message must be an object")
			return
		}
		var msg map[string]json.RawMessage
		if err := json.Unmarshal(body, &msg); err != nil {
			writeJSONRPCError(w, http.StatusBadRequest, nil, -32600, "invalid request: JSON-RPC message must be an object")
			return
		}
		id := msg["id"]
		var method string
		methodRaw, hasMethod := msg["method"]
		if hasMethod {
			if err := json.Unmarshal(methodRaw, &method); err != nil || strings.TrimSpace(method) == "" {
				hasMethod = false
			}
		}
		if !hasMethod {
			writeJSONRPCError(w, http.StatusBadRequest, id, -32600, "invalid request: missing method")
			return
		}
		if method == "tools/call" {
			if paramsRaw, ok := msg["params"]; ok {
				p := bytes.TrimSpace(paramsRaw)
				if len(p) > 0 && !bytes.Equal(p, []byte("null")) && p[0] != '{' {
					writeJSONRPCError(w, http.StatusOK, id, -32602, "invalid params: params must be an object")
					return
				}
			}
		}
		iw := &jsonRPCErrorWriter{ResponseWriter: w}
		next.ServeHTTP(iw, r)
		iw.finish(id)
	})
}

func hasJSONContentType(ct string) bool {
	ct = strings.ToLower(strings.TrimSpace(ct))
	return strings.HasPrefix(ct, "application/json")
}

// readRequestBody reads up to maxBodyBytes+1 bytes. complete is false when the
// body exceeds maxBodyBytes; in that case r.Body is reconstructed so the SDK
// can enforce its own limit and return a 413.
func readRequestBody(r *http.Request, maxBodyBytes int64) ([]byte, bool, error) {
	if r.Body == nil {
		return nil, true, nil
	}
	original := r.Body
	body, err := io.ReadAll(io.LimitReader(original, maxBodyBytes+1))
	if err != nil {
		r.Body = &multiReadCloser{Reader: io.MultiReader(bytes.NewReader(body), original), Closer: original}
		return nil, false, err
	}
	if int64(len(body)) > maxBodyBytes {
		r.Body = &multiReadCloser{Reader: io.MultiReader(bytes.NewReader(body), original), Closer: original}
		return nil, false, nil
	}
	return body, true, nil
}

type multiReadCloser struct {
	io.Reader
	io.Closer
}

// jsonRPCErrorWriter holds plain-text 400 responses so the wrapper can replace
// the SDK's unhandled-method error with a JSON-RPC error object.
type jsonRPCErrorWriter struct {
	http.ResponseWriter
	status      int
	wroteHeader bool
	hold        bool
	buf         bytes.Buffer
}

func (w *jsonRPCErrorWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *jsonRPCErrorWriter) WriteHeader(status int) {
	if w.wroteHeader {
		return
	}
	w.wroteHeader = true
	w.status = status
	ct := strings.ToLower(w.Header().Get("Content-Type"))
	if status == http.StatusBadRequest && strings.HasPrefix(ct, "text/plain") {
		w.hold = true
		return
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *jsonRPCErrorWriter) Write(p []byte) (int, error) {
	if w.hold {
		return w.buf.Write(p)
	}
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	return w.ResponseWriter.Write(p)
}

func (w *jsonRPCErrorWriter) finish(id json.RawMessage) {
	if !w.hold {
		return
	}
	text := strings.TrimSpace(w.buf.String())
	if called, ok := parseUnhandledMethod(text); ok {
		w.Header().Del("Content-Length")
		w.Header().Set("Content-Type", "application/json")
		writeJSONRPCError(w.ResponseWriter, http.StatusBadRequest, id, -32601, "method not found: "+called)
		return
	}
	w.ResponseWriter.WriteHeader(w.status)
	if w.buf.Len() > 0 {
		_, _ = w.ResponseWriter.Write(w.buf.Bytes())
	}
}

func parseUnhandledMethod(text string) (string, bool) {
	const prefix = "JSON RPC not handled: "
	const suffix = " unsupported"
	if !strings.HasPrefix(text, prefix) || !strings.HasSuffix(text, suffix) {
		return "", false
	}
	raw := strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(text, prefix), suffix))
	var method string
	if err := json.Unmarshal([]byte(raw), &method); err != nil || method == "" {
		return "", false
	}
	return method, true
}

type jsonRPCErrorObject struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type jsonRPCErrorResponse struct {
	JSONRPC string             `json:"jsonrpc"`
	ID      json.RawMessage    `json:"id"`
	Error   jsonRPCErrorObject `json:"error"`
}

func writeJSONRPCError(w http.ResponseWriter, status int, id json.RawMessage, code int, message string) {
	if len(id) == 0 {
		id = json.RawMessage("null")
	}
	payload, err := json.Marshal(jsonRPCErrorResponse{
		JSONRPC: "2.0",
		ID:      id,
		Error:   jsonRPCErrorObject{Code: code, Message: message},
	})
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(payload)
}

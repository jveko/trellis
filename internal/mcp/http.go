package mcp

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"
)

// WrapHTTPHandler normalizes JSON-RPC envelope errors for the streamable HTTP
// MCP handler. It validates POST JSON bodies before the SDK processes them,
// converts SDK plain-text JSON-RPC errors into JSON-RPC error objects, and
// handles batch requests item by item.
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
		trimmed := bytes.TrimSpace(body)
		if len(trimmed) == 0 {
			writeJSONRPCError(w, http.StatusBadRequest, nil, -32700, "parse error: empty request body")
			return
		}
		if !json.Valid(body) {
			writeJSONRPCError(w, http.StatusBadRequest, nil, -32700, "parse error: malformed JSON")
			return
		}
		if trimmed[0] == '[' {
			serveJSONRPCBatch(w, r, trimmed, next)
			return
		}
		if trimmed[0] != '{' {
			writeJSONRPCError(w, http.StatusBadRequest, nil, -32600, "invalid request: JSON-RPC message must be an object")
			return
		}
		serveJSONRPCRequest(w, r, trimmed, next)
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

type requestEnvelopeError struct {
	status  int
	code    int
	message string
}

func errorEnvelope(status, code int, message string) *requestEnvelopeError {
	return &requestEnvelopeError{status: status, code: code, message: message}
}

// validateJSONRPCRequest validates envelope fields that the SDK would otherwise
// reject with plain-text errors or with messages that leak Go types.
func validateJSONRPCRequest(msg map[string]json.RawMessage) (id json.RawMessage, method string, envErr *requestEnvelopeError) {
	id = jsonRPCRequestID(msg)
	versionRaw, hasVersion := msg["jsonrpc"]
	var version string
	if !hasVersion || json.Unmarshal(versionRaw, &version) != nil || version != "2.0" {
		return id, "", errorEnvelope(http.StatusBadRequest, -32600, `invalid request: jsonrpc must be "2.0"`)
	}
	methodRaw, hasMethod := msg["method"]
	if !hasMethod || json.Unmarshal(methodRaw, &method) != nil || strings.TrimSpace(method) == "" {
		return id, "", errorEnvelope(http.StatusBadRequest, -32600, "invalid request: missing method")
	}
	isNotification := strings.HasPrefix(method, "notifications/")
	idRaw, hasID := msg["id"]
	idNull := len(bytes.TrimSpace(idRaw)) == 0 || bytes.Equal(bytes.TrimSpace(idRaw), []byte("null"))
	if isNotification {
		if hasID && !idNull {
			return id, method, errorEnvelope(http.StatusBadRequest, -32600, "invalid request: unexpected id for notification")
		}
	} else {
		if !hasID || idNull {
			return nil, method, errorEnvelope(http.StatusBadRequest, -32600, "invalid request: missing id")
		}
		if !validJSONRPCID(idRaw) {
			return nil, method, errorEnvelope(http.StatusBadRequest, -32600, "invalid request: id must be a string or number")
		}
	}

	paramsRaw, hasParams := msg["params"]
	paramsTrimmed := bytes.TrimSpace(paramsRaw)
	paramsNull := !hasParams || len(paramsTrimmed) == 0 || bytes.Equal(paramsTrimmed, []byte("null"))
	if !paramsNull && paramsTrimmed[0] != '{' {
		return id, method, errorEnvelope(http.StatusOK, -32602, "invalid params: params must be an object")
	}
	if method != "tools/call" {
		return id, method, nil
	}
	if paramsNull {
		return id, method, errorEnvelope(http.StatusOK, -32602, "invalid params: missing required params object")
	}
	var params map[string]json.RawMessage
	if err := json.Unmarshal(paramsTrimmed, &params); err != nil {
		return id, method, errorEnvelope(http.StatusOK, -32602, "invalid params: params must be an object")
	}
	nameRaw, hasName := params["name"]
	var name string
	if !hasName || json.Unmarshal(nameRaw, &name) != nil || strings.TrimSpace(name) == "" {
		return id, method, errorEnvelope(http.StatusOK, -32602, `invalid params: "name" must be a non-empty string`)
	}
	if argsRaw, hasArgs := params["arguments"]; hasArgs {
		argsTrimmed := bytes.TrimSpace(argsRaw)
		if len(argsTrimmed) > 0 && !bytes.Equal(argsTrimmed, []byte("null")) && argsTrimmed[0] != '{' {
			return id, method, errorEnvelope(http.StatusOK, -32602, `invalid params: "arguments" must be an object`)
		}
	}
	return id, method, nil
}

func jsonRPCRequestID(msg map[string]json.RawMessage) json.RawMessage {
	raw, ok := msg["id"]
	if !ok {
		return nil
	}
	trimmed := bytes.TrimSpace(raw)
	if !validJSONRPCID(trimmed) {
		return nil
	}
	return trimmed
}

func validJSONRPCID(raw []byte) bool {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return false
	}
	if bytes.Equal(trimmed, []byte("null")) {
		return true
	}
	switch trimmed[0] {
	case '"':
		var s string
		return json.Unmarshal(trimmed, &s) == nil
	case '-', '0', '1', '2', '3', '4', '5', '6', '7', '8', '9':
		var n json.Number
		return json.Unmarshal(trimmed, &n) == nil
	default:
		return false
	}
}

func serveJSONRPCRequest(w http.ResponseWriter, r *http.Request, body []byte, next http.Handler) {
	var msg map[string]json.RawMessage
	if err := json.Unmarshal(body, &msg); err != nil {
		writeJSONRPCError(w, http.StatusBadRequest, nil, -32600, "invalid request: JSON-RPC message must be an object")
		return
	}
	id, _, envErr := validateJSONRPCRequest(msg)
	if envErr != nil {
		writeJSONRPCError(w, envErr.status, id, envErr.code, envErr.message)
		return
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	r.ContentLength = int64(len(body))
	iw := &jsonRPCErrorWriter{ResponseWriter: w}
	next.ServeHTTP(iw, r)
	iw.finish(id)
}

// serveJSONRPCBatch handles JSON-RPC batch requests item by item so each
// valid item gets a response and each invalid item gets a JSON-RPC error.
func serveJSONRPCBatch(w http.ResponseWriter, r *http.Request, body []byte, next http.Handler) {
	version := strings.TrimSpace(r.Header.Get("MCP-Protocol-Version"))
	if version != "" && version >= "2025-06-18" {
		writeJSONRPCError(w, http.StatusBadRequest, nil, -32600, "invalid request: JSON-RPC batching is not supported in this protocol version")
		return
	}
	var items []json.RawMessage
	if err := json.Unmarshal(body, &items); err != nil || len(items) == 0 {
		writeJSONRPCError(w, http.StatusBadRequest, nil, -32600, "invalid request: empty batch")
		return
	}
	responses := make([]json.RawMessage, 0, len(items))
	var fallbackStatus int
	var fallbackContentType string
	var fallbackBody []byte
	header := r.Header.Clone()
	for _, item := range items {
		sub := r.Clone(r.Context())
		sub.Header = header.Clone()
		sub.Body = io.NopCloser(bytes.NewReader(item))
		sub.ContentLength = int64(len(item))
		buf := newBufferedResponseWriter()
		serveJSONRPCRequest(buf, sub, item, next)
		bodyOut := bytes.TrimSpace(buf.body.Bytes())
		if len(bodyOut) > 0 && json.Valid(bodyOut) && bodyOut[0] == '{' {
			responses = append(responses, append(json.RawMessage(nil), bodyOut...))
			continue
		}
		if len(bodyOut) > 0 && fallbackBody == nil {
			fallbackStatus = buf.status
			if fallbackStatus == 0 {
				fallbackStatus = http.StatusOK
			}
			fallbackContentType = buf.header.Get("Content-Type")
			fallbackBody = append([]byte(nil), bodyOut...)
		}
	}
	if len(responses) == 0 {
		if fallbackBody != nil {
			if fallbackContentType != "" {
				w.Header().Set("Content-Type", fallbackContentType)
			}
			w.WriteHeader(fallbackStatus)
			_, _ = w.Write(fallbackBody)
			return
		}
		w.Header().Set("Cache-Control", "no-cache, no-transform")
		w.WriteHeader(http.StatusAccepted)
		return
	}
	payload, err := json.Marshal(responses)
	if err != nil {
		writeJSONRPCError(w, http.StatusInternalServerError, nil, -32603, "internal error")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-cache, no-transform")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(payload)
}

// bufferedResponseWriter captures one batch item's response.
type bufferedResponseWriter struct {
	header http.Header
	status int
	body   bytes.Buffer
}

func newBufferedResponseWriter() *bufferedResponseWriter {
	return &bufferedResponseWriter{header: make(http.Header)}
}

func (w *bufferedResponseWriter) Header() http.Header { return w.header }

func (w *bufferedResponseWriter) WriteHeader(status int) {
	if w.status == 0 {
		w.status = status
	}
}

func (w *bufferedResponseWriter) Write(p []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.body.Write(p)
}

// jsonRPCErrorWriter holds plain-text 400 responses so the wrapper can replace
// SDK JSON-RPC errors (unhandled methods, malformed envelopes, Go unmarshal
// errors) with structured JSON-RPC error objects.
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
	if status, code, message, ok := classifySDKPlainTextError(text); ok {
		w.Header().Del("Content-Length")
		w.Header().Set("Content-Type", "application/json")
		writeJSONRPCError(w.ResponseWriter, status, id, code, message)
		return
	}
	w.ResponseWriter.WriteHeader(w.status)
	if w.buf.Len() > 0 {
		_, _ = w.ResponseWriter.Write(w.buf.Bytes())
	}
}

func classifySDKPlainTextError(text string) (status, code int, message string, ok bool) {
	if called, found := parseUnhandledMethod(text); found {
		return http.StatusBadRequest, -32601, "method not found: " + called, true
	}
	if strings.HasPrefix(text, "malformed payload:") {
		if strings.Contains(text, "invalid message version tag") {
			return http.StatusBadRequest, -32600, `invalid request: jsonrpc must be "2.0"`, true
		}
		return http.StatusBadRequest, -32600, "invalid request: malformed JSON-RPC message", true
	}
	if strings.Contains(text, "missing id for") {
		return http.StatusBadRequest, -32600, "invalid request: missing id", true
	}
	if strings.Contains(text, "unexpected id for") {
		return http.StatusBadRequest, -32600, "invalid request: unexpected id", true
	}
	if strings.Contains(text, `missing required "params"`) {
		return http.StatusOK, -32602, "invalid params: missing required params object", true
	}
	if containsGoTypeLeak(text) {
		return http.StatusOK, -32602, "invalid params: parameter type mismatch", true
	}
	if strings.HasPrefix(text, "invalid request:") {
		return http.StatusBadRequest, -32600, "invalid request: malformed request", true
	}
	return 0, 0, "", false
}

func containsGoTypeLeak(text string) bool {
	for _, marker := range []string{
		"json: cannot unmarshal",
		"Go value",
		"Go struct",
		"mcp.CallToolParams",
		"mcp.ListToolsParams",
		"*mcp.",
		"map[string]interface",
	} {
		if strings.Contains(text, marker) {
			return true
		}
	}
	return false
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

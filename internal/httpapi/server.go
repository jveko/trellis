// Package httpapi exposes Trellis over HTTP: JSON REST endpoints and the MCP
// streamable HTTP endpoint. Response bodies are encoded into pooled buffers by
// hand so the REST hot path does not allocate per result.
package httpapi

import (
	"context"
	stdjson "encoding/json"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jveko/trellis/internal/extract"
	"github.com/jveko/trellis/internal/provider"
	"github.com/jveko/trellis/internal/reqid"
	"github.com/jveko/trellis/internal/research"
	"github.com/jveko/trellis/internal/search"
	"github.com/jveko/trellis/internal/telemetry"
	"github.com/jveko/trellis/internal/tokenauth"
	"github.com/jveko/trellis/internal/webui"
)

const defaultMaxBodyBytes = 1 << 20

var uiHandler = webui.Handler()

var (
	errBodyTooLarge = errors.New("request body too large")
	// bufPool recycles JSON encoding and request body buffers. Each buffer is
	// owned by one request at a time.
	bufPool = sync.Pool{New: func() any {
		b := make([]byte, 0, 8<<10)
		return &b
	}}
)

// Searcher is the search dependency of the HTTP API.
type Searcher interface {
	Search(ctx context.Context, req search.Request) (*search.Response, error)
}

// Extractor is the extraction dependency of the HTTP API.
type Extractor interface {
	Extract(ctx context.Context, req extract.Request) (*extract.Response, error)
}

// Researcher is the research dependency of the HTTP API.
type Researcher interface {
	Research(ctx context.Context, req research.Request) (*research.Response, error)
}

// Mapper is the URL discovery dependency of the HTTP API.
type Mapper interface {
	Map(ctx context.Context, req extract.MapRequest) (*extract.MapResponse, error)
}

// RouteExplainer explains how a search request would be routed.
type RouteExplainer interface {
	Explain(ctx context.Context, req search.Request) (*search.RouteExplanation, error)
}

// Options configures a Server.
type Options struct {
	Searcher       Searcher
	Extractor      Extractor
	Researcher     Researcher
	RouteExplainer RouteExplainer
	Mapper         Mapper
	Admin          Admin
	RequestLogs    RequestLogReader
	MCPHandler     http.Handler
	Health         func(context.Context) []provider.HealthStatus
	Auth           *tokenauth.Guard
	Telemetry      *telemetry.Logger
	Costs          map[string]float64
	MaxBodyBytes   int64
	Logger         *slog.Logger
}

// Server is the root HTTP handler for Trellis.
type Server struct {
	opts         Options
	adminHandler http.Handler
}

// New builds the root HTTP handler.
func New(opts Options) *Server {
	if opts.MaxBodyBytes <= 0 {
		opts.MaxBodyBytes = defaultMaxBodyBytes
	}
	s := &Server{opts: opts}
	s.adminHandler = http.NewCrossOriginProtection().Handler(http.HandlerFunc(s.serveAdmin))
	return s
}

func isAdminPath(path string) bool {
	return path == "/v1/keys" || strings.HasPrefix(path, "/v1/keys/") ||
		path == "/v1/tokens" || strings.HasPrefix(path, "/v1/tokens/") ||
		path == "/v1/stats" || path == "/v1/errors"
}

func isRequestLogPath(path string) bool {
	return path == "/v1/stats" || path == "/v1/errors"
}

// isKnownPath reports whether path is a REST, MCP, or admin route. Unknown
// paths are rejected with 404 before auth and telemetry so scanners probing the
// origin do not create auth challenges or request-log noise.
func isKnownPath(path string) bool {
	if isAdminPath(path) {
		return true
	}
	switch path {
	case "/healthz", "/live", "/v1/me", "/v1/health", "/v1/providers",
		"/v1/route", "/v1/search", "/v1/extract", "/v1/research", "/v1/map", "/mcp":
		return true
	default:
		return false
	}
}

// isAdminMutation reports whether method mutates admin resources and therefore
// goes through cross-origin protection. Reads dispatch directly so the wrapper
// only covers mutations.
func isAdminMutation(method string) bool {
	switch method {
	case http.MethodPost, http.MethodPatch, http.MethodDelete:
		return true
	default:
		return false
	}
}

// ServeHTTP routes REST and MCP traffic without a framework or per-request
// middleware chain.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	path := r.URL.Path

	// The console shell is public so it can prompt for a token; all API
	// routes below remain behind Auth.
	if webui.IsUIPath(path) {
		uiHandler.ServeHTTP(w, r)
		return
	}

	requestID := r.Header.Get("X-Request-ID")
	if !validRequestID(requestID) {
		requestID = reqid.New()
	}
	w.Header().Set("X-Request-ID", requestID)
	ctx := reqid.With(r.Context(), requestID)

	if !isKnownPath(path) {
		writeError(ctx, w, http.StatusNotFound, "not_found", "not found")
		return
	}

	ev := &telemetry.Event{
		Timestamp: start.UTC(),
		RequestID: requestID,
		Method:    r.Method,
		Path:      path,
	}
	ctx = withTelemetryEvent(ctx, ev)
	r = r.WithContext(ctx)

	cw := &captureWriter{w: w}
	defer func() {
		var (
			panicked   any
			panicStack string
		)
		if rec := recover(); rec != nil {
			panicked = rec
			panicStack = string(debug.Stack())
			ev.ErrorCode = "internal_error"
			ev.Error = "internal server error"
			if cw.status == 0 {
				writeError(r.Context(), cw, http.StatusInternalServerError, "internal_error", "internal server error")
			}
		}
		s.finishTelemetry(cw, ev, start, panicked, panicStack)
	}()

	if isAdminPath(path) {
		cw.Header().Set("Cache-Control", "no-store")
		depMissing := s.opts.Admin == nil
		if isRequestLogPath(path) {
			depMissing = s.opts.RequestLogs == nil
		}
		if depMissing || s.opts.Auth == nil {
			writeError(r.Context(), cw, http.StatusNotFound, "not_found", "not found")
			return
		}
		res := s.opts.Auth.AuthorizeAdmin(r)
		ev.TokenID = res.TokenID
		if !res.Allowed {
			if res.Status == http.StatusUnauthorized {
				cw.Header().Set("WWW-Authenticate", "Bearer")
			}
			writeAPIError(r.Context(), cw, res.Status, apiErrorEnvelope{
				Code:              res.Code,
				Message:           res.Message,
				Status:            res.Status,
				Retryable:         errorRetryable(res.Status, res.Code),
				RetryAfterSeconds: res.RetryAfter,
			})
			return
		}
		r = r.WithContext(tokenauth.WithTokenID(r.Context(), res.TokenID))
		if isAdminMutation(r.Method) {
			s.adminHandler.ServeHTTP(cw, r)
		} else {
			s.serveAdmin(cw, r)
		}
		return
	}

	if path == "/v1/me" {
		cw.Header().Set("Cache-Control", "no-store")
	} else if s.opts.Auth != nil && path != "/healthz" && path != "/live" {
		res := s.opts.Auth.Authorize(r)
		ev.TokenID = res.TokenID
		if !res.Allowed {
			if res.Status == http.StatusUnauthorized {
				cw.Header().Set("WWW-Authenticate", "Bearer")
			}
			writeAPIError(r.Context(), cw, res.Status, apiErrorEnvelope{
				Code:              res.Code,
				Message:           res.Message,
				Status:            res.Status,
				Retryable:         errorRetryable(res.Status, res.Code),
				RetryAfterSeconds: res.RetryAfter,
			})
			return
		}
		r = r.WithContext(tokenauth.WithTokenID(r.Context(), res.TokenID))
	}

	switch path {
	case "/v1/me":
		if r.Method != http.MethodGet {
			methodNotAllowed(r.Context(), cw, "GET")
			return
		}
		s.handleMe(cw, r)
	case "/mcp":
		if s.opts.MCPHandler == nil {
			writeError(r.Context(), cw, http.StatusNotFound, "not_found", "not found")
			return
		}
		s.opts.MCPHandler.ServeHTTP(cw, r)
	case "/healthz", "/live":
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			methodNotAllowed(r.Context(), cw, "GET, HEAD")
			return
		}
		writeJSON(cw, http.StatusOK, []byte(`{"status":"ok"}`))
	case "/v1/health", "/v1/providers":
		if r.Method != http.MethodGet {
			methodNotAllowed(r.Context(), cw, "GET")
			return
		}
		s.handleHealth(cw, r)
	case "/v1/route":
		switch r.Method {
		case http.MethodGet:
			s.handleRouteGet(cw, r)
		case http.MethodPost:
			s.handleRoutePost(cw, r)
		default:
			methodNotAllowed(r.Context(), cw, "GET, POST")
		}
	case "/v1/search":
		switch r.Method {
		case http.MethodGet:
			s.handleSearchGet(cw, r)
		case http.MethodPost:
			s.handleSearchPost(cw, r)
		default:
			methodNotAllowed(r.Context(), cw, "GET, POST")
		}
	case "/v1/extract":
		switch r.Method {
		case http.MethodGet:
			s.handleExtractGet(cw, r)
		case http.MethodPost:
			s.handleExtractPost(cw, r)
		default:
			methodNotAllowed(r.Context(), cw, "GET, POST")
		}
	case "/v1/research":
		switch r.Method {
		case http.MethodGet:
			s.handleResearchGet(cw, r)
		case http.MethodPost:
			s.handleResearchPost(cw, r)
		default:
			methodNotAllowed(r.Context(), cw, "GET, POST")
		}
	case "/v1/map":
		switch r.Method {
		case http.MethodGet:
			s.handleMapGet(cw, r)
		case http.MethodPost:
			s.handleMapPost(cw, r)
		default:
			methodNotAllowed(r.Context(), cw, "GET, POST")
		}
	default:
		writeError(r.Context(), cw, http.StatusNotFound, "not_found", "not found")
	}
}

func (s *Server) healthStatuses(ctx context.Context) []provider.HealthStatus {
	if s.opts.Health == nil {
		return nil
	}
	return s.opts.Health(ctx)
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	statuses := s.healthStatuses(r.Context())
	buf := acquireBuf()
	var dst []byte
	if r.URL.Path == "/v1/providers" {
		dst = appendProvidersResponse((*buf)[:0], statuses)
	} else {
		dst = appendHealthResponse((*buf)[:0], statuses)
	}
	writeJSON(w, http.StatusOK, dst)
	releaseBuf(buf)
}

func (s *Server) handleSearchPost(w http.ResponseWriter, r *http.Request) {
	if s.opts.Searcher == nil {
		writeError(r.Context(), w, http.StatusServiceUnavailable, "unavailable", "search is not configured")
		return
	}
	req, ok := s.decodeSearchBody(w, r)
	if !ok {
		return
	}
	s.doSearch(w, r, req)
}

func (s *Server) handleSearchGet(w http.ResponseWriter, r *http.Request) {
	if s.opts.Searcher == nil {
		writeError(r.Context(), w, http.StatusServiceUnavailable, "unavailable", "search is not configured")
		return
	}
	req, err := parseSearchQuery(r.URL.Query())
	if err != nil {
		writeError(r.Context(), w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	s.doSearch(w, r, req)
}

func (s *Server) decodeSearchBody(w http.ResponseWriter, r *http.Request) (search.Request, bool) {
	buf := acquireBuf()
	defer releaseBuf(buf)
	body, err := readBody(r, s.opts.MaxBodyBytes, buf)
	if err != nil {
		if errors.Is(err, errBodyTooLarge) {
			writeError(r.Context(), w, http.StatusRequestEntityTooLarge, "payload_too_large", "request body exceeds limit")
			return search.Request{}, false
		}
		writeError(r.Context(), w, http.StatusBadRequest, "invalid_request", "failed to read request body")
		return search.Request{}, false
	}
	var req search.Request
	if err := json.Unmarshal(body, &req); err != nil {
		writeError(r.Context(), w, http.StatusBadRequest, "invalid_json", "invalid JSON request body")
		return search.Request{}, false
	}
	return req, true
}

func parseSearchQuery(q url.Values) (search.Request, error) {
	req := search.Request{
		Query:          firstNonEmpty(q.Get("q"), q.Get("query")),
		Mode:           q.Get("mode"),
		Intent:         q.Get("intent"),
		Strategy:       q.Get("strategy"),
		Provider:       q.Get("provider"),
		Providers:      parseCSV(q["providers"]),
		IncludeDomains: provider.StringList(parseCSV(q["include_domains"])),
		ExcludeDomains: provider.StringList(parseCSV(q["exclude_domains"])),
		FromDate:       q.Get("from_date"),
		ToDate:         q.Get("to_date"),
		TimeRange:      q.Get("time_range"),
		Country:        q.Get("country"),
		SearchDepth:    q.Get("search_depth"),
		ResponseFormat: q.Get("response_format"),
	}
	if raw := q.Get("max_results"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil {
			return search.Request{}, errors.New("max_results must be an integer")
		}
		req.MaxResults = n
	}
	var err error
	if req.ExactMatch, err = boolQuery(q, "exact_match", false); err != nil {
		return search.Request{}, err
	}
	if req.ForceFresh, err = boolQuery(q, "force_fresh", false); err != nil {
		return search.Request{}, err
	}
	if req.IncludeContent, err = boolQuery(q, "include_content", false); err != nil {
		return search.Request{}, err
	}
	if req.IncludeAnswer, err = optionalBoolQuery(q, "include_answer"); err != nil {
		return search.Request{}, err
	}
	return req, nil
}

func (s *Server) handleRouteGet(w http.ResponseWriter, r *http.Request) {
	if s.opts.RouteExplainer == nil {
		writeError(r.Context(), w, http.StatusServiceUnavailable, "unavailable", "route explanation is not configured")
		return
	}
	req, err := parseSearchQuery(r.URL.Query())
	if err != nil {
		writeError(r.Context(), w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	s.doRoute(w, r, req)
}

func (s *Server) handleRoutePost(w http.ResponseWriter, r *http.Request) {
	if s.opts.RouteExplainer == nil {
		writeError(r.Context(), w, http.StatusServiceUnavailable, "unavailable", "route explanation is not configured")
		return
	}
	req, ok := s.decodeSearchBody(w, r)
	if !ok {
		return
	}
	s.doRoute(w, r, req)
}

func (s *Server) doRoute(w http.ResponseWriter, r *http.Request, req search.Request) {
	explanation, err := s.opts.RouteExplainer.Explain(r.Context(), req)
	if err != nil {
		s.writeSearchError(r.Context(), w, err)
		return
	}
	setProviderUsed(r.Context(), explanation.Provider)
	buf := acquireBuf()
	dst := appendRouteExplanation((*buf)[:0], explanation)
	writeJSON(w, http.StatusOK, dst)
	releaseBuf(buf)
}

func (s *Server) doSearch(w http.ResponseWriter, r *http.Request, req search.Request) {
	resp, err := s.opts.Searcher.Search(r.Context(), req)
	if err != nil {
		s.writeSearchError(r.Context(), w, err)
		return
	}
	setProviderUsed(r.Context(), resp.ProviderUsed)
	if len(resp.ProviderErrors) > 0 {
		recordTelemetryProviderIssues(r.Context(), len(resp.ProviderErrors),
			telemetry.FormatProviderFailures(searchProviderFailures(resp.ProviderErrors)))
	}
	buf := acquireBuf()
	dst := appendSearchResponse((*buf)[:0], resp)
	writeJSON(w, http.StatusOK, dst)
	releaseBuf(buf)
}

func (s *Server) writeSearchError(ctx context.Context, w http.ResponseWriter, err error) {
	var (
		unknown   *search.UnknownProviderError
		allFailed *search.AllFailedError
	)
	switch {
	case errors.Is(err, search.ErrEmptyQuery):
		writeErrorHint(ctx, w, http.StatusBadRequest, "invalid_request", err.Error(), "provide a non-empty query string")
	case errors.As(err, &unknown):
		writeErrorHint(ctx, w, http.StatusBadRequest, "invalid_request", err.Error(), "use one of the configured provider names (call trellis_health or GET /v1/health to see them)")
	case errors.Is(err, search.ErrNoProviders):
		writeErrorHint(ctx, w, http.StatusServiceUnavailable, "no_providers", err.Error(), "configure at least one provider API key, then retry or call trellis_health")
	case errors.As(err, &allFailed):
		writeAPIError(ctx, w, http.StatusBadGateway, apiErrorEnvelope{
			Code:              "provider_error",
			Message:           truncateMessage(err.Error()),
			Hint:              "call trellis_health to inspect provider status, retry with strategy=fast, or specify a provider",
			Status:            http.StatusBadGateway,
			Retryable:         allFailedRetryable(allFailed),
			RetryAfterSeconds: allFailedRetryAfter(allFailed),
			DocsURL:           allFailedDocsURL(allFailed.Errors),
			ProviderErrors:    allFailed.Errors,
		})
	case errors.Is(err, context.DeadlineExceeded):
		writeErrorHint(ctx, w, http.StatusGatewayTimeout, "timeout", "search timed out", "retry with strategy=fast, fewer results, or a specific provider")
	case errors.Is(err, context.Canceled):
		writeErrorHint(ctx, w, http.StatusGatewayTimeout, "canceled", "request canceled", "retry the request if the result is still needed")
	default:
		writeError(ctx, w, http.StatusInternalServerError, "internal_error", "internal server error")
	}
}

func (s *Server) handleExtractPost(w http.ResponseWriter, r *http.Request) {
	if s.opts.Extractor == nil {
		writeError(r.Context(), w, http.StatusServiceUnavailable, "unavailable", "extract is not configured")
		return
	}
	buf := acquireBuf()
	defer releaseBuf(buf)
	body, err := readBody(r, s.opts.MaxBodyBytes, buf)
	if err != nil {
		if errors.Is(err, errBodyTooLarge) {
			writeError(r.Context(), w, http.StatusRequestEntityTooLarge, "payload_too_large", "request body exceeds limit")
			return
		}
		writeError(r.Context(), w, http.StatusBadRequest, "invalid_request", "failed to read request body")
		return
	}
	var req extract.Request
	if err := json.Unmarshal(body, &req); err != nil {
		writeError(r.Context(), w, http.StatusBadRequest, "invalid_json", "invalid JSON request body")
		return
	}
	if len(req.Schema) > 0 && !req.Schema.IsValid() {
		writeErrorHintParam(r.Context(), w, http.StatusBadRequest, "invalid_request", "schema must be a valid JSON value", "provide a JSON Schema object or boolean schema", "schema")
		return
	}
	s.doExtract(w, r, req)
}

func (s *Server) handleExtractGet(w http.ResponseWriter, r *http.Request) {
	if s.opts.Extractor == nil {
		writeError(r.Context(), w, http.StatusServiceUnavailable, "unavailable", "extract is not configured")
		return
	}
	q := r.URL.Query()
	urls := make([]string, 0, len(q["url"]))
	for _, raw := range q["url"] {
		if trimmed := strings.TrimSpace(raw); trimmed != "" {
			urls = append(urls, trimmed)
		}
	}
	req := extract.Request{
		URLs:            urls,
		Provider:        q.Get("provider"),
		Providers:       provider.StringList(parseCSV(q["providers"])),
		Formats:         provider.StringList(parseCSV(q["formats"])),
		Prompt:          q.Get("prompt"),
		ExtractionDepth: q.Get("extraction_depth"),
	}
	if rawSchema := strings.TrimSpace(q.Get("schema")); rawSchema != "" {
		if !jsontext.Value(rawSchema).IsValid() {
			writeErrorHintParam(r.Context(), w, http.StatusBadRequest, "invalid_request", "schema must be a valid JSON value", "provide a JSON Schema object or boolean schema", "schema")
			return
		}
		req.Schema = stdjson.RawMessage(rawSchema)
	}
	if raw := q.Get("max_chars"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil {
			writeError(r.Context(), w, http.StatusBadRequest, "invalid_request", "max_chars must be an integer")
			return
		}
		req.MaxChars = n
	}
	if raw := q.Get("max_total_chars"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil {
			writeError(r.Context(), w, http.StatusBadRequest, "invalid_request", "max_total_chars must be an integer")
			return
		}
		req.MaxTotalChars = n
	}
	if concise, err := boolQuery(q, "concise", false); err != nil {
		writeError(r.Context(), w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	} else {
		req.Concise = concise
	}
	if onlyMain, err := optionalBoolQuery(q, "only_main_content"); err != nil {
		writeError(r.Context(), w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	} else {
		req.OnlyMainContent = onlyMain
	}
	forceFresh, err := boolQuery(q, "force_fresh", false)
	if err != nil {
		writeError(r.Context(), w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	req.ForceFresh = forceFresh
	s.doExtract(w, r, req)
}

func (s *Server) doExtract(w http.ResponseWriter, r *http.Request, req extract.Request) {
	resp, err := s.opts.Extractor.Extract(r.Context(), req)
	if err != nil {
		var (
			invalid *extract.InvalidRequestError
			unknown *extract.UnknownProviderError
		)
		switch {
		case errors.As(err, &invalid):
			writeErrorHintParam(r.Context(), w, http.StatusBadRequest, "invalid_request", err.Error(), errorHint(err, "use 1-20 valid http(s) URLs and an extractor name from auto, "+strings.Join(provider.ExtractPriority(), ", ")+", native"), invalid.Param)
		case errors.As(err, &unknown):
			writeErrorHint(r.Context(), w, http.StatusBadRequest, "invalid_request", err.Error(), errorHint(err, "use 1-20 valid http(s) URLs and an extractor name from auto, "+strings.Join(provider.ExtractPriority(), ", ")+", native"))
		case errors.Is(err, extract.ErrNoProviders):
			writeErrorHint(r.Context(), w, http.StatusServiceUnavailable, "no_providers", err.Error(), errorHint(err, "configure an extraction provider key or ensure native extraction is available"))
		case errors.Is(err, context.Canceled):
			writeErrorHint(r.Context(), w, http.StatusGatewayTimeout, "canceled", "request canceled", "retry the request if the result is still needed")
		case errors.Is(err, context.DeadlineExceeded), strings.Contains(err.Error(), "timed out"):
			writeErrorHint(r.Context(), w, http.StatusGatewayTimeout, "timeout", truncateMessage(err.Error()), "retry with fewer URLs or a longer TRELLIS_EXTRACT_TIMEOUT")
		default:
			writeErrorHint(r.Context(), w, http.StatusInternalServerError, "internal_error", "internal server error", "retry later; if the problem persists, check server logs and /v1/health")
		}
		return
	}
	setProviderUsed(r.Context(), extractProviderUsed(resp.Results))
	status := http.StatusOK
	retryAfter := 0
	if len(resp.Results) == 0 && len(resp.Errors) > 0 {
		status = http.StatusBadGateway
		retryAfter = extractRetryAfter(resp)
		if retryAfter > 0 && w.Header().Get("Retry-After") == "" {
			w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
		}
		providerRateLimited := false
		for i := range resp.Errors {
			if isRateLimitCode(string(resp.Errors[i].Code)) || errorAttemptsRateLimited(resp.Errors[i].Attempts) {
				providerRateLimited = true
				break
			}
		}
		recordTelemetryAPIError(r.Context(), "provider_error", "extraction failed for all requested URLs",
			telemetry.FormatProviderFailures(extractProviderFailures(resp.Errors)),
			status, retryAfter, len(resp.Errors), providerRateLimited)
	} else if len(resp.Results) > 0 && len(resp.Errors) > 0 {
		recordTelemetryProviderIssues(r.Context(), len(resp.Errors),
			telemetry.FormatProviderFailures(extractProviderFailures(resp.Errors)))
	}
	buf := acquireBuf()
	dst := appendExtractResponseWithRequestID((*buf)[:0], resp, reqid.FromContext(r.Context()))
	writeJSON(w, status, dst)
	releaseBuf(buf)
}

func isRateLimitCode(code string) bool {
	return code == "rate_limited" || code == "quota_exceeded"
}

func errorAttemptsRateLimited(attempts []provider.ErrorInfo) bool {
	for i := range attempts {
		if isRateLimitCode(string(attempts[i].Code)) {
			return true
		}
	}
	return false
}

func extractRetryAfter(resp *extract.Response) int {
	if resp == nil {
		return 0
	}
	retryAfter := 0
	for i := range resp.Errors {
		if r := resp.Errors[i].RetryAfterSeconds; r > 0 && (retryAfter == 0 || r < retryAfter) {
			retryAfter = r
		}
	}
	return retryAfter
}

const (
	minResearchMaxPageChars  = 1
	maxResearchMaxPageChars  = 50000
	researchMaxPageCharsHint = "provide an integer from 1 to 50000"
)

func writeInvalidResearchMaxPageChars(ctx context.Context, w http.ResponseWriter, message string) {
	writeErrorHintParam(ctx, w, http.StatusBadRequest, "invalid_request", message, researchMaxPageCharsHint, "max_page_chars")
}

func (s *Server) handleResearchPost(w http.ResponseWriter, r *http.Request) {
	if s.opts.Researcher == nil {
		writeError(r.Context(), w, http.StatusServiceUnavailable, "unavailable", "research is not configured")
		return
	}
	buf := acquireBuf()
	defer releaseBuf(buf)
	body, err := readBody(r, s.opts.MaxBodyBytes, buf)
	if err != nil {
		if errors.Is(err, errBodyTooLarge) {
			writeError(r.Context(), w, http.StatusRequestEntityTooLarge, "payload_too_large", "request body exceeds limit")
			return
		}
		writeError(r.Context(), w, http.StatusBadRequest, "invalid_request", "failed to read request body")
		return
	}
	var maxPageCharsProbe struct {
		MaxPageChars jsontext.Value `json:"max_page_chars"`
	}
	if err := json.Unmarshal(body, &maxPageCharsProbe); err == nil &&
		len(maxPageCharsProbe.MaxPageChars) > 0 && string(maxPageCharsProbe.MaxPageChars) != "null" {
		var n int
		if err := json.Unmarshal(maxPageCharsProbe.MaxPageChars, &n); err != nil {
			writeInvalidResearchMaxPageChars(r.Context(), w, "max_page_chars must be an integer")
			return
		}
		if n < minResearchMaxPageChars || n > maxResearchMaxPageChars {
			writeInvalidResearchMaxPageChars(r.Context(), w, "max_page_chars must be between 1 and 50000")
			return
		}
	}
	var req research.Request
	if err := json.Unmarshal(body, &req); err != nil {
		writeError(r.Context(), w, http.StatusBadRequest, "invalid_json", "invalid JSON request body")
		return
	}
	s.doResearch(w, r, req)
}

func (s *Server) handleResearchGet(w http.ResponseWriter, r *http.Request) {
	if s.opts.Researcher == nil {
		writeError(r.Context(), w, http.StatusServiceUnavailable, "unavailable", "research is not configured")
		return
	}
	q := r.URL.Query()
	req := research.Request{
		Query:          firstNonEmpty(q.Get("q"), q.Get("query")),
		Mode:           q.Get("mode"),
		Intent:         q.Get("intent"),
		Strategy:       q.Get("strategy"),
		IncludeDomains: provider.StringList(parseCSV(q["include_domains"])),
		ExcludeDomains: provider.StringList(parseCSV(q["exclude_domains"])),
		FromDate:       q.Get("from_date"),
		ToDate:         q.Get("to_date"),
		Cursor:         q.Get("cursor"),
	}
	for _, item := range []struct {
		name string
		dst  *int
	}{
		{"web_max_results", &req.WebMaxResults},
		{"scrape_top_n", &req.ScrapeTopN},
		{"page_size", &req.PageSize},
	} {
		if raw := q.Get(item.name); raw != "" {
			n, err := strconv.Atoi(raw)
			if err != nil {
				writeError(r.Context(), w, http.StatusBadRequest, "invalid_request", item.name+" must be an integer")
				return
			}
			*item.dst = n
		}
	}
	if raw := q.Get("max_page_chars"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil {
			writeInvalidResearchMaxPageChars(r.Context(), w, "max_page_chars must be an integer")
			return
		}
		if n < minResearchMaxPageChars || n > maxResearchMaxPageChars {
			writeInvalidResearchMaxPageChars(r.Context(), w, "max_page_chars must be between 1 and 50000")
			return
		}
		req.MaxPageChars = n
	}
	synthesize, err := boolQuery(q, "synthesize", false)
	if err != nil {
		writeError(r.Context(), w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	req.Synthesize = synthesize
	s.doResearch(w, r, req)
}

func (s *Server) doResearch(w http.ResponseWriter, r *http.Request, req research.Request) {
	resp, err := s.opts.Researcher.Research(r.Context(), req)
	if err != nil {
		var (
			allFailed           *search.AllFailedError
			unknownSearch       *search.UnknownProviderError
			unknownExtract      *extract.UnknownProviderError
			invalidContinuation *research.InvalidContinuationError
		)
		switch {
		case errors.Is(err, research.ErrInvalidCursor):
			writeErrorHint(r.Context(), w, http.StatusBadRequest, "invalid_cursor", err.Error(), "start a new research request without a cursor")
		case errors.Is(err, research.ErrCursorExpired):
			writeErrorHint(r.Context(), w, http.StatusGone, "cursor_expired", err.Error(), "cursor expired; rerun research without a cursor")
		case errors.Is(err, research.ErrSynthesisUnavailable):
			writeErrorHint(r.Context(), w, http.StatusServiceUnavailable, "synthesis_unavailable", err.Error(), "research synthesis is not configured; set synthesize=false")
		case errors.Is(err, research.ErrEmptyQuery):
			writeErrorHint(r.Context(), w, http.StatusBadRequest, "invalid_request", err.Error(), "provide a non-empty query string")
		case errors.Is(err, research.ErrUnsupportedMode):
			writeErrorHint(r.Context(), w, http.StatusBadRequest, "invalid_request", err.Error(), "use one of: auto, web, news, docs, research, github, pdf")
		case errors.Is(err, research.ErrInvalidStrategy):
			writeErrorHint(r.Context(), w, http.StatusBadRequest, "invalid_request", err.Error(), "use strategy=auto, fast, balanced, verify, or deep")
		case errors.Is(err, research.ErrSynthesizeWithCursor):
			writeErrorHint(r.Context(), w, http.StatusBadRequest, "invalid_request", err.Error(), "start a new research request without a cursor or omit synthesize")
		case errors.As(err, &invalidContinuation):
			writeErrorHintParam(r.Context(), w, http.StatusBadRequest, "invalid_request", err.Error(), invalidContinuation.Hint(), invalidContinuation.Param)
		case errors.As(err, &allFailed):
			writeAPIError(r.Context(), w, http.StatusBadGateway, apiErrorEnvelope{
				Code:              "provider_error",
				Message:           truncateMessage(err.Error()),
				Hint:              "call trellis_health to inspect provider status, retry with strategy=fast, or specify a provider",
				Status:            http.StatusBadGateway,
				Retryable:         allFailedRetryable(allFailed),
				RetryAfterSeconds: allFailedRetryAfter(allFailed),
				DocsURL:           allFailedDocsURL(allFailed.Errors),
				ProviderErrors:    allFailed.Errors,
			})
		case errors.Is(err, search.ErrNoProviders), errors.Is(err, extract.ErrNoProviders):
			writeErrorHint(r.Context(), w, http.StatusServiceUnavailable, "no_providers", err.Error(), errorHint(err, "configure at least one provider API key, then retry or call trellis_health"))
		case errors.As(err, &unknownSearch), errors.As(err, &unknownExtract):
			writeErrorHint(r.Context(), w, http.StatusBadRequest, "invalid_request", err.Error(), "use one of the configured provider names (call trellis_health or GET /v1/health to see them)")
		case errors.Is(err, search.ErrEmptyQuery):
			writeErrorHint(r.Context(), w, http.StatusBadRequest, "invalid_request", err.Error(), "provide a non-empty query string")
		case errors.Is(err, context.Canceled):
			writeErrorHint(r.Context(), w, http.StatusGatewayTimeout, "canceled", err.Error(), "retry the request if the result is still needed")
		case errors.Is(err, context.DeadlineExceeded), strings.Contains(err.Error(), "timed out"):
			writeErrorHint(r.Context(), w, http.StatusGatewayTimeout, "timeout", truncateMessage(err.Error()), "retry with fewer results or lower scrape_top_n")
		default:
			info := provider.ClassifyError(err)
			retryAfter := info.RetryAfterSeconds
			status := http.StatusBadGateway
			writeAPIError(r.Context(), w, status, apiErrorEnvelope{
				Code:              "provider_error",
				Message:           truncateMessage(err.Error()),
				Hint:              info.Hint,
				Status:            status,
				Retryable:         info.Retryable,
				RetryAfterSeconds: retryAfter,
				Param:             info.Param,
				DocsURL:           info.DocsURL,
				UpstreamCode:      info.UpstreamCode,
			})
		}
		return
	}
	setProviderUsed(r.Context(), researchProviderUsed(resp))
	if issues, details := researchProviderIssues(resp); issues > 0 {
		recordTelemetryProviderIssues(r.Context(), issues, details)
	}
	buf := acquireBuf()
	dst := appendResearchResponse((*buf)[:0], resp)
	writeJSON(w, http.StatusOK, dst)
	releaseBuf(buf)
}

func (s *Server) handleMapPost(w http.ResponseWriter, r *http.Request) {
	if s.opts.Mapper == nil {
		writeError(r.Context(), w, http.StatusServiceUnavailable, "unavailable", "map is not configured")
		return
	}
	buf := acquireBuf()
	defer releaseBuf(buf)
	body, err := readBody(r, s.opts.MaxBodyBytes, buf)
	if err != nil {
		if errors.Is(err, errBodyTooLarge) {
			writeError(r.Context(), w, http.StatusRequestEntityTooLarge, "payload_too_large", "request body exceeds limit")
			return
		}
		writeError(r.Context(), w, http.StatusBadRequest, "invalid_request", "failed to read request body")
		return
	}
	var req extract.MapRequest
	if err := json.Unmarshal(body, &req); err != nil {
		writeError(r.Context(), w, http.StatusBadRequest, "invalid_json", "invalid JSON request body")
		return
	}
	if strings.TrimSpace(req.URL) == "" {
		writeError(r.Context(), w, http.StatusBadRequest, "invalid_request", "url is required")
		return
	}
	s.doMap(w, r, req)
}

func (s *Server) handleMapGet(w http.ResponseWriter, r *http.Request) {
	if s.opts.Mapper == nil {
		writeError(r.Context(), w, http.StatusServiceUnavailable, "unavailable", "map is not configured")
		return
	}
	q := r.URL.Query()
	req := extract.MapRequest{
		URL:       strings.TrimSpace(q.Get("url")),
		Query:     firstNonEmpty(q.Get("q"), q.Get("query")),
		Provider:  q.Get("provider"),
		Providers: provider.StringList(parseCSV(q["providers"])),
	}
	if req.URL == "" {
		writeError(r.Context(), w, http.StatusBadRequest, "invalid_request", "url is required")
		return
	}
	if raw := q.Get("max_results"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil {
			writeError(r.Context(), w, http.StatusBadRequest, "invalid_request", "max_results must be an integer")
			return
		}
		req.MaxResults = n
	}
	var err error
	if req.IncludeSubdomains, err = boolQuery(q, "include_subdomains", false); err != nil {
		writeError(r.Context(), w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	if req.ForceFresh, err = boolQuery(q, "force_fresh", false); err != nil {
		writeError(r.Context(), w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	s.doMap(w, r, req)
}

func (s *Server) doMap(w http.ResponseWriter, r *http.Request, req extract.MapRequest) {
	resp, err := s.opts.Mapper.Map(r.Context(), req)
	if err != nil {
		var (
			invalid *extract.InvalidRequestError
			unknown *extract.UnknownProviderError
			mapErr  *extract.MapError
		)
		switch {
		case errors.As(err, &invalid):
			writeErrorHintParam(r.Context(), w, http.StatusBadRequest, "invalid_request", err.Error(), errorHint(err, "provide a valid http(s) URL and a configured map provider such as firecrawl or tavily; call trellis_health to see providers"), invalid.Param)
		case errors.As(err, &unknown):
			writeErrorHint(r.Context(), w, http.StatusBadRequest, "invalid_request", err.Error(), errorHint(err, "provide a valid http(s) URL and a configured map provider such as firecrawl or tavily; call trellis_health to see providers"))
		case errors.Is(err, extract.ErrNoProviders):
			writeErrorHint(r.Context(), w, http.StatusServiceUnavailable, "no_providers", err.Error(), errorHint(err, "configure a map-capable provider key (Firecrawl or Tavily) or call trellis_health"))
		case errors.As(err, &mapErr):
			retryable, retryAfter := mapAttemptsRetry(mapErr.Attempts)
			upstreamCode, param, docsURL := mapAttemptsMetadata(mapErr.Attempts)
			if docsURL == "" {
				docsURL = provider.ErrorsDocsURL
			}
			writeAPIError(r.Context(), w, http.StatusBadGateway, apiErrorEnvelope{
				Code:              "provider_error",
				Message:           truncateMessage(err.Error()),
				Hint:              "call trellis_health to inspect provider status or retry with another map provider",
				Status:            http.StatusBadGateway,
				Retryable:         retryable,
				RetryAfterSeconds: retryAfter,
				Param:             param,
				DocsURL:           docsURL,
				UpstreamCode:      upstreamCode,
				Attempts:          mapErr.Attempts,
			})
		case errors.Is(err, context.DeadlineExceeded):
			writeErrorHint(r.Context(), w, http.StatusGatewayTimeout, "timeout", "map timed out", "retry with a smaller max_results, a narrower query, or a specific provider")
		case errors.Is(err, context.Canceled):
			writeErrorHint(r.Context(), w, http.StatusGatewayTimeout, "canceled", "request canceled", "retry the request if the result is still needed")
		default:
			info := provider.ClassifyError(err)
			writeAPIError(r.Context(), w, http.StatusBadGateway, apiErrorEnvelope{
				Code:              "provider_error",
				Message:           truncateMessage(err.Error()),
				Hint:              info.Hint,
				Status:            http.StatusBadGateway,
				Retryable:         info.Retryable,
				RetryAfterSeconds: info.RetryAfterSeconds,
				Param:             info.Param,
				DocsURL:           info.DocsURL,
				UpstreamCode:      info.UpstreamCode,
			})
		}
		return
	}
	setProviderUsed(r.Context(), resp.Provider)
	buf := acquireBuf()
	dst := appendMapResponse((*buf)[:0], resp)
	writeJSON(w, http.StatusOK, dst)
	releaseBuf(buf)
}

func mapAttemptsMetadata(attempts []provider.ErrorInfo) (upstreamCode, param, docsURL string) {
	for i := range attempts {
		if upstreamCode == "" {
			upstreamCode = attempts[i].UpstreamCode
		}
		if param == "" {
			param = attempts[i].Param
		}
		if docsURL == "" {
			docsURL = attempts[i].DocsURL
		}
	}
	return upstreamCode, param, docsURL
}

func mapAttemptsRetry(attempts []provider.ErrorInfo) (bool, int) {
	retryable := false
	retryAfter := 0
	for i := range attempts {
		if attempts[i].Retryable {
			retryable = true
		}
		if r := attempts[i].RetryAfterSeconds; r > 0 && (retryAfter == 0 || r < retryAfter) {
			retryAfter = r
		}
	}
	return retryable, retryAfter
}

func extractProviderUsed(results []provider.ExtractResult) string {
	var b strings.Builder
	seen := make(map[string]struct{}, len(results))
	for i := range results {
		appendProviderName(&b, seen, results[i].Provider)
	}
	return b.String()
}

func researchProviderUsed(resp *research.Response) string {
	if resp.Evidence != nil && len(resp.Evidence.ProvidersConsulted) > 0 {
		return strings.Join(resp.Evidence.ProvidersConsulted, "+")
	}
	var b strings.Builder
	seen := make(map[string]struct{}, len(resp.WebResults))
	for i := range resp.WebResults {
		appendProviderName(&b, seen, resp.WebResults[i].Provider)
	}
	return b.String()
}

// researchProviderIssues counts failed search providers and failed scraped
// pages and formats their provider codes without page URLs.
func researchProviderIssues(resp *research.Response) (int, string) {
	if resp == nil {
		return 0, ""
	}
	count := len(resp.ProviderErrors)
	for i := range resp.ScrapedPages {
		page := &resp.ScrapedPages[i]
		if page.Error != "" || page.ErrorCode != "" {
			count++
		}
	}
	if count == 0 {
		return 0, ""
	}
	failures := make([]telemetry.ProviderFailure, 0, count)
	failures = append(failures, searchProviderFailures(resp.ProviderErrors)...)
	for i := range resp.ScrapedPages {
		page := &resp.ScrapedPages[i]
		if page.Error == "" && page.ErrorCode == "" {
			continue
		}
		failures = append(failures, telemetry.ProviderFailure{
			Provider:          page.Provider,
			Code:              string(page.ErrorCode),
			RetryAfterSeconds: page.RetryAfterSeconds,
		})
	}
	return count, telemetry.FormatProviderFailures(failures)
}

func appendProviderName(b *strings.Builder, seen map[string]struct{}, name string) {
	if name == "" {
		return
	}
	if _, dup := seen[name]; dup {
		return
	}
	seen[name] = struct{}{}
	if b.Len() > 0 {
		b.WriteByte('+')
	}
	b.WriteString(name)
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

func parseCSV(values []string) []string {
	var out []string
	for _, value := range values {
		for part := range strings.SplitSeq(value, ",") {
			if part = strings.TrimSpace(part); part != "" {
				out = append(out, part)
			}
		}
	}
	return out
}

func boolQuery(q url.Values, name string, def bool) (bool, error) {
	v := q.Get(name)
	if v == "" {
		return def, nil
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		return false, errors.New(name + " must be a boolean")
	}
	return b, nil
}

func optionalBoolQuery(q url.Values, name string) (*bool, error) {
	v := q.Get(name)
	if v == "" {
		return nil, nil
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		return nil, errors.New(name + " must be a boolean")
	}
	return &b, nil
}

func truncateMessage(message string) string {
	message = strings.Join(strings.Fields(message), " ")
	const max = 512
	if len(message) > max {
		message = message[:max] + "..."
	}
	return message
}

// readBody reads at most max bytes into the caller's pooled buffer. The
// returned slice aliases *buf and stays valid until the buffer is released.
func readBody(r *http.Request, max int64, buf *[]byte) ([]byte, error) {
	if r.ContentLength > max {
		return nil, errBodyTooLarge
	}
	b := (*buf)[:0]
	if cap(b) == 0 {
		b = make([]byte, 0, 4096)
	}
	reader := io.LimitReader(r.Body, max+1)
	for {
		if len(b) == cap(b) {
			newCap := cap(b) * 2
			if newCap < 4096 {
				newCap = 4096
			}
			if int64(newCap) > max+1 {
				newCap = int(max + 1)
			}
			if newCap <= len(b) {
				break
			}
			grown := make([]byte, len(b), newCap)
			copy(grown, b)
			b = grown
		}
		n, err := reader.Read(b[len(b):cap(b)])
		b = b[:len(b)+n]
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
	}
	if int64(len(b)) > max {
		return nil, errBodyTooLarge
	}
	*buf = b[:0]
	return b, nil
}

func acquireBuf() *[]byte {
	return bufPool.Get().(*[]byte)
}

func releaseBuf(b *[]byte) {
	if cap(*b) > 1<<20 {
		return
	}
	*b = (*b)[:0]
	bufPool.Put(b)
}

func writeJSON(w http.ResponseWriter, status int, body []byte) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

// isDeterministicErrorCode reports codes whose failure is deterministic: the
// same request will fail again. Mirrors the MCP tool classification so REST and
// MCP agree on retryability.
func isDeterministicErrorCode(code string) bool {
	switch code {
	case "invalid_request", "invalid_json", "invalid_cursor", "cursor_expired",
		"no_providers", "synthesis_unavailable", "unavailable",
		"not_found", "method_not_allowed", "payload_too_large",
		"unsupported_media_type", "internal_error",
		"unauthorized", "admin_required",
		"invalid_provider", "invalid_key", "invalid_label", "invalid_name",
		"invalid_role", "invalid_limit", "duplicate_key", "key_not_found",
		"env_managed_key", "env_managed_token", "token_not_found",
		"last_admin_token", "cannot_modify_current_token":
		return true
	default:
		return false
	}
}

// errorRetryable reports whether an error envelope derived from status and code
// is retryable. Deterministic failures are never retryable, even when they use
// a transient-looking status such as 503.
func errorRetryable(status int, code string) bool {
	if isDeterministicErrorCode(code) {
		return false
	}
	switch status {
	case http.StatusTooManyRequests, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	default:
		return false
	}
}

func writeError(ctx context.Context, w http.ResponseWriter, status int, code, message string) {
	writeAPIError(ctx, w, status, apiErrorEnvelope{
		Code:      code,
		Message:   message,
		Status:    status,
		Retryable: errorRetryable(status, code),
	})
}

func writeErrorHint(ctx context.Context, w http.ResponseWriter, status int, code, message, hint string) {
	writeErrorHintParam(ctx, w, status, code, message, hint, "")
}

func writeErrorHintParam(ctx context.Context, w http.ResponseWriter, status int, code, message, hint, param string) {
	writeAPIError(ctx, w, status, apiErrorEnvelope{
		Code:      code,
		Message:   message,
		Hint:      hint,
		Param:     param,
		Status:    status,
		Retryable: errorRetryable(status, code),
	})
}

func writeAPIError(ctx context.Context, w http.ResponseWriter, status int, e apiErrorEnvelope) {
	if e.Status == 0 {
		e.Status = status
	}
	if e.Code == "" {
		e.Code = "internal_error"
	}
	if e.RequestID == "" {
		e.RequestID = reqid.FromContext(ctx)
	}
	if e.RetryAfterSeconds > 0 && w.Header().Get("Retry-After") == "" {
		w.Header().Set("Retry-After", strconv.Itoa(e.RetryAfterSeconds))
	}
	providerErrors := len(e.ProviderErrors)
	details := ""
	if providerErrors > 0 {
		details = telemetry.FormatProviderFailures(searchProviderFailures(e.ProviderErrors))
	} else if len(e.Attempts) > 0 {
		providerErrors = len(e.Attempts)
		details = telemetry.FormatProviderFailures(attemptsProviderFailures(e.Attempts))
	}
	providerRateLimited := false
	for i := range e.ProviderErrors {
		if isRateLimitCode(string(e.ProviderErrors[i].Code)) {
			providerRateLimited = true
			break
		}
	}
	for i := range e.Attempts {
		if isRateLimitCode(string(e.Attempts[i].Code)) {
			providerRateLimited = true
			break
		}
	}
	recordTelemetryAPIError(ctx, e.Code, e.Message, details, status, e.RetryAfterSeconds, providerErrors, providerRateLimited)
	buf := acquireBuf()
	dst := appendAPIError((*buf)[:0], e)
	writeJSON(w, status, dst)
	releaseBuf(buf)
}

func methodNotAllowed(ctx context.Context, w http.ResponseWriter, allow string) {
	w.Header().Set("Allow", allow)
	writeError(ctx, w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed")
}

func allFailedRetryable(err *search.AllFailedError) bool {
	if err == nil || len(err.Errors) == 0 {
		return true
	}
	for _, pe := range err.Errors {
		if pe.Retryable {
			return true
		}
	}
	return false
}

func allFailedDocsURL(errors []search.ProviderError) string {
	for i := range errors {
		if errors[i].Code != "" {
			return provider.ErrorsDocsURL + "#" + string(errors[i].Code)
		}
	}
	return provider.ErrorsDocsURL
}

func allFailedRetryAfter(err *search.AllFailedError) int {
	if err == nil {
		return 0
	}
	best := 0
	for _, pe := range err.Errors {
		if pe.RetryAfterSeconds > 0 && (best == 0 || pe.RetryAfterSeconds < best) {
			best = pe.RetryAfterSeconds
		}
	}
	return best
}

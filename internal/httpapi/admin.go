package httpapi

import (
	"context"
	"encoding/json/v2"
	"errors"
	"mime"
	"net/http"
	"strconv"
	"strings"

	"github.com/jveko/trellis/internal/admin"
	"github.com/jveko/trellis/internal/reqid"
	"github.com/jveko/trellis/internal/store"
	"github.com/jveko/trellis/internal/tokenauth"
)

// Admin is the key and token management dependency of the HTTP API.
type Admin interface {
	ListKeys() (admin.KeyList, error)
	AddKey(ctx context.Context, actor int64, provider, key, label string) (admin.KeyView, error)
	SetKeyActive(ctx context.Context, actor, id int64, active bool) (admin.KeyView, error)
	DeleteKey(ctx context.Context, actor, id int64) error
	ListTokens(actor int64) (admin.TokenList, error)
	CreateToken(ctx context.Context, actor int64, req admin.TokenCreateRequest) (admin.TokenCreateResult, error)
	SetTokenActive(ctx context.Context, actor, id int64, active bool) (admin.TokenView, error)
	DeleteToken(ctx context.Context, actor, id int64) error
}

type addKeyRequest struct {
	Provider string `json:"provider"`
	Key      string `json:"key"`
	Label    string `json:"label"`
}

type activeRequest struct {
	Active *bool `json:"active"`
}

type createTokenRequest struct {
	Name       string `json:"name"`
	Role       string `json:"role"`
	RPMLimit   int    `json:"rpm_limit"`
	DailyLimit int    `json:"daily_limit"`
}

type adminKeyEnvelope struct {
	Key admin.KeyView `json:"key"`
}

type adminTokenEnvelope struct {
	Token admin.TokenView `json:"token"`
}

type meEnvelope struct {
	Authenticated bool   `json:"authenticated"`
	Role          string `json:"role"`
	CanManage     bool   `json:"can_manage"`
	AuthRequired  bool   `json:"auth_required"`
}

// serveAdmin dispatches management endpoints. Auth wraps this handler in
// ServeHTTP; cross-origin protection wraps admin mutations (POST/PATCH/DELETE)
// only, while GET bypasses it.
func (s *Server) serveAdmin(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	ctx := r.Context()
	path := r.URL.Path

	switch {
	case path == "/v1/keys":
		switch r.Method {
		case http.MethodGet:
			s.handleListKeys(w, r)
		case http.MethodPost:
			s.handleAddKey(w, r)
		default:
			methodNotAllowed(ctx, w, "GET, POST")
		}
	case strings.HasPrefix(path, "/v1/keys/"):
		id, ok := parseAdminID(strings.TrimPrefix(path, "/v1/keys/"))
		if !ok {
			writeError(ctx, w, http.StatusNotFound, "not_found", "not found")
			return
		}
		switch r.Method {
		case http.MethodPatch:
			s.handleSetKeyActive(w, r, id)
		case http.MethodDelete:
			s.handleDeleteKey(w, r, id)
		default:
			methodNotAllowed(ctx, w, "PATCH, DELETE")
		}
	case path == "/v1/tokens":
		switch r.Method {
		case http.MethodGet:
			s.handleListTokens(w, r)
		case http.MethodPost:
			s.handleCreateToken(w, r)
		default:
			methodNotAllowed(ctx, w, "GET, POST")
		}
	case path == "/v1/stats":
		if r.Method != http.MethodGet {
			methodNotAllowed(ctx, w, "GET")
			return
		}
		s.handleStats(w, r)
	case path == "/v1/errors":
		if r.Method != http.MethodGet {
			methodNotAllowed(ctx, w, "GET")
			return
		}
		s.handleErrors(w, r)
	case strings.HasPrefix(path, "/v1/tokens/"):
		id, ok := parseAdminID(strings.TrimPrefix(path, "/v1/tokens/"))
		if !ok {
			writeError(ctx, w, http.StatusNotFound, "not_found", "not found")
			return
		}
		switch r.Method {
		case http.MethodPatch:
			s.handleSetTokenActive(w, r, id)
		case http.MethodDelete:
			s.handleDeleteToken(w, r, id)
		default:
			methodNotAllowed(ctx, w, "PATCH, DELETE")
		}
	default:
		writeError(ctx, w, http.StatusNotFound, "not_found", "not found")
	}
}

func (s *Server) handleListKeys(w http.ResponseWriter, r *http.Request) {
	list, err := s.opts.Admin.ListKeys()
	if err != nil {
		s.writeAdminError(r.Context(), w, err)
		return
	}
	writeAdminJSON(w, http.StatusOK, list)
}

func (s *Server) handleAddKey(w http.ResponseWriter, r *http.Request) {
	if !requireJSON(r) {
		writeError(r.Context(), w, http.StatusUnsupportedMediaType, "unsupported_media_type", "Content-Type must be application/json")
		return
	}
	var req addKeyRequest
	if status, code, message := s.decodeAdminJSON(r, &req); status != 0 {
		writeError(r.Context(), w, status, code, message)
		return
	}
	actor := tokenauth.TokenIDFromContext(r.Context())
	view, err := s.opts.Admin.AddKey(r.Context(), actor, req.Provider, req.Key, req.Label)
	if err != nil {
		s.writeAdminError(r.Context(), w, err)
		return
	}
	writeAdminJSON(w, http.StatusCreated, adminKeyEnvelope{Key: view})
}

func (s *Server) handleSetKeyActive(w http.ResponseWriter, r *http.Request, id int64) {
	if !requireJSON(r) {
		writeError(r.Context(), w, http.StatusUnsupportedMediaType, "unsupported_media_type", "Content-Type must be application/json")
		return
	}
	var req activeRequest
	if status, code, message := s.decodeAdminJSON(r, &req); status != 0 {
		writeError(r.Context(), w, status, code, message)
		return
	}
	if req.Active == nil {
		writeError(r.Context(), w, http.StatusBadRequest, "invalid_request", "active is required")
		return
	}
	actor := tokenauth.TokenIDFromContext(r.Context())
	view, err := s.opts.Admin.SetKeyActive(r.Context(), actor, id, *req.Active)
	if err != nil {
		s.writeAdminError(r.Context(), w, err)
		return
	}
	writeAdminJSON(w, http.StatusOK, adminKeyEnvelope{Key: view})
}

func (s *Server) handleDeleteKey(w http.ResponseWriter, r *http.Request, id int64) {
	actor := tokenauth.TokenIDFromContext(r.Context())
	if err := s.opts.Admin.DeleteKey(r.Context(), actor, id); err != nil {
		s.writeAdminError(r.Context(), w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleListTokens(w http.ResponseWriter, r *http.Request) {
	actor := tokenauth.TokenIDFromContext(r.Context())
	list, err := s.opts.Admin.ListTokens(actor)
	if err != nil {
		s.writeAdminError(r.Context(), w, err)
		return
	}
	writeAdminJSON(w, http.StatusOK, list)
}

func (s *Server) handleCreateToken(w http.ResponseWriter, r *http.Request) {
	if !requireJSON(r) {
		writeError(r.Context(), w, http.StatusUnsupportedMediaType, "unsupported_media_type", "Content-Type must be application/json")
		return
	}
	var req createTokenRequest
	if status, code, message := s.decodeAdminJSON(r, &req); status != 0 {
		writeError(r.Context(), w, status, code, message)
		return
	}
	actor := tokenauth.TokenIDFromContext(r.Context())
	result, err := s.opts.Admin.CreateToken(r.Context(), actor, admin.TokenCreateRequest{
		Name:       req.Name,
		Role:       req.Role,
		RPMLimit:   req.RPMLimit,
		DailyLimit: req.DailyLimit,
	})
	if err != nil {
		s.writeAdminError(r.Context(), w, err)
		return
	}
	writeAdminJSON(w, http.StatusCreated, result)
}

func (s *Server) handleSetTokenActive(w http.ResponseWriter, r *http.Request, id int64) {
	if !requireJSON(r) {
		writeError(r.Context(), w, http.StatusUnsupportedMediaType, "unsupported_media_type", "Content-Type must be application/json")
		return
	}
	var req activeRequest
	if status, code, message := s.decodeAdminJSON(r, &req); status != 0 {
		writeError(r.Context(), w, status, code, message)
		return
	}
	if req.Active == nil {
		writeError(r.Context(), w, http.StatusBadRequest, "invalid_request", "active is required")
		return
	}
	actor := tokenauth.TokenIDFromContext(r.Context())
	view, err := s.opts.Admin.SetTokenActive(r.Context(), actor, id, *req.Active)
	if err != nil {
		s.writeAdminError(r.Context(), w, err)
		return
	}
	writeAdminJSON(w, http.StatusOK, adminTokenEnvelope{Token: view})
}

func (s *Server) handleDeleteToken(w http.ResponseWriter, r *http.Request, id int64) {
	actor := tokenauth.TokenIDFromContext(r.Context())
	if err := s.opts.Admin.DeleteToken(r.Context(), actor, id); err != nil {
		s.writeAdminError(r.Context(), w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleMe(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if s.opts.Auth == nil {
		writeAdminJSON(w, http.StatusOK, meEnvelope{})
		return
	}
	res := s.opts.Auth.Identify(r)
	if ev := telemetryEventFromContext(r.Context()); ev != nil {
		ev.TokenID = res.TokenID
	}
	if !res.Allowed {
		if res.Status == http.StatusUnauthorized {
			w.Header().Set("WWW-Authenticate", "Bearer")
		}
		writeAPIError(r.Context(), w, res.Status, apiErrorEnvelope{
			Code:              res.Code,
			Message:           res.Message,
			Status:            res.Status,
			Retryable:         res.Status == http.StatusTooManyRequests || res.Status == http.StatusServiceUnavailable || res.Status == http.StatusGatewayTimeout,
			RetryAfterSeconds: res.RetryAfter,
		})
		return
	}
	writeAdminJSON(w, http.StatusOK, meEnvelope{
		Authenticated: res.TokenID != 0,
		Role:          res.Role,
		CanManage:     res.Role == store.TokenRoleAdmin,
		AuthRequired:  s.opts.Auth.RequireAuth(),
	})
}

func (s *Server) writeAdminError(ctx context.Context, w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, admin.ErrInvalidProvider):
		writeError(ctx, w, http.StatusBadRequest, "invalid_provider", "provider is not supported for API keys")
	case errors.Is(err, admin.ErrInvalidKey):
		writeError(ctx, w, http.StatusBadRequest, "invalid_key", "API key is not valid")
	case errors.Is(err, admin.ErrInvalidLabel):
		writeError(ctx, w, http.StatusBadRequest, "invalid_label", "label is not valid")
	case errors.Is(err, admin.ErrInvalidName):
		writeError(ctx, w, http.StatusBadRequest, "invalid_name", "token name is not valid")
	case errors.Is(err, admin.ErrInvalidRole):
		writeError(ctx, w, http.StatusBadRequest, "invalid_role", "token role must be standard or admin")
	case errors.Is(err, admin.ErrInvalidLimit):
		writeError(ctx, w, http.StatusBadRequest, "invalid_limit", "token limit is out of range")
	case errors.Is(err, store.ErrDuplicateKey):
		writeError(ctx, w, http.StatusConflict, "duplicate_key", "this key already exists for the provider")
	case errors.Is(err, store.ErrKeyNotFound):
		writeError(ctx, w, http.StatusNotFound, "key_not_found", "key not found")
	case errors.Is(err, admin.ErrEnvManagedKey):
		writeError(ctx, w, http.StatusConflict, "env_managed_key", "this key is set by an environment variable; remove it from the environment or disable it")
	case errors.Is(err, store.ErrEnvManagedToken):
		writeError(ctx, w, http.StatusConflict, "env_managed_token", "this token is managed by the environment; change or remove TRELLIS_ADMIN_TOKEN and restart")
	case errors.Is(err, store.ErrTokenNotFound):
		writeError(ctx, w, http.StatusNotFound, "token_not_found", "token not found")
	case errors.Is(err, store.ErrLastAdminToken):
		writeError(ctx, w, http.StatusConflict, "last_admin_token", "at least one active admin token is required")
	case errors.Is(err, admin.ErrCurrentToken):
		writeError(ctx, w, http.StatusConflict, "cannot_modify_current_token", "the token used for this request cannot be modified")
	default:
		if s.opts.Logger != nil {
			s.opts.Logger.Error("admin request failed", "request_id", reqid.FromContext(ctx), "error", err)
		}
		writeError(ctx, w, http.StatusInternalServerError, "internal_error", "internal server error")
	}
}

func parseAdminID(rest string) (int64, bool) {
	if rest == "" {
		return 0, false
	}
	for i := range len(rest) {
		if rest[i] < '0' || rest[i] > '9' {
			return 0, false
		}
	}
	id, err := strconv.ParseInt(rest, 10, 64)
	if err != nil || id <= 0 {
		return 0, false
	}
	return id, true
}

func requireJSON(r *http.Request) bool {
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	return err == nil && mediaType == "application/json"
}

// decodeAdminJSON reads and decodes a JSON request body with the configured
// size guard. A non-zero status reports the error to write.
func (s *Server) decodeAdminJSON(r *http.Request, dst any) (int, string, string) {
	buf := acquireBuf()
	defer releaseBuf(buf)
	body, err := readBody(r, s.opts.MaxBodyBytes, buf)
	if err != nil {
		if errors.Is(err, errBodyTooLarge) {
			return http.StatusRequestEntityTooLarge, "payload_too_large", "request body exceeds limit"
		}
		return http.StatusBadRequest, "invalid_request", "failed to read request body"
	}
	if err := json.Unmarshal(body, dst); err != nil {
		return http.StatusBadRequest, "invalid_json", "invalid JSON request body"
	}
	return 0, "", ""
}

func writeAdminJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Cache-Control", "no-store")
	body, err := json.Marshal(v)
	if err != nil {
		writeError(context.Background(), w, http.StatusInternalServerError, "internal_error", "internal server error")
		return
	}
	writeJSON(w, status, body)
}

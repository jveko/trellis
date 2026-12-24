package httpapi

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/jveko/trellis/internal/admin"
	"github.com/jveko/trellis/internal/store"
	"github.com/jveko/trellis/internal/tokenauth"
)

var _ Admin = (*stubAdmin)(nil)

type addKeyCall struct {
	Actor    int64
	Provider string
	Key      string
	Label    string
}

type activeCall struct {
	Actor  int64
	ID     int64
	Active bool
}

type deleteCall struct {
	Actor int64
	ID    int64
}

type createTokenCall struct {
	Actor int64
	Req   admin.TokenCreateRequest
}

type stubAdmin struct {
	listKeysFn       func() (admin.KeyList, error)
	addKeyFn         func(ctx context.Context, actor int64, provider, key, label string) (admin.KeyView, error)
	setKeyActiveFn   func(ctx context.Context, actor, id int64, active bool) (admin.KeyView, error)
	deleteKeyFn      func(ctx context.Context, actor, id int64) error
	listTokensFn     func(actor int64) (admin.TokenList, error)
	createTokenFn    func(ctx context.Context, actor int64, req admin.TokenCreateRequest) (admin.TokenCreateResult, error)
	setTokenActiveFn func(ctx context.Context, actor, id int64, active bool) (admin.TokenView, error)
	deleteTokenFn    func(ctx context.Context, actor, id int64) error

	listKeysCalls       int
	addKeyCalls         []addKeyCall
	setKeyActiveCalls   []activeCall
	deleteKeyCalls      []deleteCall
	listTokensActors    []int64
	createTokenCalls    []createTokenCall
	setTokenActiveCalls []activeCall
	deleteTokenCalls    []deleteCall
}

func (a *stubAdmin) ListKeys() (admin.KeyList, error) {
	a.listKeysCalls++
	if a.listKeysFn != nil {
		return a.listKeysFn()
	}
	return admin.KeyList{Keys: []admin.KeyView{}, Providers: []admin.ProviderOption{}}, nil
}

func (a *stubAdmin) AddKey(ctx context.Context, actor int64, provider, key, label string) (admin.KeyView, error) {
	a.addKeyCalls = append(a.addKeyCalls, addKeyCall{Actor: actor, Provider: provider, Key: key, Label: label})
	if a.addKeyFn != nil {
		return a.addKeyFn(ctx, actor, provider, key, label)
	}
	return admin.KeyView{}, nil
}

func (a *stubAdmin) SetKeyActive(ctx context.Context, actor, id int64, active bool) (admin.KeyView, error) {
	a.setKeyActiveCalls = append(a.setKeyActiveCalls, activeCall{Actor: actor, ID: id, Active: active})
	if a.setKeyActiveFn != nil {
		return a.setKeyActiveFn(ctx, actor, id, active)
	}
	return admin.KeyView{}, nil
}

func (a *stubAdmin) DeleteKey(ctx context.Context, actor, id int64) error {
	a.deleteKeyCalls = append(a.deleteKeyCalls, deleteCall{Actor: actor, ID: id})
	if a.deleteKeyFn != nil {
		return a.deleteKeyFn(ctx, actor, id)
	}
	return nil
}

func (a *stubAdmin) ListTokens(actor int64) (admin.TokenList, error) {
	a.listTokensActors = append(a.listTokensActors, actor)
	if a.listTokensFn != nil {
		return a.listTokensFn(actor)
	}
	return admin.TokenList{Tokens: []admin.TokenView{}, Defaults: admin.TokenDefaults{}}, nil
}

func (a *stubAdmin) CreateToken(ctx context.Context, actor int64, req admin.TokenCreateRequest) (admin.TokenCreateResult, error) {
	a.createTokenCalls = append(a.createTokenCalls, createTokenCall{Actor: actor, Req: req})
	if a.createTokenFn != nil {
		return a.createTokenFn(ctx, actor, req)
	}
	return admin.TokenCreateResult{}, nil
}

func (a *stubAdmin) SetTokenActive(ctx context.Context, actor, id int64, active bool) (admin.TokenView, error) {
	a.setTokenActiveCalls = append(a.setTokenActiveCalls, activeCall{Actor: actor, ID: id, Active: active})
	if a.setTokenActiveFn != nil {
		return a.setTokenActiveFn(ctx, actor, id, active)
	}
	return admin.TokenView{}, nil
}

func (a *stubAdmin) DeleteToken(ctx context.Context, actor, id int64) error {
	a.deleteTokenCalls = append(a.deleteTokenCalls, deleteCall{Actor: actor, ID: id})
	if a.deleteTokenFn != nil {
		return a.deleteTokenFn(ctx, actor, id)
	}
	return nil
}

func serveWithHeaders(t *testing.T, handler http.Handler, method, target string, body io.Reader, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, target, body)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

func assertNoStore(t *testing.T, rec *httptest.ResponseRecorder) {
	t.Helper()
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", got)
	}
}

func testKeyView(active bool) admin.KeyView {
	return admin.KeyView{
		ID:           12,
		Provider:     "tavily",
		Label:        "work",
		Masked:       "••••cret",
		Active:       active,
		Available:    active,
		Source:       "managed",
		FailureCount: 1,
		CreatedAt:    "2026-12-23T00:00:00Z",
		UpdatedAt:    "2026-12-23T01:00:00Z",
	}
}

type meResponseBody struct {
	Authenticated bool   `json:"authenticated"`
	Role          string `json:"role"`
	CanManage     bool   `json:"can_manage"`
	AuthRequired  bool   `json:"auth_required"`
}

func TestAdminRoutesFailClosedAndRequireAdmin(t *testing.T) {
	t.Parallel()

	st, _ := openTestStore(t)
	standard, err := st.CreateTokenWithRole("standard", store.TokenRoleStandard, 0, 0)
	if err != nil {
		t.Fatalf("CreateTokenWithRole(standard): %v", err)
	}
	adminTok, err := st.CreateTokenWithRole("admin", store.TokenRoleAdmin, 0, 0)
	if err != nil {
		t.Fatalf("CreateTokenWithRole(admin): %v", err)
	}

	paths := []string{"/v1/keys", "/v1/tokens"}

	t.Run("admin_nil_returns_404", func(t *testing.T) {
		guard := tokenauth.NewGuard(st, false, 0, 0)
		for _, path := range paths {
			srv := New(Options{Auth: guard})
			rec := serveWithHeaders(t, srv, http.MethodGet, path, nil, map[string]string{
				"Authorization": "Bearer " + adminTok.Token,
			})
			assertErrorResponse(t, rec, http.StatusNotFound, "not_found")
			assertNoStore(t, rec)
		}
	})

	t.Run("auth_nil_returns_404", func(t *testing.T) {
		for _, path := range paths {
			stub := &stubAdmin{}
			srv := New(Options{Admin: stub})
			rec := serveWithHeaders(t, srv, http.MethodGet, path, nil, nil)
			assertErrorResponse(t, rec, http.StatusNotFound, "not_found")
			assertNoStore(t, rec)
			if stub.listKeysCalls != 0 || len(stub.listTokensActors) != 0 {
				t.Errorf("%s admin was called with Auth nil", path)
			}
		}
	})

	for _, requireAuth := range []bool{false, true} {
		for _, path := range paths {
			t.Run(fmt.Sprintf("require_auth_%t_%s", requireAuth, path), func(t *testing.T) {
				guard := tokenauth.NewGuard(st, requireAuth, 0, 0)
				cases := []struct {
					name    string
					bearer  string
					status  int
					code    string
					message string
					wwwAuth string
					actor   int64
				}{
					{name: "no_token", status: http.StatusUnauthorized, code: "unauthorized", message: "missing API token", wwwAuth: "Bearer"},
					{name: "standard_token", bearer: standard.Token, status: http.StatusForbidden, code: "admin_required", message: "admin access required"},
					{name: "admin_token", bearer: adminTok.Token, status: http.StatusOK, actor: adminTok.ID},
					{name: "invalid_token", bearer: "tok-not-real", status: http.StatusUnauthorized, code: "unauthorized", message: "invalid API token", wwwAuth: "Bearer"},
				}
				for _, tc := range cases {
					t.Run(tc.name, func(t *testing.T) {
						stub := &stubAdmin{}
						srv := New(Options{Auth: guard, Admin: stub})
						headers := map[string]string{}
						if tc.bearer != "" {
							headers["Authorization"] = "Bearer " + tc.bearer
						}
						rec := serveWithHeaders(t, srv, http.MethodGet, path, nil, headers)
						if tc.status == http.StatusOK {
							assertJSONResponse(t, rec, http.StatusOK)
						} else {
							eb := assertErrorResponse(t, rec, tc.status, tc.code)
							if eb.Message != tc.message {
								t.Errorf("message = %q, want %q", eb.Message, tc.message)
							}
							if got := rec.Header().Get("WWW-Authenticate"); got != tc.wwwAuth {
								t.Errorf("WWW-Authenticate = %q, want %q", got, tc.wwwAuth)
							}
						}
						assertNoStore(t, rec)

						wantCalls := 0
						if tc.status == http.StatusOK {
							wantCalls = 1
						}
						if path == "/v1/keys" {
							if stub.listKeysCalls != wantCalls {
								t.Errorf("ListKeys calls = %d, want %d", stub.listKeysCalls, wantCalls)
							}
							return
						}
						if len(stub.listTokensActors) != wantCalls {
							t.Fatalf("ListTokens calls = %d, want %d", len(stub.listTokensActors), wantCalls)
						}
						if wantCalls == 1 && stub.listTokensActors[0] != tc.actor {
							t.Errorf("ListTokens actor = %d, want %d", stub.listTokensActors[0], tc.actor)
						}
					})
				}
			})
		}
	}
}

func TestMeEndpoint(t *testing.T) {
	t.Parallel()

	st, _ := openTestStore(t)
	standard, err := st.CreateTokenWithRole("standard", store.TokenRoleStandard, 0, 0)
	if err != nil {
		t.Fatalf("CreateTokenWithRole(standard): %v", err)
	}
	adminTok, err := st.CreateTokenWithRole("admin", store.TokenRoleAdmin, 0, 0)
	if err != nil {
		t.Fatalf("CreateTokenWithRole(admin): %v", err)
	}
	limitedAdmin, err := st.CreateTokenWithRole("limited-admin", store.TokenRoleAdmin, 1, 0)
	if err != nil {
		t.Fatalf("CreateTokenWithRole(limited-admin): %v", err)
	}

	const anonymousOpen = `{"authenticated":false,"role":"","can_manage":false,"auth_required":false}`
	const anonymousRequired = `{"authenticated":false,"role":"","can_manage":false,"auth_required":true}`

	getMe := func(t *testing.T, srv *Server, bearer string) *httptest.ResponseRecorder {
		t.Helper()
		var headers map[string]string
		if bearer != "" {
			headers = map[string]string{"Authorization": "Bearer " + bearer}
		}
		return serveWithHeaders(t, srv, http.MethodGet, "/v1/me", nil, headers)
	}
	decodeMe := func(t *testing.T, rec *httptest.ResponseRecorder) meResponseBody {
		t.Helper()
		var got meResponseBody
		decodeBody(t, rec.Body.Bytes(), &got)
		return got
	}

	openGuard := tokenauth.NewGuard(st, false, 0, 0)
	requiredGuard := tokenauth.NewGuard(st, true, 0, 0)

	t.Run("open_mode_anonymous", func(t *testing.T) {
		srv := New(Options{Auth: openGuard})
		rec := getMe(t, srv, "")
		assertJSONResponse(t, rec, http.StatusOK)
		assertNoStore(t, rec)
		if got := rec.Body.String(); got != anonymousOpen {
			t.Errorf("body = %s, want %s", got, anonymousOpen)
		}
		if got := rec.Header().Get("WWW-Authenticate"); got != "" {
			t.Errorf("WWW-Authenticate = %q, want empty", got)
		}
	})

	t.Run("open_mode_standard_token", func(t *testing.T) {
		srv := New(Options{Auth: openGuard})
		rec := getMe(t, srv, standard.Token)
		assertJSONResponse(t, rec, http.StatusOK)
		assertNoStore(t, rec)
		want := meResponseBody{Authenticated: true, Role: store.TokenRoleStandard}
		if got := decodeMe(t, rec); got != want {
			t.Errorf("me = %+v, want %+v", got, want)
		}
	})

	t.Run("open_mode_admin_token", func(t *testing.T) {
		srv := New(Options{Auth: openGuard})
		rec := getMe(t, srv, adminTok.Token)
		assertJSONResponse(t, rec, http.StatusOK)
		assertNoStore(t, rec)
		want := meResponseBody{Authenticated: true, Role: store.TokenRoleAdmin, CanManage: true}
		if got := decodeMe(t, rec); got != want {
			t.Errorf("me = %+v, want %+v", got, want)
		}
	})

	t.Run("open_mode_invalid_token", func(t *testing.T) {
		srv := New(Options{Auth: openGuard})
		rec := getMe(t, srv, "tok-invalid")
		eb := assertErrorResponse(t, rec, http.StatusUnauthorized, "unauthorized")
		if eb.Message != "invalid API token" {
			t.Errorf("message = %q, want invalid API token", eb.Message)
		}
		if got := rec.Header().Get("WWW-Authenticate"); got != "Bearer" {
			t.Errorf("WWW-Authenticate = %q, want Bearer", got)
		}
		assertNoStore(t, rec)
	})

	t.Run("required_mode_bypasses_global_auth", func(t *testing.T) {
		srv := New(Options{Auth: requiredGuard})
		rec := getMe(t, srv, "")
		assertJSONResponse(t, rec, http.StatusOK)
		assertNoStore(t, rec)
		if got := rec.Body.String(); got != anonymousRequired {
			t.Errorf("body = %s, want %s", got, anonymousRequired)
		}
	})

	t.Run("required_mode_standard_and_admin", func(t *testing.T) {
		srv := New(Options{Auth: requiredGuard})
		rec := getMe(t, srv, standard.Token)
		assertJSONResponse(t, rec, http.StatusOK)
		wantStandard := meResponseBody{Authenticated: true, Role: store.TokenRoleStandard, AuthRequired: true}
		if got := decodeMe(t, rec); got != wantStandard {
			t.Errorf("standard me = %+v, want %+v", got, wantStandard)
		}
		rec = getMe(t, srv, adminTok.Token)
		assertJSONResponse(t, rec, http.StatusOK)
		wantAdmin := meResponseBody{Authenticated: true, Role: store.TokenRoleAdmin, CanManage: true, AuthRequired: true}
		if got := decodeMe(t, rec); got != wantAdmin {
			t.Errorf("admin me = %+v, want %+v", got, wantAdmin)
		}
	})

	t.Run("never_consumes_quota", func(t *testing.T) {
		guard := tokenauth.NewGuard(st, true, 0, 0)
		stub := &stubAdmin{}
		srv := New(Options{Auth: guard, Admin: stub})
		for i := range 3 {
			rec := getMe(t, srv, limitedAdmin.Token)
			assertJSONResponse(t, rec, http.StatusOK)
			assertNoStore(t, rec)
			want := meResponseBody{Authenticated: true, Role: store.TokenRoleAdmin, CanManage: true, AuthRequired: true}
			if got := decodeMe(t, rec); got != want {
				t.Fatalf("call %d me = %+v, want %+v", i, got, want)
			}
			if got := rec.Header().Get("Retry-After"); got != "" {
				t.Errorf("call %d Retry-After = %q, want empty", i, got)
			}
		}
		rec := serveWithHeaders(t, srv, http.MethodGet, "/v1/tokens", nil, map[string]string{
			"Authorization": "Bearer " + limitedAdmin.Token,
		})
		assertJSONResponse(t, rec, http.StatusOK)
		if len(stub.listTokensActors) != 1 || stub.listTokensActors[0] != limitedAdmin.ID {
			t.Errorf("ListTokens actors = %v, want [%d]", stub.listTokensActors, limitedAdmin.ID)
		}
	})

	t.Run("post_method_not_allowed", func(t *testing.T) {
		srv := New(Options{Auth: requiredGuard})
		rec := serveWithHeaders(t, srv, http.MethodPost, "/v1/me", strings.NewReader(`{}`), nil)
		assertErrorResponse(t, rec, http.StatusMethodNotAllowed, "method_not_allowed")
		if got := rec.Header().Get("Allow"); got != "GET" {
			t.Errorf("Allow = %q, want GET", got)
		}
		assertNoStore(t, rec)
	})

	t.Run("auth_nil_anonymous", func(t *testing.T) {
		srv := New(Options{})
		rec := getMe(t, srv, "")
		assertJSONResponse(t, rec, http.StatusOK)
		assertNoStore(t, rec)
		if got := rec.Body.String(); got != anonymousOpen {
			t.Errorf("body = %s, want %s", got, anonymousOpen)
		}
	})
}

func TestAdminKeysEndpoints(t *testing.T) {
	t.Parallel()

	st, _ := openTestStore(t)
	adminTok, err := st.CreateTokenWithRole("admin", store.TokenRoleAdmin, 0, 0)
	if err != nil {
		t.Fatalf("CreateTokenWithRole(admin): %v", err)
	}
	guard := tokenauth.NewGuard(st, false, 0, 0)

	authHeaders := func(contentType string, extra map[string]string) map[string]string {
		h := map[string]string{"Authorization": "Bearer " + adminTok.Token}
		if contentType != "" {
			h["Content-Type"] = contentType
		}
		for k, v := range extra {
			h[k] = v
		}
		return h
	}
	activeView := testKeyView(true)
	inactiveView := testKeyView(false)
	keyList := admin.KeyList{
		Keys: []admin.KeyView{activeView},
		Providers: []admin.ProviderOption{
			{Name: "tavily", EnvVars: []string{"TRELLIS_TAVILY_API_KEY", "TRELLIS_TAVILY_API_KEYS"}},
		},
	}

	t.Run("get_keys", func(t *testing.T) {
		stub := &stubAdmin{listKeysFn: func() (admin.KeyList, error) { return keyList, nil }}
		srv := New(Options{Auth: guard, Admin: stub})
		rec := serveWithHeaders(t, srv, http.MethodGet, "/v1/keys", nil, authHeaders("", nil))
		assertJSONResponse(t, rec, http.StatusOK)
		assertNoStore(t, rec)
		var got admin.KeyList
		decodeBody(t, rec.Body.Bytes(), &got)
		if !reflect.DeepEqual(got, keyList) {
			t.Errorf("GET /v1/keys = %+v, want %+v", got, keyList)
		}
		if strings.Contains(rec.Body.String(), "tvly-secret") {
			t.Errorf("GET /v1/keys leaked raw key: %s", rec.Body.String())
		}
		if stub.listKeysCalls != 1 {
			t.Errorf("ListKeys calls = %d, want 1", stub.listKeysCalls)
		}
	})

	t.Run("get_with_cross_origin_headers_passes", func(t *testing.T) {
		stub := &stubAdmin{listKeysFn: func() (admin.KeyList, error) { return keyList, nil }}
		srv := New(Options{Auth: guard, Admin: stub})
		rec := serveWithHeaders(t, srv, http.MethodGet, "/v1/keys", nil, authHeaders("", map[string]string{
			"Origin":         "http://evil.example",
			"Sec-Fetch-Site": "cross-site",
		}))
		assertJSONResponse(t, rec, http.StatusOK)
		assertNoStore(t, rec)
		var got admin.KeyList
		decodeBody(t, rec.Body.Bytes(), &got)
		if !reflect.DeepEqual(got, keyList) {
			t.Errorf("GET /v1/keys = %+v, want %+v", got, keyList)
		}
		if stub.listKeysCalls != 1 {
			t.Errorf("ListKeys calls = %d, want 1", stub.listKeysCalls)
		}
	})

	t.Run("post_key", func(t *testing.T) {
		stub := &stubAdmin{addKeyFn: func(context.Context, int64, string, string, string) (admin.KeyView, error) {
			return activeView, nil
		}}
		srv := New(Options{Auth: guard, Admin: stub})
		body := `{"provider":"tavily","key":"tvly-secret","label":"work"}`
		rec := serveWithHeaders(t, srv, http.MethodPost, "/v1/keys", strings.NewReader(body), authHeaders("application/json", nil))
		assertJSONResponse(t, rec, http.StatusCreated)
		assertNoStore(t, rec)
		if strings.Contains(rec.Body.String(), "tvly-secret") {
			t.Errorf("POST /v1/keys response leaked raw key: %s", rec.Body.String())
		}
		var got struct {
			Key admin.KeyView `json:"key"`
		}
		decodeBody(t, rec.Body.Bytes(), &got)
		if !reflect.DeepEqual(got.Key, activeView) {
			t.Errorf("POST /v1/keys key = %+v, want %+v", got.Key, activeView)
		}
		if len(stub.addKeyCalls) != 1 {
			t.Fatalf("AddKey calls = %d, want 1", len(stub.addKeyCalls))
		}
		call := stub.addKeyCalls[0]
		if call.Actor != adminTok.ID || call.Provider != "tavily" || call.Key != "tvly-secret" || call.Label != "work" {
			t.Errorf("AddKey args = %+v, want actor=%d provider=tavily key=tvly-secret label=work", call, adminTok.ID)
		}
	})

	t.Run("post_key_accepts_json_charset", func(t *testing.T) {
		stub := &stubAdmin{addKeyFn: func(context.Context, int64, string, string, string) (admin.KeyView, error) {
			return activeView, nil
		}}
		srv := New(Options{Auth: guard, Admin: stub})
		rec := serveWithHeaders(t, srv, http.MethodPost, "/v1/keys",
			strings.NewReader(`{"provider":"tavily","key":"tvly-secret"}`),
			authHeaders("application/json; charset=utf-8", nil))
		assertJSONResponse(t, rec, http.StatusCreated)
		assertNoStore(t, rec)
		if len(stub.addKeyCalls) != 1 {
			t.Fatalf("AddKey calls = %d, want 1", len(stub.addKeyCalls))
		}
		if stub.addKeyCalls[0].Label != "" {
			t.Errorf("label = %q, want empty", stub.addKeyCalls[0].Label)
		}
	})

	t.Run("content_type_required", func(t *testing.T) {
		cases := []struct {
			name    string
			method  string
			target  string
			body    string
			headers map[string]string
		}{
			{"post_missing", http.MethodPost, "/v1/keys", `{"provider":"tavily","key":"k"}`, authHeaders("", nil)},
			{"post_wrong", http.MethodPost, "/v1/keys", `{"provider":"tavily","key":"k"}`, authHeaders("text/plain", nil)},
			{"patch_missing", http.MethodPatch, "/v1/keys/12", `{"active":false}`, authHeaders("", nil)},
			{"patch_wrong", http.MethodPatch, "/v1/keys/12", `{"active":false}`, authHeaders("application/x-www-form-urlencoded", nil)},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				stub := &stubAdmin{}
				srv := New(Options{Auth: guard, Admin: stub})
				rec := serveWithHeaders(t, srv, tc.method, tc.target, strings.NewReader(tc.body), tc.headers)
				assertErrorResponse(t, rec, http.StatusUnsupportedMediaType, "unsupported_media_type")
				assertNoStore(t, rec)
				if len(stub.addKeyCalls) != 0 || len(stub.setKeyActiveCalls) != 0 {
					t.Errorf("admin called despite invalid content type: add=%v active=%v", stub.addKeyCalls, stub.setKeyActiveCalls)
				}
			})
		}
	})

	t.Run("malformed_and_invalid_bodies", func(t *testing.T) {
		cases := []struct {
			name    string
			method  string
			target  string
			body    string
			status  int
			code    string
			message string
		}{
			{"post_malformed", http.MethodPost, "/v1/keys", `{"provider":`, http.StatusBadRequest, "invalid_json", "invalid JSON request body"},
			{"patch_malformed", http.MethodPatch, "/v1/keys/12", `{"active":`, http.StatusBadRequest, "invalid_json", "invalid JSON request body"},
			{"patch_missing_active", http.MethodPatch, "/v1/keys/12", `{}`, http.StatusBadRequest, "invalid_request", "active is required"},
			{"patch_null_active", http.MethodPatch, "/v1/keys/12", `{"active":null}`, http.StatusBadRequest, "invalid_request", "active is required"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				stub := &stubAdmin{}
				srv := New(Options{Auth: guard, Admin: stub})
				rec := serveWithHeaders(t, srv, tc.method, tc.target, strings.NewReader(tc.body), authHeaders("application/json", nil))
				eb := assertErrorResponse(t, rec, tc.status, tc.code)
				if eb.Message != tc.message {
					t.Errorf("message = %q, want %q", eb.Message, tc.message)
				}
				assertNoStore(t, rec)
				if len(stub.addKeyCalls) != 0 || len(stub.setKeyActiveCalls) != 0 {
					t.Errorf("admin called on invalid body: add=%v active=%v", stub.addKeyCalls, stub.setKeyActiveCalls)
				}
			})
		}
	})

	t.Run("body_too_large", func(t *testing.T) {
		stub := &stubAdmin{}
		srv := New(Options{Auth: guard, Admin: stub, MaxBodyBytes: 16})
		postBody := `{"provider":"tavily","key":"tvly-secret"}`
		rec := serveWithHeaders(t, srv, http.MethodPost, "/v1/keys", strings.NewReader(postBody), authHeaders("application/json", nil))
		assertErrorResponse(t, rec, http.StatusRequestEntityTooLarge, "payload_too_large")
		assertNoStore(t, rec)
		patchBody := `{"active":false,"padding":"` + strings.Repeat("x", 32) + `"}`
		rec = serveWithHeaders(t, srv, http.MethodPatch, "/v1/keys/12", strings.NewReader(patchBody), authHeaders("application/json", nil))
		assertErrorResponse(t, rec, http.StatusRequestEntityTooLarge, "payload_too_large")
		assertNoStore(t, rec)
		if len(stub.addKeyCalls) != 0 || len(stub.setKeyActiveCalls) != 0 {
			t.Errorf("admin called on oversized body: add=%v active=%v", stub.addKeyCalls, stub.setKeyActiveCalls)
		}
	})

	t.Run("patch_key_active", func(t *testing.T) {
		stub := &stubAdmin{setKeyActiveFn: func(context.Context, int64, int64, bool) (admin.KeyView, error) {
			return inactiveView, nil
		}}
		srv := New(Options{Auth: guard, Admin: stub})
		rec := serveWithHeaders(t, srv, http.MethodPatch, "/v1/keys/12",
			strings.NewReader(`{"active":false}`), authHeaders("application/json", nil))
		assertJSONResponse(t, rec, http.StatusOK)
		assertNoStore(t, rec)
		var got struct {
			Key admin.KeyView `json:"key"`
		}
		decodeBody(t, rec.Body.Bytes(), &got)
		if !reflect.DeepEqual(got.Key, inactiveView) {
			t.Errorf("PATCH key = %+v, want %+v", got.Key, inactiveView)
		}
		if len(stub.setKeyActiveCalls) != 1 {
			t.Fatalf("SetKeyActive calls = %d, want 1", len(stub.setKeyActiveCalls))
		}
		call := stub.setKeyActiveCalls[0]
		if call.Actor != adminTok.ID || call.ID != 12 || call.Active {
			t.Errorf("SetKeyActive args = %+v, want actor=%d id=12 active=false", call, adminTok.ID)
		}
	})

	t.Run("delete_key", func(t *testing.T) {
		stub := &stubAdmin{}
		srv := New(Options{Auth: guard, Admin: stub})
		rec := serveWithHeaders(t, srv, http.MethodDelete, "/v1/keys/12", nil, authHeaders("", nil))
		if rec.Code != http.StatusNoContent {
			t.Fatalf("status = %d, want 204; body: %s", rec.Code, rec.Body.String())
		}
		if rec.Body.Len() != 0 {
			t.Errorf("204 body = %q, want empty", rec.Body.String())
		}
		assertNoStore(t, rec)
		if len(stub.deleteKeyCalls) != 1 {
			t.Fatalf("DeleteKey calls = %d, want 1", len(stub.deleteKeyCalls))
		}
		call := stub.deleteKeyCalls[0]
		if call.Actor != adminTok.ID || call.ID != 12 {
			t.Errorf("DeleteKey args = %+v, want actor=%d id=12", call, adminTok.ID)
		}

		rec = serveWithHeaders(t, srv, http.MethodDelete, "/v1/keys/12", nil, authHeaders("text/plain", nil))
		if rec.Code != http.StatusNoContent {
			t.Fatalf("DELETE with text/plain status = %d, want 204; body: %s", rec.Code, rec.Body.String())
		}
		if len(stub.deleteKeyCalls) != 2 {
			t.Errorf("DeleteKey calls = %d, want 2", len(stub.deleteKeyCalls))
		}
	})

	t.Run("invalid_ids_return_404", func(t *testing.T) {
		badPaths := []string{
			"/v1/keys/abc",
			"/v1/keys/12/extra",
			"/v1/keys/12/",
			"/v1/keys/0",
			"/v1/keys/-1",
			"/v1/keys/12abc",
			"/v1/keys/999999999999999999999999",
		}
		stub := &stubAdmin{}
		srv := New(Options{Auth: guard, Admin: stub})
		for _, path := range badPaths {
			for _, method := range []string{http.MethodGet, http.MethodPatch, http.MethodDelete} {
				rec := serveWithHeaders(t, srv, method, path, nil, authHeaders("", nil))
				assertErrorResponse(t, rec, http.StatusNotFound, "not_found")
				assertNoStore(t, rec)
			}
		}
		if stub.listKeysCalls != 0 || len(stub.setKeyActiveCalls) != 0 || len(stub.deleteKeyCalls) != 0 {
			t.Errorf("admin called for invalid ID: %+v", stub)
		}

		rec := serveWithHeaders(t, srv, http.MethodGet, "/v1/keys/abc", nil, nil)
		assertErrorResponse(t, rec, http.StatusUnauthorized, "unauthorized")
		if got := rec.Header().Get("WWW-Authenticate"); got != "Bearer" {
			t.Errorf("WWW-Authenticate = %q, want Bearer", got)
		}
		if stub.listKeysCalls != 0 {
			t.Errorf("ListKeys calls = %d, want 0 for unauthorized invalid ID", stub.listKeysCalls)
		}
	})

	t.Run("method_not_allowed", func(t *testing.T) {
		cases := []struct {
			method string
			target string
			allow  string
		}{
			{http.MethodPut, "/v1/keys", "GET, POST"},
			{http.MethodDelete, "/v1/keys", "GET, POST"},
			{http.MethodGet, "/v1/keys/12", "PATCH, DELETE"},
			{http.MethodPost, "/v1/keys/12", "PATCH, DELETE"},
		}
		stub := &stubAdmin{}
		srv := New(Options{Auth: guard, Admin: stub})
		for _, tc := range cases {
			rec := serveWithHeaders(t, srv, tc.method, tc.target, nil, authHeaders("", nil))
			assertErrorResponse(t, rec, http.StatusMethodNotAllowed, "method_not_allowed")
			if got := rec.Header().Get("Allow"); got != tc.allow {
				t.Errorf("%s %s Allow = %q, want %q", tc.method, tc.target, got, tc.allow)
			}
			assertNoStore(t, rec)
		}
		if stub.listKeysCalls != 0 || len(stub.addKeyCalls) != 0 || len(stub.setKeyActiveCalls) != 0 || len(stub.deleteKeyCalls) != 0 {
			t.Errorf("admin called for disallowed method: %+v", stub)
		}
	})

	t.Run("cross_origin_rejected", func(t *testing.T) {
		crossHeaders := func(ct string) map[string]string {
			return authHeaders(ct, map[string]string{
				"Origin":         "http://evil.example",
				"Sec-Fetch-Site": "cross-site",
			})
		}
		cases := []struct {
			name   string
			method string
			target string
			body   string
			ct     string
		}{
			{"post", http.MethodPost, "/v1/keys", `{"provider":"tavily","key":"tvly-secret"}`, "application/json"},
			{"patch", http.MethodPatch, "/v1/keys/12", `{"active":false}`, "application/json"},
			{"delete", http.MethodDelete, "/v1/keys/12", "", ""},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				stub := &stubAdmin{}
				srv := New(Options{Auth: guard, Admin: stub})
				var body io.Reader
				if tc.body != "" {
					body = strings.NewReader(tc.body)
				}
				rec := serveWithHeaders(t, srv, tc.method, tc.target, body, crossHeaders(tc.ct))
				if rec.Code != http.StatusForbidden {
					t.Fatalf("status = %d, want 403; body: %s", rec.Code, rec.Body.String())
				}
				assertNoStore(t, rec)
				if len(stub.addKeyCalls) != 0 || len(stub.setKeyActiveCalls) != 0 || len(stub.deleteKeyCalls) != 0 {
					t.Errorf("admin called for cross-origin request: %+v", stub)
				}
			})
		}
	})

	t.Run("cross_origin_wrapper_only_wraps_mutations", func(t *testing.T) {
		stub := &stubAdmin{}
		srv := New(Options{Auth: guard, Admin: stub})
		var wrapped []string
		inner := srv.adminHandler
		srv.adminHandler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			wrapped = append(wrapped, r.Method)
			inner.ServeHTTP(w, r)
		})

		rec := serveWithHeaders(t, srv, http.MethodGet, "/v1/keys", nil, authHeaders("", map[string]string{
			"Origin":         "http://evil.example",
			"Sec-Fetch-Site": "cross-site",
		}))
		assertJSONResponse(t, rec, http.StatusOK)
		assertNoStore(t, rec)
		if len(wrapped) != 0 {
			t.Errorf("GET passed through admin wrapper: %v", wrapped)
		}
		if stub.listKeysCalls != 1 {
			t.Errorf("ListKeys calls = %d, want 1", stub.listKeysCalls)
		}

		cases := []struct {
			method string
			target string
			body   string
		}{
			{http.MethodPost, "/v1/keys", `{"provider":"tavily","key":"tvly-secret"}`},
			{http.MethodPatch, "/v1/keys/12", `{"active":false}`},
			{http.MethodDelete, "/v1/keys/12", ""},
		}
		for _, tc := range cases {
			var body io.Reader
			if tc.body != "" {
				body = strings.NewReader(tc.body)
			}
			headers := authHeaders("", map[string]string{
				"Origin":         "http://evil.example",
				"Sec-Fetch-Site": "cross-site",
			})
			if tc.body != "" {
				headers["Content-Type"] = "application/json"
			}
			rec := serveWithHeaders(t, srv, tc.method, tc.target, body, headers)
			if rec.Code != http.StatusForbidden {
				t.Fatalf("%s status = %d, want 403; body: %s", tc.method, rec.Code, rec.Body.String())
			}
			assertNoStore(t, rec)
		}
		wantWrapped := []string{http.MethodPost, http.MethodPatch, http.MethodDelete}
		if !reflect.DeepEqual(wrapped, wantWrapped) {
			t.Errorf("wrapped methods = %v, want %v", wrapped, wantWrapped)
		}
		if len(stub.addKeyCalls) != 0 || len(stub.setKeyActiveCalls) != 0 || len(stub.deleteKeyCalls) != 0 {
			t.Errorf("admin called for cross-origin mutation: %+v", stub)
		}
	})

	t.Run("same_origin_passes", func(t *testing.T) {
		cases := []struct {
			name    string
			headers map[string]string
		}{
			{"sec_fetch_same_origin", map[string]string{"Sec-Fetch-Site": "same-origin"}},
			{"origin_matches_host", map[string]string{"Origin": "http://example.com"}},
			{"origin_and_same_site", map[string]string{"Origin": "http://example.com", "Sec-Fetch-Site": "same-origin"}},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				stub := &stubAdmin{addKeyFn: func(context.Context, int64, string, string, string) (admin.KeyView, error) {
					return activeView, nil
				}}
				srv := New(Options{Auth: guard, Admin: stub})
				rec := serveWithHeaders(t, srv, http.MethodPost, "/v1/keys",
					strings.NewReader(`{"provider":"tavily","key":"tvly-secret"}`),
					authHeaders("application/json", tc.headers))
				assertJSONResponse(t, rec, http.StatusCreated)
				if len(stub.addKeyCalls) != 1 {
					t.Errorf("AddKey calls = %d, want 1", len(stub.addKeyCalls))
				}
			})
		}
	})

	t.Run("errors_never_echo_raw_key", func(t *testing.T) {
		const rawKey = "tvly-super-secret-key-value"
		logLogger, logBuf := captureLogs()
		stub := &stubAdmin{addKeyFn: func(context.Context, int64, string, string, string) (admin.KeyView, error) {
			return admin.KeyView{}, admin.ErrInvalidKey
		}}
		srv := New(Options{Auth: guard, Admin: stub, Logger: logLogger})
		body := fmt.Sprintf(`{"provider":"tavily","key":%q}`, rawKey)
		rec := serveWithHeaders(t, srv, http.MethodPost, "/v1/keys", strings.NewReader(body), authHeaders("application/json", nil))
		eb := assertErrorResponse(t, rec, http.StatusBadRequest, "invalid_key")
		if eb.Message != "API key is not valid" {
			t.Errorf("message = %q, want API key is not valid", eb.Message)
		}
		assertNoStore(t, rec)
		if strings.Contains(rec.Body.String(), rawKey) {
			t.Errorf("response leaked raw key: %s", rec.Body.String())
		}
		if strings.Contains(logBuf.String(), rawKey) {
			t.Errorf("log leaked raw key: %s", logBuf.String())
		}
	})
}

func TestAdminTokensEndpoints(t *testing.T) {
	t.Parallel()

	st, _ := openTestStore(t)
	adminTok, err := st.CreateTokenWithRole("admin", store.TokenRoleAdmin, 0, 0)
	if err != nil {
		t.Fatalf("CreateTokenWithRole(admin): %v", err)
	}
	guard := tokenauth.NewGuard(st, false, 0, 0)

	authHeaders := func(contentType string, extra map[string]string) map[string]string {
		h := map[string]string{"Authorization": "Bearer " + adminTok.Token}
		if contentType != "" {
			h["Content-Type"] = contentType
		}
		for k, v := range extra {
			h[k] = v
		}
		return h
	}
	tokenView := admin.TokenView{
		ID:                  5,
		Name:                "agent",
		Role:                store.TokenRoleStandard,
		Active:              true,
		RPMLimit:            0,
		DailyLimit:          0,
		EffectiveRPMLimit:   60,
		EffectiveDailyLimit: 0,
		CreatedAt:           "2026-12-23T00:00:00Z",
		UpdatedAt:           "2026-12-23T01:00:00Z",
	}
	tokenList := admin.TokenList{
		Tokens:   []admin.TokenView{tokenView},
		Defaults: admin.TokenDefaults{RPMLimit: 60, DailyLimit: 0},
	}

	t.Run("get_tokens", func(t *testing.T) {
		stub := &stubAdmin{listTokensFn: func(int64) (admin.TokenList, error) { return tokenList, nil }}
		srv := New(Options{Auth: guard, Admin: stub})
		rec := serveWithHeaders(t, srv, http.MethodGet, "/v1/tokens", nil, authHeaders("", nil))
		assertJSONResponse(t, rec, http.StatusOK)
		assertNoStore(t, rec)
		var got admin.TokenList
		decodeBody(t, rec.Body.Bytes(), &got)
		if !reflect.DeepEqual(got, tokenList) {
			t.Errorf("GET /v1/tokens = %+v, want %+v", got, tokenList)
		}
		if len(stub.listTokensActors) != 1 || stub.listTokensActors[0] != adminTok.ID {
			t.Errorf("ListTokens actors = %v, want [%d]", stub.listTokensActors, adminTok.ID)
		}
		rawBody := rec.Body.String()
		var raw map[string]any
		decodeBody(t, rec.Body.Bytes(), &raw)
		if _, ok := raw["token"]; ok {
			t.Errorf("GET /v1/tokens response has top-level token field: %s", rawBody)
		}
		tokens, ok := raw["tokens"].([]any)
		if !ok || len(tokens) != 1 {
			t.Fatalf("GET /v1/tokens tokens = %#v, want 1 object", raw["tokens"])
		}
		if obj, ok := tokens[0].(map[string]any); ok {
			if _, ok := obj["token"]; ok {
				t.Errorf("GET /v1/tokens item has token field: %s", rawBody)
			}
		}
		if strings.Contains(rawBody, "tok-") {
			t.Errorf("GET /v1/tokens leaked raw token: %s", rawBody)
		}
	})

	t.Run("post_token_defaults", func(t *testing.T) {
		result := admin.TokenCreateResult{
			Token: "tok-created-once-secret",
			TokenMeta: admin.TokenView{
				ID:                6,
				Name:              "agent",
				Role:              store.TokenRoleStandard,
				Active:            true,
				EffectiveRPMLimit: 60,
				CreatedAt:         "2026-12-23T00:00:00Z",
				UpdatedAt:         "2026-12-23T00:00:00Z",
			},
		}
		stub := &stubAdmin{createTokenFn: func(context.Context, int64, admin.TokenCreateRequest) (admin.TokenCreateResult, error) {
			return result, nil
		}}
		srv := New(Options{Auth: guard, Admin: stub})
		rec := serveWithHeaders(t, srv, http.MethodPost, "/v1/tokens",
			strings.NewReader(`{"name":"agent"}`), authHeaders("application/json", nil))
		assertJSONResponse(t, rec, http.StatusCreated)
		assertNoStore(t, rec)
		var got struct {
			Token     string          `json:"token"`
			TokenMeta admin.TokenView `json:"token_meta"`
		}
		decodeBody(t, rec.Body.Bytes(), &got)
		if got.Token != result.Token || !reflect.DeepEqual(got.TokenMeta, result.TokenMeta) {
			t.Errorf("POST /v1/tokens = %+v, want token=%q meta=%+v", got, result.Token, result.TokenMeta)
		}
		if len(stub.createTokenCalls) != 1 {
			t.Fatalf("CreateToken calls = %d, want 1", len(stub.createTokenCalls))
		}
		call := stub.createTokenCalls[0]
		if call.Actor != adminTok.ID || call.Req != (admin.TokenCreateRequest{Name: "agent"}) {
			t.Errorf("CreateToken args = %+v, want actor=%d req={Name:agent}", call, adminTok.ID)
		}
	})

	t.Run("post_token_all_fields", func(t *testing.T) {
		stub := &stubAdmin{createTokenFn: func(context.Context, int64, admin.TokenCreateRequest) (admin.TokenCreateResult, error) {
			return admin.TokenCreateResult{Token: "tok-ops", TokenMeta: tokenView}, nil
		}}
		srv := New(Options{Auth: guard, Admin: stub})
		rec := serveWithHeaders(t, srv, http.MethodPost, "/v1/tokens",
			strings.NewReader(`{"name":"ops","role":"admin","rpm_limit":10,"daily_limit":20}`),
			authHeaders("application/json", nil))
		assertJSONResponse(t, rec, http.StatusCreated)
		assertNoStore(t, rec)
		if len(stub.createTokenCalls) != 1 {
			t.Fatalf("CreateToken calls = %d, want 1", len(stub.createTokenCalls))
		}
		want := admin.TokenCreateRequest{Name: "ops", Role: "admin", RPMLimit: 10, DailyLimit: 20}
		if got := stub.createTokenCalls[0]; got.Actor != adminTok.ID || got.Req != want {
			t.Errorf("CreateToken args = %+v, want actor=%d req=%+v", got, adminTok.ID, want)
		}
	})

	t.Run("content_type_required", func(t *testing.T) {
		cases := []struct {
			name    string
			method  string
			target  string
			body    string
			headers map[string]string
		}{
			{"post_missing", http.MethodPost, "/v1/tokens", `{"name":"agent"}`, authHeaders("", nil)},
			{"post_wrong", http.MethodPost, "/v1/tokens", `{"name":"agent"}`, authHeaders("text/plain", nil)},
			{"patch_missing", http.MethodPatch, "/v1/tokens/5", `{"active":true}`, authHeaders("", nil)},
			{"patch_wrong", http.MethodPatch, "/v1/tokens/5", `{"active":true}`, authHeaders("application/x-www-form-urlencoded", nil)},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				stub := &stubAdmin{}
				srv := New(Options{Auth: guard, Admin: stub})
				rec := serveWithHeaders(t, srv, tc.method, tc.target, strings.NewReader(tc.body), tc.headers)
				assertErrorResponse(t, rec, http.StatusUnsupportedMediaType, "unsupported_media_type")
				assertNoStore(t, rec)
				if len(stub.createTokenCalls) != 0 || len(stub.setTokenActiveCalls) != 0 {
					t.Errorf("admin called despite invalid content type: create=%v active=%v", stub.createTokenCalls, stub.setTokenActiveCalls)
				}
			})
		}
	})

	t.Run("malformed_and_invalid_bodies", func(t *testing.T) {
		cases := []struct {
			name    string
			method  string
			target  string
			body    string
			status  int
			code    string
			message string
		}{
			{"post_malformed", http.MethodPost, "/v1/tokens", `{"name":`, http.StatusBadRequest, "invalid_json", "invalid JSON request body"},
			{"patch_malformed", http.MethodPatch, "/v1/tokens/5", `{"active":`, http.StatusBadRequest, "invalid_json", "invalid JSON request body"},
			{"patch_missing_active", http.MethodPatch, "/v1/tokens/5", `{}`, http.StatusBadRequest, "invalid_request", "active is required"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				stub := &stubAdmin{}
				srv := New(Options{Auth: guard, Admin: stub})
				rec := serveWithHeaders(t, srv, tc.method, tc.target, strings.NewReader(tc.body), authHeaders("application/json", nil))
				eb := assertErrorResponse(t, rec, tc.status, tc.code)
				if eb.Message != tc.message {
					t.Errorf("message = %q, want %q", eb.Message, tc.message)
				}
				assertNoStore(t, rec)
				if len(stub.createTokenCalls) != 0 || len(stub.setTokenActiveCalls) != 0 {
					t.Errorf("admin called on invalid body: create=%v active=%v", stub.createTokenCalls, stub.setTokenActiveCalls)
				}
			})
		}
	})

	t.Run("patch_token_active", func(t *testing.T) {
		stub := &stubAdmin{setTokenActiveFn: func(context.Context, int64, int64, bool) (admin.TokenView, error) {
			return tokenView, nil
		}}
		srv := New(Options{Auth: guard, Admin: stub})
		rec := serveWithHeaders(t, srv, http.MethodPatch, "/v1/tokens/5",
			strings.NewReader(`{"active":true}`), authHeaders("application/json", nil))
		assertJSONResponse(t, rec, http.StatusOK)
		assertNoStore(t, rec)
		var got struct {
			Token admin.TokenView `json:"token"`
		}
		decodeBody(t, rec.Body.Bytes(), &got)
		if !reflect.DeepEqual(got.Token, tokenView) {
			t.Errorf("PATCH token = %+v, want %+v", got.Token, tokenView)
		}
		if len(stub.setTokenActiveCalls) != 1 {
			t.Fatalf("SetTokenActive calls = %d, want 1", len(stub.setTokenActiveCalls))
		}
		call := stub.setTokenActiveCalls[0]
		if call.Actor != adminTok.ID || call.ID != 5 || !call.Active {
			t.Errorf("SetTokenActive args = %+v, want actor=%d id=5 active=true", call, adminTok.ID)
		}
	})

	t.Run("delete_token", func(t *testing.T) {
		stub := &stubAdmin{}
		srv := New(Options{Auth: guard, Admin: stub})
		rec := serveWithHeaders(t, srv, http.MethodDelete, "/v1/tokens/5", nil, authHeaders("", nil))
		if rec.Code != http.StatusNoContent {
			t.Fatalf("status = %d, want 204; body: %s", rec.Code, rec.Body.String())
		}
		if rec.Body.Len() != 0 {
			t.Errorf("204 body = %q, want empty", rec.Body.String())
		}
		assertNoStore(t, rec)
		if len(stub.deleteTokenCalls) != 1 {
			t.Fatalf("DeleteToken calls = %d, want 1", len(stub.deleteTokenCalls))
		}
		call := stub.deleteTokenCalls[0]
		if call.Actor != adminTok.ID || call.ID != 5 {
			t.Errorf("DeleteToken args = %+v, want actor=%d id=5", call, adminTok.ID)
		}

		rec = serveWithHeaders(t, srv, http.MethodDelete, "/v1/tokens/5", nil, authHeaders("text/plain", nil))
		if rec.Code != http.StatusNoContent {
			t.Fatalf("DELETE with text/plain status = %d, want 204; body: %s", rec.Code, rec.Body.String())
		}
		if len(stub.deleteTokenCalls) != 2 {
			t.Errorf("DeleteToken calls = %d, want 2", len(stub.deleteTokenCalls))
		}
	})

	t.Run("invalid_ids_return_404", func(t *testing.T) {
		badPaths := []string{
			"/v1/tokens/abc",
			"/v1/tokens/5/extra",
			"/v1/tokens/5/",
			"/v1/tokens/0",
			"/v1/tokens/-1",
			"/v1/tokens/5abc",
		}
		stub := &stubAdmin{}
		srv := New(Options{Auth: guard, Admin: stub})
		for _, path := range badPaths {
			for _, method := range []string{http.MethodGet, http.MethodPatch, http.MethodDelete} {
				rec := serveWithHeaders(t, srv, method, path, nil, authHeaders("", nil))
				assertErrorResponse(t, rec, http.StatusNotFound, "not_found")
				assertNoStore(t, rec)
			}
		}
		if len(stub.listTokensActors) != 0 || len(stub.setTokenActiveCalls) != 0 || len(stub.deleteTokenCalls) != 0 {
			t.Errorf("admin called for invalid ID: %+v", stub)
		}
	})

	t.Run("method_not_allowed", func(t *testing.T) {
		cases := []struct {
			method string
			target string
			allow  string
		}{
			{http.MethodPut, "/v1/tokens", "GET, POST"},
			{http.MethodDelete, "/v1/tokens", "GET, POST"},
			{http.MethodGet, "/v1/tokens/5", "PATCH, DELETE"},
			{http.MethodPost, "/v1/tokens/5", "PATCH, DELETE"},
		}
		stub := &stubAdmin{}
		srv := New(Options{Auth: guard, Admin: stub})
		for _, tc := range cases {
			rec := serveWithHeaders(t, srv, tc.method, tc.target, nil, authHeaders("", nil))
			assertErrorResponse(t, rec, http.StatusMethodNotAllowed, "method_not_allowed")
			if got := rec.Header().Get("Allow"); got != tc.allow {
				t.Errorf("%s %s Allow = %q, want %q", tc.method, tc.target, got, tc.allow)
			}
			assertNoStore(t, rec)
		}
		if len(stub.listTokensActors) != 0 || len(stub.createTokenCalls) != 0 || len(stub.setTokenActiveCalls) != 0 || len(stub.deleteTokenCalls) != 0 {
			t.Errorf("admin called for disallowed method: %+v", stub)
		}
	})

	t.Run("cross_origin_rejected", func(t *testing.T) {
		crossHeaders := func(ct string) map[string]string {
			return authHeaders(ct, map[string]string{
				"Origin":         "http://evil.example",
				"Sec-Fetch-Site": "cross-site",
			})
		}
		cases := []struct {
			name   string
			method string
			target string
			body   string
			ct     string
		}{
			{"post", http.MethodPost, "/v1/tokens", `{"name":"agent"}`, "application/json"},
			{"patch", http.MethodPatch, "/v1/tokens/5", `{"active":true}`, "application/json"},
			{"delete", http.MethodDelete, "/v1/tokens/5", "", ""},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				stub := &stubAdmin{}
				srv := New(Options{Auth: guard, Admin: stub})
				var body io.Reader
				if tc.body != "" {
					body = strings.NewReader(tc.body)
				}
				rec := serveWithHeaders(t, srv, tc.method, tc.target, body, crossHeaders(tc.ct))
				if rec.Code != http.StatusForbidden {
					t.Fatalf("status = %d, want 403; body: %s", rec.Code, rec.Body.String())
				}
				assertNoStore(t, rec)
				if len(stub.createTokenCalls) != 0 || len(stub.setTokenActiveCalls) != 0 || len(stub.deleteTokenCalls) != 0 {
					t.Errorf("admin called for cross-origin request: %+v", stub)
				}
			})
		}
	})
}

func TestAdminErrorMapping(t *testing.T) {
	t.Parallel()

	st, _ := openTestStore(t)
	adminTok, err := st.CreateTokenWithRole("admin", store.TokenRoleAdmin, 0, 0)
	if err != nil {
		t.Fatalf("CreateTokenWithRole(admin): %v", err)
	}
	guard := tokenauth.NewGuard(st, false, 0, 0)

	failAddKey := func(s *stubAdmin, err error) {
		s.addKeyFn = func(context.Context, int64, string, string, string) (admin.KeyView, error) {
			return admin.KeyView{}, err
		}
	}
	failDeleteKey := func(s *stubAdmin, err error) {
		s.deleteKeyFn = func(context.Context, int64, int64) error { return err }
	}
	failCreateToken := func(s *stubAdmin, err error) {
		s.createTokenFn = func(context.Context, int64, admin.TokenCreateRequest) (admin.TokenCreateResult, error) {
			return admin.TokenCreateResult{}, err
		}
	}
	failDeleteToken := func(s *stubAdmin, err error) {
		s.deleteTokenFn = func(context.Context, int64, int64) error { return err }
	}
	failSetTokenActive := func(s *stubAdmin, err error) {
		s.setTokenActiveFn = func(context.Context, int64, int64, bool) (admin.TokenView, error) {
			return admin.TokenView{}, err
		}
	}

	cases := []struct {
		name     string
		sentinel error
		status   int
		code     string
		message  string
		method   string
		target   string
		body     string
		fail     func(*stubAdmin, error)
	}{
		{
			name: "invalid_provider", sentinel: admin.ErrInvalidProvider,
			status: http.StatusBadRequest, code: "invalid_provider", message: "provider is not supported for API keys",
			method: http.MethodPost, target: "/v1/keys", body: `{"provider":"bogus","key":"k"}`, fail: failAddKey,
		},
		{
			name: "invalid_key", sentinel: admin.ErrInvalidKey,
			status: http.StatusBadRequest, code: "invalid_key", message: "API key is not valid",
			method: http.MethodPost, target: "/v1/keys", body: `{"provider":"tavily","key":"k"}`, fail: failAddKey,
		},
		{
			name: "invalid_label", sentinel: admin.ErrInvalidLabel,
			status: http.StatusBadRequest, code: "invalid_label", message: "label is not valid",
			method: http.MethodPost, target: "/v1/keys", body: `{"provider":"tavily","key":"k","label":"x"}`, fail: failAddKey,
		},
		{
			name: "invalid_name", sentinel: admin.ErrInvalidName,
			status: http.StatusBadRequest, code: "invalid_name", message: "token name is not valid",
			method: http.MethodPost, target: "/v1/tokens", body: `{"name":""}`, fail: failCreateToken,
		},
		{
			name: "invalid_role", sentinel: admin.ErrInvalidRole,
			status: http.StatusBadRequest, code: "invalid_role", message: "token role must be standard or admin",
			method: http.MethodPost, target: "/v1/tokens", body: `{"name":"x","role":"owner"}`, fail: failCreateToken,
		},
		{
			name: "invalid_limit", sentinel: admin.ErrInvalidLimit,
			status: http.StatusBadRequest, code: "invalid_limit", message: "token limit is out of range",
			method: http.MethodPost, target: "/v1/tokens", body: `{"name":"x","rpm_limit":-1}`, fail: failCreateToken,
		},
		{
			name: "duplicate_key", sentinel: store.ErrDuplicateKey,
			status: http.StatusConflict, code: "duplicate_key", message: "this key already exists for the provider",
			method: http.MethodPost, target: "/v1/keys", body: `{"provider":"tavily","key":"k"}`, fail: failAddKey,
		},
		{
			name: "key_not_found", sentinel: store.ErrKeyNotFound,
			status: http.StatusNotFound, code: "key_not_found", message: "key not found",
			method: http.MethodDelete, target: "/v1/keys/12", fail: failDeleteKey,
		},
		{
			name: "env_managed_key", sentinel: admin.ErrEnvManagedKey,
			status: http.StatusConflict, code: "env_managed_key", message: "this key is set by an environment variable; remove it from the environment or disable it",
			method: http.MethodDelete, target: "/v1/keys/12", fail: failDeleteKey,
		},
		{
			name: "token_not_found", sentinel: store.ErrTokenNotFound,
			status: http.StatusNotFound, code: "token_not_found", message: "token not found",
			method: http.MethodDelete, target: "/v1/tokens/5", fail: failDeleteToken,
		},
		{
			name: "last_admin_token", sentinel: store.ErrLastAdminToken,
			status: http.StatusConflict, code: "last_admin_token", message: "at least one active admin token is required",
			method: http.MethodDelete, target: "/v1/tokens/5", fail: failDeleteToken,
		},
		{
			name: "cannot_modify_current_token", sentinel: admin.ErrCurrentToken,
			status: http.StatusConflict, code: "cannot_modify_current_token", message: "the token used for this request cannot be modified",
			method: http.MethodPatch, target: "/v1/tokens/5", body: `{"active":false}`, fail: failSetTokenActive,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stub := &stubAdmin{}
			tc.fail(stub, fmt.Errorf("db secret-ish detail: %w", tc.sentinel))
			srv := New(Options{Auth: guard, Admin: stub})
			headers := map[string]string{"Authorization": "Bearer " + adminTok.Token}
			var body io.Reader
			if tc.body != "" {
				body = strings.NewReader(tc.body)
			}
			if tc.method == http.MethodPost || tc.method == http.MethodPatch {
				headers["Content-Type"] = "application/json"
			}
			rec := serveWithHeaders(t, srv, tc.method, tc.target, body, headers)
			eb := assertErrorResponse(t, rec, tc.status, tc.code)
			if eb.Message != tc.message {
				t.Errorf("message = %q, want %q", eb.Message, tc.message)
			}
			if eb.Retryable {
				t.Errorf("retryable = true, want false")
			}
			if strings.Contains(rec.Body.String(), "secret-ish") {
				t.Errorf("response leaked wrapped error detail: %s", rec.Body.String())
			}
			if got := rec.Header().Get("WWW-Authenticate"); got != "" {
				t.Errorf("WWW-Authenticate = %q, want empty", got)
			}
			assertNoStore(t, rec)
		})
	}

	t.Run("unknown_error_is_generic_500", func(t *testing.T) {
		logLogger, logBuf := captureLogs()
		stub := &stubAdmin{listKeysFn: func() (admin.KeyList, error) {
			return admin.KeyList{}, errors.New("db secret-ish detail: boom")
		}}
		srv := New(Options{Auth: guard, Admin: stub, Logger: logLogger})
		rec := serveWithHeaders(t, srv, http.MethodGet, "/v1/keys", nil, map[string]string{
			"Authorization": "Bearer " + adminTok.Token,
			"X-Request-ID":  "admin-unknown-1",
		})
		eb := assertErrorResponse(t, rec, http.StatusInternalServerError, "internal_error")
		if eb.Message != "internal server error" {
			t.Errorf("message = %q, want internal server error", eb.Message)
		}
		if strings.Contains(rec.Body.String(), "secret-ish") {
			t.Errorf("response leaked internal error: %s", rec.Body.String())
		}
		assertNoStore(t, rec)
		records := readLogRecords(t, logBuf)
		found := false
		for _, rec := range records {
			if rec.Msg == "admin request failed" {
				found = true
				if rec.RequestID != "admin-unknown-1" {
					t.Errorf("admin failure log request_id = %q, want admin-unknown-1", rec.RequestID)
				}
				if rec.Level != "ERROR" {
					t.Errorf("admin failure log level = %q, want ERROR", rec.Level)
				}
			}
		}
		if !found {
			t.Errorf("log records = %+v, want an %q record", records, "admin request failed")
		}
	})

	t.Run("request_log_uses_fixed_message", func(t *testing.T) {
		st, path, telLogger := openTelemetryEnv(t)
		adminTok, err := st.CreateTokenWithRole("admin", store.TokenRoleAdmin, 0, 0)
		if err != nil {
			t.Fatalf("CreateTokenWithRole(admin): %v", err)
		}
		stub := &stubAdmin{listKeysFn: func() (admin.KeyList, error) {
			return admin.KeyList{}, errors.New("db secret-ish detail: boom")
		}}
		srv := New(Options{
			Auth:      tokenauth.NewGuard(st, false, 0, 0),
			Admin:     stub,
			Telemetry: telLogger,
		})
		req := httptest.NewRequest(http.MethodGet, "/v1/keys", nil)
		req.Header.Set("Authorization", "Bearer "+adminTok.Token)
		req.Header.Set("X-Request-ID", "admin-telemetry-1")
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		assertErrorResponse(t, rec, http.StatusInternalServerError, "internal_error")
		if err := telLogger.Close(); err != nil {
			t.Fatalf("telemetry.Close: %v", err)
		}
		rows := readRequestLogRows(t, path)
		if len(rows) != 1 {
			t.Fatalf("request_log rows = %+v, want 1", rows)
		}
		row := rows[0]
		if row.RequestID != "admin-telemetry-1" || row.Method != http.MethodGet || row.Path != "/v1/keys" ||
			row.Status != http.StatusInternalServerError || row.Error != "internal server error" ||
			row.ErrorCode != "internal_error" || strings.Contains(row.Error, "secret-ish") {
			t.Errorf("request row = %+v, want fixed internal_error", row)
		}
	})
}

func TestAdminAuthRateLimit(t *testing.T) {
	t.Parallel()

	st, _ := openTestStore(t)
	adminTok, err := st.CreateTokenWithRole("limited-admin", store.TokenRoleAdmin, 1, 0)
	if err != nil {
		t.Fatalf("CreateTokenWithRole(limited-admin): %v", err)
	}
	guard := tokenauth.NewGuard(st, false, 0, 0)
	stub := &stubAdmin{}
	srv := New(Options{Auth: guard, Admin: stub})
	headers := map[string]string{"Authorization": "Bearer " + adminTok.Token}

	rec := serveWithHeaders(t, srv, http.MethodGet, "/v1/tokens", nil, headers)
	assertJSONResponse(t, rec, http.StatusOK)
	assertNoStore(t, rec)
	if len(stub.listTokensActors) != 1 || stub.listTokensActors[0] != adminTok.ID {
		t.Fatalf("ListTokens actors = %v, want [%d]", stub.listTokensActors, adminTok.ID)
	}

	rec = serveWithHeaders(t, srv, http.MethodGet, "/v1/tokens", nil, headers)
	eb := assertErrorResponse(t, rec, http.StatusTooManyRequests, "rate_limited")
	assertNoStore(t, rec)
	if !eb.Retryable {
		t.Error("429 response retryable = false, want true")
	}
	if eb.RetryAfterSeconds <= 0 {
		t.Errorf("retry_after_seconds = %d, want > 0", eb.RetryAfterSeconds)
	}
	retryAfter := rec.Header().Get("Retry-After")
	if retryAfter == "" {
		t.Fatal("Retry-After header is empty on 429")
	}
	if n, err := strconv.Atoi(retryAfter); err != nil || n <= 0 {
		t.Errorf("Retry-After = %q, want positive integer", retryAfter)
	}
	if got := rec.Header().Get("WWW-Authenticate"); got != "" {
		t.Errorf("WWW-Authenticate = %q, want empty on 429", got)
	}
	if len(stub.listTokensActors) != 1 {
		t.Errorf("ListTokens calls = %d, want 1 (rate-limited request must not reach admin)", len(stub.listTokensActors))
	}

	for i := range 3 {
		rec := serveWithHeaders(t, srv, http.MethodGet, "/v1/me", nil, headers)
		assertJSONResponse(t, rec, http.StatusOK)
		assertNoStore(t, rec)
		var got meResponseBody
		decodeBody(t, rec.Body.Bytes(), &got)
		want := meResponseBody{Authenticated: true, Role: store.TokenRoleAdmin, CanManage: true, AuthRequired: false}
		if got != want {
			t.Fatalf("me call %d = %+v, want %+v", i, got, want)
		}
		if rec.Header().Get("Retry-After") != "" {
			t.Errorf("me call %d has Retry-After while rate limited", i)
		}
	}
}

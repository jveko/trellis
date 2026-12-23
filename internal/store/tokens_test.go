package store_test

import (
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jveko/trellis/internal/store"
)

func TestCreateToken(t *testing.T) {
	t.Parallel()
	st := openMemory(t)
	rec, err := st.CreateToken("  primary  ", 10, 20)
	if err != nil {
		t.Fatalf("CreateToken() error = %v", err)
	}
	if rec.ID <= 0 {
		t.Fatalf("ID = %d, want positive", rec.ID)
	}
	if !strings.HasPrefix(rec.Token, "tok-") || len(rec.Token) != len("tok-")+43 {
		t.Fatalf("Token = %q, want tok- plus 43 base64url chars", rec.Token)
	}
	if rec.Name != "primary" || !rec.Active || rec.RPMLimit != 10 || rec.DailyLimit != 20 {
		t.Fatalf("CreateToken() = %+v", rec)
	}
	if rec.CreatedAt.IsZero() || rec.UpdatedAt.IsZero() ||
		rec.CreatedAt.Location() != time.UTC || rec.UpdatedAt.Location() != time.UTC {
		t.Fatalf("timestamps = created %v updated %v, want non-zero UTC", rec.CreatedAt, rec.UpdatedAt)
	}
	if !rec.LastUsedAt.IsZero() {
		t.Fatalf("LastUsedAt = %v, want zero for new token", rec.LastUsedAt)
	}

	second, err := st.CreateToken("secondary", 0, 0)
	if err != nil {
		t.Fatalf("CreateToken(second) error = %v", err)
	}
	if second.Token == rec.Token {
		t.Fatalf("two tokens share the same value %q", rec.Token)
	}
	if second.ID == rec.ID {
		t.Fatalf("two tokens share the same id %d", rec.ID)
	}
}

func TestCreateTokenValidation(t *testing.T) {
	t.Parallel()
	st := openMemory(t)
	for _, name := range []string{"", "   ", "\t\n"} {
		if _, err := st.CreateToken(name, 0, 0); err == nil {
			t.Fatalf("CreateToken(name=%q) error = nil, want error", name)
		}
	}
	for _, tc := range []struct {
		name  string
		rpm   int
		daily int
	}{
		{name: "negative rpm", rpm: -1},
		{name: "negative daily", daily: -1},
		{name: "both negative", rpm: -1, daily: -1},
	} {
		if _, err := st.CreateToken("valid", tc.rpm, tc.daily); err == nil {
			t.Fatalf("CreateToken(%s) error = nil, want error", tc.name)
		}
	}
	tokens, err := st.ListTokens()
	if err != nil {
		t.Fatalf("ListTokens() error = %v", err)
	}
	if len(tokens) != 0 {
		t.Fatalf("ListTokens() = %+v, want empty after rejected creations", tokens)
	}
}

func TestTokenByValue(t *testing.T) {
	t.Parallel()
	st := openMemory(t)
	created, err := st.CreateToken("primary", 5, 7)
	if err != nil {
		t.Fatalf("CreateToken() error = %v", err)
	}

	for _, lookup := range []string{created.Token, "  " + created.Token + "  "} {
		got, err := st.TokenByValue(lookup)
		if err != nil {
			t.Fatalf("TokenByValue(%q) error = %v", lookup, err)
		}
		if got.ID != created.ID || got.Token != created.Token || got.Name != created.Name ||
			!got.Active || got.RPMLimit != 5 || got.DailyLimit != 7 {
			t.Fatalf("TokenByValue(%q) = %+v, want %+v", lookup, got, created)
		}
	}
	for _, lookup := range []string{"", "   ", "tok-missing"} {
		if _, err := st.TokenByValue(lookup); !errors.Is(err, store.ErrTokenNotFound) {
			t.Fatalf("TokenByValue(%q) error = %v, want ErrTokenNotFound", lookup, err)
		}
	}
}

func TestSetTokenActive(t *testing.T) {
	t.Parallel()
	st := openMemory(t)
	rec, err := st.CreateToken("toggle", 0, 0)
	if err != nil {
		t.Fatalf("CreateToken() error = %v", err)
	}
	disabled, err := st.SetTokenActive(rec.ID, false)
	if err != nil {
		t.Fatalf("SetTokenActive(false) error = %v", err)
	}
	if disabled.Active || disabled.ID != rec.ID {
		t.Fatalf("SetTokenActive(false) = %+v, want inactive record", disabled)
	}
	if got, err := st.TokenByValue(rec.Token); err != nil || got.Active {
		t.Fatalf("TokenByValue() after disable = (%+v, %v), want inactive", got, err)
	}
	enabled, err := st.SetTokenActive(rec.ID, true)
	if err != nil {
		t.Fatalf("SetTokenActive(true) error = %v", err)
	}
	if !enabled.Active {
		t.Fatalf("SetTokenActive(true) = %+v, want active", enabled)
	}
	if got, err := st.TokenByValue(rec.Token); err != nil || !got.Active {
		t.Fatalf("TokenByValue() after enable = (%+v, %v), want active", got, err)
	}
	if _, err := st.SetTokenActive(999_999, true); !errors.Is(err, store.ErrTokenNotFound) {
		t.Fatalf("SetTokenActive(missing) error = %v, want ErrTokenNotFound", err)
	}
}

func TestDeleteToken(t *testing.T) {
	t.Parallel()
	st := openMemory(t)
	first, err := st.CreateToken("first", 0, 0)
	if err != nil {
		t.Fatalf("CreateToken(first) error = %v", err)
	}
	second, err := st.CreateToken("second", 0, 0)
	if err != nil {
		t.Fatalf("CreateToken(second) error = %v", err)
	}
	if err := st.DeleteToken(first.ID); err != nil {
		t.Fatalf("DeleteToken() error = %v", err)
	}
	if _, err := st.TokenByValue(first.Token); !errors.Is(err, store.ErrTokenNotFound) {
		t.Fatalf("TokenByValue(deleted) error = %v, want ErrTokenNotFound", err)
	}
	tokens, err := st.ListTokens()
	if err != nil {
		t.Fatalf("ListTokens() error = %v", err)
	}
	if len(tokens) != 1 || tokens[0].ID != second.ID || tokens[0].Token != second.Token {
		t.Fatalf("ListTokens() after delete = %+v, want only second token", tokens)
	}
	if err := st.DeleteToken(first.ID); !errors.Is(err, store.ErrTokenNotFound) {
		t.Fatalf("second DeleteToken() error = %v, want ErrTokenNotFound", err)
	}
	if err := st.DeleteToken(999_999); !errors.Is(err, store.ErrTokenNotFound) {
		t.Fatalf("DeleteToken(missing) error = %v, want ErrTokenNotFound", err)
	}
}

func TestTouchToken(t *testing.T) {
	t.Parallel()
	st := openMemory(t)
	rec, err := st.CreateToken("touch", 0, 0)
	if err != nil {
		t.Fatalf("CreateToken() error = %v", err)
	}
	when := time.Unix(1_800_000_000, 123_000_000).UTC()
	if err := st.TouchToken(rec.ID, when); err != nil {
		t.Fatalf("TouchToken() error = %v", err)
	}
	got, err := st.TokenByValue(rec.Token)
	if err != nil {
		t.Fatalf("TokenByValue() error = %v", err)
	}
	if !got.LastUsedAt.Equal(when) || got.LastUsedAt.Location() != time.UTC {
		t.Fatalf("LastUsedAt = %v, want %v UTC", got.LastUsedAt, when)
	}
	if err := st.TouchToken(999_999, when); err != nil {
		t.Fatalf("TouchToken(missing) error = %v, want nil ignored", err)
	}

	before := time.Now().Add(-time.Second).UnixMilli()
	if err := st.TouchToken(rec.ID, time.Time{}); err != nil {
		t.Fatalf("TouchToken(zero time) error = %v", err)
	}
	after := time.Now().Add(time.Second).UnixMilli()
	got, err = st.TokenByValue(rec.Token)
	if err != nil {
		t.Fatalf("TokenByValue() error = %v", err)
	}
	if got.LastUsedAt.IsZero() || got.LastUsedAt.UnixMilli() < before || got.LastUsedAt.UnixMilli() > after {
		t.Fatalf("LastUsedAt after zero touch = %v, want current time in [%d, %d]", got.LastUsedAt, before, after)
	}
}

func TestListTokensOrder(t *testing.T) {
	t.Parallel()
	st := openMemory(t)
	var created []store.TokenRecord
	for _, name := range []string{"one", "two", "three"} {
		rec, err := st.CreateToken(name, 0, 0)
		if err != nil {
			t.Fatalf("CreateToken(%s) error = %v", name, err)
		}
		created = append(created, rec)
	}
	tokens, err := st.ListTokens()
	if err != nil {
		t.Fatalf("ListTokens() error = %v", err)
	}
	var names []string
	for _, tok := range tokens {
		names = append(names, tok.Name)
	}
	if !reflect.DeepEqual(names, []string{"one", "two", "three"}) {
		t.Fatalf("ListTokens() names = %v, want [one two three]", names)
	}
	if err := st.DeleteToken(created[1].ID); err != nil {
		t.Fatalf("DeleteToken(middle) error = %v", err)
	}
	replacement, err := st.CreateToken("four", 0, 0)
	if err != nil {
		t.Fatalf("CreateToken(four) error = %v", err)
	}
	tokens, err = st.ListTokens()
	if err != nil {
		t.Fatalf("ListTokens() after delete error = %v", err)
	}
	if len(tokens) != 3 || tokens[0].Name != "one" || tokens[1].Name != "three" || tokens[2].Name != "four" {
		t.Fatalf("ListTokens() after delete+create = %+v, want [one three four]", tokens)
	}
	if tokens[2].ID != replacement.ID {
		t.Fatalf("last token ID = %d, want new id %d", tokens[2].ID, replacement.ID)
	}
}

func TestMigrationV4AddsTokenRoleDefaultStandard(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "v4.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("sql.Open() error = %v", err)
	}
	ddl := []string{
		`CREATE TABLE schema_migrations (
			version INTEGER PRIMARY KEY,
			applied_at INTEGER NOT NULL
		)`,
		`INSERT INTO schema_migrations (version, applied_at) VALUES (1, 1)`,
		`INSERT INTO schema_migrations (version, applied_at) VALUES (2, 1)`,
		`INSERT INTO schema_migrations (version, applied_at) VALUES (3, 1)`,
		`INSERT INTO schema_migrations (version, applied_at) VALUES (4, 1)`,
		`CREATE TABLE api_tokens (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			token TEXT NOT NULL UNIQUE,
			name TEXT NOT NULL,
			active INTEGER NOT NULL DEFAULT 1,
			rpm_limit INTEGER NOT NULL DEFAULT 0,
			daily_limit INTEGER NOT NULL DEFAULT 0,
			created_at INTEGER NOT NULL,
			updated_at INTEGER NOT NULL,
			last_used_at INTEGER NOT NULL DEFAULT 0
		)`,
		`INSERT INTO api_tokens (token, name, active, rpm_limit, daily_limit, created_at, updated_at, last_used_at)
			VALUES ('tok-legacy', 'legacy', 1, 0, 0, 1800000000000, 1800000000001, 0)`,
	}
	for _, stmt := range ddl {
		if _, err := db.Exec(stmt); err != nil {
			_ = db.Close()
			t.Fatalf("setup v4 schema: %v", err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatalf("db.Close() error = %v", err)
	}

	st, err := store.Open(path)
	if err != nil {
		t.Fatalf("Open(v4 db) error = %v", err)
	}
	tokens, err := st.ListTokens()
	if err != nil {
		t.Fatalf("ListTokens() after migration error = %v", err)
	}
	if len(tokens) != 1 || tokens[0].Name != "legacy" {
		t.Fatalf("ListTokens() after migration = %+v, want legacy token", tokens)
	}
	if tokens[0].Role != store.TokenRoleStandard {
		t.Fatalf("migrated legacy token Role = %q, want %q", tokens[0].Role, store.TokenRoleStandard)
	}
	admin, err := st.CreateTokenWithRole("admin-console", store.TokenRoleAdmin, 0, 0)
	if err != nil {
		t.Fatalf("CreateTokenWithRole(admin) error = %v", err)
	}
	if admin.Role != "admin" {
		t.Fatalf("CreateTokenWithRole(admin) Role = %q, want admin", admin.Role)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}

	reopened, err := store.Open(path)
	if err != nil {
		t.Fatalf("reopen Open(%q) error = %v", path, err)
	}
	defer func() {
		if err := reopened.Close(); err != nil {
			t.Errorf("Close() error = %v", err)
		}
	}()
	tokens, err = reopened.ListTokens()
	if err != nil {
		t.Fatalf("ListTokens() after reopen error = %v", err)
	}
	if len(tokens) != 2 {
		t.Fatalf("ListTokens() after reopen = %+v, want 2 tokens", tokens)
	}
	roles := make(map[string]string, len(tokens))
	for _, tok := range tokens {
		roles[tok.Name] = tok.Role
	}
	if roles["legacy"] != store.TokenRoleStandard || roles["admin-console"] != store.TokenRoleAdmin {
		t.Fatalf("reopened token roles = %v, want legacy=%q admin-console=%q",
			roles, store.TokenRoleStandard, store.TokenRoleAdmin)
	}
}

func TestCreateTokenWithRole(t *testing.T) {
	t.Parallel()
	st := openMemory(t)
	for _, role := range []string{store.TokenRoleStandard, store.TokenRoleAdmin} {
		rec, err := st.CreateTokenWithRole("role-"+role, role, 10, 20)
		if err != nil {
			t.Fatalf("CreateTokenWithRole(%q) error = %v", role, err)
		}
		if rec.Role != role || rec.Name != "role-"+role || !rec.Active ||
			rec.RPMLimit != 10 || rec.DailyLimit != 20 {
			t.Fatalf("CreateTokenWithRole(%q) = %+v", role, rec)
		}
		got, err := st.TokenByValue(rec.Token)
		if err != nil {
			t.Fatalf("TokenByValue(%q) error = %v", role, err)
		}
		if got.Role != role {
			t.Fatalf("TokenByValue(%q) Role = %q, want %q", role, got.Role, role)
		}
	}

	standard, err := st.CreateToken("default-role", 0, 0)
	if err != nil {
		t.Fatalf("CreateToken() error = %v", err)
	}
	if standard.Role != store.TokenRoleStandard {
		t.Fatalf("CreateToken() Role = %q, want %q", standard.Role, store.TokenRoleStandard)
	}

	if _, err := st.CreateTokenWithRole("x", "owner", 0, 0); !errors.Is(err, store.ErrInvalidTokenRole) {
		t.Fatalf("CreateTokenWithRole(invalid role) error = %v, want ErrInvalidTokenRole", err)
	}
	for _, name := range []string{"", "   "} {
		if _, err := st.CreateTokenWithRole(name, store.TokenRoleAdmin, 0, 0); err == nil {
			t.Fatalf("CreateTokenWithRole(name=%q) error = nil, want error", name)
		}
	}
	for _, tc := range []struct {
		name  string
		rpm   int
		daily int
	}{
		{name: "negative rpm", rpm: -1},
		{name: "negative daily", daily: -1},
		{name: "both negative", rpm: -1, daily: -1},
	} {
		if _, err := st.CreateTokenWithRole("valid", store.TokenRoleAdmin, tc.rpm, tc.daily); err == nil {
			t.Fatalf("CreateTokenWithRole(%s) error = nil, want error", tc.name)
		}
	}

	tokens, err := st.ListTokens()
	if err != nil {
		t.Fatalf("ListTokens() error = %v", err)
	}
	if len(tokens) != 3 {
		t.Fatalf("ListTokens() = %+v, want 3 tokens after rejected creations", tokens)
	}
}

func TestLastActiveAdminTokenProtected(t *testing.T) {
	t.Parallel()
	st := openMemory(t)

	a1, err := st.CreateTokenWithRole("a1", store.TokenRoleAdmin, 0, 0)
	if err != nil {
		t.Fatalf("CreateTokenWithRole(a1) error = %v", err)
	}
	if _, err := st.SetTokenActive(a1.ID, false); !errors.Is(err, store.ErrLastAdminToken) {
		t.Fatalf("SetTokenActive(a1, false) error = %v, want ErrLastAdminToken", err)
	}
	if err := st.DeleteToken(a1.ID); !errors.Is(err, store.ErrLastAdminToken) {
		t.Fatalf("DeleteToken(a1) error = %v, want ErrLastAdminToken", err)
	}
	if got, err := st.TokenByValue(a1.Token); err != nil || !got.Active {
		t.Fatalf("TokenByValue(a1) after rejected calls = (%+v, %v), want active", got, err)
	}

	if _, err := st.CreateToken("standard", 0, 0); err != nil {
		t.Fatalf("CreateToken(standard) error = %v", err)
	}
	if _, err := st.SetTokenActive(a1.ID, false); !errors.Is(err, store.ErrLastAdminToken) {
		t.Fatalf("SetTokenActive(a1, false) with standard token error = %v, want ErrLastAdminToken", err)
	}
	if err := st.DeleteToken(a1.ID); !errors.Is(err, store.ErrLastAdminToken) {
		t.Fatalf("DeleteToken(a1) with standard token error = %v, want ErrLastAdminToken", err)
	}
	if got, err := st.TokenByValue(a1.Token); err != nil || !got.Active {
		t.Fatalf("TokenByValue(a1) after standard token = (%+v, %v), want active", got, err)
	}

	a2, err := st.CreateTokenWithRole("a2", store.TokenRoleAdmin, 0, 0)
	if err != nil {
		t.Fatalf("CreateTokenWithRole(a2) error = %v", err)
	}
	if disabled, err := st.SetTokenActive(a1.ID, false); err != nil || disabled.Active {
		t.Fatalf("SetTokenActive(a1, false) with a2 active = (%+v, %v), want disabled", disabled, err)
	}
	if err := st.DeleteToken(a1.ID); err != nil {
		t.Fatalf("DeleteToken(a1) with a2 active error = %v", err)
	}
	if _, err := st.SetTokenActive(a2.ID, false); !errors.Is(err, store.ErrLastAdminToken) {
		t.Fatalf("SetTokenActive(a2, false) error = %v, want ErrLastAdminToken", err)
	}
	if err := st.DeleteToken(a2.ID); !errors.Is(err, store.ErrLastAdminToken) {
		t.Fatalf("DeleteToken(a2) error = %v, want ErrLastAdminToken", err)
	}
	if got, err := st.TokenByValue(a2.Token); err != nil || !got.Active {
		t.Fatalf("TokenByValue(a2) after rejected calls = (%+v, %v), want active", got, err)
	}

	a3, err := st.CreateTokenWithRole("a3", store.TokenRoleAdmin, 0, 0)
	if err != nil {
		t.Fatalf("CreateTokenWithRole(a3) error = %v", err)
	}
	if disabled, err := st.SetTokenActive(a3.ID, false); err != nil || disabled.Active {
		t.Fatalf("SetTokenActive(a3, false) = (%+v, %v), want disabled while a2 active", disabled, err)
	}
	if _, err := st.SetTokenActive(a2.ID, false); !errors.Is(err, store.ErrLastAdminToken) {
		t.Fatalf("SetTokenActive(a2, false) with inactive a3 error = %v, want ErrLastAdminToken", err)
	}
	if err := st.DeleteToken(a2.ID); !errors.Is(err, store.ErrLastAdminToken) {
		t.Fatalf("DeleteToken(a2) with inactive a3 error = %v, want ErrLastAdminToken", err)
	}
	if got, err := st.TokenByValue(a2.Token); err != nil || !got.Active {
		t.Fatalf("TokenByValue(a2) with inactive a3 = (%+v, %v), want active", got, err)
	}
	if err := st.DeleteToken(a3.ID); err != nil {
		t.Fatalf("DeleteToken(inactive a3) error = %v, want nil", err)
	}
	if err := st.DeleteToken(a2.ID); !errors.Is(err, store.ErrLastAdminToken) {
		t.Fatalf("DeleteToken(a2) after removing inactive a3 error = %v, want ErrLastAdminToken", err)
	}
}

func TestTokenStoreConcurrentAccess(t *testing.T) {
	t.Parallel()
	st := openMemory(t)
	const workers = 16
	var (
		wg       sync.WaitGroup
		mu       sync.Mutex
		created  = make([]store.TokenRecord, workers)
		failures []string
	)
	fail := func(format string, args ...any) {
		mu.Lock()
		failures = append(failures, fmt.Sprintf(format, args...))
		mu.Unlock()
	}
	for i := range workers {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			rec, err := st.CreateToken(fmt.Sprintf("worker-%d", i), i, 0)
			if err != nil {
				fail("CreateToken(%d): %v", i, err)
				return
			}
			got, err := st.TokenByValue(rec.Token)
			if err != nil {
				fail("TokenByValue(%d): %v", i, err)
				return
			}
			if got.ID != rec.ID || got.Name != rec.Name {
				fail("TokenByValue(%d) = %+v, want id %d name %q", i, got, rec.ID, rec.Name)
				return
			}
			if err := st.TouchToken(rec.ID, time.Unix(1_800_000_000+int64(i), 0).UTC()); err != nil {
				fail("TouchToken(%d): %v", i, err)
				return
			}
			created[i] = rec
		}(i)
	}
	wg.Wait()
	if len(failures) > 0 {
		t.Fatalf("concurrent token operations failed:\n%s", strings.Join(failures, "\n"))
	}
	tokens, err := st.ListTokens()
	if err != nil {
		t.Fatalf("ListTokens() error = %v", err)
	}
	if len(tokens) != workers {
		t.Fatalf("ListTokens() len = %d, want %d", len(tokens), workers)
	}
	seenTokens := make(map[string]struct{}, workers)
	seenIDs := make(map[int64]struct{}, workers)
	for _, tok := range tokens {
		if _, dup := seenTokens[tok.Token]; dup {
			t.Fatalf("duplicate token value %q", tok.Token)
		}
		if _, dup := seenIDs[tok.ID]; dup {
			t.Fatalf("duplicate token id %d", tok.ID)
		}
		seenTokens[tok.Token] = struct{}{}
		seenIDs[tok.ID] = struct{}{}
	}
	for i, rec := range created {
		if _, ok := seenIDs[rec.ID]; !ok {
			t.Fatalf("worker %d token id %d missing from ListTokens", i, rec.ID)
		}
	}
}

func testEnvAdminToken(seed byte) string {
	raw := make([]byte, 32)
	for i := range raw {
		raw[i] = seed + byte(i)
	}
	return "tok-" + base64.RawURLEncoding.EncodeToString(raw)
}

func TestReconcileEnvAdminTokenCreatesAndIsIdempotent(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "env-admin.db")
	st, err := store.Open(path)
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	token := testEnvAdminToken(1)
	res, err := st.ReconcileEnvAdminToken("  " + token + "\n")
	if err != nil {
		t.Fatalf("ReconcileEnvAdminToken() error = %v", err)
	}
	if !res.Created || res.Updated || res.Disabled != 0 {
		t.Fatalf("ReconcileEnvAdminToken() result = %+v, want created only", res)
	}
	rec, err := st.TokenByValue(token)
	if err != nil {
		t.Fatalf("TokenByValue() error = %v", err)
	}
	if rec.Name != "env-admin" || rec.Role != store.TokenRoleAdmin || !rec.Active ||
		rec.Source != "env" || rec.RPMLimit != 0 || rec.DailyLimit != 0 {
		t.Fatalf("created env admin token = %+v", rec)
	}
	again, err := st.ReconcileEnvAdminToken(token)
	if err != nil {
		t.Fatalf("ReconcileEnvAdminToken(again) error = %v", err)
	}
	if again != (store.EnvAdminResult{}) {
		t.Fatalf("ReconcileEnvAdminToken(again) = %+v, want no changes", again)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}

	reopened, err := store.Open(path)
	if err != nil {
		t.Fatalf("reopen Open() error = %v", err)
	}
	defer func() {
		if err := reopened.Close(); err != nil {
			t.Errorf("Close() error = %v", err)
		}
	}()
	restart, err := reopened.ReconcileEnvAdminToken(token)
	if err != nil {
		t.Fatalf("ReconcileEnvAdminToken(restart) error = %v", err)
	}
	if restart != (store.EnvAdminResult{}) {
		t.Fatalf("ReconcileEnvAdminToken(restart) = %+v, want no changes", restart)
	}
	got, err := reopened.TokenByValue(token)
	if err != nil {
		t.Fatalf("TokenByValue() after restart error = %v", err)
	}
	if !got.Active || got.Source != "env" || got.Role != store.TokenRoleAdmin {
		t.Fatalf("env admin token after restart = %+v", got)
	}
}

func TestReconcileEnvAdminTokenRotationDisablesOldEnvAdmin(t *testing.T) {
	t.Parallel()
	st := openMemory(t)
	first := testEnvAdminToken(1)
	second := testEnvAdminToken(2)
	if res, err := st.ReconcileEnvAdminToken(first); err != nil || !res.Created {
		t.Fatalf("ReconcileEnvAdminToken(first) = (%+v, %v), want created", res, err)
	}
	res, err := st.ReconcileEnvAdminToken(second)
	if err != nil {
		t.Fatalf("ReconcileEnvAdminToken(second) error = %v", err)
	}
	if !res.Created || res.Updated || res.Disabled != 1 {
		t.Fatalf("ReconcileEnvAdminToken(second) = %+v, want created and 1 disabled", res)
	}
	old, err := st.TokenByValue(first)
	if err != nil {
		t.Fatalf("TokenByValue(first) error = %v", err)
	}
	if old.Active || old.Source != "env" || old.Role != store.TokenRoleAdmin {
		t.Fatalf("old env admin token = %+v, want disabled env admin", old)
	}
	current, err := st.TokenByValue(second)
	if err != nil {
		t.Fatalf("TokenByValue(second) error = %v", err)
	}
	if !current.Active || current.Source != "env" || current.Role != store.TokenRoleAdmin {
		t.Fatalf("new env admin token = %+v, want active env admin", current)
	}
	again, err := st.ReconcileEnvAdminToken(second)
	if err != nil {
		t.Fatalf("ReconcileEnvAdminToken(second again) error = %v", err)
	}
	if again != (store.EnvAdminResult{}) {
		t.Fatalf("ReconcileEnvAdminToken(second again) = %+v, want no changes", again)
	}
}

func TestReconcileEnvAdminTokenPromotesExistingToken(t *testing.T) {
	t.Parallel()
	st := openMemory(t)
	standard, err := st.CreateTokenWithRole("existing-standard", store.TokenRoleStandard, 5, 6)
	if err != nil {
		t.Fatalf("CreateTokenWithRole(standard) error = %v", err)
	}
	res, err := st.ReconcileEnvAdminToken(standard.Token)
	if err != nil {
		t.Fatalf("ReconcileEnvAdminToken(standard) error = %v", err)
	}
	if res.Created || !res.Updated || res.Disabled != 0 {
		t.Fatalf("ReconcileEnvAdminToken(standard) = %+v, want updated only", res)
	}
	got, err := st.TokenByValue(standard.Token)
	if err != nil {
		t.Fatalf("TokenByValue(standard) error = %v", err)
	}
	if got.ID != standard.ID || got.Name != "existing-standard" || got.Role != store.TokenRoleAdmin ||
		!got.Active || got.Source != "env" || got.RPMLimit != 5 || got.DailyLimit != 6 {
		t.Fatalf("promoted standard token = %+v", got)
	}

	inactive, err := st.CreateTokenWithRole("existing-inactive", store.TokenRoleStandard, 0, 0)
	if err != nil {
		t.Fatalf("CreateTokenWithRole(inactive) error = %v", err)
	}
	if _, err := st.SetTokenActive(inactive.ID, false); err != nil {
		t.Fatalf("SetTokenActive(inactive, false) error = %v", err)
	}
	res, err = st.ReconcileEnvAdminToken(inactive.Token)
	if err != nil {
		t.Fatalf("ReconcileEnvAdminToken(inactive) error = %v", err)
	}
	if res.Created || !res.Updated || res.Disabled != 1 {
		t.Fatalf("ReconcileEnvAdminToken(inactive) = %+v, want updated and previous env admin disabled", res)
	}
	promoted, err := st.TokenByValue(inactive.Token)
	if err != nil {
		t.Fatalf("TokenByValue(inactive) error = %v", err)
	}
	if promoted.Role != store.TokenRoleAdmin || !promoted.Active || promoted.Source != "env" {
		t.Fatalf("promoted inactive token = %+v, want active env admin", promoted)
	}
	previous, err := st.TokenByValue(standard.Token)
	if err != nil {
		t.Fatalf("TokenByValue(standard after rotation) error = %v", err)
	}
	if previous.Active {
		t.Fatalf("previous env admin token still active: %+v", previous)
	}
}

func TestReconcileEnvAdminTokenEmptyTokenRemovesEnvAdmins(t *testing.T) {
	t.Parallel()
	st := openMemory(t)
	if res, err := st.ReconcileEnvAdminToken(""); err != nil || res != (store.EnvAdminResult{}) {
		t.Fatalf("ReconcileEnvAdminToken(empty on empty db) = (%+v, %v), want no-op", res, err)
	}
	envToken := testEnvAdminToken(3)
	if res, err := st.ReconcileEnvAdminToken(envToken); err != nil || !res.Created {
		t.Fatalf("ReconcileEnvAdminToken(env) = (%+v, %v), want created", res, err)
	}
	if res, err := st.ReconcileEnvAdminToken(""); err != nil || res.Disabled != 0 {
		t.Fatalf("ReconcileEnvAdminToken(empty with only env admin) = (%+v, %v), want no-op", res, err)
	}
	envRec, err := st.TokenByValue(envToken)
	if err != nil {
		t.Fatalf("TokenByValue(env) error = %v", err)
	}
	if !envRec.Active {
		t.Fatalf("env admin token was disabled without another admin: %+v", envRec)
	}

	managed, err := st.CreateTokenWithRole("managed-admin", store.TokenRoleAdmin, 0, 0)
	if err != nil {
		t.Fatalf("CreateTokenWithRole(managed-admin) error = %v", err)
	}
	res, err := st.ReconcileEnvAdminToken("")
	if err != nil {
		t.Fatalf("ReconcileEnvAdminToken(empty with managed admin) error = %v", err)
	}
	if res.Created || res.Updated || res.Disabled != 1 {
		t.Fatalf("ReconcileEnvAdminToken(empty with managed admin) = %+v, want 1 disabled", res)
	}
	envRec, err = st.TokenByValue(envToken)
	if err != nil {
		t.Fatalf("TokenByValue(env after removal) error = %v", err)
	}
	if envRec.Active {
		t.Fatalf("env admin token still active after empty reconcile: %+v", envRec)
	}
	managedRec, err := st.TokenByValue(managed.Token)
	if err != nil {
		t.Fatalf("TokenByValue(managed) error = %v", err)
	}
	if !managedRec.Active {
		t.Fatalf("managed admin token disabled by empty reconcile: %+v", managedRec)
	}
	if res, err := st.ReconcileEnvAdminToken(""); err != nil || res != (store.EnvAdminResult{}) {
		t.Fatalf("ReconcileEnvAdminToken(empty again) = (%+v, %v), want no-op", res, err)
	}
}

func TestEnvManagedTokenCannotBeDisabledOrDeleted(t *testing.T) {
	t.Parallel()
	st := openMemory(t)
	envToken := testEnvAdminToken(4)
	if _, err := st.ReconcileEnvAdminToken(envToken); err != nil {
		t.Fatalf("ReconcileEnvAdminToken() error = %v", err)
	}
	envRec, err := st.TokenByValue(envToken)
	if err != nil {
		t.Fatalf("TokenByValue() error = %v", err)
	}
	if _, err := st.SetTokenActive(envRec.ID, false); !errors.Is(err, store.ErrEnvManagedToken) {
		t.Fatalf("SetTokenActive(env, false) error = %v, want ErrEnvManagedToken", err)
	}
	if err := st.DeleteToken(envRec.ID); !errors.Is(err, store.ErrEnvManagedToken) {
		t.Fatalf("DeleteToken(env) error = %v, want ErrEnvManagedToken", err)
	}
	if enabled, err := st.SetTokenActive(envRec.ID, true); err != nil || !enabled.Active {
		t.Fatalf("SetTokenActive(env, true) = (%+v, %v), want enabled", enabled, err)
	}
	if _, err := st.CreateTokenWithRole("managed-admin", store.TokenRoleAdmin, 0, 0); err != nil {
		t.Fatalf("CreateTokenWithRole(managed) error = %v", err)
	}
	if _, err := st.SetTokenActive(envRec.ID, false); !errors.Is(err, store.ErrEnvManagedToken) {
		t.Fatalf("SetTokenActive(env, false) with another admin error = %v, want ErrEnvManagedToken", err)
	}
	if err := st.DeleteToken(envRec.ID); !errors.Is(err, store.ErrEnvManagedToken) {
		t.Fatalf("DeleteToken(env) with another admin error = %v, want ErrEnvManagedToken", err)
	}
	got, err := st.TokenByValue(envToken)
	if err != nil || !got.Active {
		t.Fatalf("TokenByValue(env) after rejected calls = (%+v, %v), want active", got, err)
	}
}

func TestMigrationV5AddsTokenSourceDefaultEmpty(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "v5.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("sql.Open() error = %v", err)
	}
	ddl := []string{
		`CREATE TABLE schema_migrations (
			version INTEGER PRIMARY KEY,
			applied_at INTEGER NOT NULL
		)`,
		`INSERT INTO schema_migrations (version, applied_at) VALUES (1, 1)`,
		`INSERT INTO schema_migrations (version, applied_at) VALUES (2, 1)`,
		`INSERT INTO schema_migrations (version, applied_at) VALUES (3, 1)`,
		`INSERT INTO schema_migrations (version, applied_at) VALUES (4, 1)`,
		`INSERT INTO schema_migrations (version, applied_at) VALUES (5, 1)`,
		`CREATE TABLE api_tokens (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			token TEXT NOT NULL UNIQUE,
			name TEXT NOT NULL,
			active INTEGER NOT NULL DEFAULT 1,
			role TEXT NOT NULL DEFAULT 'standard',
			rpm_limit INTEGER NOT NULL DEFAULT 0,
			daily_limit INTEGER NOT NULL DEFAULT 0,
			created_at INTEGER NOT NULL,
			updated_at INTEGER NOT NULL,
			last_used_at INTEGER NOT NULL DEFAULT 0
		)`,
		`INSERT INTO api_tokens (token, name, active, role, rpm_limit, daily_limit, created_at, updated_at, last_used_at)
			VALUES ('tok-legacy', 'legacy-admin', 1, 'admin', 0, 0, 1800000000000, 1800000000001, 0)`,
	}
	for _, stmt := range ddl {
		if _, err := db.Exec(stmt); err != nil {
			_ = db.Close()
			t.Fatalf("setup v5 schema: %v", err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatalf("db.Close() error = %v", err)
	}

	st, err := store.Open(path)
	if err != nil {
		t.Fatalf("Open(v5 db) error = %v", err)
	}
	tokens, err := st.ListTokens()
	if err != nil {
		t.Fatalf("ListTokens() after migration error = %v", err)
	}
	if len(tokens) != 1 || tokens[0].Source != "" {
		t.Fatalf("ListTokens() after migration = %+v, want legacy token with empty source", tokens)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}

	verifyDB, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("sql.Open(verify) error = %v", err)
	}
	defer func() {
		if err := verifyDB.Close(); err != nil {
			t.Errorf("verifyDB.Close() error = %v", err)
		}
	}()
	var maxVersion int
	if err := verifyDB.QueryRow(`SELECT MAX(version) FROM schema_migrations`).Scan(&maxVersion); err != nil {
		t.Fatalf("query max migration version: %v", err)
	}
	if maxVersion != 6 {
		t.Fatalf("max schema version = %d, want 6", maxVersion)
	}
}

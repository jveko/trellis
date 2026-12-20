package store_test

import (
	"errors"
	"fmt"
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

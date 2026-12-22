package store_test

import (
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jveko/trellis/internal/store"
	_ "modernc.org/sqlite"
)

func openMemory(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("Open(:memory:) error = %v", err)
	}
	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Errorf("Close() error = %v", err)
		}
	})
	return st
}

func keyValues(records []store.KeyRecord) []string {
	keys := make([]string, len(records))
	for i, rec := range records {
		keys[i] = rec.Key
	}
	return keys
}

func TestOpenEmptyPathRejected(t *testing.T) {
	t.Parallel()
	for _, path := range []string{"", "   ", "\t\n"} {
		if st, err := store.Open(path); err == nil {
			_ = st.Close()
			t.Fatalf("Open(%q) error = nil, want error", path)
		}
	}
}

func TestOpenMemoryAndAddKey(t *testing.T) {
	t.Parallel()
	st := openMemory(t)
	records, err := st.ListKeys("")
	if err != nil {
		t.Fatalf("ListKeys() error = %v", err)
	}
	if len(records) != 0 {
		t.Fatalf("ListKeys() = %+v, want empty", records)
	}

	rec, err := st.AddKey(" Tavily ", " k1 ", " primary ")
	if err != nil {
		t.Fatalf("AddKey() error = %v", err)
	}
	if rec.ID <= 0 || rec.Provider != "tavily" || rec.Key != "k1" || rec.Label != "primary" ||
		!rec.Active || rec.FailureCount != 0 || !rec.CooldownUntil.IsZero() {
		t.Fatalf("AddKey() = %+v", rec)
	}
	if rec.CreatedAt.IsZero() || rec.UpdatedAt.IsZero() ||
		rec.CreatedAt.Location() != time.UTC || rec.UpdatedAt.Location() != time.UTC {
		t.Fatalf("timestamps = created %v updated %v, want non-zero UTC", rec.CreatedAt, rec.UpdatedAt)
	}
}

func TestOpenTempFilePermissionsAndReopen(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "nested", "trellis.db")
	st, err := store.Open(path)
	if err != nil {
		t.Fatalf("Open(%q) error = %v", path, err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("Stat(%q) error = %v", path, err)
	}
	if got := info.Mode().Perm(); got != 0o600 {
		t.Fatalf("database file mode = %o, want 0600", got)
	}

	const label = "primary"
	rec, err := st.AddKey("tavily", "k1", label)
	if err != nil {
		t.Fatalf("AddKey() error = %v", err)
	}
	cooldown := time.Unix(1_900_000_000, 123_000_000).UTC()
	if err := st.UpdateKeyStateByID(rec.ID, 2, cooldown); err != nil {
		t.Fatalf("UpdateKeyStateByID() error = %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}

	st2, err := store.Open(path)
	if err != nil {
		t.Fatalf("reopen Open(%q) error = %v", path, err)
	}
	records, err := st2.ListKeys("tavily")
	if err != nil {
		t.Fatalf("ListKeys() error = %v", err)
	}
	if len(records) != 1 {
		t.Fatalf("ListKeys() len = %d, want 1", len(records))
	}
	got := records[0]
	if got.ID != rec.ID || got.Provider != "tavily" || got.Key != "k1" || got.Label != label ||
		!got.Active || got.FailureCount != 2 || !got.CooldownUntil.Equal(cooldown) ||
		got.CooldownUntil.Location() != time.UTC || !got.CreatedAt.Equal(rec.CreatedAt) {
		t.Fatalf("reopened record = %+v, want persisted state for %+v", got, rec)
	}

	if err := st2.UpdateKeyStateByID(rec.ID, 0, time.Time{}); err != nil {
		t.Fatalf("UpdateKeyStateByID(zero) error = %v", err)
	}
	if err := st2.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}

	st3, err := store.Open(path)
	if err != nil {
		t.Fatalf("second reopen Open(%q) error = %v", path, err)
	}
	defer func() {
		if err := st3.Close(); err != nil {
			t.Errorf("Close() error = %v", err)
		}
	}()
	records, err = st3.ListKeys("tavily")
	if err != nil {
		t.Fatalf("ListKeys() after zero update error = %v", err)
	}
	if len(records) != 1 || records[0].FailureCount != 0 || !records[0].CooldownUntil.IsZero() {
		t.Fatalf("record after zero update = %+v, want zero failures and cooldown", records)
	}
}

func TestImportKeysIdempotenceDedupeTrimAndPreserveState(t *testing.T) {
	t.Parallel()
	st := openMemory(t)
	inserted, err := st.ImportKeys(" Tavily ", []string{" k1 ", "", "  ", "k1", "k2"})
	if err != nil {
		t.Fatalf("ImportKeys(first) error = %v", err)
	}
	if inserted != 2 {
		t.Fatalf("ImportKeys(first) inserted = %d, want 2", inserted)
	}
	records, err := st.ListKeys("tavily")
	if err != nil {
		t.Fatalf("ListKeys() error = %v", err)
	}
	if !reflect.DeepEqual(keyValues(records), []string{"k1", "k2"}) {
		t.Fatalf("keys = %v, want [k1 k2]", keyValues(records))
	}
	for _, rec := range records {
		if rec.Provider != "tavily" || rec.Label != "" || !rec.Active ||
			rec.FailureCount != 0 || !rec.CooldownUntil.IsZero() {
			t.Fatalf("imported record = %+v", rec)
		}
	}

	cooldown := time.Unix(1_800_000_000, 250_000_000).UTC()
	if err := st.UpdateKeyStateByID(records[0].ID, 2, cooldown); err != nil {
		t.Fatalf("UpdateKeyStateByID() error = %v", err)
	}
	if _, err := st.SetActive(records[1].ID, false); err != nil {
		t.Fatalf("SetActive(false) error = %v", err)
	}

	inserted, err = st.ImportKeys("tavily", []string{"k1", "k2", "k3"})
	if err != nil {
		t.Fatalf("ImportKeys(second) error = %v", err)
	}
	if inserted != 1 {
		t.Fatalf("ImportKeys(second) inserted = %d, want 1", inserted)
	}

	records, err = st.ListKeys("tavily")
	if err != nil {
		t.Fatalf("ListKeys() error = %v", err)
	}
	if !reflect.DeepEqual(keyValues(records), []string{"k1", "k2", "k3"}) {
		t.Fatalf("keys after import = %v, want [k1 k2 k3]", keyValues(records))
	}
	if records[0].FailureCount != 2 || !records[0].CooldownUntil.Equal(cooldown) || !records[0].Active {
		t.Fatalf("k1 state not preserved: %+v", records[0])
	}
	if records[1].Active {
		t.Fatalf("k2 active = true, want preserved disabled state: %+v", records[1])
	}
	if !records[2].Active || records[2].FailureCount != 0 || !records[2].CooldownUntil.IsZero() {
		t.Fatalf("k3 = %+v, want new active key", records[2])
	}

	if n, err := st.ImportKeys("tavily", nil); err != nil || n != 0 {
		t.Fatalf("ImportKeys(nil) = (%d, %v), want (0, nil)", n, err)
	}
	if n, err := st.ImportKeys("tavily", []string{" ", "\t"}); err != nil || n != 0 {
		t.Fatalf("ImportKeys(blanks) = (%d, %v), want (0, nil)", n, err)
	}
	if _, err := st.ImportKeys("", []string{"k"}); err == nil {
		t.Fatal("ImportKeys(empty provider) error = nil, want error")
	}
	if n, err := st.ImportKeys(" EXA ", []string{" e1 "}); err != nil || n != 1 {
		t.Fatalf("ImportKeys(exa) = (%d, %v), want (1, nil)", n, err)
	}
	exaRecords, err := st.ListKeys("exa")
	if err != nil {
		t.Fatalf("ListKeys(exa) error = %v", err)
	}
	if len(exaRecords) != 1 || exaRecords[0].Provider != "exa" || exaRecords[0].Key != "e1" {
		t.Fatalf("exa records = %+v", exaRecords)
	}
}

func TestAddKeyDuplicateAndEmptyValidation(t *testing.T) {
	t.Parallel()
	st := openMemory(t)
	rec, err := st.AddKey("tavily", "k1", " primary ")
	if err != nil {
		t.Fatalf("AddKey() error = %v", err)
	}
	if rec.Label != "primary" {
		t.Fatalf("Label = %q, want trimmed primary", rec.Label)
	}

	for _, key := range []string{"k1", " k1 "} {
		if _, err := st.AddKey("tavily", key, "other"); !errors.Is(err, store.ErrDuplicateKey) {
			t.Fatalf("AddKey(duplicate %q) error = %v, want ErrDuplicateKey", key, err)
		}
	}
	other, err := st.AddKey("exa", "k1", "")
	if err != nil {
		t.Fatalf("AddKey(same key different provider) error = %v", err)
	}
	if other.Provider != "exa" || other.Key != "k1" || other.ID == rec.ID {
		t.Fatalf("other provider record = %+v", other)
	}

	for _, key := range []string{"", "   "} {
		_, err := st.AddKey("tavily", key, "")
		if err == nil {
			t.Fatalf("AddKey(empty key %q) error = nil, want error", key)
		}
		if errors.Is(err, store.ErrDuplicateKey) {
			t.Fatalf("AddKey(empty key %q) error = ErrDuplicateKey, want validation error", key)
		}
	}
	for _, provider := range []string{"", "   "} {
		if _, err := st.AddKey(provider, "k2", ""); err == nil {
			t.Fatalf("AddKey(empty provider %q) error = nil, want error", provider)
		}
	}

	records, err := st.ListKeys("")
	if err != nil {
		t.Fatalf("ListKeys() error = %v", err)
	}
	if len(records) != 2 {
		t.Fatalf("ListKeys() len = %d, want 2 (no rows added by failed inserts)", len(records))
	}
}

func TestListKeysFilterAndOrder(t *testing.T) {
	t.Parallel()
	st := openMemory(t)
	type add struct {
		provider string
		key      string
	}
	for _, item := range []add{
		{"tavily", "t1"},
		{"exa", "e1"},
		{"tavily", "t2"},
		{"brave", "b1"},
		{"exa", "e2"},
	} {
		if _, err := st.AddKey(item.provider, item.key, ""); err != nil {
			t.Fatalf("AddKey(%s, %s) error = %v", item.provider, item.key, err)
		}
	}

	all, err := st.ListKeys("")
	if err != nil {
		t.Fatalf("ListKeys() error = %v", err)
	}
	wantAll := []struct {
		provider string
		key      string
	}{
		{"brave", "b1"},
		{"exa", "e1"},
		{"exa", "e2"},
		{"tavily", "t1"},
		{"tavily", "t2"},
	}
	if len(all) != len(wantAll) {
		t.Fatalf("ListKeys() len = %d, want %d", len(all), len(wantAll))
	}
	for i, want := range wantAll {
		if all[i].Provider != want.provider || all[i].Key != want.key {
			t.Fatalf("ListKeys()[%d] = (%s, %s), want (%s, %s)",
				i, all[i].Provider, all[i].Key, want.provider, want.key)
		}
	}

	tests := []struct {
		name     string
		provider string
		want     []string
	}{
		{name: "filter tavily", provider: "tavily", want: []string{"t1", "t2"}},
		{name: "filter normalized provider", provider: " EXA ", want: []string{"e1", "e2"}},
		{name: "filter brave", provider: "brave", want: []string{"b1"}},
		{name: "unknown provider", provider: "unknown", want: []string{}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			records, err := st.ListKeys(tc.provider)
			if err != nil {
				t.Fatalf("ListKeys(%q) error = %v", tc.provider, err)
			}
			if got := keyValues(records); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("ListKeys(%q) keys = %v, want %v", tc.provider, got, tc.want)
			}
		})
	}
}

func TestActiveKeys(t *testing.T) {
	t.Parallel()
	st := openMemory(t)
	t1, err := st.AddKey("tavily", "t1", "")
	if err != nil {
		t.Fatalf("AddKey(t1) error = %v", err)
	}
	t2, err := st.AddKey("tavily", "t2", "")
	if err != nil {
		t.Fatalf("AddKey(t2) error = %v", err)
	}
	if _, err := st.AddKey("tavily", "t3", ""); err != nil {
		t.Fatalf("AddKey(t3) error = %v", err)
	}
	if _, err := st.AddKey("exa", "e1", ""); err != nil {
		t.Fatalf("AddKey(e1) error = %v", err)
	}
	if _, err := st.SetActive(t2.ID, false); err != nil {
		t.Fatalf("SetActive(t2, false) error = %v", err)
	}

	active, err := st.ActiveKeys(" TAVILY ")
	if err != nil {
		t.Fatalf("ActiveKeys() error = %v", err)
	}
	if got := keyValues(active); !reflect.DeepEqual(got, []string{"t1", "t3"}) {
		t.Fatalf("ActiveKeys(tavily) = %v, want [t1 t3]", got)
	}
	for _, rec := range active {
		if !rec.Active {
			t.Fatalf("ActiveKeys returned inactive record %+v", rec)
		}
	}
	if active[0].ID != t1.ID {
		t.Fatalf("first active ID = %d, want %d", active[0].ID, t1.ID)
	}

	exaActive, err := st.ActiveKeys("exa")
	if err != nil {
		t.Fatalf("ActiveKeys(exa) error = %v", err)
	}
	if got := keyValues(exaActive); !reflect.DeepEqual(got, []string{"e1"}) {
		t.Fatalf("ActiveKeys(exa) = %v, want [e1]", got)
	}
	all, err := st.ListKeys("tavily")
	if err != nil {
		t.Fatalf("ListKeys(tavily) error = %v", err)
	}
	if got := keyValues(all); !reflect.DeepEqual(got, []string{"t1", "t2", "t3"}) {
		t.Fatalf("ListKeys includes disabled keys = %v, want [t1 t2 t3]", got)
	}
	empty, err := st.ActiveKeys("missing")
	if err != nil {
		t.Fatalf("ActiveKeys(missing) error = %v", err)
	}
	if len(empty) != 0 {
		t.Fatalf("ActiveKeys(missing) = %+v, want empty", empty)
	}
}

func TestSetActiveEnableResetsStateAndDisable(t *testing.T) {
	t.Parallel()
	st := openMemory(t)
	rec, err := st.AddKey("tavily", "k1", "")
	if err != nil {
		t.Fatalf("AddKey() error = %v", err)
	}
	cooldown := time.Unix(1_900_000_000, 0).UTC()
	if err := st.UpdateKeyStateByID(rec.ID, 2, cooldown); err != nil {
		t.Fatalf("UpdateKeyStateByID() error = %v", err)
	}

	disabled, err := st.SetActive(rec.ID, false)
	if err != nil {
		t.Fatalf("SetActive(false) error = %v", err)
	}
	if disabled.Active || disabled.FailureCount != 2 || !disabled.CooldownUntil.IsZero() {
		t.Fatalf("disabled record = %+v, want inactive with strikes preserved and cooldown cleared", disabled)
	}

	enabled, err := st.SetActive(rec.ID, true)
	if err != nil {
		t.Fatalf("SetActive(true) error = %v", err)
	}
	if !enabled.Active || enabled.FailureCount != 0 || !enabled.CooldownUntil.IsZero() {
		t.Fatalf("enabled record = %+v, want active with strikes and cooldown reset", enabled)
	}
	records, err := st.ListKeys("tavily")
	if err != nil {
		t.Fatalf("ListKeys() error = %v", err)
	}
	if len(records) != 1 || !records[0].Active || records[0].FailureCount != 0 || !records[0].CooldownUntil.IsZero() {
		t.Fatalf("persisted enabled record = %+v", records)
	}

	if _, err := st.SetActive(999_999, true); !errors.Is(err, store.ErrKeyNotFound) {
		t.Fatalf("SetActive(missing) error = %v, want ErrKeyNotFound", err)
	}
}

func TestKeyByID(t *testing.T) {
	t.Parallel()
	st := openMemory(t)
	rec, err := st.AddKey("tavily", "k1", "primary")
	if err != nil {
		t.Fatalf("AddKey() error = %v", err)
	}
	got, err := st.KeyByID(rec.ID)
	if err != nil {
		t.Fatalf("KeyByID() error = %v", err)
	}
	if got.ID != rec.ID || got.Provider != rec.Provider || got.Key != rec.Key ||
		got.Label != rec.Label || got.Active != rec.Active {
		t.Fatalf("KeyByID() = %+v, want %+v", got, rec)
	}
	if _, err := st.KeyByID(999_999); !errors.Is(err, store.ErrKeyNotFound) {
		t.Fatalf("KeyByID(missing) error = %v, want ErrKeyNotFound", err)
	}
}

func TestDeleteKey(t *testing.T) {
	t.Parallel()
	st := openMemory(t)
	first, err := st.AddKey("tavily", "k1", "")
	if err != nil {
		t.Fatalf("AddKey(k1) error = %v", err)
	}
	if _, err := st.AddKey("tavily", "k2", ""); err != nil {
		t.Fatalf("AddKey(k2) error = %v", err)
	}
	if err := st.DeleteKey(first.ID); err != nil {
		t.Fatalf("DeleteKey() error = %v", err)
	}
	records, err := st.ListKeys("tavily")
	if err != nil {
		t.Fatalf("ListKeys() error = %v", err)
	}
	if got := keyValues(records); !reflect.DeepEqual(got, []string{"k2"}) {
		t.Fatalf("keys after delete = %v, want [k2]", got)
	}
	if err := st.DeleteKey(first.ID); !errors.Is(err, store.ErrKeyNotFound) {
		t.Fatalf("second DeleteKey() error = %v, want ErrKeyNotFound", err)
	}
	if err := st.DeleteKey(999_999); !errors.Is(err, store.ErrKeyNotFound) {
		t.Fatalf("DeleteKey(missing) error = %v, want ErrKeyNotFound", err)
	}
}

func TestUpdateKeyStateByID(t *testing.T) {
	t.Parallel()
	st := openMemory(t)
	rec, err := st.AddKey("tavily", "k1", "")
	if err != nil {
		t.Fatalf("AddKey() error = %v", err)
	}
	cooldown := time.Unix(1_800_000_000, 456_000_000).UTC()
	if err := st.UpdateKeyStateByID(rec.ID, 2, cooldown); err != nil {
		t.Fatalf("UpdateKeyStateByID() error = %v", err)
	}
	records, err := st.ListKeys("tavily")
	if err != nil {
		t.Fatalf("ListKeys() error = %v", err)
	}
	if len(records) != 1 || records[0].FailureCount != 2 ||
		!records[0].CooldownUntil.Equal(cooldown) || records[0].CooldownUntil.Location() != time.UTC {
		t.Fatalf("record after UpdateKeyStateByID = %+v, want failures 2 cooldown %v UTC", records, cooldown)
	}

	if err := st.UpdateKeyStateByID(rec.ID, 0, time.Time{}); err != nil {
		t.Fatalf("UpdateKeyStateByID(zero time) error = %v", err)
	}
	records, err = st.ListKeys("tavily")
	if err != nil {
		t.Fatalf("ListKeys() error = %v", err)
	}
	if len(records) != 1 || records[0].FailureCount != 0 || !records[0].CooldownUntil.IsZero() {
		t.Fatalf("record after zero UpdateKeyStateByID = %+v, want zero state", records[0])
	}

	if err := st.UpdateKeyStateByID(rec.ID, -4, cooldown); err != nil {
		t.Fatalf("UpdateKeyStateByID(negative failures) error = %v", err)
	}
	records, err = st.ListKeys("tavily")
	if err != nil {
		t.Fatalf("ListKeys() error = %v", err)
	}
	if records[0].FailureCount != 0 {
		t.Fatalf("FailureCount = %d, want negative clamped to 0", records[0].FailureCount)
	}

	if err := st.UpdateKeyStateByID(999_999, 5, cooldown); err != nil {
		t.Fatalf("UpdateKeyStateByID(missing id) error = %v, want nil ignored", err)
	}
	all, err := st.ListKeys("")
	if err != nil {
		t.Fatalf("ListKeys() error = %v", err)
	}
	if len(all) != 1 || all[0].FailureCount != 0 || !all[0].CooldownUntil.Equal(cooldown) {
		t.Fatalf("records after missing-id update = %+v, want unchanged failures=0 cooldown=%v", all, cooldown)
	}
}

func TestOpenRejectsNewerSchemaVersion(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "future.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("sql.Open() error = %v", err)
	}
	if _, err := db.Exec(`CREATE TABLE schema_migrations (
		version INTEGER PRIMARY KEY,
		applied_at INTEGER NOT NULL
	)`); err != nil {
		_ = db.Close()
		t.Fatalf("create schema_migrations: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO schema_migrations (version, applied_at) VALUES (6, 1)`); err != nil {
		_ = db.Close()
		t.Fatalf("insert future schema version: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("db.Close() error = %v", err)
	}

	st, err := store.Open(path)
	if err == nil {
		_ = st.Close()
		t.Fatal("Open(newer schema) error = nil, want rejection")
	}
	if !strings.Contains(err.Error(), "newer") || !strings.Contains(err.Error(), "6") {
		t.Fatalf("Open(newer schema) error = %v, want message naming newer version 6", err)
	}
}

func TestMigrateV1ToV2PreservesKeys(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "v1.db")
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
		`CREATE TABLE api_keys (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			provider TEXT NOT NULL,
			key TEXT NOT NULL,
			label TEXT NOT NULL DEFAULT '',
			active INTEGER NOT NULL DEFAULT 1,
			failure_count INTEGER NOT NULL DEFAULT 0,
			cooldown_until INTEGER NOT NULL DEFAULT 0,
			created_at INTEGER NOT NULL,
			updated_at INTEGER NOT NULL,
			UNIQUE(provider, key)
		)`,
		`INSERT INTO api_keys (provider, key, label, active, failure_count, cooldown_until, created_at, updated_at)
			VALUES ('tavily', 'legacy-key', 'legacy', 1, 2, 1900000000123, 1800000000000, 1800000000001)`,
	}
	for _, stmt := range ddl {
		if _, err := db.Exec(stmt); err != nil {
			_ = db.Close()
			t.Fatalf("setup v1 schema: %v", err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatalf("db.Close() error = %v", err)
	}

	st, err := store.Open(path)
	if err != nil {
		t.Fatalf("Open(v1 db) error = %v", err)
	}
	defer func() {
		if err := st.Close(); err != nil {
			t.Errorf("Close() error = %v", err)
		}
	}()

	keys, err := st.ListKeys("tavily")
	if err != nil {
		t.Fatalf("ListKeys() after migration error = %v", err)
	}
	if len(keys) != 1 {
		t.Fatalf("ListKeys() after migration = %+v, want 1 preserved key", keys)
	}
	got := keys[0]
	if got.Provider != "tavily" || got.Key != "legacy-key" || got.Label != "legacy" || !got.Active ||
		got.FailureCount != 2 || got.CooldownUntil.UnixMilli() != 1900000000123 {
		t.Fatalf("preserved key = %+v, want original state", got)
	}

	token, err := st.CreateToken("migrated", 10, 0)
	if err != nil {
		t.Fatalf("CreateToken() on migrated db error = %v", err)
	}
	if token.Token == "" {
		t.Fatal("CreateToken() returned empty token after migration")
	}
	if err := st.InsertRequestLogs([]store.RequestLogEntry{{
		Timestamp:    time.UnixMilli(1800000000000).UTC(),
		RequestID:    "req-migrated",
		Method:       "GET",
		Path:         "/v1/search",
		ProviderUsed: "tavily",
		Status:       200,
	}}); err != nil {
		t.Fatalf("InsertRequestLogs() on migrated db error = %v", err)
	}
	if err := st.SaveProviderStates([]store.ProviderState{{
		Provider:    "tavily",
		HealthJSON:  "{}",
		BreakerJSON: "{}",
		UpdatedAt:   time.UnixMilli(1800000000000).UTC(),
	}}); err != nil {
		t.Fatalf("SaveProviderStates() on migrated db error = %v", err)
	}
}

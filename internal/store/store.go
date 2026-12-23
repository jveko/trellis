// Package store persists provider API keys, their rotation state, API tokens,
// provider health snapshots, and request logs in SQLite.
package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

// Store errors surfaced to CLI and startup callers.
var (
	ErrDuplicateKey = errors.New("key already exists")
	ErrKeyNotFound  = errors.New("key not found")
)

const schemaVersion = 6

// KeyRecord is one persisted provider API key with its rotation state.
type KeyRecord struct {
	ID            int64
	Provider      string
	Key           string
	Label         string
	Active        bool
	FailureCount  int
	CooldownUntil time.Time
	CreatedAt     time.Time
	UpdatedAt     time.Time
}

// Store is a SQLite-backed key store using the pure-Go modernc driver.
type Store struct {
	db   *sql.DB
	path string
}

// Open opens or creates the SQLite database at path and applies migrations.
// Use ":memory:" for an ephemeral database (single connection).
func Open(path string) (*Store, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return nil, errors.New("database path is empty")
	}
	if path != ":memory:" && !strings.HasPrefix(path, "file:") {
		if dir := filepath.Dir(path); dir != "." && dir != "" {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return nil, fmt.Errorf("create database directory: %w", err)
			}
		}
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)

	for _, pragma := range []string{
		"PRAGMA busy_timeout = 5000",
		"PRAGMA foreign_keys = ON",
		"PRAGMA synchronous = NORMAL",
	} {
		if _, err := db.ExecContext(context.Background(), pragma); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("configure sqlite: %w", err)
		}
	}
	var journalMode string
	if err := db.QueryRowContext(context.Background(), "PRAGMA journal_mode = WAL").Scan(&journalMode); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("enable WAL: %w", err)
	}

	st := &Store{db: db, path: path}
	if err := st.migrate(); err != nil {
		_ = db.Close()
		return nil, err
	}
	if path != ":memory:" && !strings.HasPrefix(path, "file:") {
		_ = os.Chmod(path, 0o600)
		_ = os.Chmod(path+"-wal", 0o600)
		_ = os.Chmod(path+"-shm", 0o600)
	}
	return st, nil
}

// Close closes the underlying database.
func (s *Store) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

func (s *Store) migrate() error {
	tx, err := s.db.BeginTx(context.Background(), nil)
	if err != nil {
		return fmt.Errorf("begin migration: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	const migrationsTable = `CREATE TABLE IF NOT EXISTS schema_migrations (
		version INTEGER PRIMARY KEY,
		applied_at INTEGER NOT NULL
	)`
	if _, err := tx.ExecContext(context.Background(), migrationsTable); err != nil {
		return fmt.Errorf("create schema_migrations: %w", err)
	}
	var version int
	if err := tx.QueryRowContext(context.Background(), `SELECT COALESCE(MAX(version), 0) FROM schema_migrations`).Scan(&version); err != nil {
		return fmt.Errorf("read schema version: %w", err)
	}
	if version > schemaVersion {
		return fmt.Errorf("database schema version %d is newer than supported version %d", version, schemaVersion)
	}
	if version < 1 {
		const createKeys = `CREATE TABLE IF NOT EXISTS api_keys (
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
		)`
		if _, err := tx.ExecContext(context.Background(), createKeys); err != nil {
			return fmt.Errorf("create api_keys: %w", err)
		}
		if _, err := tx.ExecContext(context.Background(), `CREATE INDEX IF NOT EXISTS idx_api_keys_provider ON api_keys(provider)`); err != nil {
			return fmt.Errorf("create api_keys provider index: %w", err)
		}
		if _, err := tx.ExecContext(context.Background(), `INSERT INTO schema_migrations (version, applied_at) VALUES (1, ?)`, nowMillis()); err != nil {
			return fmt.Errorf("record schema version: %w", err)
		}
	}
	if version < 2 {
		const createTokens = `CREATE TABLE IF NOT EXISTS api_tokens (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			token TEXT NOT NULL UNIQUE,
			name TEXT NOT NULL,
			active INTEGER NOT NULL DEFAULT 1,
			rpm_limit INTEGER NOT NULL DEFAULT 0,
			daily_limit INTEGER NOT NULL DEFAULT 0,
			created_at INTEGER NOT NULL,
			updated_at INTEGER NOT NULL,
			last_used_at INTEGER NOT NULL DEFAULT 0
		)`
		if _, err := tx.ExecContext(context.Background(), createTokens); err != nil {
			return fmt.Errorf("create api_tokens: %w", err)
		}
		const createProviderState = `CREATE TABLE IF NOT EXISTS provider_state (
			provider TEXT PRIMARY KEY,
			health_json TEXT NOT NULL,
			breaker_json TEXT NOT NULL,
			updated_at INTEGER NOT NULL
		)`
		if _, err := tx.ExecContext(context.Background(), createProviderState); err != nil {
			return fmt.Errorf("create provider_state: %w", err)
		}
		const createRequestLog = `CREATE TABLE IF NOT EXISTS request_log (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			ts INTEGER NOT NULL,
			request_id TEXT NOT NULL DEFAULT '',
			token_id INTEGER NOT NULL DEFAULT 0,
			method TEXT NOT NULL DEFAULT '',
			path TEXT NOT NULL DEFAULT '',
			tool TEXT NOT NULL DEFAULT '',
			provider_used TEXT NOT NULL DEFAULT '',
			status INTEGER NOT NULL DEFAULT 0,
			latency_ms REAL NOT NULL DEFAULT 0,
			bytes_out INTEGER NOT NULL DEFAULT 0,
			cost_usd REAL NOT NULL DEFAULT 0,
			error TEXT NOT NULL DEFAULT ''
		)`
		if _, err := tx.ExecContext(context.Background(), createRequestLog); err != nil {
			return fmt.Errorf("create request_log: %w", err)
		}
		for _, stmt := range []string{
			`CREATE INDEX IF NOT EXISTS idx_request_log_ts ON request_log(ts)`,
			`CREATE INDEX IF NOT EXISTS idx_request_log_tool ON request_log(tool)`,
			`CREATE INDEX IF NOT EXISTS idx_request_log_provider_used ON request_log(provider_used)`,
		} {
			if _, err := tx.ExecContext(context.Background(), stmt); err != nil {
				return fmt.Errorf("create request_log index: %w", err)
			}
		}
		if _, err := tx.ExecContext(context.Background(), `INSERT INTO schema_migrations (version, applied_at) VALUES (2, ?)`, nowMillis()); err != nil {
			return fmt.Errorf("record schema version 2: %w", err)
		}
	}
	if version < 3 {
		const createRequestLogV3 = `CREATE TABLE IF NOT EXISTS request_log (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			ts INTEGER NOT NULL,
			request_id TEXT NOT NULL DEFAULT '',
			token_id INTEGER NOT NULL DEFAULT 0,
			method TEXT NOT NULL DEFAULT '',
			path TEXT NOT NULL DEFAULT '',
			tool TEXT NOT NULL DEFAULT '',
			provider_used TEXT NOT NULL DEFAULT '',
			status INTEGER NOT NULL DEFAULT 0,
			latency_ms REAL NOT NULL DEFAULT 0,
			bytes_out INTEGER NOT NULL DEFAULT 0,
			cost_usd REAL NOT NULL DEFAULT 0,
			error TEXT NOT NULL DEFAULT '',
			error_code TEXT NOT NULL DEFAULT '',
			rate_limited INTEGER NOT NULL DEFAULT 0,
			retry_after_seconds INTEGER NOT NULL DEFAULT 0,
			provider_errors INTEGER NOT NULL DEFAULT 0
		)`
		if _, err := tx.ExecContext(context.Background(), createRequestLogV3); err != nil {
			return fmt.Errorf("create request_log v3: %w", err)
		}
		for _, col := range []struct {
			name string
			ddl  string
		}{
			{"error_code", `ALTER TABLE request_log ADD COLUMN error_code TEXT NOT NULL DEFAULT ''`},
			{"rate_limited", `ALTER TABLE request_log ADD COLUMN rate_limited INTEGER NOT NULL DEFAULT 0`},
			{"retry_after_seconds", `ALTER TABLE request_log ADD COLUMN retry_after_seconds INTEGER NOT NULL DEFAULT 0`},
			{"provider_errors", `ALTER TABLE request_log ADD COLUMN provider_errors INTEGER NOT NULL DEFAULT 0`},
		} {
			exists, err := tableColumnExists(tx, "request_log", col.name)
			if err != nil {
				return fmt.Errorf("inspect request_log column %s: %w", col.name, err)
			}
			if !exists {
				if _, err := tx.ExecContext(context.Background(), col.ddl); err != nil {
					return fmt.Errorf("add request_log column %s: %w", col.name, err)
				}
			}
		}
		if _, err := tx.ExecContext(context.Background(), `CREATE INDEX IF NOT EXISTS idx_request_log_error_code ON request_log(error_code)`); err != nil {
			return fmt.Errorf("create request_log error_code index: %w", err)
		}
		if _, err := tx.ExecContext(context.Background(), `INSERT INTO schema_migrations (version, applied_at) VALUES (3, ?)`, nowMillis()); err != nil {
			return fmt.Errorf("record schema version 3: %w", err)
		}
	}
	if version < 4 {
		exists, err := tableColumnExists(tx, "request_log", "provider_error_details")
		if err != nil {
			return fmt.Errorf("inspect request_log column provider_error_details: %w", err)
		}
		if !exists {
			if _, err := tx.ExecContext(context.Background(),
				`ALTER TABLE request_log ADD COLUMN provider_error_details TEXT NOT NULL DEFAULT ''`); err != nil {
				return fmt.Errorf("add request_log column provider_error_details: %w", err)
			}
		}
		if _, err := tx.ExecContext(context.Background(), `INSERT INTO schema_migrations (version, applied_at) VALUES (4, ?)`, nowMillis()); err != nil {
			return fmt.Errorf("record schema version 4: %w", err)
		}
	}
	if version < 5 {
		exists, err := tableColumnExists(tx, "api_tokens", "role")
		if err != nil {
			return fmt.Errorf("inspect api_tokens column role: %w", err)
		}
		if !exists {
			if _, err := tx.ExecContext(context.Background(),
				`ALTER TABLE api_tokens ADD COLUMN role TEXT NOT NULL DEFAULT 'standard'`); err != nil {
				return fmt.Errorf("add api_tokens column role: %w", err)
			}
		}
		if _, err := tx.ExecContext(context.Background(), `INSERT INTO schema_migrations (version, applied_at) VALUES (5, ?)`, nowMillis()); err != nil {
			return fmt.Errorf("record schema version 5: %w", err)
		}
	}
	if version < 6 {
		exists, err := tableColumnExists(tx, "api_tokens", "source")
		if err != nil {
			return fmt.Errorf("inspect api_tokens column source: %w", err)
		}
		if !exists {
			if _, err := tx.ExecContext(context.Background(),
				`ALTER TABLE api_tokens ADD COLUMN source TEXT NOT NULL DEFAULT ''`); err != nil {
				return fmt.Errorf("add api_tokens column source: %w", err)
			}
		}
		if _, err := tx.ExecContext(context.Background(), `INSERT INTO schema_migrations (version, applied_at) VALUES (6, ?)`, nowMillis()); err != nil {
			return fmt.Errorf("record schema version 6: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit migration: %w", err)
	}
	return nil
}

func tableColumnExists(tx *sql.Tx, table, column string) (bool, error) {
	rows, err := tx.QueryContext(context.Background(), fmt.Sprintf(`PRAGMA table_info(%s)`, table))
	if err != nil {
		return false, err
	}
	defer func() { _ = rows.Close() }()
	found := false
	for rows.Next() {
		var (
			cid     int
			name    string
			colType string
			notNull int
			dflt    sql.NullString
			pk      int
		)
		if err := rows.Scan(&cid, &name, &colType, &notNull, &dflt, &pk); err != nil {
			return false, err
		}
		if name == column {
			found = true
		}
	}
	return found, rows.Err()
}

// ImportKeys inserts keys for provider when absent, preserving existing rows
// and state. It returns the number of newly inserted keys.
func (s *Store) ImportKeys(provider string, keys []string) (int, error) {
	provider, err := normalizeProvider(provider)
	if err != nil {
		return 0, err
	}
	if len(keys) == 0 {
		return 0, nil
	}
	tx, err := s.db.BeginTx(context.Background(), nil)
	if err != nil {
		return 0, fmt.Errorf("begin key import: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	stmt, err := tx.PrepareContext(context.Background(), `INSERT INTO api_keys
		(provider, key, label, active, failure_count, cooldown_until, created_at, updated_at)
		VALUES (?, ?, '', 1, 0, 0, ?, ?)
		ON CONFLICT(provider, key) DO NOTHING`)
	if err != nil {
		return 0, fmt.Errorf("prepare key import: %w", err)
	}
	defer func() { _ = stmt.Close() }()

	now := nowMillis()
	inserted := 0
	for _, raw := range keys {
		key := strings.TrimSpace(raw)
		if key == "" {
			continue
		}
		res, err := stmt.ExecContext(context.Background(), provider, key, now, now)
		if err != nil {
			return 0, fmt.Errorf("import key: %w", err)
		}
		if n, _ := res.RowsAffected(); n > 0 {
			inserted++
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("commit key import: %w", err)
	}
	return inserted, nil
}

// AddKey adds one active key. Duplicate (provider, key) pairs return
// ErrDuplicateKey.
func (s *Store) AddKey(provider, key, label string) (KeyRecord, error) {
	provider, err := normalizeProvider(provider)
	if err != nil {
		return KeyRecord{}, err
	}
	key = strings.TrimSpace(key)
	if key == "" {
		return KeyRecord{}, errors.New("key must not be empty")
	}
	label = strings.TrimSpace(label)
	now := nowMillis()
	res, err := s.db.ExecContext(context.Background(), `INSERT INTO api_keys
		(provider, key, label, active, failure_count, cooldown_until, created_at, updated_at)
		VALUES (?, ?, ?, 1, 0, 0, ?, ?)
		ON CONFLICT(provider, key) DO NOTHING`, provider, key, label, now, now)
	if err != nil {
		return KeyRecord{}, fmt.Errorf("insert key: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return KeyRecord{}, ErrDuplicateKey
	}
	return s.keyByProviderKey(provider, key)
}

// ListKeys returns all keys (active and disabled), optionally filtered by
// provider, ordered by provider then id.
func (s *Store) ListKeys(provider string) ([]KeyRecord, error) {
	query := `SELECT id, provider, key, label, active, failure_count, cooldown_until, created_at, updated_at FROM api_keys`
	args := make([]any, 0, 1)
	if strings.TrimSpace(provider) != "" {
		p, err := normalizeProvider(provider)
		if err != nil {
			return nil, err
		}
		query += ` WHERE provider = ?`
		args = append(args, p)
	}
	query += ` ORDER BY provider, id`
	return s.queryKeys(query, args...)
}

// ActiveKeys returns active keys for provider ordered by id.
func (s *Store) ActiveKeys(provider string) ([]KeyRecord, error) {
	p, err := normalizeProvider(provider)
	if err != nil {
		return nil, err
	}
	return s.queryKeys(`SELECT id, provider, key, label, active, failure_count, cooldown_until, created_at, updated_at
		FROM api_keys WHERE provider = ? AND active = 1 ORDER BY id`, p)
}

// SetActive enables or disables a key. Enabling resets failure strikes and
// cooldown state, mirroring mysearch's admin toggle.
func (s *Store) SetActive(id int64, active bool) (KeyRecord, error) {
	now := nowMillis()
	var err error
	if active {
		_, err = s.db.ExecContext(context.Background(), `UPDATE api_keys SET active = 1, failure_count = 0, cooldown_until = 0, updated_at = ? WHERE id = ?`, now, id)
	} else {
		_, err = s.db.ExecContext(context.Background(), `UPDATE api_keys SET active = 0, cooldown_until = 0, updated_at = ? WHERE id = ?`, now, id)
	}
	if err != nil {
		return KeyRecord{}, fmt.Errorf("update key active state: %w", err)
	}
	return s.KeyByID(id)
}

// DeleteKey removes a key by id.
func (s *Store) DeleteKey(id int64) error {
	res, err := s.db.ExecContext(context.Background(), `DELETE FROM api_keys WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("delete key: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrKeyNotFound
	}
	return nil
}

// UpdateKeyStateByID persists rotation state for a key by record id. Missing
// rows are ignored and negative failure counts are clamped to zero.
func (s *Store) UpdateKeyStateByID(id int64, failures int, cooldownUntil time.Time) error {
	if failures < 0 {
		failures = 0
	}
	if _, err := s.db.ExecContext(context.Background(), `UPDATE api_keys
		SET failure_count = ?, cooldown_until = ?, updated_at = ?
		WHERE id = ?`,
		failures, toMillis(cooldownUntil), nowMillis(), id); err != nil {
		return fmt.Errorf("update key state: %w", err)
	}
	return nil
}

// KeyByID returns one key by record id.
func (s *Store) KeyByID(id int64) (KeyRecord, error) {
	rows, err := s.db.QueryContext(context.Background(), `SELECT id, provider, key, label, active, failure_count, cooldown_until, created_at, updated_at
		FROM api_keys WHERE id = ?`, id)
	if err != nil {
		return KeyRecord{}, fmt.Errorf("query key: %w", err)
	}
	defer func() { _ = rows.Close() }()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return KeyRecord{}, err
		}
		return KeyRecord{}, ErrKeyNotFound
	}
	record, err := scanKey(rows)
	if err != nil {
		return KeyRecord{}, err
	}
	return record, nil
}

func (s *Store) keyByProviderKey(provider, key string) (KeyRecord, error) {
	rows, err := s.db.QueryContext(context.Background(), `SELECT id, provider, key, label, active, failure_count, cooldown_until, created_at, updated_at
		FROM api_keys WHERE provider = ? AND key = ?`, provider, key)
	if err != nil {
		return KeyRecord{}, fmt.Errorf("query key: %w", err)
	}
	defer func() { _ = rows.Close() }()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return KeyRecord{}, err
		}
		return KeyRecord{}, ErrKeyNotFound
	}
	return scanKey(rows)
}

func (s *Store) queryKeys(query string, args ...any) ([]KeyRecord, error) {
	rows, err := s.db.QueryContext(context.Background(), query, args...)
	if err != nil {
		return nil, fmt.Errorf("query keys: %w", err)
	}
	defer func() { _ = rows.Close() }()
	records := make([]KeyRecord, 0)
	for rows.Next() {
		record, err := scanKey(rows)
		if err != nil {
			return nil, err
		}
		records = append(records, record)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate keys: %w", err)
	}
	return records, nil
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanKey(row rowScanner) (KeyRecord, error) {
	var (
		record   KeyRecord
		active   int
		cooldown int64
		created  int64
		updated  int64
	)
	if err := row.Scan(&record.ID, &record.Provider, &record.Key, &record.Label, &active,
		&record.FailureCount, &cooldown, &created, &updated); err != nil {
		return KeyRecord{}, fmt.Errorf("scan key: %w", err)
	}
	record.Active = active != 0
	record.CooldownUntil = fromMillis(cooldown)
	record.CreatedAt = fromMillis(created)
	record.UpdatedAt = fromMillis(updated)
	return record, nil
}

func normalizeProvider(provider string) (string, error) {
	provider = strings.ToLower(strings.TrimSpace(provider))
	if provider == "" {
		return "", errors.New("provider must not be empty")
	}
	return provider, nil
}

func nowMillis() int64 {
	return time.Now().UnixMilli()
}

func toMillis(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixMilli()
}

func fromMillis(ms int64) time.Time {
	if ms <= 0 {
		return time.Time{}
	}
	return time.UnixMilli(ms).UTC()
}

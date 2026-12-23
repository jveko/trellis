package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Token errors surfaced to CLI and HTTP handlers.
var (
	ErrTokenNotFound    = errors.New("token not found")
	ErrTokenDuplicate   = errors.New("token already exists")
	ErrInvalidTokenRole = errors.New("invalid token role")
	ErrLastAdminToken   = errors.New("cannot disable or delete the last active admin token")
	ErrEnvManagedToken  = errors.New("environment-managed token cannot be disabled or deleted")
)

// Token roles. Standard tokens may use API routes; admin tokens may also
// manage keys and tokens.
const (
	TokenRoleStandard = "standard"
	TokenRoleAdmin    = "admin"
)

// TokenRecord is one persisted API token with its limits and usage metadata.
type TokenRecord struct {
	ID         int64
	Token      string
	Name       string
	Active     bool
	Role       string
	RPMLimit   int
	DailyLimit int
	CreatedAt  time.Time
	UpdatedAt  time.Time
	LastUsedAt time.Time
	Source     string
}

const tokenColumns = `id, token, name, active, role, rpm_limit, daily_limit, created_at, updated_at, last_used_at, source`

// CreateToken creates an active standard-role API token with a
// cryptographically random value. The name is required and limits must not be
// negative.
func (s *Store) CreateToken(name string, rpmLimit, dailyLimit int) (TokenRecord, error) {
	return s.CreateTokenWithRole(name, TokenRoleStandard, rpmLimit, dailyLimit)
}

// CreateTokenWithRole creates an active API token with the given role and a
// cryptographically random value. The name is required, the role must be
// standard or admin, and limits must not be negative.
func (s *Store) CreateTokenWithRole(name, role string, rpmLimit, dailyLimit int) (TokenRecord, error) {
	if role != TokenRoleStandard && role != TokenRoleAdmin {
		return TokenRecord{}, ErrInvalidTokenRole
	}
	name = strings.TrimSpace(name)
	if name == "" {
		return TokenRecord{}, errors.New("token name must not be empty")
	}
	if rpmLimit < 0 || dailyLimit < 0 {
		return TokenRecord{}, errors.New("token limits must not be negative")
	}
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return TokenRecord{}, fmt.Errorf("generate token: %w", err)
	}
	token := "tok-" + base64.RawURLEncoding.EncodeToString(raw[:])
	now := nowMillis()
	res, err := s.db.ExecContext(context.Background(), `INSERT INTO api_tokens
		(token, name, active, role, rpm_limit, daily_limit, created_at, updated_at, last_used_at)
		VALUES (?, ?, 1, ?, ?, ?, ?, ?, 0)
		ON CONFLICT(token) DO NOTHING`, token, name, role, rpmLimit, dailyLimit, now, now)
	if err != nil {
		return TokenRecord{}, fmt.Errorf("insert token: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return TokenRecord{}, ErrTokenDuplicate
	}
	id, err := res.LastInsertId()
	if err != nil {
		return TokenRecord{}, fmt.Errorf("read token id: %w", err)
	}
	return s.tokenByID(id)
}

// ListTokens returns all tokens ordered by id.
func (s *Store) ListTokens() ([]TokenRecord, error) {
	return s.queryTokens(`SELECT ` + tokenColumns + ` FROM api_tokens ORDER BY id`)
}

// TokenByValue looks up one token by its secret value.
func (s *Store) TokenByValue(token string) (TokenRecord, error) {
	token = strings.TrimSpace(token)
	if token == "" {
		return TokenRecord{}, ErrTokenNotFound
	}
	return s.tokenByValue(token)
}

// SetTokenActive enables or disables a token. Deactivating the last active
// admin token returns ErrLastAdminToken.
func (s *Store) SetTokenActive(id int64, active bool) (TokenRecord, error) {
	tx, err := s.db.BeginTx(context.Background(), nil)
	if err != nil {
		return TokenRecord{}, fmt.Errorf("begin token active update: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	record, err := tokenByIDTx(tx, id)
	if err != nil {
		return TokenRecord{}, err
	}
	if !active && record.Source == "env" {
		return TokenRecord{}, ErrEnvManagedToken
	}
	if !active && record.Role == TokenRoleAdmin && record.Active {
		if err := ensureAdminRemains(tx); err != nil {
			return TokenRecord{}, err
		}
	}
	flag := 0
	if active {
		flag = 1
	}
	if _, err := tx.ExecContext(context.Background(), `UPDATE api_tokens
		SET active = ?, updated_at = ? WHERE id = ?`, flag, nowMillis(), id); err != nil {
		return TokenRecord{}, fmt.Errorf("update token active state: %w", err)
	}
	updated, err := tokenByIDTx(tx, id)
	if err != nil {
		return TokenRecord{}, err
	}
	if err := tx.Commit(); err != nil {
		return TokenRecord{}, fmt.Errorf("commit token active update: %w", err)
	}
	return updated, nil
}

// DeleteToken removes a token by id. Deleting the last active admin token
// returns ErrLastAdminToken.
func (s *Store) DeleteToken(id int64) error {
	tx, err := s.db.BeginTx(context.Background(), nil)
	if err != nil {
		return fmt.Errorf("begin token delete: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	record, err := tokenByIDTx(tx, id)
	if err != nil {
		return err
	}
	if record.Source == "env" {
		return ErrEnvManagedToken
	}
	if record.Role == TokenRoleAdmin && record.Active {
		if err := ensureAdminRemains(tx); err != nil {
			return err
		}
	}
	res, err := tx.ExecContext(context.Background(), `DELETE FROM api_tokens WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("delete token: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrTokenNotFound
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit token delete: %w", err)
	}
	return nil
}

// EnvAdminResult reports what ReconcileEnvAdminToken changed.
type EnvAdminResult struct {
	Created  bool
	Updated  bool
	Disabled int
}

// ReconcileEnvAdminToken ensures the environment-provided admin token is the
// single active env-sourced admin token. An empty token disables env-sourced
// admin tokens only when another non-env active admin remains.
func (s *Store) ReconcileEnvAdminToken(token string) (EnvAdminResult, error) {
	token = strings.TrimSpace(token)
	tx, err := s.db.BeginTx(context.Background(), nil)
	if err != nil {
		return EnvAdminResult{}, fmt.Errorf("begin env admin reconcile: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	now := nowMillis()
	var result EnvAdminResult
	if token != "" {
		var id int64
		err := tx.QueryRowContext(context.Background(),
			`SELECT id FROM api_tokens WHERE token = ?`, token).Scan(&id)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			_, err = tx.ExecContext(context.Background(), `INSERT INTO api_tokens
				(token, name, active, role, rpm_limit, daily_limit, created_at, updated_at, last_used_at, source)
				VALUES (?, 'env-admin', 1, ?, 0, 0, ?, ?, 0, 'env')`,
				token, TokenRoleAdmin, now, now)
			if err != nil {
				return EnvAdminResult{}, fmt.Errorf("insert env admin token: %w", err)
			}
			result.Created = true
		case err != nil:
			return EnvAdminResult{}, fmt.Errorf("look up env admin token: %w", err)
		default:
			res, err := tx.ExecContext(context.Background(), `UPDATE api_tokens
				SET active = 1, role = ?, source = 'env', updated_at = ?
				WHERE id = ? AND (active <> 1 OR role <> ? OR source <> 'env')`,
				TokenRoleAdmin, now, id, TokenRoleAdmin)
			if err != nil {
				return EnvAdminResult{}, fmt.Errorf("promote env admin token: %w", err)
			}
			if n, _ := res.RowsAffected(); n > 0 {
				result.Updated = true
			}
		}
		res, err := tx.ExecContext(context.Background(), `UPDATE api_tokens
			SET active = 0, updated_at = ?
			WHERE active = 1 AND role = ? AND source = 'env' AND token <> ?`,
			now, TokenRoleAdmin, token)
		if err != nil {
			return EnvAdminResult{}, fmt.Errorf("disable stale env admin tokens: %w", err)
		}
		disabled, _ := res.RowsAffected()
		result.Disabled = int(disabled)
	} else {
		var others int
		if err := tx.QueryRowContext(context.Background(),
			`SELECT COUNT(*) FROM api_tokens WHERE role = ? AND active = 1 AND source <> 'env'`,
			TokenRoleAdmin).Scan(&others); err != nil {
			return EnvAdminResult{}, fmt.Errorf("count non-env admin tokens: %w", err)
		}
		if others > 0 {
			res, err := tx.ExecContext(context.Background(), `UPDATE api_tokens
				SET active = 0, updated_at = ?
				WHERE active = 1 AND role = ? AND source = 'env'`,
				now, TokenRoleAdmin)
			if err != nil {
				return EnvAdminResult{}, fmt.Errorf("disable env admin tokens: %w", err)
			}
			disabled, _ := res.RowsAffected()
			result.Disabled = int(disabled)
		}
	}
	if err := tx.Commit(); err != nil {
		return EnvAdminResult{}, fmt.Errorf("commit env admin reconcile: %w", err)
	}
	return result, nil
}

// TouchToken updates a token's last-used timestamp. Missing tokens are
// ignored.
func (s *Store) TouchToken(id int64, when time.Time) error {
	ms := toMillis(when)
	if ms == 0 {
		ms = nowMillis()
	}
	if _, err := s.db.ExecContext(context.Background(), `UPDATE api_tokens SET last_used_at = ? WHERE id = ?`, ms, id); err != nil {
		return fmt.Errorf("touch token: %w", err)
	}
	return nil
}

func (s *Store) tokenByID(id int64) (TokenRecord, error) {
	records, err := s.queryTokens(`SELECT `+tokenColumns+` FROM api_tokens WHERE id = ?`, id)
	if err != nil {
		return TokenRecord{}, err
	}
	if len(records) == 0 {
		return TokenRecord{}, ErrTokenNotFound
	}
	return records[0], nil
}

func tokenByIDTx(tx *sql.Tx, id int64) (TokenRecord, error) {
	record, err := scanToken(tx.QueryRowContext(context.Background(),
		`SELECT `+tokenColumns+` FROM api_tokens WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return TokenRecord{}, ErrTokenNotFound
	}
	if err != nil {
		return TokenRecord{}, err
	}
	return record, nil
}

func ensureAdminRemains(tx *sql.Tx) error {
	var count int
	if err := tx.QueryRowContext(context.Background(),
		`SELECT COUNT(*) FROM api_tokens WHERE role = ? AND active = 1`, TokenRoleAdmin).Scan(&count); err != nil {
		return fmt.Errorf("count active admin tokens: %w", err)
	}
	if count <= 1 {
		return ErrLastAdminToken
	}
	return nil
}

func (s *Store) tokenByValue(token string) (TokenRecord, error) {
	records, err := s.queryTokens(`SELECT `+tokenColumns+` FROM api_tokens WHERE token = ?`, token)
	if err != nil {
		return TokenRecord{}, err
	}
	if len(records) == 0 {
		return TokenRecord{}, ErrTokenNotFound
	}
	return records[0], nil
}

func (s *Store) queryTokens(query string, args ...any) ([]TokenRecord, error) {
	rows, err := s.db.QueryContext(context.Background(), query, args...)
	if err != nil {
		return nil, fmt.Errorf("query tokens: %w", err)
	}
	defer func() { _ = rows.Close() }()
	records := make([]TokenRecord, 0)
	for rows.Next() {
		record, err := scanToken(rows)
		if err != nil {
			return nil, err
		}
		records = append(records, record)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate tokens: %w", err)
	}
	return records, nil
}

func scanToken(row rowScanner) (TokenRecord, error) {
	var (
		record  TokenRecord
		active  int
		created int64
		updated int64
		last    int64
	)
	if err := row.Scan(&record.ID, &record.Token, &record.Name, &active, &record.Role,
		&record.RPMLimit, &record.DailyLimit, &created, &updated, &last, &record.Source); err != nil {
		return TokenRecord{}, fmt.Errorf("scan token: %w", err)
	}
	record.Active = active != 0
	record.CreatedAt = fromMillis(created)
	record.UpdatedAt = fromMillis(updated)
	record.LastUsedAt = fromMillis(last)
	return record, nil
}

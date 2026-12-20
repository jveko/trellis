package store

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Token errors surfaced to CLI and HTTP handlers.
var (
	ErrTokenNotFound  = errors.New("token not found")
	ErrTokenDuplicate = errors.New("token already exists")
)

// TokenRecord is one persisted API token with its limits and usage metadata.
type TokenRecord struct {
	ID         int64
	Token      string
	Name       string
	Active     bool
	RPMLimit   int
	DailyLimit int
	CreatedAt  time.Time
	UpdatedAt  time.Time
	LastUsedAt time.Time
}

const tokenColumns = `id, token, name, active, rpm_limit, daily_limit, created_at, updated_at, last_used_at`

// CreateToken creates an active API token with a cryptographically random
// value. The name is required and limits must not be negative.
func (s *Store) CreateToken(name string, rpmLimit, dailyLimit int) (TokenRecord, error) {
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
		(token, name, active, rpm_limit, daily_limit, created_at, updated_at, last_used_at)
		VALUES (?, ?, 1, ?, ?, ?, ?, 0)
		ON CONFLICT(token) DO NOTHING`, token, name, rpmLimit, dailyLimit, now, now)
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

// SetTokenActive enables or disables a token.
func (s *Store) SetTokenActive(id int64, active bool) (TokenRecord, error) {
	flag := 0
	if active {
		flag = 1
	}
	res, err := s.db.ExecContext(context.Background(), `UPDATE api_tokens
		SET active = ?, updated_at = ? WHERE id = ?`, flag, nowMillis(), id)
	if err != nil {
		return TokenRecord{}, fmt.Errorf("update token active state: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return TokenRecord{}, ErrTokenNotFound
	}
	return s.tokenByID(id)
}

// DeleteToken removes a token by id.
func (s *Store) DeleteToken(id int64) error {
	res, err := s.db.ExecContext(context.Background(), `DELETE FROM api_tokens WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("delete token: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrTokenNotFound
	}
	return nil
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
	if err := row.Scan(&record.ID, &record.Token, &record.Name, &active,
		&record.RPMLimit, &record.DailyLimit, &created, &updated, &last); err != nil {
		return TokenRecord{}, fmt.Errorf("scan token: %w", err)
	}
	record.Active = active != 0
	record.CreatedAt = fromMillis(created)
	record.UpdatedAt = fromMillis(updated)
	record.LastUsedAt = fromMillis(last)
	return record, nil
}

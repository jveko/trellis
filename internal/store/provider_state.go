package store

import (
	"context"
	"fmt"
	"time"
)

// ProviderState is one provider's persisted health and breaker snapshot.
type ProviderState struct {
	Provider    string
	HealthJSON  string
	BreakerJSON string
	UpdatedAt   time.Time
}

// LoadProviderStates returns all persisted provider states ordered by
// provider name.
func (s *Store) LoadProviderStates() ([]ProviderState, error) {
	rows, err := s.db.QueryContext(context.Background(), `SELECT provider, health_json, breaker_json, updated_at
		FROM provider_state ORDER BY provider`)
	if err != nil {
		return nil, fmt.Errorf("query provider states: %w", err)
	}
	defer func() { _ = rows.Close() }()
	states := make([]ProviderState, 0)
	for rows.Next() {
		var (
			state   ProviderState
			updated int64
		)
		if err := rows.Scan(&state.Provider, &state.HealthJSON, &state.BreakerJSON, &updated); err != nil {
			return nil, fmt.Errorf("scan provider state: %w", err)
		}
		state.UpdatedAt = fromMillis(updated)
		states = append(states, state)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate provider states: %w", err)
	}
	return states, nil
}

// SaveProviderStates upserts provider states atomically in one transaction.
func (s *Store) SaveProviderStates(states []ProviderState) error {
	if len(states) == 0 {
		return nil
	}
	tx, err := s.db.BeginTx(context.Background(), nil)
	if err != nil {
		return fmt.Errorf("begin provider state save: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	stmt, err := tx.PrepareContext(context.Background(), `INSERT INTO provider_state
		(provider, health_json, breaker_json, updated_at)
		VALUES (?, ?, ?, ?)
		ON CONFLICT(provider) DO UPDATE SET
			health_json = excluded.health_json,
			breaker_json = excluded.breaker_json,
			updated_at = excluded.updated_at`)
	if err != nil {
		return fmt.Errorf("prepare provider state upsert: %w", err)
	}
	defer func() { _ = stmt.Close() }()
	for _, state := range states {
		if _, err := stmt.ExecContext(context.Background(), state.Provider, state.HealthJSON, state.BreakerJSON, toMillis(state.UpdatedAt)); err != nil {
			return fmt.Errorf("upsert provider state: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit provider state save: %w", err)
	}
	return nil
}

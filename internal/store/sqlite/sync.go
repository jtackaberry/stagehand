package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"go.urandom.ca/stagehand/internal/store"
)

func (s *Store) ProviderState(ctx context.Context, provider string) (store.ProviderState, error) {
	state := store.ProviderState{Provider: provider}
	var watermark, attempt, success sql.NullString
	err := s.reader.QueryRowContext(ctx, `
		SELECT data_watermark, last_attempt_at, last_success_at FROM provider_state WHERE provider = ?`,
		provider).Scan(&watermark, &attempt, &success)
	if errors.Is(err, sql.ErrNoRows) {
		return state, nil
	}
	if err != nil {
		return state, fmt.Errorf("reading sync state of %s: %w", provider, err)
	}
	for _, f := range []struct {
		col sql.NullString
		dst *time.Time
	}{{watermark, &state.Watermark}, {attempt, &state.LastAttempt}, {success, &state.LastSuccess}} {
		if !f.col.Valid {
			continue
		}
		if *f.dst, err = parseTime(f.col.String); err != nil {
			return state, fmt.Errorf("reading sync state of %s: %w", provider, err)
		}
	}
	return state, nil
}

func (s *Store) RecordSyncAttempt(ctx context.Context, provider string, at time.Time) error {
	_, err := s.writer.ExecContext(ctx, `
		INSERT INTO provider_state (provider, last_attempt_at) VALUES (?, ?)
		ON CONFLICT (provider) DO UPDATE SET last_attempt_at = excluded.last_attempt_at`,
		provider, formatTime(at))
	if err != nil {
		return fmt.Errorf("recording sync attempt of %s: %w", provider, err)
	}
	return nil
}

func (s *Store) RecordSyncSuccess(ctx context.Context, provider string, watermark, at time.Time) error {
	_, err := s.writer.ExecContext(ctx, `
		INSERT INTO provider_state (provider, data_watermark, last_success_at) VALUES (?, ?, ?)
		ON CONFLICT (provider) DO UPDATE SET
			data_watermark = excluded.data_watermark, last_success_at = excluded.last_success_at`,
		provider, formatTime(watermark), formatTime(at))
	if err != nil {
		return fmt.Errorf("recording sync of %s: %w", provider, err)
	}
	return nil
}

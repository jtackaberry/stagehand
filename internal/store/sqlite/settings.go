package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
)

// Setting returns one stored setting. The bool distinguishes an absent key from a stored
// JSON null, which a nil RawMessage alone could not.
func (s *Store) Setting(ctx context.Context, key string) (json.RawMessage, bool, error) {
	var value string
	err := s.reader.QueryRowContext(ctx, `SELECT value FROM settings WHERE key = ?`, key).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("reading setting %s: %w", key, err)
	}
	return json.RawMessage(value), true, nil
}

// Settings returns every stored setting.
//
// The whole table in one query is the intended access pattern: it holds a handful of rows,
// and the caller caches it briefly rather than querying per key.
func (s *Store) Settings(ctx context.Context) (map[string]json.RawMessage, error) {
	rows, err := s.reader.QueryContext(ctx, `SELECT key, value FROM settings`)
	if err != nil {
		return nil, fmt.Errorf("reading settings: %w", err)
	}
	defer rows.Close()

	out := map[string]json.RawMessage{}
	for rows.Next() {
		var key, value string
		if err := rows.Scan(&key, &value); err != nil {
			return nil, fmt.Errorf("scanning setting: %w", err)
		}
		out[key] = json.RawMessage(value)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("reading settings: %w", err)
	}
	return out, nil
}

// SetSetting stores a setting, replacing any existing value for the key.
func (s *Store) SetSetting(ctx context.Context, key string, value json.RawMessage) error {
	if !json.Valid(value) {
		// Storing malformed JSON would turn a bad write into a read error for every
		// subsequent caller, including ones that never touch this key.
		return fmt.Errorf("setting %s: value is not valid JSON", key)
	}
	_, err := s.writer.ExecContext(ctx,
		`INSERT INTO settings (key, value) VALUES (?, ?)
		 ON CONFLICT (key) DO UPDATE SET value = excluded.value`,
		key, string(value))
	if err != nil {
		return fmt.Errorf("writing setting %s: %w", key, err)
	}
	return nil
}

// DeleteSetting removes a stored setting. Removing one that isn't there is not an error: the
// caller wanted it gone, and it is.
func (s *Store) DeleteSetting(ctx context.Context, key string) error {
	if _, err := s.writer.ExecContext(ctx, `DELETE FROM settings WHERE key = ?`, key); err != nil {
		return fmt.Errorf("deleting setting %s: %w", key, err)
	}
	return nil
}

package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"go.urandom.ca/stagehand/internal/store"
)

// CachedSeries returns the cached entry for a provider's series, or ok false if there's none.
func (s *Store) CachedSeries(ctx context.Context, provider, providerID, ordering string) (store.CacheEntry, bool, error) {
	var e store.CacheEntry
	var fetched string
	err := s.reader.QueryRowContext(ctx, `
		SELECT format, fetched_at, data FROM provider_cache WHERE provider = ? AND provider_id = ? AND ordering = ?`,
		provider, providerID, ordering).Scan(&e.Format, &fetched, &e.Data)
	if errors.Is(err, sql.ErrNoRows) {
		return store.CacheEntry{}, false, nil
	}
	if err != nil {
		return store.CacheEntry{}, false, fmt.Errorf("reading cached %s:%s: %w", provider, providerID, err)
	}
	if e.FetchedAt, err = parseTime(fetched); err != nil {
		return store.CacheEntry{}, false, fmt.Errorf("cached %s:%s: %w", provider, providerID, err)
	}
	return e, true, nil
}

// CacheSeries stores a provider's series, replacing any earlier entry.
func (s *Store) CacheSeries(ctx context.Context, provider, providerID, ordering string, e store.CacheEntry) error {
	_, err := s.writer.ExecContext(ctx, `
		INSERT INTO provider_cache (provider, provider_id, ordering, format, fetched_at, data) VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT (provider, provider_id, ordering) DO UPDATE SET
			format = excluded.format, fetched_at = excluded.fetched_at, data = excluded.data`,
		provider, providerID, ordering, e.Format, formatTime(e.FetchedAt), e.Data)
	if err != nil {
		return fmt.Errorf("caching %s:%s: %w", provider, providerID, err)
	}
	return nil
}

// PurgeCache deletes cache entries fetched before cutoff, returning how many went.
func (s *Store) PurgeCache(ctx context.Context, cutoff time.Time) (int64, error) {
	res, err := s.writer.ExecContext(ctx, `DELETE FROM provider_cache WHERE fetched_at < ?`, formatTime(cutoff))
	if err != nil {
		return 0, fmt.Errorf("purging provider cache: %w", err)
	}
	return res.RowsAffected()
}

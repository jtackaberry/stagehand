package sqlite

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"database/sql/driver"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"modernc.org/sqlite"

	"go.urandom.ca/stagehand/internal/store"
)

// imageHash is the digest of an image's bytes that names its version: the first 8 bytes of
// its SHA-256, in hex. That's plenty to tell one series' successive banners apart.
func imageHash(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:8])
}

// The migration that added the hash column fills it in for images already cached, and SQLite
// has no hash function to do it with, so the store gives it ours. Registering is global to
// the driver, and every connection opened afterwards has it.
func init() {
	sqlite.MustRegisterDeterministicScalarFunction("stagehand_image_hash", 1,
		func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
			data, ok := args[0].([]byte)
			if !ok {
				return nil, fmt.Errorf("stagehand_image_hash takes a blob, not %T", args[0])
			}
			return imageHash(data), nil
		})
}

// SeriesImageURLs implements store.Store.
func (s *Store) SeriesImageURLs(ctx context.Context, seriesID int64) (map[store.ImageKind]string, error) {
	rows, err := s.reader.QueryContext(ctx, `SELECT kind, url FROM series_images WHERE series_id = ?`, seriesID)
	if err != nil {
		return nil, fmt.Errorf("reading series %d's images: %w", seriesID, err)
	}
	defer rows.Close()
	urls := map[store.ImageKind]string{}
	for rows.Next() {
		var kind, url string
		if err := rows.Scan(&kind, &url); err != nil {
			return nil, fmt.Errorf("reading series %d's images: %w", seriesID, err)
		}
		urls[store.ImageKind(kind)] = url
	}
	return urls, rows.Err()
}

// SeriesWithImage implements store.Store.
func (s *Store) SeriesWithImage(ctx context.Context, kind store.ImageKind) (map[int64]string, error) {
	rows, err := s.reader.QueryContext(ctx, `SELECT series_id, hash FROM series_images WHERE kind = ?`, string(kind))
	if err != nil {
		return nil, fmt.Errorf("reading which series have a %s: %w", kind, err)
	}
	defer rows.Close()
	out := map[int64]string{}
	for rows.Next() {
		var id int64
		var hash string
		if err := rows.Scan(&id, &hash); err != nil {
			return nil, fmt.Errorf("reading which series have a %s: %w", kind, err)
		}
		out[id] = hash
	}
	return out, rows.Err()
}

// SeriesImage implements store.Store.
func (s *Store) SeriesImage(ctx context.Context, seriesID int64, kind store.ImageKind) (*store.SeriesImage, error) {
	img := &store.SeriesImage{Kind: kind}
	var fetched string
	err := s.reader.QueryRowContext(ctx, `SELECT url, data, hash, fetched_at FROM series_images
		WHERE series_id = ? AND kind = ?`, seriesID, string(kind)).Scan(&img.URL, &img.Data, &img.Hash, &fetched)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("series %d's %s: %w", seriesID, kind, store.ErrNotFound)
	}
	if err != nil {
		return nil, fmt.Errorf("reading series %d's %s: %w", seriesID, kind, err)
	}
	if img.FetchedAt, err = parseTime(fetched); err != nil {
		return nil, fmt.Errorf("series %d's %s: %w", seriesID, kind, err)
	}
	return img, nil
}

// SetSeriesImage implements store.Store.
func (s *Store) SetSeriesImage(ctx context.Context, seriesID int64, img store.SeriesImage) error {
	if img.URL == "" || len(img.Data) == 0 {
		return fmt.Errorf("series %d's %s: an image needs a URL and data", seriesID, img.Kind)
	}
	at := img.FetchedAt
	if at.IsZero() {
		at = time.Now()
	}
	_, err := s.writer.ExecContext(ctx, `INSERT INTO series_images (series_id, kind, url, data, hash, fetched_at)
		VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT (series_id, kind) DO UPDATE SET url = excluded.url, data = excluded.data,
			hash = excluded.hash, fetched_at = excluded.fetched_at`,
		seriesID, string(img.Kind), img.URL, img.Data, imageHash(img.Data), formatTime(at))
	if err != nil {
		return fmt.Errorf("storing series %d's %s: %w", seriesID, img.Kind, err)
	}
	return nil
}

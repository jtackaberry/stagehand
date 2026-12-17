package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"go.urandom.ca/stagehand/internal/log"
	"go.urandom.ca/stagehand/internal/store"
	"go.urandom.ca/stagehand/internal/tv"
)

// seriesColumns is what every series read selects, in the order scanSeries expects.
const seriesColumns = `id, preferred, ordering, resolutions, dynamic_range, path, flat, paused, upgrade, identifier,
	search_string, audio, warn_conflicts, name, overview, status, started, runtime, airtime,
	imdb_id, genres, original_language, poster_url, banner_url, alt_titles, orderings, conflict_ratio, conflict_acked, added_at, refreshed_at`

// AddSeries subscribes to a series and applies its first refresh in one transaction.
func (s *Store) AddSeries(ctx context.Context, sub tv.Subscription, r tv.SeriesRefresh) (int64, error) {
	var id int64
	if err := checkRange(sub); err != nil {
		return 0, err
	}
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		if err := checkPreferred(sub.Preferred, r); err != nil {
			return err
		}
		// Provider ids before the path: re-adding a series collides on both, and "already
		// subscribed" is the answer that explains it.
		for _, src := range r.Sources {
			if err := checkClaimed(ctx, tx, src, 0); err != nil {
				return err
			}
		}
		if err := checkPath(ctx, tx, sub.Path, 0); err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, `
			INSERT INTO series (preferred, ordering, resolutions, dynamic_range, path, flat, paused, upgrade,
				identifier, search_string, audio, warn_conflicts, name, added_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, '', ?)`,
			sub.Preferred, nullString(sub.Ordering), listJSON(sub.Resolutions), listJSON(sub.DynamicRange), sub.Path, sub.Flat, sub.Paused,
			sub.Upgrade, string(sub.Identifier), nullString(sub.SearchString), audioJSON(sub.Audio),
			sub.WarnConflicts, formatTime(time.Now()))
		if err != nil {
			return fmt.Errorf("inserting series: %w", err)
		}
		if id, err = res.LastInsertId(); err != nil {
			return fmt.Errorf("inserting series: %w", err)
		}
		_, err = applyRefresh(ctx, tx, id, sub.Preferred, r)
		return err
	})
	if err != nil {
		return 0, err
	}
	log.Debug("series added", "id", id, "preferred", sub.Preferred, "path", sub.Path)
	return id, nil
}

// ApplyRefresh writes a refresh atomically, reading the preferred provider and the ordering
// inside the transaction so a concurrent switch of either can't be raced, whichever process
// made it.
func (s *Store) ApplyRefresh(ctx context.Context, seriesID int64, r tv.SeriesRefresh) (tv.EpisodePlan, error) {
	var plan tv.EpisodePlan
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		var preferred, ordering string
		err := tx.QueryRowContext(ctx, `SELECT preferred, coalesce(ordering, '') FROM series WHERE id = ?`,
			seriesID).Scan(&preferred, &ordering)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("series %d: %w", seriesID, store.ErrNotFound)
		}
		if err != nil {
			return fmt.Errorf("reading series %d: %w", seriesID, err)
		}
		if err := checkPreferred(preferred, r); err != nil {
			return err
		}
		if r.Ordering != ordering {
			return fmt.Errorf("%w: fetched in %q, series uses %q", store.ErrOrderingChanged, r.Ordering, ordering)
		}
		plan, err = applyRefresh(ctx, tx, seriesID, preferred, r)
		return err
	})
	if err != nil {
		return tv.EpisodePlan{}, err
	}
	return plan, nil
}

// SwitchPreferred makes r.Preferred the series' preferred provider and applies r, which must
// have been built around it, in one transaction. The ordering is cleared with it: it names one
// of the old provider's numbering schemes, which means nothing to the new one. So are the
// stored orderings, which are the old provider's list, and the refresh then stores the new
// one's.
//
// Doing both at once matters because the preferred provider decides numbering. Switched
// without the refresh, the stored episodes would sit under the old numbering until the next
// refresh renumbered them, and anything matching releases in between would match wrongly.
//
// from is the preferred provider the caller saw when it decided to switch. If it's changed
// since, another switch got there first, and this one is refused with ErrPreferredChanged
// rather than silently overriding it.
func (s *Store) SwitchPreferred(ctx context.Context, seriesID int64, from string, r tv.SeriesRefresh) (tv.EpisodePlan, error) {
	var plan tv.EpisodePlan
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		var current string
		err := tx.QueryRowContext(ctx, `SELECT preferred FROM series WHERE id = ?`, seriesID).Scan(&current)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("series %d: %w", seriesID, store.ErrNotFound)
		}
		if err != nil {
			return fmt.Errorf("reading series %d: %w", seriesID, err)
		}
		if current != from {
			return fmt.Errorf("%w: expected %s, series prefers %s", store.ErrPreferredChanged, from, current)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE series SET preferred = ?, ordering = NULL, orderings = NULL WHERE id = ?`, r.Preferred, seriesID); err != nil {
			return fmt.Errorf("switching series %d to %s: %w", seriesID, r.Preferred, err)
		}
		if err := checkPreferred(r.Preferred, r); err != nil {
			return err
		}
		plan, err = applyRefresh(ctx, tx, seriesID, r.Preferred, r)
		return err
	})
	if err != nil {
		return tv.EpisodePlan{}, err
	}
	log.Debug("preferred provider switched", "series", seriesID, "preferred", r.Preferred)
	return plan, nil
}

func checkPreferred(preferred string, r tv.SeriesRefresh) error {
	if r.Preferred != preferred {
		return fmt.Errorf("%w: built for %q, series prefers %s", store.ErrPreferredChanged, r.Preferred, preferred)
	}
	if !slices.ContainsFunc(r.Sources, func(src tv.SeriesSource) bool { return src.Provider == preferred }) {
		return fmt.Errorf("%w: %s", store.ErrPreferredMissing, preferred)
	}
	return nil
}

// applyRefresh is the body shared by AddSeries and ApplyRefresh. Every write is scoped to the
// providers in the refresh: one that's absent may simply have failed this time, and that
// doesn't mean we've stopped knowing its id or what it said about each episode.
func applyRefresh(ctx context.Context, tx *sql.Tx, seriesID int64, preferred string, r tv.SeriesRefresh) (tv.EpisodePlan, error) {
	order := make([]string, len(r.Sources))
	for i, src := range r.Sources {
		order[i] = src.Provider
	}

	if err := writeSeriesProviders(ctx, tx, seriesID, r.Sources); err != nil {
		return tv.EpisodePlan{}, err
	}

	info := tv.MergeSeriesInfo(r.Sources, preferred, order)
	genres, err := json.Marshal(info.Genres)
	if err != nil {
		return tv.EpisodePlan{}, err
	}
	alt, err := json.Marshal(info.AltTitles)
	if err != nil {
		return tv.EpisodePlan{}, err
	}
	orderings, err := orderingsJSON(info.Orderings)
	if err != nil {
		return tv.EpisodePlan{}, err
	}
	// Path is deliberately absent. It was fixed when the series was added, and a provider
	// renaming the series must not relocate it.
	_, err = tx.ExecContext(ctx, `
		UPDATE series SET name = ?, overview = ?, status = ?, started = ?, runtime = ?, airtime = ?,
			imdb_id = ?, genres = ?, original_language = ?, poster_url = ?, banner_url = ?, alt_titles = ?,
			orderings = COALESCE(?, orderings), refreshed_at = ?
		WHERE id = ?`,
		info.Name, nullString(info.Overview), int(info.Status), nullString(info.Started), nullInt(info.Runtime),
		nullString(info.Airtime), nullString(info.IMDBID), string(genres), nullString(info.OriginalLanguage),
		nullString(info.Poster),
		nullString(info.Banner), string(alt), orderings, formatTime(time.Now()), seriesID)
	if err != nil {
		return tv.EpisodePlan{}, fmt.Errorf("updating series %d: %w", seriesID, err)
	}

	if r.Verdict != nil {
		// The acknowledgement is the user's, so it's only withdrawn when the verdict says to.
		_, err := tx.ExecContext(ctx, `
			UPDATE series SET conflict_ratio = ?, conflict_acked = CASE WHEN ? THEN 0 ELSE conflict_acked END
			WHERE id = ?`, r.Verdict.Ratio, r.Verdict.ClearAck, seriesID)
		if err != nil {
			return tv.EpisodePlan{}, fmt.Errorf("updating conflict ratio of series %d: %w", seriesID, err)
		}
	}

	existing, err := loadExisting(ctx, tx, seriesID)
	if err != nil {
		return tv.EpisodePlan{}, err
	}
	plan := tv.PlanEpisodeMerge(existing, r.Episodes, preferred, order)
	if err := applyPlan(ctx, tx, seriesID, plan, order, r.Verdict != nil); err != nil {
		return tv.EpisodePlan{}, err
	}
	return plan, nil
}

// writeSeriesProviders records each provider's id for the series and replaces the
// cross-references it published.
//
// The provider id is checked rather than left to the unique constraint, so the error can name
// the series that owns it. And an id that differs from the one already recorded for the same
// provider is refused, because the recorded one is the identity of record: refreshes only add
// to it.
func writeSeriesProviders(ctx context.Context, tx *sql.Tx, seriesID int64, sources []tv.SeriesSource) error {
	for _, src := range sources {
		if err := checkClaimed(ctx, tx, src, seriesID); err != nil {
			return err
		}

		var current string
		err := tx.QueryRowContext(ctx, `SELECT provider_id FROM series_providers WHERE series_id = ? AND provider = ?`,
			seriesID, src.Provider).Scan(&current)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			if _, err := tx.ExecContext(ctx, `INSERT INTO series_providers (series_id, provider, provider_id) VALUES (?, ?, ?)`,
				seriesID, src.Provider, src.ID); err != nil {
				return fmt.Errorf("recording %s:%s: %w", src.Provider, src.ID, err)
			}
		case err != nil:
			return fmt.Errorf("reading %s id for series %d: %w", src.Provider, seriesID, err)
		case current != src.ID:
			return fmt.Errorf("%w: series %d is %s:%s, not %s", store.ErrProviderRepointed, seriesID, src.Provider, current, src.ID)
		}

		if _, err := tx.ExecContext(ctx, `DELETE FROM series_refs WHERE series_id = ? AND provider = ?`, seriesID, src.Provider); err != nil {
			return fmt.Errorf("clearing %s refs: %w", src.Provider, err)
		}
		for kind, value := range src.Refs {
			if value == "" {
				continue
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO series_refs (series_id, provider, kind, value) VALUES (?, ?, ?, ?)`,
				seriesID, src.Provider, string(kind), value); err != nil {
				return fmt.Errorf("recording %s ref %s: %w", src.Provider, kind, err)
			}
		}
	}
	return nil
}

// checkPath fails if a series other than seriesID uses path. The unique index would catch it
// too, but couldn't say which series.
func checkPath(ctx context.Context, tx *sql.Tx, path string, seriesID int64) error {
	var id int64
	var name string
	err := tx.QueryRowContext(ctx, `SELECT id, name FROM series WHERE path = ? COLLATE NOCASE AND id != ?`,
		path, seriesID).Scan(&id, &name)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return nil
	case err != nil:
		return fmt.Errorf("checking path %s: %w", path, err)
	}
	return &store.PathInUseError{Path: path, SeriesID: id, SeriesName: name}
}

// checkClaimed fails if a series other than seriesID already has src's provider id.
func checkClaimed(ctx context.Context, tx *sql.Tx, src tv.SeriesSource, seriesID int64) error {
	var ownerID int64
	var ownerName string
	err := tx.QueryRowContext(ctx, `
		SELECT s.id, s.name FROM series_providers p JOIN series s ON s.id = p.series_id
		WHERE p.provider = ? AND p.provider_id = ? AND p.series_id != ?`,
		src.Provider, src.ID, seriesID).Scan(&ownerID, &ownerName)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return nil
	case err != nil:
		return fmt.Errorf("checking %s:%s: %w", src.Provider, src.ID, err)
	}
	return &store.ProviderIDClaimedError{Provider: src.Provider, ProviderID: src.ID, SeriesID: ownerID, SeriesName: ownerName}
}

// SeriesRefs implements store.Store.
func (s *Store) SeriesRefs(ctx context.Context) (map[int64][]store.SeriesRef, error) {
	rows, err := s.reader.QueryContext(ctx,
		`SELECT series_id, provider, kind, value FROM series_refs ORDER BY series_id, provider, kind`)
	if err != nil {
		return nil, fmt.Errorf("reading series references: %w", err)
	}
	defer rows.Close()
	out := map[int64][]store.SeriesRef{}
	for rows.Next() {
		var id int64
		var r store.SeriesRef
		var kind string
		if err := rows.Scan(&id, &r.Provider, &kind, &r.Value); err != nil {
			return nil, fmt.Errorf("reading series references: %w", err)
		}
		r.Kind = tv.RefKind(kind)
		out[id] = append(out[id], r)
	}
	return out, rows.Err()
}

// UpdateSubscription replaces a series' subscription settings.
func (s *Store) UpdateSubscription(ctx context.Context, seriesID int64, sub tv.Subscription) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		if err := checkPath(ctx, tx, sub.Path, seriesID); err != nil {
			return err
		}
		return updateSubscription(ctx, tx, seriesID, sub)
	})
}

func updateSubscription(ctx context.Context, tx *sql.Tx, seriesID int64, sub tv.Subscription) error {
	if err := checkRange(sub); err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx, `
		UPDATE series SET preferred = ?, ordering = ?, resolutions = ?, dynamic_range = ?, path = ?, flat = ?,
			paused = ?, upgrade = ?, identifier = ?, search_string = ?, audio = ?, warn_conflicts = ?
		WHERE id = ?`,
		sub.Preferred, nullString(sub.Ordering), listJSON(sub.Resolutions), listJSON(sub.DynamicRange), sub.Path, sub.Flat, sub.Paused,
		sub.Upgrade, string(sub.Identifier), nullString(sub.SearchString), audioJSON(sub.Audio),
		sub.WarnConflicts, seriesID)
	if err != nil {
		return fmt.Errorf("updating series %d: %w", seriesID, err)
	}
	return requireRow(res, "series", seriesID)
}

// AckConflicts sets or withdraws the user's acknowledgement of a series' conflicts.
func (s *Store) AckConflicts(ctx context.Context, seriesID int64, acked bool) error {
	res, err := s.writer.ExecContext(ctx, `UPDATE series SET conflict_acked = ? WHERE id = ?`, acked, seriesID)
	if err != nil {
		return fmt.Errorf("acknowledging conflicts of series %d: %w", seriesID, err)
	}
	return requireRow(res, "series", seriesID)
}

// RemoveSeries deletes a series. Everything hanging off it goes by cascade.
func (s *Store) RemoveSeries(ctx context.Context, seriesID int64) ([]string, error) {
	var temps []string
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		// Read in the same transaction as the delete, so a claim made just before can't be
		// missed, and none can be made after.
		rows, err := tx.QueryContext(ctx, `SELECT DISTINCT c.temp_path FROM episode_candidates c
			JOIN episodes e ON e.id = c.episode_id
			WHERE e.series_id = ? AND c.temp_path IS NOT NULL ORDER BY c.temp_path`, seriesID)
		if err != nil {
			return fmt.Errorf("reading series %d's partial downloads: %w", seriesID, err)
		}
		for rows.Next() {
			var p string
			if err := rows.Scan(&p); err != nil {
				rows.Close()
				return fmt.Errorf("reading series %d's partial downloads: %w", seriesID, err)
			}
			temps = append(temps, p)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return fmt.Errorf("reading series %d's partial downloads: %w", seriesID, err)
		}
		res, err := tx.ExecContext(ctx, `DELETE FROM series WHERE id = ?`, seriesID)
		if err != nil {
			return fmt.Errorf("removing series %d: %w", seriesID, err)
		}
		return requireRow(res, "series", seriesID)
	})
	if err != nil {
		return nil, err
	}
	return temps, nil
}

// Series returns one series.
func (s *Store) Series(ctx context.Context, seriesID int64) (*tv.Series, error) {
	list, err := s.querySeries(ctx, `WHERE id = ?`, seriesID)
	if err != nil {
		return nil, err
	}
	if len(list) == 0 {
		return nil, fmt.Errorf("series %d: %w", seriesID, store.ErrNotFound)
	}
	return list[0], nil
}

// SeriesByProviderID finds the series a provider id belongs to.
func (s *Store) SeriesByProviderID(ctx context.Context, provider, providerID string) (*tv.Series, error) {
	list, err := s.querySeries(ctx,
		`WHERE id = (SELECT series_id FROM series_providers WHERE provider = ? AND provider_id = ?)`, provider, providerID)
	if err != nil {
		return nil, err
	}
	if len(list) == 0 {
		return nil, fmt.Errorf("series %s:%s: %w", provider, providerID, store.ErrNotFound)
	}
	return list[0], nil
}

// ListSeries returns every series, by name.
func (s *Store) ListSeries(ctx context.Context) ([]*tv.Series, error) {
	return s.querySeries(ctx, `ORDER BY name COLLATE NOCASE, id`)
}

// SeriesEpisodeCounts implements store.Store.
func (s *Store) SeriesEpisodeCounts(ctx context.Context) (map[int64]store.EpisodeCounts, error) {
	rows, err := s.reader.QueryContext(ctx, `SELECT series_id,
			COALESCE(SUM(status = ?), 0), COALESCE(SUM(status IN (?, ?)), 0)
		FROM episodes GROUP BY series_id`, int(tv.StatusHave), int(tv.StatusNeed), int(tv.StatusNeedForced))
	if err != nil {
		return nil, fmt.Errorf("counting episodes: %w", err)
	}
	defer rows.Close()
	out := map[int64]store.EpisodeCounts{}
	for rows.Next() {
		var id int64
		var c store.EpisodeCounts
		if err := rows.Scan(&id, &c.Have, &c.Wanted); err != nil {
			return nil, fmt.Errorf("counting episodes: %w", err)
		}
		out[id] = c
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("counting episodes: %w", err)
	}
	return out, nil
}

// querySeries reads series rows and their provider ids. Two queries rather than a join,
// because a join would repeat every series column once per provider.
func (s *Store) querySeries(ctx context.Context, where string, args ...any) ([]*tv.Series, error) {
	rows, err := s.reader.QueryContext(ctx, `SELECT `+seriesColumns+` FROM series `+where, args...)
	if err != nil {
		return nil, fmt.Errorf("reading series: %w", err)
	}
	defer rows.Close()

	var list []*tv.Series
	byID := map[int64]*tv.Series{}
	for rows.Next() {
		sr, err := scanSeries(rows)
		if err != nil {
			return nil, err
		}
		list = append(list, sr)
		byID[sr.ID] = sr
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("reading series: %w", err)
	}
	if len(list) == 0 {
		return nil, nil
	}

	ids := make([]any, 0, len(list))
	for _, sr := range list {
		ids = append(ids, sr.ID)
	}
	prows, err := s.reader.QueryContext(ctx, `SELECT series_id, provider, provider_id FROM series_providers
		WHERE series_id IN (`+strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",")+`)`, ids...)
	if err != nil {
		return nil, fmt.Errorf("reading series providers: %w", err)
	}
	defer prows.Close()
	for prows.Next() {
		var id int64
		var provider, providerID string
		if err := prows.Scan(&id, &provider, &providerID); err != nil {
			return nil, fmt.Errorf("reading series providers: %w", err)
		}
		if sr := byID[id]; sr != nil {
			sr.Providers[provider] = providerID
		}
	}
	return list, prows.Err()
}

func scanSeries(rows *sql.Rows) (*tv.Series, error) {
	var (
		sr                                              tv.Series
		ordering, search, audio, overview, started      sql.NullString
		airtime, imdb, genres, original, poster, banner sql.NullString
		alt, orderings                                  sql.NullString
		refreshed                                       sql.NullString
		resolutions, dynamic, identifier, added         string
		runtime                                         sql.NullInt64
		status                                          int
	)
	err := rows.Scan(&sr.ID, &sr.Preferred, &ordering, &resolutions, &dynamic, &sr.Path, &sr.Flat, &sr.Paused, &sr.Upgrade,
		&identifier, &search, &audio, &sr.WarnConflicts, &sr.Name, &overview, &status, &started, &runtime,
		&airtime, &imdb, &genres, &original, &poster, &banner, &alt, &orderings, &sr.ConflictRatio, &sr.ConflictAcked, &added, &refreshed)
	if err != nil {
		return nil, fmt.Errorf("reading series: %w", err)
	}
	sr.Ordering, sr.SearchString, sr.OriginalLanguage = ordering.String, search.String, original.String
	sr.Identifier = tv.Identifier(identifier)
	sr.Overview, sr.Started, sr.Airtime, sr.IMDBID = overview.String, started.String, airtime.String, imdb.String
	sr.Poster, sr.Banner = poster.String, banner.String
	sr.Status, sr.Runtime = tv.SeriesStatus(status), int(runtime.Int64)
	if genres.Valid && genres.String != "" {
		if err := json.Unmarshal([]byte(genres.String), &sr.Genres); err != nil {
			return nil, fmt.Errorf("series %d: genres: %w", sr.ID, err)
		}
	}
	if alt.Valid && alt.String != "" {
		if err := unmarshalAltTitles(alt.String, &sr.AltTitles); err != nil {
			return nil, fmt.Errorf("series %d: alt_titles: %w", sr.ID, err)
		}
	}
	if orderings.Valid && orderings.String != "" {
		if err := json.Unmarshal([]byte(orderings.String), &sr.Orderings); err != nil {
			return nil, fmt.Errorf("series %d: orderings: %w", sr.ID, err)
		}
	}
	if err := json.Unmarshal([]byte(resolutions), &sr.Resolutions); err != nil {
		return nil, fmt.Errorf("series %d: resolutions: %w", sr.ID, err)
	}
	if err := json.Unmarshal([]byte(dynamic), &sr.DynamicRange); err != nil {
		return nil, fmt.Errorf("series %d: dynamic_range: %w", sr.ID, err)
	}
	if audio.Valid && audio.String != "" {
		if err := json.Unmarshal([]byte(audio.String), &sr.Audio); err != nil {
			return nil, fmt.Errorf("series %d: audio: %w", sr.ID, err)
		}
	}
	if sr.AddedAt, err = parseTime(added); err != nil {
		return nil, fmt.Errorf("series %d: added_at: %w", sr.ID, err)
	}
	if refreshed.Valid {
		t, err := parseTime(refreshed.String)
		if err != nil {
			return nil, fmt.Errorf("series %d: refreshed_at: %w", sr.ID, err)
		}
		sr.RefreshedAt = &t
	}
	sr.Providers = map[string]string{}
	return &sr, nil
}

// inTx runs fn in a write transaction, committing if it returns nil.
func (s *Store) inTx(ctx context.Context, fn func(*sql.Tx) error) error {
	tx, err := s.writer.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("beginning transaction: %w", err)
	}
	// Deferred rather than called on the error path, so a panic in fn still releases the
	// transaction. It holds the only writer connection, and leaking it would block every write
	// after it. Rolling back after a commit does nothing.
	defer tx.Rollback()
	if err := fn(tx); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("committing: %w", err)
	}
	return nil
}

func requireRow(res sql.Result, what string, id int64) error {
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return fmt.Errorf("%s %d: %w", what, id, store.ErrNotFound)
	}
	return nil
}

// Timestamps are stored as RFC 3339 in UTC, so they sort as text and read well in the sqlite3
// shell.
func formatTime(t time.Time) string { return t.UTC().Format(time.RFC3339) }

func parseTime(s string) (time.Time, error) { return time.Parse(time.RFC3339, s) }

// nullString stores an empty string as NULL, which is what the schema uses for unknown.
func nullString(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// nullInt stores zero as NULL, for columns where zero means the provider didn't say.
func nullInt(n int) any {
	if n == 0 {
		return nil
	}
	return n
}

// audioJSON encodes an audio preference for storage, NULL when there's none.
func audioJSON(prefs []string) any {
	if len(prefs) == 0 {
		return nil
	}
	b, _ := json.Marshal(prefs) // A []string can't fail to marshal.
	return string(b)
}

// checkRange refuses a subscription whose resolutions or dynamic range isn't a valid list.
// Callers validate what they're given, but an empty list stored would make a series that
// accepts nothing, which is worth an error here rather than a mystery later.
func checkRange(sub tv.Subscription) error {
	if err := sub.Resolutions.Validate(); err != nil {
		return fmt.Errorf("resolutions: %w", err)
	}
	if err := sub.DynamicRange.Validate(); err != nil {
		return fmt.Errorf("dynamic range: %w", err)
	}
	return nil
}

// listJSON encodes an ordered list of names for storage. The callers have validated it, so
// it's never empty.
func listJSON[T ~string](list []T) string {
	b, _ := json.Marshal(list) // A list of strings can't fail to marshal.
	return string(b)
}

// orderingsJSON is a refresh's orderings as the column stores them, or nil, which leaves the
// column as it is: a provider that didn't say (a cached copy from before they were kept, or
// one that failed to) mustn't make the series forget the list it had.
func orderingsJSON(list []tv.Ordering) (any, error) {
	if len(list) == 0 {
		return nil, nil
	}
	b, err := json.Marshal(list)
	if err != nil {
		return nil, err
	}
	return string(b), nil
}

// unmarshalAltTitles reads the alt_titles column. A series refreshed before titles carried
// their language has a plain list of names, which reads as titles of no known language until
// its next refresh replaces it.
func unmarshalAltTitles(s string, out *[]tv.AltTitle) error {
	if err := json.Unmarshal([]byte(s), out); err == nil {
		return nil
	}
	var names []string
	if err := json.Unmarshal([]byte(s), &names); err != nil {
		return err
	}
	*out = nil
	for _, n := range names {
		*out = append(*out, tv.AltTitle{Name: n})
	}
	return nil
}

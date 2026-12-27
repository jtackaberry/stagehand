package sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"go.urandom.ca/stagehand/internal/store"
	"go.urandom.ca/stagehand/internal/tv"
)

// episodeColumns is what every episode read selects, in the order scanEpisode expects.
const episodeColumns = `id, series_id, season, episode, absolute_number, name, overview, airdate,
	airstamp, status, filename, conflicted, orphaned, file_size, file_width, file_height, file_codec,
	file_score, retrieval_error, retrieval_error_at`

// loadExisting reads a series' episodes as the merge planner needs them.
func loadExisting(ctx context.Context, tx *sql.Tx, seriesID int64) ([]tv.ExistingEpisode, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT e.id, e.season, e.episode, e.status, e.filename, e.orphaned,
			EXISTS (SELECT 1 FROM episode_candidates c WHERE c.episode_id = e.id AND (c.disposition != 'pending' OR c.pinned = 1))
		FROM episodes e WHERE e.series_id = ? ORDER BY e.id`, seriesID)
	if err != nil {
		return nil, fmt.Errorf("reading episodes of series %d: %w", seriesID, err)
	}
	defer rows.Close()

	var existing []tv.ExistingEpisode
	index := map[int64]int{}
	for rows.Next() {
		var e tv.ExistingEpisode
		var filename sql.NullString
		var status int
		if err := rows.Scan(&e.ID, &e.Season, &e.Episode.Episode, &status, &filename, &e.Orphaned, &e.HasCandidateState); err != nil {
			return nil, fmt.Errorf("reading episodes of series %d: %w", seriesID, err)
		}
		e.SeriesID, e.Status, e.Filename = seriesID, tv.Status(status), filename.String
		e.Providers = map[string]string{}
		index[e.ID] = len(existing)
		existing = append(existing, e)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("reading episodes of series %d: %w", seriesID, err)
	}

	prows, err := tx.QueryContext(ctx, `
		SELECT p.episode_id, p.provider, p.provider_id FROM episode_providers p
		JOIN episodes e ON e.id = p.episode_id WHERE e.series_id = ?`, seriesID)
	if err != nil {
		return nil, fmt.Errorf("reading episode providers of series %d: %w", seriesID, err)
	}
	defer prows.Close()
	for prows.Next() {
		var id int64
		var provider, providerID string
		if err := prows.Scan(&id, &provider, &providerID); err != nil {
			return nil, fmt.Errorf("reading episode providers of series %d: %w", seriesID, err)
		}
		existing[index[id]].Providers[provider] = providerID
	}
	if err := prows.Err(); err != nil {
		return nil, fmt.Errorf("reading episode providers of series %d: %w", seriesID, err)
	}
	return existing, nil
}

// applyPlan writes a merge plan. The order is forced by the unique index on live slots:
//
//  1. Orphans and deletions first, which takes them out of the slot namespace.
//  2. Updates whose slot is unchanged.
//  3. Updates that move, parked in a slot that can't collide, then put in their final slot.
//     There are no deferred constraints in SQLite, so two episodes swapping slots would
//     otherwise fail on the first statement. A row coming back from orphanhood counts as
//     moving even at the same code, because clearing its flag could collide with a live row
//     that hasn't moved out yet.
//  4. Inserts last, once every slot they might need has been vacated.
func applyPlan(ctx context.Context, tx *sql.Tx, seriesID int64, plan tv.EpisodePlan, participating []string, verdict bool) error {
	for _, id := range plan.Orphan {
		if _, err := tx.ExecContext(ctx, `UPDATE episodes SET orphaned = 1 WHERE id = ?`, id); err != nil {
			return fmt.Errorf("orphaning episode %d: %w", id, err)
		}
	}
	for _, id := range plan.Delete {
		if _, err := tx.ExecContext(ctx, `DELETE FROM episodes WHERE id = ?`, id); err != nil {
			return fmt.Errorf("deleting episode %d: %w", id, err)
		}
	}

	var moving []tv.EpisodeUpdate
	for _, u := range plan.Update {
		if u.Renumbered() || u.WasOrphaned {
			moving = append(moving, u)
			continue
		}
		if err := updateEpisode(ctx, tx, u, verdict); err != nil {
			return err
		}
	}
	for _, u := range moving {
		// Negative seasons never occur in real data, and the row id makes each parked slot
		// unique.
		if _, err := tx.ExecContext(ctx, `UPDATE episodes SET season = -1000 - id, orphaned = 0 WHERE id = ?`, u.ID); err != nil {
			return fmt.Errorf("parking episode %d: %w", u.ID, err)
		}
	}
	for _, u := range moving {
		if err := updateEpisode(ctx, tx, u, verdict); err != nil {
			return err
		}
	}

	if verdict {
		// The verdict replaces the whole disagreement, so claims go for every episode in the
		// series, including ones this refresh orphaned.
		_, err := tx.ExecContext(ctx, `
			DELETE FROM episode_conflicts WHERE episode_id IN (SELECT id FROM episodes WHERE series_id = ?)`, seriesID)
		if err != nil {
			return fmt.Errorf("clearing conflicts of series %d: %w", seriesID, err)
		}
		for _, u := range plan.Update {
			if err := writeClaims(ctx, tx, u.ID, u.Claims); err != nil {
				return err
			}
		}
		// No provider lists an orphan, so no provider disagrees about it either.
		for _, id := range plan.Orphan {
			if _, err := tx.ExecContext(ctx, `UPDATE episodes SET conflicted = 0 WHERE id = ?`, id); err != nil {
				return fmt.Errorf("clearing conflict of orphan %d: %w", id, err)
			}
		}
	}

	written := map[[2]string]int64{}
	for _, u := range plan.Update {
		if err := writeEpisodeProviders(ctx, tx, u.ID, u.Members, participating, written); err != nil {
			return err
		}
	}
	for _, in := range plan.Insert {
		e := in.Episode
		res, err := tx.ExecContext(ctx, `
			INSERT INTO episodes (series_id, season, episode, absolute_number, name, overview, airdate, airstamp, status,
				conflicted)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			seriesID, e.Season, e.Episode, nullInt(e.AbsoluteNumber), nullString(e.Name), nullString(e.Overview),
			nullString(e.Airdate), airstamp(e.AirsAt), int(e.Status), verdict && e.Conflicted)
		if err != nil {
			return fmt.Errorf("inserting episode %s: %w", e.Code(), err)
		}
		id, err := res.LastInsertId()
		if err != nil {
			return fmt.Errorf("inserting episode %s: %w", e.Code(), err)
		}
		if err := writeEpisodeProviders(ctx, tx, id, in.Members, participating, written); err != nil {
			return err
		}
		if verdict {
			if err := writeClaims(ctx, tx, id, in.Claims); err != nil {
				return err
			}
		}
	}

	// A row that lost its episode to another in a convergence still carries the provider ids
	// that now belong to the survivor. Left in place, the next refresh would find both rows by
	// id and converge them again, and a later change in their ranking could hand the episode
	// back to the loser. Clearing every other row in the series, not just this refresh's
	// orphans, also covers a loser that was already orphaned.
	for ref, owner := range written {
		_, err := tx.ExecContext(ctx, `
			DELETE FROM episode_providers
			WHERE provider = ? AND provider_id = ? AND episode_id != ?
				AND episode_id IN (SELECT id FROM episodes WHERE series_id = ?)`,
			ref[0], ref[1], owner, seriesID)
		if err != nil {
			return fmt.Errorf("clearing stale %s:%s from series %d: %w", ref[0], ref[1], seriesID, err)
		}
	}
	return nil
}

// updateEpisode writes an update's content. The conflicted flag is written only with a verdict,
// since without one the refresh has no opinion on it.
func updateEpisode(ctx context.Context, tx *sql.Tx, u tv.EpisodeUpdate, verdict bool) error {
	e := u.Episode
	_, err := tx.ExecContext(ctx, `
		UPDATE episodes SET season = ?, episode = ?, absolute_number = ?, name = ?, overview = ?,
			airdate = ?, airstamp = ?, orphaned = 0, conflicted = CASE WHEN ? THEN ? ELSE conflicted END
		WHERE id = ?`,
		e.Season, e.Episode, nullInt(e.AbsoluteNumber), nullString(e.Name), nullString(e.Overview),
		nullString(e.Airdate), airstamp(e.AirsAt), verdict, e.Conflicted, u.ID)
	if err != nil {
		return fmt.Errorf("updating episode %d to %s: %w", u.ID, e.Code(), err)
	}
	return nil
}

// writeEpisodeProviders replaces what the participating providers said about an episode,
// leaving any other provider's record alone, and notes which episode each provider id went to.
func writeEpisodeProviders(ctx context.Context, tx *sql.Tx, episodeID int64, members []tv.ProviderEpisode,
	participating []string, written map[[2]string]int64) error {
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(participating)), ",")
	args := []any{episodeID}
	for _, p := range participating {
		args = append(args, p)
	}
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM episode_providers WHERE episode_id = ? AND provider IN (`+placeholders+`)`, args...); err != nil {
		return fmt.Errorf("clearing providers of episode %d: %w", episodeID, err)
	}
	for _, m := range members {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO episode_providers (episode_id, provider, provider_id, season, episode, absolute_number, name, airdate)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
			episodeID, m.Provider, m.ProviderID, m.Season, m.Episode, nullInt(m.AbsoluteNumber), nullString(m.Name),
			nullString(m.Airdate))
		if err != nil {
			return fmt.Errorf("recording %s:%s for episode %d: %w", m.Provider, m.ProviderID, episodeID, err)
		}
		written[[2]string{m.Provider, m.ProviderID}] = episodeID
	}
	return nil
}

func writeClaims(ctx context.Context, tx *sql.Tx, episodeID int64, claims []tv.ProviderEpisode) error {
	for _, c := range claims {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO episode_conflicts (episode_id, provider, provider_id, season, episode, name, airdate)
			VALUES (?, ?, ?, ?, ?, ?, ?)`,
			episodeID, c.Provider, c.ProviderID, c.Season, c.Episode, nullString(c.Name), nullString(c.Airdate))
		if err != nil {
			return fmt.Errorf("recording conflict claim %s:%s for episode %d: %w", c.Provider, c.ProviderID, episodeID, err)
		}
	}
	return nil
}

// EpisodeClaims returns what each provider claimed about the series' conflicted episodes, by
// episode id, each episode's claims in provider then code order.
func (s *Store) EpisodeClaims(ctx context.Context, seriesID int64) (map[int64][]tv.ProviderEpisode, error) {
	rows, err := s.reader.QueryContext(ctx, `
		SELECT c.episode_id, c.provider, c.provider_id, c.season, c.episode, c.name, c.airdate
		FROM episode_conflicts c JOIN episodes e ON e.id = c.episode_id
		WHERE e.series_id = ?
		ORDER BY c.episode_id, c.provider, c.season, c.episode, c.provider_id`, seriesID)
	if err != nil {
		return nil, fmt.Errorf("reading conflicts of series %d: %w", seriesID, err)
	}
	defer rows.Close()
	out := map[int64][]tv.ProviderEpisode{}
	for rows.Next() {
		var id int64
		var c tv.ProviderEpisode
		var name, airdate sql.NullString
		if err := rows.Scan(&id, &c.Provider, &c.ProviderID, &c.Season, &c.Episode, &name, &airdate); err != nil {
			return nil, err
		}
		c.Name, c.Airdate = name.String, airdate.String
		out[id] = append(out[id], c)
	}
	return out, rows.Err()
}

// Episode returns one episode.
func (s *Store) Episode(ctx context.Context, episodeID int64) (*tv.Episode, error) {
	list, err := s.queryEpisodes(ctx, `WHERE id = ?`, episodeID)
	if err != nil {
		return nil, err
	}
	if len(list) == 0 {
		return nil, fmt.Errorf("episode %d: %w", episodeID, store.ErrNotFound)
	}
	return list[0], nil
}

// ListEpisodes returns the episodes matching f, in series and slot order. An orphan sorts
// after the live episode sharing its code.
func (s *Store) ListEpisodes(ctx context.Context, f store.EpisodeFilter) ([]*tv.Episode, error) {
	var where []string
	var args []any
	if len(f.IDs) > 0 {
		// Bound one by one, which is fine for the few hundred a page asks about. SQLite's
		// limit on parameters is 32766.
		where = append(where, "id IN ("+placeholders(len(f.IDs))+")")
		for _, id := range f.IDs {
			args = append(args, id)
		}
	}
	if f.SeriesID != nil {
		where, args = append(where, "series_id = ?"), append(args, *f.SeriesID)
	}
	if f.Season != nil {
		where, args = append(where, "season = ?"), append(args, *f.Season)
	}
	if len(f.Statuses) > 0 {
		where = append(where, "status IN ("+strings.TrimSuffix(strings.Repeat("?,", len(f.Statuses)), ",")+")")
		for _, st := range f.Statuses {
			args = append(args, int(st))
		}
	}
	if f.HasAirdate {
		where = append(where, "airdate IS NOT NULL")
	}
	if f.AirdateFrom != "" {
		where, args = append(where, "airdate >= ?"), append(args, f.AirdateFrom)
	}
	if f.AirdateTo != "" {
		where, args = append(where, "airdate <= ?"), append(args, f.AirdateTo)
	}
	if f.Wanted {
		where, args = append(where, "status IN (?, ?)"), append(args, int(tv.StatusNeed), int(tv.StatusNeedForced))
	}
	if f.Conflicted {
		where = append(where, "conflicted = 1")
	}
	if f.Orphaned != nil {
		where, args = append(where, "orphaned = ?"), append(args, *f.Orphaned)
	}
	clause := ""
	if len(where) > 0 {
		clause = "WHERE " + strings.Join(where, " AND ")
	}
	return s.queryEpisodes(ctx, clause+" ORDER BY series_id, season, episode, orphaned, id", args...)
}

func (s *Store) queryEpisodes(ctx context.Context, clause string, args ...any) ([]*tv.Episode, error) {
	rows, err := s.reader.QueryContext(ctx, `SELECT `+episodeColumns+` FROM episodes `+clause, args...)
	if err != nil {
		return nil, fmt.Errorf("reading episodes: %w", err)
	}
	return scanEpisodes(rows)
}

// ListUnqueued implements store.Store.
func (s *Store) ListUnqueued(ctx context.Context, f store.UnqueuedFilter) ([]*tv.Episode, error) {
	// The NOT EXISTS is the queue's own condition turned around: the queue lists an episode
	// that's wanted, or has a pinned candidate, when it has an active or selectable candidate.
	// Without one, a pin queues nothing either.
	rows, err := s.reader.QueryContext(ctx, `
		SELECT `+prefixed("e.", episodeColumns)+`
		FROM episodes e JOIN series s ON s.id = e.series_id
		WHERE e.orphaned = 0 AND s.paused = 0
			AND (e.status = ?
				OR (e.status = ? AND e.airdate <= ?)
				OR (e.status = ? AND e.season != 0 AND e.airdate BETWEEN ? AND ?))
			AND NOT EXISTS (SELECT 1 FROM episode_candidates c WHERE c.episode_id = e.id
				AND (c.disposition = 'active' OR (`+selectableAs("c")+`)))
		ORDER BY e.airdate IS NULL, e.airdate, s.name COLLATE NOCASE, e.series_id, e.season, e.episode, e.id`,
		int(tv.StatusNeedForced), int(tv.StatusNeed), f.AiredBy, int(tv.StatusNone), f.UndecidedSince, f.AiredBy,
		f.MaxAttempts)
	if err != nil {
		return nil, fmt.Errorf("reading unqueued episodes: %w", err)
	}
	return scanEpisodes(rows)
}

// scanEpisodes reads rows of episodeColumns, closing them.
func scanEpisodes(rows *sql.Rows) ([]*tv.Episode, error) {
	defer rows.Close()
	var list []*tv.Episode
	for rows.Next() {
		var (
			e                                     tv.Episode
			absolute                              sql.NullInt64
			name, overview, airdate, stamp, fname sql.NullString
			status                                int
			size, width, height, score            sql.NullInt64
			codec, retrievalErr, retrievalErrAt   sql.NullString
		)
		if err := rows.Scan(&e.ID, &e.SeriesID, &e.Season, &e.Episode, &absolute, &name, &overview, &airdate,
			&stamp, &status, &fname, &e.Conflicted, &e.Orphaned, &size, &width, &height, &codec, &score,
			&retrievalErr, &retrievalErrAt); err != nil {
			return nil, fmt.Errorf("reading episodes: %w", err)
		}
		e.AbsoluteNumber, e.Status = int(absolute.Int64), tv.Status(status)
		e.Name, e.Overview, e.Airdate, e.Filename = name.String, overview.String, airdate.String, fname.String
		if size.Valid {
			e.File = &tv.FileInfo{Size: size.Int64, Width: int(width.Int64), Height: int(height.Int64),
				Codec: codec.String, Score: score.Int64}
		}
		e.RetrievalError = retrievalErr.String
		if retrievalErrAt.Valid {
			t, err := parseTime(retrievalErrAt.String)
			if err != nil {
				return nil, fmt.Errorf("episode %d: retrieval_error_at: %w", e.ID, err)
			}
			e.RetrievalErrorAt = t
		}
		if stamp.Valid {
			t, err := time.Parse(time.RFC3339, stamp.String)
			if err != nil {
				return nil, fmt.Errorf("episode %d: airstamp: %w", e.ID, err)
			}
			e.AirsAt = &t
		}
		list = append(list, &e)
	}
	return list, rows.Err()
}

// SetEpisodeStatus sets the status of several episodes, all or none.
//
// A changed status also clears the failure notification marker, so an episode wanted again
// after being given up on can be reported again if it fails again, and the retrieval error,
// which was about the episode as it was.
func (s *Store) SetEpisodeStatus(ctx context.Context, episodeIDs []int64, status tv.Status) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		for _, id := range episodeIDs {
			if err := setEpisodeStatus(ctx, tx, id, status); err != nil {
				return err
			}
		}
		return nil
	})
}

// ForgetFiles implements store.Store. The status change is SetEpisodeStatus's, so it unpins
// and clears the retrieval error the same way.
func (s *Store) ForgetFiles(ctx context.Context, episodeIDs []int64, status tv.Status) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		for _, id := range episodeIDs {
			if err := setEpisodeStatus(ctx, tx, id, status); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE episodes SET filename = NULL, file_size = NULL,
				file_width = NULL, file_height = NULL, file_codec = NULL, file_score = NULL
				WHERE id = ?`, id); err != nil {
				return fmt.Errorf("forgetting episode %d's file: %w", id, err)
			}
		}
		return nil
	})
}

// setEpisodeStatus sets one episode's status inside tx.
func setEpisodeStatus(ctx context.Context, tx *sql.Tx, id int64, status tv.Status) error {
	res, err := tx.ExecContext(ctx, `
		UPDATE episodes SET
			notified_failed_at = CASE WHEN status = ? THEN notified_failed_at END,
			retrieval_error = CASE WHEN status = ? THEN retrieval_error END,
			retrieval_error_at = CASE WHEN status = ? THEN retrieval_error_at END,
			status = ?
		WHERE id = ?`, int(status), int(status), int(status), int(status), id)
	if err != nil {
		return fmt.Errorf("setting status of episode %d: %w", id, err)
	}
	if err := requireRow(res, "episode", id); err != nil {
		return err
	}
	// Both say not to download the episode, and a chosen candidate left pinned would keep
	// queueing it.
	if status == tv.StatusIgnore || status == tv.StatusHave {
		if _, err := tx.ExecContext(ctx, `UPDATE episode_candidates SET pinned = 0
			WHERE episode_id = ? AND pinned = 1`, id); err != nil {
			return fmt.Errorf("unpinning episode %d's candidates: %w", id, err)
		}
	}
	return nil
}

// PromoteEpisodes sets episodes that are still undecided to StatusNeed, all in one transaction.
func (s *Store) PromoteEpisodes(ctx context.Context, episodeIDs []int64) (int, error) {
	n := 0
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		for _, id := range episodeIDs {
			// The retrieval error and failure notice belong to an earlier wanting, so they go,
			// as they do for any status change.
			res, err := tx.ExecContext(ctx, `
				UPDATE episodes SET status = ?, notified_failed_at = NULL, retrieval_error = NULL,
					retrieval_error_at = NULL
				WHERE id = ? AND status = ?`, int(tv.StatusNeed), id, int(tv.StatusNone))
			if err != nil {
				return fmt.Errorf("promoting episode %d: %w", id, err)
			}
			changed, err := res.RowsAffected()
			if err != nil {
				return err
			}
			n += int(changed)
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return n, nil
}

// DemoteEpisodes implements store.Store.
func (s *Store) DemoteEpisodes(ctx context.Context, episodeIDs []int64) (int, error) {
	n := 0
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		for _, id := range episodeIDs {
			// A pin or an active claim means someone already has a file in mind, whatever the
			// air date says.
			res, err := tx.ExecContext(ctx, `
				UPDATE episodes SET status = ?, notified_failed_at = NULL, retrieval_error = NULL,
					retrieval_error_at = NULL
				WHERE id = ? AND status = ? AND NOT EXISTS (SELECT 1 FROM episode_candidates c
					WHERE c.episode_id = episodes.id AND (c.pinned = 1 OR c.disposition = 'active'))`,
				int(tv.StatusNone), id, int(tv.StatusNeed))
			if err != nil {
				return fmt.Errorf("demoting episode %d: %w", id, err)
			}
			changed, err := res.RowsAffected()
			if err != nil {
				return err
			}
			n += int(changed)
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return n, nil
}

// airstamp keeps the provider's original offset, which is the information the column exists
// to carry.
func airstamp(t *time.Time) any {
	if t == nil {
		return nil
	}
	return t.Format(time.RFC3339)
}

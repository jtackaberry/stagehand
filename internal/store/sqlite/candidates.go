package sqlite

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	msqlite "modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"

	"go.urandom.ca/stagehand/internal/store"
	"go.urandom.ca/stagehand/internal/tv"
)

const candidateColumns = `id, episode_id, searcher, dedup_key, filename, size, posted_at, retriever, payload,
	score, score_detail, disqualified, possible, disposition, reason, attempts, pinned, temp_path, available,
	first_seen, last_seen, dest_path, claim_owner, heartbeat_at, retrieved_at, refused`

// selectionOrder is the order candidates are chosen in. The id breaks ties so the choice is
// the same every time.
var selectionOrder = `ORDER BY ` + selectionOrderAs("")

// selectionOrderAs is selectionOrder's sort keys over the candidate table aliased as alias, for
// a query that puts keys of its own first. Empty means no alias.
func selectionOrderAs(alias string) string {
	if alias != "" {
		alias += "."
	}
	return alias + `pinned DESC, ` + alias + `score DESC, ` + alias + `size DESC, ` + alias + `id`
}

// ReplaceCandidates implements store.Store.
func (s *Store) ReplaceCandidates(ctx context.Context, sets []store.CandidateSet) (store.CandidateStats, error) {
	var stats store.CandidateStats
	now := formatTime(time.Now())
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		stats = store.CandidateStats{}
		dropped, err := excessPossible(ctx, tx, sets)
		if err != nil {
			return err
		}
		for _, set := range sets {
			if err := replaceSet(ctx, tx, set, dropped, now, &stats); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return store.CandidateStats{}, err
	}
	return stats, nil
}

// candidateKey names a candidate of an episode by where it came from.
type candidateKey struct {
	episodeID          int64
	searcher, dedupKey string
}

// excessPossible picks the possible matches beyond each episode's store.MaxPossible, judging
// by fewest extra words and then score across the sets, and never one that's pinned. Score
// says nothing about whether the title is right, and a shorter detour from it is likelier to be
// the same show. Those are dropped from the sets, so
// they're treated as not returned: deleted if they have no history, otherwise kept as
// unavailable.
func excessPossible(ctx context.Context, tx *sql.Tx, sets []store.CandidateSet) (map[candidateKey]bool, error) {
	byEpisode := map[int64][]candidateKey{}
	scores := map[candidateKey]int64{}
	extra := map[candidateKey]int{}
	for _, set := range sets {
		for _, c := range set.Candidates {
			k := candidateKey{set.EpisodeID, set.Searcher, c.DedupKey}
			if !c.Possible || scores[k] != 0 {
				continue
			}
			scores[k], extra[k] = c.Score, c.ExtraWords
			byEpisode[set.EpisodeID] = append(byEpisode[set.EpisodeID], k)
		}
	}
	dropped := map[candidateKey]bool{}
	for id, keys := range byEpisode {
		if len(keys) <= store.MaxPossible {
			continue
		}
		pinned := map[candidateKey]bool{}
		rows, err := tx.QueryContext(ctx, `SELECT searcher, dedup_key FROM episode_candidates
			WHERE episode_id = ? AND pinned = 1`, id)
		if err != nil {
			return nil, fmt.Errorf("reading pinned candidates for episode %d: %w", id, err)
		}
		for rows.Next() {
			k := candidateKey{episodeID: id}
			if err := rows.Scan(&k.searcher, &k.dedupKey); err != nil {
				rows.Close()
				return nil, err
			}
			pinned[k] = true
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
		slices.SortStableFunc(keys, func(a, b candidateKey) int {
			return cmp.Or(cmp.Compare(extra[a], extra[b]), cmp.Compare(scores[b], scores[a]),
				strings.Compare(a.dedupKey, b.dedupKey))
		})
		kept := 0
		for _, k := range keys {
			switch {
			case pinned[k]:
			case kept < store.MaxPossible:
				kept++
			default:
				dropped[k] = true
			}
		}
	}
	return dropped, nil
}

func replaceSet(ctx context.Context, tx *sql.Tx, set store.CandidateSet, dropped map[candidateKey]bool, now string,
	stats *store.CandidateStats) error {
	// A set is a searcher's whole answer about the episode, so it's also when the episode was
	// last searched there.
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO episode_searches (episode_id, searcher, searched_at) VALUES (?, ?, ?)
		ON CONFLICT (episode_id, searcher) DO UPDATE SET searched_at = excluded.searched_at`,
		set.EpisodeID, set.Searcher, now); err != nil {
		return fmt.Errorf("recording search of episode %d: %w", set.EpisodeID, err)
	}
	known := make(map[string]bool)
	rows, err := tx.QueryContext(ctx, `SELECT dedup_key FROM episode_candidates WHERE episode_id = ? AND searcher = ?`,
		set.EpisodeID, set.Searcher)
	if err != nil {
		return fmt.Errorf("reading candidates for episode %d: %w", set.EpisodeID, err)
	}
	for rows.Next() {
		var key string
		if err := rows.Scan(&key); err != nil {
			rows.Close()
			return err
		}
		known[key] = true
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}

	seen := make(map[string]bool, len(set.Candidates))
	for _, c := range set.Candidates {
		if seen[c.DedupKey] || dropped[candidateKey{set.EpisodeID, set.Searcher, c.DedupKey}] {
			continue
		}
		seen[c.DedupKey] = true
		var posted any
		if !c.PostedAt.IsZero() {
			posted = formatTime(c.PostedAt)
		}
		payload := string(c.Payload)
		if payload == "" {
			payload = "{}"
		}
		// Reappearing makes a candidate available again. Disposition, reason, attempts and
		// pinning are history, and a new search result doesn't rewrite history.
		_, err := tx.ExecContext(ctx, `
			INSERT INTO episode_candidates (episode_id, searcher, dedup_key, filename, size, posted_at, retriever,
				payload, score, score_detail, disqualified, possible, refused, available, first_seen, last_seen)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 1, ?, ?)
			ON CONFLICT (episode_id, searcher, dedup_key) DO UPDATE SET
				filename = excluded.filename, size = excluded.size, posted_at = excluded.posted_at,
				retriever = excluded.retriever, payload = excluded.payload, score = excluded.score,
				score_detail = excluded.score_detail, disqualified = excluded.disqualified,
				possible = excluded.possible, refused = excluded.refused, available = 1,
				last_seen = excluded.last_seen`,
			set.EpisodeID, set.Searcher, c.DedupKey, c.Filename, c.Size, posted, c.Retriever, payload,
			c.Score, nullString(string(c.ScoreDetail)), c.Disqualified, c.Possible, nullString(c.Refused), now, now)
		if err != nil {
			return fmt.Errorf("saving candidate %q for episode %d: %w", c.Filename, set.EpisodeID, err)
		}
		if known[c.DedupKey] {
			stats.Updated++
		} else {
			stats.Inserted++
		}
	}

	var gone []any
	for key := range known {
		if !seen[key] {
			gone = append(gone, key)
		}
	}
	if len(gone) == 0 {
		return nil
	}
	in := "(" + strings.TrimSuffix(strings.Repeat("?,", len(gone)), ",") + ")"
	args := append([]any{set.EpisodeID, set.Searcher}, gone...)
	// Deleted first, so each vanished row is counted once: deleted if it has no history,
	// otherwise kept and marked unavailable. A pinned candidate is kept even though nothing
	// happened to it: the pin is the user's choice, and it should survive a search that
	// briefly misses the file.
	res, err := tx.ExecContext(ctx, `DELETE FROM episode_candidates
		WHERE episode_id = ? AND searcher = ? AND disposition = 'pending' AND pinned = 0 AND dedup_key IN `+in,
		args...)
	if err != nil {
		return fmt.Errorf("deleting vanished candidates for episode %d: %w", set.EpisodeID, err)
	}
	n, _ := res.RowsAffected()
	stats.Deleted += int(n)
	res, err = tx.ExecContext(ctx, `UPDATE episode_candidates SET available = 0
		WHERE episode_id = ? AND searcher = ? AND available = 1 AND dedup_key IN `+in, args...)
	if err != nil {
		return fmt.Errorf("marking vanished candidates for episode %d: %w", set.EpisodeID, err)
	}
	n, _ = res.RowsAffected()
	stats.Unavailable += int(n)
	return nil
}

// ListCandidates implements store.Store.
func (s *Store) ListCandidates(ctx context.Context, episodeID int64) ([]*tv.Candidate, error) {
	rows, err := s.reader.QueryContext(ctx,
		`SELECT `+candidateColumns+` FROM episode_candidates WHERE episode_id = ? `+selectionOrder, episodeID)
	if err != nil {
		return nil, fmt.Errorf("listing candidates for episode %d: %w", episodeID, err)
	}
	defer rows.Close()
	var out []*tv.Candidate
	for rows.Next() {
		c, err := scanCandidate(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// Candidate implements store.Store.
func (s *Store) Candidate(ctx context.Context, candidateID int64) (*tv.Candidate, error) {
	c, err := scanCandidate(s.reader.QueryRowContext(ctx,
		`SELECT `+candidateColumns+` FROM episode_candidates WHERE id = ?`, candidateID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("candidate %d: %w", candidateID, store.ErrNotFound)
	}
	return c, err
}

// SetCandidateDisposition implements store.Store.
func (s *Store) SetCandidateDisposition(ctx context.Context, candidateID int64, d tv.Disposition, reason string) error {
	if _, err := tv.ParseDisposition(string(d)); err != nil {
		return err
	}
	if d == tv.DispositionActive {
		return fmt.Errorf("candidate %d: only a claim makes a candidate active", candidateID)
	}
	return s.inTx(ctx, func(tx *sql.Tx) error {
		var current string
		err := tx.QueryRowContext(ctx, `SELECT disposition FROM episode_candidates WHERE id = ?`, candidateID).Scan(&current)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("candidate %d: %w", candidateID, store.ErrNotFound)
		}
		if err != nil {
			return fmt.Errorf("reading candidate %d: %w", candidateID, err)
		}
		// A retrieval owns an active candidate until it finishes. Moving it here would let
		// another claim start a second download of the same episode.
		if current == string(tv.DispositionActive) {
			return fmt.Errorf("candidate %d: %w", candidateID, store.ErrCandidateActive)
		}
		_, err = tx.ExecContext(ctx, `UPDATE episode_candidates SET disposition = ?, reason = ? WHERE id = ?`,
			d, nullString(reason), candidateID)
		if err != nil {
			return fmt.Errorf("setting candidate %d to %s: %w", candidateID, d, err)
		}
		return nil
	})
}

// PinCandidate implements store.Store.
func (s *Store) PinCandidate(ctx context.Context, candidateID int64, pinned bool) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		if pinned {
			// One pin per episode, or "regardless of score" would have to pick between pins.
			if _, err := tx.ExecContext(ctx, `UPDATE episode_candidates SET pinned = 0
				WHERE episode_id = (SELECT episode_id FROM episode_candidates WHERE id = ?)`, candidateID); err != nil {
				return fmt.Errorf("unpinning candidates beside %d: %w", candidateID, err)
			}
		}
		res, err := tx.ExecContext(ctx, `UPDATE episode_candidates SET pinned = ? WHERE id = ?`, pinned, candidateID)
		if err != nil {
			return fmt.Errorf("pinning candidate %d: %w", candidateID, err)
		}
		return requireRow(res, "candidate", candidateID)
	})
}

// RescoreCandidates implements store.Store.
func (s *Store) RescoreCandidates(ctx context.Context, scores []store.CandidateScore) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		stmt, err := tx.PrepareContext(ctx, `UPDATE episode_candidates SET score = ?, score_detail = ?,
			disqualified = ?, refused = ? WHERE id = ?`)
		if err != nil {
			return err
		}
		defer stmt.Close()
		for _, c := range scores {
			if _, err := stmt.ExecContext(ctx, c.Score, nullString(string(c.Detail)), c.Disqualified,
				nullString(c.Refused), c.ID); err != nil {
				return fmt.Errorf("rescoring candidate %d: %w", c.ID, err)
			}
		}
		return nil
	})
}

// ChooseCandidate implements store.Store.
func (s *Store) ChooseCandidate(ctx context.Context, candidateID int64) (*tv.Candidate, error) {
	var chosen *tv.Candidate
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		c, err := scanCandidate(tx.QueryRowContext(ctx, `SELECT `+candidateColumns+` FROM episode_candidates WHERE id = ?`, candidateID))
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("candidate %d: %w", candidateID, store.ErrNotFound)
		}
		if err != nil {
			return fmt.Errorf("reading candidate %d: %w", candidateID, err)
		}
		switch {
		case !c.Available:
			return fmt.Errorf("candidate %d is no longer available: %w", candidateID, store.ErrNotChoosable)
		case c.Disqualified:
			return fmt.Errorf("candidate %d is disqualified: %w", candidateID, store.ErrNotChoosable)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE episode_candidates SET pinned = (id = ?) WHERE episode_id = ?`,
			candidateID, c.EpisodeID); err != nil {
			return fmt.Errorf("pinning candidate %d: %w", candidateID, err)
		}
		if c.Disposition != tv.DispositionActive {
			if _, err := tx.ExecContext(ctx, `UPDATE episode_candidates SET disposition = 'pending', attempts = 0,
				reason = NULL WHERE id = ?`, candidateID); err != nil {
				return fmt.Errorf("resetting candidate %d: %w", candidateID, err)
			}
		}
		chosen, err = scanCandidate(tx.QueryRowContext(ctx, `SELECT `+candidateColumns+` FROM episode_candidates WHERE id = ?`, candidateID))
		return err
	})
	if err != nil {
		return nil, err
	}
	return chosen, nil
}

// isUnique reports whether err is a unique constraint violation.
func isUnique(err error) bool {
	var serr *msqlite.Error
	return errors.As(err, &serr) && serr.Code() == sqlite3.SQLITE_CONSTRAINT_UNIQUE
}

type scanner interface {
	Scan(dest ...any) error
}

func scanCandidate(row scanner) (*tv.Candidate, error) {
	var c tv.Candidate
	var posted, detail, reason, tempPath, destPath, owner, heartbeat, retrieved, refused sql.NullString
	var payload, disposition, firstSeen, lastSeen string
	err := row.Scan(&c.ID, &c.EpisodeID, &c.Searcher, &c.DedupKey, &c.Filename, &c.Size, &posted, &c.Retriever,
		&payload, &c.Score, &detail, &c.Disqualified, &c.Possible, &disposition, &reason, &c.Attempts, &c.Pinned, &tempPath,
		&c.Available, &firstSeen, &lastSeen, &destPath, &owner, &heartbeat, &retrieved, &refused)
	if err != nil {
		return nil, err
	}
	c.Payload = []byte(payload)
	if detail.Valid {
		c.ScoreDetail = []byte(detail.String)
	}
	c.Disposition = tv.Disposition(disposition)
	c.Refused = refused.String
	c.Reason, c.TempPath, c.DestPath, c.ClaimOwner = reason.String, tempPath.String, destPath.String, owner.String
	if heartbeat.Valid {
		if c.HeartbeatAt, err = parseTime(heartbeat.String); err != nil {
			return nil, fmt.Errorf("candidate %d: heartbeat_at: %w", c.ID, err)
		}
	}
	if retrieved.Valid {
		if c.RetrievedAt, err = parseTime(retrieved.String); err != nil {
			return nil, fmt.Errorf("candidate %d: retrieved_at: %w", c.ID, err)
		}
	}
	if posted.Valid {
		if c.PostedAt, err = parseTime(posted.String); err != nil {
			return nil, fmt.Errorf("candidate %d: posted_at: %w", c.ID, err)
		}
	}
	if c.FirstSeen, err = parseTime(firstSeen); err != nil {
		return nil, fmt.Errorf("candidate %d: first_seen: %w", c.ID, err)
	}
	if c.LastSeen, err = parseTime(lastSeen); err != nil {
		return nil, fmt.Errorf("candidate %d: last_seen: %w", c.ID, err)
	}
	return &c, nil
}

// CandidateSummaries implements store.Store.
func (s *Store) CandidateSummaries(ctx context.Context, episodeIDs []int64, maxAttempts int) (map[int64]store.CandidateSummary, error) {
	out := map[int64]store.CandidateSummary{}
	for chunk := range slices.Chunk(episodeIDs, 500) {
		args := make([]any, 0, 2+len(chunk))
		args = append(args, maxAttempts, maxAttempts)
		for _, id := range chunk {
			args = append(args, id)
		}
		// Each candidate lands in one bucket, tried in the order CandidateSummary documents.
		// Selectable is decided first, by the very condition a claim uses, so the count can't
		// disagree with what a claim would take. The rest say why a candidate isn't
		// selectable. One that isn't for a reason with no bucket of its own, a superseded
		// candidate, lands in 0 and counts only in the total.
		rows, err := s.reader.QueryContext(ctx, `
			SELECT episode_id, count(*), sum(b = 1), sum(b = 2), sum(b = 3), sum(b = 4), sum(b = 5), sum(b = 6),
				sum(b = 7), sum(b = 9), sum(b = 10), sum(b = 8)
			FROM (SELECT episode_id, CASE
					WHEN `+selectable+` THEN 8
					WHEN disposition = 'active' THEN 1
					WHEN disposition = 'retrieved' THEN 2
					WHEN disposition = 'excluded' THEN 3
					WHEN disposition = 'rejected' THEN 4
					WHEN disposition NOT IN ('pending', 'failed') THEN 0
					WHEN attempts >= ? THEN 5
					WHEN disqualified = 1 THEN 6
					WHEN available = 0 THEN 7
					WHEN possible = 1 AND pinned = 0 THEN 9
					WHEN refused IS NOT NULL AND pinned = 0 THEN 10
					ELSE 0 END AS b
				FROM episode_candidates WHERE episode_id IN (`+placeholders(len(chunk))+`))
			GROUP BY episode_id`, args...)
		if err != nil {
			return nil, fmt.Errorf("summarising candidates: %w", err)
		}
		for rows.Next() {
			var id int64
			var c store.CandidateSummary
			if err := rows.Scan(&id, &c.Total, &c.Active, &c.Retrieved, &c.Excluded, &c.Rejected, &c.Exhausted,
				&c.Disqualified, &c.Unavailable, &c.Possible, &c.Refused, &c.Selectable); err != nil {
				rows.Close()
				return nil, fmt.Errorf("summarising candidates: %w", err)
			}
			out[id] = c
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

// SearchedAt implements store.Store.
func (s *Store) SearchedAt(ctx context.Context, episodeIDs []int64) (map[int64]map[string]time.Time, error) {
	out := map[int64]map[string]time.Time{}
	// In batches, comfortably inside SQLite's limit on bound parameters.
	for chunk := range slices.Chunk(episodeIDs, 500) {
		args := make([]any, len(chunk))
		for i, id := range chunk {
			args[i] = id
		}
		rows, err := s.reader.QueryContext(ctx, `SELECT episode_id, searcher, searched_at FROM episode_searches
			WHERE episode_id IN (`+placeholders(len(chunk))+`)`, args...)
		if err != nil {
			return nil, fmt.Errorf("reading episode searches: %w", err)
		}
		for rows.Next() {
			var id int64
			var searcher, at string
			if err := rows.Scan(&id, &searcher, &at); err != nil {
				rows.Close()
				return nil, err
			}
			t, err := parseTime(at)
			if err != nil {
				rows.Close()
				return nil, fmt.Errorf("reading searches of episode %d: %w", id, err)
			}
			if out[id] == nil {
				out[id] = map[string]time.Time{}
			}
			out[id][searcher] = t
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

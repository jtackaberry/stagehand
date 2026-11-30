package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	msqlite "modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"

	"go.urandom.ca/stagehand/internal/log"
	"go.urandom.ca/stagehand/internal/store"
	"go.urandom.ca/stagehand/internal/tv"
)

const candidateColumns = `id, episode_id, searcher, dedup_key, filename, size, posted_at, retriever, payload,
	score, score_detail, disqualified, disposition, reason, attempts, pinned, temp_path, available,
	first_seen, last_seen`

// selectionOrder is the order candidates are chosen in. The id breaks ties so the choice is
// the same every time.
const selectionOrder = `ORDER BY pinned DESC, score DESC, size DESC, id`

// ReplaceCandidates implements store.Store.
func (s *Store) ReplaceCandidates(ctx context.Context, sets []store.CandidateSet) (store.CandidateStats, error) {
	var stats store.CandidateStats
	now := formatTime(time.Now())
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		stats = store.CandidateStats{}
		for _, set := range sets {
			if err := replaceSet(ctx, tx, set, now, &stats); err != nil {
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

func replaceSet(ctx context.Context, tx *sql.Tx, set store.CandidateSet, now string, stats *store.CandidateStats) error {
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
		if seen[c.DedupKey] {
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
				payload, score, score_detail, disqualified, available, first_seen, last_seen)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 1, ?, ?)
			ON CONFLICT (episode_id, searcher, dedup_key) DO UPDATE SET
				filename = excluded.filename, size = excluded.size, posted_at = excluded.posted_at,
				retriever = excluded.retriever, payload = excluded.payload, score = excluded.score,
				score_detail = excluded.score_detail, disqualified = excluded.disqualified,
				available = 1, last_seen = excluded.last_seen`,
			set.EpisodeID, set.Searcher, c.DedupKey, c.Filename, c.Size, posted, c.Retriever, payload,
			c.Score, nullString(string(c.ScoreDetail)), c.Disqualified, now, now)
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

// ReleaseCandidate implements store.Store.
func (s *Store) ReleaseCandidate(ctx context.Context, candidateID int64, d tv.Disposition, reason string) error {
	if _, err := tv.ParseDisposition(string(d)); err != nil {
		return err
	}
	if d == tv.DispositionActive {
		return fmt.Errorf("candidate %d: releasing a claim can't leave it active", candidateID)
	}
	res, err := s.writer.ExecContext(ctx, `UPDATE episode_candidates SET disposition = ?, reason = ?
		WHERE id = ? AND disposition = 'active'`, d, nullString(reason), candidateID)
	if err != nil {
		return fmt.Errorf("releasing candidate %d as %s: %w", candidateID, d, err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		if _, err := s.Candidate(ctx, candidateID); err != nil {
			return err
		}
		return fmt.Errorf("candidate %d isn't active, so there's no claim to release", candidateID)
	}
	return nil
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

// ClaimCandidate implements store.Store.
//
// The write transaction takes the database's write lock at BEGIN, so claims are serialized
// even across processes. The partial unique index on active candidates is the backstop: if
// anything ever claims around this method, the database still refuses a second active row.
func (s *Store) ClaimCandidate(ctx context.Context, episodeID int64, maxAttempts int) (*tv.Candidate, error) {
	var claimed *tv.Candidate
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		var id int64
		var active int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM episode_candidates
			WHERE episode_id = ? AND disposition = 'active'`, episodeID).Scan(&active); err != nil {
			return fmt.Errorf("checking episode %d for an active candidate: %w", episodeID, err)
		}
		if active > 0 {
			return fmt.Errorf("episode %d already has an active candidate: %w", episodeID, store.ErrNoCandidate)
		}
		err := tx.QueryRowContext(ctx, `SELECT id FROM episode_candidates
			WHERE episode_id = ? AND available = 1 AND disqualified = 0
				AND disposition IN ('pending', 'failed') AND attempts < ?
			`+selectionOrder+` LIMIT 1`, episodeID, maxAttempts).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("episode %d: %w", episodeID, store.ErrNoCandidate)
		}
		if err != nil {
			return fmt.Errorf("selecting a candidate for episode %d: %w", episodeID, err)
		}
		// RETURNING reads the claim inside the transaction, so a caller never holds an active
		// candidate it couldn't be told about.
		claimed, err = scanCandidate(tx.QueryRowContext(ctx, `UPDATE episode_candidates
			SET disposition = 'active', attempts = attempts + 1, reason = NULL WHERE id = ?
			RETURNING `+candidateColumns, id))
		if isUnique(err) {
			return fmt.Errorf("episode %d already has an active candidate: %w", episodeID, store.ErrNoCandidate)
		}
		if err != nil {
			return fmt.Errorf("claiming candidate %d: %w", id, err)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	log.Debug("claimed candidate", "episode_id", episodeID, "candidate_id", claimed.ID)
	return claimed, nil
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
	var posted, detail, reason, tempPath sql.NullString
	var payload, disposition, firstSeen, lastSeen string
	err := row.Scan(&c.ID, &c.EpisodeID, &c.Searcher, &c.DedupKey, &c.Filename, &c.Size, &posted, &c.Retriever,
		&payload, &c.Score, &detail, &c.Disqualified, &disposition, &reason, &c.Attempts, &c.Pinned, &tempPath,
		&c.Available, &firstSeen, &lastSeen)
	if err != nil {
		return nil, err
	}
	c.Payload = []byte(payload)
	if detail.Valid {
		c.ScoreDetail = []byte(detail.String)
	}
	c.Disposition = tv.Disposition(disposition)
	c.Reason, c.TempPath = reason.String, tempPath.String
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

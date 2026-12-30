package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"go.urandom.ca/stagehand/internal/log"
	"go.urandom.ca/stagehand/internal/store"
	"go.urandom.ca/stagehand/internal/tv"
)

// selectable is the condition for a candidate a claim may take. Its one parameter is the
// attempt limit. A possible match, or one the series refuses, is only taken once the user has
// pinned it. This one
// condition is what the claim, the queue, the unfound list and partial cleanup all use, so
// "could this download without the user" has a single answer.
var selectable = selectableAs("")

// selectableAs is the selectable condition over the candidate table aliased as alias, for
// subqueries where bare column names would be ambiguous. Empty means no alias.
func selectableAs(alias string) string {
	if alias != "" {
		alias += "."
	}
	return selectableByNameAs(alias) + ` AND ((` + alias + `possible = 0 AND ` + alias + `refused IS NULL) OR ` +
		alias + `pinned = 1)`
}

// selectableByNameAs is the condition for a candidate a claim that names it may take, over the
// table with prefix (an alias and a dot, or empty). It's selectable, except that a possible
// match is allowed: naming it is the user's choice, as pinning it would be.
func selectableByNameAs(prefix string) string {
	return prefix + `available = 1 AND ` + prefix + `disqualified = 0 AND ` + prefix +
		`disposition IN ('pending', 'failed') AND ` + prefix + `attempts < ?`
}

// wantedAs is the condition for an episode whose status says to search for it, as
// tv.Status.Wanted says, over the episodes table aliased as alias. Empty means no alias. The
// statuses are constants, so they're written in rather than bound, and the condition takes no
// parameters.
func wantedAs(alias string) string {
	if alias != "" {
		alias += "."
	}
	return fmt.Sprintf("%sstatus IN (%d, %d)", alias, tv.StatusNeed, tv.StatusNeedForced)
}

// A claim's candidates are the active ones sharing its temp path. Every candidate in a claim
// gets the same temp path, and chooseTempPath never gives a claim a path another active claim
// holds. inOwnedClaim adds the owner as a backstop, so an operation on one claim can't touch
// another's rows even if that ever failed.
const (
	inClaim      = `disposition = 'active' AND temp_path = ?`
	inOwnedClaim = inClaim + ` AND claim_owner = ?`
)

// ClaimCandidate implements store.Store.
//
// The write transaction takes the database's write lock at BEGIN, so claims are serialized
// even across processes. The partial unique index on active candidates is the backstop: if
// anything ever claims around this method, the database still refuses a second active row.
func (s *Store) ClaimCandidate(ctx context.Context, episodeID int64, o store.ClaimOptions) (*store.Claim, error) {
	if o.Owner == "" || o.Dir == "" || o.MaxAttempts < 1 {
		return nil, fmt.Errorf("claiming for episode %d: an owner, a directory and an attempt limit are required", episodeID)
	}
	var claim *store.Claim
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		if active, err := hasActive(ctx, tx, episodeID); err != nil {
			return err
		} else if active {
			return fmt.Errorf("episode %d: %w: %w", episodeID, store.ErrEpisodeBusy, store.ErrNoCandidate)
		}
		id, err := pickCandidate(ctx, tx, episodeID, o)
		if err != nil {
			return err
		}
		run, err := siblingRun(ctx, tx, id, o.MaxAttempts)
		if err != nil {
			return err
		}
		// The requested episode's candidate first, then whichever siblings can come along.
		ids := []int64{id}
		for _, sib := range run {
			if sib.candidateID != id && sib.claimable {
				ids = append(ids, sib.candidateID)
			}
		}

		tempPath, abandoned, err := chooseTempPath(ctx, tx, ids, o.Dir)
		if err != nil {
			return err
		}
		now := formatTime(time.Now())
		claim = &store.Claim{Abandoned: abandoned}
		for _, cid := range ids {
			// RETURNING reads the claim inside the transaction, so a caller never holds an
			// active candidate it couldn't be told about.
			c, err := scanCandidate(tx.QueryRowContext(ctx, `UPDATE episode_candidates
				SET disposition = 'active', attempts = attempts + 1, reason = NULL, temp_path = ?,
					dest_path = NULL, claim_owner = ?, heartbeat_at = ?
				WHERE id = ? RETURNING `+candidateColumns, tempPath, o.Owner, now, cid))
			if isUnique(err) {
				return fmt.Errorf("episode %d: %w: %w", episodeID, store.ErrEpisodeBusy, store.ErrNoCandidate)
			}
			if err != nil {
				return fmt.Errorf("claiming candidate %d: %w", cid, err)
			}
			claim.Candidates = append(claim.Candidates, c)
		}
		for _, sib := range run {
			claim.Episodes = append(claim.Episodes, sib.episodeID)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	log.Debug("claimed candidate", "episode_id", episodeID, "candidate_id", claim.Primary().ID,
		"siblings", len(claim.Candidates)-1, "temp_path", claim.Primary().TempPath)
	return claim, nil
}

func hasActive(ctx context.Context, tx *sql.Tx, episodeID int64) (bool, error) {
	var active int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM episode_candidates
		WHERE episode_id = ? AND disposition = 'active'`, episodeID).Scan(&active); err != nil {
		return false, fmt.Errorf("checking episode %d for an active candidate: %w", episodeID, err)
	}
	return active > 0, nil
}

// pickCandidate chooses the candidate to claim: the one asked for, if it's still selectable,
// or the best. Only the one asked for may be a possible match the user hasn't pinned.
func pickCandidate(ctx context.Context, tx *sql.Tx, episodeID int64, o store.ClaimOptions) (int64, error) {
	var id int64
	var err error
	if o.CandidateID != 0 {
		err = tx.QueryRowContext(ctx, `SELECT id FROM episode_candidates
			WHERE id = ? AND episode_id = ? AND `+selectableByNameAs(""), o.CandidateID, episodeID, o.MaxAttempts).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			return 0, fmt.Errorf("candidate %d isn't a selectable candidate of episode %d: %w",
				o.CandidateID, episodeID, store.ErrNoCandidate)
		}
	} else {
		err = tx.QueryRowContext(ctx, `SELECT id FROM episode_candidates
			WHERE episode_id = ? AND `+selectable+` `+selectionOrder+` LIMIT 1`, episodeID, o.MaxAttempts).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			return 0, fmt.Errorf("episode %d: %w", episodeID, store.ErrNoCandidate)
		}
	}
	if err != nil {
		return 0, fmt.Errorf("selecting a candidate for episode %d: %w", episodeID, err)
	}
	return id, nil
}

// sibling is one episode a multi-episode file covers.
type sibling struct {
	candidateID, episodeID int64
	number                 int
	// claimable is whether this episode's copy of the file can join a claim: the episode is
	// wanted and has nothing active, and the candidate is selectable.
	claimable bool
}

// siblingRun finds the episodes a candidate's file covers: those of the same series and season
// with a candidate for the same file from the same searcher, kept to the consecutive run
// around the candidate's own episode, since a file can only be named for a range. The run is
// in episode order and includes the candidate itself.
//
// Orphaned episodes are left out, unless they're part of an active claim: an episode with an
// active candidate survives a refresh as an orphan, and the claim still holds it.
func siblingRun(ctx context.Context, tx *sql.Tx, candidateID int64, maxAttempts int) ([]sibling, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT c.id, c.episode_id, e.episode,
			`+wantedAs("e")+` AND `+selectableAs("c")+`
				AND NOT EXISTS (SELECT 1 FROM episode_candidates a
					WHERE a.episode_id = c.episode_id AND a.disposition = 'active')
		FROM episode_candidates p
		JOIN episodes pe ON pe.id = p.episode_id
		JOIN episode_candidates c ON c.searcher = p.searcher AND c.dedup_key = p.dedup_key
		JOIN episodes e ON e.id = c.episode_id
		WHERE p.id = ? AND e.series_id = pe.series_id AND e.season = pe.season
			AND (e.orphaned = 0 OR c.disposition = 'active')
		ORDER BY e.episode, c.id`,
		maxAttempts, candidateID)
	if err != nil {
		return nil, fmt.Errorf("finding the episodes candidate %d covers: %w", candidateID, err)
	}
	defer rows.Close()
	var all []sibling
	self := -1
	for rows.Next() {
		var sib sibling
		if err := rows.Scan(&sib.candidateID, &sib.episodeID, &sib.number, &sib.claimable); err != nil {
			return nil, fmt.Errorf("finding the episodes candidate %d covers: %w", candidateID, err)
		}
		// One file can't be two candidates for one episode, but be sure: the first wins.
		if len(all) > 0 && all[len(all)-1].number == sib.number {
			continue
		}
		if sib.candidateID == candidateID {
			self = len(all)
		}
		all = append(all, sib)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if self < 0 {
		return nil, fmt.Errorf("candidate %d: %w", candidateID, store.ErrNotFound)
	}
	lo, hi := self, self
	for lo > 0 && all[lo-1].number == all[lo].number-1 {
		lo--
	}
	for hi < len(all)-1 && all[hi+1].number == all[hi].number+1 {
		hi++
	}
	return all[lo : hi+1], nil
}

// chooseTempPath picks the claim's temp path. A partial download one of the candidates already
// has in the destination directory is resumed, the requested candidate's first. Otherwise
// it's a fresh path named for the requested candidate. Partials elsewhere, left by a claim made
// before the series moved, can't be renamed into place atomically and are abandoned, unless a
// candidate outside this claim still holds them.
func chooseTempPath(ctx context.Context, tx *sql.Tx, ids []int64, dir string) (string, []string, error) {
	var existing []string
	for _, id := range ids {
		var p sql.NullString
		if err := tx.QueryRowContext(ctx, `SELECT temp_path FROM episode_candidates WHERE id = ?`, id).Scan(&p); err != nil {
			return "", nil, fmt.Errorf("reading candidate %d: %w", id, err)
		}
		if p.Valid && !slices.Contains(existing, p.String) {
			existing = append(existing, p.String)
		}
	}
	// A path an active claim holds is never shared: another claim resumed that partial and is
	// still writing it, and two claims on one path would be indistinguishable, since a claim is
	// identified by its temp path.
	held := func(p string) (bool, error) {
		var active int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM episode_candidates
			WHERE temp_path = ? AND disposition = 'active'`, p).Scan(&active); err != nil {
			return false, fmt.Errorf("checking who else holds %s: %w", p, err)
		}
		return active > 0, nil
	}
	chosen := ""
	for _, p := range existing {
		if filepath.Dir(p) != filepath.Clean(dir) {
			continue
		}
		if busy, err := held(p); err != nil {
			return "", nil, err
		} else if !busy {
			chosen = p
			break
		}
	}
	// A fresh path is named for one of the claim's candidates. A name can be taken even so,
	// when another claim resumed a partial named for a candidate it didn't include.
	for _, id := range ids {
		if chosen != "" {
			break
		}
		p := tv.TempPath(dir, id)
		if busy, err := held(p); err != nil {
			return "", nil, err
		} else if !busy {
			chosen = p
		}
	}
	if chosen == "" {
		return "", nil, fmt.Errorf("another claim is downloading this file: %w", store.ErrNoCandidate)
	}
	var abandoned []string
	for _, p := range existing {
		if p == chosen {
			continue
		}
		args := []any{p}
		for _, id := range ids {
			args = append(args, id)
		}
		var others int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM episode_candidates
			WHERE temp_path = ? AND id NOT IN (`+placeholders(len(ids))+`)`, args...).Scan(&others); err != nil {
			return "", nil, fmt.Errorf("checking who else holds %s: %w", p, err)
		}
		if others == 0 {
			abandoned = append(abandoned, p)
		}
	}
	return chosen, abandoned, nil
}

func placeholders(n int) string {
	return strings.TrimSuffix(strings.Repeat("?, ", n), ", ")
}

// heldClaim returns the temp path identifying owner's active claim on a candidate, or
// ErrLeaseLost.
func heldClaim(ctx context.Context, tx *sql.Tx, candidateID int64, owner string) (string, error) {
	var disposition string
	var tempPath, claimOwner sql.NullString
	err := tx.QueryRowContext(ctx, `SELECT disposition, temp_path, claim_owner FROM episode_candidates WHERE id = ?`,
		candidateID).Scan(&disposition, &tempPath, &claimOwner)
	if errors.Is(err, sql.ErrNoRows) {
		// Gone, with its episode or series, while it was being downloaded. Nobody holds a
		// claim that doesn't exist, and the download has to stop rather than treat this as a
		// missed beat and carry on into a library that no longer records it.
		return "", fmt.Errorf("candidate %d: %w: %w", candidateID, store.ErrLeaseLost, store.ErrNotFound)
	}
	if err != nil {
		return "", fmt.Errorf("reading candidate %d: %w", candidateID, err)
	}
	if disposition != string(tv.DispositionActive) || claimOwner.String != owner || !tempPath.Valid {
		return "", fmt.Errorf("candidate %d is %s, owned by %q: %w", candidateID, disposition, claimOwner.String,
			store.ErrLeaseLost)
	}
	return tempPath.String, nil
}

// Heartbeat implements store.Store.
func (s *Store) Heartbeat(ctx context.Context, candidateID int64, owner string) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		tempPath, err := heldClaim(ctx, tx, candidateID, owner)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE episode_candidates SET heartbeat_at = ? WHERE `+inOwnedClaim,
			formatTime(time.Now()), tempPath, owner)
		return err
	})
}

// PauseClaims implements store.Store.
func (s *Store) PauseClaims(ctx context.Context, owner string) error {
	res, err := s.writer.ExecContext(ctx, `UPDATE episode_candidates SET heartbeat_at = NULL
		WHERE disposition = 'active' AND claim_owner = ?`, owner)
	if err != nil {
		return fmt.Errorf("pausing claims: %w", err)
	}
	if n, _ := res.RowsAffected(); n > 0 {
		log.Debug("paused claims", "owner", owner, "candidates", n)
	}
	return nil
}

// StaleClaims implements store.Store.
func (s *Store) StaleClaims(ctx context.Context, before time.Time) ([]*store.Claim, error) {
	var claims []*store.Claim
	// A read transaction, so the scan sees one snapshot without holding the write lock.
	tx, err := s.reader.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, fmt.Errorf("finding stale claims: %w", err)
	}
	defer tx.Rollback()
	err = func() error {
		rows, err := tx.QueryContext(ctx, `SELECT DISTINCT temp_path FROM episode_candidates
			WHERE disposition = 'active' AND temp_path IS NOT NULL AND (heartbeat_at IS NULL OR heartbeat_at < ?)`,
			formatTime(before))
		if err != nil {
			return fmt.Errorf("finding stale claims: %w", err)
		}
		var paths []string
		for rows.Next() {
			var p string
			if err := rows.Scan(&p); err != nil {
				rows.Close()
				return err
			}
			paths = append(paths, p)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		for _, p := range paths {
			c, err := loadClaim(ctx, tx, p)
			if err != nil {
				// One claim that can't be read mustn't keep the others from being recovered.
				log.Info("skipping a stale claim that can't be read", "temp_path", p, "error", err)
				continue
			}
			claims = append(claims, c)
		}
		return nil
	}()
	return claims, err
}

// TakeOverClaim implements store.Store.
func (s *Store) TakeOverClaim(ctx context.Context, candidateID int64, owner string, before time.Time) (*store.Claim, error) {
	var claim *store.Claim
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		var tempPath sql.NullString
		err := tx.QueryRowContext(ctx, `SELECT temp_path FROM episode_candidates WHERE id = ? AND disposition = 'active'`,
			candidateID).Scan(&tempPath)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && !tempPath.Valid) {
			return fmt.Errorf("candidate %d isn't an active claim: %w", candidateID, store.ErrLeaseLost)
		}
		if err != nil {
			return fmt.Errorf("reading candidate %d: %w", candidateID, err)
		}
		res, err := tx.ExecContext(ctx, `UPDATE episode_candidates SET claim_owner = ?, heartbeat_at = ?
			WHERE `+inClaim+` AND (heartbeat_at IS NULL OR heartbeat_at < ?)`,
			owner, formatTime(time.Now()), tempPath.String, formatTime(before))
		if err != nil {
			return fmt.Errorf("taking over candidate %d: %w", candidateID, err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return fmt.Errorf("candidate %d's claim was renewed: %w", candidateID, store.ErrLeaseLost)
		}
		claim, err = loadClaim(ctx, tx, tempPath.String)
		return err
	})
	if err != nil {
		return nil, err
	}
	log.Debug("took over claim", "candidate_id", candidateID, "owner", owner)
	return claim, nil
}

// loadClaim reads the claim with the given temp path. Its first candidate is the one for the
// earliest episode, since which one was originally requested isn't recorded and doesn't
// matter after the claim is made.
func loadClaim(ctx context.Context, tx *sql.Tx, tempPath string) (*store.Claim, error) {
	rows, err := tx.QueryContext(ctx, `SELECT `+prefixed("c.", candidateColumns)+`
		FROM episode_candidates c JOIN episodes e ON e.id = c.episode_id
		WHERE c.disposition = 'active' AND c.temp_path = ? ORDER BY e.season, e.episode, c.id`, tempPath)
	if err != nil {
		return nil, fmt.Errorf("reading the claim on %s: %w", tempPath, err)
	}
	claim := &store.Claim{}
	for rows.Next() {
		c, err := scanCandidate(rows)
		if err != nil {
			rows.Close()
			return nil, fmt.Errorf("reading the claim on %s: %w", tempPath, err)
		}
		claim.Candidates = append(claim.Candidates, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(claim.Candidates) == 0 {
		return nil, fmt.Errorf("no active claim on %s: %w", tempPath, store.ErrLeaseLost)
	}
	// The covered episodes are recomputed rather than stored. A refresh can't have removed
	// any, since episodes with candidate history survive as orphans, and the run is judged
	// with no attempt limit, so the claim's own spent attempts don't shrink it.
	run, err := siblingRun(ctx, tx, claim.Primary().ID, 1<<30)
	if err != nil {
		return nil, err
	}
	for _, sib := range run {
		claim.Episodes = append(claim.Episodes, sib.episodeID)
	}
	return claim, nil
}

// prefixed qualifies each column in a comma-separated list.
func prefixed(prefix, columns string) string {
	fields := strings.Split(columns, ",")
	for i, f := range fields {
		fields[i] = prefix + strings.TrimSpace(f)
	}
	return strings.Join(fields, ", ")
}

// SetDestPath implements store.Store.
func (s *Store) SetDestPath(ctx context.Context, candidateID int64, owner, path string) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		tempPath, err := heldClaim(ctx, tx, candidateID, owner)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `UPDATE episode_candidates SET dest_path = ? WHERE `+inOwnedClaim,
			nullString(path), tempPath, owner)
		return err
	})
}

// ReleaseCandidate implements store.Store.
func (s *Store) ReleaseCandidate(ctx context.Context, candidateID int64, owner string, r store.Release) error {
	if _, err := tv.ParseDisposition(string(r.Disposition)); err != nil {
		return err
	}
	if r.Disposition == tv.DispositionActive {
		return fmt.Errorf("candidate %d: releasing a claim can't leave it active", candidateID)
	}
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		tempPath, err := heldClaim(ctx, tx, candidateID, owner)
		if err != nil {
			return err
		}
		refund := 0
		if r.Refund {
			refund = 1
		}
		_, err = tx.ExecContext(ctx, `UPDATE episode_candidates SET disposition = ?, reason = ?,
				attempts = max(attempts - ?, 0),
				temp_path = CASE WHEN ? THEN temp_path END, dest_path = NULL,
				claim_owner = NULL, heartbeat_at = NULL
			WHERE `+inOwnedClaim, r.Disposition, nullString(r.Reason), refund, r.KeepTemp, tempPath, owner)
		if err != nil {
			return fmt.Errorf("releasing candidate %d as %s: %w", candidateID, r.Disposition, err)
		}
		if !r.KeepTemp {
			return forgetTempPath(ctx, tx, tempPath)
		}
		return nil
	})
	if err == nil {
		log.Debug("released claim", "candidate_id", candidateID, "disposition", r.Disposition,
			"refund", r.Refund, "keep_temp", r.KeepTemp)
	}
	return err
}

// MarkRetrieved implements store.Store.
func (s *Store) MarkRetrieved(ctx context.Context, candidateID int64, owner, filename string, f tv.FileInfo) error {
	if filename == "" {
		return fmt.Errorf("candidate %d: retrieved without a filename", candidateID)
	}
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		tempPath, err := heldClaim(ctx, tx, candidateID, owner)
		if err != nil {
			return err
		}
		// Each episode takes its own candidate's score, which for one file is the same score
		// unless the episodes were ranked at different times.
		if _, err := tx.ExecContext(ctx, `UPDATE episodes SET status = ?, filename = ?, file_size = ?,
				file_width = ?, file_height = ?, file_codec = ?, queue_position = NULL,
				file_score = (SELECT c.score FROM episode_candidates c WHERE c.episode_id = episodes.id
					AND c.disposition = 'active' AND c.temp_path = ? AND c.claim_owner = ?),
				retrieval_error = NULL, retrieval_error_at = NULL,
				notified_failed_at = CASE WHEN status = ? THEN notified_failed_at END
			WHERE id IN (SELECT episode_id FROM episode_candidates WHERE `+inOwnedClaim+`)`,
			int(tv.StatusHave), filename, f.Size, f.Width, f.Height, nullString(f.Codec), tempPath, owner,
			int(tv.StatusHave), tempPath, owner); err != nil {
			return fmt.Errorf("recording candidate %d's file: %w", candidateID, err)
		}
		// A pin on any other candidate of these episodes has been overtaken by what was just
		// retrieved, and left in place it would queue the episode again to replace it.
		if _, err := tx.ExecContext(ctx, `UPDATE episode_candidates SET pinned = 0
			WHERE pinned = 1 AND NOT (`+inOwnedClaim+`) AND episode_id IN (
				SELECT episode_id FROM episode_candidates WHERE `+inOwnedClaim+`)`,
			tempPath, owner, tempPath, owner); err != nil {
			return fmt.Errorf("unpinning candidates overtaken by candidate %d: %w", candidateID, err)
		}
		// A candidate that held one of these episodes' files has been replaced by this one,
		// whether it was still marked retrieved or the user had rejected it to make way for the
		// replacement. Either way its file is gone now, and "rejected by you" was only about
		// intent while the replacement was pending.
		if _, err := tx.ExecContext(ctx, `UPDATE episode_candidates SET disposition = 'superseded', reason = NULL
			WHERE retrieved_at IS NOT NULL AND disposition IN ('retrieved', 'excluded') AND NOT (`+inOwnedClaim+`)
				AND episode_id IN (SELECT episode_id FROM episode_candidates WHERE `+inOwnedClaim+`)`,
			tempPath, owner, tempPath, owner); err != nil {
			return fmt.Errorf("superseding candidates replaced by candidate %d: %w", candidateID, err)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE episode_candidates SET disposition = 'retrieved', reason = NULL,
				temp_path = NULL, dest_path = NULL, claim_owner = NULL, heartbeat_at = NULL, retrieved_at = ?
			WHERE `+inOwnedClaim, formatTime(time.Now()), tempPath, owner); err != nil {
			return fmt.Errorf("marking candidate %d retrieved: %w", candidateID, err)
		}
		// The partial has been renamed into place.
		return forgetTempPath(ctx, tx, tempPath)
	})
	if err == nil {
		log.Debug("marked claim retrieved", "candidate_id", candidateID, "filename", filename)
	}
	return err
}

// forgetTempPath clears a temp path from candidates outside any claim that still record it,
// once the file is gone, so none of them later tries to resume a file that isn't there.
func forgetTempPath(ctx context.Context, tx *sql.Tx, tempPath string) error {
	if _, err := tx.ExecContext(ctx, `UPDATE episode_candidates SET temp_path = NULL
		WHERE temp_path = ? AND disposition != 'active'`, tempPath); err != nil {
		return fmt.Errorf("forgetting %s: %w", tempPath, err)
	}
	return nil
}

// SetRetrievalError implements store.Store.
func (s *Store) SetRetrievalError(ctx context.Context, episodeIDs []int64, message string) error {
	var at any
	if message != "" {
		at = formatTime(time.Now())
	}
	return s.inTx(ctx, func(tx *sql.Tx) error {
		for _, id := range episodeIDs {
			res, err := tx.ExecContext(ctx, `UPDATE episodes SET retrieval_error = ?, retrieval_error_at = ? WHERE id = ?`,
				nullString(message), at, id)
			if err != nil {
				return fmt.Errorf("recording episode %d's retrieval error: %w", id, err)
			}
			if err := requireRow(res, "episode", id); err != nil {
				return err
			}
		}
		return nil
	})
}

// Queue implements store.Store.
func (s *Store) Queue(ctx context.Context, maxAttempts int, staleBefore time.Time) ([]store.QueueItem, error) {
	// The candidate shown is the active one when there is one, which is the claim's primary
	// only for a one-episode file but is always this episode's own, and otherwise the one
	// ClaimCandidate would choose.
	rows, err := s.reader.QueryContext(ctx, `
		SELECT e.id, e.series_id, s.name, e.season, e.episode, e.airdate, e.queue_position,
			c.id, c.filename, c.size, c.disposition = 'active', c.claim_owner,
			c.disposition = 'active' AND (c.heartbeat_at IS NULL OR c.heartbeat_at < ?)
		FROM episodes e JOIN series s ON s.id = e.series_id
		JOIN episode_candidates c ON c.id = (
			SELECT x.id FROM episode_candidates x WHERE x.episode_id = e.id
				AND (x.disposition = 'active' OR (`+selectableAs("x")+`))
			ORDER BY x.disposition = 'active' DESC, `+selectionOrderAs("x")+` LIMIT 1)
		WHERE e.orphaned = 0 AND s.paused = 0 AND (`+wantedAs("e")+` OR EXISTS (
			SELECT 1 FROM episode_candidates p WHERE p.episode_id = e.id AND p.pinned = 1
				AND (p.disposition = 'active' OR (`+selectableAs("p")+`))))
		ORDER BY e.queue_position IS NULL, e.queue_position, e.airdate IS NULL, e.airdate, e.season, e.episode, e.id`,
		formatTime(staleBefore), maxAttempts, maxAttempts)
	if err != nil {
		return nil, fmt.Errorf("reading the download queue: %w", err)
	}
	defer rows.Close()
	var items []store.QueueItem
	for rows.Next() {
		var it store.QueueItem
		var season, episode int
		var airdate, owner sql.NullString
		var position sql.NullInt64
		if err := rows.Scan(&it.EpisodeID, &it.SeriesID, &it.Series, &season, &episode, &airdate, &position,
			&it.CandidateID, &it.Filename, &it.Size, &it.Active, &owner, &it.Resume); err != nil {
			return nil, fmt.Errorf("reading the download queue: %w", err)
		}
		it.Code, it.Airdate, it.Owner = tv.FormatCode(season, episode), airdate.String, owner.String
		it.Position = int(position.Int64)
		items = append(items, it)
	}
	return items, rows.Err()
}

// SetQueuePositions implements store.Store.
func (s *Store) SetQueuePositions(ctx context.Context, episodeIDs []int64) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE episodes SET queue_position = NULL WHERE queue_position IS NOT NULL`); err != nil {
			return fmt.Errorf("clearing queue positions: %w", err)
		}
		for i, id := range episodeIDs {
			res, err := tx.ExecContext(ctx, `UPDATE episodes SET queue_position = ? WHERE id = ?`, i+1, id)
			if err != nil {
				return fmt.Errorf("positioning episode %d: %w", id, err)
			}
			if err := requireRow(res, "episode", id); err != nil {
				return err
			}
		}
		return nil
	})
}

// Retrievals implements store.Store.
func (s *Store) Retrievals(ctx context.Context, since time.Time) ([]store.Retrieval, error) {
	return s.retrievals(ctx, `c.retrieved_at >= ?`, formatTime(since))
}

// SeriesRetrievals implements store.Store.
func (s *Store) SeriesRetrievals(ctx context.Context, seriesID int64) ([]store.Retrieval, error) {
	return s.retrievals(ctx, `e.series_id = ? AND c.retrieved_at IS NOT NULL`, seriesID)
}

// retrievals lists the finished downloads the condition picks, most recent first.
func (s *Store) retrievals(ctx context.Context, where string, args ...any) ([]store.Retrieval, error) {
	rows, err := s.reader.QueryContext(ctx, `
		SELECT e.id, e.series_id, s.name, e.season, e.episode, c.id, c.filename, c.size, c.retrieved_at, e.filename,
			e.name, e.airdate, s.identifier
		FROM episode_candidates c JOIN episodes e ON e.id = c.episode_id JOIN series s ON s.id = e.series_id
		WHERE `+where+` ORDER BY c.retrieved_at DESC, c.id DESC`, args...)
	if err != nil {
		return nil, fmt.Errorf("reading finished downloads: %w", err)
	}
	defer rows.Close()
	var out []store.Retrieval
	for rows.Next() {
		var r store.Retrieval
		var season, episode int
		var at string
		var filename, title, airdate sql.NullString
		var identifier string
		if err := rows.Scan(&r.EpisodeID, &r.SeriesID, &r.Series, &season, &episode, &r.CandidateID, &r.Release,
			&r.Size, &at, &filename, &title, &airdate, &identifier); err != nil {
			return nil, fmt.Errorf("reading finished downloads: %w", err)
		}
		if r.RetrievedAt, err = parseTime(at); err != nil {
			return nil, fmt.Errorf("reading finished downloads: %w", err)
		}
		r.Code, r.Filename = tv.FormatCode(season, episode), filename.String
		r.Season, r.Episode, r.Title, r.Airdate = season, episode, title.String, airdate.String
		r.Identifier = tv.Identifier(identifier)
		out = append(out, r)
	}
	return out, rows.Err()
}

// TempPathInUse implements store.Store.
func (s *Store) TempPathInUse(ctx context.Context, path string, maxAttempts int) (bool, error) {
	var n int
	err := s.reader.QueryRowContext(ctx, `SELECT count(*) FROM episode_candidates
		WHERE temp_path = ? AND (disposition = 'active' OR (`+selectable+`))`, path, maxAttempts).Scan(&n)
	if err != nil {
		return false, fmt.Errorf("checking who holds %s: %w", path, err)
	}
	return n > 0, nil
}

// ForgetTempPath implements store.Store.
func (s *Store) ForgetTempPath(ctx context.Context, path string) error {
	return s.inTx(ctx, func(tx *sql.Tx) error { return forgetTempPath(ctx, tx, path) })
}

// KeptPartials implements store.Store.
func (s *Store) KeptPartials(ctx context.Context) ([]string, error) {
	rows, err := s.reader.QueryContext(ctx, `SELECT DISTINCT temp_path FROM episode_candidates
		WHERE temp_path IS NOT NULL AND disposition != 'active' ORDER BY temp_path`)
	if err != nil {
		return nil, fmt.Errorf("listing kept partial downloads: %w", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// RetryCandidates implements store.Store.
func (s *Store) RetryCandidates(ctx context.Context, episodeIDs []int64) (int64, error) {
	var n int64
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		for _, id := range episodeIDs {
			res, err := tx.ExecContext(ctx, `UPDATE episode_candidates SET disposition = 'pending', attempts = 0, reason = NULL
				WHERE episode_id = ? AND disposition IN ('pending', 'failed') AND (disposition = 'failed' OR attempts > 0)`, id)
			if err != nil {
				return fmt.Errorf("resetting episode %d's candidates: %w", id, err)
			}
			changed, _ := res.RowsAffected()
			n += changed
		}
		return nil
	})
	return n, err
}

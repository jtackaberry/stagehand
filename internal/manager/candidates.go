package manager

import (
	"context"
	"errors"
	"time"

	"go.urandom.ca/stagehand/internal/log"
	"go.urandom.ca/stagehand/internal/store"
	"go.urandom.ca/stagehand/internal/tv"
)

// replacedByChoice is the reason recorded for a candidate that choosing another displaced.
const replacedByChoice = "replaced by user's choice"

// ChooseCandidate makes a candidate the one downloaded for its episode, and returns it.
//
// Whatever became of it before (failed, rejected, excluded, even retrieved) it's given a fresh
// start, since choosing it overrules that. The episode is queued whatever its status, so
// choosing a candidate for an episode already had replaces its file once the download has
// verified. An ignored episode is wanted again, since choosing a version of it says it's
// wanted: that's how a deleted file is downloaded again. A download of a different candidate
// stops, in this process at once and in another at its next heartbeat, and its partial is
// discarded. The episode keeps its place in the queue, so the chosen file takes the same slot.
//
// The candidate the choice displaces is recorded as rejected by the user (excluded), so it
// isn't taken again behind their back. That's the one the episode would have downloaded
// without the choice: the one downloading, else the next in line, else, for an episode had
// with nothing queued, the one whose file it has, which stays on disk until its replacement
// has verified.
func (m *Manager) ChooseCandidate(ctx context.Context, candidateID int64) (*tv.Candidate, error) {
	st, err := m.store()
	if err != nil {
		return nil, err
	}
	cand, err := st.Candidate(ctx, candidateID)
	if err != nil {
		return nil, err
	}
	ep, err := st.Episode(ctx, cand.EpisodeID)
	if err != nil {
		return nil, err
	}
	cands, err := st.ListCandidates(ctx, ep.ID)
	if err != nil {
		return nil, err
	}
	displaced := displacedBy(ep, cands, candidateID, m.config(ctx).Retrievers.MaxAttempts)
	return m.choose(ctx, st, ep, candidateID, displaced, replacedByChoice)
}

// displacedBy returns the candidate an episode would have downloaded had chosenID not been
// chosen, or nil when that's the chosen one or there's none. cands are in selection order.
func displacedBy(ep *tv.Episode, cands []*tv.Candidate, chosenID int64, maxAttempts int) *tv.Candidate {
	var target *tv.Candidate
	for _, c := range cands {
		if c.Disposition == tv.DispositionActive {
			target = c
			break
		}
	}
	switch {
	case target != nil:
	case ep.Status.Wanted():
		for _, c := range cands {
			if c.Selectable(maxAttempts) {
				target = c
				break
			}
		}
	case ep.Status == tv.StatusHave:
		// Only a pinned candidate queues a had episode. Without one it has nothing in line,
		// and what the choice replaces is the file.
		for _, c := range cands {
			if c.Pinned && c.Selectable(maxAttempts) {
				target = c
				break
			}
		}
		if target == nil {
			target = fileHolder(ep, cands)
		}
	}
	if target == nil || target.ID == chosenID {
		return nil
	}
	return target
}

// fileHolder returns the candidate whose file the episode has: the one retrieved last. It's
// nil when the episode has no file.
func fileHolder(ep *tv.Episode, cands []*tv.Candidate) *tv.Candidate {
	if ep.Filename == "" {
		return nil
	}
	var holder *tv.Candidate
	for _, c := range cands {
		if !c.RetrievedAt.IsZero() && (holder == nil || c.RetrievedAt.After(holder.RetrievedAt)) {
			holder = c
		}
	}
	return holder
}

// choose makes the choice, then excludes the candidate it displaced for reason. The displaced
// one can only be excluded once a download of it has let go, so that's waited for, briefly.
func (m *Manager) choose(ctx context.Context, st store.Store, ep *tv.Episode, candidateID int64,
	displaced *tv.Candidate, reason string) (*tv.Candidate, error) {
	c, err := st.ChooseCandidate(ctx, candidateID)
	if errors.Is(err, store.ErrNotChoosable) {
		return nil, invalidError{err}
	}
	if err != nil {
		return nil, err
	}
	log.Info("candidate chosen", "episode_id", c.EpisodeID, "candidate_id", c.ID, "file", c.Filename)
	if ep.Status == tv.StatusIgnore {
		if err := st.SetEpisodeStatus(ctx, []int64{ep.ID}, tv.StatusNeed); err != nil {
			return c, err
		}
		log.Info("episode wanted again by choosing a candidate", "episode_id", ep.ID)
	}
	m.recheck(c.EpisodeID)
	if displaced != nil {
		// A download of the displaced one stops once it notices, which in this process is at
		// once.
		if displaced.Disposition == tv.DispositionActive {
			m.waitForDownloads(ctx, []int64{ep.ID})
		}
		err := st.SetCandidateDisposition(ctx, displaced.ID, tv.DispositionExcluded, reason)
		switch {
		case errors.Is(err, store.ErrCandidateActive):
			// Still downloading in another process, which stops at its next heartbeat. The
			// choice is what matters, and that's made.
			log.Info("not excluding a candidate another process is still downloading", "candidate_id", displaced.ID)
		case err != nil:
			m.publishEpisodes(ctx, []int64{c.EpisodeID})
			return c, err
		default:
			log.Info("candidate displaced", "episode_id", ep.ID, "candidate_id", displaced.ID, "file", displaced.Filename,
				"reason", reason)
		}
	}
	m.publishEpisodes(ctx, []int64{c.EpisodeID})
	return c, nil
}

// ExcludeCandidate rules a candidate out, as the user rejecting it, with why. One being
// downloaded can't be, and fails with store.ErrCandidateActive: SkipCandidate is the way to
// stop that one. The episode's queue entry moves on to whatever's next.
func (m *Manager) ExcludeCandidate(ctx context.Context, candidateID int64, reason string) error {
	st, err := m.store()
	if err != nil {
		return err
	}
	c, err := st.Candidate(ctx, candidateID)
	if err != nil {
		return err
	}
	if err := st.SetCandidateDisposition(ctx, c.ID, tv.DispositionExcluded, reason); err != nil {
		return err
	}
	log.Info("candidate excluded", "episode_id", c.EpisodeID, "candidate_id", c.ID, "file", c.Filename, "reason", reason)
	m.recheck(c.EpisodeID)
	m.publishEpisodes(ctx, []int64{c.EpisodeID})
	m.publishQueue()
	return nil
}

// SkipCandidate stops an episode taking the candidate it's downloading, or would download
// next, and returns the one chosen in its place: the next best that can be had. The skipped
// candidate is excluded, and a download of it stops and discards its partial, as
// ChooseCandidate's does. With nothing else to try it fails with ErrInvalid and changes
// nothing, since stopping would leave the episode waiting for a search that may find only
// what was skipped.
func (m *Manager) SkipCandidate(ctx context.Context, episodeID int64) (*tv.Candidate, error) {
	st, err := m.store()
	if err != nil {
		return nil, err
	}
	ep, err := st.Episode(ctx, episodeID)
	if err != nil {
		return nil, err
	}
	maxAttempts := m.config(ctx).Retrievers.MaxAttempts
	cands, err := st.ListCandidates(ctx, episodeID)
	if err != nil {
		return nil, err
	}
	// Candidates come in selection order, so the current one is the active one, or else the
	// first a claim would take, and the next is whatever comes after it.
	var current, next *tv.Candidate
	for _, c := range cands {
		if c.Disposition == tv.DispositionActive {
			current = c
		}
	}
	for _, c := range cands {
		if !c.Selectable(maxAttempts) || c == current {
			continue
		}
		if current == nil {
			current = c
		} else if next == nil {
			next = c
		}
	}
	if current == nil {
		return nil, invalidf("episode %d has nothing being downloaded or to download", episodeID)
	}
	if next == nil {
		return nil, invalidf("episode %d has no other candidate to try; search for more", episodeID)
	}
	chosen, err := m.choose(ctx, st, ep, next.ID, current, "skipped by user")
	if err == nil {
		log.Info("candidate skipped", "episode_id", episodeID, "candidate_id", current.ID, "file", current.Filename)
	}
	return chosen, err
}

// IgnoreEpisodes ignores the episodes, stopping whatever's queued for them. An episode that
// isn't had (wanted, or undecided) is set to ignore. One that's had was queued only to replace
// its file with a chosen candidate, so that choice is withdrawn and the episode keeps the file
// it has. Either way a download in progress stops and its partial is deleted, as are any the
// episodes' other candidates left behind. A had episode with no replacement queued fails with ErrInvalid, as there's
// nothing to cancel, and then nothing changes. The change is announced once, however many
// episodes.
func (m *Manager) IgnoreEpisodes(ctx context.Context, episodeIDs []int64) error {
	st, err := m.store()
	if err != nil {
		return err
	}
	var wanted, replacing []int64
	pins := map[int64][]int64{}
	for _, id := range episodeIDs {
		ep, err := st.Episode(ctx, id)
		if err != nil {
			return err
		}
		if ep.Status != tv.StatusHave {
			wanted = append(wanted, id)
			continue
		}
		cands, err := st.ListCandidates(ctx, id)
		if err != nil {
			return err
		}
		for _, c := range cands {
			if c.Pinned {
				pins[id] = append(pins[id], c.ID)
			}
		}
		if len(pins[id]) == 0 {
			return invalidf("%s isn't queued", ep.Code())
		}
		replacing = append(replacing, id)
	}
	if len(wanted) > 0 {
		if err := st.SetEpisodeStatus(ctx, wanted, tv.StatusIgnore); err != nil {
			return err
		}
		log.Info("stopped wanting episodes", "episodes", len(wanted))
	}
	for _, id := range replacing {
		for _, c := range pins[id] {
			if err := st.PinCandidate(ctx, c, false); err != nil {
				return err
			}
		}
		log.Info("replacement cancelled", "episode_id", id)
	}
	// A download in progress deletes its own partial as it stops, so this is for the ones
	// nothing is downloading, left by an earlier pause or failure.
	m.discardPartials(ctx, st, episodeIDs)
	if d := m.existingDownloader(); d != nil {
		d.Recheck(episodeIDs)
	}
	m.queue.release(replacing...)
	m.publishEpisodes(ctx, episodeIDs)
	return nil
}

// Unchoose withdraws the choice of candidate for an episode, so it's chosen by score again. An
// episode that isn't wanted leaves the queue, and its download stops.
func (m *Manager) Unchoose(ctx context.Context, episodeID int64) error {
	st, err := m.store()
	if err != nil {
		return err
	}
	cands, err := st.ListCandidates(ctx, episodeID)
	if err != nil {
		return err
	}
	for _, c := range cands {
		if c.Pinned {
			if err := st.PinCandidate(ctx, c.ID, false); err != nil {
				return err
			}
		}
	}
	m.recheck(episodeID)
	m.publishEpisodes(ctx, []int64{episodeID})
	return nil
}

// recheck makes this process act on a change to what an episode should download: its
// download, if one is running, checks it's still wanted, and the queue processor gives the
// episode another go if it was holding it.
func (m *Manager) recheck(episodeID int64) {
	if d := m.existingDownloader(); d != nil {
		d.Recheck([]int64{episodeID})
	}
	m.queue.release(episodeID)
}

// stopWait bounds how long waitForDownloads waits. A download that's been told to stop does
// so within a read, so this only matters for one stuck on a dead connection.
const stopWait = 30 * time.Second

// waitForDownloads waits, for up to stopWait, for this process's downloads of the episodes to
// end, and reports whether they all did.
func (m *Manager) waitForDownloads(ctx context.Context, episodeIDs []int64) bool {
	ctx, cancel := context.WithTimeout(ctx, stopWait)
	defer cancel()
	for _, h := range m.downloadsOf(episodeIDs) {
		select {
		case <-h.Finished():
		case <-ctx.Done():
			log.Info("a download hasn't stopped yet", "task", h.ID())
			return false
		}
	}
	return true
}

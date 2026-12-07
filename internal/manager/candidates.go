package manager

import (
	"context"
	"errors"

	"go.urandom.ca/stagehand/internal/log"
	"go.urandom.ca/stagehand/internal/store"
	"go.urandom.ca/stagehand/internal/tv"
)

// ChooseCandidate makes a candidate the one downloaded for its episode, and returns it.
//
// Whatever became of it before (failed, rejected, excluded, even retrieved) it's given a fresh
// start, since choosing it overrules that. The episode is queued whatever its status, so
// choosing a candidate for an episode already had replaces its file once the download has
// verified, and for one ignored downloads it. A download of a different candidate stops, in
// this process at once and in another at its next heartbeat, and its partial is discarded. The
// episode keeps its place in the queue, so the chosen file takes the same slot.
func (m *Manager) ChooseCandidate(ctx context.Context, candidateID int64) (*tv.Candidate, error) {
	st, err := m.store()
	if err != nil {
		return nil, err
	}
	c, err := st.ChooseCandidate(ctx, candidateID)
	if errors.Is(err, store.ErrNotChoosable) {
		return nil, invalidError{err}
	}
	if err != nil {
		return nil, err
	}
	log.Info("candidate chosen", "episode_id", c.EpisodeID, "candidate_id", c.ID, "file", c.Filename)
	m.recheck(c.EpisodeID)
	m.publishEpisodes(ctx, []int64{c.EpisodeID})
	return c, nil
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
	chosen, err := m.ChooseCandidate(ctx, next.ID)
	if err != nil {
		return nil, err
	}
	// A download of the skipped one stops once it notices, which in this process is at once,
	// and can only be excluded after it has let go.
	if current.Disposition == tv.DispositionActive {
		m.waitForDownloads(ctx, []int64{episodeID})
	}
	err = st.SetCandidateDisposition(ctx, current.ID, tv.DispositionExcluded, "skipped by user")
	if errors.Is(err, store.ErrCandidateActive) {
		// Still downloading in another process, which stops at its next heartbeat. The choice
		// of the next one is what matters, and that's made.
		log.Info("not excluding a candidate another process is still downloading", "candidate_id", current.ID)
		return chosen, nil
	}
	if err != nil {
		return chosen, err
	}
	log.Info("candidate skipped", "episode_id", episodeID, "candidate_id", current.ID, "file", current.Filename)
	m.publishEpisodes(ctx, []int64{episodeID})
	return chosen, nil
}

// CancelDownload stops wanting what's queued for an episode, as CancelDownloads does.
func (m *Manager) CancelDownload(ctx context.Context, episodeID int64) error {
	return m.CancelDownloads(ctx, []int64{episodeID})
}

// CancelDownloads stops wanting what's queued for the episodes. A wanted episode is set to
// ignore. One that isn't wanted was queued only to replace its file with a chosen candidate,
// so that choice is withdrawn and the episode keeps the file it has. Either way a download in
// progress stops, keeping its partial in case the episode is wanted again. An episode that's
// neither fails with ErrInvalid, as it isn't queued, and then nothing changes. The change is
// announced once, however many episodes.
func (m *Manager) CancelDownloads(ctx context.Context, episodeIDs []int64) error {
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
		if ep.Status.Wanted() {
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

// waitForDownloads waits, briefly, for this process's downloads of the episodes to end.
func (m *Manager) waitForDownloads(ctx context.Context, episodeIDs []int64) {
	ctx, cancel := context.WithTimeout(ctx, removeWait)
	defer cancel()
	for _, h := range m.downloadsOf(episodeIDs) {
		select {
		case <-h.Finished():
		case <-ctx.Done():
			log.Info("a download hasn't stopped yet", "task", h.ID())
			return
		}
	}
}

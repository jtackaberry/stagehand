package manager

import (
	"context"

	"go.urandom.ca/stagehand/internal/task"
	"go.urandom.ca/stagehand/internal/tv"
)

// Version is one candidate of an episode, with what the versions dialog needs to know about it
// beyond the candidate itself.
type Version struct {
	*tv.Candidate
	// Rank is its place in selection order, from 1: the order downloading would take them in,
	// a pinned one first.
	Rank int
	// Current marks the version the episode will take, or is taking: the one in its queue entry,
	// or for a wanted episode the queue doesn't list (its series is paused) the one a claim
	// would take.
	Current bool
	// HaveFile marks the version whose file the episode has now.
	HaveFile bool
	// Exhausted says it has failed as often as retrievers.max_attempts allows.
	Exhausted bool
	// Choosable says choosing it would work, and mean something: it can be had, and it isn't
	// the version already being taken or the file already there.
	Choosable bool
	// Progress is how far a download of it has got, when one is running in this process.
	Progress *DownloadProgress
}

// EpisodeVersions is an episode's versions, with the state they're shown against.
type EpisodeVersions struct {
	Facts    EpisodeFacts
	State    EpisodeState
	Shared   SharedFacts
	Versions []Version
	// Pinned says the user chose one of them, which stays chosen until Unchoose.
	Pinned bool
	// CanSkip says SkipCandidate would have another version to take.
	CanSkip bool
	// Searching says a search for this episode is running in this process. A check searching
	// it as part of a wider sweep doesn't count: the dialog's own search is what's asked about.
	Searching bool
}

// Versions gathers an episode's versions for display. It fails with store.ErrNotFound when
// there's no such episode.
func (m *Manager) Versions(ctx context.Context, episodeID int64) (*EpisodeVersions, error) {
	st, err := m.store()
	if err != nil {
		return nil, err
	}
	ep, err := st.Episode(ctx, episodeID)
	if err != nil {
		return nil, err
	}
	facts, err := m.EpisodeFacts(ctx, []*tv.Episode{ep})
	if err != nil {
		return nil, err
	}
	cands, err := st.ListCandidates(ctx, episodeID)
	if err != nil {
		return nil, err
	}
	maxAttempts := m.config(ctx).Retrievers.MaxAttempts
	f := facts.Episodes[0]
	out := &EpisodeVersions{Facts: f, State: Derive(f, facts.SharedFacts), Shared: facts.SharedFacts}
	for _, h := range m.tasks.List() {
		if h.Kind() == task.KindSearch && h.Scope().Covers(ep.SeriesID, ep.ID) {
			out.Searching = true
		}
	}

	var currentID int64
	switch {
	case f.Queue != nil:
		currentID = f.Queue.CandidateID
	case ep.Status.Wanted():
		for _, c := range cands {
			if c.Disposition == tv.DispositionActive || c.Selectable(maxAttempts) {
				currentID = c.ID
				break
			}
		}
	}
	holder := fileHolder(ep, cands)
	for i, c := range cands {
		v := Version{Candidate: c, Rank: i + 1, Current: c.ID == currentID, HaveFile: c == holder}
		v.Exhausted = c.Disposition.Selectable() && c.Attempts >= maxAttempts
		v.Choosable = c.Available && !c.Disqualified && !v.Current && !v.HaveFile && c.Disposition != tv.DispositionActive
		if f.Queue != nil && f.Queue.Progress != nil && f.Queue.Progress.CandidateID == c.ID {
			p := *f.Queue.Progress
			v.Progress = &p
		}
		out.Pinned = out.Pinned || c.Pinned
		out.Versions = append(out.Versions, v)
	}
	for _, v := range out.Versions {
		if !v.Current && v.Selectable(maxAttempts) {
			out.CanSkip = currentID != 0
			break
		}
	}
	return out, nil
}

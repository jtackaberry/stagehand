package manager

import (
	"context"
	"time"

	"go.urandom.ca/stagehand/internal/log"
	"go.urandom.ca/stagehand/internal/store"
	"go.urandom.ca/stagehand/internal/task"
	"go.urandom.ca/stagehand/internal/tv"
)

// An episode's display state is what every page shows about it, so it's decided in one place.
// The manager gathers the facts (EpisodeFacts, UnfoundFacts), and Derive turns them into a
// state without any I/O, which keeps the rules cheap to test and the pages unable to disagree.

// DisplayState is what's happening with an episode, as the user sees it.
type DisplayState string

const (
	// StateUpcoming hasn't aired, and isn't forced.
	StateUpcoming DisplayState = "upcoming"
	// StateNotSearched is wanted and searchable, and has never been searched for. An aired
	// undecided episode the next check will promote counts too.
	StateNotSearched DisplayState = "not-searched"
	// StateSearching has a search or check covering it running, and isn't in the queue.
	StateSearching DisplayState = "searching"
	// StateNotFound is wanted and searchable, was searched for, and has no candidates.
	StateNotFound DisplayState = "not-found"
	// StateNoUsable is wanted and searchable, and has candidates, none of which can be taken.
	StateNoUsable DisplayState = "no-usable-version"
	// StateQueued is waiting its turn in the queue.
	StateQueued DisplayState = "queued"
	// StateDownloading is downloading in this process, or pausing to free its slot.
	StateDownloading DisplayState = "downloading"
	// StateElsewhere is being downloaded by another process.
	StateElsewhere DisplayState = "downloading-elsewhere"
	// StateFailed failed its last download and waits for the next check or a retry.
	StateFailed DisplayState = "failed"
	// StateDownloaded is had, and nothing is replacing it.
	StateDownloaded DisplayState = "downloaded"
	// StateReplacing is had, and in the queue for a replacement.
	StateReplacing DisplayState = "replacing"
	// StateIgnored isn't wanted: ignored, or undecided and outside what promotion takes (a
	// special, whenever it airs, or an aired episode already obsolete).
	StateIgnored DisplayState = "ignored"
)

var stateLabels = map[DisplayState]string{
	StateUpcoming:    "Upcoming",
	StateNotSearched: "Not searched yet",
	StateSearching:   "Searching",
	StateNotFound:    "Not found yet",
	StateNoUsable:    "No usable version",
	StateQueued:      "Queued",
	StateDownloading: "Downloading",
	StateElsewhere:   "Downloading elsewhere",
	StateFailed:      "Failed, will retry",
	StateDownloaded:  "Downloaded",
	StateReplacing:   "Replacing",
	StateIgnored:     "Ignored",
}

// Label is the state's name for people.
func (s DisplayState) Label() string {
	if l, ok := stateLabels[s]; ok {
		return l
	}
	return string(s)
}

// Unfound reports whether the state is one of those the "not found yet" list shows: wanted,
// aired, and nothing to download.
func (s DisplayState) Unfound() bool {
	return s == StateNotSearched || s == StateNotFound || s == StateNoUsable
}

// EpisodeFacts is everything Derive needs to know about one episode.
type EpisodeFacts struct {
	Episode *tv.Episode
	// Series is the series' name, and Identifier, Schedule and Paused come from it too.
	Series     string
	Identifier tv.Identifier
	Schedule   tv.Schedule
	Paused     bool
	// Eligible says whether promotion would make the episode wanted now, as Library.Promote
	// decides it.
	Eligible bool
	// Queue is the episode's queue entry, nil when the queue doesn't list it, and
	// QueuePosition is its place there, from 1.
	Queue         *QueueEntry
	QueuePosition int
	Candidates    store.CandidateSummary
	// LastSearched is the latest time any searcher answered about the episode, zero if none
	// ever has.
	LastSearched time.Time
	// Searching says a search, or a check, covering the episode is running in this process.
	Searching bool
}

// SharedFacts are the facts every episode's state is derived against.
type SharedFacts struct {
	Now time.Time
	// NextCheck is when the next scheduled check is due, zero when that's unknown (Run isn't
	// running) or none is scheduled.
	NextCheck time.Time
}

// Facts are the facts about a set of episodes, gathered together.
type Facts struct {
	SharedFacts
	Episodes []EpisodeFacts
}

// States derives the state of each episode, in the same order.
func (f *Facts) States() []EpisodeState {
	out := make([]EpisodeState, len(f.Episodes))
	for i, e := range f.Episodes {
		out[i] = Derive(e, f.SharedFacts)
	}
	return out
}

// EpisodeState is an episode's display state with the details that state shows. Fields that
// don't apply to the state are zero.
type EpisodeState struct {
	State DisplayState `json:"state"`
	Label string       `json:"label"`
	// Queue is the queue entry, for the states that come from it (Replacing included, where
	// its State says whether the replacement is waiting or downloading): the version it takes,
	// progress, and why it's held. QueuePosition is its place in the queue, from 1.
	Queue         *QueueEntry `json:"queue,omitempty"`
	QueuePosition int         `json:"queue_position,omitempty"`
	// Candidates are the version counts, which No usable version explains itself with.
	Candidates store.CandidateSummary `json:"candidates"`
	// LastSearched is when the episode was last searched for, and NextCheck when the next
	// scheduled check is, for the states waiting on one. Both are zero when unknown.
	LastSearched time.Time `json:"last_searched,omitzero"`
	NextCheck    time.Time `json:"next_check,omitzero"`
	// Paused says the series is paused, so nothing will be searched for or downloaded.
	Paused bool `json:"paused,omitempty"`
}

// Derive decides an episode's display state from its facts. Every combination of facts maps
// to exactly one state.
func Derive(f EpisodeFacts, shared SharedFacts) EpisodeState {
	s := deriveState(f, shared.Now)
	out := EpisodeState{State: s, Label: s.Label(), Candidates: f.Candidates, LastSearched: f.LastSearched,
		Paused: f.Paused}
	if f.Queue != nil {
		q := *f.Queue
		out.Queue, out.QueuePosition = &q, f.QueuePosition
	}
	switch s {
	case StateNotSearched, StateNotFound, StateNoUsable, StateFailed:
		// A paused series isn't checked, so its next check is no promise.
		if !f.Paused {
			out.NextCheck = shared.NextCheck
		}
	}
	return out
}

func deriveState(f EpisodeFacts, now time.Time) DisplayState {
	e := f.Episode
	// The queue lists what's downloading or could be, and it's the most direct fact there
	// is. A file already had makes the entry a replacement.
	if q := f.Queue; q != nil {
		if e.Status == tv.StatusHave {
			return StateReplacing
		}
		return queueState(q.State)
	}
	switch {
	case e.Status == tv.StatusHave:
		return StateDownloaded
	case e.Status == tv.StatusIgnore:
		return StateIgnored
	case e.Orphaned:
		// No provider lists it any more, so checks don't search for it and promotion
		// leaves it alone. Wanted or not, nothing will happen to it.
		return StateIgnored
	case e.Status == tv.StatusNone && !e.Promotable():
		// Promotion will never take it (a special), so it isn't upcoming even before it airs.
		return StateIgnored
	case e.Status != tv.StatusNeedForced && !e.Aired(now, f.Schedule):
		return StateUpcoming
	case e.Status == tv.StatusNone && !f.Eligible:
		return StateIgnored
	}

	// Wanted and searchable, or about to be promoted and then searched.
	c := f.Candidates
	switch {
	case f.Searching:
		return StateSearching
	case c.Selectable+c.Active > 0:
		// Something could be downloaded, but the queue doesn't list it. That's a paused
		// series, which keeps its place in line for when it's unpaused.
		return StateQueued
	case c.Total > 0:
		return StateNoUsable
	case f.LastSearched.IsZero():
		return StateNotSearched
	}
	return StateNotFound
}

func queueState(s QueueState) DisplayState {
	switch s {
	case QueueDownloading, QueuePausing:
		return StateDownloading
	case QueueElsewhere:
		return StateElsewhere
	case QueueHeld:
		return StateFailed
	}
	return StateQueued
}

// EpisodeFacts gathers the facts about episodes that Derive needs, in a fixed number of
// queries however many there are: the series, the queue, the candidate counts and the search
// times, each read once.
func (m *Manager) EpisodeFacts(ctx context.Context, eps []*tv.Episode) (*Facts, error) {
	return m.facts(ctx, eps, nil)
}

// QueueFacts returns the facts about every episode in the download queue, in queue order.
func (m *Manager) QueueFacts(ctx context.Context) (*Facts, error) {
	st, err := m.store()
	if err != nil {
		return nil, err
	}
	queue, err := m.Queue(ctx)
	if err != nil {
		return nil, err
	}
	ids := make([]int64, len(queue))
	for i, q := range queue {
		ids[i] = q.EpisodeID
	}
	var eps []*tv.Episode
	if len(ids) > 0 {
		if eps, err = st.ListEpisodes(ctx, store.EpisodeFilter{IDs: ids}); err != nil {
			return nil, err
		}
	}
	byID := make(map[int64]*tv.Episode, len(eps))
	for _, e := range eps {
		byID[e.ID] = e
	}
	// An episode can leave between the two reads (its series removed, say), and then it's
	// left out rather than shown from a queue entry alone.
	ordered := make([]*tv.Episode, 0, len(queue))
	for _, q := range queue {
		if e := byID[q.EpisodeID]; e != nil {
			ordered = append(ordered, e)
		}
	}
	return m.facts(ctx, ordered, queue)
}

// facts gathers the facts about eps. queue is the download queue if the caller has read it
// already, or nil to read it here.
func (m *Manager) facts(ctx context.Context, eps []*tv.Episode, queue []QueueEntry) (*Facts, error) {
	st, err := m.store()
	if err != nil {
		return nil, err
	}
	now := time.Now()
	cfg := m.config(ctx)
	out := &Facts{SharedFacts: SharedFacts{Now: now}}
	if next, ok := m.NextCheck(); ok {
		out.NextCheck = next
	}
	if len(eps) == 0 {
		return out, nil
	}

	all, err := st.ListSeries(ctx)
	if err != nil {
		return nil, err
	}
	series := make(map[int64]*tv.Series, len(all))
	for _, s := range all {
		series[s.ID] = s
	}
	if queue == nil {
		if queue, err = m.Queue(ctx); err != nil {
			return nil, err
		}
	}
	queued := make(map[int64]int, len(queue))
	for i, q := range queue {
		queued[q.EpisodeID] = i
	}
	ids := make([]int64, len(eps))
	for i, e := range eps {
		ids[i] = e.ID
	}
	summaries, err := st.CandidateSummaries(ctx, ids, cfg.Retrievers.MaxAttempts)
	if err != nil {
		return nil, err
	}
	searched, err := st.SearchedAt(ctx, ids)
	if err != nil {
		return nil, err
	}
	// The searches and checks running in this process. Another process's (a CLI search
	// while Run runs, say) aren't visible, which only costs a spinner.
	var scopes []searchScope
	for _, h := range m.tasks.List() {
		if k := h.Kind(); k == task.KindSearch || k == task.KindCheck {
			scopes = append(scopes, searchScope{check: k == task.KindCheck, Scope: h.Scope()})
		}
	}

	window := time.Duration(cfg.Misc.ObsoleteDays) * 24 * time.Hour
	out.Episodes = make([]EpisodeFacts, len(eps))
	for i, e := range eps {
		f := EpisodeFacts{Episode: e, Candidates: summaries[e.ID]}
		if s := series[e.SeriesID]; s != nil {
			f.Series, f.Identifier, f.Schedule, f.Paused = s.Name, s.Identifier, s.Schedule(), s.Paused
		}
		f.Eligible = e.Eligible(now, f.Schedule, window)
		if at, ok := queued[e.ID]; ok {
			q := queue[at]
			f.Queue, f.QueuePosition = &q, at+1
		}
		for _, t := range searched[e.ID] {
			if t.After(f.LastSearched) {
				f.LastSearched = t
			}
		}
		for _, sc := range scopes {
			// A check passes over paused series, whatever its scope says.
			if sc.Covers(e.SeriesID, e.ID) && !(sc.check && f.Paused) {
				f.Searching = true
				break
			}
		}
		out.Episodes[i] = f
	}
	return out, nil
}

// searchScope is what a running search or check covers.
type searchScope struct {
	check bool
	task.Scope
}

// UnfoundFacts returns the facts about every episode that's wanted and aired (or forced) but
// has nothing to download: never searched, nothing found, or nothing usable found. An aired
// undecided episode the next check will promote is included. Paused series are left out, as
// are orphans. The list is oldest air date first, with unknown dates last.
//
// What belongs here changes only with what the queue and series events announce, though an
// episode in it shows as searching while a search covering it runs.
func (m *Manager) UnfoundFacts(ctx context.Context) (*Facts, error) {
	st, err := m.store()
	if err != nil {
		return nil, err
	}
	cfg := m.config(ctx)
	now := time.Now()
	// The store cuts by air date with a day to spare either way, since a date alone can't say
	// whether the episode has aired yet here. Deriving each state makes the exact cut.
	window := time.Duration(cfg.Misc.ObsoleteDays) * 24 * time.Hour
	eps, err := st.ListUnqueued(ctx, store.UnqueuedFilter{
		MaxAttempts:    cfg.Retrievers.MaxAttempts,
		AiredBy:        now.AddDate(0, 0, 1).Format(time.DateOnly),
		UndecidedSince: now.Add(-window).AddDate(0, 0, -1).Format(time.DateOnly),
	})
	if err != nil {
		return nil, err
	}
	facts, err := m.EpisodeFacts(ctx, eps)
	if err != nil {
		return nil, err
	}
	kept := facts.Episodes[:0]
	for _, f := range facts.Episodes {
		// Searching stands in for one of the unfound states while it lasts, so membership is
		// judged as though nothing were running.
		searching := f.Searching
		f.Searching = false
		if deriveState(f, facts.Now).Unfound() {
			f.Searching = searching
			kept = append(kept, f)
		}
	}
	log.Debug("unfound episodes", "candidates", len(eps), "unfound", len(kept))
	facts.Episodes = kept
	return facts, nil
}

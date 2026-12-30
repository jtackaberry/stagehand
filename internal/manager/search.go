package manager

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.urandom.ca/stagehand/internal/config"
	"go.urandom.ca/stagehand/internal/events"
	"go.urandom.ca/stagehand/internal/log"
	"go.urandom.ca/stagehand/internal/search"
	"go.urandom.ca/stagehand/internal/store"
	"go.urandom.ca/stagehand/internal/task"
	"go.urandom.ca/stagehand/internal/tv"
)

// SearchRequest asks for some of a series' episodes to be searched for.
type SearchRequest struct {
	SeriesID   int64
	EpisodeIDs []int64
	// Save records what's found as the episodes' candidates.
	Save bool
}

// SearchResult is what a search found.
type SearchResult struct {
	search.Result
	// Saved says what saving changed, and is nil when the search wasn't saved.
	Saved *store.CandidateStats
}

// Search searches for episodes of one series and, when asked, saves the results. Asking for
// the same search while it's running joins it. A searcher that fails doesn't fail the search:
// it's reported in the result's Failed, and the episodes it was asked about keep the
// candidates they had.
//
// It fails at once, starting nothing, when there's nothing to search with: no searcher
// enabled, or one that can't be built. A search that fails later is toasted to the tab that
// asked (see announce), since by then nobody is waiting on its answer.
func (m *Manager) Search(ctx context.Context, req SearchRequest) (*task.Future[SearchResult], error) {
	if _, err := m.searchers(m.config(ctx)); err != nil {
		return nil, err
	}
	ids := slices.Clone(req.EpisodeIDs)
	slices.Sort(ids)
	ids = slices.Compact(ids)
	// Save is part of the key, since a search that saves mustn't be satisfied by joining one
	// that doesn't.
	parts := make([]string, len(ids))
	for i, id := range ids {
		parts[i] = strconv.FormatInt(id, 10)
	}
	key := fmt.Sprintf("series:%d:episodes:%s:save:%t", req.SeriesID, strings.Join(parts, ","), req.Save)
	scope := task.Scope{SeriesIDs: []int64{req.SeriesID}, EpisodeIDs: ids}
	f := task.StartScoped(m.tasks, task.KindSearch, key, scope, func(ctx context.Context, em task.Emitter) (SearchResult, error) {
		st, err := m.store()
		if err != nil {
			return SearchResult{}, err
		}
		s, all, wanted, err := loadEpisodes(ctx, st, req.SeriesID, ids)
		if err != nil {
			return SearchResult{}, err
		}
		return m.search(ctx, st, s, all, wanted, req.Save)
	})
	m.announce(f.Handle, events.AudienceFrom(ctx), func() *events.Toast {
		_, err := f.Value(context.Background())
		if err == nil || errors.Is(err, context.Canceled) {
			return nil
		}
		what := m.searchLabel(req.SeriesID, ids)
		log.Info("search failed", "search", what, "error", err)
		return &events.Toast{Type: events.ToastError, Title: "Search for " + what + " failed", Description: err.Error()}
	})
	return f, nil
}

// searchLabel names what a search was for in a message: "Severance 1x02" for one episode,
// "Severance (3 episodes)" for several.
func (m *Manager) searchLabel(seriesID int64, episodeIDs []int64) string {
	name := m.seriesName(seriesID)
	if len(episodeIDs) != 1 {
		return fmt.Sprintf("%s (%d episodes)", name, len(episodeIDs))
	}
	st, err := m.store()
	if err != nil {
		return name
	}
	ctx := context.Background()
	s, err := st.Series(ctx, seriesID)
	if err != nil {
		return name
	}
	ep, err := st.Episode(ctx, episodeIDs[0])
	if err != nil {
		return name
	}
	return name + " " + tv.DisplayCode(s.Identifier, ep)
}

// loadEpisodes reads a series, all its episodes, and those of them with the given ids, in id
// order. Every id must be one of the series' episodes.
func loadEpisodes(ctx context.Context, st store.Store, seriesID int64, ids []int64) (*tv.Series, []*tv.Episode, []*tv.Episode, error) {
	s, err := st.Series(ctx, seriesID)
	if err != nil {
		return nil, nil, nil, err
	}
	all, err := st.ListEpisodes(ctx, store.EpisodeFilter{SeriesID: &s.ID})
	if err != nil {
		return nil, nil, nil, err
	}
	byID := make(map[int64]*tv.Episode, len(all))
	for _, e := range all {
		byID[e.ID] = e
	}
	wanted := make([]*tv.Episode, 0, len(ids))
	for _, id := range ids {
		e, ok := byID[id]
		if !ok {
			return nil, nil, nil, fmt.Errorf("%w: episode %d of series %d", store.ErrNotFound, id, seriesID)
		}
		wanted = append(wanted, e)
	}
	return s, all, wanted, nil
}

// searchForDownload searches for one episode and saves what it finds, for a download that has
// nothing left to try. It's already running inside the download's operation, so it searches
// directly rather than starting another. Unless forced, it declines when the episode was
// searched within searchers.results_ttl, and reports whether it searched.
func (m *Manager) searchForDownload(ctx context.Context, episodeID int64, force bool) (bool, error) {
	st, err := m.store()
	if err != nil {
		return false, err
	}
	ep, err := st.Episode(ctx, episodeID)
	if err != nil {
		return false, err
	}
	if !force {
		due, err := dueForSearch(ctx, st, m.config(ctx), []*tv.Episode{ep}, time.Now())
		if err != nil {
			return false, err
		}
		if len(due) == 0 {
			log.Info("searched recently, not searching again", "episode_id", episodeID, "code", ep.Code())
			return false, nil
		}
	}
	log.Info("nothing to download yet, searching", "episode_id", episodeID, "code", ep.Code())
	s, all, wanted, err := loadEpisodes(ctx, st, ep.SeriesID, []int64{episodeID})
	if err != nil {
		return false, err
	}
	_, err = m.search(ctx, st, s, all, wanted, true)
	return err == nil, err
}

// dueForSearch keeps the episodes that some enabled searcher hasn't answered about within
// searchers.results_ttl. Until then the saved candidates are what a search would find, so
// searching again only costs the indexer a request. Searchers answer, and fail, independently,
// so one that hasn't answered lately makes the episode due even if another just did.
//
// That's exact with one searcher. With several it errs toward searching: the dispatcher stops
// asking later searchers about an episode an earlier one satisfied, so they never answer and
// the episode stays due.
func dueForSearch(ctx context.Context, st store.Store, cfg config.Root, eps []*tv.Episode, now time.Time) ([]*tv.Episode, error) {
	ttl := cfg.Searchers.ResultsTTL
	// With no searchers enabled nothing is fresh, and the search itself is what says why it
	// can't happen.
	if ttl <= 0 || len(eps) == 0 || len(cfg.Searchers.Enabled) == 0 {
		return eps, nil
	}
	ids := make([]int64, len(eps))
	for i, e := range eps {
		ids[i] = e.ID
	}
	searched, err := st.SearchedAt(ctx, ids)
	if err != nil {
		return nil, err
	}
	var due []*tv.Episode
	for _, e := range eps {
		for _, name := range cfg.Searchers.Enabled {
			if at, ok := searched[e.ID][name]; !ok || now.Sub(at) >= ttl {
				due = append(due, e)
				break
			}
		}
	}
	return due, nil
}

// search searches for some of a series' episodes, given all of them for context, and saves
// what's found when save is set.
func (m *Manager) search(ctx context.Context, st store.Store, s *tv.Series, all, wanted []*tv.Episode,
	save bool) (SearchResult, error) {
	cfg := m.config(ctx)
	searchers, err := m.searchers(cfg)
	if err != nil {
		return SearchResult{}, err
	}
	scoring, err := search.NewScoring(cfg.Scoring)
	if err != nil {
		return SearchResult{}, err
	}

	req := search.Request{Series: seriesRef(s, all, cfg), Episodes: episodeRefs(wanted)}

	log.Info("searching", "series", s.Name, "episodes", len(req.Episodes))
	started := time.Now()
	res, err := search.Search(ctx, searchers, req, scoring)
	if err != nil {
		return SearchResult{Result: res}, err
	}
	found := 0
	for _, list := range res.Ranked {
		found += len(list)
	}
	log.Info("search finished", "series", s.Name, "candidates", found, "elapsed", time.Since(started).Round(time.Millisecond))
	out := SearchResult{Result: res}
	if !save {
		return out, nil
	}
	saved, err := st.ReplaceCandidates(ctx, candidateSets(res))
	if err != nil {
		return out, err
	}
	m.publishSeries(s.ID)
	m.publishQueue()
	log.Info("candidates saved", "series", s.Name, "inserted", saved.Inserted, "updated", saved.Updated,
		"unavailable", saved.Unavailable, "deleted", saved.Deleted)
	out.Saved = &saved
	return out, nil
}

// seriesRef is what searching and ranking need to know about a series, given all its
// episodes.
func seriesRef(s *tv.Series, all []*tv.Episode, cfg config.Root) search.SeriesRef {
	audio, original := s.AudioLanguages(cfg.Misc.Audio, cfg.Misc.Language)
	return search.SeriesRef{
		AltTitles:    s.AltTitleNames(),
		Name:         s.Name,
		SearchString: s.SearchString,
		Runtime:      s.Runtime,
		Resolutions:  s.Resolutions,
		DynamicRange: s.DynamicRange,
		Audio:        audio,
		Original:     original,
		Identifier:   s.Identifier,
		Absolute:     search.UsesAbsolute(s.Identifier, s.Genres, all),
		LastEpisode:  search.LastEpisodes(all),
	}
}

// episodeRefs are episodes as searching takes them.
func episodeRefs(eps []*tv.Episode) []search.EpisodeRef {
	out := make([]search.EpisodeRef, len(eps))
	for i, e := range eps {
		out[i] = search.EpisodeRef{ID: e.ID, Season: e.Season, Episode: e.Episode, Absolute: e.AbsoluteNumber,
			Name: e.Name, Airdate: e.Airdate}
	}
	return out
}

// candidateSets turns a search result into what the store records: for every episode each
// searcher answered about, everything it found, which may be nothing. Episodes a searcher
// wasn't asked about, or failed on, get no set, since that says nothing about what vanished.
func candidateSets(res search.Result) []store.CandidateSet {
	var sets []store.CandidateSet
	for name, ids := range res.Asked {
		for _, id := range ids {
			set := store.CandidateSet{EpisodeID: id, Searcher: name}
			for _, c := range res.Ranked[id] {
				if c.Searcher == name {
					set.Candidates = append(set.Candidates, c.Candidate)
				}
			}
			sets = append(sets, set)
		}
	}
	return sets
}

// searchClient is the HTTP client searches share, built once so a run of searches reuses its
// connections. What it captures (proxy, bind address, retries) takes a restart to change in a
// long-running process.
func (m *Manager) searchClient(cfg config.Root) (*http.Client, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.searchHTTP == nil {
		client, err := m.client(cfg, purposeSearch)
		if err != nil {
			return nil, err
		}
		m.searchHTTP = client
	}
	return m.searchHTTP, nil
}

// searchers builds the enabled searchers in configured order, sharing one client.
func (m *Manager) searchers(cfg config.Root) ([]search.Searcher, error) {
	if len(cfg.Searchers.Enabled) == 0 {
		return nil, configErrorf("no searchers are enabled (searchers.enabled)")
	}
	client, err := m.searchClient(cfg)
	if err != nil {
		return nil, err
	}
	var out []search.Searcher
	for _, name := range cfg.Searchers.Enabled {
		switch name {
		case search.EasynewsName:
			e, err := search.NewEasynews(client, cfg.Searchers.Easynews)
			if err != nil {
				return nil, configErrorf("%w", err)
			}
			out = append(out, e)
		default:
			return nil, configErrorf("searchers.enabled: %q is not a searcher (want easynews)", name)
		}
	}
	return out, nil
}

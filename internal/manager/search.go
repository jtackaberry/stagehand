package manager

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.urandom.ca/stagehand/internal/config"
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
func (m *Manager) Search(req SearchRequest) *task.Future[SearchResult] {
	ids := slices.Clone(req.EpisodeIDs)
	slices.Sort(ids)
	ids = slices.Compact(ids)
	// Save is part of the key: a search that saves mustn't be satisfied by joining one that
	// doesn't, and the reverse would write candidates its caller didn't ask for.
	parts := make([]string, len(ids))
	for i, id := range ids {
		parts[i] = strconv.FormatInt(id, 10)
	}
	key := fmt.Sprintf("series:%d:episodes:%s:save:%t", req.SeriesID, strings.Join(parts, ","), req.Save)
	return task.Start(m.tasks, task.KindSearch, key, func(ctx context.Context, em task.Emitter) (SearchResult, error) {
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
// directly rather than starting another.
func (m *Manager) searchForDownload(ctx context.Context, episodeID int64) error {
	st, err := m.store()
	if err != nil {
		return err
	}
	ep, err := st.Episode(ctx, episodeID)
	if err != nil {
		return err
	}
	s, all, wanted, err := loadEpisodes(ctx, st, ep.SeriesID, []int64{episodeID})
	if err != nil {
		return err
	}
	_, err = m.search(ctx, st, s, all, wanted, true)
	return err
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

	audio, original := s.AudioLanguages(cfg.Misc.Audio, cfg.Misc.Language)
	req := search.Request{Series: search.SeriesRef{
		Name:         s.Name,
		SearchString: s.SearchString,
		Runtime:      s.Runtime,
		Quality:      s.Quality,
		Audio:        audio,
		Original:     original,
		Identifier:   s.Identifier,
		Absolute:     search.UsesAbsolute(s.Identifier, s.Genres, all),
		LastEpisode:  search.LastEpisodes(all),
	}}
	for _, e := range wanted {
		req.Episodes = append(req.Episodes, search.EpisodeRef{
			ID: e.ID, Season: e.Season, Episode: e.Episode, Absolute: e.AbsoluteNumber,
			Name: e.Name, Airdate: e.Airdate,
		})
	}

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
	log.Info("candidates saved", "series", s.Name, "inserted", saved.Inserted, "updated", saved.Updated,
		"unavailable", saved.Unavailable, "deleted", saved.Deleted)
	out.Saved = &saved
	return out, nil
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

// searchers builds the enabled searchers in configured order, sharing one client.
func (m *Manager) searchers(cfg config.Root) ([]search.Searcher, error) {
	if len(cfg.Searchers.Enabled) == 0 {
		return nil, configErrorf("no searchers are enabled (searchers.enabled)")
	}
	client, err := m.client(cfg, purposeSearch)
	if err != nil {
		return nil, err
	}
	var out []search.Searcher
	for _, name := range cfg.Searchers.Enabled {
		switch name {
		case search.EasynewsName:
			e, err := search.NewEasynews(client, cfg.Searchers.Easynews)
			if err != nil {
				return nil, configErrorf("%v", err)
			}
			out = append(out, e)
		default:
			return nil, configErrorf("searchers.enabled: %q is not a searcher (want easynews)", name)
		}
	}
	return out, nil
}

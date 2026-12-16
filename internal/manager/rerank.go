package manager

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"

	"go.urandom.ca/stagehand/internal/log"
	"go.urandom.ca/stagehand/internal/search"
	"go.urandom.ca/stagehand/internal/store"
	"go.urandom.ca/stagehand/internal/tv"
)

// RerankStored ranks every stored candidate again when the stored scores were packed in an
// older layout than this build's (search.ScoreLayout). Candidates are chosen by comparing
// packed scores, so a mix of layouts would choose by accident. It's cheap when nothing needs
// doing (one settings read), and does nothing without a database.
//
// Each candidate is scored from what's stored about it and its series as the series is now,
// with no search; see search.Scoring.Rescore. Two processes doing it at once is harmless: both
// write the same scores.
func (m *Manager) RerankStored(ctx context.Context) error {
	st, err := m.store()
	if errors.Is(err, store.ErrNotInitialized) {
		return nil
	} else if err != nil {
		return err
	}
	from := 0
	if raw, ok, err := st.Setting(ctx, store.ScoreLayoutKey); err != nil {
		return err
	} else if ok {
		if err := json.Unmarshal(raw, &from); err != nil {
			log.Warn("stored score layout unreadable, re-ranking", "value", string(raw), "error", err)
		}
	}
	if from >= search.ScoreLayout {
		return nil
	}
	all, err := st.ListSeries(ctx)
	if err != nil {
		return err
	}
	var scores []store.CandidateScore
	for _, s := range all {
		got, err := m.rescoreSeries(ctx, st, s)
		if err != nil {
			return err
		}
		scores = append(scores, got...)
	}
	refused, disqualified := 0, 0
	for _, c := range scores {
		if c.Refused != "" {
			refused++
		}
		if c.Disqualified {
			disqualified++
		}
	}
	if err := st.RescoreCandidates(ctx, scores); err != nil {
		return err
	}
	// Recorded last, so an interrupted re-rank runs again in full next time.
	if err := st.SetSetting(ctx, store.ScoreLayoutKey, json.RawMessage(strconv.Itoa(search.ScoreLayout))); err != nil {
		return err
	}
	log.Info("stored candidates re-ranked for a new score layout", "from", from, "to", search.ScoreLayout,
		"candidates", len(scores), "refused", refused, "disqualified", disqualified)
	m.publishQueue()
	return nil
}

// RerankSeries ranks a series' stored candidates again from what's stored, for a change to
// its settings that alters how they rank (resolutions, dynamic range, audio) but not what a
// search would match. Every episode's are, wanted or not: the check the change asks for only
// searches wanted ones, and a had or ignored episode's versions should say at once what the
// series now accepts.
func (m *Manager) RerankSeries(ctx context.Context, seriesID int64) error {
	st, err := m.store()
	if err != nil {
		return err
	}
	s, err := st.Series(ctx, seriesID)
	if err != nil {
		return err
	}
	scores, err := m.rescoreSeries(ctx, st, s)
	if err != nil {
		return err
	}
	if err := st.RescoreCandidates(ctx, scores); err != nil {
		return err
	}
	log.Debug("stored candidates re-ranked for changed settings", "series", s.Name, "candidates", len(scores))
	m.publishSeries(seriesID)
	m.publishQueue()
	return nil
}

// rescoreSeries scores every stored candidate of a series' episodes again, as the series is
// now. See search.Scoring.Rescore.
func (m *Manager) rescoreSeries(ctx context.Context, st store.Store, s *tv.Series) ([]store.CandidateScore, error) {
	cfg := m.config(ctx)
	scoring, err := search.NewScoring(cfg.Scoring)
	if err != nil {
		return nil, err
	}
	eps, err := st.ListEpisodes(ctx, store.EpisodeFilter{SeriesID: &s.ID})
	if err != nil {
		return nil, err
	}
	ref, refs := seriesRef(s, eps, cfg), episodeRefs(eps)
	var scores []store.CandidateScore
	for _, e := range eps {
		cands, err := st.ListCandidates(ctx, e.ID)
		if err != nil {
			return nil, err
		}
		for _, c := range cands {
			sc := scoring.Rescore(*c, ref, refs)
			detail, err := json.Marshal(sc)
			if err != nil {
				return nil, fmt.Errorf("candidate %d: %w", c.ID, err)
			}
			scores = append(scores, store.CandidateScore{ID: c.ID, Score: sc.Pack(), Detail: detail,
				Disqualified: sc.Disqualified != "", Refused: sc.Refused})
		}
	}
	return scores, nil
}

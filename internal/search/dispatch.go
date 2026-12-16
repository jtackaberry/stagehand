package search

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"go.urandom.ca/stagehand/internal/log"
	"go.urandom.ca/stagehand/internal/tv"
)

// Result is what a search found.
type Result struct {
	// Ranked holds each episode's candidates, best first. Episodes nothing was found for are
	// absent.
	Ranked map[int64][]Scored
	// Asked lists, per searcher, the episodes it was asked about and answered for. Only these
	// (episode, searcher) pairs say anything about which candidates have vanished: a searcher
	// that wasn't asked, or that failed, said nothing.
	Asked map[string][]int64
	// Failed holds the searchers that failed, and why.
	Failed map[string]error
}

// Search asks each searcher in turn about the episodes no earlier one satisfied, then ranks
// everything found.
//
// An episode is satisfied once it has a candidate that can be had without the user choosing
// it: not disqualified, refused or a possible match. Later searchers
// aren't asked about it, which is what makes the order of searchers a priority. A searcher
// that fails is skipped. The search only fails if every searcher asked did, or the context
// ended.
func Search(ctx context.Context, searchers []Searcher, req Request, sc *Scoring) (Result, error) {
	req = prepare(req, sc)
	res := Result{Asked: make(map[string][]int64), Failed: make(map[string]error)}

	var pool []Matched
	// An episode with nothing to search by (a daily show's episode without an airdate) isn't
	// asked about at all. Counting it as asked would tell the store its candidates had all
	// vanished.
	remaining := slices.DeleteFunc(slices.Clone(req.Episodes), func(e EpisodeRef) bool {
		if len(e.Aliases) == 0 {
			log.Debug("episode has nothing to search by, skipping", "series", req.Series.Name, "episode_id", e.ID)
			return true
		}
		return false
	})
	for _, s := range searchers {
		if len(remaining) == 0 {
			break
		}
		name := s.Name()
		sub := req
		sub.Episodes = remaining
		started := time.Now()
		cands, err := s.Search(ctx, sub)
		if ctx.Err() != nil {
			return res, ctx.Err()
		}
		if err != nil {
			log.Warn("searcher failed", "searcher", name, "series", req.Series.Name, "error", err)
			res.Failed[name] = err
			continue
		}
		res.Asked[name] = ids(remaining)
		matched := matchAll(name, req.Series, remaining, cands)
		pool = append(pool, matched...)
		log.Debug("searcher answered", "searcher", name, "series", req.Series.Name, "episodes", len(remaining),
			"results", len(cands), "matched", len(matched), "elapsed", time.Since(started).Round(time.Millisecond))

		// An episode found only as possible matches is still asked of the next searcher, since
		// nothing it has would download without the user.
		ranked := Rank(pool, req, sc)
		remaining = slices.DeleteFunc(slices.Clone(remaining), func(e EpisodeRef) bool {
			return slices.ContainsFunc(ranked[e.ID], func(s Scored) bool { return !s.Disqualified && !s.NeedsChoice() })
		})
		if len(remaining) > 0 {
			log.Debug("episodes left for the next searcher", "series", req.Series.Name, "episodes", len(remaining))
		}
	}
	if len(res.Asked) == 0 && len(res.Failed) > 0 {
		return res, fmt.Errorf("search: every searcher failed: %w", errors.Join(mapValues(res.Failed)...))
	}
	res.Ranked = Rank(pool, req, sc)
	return res, nil
}

// prepare fills in what the dispatcher computes: aliases, the size floor and the date floor.
func prepare(req Request, sc *Scoring) Request {
	req.Series.Runtime = runtimeOr(req.Series.Runtime)
	req.MinSize = sc.MinSize(req.Series.Resolutions, req.Series.Runtime)
	req.Episodes = slices.Clone(req.Episodes)
	req.NotBefore = time.Time{}
	for i := range req.Episodes {
		e := &req.Episodes[i]
		e.Aliases = Aliases(req.Series, *e)
		if floor := episodeFloor(*e, time.Time{}); !floor.IsZero() && (req.NotBefore.IsZero() || floor.Before(req.NotBefore)) {
			req.NotBefore = floor
		}
	}
	return req
}

// matchAll works out which episodes each candidate holds, dropping those that hold none.
//
// A searcher that knows which episode a result is for may say so. That's trusted if it's an
// episode it was asked about, though matching still runs for what ranking needs to know. An id
// it wasn't asked about is a bug in the searcher, and believing it would put a file on the
// wrong episode.
func matchAll(searcher string, series SeriesRef, eps []EpisodeRef, cands []tv.Candidate) []Matched {
	var out []Matched
	for _, c := range cands {
		c.Searcher = searcher
		m, ok := MatchCandidate(series, eps, c)
		if c.EpisodeID != 0 {
			if !slices.ContainsFunc(eps, func(e EpisodeRef) bool { return e.ID == c.EpisodeID }) {
				log.Warn("searcher named an episode it wasn't asked about, dropping the result",
					"searcher", searcher, "episode_id", c.EpisodeID, "filename", c.Filename)
				continue
			}
			if !ok {
				m = Match{Span: 1}
			}
			m.Episodes = []int64{c.EpisodeID}
			ok = true
		}
		if !ok {
			log.Trace("result matches no requested episode", "searcher", searcher, "filename", c.Filename, "subject", c.Subject)
			continue
		}
		if m.Possible {
			log.Info("result is a possible match", "searcher", searcher, "filename", c.Filename,
				"episodes", codes(eps, m.Episodes), "by", matchedBy(m), "extra", strings.Join(m.Extra, " "))
		} else {
			log.Info("result matches", "searcher", searcher, "filename", c.Filename, "episodes", codes(eps, m.Episodes),
				"by", matchedBy(m))
		}
		out = append(out, Matched{Candidate: c, Match: m})
	}
	return out
}

// codes names the matched episodes for logging.
func codes(eps []EpisodeRef, ids []int64) []string {
	var out []string
	for _, e := range eps {
		if slices.Contains(ids, e.ID) {
			out = append(out, tv.FormatCode(e.Season, e.Episode))
		}
	}
	return out
}

func matchedBy(m Match) string {
	if m.ByFilename {
		return "filename"
	}
	return "subject"
}

func ids(eps []EpisodeRef) []int64 {
	out := make([]int64, len(eps))
	for i, e := range eps {
		out[i] = e.ID
	}
	return out
}

func mapValues(m map[string]error) []error {
	var out []error
	for _, v := range m {
		out = append(out, v)
	}
	return out
}

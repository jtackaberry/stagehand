// Package search finds candidate files for wanted episodes and ranks them.
//
// Searchers do the I/O. Everything after them, matching results to episodes and ranking them,
// is pure, so it can be tested exhaustively against real release names.
package search

import (
	"context"
	"slices"
	"strings"
	"time"

	"go.urandom.ca/stagehand/internal/tv"
)

// Searcher asks one index for files.
type Searcher interface {
	Name() string
	Search(ctx context.Context, req Request) ([]tv.Candidate, error)
}

// Request is one series' episodes to search for.
type Request struct {
	Series   SeriesRef
	Episodes []EpisodeRef

	// MinSize is the smallest file worth asking for, in bytes. Searchers pass it to the index if
	// it can filter by size, and ranking applies the precise per-resolution floor afterwards.
	MinSize int64

	// NotBefore is the earliest post date worth considering. Zero means no floor.
	NotBefore time.Time
}

// SeriesRef is what searching needs to know about a series.
type SeriesRef struct {
	Name string
	// SearchString is the user's own spellings of the title, comma-separated. When set, they
	// replace Name for querying, and are accepted alongside it for matching; see Spellings.
	SearchString string
	// AltTitles are the providers' other titles for the series. Matching accepts them under
	// the title rule, but they're never queried.
	AltTitles []string
	// Runtime is in minutes.
	Runtime int
	// Resolutions are the series' accepted resolutions, most preferred first. Empty accepts any.
	Resolutions tv.Resolutions
	// DynamicRange is the series' accepted dynamic ranges, most preferred first. Empty accepts any.
	DynamicRange tv.DynamicRanges
	// Audio is the acceptable audio languages as ISO 639-2/T codes, most preferred first.
	Audio []string
	// Original is the language the series was made in, which an untagged release is taken
	// to be. Empty when unknown.
	Original   string
	Identifier tv.Identifier
	// Absolute enables absolute-number aliases and matching.
	Absolute bool
	// LastEpisode is the highest episode number in each season, which tells an absolute
	// number in a season code ("S13E1050") from a real one.
	LastEpisode map[int]int
}

// Spellings are the user's own spellings of the title, from SearchString.
func (s SeriesRef) Spellings() []string {
	var out []string
	for _, part := range strings.Split(s.SearchString, ",") {
		if part = strings.TrimSpace(part); part != "" {
			out = append(out, part)
		}
	}
	return out
}

// QueryTitles are the titles a searcher queries under: the user's spellings if there are any,
// otherwise the name. A spelling is often there to widen a query the name makes too narrow
// ("frieren" for "Frieren: Beyond Journey's End"), or to narrow one it makes too vague.
func (s SeriesRef) QueryTitles() []string {
	if sp := s.Spellings(); len(sp) > 0 {
		return sp
	}
	return []string{s.Name}
}

// MatchTitles are the titles a release name may use: the name and every spelling, each held
// to the same title rule. The name always counts, so a shorter spelling widens matching
// ("Frieren - S01E05") without losing the releases that spell the title out in full.
func (s SeriesRef) MatchTitles() []string {
	return append([]string{s.Name}, s.Spellings()...)
}

// EpisodeRef is what searching needs to know about an episode.
type EpisodeRef struct {
	// ID is the episode's local id.
	ID       int64
	Season   int
	Episode  int
	Absolute int    // 0 when unknown
	Name     string // the episode's title
	Airdate  string // YYYY-MM-DD, empty when unknown

	// Aliases are the strings the episode may be posted under, for building queries.
	Aliases []string
}

// LastEpisodes returns the highest episode number in each season.
func LastEpisodes(eps []*tv.Episode) map[int]int {
	last := make(map[int]int)
	for _, e := range eps {
		last[e.Season] = max(last[e.Season], e.Episode)
	}
	return last
}

// UsesAbsolute reports whether a series' episodes should be searched and matched by absolute
// number. A bare number in a release name is a weak signal, and a query for one ("02") is
// noisy enough to fill a results page, so it's only used where releases are numbered that way:
// anime, and only when its episodes have absolute numbers at all. Providers publish absolute
// numbers for plenty of shows nobody releases that way, so having them isn't enough.
func UsesAbsolute(identifier tv.Identifier, genres []string, eps []*tv.Episode) bool {
	if identifier == tv.IdentifierDate {
		return false
	}
	if !slices.ContainsFunc(genres, func(g string) bool { return strings.EqualFold(g, "anime") }) {
		return false
	}
	return slices.ContainsFunc(eps, func(e *tv.Episode) bool { return e.AbsoluteNumber > 0 })
}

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
	// SearchString replaces Name for both querying and title matching.
	SearchString string
	// Runtime is in minutes.
	Runtime    int
	Quality    tv.Quality
	Language   string
	Identifier tv.Identifier
	// Absolute enables absolute-number aliases and matching.
	Absolute bool
	// LastEpisode is the highest episode number in each season, which tells an absolute
	// number in a season code ("S13E1050") from a real one.
	LastEpisode map[int]int
}

// Title is the name the series is searched and matched under.
func (s SeriesRef) Title() string {
	if s.SearchString != "" {
		return s.SearchString
	}
	return s.Name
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

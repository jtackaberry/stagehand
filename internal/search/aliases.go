package search

import (
	"fmt"
	"strings"

	"go.urandom.ca/stagehand/internal/tv"
)

// Aliases returns the strings an episode may be posted under, for searchers to build queries
// from. Matching doesn't use them: it parses release names instead, so a broad query costs
// nothing in accuracy.
//
// The episode code forms are fixed rather than taken from the naming config, which is a
// template for naming files and can render anything.
func Aliases(s SeriesRef, e EpisodeRef) []string {
	var aliases []string
	if s.Identifier != tv.IdentifierDate {
		aliases = append(aliases,
			tv.FormatCode(e.Season, e.Episode),
			fmt.Sprintf("%dx%02d", e.Season, e.Episode))
	}
	if e.Airdate != "" {
		aliases = append(aliases, e.Airdate, strings.ReplaceAll(e.Airdate, "-", "."))
	}
	if s.Absolute && s.Identifier != tv.IdentifierDate && e.Absolute > 0 {
		aliases = append(aliases, fmt.Sprintf("%03d", e.Absolute))
	}
	return aliases
}

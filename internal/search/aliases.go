package search

import (
	"fmt"
	"strings"

	"go.urandom.ca/stagehand/internal/tv"
)

// Aliases returns the phrases an episode may be posted under, for searchers to build queries
// from. Matching doesn't use them: it parses release names instead, so a query that brings back
// extra results costs nothing in accuracy. One date form is enough, since index searches
// treat a quoted phrase as insensitive to separators: 2024.03.05 finds 2024-03-05 too.
//
// The code form is fixed rather than taken from the naming config, which is a template for
// naming files and can render anything.
func Aliases(s SeriesRef, e EpisodeRef) []string {
	if s.Identifier == tv.IdentifierDate {
		if e.Airdate == "" {
			return nil
		}
		return []string{strings.ReplaceAll(e.Airdate, "-", ".")}
	}
	aliases := []string{tv.FormatCode(e.Season, e.Episode), fmt.Sprintf("%dx%02d", e.Season, e.Episode)}
	if s.Absolute && e.Absolute > 0 {
		// Two digits at least, since that's how short anime runs number theirs ("- 05").
		aliases = append(aliases, fmt.Sprintf("%02d", e.Absolute))
	}
	return aliases
}

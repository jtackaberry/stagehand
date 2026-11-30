package search

import (
	"fmt"
	"strings"

	"go.urandom.ca/stagehand/internal/tv"
)

// Aliases returns the phrases an episode may be posted under, one search query each. Matching
// doesn't use them: it parses release names instead.
//
// Each alias is its own query because index searches treat alternation loosely: asking for
// "s01e02|s01e03" returns anything mentioning any of the pieces, and a batch of ten episodes
// fills a 500-result page with other seasons. A single quoted phrase comes back tight, and
// it's insensitive to separators, so one date form finds 2024.03.05 and 2024-03-05 alike.
// NxNN isn't asked for at all, since it's rare enough that a query for it is usually wasted,
// though matching still reads it.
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
	aliases := []string{tv.FormatCode(e.Season, e.Episode)}
	if s.Absolute && e.Absolute > 0 {
		// Two digits at least, since that's how short anime runs number theirs ("- 05").
		aliases = append(aliases, fmt.Sprintf("%02d", e.Absolute))
	}
	return aliases
}

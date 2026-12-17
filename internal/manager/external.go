package manager

import (
	"regexp"

	"go.urandom.ca/stagehand/internal/store"
	"go.urandom.ca/stagehand/internal/tv"
)

// ExternalIDs are a series' ids in the catalogues the UI links to. An id is empty when nothing
// knows one.
type ExternalIDs struct {
	// IMDb is the title id, "tt" and digits.
	IMDb string
	// TheTVDB is the series id, digits.
	TheTVDB string
}

var (
	imdbIDPattern    = regexp.MustCompile(`^tt\d+$`)
	theTVDBIDPattern = regexp.MustCompile(`^\d+$`)
)

// externalIDs works out a series' ids in other catalogues. What the series itself carries
// wins: its own TheTVDB id if TheTVDB is one of its providers, and the IMDb id the providers
// merged into it. Failing that, a provider's cross-reference does, the preferred provider's
// first. A value that isn't shaped like an id is passed over, since it ends up in a URL.
func externalIDs(s *tv.Series, refs []store.SeriesRef) ExternalIDs {
	var out ExternalIDs
	if id := s.Providers["thetvdb"]; theTVDBIDPattern.MatchString(id) {
		out.TheTVDB = id
	}
	if imdbIDPattern.MatchString(s.IMDBID) {
		out.IMDb = s.IMDBID
	}
	pick := func(kind tv.RefKind, valid *regexp.Regexp) string {
		best := ""
		for _, r := range refs {
			if r.Kind != kind || !valid.MatchString(r.Value) {
				continue
			}
			if r.Provider == s.Preferred {
				return r.Value
			}
			if best == "" {
				best = r.Value
			}
		}
		return best
	}
	if out.TheTVDB == "" {
		out.TheTVDB = pick(tv.RefKindTheTVDB, theTVDBIDPattern)
	}
	if out.IMDb == "" {
		out.IMDb = pick(tv.RefKindIMDB, imdbIDPattern)
	}
	return out
}

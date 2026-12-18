package library

import (
	"slices"
	"strconv"
	"strings"

	"go.urandom.ca/stagehand/internal/provider"
	"go.urandom.ca/stagehand/internal/tv"
)

// UserRange is the resolutions and dynamic range the user wants a new series to start from.
type UserRange struct {
	Resolutions  tv.Resolutions
	DynamicRange tv.DynamicRanges
}

// BuiltinRange is what a new series starts from when nothing says otherwise, the same as the
// configuration's own defaults. Dynamic range follows the user's display and not the series,
// since accepting a format that never turns up costs nothing, and refusing one that does
// (a Dolby Vision Blu-ray) loses the best version.
func BuiltinRange() UserRange {
	return UserRange{
		Resolutions:  tv.Resolutions{tv.ResolutionUHD, tv.ResolutionHD},
		DynamicRange: slices.Clone(tv.AllDynamicRanges),
	}
}

// RangeDefaults are the resolutions and dynamic range a new subscription starts with when the
// user doesn't choose. Rule says what was changed from the user's own defaults and why, so a
// wrong guess is easy to spot, and is empty when nothing was.
type RangeDefaults struct {
	Resolutions  tv.Resolutions
	DynamicRange tv.DynamicRanges
	Rule         string
}

// unscripted are the kinds of programme that are rarely released in 4K whatever their network,
// by genre (or TVmaze type, which the provider folds into genres) or by TheTVDB format tag,
// and what the rule calls them.
var unscripted = []struct{ genre, kind string }{
	{"talk show", "talk shows"},
	{"late night", "late-night shows"},
	{"news", "news shows"},
	{"reality", "reality series"},
	{"game show", "game shows"},
}

// DefaultRange works out a new subscription's resolutions and dynamic range from the user's
// defaults and what one provider says about the series. The dynamic range is the user's,
// untouched. The resolutions are theirs with two adjustments, for the two kinds of series
// where the usual choice is known to be wrong:
//
//   - SD is added, at the end, to a series that premiered before 2000, which is often only
//     available in SD. So is SDR, when that's missing too, since it predates HDR.
//   - UHD is left out for talk, news, reality and game shows, which are rarely in 4K and
//     whose upscales aren't worth accepting. Not when that would leave nothing to accept.
//
// Only the provider the series is being added from is consulted, so the Add series form and
// the command line, given the same series, always agree.
func DefaultRange(user UserRange, s *provider.Series) RangeDefaults {
	out := RangeDefaults{Resolutions: slices.Clone(user.Resolutions), DynamicRange: slices.Clone(user.DynamicRange)}
	var notes []string
	kinds := slices.Concat(s.Genres, s.Formats)
	for _, u := range unscripted {
		if !slices.ContainsFunc(kinds, func(k string) bool { return strings.EqualFold(k, u.genre) }) {
			continue
		}
		if i := slices.Index(out.Resolutions, tv.ResolutionUHD); i >= 0 && len(out.Resolutions) > 1 {
			out.Resolutions = slices.Delete(out.Resolutions, i, i+1)
			notes = append(notes, "UHD excluded: "+u.kind+" rarely come in 4K")
		}
		break
	}
	// SD goes on after UHD is dropped, so a list of UHD alone keeps it, however old the series.
	if year := startYear(s.Started); year > 0 && year < 2000 && !slices.Contains(out.Resolutions, tv.ResolutionSD) {
		out.Resolutions = append(out.Resolutions, tv.ResolutionSD)
		// What's only in SD is in SDR, and a list that left SDR out would refuse all of it.
		if !slices.Contains(out.DynamicRange, tv.DynamicRangeSDR) {
			out.DynamicRange = append(out.DynamicRange, tv.DynamicRangeSDR)
			notes = append(notes, "SD/SDR added: older shows usually only in SD")
		} else {
			notes = append(notes, "SD added: older shows usually only in SD")
		}
	}
	out.Rule = strings.Join(notes, ". ")
	return out
}

// startYear is the year of a YYYY-MM-DD date, 0 when there isn't one.
func startYear(started string) int {
	if len(started) < 4 {
		return 0
	}
	year, err := strconv.Atoi(started[:4])
	if err != nil {
		return 0
	}
	return year
}

package library

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	"go.urandom.ca/stagehand/internal/provider"
	"go.urandom.ca/stagehand/internal/tv"
)

// RangeDefaults are the resolutions and dynamic range a new subscription starts with when the
// user doesn't choose, and Rule says in a phrase which kind of series earned them ("a
// streaming original from 2022"), so a wrong guess is easy to spot.
type RangeDefaults struct {
	Resolutions  tv.Resolutions
	DynamicRange tv.DynamicRanges
	Rule         string
}

// unscripted are the kinds of programme that are made and released in HD and SDR whatever
// their network, by genre (or TVmaze type, which the provider folds into genres) or by
// TheTVDB format tag, and what the rule calls each.
var unscripted = []struct{ genre, rule string }{
	{"talk show", "a talk show"},
	{"late night", "a late-night show"},
	{"news", "a news show"},
	{"reality", "a reality series"},
	{"game show", "a game show"},
}

// DefaultRange works out a new subscription's resolutions and dynamic range from what one
// provider says about the series. Neither provider records how a series was made, so this
// guesses from what correlates: the kind of programme, when it started, and where it first
// aired. The first rule that matches wins.
//
// Only the provider the series is being added from is consulted, so the Add series form and
// the command line, given the same series, always agree.
func DefaultRange(s *provider.Series) RangeDefaults {
	kinds := slices.Concat(s.Genres, s.Formats)
	for _, u := range unscripted {
		if slices.ContainsFunc(kinds, func(k string) bool { return strings.EqualFold(k, u.genre) }) {
			return RangeDefaults{tv.Resolutions{tv.ResolutionHD}, tv.DynamicRanges{tv.DynamicRangeSDR}, u.rule}
		}
	}
	year := startYear(s.Started)
	switch {
	case year > 0 && year < 2000:
		return RangeDefaults{tv.Resolutions{tv.ResolutionHD, tv.ResolutionSD}, tv.DynamicRanges{tv.DynamicRangeSDR},
			fmt.Sprintf("a series from %d", year)}
	case year >= 2016 && s.Distribution == provider.DistributionStreaming:
		return RangeDefaults{tv.Resolutions{tv.ResolutionUHD, tv.ResolutionHD}, slices.Clone(tv.AllDynamicRanges),
			fmt.Sprintf("a streaming original from %d", year)}
	case year >= 2010 && s.Distribution == provider.DistributionPremium:
		return RangeDefaults{tv.Resolutions{tv.ResolutionUHD, tv.ResolutionHD},
			tv.DynamicRanges{tv.DynamicRangeHDR, tv.DynamicRangeSDR}, fmt.Sprintf("a premium cable series from %d", year)}
	}
	rule := "a series"
	if year > 0 {
		rule = fmt.Sprintf("a series from %d", year)
	}
	return RangeDefaults{tv.Resolutions{tv.ResolutionHD}, tv.DynamicRanges{tv.DynamicRangeSDR}, rule}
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

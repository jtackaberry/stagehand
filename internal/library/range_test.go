package library

import (
	"context"
	"testing"

	"go.urandom.ca/stagehand/internal/provider"
	"go.urandom.ca/stagehand/internal/tv"
)

// What a new series gets, for real series, from what each provider really said about them
// (genres and formats as the clients decode them). With the built-in defaults, every series
// gets them except the two kinds the rules adjust.
func TestDefaultRange(t *testing.T) {
	const (
		streaming = provider.DistributionStreaming
		premium   = provider.DistributionPremium
		other     = provider.DistributionOther

		def  = "UHD,HD"
		all  = "DV,HDR10+,HDR,SDR"
		none = ""
	)
	const olderSD = "SD added: older series are often only available in SD"
	for _, tc := range []struct {
		name                      string
		series                    provider.Series
		resolutions, dynamic, why string
	}{
		{"I Love Lucy", provider.Series{Started: "1951-10-15", Genres: []string{"family", "comedy"}, Distribution: other},
			"UHD,HD,SD", all, olderSD},
		{"Star Trek: The Next Generation", provider.Series{Started: "1987-09-28", Genres: []string{"science fiction", "drama"}},
			"UHD,HD,SD", all, olderSD},
		// Friends has a 4K Dolby Vision remaster, which nothing a provider says could predict,
		// so it's the user's defaults with SD, which is all that exists for most of the run.
		{"Friends", provider.Series{Started: "1994-09-22", Genres: []string{"comedy"},
			Formats: []string{"non-story-based comedy"}, Distribution: other}, "UHD,HD,SD", all, olderSD},
		// Where a show first aired no longer matters.
		{"Breaking Bad", provider.Series{Started: "2008-01-20", Genres: []string{"drama", "crime"}, Distribution: premium},
			def, all, none},
		{"Game of Thrones", provider.Series{Started: "2011-04-17", Genres: []string{"fantasy", "drama"},
			Formats: []string{"story-based drama"}, Distribution: premium}, def, all, none},
		{"The Office", provider.Series{Started: "2005-03-24", Genres: []string{"comedy"}, Distribution: other}, def, all, none},
		{"Severance", provider.Series{Started: "2022-02-18", Genres: []string{"drama"}, Distribution: streaming}, def, all, none},
		{"The Boys", provider.Series{Started: "2019-07-26", Genres: []string{"action"}, Distribution: streaming}, def, all, none},
		{"Dexter: Resurrection", provider.Series{Started: "2025-07-11", Genres: []string{"crime", "drama"}, Distribution: premium},
			def, all, none},
		{"Abbott Elementary", provider.Series{Started: "2021-12-07", Genres: []string{"comedy"},
			Formats: []string{"story-based comedy"}, Distribution: other}, def, all, none},
		{"no premiere date", provider.Series{Distribution: streaming}, def, all, none},
		{"The Daily Show", provider.Series{Started: "2023-01-17", Genres: []string{"comedy", "talk show"}, Distribution: other},
			"HD", all, "UHD left out: talk shows rarely come in 4K"},
		// Both adjustments apply to a series that is both old and unscripted. SD is added
		// to what's left.
		{"The Daily Show (1996)", provider.Series{Started: "1996-07-22", Genres: []string{"news", "comedy", "talk show"},
			Formats: []string{"late night"}, Distribution: other},
			"HD,SD", all, "UHD left out: talk shows rarely come in 4K. " + olderSD},
	} {
		got := DefaultRange(BuiltinRange(), &tc.series)
		if got.Resolutions.String() != tc.resolutions || got.DynamicRange.String() != tc.dynamic || got.Rule != tc.why {
			t.Errorf("%s: %s, %s (%s), want %s, %s (%s)", tc.name, got.Resolutions, got.DynamicRange, got.Rule,
				tc.resolutions, tc.dynamic, tc.why)
		}
	}
}

// The user's own lists are the starting point, in their order, and the adjustments work from
// them: UHD can only be left out if it's there and something else stays, and SD only goes on
// if it isn't there already.
func TestDefaultRangeFromUser(t *testing.T) {
	talk := provider.Series{Started: "2023-01-17", Genres: []string{"talk show"}}
	old := provider.Series{Started: "1975-01-01", Genres: []string{"drama"}}
	oldTalk := provider.Series{Started: "1975-01-01", Genres: []string{"talk show"}}
	user := func(res tv.Resolutions, dr ...tv.DynamicRange) UserRange {
		return UserRange{Resolutions: res, DynamicRange: dr}
	}
	for _, tc := range []struct {
		name         string
		user         UserRange
		series       provider.Series
		resolutions  string
		dynamic, why string
	}{
		{"no UHD, talk show unchanged", user(tv.Resolutions{tv.ResolutionHD}, tv.DynamicRangeSDR), talk, "HD", "SDR", ""},
		{"UHD alone, talk show keeps it", user(tv.Resolutions{tv.ResolutionUHD}, tv.DynamicRangeHDR, tv.DynamicRangeSDR), talk,
			"UHD", "HDR,SDR", ""},
		{"UHD alone, old talk show keeps it and gains SD", user(tv.Resolutions{tv.ResolutionUHD}, tv.DynamicRangeSDR), oldTalk,
			"UHD,SD", "SDR", "SD added: older series are often only available in SD"},
		{"order is kept", user(tv.Resolutions{tv.ResolutionHD, tv.ResolutionUHD}, tv.DynamicRangeSDR, tv.DynamicRangeHDR), talk,
			"HD", "SDR,HDR", "UHD left out: talk shows rarely come in 4K"},
		{"old series, no SDR: both added", user(tv.Resolutions{tv.ResolutionHD}, tv.DynamicRangeHDR), old,
			"HD,SD", "HDR,SDR", "SD added: older series are often only available in SD. SDR added: older series predate HDR"},
		{"SD already there, so SDR isn't added", user(tv.Resolutions{tv.ResolutionSD, tv.ResolutionHD}, tv.DynamicRangeHDR), old,
			"SD,HD", "HDR", ""},
		{"SD already there", user(tv.Resolutions{tv.ResolutionSD, tv.ResolutionHD}, tv.DynamicRangeSDR), old,
			"SD,HD", "SDR", ""},
	} {
		got := DefaultRange(tc.user, &tc.series)
		if got.Resolutions.String() != tc.resolutions || got.DynamicRange.String() != tc.dynamic || got.Rule != tc.why {
			t.Errorf("%s: %s, %s (%s), want %s, %s (%s)", tc.name, got.Resolutions, got.DynamicRange, got.Rule,
				tc.resolutions, tc.dynamic, tc.why)
		}
	}
}

// A series added without lists takes the user's defaults as they are when it's added, not as
// they were when the library was made, so saving new defaults reaches the next series.
func TestAddTakesCurrentDefaults(t *testing.T) {
	lib, fp, st := setup(t)
	ctx := context.Background()
	fp.series["1"] = show("1", "One")
	fp.series["2"] = show("2", "Two")
	user := UserRange{Resolutions: tv.Resolutions{tv.ResolutionHD}, DynamicRange: tv.DynamicRanges{tv.DynamicRangeHDR, tv.DynamicRangeSDR}}
	lib.opts.Defaults = func(context.Context) UserRange { return user }
	sid, err := lib.Add(AddRequest{Provider: "fake", ID: "1"}).Value(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if s, _ := st.Series(ctx, sid); s.Resolutions.String()+" "+s.DynamicRange.String() != "HD HDR,SDR" {
		t.Errorf("first series: %s %s, want HD HDR,SDR", s.Resolutions, s.DynamicRange)
	}
	user = UserRange{Resolutions: tv.Resolutions{tv.ResolutionUHD}, DynamicRange: tv.DynamicRanges{tv.DynamicRangeSDR}}
	sid, err = lib.Add(AddRequest{Provider: "fake", ID: "2"}).Value(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if s, _ := st.Series(ctx, sid); s.Resolutions.String()+" "+s.DynamicRange.String() != "UHD SDR" {
		t.Errorf("after the defaults changed: %s %s, want UHD SDR", s.Resolutions, s.DynamicRange)
	}
}

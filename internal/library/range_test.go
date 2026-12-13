package library

import (
	"testing"

	"go.urandom.ca/stagehand/internal/provider"
)

// The defaults for real series, from what each provider really said about them (genres and
// formats as the clients decode them). Where the rules are known to guess wrong, the case says
// so, so a change that fixes it shows up here as an improvement and not a regression.
func TestDefaultRange(t *testing.T) {
	const (
		streaming = provider.DistributionStreaming
		premium   = provider.DistributionPremium
		other     = provider.DistributionOther
	)
	for _, tc := range []struct {
		name                      string
		series                    provider.Series
		resolutions, dynamic, why string
	}{
		{"I Love Lucy", provider.Series{Started: "1951-10-15", Genres: []string{"family", "comedy"}, Distribution: other},
			"HD,SD", "SDR", "a series from 1951"},
		{"Star Trek: The Next Generation", provider.Series{Started: "1987-09-28", Genres: []string{"science fiction", "drama"}},
			"HD,SD", "SDR", "a series from 1987"},
		// Wrong: Friends has a 4K Dolby Vision remaster (HBO Max, 2024), which nothing a
		// provider says could predict.
		{"Friends", provider.Series{Started: "1994-09-22", Genres: []string{"comedy"},
			Formats: []string{"non-story-based comedy"}, Distribution: other},
			"HD,SD", "SDR", "a series from 1994"},
		// TheTVDB tags AMC as premium cable, which it isn't. The 2010 cutoff keeps Breaking Bad
		// clear of that mis-tag.
		{"Breaking Bad", provider.Series{Started: "2008-01-20", Genres: []string{"drama", "crime"}, Distribution: premium},
			"HD", "SDR", "a series from 2008"},
		{"Game of Thrones (TheTVDB)", provider.Series{Started: "2011-04-17", Genres: []string{"fantasy", "drama"},
			Formats: []string{"story-based drama"}, Distribution: premium},
			"UHD,HD", "HDR,SDR", "a premium cable series from 2011"},
		// TVmaze can't tell premium cable from any other network.
		{"Game of Thrones (TVmaze)", provider.Series{Started: "2011-04-17", Genres: []string{"drama"}, Distribution: other},
			"HD", "SDR", "a series from 2011"},
		{"The Office", provider.Series{Started: "2005-03-24", Genres: []string{"comedy"}, Distribution: other},
			"HD", "SDR", "a series from 2005"},
		{"Severance", provider.Series{Started: "2022-02-18", Genres: []string{"drama"}, Distribution: streaming},
			"UHD,HD", "DV,HDR10+,HDR,SDR", "a streaming original from 2022"},
		{"The Boys", provider.Series{Started: "2019-07-26", Genres: []string{"action"}, Distribution: streaming},
			"UHD,HD", "DV,HDR10+,HDR,SDR", "a streaming original from 2019"},
		{"Silo", provider.Series{Started: "2023-05-05", Genres: []string{"science fiction"}, Distribution: streaming},
			"UHD,HD", "DV,HDR10+,HDR,SDR", "a streaming original from 2023"},
		{"Stranger Things", provider.Series{Started: "2016-07-15", Genres: []string{"horror"}, Distribution: streaming},
			"UHD,HD", "DV,HDR10+,HDR,SDR", "a streaming original from 2016"},
		// The providers disagree: TVmaze lists Disney+ and no network, and TheTVDB names the
		// BBC with no Company Type.
		{"Doctor Who 2023 (TVmaze)", provider.Series{Started: "2023-11-25", Genres: []string{"drama"}, Distribution: streaming},
			"UHD,HD", "DV,HDR10+,HDR,SDR", "a streaming original from 2023"},
		{"Doctor Who 2023 (TheTVDB)", provider.Series{Started: "2024-05-11", Genres: []string{"science fiction"}},
			"HD", "SDR", "a series from 2024"},
		{"Abbott Elementary", provider.Series{Started: "2021-12-07", Genres: []string{"comedy"},
			Formats: []string{"story-based comedy"}, Distribution: other},
			"HD", "SDR", "a series from 2021"},
		// Talk show comes before the premiere year, which would otherwise give it SD too.
		{"The Daily Show (TheTVDB)", provider.Series{Started: "1996-07-22", Genres: []string{"news", "comedy", "talk show"},
			Formats: []string{"late night"}, Distribution: other},
			"HD", "SDR", "a talk show"},
		{"The Daily Show (TVmaze)", provider.Series{Started: "2023-01-17", Genres: []string{"comedy", "talk show"}, Distribution: other},
			"HD", "SDR", "a talk show"},
		{"no premiere date", provider.Series{Distribution: streaming}, "HD", "SDR", "a series"},
	} {
		got := DefaultRange(&tc.series)
		if got.Resolutions.String() != tc.resolutions || got.DynamicRange.String() != tc.dynamic || got.Rule != tc.why {
			t.Errorf("%s: %s, %s (%s), want %s, %s (%s)", tc.name, got.Resolutions, got.DynamicRange, got.Rule,
				tc.resolutions, tc.dynamic, tc.why)
		}
	}
}

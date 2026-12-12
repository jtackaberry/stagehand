package search

import (
	"slices"
	"strings"
	"testing"

	"go.urandom.ca/stagehand/internal/tv"
)

func TestMatchCandidate(t *testing.T) {
	ep := func(id int64, season, episode, absolute int, airdate string) EpisodeRef {
		return EpisodeRef{ID: id, Season: season, Episode: episode, Absolute: absolute, Airdate: airdate}
	}
	greys := SeriesRef{Name: "Grey's Anatomy"}
	greysEps := []EpisodeRef{ep(2, 1, 2, 0, ""), ep(3, 1, 3, 0, ""), ep(5, 1, 5, 0, "")}

	tests := []struct {
		name     string
		series   SeriesRef
		eps      []EpisodeRef
		filename string
		subject  string
		want     []int64
		span     int
		byName   bool
	}{
		{"plain", greys, greysEps, "Greys.Anatomy.S01E02.1080p.WEB-DL.DDP5.1.H.264-GRP.mkv", "", []int64{2}, 1, true},
		{"apostrophe kept", greys, greysEps, "Grey's Anatomy - S01E02 - Something.mkv", "", []int64{2}, 1, true},
		{"underscores", greys, greysEps, "Greys_Anatomy_S01E02_720p.mkv", "", []int64{2}, 1, true},
		{"title order matters", greys, greysEps, "Anatomy.Greys.S01E02.mkv", "", nil, 0, false},
		{"repack suffix", greys, greysEps, "Greys.Anatomy.s01e02v2.mkv", "", []int64{2}, 1, true},
		{"split season and episode", greys, greysEps, "Greys.Anatomy.S01.E02.mkv", "", []int64{2}, 1, true},
		{"double in one token", greys, greysEps, "Greys.Anatomy.S01E02E03.mkv", "", []int64{2, 3}, 2, true},
		{"double with dash", greys, greysEps, "Greys.Anatomy.S01E02-E03.mkv", "", []int64{2, 3}, 2, true},
		{"double bare", greys, greysEps, "Greys.Anatomy.S01E02-03.mkv", "", []int64{2, 3}, 2, true},
		{"spaced range", greys, greysEps, "Greys Anatomy S01E02 - E05.mkv", "", []int64{2, 3, 5}, 4, true},
		{"descending list", greys, greysEps, "Greys.Anatomy.S01E03.E02.mkv", "", []int64{3}, 1, true},
		{"range", greys, greysEps, "Greys.Anatomy.S01E02-E05.mkv", "", []int64{2, 3, 5}, 4, true},
		{"range too wide", greys, greysEps, "Greys.Anatomy.S01E02-E30.mkv", "", []int64{2}, 1, true},
		{"backwards range", greys, greysEps, "Greys.Anatomy.S01E03-E02.mkv", "", []int64{3}, 1, true},
		{"double, one requested", greys, greysEps[:1], "Greys.Anatomy.S01E02E03.mkv", "", []int64{2}, 2, true},
		{"numeric episode title", greys, greysEps, "Grey's Anatomy - S01E02 - 5 Days.mkv", "", []int64{2}, 1, true},
		{"repeated season", greys, greysEps, "Greys.Anatomy.S01E02-S01E03.mkv", "", []int64{2, 3}, 2, true},
		{"ep prefix", greys, greysEps, "Greys.Anatomy.S01EP02.mkv", "", []int64{2}, 1, true},
		{"split ep prefix", greys, greysEps, "Greys.Anatomy.S01.EP02.mkv", "", []int64{2}, 1, true},
		{"year season", SeriesRef{Name: "Jeopardy"}, []EpisodeRef{ep(1, 2024, 45, 0, "")},
			"Jeopardy.S2024E45.mkv", "", []int64{1}, 1, true},
		{"unrequested filename beats pack subject", greys, greysEps[:1], "Greys.Anatomy.S01E07.720p.mkv",
			`Greys.Anatomy.S01E01-E09.720p [07/09] - "Greys.Anatomy.S01E07.720p.mkv" yEnc`, nil, 0, false},
		{"resolution after dash", greys, greysEps, "Greys.Anatomy.S01E02-720p.mkv", "", []int64{2}, 1, true},
		{"year after code", greys, greysEps, "Greys.Anatomy.S01E02.2005.mkv", "", []int64{2}, 1, true},
		{"cross", greys, greysEps, "Greys.Anatomy.1x02.mkv", "", []int64{2}, 1, true},
		{"cross double", greys, greysEps, "Greys.Anatomy.1x02-03.mkv", "", []int64{2, 3}, 2, true},
		{"cross repeated", greys, greysEps, "Greys.Anatomy.1x02-1x03.mkv", "", []int64{2, 3}, 2, true},
		{"cross other season", greys, greysEps, "Greys.Anatomy.1x02-2x03.mkv", "", []int64{2}, 1, true},
		{"not a cross", greys, greysEps, "Greys.Anatomy.1920x1080.mkv", "", nil, 0, false},
		{"wrong season", greys, greysEps, "Greys.Anatomy.S02E02.mkv", "", nil, 0, false},
		{"title after code", greys, greysEps, "S01E02.Greys.Anatomy.mkv", "", nil, 0, false},
		{"title missing", greys, greysEps, "Private.Practice.S01E02.mkv", "", nil, 0, false},
		{"subject fallback", greys, greysEps, "a8f3c9e1d2.mkv", `[1/1] "Greys.Anatomy.S01E02.mkv" yEnc`, []int64{2}, 1, false},
		{"filename wins", greys, greysEps, "Greys.Anatomy.S01E03.mkv", "Greys.Anatomy.S01E02", []int64{3}, 1, true},
		// The first code the title precedes is the file's, even if it isn't one we asked for.
		{"first code decides", greys, greysEps, "Greys.Anatomy.S01E09.not.S01E02.mkv", "", nil, 0, false},

		{"title words in episode title", SeriesRef{Name: "Archer"}, []EpisodeRef{ep(1, 1, 2, 0, "")},
			"Bobs.Burgers.S01E02.The.Archer.mkv", "", nil, 0, false},
		{"parenthetical dropped", SeriesRef{Name: "The Office (US)"}, []EpisodeRef{ep(1, 1, 2, 0, "")},
			"Office.US.S01E02.mkv", "", []int64{1}, 1, true},
		{"search string", SeriesRef{Name: "The Office (US)", SearchString: "Office US"}, []EpisodeRef{ep(1, 1, 2, 0, "")},
			"The.Office.UK.S01E02.mkv", "", nil, 0, false},
		{"ampersand", SeriesRef{Name: "Law & Order"}, []EpisodeRef{ep(1, 1, 2, 0, "")},
			"Law.and.Order.S01E02.mkv", "", []int64{1}, 1, true},
		{"initialism", SeriesRef{Name: "Marvel's Agents of S.H.I.E.L.D."}, []EpisodeRef{ep(1, 1, 2, 0, "")},
			"Marvels.Agents.of.SHIELD.S01E02.720p.mkv", "", []int64{1}, 1, true},
		{"initialism spelled out", SeriesRef{Name: "Marvel's Agents of S.H.I.E.L.D."}, []EpisodeRef{ep(1, 1, 2, 0, "")},
			"Marvels.Agents.of.S.H.I.E.L.D.S01E02.720p.mkv", "", []int64{1}, 1, true},
		{"longer title ending in this one", SeriesRef{Name: "House"}, []EpisodeRef{ep(1, 1, 2, 0, "")},
			"The.Haunting.of.Hill.House.S01E02.1080p.mkv", "", nil, 0, false},
		{"longer title starting with this one", SeriesRef{Name: "Lost"}, []EpisodeRef{ep(1, 1, 2, 0, "")},
			"Lost.Girl.S01E02.720p.mkv", "", nil, 0, false},
		{"words inside the title", SeriesRef{Name: "Game of Thrones"}, []EpisodeRef{ep(1, 1, 2, 0, "")},
			"Game.of.Leopard.Thrones.S01E02.mkv", "", nil, 0, false},
		{"title run together", SeriesRef{Name: "Lost Girl"}, []EpisodeRef{ep(1, 1, 2, 0, "")},
			"g-lostgirl.s01e02-xvid.avi", "", []int64{1}, 1, true},
		{"group prefix", SeriesRef{Name: "Archer (2009)"}, []EpisodeRef{ep(1, 1, 2, 0, "")},
			"tvr-archer-s01e02-1080p.mkv", "", []int64{1}, 1, true},
		{"loose prefix", SeriesRef{Name: "House"}, []EpisodeRef{ep(1, 1, 2, 0, "")},
			"Safe.House.S01E02.mkv", "", nil, 0, false},
		{"bracketed group with a year", SeriesRef{Name: "Frieren: Beyond Journey's End"}, []EpisodeRef{ep(1, 1, 5, 5, "")},
			"[MALD] Frieren Beyond Journey's End (2023) S01E05 (1080p WEB-DL).mkv", "", []int64{1}, 1, true},
		{"matching year", SeriesRef{Name: "Doctor Who (2005)"}, []EpisodeRef{ep(1, 1, 2, 0, "")},
			"Doctor.Who.2005.S01E02.720p.mkv", "", []int64{1}, 1, true},
		{"other year", SeriesRef{Name: "Doctor Who (2005)"}, []EpisodeRef{ep(1, 1, 2, 0, "")},
			"Doctor.Who.2024.S01E02.The.Devils.Chord.mkv", "", nil, 0, false},
		{"other country", SeriesRef{Name: "The Office (US)"}, []EpisodeRef{ep(1, 2, 1, 0, "")},
			"The.Office.UK.S02E01.Merger.mkv", "", nil, 0, false},
		{"year beside a country qualifier", SeriesRef{Name: "The Office (US)"}, []EpisodeRef{ep(1, 2, 1, 0, "")},
			"The Office (2005) S02E01 (1080p).mkv", "", []int64{1}, 1, true},
		{"subject's quoted filename", SeriesRef{Name: "Archer (2009)"}, []EpisodeRef{ep(1, 2, 13, 0, "")},
			"0c718b55.mkv", `"0c718b55211dd96b2c79766f.80aa4" yEnc (01/92) (tvr-archer-s02e13-1080p.mkv AutoUnRAR) 822.0 MB`, []int64{1}, 1, false},
		{"short spelling", SeriesRef{Name: "Frieren: Beyond Journey's End", SearchString: "frieren"}, []EpisodeRef{ep(1, 1, 5, 5, "")},
			"[Group] Frieren - S01E05 [1080p].mkv", "", []int64{1}, 1, true},
		{"name still counts beside a spelling", SeriesRef{Name: "Frieren: Beyond Journey's End", SearchString: "frieren"}, []EpisodeRef{ep(1, 1, 5, 5, "")},
			"[MALD] Frieren Beyond Journey's End (2023) S01E05 (1080p WEB-DL).mkv", "", []int64{1}, 1, true},
		{"second spelling", SeriesRef{Name: "Frieren: Beyond Journey's End", SearchString: "frieren, Sousou no Frieren"}, []EpisodeRef{ep(1, 1, 5, 5, "")},
			"[Judas] Sousou no Frieren - S01E05.mkv", "", []int64{1}, 1, true},
		{"numeric title", SeriesRef{Name: "24"}, []EpisodeRef{ep(1, 1, 2, 0, "")},
			"24.S01E02.mkv", "", []int64{1}, 1, true},

		{"date", SeriesRef{Name: "The Daily Show", Identifier: tv.IdentifierDate}, []EpisodeRef{ep(7, 0, 0, 0, "2024-03-05")},
			"The.Daily.Show.2024.03.05.Guest.Name.720p.mkv", "", []int64{7}, 1, true},
		{"date with dashes", SeriesRef{Name: "The Daily Show"}, []EpisodeRef{ep(7, 0, 0, 0, "2024-03-05")},
			"Daily Show 2024-03-05.mkv", "", []int64{7}, 1, true},
		{"invalid date", SeriesRef{Name: "The Daily Show"}, []EpisodeRef{ep(7, 0, 0, 0, "2024-03-05")},
			"Daily.Show.2024.13.05.mkv", "", nil, 0, false},

		{"absolute", SeriesRef{Name: "One Piece", Absolute: true}, []EpisodeRef{ep(9, 21, 50, 1050, "")},
			"One.Piece.1050.1080p.WEB.H264.mkv", "", []int64{9}, 1, true},
		{"absolute bracketed", SeriesRef{Name: "One Piece", Absolute: true}, []EpisodeRef{ep(9, 21, 50, 1050, "")},
			"[Group] One Piece - 1050 [1080p][ABCD1234].mkv", "", []int64{9}, 1, true},
		{"absolute prefixed", SeriesRef{Name: "One Piece", Absolute: true}, []EpisodeRef{ep(9, 21, 50, 1050, "")},
			"One.Piece.E1050.mkv", "", []int64{9}, 1, true},
		{"absolute range", SeriesRef{Name: "One Piece", Absolute: true}, []EpisodeRef{ep(9, 21, 50, 1050, "")},
			"One.Piece.1049-1050.mkv", "", []int64{9}, 2, true},
		{"absolute disabled", SeriesRef{Name: "One Piece"}, []EpisodeRef{ep(9, 21, 50, 1050, "")},
			"One.Piece.1050.mkv", "", nil, 0, false},
		{"absolute skips year", SeriesRef{Name: "One Piece", Absolute: true}, []EpisodeRef{ep(9, 21, 50, 1050, "")},
			"One.Piece.2023.1050.mkv", "", []int64{9}, 1, true},
		{"season-relative anime", SeriesRef{Name: "Spy x Family", Absolute: true}, []EpisodeRef{ep(1, 1, 5, 5, ""), ep(2, 2, 5, 30, "")},
			"[SubsPlease] Spy x Family S2 - 05 (1080p) [ABCD1234].mkv", "", []int64{2}, 1, true},
		{"season word refuses absolute", SeriesRef{Name: "Spy x Family", Absolute: true}, []EpisodeRef{ep(1, 1, 2, 2, ""), ep(2, 1, 5, 5, "")},
			"[Group] Spy x Family Season 2 - 05 [1080p].mkv", "", nil, 0, false},
		{"absolute not from audio tag", SeriesRef{Name: "Frieren", Absolute: true}, []EpisodeRef{ep(1, 1, 1, 1, "")},
			"Frieren.Season.1.Episode.5.1080p.WEB.DDP5.1.H.264-GRP.mkv", "", nil, 0, false},
		{"absolute not from season pack", SeriesRef{Name: "Frieren", Absolute: true}, []EpisodeRef{ep(1, 1, 1, 1, "")},
			"Frieren.S01.1080p.WEB-DL.DDP5.1.H.264-GRP.mkv", "", nil, 0, false},
		{"absolute not from part count", SeriesRef{Name: "One Piece", Absolute: true}, []EpisodeRef{ep(1, 1, 1, 1, "")},
			"a8f3c9.mkv", `One Piece [1/45] - "a8f3c9.mkv" yEnc (1/50)`, nil, 0, false},
		{"absolute in a season code", SeriesRef{Name: "One Piece", Absolute: true, LastEpisode: map[int]int{13: 77}}, []EpisodeRef{ep(9, 21, 50, 1050, "")},
			"One.Piece.S13E1050.1080p.WEB.H264-SENPAI.mkv", "", []int64{9}, 1, true},
		{"number within the season isn't absolute", SeriesRef{Name: "Frieren", Absolute: true, LastEpisode: map[int]int{3: 12}}, []EpisodeRef{ep(9, 1, 5, 5, "")},
			"Frieren.S03E05.mkv", "", nil, 0, false},
		{"long seasons aren't absolute", SeriesRef{Name: "Soap", Absolute: true, LastEpisode: map[int]int{1: 250, 2: 250}}, []EpisodeRef{ep(9, 1, 150, 150, "")},
			"Soap.S02E150.mkv", "", nil, 0, false},
		{"unknown season isn't absolute", SeriesRef{Name: "One Piece", Absolute: true}, []EpisodeRef{ep(9, 21, 50, 1050, "")},
			"One.Piece.S13E1050.mkv", "", nil, 0, false},
		{"season code beats absolute", SeriesRef{Name: "One Piece", Absolute: true}, []EpisodeRef{ep(9, 21, 50, 1050, "")},
			"One.Piece.S21E50.mkv", "", []int64{9}, 1, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// This table is the title rule. A name it rejects may still be a possible match,
			// which TestMatchTier covers.
			m, ok := MatchCandidate(tt.series, tt.eps, tv.Candidate{Filename: tt.filename, Subject: tt.subject})
			ok = ok && !m.Possible
			if ok != (tt.want != nil) {
				t.Fatalf("matched = %v (%+v), want %v", ok, m, tt.want != nil)
			}
			if !ok {
				return
			}
			if !slices.Equal(m.Episodes, tt.want) || m.Span != tt.span || m.ByFilename != tt.byName {
				t.Errorf("got %+v, want episodes %v span %d byFilename %v", m, tt.want, tt.span, tt.byName)
			}
		})
	}
}

// The tier a release lands in: strict (the title rule), possible (the title at the start, then
// one to four extra words), or no match at all.
func TestMatchTier(t *testing.T) {
	const (
		none = iota
		possible
		strict
	)
	darkMatter := SeriesRef{Name: "Dark Matter (2024)"}
	dmEps := []EpisodeRef{{ID: 1, Season: 2, Episode: 1}}
	tests := []struct {
		name     string
		series   SeriesRef
		filename string
		subject  string
		want     int
		extra    string
		byName   bool
	}{
		{"German title", darkMatter, "dark.matter.der.zeitenlaeufer.s02e01.german.dl.1080p.web.h264-wayne.mkv", "",
			possible, "der zeitenlaeufer", true},
		// The ä read as UTF-8 decoded as Latin-1, twice, which repair undoes.
		{"mis-encoded German title", darkMatter, "Dark Matter - Der ZeitenlÃÂ¤ufer_S02E01_Ein ruhiges Leben.mkv", "",
			possible, "der zeitenlaufer", true},
		{"the title rule still wins", darkMatter, "Dark.Matter.2024.S02E01.1080p.mkv", "", strict, "", true},
		{"agreeing year before the extra words", darkMatter, "Dark.Matter.2024.Der.Zeitenlaeufer.S02E01.mkv", "",
			possible, "der zeitenlaeufer", true},
		{"group tag before the title", darkMatter, "[Grp] Dark Matter Der Zeitenlaeufer - S02E01.mkv", "",
			possible, "der zeitenlaeufer", true},
		{"subject as the fallback", darkMatter, "a1b2c3d4.mkv", `"dark.matter.der.zeitenlaeufer.s02e01.mkv" yEnc`,
			possible, "der zeitenlaeufer", false},
		{"title not at the start", SeriesRef{Name: "House"}, "The.Haunting.of.Hill.House.S01E01.mkv", "", none, "", false},
		// Extra words starting with a joiner are another show's title.
		{"House of Cards", SeriesRef{Name: "House"}, "House.of.Cards.S01E01.720p.mkv", "", none, "", false},
		{"Lost in Space", SeriesRef{Name: "Lost"}, "Lost.in.Space.2018.S01E01.mkv", "", none, "", false},
		{"House M.D. is still possible", SeriesRef{Name: "House"}, "House.M.D.S01E01.720p.mkv", "", possible, "md", true},
		{"longer title starting with this one", SeriesRef{Name: "Lost"}, "Lost.Girl.S01E01.720p.mkv", "",
			possible, "girl", true},
		{"year conflict after the title", SeriesRef{Name: "Doctor Who (2005)"}, "Doctor.Who.2024.Special.S01E01.mkv", "",
			none, "", false},
		{"year conflict among the extra words", SeriesRef{Name: "Doctor Who (2005)"}, "Doctor.Who.Special.2024.S01E01.mkv", "",
			none, "", false},
		{"country conflict", SeriesRef{Name: "The Office (US)"}, "The.Office.Christmas.UK.S01E01.mkv", "", none, "", false},
		// Another country's code alone is another country's version of a qualified show, but a
		// language may be this one dubbed, and an unqualified show has no country to differ from.
		{"another country's version", SeriesRef{Name: "The Office (US)"}, "The.Office.PL.S01E01.POLISH.WEB.mkv", "", none, "", false},
		{"a dub may be this show", SeriesRef{Name: "The Office (US)"}, "The.Office.Hindi.S01E01.mkv", "", possible, "hindi", true},
		{"two letters that aren't a country", SeriesRef{Name: "The Office (US)"}, "The.Office.XX.S01E01.mkv", "", possible, "xx", true},
		{"four extra words", darkMatter, "Dark.Matter.One.Two.Three.Four.S02E01.mkv", "", possible, "one two three four", true},
		{"five extra words", darkMatter, "Dark.Matter.One.Two.Three.Four.Five.S02E01.mkv", "", none, "", false},
		{"wrong episode, title rule", darkMatter, "Dark.Matter.S02E02.mkv", "", none, "", false},
		{"wrong episode, possible", darkMatter, "dark.matter.der.zeitenlaeufer.s02e02.mkv", "", none, "", false},
		// A filename naming another episode settles it, under either rule.
		{"filename settles it", darkMatter, "dark.matter.der.zeitenlaeufer.s02e02.mkv",
			`"dark.matter.der.zeitenlaeufer.s02e01.mkv"`, none, "", false},
		// A bare number after extra words isn't read as an absolute episode.
		{"no loose absolute numbers", SeriesRef{Name: "Frieren", Absolute: true}, "Frieren Extra Words - 05.mkv", "",
			none, "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			eps := dmEps
			if tt.series.Name != darkMatter.Name {
				eps = []EpisodeRef{{ID: 1, Season: 1, Episode: 1, Absolute: 5}}
			}
			m, ok := MatchCandidate(tt.series, eps, tv.Candidate{Filename: tt.filename, Subject: tt.subject})
			got := none
			switch {
			case ok && m.Possible:
				got = possible
			case ok:
				got = strict
			}
			if got != tt.want {
				t.Fatalf("tier = %d (%+v), want %d", got, m, tt.want)
			}
			if got == none {
				return
			}
			if extra := strings.Join(m.Extra, " "); extra != tt.extra || m.ByFilename != tt.byName || !slices.Equal(m.Episodes, []int64{1}) {
				t.Errorf("got %+v, want extra %q, byFilename %v, episode 1", m, tt.extra, tt.byName)
			}
		})
	}
}

// Alternative titles are accepted under the title rule, in any spelling of their accents, and
// with names mis-encoded on the way. They don't loosen it: the House, Lost and Office UK
// rejections hold with them present, a generic one included.
func TestMatchAltTitles(t *testing.T) {
	darkMatter := SeriesRef{Name: "Dark Matter (2024)", AltTitles: []string{"Dark Matter - Der Zeitenläufer", "Mroczna materia"}}
	eps := []EpisodeRef{{ID: 1, Season: 2, Episode: 1}}
	tests := []struct {
		name     string
		series   SeriesRef
		filename string
		want     int // 0 no match, 1 possible, 2 strict
	}{
		{"the wayne release, through a stored translation", darkMatter,
			"dark.matter.der.zeitenlaeufer.s02e01.german.dl.1080p.web.h264-wayne.mkv", 2},
		{"mis-encoded", darkMatter, "Dark Matter - Der ZeitenlÃÂ¤ufer_S02E01_Ein ruhiges Leben.mkv", 2},
		{"mis-encoded once", darkMatter, "Dark Matter - Der ZeitenlÃ¤ufer_S02E01.mkv", 2},
		{"accent dropped", darkMatter, "Dark.Matter.Der.Zeitenlaufer.S02E01.mkv", 2},
		{"accent kept", darkMatter, "Dark Matter - Der Zeitenläufer - S02E01.mkv", 2},
		{"another translation", darkMatter, "Mroczna.Materia.S02E01.PL.mkv", 2},
		{"still the right episode only", darkMatter, "dark.matter.der.zeitenlaeufer.s02e02.mkv", 0},
		// An alias with no year borrows the name's, so the 2015 show isn't let in by one.
		{"generic alias borrows the year", SeriesRef{Name: "Dark Matter (2024)", AltTitles: []string{"Dark Matter"}},
			"Dark.Matter.2015.S02E01.mkv", 0},
		{"House with aliases", SeriesRef{Name: "House", AltTitles: []string{"House M.D.", "Dr House"}},
			"The.Haunting.of.Hill.House.S02E01.mkv", 0},
		{"an alias is a title", SeriesRef{Name: "House", AltTitles: []string{"House M.D.", "Dr House"}},
			"House.M.D.S02E01.720p.mkv", 2},
		{"Lost with a generic alias", SeriesRef{Name: "Lost", AltTitles: []string{"Lost"}},
			"Lost.Girl.S02E01.mkv", 1},
		{"The Office UK with a generic alias", SeriesRef{Name: "The Office (US)", AltTitles: []string{"The Office", "Office"}},
			"The.Office.UK.S02E01.mkv", 0},
		{"The Office US through the alias", SeriesRef{Name: "The Office (US)", AltTitles: []string{"Office"}},
			"Office.S02E01.mkv", 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m, ok := MatchCandidate(tt.series, eps, tv.Candidate{Filename: tt.filename})
			got := 0
			switch {
			case ok && m.Possible:
				got = 1
			case ok:
				got = 2
			}
			if got != tt.want {
				t.Errorf("tier %d (%+v), want %d", got, m, tt.want)
			}
		})
	}
}

// Accents read the same however a release spells them, and a mis-encoded name is repaired.
func TestFolding(t *testing.T) {
	for in, want := range map[string]string{
		"Zeitenläufer":     "zeitenlaufer",
		"ZeitenlÃ¤ufer":    "zeitenlaufer",
		"ZeitenlÃÂ¤ufer":   "zeitenlaufer",
		"Straße":           "strasse",
		"Pokémon":          "pokemon",
		"Señor Ávila":      "senor avila",
		"葬送のフリーレン":         "葬送のフリーレン",
		"Ã alone":          "a alone",
		"plain ascii name": "plain ascii name",
	} {
		var words []string
		for _, tok := range tokenize(in) {
			words = append(words, tok.text)
		}
		if got := strings.Join(words, " "); got != want {
			t.Errorf("tokenize(%q) = %q, want %q", in, got, want)
		}
	}
	if g := germanSpelling("Dark Matter - Der Zeitenläufer"); g != "Dark Matter - Der Zeitenlaeufer" {
		t.Errorf("germanSpelling = %q", g)
	}
}

func TestTitleTokens(t *testing.T) {
	for title, want := range map[string][]string{
		"Marvel's Agents of S.H.I.E.L.D.": {"marvels", "agents", "of", "shield"},
		"S.W.A.T. (2017)":                 {"swat"},
		"The A Team":                      {"team"},
		"Plan B C Rules":                  {"plan", "b", "c", "rules"},
		"Grey's Anatomy":                  {"greys", "anatomy"},
	} {
		if got := TitleTokens(title); !slices.Equal(got, want) {
			t.Errorf("TitleTokens(%q) = %q, want %q", title, got, want)
		}
	}
}

func TestAliases(t *testing.T) {
	e := EpisodeRef{Season: 1, Episode: 2, Absolute: 5, Airdate: "2020-01-02"}
	tests := []struct {
		name   string
		series SeriesRef
		want   []string
	}{
		{"epcode", SeriesRef{Identifier: tv.IdentifierEpcode}, []string{"s01e02", "1x02"}},
		{"date", SeriesRef{Identifier: tv.IdentifierDate, Absolute: true}, []string{"2020.01.02"}},
		{"absolute", SeriesRef{Identifier: tv.IdentifierEpcode, Absolute: true}, []string{"s01e02", "1x02", "05"}},
	}
	for _, tt := range tests {
		if got := Aliases(tt.series, e); !slices.Equal(got, tt.want) {
			t.Errorf("%s: got %v, want %v", tt.name, got, tt.want)
		}
	}
}

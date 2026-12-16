package search

import (
	"encoding/json"
	"math/rand/v2"
	"reflect"
	"slices"
	"testing"
	"time"

	"go.urandom.ca/stagehand/internal/config"
	"go.urandom.ca/stagehand/internal/tv"
)

func mustScoring(t *testing.T, cfg config.Scoring) *Scoring {
	t.Helper()
	sc, err := NewScoring(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return sc
}

// sized returns a size in bytes of mbPerMin over a 60-minute runtime.
func sized(mbPerMin float64) int64 { return int64(mbPerMin * 60 * mib) }

var hour = SeriesRef{Runtime: 60, Resolutions: tv.Resolutions{tv.ResolutionHD}}

func TestScoreFields(t *testing.T) {
	sc := mustScoring(t, config.Scoring{})
	tests := []struct {
		name     string
		filename string
		size     int64
		series   SeriesRef
		check    func(Score) bool
	}{
		{"mkv", "Show.S01E01.1080p.mkv", sized(25), hour, func(s Score) bool { return s.Extension == 3 && s.Disqualified == "" }},
		{"mp4", "Show.S01E01.1080p.mp4", sized(25), hour, func(s Score) bool { return s.Extension == 2 }},
		{"avi", "Show.S01E01.1080p.avi", sized(25), hour, func(s Score) bool { return s.Extension == 1 }},
		{"m4v", "Show.S01E01.1080p.m4v", sized(25), hour, func(s Score) bool { return s.Extension == 0 && s.Disqualified == "" }},
		{"rar", "Show.S01E01.1080p.rar", sized(25), hour, func(s Score) bool { return s.Disqualified != "" }},
		{"r01", "Show.S01E01.1080p.r01", sized(25), hour, func(s Score) bool { return s.Disqualified != "" }},
		{"wmv", "Show.S01E01.1080p.WMV", sized(25), hour, func(s Score) bool { return s.Disqualified != "" }},
		{"zero size", "Show.S01E01.1080p.mkv", 0, hour, func(s Score) bool { return s.Disqualified != "" }},

		{"video and better audio", "Show.S01E01.1080p.WEB-DL.DDP5.1.H.264-GRP.mkv", sized(25), hour, func(s Score) bool { return s.AV == 6 && s.Video == "h264" }},
		{"video only", "Show.S01E01.1080p.x265-GRP.mkv", sized(25), hour, func(s Score) bool { return s.AV == 5 && s.Video == "hevc" }},
		{"better audio only", "Show.S01E01.1080p.DTS.mkv", sized(25), hour, func(s Score) bool { return s.AV == 4 }},
		{"untagged", "Show.S01E01.1080p.mkv", sized(25), hour, func(s Score) bool { return s.AV == 3 }},
		{"video and aac", "Show.S01E01.1080p.AAC2.0.HEVC.mkv", sized(25), hour, func(s Score) bool { return s.AV == 2 }},
		{"aac only", "Show.S01E01.1080p.AAC.mkv", sized(25), hour, func(s Score) bool { return s.AV == 1 }},
		{"aac beside better audio", "Show.S01E01.1080p.x264.AC3.AAC.mkv", sized(25), hour, func(s Score) bool { return s.AV == 6 }},
		{"e-ac-3", "Show.S01E01.1080p.E-AC-3.mkv", sized(25), hour, func(s Score) bool { return s.AV == 4 }},
		{"dd+", "Show.S01E01.1080p.DD+5.1.mkv", sized(25), hour, func(s Score) bool { return s.AV == 4 }},
		{"channel counts", "Show.S01E01.1080p.TrueHD7.1.mkv", sized(25), hour, func(s Score) bool { return s.AV == 4 }},
		{"flac", "Show.S01E01.1080p.FLAC2.0.x264.mkv", sized(25), hour, func(s Score) bool { return s.AV == 6 }},
		{"dts channels", "Show.S01E01.1080p.DTS5.1.x264.mkv", sized(25), hour, func(s Score) bool { return s.AV == 6 }},
		{"ddp atmos", "Show.S01E01.1080p.DDPA5.1.x264.mkv", sized(25), hour, func(s Score) bool { return s.AV == 6 }},
		{"split archive", "Show.S01E01.1080p.mkv.001", sized(25), hour, func(s Score) bool { return s.Disqualified != "" }},
		{"par2", "Show.S01E01.1080p.vol00+01.par2", sized(25), hour, func(s Score) bool { return s.Disqualified != "" }},
		{"explicit resolution beats uhd", "Show.S01E01.1080p.UHD.BluRay.mkv", sized(25), hour, func(s Score) bool { return s.ResolutionName == Res1080 }},
		{"underscore delimited", "Show_S01E01_1080p_x264_AAC.mkv", sized(25), hour, func(s Score) bool { return s.AV == 2 }},

		{"highest modifier wins", "Show.S01E01.1080p.WEB-DL.PROPER.mkv", sized(25), hour, func(s Score) bool { return s.Modifier == 9 && s.ModifierName == "proper" }},
		{"dotted modifier", "Show.S01E01.1080p.WEB.DL.mkv", sized(25), hour, func(s Score) bool { return s.ModifierName == "web-dl" }},
		{"hyphenated webrip isn't web", "Show.S01E01.1080p.WEB-Rip.mkv", sized(25), hour, func(s Score) bool { return s.Modifier == 2 }},
		{"bare web", "Show.S01E01.1080p.WEB.H264.mkv", sized(25), hour, func(s Score) bool { return s.Modifier == 3 }},
		{"blu-ray", "Show.S01E01.1080p.Blu-Ray.mkv", sized(25), hour, func(s Score) bool { return s.Modifier == 10 }},

		{"1080p under HD", "Show.S01E01.1080p.mkv", sized(25), hour, func(s Score) bool { return s.Resolution == 3 }},
		{"720p under HD", "Show.S01E01.720p.mkv", sized(12), hour, func(s Score) bool { return s.Resolution == 2 }},
		{"2160p under HD refused", "Show.S01E01.2160p.mkv", sized(80), hour, func(s Score) bool { return s.Refused != "" && s.Disqualified == "" }},
		{"SD under HD refused", "Show.S01E01.mkv", sized(8), hour, func(s Score) bool { return s.Refused != "" && s.Disqualified == "" }},
		{"SD under HD, SD accepted", "Show.S01E01.mkv", sized(8), SeriesRef{Runtime: 60, Resolutions: tv.Resolutions{tv.ResolutionHD, tv.ResolutionSD}}, func(s Score) bool { return s.Disqualified == "" }},
		{"SD under UHD refused", "Show.S01E01.480p.mkv", sized(8), SeriesRef{Runtime: 60, Resolutions: tv.Resolutions{tv.ResolutionUHD}}, func(s Score) bool { return s.Refused != "" && s.Disqualified == "" }},
		{"2160p under SD refused", "Show.S01E01.4K.mkv", sized(80), SeriesRef{Runtime: 60, Resolutions: tv.Resolutions{tv.ResolutionSD}}, func(s Score) bool { return s.Refused != "" && s.Disqualified == "" }},
		{"no resolutions means any", "Show.S01E01.2160p.mkv", sized(80), SeriesRef{Runtime: 60}, func(s Score) bool { return s.Resolution == 3 }},

		{"at ideal", "Show.S01E01.1080p.mkv", sized(40), hour, func(s Score) bool { return s.InBand && s.Size == 63 }},
		{"20% over ideal", "Show.S01E01.1080p.mkv", sized(40 * 1.2), hour, func(s Score) bool { return s.InBand && s.Size == 62 }},
		// Undersized loses faster: a 1.25x shortfall is 1.8 steps, rounding to 2. Oversized, it
		// would be 1.2 steps, rounding to 1.
		{"25% under ideal", "Show.S01E01.1080p.mkv", sized(40 / 1.25), hour, func(s Score) bool { return s.InBand && s.Size == 61 }},
		{"at max", "Show.S01E01.1080p.mkv", sized(160), hour, func(s Score) bool { return s.InBand }},
		{"over max", "Show.S01E01.1080p.mkv", sized(161), hour, func(s Score) bool { return !s.InBand && s.Size == 63 }},
		{"20% over max", "Show.S01E01.1080p.mkv", sized(160 * 1.2), hour, func(s Score) bool { return !s.InBand && s.Size == 62 }},
		{"hevc counts double", "Show.S01E01.1080p.x265.mkv", sized(20), hour, func(s Score) bool { return s.Equivalent == 40 && s.Size == 63 }},
		{"hevc under min as h264 equivalent", "Show.S01E01.1080p.HEVC.mkv", sized(3.9), hour, func(s Score) bool { return s.Disqualified != "" }},
		{"sample", "Show.S01E01.1080p.x264-GRP.sample.mkv", sized(40), hour, func(s Score) bool { return s.Disqualified == "a sample" }},
		{"sample first", "sample-show.s01e01.1080p.x264-grp.mkv", sized(40), hour, func(s Score) bool { return s.Disqualified == "a sample" }},
		{"at min", "Show.S01E01.1080p.mkv", sized(8), hour, func(s Score) bool { return s.InBand && s.Disqualified == "" }},
		{"under min", "Show.S01E01.1080p.mkv", sized(7.9), hour, func(s Score) bool { return !s.InBand && s.Disqualified != "" }},
		{"band is per resolution", "Show.S01E01.720p.mkv", sized(7.9), hour, func(s Score) bool { return s.InBand && s.Disqualified == "" }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := sc.Score(tv.Candidate{Filename: tt.filename, Size: tt.size}, Match{Span: 1, ByFilename: true}, tt.series)
			if !tt.check(s) {
				t.Errorf("unexpected score:\n%s", s.Explain())
			}
		})
	}
}

func TestScoringConfig(t *testing.T) {
	sc := mustScoring(t, config.Scoring{
		Modifiers: map[string]int{"PROPER": 0, "NTb": 12, "huge": 999},
		Sizes:     map[string]config.SizeBand{"1080p": {Ideal: 60, Max: 300}},
	})
	score := func(name string) Score {
		return sc.Score(tv.Candidate{Filename: name, Size: sized(60)}, Match{Span: 1}, hour)
	}
	if s := score("Show.S01E01.1080p.PROPER.mkv"); s.Modifier != 0 || s.ModifierName != "" {
		t.Errorf("zero should remove a default modifier:\n%s", s.Explain())
	}
	if s := score("Show.S01E01.1080p.WEB-DL.NTb.mkv"); s.Modifier != 12 {
		t.Errorf("user modifier should win:\n%s", s.Explain())
	}
	if s := score("Show.S01E01.1080p.huge.mkv"); s.Modifier != 255 {
		t.Errorf("modifier should clamp to 255:\n%s", s.Explain())
	}
	if s := score("Show.S01E01.1080p.mkv"); s.Size != 63 || s.Ideal != 60 {
		t.Errorf("size override should move ideal:\n%s", s.Explain())
	}

	if _, err := NewScoring(config.Scoring{Sizes: map[string]config.SizeBand{"720p": {Ideal: 100}}}); err == nil {
		t.Error("ideal above the default max should be refused")
	}
	if _, err := NewScoring(config.Scoring{Sizes: map[string]config.SizeBand{"8k": {Ideal: 100}}}); err == nil {
		t.Error("an unknown resolution should be refused")
	}
}

func TestScoreIgnoresTitle(t *testing.T) {
	sc := mustScoring(t, config.Scoring{})
	series := SeriesRef{Name: "Web Therapy", Runtime: 30, Resolutions: tv.Resolutions{tv.ResolutionHD}}
	eps := []EpisodeRef{{ID: 1, Season: 1, Episode: 1}}
	c := tv.Candidate{Filename: "Web.Therapy.S01E01.720p.mkv", Size: 400 << 20}
	m, ok := MatchCandidate(series, eps, c)
	if !ok {
		t.Fatal("no match")
	}
	if s := sc.Score(c, m, series); s.Modifier != 0 {
		t.Errorf("the title's Web shouldn't count as a tag:\n%s", s.Explain())
	}
}

func TestScoreSubjectMatchReadsWholeFilename(t *testing.T) {
	sc := mustScoring(t, config.Scoring{})
	series := SeriesRef{Name: "Show", Runtime: 30, Resolutions: tv.Resolutions{tv.ResolutionHD}}
	eps := []EpisodeRef{{ID: 1, Season: 1, Episode: 1}}
	c := tv.Candidate{Filename: "a8f3c9.1080p.mkv", Subject: "Show.S01E01.1080p", Size: 700 << 20}
	m, ok := MatchCandidate(series, eps, c)
	if !ok || m.ByFilename {
		t.Fatalf("want a subject match, got %+v, %v", m, ok)
	}
	if s := sc.Score(c, m, series); s.ResolutionName != Res1080 {
		t.Errorf("tags in an obfuscated filename should still count:\n%s", s.Explain())
	}
}

func TestScoreDetailRoundTrip(t *testing.T) {
	sc := mustScoring(t, config.Scoring{})
	c := tv.Candidate{Filename: "Show.S01E01.1080p.WEB-DL.DDP5.1.H.264-GRP.mkv", Size: 2 << 30, PostedAt: time.Now()}
	s := sc.Score(c, Match{Span: 1, ByFilename: true}, hour)
	data, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	var back Score
	if err := json.Unmarshal(data, &back); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(back, s) {
		t.Errorf("round trip changed the score:\n%+v\n%+v", s, back)
	}
}

func TestMinSize(t *testing.T) {
	sc := mustScoring(t, config.Scoring{})
	if got, want := sc.MinSize(tv.Resolutions{tv.ResolutionUHD}, 60), int64(20*60*mib); got != want {
		t.Errorf("UHD floor = %d, want %d (2160p's min)", got, want)
	}
	if got, want := sc.MinSize(tv.Resolutions{tv.ResolutionHD}, 0), int64(4*30*mib); got != want {
		t.Errorf("HD floor = %d, want %d (720p's min over the default runtime)", got, want)
	}
	if got, want := sc.MinSize(tv.Resolutions{tv.ResolutionUHD, tv.ResolutionSD}, 60), int64(2*60*mib); got != want {
		t.Errorf("UHD, SD floor = %d, want %d (SD's min)", got, want)
	}
}

func TestPackOrdersByField(t *testing.T) {
	// Each case pits the smallest win in one field against every lower field at its maximum,
	// so a field spilling into its neighbour would show.
	tests := []struct {
		name string
		high Score
		low  Score
	}{
		{"size", Score{Size: 1}, Score{Recency: 65535}},
		{"modifier", Score{Modifier: 1}, Score{Size: 63, Recency: 65535}},
		{"av", Score{AV: 1}, Score{Modifier: 255, Size: 63, Recency: 65535}},
		{"language", Score{Language: 1}, Score{AV: 15, Modifier: 255, Size: 63, Recency: 65535}},
		{"dynamic range", Score{DynamicRange: 1}, Score{Language: 3, AV: 15, Modifier: 255, Size: 63, Recency: 65535}},
		// A 2160p SDR file beats a 1080p HDR one.
		{"resolution", Score{Resolution: 1}, Score{DynamicRange: 3, Language: 3, AV: 15, Modifier: 255, Size: 63, Recency: 65535}},
		{"band", Score{InBand: true}, Score{Resolution: 3, DynamicRange: 3, Language: 3, AV: 15, Modifier: 255, Size: 63, Recency: 65535}},
		{"extension", Score{Extension: 1}, Score{InBand: true, Resolution: 3, DynamicRange: 3, Language: 3, AV: 15, Modifier: 255, Size: 63, Recency: 65535}},
		{"filename", Score{FilenameMatch: true}, Score{Extension: 3, InBand: true, Resolution: 3, DynamicRange: 3, Language: 3, AV: 15, Modifier: 255, Size: 63, Recency: 65535}},
		{"single", Score{SingleEpisode: true}, Score{FilenameMatch: true, Extension: 3, InBand: true, Resolution: 3, DynamicRange: 3, Language: 3, AV: 15, Modifier: 255, Size: 63, Recency: 65535}},
		{"strict", Score{Strict: true}, Score{SingleEpisode: true, FilenameMatch: true, Extension: 3, InBand: true, Resolution: 3, DynamicRange: 3, Language: 3, AV: 15, Modifier: 255, Size: 63, Recency: 65535}},
	}
	for _, tt := range tests {
		if tt.high.Pack() <= tt.low.Pack() {
			t.Errorf("%s: %#x should beat %#x", tt.name, tt.high.Pack(), tt.low.Pack())
		}
	}
	if (Score{AV: 99}).Pack() != (Score{AV: 15}).Pack() {
		t.Error("an out-of-range field should clamp, not spill")
	}
}

func TestRank(t *testing.T) {
	sc := mustScoring(t, config.Scoring{})
	req := Request{Series: SeriesRef{Runtime: 45, Resolutions: tv.Resolutions{tv.ResolutionHD}}}
	posted := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	cand := func(name string, size int64, eps ...int64) Matched {
		return Matched{
			Candidate: tv.Candidate{Filename: name, Size: size, DedupKey: name, PostedAt: posted},
			Match:     Match{Episodes: eps, Span: len(eps), ByFilename: true},
		}
	}
	cands := []Matched{
		// The absurd 1080p file loses to the sensible 720p one.
		cand("Show.S01E01.1080p.BluRay.x264.DTS.mkv", 40<<30, 1),
		cand("Show.S01E01.720p.WEB.x264.mkv", 750<<20, 1),
		cand("Show.S01E01E02.1080p.WEB.x264.mkv", 2<<30, 1, 2),
		cand("Show.S01E01.1080p.WEB.x264.rar", 2<<30, 1),
		cand("Show.S01E02.1080p.WEB.x264.mkv", 2<<30, 2),
		// Same score, a little bigger: size breaks the tie ahead of the dedup key.
		cand("Show.S01E02.1080p.WEB.x264.v2.mkv", 2<<30+1<<20, 2),
		cand("Show.S01E01.1080p.WEB.x264.mkv", 2<<30, 1),
	}
	// A possible match scores better than all but one of the strict ones on every other
	// field, and still comes last.
	loose := cand("Show.Extra.S01E01.1080p.WEB.x264.mkv", 2<<30, 1)
	loose.Match.Possible, loose.Match.Extra = true, []string{"extra"}
	cands = append(cands, loose)
	want := map[int64][]string{
		1: {
			"Show.S01E01.1080p.WEB.x264.mkv",
			"Show.S01E01.720p.WEB.x264.mkv",
			"Show.S01E01.1080p.BluRay.x264.DTS.mkv",
			"Show.S01E01.1080p.WEB.x264.rar", // disqualified, but still ranked where it scores
			"Show.S01E01E02.1080p.WEB.x264.mkv",
			"Show.Extra.S01E01.1080p.WEB.x264.mkv",
		},
		2: {"Show.S01E02.1080p.WEB.x264.v2.mkv", "Show.S01E02.1080p.WEB.x264.mkv", "Show.S01E01E02.1080p.WEB.x264.mkv"},
	}
	for range 20 {
		rand.Shuffle(len(cands), func(i, j int) { cands[i], cands[j] = cands[j], cands[i] })
		got := Rank(cands, req, sc)
		for id, names := range want {
			var have []string
			for _, s := range got[id] {
				have = append(have, s.Filename)
				if s.EpisodeID != id || s.Score != s.Detail.Pack() || s.Disqualified != (s.Detail.Disqualified != "") ||
					s.Possible == s.Detail.Strict {
					t.Fatalf("episode %d: inconsistent candidate %+v", id, s.Candidate)
				}
			}
			if !slices.Equal(have, names) {
				t.Fatalf("episode %d ranked\n%v\nwant\n%v", id, have, names)
			}
		}
	}
}

func TestLanguageOf(t *testing.T) {
	original := []string{"jpn"}
	dubFirst := []string{"eng", "jpn"}
	english := []string{"eng"}
	tests := []struct {
		name     string
		release  string
		audio    []string
		original string
		want     int
	}{
		{"untagged is the original", "Show.S01E01.1080p.x264.mkv", original, "jpn", 3},
		{"untagged when a dub is preferred", "Show.S01E01.1080p.x264.mkv", dubFirst, "jpn", 2},
		{"named dub preferred", "Show.S01E01.English.Dub.1080p.mkv", dubFirst, "jpn", 3},
		{"named dub unwanted", "Show.S01E01.English.Dub.1080p.mkv", original, "jpn", 0},
		{"english alone for an english series", "Show (2009) S01E01 (1080p WEB-DL H265 DDP 5.1 English - HONE).mkv", english, "eng", 3},
		{"lone foreign dub", "Show.S01E01.GERMAN.1080p.x264.mkv", english, "eng", 0},
		{"dual language keeps the original", "Show.S01E01.German.DL.1080p.x264.mkv", english, "eng", 3},
		{"web-dl isn't dual language", "Show.S01E01.GERMAN.1080p.WEB-DL.x264.mkv", english, "eng", 0},
		{"multi keeps the original", "Show.S01E01.MULTi.1080p.x264.mkv", english, "eng", 3},
		{"subtitled is the original", "Show.S01E01.subfrench.1080p.x264.mkv", english, "eng", 3},
		{"language before sub names the subtitles", "[Grp] Show - 05 [1080p][Eng Sub].mkv", original, "jpn", 3},
		{"dub with english", "Show.S01E01.Ita.Eng.720p.x264.mkv", english, "eng", 3},
		{"a dub of no stated language", "Show.S01E01.DUBBED.1080p.mkv", original, "jpn", 0},
		{"wanted dub for a foreign series", "Show.S01E01.GERMAN.1080p.x264.mkv", []string{"deu"}, "eng", 3},
		{"later preference", "Show.S01E01.GERMAN.1080p.x264.mkv", []string{"eng", "jpn", "deu"}, "eng", 1},
		{"fourth preference still counts", "Show.S01E01.GERMAN.1080p.x264.mkv", []string{"eng", "jpn", "fra", "deu"}, "eng", 1},
		{"multi beside a dub keeps the original", "Show.S01E01.FRENCH.MULTi.1080p.mkv", english, "eng", 3},
		{"multiple subtitle languages", "[Erai-raws] Show - 05 [1080p][Multiple Subtitle][ENG][POR-BR][SPA-LA][SPA][ARA][FRE][GER][ITA][RUS].mkv", original, "jpn", 3},
		{"subtitle languages aren't a dub", "[Erai-raws] Show - 05 [1080p][Multiple Subtitle][ENG][ITA].mkv", dubFirst, "jpn", 2},
		{"english subtitles", "[Grp] Show - 05 [1080p][English Subtitles].mkv", original, "jpn", 3},
		{"english hardsub", "[Grp] Show - 05 [1080p][English Hardsub].mkv", original, "jpn", 3},
		{"language after sub", "Show.S01E01.1080p.WEB.SUB.ITA.mkv", []string{"ita", "jpn"}, "jpn", 2},
		{"original unknown", "Show.S01E01.1080p.x264.mkv", english, "", 2},
		{"nordic covers swedish", "Show.S01E01.NORDiC.1080p.mkv", []string{"swe"}, "eng", 3},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tag, got := languageOf(tokenize(tt.release), tt.audio, tt.original); got != tt.want {
				t.Errorf("languageOf = %d (%q), want %d", got, tag, tt.want)
			}
		})
	}
}

// A resolution scores by its place in the series' resolutions expanded, HD being 1080p then
// 720p, and one outside them is refused, which the user may overrule, not disqualified.
func TestResolutionPlaces(t *testing.T) {
	sc := mustScoring(t, config.Scoring{})
	files := map[Resolution]string{Res2160: "Show.S01E01.2160p.mkv", Res1080: "Show.S01E01.1080p.mkv",
		Res720: "Show.S01E01.720p.mkv", ResSD: "Show.S01E01.480p.mkv"}
	sizes := map[Resolution]float64{Res2160: 80, Res1080: 40, Res720: 20, ResSD: 8}
	for _, tc := range []struct {
		list string
		want map[Resolution]int // -1 is refused
	}{
		{"UHD,HD,SD", map[Resolution]int{Res2160: 3, Res1080: 2, Res720: 1, ResSD: 0}},
		{"UHD,HD", map[Resolution]int{Res2160: 3, Res1080: 2, Res720: 1, ResSD: -1}},
		{"HD,UHD", map[Resolution]int{Res1080: 3, Res720: 2, Res2160: 1, ResSD: -1}},
		{"HD", map[Resolution]int{Res1080: 3, Res720: 2, Res2160: -1, ResSD: -1}},
		{"SD", map[Resolution]int{ResSD: 3, Res720: -1, Res1080: -1, Res2160: -1}},
		{"SD,UHD", map[Resolution]int{ResSD: 3, Res2160: 2, Res720: -1, Res1080: -1}},
	} {
		rs, err := tv.ParseResolutions(tc.list)
		if err != nil {
			t.Fatal(err)
		}
		for res, want := range tc.want {
			s := sc.Score(tv.Candidate{Filename: files[res], Size: sized(sizes[res])}, Match{Span: 1, ByFilename: true, TagsFrom: 2},
				SeriesRef{Runtime: 60, Resolutions: rs})
			switch {
			case s.Disqualified != "":
				t.Errorf("%s under %s disqualified: %s", res, tc.list, s.Disqualified)
			case want < 0 && (s.Refused == "" || !s.RefusedResolution):
				t.Errorf("%s under %s not refused: %d", res, tc.list, s.Resolution)
			case want >= 0 && (s.Refused != "" || s.Resolution != want):
				t.Errorf("%s under %s = %d (%q), want %d", res, tc.list, s.Resolution, s.Refused, want)
			}
		}
	}
}

// Dynamic range tags are read from the name after the code, at word boundaries and without
// regard to case, and a file satisfies every value it can play as.
func TestDynamicRangeTags(t *testing.T) {
	sc := mustScoring(t, config.Scoring{})
	for _, tc := range []struct {
		name, file, formats, satisfies string
	}{
		{"hybrid", "Show.S01E01.2160p.WEB-DL.HDR.DV.H.265-GRP.mkv", "DV, HDR10", "DV,HDR"},
		{"dv alone", "Show.S01E01.2160p.WEB-DL.DV.H.265-GRP.mkv", "DV", "DV"},
		{"dovi", "Show.S01E01.2160p.DoVi.mkv", "DV", "DV"},
		{"dolby vision spelled out", "Show.S01E01.2160p.Dolby.Vision.mkv", "DV", "DV"},
		{"hdr10+", "Show.S01E01.2160p.HDR10+.mkv", "HDR10+", "HDR10+,HDR"},
		{"hdr10plus", "Show.S01E01.2160p.HDR10Plus.WEBRip.mkv", "HDR10+", "HDR10+,HDR"},
		{"hdr10p", "Show.S01E01.2160p.hdr10p.mkv", "HDR10+", "HDR10+,HDR"},
		{"dv with hdr10+", "Show.S01E01.2160p.DV.HDR10+.mkv", "DV, HDR10+", "DV,HDR10+,HDR"},
		{"hlg", "Show.S01E01.2160p.HLG.H.265.mkv", "HLG", "HDR,SDR"},
		{"hdr beside hlg says nothing more", "Show.S01E01.2160p.HDR.HLG.mkv", "HLG", "HDR,SDR"},
		{"plain hdr", "Show.S01E01.2160p.HDR.mkv", "HDR10", "HDR"},
		{"hdr10", "Show.S01E01.2160p.hdr10.mkv", "HDR10", "HDR"},
		{"untagged", "Show.S01E01.2160p.WEB.mkv", "SDR", "SDR"},
		{"sdr said outright", "Show.S01E01.1080p.WEB-DL.SDR.mkv", "SDR", "SDR"},
		{"inside a word", "Show.S01E01.DVDRip.HDRip.mkv", "SDR", "SDR"},
		// The title's "HDR" comes before the code, where tags aren't read.
		{"hdr in the title", "HDR.Lovers.S01E01.1080p.mkv", "SDR", "SDR"},
	} {
		c := tv.Candidate{Filename: tc.file, Size: sized(80)}
		m, ok := MatchCandidate(SeriesRef{Name: "Show"}, []EpisodeRef{{ID: 1, Season: 1, Episode: 1}}, c)
		if tc.name == "hdr in the title" {
			m, ok = MatchCandidate(SeriesRef{Name: "HDR Lovers"}, []EpisodeRef{{ID: 1, Season: 1, Episode: 1}}, c)
		}
		if !ok {
			t.Fatalf("%s: %s doesn't match", tc.name, tc.file)
		}
		s := sc.Score(c, m, SeriesRef{Runtime: 60})
		if got := s.DynamicRangeText(); got != tc.formats || s.Satisfies.String() != tc.satisfies {
			t.Errorf("%s: read as %s, satisfying %s; want %s, satisfying %s", tc.name, got, s.Satisfies, tc.formats, tc.satisfies)
		}
	}
}

// A file scores its best place among the accepted dynamic ranges it satisfies, and one that
// satisfies none is refused.
func TestDynamicRangePlaces(t *testing.T) {
	sc := mustScoring(t, config.Scoring{})
	for _, tc := range []struct {
		file, accepted string
		want           int // -1 is refused
	}{
		{"Show.S01E01.2160p.DV.HDR10+.mkv", "DV,HDR10+,HDR,SDR", 3},
		{"Show.S01E01.2160p.HDR10Plus.mkv", "DV,HDR10+,HDR,SDR", 2},
		{"Show.S01E01.2160p.HDR.mkv", "DV,HDR10+,HDR,SDR", 1},
		{"Show.S01E01.2160p.mkv", "DV,HDR10+,HDR,SDR", 0},
		{"Show.S01E01.2160p.HDR.DV.mkv", "HDR,SDR", 3}, // a hybrid plays as HDR
		{"Show.S01E01.2160p.DV.mkv", "HDR,SDR", -1},    // profile 5 has no fallback
		{"Show.S01E01.2160p.HLG.mkv", "SDR", 3},
		{"Show.S01E01.2160p.mkv", "HDR", -1},
		{"Show.S01E01.2160p.HDR.mkv", "SDR", -1},
		{"Show.S01E01.2160p.HDR.mkv", "SDR,HDR", 2},
	} {
		ds, err := tv.ParseDynamicRanges(tc.accepted)
		if err != nil {
			t.Fatal(err)
		}
		s := sc.Score(tv.Candidate{Filename: tc.file, Size: sized(80)}, Match{Span: 1, ByFilename: true, TagsFrom: 2},
			SeriesRef{Runtime: 60, DynamicRange: ds})
		switch {
		case tc.want < 0 && (s.Refused == "" || !s.RefusedDynamicRange):
			t.Errorf("%s under %s not refused", tc.file, tc.accepted)
		case tc.want >= 0 && (s.Refused != "" || s.DynamicRange != tc.want):
			t.Errorf("%s under %s = %d (%q), want %d", tc.file, tc.accepted, s.DynamicRange, s.Refused, tc.want)
		}
	}
}

// A hard reason wins over a refusal, since a release that can't be had isn't one to overrule.
func TestDisqualifiedIsNotRefused(t *testing.T) {
	sc0 := mustScoring(t, config.Scoring{})
	both := sc0.Score(tv.Candidate{Filename: "Show.S01E01.2160p.HDR10+.DV.mkv", Size: sized(80)}, Match{Span: 1, ByFilename: true, TagsFrom: 2},
		SeriesRef{Runtime: 60, Resolutions: tv.Resolutions{tv.ResolutionHD}, DynamicRange: tv.DynamicRanges{tv.DynamicRangeSDR}})
	if got := both.RefusedWhat(); got != "2160p in Dolby Vision and HDR10+" {
		t.Errorf("refused for both: %q", got)
	}

	sc := mustScoring(t, config.Scoring{})
	s := sc.Score(tv.Candidate{Filename: "Show.S01E01.2160p.HDR.rar", Size: sized(80)}, Match{Span: 1, ByFilename: true, TagsFrom: 2},
		SeriesRef{Runtime: 60, Resolutions: tv.Resolutions{tv.ResolutionHD}, DynamicRange: tv.DynamicRanges{tv.DynamicRangeSDR}})
	if s.Disqualified == "" || s.Refused != "" || s.RefusedWhat() != "" {
		t.Errorf("disqualified %q, refused %q (%q)", s.Disqualified, s.Refused, s.RefusedWhat())
	}
}

// The explanation names where the resolution and dynamic range placed, and how the dynamic
// range was read.
func TestPlaceExplanations(t *testing.T) {
	sc := mustScoring(t, config.Scoring{})
	score := func(file string, rs tv.Resolutions) Score {
		return sc.Score(tv.Candidate{Filename: file, Size: sized(40)}, Match{Span: 1, ByFilename: true, TagsFrom: 2},
			SeriesRef{Runtime: 60, Resolutions: rs})
	}
	uhdHD := tv.Resolutions{tv.ResolutionUHD, tv.ResolutionHD}
	for _, tc := range []struct{ got, want string }{
		{score("Show.S01E01.2160p.HDR10Plus.mkv", uhdHD).ResolutionPlace(), "2160p, first of UHD, HD"},
		{score("Show.S01E01.720p.mkv", uhdHD).ResolutionPlace(), "720p, HD's second place (third of UHD, HD)"},
		{score("Show.S01E01.480p.mkv", uhdHD).ResolutionPlace(), "SD, not among UHD, HD"},
		{score("Show.S01E01.2160p.HDR10Plus.mkv", uhdHD).DynamicRangePlace(), "HDR10+, read from HDR10Plus, second of DV, HDR10+, HDR, SDR"},
		{score("Show.S01E01.2160p.mkv", uhdHD).DynamicRangePlace(), "SDR, untagged, fourth of DV, HDR10+, HDR, SDR"},
		{score("Show.S01E01.1080p.SDR.mkv", uhdHD).DynamicRangePlace(), "SDR, read from SDR, fourth of DV, HDR10+, HDR, SDR"},
		{sc.Score(tv.Candidate{Filename: "Show.S01E01.2160p.DV.mkv", Size: sized(80)}, Match{Span: 1, ByFilename: true, TagsFrom: 2},
			SeriesRef{Runtime: 60, DynamicRange: tv.DynamicRanges{tv.DynamicRangeSDR}}).DynamicRangePlace(),
			"Dolby Vision, read from DV, plays only as DV, not among SDR"},
	} {
		if tc.got != tc.want {
			t.Errorf("got %q, want %q", tc.got, tc.want)
		}
	}
}

// A stored score from before the tag start was kept is re-ranked by matching the filename again
// to find the code, so a series with "HDR" in its title isn't read as HDR. A filename that no
// longer matches has its tags read from the whole name.
func TestRescoreFindsTagsAgain(t *testing.T) {
	sc := mustScoring(t, config.Scoring{})
	eps := []EpisodeRef{{ID: 1, Season: 1, Episode: 1}}
	old := []byte(`{"strict":true,"single_episode":true,"filename_match":true,"resolution":2}`)
	c := tv.Candidate{Filename: "HDR.Lovers.S01E01.1080p.mkv", Size: sized(40), ScoreDetail: old}

	s := sc.Rescore(c, SeriesRef{Name: "HDR Lovers", Runtime: 60}, eps)
	if s.DynamicRangeText() != "SDR" || s.TagsFrom != 3 || s.Layout != ScoreLayout || !s.Strict || !s.SingleEpisode {
		t.Errorf("re-matched: %s from token %d, layout %d, strict %t, single %t", s.DynamicRangeText(), s.TagsFrom,
			s.Layout, s.Strict, s.SingleEpisode)
	}
	if s := sc.Rescore(c, SeriesRef{Name: "Renamed", Runtime: 60}, eps); s.DynamicRangeText() != "HDR10" || s.TagsFrom != 0 {
		t.Errorf("no longer matching: %s from token %d, want the whole name read", s.DynamicRangeText(), s.TagsFrom)
	}
	// A score that records where its tags start is taken at its word.
	kept := tv.Candidate{Filename: c.Filename, Size: c.Size,
		ScoreDetail: []byte(`{"strict":true,"single_episode":true,"filename_match":true,"tags_from":3,"layout":2}`)}
	if s := sc.Rescore(kept, SeriesRef{Name: "Renamed", Runtime: 60}, eps); s.DynamicRangeText() != "SDR" {
		t.Errorf("stored tag start: read %s", s.DynamicRangeText())
	}
}

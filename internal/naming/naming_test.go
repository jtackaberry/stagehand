package naming

import (
	"strings"
	"testing"

	"go.urandom.ca/stagehand/internal/tv"
)

// defaults mirrors the shipped configuration, which is what most libraries will be named by.
var defaults = Format{
	Rename:    true,
	Separator: "_",
	SeasonDir: "s{{.Season}}",
	Code:      `s{{printf "%02d" .Season}}e{{printf "%02d" .Episode}}{{if .EndEpisode}}-e{{printf "%02d" .EndEpisode}}{{end}}`,
	Date:      "2006.01.02",
	Episode:   "{{.SafeShow}}-{{.Code}}.{{.SafeTitle}}",
}

func ep(season, episode int, name, airdate string) *tv.Episode {
	return &tv.Episode{Season: season, Episode: episode, Name: name, Airdate: airdate}
}

func TestPath(t *testing.T) {
	long := strings.Repeat("Ö", 200)
	for _, tc := range []struct {
		name   string
		format func(*Format)
		req    Request
		want   string
	}{
		{"single", nil,
			Request{Show: "Grey's Anatomy", Episodes: []*tv.Episode{ep(3, 7, "Where the Boys Are", "")}, Ext: "mkv"},
			"s3/Greys_Anatomy-s03e07.Where_the_Boys_Are.mkv"},
		{"title starting with a number", nil,
			Request{Show: "Show", Episodes: []*tv.Episode{ep(1, 2, "24 Hours: Part 1?", "")}, Ext: "mkv"},
			"s1/Show-s01e02.24_Hours_Part_1.mkv"},
		{"multi-episode range with parts collapsed", nil,
			Request{Show: "Show", Episodes: []*tv.Episode{ep(1, 1, "Pilot (1)", ""), ep(1, 2, "Pilot (2)", "")}, Ext: "mkv"},
			"s1/Show-s01e01-e02.Pilot.mkv"},
		{"multi-episode with distinct titles", nil,
			Request{Show: "Show", Episodes: []*tv.Episode{ep(2, 9, "Rose's Turn", ""), ep(2, 10, "Exit (1)", "")}, Ext: "mp4"},
			"s2/Show-s02e09-e10.Roses_Turn--Exit_1.mp4"},
		{"date series", nil,
			Request{Show: "The Daily Show", Identifier: tv.IdentifierDate, Episodes: []*tv.Episode{ep(2024, 50, "Guest", "2024-03-05")}, Ext: "mkv"},
			"s2024/The_Daily_Show-2024.03.05.Guest.mkv"},
		{"date series without an air date falls back to the code", nil,
			Request{Show: "Daily", Identifier: tv.IdentifierDate, Episodes: []*tv.Episode{ep(2024, 50, "Guest", "")}, Ext: "mkv"},
			"s2024/Daily-s2024e50.Guest.mkv"},
		{"unsafe variables keep punctuation but not slashes", func(f *Format) { f.Episode = "{{.Show}} - {{.Code}} - {{.Title}}" },
			Request{Show: "Grey's Anatomy", Episodes: []*tv.Episode{ep(1, 1, "A/B: C?", "")}, Ext: "mkv"},
			"s1/Grey's_Anatomy_-_s01e01_-_A_B_C.mkv"},
		{"unnamed episodes leave no dangling joiner", nil,
			Request{Show: "Show", Episodes: []*tv.Episode{ep(1, 1, "", ""), ep(1, 2, "", "")}, Ext: "mkv"},
			"s1/Show-s01e01-e02.mkv"},
		{"flat layout", func(f *Format) { f.SeasonDir = "" },
			Request{Show: "Show", Episodes: []*tv.Episode{ep(1, 1, "Pilot", "")}, Ext: "mkv"},
			"Show-s01e01.Pilot.mkv"},
		{"rename off keeps the release name", func(f *Format) { f.Rename = false },
			Request{Show: "Show", Episodes: []*tv.Episode{ep(1, 1, "Pilot", "")}, Ext: "mkv", Release: "Show.S01E01.720p: x264.bin"},
			"s1/Show.S01E01.720p_x264.mkv"},
		{"empty title and trailing dots", func(f *Format) { f.Episode = "{{.SafeTitle}}" },
			Request{Show: "Show", Episodes: []*tv.Episode{ep(1, 1, "...", "")}, Ext: "mkv"},
			"s1/_.mkv"},
		{"long names are cut at a rune boundary", func(f *Format) { f.Episode = "{{.SafeTitle}}" },
			Request{Show: "Show", Episodes: []*tv.Episode{ep(1, 1, long, "")}, Ext: "mkv"},
			"s1/" + strings.Repeat("Ö", 125) + ".mkv"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := defaults
			if tc.format != nil {
				tc.format(&f)
			}
			n, err := Compile(f)
			if err != nil {
				t.Fatal(err)
			}
			got, err := n.Path(tc.req)
			if err != nil {
				t.Fatal(err)
			}
			if got != tc.want {
				t.Errorf("got  %s\nwant %s", got, tc.want)
			}
		})
	}
}

func TestPathRefusesNonConsecutive(t *testing.T) {
	n, err := Compile(defaults)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := n.Path(Request{Show: "Show", Ext: "mkv",
		Episodes: []*tv.Episode{ep(1, 2, "A", ""), ep(1, 4, "B", "")}}); err == nil {
		t.Error("named episodes 2 and 4 as one file, which no media server can express")
	}
}

// An unknown field only fails when the template evaluates it, so a typo down the
// multi-episode arm must still be caught at load.
func TestCompileCatchesBadFieldInEitherArm(t *testing.T) {
	f := defaults
	f.Code = `s{{.Season}}e{{.Episode}}{{if .EndEpisode}}-e{{.EndEpsiode}}{{end}}`
	if _, err := Compile(f); err == nil {
		t.Error("accepted a misspelled field in the multi-episode branch")
	}
	f = defaults
	f.Episode = `{{.SafeShow}}-{{if .Date}}{{.Date}}{{else}}{{.Cdoe}}{{end}}`
	if _, err := Compile(f); err == nil {
		t.Error("accepted a misspelled field in the unknown air date branch")
	}
}

func TestSafe(t *testing.T) {
	for in, want := range map[string]string{
		"Don't Stop":            "Dont_Stop",
		"Marvel’s Agents":       "Marvels_Agents",
		"What If...?":           "What_If...",
		"Q&A (Part 1)":          "Q_A_Part_1",
		"Amélie: 東京":            "Amélie_東京",
		"-- dashes":             "dashes",
		"$HOME `cmd` \"quote\"": "HOME_cmd_quote",
		"a _ b":                 "a_b",
	} {
		if got := Safe(in, "_"); got != want {
			t.Errorf("Safe(%q) = %q, want %q", in, got, want)
		}
	}
	// A space separator would itself need quoting, except on Windows where spaces are the
	// norm.
	defer func(ok bool) { spaceSeparatorOK = ok }(spaceSeparatorOK)
	for ok, want := range map[bool]string{false: "a_b", true: "a b"} {
		spaceSeparatorOK = ok
		if got := Safe("a: b", " "); got != want {
			t.Errorf("with a space separator and spaceSeparatorOK=%v got %q, want %q", ok, got, want)
		}
	}
}

// The season directory renders from the same variables as the episode, not a subset that
// happens to pass validation.
func TestSeasonDirSeesAllFields(t *testing.T) {
	f := defaults
	f.SeasonDir = "{{.Show}} Season {{.Season}}"
	n, err := Compile(f)
	if err != nil {
		t.Fatal(err)
	}
	got, err := n.Path(Request{Show: "Show", Episodes: []*tv.Episode{ep(1, 1, "", "")}, Ext: "mkv"})
	if err != nil {
		t.Fatal(err)
	}
	if want := "Show_Season_1/Show-s01e01.mkv"; got != want {
		t.Errorf("got %s, want %s", got, want)
	}
}

func TestCompileRefusesPathSeparator(t *testing.T) {
	f := defaults
	f.Separator = "/"
	if _, err := Compile(f); err == nil {
		t.Error(`accepted "/" as a separator, which lets a title name a path outside the directory`)
	}
}

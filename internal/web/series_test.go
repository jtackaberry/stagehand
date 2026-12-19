package web

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"go.urandom.ca/stagehand/internal/app"
	"go.urandom.ca/stagehand/internal/config"
	"go.urandom.ca/stagehand/internal/events"
	"go.urandom.ca/stagehand/internal/manager"
	"go.urandom.ca/stagehand/internal/store"
	"go.urandom.ca/stagehand/internal/tv"

	_ "modernc.org/sqlite"
)

// The page opens the season with the next episode to air, or else the latest aired, and lists
// seasons newest first with the specials last.
func TestSeasons(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	ep := func(season, episode int, airdate string) manager.EpisodeFacts {
		return manager.EpisodeFacts{Episode: &tv.Episode{ID: int64(season*100 + episode), Season: season, Episode: episode, Airdate: airdate}}
	}
	for _, c := range []struct {
		name string
		eps  []manager.EpisodeFacts
		want int
	}{
		{"next to air", []manager.EpisodeFacts{ep(1, 1, "2025-01-01"), ep(2, 1, "2026-05-01"), ep(2, 2, "2026-07-01"), ep(3, 1, "2026-09-01")}, 2},
		{"latest aired", []manager.EpisodeFacts{ep(1, 1, "2025-01-01"), ep(2, 1, "2026-05-01"), ep(0, 1, "2026-05-20")}, 2},
		{"no dates", []manager.EpisodeFacts{ep(1, 1, ""), ep(2, 1, ""), ep(0, 1, "")}, 2},
		{"only specials", []manager.EpisodeFacts{ep(0, 1, ""), ep(0, 2, "")}, 0},
	} {
		if got := currentSeason(c.eps, now, tv.Schedule{}); got != c.want {
			t.Errorf("%s: current season %d, want %d", c.name, got, c.want)
		}
	}

	var rows []seriesRow
	for _, f := range []manager.EpisodeFacts{ep(0, 1, ""), ep(1, 1, ""), ep(1, 2, ""), ep(2, 1, ""), ep(10, 1, "")} {
		rows = append(rows, seriesRow{Facts: f, State: manager.EpisodeState{State: manager.StateIgnored}})
	}
	seasons := groupSeasons(rows, 1)
	var order []int
	for _, s := range seasons {
		order = append(order, s.Number)
	}
	if want := []int{10, 2, 1, 0}; len(order) != len(want) || order[0] != 10 || order[1] != 2 || order[2] != 1 || order[3] != 0 {
		t.Errorf("seasons in order %v, want %v", order, want)
	}
	if s := seasons[2]; !s.Current || len(s.Rows) != 2 || len(s.Counts) != 1 || s.Counts[0].N != 2 {
		t.Errorf("season 1 = %+v, want current with its 2 episodes counted", s)
	}
}

// Each season lists its episodes by air date, latest first: an episode with no date yet at the
// top, and those aired the same day by episode number, highest first.
func TestEpisodesNewestFirst(t *testing.T) {
	ep := func(episode int, airdate string) seriesRow {
		return seriesRow{Facts: manager.EpisodeFacts{Episode: &tv.Episode{ID: int64(episode), Season: 1, Episode: episode, Airdate: airdate}}}
	}
	rows := []seriesRow{ep(1, "2026-01-01"), ep(2, "2026-01-08"), ep(3, "2026-01-08"), ep(4, "2026-01-15"), ep(5, ""), ep(6, "")}
	var got []int
	for _, r := range groupSeasons(rows, 1)[0].Rows {
		got = append(got, r.Facts.Episode.Episode)
	}
	if want := []int{6, 5, 4, 3, 2, 1}; !slices.Equal(got, want) {
		t.Errorf("episodes %v, want %v", got, want)
	}
	// Dates win over numbers when they disagree, as they do when an episode is reordered.
	rows = []seriesRow{ep(1, "2026-02-01"), ep(2, "2026-01-01")}
	got = nil
	for _, r := range groupSeasons(rows, 1)[0].Rows {
		got = append(got, r.Facts.Episode.Episode)
	}
	if want := []int{1, 2}; !slices.Equal(got, want) {
		t.Errorf("episodes %v, want %v", got, want)
	}
}

// A series page listens to its own series, to changes another process made (which name no
// series), and to operations covering it, and to nothing else's.
func TestAboutSeries(t *testing.T) {
	about := aboutSeries(3)
	for _, c := range []struct {
		ev   events.Event
		want bool
	}{
		{events.Event{Topic: events.TopicSeries, SeriesID: 3}, true},
		{events.Event{Topic: events.TopicSeries, SeriesID: 4}, false},
		{events.Event{Topic: events.TopicSeries}, true},
		{events.Event{Topic: events.TopicQueue}, true},
		{events.Event{Topic: events.TopicTask, Task: &events.Task{SeriesIDs: []int64{3}}}, true},
		{events.Event{Topic: events.TopicTask, Task: &events.Task{All: true}}, true},
		{events.Event{Topic: events.TopicTask, Task: &events.Task{SeriesIDs: []int64{4}}}, false},
	} {
		if got := about(c.ev); got != c.want {
			t.Errorf("%+v: %t, want %t", c.ev, got, c.want)
		}
	}
}

// A switch posts a hidden false ahead of its checkbox, so a switch turned on sends both, and
// the setting saved is the last.
func TestSwitchSettingSendsLastValue(t *testing.T) {
	form := url.Values{"paused": {"false", "true"}}
	req := httptest.NewRequest("POST", "/series/1/settings", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	field, value, err := settingFromForm(req)
	if err != nil || field != "paused" || value != "true" {
		t.Errorf("got %q=%q, %v; want paused=true", field, value, err)
	}
}

// A row of boxes sends a hidden empty value and then the boxes checked, in page order. The
// setting is written in the default order, and none checked still names the setting, for the
// manager to refuse.
func TestToggleSettingValue(t *testing.T) {
	for _, tc := range []struct {
		form  url.Values
		field string
		want  string
	}{
		{url.Values{"resolutions": {"", "SD", "UHD"}}, "resolutions", "UHD,SD"},
		{url.Values{"dynamic_range": {"", "SDR", "HDR10+"}}, "dynamic_range", "HDR10+,SDR"},
		{url.Values{"resolutions": {""}}, "resolutions", ""},
	} {
		req := httptest.NewRequest("POST", "/series/1/settings", strings.NewReader(tc.form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		field, value, err := settingFromForm(req)
		if err != nil || field != tc.field || value != tc.want {
			t.Errorf("%v: got %q=%q, %v; want %s=%q", tc.form, field, value, err, tc.field, tc.want)
		}
	}
}

// Also known as lists each title as matching reads it once, in its first spelling, none that
// reads as the name, and orders them: the user's languages, then Latin script, then the rest.
func TestAlsoKnownAs(t *testing.T) {
	s := settingsView{seriesView: seriesView{
		Series: &tv.Series{SeriesInfo: tv.SeriesInfo{Name: "Frieren: Beyond Journey's End", AltTitles: []tv.AltTitle{
			{Name: "葬送のフリーレン", Language: "jpn"},
			{Name: "Sousou no Frieren"},
			{Name: "Frieren: Más allá del final del viaje", Language: "spa"},
			{Name: "Фрірен", Language: "ukr"},
			{Name: "Frieren - Beyond Journeys End", Language: "eng"},
			{Name: "Sōsō no Furīren"},
			{Name: "SOUSOU NO FRIEREN"},
			{Name: "Frieren", Language: "deu"},
		}}},
		Detail: &manager.SeriesDetail{Audio: []string{"jpn"}, Language: "deu"},
	}}
	got := strings.Join(s.alsoKnownAs(), " | ")
	want := "葬送のフリーレン | Frieren | Sousou no Frieren | Frieren: Más allá del final del viaje | Sōsō no Furīren | Фрірен"
	if got != want {
		t.Errorf("alsoKnownAs =\n%s\nwant\n%s", got, want)
	}
}

// The summary beside the series facts names the resolutions and the audio the series' downloads
// prefer: its own preference, or the default when it has none, keeping "original" as the
// word. Paused comes last, and only when it is.
func TestSettingsSummary(t *testing.T) {
	for _, tc := range []struct {
		name     string
		sub      tv.Subscription
		defaults []string
		want     string
	}{
		{"own audio", tv.Subscription{Resolutions: tv.Resolutions{tv.ResolutionHD}, Audio: []string{"en", "Original"}}, []string{"jpn"}, "HD · English, original"},
		{"default audio, paused", tv.Subscription{Resolutions: tv.Resolutions{tv.ResolutionUHD, tv.ResolutionHD}, Paused: true}, []string{"original"}, "UHD, HD · original"},
		{"no preference", tv.Subscription{Resolutions: tv.Resolutions{tv.ResolutionHD}}, nil, "HD · any audio"},
	} {
		s := newSettingsView(seriesView{
			Series: &tv.Series{Subscription: tc.sub},
			Detail: &manager.SeriesDetail{DefaultAudio: tc.defaults},
		})
		if got := s.summary(); got != tc.want {
			t.Errorf("%s: summary = %q, want %q", tc.name, got, tc.want)
		}
	}
}

// A series page asked for an episode renders that episode's season open, as the current one is,
// and names the episode for the client to scroll to. An episode that isn't on the page, or
// isn't an id at all, gets the page as it would have been.
func TestSeriesPageLandsOnEpisode(t *testing.T) {
	ctx := context.Background()
	loader := config.New()
	if _, err := loader.Load(nil, []string{
		"database.sqlite.path=" + filepath.Join(t.TempDir(), "db.sqlite"),
		"misc.tvdir=" + t.TempDir(), "misc.logdir=", "searchers.enabled=",
	}); err != nil {
		t.Fatal(err)
	}
	a, err := app.Open(ctx, loader, app.Options{Migrate: true})
	if err != nil {
		t.Fatal(err)
	}
	m := manager.New(ctx, a, manager.Options{UserAgent: "test"})
	t.Cleanup(func() {
		m.Close(context.Background())
		a.Close()
	})

	// Both seasons have aired, so the later one is current and the earlier is closed.
	r := tv.SeriesRefresh{Preferred: "a", Sources: []tv.SeriesSource{{Provider: "a", ID: "1", Info: tv.SeriesInfo{Name: "Some Show"}}}}
	for _, ep := range []struct{ season, episode int }{{1, 1}, {2, 1}} {
		r.Episodes.Groups = append(r.Episodes.Groups, tv.EpisodeGroup{Status: tv.StatusHave,
			Members: []tv.ProviderEpisode{{Provider: "a", ProviderID: strconv.Itoa(ep.season), Season: ep.season, Episode: ep.episode,
				Name: "Part", Airdate: "2020-0" + strconv.Itoa(ep.season) + "-01"}}})
	}
	sub := tv.Subscription{Preferred: "a", Resolutions: tv.Resolutions{tv.ResolutionHD}, DynamicRange: tv.AllDynamicRanges, Path: "Some_Show", Identifier: tv.IdentifierEpcode}
	id, err := a.Store.AddSeries(ctx, sub, r)
	if err != nil {
		t.Fatal(err)
	}
	eps, err := a.Store.ListEpisodes(ctx, store.EpisodeFilter{SeriesID: &id})
	if err != nil {
		t.Fatal(err)
	}
	var first, other int64 // An episode of season 1, and of no series at all.
	for _, e := range eps {
		if e.Season == 1 {
			first = e.ID
		}
		other = max(other, e.ID+1000)
	}

	w := New(m, "")
	defer w.Shutdown()
	mux := http.NewServeMux()
	w.Routes(mux)
	page := func(query string) string {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest("GET", "/series/"+strconv.FormatInt(id, 10)+query, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s: status %d", query, rec.Code)
		}
		return rec.Body.String()
	}
	open := func(body string, season int) string {
		m := regexp.MustCompile(`<section id="season-` + strconv.Itoa(season) + `"[^>]*data-default-open="(\w+)"`).FindStringSubmatch(body)
		if m == nil {
			t.Fatalf("season %d not in the page", season)
		}
		return m[1]
	}
	target := regexp.MustCompile(`id="series-page"[^>]*data-target="(\d+)"`)

	plain := page("")
	if open(plain, 2) != "true" || open(plain, 1) != "false" || target.MatchString(plain) {
		t.Fatalf("the page with no episode asked for has season 2 open and season 1 closed, and no target")
	}
	landed := page("?episode=" + strconv.FormatInt(first, 10))
	if open(landed, 1) != "true" || open(landed, 2) != "true" {
		t.Errorf("asked for an episode of season 1, season 1 open = %s, season 2 open = %s, want both", open(landed, 1), open(landed, 2))
	}
	if got := target.FindStringSubmatch(landed); got == nil || got[1] != strconv.FormatInt(first, 10) {
		t.Errorf("target = %v, want %d", got, first)
	}
	for _, q := range []string{"?episode=" + strconv.FormatInt(other, 10), "?episode=nonsense", "?episode=-3"} {
		if got := page(q); open(got, 1) != "false" || open(got, 2) != "true" || target.MatchString(got) {
			t.Errorf("%s: the page isn't the one with no episode asked for", q)
		}
	}
}

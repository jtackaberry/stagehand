package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"go.urandom.ca/stagehand/internal/tv"
)

// fakeTVmaze is a stand-in for the API, keyed by path.
type fakeTVmaze struct {
	t      *testing.T
	server *httptest.Server
	paths  map[string]http.HandlerFunc
}

func newFakeTVmaze(t *testing.T) *fakeTVmaze {
	fake := &fakeTVmaze{t: t, paths: map[string]http.HandlerFunc{}}
	fake.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if handler, ok := fake.paths[r.URL.Path]; ok {
			handler(w, r)
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(fake.server.Close)
	return fake
}

func (f *fakeTVmaze) provider() *TVmaze {
	client := NewTVmaze(TVmazeOptions{})
	client.baseURL = f.server.URL
	return client
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

// Episodes come embedded in the show request, and specials are deliberately not asked for: they
// arrive with a null episode number, which is not something an episode identified by season and
// number can represent. See the comment in Series.
func TestSeriesEmbedsEpisodesWithoutSpecials(t *testing.T) {
	fake := newFakeTVmaze(t)
	var asked string
	fake.paths["/shows/82"] = func(w http.ResponseWriter, r *http.Request) {
		asked = r.URL.RawQuery
		writeJSON(w, map[string]any{
			"id":   82,
			"name": "Game of Thrones",
			"_embedded": map[string]any{"episodes": []any{
				map[string]any{"id": 1, "season": 0, "number": 1, "name": "Special"},
				map[string]any{"id": 2, "season": 1, "number": 1, "name": "Winter Is Coming"},
			}, "akas": []any{map[string]any{"name": "Taht Oyunları", "country": map[string]any{"code": "TR"}}}},
		})
	}

	series, err := fake.provider().Series(context.Background(), "82", "")
	if err != nil {
		t.Fatal(err)
	}
	if q, _ := url.ParseQuery(asked); !slices.Contains(q["embed[]"], "episodes") || !slices.Contains(q["embed[]"], "akas") {
		t.Errorf("the show was fetched with %q, which does not embed episodes and akas", asked)
	}
	// The other titles come in the same request.
	if !slices.Equal(series.AltTitles, []tv.AltTitle{{Name: "Taht Oyunları"}}) {
		t.Errorf("alt titles = %q, want the aka", series.AltTitles)
	}
	// Series can only fetch the main list, so that's the only one it offers, and it doesn't
	// ask which others exist (the fake would answer that with a 404).
	if !slices.Equal(series.Orderings, []Ordering{tvmazeMainList}) {
		t.Errorf("orderings = %+v, want just the main list", series.Orderings)
	}
	if strings.Contains(asked, "specials") {
		t.Errorf("the show was fetched with %q, which asks for episodes that have no number", asked)
	}
	if len(series.Episodes) != 2 {
		t.Errorf("episodes = %+v, want both", series.Episodes)
	}
}

// This is the only provider that publishes a moment rather than a date, and it is worth having:
// an episode airing at 22:00 Eastern did not air on the following UTC day.
func TestAirstampBecomesAnExactTime(t *testing.T) {
	fake := newFakeTVmaze(t)
	fake.paths["/shows/1"] = func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{
			"id": 1, "name": "Example",
			"_embedded": map[string]any{"episodes": []any{
				map[string]any{"id": 1, "season": 1, "number": 1, "airdate": "2011-04-17", "airstamp": "2011-04-17T22:00:00-04:00"},
				map[string]any{"id": 2, "season": 1, "number": 2, "airdate": "2011-04-24"},
				map[string]any{"id": 3, "season": 1, "number": 3, "airstamp": "not a time"},
			}},
		})
	}

	series, err := fake.provider().Series(context.Background(), "1", "")
	if err != nil {
		t.Fatal(err)
	}
	first := series.Episodes[0]
	if first.AirsAt == nil {
		t.Fatal("AirsAt is nil, but an airstamp was supplied")
	}
	if got := first.AirsAt.Format(time.RFC3339); got != "2011-04-17T22:00:00-04:00" {
		t.Errorf("AirsAt = %s, want the offset preserved rather than shifted", got)
	}
	if series.Episodes[1].AirsAt != nil {
		t.Error("AirsAt was set for an episode with no airstamp")
	}
	if series.Episodes[2].AirsAt != nil {
		t.Error("an unreadable airstamp produced a time rather than nothing")
	}
}

// Summaries arrive as HTML. The field has to mean the same thing whichever provider filled it
// in, or comparing two providers' answers becomes a question about markup.
func TestPlainText(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ in, want string }{
		{"<p>Nine noble families.</p>", "Nine noble families."},
		{"<p>One.</p><p>Two.</p>", "One. Two."},
		{"<b>Bold</b> and <i>italic</i>", "Bold and italic"},
		{"Fire &amp; Blood", "Fire & Blood"},
		{"", ""},
		{"already plain", "already plain"},
	} {
		if got := plainText(tc.in); got != tc.want {
			t.Errorf("plainText(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestTVmazeStatusMapping(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		in   string
		want string
	}{
		{"Running", "running"},
		{"Ended", "ended"},
		{"To Be Determined", "unknown"},
		{"In Development", "unknown"},
		{"", "unknown"},
	} {
		if got := tvmazeStatus(tc.in).String(); got != tc.want {
			t.Errorf("tvmazeStatus(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestSeriesMapsExternalsIntoRefs(t *testing.T) {
	fake := newFakeTVmaze(t)
	fake.paths["/shows/82"] = func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{
			"id": 82, "name": "Game of Thrones", "premiered": "2011-04-17",
			"runtime": 60, "status": "Ended",
			"schedule":  map[string]any{"time": "21:00"},
			"genres":    []string{" Drama ", "Fantasy"},
			"type":      "Scripted",
			"image":     map[string]any{"medium": "small.jpg", "original": "big.jpg"},
			"externals": map[string]any{"thetvdb": 121361, "imdb": "tt0944947", "tvrage": 24493},
			"_embedded": map[string]any{"episodes": []any{}},
		})
	}

	series, err := fake.provider().Series(context.Background(), "82", "")
	if err != nil {
		t.Fatal(err)
	}
	if got := series.Refs[tv.RefKindTheTVDB]; got != "121361" {
		t.Errorf("thetvdb ref = %q, want the numeric external as a string", got)
	}
	if got := series.Refs[tv.RefKindIMDB]; got != "tt0944947" {
		t.Errorf("imdb ref = %q", got)
	}
	if got := series.Poster; got != "big.jpg" {
		t.Errorf("poster = %q, want the original rather than the thumbnail", got)
	}
	if fmt.Sprint(series.Genres) != "[drama fantasy]" {
		t.Errorf("genres = %v, want them trimmed and lowercased, without the Scripted type", series.Genres)
	}

	// A talk show's type is where TVmaze says so, and it joins the genres.
	fake.paths["/shows/263"] = func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{"id": 263, "name": "Last Week Tonight", "type": "Talk Show",
			"genres": []string{"Comedy"}, "_embedded": map[string]any{"episodes": []any{}}})
	}
	talk, err := fake.provider().Series(context.Background(), "263", "")
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(talk.Genres) != "[comedy talk show]" {
		t.Errorf("talk show genres = %v, want the type folded in", talk.Genres)
	}
	if series.Airtime != "21:00" {
		t.Errorf("airtime = %q", series.Airtime)
	}
}

// A miss has to arrive as ErrNotFound. A generic error would make "no such series" look like a
// failure, and the caller cannot tell those apart from the message alone.
func TestResolve(t *testing.T) {
	fake := newFakeTVmaze(t)
	fake.paths["/lookup/shows"] = func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("thetvdb") == "121361" {
			// The real API redirects to the show, which the client follows.
			writeJSON(w, map[string]any{"id": 82, "name": "Game of Thrones"})
			return
		}
		http.NotFound(w, r)
	}

	client := fake.provider()
	got, err := client.Resolve(context.Background(), tv.RefKindTheTVDB, "121361")
	if err != nil {
		t.Fatal(err)
	}
	if got != "82" {
		t.Errorf("resolved to %q, want 82", got)
	}

	if _, err := client.Resolve(context.Background(), tv.RefKindTheTVDB, "999"); !errors.Is(err, ErrNotFound) {
		t.Errorf("a miss returned %v, want ErrNotFound", err)
	}
	if _, err := client.Resolve(context.Background(), tv.RefKindTMDB, "1"); err == nil {
		t.Error("a reference kind this provider cannot look up was accepted")
	}
}

// The window has to cover the age of the watermark, and the thresholds sit inside each window so
// that a poll running a little late does not fall through a gap between them.
func TestUpdateWindow(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		age  time.Duration
		want string
		ok   bool
	}{
		{time.Hour, "day", true},
		{19 * time.Hour, "day", true},
		{21 * time.Hour, "week", true},
		{5 * 24 * time.Hour, "week", true},
		{7 * 24 * time.Hour, "month", true},
		{24 * 24 * time.Hour, "month", true},
		{40 * 24 * time.Hour, "", false},
	} {
		got, ok := updateWindow(tc.age)
		if got != tc.want || ok != tc.ok {
			t.Errorf("updateWindow(%v) = %q, %v; want %q, %v", tc.age, got, ok, tc.want, tc.ok)
		}
	}
}

// The watermark is rolled back past the edge cache lifetime on purpose. Overlapping costs a
// redundant refresh, which is idempotent, while not overlapping risks missing a change entirely.
func TestChangedSinceRollsTheWatermarkBack(t *testing.T) {
	fake := newFakeTVmaze(t)
	since := time.Now().Add(-3 * time.Hour)
	fake.paths["/updates/shows"] = func(w http.ResponseWriter, r *http.Request) {
		if got := r.URL.Query().Get("since"); got != "day" {
			t.Errorf("window = %q, want day for a three hour old watermark", got)
		}
		writeJSON(w, map[string]int64{
			"1": since.Add(time.Hour).Unix(),  // after the watermark, wanted
			"2": since.Unix(),                 // exactly at it, wanted: the boundary is inclusive
			"3": since.Add(-time.Hour).Unix(), // before it, not wanted
		})
	}

	before := time.Now()
	ids, mark, err := fake.provider().ChangedSince(context.Background(), since)
	after := time.Now()
	if err != nil {
		t.Fatal(err)
	}
	if len(ids) != 2 {
		t.Errorf("ids = %v, want the two at or after the watermark", ids)
	}

	// The clock is read inside the call, so the answer lands somewhere between these two
	// bracketing reads, less the two hour overlap. Anything outside means the rollback is
	// either missing or not the size it claims to be.
	earliest, latest := before.Add(-2*time.Hour), after.Add(-2*time.Hour)
	if mark.Before(earliest) || mark.After(latest) {
		t.Errorf("watermark %v is outside [%v, %v], so the two hour overlap is wrong", mark, earliest, latest)
	}
}

func TestChangedSinceAsksTheServer(t *testing.T) {
	fake := newFakeTVmaze(t)
	var cacheControl string
	fake.paths["/updates/shows"] = func(w http.ResponseWriter, r *http.Request) {
		cacheControl = r.Header.Get("Cache-Control")
		writeJSON(w, map[string]int64{})
	}
	if _, _, err := fake.provider().ChangedSince(context.Background(), time.Now().Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	// The window is a coarse name rather than an instant, so every poll produces the same URL.
	// Without this, a cache keyed on the URL answers "what changed lately" with whatever changed
	// the first time the question was ever asked, indefinitely.
	if !strings.Contains(cacheControl, "no-cache") {
		t.Errorf("Cache-Control = %q, want no-cache", cacheControl)
	}
}

func TestChangedSinceWithNoWatermark(t *testing.T) {
	fake := newFakeTVmaze(t)
	if _, _, err := fake.provider().ChangedSince(context.Background(), time.Time{}); !errors.Is(err, ErrFullRefreshRequired) {
		t.Errorf("err = %v, want ErrFullRefreshRequired", err)
	}
}

func TestOrderingsAlwaysReportsTheMainList(t *testing.T) {
	fake := newFakeTVmaze(t)

	// A series with no alternate lists answers with an empty array, not a 404.
	fake.paths["/shows/1/alternatelists"] = func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, []any{})
	}
	orderings, err := fake.provider().Orderings(context.Background(), "1")
	if err != nil {
		t.Fatalf("a series with no alternate lists should still report the main one: %v", err)
	}
	if len(orderings) != 1 || !orderings[0].IsDefault || orderings[0].Slug != "default" {
		t.Errorf("orderings = %+v, want just the default", orderings)
	}

	// A 404 means no such series. Reporting a main episode list for a series that does not
	// exist would be inventing one.
	if _, err := fake.provider().Orderings(context.Background(), "999"); !errors.Is(err, ErrNotFound) {
		t.Errorf("orderings for a missing series = %v, want ErrNotFound", err)
	}

	fake.paths["/shows/2/alternatelists"] = func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, []any{
			map[string]any{"id": 55, "name": "DVD Order", "dvd_release": true},
		})
	}
	orderings, err = fake.provider().Orderings(context.Background(), "2")
	if err != nil {
		t.Fatal(err)
	}
	if len(orderings) != 2 {
		t.Fatalf("orderings = %+v, want the default plus the alternate", orderings)
	}
	// These lists carry no name of their own, so one is built from what does distinguish them.
	if orderings[1].Slug != "55" || orderings[1].Name != "DVD release order" {
		t.Errorf("alternate = %+v, want it identified by its list id and described", orderings[1])
	}
}

// TVmaze sends a null episode number for a special. Decoded as a plain int that becomes zero,
// which is a real address and a different claim entirely: two specials in one season would then
// collide on the uniqueness rule that identifies every episode. The embed does not return these
// today, so this guards against the API changing rather than against what it does now.
func TestEpisodesWithNoNumberAreSkipped(t *testing.T) {
	fake := newFakeTVmaze(t)
	fake.paths["/shows/1"] = func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{
			"id": 1, "name": "Example",
			"_embedded": map[string]any{"episodes": []any{
				map[string]any{"id": 1, "season": 1, "number": 1, "name": "Real", "type": "regular"},
				map[string]any{"id": 2, "season": 1, "number": nil, "name": "Inside Example", "type": "insignificant_special"},
				map[string]any{"id": 3, "season": 1, "number": nil, "name": "Another Special", "type": "insignificant_special"},
				map[string]any{"id": 4, "season": nil, "number": 2, "name": "Seasonless", "type": "regular"},
			}},
		})
	}

	series, err := fake.provider().Series(context.Background(), "1", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(series.Episodes) != 1 {
		t.Fatalf("kept %d episodes, want only the one that can be addressed: %+v",
			len(series.Episodes), series.Episodes)
	}
	if series.Episodes[0].Name != "Real" {
		t.Errorf("kept %q, want Real", series.Episodes[0].Name)
	}
	// A genuine season 0 episode with a real number is addressable and must survive, since that
	// is how the other provider models specials and how release names name them.
	if series.Episodes[0].Episode == 0 {
		t.Error("a real episode number was lost")
	}
}

// The case that was broken: TVmaze finds nothing for "Stargate SG 1", so the hyphen must
// survive into the first query.
func TestTVmazeSearchKeepsARealHyphen(t *testing.T) {
	fake := newFakeTVmaze(t)
	var seen []string
	fake.paths["/search/shows"] = func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query().Get("q")
		seen = append(seen, q)
		if q == "Stargate SG-1" {
			fmt.Fprint(w, `[{"show": {"id": 204, "name": "Stargate SG·1"}}]`)
			return
		}
		fmt.Fprint(w, `[]`)
	}
	results, err := fake.provider().Search(context.Background(), "Stargate SG-1")
	if err != nil {
		t.Fatal(err)
	}
	if len(results) != 1 || len(seen) != 1 {
		t.Errorf("asked for %v, got %d results; want one query and one result", seen, len(results))
	}
}

// A mistyped code in the table would silently make that language unknown.
func TestTVmazeLanguages(t *testing.T) {
	for name := range tvmazeLanguages {
		if tvmazeLanguage(name) == "" {
			t.Errorf("%s doesn't resolve", name)
		}
	}
	if got := tvmazeLanguage("Japanese"); got != "jpn" {
		t.Errorf("Japanese = %q", got)
	}
}

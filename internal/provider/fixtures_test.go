package provider

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"go.urandom.ca/stagehand/internal/tv"
)

// These tests run the real client code against responses actually captured from the live APIs,
// rather than against JSON written from a reading of the documentation.
//
// That difference is the entire point. A hand-written response encodes what the author believed
// the shape was, so it agrees with the code by construction and cannot contradict it. A captured
// one can, and has: it is how the alternate-list network turned out to be an object rather than a
// string, and how those lists turned out to have no name at all.
//
// The unit tests elsewhere in this package remain the place for behaviour that is awkward to
// capture, such as pagination across several pages or a token being refused. See
// testdata/README.md for provenance and licensing.

// oldestTimestamp returns the earliest update timestamp in a captured feed, less a second.
//
// Captured responses carry absolute timestamps, so a test that compared them against the current
// time would quietly change behaviour as the fixture aged: passing the day it was recorded and
// failing weeks later, for no reason connected to the code. Deriving the watermark from the
// fixture keeps the question being asked the same one forever.
func oldestTimestamp(t *testing.T, timestamps []int64) time.Time {
	t.Helper()
	if len(timestamps) == 0 {
		t.Fatal("the captured feed carries no timestamps")
	}
	oldest := timestamps[0]
	for _, ts := range timestamps[1:] {
		if ts < oldest {
			oldest = ts
		}
	}
	return time.Unix(oldest-1, 0)
}

// fixture reads a captured response.
func fixture(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatalf("reading fixture: %v", err)
	}
	return data
}

// serveFixtures returns a server answering the given paths with captured responses.
func serveFixtures(t *testing.T, paths map[string]string) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name, ok := paths[r.URL.Path]
		if !ok {
			// Naming the URL matters: a test failing because a request was not anticipated
			// should say which request, not merely that something was missing.
			t.Errorf("unfixtured request: %s %s", r.Method, r.URL)
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write(fixture(t, name))
	}))
	t.Cleanup(server.Close)
	return server
}

func TestTheTVDBAgainstCapturedResponses(t *testing.T) {
	server := serveFixtures(t, map[string]string{
		"/search":                         "thetvdb/search.json",
		"/series/121361/extended":         "thetvdb/series_extended.json",
		"/series/121361/episodes/default": "thetvdb/episodes.json",
		"/updates":                        "thetvdb/updates.json",
		"/series/424536/artworks":         "thetvdb/artworks_banners.json",
	})
	// The login response is synthesised rather than captured: a real one contains a working
	// credential, which has no business in a repository.
	client := NewTheTVDB(TheTVDBOptions{})
	client.baseURL = server.URL
	client.token, client.tokenAt = "fixture-token", time.Now()
	ctx := context.Background()

	t.Run("search", func(t *testing.T) {
		results, err := client.Search(ctx, "game of thrones")
		if err != nil {
			t.Fatal(err)
		}
		if len(results) == 0 {
			t.Fatal("no results decoded from a captured response")
		}
		first := results[0]
		// The captured response carries both tvdb_id and the series-121361 form of id, which is
		// the quirk this handling exists for.
		if first.ID != "121361" {
			t.Errorf("id = %q, want 121361 taken from tvdb_id", first.ID)
		}
		if len(first.Names) == 0 || first.Names[0] == "" {
			t.Errorf("names = %v, want the primary name first", first.Names)
		}
		if first.Year == "" {
			t.Error("year is empty, so neither the year field nor the start date reached it")
		}
		// What lets a result be matched with another provider's, without fetching either.
		if first.Refs[tv.RefKindIMDB] != "tt0944947" || first.Refs[tv.RefKindTVmaze] != "82" {
			t.Errorf("refs = %v, want the IMDb id and TVmaze's id from remote_ids", first.Refs)
		}
	})

	t.Run("series", func(t *testing.T) {
		series, err := client.Series(ctx, "121361", "")
		if err != nil {
			t.Fatal(err)
		}
		for _, check := range []struct {
			name string
			got  any
		}{
			{"name", series.Name},
			{"started", series.Started},
			{"airtime", series.Airtime},
			{"poster", series.Poster},
		} {
			if check.got == "" {
				t.Errorf("%s is empty, so the field was not decoded from the captured record", check.name)
			}
		}
		if series.Runtime == 0 {
			t.Error("runtime is zero, so averageRuntime was not decoded")
		}
		if series.Status.String() == "unknown" {
			t.Error("status did not map, so the nested status name was not decoded")
		}
		if len(series.Genres) == 0 {
			t.Error("no genres, so the nested genre names were not decoded")
		}
		// The network's Company Type and the series' format tag, which a new subscription's
		// resolutions and dynamic range default from. Other kinds of tag aren't formats.
		if series.Distribution != DistributionPremium || !slices.Equal(series.Formats, []string{"story-based drama"}) {
			t.Errorf("distribution %q, formats %q, want premium and the one format tag", series.Distribution, series.Formats)
		}
		// Cross-references are what make identity resolution a lookup rather than a guess, and
		// they arrive under a source name that needs normalising.
		if series.Refs[tv.RefKindIMDB] == "" {
			t.Errorf("refs = %v, want an imdb reference from remoteIds", series.Refs)
		}
		if len(series.Episodes) == 0 {
			t.Fatal("no episodes decoded")
		}
		// The captured page deliberately includes a season 0 episode, which is how this
		// provider models a special and is a real, addressable episode.
		var specials int
		for _, episode := range series.Episodes {
			if episode.Season == 0 {
				specials++
			}
			if episode.Episode == 0 {
				t.Errorf("episode %q has no number", episode.Name)
			}
		}
		if specials == 0 {
			t.Error("no season 0 episode survived, but the captured page contains one")
		}
		// An HBO series, so 21:00 is US Eastern, which on 2011-04-17 was daylight time.
		for _, episode := range series.Episodes {
			if episode.Airdate == "2011-04-17" {
				if episode.AirsAt == nil || !episode.AirsAt.Equal(time.Date(2011, 4, 18, 1, 0, 0, 0, time.UTC)) {
					t.Errorf("s01e01 airs at %v, want 21:00 EDT", episode.AirsAt)
				}
			}
		}
	})

	t.Run("orderings", func(t *testing.T) {
		orderings, err := client.Orderings(ctx, "121361")
		if err != nil {
			t.Fatal(err)
		}
		if len(orderings) == 0 {
			t.Fatal("no orderings decoded from seasonTypes")
		}
		var defaults int
		for _, ordering := range orderings {
			if ordering.Slug == "" {
				t.Errorf("ordering %+v has no slug, so the type field was not decoded", ordering)
			}
			if ordering.IsDefault {
				defaults++
			}
		}
		if defaults != 1 {
			t.Errorf("%d orderings marked default, want exactly 1 matching defaultSeasonType", defaults)
		}
	})

	t.Run("changed", func(t *testing.T) {
		var feed struct {
			Data []tvdbUpdate `json:"data"`
		}
		if err := json.Unmarshal(fixture(t, "thetvdb/updates.json"), &feed); err != nil {
			t.Fatal(err)
		}
		stamps := make([]int64, 0, len(feed.Data))
		for _, update := range feed.Data {
			stamps = append(stamps, update.TimeStamp)
		}

		// Replayed as though just captured, since the feed only reaches back so far.
		since := oldestTimestamp(t, stamps)
		client.now = func() time.Time { return since.Add(24 * time.Hour) }
		ids, watermark, err := client.ChangedSince(ctx, since)
		if err != nil {
			t.Fatal(err)
		}
		if len(ids) != len(feed.Data) {
			t.Errorf("got %d ids, want all %d from the captured feed", len(ids), len(feed.Data))
		}
		// The watermark comes from the records themselves, so it has to be the newest of them.
		var newest int64
		for _, ts := range stamps {
			if ts > newest {
				newest = ts
			}
		}
		if watermark.Unix() != newest {
			t.Errorf("watermark = %d, want the newest record timestamp %d", watermark.Unix(), newest)
		}
	})

	t.Run("banners", func(t *testing.T) {
		banners, err := client.Banners(ctx, "424536")
		if err != nil {
			t.Fatal(err)
		}
		if len(banners) != 3 {
			t.Fatalf("%d banners, want the 3 captured", len(banners))
		}
		// The best-rated one is the Japanese one, which a choice by language has to see.
		if b := banners[0]; b.Language != "jpn" || b.Score != 100000 || b.Width != 758 || b.Height != 140 ||
			!strings.HasSuffix(b.URL, ".jpg") {
			t.Errorf("first banner %+v, want jpn, scored, 758x140", b)
		}
		if banners[1].Language != "eng" {
			t.Errorf("second banner's language %q, want eng", banners[1].Language)
		}
	})
}

func TestTVmazeAgainstCapturedResponses(t *testing.T) {
	server := serveFixtures(t, map[string]string{
		"/search/shows":            "tvmaze/search.json",
		"/shows/82":                "tvmaze/show.json",
		"/shows/82/alternatelists": "tvmaze/alternatelists_none.json",
		"/shows/73/alternatelists": "tvmaze/alternatelists.json",
		"/updates/shows":           "tvmaze/updates.json",
		"/lookup/shows":            "tvmaze/lookup.json",
		"/shows/82/images":         "tvmaze/images.json",
	})
	client := NewTVmaze(TVmazeOptions{})
	client.baseURL = server.URL
	ctx := context.Background()

	t.Run("search", func(t *testing.T) {
		results, err := client.Search(ctx, "game of thrones")
		if err != nil {
			t.Fatal(err)
		}
		if len(results) == 0 {
			t.Fatal("no results decoded")
		}
		if results[0].ID == "" || results[0].Names[0] == "" {
			t.Errorf("result = %+v, want an id and a name", results[0])
		}
		// Summaries arrive as HTML, and every consumer of this field wants text.
		if strings.Contains(results[0].Overview, "<") {
			t.Errorf("overview still contains markup: %q", results[0].Overview)
		}
		if results[0].Refs[tv.RefKindTheTVDB] != "121361" || results[0].Refs[tv.RefKindIMDB] != "tt0944947" {
			t.Errorf("refs = %v, want TheTVDB's id and the IMDb id from externals", results[0].Refs)
		}
	})

	t.Run("series", func(t *testing.T) {
		series, err := client.Series(ctx, "82", "")
		if err != nil {
			t.Fatal(err)
		}
		if series.Airtime == "" || series.Runtime == 0 || series.Status.String() == "unknown" {
			t.Errorf("series = %+v, want schedule, runtime and status decoded", series)
		}
		// On a network, so not a streaming original, though TVmaze can't say HBO is premium.
		if series.Distribution != DistributionOther {
			t.Errorf("distribution %q, want other for a show with a network", series.Distribution)
		}
		// externals is where the cross-reference to the other provider lives, and the value is
		// a number in the JSON while an id here is a string.
		if series.Refs[tv.RefKindTheTVDB] == "" {
			t.Errorf("refs = %v, want a thetvdb reference from externals", series.Refs)
		}
		if len(series.Episodes) == 0 {
			t.Fatal("no episodes decoded from the embed")
		}
		var exact int
		for _, episode := range series.Episodes {
			if episode.Episode == 0 {
				t.Errorf("episode %q has no number", episode.Name)
			}
			if episode.AirsAt != nil {
				exact++
			}
		}
		// This is the provider that supplies a moment rather than a date.
		if exact == 0 {
			t.Error("no episode carried an exact air time, so airstamp was not decoded")
		}
	})

	t.Run("orderings", func(t *testing.T) {
		none, err := client.Orderings(ctx, "82")
		if err != nil {
			t.Fatal(err)
		}
		if len(none) != 1 || !none[0].IsDefault {
			t.Errorf("orderings = %+v, want just the main list for a series with no alternates", none)
		}

		some, err := client.Orderings(ctx, "73")
		if err != nil {
			t.Fatal(err)
		}
		if len(some) < 2 {
			t.Fatalf("orderings = %+v, want the main list plus the alternates", some)
		}
		for _, ordering := range some[1:] {
			// These lists have no name of their own, so one has to be built or they are
			// indistinguishable to anyone reading the output.
			if ordering.Name == "" {
				t.Errorf("alternate %+v has no name", ordering)
			}
			if ordering.Slug == "" {
				t.Errorf("alternate %+v has no id", ordering)
			}
		}
	})

	t.Run("resolve", func(t *testing.T) {
		got, err := client.Resolve(ctx, tv.RefKindTheTVDB, "121361")
		if err != nil {
			t.Fatal(err)
		}
		if got != "82" {
			t.Errorf("resolved to %q, want 82", got)
		}
	})

	t.Run("changed", func(t *testing.T) {
		var feed map[string]int64
		if err := json.Unmarshal(fixture(t, "tvmaze/updates.json"), &feed); err != nil {
			t.Fatal(err)
		}
		stamps := make([]int64, 0, len(feed))
		for _, ts := range feed {
			stamps = append(stamps, ts)
		}

		since := oldestTimestamp(t, stamps)
		ids, watermark, err := client.ChangedSince(ctx, since)
		if err != nil {
			t.Fatal(err)
		}
		if len(ids) != len(feed) {
			t.Errorf("got %d ids, want all %d from the captured map", len(ids), len(feed))
		}
		// This provider publishes no server time, so the watermark is our clock rolled back
		// past the edge cache lifetime rather than anything from the response.
		if !watermark.After(since) || watermark.After(time.Now().Add(-time.Hour)) {
			t.Errorf("watermark %v should be after %v and rolled back from now", watermark, since)
		}
	})

	t.Run("banners", func(t *testing.T) {
		banners, err := client.Banners(ctx, "82")
		if err != nil {
			t.Fatal(err)
		}
		// The poster and the background are left out, and the banner comes in the 758x140
		// form rather than as uploaded.
		if len(banners) != 1 || banners[0].Width != 758 || banners[0].Height != 140 ||
			!strings.Contains(banners[0].URL, "medium_leaderboard") {
			t.Errorf("banners %+v, want the one, at 758x140", banners)
		}
	})
}

// Every fixture has to be readable JSON. A truncated capture would otherwise show up as a
// puzzling decode failure inside whichever test happened to use it first.
func TestFixturesAreValidJSON(t *testing.T) {
	matches, err := filepath.Glob(filepath.Join("testdata", "*", "*.json"))
	if err != nil {
		t.Fatal(err)
	}
	if len(matches) == 0 {
		t.Fatal("no fixtures found")
	}
	for _, path := range matches {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var any any
		if err := json.Unmarshal(data, &any); err != nil {
			t.Errorf("%s is not valid JSON: %v", path, err)
		}
	}
}

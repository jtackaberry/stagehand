package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.urandom.ca/stagehand/internal/tv"
)

// fakeTVDB is a stand-in for the API. Handlers are keyed by path, and every request is counted
// so that a test can tell what the client actually did rather than only what it returned.
type fakeTVDB struct {
	t        *testing.T
	server   *httptest.Server
	logins   atomic.Int64
	requests atomic.Int64

	// paths maps a URL path to its handler.
	paths map[string]http.HandlerFunc
	// tokenValid decides whether a bearer token is accepted, so expiry can be simulated.
	tokenValid func(token string) bool
	// issued is the token handed out by the next login.
	issued atomic.Value
}

func newFakeTVDB(t *testing.T) *fakeTVDB {
	fake := &fakeTVDB{t: t, paths: map[string]http.HandlerFunc{}}
	fake.issued.Store("token-1")
	fake.tokenValid = func(string) bool { return true }

	mux := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fake.requests.Add(1)
		if r.URL.Path == "/login" {
			fake.logins.Add(1)
			if handler, ok := fake.paths["/login"]; ok {
				handler(w, r)
				return
			}
			writeData(w, map[string]string{"token": fake.issued.Load().(string)})
			return
		}
		token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !fake.tokenValid(token) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if handler, ok := fake.paths[r.URL.Path]; ok {
			handler(w, r)
			return
		}
		http.NotFound(w, r)
	})

	fake.server = httptest.NewServer(mux)
	t.Cleanup(fake.server.Close)
	return fake
}

// provider returns a client pointed at the fake.
func (f *fakeTVDB) provider() *TheTVDB {
	client := NewTheTVDB(TheTVDBOptions{})
	client.baseURL = f.server.URL
	return client
}

func writeData(w http.ResponseWriter, data any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{"status": "success", "data": data})
}

func writeDataLinks(w http.ResponseWriter, data any, next string) {
	w.Header().Set("Content-Type", "application/json")
	payload := map[string]any{"status": "success", "data": data}
	if next != "" {
		payload["links"] = map[string]string{"next": next}
	}
	json.NewEncoder(w).Encode(payload)
}

// The id in a search result arrives in several shapes and getting it wrong means looking up the
// wrong series or none at all.
func TestSearchResultID(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		tvdbID, id, want, why string
	}{
		{"121361", "series-121361", "121361", "tvdb_id is preferred when present"},
		{"", "series-121361", "121361", "the prefixed form keeps what follows the hyphen"},
		{"", "121361", "121361", "a plain id is used as it is"},
		{"", "movie-99-121361", "121361", "only the last hyphen matters"},
		{"", "", "", "nothing usable"},
	} {
		if got := searchResultID(tc.tvdbID, tc.id); got != tc.want {
			t.Errorf("searchResultID(%q, %q) = %q, want %q (%s)", tc.tvdbID, tc.id, got, tc.want, tc.why)
		}
	}
}

// A query often arrives filename-shaped, where separators stand in for spaces, but some titles
// contain a real hyphen. So the query is tried as given first, and with separators replaced
// only if that finds nothing.
func TestSearchTriesTheQueryAsGivenFirst(t *testing.T) {
	fake := newFakeTVDB(t)
	var seen []string
	fake.paths["/search"] = func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query().Get("query")
		seen = append(seen, q)
		if q == "game of thrones" || q == "Stargate SG-1" {
			writeData(w, []any{map[string]any{"tvdb_id": "1", "name": "Example"}})
			return
		}
		writeData(w, []any{})
	}

	for _, tt := range []struct {
		query string
		want  string
	}{
		{"game_of-thrones", "[game_of-thrones game of thrones]"},
		{"Stargate SG-1", "[Stargate SG-1]"},
	} {
		seen = nil
		results, err := fake.provider().Search(context.Background(), tt.query)
		if err != nil {
			t.Fatal(err)
		}
		if len(results) != 1 || fmt.Sprint(seen) != tt.want {
			t.Errorf("%q: asked for %v and got %d results, want %s and one", tt.query, seen, len(results), tt.want)
		}
	}
}

func TestSearchMapsResults(t *testing.T) {
	fake := newFakeTVDB(t)
	fake.paths["/search"] = func(w http.ResponseWriter, r *http.Request) {
		writeData(w, []any{
			map[string]any{
				"tvdb_id":        "121361",
				"name":           "Game of Thrones",
				"aliases":        []string{"GoT"},
				"overview":       "Nine noble families.",
				"first_air_time": "2011-04-17",
				"image_url":      "https://example.invalid/poster.jpg",
			},
			// No usable id, so it must be dropped rather than returned as a blank.
			map[string]any{"name": "Nameless"},
		})
	}

	got, err := fake.provider().Search(context.Background(), "thrones")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 {
		t.Fatalf("got %d results, want 1 with the unusable one dropped", len(got))
	}
	want := SeriesSummary{
		ID:       "121361",
		Names:    []string{"Game of Thrones", "GoT"},
		Started:  "2011-04-17",
		Year:     "2011",
		Overview: "Nine noble families.",
		Poster:   "https://example.invalid/poster.jpg",
	}
	if fmt.Sprint(got[0]) != fmt.Sprint(want) {
		t.Errorf("got  %+v\nwant %+v", got[0], want)
	}
}

// One login should serve many requests. Logging in per call would be a request wasted on every
// single operation.
func TestTokenIsReused(t *testing.T) {
	fake := newFakeTVDB(t)
	fake.paths["/search"] = func(w http.ResponseWriter, r *http.Request) { writeData(w, []any{}) }

	client := fake.provider()
	for range 3 {
		if _, err := client.Search(context.Background(), "x"); err != nil {
			t.Fatal(err)
		}
	}
	if got := fake.logins.Load(); got != 1 {
		t.Errorf("logged in %d times for 3 requests, want 1", got)
	}
}

// A token can be refused: it lasts about a month, and it may have come from the response cache
// rather than from the network, in which case it can be long dead. The client has to log in
// again and retry, and that second login has to bypass the cache or it would be handed the same
// dead token and get nowhere.
func TestTokenRefusalTriggersOneRetryPastTheCache(t *testing.T) {
	fake := newFakeTVDB(t)

	// The first login returns a token the server no longer accepts, standing in for one served
	// from cache. Only a login that asks to bypass the cache gets a usable one.
	var bypassedOnRetry atomic.Bool
	fake.paths["/login"] = func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(strings.ToLower(r.Header.Get("Cache-Control")), "no-cache") {
			bypassedOnRetry.Store(true)
			writeData(w, map[string]string{"token": "good"})
			return
		}
		writeData(w, map[string]string{"token": "stale"})
	}
	fake.tokenValid = func(token string) bool { return token == "good" }

	var served atomic.Int64
	fake.paths["/search"] = func(w http.ResponseWriter, r *http.Request) {
		served.Add(1)
		writeData(w, []any{})
	}

	if _, err := fake.provider().Search(context.Background(), "x"); err != nil {
		t.Fatalf("Search: %v", err)
	}
	if got := fake.logins.Load(); got != 2 {
		t.Errorf("logged in %d times, want 2: the refused one and the replacement", got)
	}
	if !bypassedOnRetry.Load() {
		t.Error("the second login did not ask to bypass the cache, so a cached stale token would be permanent")
	}
	if got := served.Load(); got != 1 {
		t.Errorf("the search endpoint served %d requests, want 1 once the retry succeeded", got)
	}
}

// A token minted seconds ago being refused means the credentials are wrong. Retrying forever
// would turn that into a loop against someone else's API.
func TestPersistentRefusalStopsRetrying(t *testing.T) {
	fake := newFakeTVDB(t)
	fake.tokenValid = func(string) bool { return false }
	fake.paths["/search"] = func(w http.ResponseWriter, r *http.Request) { writeData(w, []any{}) }

	_, err := fake.provider().Search(context.Background(), "x")
	if err == nil {
		t.Fatal("Search succeeded against a server refusing every token")
	}
	if got := fake.logins.Load(); got > 2 {
		t.Errorf("logged in %d times, want at most 2", got)
	}
}

func TestSeriesStatusMapping(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		want tv.SeriesStatus
	}{
		{"Continuing", tv.SeriesStatusRunning},
		{"Upcoming", tv.SeriesStatusRunning},
		{"Ended", tv.SeriesStatusEnded},
		{"On Hiatus", tv.SeriesStatusSuspended},
		{"", tv.SeriesStatusUnknown},
		{"Something Else", tv.SeriesStatusUnknown},
	} {
		if got := seriesStatus(tc.name); got != tc.want {
			t.Errorf("seriesStatus(%q) = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// An airtime that is sometimes 24-hour and sometimes 12-hour cannot be used to build a
// timestamp, so it is normalized on the way in.
func TestNormalizeAirtime(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ in, want string }{
		{"21:00", "21:00"},
		{"9:00 PM", "21:00"},
		{"9:00 pm", "21:00"},
		{"9:00PM", "21:00"},
		{"08:30", "08:30"},
		{"", ""},
		{"whenever", ""},
	} {
		if got := normalizeAirtime(tc.in); got != tc.want {
			t.Errorf("normalizeAirtime(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestSeriesMapsTheExtendedRecord(t *testing.T) {
	fake := newFakeTVDB(t)
	fake.paths["/series/121361/extended"] = func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("short") != "true" {
			t.Error("the extended record was fetched without short=true, which pulls in artwork nobody asked for")
		}
		if r.URL.Query().Get("meta") != "translations" {
			t.Error("the extended record was fetched without meta=translations, so the other names are missing")
		}
		writeData(w, map[string]any{
			"id":             121361,
			"name":           "Game of Thrones",
			"overview":       "Nine noble families.",
			"firstAired":     "2011-04-17",
			"averageRuntime": 60,
			"airsTime":       "9:00 PM",
			"image":          "https://example.invalid/poster.jpg",
			"status":         map[string]any{"name": "Ended"},
			"genres": []any{
				map[string]any{"name": " Drama "},
				map[string]any{"name": "Fantasy"},
			},
			"remoteIds": []any{
				map[string]any{"id": "tt0944947", "sourceName": "IMDB"},
				map[string]any{"id": "82", "sourceName": "TV Maze"},
				map[string]any{"id": "1399", "sourceName": "TheMovieDB.com"},
				map[string]any{"id": "x", "sourceName": "Fandom"},
			},
			"aliases":           []any{map[string]any{"language": "deu", "name": "Das Lied von Eis und Feuer"}},
			"defaultSeasonType": 1,
			"seasonTypes": []any{
				map[string]any{"id": 1, "type": "official", "name": "Aired Order"},
				map[string]any{"id": 2, "type": "dvd", "name": "DVD Order"},
			},
			"translations": map[string]any{
				"nameTranslations": []any{
					map[string]any{"language": "spa", "name": "Juego de tronos"},
					map[string]any{"language": "deu", "name": "Das Lied von Eis und Feuer", "isAlias": true},
				},
				"overviewTranslations": []any{map[string]any{"language": "spa", "overview": "Nueve familias."}},
			},
		})
	}
	fake.paths["/series/121361/episodes/default"] = func(w http.ResponseWriter, r *http.Request) {
		writeData(w, map[string]any{"episodes": []any{}})
	}

	series, err := fake.provider().Series(context.Background(), "121361", "")
	if err != nil {
		t.Fatal(err)
	}

	if series.Runtime != 60 {
		t.Errorf("runtime = %d, want 60", series.Runtime)
	}
	if series.Airtime != "21:00" {
		t.Errorf("airtime = %q, want 21:00", series.Airtime)
	}
	if series.Status != tv.SeriesStatusEnded {
		t.Errorf("status = %v, want ended", series.Status)
	}
	if fmt.Sprint(series.Genres) != "[drama fantasy]" {
		t.Errorf("genres = %v, want them trimmed and lowercased", series.Genres)
	}
	if got := series.Refs[tv.RefKindIMDB]; got != "tt0944947" {
		t.Errorf("imdb ref = %q", got)
	}
	if got := series.Refs[tv.RefKindTVmaze]; got != "82" {
		t.Errorf("tvmaze ref = %q, want the space in \"TV Maze\" to be tolerated", got)
	}
	if got := series.Refs[tv.RefKindTMDB]; got != "1399" {
		t.Errorf("tmdb ref = %q", got)
	}
	// Aliases first, then the translations. Duplicates are left for the merge to tidy.
	if got := fmt.Sprint(series.AltTitles); got != "[{Das Lied von Eis und Feuer deu} {Juego de tronos spa} {Das Lied von Eis und Feuer deu}]" {
		t.Errorf("alt titles = %v", got)
	}
	// The record lists them whichever one the episodes are fetched in, so a refresh needs no
	// request of its own to know them.
	if got := fmt.Sprint(series.Orderings); got != "[{official Aired Order  true} {dvd DVD Order  false}]" {
		t.Errorf("orderings = %v, want both season types with the default marked", got)
	}
	if _, present := series.Refs["fandom"]; present {
		t.Error("an unrecognised source was kept as a reference kind")
	}
}

// Episode lists are paginated, and a client that reads only the first page loses every later
// season without saying so.
func TestEpisodePaginationIsFollowed(t *testing.T) {
	fake := newFakeTVDB(t)
	fake.paths["/series/1/extended"] = func(w http.ResponseWriter, r *http.Request) {
		writeData(w, map[string]any{"id": 1, "name": "Example"})
	}
	fake.paths["/series/1/episodes/default"] = func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("page") {
		case "0":
			writeDataLinks(w, map[string]any{"episodes": []any{
				map[string]any{"id": 11, "seasonNumber": 1, "number": 1, "absoluteNumber": 1, "name": "Winter Is Coming", "aired": "2011-04-17"},
			}}, fake.server.URL+"/series/1/episodes/default?page=1")
		case "1":
			writeDataLinks(w, map[string]any{"episodes": []any{
				map[string]any{"id": 12, "seasonNumber": 1, "number": 2, "absoluteNumber": 2, "name": "The Kingsroad"},
			}}, "")
		default:
			t.Errorf("unexpected page %q", r.URL.Query().Get("page"))
		}
	}

	series, err := fake.provider().Series(context.Background(), "1", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(series.Episodes) != 2 {
		t.Fatalf("got %d episodes, want both pages", len(series.Episodes))
	}
	if series.Episodes[1].Episode != 2 || series.Episodes[1].AbsoluteNumber != 2 {
		t.Errorf("second episode = %+v, want episode 2 with its absolute number", series.Episodes[1])
	}
	if series.Episodes[0].AirsAt != nil {
		t.Error("AirsAt was set, but the series has no air time to set it from")
	}
}

func TestOrderingsMarkTheDefault(t *testing.T) {
	fake := newFakeTVDB(t)
	fake.paths["/series/1/extended"] = func(w http.ResponseWriter, r *http.Request) {
		writeData(w, map[string]any{
			"id":                1,
			"defaultSeasonType": 7,
			"seasonTypes": []any{
				map[string]any{"id": 1, "type": "official", "name": "Aired Order"},
				map[string]any{"id": 7, "type": "dvd", "name": "DVD Order", "alternateName": "Home video"},
			},
		})
	}

	orderings, err := fake.provider().Orderings(context.Background(), "1")
	if err != nil {
		t.Fatal(err)
	}
	if len(orderings) != 2 {
		t.Fatalf("got %d orderings, want 2", len(orderings))
	}
	if orderings[0].IsDefault {
		t.Error("official was marked default, but the record names season type 7")
	}
	if !orderings[1].IsDefault || orderings[1].Slug != "dvd" || orderings[1].Description != "Home video" {
		t.Errorf("dvd ordering = %+v, want it marked default", orderings[1])
	}
}

func TestSeriesNotFound(t *testing.T) {
	fake := newFakeTVDB(t)
	_, err := fake.provider().Series(context.Background(), "404", "")
	if !errors.Is(err, ErrNotFound) {
		t.Errorf("err = %v, want ErrNotFound so a caller can tell it apart from a failure", err)
	}
}

func TestChangedSince(t *testing.T) {
	t.Run("no watermark means everything", func(t *testing.T) {
		fake := newFakeTVDB(t)
		_, _, err := fake.provider().ChangedSince(context.Background(), time.Time{})
		if !errors.Is(err, ErrFullRefreshRequired) {
			t.Errorf("err = %v, want ErrFullRefreshRequired", err)
		}
		if got := fake.requests.Load(); got != 0 {
			t.Errorf("made %d requests, want none: there is no window to ask about", got)
		}
	})

	t.Run("beyond the feed's reach means everything", func(t *testing.T) {
		fake := newFakeTVDB(t)
		_, _, err := fake.provider().ChangedSince(context.Background(), time.Now().Add(-100*24*time.Hour))
		if !errors.Is(err, ErrFullRefreshRequired) {
			t.Errorf("err = %v, want ErrFullRefreshRequired", err)
		}
		if got := fake.requests.Load(); got != 0 {
			t.Errorf("made %d requests, want none: the feed cannot answer for that period", got)
		}
	})

	t.Run("reports each series once however many times it was edited", func(t *testing.T) {
		fake := newFakeTVDB(t)
		stamp := time.Now().Add(-time.Hour).Truncate(time.Second)
		// The live feed looks like this. It logs one record per edit, so a series revised
		// several times in the window arrives several times, and the id repeats across pages
		// as well as within one.
		fake.paths["/updates"] = func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Query().Get("page") {
			case "":
				writeDataLinks(w, []any{
					map[string]any{"recordId": 111, "timeStamp": stamp.Unix()},
					map[string]any{"recordId": 222, "timeStamp": stamp.Unix()},
					map[string]any{"recordId": 111, "timeStamp": stamp.Unix()},
				}, fake.server.URL+"/updates?since=1&type=series&page=1")
			default:
				writeDataLinks(w, []any{
					map[string]any{"recordId": 111, "timeStamp": stamp.Unix()},
					map[string]any{"recordId": 333, "timeStamp": stamp.Unix()},
				}, "")
			}
		}

		ids, _, err := fake.provider().ChangedSince(context.Background(), time.Now().Add(-6*time.Hour))
		if err != nil {
			t.Fatal(err)
		}
		want := []string{"111", "222", "333"}
		if !slices.Equal(ids, want) {
			t.Errorf("ids = %v, want %v: refreshing a series twice is wasted work", ids, want)
		}
	})

	t.Run("asks the server rather than the cache", func(t *testing.T) {
		fake := newFakeTVDB(t)
		var cacheControl string
		fake.paths["/updates"] = func(w http.ResponseWriter, r *http.Request) {
			cacheControl = r.Header.Get("Cache-Control")
			writeDataLinks(w, []any{}, "")
		}
		if _, _, err := fake.provider().ChangedSince(context.Background(), time.Now().Add(-time.Hour)); err != nil {
			t.Fatal(err)
		}
		// A question about the present moment cannot be answered from a store of past ones.
		if !strings.Contains(cacheControl, "no-cache") {
			t.Errorf("Cache-Control = %q, want no-cache", cacheControl)
		}
	})

	t.Run("collects ids across pages and takes the watermark from the records", func(t *testing.T) {
		fake := newFakeTVDB(t)
		newest := time.Now().Add(-time.Hour).Truncate(time.Second)
		fake.paths["/updates"] = func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Query().Get("page") {
			case "":
				writeDataLinks(w, []any{
					map[string]any{"recordId": 111, "timeStamp": newest.Add(-time.Hour).Unix()},
				}, fake.server.URL+"/updates?since=1&type=series&page=1")
			default:
				writeDataLinks(w, []any{
					map[string]any{"recordId": 222, "timeStamp": newest.Unix()},
				}, "")
			}
		}

		since := time.Now().Add(-48 * time.Hour)
		ids, mark, err := fake.provider().ChangedSince(context.Background(), since)
		if err != nil {
			t.Fatal(err)
		}
		if fmt.Sprint(ids) != "[111 222]" {
			t.Errorf("ids = %v, want both pages", ids)
		}
		if !mark.Equal(newest) {
			t.Errorf("watermark = %v, want the newest record's own timestamp %v", mark, newest)
		}
	})

	t.Run("nothing changed still advances the watermark", func(t *testing.T) {
		fake := newFakeTVDB(t)
		fake.paths["/updates"] = func(w http.ResponseWriter, r *http.Request) {
			writeData(w, []any{})
		}

		since := time.Now().Add(-48 * time.Hour)
		ids, mark, err := fake.provider().ChangedSince(context.Background(), since)
		if err != nil {
			t.Fatal(err)
		}
		if len(ids) != 0 {
			t.Errorf("ids = %v, want none", ids)
		}
		// A watermark that stayed put would widen the window on every poll until it crossed
		// the feed's horizon and forced a full refresh for no reason.
		if !mark.After(since) {
			t.Errorf("watermark = %v, want it advanced past %v", mark, since)
		}
		if mark.After(time.Now()) {
			t.Errorf("watermark = %v is in the future", mark)
		}
	})
}

// A watermark that went backwards would widen the window every time it was used.
func TestWatermarkNeverRetreats(t *testing.T) {
	t.Parallel()
	since := time.Now().Add(-time.Hour)
	stale := since.Add(-24 * time.Hour).Unix()
	if got := watermark(time.Now(), since, stale); !got.Equal(since) {
		t.Errorf("watermark = %v, want it held at %v rather than moving back", got, since)
	}
}

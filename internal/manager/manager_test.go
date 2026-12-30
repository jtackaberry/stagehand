package manager

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"go.urandom.ca/stagehand/internal/app"
	"go.urandom.ca/stagehand/internal/config"
	"go.urandom.ca/stagehand/internal/download"
	"go.urandom.ca/stagehand/internal/events"
	"go.urandom.ca/stagehand/internal/retrieve"
	"go.urandom.ca/stagehand/internal/search"
	"go.urandom.ca/stagehand/internal/store"
	"go.urandom.ca/stagehand/internal/tv"

	_ "modernc.org/sqlite"
)

// env is a manager over a real database, with a series of episodes and an HTTP server for
// their candidates.
type env struct {
	t     *testing.T
	m     *Manager
	st    store.Store
	tvdir string
	eps   []int64
	url   string

	mu sync.Mutex
	// files are served by path. A path in broken answers with headers and no body, and one in
	// refused answers 401.
	files   map[string][]byte
	broken  map[string]bool
	refused map[string]bool
	// stall sends the first half of a file, then nothing until the request is abandoned.
	stall map[string]bool
	hits  map[string]int
	// together, when set, holds each request until requests for this many different files
	// have arrived, and fails them if that doesn't happen soon. It shows downloads running
	// side by side. Files, not requests, since a retry of a failed request mustn't count.
	together int
	arrived  map[string]bool
	full     chan struct{}
	// releases are what the fake Easynews at /rss lists, as filenames served from /files/,
	// and searches counts its searches. rssRefused answers them 401, as for a wrong password.
	releases   []string
	searches   int
	rssRefused bool
	// kodi records the JSON-RPC calls made to /jsonrpc, which answers as Kodi does.
	kodi []string
}

func newEnv(t *testing.T, episodes int, settings ...string) *env {
	t.Helper()
	e := &env{t: t, tvdir: t.TempDir(), files: map[string][]byte{}, broken: map[string]bool{},
		refused: map[string]bool{}, stall: map[string]bool{}, hits: map[string]int{}}
	ctx := context.Background()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/rss" {
			e.rss(w)
			return
		}
		if r.URL.Path == "/jsonrpc" {
			var req struct {
				Method string         `json:"method"`
				Params map[string]any `json:"params"`
				ID     int64          `json:"id"`
			}
			json.NewDecoder(r.Body).Decode(&req)
			call := req.Method
			if dir, ok := req.Params["directory"].(string); ok {
				call += " " + dir
			}
			e.mu.Lock()
			e.kodi = append(e.kodi, call)
			e.mu.Unlock()
			var result any = "OK"
			if req.Method == "XBMC.GetInfoBooleans" {
				result = map[string]bool{"library.isscanning": false}
			}
			json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
			return
		}
		e.mu.Lock()
		body, ok := e.files[r.URL.Path]
		broken, refused, stall := e.broken[r.URL.Path], e.refused[r.URL.Path], e.stall[r.URL.Path]
		e.hits[r.URL.Path]++
		full := e.full
		if e.together > 0 {
			if !e.arrived[r.URL.Path] {
				if e.arrived[r.URL.Path] = true; len(e.arrived) == e.together {
					close(e.full)
				}
			}
		}
		e.mu.Unlock()
		if full != nil {
			select {
			case <-full:
			case <-time.After(5 * time.Second):
				http.Error(w, "alone", http.StatusServiceUnavailable)
				return
			}
		}
		switch {
		case refused:
			http.Error(w, "no", http.StatusUnauthorized)
		case !ok:
			http.NotFound(w, r)
		case stall:
			w.Header().Set("Content-Length", strconv.Itoa(len(body)))
			w.Write(body[:len(body)/2])
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		case broken:
			// Promise a body and hang up before sending any, which no retry gets further with.
			conn, rw, err := w.(http.Hijacker).Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			rw.WriteString("HTTP/1.1 200 OK\r\nContent-Length: " + strconv.Itoa(len(body)) + "\r\n\r\n")
			rw.Flush()
			conn.Close()
		default:
			http.ServeContent(w, r, "", time.Time{}, strings.NewReader(string(body)))
		}
	}))
	t.Cleanup(srv.Close)
	e.url = srv.URL

	loader := config.New()
	// The TV folder comes from a file rather than an override, which would outrank a value
	// stored from the Settings page.
	file := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(file, []byte("misc:\n  tvdir: "+strconv.Quote(e.tvdir)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	overrides := slices.Clone([]string{
		"database.sqlite.path=" + filepath.Join(t.TempDir(), "db.sqlite"),
		"misc.logdir=",
		"searchers.enabled=",
	})
	// Settings can name the test server, which only now has an address.
	port := e.url[strings.LastIndex(e.url, ":")+1:]
	for _, set := range settings {
		overrides = append(overrides, strings.NewReplacer("{url}", e.url, "{port}", port).Replace(set))
	}
	if _, err := loader.Load([]string{file}, overrides); err != nil {
		t.Fatal(err)
	}
	a, err := app.Open(ctx, loader, app.Options{Migrate: true})
	if err != nil {
		t.Fatal(err)
	}
	e.m = New(ctx, a, Options{UserAgent: "test"})
	e.st = a.Store
	t.Cleanup(func() {
		e.m.Close(context.Background())
		a.Close()
	})

	r := tv.SeriesRefresh{Preferred: "a", Sources: []tv.SeriesSource{{Provider: "a", ID: "1",
		Info: tv.SeriesInfo{Name: "Some Show", Orderings: []tv.Ordering{
			{Slug: "official", IsDefault: true}, {Slug: "absolute"},
		}}}}}
	for i := 1; i <= episodes; i++ {
		r.Episodes.Groups = append(r.Episodes.Groups, tv.EpisodeGroup{Status: tv.StatusNeed,
			Members: []tv.ProviderEpisode{{Provider: "a", ProviderID: strconv.Itoa(i), Season: 1, Episode: i,
				Name: "Part " + strconv.Itoa(i), Airdate: "2020-01-0" + strconv.Itoa(i)}}})
	}
	sub := tv.Subscription{Preferred: "a", Resolutions: tv.Resolutions{tv.ResolutionHD}, DynamicRange: tv.AllDynamicRanges, Path: "Some_Show", Identifier: tv.IdentifierEpcode}
	id, err := e.st.AddSeries(ctx, sub, r)
	if err != nil {
		t.Fatal(err)
	}
	eps, err := e.st.ListEpisodes(ctx, store.EpisodeFilter{SeriesID: &id})
	if err != nil {
		t.Fatal(err)
	}
	for _, ep := range eps {
		e.eps = append(e.eps, ep.ID)
	}

	return e
}

// rss answers a search the way Easynews does, listing every release regardless of the query,
// which matching then sorts out. Each claims to be a gigabyte, so ranking takes it seriously,
// whatever the file served turns out to be.
func (e *env) rss(w http.ResponseWriter) {
	e.mu.Lock()
	e.searches++
	releases := e.releases
	refused := e.rssRefused
	e.mu.Unlock()
	if refused {
		http.Error(w, "no", http.StatusUnauthorized)
		return
	}
	var b strings.Builder
	b.WriteString(`<?xml version="1.0"?><rss version="2.0"><channel>`)
	for i, name := range releases {
		b.WriteString(`<item><title>` + name + `</title><pubDate>Thu, 05 Dec 2019 14:04:58 +0000</pubDate>` +
			`<enclosure url="` + e.url + `/files/` + strconv.Itoa(i) + `0123456789abcdef0123456789abcdef/` + name +
			`" length="1.0 GB"/></item>`)
	}
	b.WriteString(`</channel></rss>`)
	w.Write([]byte(b.String()))
}

// release lists name on the fake Easynews, serving body for it.
func (e *env) release(name string, body []byte) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.files["/files/"+strconv.Itoa(len(e.releases))+"0123456789abcdef0123456789abcdef/"+name] = body
	e.releases = append(e.releases, name)
}

// withSearcher are the settings that enable the fake Easynews.
var withSearcher = []string{"searchers.enabled=easynews", "searchers.easynews.username=u",
	"searchers.easynews.password=p", "searchers.easynews.url={url}/rss?gps={keywords}"}

// offer serves body as key, recorded as the episode's only candidate.
func (e *env) offer(key string, body []byte, ep int64) {
	e.t.Helper()
	e.mu.Lock()
	e.files["/"+key] = body
	e.mu.Unlock()
	_, err := e.st.ReplaceCandidates(context.Background(), []store.CandidateSet{{EpisodeID: ep, Searcher: "easynews",
		Candidates: []tv.Candidate{{Filename: key + ".mkv", DedupKey: key, Size: int64(len(body)), Score: 10,
			Retriever: retrieve.HTTPName, Payload: []byte(`{"url":"` + e.url + `/` + key + `"}`)}}}})
	if err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) status(ep int64) tv.Status {
	e.t.Helper()
	got, err := e.st.Episode(context.Background(), ep)
	if err != nil {
		e.t.Fatal(err)
	}
	return got.Status
}

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "media", "mkv", "testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// A drain downloads every queued episode, several at once, and leaves alone what has nothing
// to download.
func TestDrain(t *testing.T) {
	e := newEnv(t, 3, "retrievers.parallel=2")
	hd := fixture(t, "hd-eng-fre.mkv")
	e.offer("e1", hd, e.eps[0])
	e.offer("e2", hd, e.eps[1])
	e.together, e.arrived, e.full = 2, map[string]bool{}, make(chan struct{})

	results, err := e.m.Drain(context.Background(), DrainOptions{})
	if err != nil {
		t.Fatal(err)
	}
	retrieved := 0
	for _, r := range results {
		if r.Retrieved() {
			retrieved++
		}
	}
	if retrieved != 2 || e.status(e.eps[0]) != tv.StatusHave || e.status(e.eps[1]) != tv.StatusHave || e.status(e.eps[2]) != tv.StatusNeed {
		t.Errorf("%d retrieved, statuses %v %v %v", retrieved, e.status(e.eps[0]), e.status(e.eps[1]), e.status(e.eps[2]))
	}
}

// A candidate that fails stays selectable until it's out of attempts, so the queue still lists
// its episode after the failure. The drain must try it once and stop, not spend every attempt
// in a loop.
func TestDrainTriesEachEpisodeOnce(t *testing.T) {
	e := newEnv(t, 1)
	e.offer("e1", fixture(t, "hd-eng-fre.mkv"), e.eps[0])
	e.broken["/e1"] = true

	if _, err := e.m.Drain(context.Background(), DrainOptions{}); err != nil {
		t.Fatal(err)
	}
	cands, err := e.st.ListCandidates(context.Background(), e.eps[0])
	if err != nil {
		t.Fatal(err)
	}
	if c := cands[0]; c.Disposition != tv.DispositionFailed || c.Attempts != 1 {
		t.Errorf("after one drain: %s with %d attempts, want failed after 1", c.Disposition, c.Attempts)
	}
}

// An unusable retriever would fail every download the same way, so the drain stops starting
// them and says why.
func TestDrainStopsWhenRetrieverUnusable(t *testing.T) {
	e := newEnv(t, 2, "retrievers.parallel=1")
	hd := fixture(t, "hd-eng-fre.mkv")
	e.offer("e1", hd, e.eps[0])
	e.offer("e2", hd, e.eps[1])
	e.refused["/e1"] = true

	_, err := e.m.Drain(context.Background(), DrainOptions{})
	if !errors.Is(err, tv.ErrRetrieverUnusable) {
		t.Errorf("Drain = %v, want ErrRetrieverUnusable", err)
	}
	e.mu.Lock()
	hits := e.hits["/e2"]
	e.mu.Unlock()
	if hits != 0 || e.status(e.eps[1]) != tv.StatusNeed {
		t.Errorf("the second episode was tried (%d requests) after the retriever became unusable", hits)
	}
}

// Older episodes go first, however their candidates arrived.
func TestDrainOrder(t *testing.T) {
	e := newEnv(t, 2, "retrievers.parallel=1")
	hd := fixture(t, "hd-eng-fre.mkv")
	e.offer("e2", hd, e.eps[1])
	e.offer("e1", hd, e.eps[0])
	results, err := e.m.Drain(context.Background(), DrainOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(results) != 2 || results[0].EpisodeID != e.eps[0] || results[1].EpisodeID != e.eps[1] {
		t.Errorf("drained %v, want episodes %v in air date order", results, e.eps)
	}
}

// An episode a searcher answered about within the TTL isn't searched again, whether the answer
// had candidates or none, until the TTL runs out. Another searcher's answer doesn't count.
func TestSearchTTL(t *testing.T) {
	e := newEnv(t, 3, "searchers.enabled=easynews", "searchers.results_ttl=4h")
	ctx := context.Background()
	e.offer("e1", []byte("x"), e.eps[0])
	if _, err := e.st.ReplaceCandidates(ctx, []store.CandidateSet{
		{EpisodeID: e.eps[1], Searcher: "easynews"},
		{EpisodeID: e.eps[2], Searcher: "other"},
	}); err != nil {
		t.Fatal(err)
	}
	var eps []*tv.Episode
	for _, id := range e.eps {
		ep, err := e.st.Episode(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		eps = append(eps, ep)
	}
	due := func(at time.Time) []int64 {
		t.Helper()
		got, err := dueForSearch(ctx, e.st, e.m.config(ctx), eps, at)
		if err != nil {
			t.Fatal(err)
		}
		var ids []int64
		for _, ep := range got {
			ids = append(ids, ep.ID)
		}
		return ids
	}
	if got := due(time.Now()); len(got) != 1 || got[0] != e.eps[2] {
		t.Errorf("due now: %v, want only %d", got, e.eps[2])
	}
	if got := due(time.Now().Add(4*time.Hour + time.Minute)); len(got) != 3 {
		t.Errorf("due after the TTL: %v, want all three", got)
	}

	// A download with nothing left to try doesn't search an episode searched just now.
	searched, err := e.m.searchForDownload(ctx, e.eps[1], false)
	if err != nil || searched {
		t.Errorf("searchForDownload = %t, %v, want it to decline", searched, err)
	}
}

// With no searchers enabled nothing counts as searched recently, so the search goes ahead and
// says why it can't.
func TestSearchTTLWithoutSearchers(t *testing.T) {
	e := newEnv(t, 1)
	_, err := e.m.searchForDownload(context.Background(), e.eps[0], false)
	if !errors.Is(err, ErrConfig) {
		t.Errorf("searchForDownload = %v, want the configuration error", err)
	}
}

// A cycle searches the wanted episodes and saves what it finds, for the queue to download. Run again soon
// after, it doesn't search what it just searched, unless forced. A paused series isn't
// searched at all.
func TestCycle(t *testing.T) {
	e := newEnv(t, 2, withSearcher...)
	ctx := context.Background()
	e.release("Some.Show.S01E01.1080p.WEB-DL.x264-GRP.mkv", fixture(t, "hd-eng-fre.mkv"))
	run := func(sc scope) CycleResult {
		t.Helper()
		res, err := e.m.cycle(cycleOptions{check: sc}).Value(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return res
	}

	res := run(scope{all: true})
	if res.Wanted != 2 || res.Searched != 2 || res.Found != 1 || e.searches == 0 {
		t.Fatalf("first cycle: %+v after %d searches", res, e.searches)
	}
	if _, err := e.m.Drain(ctx, DrainOptions{}); err != nil {
		t.Fatal(err)
	}
	if e.status(e.eps[0]) != tv.StatusHave || e.status(e.eps[1]) != tv.StatusNeed {
		t.Errorf("after the first cycle: %v %v", e.status(e.eps[0]), e.status(e.eps[1]))
	}

	searches := e.searches
	if res := run(scope{all: true}); res.Searched != 0 || e.searches != searches {
		t.Errorf("second cycle searched %d episodes (%d requests), want none within the TTL", res.Searched, e.searches-searches)
	}
	if res := run(scope{all: true, forceAll: true}); res.Searched != 1 || e.searches == searches {
		t.Errorf("forced cycle: %+v, want the one wanted episode searched", res)
	}

	ep, err := e.st.Episode(ctx, e.eps[1])
	if err != nil {
		t.Fatal(err)
	}
	s, err := e.st.Series(ctx, ep.SeriesID)
	if err != nil {
		t.Fatal(err)
	}
	sub := s.Subscription
	sub.Paused = true
	if err := e.st.UpdateSubscription(ctx, s.ID, sub); err != nil {
		t.Fatal(err)
	}
	searches = e.searches
	if res := run(scope{all: true, forceAll: true}); res.Wanted != 0 || e.searches != searches {
		t.Errorf("paused series: %+v after %d requests, want it left alone", res, e.searches-searches)
	}
}

// Refused credentials would be refused for every series, so a check stops at the first refusal
// instead of sending them again for each one.
func TestCycleStopsWhenCredentialsRefused(t *testing.T) {
	e := newEnv(t, 1, withSearcher...)
	ctx := context.Background()
	e.rssRefused = true
	r := tv.SeriesRefresh{Preferred: "a", Sources: []tv.SeriesSource{{Provider: "a", ID: "2",
		Info: tv.SeriesInfo{Name: "Other Show"}}}}
	r.Episodes.Groups = []tv.EpisodeGroup{{Status: tv.StatusNeed, Members: []tv.ProviderEpisode{{
		Provider: "a", ProviderID: "o1", Season: 1, Episode: 1, Name: "Pilot", Airdate: "2020-01-01"}}}}
	sub := tv.Subscription{Preferred: "a", Resolutions: tv.Resolutions{tv.ResolutionHD},
		DynamicRange: tv.AllDynamicRanges, Path: "Other_Show", Identifier: tv.IdentifierEpcode}
	if _, err := e.st.AddSeries(ctx, sub, r); err != nil {
		t.Fatal(err)
	}

	res, err := e.m.cycle(cycleOptions{check: scope{all: true}}).Value(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if e.searches != 1 || res.Searched != 0 {
		t.Errorf("%d searches sent, %d episodes searched, want 1 refused search and nothing more", e.searches, res.Searched)
	}
}

// A search that can't start fails at once and starts nothing. One that fails once started is
// toasted to the tab that asked, naming what it was for, since nobody waits on its answer.
func TestSearchFailures(t *testing.T) {
	e := newEnv(t, 1)
	ctx := events.WithAudience(context.Background(), "tab-a")
	id := e.series()
	if _, err := e.m.Search(ctx, SearchRequest{SeriesID: id, EpisodeIDs: e.eps}); !errors.Is(err, ErrConfig) {
		t.Fatalf("with no searcher: %v, want ErrConfig", err)
	}

	e = newEnv(t, 1, withSearcher...)
	id = e.series()
	e.rssRefused = true
	sub := e.m.Events().Subscribe(16, events.TopicToast)
	defer sub.Close()
	f, err := e.m.Search(ctx, SearchRequest{SeriesID: id, EpisodeIDs: e.eps})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Value(context.Background()); err == nil {
		t.Fatal("the search succeeded, want the refusal")
	}
	select {
	case ev := <-sub.Events():
		if tt := ev.Toast; tt.Audience != "tab-a" || tt.Type != events.ToastError || tt.Title != "Search for Some Show 1x1 failed" {
			t.Errorf("toast %+v, want an error to tab-a for Some Show 1x1", tt)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no toast for the failed search")
	}
}

// Merging check requests keeps force per series.
func TestScopeMerge(t *testing.T) {
	var sc scope
	sc.add(CheckRequest{SeriesIDs: []int64{1}, Force: true})
	sc.add(CheckRequest{})
	sc.add(CheckRequest{SeriesIDs: []int64{2}})
	sc.add(CheckRequest{SeriesIDs: []int64{1}}) // doesn't undo the earlier force
	if !sc.includes(3) || !sc.forced(1) || sc.forced(2) || sc.forced(3) {
		t.Errorf("merged scope %+v: includes 3 %t, forced 1 %t 2 %t 3 %t", sc, sc.includes(3), sc.forced(1), sc.forced(2), sc.forced(3))
	}
}

// The loop checks at startup and again at each listed hour, picks up a change to the hours
// without a restart, and stops when its context does. It runs in a bubble, where time is fake
// and only moves when everything is waiting, so a day of schedule takes no time at all.
//
// Only Run's goroutines are in the bubble. The test server, and any connection to it, would be
// blocked on the network, which never counts as waiting, so nothing here searches.
func TestRunSchedule(t *testing.T) {
	e := newEnv(t, 1, "providers.enabled=")
	// Stored, as config set does, since an override in the environment would outrank the
	// later change.
	if err := e.m.app.Settings.Set(context.Background(), "searchers.hours", "6"); err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		// A manager of its own, so that its channels and timers belong to the bubble: a
		// goroutine waiting on anything from outside it doesn't count as waiting.
		ctx, stop := context.WithCancel(context.Background())
		m := New(ctx, e.m.app, Options{UserAgent: "test"})
		defer m.Close(context.Background())
		var mu sync.Mutex
		checks := 0
		m.loop.started = func(o cycleOptions) {
			mu.Lock()
			defer mu.Unlock()
			if !o.check.empty() {
				checks++
			}
		}
		count := func() int {
			synctest.Wait()
			mu.Lock()
			defer mu.Unlock()
			return checks
		}
		done := make(chan error, 1)
		go func() { done <- m.Run(ctx) }()
		// Whatever fails, the loop stops before the bubble ends.
		defer func() { stop(); <-done }()

		// The bubble's clock starts at midnight UTC, 2000-01-01.
		start := time.Now()
		at := func(h int) time.Duration {
			first := nextCheck(start, []int{h}, 0)
			return first.Sub(time.Now()) + time.Hour
		}
		if got := count(); got != 1 {
			t.Fatalf("%d checks at startup, want 1", got)
		}
		time.Sleep(at(6) - 2*time.Hour)
		if got := count(); got != 1 {
			t.Errorf("%d checks before 06:00, want still 1", got)
		}
		time.Sleep(2 * time.Hour)
		if got := count(); got != 2 {
			t.Errorf("%d checks after 06:00, want the 06:xx check", got)
		}

		// The hours change in the database while it runs.
		// Set invalidates the settings cache, which matters here: the cache was filled outside
		// the bubble, by the wall clock, and the bubble's clock is years behind it, so its TTL
		// would never run out.
		if err := m.app.Settings.Set(ctx, "searchers.hours", "9"); err != nil {
			t.Fatal(err)
		}
		time.Sleep(at(9))
		if got := count(); got != 3 {
			t.Errorf("%d checks after 09:00, want the 09:xx check too", got)
		}

		stop()
		if err := <-done; err != nil {
			t.Errorf("Run = %v", err)
		}
		done <- nil // for the deferred stop
	})
}

// The channel Check returns closes once the cycle that takes the request has started, and not
// before, so a button waiting on it shows the check running when it stops waiting.
func TestCheckSaysWhenStarted(t *testing.T) {
	e := newEnv(t, 1, "providers.enabled=")
	synctest.Test(t, func(t *testing.T) {
		ctx, stop := context.WithCancel(context.Background())
		m := New(ctx, e.m.app, Options{UserAgent: "test"})
		defer m.Close(context.Background())
		// Holds the cycle back from starting until released.
		release := make(chan struct{})
		m.loop.started = func(cycleOptions) { <-release }
		started := m.Check(CheckRequest{SeriesIDs: []int64{1}})
		done := make(chan error, 1)
		go func() { done <- m.Run(ctx) }()
		defer func() { stop(); <-done }()

		synctest.Wait()
		select {
		case <-started:
			t.Fatal("closed before the cycle started")
		default:
		}
		close(release)
		synctest.Wait()
		select {
		case <-started:
		default:
			t.Fatal("still open once the cycle had started")
		}
	})
}

// Wanting an aired episode asks for a check of its series. Not wanting one asks for nothing.
func TestSetEpisodeStatusChecks(t *testing.T) {
	e := newEnv(t, 2)
	ctx := context.Background()
	pending := func() scope {
		e.m.loop.mu.Lock()
		defer e.m.loop.mu.Unlock()
		sc := e.m.loop.pending
		e.m.loop.pending = scope{}
		return sc
	}
	if err := e.m.SetEpisodeStatus(ctx, e.eps[:1], tv.StatusIgnore); err != nil {
		t.Fatal(err)
	}
	if sc := pending(); !sc.empty() {
		t.Errorf("ignoring asked for a check: %+v", sc)
	}
	if err := e.m.SetEpisodeStatus(ctx, e.eps, tv.StatusNeed); err != nil {
		t.Fatal(err)
	}
	ep, _ := e.st.Episode(ctx, e.eps[0])
	if sc := pending(); sc.all || len(sc.series) != 1 || !sc.includes(ep.SeriesID) || sc.forced(ep.SeriesID) {
		t.Errorf("wanting asked for %+v, want an unforced check of series %d", sc, ep.SeriesID)
	}
}

// withKodi are the settings that make the test server Kodi.
var withKodi = []string{"notifiers.enabled=kodi", "notifiers.kodi.transport=http", "notifiers.kodi.host=127.0.0.1",
	"notifiers.kodi.http_port={port}", "notifiers.kodi.individual=true", "notifiers.kodi.notify=true"}

// A drain that downloads episodes of two series tells Kodi once: a scan of each series'
// directory, then one toast. A drain that downloads nothing tells it nothing.
func TestDrainNotifies(t *testing.T) {
	e := newEnv(t, 1, withKodi...)
	ctx := context.Background()
	// A second series, with an episode of its own.
	r := tv.SeriesRefresh{Preferred: "a", Sources: []tv.SeriesSource{{Provider: "a", ID: "2", Info: tv.SeriesInfo{Name: "Other Show"}}},
		Episodes: tv.ReconciledSet{Groups: []tv.EpisodeGroup{{Status: tv.StatusNeed, Members: []tv.ProviderEpisode{
			{Provider: "a", ProviderID: "o1", Season: 1, Episode: 1, Airdate: "2020-02-01"}}}}}}
	other, err := e.st.AddSeries(ctx, tv.Subscription{Preferred: "a", Resolutions: tv.Resolutions{tv.ResolutionHD}, DynamicRange: tv.AllDynamicRanges, Path: "Other_Show",
		Identifier: tv.IdentifierEpcode}, r)
	if err != nil {
		t.Fatal(err)
	}
	oeps, err := e.st.ListEpisodes(ctx, store.EpisodeFilter{SeriesID: &other})
	if err != nil {
		t.Fatal(err)
	}
	hd := fixture(t, "hd-eng-fre.mkv")
	e.offer("e1", hd, e.eps[0])
	e.offer("o1", hd, oeps[0].ID)

	if _, err := e.m.Drain(ctx, DrainOptions{}); err != nil {
		t.Fatal(err)
	}
	e.mu.Lock()
	var calls []string
	for _, c := range e.kodi {
		if c != "XBMC.GetInfoBooleans" && c != "JSONRPC.SetConfiguration" {
			calls = append(calls, c)
		}
	}
	e.mu.Unlock()
	want := []string{"VideoLibrary.Scan " + e.tvdir + "/Some_Show/", "VideoLibrary.Scan " + e.tvdir + "/Other_Show/",
		"GUI.ShowNotification"}
	if !slices.Equal(calls, want) {
		t.Errorf("kodi calls %q, want %q", calls, want)
	}

	e.mu.Lock()
	e.kodi = nil
	e.mu.Unlock()
	if _, err := e.m.Drain(ctx, DrainOptions{}); err != nil {
		t.Fatal(err)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if len(e.kodi) != 0 {
		t.Errorf("a drain with nothing to download called kodi: %q", e.kodi)
	}
}

// A download a dead process renamed into place but never recorded is finished by recovery,
// and announced like any other: it's in the library, and Kodi needs to know.
func TestDrainNotifiesRecovered(t *testing.T) {
	e := newEnv(t, 1, withKodi...)
	ctx := context.Background()
	e.offer("e1", fixture(t, "hd-eng-fre.mkv"), e.eps[0])
	dir := filepath.Join(e.tvdir, "Some_Show", "s1")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	claim, err := e.st.ClaimCandidate(ctx, e.eps[0], store.ClaimOptions{Owner: "dead", Dir: dir, MaxAttempts: 3})
	if err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(dir, "Some_Show-s01e01.Part_1.mkv")
	if err := os.WriteFile(dest, fixture(t, "hd-eng-fre.mkv"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := e.st.SetDestPath(ctx, claim.Primary().ID, "dead", dest); err != nil {
		t.Fatal(err)
	}
	if err := e.st.PauseClaims(ctx, "dead"); err != nil {
		t.Fatal(err)
	}

	if _, err := e.m.Drain(ctx, DrainOptions{}); err != nil {
		t.Fatal(err)
	}
	if e.status(e.eps[0]) != tv.StatusHave {
		t.Fatal("the recovered download wasn't recorded")
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if !slices.Contains(e.kodi, "VideoLibrary.Scan "+e.tvdir+"/Some_Show/") || !slices.Contains(e.kodi, "GUI.ShowNotification") {
		t.Errorf("kodi calls %q, want a scan of the series and a toast", e.kodi)
	}
}

// Episodes of one series group into one item, in episode order, and so does a file that holds
// several.
func TestRetrievedEvent(t *testing.T) {
	e := newEnv(t, 3)
	ev, err := e.m.retrievedEvent(context.Background(), []*download.Result{
		{EpisodeID: e.eps[2], SeriesID: e.series(), Path: "/x/3"},
		{EpisodeID: e.eps[1], SeriesID: e.series()}, // not retrieved
		{EpisodeID: e.eps[0], SeriesID: e.series(), Path: "/x/1", Episodes: e.eps[:2]},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(ev.Items) != 1 || ev.Episodes() != 3 || ev.Items[0].Episodes[0].ID != e.eps[0] || ev.Items[0].Episodes[2].ID != e.eps[2] {
		t.Errorf("event %+v, want one item of three episodes in order", ev)
	}
}

func (e *env) series() int64 {
	e.t.Helper()
	ep, err := e.st.Episode(context.Background(), e.eps[0])
	if err != nil {
		e.t.Fatal(err)
	}
	return ep.SeriesID
}

// A process killed mid-download leaves a claim whose lease is still fresh when a quick restart
// drains the queue. Once the lease lapses, the queue processor resumes it, without waiting
// for a check.
func TestRunResumesDeadClaim(t *testing.T) {
	e := newEnv(t, 1, "searchers.hours=")
	ctx := context.Background()
	e.offer("e1", fixture(t, "hd-eng-fre.mkv"), e.eps[0])
	dir := filepath.Join(e.tvdir, "Some_Show", "s1")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	// The dead process's claim, renewed just before it died.
	if _, err := e.st.ClaimCandidate(ctx, e.eps[0], store.ClaimOptions{Owner: "dead", Dir: dir, MaxAttempts: 3}); err != nil {
		t.Fatal(err)
	}
	rctx, stop := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- e.m.Run(rctx) }()
	defer func() { stop(); <-done }()

	// The startup drain finds the lease fresh and leaves it alone.
	time.Sleep(200 * time.Millisecond)
	if e.status(e.eps[0]) != tv.StatusNeed {
		t.Fatal("the fresh claim was taken over")
	}
	// The lease lapses, as it would a minute after the process died.
	db, err := sql.Open("sqlite", e.m.config(ctx).Database.SQLite.Path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`UPDATE episode_candidates SET heartbeat_at = ? WHERE claim_owner = 'dead'`,
		time.Now().Add(-2*download.StaleAfter).UTC().Format(time.RFC3339)); err != nil {
		t.Fatal(err)
	}
	poke(e.m.queue.wake) // instead of waiting for the next tick
	for deadline := time.Now().Add(10 * time.Second); e.status(e.eps[0]) != tv.StatusHave; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the abandoned download was never resumed")
		}
	}
}

// A notifier that fails (here, Kodi on a port nothing listens on) fails neither the drain nor
// the next one.
func TestNotifierFailureDoesntStopTheQueue(t *testing.T) {
	e := newEnv(t, 2, "notifiers.enabled=kodi", "notifiers.kodi.host=127.0.0.1", "notifiers.kodi.tcp_port=1")
	ctx := context.Background()
	hd := fixture(t, "hd-eng-fre.mkv")
	e.offer("e1", hd, e.eps[0])
	if _, err := e.m.Drain(ctx, DrainOptions{}); err != nil {
		t.Fatalf("Drain = %v, want a failing notifier not to fail it", err)
	}
	e.offer("e2", hd, e.eps[1])
	if _, err := e.m.Drain(ctx, DrainOptions{}); err != nil {
		t.Fatal(err)
	}
	if e.status(e.eps[0]) != tv.StatusHave || e.status(e.eps[1]) != tv.StatusHave {
		t.Errorf("statuses %v %v, want both had", e.status(e.eps[0]), e.status(e.eps[1]))
	}
}

// Removing a series stops its download at once, without waiting for a heartbeat, and deletes
// the partial. The episode it already had keeps its file.
func TestRemoveSeriesMidDownload(t *testing.T) {
	e := newEnv(t, 2)
	ctx := context.Background()
	hd := fixture(t, "hd-eng-fre.mkv")
	e.offer("e2", hd, e.eps[1])
	res, err := DownloadOutcome(e.m.Download(download.Request{EpisodeID: e.eps[1]}).Value(ctx))
	if err != nil || !res.Retrieved() {
		t.Fatalf("downloading the episode to keep: %+v, %v", res, err)
	}
	e.offer("e1", hd, e.eps[0])
	e.mu.Lock()
	e.stall["/e1"] = true
	e.mu.Unlock()
	f := e.m.Download(download.Request{EpisodeID: e.eps[0]})
	dir := filepath.Join(e.tvdir, "Some_Show", "s1")
	parts := func() []string { p, _ := filepath.Glob(filepath.Join(dir, ".stagehand-*.part")); return p }
	for deadline := time.Now().Add(5 * time.Second); len(parts()) == 0; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the download never started")
		}
	}

	started := time.Now()
	if _, err := e.m.RemoveSeries(ctx, e.series()); err != nil {
		t.Fatal(err)
	}
	// Well short of the 15 second heartbeat, which is what it would take otherwise.
	if took := time.Since(started); took > 5*time.Second {
		t.Errorf("removal took %v, waiting for the download to notice", took)
	}
	select {
	case <-f.Finished():
	default:
		t.Error("the download is still running")
	}
	if p := parts(); len(p) != 0 {
		t.Errorf("partials left behind: %q", p)
	}
	if _, err := os.Stat(res.Path); err != nil {
		t.Errorf("the downloaded episode's file: %v", err)
	}
}

// Ignoring an episode is cancelling its download: the one under way stops at once and its
// partial is deleted, and so is one an earlier pause left behind, which nothing would resume.
func TestIgnoreDeletesPartials(t *testing.T) {
	e := newEnv(t, 2)
	ctx := context.Background()
	hd := fixture(t, "hd-eng-fre.mkv")
	dir := filepath.Join(e.tvdir, "Some_Show", "s1")
	parts := func() []string { p, _ := filepath.Glob(filepath.Join(dir, ".stagehand-*.part")); return p }

	// A partial held by a candidate nobody is downloading.
	e.offer("e2", hd, e.eps[1])
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	claim, err := e.st.ClaimCandidate(ctx, e.eps[1], store.ClaimOptions{Owner: "dead", Dir: dir, MaxAttempts: 3})
	if err != nil {
		t.Fatal(err)
	}
	idle := claim.Primary().TempPath
	if err := os.WriteFile(idle, []byte("some of it"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := e.st.ReleaseCandidate(ctx, claim.Primary().ID, "dead",
		store.Release{Disposition: tv.DispositionPending, Refund: true, KeepTemp: true}); err != nil {
		t.Fatal(err)
	}

	// And a download under way.
	e.offer("e1", hd, e.eps[0])
	e.mu.Lock()
	e.stall["/e1"] = true
	e.mu.Unlock()
	f := e.m.Download(download.Request{EpisodeID: e.eps[0]})
	for deadline := time.Now().Add(5 * time.Second); len(parts()) < 2; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("the download never started: partials %q", parts())
		}
	}

	if err := e.m.IgnoreEpisodes(ctx, e.eps); err != nil {
		t.Fatal(err)
	}
	select {
	case <-f.Finished():
	case <-time.After(5 * time.Second):
		t.Fatal("the download is still running")
	}
	if p := parts(); len(p) != 0 {
		t.Errorf("partials left behind: %q", p)
	}
	if c := e.candidateByKey(e.eps[1], "e2"); c.TempPath != "" {
		t.Errorf("the idle candidate still records its partial %q", c.TempPath)
	}
}

// Subscription settings arrive as text and are validated before anything changes. Changes
// that affect searching ask for a forced check, and unpausing for an ordinary one.
func TestUpdateSubscription(t *testing.T) {
	e := newEnv(t, 1)
	ctx := context.Background()
	id := e.series()
	pending := func() scope {
		e.m.loop.mu.Lock()
		defer e.m.loop.mu.Unlock()
		sc := e.m.loop.pending
		e.m.loop.pending = scope{}
		return sc
	}

	if _, err := e.m.UpdateSubscription(ctx, id, map[string]string{"paused": "yes", "resolutions": "nonsense"}); !errors.Is(err, ErrInvalid) {
		t.Errorf("a bad value = %v, want ErrInvalid", err)
	}
	for _, empty := range []map[string]string{{"resolutions": ""}, {"dynamic_range": " , "}} {
		if _, err := e.m.UpdateSubscription(ctx, id, empty); !errors.Is(err, ErrInvalid) {
			t.Errorf("an empty list %v = %v, want ErrInvalid", empty, err)
		}
	}
	// The old setting is refused, naming what replaced it.
	if _, err := e.m.UpdateSubscription(ctx, id, map[string]string{"quality": "UHD"}); !errors.Is(err, ErrInvalid) ||
		!strings.Contains(err.Error(), "resolutions") {
		t.Errorf("quality = %v, want ErrInvalid naming resolutions", err)
	}
	if _, err := e.m.UpdateSubscription(ctx, id, map[string]string{"colour": "blue"}); !errors.Is(err, ErrInvalid) {
		t.Errorf("an unknown setting = %v, want ErrInvalid", err)
	}
	if s, _ := e.st.Series(ctx, id); s.Paused {
		t.Error("a refused update paused the series")
	}

	s, err := e.m.UpdateSubscription(ctx, id, map[string]string{" paused ": "yes"})
	if err != nil || !s.Paused {
		t.Fatalf("pausing: %+v, %v", s, err)
	}
	if sc := pending(); !sc.empty() {
		t.Errorf("pausing asked for a check: %+v", sc)
	}
	if _, err := e.m.UpdateSubscription(ctx, id, map[string]string{"paused": "no"}); err != nil {
		t.Fatal(err)
	}
	if sc := pending(); !sc.includes(id) || sc.forced(id) {
		t.Errorf("unpausing asked for %+v, want an unforced check of series %d", sc, id)
	}
	if _, err := e.m.UpdateSubscription(ctx, id, map[string]string{"search_string": "Another Name"}); err != nil {
		t.Fatal(err)
	}
	if sc := pending(); !sc.forced(id) {
		t.Errorf("changing the search string asked for %+v, want a forced check of series %d", sc, id)
	}
	// A form saving a field as it loses focus sends what's set already, which mustn't force
	// another search each time.
	if _, err := e.m.UpdateSubscription(ctx, id, map[string]string{"search_string": "Another Name", "audio": ""}); err != nil {
		t.Fatal(err)
	}
	if sc := pending(); !sc.empty() {
		t.Errorf("setting what's set already asked for %+v, want nothing", sc)
	}
}

// Changes made in a panel that's still open save at once but don't search: the check waits
// for the panel to close, and then asks for one search for all of them, or for none when they
// left the series searching for what it did before.
func TestUpdateSubscriptionDeferred(t *testing.T) {
	e := newEnv(t, 1)
	ctx := context.Background()
	id := e.series()
	pending := func() scope {
		e.m.loop.mu.Lock()
		defer e.m.loop.mu.Unlock()
		sc := e.m.loop.pending
		e.m.loop.pending = scope{}
		return sc
	}
	change := func(k, v string) {
		t.Helper()
		if _, err := e.m.UpdateSubscriptionDeferred(ctx, id, map[string]string{k: v}); err != nil {
			t.Fatal(err)
		}
	}

	change("resolutions", "UHD")
	change("search_string", "Another Name")
	change("audio", "en,original")
	if s, _ := e.st.Series(ctx, id); !slices.Equal(s.Resolutions, tv.Resolutions{tv.ResolutionUHD}) || s.SearchString != "Another Name" {
		t.Errorf("held changes weren't saved: %+v", s.Subscription)
	}
	if sc := pending(); !sc.empty() {
		t.Fatalf("held changes asked for %+v already", sc)
	}
	e.m.ReleaseDeferredCheck(id)
	if sc := pending(); !sc.forced(id) {
		t.Errorf("releasing asked for %+v, want a forced check of series %d", sc, id)
	}
	e.m.ReleaseDeferredCheck(id)
	if sc := pending(); !sc.empty() {
		t.Errorf("releasing twice asked for %+v the second time", sc)
	}

	// Changed and changed back is what it was.
	change("resolutions", "SD")
	change("resolutions", "UHD")
	e.m.ReleaseDeferredCheck(id)
	if sc := pending(); !sc.empty() {
		t.Errorf("changing and changing back asked for %+v, want nothing", sc)
	}

	// Each search setting counts on its own.
	change("dynamic_range", "SDR")
	e.m.ReleaseDeferredCheck(id)
	if sc := pending(); !sc.forced(id) {
		t.Errorf("changing only the dynamic range asked for %+v, want a forced check", sc)
	}
	change("audio", "fr")
	e.m.ReleaseDeferredCheck(id)
	if sc := pending(); !sc.forced(id) {
		t.Errorf("changing only the audio asked for %+v, want a forced check", sc)
	}

	// Pausing, and unpausing: an ordinary check, as the immediate path asks for.
	change("paused", "true")
	e.m.ReleaseDeferredCheck(id)
	if sc := pending(); !sc.empty() {
		t.Errorf("pausing asked for %+v", sc)
	}
	change("paused", "false")
	e.m.ReleaseDeferredCheck(id)
	if sc := pending(); !sc.includes(id) || sc.forced(id) {
		t.Errorf("unpausing asked for %+v, want an unforced check", sc)
	}

	// A series paused by the time the changes are released isn't searched.
	change("resolutions", "SD")
	change("paused", "true")
	e.m.ReleaseDeferredCheck(id)
	if sc := pending(); !sc.empty() {
		t.Errorf("a paused series was asked to check: %+v", sc)
	}
}

// If nothing says the panel closed, the check goes ahead when the changes have been left alone
// for a while, so a page closed with the panel open doesn't leave the series unsearched.
func TestUpdateSubscriptionDeferredTimesOut(t *testing.T) {
	e := newEnv(t, 1)
	e.m.deferredWait = 30 * time.Millisecond
	id := e.series()
	if _, err := e.m.UpdateSubscriptionDeferred(context.Background(), id, map[string]string{"resolutions": "UHD"}); err != nil {
		t.Fatal(err)
	}
	e.waitFor("the held check", func() bool {
		e.m.loop.mu.Lock()
		defer e.m.loop.mu.Unlock()
		return e.m.loop.pending.forced(id)
	})
}

// serveInBackground runs the queue processor as Run does, until the test ends.
func (e *env) serveInBackground() {
	e.t.Helper()
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		if _, err := e.m.serve(ctx, serveOptions{}); err != nil {
			e.t.Errorf("serve: %v", err)
		}
	}()
	// The manager closes first, as it does in Run, where the processor and the downloads
	// share a context. Otherwise the processor waits for its downloads to end on their own,
	// which a stalled one takes minutes to do.
	e.t.Cleanup(func() { e.m.Close(context.Background()); stop(); <-done })
}

// waitFor polls cond until it holds, failing the test after a few seconds.
func (e *env) waitFor(what string, cond func() bool) {
	e.t.Helper()
	for deadline := time.Now().Add(5 * time.Second); !cond(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			e.t.Fatalf("timed out waiting: %s", what)
		}
	}
}

// state is an episode's place in the queue as the manager reports it, or "" if it's not there.
func (e *env) state(ep int64) QueueState {
	e.t.Helper()
	entries, err := e.m.Queue(context.Background())
	if err != nil {
		e.t.Fatal(err)
	}
	for _, en := range entries {
		if en.EpisodeID == ep {
			return en.State
		}
	}
	return ""
}

// Moving an episode into the running slot starts it and pauses the one it displaced, which
// resumes from its partial once the slot is free again.
func TestMoveInQueuePreempts(t *testing.T) {
	e := newEnv(t, 2, "retrievers.parallel=1")
	hd := fixture(t, "hd-eng-fre.mkv")
	e.offer("e1", hd, e.eps[0])
	e.offer("e2", hd, e.eps[1])
	e.mu.Lock()
	e.stall["/e1"] = true
	e.mu.Unlock()
	e.serveInBackground()
	e.waitFor("the first episode downloading", func() bool { return e.state(e.eps[0]) == QueueDownloading })
	if s := e.state(e.eps[1]); s != QueueWaiting {
		t.Errorf("second episode %q, want waiting for the one slot", s)
	}

	if err := e.m.MoveInQueue(context.Background(), e.eps[1:2], 0); err != nil {
		t.Fatal(err)
	}
	e.waitFor("the moved episode downloaded", func() bool { return e.status(e.eps[1]) == tv.StatusHave })
	cands, err := e.st.ListCandidates(context.Background(), e.eps[0])
	if err != nil {
		t.Fatal(err)
	}
	if c := cands[0]; c.Attempts > 1 || c.TempPath == "" {
		t.Errorf("displaced candidate: %d attempts, temp %q, want its attempt refunded and partial kept", c.Attempts, c.TempPath)
	}
	// Back in the slot, it's started again. That it resumes from the partial rather than
	// starting over is the downloader's business, and tested there.
	e.waitFor("the displaced episode resumed", func() bool {
		e.mu.Lock()
		defer e.mu.Unlock()
		return e.hits["/e1"] >= 2
	})
	e.waitFor("the displaced episode downloading again", func() bool { return e.state(e.eps[0]) == QueueDownloading })
}

// Notifications wait until the queue is idle, so a run of downloads makes one.
func TestServeNotifiesWhenIdle(t *testing.T) {
	e := newEnv(t, 2, append([]string{"retrievers.parallel=1"}, withKodi...)...)
	hd := fixture(t, "hd-eng-fre.mkv")
	e.offer("e1", hd, e.eps[0])
	e.offer("e2", hd, e.eps[1])
	toasts := func() int {
		e.mu.Lock()
		defer e.mu.Unlock()
		n := 0
		for _, c := range e.kodi {
			if c == "GUI.ShowNotification" {
				n++
			}
		}
		return n
	}
	e.serveInBackground()
	e.waitFor("a notification", func() bool { return toasts() > 0 })
	if e.status(e.eps[0]) != tv.StatusHave || e.status(e.eps[1]) != tv.StatusHave {
		t.Error("notified before both episodes arrived")
	}
	time.Sleep(100 * time.Millisecond)
	if n := toasts(); n != 1 {
		t.Errorf("%d notifications, want one for both episodes", n)
	}
}

// An episode whose download fails is held rather than tried again at once, and a retry
// releases it.
func TestServeHoldsFailures(t *testing.T) {
	e := newEnv(t, 1)
	e.offer("e1", fixture(t, "hd-eng-fre.mkv"), e.eps[0])
	e.broken["/e1"] = true
	e.serveInBackground()
	e.waitFor("the failure held", func() bool { return e.state(e.eps[0]) == QueueHeld })
	e.mu.Lock()
	hits := e.hits["/e1"]
	e.broken["/e1"] = false
	e.mu.Unlock()
	time.Sleep(100 * time.Millisecond)
	e.mu.Lock()
	again := e.hits["/e1"]
	e.mu.Unlock()
	if again != hits {
		t.Errorf("held episode was tried again: %d requests, then %d", hits, again)
	}
	if _, err := e.m.Retry(context.Background(), e.eps[:1]); err != nil {
		t.Fatal(err)
	}
	e.waitFor("the retried episode downloaded", func() bool { return e.status(e.eps[0]) == tv.StatusHave })
}

// offerMore adds a candidate to an episode's, alongside those it has.
func (e *env) offerMore(key string, score int64, body []byte, ep int64) {
	e.t.Helper()
	e.mu.Lock()
	e.files["/"+key] = body
	e.mu.Unlock()
	cands, err := e.st.ListCandidates(context.Background(), ep)
	if err != nil {
		e.t.Fatal(err)
	}
	set := store.CandidateSet{EpisodeID: ep, Searcher: "easynews", Candidates: []tv.Candidate{{Filename: key + ".mkv",
		DedupKey: key, Size: int64(len(body)), Score: score, Retriever: retrieve.HTTPName,
		Payload: []byte(`{"url":"` + e.url + `/` + key + `"}`)}}}
	for _, c := range cands {
		set.Candidates = append(set.Candidates, *c)
	}
	if _, err := e.st.ReplaceCandidates(context.Background(), []store.CandidateSet{set}); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) candidateByKey(ep int64, key string) *tv.Candidate {
	e.t.Helper()
	cands, err := e.st.ListCandidates(context.Background(), ep)
	if err != nil {
		e.t.Fatal(err)
	}
	for _, c := range cands {
		if c.DedupKey == key {
			return c
		}
	}
	e.t.Fatalf("episode %d has no candidate %s", ep, key)
	return nil
}

func (e *env) entry(ep int64) QueueEntry {
	e.t.Helper()
	entries, err := e.m.Queue(context.Background())
	if err != nil {
		e.t.Fatal(err)
	}
	for _, en := range entries {
		if en.EpisodeID == ep {
			return en
		}
	}
	return QueueEntry{}
}

// Choosing another candidate for an episode mid-download swaps it in, in the same slot: the
// episode behind it waits rather than taking the slot in between.
func TestChooseCandidateInFlight(t *testing.T) {
	e := newEnv(t, 2, "retrievers.parallel=1")
	hd := fixture(t, "hd-eng-fre.mkv")
	e.offer("a", hd, e.eps[0])
	e.offerMore("b", 1, hd, e.eps[0])
	e.offer("e2", hd, e.eps[1])
	e.mu.Lock()
	e.stall["/a"], e.stall["/b"] = true, true
	e.mu.Unlock()
	e.serveInBackground()
	e.waitFor("the first episode downloading", func() bool { return e.state(e.eps[0]) == QueueDownloading })

	b := e.candidateByKey(e.eps[0], "b")
	if _, err := e.m.ChooseCandidate(context.Background(), b.ID); err != nil {
		t.Fatal(err)
	}
	e.waitFor("the chosen candidate downloading", func() bool {
		en := e.entry(e.eps[0])
		return en.State == QueueDownloading && en.CandidateID == b.ID
	})
	if s := e.state(e.eps[1]); s != QueueWaiting {
		t.Errorf("second episode %q, want it still waiting for the slot", s)
	}
	e.mu.Lock()
	hits := e.hits["/e2"]
	e.mu.Unlock()
	if hits != 0 {
		t.Errorf("the second episode was started in between (%d requests)", hits)
	}
	// The swapped-out one is rejected by the user, so it isn't taken again, and its partial is gone.
	if a := e.candidateByKey(e.eps[0], "a"); a.Disposition != tv.DispositionExcluded || a.Reason != replacedByChoice ||
		a.Attempts != 0 || a.TempPath != "" {
		t.Errorf("swapped-out candidate: %s (%q), %d attempts, temp %q, want excluded, its partial gone",
			a.Disposition, a.Reason, a.Attempts, a.TempPath)
	}
}

// Choosing a candidate for an episode that's only waiting marks the one that was next in line
// as rejected by the user, and leaves the others alone.
func TestChooseCandidateExcludesQueued(t *testing.T) {
	e := newEnv(t, 1)
	ctx := context.Background()
	hd := fixture(t, "hd-eng-fre.mkv")
	e.offer("a", hd, e.eps[0])
	e.offerMore("b", 1, hd, e.eps[0])
	e.offerMore("c", 0, hd, e.eps[0])
	b := e.candidateByKey(e.eps[0], "b")
	if _, err := e.m.ChooseCandidate(ctx, b.ID); err != nil {
		t.Fatal(err)
	}
	if a := e.candidateByKey(e.eps[0], "a"); a.Disposition != tv.DispositionExcluded || a.Reason != replacedByChoice {
		t.Errorf("the candidate that was next: %s (%q), want excluded by the choice", a.Disposition, a.Reason)
	}
	if c := e.candidateByKey(e.eps[0], "c"); c.Disposition != tv.DispositionPending {
		t.Errorf("a candidate that wasn't next: %s, want it left pending", c.Disposition)
	}
	if en := e.entry(e.eps[0]); en.CandidateID != b.ID {
		t.Errorf("queued candidate %d, want the chosen %d", en.CandidateID, b.ID)
	}
	// Choosing the candidate that's next anyway displaces nothing.
	if _, err := e.m.ChooseCandidate(ctx, b.ID); err != nil {
		t.Fatal(err)
	}
	if c := e.candidateByKey(e.eps[0], "c"); c.Disposition != tv.DispositionPending {
		t.Errorf("choosing the chosen again displaced %s", c.DedupKey)
	}
}

// Excluding the candidate an episode is waiting on moves its queue entry on to the next.
func TestExcludeCandidate(t *testing.T) {
	e := newEnv(t, 1)
	ctx := context.Background()
	hd := fixture(t, "hd-eng-fre.mkv")
	e.offer("a", hd, e.eps[0])
	e.offerMore("b", 1, hd, e.eps[0])
	a, b := e.candidateByKey(e.eps[0], "a"), e.candidateByKey(e.eps[0], "b")
	if en := e.entry(e.eps[0]); en.CandidateID != a.ID {
		t.Fatalf("queued candidate %d, want %d to start with", en.CandidateID, a.ID)
	}
	if err := e.m.ExcludeCandidate(ctx, a.ID, "wrong cut"); err != nil {
		t.Fatal(err)
	}
	if a := e.candidateByKey(e.eps[0], "a"); a.Disposition != tv.DispositionExcluded || a.Reason != "wrong cut" {
		t.Errorf("excluded candidate: %s (%q), want excluded with the reason", a.Disposition, a.Reason)
	}
	if en := e.entry(e.eps[0]); en.CandidateID != b.ID {
		t.Errorf("queued candidate %d, want the next one, %d", en.CandidateID, b.ID)
	}
}

// Choosing a version of an ignored episode, which is how a deleted file is downloaded again,
// wants it again.
func TestChooseCandidateWantsIgnored(t *testing.T) {
	e := newEnv(t, 1)
	ctx := context.Background()
	e.offer("a", fixture(t, "hd-eng-fre.mkv"), e.eps[0])
	if err := e.m.SetEpisodeStatus(ctx, e.eps[:1], tv.StatusIgnore); err != nil {
		t.Fatal(err)
	}
	if _, err := e.m.ChooseCandidate(ctx, e.candidateByKey(e.eps[0], "a").ID); err != nil {
		t.Fatal(err)
	}
	if got := e.status(e.eps[0]); got != tv.StatusNeed {
		t.Errorf("status %s, want need", got)
	}
	if en := e.entry(e.eps[0]); en.State != QueueWaiting {
		t.Errorf("queue entry %+v, want it waiting", en)
	}
}

// Versions says which version is current, which holds the file, and which can be chosen.
func TestVersions(t *testing.T) {
	e := newEnv(t, 1)
	ctx := context.Background()
	hd := fixture(t, "hd-eng-fre.mkv")
	e.offer("a", hd, e.eps[0])
	e.offerMore("b", 1, hd, e.eps[0])
	byKey := func(v *EpisodeVersions) map[string]Version {
		out := map[string]Version{}
		for _, x := range v.Versions {
			out[x.DedupKey] = x
		}
		return out
	}

	// a scores higher than b, so it's the one that would be taken.
	v, err := e.m.Versions(ctx, e.eps[0])
	if err != nil {
		t.Fatal(err)
	}
	got := byKey(v)
	if !got["a"].Current || got["a"].Choosable || got["b"].Current || !got["b"].Choosable || !v.CanSkip || v.Pinned {
		t.Errorf("waiting: a %+v, b %+v, can skip %v, pinned %v, want a current and b choosable",
			got["a"], got["b"], v.CanSkip, v.Pinned)
	}

	b := e.candidateByKey(e.eps[0], "b")
	if _, err := e.m.ChooseCandidate(ctx, b.ID); err != nil {
		t.Fatal(err)
	}
	v, _ = e.m.Versions(ctx, e.eps[0])
	got = byKey(v)
	if !got["b"].Current || !v.Pinned || v.Versions[0].DedupKey != "b" || !got["a"].Choosable || v.CanSkip {
		t.Errorf("chosen: b %+v, pinned %v, can skip %v, want b current and first, and a rejected with nothing to skip to",
			got["b"], v.Pinned, v.CanSkip)
	}

	if _, err := e.m.Drain(ctx, DrainOptions{}); err != nil {
		t.Fatal(err)
	}
	v, _ = e.m.Versions(ctx, e.eps[0])
	got = byKey(v)
	for _, x := range v.Versions {
		if x.Current {
			t.Errorf("%s is current for an episode with nothing queued", x.DedupKey)
		}
	}
	if !got["b"].HaveFile || got["b"].Choosable || got["a"].HaveFile || !got["a"].Choosable {
		t.Errorf("downloaded: b %+v, a %+v, want b the file, a choosable", got["b"], got["a"])
	}
}

// Choosing a candidate for an episode already had downloads it and replaces the file, and the
// episode stays had throughout.
func TestChooseCandidateReplaces(t *testing.T) {
	e := newEnv(t, 1)
	ctx := context.Background()
	hd := fixture(t, "hd-eng-fre.mkv")
	e.offer("first", hd, e.eps[0])
	if _, err := e.m.Drain(ctx, DrainOptions{}); err != nil {
		t.Fatal(err)
	}
	e.offerMore("second", 1, hd, e.eps[0])
	if q, _ := e.m.Queue(ctx); len(q) != 0 {
		t.Fatalf("queue %+v before choosing, want it empty", q)
	}
	second := e.candidateByKey(e.eps[0], "second")
	if _, err := e.m.ChooseCandidate(ctx, second.ID); err != nil {
		t.Fatal(err)
	}
	if e.status(e.eps[0]) != tv.StatusHave {
		t.Error("choosing a replacement changed the episode's status")
	}
	// The file stays until its replacement verifies, but it's no longer the version wanted.
	if first := e.candidateByKey(e.eps[0], "first"); first.Disposition != tv.DispositionExcluded || first.Reason != replacedByChoice {
		t.Errorf("replaced candidate %s (%q), want excluded by the choice", first.Disposition, first.Reason)
	}
	if _, err := e.m.Drain(ctx, DrainOptions{}); err != nil {
		t.Fatal(err)
	}
	history, err := e.m.History(ctx, time.Now().Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(history) != 2 || history[0].CandidateID != second.ID {
		t.Errorf("history %+v, want the replacement most recent", history)
	}
	parts, _ := filepath.Glob(filepath.Join(e.tvdir, "Some_Show", "s1", "*"))
	if len(parts) != 1 {
		t.Errorf("files %v, want the one", parts)
	}
	if q, _ := e.m.Queue(ctx); len(q) != 0 {
		t.Errorf("queue %+v after replacing, want it empty", q)
	}
	// Once the replacement has verified, the version it replaced is done with, not still
	// rejected by the user.
	if first := e.candidateByKey(e.eps[0], "first"); first.Disposition != tv.DispositionSuperseded {
		t.Errorf("replaced candidate %s, want superseded", first.Disposition)
	}
}

// Skipping excludes the current candidate and takes the next. Cancelling a wanted episode
// ignores it, and cancelling a replacement withdraws the choice but leaves the episode had.
func TestSkipAndCancel(t *testing.T) {
	e := newEnv(t, 2)
	ctx := context.Background()
	hd := fixture(t, "hd-eng-fre.mkv")
	e.offer("a", hd, e.eps[0])
	e.offerMore("b", 1, hd, e.eps[0])
	chosen, err := e.m.SkipCandidate(ctx, e.eps[0])
	if err != nil || chosen.DedupKey != "b" {
		t.Fatalf("SkipCandidate = %+v, %v, want b", chosen, err)
	}
	if a := e.candidateByKey(e.eps[0], "a"); a.Disposition != tv.DispositionExcluded {
		t.Errorf("skipped candidate %s, want excluded", a.Disposition)
	}
	if _, err := e.m.SkipCandidate(ctx, e.eps[0]); !errors.Is(err, ErrInvalid) {
		t.Errorf("skipping the last candidate = %v, want ErrInvalid", err)
	}

	if err := e.m.IgnoreEpisodes(ctx, e.eps[:1]); err != nil {
		t.Fatal(err)
	}
	if e.status(e.eps[0]) != tv.StatusIgnore || e.candidateByKey(e.eps[0], "b").Pinned {
		t.Errorf("cancelled: %s, pinned %v, want ignored and unpinned", e.status(e.eps[0]),
			e.candidateByKey(e.eps[0], "b").Pinned)
	}

	e.offer("c", hd, e.eps[1])
	if _, err := e.m.Drain(ctx, DrainOptions{}); err != nil {
		t.Fatal(err)
	}
	e.offerMore("d", 1, hd, e.eps[1])
	if _, err := e.m.ChooseCandidate(ctx, e.candidateByKey(e.eps[1], "d").ID); err != nil {
		t.Fatal(err)
	}
	if err := e.m.IgnoreEpisodes(ctx, e.eps[1:2]); err != nil {
		t.Fatal(err)
	}
	if q, _ := e.m.Queue(ctx); e.status(e.eps[1]) != tv.StatusHave || len(q) != 0 {
		t.Errorf("cancelled replacement: %s, queue %+v, want had and nothing queued", e.status(e.eps[1]), q)
	}
}

// An unusable retriever halts the queue, and both resuming it and retrying lift the halt, so
// downloads start at once instead of at the next check.
func TestQueueHaltLifts(t *testing.T) {
	lifts := map[string]func(e *env){
		"resume": func(e *env) { e.m.ResumeQueue() },
		"retry": func(e *env) {
			if _, err := e.m.Retry(context.Background(), e.eps[1:]); err != nil {
				e.t.Fatal(err)
			}
		},
	}
	for name, lift := range lifts {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, 2, "retrievers.parallel=1")
			hd := fixture(t, "hd-eng-fre.mkv")
			e.offer("e1", hd, e.eps[0])
			e.offer("e2", hd, e.eps[1])
			e.mu.Lock()
			e.refused["/e1"] = true
			e.mu.Unlock()
			e.serveInBackground()
			e.waitFor("the queue halted", func() bool { return e.m.QueueHalt() != nil })
			if h := e.m.QueueHalt(); !strings.Contains(h.Reason, "unusable") || h.Since.IsZero() {
				t.Errorf("halt %+v, want the retriever's error and when", h)
			}
			e.mu.Lock()
			e.refused["/e1"] = false
			e.mu.Unlock()
			lift(e)
			if h := e.m.QueueHalt(); h != nil {
				t.Errorf("still halted: %+v", h)
			}
			e.waitFor("both downloaded", func() bool {
				return e.status(e.eps[0]) == tv.StatusHave && e.status(e.eps[1]) == tv.StatusHave
			})
		})
	}
}

// An ordering must be one the provider lists, its default is stored as no ordering at all, and
// switching to what's in use already is refused. The list is the one stored with the series
// (the test environment's has official and absolute), so no provider is asked.
func TestSwitchOrderingValidates(t *testing.T) {
	e := newEnv(t, 1)
	ctx := context.Background()
	id := e.series()
	ordering := func() string {
		s, err := e.st.Series(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return s.Ordering
	}

	if _, err := e.m.SwitchOrdering(ctx, id, "dvd"); !errors.Is(err, ErrInvalid) || ordering() != "" {
		t.Errorf("an ordering the provider doesn't list = %v, ordering %q; want ErrInvalid and no change", err, ordering())
	}
	if _, err := e.m.SwitchOrdering(ctx, id, "official"); !errors.Is(err, ErrInvalid) {
		t.Errorf("switching to the default while on it = %v, want ErrInvalid", err)
	}
	s, err := e.st.Series(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	s.Subscription.Ordering = "absolute"
	if err := e.st.UpdateSubscription(ctx, id, s.Subscription); err != nil {
		t.Fatal(err)
	}
	// Read at once, since the refresh the switch starts fails (there's no provider "a" to
	// fetch from) and puts absolute back.
	f, err := e.m.SwitchOrdering(ctx, id, "official")
	if err != nil || ordering() != "" {
		t.Errorf("switching back to the default = %v, ordering %q, want it stored as empty", err, ordering())
	}
	if f != nil {
		f.Wait(ctx)
	}
	if _, err := e.m.UpdateSubscription(ctx, id, map[string]string{"ordering": "absolute"}); !errors.Is(err, ErrInvalid) {
		t.Errorf("ordering as a plain setting = %v, want ErrInvalid", err)
	}
}

// A switch whose refresh fails puts the previous ordering back before the switch ends, and
// tells the tab that asked that it failed and nothing changed. The test environment's series
// prefers provider "a", which isn't enabled, so every refresh of it fails.
func TestSwitchOrderingRestoresOnFailure(t *testing.T) {
	e := newEnv(t, 1)
	ctx := context.Background()
	id := e.series()
	ordering := func() string {
		s, err := e.st.Series(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return s.Ordering
	}
	ch := toasts(t, e.m)

	f, err := e.m.SwitchOrdering(events.WithAudience(ctx, "tab-a"), id, "absolute")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Value(ctx); err == nil {
		t.Fatal("the switch succeeded without a provider to refresh from")
	}
	if got := ordering(); got != "" {
		t.Errorf("ordering after a failed switch = %q, want the previous one (empty)", got)
	}
	select {
	case got := <-ch:
		if got.Audience != "tab-a" || got.Type != events.ToastError || !strings.HasPrefix(got.Description, "The ordering is unchanged.") {
			t.Errorf("toast = %+v, want an error for tab-a saying the ordering is unchanged", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no toast for the failed switch")
	}
	quiet(t, ch, "one toast for one switch")
}

// Try another works while another process is downloading the episode: the choice is made at
// once, and the download it displaces is left for its own process to stop (at its next
// heartbeat, when it sees another candidate chosen), since only that process may release it.
func TestSkipWhileDownloadingElsewhere(t *testing.T) {
	e := newEnv(t, 1)
	ctx := context.Background()
	hd := fixture(t, "hd-eng-fre.mkv")
	e.offer("a", hd, e.eps[0])
	e.offerMore("b", 1, hd, e.eps[0])
	if _, err := e.st.ClaimCandidate(ctx, e.eps[0], store.ClaimOptions{Owner: "other-process", Dir: t.TempDir(),
		MaxAttempts: 3}); err != nil {
		t.Fatal(err)
	}
	chosen, err := e.m.SkipCandidate(ctx, e.eps[0])
	if err != nil || chosen.DedupKey != "b" || !e.candidateByKey(e.eps[0], "b").Pinned {
		t.Fatalf("SkipCandidate = %+v, %v, want b chosen", chosen, err)
	}
	if a := e.candidateByKey(e.eps[0], "a"); a.Disposition != tv.DispositionActive {
		t.Errorf("the other process's download is %s, want it left active for that process to stop", a.Disposition)
	}
}

// A version the series refuses is never taken by itself but can be chosen, where a
// disqualified one can't be chosen at all.
func TestChooseRefusedNotDisqualified(t *testing.T) {
	e := newEnv(t, 1)
	ctx := context.Background()
	hd := fixture(t, "hd-eng-fre.mkv")
	e.mu.Lock()
	e.files["/refused"], e.files["/broken"] = hd, hd
	e.mu.Unlock()
	cand := func(key string) tv.Candidate {
		return tv.Candidate{Filename: key + ".mkv", DedupKey: key, Size: int64(len(hd)), Score: 10,
			Retriever: retrieve.HTTPName, Payload: []byte(`{"url":"` + e.url + `/` + key + `"}`)}
	}
	refused, broken := cand("refused"), cand("broken")
	refused.Refused = "2160p isn't among this series' resolutions"
	broken.Disqualified = true
	if _, err := e.st.ReplaceCandidates(ctx, []store.CandidateSet{{EpisodeID: e.eps[0], Searcher: "easynews",
		Candidates: []tv.Candidate{refused, broken}}}); err != nil {
		t.Fatal(err)
	}
	if en := e.entry(e.eps[0]); en.CandidateID != 0 {
		t.Errorf("queued %+v before anything was chosen, want nothing", en)
	}
	if _, err := e.m.ChooseCandidate(ctx, e.candidateByKey(e.eps[0], "broken").ID); !errors.Is(err, ErrInvalid) {
		t.Errorf("choosing a disqualified version = %v, want ErrInvalid", err)
	}
	r := e.candidateByKey(e.eps[0], "refused")
	if _, err := e.m.ChooseCandidate(ctx, r.ID); err != nil {
		t.Fatalf("choosing a refused version: %v", err)
	}
	if en := e.entry(e.eps[0]); en.CandidateID != r.ID {
		t.Errorf("queued %+v, want the chosen refused version", en)
	}
}

// Stored scores packed in an older layout are ranked again from what's stored, once: the
// series' settings as they are now decide what's refused, and the layout is recorded so the
// next start leaves them alone.
func TestRerankStored(t *testing.T) {
	e := newEnv(t, 1)
	ctx := context.Background()
	old := []byte(`{"strict":true,"single_episode":true,"filename_match":true,"resolution":3}`)
	var cands []tv.Candidate
	for _, name := range []string{"Some.Show.S01E01.1080p.mkv", "Some.Show.S01E01.2160p.HDR.mkv", "Some.Show.S01E01.720p.rar"} {
		cands = append(cands, tv.Candidate{Filename: name, DedupKey: name, Size: 2 << 30, Score: 1, ScoreDetail: old,
			Retriever: retrieve.HTTPName, Payload: []byte(`{}`)})
	}
	if _, err := e.st.ReplaceCandidates(ctx, []store.CandidateSet{{EpisodeID: e.eps[0], Searcher: "easynews",
		Candidates: cands}}); err != nil {
		t.Fatal(err)
	}
	if err := e.m.RerankStored(ctx); err != nil {
		t.Fatal(err)
	}
	got := map[string]*tv.Candidate{}
	for _, name := range []string{"Some.Show.S01E01.1080p.mkv", "Some.Show.S01E01.2160p.HDR.mkv", "Some.Show.S01E01.720p.rar"} {
		got[name] = e.candidateByKey(e.eps[0], name)
	}
	hd, uhd, rar := got["Some.Show.S01E01.1080p.mkv"], got["Some.Show.S01E01.2160p.HDR.mkv"], got["Some.Show.S01E01.720p.rar"]
	if hd.Refused != "" || hd.Disqualified || hd.Score <= uhd.Score {
		t.Errorf("1080p under HD: score %#x, refused %q, disqualified %t; want it first and taken", hd.Score, hd.Refused, hd.Disqualified)
	}
	if uhd.Refused == "" || uhd.Disqualified {
		t.Errorf("2160p under HD: refused %q, disqualified %t; want refused", uhd.Refused, uhd.Disqualified)
	}
	if !rar.Disqualified || rar.Refused != "" {
		t.Errorf("rar: disqualified %t, refused %q; want disqualified only", rar.Disqualified, rar.Refused)
	}
	var s search.Score
	if err := json.Unmarshal(uhd.ScoreDetail, &s); err != nil || s.Layout != search.ScoreLayout || s.DynamicRangeText() != "HDR10" {
		t.Errorf("stored detail %s, %v", uhd.ScoreDetail, err)
	}

	// Once the layout is recorded, a second start changes nothing.
	if err := e.st.RescoreCandidates(ctx, []store.CandidateScore{{ID: hd.ID, Score: 7, Detail: hd.ScoreDetail}}); err != nil {
		t.Fatal(err)
	}
	if err := e.m.RerankStored(ctx); err != nil {
		t.Fatal(err)
	}
	if c := e.candidateByKey(e.eps[0], hd.DedupKey); c.Score != 7 {
		t.Errorf("re-ranked again: score %#x", c.Score)
	}
}

// Changing what a series accepts ranks its stored versions again at once, for every episode,
// wanted or not, since the check the change asks for only searches wanted ones.
func TestSettingsChangeReranks(t *testing.T) {
	e := newEnv(t, 1)
	ctx := context.Background()
	var cands []tv.Candidate
	for _, name := range []string{"Some.Show.S01E01.1080p.mkv", "Some.Show.S01E01.1080p.HDR.mkv"} {
		cands = append(cands, tv.Candidate{Filename: name, DedupKey: name, Size: 2 << 30, Retriever: retrieve.HTTPName,
			Payload: []byte(`{}`)})
	}
	if _, err := e.st.ReplaceCandidates(ctx, []store.CandidateSet{{EpisodeID: e.eps[0], Searcher: "easynews",
		Candidates: cands}}); err != nil {
		t.Fatal(err)
	}
	if err := e.m.SetEpisodeStatus(ctx, e.eps[:1], tv.StatusIgnore); err != nil {
		t.Fatal(err)
	}
	if _, err := e.m.UpdateSubscriptionDeferred(ctx, e.series(), map[string]string{"dynamic_range": "HDR"}); err != nil {
		t.Fatal(err)
	}
	sdr, hdr := e.candidateByKey(e.eps[0], cands[0].DedupKey), e.candidateByKey(e.eps[0], cands[1].DedupKey)
	if sdr.Refused == "" || hdr.Refused != "" {
		t.Errorf("after dropping SDR: SDR refused %q, HDR refused %q; want only SDR refused", sdr.Refused, hdr.Refused)
	}
	if _, err := e.m.UpdateSubscription(ctx, e.series(), map[string]string{"dynamic_range": "SDR,HDR"}); err != nil {
		t.Fatal(err)
	}
	sdr, hdr = e.candidateByKey(e.eps[0], cands[0].DedupKey), e.candidateByKey(e.eps[0], cands[1].DedupKey)
	if sdr.Refused != "" || hdr.Refused != "" || sdr.Score <= hdr.Score {
		t.Errorf("SDR first: scores %#x, %#x, refused %q, %q; want SDR ahead and neither refused",
			sdr.Score, hdr.Score, sdr.Refused, hdr.Refused)
	}
}

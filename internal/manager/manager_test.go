package manager

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"go.urandom.ca/stagehand/internal/app"
	"go.urandom.ca/stagehand/internal/config"
	"go.urandom.ca/stagehand/internal/retrieve"
	"go.urandom.ca/stagehand/internal/store"
	"go.urandom.ca/stagehand/internal/tv"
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
	hits    map[string]int
	// together, when set, holds each request until requests for this many different files
	// have arrived, and fails them if that doesn't happen soon. It shows downloads running
	// side by side. Files, not requests, since a retry of a failed request mustn't count.
	together int
	arrived  map[string]bool
	full     chan struct{}
}

func newEnv(t *testing.T, episodes int, settings ...string) *env {
	t.Helper()
	e := &env{t: t, tvdir: t.TempDir(), files: map[string][]byte{}, broken: map[string]bool{},
		refused: map[string]bool{}, hits: map[string]int{}}
	ctx := context.Background()

	loader := config.New()
	overrides := append([]string{
		"database.sqlite.path=" + filepath.Join(t.TempDir(), "db.sqlite"),
		"misc.tvdir=" + e.tvdir,
		"misc.logdir=",
		"searchers.enabled=",
	}, settings...)
	if _, err := loader.Load(nil, overrides); err != nil {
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
		Info: tv.SeriesInfo{Name: "Some Show"}}}}
	for i := 1; i <= episodes; i++ {
		r.Episodes.Groups = append(r.Episodes.Groups, tv.EpisodeGroup{Status: tv.StatusNeed,
			Members: []tv.ProviderEpisode{{Provider: "a", ProviderID: strconv.Itoa(i), Season: 1, Episode: i,
				Name: "Part " + strconv.Itoa(i), Airdate: "2020-01-0" + strconv.Itoa(i)}}})
	}
	sub := tv.Subscription{Preferred: "a", Quality: tv.QualityHD, Path: "Some_Show", Identifier: tv.IdentifierEpcode}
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

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		e.mu.Lock()
		body, ok := e.files[r.URL.Path]
		broken, refused := e.broken[r.URL.Path], e.refused[r.URL.Path]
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
	return e
}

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

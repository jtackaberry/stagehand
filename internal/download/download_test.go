package download

import (
	"context"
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
	"time"

	"go.urandom.ca/stagehand/internal/config"
	"go.urandom.ca/stagehand/internal/media/probes"
	"go.urandom.ca/stagehand/internal/retrieve"
	"go.urandom.ca/stagehand/internal/store"
	"go.urandom.ca/stagehand/internal/store/sqlite"
	"go.urandom.ca/stagehand/internal/task"
	"go.urandom.ca/stagehand/internal/tv"
)

// fixture reads a media test file: hd is 1080p with English and French audio, sd is 480p.
func fixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "media", "mkv", "testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

type env struct {
	t      *testing.T
	st     store.Store
	d      *Downloader
	tvdir  string
	series int64
	eps    []int64
	files  map[string][]byte
	mu     sync.Mutex
	ranges map[string][]string
	url    string
	// stall makes the server send the first part of a file, then nothing.
	stall map[string]bool
	// slow delays every response, so a download lasts long enough for heartbeats.
	slow bool
}

func newEnv(t *testing.T, episodes int) *env {
	t.Helper()
	return newEnvAt(t, episodes, "Some_Show")
}

// newEnvAt is newEnv with the series at path, relative to the TV directory or absolute.
func newEnvAt(t *testing.T, episodes int, path string) *env {
	t.Helper()
	e := &env{t: t, tvdir: t.TempDir(), files: map[string][]byte{}, ranges: map[string][]string{}, stall: map[string]bool{}}
	st, err := sqlite.Open(sqlite.Options{Path: filepath.Join(t.TempDir(), "db.sqlite"),
		OpenOptions: store.OpenOptions{Migrate: true}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	e.st = st

	r := tv.SeriesRefresh{Preferred: "a", Sources: []tv.SeriesSource{{Provider: "a", ID: "1",
		Info: tv.SeriesInfo{Name: "Some Show"}}}}
	for i := 1; i <= episodes; i++ {
		r.Episodes.Groups = append(r.Episodes.Groups, tv.EpisodeGroup{Status: tv.StatusNeed,
			Members: []tv.ProviderEpisode{{Provider: "a", ProviderID: strconv.Itoa(i), Season: 1, Episode: i,
				Name: "Part " + strconv.Itoa(i), Airdate: "2020-01-0" + strconv.Itoa(i)}}})
	}
	sub := tv.Subscription{Preferred: "a", Resolutions: tv.Resolutions{tv.ResolutionHD}, DynamicRange: tv.AllDynamicRanges, Path: path, Identifier: tv.IdentifierEpcode}
	if e.series, err = st.AddSeries(context.Background(), sub, r); err != nil {
		t.Fatal(err)
	}
	eps, err := st.ListEpisodes(context.Background(), store.EpisodeFilter{SeriesID: &e.series})
	if err != nil {
		t.Fatal(err)
	}
	for _, ep := range eps {
		e.eps = append(e.eps, ep.ID)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		e.mu.Lock()
		body, ok := e.files[r.URL.Path]
		stall, slow := e.stall[r.URL.Path], e.slow
		e.ranges[r.URL.Path] = append(e.ranges[r.URL.Path], r.Header.Get("Range"))
		e.mu.Unlock()
		if !ok {
			http.NotFound(w, r)
			return
		}
		if slow {
			time.Sleep(50 * time.Millisecond)
		}
		if stall {
			w.Header().Set("Content-Length", strconv.Itoa(len(body)))
			w.Write(body[:len(body)/2])
			w.(http.Flusher).Flush()
			<-r.Context().Done()
			return
		}
		http.ServeContent(w, r, "", time.Time{}, strings.NewReader(string(body)))
	}))
	t.Cleanup(srv.Close)
	e.url = srv.URL

	cfg := config.Root{}
	cfg.Misc.TVDir, cfg.Misc.Audio, cfg.Misc.Language = e.tvdir, []string{"original"}, "en"
	cfg.Retrievers.MaxAttempts, cfg.Retrievers.Parallel = 3, 1
	cfg.Naming = config.Naming{Rename: true, Separator: "_", SeasonDirFormat: "s{{.Season}}",
		CodeStyle:     `s{{printf "%02d" .Season}}e{{printf "%02d" .Episode}}{{if .EndEpisode}}-e{{printf "%02d" .EndEpisode}}{{end}}`,
		DateStyle:     "2006.01.02",
		EpisodeFormat: "{{.SafeShow}}-{{.Code}}.{{.SafeTitle}}"}
	e.d = New(Options{Store: st, Retrievers: []retrieve.Retriever{retrieve.NewHTTP(srv.Client(), nil)},
		Probes: probes.All(), Config: func(context.Context) config.Root { return cfg }, Owner: "me"})
	return e
}

// offer serves body as key and records it as a candidate for the given episodes. The release
// is named key.bin unless key has an extension of its own, so a test shows the file's real
// extension comes from probing it.
func (e *env) offer(key string, score int64, body []byte, episodes ...int64) {
	e.t.Helper()
	filename := key
	if filepath.Ext(key) == "" {
		filename += ".bin"
	}
	e.files["/"+key] = body
	var sets []store.CandidateSet
	for _, ep := range episodes {
		sets = append(sets, store.CandidateSet{EpisodeID: ep, Searcher: "easynews", Candidates: []tv.Candidate{{
			Filename: filename, DedupKey: key, Size: int64(len(body)), Score: score, Retriever: retrieve.HTTPName,
			Payload: []byte(`{"url":"` + e.url + `/` + key + `"}`)}}})
	}
	// Each episode's set replaces its earlier one, so merge with what's there.
	for i, set := range sets {
		existing, err := e.st.ListCandidates(context.Background(), set.EpisodeID)
		if err != nil {
			e.t.Fatal(err)
		}
		for _, c := range existing {
			sets[i].Candidates = append(sets[i].Candidates, *c)
		}
	}
	if _, err := e.st.ReplaceCandidates(context.Background(), sets); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) episode(id int64) *tv.Episode {
	e.t.Helper()
	ep, err := e.st.Episode(context.Background(), id)
	if err != nil {
		e.t.Fatal(err)
	}
	return ep
}

func (e *env) candidate(ep int64, key string) *tv.Candidate {
	e.t.Helper()
	cs, err := e.st.ListCandidates(context.Background(), ep)
	if err != nil {
		e.t.Fatal(err)
	}
	for _, c := range cs {
		if c.DedupKey == key {
			return c
		}
	}
	e.t.Fatalf("no candidate %s for episode %d", key, ep)
	return nil
}

// parts lists the temp files left in the season directory.
func (e *env) parts() []string {
	matches, _ := filepath.Glob(filepath.Join(e.tvdir, "Some_Show", "s1", ".stagehand-*"))
	return matches
}

func TestDownloadRejectsThenRetrieves(t *testing.T) {
	e := newEnv(t, 1)
	ep := e.eps[0]
	e.offer("sd", 50, fixture(t, "sd-untagged.mkv"), ep)
	e.offer("hd", 10, fixture(t, "hd-eng-fre.mkv"), ep)

	res, err := e.d.Episode(context.Background(), Request{EpisodeID: ep})
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(e.tvdir, "Some_Show", "s1", "Some_Show-s01e01.Part_1.mkv")
	if res.Path != want {
		t.Errorf("path %s, want %s", res.Path, want)
	}
	if got := []tv.Disposition{res.Attempts[0].Outcome, res.Attempts[1].Outcome}; !slices.Equal(got,
		[]tv.Disposition{tv.DispositionRejected, tv.DispositionRetrieved}) {
		t.Errorf("outcomes %v", got)
	}
	got := e.episode(ep)
	if got.Status != tv.StatusHave || got.Filename != "s1/Some_Show-s01e01.Part_1.mkv" || got.File == nil || got.File.Height != 1080 {
		t.Errorf("episode after download: %s %q %+v", got.Status, got.Filename, got.File)
	}
	if b, _ := os.ReadFile(want); string(b) != string(fixture(t, "hd-eng-fre.mkv")) {
		t.Error("the file in place isn't the download")
	}
	if p := e.parts(); len(p) != 0 {
		t.Errorf("temp files left behind: %v", p)
	}
}

// With verification off the same wrong file is downloaded, which shows the rejection came from
// verification.
func TestNoVerify(t *testing.T) {
	e := newEnv(t, 1)
	e.offer("sd", 50, fixture(t, "sd-untagged.mkv"), e.eps[0])
	res, err := e.d.Episode(context.Background(), Request{EpisodeID: e.eps[0], NoVerify: true})
	if err != nil || !res.Retrieved() {
		t.Fatalf("got %+v, %v", res, err)
	}
}

func TestMultiEpisodeFile(t *testing.T) {
	e := newEnv(t, 2)
	e.offer("double", 10, fixture(t, "hd-eng-fre.mkv"), e.eps...)
	res, err := e.d.Episode(context.Background(), Request{EpisodeID: e.eps[1]})
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range e.eps {
		if ep := e.episode(id); ep.Status != tv.StatusHave || ep.Filename != "s1/Some_Show-s01e01-e02.Part_1--Part_2.mkv" {
			t.Errorf("episode %d: %s %q", id, ep.Status, ep.Filename)
		}
	}
	if n := len(e.ranges["/double"]); n != 1 {
		t.Errorf("downloaded %d times, want once", n)
	}
	if len(res.Episodes) != 2 {
		t.Errorf("result episodes %v", res.Episodes)
	}
}

// A file that isn't ours is never overwritten. When the release's name says where it will go,
// that's known before downloading. Otherwise it's found once the probe settles the extension.
func TestRefusesAFileInTheWay(t *testing.T) {
	for _, key := range []string{"hd.mkv", "hd"} {
		t.Run(key, func(t *testing.T) {
			e := newEnv(t, 1)
			e.offer(key, 10, fixture(t, "hd-eng-fre.mkv"), e.eps[0])
			dest := filepath.Join(e.tvdir, "Some_Show", "s1", "Some_Show-s01e01.Part_1.mkv")
			if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(dest, []byte("mine"), 0o644); err != nil {
				t.Fatal(err)
			}
			if _, err := e.d.Episode(context.Background(), Request{EpisodeID: e.eps[0]}); !errors.Is(err, ErrDestinationExists) {
				t.Fatalf("got %v", err)
			}
			if b, _ := os.ReadFile(dest); string(b) != "mine" {
				t.Error("overwrote the file in the way")
			}
			if ep := e.episode(e.eps[0]); ep.RetrievalError == "" || ep.Status != tv.StatusNeed {
				t.Errorf("episode: %s, error %q", ep.Status, ep.RetrievalError)
			}
			if n := len(e.ranges["/"+key]); key == "hd.mkv" && n != 0 {
				t.Errorf("downloaded %d times before refusing", n)
			}
			// The partial is kept, for when the user has dealt with the file in the way.
			if c := e.candidate(e.eps[0], key); c.Disposition != tv.DispositionFailed {
				t.Errorf("candidate %s", c.Disposition)
			}
		})
	}
}

func TestStrayPartials(t *testing.T) {
	e := newEnv(t, 1)
	dir := filepath.Join(e.tvdir, "Some_Show", "s1")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	stray, foreign := filepath.Join(dir, ".stagehand-999.part"), filepath.Join(dir, ".stagehand-notes.part")
	for _, p := range []string{stray, foreign} {
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	e.offer("hd", 10, fixture(t, "hd-eng-fre.mkv"), e.eps[0])
	if _, err := e.d.Episode(context.Background(), Request{EpisodeID: e.eps[0]}); err != nil {
		t.Fatal(err)
	}
	if exists(stray) {
		t.Error("a partial no candidate holds survived")
	}
	if !exists(foreign) {
		t.Error("deleted a file that isn't one of ours")
	}
}

// A claim abandoned mid-download by another process is resumed from its partial.
func TestResumesAnAbandonedClaim(t *testing.T) {
	e := newEnv(t, 1)
	body := fixture(t, "hd-eng-fre.mkv")
	e.offer("hd", 10, body, e.eps[0])
	ctx := context.Background()
	dir := filepath.Join(e.tvdir, "Some_Show", "s1")
	os.MkdirAll(dir, 0o755)
	claim, err := e.st.ClaimCandidate(ctx, e.eps[0], store.ClaimOptions{Owner: "dead", Dir: dir, MaxAttempts: 3})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(claim.Primary().TempPath, body[:10000], 0o644); err != nil {
		t.Fatal(err)
	}
	if err := e.st.PauseClaims(ctx, "dead"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.d.Episode(ctx, Request{EpisodeID: e.eps[0]}); err != nil {
		t.Fatal(err)
	}
	if got := e.ranges["/hd"]; len(got) != 1 || got[0] != "bytes=10000-" {
		t.Errorf("requests' ranges %q, want one resuming at 10000", got)
	}
	if ep := e.episode(e.eps[0]); ep.Status != tv.StatusHave {
		t.Errorf("status %s", ep.Status)
	}
}

// TestRecovery builds each state an interrupted download can be left in and checks what
// recovery makes of it.
func TestRecovery(t *testing.T) {
	hd, sd := fixture(t, "hd-eng-fre.mkv"), fixture(t, "sd-untagged.mkv")
	for _, tc := range []struct {
		name string
		// temp and dest are the files' contents, nil for absent. setDest records the
		// destination as finalization does just before renaming.
		temp, dest []byte
		setDest    bool
		live       bool
		// What should come of it.
		disposition tv.Disposition
		status      tv.Status
		destAfter   []byte
		errorSet    bool
	}{
		{name: "nothing written", disposition: tv.DispositionPending, status: tv.StatusNeed},
		{name: "partial to resume is left alone", temp: hd[:100], disposition: tv.DispositionActive, status: tv.StatusNeed},
		{name: "a live claim is left alone", live: true, setDest: true, dest: hd, disposition: tv.DispositionActive,
			status: tv.StatusNeed, destAfter: hd},
		{name: "renamed but not recorded", setDest: true, dest: hd, disposition: tv.DispositionRetrieved,
			status: tv.StatusHave, destAfter: hd},
		{name: "renamed but fails verification", setDest: true, dest: sd, disposition: tv.DispositionRejected,
			status: tv.StatusNeed},
		{name: "named but not moved", setDest: true, temp: hd, disposition: tv.DispositionRetrieved,
			status: tv.StatusHave, destAfter: hd},
		{name: "something in the way", setDest: true, temp: hd, dest: []byte("theirs"), disposition: tv.DispositionFailed,
			status: tv.StatusNeed, destAfter: []byte("theirs"), errorSet: true},
		{name: "both gone", setDest: true, disposition: tv.DispositionFailed, status: tv.StatusNeed, errorSet: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t, 1)
			ctx := context.Background()
			e.offer("hd", 10, hd, e.eps[0])
			dir := filepath.Join(e.tvdir, "Some_Show", "s1")
			os.MkdirAll(dir, 0o755)
			claim, err := e.st.ClaimCandidate(ctx, e.eps[0], store.ClaimOptions{Owner: "dead", Dir: dir, MaxAttempts: 3})
			if err != nil {
				t.Fatal(err)
			}
			c := claim.Primary()
			dest := filepath.Join(dir, "Some_Show-s01e01.Part_1.mkv")
			if tc.temp != nil {
				os.WriteFile(c.TempPath, tc.temp, 0o644)
			}
			if tc.dest != nil {
				os.WriteFile(dest, tc.dest, 0o644)
			}
			if tc.setDest {
				if err := e.st.SetDestPath(ctx, c.ID, "dead", dest); err != nil {
					t.Fatal(err)
				}
			}
			if !tc.live {
				if err := e.st.PauseClaims(ctx, "dead"); err != nil {
					t.Fatal(err)
				}
			}

			results, err := e.d.Recover(ctx)
			if err != nil {
				t.Fatal(err)
			}
			// Whatever recovery put in the library is reported as retrieved, since that's what
			// gets it announced.
			retrieved := slices.ContainsFunc(results, (*Result).Retrieved)
			if retrieved != (tc.status == tv.StatusHave) {
				t.Errorf("results %+v report retrieved %v, want %v", results, retrieved, tc.status == tv.StatusHave)
			}
			if got := e.candidate(e.eps[0], "hd"); got.Disposition != tc.disposition {
				t.Errorf("candidate %s, want %s", got.Disposition, tc.disposition)
			}
			ep := e.episode(e.eps[0])
			if ep.Status != tc.status || (ep.RetrievalError != "") != tc.errorSet {
				t.Errorf("episode %s with error %q, want %s and error %v", ep.Status, ep.RetrievalError, tc.status, tc.errorSet)
			}
			b, err := os.ReadFile(dest)
			if tc.destAfter == nil && err == nil {
				t.Errorf("destination exists, want none")
			}
			if tc.destAfter != nil && string(b) != string(tc.destAfter) {
				t.Errorf("destination holds %d bytes, want %d", len(b), len(tc.destAfter))
			}
			if tc.status == tv.StatusHave && exists(c.TempPath) {
				t.Error("temp file left after completing")
			}
		})
	}
}

// A download preempted for another lets go of its claim but keeps its partial and its attempt,
// and the next download of the episode resumes from that partial.
func TestPreemptedResumes(t *testing.T) {
	e := newEnv(t, 1)
	e.offer("hd", 10, fixture(t, "hd-eng-fre.mkv"), e.eps[0])
	e.stall["/hd"] = true
	ctx, cancel := context.WithCancelCause(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := e.d.Episode(ctx, Request{EpisodeID: e.eps[0]})
		done <- err
	}()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if p := e.parts(); len(p) == 1 {
			if fi, err := os.Stat(p[0]); err == nil && fi.Size() > 0 {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("the download never started")
		}
	}
	cancel(ErrPreempted)
	if err := <-done; !errors.Is(err, ErrPreempted) {
		t.Errorf("Episode = %v, want ErrPreempted", err)
	}
	c := e.candidate(e.eps[0], "hd")
	if c.Disposition != tv.DispositionPending || c.Attempts != 0 || len(e.parts()) != 1 || c.TempPath != e.parts()[0] {
		t.Fatalf("after preempting: %s, %d attempts, temp %q, partials %v", c.Disposition, c.Attempts, c.TempPath, e.parts())
	}

	e.mu.Lock()
	e.stall["/hd"] = false
	e.mu.Unlock()
	if res, err := e.d.Episode(context.Background(), Request{EpisodeID: e.eps[0]}); err != nil || !res.Retrieved() {
		t.Fatalf("resuming: %+v, %v", res, err)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if r := e.ranges["/hd"]; len(r) < 2 || r[len(r)-1] == "" {
		t.Errorf("range requests %q, want the second to resume", r)
	}
}

// A user's cancel discards the download and gives the attempt back. The process stopping only
// pauses it, keeping the partial and the claim for the next run.
func TestCancelAndPause(t *testing.T) {
	for _, userCancel := range []bool{true, false} {
		t.Run(map[bool]string{true: "cancel", false: "pause"}[userCancel], func(t *testing.T) {
			e := newEnv(t, 1)
			e.offer("hd", 10, fixture(t, "hd-eng-fre.mkv"), e.eps[0])
			e.stall["/hd"] = true
			// As the manager runs it: a task, cancelled by its handle, or stopped with the
			// registry when the process exits.
			ctx, stopAll := context.WithCancel(context.Background())
			defer stopAll()
			h := task.NewRegistry(ctx).Start(task.KindDownload, "", func(ctx context.Context, _ task.Emitter) error {
				_, err := e.d.Episode(ctx, Request{EpisodeID: e.eps[0]})
				return err
			})
			stop := stopAll
			if userCancel {
				stop = h.Cancel
			}
			// Wait for the partial to have something in it.
			for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
				if p := e.parts(); len(p) == 1 {
					if fi, err := os.Stat(p[0]); err == nil && fi.Size() > 0 {
						break
					}
				}
				if time.Now().After(deadline) {
					t.Fatal("the download never started")
				}
			}
			stop()
			<-h.Finished()
			c := e.candidate(e.eps[0], "hd")
			if userCancel {
				if c.Disposition != tv.DispositionPending || c.Attempts != 0 || len(e.parts()) != 0 {
					t.Errorf("after cancelling: %s, %d attempts, partials %v", c.Disposition, c.Attempts, e.parts())
				}
			} else if c.Disposition != tv.DispositionActive || len(e.parts()) != 1 {
				t.Errorf("after pausing: %s, partials %v", c.Disposition, e.parts())
			}
		})
	}
}

// A file in the way isn't the candidate's fault, so refusing over and over must not use up the
// candidate's attempts, or its partial would eventually be cleaned up as a stray.
func TestRefusalSpendsNoAttempts(t *testing.T) {
	e := newEnv(t, 1)
	e.offer("hd", 10, fixture(t, "hd-eng-fre.mkv"), e.eps[0])
	dest := filepath.Join(e.tvdir, "Some_Show", "s1", "Some_Show-s01e01.Part_1.mkv")
	os.MkdirAll(filepath.Dir(dest), 0o755)
	os.WriteFile(dest, []byte("mine"), 0o644)
	for range 5 {
		if _, err := e.d.Episode(context.Background(), Request{EpisodeID: e.eps[0]}); !errors.Is(err, ErrDestinationExists) {
			t.Fatalf("got %v", err)
		}
	}
	if c := e.candidate(e.eps[0], "hd"); c.Attempts != 0 || c.TempPath == "" || len(e.parts()) != 1 {
		t.Errorf("after five refusals: %d attempts, temp %q, partials %v", c.Attempts, c.TempPath, e.parts())
	}
}

// Recovering a download meant to replace the episode's own file only replaces it with one
// that verifies.
func TestRecoveryKeepsTheOldFileOverABadOne(t *testing.T) {
	e := newEnv(t, 1)
	ctx := context.Background()
	hd := fixture(t, "hd-eng-fre.mkv")
	e.offer("old", 10, hd, e.eps[0])
	res, err := e.d.Episode(ctx, Request{EpisodeID: e.eps[0]})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.st.SetEpisodeStatus(ctx, e.eps[:1], tv.StatusNeed); err != nil {
		t.Fatal(err)
	}
	e.offer("new", 20, fixture(t, "sd-untagged.mkv"), e.eps[0])
	claim, err := e.st.ClaimCandidate(ctx, e.eps[0], store.ClaimOptions{Owner: "dead",
		Dir: filepath.Dir(res.Path), MaxAttempts: 3})
	if err != nil {
		t.Fatal(err)
	}
	os.WriteFile(claim.Primary().TempPath, fixture(t, "sd-untagged.mkv"), 0o644)
	if err := e.st.SetDestPath(ctx, claim.Primary().ID, "dead", res.Path); err != nil {
		t.Fatal(err)
	}
	if err := e.st.PauseClaims(ctx, "dead"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.d.Recover(ctx); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(res.Path); string(b) != string(hd) {
		t.Error("the episode's file was replaced by one that fails verification")
	}
	if c := e.candidate(e.eps[0], "new"); c.Disposition != tv.DispositionRejected {
		t.Errorf("candidate %s", c.Disposition)
	}
}

// An episode with nothing to try is searched for once, and what the search finds is tried.
// One search per download: if everything it finds is rejected, the download says why.
func TestSearchesWhenNothingToTry(t *testing.T) {
	e := newEnv(t, 1)
	searches := 0
	e.d.opts.Search = func(ctx context.Context, episodeID int64, force bool) (bool, error) {
		searches++
		e.offer("sd", 10, fixture(t, "sd-untagged.mkv"), episodeID)
		if searches == 2 {
			e.offer("hd", 5, fixture(t, "hd-eng-fre.mkv"), episodeID)
		}
		return true, nil
	}
	_, err := e.d.Episode(context.Background(), Request{EpisodeID: e.eps[0], Search: true})
	if !errors.Is(err, store.ErrNoCandidate) || !strings.Contains(err.Error(), "1 rejected") || searches != 1 {
		t.Fatalf("first download: %v after %d searches", err, searches)
	}
	if ep := e.episode(e.eps[0]); ep.RetrievalError == "" {
		t.Error("no retrieval error after every candidate was rejected")
	}
	res, err := e.d.Episode(context.Background(), Request{EpisodeID: e.eps[0], Search: true})
	if err != nil || !res.Retrieved() || searches != 2 {
		t.Errorf("second download: %+v, %v after %d searches", res, err, searches)
	}
}

// A series can live outside the TV directory, perhaps on its own mount. The partial still goes
// beside the destination, so moving it into place stays a rename within one directory.
func TestSeriesOutsideTVDir(t *testing.T) {
	elsewhere := filepath.Join(t.TempDir(), "Mounted_Show")
	e := newEnvAt(t, 1, elsewhere)
	e.offer("hd", 10, fixture(t, "hd-eng-fre.mkv"), e.eps[0])
	var temp string
	res, err := e.d.Episode(context.Background(), Request{EpisodeID: e.eps[0],
		Progress: func(c *tv.Candidate, _ retrieve.Progress) { temp = c.TempPath }})
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(elsewhere, "s1", "Some_Show-s01e01.Part_1.mkv"); res.Path != want {
		t.Errorf("path %s, want %s", res.Path, want)
	}
	if filepath.Dir(temp) != filepath.Dir(res.Path) {
		t.Errorf("downloaded to %s, not beside %s", temp, res.Path)
	}
}

// A transport failure is the candidate's to retry: failed, the attempt counted, the partial
// kept for resuming.
func TestNetworkFailure(t *testing.T) {
	e := newEnv(t, 1)
	e.offer("broken", 20, fixture(t, "hd-eng-fre.mkv"), e.eps[0])
	e.d.opts.Retrievers = []retrieve.Retriever{retrieve.NewHTTP(failingClient(), nil)}
	if _, err := e.d.Episode(context.Background(), Request{EpisodeID: e.eps[0]}); err == nil ||
		errors.Is(err, tv.ErrCandidateRejected) || errors.Is(err, tv.ErrRetrieverUnusable) {
		t.Fatalf("got %v, want a plain failure", err)
	}
	c := e.candidate(e.eps[0], "broken")
	if c.Disposition != tv.DispositionFailed || c.Attempts != 1 || c.TempPath == "" {
		t.Errorf("after a network failure: %s, %d attempts, temp %q", c.Disposition, c.Attempts, c.TempPath)
	}
	// Retryable: it's what the next claim takes.
	claim, err := e.st.ClaimCandidate(context.Background(), e.eps[0], store.ClaimOptions{Owner: "x",
		Dir: filepath.Dir(c.TempPath), MaxAttempts: 3})
	if err != nil || claim.Primary().ID != c.ID {
		t.Errorf("next claim: %v, %v", claim, err)
	}
}

// failingClient fails every request the way a dropped network does.
func failingClient() *http.Client {
	return &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, errors.New("connection reset by peer")
	})}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// A search that declines, because the episode was searched recently, isn't asked again in a
// loop, and the download says why it has nothing.
func TestDeclinedSearch(t *testing.T) {
	e := newEnv(t, 1)
	asked := 0
	e.d.opts.Search = func(context.Context, int64, bool) (bool, error) {
		asked++
		return false, nil
	}
	_, err := e.d.Episode(context.Background(), Request{EpisodeID: e.eps[0], Search: true})
	if !errors.Is(err, store.ErrNoCandidate) || !strings.Contains(err.Error(), "searched recently") || asked != 1 {
		t.Errorf("Episode = %v after %d searches, want ErrNoCandidate saying it was searched recently", err, asked)
	}
}

// A download whose episode stops being wanted stops, deleting its partial and refunding the
// attempt. The heartbeat notices on its own, and Recheck makes it notice at once, here with a
// heartbeat an hour away.
func TestUnwantedStopsDownload(t *testing.T) {
	for _, tc := range []struct {
		name      string
		heartbeat time.Duration
		recheck   bool
	}{
		{"heartbeat", 20 * time.Millisecond, false},
		{"recheck", time.Hour, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t, 1)
			e.offer("hd", 10, fixture(t, "hd-eng-fre.mkv"), e.eps[0])
			e.stall["/hd"] = true
			e.d.heartbeat = tc.heartbeat
			// Stopped on the way out whatever happens, or a stalled request would hold the
			// test server open until it timed out.
			ctx, stop := context.WithCancel(context.Background())
			defer stop()
			done := make(chan error, 1)
			go func() {
				_, err := e.d.Episode(ctx, Request{EpisodeID: e.eps[0]})
				done <- err
			}()
			e.waitForData(t)
			if err := e.st.SetEpisodeStatus(context.Background(), e.eps[:1], tv.StatusIgnore); err != nil {
				t.Fatal(err)
			}
			if tc.recheck {
				e.d.Recheck(e.eps[:1])
			}
			select {
			case err := <-done:
				if !errors.Is(err, ErrUnwanted) {
					t.Errorf("Episode = %v, want ErrUnwanted", err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("the download carried on after its episode was ignored")
			}
			if c := e.candidate(e.eps[0], "hd"); c.Disposition != tv.DispositionPending || c.Attempts != 0 ||
				len(e.parts()) != 0 || c.TempPath != "" {
				t.Errorf("after stopping: %s, %d attempts, temp %q, partials %v", c.Disposition, c.Attempts, c.TempPath, e.parts())
			}
		})
	}
}

// A download of an episode that wasn't wanted when it started, asked for by hand, is left to
// finish.
func TestUnwantedFromTheStartFinishes(t *testing.T) {
	e := newEnv(t, 1)
	e.offer("hd", 10, fixture(t, "hd-eng-fre.mkv"), e.eps[0])
	if err := e.st.SetEpisodeStatus(context.Background(), e.eps[:1], tv.StatusIgnore); err != nil {
		t.Fatal(err)
	}
	e.d.heartbeat = time.Millisecond
	e.mu.Lock()
	e.slow = true
	e.mu.Unlock()
	if res, err := e.d.Episode(context.Background(), Request{EpisodeID: e.eps[0]}); err != nil || !res.Retrieved() {
		t.Errorf("Episode = %+v, %v, want it retrieved", res, err)
	}
}

// waitForData waits for the one partial download to have data in it. The partial is created
// before the download is watched for changes, but data arrives only after, so anything a test
// changes from then on is noticed.
func (e *env) waitForData(t *testing.T) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if p := e.parts(); len(p) == 1 {
			if fi, err := os.Stat(p[0]); err == nil && fi.Size() > 0 {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("the download never started")
		}
	}
}

// Choosing another candidate mid-download stops the download and discards its partial, giving
// back the attempt, and the next download takes the chosen one.
func TestChoosingAnotherStopsDownload(t *testing.T) {
	e := newEnv(t, 1)
	e.offer("hd", 10, fixture(t, "hd-eng-fre.mkv"), e.eps[0])
	e.offer("other", 5, fixture(t, "hd-eng-fre.mkv"), e.eps[0])
	e.stall["/hd"] = true
	e.d.heartbeat = time.Hour
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	done := make(chan error, 1)
	go func() {
		_, err := e.d.Episode(ctx, Request{EpisodeID: e.eps[0]})
		done <- err
	}()
	e.waitForData(t)
	if _, err := e.st.ChooseCandidate(context.Background(), e.candidate(e.eps[0], "other").ID); err != nil {
		t.Fatal(err)
	}
	e.d.Recheck(e.eps[:1])
	select {
	case err := <-done:
		if !errors.Is(err, ErrSuperseded) {
			t.Errorf("Episode = %v, want ErrSuperseded", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the download carried on after another candidate was chosen")
	}
	if c := e.candidate(e.eps[0], "hd"); c.Disposition != tv.DispositionPending || c.Attempts != 0 || len(e.parts()) != 0 {
		t.Errorf("after superseding: %s, %d attempts, partials %v", c.Disposition, c.Attempts, e.parts())
	}
	res, err := e.d.Episode(context.Background(), Request{EpisodeID: e.eps[0]})
	if err != nil || !res.Retrieved() || res.Attempts[0].CandidateID != e.candidate(e.eps[0], "other").ID {
		t.Errorf("next download %+v, %v, want the chosen candidate retrieved", res, err)
	}
}

// A chosen replacement for an episode already had that fails verification leaves the episode
// alone, rather than downloading the next best in its place.
func TestRejectedReplacementStops(t *testing.T) {
	e := newEnv(t, 1)
	e.offer("hd", 10, fixture(t, "hd-eng-fre.mkv"), e.eps[0])
	res, err := e.d.Episode(context.Background(), Request{EpisodeID: e.eps[0]})
	if err != nil || !res.Retrieved() {
		t.Fatalf("first download: %+v, %v", res, err)
	}
	e.offer("silent", 5, fixture(t, "no-audio.mkv"), e.eps[0])
	e.offer("hd2", 1, fixture(t, "hd-eng-fre.mkv"), e.eps[0])
	if _, err := e.st.ChooseCandidate(context.Background(), e.candidate(e.eps[0], "silent").ID); err != nil {
		t.Fatal(err)
	}
	res, err = e.d.Episode(context.Background(), Request{EpisodeID: e.eps[0]})
	if !errors.Is(err, tv.ErrCandidateRejected) || len(res.Attempts) != 1 {
		t.Errorf("replacement = %+v, %v, want only the chosen one tried, and rejected", res, err)
	}
	if e.episode(e.eps[0]).Status != tv.StatusHave {
		t.Error("the episode lost its file")
	}
}

// A version the user chose isn't rejected for its resolution after downloading: choosing it
// overrules the series' resolutions, perhaps knowingly. The series here accepts only HD.
func TestChosenSkipsResolutionGate(t *testing.T) {
	e := newEnv(t, 1)
	e.offer("sd", 5, fixture(t, "sd-untagged.mkv"), e.eps[0])
	if res, _ := e.d.Episode(context.Background(), Request{EpisodeID: e.eps[0]}); len(res.Attempts) != 1 ||
		res.Attempts[0].Outcome != "rejected" {
		t.Fatalf("unchosen SD under HD = %+v, want it rejected", res)
	}
	if _, err := e.st.ChooseCandidate(context.Background(), e.candidate(e.eps[0], "sd").ID); err != nil {
		t.Fatal(err)
	}
	if res, err := e.d.Episode(context.Background(), Request{EpisodeID: e.eps[0]}); err != nil || !res.Retrieved() {
		t.Errorf("chosen SD under HD = %+v, %v, want it retrieved", res, err)
	}
}

// A possible match downloads only while it's pinned: not at all before, and a download of it
// stops when the pin is withdrawn, as if another candidate had been chosen.
func TestPossibleMatchOnlyWhilePinned(t *testing.T) {
	e := newEnv(t, 1)
	e.offer("loose", 10, fixture(t, "hd-eng-fre.mkv"), e.eps[0])
	cands, err := e.st.ListCandidates(context.Background(), e.eps[0])
	if err != nil {
		t.Fatal(err)
	}
	c := *cands[0]
	c.Possible = true
	if _, err := e.st.ReplaceCandidates(context.Background(), []store.CandidateSet{
		{EpisodeID: e.eps[0], Searcher: "easynews", Candidates: []tv.Candidate{c}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.d.Episode(context.Background(), Request{EpisodeID: e.eps[0]}); !errors.Is(err, store.ErrNoCandidate) {
		t.Fatalf("Episode with only a possible match = %v, want ErrNoCandidate", err)
	}

	id := e.candidate(e.eps[0], "loose").ID
	if err := e.st.PinCandidate(context.Background(), id, true); err != nil {
		t.Fatal(err)
	}
	e.stall["/loose"] = true
	e.d.heartbeat = time.Hour
	done := make(chan error, 1)
	go func() {
		_, err := e.d.Episode(context.Background(), Request{EpisodeID: e.eps[0]})
		done <- err
	}()
	e.waitForData(t)
	if err := e.st.PinCandidate(context.Background(), id, false); err != nil {
		t.Fatal(err)
	}
	e.d.Recheck(e.eps[:1])
	select {
	case err := <-done:
		if !errors.Is(err, ErrSuperseded) {
			t.Errorf("Episode = %v, want ErrSuperseded", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the download of a possible match carried on after its pin was withdrawn")
	}
}

// A chosen version may be one the series refuses, so verifying it skips both of the gates
// that refuse: resolution and dynamic range.
func TestChosenCriteria(t *testing.T) {
	j := &job{series: &tv.Series{Subscription: tv.Subscription{
		Resolutions: tv.Resolutions{tv.ResolutionHD}, DynamicRange: tv.DynamicRanges{tv.DynamicRangeSDR}}}}
	c := j.criteria(&tv.Candidate{})
	if c.Resolutions.String() != "HD" || c.DynamicRange.String() != "SDR" {
		t.Errorf("automatic: %+v, want the series' lists", c)
	}
	if c := j.criteria(&tv.Candidate{Pinned: true}); c.Resolutions != nil || c.DynamicRange != nil {
		t.Errorf("chosen: %+v, want both gates skipped", c)
	}
}

// flakyStore fails the next failures calls to ListCandidates, as a database having a moment.
type flakyStore struct {
	store.Store
	mu       sync.Mutex
	failures int
}

func (s *flakyStore) ListCandidates(ctx context.Context, episodeID int64) ([]*tv.Candidate, error) {
	s.mu.Lock()
	fail := s.failures > 0
	if fail {
		s.failures--
	}
	s.mu.Unlock()
	if fail {
		return nil, errors.New("flaky: database is locked")
	}
	return s.Store.ListCandidates(ctx, episodeID)
}

// A download whose first look at whether it's wanted fails is still watched. The look is tried
// again on the next beat, so ignoring the episode afterwards still stops it.
func TestWatchesAfterFailedFirstLook(t *testing.T) {
	e := newEnv(t, 1)
	e.offer("hd", 10, fixture(t, "hd-eng-fre.mkv"), e.eps[0])
	ctx := context.Background()
	claim, err := e.st.ClaimCandidate(ctx, e.eps[0], store.ClaimOptions{Owner: "me", Dir: e.tvdir, MaxAttempts: 3})
	if err != nil {
		t.Fatal(err)
	}
	flaky := &flakyStore{Store: e.st, failures: 1}
	e.d.opts.Store = flaky
	e.d.heartbeat = 10 * time.Millisecond

	dctx, stop := e.d.keepAlive(ctx, claim, false)
	defer stop()
	// A few beats, for the look to be tried again and succeed. Until it has, there's no
	// telling a change from how things were at the start.
	time.Sleep(100 * time.Millisecond)
	if err := e.st.SetEpisodeStatus(ctx, e.eps[:1], tv.StatusIgnore); err != nil {
		t.Fatal(err)
	}
	select {
	case <-dctx.Done():
		if cause := context.Cause(dctx); !errors.Is(cause, ErrUnwanted) {
			t.Errorf("stopped because %v, want ErrUnwanted", cause)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the download carried on after its episode was ignored")
	}
}

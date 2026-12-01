package store_test

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"go.urandom.ca/stagehand/internal/store"
	"go.urandom.ca/stagehand/internal/store/sqlite"
	"go.urandom.ca/stagehand/internal/tv"
)

// candidateEpisodes adds a series with n wanted episodes and returns their ids.
func candidateEpisodes(t *testing.T, st store.Store, n int) []int64 {
	t.Helper()
	ctx := context.Background()
	var specs []epSpec
	for i := 1; i <= n; i++ {
		specs = append(specs, epSpec{fmt.Sprint(i), 1, i, tv.StatusNeed})
	}
	id, err := st.AddSeries(ctx, subscription(), refresh("Some Show", specs...))
	if err != nil {
		t.Fatalf("AddSeries: %v", err)
	}
	eps, err := st.ListEpisodes(ctx, store.EpisodeFilter{SeriesID: &id})
	if err != nil {
		t.Fatalf("ListEpisodes: %v", err)
	}
	var ids []int64
	for _, e := range eps {
		ids = append(ids, e.ID)
	}
	return ids
}

// owner is the lease holder for tests that don't care which process they are.
const owner = "test-owner"

func claimOpts(maxAttempts int) store.ClaimOptions {
	return store.ClaimOptions{Owner: owner, Dir: "/tv/Some_Show/s1", MaxAttempts: maxAttempts}
}

func cand(key string, score int64) tv.Candidate {
	return tv.Candidate{
		Filename: key + ".mkv", DedupKey: key, Size: 1 << 30, Score: score, Retriever: "http",
		Payload: []byte(`{"url":"https://example.com/` + key + `"}`), PostedAt: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC),
	}
}

// summary renders an episode's candidates as "key:disposition" with markers for unavailable
// and pinned, in selection order.
func summary(t *testing.T, st store.Store, episodeID int64) []string {
	t.Helper()
	cs, err := st.ListCandidates(context.Background(), episodeID)
	if err != nil {
		t.Fatalf("ListCandidates: %v", err)
	}
	var out []string
	for _, c := range cs {
		s := c.DedupKey + ":" + string(c.Disposition)
		if !c.Available {
			s += ":gone"
		}
		if c.Pinned {
			s += ":pinned"
		}
		out = append(out, s)
	}
	return out
}

func byKey(t *testing.T, st store.Store, episodeID int64, key string) *tv.Candidate {
	t.Helper()
	cs, _ := st.ListCandidates(context.Background(), episodeID)
	for _, c := range cs {
		if c.DedupKey == key {
			return c
		}
	}
	t.Fatalf("no candidate %s", key)
	return nil
}

func testCandidateRefresh(t *testing.T, name string, new backendFunc) {
	st := open(t, name, new)
	ctx := context.Background()
	ep := candidateEpisodes(t, st, 1)[0]
	save := func(cands ...tv.Candidate) store.CandidateStats {
		t.Helper()
		stats, err := st.ReplaceCandidates(ctx, []store.CandidateSet{{EpisodeID: ep, Searcher: "easynews", Candidates: cands}})
		if err != nil {
			t.Fatalf("ReplaceCandidates: %v", err)
		}
		return stats
	}

	if got := save(cand("a", 30), cand("b", 20), cand("c", 10), cand("d", 5)); got != (store.CandidateStats{Inserted: 4}) {
		t.Errorf("first save: %+v", got)
	}
	c := byKey(t, st, ep, "a")
	if c.Searcher != "easynews" || c.Filename != "a.mkv" || !c.Available || c.Disposition != tv.DispositionPending ||
		string(c.Payload) != `{"url":"https://example.com/a"}` || c.PostedAt.IsZero() || c.FirstSeen.IsZero() {
		t.Errorf("stored candidate: %+v", c)
	}

	// b failed, c was excluded, d is pinned. Then a search returns only a, with a new score.
	b, cc, d := byKey(t, st, ep, "b"), byKey(t, st, ep, "c"), byKey(t, st, ep, "d")
	if err := st.SetCandidateDisposition(ctx, b.ID, tv.DispositionFailed, "timed out"); err != nil {
		t.Fatal(err)
	}
	if err := st.SetCandidateDisposition(ctx, cc.ID, tv.DispositionExcluded, "excluded by user"); err != nil {
		t.Fatal(err)
	}
	if err := st.PinCandidate(ctx, d.ID, true); err != nil {
		t.Fatal(err)
	}
	if got := save(cand("a", 40), cand("e", 1)); got != (store.CandidateStats{Inserted: 1, Updated: 1, Unavailable: 3}) {
		t.Errorf("second save: %+v", got)
	}
	// Nothing was deleted: b and c have history and d is pinned.
	if got, want := summary(t, st, ep), []string{"d:pending:gone:pinned", "a:pending", "b:failed:gone", "c:excluded:gone", "e:pending"}; !slices.Equal(got, want) {
		t.Errorf("after second save: %v, want %v", got, want)
	}
	if a := byKey(t, st, ep, "a"); a.Score != 40 {
		t.Errorf("score not refreshed: %d", a.Score)
	}

	// Unpinned and still pending, d goes when it's missing again. e goes too. b comes back,
	// available again, but still failed with its reason.
	if err := st.PinCandidate(ctx, d.ID, false); err != nil {
		t.Fatal(err)
	}
	if got := save(cand("a", 40), cand("b", 20)); got != (store.CandidateStats{Updated: 2, Deleted: 2}) {
		t.Errorf("third save: %+v", got)
	}
	if got, want := summary(t, st, ep), []string{"a:pending", "b:failed", "c:excluded:gone"}; !slices.Equal(got, want) {
		t.Errorf("after third save: %v, want %v", got, want)
	}
	if b := byKey(t, st, ep, "b"); b.Reason != "timed out" {
		t.Errorf("reason lost: %q", b.Reason)
	}

	// Another searcher's candidates aren't touched by this one's results.
	if _, err := st.ReplaceCandidates(ctx, []store.CandidateSet{{EpisodeID: ep, Searcher: "other"}}); err != nil {
		t.Fatal(err)
	}
	if got := summary(t, st, ep); len(got) != 3 {
		t.Errorf("an empty set from another searcher changed things: %v", got)
	}
}

func testCandidateSelection(t *testing.T, name string, new backendFunc) {
	st := open(t, name, new)
	ctx := context.Background()
	ep := candidateEpisodes(t, st, 1)[0]
	disq := cand("disq", 99)
	disq.Disqualified = true
	if _, err := st.ReplaceCandidates(ctx, []store.CandidateSet{{EpisodeID: ep, Searcher: "easynews",
		Candidates: []tv.Candidate{disq, cand("best", 30), cand("next", 20), cand("last", 10)}}}); err != nil {
		t.Fatal(err)
	}
	claim := func() string {
		t.Helper()
		cl, err := st.ClaimCandidate(ctx, ep, claimOpts(2))
		if errors.Is(err, store.ErrNoCandidate) {
			return "none"
		}
		if err != nil {
			t.Fatalf("ClaimCandidate: %v", err)
		}
		c := cl.Primary()
		if c.Disposition != tv.DispositionActive {
			t.Fatalf("claimed %s is %s", c.DedupKey, c.Disposition)
		}
		return c.DedupKey
	}
	release := func(key string, d tv.Disposition) {
		t.Helper()
		if err := st.ReleaseCandidate(ctx, byKey(t, st, ep, key).ID, owner, store.Release{Disposition: d}); err != nil {
			t.Fatal(err)
		}
	}

	if err := st.SetCandidateDisposition(ctx, byKey(t, st, ep, "next").ID, tv.DispositionActive, ""); err == nil {
		t.Fatal("made a candidate active without claiming it")
	}
	// The disqualified one never comes up, however it scores.
	if got := claim(); got != "best" {
		t.Fatalf("first claim %s, want best", got)
	}
	// One active at a time, and a retrieval's candidate can't be moved out from under it.
	if got := claim(); got != "none" {
		t.Fatalf("second claim while active got %s", got)
	}
	if err := st.SetCandidateDisposition(ctx, byKey(t, st, ep, "best").ID, tv.DispositionExcluded, ""); !errors.Is(err, store.ErrCandidateActive) {
		t.Fatalf("excluding the active candidate: %v", err)
	}

	// A transport failure is retried until max attempts, here 2.
	release("best", tv.DispositionFailed)
	if got := claim(); got != "best" {
		t.Fatalf("retry claimed %s, want best", got)
	}
	release("best", tv.DispositionFailed)
	if got := claim(); got != "next" {
		t.Fatalf("after two attempts claimed %s, want next", got)
	}
	// Excluding moves on.
	release("next", tv.DispositionExcluded)
	if got := claim(); got != "last" {
		t.Fatalf("after excluding next claimed %s, want last", got)
	}
	release("last", tv.DispositionPending)
	// Pinning beats score.
	if err := st.PinCandidate(ctx, byKey(t, st, ep, "disq").ID, true); err != nil {
		t.Fatal(err)
	}
	if err := st.PinCandidate(ctx, byKey(t, st, ep, "last").ID, true); err != nil {
		t.Fatal(err)
	}
	if got := summary(t, st, ep); got[0] != "last:pending:pinned" || slices.Contains(got, "disq:pending:pinned") {
		t.Fatalf("pinning should replace the earlier pin: %v", got)
	}
	if got := claim(); got != "last" {
		t.Fatalf("claimed %s, want the pinned one", got)
	}
	// A failed candidate that vanished from the latest search isn't selected.
	release("last", tv.DispositionFailed)
	if _, err := st.ReplaceCandidates(ctx, []store.CandidateSet{{EpisodeID: ep, Searcher: "easynews",
		Candidates: []tv.Candidate{disq}}}); err != nil {
		t.Fatal(err)
	}
	if got := claim(); got != "none" {
		t.Fatalf("claimed %s from an unavailable candidate", got)
	}

	if err := st.SetCandidateDisposition(ctx, 999999, tv.DispositionExcluded, ""); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("missing candidate: %v", err)
	}
	if err := st.ReleaseCandidate(ctx, byKey(t, st, ep, "last").ID, owner, store.Release{Disposition: tv.DispositionRetrieved}); !errors.Is(err, store.ErrLeaseLost) {
		t.Error("released a candidate that wasn't active")
	}
}

// testClaimConcurrency races real goroutines at one episode's candidates. However the claims
// interleave, exactly one may win.
func testClaimConcurrency(t *testing.T, name string, new backendFunc) {
	st := open(t, name, new)
	ep := candidateEpisodes(t, st, 1)[0]
	if _, err := st.ReplaceCandidates(context.Background(), []store.CandidateSet{{EpisodeID: ep, Searcher: "easynews",
		Candidates: []tv.Candidate{cand("a", 3), cand("b", 2), cand("c", 1)}}}); err != nil {
		t.Fatal(err)
	}
	raceClaims(t, []store.Store{st}, ep)
}

// TestClaimAcrossProcesses is the same race between two stores on one SQLite file, which is
// what the daemon and a CLI command are. Each store has its own writer, so only the database's
// own locking keeps them apart.
func TestClaimAcrossProcesses(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tv.db")
	var stores []store.Store
	for range 2 {
		st, err := sqlite.Open(sqlite.Options{Path: path, OpenOptions: store.OpenOptions{Migrate: true}})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { st.Close() })
		stores = append(stores, st)
	}
	ep := candidateEpisodes(t, stores[0], 1)[0]
	if _, err := stores[0].ReplaceCandidates(context.Background(), []store.CandidateSet{{EpisodeID: ep, Searcher: "easynews",
		Candidates: []tv.Candidate{cand("a", 3), cand("b", 2), cand("c", 1)}}}); err != nil {
		t.Fatal(err)
	}
	raceClaims(t, stores, ep)
}

func raceClaims(t *testing.T, stores []store.Store, ep int64) {
	t.Helper()
	const claimers = 16
	var wg sync.WaitGroup
	var mu sync.Mutex
	var won []string
	start := make(chan struct{})
	for i := range claimers {
		wg.Go(func() {
			<-start
			c, err := stores[i%len(stores)].ClaimCandidate(context.Background(), ep, claimOpts(3))
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
				won = append(won, c.Primary().DedupKey)
			case !errors.Is(err, store.ErrNoCandidate):
				t.Errorf("claim: %v", err)
			}
		})
	}
	close(start)
	wg.Wait()
	if len(won) != 1 || won[0] != "a" {
		t.Errorf("claims won: %v, want exactly [a]", won)
	}
	active := 0
	for _, s := range summary(t, stores[0], ep) {
		if s == "a:active" || s == "b:active" || s == "c:active" {
			active++
		}
	}
	if active != 1 {
		t.Errorf("%d active candidates", active)
	}
}

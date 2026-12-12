package store_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"go.urandom.ca/stagehand/internal/store"
	"go.urandom.ca/stagehand/internal/tv"
)

// testClaimSiblings covers a multi-episode file: one claim for every wanted episode it holds,
// named for every episode it holds, and one completion for all of them.
func testClaimSiblings(t *testing.T, name string, new backendFunc) {
	st := open(t, name, new)
	ctx := context.Background()
	eps := candidateEpisodes(t, st, 5)
	// One file found for episodes 1, 2, 3 and 5. Episode 5 isn't next to the others, so
	// whatever the searcher thought, the file can't be named for it.
	var sets []store.CandidateSet
	for _, i := range []int{0, 1, 2, 4} {
		sets = append(sets, store.CandidateSet{EpisodeID: eps[i], Searcher: "easynews",
			Candidates: []tv.Candidate{cand("multi", 50), cand("single"+string(rune('a'+i)), 10)}})
	}
	if _, err := st.ReplaceCandidates(ctx, sets); err != nil {
		t.Fatal(err)
	}
	// Episode 3 is already had, so it's covered but not claimed.
	if err := st.SetEpisodeStatus(ctx, []int64{eps[2]}, tv.StatusHave); err != nil {
		t.Fatal(err)
	}

	claim, err := st.ClaimCandidate(ctx, eps[1], claimOpts(3))
	if err != nil {
		t.Fatal(err)
	}
	var claimedEps []int64
	for _, c := range claim.Candidates {
		claimedEps = append(claimedEps, c.EpisodeID)
		if c.TempPath != claim.Primary().TempPath || c.ClaimOwner != owner || c.Attempts != 1 {
			t.Errorf("candidate for episode %d: temp %q owner %q attempts %d, want the primary's temp, %q, 1",
				c.EpisodeID, c.TempPath, c.ClaimOwner, c.Attempts, owner)
		}
	}
	if want := []int64{eps[1], eps[0]}; !slices.Equal(claimedEps, want) {
		t.Errorf("claimed episodes %v, want the requested one then its wanted sibling %v", claimedEps, want)
	}
	if want := eps[:3]; !slices.Equal(claim.Episodes, want) {
		t.Errorf("covered episodes %v, want %v", claim.Episodes, want)
	}
	if want := tv.TempPath("/tv/Some_Show/s1", claim.Primary().ID); claim.Primary().TempPath != want {
		t.Errorf("temp path %q, want %q", claim.Primary().TempPath, want)
	}
	// The sibling's episode is busy with this claim now.
	if _, err := st.ClaimCandidate(ctx, eps[0], claimOpts(3)); !errors.Is(err, store.ErrNoCandidate) {
		t.Errorf("claiming the sibling's episode: %v", err)
	}

	if err := st.SetRetrievalError(ctx, []int64{eps[0]}, "in the way"); err != nil {
		t.Fatal(err)
	}
	// Completing through either candidate completes the claim.
	sib := claim.Candidates[1].ID
	info := tv.FileInfo{Size: 1 << 30, Width: 1920, Height: 1080, Codec: "hevc"}
	if err := st.MarkRetrieved(ctx, sib, owner, "s1/Show-s01e01-e03.mkv", info); err != nil {
		t.Fatal(err)
	}
	for _, id := range eps[:2] {
		e, err := st.Episode(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		want := info
		want.Score = 50
		if e.Status != tv.StatusHave || e.Filename != "s1/Show-s01e01-e03.mkv" || e.File == nil || *e.File != want ||
			e.RetrievalError != "" {
			t.Errorf("episode %d after retrieval: %s %q %+v %q", id, e.Status, e.Filename, e.File, e.RetrievalError)
		}
	}
	if got := summary(t, st, eps[1]); got[0] != "multi:retrieved" {
		t.Errorf("candidates after retrieval: %v", got)
	}
	if c := byKey(t, st, eps[1], "multi"); c.TempPath != "" || c.ClaimOwner != "" {
		t.Errorf("a retrieved candidate kept its claim: temp %q owner %q", c.TempPath, c.ClaimOwner)
	}
	// Episode 5's copy is untouched, and claims as a file of its own.
	claim, err = st.ClaimCandidate(ctx, eps[4], claimOpts(3))
	if err != nil {
		t.Fatal(err)
	}
	if len(claim.Candidates) != 1 || !slices.Equal(claim.Episodes, eps[4:]) {
		t.Errorf("episode 5 claimed %d candidates covering %v", len(claim.Candidates), claim.Episodes)
	}
}

// testClaimLease covers the lease that lets a process tell a live claim from an abandoned one,
// and the temp path surviving a failure so the next attempt resumes.
func testClaimLease(t *testing.T, name string, new backendFunc) {
	st := open(t, name, new)
	ctx := context.Background()
	ep := candidateEpisodes(t, st, 1)[0]
	if _, err := st.ReplaceCandidates(ctx, []store.CandidateSet{{EpisodeID: ep, Searcher: "easynews",
		Candidates: []tv.Candidate{cand("a", 10)}}}); err != nil {
		t.Fatal(err)
	}
	claim, err := st.ClaimCandidate(ctx, ep, claimOpts(3))
	if err != nil {
		t.Fatal(err)
	}
	id, temp := claim.Primary().ID, claim.Primary().TempPath

	if err := st.Heartbeat(ctx, id, "intruder"); !errors.Is(err, store.ErrLeaseLost) {
		t.Errorf("heartbeat by another owner: %v", err)
	}
	if err := st.Heartbeat(ctx, id, owner); err != nil {
		t.Errorf("heartbeat by the owner: %v", err)
	}
	stale := func(before time.Time) int {
		t.Helper()
		claims, err := st.StaleClaims(ctx, before)
		if err != nil {
			t.Fatal(err)
		}
		return len(claims)
	}
	if n := stale(time.Now().Add(-time.Minute)); n != 0 {
		t.Errorf("a fresh claim is stale: %d", n)
	}
	// A live lease can't be taken.
	if _, err := st.TakeOverClaim(ctx, id, "other", time.Now().Add(-time.Minute)); !errors.Is(err, store.ErrLeaseLost) {
		t.Errorf("took over a live claim: %v", err)
	}
	// A paused one is stale however recently it was renewed.
	if err := st.PauseClaims(ctx, owner); err != nil {
		t.Fatal(err)
	}
	if n := stale(time.Now().Add(-time.Hour)); n != 1 {
		t.Fatalf("paused claims found stale: %d, want 1", n)
	}
	taken, err := st.TakeOverClaim(ctx, id, "other", time.Now().Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if taken.Primary().ClaimOwner != "other" || taken.Primary().HeartbeatAt.IsZero() || !slices.Equal(taken.Episodes, []int64{ep}) {
		t.Errorf("taken over: owner %q heartbeat %v episodes %v", taken.Primary().ClaimOwner,
			taken.Primary().HeartbeatAt, taken.Episodes)
	}
	// The old owner is locked out of everything.
	if err := st.Heartbeat(ctx, id, owner); !errors.Is(err, store.ErrLeaseLost) {
		t.Errorf("old owner's heartbeat: %v", err)
	}
	if err := st.ReleaseCandidate(ctx, id, owner, store.Release{Disposition: tv.DispositionFailed}); !errors.Is(err, store.ErrLeaseLost) {
		t.Errorf("old owner's release: %v", err)
	}
	if err := st.MarkRetrieved(ctx, id, owner, "f.mkv", tv.FileInfo{}); !errors.Is(err, store.ErrLeaseLost) {
		t.Errorf("old owner's completion: %v", err)
	}

	// A retry wipes the slate.
	if err := st.ReleaseCandidate(ctx, id, "other", store.Release{Disposition: tv.DispositionFailed, KeepTemp: true}); err != nil {
		t.Fatal(err)
	}
	if n, err := st.RetryCandidates(ctx, []int64{ep}); err != nil || n != 1 {
		t.Fatalf("retry changed %d: %v", n, err)
	}
	if c := byKey(t, st, ep, "a"); c.Disposition != tv.DispositionPending || c.Attempts != 0 || c.TempPath != temp {
		t.Errorf("after retry: %s, %d attempts, temp %q", c.Disposition, c.Attempts, c.TempPath)
	}
	if claim, err = st.ClaimCandidate(ctx, ep, store.ClaimOptions{Owner: "other", Dir: "/tv/Some_Show/s1", MaxAttempts: 3}); err != nil {
		t.Fatal(err)
	}

	// A refunded failure keeping its partial: the attempt is given back and the temp path
	// survives for the next claim to resume.
	if err := st.SetDestPath(ctx, id, "other", "/tv/x.mkv"); err != nil {
		t.Fatal(err)
	}
	if err := st.ReleaseCandidate(ctx, id, "other", store.Release{Disposition: tv.DispositionFailed, Reason: "cancelled",
		Refund: true, KeepTemp: true}); err != nil {
		t.Fatal(err)
	}
	c := byKey(t, st, ep, "a")
	if c.Attempts != 0 || c.TempPath != temp || c.DestPath != "" || c.ClaimOwner != "" || c.Reason != "cancelled" {
		t.Errorf("after refunded release: attempts %d temp %q dest %q owner %q reason %q",
			c.Attempts, c.TempPath, c.DestPath, c.ClaimOwner, c.Reason)
	}
	claim, err = st.ClaimCandidate(ctx, ep, claimOpts(3))
	if err != nil {
		t.Fatal(err)
	}
	if claim.Primary().TempPath != temp || len(claim.Abandoned) != 0 {
		t.Errorf("reclaim: temp %q abandoned %v, want to resume %q", claim.Primary().TempPath, claim.Abandoned, temp)
	}
	// The series moved: the old partial can't be renamed into the new directory atomically,
	// so it's abandoned for the caller to delete.
	if err := st.ReleaseCandidate(ctx, id, owner, store.Release{Disposition: tv.DispositionFailed, KeepTemp: true}); err != nil {
		t.Fatal(err)
	}
	moved := claimOpts(3)
	moved.Dir = "/elsewhere/s1"
	claim, err = st.ClaimCandidate(ctx, ep, moved)
	if err != nil {
		t.Fatal(err)
	}
	if want := tv.TempPath("/elsewhere/s1", id); claim.Primary().TempPath != want || !slices.Equal(claim.Abandoned, []string{temp}) {
		t.Errorf("after moving: temp %q abandoned %v, want %q and [%s]", claim.Primary().TempPath, claim.Abandoned, want, temp)
	}
	// Not keeping the partial clears the temp path, and the attempts were counted.
	if err := st.ReleaseCandidate(ctx, id, owner, store.Release{Disposition: tv.DispositionRejected}); err != nil {
		t.Fatal(err)
	}
	if c := byKey(t, st, ep, "a"); c.TempPath != "" || c.Attempts != 2 || c.Disposition != tv.DispositionRejected {
		t.Errorf("after rejection: temp %q attempts %d disposition %s", c.TempPath, c.Attempts, c.Disposition)
	}

	// A retry starts failed and exhausted candidates afresh, but leaves a rejection alone.
	if n, err := st.RetryCandidates(ctx, []int64{ep}); err != nil || n != 0 {
		t.Errorf("retrying a rejected candidate changed %d: %v", n, err)
	}

	// A user's status change clears a retrieval error, which was about the episode as it was.
	if err := st.SetRetrievalError(ctx, []int64{ep}, "in the way"); err != nil {
		t.Fatal(err)
	}
	if e, _ := st.Episode(ctx, ep); e.RetrievalError != "in the way" || e.RetrievalErrorAt.IsZero() {
		t.Errorf("retrieval error %q at %v", e.RetrievalError, e.RetrievalErrorAt)
	}
	if err := st.SetEpisodeStatus(ctx, []int64{ep}, tv.StatusIgnore); err != nil {
		t.Fatal(err)
	}
	if e, _ := st.Episode(ctx, ep); e.RetrievalError != "" {
		t.Errorf("status change left the retrieval error %q", e.RetrievalError)
	}
}

// A partial left behind by a multi-episode claim isn't abandoned by a later claim that doesn't
// include all its holders, since the others may still resume it. But nor may two active claims
// share it, since a temp path is what identifies a claim.
func testClaimKeepsSharedPartial(t *testing.T, name string, new backendFunc) {
	st := open(t, name, new)
	ctx := context.Background()
	eps := candidateEpisodes(t, st, 2)
	var sets []store.CandidateSet
	for _, ep := range eps {
		sets = append(sets, store.CandidateSet{EpisodeID: ep, Searcher: "easynews", Candidates: []tv.Candidate{cand("multi", 50)}})
	}
	if _, err := st.ReplaceCandidates(ctx, sets); err != nil {
		t.Fatal(err)
	}
	claim, err := st.ClaimCandidate(ctx, eps[0], claimOpts(9))
	if err != nil {
		t.Fatal(err)
	}
	if err := st.ReleaseCandidate(ctx, claim.Primary().ID, owner, store.Release{Disposition: tv.DispositionFailed,
		KeepTemp: true}); err != nil {
		t.Fatal(err)
	}
	// Episode 1 drops out, and episode 2 is claimed alone somewhere new.
	if err := st.SetEpisodeStatus(ctx, eps[:1], tv.StatusIgnore); err != nil {
		t.Fatal(err)
	}
	moved := claimOpts(9)
	moved.Dir = "/elsewhere/s1"
	claim, err = st.ClaimCandidate(ctx, eps[1], moved)
	if err != nil {
		t.Fatal(err)
	}
	if len(claim.Candidates) != 1 || len(claim.Abandoned) != 0 {
		t.Errorf("claimed %d candidates and abandoned %v, a partial episode 1's candidate still holds",
			len(claim.Candidates), claim.Abandoned)
	}
	// Now the same again, but episode 2 resumes the partial in the original directory. When
	// episode 1 is wanted again and claimed by another process, it can't resume the partial
	// too.
	if err := st.ReleaseCandidate(ctx, claim.Primary().ID, owner, store.Release{Disposition: tv.DispositionFailed}); err != nil {
		t.Fatal(err)
	}
	if err := st.SetEpisodeStatus(ctx, eps[:1], tv.StatusNeed); err != nil {
		t.Fatal(err)
	}
	claim, err = st.ClaimCandidate(ctx, eps[0], claimOpts(9))
	if err != nil {
		t.Fatal(err)
	}
	if err := st.ReleaseCandidate(ctx, claim.Primary().ID, owner, store.Release{Disposition: tv.DispositionFailed,
		KeepTemp: true}); err != nil {
		t.Fatal(err)
	}
	if err := st.SetEpisodeStatus(ctx, eps[:1], tv.StatusIgnore); err != nil {
		t.Fatal(err)
	}
	if claim, err = st.ClaimCandidate(ctx, eps[1], claimOpts(9)); err != nil {
		t.Fatal(err)
	}
	if err := st.SetEpisodeStatus(ctx, eps[:1], tv.StatusNeed); err != nil {
		t.Fatal(err)
	}
	other := claimOpts(9)
	other.Owner = "other"
	// The partial is named for episode 1's candidate, which leaves no name for a claim of it
	// alone, so it waits for the download in progress.
	if first, err := st.ClaimCandidate(ctx, eps[0], other); !errors.Is(err, store.ErrNoCandidate) {
		t.Fatalf("claimed %v beside a claim on %s: %v", first, claim.Primary().TempPath, err)
	}
	if c := byKey(t, st, eps[1], "multi"); c.Disposition != tv.DispositionActive || c.ClaimOwner != owner {
		t.Errorf("the other claim was disturbed: %s owned by %q", c.Disposition, c.ClaimOwner)
	}
}

// A multi-episode claim recovered as a whole: paused, found stale as one claim, taken over
// with every candidate, even after a refresh orphaned one of its episodes.
func testStaleMultiClaim(t *testing.T, name string, new backendFunc) {
	st := open(t, name, new)
	ctx := context.Background()
	eps := candidateEpisodes(t, st, 3)
	var sets []store.CandidateSet
	for _, ep := range eps[:2] {
		sets = append(sets, store.CandidateSet{EpisodeID: ep, Searcher: "easynews", Candidates: []tv.Candidate{cand("multi", 50)}})
	}
	sets = append(sets, store.CandidateSet{EpisodeID: eps[2], Searcher: "easynews", Candidates: []tv.Candidate{cand("solo", 5)}})
	if _, err := st.ReplaceCandidates(ctx, sets); err != nil {
		t.Fatal(err)
	}
	for _, ep := range []int64{eps[0], eps[2]} {
		if _, err := st.ClaimCandidate(ctx, ep, claimOpts(3)); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.PauseClaims(ctx, owner); err != nil {
		t.Fatal(err)
	}
	// The provider drops episode 1, which survives as an orphan because its claim does.
	e, err := st.Episode(ctx, eps[0])
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.ApplyRefresh(ctx, e.SeriesID, refresh("Some Show",
		epSpec{"2", 1, 2, tv.StatusNeed}, epSpec{"3", 1, 3, tv.StatusNeed})); err != nil {
		t.Fatal(err)
	}
	if e, _ := st.Episode(ctx, eps[0]); !e.Orphaned {
		t.Fatal("episode 1 wasn't orphaned, so this doesn't test what it means to")
	}

	claims, err := st.StaleClaims(ctx, time.Now().Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(claims) != 2 {
		t.Fatalf("found %d stale claims, want 2", len(claims))
	}
	var multi *store.Claim
	for _, c := range claims {
		if len(c.Candidates) == 2 {
			multi = c
		}
	}
	if multi == nil || !slices.Equal(multi.Episodes, eps[:2]) {
		t.Fatalf("no stale claim with both candidates covering %v: %+v", eps[:2], claims)
	}
	taken, err := st.TakeOverClaim(ctx, multi.Candidates[1].ID, "other", time.Now().Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(taken.Candidates) != 2 {
		t.Fatalf("took over %d candidates, want 2", len(taken.Candidates))
	}
	for _, c := range taken.Candidates {
		if c.ClaimOwner != "other" || c.HeartbeatAt.IsZero() {
			t.Errorf("candidate %d after takeover: owner %q heartbeat %v", c.ID, c.ClaimOwner, c.HeartbeatAt)
		}
	}
}

// Removing a series while one of its episodes downloads hands back the partial's path, which
// nothing else would ever clean up, and the download's next heartbeat finds its lease gone.
func testRemoveSeriesUnderClaim(t *testing.T, name string, new backendFunc) {
	st := open(t, name, new)
	ctx := context.Background()
	ep := candidateEpisodes(t, st, 1)[0]
	if _, err := st.ReplaceCandidates(ctx, []store.CandidateSet{{EpisodeID: ep, Searcher: "easynews",
		Candidates: []tv.Candidate{cand("a", 10)}}}); err != nil {
		t.Fatal(err)
	}
	claim, err := st.ClaimCandidate(ctx, ep, claimOpts(3))
	if err != nil {
		t.Fatal(err)
	}
	e, err := st.Episode(ctx, ep)
	if err != nil {
		t.Fatal(err)
	}
	temps, err := st.RemoveSeries(ctx, e.SeriesID)
	if err != nil {
		t.Fatal(err)
	}
	if len(temps) != 1 || temps[0] != claim.Primary().TempPath {
		t.Errorf("RemoveSeries returned %q, want the claim's %q", temps, claim.Primary().TempPath)
	}
	if err := st.Heartbeat(ctx, claim.Primary().ID, owner); !errors.Is(err, store.ErrLeaseLost) {
		t.Errorf("heartbeat after removal = %v, want ErrLeaseLost", err)
	}
}

// The queue holds episodes being downloaded as well as those waiting, naming the candidate
// each has or would claim. Positioned episodes lead, and leave the queue's arrangement once
// retrieved, which the history then records.
func testQueue(t *testing.T, name string, new backendFunc) {
	st := open(t, name, new)
	ctx := context.Background()
	eps := candidateEpisodes(t, st, 3)
	for _, ep := range eps {
		if _, err := st.ReplaceCandidates(ctx, []store.CandidateSet{{EpisodeID: ep, Searcher: "easynews",
			Candidates: []tv.Candidate{cand(fmt.Sprint("best", ep), 20), cand(fmt.Sprint("pin", ep), 10)}}}); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.PinCandidate(ctx, byKey(t, st, eps[0], fmt.Sprint("pin", eps[0])).ID, true); err != nil {
		t.Fatal(err)
	}
	claim, err := st.ClaimCandidate(ctx, eps[1], claimOpts(3))
	if err != nil {
		t.Fatal(err)
	}
	queue := func() []store.QueueItem {
		t.Helper()
		items, err := st.Queue(ctx, 3, time.Now().Add(-time.Minute))
		if err != nil {
			t.Fatal(err)
		}
		return items
	}
	order := func(items []store.QueueItem) []int64 {
		var ids []int64
		for _, it := range items {
			ids = append(ids, it.EpisodeID)
		}
		return ids
	}

	items := queue()
	if !slices.Equal(order(items), eps) {
		t.Fatalf("queue %v, want %v in episode order", order(items), eps)
	}
	if it := items[0]; it.Filename != fmt.Sprint("pin", eps[0])+".mkv" || it.Active {
		t.Errorf("first item %+v, want its pinned candidate, waiting", it)
	}
	if it := items[1]; !it.Active || it.Resume || it.Owner != owner || it.CandidateID != claim.Primary().ID {
		t.Errorf("second item %+v, want the live claim", it)
	}

	if err := st.SetQueuePositions(ctx, []int64{eps[2], eps[1]}); err != nil {
		t.Fatal(err)
	}
	if got := order(queue()); !slices.Equal(got, []int64{eps[2], eps[1], eps[0]}) {
		t.Errorf("after positioning: %v", got)
	}
	// A new arrangement replaces the old: eps[2] loses its position.
	if err := st.SetQueuePositions(ctx, []int64{eps[1]}); err != nil {
		t.Fatal(err)
	}
	if got := order(queue()); !slices.Equal(got, []int64{eps[1], eps[0], eps[2]}) {
		t.Errorf("after repositioning: %v", got)
	}

	before := time.Now().Add(-time.Second)
	if err := st.MarkRetrieved(ctx, claim.Primary().ID, owner, "e2.mkv", tv.FileInfo{}); err != nil {
		t.Fatal(err)
	}
	got, err := st.Retrievals(ctx, before)
	if err != nil || len(got) != 1 || got[0].EpisodeID != eps[1] || got[0].Filename != "e2.mkv" || got[0].RetrievedAt.IsZero() {
		t.Errorf("Retrievals = %+v, %v, want the one just retrieved", got, err)
	}
	if got, _ := st.Retrievals(ctx, time.Now().Add(time.Hour)); len(got) != 0 {
		t.Errorf("Retrievals from the future = %+v", got)
	}
	if got := order(queue()); !slices.Equal(got, []int64{eps[0], eps[2]}) {
		t.Errorf("after retrieving: %v", got)
	}
	// Wanted again, with something new to download, it rejoins in air-date order rather than
	// at the position it had.
	if err := st.SetEpisodeStatus(ctx, eps[1:2], tv.StatusNeed); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ReplaceCandidates(ctx, []store.CandidateSet{{EpisodeID: eps[1], Searcher: "easynews",
		Candidates: []tv.Candidate{cand("again", 5)}}}); err != nil {
		t.Fatal(err)
	}
	if got := order(queue()); !slices.Equal(got, eps) {
		t.Errorf("wanted again: %v, want %v", got, eps)
	}
}

// Choosing a candidate makes it selectable whatever became of it, and queues its episode even
// when the episode isn't wanted, which is how a file already had gets replaced. Retrieval ends
// the choice.
func testChooseCandidate(t *testing.T, name string, new backendFunc) {
	st := open(t, name, new)
	ctx := context.Background()
	ep := candidateEpisodes(t, st, 1)[0]
	if _, err := st.ReplaceCandidates(ctx, []store.CandidateSet{{EpisodeID: ep, Searcher: "easynews",
		Candidates: []tv.Candidate{cand("first", 20), cand("second", 10), cand("gone", 5)}}}); err != nil {
		t.Fatal(err)
	}
	// Excluded, so it survives vanishing from the next search, as unavailable.
	if err := st.SetCandidateDisposition(ctx, byKey(t, st, ep, "gone").ID, tv.DispositionExcluded, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ReplaceCandidates(ctx, []store.CandidateSet{{EpisodeID: ep, Searcher: "easynews",
		Candidates: []tv.Candidate{cand("first", 20), cand("second", 10)}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ChooseCandidate(ctx, byKey(t, st, ep, "gone").ID); !errors.Is(err, store.ErrNotChoosable) {
		t.Errorf("choosing an unavailable candidate = %v, want ErrNotChoosable", err)
	}
	inQueue := func() bool {
		t.Helper()
		items, err := st.Queue(ctx, 3, time.Now().Add(-time.Minute))
		if err != nil {
			t.Fatal(err)
		}
		return len(items) == 1
	}

	// Downloaded, so it's had and leaves the queue.
	claim, err := st.ClaimCandidate(ctx, ep, claimOpts(3))
	if err != nil {
		t.Fatal(err)
	}
	if err := st.MarkRetrieved(ctx, claim.Primary().ID, owner, "first.mkv", tv.FileInfo{}); err != nil {
		t.Fatal(err)
	}
	if inQueue() {
		t.Fatal("a had episode with nothing chosen is queued")
	}

	// Choosing the excluded second queues the had episode, and its claim takes that one.
	second := byKey(t, st, ep, "second")
	if err := st.SetCandidateDisposition(ctx, second.ID, tv.DispositionExcluded, "meh"); err != nil {
		t.Fatal(err)
	}
	if c, err := st.ChooseCandidate(ctx, second.ID); err != nil || !c.Pinned || c.Disposition != tv.DispositionPending {
		t.Fatalf("ChooseCandidate = %+v, %v, want it pinned and pending", c, err)
	}
	if !inQueue() {
		t.Fatal("choosing a candidate for a had episode didn't queue it")
	}
	claim, err = st.ClaimCandidate(ctx, ep, claimOpts(3))
	if err != nil || claim.Primary().ID != second.ID {
		t.Fatalf("claimed %+v, %v, want the chosen one", claim, err)
	}
	if err := st.MarkRetrieved(ctx, claim.Primary().ID, owner, "second.mkv", tv.FileInfo{}); err != nil {
		t.Fatal(err)
	}
	if inQueue() {
		t.Error("still queued after the chosen candidate was retrieved")
	}
	// The file the replacement replaced is no longer anyone's, however its candidate was marked
	// while the replacement was pending.
	if c := byKey(t, st, ep, "first"); c.Disposition != tv.DispositionSuperseded || c.Reason != "" {
		t.Errorf("replaced candidate is %s (%q), want superseded", c.Disposition, c.Reason)
	}
	if c := byKey(t, st, ep, "second"); c.Disposition != tv.DispositionRetrieved {
		t.Errorf("replacement is %s, want retrieved", c.Disposition)
	}

	// A pin overtaken by another candidate's retrieval goes, or the episode would queue again.
	// Here first is chosen, and second is downloaded anyway, as asking for a particular
	// candidate does.
	if _, err := st.ChooseCandidate(ctx, second.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ChooseCandidate(ctx, byKey(t, st, ep, "first").ID); err != nil {
		t.Fatal(err)
	}
	claim, err = st.ClaimCandidate(ctx, ep, store.ClaimOptions{Owner: owner, Dir: "/tv/Some_Show/s1", MaxAttempts: 3,
		CandidateID: second.ID})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.MarkRetrieved(ctx, claim.Primary().ID, owner, "second.mkv", tv.FileInfo{}); err != nil {
		t.Fatal(err)
	}
	if c := byKey(t, st, ep, "first"); c.Pinned {
		t.Error("the overtaken pin survived the retrieval")
	}
	if inQueue() {
		t.Error("queued again by an overtaken pin")
	}
}

// A possible match is never downloaded unless the user pins it: no claim takes it, the queue
// doesn't list it, and its episode counts as found nothing usable, so the unfound list keeps
// it. Pinned, it's an ordinary choice.
func testPossibleMatches(t *testing.T, name string, new backendFunc) {
	st := open(t, name, new)
	ctx := context.Background()
	eps := candidateEpisodes(t, st, 3)
	loose, strict, named := eps[0], eps[1], eps[2]
	possible := func(key string, score int64) tv.Candidate {
		c := cand(key, score)
		c.Possible = true
		return c
	}
	if _, err := st.ReplaceCandidates(ctx, []store.CandidateSet{
		{EpisodeID: loose, Searcher: "easynews", Candidates: []tv.Candidate{possible("p1", 50), possible("p2", 40)}},
		{EpisodeID: strict, Searcher: "easynews", Candidates: []tv.Candidate{possible("p3", 50), cand("s1", 10)}},
	}); err != nil {
		t.Fatal(err)
	}
	queued := func() []int64 {
		t.Helper()
		items, err := st.Queue(ctx, 3, time.Now().Add(-time.Minute))
		if err != nil {
			t.Fatal(err)
		}
		var ids []int64
		for _, it := range items {
			ids = append(ids, it.EpisodeID)
		}
		return ids
	}
	unfound := func() []int64 {
		t.Helper()
		list, err := st.ListUnqueued(ctx, store.UnqueuedFilter{MaxAttempts: 3, AiredBy: "2030-01-01"})
		if err != nil {
			t.Fatal(err)
		}
		var ids []int64
		for _, e := range list {
			ids = append(ids, e.ID)
		}
		return ids
	}

	if _, err := st.ClaimCandidate(ctx, loose, claimOpts(3)); !errors.Is(err, store.ErrNoCandidate) {
		t.Errorf("claiming an episode with only possible matches = %v, want ErrNoCandidate", err)
	}
	if q := queued(); !slices.Equal(q, []int64{strict}) {
		t.Errorf("queue = %v, want only the episode with a strict match (%d)", q, strict)
	}
	if u := unfound(); !slices.Contains(u, loose) || slices.Contains(u, strict) {
		t.Errorf("unfound = %v, want the episode with only possible matches (%d) and not %d", u, loose, strict)
	}
	sums, err := st.CandidateSummaries(ctx, eps, 3)
	if err != nil {
		t.Fatal(err)
	}
	if s := sums[loose]; s.Possible != 2 || s.Selectable != 0 {
		t.Errorf("summary = %+v, want 2 possible and nothing selectable", s)
	}
	// The strict match is claimed though the possible one scores better.
	claim, err := st.ClaimCandidate(ctx, strict, claimOpts(3))
	if err != nil || claim.Primary().DedupKey != "s1" {
		t.Errorf("claim = %+v, %v, want s1", claim, err)
	}

	// Pinned, the second-best possible match is claimable, and queues its episode.
	if err := st.PinCandidate(ctx, byKey(t, st, loose, "p2").ID, true); err != nil {
		t.Fatal(err)
	}
	if q := queued(); !slices.Contains(q, loose) || slices.Contains(unfound(), loose) {
		t.Errorf("pinned: queue %v, unfound %v, want %d queued", q, unfound(), loose)
	}
	if c := byKey(t, st, loose, "p2"); !c.Selectable(3) {
		t.Errorf("a pinned possible match should be selectable: %+v", c)
	}
	claim, err = st.ClaimCandidate(ctx, loose, claimOpts(3))
	if err != nil || claim.Primary().DedupKey != "p2" {
		t.Fatalf("claim of the pinned possible match = %+v, %v", claim, err)
	}

	// A claim that names a possible match takes it unpinned: that's download --candidate,
	// the user's choice made directly.
	if _, err := st.ReplaceCandidates(ctx, []store.CandidateSet{{EpisodeID: named, Searcher: "easynews",
		Candidates: []tv.Candidate{possible("p4", 50)}}}); err != nil {
		t.Fatal(err)
	}
	opts := claimOpts(3)
	opts.CandidateID = byKey(t, st, named, "p4").ID
	if claim, err := st.ClaimCandidate(ctx, named, opts); err != nil || claim.Primary().DedupKey != "p4" {
		t.Errorf("claim naming a possible match = %+v, %v", claim, err)
	}

	// A later search that matches it strictly takes the flag away.
	if _, err := st.ReplaceCandidates(ctx, []store.CandidateSet{{EpisodeID: loose, Searcher: "easynews",
		Candidates: []tv.Candidate{cand("p1", 50), possible("p2", 40)}}}); err != nil {
		t.Fatal(err)
	}
	if c := byKey(t, st, loose, "p1"); c.Possible {
		t.Errorf("p1 matched strictly but is still possible")
	}
}

// Each episode keeps the best store.MaxPossible possible matches, and any pinned one besides,
// however it scores. Strict matches aren't counted.
func testPossibleCap(t *testing.T, name string, new backendFunc) {
	st := open(t, name, new)
	ctx := context.Background()
	ep := candidateEpisodes(t, st, 1)[0]
	possible := func(key string, score int64) tv.Candidate {
		c := cand(key, score)
		c.Possible = true
		return c
	}
	// p00 to p24, scoring 100 to 124, and one strict match scoring least of all.
	set := func(extra ...tv.Candidate) []tv.Candidate {
		out := append([]tv.Candidate{cand("strict", 1)}, extra...)
		for i := range store.MaxPossible + 5 {
			out = append(out, possible(fmt.Sprintf("p%02d", i), int64(100+i)))
		}
		return out
	}
	replace := func(cs []tv.Candidate) {
		t.Helper()
		if _, err := st.ReplaceCandidates(ctx, []store.CandidateSet{{EpisodeID: ep, Searcher: "easynews", Candidates: cs}}); err != nil {
			t.Fatal(err)
		}
	}
	// kept lists the available candidates' keys.
	kept := func() map[string]bool {
		t.Helper()
		cs, err := st.ListCandidates(ctx, ep)
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]bool{}
		for _, c := range cs {
			if c.Available {
				out[c.DedupKey] = true
			}
		}
		return out
	}

	replace(set())
	if k := kept(); len(k) != store.MaxPossible+1 || !k["strict"] || k["p04"] || !k["p05"] {
		t.Errorf("first search kept %v; want the strict match and p05 to p24", k)
	}
	// Fewer extra words beat a better score: a low-scoring one-word detour is kept over the
	// best-scoring two-word ones.
	near := possible("near", 1)
	near.ExtraWords = 1
	far := set()
	for i := range far {
		far[i].ExtraWords = 2
	}
	replace(append(far, near))
	if k := kept(); !k["near"] || k["p05"] {
		t.Errorf("with a one-word detour, kept %v; want near, and p05 pushed out", k)
	}
	replace(set())

	// p05, the worst of those kept, is pinned. A better one arriving makes it 21st, which
	// would push it out, but a pin doesn't count against the cap.
	if err := st.PinCandidate(ctx, byKey(t, st, ep, "p05").ID, true); err != nil {
		t.Fatal(err)
	}
	replace(set(possible("p99", 1000)))
	if k := kept(); len(k) != store.MaxPossible+2 || !k["p99"] || !k["p05"] || !k["p06"] || k["p04"] {
		t.Errorf("second search kept %v; want the strict match, p99, p06 to p24, and p05 (pinned)", k)
	}
}

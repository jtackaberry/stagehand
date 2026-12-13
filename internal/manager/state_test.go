package manager

import (
	"context"
	"slices"
	"strconv"
	"testing"
	"time"

	"go.urandom.ca/stagehand/internal/store"
	"go.urandom.ca/stagehand/internal/tv"
)

// Every page shows what Derive says, so each state, and each place two states could both
// claim an episode, has a case.
func TestDerive(t *testing.T) {
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	next := now.Add(3 * time.Hour)
	searched := now.Add(-2 * time.Hour)
	const aired, future = "2026-06-01", "2026-07-01"

	ep := func(status tv.Status, airdate string) *tv.Episode {
		return &tv.Episode{ID: 1, SeriesID: 1, Season: 1, Episode: 1, Status: status, Airdate: airdate}
	}
	queued := func(s QueueState) *QueueEntry { return &QueueEntry{State: s, Reason: "it broke"} }
	none := store.CandidateSummary{}
	selectable := store.CandidateSummary{Total: 2, Selectable: 1, Rejected: 1}
	unusable := store.CandidateSummary{Total: 2, Rejected: 1, Unavailable: 1}

	cases := []struct {
		name string
		f    EpisodeFacts
		want DisplayState
	}{
		{"needed, not aired", EpisodeFacts{Episode: ep(tv.StatusNeed, future)}, StateUpcoming},
		{"undecided, not aired", EpisodeFacts{Episode: ep(tv.StatusNone, future)}, StateUpcoming},
		{"needed, air date unknown", EpisodeFacts{Episode: ep(tv.StatusNeed, "")}, StateUpcoming},
		{"forced before its air date", EpisodeFacts{Episode: ep(tv.StatusNeedForced, future)}, StateNotSearched},
		{"needed, aired, never searched", EpisodeFacts{Episode: ep(tv.StatusNeed, aired)}, StateNotSearched},
		{"undecided, aired, eligible", EpisodeFacts{Episode: ep(tv.StatusNone, aired), Eligible: true}, StateNotSearched},
		{"undecided, aired, not eligible", EpisodeFacts{Episode: ep(tv.StatusNone, aired)}, StateIgnored},
		{"undecided, eligible, has candidates", EpisodeFacts{Episode: ep(tv.StatusNone, aired), Eligible: true,
			Candidates: unusable, LastSearched: searched}, StateNoUsable},
		{"ignored", EpisodeFacts{Episode: ep(tv.StatusIgnore, aired)}, StateIgnored},
		{"ignored, not aired", EpisodeFacts{Episode: ep(tv.StatusIgnore, future)}, StateIgnored},
		{"searching, never searched", EpisodeFacts{Episode: ep(tv.StatusNeed, aired), Searching: true}, StateSearching},
		{"searching beats not found", EpisodeFacts{Episode: ep(tv.StatusNeed, aired), LastSearched: searched,
			Searching: true}, StateSearching},
		{"searching beats no usable version", EpisodeFacts{Episode: ep(tv.StatusNeed, aired), Candidates: unusable,
			LastSearched: searched, Searching: true}, StateSearching},
		{"searching for an eligible undecided one", EpisodeFacts{Episode: ep(tv.StatusNone, aired), Eligible: true,
			Searching: true}, StateSearching},
		{"searching doesn't make the upcoming searchable", EpisodeFacts{Episode: ep(tv.StatusNeed, future),
			Searching: true}, StateUpcoming},
		{"searched, nothing found", EpisodeFacts{Episode: ep(tv.StatusNeed, aired), Candidates: none,
			LastSearched: searched}, StateNotFound},
		{"forced, searched, nothing found", EpisodeFacts{Episode: ep(tv.StatusNeedForced, future),
			LastSearched: searched}, StateNotFound},
		{"nothing usable", EpisodeFacts{Episode: ep(tv.StatusNeed, aired), Candidates: unusable,
			LastSearched: searched}, StateNoUsable},
		// Found, but only as possible matches, which wait for the user: not "not found".
		{"only possible matches", EpisodeFacts{Episode: ep(tv.StatusNeed, aired),
			Candidates: store.CandidateSummary{Total: 2, Possible: 2}, LastSearched: searched}, StateNoUsable},
		{"waiting", EpisodeFacts{Episode: ep(tv.StatusNeed, aired), Queue: queued(QueueWaiting), QueuePosition: 2,
			Candidates: selectable}, StateQueued},
		{"queued beats searching", EpisodeFacts{Episode: ep(tv.StatusNeed, aired), Queue: queued(QueueWaiting),
			Searching: true}, StateQueued},
		{"queued by a pin while undecided", EpisodeFacts{Episode: ep(tv.StatusNone, future),
			Queue: queued(QueueWaiting)}, StateQueued},
		{"downloading", EpisodeFacts{Episode: ep(tv.StatusNeed, aired), Queue: queued(QueueDownloading)}, StateDownloading},
		{"pausing", EpisodeFacts{Episode: ep(tv.StatusNeed, aired), Queue: queued(QueuePausing)}, StateDownloading},
		{"elsewhere", EpisodeFacts{Episode: ep(tv.StatusNeed, aired), Queue: queued(QueueElsewhere)}, StateElsewhere},
		{"held", EpisodeFacts{Episode: ep(tv.StatusNeed, aired), Queue: queued(QueueHeld)}, StateFailed},
		{"had", EpisodeFacts{Episode: ep(tv.StatusHave, aired)}, StateDownloaded},
		{"had, while a search runs", EpisodeFacts{Episode: ep(tv.StatusHave, aired), Searching: true}, StateDownloaded},
		{"had, replacement waiting", EpisodeFacts{Episode: ep(tv.StatusHave, aired), Queue: queued(QueueWaiting)},
			StateReplacing},
		{"had, replacement held", EpisodeFacts{Episode: ep(tv.StatusHave, aired), Queue: queued(QueueHeld)},
			StateReplacing},
		{"orphaned, wanted", EpisodeFacts{Episode: &tv.Episode{Status: tv.StatusNeed, Airdate: aired, Orphaned: true}},
			StateIgnored},
		{"orphaned, had", EpisodeFacts{Episode: &tv.Episode{Status: tv.StatusHave, Airdate: aired, Orphaned: true}},
			StateDownloaded},
		{"paused, nothing found", EpisodeFacts{Episode: ep(tv.StatusNeed, aired), Paused: true,
			LastSearched: searched}, StateNotFound},
		{"special, undecided, no air date", EpisodeFacts{Episode: &tv.Episode{Season: 0, Episode: 3,
			Status: tv.StatusNone}}, StateIgnored},
		{"special, undecided, not aired", EpisodeFacts{Episode: &tv.Episode{Season: 0, Episode: 3,
			Status: tv.StatusNone, Airdate: future}}, StateIgnored},
		{"special, needed, not aired", EpisodeFacts{Episode: &tv.Episode{Season: 0, Episode: 3,
			Status: tv.StatusNeed, Airdate: future}}, StateUpcoming},
		{"special, needed, aired", EpisodeFacts{Episode: &tv.Episode{Season: 0, Episode: 3,
			Status: tv.StatusNeed, Airdate: aired}}, StateNotSearched},
		// Combinations the design's table leaves open.
		{"paused, something to download", EpisodeFacts{Episode: ep(tv.StatusNeed, aired), Paused: true,
			Candidates: selectable, LastSearched: searched}, StateQueued},
		{"downloading, not listed by the queue", EpisodeFacts{Episode: ep(tv.StatusNeed, aired), Paused: true,
			Candidates: store.CandidateSummary{Total: 1, Active: 1}}, StateQueued},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := Derive(c.f, SharedFacts{Now: now, NextCheck: next})
			if got.State != c.want {
				t.Fatalf("state %s, want %s", got.State, c.want)
			}
			if got.Label == "" || got.Label == string(got.State) {
				t.Errorf("no label for %s", got.State)
			}
			if c.want == StateReplacing && (got.Queue == nil || got.Queue.State != c.f.Queue.State) {
				t.Errorf("replacing carries queue %+v, want state %s", got.Queue, c.f.Queue.State)
			}
			// A paused series' episode says so, whatever its state, which is how a Queued one
			// with no position explains why it isn't moving.
			if got.Paused != c.f.Paused {
				t.Errorf("paused %t, want %t", got.Paused, c.f.Paused)
			}
			if c.want == StateFailed && (got.Queue == nil || got.Queue.Reason != "it broke") {
				t.Errorf("failed carries queue %+v, want its reason", got.Queue)
			}
			// The next check is a promise to the states waiting on one, and only while the
			// series isn't paused.
			waits := (c.want.Unfound() || c.want == StateFailed) && !c.f.Paused
			if got.NextCheck.IsZero() == waits {
				t.Errorf("next check %v for %s", got.NextCheck, c.want)
			}
		})
	}
}

// The "not found yet" list holds exactly the wanted, aired episodes with nothing to download,
// oldest first, and nothing of a paused series or anything the queue lists.
func TestUnfoundFacts(t *testing.T) {
	e := newEnv(t, 0)
	ctx := context.Background()
	day := func(n int) string { return time.Now().AddDate(0, 0, n).Format(time.DateOnly) }

	add := func(name string, paused bool, eps ...tv.ProviderEpisode) map[string]int64 {
		t.Helper()
		r := tv.SeriesRefresh{Preferred: "a", Sources: []tv.SeriesSource{{Provider: "a", ID: name,
			Info: tv.SeriesInfo{Name: name}}}}
		for i, ep := range eps {
			ep.Provider, ep.ProviderID, ep.Season, ep.Episode = "a", name+strconv.Itoa(i), 1, i+1
			r.Episodes.Groups = append(r.Episodes.Groups, tv.EpisodeGroup{Members: []tv.ProviderEpisode{ep}})
		}
		sub := tv.Subscription{Preferred: "a", Resolutions: tv.Resolutions{tv.ResolutionHD}, DynamicRange: tv.AllDynamicRanges, Path: name, Identifier: tv.IdentifierEpcode,
			Paused: paused}
		id, err := e.st.AddSeries(ctx, sub, r)
		if err != nil {
			t.Fatal(err)
		}
		list, err := e.st.ListEpisodes(ctx, store.EpisodeFilter{SeriesID: &id})
		if err != nil {
			t.Fatal(err)
		}
		ids := map[string]int64{}
		for _, ep := range list {
			ids[ep.Name] = ep.ID
		}
		return ids
	}
	ids := add("Shown", false,
		tv.ProviderEpisode{Name: "not searched", Airdate: day(-20)},
		tv.ProviderEpisode{Name: "not found", Airdate: day(-30)},
		tv.ProviderEpisode{Name: "no usable", Airdate: day(-10)},
		tv.ProviderEpisode{Name: "eligible", Airdate: day(-2)},
		tv.ProviderEpisode{Name: "queued", Airdate: day(-40)},
		tv.ProviderEpisode{Name: "upcoming", Airdate: day(10)},
		tv.ProviderEpisode{Name: "ignored", Airdate: day(-5)},
		tv.ProviderEpisode{Name: "obsolete", Airdate: day(-400)},
		tv.ProviderEpisode{Name: "forced early", Airdate: day(5)},
	)
	paused := add("Paused", true, tv.ProviderEpisode{Name: "paused", Airdate: day(-15)})

	set := func(status tv.Status, names ...string) {
		t.Helper()
		var list []int64
		for _, n := range names {
			list = append(list, ids[n])
		}
		if err := e.st.SetEpisodeStatus(ctx, list, status); err != nil {
			t.Fatal(err)
		}
	}
	set(tv.StatusNeed, "not searched", "not found", "no usable", "queued", "upcoming")
	set(tv.StatusIgnore, "ignored")
	set(tv.StatusNeedForced, "forced early")
	if err := e.st.SetEpisodeStatus(ctx, []int64{paused["paused"]}, tv.StatusNeed); err != nil {
		t.Fatal(err)
	}
	// "eligible" and "obsolete" stay undecided: the first recent enough to be promoted, the
	// second not.

	if _, err := e.st.ReplaceCandidates(ctx, []store.CandidateSet{
		{EpisodeID: ids["not found"], Searcher: "easynews"},
		{EpisodeID: ids["no usable"], Searcher: "easynews", Candidates: []tv.Candidate{{Filename: "x.mkv",
			DedupKey: "x", Size: 1, Retriever: "http", Payload: []byte(`{}`)}}},
		{EpisodeID: ids["queued"], Searcher: "easynews", Candidates: []tv.Candidate{{Filename: "q.mkv",
			DedupKey: "q", Size: 1, Retriever: "http", Payload: []byte(`{}`)}}},
	}); err != nil {
		t.Fatal(err)
	}
	cands, err := e.st.ListCandidates(ctx, ids["no usable"])
	if err != nil {
		t.Fatal(err)
	}
	if err := e.st.SetCandidateDisposition(ctx, cands[0].ID, tv.DispositionRejected, "wrong language"); err != nil {
		t.Fatal(err)
	}

	facts, err := e.m.UnfoundFacts(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for i, st := range facts.States() {
		got = append(got, facts.Episodes[i].Episode.Name+":"+string(st.State))
	}
	want := []string{"not found:not-found", "not searched:not-searched", "no usable:no-usable-version",
		"eligible:not-searched", "forced early:not-searched"}
	if !slices.Equal(got, want) {
		t.Errorf("unfound\n got %v\nwant %v", got, want)
	}
}

package web

import (
	"slices"
	"testing"
	"time"

	"go.urandom.ca/stagehand/internal/manager"
	"go.urandom.ca/stagehand/internal/store"
)

// The completed list has one row per episode, for its latest download, and episodes sharing a
// file know of each other, since deleting one deletes the file for both.
func TestGroupRetrievals(t *testing.T) {
	now := time.Now()
	r := func(ep, cand int64, ago time.Duration, filename string) store.Retrieval {
		return store.Retrieval{EpisodeID: ep, SeriesID: 1, CandidateID: cand, RetrievedAt: now.Add(-ago),
			Filename: filename, Season: 1, Episode: int(ep)}
	}
	rows := groupRetrievals([]store.Retrieval{
		r(1, 5, time.Hour, "s1/e1.mkv"),     // the replacement, most recent
		r(3, 4, 2*time.Hour, "s1/e3-4.mkv"), // a two-episode file
		r(4, 4, 2*time.Hour, "s1/e3-4.mkv"),
		r(2, 3, 3*time.Hour, ""),          // deleted since
		r(1, 2, 4*time.Hour, "s1/e1.mkv"), // replaced by the first
	})
	if len(rows) != 4 {
		t.Fatalf("%d rows, want one per episode: %+v", len(rows), rows)
	}
	if rows[0].EpisodeID != 1 || rows[0].FinishedAt != now.Add(-time.Hour) {
		t.Errorf("first row %+v, want episode 1's latest download", rows[0])
	}
	if !rows[3].Deleted() || rows[0].Deleted() {
		t.Errorf("deleted: %v %v, want only episode 2's", rows[0].Deleted(), rows[3].Deleted())
	}
	if len(rows[1].Shared) != 1 || rows[1].Shared[0].EpisodeID != 4 || len(rows[0].Shared) != 0 {
		t.Errorf("shared %+v / %+v, want episodes 3 and 4 to name each other only", rows[1].Shared, rows[0].Shared)
	}
}

// An episode with a queue entry isn't in Completed, and is again once the entry goes. An
// episode sharing a file with a hidden one still names it, since deleting its file deletes
// the other's too.
func TestLeaveOutQueued(t *testing.T) {
	now := time.Now()
	retrievals := []store.Retrieval{
		{EpisodeID: 1, SeriesID: 1, CandidateID: 1, RetrievedAt: now.Add(-time.Hour), Filename: "s1/e1.mkv", Season: 1, Episode: 1},
		{EpisodeID: 2, SeriesID: 1, CandidateID: 2, RetrievedAt: now.Add(-2 * time.Hour), Filename: "", Season: 1, Episode: 2},
		{EpisodeID: 3, SeriesID: 1, CandidateID: 3, RetrievedAt: now.Add(-3 * time.Hour), Filename: "s1/e3-4.mkv", Season: 1, Episode: 3},
		{EpisodeID: 4, SeriesID: 1, CandidateID: 3, RetrievedAt: now.Add(-3 * time.Hour), Filename: "s1/e3-4.mkv", Season: 1, Episode: 4},
	}
	ids := func(rows []completedRow) []int64 {
		var out []int64
		for _, r := range rows {
			out = append(out, r.EpisodeID)
		}
		return out
	}
	entry := func(ep int64) manager.QueueEntry {
		return manager.QueueEntry{QueueItem: store.QueueItem{EpisodeID: ep}}
	}

	// Episode 2 was deleted and is being downloaded again, and 4 is being replaced.
	got := leaveOutQueued(groupRetrievals(retrievals), []manager.QueueEntry{entry(2), entry(4)})
	if want := []int64{1, 3}; !slices.Equal(ids(got), want) {
		t.Fatalf("with 2 and 4 queued: episodes %v, want %v", ids(got), want)
	}
	if len(got[1].Shared) != 1 || got[1].Shared[0].EpisodeID != 4 {
		t.Errorf("episode 3 shares %+v, want it to still name 4", got[1].Shared)
	}

	// Cancelled, so the deleted episode is back as it was.
	got = leaveOutQueued(groupRetrievals(retrievals), nil)
	if want := []int64{1, 2, 3, 4}; !slices.Equal(ids(got), want) || !got[1].Deleted() {
		t.Errorf("nothing queued: episodes %v (2 deleted: %v), want %v", ids(got), got[1].Deleted(), want)
	}
}

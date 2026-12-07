package web

import (
	"testing"
	"time"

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

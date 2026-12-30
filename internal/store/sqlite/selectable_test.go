package sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"strconv"
	"testing"

	"go.urandom.ca/stagehand/internal/store"
	"go.urandom.ca/stagehand/internal/tv"
)

// Whether a candidate is selectable is decided in Go (tv.Candidate) and in SQL (the claim, the
// queue, the summaries), and the two have to agree, or the UI's counts, the queue and what a
// claim takes drift apart. This runs every combination of the inputs through both.
func TestSelectableAgreesWithGo(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()
	const maxAttempts = 3

	var cands []tv.Candidate
	for _, d := range []tv.Disposition{tv.DispositionPending, tv.DispositionActive, tv.DispositionRetrieved,
		tv.DispositionFailed, tv.DispositionRejected, tv.DispositionExcluded, tv.DispositionSuperseded} {
		for bits := range 1 << 6 {
			c := tv.Candidate{Disposition: d, Available: bits&1 != 0, Disqualified: bits&2 != 0,
				Possible: bits&4 != 0, Pinned: bits&8 != 0}
			if bits&16 != 0 {
				c.Refused = "resolution"
			}
			if bits&32 != 0 {
				c.Attempts = maxAttempts
			}
			cands = append(cands, c)
		}
	}

	// One episode per candidate, so each episode's summary is one candidate's bucket, and the
	// one-active-candidate rule never gets in the way.
	r := tv.SeriesRefresh{Preferred: "a", Sources: []tv.SeriesSource{{Provider: "a", ID: "1", Info: tv.SeriesInfo{Name: "Show"}}}}
	for i := range cands {
		r.Episodes.Groups = append(r.Episodes.Groups, tv.EpisodeGroup{Status: tv.StatusNeed,
			Members: []tv.ProviderEpisode{{Provider: "a", ProviderID: strconv.Itoa(i), Season: 1, Episode: i + 1}}})
	}
	sub := tv.Subscription{Preferred: "a", Resolutions: tv.Resolutions{tv.ResolutionHD}, DynamicRange: tv.AllDynamicRanges,
		Path: "Show", Identifier: tv.IdentifierEpcode}
	seriesID, err := st.AddSeries(ctx, sub, r)
	if err != nil {
		t.Fatal(err)
	}
	eps, err := st.ListEpisodes(ctx, store.EpisodeFilter{SeriesID: &seriesID})
	if err != nil {
		t.Fatal(err)
	}
	ids := make([]int64, len(cands))
	for i, c := range cands {
		ids[i] = eps[i].ID
		var refused sql.NullString
		if c.Refused != "" {
			refused = sql.NullString{String: c.Refused, Valid: true}
		}
		if _, err := st.writer.ExecContext(ctx, `INSERT INTO episode_candidates
			(episode_id, searcher, dedup_key, filename, size, retriever, payload, score, first_seen, last_seen,
				disposition, available, disqualified, possible, pinned, refused, attempts)
			VALUES (?, 'x', ?, 'f.mkv', 1, 'http', '{}', 0, '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z',
				?, ?, ?, ?, ?, ?, ?)`,
			ids[i], strconv.Itoa(i), string(c.Disposition), c.Available, c.Disqualified, c.Possible, c.Pinned,
			refused, c.Attempts); err != nil {
			t.Fatal(err)
		}
	}

	matching := func(cond string) map[int64]bool {
		t.Helper()
		rows, err := st.reader.QueryContext(ctx, `SELECT episode_id FROM episode_candidates WHERE `+cond, maxAttempts)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		out := map[int64]bool{}
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				t.Fatal(err)
			}
			out[id] = true
		}
		return out
	}
	selectableSQL, byNameSQL := matching(selectable), matching(selectableByNameAs(""))
	summaries, err := st.CandidateSummaries(ctx, ids, maxAttempts)
	if err != nil {
		t.Fatal(err)
	}

	for i, c := range cands {
		id, what := ids[i], fmt.Sprintf("%+v", c)
		if got, want := selectableSQL[id], c.Selectable(maxAttempts); got != want {
			t.Errorf("selectable: SQL %t, Go %t, for %s", got, want, what)
		}
		if got, want := byNameSQL[id], c.SelectableByName(maxAttempts); got != want {
			t.Errorf("selectable by name: SQL %t, Go %t, for %s", got, want, what)
		}
		s := summaries[id]
		if got, want := s.Selectable == 1, c.Selectable(maxAttempts); got != want {
			t.Errorf("summary counts it selectable %t, Go says %t, for %s", got, want, what)
		}
		buckets := s.Selectable + s.Active + s.Retrieved + s.Excluded + s.Rejected + s.Exhausted +
			s.Disqualified + s.Unavailable + s.Possible + s.Refused
		if want := 1; c.Disposition == tv.DispositionSuperseded {
			want = 0
			if buckets != want {
				t.Errorf("summary put a superseded candidate in a bucket: %+v", s)
			}
		} else if buckets != want {
			t.Errorf("summary counts %d buckets for %s: %+v", buckets, what, s)
		}
	}

	// And an episode's status: wanted means searched for.
	for status := tv.Status(0); status <= tv.StatusIgnore; status++ {
		var got bool
		if err := st.reader.QueryRowContext(ctx, `SELECT `+wantedAs("")+` FROM (SELECT ? AS status)`,
			int(status)).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got != status.Wanted() {
			t.Errorf("status %s: SQL says wanted %t, Go %t", status, got, status.Wanted())
		}
	}
}

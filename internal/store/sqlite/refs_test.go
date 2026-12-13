package sqlite

import (
	"context"
	"fmt"
	"testing"

	"go.urandom.ca/stagehand/internal/tv"
)

// References belong to the provider that published them, so one provider withdrawing a
// reference removes its own row and leaves another provider's claim of the same kind alone.
func TestRefWithdrawal(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()
	source := func(provider, id, imdb string) tv.SeriesSource {
		refs := map[tv.RefKind]string{}
		if imdb != "" {
			refs[tv.RefKindIMDB] = imdb
		}
		return tv.SeriesSource{Provider: provider, ID: id, Info: tv.SeriesInfo{Name: "Show"}, Refs: refs}
	}
	sub := tv.Subscription{Preferred: "a", Resolutions: tv.Resolutions{tv.ResolutionHD}, DynamicRange: tv.AllDynamicRanges, Path: "Show", Identifier: tv.IdentifierEpcode}
	id, err := st.AddSeries(ctx, sub, tv.SeriesRefresh{Preferred: "a",
		Sources: []tv.SeriesSource{source("a", "1", "tt1"), source("b", "x", "tt2")}})
	if err != nil {
		t.Fatal(err)
	}
	refs := func() string {
		t.Helper()
		rows, err := st.reader.QueryContext(ctx,
			`SELECT provider, kind, value FROM series_refs WHERE series_id = ? ORDER BY provider, kind`, id)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out []string
		for rows.Next() {
			var p, k, v string
			if err := rows.Scan(&p, &k, &v); err != nil {
				t.Fatal(err)
			}
			out = append(out, p+":"+k+"="+v)
		}
		return fmt.Sprint(out)
	}
	if got, want := refs(), "[a:imdb=tt1 b:imdb=tt2]"; got != want {
		t.Fatalf("after add: %s, want %s", got, want)
	}

	// a stops publishing its IMDB id. b's claim is b's, so it stays.
	if _, err := st.ApplyRefresh(ctx, id, tv.SeriesRefresh{Preferred: "a",
		Sources: []tv.SeriesSource{source("a", "1", ""), source("b", "x", "tt2")}}); err != nil {
		t.Fatal(err)
	}
	if got, want := refs(), "[b:imdb=tt2]"; got != want {
		t.Errorf("after a withdraws: %s, want %s", got, want)
	}

	// A refresh without b leaves b's references alone.
	if _, err := st.ApplyRefresh(ctx, id, tv.SeriesRefresh{Preferred: "a",
		Sources: []tv.SeriesSource{source("a", "1", "")}}); err != nil {
		t.Fatal(err)
	}
	if got, want := refs(), "[b:imdb=tt2]"; got != want {
		t.Errorf("after a refresh without b: %s, want %s", got, want)
	}
}

package store_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"

	"go.urandom.ca/stagehand/internal/store"
	"go.urandom.ca/stagehand/internal/tv"
)

// epSpec is one episode in a test refresh: provider id, slot and initial status.
type epSpec struct {
	id      string
	season  int
	episode int
	status  tv.Status
}

// refresh builds a single-provider refresh from "a" for a series named name, with one
// episode per spec.
func refresh(name string, eps ...epSpec) tv.SeriesRefresh {
	r := tv.SeriesRefresh{Preferred: "a", Sources: []tv.SeriesSource{{
		Provider: "a", ID: "100", Info: tv.SeriesInfo{Name: name, Genres: []string{"Drama"}},
		Refs: map[tv.RefKind]string{tv.RefKindIMDB: "tt1"},
	}}}
	for _, e := range eps {
		r.Episodes.Groups = append(r.Episodes.Groups, tv.EpisodeGroup{
			Members: []tv.ProviderEpisode{{Provider: "a", ProviderID: e.id, Season: e.season, Episode: e.episode,
				Name: "ep " + e.id, Airdate: "2020-01-01"}},
			Status: e.status,
		})
	}
	return r
}

func subscription() tv.Subscription {
	return tv.Subscription{Preferred: "a", Resolutions: tv.Resolutions{tv.ResolutionHD}, DynamicRange: tv.AllDynamicRanges, Path: "Some Show", Identifier: tv.IdentifierEpcode,
		WarnConflicts: true}
}

// codes summarises a series' episodes as "code:status" with an orphan marker, in listing order.
func codes(t *testing.T, st store.Store, seriesID int64) []string {
	t.Helper()
	eps, err := st.ListEpisodes(context.Background(), store.EpisodeFilter{SeriesID: &seriesID})
	if err != nil {
		t.Fatalf("ListEpisodes: %v", err)
	}
	var out []string
	for _, e := range eps {
		s := fmt.Sprintf("%s:%s", e.Code(), e.Status)
		if e.Orphaned {
			s += ":orphan"
		}
		out = append(out, s)
	}
	return out
}

func testSeriesRefresh(t *testing.T, name string, new backendFunc) {
	st := open(t, name, new)
	ctx := context.Background()

	id, err := st.AddSeries(ctx, subscription(), refresh("Some Show",
		epSpec{"1", 1, 1, tv.StatusIgnore},
		epSpec{"2", 1, 2, tv.StatusNone},
		epSpec{"3", 1, 3, tv.StatusNone},
		epSpec{"4", 1, 4, tv.StatusNone},
		epSpec{"5", 1, 5, tv.StatusNone},
	))
	if err != nil {
		t.Fatalf("AddSeries: %v", err)
	}
	if got, want := fmt.Sprint(codes(t, st, id)), "[s01e01:ignore s01e02:none s01e03:none s01e04:none s01e05:none]"; got != want {
		t.Fatalf("after add: %s, want %s", got, want)
	}

	// Give episodes local state that the refresh must preserve.
	eps, _ := st.ListEpisodes(ctx, store.EpisodeFilter{SeriesID: &id})
	if err := st.SetEpisodeStatus(ctx, []int64{eps[1].ID, eps[2].ID}, tv.StatusHave); err != nil {
		t.Fatalf("SetEpisodeStatus: %v", err)
	}

	// The provider renames the show, swaps episodes 1 and 2, drops 3 (which we have) and
	// moves 4 into its slot, drops 5 (which we don't have), and adds a new episode.
	plan, err := st.ApplyRefresh(ctx, id, refresh("Some Show (2020)",
		epSpec{"1", 1, 2, tv.StatusNeed},
		epSpec{"2", 1, 1, tv.StatusNeed},
		epSpec{"4", 1, 3, tv.StatusNeed},
		epSpec{"9", 1, 6, tv.StatusNeed},
	))
	if err != nil {
		t.Fatalf("ApplyRefresh: %v", err)
	}
	// The swap keeps each episode's status, the vanished one we have is orphaned and shares
	// its code with the episode that took its slot, and the one we never wanted is gone.
	// Initial status applies only to the new episode.
	want := "[s01e01:have s01e02:ignore s01e03:none s01e03:have:orphan s01e06:need]"
	if got := fmt.Sprint(codes(t, st, id)); got != want {
		t.Errorf("after refresh: %s, want %s", got, want)
	}
	if len(plan.Update) != 3 || len(plan.Insert) != 1 || len(plan.Orphan) != 1 || len(plan.Delete) != 1 {
		t.Errorf("plan = %d updates, %d inserts, %d orphans, %d deletes; want 3, 1, 1, 1",
			len(plan.Update), len(plan.Insert), len(plan.Orphan), len(plan.Delete))
	}

	sr, err := st.Series(ctx, id)
	if err != nil {
		t.Fatalf("Series: %v", err)
	}
	// The name follows the provider. The path must not, or every stored filename would point
	// into a directory the series no longer uses.
	if sr.Name != "Some Show (2020)" || sr.Path != "Some Show" {
		t.Errorf("series name %q path %q, want the new name and the original path", sr.Name, sr.Path)
	}
	if sr.Providers["a"] != "100" || sr.RefreshedAt == nil || len(sr.Genres) != 1 {
		t.Errorf("series = %+v", sr)
	}

	// The orphan comes back when its id does, and takes its slot back in the same refresh
	// that moves the other episode out of it.
	if _, err := st.ApplyRefresh(ctx, id, refresh("Some Show (2020)",
		epSpec{"1", 1, 2, tv.StatusNone},
		epSpec{"2", 1, 1, tv.StatusNone},
		epSpec{"3", 1, 3, tv.StatusNone},
		epSpec{"4", 1, 4, tv.StatusNone},
		epSpec{"9", 1, 6, tv.StatusNone},
	)); err != nil {
		t.Fatalf("second ApplyRefresh: %v", err)
	}
	if got, want := fmt.Sprint(codes(t, st, id)), "[s01e01:have s01e02:ignore s01e03:have s01e04:none s01e06:need]"; got != want {
		t.Errorf("after second refresh: %s, want %s", got, want)
	}
}

func testRefreshRefusals(t *testing.T, name string, new backendFunc) {
	st := open(t, name, new)
	ctx := context.Background()

	id, err := st.AddSeries(ctx, subscription(), refresh("Some Show", epSpec{"1", 1, 1, tv.StatusNone}))
	if err != nil {
		t.Fatalf("AddSeries: %v", err)
	}

	// The same provider id under a second subscription fails, names the owner, and leaves no
	// half-added series behind.
	_, err = st.AddSeries(ctx, subscription(), refresh("Same Show", epSpec{"1", 1, 1, tv.StatusNone}))
	var claimed *store.ProviderIDClaimedError
	if !errors.As(err, &claimed) || claimed.SeriesID != id || !errors.Is(err, store.ErrProviderIDClaimed) {
		t.Errorf("second AddSeries = %v, want a claimed-id error naming series %d", err, id)
	}
	if all, _ := st.ListSeries(ctx); len(all) != 1 {
		t.Errorf("%d series after a refused add, want 1", len(all))
	}

	// A refresh without the preferred provider would orphan every episode, so it's refused
	// and nothing changes.
	partial := refresh("Renamed")
	partial.Sources[0].Provider = "b"
	if _, err := st.ApplyRefresh(ctx, id, partial); !errors.Is(err, store.ErrPreferredMissing) {
		t.Errorf("refresh without the preferred provider = %v, want ErrPreferredMissing", err)
	}

	// A refresh built around another provider has the wrong numbering, even if it includes
	// the preferred one.
	stale := refresh("Renamed")
	stale.Preferred = "b"
	stale.Sources = append(stale.Sources, tv.SeriesSource{Provider: "b", ID: "200", Info: tv.SeriesInfo{Name: "Renamed"}})
	if _, err := st.ApplyRefresh(ctx, id, stale); !errors.Is(err, store.ErrPreferredChanged) {
		t.Errorf("refresh built for another provider = %v, want ErrPreferredChanged", err)
	}

	// A switch decided against a preferred provider that has since changed lost a race with
	// another switch, and mustn't override it.
	switched := stale
	if _, err := st.SwitchPreferred(ctx, id, "c", switched); !errors.Is(err, store.ErrPreferredChanged) {
		t.Errorf("switch from the wrong provider = %v, want ErrPreferredChanged", err)
	}
	if sr, _ := st.Series(ctx, id); sr.Name != "Some Show" {
		t.Errorf("refused refresh renamed the series to %q", sr.Name)
	}

	// Setting statuses is all or nothing.
	eps, _ := st.ListEpisodes(ctx, store.EpisodeFilter{SeriesID: &id})
	if err := st.SetEpisodeStatus(ctx, []int64{eps[0].ID, 99999}, tv.StatusHave); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("SetEpisodeStatus with a bad id = %v, want ErrNotFound", err)
	}
	if e, _ := st.Episode(ctx, eps[0].ID); e.Status != tv.StatusNone {
		t.Errorf("status changed to %v despite the failure", e.Status)
	}

	if _, err := st.RemoveSeries(ctx, id); err != nil {
		t.Fatalf("RemoveSeries: %v", err)
	}
	if left, _ := st.ListEpisodes(ctx, store.EpisodeFilter{}); len(left) != 0 {
		t.Errorf("%d episodes outlived their series", len(left))
	}
	if _, err := st.Series(ctx, id); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("Series after removal = %v, want ErrNotFound", err)
	}
}

// A convergence loser that was already orphaned must give up the provider ids its survivor now
// holds. If it kept them, every later refresh would converge the two rows again, and once the
// survivor's status ranked lower the stale orphan would take the episode back.
func testConvergedOrphanReleasesIDs(t *testing.T, name string, new backendFunc) {
	st := open(t, name, new)
	ctx := context.Background()

	group := func(members ...tv.ProviderEpisode) tv.EpisodeGroup {
		return tv.EpisodeGroup{Members: members, Status: tv.StatusNeed}
	}
	a := func(id string, ep int) tv.ProviderEpisode {
		return tv.ProviderEpisode{Provider: "a", ProviderID: id, Season: 1, Episode: ep}
	}
	b := tv.ProviderEpisode{Provider: "b", ProviderID: "X", Season: 1, Episode: 2}
	both := func(groups ...tv.EpisodeGroup) tv.SeriesRefresh {
		return tv.SeriesRefresh{
			Preferred: "a",
			Sources: []tv.SeriesSource{
				{Provider: "a", ID: "100", Info: tv.SeriesInfo{Name: "Show"}},
				{Provider: "b", ID: "200", Info: tv.SeriesInfo{Name: "Show"}},
			},
			Episodes: tv.ReconciledSet{Groups: groups},
		}
	}

	id, err := st.AddSeries(ctx, subscription(), both(group(a("P1", 1), b)))
	if err != nil {
		t.Fatalf("AddSeries: %v", err)
	}
	eps, _ := st.ListEpisodes(ctx, store.EpisodeFilter{SeriesID: &id})
	if err := st.SetEpisodeStatus(ctx, []int64{eps[0].ID}, tv.StatusIgnore); err != nil {
		t.Fatal(err)
	}

	steps := []tv.SeriesRefresh{
		// The providers stop agreeing: the first row is orphaned and a new one inserted.
		both(group(a("P2", 2)), group(b)),
		// They agree again, so the orphan and the new row converge, and the new row wins.
		both(group(a("P2", 2), b)),
	}
	for i, r := range steps {
		if _, err := st.ApplyRefresh(ctx, id, r); err != nil {
			t.Fatalf("refresh %d: %v", i+1, err)
		}
	}

	// Demote the survivor below the orphan, then refresh the same data again.
	live := false
	eps, _ = st.ListEpisodes(ctx, store.EpisodeFilter{SeriesID: &id, Orphaned: &live})
	if err := st.SetEpisodeStatus(ctx, []int64{eps[0].ID}, tv.StatusNone); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ApplyRefresh(ctx, id, both(group(a("P2", 2), b))); err != nil {
		t.Fatalf("final refresh: %v", err)
	}
	if got, want := fmt.Sprint(codes(t, st, id)), "[s01e01:ignore:orphan s01e02:none]"; got != want {
		t.Errorf("episodes = %s, want %s", got, want)
	}
}

func testProviderRepointRefused(t *testing.T, name string, new backendFunc) {
	st := open(t, name, new)
	ctx := context.Background()
	id, err := st.AddSeries(ctx, subscription(), refresh("Some Show", epSpec{"1", 1, 1, tv.StatusNone}))
	if err != nil {
		t.Fatalf("AddSeries: %v", err)
	}
	r := refresh("Some Show", epSpec{"1", 1, 1, tv.StatusNone})
	r.Sources[0].ID = "101"
	if _, err := st.ApplyRefresh(ctx, id, r); !errors.Is(err, store.ErrProviderRepointed) {
		t.Errorf("refresh with a different provider id = %v, want ErrProviderRepointed", err)
	}
	if sr, _ := st.Series(ctx, id); sr.Providers["a"] != "100" {
		t.Errorf("provider id is now %q", sr.Providers["a"])
	}
}

// A directory belongs to one series, compared without case, whether set on add or later.
func testPathInUse(t *testing.T, name string, new backendFunc) {
	st := open(t, name, new)
	ctx := context.Background()
	first, err := st.AddSeries(ctx, subscription(), refresh("Some Show", epSpec{"1", 1, 1, tv.StatusNone}))
	if err != nil {
		t.Fatalf("AddSeries: %v", err)
	}
	other := refresh("Other Show", epSpec{"2", 1, 1, tv.StatusNone})
	other.Sources[0].ID = "200"
	sub := subscription()
	sub.Path = "SOME SHOW"
	var inUse *store.PathInUseError
	if _, err := st.AddSeries(ctx, sub, other); !errors.As(err, &inUse) || inUse.SeriesID != first {
		t.Errorf("AddSeries with a taken path = %v, want PathInUseError naming %d", err, first)
	}

	sub.Path = "Other Show"
	second, err := st.AddSeries(ctx, sub, other)
	if err != nil {
		t.Fatalf("AddSeries: %v", err)
	}
	sub.Path = "some show"
	if err := st.UpdateSubscription(ctx, second, sub); !errors.Is(err, store.ErrPathInUse) {
		t.Errorf("UpdateSubscription to a taken path = %v, want ErrPathInUse", err)
	}
	// Keeping its own path, in any case, is not a collision.
	sub.Path = "OTHER SHOW"
	if err := st.UpdateSubscription(ctx, second, sub); err != nil {
		t.Errorf("UpdateSubscription keeping its own path: %v", err)
	}
}

// The audio preference is JSON in a column of its own, and the original language arrives with
// a refresh; both sit in the shared series column order, which a slip would silently scramble.
func testSeriesAudio(t *testing.T, name string, new backendFunc) {
	st := open(t, name, new)
	ctx := context.Background()

	sub := subscription()
	sub.Audio = []string{"en", "original"}
	r := refresh("Some Show", epSpec{"1", 1, 1, tv.StatusNone})
	r.Sources[0].Info.OriginalLanguage = "jpn"
	id, err := st.AddSeries(ctx, sub, r)
	if err != nil {
		t.Fatal(err)
	}
	s, err := st.Series(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(s.Audio, sub.Audio) || s.OriginalLanguage != "jpn" || s.SearchString != sub.SearchString {
		t.Fatalf("after add: audio %v, original %q", s.Audio, s.OriginalLanguage)
	}

	sub.Audio = nil
	if err := st.UpdateSubscription(ctx, id, sub); err != nil {
		t.Fatal(err)
	}
	if s, err = st.Series(ctx, id); err != nil || s.Audio != nil || s.OriginalLanguage != "jpn" {
		t.Fatalf("after clearing: audio %v, original %q, %v", s.Audio, s.OriginalLanguage, err)
	}
}

// A series' images are one of each kind, replaced in place, and go with the series.
func testSeriesImages(t *testing.T, name string, new backendFunc) {
	st := open(t, name, new)
	ctx := context.Background()
	id, err := st.AddSeries(ctx, subscription(), refresh("Some Show"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.SeriesImage(ctx, id, store.ImageBanner); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("SeriesImage before any = %v, want ErrNotFound", err)
	}
	for _, img := range []store.SeriesImage{
		{Kind: store.ImagePoster, URL: "https://example.com/p1.jpg", Data: []byte("p1")},
		{Kind: store.ImagePoster, URL: "https://example.com/p2.jpg", Data: []byte("p2")},
		{Kind: store.ImageBanner, URL: "https://example.com/b.jpg", Data: []byte("b")},
	} {
		if err := st.SetSeriesImage(ctx, id, img); err != nil {
			t.Fatal(err)
		}
	}
	urls, err := st.SeriesImageURLs(ctx, id)
	if err != nil || len(urls) != 2 || urls[store.ImagePoster] != "https://example.com/p2.jpg" {
		t.Errorf("SeriesImageURLs = %v, %v, want the replaced poster and the banner", urls, err)
	}
	img, err := st.SeriesImage(ctx, id, store.ImagePoster)
	if err != nil || string(img.Data) != "p2" || img.FetchedAt.IsZero() {
		t.Errorf("SeriesImage = %+v, %v, want the replacement", img, err)
	}
	// The hash names the image's content, so it changed with the replacement, and the list of
	// series with a poster carries the same one.
	posters, err := st.SeriesWithImage(ctx, store.ImagePoster)
	if err != nil || img.Hash == "" || posters[id] != img.Hash {
		t.Errorf("SeriesWithImage = %v, %v, want %q for series %d", posters, err, img.Hash, id)
	}
	if banner, _ := st.SeriesImage(ctx, id, store.ImageBanner); banner == nil || banner.Hash == img.Hash {
		t.Errorf("banner and poster share a hash (%q) though their bytes differ", img.Hash)
	}
	if _, err := st.RemoveSeries(ctx, id); err != nil {
		t.Fatal(err)
	}
	if urls, _ := st.SeriesImageURLs(ctx, id); len(urls) != 0 {
		t.Errorf("images outlived their series: %v", urls)
	}
}

// Counts come back for every series in one read, and count what the CLI's wanted filter does.
func testSeriesEpisodeCounts(t *testing.T, name string, new backendFunc) {
	st := open(t, name, new)
	ctx := context.Background()

	first, err := st.AddSeries(ctx, subscription(), refresh("First",
		epSpec{"1", 1, 1, tv.StatusHave}, epSpec{"2", 1, 2, tv.StatusHave}, epSpec{"3", 1, 3, tv.StatusNeed},
		epSpec{"4", 1, 4, tv.StatusNeedForced}, epSpec{"5", 1, 5, tv.StatusIgnore}, epSpec{"6", 1, 6, tv.StatusNone}))
	if err != nil {
		t.Fatal(err)
	}
	other := refresh("Second", epSpec{"1", 1, 1, tv.StatusNeed})
	other.Sources[0].ID = "200"
	sub := subscription()
	sub.Path = "Second"
	second, err := st.AddSeries(ctx, sub, other)
	if err != nil {
		t.Fatal(err)
	}

	got, err := st.SeriesEpisodeCounts(ctx)
	if err != nil {
		t.Fatal(err)
	}
	want := map[int64]store.EpisodeCounts{first: {Have: 2, Wanted: 2}, second: {Have: 0, Wanted: 1}}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("counts %v, want %v", got, want)
	}
}

// Alternative titles are every provider's, tidied, and a refresh replaces them: one a
// provider drops is gone.
func testSeriesAltTitles(t *testing.T, name string, new backendFunc) {
	st := open(t, name, new)
	ctx := context.Background()
	withAlts := func(a, b []tv.AltTitle) tv.SeriesRefresh {
		r := refresh("Dark Matter (2024)")
		r.Sources[0].Info.AltTitles = a
		r.Sources = append(r.Sources, tv.SeriesSource{Provider: "b", ID: "7",
			Info: tv.SeriesInfo{Name: "Dark Matter", AltTitles: b}})
		return r
	}
	// The second provider knows Materia oscura's language, which the first didn't say.
	id, err := st.AddSeries(ctx, subscription(), withAlts(
		[]tv.AltTitle{{Name: "Dark Matter - Der Zeitenläufer", Language: "deu"}, {Name: " dark matter (2024) "}, {Name: "Materia oscura"}},
		[]tv.AltTitle{{Name: "materia oscura", Language: "spa"}, {Name: "Mroczna materia"}}))
	if err != nil {
		t.Fatal(err)
	}
	alts := func() string {
		t.Helper()
		s, err := st.Series(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return fmt.Sprint(s.AltTitles)
	}
	if got := alts(); got != "[{Dark Matter - Der Zeitenläufer deu} {Materia oscura spa} {Mroczna materia }]" {
		t.Errorf("after add: %s, want both providers', without the name or repeats", got)
	}
	if _, err := st.ApplyRefresh(ctx, id, withAlts([]tv.AltTitle{{Name: "Mroczna materia"}}, nil)); err != nil {
		t.Fatal(err)
	}
	if got := alts(); got != "[{Mroczna materia }]" {
		t.Errorf("after refresh: %s, want only what the providers list now", got)
	}
}

// A series keeps the orderings its preferred provider published, so its page can offer them
// without asking. A refresh that brings none leaves them alone, since the provider may only
// have failed to say, and switching provider replaces them even with none, since the old
// provider's slugs mean nothing to the new one.
func testSeriesOrderings(t *testing.T, name string, new backendFunc) {
	st := open(t, name, new)
	ctx := context.Background()
	aired := []tv.Ordering{{Slug: "official", Name: "Aired", IsDefault: true}, {Slug: "dvd", Name: "DVD"}}
	withOrderings := func(a, b []tv.Ordering) tv.SeriesRefresh {
		r := refresh("Some Show")
		r.Sources[0].Info.Orderings = a
		r.Sources = append(r.Sources, tv.SeriesSource{Provider: "b", ID: "7", Info: tv.SeriesInfo{Name: "Some Show", Orderings: b}})
		return r
	}
	orderings := func(id int64) string {
		t.Helper()
		s, err := st.Series(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return fmt.Sprint(s.Orderings)
	}

	// Only the preferred provider's are kept.
	id, err := st.AddSeries(ctx, subscription(), withOrderings(aired, []tv.Ordering{{Slug: "default", IsDefault: true}}))
	if err != nil {
		t.Fatal(err)
	}
	want := fmt.Sprint(aired)
	if got := orderings(id); got != want {
		t.Errorf("after add: %s, want the preferred provider's: %s", got, want)
	}
	if _, err := st.ApplyRefresh(ctx, id, withOrderings(nil, nil)); err != nil {
		t.Fatal(err)
	}
	if got := orderings(id); got != want {
		t.Errorf("after a refresh that brought none: %s, want them kept", got)
	}
	absolute := []tv.Ordering{{Slug: "absolute", Name: "Absolute"}}
	if _, err := st.ApplyRefresh(ctx, id, withOrderings(absolute, nil)); err != nil {
		t.Fatal(err)
	}
	if got := orderings(id); got != fmt.Sprint(absolute) {
		t.Errorf("after a refresh that brought some: %s, want them replaced", got)
	}

	// The provider it switches to didn't say, which doesn't carry the old provider's over.
	switched := withOrderings(absolute, nil)
	switched.Preferred = "b"
	if _, err := st.SwitchPreferred(ctx, id, "a", switched); err != nil {
		t.Fatal(err)
	}
	if got := orderings(id); got != "[]" {
		t.Errorf("after switching to a provider that listed none: %s, want none", got)
	}
}

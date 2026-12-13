package library

import (
	"context"
	"slices"
	"testing"

	"go.urandom.ca/stagehand/internal/provider"
	"go.urandom.ca/stagehand/internal/store"
)

// orderedShow is a series whose third episode is s02e01 in the default ordering and s01e03 in
// absolute order, so the stored codes say which ordering a refresh was fetched in.
func orderedShow(fp *fakeProvider) {
	ep := func(id string, season, episode int) provider.Episode {
		return provider.Episode{ID: id, Season: season, Episode: episode, Airdate: "2026-01-0" + id}
	}
	fp.series["1"] = &provider.Series{ID: "1", Name: "Some Show", Episodes: []provider.Episode{
		ep("1", 1, 1), ep("2", 1, 2), ep("3", 2, 1)}}
	fp.ordered = map[string]map[string]*provider.Series{"absolute": {"1": {ID: "1", Name: "Some Show",
		Episodes: []provider.Episode{ep("1", 1, 1), ep("2", 1, 2), ep("3", 1, 3)}}}}
}

// held makes the provider's next fetch in the given ordering wait, returning a channel that's
// closed once it's waiting and the function that lets it go.
func held(fp *fakeProvider, ordering string) (waiting <-chan struct{}, release func()) {
	w, r := make(chan struct{}), make(chan struct{})
	once := false
	fp.hold = func(o string) {
		if o != ordering || once {
			return
		}
		once = true
		close(w)
		<-r
	}
	return w, func() { close(r) }
}

// setOrdering changes the series' ordering in the store, as a switch saves it (or a failed
// one puts it back).
func setOrdering(t *testing.T, st store.Store, id int64, ordering string) {
	t.Helper()
	ctx := context.Background()
	s, err := st.Series(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	s.Subscription.Ordering = ordering
	if err := st.UpdateSubscription(ctx, id, s.Subscription); err != nil {
		t.Fatal(err)
	}
}

func codes(t *testing.T, st store.Store, id int64) []string {
	t.Helper()
	ctx := context.Background()
	eps, err := st.ListEpisodes(ctx, store.EpisodeFilter{SeriesID: &id})
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range eps {
		out = append(out, e.Code())
	}
	return out
}

// A switch that joins a refresh fetched in the old ordering ends with the episodes numbered by
// the new one: the store refuses the stale refresh, which is fetched again in the new ordering.
// The second Refresh is the switch's, which joins the one running, as SwitchOrdering's does.
func TestSwitchJoiningAStaleRefresh(t *testing.T) {
	lib, fp, st := setup(t)
	ctx := context.Background()
	orderedShow(fp)
	id, err := lib.Add(AddRequest{Provider: "fake", ID: "1"}).Value(ctx)
	if err != nil {
		t.Fatal(err)
	}
	fp.asked = nil

	waiting, release := held(fp, "")
	first := lib.Refresh(id)
	<-waiting
	setOrdering(t, st, id, "absolute")
	joined := lib.Refresh(id)
	if joined.Handle != first.Handle {
		t.Fatal("the switch's refresh didn't join the one running")
	}
	release()
	if _, err := joined.Value(ctx); err != nil {
		t.Fatal(err)
	}
	if got, want := codes(t, st, id), []string{"s01e01", "s01e02", "s01e03"}; !slices.Equal(got, want) {
		t.Errorf("episodes %q, want them in absolute order %q", got, want)
	}
	if want := []string{"", "absolute"}; !slices.Equal(fp.asked, want) {
		t.Errorf("fetched in %q, want the old ordering then the new", fp.asked)
	}
}

// A refresh fetched in an ordering a failed switch has since abandoned (the switch's own
// refresh failed and the old ordering was put back) is refused too, and fetched again in the
// ordering that was restored. Refresh-all stands in for any refresh the switch didn't start:
// the daily sync, or the CLI in another process.
func TestRefreshForAnAbandonedOrdering(t *testing.T) {
	lib, fp, st := setup(t)
	ctx := context.Background()
	orderedShow(fp)
	id, err := lib.Add(AddRequest{Provider: "fake", ID: "1"}).Value(ctx)
	if err != nil {
		t.Fatal(err)
	}
	fp.asked = nil

	setOrdering(t, st, id, "absolute")
	waiting, release := held(fp, "absolute")
	all := lib.RefreshAll()
	<-waiting
	setOrdering(t, st, id, "")
	release()
	if err := wait(t, all); err != nil {
		t.Fatal(err)
	}
	if got, want := codes(t, st, id), []string{"s01e01", "s01e02", "s02e01"}; !slices.Equal(got, want) {
		t.Errorf("episodes %q, want them in the restored default ordering %q", got, want)
	}
	if want := []string{"absolute", ""}; !slices.Equal(fp.asked, want) {
		t.Errorf("fetched in %q, want the abandoned ordering then the restored one", fp.asked)
	}
}

package library

import (
	"context"
	"errors"
	"testing"
	"time"

	"go.urandom.ca/stagehand/internal/provider"
	"go.urandom.ca/stagehand/internal/store"
	"go.urandom.ca/stagehand/internal/task"
	"go.urandom.ca/stagehand/internal/tv"
)

// The watermark rules: a provider that can't say what changed gets everything refreshed and a
// watermark made up with overlap, one that can gets only its subscribed series refreshed and
// its own watermark, and a sync that doesn't finish moves nothing but the attempt time.
func TestSyncWatermarks(t *testing.T) {
	st := newStore(t)
	fp := &fakeProvider{name: "fake", series: map[string]*provider.Series{}, broken: map[string]bool{}}
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	lib := New(st, fakeProviders{fp}, task.NewRegistry(context.Background()),
		Options{Separator: "_", Now: func() time.Time { return now }})
	ctx := context.Background()
	fp.series["1"] = show("1", "One")
	fp.series["2"] = show("2", "Two")
	for _, id := range []string{"1", "2"} {
		if _, err := lib.Add(AddRequest{Provider: "fake", ID: id}).Value(ctx); err != nil {
			t.Fatal(err)
		}
	}
	sync := func() SyncResult {
		t.Helper()
		res, err := lib.Sync().Value(ctx)
		if err != nil {
			t.Fatalf("Sync: %v", err)
		}
		return res
	}
	state := func() store.ProviderState {
		t.Helper()
		s, err := st.ProviderState(ctx, "fake")
		if err != nil {
			t.Fatal(err)
		}
		return s
	}

	// Never synced: the provider is asked from the zero time and says it can't tell.
	fp.changed = func(since time.Time) ([]string, time.Time, error) {
		return nil, time.Time{}, provider.ErrFullRefreshRequired
	}
	fetches := fp.fetches
	res := sync()
	if p := res.Providers[0]; !p.Full || p.Changed != 2 || p.Error != "" || fp.fetches-fetches != 2 {
		t.Errorf("full sync: %+v after %d fetches, want both series refreshed", p, fp.fetches-fetches)
	}
	if s := state(); !s.Watermark.Equal(now.Add(-fullRefreshOverlap)) || !s.LastSuccess.Equal(now) || !s.LastAttempt.Equal(now) {
		t.Errorf("after a full sync: %+v", s)
	}

	// Now it can say. Only the subscribed series it names is refreshed, and its watermark is
	// taken as given.
	now = now.Add(6 * time.Hour)
	mark := now.Add(-time.Minute)
	fp.changed = func(since time.Time) ([]string, time.Time, error) { return []string{"2", "999"}, mark, nil }
	fetches = fp.fetches
	res = sync()
	if p := res.Providers[0]; p.Full || p.Changed != 1 || fp.fetches-fetches != 1 {
		t.Errorf("incremental sync: %+v after %d fetches, want series 2 alone", p, fp.fetches-fetches)
	}
	if got := fp.sinces[len(fp.sinces)-1]; !got.Equal(now.Add(-6*time.Hour - fullRefreshOverlap)) {
		t.Errorf("asked since %v, want the stored watermark", got)
	}
	if s := state(); !s.Watermark.Equal(mark) || !s.LastSuccess.Equal(now) {
		t.Errorf("after an incremental sync: %+v", s)
	}

	// One of two flagged series fails. The other is still refreshed, but the watermark and
	// success time stay put, so the next sync looks at the same window.
	before := state()
	now = now.Add(4 * time.Hour)
	fp.broken["2"] = true
	fp.changed = func(since time.Time) ([]string, time.Time, error) { return []string{"1", "2"}, now, nil }
	fetches = fp.fetches
	res = sync()
	if p := res.Providers[0]; len(p.Failed) != 1 || p.Failed[0] != "Two" || fp.fetches-fetches != 2 || res.Err() == nil {
		t.Errorf("partial sync: %+v after %d fetches, err %v", p, fp.fetches-fetches, res.Err())
	}
	if s := state(); !s.Watermark.Equal(before.Watermark) || !s.LastSuccess.Equal(before.LastSuccess) || !s.LastAttempt.Equal(now) {
		t.Errorf("after a partial sync: %+v, want only the attempt moved from %+v", s, before)
	}

	// The change feed itself fails: nothing is refreshed, and again only the attempt moves.
	now = now.Add(4 * time.Hour)
	fp.changed = func(since time.Time) ([]string, time.Time, error) { return nil, time.Time{}, errors.New("down") }
	fetches = fp.fetches
	res = sync()
	if fp.fetches != fetches || res.Err() == nil {
		t.Errorf("failed feed: %d fetches, err %v", fp.fetches-fetches, res.Err())
	}
	if s := state(); !s.Watermark.Equal(before.Watermark) || !s.LastAttempt.Equal(now) {
		t.Errorf("after a failed feed: %+v", s)
	}
}

// Promotion after a sync is what wants an episode a provider announced after it aired.
func TestSyncThenPromote(t *testing.T) {
	st := newStore(t)
	fp := &fakeProvider{name: "fake", series: map[string]*provider.Series{}}
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	lib := New(st, fakeProviders{fp}, task.NewRegistry(context.Background()),
		Options{Separator: "_", Now: func() time.Time { return now }})
	ctx := context.Background()
	fp.series["1"] = show("1", "One")
	id, err := lib.Add(AddRequest{Provider: "fake", ID: "1"}).Value(ctx)
	if err != nil {
		t.Fatal(err)
	}
	fp.series["1"].Episodes = append(fp.series["1"].Episodes,
		provider.Episode{ID: "1-5", Season: 1, Episode: 5, Airdate: "2026-05-30"})
	fp.changed = func(since time.Time) ([]string, time.Time, error) { return []string{"1"}, now, nil }
	if _, err := lib.Sync().Value(ctx); err != nil {
		t.Fatal(err)
	}
	if n, err := lib.Promote(ctx, 14*24*time.Hour); err != nil || n != 1 {
		t.Fatalf("Promote = %d, %v", n, err)
	}
	eps, _ := st.ListEpisodes(ctx, store.EpisodeFilter{SeriesID: &id, Statuses: []tv.Status{tv.StatusNeed}})
	if len(eps) != 1 || eps[0].Code() != "s01e05" {
		t.Errorf("wanted after sync: %v, want s01e05", eps)
	}
}

// A refresh carries on without a secondary provider that fails, but if that provider flagged
// the series, its change wasn't seen, so its watermark has to stay. A series the preferred
// provider no longer knows can never refresh, and mustn't hold anything back.
func TestSyncAcrossProviders(t *testing.T) {
	st := newStore(t)
	ctx := context.Background()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	a := &fakeProvider{name: "a", series: map[string]*provider.Series{"1": show("1", "Show")}, broken: map[string]bool{}}
	a.series["1"].Refs = map[tv.RefKind]string{"b": "x"}
	b := &fakeProvider{name: "b", series: map[string]*provider.Series{"x": show("x", "Show")}, broken: map[string]bool{}}
	lib := New(st, fakeProviders{a, b}, task.NewRegistry(ctx), Options{Separator: "_", Now: func() time.Time { return now }})
	if _, err := lib.Add(AddRequest{Provider: "a", ID: "1"}).Value(ctx); err != nil {
		t.Fatal(err)
	}
	mark := func(p *fakeProvider) time.Time {
		t.Helper()
		s, err := st.ProviderState(ctx, p.name)
		if err != nil {
			t.Fatal(err)
		}
		return s.Watermark
	}
	feed := func(p *fakeProvider, ids ...string) {
		p.changed = func(time.Time) ([]string, time.Time, error) { return ids, now, nil }
	}
	run := func() SyncResult {
		t.Helper()
		res, err := lib.Sync().Value(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return res
	}

	feed(a)
	feed(b)
	run()
	start := now

	// b flags its series, and b is down. The refresh succeeds from a alone.
	now = now.Add(time.Hour)
	feed(a)
	feed(b, "x")
	b.broken["x"] = true
	res := run()
	if pb := res.Providers[1]; len(pb.Failed) != 1 || res.Err() == nil {
		t.Errorf("b down: %+v, err %v, want the series failed for b", pb, res.Err())
	}
	if !mark(b).Equal(start) || !mark(a).Equal(now) {
		t.Errorf("b down: watermarks a=%v b=%v, want a moved and b held at %v", mark(a), mark(b), start)
	}

	// a, the preferred provider, no longer knows the series. Retrying can't help, so it's
	// skipped rather than failed.
	now = now.Add(time.Hour)
	b.broken["x"] = false
	delete(a.series, "1")
	feed(a, "1")
	feed(b)
	res = run()
	if pa := res.Providers[0]; len(pa.Skipped) != 1 || len(pa.Failed) != 0 || res.Err() != nil {
		t.Errorf("gone from a: %+v, err %v, want it skipped", pa, res.Err())
	}
	if !mark(a).Equal(now) || !mark(b).Equal(now) {
		t.Errorf("gone from a: watermarks a=%v b=%v, want both at %v", mark(a), mark(b), now)
	}
}

package library

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"go.urandom.ca/stagehand/internal/provider"
	"go.urandom.ca/stagehand/internal/reconcile"
	"go.urandom.ca/stagehand/internal/store"
	"go.urandom.ca/stagehand/internal/store/sqlite"
	"go.urandom.ca/stagehand/internal/task"
	"go.urandom.ca/stagehand/internal/tv"
)

// fakeProvider serves whatever series the test puts in it.
type fakeProvider struct {
	name   string
	series map[string]*provider.Series
	// err, when set, fails every fetch, as a provider that's down.
	err error
	// results is what every search returns, and searches counts them.
	results  []provider.SeriesSummary
	searches int
	// fetches counts calls to Series.
	fetches int
	// broken fails fetches of these ids.
	broken map[string]bool
	// changed answers ChangedSince, and sinces records what it was asked.
	changed func(since time.Time) ([]string, time.Time, error)
	sinces  []time.Time
	// ordered serves a series in an ordering other than the default, by ordering, then id.
	ordered map[string]map[string]*provider.Series
	// hold, when set, is called with the ordering before each fetch, which it may block.
	hold func(ordering string)
	// asked records the ordering of each fetch.
	mu    sync.Mutex
	asked []string
}

func (f *fakeProvider) Name() string { return f.name }
func (f *fakeProvider) Search(context.Context, string) ([]provider.SeriesSummary, error) {
	f.searches++
	return f.results, nil
}
func (f *fakeProvider) Orderings(context.Context, string) ([]provider.Ordering, error) {
	return nil, nil
}
func (f *fakeProvider) ChangedSince(_ context.Context, since time.Time) ([]string, time.Time, error) {
	f.sinces = append(f.sinces, since)
	if f.changed != nil {
		return f.changed(since)
	}
	return nil, time.Time{}, nil
}
func (f *fakeProvider) Series(_ context.Context, id, ordering string) (*provider.Series, error) {
	f.mu.Lock()
	f.asked = append(f.asked, ordering)
	f.mu.Unlock()
	if f.hold != nil {
		f.hold(ordering)
	}
	f.fetches++
	if f.err != nil {
		return nil, f.err
	}
	if f.broken[id] {
		return nil, fmt.Errorf("fake: %s is broken", id)
	}
	s, ok := f.series[id]
	if o, in := f.ordered[ordering][id]; in {
		s, ok = o, true
	}
	if !ok {
		return nil, provider.ErrNotFound
	}
	// A copy, so a test changing its fixture afterwards models the provider changing.
	c := *s
	return &c, nil
}

// fakeResolver is a provider that can look up IMDB ids.
type fakeResolver struct {
	*fakeProvider
	imdb map[string]string
}

func (f fakeResolver) Resolvable() []tv.RefKind { return []tv.RefKind{tv.RefKindIMDB} }
func (f fakeResolver) Resolve(_ context.Context, kind tv.RefKind, value string) (string, error) {
	if id, ok := f.imdb[value]; ok && kind == tv.RefKindIMDB {
		return id, nil
	}
	return "", provider.ErrNotFound
}

// fakeProviders are the enabled providers, in configured order.
type fakeProviders []provider.Provider

func (f fakeProviders) ByName(name string) (provider.Provider, error) {
	for _, p := range f {
		if p.Name() == name {
			return p, nil
		}
	}
	return nil, fmt.Errorf("no provider %q", name)
}

func (f fakeProviders) Names() []string {
	var names []string
	for _, p := range f {
		names = append(names, p.Name())
	}
	return names
}

func setup(t *testing.T) (*Library, *fakeProvider, store.Store) {
	t.Helper()
	st, err := sqlite.Open(sqlite.Options{Path: filepath.Join(t.TempDir(), "tv.db"),
		OpenOptions: store.OpenOptions{Migrate: true}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	fp := &fakeProvider{name: "fake", series: map[string]*provider.Series{}}
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	lib := New(st, fakeProviders{fp}, task.NewRegistry(context.Background()),
		Options{Separator: "_", Now: func() time.Time { return now }})
	return lib, fp, st
}

func show(id, name string) *provider.Series {
	return &provider.Series{ID: id, Name: name, Runtime: 30, Episodes: []provider.Episode{
		{ID: id + "-1", Season: 1, Episode: 1, Name: "Aired", Airdate: "2026-01-01"},
		{ID: id + "-2", Season: 1, Episode: 2, Name: "Future", Airdate: "2027-01-01"},
		{ID: id + "-3", Season: 1, Episode: 3, Name: "Undated"},
		{ID: id + "-s", Season: 0, Episode: 1, Name: "Aired special", Airdate: "2026-01-01"},
	}}
}

func wait(t *testing.T, h interface{ Wait(context.Context) error }) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return h.Wait(ctx)
}

// statuses lists a series' episodes as code:status in slot order.
func statuses(t *testing.T, st store.Store, id int64) string {
	t.Helper()
	eps, err := st.ListEpisodes(context.Background(), store.EpisodeFilter{SeriesID: &id})
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range eps {
		out = append(out, e.Code()+":"+e.Status.String())
	}
	return fmt.Sprint(out)
}

func TestAddAppliesCatalogue(t *testing.T) {
	lib, fp, st := setup(t)
	ctx := context.Background()
	fp.series["1"] = show("1", "Some Show: Part 2?")
	fp.series["2"] = show("2", "Other Show")

	// By default only what's still to come is wanted. Aired episodes are ignored, and
	// everything unaired or undated is left for promotion to decide later.
	id, err := lib.Add(AddRequest{Provider: "fake", ID: "1"}).Value(ctx)
	if err != nil {
		t.Fatalf("Add: %v", err)
	}
	s, err := st.Series(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := statuses(t, st, s.ID), "[s00e01:ignore s01e01:ignore s01e02:none s01e03:none]"; got != want {
		t.Errorf("default catalogue: %s, want %s", got, want)
	}
	if s.Path != "Some_Show_Part_2" || s.Resolutions.String() != "UHD,HD" || s.DynamicRange.String() != "DV,HDR10+,HDR,SDR" ||
		s.Identifier != tv.IdentifierEpcode {
		t.Errorf("subscription defaults: path %q resolutions %s dynamic range %s identifier %q", s.Path, s.Resolutions,
			s.DynamicRange, s.Identifier)
	}

	// The aired catalogue wants the back catalogue, specials aside.
	if err := wait(t, lib.Add(AddRequest{Provider: "fake", ID: "2", Catalogue: CatalogueAired})); err != nil {
		t.Fatalf("Add: %v", err)
	}
	s2, _ := st.SeriesByProviderID(ctx, "fake", "2")
	if got, want := statuses(t, st, s2.ID), "[s00e01:ignore s01e01:need s01e02:none s01e03:none]"; got != want {
		t.Errorf("aired catalogue: %s, want %s", got, want)
	}

	if err := wait(t, lib.Add(AddRequest{Provider: "fake", ID: "1"})); !errors.Is(err, ErrAlreadySubscribed) {
		t.Errorf("adding again = %v, want ErrAlreadySubscribed", err)
	}
}

// A refresh updates provider content and leaves local state and the directory alone.
func TestRefreshKeepsLocalState(t *testing.T) {
	lib, fp, st := setup(t)
	ctx := context.Background()
	fp.series["1"] = show("1", "Some Show")
	if err := wait(t, lib.Add(AddRequest{Provider: "fake", ID: "1"})); err != nil {
		t.Fatalf("Add: %v", err)
	}
	s, _ := st.SeriesByProviderID(ctx, "fake", "1")
	eps, _ := st.ListEpisodes(ctx, store.EpisodeFilter{SeriesID: &s.ID})
	if err := st.SetEpisodeStatus(ctx, []int64{eps[2].ID}, tv.StatusHave); err != nil { // s01e02
		t.Fatal(err)
	}

	fp.series["1"].Name = "Some Show (2024)"
	fp.series["1"].Episodes = append(fp.series["1"].Episodes, provider.Episode{ID: "1-4", Season: 1, Episode: 4, Airdate: "2026-01-01"})
	if err := wait(t, lib.RefreshAll()); err != nil {
		t.Fatalf("RefreshAll: %v", err)
	}

	s, _ = st.Series(ctx, s.ID)
	if s.Name != "Some Show (2024)" || s.Path != "Some_Show" {
		t.Errorf("after refresh: name %q path %q, want the new name and the original path", s.Name, s.Path)
	}
	// The new episode has aired, but a refresh never applies the catalogue: it starts
	// undecided like any new episode.
	if got, want := statuses(t, st, s.ID), "[s00e01:ignore s01e01:ignore s01e02:have s01e03:none s01e04:none]"; got != want {
		t.Errorf("after refresh: %s, want %s", got, want)
	}
}

func TestRefreshAllCarriesOn(t *testing.T) {
	lib, fp, st := setup(t)
	fp.series["1"] = show("1", "First")
	fp.series["2"] = show("2", "Second")
	for _, id := range []string{"1", "2"} {
		if err := wait(t, lib.Add(AddRequest{Provider: "fake", ID: id})); err != nil {
			t.Fatal(err)
		}
	}
	// The first series vanishes from the provider. The second must still refresh.
	delete(fp.series, "1")
	fp.series["2"].Name = "Second, renamed"
	if err := wait(t, lib.RefreshAll()); err == nil {
		t.Error("RefreshAll succeeded with a failing series")
	}
	s, _ := st.SeriesByProviderID(context.Background(), "fake", "2")
	if s.Name != "Second, renamed" {
		t.Errorf("second series wasn't refreshed after the first failed: %q", s.Name)
	}
}

func TestSeriesDir(t *testing.T) {
	for name, want := range map[string]string{
		"Dark Matter":                   "Dark_Matter",
		"Marvel's Agents: S.H.I.E.L.D.": "Marvels_Agents_S.H.I.E.L.D",
		"What If...?":                   "What_If",
		"AC/DC  Live":                   "AC_DC_Live",
		"  Spaced  ":                    "Spaced",
		"American Dad!":                 "American_Dad",
	} {
		if got := seriesDir(name, "_"); got != want {
			t.Errorf("seriesDir(%q) = %q, want %q", name, got, want)
		}
	}
}

// Only a collision earns a suffix: the start year first, then a number. Case doesn't make two
// names different, because it doesn't on a case-insensitive filesystem.
func TestAddDisambiguatesPath(t *testing.T) {
	lib, fp, st := setup(t)
	ctx := context.Background()
	add := func(id, name, started string) (string, error) {
		fp.series[id] = &provider.Series{ID: id, Name: name, Started: started}
		sid, err := lib.Add(AddRequest{Provider: "fake", ID: id}).Value(ctx)
		if err != nil {
			return "", err
		}
		s, err := st.Series(ctx, sid)
		if err != nil {
			t.Fatal(err)
		}
		return s.Path, nil
	}
	for _, tt := range []struct{ id, name, started, want string }{
		{"us", "The Office", "2005-03-24", "The_Office"},
		{"uk", "The Office", "2001-07-09", "The_Office_2001"},
		{"other", "the office", "2001-01-01", "the_office_2001_2"},
		{"undated", "The Office", "", "The_Office_2"},
	} {
		if got, err := add(tt.id, tt.name, tt.started); err != nil || got != tt.want {
			t.Errorf("%s: path %q, %v; want %q", tt.id, got, err, tt.want)
		}
	}

	// A path given explicitly is the user's choice, so a collision is refused, not adjusted.
	fp.series["explicit"] = &provider.Series{ID: "explicit", Name: "Anything"}
	_, err := lib.Add(AddRequest{Provider: "fake", ID: "explicit",
		Subscription: tv.Subscription{Path: "THE_OFFICE"}}).Value(ctx)
	if !errors.Is(err, store.ErrPathInUse) {
		t.Errorf("explicit colliding path = %v, want ErrPathInUse", err)
	}
}

// A refresh compares every provider, merges what they agree on, and flags what they don't. A
// secondary provider failing must leave the flags alone rather than clear them, because
// comparing the preferred provider with nothing finds no disagreement.
func TestRefreshReconcilesProviders(t *testing.T) {
	st, err := sqlite.Open(sqlite.Options{Path: filepath.Join(t.TempDir(), "tv.db"),
		OpenOptions: store.OpenOptions{Migrate: true}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	ctx := context.Background()
	a := &fakeProvider{name: "a", series: map[string]*provider.Series{"1": {ID: "1", Name: "Show", Refs: map[tv.RefKind]string{"b": "x"}, Episodes: []provider.Episode{
		{ID: "a1", Season: 1, Episode: 1, Name: "Pilot", Airdate: "2026-01-01"},
		{ID: "a2", Season: 1, Episode: 2, Name: "The Heist", Airdate: "2026-01-08"},
		{ID: "a3", Season: 1, Episode: 3, Name: "Aftermath", Airdate: "2026-01-15"},
	}}}}
	b := &fakeProvider{name: "b", series: map[string]*provider.Series{"x": {ID: "x", Name: "Show", Episodes: []provider.Episode{
		{ID: "b1", Season: 1, Episode: 1, Name: "Pilot", Overview: "From b.", Airdate: "2026-01-01"},
		{ID: "b2", Season: 2, Episode: 1, Name: "The Heist", Airdate: "2026-01-08"},
		{ID: "b3", Season: 1, Episode: 3, Name: "Aftermath", Airdate: "2026-01-15"},
	}}}}
	lib := New(st, fakeProviders{a, b}, task.NewRegistry(ctx), Options{Separator: "_"})

	id, err := lib.Add(AddRequest{Provider: "a", ID: "1"}).Value(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// conflicts renders the series as ratio, "acked" when acknowledged, and each episode's
	// code, flagged with * when conflicted, any claims recorded, and its overview.
	conflicts := func() string {
		t.Helper()
		s, err := st.Series(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		eps, err := st.ListEpisodes(ctx, store.EpisodeFilter{SeriesID: &id})
		if err != nil {
			t.Fatal(err)
		}
		claims, err := st.EpisodeClaims(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		out := fmt.Sprintf("%.2f", s.ConflictRatio)
		if s.ConflictAcked {
			out += " acked"
		}
		for _, e := range eps {
			flag := ""
			if e.Conflicted {
				flag = "*"
			}
			for _, c := range claims[e.ID] {
				flag += fmt.Sprintf("[%s:%s]", c.ProviderID, tv.FormatCode(c.Season, c.Episode))
			}
			out += fmt.Sprintf(" %s%s:%q", e.Code(), flag, e.Overview)
		}
		return out
	}
	refresh := func() {
		t.Helper()
		if err := wait(t, lib.Refresh(id)); err != nil {
			t.Fatalf("Refresh: %v", err)
		}
	}

	// Adding already found the series on b, by a's reference, and compared the two.
	// The claims include b's side, which has no slot of its own under a's numbering.
	disagree := `0.33 s01e01:"From b." s01e02*[a2:s01e02][b2:s02e01]:"" s01e03:""`
	if got := conflicts(); got != disagree {
		t.Errorf("providers disagreeing: %s, want %s", got, disagree)
	}

	// With b down, its cached copy stands in for it, so its overview survives. But a verdict
	// only comes from what the providers say now, so the old one stands, and so does the
	// user's acknowledgement.
	if err := st.AckConflicts(ctx, id, true); err != nil {
		t.Fatal(err)
	}
	b.err = errors.New("b is down")
	refresh()
	if got, want := conflicts(), "0.33 acked "+disagree[5:]; got != want {
		t.Errorf("secondary provider down: %s, want %s", got, want)
	}

	// b back and still disagreeing is the same conflict, so it stays acknowledged.
	b.err = nil
	refresh()
	if got, want := conflicts(), "0.33 acked "+disagree[5:]; got != want {
		t.Errorf("still disagreeing: %s, want %s", got, want)
	}

	// Once b agrees, the flag, the claims, the ratio and the acknowledgement all clear.
	b.series["x"].Episodes[1].Season, b.series["x"].Episodes[1].Episode = 1, 2
	refresh()
	if got, want := conflicts(), `0.00 s01e01:"From b." s01e02:"" s01e03:""`; got != want {
		t.Errorf("providers agreeing: %s, want %s", got, want)
	}

	// An episode the providers disagreed about that a then drops is orphaned, its status
	// being worth keeping. No provider lists it, so none disagrees about it any more.
	b.series["x"].Episodes[1].Season, b.series["x"].Episodes[1].Episode = 2, 1
	refresh()
	if got := conflicts(); got != disagree {
		t.Errorf("disagreeing again: %s, want %s", got, disagree)
	}
	a.series["1"].Episodes = slices.Delete(a.series["1"].Episodes, 1, 2)
	refresh()
	if got, want := conflicts(), `0.00 s01e01:"From b." s01e02:"" s01e03:""`; got != want {
		t.Errorf("conflicted episode orphaned: %s, want %s", got, want)
	}

	// The preferred provider failing fails the refresh, since it defines the numbering.
	a.err = errors.New("a is down")
	if err := wait(t, lib.Refresh(id)); err == nil {
		t.Error("refresh succeeded with the preferred provider down")
	}
}

// A group where one provider has two episodes can't be merged member by member, so each
// member becomes its own episode. A group with one member per provider stays whole.
func TestReconciledSetSplitsAmbiguousGroups(t *testing.T) {
	e := func(id string) *reconcile.Episode { return &reconcile.Episode{ProviderID: id} }
	a1, b1, b2, a2, b3 := e("a1"), e("b1"), e("b2"), e("a2"), e("b3")
	origin := map[*reconcile.Episode]tv.ProviderEpisode{}
	for p, eps := range map[string][]*reconcile.Episode{"a": {a1, a2}, "b": {b1, b2, b3}} {
		for _, ep := range eps {
			origin[ep] = tv.ProviderEpisode{Provider: p, ProviderID: ep.ProviderID}
		}
	}
	set := reconciledSet(reconcile.Result{
		Conflicts: []reconcile.Group{{Real: true, Members: []reconcile.Ref{{Provider: "a", Episode: a1}, {Provider: "b", Episode: b1}, {Provider: "b", Episode: b2}}}},
		Matches:   []reconcile.Group{{Members: []reconcile.Ref{{Provider: "a", Episode: a2}, {Provider: "b", Episode: b3}}}},
	}, origin)
	var got []string
	for _, g := range set.Groups {
		var ids []string
		for _, m := range g.Members {
			ids = append(ids, m.ProviderID)
		}
		got = append(got, fmt.Sprintf("%v:%v", ids, g.Conflicted))
	}
	if want := "[[a2 b3]:false [a1]:true [b1]:true [b2]:true]"; fmt.Sprint(got) != want {
		t.Errorf("groups %v, want %s", got, want)
	}
}

// flipStore changes a series' preferred provider just before the first refresh is applied, as
// a user would by changing it while the refresh was fetching.
type flipStore struct {
	store.Store
	to      string
	applied []string
}

func (f *flipStore) ApplyRefresh(ctx context.Context, id int64, r tv.SeriesRefresh) (tv.EpisodePlan, error) {
	if len(f.applied) == 0 {
		s, err := f.Store.Series(ctx, id)
		if err != nil {
			return tv.EpisodePlan{}, err
		}
		s.Subscription.Preferred = f.to
		if err := f.Store.UpdateSubscription(ctx, id, s.Subscription); err != nil {
			return tv.EpisodePlan{}, err
		}
	}
	f.applied = append(f.applied, r.Preferred)
	return f.Store.ApplyRefresh(ctx, id, r)
}

// A refresh that loses a race with a change of preferred provider is rebuilt around the new
// one rather than failing or, worse, being stored from the old point of view.
func TestRefreshRetriesWhenPreferredChanges(t *testing.T) {
	st, err := sqlite.Open(sqlite.Options{Path: filepath.Join(t.TempDir(), "tv.db"),
		OpenOptions: store.OpenOptions{Migrate: true}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	ctx := context.Background()
	a := &fakeProvider{name: "a", series: map[string]*provider.Series{"1": show("1", "Show")}}
	a.series["1"].Refs = map[tv.RefKind]string{"b": "x"}
	b := &fakeProvider{name: "b", series: map[string]*provider.Series{"x": show("x", "Show")}}
	fs := &flipStore{Store: st, to: "b"}
	lib := New(fs, fakeProviders{a, b}, task.NewRegistry(ctx), Options{Separator: "_"})

	id, err := lib.Add(AddRequest{Provider: "a", ID: "1"}).Value(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := wait(t, lib.Refresh(id)); err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	if got, want := fmt.Sprint(fs.applied), "[a b]"; got != want {
		t.Errorf("refreshes applied for %s, want %s", got, want)
	}
}

func newStore(t *testing.T) store.Store {
	t.Helper()
	st, err := sqlite.Open(sqlite.Options{Path: filepath.Join(t.TempDir(), "tv.db"),
		OpenOptions: store.OpenOptions{Migrate: true}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return st
}

// providerIDs renders a series' provider ids.
func providerIDs(t *testing.T, st store.Store, id int64) string {
	t.Helper()
	s, err := st.Series(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return fmt.Sprint(s.Providers)
}

// Adding a series finds it on the other providers, searching when nothing else works. A search
// result with the right name and start date is taken as is. One with the right name but not the
// right date is only taken if its episodes reconcile with the known ones, which is what stops a
// remake from being mistaken for the original.
func TestAddResolvesBySearch(t *testing.T) {
	st := newStore(t)
	ctx := context.Background()
	eps := func(prefix, year string, names ...string) []provider.Episode {
		var out []provider.Episode
		for i, n := range names {
			out = append(out, provider.Episode{ID: fmt.Sprintf("%s%d", prefix, i+1), Season: 1, Episode: i + 1,
				Name: n, Airdate: fmt.Sprintf("%s-01-%02d", year, 1+7*i)})
		}
		return out
	}
	a := &fakeProvider{name: "a", series: map[string]*provider.Series{
		"1": {ID: "1", Name: "Show (2020)", Started: "2020-01-01", Episodes: eps("a", "2020", "Pilot", "Second", "Third")},
		"2": {ID: "2", Name: "Other", Started: "2021-05-01", Episodes: eps("o", "2021", "One", "Two")},
	}}
	b := &fakeProvider{name: "b", series: map[string]*provider.Series{
		"remake": {ID: "remake", Name: "Show", Started: "2030-01-01", Episodes: eps("r", "2030", "New Pilot", "Reboot", "Again")},
		"real":   {ID: "real", Name: "Show", Started: "2019-12-31", Episodes: eps("b", "2020", "Pilot", "Second", "Third")},
	}, results: []provider.SeriesSummary{
		{ID: "remake", Names: []string{"Show"}, Started: "2030-01-01", Year: "2030"},
		{ID: "real", Names: []string{"Show"}, Started: "2019-12-31", Year: "2019"},
	}}
	lib := New(st, fakeProviders{a, b}, task.NewRegistry(ctx), Options{Separator: "_"})

	id, err := lib.Add(AddRequest{Provider: "a", ID: "1"}).Value(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := providerIDs(t, st, id), "map[a:1 b:real]"; got != want {
		t.Errorf("after add: %s, want %s", got, want)
	}

	// An exact name and start date is taken on trust, without fetching episodes to verify. Here
	// they'd fail to, since the provider lists none yet.
	a.series["3"] = &provider.Series{ID: "3", Name: "Bare", Started: "2022-02-02", Episodes: eps("c", "2022", "One")}
	b.series["bare"] = &provider.Series{ID: "bare", Name: "Bare"}
	b.results = []provider.SeriesSummary{{ID: "bare", Names: []string{"Bare"}, Started: "2022-02-02"}}
	bare, err := lib.Add(AddRequest{Provider: "a", ID: "3"}).Value(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := providerIDs(t, st, bare), "map[a:3 b:bare]"; got != want {
		t.Errorf("exact match: %s, want %s", got, want)
	}

	// Nothing among the results verifies against a different show, so it stays on one provider.
	b.results = []provider.SeriesSummary{{ID: "real", Names: []string{"Other"}, Year: "2021"}}
	other, err := lib.Add(AddRequest{Provider: "a", ID: "2"}).Value(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := providerIDs(t, st, other), "map[a:2]"; got != want {
		t.Errorf("unrelated show: %s, want %s", got, want)
	}
}

// Refreshes find a series on a new provider by reference, but never search: a wrong guess made
// unattended would mix another show's episodes into the series.
func TestRefreshResolvesByReferenceOnly(t *testing.T) {
	st := newStore(t)
	ctx := context.Background()
	a := &fakeProvider{name: "a", series: map[string]*provider.Series{"1": show("1", "Show")}}
	b := &fakeProvider{name: "b", series: map[string]*provider.Series{"x": show("x", "Show")}}
	c := &fakeProvider{name: "c", series: map[string]*provider.Series{"y": show("y", "Show")}}
	lib := New(st, fakeProviders{a, fakeResolver{b, map[string]string{"tt1": "x"}}, c}, task.NewRegistry(ctx),
		Options{Separator: "_"})

	id, err := lib.Add(AddRequest{Provider: "a", ID: "1"}).Value(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := providerIDs(t, st, id), "map[a:1]"; got != want {
		t.Fatalf("after add: %s, want %s", got, want)
	}

	// a starts publishing an IMDB id that b can look up, and c starts listing the show by name.
	a.series["1"].Refs = map[tv.RefKind]string{tv.RefKindIMDB: "tt1"}
	c.results = []provider.SeriesSummary{{ID: "y", Names: []string{"Show"}}}
	c.searches = 0
	if err := wait(t, lib.Refresh(id)); err != nil {
		t.Fatal(err)
	}
	if got, want := providerIDs(t, st, id), "map[a:1 b:x]"; got != want {
		t.Errorf("after refresh: %s, want %s", got, want)
	}
	if c.searches != 0 {
		t.Errorf("refresh searched c %d times", c.searches)
	}
}

// With a third provider, tier 3 must judge the candidate on its own matches. The two known
// providers agreeing with each other says nothing about it.
func TestSearchCandidateJudgedAlone(t *testing.T) {
	st := newStore(t)
	ctx := context.Background()
	a := &fakeProvider{name: "a", series: map[string]*provider.Series{"1": show("1", "Show")}}
	a.series["1"].Started = "2026-01-01"
	a.series["1"].Refs = map[tv.RefKind]string{"b": "x"}
	b := &fakeProvider{name: "b", series: map[string]*provider.Series{"x": show("x", "Show")}}
	c := &fakeProvider{name: "c", series: map[string]*provider.Series{"wrong": {ID: "wrong", Name: "Show", Episodes: []provider.Episode{
		{ID: "w1", Season: 1, Episode: 1, Name: "Unrelated", Airdate: "2001-01-01"},
	}}}, results: []provider.SeriesSummary{{ID: "wrong", Names: []string{"Show"}, Year: "2001"}}}
	lib := New(st, fakeProviders{a, b, c}, task.NewRegistry(ctx), Options{Separator: "_"})

	id, err := lib.Add(AddRequest{Provider: "a", ID: "1"}).Value(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := providerIDs(t, st, id), "map[a:1 b:x]"; got != want {
		t.Errorf("after add: %s, want %s", got, want)
	}
}

// A series another subscription already owns on a provider is left out rather than claimed,
// which would make the store refuse every refresh of one or the other.
func TestResolutionSkipsOwnedSeries(t *testing.T) {
	st := newStore(t)
	ctx := context.Background()
	a := &fakeProvider{name: "a", series: map[string]*provider.Series{"1": show("1", "Show")}}
	a.series["1"].Refs = map[tv.RefKind]string{"b": "x"}
	b := &fakeProvider{name: "b", series: map[string]*provider.Series{"x": show("x", "Show")}}
	lib := New(st, fakeProviders{a, b}, task.NewRegistry(ctx), Options{Separator: "_"})

	first, err := lib.Add(AddRequest{Provider: "b", ID: "x", Subscription: tv.Subscription{Path: "from_b"}}).Value(ctx)
	if err != nil {
		t.Fatal(err)
	}
	second, err := lib.Add(AddRequest{Provider: "a", ID: "1"}).Value(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := wait(t, lib.Refresh(second)); err != nil {
		t.Fatalf("refresh: %v", err)
	}
	if got, want := providerIDs(t, st, second), "map[a:1]"; got != want {
		t.Errorf("second subscription: %s, want %s", got, want)
	}
	if got, want := providerIDs(t, st, first), "map[b:x]"; got != want {
		t.Errorf("first subscription: %s, want %s", got, want)
	}
}

// A cross-reference to a record the provider no longer has means the provider doesn't have the
// series, not that it failed. Treated as a failure, it would withhold the verdict for good.
func TestStaleReferenceIsNotAFailure(t *testing.T) {
	st := newStore(t)
	ctx := context.Background()
	a := &fakeProvider{name: "a", series: map[string]*provider.Series{"1": show("1", "Show")}}
	a.series["1"].Refs = map[tv.RefKind]string{"b": "gone", "c": "z"}
	b := &fakeProvider{name: "b", series: map[string]*provider.Series{}}
	c := &fakeProvider{name: "c", series: map[string]*provider.Series{"z": show("z", "Show")}}
	// c numbers the aired episode differently, a real conflict.
	c.series["z"].Episodes[0].Season = 2
	lib := New(st, fakeProviders{a, b, c}, task.NewRegistry(ctx), Options{Separator: "_"})

	id, err := lib.Add(AddRequest{Provider: "a", ID: "1"}).Value(ctx)
	if err != nil {
		t.Fatal(err)
	}
	s, err := st.Series(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(s.Providers) != "map[a:1 c:z]" || s.ConflictRatio == 0 {
		t.Errorf("providers %v ratio %v, want a and c with a verdict", s.Providers, s.ConflictRatio)
	}
}

// Switching provider renumbers the episodes to the new provider's codes and keeps their local
// state. With downloads, it waits for confirmation, since those files keep their old names.
func TestSwitchPreferred(t *testing.T) {
	st := newStore(t)
	ctx := context.Background()
	a := &fakeProvider{name: "a", series: map[string]*provider.Series{"1": show("1", "Show")}}
	a.series["1"].Refs = map[tv.RefKind]string{"b": "x"}
	b := &fakeProvider{name: "b", series: map[string]*provider.Series{"x": show("x", "Show")}}
	// b counts the aired episode as the start of season 2, and doesn't list the undated one.
	b.series["x"].Episodes[0].Season = 2
	b.series["x"].Episodes = slices.Delete(b.series["x"].Episodes, 2, 3)
	lib := New(st, fakeProviders{a, b}, task.NewRegistry(ctx), Options{Separator: "_"})

	id, err := lib.Add(AddRequest{Provider: "a", ID: "1", Subscription: tv.Subscription{Ordering: "dvd"}}).Value(ctx)
	if err != nil {
		t.Fatal(err)
	}
	eps, _ := st.ListEpisodes(ctx, store.EpisodeFilter{SeriesID: &id})
	if err := st.SetEpisodeStatus(ctx, []int64{eps[1].ID, eps[3].ID}, tv.StatusHave); err != nil { // s01e01, s01e03
		t.Fatal(err)
	}

	_, err = lib.SwitchPreferred(SwitchRequest{SeriesID: id, Provider: "b"}).Value(ctx)
	if !errors.Is(err, ErrConfirmationNeeded) {
		t.Fatalf("unconfirmed switch with downloads = %v, want ErrConfirmationNeeded", err)
	}
	if s, _ := st.Series(ctx, id); s.Preferred != "a" {
		t.Errorf("unconfirmed switch changed the preferred provider to %s", s.Preferred)
	}

	if _, err := lib.SwitchPreferred(SwitchRequest{SeriesID: id, Provider: "b", Confirmed: true}).Value(ctx); err != nil {
		t.Fatalf("confirmed switch: %v", err)
	}
	s, _ := st.Series(ctx, id)
	if s.Preferred != "b" || s.Ordering != "" {
		t.Errorf("after switch: preferred %s ordering %q, want b and no ordering", s.Preferred, s.Ordering)
	}
	if got, want := statuses(t, st, id), "[s00e01:ignore s01e02:none s01e03:have s02e01:have]"; got != want {
		t.Errorf("after switch: %s, want %s", got, want)
	}
	// The download b doesn't list is kept as an orphan, never deleted.
	orphaned := true
	orphans, _ := st.ListEpisodes(ctx, store.EpisodeFilter{SeriesID: &id, Orphaned: &orphaned})
	if len(orphans) != 1 || orphans[0].Code() != "s01e03" || orphans[0].Status != tv.StatusHave {
		t.Errorf("orphans after switch: %v, want s01e03 with its status", orphans)
	}
}

// Operations close together share what the providers said, so switching a series back and forth
// asks nobody. An explicit refresh always asks, and a copy too old stops standing in.
func TestCacheSparesProviders(t *testing.T) {
	st := newStore(t)
	ctx := context.Background()
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	a := &fakeProvider{name: "a", series: map[string]*provider.Series{"1": show("1", "Show")}}
	a.series["1"].Refs = map[tv.RefKind]string{"b": "x"}
	b := &fakeProvider{name: "b", series: map[string]*provider.Series{"x": show("x", "Show")}}
	b.series["x"].Episodes[0].Overview = "From b."
	lib := New(st, fakeProviders{a, b}, task.NewRegistry(ctx), Options{Separator: "_", Now: func() time.Time { return now }})

	id, err := lib.Add(AddRequest{Provider: "a", ID: "1"}).Value(ctx)
	if err != nil {
		t.Fatal(err)
	}
	fetches := func() string { return fmt.Sprintf("a=%d b=%d", a.fetches, b.fetches) }
	switchTo := func(p string) {
		t.Helper()
		if _, err := lib.SwitchPreferred(SwitchRequest{SeriesID: id, Provider: p}).Value(ctx); err != nil {
			t.Fatalf("switch to %s: %v", p, err)
		}
	}
	if got, want := fetches(), "a=1 b=1"; got != want {
		t.Fatalf("after add: %s, want %s", got, want)
	}
	switchTo("b")
	switchTo("a")
	if got, want := fetches(), "a=1 b=1"; got != want {
		t.Errorf("after switching back and forth: %s, want %s", got, want)
	}
	if err := wait(t, lib.Refresh(id)); err != nil {
		t.Fatal(err)
	}
	if got, want := fetches(), "a=2 b=2"; got != want {
		t.Errorf("after refresh: %s, want %s", got, want)
	}
	now = now.Add(DefaultCacheTTL + time.Minute)
	switchTo("b")
	if got, want := fetches(), "a=3 b=3"; got != want {
		t.Errorf("switching after the TTL: %s, want %s", got, want)
	}

	// b's overview comes from its cached copy while it's down, until the copy is too old.
	overview := func() string {
		eps, _ := st.ListEpisodes(ctx, store.EpisodeFilter{SeriesID: &id})
		return eps[1].Overview // s01e01
	}
	switchTo("a")
	b.err = errors.New("b is down")
	now = now.Add(DefaultCacheMaxStale - time.Hour)
	if err := wait(t, lib.Refresh(id)); err != nil {
		t.Fatal(err)
	}
	if got := overview(); got != "From b." {
		t.Errorf("b down, recent copy: overview %q, want b's", got)
	}
	now = now.Add(2 * time.Hour)
	if err := wait(t, lib.Refresh(id)); err != nil {
		t.Fatal(err)
	}
	if got := overview(); got != "" {
		t.Errorf("b down, copy too old: overview %q, want none", got)
	}
}

// Providers disagreeing about where a series lives elsewhere get a warning naming every claim
// when the series is added, and the preferred provider's IMDB id is the one stored. Refreshes
// keep it to debug, since they'd repeat it every time.
func TestDisagreeingReferences(t *testing.T) {
	st := newStore(t)
	ctx := context.Background()
	a := &fakeProvider{name: "a", series: map[string]*provider.Series{"1": show("1", "Show")}}
	a.series["1"].Refs = map[tv.RefKind]string{"b": "x", tv.RefKindIMDB: "tt1"}
	b := &fakeProvider{name: "b", series: map[string]*provider.Series{"x": show("x", "Show")}}
	b.series["x"].Refs = map[tv.RefKind]string{tv.RefKindIMDB: "tt2"}
	lib := New(st, fakeProviders{a, b}, task.NewRegistry(ctx), Options{Separator: "_"})

	// Locked, since operations log from their own goroutines, and an operation's last line
	// ("operation done") is written after its waiters have been released.
	var buf lockedBuffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	disagreements := func() []string {
		var out []string
		for _, line := range strings.Split(buf.String(), "\n") {
			if strings.Contains(line, "disagree about a series reference") {
				out = append(out, line)
			}
		}
		buf.Reset()
		return out
	}

	id, err := lib.Add(AddRequest{Provider: "a", ID: "1"}).Value(ctx)
	if err != nil {
		t.Fatal(err)
	}
	lines := disagreements()
	if len(lines) != 1 || !strings.Contains(lines[0], "level=WARN") ||
		!strings.Contains(lines[0], `claims="a=tt1, b=tt2"`) || !strings.Contains(lines[0], "using=tt1") {
		t.Errorf("at add: %q, want one warning naming both and using a's", lines)
	}
	if s, _ := st.Series(ctx, id); s.IMDBID != "tt1" {
		t.Errorf("stored IMDB id %q, want the preferred provider's", s.IMDBID)
	}

	if err := wait(t, lib.Refresh(id)); err != nil {
		t.Fatal(err)
	}
	if lines := disagreements(); len(lines) != 1 || !strings.Contains(lines[0], "level=DEBUG") {
		t.Errorf("at refresh: %q, want it at debug", lines)
	}
}

// Over the whole golden corpus, the episodes a refresh flags as conflicted are exactly the
// preferred provider's members of the reconciler's real conflicts. That includes leaving alone
// what the reconciler deliberately doesn't count: groups rescued by similarity in stage 6, and
// conflicts confined to specials.
func TestConflictedMatchesRealConflicts(t *testing.T) {
	files, err := filepath.Glob("../reconcile/testdata/golden/*.json")
	if err != nil || len(files) == 0 {
		t.Fatalf("no golden cases: %v", err)
	}
	cases := map[string]reconcile.Input{
		// The corpus has no conflict confined to specials, so here's one: the providers can't
		// agree on a special's date or code, and nothing outside season 0 is involved.
		"specials only": {Preferred: "a", Providers: []string{"a", "b"}, Episodes: map[string][]reconcile.Episode{
			"a": {{ProviderID: "a1", Season: 1, Episode: 1, Name: "Pilot", Airdate: "2020-01-01"},
				{ProviderID: "a2", Season: 0, Episode: 1, Name: "Holiday Special", Airdate: "2020-12-25"}},
			"b": {{ProviderID: "b1", Season: 1, Episode: 1, Name: "Pilot", Airdate: "2020-01-01"},
				{ProviderID: "b2", Season: 0, Episode: 4, Name: "Holiday Special", Airdate: "2020-12-27"}},
		}},
	}
	for _, file := range files {
		raw, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		var c struct{ Input reconcile.Input }
		if err := json.Unmarshal(raw, &c); err != nil {
			t.Fatal(err)
		}
		cases[filepath.Base(file)] = c.Input
	}

	var rescues, specialsOnly int
	for _, name := range slices.Sorted(maps.Keys(cases)) {
		in := cases[name]
		t.Run(name, func(t *testing.T) {
			want := map[string]bool{}
			for _, g := range reconcile.Reconcile(in).Conflicts {
				allSpecials := true
				for _, m := range g.Members {
					allSpecials = allSpecials && m.Episode.Season == 0
					if g.Real && m.Provider == in.Preferred {
						want[tv.FormatCode(m.Episode.Season, m.Episode.Episode)] = true
					}
				}
				if allSpecials && !g.Real {
					specialsOnly++
				}
			}
			for _, g := range reconcile.Reconcile(in).Matches {
				if g.Stage == 6 {
					rescues++
				}
			}

			var providers fakeProviders
			for _, name := range in.Providers {
				s := &provider.Series{ID: name + "-series", Name: "Show", Refs: map[tv.RefKind]string{}}
				for _, other := range in.Providers {
					if other != name {
						s.Refs[tv.RefKind(other)] = other + "-series"
					}
				}
				for _, e := range in.Episodes[name] {
					s.Episodes = append(s.Episodes, provider.Episode{ID: e.ProviderID, Season: e.Season, Episode: e.Episode,
						AbsoluteNumber: e.AbsoluteNumber, Name: e.Name, OriginalName: e.OriginalName, Airdate: e.Airdate})
				}
				providers = append(providers, &fakeProvider{name: name, series: map[string]*provider.Series{s.ID: s}})
			}
			st := newStore(t)
			ctx := context.Background()
			lib := New(st, providers, task.NewRegistry(ctx), Options{Separator: "_"})
			id, err := lib.Add(AddRequest{Provider: in.Preferred, ID: in.Preferred + "-series"}).Value(ctx)
			if err != nil {
				t.Fatal(err)
			}
			eps, err := st.ListEpisodes(ctx, store.EpisodeFilter{SeriesID: &id, Conflicted: true})
			if err != nil {
				t.Fatal(err)
			}
			got := map[string]bool{}
			for _, e := range eps {
				got[e.Code()] = true
			}
			if !maps.Equal(got, want) {
				t.Errorf("conflicted %v, want %v", slices.Sorted(maps.Keys(got)), slices.Sorted(maps.Keys(want)))
			}
		})
	}
	// Otherwise the test would pass without ever seeing the cases it's here for.
	if rescues == 0 || specialsOnly == 0 {
		t.Errorf("corpus has %d stage-6 rescues and %d specials-only conflicts; want some of each", rescues, specialsOnly)
	}
}

// Promotion wants what has aired since subscribing, unless it's already obsolete or a special,
// and doesn't overrule a decision made after it read the episodes.
func TestPromote(t *testing.T) {
	st := newStore(t)
	fp := &fakeProvider{name: "fake", series: map[string]*provider.Series{}}
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	lib := New(st, fakeProviders{fp}, task.NewRegistry(context.Background()),
		Options{Separator: "_", Now: func() time.Time { return now }})
	ctx := context.Background()
	fp.series["1"] = &provider.Series{ID: "1", Name: "Show", Runtime: 30, Episodes: []provider.Episode{
		{ID: "e1", Season: 1, Episode: 1, Airdate: "2026-06-05"}, // obsolete by the time we look
		{ID: "e2", Season: 1, Episode: 2, Airdate: "2026-06-20"},
		{ID: "e3", Season: 1, Episode: 3, Airdate: "2026-07-01"}, // not aired yet
		{ID: "e4", Season: 1, Episode: 4},                        // no air date
		{ID: "s1", Season: 0, Episode: 1, Airdate: "2026-06-20"},
	}}
	// Paused, which stops searching but not wanting.
	id, err := lib.Add(AddRequest{Provider: "fake", ID: "1", Subscription: tv.Subscription{Paused: true}}).Value(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := statuses(t, st, id), "[s00e01:none s01e01:none s01e02:none s01e03:none s01e04:none]"; got != want {
		t.Fatalf("after add: %s, want %s", got, want)
	}

	now = time.Date(2026, 6, 25, 12, 0, 0, 0, time.UTC)
	n, err := lib.Promote(ctx, 14*24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := statuses(t, st, id), "[s00e01:none s01e01:none s01e02:need s01e03:none s01e04:none]"; n != 1 || got != want {
		t.Errorf("after promote: %d promoted, %s, want 1 and %s", n, got, want)
	}

	// The user ignores e3 between promotion reading it and writing: it stays ignored.
	eps, err := st.ListEpisodes(ctx, store.EpisodeFilter{SeriesID: &id})
	if err != nil {
		t.Fatal(err)
	}
	e3 := eps[3].ID
	if err := st.SetEpisodeStatus(ctx, []int64{e3}, tv.StatusIgnore); err != nil {
		t.Fatal(err)
	}
	if n, err := st.PromoteEpisodes(ctx, []int64{e3, eps[4].ID}); err != nil || n != 1 {
		t.Errorf("PromoteEpisodes = %d, %v, want 1", n, err)
	}
	if got, want := statuses(t, st, id), "[s00e01:none s01e01:none s01e02:need s01e03:ignore s01e04:need]"; got != want {
		t.Errorf("after a decision: %s, want %s", got, want)
	}
}

// Talk shows and news are posted by date, so they default to the date identifier, from any
// provider's genres. An identifier given explicitly wins.
func TestAddDefaultsIdentifierFromGenres(t *testing.T) {
	lib, fp, st := setup(t)
	ctx := context.Background()
	fp.series["1"] = show("1", "Late Show")
	fp.series["1"].Genres = []string{"comedy", "talk show"}
	fp.series["2"] = show("2", "Evening News")
	fp.series["2"].Genres = []string{"news"}
	fp.series["3"] = show("3", "Morning News")
	fp.series["3"].Genres = []string{"news"}

	for _, tc := range []struct {
		id   string
		ask  tv.Identifier
		want tv.Identifier
	}{
		{"1", "", tv.IdentifierDate},
		{"2", tv.IdentifierEpcode, tv.IdentifierEpcode},
		{"3", "", tv.IdentifierDate},
	} {
		sid, err := lib.Add(AddRequest{Provider: "fake", ID: tc.id, Subscription: tv.Subscription{Identifier: tc.ask}}).Value(ctx)
		if err != nil {
			t.Fatal(err)
		}
		s, err := st.Series(ctx, sid)
		if err != nil {
			t.Fatal(err)
		}
		if s.Identifier != tc.want {
			t.Errorf("series %s asked %q: identifier %q, want %q", tc.id, tc.ask, s.Identifier, tc.want)
		}
	}
}

// lockedBuffer is a bytes.Buffer safe to write from several goroutines while it's read.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func (b *lockedBuffer) Reset() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf.Reset()
}

// An air date that moves after promotion takes the wanting with it, so long as promotion can
// bring it back and the user hasn't picked a file.
func TestRefreshDemotesUnaired(t *testing.T) {
	st := newStore(t)
	fp := &fakeProvider{name: "fake", series: map[string]*provider.Series{}}
	now := time.Date(2026, 6, 25, 12, 0, 0, 0, time.UTC)
	lib := New(st, fakeProviders{fp}, task.NewRegistry(context.Background()),
		Options{Separator: "_", Now: func() time.Time { return now }})
	ctx := context.Background()
	episodes := func(airdate string) []provider.Episode {
		return []provider.Episode{
			{ID: "s1", Season: 0, Episode: 1, Airdate: airdate},
			{ID: "e1", Season: 1, Episode: 1, Airdate: "2026-06-20"}, // stays aired
			{ID: "e2", Season: 1, Episode: 2, Airdate: airdate},
			{ID: "e3", Season: 1, Episode: 3, Airdate: airdate}, // forced
			{ID: "e4", Season: 1, Episode: 4, Airdate: airdate}, // pinned
		}
	}
	fp.series["1"] = &provider.Series{ID: "1", Name: "Show", Runtime: 30, Episodes: episodes("2026-06-21")}
	id, err := lib.Add(AddRequest{Provider: "fake", ID: "1", Catalogue: CatalogueAired}).Value(ctx)
	if err != nil {
		t.Fatal(err)
	}
	eps, err := st.ListEpisodes(ctx, store.EpisodeFilter{SeriesID: &id})
	if err != nil {
		t.Fatal(err)
	}
	// The special is wanted by hand, since the catalogue ignores it.
	if err := st.SetEpisodeStatus(ctx, []int64{eps[0].ID}, tv.StatusNeed); err != nil {
		t.Fatal(err)
	}
	if err := st.SetEpisodeStatus(ctx, []int64{eps[3].ID}, tv.StatusNeedForced); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ReplaceCandidates(ctx, []store.CandidateSet{{EpisodeID: eps[4].ID, Searcher: "fake",
		Candidates: []tv.Candidate{{Filename: "show.s01e04.mkv", DedupKey: "k", Retriever: "http"}}}}); err != nil {
		t.Fatal(err)
	}
	cands, err := st.ListCandidates(ctx, eps[4].ID)
	if err != nil || len(cands) != 1 {
		t.Fatalf("candidates = %v, %v", cands, err)
	}
	if err := st.PinCandidate(ctx, cands[0].ID, true); err != nil {
		t.Fatal(err)
	}

	for _, airdate := range []string{"2026-07-10", ""} {
		if err := st.SetEpisodeStatus(ctx, []int64{eps[2].ID}, tv.StatusNeed); err != nil {
			t.Fatal(err)
		}
		fp.series["1"].Episodes = episodes(airdate)
		if err := wait(t, lib.Refresh(id)); err != nil {
			t.Fatal(err)
		}
		want := "[s00e01:need s01e01:need s01e02:none s01e03:forced s01e04:need]"
		if got := statuses(t, st, id); got != want {
			t.Errorf("after moving to %q: %s, want %s", airdate, got, want)
		}
	}
}

// contextProvider is a provider whose fetches wait for release, giving up when their context
// ends, as a real request would.
type contextProvider struct {
	*fakeProvider
	release chan struct{}
}

func (p contextProvider) Series(ctx context.Context, id, ordering string) (*provider.Series, error) {
	select {
	case <-p.release:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return p.fakeProvider.Series(ctx, id, ordering)
}

// A fetch shared by two callers survives the first of them giving up. A preview the browser
// abandoned mustn't fail the add that joined its fetch.
func TestSharedFetchOutlivesFirstCaller(t *testing.T) {
	st := newStore(t)
	p := contextProvider{&fakeProvider{name: "a", series: map[string]*provider.Series{"1": show("1", "Show")}},
		make(chan struct{})}
	lib := New(st, fakeProviders{p}, task.NewRegistry(context.Background()), Options{Separator: "_"})

	first, cancel := context.WithCancel(context.Background())
	firstErr := make(chan error, 1)
	go func() {
		_, err := lib.fetch(first, "a", "1", "", mustAsk)
		firstErr <- err
	}()
	secondErr := make(chan error, 1)
	go func() {
		// Late enough to join the first caller's fetch rather than start its own.
		time.Sleep(50 * time.Millisecond)
		_, err := lib.fetch(context.Background(), "a", "1", "", mustAsk)
		secondErr <- err
	}()
	time.Sleep(100 * time.Millisecond)
	cancel()
	if err := <-firstErr; !errors.Is(err, context.Canceled) {
		t.Errorf("first caller: %v, want its own cancellation", err)
	}
	close(p.release)
	if err := <-secondErr; err != nil {
		t.Errorf("second caller: %v, want the series", err)
	}
}

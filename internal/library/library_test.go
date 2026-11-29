package library

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"go.urandom.ca/stagehand/internal/provider"
	"go.urandom.ca/stagehand/internal/store"
	"go.urandom.ca/stagehand/internal/store/sqlite"
	"go.urandom.ca/stagehand/internal/task"
	"go.urandom.ca/stagehand/internal/tv"
)

// fakeProvider serves whatever series the test puts in it.
type fakeProvider struct {
	series map[string]*provider.Series
}

func (f *fakeProvider) Name() string { return "fake" }
func (f *fakeProvider) Search(context.Context, string) ([]provider.SeriesSummary, error) {
	return nil, nil
}
func (f *fakeProvider) Orderings(context.Context, string) ([]provider.Ordering, error) {
	return nil, nil
}
func (f *fakeProvider) ChangedSince(context.Context, time.Time) ([]string, time.Time, error) {
	return nil, time.Time{}, nil
}
func (f *fakeProvider) Series(_ context.Context, id, _ string) (*provider.Series, error) {
	s, ok := f.series[id]
	if !ok {
		return nil, provider.ErrNotFound
	}
	// A copy, so a test changing its fixture afterwards models the provider changing.
	c := *s
	return &c, nil
}

type fakeProviders struct{ p *fakeProvider }

func (f fakeProviders) ByName(name string) (provider.Provider, error) {
	if name != "fake" {
		return nil, fmt.Errorf("no provider %q", name)
	}
	return f.p, nil
}

func setup(t *testing.T) (*Library, *fakeProvider, store.Store) {
	t.Helper()
	st, err := sqlite.Open(sqlite.Options{Path: filepath.Join(t.TempDir(), "tv.db"),
		OpenOptions: store.OpenOptions{Migrate: true}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	fp := &fakeProvider{series: map[string]*provider.Series{}}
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
	if s.Path != "Some_Show_Part_2" || s.Quality != tv.QualityHD || s.Identifier != tv.IdentifierEpcode {
		t.Errorf("subscription defaults: path %q quality %q identifier %q", s.Path, s.Quality, s.Identifier)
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
		"Marvel's Agents: S.H.I.E.L.D.": "Marvel's_Agents_S.H.I.E.L.D.",
		"What If...?":                   "What_If...",
		"AC/DC  Live":                   "AC_DC_Live",
		"  Spaced  ":                    "Spaced",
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

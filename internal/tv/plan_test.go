package tv

import (
	"maps"
	"slices"
	"testing"
)

func TestPlanEpisodeMerge(t *testing.T) {
	// row builds a stored episode known to the preferred provider ("a") under id.
	row := func(id int64, season, episode int, providerID string, mods ...func(*ExistingEpisode)) ExistingEpisode {
		e := ExistingEpisode{
			Episode:   Episode{ID: id, Season: season, Episode: episode},
			Providers: map[string]string{"a": providerID},
		}
		for _, m := range mods {
			m(&e)
		}
		return e
	}
	have := func(e *ExistingEpisode) { e.Status, e.Filename = StatusHave, "file.mkv" }
	orphaned := func(e *ExistingEpisode) { e.Orphaned = true }
	pe := func(provider, id string, season, episode int) ProviderEpisode {
		return ProviderEpisode{Provider: provider, ProviderID: id, Season: season, Episode: episode, Name: provider + id}
	}
	group := func(members ...ProviderEpisode) EpisodeGroup { return EpisodeGroup{Members: members} }

	// want summarises a plan as the row each slot went to, so cases read as before and after.
	type want struct {
		updates map[int64]string // row id -> new code
		inserts []string
		orphan  []int64
		delete  []int64
		dropped int
		dupes   []string // discarded provider ids
	}

	tests := []struct {
		name     string
		existing []ExistingEpisode
		groups   []EpisodeGroup
		want     want
	}{
		{
			name:     "matched by id in place",
			existing: []ExistingEpisode{row(1, 1, 1, "100")},
			groups:   []EpisodeGroup{group(pe("a", "100", 1, 1))},
			want:     want{updates: map[int64]string{1: "s01e01"}},
		},
		{
			name:     "renumbered, matched by id",
			existing: []ExistingEpisode{row(1, 1, 5, "100", have)},
			groups:   []EpisodeGroup{group(pe("a", "100", 2, 1))},
			want:     want{updates: map[int64]string{1: "s02e01"}},
		},
		{
			name:     "two episodes swap slots",
			existing: []ExistingEpisode{row(1, 1, 1, "100", have), row(2, 1, 2, "200")},
			groups:   []EpisodeGroup{group(pe("a", "100", 1, 2)), group(pe("a", "200", 1, 1))},
			want:     want{updates: map[int64]string{1: "s01e02", 2: "s01e01"}},
		},
		{
			// The provider deleted the record and recreated it with a new id. The slot keeps the row.
			name:     "new id in the same slot matches by slot",
			existing: []ExistingEpisode{row(1, 1, 1, "100", have)},
			groups:   []EpisodeGroup{group(pe("a", "999", 1, 1))},
			want:     want{updates: map[int64]string{1: "s01e01"}},
		},
		{
			name:     "new episode is inserted",
			existing: []ExistingEpisode{row(1, 1, 1, "100")},
			groups:   []EpisodeGroup{group(pe("a", "100", 1, 1)), group(pe("a", "200", 1, 2))},
			want:     want{updates: map[int64]string{1: "s01e01"}, inserts: []string{"s01e02"}},
		},
		{
			name:     "a vanished row with local state is orphaned, one without is deleted",
			existing: []ExistingEpisode{row(1, 1, 1, "100", have), row(2, 1, 2, "200")},
			want:     want{orphan: []int64{1}, delete: []int64{2}},
		},
		{
			// Ignoring is a decision, and forgetting it would let the episode come back as wanted.
			name:     "ignore counts as local state",
			existing: []ExistingEpisode{row(1, 1, 1, "100", func(e *ExistingEpisode) { e.Status = StatusIgnore })},
			want:     want{orphan: []int64{1}},
		},
		{
			name:     "candidate history counts as local state",
			existing: []ExistingEpisode{row(1, 1, 1, "100", func(e *ExistingEpisode) { e.HasCandidateState = true })},
			want:     want{orphan: []int64{1}},
		},
		{
			// Row 2 is renumbered into the slot row 1 held, and row 1 is gone from the provider.
			// It's orphaned, which no longer blocks the slot.
			name:     "renumbered into the slot of an orphan",
			existing: []ExistingEpisode{row(1, 1, 5, "100", have), row(2, 1, 6, "200")},
			groups:   []EpisodeGroup{group(pe("a", "200", 1, 5))},
			want:     want{updates: map[int64]string{2: "s01e05"}, orphan: []int64{1}},
		},
		{
			// Previously unmatched episodes now land in one group. The row with the file wins
			// even over a higher status, and the other is orphaned because it still has one.
			name: "convergence keeps the row with a file",
			existing: []ExistingEpisode{
				row(1, 1, 1, "100", func(e *ExistingEpisode) { e.Status = StatusNeedForced }),
				{Episode: Episode{ID: 2, Season: 7, Episode: 7, Status: StatusIgnore, Filename: "f.mkv"},
					Providers: map[string]string{"b": "b1"}},
			},
			groups: []EpisodeGroup{group(pe("a", "100", 1, 1), pe("b", "b1", 1, 1))},
			want:   want{updates: map[int64]string{2: "s01e01"}, orphan: []int64{1}},
		},
		{
			// The stored numbers put ignore above need, which is the wrong way round for this.
			name: "convergence ranks wanted above ignored",
			existing: []ExistingEpisode{
				row(1, 1, 1, "100", func(e *ExistingEpisode) { e.Status = StatusIgnore }),
				{Episode: Episode{ID: 2, Season: 7, Episode: 7, Status: StatusNeed},
					Providers: map[string]string{"b": "b1"}},
			},
			groups: []EpisodeGroup{group(pe("a", "100", 1, 1), pe("b", "b1", 1, 1))},
			want:   want{updates: map[int64]string{2: "s01e01"}, orphan: []int64{1}},
		},
		{
			name: "convergence deletes a loser with nothing to keep",
			existing: []ExistingEpisode{
				row(1, 1, 1, "100"),
				{Episode: Episode{ID: 2, Season: 7, Episode: 7, Status: StatusHave},
					Providers: map[string]string{"b": "b1"}},
			},
			groups: []EpisodeGroup{group(pe("a", "100", 1, 1), pe("b", "b1", 1, 1))},
			want:   want{updates: map[int64]string{2: "s01e01"}, delete: []int64{1}},
		},
		{
			// The stored row has both providers' ids, but they now sit in separate groups. It
			// follows the preferred provider, and the other group has no preferred member.
			name: "the preferred provider's id wins a split",
			existing: []ExistingEpisode{{Episode: Episode{ID: 1, Season: 1, Episode: 1, Status: StatusHave},
				Providers: map[string]string{"a": "100", "b": "b1"}}},
			groups: []EpisodeGroup{group(pe("b", "b1", 1, 1)), group(pe("a", "100", 1, 2))},
			want:   want{updates: map[int64]string{1: "s01e02"}, dropped: 1},
		},
		{
			name:     "an orphan comes back when its id does",
			existing: []ExistingEpisode{row(1, 1, 1, "100", have, orphaned)},
			groups:   []EpisodeGroup{group(pe("a", "100", 1, 3))},
			want:     want{updates: map[int64]string{1: "s01e03"}},
		},
		{
			// A new episode at an orphan's old code is not assumed to be the same episode, or
			// it would inherit the orphan's file.
			name:     "an orphan is not matched by slot",
			existing: []ExistingEpisode{row(1, 1, 1, "100", have, orphaned)},
			groups:   []EpisodeGroup{group(pe("a", "200", 1, 1))},
			want:     want{inserts: []string{"s01e01"}},
		},
		{
			name:     "an orphan that loses its local state is deleted",
			existing: []ExistingEpisode{row(1, 1, 1, "100", orphaned)},
			want:     want{delete: []int64{1}},
		},
		{
			name: "duplicate codes keep the earliest air date, then the lowest id",
			groups: []EpisodeGroup{
				group(ProviderEpisode{Provider: "a", ProviderID: "1000", Season: 1, Episode: 1, Airdate: "2020-01-01"}),
				group(ProviderEpisode{Provider: "a", ProviderID: "999", Season: 1, Episode: 1, Airdate: "2020-01-01"}),
				group(ProviderEpisode{Provider: "a", ProviderID: "5", Season: 1, Episode: 1}),
			},
			want: want{inserts: []string{"s01e01"}, dupes: []string{"1000", "5"}},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			plan := PlanEpisodeMerge(tt.existing, ReconciledSet{Groups: tt.groups}, "a", []string{"a", "b"})

			updates := map[int64]string{}
			for _, u := range plan.Update {
				updates[u.ID] = u.Episode.Code()
			}
			var inserts, dupes []string
			for _, in := range plan.Insert {
				inserts = append(inserts, in.Episode.Code())
			}
			for _, d := range plan.Duplicates {
				dupes = append(dupes, d.ProviderID)
			}
			slices.Sort(dupes)
			if !maps.Equal(updates, tt.want.updates) {
				t.Errorf("updates = %v, want %v", updates, tt.want.updates)
			}
			if !slices.Equal(inserts, tt.want.inserts) {
				t.Errorf("inserts = %v, want %v", inserts, tt.want.inserts)
			}
			if !slices.Equal(plan.Orphan, tt.want.orphan) {
				t.Errorf("orphan = %v, want %v", plan.Orphan, tt.want.orphan)
			}
			if !slices.Equal(plan.Delete, tt.want.delete) {
				t.Errorf("delete = %v, want %v", plan.Delete, tt.want.delete)
			}
			if plan.Dropped != tt.want.dropped {
				t.Errorf("dropped = %d, want %d", plan.Dropped, tt.want.dropped)
			}
			if !slices.Equal(dupes, tt.want.dupes) {
				t.Errorf("duplicates = %v, want %v", dupes, tt.want.dupes)
			}
			assertSlotsUnique(t, tt.existing, plan)
		})
	}
}

// assertSlotsUnique checks the invariant the store's unique index enforces: after the plan is
// applied, no two live rows share a slot.
func assertSlotsUnique(t *testing.T, existing []ExistingEpisode, plan EpisodePlan) {
	t.Helper()
	final := map[int64]slot{}
	for _, e := range existing {
		if !e.Orphaned {
			final[e.ID] = slot{e.Season, e.Episode.Episode}
		}
	}
	for _, id := range slices.Concat(plan.Orphan, plan.Delete) {
		delete(final, id)
	}
	for _, u := range plan.Update {
		final[u.ID] = slot{u.Episode.Season, u.Episode.Episode}
	}
	seen := map[slot]bool{}
	for _, s := range final {
		if seen[s] {
			t.Errorf("two live rows end up at %s", FormatCode(s.season, s.episode))
		}
		seen[s] = true
	}
	for _, in := range plan.Insert {
		s := slot{in.Episode.Season, in.Episode.Episode}
		if seen[s] {
			t.Errorf("insert collides at %s", FormatCode(s.season, s.episode))
		}
		seen[s] = true
	}
}

// Initial status applies only on insert. A refresh must never change the status of an
// episode that already exists.
func TestPlanEpisodeMergeInitialStatus(t *testing.T) {
	existing := []ExistingEpisode{{Episode: Episode{ID: 1, Season: 1, Episode: 1}, Providers: map[string]string{"a": "100"}}}
	in := ReconciledSet{Groups: []EpisodeGroup{
		{Members: []ProviderEpisode{{Provider: "a", ProviderID: "100", Season: 1, Episode: 1}}, Status: StatusIgnore},
		{Members: []ProviderEpisode{{Provider: "a", ProviderID: "200", Season: 1, Episode: 2}}, Status: StatusIgnore},
	}}
	plan := PlanEpisodeMerge(existing, in, "a", []string{"a"})
	if len(plan.Update) != 1 || plan.Update[0].Episode.Status != StatusNone {
		t.Errorf("update carried a status: %+v", plan.Update)
	}
	if len(plan.Insert) != 1 || plan.Insert[0].Episode.Status != StatusIgnore {
		t.Errorf("insert lost its initial status: %+v", plan.Insert)
	}
}

func TestMergeEpisodePrecedence(t *testing.T) {
	members := []ProviderEpisode{
		{Provider: "c", Season: 9, Episode: 9, Name: "from c", Overview: "c overview", Airdate: "2020-01-03"},
		{Provider: "b", Season: 8, Episode: 8, Overview: "b overview"},
		{Provider: "a", Season: 1, Episode: 2, Name: "from a"},
	}
	got := MergeEpisode(members, "a", []string{"c", "b", "a"})
	// The slot is the preferred provider's alone. Name comes from it too, and the empty fields
	// fill from the others in configured order, so c beats b for the overview.
	if got.Code() != "s01e02" || got.Name != "from a" || got.Overview != "c overview" || got.Airdate != "2020-01-03" {
		t.Errorf("merged = %+v", got)
	}
}

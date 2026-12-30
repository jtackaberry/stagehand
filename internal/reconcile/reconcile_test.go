package reconcile

import (
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"
)

// ep is a compact episode constructor: id, season, episode, name, air date.
func ep(id string, season, episode int, name, airdate string) Episode {
	return Episode{ProviderID: id, Season: season, Episode: episode, Name: name, Airdate: airdate}
}

func input(a, b []Episode) Input {
	return Input{Preferred: "a", Providers: []string{"a", "b"}, Episodes: map[string][]Episode{"a": a, "b": b}}
}

// summary renders a result compactly and deterministically, for comparing outcomes.
func summary(r Result) string {
	var b strings.Builder
	group := func(kind string, g Group) {
		b.WriteString(kind)
		if g.Real {
			b.WriteString("!")
		}
		b.WriteString("[")
		for i, m := range g.Members {
			if i > 0 {
				b.WriteString(" ")
			}
			fmt.Fprintf(&b, "%s:%s", m.Provider, m.Episode.ProviderID)
		}
		b.WriteString("] ")
	}
	for _, g := range r.Matches {
		group("M", g)
	}
	for _, g := range r.Conflicts {
		group("C", g)
	}
	for _, u := range r.Unmatched {
		fmt.Fprintf(&b, "U[%s:%s] ", u.Provider, u.Episode.ProviderID)
	}
	return strings.TrimSpace(b.String())
}

func TestReconcileCases(t *testing.T) {
	tests := []struct {
		name  string
		in    Input
		want  string
		ratio float64
	}{
		{
			name: "clean agreement, punctuation and & differences",
			in: input(
				[]Episode{ep("a1", 1, 1, "Winter Is Coming", "2011-04-17"), ep("a2", 1, 2, "Law & Order", "2011-04-24")},
				[]Episode{ep("b1", 1, 1, "Winter is Coming!", "2011-04-17"), ep("b2", 1, 2, "Law and Order", "2011-04-24")},
			),
			want: "M[a:a1 b:b1] M[a:a2 b:b2]",
		},
		{
			// One provider doesn't know the air date yet, and the codes agree: a match.
			name: "stage 2, one air date unknown",
			in: input([]Episode{ep("a1", 2, 1, "Return", "2027-01-01")},
				[]Episode{ep("b1", 2, 1, "Return", "")}),
			want: "M[a:a1 b:b1]",
		},
		{
			// Same name and code, different dates: a conflict, but not a real one, since only
			// the date disagrees.
			name: "stage 2, air dates disagree",
			in: input([]Episode{ep("a1", 1, 1, "Pilot", "2020-01-01")},
				[]Episode{ep("b1", 1, 1, "Pilot", "2020-01-02")}),
			want: "C[a:a1 b:b1]",
		},
		{
			// Same date and code, titles only loosely similar: rescued into a match.
			name: "stage 6 rescue",
			in: input([]Episode{ep("a1", 3, 9, "The Rains of Castamere (1)", "2013-06-02")},
				[]Episode{ep("b1", 3, 9, "Rains of Castamere: Part One", "2013-06-02")}),
			want: "M[a:a1 b:b1]",
		},
		{
			name: "same date, genuinely different episodes",
			in: input([]Episode{ep("a1", 2, 1, "The North Remembers", "2012-04-01")},
				[]Episode{ep("b1", 2, 2, "The Night Lands", "2012-04-01")}),
			want:  "C![a:a1 b:b1]",
			ratio: 1,
		},
		{
			// One provider split the season: names and dates agree, codes don't.
			name: "season split",
			in: input(
				[]Episode{ep("a1", 1, 1, "One", "2020-01-01"), ep("a2", 2, 1, "Two", "2020-06-01")},
				[]Episode{ep("b1", 1, 1, "One", "2020-01-01"), ep("b2", 1, 2, "Two", "2020-06-01")},
			),
			want:  "M[a:a1 b:b1] C![a:a2 b:b2]",
			ratio: 0.5,
		},
		{
			name: "year-numbered seasons aren't penalized",
			in: input([]Episode{ep("a1", 2020, 5, "Five", "2020-02-01")},
				[]Episode{ep("b1", 1, 5, "Five", "2020-02-01")}),
			want: "M[a:a1 b:b1]",
		},
		{
			// Specials disagreeing don't count, and don't raise the ratio.
			name: "specials-only conflict isn't real",
			in: input([]Episode{ep("a1", 0, 1, "Inside the Episode", "2020-03-01")},
				[]Episode{ep("b1", 0, 4, "Behind the Scenes", "2020-03-01")}),
			want: "C[a:a1 b:b1]",
		},
		{
			// An episode the other provider doesn't have, alone on its date and its name.
			name: "unmatched",
			in: input([]Episode{ep("a1", 1, 1, "Pilot", "2020-01-01"), ep("a2", 1, 2, "Only Here", "2020-01-08")},
				[]Episode{ep("b1", 1, 1, "Pilot", "2020-01-01")}),
			want: "M[a:a1 b:b1] U[a:a2]",
		},
		{
			// "reunion" and "reunions" are similar but not equal, so the group key has to be one
			// both sides agree on.
			name: "similar names share one group",
			in: input([]Episode{ep("a1", 1, 4, "Reunion", "2020-02-01")},
				[]Episode{ep("b1", 1, 4, "Reunions", "2020-02-01")}),
			want: "M[a:a1 b:b1]",
		},
		{
			// Alone on their dates, so stage 3 leaves both unmatched. Stage 4 pairs them by name
			// within the year, and then their codes disagree.
			name: "stage 4 name match within a year",
			in: input([]Episode{ep("a1", 1, 1, "Homecoming", "2020-01-01"), ep("a2", 2, 1, "Departure", "2020-01-01")},
				[]Episode{ep("b1", 1, 2, "Homecoming", "2020-01-05"), ep("b2", 2, 2, "Departure", "2021-01-05")}),
			want:  "C![a:a1 b:b1] U[a:a2] U[b:b2]",
			ratio: 1,
		},
		{
			// Stage 4 again, with only one side dated. Both have to land in one group whichever
			// of them takes its turn first, or the conflict goes unseen.
			name: "stage 4 name match with one air date unknown",
			in: input([]Episode{ep("a1", 1, 5, "The Heist", "2020-05-01")},
				[]Episode{ep("b1", 1, 6, "The Heist", "")}),
			want:  "C![a:a1 b:b1]",
			ratio: 1,
		},
		{
			// An air date too short to have a year counts as unknown, rather than panicking.
			name: "stage 4 with a malformed air date",
			in: input([]Episode{ep("a1", 1, 5, "The Heist", "20")},
				[]Episode{ep("b1", 1, 6, "The Heist", "2020-05-01")}),
			want:  "C![a:a1 b:b1]",
			ratio: 1,
		},
		{
			// A placeholder title stands in for the real one when date and code agree.
			name: "placeholder rescued",
			in: input([]Episode{ep("a1", 2, 3, "TBA", "2021-01-01")},
				[]Episode{ep("b1", 2, 3, "Homecoming", "2021-01-01")}),
			want: "M[a:a1 b:b1]",
		},
		{
			// A talk show where one provider titles every episode "Episode N" and the other lists
			// the segments. Code and date agree, so the generic title is no obstacle.
			name: "generic episode title rescued",
			in: input([]Episode{ep("a1", 1, 1, "Episode 1", "2014-04-27")},
				[]Episode{ep("b1", 1, 1, "Indian General Election, NSA's New Image", "2014-04-27")}),
			want: "M[a:a1 b:b1]",
		},
		{
			// One provider translates, the other keeps the original language, which the
			// translating provider supplies alongside.
			name: "original-language title matches",
			in: input([]Episode{{ProviderID: "a1", Season: 1, Episode: 1, Name: "Chapter 1", OriginalName: "Chapitre 1", Airdate: "2021-01-08"},
				{ProviderID: "a2", Season: 1, Episode: 2, Name: "Chapter 2", OriginalName: "Chapitre 2", Airdate: "2021-01-08"}},
				[]Episode{ep("b2", 1, 2, "Chapitre 2", "2021-01-08"), ep("b1", 1, 1, "Chapitre 1", "2021-01-08")}),
			want: "M[a:a1 b:b1] M[a:a2 b:b2]",
		},
		{
			// Too loose a likeness for a shared date alone, but enough once the code agrees too,
			// and only through the original-language title.
			name: "original-language title rescued",
			in: input([]Episode{{ProviderID: "a1", Season: 2, Episode: 1, Name: "The Big Departure",
				OriginalName: "Le Grand Départ: Deuxième Partie", Airdate: "2022-01-01"},
				ep("a2", 2, 2, "Zeta", "2022-01-01")},
				[]Episode{ep("b1", 2, 1, "Le Grand Départ", "2022-01-01"), ep("b2", 2, 2, "Theta", "2022-01-01")}),
			want:  "M[a:a1 b:b1] C![a:a2 b:b2]",
			ratio: 0.5,
		},
		{
			// One episode each on a date, titles with nothing in common: paired anyway, and the
			// codes still decide whether it's a conflict.
			name: "the only episodes on a date pair",
			in: input([]Episode{ep("a1", 17, 29, "The Strongest Warrior! Logan vs. Rebecca", "2014-08-17"),
				ep("a2", 3, 1, "Alpha", "2014-08-24")},
				[]Episode{ep("b1", 17, 29, "The Most Violent Fighter!", "2014-08-17"),
					ep("b2", 4, 1, "Omega", "2014-08-24")}),
			want:  "M[a:a1 b:b1] C![a:a2 b:b2]",
			ratio: 0.5,
		},
		{
			// Two episodes from one provider on the date is a choice the names can't make, so
			// nothing is paired.
			name: "no pairing when a provider has two on the date",
			in: input([]Episode{ep("a1", 1, 1, "Alpha", "2020-01-01"), ep("a2", 0, 1, "Behind the Scenes", "2020-01-01")},
				[]Episode{ep("b1", 1, 1, "Omega", "2020-01-01")}),
			want:  "C![a:a2 a:a1 b:b1]",
			ratio: 1,
		},
		{
			// If anything on the date matched by name, the rest are left to the usual rules.
			name: "no pairing when names matched on the date",
			in: input([]Episode{ep("a1", 1, 1, "Pilot", "2020-01-01"), ep("a2", 1, 2, "Alpha", "2020-01-01")},
				[]Episode{ep("b1", 1, 1, "Pilot", "2020-01-01"), ep("b2", 1, 3, "Omega", "2020-01-01")}),
			want:  "M[a:a1 b:b1] C![a:a2 b:b2]",
			ratio: 0.5,
		},
		{
			name: "unnamed joins an existing match group",
			in: Input{Preferred: "a", Providers: []string{"a", "b", "c"}, Episodes: map[string][]Episode{
				"a": {ep("a1", 1, 1, "Pilot", "2020-01-01")},
				"b": {ep("b1", 1, 1, "Pilot", "2020-01-01")},
				"c": {ep("c1", 1, 1, "", "")},
			}},
			want: "M[a:a1 b:b1 c:c1]",
		},
		{
			// The case stage 7 exists for: one provider hasn't titled the episode yet.
			name: "unnamed joins the named episode at its code",
			in: input([]Episode{ep("a1", 4, 1, "", "")},
				[]Episode{ep("b1", 4, 1, "Something", ""), ep("b2", 4, 2, "", "")}),
			want: "M[a:a1 b:b1] U[b:b2]",
		},
		{
			name: "unnamed on both sides match by code",
			in: input([]Episode{ep("a1", 4, 2, "", "")},
				[]Episode{ep("b1", 4, 2, "", "")}),
			want: "M[a:a1 b:b1]",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := Reconcile(tt.in)
			if got := summary(r); got != tt.want {
				t.Errorf("got  %s\nwant %s", got, tt.want)
			}
			if r.Ratio != tt.ratio {
				t.Errorf("ratio = %v, want %v", r.Ratio, tt.ratio)
			}
		})
	}
}

func TestSingleProvider(t *testing.T) {
	r := Reconcile(Input{Preferred: "a", Providers: []string{"a"}, Episodes: map[string][]Episode{"a": {
		ep("2", 1, 2, "Two", "2020-01-08"), ep("1", 1, 1, "One", "2020-01-01"), ep("3", 1, 3, "", ""),
	}}})
	if got := summary(r); got != "M[a:1] M[a:2] M[a:3]" || r.Ratio != 0 {
		t.Errorf("got %s ratio %v, want every episode its own match", got, r.Ratio)
	}
}

// randomInput builds a messy two- or three-provider input from a small vocabulary, so names,
// dates and codes collide in every way the stages care about.
func randomInput(rng *rand.Rand) Input {
	names := []string{"", "Pilot", "The Pilot", "Pilot (1)", "TBA", "Season 1, Episode 2", "Reunion", "Reunions", "Finale"}
	dates := []string{"", "2020-01-01", "2020-01-08", "2021-01-01"}
	in := Input{Preferred: "a", Episodes: map[string][]Episode{}}
	for _, p := range []string{"a", "b", "c"}[:2+rng.IntN(2)] {
		in.Providers = append(in.Providers, p)
		for i := range rng.IntN(8) {
			in.Episodes[p] = append(in.Episodes[p], ep(fmt.Sprintf("%s%d", p, i), rng.IntN(3), 1+rng.IntN(3),
				names[rng.IntN(len(names))], dates[rng.IntN(len(dates))]))
		}
	}
	return in
}

// Every episode, named or not, must come out exactly once, and the same input must always give
// the same output. Go randomizes map iteration, so running each input several times is a real
// check of the second.
func TestPlacementAndDeterminism(t *testing.T) {
	rng := rand.New(rand.NewPCG(1, 2))
	for n := range 500 {
		in := randomInput(rng)
		r := Reconcile(in)

		seen := map[*Episode]int{}
		for _, groups := range [][]Group{r.Matches, r.Conflicts} {
			for _, g := range groups {
				for _, m := range g.Members {
					seen[m.Episode]++
				}
			}
		}
		for _, u := range r.Unmatched {
			seen[u.Episode]++
		}
		for _, p := range in.Providers {
			for i := range in.Episodes[p] {
				if c := seen[&in.Episodes[p][i]]; c != 1 {
					t.Fatalf("input %d: %s:%s placed %d times\n%s", n, p, in.Episodes[p][i].ProviderID, c, summary(r))
				}
			}
		}

		want := summary(r)
		for range 5 {
			if got := summary(Reconcile(in)); got != want {
				t.Fatalf("input %d: nondeterministic\n%s\n%s", n, want, got)
			}
		}
	}
}

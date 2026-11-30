package reconcile

import (
	"math"
	"slices"
	"testing"
)

// Expected values were produced by the previous implementation's normalizer, which is the
// reference these have to agree with, including on non-ASCII titles.
func TestNormalize(t *testing.T) {
	for _, tt := range []struct{ in, normal, aggressive string }{
		{"The Winds of Winter", "windsofwinter", "windsofwinter"},
		{"Mother's Mercy", "mothersmercy", "mothersmercy"},
		{"The Daily Show with Trevor Noah", "dailyshowwithtrevornoah", "dailyshow"},
		{"S.W.A.T.", "swat", "swat"},
		// Stop words are whole words, so "Theory" keeps its "The".
		{"Theory of a Deadman", "theoryofdeadman", "theoryofdeadman"},
		{"Law & Order", "lawandorder", "lawandorder"},
		{"Café Society", "cafésociety", "cafésociety"},
		{"進撃の巨人", "進撃の巨人", "進撃の巨人"},
		// Every way of numbering a part comes out as the bare number, which is a deliberate
		// departure from the reference: providers disagree about this pattern constantly.
		{"Episode 3 (Part 1)", "episode31", "episode3"},
		{"Stan of Arabia (1)", "stanofarabia1", "stanofarabia"},
		{"Stan of Arabia: Part 1", "stanofarabia1", "stanofarabia1"},
		{"Heart of Archness: Part III", "heartofarchness3", "heartofarchness3"},
		{"The Final Page: Part Two", "finalpage2", "finalpage2"},
		{"Finale Pt. 1", "finale1", "finale1"},
		// Only after "part", and only as a whole word.
		{"Part of the Problem", "partofproblem", "partofproblem"},
		{"Departure 2", "departure2", "departure2"},
		{"Season 1, Episode 7", "season1episode7", "season1episode7"},
		{"  The  ", "", ""},
		// Dated shows sometimes lead with the air date. Only the aggressive form drops it.
		{"February 14, 2021: Next Pandemic", "february142021nextpandemic", "nextpandemic"},
		{"Sept. 5 2021 - Raids", "sept52021raids", "raids"},
		{"2021-02-14: Meatpacking", "20210214meatpacking", "meatpacking"},
		{"May Day: A Story", "maydaystory", "maydaystory"},
		// The host suffix match is case-sensitive, as it always was.
		{"Daily Show With Jon Stewart", "dailyshowwithjonstewart", "dailyshowwithjonstewart"},
	} {
		if got := Normalize(tt.in); got != tt.normal {
			t.Errorf("Normalize(%q) = %q, want %q", tt.in, got, tt.normal)
		}
		if got := NormalizeAggressive(tt.in); got != tt.aggressive {
			t.Errorf("NormalizeAggressive(%q) = %q, want %q", tt.in, got, tt.aggressive)
		}
	}
}

func TestSimilarity(t *testing.T) {
	corpus := []string{"", "a", "ab", "windsofwinter", "windsofwinterpart1", "mothersmercy",
		"dailyshow", "dailyshowwithtrevornoah", "aaaa", "aaab", "進撃の巨人", "進撃の巨人2"}
	for _, a := range corpus {
		if got := Similarity(a, a); got != 1 {
			t.Errorf("Similarity(%q, itself) = %v, want 1", a, got)
		}
		// Symmetry is what lets both sides of a pair compute the same group key.
		for _, b := range corpus {
			if Similarity(a, b) != Similarity(b, a) {
				t.Errorf("Similarity is asymmetric for %q and %q", a, b)
			}
		}
	}

	for _, tt := range []struct {
		a, b string
		want float64
	}{
		// The shape of disagreement that actually happens: one provider appends a part suffix.
		// 12 shared bigrams of 12 and 17.
		{"windsofwinter", "windsofwinterpart1", 24.0 / 29},
		{"abc", "xyz", 0},
		// Bigrams are a multiset: "aaaa" has three "aa", "aaab" two, so two are shared.
		{"aaaa", "aaab", 4.0 / 6},
		{"a", "b", 0},
	} {
		if got := Similarity(tt.a, tt.b); math.Abs(got-tt.want) > 1e-9 {
			t.Errorf("Similarity(%q, %q) = %v, want %v", tt.a, tt.b, got, tt.want)
		}
	}
	if Similarity("windsofwinter", "windsofwinterpart1") < cutoffSameDate {
		t.Error("a part suffix falls below the same-date cutoff")
	}
}

func TestCloseMatches(t *testing.T) {
	got := CloseMatches("windsofwinter", []string{"zzz", "windsofwinterpart1", "windsofwinter", "windsofwintr"}, 10, cutoffSameDate)
	if want := []string{"windsofwinter", "windsofwintr", "windsofwinterpart1"}; !slices.Equal(got, want) {
		t.Errorf("got %v, want %v best first", got, want)
	}
	// Equal scores break ties by the string, ascending.
	if got := CloseMatches("ab", []string{"abd", "abc"}, 10, 0.5); !slices.Equal(got, []string{"abc", "abd"}) {
		t.Errorf("tie order = %v", got)
	}
	if got := CloseMatches("windsofwinter", []string{"windsofwinter", "windsofwinterpart1"}, 1, 0); len(got) != 1 {
		t.Errorf("n=1 returned %v", got)
	}
}

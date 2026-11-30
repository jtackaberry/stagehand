package reconcile

import (
	"cmp"
	"slices"
)

// The cutoffs are calibrated against Similarity, so changing the metric means recalibrating
// them. The relationship between them matters more than either value: the rescue cutoff is
// looser because the episodes it compares already agree on code and air date, leaving the name
// as the only doubt.
//
// Calibrated 2026-11-29 over every name pair the stages compared across seventeen real series,
// about 6,000 pairs. Dice agreed with the Ratcliff/Obershelp ratio the original cutoffs of 0.80
// and 0.70 were tuned with on 98% of them, and runs a little stricter on the rest: name
// variants ("Jim Belushi" and "James Belushi"), retranslated titles, and prefixes such as
// "Junior Edition" that one provider adds. Every pair the lowered cutoffs newly admit was, by
// inspection, the same episode, and the same-date cutoff still has headroom to 0.70.
const (
	cutoffSameDate = 0.75 // names of episodes sharing an air date
	cutoffRescue   = 0.60 // names of episodes sharing an air date and a code
)

// Similarity returns how alike two names are, from 0 to 1, as the Sørensen-Dice coefficient
// over character bigrams: twice the shared bigrams over the total. Bigrams are counted as a
// multiset, so repeats count, and it works on runes so non-ASCII names behave.
//
// Dice has the same shape as the Ratcliff/Obershelp ratio the cutoffs were first tuned with,
// shared content over total content, so it scores the kinds of disagreement providers have
// similarly. It's also symmetric, which the algorithm relies on: both sides of a pair must
// compute the same group key.
func Similarity(a, b string) float64 {
	if a == b {
		return 1
	}
	ra, rb := []rune(a), []rune(b)
	if len(ra) < 2 || len(rb) < 2 {
		// Too short for bigrams. Equal strings were handled above.
		return 0
	}
	counts := make(map[[2]rune]int, len(ra))
	for i := 0; i < len(ra)-1; i++ {
		counts[[2]rune{ra[i], ra[i+1]}]++
	}
	shared := 0
	for i := 0; i < len(rb)-1; i++ {
		bg := [2]rune{rb[i], rb[i+1]}
		if counts[bg] > 0 {
			counts[bg]--
			shared++
		}
	}
	return float64(2*shared) / float64(len(ra)-1+len(rb)-1)
}

// CloseMatches returns up to n of possibilities scoring at least cutoff against word, best
// first, with ties broken by the string ascending so the result is deterministic.
func CloseMatches(word string, possibilities []string, n int, cutoff float64) []string {
	type scored struct {
		s     string
		score float64
	}
	var hits []scored
	for _, p := range possibilities {
		if score := Similarity(word, p); score >= cutoff {
			hits = append(hits, scored{p, score})
		}
	}
	slices.SortFunc(hits, func(a, b scored) int {
		return cmp.Or(cmp.Compare(b.score, a.score), cmp.Compare(a.s, b.s))
	})
	out := make([]string, 0, min(n, len(hits)))
	for _, h := range hits[:min(n, len(hits))] {
		out = append(out, h.s)
	}
	return out
}

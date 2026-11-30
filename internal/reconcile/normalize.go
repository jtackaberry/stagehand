// Package reconcile decides which episodes from different providers describe the same episode.
//
// Providers disagree: about numbering when one splits a season the other doesn't, about air
// dates by a day or a country, about titles in punctuation and placeholders. The algorithm
// here groups episodes across providers from what they do agree on, and reports how much they
// disagree, which is what tells a user their preferred provider may be the wrong one for a
// series. The same verdict decides whether a candidate series on another provider is the same
// show at all.
//
// It does no I/O: episode lists in, verdict out. That keeps a heuristic this involved testable
// against a golden corpus. It logs at trace level only, as an aid to development, and anything
// a person should read goes in the result instead.
package reconcile

import (
	"regexp"
	"strings"
)

var (
	// parenthesized removes "(Part 1)" and the like in aggressive normalization.
	parenthesized = regexp.MustCompile(`\([^)]+\)`)
	// hostSuffix removes a "with Firstname Lastname" suffix, so "The Daily Show with Jon
	// Stewart" and "The Daily Show" compare equal in aggressive normalization. Hardcoded
	// English, and none the worse for it. It runs before lowercasing, so it's case-sensitive.
	hostSuffix = regexp.MustCompile(`with +[\p{L}\p{N}_]+ +[\p{L}\p{N}_]+`)
	// nonWord matches anything but a letter, digit or underscore, in any script. Unicode
	// classes rather than RE2's ASCII \W, so a title in Japanese or with accents keeps its
	// letters instead of normalizing to nothing, and so to the same thing as every other.
	nonWord = regexp.MustCompile(`[^\p{L}\p{N}_]`)
	// datePrefix removes a leading air date, as in "February 14, 2021: Next Pandemic", which is
	// how some providers title episodes of dated shows while others use only the topic.
	// partNumber matches the many ways providers number the parts of a multi-part episode:
	// "(2)", "Part 2", "Pt. 2", "Part Two", "Part II". Each becomes the bare number, so "Stan of
	// Arabia (1)" and "Stan of Arabia: Part 1" normalize alike instead of narrowly failing to.
	partNumber = regexp.MustCompile(`(?i)\b(?:part|pt)\.?\s*(\d+|one|two|three|four|five|i{1,3}|iv|v)\b|\((\d+)\)`)
	datePrefix = regexp.MustCompile(`(?i)^\s*(?:(?:jan|feb|mar|apr|may|jun|jul|aug|sep|oct|nov|dec)[a-z]*\.? +\d{1,2},? +\d{4}|\d{4}-\d{2}-\d{2})\s*[:\-–—]\s*`)
)

// Normalize reduces a name to a comparison token: lowercase, no punctuation, no stop words, no
// spaces. "The Winds of Winter" becomes "windsofwinter".
func Normalize(name string) string {
	name = partNumber.ReplaceAllStringFunc(name, partDigits)
	// Order matters. Dots go before other punctuation becomes spaces, which is why "S.W.A.T."
	// becomes "swat" rather than "s w a t". Stop words go before spaces are removed, since
	// they're found as whole words.
	name = strings.ReplaceAll(name, "&", "and")
	name = strings.ReplaceAll(name, ".", "")
	name = strings.ToLower(name)
	name = nonWord.ReplaceAllString(name, " ")
	words := strings.Fields(name)
	kept := words[:0]
	for _, w := range words {
		if w != "the" && w != "a" {
			kept = append(kept, w)
		}
	}
	return strings.Join(kept, "")
}

var partWords = map[string]string{
	"one": "1", "two": "2", "three": "3", "four": "4", "five": "5",
	"i": "1", "ii": "2", "iii": "3", "iv": "4", "v": "5",
}

// partDigits rewrites one part-number match as " N ", spaced so it can't fuse with a
// neighbouring word before spaces are removed anyway.
func partDigits(m string) string {
	sub := partNumber.FindStringSubmatch(m)
	n := sub[1]
	if n == "" {
		n = sub[2]
	}
	if w, ok := partWords[strings.ToLower(n)]; ok {
		n = w
	}
	return " " + n + " "
}

// NormalizeAggressive is Normalize after also removing parenthesized text, a "with Two Words"
// suffix and a leading air date. It's for the looser comparison used once episodes already
// agree on code and air date, which is also what makes discarding a date in the title safe.
func NormalizeAggressive(name string) string {
	name = datePrefix.ReplaceAllString(name, "")
	name = parenthesized.ReplaceAllString(name, "")
	name = hostSuffix.ReplaceAllString(name, "")
	return Normalize(name)
}

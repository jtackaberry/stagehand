package search

import (
	"cmp"
	"golang.org/x/text/language"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"go.urandom.ca/stagehand/internal/tv"
)

// Match is what a release name says about which episodes a file holds.
type Match struct {
	// Episodes are the ids of the requested episodes the file covers.
	Episodes []int64
	// Span is how many episodes the file covers in total, requested or not. A file holding
	// e02 and e03 is a double even when only e02 was asked for.
	Span int
	// ByFilename is false when the filename said nothing useful and the post subject did.
	ByFilename bool
	// TagsFrom is the index of the first filename token after the start of the episode code,
	// where release tags begin. Scoring ignores the tokens before it, so a series called "Web
	// Therapy" doesn't make every release look like a WEB release. Zero for a subject match,
	// where the filename has no code and so no known title to skip.
	TagsFrom int
	// Possible says the name failed the title rule, and matched only by the looser rule for
	// possible matches: the title at the start, then a few extra words, then the code. Extra
	// is those words. A possible match is never downloaded unless the user chooses it.
	Possible bool
	Extra    []string
}

// MatchCandidate works out which of the requested episodes a candidate holds, from its filename
// or, failing that, its post subject. It reports false when neither names one of them.
//
// The title rule accepts every title the series has: its name, the user's spellings and the
// providers' alternative titles. The looser rule for possible matches tries only the name and
// spellings. An alternative title is a name the series is known by, so a release that needs a
// detour from it is no likelier to be this series than one that detours from the name.
//
// The title rule is tried first, on the filename and then the subject. Only a name it finds no
// code in at all is tried under the rule for possible matches, the same way round. So a
// possible match is a release that fails the title rule on the title alone: one whose name
// the title rule reads as naming some episode, right or wrong, is settled by it.
func MatchCandidate(s SeriesRef, eps []EpisodeRef, c tv.Candidate) (Match, bool) {
	titles := s.titleSpecs()
	strict := append(slices.Clone(titles), s.altTitleSpecs()...)
	if m, ok, found := matchTier(strict, s, eps, c, matchName); found {
		return m, ok
	}
	m, ok, _ := matchTier(titles, s, eps, c, matchPossible)
	m.Possible = ok
	return m, ok
}

// matchTier applies one rule, by which match finds a code in a name, to the candidate's
// filename and then its subject. found says either named an episode at all.
func matchTier(titles []titleSpec, s SeriesRef, eps []EpisodeRef, c tv.Candidate,
	match func([]titleSpec, SeriesRef, []EpisodeRef, string) (Match, bool)) (m Match, ok, found bool) {
	if m, found := match(titles, s, eps, c.Filename); found {
		// The tokenization is the same one scoring will do, so the index carries over.
		// A filename naming some other episode settles it. Falling back to the subject then
		// would be wrong, because subjects often name a whole pack ("S01E01-E09 [07/09]").
		m.ByFilename = true
		return m, len(m.Episodes) > 0, true
	}
	if c.Subject != "" {
		if m, found := match(titles, s, eps, c.Subject); found {
			m.TagsFrom = 0
			return m, len(m.Episodes) > 0, true
		}
	}
	return Match{}, false, false
}

// matchName finds the first episode code in name that the title names, and maps it onto the
// requested episodes. It reports whether it found a code at all, which the caller needs to tell
// "names no episode" from "names one we didn't ask for".
//
// Scanning on past a code the title doesn't lead up to is what lets a numeric title like "24"
// or "1923" match: its own token is tried as a code first, fails the title test, and the real
// code further along wins.
func matchName(titles []titleSpec, s SeriesRef, eps []EpisodeRef, name string) (Match, bool) {
	toks := tokenize(name)
	for i := range toks {
		if !slices.ContainsFunc(titles, func(t titleSpec) bool { return t.names(toks[:i]) }) {
			continue
		}
		// A bare number is only ever read as absolute here, straight after the title (and
		// perhaps a year), which is where absolute-numbered releases put it. Anywhere else
		// it's more likely part of a tag ("DDP5.1"), a season-relative number ("S2 - 05"), or
		// a part count.
		code, ok := parseCode(toks, i, s.Absolute)
		if !ok {
			continue
		}
		m := Match{Span: code.span(), TagsFrom: i + 1}
		for _, e := range eps {
			if code.covers(e, s) {
				m.Episodes = append(m.Episodes, e.ID)
			}
		}
		// The first code the title precedes is the file's code, whether or not it's one we
		// asked for. Looking further would find things like "5.1" in an audio tag.
		return m, true
	}
	return Match{}, false
}

// maxExtra is the most words a possible match may have between the title and the code. More
// than that and the title is more likely the start of some other show's name.
const maxExtra = 4

// joiners are words that, starting the extra words, make them another show's title rather
// than a detour from this one's: "House of Cards", "Lost in Space", "Sherlock vs ...". Over
// the series measured, every extra-words run starting with one was another show.
var joiners = map[string]bool{"of": true, "in": true, "with": true, "on": true, "and": true, "to": true,
	"for": true, "at": true, "from": true, "vs": true}

// matchPossible is matchName under the looser rule for possible matches: the title (with any
// year or country after it) where the title rule wants it at the start of the name, then one
// to maxExtra words that aren't an episode code, then the code. A year or country among the
// extra words must still agree with the title's own, so "Doctor.Who.2024.Special.S01E01"
// isn't a possible match for Doctor Who (2005).
//
// Codes are read as the title rule reads them, except that a bare number is never taken for
// an absolute one: the title rule only does that straight after the title, and after extra
// words it's as likely part of a name.
func matchPossible(titles []titleSpec, s SeriesRef, eps []EpisodeRef, name string) (Match, bool) {
	toks := tokenize(name)
	for i := range toks {
		code, ok := parseCode(toks, i, false)
		if !ok {
			continue
		}
		// The fewest extra words that put a title at the start, so the title takes all it can.
		for n := 1; n <= maxExtra && n <= i; n++ {
			extra := toks[i-n : i]
			if joiners[extra[0].text] {
				continue
			}
			if !slices.ContainsFunc(titles, func(t titleSpec) bool {
				return t.agrees(extra) && !t.otherCountry(extra) && t.names(toks[:i-n])
			}) {
				continue
			}
			m := Match{Span: code.span(), TagsFrom: i + 1}
			for _, t := range extra {
				m.Extra = append(m.Extra, t.text)
			}
			for _, e := range eps {
				if code.covers(e, s) {
					m.Episodes = append(m.Episodes, e.ID)
				}
			}
			return m, true
		}
		// The first code is the file's code, as for the title rule. Any later one is
		// further from the title, so it can't do better.
		return Match{}, false
	}
	return Match{}, false
}

// otherCountry reports whether, for a title with a country qualifier, the extra words are just
// another country's code: "The.Office.PL" is the Polish version, not The Office (US). Only in
// the possible tier, and only for a qualified title. Widening countryTags instead would loosen
// strict matching, which accepts any country tag after an unqualified title. A language name
// ("Hindi") isn't a country, and may well be this show dubbed.
func (t titleSpec) otherCountry(extra []token) bool {
	if t.country == "" || len(extra) != 1 || len(extra[0].text) != 2 || extra[0].text == t.country {
		return false
	}
	r, err := language.ParseRegion(extra[0].text)
	return err == nil && r.IsCountry()
}

// agrees reports whether the year and country tags among toks agree with the title's own,
// where it has one of that kind.
func (t titleSpec) agrees(toks []token) bool {
	for _, tok := range toks {
		switch {
		case reYear.MatchString(tok.text) && t.year != "" && tok.text != t.year:
			return false
		case countryTags[tok.text] && t.country != "" && tok.text != t.country:
			return false
		}
	}
	return true
}

// token is a run of letters and digits in a release name, lowercased, with the separator that
// preceded it. The separator matters only for '-', which joins a range.
type token struct {
	text string
	sep  rune // 0 at the start of the name
	// spaced is set when whitespace surrounds the separator. A bare number continues a range
	// only after a tight dash: "S01E02-03" is a double, but in "S01E02 - 5 Days" the 5 is
	// the start of the episode's title.
	spaced bool
	// bracketed is set when a bracket or quote is among the separators, as when a name
	// starts after "[Group] " or inside a post subject's quotes.
	bracketed bool
	// plus is set when a '+' follows the token directly, which is the only thing that tells
	// HDR10+ from HDR10 once the punctuation is gone.
	plus bool
}

// tightDash reports whether t follows a '-' with no whitespace around it.
func (t token) tightDash() bool {
	return t.sep == '-' && !t.spaced
}

// apostrophes are dropped rather than treated as separators, so "Grey's" and "Greys" are the
// same word.
func isApostrophe(r rune) bool {
	return r == '\'' || r == '\u2019' || r == '\u2018' || r == '\u02bc'
}

// tokenize splits a release name or title into tokens, after repairing a mis-encoded name and
// folding away accents (see fold.go). Ranking reads tags from the same tokens, so the index a
// match hands it still lines up.
func tokenize(s string) []token {
	s = foldAccents(repairEncoding(s))
	var toks []token
	var b strings.Builder
	var sep rune
	var spaced, bracketed bool
	flush := func() {
		if b.Len() > 0 {
			toks = append(toks, token{text: b.String(), sep: sep, spaced: spaced, bracketed: bracketed})
			b.Reset()
			sep, spaced, bracketed = 0, false, false
		}
	}
	for _, r := range s {
		switch {
		case isApostrophe(r):
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			b.WriteRune(unicode.ToLower(r))
		default:
			if r == '+' && b.Len() > 0 {
				flush()
				toks[len(toks)-1].plus = true
			}
			flush()
			// Keep a '-' among a run of separators, as in "E02 - E03".
			if unicode.IsSpace(r) {
				spaced = true
			}
			if strings.ContainsRune(`[]()"{}`, r) {
				bracketed = true
			}
			if sep != '-' {
				sep = r
			}
		}
	}
	flush()
	return joinInitialisms(toks)
}

// joinInitialisms merges runs of single letters joined by punctuation into one token, so
// "S.H.I.E.L.D." reads as "shield", the way most releases spell it. Spaced letters ("A B")
// are left alone, since those are more likely separate words.
func joinInitialisms(toks []token) []token {
	single := func(t token) bool {
		r := []rune(t.text)
		return len(r) == 1 && unicode.IsLetter(r[0])
	}
	out := toks[:0]
	for i := 0; i < len(toks); i++ {
		j := i + 1
		for single(toks[i]) && j < len(toks) && single(toks[j]) && !unicode.IsSpace(toks[j].sep) && !toks[j].spaced {
			j++
		}
		if j-i < 2 {
			out = append(out, toks[i])
			continue
		}
		var b strings.Builder
		for _, t := range toks[i:j] {
			b.WriteString(t.text)
		}
		out = append(out, token{text: b.String(), sep: toks[i].sep, spaced: toks[i].spaced, bracketed: toks[i].bracketed})
		i = j - 1
	}
	return out
}

var (
	parentheses = regexp.MustCompile(`\s*\([^)]*\)`)
	// stopWords are dropped from titles, and skipped in release names, since releases spell
	// them inconsistently. "and" is here because "&" is a separator: "Law & Order" is
	// released as "Law.and.Order".
	stopWords = map[string]bool{"a": true, "an": true, "the": true, "and": true}
)

// TitleTokens normalizes a series title into the words a release name must contain.
// Parenthesized text goes, since it's usually a year or country that releases spell
// inconsistently or not at all, and so do the stop words.
func TitleTokens(title string) []string {
	var words []string
	for _, t := range tokenize(parentheses.ReplaceAllString(title, "")) {
		if !stopWords[t.text] {
			words = append(words, t.text)
		}
	}
	return words
}

// countryTags are the country qualifiers releases and titles use to tell versions of a show
// apart.
var countryTags = map[string]bool{"us": true, "uk": true, "au": true, "nz": true, "ca": true}

// titleSpec is a series title as matching needs it: its words, and the year or country its
// parenthetical gives, which tell it from other shows of the same name.
type titleSpec struct {
	words         []string
	joined        string
	year, country string
}

// titleSpecs are the name and the user's spellings, each in its German spelling too.
func (s SeriesRef) titleSpecs() []titleSpec {
	var out []titleSpec
	for _, t := range s.MatchTitles() {
		out = append(out, spellings(t)...)
	}
	return out
}

// altTitleSpecs are the providers' alternative titles, each borrowing the name's year and
// country where it has none of that kind. Otherwise a translation like "Dark Matter", listed for
// Dark Matter (2024), would accept the 2015 show's releases, which the name rejects. The user's
// spellings don't borrow, since the user wrote them to mean exactly what they say.
func (s SeriesRef) altTitleSpecs() []titleSpec {
	name := parseTitle(s.Name)
	var out []titleSpec
	for _, a := range s.AltTitles {
		for _, t := range spellings(a) {
			t.year, t.country = cmp.Or(t.year, name.year), cmp.Or(t.country, name.country)
			if t.joined != "" {
				out = append(out, t)
			}
		}
	}
	return out
}

// spellings is a title as matching reads it, and in its German spelling when that differs.
func spellings(title string) []titleSpec {
	out := []titleSpec{parseTitle(title)}
	if g := germanSpelling(title); g != "" {
		out = append(out, parseTitle(g))
	}
	return out
}

func parseTitle(title string) titleSpec {
	t := titleSpec{words: TitleTokens(title)}
	t.joined = strings.Join(t.words, "")
	for _, m := range parentheses.FindAllString(title, -1) {
		for _, tok := range tokenize(m) {
			switch {
			case reYear.MatchString(tok.text):
				t.year = tok.text
			case countryTags[tok.text]:
				t.country = tok.text
			}
		}
	}
	return t
}

// names reports whether the tokens before an episode code name this series.
//
// The title has to be the last thing before the code, give or take a year or country, so
// "House" doesn't match "The Haunting of Hill House" or "Tiny House Hunters", and "Lost" doesn't
// match "Lost Girl". In order, ignoring stop words, and spelled word by word or run together
// ("Lost.Girl", "lostgirl").
//
// A year or country after it must agree with the title's own, when the title has one of that
// kind: "The Office (US)" isn't "The.Office.UK", and "Doctor Who (2005)" isn't
// "Doctor.Who.2024", which is numbered from its own season one.
//
// Before the title, only a release group tag is allowed: something bracketed ("[Group] Show"),
// or a single token joined by a dash ("tvr-show"), at the start or after a bracket. A post
// subject's quoted or parenthesized filename counts as bracketed, so the subject's own prefix
// doesn't matter.
func (t titleSpec) names(pre []token) bool {
	k := len(pre)
	for k > 0 {
		tok := pre[k-1].text
		switch {
		case reYear.MatchString(tok):
			if t.year != "" && tok != t.year {
				return false
			}
		case countryTags[tok]:
			if t.country != "" && tok != t.country {
				return false
			}
		default:
			goto title
		}
		k--
	}
title:
	// Walk back over the title, accumulating what's been read, until it spells the title.
	acc := ""
	for acc != t.joined {
		if k == 0 {
			return false
		}
		tok := pre[k-1].text
		k--
		if stopWords[tok] {
			continue
		}
		acc = tok + acc
		if !strings.HasSuffix(t.joined, acc) {
			return false
		}
	}
	for k > 0 && stopWords[pre[k-1].text] {
		k--
	}
	switch {
	case k == 0:
		return true
	case pre[k].bracketed:
		return true
	default:
		// A group token dashed onto the title, at the start or itself after a bracket.
		return pre[k].tightDash() && (k == 1 || pre[k-1].bracketed)
	}
}

type codeKind int

const (
	codeEpisode codeKind = iota
	codeDate
	codeAbsolute
)

// code is an episode code parsed from a release name.
type code struct {
	kind   codeKind
	season int
	// numbers are episode numbers for codeEpisode, absolute numbers for codeAbsolute.
	numbers []int
	date    string
}

func (c code) span() int {
	if c.kind == codeDate {
		return 1
	}
	return len(c.numbers)
}

// covers reports whether the code names e.
//
// Long-running anime is often posted as "S13E1050": the provider's season, but the absolute
// episode. So in an absolute series, an episode number too big for the season it's paired with
// is read as an absolute number. Only too big, and only for a season we know the length of,
// since in a show with long seasons "S02E150" is just that.
func (c code) covers(e EpisodeRef, s SeriesRef) bool {
	switch c.kind {
	case codeEpisode:
		if e.Season == c.season && slices.Contains(c.numbers, e.Episode) {
			return true
		}
		last, known := s.LastEpisode[c.season]
		return s.Absolute && known && e.Absolute > last && slices.Contains(c.numbers, e.Absolute)
	case codeDate:
		return e.Airdate == c.date
	default:
		return e.Absolute > 0 && slices.Contains(c.numbers, e.Absolute)
	}
}

// maxRange bounds a range like E02-E05. Anything wider is more likely a misread than a file
// holding a dozen episodes.
const maxRange = 10

var (
	// s01e02, s01e02e03, s01ep02, s01e02v2, and a bare s01 to be followed by e02. Four-digit
	// seasons exist where a provider numbers seasons by year.
	reSeasonEpisode = regexp.MustCompile(`^s(\d{1,4})((?:ep?\d{1,4})*)(?:v\d)?$`)
	// 1x02, 1x02x03, 1x02v2. The episode needs two digits so "2x4"-ish noise doesn't qualify,
	// and the season is at most two so 1920x1080 doesn't either.
	reCross    = regexp.MustCompile(`^(\d{1,2})((?:x\d{2,4})+)(?:v\d)?$`)
	reEpisodes = regexp.MustCompile(`ep?(\d{1,4})`)
	reCrossEps = regexp.MustCompile(`x(\d{2,4})`)
	// A continuation: e03 in a list or range, or a bare 03 after a '-'.
	reMoreEp   = regexp.MustCompile(`^ep?(\d{1,4})(?:v\d)?$`)
	reNumber   = regexp.MustCompile(`^\d{1,4}$`)
	reAbsolute = regexp.MustCompile(`^(?:e|ep)?(\d{1,4})(?:v\d)?$`)
)

// parseCode reads an episode code starting at toks[i], in any of the forms release names use.
func parseCode(toks []token, i int, absolute bool) (code, bool) {
	if c, ok := parseSeasonEpisode(toks, i); ok {
		return c, true
	}
	if c, ok := parseCross(toks, i); ok {
		return c, true
	}
	if c, ok := parseDate(toks, i); ok {
		return c, true
	}
	if absolute {
		return parseAbsolute(toks, i)
	}
	return code{}, false
}

func atoi(s string) int {
	n, _ := strconv.Atoi(s)
	return n
}

func parseSeasonEpisode(toks []token, i int) (code, bool) {
	m := reSeasonEpisode.FindStringSubmatch(toks[i].text)
	if m == nil {
		return code{}, false
	}
	c := code{kind: codeEpisode, season: atoi(m[1])}
	for _, e := range reEpisodes.FindAllStringSubmatch(m[2], -1) {
		c.numbers = append(c.numbers, atoi(e[1]))
	}
	next := i + 1
	// "S01.E02" and "S01 E02" split the code across two tokens, and anime releases often
	// write "S2 - 05".
	if len(c.numbers) == 0 {
		if next >= len(toks) {
			return code{}, false
		}
		e := reMoreEp.FindStringSubmatch(toks[next].text)
		switch {
		case e != nil:
			c.numbers = append(c.numbers, atoi(e[1]))
		case toks[next].sep == '-' && reNumber.MatchString(toks[next].text):
			c.numbers = append(c.numbers, atoi(toks[next].text))
		default:
			return code{}, false
		}
		next++
	}
	// "S01E02-S01E03" repeats the season in the continuation, which has to agree.
	sameSeason := func(t string) (int, bool) {
		m := reSeasonEpisode.FindStringSubmatch(t)
		if m == nil || atoi(m[1]) != c.season {
			return 0, false
		}
		eps := reEpisodes.FindAllStringSubmatch(m[2], -1)
		if len(eps) != 1 {
			return 0, false
		}
		return atoi(eps[0][1]), true
	}
	c.numbers = extend(c.numbers, toks[next:], reMoreEp, sameSeason)
	return c, true
}

func parseCross(toks []token, i int) (code, bool) {
	m := reCross.FindStringSubmatch(toks[i].text)
	if m == nil {
		return code{}, false
	}
	season := atoi(m[1])
	c := code{kind: codeEpisode, season: season}
	for _, e := range reCrossEps.FindAllStringSubmatch(m[2], -1) {
		c.numbers = append(c.numbers, atoi(e[1]))
	}
	// "1x02-1x03" repeats the season in the continuation, which has to agree.
	sameSeason := func(t string) (int, bool) {
		m := reCross.FindStringSubmatch(t)
		if m == nil || atoi(m[1]) != season || strings.Count(m[2], "x") != 1 {
			return 0, false
		}
		return atoi(m[2][1:]), true
	}
	c.numbers = extend(c.numbers, toks[i+1:], nil, sameSeason)
	return c, true
}

// extend reads the continuations of an episode code: further episodes in a list (e03) or the
// end of a range (-e05, -05). A bare number only continues after a tight '-', so neither
// "S01E02.2020" nor "S01E02 - 5 Days" reads as a range.
//
// The continuation has to be the whole token, so "S01E02-720p" stops at the 720p. A range
// that runs backwards or wider than maxRange is treated as unreadable, and the code is just
// what came before it.
func extend(numbers []int, rest []token, prefixed *regexp.Regexp, alt func(string) (int, bool)) []int {
	for _, t := range rest {
		n, ok := 0, false
		if prefixed != nil {
			if m := prefixed.FindStringSubmatch(t.text); m != nil {
				n, ok = atoi(m[1]), true
			}
		}
		if !ok && alt != nil {
			n, ok = alt(t.text)
		}
		if !ok && t.tightDash() && reNumber.MatchString(t.text) {
			n, ok = atoi(t.text), true
		}
		if !ok {
			return numbers
		}
		last := numbers[len(numbers)-1]
		if t.sep != '-' {
			if n <= last {
				return numbers
			}
			numbers = append(numbers, n)
			continue
		}
		if n <= last || n-last > maxRange {
			return numbers
		}
		for e := last + 1; e <= n; e++ {
			numbers = append(numbers, e)
		}
	}
	return numbers
}

var reYear = regexp.MustCompile(`^(19|20)\d\d$`)

// parseDate reads year, month and day as three tokens. Day-first and month-first orders can't
// be told apart reliably, and daily-show releases put the year first anyway.
func parseDate(toks []token, i int) (code, bool) {
	if i+2 >= len(toks) || !reYear.MatchString(toks[i].text) {
		return code{}, false
	}
	month, day := toks[i+1].text, toks[i+2].text
	if len(month) != 2 || len(day) != 2 {
		return code{}, false
	}
	date := toks[i].text + "-" + month + "-" + day
	if _, err := time.Parse(time.DateOnly, date); err != nil {
		return code{}, false
	}
	return code{kind: codeDate, date: date}, true
}

// parseAbsolute reads a bare absolute number, optionally prefixed with e or ep, and its range.
// The caller only asks when the number directly follows the title. A year-like number is
// refused, since release names carry years far more often than episode numbers in that range.
func parseAbsolute(toks []token, i int) (code, bool) {
	m := reAbsolute.FindStringSubmatch(toks[i].text)
	if m == nil || reYear.MatchString(m[1]) {
		return code{}, false
	}
	// "[1/45]" is a part count in a post subject, not an episode.
	if i+1 < len(toks) && toks[i+1].sep == '/' {
		return code{}, false
	}
	numbers := extend([]int{atoi(m[1])}, toks[i+1:], reMoreEp, nil)
	return code{kind: codeAbsolute, numbers: numbers}, true
}

package reconcile

import (
	"cmp"
	"fmt"
	"regexp"
	"slices"

	"go.urandom.ca/stagehand/internal/log"
)

// Episode is one provider's view of one episode: only what the algorithm reads. No overview,
// so a captured input can't carry a provider's descriptions into test data.
type Episode struct {
	ProviderID     string `json:"id"`
	Season         int    `json:"season"`
	Episode        int    `json:"episode"`
	AbsoluteNumber int    `json:"absolute,omitempty"` // zero when the provider doesn't supply one
	Name           string `json:"name,omitempty"`
	// OriginalName is the title in the series' own language when Name is a translation, for
	// providers that offer both. Comparisons by similarity try it as well, since another provider
	// may use the original.
	OriginalName string `json:"original_name,omitempty"`
	Airdate      string `json:"airdate,omitempty"` // YYYY-MM-DD, empty when unknown
}

// Ref identifies one provider's episode. Episode is a pointer because the algorithm compares
// identity, not value: two providers can hold value-identical episodes, and they're still two.
type Ref struct {
	Provider string   `json:"provider"`
	Episode  *Episode `json:"episode"`
}

// Group is a set of episodes placed together, as a match or as a conflict.
type Group struct {
	Members []Ref `json:"members"`
	// Real is set on a conflict group that represents genuine disagreement: two or more
	// providers, at least one episode outside season 0, and a known air date. Only real
	// conflicts count towards the ratio and flag episodes as conflicted.
	Real bool `json:"real,omitempty"`
	// Stage and Why say how the group came about, for --explain and for making test failures
	// readable. Nothing may branch on them.
	Stage int    `json:"stage"`
	Why   string `json:"why"`
}

// Input is every provider's episode list for one series.
//
// It's also the interchange format for captured inputs, which is why it has JSON names.
type Input struct {
	// Preferred is the provider whose numbering is authoritative.
	Preferred string `json:"preferred"`
	// Providers lists the providers with data, preferred first. The order is also the order
	// episodes are considered in, which keeps the result deterministic.
	Providers []string `json:"providers"`
	// Episodes maps provider name to that provider's episodes.
	Episodes map[string][]Episode `json:"episodes"`
}

// Result is the reconciler's verdict.
type Result struct {
	Matches   []Group `json:"matches"`
	Conflicts []Group `json:"conflicts"`
	Unmatched []Ref   `json:"unmatched"`

	// RealConflicts counts the conflict groups with Real set.
	RealConflicts int `json:"real_conflicts"`
	// Ratio is RealConflicts over RealConflicts plus the comparable match groups (those with
	// members from two or more providers and at least one outside season 0). Zero when there's
	// nothing to compare.
	Ratio float64 `json:"ratio"`
}

// groupKey identifies a group while the algorithm builds it. "No name" and "no date" are
// distinct from an empty name or date, because the stages use both.
type groupKey struct {
	name    string
	hasName bool
	date    string
	hasDate bool
}

func (k groupKey) compare(o groupKey) int {
	return cmp.Or(compareBool(k.hasName, o.hasName), cmp.Compare(k.name, o.name),
		compareBool(k.hasDate, o.hasDate), cmp.Compare(k.date, o.date))
}

// entry is a ref with its normalized name, for the index and unmatched list. alt is the
// normalized original-language name, when the episode has one that differs.
type entry struct {
	Ref
	nn  string
	alt string
}

// words lists the names an entry can be compared by, its own first.
func (e entry) words() []string {
	if e.alt != "" {
		return []string{e.nn, e.alt}
	}
	return []string{e.nn}
}

// building is a group under construction.
type building struct {
	refs  []Ref
	stage int
	why   string
}

type state struct {
	in        Input
	matches   map[groupKey]*building
	conflicts map[groupKey]*building
	unmatched []entry
	names     map[string][]entry
	dates     map[string][]entry
	unnamed   []Ref
}

func (s *state) add(groups map[groupKey]*building, k groupKey, stage int, why string, refs ...Ref) {
	b := groups[k]
	if b == nil {
		b = &building{stage: stage, why: why}
		groups[k] = b
	}
	b.refs = append(b.refs, refs...)
}

// Reconcile groups episodes across providers. Any input produces a verdict, so it never fails.
//
// Every group is returned, including ones with no episode from the preferred provider:
// deciding what to store is the caller's business, and filtering here would make --explain
// misreport what the algorithm did.
func Reconcile(in Input) Result {
	s := &state{
		in:        in,
		matches:   map[groupKey]*building{},
		conflicts: map[groupKey]*building{},
		names:     map[string][]entry{},
		dates:     map[string][]entry{},
	}
	if len(in.Providers) == 1 {
		return single(in)
	}
	s.index()
	s.sameNameDifferentDates()
	s.sameDate()
	s.leftoversByName()
	s.codeDisagreements()
	real := s.rescueAndCount()
	s.unnamedEpisodes()
	return s.result(real)
}

// single handles one provider: with nothing to compare against, every episode is its own
// match. The stages would get there too, but only by way of calling everything unmatched, which
// reads as a failure to anyone looking at --explain.
func single(in Input) Result {
	p := in.Providers[0]
	eps := in.Episodes[p]
	var r Result
	for i := range eps {
		r.Matches = append(r.Matches, Group{Members: []Ref{{Provider: p, Episode: &eps[i]}}, Stage: 0, Why: "only one provider"})
	}
	slices.SortFunc(r.Matches, func(a, b Group) int { return compareRefs(a.Members[0], b.Members[0]) })
	return r
}

// Stage 1: index named episodes by normalized name and by air date. An unknown air date
// indexes under "", which collects every undated episode together. That's deliberate: stage 3
// then pairs up unaired episodes across providers by name.
func (s *state) index() {
	for _, p := range s.in.Providers {
		eps := s.in.Episodes[p]
		for i := range eps {
			ref := Ref{Provider: p, Episode: &eps[i]}
			if eps[i].Name == "" {
				s.unnamed = append(s.unnamed, ref)
				continue
			}
			e := entry{Ref: ref, nn: Normalize(eps[i].Name)}
			if alt := Normalize(eps[i].OriginalName); alt != "" && alt != e.nn {
				e.alt = alt
			}
			s.names[e.nn] = append(s.names[e.nn], e)
			s.dates[eps[i].Airdate] = append(s.dates[eps[i].Airdate], e)
		}
	}
	log.Trace("reconcile indexed", "names", len(s.names), "dates", len(s.dates), "unnamed", len(s.unnamed))
}

// Stage 2: episodes with the same name and code but different air dates. Handled before the
// date matching, or one of a pair could land in unmatched and the other in conflicts, and
// they'd never be reconciled.
func (s *state) sameNameDifferentDates() {
	for _, nn := range sortedKeys(s.names) {
		group := s.names[nn]
		codes := map[[2]int]bool{}
		dates := map[string]bool{}
		for _, e := range group {
			codes[[2]int{e.Episode.Season, e.Episode.Episode}] = true
			dates[e.Episode.Airdate] = true
		}
		if len(codes) != 1 {
			continue
		}
		k := groupKey{name: nn, hasName: true}
		switch {
		case len(dates) == 2 && dates[""]:
			// One real air date and a provider that doesn't know it yet. Not a disagreement.
			s.add(s.matches, k, 2, "same name and code, one air date unknown", refsOf(group)...)
		case len(dates) > 1:
			s.add(s.conflicts, k, 2, "same name and code, different air dates", refsOf(group)...)
		}
	}
}

// Stage 3: episodes sharing an air date match when their names are similar, and conflict when
// no name on that date resembles theirs. An episode alone on its date is unmatched for now.
//
// One exception: when nothing on a date matched by name, and each provider has exactly one
// episode on it, those episodes are paired anyway. Names only need to choose between episodes
// on a date, and with one each there's no choice to make, while titles that share nothing are
// common: independent translations, one provider's original language, a topic list against
// "Episode 12". Pairing doesn't hide disagreement, since stage 5 still finds codes that differ.
func (s *state) sameDate() {
	for _, date := range sortedKeys(s.dates) {
		group := s.dates[date]
		type outcome struct {
			e         entry
			canonical string
			matched   bool
			alone     bool
		}
		var outcomes []outcome
		for _, e := range group {
			if s.placedInStage2(e) {
				continue
			}
			var others []string
			for _, o := range group {
				if o.Provider != e.Provider {
					others = append(others, o.words()...)
				}
			}
			if len(others) == 0 {
				outcomes = append(outcomes, outcome{e: e, alone: true})
				continue
			}
			canonical, ok := closest(e, others, cutoffSameDate)
			outcomes = append(outcomes, outcome{e: e, canonical: canonical, matched: ok})
		}

		anyMatched := slices.ContainsFunc(outcomes, func(o outcome) bool { return o.matched })
		var pending []Ref
		for _, o := range outcomes {
			if !o.alone && !o.matched {
				pending = append(pending, o.e.Ref)
			}
		}
		if !anyMatched && len(pending) > 1 && onePerProvider(pending) {
			// A name that can't occur, so the key is shared by exactly this date's pair.
			s.add(s.matches, groupKey{name: "\x00only", hasName: true, date: date, hasDate: true},
				3, "the only episode each provider has on this air date", pending...)
			continue
		}

		for _, o := range outcomes {
			switch {
			case o.alone:
				s.unmatched = append(s.unmatched, o.e)
			case o.matched:
				s.add(s.matches, groupKey{name: o.canonical, hasName: true, date: date, hasDate: true},
					3, "similar names on the same air date", o.e.Ref)
			default:
				// No name in the key is how stage 6 recognizes these.
				s.add(s.conflicts, groupKey{date: date, hasDate: true}, 3, "same air date, no similar name", o.e.Ref)
			}
		}
	}
}

// closest finds the best name match for e among others, trying its own name and then its
// original-language one. The canonical name is the lesser of the matched name and the one
// that matched it, which both sides of a pair compute alike, so they land in one group.
func closest(e entry, others []string, cutoff float64) (string, bool) {
	for _, w := range e.words() {
		if hits := CloseMatches(w, others, 10, cutoff); len(hits) > 0 {
			return min(hits[0], w), true
		}
	}
	return "", false
}

func onePerProvider(refs []Ref) bool {
	return len(providersOf(refs)) == len(refs)
}

func (s *state) placedInStage2(e entry) bool {
	k := groupKey{name: e.nn, hasName: true}
	for _, groups := range []map[groupKey]*building{s.matches, s.conflicts} {
		if b := groups[k]; b != nil && slices.Contains(b.refs, e.Ref) {
			return true
		}
	}
	return false
}

// Stage 4: an episode still unmatched matches another provider's episode of the same name in
// the same year, or where either air date is unknown.
//
// Only the unmatched episode joins the group. If its partner is also unmatched, it reaches the
// same key on its own turn, which is why the key is the year of whichever side has a date:
// keyed on its own date alone, an undated episode and its dated partner would each start a
// group of their own. If the partner was matched in stage 3, this one forms a group of one,
// which is harmless: groups of one are legitimate.
func (s *state) leftoversByName() {
	var still []entry
	for _, a := range s.unmatched {
		placed := false
		for _, b := range s.names[a.nn] {
			if b.Provider == a.Provider {
				continue
			}
			aYear, bYear := year(a.Episode.Airdate), year(b.Episode.Airdate)
			if aYear != "" && bYear != "" && aYear != bYear {
				continue
			}
			s.add(s.matches, groupKey{name: a.nn, hasName: true, date: cmp.Or(aYear, bYear), hasDate: true},
				4, "same name, same year or an unknown air date", a.Ref)
			placed = true
			break
		}
		if !placed {
			still = append(still, a)
		}
	}
	s.unmatched = still
}

// year is a YYYY-MM-DD air date's year, or "" when the date is unknown or too short to have one.
func year(airdate string) string {
	if len(airdate) < 4 {
		return ""
	}
	return airdate[:4]
}

// Stage 5: a match whose members disagree on episode code is a conflict after all.
func (s *state) codeDisagreements() {
	for _, k := range sortedGroupKeys(s.matches) {
		b := s.matches[k]
		codes := map[[2]int]bool{}
		yearSeason := false
		for _, r := range b.refs {
			codes[[2]int{r.Episode.Season, r.Episode.Episode}] = true
			// Some TheTVDB series number seasons by year, which no other provider will ever
			// agree with. A match on name and air date shouldn't be penalized for that, so
			// this kludge skips the promotion. Keep it.
			if r.Episode.Season > 1900 {
				yearSeason = true
			}
		}
		if len(codes) > 1 && !yearSeason {
			delete(s.matches, k)
			s.add(s.conflicts, k, 5, "matched, but episode codes disagree", b.refs...)
		}
	}
}

// placeholder matches the normalized forms of names that don't really name an episode: "Season
// 3, Episode 7" for one not titled yet, and "Episode 7", which some providers use for every
// episode of a talk show. Treated as placeholders, they can only stand in for another name in
// stage 6, where code and air date already agree, so they can't cause a match on their own.
var placeholder = regexp.MustCompile(`^(season\d+)?episode\d+`)

func isPlaceholder(nn string) bool { return nn == "tba" || placeholder.MatchString(nn) }

// Stage 6: conflicts that agreed on air date but not name get a much looser name comparison
// within each episode code, since date and code already agree and the name is the only doubt.
// Then any conflict left with one member, or one provider, isn't a conflict at all. The rest
// are real if they have an air date and aren't entirely specials.
func (s *state) rescueAndCount() map[groupKey]bool {
	real := map[groupKey]bool{}
	for _, k := range sortedGroupKeys(s.conflicts) {
		b := s.conflicts[k]
		if !k.hasName {
			s.rescue(k, b)
			if len(b.refs) == 0 {
				delete(s.conflicts, k)
				continue
			}
		}

		if len(b.refs) == 1 || len(providersOf(b.refs)) == 1 {
			for _, r := range b.refs {
				s.unmatched = append(s.unmatched, entry{Ref: r, nn: k.name})
			}
			delete(s.conflicts, k)
			continue
		}
		if k.hasDate && k.date != "" && !allSpecials(b.refs) {
			real[k] = true
		}
	}
	return real
}

func (s *state) rescue(k groupKey, b *building) {
	byCode := map[[2]int][]Ref{}
	var codes [][2]int
	for _, r := range b.refs {
		c := [2]int{r.Episode.Season, r.Episode.Episode}
		if byCode[c] == nil {
			codes = append(codes, c)
		}
		byCode[c] = append(byCode[c], r)
	}
	rescued := map[*Episode]bool{}
	for _, code := range codes {
		members := byCode[code]
		if len(members) < 2 {
			continue
		}
		nnames := make([]string, len(members))
		alts := make([]string, len(members))
		for i, r := range members {
			nnames[i] = NormalizeAggressive(r.Episode.Name)
			if alt := NormalizeAggressive(r.Episode.OriginalName); alt != "" && alt != nnames[i] {
				alts[i] = alt
			}
		}
		// Placeholder names stand in for the first real name, so an untitled episode can match
		// a titled one when date and code already agree. Kludgy, and it works.
		realName := "tba"
		for _, n := range nnames {
			if !isPlaceholder(n) {
				realName = n
				break
			}
		}
		for i := range nnames {
			if isPlaceholder(nnames[i]) {
				nnames[i] = realName
			}
		}
		for i, r := range members {
			var rest []string
			for j := range members {
				if j != i {
					rest = append(rest, nnames[j])
					if alts[j] != "" {
						rest = append(rest, alts[j])
					}
				}
			}
			words := []string{nnames[i]}
			if alts[i] != "" {
				words = append(words, alts[i])
			}
			var hits []string
			var word string
			for _, word = range words {
				if hits = CloseMatches(word, rest, 10, cutoffRescue); len(hits) > 0 {
					break
				}
			}
			if len(hits) == 0 {
				continue
			}
			canonical := slices.Min(append(hits, word))
			// The code in the key keeps subgroups that share an air date apart.
			s.add(s.matches, groupKey{name: canonical, hasName: true, date: fmt.Sprintf("%s#%d.%d", k.date, code[0], code[1]), hasDate: true},
				6, "same air date and code, loosely similar names", r)
			rescued[r.Episode] = true
		}
	}
	b.refs = slices.DeleteFunc(b.refs, func(r Ref) bool { return rescued[r.Episode] })
}

// Stage 7: episodes with no name can only match on exact episode code. Each first joins a
// match group that holds that code and nothing from its provider, or failing that pairs with an
// unmatched named episode from another provider at that code. Only then do the remaining
// unnamed episodes group among themselves. The order matters: grouping them first could create
// a second group for a code a named episode already owns.
//
// The named episode it pairs with is usually unmatched rather than in a group, since with its
// counterpart unnamed it had nothing to match against in the earlier stages.
func (s *state) unnamedEpisodes() {
	var leftover []Ref
	for _, r := range s.unnamed {
		if !s.joinMatch(r) && !s.pairUnmatched(r) {
			leftover = append(leftover, r)
		}
	}

	byCode := map[[2]int][]Ref{}
	for _, r := range leftover {
		c := [2]int{r.Episode.Season, r.Episode.Episode}
		byCode[c] = append(byCode[c], r)
	}
	for _, r := range leftover {
		c := [2]int{r.Episode.Season, r.Episode.Episode}
		group := byCode[c]
		if group == nil {
			continue // already placed with its code
		}
		delete(byCode, c)
		if len(providersOf(group)) > 1 {
			// No name and a date that can't be relied on, so the code alone keys it, in a key
			// shape no other stage uses for matches.
			s.add(s.matches, groupKey{date: fmt.Sprintf("unnamed#%d.%d", c[0], c[1]), hasDate: true},
				7, "unnamed, same episode code", group...)
			continue
		}
		for _, g := range group {
			s.unmatched = append(s.unmatched, entry{Ref: g})
		}
	}
}

func (s *state) joinMatch(r Ref) bool {
	for _, k := range sortedGroupKeys(s.matches) {
		b := s.matches[k]
		if allAtCode(b.refs, r.Episode.Season, r.Episode.Episode) && !slices.Contains(providersOf(b.refs), r.Provider) {
			b.refs = append(b.refs, r)
			return true
		}
	}
	return false
}

func (s *state) pairUnmatched(r Ref) bool {
	i := slices.IndexFunc(s.unmatched, func(e entry) bool {
		return e.Provider != r.Provider && e.Episode.Name != "" &&
			e.Episode.Season == r.Episode.Season && e.Episode.Episode == r.Episode.Episode
	})
	if i < 0 {
		return false
	}
	e := s.unmatched[i]
	s.unmatched = slices.Delete(s.unmatched, i, i+1)
	s.add(s.matches, groupKey{name: e.nn, hasName: true, date: fmt.Sprintf("unnamed#%d.%d", r.Episode.Season, r.Episode.Episode), hasDate: true},
		7, "unnamed, same episode code as a named episode", e.Ref, r)
	return true
}

func (s *state) result(real map[groupKey]bool) Result {
	rank := map[string]int{}
	for i, p := range s.in.Providers {
		rank[p] = i
	}
	sortRefs := func(refs []Ref) {
		slices.SortStableFunc(refs, func(a, b Ref) int {
			return cmp.Or(cmp.Compare(rank[a.Provider], rank[b.Provider]), compareRefs(a, b))
		})
	}
	finish := func(groups map[groupKey]*building, isConflict bool) []Group {
		var out []Group
		for k, b := range groups {
			sortRefs(b.refs)
			out = append(out, Group{Members: b.refs, Real: isConflict && real[k], Stage: b.stage, Why: b.why})
		}
		// Sorted by first member, as maps iterate in random order and golden tests must not
		// flap. The membership as a whole breaks any remaining tie.
		slices.SortFunc(out, func(a, b Group) int {
			for i := range min(len(a.Members), len(b.Members)) {
				if c := compareRefs(a.Members[i], b.Members[i]); c != 0 {
					return c
				}
			}
			return cmp.Compare(len(a.Members), len(b.Members))
		})
		return out
	}

	var r Result
	r.Matches = finish(s.matches, false)
	r.Conflicts = finish(s.conflicts, true)
	for _, e := range s.unmatched {
		r.Unmatched = append(r.Unmatched, e.Ref)
	}
	slices.SortFunc(r.Unmatched, func(a, b Ref) int {
		return cmp.Or(compareRefs(a, b), cmp.Compare(rank[a.Provider], rank[b.Provider]))
	})

	comparable := 0
	for _, g := range r.Matches {
		if len(providersOf(g.Members)) > 1 && !allSpecials(g.Members) {
			comparable++
		}
	}
	r.RealConflicts = len(real)
	if total := r.RealConflicts + comparable; total > 0 {
		r.Ratio = float64(r.RealConflicts) / float64(total)
	}
	log.Trace("reconciled", "matches", len(r.Matches), "conflicts", len(r.Conflicts), "real", r.RealConflicts,
		"unmatched", len(r.Unmatched), "ratio", r.Ratio)
	return r
}

// compareRefs orders by season, episode, air date and provider id, which is the documented
// output order.
func compareRefs(a, b Ref) int {
	return cmp.Or(
		cmp.Compare(a.Episode.Season, b.Episode.Season),
		cmp.Compare(a.Episode.Episode, b.Episode.Episode),
		cmp.Compare(a.Episode.Airdate, b.Episode.Airdate),
		cmp.Compare(a.Episode.ProviderID, b.Episode.ProviderID),
		cmp.Compare(a.Provider, b.Provider),
	)
}

func refsOf(entries []entry) []Ref {
	refs := make([]Ref, len(entries))
	for i, e := range entries {
		refs[i] = e.Ref
	}
	return refs
}

func providersOf(refs []Ref) []string {
	var out []string
	for _, r := range refs {
		if !slices.Contains(out, r.Provider) {
			out = append(out, r.Provider)
		}
	}
	return out
}

func allSpecials(refs []Ref) bool {
	for _, r := range refs {
		if r.Episode.Season != 0 {
			return false
		}
	}
	return true
}

func allAtCode(refs []Ref, season, episode int) bool {
	for _, r := range refs {
		if r.Episode.Season != season || r.Episode.Episode != episode {
			return false
		}
	}
	return len(refs) > 0
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

func sortedGroupKeys(m map[groupKey]*building) []groupKey {
	keys := make([]groupKey, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.SortFunc(keys, groupKey.compare)
	return keys
}

func compareBool(a, b bool) int {
	switch {
	case a == b:
		return 0
	case a:
		return 1
	}
	return -1
}

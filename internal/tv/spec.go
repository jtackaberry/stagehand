package tv

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// EpisodeSpec selects episodes of one series by the ways people refer to them: episode codes,
// whole seasons, air dates, ranges of either, and row ids. Parse it with ParseEpisodeSpec and
// apply it with Resolve.
type EpisodeSpec struct {
	parts []specPart
}

type specKind int

const (
	specCode specKind = iota
	specSeason
	specDate
	specCodeRange
	specDateRange
	specID
)

// specPart is one comma-separated piece of a spec.
type specPart struct {
	kind specKind
	text string // as typed, for error messages

	from, to slot   // codes and code ranges; seasons use from.season
	dateFrom string // YYYY-MM-DD, for dates and date ranges
	dateTo   string
	id       int64
}

var (
	// s01e05 or 1x05, any case, any padding.
	codeRE = regexp.MustCompile(`(?i)^(?:s(\d+)e(\d+)|(\d+)x(\d+))$`)
	// The end of a range within one season: 08 or e08.
	shortEndRE = regexp.MustCompile(`(?i)^e?(\d+)$`)
	seasonRE   = regexp.MustCompile(`(?i)^s(\d+)$`)
	// 2026-09-05 or 2026.09.05, the two ways release names write dates.
	dateRE = regexp.MustCompile(`^(\d{4})([-.])(\d{2})([-.])(\d{2})$`)
	idRE   = regexp.MustCompile(`^#(\d+)$`)
)

// ParseEpisodeSpec parses one or more arguments, each of which may hold several parts
// separated by commas. Each part is one of:
//
//	s01e05, S1E5, 1x05   one episode
//	s02                  a whole season
//	2026-09-05           episodes that aired that day (2026.09.05 also works)
//	s01e05-s01e08        an inclusive range in slot order, which may cross seasons
//	s01e05-08, 1x05-e08  a range within one season
//	2026-09-01..2026-09-30  an inclusive range of air dates
//	#1234                one episode by row id
//
// Date ranges use ".." because "-" already appears inside the dates.
func ParseEpisodeSpec(args ...string) (EpisodeSpec, error) {
	var spec EpisodeSpec
	for _, arg := range args {
		for _, text := range strings.Split(arg, ",") {
			text = strings.TrimSpace(text)
			if text == "" {
				continue
			}
			part, err := parseSpecPart(text)
			if err != nil {
				return EpisodeSpec{}, err
			}
			spec.parts = append(spec.parts, part)
		}
	}
	if len(spec.parts) == 0 {
		return EpisodeSpec{}, errors.New("no episodes given")
	}
	return spec, nil
}

func parseSpecPart(text string) (specPart, error) {
	p := specPart{text: text}
	if m := idRE.FindStringSubmatch(text); m != nil {
		id, err := strconv.ParseInt(m[1], 10, 64)
		if err != nil {
			return p, fmt.Errorf("%q: %w", text, err)
		}
		p.kind, p.id = specID, id
		return p, nil
	}
	if from, to, ok := strings.Cut(text, ".."); ok {
		var err error
		if p.dateFrom, err = parseSpecDate(from); err != nil {
			return p, fmt.Errorf("%q: %w", text, err)
		}
		if p.dateTo, err = parseSpecDate(to); err != nil {
			return p, fmt.Errorf("%q: %w", text, err)
		}
		if p.dateFrom > p.dateTo {
			return p, fmt.Errorf("%q: the range ends before it starts", text)
		}
		p.kind = specDateRange
		return p, nil
	}
	// Dates are checked before code ranges, since a date contains the range separator.
	if dateRE.MatchString(text) {
		d, err := parseSpecDate(text)
		if err != nil {
			return p, fmt.Errorf("%q: %w", text, err)
		}
		p.kind, p.dateFrom = specDate, d
		return p, nil
	}
	if m := seasonRE.FindStringSubmatch(text); m != nil {
		p.kind, p.from.season = specSeason, atoi(m[1])
		return p, nil
	}
	if from, to, ok := strings.Cut(text, "-"); ok {
		start, ok := parseCode(from)
		if !ok {
			return p, fmt.Errorf("%q: %q is not an episode code", text, from)
		}
		end, ok := parseCode(to)
		if !ok {
			m := shortEndRE.FindStringSubmatch(strings.TrimSpace(to))
			if m == nil {
				return p, fmt.Errorf("%q: %q is not an episode code", text, to)
			}
			end = slot{start.season, atoi(m[1])}
		}
		if compareSlots(start, end) > 0 {
			return p, fmt.Errorf("%q: the range ends before it starts", text)
		}
		p.kind, p.from, p.to = specCodeRange, start, end
		return p, nil
	}
	if code, ok := parseCode(text); ok {
		p.kind, p.from = specCode, code
		return p, nil
	}
	return p, fmt.Errorf("%q is not an episode code, season, date, range or #id", text)
}

func parseCode(s string) (slot, bool) {
	m := codeRE.FindStringSubmatch(strings.TrimSpace(s))
	switch {
	case m == nil:
		return slot{}, false
	case m[1] != "":
		return slot{atoi(m[1]), atoi(m[2])}, true
	default:
		return slot{atoi(m[3]), atoi(m[4])}, true
	}
}

// parseSpecDate normalizes either date form to YYYY-MM-DD, rejecting days that don't exist.
func parseSpecDate(s string) (string, error) {
	m := dateRE.FindStringSubmatch(strings.TrimSpace(s))
	if m == nil || m[2] != m[4] {
		return "", fmt.Errorf("%q is not a date (want YYYY-MM-DD or YYYY.MM.DD)", s)
	}
	d := m[1] + "-" + m[3] + "-" + m[5]
	if _, err := time.Parse(time.DateOnly, d); err != nil {
		return "", fmt.Errorf("%q is not a real date", s)
	}
	return d, nil
}

// atoi is only called on strings the regexps have already confined to digits. A value too
// large for an int can't name a real episode, and comes back as -1 so it matches nothing.
func atoi(s string) int {
	n, err := strconv.Atoi(s)
	if err != nil {
		return -1
	}
	return n
}

func compareSlots(a, b slot) int {
	if a.season != b.season {
		return a.season - b.season
	}
	return a.episode - b.episode
}

// matches reports whether the part selects e.
//
// Everything except an id matches live episodes only. An orphan can share its code with the
// live episode that replaced it, and a command addressed to s01e03 shouldn't quietly change
// both. An id is unambiguous, so it's how an orphan is addressed.
func (p specPart) matches(e *Episode) bool {
	if p.kind == specID {
		return e.ID == p.id
	}
	if e.Orphaned {
		return false
	}
	s := slot{e.Season, e.Episode}
	switch p.kind {
	case specCode:
		return s == p.from
	case specSeason:
		return e.Season == p.from.season
	case specCodeRange:
		return compareSlots(s, p.from) >= 0 && compareSlots(s, p.to) <= 0
	case specDate:
		return e.Airdate == p.dateFrom
	case specDateRange:
		return e.Airdate != "" && e.Airdate >= p.dateFrom && e.Airdate <= p.dateTo
	}
	return false
}

// Resolve returns the episodes the spec selects, in the order given, each once.
//
// Every part must select at least one episode, or nothing is returned: a part that matches
// nothing is usually a typo, and acting on the rest would hide it. Ranges select whichever
// episodes exist between their ends, so a gap in the numbering isn't an error.
func (s EpisodeSpec) Resolve(episodes []*Episode) ([]*Episode, error) {
	selected := make([]bool, len(episodes))
	var unmatched []string
	for _, p := range s.parts {
		found := false
		for i, e := range episodes {
			if p.matches(e) {
				selected[i], found = true, true
			}
		}
		if !found {
			unmatched = append(unmatched, p.text)
		}
	}
	if len(unmatched) > 0 {
		return nil, fmt.Errorf("no episode matches %s", strings.Join(unmatched, ", "))
	}
	var out []*Episode
	for i, e := range episodes {
		if selected[i] {
			out = append(out, e)
		}
	}
	return out, nil
}

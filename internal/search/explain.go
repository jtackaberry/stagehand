package search

import (
	"fmt"
	"strings"
)

// Explain renders a score as one line of field=value pairs in ranking order, each with the
// value Pack used in parentheses, then the packed score in hex, which is what candidates are
// sorted by. A disqualification goes on a line of its own.
func (s Score) Explain() string {
	yes := func(b bool) string {
		if b {
			return "yes"
		}
		return "no"
	}
	or := func(v, empty string) string {
		if v == "" {
			return empty
		}
		return v
	}
	av := or(s.Video, "-") + "+" + or(s.Audio, "-")
	var b strings.Builder
	fmt.Fprintf(&b, "strict=%s ", yes(s.Strict))
	fmt.Fprintf(&b, "single=%s filename=%s ext=%s(%d) band=%s res=%s/%s(%d) lang=%s(%d) av=%s(%d) mod=%s(%d) ",
		yes(s.SingleEpisode), yes(s.FilenameMatch), or(s.Ext, "-"), s.Extension, yes(s.InBand),
		s.ResolutionName, or(s.Resolutions.String(), "any"), s.Resolution, or(s.LanguageTag, "-"), s.Language, av, s.AV,
		or(s.ModifierName, "-"), s.Modifier)
	size := fmt.Sprintf("%.1fMB/min", s.MBPerMin)
	if s.Equivalent != s.MBPerMin {
		size += fmt.Sprintf("(=%.1f)", s.Equivalent)
	}
	fmt.Fprintf(&b, "size=%s ideal=%g(%d) posted=%d score=%#011x", size, s.Ideal, s.Size, s.Recency, s.Pack())
	if !s.Strict {
		fmt.Fprintf(&b, "\npossible match: %s", s.PossibleWhy())
	}
	if s.Disqualified != "" {
		fmt.Fprintf(&b, "\ndisqualified: %s", s.Disqualified)
	}
	return b.String()
}

// PossibleWhy says why a possible match is only possible, for the user deciding whether to
// take it anyway.
func (s Score) PossibleWhy() string {
	if s.ExtraWords == "" {
		return "words between the title and the code"
	}
	return "extra words between the title and the code: " + s.ExtraWords
}

package search

import (
	"fmt"
	"slices"
	"strings"

	"go.urandom.ca/stagehand/internal/tv"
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
	var tags []string
	for _, t := range s.DynamicRangeTags {
		tags = append(tags, t.Tag)
	}
	fmt.Fprintf(&b, "single=%s filename=%s ext=%s(%d) band=%s res=%s/%s(%d) dr=%s:%s/%s(%d) lang=%s(%d) av=%s(%d) mod=%s(%d) ",
		yes(s.SingleEpisode), yes(s.FilenameMatch), or(s.Ext, "-"), s.Extension, yes(s.InBand),
		s.ResolutionName, or(s.Resolutions.String(), "any"), s.Resolution,
		or(strings.Join(tags, "+"), "-"), or(s.Satisfies.String(), "-"), or(s.DynamicRanges.String(), "any"), s.DynamicRange,
		or(s.LanguageTag, "-"), s.Language, av, s.AV, or(s.ModifierName, "-"), s.Modifier)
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
	if s.Refused != "" {
		fmt.Fprintf(&b, "\nrefused: %s", s.Refused)
	}
	return b.String()
}

var ordinals = []string{"first", "second", "third", "fourth"}

// ordinal is "first" for 0, and so on.
func ordinal(i int) string {
	if i >= 0 && i < len(ordinals) {
		return ordinals[i]
	}
	return fmt.Sprintf("number %d", i+1)
}

// listText is a list of resolutions or dynamic ranges for a sentence: "UHD, HD".
func listText[T ~string](list []T) string {
	parts := make([]string, len(list))
	for i, v := range list {
		parts[i] = string(v)
	}
	return strings.Join(parts, ", ")
}

// ResolutionPlace says where the release's resolution placed among the series' resolutions:
// "2160p, first of UHD, HD", or "720p, HD's second place (third of UHD, HD)", since HD is two
// places at once.
func (s Score) ResolutionPlace() string {
	rs := s.Resolutions
	if len(rs) == 0 {
		rs = tv.AllResolutions
	}
	name := s.ResolutionName.Label()
	i := slices.Index(resolutionsOf(rs), s.ResolutionName)
	switch {
	case i < 0:
		return fmt.Sprintf("%s, not among %s", name, listText(rs))
	case s.ResolutionName == Res720:
		return fmt.Sprintf("%s, HD's second place (%s of %s)", name, ordinal(i), listText(rs))
	}
	return fmt.Sprintf("%s, %s of %s", name, ordinal(i), listText(rs))
}

// DynamicRangePlace says how the release's dynamic range was read and where it placed among
// the series' dynamic ranges: "HDR10+, read from HDR10Plus, second of DV, HDR10+, HDR, SDR".
func (s Score) DynamicRangePlace() string {
	ds := s.DynamicRanges
	if len(ds) == 0 {
		ds = tv.AllDynamicRanges
	}
	read := "untagged"
	if len(s.DynamicRangeTags) > 0 {
		var tags []string
		for _, t := range s.DynamicRangeTags {
			tags = append(tags, t.Tag)
		}
		read = "read from " + strings.Join(tags, " and ")
		// Saying what the tags were read as only adds something when it isn't the value
		// that placed the file: "HDR, read from HDR and DV as Dolby Vision, HDR10".
		if f := formatsText(s.DynamicRangeTags); f != string(s.DynamicRangeMatch) {
			read += " as " + f
		}
	}
	i := slices.Index(ds, s.DynamicRangeMatch)
	if s.DynamicRangeMatch == "" || i < 0 {
		// The formats lead, so what they were read as needn't be said again.
		read, _, _ = strings.Cut(read, " as ")
		if len(s.Satisfies) == 1 {
			return fmt.Sprintf("%s, %s, plays only as %s, not among %s", formatsAnd(s.DynamicRangeTags), read,
				s.Satisfies[0], listText(ds))
		}
		return fmt.Sprintf("%s, %s, plays as %s, none of them among %s", formatsAnd(s.DynamicRangeTags), read,
			strings.Join(strings.Split(s.Satisfies.String(), ","), " or "), listText(ds))
	}
	return fmt.Sprintf("%s, %s, %s of %s", s.DynamicRangeMatch, read, ordinal(i), listText(ds))
}

// PossibleWhy says why a possible match is only possible, for the user deciding whether to
// take it anyway.
func (s Score) PossibleWhy() string {
	if s.ExtraWords == "" {
		return "words between the title and the code"
	}
	return "extra words between the title and the code: " + s.ExtraWords
}

// shortFormats are the dynamic range formats as a narrow column shows them.
var shortFormats = map[Format]string{FormatDV: "DV", FormatHDR10Plus: "HDR10+", FormatHLG: "HLG", FormatHDR10: "HDR10",
	FormatSDR: "SDR"}

// DynamicRangeText is the dynamic range the release name declares, briefly: "DV, HDR10", or
// "SDR" when it declares none.
func (s Score) DynamicRangeText() string {
	if len(s.DynamicRangeTags) == 0 {
		return "SDR"
	}
	parts := make([]string, len(s.DynamicRangeTags))
	for i, t := range s.DynamicRangeTags {
		parts[i] = shortFormats[t.Format]
	}
	return strings.Join(parts, ", ")
}

// RefusedWhat names what the series refuses about the release, for a question about taking it
// anyway: "720p", "Dolby Vision and HDR10+", or "2160p in SDR". It's empty when nothing is
// refused.
func (s Score) RefusedWhat() string {
	formats := formatsAnd(s.DynamicRangeTags)
	name := s.ResolutionName.Label()
	switch {
	case s.RefusedResolution && s.RefusedDynamicRange:
		return name + " in " + formats
	case s.RefusedResolution:
		return name
	case s.RefusedDynamicRange:
		return formats
	}
	return ""
}

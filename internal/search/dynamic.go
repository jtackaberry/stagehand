package search

import (
	"slices"
	"strings"

	"go.urandom.ca/stagehand/internal/tv"
)

// Format is a dynamic range format a release name says it's in.
type Format string

const (
	FormatDV        Format = "Dolby Vision"
	FormatHDR10Plus Format = "HDR10+"
	FormatHLG       Format = "HLG"
	FormatHDR10     Format = "HDR10"
	// FormatSDR is a name that says SDR outright, which a few do, to tell a release from an HDR
	// one of the same episode. No tag at all reads the same.
	FormatSDR Format = "SDR"
)

// formatOrder is the order formats are listed in, most capable first.
var formatOrder = []Format{FormatDV, FormatHDR10Plus, FormatHLG, FormatHDR10, FormatSDR}

// satisfies is what a file in each format can play as. HLG is backward compatible, so it plays
// as SDR too. Dolby Vision on its own is taken to be profile 5, which has no fallback; a
// profile 8 hybrid names its fallback beside it (DV.HDR10), and satisfies that as well.
var satisfies = map[Format][]tv.DynamicRange{
	FormatDV:        {tv.DynamicRangeDV},
	FormatHDR10Plus: {tv.DynamicRangeHDR10Plus, tv.DynamicRangeHDR},
	FormatHLG:       {tv.DynamicRangeHDR, tv.DynamicRangeSDR},
	FormatHDR10:     {tv.DynamicRangeHDR},
	FormatSDR:       {tv.DynamicRangeSDR},
}

// DynamicRangeTag is a tag a release name carries about its dynamic range, as it was spelled,
// and what it was read as.
type DynamicRangeTag struct {
	Tag    string `json:"tag"`
	Format Format `json:"format"`
}

// dynamicRangeOf reads the dynamic range tags from a release's tag tokens (those after the
// episode code), with name the filename they came from, for the tags' spelling. It returns
// the tags found, in order, and every dynamic range the file satisfies, most capable first.
// No tag means SDR.
func dynamicRangeOf(toks []token, name string) ([]DynamicRangeTag, tv.DynamicRanges) {
	var tags []DynamicRangeTag
	add := func(f Format, spelled string) {
		if !slices.ContainsFunc(tags, func(t DynamicRangeTag) bool { return t.Format == f }) {
			tags = append(tags, DynamicRangeTag{Tag: spelled, Format: f})
		}
	}
	for i, t := range toks {
		switch {
		case t.text == "dv" || t.text == "dovi":
			add(FormatDV, spelling(name, t.text))
		case t.text == "dolby" && i+1 < len(toks) && toks[i+1].text == "vision":
			add(FormatDV, spelling(name, "dolby")+"."+spelling(name, "vision"))
		case t.text == "hdr10" && t.plus:
			add(FormatHDR10Plus, spelling(name, "hdr10")+"+")
		case t.text == "hdr10plus" || t.text == "hdr10p":
			add(FormatHDR10Plus, spelling(name, t.text))
		case t.text == "hlg":
			add(FormatHLG, spelling(name, t.text))
		case t.text == "hdr" || t.text == "hdr10":
			add(FormatHDR10, spelling(name, t.text))
		case t.text == "sdr":
			add(FormatSDR, spelling(name, t.text))
		}
	}
	// Plain HDR beside HDR10+ or HLG names the same thing again, the static layer they carry,
	// so it isn't read as HDR10 of its own. Beside Dolby Vision it's the profile 8 fallback,
	// which is what makes the file play as HDR, so it stays.
	if slices.ContainsFunc(tags, func(t DynamicRangeTag) bool { return t.Format == FormatHDR10Plus || t.Format == FormatHLG }) {
		tags = slices.DeleteFunc(tags, func(t DynamicRangeTag) bool { return t.Format == FormatHDR10 })
	}
	// "SDR" beside an HDR tag is a contradiction, and the HDR tag is the likelier truth.
	if len(tags) > 1 {
		tags = slices.DeleteFunc(tags, func(t DynamicRangeTag) bool { return t.Format == FormatSDR })
	}
	if len(tags) == 0 {
		return nil, tv.DynamicRanges{tv.DynamicRangeSDR}
	}
	// In one order whatever the name's, so "HDR10+.DV" and "DV.HDR10+" read the same.
	slices.SortStableFunc(tags, func(a, b DynamicRangeTag) int {
		return slices.Index(formatOrder, a.Format) - slices.Index(formatOrder, b.Format)
	})
	var out tv.DynamicRanges
	for _, t := range tags {
		for _, d := range satisfies[t.Format] {
			if !slices.Contains(out, d) {
				out = append(out, d)
			}
		}
	}
	return tags, out.InDefaultOrder()
}

// spelling is how name spells a token, found case-insensitively, so an explanation can say
// "read from HDR10Plus" rather than "hdr10plus". It falls back to the token itself.
func spelling(name, text string) string {
	lower := strings.ToLower(name)
	from := 0
	for {
		i := strings.Index(lower[from:], text)
		if i < 0 {
			return text
		}
		i += from
		end := i + len(text)
		// At word boundaries, so "dv" isn't found inside "DVDRip".
		if (i == 0 || !isWordByte(lower[i-1])) && (end == len(lower) || !isWordByte(lower[end])) {
			return name[i:end]
		}
		from = i + 1
	}
}

func isWordByte(b byte) bool {
	return b >= 'a' && b <= 'z' || b >= '0' && b <= '9'
}

// formatsAnd is the formats the tags were read as, for a sentence: "Dolby Vision and HDR10",
// or "SDR" for none.
func formatsAnd(tags []DynamicRangeTag) string {
	return strings.ReplaceAll(formatsText(tags), ", ", " and ")
}

// formatsText is the formats the tags were read as, for showing: "Dolby Vision, HDR10", or
// "SDR" for none.
func formatsText(tags []DynamicRangeTag) string {
	if len(tags) == 0 {
		return "SDR"
	}
	parts := make([]string, len(tags))
	for i, t := range tags {
		parts[i] = string(t.Format)
	}
	return strings.Join(parts, ", ")
}

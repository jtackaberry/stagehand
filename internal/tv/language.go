package tv

import (
	"fmt"
	"slices"
	"strings"

	"golang.org/x/text/language"
)

// Undetermined is the code for a track whose language nobody said.
const Undetermined = "und"

// NormalizeLanguage turns a language code into ISO 639-2/T, the one form every comparison in
// this package uses. It accepts two-letter codes ("ja"), either three-letter form ("fre" or
// "fra") and BCP 47 tags ("pt-BR"). Empty or unparseable input is Undetermined.
//
// Accepting both three-letter forms matters because containers disagree: Matroska writes the
// bibliographic code ("ger") and MP4 the terminologic one ("deu"). language.Parse maps the
// former to the latter, though language.ParseBase doesn't, so don't swap one for the other.
func NormalizeLanguage(code string) string {
	code = strings.ToLower(strings.TrimSpace(code))
	if code == "" {
		return Undetermined
	}
	tag, err := language.Parse(code)
	if err != nil {
		return Undetermined
	}
	// Base guesses a likely language for "und" and similar, so only an exact answer counts.
	base, conf := tag.Base()
	if conf != language.Exact {
		return Undetermined
	}
	switch iso3 := base.ISO3(); iso3 {
	case "":
	case "nob", "nno":
		// Bokmål and Nynorsk are written forms of Norwegian, and release tags and providers
		// only ever say Norwegian.
		return "nor"
	default:
		return iso3
	}
	return Undetermined
}

// AudioOriginal stands in an audio preference for whatever language a series was made in.
const AudioOriginal = "original"

// ParseAudio reads a comma-separated audio preference ("en, original") into its entries,
// checking each is a language or AudioOriginal. Empty input is an empty preference.
func ParseAudio(text string) ([]string, error) {
	var out []string
	for _, part := range strings.Split(text, ",") {
		if part = strings.TrimSpace(part); part != "" {
			out = append(out, part)
		}
	}
	return out, ValidateAudio(out)
}

// ValidateAudio checks that each entry of an audio preference is a language or AudioOriginal.
func ValidateAudio(prefs []string) error {
	for _, p := range prefs {
		if !strings.EqualFold(p, AudioOriginal) && NormalizeLanguage(p) == Undetermined {
			return fmt.Errorf("%q is not a language (want a code such as en or jpn, or %s)", p, AudioOriginal)
		}
	}
	return nil
}

// ResolveAudio turns an audio preference into ISO 639-2/T codes, most preferred first, with
// AudioOriginal replaced by original. Duplicates are dropped, so [original, en] for an English
// series is just [eng]. AudioOriginal is dropped when original isn't known.
func ResolveAudio(prefs []string, original string) []string {
	var out []string
	for _, p := range prefs {
		code := NormalizeLanguage(p)
		if strings.EqualFold(p, AudioOriginal) {
			code = NormalizeLanguage(original)
		}
		if code != Undetermined && !slices.Contains(out, code) {
			out = append(out, code)
		}
	}
	return out
}

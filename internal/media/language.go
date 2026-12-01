package media

import (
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
	if iso3 := base.ISO3(); iso3 != "" {
		return iso3
	}
	return Undetermined
}

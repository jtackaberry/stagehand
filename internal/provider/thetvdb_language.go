package provider

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"

	"go.urandom.ca/stagehand/internal/log"
	"go.urandom.ca/stagehand/internal/tv"
)

// TheTVDB returns names in a series' original language unless asked for a translation, so an
// anime's episodes come back titled in Japanese. That's useless to an English-speaking user, and
// fatal to reconciliation, which matches episodes across providers by name.
//
// Translations are partial. A translated episode list has a null name wherever an episode has no
// translation, so those episodes keep their original title. And the series record in that list
// keeps its original name, so the series' own translation is a separate request.

// theTVDBLanguages maps ISO 639-1 codes, which is what configuration uses, to the ISO 639-2/T
// codes TheTVDB uses. A three-letter code is also accepted as given.
var theTVDBLanguages = map[string]string{
	"ar": "ara", "cs": "ces", "da": "dan", "de": "deu", "el": "ell", "en": "eng", "es": "spa",
	"fi": "fin", "fr": "fra", "he": "heb", "hu": "hun", "id": "ind", "it": "ita", "ja": "jpn",
	"ko": "kor", "nl": "nld", "no": "nor", "pl": "pol", "pt": "por", "ru": "rus", "sv": "swe",
	"th": "tha", "tr": "tur", "uk": "ukr", "vi": "vie", "zh": "zho",
}

// theTVDBLanguage turns a configured language into TheTVDB's code, or empty when it can't, in
// which case names are left in the original language.
func theTVDBLanguage(lang string) string {
	lang = strings.ToLower(strings.TrimSpace(lang))
	// Region subtags such as en-GB don't change which translation TheTVDB has.
	lang, _, _ = strings.Cut(lang, "-")
	if code, ok := theTVDBLanguages[lang]; ok {
		return code
	}
	if len(lang) == 3 {
		return lang
	}
	if lang != "" {
		log.Debug("no thetvdb language code for configured language, using original names", "language", lang)
	}
	return ""
}

// tvdbTranslation is a series' name and overview in one language.
type tvdbTranslation struct {
	Name     string `json:"name"`
	Overview string `json:"overview"`
}

// wantsTranslation reports whether a series needs translating into the configured language.
func (t *TheTVDB) wantsTranslation(record *tvdbSeriesExtended) bool {
	return t.language != "" && record.OriginalLanguage != "" && record.OriginalLanguage != t.language
}

// translateSeries replaces the series' name and overview with their translations, where TheTVDB
// has them.
func (t *TheTVDB) translateSeries(ctx context.Context, id string, record *tvdbSeriesExtended, series *Series) error {
	if !slices.Contains(record.NameTranslations, t.language) && !slices.Contains(record.OverviewTranslations, t.language) {
		return nil
	}
	var tr tvdbTranslation
	_, err := t.get(ctx, fmt.Sprintf("/series/%s/translations/%s", url.PathEscape(id), url.PathEscape(t.language)), &tr)
	switch {
	case errors.Is(err, ErrNotFound):
		return nil
	case err != nil:
		return err
	}
	if tr.Name != "" {
		series.Name = tr.Name
	}
	if tr.Overview != "" {
		series.Overview = tr.Overview
	}
	return nil
}

// translatedEpisodes fetches the episode list in the configured language, filling any episode
// with no translation from the original-language list.
func (t *TheTVDB) translatedEpisodes(ctx context.Context, id, ordering string) ([]Episode, error) {
	episodes, err := t.episodes(ctx, id, ordering, t.language)
	if err != nil {
		return nil, err
	}
	missing := 0
	for _, e := range episodes {
		if e.Name == "" {
			missing++
		}
	}

	// The original-language list fills untranslated names, and also supplies each translated
	// episode's original title, which another provider may be using instead.
	original, err := t.episodes(ctx, id, ordering, "")
	if err != nil {
		return nil, err
	}
	byID := make(map[string]Episode, len(original))
	for _, e := range original {
		byID[e.ID] = e
	}
	for i := range episodes {
		if o, ok := byID[episodes[i].ID]; ok {
			if episodes[i].Name == "" {
				episodes[i].Name = o.Name
			} else if o.Name != episodes[i].Name {
				episodes[i].OriginalName = o.Name
			}
			if episodes[i].Overview == "" {
				episodes[i].Overview = o.Overview
			}
		}
	}
	if missing > 0 {
		log.Debug("thetvdb translation incomplete, original names used", "id", id, "language", t.language, "untranslated", missing)
	}
	return episodes, nil
}

// theTVDBOriginalLanguage turns TheTVDB's language code into ISO 639-2/T. TheTVDB's codes are
// mostly 639-2/T already, apart from a few regional inventions of its own.
func theTVDBOriginalLanguage(code string) string {
	switch code {
	case "":
		return ""
	case "zhtw", "yue":
		// Taiwanese Mandarin, and Cantonese, which audio tags call Chinese.
		code = "zho"
	}
	if lang := tv.NormalizeLanguage(code); lang != tv.Undetermined {
		return lang
	}
	return ""
}

package web

import (
	"slices"
	"strings"
	"sync"

	"golang.org/x/text/collate"
	"golang.org/x/text/language"

	"go.urandom.ca/stagehand/internal/tv"
)

// audioLanguages are the ISO 639-1 languages the audio picker offers: every two-letter code
// except the ones that name a written form of another (nb and nn, which are Norwegian, "no")
// and the collective bh. A language outside the list can still be a series' preference (the
// command line takes any), and the picker then shows it, but doesn't offer it to anyone else.
var audioLanguages = strings.Fields(`
	aa ab ae af ak am an ar as av ay az ba be bg bi bm bn bo br bs ca ce ch co cr cs cu cv cy
	da de dv dz ee el en eo es et eu fa ff fi fj fo fr fy ga gd gl gn gu gv ha he hi ho hr ht
	hu hy hz ia id ie ig ii ik io is it iu ja jv ka kg ki kj kk kl km kn ko kr ks ku kv kw ky
	la lb lg li ln lo lt lu lv mg mh mi mk ml mn mr ms mt my na nd ne ng nl no nr nv ny oc oj om
	or os pa pi pl ps pt qu rm rn ro ru rw sa sc sd se sg si sk sl sm sn so sq sr ss st su sv
	sw ta te tg th ti tk tl tn to tr ts tt tw ty ug uk ur uz ve vi vo wa wo xh yi yo za zh zu`)

// audioChoice is one entry of the audio picker's list.
type audioChoice struct {
	// Value is what's saved, and what the entry is told apart by.
	Value string
	// Name is what a chip says, and the list's entry begins with.
	Name string
	// Detail follows the name in the list, to say which entry it is: the code, or what
	// original stands for.
	Detail string
	// Keywords are other things typing finds it by, the codes people know it as.
	Keywords string
}

// languageChoices are the offered languages, by name, built once.
var languageChoices = sync.OnceValue(func() []audioChoice {
	out := make([]audioChoice, 0, len(audioLanguages))
	for _, code := range audioLanguages {
		out = append(out, audioChoice{
			Value: code, Name: languageName(code), Detail: "(" + code + ")",
			Keywords: code + " " + tv.NormalizeLanguage(code),
		})
	}
	// Sorted as a reader would, which isn't by code point: accents and case don't decide it.
	cl := collate.New(language.English)
	slices.SortFunc(out, func(a, b audioChoice) int { return cl.CompareString(a.Name, b.Name) })
	return out
})

// audioPicker is the audio languages field: the languages on offer, and which are chosen.
type audioPicker struct {
	// ID is the combobox's, which is its list's id too, so it can't be an id the page has
	// already: the combobox looks the list up by it. InputID is the text input's, which the
	// field's label points at.
	ID, InputID string
	// Name is the field the choices are submitted as, one value each.
	Name string
	// Selected are the chosen values, most preferred first.
	Selected []string
	// Choices are the entries of the list: original first, then the languages by name, then
	// whatever else is chosen that the list doesn't have.
	Choices []audioChoice
	// Placeholder says what no choice means.
	Placeholder string
}

// newAudioPicker is the picker for a stored audio preference (comma-separated, as the
// command line writes it). original is the language the series was made in, when its
// providers say, and placeholder what an empty choice stands for.
func newAudioPicker(id, inputID, name, stored, original, placeholder string) audioPicker {
	orig := audioChoice{Value: tv.AudioOriginal, Name: "Original", Keywords: tv.AudioOriginal}
	if original != "" {
		orig.Detail = "(" + languageName(original) + ")"
	}
	base := languageChoices()
	p := audioPicker{ID: id, InputID: inputID, Name: name, Placeholder: placeholder}
	p.Choices = append(make([]audioChoice, 0, len(base)+1), orig)
	p.Choices = append(p.Choices, base...)

	for _, entry := range strings.Split(stored, ",") {
		entry = strings.ToLower(strings.TrimSpace(entry))
		if entry == "" {
			continue
		}
		value := pickAudioValue(p.Choices, entry)
		if value == "" {
			// A language the list lacks, or no language at all (a request made by hand). It's
			// still shown, since a chip that isn't an entry can't be removed.
			value = entry
			p.Choices = append(p.Choices, audioChoice{Value: entry, Name: languageName(entry), Keywords: entry})
		}
		if !slices.Contains(p.Selected, value) {
			p.Selected = append(p.Selected, value)
		}
	}
	return p
}

// pickAudioValue is the entry of choices that stands for a stored language, or "" if none
// does. "jpn" and "ja" are the same language, and so are the bibliographic and terminologic
// forms of the three-letter codes, which tv.NormalizeLanguage settles.
func pickAudioValue(choices []audioChoice, entry string) string {
	if entry == tv.AudioOriginal {
		return tv.AudioOriginal
	}
	norm := tv.NormalizeLanguage(entry)
	if norm == tv.Undetermined {
		return ""
	}
	for _, c := range choices {
		if c.Value != tv.AudioOriginal && tv.NormalizeLanguage(c.Value) == norm {
			return c.Value
		}
	}
	return ""
}

// saved is the chosen values as the picker last had them, one string to compare with.
func (p audioPicker) saved() string { return strings.Join(p.Selected, ",") }

// joinAudio is a submitted audio preference, comma-separated. The picker sends one value for
// each language chosen, and a lone empty one so that choosing none still says so.
func joinAudio(values []string) string {
	var out []string
	for _, v := range values {
		if v = strings.TrimSpace(v); v != "" {
			out = append(out, v)
		}
	}
	return strings.Join(out, ",")
}

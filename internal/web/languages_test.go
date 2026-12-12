package web

import (
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"

	"go.urandom.ca/stagehand/internal/tv"
)

// The list is typed by hand, so a typo in it would offer a language that isn't one, or
// the same one twice (under codes that mean it). Every entry has to name itself and be a
// language the rest of the program understands, and be the only one for it.
func TestAudioLanguagesAreLanguages(t *testing.T) {
	seen := map[string]string{}
	for _, c := range languageChoices() {
		if c.Name == c.Value {
			t.Errorf("%q has no name", c.Value)
		}
		norm := tv.NormalizeLanguage(c.Value)
		if norm == tv.Undetermined {
			t.Errorf("%q isn't a language", c.Value)
		}
		if other, ok := seen[norm]; ok {
			t.Errorf("%q and %q are the same language, %s", other, c.Value, norm)
		}
		seen[norm] = c.Value
	}
	for _, code := range []string{"nb", "nn"} {
		if slices.Contains(audioLanguages, code) {
			t.Errorf("%s is Norwegian, which is no", code)
		}
	}
}

// What's stored may be written however the command line takes it: the picker shows each
// language as the list's entry for it, whichever code it was stored under, and shows one the
// list lacks all the same, which a chip that couldn't be taken off would otherwise be.
func TestAudioPickerStoredChoices(t *testing.T) {
	p := newAudioPicker("a-list", "a", "audio", "jpn, FRE, original, ja, jbo, klingon9", "ja", "Default: original")
	want := []string{"ja", "fr", "original", "jbo", "klingon9"}
	if !slices.Equal(p.Selected, want) {
		t.Errorf("selected %v, want %v", p.Selected, want)
	}
	if p.Choices[0].Value != tv.AudioOriginal || p.Choices[0].Detail != "(Japanese)" {
		t.Errorf("original is first and says what it is: %+v", p.Choices[0])
	}
	for _, v := range []string{"jbo", "klingon9"} {
		if !slices.ContainsFunc(p.Choices, func(c audioChoice) bool { return c.Value == v }) {
			t.Errorf("%s is chosen but not an entry, so its chip couldn't be removed", v)
		}
	}
	if none := newAudioPicker("a-list", "a", "audio", "", "", ""); len(none.Selected) != 0 {
		t.Errorf("nothing stored chose %v", none.Selected)
	}
}

// The picker sends one value for each language, and a lone empty one so that choosing none says
// so: without it a cleared field would send nothing, which isn't a setting at all.
func TestAudioSettingFromForm(t *testing.T) {
	for _, c := range []struct {
		name string
		form url.Values
		want string
	}{
		{"several, in the order chosen", url.Values{"audio": {"", "fr", "original"}}, "fr,original"},
		{"one", url.Values{"audio": {"", "en"}}, "en"},
		{"none", url.Values{"audio": {""}}, ""},
		{"typed in, as the command line takes it", url.Values{"audio": {"en, original"}}, "en, original"},
	} {
		req := httptest.NewRequest("POST", "/series/1/settings", strings.NewReader(c.form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		field, value, err := settingFromForm(req)
		if err != nil || field != "audio" || value != c.want {
			t.Errorf("%s: got %q=%q, %v; want audio=%q", c.name, field, value, err, c.want)
		}
		if got := addFormFrom(c.form).Audio; got != c.want {
			t.Errorf("%s: the add form has audio %q, want %q", c.name, got, c.want)
		}
	}
}

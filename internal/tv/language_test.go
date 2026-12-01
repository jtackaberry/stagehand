package tv

import (
	"slices"
	"testing"
)

func TestNormalizeLanguage(t *testing.T) {
	for in, want := range map[string]string{
		"en": "eng", "eng": "eng", "fre": "fra", "FRA": "fra", "chi": "zho",
		"pt-BR": "por", "nb": "nor", "": "und", "und": "und", "not a language": "und",
	} {
		if got := NormalizeLanguage(in); got != want {
			t.Errorf("NormalizeLanguage(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestResolveAudio(t *testing.T) {
	tests := []struct {
		prefs    []string
		original string
		want     []string
	}{
		{[]string{"original"}, "ja", []string{"jpn"}},
		{[]string{"en", "original"}, "jpn", []string{"eng", "jpn"}},
		{[]string{"original", "en"}, "eng", []string{"eng"}},
		{[]string{"original"}, "", nil},
		{[]string{"ORIGINAL", "de"}, "", []string{"deu"}},
	}
	for _, tt := range tests {
		if got := ResolveAudio(tt.prefs, tt.original); !slices.Equal(got, tt.want) {
			t.Errorf("ResolveAudio(%v, %q) = %v, want %v", tt.prefs, tt.original, got, tt.want)
		}
	}
	if _, err := ParseAudio("en, original, klingon"); err == nil {
		t.Error("ParseAudio accepted klingon")
	}
}

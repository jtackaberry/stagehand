package search

import (
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

// Release names spell accented letters every which way: "Zeitenläufer" as it should be,
// "zeitenlaufer" with the accent dropped, "zeitenlaeufer" spelled the German way, and
// "ZeitenlÃÂ¤ufer" when something along the way read UTF-8 as Latin-1. Names and titles are
// normalized so all of those meet: a name is repaired, then every letter loses its accents,
// and each title also counts in its German spelling (see germanSpelling).

// maxRepairs bounds how many layers of mis-encoding repair peels off. Three is more than any
// name seen, and each layer must change the name and leave valid UTF-8, so it stops sooner on
// anything that isn't mis-encoded.
const maxRepairs = 3

// repairEncoding undoes UTF-8 that was decoded as Latin-1, once or more. It only acts on names
// whose letters all fit in Latin-1 and that contain a letter UTF-8 uses to begin a two-byte
// accented character (Ã, Â, Å and the like): read back as bytes, those make valid UTF-8 only
// when they were mis-encoded, so ordinary accented text ("Zeitenläufer") is left alone.
//
// Some tools then drop the invisible control character a second round of mis-encoding leaves
// ("Ã\u0083Â¤" becomes "ÃÂ¤"), which is what Easynews' Dark Matter files have. A lead byte
// followed by another lead byte, where a continuation byte should be, is that: the missing byte
// is the second byte of the lead's own UTF-8 encoding, and putting it back makes the name valid.
func repairEncoding(s string) string {
	for range maxRepairs {
		b, ok := latin1Bytes(s)
		if !ok || !hasLeadPair(b) && !utf8.Valid(b) {
			return s
		}
		if !utf8.Valid(b) {
			b = restoreDropped(b)
		}
		if !utf8.Valid(b) || string(b) == s {
			return s
		}
		s = string(b)
	}
	return s
}

// latin1Bytes is s as Latin-1 bytes, if every rune fits in one. A name with no byte that
// begins a UTF-8 sequence (0xC2 to 0xDF) can't be mis-encoded two-byte text, and isn't either.
func latin1Bytes(s string) ([]byte, bool) {
	b := make([]byte, 0, len(s))
	lead := false
	for _, r := range s {
		if r > 0xFF {
			return nil, false
		}
		lead = lead || r >= 0xC2 && r <= 0xDF
		b = append(b, byte(r))
	}
	return b, lead
}

func isLead(c byte) bool { return c >= 0xC2 && c <= 0xDF }

// hasLeadPair reports a lead byte followed straight away by another, where restoreDropped can
// put back a missing continuation.
func hasLeadPair(b []byte) bool {
	for i := 0; i+1 < len(b); i++ {
		if isLead(b[i]) && isLead(b[i+1]) {
			return true
		}
	}
	return false
}

// restoreDropped puts back the continuation byte after each lead byte that's missing one: the
// second byte of the lead's own UTF-8 encoding, 0x80 | (lead & 0x3F). See repairEncoding.
func restoreDropped(b []byte) []byte {
	out := make([]byte, 0, len(b)+4)
	for i, c := range b {
		out = append(out, c)
		if isLead(c) && i+1 < len(b) && isLead(b[i+1]) {
			out = append(out, 0x80|c&0x3F)
		}
	}
	return out
}

// foldAccents drops letters' accents ("ä" reads as "a"), and spells ß as "ss", which it has
// no accent to lose. Applied to names and titles alike, so an accent spelled or not is the
// same word.
func foldAccents(s string) string {
	if isASCII(s) {
		return s
	}
	var b strings.Builder
	for _, r := range norm.NFD.String(s) {
		switch {
		case unicode.Is(unicode.Mn, r):
		case r == 'ß':
			b.WriteString("ss")
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= utf8.RuneSelf {
			return false
		}
	}
	return true
}

// germanUmlauts spells umlauts the way German does without them.
var germanUmlauts = strings.NewReplacer("ä", "ae", "ö", "oe", "ü", "ue", "Ä", "Ae", "Ö", "Oe", "Ü", "Ue")

// germanSpelling is a title with its umlauts spelled out ("Zeitenläufer" as "Zeitenlaeufer"),
// which German releases often use, or "" when it has none. foldAccents covers the other
// spelling, with the umlauts' dots dropped.
func germanSpelling(title string) string {
	if g := germanUmlauts.Replace(title); g != title {
		return g
	}
	return ""
}

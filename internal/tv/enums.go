package tv

import (
	"encoding/json"
	"fmt"
	"strings"
)

// RefKind names a cross-reference to another catalogue.
//
// It lives here rather than with the providers because the store persists it too, and this
// package is the one place both can import without either reaching into the other.
type RefKind string

const (
	RefKindTheTVDB RefKind = "thetvdb"
	RefKindTVmaze  RefKind = "tvmaze"
	RefKindIMDB    RefKind = "imdb"
	RefKindTMDB    RefKind = "tmdb"
)

// Status is an episode's local state: whether we want it, have it, or have decided not to.
//
// Stored in the database as an integer, and like SeriesStatus the values are fixed to what the
// previous system wrote.
type Status int

const (
	// StatusNone is undecided: neither wanted nor had. New episodes start here and are promoted
	// to StatusNeed once they become eligible.
	StatusNone Status = 0
	// StatusNeed is wanted, and will be searched for.
	StatusNeed Status = 1
	// StatusHave is downloaded.
	StatusHave Status = 2
	// StatusNeedForced is wanted regardless of air date, age or season.
	StatusNeedForced Status = 3
	// StatusIgnore is explicitly unwanted, and never promoted.
	StatusIgnore Status = 4
)

// statusNames is the vocabulary for both the CLI and JSON. "forced" rather than "needforced"
// because it's what people type.
var statusNames = map[Status]string{
	StatusNone:       "none",
	StatusNeed:       "need",
	StatusHave:       "have",
	StatusNeedForced: "forced",
	StatusIgnore:     "ignore",
}

// String names the status.
func (s Status) String() string {
	if name, ok := statusNames[s]; ok {
		return name
	}
	return fmt.Sprintf("status(%d)", int(s))
}

// Wanted reports whether the episode should be searched for and downloaded.
func (s Status) Wanted() bool {
	return s == StatusNeed || s == StatusNeedForced
}

// ParseStatus reads a status name, case-insensitively.
func ParseStatus(name string) (Status, error) {
	name = strings.ToLower(strings.TrimSpace(name))
	for s, n := range statusNames {
		if n == name {
			return s, nil
		}
	}
	return 0, fmt.Errorf("tv: %q is not an episode status (want none, need, have, forced or ignore)", name)
}

// MarshalJSON writes the name rather than the number, for the same reason SeriesStatus does.
func (s Status) MarshalJSON() ([]byte, error) {
	return json.Marshal(s.String())
}

// UnmarshalJSON reads what MarshalJSON writes.
func (s *Status) UnmarshalJSON(data []byte) error {
	var name string
	if err := json.Unmarshal(data, &name); err != nil {
		return err
	}
	parsed, err := ParseStatus(name)
	if err != nil {
		return err
	}
	*s = parsed
	return nil
}

// Quality is the resolution class a subscription wants.
//
// Stored as its string value, so these spellings are persisted and must not change.
type Quality string

const (
	QualityUHD Quality = "UHD"
	QualityHD  Quality = "HD"
	QualitySD  Quality = "SD"
	QualityAny Quality = "Any"
)

// ParseQuality reads a quality name, case-insensitively, returning the canonical spelling.
func ParseQuality(name string) (Quality, error) {
	for _, q := range []Quality{QualityUHD, QualityHD, QualitySD, QualityAny} {
		if strings.EqualFold(string(q), strings.TrimSpace(name)) {
			return q, nil
		}
	}
	return "", fmt.Errorf("tv: %q is not a quality (want UHD, HD, SD or Any)", name)
}

// Identifier says how a series' episodes are named in releases: by episode code, or by air
// date for daily shows. Stored as its string value.
type Identifier string

const (
	IdentifierEpcode Identifier = "epcode"
	IdentifierDate   Identifier = "date"
)

// ParseIdentifier reads an identifier name, case-insensitively.
func ParseIdentifier(name string) (Identifier, error) {
	switch id := Identifier(strings.ToLower(strings.TrimSpace(name))); id {
	case IdentifierEpcode, IdentifierDate:
		return id, nil
	}
	return "", fmt.Errorf("tv: %q is not an identifier (want epcode or date)", name)
}

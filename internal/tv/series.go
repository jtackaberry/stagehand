package tv

import "time"

// Subscription is the user's settings for a series. All of it is local state: a refresh never
// touches it.
type Subscription struct {
	// Preferred names the provider whose episode numbering is authoritative for this series.
	Preferred string `json:"preferred"`
	// Ordering is the provider's numbering scheme. Empty means the provider's default.
	Ordering string `json:"ordering,omitempty"`
	// Resolutions and DynamicRange are what releases the series accepts, most preferred
	// first. Anything outside them is never downloaded unless the user chooses it.
	Resolutions  Resolutions   `json:"resolutions"`
	DynamicRange DynamicRanges `json:"dynamic_range"`
	// Path is the series directory, relative to the TV directory unless absolute. It's fixed
	// when the series is added and deliberately never recomputed from the name, because every
	// stored episode filename is relative to it. A provider renaming the series would otherwise
	// split it across two directories.
	Path         string     `json:"path"`
	Flat         bool       `json:"flat"`
	Paused       bool       `json:"paused"`
	Upgrade      bool       `json:"upgrade"`
	Identifier   Identifier `json:"identifier"`
	SearchString string     `json:"search_string,omitempty"`
	// Audio is the series' own audio preference, overriding the global one when set: language
	// codes and AudioOriginal, most preferred first.
	Audio         []string `json:"audio,omitempty"`
	WarnConflicts bool     `json:"warn_conflicts"`
}

// SeriesInfo is what providers say about a series. A refresh replaces all of it.
type SeriesInfo struct {
	Name     string       `json:"name"`
	Overview string       `json:"overview,omitempty"`
	Status   SeriesStatus `json:"status"`
	Started  string       `json:"started,omitempty"` // YYYY-MM-DD
	Runtime  int          `json:"runtime,omitempty"` // minutes
	Airtime  string       `json:"airtime,omitempty"` // HH:MM
	IMDBID   string       `json:"imdb_id,omitempty"`
	Genres   []string     `json:"genres,omitempty"`
	// OriginalLanguage is the ISO 639-2/T code of the language the series was made in, empty
	// when no provider says.
	OriginalLanguage string `json:"original_language,omitempty"`
	Poster           string `json:"poster,omitempty"`
	Banner           string `json:"banner,omitempty"`
	// AltTitles are the other titles the providers list the series under: aliases, and the
	// name in other languages. Matching accepts them, as it does the user's spellings, but
	// they're never queried.
	AltTitles []AltTitle `json:"alt_titles,omitempty"`
	// Orderings are the episode numberings the preferred provider publishes the series in.
	// They're stored with the series so its page can offer them without asking the provider,
	// and they're the preferred provider's alone: another provider's slugs mean nothing to it.
	Orderings []Ordering `json:"orderings,omitempty"`
}

// Ordering is an episode numbering scheme a provider publishes a series in: aired order, DVD
// order and so on. Slug is what asking the provider for that numbering takes.
type Ordering struct {
	Slug        string `json:"slug"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	IsDefault   bool   `json:"is_default"`
}

// AltTitle is one of a series' other titles, and the ISO 639-2 language it's in when the
// provider says, which decides the order they're shown in.
type AltTitle struct {
	Name     string `json:"name"`
	Language string `json:"language,omitempty"`
}

// AltTitleNames are the titles alone, which is all matching needs.
func (s *SeriesInfo) AltTitleNames() []string {
	out := make([]string, len(s.AltTitles))
	for i, t := range s.AltTitles {
		out[i] = t.Name
	}
	return out
}

// Series is a subscribed series: the user's settings alongside the provider content. There's
// no such thing as an unsubscribed series, so the two always travel together.
type Series struct {
	ID int64 `json:"id"`
	Subscription
	SeriesInfo

	// Providers maps provider name to that provider's id for this series. This is the identity
	// of record, and a refresh only ever adds to it.
	Providers map[string]string `json:"providers"`

	ConflictRatio float64    `json:"conflict_ratio"`
	ConflictAcked bool       `json:"conflict_acked"`
	AddedAt       time.Time  `json:"added_at"`
	RefreshedAt   *time.Time `json:"refreshed_at,omitempty"`
}

// Schedule returns what's needed to work out when the series' episodes air.
func (s *Series) Schedule() Schedule {
	return Schedule{Airtime: s.Airtime, Runtime: time.Duration(s.Runtime) * time.Minute}
}

// AudioLanguages resolves the series' audio preference, or the global one when it has none,
// into ISO 639-2/T codes, most preferred first. It also returns the original language it
// resolved AudioOriginal to: the series' own, or fallback when no provider said.
func (s *Series) AudioLanguages(global []string, fallback string) (langs []string, original string) {
	prefs := s.Audio
	if len(prefs) == 0 {
		prefs = global
	}
	original = s.OriginalLanguage
	if original == "" {
		original = NormalizeLanguage(fallback)
		if original == Undetermined {
			original = ""
		}
	}
	return ResolveAudio(prefs, original), original
}

package tv

import (
	"fmt"
	"time"
)

// Episode is one stored episode: the merged provider content plus the local state that
// survives every refresh.
//
// It holds its series' id rather than a pointer to the series. A caller that needs both loads
// both, so there's never a second live copy of anything to disagree with the first.
type Episode struct {
	ID       int64 `json:"id"`
	SeriesID int64 `json:"series_id"`

	// Content, replaced on refresh. The season and episode numbers always come from the
	// series' preferred provider.
	Season         int    `json:"season"`
	Episode        int    `json:"episode"`
	AbsoluteNumber int    `json:"absolute_number,omitempty"`
	Name           string `json:"name,omitempty"`
	Overview       string `json:"overview,omitempty"`
	// Airdate is YYYY-MM-DD, empty when unknown.
	Airdate string `json:"airdate,omitempty"`
	// AirsAt is the exact air time, when a provider publishes one.
	AirsAt *time.Time `json:"airs_at,omitempty"`

	// Local state, which a refresh never touches.
	Status   Status `json:"status"`
	Filename string `json:"filename,omitempty"`
	// File describes the downloaded file, nil when there isn't one.
	File *FileInfo `json:"file,omitempty"`
	// RetrievalError says why the last retrieval left the episode still wanted, when the
	// reason belongs to the episode rather than to one candidate.
	RetrievalError   string    `json:"retrieval_error,omitempty"`
	RetrievalErrorAt time.Time `json:"retrieval_error_at,omitzero"`

	// Conflicted is set when reconciliation found the providers disagreeing about this episode.
	Conflicted bool `json:"conflicted"`
	// Orphaned is set when no provider lists this episode any more but it has local state
	// worth keeping.
	Orphaned bool `json:"orphaned"`
}

// FileInfo is what a probe of a downloaded file found, and the score of the candidate it came
// from.
type FileInfo struct {
	Size   int64  `json:"size"`
	Width  int    `json:"width,omitempty"`
	Height int    `json:"height,omitempty"`
	Codec  string `json:"codec,omitempty"`
	Score  int64  `json:"score"`
}

// FormatCode renders a season and episode as s01e05.
func FormatCode(season, episode int) string {
	return fmt.Sprintf("s%02de%02d", season, episode)
}

// DisplayCode is how the UI names an episode, or the consecutive episodes of one file: 1x05,
// 1x01-02 within a season, 1x12-2x01 across seasons, or the air date for a series named by
// date. Numbers aren't padded, so the code is as short as it can be. It's fixed, whatever the
// naming templates say, so renaming files never changes how an episode looks on a page. A date
// series' episode with no air date falls back to its season and episode.
func DisplayCode(id Identifier, eps ...*Episode) string {
	if len(eps) == 0 {
		return ""
	}
	first, last := eps[0], eps[len(eps)-1]
	if id == IdentifierDate && first.Airdate != "" {
		return first.Airdate
	}
	code := fmt.Sprintf("%dx%d", first.Season, first.Episode)
	switch {
	case len(eps) == 1, last.Season == first.Season && last.Episode == first.Episode:
	case last.Season == first.Season:
		code += fmt.Sprintf("-%d", last.Episode)
	default:
		code += fmt.Sprintf("-%dx%d", last.Season, last.Episode)
	}
	return code
}

// Code renders the episode's slot as s01e05.
func (e *Episode) Code() string {
	return FormatCode(e.Season, e.Episode)
}

// Schedule is the series-level timing an episode's air time depends on.
type Schedule struct {
	// Airtime is HH:MM in local time, empty when unknown.
	Airtime string
	// Runtime is zero when unknown, which makes an episode count as aired the moment it starts
	// rather than leaving the question unanswerable.
	Runtime time.Duration
}

// AirTime reports when the episode starts airing, and whether that's known at all.
//
// An exact time from the provider wins. Otherwise it's the air date at the series' air time in
// loc, or at midnight when the series has no air time. That fallback is wrong by however far
// the network's timezone is from loc, which is the best that can be done without the exact time.
func (e *Episode) AirTime(sched Schedule, loc *time.Location) (time.Time, bool) {
	if e.AirsAt != nil {
		return *e.AirsAt, true
	}
	if e.Airdate == "" {
		return time.Time{}, false
	}
	day, err := time.ParseInLocation(time.DateOnly, e.Airdate, loc)
	if err != nil {
		return time.Time{}, false
	}
	if clock, err := time.Parse("15:04", sched.Airtime); err == nil {
		day = day.Add(time.Duration(clock.Hour())*time.Hour + time.Duration(clock.Minute())*time.Minute)
	}
	return day, true
}

// Aired reports whether the episode has finished airing. An episode with no known air time
// hasn't.
func (e *Episode) Aired(now time.Time, sched Schedule) bool {
	start, ok := e.AirTime(sched, now.Location())
	return ok && !now.Before(start.Add(sched.Runtime))
}

// Obsolete reports whether the episode started airing more than window ago. It's only
// meaningful for undecided episodes: something old enough isn't worth starting to want, but an
// episode already wanted stays wanted however old it gets.
func (e *Episode) Obsolete(now time.Time, sched Schedule, window time.Duration) bool {
	start, ok := e.AirTime(sched, now.Location())
	return ok && !start.After(now.Add(-window))
}

// Eligible reports whether an undecided episode should be promoted to StatusNeed: it has
// aired, not so long ago that it's obsolete, and isn't a special.
//
// Season 0 is excluded because it holds specials, recaps and webisodes, which providers number
// inconsistently and people rarely want. Anyone who does can force one. Pausing a series is
// deliberately not checked here, since it's a property of the subscription, not the episode.
func (e *Episode) Eligible(now time.Time, sched Schedule, obsoleteWindow time.Duration) bool {
	return e.Promotable() &&
		e.Aired(now, sched) &&
		!e.Obsolete(now, sched, obsoleteWindow)
}

// Promotable reports whether an undecided episode could ever become eligible: Eligible without
// the conditions that depend on when it aired. One that isn't will never be wanted unless the
// user says so, whatever its air date.
func (e *Episode) Promotable() bool {
	return e.Status == StatusNone && e.Season != 0
}

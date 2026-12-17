package manager

import (
	"cmp"
	"context"
	"slices"
	"strings"
	"time"

	"go.urandom.ca/stagehand/internal/log"
	"go.urandom.ca/stagehand/internal/store"
	"go.urandom.ca/stagehand/internal/tv"
)

// What the Upcoming page shows: the episodes airing around now, across every series.

const (
	// UpcomingDaysBack is how many days before today the page looks back, for the episodes it
	// lists as recently aired.
	UpcomingDaysBack = 3
	// UpcomingDaysAhead is how many days after today it looks ahead, today not counted.
	UpcomingDaysAhead = 14
)

// UpcomingEpisode is one episode in the window, with the facts its display state derives from.
type UpcomingEpisode struct {
	EpisodeFacts
	// Air is when the episode starts airing, in the zone Upcoming was asked about. It's the
	// exact time when TimeKnown, and otherwise the air date at the series' usual air time (or
	// midnight), which pages use to place the episode on a day and to order it, but not to
	// tell anyone what time it is.
	Air       time.Time
	TimeKnown bool
}

// UpcomingSeries is what a card shows about its series besides the name.
type UpcomingSeries struct {
	// Banner and Poster are the hashes of the cached images, empty for one the series lacks.
	Banner, Poster string
	External       ExternalIDs
}

// NextAiring is the first episode that airs after the window.
type NextAiring struct {
	SeriesID int64
	Series   string
	// Code is the episode's display code (3x7, or its air date).
	Code      string
	Air       time.Time
	TimeKnown bool
}

// Upcoming is the episodes airing from UpcomingDaysBack days ago to UpcomingDaysAhead days
// ahead.
type Upcoming struct {
	SharedFacts
	// Episodes are ordered by air time, then series name. An episode is in the window by the
	// day it airs on in the zone asked about, so one airing at 01:00 UTC belongs to the
	// evening before in Toronto.
	Episodes []UpcomingEpisode
	// Series holds what the cards show about each series that has an episode in Episodes.
	Series map[int64]UpcomingSeries
	// Next is the first episode airing after the window, set only when nothing in the window
	// is still to come (nothing from today onward), which is when a page wants to name it.
	Next *NextAiring
}

// States derives the state of each episode, in the same order, as every other page does.
func (u *Upcoming) States() []EpisodeState {
	out := make([]EpisodeState, len(u.Episodes))
	for i, e := range u.Episodes {
		out[i] = Derive(e.EpisodeFacts, u.SharedFacts)
	}
	return out
}

// Upcoming gathers the episodes airing from three days before today to fourteen days after,
// where today is now's calendar day in now's zone. Episodes with no air date are left out, as
// are orphans. It reads in a fixed number of queries however many series there are.
//
// Display states are derived as of the real time, so a caller passing another now (a test
// checking where midnight falls) moves only the days.
func (m *Manager) Upcoming(ctx context.Context, now time.Time) (*Upcoming, error) {
	st, err := m.store()
	if err != nil {
		return nil, err
	}
	loc := now.Location()
	today := civilDay(now)
	first := today.AddDate(0, 0, -UpcomingDaysBack)
	end := today.AddDate(0, 0, UpcomingDaysAhead+1)

	// An air date is a calendar date at the network, and the episode's day here can differ
	// from it by one either way, so the store cuts a day wider than the window and the exact
	// cut is made on the air time below.
	orphaned := false
	eps, err := st.ListEpisodes(ctx, store.EpisodeFilter{
		AirdateFrom: first.AddDate(0, 0, -1).Format(time.DateOnly),
		AirdateTo:   end.Format(time.DateOnly),
		Orphaned:    &orphaned,
	})
	if err != nil {
		return nil, err
	}
	facts, err := m.EpisodeFacts(ctx, eps)
	if err != nil {
		return nil, err
	}
	out := &Upcoming{SharedFacts: facts.SharedFacts}
	ahead := false
	for _, f := range facts.Episodes {
		air, ok := f.Episode.AirTime(f.Schedule, loc)
		if !ok {
			continue
		}
		air = air.In(loc)
		if day := civilDay(air); day.Before(first) || !day.Before(end) {
			continue
		} else if !day.Before(today) {
			ahead = true
		}
		out.Episodes = append(out.Episodes, UpcomingEpisode{EpisodeFacts: f, Air: air, TimeKnown: f.Episode.AirsAt != nil})
	}
	slices.SortStableFunc(out.Episodes, func(a, b UpcomingEpisode) int {
		return cmp.Or(a.Air.Compare(b.Air), strings.Compare(strings.ToLower(a.Series), strings.ToLower(b.Series)),
			cmp.Compare(a.Episode.Season, b.Episode.Season), cmp.Compare(a.Episode.Episode, b.Episode.Episode))
	})

	series, err := st.ListSeries(ctx)
	if err != nil {
		return nil, err
	}
	if len(out.Episodes) > 0 {
		out.Series = m.upcomingSeries(ctx, st, series)
	}
	if !ahead {
		if out.Next, err = m.nextAiring(ctx, st, series, end, loc); err != nil {
			return nil, err
		}
	}
	log.Debug("upcoming episodes", "episodes", len(out.Episodes), "ahead", ahead)
	return out, nil
}

// upcomingSeries reads what the cards show of each series: its artwork's hashes and its ids in
// other catalogues. Artwork and links are decoration, so a failure to read either leaves the
// cards plainer, not missing.
func (m *Manager) upcomingSeries(ctx context.Context, st store.Store, series []*tv.Series) map[int64]UpcomingSeries {
	banners, err := st.SeriesWithImage(ctx, store.ImageBanner)
	if err != nil {
		log.Debug("couldn't read which series have banners", "error", err)
	}
	posters, err := st.SeriesWithImage(ctx, store.ImagePoster)
	if err != nil {
		log.Debug("couldn't read which series have posters", "error", err)
	}
	refs, err := st.SeriesRefs(ctx)
	if err != nil {
		log.Debug("couldn't read the series' references", "error", err)
	}
	out := make(map[int64]UpcomingSeries, len(series))
	for _, s := range series {
		out[s.ID] = UpcomingSeries{Banner: banners[s.ID], Poster: posters[s.ID], External: externalIDs(s, refs[s.ID])}
	}
	return out
}

// nextAiring finds the first episode that airs on or after the day end, nil if none is known.
func (m *Manager) nextAiring(ctx context.Context, st store.Store, series []*tv.Series, end time.Time, loc *time.Location) (*NextAiring, error) {
	orphaned := false
	// A day early, for the same reason Upcoming cuts a day wide.
	eps, err := st.ListEpisodes(ctx, store.EpisodeFilter{AirdateFrom: end.AddDate(0, 0, -1).Format(time.DateOnly), Orphaned: &orphaned})
	if err != nil {
		return nil, err
	}
	byID := make(map[int64]*tv.Series, len(series))
	for _, s := range series {
		byID[s.ID] = s
	}
	var best *NextAiring
	for _, e := range eps {
		s := byID[e.SeriesID]
		if s == nil {
			continue
		}
		air, ok := e.AirTime(s.Schedule(), loc)
		if !ok || civilDay(air.In(loc)).Before(end) {
			continue
		}
		if best != nil && !air.Before(best.Air) {
			continue
		}
		best = &NextAiring{SeriesID: s.ID, Series: s.Name, Code: tv.DisplayCode(s.Identifier, e), Air: air.In(loc), TimeKnown: e.AirsAt != nil}
	}
	return best, nil
}

// civilDay is the start of t's calendar day, in t's zone.
func civilDay(t time.Time) time.Time {
	y, mo, d := t.Date()
	return time.Date(y, mo, d, 0, 0, 0, 0, t.Location())
}

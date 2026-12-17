package web

import (
	"cmp"
	"context"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/a-h/templ"

	"go.urandom.ca/stagehand/internal/events"
	"go.urandom.ca/stagehand/internal/log"
	"go.urandom.ca/stagehand/internal/manager"
)

// The Upcoming page: the episodes airing over the next two weeks, grouped by day, and what
// aired in the last three days with the state each is in. The whole list is one live region,
// re-rendered at midnight too, since which group an episode is in depends on the date.

func init() {
	pageRegions["/upcoming"] = []region{
		// task, because a search starting or ending changes the state of an episode that's aired.
		{id: "upcoming", topics: []events.Topic{events.TopicSeries, events.TopicLibrary, events.TopicQueue, events.TopicTask},
			daily: true, render: renderUpcoming},
		// Progress for the downloads among the recently aired. Only the cells on the page apply.
		{id: "upcoming-progress", progress: true, parts: renderQueueProgress},
	}
}

func (w *Web) handleUpcoming(rw http.ResponseWriter, r *http.Request) {
	v := newView(w.manager, r.URL.Query())
	v.clock = w.clock
	content := map[string]templ.Component{}
	for _, rg := range pageRegions["/upcoming"] {
		if rg.render == nil {
			continue
		}
		c, err := rg.render(r.Context(), v)
		if err != nil {
			log.Info("couldn't render the upcoming page", "region", rg.id, "error", err)
			c = regionError()
		}
		content[rg.id] = c
	}
	w.render(rw, r, http.StatusOK, upcomingPage(page{Title: "Upcoming", Section: sectionUpcoming}, content))
}

// upcomingCard is one episode.
type upcomingCard struct {
	ID       int64
	SeriesID int64
	Series   string
	Code     string
	Title    string
	Overview string
	State    manager.EpisodeState
	// When says when the episode airs, with the time when it's known exactly, and Air is the
	// time itself. Within a day's group the day is already said, so When is only the time, or
	// nothing.
	When string
	Air  time.Time
	// DateOnly says When has no time in it.
	DateOnly       bool
	Banner, Poster seriesBanner
	External       manager.ExternalIDs
	// Muted is an episode nobody is going to be downloading: one ignored, or a special.
	Muted bool
}

// upcomingGroup is the episodes of a day, or the recently aired ones.
type upcomingGroup struct {
	// ID is the group's element, which morphing matches groups by.
	ID    string
	Label string
	// Recent is the recently aired group, whose cards say the date as well as the time.
	Recent bool
	Cards  []upcomingCard
}

// upcomingNext is the episode named when nothing is airing soon.
type upcomingNext struct {
	SeriesID int64
	Series   string
	Code     string
	// When is its date, with the year when that isn't this one.
	When string
	Air  time.Time
}

// upcomingView is what the page shows.
type upcomingView struct {
	Groups []upcomingGroup
	// NothingAhead says no episode is airing today or later in the window, so the page says
	// so, and names Next if there's one.
	NothingAhead bool
	Next         *upcomingNext
	// NoSeries says there's nothing to show because nothing is subscribed.
	NoSeries bool
	Now      time.Time
}

func renderUpcoming(ctx context.Context, v *view) (templ.Component, error) {
	now := v.Now()
	up, err := v.m.Upcoming(ctx, now)
	if err != nil {
		return nil, err
	}
	uv := buildUpcoming(up, now)
	if len(up.Episodes) == 0 && up.Next == nil {
		entries, err := v.Library(ctx)
		if err != nil {
			return nil, err
		}
		uv.NoSeries = len(entries) == 0
	}
	return upcomingList(uv), nil
}

// dayLabel names a day for a heading: Today, Tomorrow, the weekday for the rest of this
// week (weeks run Monday to Sunday), and after that the date, like "Mon 28 Dec". A weekday
// name alone would be ambiguous once it could mean either this week's or next's.
func dayLabel(day, today time.Time) string {
	switch {
	case day.Equal(today):
		return "Today"
	case day.Equal(today.AddDate(0, 0, 1)):
		return "Tomorrow"
	}
	dy, dw := day.ISOWeek()
	if ty, tw := today.ISOWeek(); dy == ty && dw == tw {
		return day.Format("Monday")
	}
	return day.Format("Mon 2 Jan")
}

// buildUpcoming groups the episodes: those that aired before today newest first, then a group
// for each day from today, each in air order. Days with nothing have no group.
func buildUpcoming(up *manager.Upcoming, now time.Time) upcomingView {
	today := civilDay(now)
	uv := upcomingView{Now: now, NothingAhead: true}
	states := up.States()
	var recent []upcomingCard
	var days []upcomingGroup
	for i, e := range up.Episodes {
		day := civilDay(e.Air)
		s := up.Series[e.Episode.SeriesID]
		card := upcomingCard{
			ID: e.Episode.ID, SeriesID: e.Episode.SeriesID, Series: e.Series, Code: displayCode(e.EpisodeFacts),
			Title: e.Episode.Name, Overview: strings.TrimSpace(e.Episode.Overview), State: states[i], Air: e.Air,
			Banner: seriesBanner{Shown: s.Banner != "", Hash: s.Banner}, Poster: seriesBanner{Shown: s.Poster != "", Hash: s.Poster},
			External: s.External,
			Muted:    e.Episode.Season == 0 || states[i].State == manager.StateIgnored,
		}
		recentCard := day.Before(today)
		switch {
		case recentCard && e.TimeKnown:
			card.When = e.Air.Format("Mon 2 Jan, 15:04")
		case recentCard:
			card.When, card.DateOnly = e.Air.Format("Mon 2 Jan"), true
		case e.TimeKnown:
			card.When = e.Air.Format("15:04")
		default:
			card.DateOnly = true
		}
		if recentCard {
			recent = append(recent, card)
			continue
		}
		uv.NothingAhead = false
		if n := len(days); n == 0 || days[n-1].ID != "upcoming-"+day.Format(time.DateOnly) {
			days = append(days, upcomingGroup{ID: "upcoming-" + day.Format(time.DateOnly), Label: dayLabel(day, today)})
		}
		days[len(days)-1].Cards = append(days[len(days)-1].Cards, card)
	}
	if len(recent) > 0 {
		// Newest first, and by name among those airing together.
		slices.SortStableFunc(recent, func(a, b upcomingCard) int {
			return cmp.Or(b.Air.Compare(a.Air), strings.Compare(strings.ToLower(a.Series), strings.ToLower(b.Series)))
		})
		uv.Groups = append(uv.Groups, upcomingGroup{ID: "upcoming-recent", Label: "Recently aired", Recent: true, Cards: recent})
	}
	uv.Groups = append(uv.Groups, days...)
	if n := up.Next; n != nil {
		when := n.Air.Format("Mon 2 Jan")
		if n.Air.Year() != now.Year() {
			when += " " + n.Air.Format("2006")
		}
		uv.Next = &upcomingNext{SeriesID: n.SeriesID, Series: n.Series, Code: n.Code, When: when, Air: n.Air}
	}
	return uv
}

// initial is the letter a series without a poster stands in for it with.
func initial(name string) string {
	for _, r := range name {
		if r >= '0' && r <= '9' || r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z' || r > 127 {
			return strings.ToUpper(string(r))
		}
	}
	return "?"
}

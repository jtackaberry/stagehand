package web

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/a-h/templ"

	"go.urandom.ca/stagehand/internal/manager"
)

// opensVersions says clicking the episode's status opens its versions dialog. It does in every
// state but those with nothing to show or do: an episode yet to air, and one ignored with no
// versions, whose Want is in its row.
func opensVersions(st manager.EpisodeState) bool {
	switch st.State {
	case manager.StateUpcoming:
		return false
	case manager.StateIgnored:
		return st.Candidates.Total > 0
	}
	return true
}

// statusOpenerClass makes a status that opens the dialog look like it does, without being a
// control: the row's versions button stays the keyboard and screen-reader route, so the status
// isn't focusable and adds no tab stop. A status that does nothing looks as it always has.
const statusOpenerClass = "cursor-pointer [&:hover_.status-badge]:brightness-125 [&:hover_.status-badge]:ring-1 [&:hover_.status-badge]:ring-current/40"

// statusOpener is the attributes that make an episode's status open its versions dialog when
// clicked, on the element around it, which progress ticks don't replace: the URL the dialog's
// content comes from, which versions.js's delegated handler fetches. Empty when it doesn't.
func statusOpener(ctx context.Context, episodeID int64, st manager.EpisodeState) templ.Attributes {
	if !opensVersions(st) {
		return nil
	}
	return templ.Attributes{"data-opens-versions": string(href(ctx, "/episodes/"+strconv.FormatInt(episodeID, 10)+"/versions"))}
}

// versionsPhrase says in a few words, under a No usable version badge, why none of an
// episode's versions can be had: "3 failed, 1 rejected". The badge already says none is
// usable, and a card has room for one line, so it's only the reasons. Possible matches are the
// ones the user can do something about, so when there are any they're all it mentions: "No
// exact match, 2 possible". Versions the series refuses are the same, after those. The versions
// dialog has the rest.
func versionsPhrase(st manager.EpisodeState) string {
	c := st.Candidates
	if c.Possible > 0 {
		return fmt.Sprintf("No exact match, %d possible", c.Possible)
	}
	if c.Refused > 0 {
		return fmt.Sprintf("None the series accepts, %d refused", c.Refused)
	}
	var why []string
	for _, r := range []struct {
		n    int
		what string
	}{
		{c.Exhausted, "failed"},
		{c.Rejected, "rejected"},
		{c.Excluded, "rejected by you"},
		{c.Unavailable, "no longer available"},
		{c.Disqualified, "disqualified"},
		{c.Retrieved, "downloaded before"},
		{c.Active, "downloading"},
	} {
		if r.n > 0 {
			why = append(why, fmt.Sprintf("%d %s", r.n, r.what))
		}
	}
	if len(why) == 0 {
		// Only a reserved disposition is counted nowhere else.
		return plural(c.Total, "version", "versions") + ", none usable"
	}
	return strings.Join(why, ", ")
}

// statusTip is what episodeStatus shows under its badge, as one line of text, for a compact
// status column to put in the badge's tooltip. A download's progress isn't in it: the column
// shows that.
func statusTip(st manager.EpisodeState, now time.Time) string {
	var parts []string
	switch st.State {
	case manager.StateElsewhere:
		parts = append(parts, "in another Stagehand process")
	case manager.StateReplacing:
		if q := st.Queue; q != nil {
			switch q.State {
			case manager.QueueElsewhere:
				parts = append(parts, "downloading in another Stagehand process")
			case manager.QueueHeld:
				parts = append(parts, "failed: "+q.Reason)
			}
		}
	case manager.StateFailed:
		if st.Queue != nil && st.Queue.Reason != "" {
			parts = append(parts, st.Queue.Reason)
		}
	case manager.StateNoUsable:
		parts = append(parts, versionsPhrase(st))
	}
	switch st.State {
	case manager.StateFailed, manager.StateNoUsable, manager.StateNotSearched, manager.StateNotFound:
		if !st.LastSearched.IsZero() {
			parts = append(parts, "searched "+relTime(now, st.LastSearched))
		}
		if !st.NextCheck.IsZero() {
			parts = append(parts, "next check "+relTime(now, st.NextCheck))
		}
	}
	if st.Paused && (st.State != manager.StateQueued || st.QueuePosition == 0) {
		parts = append(parts, "series paused")
	}
	return strings.Join(parts, " · ")
}

package web

import (
	"fmt"
	"strings"
	"time"

	"go.urandom.ca/stagehand/internal/manager"
)

// versionsPhrase says in a few words why none of an episode's versions can be had: "3
// versions, none usable: 2 failed, 1 rejected". Possible matches come first, since they're
// the ones the user can do something about, and when they're all there is, they're all it
// says: "2 possible matches".
func versionsPhrase(st manager.EpisodeState) string {
	c := st.Candidates
	if c.Possible > 0 && c.Possible == c.Total {
		return plural(c.Possible, "possible match", "possible matches")
	}
	var why []string
	if c.Possible > 0 {
		why = append(why, plural(c.Possible, "possible match", "possible matches"))
	}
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
	s := plural(c.Total, "version", "versions") + ", none usable"
	if c.Total == 1 {
		s = "1 version, not usable"
	}
	if len(why) > 0 {
		s += ": " + strings.Join(why, ", ")
	}
	return s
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

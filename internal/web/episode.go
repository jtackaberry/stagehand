package web

import (
	"fmt"
	"strings"

	"go.urandom.ca/stagehand/internal/manager"
)

// versionsPhrase says in a few words why none of an episode's versions can be had: "3
// versions, none usable: 2 failed, 1 rejected".
func versionsPhrase(st manager.EpisodeState) string {
	c := st.Candidates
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
	s := plural(c.Total, "version", "versions") + ", none usable"
	if c.Total == 1 {
		s = "1 version, not usable"
	}
	if len(why) > 0 {
		s += ": " + strings.Join(why, ", ")
	}
	return s
}

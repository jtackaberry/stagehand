package manager

import (
	"context"
	"strconv"
	"strings"
	"testing"
	"time"

	"go.urandom.ca/stagehand/internal/tv"
)

// addAiring subscribes to a series whose episodes are numbered 1 upward in the order given.
// Each is an air date, optionally with an exact time after a space.
func (e *env) addAiring(name, providerID string, refs map[tv.RefKind]string, imdb string, airs ...string) {
	e.t.Helper()
	r := tv.SeriesRefresh{Preferred: "p", Sources: []tv.SeriesSource{{Provider: "p", ID: providerID, Refs: refs,
		Info: tv.SeriesInfo{Name: name, IMDBID: imdb}}}}
	for i, a := range airs {
		date, stamp, _ := strings.Cut(a, " ")
		m := tv.ProviderEpisode{Provider: "p", ProviderID: providerID + "-" + strconv.Itoa(i), Season: 1, Episode: i + 1, Airdate: date}
		if stamp != "" {
			at, err := time.Parse(time.RFC3339, stamp)
			if err != nil {
				e.t.Fatal(err)
			}
			m.AirsAt = &at
		}
		r.Episodes.Groups = append(r.Episodes.Groups, tv.EpisodeGroup{Status: tv.StatusNone, Members: []tv.ProviderEpisode{m}})
	}
	sub := tv.Subscription{Preferred: "p", Resolutions: tv.Resolutions{tv.ResolutionHD}, DynamicRange: tv.AllDynamicRanges,
		Path: strings.ReplaceAll(name, " ", "_"), Identifier: tv.IdentifierEpcode}
	if _, err := e.st.AddSeries(context.Background(), sub, r); err != nil {
		e.t.Fatal(err)
	}
}

// codes lists the episodes as "Series code" in order, with a * after those whose time is exact.
func (u *Upcoming) codes() []string {
	var out []string
	for _, e := range u.Episodes {
		c := e.Series + " " + tv.DisplayCode(e.Identifier, e.Episode)
		if e.TimeKnown {
			c += "*"
		}
		out = append(out, c)
	}
	return out
}

// The window is cut by the day an episode airs on in the viewer's zone, not by its air date,
// which is the network's. Episodes order by air time, then by series name.
func TestUpcomingWindow(t *testing.T) {
	e := newEnv(t, 0)
	est := time.FixedZone("EST", -5*3600)
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, est)

	e.addAiring("Alpha", "10", map[tv.RefKind]string{tv.RefKindIMDB: "tt123", tv.RefKindTheTVDB: "456"}, "",
		"2026-12-13",                      // 1x1: four days ago
		"2026-12-14",                      // 1x2: three days ago, the first day in
		"2026-12-17 2026-12-18T01:30:00Z", // 1x3: 20:30 tonight here
		"2026-12-31",                      // 1x4: the last day in
		"2026-12-31 2027-01-01T06:00:00Z", // 1x5: still the 31st at the network, but 01:00 on the 1st here
		"",                                // 1x6: no air date
		"2026-12-13 2026-12-14T05:00:00Z", // 1x7: the 13th at the network, midnight on the 14th here
	)
	e.addAiring("Zebra", "20", nil, "tt999", "2026-12-17 2026-12-18T01:30:00Z")
	ctx := context.Background()

	up, err := e.m.Upcoming(ctx, now)
	if err != nil {
		t.Fatal(err)
	}
	got := strings.Join(up.codes(), ", ")
	want := "Alpha 1x2, Alpha 1x7*, Alpha 1x3*, Zebra 1x1*, Alpha 1x4"
	if got != want {
		t.Errorf("episodes %q, want %q", got, want)
	}
	if up.Next != nil {
		t.Errorf("next = %+v, want none while something is still to air", up.Next)
	}
	if got := up.Episodes[2].Air; got.Hour() != 20 || got.Minute() != 30 || got.Location() != est {
		t.Errorf("1x3 airs at %v, want 20:30 in the zone asked about", got)
	}
	if got := len(up.States()); got != 5 {
		t.Errorf("%d states, want one per episode", got)
	}
	// Alpha has no ids of its own to speak of, so the providers' references stand in. Zebra's
	// IMDb id came with the series.
	byName := map[string]UpcomingSeries{}
	for _, ep := range up.Episodes {
		byName[ep.Series] = up.Series[ep.Episode.SeriesID]
	}
	if got := byName["Alpha"].External; got != (ExternalIDs{IMDb: "tt123", TheTVDB: "456"}) {
		t.Errorf("Alpha's ids = %+v, want its references'", got)
	}
	if got := byName["Zebra"].External; got != (ExternalIDs{IMDb: "tt999"}) {
		t.Errorf("Zebra's ids = %+v, want just its IMDb id", got)
	}

	// A day later, the earliest of those has left the window and the 1st has entered it.
	up, err = e.m.Upcoming(ctx, now.AddDate(0, 0, 1))
	if err != nil {
		t.Fatal(err)
	}
	if got, want := strings.Join(up.codes(), ", "), "Alpha 1x3*, Zebra 1x1*, Alpha 1x4, Alpha 1x5*"; got != want {
		t.Errorf("a day later: %q, want %q", got, want)
	}
}

// With nothing left to air in the window, the first episode after it is named.
func TestUpcomingNext(t *testing.T) {
	e := newEnv(t, 0)
	est := time.FixedZone("EST", -5*3600)
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, est)
	e.addAiring("Alpha", "10", nil, "", "2026-12-16", "2027-02-01", "2026-12-31 2027-01-01T06:00:00Z")
	e.addAiring("Zebra", "20", nil, "", "2027-01-20")

	up, err := e.m.Upcoming(context.Background(), now)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(up.codes(), ", "); got != "Alpha 1x1" {
		t.Errorf("episodes %q, want the one aired yesterday", got)
	}
	// 1x3 is the 31st on its air date and the 1st here, which is the first day outside.
	if n := up.Next; n == nil || n.Series != "Alpha" || n.Code != "1x3" || !n.TimeKnown || n.Air.Day() != 1 {
		t.Errorf("next = %+v, want Alpha 1x3 on January 1", n)
	}
}

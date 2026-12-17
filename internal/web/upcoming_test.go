package web

import (
	"bufio"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/a-h/templ"

	"go.urandom.ca/stagehand/internal/app"
	"go.urandom.ca/stagehand/internal/manager"
	"go.urandom.ca/stagehand/internal/tv"
)

// Recently aired comes first, newest first, then a group for each day that has episodes, named
// for how far off it is. Weeks run Monday to Sunday, so a weekday name is only used for what's
// left of this one.
func TestUpcomingGroups(t *testing.T) {
	est := time.FixedZone("EST", -5*3600)
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, est) // a Thursday
	ep := func(series string, id int64, season int, day string, hour int, exact bool) manager.UpcomingEpisode {
		d, err := time.ParseInLocation(time.DateOnly, day, est)
		if err != nil {
			t.Fatal(err)
		}
		e := &tv.Episode{ID: id, SeriesID: id, Season: season, Episode: int(id), Airdate: day}
		return manager.UpcomingEpisode{
			EpisodeFacts: manager.EpisodeFacts{Episode: e, Series: series},
			Air:          d.Add(time.Duration(hour) * time.Hour), TimeKnown: exact,
		}
	}
	up := &manager.Upcoming{
		SharedFacts: manager.SharedFacts{Now: now},
		Episodes: []manager.UpcomingEpisode{ // as the manager orders them: by air time
			ep("Old", 1, 1, "2026-12-14", 21, true),
			ep("Newer", 2, 1, "2026-12-16", 20, false),
			ep("Tonight", 3, 1, "2026-12-17", 20, true),
			ep("Tomorrow", 4, 1, "2026-12-18", 9, true),
			ep("Weekend", 5, 0, "2026-12-20", 0, false),
			ep("Next Week", 6, 1, "2026-12-21", 20, true),
			ep("Late", 7, 1, "2026-12-31", 20, true),
		},
		Series: map[int64]manager.UpcomingSeries{5: {Poster: "abc"}},
	}
	uv := buildUpcoming(up, now)

	var got []string
	for _, g := range uv.Groups {
		var cards []string
		for _, c := range g.Cards {
			cards = append(cards, c.Series+"("+c.When+")")
		}
		got = append(got, g.Label+": "+strings.Join(cards, " "))
	}
	want := []string{
		"Recently aired: Newer(Wed Dec 16) Old(Mon Dec 14, 21:00)",
		"Today: Tonight(20:00)",
		"Tomorrow: Tomorrow(09:00)",
		"Sunday: Weekend()",
		"Mon Dec 21: Next Week(20:00)",
		"Thu Dec 31: Late(20:00)",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("groups:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if uv.NothingAhead {
		t.Error("says nothing is ahead, with episodes today and after")
	}
	if c := uv.Groups[3].Cards[0]; !c.Muted || !c.Poster.Shown || c.Banner.Shown {
		t.Errorf("the special = %+v, want it muted, with a poster and no banner", c)
	}

	// Only what's already aired: the page says nothing is ahead, and names what's next.
	up.Episodes = up.Episodes[:2]
	up.Next = &manager.NextAiring{SeriesID: 9, Series: "Far", Code: "2x3", Air: time.Date(2027, 1, 8, 20, 0, 0, 0, est)}
	uv = buildUpcoming(up, now)
	if !uv.NothingAhead || uv.Next == nil || uv.Next.When != "Fri Jan 8, 2027" || len(uv.Groups) != 1 {
		t.Errorf("view = %+v, want just the recent group, nothing ahead, and the next one named with its year", uv)
	}
	var html strings.Builder
	if err := upcomingList(uv).Render(withBase(context.Background(), ""), &html); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Recently aired", "Nothing airs in the next two weeks.", "Next up:", `href="/series/9"`, "Fri Jan 8, 2027"} {
		if !strings.Contains(html.String(), want) {
			t.Errorf("the page doesn't say %q", want)
		}
	}
}

// Tests can't wait for midnight, so the stream tells the time by its web UI's clock. A page with
// a daily region is sent that region again when the date changes, and nothing else prompts it.
func TestStreamMidnight(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m := manager.New(ctx, &app.App{}, manager.Options{})
	w := New(m, "")
	// The clock is the real one shifted to 400ms before a midnight, which is long enough for
	// the stream to connect.
	shift := time.Until(time.Date(2026, 12, 18, 0, 0, 0, 0, time.Local).Add(-400 * time.Millisecond))
	w.clock = func() time.Time { return time.Now().Add(shift) }

	pageRegions["/midnight-test"] = []region{{id: "daily", daily: true,
		render: func(ctx context.Context, v *view) (templ.Component, error) {
			return templ.Raw(v.Now().Format("2006-01-02")), nil
		}}}
	defer delete(pageRegions, "/midnight-test")

	mux := http.NewServeMux()
	w.Routes(mux)
	srv := httptest.NewServer(mux)
	defer srv.Close()
	defer w.Shutdown()

	req, err := http.NewRequestWithContext(ctx, "GET", srv.URL+"/events?page=/midnight-test", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	sent := make(chan string, 16)
	go func() {
		sc := bufio.NewScanner(resp.Body)
		for sc.Scan() {
			if line, ok := strings.CutPrefix(sc.Text(), "data: "); ok && strings.Contains(line, "2026-12-") {
				sent <- line
			}
		}
	}()
	// One push when the stream connects, and one at midnight, rendered for the day it then is.
	var days []string
	deadline := time.After(10 * time.Second)
	for len(days) < 2 {
		select {
		case line := <-sent:
			days = append(days, line[strings.Index(line, "2026-12-"):][:10])
		case <-deadline:
			t.Fatalf("got %d pushes (%v), want one at connecting and one at midnight", len(days), days)
		}
	}
	if days[0] != "2026-12-17" || days[1] != "2026-12-18" {
		t.Errorf("pushes were for %v, want the day it was and then the day it became", days)
	}
}

// The wait for midnight is a calendar day's, which is 23 or 25 hours when the clocks change.
func TestUntilMidnight(t *testing.T) {
	loc, err := time.LoadLocation("America/Toronto")
	if err != nil {
		t.Skip("no time zone database:", err)
	}
	for _, c := range []struct {
		at   time.Time
		want time.Duration
	}{
		{time.Date(2026, 12, 17, 23, 0, 0, 0, loc), time.Hour},
		{time.Date(2026, 3, 8, 0, 30, 0, 0, loc), 22*time.Hour + 30*time.Minute},  // spring forward
		{time.Date(2026, 11, 1, 0, 30, 0, 0, loc), 24*time.Hour + 30*time.Minute}, // fall back
	} {
		if got := untilMidnight(c.at); got != c.want {
			t.Errorf("from %v: %v, want %v", c.at, got, c.want)
		}
	}
}

// The icons link to the catalogues a series has an id in, each named for where it goes, and a
// series with neither gets no links.
func TestExternalLinks(t *testing.T) {
	render := func(ids manager.ExternalIDs) string {
		var b strings.Builder
		if err := externalLinks("Severance", ids).Render(context.Background(), &b); err != nil {
			t.Fatal(err)
		}
		return b.String()
	}
	both := render(manager.ExternalIDs{IMDb: "tt11280740", TheTVDB: "371980"})
	for _, want := range []string{
		`href="https://www.imdb.com/title/tt11280740/"`, `aria-label="Severance on IMDb"`,
		`href="https://thetvdb.com/dereferrer/series/371980"`, `aria-label="Severance on TheTVDB"`,
		`target="_blank"`, `rel="noopener noreferrer"`,
	} {
		if !strings.Contains(both, want) {
			t.Errorf("links lack %s:\n%s", want, both)
		}
	}
	if only := render(manager.ExternalIDs{IMDb: "tt1"}); strings.Contains(only, "TheTVDB") || !strings.Contains(only, "IMDb") {
		t.Errorf("a series with only an IMDb id got %s", only)
	}
	if none := render(manager.ExternalIDs{}); strings.TrimSpace(none) != "" {
		t.Errorf("a series with no ids got %s", none)
	}
}

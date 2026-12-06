package tv

import (
	"testing"
	"time"
)

func TestEpisodeAirTiming(t *testing.T) {
	// A fixed zone rather than time.Local, so the test means the same thing on every machine.
	loc := time.FixedZone("test", -5*3600)
	at := func(s string) time.Time {
		v, err := time.ParseInLocation("2006-01-02 15:04", s, loc)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	exact := at("2026-03-01 21:00")
	sched := Schedule{Airtime: "20:00", Runtime: 60 * time.Minute}
	window := 14 * 24 * time.Hour

	tests := []struct {
		name     string
		ep       Episode
		sched    Schedule
		now      time.Time
		aired    bool
		obsolete bool
		eligible bool
	}{
		{"before the air time", Episode{Season: 1, Airdate: "2026-03-01"}, sched, at("2026-03-01 19:59"), false, false, false},
		// Airing starts at 20:00 but isn't finished until the runtime has passed.
		{"during the broadcast", Episode{Season: 1, Airdate: "2026-03-01"}, sched, at("2026-03-01 20:59"), false, false, false},
		{"once the runtime has passed", Episode{Season: 1, Airdate: "2026-03-01"}, sched, at("2026-03-01 21:00"), true, false, true},
		// No air time means midnight, and no runtime means aired as soon as it starts.
		{"date only", Episode{Season: 1, Airdate: "2026-03-01"}, Schedule{}, at("2026-03-01 00:00"), true, false, true},
		// An exact time from the provider overrides the date and series air time.
		{"exact time wins", Episode{Season: 1, Airdate: "2026-03-01", AirsAt: &exact}, sched, at("2026-03-01 21:30"), false, false, false},
		{"no air date", Episode{Season: 1}, sched, at("2030-01-01 00:00"), false, false, false},
		{"obsolete at the window", Episode{Season: 1, Airdate: "2026-03-01"}, sched, at("2026-03-15 20:00"), true, true, false},
		{"just inside the window", Episode{Season: 1, Airdate: "2026-03-01"}, sched, at("2026-03-15 19:59"), true, false, true},
		{"specials are never eligible", Episode{Season: 0, Airdate: "2026-03-01"}, sched, at("2026-03-02 00:00"), true, false, false},
		{"only undecided episodes are eligible", Episode{Season: 1, Airdate: "2026-03-01", Status: StatusIgnore}, sched, at("2026-03-02 00:00"), true, false, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.ep.Aired(tt.now, tt.sched); got != tt.aired {
				t.Errorf("Aired = %v, want %v", got, tt.aired)
			}
			if got := tt.ep.Obsolete(tt.now, tt.sched, window); got != tt.obsolete {
				t.Errorf("Obsolete = %v, want %v", got, tt.obsolete)
			}
			if got := tt.ep.Eligible(tt.now, tt.sched, window); got != tt.eligible {
				t.Errorf("Eligible = %v, want %v", got, tt.eligible)
			}
		})
	}
}

// The UI's episode codes don't follow the naming templates, so they're pinned here.
func TestDisplayCode(t *testing.T) {
	ep := func(season, episode int, airdate string) *Episode {
		return &Episode{Season: season, Episode: episode, Airdate: airdate}
	}
	cases := []struct {
		id   Identifier
		eps  []*Episode
		want string
	}{
		{IdentifierEpcode, []*Episode{ep(1, 5, "2026-01-02")}, "s01e05"},
		{IdentifierEpcode, []*Episode{ep(1, 1, ""), ep(1, 2, "")}, "s01e01-e02"},
		{IdentifierEpcode, []*Episode{ep(1, 12, ""), ep(2, 1, "")}, "s01e12-s02e01"},
		{IdentifierDate, []*Episode{ep(2026, 41, "2026-12-03")}, "2026-12-03"},
		{IdentifierDate, []*Episode{ep(2026, 41, "")}, "s2026e41"},
		{IdentifierEpcode, nil, ""},
	}
	for _, c := range cases {
		if got := DisplayCode(c.id, c.eps...); got != c.want {
			t.Errorf("DisplayCode(%s, %d episodes) = %q, want %q", c.id, len(c.eps), got, c.want)
		}
	}
}

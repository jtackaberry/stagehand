package tv

import (
	"fmt"
	"strings"
	"testing"
)

func TestEpisodeSpec(t *testing.T) {
	ep := func(id int64, season, episode int, airdate string) *Episode {
		return &Episode{ID: id, Season: season, Episode: episode, Airdate: airdate}
	}
	orphan := &Episode{ID: 9, Season: 1, Episode: 3, Airdate: "2026-01-15", Orphaned: true}
	episodes := []*Episode{
		ep(1, 0, 1, "2025-12-25"),
		ep(2, 1, 1, "2026-01-01"),
		ep(3, 1, 2, "2026-01-08"),
		ep(4, 1, 3, "2026-01-15"),
		orphan,
		ep(5, 1, 10, "2026-03-01"),
		ep(6, 2, 1, "2026-09-05"),
		ep(7, 2, 2, ""),
	}

	tests := []struct {
		args []string
		want string // selected ids, or an error substring prefixed with "!"
	}{
		{[]string{"s01e02"}, "[3]"},
		{[]string{"S1E2"}, "[3]"},
		{[]string{"1x02"}, "[3]"},
		{[]string{"1x2"}, "[3]"},
		{[]string{"s00e01"}, "[1]"},
		// The live episode only, not the orphan sharing its code.
		{[]string{"s01e03"}, "[4]"},
		{[]string{"#9"}, "[9]"},
		{[]string{"s02"}, "[6 7]"},
		{[]string{"2026-09-05"}, "[6]"},
		{[]string{"2026.09.05"}, "[6]"},
		// Ranges are inclusive, cover whatever exists between the ends, and cross seasons.
		{[]string{"s01e02-s01e10"}, "[3 4 5]"},
		{[]string{"s01e02-10"}, "[3 4 5]"},
		{[]string{"s01e02-e10"}, "[3 4 5]"},
		{[]string{"1x02-1x03"}, "[3 4]"},
		{[]string{"s01e10-s02e02"}, "[5 6 7]"},
		{[]string{"2026-01-01..2026-01-15"}, "[2 3 4]"},
		{[]string{"2026.01.01..2026.01.08"}, "[2 3]"},
		// Lists and repeats come back once each, in episode order.
		{[]string{"s02e01,s01e01", "s01e01"}, "[2 6]"},
		{[]string{"s01e01 , s01e02"}, "[2 3]"},

		{[]string{"s01e50"}, "!no episode matches s01e50"},
		{[]string{"s01e01,s01e50"}, "!no episode matches s01e50"},
		{[]string{"s03"}, "!no episode matches s03"},
		{[]string{"s01e05-s01e02"}, "!ends before it starts"},
		{[]string{"2026-01-15..2026-01-01"}, "!ends before it starts"},
		{[]string{"2026-02-30"}, "!not a real date"},
		{[]string{"2026-09.05"}, "!not a date"},
		{[]string{"e05"}, "!is not an episode code"},
		{[]string{"s01e01-x"}, "!is not an episode code"},
		{[]string{""}, "!no episodes given"},
	}
	for _, tt := range tests {
		t.Run(strings.Join(tt.args, " "), func(t *testing.T) {
			spec, err := ParseEpisodeSpec(tt.args...)
			var got []*Episode
			if err == nil {
				got, err = spec.Resolve(episodes)
			}
			if wantErr, ok := strings.CutPrefix(tt.want, "!"); ok {
				if err == nil || !strings.Contains(err.Error(), wantErr) {
					t.Errorf("err = %v, want one containing %q", err, wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			var ids []int64
			for _, e := range got {
				ids = append(ids, e.ID)
			}
			if fmt.Sprint(ids) != tt.want {
				t.Errorf("selected %v, want %s", ids, tt.want)
			}
		})
	}
}

package web

import (
	"testing"
	"time"

	"go.urandom.ca/stagehand/internal/manager"
	"go.urandom.ca/stagehand/internal/store"
)

func TestRelTime(t *testing.T) {
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.Local)
	cases := []struct {
		d    time.Duration
		want string
	}{
		{0, "just now"},
		{-30 * time.Second, "just now"},
		{-3 * time.Minute, "3 min ago"},
		{-59 * time.Minute, "59 min ago"},
		{-time.Hour, "1 hour ago"},
		{-5 * time.Hour, "5 hours ago"},
		{-25 * time.Hour, "1 day ago"},
		{2 * 24 * time.Hour, "in 2 days"},
		{90 * time.Minute, "in 1 hour"},
		{10 * time.Minute, "in 10 min"},
		{-40 * 24 * time.Hour, "on Oct 27, 2026"},
		{40 * 24 * time.Hour, "on Jan 15, 2027"},
	}
	for _, c := range cases {
		if got := relTime(now, now.Add(c.d)); got != c.want {
			t.Errorf("relTime(%v) = %q, want %q", c.d, got, c.want)
		}
	}
}

func TestFormatSize(t *testing.T) {
	cases := []struct {
		n    int64
		want string
	}{
		{0, "0 KB"},
		{512 << 10, "512 KB"},
		{1000 << 10, "1 MB"},
		{(549 << 20) + 600<<10, "550 MB"},
		{999 << 20, "999 MB"},
		{1000 << 20, "1.0 GB"},
		{1 << 30, "1.0 GB"},
		{3*(1<<30) + 400<<20, "3.4 GB"},
	}
	for _, c := range cases {
		if got := formatSize(c.n); got != c.want {
			t.Errorf("formatSize(%d) = %q, want %q", c.n, got, c.want)
		}
	}
}

func TestFormatETA(t *testing.T) {
	const mb = 1 << 20
	cases := []struct {
		p    *manager.DownloadProgress
		want string
	}{
		{nil, "–"},
		{&manager.DownloadProgress{Position: 5 * mb, Rate: mb}, "–"},                              // size unknown
		{&manager.DownloadProgress{Position: 5 * mb, Total: 100 * mb}, "–"},                       // no rate yet
		{&manager.DownloadProgress{Position: 100 * mb, Total: 100 * mb, Rate: mb}, "–"},           // nothing left
		{&manager.DownloadProgress{Position: 55 * mb, Total: 100 * mb, Rate: mb}, "45s"},          //
		{&manager.DownloadProgress{Position: 261 * mb, Total: 2560 * mb, Rate: 3 * mb}, "12m46s"}, //
		{&manager.DownloadProgress{Position: 0, Total: 2560 * mb, Rate: mb / 2}, "1h25m"},         //
	}
	for _, c := range cases {
		if got := formatETA(c.p); got != c.want {
			t.Errorf("formatETA(%+v) = %q, want %q", c.p, got, c.want)
		}
	}
}

// No usable version says what's there: possible matches alone, or alongside unusable versions.
func TestVersionsPhrase(t *testing.T) {
	cases := []struct {
		c    store.CandidateSummary
		want string
	}{
		// The Dark Matter card: possible matches beside disqualified samples.
		{store.CandidateSummary{Total: 4, Possible: 2, Disqualified: 2}, "No exact match, 2 possible"},
		{store.CandidateSummary{Total: 1, Possible: 1}, "No exact match, 1 possible"},
		{store.CandidateSummary{Total: 3, Exhausted: 2, Rejected: 1}, "2 failed, 1 rejected"},
		{store.CandidateSummary{Total: 1}, "1 version, none usable"},
	}
	for _, c := range cases {
		if got := versionsPhrase(manager.EpisodeState{Candidates: c.c}); got != c.want {
			t.Errorf("versionsPhrase(%+v) = %q, want %q", c.c, got, c.want)
		}
	}
}

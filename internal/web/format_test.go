package web

import (
	"testing"
	"time"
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
		{0, "0.0 MB"},
		{512 << 10, "0.5 MB"},
		{700 << 20, "700.0 MB"},
		{999 << 20, "999.0 MB"},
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

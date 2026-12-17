package web

import (
	"fmt"
	"time"

	"go.urandom.ca/stagehand/internal/manager"
)

// Every page formats times, sizes and rates through these, so they read the same everywhere.
// Times are in the server's time zone, since the server renders them.

// relTime says how far t is from now in words: "just now", "3 min ago", "in 2 days". Beyond a
// month either way it gives the date instead, since "in 47 days" is harder to place than a
// date.
func relTime(now, t time.Time) string {
	d := t.Sub(now)
	future := d > 0
	if !future {
		d = -d
	}
	var n int
	var unit string
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		n, unit = int(d/time.Minute), "min"
	case d < 24*time.Hour:
		n, unit = int(d/time.Hour), "hour"
	case d < 31*24*time.Hour:
		n, unit = int(d/(24*time.Hour)), "day"
	default:
		return "on " + t.Local().Format(dateLayout)
	}
	s := fmt.Sprintf("%d %s", n, unit)
	if n != 1 && unit != "min" {
		s += "s"
	}
	if future {
		return "in " + s
	}
	return s + " ago"
}

const (
	dateLayout     = "Jan 2, 2006"
	dateTimeLayout = "Mon Jan 2, 2006 15:04 MST"
)

// absTime is the full date and time, for the tooltip beside a relative time.
func absTime(t time.Time) string { return t.Local().Format(dateTimeLayout) }

// isoTime is t for a <time> element's datetime attribute.
func isoTime(t time.Time) string { return t.Format(time.RFC3339) }

// airDate gives an air date (YYYY-MM-DD) as a date for people, or a dash when it's unknown.
// Air dates are calendar dates, never shown relative to now.
func airDate(date string) string {
	if date == "" {
		return "–"
	}
	t, err := time.Parse(time.DateOnly, date)
	if err != nil {
		return date
	}
	return t.Format(dateLayout)
}

// formatSize gives a size in whole KB below a megabyte, whole MB below a gigabyte, and GB with
// one decimal from there. A decimal on a smaller size is noise that costs room, and those sit
// in cramped places. Each unit switches a little before the next so nothing reads as "1023 KB"
// or "1023 MB".
func formatSize(bytes int64) string {
	const kb, mb, gb = 1 << 10, 1 << 20, 1 << 30
	switch {
	case bytes < 1000*kb:
		return fmt.Sprintf("%.0f KB", float64(bytes)/kb)
	case bytes < 1000*mb:
		return fmt.Sprintf("%.0f MB", float64(bytes)/mb)
	}
	return fmt.Sprintf("%.1f GB", float64(bytes)/gb)
}

// formatRate gives a transfer rate in KB/s below a megabyte a second and MB/s from there.
func formatRate(bytesPerSecond int64) string {
	const kb, mb = 1024, 1024 * 1024
	if bytesPerSecond < mb {
		return fmt.Sprintf("%d KB/s", bytesPerSecond/kb)
	}
	return fmt.Sprintf("%.1f MB/s", float64(bytesPerSecond)/mb)
}

func plural(n int, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return fmt.Sprintf("%d %s", n, many)
}

// formatETA says how long a download has left at its current rate: "45s", "12m14s", "1h05m".
// It's a dash while there's no rate or no known size to measure against.
func formatETA(p *manager.DownloadProgress) string {
	if p == nil || p.Total <= 0 || p.Rate <= 0 || p.Position >= p.Total {
		return "–"
	}
	d := time.Duration((p.Total-p.Position)/p.Rate) * time.Second
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d/time.Second))
	case d < time.Hour:
		return fmt.Sprintf("%dm%02ds", int(d/time.Minute), int(d%time.Minute/time.Second))
	}
	return fmt.Sprintf("%dh%02dm", int(d/time.Hour), int(d%time.Hour/time.Minute))
}

// civilDay is the start of t's calendar day, in t's zone.
func civilDay(t time.Time) time.Time {
	y, m, d := t.Date()
	return time.Date(y, m, d, 0, 0, 0, 0, t.Location())
}

// untilMidnight is how long until the date changes, in t's zone.
func untilMidnight(t time.Time) time.Duration {
	return civilDay(t).AddDate(0, 0, 1).Sub(t)
}

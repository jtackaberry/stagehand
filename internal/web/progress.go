package web

import (
	"context"
	"fmt"

	"github.com/a-h/templ"

	"go.urandom.ca/stagehand/internal/manager"
)

// progressSummary is overall download progress, across the downloads running in this process.
type progressSummary struct {
	// Active is how many downloads are counted. None means there's nothing to show.
	Active int
	// Done and Total are bytes, over the downloads whose size is known.
	Done, Total int64
	// Rate is bytes per second, over every download counted.
	Rate int64
}

// summarize sums the progress of the queue's downloads. Only downloads in this process report
// progress. One whose size isn't known yet still adds to the rate, but not to the fraction,
// since its bytes so far say nothing about how far along it is.
func summarize(q []manager.QueueEntry) progressSummary {
	var s progressSummary
	for _, e := range q {
		if e.State != manager.QueueDownloading || e.Progress == nil {
			continue
		}
		s.Active++
		s.Rate += e.Progress.Rate
		if e.Progress.Total > 0 {
			s.Done += e.Progress.Position
			s.Total += e.Progress.Total
		}
	}
	return s
}

// Percent is how far along the downloads of known size are, from 0 to 100, or -1 when none
// has a known size.
func (s progressSummary) Percent() int {
	if s.Total <= 0 {
		return -1
	}
	return int(min(100, s.Done*100/s.Total))
}

func renderGlobalProgress(ctx context.Context, v *view) (templ.Component, error) {
	q, err := v.Queue(ctx)
	if err != nil {
		return nil, err
	}
	return globalProgress(summarize(q)), nil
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

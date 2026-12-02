package manager

import (
	"slices"
	"time"

	"go.urandom.ca/stagehand/internal/store"
)

const (
	// syncEvery is how old a provider's last successful sync can get before another is due.
	syncEvery = 24 * time.Hour
	// syncRetry is how long after an attempt that failed the next is made. It keeps a provider
	// that's down from being asked every minute, and still tries six times a day.
	syncRetry = 4 * time.Hour
)

// nextCheck is when the episode check after the one at after is due: the first listed hour
// later than after's hour that day, or else the first listed hour the next day, at the given
// minute, in after's time zone. It's zero when there are no hours, which means no scheduled
// checks at all.
//
// Advancing from the check's slot rather than from when it finished means a check that runs
// past the top of the next listed hour still leaves that hour's check due, and it runs right
// after. A repeated hour, when the clocks go back, fires once.
func nextCheck(after time.Time, hours []int, minute int) time.Time {
	if len(hours) == 0 {
		return time.Time{}
	}
	sorted := slices.Sorted(slices.Values(hours))
	y, mo, d := after.Date()
	loc := after.Location()
	day, hour := d+1, sorted[0]
	for _, h := range sorted {
		if h > after.Hour() {
			day, hour = d, h
			break
		}
	}
	next := time.Date(y, mo, day, hour, minute, 0, 0, loc)
	// A slot in an hour daylight saving skips resolves to the hour before. Left there, the
	// check after it would be that same slot again, over and over, since it's still before the
	// listed hour. An hour on lands it in the hour the clocks jumped to.
	if next.Hour() != hour {
		next = next.Add(time.Hour)
	}
	return next
}

// syncDue reports whether a provider is due a metadata sync: it has never completed one, or
// its last was more than a day ago, and it hasn't been tried in the last few hours.
func syncDue(now time.Time, state store.ProviderState) bool {
	if !state.LastSuccess.IsZero() && now.Sub(state.LastSuccess) < syncEvery {
		return false
	}
	return state.LastAttempt.IsZero() || now.Sub(state.LastAttempt) >= syncRetry ||
		// An attempt that succeeded is no reason to wait to retry: the success is what's old.
		!state.LastAttempt.After(state.LastSuccess)
}

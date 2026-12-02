package manager

import (
	"testing"
	"time"

	"go.urandom.ca/stagehand/internal/store"
)

func TestNextCheck(t *testing.T) {
	toronto, err := time.LoadLocation("America/Toronto")
	if err != nil {
		t.Skip("no time zone database:", err)
	}
	at := func(s string) time.Time {
		t.Helper()
		v, err := time.ParseInLocation("2006-01-02 15:04", s, toronto)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	hours := []int{21, 4, 11, 16} // unsorted on purpose
	for _, tc := range []struct {
		name  string
		after string
		hours []int
		want  string
	}{
		{"later today", "2026-06-01 09:30", hours, "2026-06-01 11:17"},
		{"not the current hour", "2026-06-01 11:05", hours, "2026-06-01 16:17"},
		{"from the slot that fired, even late in its hour", "2026-06-01 11:59", hours, "2026-06-01 16:17"},
		{"rolls to tomorrow", "2026-06-01 21:17", hours, "2026-06-02 04:17"},
		{"end of month", "2026-06-30 23:00", hours, "2026-07-01 04:17"},
		{"one hour a day", "2026-06-01 04:17", []int{4}, "2026-06-02 04:17"},
		{"midnight", "2026-06-01 22:00", []int{0}, "2026-06-02 00:17"},
		// 2026-03-08 02:00 doesn't exist in Toronto: the clocks go from 02:00 to 03:00.
		{"into a skipped hour", "2026-03-08 01:10", []int{2}, "2026-03-08 03:17"},
		// And from that slot, the next is a day on, not the same slot again.
		{"from a skipped hour", "2026-03-08 03:17", []int{2}, "2026-03-09 02:17"},
	} {
		got := nextCheck(at(tc.after), tc.hours, 17)
		if want := at(tc.want); !got.Equal(want) {
			t.Errorf("%s: after %s, got %s, want %s", tc.name, tc.after, got.Format("2006-01-02 15:04 MST"), tc.want)
		}
	}
	if got := nextCheck(at("2026-06-01 09:30"), nil, 17); !got.IsZero() {
		t.Errorf("no hours: %s, want no check", got)
	}
}

func TestSyncDue(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	ago := func(d time.Duration) time.Time { return now.Add(-d) }
	for _, tc := range []struct {
		name  string
		state store.ProviderState
		want  bool
	}{
		{"never synced", store.ProviderState{}, true},
		{"synced recently", store.ProviderState{LastAttempt: ago(2 * time.Hour), LastSuccess: ago(2 * time.Hour)}, false},
		{"synced a day ago", store.ProviderState{LastAttempt: ago(25 * time.Hour), LastSuccess: ago(25 * time.Hour)}, true},
		{"failing, tried just now", store.ProviderState{LastAttempt: ago(time.Hour), LastSuccess: ago(30 * time.Hour)}, false},
		{"failing, tried a while ago", store.ProviderState{LastAttempt: ago(5 * time.Hour), LastSuccess: ago(30 * time.Hour)}, true},
		{"never succeeded, tried just now", store.ProviderState{LastAttempt: ago(time.Hour)}, false},
	} {
		if got := syncDue(now, tc.state); got != tc.want {
			t.Errorf("%s: due = %t, want %t", tc.name, got, tc.want)
		}
	}
}

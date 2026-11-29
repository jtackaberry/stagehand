package tv

import (
	"encoding/json"
	"testing"
)

// The numeric values are what the database column holds and they match what the previous system
// wrote, so a change here silently misreads every stored row.
func TestSeriesStatusValuesAreFixed(t *testing.T) {
	for status, want := range map[SeriesStatus]int{
		SeriesStatusUnknown: 0, SeriesStatusRunning: 1, SeriesStatusEnded: 2, SeriesStatusSuspended: 3,
	} {
		if int(status) != want {
			t.Errorf("%v = %d, want %d", status, int(status), want)
		}
	}
}

// JSON carries the name, and has to round-trip: a representation that only writes is one that
// quietly stops matching what reads it.
func TestSeriesStatusJSONRoundTrip(t *testing.T) {
	for _, status := range []SeriesStatus{
		SeriesStatusUnknown, SeriesStatusRunning, SeriesStatusEnded, SeriesStatusSuspended,
	} {
		encoded, err := json.Marshal(status)
		if err != nil {
			t.Fatal(err)
		}
		if string(encoded) != `"`+status.String()+`"` {
			t.Errorf("marshalled %v as %s, want the name", status, encoded)
		}
		var back SeriesStatus
		if err := json.Unmarshal(encoded, &back); err != nil {
			t.Fatalf("unmarshalling %s: %v", encoded, err)
		}
		if back != status {
			t.Errorf("%s came back as %v, want %v", encoded, back, status)
		}
	}
	var bogus SeriesStatus
	if err := json.Unmarshal([]byte(`"retired"`), &bogus); err == nil {
		t.Error("an unknown name was accepted")
	}
}

// Episode statuses are stored as integers fixed to what the previous system wrote, and their
// names are the CLI and JSON vocabulary, so both directions must hold for every value.
func TestStatusValuesAndNames(t *testing.T) {
	for status, want := range map[Status]struct {
		value int
		name  string
	}{
		StatusNone: {0, "none"}, StatusNeed: {1, "need"}, StatusHave: {2, "have"},
		StatusNeedForced: {3, "forced"}, StatusIgnore: {4, "ignore"},
	} {
		if int(status) != want.value || status.String() != want.name {
			t.Errorf("%v = %d, want %d named %q", status, int(status), want.value, want.name)
		}
		encoded, err := json.Marshal(status)
		if err != nil {
			t.Fatal(err)
		}
		var back Status
		if err := json.Unmarshal(encoded, &back); err != nil || back != status {
			t.Errorf("%v round-tripped through %s as %v, %v", status, encoded, back, err)
		}
	}
	if _, err := ParseStatus("wanted"); err == nil {
		t.Error("an unknown status name was accepted")
	}
}

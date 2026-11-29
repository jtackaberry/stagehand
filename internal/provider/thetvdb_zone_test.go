package provider

import (
	"testing"
	"time"
	_ "time/tzdata" // so the zone table is checked the same way on every platform
)

func TestTheTVDBZone(t *testing.T) {
	for _, tt := range []struct {
		name   string
		record tvdbSeriesExtended
		want   string
	}{
		{"network country", tvdbSeriesExtended{OriginalNetwork: &tvdbCompany{Name: "HBO", Country: "usa"}}, "America/New_York"},
		{"network beats series country", tvdbSeriesExtended{OriginalCountry: "usa",
			OriginalNetwork: &tvdbCompany{Name: "BBC One", Country: "gbr"}}, "Europe/London"},
		{"series country when no network", tvdbSeriesExtended{OriginalCountry: "AUS"}, "Australia/Sydney"},
		{"country as a last resort", tvdbSeriesExtended{Country: "jpn"}, "Asia/Tokyo"},
		// Amazon releases on GMT dates, unlike every other streaming service.
		{"network override", tvdbSeriesExtended{OriginalNetwork: &tvdbCompany{Name: "Prime Video", Country: "usa"}}, "UTC"},
		{"unknown", tvdbSeriesExtended{OriginalCountry: "xyz"}, theTVDBDefaultZone},
	} {
		if got := theTVDBZone(&tt.record).String(); got != tt.want {
			t.Errorf("%s: zone %s, want %s", tt.name, got, tt.want)
		}
	}
}

// A misspelled zone would fail to load and silently fall back to the default, so every entry
// is checked here instead.
func TestTheTVDBZoneTablesLoad(t *testing.T) {
	for _, table := range []map[string]string{theTVDBCountryZones, theTVDBNetworkZones} {
		for key, zone := range table {
			if _, err := time.LoadLocation(zone); err != nil {
				t.Errorf("%s: %v", key, err)
			}
		}
	}
}

func TestTheTVDBAirsAt(t *testing.T) {
	ny, _ := time.LoadLocation("America/New_York")
	// 2026-03-08 is the day US clocks go forward at 02:00. A 21:00 broadcast is still 21:00
	// local, which is UTC-4 by then.
	if got := theTVDBAirsAt("2026-03-08", "21:00", ny); got == nil || !got.Equal(time.Date(2026, 3, 9, 1, 0, 0, 0, time.UTC)) {
		t.Errorf("DST day = %v, want 01:00 UTC the next day", got)
	}
	if theTVDBAirsAt("", "21:00", ny) != nil || theTVDBAirsAt("2026-03-08", "", ny) != nil {
		t.Error("a missing date or time produced an air time")
	}
}

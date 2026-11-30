package provider

import (
	"context"
	"fmt"
	"net/http"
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

// A series in another language is fetched translated, and anything without a translation
// keeps its original name rather than coming back nameless.
func TestTheTVDBTranslates(t *testing.T) {
	fake := newFakeTVDB(t)
	var paths []string
	fake.paths["/series/1/extended"] = func(w http.ResponseWriter, r *http.Request) {
		writeData(w, map[string]any{"id": 1, "name": "ワンピース", "originalLanguage": "jpn",
			"nameTranslations": []string{"eng", "fra"}})
	}
	fake.paths["/series/1/translations/eng"] = func(w http.ResponseWriter, r *http.Request) {
		writeData(w, map[string]any{"name": "One Piece"})
	}
	fake.paths["/series/1/episodes/default/eng"] = func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		writeData(w, map[string]any{"episodes": []any{
			map[string]any{"id": 11, "seasonNumber": 1, "number": 1, "name": "I'm Luffy!"},
			map[string]any{"id": 12, "seasonNumber": 1, "number": 2, "name": nil},
		}})
	}
	fake.paths["/series/1/episodes/default"] = func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		writeData(w, map[string]any{"episodes": []any{
			map[string]any{"id": 11, "seasonNumber": 1, "number": 1, "name": "俺はルフィ！"},
			map[string]any{"id": 12, "seasonNumber": 1, "number": 2, "name": "大剣豪現る！"},
		}})
	}

	client := fake.provider()
	client.language = theTVDBLanguage("en")
	series, err := client.Series(context.Background(), "1", "")
	if err != nil {
		t.Fatal(err)
	}
	if series.Name != "One Piece" || series.Episodes[0].Name != "I'm Luffy!" || series.Episodes[1].Name != "大剣豪現る！" {
		t.Errorf("got %q with episodes %q and %q", series.Name, series.Episodes[0].Name, series.Episodes[1].Name)
	}
	// A translated episode keeps its original title too, which another provider may be using.
	if series.Episodes[0].OriginalName != "俺はルフィ！" || series.Episodes[1].OriginalName != "" {
		t.Errorf("original names %q and %q", series.Episodes[0].OriginalName, series.Episodes[1].OriginalName)
	}

	// A series already in the configured language costs no extra requests.
	paths = nil
	fake.paths["/series/1/extended"] = func(w http.ResponseWriter, r *http.Request) {
		writeData(w, map[string]any{"id": 1, "name": "Dexter", "originalLanguage": "eng", "nameTranslations": []string{"eng"}})
	}
	if _, err := client.Series(context.Background(), "1", ""); err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(paths) != "[/series/1/episodes/default]" {
		t.Errorf("same-language series fetched %v", paths)
	}
}

func TestTheTVDBLanguage(t *testing.T) {
	for in, want := range map[string]string{"en": "eng", "EN-gb": "eng", "ja": "jpn", "deu": "deu", "xx": "", "": ""} {
		if got := theTVDBLanguage(in); got != want {
			t.Errorf("theTVDBLanguage(%q) = %q, want %q", in, got, want)
		}
	}
}

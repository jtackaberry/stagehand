package provider

import (
	"strings"
	"time"

	"go.urandom.ca/stagehand/internal/log"
)

// TheTVDB publishes air times with no timezone. Its documented rule is that a series' times are
// US Eastern for US series, and for anything else the local time of the country's capital or
// most populous city, with streaming services using their official release time. So the zone
// is recovered from the series' country, which the extended record does carry.
//
// The rule is policy rather than a guarantee, and older or less-edited records may not follow
// it. A provider that publishes exact air times should win where both describe an episode.

// theTVDBDefaultZone is used when no country resolves. TheTVDB's catalogue is predominantly
// American, so Eastern is right more often than the user's own zone would be.
const theTVDBDefaultZone = "America/New_York"

// theTVDBCountryZones maps TheTVDB's lowercase ISO 3166 alpha-3 country codes to the zone of
// the country's capital or most populous city. Countries spanning several zones get a
// deliberate choice of the one their national networks schedule by.
var theTVDBCountryZones = map[string]string{
	"usa": "America/New_York",
	"can": "America/Toronto",
	"mex": "America/Mexico_City",
	"bra": "America/Sao_Paulo",
	"arg": "America/Argentina/Buenos_Aires",
	"chl": "America/Santiago",
	"col": "America/Bogota",
	"gbr": "Europe/London",
	"irl": "Europe/Dublin",
	"fra": "Europe/Paris",
	"deu": "Europe/Berlin",
	"esp": "Europe/Madrid",
	"prt": "Europe/Lisbon",
	"ita": "Europe/Rome",
	"nld": "Europe/Amsterdam",
	"bel": "Europe/Brussels",
	"che": "Europe/Zurich",
	"aut": "Europe/Vienna",
	"dnk": "Europe/Copenhagen",
	"nor": "Europe/Oslo",
	"swe": "Europe/Stockholm",
	"fin": "Europe/Helsinki",
	"isl": "Atlantic/Reykjavik",
	"pol": "Europe/Warsaw",
	"cze": "Europe/Prague",
	"hun": "Europe/Budapest",
	"rou": "Europe/Bucharest",
	"grc": "Europe/Athens",
	"tur": "Europe/Istanbul",
	"ukr": "Europe/Kyiv",
	"rus": "Europe/Moscow",
	"isr": "Asia/Jerusalem",
	"are": "Asia/Dubai",
	"sau": "Asia/Riyadh",
	"egy": "Africa/Cairo",
	"nga": "Africa/Lagos",
	"zaf": "Africa/Johannesburg",
	"ind": "Asia/Kolkata",
	"chn": "Asia/Shanghai",
	"hkg": "Asia/Hong_Kong",
	"twn": "Asia/Taipei",
	"jpn": "Asia/Tokyo",
	"kor": "Asia/Seoul",
	"tha": "Asia/Bangkok",
	"phl": "Asia/Manila",
	"sgp": "Asia/Singapore",
	"mys": "Asia/Kuala_Lumpur",
	"idn": "Asia/Jakarta",
	"aus": "Australia/Sydney",
	"nzl": "Pacific/Auckland",
}

// theTVDBNetworkZones overrides the country for networks whose release times follow their own
// rule. Keys are lowercased network names.
var theTVDBNetworkZones = map[string]string{
	// TheTVDB follows Amazon's own release dates, which are in GMT, unlike every other
	// streaming service it lists.
	"amazon":             "UTC",
	"prime video":        "UTC",
	"amazon prime video": "UTC",
}

// tvdbCompany is a network or studio as the extended record describes it.
type tvdbCompany struct {
	Name    string `json:"name"`
	Country string `json:"country"`
	// TagOptions classify the company. The one read is its Company Type; see distribution.
	TagOptions []tvdbTag `json:"tagOptions"`
}

// theTVDBZone works out which zone a series' air times are in: a network override, then the
// original network's country, then the series' own country fields, then the default.
func theTVDBZone(record *tvdbSeriesExtended) *time.Location {
	var network *tvdbCompany
	if record.OriginalNetwork != nil {
		network = record.OriginalNetwork
		if name, ok := theTVDBNetworkZones[strings.ToLower(strings.TrimSpace(network.Name))]; ok {
			if loc := loadZone(name); loc != nil {
				return loc
			}
		}
	}

	var countries []string
	if network != nil {
		countries = append(countries, network.Country)
	}
	countries = append(countries, record.OriginalCountry, record.Country)
	for _, c := range countries {
		if name, ok := theTVDBCountryZones[strings.ToLower(strings.TrimSpace(c))]; ok {
			if loc := loadZone(name); loc != nil {
				return loc
			}
		}
	}

	log.Debug("no timezone for thetvdb series, assuming US Eastern", "id", record.ID, "name", record.Name,
		"countries", countries)
	if loc := loadZone(theTVDBDefaultZone); loc != nil {
		return loc
	}
	// Only reachable without a timezone database, which the embedded copy rules out.
	return time.UTC
}

func loadZone(name string) *time.Location {
	loc, err := time.LoadLocation(name)
	if err != nil {
		log.Debug("cannot load timezone", "zone", name, "error", err)
		return nil
	}
	return loc
}

// theTVDBAirsAt combines an episode's air date with the series air time in the series' zone.
// Nil when either is missing, leaving the date alone to say when it aired.
func theTVDBAirsAt(airdate, airtime string, loc *time.Location) *time.Time {
	if airdate == "" || airtime == "" {
		return nil
	}
	day, err := time.Parse(time.DateOnly, airdate)
	if err != nil {
		return nil
	}
	clock, err := time.Parse("15:04", airtime)
	if err != nil {
		return nil
	}
	// time.Date in the zone rather than adding hours to midnight, so a broadcast on the day
	// daylight saving changes still lands on the right wall-clock time.
	at := time.Date(day.Year(), day.Month(), day.Day(), clock.Hour(), clock.Minute(), 0, 0, loc)
	return &at
}

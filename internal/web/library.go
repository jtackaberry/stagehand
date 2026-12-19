package web

import (
	"context"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/a-h/templ"

	"go.urandom.ca/stagehand/internal/events"
	"go.urandom.ca/stagehand/internal/log"
	"go.urandom.ca/stagehand/internal/manager"
	"go.urandom.ca/stagehand/internal/tv"
)

// The Library page: every subscribed series in a table. Filtering and sorting happen in the
// browser (library.js) over the rows rendered here, so the server only ever renders them in
// name order, and the page can sort them any way without a request.

func init() {
	// Series events carry a library event with them, so listening for library is enough. A
	// download finishing, an episode's status changing and a refresh all publish one.
	pageRegions["/library"] = []region{
		{id: "library-list", topics: []events.Topic{events.TopicLibrary, events.TopicSeries}, render: renderLibraryRows},
		{id: "library-empty", topics: []events.Topic{events.TopicLibrary, events.TopicSeries}, render: renderLibraryEmpty},
	}
}

// libraryRow is a series as a row of the table.
type libraryRow struct {
	ID   int64
	Name string
	// Status is what the series' status column says: paused outranks what the provider says.
	Status       string
	StatusFamily stateFamily
	// Resolutions are the resolutions the series accepts, best first, as the column shows them.
	Resolutions []string
	// ResolutionRank orders series by the best resolution they accept, then by how many they
	// accept, which is what sorting by resolution means.
	ResolutionRank int
	Have, Wanted   int
	Banner         seriesBanner
}

// seriesStatusLabel is how the table names a series' status. A paused series is paused
// whatever the provider says of it, since that's what decides whether anything happens.
func seriesStatusLabel(s *tv.Series) (string, stateFamily) {
	if s.Paused {
		return "Paused", familyNotFound
	}
	switch s.Status {
	case tv.SeriesStatusRunning:
		return "Airing", familyDone
	case tv.SeriesStatusEnded:
		return "Ended", familyInert
	case tv.SeriesStatusSuspended:
		return "Suspended", familyInert
	}
	return "Unknown", familyInert
}

// resolutionRank orders lists of resolutions by the best they accept, and those that accept the
// same best by how many they accept.
func resolutionRank(rs tv.Resolutions) int {
	best := 0
	for _, r := range rs {
		best = max(best, len(tv.AllResolutions)-slices.Index(tv.AllResolutions, r))
	}
	return best*(len(tv.AllResolutions)+1) + len(rs)
}

// DOMID is the row's element id, which morphing matches rows by.
func (r libraryRow) DOMID() string { return "s-" + strconv.FormatInt(r.ID, 10) }

func libraryRows(entries []manager.LibraryEntry) []libraryRow {
	rows := make([]libraryRow, len(entries))
	for i, e := range entries {
		status, family := seriesStatusLabel(e.Series)
		rows[i] = libraryRow{ID: e.Series.ID, Name: e.Series.Name, Status: status, StatusFamily: family,
			Resolutions: rangeValues(e.Series.Resolutions), ResolutionRank: resolutionRank(e.Series.Resolutions),
			Have: e.Have, Wanted: e.Wanted, Banner: seriesBanner{Shown: e.Banner != "", Hash: e.Banner}}
	}
	return rows
}

func renderLibraryRows(ctx context.Context, v *view) (templ.Component, error) {
	entries, err := v.Library(ctx)
	if err != nil {
		return nil, err
	}
	return libraryRowsList(libraryRows(entries)), nil
}

func renderLibraryEmpty(ctx context.Context, v *view) (templ.Component, error) {
	entries, err := v.Library(ctx)
	if err != nil {
		return nil, err
	}
	return libraryEmpty(len(entries) == 0), nil
}

// Library returns the series list, reading it on first use.
func (v *view) Library(ctx context.Context) ([]manager.LibraryEntry, error) {
	if v.library == nil {
		l, err := v.m.LibraryEntries(ctx)
		if err != nil {
			return nil, err
		}
		if l == nil {
			l = []manager.LibraryEntry{}
		}
		v.library = l
	}
	return v.library, nil
}

func (w *Web) handleLibrary(rw http.ResponseWriter, r *http.Request) {
	v := newView(w.manager, r.URL.Query())
	content := map[string]templ.Component{}
	for _, rg := range pageRegions["/library"] {
		c, err := rg.render(r.Context(), v)
		if err != nil {
			log.Info("couldn't render the library page", "region", rg.id, "error", err)
			c = regionError()
		}
		content[rg.id] = c
	}
	w.render(rw, r, http.StatusOK, libraryPage(page{Title: "Library", Section: sectionLibrary}, content))
}

// sortKeys are the sorts the table offers, as ?sort= names them: the column, a dash and the
// direction. They're listed here for the phone's select, and library.js knows the same ones.
var sortChoices = []struct{ Key, Label string }{
	{"name-asc", "Name (A to Z)"},
	{"name-desc", "Name (Z to A)"},
	{"status-asc", "Status (A to Z)"},
	{"status-desc", "Status (Z to A)"},
	{"resolution-desc", "Resolution (highest first)"},
	{"resolution-asc", "Resolution (lowest first)"},
	{"have-desc", "Have (most first)"},
	{"have-asc", "Have (fewest first)"},
	{"need-desc", "Wanted (most first)"},
	{"need-asc", "Wanted (fewest first)"},
}

func itoa(n int) string { return strconv.Itoa(n) }

// seriesHref is a series' page.
func seriesHref(ctx context.Context, id int64) templ.SafeURL {
	return href(ctx, "/series/"+strconv.FormatInt(id, 10))
}

// episodeHref is an episode's place on its series' page: the page opens at the episode, with
// its season open.
func episodeHref(ctx context.Context, seriesID, episodeID int64) templ.SafeURL {
	return href(ctx, "/series/"+strconv.FormatInt(seriesID, 10)+"?"+episodeParam+"="+strconv.FormatInt(episodeID, 10))
}

// lower is a name as the filter compares it.
func lower(s string) string { return strings.ToLower(s) }

// resolutionTone is a resolution chip's colouring. A resolution it doesn't know gets the plainest.
func resolutionTone(name string) string {
	switch name {
	case string(tv.ResolutionUHD):
		return "bg-res-uhd/15 text-res-uhd"
	case string(tv.ResolutionHD):
		return "bg-res-hd/15 text-res-hd"
	}
	return "bg-res-sd/15 text-res-sd"
}

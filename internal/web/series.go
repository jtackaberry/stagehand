package web

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/a-h/templ"
	"golang.org/x/text/language"
	"golang.org/x/text/language/display"

	"go.urandom.ca/stagehand/internal/events"
	"go.urandom.ca/stagehand/internal/library"
	"go.urandom.ca/stagehand/internal/log"
	"go.urandom.ca/stagehand/internal/manager"
	"go.urandom.ca/stagehand/internal/provider"
	"go.urandom.ca/stagehand/internal/search"
	"go.urandom.ca/stagehand/internal/store"
	"go.urandom.ca/stagehand/internal/task"
	"go.urandom.ca/stagehand/internal/tv"
)

// The series page: one series' header and actions, its settings, and its episodes by season.
// Each is a live region fed by the events about this series alone, so another series being
// busy never re-renders this page. The episodes are the busiest part, so they're pushed a
// season at a time, and only the seasons whose content changed.

func init() {
	pagePatterns = append(pagePatterns, seriesPageRegions)
}

// seriesPath reads the series id out of a series page's path.
func seriesPath(path string) (int64, bool) {
	rest, ok := strings.CutPrefix(path, "/series/")
	if !ok {
		return 0, false
	}
	id, err := strconv.ParseInt(rest, 10, 64)
	return id, err == nil && id > 0
}

// seriesPageRegions are the regions of /series/{id}.
func seriesPageRegions(path string) ([]region, bool) {
	id, ok := seriesPath(path)
	if !ok {
		return nil, false
	}
	about := aboutSeries(id)
	structural := []events.Topic{events.TopicSeries, events.TopicQueue, events.TopicTask}
	return []region{
		{id: "series-header", topics: structural, accepts: about, render: func(ctx context.Context, v *view) (templ.Component, error) {
			return renderSeriesHeader(ctx, v, id)
		}},
		{id: "series-actions", topics: []events.Topic{events.TopicSeries, events.TopicTask}, accepts: about,
			render: func(ctx context.Context, v *view) (templ.Component, error) { return renderSeriesActions(ctx, v, id) }},
		{id: "series-settings", topics: []events.Topic{events.TopicSeries, events.TopicTask}, accepts: about,
			render: func(ctx context.Context, v *view) (templ.Component, error) { return renderSeriesSettings(ctx, v, id) }},
		// The seasons as a whole are sent again only when which seasons there are changes.
		// Otherwise each season is sent on its own, and only when it changed.
		{id: "series-seasons", topics: structural, accepts: about, unchanged: true,
			render: func(ctx context.Context, v *view) (templ.Component, error) { return renderSeasons(ctx, v, id) },
			shape:  func(ctx context.Context, v *view) (string, error) { return seasonsShape(ctx, v, id) }},
		{id: "series-season-parts", topics: structural, accepts: about, unchanged: true,
			parts: func(ctx context.Context, v *view) ([]regionPart, error) { return renderSeasonParts(ctx, v, id) }},
		{id: "series-progress", progress: true, parts: func(ctx context.Context, v *view) ([]regionPart, error) {
			return renderSeriesProgress(ctx, v, id)
		}},
	}, true
}

// aboutSeries narrows a series page's events to those about its series: the series' own
// events, series events for no series in particular (another process changed something), any
// queue change (any of its episodes may have moved), and operations covering it.
func aboutSeries(id int64) func(events.Event) bool {
	return func(ev events.Event) bool {
		switch ev.Topic {
		case events.TopicSeries:
			return ev.SeriesID == id || ev.SeriesID == 0
		case events.TopicTask:
			return ev.Task != nil && (ev.Task.All || slices.Contains(ev.Task.SeriesIDs, id))
		}
		return true
	}
}

// Series returns what the series page shows of a series, reading it on first use. A series
// that's gone is a nil detail, not an error, since the page says so.
func (v *view) Series(ctx context.Context, id int64) (*manager.SeriesDetail, error) {
	if !v.seriesRead {
		v.series, v.seriesErr = v.m.SeriesDetail(ctx, id)
		if errors.Is(v.seriesErr, store.ErrNotFound) {
			v.series, v.seriesErr = nil, nil
		}
		v.seriesRead = true
	}
	return v.series, v.seriesErr
}

// seriesView is a series as its page shows it.
type seriesView struct {
	ID     int64
	Series *tv.Series
	Detail *manager.SeriesDetail
	Banner seriesBanner
	// Status is the series' status as the Library names it.
	Status       string
	StatusFamily stateFamily
	Years        string
	// Have, Wanted, NotFound and Unusable are episode counts: had, wanted (need or forced),
	// searched for and found nothing at all, and found only versions that can't be had (No
	// usable version). The last two are the season pills' words too.
	Have, Wanted, NotFound, Unusable int
	Seasons                          []seasonView
	Now                              time.Time
	// Target is the episode the page was asked to land on, which is zero when it wasn't asked
	// or the episode isn't on the page.
	Target int64
	// Landing says the view is for the page's own response, where the target's row is drawn
	// with its ring already on.
	Landing bool
	// Refreshing, Checking and Switching say this series is being refreshed, checked, or
	// switched to another provider.
	Refreshing, Checking, Switching bool
}

// seasonView is one season of episodes.
type seasonView struct {
	Number int
	// Current marks the season open by default: the one with the next episode to air, or if
	// none is to come, the latest aired.
	Current bool
	// Targeted marks the season holding the episode the page lands on, which opens as well.
	Targeted bool
	Rows     []seriesRow
	Counts   []familyCount
}

// Open is whether the season renders open: it's the current one, or it holds the episode the
// page lands on.
func (s seasonView) Open() bool { return s.Current || s.Targeted }

// DOMID is the season's element.
func (s seasonView) DOMID() string { return "season-" + strconv.Itoa(s.Number) }

// Label names the season.
func (s seasonView) Label() string {
	if s.Number == 0 {
		return "Specials"
	}
	return "Season " + strconv.Itoa(s.Number)
}

// familyCount is how many of a season's episodes a pill counts, in its badge colour.
type familyCount struct {
	Word   string
	Family stateFamily
	N      int
}

// countWord is the pill an episode counts under in its season's header: its state family's
// word, except that No usable version has its own, the header's "unusable". It shares the
// red of a failed download, but "failed" would say the download itself went wrong.
func countWord(st manager.EpisodeState) string {
	if st.State == manager.StateNoUsable {
		return "unusable"
	}
	switch familyOf(st) {
	case familyActive:
		return "active"
	case familyWaiting:
		return "waiting"
	case familyFailed:
		return "failed"
	case familyDone:
		return "have"
	case familyNotFound:
		return "not found"
	}
	return "ignored"
}

// countOrder is the order a season's counts are listed in: what's had first, then what needs
// a look, and what's ignored last.
var countOrder = []string{"have", "active", "failed", "unusable", "not found", "waiting", "ignored"}

// seriesRow is one episode of a series.
type seriesRow struct {
	Facts manager.EpisodeFacts
	State manager.EpisodeState
	Code  string
	// Release is the version whose download made the episode's file, empty when it has none
	// or it didn't come from a download.
	Release string
	// Shared are the series' other episodes in the same file (a multi-episode file), which
	// deleting this one's file deletes too.
	Shared []seriesRow
}

func (r seriesRow) ID() string { return strconv.FormatInt(r.Facts.Episode.ID, 10) }

// Name is how a confirmation names the episode: its code and title.
func (r seriesRow) Name() string {
	if r.Facts.Episode.Name == "" {
		return r.Code
	}
	return r.Code + " " + r.Facts.Episode.Name
}

// Wantable says Want would change the episode: it's ignored, or undecided.
func (r seriesRow) Wantable() bool {
	s := r.Facts.Episode.Status
	return s == tv.StatusIgnore || s == tv.StatusNone
}

// WantableNow says Want now would change the episode: it hasn't aired, and isn't forced.
func (r seriesRow) WantableNow() bool {
	return r.State.State == manager.StateUpcoming && r.Facts.Episode.Status != tv.StatusNeedForced
}

// Ignorable says Ignore would change the episode: it isn't ignored already, and isn't had,
// unless it's being replaced, which ignoring withdraws.
func (r seriesRow) Ignorable() bool {
	switch r.State.State {
	case manager.StateIgnored, manager.StateDownloaded, manager.StateElsewhere, manager.StateSearching:
		return false
	}
	return r.Facts.Episode.Status != tv.StatusHave || r.State.State == manager.StateReplacing
}

// Searchable says Search again is what the episode's state offers: it's wanted, aired, and
// has nothing to download, or failed.
func (r seriesRow) Searchable() bool {
	return r.State.State.Unfound() || r.State.State == manager.StateFailed
}

// HasFile says the episode has a file, which Delete would delete.
func (r seriesRow) HasFile() bool { return r.Facts.Episode.Filename != "" }

// Failed says the episode's download failed, which Retry gives another go.
func (r seriesRow) Failed() bool { return r.State.State == manager.StateFailed }

// Downloading says the episode is downloading in this process, so ignoring it stops that.
func (r seriesRow) Downloading() bool {
	q := r.State.Queue
	return q != nil && (q.State == manager.QueueDownloading || q.State == manager.QueuePausing)
}

// HasVersions says the episode has versions worth looking at from its row.
func (r seriesRow) HasVersions() bool {
	switch r.State.State {
	case manager.StateNoUsable, manager.StateQueued, manager.StateDownloading, manager.StateElsewhere,
		manager.StateFailed, manager.StateDownloaded, manager.StateReplacing:
		return true
	}
	return false
}

// Version is the version the episode would take or took, for its details.
func (r seriesRow) Version() string {
	if r.State.Queue != nil {
		return r.State.Queue.Filename
	}
	return r.Release
}

// landedMarkerID is the element at the end of a series page that lands on an episode, which the
// browser is asked to wait for before painting.
const landedMarkerID = "series-landed"

// expectID is the element a series page's head asks the browser to hold the first paint for:
// the landing marker when the page lands on an episode (target isn't zero), and none otherwise.
func expectID(target int64) string {
	if target == 0 {
		return ""
	}
	return landedMarkerID
}

// episodeParam is the series page's query parameter naming an episode to land on.
const episodeParam = "episode"

// episodeTarget is the episode a series page's query asks to land on, or zero when it asks for
// none or one that isn't among the series' episodes (another series', one since removed or
// renumbered). Those just open the page.
func episodeTarget(d *manager.SeriesDetail, q url.Values) int64 {
	id, err := strconv.ParseInt(q.Get(episodeParam), 10, 64)
	if err != nil || id <= 0 {
		return 0
	}
	for _, f := range d.Facts.Episodes {
		if f.Episode.ID == id {
			return id
		}
	}
	return 0
}

// newSeriesView builds a series' page view. target is the episode to land on, if any (see
// episodeTarget): its season renders open, so the page is already laid out as it will be when
// the client scrolls to the row.
func newSeriesView(m *manager.Manager, id int64, d *manager.SeriesDetail, target int64) seriesView {
	s := d.Series
	v := seriesView{ID: id, Now: d.Facts.Now, Target: target}
	v.Series, v.Detail = s, d
	v.Banner = seriesBanner{Shown: d.Banner != "", Hash: d.Banner}
	v.Status, v.StatusFamily = seriesStatusLabel(s)
	v.Years = seriesYears(s, d.Facts.Episodes)
	v.Refreshing, v.Checking, v.Switching = seriesTasks(m, id)

	states := d.Facts.States()
	rows := make([]seriesRow, len(states))
	episodes := make([]*tv.Episode, len(states))
	for i, f := range d.Facts.Episodes {
		rows[i] = seriesRow{Facts: f, State: states[i], Code: displayCode(f), Release: d.Releases[f.Episode.ID]}
		episodes[i] = f.Episode
		switch f.Episode.Status {
		case tv.StatusHave:
			v.Have++
		case tv.StatusNeed, tv.StatusNeedForced:
			v.Wanted++
		}
		// Not searched yet is waiting, not missing, so only what was looked for and not had
		// counts.
		switch states[i].State {
		case manager.StateNotFound:
			v.NotFound++
		case manager.StateNoUsable:
			v.Unusable++
		}
	}
	sharers := manager.FileSharers(episodes)
	byID := make(map[int64]int, len(rows))
	for i, r := range rows {
		byID[r.Facts.Episode.ID] = i
	}
	for i := range rows {
		for _, o := range sharers[rows[i].Facts.Episode.ID] {
			j := byID[o.ID]
			rows[i].Shared = append(rows[i].Shared, seriesRow{Facts: rows[j].Facts, Code: rows[j].Code})
		}
	}
	v.Seasons = groupSeasons(rows, currentSeason(d.Facts.Episodes, d.Facts.Now, s.Schedule()))
	if target > 0 {
		for i, sn := range v.Seasons {
			v.Seasons[i].Targeted = slices.ContainsFunc(sn.Rows, func(r seriesRow) bool { return r.Facts.Episode.ID == target })
		}
	}
	return v
}

// seriesTasks says which of the series page's busy buttons are busy: whether the series is
// being refreshed (on its own or with every series), checked, or switched to another provider.
func seriesTasks(m *manager.Manager, id int64) (refreshing, checking, switching bool) {
	switchKey := "preferred:" + strconv.FormatInt(id, 10) + ":"
	for _, h := range m.Tasks().List() {
		sc := h.Scope()
		covers := sc.All || slices.Contains(sc.SeriesIDs, id)
		switch {
		case !covers:
		case h.Kind() == task.KindCheck:
			checking = true
		case h.Kind() == task.KindRefresh && strings.HasPrefix(h.Key(), switchKey):
			switching = true
		case h.Kind() == task.KindRefresh:
			refreshing = true
		}
	}
	return refreshing, checking, switching
}

// seriesYears is the span a series aired over, as its page's header gives it: "2019–2023",
// "2024–" while it's running, or one year.
func seriesYears(s *tv.Series, eps []manager.EpisodeFacts) string {
	first, last := yearOf(s.Started), ""
	for _, f := range eps {
		if y := yearOf(f.Episode.Airdate); y != "" && f.Episode.Season > 0 {
			if first == "" || y < first {
				first = y
			}
			if y > last {
				last = y
			}
		}
	}
	switch {
	case first == "":
		return ""
	case s.Status == tv.SeriesStatusRunning:
		return first + "–"
	case last == "" || last == first:
		return first
	}
	return first + "–" + last
}

func yearOf(date string) string {
	if len(date) < 4 {
		return ""
	}
	return date[:4]
}

// currentSeason is the season a series' page opens: the one with the next episode to air, or
// failing that the one with the latest aired. Specials count only when there's nothing else.
func currentSeason(eps []manager.EpisodeFacts, now time.Time, sched tv.Schedule) int {
	next, latest := -1, -1
	var nextDate, latestDate string
	for _, f := range eps {
		e := f.Episode
		if e.Season == 0 || e.Airdate == "" {
			continue
		}
		if e.Aired(now, sched) {
			if e.Airdate >= latestDate {
				latest, latestDate = e.Season, e.Airdate
			}
		} else if nextDate == "" || e.Airdate < nextDate {
			next, nextDate = e.Season, e.Airdate
		}
	}
	switch {
	case next >= 0:
		return next
	case latest >= 0:
		return latest
	}
	// Nothing has a date: the highest season, or the specials if that's all there is.
	highest := -1
	for _, f := range eps {
		highest = max(highest, f.Episode.Season)
	}
	return highest
}

// groupSeasons groups rows into seasons, newest first with the specials last, and each
// season's episodes newest first (see newestFirst).
func groupSeasons(rows []seriesRow, current int) []seasonView {
	var seasons []seasonView
	at := map[int]int{}
	for _, r := range rows {
		n := r.Facts.Episode.Season
		i, ok := at[n]
		if !ok {
			i = len(seasons)
			at[n] = i
			seasons = append(seasons, seasonView{Number: n, Current: n == current})
		}
		seasons[i].Rows = append(seasons[i].Rows, r)
	}
	slices.SortFunc(seasons, func(a, b seasonView) int {
		if (a.Number == 0) != (b.Number == 0) {
			if a.Number == 0 {
				return 1
			}
			return -1
		}
		return cmp.Compare(b.Number, a.Number)
	})
	for i := range seasons {
		slices.SortStableFunc(seasons[i].Rows, func(a, b seriesRow) int { return newestFirst(a.Facts.Episode, b.Facts.Episode) })
		n := map[string]int{}
		family := map[string]stateFamily{}
		for _, r := range seasons[i].Rows {
			w := countWord(r.State)
			n[w]++
			family[w] = familyOf(r.State)
		}
		for _, w := range countOrder {
			if n[w] > 0 {
				seasons[i].Counts = append(seasons[i].Counts, familyCount{w, family[w], n[w]})
			}
		}
	}
	return seasons
}

// newestFirst orders episodes by air date, latest first, as a list that starts at what's new
// wants. One with no date yet is furthest ahead, so it comes first. Episodes aired the same day,
// as a season dropped at once is, go by episode number, highest first, so each day still reads
// backwards.
func newestFirst(a, b *tv.Episode) int {
	if a.Airdate != b.Airdate {
		switch {
		case a.Airdate == "":
			return -1
		case b.Airdate == "":
			return 1
		}
		return cmp.Compare(b.Airdate, a.Airdate)
	}
	return cmp.Compare(b.Episode, a.Episode)
}

// seriesViewFor reads the series and builds its view, which is nil when the series is gone.
func seriesViewFor(ctx context.Context, v *view, id int64) (*seriesView, error) {
	d, err := v.Series(ctx, id)
	if err != nil || d == nil {
		return nil, err
	}
	sv := newSeriesView(v.m, id, d, episodeTarget(d, v.query))
	sv.Landing = v.landing
	return &sv, nil
}

func renderSeriesHeader(ctx context.Context, v *view, id int64) (templ.Component, error) {
	sv, err := seriesViewFor(ctx, v, id)
	if err != nil {
		return nil, err
	}
	if sv == nil {
		return seriesGone(), nil
	}
	return seriesHeader(*sv), nil
}

func renderSeriesActions(ctx context.Context, v *view, id int64) (templ.Component, error) {
	sv, err := seriesViewFor(ctx, v, id)
	if err != nil {
		return nil, err
	}
	if sv == nil {
		return templ.NopComponent, nil
	}
	return seriesActions(*sv), nil
}

func renderSeriesSettings(ctx context.Context, v *view, id int64) (templ.Component, error) {
	sv, err := seriesViewFor(ctx, v, id)
	if err != nil {
		return nil, err
	}
	if sv == nil {
		return templ.NopComponent, nil
	}
	return seriesSettings(newSettingsView(*sv)), nil
}

func renderSeasons(ctx context.Context, v *view, id int64) (templ.Component, error) {
	sv, err := seriesViewFor(ctx, v, id)
	if err != nil {
		return nil, err
	}
	if sv == nil {
		return templ.NopComponent, nil
	}
	return seasonList(*sv), nil
}

// seasonsShape is which seasons the series has, in order, which is what the season list as a
// whole needs to be sent again for.
func seasonsShape(ctx context.Context, v *view, id int64) (string, error) {
	sv, err := seriesViewFor(ctx, v, id)
	if err != nil {
		return "", err
	}
	if sv == nil {
		return "gone", nil
	}
	parts := make([]string, len(sv.Seasons))
	for i, s := range sv.Seasons {
		parts[i] = strconv.Itoa(s.Number)
	}
	return strings.Join(parts, ","), nil
}

func renderSeasonParts(ctx context.Context, v *view, id int64) ([]regionPart, error) {
	sv, err := seriesViewFor(ctx, v, id)
	if err != nil || sv == nil {
		return nil, err
	}
	parts := make([]regionPart, len(sv.Seasons))
	for i, s := range sv.Seasons {
		parts[i] = regionPart{s.DOMID(), seasonContent(*sv, s)}
	}
	return parts, nil
}

// renderSeriesProgress renders a progress cell for each of the series' downloads running in
// this process, aimed at the cell in its episode's row.
func renderSeriesProgress(ctx context.Context, v *view, id int64) ([]regionPart, error) {
	q, err := v.Queue(ctx)
	if err != nil {
		return nil, err
	}
	var parts []regionPart
	for i := range q {
		e := &q[i]
		if e.SeriesID != id || (e.State != manager.QueueDownloading && e.State != manager.QueuePausing) {
			continue
		}
		parts = append(parts, regionPart{progressCellID(e.EpisodeID), progressCell(e)})
	}
	return parts, nil
}

func (w *Web) handleSeries(rw http.ResponseWriter, r *http.Request) {
	id, ok := seriesPath("/series/" + r.PathValue("id"))
	if !ok {
		w.handleNotFound(rw, r)
		return
	}
	v := newView(w.manager, r.URL.Query())
	v.landing = true
	d, err := v.Series(r.Context(), id)
	if err == nil && d == nil {
		w.render(rw, r, http.StatusNotFound, notFoundPage(r.URL.Path))
		return
	}
	if err != nil {
		log.Info("couldn't render the series page", "series", id, "error", err)
		http.Error(rw, "couldn't read the series", http.StatusInternalServerError)
		return
	}
	regions, _ := seriesPageRegions("/series/" + strconv.FormatInt(id, 10))
	content := map[string]templ.Component{}
	for _, rg := range regions {
		if rg.render == nil {
			continue
		}
		c, err := rg.render(r.Context(), v)
		if err != nil {
			log.Info("couldn't render the series page", "region", rg.id, "error", err)
			c = regionError()
		}
		content[rg.id] = c
	}
	w.render(rw, r, http.StatusOK, seriesPage(page{Title: d.Series.Name, Section: sectionLibrary, Expect: expectID(episodeTarget(d, r.URL.Query()))}, id, episodeTarget(d, r.URL.Query()), content))
}

// settingsView is the series' settings as the form shows them. Values and Errors hold what
// was typed into a field that was refused, and why, so it comes back as it was.
type settingsView struct {
	seriesView
	Values map[string]string
	Errors map[string]string
}

func newSettingsView(sv seriesView) settingsView {
	return settingsView{seriesView: sv, Values: map[string]string{}, Errors: map[string]string{}}
}

// value is what a setting's field shows: what was typed, when it was refused, or the setting.
func (s settingsView) value(field string) string {
	if v, ok := s.Values[field]; ok {
		return v
	}
	sub := s.Series.Subscription
	switch field {
	case "resolutions":
		return sub.Resolutions.String()
	case "dynamic_range":
		return sub.DynamicRange.String()
	case "identifier":
		return string(sub.Identifier)
	case "audio":
		return strings.Join(sub.Audio, ", ")
	case "path":
		return sub.Path
	case "search_string":
		return sub.SearchString
	case "ordering":
		return sub.Ordering
	case "provider":
		return sub.Preferred
	}
	return ""
}

// audioResolved says what the series' audio preference comes to, in language names.
func (s settingsView) audioResolved() string {
	d := s.Detail
	names := make([]string, len(d.Audio))
	for i, code := range d.Audio {
		names[i] = languageName(code)
	}
	out := "Downloads prefer " + strings.Join(names, ", then ")
	if len(names) == 0 {
		out = "Any audio language will do"
	}
	if len(s.Series.Audio) == 0 {
		out += ", from your default (" + strings.Join(d.DefaultAudio, ", ") + ")"
	}
	if s.Series.OriginalLanguage == "" && d.Original != "" {
		out += ". The providers don't say what the original language is, so it's taken as " + languageName(d.Original)
	}
	return out + "."
}

// summary is the common settings in a line, as the header shows them: resolutions and the audio
// preference as it's set (or inherited). The audio keeps "original" as a word, since what it
// stands for is in the drawer. Pausing isn't in it, since the status badge beside it already
// says Paused.
func (s settingsView) summary() string {
	parts := []string{strings.Join(rangeValues(s.Series.Resolutions), ", ")}
	audio := s.Series.Audio
	if len(audio) == 0 {
		audio = s.Detail.DefaultAudio
	}
	names := make([]string, len(audio))
	for i, a := range audio {
		if strings.EqualFold(a, tv.AudioOriginal) {
			names[i] = tv.AudioOriginal
		} else {
			names[i] = languageName(a)
		}
	}
	if len(names) == 0 {
		parts = append(parts, "any audio")
	} else {
		parts = append(parts, strings.Join(names, ", "))
	}
	return strings.Join(parts, " · ")
}

// searchedAs says the names a series is searched for under.
func (s settingsView) searchedAs() string {
	ref := search.SeriesRef{Name: s.Series.Name, SearchString: s.Series.SearchString}
	return "Searched as " + strings.Join(ref.QueryTitles(), "; ") + "."
}

// defaultAudioNames says what an empty audio preference stands for, in words.
func (s settingsView) defaultAudioNames() string { return audioNames(s.Detail.DefaultAudio) }

// audioNames puts an audio preference in words: language names, with original left as the word.
func audioNames(codes []string) string {
	names := make([]string, 0, len(codes))
	for _, code := range codes {
		if code = strings.TrimSpace(code); code == "" {
			continue
		}
		if !strings.EqualFold(code, tv.AudioOriginal) {
			code = languageName(code)
		}
		names = append(names, code)
	}
	return strings.Join(names, ", ")
}

// languageName is an ISO 639-2 code's English name, or the code if it has none.
func languageName(code string) string {
	tag, err := language.Parse(code)
	if err != nil {
		return code
	}
	if name := display.English.Languages().Name(tag); name != "" {
		return name
	}
	return code
}

// settingFields are the settings the page's form has, which a save may name.
var settingFields = []string{"resolutions", "dynamic_range", "paused", "audio", "identifier", "path", "flat", "search_string",
	"warn_conflicts"}

// handleSeriesSetting saves one setting. It answers with the setting's field as it now is, so
// an error shown there before goes away, or with 422 and the field with the error beside it.
func (w *Web) handleSeriesSetting(rw http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, "id")
	var field, value string
	if err == nil {
		field, value, err = settingFromForm(r)
	}
	if err != nil {
		actionError(rw, "Couldn't save the setting", err)
		return
	}
	log.Info("series setting from the web UI", "series", id, "setting", field, "value", value)
	// The settings panel is open, and more changes may follow. Whatever they make the series
	// search for waits until it closes.
	_, err = w.manager.UpdateSubscriptionDeferred(r.Context(), id, map[string]string{field: value})
	status := http.StatusOK
	var refused string
	switch {
	case errors.Is(err, manager.ErrInvalid):
		status, refused = http.StatusUnprocessableEntity, strings.TrimPrefix(err.Error(), field+": ")
	case err != nil:
		actionError(rw, "Couldn't save the setting", err)
		return
	}
	v := newView(w.manager, nil)
	sv, err := seriesViewFor(r.Context(), v, id)
	if err != nil || sv == nil {
		actionError(rw, "Couldn't save the setting", cmp.Or(err, error(store.ErrNotFound)))
		return
	}
	s := newSettingsView(*sv)
	if refused != "" {
		s.Values[field], s.Errors[field] = value, refused
	}
	shown := settingShownIn(field)
	ctx := withBase(r.Context(), w.base)
	fragment(rw)
	rw.WriteHeader(status)
	partial("#"+settingID(shown), "outerMorph").Render(templ.WithChildren(ctx, settingField(s, shown)), rw)
}

// settingFromForm reads the one setting a save names, and its value.
func settingFromForm(r *http.Request) (field, value string, err error) {
	if err := r.ParseForm(); err != nil {
		return "", "", badRequestError{"couldn't read the form: " + err.Error()}
	}
	for _, f := range settingFields {
		if !r.PostForm.Has(f) {
			continue
		}
		if field != "" {
			return "", "", badRequestError{"one setting at a time"}
		}
		// The last, since a switch sends a hidden false ahead of the checkbox's true. The audio
		// languages are the exception: each is a value of its own.
		vals := r.PostForm[f]
		field, value = f, vals[len(vals)-1]
		switch f {
		case "audio":
			value = joinAudio(vals)
		case "resolutions", "dynamic_range":
			value = rangeInDefaultOrder(f, vals)
		}
	}
	if field == "" {
		return "", "", badRequestError{"no setting given"}
	}
	return field, value, nil
}

// settingShownIn is the field of the settings form a setting is shown in, which is what a save
// answers with: the setting's own, except for the two shown together.
func settingShownIn(field string) string {
	if field == "resolutions" || field == "dynamic_range" {
		return "range"
	}
	return field
}

// rangeInDefaultOrder is the boxes checked in a row of resolutions or dynamic ranges, as the
// setting takes them. The page has no way to order them, so they're always written in the
// default order, whatever order the browser sent. What doesn't parse is passed on as it came,
// for the setting to refuse.
func rangeInDefaultOrder(field string, vals []string) string {
	var parts []string
	for _, v := range vals {
		if v = strings.TrimSpace(v); v != "" {
			parts = append(parts, v)
		}
	}
	joined := strings.Join(parts, ",")
	if field == "resolutions" {
		if rs, err := tv.ParseResolutions(joined); err == nil {
			return rs.InDefaultOrder().String()
		}
	} else if ds, err := tv.ParseDynamicRanges(joined); err == nil {
		return ds.InDefaultOrder().String()
	}
	return joined
}

// handleSeriesSettingsDone is the settings panel closing (or the page going away with it
// open). It sends off the search the changes made in it held back.
func (w *Web) handleSeriesSettingsDone(rw http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, "id")
	if err != nil {
		rw.WriteHeader(http.StatusBadRequest)
		return
	}
	w.manager.ReleaseDeferredCheck(id)
	rw.WriteHeader(http.StatusNoContent)
}

// settingID is the element holding a setting's field.
func settingID(field string) string { return "setting-" + strings.ReplaceAll(field, "_", "-") }

// handleSeriesProvider switches the series to another provider. It answers with the provider
// field, busy until the switch ends, which the task's events then say.
func (w *Web) handleSeriesProvider(rw http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, "id")
	to := strings.TrimSpace(r.PostFormValue("provider"))
	if err == nil && to == "" {
		err = badRequestError{"no provider given"}
	}
	if err == nil {
		log.Info("switch provider from the web UI", "series", id, "provider", to)
		// The page asked first, so the renumbering it may bring has been agreed to.
		_, err = w.manager.SwitchPreferred(r.Context(), library.SwitchRequest{SeriesID: id, Provider: to, Confirmed: true})
	}
	if err != nil {
		actionError(rw, "Couldn't switch provider", err)
		return
	}
	w.answerSetting(rw, r, id, "provider")
}

// answerSetting answers with a setting's field as it is now.
func (w *Web) answerSetting(rw http.ResponseWriter, r *http.Request, id int64, field string) {
	sv, err := seriesViewFor(r.Context(), newView(w.manager, nil), id)
	if err != nil || sv == nil {
		actionError(rw, "Couldn't read the series", cmp.Or(err, error(store.ErrNotFound)))
		return
	}
	ctx := withBase(r.Context(), w.base)
	fragment(rw)
	partial("#"+settingID(field), "outerMorph").Render(templ.WithChildren(ctx, settingField(newSettingsView(*sv), field)), rw)
}

// handleSeriesRefresh refreshes the series from its providers, and answers with the series'
// actions, already busy.
func (w *Web) handleSeriesRefresh(rw http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, "id")
	if err == nil {
		log.Info("refresh series from the web UI", "series", id)
		_, err = w.manager.RefreshSeries(r.Context(), id)
	}
	if err != nil {
		actionError(rw, "Couldn't refresh the series", err)
		return
	}
	w.answerActions(rw, r, id)
}

// handleSeriesCheck asks for a check of the series. It answers with the series' actions once
// the check has started (or after checkStartWait, without Run), so the button never looks
// idle between the click and the check's own event.
func (w *Web) handleSeriesCheck(rw http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, "id")
	if err != nil {
		actionError(rw, "Couldn't check the series", err)
		return
	}
	w.manager.Check(manager.CheckRequest{SeriesIDs: []int64{id}})
	log.Info("series check asked for from the web UI", "series", id)
	deadline := time.Now().Add(checkStartWait)
	for time.Now().Before(deadline) {
		if _, checking, _ := seriesTasks(w.manager, id); checking {
			break
		}
		select {
		case <-r.Context().Done():
			return
		case <-time.After(25 * time.Millisecond):
		}
	}
	w.answerActions(rw, r, id)
}

// answerActions answers with the series' action buttons as they are now.
func (w *Web) answerActions(rw http.ResponseWriter, r *http.Request, id int64) {
	sv, err := seriesViewFor(r.Context(), newView(w.manager, nil), id)
	if err != nil || sv == nil {
		actionError(rw, "Couldn't read the series", cmp.Or(err, error(store.ErrNotFound)))
		return
	}
	ctx := withBase(r.Context(), w.base)
	fragment(rw)
	partial("#series-actions", "innerMorph").Render(templ.WithChildren(ctx, seriesActions(*sv)), rw)
}

// toastHeader carries a toast for the page a response sends the browser on to, which shows it
// once it has loaded.
const toastHeader = "X-Stagehand-Toast"

// handleSeriesRemove unsubscribes from the series and sends the page on to the library, with a
// toast saying so. Downloaded files stay where they are.
func (w *Web) handleSeriesRemove(rw http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, "id")
	var s *tv.Series
	if err == nil {
		log.Info("remove series from the web UI", "series", id)
		s, err = w.manager.RemoveSeries(r.Context(), id)
	}
	if err != nil {
		actionError(rw, "Couldn't remove the series", err)
		return
	}
	// Percent-encoded, since a header can't carry every character a name can have.
	rw.Header().Set(toastHeader, url.QueryEscape("Removed "+s.Name))
	rw.Header().Set("HX-Redirect", w.base+"/library")
	rw.WriteHeader(http.StatusNoContent)
}

// handleEpisodeStatus wants the episodes: status need, or forced for "want now". Ignoring
// goes through /queue/cancel, which also withdraws what's queued.
func (w *Web) handleEpisodeStatus(ctx context.Context, r *http.Request, ids []int64) error {
	status, err := tv.ParseStatus(r.PostForm.Get("status"))
	if err != nil || (status != tv.StatusNeed && status != tv.StatusNeedForced) {
		return badRequestError{"not a status to set from here: " + r.PostForm.Get("status")}
	}
	log.Info("episode status from the web UI", "episodes", ids, "status", status)
	return w.manager.SetEpisodeStatus(ctx, ids, status)
}

// handleSeriesSearch searches again for episodes of the series, saving what it finds, as one
// search. A search that fails at once (no searcher enabled) says so in the answer, and one
// that fails later in a toast. The rows show it as searching meanwhile, from the task's events.
func (w *Web) handleSeriesSearch(ctx context.Context, r *http.Request, ids []int64) error {
	id, err := pathID(r, "id")
	if err != nil {
		return err
	}
	log.Info("search from the web UI", "series", id, "episodes", ids)
	fut := w.manager.Search(manager.SearchRequest{SeriesID: id, EpisodeIDs: ids, Save: true})
	select {
	case <-fut.Finished():
		_, err := fut.Value(ctx)
		return err
	case <-time.After(searchFailureWait):
		what := w.seriesLabel(ctx, id, len(ids))
		go w.toastSearchFailure(fut, events.AudienceFrom(ctx), what)
	case <-ctx.Done():
	}
	return nil
}

// seriesLabel names episodes of a series for a message: "Severance (3 episodes)".
func (w *Web) seriesLabel(ctx context.Context, id int64, n int) string {
	name := fmt.Sprintf("series %d", id)
	if st := w.manager.App().Store; st != nil {
		if s, err := st.Series(ctx, id); err == nil {
			name = s.Name
		}
	}
	return name + " (" + plural(n, "episode", "episodes") + ")"
}

// providerChoices are the providers the series' provider field offers: the enabled ones, and
// the series' own even if it's since been disabled, so the field always shows it.
func (s settingsView) providerChoices() []string {
	out := slices.Clone(s.Detail.Providers)
	if !slices.Contains(out, s.Series.Preferred) {
		out = append([]string{s.Series.Preferred}, out...)
	}
	return out
}

func providerName(name string) string { return provider.Label(name) }

// providerOptions are providerChoices as cards, disabled while a switch runs.
func (s settingsView) providerOptions() []choice {
	var out []choice
	for _, p := range s.providerChoices() {
		out = append(out, choice{Value: p, Label: providerName(p), Checked: p == s.Series.Preferred, Disabled: s.Switching})
	}
	return out
}

// BulkSearchable says Search again from the bulk bar would mean something for the episode:
// it's wanted and aired (or forced), and isn't downloading or had. A queued one has versions
// already, but a search can still find better.
func (r seriesRow) BulkSearchable() bool {
	switch r.State.State {
	case manager.StateNotSearched, manager.StateNotFound, manager.StateNoUsable, manager.StateFailed, manager.StateQueued:
		return true
	}
	return false
}

// statusVals is the hx-vals of a button setting the episodes' status.
func statusVals(ids []string, status tv.Status) string {
	b, err := json.Marshal(map[string]string{"id": strings.Join(ids, ","), "status": status.String()})
	if err != nil {
		// A map of strings always encodes.
		panic(err)
	}
	return string(b)
}

// mergeAttrs is a copy of a with b's attributes added, b's winning.
func mergeAttrs(a, b templ.Attributes) templ.Attributes {
	out := templ.Attributes{}
	maps.Copy(out, a)
	maps.Copy(out, b)
	return out
}

// seriesDeleteText is what deleting a row's file says it will do, naming the other episodes
// in it, as deleteText does on the Downloads page.
func seriesDeleteText(r seriesRow) string {
	c := completedRow{Filename: r.Facts.Episode.Filename}
	for _, o := range r.Shared {
		c.Shared = append(c.Shared, completedRow{Code: o.Code, Title: o.Facts.Episode.Name})
	}
	return deleteText(c)
}

// orderingChoices are the orderings the ordering field offers, the provider's default as the
// empty value, which is how a series that uses it stores it. One the series uses that the
// provider no longer lists is kept, so the field can show it.
func orderingChoices(s settingsView) []settingOption {
	var out []settingOption
	current := false
	for _, o := range s.Series.Orderings {
		opt := settingOption{Value: o.Slug, Label: o.Name}
		if o.IsDefault {
			opt.Value = ""
			opt.Label += " (default)"
		}
		current = current || opt.Value == s.Series.Ordering
		out = append(out, opt)
	}
	if !current {
		out = append(out, settingOption{Value: s.Series.Ordering, Label: cmp.Or(s.Series.Ordering, "Default")})
	}
	return out
}

// handleSeriesOrdering switches the series to another episode ordering, which refreshes it. It
// answers with the field, busy until the refresh ends, which its task events then say.
func (w *Web) handleSeriesOrdering(rw http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, "id")
	if err == nil {
		ordering := strings.TrimSpace(r.PostFormValue("ordering"))
		log.Info("switch episode ordering from the web UI", "series", id, "ordering", ordering)
		_, err = w.manager.SwitchOrdering(r.Context(), id, ordering)
	}
	if err != nil {
		actionError(rw, "Couldn't switch the episode ordering", err)
		return
	}
	w.answerSetting(rw, r, id, "ordering")
}

// akaShown is how many alternative titles show before "Show all".
const akaShown = 8

// alsoKnownAs is the series' alternative titles as the page lists them: one per title as
// matching reads it (the first spelling of those that fold to the same words, and none that
// reads as the name), titles in the user's languages first, then those in Latin script, then
// the rest, each group in the providers' order. Matching uses every title regardless.
func (s settingsView) alsoKnownAs() []string {
	key := func(t string) string { return strings.Join(search.TitleTokens(t), " ") }
	mine := map[string]bool{s.Detail.Language: true}
	for _, l := range s.Detail.Audio {
		mine[l] = true
	}
	delete(mine, "")
	type entry struct {
		name  string
		group int
	}
	var list []entry
	at := map[string]int{key(s.Series.Name): -1}
	for _, t := range s.Series.AltTitles {
		group := 2
		switch {
		case mine[t.Language]:
			group = 0
		case latinScript(t.Name):
			group = 1
		}
		k := key(t.Name)
		if k == "" {
			continue
		}
		if i, seen := at[k]; seen {
			// A duplicate in the user's language promotes the spelling already listed.
			if i >= 0 {
				list[i].group = min(list[i].group, group)
			}
			continue
		}
		at[k] = len(list)
		list = append(list, entry{t.Name, group})
	}
	slices.SortStableFunc(list, func(a, b entry) int { return cmp.Compare(a.group, b.group) })
	out := make([]string, len(list))
	for i, e := range list {
		out[i] = e.name
	}
	return out
}

// latinScript reports whether every letter of s is in the Latin script, accented or not.
func latinScript(s string) bool {
	for _, r := range s {
		if unicode.IsLetter(r) && !unicode.Is(unicode.Latin, r) {
			return false
		}
	}
	return true
}

package web

import (
	"cmp"
	"context"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"time"

	"github.com/a-h/templ"

	"go.urandom.ca/stagehand/internal/events"
	"go.urandom.ca/stagehand/internal/log"
	"go.urandom.ca/stagehand/internal/manager"
	"go.urandom.ca/stagehand/internal/store"
	"go.urandom.ca/stagehand/internal/task"
	"go.urandom.ca/stagehand/internal/tv"
)

// The Downloads page: the queue with live progress, the wanted episodes nothing has been found
// for, and what finished in a chosen range. Each section is a live region, so the page that
// loads and the page an hour later render from the same functions.

func init() {
	pageRegions["/"] = []region{
		// task, because a search starting or ending changes what a row shows.
		{id: "queue", topics: []events.Topic{events.TopicQueue, events.TopicSeries, events.TopicTask}, render: renderQueue},
		{id: "queue-progress", progress: true, parts: renderQueueProgress},
		{id: "unfound", topics: []events.Topic{events.TopicQueue, events.TopicSeries, events.TopicTask}, render: renderUnfound},
		{id: "completed", topics: []events.Topic{events.TopicQueue, events.TopicSeries}, render: renderCompleted},
		{id: "check-button", topics: []events.Topic{events.TopicTask}, render: renderCheckButton},
	}
}

// completedRange is one of the presets the completed list can show.
type completedRange struct {
	// key is the range in the URL, as ?completed=2w.
	key   string
	label string
	// since says how far back the range starts from now.
	since func(now time.Time) time.Time
	// within finishes "Nothing finished ...".
	within string
}

var completedRanges = []completedRange{
	{"1w", "This week", func(t time.Time) time.Time { return t.AddDate(0, 0, -7) }, "in the last week"},
	{"2w", "Last 2 weeks", func(t time.Time) time.Time { return t.AddDate(0, 0, -14) }, "in the last 2 weeks"},
	{"1m", "Last month", func(t time.Time) time.Time { return t.AddDate(0, -1, 0) }, "in the last month"},
	{"2m", "Last 2 months", func(t time.Time) time.Time { return t.AddDate(0, -2, 0) }, "in the last 2 months"},
	{"6m", "Last 6 months", func(t time.Time) time.Time { return t.AddDate(0, -6, 0) }, "in the last 6 months"},
}

// rangeOf returns the completed range a page's query asks for, or the first, the default,
// when it names none or one that doesn't exist.
func rangeOf(q url.Values) completedRange {
	key := q.Get("completed")
	for _, r := range completedRanges {
		if r.key == key {
			return r
		}
	}
	return completedRanges[0]
}

// handleDownloads renders the page. A request from the page's own range picker gets only the
// completed list, and a stream connection for the new range, since nothing else depends on it.
func (w *Web) handleDownloads(rw http.ResponseWriter, r *http.Request) {
	v := newView(w.manager, r.URL.Query())
	if r.Header.Get("HX-Request") == "true" && r.Header.Get("HX-Request-Type") == "partial" {
		w.renderRangeChange(rw, r, v)
		return
	}
	// Each region renders into the page as it loads, so it's complete before the stream
	// connects. The stream sends them all again on connect, which changes nothing.
	content := map[string]templ.Component{}
	for _, rg := range pageRegions["/"] {
		if rg.render == nil {
			continue
		}
		c, err := rg.render(r.Context(), v)
		if err != nil {
			log.Info("couldn't render the downloads page", "region", rg.id, "error", err)
			c = regionError()
		}
		content[rg.id] = c
	}
	w.render(rw, r, http.StatusOK, downloadsPage(page{Title: "Downloads", Section: sectionDownloads}, content))
}

// renderRangeChange answers the range picker: the completed list for the new range, and a new
// stream connection, so later pushes of the list keep to the range the page now shows.
func (w *Web) renderRangeChange(rw http.ResponseWriter, r *http.Request, v *view) {
	c, err := renderCompleted(r.Context(), v)
	if err != nil {
		log.Info("couldn't render the completed downloads", "error", err)
		http.Error(rw, "couldn't read the finished downloads", http.StatusInternalServerError)
		return
	}
	ctx := withBase(r.Context(), w.base)
	rw.Header().Set("Content-Type", "text/html; charset=utf-8")
	rw.Header().Set("Cache-Control", "no-store")
	partial("#completed", "innerMorph").Render(templ.WithChildren(ctx, c), rw)
	// Replaced rather than morphed: a morph would keep the element and its stream, still
	// asking for the old range.
	partial("#live", "outerHTML").Render(templ.WithChildren(ctx, liveConnection(liveURLFor(ctx, "/", r.URL.Query()))), rw)
}

// queueRow is one row of the queue.
type queueRow struct {
	Facts manager.EpisodeFacts
	State manager.EpisodeState
	Code  string
}

func renderQueue(ctx context.Context, v *view) (templ.Component, error) {
	facts, err := v.m.QueueFacts(ctx)
	if err != nil {
		return nil, err
	}
	states := facts.States()
	rows := make([]queueRow, len(states))
	for i, f := range facts.Episodes {
		rows[i] = queueRow{Facts: f, State: states[i], Code: displayCode(f)}
	}
	return queueSection(rows, facts.SharedFacts), nil
}

// renderQueueProgress renders a progress cell for each download running in this process,
// aimed at the cell in its queue row. Only what changed since the last tick is sent.
func renderQueueProgress(ctx context.Context, v *view) ([]regionPart, error) {
	q, err := v.Queue(ctx)
	if err != nil {
		return nil, err
	}
	var parts []regionPart
	for i := range q {
		e := &q[i]
		if e.State != manager.QueueDownloading && e.State != manager.QueuePausing {
			continue
		}
		parts = append(parts, regionPart{progressCellID(e.EpisodeID), progressCell(e)})
	}
	return parts, nil
}

// progressCellID is the element a download's progress renders into, on every page that shows
// the episode.
func progressCellID(episodeID int64) string {
	return "prog-" + strconv.FormatInt(episodeID, 10)
}

// unfoundRow is one row of "Not found yet".
type unfoundRow struct {
	Facts manager.EpisodeFacts
	State manager.EpisodeState
	Code  string
}

// unfoundShown is how many rows "Not found yet" shows before the rest wait behind a toggle.
const unfoundShown = 10

func renderUnfound(ctx context.Context, v *view) (templ.Component, error) {
	facts, err := v.m.UnfoundFacts(ctx)
	if err != nil {
		return nil, err
	}
	states := facts.States()
	rows := make([]unfoundRow, len(states))
	for i, f := range facts.Episodes {
		rows[i] = unfoundRow{Facts: f, State: states[i], Code: displayCode(f)}
	}
	return unfoundSection(rows, facts.Now), nil
}

// completedRow is one file in the completed list: every episode one download produced.
type completedRow struct {
	ID         int64
	SeriesID   int64
	Series     string
	Code       string
	Titles     []string
	Release    string
	Size       int64
	FinishedAt time.Time
}

func renderCompleted(ctx context.Context, v *view) (templ.Component, error) {
	rg := rangeOf(v.query)
	now := time.Now()
	got, err := v.m.History(ctx, rg.since(now))
	if err != nil {
		return nil, err
	}
	return completedSection(groupRetrievals(got), rg, now), nil
}

// groupRetrievals makes one row per file from the history, which has one entry per episode.
// The episodes of one file were retrieved by one claim, so they share the series, the release
// and the moment, which is what groups them, and the history lists them next to each other.
func groupRetrievals(rs []store.Retrieval) []completedRow {
	var rows []completedRow
	var groups [][]store.Retrieval
	for _, r := range rs {
		if n := len(groups); n > 0 {
			g := groups[n-1][0]
			if g.SeriesID == r.SeriesID && g.Release == r.Release && g.RetrievedAt.Equal(r.RetrievedAt) {
				groups[n-1] = append(groups[n-1], r)
				continue
			}
		}
		groups = append(groups, []store.Retrieval{r})
	}
	for _, g := range groups {
		// Within a file the history's order is by candidate, not by episode.
		slices.SortFunc(g, func(a, b store.Retrieval) int {
			return cmp.Or(cmp.Compare(a.Season, b.Season), cmp.Compare(a.Episode, b.Episode))
		})
		first := g[0]
		row := completedRow{ID: first.CandidateID, SeriesID: first.SeriesID, Series: first.Series,
			Release: first.Release, Size: first.Size, FinishedAt: first.RetrievedAt}
		eps := make([]*tv.Episode, len(g))
		for i, r := range g {
			eps[i] = &tv.Episode{Season: r.Season, Episode: r.Episode, Airdate: r.Airdate}
			row.Titles = append(row.Titles, r.Title)
		}
		row.Code = tv.DisplayCode(first.Identifier, eps...)
		rows = append(rows, row)
	}
	return rows
}

func renderCheckButton(ctx context.Context, v *view) (templ.Component, error) {
	return checkButton(checking(v.m)), nil
}

// checking reports whether an episode check is running, whoever started it.
func checking(m *manager.Manager) bool {
	for _, h := range m.Tasks().List() {
		if h.Kind() == task.KindCheck {
			return true
		}
	}
	return false
}

// checkStartWait bounds how long a request for a check waits to see it start. The schedule
// starts it within moments, unless a check is already running, which it then joins.
const checkStartWait = 2 * time.Second

// handleCheck asks for a check of every series. It answers with the button as it now is,
// once the check has started, so there's no moment between the click and the task's own event
// where the button looks idle.
func (w *Web) handleCheck(rw http.ResponseWriter, r *http.Request) {
	w.manager.Check(manager.CheckRequest{})
	log.Info("episode check asked for from the web UI")
	deadline := time.Now().Add(checkStartWait)
	for !checking(w.manager) && time.Now().Before(deadline) {
		select {
		case <-r.Context().Done():
			return
		case <-time.After(25 * time.Millisecond):
		}
	}
	rw.Header().Set("Content-Type", "text/html; charset=utf-8")
	ctx := withBase(r.Context(), w.base)
	partial("#check-button", "innerMorph").Render(templ.WithChildren(ctx, checkButton(checking(w.manager))), rw)
}

// displayCode is how a row names its episode.
func displayCode(f manager.EpisodeFacts) string {
	return tv.DisplayCode(f.Identifier, f.Episode)
}

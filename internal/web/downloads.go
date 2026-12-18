package web

import (
	"cmp"
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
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
		// library, because changes another process made are announced as library and queue,
		// with no series to name.
		{id: "queue", topics: []events.Topic{events.TopicQueue, events.TopicSeries, events.TopicLibrary, events.TopicTask}, render: renderQueue},
		{id: "queue-progress", progress: true, parts: renderQueueProgress},
		{id: "unfound", topics: []events.Topic{events.TopicQueue, events.TopicSeries, events.TopicLibrary, events.TopicTask}, render: renderUnfound},
		{id: "completed", topics: []events.Topic{events.TopicQueue, events.TopicSeries, events.TopicLibrary}, render: renderCompleted},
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
	// Banner is the series' banner, to show behind the row.
	Banner seriesBanner
}

// Failed says the row's download failed, so it's held until a retry or the next check. A
// replacement can fail as well as a download of an episode wanted.
func (r queueRow) Failed() bool {
	return r.State.Queue != nil && r.State.Queue.State == manager.QueueHeld
}

// Replacing says the row is a replacement for a file the episode has, which stopping only
// withdraws, keeping the file.
func (r queueRow) Replacing() bool {
	return r.State.State == manager.StateReplacing
}

func renderQueue(ctx context.Context, v *view) (templ.Component, error) {
	facts, err := v.m.QueueFacts(ctx)
	if err != nil {
		return nil, err
	}
	banners := v.Banners(ctx)
	states := facts.States()
	rows := make([]queueRow, len(states))
	for i, f := range facts.Episodes {
		rows[i] = queueRow{Facts: f, State: states[i], Code: displayCode(f), Banner: bannerFor(banners, f.Episode.SeriesID)}
	}
	return queueSection(rows, facts.SharedFacts, v.m.QueueHalt()), nil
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
	Facts  manager.EpisodeFacts
	State  manager.EpisodeState
	Code   string
	Banner seriesBanner
}

// unfoundShown is how many rows "Not found yet" shows before the rest wait behind a toggle.
const unfoundShown = 10

func renderUnfound(ctx context.Context, v *view) (templ.Component, error) {
	facts, err := v.m.UnfoundFacts(ctx)
	if err != nil {
		return nil, err
	}
	banners := v.Banners(ctx)
	states := facts.States()
	rows := make([]unfoundRow, len(states))
	for i, f := range facts.Episodes {
		rows[i] = unfoundRow{Facts: f, State: states[i], Code: displayCode(f), Banner: bannerFor(banners, f.Episode.SeriesID)}
	}
	return unfoundSection(rows, facts.Now), nil
}

// completedRow is one episode in the completed list, as its latest download left it. An
// episode downloaded twice (replaced with another version) has one row, for the download that
// made the file it has now. One whose file was deleted since keeps its row, marked deleted.
type completedRow struct {
	EpisodeID int64
	SeriesID  int64
	Series    string
	Code      string
	Title     string
	Release   string
	// Airdate is when the episode aired, as the store has it.
	Airdate    string
	Size       int64
	FinishedAt time.Time
	Banner     seriesBanner
	// Filename is the episode's file now, relative to the series directory, empty if it was
	// deleted.
	Filename string
	// Shared are the other episodes listed whose file is this one's (a multi-episode file),
	// which deleting this one's file deletes too.
	Shared []completedRow
}

// Deleted says the episode's file is gone.
func (r completedRow) Deleted() bool { return r.Filename == "" }

func renderCompleted(ctx context.Context, v *view) (templ.Component, error) {
	rg := rangeOf(v.query)
	now := time.Now()
	got, err := v.m.History(ctx, rg.since(now))
	if err != nil {
		return nil, err
	}
	queue, err := v.Queue(ctx)
	if err != nil {
		return nil, err
	}
	rows := leaveOutQueued(groupRetrievals(got), queue)
	banners := v.Banners(ctx)
	for i := range rows {
		rows[i].Banner = bannerFor(banners, rows[i].SeriesID)
	}
	return completedSection(rows, rg, now), nil
}

// leaveOutQueued drops the rows of episodes that have a queue entry, so an episode is on the
// page once and the queue wins: a Download again, a replacement and a failure waiting to retry
// are shown in the queue until they leave it, and then the episode is here again, as its new
// latest download if it finished, or as it was if it was ignored or cancelled. It runs after
// the rows are grouped, so an episode that shares a file with a hidden one still names it, and
// deleting its file still says what else goes.
func leaveOutQueued(rows []completedRow, queue []manager.QueueEntry) []completedRow {
	if len(queue) == 0 {
		return rows
	}
	queued := make(map[int64]bool, len(queue))
	for _, e := range queue {
		queued[e.EpisodeID] = true
	}
	return slices.DeleteFunc(rows, func(r completedRow) bool { return queued[r.EpisodeID] })
}

// groupRetrievals makes one row per episode from the history, which is most recent first, so
// an episode's first entry is its latest download. Episodes sharing a file name each other in
// Shared.
func groupRetrievals(rs []store.Retrieval) []completedRow {
	var rows []completedRow
	seen := map[int64]bool{}
	for _, r := range rs {
		if seen[r.EpisodeID] {
			continue
		}
		seen[r.EpisodeID] = true
		ep := &tv.Episode{Season: r.Season, Episode: r.Episode, Airdate: r.Airdate}
		rows = append(rows, completedRow{EpisodeID: r.EpisodeID, SeriesID: r.SeriesID, Series: r.Series,
			Code: tv.DisplayCode(r.Identifier, ep), Title: r.Title, Release: r.Release, Airdate: r.Airdate, Size: r.Size,
			FinishedAt: r.RetrievedAt, Filename: r.Filename})
	}
	for i := range rows {
		if rows[i].Deleted() {
			continue
		}
		for j, o := range rows {
			if j != i && o.SeriesID == rows[i].SeriesID && o.Filename == rows[i].Filename {
				rows[i].Shared = append(rows[i].Shared, completedRow{EpisodeID: o.EpisodeID, Code: o.Code, Title: o.Title})
			}
		}
		// In episode order, as the confirmation names them.
		slices.SortFunc(rows[i].Shared, func(a, b completedRow) int { return cmp.Compare(a.Code, b.Code) })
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

// idsJSON is the hx-vals of a button acting on these episodes. They go as one comma-separated
// field, since hx-vals can't repeat a field the way a form does.
func idsJSON(ids []string) string {
	b, err := json.Marshal(map[string]string{"id": strings.Join(ids, ",")})
	if err != nil {
		// A map of strings always encodes.
		panic(err)
	}
	return string(b)
}

func idStrings(ids []int64) []string {
	out := make([]string, len(ids))
	for i, id := range ids {
		out[i] = strconv.FormatInt(id, 10)
	}
	return out
}

// deleteText is what deleting an episode's file says it will do. It names the file and, for a
// file holding several episodes, the others it holds, since they go with it.
func deleteText(r completedRow) string {
	if len(r.Shared) == 0 {
		return "Deletes " + r.Filename + "."
	}
	others := make([]string, len(r.Shared))
	for i, o := range r.Shared {
		others[i] = o.Code + " " + o.Title
	}
	those := "That episode is"
	if len(others) > 1 {
		those = "Those episodes are"
	}
	return "Deletes " + r.Filename + ", which also holds " + strings.Join(others, ", ") + ". " +
		those + " ignored too."
}

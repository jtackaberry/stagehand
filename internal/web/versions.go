package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/a-h/templ"

	"go.urandom.ca/stagehand/internal/events"
	"go.urandom.ca/stagehand/internal/log"
	"go.urandom.ca/stagehand/internal/manager"
	"go.urandom.ca/stagehand/internal/search"
	"go.urandom.ca/stagehand/internal/store"
	"go.urandom.ca/stagehand/internal/task"
	"go.urandom.ca/stagehand/internal/tv"
)

// The versions dialog: an episode's candidates, which the UI calls versions, and what to do
// about them. One dialog serves every page. It sits in the layout, and opening it fetches its
// content for an episode and has the page's live stream carry that episode too, so the
// dialog is kept current by the same pushes that keep the page behind it current.

// versionsDialogID is the dialog's popup element.
const versionsDialogID = "versions-dialog"

// versionsDrawerID is the popup of the drawer the dialog's body goes in on phones.
const versionsDrawerID = "versions-drawer"

// versionsParam is the live stream's query parameter naming the episode whose dialog is open.
// While it's there, the stream renders the dialog's regions on top of the page's own.
const versionsParam = "versions"

// versionsEpisode reads the episode a stream's query says the dialog is open for.
func versionsEpisode(q url.Values) (int64, bool) {
	id, err := strconv.ParseInt(q.Get(versionsParam), 10, 64)
	return id, err == nil && id > 0
}

// versionsRegions are the dialog's regions, for a stream whose query says it's open. They
// belong to no page: any page can open the dialog.
//
// The body re-renders on every event that can change what it shows (a task, because a search
// starting or ending turns the search button busy), and the progress cell of a version being
// downloaded is pushed about once a second.
func versionsRegions(q url.Values) []region {
	if _, ok := versionsEpisode(q); !ok {
		return nil
	}
	return []region{
		{id: "versions-body", topics: []events.Topic{events.TopicQueue, events.TopicSeries, events.TopicLibrary, events.TopicTask}, render: renderVersions},
		{id: "versions-progress", progress: true, parts: renderVersionsProgress},
	}
}

func renderVersions(ctx context.Context, v *view) (templ.Component, error) {
	id, ok := versionsEpisode(v.query)
	if !ok {
		return nil, errors.New("no episode to show versions for")
	}
	ev, err := v.m.Versions(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		return versionsGone(), nil
	}
	if err != nil {
		return nil, err
	}
	return versionsContent(newVersionsView(ev)), nil
}

// renderVersionsProgress renders the progress cell of the version being downloaded, if it is
// being, aimed at its row in the dialog.
func renderVersionsProgress(ctx context.Context, v *view) ([]regionPart, error) {
	id, ok := versionsEpisode(v.query)
	if !ok {
		return nil, nil
	}
	q, err := v.Queue(ctx)
	if err != nil {
		return nil, err
	}
	for i := range q {
		e := &q[i]
		if e.EpisodeID == id && (e.State == manager.QueueDownloading || e.State == manager.QueuePausing) {
			return []regionPart{{versionProgressID(e.CandidateID), progressCell(e)}}, nil
		}
	}
	return nil, nil
}

// versionProgressID is the element a version's progress renders into. It isn't the queue
// row's progress cell, whose id the page behind the dialog already uses.
func versionProgressID(candidateID int64) string {
	return "vprog-" + strconv.FormatInt(candidateID, 10)
}

// versionsView is what the dialog's templates render from: the manager's answer, with each
// version's display worked out.
type versionsView struct {
	ID       int64
	SeriesID int64
	Series   string
	Code     string
	Title    string
	State    manager.EpisodeState
	Now      time.Time
	Rows     []versionRow
	// Hidden is how many versions wait behind "Show more": those that can't be had.
	Hidden int
	// Possible is how many are possible matches the user hasn't chosen, and Refused how many
	// the series refuses that the user hasn't chosen. Each has a section of its own between
	// the usable versions and the hidden ones.
	Possible int
	Refused  int
	Pinned   bool
	// CanSkip says there's another version for Try another to take.
	CanSkip   bool
	Searching bool
	// Queue is the episode's queue entry, which a downloading version shows the progress of.
	Queue *manager.QueueEntry
	// LastSearched is when the episode was last searched for, zero if never.
	LastSearched time.Time
}

// versionRow is one version, ready to render.
type versionRow struct {
	ID      int64
	Name    string
	Size    string
	Rank    int
	Status  versionStatus
	Detail  scoreView
	Version manager.Version
	Confirm useConfirm
	// Download says the version is being downloaded, here or in another process.
	Download bool
}

// Elsewhere says another Stagehand process is downloading the episode.
func (v versionsView) Elsewhere() bool {
	return v.Queue != nil && v.Queue.State == manager.QueueElsewhere
}

// Usable is how many versions are listed by default: those that can be had.
func (v versionsView) Usable() int {
	return len(v.Rows) - v.Possible - v.Refused - v.Hidden
}

// HasCurrent says the episode has a version it will take or is taking.
func (v versionsView) HasCurrent() bool {
	for _, r := range v.Rows {
		if r.Version.Current {
			return true
		}
	}
	return false
}

func newVersionsView(ev *manager.EpisodeVersions) versionsView {
	f := ev.Facts
	v := versionsView{
		ID: f.Episode.ID, SeriesID: f.Episode.SeriesID, Series: f.Series, Code: displayCode(f), Title: f.Episode.Name, State: ev.State,
		Now: ev.Shared.Now, Pinned: ev.Pinned, CanSkip: ev.CanSkip, Searching: ev.Searching, Queue: f.Queue,
		LastSearched: f.LastSearched,
	}
	for _, x := range ev.Versions {
		r := versionRow{ID: x.ID, Name: x.Filename, Size: formatSize(x.Size), Rank: x.Rank, Status: statusOf(x),
			Detail: scoreOf(x.Candidate), Version: x, Confirm: confirmFor(ev, x), Download: x.Disposition == tv.DispositionActive}
		switch {
		case r.Status.Possible:
			v.Possible++
		case r.Status.Refused:
			v.Refused++
		case !r.Status.Usable:
			v.Hidden++
		}
		v.Rows = append(v.Rows, r)
	}
	return v
}

// versionStatus is what's become of a version, in a few words.
type versionStatus struct {
	Label string
	// Detail adds to the label, such as why a version was rejected.
	Detail string
	// Tone is the classes that colour the label's badge.
	Tone string
	// Usable says the version belongs in the list shown by default: it's being taken, is the
	// file you have, or could be taken. The rest wait behind "Show more", except possible
	// matches.
	Usable bool
	// Possible says it's a possible match that could be had if the user chose it, and Refused
	// one the series refuses that could, which the dialog lists in sections of their own. One
	// that's both is a possible match.
	Possible bool
	Refused  bool
}

// currentTone marks the version the episode will take. It's the accent colour, since "current"
// isn't a state an episode shows on its own.
const currentTone = "bg-primary/15 text-primary"

// statusOf maps a version's disposition, and what's known about it beyond that, to the label
// the dialog shows. It's the one place that decides how a version is described, as familyOf is
// for episodes. The checks run in the order the store buckets candidates in, so that a
// version that's several things at once (excluded and unavailable) is labelled the same way
// its episode's counts are.
func statusOf(v manager.Version) versionStatus {
	c := v.Candidate
	switch {
	case c.Disposition == tv.DispositionActive:
		return versionStatus{Label: "Downloading", Tone: familyTone(familyActive), Usable: true}
	case v.HaveFile:
		detail := "the file you have"
		if c.Disposition == tv.DispositionExcluded {
			detail += ", until its replacement arrives"
		}
		return versionStatus{Label: "Downloaded", Detail: detail, Tone: familyTone(familyDone), Usable: true}
	case v.Current:
		s := versionStatus{Label: "Current", Tone: currentTone, Usable: true}
		if c.Disposition == tv.DispositionFailed {
			s.Detail = failedPhrase(c)
		}
		return s
	case c.Disposition == tv.DispositionExcluded:
		return versionStatus{Label: "Rejected by you", Detail: c.Reason, Tone: familyTone(familyInert)}
	case c.Disposition == tv.DispositionRejected:
		return versionStatus{Label: "Rejected by verification", Detail: c.Reason, Tone: familyTone(familyFailed)}
	case c.Disposition == tv.DispositionSuperseded:
		return versionStatus{Label: "Replaced", Detail: "a newer download took its place", Tone: familyTone(familyInert)}
	case c.Disposition == tv.DispositionRetrieved:
		return versionStatus{Label: "Downloaded before", Tone: familyTone(familyInert)}
	case v.Exhausted:
		return versionStatus{Label: "Failed", Detail: failedPhrase(c), Tone: familyTone(familyFailed)}
	case c.Disqualified:
		return versionStatus{Label: "Disqualified", Detail: disqualifiedWhy(c), Tone: familyTone(familyInert)}
	case !c.Available:
		return versionStatus{Label: "Unavailable", Detail: "no longer offered", Tone: familyTone(familyInert)}
	case c.Possible && !c.Pinned:
		// Before failed, which would say it'll be tried again: it won't be, unless chosen.
		return versionStatus{Label: "Possible match", Detail: possibleWhy(c), Tone: familyTone(familyWaiting),
			Possible: true}
	case c.Refused != "" && !c.Pinned:
		return versionStatus{Label: "Not accepted", Detail: c.Refused, Tone: familyTone(familyWaiting), Refused: true}
	case c.Disposition == tv.DispositionFailed:
		return versionStatus{Label: "Failed", Detail: failedPhrase(c) + ", will try again", Tone: familyTone(familyFailed), Usable: true}
	}
	return versionStatus{Label: "Available", Tone: familyTone(familyWaiting), Usable: true}
}

// failedPhrase says how many times a version failed, and why the last time.
func failedPhrase(c *tv.Candidate) string {
	s := "failed " + plural(c.Attempts, "time", "times")
	if c.Attempts == 1 {
		s = "failed once"
	}
	if c.Reason != "" {
		s += ": " + c.Reason
	}
	return s
}

// possibleWhy says why a version is only a possible match, as "extra words between the title
// and the code: der zeitenlaeufer".
func possibleWhy(c *tv.Candidate) string {
	s, _ := scoreDetail(c)
	return s.PossibleWhy()
}

// disqualifiedWhy is the reason scoring gave for never taking a version.
func disqualifiedWhy(c *tv.Candidate) string {
	if s, ok := scoreDetail(c); ok && s.Disqualified != "" {
		return s.Disqualified
	}
	return ""
}

// scoreDetail decodes a candidate's stored score. A candidate saved without one, or with one
// this version can't read, has none, and the dialog shows what it has.
func scoreDetail(c *tv.Candidate) (search.Score, bool) {
	var s search.Score
	if len(c.ScoreDetail) == 0 || json.Unmarshal(c.ScoreDetail, &s) != nil {
		return s, false
	}
	return s, true
}

// scoreView is a version's score as the dialog shows it: the resolution and audio in the row,
// and the full breakdown behind the disclosure.
type scoreView struct {
	Resolution   string
	DynamicRange string
	Audio        string
	Parts        []scorePart
}

// scorePart is one line of the breakdown.
type scorePart struct{ Label, Value string }

// scoreOf decodes the parts of a candidate's score the dialog shows. The parts follow the
// order scoring compares them in, so reading down the list is reading down what decides a
// ranking. The packed score itself is left out: it's a number that means nothing to a person,
// and the order of the rows already says which version is best.
func scoreOf(c *tv.Candidate) scoreView {
	s, ok := scoreDetail(c)
	if !ok {
		return scoreView{Resolution: "–", DynamicRange: "–", Audio: "–"}
	}
	v := scoreView{Resolution: s.ResolutionName.String(), DynamicRange: s.DynamicRangeText(), Audio: audioText(s)}
	if s.ResolutionName == search.ResSD {
		v.Resolution = "SD"
	}
	yes := func(b bool) string {
		if b {
			return "yes"
		}
		return "no"
	}
	// The title comes first, as it does in the ranking: a possible match ranks below every
	// exact one.
	if s.Strict {
		v.Parts = append(v.Parts, scorePart{"Title", "matches the series exactly"})
	} else {
		v.Parts = append(v.Parts, scorePart{"Title", "possible match: " + s.PossibleWhy()})
	}
	if s.SingleEpisode {
		v.Parts = append(v.Parts, scorePart{"Episodes", "one in the file"})
	} else {
		v.Parts = append(v.Parts, scorePart{"Episodes", "several in one file"})
	}
	match := "post subject"
	if s.FilenameMatch {
		match = "file name"
	}
	v.Parts = append(v.Parts,
		scorePart{"Matched by", match},
		scorePart{"Container", orDash(s.Ext)},
		scorePart{"Size suits the resolution", yes(s.InBand)},
		scorePart{"Resolution", s.ResolutionPlace()},
		scorePart{"Dynamic range", s.DynamicRangePlace()},
		scorePart{"Audio", v.Audio},
		scorePart{"Codec tags", orDash(s.Video) + " + " + orDash(s.Audio)},
		scorePart{"Release tag", orDash(s.ModifierName)},
		scorePart{"Size", fmt.Sprintf("%.1f MB/min, ideal %g", s.MBPerMin, s.Ideal)},
	)
	if !c.PostedAt.IsZero() {
		v.Parts = append(v.Parts, scorePart{"Posted", c.PostedAt.Local().Format(dateLayout)})
	}
	if s.Disqualified != "" {
		v.Parts = append(v.Parts, scorePart{"Disqualified", s.Disqualified})
	}
	if s.Refused != "" {
		v.Parts = append(v.Parts, scorePart{"Not accepted", s.Refused})
	}
	return v
}

func orDash(s string) string {
	if s == "" {
		return "–"
	}
	return s
}

// audioText is a version's audio in a few words: its codec tag and its language. An untagged
// release is taken to be in the original language, which is what scoring assumes of it.
func audioText(s search.Score) string {
	lang := s.LanguageTag
	if lang == "" {
		lang = "original"
	}
	if s.Audio == "" {
		return lang
	}
	return s.Audio + ", " + lang
}

// useConfirm is what choosing a version asks first, when it costs something: it replaces a
// file that's there, or stops a download in progress. Choosing in any other case needs no
// question, and Question is empty.
type useConfirm struct {
	Question, Text, Label string
}

func confirmFor(ev *manager.EpisodeVersions, v manager.Version) useConfirm {
	var downloading, haveFile bool
	for _, x := range ev.Versions {
		downloading = downloading || x.Disposition == tv.DispositionActive
		haveFile = haveFile || x.HaveFile
	}
	// Choosing a possible match, or a version the series refuses, is always asked, saying why
	// it isn't taken on its own, since the user is overruling the title check or the series'
	// settings. A version that's both says both. What it costs besides follows.
	if v.NeedsChoice() && !v.Pinned {
		s, _ := scoreDetail(v.Candidate)
		var c useConfirm
		if v.Possible {
			c = useConfirm{"Download a possible match?", "The name has " + s.PossibleWhy() + ".", "Download anyway"}
		} else {
			c = useConfirm{"Download a version this series doesn't accept?", "", "Download anyway"}
		}
		if what := s.RefusedWhat(); v.Refused != "" && what != "" {
			c.Text = strings.TrimSpace(c.Text + " This is " + what + ", which this series doesn't accept.")
		} else if v.Refused != "" {
			c.Text = strings.TrimSpace(c.Text + " This series doesn't accept it: " + v.Refused + ".")
		}
		switch {
		case downloading:
			c.Text += " The download in progress stops and its partial file is discarded."
		case haveFile:
			c.Text += " It replaces the file you have once it has verified."
		}
		c.Text += " Download it anyway?"
		return c
	}
	switch {
	case downloading && haveFile:
		return useConfirm{"Use this version instead?", "The download in progress stops and its partial file is discarded. " +
			"This version downloads next, and replaces the file you have once it has verified.", "Use this version"}
	case downloading:
		return useConfirm{"Use this version instead?", "The download in progress stops and its partial file is discarded. " +
			"This version takes its place in the queue.", "Use this version"}
	case haveFile:
		return useConfirm{"Replace the file you have?", "This version downloads, and replaces the file you have " +
			"once it has verified. Until then the file stays.", "Replace"}
	}
	return useConfirm{}
}

// pathID reads an id from the request's path.
func pathID(r *http.Request, name string) (int64, error) {
	id, err := strconv.ParseInt(r.PathValue(name), 10, 64)
	if err != nil || id <= 0 {
		return 0, badRequestError{"not an id: " + r.PathValue(name)}
	}
	return id, nil
}

// streamURL is the live stream URL for the page a request came from, with the versions
// dialog open for the episode, or closed when episodeID is zero. The page is whichever one
// htmx says it's on, so the dialog needs no knowledge of the page that opens it.
func (w *Web) streamURL(ctx context.Context, r *http.Request, episodeID int64) string {
	path, q := "/", url.Values{}
	if u, err := url.Parse(r.Header.Get("HX-Current-URL")); err == nil {
		q = u.Query()
		if p, ok := strings.CutPrefix(u.Path, w.base); ok && strings.HasPrefix(p, "/") {
			path = p
		}
	}
	return liveURLWith(ctx, path, q, episodeID)
}

// handleVersions answers a button that opens the dialog: the dialog's content for the
// episode, and a stream connection that keeps it current. The script that sent the request
// opens the dialog once this has been swapped in.
func (w *Web) handleVersions(rw http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, "id")
	if err != nil {
		actionError(rw, "Couldn't show the versions", err)
		return
	}
	ev, err := w.manager.Versions(r.Context(), id)
	if err != nil {
		actionError(rw, "Couldn't show the versions", err)
		return
	}
	log.Debug("versions dialog opened", "episode_id", id, "versions", len(ev.Versions))
	ctx := withBase(r.Context(), w.base)
	rw.Header().Set("Content-Type", "text/html; charset=utf-8")
	rw.Header().Set("Cache-Control", "no-store")
	// Replaced whole, not morphed, so nothing of the last episode shown (which of its rows
	// were open, say) carries over.
	partial("#versions-body", "innerHTML").Render(templ.WithChildren(ctx, versionsContent(newVersionsView(ev))), rw)
	partial("#live", "outerHTML").Render(templ.WithChildren(ctx, liveConnection(w.streamURL(ctx, r, id))), rw)
}

// handleVersionsClosed answers the dialog closing: the page's stream goes back to the
// regions the page itself shows.
func (w *Web) handleVersionsClosed(rw http.ResponseWriter, r *http.Request) {
	ctx := withBase(r.Context(), w.base)
	rw.Header().Set("Content-Type", "text/html; charset=utf-8")
	rw.Header().Set("Cache-Control", "no-store")
	partial("#live", "outerHTML").Render(templ.WithChildren(ctx, liveConnection(w.streamURL(ctx, r, 0))), rw)
}

// handleUseVersion makes a version the one its episode takes. The episode's confirmations
// are the page's, so by the time this runs the user has agreed to what it does.
func (w *Web) handleUseVersion(rw http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, "id")
	if err == nil {
		log.Info("use version from the web UI", "candidate_id", id)
		_, err = w.manager.ChooseCandidate(r.Context(), id)
	}
	if err != nil {
		actionError(rw, "Couldn't use that version", err)
		return
	}
	rw.WriteHeader(http.StatusNoContent)
}

// handleSkipVersion has the episode take the next best version in place of its current one.
func (w *Web) handleSkipVersion(rw http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, "id")
	if err == nil {
		log.Info("try another version from the web UI", "episode_id", id)
		_, err = w.manager.SkipCandidate(r.Context(), id)
	}
	if err != nil {
		actionError(rw, "Couldn't try another version", err)
		return
	}
	rw.WriteHeader(http.StatusNoContent)
}

// handleUnchooseVersion returns the episode to choosing by score.
func (w *Web) handleUnchooseVersion(rw http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, "id")
	if err == nil {
		log.Info("back to automatic from the web UI", "episode_id", id)
		err = w.manager.Unchoose(r.Context(), id)
	}
	if err != nil {
		actionError(rw, "Couldn't go back to automatic", err)
		return
	}
	rw.WriteHeader(http.StatusNoContent)
}

// searchFailureWait bounds how long a request for a search waits to hear it failed. A search
// that can't start (no searcher enabled) fails within a moment, and then the request can say
// so. Anything slower is shown as a toast, when it ends.
const searchFailureWait = 300 * time.Millisecond

// handleSearchVersions searches for the episode again, saving what it finds, whatever
// searchers.results_ttl says. It answers with the dialog's footer, busy, so the button never
// looks idle between the click and the search's own event. When the search ends the dialog
// refreshes by itself, from the task event.
func (w *Web) handleSearchVersions(rw http.ResponseWriter, r *http.Request) {
	id, err := pathID(r, "id")
	var ev *manager.EpisodeVersions
	if err == nil {
		ev, err = w.manager.Versions(r.Context(), id)
	}
	if err != nil {
		actionError(rw, "Couldn't search again", err)
		return
	}
	log.Info("search again from the web UI", "episode_id", id)
	fut := w.manager.Search(manager.SearchRequest{SeriesID: ev.Facts.Episode.SeriesID, EpisodeIDs: []int64{id}, Save: true})
	select {
	case <-fut.Finished():
		if _, err := fut.Value(r.Context()); err != nil {
			actionError(rw, "Couldn't search again", err)
			return
		}
	case <-time.After(searchFailureWait):
		// A search that fails later has nobody waiting for its answer, so it says so itself.
		go w.toastSearchFailure(fut, events.AudienceFrom(r.Context()), ev.Facts.Series+" "+displayCode(ev.Facts))
	case <-r.Context().Done():
		return
	}
	ev, err = w.manager.Versions(r.Context(), id)
	if err != nil {
		actionError(rw, "Couldn't search again", err)
		return
	}
	ctx := withBase(r.Context(), w.base)
	rw.Header().Set("Content-Type", "text/html; charset=utf-8")
	rw.Header().Set("Cache-Control", "no-store")
	partial("#versions-footer", "innerMorph").Render(templ.WithChildren(ctx, versionsFooter(newVersionsView(ev))), rw)
}

// toastSearchFailure tells the tab that asked for a search that it failed, once it has. tab
// is read from the request before it ends, since this outlives it.
func (w *Web) toastSearchFailure(fut *task.Future[manager.SearchResult], tab, what string) {
	_, err := fut.Value(context.Background())
	if err == nil || errors.Is(err, context.Canceled) {
		return
	}
	log.Info("search from the web UI failed", "episode", what, "error", err)
	if tab == "" {
		return
	}
	w.manager.Events().Publish(events.Event{Topic: events.TopicToast, Toast: &events.Toast{
		Type: events.ToastError, Title: "Search for " + what + " failed", Description: err.Error(), Audience: tab,
	}})
}

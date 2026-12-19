package web

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/a-h/templ"

	"go.urandom.ca/stagehand/internal/events"
	"go.urandom.ca/stagehand/internal/library"
	"go.urandom.ca/stagehand/internal/log"
	"go.urandom.ca/stagehand/internal/manager"
	"go.urandom.ca/stagehand/internal/provider"
	"go.urandom.ca/stagehand/internal/store"
	"go.urandom.ca/stagehand/internal/task"
	"go.urandom.ca/stagehand/internal/tv"
)

// The Add series page: search the providers, look over a result, choose how to subscribe, and
// watch it happen. Searching and looking over a result are requests that answer with a
// fragment. Adding is a task, so it answers at once and the page follows the task through its
// live stream, which carries the series being added in its query (addParam).

func init() {
	// Both follow a task, and a task event is when they most want to change. The progress
	// interval backs that up for the messages in between, which no event announces.
	pageRegions["/library/add"] = []region{
		{id: "add-status", topics: []events.Topic{events.TopicTask}, progress: true, render: renderAddStatus,
			reports: addReports},
		{id: "add-submit", topics: []events.Topic{events.TopicTask}, progress: true, parts: renderAddSubmit},
		{id: "add-defaults", topics: []events.Topic{events.TopicSettings}, accepts: defaultsChanged, render: renderAddDefaults},
	}
}

// defaultsChanged says whether a settings event is about the defaults a new series starts from.
func defaultsChanged(ev events.Event) bool {
	return ev.Setting == "" || slices.Contains(rangeKeys, ev.Setting)
}

// renderAddDefaults is the defaults as they stand now, for a form that's open to follow.
func renderAddDefaults(ctx context.Context, v *view) (templ.Component, error) {
	return addDefaultsMarker(v.m.RangeDefaults(ctx)), nil
}

// addReports is the add the page follows. The page says it's done by moving on to the new
// series with the "Added" toast in hand, so the toast the add announces would be a second one.
// A tab that left the add page before the add ended isn't following it, and gets that toast.
func addReports(v *view) string {
	if _, a := v.addAttempt(); a != nil {
		return a.future.ID()
	}
	return ""
}

// addParam is the live stream's query parameter naming the series being added, as
// provider:id. While it's there, the stream shows how that add is going.
const addParam = "add"

// addKey names a series on a provider.
func addKey(provider, id string) string { return provider + ":" + id }

// addSubmitID is the element the submit button of the form for a series renders into. Its
// name is made of the key, so that a stream following one add never changes the button of a
// different series' form, and it's safe in a selector, which "provider:id" isn't.
func addSubmitID(key string) string {
	return "add-submit-" + strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' {
			return r
		}
		return '-'
	}, key)
}

// providerLabel is how a provider is named to people.
func providerLabel(name string) string { return provider.Label(name) }

// addAttempt is one series being added, or just added, as the page following it sees it.
type addAttempt struct {
	future *task.Future[int64]

	mu      sync.Mutex
	message string
	at      time.Time
}

// Message is what the operation last said it was doing.
func (a *addAttempt) Message() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.message
}

// result reports how the add ended, or that it hasn't yet.
func (a *addAttempt) result() (done bool, id int64, err error) {
	select {
	case <-a.future.Finished():
		id, err = a.future.Value(context.Background())
		return true, id, err
	default:
		return false, 0, nil
	}
}

// watch follows the operation's progress, which no event on the bus carries.
func (a *addAttempt) watch() {
	sub := a.future.Subscribe()
	defer sub.Close()
	for ev := range sub.Events() {
		if ev.Type != task.Progress || ev.Message == "" {
			continue
		}
		a.mu.Lock()
		a.message = ev.Message
		a.mu.Unlock()
	}
}

// addTracker remembers the adds that pages are following, by the series' key. The operation's
// handle goes when it ends, but a page that asks after the end still wants to know how it went,
// and the error most of all.
type addTracker struct {
	mu      sync.Mutex
	attempt map[string]*addAttempt
}

func newAddTracker() *addTracker { return &addTracker{attempt: map[string]*addAttempt{}} }

// addKeep is how long a finished add is remembered. A page follows one for as long as it's
// open, so this only needs to outlast the redirect or the user reading the error.
const addKeep = 15 * time.Minute

// track starts following an add. An add already followed (the same operation, joined by
// another request) isn't followed twice.
func (t *addTracker) track(key string, f *task.Future[int64]) *addAttempt {
	t.mu.Lock()
	defer t.mu.Unlock()
	for k, a := range t.attempt {
		if done, _, _ := a.result(); done && time.Since(a.at) > addKeep {
			delete(t.attempt, k)
		}
	}
	if a := t.attempt[key]; a != nil && a.future.Handle == f.Handle {
		return a
	}
	a := &addAttempt{future: f, message: "Starting", at: time.Now()}
	t.attempt[key] = a
	go a.watch()
	return a
}

func (t *addTracker) lookup(key string) *addAttempt {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.attempt[key]
}

func (v *view) addAttempt() (key string, a *addAttempt) {
	key = v.query.Get(addParam)
	if key == "" || v.adds == nil {
		return key, nil
	}
	return key, v.adds.lookup(key)
}

func renderAddStatus(ctx context.Context, v *view) (templ.Component, error) {
	_, a := v.addAttempt()
	if a == nil {
		return addStatusIdle(), nil
	}
	done, id, err := a.result()
	switch {
	case !done:
		return addStatusRunning(a.Message()), nil
	case err != nil:
		return addStatusFailed(err), nil
	}
	return addStatusDone(id, v.m.AddedTitle(id)), nil
}

// renderAddSubmit renders the submit button of the form for the series being added, busy while
// the add runs and after it has succeeded, since the page is on its way elsewhere.
func renderAddSubmit(ctx context.Context, v *view) ([]regionPart, error) {
	key, a := v.addAttempt()
	if key == "" {
		return nil, nil
	}
	busy := false
	if a != nil {
		done, _, err := a.result()
		busy = !done || err == nil
	}
	return []regionPart{{addSubmitID(key), addSubmitButton(busy)}}, nil
}

func (w *Web) handleAddPage(rw http.ResponseWriter, r *http.Request) {
	v := newView(w.manager, r.URL.Query())
	v.adds = w.adds
	content := map[string]templ.Component{}
	for _, rg := range pageRegions["/library/add"] {
		var c templ.Component
		var err error
		if rg.render != nil {
			c, err = rg.render(r.Context(), v)
		}
		if err != nil {
			log.Info("couldn't render the add series page", "region", rg.id, "error", err)
			c = regionError()
		}
		content[rg.id] = c
	}
	w.render(rw, r, http.StatusOK, addPage(page{Title: "Add series", Section: sectionLibrary}, content))
}

// fragment starts an answer that's HTML for the page to put somewhere with partials.
func fragment(rw http.ResponseWriter) {
	rw.Header().Set("Content-Type", "text/html; charset=utf-8")
	rw.Header().Set("Cache-Control", "no-store")
}

// handleAddSearch searches the providers and answers with the results for the page's list.
func (w *Web) handleAddSearch(rw http.ResponseWriter, r *http.Request) {
	query := strings.TrimSpace(r.PostFormValue("q"))
	ctx := withBase(r.Context(), w.base)
	if query == "" {
		fragment(rw)
		partial("#add-results", "innerHTML").Render(templ.WithChildren(ctx, addResultsHint("Type a series name to search for.")), rw)
		return
	}
	log.Info("provider search from the web UI", "query", query)
	found, err := w.manager.SearchProviders(r.Context(), query)
	if err != nil {
		actionError(rw, "Couldn't search", err)
		return
	}
	fragment(rw)
	partial("#add-results", "innerHTML").Render(templ.WithChildren(ctx, addResults(query, found)), rw)
}

// seriesRef reads the provider and id a request names a series by.
func seriesRef(r *http.Request, values url.Values) (provider, id string, err error) {
	provider, id = strings.TrimSpace(values.Get("provider")), strings.TrimSpace(values.Get("id"))
	if provider == "" || id == "" {
		return "", "", badRequestError{"a provider and an id are needed"}
	}
	return provider, id, nil
}

// handleAddPreview answers with the details of a search result, and the form for adding it.
func (w *Web) handleAddPreview(rw http.ResponseWriter, r *http.Request) {
	provider, id, err := seriesRef(r, r.URL.Query())
	var p *manager.SeriesPreview
	if err == nil {
		p, err = w.manager.PreviewSeries(r.Context(), provider, id)
	}
	if err != nil {
		actionError(rw, "Couldn't look up the series", err)
		return
	}
	ctx := withBase(r.Context(), w.base)
	fragment(rw)
	partial("#add-detail", "innerHTML").Render(templ.WithChildren(ctx, addDetail(p, newAddForm(p))), rw)
}

// handleAddRange answers with a series' resolutions and dynamic range as a new subscription
// would have them now: the defaults, adjusted for the series. The form asks when the defaults
// change under boxes the user hasn't touched, so they follow the change.
func (w *Web) handleAddRange(rw http.ResponseWriter, r *http.Request) {
	provider, id, err := seriesRef(r, r.URL.Query())
	var p *manager.SeriesPreview
	if err == nil {
		p, err = w.manager.PreviewSeries(r.Context(), provider, id)
	}
	if err != nil {
		actionError(rw, "Couldn't look up the series", err)
		return
	}
	ctx := withBase(r.Context(), w.base)
	fragment(rw)
	partial("#add-range", "outerMorph").Render(templ.WithChildren(ctx, addRangeBlock(newAddForm(p))), rw)
}

// handleAddBanner serves the banner of a series that isn't subscribed to yet. The page's
// image points here, and never at a provider.
func (w *Web) handleAddBanner(rw http.ResponseWriter, r *http.Request) {
	provider, id, err := seriesRef(r, r.URL.Query())
	if err != nil {
		http.Error(rw, err.Error(), http.StatusBadRequest)
		return
	}
	data, err := w.manager.PreviewBanner(r.Context(), provider, id)
	switch {
	case errors.Is(err, library.ErrNoBanner), errors.Is(err, manager.ErrInvalid):
		rw.Header().Set("Cache-Control", missingImageMaxAge)
		http.NotFound(rw, r)
	case err != nil:
		// A provider that couldn't be asked is no reason to remember there's no banner.
		log.Info("couldn't fetch a banner to preview", "provider", provider, "id", id, "error", err)
		rw.Header().Set("Cache-Control", "no-store")
		http.Error(rw, "couldn't fetch the banner", http.StatusBadGateway)
	default:
		serveImage(rw, r, &store.SeriesImage{Kind: store.ImageBanner, Data: data, FetchedAt: time.Now()})
	}
}

// addForm is the options for subscribing, as the form has them: the text a person entered, so
// a form that comes back with an error says what they typed, not what we made of it.
type addForm struct {
	Provider, ID string
	Catalogue    string
	// Resolutions and DynamicRange are the boxes checked in each row.
	Resolutions  []string
	DynamicRange []string
	// RangeRule says what the preview changed from the user's defaults for this series, and
	// why. Like Auto, it's only read back to say so again.
	RangeRule string
	// Saved is the user's defaults as they are saved, which the boxes are compared with to
	// say whether Make these my defaults has anything to do.
	Saved      library.UserRange
	Identifier string
	Audio      string
	// Auto is the identifier "automatic" means for this series, as the preview worked it out.
	// The page only reads it back to say so again beside a field that came back with an error.
	Auto string
	// DefaultAudio is what an empty audio field means.
	DefaultAudio string
	// Errors holds a message for each field that was refused, by the field's name.
	Errors map[string]string
}

// newAddForm is the form for a series, with the options the command line would use.
func newAddForm(p *manager.SeriesPreview) addForm {
	return addForm{Provider: p.Provider, ID: p.ID, Catalogue: string(library.CatalogueNone),
		Resolutions: rangeValues(p.Range.Resolutions), DynamicRange: rangeValues(p.Range.DynamicRange), RangeRule: p.Range.Rule,
		Saved: p.Defaults,
		Auto:  string(p.Identifier), DefaultAudio: strings.Join(p.DefaultAudio, ", ")}
}

func addFormFrom(values url.Values) addForm {
	return addForm{
		Provider: strings.TrimSpace(values.Get("provider")), ID: strings.TrimSpace(values.Get("id")),
		Catalogue: values.Get("catalogue"), Resolutions: nonEmpty(values["resolutions"]),
		DynamicRange: nonEmpty(values["dynamic_range"]), RangeRule: values.Get("range_rule"), Identifier: values.Get("identifier"),
		Audio: joinAudio(values["audio"]), Auto: values.Get("auto"), DefaultAudio: values.Get("default_audio"),
	}
}

// nonEmpty is the values that aren't blank, which drops the hidden one a row of boxes sends.
func nonEmpty(values []string) []string {
	var out []string
	for _, v := range values {
		if v = strings.TrimSpace(v); v != "" {
			out = append(out, v)
		}
	}
	return out
}

// request turns the form into what the library adds a series by, or says what's wrong with
// each field that isn't right. The parsers are the command line's, so the two accept the same
// things.
func (f *addForm) request() (library.AddRequest, bool) {
	f.Errors = map[string]string{}
	fail := func(field string, err error) {
		f.Errors[field] = strings.TrimPrefix(err.Error(), "tv: ")
	}
	req := library.AddRequest{Provider: f.Provider, ID: f.ID, Subscription: tv.Subscription{WarnConflicts: true}}
	var err error
	if req.Catalogue, err = library.ParseCatalogue(f.Catalogue); err != nil {
		fail("catalogue", err)
	}
	if req.Subscription.Resolutions, err = tv.ParseResolutions(strings.Join(f.Resolutions, ",")); err != nil {
		fail("resolutions", err)
	}
	if req.Subscription.DynamicRange, err = tv.ParseDynamicRanges(strings.Join(f.DynamicRange, ",")); err != nil {
		fail("dynamic_range", err)
	}
	// Empty is automatic, which the library decides from the series' genres.
	if strings.TrimSpace(f.Identifier) != "" {
		if req.Subscription.Identifier, err = tv.ParseIdentifier(f.Identifier); err != nil {
			fail("identifier", err)
		}
	}
	if req.Subscription.Audio, err = tv.ParseAudio(f.Audio); err != nil {
		fail("audio", err)
	}
	return req, len(f.Errors) == 0
}

// handleAdd subscribes to a series. Options that don't make sense come back as 422 with the
// form, a message beside each field. Otherwise the add starts and the answer is the page
// following it: the button busy, the status, and a live stream carrying the add.
func (w *Web) handleAdd(rw http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		actionError(rw, "Couldn't add the series", badRequestError{"couldn't read the form: " + err.Error()})
		return
	}
	form := addFormFrom(r.PostForm)
	if form.Provider == "" || form.ID == "" {
		actionError(rw, "Couldn't add the series", badRequestError{"a provider and an id are needed"})
		return
	}
	ctx := withBase(r.Context(), w.base)
	req, ok := form.request()
	if !ok {
		form.Saved = w.manager.RangeDefaults(r.Context())
		log.Debug("add series refused", "provider", form.Provider, "id", form.ID, "errors", form.Errors)
		fragment(rw)
		rw.WriteHeader(http.StatusUnprocessableEntity)
		partial("#add-form", "outerHTML").Render(templ.WithChildren(ctx, addFormFields(form)), rw)
		return
	}

	log.Info("add series from the web UI", "provider", req.Provider, "id", req.ID, "catalogue", req.Catalogue,
		"resolutions", req.Subscription.Resolutions.String(), "dynamic_range", req.Subscription.DynamicRange.String())
	fut, err := w.manager.AddSeries(r.Context(), req)
	if err != nil {
		actionError(rw, "Couldn't add the series", err)
		return
	}
	key := addKey(req.Provider, req.ID)
	a := w.adds.track(key, fut)

	// The stream follows this add from now on, in whichever state the page is.
	q := url.Values{}
	if u, err := url.Parse(r.Header.Get("HX-Current-URL")); err == nil {
		q = u.Query()
	}
	q.Set(addParam, key)
	fragment(rw)
	partial("#"+addSubmitID(key), "innerMorph").Render(templ.WithChildren(ctx, addSubmitButton(true)), rw)
	partial("#add-status", "innerMorph").Render(templ.WithChildren(ctx, addStatusRunning(a.Message())), rw)
	partial("#live", "outerHTML").Render(templ.WithChildren(ctx, liveConnection(liveURLFor(ctx, "/library/add", q))), rw)
}

// sameRange says whether the boxes checked are the user's saved defaults. The boxes can't
// say which comes first, so the order doesn't count.
func sameRange[T ~string](checked []string, saved []T) bool {
	if len(checked) != len(saved) {
		return false
	}
	for _, s := range saved {
		if !slices.Contains(checked, string(s)) {
			return false
		}
	}
	return true
}

// defaultsSaved says whether the form's boxes are already what a new series starts from.
func (f addForm) defaultsSaved() bool {
	return sameRange(f.Resolutions, f.Saved.Resolutions) && sameRange(f.DynamicRange, f.Saved.DynamicRange)
}

// handleSaveRangeDefaults saves the form's resolutions and dynamic range as what a new series
// starts from. The answer replaces the button with the line saying they are now, which holds
// until the boxes change, and carries the toast, so it shows in the tab that asked and no other.
func (w *Web) handleSaveRangeDefaults(rw http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		actionError(rw, "Couldn't save the defaults", badRequestError{"couldn't read the form: " + err.Error()})
		return
	}
	rs, err := tv.ParseResolutions(strings.Join(nonEmpty(r.PostForm["resolutions"]), ","))
	var ds tv.DynamicRanges
	if err == nil {
		ds, err = tv.ParseDynamicRanges(strings.Join(nonEmpty(r.PostForm["dynamic_range"]), ","))
	}
	if err != nil {
		actionError(rw, "Couldn't save the defaults", badRequestError{strings.TrimPrefix(err.Error(), "tv: ")})
		return
	}
	if err := w.manager.SaveRangeDefaults(r.Context(), rs, ds); err != nil {
		actionError(rw, "Couldn't save the defaults", err)
		return
	}
	ctx := withBase(r.Context(), w.base)
	fragment(rw)
	partial("#"+rangeDefaultsID, "outerHTML").Render(templ.WithChildren(ctx,
		rangeDefaults(library.UserRange{Resolutions: rs, DynamicRange: ds}, true)), rw)
	partial("#toast-sink", "beforeend").Render(templ.WithChildren(ctx,
		toastMarker(events.Toast{Type: events.ToastSuccess, Title: "Defaults saved"})), rw)
}

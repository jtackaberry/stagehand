// Package web is the browser UI: its routes, handlers and templates. HTTP plumbing (listening,
// compression, request logging, the cross-site guard, static assets) belongs to the server
// package, which mounts this one.
package web

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"sync"
	"time"

	"github.com/a-h/templ"

	"go.urandom.ca/stagehand/assets"
	"go.urandom.ca/stagehand/internal/events"
	"go.urandom.ca/stagehand/internal/log"
	"go.urandom.ca/stagehand/internal/manager"
	"go.urandom.ca/stagehand/internal/notify"
)

// Web holds what the UI's handlers need.
type Web struct {
	manager *manager.Manager
	// base is the path prefix the UI is served under behind a reverse proxy, without a
	// trailing slash, or "" at the root.
	base     string
	progress *progressFeed
	// adds follows the series the UI is adding.
	adds *addTracker
	// clock tells the time to what depends on the date, so a test can move the date. Nil is
	// the real clock.
	clock func() time.Time
	// done is closed when the server shuts down, which ends the live update streams.
	done     chan struct{}
	shutdown sync.Once
}

// now is the time by the web UI's clock.
func (w *Web) now() time.Time {
	if w.clock != nil {
		return w.clock()
	}
	return time.Now()
}

// New returns the UI for m, served under base (such as "/stagehand", or "" for the root).
func New(m *manager.Manager, base string) *Web {
	return &Web{manager: m, base: base, progress: newProgressFeed(m), adds: newAddTracker(), done: make(chan struct{})}
}

// Shutdown ends the live update streams. A graceful HTTP shutdown waits for every response
// to finish, and a stream never would, so the server calls this as it begins shutting down.
func (w *Web) Shutdown() {
	w.shutdown.Do(func() { close(w.done) })
}

// Routes registers the UI's pages on mux. It claims "/" as a catch-all, so unknown paths get
// the UI's 404 page, and anything else the server serves needs a more specific pattern.
func (w *Web) Routes(mux *http.ServeMux) {
	handle := func(pattern string, h http.HandlerFunc) { mux.Handle(pattern, withTab(h)) }
	handle("GET /{$}", w.handleDownloads)
	handle("POST /check", w.handleCheck)
	handle("GET /queue", w.handleQueue)
	handle("POST /queue/cancel", w.action("Couldn't ignore", w.handleIgnore))
	handle("POST /queue/retry", w.action("Couldn't retry", w.handleRetry))
	handle("POST /queue/move", w.action("Couldn't move in the queue", w.handleMove))
	handle("POST /queue/resume", w.handleResume)
	handle("POST /episodes/delete", w.action("Couldn't delete", w.handleDelete))
	handle("GET /episodes/{id}/versions", w.handleVersions)
	handle("POST /episodes/{id}/versions/skip", w.handleSkipVersion)
	handle("POST /episodes/{id}/versions/unchoose", w.handleUnchooseVersion)
	handle("POST /episodes/{id}/versions/search", w.handleSearchVersions)
	handle("GET /versions/closed", w.handleVersionsClosed)
	handle("POST /candidates/{id}/use", w.handleUseVersion)
	handle("GET /library", w.handleLibrary)
	handle("GET /library/add", w.handleAddPage)
	handle("POST /library/add/search", w.handleAddSearch)
	handle("GET /library/add/preview", w.handleAddPreview)
	handle("GET /library/add/banner", w.handleAddBanner)
	handle("POST /library/add", w.handleAdd)
	handle("POST /library/add/defaults", w.handleSaveRangeDefaults)
	handle("GET /series/{id}", w.handleSeries)
	handle("POST /series/{id}/settings", w.handleSeriesSetting)
	handle("POST /series/{id}/settings/done", w.handleSeriesSettingsDone)
	handle("POST /series/{id}/provider", w.handleSeriesProvider)
	handle("POST /series/{id}/ordering", w.handleSeriesOrdering)
	handle("POST /series/{id}/refresh", w.handleSeriesRefresh)
	handle("POST /series/{id}/check", w.handleSeriesCheck)
	handle("POST /series/{id}/remove", w.handleSeriesRemove)
	handle("POST /series/{id}/search", w.action("Couldn't search again", w.handleSeriesSearch))
	handle("POST /episodes/status", w.action("Couldn't change what's wanted", w.handleEpisodeStatus))
	handle("GET /upcoming", w.handleUpcoming)
	handle("GET /settings", w.handleSettings)
	handle("POST /settings/test-toast", w.handleTestToast)
	handle("GET /settings/values", w.handleSettingsList)
	handle("GET /settings/values/{key}", w.handleSettingGet)
	handle("POST /settings/values/{key}", w.handleSettingSet)
	handle("POST /settings/values/{key}/reset", w.handleSettingReset)
	handle("GET /settings/tvdir", w.handleTVDirImpact)
	handle("GET /settings/export", w.handleSettingsExport)
	handle("POST /settings/naming/preview", w.handleNamingPreview)
	handle("POST /settings/test/{name}", w.handleSettingsTest)
	handle("GET /img/series/{id}/{kind}", w.handleSeriesImage)
	handle("GET /events", w.handleEvents)
	handle("GET /log", w.page(page{Title: "Log", Section: sectionLog}))
	handle("/", w.handleNotFound)
}

// page returns a handler for a page with nothing on it yet but its heading.
func (w *Web) page(p page) http.HandlerFunc {
	return func(rw http.ResponseWriter, r *http.Request) {
		w.render(rw, r, http.StatusOK, placeholderPage(p))
	}
}

func (w *Web) handleNotFound(rw http.ResponseWriter, r *http.Request) {
	w.render(rw, r, http.StatusNotFound, notFoundPage(r.URL.Path))
}

// render writes c with the given status. It renders into a buffer first, so a template that
// fails partway produces a clean 500 instead of half a page under a 200.
func (w *Web) render(rw http.ResponseWriter, r *http.Request, status int, c templ.Component) {
	var buf bytes.Buffer
	ctx := context.WithValue(withBase(r.Context(), w.base), pathKey{}, r.URL.Path)
	ctx = context.WithValue(ctx, queryKey{}, r.URL.Query())
	if err := c.Render(ctx, &buf); err != nil {
		log.Error("rendering page failed", "path", r.URL.Path, "error", err)
		http.Error(rw, "internal error rendering the page", http.StatusInternalServerError)
		return
	}
	rw.Header().Set("Content-Type", "text/html; charset=utf-8")
	// Pages show live state, so a cached copy would be wrong the moment it was stored.
	rw.Header().Set("Cache-Control", "no-store")
	rw.WriteHeader(status)
	rw.Write(buf.Bytes())
}

type (
	baseKey  struct{}
	pathKey  struct{}
	queryKey struct{}
)

// tabHeader carries the browser tab's id on every request the page makes, its live update
// stream included, so the result of an action can be toasted to the tab that took it.
const tabHeader = "X-Stagehand-Tab"

// withTab puts the requesting tab's id, when the request has a valid one, on the request's
// context, where the manager finds it for the toasts the request's work ends in. A request
// with none or a malformed one carries on without, and its results simply aren't toasted.
func withTab(next http.Handler) http.Handler {
	return http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if tab := r.Header.Get(tabHeader); tab != "" {
			if events.ValidAudience(tab) {
				r = r.WithContext(events.WithAudience(r.Context(), tab))
			} else {
				log.Debug("ignoring a malformed tab id", "path", r.URL.Path, "length", len(tab))
			}
		}
		next.ServeHTTP(rw, r)
	})
}

// currentPath is the path of the page being rendered, without the base path, which the page's
// live update stream names to say which page it's for.
func currentPath(ctx context.Context) string {
	p, _ := ctx.Value(pathKey{}).(string)
	return p
}

// liveURL is the URL of the live update stream for the page being rendered: its path, and its
// query, since what some regions show depends on it.
func liveURL(ctx context.Context) string {
	q, _ := ctx.Value(queryKey{}).(url.Values)
	return liveURLFor(ctx, currentPath(ctx), q)
}

// liveURLFor is the live update stream's URL for the page at path with query q.
func liveURLFor(ctx context.Context, path string, q url.Values) string {
	return liveURLWith(ctx, path, q, 0)
}

// liveURLWith is liveURLFor for a page with the versions dialog open for episodeID, or closed
// when that's zero. The dialog's episode is never taken from q, so a page's own URL can't
// leave it open.
func liveURLWith(ctx context.Context, path string, q url.Values, episodeID int64) string {
	params := url.Values{}
	for k, v := range q {
		if k != "page" && k != versionsParam {
			params[k] = v
		}
	}
	params.Set("page", path)
	if episodeID > 0 {
		params.Set(versionsParam, strconv.FormatInt(episodeID, 10))
	}
	return string(href(ctx, "/events?"+params.Encode()))
}

func withBase(ctx context.Context, base string) context.Context {
	return context.WithValue(ctx, baseKey{}, base)
}

// href returns the URL of an app path such as "/library", under the base path.
func href(ctx context.Context, path string) templ.SafeURL {
	base, _ := ctx.Value(baseKey{}).(string)
	return templ.SafeURL(base + path)
}

// asset returns the URL of the named embedded asset, such as "css/output.css".
func asset(ctx context.Context, name string) string {
	base, _ := ctx.Value(baseKey{}).(string)
	return base + assets.Path(name)
}

func (w *Web) handleSettings(rw http.ResponseWriter, r *http.Request) {
	w.render(rw, r, http.StatusOK, settingsPage(page{Title: "Settings", Section: sectionSettings}))
}

// handleTestToast sends a test notification through the web notifier only, so it shows a
// toast in the tab that asked and never reaches Kodi or email.
func (w *Web) handleTestToast(rw http.ResponseWriter, r *http.Request) {
	notifiers, err := w.manager.Notifiers(r.Context(), notify.WebName)
	if err == nil {
		ev := notify.Event{Kind: notify.KindTest, Message: "Test toast sent at " + time.Now().Format("15:04:05")}
		for _, n := range notifiers {
			err = errors.Join(err, n.Notify(r.Context(), ev))
		}
	}
	if err != nil {
		actionError(rw, "Couldn't send a test toast", err)
		return
	}
	log.Debug("test toast sent")
	rw.WriteHeader(http.StatusNoContent)
}

// importMap returns the import map that resolves our modules' relative imports to the hashed
// URLs the assets are served under. JSON encoding escapes <, > and &, so the result is safe
// inside a script element.
func importMap(ctx context.Context) string {
	imports := map[string]string{}
	for _, name := range assets.Glob("js/*.js") {
		base, _ := ctx.Value(baseKey{}).(string)
		imports[base+assets.URLPrefix+name] = asset(ctx, name)
	}
	b, err := json.Marshal(map[string]any{"imports": imports})
	if err != nil {
		// A map of strings always encodes.
		panic(err)
	}
	return `<script type="importmap">` + string(b) + `</script>`
}

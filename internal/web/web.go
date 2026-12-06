// Package web is the browser UI: its routes, handlers and templates. HTTP plumbing (listening,
// compression, request logging, the cross-site guard, static assets) belongs to the server
// package, which mounts this one.
package web

import (
	"bytes"
	"context"
	"net/http"
	"strconv"

	"github.com/a-h/templ"

	"go.urandom.ca/stagehand/assets"
	"go.urandom.ca/stagehand/internal/log"
	"go.urandom.ca/stagehand/internal/manager"
)

// Web holds what the UI's handlers need.
type Web struct {
	manager *manager.Manager
	// base is the path prefix the UI is served under behind a reverse proxy, without a
	// trailing slash, or "" at the root.
	base string
}

// New returns the UI for m, served under base (such as "/stagehand", or "" for the root).
func New(m *manager.Manager, base string) *Web {
	return &Web{manager: m, base: base}
}

// Routes registers the UI's pages on mux. It claims "/" as a catch-all, so unknown paths get
// the UI's 404 page, and anything else the server serves needs a more specific pattern.
func (w *Web) Routes(mux *http.ServeMux) {
	mux.HandleFunc("GET /{$}", w.page(page{Title: "Downloads", Section: sectionDownloads}))
	mux.HandleFunc("GET /library", w.page(page{Title: "Library", Section: sectionLibrary}))
	mux.HandleFunc("GET /library/add", w.page(page{Title: "Add series", Section: sectionLibrary}))
	mux.HandleFunc("GET /series/{id}", w.handleSeries)
	mux.HandleFunc("GET /upcoming", w.page(page{Title: "Upcoming", Section: sectionUpcoming}))
	mux.HandleFunc("GET /settings", w.page(page{Title: "Settings", Section: sectionSettings}))
	mux.HandleFunc("GET /log", w.page(page{Title: "Log", Section: sectionLog}))
	mux.HandleFunc("/", w.handleNotFound)
}

// page returns a handler for a page with nothing on it yet but its heading.
func (w *Web) page(p page) http.HandlerFunc {
	return func(rw http.ResponseWriter, r *http.Request) {
		w.render(rw, r, http.StatusOK, placeholderPage(p))
	}
}

func (w *Web) handleSeries(rw http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		w.handleNotFound(rw, r)
		return
	}
	// The series isn't looked up yet, so any well-formed id gets a page.
	w.render(rw, r, http.StatusOK, placeholderPage(page{
		Title:   "Series " + strconv.FormatInt(id, 10),
		Section: sectionLibrary,
	}))
}

func (w *Web) handleNotFound(rw http.ResponseWriter, r *http.Request) {
	w.render(rw, r, http.StatusNotFound, notFoundPage(r.URL.Path))
}

// render writes c with the given status. It renders into a buffer first, so a template that
// fails partway produces a clean 500 instead of half a page under a 200.
func (w *Web) render(rw http.ResponseWriter, r *http.Request, status int, c templ.Component) {
	var buf bytes.Buffer
	if err := c.Render(withBase(r.Context(), w.base), &buf); err != nil {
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

type baseKey struct{}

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

package web

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"strconv"

	"go.urandom.ca/stagehand/internal/log"
	"go.urandom.ca/stagehand/internal/store"
)

// Series artwork is served from the copies the library cached, never by sending the browser to
// a provider: that would hand every provider our users' viewing habits, and break whenever a
// provider moved a file.

// imageMaxAge is how long a browser may reuse an image without asking again. Artwork changes
// when a series is refreshed and finds a new file, which is rare, and a day's staleness then
// costs nothing. After that the ETag lets it be revalidated without downloading it again.
const imageMaxAge = "public, max-age=86400"

// missingImageMaxAge keeps a browser from asking for the same missing banner on every page
// load, while still noticing when a refresh has found one.
const missingImageMaxAge = "public, max-age=300"

// handleSeriesImage serves a series' cached banner or poster, or a 404 when there isn't one.
func (w *Web) handleSeriesImage(rw http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	var kind store.ImageKind
	switch r.PathValue("kind") {
	case "banner":
		kind = store.ImageBanner
	case "poster":
		kind = store.ImagePoster
	}
	if err != nil || id <= 0 || kind == "" {
		http.NotFound(rw, r)
		return
	}
	st := w.manager.App().Store
	if st == nil {
		http.Error(rw, "the database isn't ready", http.StatusServiceUnavailable)
		return
	}
	img, err := st.SeriesImage(r.Context(), id, kind)
	switch {
	case errors.Is(err, store.ErrNotFound):
		rw.Header().Set("Cache-Control", missingImageMaxAge)
		http.NotFound(rw, r)
	case err != nil:
		log.Info("couldn't read series artwork", "series", id, "kind", kind, "error", err)
		http.Error(rw, "couldn't read the image", http.StatusInternalServerError)
	default:
		serveImage(rw, r, img)
	}
}

// serveImage writes a cached image with its type, a cache lifetime and an ETag of its content.
// ServeContent answers a conditional request with a 304, and a range request with a range.
func serveImage(rw http.ResponseWriter, r *http.Request, img *store.SeriesImage) {
	sum := sha256.Sum256(img.Data)
	h := rw.Header()
	h.Set("Content-Type", http.DetectContentType(img.Data))
	h.Set("Cache-Control", imageMaxAge)
	h.Set("ETag", `"`+hex.EncodeToString(sum[:8])+`"`)
	http.ServeContent(rw, r, "", img.FetchedAt, bytes.NewReader(img.Data))
}

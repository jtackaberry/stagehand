package web

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/url"
	"strconv"

	"go.urandom.ca/stagehand/internal/log"
	"go.urandom.ca/stagehand/internal/store"
)

// Series artwork is served from the copies the library cached, never by sending the browser to
// a provider: that would hand every provider our users' viewing habits, and break whenever a
// provider moved a file.
//
// Pages name an image by its hash (/img/series/3/banner?v=<hash>), which changes whenever the
// image does, so a browser may keep what it fetched under that URL for good, as it does the
// other assets. A URL without the hash, or with one that's out of date, still gets the current
// image, only with a short lifetime, since what it names can change under it.

// imageImmutable is for an image asked for by its current hash, which can never be anything
// else.
const imageImmutable = "public, max-age=31536000, immutable"

// imageMaxAge is for an image asked for without its hash, or with an old one. Artwork changes
// rarely, so an hour's staleness costs nothing, and after that the ETag lets it be revalidated
// without downloading it again.
const imageMaxAge = "public, max-age=3600"

// missingImageMaxAge keeps a browser from asking for the same missing banner on every page
// load, while still noticing when a refresh has found one.
const missingImageMaxAge = "public, max-age=300"

// seriesBanner is what a row needs to show a series' banner: whether to, and the banner's
// hash, which is empty when it isn't known.
type seriesBanner struct {
	Shown bool
	Hash  string
}

// bannerFor is a series' banner, from the hashes of the banners cached. Without them (banners
// is nil, because they couldn't be read) it's shown anyway, without a hash, since the worst a
// missing one costs is a 404.
func bannerFor(banners map[int64]string, seriesID int64) seriesBanner {
	if banners == nil {
		return seriesBanner{Shown: true}
	}
	hash, ok := banners[seriesID]
	return seriesBanner{Shown: ok, Hash: hash}
}

// seriesImageURL is the URL of a series' banner or poster, with its hash when it's known.
func seriesImageURL(ctx context.Context, seriesID int64, kind, hash string) string {
	u := "/img/series/" + strconv.FormatInt(seriesID, 10) + "/" + kind
	if hash != "" {
		u += "?v=" + url.QueryEscape(hash)
	}
	return string(href(ctx, u))
}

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
// The lifetime is forever when the request named the image's current hash, and short
// otherwise. ServeContent answers a conditional request with a 304, and a range request with
// a range.
func serveImage(rw http.ResponseWriter, r *http.Request, img *store.SeriesImage) {
	h := rw.Header()
	h.Set("Content-Type", http.DetectContentType(img.Data))
	if v := r.URL.Query().Get("v"); v != "" && v == img.Hash {
		h.Set("Cache-Control", imageImmutable)
	} else {
		h.Set("Cache-Control", imageMaxAge)
	}
	if img.Hash != "" {
		h.Set("ETag", `"`+img.Hash+`"`)
	}
	http.ServeContent(rw, r, "", img.FetchedAt, bytes.NewReader(img.Data))
}

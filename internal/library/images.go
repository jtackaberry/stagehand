package library

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"

	"go.urandom.ca/stagehand/internal/log"
	"go.urandom.ca/stagehand/internal/provider"
	"go.urandom.ca/stagehand/internal/store"
	"go.urandom.ca/stagehand/internal/task"
	"go.urandom.ca/stagehand/internal/tv"
)

// maxImageBytes bounds an image download. Posters run to a megabyte or so, and anything far
// past that is something other than a poster, which has no business in the database.
const maxImageBytes = 10 << 20

// updateImages caches a series' poster and banner, so the web UI can serve them itself.
//
// The poster's URL arrives with every refresh, so it's fetched whenever that URL changes.
// Banners take a request of their own to list, so a banner is looked for only while the
// series has none. Failures are logged and leave whatever was cached: artwork is never worth
// failing a refresh over.
func (l *Library) updateImages(ctx context.Context, seriesID int64) {
	if l.opts.Images == nil {
		return
	}
	s, err := l.store.Series(ctx, seriesID)
	if err != nil {
		log.Debug("not updating artwork", "series", seriesID, "error", err)
		return
	}
	cached, err := l.store.SeriesImageURLs(ctx, seriesID)
	if err != nil {
		log.Debug("not updating artwork", "series", seriesID, "error", err)
		return
	}
	if s.Poster != "" && s.Poster != cached[store.ImagePoster] {
		l.cacheImage(ctx, s, store.ImagePoster, s.Poster)
	}
	if cached[store.ImageBanner] == "" {
		if b, ok := chooseBanner(l.banners(ctx, s), l.bannerLanguages(s)); ok {
			l.cacheImage(ctx, s, store.ImageBanner, b.URL)
		} else {
			log.Debug("no banner for the series", "series", s.Name)
		}
	}
}

// fillMissingArtwork gives another try to every series that has no cached banner, or no cached
// poster it could have, except those just refreshed, which tried already. Artwork is otherwise
// fetched only when a series is added or refreshed, and the daily sync refreshes only what the
// providers say changed, so a series whose first fetch failed (a provider down, no banner yet
// in the wanted language) would go without until something else refreshed it. Trying again once
// a day per series is plenty for artwork. A series with a cached copy of both makes no requests.
func (l *Library) fillMissingArtwork(ctx context.Context, em task.Emitter, all []*tv.Series, skip map[int64]bool) {
	if l.opts.Images == nil {
		return
	}
	banners, err := l.store.SeriesWithImage(ctx, store.ImageBanner)
	if err != nil {
		log.Debug("not looking for missing artwork", "error", err)
		return
	}
	posters, err := l.store.SeriesWithImage(ctx, store.ImagePoster)
	if err != nil {
		log.Debug("not looking for missing artwork", "error", err)
		return
	}
	var missing []*tv.Series
	for _, s := range all {
		// A series that names no poster has none to fetch, so that alone isn't worth a visit.
		_, banner := banners[s.ID]
		_, poster := posters[s.ID]
		if !skip[s.ID] && (!banner || (!poster && s.Poster != "")) {
			missing = append(missing, s)
		}
	}
	for i, s := range missing {
		if ctx.Err() != nil {
			return
		}
		em.Progress(int64(i), int64(len(missing)), "looking for artwork for "+s.Name)
		l.updateImages(ctx, s.ID)
	}
	if len(missing) > 0 {
		log.Debug("looked for missing artwork", "series", len(missing))
	}
}

// banners lists every banner the series' providers offer, the preferred provider's first, so
// that among otherwise equal banners its come first.
func (l *Library) banners(ctx context.Context, s *tv.Series) []provider.Artwork {
	names := l.providers.Names()
	slices.SortStableFunc(names, func(a, b string) int {
		return cmp.Compare(boolRank(a != s.Preferred), boolRank(b != s.Preferred))
	})
	var all []provider.Artwork
	for _, name := range names {
		id, ok := s.Providers[name]
		if !ok {
			continue
		}
		p, err := l.providers.ByName(name)
		if err != nil {
			continue
		}
		lister, ok := p.(provider.BannerLister)
		if !ok {
			continue
		}
		banners, err := lister.Banners(ctx, id)
		if err != nil {
			log.Info("couldn't list banners", "series", s.Name, "provider", name, "error", err)
			continue
		}
		log.Debug("banners listed", "series", s.Name, "provider", name, "count", len(banners))
		all = append(all, banners...)
	}
	return all
}

func boolRank(b bool) int {
	if b {
		return 1
	}
	return 0
}

// bannerLanguages are the languages a banner's text is wanted in, most wanted first: the one
// configured for metadata, then the series' own.
func (l *Library) bannerLanguages(s *tv.Series) []string {
	var langs []string
	for _, code := range []string{tv.NormalizeLanguage(l.opts.Language), s.OriginalLanguage} {
		if code != "" && code != tv.Undetermined && !slices.Contains(langs, code) {
			langs = append(langs, code)
		}
	}
	return langs
}

// chooseBanner picks the banner to show: the best-rated in the most wanted language. Banners
// in no language the provider will name come after the wanted languages but before any other
// language, since a banner without text is a fine banner in every language, while one with
// text the user can't read isn't. Ties go to whichever was listed first.
func chooseBanner(banners []provider.Artwork, langs []string) (provider.Artwork, bool) {
	if len(banners) == 0 {
		return provider.Artwork{}, false
	}
	tier := func(a provider.Artwork) int {
		if i := slices.Index(langs, a.Language); i >= 0 {
			return i
		}
		if a.Language == "" {
			return len(langs)
		}
		return len(langs) + 1
	}
	best := slices.Clone(banners)
	slices.SortStableFunc(best, func(a, b provider.Artwork) int {
		return cmp.Or(cmp.Compare(tier(a), tier(b)), -cmp.Compare(a.Score, b.Score))
	})
	return best[0], true
}

// cacheImage fetches an image and stores it.
func (l *Library) cacheImage(ctx context.Context, s *tv.Series, kind store.ImageKind, url string) {
	data, err := l.fetchImage(ctx, url)
	if err != nil {
		log.Info("couldn't fetch artwork", "series", s.Name, "kind", kind, "url", url, "error", err)
		return
	}
	if err := l.store.SetSeriesImage(ctx, s.ID, store.SeriesImage{Kind: kind, URL: url, Data: data}); err != nil {
		log.Info("couldn't store artwork", "series", s.Name, "kind", kind, "error", err)
		return
	}
	l.changed(s.ID)
	log.Debug("artwork cached", "series", s.Name, "kind", kind, "url", url, "bytes", len(data))
}

func (l *Library) fetchImage(ctx context.Context, url string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := l.opts.Images.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("status %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxImageBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxImageBytes {
		return nil, fmt.Errorf("larger than %d bytes", maxImageBytes)
	}
	// Judged by the bytes rather than the Content-Type, since serving the image later relies
	// on the same judgement, and an error page sent with status 200 is no poster.
	if ct := http.DetectContentType(data); !strings.HasPrefix(ct, "image/") {
		return nil, fmt.Errorf("not an image (%s)", ct)
	}
	return data, nil
}

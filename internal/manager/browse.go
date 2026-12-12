package manager

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strings"
	"sync"

	"go.urandom.ca/stagehand/internal/download"
	"go.urandom.ca/stagehand/internal/library"
	"go.urandom.ca/stagehand/internal/log"
	"go.urandom.ca/stagehand/internal/provider"
	"go.urandom.ca/stagehand/internal/store"
	"go.urandom.ca/stagehand/internal/tv"
)

// What a UI needs to list the series subscribed to, and to find and look over one to subscribe
// to.

// LibraryEntry is a subscribed series as the library list shows it.
type LibraryEntry struct {
	Series *tv.Series
	// Have is how many of its episodes are downloaded, and Wanted how many are wanted: the
	// status need or forced, as `episodes list --needed` counts them.
	Have, Wanted int
	// Banner is the hash of the series' cached banner, empty when it has none.
	Banner string
}

// LibraryEntries lists every subscribed series, by name, with the counts a list shows. The
// counts come from one query however many series there are, and so does which have banners.
func (m *Manager) LibraryEntries(ctx context.Context) ([]LibraryEntry, error) {
	st, err := m.store()
	if err != nil {
		return nil, err
	}
	all, err := st.ListSeries(ctx)
	if err != nil {
		return nil, err
	}
	counts, err := st.SeriesEpisodeCounts(ctx)
	if err != nil {
		return nil, err
	}
	banners, err := st.SeriesWithImage(ctx, store.ImageBanner)
	if err != nil {
		// A banner is decoration, so a list without them is still the list.
		log.Debug("couldn't read which series have banners", "error", err)
	}
	out := make([]LibraryEntry, len(all))
	for i, s := range all {
		c := counts[s.ID]
		out[i] = LibraryEntry{Series: s, Have: c.Have, Wanted: c.Wanted, Banner: banners[s.ID]}
	}
	return out, nil
}

// HitMember is one provider's result for a series.
type HitMember struct {
	Provider string
	// ID is the provider's own id for the series.
	ID   string
	Name string
	Year string
}

// ProviderHit is a series the providers found, as one row of results. When providers' results
// are the same series (see MergeHits) they're its members, otherwise it has one.
type ProviderHit struct {
	// Members are the providers' results for the series, in the order the providers are
	// configured, so the preferred provider's is first when it has the series.
	Members []HitMember
	// Subscribed is the series this one is already subscribed as, if it is. Any member's id
	// counts, since a subscription remembers every provider's id for the series.
	Subscribed *tv.Series
}

// Primary is the result a row shows, and adding the series uses: the preferred provider's when
// the series is there, otherwise the next provider's that has it.
func (h ProviderHit) Primary() HitMember { return h.Members[0] }

// ProviderResults is what one provider found.
type ProviderResults struct {
	Provider string
	Results  []provider.SeriesSummary
}

// MergeHits makes one hit of each series that more than one provider found. results are in
// the providers' order of preference, and the hits come back with the preferred provider's
// results first, in its order, then those only other providers found.
//
// Two results are the same series when one's id is in the other's cross-references (a TVmaze
// result that names TheTVDB's id for the series, and TheTVDB's result with that id), or when
// they carry the same IMDb id. Never when they merely share a name: there are four Hell's
// Kitchens. Matches chain, so a result matched to two others brings all three together. But a
// group that would hold two results of one provider has contradictory data somewhere, and is
// left unmerged, every result on its own.
func MergeHits(results []ProviderResults) []ProviderHit {
	type item struct {
		HitMember
		refs map[tv.RefKind]string
	}
	var items []item
	for _, pr := range results {
		for _, r := range pr.Results {
			m := HitMember{Provider: pr.Provider, ID: r.ID, Year: r.Year}
			if len(r.Names) > 0 {
				m.Name = r.Names[0]
			}
			items = append(items, item{m, r.Refs})
		}
	}

	// A union-find over the items, rooted at the earliest of each group so groups come out in
	// order of their first result.
	parent := make([]int, len(items))
	for i := range parent {
		parent[i] = i
	}
	var find func(int) int
	find = func(i int) int {
		for parent[i] != i {
			parent[i] = parent[parent[i]]
			i = parent[i]
		}
		return i
	}
	same := func(a, b item) bool {
		if a.Provider == b.Provider {
			return false
		}
		if a.refs[tv.RefKind(b.Provider)] == b.ID || b.refs[tv.RefKind(a.Provider)] == a.ID {
			return true
		}
		imdb := a.refs[tv.RefKindIMDB]
		return imdb != "" && imdb == b.refs[tv.RefKindIMDB]
	}
	for i := range items {
		for j := i + 1; j < len(items); j++ {
			if items[i].ID == "" || items[j].ID == "" || !same(items[i], items[j]) {
				continue
			}
			if a, b := find(i), find(j); a != b {
				parent[max(a, b)] = min(a, b)
			}
		}
	}

	groups := map[int][]int{}
	var order []int
	for i := range items {
		root := find(i)
		if groups[root] == nil {
			order = append(order, root)
		}
		groups[root] = append(groups[root], i)
	}
	// Each hit is placed by its earliest result's position, which also puts the pieces of an
	// unmerged group back where each belongs.
	type placed struct {
		at  int
		hit ProviderHit
	}
	var hits []placed
	for _, root := range order {
		members := groups[root]
		providers := map[string]bool{}
		ambiguous := false
		for _, i := range members {
			ambiguous = ambiguous || providers[items[i].Provider]
			providers[items[i].Provider] = true
		}
		if ambiguous {
			log.Debug("search results that match each other twice over, left unmerged", "results", len(members))
			// Each on its own, still in the order they came.
			for _, i := range members {
				hits = append(hits, placed{i, ProviderHit{Members: []HitMember{items[i].HitMember}}})
			}
			continue
		}
		hit := ProviderHit{}
		for _, i := range members {
			hit.Members = append(hit.Members, items[i].HitMember)
		}
		hits = append(hits, placed{root, hit})
	}
	slices.SortStableFunc(hits, func(a, b placed) int { return cmp.Compare(a.at, b.at) })
	out := make([]ProviderHit, len(hits))
	for i, p := range hits {
		out[i] = p.hit
	}
	return out
}

// ProviderFailure is a provider that couldn't answer a search.
type ProviderFailure struct {
	Provider string
	Err      error
}

// ProviderSearch is what searching the providers found.
type ProviderSearch struct {
	// Hits are in the order MergeHits gives.
	Hits []ProviderHit
	// Failures are the providers that didn't answer. The hits of the others are still good.
	Failures []ProviderFailure
}

// SearchProviders searches every enabled provider for a series by name. A provider that
// fails doesn't hide what the others found: it comes back in Failures. With no provider
// enabled it fails with ErrConfig, and an empty query with ErrInvalid.
func (m *Manager) SearchProviders(ctx context.Context, query string) (*ProviderSearch, error) {
	query = strings.TrimSpace(query)
	if query == "" {
		return nil, invalidf("there's nothing to search for")
	}
	registry, err := m.Providers(ctx)
	if err != nil {
		return nil, err
	}
	providers := registry.Enabled()
	if len(providers) == 0 {
		return nil, configErrorf("no providers are enabled (providers.enabled)")
	}
	st, err := m.store()
	if err != nil {
		return nil, err
	}
	subscribed, err := st.ListSeries(ctx)
	if err != nil {
		return nil, err
	}

	// Asked at once: they're independent services, and the slowest sets how long it takes.
	results := make([][]provider.SeriesSummary, len(providers))
	errs := make([]error, len(providers))
	var wg sync.WaitGroup
	for i, p := range providers {
		wg.Go(func() { results[i], errs[i] = p.Search(ctx, query) })
	}
	wg.Wait()

	out := &ProviderSearch{}
	var found []ProviderResults
	for i, p := range providers {
		if errs[i] != nil {
			log.Info("provider search failed", "provider", p.Name(), "query", query, "error", errs[i])
			out.Failures = append(out.Failures, ProviderFailure{p.Name(), errs[i]})
			continue
		}
		found = append(found, ProviderResults{p.Name(), results[i]})
	}
	// A provider that failed leaves the others' results to merge among themselves.
	out.Hits = MergeHits(found)
	for i := range out.Hits {
		out.Hits[i].Subscribed = subscribedAs(subscribed, out.Hits[i].Members)
	}
	log.Debug("provider search", "query", query, "hits", len(out.Hits), "failures", len(out.Failures))
	return out, nil
}

// subscribedAs finds the subscribed series any of the members is.
func subscribedAs(subscribed []*tv.Series, members []HitMember) *tv.Series {
	for _, s := range subscribed {
		for _, m := range members {
			if s.Providers[m.Provider] == m.ID {
				return s
			}
		}
	}
	return nil
}

// SeriesPreview is a series a provider offers, described for choosing to subscribe to it.
type SeriesPreview struct {
	*library.Preview
	// Subscribed is the series this one is already subscribed as, if it is.
	Subscribed *tv.Series
	// DefaultAudio is the audio preference a subscription without its own would use
	// (misc.audio).
	DefaultAudio []string
}

// PreviewSeries fetches a series from a provider to describe it. The fetch is the one adding
// it would make, and is kept, so adding it afterwards doesn't ask the provider again.
func (m *Manager) PreviewSeries(ctx context.Context, providerName, id string) (*SeriesPreview, error) {
	if err := m.requireProvider(ctx, providerName); err != nil {
		return nil, err
	}
	lib, err := m.Library(ctx)
	if err != nil {
		return nil, err
	}
	st, err := m.store()
	if err != nil {
		return nil, err
	}
	p, err := lib.Preview(ctx, providerName, id)
	if err != nil {
		return nil, previewError(err)
	}
	out := &SeriesPreview{Preview: p, DefaultAudio: m.config(ctx).Misc.Audio}
	switch s, err := st.SeriesByProviderID(ctx, providerName, id); {
	case err == nil:
		out.Subscribed = s
	case !errors.Is(err, store.ErrNotFound):
		return nil, err
	}
	return out, nil
}

// PreviewBanner fetches the banner of a series that isn't subscribed to yet, for the caller to
// serve itself. A series with none fails with library.ErrNoBanner.
func (m *Manager) PreviewBanner(ctx context.Context, providerName, id string) ([]byte, error) {
	if err := m.requireProvider(ctx, providerName); err != nil {
		return nil, err
	}
	lib, err := m.Library(ctx)
	if err != nil {
		return nil, err
	}
	data, err := lib.PreviewBanner(ctx, providerName, id)
	if err != nil {
		return nil, previewError(err)
	}
	return data, nil
}

// requireProvider fails with ErrInvalid unless the provider is enabled: a request naming
// another is one the user's page shouldn't have made.
func (m *Manager) requireProvider(ctx context.Context, name string) error {
	registry, err := m.Providers(ctx)
	if err != nil {
		return err
	}
	if _, err := registry.ByName(name); err != nil {
		return invalidf("%v", err)
	}
	return nil
}

// previewError makes a series the provider hasn't got the caller's to correct, as an ErrInvalid
// is, and leaves a provider that failed to answer as the failure it is.
func previewError(err error) error {
	if errors.Is(err, provider.ErrNotFound) {
		return invalidf("%w", err)
	}
	return err
}

// SeriesDetail is one series as its page shows it: the series, the facts about every one of
// its episodes, and what's known about their files.
type SeriesDetail struct {
	Series *tv.Series
	// Facts are about every episode, in season and episode order.
	Facts *Facts
	// Releases names, by episode id, the version whose download made the file the episode
	// has, for episodes with a file that came from a download.
	Releases map[int64]string
	// Banner is the hash of the series' cached banner, empty when it has none.
	Banner string
	// Audio is the series' audio preference resolved to languages, most preferred first, and
	// Original the language "original" stands for, empty when that's unknown. DefaultAudio is
	// the preference the series inherits when it has none of its own.
	Audio        []string
	Original     string
	DefaultAudio []string
	// Language is the metadata language (misc.language) as an ISO 639-2 code, empty when it
	// isn't one.
	Language string
	// Dir is the series' directory, resolved against misc.tvdir.
	Dir string
	// Providers are the providers enabled, in preference order, which the series can be
	// switched to. It's empty when they couldn't be built.
	Providers []string
	// Orderings are the episode orderings the preferred provider publishes the series in, if
	// they've been asked for recently (OrderingsKnown), or why asking failed (OrderingsErr).
	// Asking costs a request, so this never asks: Orderings does.
	Orderings      []provider.Ordering
	OrderingsErr   error
	OrderingsKnown bool
}

// SeriesDetail gathers what a series' page shows. It fails with store.ErrNotFound when there's
// no such series.
func (m *Manager) SeriesDetail(ctx context.Context, seriesID int64) (*SeriesDetail, error) {
	st, err := m.store()
	if err != nil {
		return nil, err
	}
	s, err := st.Series(ctx, seriesID)
	if err != nil {
		return nil, err
	}
	eps, err := st.ListEpisodes(ctx, store.EpisodeFilter{SeriesID: &s.ID})
	if err != nil {
		return nil, err
	}
	facts, err := m.EpisodeFacts(ctx, eps)
	if err != nil {
		return nil, err
	}
	out := &SeriesDetail{Series: s, Facts: facts, Releases: map[int64]string{}}
	got, err := st.SeriesRetrievals(ctx, s.ID)
	if err != nil {
		return nil, err
	}
	have := map[int64]bool{}
	for _, e := range eps {
		have[e.ID] = e.Filename != ""
	}
	for _, r := range got {
		// Most recent first, so an episode's first is the one its file came from.
		if _, ok := out.Releases[r.EpisodeID]; !ok && have[r.EpisodeID] {
			out.Releases[r.EpisodeID] = r.Release
		}
	}
	if banners, err := st.SeriesWithImage(ctx, store.ImageBanner); err == nil {
		out.Banner = banners[s.ID]
	} else {
		log.Debug("couldn't read which series have banners", "error", err)
	}
	cfg := m.config(ctx)
	out.DefaultAudio = cfg.Misc.Audio
	out.Audio, out.Original = s.AudioLanguages(cfg.Misc.Audio, cfg.Misc.Language)
	if lang := tv.NormalizeLanguage(cfg.Misc.Language); lang != tv.Undetermined {
		out.Language = lang
	}
	out.Dir = download.SeriesDir(cfg, s)
	out.Orderings, out.OrderingsKnown, out.OrderingsErr = m.CachedOrderings(s)
	if reg, err := m.Providers(ctx); err == nil {
		out.Providers = reg.Names()
	} else {
		log.Debug("couldn't list the providers", "error", err)
	}
	return out, nil
}

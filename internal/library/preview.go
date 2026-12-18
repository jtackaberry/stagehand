package library

import (
	"context"
	"errors"
	"slices"

	"go.urandom.ca/stagehand/internal/provider"
	"go.urandom.ca/stagehand/internal/tv"
)

// Preview is what's worth showing of a series before subscribing to it.
type Preview struct {
	Provider string
	ID       string
	Name     string
	Overview string
	Started  string
	Status   tv.SeriesStatus
	Genres   []string
	// Identifier is what a subscription would name episodes by if the user doesn't say.
	Identifier tv.Identifier
	// Range is the resolutions and dynamic range a subscription would accept if the user
	// doesn't say, and why.
	Range RangeDefaults
	// Defaults is what the user has set as their own, which Range is that adjusted for this
	// series. The Add form compares its boxes with it.
	Defaults UserRange
}

// Preview fetches a series from a provider to describe it. It goes through the same cache a
// subscription's first fetch does, so previewing a series and then adding it asks the provider
// once.
func (l *Library) Preview(ctx context.Context, providerName, id string) (*Preview, error) {
	s, err := l.fetch(ctx, providerName, id, "", recentWillDo)
	if err != nil {
		return nil, err
	}
	user := l.userRange(ctx)
	return &Preview{
		Provider: providerName, ID: id, Name: s.Name, Overview: s.Overview, Started: s.Started,
		Status: s.Status, Genres: slices.Clone(s.Genres),
		Identifier: defaultIdentifier([]source{{providerName, s}}),
		Range:      DefaultRange(user, s), Defaults: user,
	}, nil
}

// ErrNoBanner means there's no banner to show for a series.
var ErrNoBanner = errors.New("no banner")

// PreviewBanner fetches the banner of a series that isn't subscribed to yet, chosen as one for
// a subscription would be (by language, and by the provider's rating). The caller serves the
// bytes itself: nothing may send a browser to the provider.
func (l *Library) PreviewBanner(ctx context.Context, providerName, id string) ([]byte, error) {
	if l.opts.Images == nil {
		return nil, ErrNoBanner
	}
	p, err := l.providers.ByName(providerName)
	if err != nil {
		return nil, err
	}
	lister, ok := p.(provider.BannerLister)
	if !ok {
		return nil, ErrNoBanner
	}
	banners, err := lister.Banners(ctx, id)
	if err != nil {
		return nil, err
	}
	// The series' own language isn't known without a fetch, so only the configured one counts.
	b, ok := chooseBanner(banners, l.bannerLanguages(&tv.Series{}))
	if !ok {
		return nil, ErrNoBanner
	}
	return l.fetchImage(ctx, b.URL)
}

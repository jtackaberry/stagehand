package manager

import (
	"context"
	"slices"

	"go.urandom.ca/stagehand/internal/library"
	"go.urandom.ca/stagehand/internal/log"
	"go.urandom.ca/stagehand/internal/provider"
	"go.urandom.ca/stagehand/internal/task"
	"go.urandom.ca/stagehand/internal/tv"
)

// A series' ordering is which of its preferred provider's episode numberings it uses: aired
// order, DVD order, absolute order and so on. Most series are published in only one. Changing
// it renumbers the episodes, so it isn't a setting like the others: it's switched, which
// fetches the episodes again at once.

// SwitchOrdering has the series use another of its preferred provider's orderings, and
// refreshes it at once, which renumbers the episodes. Downloaded files keep their names. The
// ordering is a slug the provider lists, and its default ordering (or empty) is stored as
// empty, meaning whatever the provider's default is. Once the refresh is done the series is
// searched again, unless it's paused, since what was found was matched to the old numbers.
func (m *Manager) SwitchOrdering(ctx context.Context, seriesID int64, ordering string) (*task.Future[library.RefreshResult], error) {
	st, err := m.store()
	if err != nil {
		return nil, err
	}
	s, err := st.Series(ctx, seriesID)
	if err != nil {
		return nil, err
	}
	if ordering != "" {
		// Checked against the list stored at the last refresh, so a series that hasn't been
		// refreshed since the list was kept has none to switch to.
		i := slices.IndexFunc(s.Orderings, func(o tv.Ordering) bool { return o.Slug == ordering })
		if i < 0 {
			return nil, invalidf("%s isn't an ordering %s publishes %s in", ordering, provider.Label(s.Preferred), s.Name)
		}
		if s.Orderings[i].IsDefault {
			ordering = ""
		}
	}
	if ordering == s.Ordering {
		return nil, invalidf("%s already uses that ordering", s.Name)
	}
	sub := s.Subscription
	sub.Ordering = ordering
	if err := st.UpdateSubscription(ctx, seriesID, sub); err != nil {
		return nil, err
	}
	log.Info("episode ordering switched", "series", s.Name, "ordering", ordering)
	m.publishSeries(seriesID)
	f, err := m.RefreshSeries(ctx, seriesID)
	if err != nil {
		return nil, err
	}
	go func() {
		// Operations always finish, if only by the manager stopping, so this doesn't leak.
		if _, err := f.Value(context.Background()); err != nil || s.Paused || m.ctx.Err() != nil {
			return
		}
		m.Check(CheckRequest{SeriesIDs: []int64{seriesID}, Force: true})
	}()
	return f, nil
}

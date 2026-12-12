package manager

import (
	"context"
	"fmt"
	"slices"
	"time"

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

const (
	// orderingsTTL is how long a series' list of orderings is kept. Providers rarely add one,
	// and asking costs a request.
	orderingsTTL = 24 * time.Hour
	// orderingsFailedTTL is how long a failure to list them is kept, so a page that asks on
	// every push doesn't ask the provider each time.
	orderingsFailedTTL = 5 * time.Minute
)

// cachedOrderings is a series' orderings as last asked for.
type cachedOrderings struct {
	list []provider.Ordering
	err  error
	at   time.Time
}

// orderingsKey is what a series' orderings are cached under: its preferred provider and its
// id there, so switching provider asks again.
func orderingsKey(s *tv.Series) string {
	return s.Preferred + ":" + s.Providers[s.Preferred]
}

// CachedOrderings returns the orderings of the series' preferred provider as last asked for,
// without asking: the list, or why asking failed. known is false when they haven't been asked
// for recently.
func (m *Manager) CachedOrderings(s *tv.Series) (list []provider.Ordering, known bool, err error) {
	v, found := m.orderings.Load(orderingsKey(s))
	if !found {
		return nil, false, nil
	}
	c := v.(cachedOrderings)
	ttl := orderingsTTL
	if c.err != nil {
		ttl = orderingsFailedTTL
	}
	if time.Since(c.at) > ttl {
		return nil, false, nil
	}
	return c.list, true, c.err
}

// Orderings returns the episode orderings the series' preferred provider publishes it in,
// asking the provider unless it was asked recently. A failure is remembered for a few minutes.
func (m *Manager) Orderings(ctx context.Context, s *tv.Series) ([]provider.Ordering, error) {
	if v, found := m.orderings.Load(orderingsKey(s)); found {
		c := v.(cachedOrderings)
		if c.err == nil && time.Since(c.at) <= orderingsTTL {
			return c.list, nil
		}
		if c.err != nil && time.Since(c.at) <= orderingsFailedTTL {
			return nil, c.err
		}
	}
	list, err := m.fetchOrderings(ctx, s)
	if ctx.Err() == nil {
		m.orderings.Store(orderingsKey(s), cachedOrderings{list: list, err: err, at: time.Now()})
	}
	if err != nil {
		log.Info("couldn't list a series' episode orderings", "series", s.Name, "provider", s.Preferred, "error", err)
		return nil, err
	}
	log.Debug("episode orderings listed", "series", s.Name, "provider", s.Preferred, "orderings", len(list))
	return list, nil
}

func (m *Manager) fetchOrderings(ctx context.Context, s *tv.Series) ([]provider.Ordering, error) {
	reg, err := m.Providers(ctx)
	if err != nil {
		return nil, err
	}
	p, err := reg.ByName(s.Preferred)
	if err != nil {
		return nil, err
	}
	id, ok := s.Providers[s.Preferred]
	if !ok {
		return nil, fmt.Errorf("%s has no %s id", s.Name, s.Preferred)
	}
	return p.Orderings(ctx, id)
}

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
	list, err := m.Orderings(ctx, s)
	if err != nil {
		return nil, err
	}
	if ordering != "" {
		i := slices.IndexFunc(list, func(o provider.Ordering) bool { return o.Slug == ordering })
		if i < 0 {
			return nil, invalidf("%s isn't an ordering %s publishes %s in", ordering, provider.Label(s.Preferred), s.Name)
		}
		if list[i].IsDefault {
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

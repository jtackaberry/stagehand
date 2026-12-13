package manager

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"

	"go.urandom.ca/stagehand/internal/events"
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
//
// A refresh that fails puts the previous ordering back before the future ends, since a
// series left on an ordering it couldn't fetch fails every refresh after. The tab that asked
// (events.AudienceFrom) is told how the switch went.
func (m *Manager) SwitchOrdering(ctx context.Context, seriesID int64, ordering string) (*task.Future[library.RefreshResult], error) {
	st, err := m.store()
	if err != nil {
		return nil, err
	}
	lib, err := m.Library(ctx)
	if err != nil {
		return nil, err
	}
	s, err := st.Series(ctx, seriesID)
	if err != nil {
		return nil, err
	}
	label := "the default ordering"
	if ordering != "" {
		// Checked against the list stored at the last refresh, so a series that hasn't been
		// refreshed since the list was kept has none to switch to.
		i := slices.IndexFunc(s.Orderings, func(o tv.Ordering) bool { return o.Slug == ordering })
		if i < 0 {
			return nil, invalidf("%s isn't an ordering %s publishes %s in", ordering, provider.Label(s.Preferred), s.Name)
		}
		if s.Orderings[i].IsDefault {
			ordering = ""
		} else {
			// Providers name them "Absolute Order" and so on. A slug alone needs the noun.
			label = cmp.Or(s.Orderings[i].Name, ordering+" order")
		}
	}
	if ordering == s.Ordering {
		return nil, invalidf("%s already uses that ordering", s.Name)
	}
	previous := s.Ordering
	sub := s.Subscription
	sub.Ordering = ordering
	if err := st.UpdateSubscription(ctx, seriesID, sub); err != nil {
		return nil, err
	}
	log.Info("episode ordering switched", "series", s.Name, "ordering", ordering)
	m.publishSeries(seriesID)

	// The refresh runs inside the switch so that the old ordering is back before anyone
	// waiting on the switch hears it failed. A refresh of the series asked for meanwhile
	// joins this task (orderingSwitch). One already running when the ordering was saved is
	// joined here, and if it was fetched in the old ordering, the store refuses it and it's
	// fetched again in the new one.
	key := fmt.Sprintf("%s%s", orderingKeyPrefix(seriesID), ordering)
	f := task.StartScoped(m.tasks, task.KindRefresh, key, task.Scope{SeriesIDs: []int64{seriesID}},
		func(ctx context.Context, em task.Emitter) (library.RefreshResult, error) {
			em.Progress(0, 0, "refreshing "+s.Name+" in "+label)
			res, err := lib.Refresh(seriesID).Value(ctx)
			if err != nil {
				m.restoreOrdering(seriesID, ordering, previous, err)
				return res, err
			}
			return res, nil
		})
	m.announce(f.Handle, events.AudienceFrom(ctx), func() *events.Toast {
		_, err := f.Value(context.Background())
		name := m.seriesName(seriesID)
		if err != nil {
			return &events.Toast{Type: events.ToastError, Title: "Couldn't switch " + name + " to " + label,
				Description: "The ordering is unchanged. " + err.Error()}
		}
		return &events.Toast{Type: events.ToastSuccess, Title: "Switched " + name + " to " + label}
	})
	go func() {
		// Operations always finish, if only by the manager stopping, so this doesn't leak.
		if _, err := f.Value(context.Background()); err != nil || s.Paused || m.ctx.Err() != nil {
			return
		}
		m.Check(CheckRequest{SeriesIDs: []int64{seriesID}, Force: true})
	}()
	return f, nil
}

// orderingKeyPrefix starts the task key of every ordering switch of the series.
func orderingKeyPrefix(seriesID int64) string { return fmt.Sprintf("ordering:%d:", seriesID) }

// orderingSwitch returns the running ordering switch of the series, if there is one.
func (m *Manager) orderingSwitch(seriesID int64) *task.Handle {
	prefix := orderingKeyPrefix(seriesID)
	for _, h := range m.tasks.List() {
		if h.Kind() == task.KindRefresh && strings.HasPrefix(h.Key(), prefix) {
			return h
		}
	}
	return nil
}

// restoreOrdering puts a series' previous ordering back after a switch to ordering failed to
// refresh. It leaves alone an ordering someone has changed again since, which is theirs to
// keep.
func (m *Manager) restoreOrdering(seriesID int64, ordering, previous string, cause error) {
	// Not cut short by the manager stopping: a series left on an ordering it can't fetch
	// stays broken until someone notices.
	ctx := context.WithoutCancel(m.ctx)
	st, err := m.store()
	if err != nil {
		return
	}
	s, err := st.Series(ctx, seriesID)
	if err != nil {
		log.Info("couldn't restore the episode ordering", "series", seriesID, "error", err)
		return
	}
	if s.Ordering != ordering {
		log.Debug("not restoring the episode ordering, it has changed since", "series", s.Name,
			"ordering", s.Ordering)
		return
	}
	sub := s.Subscription
	sub.Ordering = previous
	if err := st.UpdateSubscription(ctx, seriesID, sub); err != nil {
		log.Info("couldn't restore the episode ordering", "series", s.Name, "error", err)
		return
	}
	log.Info("episode ordering switch failed, restored the previous one", "series", s.Name,
		"tried", ordering, "restored", previous, "error", cause)
	m.publishSeries(seriesID)
}

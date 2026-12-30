package manager

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"go.urandom.ca/stagehand/internal/config/loader"
	"go.urandom.ca/stagehand/internal/download"
	"go.urandom.ca/stagehand/internal/events"
	"go.urandom.ca/stagehand/internal/libpath"
	"go.urandom.ca/stagehand/internal/library"
	"go.urandom.ca/stagehand/internal/log"
	"go.urandom.ca/stagehand/internal/provider"
	"go.urandom.ca/stagehand/internal/store"
	"go.urandom.ca/stagehand/internal/task"
	"go.urandom.ca/stagehand/internal/tv"
)

// ErrInvalid means a request was malformed, such as a subscription setting that doesn't exist
// or a value it can't take. Like ErrConfig, it's for the user to fix.
var ErrInvalid = errors.New("invalid request")

// invalidError is an ErrInvalid whose message is only the problem, as configError is for
// ErrConfig.
type invalidError struct{ err error }

func (e invalidError) Error() string        { return e.err.Error() }
func (e invalidError) Unwrap() error        { return e.err }
func (e invalidError) Is(target error) bool { return target == ErrInvalid }

func invalidf(format string, args ...any) error {
	return invalidError{fmt.Errorf(format, args...)}
}

// AddSeries subscribes to a series, as library.Add does, and once it's added asks for a check
// of it, so a back catalogue it wants is searched for now rather than at the next scheduled
// check. The future's value is the new series' id. The tab that asked (events.AudienceFrom)
// is told with a toast when it's added, as is any tab that joined the add while it ran.
func (m *Manager) AddSeries(ctx context.Context, req library.AddRequest) (*task.Future[int64], error) {
	lib, err := m.Library(ctx)
	if err != nil {
		return nil, err
	}
	f := lib.Add(req)
	go func() {
		// Operations always finish, if only by the manager stopping, so this doesn't leak.
		id, err := f.Value(context.Background())
		if err != nil {
			return
		}
		m.Check(CheckRequest{SeriesIDs: []int64{id}})
	}()
	m.announce(f.Handle, events.AudienceFrom(ctx), func() *events.Toast {
		// A failed add says so on the add page, which follows it.
		id, err := f.Value(context.Background())
		if err != nil {
			return nil
		}
		return &events.Toast{Type: events.ToastSuccess, Title: m.AddedTitle(id)}
	})
	return f, nil
}

// AddedTitle is the title of the toast saying a series was added.
func (m *Manager) AddedTitle(seriesID int64) string {
	return "Added " + m.seriesName(seriesID)
}

// RefreshSeries refreshes a series' details and episodes from its providers, as
// library.Refresh does. The tab that asked (events.AudienceFrom), and any that joined the
// refresh while it ran, is told how it went with a toast when it ends.
func (m *Manager) RefreshSeries(ctx context.Context, seriesID int64) (*task.Future[library.RefreshResult], error) {
	lib, err := m.Library(ctx)
	if err != nil {
		return nil, err
	}
	var f *task.Future[library.RefreshResult]
	if h := m.orderingSwitch(seriesID); h != nil {
		// The switch is refreshing the series in its new ordering already, so asking for a
		// refresh joins it, as asking twice joins one refresh. The tab hears how the switch
		// went. Missing it by a hair costs only a second refresh: the store refuses whichever
		// was fetched in the ordering that's no longer the series'.
		log.Debug("refresh joining an ordering switch", "series", seriesID, "id", h.ID())
		f = &task.Future[library.RefreshResult]{Handle: h}
	} else {
		f = lib.Refresh(seriesID)
	}
	m.announce(f.Handle, events.AudienceFrom(ctx), func() *events.Toast {
		res, err := f.Value(context.Background())
		name := m.seriesName(seriesID)
		if err != nil {
			return &events.Toast{Type: events.ToastError, Title: "Couldn't refresh " + name, Description: err.Error()}
		}
		t := &events.Toast{Type: events.ToastSuccess, Title: "Refreshed " + name + ": " + newEpisodes(res.New)}
		if len(res.Failed) > 0 {
			t.Type = events.ToastWarning
			labels := make([]string, len(res.Failed))
			for i, p := range res.Failed {
				labels[i] = provider.Label(p)
			}
			t.Description = "Without " + strings.Join(labels, " and ") + ", which couldn't be reached."
		}
		return t
	})
	return f, nil
}

// newEpisodes says how many episodes a refresh added.
func newEpisodes(n int) string {
	switch n {
	case 0:
		return "no new episodes"
	case 1:
		return "1 new episode"
	}
	return fmt.Sprintf("%d new episodes", n)
}

// SwitchPreferred makes another provider the series' preferred one, as
// library.SwitchPreferred does, and tells the tabs that asked how it went when it ends.
func (m *Manager) SwitchPreferred(ctx context.Context, req library.SwitchRequest) (*task.Future[tv.EpisodePlan], error) {
	lib, err := m.Library(ctx)
	if err != nil {
		return nil, err
	}
	f := lib.SwitchPreferred(req)
	m.announce(f.Handle, events.AudienceFrom(ctx), func() *events.Toast {
		_, err := f.Value(context.Background())
		name := m.seriesName(req.SeriesID)
		if err != nil {
			return &events.Toast{Type: events.ToastError, Title: "Couldn't switch " + name + " to " + provider.Label(req.Provider),
				Description: err.Error()}
		}
		return &events.Toast{Type: events.ToastSuccess, Title: "Switched " + name + " to " + provider.Label(req.Provider)}
	})
	return f, nil
}

// announcements are the operations whose ending is to be toasted, by operation id, each with
// the tabs to toast it to.
type announcements struct {
	mu   sync.Mutex
	tabs map[string][]string
}

// announce toasts the operation's ending to tab, with the toast toast returns, which waits for
// the operation to end. An operation already being announced (one this call joined) only gains
// the tab, so each tab that asked gets one toast. Without a tab there's nobody to tell: the
// scheduler and the CLI start work whose effects the pages show anyway. Operations always end,
// if only by the manager stopping, so this doesn't leak. One the manager stopped isn't
// announced, since no page is left to hear it.
func (m *Manager) announce(h *task.Handle, tab string, toast func() *events.Toast) {
	if tab == "" {
		return
	}
	a := &m.announcing
	a.mu.Lock()
	if tabs, already := a.tabs[h.ID()]; already {
		if !slices.Contains(tabs, tab) {
			a.tabs[h.ID()] = append(tabs, tab)
		}
		a.mu.Unlock()
		return
	}
	if a.tabs == nil {
		a.tabs = map[string][]string{}
	}
	a.tabs[h.ID()] = []string{tab}
	a.mu.Unlock()
	go func() {
		t := toast()
		// Taken only once the operation has ended, so a tab that joined meanwhile is included.
		a.mu.Lock()
		tabs := a.tabs[h.ID()]
		delete(a.tabs, h.ID())
		a.mu.Unlock()
		if m.ctx.Err() != nil || t == nil {
			return
		}
		for _, tab := range tabs {
			addressed := *t
			addressed.Audience, addressed.Task = tab, h.ID()
			m.events.Publish(events.Event{Topic: events.TopicToast, Toast: &addressed})
		}
	}()
}

// seriesName is a series' name for a message, or its id if it can't be read (it was removed,
// say).
func (m *Manager) seriesName(seriesID int64) string {
	if st, err := m.store(); err == nil {
		if s, err := st.Series(context.Background(), seriesID); err == nil {
			return s.Name
		}
	}
	return fmt.Sprintf("series %d", seriesID)
}

// searchSettings are the subscription settings that change what a search finds or how it
// ranks it, so changing one makes the saved candidates out of date.
var searchSettings = []string{"resolutions", "dynamic_range", "identifier", "search_string", "audio"}

// AckConflicts records that the user has seen the series' numbering conflicts between
// providers and is content with them, or withdraws that with acked false, and returns the
// series as it now is.
func (m *Manager) AckConflicts(ctx context.Context, seriesID int64, acked bool) (*tv.Series, error) {
	st, err := m.store()
	if err != nil {
		return nil, err
	}
	if err := st.AckConflicts(ctx, seriesID, acked); err != nil {
		return nil, err
	}
	log.Info("series conflicts acknowledged", "series", seriesID, "acked", acked)
	m.publishSeries(seriesID)
	return st.Series(ctx, seriesID)
}

// UpdateSubscription changes a series' subscription settings, given as setting names and
// their values in text, as a form or the command line has them, and returns the series as it
// now is. Settings and values that don't parse fail with ErrInvalid, and nothing changes. The
// preferred provider and the episode ordering aren't among them, since changing either means
// refetching the episodes: that's SwitchPreferred and SwitchOrdering.
//
// Changes are acted on. Unpausing asks for a check of the series, to pick up what it wanted
// while paused, and changing what a search finds asks for a forced one, since the saved
// candidates are what the old settings found. Pausing leaves a running download alone.
func (m *Manager) UpdateSubscription(ctx context.Context, seriesID int64, changes map[string]string) (*tv.Series, error) {
	return m.updateSubscription(ctx, seriesID, changes, false)
}

// UpdateSubscriptionDeferred is UpdateSubscription for a caller that expects more changes to
// follow, a settings panel being worked in. The changes are saved at once, but the check they
// call for waits: nothing searches until ReleaseDeferredCheck says the changes are done, or
// deferredWait passes without another. Several changes then ask for one check, and only if
// they left the series searching for something else than it was, so changing the resolutions and
// changing them back searches nothing.
func (m *Manager) UpdateSubscriptionDeferred(ctx context.Context, seriesID int64, changes map[string]string) (*tv.Series, error) {
	return m.updateSubscription(ctx, seriesID, changes, true)
}

func (m *Manager) updateSubscription(ctx context.Context, seriesID int64, changes map[string]string, held bool) (*tv.Series, error) {
	st, err := m.store()
	if err != nil {
		return nil, err
	}
	s, err := st.Series(ctx, seriesID)
	if err != nil {
		return nil, err
	}
	trimmed := make(map[string]string, len(changes))
	for k, v := range changes {
		trimmed[strings.TrimSpace(k)] = strings.TrimSpace(v)
	}
	changes = trimmed
	sub := s.Subscription
	// Sorted, so an error about several bad settings always names the same one.
	for _, key := range slices.Sorted(maps.Keys(changes)) {
		if err := setSubscriptionField(&sub, key, changes[key]); err != nil {
			return nil, err
		}
	}
	// Setting what's set already changes nothing, so it isn't acted on: a form that saves a
	// field whenever it loses focus would otherwise force a check each time.
	if sameSubscription(sub, s.Subscription) {
		log.Debug("subscription unchanged", "series", s.Name)
		return s, nil
	}
	if err := st.UpdateSubscription(ctx, seriesID, sub); err != nil {
		return nil, err
	}
	m.publishSeries(seriesID)
	if rankChanged(s.Subscription, sub) {
		// The search the change asks for may be held back, and only reaches wanted episodes,
		// so what's stored is ranked again now. A failure leaves the old ranking until the
		// next search, which is worth a word but not failing the change that's made.
		if err := m.RerankSeries(ctx, seriesID); err != nil {
			log.Warn("couldn't re-rank the series' stored candidates", "series", s.Name, "error", err)
		}
	}
	updated, err := st.Series(ctx, seriesID)
	if err != nil {
		return nil, err
	}

	if held {
		m.deferCheck(seriesID, s.Subscription)
		return updated, nil
	}
	if !updated.Paused {
		researched := slices.ContainsFunc(searchSettings, func(k string) bool { _, ok := changes[k]; return ok })
		switch {
		case researched:
			log.Debug("search settings changed, checking again", "series", updated.Name)
			m.Check(CheckRequest{SeriesIDs: []int64{seriesID}, Force: true})
		case s.Paused:
			log.Debug("series unpaused, checking it", "series", updated.Name)
			m.Check(CheckRequest{SeriesIDs: []int64{seriesID}})
		}
	}
	return updated, nil
}

// deferredWait is how long changes held back for more wait for the caller to say they're done,
// before the check goes ahead without it. Whoever holds them back may never say: the page was
// closed, or the phone went to sleep with the panel open.
const deferredWait = 2 * time.Minute

// deferred is the series whose check is being held back, by series id.
type deferred struct {
	mu     sync.Mutex
	series map[int64]*deferredCheck
}

// deferredCheck is a check being held back.
type deferredCheck struct {
	// before is the subscription as it was ahead of the first change held back. What the check
	// is for is measured against it, not against each change.
	before tv.Subscription
	timer  *time.Timer
}

// deferCheck holds back the check for a change made to a series that was subscribed as before.
// Every change starts the wait over.
func (m *Manager) deferCheck(seriesID int64, before tv.Subscription) {
	wait := cmp.Or(m.deferredWait, deferredWait)
	m.deferred.mu.Lock()
	defer m.deferred.mu.Unlock()
	if m.deferred.series == nil {
		m.deferred.series = map[int64]*deferredCheck{}
	}
	d := m.deferred.series[seriesID]
	if d == nil {
		d = &deferredCheck{before: before}
		d.timer = time.AfterFunc(wait, func() { m.ReleaseDeferredCheck(seriesID) })
		m.deferred.series[seriesID] = d
		return
	}
	d.timer.Reset(wait)
}

// ReleaseDeferredCheck asks for the check that changes made with UpdateSubscriptionDeferred
// held back, if they left one worth asking for. It does nothing when none are held back, so
// calling it for every panel that closes is fine.
//
// The check is forced if what a search finds or how it ranks it changed, and ordinary if the
// series was unpaused, as UpdateSubscription would have asked. A series that's paused now
// is left alone.
func (m *Manager) ReleaseDeferredCheck(seriesID int64) {
	m.deferred.mu.Lock()
	d := m.deferred.series[seriesID]
	delete(m.deferred.series, seriesID)
	m.deferred.mu.Unlock()
	if d == nil {
		return
	}
	d.timer.Stop()
	if m.ctx.Err() != nil {
		return
	}
	st, err := m.store()
	if err != nil {
		return
	}
	now, err := st.Series(m.ctx, seriesID)
	if err != nil {
		log.Debug("couldn't read the series to check it after its settings changed", "series", seriesID, "error", err)
		return
	}
	switch {
	case now.Paused:
	case searchChanged(d.before, now.Subscription):
		log.Debug("search settings changed, checking again", "series", now.Name)
		m.Check(CheckRequest{SeriesIDs: []int64{seriesID}, Force: true})
	case d.before.Paused:
		log.Debug("series unpaused, checking it", "series", now.Name)
		m.Check(CheckRequest{SeriesIDs: []int64{seriesID}})
	}
}

// searchChanged says whether two subscriptions would search differently. It's the settings in
// searchSettings.
func searchChanged(a, b tv.Subscription) bool {
	return !slices.Equal(a.Resolutions, b.Resolutions) || !slices.Equal(a.DynamicRange, b.DynamicRange) ||
		a.Identifier != b.Identifier || a.SearchString != b.SearchString ||
		!slices.Equal(a.Audio, b.Audio)
}

// rankChanged says whether two subscriptions rank the same stored candidates differently with
// nothing searched again: what they accept, and the audio preference. The other search
// settings change what a search matches, which only searching can redo.
func rankChanged(a, b tv.Subscription) bool {
	return !slices.Equal(a.Resolutions, b.Resolutions) || !slices.Equal(a.DynamicRange, b.DynamicRange) ||
		!slices.Equal(a.Audio, b.Audio)
}

// sameSubscription says whether two subscriptions are the same settings.
func sameSubscription(a, b tv.Subscription) bool {
	return reflect.DeepEqual(a, b) || (len(a.Audio) == 0 && len(b.Audio) == 0 && reflect.DeepEqual(withoutAudio(a), withoutAudio(b)))
}

// withoutAudio is s with no audio preference, so a nil and an empty one compare equal.
func withoutAudio(s tv.Subscription) tv.Subscription {
	s.Audio = nil
	return s
}

// setSubscriptionField sets one subscription setting from its text form.
func setSubscriptionField(sub *tv.Subscription, key, value string) error {
	var err error
	switch key {
	case "ordering":
		return invalidf("the episode ordering is changed by switching orderings, which fetches the episodes again")
	case "resolutions":
		sub.Resolutions, err = tv.ParseResolutions(value)
	case "dynamic_range":
		sub.DynamicRange, err = tv.ParseDynamicRanges(value)
	case "quality":
		return invalidf("quality is now resolutions, a list such as resolutions=UHD,HD")
	case "path":
		if value == "" {
			return invalidf("path can't be empty")
		}
		sub.Path = value
	case "identifier":
		sub.Identifier, err = tv.ParseIdentifier(value)
	case "search_string":
		sub.SearchString = value
	case "audio":
		sub.Audio, err = tv.ParseAudio(value)
	case "flat":
		sub.Flat, err = loader.ParseBool(value)
	case "paused":
		sub.Paused, err = loader.ParseBool(value)
	case "warn_conflicts":
		sub.WarnConflicts, err = loader.ParseBool(value)
	case "provider", "preferred":
		return invalidf("the preferred provider is changed by switching providers, not as a setting")
	default:
		return invalidf("%q is not a subscription setting", key)
	}
	if err != nil {
		return invalidf("%s: %v", key, err)
	}
	return nil
}

// RemoveSeries unsubscribes from a series and returns what it was. Downloaded episodes are
// left where they are, but partial downloads are deleted: with the series gone, nothing would
// ever resume them or find them to clean up. Downloads of the series running in this process
// are stopped first. One running in another process stops at its next heartbeat.
func (m *Manager) RemoveSeries(ctx context.Context, seriesID int64) (*tv.Series, error) {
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
	ids := make([]int64, len(eps))
	for i, e := range eps {
		ids[i] = e.ID
	}
	// Removal takes the candidates with it, so a running download has lost its lease. Making
	// it notice now, and waiting until it has, means it can't be writing a partial after the
	// partial is deleted, or creating one that nothing would ever find.
	temps, err := st.RemoveSeries(ctx, s.ID)
	if err != nil {
		return nil, err
	}
	log.Info("series removed", "series", s.Name, "id", s.ID)
	m.publishSeries(s.ID)
	m.publishQueue()
	if d := m.existingDownloader(); d != nil {
		d.Recheck(ids)
	}
	m.waitForDownloads(ctx, ids)
	// The series is gone from the store, so its own directory is named explicitly: a series
	// outside the library keeps its partials beside its files.
	cfg := m.config(ctx)
	roots := append(libpath.Roots(ctx, cfg, st), libpath.SeriesDir(cfg, s))
	for _, p := range temps {
		// The store recorded these, but a file in the library is too valuable to trust a path to
		// have been recorded correctly, so only a partial that's ours and in the library goes.
		if err := libpath.RemovePartial(p, roots...); err == nil {
			log.Info("deleted a partial download of the removed series", "path", p)
		} else if !errors.Is(err, libpath.ErrNotOurPartial) {
			log.Info("couldn't delete a partial download", "path", p, "error", err)
		}
	}
	return s, nil
}

// downloadsOf returns this process's running download operations for any of the episodes.
func (m *Manager) downloadsOf(episodeIDs []int64) []*task.Handle {
	want := map[string]bool{}
	for _, id := range episodeIDs {
		want[downloadKey(id)] = true
	}
	var out []*task.Handle
	for _, h := range m.tasks.List() {
		if h.Kind() == task.KindDownload && want[h.Key()] {
			out = append(out, h)
		}
	}
	return out
}

// existingDownloader returns the downloader if one has been built. Without one, nothing is
// downloading in this process.
func (m *Manager) existingDownloader() *download.Downloader {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.downloader
}

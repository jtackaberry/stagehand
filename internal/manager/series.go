package manager

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"go.urandom.ca/stagehand/internal/config/loader"
	"go.urandom.ca/stagehand/internal/download"
	"go.urandom.ca/stagehand/internal/events"
	"go.urandom.ca/stagehand/internal/library"
	"go.urandom.ca/stagehand/internal/log"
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
// check. The future's value is the new series' id. Every open web page is told with a toast
// when it's added: the page that asked may be long gone, and others want to know.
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
		name := req.Provider + ":" + req.ID
		if st, err := m.store(); err == nil {
			if s, err := st.Series(context.Background(), id); err == nil {
				name = s.Name
			}
		}
		m.events.Publish(events.Event{Topic: events.TopicToast, Toast: &events.Toast{
			Type: events.ToastSuccess, Title: "Added " + name}})
	}()
	return f, nil
}

// searchSettings are the subscription settings that change what a search finds or how it
// ranks it, so changing one makes the saved candidates out of date.
var searchSettings = []string{"quality", "identifier", "search_string", "audio"}

// UpdateSubscription changes a series' subscription settings, given as setting names and
// their values in text, as a form or the command line has them, and returns the series as it
// now is. Settings and values that don't parse fail with ErrInvalid, and nothing changes. The
// preferred provider isn't among them, since changing it means refetching the episodes:
// that's library.SwitchPreferred.
//
// Changes are acted on. Unpausing asks for a check of the series, to pick up what it wanted
// while paused, and changing what a search finds asks for a forced one, since the saved
// candidates are what the old settings found. Pausing leaves a running download alone.
func (m *Manager) UpdateSubscription(ctx context.Context, seriesID int64, changes map[string]string) (*tv.Series, error) {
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
	if err := st.UpdateSubscription(ctx, seriesID, sub); err != nil {
		return nil, err
	}
	m.publishSeries(seriesID)
	updated, err := st.Series(ctx, seriesID)
	if err != nil {
		return nil, err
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

// setSubscriptionField sets one subscription setting from its text form.
func setSubscriptionField(sub *tv.Subscription, key, value string) error {
	var err error
	switch key {
	case "ordering":
		sub.Ordering = value
	case "quality":
		sub.Quality, err = tv.ParseQuality(value)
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

// removeWait bounds how long RemoveSeries waits for the series' downloads to stop. They stop
// within a read once their lease is gone, so this is only a guard against a wedged one.
const removeWait = 30 * time.Second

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
	running := m.downloadsOf(ids)
	if d := m.existingDownloader(); d != nil {
		d.Recheck(ids)
	}
	wctx, cancel := context.WithTimeout(ctx, removeWait)
	defer cancel()
	for _, h := range running {
		select {
		case <-h.Finished():
		case <-wctx.Done():
			log.Info("a download of the removed series hasn't stopped yet", "task", h.ID())
		}
	}
	// The series is gone from the store, so its own directory is named explicitly: a series
	// outside the library keeps its partials beside its files.
	cfg := m.config(ctx)
	roots := append(download.LibraryRoots(ctx, cfg, st), download.SeriesDir(cfg, s))
	for _, p := range temps {
		// The store recorded these, but a file in the library is too valuable to trust a path to
		// have been recorded correctly, so only a partial that's ours and in the library goes.
		if err := download.RemovePartial(p, roots...); err == nil {
			log.Info("deleted a partial download of the removed series", "path", p)
		} else if !errors.Is(err, download.ErrNotOurPartial) {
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

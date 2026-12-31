// Package manager pulls the domain packages together and runs Stagehand.
//
// It's the one place that knows how to build the providers, the library, the searchers and the
// downloader from configuration, and the operations the CLI and the web UI call live here, so
// neither assembles those pieces itself. Wherever two packages need gluing (search and the
// store, say), the glue lives here, which keeps the packages below free of each other.
package manager

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"go.urandom.ca/stagehand/internal/app"
	"go.urandom.ca/stagehand/internal/config"
	"go.urandom.ca/stagehand/internal/download"
	"go.urandom.ca/stagehand/internal/events"
	"go.urandom.ca/stagehand/internal/library"
	"go.urandom.ca/stagehand/internal/log"
	"go.urandom.ca/stagehand/internal/provider"
	"go.urandom.ca/stagehand/internal/store"
	"go.urandom.ca/stagehand/internal/task"
	"go.urandom.ca/stagehand/internal/tv"
)

// ErrConfig means the configuration doesn't allow what was asked, such as a search with no
// searchers enabled. It's for the user to fix, not a fault.
var ErrConfig = errors.New("configuration")

// configError is an ErrConfig whose message is only the problem, since "configuration" in front
// of "no searchers are enabled (searchers.enabled)" says nothing the key doesn't. It unwraps to
// whatever it was made from, so a caller can still look for the underlying cause.
type configError struct{ err error }

func (e configError) Error() string        { return e.err.Error() }
func (e configError) Unwrap() error        { return e.err }
func (e configError) Is(target error) bool { return target == ErrConfig }

// configErrorf returns an error that is ErrConfig, formatted as fmt.Errorf does.
func configErrorf(format string, args ...any) error {
	return configError{fmt.Errorf(format, args...)}
}

// Options configure a Manager.
type Options struct {
	// UserAgent identifies us to providers and indexers.
	UserAgent string
	// HTTPCache uses the development response cache for provider and search calls. Downloads
	// never use it.
	HTTPCache bool
	// Events is where the manager announces changes, for live views to follow. Nil gives the
	// manager a bus of its own, which nothing outside hears unless it asks Events for it.
	Events *events.Bus
}

// Manager holds the constructed components.
//
// Components are built on first use rather than in New, so a command that never talks to a
// provider doesn't fail because one is misconfigured. The error surfaces from the operation
// that needed it instead. Searchers are the exception: they're cheap, so they're built per
// search (over one shared client) and pick up changed credentials or searchers.enabled
// without a restart.
type Manager struct {
	app    *app.App
	opts   Options
	events *events.Bus
	tasks  *task.Registry
	cancel context.CancelFunc
	loop   *loop
	queue  *queue
	// ctx is the manager's lifetime, and background holds the work started under it that
	// outlives the call that started it (a library update after deleting files, say), which
	// Close waits for.
	ctx        context.Context
	background sync.WaitGroup
	external   externalWatch
	// announcing holds the operations whose ending will be announced with a toast, each with
	// the tabs that asked for it, so that a tab joining one already running gets its own toast
	// and none gets two.
	announcing announcements
	// deferred holds the checks that changes to subscriptions are holding back, and
	// deferredWait how long they wait for more changes (zero is the default, which tests
	// shorten).
	deferred     deferred
	deferredWait time.Duration
	// tvdirMove is the change of misc.tvdir under way, if there is one.
	tvdirMove tvdirMove
	// credentials serialises the saves of secrets and of the settings saying where they're
	// sent, so that checking a destination against its secret and saving it can't interleave
	// with another save of either.
	credentials sync.Mutex
	// stale says the settings the providers and library were built from have changed, so
	// they're to be built again on next use.
	stale atomic.Bool

	mu         sync.Mutex
	providers  *provider.Registry
	library    *library.Library
	downloader *download.Downloader
	searchHTTP *http.Client
}

// New builds a manager over an opened app. The app's store may be nil, for commands that only
// talk to providers, and then anything needing the store fails with store.ErrNotInitialized.
// Operations run under ctx, so cancelling it stops them.
func New(ctx context.Context, a *app.App, opts Options) *Manager {
	ctx, cancel := context.WithCancel(ctx)
	bus := opts.Events
	if bus == nil {
		bus = events.New()
	}
	m := &Manager{app: a, opts: opts, events: bus, tasks: task.NewRegistry(ctx), cancel: cancel,
		loop: newLoop(), queue: newQueue(), ctx: ctx}
	m.tasks.Observe(m.publishTask)
	if a.Settings != nil {
		a.Settings.Observe(m.observeSettings)
		a.Settings.ObserveStored(m.observeStoredSettings)
	}
	return m
}

// Close stops running operations and waits for them, then pauses this process's download
// claims so the next process resumes them at once. Operations see the process stopping, not a
// user's cancel, so a download is paused rather than discarded. ctx bounds the wait. Close
// doesn't close the app, which the caller owns.
func (m *Manager) Close(ctx context.Context) error {
	m.cancel()
	err := m.tasks.Wait(ctx)
	if werr := waitGroup(ctx, &m.background); werr != nil {
		err = errors.Join(err, werr)
	}
	m.mu.Lock()
	d := m.downloader
	m.mu.Unlock()
	if d != nil {
		// A context of its own, since the wait may have used up ctx, and a wait that timed
		// out is exactly when pausing matters most: the claims would otherwise sit until
		// their leases go stale.
		pctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if perr := d.Pause(pctx); perr != nil {
			log.Info("couldn't pause downloads", "error", perr)
			err = errors.Join(err, perr)
		}
	}
	return err
}

// inBackground runs fn on its own goroutine, under a context that ends with the manager, and
// has Close wait for it. It's for follow-up work the caller shouldn't wait on, which a command
// exiting straight after mustn't cut short either.
func (m *Manager) inBackground(fn func(ctx context.Context)) {
	m.background.Go(func() { fn(m.ctx) })
}

// waitGroup waits for wg, or until ctx is done.
func waitGroup(ctx context.Context, wg *sync.WaitGroup) error {
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// App is what the manager was built over.
func (m *Manager) App() *app.App { return m.app }

// Events is the bus the manager announces changes on.
func (m *Manager) Events() *events.Bus { return m.events }

func (m *Manager) config(ctx context.Context) config.Root { return m.app.Settings.Config(ctx) }

// rangeDefaults is what a new series starts from, as the settings have it now. Settings that
// can't be read as lists fall back to the built-in ones, which only happens to a caller that
// didn't load the configuration through its validation.
func (m *Manager) rangeDefaults(ctx context.Context) library.UserRange {
	rs, ds, err := m.config(ctx).Defaults.Range()
	if err != nil {
		log.Warn("defaults for new series are unusable, using the built-in ones", "error", err)
		return library.BuiltinRange()
	}
	return library.UserRange{Resolutions: rs, DynamicRange: ds}
}

// RangeDefaults is what a new series starts from, as the settings have it now.
func (m *Manager) RangeDefaults(ctx context.Context) library.UserRange { return m.rangeDefaults(ctx) }

// SaveRangeDefaults stores the resolutions and dynamic range a new series starts from
// (defaults.resolutions and defaults.dynamic_range), as database overrides like any other
// setting changed from the interface. Both lists are checked before either is stored, so a
// refusal leaves the old pair as it was.
func (m *Manager) SaveRangeDefaults(ctx context.Context, rs tv.Resolutions, ds tv.DynamicRanges) error {
	if err := rs.Validate(); err != nil {
		return fmt.Errorf("resolutions: %w", err)
	}
	if err := ds.Validate(); err != nil {
		return fmt.Errorf("dynamic range: %w", err)
	}
	if err := m.app.Settings.Set(ctx, "defaults.resolutions", rs.String()); err != nil {
		return err
	}
	if err := m.app.Settings.Set(ctx, "defaults.dynamic_range", ds.String()); err != nil {
		return err
	}
	log.Info("saved defaults for new series", "resolutions", rs.String(), "dynamic_range", ds.String())
	return nil
}

func (m *Manager) store() (store.Store, error) {
	if m.app.Store == nil {
		return nil, store.ErrNotInitialized
	}
	return m.app.Store, nil
}

// Providers returns the enabled providers, which share one HTTP client.
func (m *Manager) Providers(ctx context.Context) (*provider.Registry, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.providersLocked(ctx)
}

// dropStaleLocked forgets the providers and library when the settings they were built from
// have changed. Call it with m.mu held.
func (m *Manager) dropStaleLocked() {
	if m.stale.Swap(false) {
		m.providers, m.library = nil, nil
	}
}

func (m *Manager) providersLocked(ctx context.Context) (*provider.Registry, error) {
	m.dropStaleLocked()
	if m.providers != nil {
		return m.providers, nil
	}
	cfg := m.config(ctx)
	client, err := m.client(cfg, purposeProviders)
	if err != nil {
		return nil, err
	}
	registry, err := provider.NewRegistry(provider.Options{
		Enabled: cfg.Providers.Enabled,
		Client:  client,
		TheTVDB: provider.TheTVDBOptions{PIN: cfg.Providers.TheTVDB.PIN, Language: cfg.Misc.Language},
	})
	if err != nil {
		return nil, configErrorf("%w", err)
	}
	m.providers = registry
	return registry, nil
}

// Library returns the series library.
func (m *Manager) Library(ctx context.Context) (*library.Library, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.dropStaleLocked()
	if m.library != nil {
		return m.library, nil
	}
	st, err := m.store()
	if err != nil {
		return nil, err
	}
	providers, err := m.providersLocked(ctx)
	if err != nil {
		return nil, err
	}
	// The separator and language are captured here, and a change to either has the library
	// built again (see applySettings).
	cfg := m.config(ctx)
	images, err := m.client(cfg, purposeProviders)
	if err != nil {
		return nil, err
	}
	m.library = library.New(st, providers, m.tasks, library.Options{Separator: cfg.Naming.Separator,
		Images: images, Language: cfg.Misc.Language, Defaults: m.rangeDefaults, Changed: m.publishSeries})
	return m.library, nil
}

// Downloader returns this process's downloader. There's one per manager, since its owner token
// is what identifies this process's claims.
func (m *Manager) Downloader(ctx context.Context) (*download.Downloader, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.downloader != nil {
		return m.downloader, nil
	}
	st, err := m.store()
	if err != nil {
		return nil, err
	}
	d, err := m.newDownloader(ctx, st)
	if err != nil {
		return nil, err
	}
	m.downloader = d
	return d, nil
}

// Promote makes undecided episodes that have aired wanted, judging obsolescence by
// misc.obsolete_days, and returns how many it promoted.
func (m *Manager) Promote(ctx context.Context) (int, error) {
	lib, err := m.Library(ctx)
	if err != nil {
		return 0, err
	}
	window := time.Duration(m.config(ctx).Misc.ObsoleteDays) * 24 * time.Hour
	return lib.Promote(ctx, window)
}

// SetEpisodeStatus changes episodes' status and acts on it: episodes that became searchable
// (forced, or needed and aired) are checked for soon, while Run is running. A download of an
// episode that stopped being wanted stops and its partial is deleted, as are any the episode's
// candidates left from an earlier pause or failure: a download stops at once in this process,
// and at its next heartbeat in another. A browser tab that asked (events.AudienceFrom) is told
// if that check can't search.
func (m *Manager) SetEpisodeStatus(ctx context.Context, ids []int64, status tv.Status) error {
	st, err := m.store()
	if err != nil {
		return err
	}
	if err := st.SetEpisodeStatus(ctx, ids, status); err != nil {
		return err
	}
	m.publishEpisodes(ctx, ids)
	if !status.Wanted() {
		// A download in progress deletes its own partial as it stops, and discardPartials
		// leaves it alone while its claim is active.
		m.discardPartials(ctx, st, ids)
		if d := m.existingDownloader(); d != nil {
			d.Recheck(ids)
		}
		return nil
	}
	// The status is set by now, so a failure from here on only costs the prompt check, and the
	// next scheduled one picks the episodes up anyway.
	now := time.Now()
	series := map[int64]bool{}
	for _, id := range ids {
		ep, err := st.Episode(ctx, id)
		if err != nil {
			log.Debug("not checking for a newly wanted episode", "episode_id", id, "error", err)
			continue
		}
		if series[ep.SeriesID] {
			continue
		}
		s, err := st.Series(ctx, ep.SeriesID)
		if err != nil {
			log.Debug("not checking for a newly wanted episode", "episode_id", id, "error", err)
			continue
		}
		if status == tv.StatusNeedForced || ep.Aired(now, s.Schedule()) {
			series[ep.SeriesID] = true
		}
	}
	if len(series) > 0 {
		m.Check(CheckRequest{SeriesIDs: slices.Sorted(maps.Keys(series)), Tab: events.AudienceFrom(ctx)})
	}
	return nil
}

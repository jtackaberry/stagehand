package manager

import (
	"context"
	"math/rand/v2"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"go.urandom.ca/stagehand/internal/config"
	"go.urandom.ca/stagehand/internal/download"
	"go.urandom.ca/stagehand/internal/log"
	"go.urandom.ca/stagehand/internal/store"
	"go.urandom.ca/stagehand/internal/task"
)

// tick is how often the loop looks at the schedule and the configuration. A minute is plenty
// for a schedule measured in hours, and rereading everything each time leaves no state to go
// stale when the configuration changes.
const tick = time.Minute

// loop is the long-running part of a manager: the pending check request, and the wakes for the
// loop and the queue processor. Both wakes are buffered channels of one, so a wake that
// arrives while one is pending is absorbed by it, since the pending one sees the same state.
type loop struct {
	mu        sync.Mutex
	pending   scope
	syncAsked bool
	wake      chan struct{}
	drain     chan struct{}
	// draining is set while the queue processor is draining.
	draining atomic.Bool
	// started, when set, hears about each cycle the loop starts. It's for tests, which can
	// then watch the schedule without anything a cycle does touching the network.
	started func(cycleOptions)
}

func newLoop() *loop {
	return &loop{wake: make(chan struct{}, 1), drain: make(chan struct{}, 1)}
}

func poke(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

// Check asks for an episode check soon. It returns at once, and requests made while one is
// pending or running merge into one, which runs when the current cycle ends. A request made
// before Run starts waits for it, and without Run it does nothing.
func (m *Manager) Check(req CheckRequest) {
	m.loop.mu.Lock()
	m.loop.pending.add(req)
	m.loop.mu.Unlock()
	poke(m.loop.wake)
}

// Sync asks for a metadata sync soon, whether or not one is due. Like Check, it's acted on by
// Run.
func (m *Manager) Sync() {
	m.loop.mu.Lock()
	m.loop.syncAsked = true
	m.loop.mu.Unlock()
	poke(m.loop.wake)
}

// Run runs the schedule until ctx is cancelled: a check at startup and at each of
// searchers.hours, a metadata sync whenever one is due, and the queue processor downloading
// what the checks find. ctx must be the one the manager was created with: the downloads Run
// starts belong to the manager, and only its context stops them. Run is for calling once per
// manager, since a second would share its pending requests and race it to start cycles.
func (m *Manager) Run(ctx context.Context) error {
	var wg sync.WaitGroup
	wg.Go(func() { m.processQueue(ctx) })
	defer wg.Wait()

	// The startup check, and the drain that resumes downloads interrupted last time, rather
	// than waiting for the first scheduled hour. That drain and the one after the startup
	// check can each try a failing candidate, which spends two attempts that first time
	// rather than one: the price of resuming at once instead of after the search.
	poke(m.loop.drain)
	m.Check(CheckRequest{})

	ticker := time.NewTicker(tick)
	defer ticker.Stop()
	var (
		next time.Time
		// A sentinel, so the first pass always schedules, even when the hours are empty.
		hours   = []int{-1}
		running *task.Future[CycleResult]
		checked bool
		logging = loggingOf(m.config(ctx))
	)
	for {
		now := time.Now()
		cfg := m.config(ctx)
		if l := loggingOf(cfg); l != logging {
			logging = l
			// Said before it takes effect, so lowering the level doesn't hide its own news.
			log.Info("logging changing", "loglevel", cfg.Misc.LogLevel, "file", l.file)
			m.app.ApplyLogging(ctx)
		}

		// The minute is chosen afresh for each check, so checks don't all land on the hour.
		if !slices.Equal(cfg.Searchers.Hours, hours) {
			hours = slices.Clone(cfg.Searchers.Hours)
			next = nextCheck(now, hours, rand.IntN(60))
			logNext(next)
		}
		if !next.IsZero() && !now.Before(next) {
			// After the machine has slept through several slots, one check covers them all.
			for !next.IsZero() && !now.Before(next) {
				next = nextCheck(next, hours, rand.IntN(60))
			}
			m.Check(CheckRequest{})
			logNext(next)
		}

		// A download whose process died holds its claim until the lease lapses, a minute on,
		// which is after the startup drain when the process restarts quickly. Resuming it then
		// means not waiting for the next check, hours away.
		if !m.loop.draining.Load() && m.resumable(ctx, cfg) {
			poke(m.loop.drain)
		}

		if running != nil {
			select {
			case <-running.Finished():
				if _, err := running.Value(ctx); err != nil && ctx.Err() == nil {
					log.Warn("check failed", "error", err)
				}
				// What the check found is the queue processor's to download.
				if checked {
					poke(m.loop.drain)
				}
				running = nil
			default:
			}
		}
		if running == nil && ctx.Err() == nil {
			m.loop.mu.Lock()
			sc, syncAsked := m.loop.pending, m.loop.syncAsked
			m.loop.pending, m.loop.syncAsked = scope{}, false
			m.loop.mu.Unlock()
			doSync := syncAsked || m.syncIsDue(ctx, now)
			if doSync || !sc.empty() {
				checked = !sc.empty()
				opts := cycleOptions{sync: doSync, check: sc}
				if m.loop.started != nil {
					m.loop.started(opts)
				}
				running = m.cycle(opts)
			}
		}

		var finished <-chan struct{}
		if running != nil {
			finished = running.Finished()
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		case <-m.loop.wake:
		case <-finished:
		}
	}
}

// RunOnce runs one full cycle and drains the queue: a metadata sync if one is due, promotion,
// a check of every series (ignoring searchers.results_ttl when forced), and downloading.
func (m *Manager) RunOnce(ctx context.Context, force bool) (CycleResult, error) {
	res, err := m.cycle(cycleOptions{sync: m.syncIsDue(ctx, time.Now()),
		check: scope{all: true, forceAll: force}}).Value(ctx)
	if err != nil {
		return res, err
	}
	results, err := m.Drain(ctx, DrainOptions{})
	for _, r := range results {
		if r.Retrieved() {
			res.Retrieved++
		}
	}
	if err == nil {
		// Interrupted downloads are paused, which Drain doesn't count as failing, but the
		// cycle didn't finish.
		err = ctx.Err()
	}
	return res, err
}

// processQueue drains the queue whenever it's woken: at startup, which resumes downloads
// interrupted last time, and after each check. It isn't woken on a timer. A failed candidate
// stays selectable until it's out of attempts, so draining every few minutes through a network
// outage would spend every attempt in no time, where once per check spends one.
func (m *Manager) processQueue(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-m.loop.drain:
		}
		m.loop.draining.Store(true)
		results, err := m.Drain(ctx, DrainOptions{})
		m.loop.draining.Store(false)
		if err != nil && ctx.Err() == nil {
			log.Info("the download queue stopped early", "error", err)
		}
		retrieved := 0
		for _, r := range results {
			if r.Retrieved() {
				retrieved++
			}
		}
		if retrieved > 0 {
			log.Info("downloads finished", "retrieved", retrieved)
		}
	}
}

// resumable reports whether the queue holds a download some process abandoned, which a drain
// would resume.
func (m *Manager) resumable(ctx context.Context, cfg config.Root) bool {
	st, err := m.store()
	if err != nil {
		return false
	}
	items, err := st.Queue(ctx, cfg.Retrievers.MaxAttempts, time.Now().Add(-download.StaleAfter))
	if err != nil {
		log.Debug("can't read the queue", "error", err)
		return false
	}
	return slices.ContainsFunc(items, func(it store.QueueItem) bool { return it.Resume })
}

// syncIsDue reports whether any enabled provider is due a metadata sync.
func (m *Manager) syncIsDue(ctx context.Context, now time.Time) bool {
	st, err := m.store()
	if err != nil {
		return false
	}
	providers, err := m.Providers(ctx)
	if err != nil {
		return false
	}
	for _, name := range providers.Names() {
		state, err := st.ProviderState(ctx, name)
		if err != nil {
			log.Warn("can't read sync state", "provider", name, "error", err)
			continue
		}
		if syncDue(now, state) {
			return true
		}
	}
	return false
}

func logNext(next time.Time) {
	if next.IsZero() {
		log.Info("no episode checks scheduled (searchers.hours is empty)")
		return
	}
	log.Info("next episode check", "at", next.Format("2006-01-02 15:04 MST"))
}

// loggingState is the part of the configuration logging is set up from.
type loggingState struct{ level, file string }

func loggingOf(cfg config.Root) loggingState {
	return loggingState{cfg.Misc.LogLevel, cfg.Misc.LogFile()}
}

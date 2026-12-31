package manager

import (
	"context"
	"math/rand/v2"
	"slices"
	"sync"
	"time"

	"go.urandom.ca/stagehand/internal/config"
	"go.urandom.ca/stagehand/internal/log"
	"go.urandom.ca/stagehand/internal/task"
)

// tick is how often the loop looks at the schedule and the configuration. A minute is plenty
// for a schedule measured in hours, and rereading everything each time leaves no state to go
// stale when the configuration changes.
const tick = time.Minute

// loop is the scheduling part of a manager: the pending check request and the loop's wake. The
// wake is a buffered channel of one, so a wake that arrives while one is pending is absorbed by
// it, since the pending one sees the same state.
type loop struct {
	mu        sync.Mutex
	pending   scope
	syncAsked bool
	// waiting are the channels Check handed out for the pending requests, closed when the
	// cycle that takes them starts.
	waiting []chan struct{}
	wake    chan struct{}
	// running is set while Run runs, and next is when its next scheduled check is due, zero
	// when none is scheduled.
	running bool
	next    time.Time
	// started, when set, hears about each cycle the loop starts. It's for tests, which can
	// then watch the schedule without anything a cycle does touching the network.
	started func(cycleOptions)
}

func newLoop() *loop {
	return &loop{wake: make(chan struct{}, 1)}
}

func poke(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

// Check asks for an episode check soon. Requests made while one is pending or running merge
// into one, which runs when the current cycle ends. A request made before Run starts waits for
// it, and without Run it does nothing.
//
// It returns at once, with a channel closed once a check covering the request is under way:
// one already running, or the cycle the request starts. Without Run it never closes, so wait
// on it only for as long as there's a point. It's for a button that would otherwise look idle
// between being pressed and the check's own event.
func (m *Manager) Check(req CheckRequest) <-chan struct{} {
	started := make(chan struct{})
	// Looked at before taking the loop's lock, so that lock is never held over the task
	// registry's. A check ending in between only means the channel waits for the next one.
	covered := m.checkCovers(req)
	m.loop.mu.Lock()
	m.loop.pending.add(req)
	if covered {
		close(started)
	} else {
		m.loop.waiting = append(m.loop.waiting, started)
	}
	m.loop.mu.Unlock()
	poke(m.loop.wake)
	return started
}

// NextCheck returns when the next scheduled check is due. It's unknown (false) when Run isn't
// running, as in a CLI command, or when searchers.hours schedules none.
func (m *Manager) NextCheck() (time.Time, bool) {
	m.loop.mu.Lock()
	defer m.loop.mu.Unlock()
	return m.loop.next, m.loop.running && !m.loop.next.IsZero()
}

// setNext records when the loop's next scheduled check is due, for NextCheck.
func (l *loop) setNext(next time.Time) {
	l.mu.Lock()
	l.next = next
	l.mu.Unlock()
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
	// The queue processor starts at once, resuming downloads interrupted last time rather than
	// waiting for the startup check. That and the check finishing can each try a failing
	// candidate, which spends two attempts that first time rather than one: the price of
	// resuming at once instead of after the search.
	var wg sync.WaitGroup
	wg.Go(func() {
		if _, err := m.serve(ctx, serveOptions{}); err != nil && ctx.Err() == nil {
			log.Warn("the download queue stopped", "error", err)
		}
	})
	defer wg.Wait()

	m.loop.mu.Lock()
	m.loop.running = true
	m.loop.mu.Unlock()
	defer func() {
		m.loop.mu.Lock()
		m.loop.running, m.loop.next = false, time.Time{}
		m.loop.mu.Unlock()
	}()

	m.Check(CheckRequest{})

	ticker := time.NewTicker(tick)
	defer ticker.Stop()
	var (
		next time.Time
		// A sentinel, so the first pass always schedules, even when the hours are empty.
		hours   = []int{-1}
		running *task.Future[CycleResult]
		checked bool
	)
	for {
		now := time.Now()
		// Reading the settings each pass is also what notices a change another process
		// stored, once the cache expires, and the change is applied as it's noticed (see
		// applySettings). The hours are the loop's own to act on.
		cfg := m.config(ctx)

		// The minute is chosen afresh for each check, so checks don't all land on the hour.
		if !slices.Equal(cfg.Searchers.Hours, hours) {
			hours = slices.Clone(cfg.Searchers.Hours)
			next = nextCheck(now, hours, rand.IntN(60))
			m.loop.setNext(next)
			logNext(next)
		}
		if !next.IsZero() && !now.Before(next) {
			// After the machine has slept through several slots, one check covers them all.
			for !next.IsZero() && !now.Before(next) {
				next = nextCheck(next, hours, rand.IntN(60))
			}
			m.Check(CheckRequest{})
			m.loop.setNext(next)
			logNext(next)
		}

		if running != nil {
			select {
			case <-running.Finished():
				if _, err := running.Value(ctx); err != nil && ctx.Err() == nil {
					log.Warn("check failed", "error", err)
				}
				// What the check found is the queue processor's to download, and episodes it
				// held back after failing get another go, now there may be more to try.
				if checked && m.queue.release() {
					log.Info("download queue resumed after a check")
					m.publishQueue()
				}
				running = nil
			default:
			}
		}
		if running == nil && ctx.Err() == nil {
			m.loop.mu.Lock()
			sc, syncAsked, waiting := m.loop.pending, m.loop.syncAsked, m.loop.waiting
			m.loop.pending, m.loop.syncAsked, m.loop.waiting = scope{}, false, nil
			m.loop.mu.Unlock()
			doSync := syncAsked || m.syncIsDue(ctx, now)
			if doSync || !sc.empty() {
				checked = !sc.empty()
				opts := cycleOptions{sync: doSync, check: sc}
				if m.loop.started != nil {
					m.loop.started(opts)
				}
				running = m.cycle(opts)
				// Only the cycle that takes a request answers for it, even when one already
				// running covers the same series, since that one may have read the episodes
				// before whatever prompted the request.
				for _, tab := range sc.tabs {
					m.announceCheck(running.Handle, tab)
				}
			}
			// Closed once the cycle's task exists, so a page rendered then shows it running.
			for _, ch := range waiting {
				close(ch)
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
type loggingState struct {
	level, file string
	buffer      int
}

func loggingOf(cfg config.Root) loggingState {
	return loggingState{cfg.Misc.LogLevel, cfg.Misc.LogFile(), cfg.Misc.LogBuffer}
}

package manager

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"go.urandom.ca/stagehand/internal/events"
	"go.urandom.ca/stagehand/internal/library"
	"go.urandom.ca/stagehand/internal/log"
	"go.urandom.ca/stagehand/internal/search"
	"go.urandom.ca/stagehand/internal/store"
	"go.urandom.ca/stagehand/internal/task"
	"go.urandom.ca/stagehand/internal/tv"
)

// CheckRequest asks for an episode check: a search for the wanted episodes of every series, or
// only the named ones, then a drain of the queue.
type CheckRequest struct {
	// SeriesIDs limits the check to these series. Empty checks every series.
	SeriesIDs []int64
	// Force searches even for episodes searched within searchers.results_ttl.
	Force bool
	// Tab is the browser tab whose user asked, which is told with a toast if the check can't
	// search. Empty when nobody is waiting to hear: the scheduler, say.
	Tab string
}

// SeriesBusy says what's under way for one series, for the buttons that start each.
type SeriesBusy struct {
	// Refreshing is a refresh of the series, alone or with every series, or a switch of its
	// episode ordering, which refreshes it.
	Refreshing bool
	// Checking is a check covering the series.
	Checking bool
	// Switching is a switch of its preferred provider.
	Switching bool
}

// SeriesBusy says what's under way for the series.
func (m *Manager) SeriesBusy(seriesID int64) SeriesBusy {
	var b SeriesBusy
	for _, h := range m.tasks.List() {
		if sc := h.Scope(); !sc.All && !slices.Contains(sc.SeriesIDs, seriesID) {
			continue
		}
		switch {
		case h.Kind() == task.KindCheck:
			b.Checking = true
		case library.IsSwitch(h, seriesID):
			b.Switching = true
		case h.Kind() == task.KindRefresh:
			b.Refreshing = true
		}
	}
	return b
}

// Checking reports whether an episode check is running, whoever started it.
func (m *Manager) Checking() bool {
	return slices.ContainsFunc(m.tasks.List(), func(h *task.Handle) bool { return h.Kind() == task.KindCheck })
}

// checkCovers reports whether a check running now covers everything req asks about.
func (m *Manager) checkCovers(req CheckRequest) bool {
	for _, h := range m.tasks.List() {
		if h.Kind() != task.KindCheck {
			continue
		}
		sc := h.Scope()
		if sc.All || len(req.SeriesIDs) > 0 && !slices.ContainsFunc(req.SeriesIDs, func(id int64) bool {
			return !slices.Contains(sc.SeriesIDs, id)
		}) {
			return true
		}
	}
	return false
}

// scope is what a cycle checks. Requests that arrive while one is pending merge into it, and
// force is kept per series, so a forced check of one series that merges into an unforced full
// check forces only that series.
type scope struct {
	all      bool
	forceAll bool
	// series maps the series asked about to whether each is forced.
	series map[int64]bool
	// tabs are the browser tabs to tell if the check can't search.
	tabs []string
}

func (s *scope) add(req CheckRequest) {
	if req.Tab != "" && !slices.Contains(s.tabs, req.Tab) {
		s.tabs = append(s.tabs, req.Tab)
	}
	if len(req.SeriesIDs) == 0 {
		s.all = true
		s.forceAll = s.forceAll || req.Force
		return
	}
	if s.series == nil {
		s.series = map[int64]bool{}
	}
	for _, id := range req.SeriesIDs {
		s.series[id] = s.series[id] || req.Force
	}
}

func (s scope) empty() bool { return !s.all && len(s.series) == 0 }

func (s scope) includes(id int64) bool { _, ok := s.series[id]; return s.all || ok }

func (s scope) forced(id int64) bool { return s.forceAll || s.series[id] }

// task is the scope as the task registry describes it, for observers.
func (s scope) task() task.Scope {
	if s.all {
		return task.Scope{All: true}
	}
	if len(s.series) == 0 {
		return task.Scope{}
	}
	return task.Scope{SeriesIDs: slices.Sorted(maps.Keys(s.series))}
}

// cycleOptions say what one cycle does.
type cycleOptions struct {
	// sync runs a metadata sync first.
	sync bool
	// check is what to search for. Empty means no search, though promotion still runs.
	check scope
}

// CycleResult is what a cycle did.
type CycleResult struct {
	Synced   bool `json:"synced"`
	Promoted int  `json:"promoted"`
	// Wanted counts the wanted episodes the check looked at (those mid-download aside), and
	// Searched those it searched for, the rest having been searched recently. Found counts
	// searched episodes something was found for.
	Wanted   int `json:"wanted"`
	Searched int `json:"searched"`
	Found    int `json:"found"`
	// Retrieved counts what RunOnce's drain downloaded. A scheduled cycle leaves downloading
	// to the queue processor, and this zero.
	Retrieved int `json:"retrieved"`
	// searchErr is why some or all of the searching didn't happen. It doesn't fail the cycle,
	// but whoever asked for the check wants to know.
	searchErr error
}

// cycle runs one cycle as an operation: sync if asked, promote, and search. Downloading what
// it finds is the queue processor's job, which runs separately so that a long download never
// holds up the next sync or check. Cycles never overlap, since a sync renumbering episodes
// under a search saving candidates for them is safe in the store but needlessly hard to reason
// about. Asking while one runs joins it.
//
// Failures along the way are logged and the cycle carries on, since a provider being down is
// no reason not to search. Only cancellation fails it.
func (m *Manager) cycle(opts cycleOptions) *task.Future[CycleResult] {
	// The scope is what the cycle searches, so one that only syncs has none.
	return task.StartScoped(m.tasks, task.KindCheck, "cycle", opts.check.task(), func(ctx context.Context, em task.Emitter) (CycleResult, error) {
		var res CycleResult
		if opts.sync {
			em.Progress(0, 0, "syncing metadata")
			res.Synced = m.syncStep(ctx)
		}
		if err := ctx.Err(); err != nil {
			return res, err
		}
		em.Progress(0, 0, "promoting aired episodes")
		n, err := m.Promote(ctx)
		if err != nil && ctx.Err() == nil {
			log.Warn("promotion failed", "error", err)
		}
		res.Promoted = n
		if !opts.check.empty() {
			if err := m.check(ctx, em, opts.check, &res); err != nil {
				return res, err
			}
		}
		if !opts.check.empty() {
			log.Info("check finished", "wanted", res.Wanted, "searched", res.Searched, "found", res.Found)
		}
		return res, ctx.Err()
	})
}

// announceCheck toasts tab if the check h can't do the searching it was asked for. A check
// that goes well says nothing: what it finds shows up in the queue.
func (m *Manager) announceCheck(h *task.Handle, tab string) {
	m.announce(h, tab, func() *events.Toast {
		err := h.Wait(context.Background())
		if res, ok := h.Result().(CycleResult); ok {
			err = res.searchErr
		}
		if err == nil || errors.Is(err, context.Canceled) {
			return nil
		}
		return &events.Toast{Type: events.ToastError, Title: "Couldn't search for episodes", Description: err.Error()}
	})
}

// syncStep runs a metadata sync, logging what didn't complete, and reports whether it ran.
func (m *Manager) syncStep(ctx context.Context) bool {
	lib, err := m.Library(ctx)
	if err != nil {
		log.Warn("can't sync metadata", "error", err)
		return false
	}
	res, err := lib.Sync().Value(ctx)
	if err == nil {
		err = res.Err()
	}
	if err != nil && ctx.Err() == nil {
		log.Warn("metadata sync incomplete", "error", err)
	}
	return true
}

// check searches for the wanted episodes in scope that are due: forced, or needed and aired,
// in a series that isn't paused, not mid-download, and not searched within
// searchers.results_ttl unless forced. Each series is one search, which is what lets a searcher
// ask for a season's worth of episodes at once.
func (m *Manager) check(ctx context.Context, em task.Emitter, sc scope, res *CycleResult) error {
	st, err := m.store()
	if err != nil {
		return err
	}
	all, err := st.ListSeries(ctx)
	if err != nil {
		return err
	}
	cfg := m.config(ctx)
	now := time.Now()
	type pending struct {
		series *tv.Series
		all    []*tv.Episode
		due    []*tv.Episode
	}
	var work []pending
	// Series that failed on their own, as opposed to for a reason that stops the whole check.
	var failures []error
	for _, s := range all {
		if !sc.includes(s.ID) || s.Paused {
			continue
		}
		eps, err := st.ListEpisodes(ctx, store.EpisodeFilter{SeriesID: &s.ID})
		if err != nil {
			return err
		}
		var wanted []*tv.Episode
		for _, e := range eps {
			if e.Orphaned || !(e.Status == tv.StatusNeedForced || e.Status == tv.StatusNeed && e.Aired(now, s.Schedule())) {
				continue
			}
			busy, err := downloading(ctx, st, e.ID)
			if err != nil {
				return err
			}
			if !busy {
				wanted = append(wanted, e)
			}
		}
		res.Wanted += len(wanted)
		due := wanted
		if !sc.forced(s.ID) {
			if due, err = dueForSearch(ctx, st, cfg, wanted, now); err != nil {
				return err
			}
		}
		if len(due) > 0 {
			work = append(work, pending{s, eps, due})
		}
	}
	if len(work) == 0 {
		log.Info("nothing to search for", "wanted", res.Wanted)
		return nil
	}

	for i, w := range work {
		if err := ctx.Err(); err != nil {
			return err
		}
		em.Progress(int64(i), int64(len(work)), "searching for "+w.series.Name)
		found, err := m.search(ctx, st, w.series, w.all, w.due, true)
		if errors.Is(err, ErrConfig) {
			// Every series would fail the same way, and what's saved may still download.
			log.Error("can't search", "error", err)
			res.searchErr = err
			return nil
		}
		if errors.Is(err, search.ErrAuth) {
			// Likewise, and asking again per series would only send the same refused
			// credentials over and over, which a service may take for an attack on the account.
			log.Error("search credentials refused, skipping the rest of the check", "error", err)
			em.Log(fmt.Sprintf("search credentials refused: %v", err))
			res.searchErr = err
			return nil
		}
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			log.Warn("search failed", "series", w.series.Name, "error", err)
			em.Log(fmt.Sprintf("%s: %v", w.series.Name, err))
			failures = append(failures, fmt.Errorf("%s: %w", w.series.Name, err))
			continue
		}
		res.Searched += len(w.due)
		for _, ranked := range found.Ranked {
			if len(ranked) > 0 {
				res.Found++
			}
		}
	}
	em.Progress(int64(len(work)), int64(len(work)), "")
	// One error stands for them all, since a toast has no room for a list and the log has
	// every one.
	switch len(failures) {
	case 0:
	case 1:
		res.searchErr = failures[0]
	default:
		res.searchErr = fmt.Errorf("%d series failed, the first being %w", len(failures), failures[0])
	}
	return nil
}

// downloading reports whether an episode has a candidate being retrieved. A fresh search under
// a download in progress would only churn its candidates.
func downloading(ctx context.Context, st store.Store, episodeID int64) (bool, error) {
	cands, err := st.ListCandidates(ctx, episodeID)
	if err != nil {
		return false, err
	}
	return slices.ContainsFunc(cands, func(c *tv.Candidate) bool { return c.Disposition == tv.DispositionActive }), nil
}

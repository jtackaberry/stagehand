package manager

import (
	"context"
	"sync"

	"go.urandom.ca/stagehand/internal/events"
	"go.urandom.ca/stagehand/internal/log"
	"go.urandom.ca/stagehand/internal/task"
)

// The manager announces changes on its bus after making them, so a live view that re-reads in
// response sees the change. Events say only what changed: a series by id, the queue as a whole,
// an operation by kind and key. Publishing never blocks, so none of this can slow an operation
// down.

// publishQueue announces that the queue's shape or states changed.
func (m *Manager) publishQueue() {
	m.events.Publish(events.Event{Topic: events.TopicQueue})
}

// publishSeries announces a change to a series. The library list shows every series, so it's
// stale too.
func (m *Manager) publishSeries(seriesID int64) {
	m.events.Publish(events.Event{Topic: events.TopicSeries, SeriesID: seriesID})
	m.events.Publish(events.Event{Topic: events.TopicLibrary})
}

// publishLibrary announces that the list of series changed, as adding or removing one does.
func (m *Manager) publishLibrary() {
	m.events.Publish(events.Event{Topic: events.TopicLibrary})
}

// publishEpisodes announces a change to episodes: to the series they belong to, and to the
// queue, which any change in what's wanted may reshape. Only the series need looking up, and
// an episode that can't be read just goes unannounced, since the change is already made.
func (m *Manager) publishEpisodes(ctx context.Context, episodeIDs []int64) {
	m.publishQueue()
	st, err := m.store()
	if err != nil {
		return
	}
	series := map[int64]bool{}
	for _, id := range episodeIDs {
		ep, err := st.Episode(ctx, id)
		if err != nil {
			log.Debug("not announcing a change to an episode", "episode_id", id, "error", err)
			continue
		}
		if !series[ep.SeriesID] {
			series[ep.SeriesID] = true
			m.publishSeries(ep.SeriesID)
		}
	}
}

// publishTask is the task registry's observer: it announces every operation starting and
// ending.
func (m *Manager) publishTask(h *task.Handle, ev task.Event) {
	sc := h.Scope()
	t := &events.Task{Kind: string(h.Kind()), Key: h.Key(), All: sc.All, SeriesIDs: sc.SeriesIDs, EpisodeIDs: sc.EpisodeIDs}
	switch ev.Type {
	case task.Started:
		t.State = events.TaskStarted
	case task.Done:
		t.State = events.TaskDone
	case task.Failed:
		t.State = events.TaskFailed
		if ev.Err != nil {
			t.Error = ev.Err.Error()
		}
	default:
		return
	}
	m.events.Publish(events.Event{Topic: events.TopicTask, Task: t})
}

// externalWatch remembers the database's data version as last read, to tell when another
// process has written to it.
type externalWatch struct {
	mu      sync.Mutex
	version int64
	read    bool
}

// NoticeExternalChanges announces changes other processes (the CLI) have made to the database
// since it was last called, as a queue event and a library event, which between them make
// every live view re-read, and has the queue processor look at the queue again. It reports whether there were any. The first call only takes a
// reading. Changes this process makes are announced as it makes them, and never count here.
func (m *Manager) NoticeExternalChanges(ctx context.Context) bool {
	st, err := m.store()
	if err != nil {
		return false
	}
	v, err := st.DataVersion(ctx)
	if err != nil {
		log.Debug("couldn't tell whether the database changed", "error", err)
		return false
	}
	w := &m.external
	w.mu.Lock()
	log.Trace("database data version", "data_version", v, "last", w.version)
	changed := w.read && v != w.version
	w.version, w.read = v, true
	w.mu.Unlock()
	if changed {
		log.Debug("another process changed the database, refreshing live views", "data_version", v)
		// The change may be a stored setting (config set), which this process would otherwise
		// only notice when its settings cache expires. Refreshing applies and announces it.
		if err := m.app.Settings.Refresh(ctx); err != nil {
			log.Warn("rereading stored settings failed", "error", err)
		}
		m.publishQueue()
		m.publishLibrary()
		// Which series changed isn't known, so this is a series event for none in particular,
		// which pages showing one series take as being about theirs.
		m.events.Publish(events.Event{Topic: events.TopicSeries})
		// The change may have rearranged the queue (a move from the CLI, say), which the
		// queue processor would otherwise only notice at its next tick.
		poke(m.queue.wake)
	}
	return changed
}

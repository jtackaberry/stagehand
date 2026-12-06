package manager

import (
	"context"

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

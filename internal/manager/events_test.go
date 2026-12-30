package manager

import (
	"context"
	"slices"
	"testing"
	"time"

	"go.urandom.ca/stagehand/internal/events"
)

// One operation per topic announces itself, which is what keeps every open page current.
func TestPublishes(t *testing.T) {
	e := newEnv(t, 1, withSearcher...)
	ctx := context.Background()
	id := e.series()
	sub := e.m.Events().Subscribe(64, events.TopicQueue, events.TopicSeries, events.TopicLibrary, events.TopicTask)
	defer sub.Close()

	// expect waits for an event matching want, skipping any others.
	expect := func(what string, want func(events.Event) bool) {
		t.Helper()
		timeout := time.After(5 * time.Second)
		for {
			select {
			case ev := <-sub.Events():
				if want(ev) {
					return
				}
			case <-timeout:
				t.Fatalf("no %s event", what)
			}
		}
	}

	if _, err := e.m.Retry(ctx, e.eps); err != nil {
		t.Fatal(err)
	}
	expect("queue", func(ev events.Event) bool { return ev.Topic == events.TopicQueue })

	if _, err := e.m.UpdateSubscription(ctx, id, map[string]string{"resolutions": "UHD"}); err != nil {
		t.Fatal(err)
	}
	expect("series", func(ev events.Event) bool { return ev.Topic == events.TopicSeries && ev.SeriesID == id })
	expect("library", func(ev events.Event) bool { return ev.Topic == events.TopicLibrary })

	// With the searcher refusing, the search fails, which is announced as well as its start.
	// Both say what the search covers, for anything showing it as busy.
	e.mu.Lock()
	e.rssRefused = true
	e.mu.Unlock()
	f, err := e.m.Search(ctx, SearchRequest{SeriesID: id, EpisodeIDs: e.eps})
	if err != nil {
		t.Fatal(err)
	}
	f.Value(ctx)
	expect("task started", func(ev events.Event) bool {
		return ev.Topic == events.TopicTask && ev.Task.Kind == "search" && ev.Task.State == events.TaskStarted &&
			slices.Equal(ev.Task.SeriesIDs, []int64{id}) && slices.Equal(ev.Task.EpisodeIDs, e.eps)
	})
	expect("task failed", func(ev events.Event) bool {
		return ev.Topic == events.TopicTask && ev.Task.State == events.TaskFailed && ev.Task.Error != ""
	})
}

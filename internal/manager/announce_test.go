package manager

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"go.urandom.ca/stagehand/internal/events"
	"go.urandom.ca/stagehand/internal/task"
	"go.urandom.ca/stagehand/internal/tv"
)

// toasts collects the toasts published on the manager's bus.
func toasts(t *testing.T, m *Manager) <-chan events.Toast {
	t.Helper()
	sub := m.Events().Subscribe(16, events.TopicToast)
	t.Cleanup(sub.Close)
	out := make(chan events.Toast, 16)
	go func() {
		for ev := range sub.Events() {
			out <- *ev.Toast
		}
	}()
	return out
}

// quiet fails if a toast arrives within a moment.
func quiet(t *testing.T, ch <-chan events.Toast, why string) {
	t.Helper()
	select {
	case got := <-ch:
		t.Errorf("%s, but got toast %+v", why, got)
	case <-time.After(200 * time.Millisecond):
	}
}

// A refresh asked for from a tab toasts its result to that tab, and one asked for without a
// tab (the scheduler, the CLI) toasts nothing.
func TestRefreshToastAudience(t *testing.T) {
	e := newEnv(t, 1)
	ctx := context.Background()
	id := e.series()
	ch := toasts(t, e.m)

	// The test environment has no provider to refresh from, so the refresh fails, and its
	// failure is the result being toasted.
	f, err := e.m.RefreshSeries(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	f.Wait(ctx)
	quiet(t, ch, "a refresh from no tab should toast nothing")

	f, err = e.m.RefreshSeries(events.WithAudience(ctx, "tab-a"), id)
	if err != nil {
		t.Fatal(err)
	}
	f.Wait(ctx)
	select {
	case got := <-ch:
		if got.Audience != "tab-a" {
			t.Errorf("toast for %q, want tab-a", got.Audience)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no toast for the tab that asked")
	}
	quiet(t, ch, "one tab asked once")
}

// Every tab that joins a running operation gets the toast once it ends, one each, however many
// times it asked.
func TestAnnounceJoinedTabs(t *testing.T) {
	e := newEnv(t, 1)
	ch := toasts(t, e.m)
	release := make(chan struct{})
	h := e.m.tasks.Start(task.KindRefresh, "joined", func(ctx context.Context, em task.Emitter) error {
		<-release
		return nil
	})
	result := func() *events.Toast {
		h.Wait(context.Background())
		return &events.Toast{Title: "done", Type: events.ToastSuccess}
	}
	for _, tab := range []string{"tab-a", "tab-b", "tab-a", ""} {
		e.m.announce(h, tab, result)
	}
	close(release)

	var got []string
	for range 2 {
		select {
		case toast := <-ch:
			got = append(got, toast.Audience)
		case <-time.After(5 * time.Second):
			t.Fatalf("got toasts for %q, then nothing", got)
		}
	}
	slices.Sort(got)
	if !slices.Equal(got, []string{"tab-a", "tab-b"}) {
		t.Errorf("toasts for %q, want one each for tab-a and tab-b", got)
	}
	quiet(t, ch, "each tab gets one toast")
}

// A refresh asked for while the series' ordering is being switched joins the switch, whose
// refresh is in the new ordering already. Another series' refresh doesn't.
func TestRefreshJoinsOrderingSwitch(t *testing.T) {
	e := newEnv(t, 1)
	ctx := context.Background()
	id := e.series()
	release := make(chan struct{})
	defer close(release)
	sw := e.m.tasks.Start(task.KindRefresh, orderingKeyPrefix(id)+"absolute", func(context.Context, task.Emitter) error {
		<-release
		return nil
	})
	f, err := e.m.RefreshSeries(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if f.Handle != sw {
		t.Errorf("refresh during a switch started %s, want it to join %s", f.ID(), sw.ID())
	}
	other, err := e.m.RefreshSeries(ctx, id+1)
	if err != nil {
		t.Fatal(err)
	}
	if other.Handle == sw {
		t.Error("another series' refresh joined the switch")
	}
}

// A check that can't search tells the tab whose click asked for it, and nobody when nobody
// asked, such as the startup check.
func TestCheckFailureToast(t *testing.T) {
	e := newEnv(t, 1)
	ch := toasts(t, e.m)
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- e.m.Run(ctx) }()
	defer func() { stop(); <-done }()
	quiet(t, ch, "the startup check has nobody to tell")

	// Marking an episode wanted is one of the clicks that starts a check, and there's no
	// searcher enabled for it to use.
	err := e.m.SetEpisodeStatus(events.WithAudience(ctx, "tab-a"), e.eps, tv.StatusNeedForced)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-ch:
		if got.Audience != "tab-a" || got.Type != events.ToastError || !strings.Contains(got.Description, "searchers.enabled") {
			t.Errorf("toast = %+v, want an error for tab-a naming searchers.enabled", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no toast for the check that couldn't search")
	}
}

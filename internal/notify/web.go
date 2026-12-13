package notify

import (
	"context"
	"fmt"
	"strings"

	"go.urandom.ca/stagehand/internal/events"
)

// WebName is the web notifier's name.
const WebName = "web"

// Web shows a toast in the open web UI pages, one per event: every page for downloads that
// arrived, and only the asking tab for a test.
type Web struct {
	bus *events.Bus
}

// NewWeb returns a notifier that publishes its toasts on bus.
func NewWeb(bus *events.Bus) *Web { return &Web{bus: bus} }

func (w *Web) Name() string { return WebName }

// Notify publishes the event as a toast. It never fails: whether any page is open to show it
// isn't something a notifier can know, or needs to.
func (w *Web) Notify(ctx context.Context, ev Event) error {
	t, ok := webToast(ev)
	if !ok {
		return nil
	}
	if ev.Kind == KindTest {
		// A test is someone checking the toasts work, so it's for the tab that sent it. Only
		// a test takes its audience from ctx, so news for everyone can't be narrowed by
		// whatever context happens to deliver it.
		t.Audience = events.AudienceFrom(ctx)
	}
	w.bus.Publish(events.Event{Topic: events.TopicToast, Toast: &t})
	return nil
}

// webToast describes an event as a toast: how many episodes arrived, then each series with
// the codes of its episodes. An event with nothing in it isn't worth a toast.
func webToast(ev Event) (events.Toast, bool) {
	if ev.Kind == KindTest {
		return events.Toast{Title: "Stagehand", Description: ev.Message, Type: events.ToastInfo}, true
	}
	n := ev.Episodes()
	if n == 0 {
		return events.Toast{}, false
	}
	title := fmt.Sprintf("%d episodes arrived", n)
	if n == 1 {
		title = "1 episode arrived"
	}
	parts := make([]string, 0, len(ev.Items))
	for _, it := range ev.Items {
		codes := make([]string, len(it.Episodes))
		for i, ep := range it.Episodes {
			codes[i] = ep.Code()
		}
		parts = append(parts, it.Series.Name+" "+strings.Join(codes, ", "))
	}
	return events.Toast{Title: title, Description: strings.Join(parts, "; "), Type: events.ToastSuccess}, true
}

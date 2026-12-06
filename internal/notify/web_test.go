package notify

import (
	"context"
	"testing"

	"go.urandom.ca/stagehand/internal/events"
	"go.urandom.ca/stagehand/internal/tv"
)

// A batch becomes one toast saying how many arrived, listing each series' episodes.
func TestWebToast(t *testing.T) {
	bus := events.New()
	sub := bus.Subscribe(4, events.TopicToast)
	defer sub.Close()
	w := NewWeb(bus)

	ev := Event{Kind: KindRetrieved, Items: []Item{
		{Series: &tv.Series{Name: "Frieren"}, Episodes: []*tv.Episode{{Season: 1, Episode: 3}, {Season: 1, Episode: 4}}},
		{Series: &tv.Series{Name: "Severance"}, Episodes: []*tv.Episode{{Season: 2, Episode: 1}}},
	}}
	if err := w.Notify(context.Background(), ev); err != nil {
		t.Fatal(err)
	}
	// An empty batch says nothing.
	w.Notify(context.Background(), Event{Kind: KindRetrieved})

	if got := len(sub.Events()); got != 1 {
		t.Fatalf("published %d toasts, want 1", got)
	}
	got := (<-sub.Events()).Toast
	want := events.Toast{Title: "3 episodes arrived", Description: "Frieren s01e03, s01e04; Severance s02e01",
		Type: events.ToastSuccess}
	if *got != want {
		t.Errorf("toast = %+v, want %+v", *got, want)
	}
}

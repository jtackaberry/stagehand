package events

import (
	"testing"
	"time"
)

// A subscriber that doesn't read must cost the publisher nothing: its events are dropped and
// counted, and the others still get theirs.
func TestSlowSubscriberDrops(t *testing.T) {
	b := New()
	slow := b.Subscribe(2, TopicQueue)
	defer slow.Close()
	fast := b.Subscribe(10, TopicQueue)
	defer fast.Close()
	other := b.Subscribe(1, TopicSeries)
	defer other.Close()

	done := make(chan struct{})
	go func() {
		for range 5 {
			b.Publish(Event{Topic: TopicQueue})
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("Publish blocked on a full subscriber")
	}

	if got := slow.Drops(); got != 3 {
		t.Errorf("slow subscriber drops = %d, want 3", got)
	}
	if got := len(slow.Events()); got != 2 {
		t.Errorf("slow subscriber holds %d events, want 2", got)
	}
	if got := fast.Drops(); got != 0 {
		t.Errorf("fast subscriber drops = %d, want 0", got)
	}
	if got := len(fast.Events()); got != 5 {
		t.Errorf("fast subscriber holds %d events, want 5", got)
	}
	if got := len(other.Events()); got != 0 {
		t.Errorf("subscriber to another topic got %d events", got)
	}
}

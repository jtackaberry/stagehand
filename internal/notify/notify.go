// Package notify tells other things that new episodes have arrived: a media centre that should
// rescan its library, or a person who wants to know.
//
// Notifications announce new episodes and nothing else. A download that fails isn't news,
// since it's tried again later, and a rescan when nothing arrived is wasted.
package notify

import (
	"context"

	"go.urandom.ca/stagehand/internal/tv"
)

// Kind says what an event is about.
type Kind string

const (
	// KindRetrieved announces episodes that were downloaded.
	KindRetrieved Kind = "retrieved"
	// KindTest is a notification sent to check that a notifier works.
	KindTest Kind = "test"
)

// Event is one notification. A drain of the queue can bring episodes of several series, and
// it's one event, grouped by series, so that four episodes of two shows are one email and one
// toast rather than four.
type Event struct {
	Kind  Kind
	Items []Item
	// Message is free text, used by KindTest.
	Message string
}

// Item is one series' part of an event.
type Item struct {
	Series   *tv.Series
	Episodes []*tv.Episode
	// Dir is the series directory, absolute, as this process sees it.
	Dir string
}

// Episodes counts the episodes across the event's items.
func (e Event) Episodes() int {
	n := 0
	for _, it := range e.Items {
		n += len(it.Episodes)
	}
	return n
}

// Notifier sends notifications somewhere.
type Notifier interface {
	Name() string
	Notify(ctx context.Context, ev Event) error
}

// LibraryUpdater is a notifier that can make a media library rescan. It's told the series
// directories that changed, as this process sees them, and an empty list means rescan
// everything.
type LibraryUpdater interface {
	UpdateLibrary(ctx context.Context, dirs []string) error
}

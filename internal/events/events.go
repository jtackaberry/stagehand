// Package events is a small publish-subscribe bus that tells the web UI something changed.
//
// Events say what changed, never the new state. A subscriber that hears "series 3 changed"
// asks the manager for series 3 again, so there's one source of truth and an event can't carry
// a stale copy of it. That also makes dropping events safe: a subscriber that missed some only
// needs to re-read everything it shows, which is why publishing never waits for a slow
// subscriber and instead drops the event and counts the drop.
package events

import (
	"context"
	"slices"
	"sync"
	"sync/atomic"

	"go.urandom.ca/stagehand/internal/log"
)

// Topic is the kind of change an event announces.
type Topic string

const (
	// TopicQueue means the download queue's shape or states changed.
	TopicQueue Topic = "queue"
	// TopicSeries means one series' details or episodes changed. SeriesID says which, and is
	// zero when it isn't known which (another process changed the database), which could
	// mean any of them.
	TopicSeries Topic = "series"
	// TopicLibrary means the list of series is stale: one was added or removed, or changed.
	TopicLibrary Topic = "library"
	// TopicTask means an operation started or finished. Task says which.
	TopicTask Topic = "task"
	// TopicToast asks open pages to show a toast. Toast says what, and to which tab.
	TopicToast Topic = "toast"
	// TopicSettings means a setting changed. Setting names it, and never carries its value.
	TopicSettings Topic = "settings"
)

// Event is one change. Only the field its topic calls for is set.
type Event struct {
	Topic    Topic
	SeriesID int64
	Task     *Task
	Toast    *Toast
	// Setting is the configuration key that changed, such as retrievers.parallel.
	Setting string
}

// TaskState is where an operation is in its life.
type TaskState string

const (
	TaskStarted TaskState = "started"
	TaskDone    TaskState = "done"
	TaskFailed  TaskState = "failed"
)

// Task identifies an operation that started or finished.
type Task struct {
	// Kind and Key are the operation's kind and deduplication key, which together say what it
	// is working on (a refresh of series 3, say).
	Kind  string
	Key   string
	State TaskState
	// All, SeriesIDs and EpisodeIDs are what the operation covers, when it said: every
	// series, or these series, narrowed to these episodes when any are listed.
	All        bool
	SeriesIDs  []int64
	EpisodeIDs []int64
	// Error is set when State is TaskFailed.
	Error string
}

// ToastType picks a toast's icon and how long it stays.
type ToastType string

const (
	ToastInfo    ToastType = "info"
	ToastSuccess ToastType = "success"
	ToastError   ToastType = "error"
	ToastWarning ToastType = "warning"
)

// Toast is a short message for whoever has a page open.
type Toast struct {
	Title       string
	Description string
	Type        ToastType
	// Audience is the browser tab the toast is for, or empty for every tab. A toast that
	// reports how someone's action went is only for the tab that took it, while news about
	// the shared library (downloads arrived, say) is for everyone.
	Audience string
	// Task is the operation whose ending the toast reports, if it reports one. A page that
	// shows that outcome its own way leaves the toast out, so it isn't told twice.
	Task string
}

// A tab id names one browser tab, so that the result of an action reaches only the tab that
// took it. The browser makes it up and sends it with every request. It's not identity, and
// must never decide what a request may do or see: it only routes toasts.

// maxAudience bounds a tab id. The browser sends a UUID (36 characters), so anything much
// longer isn't one of ours.
const maxAudience = 64

// ValidAudience says whether s can be a tab id: 1 to 64 letters, digits, hyphens or
// underscores. It's otherwise opaque.
func ValidAudience(s string) bool {
	if s == "" || len(s) > maxAudience {
		return false
	}
	for _, c := range []byte(s) {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '-', c == '_':
		default:
			return false
		}
	}
	return true
}

type audienceKey struct{}

// WithAudience returns ctx carrying the tab whose request it serves, for whatever toasts the
// outcome of the work it starts. An empty tab leaves ctx as it is.
func WithAudience(ctx context.Context, tab string) context.Context {
	if tab == "" {
		return ctx
	}
	return context.WithValue(ctx, audienceKey{}, tab)
}

// AudienceFrom returns the tab ctx carries, or empty when the work wasn't asked for from a
// browser tab (the scheduler, or the CLI). Work started without one doesn't toast its result,
// since nobody in particular asked, and the pages show its effects anyway.
func AudienceFrom(ctx context.Context) string {
	tab, _ := ctx.Value(audienceKey{}).(string)
	return tab
}

// Bus delivers events to subscribers. The zero value isn't usable: use New.
type Bus struct {
	mu   sync.Mutex
	subs map[*Subscriber]struct{}
}

// New returns an empty bus.
func New() *Bus {
	return &Bus{subs: map[*Subscriber]struct{}{}}
}

// Subscriber receives the events of the topics it subscribed to.
type Subscriber struct {
	bus    *Bus
	topics []Topic
	ch     chan Event
	drops  atomic.Int64
	closer sync.Once
}

// Subscribe returns a subscriber to the given topics whose channel holds up to buffer events
// not yet read. Events published while it's full are dropped and counted.
func (b *Bus) Subscribe(buffer int, topics ...Topic) *Subscriber {
	s := &Subscriber{bus: b, topics: slices.Clone(topics), ch: make(chan Event, buffer)}
	b.mu.Lock()
	b.subs[s] = struct{}{}
	n := len(b.subs)
	b.mu.Unlock()
	log.Trace("events: subscribed", "topics", topics, "subscribers", n)
	return s
}

// Events delivers the subscriber's events. It's closed by Close.
func (s *Subscriber) Events() <-chan Event { return s.ch }

// Drops reports how many events this subscriber has missed by not keeping up, since it
// subscribed. A rising count means it should re-read everything it shows.
func (s *Subscriber) Drops() int64 { return s.drops.Load() }

// Close unsubscribes and closes the channel. It's safe to call more than once.
func (s *Subscriber) Close() {
	s.closer.Do(func() {
		s.bus.mu.Lock()
		delete(s.bus.subs, s)
		// Under the bus lock, so a publish can't be sending on the channel as it closes.
		close(s.ch)
		s.bus.mu.Unlock()
	})
}

// Publish delivers ev to every subscriber to its topic, without waiting for any of them. A
// nil bus drops everything, so code that runs without one (a CLI command, a test) needn't
// check.
func (b *Bus) Publish(ev Event) {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	for s := range b.subs {
		if !slices.Contains(s.topics, ev.Topic) {
			continue
		}
		select {
		case s.ch <- ev:
		default:
			// Debug rather than louder: the subscriber recovers by re-reading what it
			// shows, so a drop costs a little work, not correctness.
			n := s.drops.Add(1)
			log.Debug("events: subscriber full, dropping an event", "topic", ev.Topic, "drops", n)
		}
	}
}

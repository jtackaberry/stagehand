// Package task runs long operations in the background and lets any number of observers watch
// them.
//
// Anything that can take more than a moment, such as refreshing a series or a download, goes
// through here rather than being a blocking call. The CLI renders the event stream to the
// terminal, and the web UI can forward the same stream to a browser, without the operation
// knowing which, or how many, are watching.
//
// Delivery is deliberately asymmetric. Progress and log events are lossy: a subscriber that
// doesn't keep up has consecutive progress events coalesced into the latest, and loses log
// lines beyond a limit. Started, Done and Failed are guaranteed, because an observer that
// misses the end of an operation waits forever. No subscriber can ever slow the operation down.
package task

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"runtime/debug"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"go.urandom.ca/stagehand/internal/log"
)

// Kind says what an operation is doing, for display.
type Kind string

const (
	KindRefresh  Kind = "refresh"
	KindSync     Kind = "sync"
	KindSearch   Kind = "search"
	KindDownload Kind = "download"
	// KindCheck is a cycle of the schedule: sync, promote and search.
	KindCheck Kind = "check"
)

// EventType distinguishes the events an operation produces.
type EventType int

const (
	Started EventType = iota
	Progress
	Log
	Done
	Failed
)

func (t EventType) String() string {
	switch t {
	case Started:
		return "started"
	case Progress:
		return "progress"
	case Log:
		return "log"
	case Done:
		return "done"
	case Failed:
		return "failed"
	}
	return fmt.Sprintf("event(%d)", int(t))
}

// terminal reports whether the event ends the operation.
func (t EventType) terminal() bool { return t == Done || t == Failed }

// Event is one thing that happened in an operation.
type Event struct {
	Type    EventType
	Message string
	// Current and Total measure progress, such as episodes processed or bytes downloaded.
	// Total is zero when unknown.
	Current int64
	Total   int64
	// Err is set only on Failed.
	Err error
	// Result is set only on Done, for operations that produce a value.
	Result any
}

// Emitter is how a running operation reports on itself. It's handed to the operation, never
// to observers.
type Emitter interface {
	// Progress reports advancement. It's cheap and safe to call as often as you like.
	Progress(current, total int64, msg string)
	// Log attaches a line of human-readable commentary.
	Log(msg string)
}

// logBacklog bounds how many undelivered log lines a subscriber can accumulate before newer
// ones are dropped. Progress needs no bound, since consecutive progress events coalesce.
const logBacklog = 64

// Scope says which series and episodes an operation works on, so an observer (a busy button,
// an episode showing that it's being searched for) can tell without parsing the key.
type Scope struct {
	// All is set when the operation covers every series.
	All bool
	// SeriesIDs are the series covered. With EpisodeIDs empty, the whole of each is.
	SeriesIDs []int64
	// EpisodeIDs narrows the scope to these episodes of the series.
	EpisodeIDs []int64
}

// Covers reports whether the scope includes the episode of the series.
func (s Scope) Covers(seriesID, episodeID int64) bool {
	if s.All {
		return true
	}
	if !slices.Contains(s.SeriesIDs, seriesID) {
		return false
	}
	return len(s.EpisodeIDs) == 0 || slices.Contains(s.EpisodeIDs, episodeID)
}

// Handle observes one running or finished operation.
type Handle struct {
	id     string
	kind   Kind
	key    string
	scope  Scope
	cancel context.CancelCauseFunc
	done   chan struct{}

	mu       sync.Mutex
	subs     map[*Subscription]struct{}
	progress *Event // latest progress, replayed to late joiners
	final    *Event // terminal event once there is one
	err      error
	result   any
}

// ID identifies the operation, unique within the process.
func (h *Handle) ID() string { return h.id }

// Kind says what the operation is doing.
func (h *Handle) Kind() Kind { return h.kind }

// Key is the deduplication key the operation was started with, or empty.
func (h *Handle) Key() string { return h.key }

// Scope is what the operation works on, empty for operations started without one.
func (h *Handle) Scope() Scope { return h.scope }

// Cancel asks the operation to stop, by cancelling its context with ErrCancelled as the cause.
// It still ends with Done or Failed, depending on what the operation makes of the cancellation.
func (h *Handle) Cancel() { h.cancel(ErrCancelled) }

// Finished is closed when the operation ends.
func (h *Handle) Finished() <-chan struct{} { return h.done }

// Result returns the operation's value once it has finished successfully, and nil before
// then or for operations that produce none. Future.Value is the typed way to get it.
func (h *Handle) Result() any {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.result
}

// Wait blocks until the operation ends, returning its error, or until ctx is done.
func (h *Handle) Wait(ctx context.Context) error {
	select {
	case <-h.done:
		h.mu.Lock()
		defer h.mu.Unlock()
		return h.err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Subscription is one observer's view of an operation.
//
// Events wait in a queue owned by the subscription and a goroutine feeds them to the channel
// at whatever pace the reader manages. Publishing only ever appends to the queue, which is why
// a slow reader can't hold the operation up, and why the queue rather than a channel buffer
// decides what gets dropped: a channel can only refuse the newest event, but the newest
// progress is exactly the one worth keeping.
type Subscription struct {
	h        *Handle
	out      chan Event
	wake     chan struct{} // capacity 1: a pending poke is as good as several
	stop     chan struct{}
	discards atomic.Int64

	// Guarded by h.mu.
	queue  []Event
	logs   int  // log events in queue
	closed bool // Close called, or the terminal event queued
}

// Events delivers the operation's events, closing after the terminal one, or soon after the
// subscription is closed.
func (s *Subscription) Events() <-chan Event { return s.out }

// Discards reports how many events this subscriber missed by not keeping up: progress
// superseded before it was read, and log lines past the backlog. Non-zero means the consumer
// is slow, which is worth knowing rather than leaving it to look as though the operation is.
func (s *Subscription) Discards() int64 { return s.discards.Load() }

// Close stops delivery, discarding anything not yet read. A subscriber that stops reading
// before the end must call it, or its delivery goroutine waits for a reader forever.
func (s *Subscription) Close() {
	s.h.mu.Lock()
	defer s.h.mu.Unlock()
	if !s.closed {
		s.closed = true
		delete(s.h.subs, s)
	}
	select {
	case <-s.stop:
	default:
		close(s.stop)
	}
}

// Subscribe starts observing the operation. The channel first delivers the operation's state
// so far: Started, the latest progress if any, and the terminal event if it has already ended.
// A late joiner therefore sees where things stand instead of an empty progress bar until the
// next update.
func (h *Handle) Subscribe() *Subscription {
	s := &Subscription{h: h, out: make(chan Event), wake: make(chan struct{}, 1), stop: make(chan struct{})}
	h.mu.Lock()
	defer h.mu.Unlock()
	s.queue = append(s.queue, Event{Type: Started, Message: string(h.kind)})
	if h.progress != nil {
		s.queue = append(s.queue, *h.progress)
	}
	if h.final != nil {
		s.queue = append(s.queue, *h.final)
		s.closed = true
	} else {
		h.subs[s] = struct{}{}
	}
	go s.deliver()
	return s
}

// enqueue adds an event to the subscriber's queue. Called with h.mu held.
func (s *Subscription) enqueue(e Event) {
	switch {
	case e.Type == Progress && len(s.queue) > 0 && s.queue[len(s.queue)-1].Type == Progress:
		// The reader hasn't seen the previous progress yet, and now never needs to.
		s.queue[len(s.queue)-1] = e
		s.discards.Add(1)
		return
	case e.Type == Log && s.logs >= logBacklog:
		s.discards.Add(1)
		return
	case e.Type == Log:
		s.logs++
	}
	s.queue = append(s.queue, e)
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// deliver feeds queued events to the channel until the terminal event is read or the
// subscription is closed.
func (s *Subscription) deliver() {
	defer close(s.out)
	for {
		s.h.mu.Lock()
		if len(s.queue) == 0 {
			s.h.mu.Unlock()
			select {
			case <-s.wake:
				continue
			case <-s.stop:
				return
			}
		}
		e := s.queue[0]
		s.queue = s.queue[1:]
		if e.Type == Log {
			s.logs--
		}
		s.h.mu.Unlock()

		select {
		case s.out <- e:
			if e.Type.terminal() {
				return
			}
		case <-s.stop:
			return
		}
	}
}

// publish delivers an event to every subscriber. Called with h.mu held.
func (h *Handle) publish(e Event) {
	switch {
	case e.Type == Progress:
		h.progress = &e
	case e.Type.terminal():
		h.final = &e
	}
	for s := range h.subs {
		s.enqueue(e)
		if e.Type.terminal() {
			s.closed = true
			delete(h.subs, s)
		}
	}
}

// emitter is the Emitter handed to an operation.
type emitter struct{ h *Handle }

func (e emitter) Progress(current, total int64, msg string) {
	e.h.mu.Lock()
	defer e.h.mu.Unlock()
	if e.h.final == nil {
		e.h.publish(Event{Type: Progress, Current: current, Total: total, Message: msg})
	}
}

func (e emitter) Log(msg string) {
	e.h.mu.Lock()
	defer e.h.mu.Unlock()
	if e.h.final == nil {
		e.h.publish(Event{Type: Log, Message: msg})
	}
}

// Registry tracks in-flight operations.
type Registry struct {
	ctx context.Context

	wg       sync.WaitGroup
	observer atomic.Pointer[Observer]

	mu     sync.Mutex
	next   int64
	active map[string]*Handle    // by id
	keyed  map[dedupeKey]*Handle // running operations started with a key
}

// Observer hears about every operation of a registry as it starts and as it ends. ev is the
// Started event, or the terminal Done or Failed one. It's called on the operation's goroutine,
// so it must return quickly, and it mustn't call back into the operation's handle.
type Observer func(h *Handle, ev Event)

// Observe sets the registry's observer, replacing any before it. Set it before starting
// operations, or the ones already running are only heard from when they end.
func (r *Registry) Observe(fn Observer) {
	r.observer.Store(&fn)
}

func (r *Registry) observe(h *Handle, ev Event) {
	if fn := r.observer.Load(); fn != nil {
		(*fn)(h, ev)
	}
}

// dedupeKey scopes a caller's key to the kind of operation, so a sync and a refresh that
// happen to use the same key don't join each other.
type dedupeKey struct {
	kind Kind
	key  string
}

// NewRegistry returns a registry whose operations run under ctx, so cancelling it stops them
// all.
func NewRegistry(ctx context.Context) *Registry {
	return &Registry{ctx: ctx, active: map[string]*Handle{}, keyed: map[dedupeKey]*Handle{}}
}

// Start runs fn as a tracked operation.
//
// When dedupeKey is non-empty and an operation of the same kind with that key is still
// running, no new one is started: the caller gets the existing handle. Two browser tabs asking
// to refresh the same series then watch one refresh, instead of starting two.
//
// Starting after the registry's context is cancelled still runs fn, with a context that is
// already done. Whether that means stopping at once is up to fn.
func (r *Registry) Start(kind Kind, key string, fn func(context.Context, Emitter) error) *Handle {
	return r.start(kind, key, Scope{}, func(ctx context.Context, em Emitter) (any, error) {
		return nil, fn(ctx, em)
	})
}

// Future is a handle to an operation that produces a value of type T.
type Future[T any] struct {
	*Handle
}

// Start runs fn as a tracked operation that produces a value, with the same deduplication as
// Registry.Start. It's a function rather than a method because Go methods can't have type
// parameters.
//
// Joining a running operation only makes sense if it produces the same type. Since keys are
// scoped by kind and a given kind and key come from one call site, they do in practice, and
// Value reports it as an error rather than panicking if they ever don't.
func Start[T any](r *Registry, kind Kind, key string, fn func(context.Context, Emitter) (T, error)) *Future[T] {
	return StartScoped(r, kind, key, Scope{}, fn)
}

// StartScoped is Start for an operation that says what it works on. An operation joined by
// key keeps the scope it was started with, since the same kind and key always mean the same
// work.
func StartScoped[T any](r *Registry, kind Kind, key string, scope Scope, fn func(context.Context, Emitter) (T, error)) *Future[T] {
	return &Future[T]{r.start(kind, key, scope, func(ctx context.Context, em Emitter) (any, error) {
		return fn(ctx, em)
	})}
}

// Value waits for the operation and returns its result, or its error.
func (f *Future[T]) Value(ctx context.Context) (T, error) {
	var zero T
	if err := f.Wait(ctx); err != nil {
		return zero, err
	}
	switch v := f.Result().(type) {
	case nil:
		// A nil result is a legitimate value only when T is an interface type. For anything
		// else it means this future joined an operation that produces no value at all.
		if reflect.TypeFor[T]().Kind() == reflect.Interface {
			return zero, nil
		}
		return zero, fmt.Errorf("task: operation %s produced no value, not %T", f.ID(), zero)
	case T:
		return v, nil
	default:
		return zero, fmt.Errorf("task: operation %s produced %T, not %T", f.ID(), v, zero)
	}
}

func (r *Registry) start(kind Kind, key string, scope Scope, fn func(context.Context, Emitter) (any, error)) *Handle {
	r.mu.Lock()
	defer r.mu.Unlock()
	if key != "" {
		if h := r.keyed[dedupeKey{kind, key}]; h != nil {
			log.Debug("joining running operation", "id", h.id, "key", key)
			return h
		}
	}

	r.next++
	ctx, cancel := context.WithCancelCause(r.ctx)
	h := &Handle{
		id:     fmt.Sprintf("%s-%d", kind, r.next),
		kind:   kind,
		key:    key,
		scope:  scope,
		cancel: cancel,
		done:   make(chan struct{}),
		subs:   map[*Subscription]struct{}{},
	}
	r.active[h.id] = h
	if key != "" {
		r.keyed[dedupeKey{kind, key}] = h
	}
	log.Debug("operation started", "id", h.id, "key", key)
	r.wg.Add(1)
	go r.run(ctx, h, fn)
	return h
}

func (r *Registry) run(ctx context.Context, h *Handle, fn func(context.Context, Emitter) (any, error)) {
	defer r.wg.Done()
	start := time.Now()
	returned := false
	var (
		result any
		err    error
	)

	// Deferred so it happens however fn ends. A panic is recovered into err, but runtime.Goexit
	// (t.FailNow in a test, for one) can't be recovered and skips straight to deferred calls.
	// Without this, that operation would never finish: observers would wait forever, and its
	// dedupe key would stay claimed for the life of the process.
	defer func() {
		if !returned {
			err = ErrAborted
		}
		h.cancel(nil)

		// Out of the registry before the terminal event, so that anyone reacting to Done by
		// starting the same operation again gets a new one rather than this finished one.
		r.mu.Lock()
		delete(r.active, h.id)
		if k := (dedupeKey{h.kind, h.key}); h.key != "" && r.keyed[k] == h {
			delete(r.keyed, k)
		}
		r.mu.Unlock()

		h.mu.Lock()
		h.err = err
		var final Event
		if err != nil {
			final = Event{Type: Failed, Message: err.Error(), Err: err}
		} else {
			// Set before Done is published, so anyone reacting to Done can read it.
			h.result = result
			final = Event{Type: Done, Result: result}
		}
		h.publish(final)
		h.mu.Unlock()
		close(h.done)
		r.observe(h, final)

		if err != nil {
			log.Debug("operation failed", "id", h.id, "elapsed", time.Since(start), "error", err)
		} else {
			log.Debug("operation done", "id", h.id, "elapsed", time.Since(start))
		}
	}()

	r.observe(h, Event{Type: Started, Message: string(h.kind)})
	result, err = protect(ctx, h, fn)
	returned = true
}

// protect runs fn, turning a panic into an error. The operation runs on its own goroutine, so
// a panic would otherwise take down the whole process and leave every observer waiting.
func protect(ctx context.Context, h *Handle, fn func(context.Context, Emitter) (any, error)) (result any, err error) {
	defer func() {
		if p := recover(); p != nil {
			log.Error("operation panicked", "id", h.id, "panic", p, "stack", string(debug.Stack()))
			if perr, ok := p.(error); ok {
				err = fmt.Errorf("%w: %w", ErrPanicked, perr)
			} else {
				err = fmt.Errorf("%w: %v", ErrPanicked, p)
			}
		}
	}()
	return fn(ctx, emitter{h})
}

var (
	// ErrCancelled is the cancellation cause of an operation someone asked to stop, through
	// Handle.Cancel. An operation whose context is cancelled for any other reason is seeing the
	// process stop, and an operation where that difference matters (a download, discarding its
	// partial file or keeping it to resume) tells them apart with context.Cause.
	ErrCancelled = errors.New("cancelled")

	// ErrPanicked wraps the value of a panic recovered from an operation.
	ErrPanicked = errors.New("operation panicked")

	// ErrAborted means the operation's goroutine exited without returning, which only
	// runtime.Goexit does.
	ErrAborted = errors.New("operation exited without returning")
)

// Wait blocks until every operation has finished, or ctx is done. Cancel the registry's
// context first to ask them to stop: this only waits, so that shutdown doesn't close the store
// under a download still writing to it.
func (r *Registry) Wait(ctx context.Context) error {
	done := make(chan struct{})
	go func() {
		r.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// List returns the operations still running, in no particular order.
func (r *Registry) List() []*Handle {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]*Handle, 0, len(r.active))
	for _, h := range r.active {
		out = append(out, h)
	}
	return out
}

// Get returns a running operation by id.
func (r *Registry) Get(id string) (*Handle, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	h, ok := r.active[id]
	return h, ok
}

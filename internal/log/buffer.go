package log

import (
	"context"
	"encoding"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"
)

// The buffer keeps the most recent entries in memory, so the running program can show its own
// log. It holds them as their parts, and not as formatted text, so a reader can present them
// however it likes.

// DefaultBufferSize is how many entries are kept until [Options.BufferSize] says otherwise.
const DefaultBufferSize = 10000

// Entry is one logged line.
type Entry struct {
	// Seq numbers the entries kept by this process, from 1 and without gaps, so a reader can
	// ask for what follows the last one it saw.
	Seq     uint64
	Time    time.Time
	Level   Level
	Message string
	// Attrs is shared by every reader of the entry, and must not be modified.
	Attrs []EntryAttr
}

// EntryAttr is one attribute of an [Entry]. A group's attributes are listed one by one, their
// keys prefixed by the group's name and a dot.
type EntryAttr struct {
	Key   string
	Value string
}

// Snapshot is what [Buffered] found.
type Snapshot struct {
	// Entries are oldest first.
	Entries []Entry
	// Missed counts the entries asked for that the buffer no longer holds.
	Missed uint64
	// Last is the sequence number of the newest entry ever kept, which is where the next
	// read carries on from.
	Last uint64
}

// ring is the buffer itself. It has its own lock, apart from the one guarding the options,
// since every log line takes it.
type ring struct {
	mu   sync.Mutex
	size int
	// entries grows up to size as lines arrive, so a short-lived command doesn't pay for
	// room it never fills. Once full, start is the oldest entry, and otherwise it's 0.
	entries  []Entry
	start    int
	last     uint64
	watchers map[chan struct{}]struct{}
}

var buffer = &ring{size: DefaultBufferSize, watchers: map[chan struct{}]struct{}{}}

// Buffered returns the entries that follow the one numbered after, or everything held when
// after is 0.
func Buffered(after uint64) Snapshot {
	return buffer.since(after)
}

// BufferSize is how many entries are kept.
func BufferSize() int {
	buffer.mu.Lock()
	defer buffer.mu.Unlock()
	return buffer.size
}

// Watch returns a channel that's signalled when there are new entries to read with
// [Buffered], and a function that ends the watch. Signals coalesce, and logging never waits
// for a watcher to take one.
func Watch() (<-chan struct{}, func()) {
	return buffer.watch()
}

func (r *ring) add(e Entry) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.size == 0 {
		return
	}

	r.last++
	e.Seq = r.last
	if len(r.entries) < r.size {
		r.entries = append(r.entries, e)
	} else {
		r.entries[r.start] = e
		r.start = (r.start + 1) % r.size
	}

	for ch := range r.watchers {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

// resize changes how many entries are kept, dropping the oldest if there are now too many.
func (r *ring) resize(size int) {
	size = max(size, 0)

	r.mu.Lock()
	defer r.mu.Unlock()
	if size == r.size {
		return
	}

	// A fresh slice in order from the oldest, which puts start back at 0 and lets go of the
	// old storage when shrinking.
	ordered := slices.Concat(r.entries[r.start:], r.entries[:r.start])
	if len(ordered) > size {
		ordered = slices.Clone(ordered[len(ordered)-size:])
	}
	r.size, r.entries, r.start = size, ordered, 0
}

func (r *ring) since(after uint64) Snapshot {
	r.mu.Lock()
	defer r.mu.Unlock()

	s := Snapshot{Last: r.last}
	if after >= r.last {
		return s
	}

	// Sequence numbers have no gaps, so what's wanted is a count of entries from the end.
	wanted := r.last - after
	held := uint64(len(r.entries))
	if wanted > held {
		s.Missed, wanted = wanted-held, held
	}
	s.Entries = make([]Entry, 0, wanted)
	for i := held - wanted; i < held; i++ {
		s.Entries = append(s.Entries, r.entries[(r.start+int(i))%len(r.entries)])
	}
	return s
}

func (r *ring) watch() (<-chan struct{}, func()) {
	ch := make(chan struct{}, 1)

	r.mu.Lock()
	defer r.mu.Unlock()
	r.watchers[ch] = struct{}{}

	return ch, func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		delete(r.watchers, ch)
	}
}

// bufferHandler is the [slog.Handler] that fills the buffer.
type bufferHandler struct {
	// attrs are those given to WithAttrs, already flattened.
	attrs []EntryAttr
	// prefix is the open groups' names, each followed by a dot.
	prefix string
}

func (h bufferHandler) Enabled(_ context.Context, level slog.Level) bool {
	return level >= levelVar.Level()
}

func (h bufferHandler) Handle(_ context.Context, rec slog.Record) error {
	// Attributes become strings here, so the buffer holds no live objects, and shows each
	// value as it was when logged. It's done before taking the buffer's lock, since a
	// value's own formatting method may itself log.
	attrs := slices.Clip(h.attrs)
	rec.Attrs(func(a slog.Attr) bool {
		attrs = appendAttr(attrs, h.prefix, a)
		return true
	})
	buffer.add(Entry{Time: rec.Time, Level: rec.Level, Message: rec.Message, Attrs: attrs})
	return nil
}

func (h bufferHandler) WithAttrs(as []slog.Attr) slog.Handler {
	// Clipped so that two handlers derived from this one can't write into the same array.
	h.attrs = slices.Clip(h.attrs)
	for _, a := range as {
		h.attrs = appendAttr(h.attrs, h.prefix, a)
	}
	return h
}

func (h bufferHandler) WithGroup(name string) slog.Handler {
	if name != "" {
		h.prefix += name + "."
	}
	return h
}

// appendAttr flattens one attribute onto attrs.
func appendAttr(attrs []EntryAttr, prefix string, a slog.Attr) []EntryAttr {
	v := a.Value.Resolve()
	if v.Kind() == slog.KindGroup {
		if a.Key != "" {
			prefix += a.Key + "."
		}
		for _, member := range v.Group() {
			attrs = appendAttr(attrs, prefix, member)
		}
		return attrs
	}
	if a.Key == "" && v.Equal(slog.Value{}) {
		return attrs
	}
	return append(attrs, EntryAttr{Key: prefix + a.Key, Value: valueString(v)})
}

// valueString formats a value as the console does.
func valueString(v slog.Value) string {
	if v.Kind() != slog.KindAny {
		return v.String()
	}
	if m, ok := v.Any().(encoding.TextMarshaler); ok {
		if text, err := m.MarshalText(); err == nil {
			return string(text)
		}
	}
	return fmt.Sprintf("%+v", v.Any())
}

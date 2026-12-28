package log

import (
	"errors"
	"log/slog"
	"slices"
	"strconv"
	"sync"
	"testing"
)

func testRing(size int) *ring {
	return &ring{size: size, watchers: map[chan struct{}]struct{}{}}
}

func addLines(r *ring, n int) {
	for range n {
		r.add(Entry{Message: strconv.FormatUint(r.last+1, 10)})
	}
}

// checkSnapshot compares a snapshot with the run of entries it should hold. Each test entry's
// message is its sequence number, so a misplaced one shows.
func checkSnapshot(t *testing.T, s Snapshot, first, last, missed uint64) {
	t.Helper()
	var want, got []string
	for n := first; n <= last; n++ {
		want = append(want, strconv.FormatUint(n, 10))
	}
	for _, e := range s.Entries {
		if e.Message != strconv.FormatUint(e.Seq, 10) {
			t.Errorf("entry %d holds message %q", e.Seq, e.Message)
		}
		got = append(got, e.Message)
	}
	if !slices.Equal(got, want) || s.Missed != missed {
		t.Errorf("got entries %v, missed %d; want %v, missed %d", got, s.Missed, want, missed)
	}
}

// A full buffer overwrites its oldest, and a reader that fell behind that far is told how much
// it lost.
func TestRingWrapAndCatchUp(t *testing.T) {
	r := testRing(4)
	addLines(r, 3)
	checkSnapshot(t, r.since(0), 1, 3, 0)

	addLines(r, 7)
	checkSnapshot(t, r.since(0), 7, 10, 6)
	checkSnapshot(t, r.since(3), 7, 10, 3)
	checkSnapshot(t, r.since(8), 9, 10, 0)
	checkSnapshot(t, r.since(10), 1, 0, 0)
}

// Resizing a buffer that has wrapped keeps the newest entries in order, and it carries on
// working at the new size. Off empties it without restarting the numbering.
func TestRingResize(t *testing.T) {
	r := testRing(4)
	addLines(r, 6)

	r.resize(6)
	checkSnapshot(t, r.since(0), 3, 6, 2)
	addLines(r, 3)
	checkSnapshot(t, r.since(0), 4, 9, 3)

	r.resize(2)
	checkSnapshot(t, r.since(0), 8, 9, 7)
	addLines(r, 1)
	checkSnapshot(t, r.since(0), 9, 10, 8)

	r.resize(0)
	r.add(Entry{Message: "dropped"})
	checkSnapshot(t, r.since(9), 1, 0, 1)

	r.resize(3)
	addLines(r, 1)
	checkSnapshot(t, r.since(10), 11, 11, 0)
}

// Logging, reading and resizing all happen at once in a running server, and a watcher that
// never takes its signal must not hold up a writer.
func TestRingConcurrent(t *testing.T) {
	r := testRing(50)
	ch, cancel := r.watch()
	defer cancel()

	var wg sync.WaitGroup
	wg.Go(func() {
		for i := range 500 {
			r.resize(i % 70)
		}
	})
	for range 4 {
		wg.Go(func() {
			for range 500 {
				r.add(Entry{})
				s := r.since(r.since(0).Last / 2)
				for i := 1; i < len(s.Entries); i++ {
					if s.Entries[i].Seq != s.Entries[i-1].Seq+1 {
						t.Errorf("entries %d and %d are adjacent", s.Entries[i-1].Seq, s.Entries[i].Seq)
						return
					}
				}
			}
		})
	}
	wg.Wait()

	r.resize(10)
	r.add(Entry{})
	select {
	case <-ch:
	default:
		t.Error("the watcher was never signalled")
	}
}

// The buffer takes what the level lets through, as the other destinations do, and records
// each line's parts.
func TestBufferSink(t *testing.T) {
	reset(t)
	read := captureStderr(t)
	defer read()
	if err := SetOptions(Options{Level: Option(LevelInfo), Colorize: Option(Never)}); err != nil {
		t.Fatalf("SetOptions: %v", err)
	}
	before := Buffered(0).Last

	Debug("below the level")
	list := []int{1, 2}
	slog.Default().With("a", 1).WithGroup("g").Info("kept", "err", errors.New("boom"),
		"list", list, slog.Group("h", "b", 2))
	list[0] = 9

	got := Buffered(before).Entries
	if len(got) != 1 {
		t.Fatalf("buffered %d entries, want 1: %+v", len(got), got)
	}
	want := []EntryAttr{{"a", "1"}, {"g.err", "boom"}, {"g.list", "[1 2]"}, {"g.h.b", "2"}}
	if got[0].Message != "kept" || got[0].Level != LevelInfo || !slices.Equal(got[0].Attrs, want) {
		t.Errorf("got %+v, want message %q with attrs %v", got[0], "kept", want)
	}
}

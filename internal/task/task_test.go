package task

import (
	"context"
	"errors"
	"runtime"
	"testing"
	"time"
)

// gate lets a test step an operation through its stages.
type gate chan struct{}

func (g gate) open() { close(g) }

// next reads one event, failing rather than hanging if none arrives.
func next(t *testing.T, s *Subscription) Event {
	t.Helper()
	select {
	case e := <-s.Events():
		return e
	case <-time.After(5 * time.Second):
		t.Fatal("no event arrived")
		return Event{}
	}
}

func drain(t *testing.T, s *Subscription) []Event {
	t.Helper()
	var got []Event
	timeout := time.After(5 * time.Second)
	for {
		select {
		case e, ok := <-s.Events():
			if !ok {
				return got
			}
			got = append(got, e)
		case <-timeout:
			t.Fatalf("subscription never closed; got %v", got)
		}
	}
}

func TestTwoSubscribersBothSeeEverything(t *testing.T) {
	r := NewRegistry(context.Background())
	release := make(gate)
	h := r.Start(KindRefresh, "", func(ctx context.Context, em Emitter) error {
		<-release
		em.Progress(1, 2, "one")
		em.Progress(2, 2, "two")
		return nil
	})
	a, b := h.Subscribe(), h.Subscribe()
	release.open()

	// Either may have had "one" coalesced away, but both must see the start, the latest
	// progress and the end.
	for name, s := range map[string]*Subscription{"a": a, "b": b} {
		got := drain(t, s)
		if n := len(got); n < 3 || got[0].Type != Started || got[n-2].Message != "two" || got[n-1].Type != Done {
			t.Errorf("subscriber %s got %v", name, got)
		}
	}
}

// A subscriber that never reads must not hold the operation up. It loses progress, is told
// how much, and still gets the terminal event.
func TestStalledSubscriber(t *testing.T) {
	r := NewRegistry(context.Background())
	release := make(gate)
	h := r.Start(KindRefresh, "", func(ctx context.Context, em Emitter) error {
		<-release
		for i := range int64(1000) {
			em.Progress(i, 1000, "")
		}
		return errors.New("boom")
	})
	stalled := h.Subscribe()
	release.open()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := h.Wait(ctx); err == nil || err.Error() != "boom" {
		t.Fatalf("Wait = %v, want the operation's error; the stalled subscriber may have blocked it", err)
	}
	if stalled.Discards() == 0 {
		t.Error("no discards counted for a subscriber that never read")
	}
	// What it does see is current: the last progress, not one from whenever it stopped
	// reading.
	got := drain(t, stalled)
	if n := len(got); got[n-2].Type != Progress || got[n-2].Current != 999 {
		t.Errorf("stalled subscriber's last progress = %v, want the latest", got[n-2])
	}
	if last := got[len(got)-1]; last.Type != Failed || last.Err == nil {
		t.Errorf("last event = %v, want Failed with its error", last)
	}
}

// Someone who starts watching halfway through sees where things stand straight away.
func TestLateJoinerSeesCurrentProgress(t *testing.T) {
	r := NewRegistry(context.Background())
	reported, release := make(gate), make(gate)
	h := r.Start(KindRefresh, "", func(ctx context.Context, em Emitter) error {
		em.Progress(3, 10, "three")
		reported.open()
		<-release
		return nil
	})
	<-reported
	s := h.Subscribe()
	first, second := next(t, s), next(t, s)
	if first.Type != Started || second.Type != Progress || second.Current != 3 || second.Total != 10 {
		t.Errorf("late joiner got %v then %v, want Started then the current progress", first, second)
	}
	release.open()
	if got := drain(t, s); got[len(got)-1].Type != Done {
		t.Errorf("late joiner ended with %v", got)
	}

	// Subscribing after the end still gets the whole story, then a closed channel.
	if got := drain(t, h.Subscribe()); len(got) != 3 || got[1].Current != 3 || got[2].Type != Done {
		t.Errorf("subscriber after the end got %v", got)
	}
}

func TestDedupe(t *testing.T) {
	r := NewRegistry(context.Background())
	release := make(gate)
	runs := 0
	op := func(ctx context.Context, em Emitter) error { runs++; <-release; return nil }

	first := r.Start(KindRefresh, "series:1", op)
	if again := r.Start(KindRefresh, "series:1", op); again != first {
		t.Error("a second start with a running key made a new operation")
	}
	if other := r.Start(KindRefresh, "series:2", func(context.Context, Emitter) error { return nil }); other == first {
		t.Error("a different key joined the first operation")
	}
	if other := r.Start(KindSync, "series:1", func(context.Context, Emitter) error { return nil }); other == first {
		t.Error("an operation of a different kind joined the first one")
	}
	release.open()
	first.Wait(context.Background())

	// Once it's finished, the key is free for a fresh run.
	if again := r.Start(KindRefresh, "series:1", func(context.Context, Emitter) error { return nil }); again == first {
		t.Error("a finished operation was joined instead of a new one started")
	}
	if runs != 1 {
		t.Errorf("deduplicated operation ran %d times", runs)
	}
}

func TestPanicBecomesFailure(t *testing.T) {
	r := NewRegistry(context.Background())
	h := r.Start(KindRefresh, "", func(context.Context, Emitter) error { panic("oops") })
	if err := h.Wait(context.Background()); !errors.Is(err, ErrPanicked) {
		t.Errorf("Wait = %v, want ErrPanicked", err)
	}
}

// Reacting to the Done event by starting the same operation must start a new one, which
// requires the finished operation to leave the registry before Done is published. Holding the
// registry lock pins that order down: while it's held, removal can't happen, so neither may
// Done.
func TestRemovedBeforeDone(t *testing.T) {
	r := NewRegistry(context.Background())
	release := make(gate)
	h := r.Start(KindRefresh, "k", func(context.Context, Emitter) error { <-release; return nil })
	s := h.Subscribe()
	next(t, s) // Started

	r.mu.Lock()
	release.open()
	select {
	case e := <-s.Events():
		t.Errorf("got %v while the operation was still registered", e)
	case <-time.After(100 * time.Millisecond):
	}
	r.mu.Unlock()
	if e := next(t, s); e.Type != Done {
		t.Errorf("got %v, want Done", e)
	}
}

func TestCloseSubscription(t *testing.T) {
	r := NewRegistry(context.Background())
	release := make(gate)
	h := r.Start(KindRefresh, "", func(ctx context.Context, em Emitter) error {
		<-release
		em.Progress(1, 1, "")
		return nil
	})
	s := h.Subscribe()
	s.Close()
	release.open()
	h.Wait(context.Background())
	s.Close() // twice is fine
	drain(t, s)
}

// An operation that exits its goroutine without returning still finishes, and frees its key.
func TestGoexitStillFinishes(t *testing.T) {
	r := NewRegistry(context.Background())
	h := r.Start(KindRefresh, "k", func(context.Context, Emitter) error { runtime.Goexit(); return nil })
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := h.Wait(ctx); !errors.Is(err, ErrAborted) {
		t.Errorf("Wait = %v, want ErrAborted", err)
	}
	if again := r.Start(KindRefresh, "k", func(context.Context, Emitter) error { return nil }); again == h {
		t.Error("the aborted operation still holds its key")
	}
	if err := r.Wait(ctx); err != nil {
		t.Errorf("registry Wait = %v", err)
	}
}

func TestFuture(t *testing.T) {
	r := NewRegistry(context.Background())
	ctx := context.Background()

	f := Start(r, KindRefresh, "k", func(context.Context, Emitter) (int64, error) { return 42, nil })
	s := f.Subscribe()
	if v, err := f.Value(ctx); v != 42 || err != nil {
		t.Errorf("Value = %d, %v; want 42", v, err)
	}
	// The value rides on Done too, for observers that only see events.
	if got := drain(t, s); got[len(got)-1].Result != int64(42) {
		t.Errorf("Done carried %v", got[len(got)-1].Result)
	}

	failing := Start(r, KindRefresh, "", func(context.Context, Emitter) (int64, error) { return 7, errors.New("no") })
	if v, err := failing.Value(ctx); v != 0 || err == nil {
		t.Errorf("failed Value = %d, %v; want zero and the error", v, err)
	}

	// A typed future that joins an operation producing nothing says so rather than
	// returning a zero value as though it were the answer.
	release := make(gate)
	r.Start(KindSync, "j", func(context.Context, Emitter) error { <-release; return nil })
	joined := Start(r, KindSync, "j", func(context.Context, Emitter) (int64, error) { return 1, nil })
	release.open()
	if _, err := joined.Value(ctx); err == nil {
		t.Error("a typed future joined to an untyped operation returned no error")
	}
}

// An operation can tell being cancelled from the registry stopping, which is what lets a
// download discard its partial file for one and keep it for the other.
func TestCancelCause(t *testing.T) {
	ctx, stop := context.WithCancel(context.Background())
	r := NewRegistry(ctx)
	cause := func(h *Handle, causes chan error) error {
		t.Helper()
		if err := h.Wait(context.Background()); err != nil {
			t.Fatal(err)
		}
		return <-causes
	}
	run := func(causes chan error) func(ctx context.Context, _ Emitter) error {
		return func(ctx context.Context, _ Emitter) error {
			<-ctx.Done()
			causes <- context.Cause(ctx)
			return nil
		}
	}

	c1 := make(chan error, 1)
	h := r.Start(KindDownload, "", run(c1))
	h.Cancel()
	if got := cause(h, c1); !errors.Is(got, ErrCancelled) {
		t.Errorf("cancelled: cause %v, want ErrCancelled", got)
	}

	c2 := make(chan error, 1)
	h = r.Start(KindDownload, "", run(c2))
	stop()
	if got := cause(h, c2); errors.Is(got, ErrCancelled) || got == nil {
		t.Errorf("registry stopped: cause %v, want a plain cancellation", got)
	}
}

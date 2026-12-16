package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strconv"
	"time"

	"github.com/spf13/cobra"

	"go.urandom.ca/stagehand/internal/app"
	"go.urandom.ca/stagehand/internal/config"
	"go.urandom.ca/stagehand/internal/library"
	"go.urandom.ca/stagehand/internal/log"
	"go.urandom.ca/stagehand/internal/manager"
	"go.urandom.ca/stagehand/internal/provider"
	"go.urandom.ca/stagehand/internal/store"
	"go.urandom.ca/stagehand/internal/task"
	"go.urandom.ca/stagehand/internal/tv"
)

// openStore opens the database for a command that reads or edits the library. It doesn't
// migrate: creating or upgrading the schema is db migrate's job, which takes the lock that
// keeps it from racing the daemon.
func openStore(ctx context.Context) (*app.App, error) {
	stagehand, err := app.Open(ctx, config.Global, app.Options{})
	if err != nil {
		return nil, storeError(err)
	}
	return stagehand, nil
}

// session is an opened app with a manager over it, for commands that do more than read and
// edit the database.
type session struct {
	*app.App
	*manager.Manager
}

// openSession opens the app with the given options and builds a manager over it. The manager's
// operations run under ctx.
func openSession(ctx context.Context, opts app.Options) (*session, error) {
	stagehand, err := app.Open(ctx, config.Global, opts)
	if err != nil {
		return nil, storeError(err)
	}
	m := manager.New(ctx, stagehand, manager.Options{UserAgent: userAgent(), HTTPCache: rootFlags.httpCache})
	// Before anything chooses a candidate, so nothing compares scores packed two ways.
	if err := m.RerankStored(ctx); err != nil {
		log.Warn("couldn't re-rank stored candidates for the new score layout", "error", err)
	}
	return &session{App: stagehand, Manager: m}, nil
}

// Close stops the manager, which pauses any downloads, then closes the app.
func (s *session) Close() error {
	// Bounded, so a wedged operation can't keep the process from exiting. Downloads notice
	// cancellation within a read, so this is far longer than a clean stop needs.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	return errors.Join(s.Manager.Close(ctx), s.App.Close())
}

// openLibrary opens a session and its library. The provider registry comes back too, for
// commands that talk to a provider directly as well.
func openLibrary(ctx context.Context) (*session, *library.Library, *provider.Registry, error) {
	s, err := openSession(ctx, app.Options{})
	if err != nil {
		return nil, nil, nil, err
	}
	registry, err := s.Providers(ctx)
	if err != nil {
		s.Close()
		return nil, nil, nil, managerError(err)
	}
	lib, err := s.Library(ctx)
	if err != nil {
		s.Close()
		return nil, nil, nil, managerError(err)
	}
	return s, lib, registry, nil
}

// managerError maps the manager's errors onto exit codes: a configuration problem or an invalid
// request is the user's to fix, like a malformed invocation.
func managerError(err error) error {
	if errors.Is(err, manager.ErrConfig) || errors.Is(err, manager.ErrInvalid) {
		return exitWith(exitUsage, err)
	}
	return storeError(err)
}

// interruptible returns a context cancelled by Ctrl-C, so an operation can stop cleanly
// rather than the process dying mid-transaction.
func interruptible() (context.Context, context.CancelFunc) {
	return signal.NotifyContext(context.Background(), os.Interrupt)
}

// watch renders an operation's events to stderr until it ends, and returns its error.
//
// It's an observer like any other: the operation doesn't know it's being printed, which is the
// same arrangement the web UI will use to stream progress to a browser.
//
// ctx must be the one the session was opened with, or an ancestor of it. Ctrl-C stops the
// operation by cancelling the session's operations, so with an unrelated ctx, watch would wait
// for the whole operation to finish.
func watch(ctx context.Context, cmd *cobra.Command, h *task.Handle) error {
	sub := h.Subscribe()
	defer sub.Close()
	out := cmd.ErrOrStderr()
	for {
		select {
		case e, ok := <-sub.Events():
			if !ok {
				return h.Wait(ctx)
			}
			renderEvent(out, e)
		case <-ctx.Done():
			// The manager's operations run under ctx too, so they're already stopping, and
			// stopping that way (not Cancel, which says the work isn't wanted) lets a download
			// pause rather than throw its partial away. Wait so nothing is left half-written
			// when the process exits.
			<-h.Finished()
			return ctx.Err()
		}
	}
}

func renderEvent(out io.Writer, e task.Event) {
	switch e.Type {
	case task.Progress:
		switch {
		case e.Message == "":
		case e.Total > 0:
			fmt.Fprintf(out, "[%d/%d] %s\n", e.Current, e.Total, e.Message)
		default:
			fmt.Fprintln(out, e.Message)
		}
	case task.Log:
		fmt.Fprintln(out, e.Message)
	}
}

// resolveSeries finds a series from a command-line argument: a numeric id, or a qualified
// provider id such as tvmaze:82.
func resolveSeries(ctx context.Context, st store.Store, arg string) (*tv.Series, error) {
	var s *tv.Series
	var err error
	if id, perr := strconv.ParseInt(arg, 10, 64); perr == nil {
		s, err = st.Series(ctx, id)
	} else {
		name, pid, qerr := provider.ParseQualifiedID(arg)
		if qerr != nil {
			return nil, usageErrorf("%q is not a series id or a provider:id", arg)
		}
		s, err = st.SeriesByProviderID(ctx, name, pid)
	}
	if errors.Is(err, store.ErrNotFound) {
		return nil, exitWith(exitNotFound, fmt.Errorf("no series %s", arg))
	}
	return s, err
}

package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strconv"

	"github.com/spf13/cobra"

	"go.urandom.ca/stagehand/internal/app"
	"go.urandom.ca/stagehand/internal/config"
	"go.urandom.ca/stagehand/internal/library"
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

// openLibrary opens the store and the providers, and builds a library over them. The registry
// comes back too, for commands that talk to a provider directly as well.
func openLibrary(ctx context.Context) (*app.App, *library.Library, *provider.Registry, error) {
	stagehand, err := openStore(ctx)
	if err != nil {
		return nil, nil, nil, err
	}
	cfg := stagehand.Settings.Config(ctx)
	registry, err := newProviderRegistry(cfg)
	if err != nil {
		stagehand.Close()
		return nil, nil, nil, err
	}
	lib := library.New(stagehand.Store, registry, task.NewRegistry(ctx), library.Options{
		Separator: cfg.Naming.Separator,
	})
	return stagehand, lib, registry, nil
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
			// Ask the operation to stop and wait for it to say it has, so nothing is left
			// half-written when the process exits.
			h.Cancel()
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

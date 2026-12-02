//go:build !windows

package cmd

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"go.urandom.ca/stagehand/internal/log"
)

// relaySignals turns SIGHUP into rereading stored settings and checking now, and SIGUSR1 into
// syncing metadata now, until ctx ends.
func relaySignals(ctx context.Context, stagehand *session) {
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGHUP, syscall.SIGUSR1)
	defer signal.Stop(signals)
	for {
		select {
		case <-ctx.Done():
			return
		case sig := <-signals:
			log.Info("received signal", "signal", sig)
			onSignal(ctx, stagehand, sig == syscall.SIGUSR1)
		}
	}
}

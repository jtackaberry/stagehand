package cmd

import "context"

// relaySignals does nothing on Windows, which has no SIGHUP or SIGUSR1 to relay.
func relaySignals(ctx context.Context, stagehand *session) {}

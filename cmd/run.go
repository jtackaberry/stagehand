package cmd

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/spf13/cobra"

	"go.urandom.ca/stagehand/internal/app"
	"go.urandom.ca/stagehand/internal/config"
	"go.urandom.ca/stagehand/internal/log"
	"go.urandom.ca/stagehand/internal/manager"
	"go.urandom.ca/stagehand/internal/server"
)

var (
	runCmd = &cobra.Command{
		Use:   "run",
		Short: "Run Stagehand: check for episodes on schedule, download them, and serve the web UI",
		Long: "Checks for new episodes at startup and at each of searchers.hours, syncs metadata " +
			"from the providers when a sync is due, and downloads what the checks find, resuming " +
			"downloads interrupted last time. SIGHUP rereads stored settings and checks now, and " +
			"SIGUSR1 syncs metadata now.\n\n" +
			"--once runs a single cycle instead (a sync if one is due, a check of every series, " +
			"and the downloads) and exits.",
		Args: cobra.NoArgs,
		RunE: runRun,
	}

	runFlags struct {
		once, force bool
	}
)

func init() {
	// Flag defaults come from the configuration defaults rather than being repeated here,
	// so --help advertises the value the program would actually use.
	defaults := config.Defaults().Web
	flags := runCmd.Flags()
	flags.IntP("port", "p", defaults.Port, `port to listen on`)
	flags.StringP("addr", "a", defaults.BindAddress, `address to listen on, empty for all interfaces`)
	flags.StringP("base", "b", defaults.BasePrefix, `base prefix path for resource URLs when behind a reverse proxy`)
	flags.Duration("shutdown-grace", defaults.ShutdownGracePeriod,
		`keep serving for this long after SIGTERM before exiting, for rolling deployments`)
	flags.BoolVar(&runFlags.once, "once", false, `run one cycle and exit, without serving`)
	flags.BoolVar(&runFlags.force, "force", false,
		`with --once, search even for episodes searched within searchers.results_ttl`)

	// Bound to configuration keys so the values layer like any other source, which leaves
	// the resolved configuration as the only thing the command has to read.
	config.Global.BindPFlag("web.port", flags.Lookup("port"))
	config.Global.BindPFlag("web.bind_address", flags.Lookup("addr"))
	config.Global.BindPFlag("web.base_prefix", flags.Lookup("base"))
	config.Global.BindPFlag("web.shutdown_grace_period", flags.Lookup("shutdown-grace"))

	rootCmd.AddCommand(runCmd)
}

func runRun(cmd *cobra.Command, args []string) error {
	if runFlags.force && !runFlags.once {
		return usageErrorf("--force only applies with --once")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	// The manager runs under this, so that the server failing stops the manager's downloads
	// too (pausing them), rather than leaving them running in a process that can't serve.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	// Exclusive: two schedules would search twice for everything, so a second instance has
	// to fail rather than quietly compete with the first. Downloads alone wouldn't need it,
	// since claims keep two processes off one download. Migrate: starting up is the ordinary
	// moment for a schema change, and db migrate exists for when it isn't.
	stagehand, err := openSession(ctx, app.Options{Migrate: true, Exclusive: true})
	if err != nil {
		return err
	}
	// Closing stops the manager, which pauses any downloads so the next start resumes them.
	defer stagehand.Close()

	cfg := stagehand.Settings.Config(ctx)
	if runFlags.once {
		log.Info("running one cycle", "database", cfg.Database.SQLite.Path)
		res, err := stagehand.RunOnce(ctx, runFlags.force)
		if ctx.Err() != nil {
			fmt.Fprintln(cmd.ErrOrStderr(), "interrupted: downloads are paused and resume when run again")
			return nil
		}
		if rootFlags.json {
			if jerr := printJSON(res); jerr != nil {
				return jerr
			}
		} else {
			fmt.Fprintf(stdout(cmd), "synced %t, %d episodes now wanted, %d searched of %d wanted, %d found, %d retrieved\n",
				res.Synced, res.Promoted, res.Searched, res.Wanted, res.Found, res.Retrieved)
		}
		return managerError(err)
	}

	log.Info("starting stagehand", "version", versionString, "built", versionBuildDate, "database", cfg.Database.SQLite.Path, "port", cfg.Web.Port)
	// Validation already parsed it, so this can only fail if the two drift apart.
	hosts, err := cfg.Web.Hosts()
	if err != nil {
		return err
	}
	go relaySignals(ctx, stagehand)

	// Either one ending ends both: a server that can't listen stops the schedule, and the
	// schedule stopping (on a signal) stops the server.
	serveErr := make(chan error, 1)
	go func() {
		defer cancel()
		serveErr <- server.NewServer(stagehand.Manager).
			WithBindAddress(cfg.Web.BindAddress).
			WithPort(cfg.Web.Port).
			WithBasePrefix(cfg.Web.BasePrefix).
			WithRequestLogging(cfg.Web.Logging).
			WithShutdownGrace(cfg.Web.ShutdownGracePeriod).
			WithSettings(cfg.Web.Settings).
			WithAllowedHosts(hosts).
			WithBuildDate(versionBuildDate).
			WithVersion(versionString).
			Run(ctx)
	}()
	runErr := stagehand.Run(ctx)
	cancel()
	return errors.Join(runErr, <-serveErr)
}

// onSignal says what a signal relaySignals listens for asks of a running manager.
func onSignal(ctx context.Context, stagehand *session, sync bool) {
	if sync {
		stagehand.Manager.Sync()
		return
	}
	if err := stagehand.Settings.Refresh(ctx); err != nil {
		log.Warn("rereading stored settings failed", "error", err)
	}
	stagehand.Check(manager.CheckRequest{})
}

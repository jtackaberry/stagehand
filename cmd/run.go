package cmd

import (
	"context"

	"github.com/spf13/cobra"

	"go.urandom.ca/stagehand/internal/app"
	"go.urandom.ca/stagehand/internal/config"
	"go.urandom.ca/stagehand/internal/log"
	"go.urandom.ca/stagehand/internal/server"
)

var runCmd = &cobra.Command{
	Use:   "run",
	Short: "Run the Stagehand server",
	RunE:  runRun,
}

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

	// Bound to configuration keys so the values layer like any other source, which leaves
	// the resolved configuration as the only thing the command has to read.
	config.Global.BindPFlag("web.port", flags.Lookup("port"))
	config.Global.BindPFlag("web.bind_address", flags.Lookup("addr"))
	config.Global.BindPFlag("web.base_prefix", flags.Lookup("base"))
	config.Global.BindPFlag("web.shutdown_grace_period", flags.Lookup("shutdown-grace"))

	rootCmd.AddCommand(runCmd)
}

func runRun(cmd *cobra.Command, args []string) error {
	ctx := context.Background()

	// Exclusive: the scheduler and the retrieval workers must be singular, so a second
	// instance has to fail rather than quietly compete with the first. Migrate: starting up
	// is the ordinary moment for a schema change, and db migrate exists for when it isn't.
	stagehand, err := app.Open(ctx, config.Global, app.Options{Migrate: true, Exclusive: true})
	if err != nil {
		return storeError(err)
	}
	defer stagehand.Close()

	cfg := stagehand.Settings.Config(ctx)
	log.Info("starting stagehand", "database", cfg.Database.SQLite.Path, "port", cfg.Web.Port)

	// Run blocks until a signal arrives and shuts the listener down, so the deferred Close
	// above is what releases the process lock on the way out.
	return server.NewServer().
		WithBindAddress(cfg.Web.BindAddress).
		WithPort(cfg.Web.Port).
		WithBasePrefix(cfg.Web.BasePrefix).
		WithRequestLogging(cfg.Web.Logging).
		WithShutdownGrace(cfg.Web.ShutdownGracePeriod).
		Run()
}

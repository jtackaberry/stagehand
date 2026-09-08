package cmd

import (
	"github.com/spf13/cobra"

	"go.urandom.ca/stagehand/internal/config"
	"go.urandom.ca/stagehand/internal/server"
	"go.urandom.ca/stagehand/internal/store"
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
	// Exclusive: the scheduler and the retrieval workers must be singular, so a second
	// instance has to fail rather than quietly compete with the first.
	st, err := openStore(store.OpenOptions{Migrate: true, Exclusive: true})
	if err != nil {
		return storeError(err)
	}
	defer st.Close()

	web := config.Global.Get().Web
	return server.NewServer().
		WithBindAddress(web.BindAddress).
		WithPort(web.Port).
		WithBasePrefix(web.BasePrefix).
		WithRequestLogging(web.Logging).
		WithShutdownGrace(web.ShutdownGracePeriod).
		Run()
}

package cmd

import (
	"errors"
	"fmt"
	"os"
	"runtime"
	"slices"
	"strings"

	"go.urandom.ca/stagehand/internal/config"
	"go.urandom.ca/stagehand/internal/log"

	"github.com/spf13/cobra"
)

var (

	// Set in Makefile via ldflags
	versionString    = "0.0.0"
	versionBuildDate = "1970-01-01T00:00:00+00:00"

	// rootCmd represents the base command when called without any subcommands
	rootCmd = &cobra.Command{
		Use:     "stagehand",
		Version: fmt.Sprintf("%s (built %s, %s)", versionString, versionBuildDate, runtime.Version()),
		Short:   "Stagehand is a TV show manager for Linux and Windows that automatically fetches episodes from Usenet",
		// Errors and usage are printed by Execute, which also decides the exit code.
		SilenceErrors:     true,
		SilenceUsage:      true,
		PersistentPreRunE: loadConfig,
		// Without this, cobra prints help for a bare invocation and reports success. A
		// caller that forgot to say what it wanted did not succeed.
		RunE: func(cmd *cobra.Command, args []string) error {
			cmd.Help()
			return errors.New("no command given, see --help")
		},
	}

	rootFlags struct {
		verbosity int
		cfgFiles  []string
		overrides []string
		noColor   bool
		json      bool
		dbPath    string
		httpCache bool
	}
)

func Execute() {
	rootCmd.SetFlagErrorFunc(func(cmd *cobra.Command, err error) error {
		// The invocation was malformed, so show how it should have looked.
		cmd.Println(cmd.UsageString())
		return exitWith(exitUsage, err)
	})

	err := rootCmd.Execute()
	if err == nil {
		return
	}
	code := exitCode(err)
	// A mistyped subcommand is a usage error, but cobra reports it as a plain error with no
	// distinguishing type, so the message is all there is to go on.
	if code == exitFailure && strings.HasPrefix(err.Error(), "unknown command") {
		code = exitUsage
	}
	fmt.Fprintf(os.Stderr, "stagehand: %v\n", err)
	os.Exit(code)
}

func init() {
	flags := rootCmd.PersistentFlags()
	flags.CountVarP(&rootFlags.verbosity, "verbose", "v",
		`raise log level to debug, or to trace when repeated (-vv)`)
	// StringArray rather than StringSlice for both of these: StringSlice splits on commas,
	// which mangles a path containing one and destroys values like --set
	// searchers.hours="4, 11, 16, 21".
	flags.StringArrayVarP(&rootFlags.cfgFiles, "config", "c", config.DefaultConfigGlobs(),
		`config file or directory, repeatable and merged in order`)
	flags.StringArrayVar(&rootFlags.overrides, "set", nil,
		`override a config value, as key=value, repeatable`)
	flags.BoolVar(&rootFlags.noColor, "no-color", false, `disable colorized output`)
	flags.BoolVar(&rootFlags.json, "json", false, `machine-readable output on stdout`)
	flags.StringVar(&rootFlags.dbPath, "db", "",
		`SQLite database path, shorthand for --set database.sqlite.path`)
	// Not a configuration key on purpose. It is a development aid with one sensible location
	// and nothing to tune, and invalidating it means deleting the directory.
	flags.BoolVar(&rootFlags.httpCache, "http-cache", false,
		`cache HTTP responses on disk, to avoid re-asking a provider the same question`)
}

// loadConfig runs before every command and brings up configuration and logging, in that
// order but in two passes: the loader reports what it's doing as it goes, so logging has to
// be usable at the requested verbosity before the load starts, and can only be told about
// misc.loglevel and the log file once the load has finished.
func loadConfig(cmd *cobra.Command, args []string) error {
	if rootFlags.noColor {
		if err := log.SetOptions(log.Options{Colorize: log.Option(log.Never)}); err != nil {
			return err
		}
	}

	overrides := slices.Clone(rootFlags.overrides)
	if level := verbosityLevel(rootFlags.verbosity); level != "" {
		// Expressed as an override rather than pushed straight at the logger, so it layers
		// like any other explicit instruction: it beats the config file now, and it will
		// beat a stored database override later.
		overrides = append(overrides, "misc.loglevel="+level)
		log.SetLevel(log.GetLevelFromString(level))
	} else {
		// Anything logged before the configuration is read is emitted at this level, since
		// misc.loglevel isn't known yet. That's what -v is for.
		log.SetLevel(log.LevelInfo)
	}

	if rootFlags.dbPath != "" {
		// Shorthand for the pair of keys that locate a SQLite database. Expressed as
		// overrides so it layers exactly like --set and shows up in Overridden().
		overrides = append(overrides,
			"database.type=sqlite",
			"database.sqlite.path="+rootFlags.dbPath)
	}

	cfg, err := config.Global.Load(rootFlags.cfgFiles, overrides)
	if err != nil {
		// Being pointed at a config file that doesn't exist or doesn't parse is the
		// invocation being wrong, which is worth distinguishing from a runtime failure.
		return exitWith(exitUsage, err)
	}

	err = log.SetOptions(log.Options{
		Level: log.Option(log.GetLevelFromString(cfg.Misc.LogLevel)),
		File:  log.Option(cfg.Misc.LogFile()),

		BufferSize: log.Option(cfg.Misc.LogBuffer),
	})
	if err != nil {
		// Losing the log file is worth complaining about but not worth refusing to start
		// over: the console sink is unaffected and is the primary one.
		log.Warn("file logging is disabled", "err", err)
	}

	// Logged once the configured level is in force, so that a config file asking for debug
	// gets to see at least this much of the bootstrap.
	log.Debug("configuration loaded",
		"files", rootFlags.cfgFiles, "overrides", len(overrides), "logfile", cfg.Misc.LogFile())
	return nil
}

// verbosityLevel maps repeated -v flags onto level names, and returns empty when the user
// asked for nothing so that misc.loglevel is left to speak for itself.
func verbosityLevel(count int) string {
	switch {
	case count >= 2:
		return "trace"
	case count == 1:
		return "debug"
	default:
		return ""
	}
}

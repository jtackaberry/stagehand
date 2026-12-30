package cmd

import (
	"errors"
	"fmt"
	"slices"

	"github.com/spf13/cobra"

	"go.urandom.ca/stagehand/internal/app"
	"go.urandom.ca/stagehand/internal/libpath"
	"go.urandom.ca/stagehand/internal/notify"
)

var (
	notifyCmd = &cobra.Command{
		Use:   "notify",
		Short: "Try the notifiers",
	}

	notifyTestCmd = &cobra.Command{
		Use:   "test",
		Short: "Send a test notification through each enabled notifier",
		Long: "Each is tried as the web UI's Settings page tries it. Kodi shows the message as a toast, " +
			"even with notifiers.kodi.notify off, since showing it is the test. Jellyfin has nothing " +
			"to show it on, so it's only asked whether it accepts the API key.",
		Args: cobra.NoArgs,
		RunE: runNotifyTest,
	}

	notifyLibraryCmd = &cobra.Command{
		Use:   "library-update",
		Short: "Ask the media library to rescan, as a download would",
		Long: "With --series, scans that series' directory, mapped to the media centre's view of it " +
			"(notifiers.kodi.tvdir, notifiers.jellyfin.tvdir). Kodi only does so when " +
			"notifiers.kodi.individual is on. Without --series, rescans everything.",
		Args: cobra.NoArgs,
		RunE: runNotifyLibrary,
	}

	notifyFlags struct {
		notifier, series string
	}
)

func init() {
	for _, c := range []*cobra.Command{notifyTestCmd, notifyLibraryCmd} {
		c.Flags().StringVar(&notifyFlags.notifier, "notifier", "", `only this notifier, which must be enabled`)
	}
	notifyLibraryCmd.Flags().StringVar(&notifyFlags.series, "series", "", `scan only this series' directory`)
	notifyCmd.AddCommand(notifyTestCmd, notifyLibraryCmd)
	rootCmd.AddCommand(notifyCmd)
}

func runNotifyTest(cmd *cobra.Command, args []string) error {
	ctx, stop := interruptible()
	defer stop()
	stagehand, err := openSession(ctx, app.Options{OptionalStore: true})
	if err != nil {
		return err
	}
	defer stagehand.Close()
	// Built only to say which are enabled. Each is tested as the Settings page tests it.
	notifiers, err := stagehand.Notifiers(ctx, notifyFlags.notifier)
	if err != nil {
		// The ones that could be built are still worth trying.
		if len(notifiers) == 0 {
			return managerError(err)
		}
		fmt.Fprintf(cmd.ErrOrStderr(), "skipping: %v\n", err)
	}
	// A toast published here would reach only the pages this process serves, and it serves
	// none. The web UI's Settings page sends a test toast instead.
	notifiers = slices.DeleteFunc(notifiers, func(n notify.Notifier) bool {
		if n.Name() == notify.WebName {
			fmt.Fprintf(stdout(cmd), "%s: skipped, since only stagehand run shows toasts (use Settings in the web UI)\n", n.Name())
			return true
		}
		return false
	})
	if len(notifiers) == 0 {
		return usageErrorf("no notifiers are enabled (notifiers.enabled)")
	}
	var failed error
	for _, n := range notifiers {
		did, err := stagehand.TestNotifier(ctx, n.Name(), nil)
		if err != nil {
			failed = errors.Join(failed, err)
			fmt.Fprintf(stdout(cmd), "%s: failed: %v\n", n.Name(), err)
			continue
		}
		fmt.Fprintf(stdout(cmd), "%s: %s\n", n.Name(), did)
	}
	return failed
}

func runNotifyLibrary(cmd *cobra.Command, args []string) error {
	ctx, stop := interruptible()
	defer stop()
	stagehand, err := openSession(ctx, app.Options{OptionalStore: notifyFlags.series == ""})
	if err != nil {
		return err
	}
	defer stagehand.Close()
	var dirs []string
	if notifyFlags.series != "" {
		s, err := resolveSeries(ctx, stagehand.Store, notifyFlags.series)
		if err != nil {
			return err
		}
		dirs = []string{libpath.SeriesDir(stagehand.Settings.Config(ctx), s)}
	}
	updates, err := stagehand.UpdateLibraries(ctx, notifyFlags.notifier, dirs)
	if err != nil {
		// The ones that could be built were still asked.
		if len(updates) == 0 {
			return managerError(err)
		}
		fmt.Fprintf(cmd.ErrOrStderr(), "skipping: %v\n", err)
	}
	if len(updates) == 0 {
		return usageErrorf("no enabled notifier can update a library (enable kodi or jellyfin)")
	}
	var failed error
	for _, u := range updates {
		if u.Err != nil {
			failed = errors.Join(failed, u.Err)
			fmt.Fprintf(stdout(cmd), "%s: failed: %v\n", u.Notifier, u.Err)
			continue
		}
		fmt.Fprintf(stdout(cmd), "%s: scan requested\n", u.Notifier)
	}
	return failed
}

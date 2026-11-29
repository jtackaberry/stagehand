package cmd

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"go.urandom.ca/stagehand/internal/config/loader"
	"go.urandom.ca/stagehand/internal/library"
	"go.urandom.ca/stagehand/internal/provider"
	"go.urandom.ca/stagehand/internal/store"
	"go.urandom.ca/stagehand/internal/tv"
)

var (
	seriesCmd = &cobra.Command{
		Use:   "series",
		Short: "Manage subscribed series",
	}

	seriesAddCmd = &cobra.Command{
		Use:   "add <provider:id>",
		Short: "Subscribe to a series",
		Long: "Fetches the series from the provider and stores it with its episodes. The provider " +
			"it's added from becomes its preferred provider, whose episode numbering is " +
			"authoritative.\n\n" +
			"--catalogue decides what happens to episodes that have already aired: none ignores " +
			"them so only new episodes are wanted, and aired wants the back catalogue apart from " +
			"specials. Episodes not yet aired always start undecided, and become wanted as they air.",
		Args: cobra.ExactArgs(1),
		RunE: runSeriesAdd,
	}

	seriesListCmd = &cobra.Command{
		Use:   "list",
		Short: "List subscribed series",
		Args:  cobra.NoArgs,
		RunE:  runSeriesList,
	}

	seriesShowCmd = &cobra.Command{
		Use:   "show <series>",
		Short: "Show a series' settings and metadata",
		Long:  "<series> is a series id, or a provider id such as tvmaze:82.",
		Args:  cobra.ExactArgs(1),
		RunE:  runSeriesShow,
	}

	seriesSetCmd = &cobra.Command{
		Use:   "set <series> key=value...",
		Short: "Change subscription settings",
		Long: "Keys: ordering, quality, path, flat, paused, identifier, search_string, language, " +
			"warn_conflicts. An empty value clears ordering, search_string and language.\n\n" +
			"Changing path doesn't move any files: it changes where the series is expected to be.",
		Args: cobra.MinimumNArgs(2),
		RunE: runSeriesSet,
	}

	seriesRmCmd = &cobra.Command{
		Use:   "rm <series>",
		Short: "Unsubscribe from a series",
		Long: "Deletes the subscription and everything stored about its episodes. Files on disk " +
			"are never touched.",
		Args: cobra.ExactArgs(1),
		RunE: runSeriesRm,
	}

	seriesRefreshCmd = &cobra.Command{
		Use:   "refresh <series> | --all",
		Short: "Re-fetch metadata from the provider",
		Long: "Updates names, air dates and numbering from the provider. Episode statuses, " +
			"downloaded files and the series directory are never changed by a refresh.",
		Args: cobra.MaximumNArgs(1),
		RunE: runSeriesRefresh,
	}

	seriesFlags struct {
		quality, path, identifier, searchString, language, catalogue string
		flat, paused, episodes, all                                  bool
	}
)

func init() {
	f := seriesAddCmd.Flags()
	f.StringVar(&seriesFlags.quality, "quality", "HD", `quality to look for: UHD, HD, SD or Any`)
	f.StringVar(&seriesFlags.path, "path", "", `series directory (default: derived from the series name)`)
	f.BoolVar(&seriesFlags.flat, "flat", false, `put episodes directly in the series directory, without season directories`)
	f.StringVar(&seriesFlags.identifier, "identifier", "epcode", `how releases name episodes: epcode or date`)
	f.StringVar(&seriesFlags.searchString, "search-string", "", `search for this instead of the series name`)
	f.StringVar(&seriesFlags.language, "language", "", `language to prefer, overriding misc.language`)
	f.StringVar(&seriesFlags.catalogue, "catalogue", "none", `episodes already aired: none or aired`)
	f.BoolVar(&seriesFlags.paused, "paused", false, `subscribe paused`)

	seriesShowCmd.Flags().BoolVar(&seriesFlags.episodes, "episodes", false, `also list the episodes`)
	seriesRefreshCmd.Flags().BoolVar(&seriesFlags.all, "all", false, `refresh every series`)

	seriesCmd.AddCommand(seriesAddCmd, seriesListCmd, seriesShowCmd, seriesSetCmd, seriesRmCmd, seriesRefreshCmd)
	rootCmd.AddCommand(seriesCmd)
}

func runSeriesAdd(cmd *cobra.Command, args []string) error {
	name, id, err := provider.ParseQualifiedID(args[0])
	if err != nil {
		return usageErrorf("%v", err)
	}
	quality, err := tv.ParseQuality(seriesFlags.quality)
	if err != nil {
		return usageErrorf("%v", err)
	}
	identifier, err := tv.ParseIdentifier(seriesFlags.identifier)
	if err != nil {
		return usageErrorf("%v", err)
	}
	catalogue, err := library.ParseCatalogue(seriesFlags.catalogue)
	if err != nil {
		return usageErrorf("%v", err)
	}

	ctx, stop := interruptible()
	defer stop()
	stagehand, lib, err := openLibrary(ctx)
	if err != nil {
		return err
	}
	defer stagehand.Close()

	f := lib.Add(library.AddRequest{
		Provider: name,
		ID:       id,
		Subscription: tv.Subscription{
			Quality: quality, Path: seriesFlags.path, Flat: seriesFlags.flat, Paused: seriesFlags.paused,
			Identifier: identifier, SearchString: seriesFlags.searchString, Language: seriesFlags.language,
			WarnConflicts: true,
		},
		Catalogue: catalogue,
	})
	if err := watch(ctx, cmd, f.Handle); err != nil {
		if errors.Is(err, library.ErrAlreadySubscribed) {
			return exitWith(exitFailure, err)
		}
		return err
	}
	seriesID, err := f.Value(ctx)
	if err != nil {
		return err
	}
	s, err := stagehand.Store.Series(ctx, seriesID)
	if err != nil {
		return err
	}
	if rootFlags.json {
		return printJSON(s)
	}
	printSeries(cmd, s)
	return nil
}

func runSeriesList(cmd *cobra.Command, args []string) error {
	ctx := context.Background()
	stagehand, err := openStore(ctx)
	if err != nil {
		return err
	}
	defer stagehand.Close()

	all, err := stagehand.Store.ListSeries(ctx)
	if err != nil {
		return err
	}
	if rootFlags.json {
		if all == nil {
			all = []*tv.Series{}
		}
		return printJSON(all)
	}
	w := tabwriter.NewWriter(stdout(cmd), 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "ID\tNAME\tPROVIDER\tSTATUS\tQUALITY\tPATH\tFLAGS")
	for _, s := range all {
		fmt.Fprintf(w, "%d\t%s\t%s:%s\t%s\t%s\t%s\t%s\n", s.ID, s.Name, s.Preferred, s.Providers[s.Preferred],
			s.Status, s.Quality, s.Path, seriesFlagsText(s))
	}
	return w.Flush()
}

func seriesFlagsText(s *tv.Series) string {
	var flags []string
	if s.Paused {
		flags = append(flags, "paused")
	}
	if s.Flat {
		flags = append(flags, "flat")
	}
	if s.Identifier == tv.IdentifierDate {
		flags = append(flags, "by-date")
	}
	return strings.Join(flags, ",")
}

func runSeriesShow(cmd *cobra.Command, args []string) error {
	ctx := context.Background()
	stagehand, err := openStore(ctx)
	if err != nil {
		return err
	}
	defer stagehand.Close()

	s, err := resolveSeries(ctx, stagehand.Store, args[0])
	if err != nil {
		return err
	}
	var eps []*tv.Episode
	if seriesFlags.episodes {
		if eps, err = stagehand.Store.ListEpisodes(ctx, store.EpisodeFilter{SeriesID: &s.ID}); err != nil {
			return err
		}
	}
	if rootFlags.json {
		if !seriesFlags.episodes {
			return printJSON(s)
		}
		return printJSON(struct {
			*tv.Series
			Episodes []*tv.Episode `json:"episodes"`
		}{s, nonNil(eps)})
	}
	printSeries(cmd, s)
	if seriesFlags.episodes {
		fmt.Fprintln(stdout(cmd))
		return printEpisodes(cmd, eps, nil)
	}
	return nil
}

func printSeries(cmd *cobra.Command, s *tv.Series) {
	out := stdout(cmd)
	row := func(k string, v any) { fmt.Fprintf(out, "%-16s %v\n", k, v) }
	row("id", s.ID)
	row("name", s.Name)
	row("status", s.Status)
	if s.Started != "" {
		row("started", s.Started)
	}
	if s.Airtime != "" || s.Runtime != 0 {
		row("airs", fmt.Sprintf("%s, %d minutes", orDash(s.Airtime), s.Runtime))
	}
	for _, name := range sortedKeys(s.Providers) {
		row("provider", fmt.Sprintf("%s:%s%s", name, s.Providers[name], map[bool]string{true: " (preferred)"}[name == s.Preferred]))
	}
	row("path", s.Path)
	row("quality", s.Quality)
	row("identifier", s.Identifier)
	if s.Ordering != "" {
		row("ordering", s.Ordering)
	}
	if s.SearchString != "" {
		row("search_string", s.SearchString)
	}
	if s.Language != "" {
		row("language", s.Language)
	}
	row("flat", s.Flat)
	row("paused", s.Paused)
	row("warn_conflicts", s.WarnConflicts)
	row("added", s.AddedAt.Local().Format("2006-01-02 15:04"))
	if s.RefreshedAt != nil {
		row("refreshed", s.RefreshedAt.Local().Format("2006-01-02 15:04"))
	}
}

func runSeriesSet(cmd *cobra.Command, args []string) error {
	ctx := context.Background()
	stagehand, err := openStore(ctx)
	if err != nil {
		return err
	}
	defer stagehand.Close()

	s, err := resolveSeries(ctx, stagehand.Store, args[0])
	if err != nil {
		return err
	}
	sub := s.Subscription
	for _, kv := range args[1:] {
		key, value, ok := strings.Cut(kv, "=")
		if !ok {
			return usageErrorf("%q is not key=value", kv)
		}
		if err := setSubscriptionField(&sub, strings.TrimSpace(key), strings.TrimSpace(value)); err != nil {
			return usageErrorf("%v", err)
		}
	}
	if err := stagehand.Store.UpdateSubscription(ctx, s.ID, sub); err != nil {
		return err
	}
	if s, err = stagehand.Store.Series(ctx, s.ID); err != nil {
		return err
	}
	if rootFlags.json {
		return printJSON(s)
	}
	printSeries(cmd, s)
	return nil
}

func setSubscriptionField(sub *tv.Subscription, key, value string) error {
	var err error
	switch key {
	case "provider", "preferred":
		// Switching providers means finding the series on the other one first, which needs
		// identity resolution across providers.
		return errors.New("changing the preferred provider isn't supported yet")
	case "ordering":
		sub.Ordering = value
	case "quality":
		sub.Quality, err = tv.ParseQuality(value)
	case "path":
		if value == "" {
			return errors.New("path can't be empty")
		}
		sub.Path = value
	case "identifier":
		sub.Identifier, err = tv.ParseIdentifier(value)
	case "search_string":
		sub.SearchString = value
	case "language":
		sub.Language = value
	case "flat":
		sub.Flat, err = loader.ParseBool(value)
	case "paused":
		sub.Paused, err = loader.ParseBool(value)
	case "warn_conflicts":
		sub.WarnConflicts, err = loader.ParseBool(value)
	default:
		return fmt.Errorf("%q is not a subscription setting", key)
	}
	if err != nil {
		return fmt.Errorf("%s: %w", key, err)
	}
	return nil
}

func runSeriesRm(cmd *cobra.Command, args []string) error {
	ctx := context.Background()
	stagehand, err := openStore(ctx)
	if err != nil {
		return err
	}
	defer stagehand.Close()

	s, err := resolveSeries(ctx, stagehand.Store, args[0])
	if err != nil {
		return err
	}
	if err := stagehand.Store.RemoveSeries(ctx, s.ID); err != nil {
		return err
	}
	if rootFlags.json {
		return printJSON(map[string]any{"removed": s.ID})
	}
	// Said explicitly, because "remove series" could plausibly mean either.
	fmt.Fprintf(stdout(cmd), "removed series %d (%s). Files in %s were not touched.\n", s.ID, s.Name, s.Path)
	return nil
}

func runSeriesRefresh(cmd *cobra.Command, args []string) error {
	if seriesFlags.all == (len(args) == 1) {
		return usageErrorf("give either a series or --all")
	}
	ctx, stop := interruptible()
	defer stop()
	stagehand, lib, err := openLibrary(ctx)
	if err != nil {
		return err
	}
	defer stagehand.Close()

	if seriesFlags.all {
		return watch(ctx, cmd, lib.RefreshAll())
	}
	s, err := resolveSeries(ctx, stagehand.Store, args[0])
	if err != nil {
		return err
	}
	return watch(ctx, cmd, lib.Refresh(s.ID))
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

// nonNil makes an empty result encode as [] rather than null, which is kinder to jq.
func nonNil[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}

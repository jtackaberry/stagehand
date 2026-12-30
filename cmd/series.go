package cmd

import (
	"context"
	"errors"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"go.urandom.ca/stagehand/internal/app"
	"go.urandom.ca/stagehand/internal/config"
	"go.urandom.ca/stagehand/internal/library"
	"go.urandom.ca/stagehand/internal/log"
	"go.urandom.ca/stagehand/internal/provider"
	"go.urandom.ca/stagehand/internal/reconcile"
	"go.urandom.ca/stagehand/internal/search"
	"go.urandom.ca/stagehand/internal/store"
	"go.urandom.ca/stagehand/internal/tv"
)

var (
	seriesCmd = &cobra.Command{
		Use:   "series",
		Short: "Manage subscribed series",
	}

	seriesAddCmd = &cobra.Command{
		Use:   "add <provider:id | name>",
		Short: "Subscribe to a series",
		Long: "Fetches the series from the provider and stores it with its episodes, and looks for " +
			"it on the other enabled providers. The provider it's added from becomes its preferred " +
			"provider, whose episode numbering is authoritative.\n\n" +
			"Given a name, it searches --provider (by default the first enabled one) and adds the " +
			"result whose name matches exactly. A year in parentheses, as in \"The Office (2005)\", " +
			"must match too. When that isn't exactly one result, it lists the candidates instead.\n\n" +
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
		Long: "Keys: provider, ordering, resolutions, dynamic_range, path, flat, paused, identifier, " +
			"search_string, audio, warn_conflicts. An empty value clears search_string and audio.\n\n" +
			"resolutions and dynamic_range are what releases the series accepts, most preferred first " +
			"and comma-separated: resolutions from UHD, HD and SD (resolutions=UHD,HD), dynamic_range " +
			"from DV, HDR10+, HDR and SDR (HDR covers HDR10 and HLG). Neither can be empty.\n\n" +
			"audio is the audio languages you'll accept, most preferred first and comma-separated: " +
			"codes such as en or ja, and original for whatever the series was made in. Empty " +
			"means misc.audio.\n\n" +
			"search_string is the title spelled your own way, or several ways separated by commas. " +
			"Searches query those instead of the series name, and releases may use any of them or " +
			"the name.\n\n" +
			"provider switches the preferred provider, finding the series there first if need be, " +
			"and renumbers the episodes to that provider's codes. It clears the ordering, and can't " +
			"be combined with other keys. Downloaded files keep their names, so with any downloads " +
			"it needs --yes.\n\n" +
			"ordering switches to another of the provider's episode orderings (see provider " +
			"orderings), or its default when empty, and refreshes the series at once, which " +
			"renumbers the episodes. Downloaded files keep their names. It can't be combined " +
			"with other keys.\n\n" +
			"Changing path doesn't move any files: it changes where the series is expected to be.",
		Args: cobra.MinimumNArgs(2),
		RunE: runSeriesSet,
	}

	seriesRmCmd = &cobra.Command{
		Use:   "rm <series>",
		Short: "Unsubscribe from a series",
		Long: "Deletes the subscription and everything stored about its episodes. Downloaded " +
			"episodes are never touched, but partial downloads are deleted, since nothing could " +
			"resume them.",
		Args: cobra.ExactArgs(1),
		RunE: runSeriesRm,
	}

	seriesSyncCmd = &cobra.Command{
		Use:   "sync",
		Short: "Refresh the series the providers report as changed, then want what has aired",
		Long: "Asks each enabled provider what changed since its last sync and refreshes those " +
			"series, or every series when the provider can't say. A provider's sync position only " +
			"advances when all of its series refreshed. Then undecided episodes that have aired " +
			"become wanted, as they would after a scheduled sync.",
		Args: cobra.NoArgs,
		RunE: runSeriesSync,
	}

	seriesRefreshCmd = &cobra.Command{
		Use:   "refresh <series> | --all",
		Short: "Re-fetch metadata from the provider",
		Long: "Updates names, air dates and numbering from the provider. Episode statuses, " +
			"downloaded files and the series directory are never changed by a refresh.",
		Args: cobra.MaximumNArgs(1),
		RunE: runSeriesRefresh,
	}

	seriesAckCmd = &cobra.Command{
		Use:   "ack <series>",
		Short: "Acknowledge that a series' providers disagree",
		Long: "Stops a series' conflicts being flagged. The acknowledgement lapses by itself once a " +
			"refresh finds the providers agreeing again, so a conflict that comes back later is " +
			"flagged afresh. --undo withdraws it now.",
		Args: cobra.ExactArgs(1),
		RunE: runSeriesAck,
	}

	seriesImageCmd = &cobra.Command{
		Use:   "image <series> poster|banner",
		Short: "Write out a series' cached poster or banner",
		Long: "Writes the image to the file named by -o, or to stdout. Images are cached when a " +
			"series is added or refreshed.",
		Args: cobra.ExactArgs(2),
		RunE: runSeriesImage,
	}

	seriesFlags struct {
		resolutions, dynamicRange, quality, path, identifier string
		searchString, audio, catalogue, provider             string
		flat, paused, episodes, all, yes, undo               bool
		output                                               string
	}
)

func init() {
	f := seriesAddCmd.Flags()
	f.StringVar(&seriesFlags.resolutions, "resolutions", "", `resolutions to accept, most preferred first: UHD, HD, SD (default: defaults.resolutions, adjusted for the series)`)
	f.StringVar(&seriesFlags.dynamicRange, "dynamic-range", "", `dynamic ranges to accept, most preferred first: DV, HDR10+, HDR, SDR (default: defaults.dynamic_range)`)
	f.StringVar(&seriesFlags.quality, "quality", "", `replaced by --resolutions`)
	_ = f.MarkHidden("quality")
	f.StringVar(&seriesFlags.path, "path", "", `series directory (default: derived from the series name)`)
	f.BoolVar(&seriesFlags.flat, "flat", false, `put episodes directly in the series directory, without season directories`)
	f.StringVar(&seriesFlags.identifier, "identifier", "", `how releases name episodes: epcode or date (default: date for talk shows and news, otherwise epcode)`)
	f.StringVar(&seriesFlags.searchString, "search-string", "", `query these comma-separated spellings instead of the series name, and accept them in release names`)
	f.StringVar(&seriesFlags.audio, "audio", "", `audio languages to accept, most preferred first, overriding misc.audio (e.g. "en,original")`)
	f.StringVar(&seriesFlags.catalogue, "catalogue", "none", `episodes already aired: none or aired`)
	f.BoolVar(&seriesFlags.paused, "paused", false, `subscribe paused`)
	f.StringVar(&seriesFlags.provider, "provider", "", `provider to search when adding by name (default: the first enabled)`)

	seriesSetCmd.Flags().BoolVar(&seriesFlags.yes, "yes", false, `switch provider even though downloaded episodes may be renumbered`)

	seriesShowCmd.Flags().BoolVar(&seriesFlags.episodes, "episodes", false, `also list the episodes`)
	seriesRefreshCmd.Flags().BoolVar(&seriesFlags.all, "all", false, `refresh every series`)

	seriesAckCmd.Flags().BoolVar(&seriesFlags.undo, "undo", false, `withdraw the acknowledgement`)

	seriesImageCmd.Flags().StringVarP(&seriesFlags.output, "output", "o", "", `file to write the image to`)

	seriesCmd.AddCommand(seriesAddCmd, seriesListCmd, seriesShowCmd, seriesSetCmd, seriesRmCmd, seriesRefreshCmd,
		seriesSyncCmd, seriesAckCmd, seriesImageCmd)
	rootCmd.AddCommand(seriesCmd)
}

func runSeriesAdd(cmd *cobra.Command, args []string) error {
	if cmd.Flags().Changed("quality") {
		return usageErrorf("--quality is now --resolutions, a list such as --resolutions UHD,HD")
	}
	// Empty lists let the library choose from what the provider says about the series.
	var (
		resolutions tv.Resolutions
		dynamic     tv.DynamicRanges
		err         error
	)
	if seriesFlags.resolutions != "" {
		if resolutions, err = tv.ParseResolutions(seriesFlags.resolutions); err != nil {
			return usageErrorf("--resolutions: %v", err)
		}
	}
	if seriesFlags.dynamicRange != "" {
		if dynamic, err = tv.ParseDynamicRanges(seriesFlags.dynamicRange); err != nil {
			return usageErrorf("--dynamic-range: %v", err)
		}
	}
	// Empty lets the library choose from the series' genres.
	var identifier tv.Identifier
	if seriesFlags.identifier != "" {
		if identifier, err = tv.ParseIdentifier(seriesFlags.identifier); err != nil {
			return usageErrorf("%v", err)
		}
	}
	catalogue, err := library.ParseCatalogue(seriesFlags.catalogue)
	if err != nil {
		return usageErrorf("%v", err)
	}
	audio, err := tv.ParseAudio(seriesFlags.audio)
	if err != nil {
		return usageErrorf("--audio: %v", err)
	}

	ctx, stop := interruptible()
	defer stop()
	stagehand, _, registry, err := openLibrary(ctx)
	if err != nil {
		return err
	}
	defer stagehand.Close()

	// Only a known provider makes the argument a provider:id. Plenty of titles have a colon in
	// them, and "Star Trek: Discovery" is a name, not an id on a provider called Star Trek.
	name, id, err := provider.ParseQualifiedID(args[0])
	if err == nil && slices.Contains(registry.Names(), name) {
		if seriesFlags.provider != "" && seriesFlags.provider != name {
			return usageErrorf("--provider %s contradicts %s", seriesFlags.provider, args[0])
		}
	} else if name, id, err = pickSeries(ctx, cmd, registry, args[0]); err != nil {
		return err
	}

	f, err := stagehand.AddSeries(ctx, library.AddRequest{
		Provider: name,
		ID:       id,
		Subscription: tv.Subscription{
			Resolutions: resolutions, DynamicRange: dynamic, Path: seriesFlags.path, Flat: seriesFlags.flat, Paused: seriesFlags.paused,
			Identifier: identifier, SearchString: seriesFlags.searchString, Audio: audio,
			WarnConflicts: true,
		},
		Catalogue: catalogue,
	})
	if err != nil {
		return managerError(err)
	}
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
	printSeries(cmd, s, stagehand.Settings.Config(ctx).Misc)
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
	fmt.Fprintln(w, "ID\tNAME\tPROVIDER\tSTATUS\tRESOLUTIONS\tDYNAMIC RANGE\tPATH\tFLAGS")
	for _, s := range all {
		fmt.Fprintf(w, "%d\t%s\t%s:%s\t%s\t%s\t%s\t%s\t%s\n", s.ID, s.Name, s.Preferred, s.Providers[s.Preferred],
			s.Status, s.Resolutions, s.DynamicRange, s.Path, seriesFlagsText(s))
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
	if library.WarnsOfConflicts(s) {
		flags = append(flags, "conflicts")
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
	printSeries(cmd, s, stagehand.Settings.Config(ctx).Misc)
	images, err := stagehand.Store.SeriesImageURLs(ctx, s.ID)
	if err != nil {
		return err
	}
	for _, kind := range []store.ImageKind{store.ImagePoster, store.ImageBanner} {
		fmt.Fprintf(stdout(cmd), "%-16s %s\n", kind, orDash(images[kind]))
	}
	if seriesFlags.episodes {
		fmt.Fprintln(stdout(cmd))
		return printEpisodes(cmd, eps, nil, nil)
	}
	return nil
}

func printSeries(cmd *cobra.Command, s *tv.Series, misc config.Misc) {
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
	row("resolutions", s.Resolutions)
	row("dynamic_range", s.DynamicRange)
	row("identifier", s.Identifier)
	if s.Ordering != "" {
		row("ordering", s.Ordering)
	}
	if s.SearchString != "" {
		row("search_string", s.SearchString)
	}
	ref := search.SeriesRef{Name: s.Name, SearchString: s.SearchString}
	row("queried as", strings.Join(ref.QueryTitles(), "; "))
	row("matched as", strings.Join(ref.MatchTitles(), "; "))
	if len(s.AltTitles) > 0 {
		row("also known as", strings.Join(s.AltTitleNames(), "; "))
		row("", "from the providers; matched under the title rule, never queried")
	}
	langs, original := s.AudioLanguages(misc.Audio, misc.Language)
	audio := strings.Join(s.Audio, ",")
	if audio == "" {
		audio = strings.Join(misc.Audio, ",") + " (misc.audio)"
	}
	row("audio", fmt.Sprintf("%s, so %s", audio, orDash(strings.Join(langs, " then "))))
	row("original language", orDash(s.OriginalLanguage))
	if s.OriginalLanguage == "" && original != "" {
		row("", fmt.Sprintf("unknown to providers, taken as %s from misc.language", original))
	}
	row("flat", s.Flat)
	row("paused", s.Paused)
	row("warn_conflicts", s.WarnConflicts)
	conflicts := fmt.Sprintf("%.3f", s.ConflictRatio)
	switch {
	case s.ConflictAcked:
		conflicts += " (acknowledged)"
	case library.WarnsOfConflicts(s):
		conflicts += fmt.Sprintf(" (above %.2f: see episodes list --conflicts)", library.ConflictThreshold)
	}
	row("conflict_ratio", conflicts)
	row("added", s.AddedAt.Local().Format("2006-01-02 15:04"))
	if s.RefreshedAt != nil {
		row("refreshed", s.RefreshedAt.Local().Format("2006-01-02 15:04"))
	}
}

func runSeriesSet(cmd *cobra.Command, args []string) error {
	for _, kv := range args[1:] {
		key, value, ok := strings.Cut(kv, "=")
		if !ok {
			return usageErrorf("%q is not key=value", kv)
		}
		if key = strings.TrimSpace(key); key == "provider" || key == "preferred" {
			if len(args) > 2 {
				return usageErrorf("provider can't be combined with other settings")
			}
			return runSeriesSwitch(cmd, args[0], strings.TrimSpace(value))
		}
		if key == "ordering" {
			if len(args) > 2 {
				return usageErrorf("ordering can't be combined with other settings")
			}
			return runSeriesOrdering(cmd, args[0], strings.TrimSpace(value))
		}
	}
	if seriesFlags.yes {
		return usageErrorf("--yes only applies to provider=")
	}

	ctx := context.Background()
	stagehand, err := openSession(ctx, app.Options{})
	if err != nil {
		return err
	}
	defer stagehand.Close()

	s, err := resolveSeries(ctx, stagehand.Store, args[0])
	if err != nil {
		return err
	}
	changes := map[string]string{}
	for _, kv := range args[1:] {
		key, value, ok := strings.Cut(kv, "=")
		if !ok {
			return usageErrorf("%q is not key=value", kv)
		}
		changes[key] = value
	}
	if s, err = stagehand.UpdateSubscription(ctx, s.ID, changes); err != nil {
		return managerError(err)
	}
	if rootFlags.json {
		return printJSON(s)
	}
	printSeries(cmd, s, stagehand.Settings.Config(ctx).Misc)
	return nil
}

func runSeriesAck(cmd *cobra.Command, args []string) error {
	ctx := context.Background()
	stagehand, err := openSession(ctx, app.Options{})
	if err != nil {
		return err
	}
	defer stagehand.Close()

	s, err := resolveSeries(ctx, stagehand.Store, args[0])
	if err != nil {
		return err
	}
	if s, err = stagehand.AckConflicts(ctx, s.ID, !seriesFlags.undo); err != nil {
		return managerError(err)
	}
	if rootFlags.json {
		return printJSON(s)
	}
	printSeries(cmd, s, stagehand.Settings.Config(ctx).Misc)
	return nil
}

// runSeriesOrdering switches a series to another of its provider's episode orderings, which
// refreshes it, and waits for the refresh.
func runSeriesOrdering(cmd *cobra.Command, arg, ordering string) error {
	ctx, stop := interruptible()
	defer stop()
	stagehand, err := openSession(ctx, app.Options{})
	if err != nil {
		return err
	}
	defer stagehand.Close()
	s, err := resolveSeries(ctx, stagehand.Store, arg)
	if err != nil {
		return err
	}
	f, err := stagehand.SwitchOrdering(ctx, s.ID, ordering)
	if err != nil {
		return managerError(err)
	}
	if err := watch(ctx, cmd, f.Handle); err != nil {
		return err
	}
	if s, err = stagehand.Store.Series(ctx, s.ID); err != nil {
		return err
	}
	if rootFlags.json {
		return printJSON(s)
	}
	printSeries(cmd, s, stagehand.Settings.Config(ctx).Misc)
	return nil
}

// runSeriesSwitch changes a series' preferred provider.
func runSeriesSwitch(cmd *cobra.Command, arg, to string) error {
	if to == "" {
		return usageErrorf("provider can't be empty")
	}
	ctx, stop := interruptible()
	defer stop()
	stagehand, err := openSession(ctx, app.Options{})
	if err != nil {
		return err
	}
	defer stagehand.Close()

	s, err := resolveSeries(ctx, stagehand.Store, arg)
	if err != nil {
		return err
	}
	f, err := stagehand.SwitchPreferred(ctx, library.SwitchRequest{SeriesID: s.ID, Provider: to, Confirmed: seriesFlags.yes})
	if err != nil {
		return managerError(err)
	}
	if err := watch(ctx, cmd, f.Handle); err != nil {
		if errors.Is(err, library.ErrConfirmationNeeded) {
			return exitWith(exitFailure, fmt.Errorf("%w; run again with --yes to switch anyway", err))
		}
		return err
	}
	plan, err := f.Value(ctx)
	if err != nil {
		return err
	}
	if s, err = stagehand.Store.Series(ctx, s.ID); err != nil {
		return err
	}
	if rootFlags.json {
		return printJSON(s)
	}
	renumbered := 0
	for _, u := range plan.Update {
		if u.Renumbered() {
			renumbered++
		}
	}
	printSeries(cmd, s, stagehand.Settings.Config(ctx).Misc)
	fmt.Fprintf(stdout(cmd), "\n%d episodes renumbered, %d added, %d orphaned, %d removed\n",
		renumbered, len(plan.Insert), len(plan.Orphan), len(plan.Delete))
	return nil
}

func runSeriesRm(cmd *cobra.Command, args []string) error {
	ctx := context.Background()
	stagehand, err := openSession(ctx, app.Options{})
	if err != nil {
		return err
	}
	defer stagehand.Close()

	s, err := resolveSeries(ctx, stagehand.Store, args[0])
	if err != nil {
		return err
	}
	if _, err := stagehand.RemoveSeries(ctx, s.ID); err != nil {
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
	stagehand, lib, _, err := openLibrary(ctx)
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
	f, err := stagehand.RefreshSeries(ctx, s.ID)
	if err != nil {
		return managerError(err)
	}
	return watch(ctx, cmd, f.Handle)
}

func runSeriesSync(cmd *cobra.Command, args []string) error {
	ctx, stop := interruptible()
	defer stop()
	stagehand, lib, _, err := openLibrary(ctx)
	if err != nil {
		return err
	}
	defer stagehand.Close()

	f := lib.Sync()
	if err := watch(ctx, cmd, f.Handle); err != nil {
		return err
	}
	res, err := f.Value(context.Background())
	if err != nil {
		return err
	}
	syncErr := res.Err()
	// Promotion runs even after an incomplete sync: whatever did refresh may have brought
	// aired episodes.
	promoted, err := stagehand.Promote(ctx)
	if err != nil {
		return err
	}
	if rootFlags.json {
		if err := printJSON(struct {
			library.SyncResult
			Promoted int `json:"promoted"`
		}{res, promoted}); err != nil {
			return err
		}
		return syncErr
	}
	out := stdout(cmd)
	for _, p := range res.Providers {
		how := fmt.Sprintf("%d changed", p.Changed)
		if p.Full {
			how = fmt.Sprintf("full refresh of %d", p.Changed)
		}
		status := "synced"
		if p.Error != "" {
			status = "incomplete: " + p.Error
		}
		fmt.Fprintf(out, "%-8s %s, %s\n", p.Provider, how, status)
		for _, name := range p.Failed {
			fmt.Fprintf(out, "         failed: %s\n", name)
		}
		for _, name := range p.Skipped {
			fmt.Fprintf(out, "         skipped, can't be refreshed: %s\n", name)
		}
	}
	fmt.Fprintf(out, "%d episodes now wanted\n", promoted)
	return syncErr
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

// yearInName finds a year given in parentheses, as in "The Office (2005)".
var yearInName = regexp.MustCompile(`\((\d{4})\)`)

// pickSeries searches a provider for a series by name and returns the one result that's
// plainly it. Anything else is a choice for the user, so the candidates are listed and it fails.
func pickSeries(ctx context.Context, cmd *cobra.Command, registry *provider.Registry, query string) (string, string, error) {
	name := seriesFlags.provider
	if name == "" {
		names := registry.Names()
		if len(names) == 0 {
			return "", "", errors.New("no providers are enabled")
		}
		name = names[0]
	}
	p, err := registry.ByName(name)
	if err != nil {
		return "", "", usageErrorf("%v", err)
	}

	base := strings.TrimSpace(yearInName.ReplaceAllString(query, ""))
	results, err := p.Search(ctx, base)
	if err != nil {
		return "", "", fmt.Errorf("searching %s: %w", name, err)
	}
	exact, candidates, year := matchSeries(results, query)
	if len(exact) == 1 {
		log.Info("series picked by name", "provider", name, "id", exact[0].ID, "name", exact[0].Names[0], "year", exact[0].Year)
		return name, exact[0].ID, nil
	}
	if len(candidates) == 0 {
		return "", "", exitWith(exitNotFound, fmt.Errorf("%s has no series matching %q", name, query))
	}

	const shown = 10
	w := tabwriter.NewWriter(cmd.ErrOrStderr(), 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "ID\tNAME\tYEAR")
	for _, r := range candidates[:min(len(candidates), shown)] {
		fmt.Fprintf(w, "%s:%s\t%s\t%s\n", name, r.ID, r.Names[0], orDash(r.Year))
	}
	w.Flush()
	what := "none is named exactly that"
	if len(exact) > 1 {
		what = fmt.Sprintf("%d are named exactly that", len(exact))
	}
	hint := "add one by provider:id, or give the year"
	if year != "" {
		hint = "add one by provider:id"
	}
	return "", "", exitWith(exitFailure, fmt.Errorf("%d results for %q, and %s; %s", len(results), query, what, hint))
}

// matchSeries sorts search results for a query. exact holds those with the same name once
// normalized, and the same start year if the query gave one in parentheses. candidates is what
// to offer the user when exact isn't a single result: exact itself if it has any, otherwise
// the results from the year given, otherwise all of them.
func matchSeries(results []provider.SeriesSummary, query string) (exact, candidates []provider.SeriesSummary, year string) {
	if m := yearInName.FindStringSubmatch(query); m != nil {
		year = m[1]
	}
	nn := reconcile.Normalize(yearInName.ReplaceAllString(query, ""))
	for _, r := range results {
		if year != "" && r.Year != year {
			continue
		}
		if slices.ContainsFunc(r.Names, func(n string) bool {
			return reconcile.Normalize(yearInName.ReplaceAllString(n, "")) == nn
		}) {
			exact = append(exact, r)
		}
	}
	if len(exact) > 0 {
		return exact, exact, year
	}
	// "The Office (2005)" is "The Office (US)" on one provider, so the year alone still
	// narrows things usefully.
	if year != "" {
		for _, r := range results {
			if r.Year == year {
				candidates = append(candidates, r)
			}
		}
	}
	if len(candidates) == 0 {
		candidates = results
	}
	return exact, candidates, year
}

func runSeriesImage(cmd *cobra.Command, args []string) error {
	kind := store.ImageKind(args[1])
	if kind != store.ImagePoster && kind != store.ImageBanner {
		return usageErrorf("%q is not an image kind (want poster or banner)", args[1])
	}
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
	img, err := stagehand.Store.SeriesImage(ctx, s.ID, kind)
	if errors.Is(err, store.ErrNotFound) {
		return exitWith(exitNotFound, fmt.Errorf("series %d (%s) has no %s cached", s.ID, s.Name, kind))
	}
	if err != nil {
		return err
	}
	if seriesFlags.output == "" {
		_, err = stdout(cmd).Write(img.Data)
		return err
	}
	if err := os.WriteFile(seriesFlags.output, img.Data, 0o644); err != nil {
		return err
	}
	fmt.Fprintf(cmd.ErrOrStderr(), "wrote %d bytes from %s\n", len(img.Data), img.URL)
	return nil
}

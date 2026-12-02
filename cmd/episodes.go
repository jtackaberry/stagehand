package cmd

import (
	"context"
	"fmt"
	"maps"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"go.urandom.ca/stagehand/internal/app"
	"go.urandom.ca/stagehand/internal/store"
	"go.urandom.ca/stagehand/internal/tv"
)

// episodeCodesHelp is shared by every command that takes episode codes.
const episodeCodesHelp = `<code> selects episodes, and several can be given, as separate arguments or
separated by commas:

  s01e05, S1E5, 1x05       one episode
  s02                      a whole season
  2026-09-05               episodes that aired that day (2026.09.05 also works)
  s01e05-s01e08            an inclusive range, which may cross seasons
  s01e05-08                a range within one season
  2026-09-01..2026-09-30   an inclusive range of air dates
  #1234                    one episode by id, the only way to select an orphan

Every code must match at least one episode, or nothing is changed.`

var (
	episodesCmd = &cobra.Command{
		Use:   "episodes",
		Short: "List episodes and change their status",
	}

	episodesListCmd = &cobra.Command{
		Use:   "list [<series>]",
		Short: "List episodes, of one series or all of them",
		Args:  cobra.MaximumNArgs(1),
		RunE:  runEpisodesList,
	}

	episodesShowCmd = &cobra.Command{
		Use:   "show <series> <code>...",
		Short: "Show episodes in detail",
		Long:  episodeCodesHelp,
		Args:  cobra.MinimumNArgs(2),
		RunE:  runEpisodesShow,
	}

	episodesStatusCmd = &cobra.Command{
		Use:   "status <series> <code>... <status>",
		Short: "Set episode status: none, need, have, forced or ignore",
		Long: "need marks episodes wanted, so they're searched for once they've aired. forced " +
			"wants them regardless of air date, age or season. ignore stops them ever being " +
			"wanted. none returns them to undecided, to be promoted when they air.\n\n" + episodeCodesHelp,
		Args: cobra.MinimumNArgs(3),
		RunE: runEpisodesStatus,
	}

	episodesForceCmd = &cobra.Command{
		Use:   "force <series> <code>...",
		Short: "Want episodes regardless of air date, age or season",
		Long:  "Shorthand for status ... forced.\n\n" + episodeCodesHelp,
		Args:  cobra.MinimumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			return setEpisodeStatus(cmd, args[0], args[1:], tv.StatusNeedForced)
		},
	}

	episodesFlags struct {
		season                      int
		statuses                    []string
		needed, conflicts, orphaned bool
	}
)

func init() {
	f := episodesListCmd.Flags()
	f.IntVar(&episodesFlags.season, "season", -1, `only this season`)
	f.StringSliceVar(&episodesFlags.statuses, "status", nil, `only these statuses: none, need, have, forced, ignore`)
	f.BoolVar(&episodesFlags.needed, "needed", false, `only episodes wanted for download`)
	f.BoolVar(&episodesFlags.conflicts, "conflicts", false, `only episodes the providers disagree about`)
	f.BoolVar(&episodesFlags.orphaned, "orphaned", false, `only episodes no provider lists any more`)

	episodesCmd.AddCommand(episodesListCmd, episodesShowCmd, episodesStatusCmd, episodesForceCmd)
	rootCmd.AddCommand(episodesCmd)
}

func runEpisodesList(cmd *cobra.Command, args []string) error {
	ctx := context.Background()
	stagehand, err := openStore(ctx)
	if err != nil {
		return err
	}
	defer stagehand.Close()

	var filter store.EpisodeFilter
	var names map[int64]string
	if len(args) == 1 {
		s, err := resolveSeries(ctx, stagehand.Store, args[0])
		if err != nil {
			return err
		}
		filter.SeriesID = &s.ID
	} else {
		// Listing across series needs a column saying which one each episode is from.
		all, err := stagehand.Store.ListSeries(ctx)
		if err != nil {
			return err
		}
		names = map[int64]string{}
		for _, s := range all {
			names[s.ID] = s.Name
		}
	}
	if cmd.Flags().Changed("season") {
		filter.Season = &episodesFlags.season
	}
	for _, name := range episodesFlags.statuses {
		st, err := tv.ParseStatus(name)
		if err != nil {
			return usageErrorf("%v", err)
		}
		filter.Statuses = append(filter.Statuses, st)
	}
	filter.Wanted, filter.Conflicted = episodesFlags.needed, episodesFlags.conflicts
	if episodesFlags.orphaned {
		filter.Orphaned = &episodesFlags.orphaned
	}

	eps, err := stagehand.Store.ListEpisodes(ctx, filter)
	if err != nil {
		return err
	}
	if episodesFlags.conflicts {
		return printConflicts(ctx, cmd, stagehand.Store, eps, names)
	}
	if rootFlags.json {
		return printJSON(nonNil(eps))
	}
	return printEpisodes(cmd, eps, names)
}

// printConflicts lists conflicted episodes, each followed by what every provider claimed.
func printConflicts(ctx context.Context, cmd *cobra.Command, st store.Store, eps []*tv.Episode, names map[int64]string) error {
	claims := map[int64][]tv.ProviderEpisode{}
	seen := map[int64]bool{}
	for _, e := range eps {
		if seen[e.SeriesID] {
			continue
		}
		seen[e.SeriesID] = true
		c, err := st.EpisodeClaims(ctx, e.SeriesID)
		if err != nil {
			return err
		}
		maps.Copy(claims, c)
	}

	if rootFlags.json {
		type withClaims struct {
			*tv.Episode
			Claims []tv.ProviderEpisode `json:"claims"`
		}
		out := make([]withClaims, 0, len(eps))
		for _, e := range eps {
			out = append(out, withClaims{e, nonNil(claims[e.ID])})
		}
		return printJSON(out)
	}

	w := tabwriter.NewWriter(stdout(cmd), 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "ID\tCODE\tAIRDATE\tSTATUS\tNAME")
	for _, e := range eps {
		name := e.Name
		if names != nil {
			name = names[e.SeriesID] + ": " + name
		}
		fmt.Fprintf(w, "%d\t%s\t%s\t%s\t%s\n", e.ID, e.Code(), orDash(e.Airdate), e.Status, name)
		if len(claims[e.ID]) == 0 {
			// Flagged by a refresh before claims were recorded. The next refresh with every
			// provider fills them in.
			fmt.Fprintln(w, "\t  (claims not recorded)\t\t\t")
		}
		for _, c := range claims[e.ID] {
			fmt.Fprintf(w, "\t  %s\t%s\t%s:%s\t%s\n", tv.FormatCode(c.Season, c.Episode), orDash(c.Airdate),
				c.Provider, c.ProviderID, c.Name)
		}
	}
	return w.Flush()
}

// printEpisodes writes an episode table. With names, it adds a column for the series.
func printEpisodes(cmd *cobra.Command, eps []*tv.Episode, names map[int64]string) error {
	w := tabwriter.NewWriter(stdout(cmd), 0, 0, 2, ' ', 0)
	if names != nil {
		fmt.Fprint(w, "SERIES\t")
	}
	fmt.Fprintln(w, "ID\tCODE\tAIRDATE\tSTATUS\tNAME\tFLAGS")
	for _, e := range eps {
		if names != nil {
			fmt.Fprintf(w, "%s\t", names[e.SeriesID])
		}
		fmt.Fprintf(w, "%d\t%s\t%s\t%s\t%s\t%s\n", e.ID, e.Code(), orDash(e.Airdate), e.Status, e.Name, episodeFlagsText(e))
	}
	return w.Flush()
}

func episodeFlagsText(e *tv.Episode) string {
	var flags []string
	if e.Orphaned {
		flags = append(flags, "orphaned")
	}
	if e.Conflicted {
		flags = append(flags, "conflicted")
	}
	if e.Filename != "" {
		flags = append(flags, "file")
	}
	return strings.Join(flags, ",")
}

// selectEpisodes resolves a series argument and episode codes to episodes.
func selectEpisodes(ctx context.Context, st store.Store, seriesArg string, codes []string) (*tv.Series, []*tv.Episode, error) {
	s, err := resolveSeries(ctx, st, seriesArg)
	if err != nil {
		return nil, nil, err
	}
	spec, err := tv.ParseEpisodeSpec(codes...)
	if err != nil {
		return nil, nil, usageErrorf("%v", err)
	}
	all, err := st.ListEpisodes(ctx, store.EpisodeFilter{SeriesID: &s.ID})
	if err != nil {
		return nil, nil, err
	}
	selected, err := spec.Resolve(all)
	if err != nil {
		return nil, nil, exitWith(exitNotFound, fmt.Errorf("%s: %w", s.Name, err))
	}
	return s, selected, nil
}

func runEpisodesShow(cmd *cobra.Command, args []string) error {
	ctx := context.Background()
	stagehand, err := openStore(ctx)
	if err != nil {
		return err
	}
	defer stagehand.Close()

	s, eps, err := selectEpisodes(ctx, stagehand.Store, args[0], args[1:])
	if err != nil {
		return err
	}
	if rootFlags.json {
		return printJSON(eps)
	}
	out := stdout(cmd)
	for i, e := range eps {
		if i > 0 {
			fmt.Fprintln(out)
		}
		row := func(k string, v any) { fmt.Fprintf(out, "%-12s %v\n", k, v) }
		row("id", e.ID)
		row("series", fmt.Sprintf("%s (%d)", s.Name, s.ID))
		row("code", e.Code())
		if e.AbsoluteNumber != 0 {
			row("absolute", e.AbsoluteNumber)
		}
		row("name", orDash(e.Name))
		row("airdate", orDash(e.Airdate))
		if at, ok := e.AirTime(s.Schedule(), time.Local); ok {
			row("airs", at.Local().Format("2006-01-02 15:04 MST"))
		}
		row("status", e.Status)
		if e.Filename != "" {
			row("file", e.Filename)
		}
		if flags := episodeFlagsText(e); flags != "" {
			row("flags", flags)
		}
		if e.Overview != "" {
			row("overview", e.Overview)
		}
	}
	return nil
}

func runEpisodesStatus(cmd *cobra.Command, args []string) error {
	last := args[len(args)-1]
	status, err := tv.ParseStatus(last)
	if err != nil {
		return usageErrorf("%v", err)
	}
	return setEpisodeStatus(cmd, args[0], args[1:len(args)-1], status)
}

func setEpisodeStatus(cmd *cobra.Command, seriesArg string, codes []string, status tv.Status) error {
	ctx := context.Background()
	stagehand, err := openSession(ctx, app.Options{})
	if err != nil {
		return err
	}
	defer stagehand.Close()

	_, eps, err := selectEpisodes(ctx, stagehand.Store, seriesArg, codes)
	if err != nil {
		return err
	}
	ids := make([]int64, len(eps))
	for i, e := range eps {
		ids[i] = e.ID
	}
	if err := stagehand.SetEpisodeStatus(ctx, ids, status); err != nil {
		return err
	}
	for _, e := range eps {
		e.Status = status
	}
	if rootFlags.json {
		return printJSON(eps)
	}
	return printEpisodes(cmd, eps, nil)
}

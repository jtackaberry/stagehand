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
	"go.urandom.ca/stagehand/internal/manager"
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

	episodesDeleteCmd = &cobra.Command{
		Use:   "delete <series> <code>...",
		Short: "Delete episodes' downloaded files and stop wanting them",
		Long: "Deletes each episode's downloaded file and sets the episode to ignore. A file holding " +
			"several episodes is deleted for all of them, and all of them are ignored. A file already " +
			"gone only has its record cleared. A file recorded outside misc.tvdir, or leading out of " +
			"it through a symlink, is refused, and then nothing is deleted. Episodes without a file " +
			"are skipped. Media libraries are asked to rescan the series' directories afterwards.\n\n" + episodeCodesHelp,
		Args: cobra.MinimumNArgs(2),
		RunE: runEpisodesDelete,
	}

	episodesDeleteFlags struct {
		dryRun bool
	}

	episodesFlags struct {
		season                               int
		statuses                             []string
		needed, conflicts, orphaned, unfound bool
	}
)

func init() {
	f := episodesListCmd.Flags()
	f.IntVar(&episodesFlags.season, "season", -1, `only this season`)
	f.StringSliceVar(&episodesFlags.statuses, "status", nil, `only these statuses: none, need, have, forced, ignore`)
	f.BoolVar(&episodesFlags.needed, "needed", false, `only episodes wanted for download`)
	f.BoolVar(&episodesFlags.conflicts, "conflicts", false, `only episodes the providers disagree about`)
	f.BoolVar(&episodesFlags.orphaned, "orphaned", false, `only episodes no provider lists any more`)
	f.BoolVar(&episodesFlags.unfound, "unfound", false,
		`only wanted, aired episodes with nothing to download (not searched yet, not found yet, or no usable version), oldest first`)
	episodesListCmd.MarkFlagsMutuallyExclusive("unfound", "conflicts")

	episodesDeleteCmd.Flags().BoolVar(&episodesDeleteFlags.dryRun, "dry-run", false, `list what would be deleted, deleting nothing`)

	episodesCmd.AddCommand(episodesListCmd, episodesShowCmd, episodesStatusCmd, episodesForceCmd, episodesDeleteCmd)
	rootCmd.AddCommand(episodesCmd)
}

func runEpisodesList(cmd *cobra.Command, args []string) error {
	ctx := context.Background()
	stagehand, err := openSession(ctx, app.Options{})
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
	}
	if len(args) == 0 || episodesFlags.unfound {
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
	if episodesFlags.unfound {
		facts, err := stagehand.UnfoundFacts(ctx)
		if err != nil {
			return err
		}
		if filter.SeriesID != nil {
			kept := facts.Episodes[:0]
			for _, f := range facts.Episodes {
				if f.Episode.SeriesID == *filter.SeriesID {
					kept = append(kept, f)
				}
			}
			facts.Episodes = kept
		}
		return printEpisodeStates(cmd, facts, names)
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
	facts, err := stagehand.EpisodeFacts(ctx, eps)
	if err != nil {
		return err
	}
	return printEpisodeStates(cmd, facts, names)
}

// episodeWithState is an episode in --json output, with its display state.
type episodeWithState struct {
	*tv.Episode
	State manager.EpisodeState `json:"state"`
}

// printEpisodeStates writes episodes with their display states, as a table or as JSON. With
// names, the table has a column for the series.
func printEpisodeStates(cmd *cobra.Command, facts *manager.Facts, names map[int64]string) error {
	states := facts.States()
	if rootFlags.json {
		out := make([]episodeWithState, len(states))
		for i, f := range facts.Episodes {
			out[i] = episodeWithState{f.Episode, states[i]}
		}
		return printJSON(out)
	}
	eps := make([]*tv.Episode, len(facts.Episodes))
	for i, f := range facts.Episodes {
		eps[i] = f.Episode
	}
	texts := make([]string, len(states))
	for i, st := range states {
		texts[i] = stateText(st, facts.Now)
	}
	return printEpisodes(cmd, eps, names, texts)
}

// stateText is a display state with the details worth seeing at a glance.
func stateText(st manager.EpisodeState, now time.Time) string {
	s := string(st.State)
	switch st.State {
	case manager.StateQueued, manager.StateDownloading, manager.StateElsewhere:
		if st.QueuePosition > 0 {
			s += fmt.Sprintf(" #%d", st.QueuePosition)
		}
		if p := st.Queue; p != nil && p.Progress != nil && p.Progress.Total > 0 {
			s += fmt.Sprintf(" %d%%", p.Progress.Position*100/p.Progress.Total)
		}
	case manager.StateReplacing:
		s += fmt.Sprintf(" (%s #%d)", st.Queue.State, st.QueuePosition)
	case manager.StateFailed:
		s += fmt.Sprintf(" #%d: %s", st.QueuePosition, st.Queue.Reason)
	case manager.StateNoUsable:
		s += " (" + candidateCounts(st.Candidates) + ")"
	}
	if st.State.Unfound() || st.State == manager.StateFailed {
		if !st.LastSearched.IsZero() {
			s += ", searched " + ago(now, st.LastSearched)
		}
		if !st.NextCheck.IsZero() {
			s += ", next check " + st.NextCheck.Local().Format("Jan 2 15:04")
		}
	}
	if st.Paused {
		s += " [paused]"
	}
	return s
}

// candidateCounts says why an episode's candidates can't be taken, as "2 rejected, 1 gone".
func candidateCounts(c store.CandidateSummary) string {
	var parts []string
	for _, n := range []struct {
		n    int
		what string
	}{
		{c.Active, "active"}, {c.Retrieved, "retrieved"}, {c.Excluded, "excluded"}, {c.Rejected, "rejected"},
		{c.Exhausted, "out of attempts"}, {c.Disqualified, "disqualified"}, {c.Unavailable, "unavailable"},
		{c.Possible, "possible"}, {c.Refused, "refused"},
	} {
		if n.n > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", n.n, n.what))
		}
	}
	if len(parts) == 0 {
		return fmt.Sprintf("%d", c.Total)
	}
	return strings.Join(parts, ", ")
}

// ago says roughly how long before now t was.
func ago(now, t time.Time) string {
	d := now.Sub(t)
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	}
	return fmt.Sprintf("%dd ago", int(d.Hours()/24))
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

// printEpisodes writes an episode table. With names, it adds a column for the series, and
// with states, one for each episode's display state.
func printEpisodes(cmd *cobra.Command, eps []*tv.Episode, names map[int64]string, states []string) error {
	w := tabwriter.NewWriter(stdout(cmd), 0, 0, 2, ' ', 0)
	if names != nil {
		fmt.Fprint(w, "SERIES\t")
	}
	fmt.Fprint(w, "ID\tCODE\tAIRDATE\tSTATUS\t")
	if states != nil {
		fmt.Fprint(w, "STATE\t")
	}
	fmt.Fprintln(w, "NAME\tFLAGS")
	for i, e := range eps {
		if names != nil {
			fmt.Fprintf(w, "%s\t", names[e.SeriesID])
		}
		fmt.Fprintf(w, "%d\t%s\t%s\t%s\t", e.ID, e.Code(), orDash(e.Airdate), e.Status)
		if states != nil {
			fmt.Fprintf(w, "%s\t", states[i])
		}
		fmt.Fprintf(w, "%s\t%s\n", e.Name, episodeFlagsText(e))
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
	stagehand, err := openSession(ctx, app.Options{})
	if err != nil {
		return err
	}
	defer stagehand.Close()

	s, eps, err := selectEpisodes(ctx, stagehand.Store, args[0], args[1:])
	if err != nil {
		return err
	}
	facts, err := stagehand.EpisodeFacts(ctx, eps)
	if err != nil {
		return err
	}
	states := facts.States()
	if rootFlags.json {
		out := make([]episodeWithState, len(eps))
		for i, e := range eps {
			out[i] = episodeWithState{e, states[i]}
		}
		return printJSON(out)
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
		row("state", stateText(states[i], facts.Now))
		if q := states[i].Queue; q != nil {
			row("version", q.Filename)
		}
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
	return printEpisodes(cmd, eps, nil, nil)
}

func runEpisodesDelete(cmd *cobra.Command, args []string) error {
	ctx := context.Background()
	stagehand, err := openSession(ctx, app.Options{})
	if err != nil {
		return err
	}
	defer stagehand.Close()

	_, eps, err := selectEpisodes(ctx, stagehand.Store, args[0], args[1:])
	if err != nil {
		return err
	}
	ids := make([]int64, len(eps))
	for i, e := range eps {
		ids[i] = e.ID
	}
	var files []manager.FileDeletion
	if episodesDeleteFlags.dryRun {
		files, err = stagehand.PlanDeleteFiles(ctx, ids)
	} else {
		files, err = stagehand.DeleteFiles(ctx, ids)
	}
	if len(files) > 0 {
		if rootFlags.json {
			if perr := printJSON(files); perr != nil {
				return perr
			}
		} else {
			printFileDeletions(cmd, files, episodesDeleteFlags.dryRun)
		}
	}
	return managerError(err)
}

// printFileDeletions lists each file with the episodes it holds.
func printFileDeletions(cmd *cobra.Command, files []manager.FileDeletion, dryRun bool) {
	out := stdout(cmd)
	verb := "deleted"
	if dryRun {
		verb = "would delete"
	}
	for _, f := range files {
		v := verb
		if f.Missing {
			v += " (already gone)"
		}
		fmt.Fprintf(out, "%s %s\n", v, f.Path)
		for _, e := range f.Episodes {
			fmt.Fprintf(out, "  %s %s  %s -> ignore\n", f.Series, e.Code(), orDash(e.Name))
		}
	}
}

package cmd

import (
	"context"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"go.urandom.ca/stagehand/internal/app"
	"go.urandom.ca/stagehand/internal/manager"
	"go.urandom.ca/stagehand/internal/search"
	"go.urandom.ca/stagehand/internal/store"
	"go.urandom.ca/stagehand/internal/tv"
)

var (
	searchCmd = &cobra.Command{
		Use:   "search <series> [<code>...]",
		Short: "Search for a series' wanted episodes, or the given ones, and rank what's found",
		Long: "Runs the real search pipeline and prints ranked candidates per episode. Without " +
			"--save it changes nothing.\n\n" + episodeCodesHelp,
		Args: cobra.MinimumNArgs(1),
		RunE: runSearch,
	}

	searchFlags struct {
		explain, all, save bool
		limit              int
	}
)

func init() {
	f := searchCmd.Flags()
	f.BoolVar(&searchFlags.explain, "explain", false, `show each candidate's score breakdown`)
	f.BoolVar(&searchFlags.all, "all", false, `include disqualified candidates`)
	f.IntVar(&searchFlags.limit, "limit", 10, `candidates to show per episode, 0 for all`)
	f.BoolVar(&searchFlags.save, "save", false, `record the candidates found, for candidates list and selection`)
	rootCmd.AddCommand(searchCmd)
}

func runSearch(cmd *cobra.Command, args []string) error {
	ctx, cancel := interruptible()
	defer cancel()
	stagehand, err := openSession(ctx, app.Options{})
	if err != nil {
		return err
	}
	defer stagehand.Close()

	s, err := resolveSeries(ctx, stagehand.Store, args[0])
	if err != nil {
		return err
	}
	all, err := stagehand.Store.ListEpisodes(ctx, store.EpisodeFilter{SeriesID: &s.ID})
	if err != nil {
		return err
	}
	var wanted []*tv.Episode
	if len(args) > 1 {
		if _, wanted, err = selectEpisodes(ctx, stagehand.Store, args[0], args[1:]); err != nil {
			return err
		}
	} else {
		for _, e := range all {
			if e.Status.Wanted() {
				wanted = append(wanted, e)
			}
		}
		if len(wanted) == 0 {
			fmt.Fprintf(stdout(cmd), "%s has no wanted episodes. Name some to search for anyway.\n", s.Name)
			return nil
		}
	}

	ids := make([]int64, len(wanted))
	for i, e := range wanted {
		ids[i] = e.ID
	}
	f, err := stagehand.Search(ctx, manager.SearchRequest{SeriesID: s.ID, EpisodeIDs: ids, Save: searchFlags.save})
	if err != nil {
		return managerError(err)
	}
	if err := watch(ctx, cmd, f.Handle); err != nil {
		return managerError(err)
	}
	// The operation has finished, so this can't block, and using ctx would let a Ctrl-C
	// arriving now report a completed (and saved) search as cancelled.
	found, err := f.Value(context.Background())
	if err != nil {
		return err
	}
	res, stats := found.Result, found.Saved
	for name, ferr := range res.Failed {
		fmt.Fprintf(cmd.ErrOrStderr(), "searcher %s failed: %v\n", name, ferr)
	}

	if rootFlags.json {
		if stats == nil {
			return printJSON(searchReport(wanted, res))
		}
		return printJSON(struct {
			Episodes []episodeReport       `json:"episodes"`
			Saved    *store.CandidateStats `json:"saved,omitempty"`
		}{searchReport(wanted, res), stats})
	}
	printSearch(stdout(cmd), wanted, res)
	if stats != nil {
		fmt.Fprintf(stdout(cmd), "\nsaved: %d new, %d updated, %d gone unavailable, %d deleted\n",
			stats.Inserted, stats.Updated, stats.Unavailable, stats.Deleted)
	}
	return nil
}

type episodeReport struct {
	EpisodeID  int64           `json:"episode_id"`
	Code       string          `json:"code"`
	Name       string          `json:"name,omitempty"`
	Candidates []search.Scored `json:"candidates"`
}

// searchReport lists each searched episode's candidates in the order they were asked for,
// honouring --all and --limit.
func searchReport(eps []*tv.Episode, res search.Result) []episodeReport {
	var out []episodeReport
	for _, e := range eps {
		r := episodeReport{EpisodeID: e.ID, Code: e.Code(), Name: e.Name, Candidates: []search.Scored{}}
		for _, c := range res.Ranked[e.ID] {
			if c.Disqualified && !searchFlags.all {
				continue
			}
			if searchFlags.limit > 0 && len(r.Candidates) == searchFlags.limit {
				break
			}
			r.Candidates = append(r.Candidates, c)
		}
		out = append(out, r)
	}
	return out
}

func printSearch(out io.Writer, eps []*tv.Episode, res search.Result) {
	for i, r := range searchReport(eps, res) {
		if i > 0 {
			fmt.Fprintln(out)
		}
		total := len(res.Ranked[r.EpisodeID])
		fmt.Fprintf(out, "%s  %s  (#%d)  %d of %d shown\n", r.Code, orDash(r.Name), r.EpisodeID, len(r.Candidates), total)
		if total == 0 {
			fmt.Fprintln(out, "  nothing found")
		}
		for n, c := range r.Candidates {
			posted := "-"
			if !c.PostedAt.IsZero() {
				posted = c.PostedAt.Format(time.DateOnly)
			}
			var flags []string
			if c.Possible {
				flags = append(flags, "possible")
			}
			if c.Refused != "" {
				flags = append(flags, "refused")
			}
			if c.Disqualified {
				flags = append(flags, "disqualified")
			}
			mark := ""
			if len(flags) > 0 {
				mark = "  [" + strings.Join(flags, ",") + "]"
			}
			fmt.Fprintf(out, "%3d. %s%s\n     %s  posted %s  %s\n", n+1, c.Filename, mark,
				humanSize(c.Size), posted, c.Searcher)
			if searchFlags.explain {
				fmt.Fprintf(out, "     %s\n", strings.ReplaceAll(c.Detail.Explain(), "\n", "\n     "))
			}
		}
	}
}

func humanSize(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.2f GiB", float64(n)/(1<<30))
	default:
		return fmt.Sprintf("%.0f MiB", float64(n)/(1<<20))
	}
}

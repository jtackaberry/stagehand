package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"go.urandom.ca/stagehand/internal/app"
	"go.urandom.ca/stagehand/internal/search"
	"go.urandom.ca/stagehand/internal/store"
	"go.urandom.ca/stagehand/internal/tv"
)

var (
	candidatesCmd = &cobra.Command{
		Use:   "candidates",
		Short: "List an episode's saved candidates and steer which is chosen",
		Long: "Candidates are what search --save recorded. Each is numbered by its place in " +
			"selection order, and pin and exclude take that number.",
	}

	candidatesListCmd = &cobra.Command{
		Use:   "list <series> <code>...",
		Short: "List saved candidates in selection order",
		Long:  "* marks the one selection would take next.\n\n" + episodeCodesHelp,
		Args:  cobra.MinimumNArgs(2),
		RunE:  runCandidatesList,
	}

	candidatesPinCmd = &cobra.Command{
		Use:   "pin <series> <code> <n>",
		Short: "Choose this candidate for the episode, whatever its score",
		Long: "Gives the candidate a fresh start whatever became of it before, and queues the " +
			"episode even if it isn't wanted: for an episode already had, that replaces its " +
			"file once the new one has verified. A download of another candidate stops and " +
			"discards its partial, and the chosen one takes its place in the queue.",
		Args: cobra.ExactArgs(3),
		RunE: runCandidatesPin,
	}

	candidatesUnpinCmd = &cobra.Command{
		Use:   "unpin <series> <code>",
		Short: "Return an episode to choosing by score",
		Long: "For an episode that isn't wanted, that takes it out of the queue, stopping a " +
			"replacement in progress.",
		Args: cobra.ExactArgs(2),
		RunE: runCandidatesUnpin,
	}

	candidatesSkipCmd = &cobra.Command{
		Use:   "skip <series> <code>",
		Short: "Exclude the candidate being downloaded, or next to be, and take the next best",
		Args:  cobra.ExactArgs(2),
		RunE:  runCandidatesSkip,
	}

	candidatesExcludeCmd = &cobra.Command{
		Use:   "exclude <series> <code> <n>",
		Short: "Never take this candidate, so selection moves to the next best",
		Args:  cobra.ExactArgs(3),
		RunE:  runCandidatesExclude,
	}

	candidatesFlags struct {
		all, explain bool
		reason       string
	}
)

func init() {
	f := candidatesListCmd.Flags()
	f.BoolVar(&candidatesFlags.all, "all", false, `include unavailable and disqualified candidates`)
	f.BoolVar(&candidatesFlags.explain, "explain", false, `show each candidate's score breakdown`)
	candidatesExcludeCmd.Flags().StringVar(&candidatesFlags.reason, "reason", "excluded by user", `why, for the record`)
	candidatesCmd.AddCommand(candidatesListCmd, candidatesPinCmd, candidatesUnpinCmd, candidatesExcludeCmd, candidatesSkipCmd)
	rootCmd.AddCommand(candidatesCmd)
}

func runCandidatesList(cmd *cobra.Command, args []string) error {
	ctx := context.Background()
	stagehand, err := openStore(ctx)
	if err != nil {
		return err
	}
	defer stagehand.Close()
	maxAttempts := stagehand.Settings.Config(ctx).Retrievers.MaxAttempts

	_, eps, err := selectEpisodes(ctx, stagehand.Store, args[0], args[1:])
	if err != nil {
		return err
	}
	type listing struct {
		EpisodeID  int64           `json:"episode_id"`
		Code       string          `json:"code"`
		Next       int64           `json:"next_candidate_id,omitempty"`
		Candidates []*tv.Candidate `json:"candidates"`
	}
	var all []listing
	for _, e := range eps {
		cands, err := stagehand.Store.ListCandidates(ctx, e.ID)
		if err != nil {
			return err
		}
		l := listing{EpisodeID: e.ID, Code: e.Code(), Candidates: nonNil(cands)}
		// While one is being retrieved a claim takes nothing, so nothing is next.
		if !slices.ContainsFunc(cands, func(c *tv.Candidate) bool { return c.Disposition == tv.DispositionActive }) {
			for _, c := range cands {
				if c.Selectable(maxAttempts) {
					l.Next = c.ID
					break
				}
			}
		}
		all = append(all, l)
	}
	if rootFlags.json {
		return printJSON(all)
	}

	out := stdout(cmd)
	for i, l := range all {
		if i > 0 {
			fmt.Fprintln(out)
		}
		fmt.Fprintf(out, "%s  (#%d)  %d saved\n", l.Code, l.EpisodeID, len(l.Candidates))
		hidden := 0
		for n, c := range l.Candidates {
			if !candidatesFlags.all && (!c.Available || c.Disqualified) {
				hidden++
				continue
			}
			printCandidate(out, n+1, c, c.ID == l.Next)
		}
		if hidden > 0 {
			fmt.Fprintf(out, "     (%d unavailable or disqualified, shown with --all)\n", hidden)
		}
		if l.Next == 0 && !slices.ContainsFunc(l.Candidates, func(c *tv.Candidate) bool { return c.Disposition == tv.DispositionActive }) {
			fmt.Fprintln(out, "     nothing selectable")
		}
	}
	return nil
}

func printCandidate(out io.Writer, n int, c *tv.Candidate, next bool) {
	mark := " "
	if next {
		mark = "*"
	}
	var flags []string
	if c.Pinned {
		flags = append(flags, "pinned")
	}
	if c.Possible {
		flags = append(flags, "possible")
	}
	if c.Refused != "" {
		flags = append(flags, "refused")
	}
	if !c.Available {
		flags = append(flags, "unavailable")
	}
	if c.Disqualified {
		flags = append(flags, "disqualified")
	}
	if c.Attempts > 0 {
		flags = append(flags, fmt.Sprintf("attempts=%d", c.Attempts))
	}
	posted := "-"
	if !c.PostedAt.IsZero() {
		posted = c.PostedAt.Format(time.DateOnly)
	}
	fmt.Fprintf(out, "%s%3d. %s\n      %s  %s  posted %s  %s", mark, n, c.Filename, c.Disposition, humanSize(c.Size), posted, c.Searcher)
	if len(flags) > 0 {
		fmt.Fprintf(out, "  [%s]", strings.Join(flags, ","))
	}
	fmt.Fprintln(out)
	if c.Reason != "" {
		fmt.Fprintf(out, "      reason: %s\n", c.Reason)
	}
	if candidatesFlags.explain && len(c.ScoreDetail) > 0 {
		var s search.Score
		if err := json.Unmarshal(c.ScoreDetail, &s); err == nil {
			fmt.Fprintf(out, "      %s\n", strings.ReplaceAll(s.Explain(), "\n", "\n      "))
		}
	}
}

// pickCandidate resolves a series, one episode code and a candidate number from list.
func pickCandidate(ctx context.Context, st store.Store, seriesArg, code, n string) (*tv.Episode, *tv.Candidate, error) {
	ep, err := oneEpisode(ctx, st, seriesArg, code)
	if err != nil {
		return nil, nil, err
	}
	i, err := strconv.Atoi(n)
	if err != nil || i < 1 {
		return nil, nil, usageErrorf("%q is not a candidate number from candidates list", n)
	}
	c, err := candidateAt(ctx, st, ep, i)
	return ep, c, err
}

// candidateAt is an episode's candidate numbered i, counting from 1 as list does.
func candidateAt(ctx context.Context, st store.Store, ep *tv.Episode, i int) (*tv.Candidate, error) {
	cands, err := st.ListCandidates(ctx, ep.ID)
	if err != nil {
		return nil, err
	}
	if i > len(cands) {
		return nil, exitWith(exitNotFound, fmt.Errorf("%s has %d candidates, not %d", ep.Code(), len(cands), i))
	}
	return cands[i-1], nil
}

func oneEpisode(ctx context.Context, st store.Store, seriesArg, code string) (*tv.Episode, error) {
	_, eps, err := selectEpisodes(ctx, st, seriesArg, []string{code})
	if err != nil {
		return nil, err
	}
	if len(eps) != 1 {
		return nil, usageErrorf("%s selects %d episodes, want one", code, len(eps))
	}
	return eps[0], nil
}

func runCandidatesPin(cmd *cobra.Command, args []string) error {
	ctx := context.Background()
	stagehand, err := openSession(ctx, app.Options{})
	if err != nil {
		return err
	}
	defer stagehand.Close()
	ep, c, err := pickCandidate(ctx, stagehand.Store, args[0], args[1], args[2])
	if err != nil {
		return err
	}
	if c, err = stagehand.ChooseCandidate(ctx, c.ID); err != nil {
		return managerError(err)
	}
	fmt.Fprintf(stdout(cmd), "%s: chose %s\n", ep.Code(), c.Filename)
	if c.Possible {
		fmt.Fprintf(stdout(cmd), "  a possible match, downloaded because you chose it; unpinning it stops that\n")
	}
	if c.Refused != "" {
		fmt.Fprintf(stdout(cmd), "  refused (%s), downloaded because you chose it; unpinning it stops that\n", c.Refused)
	}
	return nil
}

func runCandidatesUnpin(cmd *cobra.Command, args []string) error {
	ctx := context.Background()
	stagehand, err := openSession(ctx, app.Options{})
	if err != nil {
		return err
	}
	defer stagehand.Close()
	ep, err := oneEpisode(ctx, stagehand.Store, args[0], args[1])
	if err != nil {
		return err
	}
	if err := stagehand.Unchoose(ctx, ep.ID); err != nil {
		return err
	}
	fmt.Fprintf(stdout(cmd), "%s: choosing by score\n", ep.Code())
	return nil
}

func runCandidatesSkip(cmd *cobra.Command, args []string) error {
	ctx := context.Background()
	stagehand, err := openSession(ctx, app.Options{})
	if err != nil {
		return err
	}
	defer stagehand.Close()
	ep, err := oneEpisode(ctx, stagehand.Store, args[0], args[1])
	if err != nil {
		return err
	}
	c, err := stagehand.SkipCandidate(ctx, ep.ID)
	if err != nil {
		return managerError(err)
	}
	fmt.Fprintf(stdout(cmd), "%s: now taking %s\n", ep.Code(), c.Filename)
	return nil
}

func runCandidatesExclude(cmd *cobra.Command, args []string) error {
	ctx := context.Background()
	stagehand, err := openSession(ctx, app.Options{})
	if err != nil {
		return err
	}
	defer stagehand.Close()
	ep, c, err := pickCandidate(ctx, stagehand.Store, args[0], args[1], args[2])
	if err != nil {
		return err
	}
	err = stagehand.ExcludeCandidate(ctx, c.ID, candidatesFlags.reason)
	if errors.Is(err, store.ErrCandidateActive) {
		return fmt.Errorf("%s: %s is being retrieved, so it can't be excluded until that finishes (candidates skip stops it)", ep.Code(), c.Filename)
	}
	if err != nil {
		return managerError(err)
	}
	fmt.Fprintf(stdout(cmd), "%s: excluded %s\n", ep.Code(), c.Filename)
	return nil
}

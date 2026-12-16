package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"sync"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"go.urandom.ca/stagehand/internal/app"
	"go.urandom.ca/stagehand/internal/config"
	"go.urandom.ca/stagehand/internal/download"
	"go.urandom.ca/stagehand/internal/manager"
	"go.urandom.ca/stagehand/internal/retrieve"
	"go.urandom.ca/stagehand/internal/store"
	"go.urandom.ca/stagehand/internal/tv"
)

var (
	downloadCmd = &cobra.Command{
		Use:   "download <series> <code>...",
		Short: "Download episodes now: claim, fetch, verify and file them in the library",
		Long: "Runs the retrieval pipeline for each episode, moving on to the next candidate when " +
			"one is rejected. An episode with nothing left to try is searched for first, and the " +
			"results saved, unless --no-search, or unless it was searched within searchers.results_ttl " +
			"and not --force-search. Interrupting pauses the download, and running it " +
			"again resumes. --dry-run shows the candidate and destination without downloading.\n\n" +
			episodeCodesHelp,
		Args: cobra.MinimumNArgs(2),
		RunE: runDownload,
	}

	downloadFlags struct {
		dryRun, noVerify, noSearch, forceSearch bool
		candidate                               int
	}

	queueCmd = &cobra.Command{
		Use:   "queue",
		Short: "Inspect and run the download queue",
	}

	queueListCmd = &cobra.Command{
		Use:   "list",
		Short: "List the download queue: what's downloading, and what's waiting, in order",
		Long: "Lists every wanted episode with something to download, in the order they'll be " +
			"downloaded, with the candidate each has claimed or would claim next. Episodes " +
			"moved by hand come first. A download another process is running shows as " +
			"elsewhere, since this one can only see that the episode is claimed.",
		Args: cobra.NoArgs,
		RunE: runQueueList,
	}

	queueMoveCmd = &cobra.Command{
		Use:   "move <series> <code> <position>",
		Short: "Move an episode to a place in the download queue, 1 being first",
		Long: "Moving an episode into the first retrievers.parallel places starts it, and pauses " +
			"the download it displaces to resume later. A running stagehand run notices within " +
			"a minute.",
		Args: cobra.ExactArgs(3),
		RunE: runQueueMove,
	}

	queueCancelCmd = &cobra.Command{
		Use:   "cancel <series> <code>",
		Short: "Stop wanting what's queued for an episode",
		Long: "A wanted episode is set to ignore. One queued only to replace its file with a " +
			"chosen candidate keeps the file it has, and the choice is withdrawn. A download in " +
			"progress stops, keeping its partial in case the episode is wanted again.",
		Args: cobra.ExactArgs(2),
		RunE: runQueueCancel,
	}

	queueHistoryCmd = &cobra.Command{
		Use:   "history",
		Short: "List finished downloads, most recent first",
		Args:  cobra.NoArgs,
		RunE:  runQueueHistory,
	}

	queueHistoryFlags struct {
		days int
	}

	queueRunCmd = &cobra.Command{
		Use:   "run",
		Short: "Download everything queued, once",
		Args:  cobra.NoArgs,
		RunE:  runQueueRun,
	}

	queueRunFlags struct {
		limit int
	}

	queueRetryCmd = &cobra.Command{
		Use:   "retry <series> <code>...",
		Short: "Give failed versions another go, and download them now",
		Long: "Gives failed versions another go and downloads them now. Inside run, the queue picks " +
			"them up.\n\n" +
			"Resets the episodes' failed candidates, and those out of attempts, to pending, then " +
			"downloads as download does, searching first if nothing is left to try and the episode " +
			"wasn't searched within searchers.results_ttl (--force-search searches regardless). A " +
			"candidate that's no longer available stays that way: the search is what finds what's " +
			"there now.\n\n" +
			episodeCodesHelp,
		Args: cobra.MinimumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error { return downloadEpisodes(cmd, args, true) },
	}
)

func init() {
	f := downloadCmd.Flags()
	f.BoolVar(&downloadFlags.dryRun, "dry-run", false, `show what would be downloaded and where, without downloading`)
	f.BoolVar(&downloadFlags.noVerify, "no-verify", false, `skip checking the file's contents`)
	f.IntVar(&downloadFlags.candidate, "candidate", 0, `download this candidate, numbered as candidates list shows them, rather than the best`)
	f.BoolVar(&downloadFlags.noSearch, "no-search", false, `only try candidates already saved`)
	f.BoolVar(&downloadFlags.forceSearch, "force-search", false,
		`search when there's nothing left to try even if the episode was searched within searchers.results_ttl`)
	rootCmd.AddCommand(downloadCmd)

	queueRunCmd.Flags().IntVar(&queueRunFlags.limit, "limit", 0, `download at most this many episodes, 0 for all`)
	queueRetryCmd.Flags().AddFlagSet(downloadCmd.Flags())
	queueHistoryCmd.Flags().IntVar(&queueHistoryFlags.days, "days", 7, `how many days back to go`)
	queueCmd.AddCommand(queueListCmd, queueRunCmd, queueRetryCmd, queueMoveCmd, queueCancelCmd, queueHistoryCmd)
	rootCmd.AddCommand(queueCmd)
}

// progressPrinter writes a progress line per candidate to w at most every interval.
func progressPrinter(w io.Writer, interval time.Duration) func(*tv.Candidate, retrieve.Progress) {
	var mu sync.Mutex
	last := map[int64]time.Time{}
	return func(c *tv.Candidate, p retrieve.Progress) {
		mu.Lock()
		defer mu.Unlock()
		if time.Since(last[c.ID]) < interval && (p.Total == 0 || p.Position < p.Total) {
			return
		}
		last[c.ID] = time.Now()
		pct := ""
		if p.Total > 0 {
			pct = fmt.Sprintf(" %3d%%", p.Position*100/p.Total)
		}
		fmt.Fprintf(w, "%s%s %s of %s, %s/s\n", c.Filename, pct, humanSize(p.Position), humanSize(p.Total),
			humanSize(p.Rate))
	}
}

func runDownload(cmd *cobra.Command, args []string) error {
	return downloadEpisodes(cmd, args, false)
}

// downloadEpisodes is download, and queue retry when retry is set.
func downloadEpisodes(cmd *cobra.Command, args []string, retry bool) error {
	ctx, cancel := interruptible()
	defer cancel()
	stagehand, err := openSession(ctx, app.Options{})
	if err != nil {
		return err
	}
	// Closing pauses the claims, interrupted or not, so the next run resumes them at once.
	defer stagehand.Close()
	cfg := stagehand.Settings.Config(ctx)

	if downloadFlags.noSearch && downloadFlags.forceSearch {
		return usageErrorf("--no-search and --force-search contradict each other")
	}
	_, eps, err := selectEpisodes(ctx, stagehand.Store, args[0], args[1:])
	if err != nil {
		return err
	}
	var candidateID int64
	if n := downloadFlags.candidate; n != 0 {
		if n < 0 {
			return usageErrorf("--candidate %d is not a candidate number from candidates list", n)
		}
		if len(eps) != 1 {
			return usageErrorf("--candidate needs exactly one episode, but %s selects %d", strings.Join(args[1:], " "), len(eps))
		}
		c, err := candidateAt(ctx, stagehand.Store, eps[0], n)
		if err != nil {
			return err
		}
		candidateID = c.ID
	}
	d, err := stagehand.Downloader(ctx)
	if err != nil {
		return managerError(err)
	}
	if downloadFlags.dryRun {
		return dryRun(ctx, cmd, stagehand.Store, d, cfg, eps, candidateID)
	}
	if retry {
		ids := make([]int64, len(eps))
		for i, e := range eps {
			ids[i] = e.ID
		}
		n, err := stagehand.Retry(ctx, ids)
		if err != nil {
			return err
		}
		fmt.Fprintf(cmd.ErrOrStderr(), "%d candidates reset to try again\n", n)
	}
	// Recovery can finish a download, which is announced along with the rest.
	results, err := d.Recover(ctx)
	if err != nil {
		return err
	}
	var failed error
	for _, ep := range eps {
		f := stagehand.Download(download.Request{EpisodeID: ep.ID, CandidateID: candidateID,
			NoVerify: downloadFlags.noVerify, Search: !downloadFlags.noSearch, ForceSearch: downloadFlags.forceSearch, Progress: progressPrinter(cmd.ErrOrStderr(), 5*time.Second)})
		// Not ctx: Ctrl-C stops the download through the manager, which pauses it, and the
		// result says so once it has.
		res, err := manager.DownloadOutcome(f.Value(context.Background()))
		if res != nil {
			results = append(results, res)
		}
		if ctx.Err() != nil {
			fmt.Fprintln(cmd.ErrOrStderr(), "interrupted: the download is paused and resumes when run again")
			break
		}
		if err != nil {
			failed = errors.Join(failed, fmt.Errorf("%s: %w", ep.Code(), err))
			if errors.Is(err, tv.ErrRetrieverUnusable) {
				break
			}
		}
	}
	// Once for everything this command downloaded, as a drain does.
	stagehand.NotifyRetrieved(ctx, results)
	if rootFlags.json {
		if err := printJSON(results); err != nil {
			return err
		}
	} else {
		printResults(stdout(cmd), results)
	}
	return downloadExit(failed)
}

// downloadExit picks the exit code for a download's failures, which may be several episodes'
// joined. A configuration problem wins over nothing to download, since fixing it is what makes
// a retry worthwhile.
func downloadExit(failed error) error {
	switch {
	case errors.Is(failed, manager.ErrConfig):
		return managerError(failed)
	case errors.Is(failed, store.ErrNoCandidate):
		return exitWith(exitNotFound, failed)
	}
	return failed
}

func printResults(out io.Writer, results []*download.Result) {
	for _, r := range results {
		for _, a := range r.Attempts {
			line := fmt.Sprintf("episode %d: candidate %d %s: %s", r.EpisodeID, a.CandidateID, a.Filename, a.Outcome)
			if a.Reason != "" {
				line += " (" + a.Reason + ")"
			}
			fmt.Fprintln(out, line)
		}
		if r.Retrieved() {
			fmt.Fprintf(out, "episode %d: retrieved to %s\n", r.EpisodeID, r.Path)
		}
	}
}

type dryRunReport struct {
	EpisodeID int64         `json:"episode_id"`
	Code      string        `json:"code"`
	Candidate *tv.Candidate `json:"candidate,omitempty"`
	// Number is the candidate's place in candidates list, which --candidate takes.
	Number int `json:"number,omitempty"`
	// Path is where the file would go, as download.Destination judges it.
	Path string `json:"path,omitempty"`
}

func dryRun(ctx context.Context, cmd *cobra.Command, st store.Store, d *download.Downloader, cfg config.Root,
	eps []*tv.Episode, candidateID int64) error {
	var reports []dryRunReport
	for _, ep := range eps {
		r := dryRunReport{EpisodeID: ep.ID, Code: ep.Code()}
		cands, err := st.ListCandidates(ctx, ep.ID)
		if err != nil {
			return err
		}
		for i, c := range cands {
			// A candidate asked for by number may be a possible match, as for the download itself.
			ok := c.Selectable(cfg.Retrievers.MaxAttempts)
			if candidateID != 0 {
				ok = c.ID == candidateID && c.SelectableByName(cfg.Retrievers.MaxAttempts)
			}
			if ok {
				r.Candidate, r.Number = c, i+1
				break
			}
		}
		if r.Candidate != nil {
			if r.Path, err = d.Destination(ctx, ep, r.Candidate); err != nil {
				return err
			}
		}
		reports = append(reports, r)
	}
	if rootFlags.json {
		return printJSON(reports)
	}
	out := stdout(cmd)
	for _, r := range reports {
		if r.Candidate == nil {
			if downloadFlags.noSearch {
				fmt.Fprintf(out, "%s: nothing to download\n", r.Code)
			} else {
				fmt.Fprintf(out, "%s: nothing saved to try, so download would search first\n", r.Code)
			}
			continue
		}
		fmt.Fprintf(out, "%s: candidate %d %s (score %d, %s)\n    -> %s\n", r.Code, r.Number, r.Candidate.Filename,
			r.Candidate.Score, humanSize(r.Candidate.Size), r.Path)
	}
	return nil
}

func runQueueList(cmd *cobra.Command, args []string) error {
	ctx := context.Background()
	stagehand, err := openSession(ctx, app.Options{})
	if err != nil {
		return err
	}
	defer stagehand.Close()
	entries, err := stagehand.Queue(ctx)
	if err != nil {
		return err
	}
	if rootFlags.json {
		return printJSON(nonNil(entries))
	}
	w := tabwriter.NewWriter(stdout(cmd), 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "#\tSTATE\tAIRDATE\tSERIES\tCODE\tCANDIDATE\tSIZE")
	for i, e := range entries {
		state := string(e.State)
		if e.Position > 0 {
			state += " (moved)"
		}
		if e.Resume {
			state += " (resume)"
		}
		if e.Progress != nil {
			state += " " + progressText(e.Progress)
		}
		fmt.Fprintf(w, "%d\t%s\t%s\t%s\t%s\t%s\t%s\n", i+1, state, orDash(e.Airdate), e.Series, e.Code, e.Filename,
			humanSize(e.Size))
		if e.Reason != "" {
			fmt.Fprintf(w, "\t\t\t\t\t  %s\t\n", e.Reason)
		}
	}
	return w.Flush()
}

func progressText(p *manager.DownloadProgress) string {
	if p.Total > 0 {
		return fmt.Sprintf("%d%% at %s/s", p.Position*100/p.Total, humanSize(p.Rate))
	}
	return fmt.Sprintf("%s at %s/s", humanSize(p.Position), humanSize(p.Rate))
}

func runQueueMove(cmd *cobra.Command, args []string) error {
	position, err := strconv.Atoi(args[2])
	if err != nil || position < 1 {
		return usageErrorf("%q is not a queue position (1 is first)", args[2])
	}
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
	if err := stagehand.MoveInQueue(ctx, []int64{ep.ID}, position-1); err != nil {
		return managerError(err)
	}
	return runQueueList(cmd, nil)
}

func runQueueCancel(cmd *cobra.Command, args []string) error {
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
	if err := stagehand.IgnoreEpisodes(ctx, []int64{ep.ID}); err != nil {
		return managerError(err)
	}
	return runQueueList(cmd, nil)
}

func runQueueHistory(cmd *cobra.Command, args []string) error {
	if queueHistoryFlags.days < 1 {
		return usageErrorf("--days must be at least 1")
	}
	ctx := context.Background()
	stagehand, err := openSession(ctx, app.Options{})
	if err != nil {
		return err
	}
	defer stagehand.Close()
	got, err := stagehand.History(ctx, time.Now().AddDate(0, 0, -queueHistoryFlags.days))
	if err != nil {
		return err
	}
	if rootFlags.json {
		return printJSON(nonNil(got))
	}
	w := tabwriter.NewWriter(stdout(cmd), 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "FINISHED\tSERIES\tCODE\tRELEASE\tSIZE")
	for _, r := range got {
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n", r.RetrievedAt.Local().Format("2006-01-02 15:04"), r.Series, r.Code,
			r.Release, humanSize(r.Size))
	}
	return w.Flush()
}

func runQueueRun(cmd *cobra.Command, args []string) error {
	ctx, cancel := interruptible()
	defer cancel()
	stagehand, err := openSession(ctx, app.Options{})
	if err != nil {
		return err
	}
	defer stagehand.Close()
	results, err := stagehand.Drain(ctx, manager.DrainOptions{Limit: queueRunFlags.limit,
		Progress: progressPrinter(cmd.ErrOrStderr(), 5*time.Second)})
	if err != nil {
		err = managerError(err)
	}
	if rootFlags.json {
		if jerr := printJSON(results); jerr != nil {
			return jerr
		}
	} else {
		printResults(stdout(cmd), results)
	}
	return err
}

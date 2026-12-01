package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	"github.com/spf13/cobra"

	"go.urandom.ca/stagehand/internal/app"
	"go.urandom.ca/stagehand/internal/config"
	"go.urandom.ca/stagehand/internal/download"
	"go.urandom.ca/stagehand/internal/httpx"
	"go.urandom.ca/stagehand/internal/log"
	"go.urandom.ca/stagehand/internal/media/probes"
	"go.urandom.ca/stagehand/internal/retrieve"
	"go.urandom.ca/stagehand/internal/search"
	"go.urandom.ca/stagehand/internal/store"
	"go.urandom.ca/stagehand/internal/tv"
)

var (
	downloadCmd = &cobra.Command{
		Use:   "download <series> <code>...",
		Short: "Download episodes now: claim, fetch, verify and file them in the library",
		Long: "Runs the retrieval pipeline for each episode, moving on to the next candidate when " +
			"one is rejected. An episode with nothing left to try is searched for first, and the " +
			"results saved, unless --no-search. Interrupting pauses the download, and running it " +
			"again resumes. --dry-run shows the candidate and destination without downloading.\n\n" +
			episodeCodesHelp,
		Args: cobra.MinimumNArgs(2),
		RunE: runDownload,
	}

	downloadFlags struct {
		dryRun, noVerify, noSearch bool
		candidate                  int
	}

	queueCmd = &cobra.Command{
		Use:   "queue",
		Short: "Inspect and run the download queue",
	}

	queueListCmd = &cobra.Command{
		Use:   "list",
		Short: "List episodes with something to download, in the order they'd be downloaded",
		Args:  cobra.NoArgs,
		RunE:  runQueueList,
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
		Short: "Give failed and exhausted candidates another go, and download",
		Long: "Resets the episodes' failed candidates, and those out of attempts, to pending, then " +
			"downloads as download does, searching first if nothing is left to try. A candidate " +
			"that's no longer available stays that way: the search is what finds what's there now.\n\n" +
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
	rootCmd.AddCommand(downloadCmd)

	queueRunCmd.Flags().IntVar(&queueRunFlags.limit, "limit", 0, `download at most this many episodes, 0 for all`)
	queueRetryCmd.Flags().AddFlagSet(downloadCmd.Flags())
	queueCmd.AddCommand(queueListCmd, queueRunCmd, queueRetryCmd)
	rootCmd.AddCommand(queueCmd)
}

// newDownloader builds the downloader with the HTTP retriever.
//
// Downloads go out from the search bind address, since they go to the same service the search
// found them on. The development response cache is never used: it can't hold gigabytes and
// isn't meant to.
func newDownloader(cmd *cobra.Command, stagehand *app.App, cfg config.Root) (*download.Downloader, error) {
	opts := httpOptions(cfg)
	opts.CacheDir = ""
	opts.BindAddress = searchBindAddress(cfg)
	opts.Streaming = true
	opts.Timeout = time.Minute
	client, err := httpx.New(opts)
	if err != nil {
		return nil, err
	}
	creds := func(c *tv.Candidate) (string, string) {
		// Credentials are looked up per download, never stored with the candidate.
		cfg := stagehand.Settings.Config(context.Background())
		if c.Searcher == search.EasynewsName {
			return cfg.Searchers.Easynews.Username, cfg.Searchers.Easynews.Password
		}
		return "", ""
	}
	return download.New(download.Options{
		Store:      stagehand.Store,
		Retrievers: []retrieve.Retriever{retrieve.NewHTTP(client, creds)},
		Probes:     probes.All(),
		Config:     stagehand.Settings.Config,
		Search:     episodeSearcher(cmd, stagehand.Store, stagehand.Settings.Config),
	}), nil
}

// episodeSearcher searches for one episode and saves what it finds, for a download that has
// nothing left to try.
func episodeSearcher(cmd *cobra.Command, st store.Store, config func(context.Context) config.Root) func(context.Context, int64) error {
	return func(ctx context.Context, episodeID int64) error {
		ep, err := st.Episode(ctx, episodeID)
		if err != nil {
			return err
		}
		s, err := st.Series(ctx, ep.SeriesID)
		if err != nil {
			return err
		}
		all, err := st.ListEpisodes(ctx, store.EpisodeFilter{SeriesID: &s.ID})
		if err != nil {
			return err
		}
		_, _, err = searchEpisodes(ctx, cmd, st, config(ctx), s, all, []*tv.Episode{ep}, true)
		return err
	}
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
	stagehand, err := openStore(ctx)
	if err != nil {
		return err
	}
	defer stagehand.Close()
	cfg := stagehand.Settings.Config(ctx)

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
	d, err := newDownloader(cmd, stagehand, cfg)
	if err != nil {
		return err
	}
	if downloadFlags.dryRun {
		return dryRun(ctx, cmd, stagehand.Store, d, cfg, eps, candidateID)
	}
	if retry {
		ids := make([]int64, len(eps))
		for i, e := range eps {
			ids[i] = e.ID
		}
		n, err := stagehand.Store.RetryCandidates(ctx, ids)
		if err != nil {
			return err
		}
		fmt.Fprintf(cmd.ErrOrStderr(), "%d candidates reset to try again\n", n)
	}
	// On the way out, interrupted or not, the claims are paused so the next run resumes them
	// at once.
	defer func() {
		if err := d.Pause(context.Background()); err != nil {
			log.Info("couldn't pause downloads", "error", err)
		}
	}()
	if err := d.Recover(ctx); err != nil {
		return err
	}

	var results []*download.Result
	var failed error
	for _, ep := range eps {
		res, err := d.Episode(ctx, download.Request{EpisodeID: ep.ID, CandidateID: candidateID,
			NoVerify: downloadFlags.noVerify, Search: !downloadFlags.noSearch, Progress: progressPrinter(cmd.ErrOrStderr(), 5*time.Second)})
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
	if rootFlags.json {
		if err := printJSON(results); err != nil {
			return err
		}
	} else {
		printResults(stdout(cmd), results)
	}
	if failed != nil && errors.Is(failed, store.ErrNoCandidate) {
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
			if (candidateID == 0 || c.ID == candidateID) && selectable(c, cfg.Retrievers.MaxAttempts) {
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
	stagehand, err := openStore(ctx)
	if err != nil {
		return err
	}
	defer stagehand.Close()
	cfg := stagehand.Settings.Config(ctx)
	items, err := stagehand.Store.Queue(ctx, cfg.Retrievers.MaxAttempts, time.Now().Add(-download.StaleAfter))
	if err != nil {
		return err
	}
	if rootFlags.json {
		return printJSON(items)
	}
	out := stdout(cmd)
	for _, it := range items {
		resume := ""
		if it.Resume {
			resume = "  (resume)"
		}
		fmt.Fprintf(out, "%-10s %-30s %s%s\n", orDash(it.Airdate), it.Series, it.Code, resume)
	}
	return nil
}

func runQueueRun(cmd *cobra.Command, args []string) error {
	ctx, cancel := interruptible()
	defer cancel()
	stagehand, err := openStore(ctx)
	if err != nil {
		return err
	}
	defer stagehand.Close()
	d, err := newDownloader(cmd, stagehand, stagehand.Settings.Config(ctx))
	if err != nil {
		return err
	}
	defer func() {
		if err := d.Pause(context.Background()); err != nil {
			log.Info("couldn't pause downloads", "error", err)
		}
	}()
	results, err := d.RunQueue(ctx, queueRunFlags.limit, progressPrinter(cmd.ErrOrStderr(), 5*time.Second))
	if rootFlags.json {
		if jerr := printJSON(results); jerr != nil {
			return jerr
		}
	} else {
		printResults(stdout(cmd), results)
	}
	return err
}

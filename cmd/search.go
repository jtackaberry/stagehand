package cmd

import (
	"cmp"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"go.urandom.ca/stagehand/internal/config"
	"go.urandom.ca/stagehand/internal/httpx"
	"go.urandom.ca/stagehand/internal/log"
	"go.urandom.ca/stagehand/internal/search"
	"go.urandom.ca/stagehand/internal/store"
	"go.urandom.ca/stagehand/internal/tv"
)

var (
	searchCmd = &cobra.Command{
		Use:   "search <series> [<code>...]",
		Short: "Search for a series' wanted episodes, or the given ones, and rank what's found",
		Long: "Runs the real search pipeline and prints ranked candidates per episode. It changes " +
			"nothing.\n\n" + episodeCodesHelp,
		Args: cobra.MinimumNArgs(1),
		RunE: runSearch,
	}

	searchFlags struct {
		explain, all bool
		limit        int
	}
)

func init() {
	f := searchCmd.Flags()
	f.BoolVar(&searchFlags.explain, "explain", false, `show each candidate's score breakdown`)
	f.BoolVar(&searchFlags.all, "all", false, `include disqualified candidates`)
	f.IntVar(&searchFlags.limit, "limit", 10, `candidates to show per episode, 0 for all`)
	rootCmd.AddCommand(searchCmd)
}

func runSearch(cmd *cobra.Command, args []string) error {
	ctx, cancel := interruptible()
	defer cancel()
	stagehand, err := openStore(ctx)
	if err != nil {
		return err
	}
	defer stagehand.Close()
	cfg := stagehand.Settings.Config(ctx)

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

	searchers, err := newSearchers(cfg)
	if err != nil {
		return err
	}
	scoring, err := search.NewScoring(cfg.Scoring)
	if err != nil {
		return err
	}

	req := search.Request{Series: search.SeriesRef{
		Name:         s.Name,
		SearchString: s.SearchString,
		Runtime:      s.Runtime,
		Quality:      s.Quality,
		Language:     cmp.Or(s.Language, cfg.Misc.Language),
		Identifier:   s.Identifier,
		Absolute:     search.UsesAbsolute(s.Identifier, s.Genres, all),
		LastEpisode:  search.LastEpisodes(all),
	}}
	for _, e := range wanted {
		req.Episodes = append(req.Episodes, search.EpisodeRef{
			ID: e.ID, Season: e.Season, Episode: e.Episode, Absolute: e.AbsoluteNumber,
			Name: e.Name, Airdate: e.Airdate,
		})
	}

	log.Info("searching", "series", s.Name, "episodes", len(req.Episodes))
	started := time.Now()
	res, err := search.Search(ctx, searchers, req, scoring)
	if err != nil {
		return err
	}
	found := 0
	for _, list := range res.Ranked {
		found += len(list)
	}
	log.Info("search finished", "series", s.Name, "candidates", found, "elapsed", time.Since(started).Round(time.Millisecond))
	for name, ferr := range res.Failed {
		fmt.Fprintf(cmd.ErrOrStderr(), "searcher %s failed: %v\n", name, ferr)
	}

	if rootFlags.json {
		return printJSON(searchReport(wanted, res))
	}
	printSearch(stdout(cmd), wanted, res)
	return nil
}

// newSearchers builds the enabled searchers in configured order, sharing one client.
func newSearchers(cfg config.Root) ([]search.Searcher, error) {
	if len(cfg.Searchers.Enabled) == 0 {
		return nil, usageErrorf("no searchers are enabled (searchers.enabled)")
	}
	opts := httpOptions(cfg)
	opts.BindAddress = searchBindAddress(cfg)
	// Retries count the attempts after the first.
	opts.MaxAttempts = cfg.Searchers.Easynews.Retries + 1
	client, err := httpx.New(opts)
	if err != nil {
		return nil, err
	}
	var out []search.Searcher
	for _, name := range cfg.Searchers.Enabled {
		switch name {
		case search.EasynewsName:
			e, err := search.NewEasynews(client, cfg.Searchers.Easynews)
			if err != nil {
				return nil, usageErrorf("%v", err)
			}
			out = append(out, e)
		default:
			return nil, usageErrorf("searchers.enabled: %q is not a searcher (want easynews)", name)
		}
	}
	return out, nil
}

// searchBindAddress resolves the address search traffic is sent from. The searcher setting
// overrides the global one, and "*" means not to bind at all, for when the global bind address
// exists to route other traffic somewhere searching shouldn't go.
func searchBindAddress(cfg config.Root) string {
	switch cfg.Searchers.BindAddress {
	case "":
		return cfg.Misc.BindAddress
	case "*":
		return ""
	default:
		return cfg.Searchers.BindAddress
	}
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
			mark := ""
			if c.Disqualified {
				mark = "  [disqualified]"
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

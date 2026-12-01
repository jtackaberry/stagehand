package cmd

import (
	"context"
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

	res, stats, err := searchEpisodes(ctx, cmd, stagehand.Store, cfg, s, all, wanted, searchFlags.save)
	if err != nil {
		return err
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

// searchEpisodes searches for some of a series' episodes, given all of them for context, and
// saves what's found when save is set.
func searchEpisodes(ctx context.Context, cmd *cobra.Command, st store.Store, cfg config.Root, s *tv.Series,
	all, wanted []*tv.Episode, save bool) (search.Result, *store.CandidateStats, error) {
	searchers, err := newSearchers(cfg)
	if err != nil {
		return search.Result{}, nil, err
	}
	scoring, err := search.NewScoring(cfg.Scoring)
	if err != nil {
		return search.Result{}, nil, err
	}

	audio, original := s.AudioLanguages(cfg.Misc.Audio, cfg.Misc.Language)
	req := search.Request{Series: search.SeriesRef{
		Name:         s.Name,
		SearchString: s.SearchString,
		Runtime:      s.Runtime,
		Quality:      s.Quality,
		Audio:        audio,
		Original:     original,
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
		return res, nil, err
	}
	found := 0
	for _, list := range res.Ranked {
		found += len(list)
	}
	log.Info("search finished", "series", s.Name, "candidates", found, "elapsed", time.Since(started).Round(time.Millisecond))
	for name, ferr := range res.Failed {
		fmt.Fprintf(cmd.ErrOrStderr(), "searcher %s failed: %v\n", name, ferr)
	}
	if !save {
		return res, nil, nil
	}
	saved, err := st.ReplaceCandidates(ctx, candidateSets(res))
	if err != nil {
		return res, nil, err
	}
	log.Info("candidates saved", "series", s.Name, "inserted", saved.Inserted, "updated", saved.Updated,
		"unavailable", saved.Unavailable, "deleted", saved.Deleted)
	return res, &saved, nil
}

// candidateSets turns a search result into what the store records: for every episode each
// searcher answered about, everything it found, which may be nothing. Episodes a searcher
// wasn't asked about, or failed on, get no set, since that says nothing about what vanished.
func candidateSets(res search.Result) []store.CandidateSet {
	var sets []store.CandidateSet
	for name, ids := range res.Asked {
		for _, id := range ids {
			set := store.CandidateSet{EpisodeID: id, Searcher: name}
			for _, c := range res.Ranked[id] {
				if c.Searcher == name {
					set.Candidates = append(set.Candidates, c.Candidate)
				}
			}
			sets = append(sets, set)
		}
	}
	return sets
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

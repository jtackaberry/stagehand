package cmd

import (
	"context"
	"fmt"
	"path/filepath"

	"github.com/spf13/cobra"

	"go.urandom.ca/stagehand/internal/naming"
	"go.urandom.ca/stagehand/internal/tv"
)

var (
	namingCmd = &cobra.Command{
		Use:   "naming",
		Short: "Inspect how downloaded files will be named",
	}

	namingPreviewCmd = &cobra.Command{
		Use:   "preview <series> <code>...",
		Short: "Show the library path episodes would be given, without touching anything",
		Long: "Renders the configured naming templates for each episode. --together names the " +
			"episodes as one multi-episode file. They must be consecutive episodes of one season.",
		Args: cobra.MinimumNArgs(2),
		RunE: runNamingPreview,
	}

	namingFlags struct {
		together bool
		ext      string
		release  string
	}
)

func init() {
	f := namingPreviewCmd.Flags()
	f.BoolVar(&namingFlags.together, "together", false, `name the episodes as one multi-episode file`)
	f.StringVar(&namingFlags.ext, "ext", "mkv", `file extension`)
	f.StringVar(&namingFlags.release, "release", "release.mkv", `release filename, used when naming.rename is off`)
	namingCmd.AddCommand(namingPreviewCmd)
	rootCmd.AddCommand(namingCmd)
}

type namingPreview struct {
	Codes []string `json:"codes"`
	Path  string   `json:"path"`
}

func runNamingPreview(cmd *cobra.Command, args []string) error {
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
	cfg := stagehand.Settings.Config(ctx)
	namer, err := naming.Compile(cfg.Naming.Format())
	if err != nil {
		return err
	}
	groups := make([][]*tv.Episode, 0, len(eps))
	if namingFlags.together {
		groups = append(groups, eps)
	} else {
		for _, e := range eps {
			groups = append(groups, []*tv.Episode{e})
		}
	}
	dir := s.Path
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(cfg.Misc.TVDir, dir)
	}
	var out []namingPreview
	for _, g := range groups {
		rel, err := namer.Path(naming.Request{Show: s.Name, Identifier: s.Identifier, Episodes: g,
			Ext: namingFlags.ext, Release: namingFlags.release})
		if err != nil {
			return usageErrorf("%v", err)
		}
		p := namingPreview{Path: filepath.Join(dir, rel)}
		for _, e := range g {
			p.Codes = append(p.Codes, e.Code())
		}
		out = append(out, p)
	}
	if rootFlags.json {
		return printJSON(out)
	}
	for _, p := range out {
		fmt.Fprintln(stdout(cmd), p.Path)
	}
	return nil
}

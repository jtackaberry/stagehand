package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"slices"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"go.urandom.ca/stagehand/internal/library"
	"go.urandom.ca/stagehand/internal/provider"
	"go.urandom.ca/stagehand/internal/reconcile"
	"go.urandom.ca/stagehand/internal/tv"
)

var (
	reconcileCmd = &cobra.Command{
		Use:   "reconcile <source>...",
		Short: "Run episode reconciliation across providers and show the verdict",
		Long: "Each source is a provider id such as tvmaze:82, fetched live, or the path of a file " +
			"written by provider get --format=reconcile-input, or of a reconcile input holding " +
			"several providers. Sources are combined in the order given, and the first source's " +
			"provider is preferred unless --preferred says otherwise.\n\n" +
			"Without --explain, only the summary is printed. With it, every group is listed with " +
			"the stage that placed it.",
		Args: cobra.MinimumNArgs(1),
		RunE: runReconcile,
	}

	reconcileFlags struct {
		explain   bool
		preferred string
		save      string
	}
)

func init() {
	f := reconcileCmd.Flags()
	f.BoolVar(&reconcileFlags.explain, "explain", false, `list every group with the stage that placed it`)
	f.StringVar(&reconcileFlags.preferred, "preferred", "", `the provider whose numbering is authoritative`)
	f.StringVar(&reconcileFlags.save, "save-input", "", `also write the combined input to this file`)
	rootCmd.AddCommand(reconcileCmd)
}

func runReconcile(cmd *cobra.Command, args []string) error {
	ctx := context.Background()
	in := reconcile.Input{Episodes: map[string][]reconcile.Episode{}}
	var registry *provider.Registry

	for _, src := range args {
		var part reconcile.Input
		if _, err := os.Stat(src); err == nil {
			body, err := os.ReadFile(src)
			if err != nil {
				return err
			}
			if err := json.Unmarshal(body, &part); err != nil {
				return fmt.Errorf("%s: %w", src, err)
			}
		} else {
			if registry == nil {
				stagehand, r, err := openProviders(ctx)
				if err != nil {
					return err
				}
				defer stagehand.Close()
				registry = r
			}
			chosen, id, err := namedProvider(registry, src)
			if err != nil {
				return err
			}
			series, err := chosen.Series(ctx, id, "")
			if err != nil {
				return providerError(err)
			}
			part = reconcile.Input{Providers: []string{chosen.Name()},
				Episodes: map[string][]reconcile.Episode{chosen.Name(): library.ReconcileEpisodes(series)}}
		}
		for _, p := range part.Providers {
			if slices.Contains(in.Providers, p) {
				return usageErrorf("%s appears in more than one source", p)
			}
			in.Providers = append(in.Providers, p)
			in.Episodes[p] = part.Episodes[p]
		}
	}

	in.Preferred = reconcileFlags.preferred
	if in.Preferred == "" {
		in.Preferred = in.Providers[0]
	}
	i := slices.Index(in.Providers, in.Preferred)
	if i < 0 {
		return usageErrorf("--preferred %s is not one of the sources", in.Preferred)
	}
	// Preferred first, as the reconciler expects, with the rest in the order given.
	in.Providers = slices.Concat([]string{in.Preferred}, slices.Delete(slices.Clone(in.Providers), i, i+1))

	if reconcileFlags.save != "" {
		body, err := json.MarshalIndent(in, "", "  ")
		if err != nil {
			return err
		}
		if err := os.WriteFile(reconcileFlags.save, append(body, '\n'), 0o644); err != nil {
			return err
		}
	}

	r := reconcile.Reconcile(in)
	if rootFlags.json {
		return printJSON(r)
	}
	out := stdout(cmd)
	if reconcileFlags.explain {
		explain(out, r)
	}
	fmt.Fprintf(out, "%d matches, %d conflicts (%d real), %d unmatched, ratio %.3f\n",
		len(r.Matches), len(r.Conflicts), r.RealConflicts, len(r.Unmatched), r.Ratio)
	return nil
}

// explain lists every group with the stage that placed it and each member's claim.
func explain(out io.Writer, r reconcile.Result) {
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	header := func(kind string, g reconcile.Group) {
		first := g.Members[0].Episode
		fmt.Fprintf(w, "%s\t%s\t%s\tstage %d\t%s\n", kind, tv.FormatCode(first.Season, first.Episode),
			orDash(first.Airdate), g.Stage, g.Why)
	}
	member := func(m reconcile.Ref) {
		e := m.Episode
		fmt.Fprintf(w, "  %s\t%s\t%s\t%s\t%s\n", m.Provider, e.ProviderID, tv.FormatCode(e.Season, e.Episode),
			orDash(e.Airdate), e.Name)
	}
	for _, g := range r.Matches {
		header("MATCH", g)
		for _, m := range g.Members {
			member(m)
		}
		fmt.Fprintln(w)
	}
	for _, g := range r.Conflicts {
		kind := "CONFLICT"
		if g.Real {
			kind = "CONFLICT*"
		}
		header(kind, g)
		for _, m := range g.Members {
			member(m)
		}
		fmt.Fprintln(w)
	}
	if len(r.Unmatched) > 0 {
		fmt.Fprintln(w, "UNMATCHED")
		for _, m := range r.Unmatched {
			member(m)
		}
		fmt.Fprintln(w)
	}
	w.Flush()
	if len(r.Conflicts) > 0 {
		fmt.Fprintln(out, "CONFLICT* marks a real conflict, one that counts towards the ratio.")
	}
}

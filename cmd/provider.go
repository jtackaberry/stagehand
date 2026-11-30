package cmd

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"go.urandom.ca/stagehand/internal/app"
	"go.urandom.ca/stagehand/internal/config"
	"go.urandom.ca/stagehand/internal/httpx"
	"go.urandom.ca/stagehand/internal/library"
	"go.urandom.ca/stagehand/internal/provider"
	"go.urandom.ca/stagehand/internal/reconcile"
	"go.urandom.ca/stagehand/internal/tv"
)

var (
	providerCmd = &cobra.Command{
		Use:   "provider",
		Short: "Exercise metadata providers directly",
		Long: "Talks to the metadata providers and prints what they say, without touching the " +
			"database. This is how you find out whether a provider is behaving before anything " +
			"depends on it.",
	}

	providerListCmd = &cobra.Command{
		Use:   "list",
		Short: "List providers and what each one can do",
		Args:  cobra.NoArgs,
		RunE:  runProviderList,
	}

	providerSearchCmd = &cobra.Command{
		Use:   "search <query>",
		Short: "Search for a series by name",
		Args:  cobra.ExactArgs(1),
		RunE:  runProviderSearch,
	}

	providerGetCmd = &cobra.Command{
		Use:   "get <provider:id>",
		Short: "Fetch a full series, including every episode",
		Args:  cobra.ExactArgs(1),
		RunE:  runProviderGet,
	}

	providerOrderingsCmd = &cobra.Command{
		Use:   "orderings <provider:id>",
		Short: "List the episode numbering schemes a series is published in",
		Args:  cobra.ExactArgs(1),
		RunE:  runProviderOrderings,
	}

	providerChangedCmd = &cobra.Command{
		Use:   "changed",
		Short: "List series a provider says have changed since a given time",
		Args:  cobra.NoArgs,
		RunE:  runProviderChanged,
	}

	providerResolveCmd = &cobra.Command{
		Use:   "resolve <provider:id>",
		Short: "Map a series id from one provider to another",
		Args:  cobra.ExactArgs(1),
		RunE:  runProviderResolve,
	}

	providerFlags struct {
		provider string
		ordering string
		format   string
		since    string
		to       string
	}
)

func init() {
	providerSearchCmd.Flags().StringVar(&providerFlags.provider, "provider", "",
		`ask only this provider, instead of every enabled one`)
	providerGetCmd.Flags().StringVar(&providerFlags.ordering, "ordering", "",
		`episode numbering scheme to request, empty for the series default`)
	providerGetCmd.Flags().StringVar(&providerFlags.format, "format", "",
		`output format: empty for the usual listing, or reconcile-input for a reconciler input `+
			`holding only what the algorithm reads (no overviews), for capturing test cases`)
	providerChangedCmd.Flags().StringVar(&providerFlags.since, "since", "",
		`report changes after this time, as YYYY-MM-DD or an RFC 3339 timestamp`)
	providerChangedCmd.Flags().StringVar(&providerFlags.provider, "provider", "",
		`ask only this provider, instead of every enabled one`)
	providerResolveCmd.Flags().StringVar(&providerFlags.to, "to", "",
		`the provider to map the id into`)

	providerCmd.AddCommand(providerListCmd, providerSearchCmd, providerGetCmd,
		providerOrderingsCmd, providerChangedCmd, providerResolveCmd)
	rootCmd.AddCommand(providerCmd)
}

// openProviders builds the enabled providers from the resolved configuration.
//
// The store is optional: these commands read no series and write nothing, so being able to run
// them before anything is initialized is useful rather than surprising.
func openProviders(ctx context.Context) (*app.App, *provider.Registry, error) {
	stagehand, err := app.Open(ctx, config.Global, app.Options{OptionalStore: true})
	if err != nil {
		return nil, nil, storeError(err)
	}

	registry, err := newProviderRegistry(stagehand.Settings.Config(ctx))
	if err != nil {
		stagehand.Close()
		return nil, nil, err
	}
	return stagehand, registry, nil
}

// httpOptions is the client configuration every outbound client shares: user agent, proxy, and
// the development response cache. Bind address and retries differ by purpose, so callers set
// those.
func httpOptions(cfg config.Root) httpx.Options {
	opts := httpx.Options{UserAgent: userAgent()}
	if cfg.Misc.Proxy.Use && cfg.Misc.Proxy.Host != "" {
		proxy := &url.URL{Scheme: "http", Host: cfg.Misc.Proxy.Host}
		if cfg.Misc.Proxy.Port != "" {
			proxy.Host = cfg.Misc.Proxy.Host + ":" + cfg.Misc.Proxy.Port
		}
		if cfg.Misc.Proxy.Username != "" {
			proxy.User = url.UserPassword(cfg.Misc.Proxy.Username, cfg.Misc.Proxy.Password)
		}
		opts.Proxy = proxy
	}
	if rootFlags.httpCache {
		opts.CacheDir = httpx.DefaultCacheDir()
	}
	return opts
}

// newProviderRegistry builds the enabled providers and the HTTP client they share.
func newProviderRegistry(cfg config.Root) (*provider.Registry, error) {
	opts := httpOptions(cfg)
	opts.BindAddress = cfg.Misc.BindAddress
	client, err := httpx.New(opts)
	if err != nil {
		return nil, err
	}
	registry, err := provider.NewRegistry(provider.Options{
		Enabled: cfg.Providers.Enabled,
		Client:  client,
		TheTVDB: provider.TheTVDBOptions{PIN: cfg.Providers.TheTVDB.PIN, Language: cfg.Misc.Language},
	})
	if err != nil {
		return nil, usageErrorf("%v", err)
	}
	return registry, nil
}

// userAgent identifies this program to the services it calls. Providers ask for something
// descriptive, and it is what makes a rate limit a conversation rather than a block.
func userAgent() string {
	return fmt.Sprintf("Stagehand/%s (+https://urandom.ca/stagehand)", versionString)
}

// chosen returns the providers a command should ask, honouring --provider.
func chosen(registry *provider.Registry) ([]provider.Provider, error) {
	if providerFlags.provider == "" {
		enabled := registry.Enabled()
		if len(enabled) == 0 {
			return nil, usageErrorf("no providers are enabled")
		}
		return enabled, nil
	}
	one, err := registry.ByName(providerFlags.provider)
	if err != nil {
		return nil, usageErrorf("%v", err)
	}
	return []provider.Provider{one}, nil
}

// namedProvider resolves a "provider:id" argument.
func namedProvider(registry *provider.Registry, qualified string) (provider.Provider, string, error) {
	name, id, err := provider.ParseQualifiedID(qualified)
	if err != nil {
		return nil, "", usageErrorf("%v", err)
	}
	chosen, err := registry.ByName(name)
	if err != nil {
		return nil, "", usageErrorf("%v", err)
	}
	return chosen, id, nil
}

func runProviderList(cmd *cobra.Command, args []string) error {
	ctx := context.Background()
	stagehand, registry, err := openProviders(ctx)
	if err != nil {
		return err
	}
	defer stagehand.Close()

	type entry struct {
		Name     string   `json:"name"`
		Enabled  bool     `json:"enabled"`
		Resolver bool     `json:"resolver"`
		Resolves []string `json:"resolves,omitempty"`
	}

	enabled := map[string]provider.Provider{}
	for _, p := range registry.Enabled() {
		enabled[p.Name()] = p
	}

	var entries []entry
	for _, name := range provider.Known() {
		row := entry{Name: name, Enabled: enabled[name] != nil}
		if resolver, ok := enabled[name].(provider.Resolver); ok {
			row.Resolver = true
			for _, kind := range resolver.Resolvable() {
				row.Resolves = append(row.Resolves, string(kind))
			}
		}
		entries = append(entries, row)
	}

	if rootFlags.json {
		return printJSON(entries)
	}
	w := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 0, 2, ' ', 0)
	defer w.Flush()
	fmt.Fprintln(w, "PROVIDER\tENABLED\tRESOLVES")
	for _, row := range entries {
		resolves := "no"
		if row.Resolver {
			resolves = strings.Join(row.Resolves, ", ")
		}
		fmt.Fprintf(w, "%s\t%t\t%s\n", row.Name, row.Enabled, resolves)
	}
	return nil
}

func runProviderSearch(cmd *cobra.Command, args []string) error {
	ctx := context.Background()
	stagehand, registry, err := openProviders(ctx)
	if err != nil {
		return err
	}
	defer stagehand.Close()

	providers, err := chosen(registry)
	if err != nil {
		return err
	}

	type hit struct {
		Provider string                 `json:"provider"`
		Result   provider.SeriesSummary `json:"result"`
	}
	var hits []hit
	// A provider that fails should not hide the ones that worked, so failures are reported
	// and the search carries on.
	var failures []error
	for _, p := range providers {
		results, err := p.Search(ctx, args[0])
		if err != nil {
			failures = append(failures, fmt.Errorf("%s: %w", p.Name(), err))
			continue
		}
		for _, result := range results {
			hits = append(hits, hit{Provider: p.Name(), Result: result})
		}
	}

	if rootFlags.json {
		if err := printJSON(hits); err != nil {
			return err
		}
	} else {
		w := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 0, 2, ' ', 0)
		fmt.Fprintln(w, "PROVIDER\tID\tYEAR\tNAME")
		for _, h := range hits {
			name := ""
			if len(h.Result.Names) > 0 {
				name = h.Result.Names[0]
			}
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", h.Provider, h.Result.ID, h.Result.Year, name)
		}
		w.Flush()
	}

	for _, failure := range failures {
		fmt.Fprintf(cmd.ErrOrStderr(), "stagehand: %v\n", failure)
	}
	if len(hits) == 0 && len(failures) > 0 {
		return errors.New("every provider failed")
	}
	return nil
}

func runProviderGet(cmd *cobra.Command, args []string) error {
	ctx := context.Background()
	stagehand, registry, err := openProviders(ctx)
	if err != nil {
		return err
	}
	defer stagehand.Close()

	chosen, id, err := namedProvider(registry, args[0])
	if err != nil {
		return err
	}
	series, err := chosen.Series(ctx, id, providerFlags.ordering)
	if err != nil {
		return providerError(err)
	}

	switch providerFlags.format {
	case "":
	case "reconcile-input":
		return printJSON(reconcile.Input{
			Preferred: chosen.Name(),
			Providers: []string{chosen.Name()},
			Episodes:  map[string][]reconcile.Episode{chosen.Name(): library.ReconcileEpisodes(series)},
		})
	default:
		return usageErrorf("%q is not an output format (want reconcile-input)", providerFlags.format)
	}
	if rootFlags.json {
		return printJSON(series)
	}

	out := cmd.OutOrStdout()
	fmt.Fprintf(out, "%s (%s:%s)\n", series.Name, chosen.Name(), series.ID)
	fmt.Fprintf(out, "  status   %s\n", series.Status)
	fmt.Fprintf(out, "  started  %s\n", series.Started)
	fmt.Fprintf(out, "  runtime  %d min\n", series.Runtime)
	fmt.Fprintf(out, "  airtime  %s\n", series.Airtime)
	fmt.Fprintf(out, "  genres   %s\n", strings.Join(series.Genres, ", "))
	for kind, value := range series.Refs {
		fmt.Fprintf(out, "  ref      %s=%s\n", kind, value)
	}
	fmt.Fprintf(out, "  episodes %d\n\n", len(series.Episodes))

	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	defer w.Flush()
	fmt.Fprintln(w, "CODE\tABS\tAIRDATE\tTITLE")
	for _, episode := range series.Episodes {
		absolute := ""
		if episode.AbsoluteNumber > 0 {
			absolute = fmt.Sprint(episode.AbsoluteNumber)
		}
		fmt.Fprintf(w, "s%02de%02d\t%s\t%s\t%s\n",
			episode.Season, episode.Episode, absolute, episode.Airdate, episode.Name)
	}
	return nil
}

func runProviderOrderings(cmd *cobra.Command, args []string) error {
	ctx := context.Background()
	stagehand, registry, err := openProviders(ctx)
	if err != nil {
		return err
	}
	defer stagehand.Close()

	chosen, id, err := namedProvider(registry, args[0])
	if err != nil {
		return err
	}
	orderings, err := chosen.Orderings(ctx, id)
	if err != nil {
		return providerError(err)
	}

	if rootFlags.json {
		return printJSON(orderings)
	}
	w := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 0, 2, ' ', 0)
	defer w.Flush()
	fmt.Fprintln(w, "SLUG\tDEFAULT\tNAME\tDESCRIPTION")
	for _, ordering := range orderings {
		fmt.Fprintf(w, "%s\t%t\t%s\t%s\n",
			ordering.Slug, ordering.IsDefault, ordering.Name, ordering.Description)
	}
	return nil
}

func runProviderChanged(cmd *cobra.Command, args []string) error {
	ctx := context.Background()
	if providerFlags.since == "" {
		return usageErrorf("--since is required, as YYYY-MM-DD or an RFC 3339 timestamp")
	}
	since, err := parseSince(providerFlags.since)
	if err != nil {
		return usageErrorf("%v", err)
	}

	stagehand, registry, err := openProviders(ctx)
	if err != nil {
		return err
	}
	defer stagehand.Close()

	providers, err := chosen(registry)
	if err != nil {
		return err
	}

	type report struct {
		Provider     string   `json:"provider"`
		IDs          []string `json:"ids"`
		Watermark    string   `json:"watermark,omitempty"`
		FullRefresh  bool     `json:"full_refresh"`
		ErrorMessage string   `json:"error,omitempty"`
	}
	var reports []report
	for _, p := range providers {
		row := report{Provider: p.Name()}
		ids, watermark, err := p.ChangedSince(ctx, since)
		switch {
		case errors.Is(err, provider.ErrFullRefreshRequired):
			row.FullRefresh = true
		case err != nil:
			row.ErrorMessage = err.Error()
		default:
			row.IDs = ids
			row.Watermark = watermark.UTC().Format(time.RFC3339)
		}
		reports = append(reports, row)
	}

	if rootFlags.json {
		return printJSON(reports)
	}
	out := cmd.OutOrStdout()
	for _, row := range reports {
		switch {
		case row.FullRefresh:
			fmt.Fprintf(out, "%s: everything needs refreshing, the update feed does not reach back that far\n", row.Provider)
		case row.ErrorMessage != "":
			fmt.Fprintf(out, "%s: %s\n", row.Provider, row.ErrorMessage)
		default:
			fmt.Fprintf(out, "%s: %d changed, watermark %s\n", row.Provider, len(row.IDs), row.Watermark)
			for _, id := range row.IDs {
				fmt.Fprintf(out, "  %s:%s\n", row.Provider, id)
			}
		}
	}
	return nil
}

func runProviderResolve(cmd *cobra.Command, args []string) error {
	ctx := context.Background()
	if providerFlags.to == "" {
		return usageErrorf("--to is required, naming the provider to map the id into")
	}

	stagehand, registry, err := openProviders(ctx)
	if err != nil {
		return err
	}
	defer stagehand.Close()

	fromName, id, err := provider.ParseQualifiedID(args[0])
	if err != nil {
		return usageErrorf("%v", err)
	}
	target, err := registry.ByName(providerFlags.to)
	if err != nil {
		return usageErrorf("%v", err)
	}
	resolver, ok := target.(provider.Resolver)
	if !ok {
		return usageErrorf("%s cannot look up series by another provider's id", target.Name())
	}

	kind := tv.RefKind(strings.ToLower(fromName))
	if !slicesContains(resolver.Resolvable(), kind) {
		return usageErrorf("%s cannot resolve a %s reference", target.Name(), fromName)
	}

	resolved, err := resolver.Resolve(ctx, kind, id)
	if err != nil {
		return providerError(err)
	}
	fmt.Fprintf(cmd.OutOrStdout(), "%s:%s\n", target.Name(), resolved)
	return nil
}

// slicesContains avoids depending on the element type being comparable by the caller.
func slicesContains(kinds []tv.RefKind, want tv.RefKind) bool {
	for _, kind := range kinds {
		if kind == want {
			return true
		}
	}
	return false
}

// parseSince accepts a plain date or a full timestamp, because both are things a person
// reasonably types.
func parseSince(value string) (time.Time, error) {
	for _, layout := range []string{time.RFC3339, "2006-01-02"} {
		if parsed, err := time.Parse(layout, value); err == nil {
			return parsed, nil
		}
	}
	return time.Time{}, fmt.Errorf("cannot read %q as a date or timestamp", value)
}

// providerError maps a provider failure onto an exit code.
func providerError(err error) error {
	if errors.Is(err, provider.ErrNotFound) {
		return exitWith(exitNotFound, err)
	}
	return err
}

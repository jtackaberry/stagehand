package cmd

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"
	"go.yaml.in/yaml/v3"

	"go.urandom.ca/stagehand/internal/app"
	"go.urandom.ca/stagehand/internal/config"
	"go.urandom.ca/stagehand/internal/settings"
)

// redacted stands in for a secret's value. Secrets are listed rather than omitted, so it
// stays possible to tell a key that is set from one that is empty.
//
// The spelling lives here rather than in the settings layer because hiding a value is a
// presentation decision. That layer reports whether a key is sensitive and leaves what to do
// about it to whatever is doing the showing.
const redacted = "<redacted>"

var (
	configCmd = &cobra.Command{
		Use:   "config",
		Short: "Inspect and change configuration",
	}

	configDumpCmd = &cobra.Command{
		Use:   "dump",
		Short: "Print the resolved configuration",
		Long: "Prints configuration as it resolved, with database overrides applied. With " +
			"--effective, prints one line per key naming where its value came from, which is " +
			"how you find out why a setting isn't what you expected.",
		Args: cobra.NoArgs,
		RunE: runConfigDump,
	}

	configGetCmd = &cobra.Command{
		Use:   "get <key>",
		Short: "Print one configuration value",
		Args:  cobra.ExactArgs(1),
		RunE:  runConfigGet,
	}

	configSetCmd = &cobra.Command{
		Use:   "set <key> <value>",
		Short: "Store a configuration override in the database",
		Long: "Stores a value that wins over the config file and the environment. The value " +
			"is checked before it is written, so a setting that would break the next start " +
			"is refused now.",
		Args: cobra.ExactArgs(2),
		RunE: runConfigSet,
	}

	configUnsetCmd = &cobra.Command{
		Use:   "unset <key>",
		Short: "Remove a stored override, restoring the configured value",
		Args:  cobra.ExactArgs(1),
		RunE:  runConfigUnset,
	}

	configExportCmd = &cobra.Command{
		Use:   "export",
		Short: "Print the stored overrides as a config file fragment",
		Long: "Prints the values stored in the database as YAML to paste into a config file, " +
			"after which they can be unset. Secrets are left out, and named in a comment, " +
			"unless --secrets is given.",
		Args: cobra.NoArgs,
		RunE: runConfigExport,
	}

	configFlags struct {
		effective bool
		secrets   bool
	}
)

func init() {
	configDumpCmd.Flags().BoolVar(&configFlags.effective, "effective", false,
		`list every key with its resolved value and where that value came from`)
	configExportCmd.Flags().BoolVar(&configFlags.secrets, "secrets", false, `include passwords and other secrets`)
	configCmd.AddCommand(configDumpCmd, configGetCmd, configSetCmd, configUnsetCmd, configExportCmd)
	rootCmd.AddCommand(configCmd)
}

// openForConfig brings up just enough to answer a question about configuration.
//
// The store is optional because reporting configuration is useful before anything has been
// initialized, and because a wrong answer is worse than a partial one: without a database
// there are no stored overrides to report, which is itself the correct answer.
func openForConfig(ctx context.Context, requireStore bool) (*app.App, error) {
	return app.Open(ctx, config.Global, app.Options{OptionalStore: !requireStore})
}

// openForConfigWrite opens without resolving stored overrides, because set and unset have to
// work when a stored value is what's broken.
func openForConfigWrite(ctx context.Context) (*app.App, error) {
	return app.Open(ctx, config.Global, app.Options{SkipSettingsRefresh: true})
}

func runConfigDump(cmd *cobra.Command, args []string) error {
	ctx := context.Background()
	stagehand, err := openForConfig(ctx, false)
	if err != nil {
		return storeError(err)
	}
	defer stagehand.Close()

	if configFlags.effective {
		entries, err := stagehand.Settings.Provenance(ctx)
		if err != nil {
			return err
		}
		if rootFlags.json {
			return printJSON(redactedEntries(entries))
		}
		printProvenance(cmd, entries)
		return nil
	}

	entries, err := stagehand.Settings.Provenance(ctx)
	if err != nil {
		return err
	}
	tree := entryTree(entries)
	if rootFlags.json {
		return printJSON(tree)
	}
	out, err := yaml.Marshal(tree)
	if err != nil {
		return err
	}
	fmt.Fprint(cmd.OutOrStdout(), string(out))
	return nil
}

// entryTree rebuilds the nested shape of the configuration from the flat key list.
//
// Marshalling config.Root directly would be simpler and wrong: its field tags are for
// mapstructure, so every key would come out under a different name than the one you set it
// with. Secrets are redacted here too, which keeps one rule for both output formats.
func entryTree(entries []settings.Entry) map[string]any {
	tree := map[string]any{}
	for _, entry := range entries {
		node := tree
		parts := strings.Split(entry.Key, ".")
		for _, part := range parts[:len(parts)-1] {
			next, ok := node[part].(map[string]any)
			if !ok {
				next = map[string]any{}
				node[part] = next
			}
			node = next
		}
		node[parts[len(parts)-1]] = display(entry)
	}
	return tree
}

func runConfigGet(cmd *cobra.Command, args []string) error {
	ctx := context.Background()
	stagehand, err := openForConfig(ctx, false)
	if err != nil {
		return storeError(err)
	}
	defer stagehand.Close()

	entries, err := stagehand.Settings.Provenance(ctx)
	if err != nil {
		return err
	}
	key := args[0]
	for _, entry := range entries {
		if !equalKey(entry.Key, key) {
			continue
		}
		if rootFlags.json {
			return printJSON(redactedEntry(entry))
		}
		fmt.Fprintln(cmd.OutOrStdout(), display(entry))
		return nil
	}
	return usageErrorf("no such configuration key: %s", key)
}

func runConfigSet(cmd *cobra.Command, args []string) error {
	ctx := context.Background()
	// Requires a store: there is nowhere to put the value otherwise, and silently doing
	// nothing would be the worst available outcome.
	stagehand, err := openForConfigWrite(ctx)
	if err != nil {
		return storeError(err)
	}
	defer stagehand.Close()

	key, value := args[0], args[1]
	if err := stagehand.Settings.Set(ctx, key, value); err != nil {
		return configWriteError(err)
	}

	out := cmd.OutOrStdout()
	fmt.Fprintf(out, "set %s = %s\n", key, displayValue(stagehand.Config, key, value))
	// The stored value is real but is not what this process resolved, which is confusing
	// enough to be worth one line rather than leaving it to be discovered.
	if stagehand.Config.Overridden()[strings.ToLower(key)] {
		fmt.Fprintf(out, "note: a flag overrides %s for this invocation, so the stored value is not in effect here\n", key)
	}
	return nil
}

func runConfigUnset(cmd *cobra.Command, args []string) error {
	ctx := context.Background()
	stagehand, err := openForConfigWrite(ctx)
	if err != nil {
		return storeError(err)
	}
	defer stagehand.Close()

	key := args[0]
	if err := stagehand.Settings.Unset(ctx, key); err != nil {
		return configWriteError(err)
	}
	fmt.Fprintf(cmd.OutOrStdout(), "unset %s\n", key)
	return nil
}

func runConfigExport(cmd *cobra.Command, args []string) error {
	ctx := context.Background()
	stagehand, err := openForConfigWrite(ctx)
	if err != nil {
		return storeError(err)
	}
	defer stagehand.Close()
	out, err := stagehand.Settings.Export(ctx, configFlags.secrets)
	if err != nil {
		return configWriteError(err)
	}
	fmt.Fprint(cmd.OutOrStdout(), out)
	return nil
}

// configWriteError maps a settings failure onto an exit code.
func configWriteError(err error) error {
	switch {
	case errors.Is(err, settings.ErrNotOverridable), errors.Is(err, settings.ErrUnknownKey),
		errors.Is(err, settings.ErrInvalid):
		return exitWith(exitUsage, err)
	case errors.Is(err, settings.ErrNoStore):
		return exitWith(exitNotFound, err)
	default:
		return err
	}
}

// printProvenance writes the key, value and source table.
func printProvenance(cmd *cobra.Command, entries []settings.Entry) {
	w := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 0, 2, ' ', 0)
	defer w.Flush()
	for _, entry := range entries {
		fmt.Fprintf(w, "%s\t%v\t%s\t%s\n", entry.Key, display(entry), entry.Source, annotate(entry))
	}
}

// annotate explains a value whose source alone doesn't account for it.
func annotate(entry settings.Entry) string {
	switch {
	case entry.Shadows != "":
		return fmt.Sprintf("(shadows %s)", entry.Shadows)
	case entry.Masked:
		return "(a stored value is masked)"
	default:
		return ""
	}
}

// redactedEntries prepares entries for machine-readable output, with secrets replaced rather
// than omitted so a caller can still tell a key that is set from one that is empty.
func redactedEntries(entries []settings.Entry) []settings.Entry {
	out := make([]settings.Entry, len(entries))
	for i, entry := range entries {
		out[i] = redactedEntry(entry)
	}
	return out
}

func redactedEntry(entry settings.Entry) settings.Entry {
	entry.Value = display(entry)
	return entry
}

// display returns the value to print for a resolved key.
func display(entry settings.Entry) any {
	if entry.Secret {
		return redacted
	}
	return entry.Value
}

// displayValue keeps a secret out of the terminal when echoing back what was stored.
func displayValue(loader *config.Loader, key, value string) string {
	if loader.IsSensitive(key) {
		return redacted
	}
	return value
}

// equalKey compares configuration keys, which are case-insensitive.
func equalKey(a, b string) bool {
	return strings.EqualFold(a, b)
}

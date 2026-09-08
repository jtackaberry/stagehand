package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"time"

	"github.com/spf13/cobra"

	"go.urandom.ca/stagehand/internal/config"
	"go.urandom.ca/stagehand/internal/store"
	"go.urandom.ca/stagehand/internal/store/sqlite"
)

var (
	dbCmd = &cobra.Command{
		Use:   "db",
		Short: "Inspect and maintain the database",
	}

	dbStatusCmd = &cobra.Command{
		Use:   "status",
		Short: "Report the database's identity, schema version, and contents",
		Long: "Reports on the database without modifying it, including when its schema is a " +
			"version this build cannot migrate. Fails if there is no database yet.",
		Args: cobra.NoArgs,
		RunE: runDBStatus,
	}

	dbMigrateCmd = &cobra.Command{
		Use:   "migrate",
		Short: "Create the database if absent and apply pending migrations",
		Long: "Migrations normally run when the server starts. This applies them without " +
			"starting it, which is what you want in a deployment step or when the schema " +
			"change should happen at a moment of your choosing.",
		Args: cobra.NoArgs,
		RunE: runDBMigrate,
	}

	dbBackupCmd = &cobra.Command{
		Use:   "backup",
		Short: "Write a consistent snapshot of the database",
		Args:  cobra.NoArgs,
		RunE:  runDBBackup,
	}

	dbFlags struct {
		output string
	}
)

func init() {
	dbBackupCmd.Flags().StringVarP(&dbFlags.output, "output", "o", "",
		`where to write the snapshot (default: a timestamped file beside the database)`)
	dbCmd.AddCommand(dbStatusCmd, dbMigrateCmd, dbBackupCmd)
	rootCmd.AddCommand(dbCmd)
}

// openStore opens the configured backend.
//
// TODO: this is the only place outside internal/app that should ever import a concrete
// backend, and once app exists this moves there so backend selection happens in one place.
func openStore(opts store.OpenOptions) (store.Store, error) {
	cfg := config.Global.Get().Database
	switch cfg.Type {
	case "sqlite":
		return sqlite.Open(sqlite.Options{Path: cfg.SQLite.Path, OpenOptions: opts})
	case "postgres":
		return nil, fmt.Errorf("%w: postgres is not implemented yet", store.ErrUnsupportedBackend)
	default:
		return nil, fmt.Errorf("%w: %q", store.ErrUnsupportedBackend, cfg.Type)
	}
}

// storeError maps store failures onto the exit codes a script can branch on.
func storeError(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, store.ErrLocked):
		return exitWith(exitLocked, err)
	case errors.Is(err, store.ErrNotInitialized):
		return exitWith(exitNotFound, err)
	default:
		return err
	}
}

func runDBStatus(cmd *cobra.Command, args []string) error {
	// No Migrate: status reports on what's there rather than bringing it into being, so a
	// mistyped --db can't leave a stray database behind.
	st, err := openStore(store.OpenOptions{})
	if err != nil {
		return storeError(err)
	}
	defer st.Close()

	info, err := st.Status(context.Background())
	if err != nil {
		return err
	}
	if rootFlags.json {
		return printJSON(info)
	}
	printStatus(cmd, info)
	return nil
}

func runDBMigrate(cmd *cobra.Command, args []string) error {
	// Exclusive: a schema change must not race the daemon.
	st, err := openStore(store.OpenOptions{Migrate: true, Exclusive: true})
	if err != nil {
		return storeError(err)
	}
	defer st.Close()

	info, err := st.Status(context.Background())
	if err != nil {
		return err
	}
	if rootFlags.json {
		return printJSON(info)
	}
	fmt.Fprintf(stdout(cmd), "schema is at version %d of %d\n", info.SchemaVersion, info.LatestVersion)
	return nil
}

func runDBBackup(cmd *cobra.Command, args []string) error {
	st, err := openStore(store.OpenOptions{})
	if err != nil {
		return storeError(err)
	}
	defer st.Close()

	backupper, ok := st.(store.Backupper)
	if !ok {
		// Capability-based rather than a method every backend must implement: a
		// PostgreSQL database is the operator's to back up, and a method that always
		// failed would be worse than its absence.
		return fmt.Errorf("this backend has no application-level backup, use the database's own tooling")
	}

	path := dbFlags.output
	if path == "" {
		info, err := st.Status(context.Background())
		if err != nil {
			return err
		}
		path = fmt.Sprintf("%s.%s.bak", info.Location, time.Now().UTC().Format("20060102T150405Z"))
	}
	if err := backupper.Backup(context.Background(), path); err != nil {
		return err
	}

	if rootFlags.json {
		return printJSON(map[string]any{"backup": path})
	}
	fmt.Fprintf(stdout(cmd), "wrote %s\n", path)
	return nil
}

// stdout is where data goes. Cobra's own Print helpers write to stderr, which is right for
// diagnostics and wrong for anything a caller might pipe into jq.
func stdout(cmd *cobra.Command) io.Writer {
	return cmd.OutOrStdout()
}

func printStatus(cmd *cobra.Command, info *store.Info) {
	out := stdout(cmd)
	identity := info.Identity
	if identity == "" {
		identity = "unrecognized"
	}
	schema := fmt.Sprintf("%d (latest %d)", info.SchemaVersion, info.LatestVersion)
	if info.SchemaVersion < info.LatestVersion {
		schema += " -- migration pending"
	} else if info.SchemaVersion > info.LatestVersion {
		schema += " -- newer than this build"
	}

	fmt.Fprintf(out, "%-16s %s\n", "backend", info.Backend)
	fmt.Fprintf(out, "%-16s %s\n", "location", info.Location)
	fmt.Fprintf(out, "%-16s %s\n", "identity", identity)
	fmt.Fprintf(out, "%-16s %s\n", "schema", schema)
	if info.SizeBytes != nil {
		fmt.Fprintf(out, "%-16s %d\n", "size", *info.SizeBytes)
	}

	for _, key := range sortedKeys(info.Details) {
		fmt.Fprintf(out, "%-16s %v\n", key, info.Details[key])
	}
	fmt.Fprintf(out, "\n%-24s %s\n", "TABLE", "ROWS")
	for _, table := range sortedKeys(info.RowCounts) {
		fmt.Fprintf(out, "%-24s %d\n", table, info.RowCounts[table])
	}
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

// printJSON writes machine-readable output to stdout, keeping it separate from the progress
// and logging that go to stderr.
func printJSON(v any) error {
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

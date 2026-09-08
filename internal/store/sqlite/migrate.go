package sqlite

import (
	"context"
	"database/sql"
	"embed"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"go.urandom.ca/stagehand/internal/log"
	"go.urandom.ca/stagehand/internal/store"
)

//go:embed migrations/*.sql
var migrationFS embed.FS

// snapshotsKept is how many pre-migration snapshots survive. Enough to undo a bad upgrade,
// few enough not to fill a disk with copies of a database.
const snapshotsKept = 3

// noForeignKeysDirective opts a migration out of foreign key enforcement while it runs.
//
// This exists for the twelve-step table rebuild procedure, which requires foreign keys to be
// off, and PRAGMA foreign_keys is a no-op inside a transaction. So the toggle has to happen
// outside the transaction boundary, which the runner can only know to do if the migration
// says so. Nothing needs it yet, but discovering the limitation midway through writing a
// migration is a bad time to find out.
const noForeignKeysDirective = "-- stagehand:foreign_keys=off"

var migrationName = regexp.MustCompile(`^(\d+)_(.+)\.sql$`)

type migration struct {
	version int
	name    string
	sql     string
	// noForeignKeys asks the runner to disable foreign keys around this migration.
	noForeignKeys bool
}

// loadMigrations reads and orders the embedded migrations, rejecting anything malformed.
// Numbering must be gapless and unique, because a gap means a file was lost and a duplicate
// means two were written against the same version.
func loadMigrations() ([]migration, error) {
	entries, err := fs.ReadDir(migrationFS, "migrations")
	if err != nil {
		return nil, fmt.Errorf("reading migrations: %w", err)
	}

	var migrations []migration
	for _, entry := range entries {
		match := migrationName.FindStringSubmatch(entry.Name())
		if match == nil {
			return nil, fmt.Errorf("migration %q is not named NNNN_description.sql", entry.Name())
		}
		version, err := strconv.Atoi(match[1])
		if err != nil {
			return nil, fmt.Errorf("migration %q has an unparseable version: %w", entry.Name(), err)
		}
		if version < 1 {
			return nil, fmt.Errorf("migration %q must be numbered from 1", entry.Name())
		}
		body, err := fs.ReadFile(migrationFS, "migrations/"+entry.Name())
		if err != nil {
			return nil, fmt.Errorf("reading migration %q: %w", entry.Name(), err)
		}
		migrations = append(migrations, migration{
			version:       version,
			name:          match[2],
			sql:           string(body),
			noForeignKeys: strings.Contains(string(body), noForeignKeysDirective),
		})
	}

	slices.SortFunc(migrations, func(a, b migration) int { return a.version - b.version })
	for i, m := range migrations {
		if m.version != i+1 {
			return nil, fmt.Errorf("migrations must be numbered consecutively from 1, found %04d where %04d was expected",
				m.version, i+1)
		}
	}
	return migrations, nil
}

// latestVersion is the highest schema version this binary can produce.
func latestVersion() (int, error) {
	migrations, err := loadMigrations()
	if err != nil {
		return 0, err
	}
	if len(migrations) == 0 {
		return 0, nil
	}
	return migrations[len(migrations)-1].version, nil
}

// schemaVersion reads the on-disk schema version.
//
// PRAGMA user_version is a 4-byte integer in the file header that SQLite itself never
// interprets, and writing it participates in the surrounding transaction like any other page
// write. That is what makes it usable as a migration marker: the schema change and the
// version bump commit or roll back together.
func schemaVersion(ctx context.Context, q queryer) (int, error) {
	var version int
	if err := q.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return 0, fmt.Errorf("reading user_version: %w", err)
	}
	return version, nil
}

// queryer is the read subset shared by *sql.DB, *sql.Conn and *sql.Tx.
type queryer interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// migrate brings the schema up to the highest embedded version.
//
// Forward-only by design. Down migrations for interesting schema changes are lossy and never
// get tested, so the rollback story is the pre-migration snapshot plus moving a file back.
func (s *Store) migrate(ctx context.Context) error {
	migrations, err := loadMigrations()
	if err != nil {
		return err
	}
	current, err := schemaVersion(ctx, s.writer)
	if err != nil {
		return err
	}
	latest := 0
	if len(migrations) > 0 {
		latest = migrations[len(migrations)-1].version
	}

	if current > latest {
		return fmt.Errorf("%w: schema version %d, but this build only knows %d",
			store.ErrSchemaNewer, current, latest)
	}

	pending := make([]migration, 0, len(migrations))
	for _, m := range migrations {
		if m.version > current {
			pending = append(pending, m)
		}
	}
	if len(pending) == 0 {
		log.Debug("schema is up to date", "version", current)
		return nil
	}

	// A fresh database has nothing to lose, so only snapshot when there's existing data.
	if current > 0 {
		if err := s.snapshot(ctx, current); err != nil {
			return err
		}
	}

	for _, m := range pending {
		log.Info("applying migration", "version", m.version, "name", m.name)
		if err := s.apply(ctx, m); err != nil {
			return fmt.Errorf("migration %04d_%s failed: %w", m.version, m.name, err)
		}
	}
	log.Info("schema migrated", "from", current, "to", latest)
	return nil
}

// apply runs one migration and bumps the version in the same transaction, so a failure
// leaves neither the schema change nor the version behind.
func (s *Store) apply(ctx context.Context, m migration) error {
	// Everything happens on one pinned connection. The foreign key pragma is per-connection
	// and would otherwise be applied to a connection other than the one running the
	// transaction.
	conn, err := s.writer.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()

	if m.noForeignKeys {
		if _, err := conn.ExecContext(ctx, "PRAGMA foreign_keys = OFF"); err != nil {
			return fmt.Errorf("disabling foreign keys: %w", err)
		}
		// Restore it even on the failure path, since this connection returns to the pool.
		defer func() {
			if _, err := conn.ExecContext(ctx, "PRAGMA foreign_keys = ON"); err != nil {
				log.Error("could not re-enable foreign keys", "err", err)
			}
		}()
	}

	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if _, err := tx.ExecContext(ctx, m.sql); err != nil {
		return err
	}
	// PRAGMA doesn't accept a bound parameter, and the value is an int we produced.
	if _, err := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", m.version)); err != nil {
		return fmt.Errorf("setting user_version: %w", err)
	}
	return tx.Commit()
}

// snapshot copies the database aside before it is modified. Restoring is "stop the daemon,
// move the file back", which is a genuinely good rollback story for a single-file database.
func (s *Store) snapshot(ctx context.Context, fromVersion int) error {
	path := fmt.Sprintf("%s.pre-%04d.bak", s.path, fromVersion)
	// Replacing an existing snapshot from a previous failed attempt is fine, but VACUUM INTO
	// refuses to overwrite, so clear the way first.
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("clearing stale snapshot %s: %w", path, err)
	}
	if err := s.Backup(ctx, path); err != nil {
		return fmt.Errorf("snapshotting before migration: %w", err)
	}
	log.Info("snapshot taken before migrating", "path", path)
	s.pruneSnapshots()
	return nil
}

// pruneSnapshots keeps the most recent snapshotsKept files and removes the rest. Failures
// are logged rather than returned: we are about to migrate, and a full snapshot directory is
// not a reason to refuse.
func (s *Store) pruneSnapshots() {
	matches, err := filepath.Glob(s.path + ".pre-*.bak")
	if err != nil || len(matches) <= snapshotsKept {
		return
	}
	// The version number is zero-padded, so lexical order is version order.
	slices.Sort(matches)
	for _, path := range matches[:len(matches)-snapshotsKept] {
		if err := os.Remove(path); err != nil {
			log.Warn("could not prune old snapshot", "path", path, "err", err)
			continue
		}
		log.Debug("pruned old snapshot", "path", path)
	}
}

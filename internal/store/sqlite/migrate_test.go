package sqlite

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"go.urandom.ca/stagehand/internal/store"
)

func openTestStore(t *testing.T) *Store {
	t.Helper()
	st, err := Open(Options{
		Path:        filepath.Join(t.TempDir(), "tv.db"),
		OpenOptions: store.OpenOptions{Migrate: true},
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { st.Close() })
	return st
}

// A runner that has only ever applied 0001 to an empty file has never done the thing it
// exists for. These exercise the second-and-later path directly with migrations of their own,
// since a fake file added to the embedded set would ship in the binary.
func TestApplyMigration(t *testing.T) {
	t.Parallel()
	st := openTestStore(t)
	ctx := context.Background()

	if err := st.apply(ctx, migration{
		version: 2,
		name:    "synthetic",
		sql:     `CREATE TABLE widgets (id INTEGER PRIMARY KEY, label TEXT NOT NULL);`,
	}); err != nil {
		t.Fatalf("apply: %v", err)
	}

	version, err := schemaVersion(ctx, st.writer)
	if err != nil {
		t.Fatal(err)
	}
	if version != 2 {
		t.Errorf("user_version = %d, want 2", version)
	}
	if _, err := st.writer.ExecContext(ctx, `INSERT INTO widgets (label) VALUES ('x')`); err != nil {
		t.Errorf("migration did not take effect: %v", err)
	}
}

// The version bump lives inside the migration's transaction, so a failure must leave neither
// the schema change nor the version behind. Getting this wrong strands a database at a
// version whose schema was never fully applied.
func TestFailedMigrationRollsBack(t *testing.T) {
	t.Parallel()
	st := openTestStore(t)
	ctx := context.Background()

	before, err := schemaVersion(ctx, st.writer)
	if err != nil {
		t.Fatal(err)
	}

	err = st.apply(ctx, migration{
		version: 2,
		name:    "half_broken",
		sql: `CREATE TABLE good (id INTEGER PRIMARY KEY);
		      CREATE TABLE bad (id INTEGER PRIMARY KEY, oops NOT A REAL TYPE);`,
	})
	if err == nil {
		t.Fatal("apply accepted invalid SQL")
	}

	after, err := schemaVersion(ctx, st.writer)
	if err != nil {
		t.Fatal(err)
	}
	if after != before {
		t.Errorf("user_version = %d after a failed migration, want %d", after, before)
	}
	// The statement before the failure must be gone too, not just the version.
	var count int
	err = st.writer.QueryRowContext(ctx,
		`SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = 'good'`).Scan(&count)
	if err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Error("a table created before the failing statement survived the rollback")
	}
}

// Foreign keys have to be toggled outside the transaction, because the pragma is a no-op
// inside one. Nothing needs it yet, which is exactly why it's worth testing now rather than
// discovering it midway through writing the migration that does.
func TestMigrationCanDisableForeignKeys(t *testing.T) {
	t.Parallel()
	st := openTestStore(t)
	ctx := context.Background()

	// Inserting a child row with no parent only succeeds if enforcement is off.
	err := st.apply(ctx, migration{
		version:       2,
		name:          "rebuild",
		noForeignKeys: true,
		sql: `CREATE TABLE parent (id INTEGER PRIMARY KEY);
		      CREATE TABLE child (id INTEGER PRIMARY KEY, pid INTEGER NOT NULL REFERENCES parent(id));
		      INSERT INTO child (id, pid) VALUES (1, 999);`,
	})
	if err != nil {
		t.Fatalf("apply with foreign keys disabled: %v", err)
	}

	// And enforcement must be back on afterwards, on the pooled connection we just used.
	var enabled int
	if err := st.writer.QueryRowContext(ctx, "PRAGMA foreign_keys").Scan(&enabled); err != nil {
		t.Fatal(err)
	}
	if enabled != 1 {
		t.Error("foreign keys were left disabled after the migration")
	}
	if _, err := st.writer.ExecContext(ctx, `INSERT INTO child (id, pid) VALUES (2, 998)`); err == nil {
		t.Error("foreign keys are not being enforced after the migration")
	}
}

// The directive is what the runner keys on, so its absence and presence both matter.
func TestForeignKeyDirectiveDetection(t *testing.T) {
	t.Parallel()
	migrations, err := loadMigrations()
	if err != nil {
		t.Fatalf("loadMigrations: %v", err)
	}
	if len(migrations) == 0 {
		t.Fatal("no embedded migrations")
	}
	if migrations[0].version != 1 || migrations[0].name != "initial" {
		t.Errorf("first migration = %04d_%s, want 0001_initial", migrations[0].version, migrations[0].name)
	}
	for _, m := range migrations {
		if m.noForeignKeys {
			t.Errorf("migration %04d_%s disables foreign keys, which nothing should need yet",
				m.version, m.name)
		}
	}
	if !strings.Contains(noForeignKeysDirective, "foreign_keys") {
		t.Error("the directive no longer mentions the pragma it controls")
	}
}

// Migrating an existing database snapshots it first, because that snapshot is the entire
// rollback story for a forward-only scheme.
func TestSnapshotBeforeMigrating(t *testing.T) {
	t.Parallel()
	st := openTestStore(t)
	ctx := context.Background()

	// A fresh database has nothing worth saving, so 0001 must not have left one.
	stale, _ := filepath.Glob(st.path + ".pre-*.bak")
	if len(stale) != 0 {
		t.Errorf("initial migration took a snapshot of an empty database: %v", stale)
	}

	if err := st.snapshot(ctx, 1); err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	snapshots, err := filepath.Glob(st.path + ".pre-*.bak")
	if err != nil || len(snapshots) != 1 {
		t.Fatalf("snapshots = %v (err %v), want one", snapshots, err)
	}
	if filepath.Base(snapshots[0]) != "tv.db.pre-0001.bak" {
		t.Errorf("snapshot name = %s, want tv.db.pre-0001.bak", filepath.Base(snapshots[0]))
	}

	// Retaking it must replace the previous attempt rather than failing on an existing file.
	if err := st.snapshot(ctx, 1); err != nil {
		t.Errorf("retaking a snapshot: %v", err)
	}
}

// Old snapshots are pruned so a long-lived install doesn't accumulate copies of its own
// database indefinitely.
func TestSnapshotPruning(t *testing.T) {
	t.Parallel()
	st := openTestStore(t)
	ctx := context.Background()

	for version := 1; version <= snapshotsKept+2; version++ {
		if err := st.snapshot(ctx, version); err != nil {
			t.Fatalf("snapshot %d: %v", version, err)
		}
	}
	snapshots, err := filepath.Glob(st.path + ".pre-*.bak")
	if err != nil {
		t.Fatal(err)
	}
	if len(snapshots) != snapshotsKept {
		t.Errorf("kept %d snapshots, want %d: %v", len(snapshots), snapshotsKept, snapshots)
	}
	// The newest must be the ones that survive. Zero padding is what makes lexical order
	// match version order, so this also guards the padding.
	for _, snapshot := range snapshots {
		if strings.Contains(snapshot, ".pre-0001.") || strings.Contains(snapshot, ".pre-0002.") {
			t.Errorf("pruning kept an older snapshot and discarded a newer one: %v", snapshots)
			break
		}
	}
}

// A series' quality becomes the resolutions it named, Any becomes all three, and every series
// accepts every dynamic range, since nothing filtered on it before.
func TestMigrateQualityToResolutions(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := &Store{path: filepath.Join(t.TempDir(), "tv.db")}
	if err := s.openPools(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	migrations, err := loadMigrations()
	if err != nil {
		t.Fatal(err)
	}
	apply := func(keep func(v int) bool) {
		for _, m := range migrations {
			if keep(m.version) {
				if err := s.apply(ctx, m); err != nil {
					t.Fatalf("%04d: %v", m.version, err)
				}
			}
		}
	}
	apply(func(v int) bool { return v < 7 })
	want := map[string]string{"UHD": "UHD", "HD": "HD", "SD": "SD", "Any": "UHD,HD,SD"}
	for quality := range want {
		if _, err := s.writer.ExecContext(ctx, `INSERT INTO series (preferred, quality, path, name, added_at)
			VALUES ('a', ?, ?, ?, '2026-01-01T00:00:00Z')`, quality, quality, quality); err != nil {
			t.Fatal(err)
		}
	}
	apply(func(v int) bool { return v == 7 })

	all, err := s.ListSeries(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != len(want) {
		t.Fatalf("%d series after migrating, want %d", len(all), len(want))
	}
	for _, sr := range all {
		if got := sr.Resolutions.String(); got != want[sr.Name] {
			t.Errorf("quality %s became resolutions %s, want %s", sr.Name, got, want[sr.Name])
		}
		if got := sr.DynamicRange.String(); got != "DV,HDR10+,HDR,SDR" {
			t.Errorf("quality %s has dynamic range %s, want all four", sr.Name, got)
		}
	}
}

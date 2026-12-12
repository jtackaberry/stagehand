// Package store_test holds the contract tests for the store interface.
//
// An external test package on purpose. The concrete backend imports store, so an internal
// test file that imported the backend would close a cycle, and going through store.Store
// keeps these tests honest: they can only use what the contract promises. When a second
// backend arrives, this file is what tells it what correct means.
package store_test

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	_ "modernc.org/sqlite"

	"go.urandom.ca/stagehand/internal/store"
	"go.urandom.ca/stagehand/internal/store/sqlite"
)

// backendFunc opens a fresh store of one backend.
type backendFunc = func(t *testing.T, opts store.OpenOptions) (store.Store, error)

// backends lists every implementation the contract applies to. A second entry here is all a
// new backend should need to be held to the same promises.
var backends = map[string]backendFunc{
	"sqlite": func(t *testing.T, opts store.OpenOptions) (store.Store, error) {
		return sqlite.Open(sqlite.Options{
			Path:        filepath.Join(t.TempDir(), "tv.db"),
			OpenOptions: opts,
		})
	},
}

// open creates a migrated store and closes it when the test ends.
func open(t *testing.T, name string, new backendFunc) store.Store {
	t.Helper()
	st, err := new(t, store.OpenOptions{Migrate: true})
	if err != nil {
		t.Fatalf("%s: Open: %v", name, err)
	}
	t.Cleanup(func() { st.Close() })
	return st
}

func TestContract(t *testing.T) {
	t.Parallel()
	for name, new := range backends {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			t.Run("settings", func(t *testing.T) { testSettings(t, name, new) })
			t.Run("status", func(t *testing.T) { testStatus(t, name, new) })
			t.Run("close", func(t *testing.T) { testClose(t, name, new) })
			t.Run("series refresh", func(t *testing.T) { testSeriesRefresh(t, name, new) })
			t.Run("series audio", func(t *testing.T) { testSeriesAudio(t, name, new) })
			t.Run("series alt titles", func(t *testing.T) { testSeriesAltTitles(t, name, new) })
			t.Run("series orderings", func(t *testing.T) { testSeriesOrderings(t, name, new) })
			t.Run("series episode counts", func(t *testing.T) { testSeriesEpisodeCounts(t, name, new) })
			t.Run("refresh refusals", func(t *testing.T) { testRefreshRefusals(t, name, new) })
			t.Run("path in use", func(t *testing.T) { testPathInUse(t, name, new) })
			t.Run("provider repoint refused", func(t *testing.T) { testProviderRepointRefused(t, name, new) })
			t.Run("converged orphan releases ids", func(t *testing.T) { testConvergedOrphanReleasesIDs(t, name, new) })
			t.Run("candidate refresh", func(t *testing.T) { testCandidateRefresh(t, name, new) })
			t.Run("candidate selection", func(t *testing.T) { testCandidateSelection(t, name, new) })
			t.Run("claim concurrency", func(t *testing.T) { testClaimConcurrency(t, name, new) })
			t.Run("claim siblings", func(t *testing.T) { testClaimSiblings(t, name, new) })
			t.Run("claim lease", func(t *testing.T) { testClaimLease(t, name, new) })
			t.Run("claim keeps shared partial", func(t *testing.T) { testClaimKeepsSharedPartial(t, name, new) })
			t.Run("stale multi-episode claim", func(t *testing.T) { testStaleMultiClaim(t, name, new) })
			t.Run("remove series under a claim", func(t *testing.T) { testRemoveSeriesUnderClaim(t, name, new) })
			t.Run("series images", func(t *testing.T) { testSeriesImages(t, name, new) })
			t.Run("queue", func(t *testing.T) { testQueue(t, name, new) })
			t.Run("choose candidate", func(t *testing.T) { testChooseCandidate(t, name, new) })
			t.Run("possible matches", func(t *testing.T) { testPossibleMatches(t, name, new) })
			t.Run("possible match cap", func(t *testing.T) { testPossibleCap(t, name, new) })
		})
	}
}

func testSettings(t *testing.T, name string, new backendFunc) {
	st := open(t, name, new)
	ctx := context.Background()

	// An absent key is not an error. The bool is what distinguishes it from a stored null,
	// which a nil value alone could not.
	if _, ok, err := st.Setting(ctx, "misc.language"); err != nil || ok {
		t.Fatalf("Setting on empty store = (ok %v, err %v), want (false, nil)", ok, err)
	}

	if err := st.SetSetting(ctx, "misc.language", json.RawMessage(`"fr"`)); err != nil {
		t.Fatalf("SetSetting: %v", err)
	}
	value, ok, err := st.Setting(ctx, "misc.language")
	if err != nil || !ok {
		t.Fatalf("Setting = (ok %v, err %v), want (true, nil)", ok, err)
	}
	if string(value) != `"fr"` {
		t.Errorf("value = %s, want \"fr\"", value)
	}

	// Writing the same key again replaces rather than duplicating or failing.
	if err := st.SetSetting(ctx, "misc.language", json.RawMessage(`"de"`)); err != nil {
		t.Fatalf("SetSetting replace: %v", err)
	}
	// A stored null is a real value and must read back as present.
	if err := st.SetSetting(ctx, "misc.tvdir", json.RawMessage(`null`)); err != nil {
		t.Fatalf("SetSetting null: %v", err)
	}
	if _, ok, err := st.Setting(ctx, "misc.tvdir"); err != nil || !ok {
		t.Errorf("Setting for stored null = (ok %v, err %v), want (true, nil)", ok, err)
	}

	all, err := st.Settings(ctx)
	if err != nil {
		t.Fatalf("Settings: %v", err)
	}
	if len(all) != 2 || string(all["misc.language"]) != `"de"` {
		t.Errorf("Settings = %v, want misc.language=\"de\" and misc.tvdir", all)
	}

	if err := st.DeleteSetting(ctx, "misc.language"); err != nil {
		t.Fatalf("DeleteSetting: %v", err)
	}
	if _, ok, _ := st.Setting(ctx, "misc.language"); ok {
		t.Error("setting still present after delete")
	}
	// Deleting what isn't there is what the caller asked for, so it isn't an error.
	if err := st.DeleteSetting(ctx, "misc.language"); err != nil {
		t.Errorf("DeleteSetting on absent key: %v", err)
	}

	// Malformed JSON must be refused on write, or every later reader of that key breaks.
	if err := st.SetSetting(ctx, "misc.broken", json.RawMessage(`{not json`)); err == nil {
		t.Error("SetSetting accepted invalid JSON")
	}
}

func testStatus(t *testing.T, name string, new backendFunc) {
	st := open(t, name, new)
	ctx := context.Background()

	info, err := st.Status(ctx)
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if info.Backend == "" {
		t.Error("Backend is empty")
	}
	if info.Identity != "stagehand" {
		t.Errorf("Identity = %q, want stagehand", info.Identity)
	}
	// A freshly migrated database is at the latest version by definition.
	if info.SchemaVersion != info.LatestVersion {
		t.Errorf("SchemaVersion %d != LatestVersion %d after migrating",
			info.SchemaVersion, info.LatestVersion)
	}
	if info.SchemaVersion < 1 {
		t.Errorf("SchemaVersion = %d, want at least 1", info.SchemaVersion)
	}
	// The tables the schema declares must be reported, with the settings table among them.
	if _, ok := info.RowCounts["settings"]; !ok {
		t.Errorf("RowCounts has no settings entry: %v", info.RowCounts)
	}
	for _, table := range []string{"series", "episodes", "episode_candidates", "provider_state"} {
		if _, ok := info.RowCounts[table]; !ok {
			t.Errorf("RowCounts is missing %s", table)
		}
	}

	// Counts must reflect reality, not just exist.
	if err := st.SetSetting(ctx, "misc.language", json.RawMessage(`"fr"`)); err != nil {
		t.Fatal(err)
	}
	info, err = st.Status(ctx)
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if info.RowCounts["settings"] != 1 {
		t.Errorf("settings row count = %d, want 1", info.RowCounts["settings"])
	}

	// Status must not migrate or otherwise write, so calling it twice changes nothing.
	before := info.SchemaVersion
	if info2, err := st.Status(ctx); err != nil || info2.SchemaVersion != before {
		t.Errorf("Status is not idempotent: %v, %v", info2, err)
	}
}

func testClose(t *testing.T, name string, new backendFunc) {
	st, err := new(t, store.OpenOptions{Migrate: true})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	// Using a closed store must fail rather than panic or silently succeed.
	if _, err := st.Status(context.Background()); err == nil {
		t.Error("Status succeeded on a closed store")
	}
	// Close must be safe to call again, so cleanup paths don't need to track state.
	if err := st.Close(); err != nil {
		t.Errorf("second Close: %v", err)
	}
}

// Everything below is SQLite-specific behaviour reached through the contract: identity
// checks, the process lock, and backup. A second backend would express these differently,
// which is why they sit outside TestContract.

func TestRejectsForeignDatabase(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, path string)
	}{
		{
			// An application that sets its own id. Caught by comparing ids.
			name: "foreign application id",
			setup: func(t *testing.T, path string) {
				exec(t, path, "PRAGMA application_id = 305419896", "CREATE TABLE other (x INTEGER)")
			},
		},
		{
			// The case that actually happens. Most SQLite files leave application_id at 0,
			// so rejecting only foreign ids would catch almost nothing.
			name: "no application id but has tables",
			setup: func(t *testing.T, path string) {
				exec(t, path, "CREATE TABLE bookmarks (url TEXT)")
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(dir, tc.name+".db")
			tc.setup(t, path)
			before := hashFile(t, path)

			st, err := sqlite.Open(sqlite.Options{Path: path, OpenOptions: store.OpenOptions{Migrate: true}})
			if err == nil {
				st.Close()
				t.Fatal("Open accepted a database that isn't ours")
			}
			if !errors.Is(err, store.ErrNotStagehand) {
				t.Errorf("error = %v, want ErrNotStagehand", err)
			}
			// Refusing is only useful if it also leaves the file alone.
			if after := hashFile(t, path); after != before {
				t.Error("Open modified a database it rejected")
			}
		})
	}
}

func TestRejectsNewerSchema(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "tv.db")

	st, err := sqlite.Open(sqlite.Options{Path: path, OpenOptions: store.OpenOptions{Migrate: true}})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	info, err := st.Status(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	st.Close()

	// Pretend a future release has been here.
	exec(t, path, fmt.Sprintf("PRAGMA user_version = %d", info.LatestVersion+5))
	before := hashFile(t, path)

	st, err = sqlite.Open(sqlite.Options{Path: path, OpenOptions: store.OpenOptions{Migrate: true}})
	if err == nil {
		st.Close()
		t.Fatal("Open accepted a schema from the future")
	}
	if !errors.Is(err, store.ErrSchemaNewer) {
		t.Errorf("error = %v, want ErrSchemaNewer", err)
	}
	if after := hashFile(t, path); after != before {
		t.Error("Open modified a database whose schema it refused")
	}

	// Inspecting it must still work, which is the whole point of Status not migrating.
	st, err = sqlite.Open(sqlite.Options{Path: path})
	if err != nil {
		t.Fatalf("Open without migrating a future schema: %v", err)
	}
	defer st.Close()
	info, err = st.Status(context.Background())
	if err != nil {
		t.Fatalf("Status on a future schema: %v", err)
	}
	if info.SchemaVersion <= info.LatestVersion {
		t.Errorf("SchemaVersion %d should exceed LatestVersion %d", info.SchemaVersion, info.LatestVersion)
	}
}

func TestNotInitialized(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "absent.db")

	// Without Migrate, a missing database is reported rather than created. A command that
	// only inspects must not bring a database into being from a mistyped path.
	st, err := sqlite.Open(sqlite.Options{Path: path})
	if err == nil {
		st.Close()
		t.Fatal("Open created a database without being asked to")
	}
	if !errors.Is(err, store.ErrNotInitialized) {
		t.Errorf("error = %v, want ErrNotInitialized", err)
	}
	if exists, _ := fileExists(path); exists {
		t.Error("Open left a file behind")
	}
}

func TestExclusiveLock(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "tv.db")

	first, err := sqlite.Open(sqlite.Options{
		Path:        path,
		OpenOptions: store.OpenOptions{Migrate: true, Exclusive: true},
	})
	if err != nil {
		t.Fatalf("first exclusive Open: %v", err)
	}

	second, err := sqlite.Open(sqlite.Options{
		Path:        path,
		OpenOptions: store.OpenOptions{Migrate: true, Exclusive: true},
	})
	if err == nil {
		second.Close()
		first.Close()
		t.Fatal("second exclusive Open succeeded while the lock was held")
	}
	if !errors.Is(err, store.ErrLocked) {
		t.Fatalf("error = %v, want ErrLocked", err)
	}
	// The message has to name the holder, or the user has no way to find it.
	var locked *store.LockedError
	if !errors.As(err, &locked) {
		t.Fatalf("error %v does not carry a PID", err)
	}
	if locked.PID != os.Getpid() {
		t.Errorf("PID = %d, want %d", locked.PID, os.Getpid())
	}

	// Non-exclusive access continues to work while the lock is held. That is what lets the
	// CLI inspect and change things alongside a running daemon.
	reader, err := sqlite.Open(sqlite.Options{Path: path})
	if err != nil {
		t.Fatalf("non-exclusive Open while locked: %v", err)
	}
	if _, err := reader.Status(context.Background()); err != nil {
		t.Errorf("Status while locked: %v", err)
	}
	reader.Close()

	// Closing releases it, so the next exclusive open succeeds.
	first.Close()
	third, err := sqlite.Open(sqlite.Options{
		Path:        path,
		OpenOptions: store.OpenOptions{Migrate: true, Exclusive: true},
	})
	if err != nil {
		t.Fatalf("exclusive Open after release: %v", err)
	}
	third.Close()
}

func TestBackupIsRestorable(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "tv.db")

	st, err := sqlite.Open(sqlite.Options{Path: path, OpenOptions: store.OpenOptions{Migrate: true}})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	ctx := context.Background()
	if err := st.SetSetting(ctx, "misc.language", json.RawMessage(`"fr"`)); err != nil {
		t.Fatal(err)
	}

	backupper, ok := any(st).(store.Backupper)
	if !ok {
		t.Fatal("sqlite store does not implement store.Backupper")
	}
	backup := filepath.Join(dir, "tv.db.bak")
	if err := backupper.Backup(ctx, backup); err != nil {
		t.Fatalf("Backup: %v", err)
	}
	// Refusing to clobber matters: a backup that silently replaced a good copy with a bad
	// one would be worse than no backup.
	if err := backupper.Backup(ctx, backup); err == nil {
		t.Error("Backup overwrote an existing file")
	}
	st.Close()

	// Restore is "move the file back", so the copy has to be a working database on its own.
	restored, err := sqlite.Open(sqlite.Options{Path: backup})
	if err != nil {
		t.Fatalf("opening the backup: %v", err)
	}
	defer restored.Close()

	value, ok, err := restored.Setting(ctx, "misc.language")
	if err != nil || !ok {
		t.Fatalf("Setting from backup = (ok %v, err %v)", ok, err)
	}
	if string(value) != `"fr"` {
		t.Errorf("restored value = %s, want \"fr\"", value)
	}
	info, err := restored.Status(ctx)
	if err != nil {
		t.Fatalf("Status on backup: %v", err)
	}
	if info.Identity != "stagehand" {
		t.Errorf("restored Identity = %q, want stagehand", info.Identity)
	}
}

// exec runs statements against a database file directly, for setting up states the store
// itself would refuse to create.
func exec(t *testing.T, path string, statements ...string) {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, stmt := range statements {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
}

func hashFile(t *testing.T, path string) string {
	t.Helper()
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:])
}

func fileExists(path string) (bool, error) {
	_, err := os.Stat(path)
	if err == nil {
		return true, nil
	}
	if os.IsNotExist(err) {
		return false, nil
	}
	return false, err
}

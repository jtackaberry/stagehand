// Package store declares the backend-neutral contract for Stagehand's persistent state.
//
// It holds interfaces, shared error values, and plain data types. No SQL, no transactions,
// and no physical types live here, and it must not import its own subpackages: the concrete
// backends depend on this package, not the other way around. Only the wiring layer imports a
// backend directly.
package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
)

var (
	// ErrNotStagehand means the file exists and is a database, but isn't ours. Continuing
	// would mean running migrations against somebody else's data.
	ErrNotStagehand = errors.New("not a stagehand database")

	// ErrSchemaNewer means the schema is from a future release. Continuing risks writing
	// data the newer version can no longer read.
	ErrSchemaNewer = errors.New("database was created by a newer version of stagehand")

	// ErrLocked means another process holds the exclusive lock. Errors wrapping this one
	// carry the holder's PID, see LockedError.
	ErrLocked = errors.New("database is in use")

	// ErrNotInitialized means there's no database yet. Commands that only inspect report
	// this rather than quietly creating one, because the path may simply be a typo.
	ErrNotInitialized = errors.New("database is not initialized")

	// ErrUnsupportedBackend means database.type names a backend this build can't open.
	ErrUnsupportedBackend = errors.New("unsupported database backend")
)

// LockedError reports which process holds the lock, so the message can name it rather than
// leaving the user to work it out.
type LockedError struct {
	Path string
	PID  int
}

func (e *LockedError) Error() string {
	if e.PID <= 0 {
		return fmt.Sprintf("%s: %s", ErrLocked, e.Path)
	}
	return fmt.Sprintf("%s by pid %d", ErrLocked, e.PID)
}

func (e *LockedError) Unwrap() error { return ErrLocked }

// SettingsStore is the runtime-editable settings table. Values are JSON-encoded scalars or
// arrays, opaque at this layer: interpreting them belongs to whatever owns the key.
type SettingsStore interface {
	Setting(ctx context.Context, key string) (json.RawMessage, bool, error)
	Settings(ctx context.Context) (map[string]json.RawMessage, error)
	SetSetting(ctx context.Context, key string, value json.RawMessage) error
	DeleteSetting(ctx context.Context, key string) error
}

// Store is what the application holds. Coarse domain operations join this interface in the
// phase that first needs them, along with the types they traffic in.
//
// Reads and writes are routed internally. Callers never choose a connection or see a
// transaction.
type Store interface {
	SettingsStore

	// Status describes the database without modifying it.
	Status(ctx context.Context) (*Info, error)

	// Close releases connections and any lock held.
	Close() error
}

// Backupper is implemented by backends that can snapshot themselves. It's a separate
// interface because not every backend can: a PostgreSQL database is the operator's to back
// up, and pretending otherwise would mean a method that always fails.
type Backupper interface {
	// Backup writes a consistent snapshot to path.
	Backup(ctx context.Context, path string) error
}

// Info is a backend-neutral snapshot of a database's identity and contents, so that
// reporting it never has to branch on which backend is in use.
//
// The JSON names are part of the CLI's contract, since --json output is meant to be parsed.
type Info struct {
	// Backend names the implementation, for example "sqlite".
	Backend string `json:"backend"`
	// Location is where the data lives, with any credentials removed.
	Location string `json:"location"`
	// Identity is "stagehand" for a database we recognize as ours, and empty otherwise.
	Identity string `json:"identity"`
	// SchemaVersion is the schema currently on disk. LatestVersion is the highest this
	// binary knows how to apply. Equal means fully migrated.
	SchemaVersion int `json:"schema_version"`
	LatestVersion int `json:"latest_version"`
	// SizeBytes is nil where the backend can't cheaply report a size.
	SizeBytes *int64 `json:"size_bytes"`
	// RowCounts is keyed by table name.
	RowCounts map[string]int64 `json:"row_counts"`
	// Details carries backend-specific facts that don't generalize.
	Details map[string]any `json:"backend_details"`
}

// OpenOptions are the backend-neutral options for opening a store. Deliberately minimal:
// options arrive when something needs them.
type OpenOptions struct {
	// Exclusive takes a process lock, failing with ErrLocked if another process holds it.
	// Only operations that must be singular ask for this.
	Exclusive bool

	// Migrate applies pending migrations, creating the database if absent. Without it, a
	// database that needs migrating is opened as-is and reported by Status.
	Migrate bool
}

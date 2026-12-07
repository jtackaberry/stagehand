// Package sqlite is the SQLite backend for the store contract.
//
// All SQL, transactions, migrations, locking, and physical types live here and nowhere else.
// There is no generic dialect or placeholder abstraction: a second backend would bring its
// own SQL rather than parameterizing this.
//
// The driver is modernc.org/sqlite, reached only through database/sql. That is deliberate.
// It is a mechanical translation of SQLite's own C amalgamation, so the B-tree, planner and
// WAL machinery are the real thing, and it keeps CGO_ENABLED=0 working for cross-compiled
// builds. Avoiding driver-specific APIs keeps switching cost down to an import and a DSN
// tweak, which is most of why the choice is safe.
package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/gofrs/flock"
	_ "modernc.org/sqlite"

	"go.urandom.ca/stagehand/internal/log"
	"go.urandom.ca/stagehand/internal/store"
)

// ApplicationID marks a database as ours. SQLite reserves this 4-byte header field for
// applications and never interprets it. The bytes 0x53 0x54 0x47 0x48 spell "STGH".
const ApplicationID = 0x53544748

// backendName appears in Info and in error messages.
const backendName = "sqlite"

// maxReadConns bounds the reader pool. SQLite reads are microseconds and WAL lets them run
// alongside the writer, so a handful is plenty.
const maxReadConns = 4

// Options configures Open.
type Options struct {
	// Path is the database file.
	Path string
	store.OpenOptions
}

// Store is the SQLite-backed implementation of store.Store.
type Store struct {
	path string

	// SQLite permits exactly one writer at a time. Making that explicit with a single
	// connection turns a runtime SQLITE_BUSY race into an orderly queue, and means the
	// coarse write operations serialize without any application-level locking.
	writer *sql.DB
	reader *sql.DB

	// lock is nil unless the caller asked for exclusivity.
	lock *flock.Flock
}

// dsn builds the connection string. The pragmas ride along as DSN parameters so the driver
// applies them to every connection it opens. Doing it any other way risks a pooled
// connection without them, and foreign_keys in particular is per-connection: forgetting it
// on one connection means foreign keys silently do nothing there.
func dsn(path string) string {
	pragmas := []string{
		"journal_mode(WAL)",   // readers don't block the writer
		"busy_timeout(5000)",  // wait for a lock rather than failing instantly
		"synchronous(NORMAL)", // safe under WAL, much faster than FULL
		"foreign_keys(1)",
	}
	q := url.Values{}
	for _, p := range pragmas {
		q.Add("_pragma", p)
	}
	return "file:" + path + "?" + q.Encode()
}

// Open connects to the database at opts.Path.
//
// The order matters. The lock comes first so a failure to acquire it doesn't leave a new
// database file behind, and the whole decision about whether we may touch this file at all
// is made by probing it read-only, before any connection that could modify it.
func Open(opts Options) (*Store, error) {
	if opts.Path == "" {
		return nil, errors.New("sqlite: no database path configured")
	}
	s := &Store{path: opts.Path}

	if opts.Exclusive {
		if err := s.acquireLock(); err != nil {
			return nil, err
		}
	}

	fresh, err := s.probe(opts.Migrate)
	if err != nil {
		s.releaseLock()
		return nil, err
	}
	if fresh && opts.Migrate {
		if err := os.MkdirAll(filepath.Dir(opts.Path), 0o700); err != nil {
			s.releaseLock()
			return nil, fmt.Errorf("creating database directory: %w", err)
		}
	}

	if err := s.openPools(); err != nil {
		s.releaseLock()
		return nil, err
	}

	ctx := context.Background()
	if fresh && opts.Migrate {
		if err := s.claim(ctx); err != nil {
			s.Close()
			return nil, err
		}
	}
	if opts.Migrate {
		if err := s.migrate(ctx); err != nil {
			s.Close()
			return nil, err
		}
	}

	log.Debug("database opened", "path", opts.Path, "exclusive", opts.Exclusive)
	return s, nil
}

// probe decides whether this file is ours, and reports whether it is brand new.
//
// Everything here happens on a read-only connection, deliberately. The connection the store
// actually uses sets journal_mode=WAL, which is a persistent change to the file header, so
// merely opening a database for use modifies it. Refusing a database we shouldn't touch is
// only meaningful if we haven't already touched it.
func (s *Store) probe(migrating bool) (fresh bool, err error) {
	fi, err := os.Stat(s.path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		if !migrating {
			// Report rather than quietly create one: the path may simply be a typo, and a
			// command that only inspects shouldn't have side effects.
			return false, fmt.Errorf("%w: %s", store.ErrNotInitialized, s.path)
		}
		return true, nil
	case err != nil:
		return false, fmt.Errorf("checking %s: %w", s.path, err)
	case fi.Size() == 0:
		// A zero-byte file is what an interrupted create leaves behind. SQLite treats it as
		// an empty database, and so do we.
		if !migrating {
			return false, fmt.Errorf("%w: %s is empty", store.ErrNotInitialized, s.path)
		}
		return true, nil
	}

	db, err := sql.Open("sqlite", "file:"+s.path+"?mode=ro")
	if err != nil {
		return false, fmt.Errorf("opening %s: %w", s.path, err)
	}
	defer db.Close()

	ctx := context.Background()
	var appID, version int64
	if err := db.QueryRowContext(ctx, "PRAGMA application_id").Scan(&appID); err != nil {
		return false, fmt.Errorf("reading application_id from %s: %w", s.path, err)
	}
	if err := db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return false, fmt.Errorf("reading user_version from %s: %w", s.path, err)
	}

	if appID != 0 && appID != ApplicationID {
		return false, fmt.Errorf("%w: %s has application_id %#08x, expected %#08x",
			store.ErrNotStagehand, s.path, appID, ApplicationID)
	}
	if appID == 0 {
		// The branch that actually matters. An unrelated SQLite file almost always has
		// application_id 0, so rejecting only foreign non-zero ids would catch the small
		// minority of applications that set one and give false comfort about the rest.
		var tables int
		err := db.QueryRowContext(ctx,
			`SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%'`).Scan(&tables)
		if err != nil {
			return false, fmt.Errorf("counting tables in %s: %w", s.path, err)
		}
		if tables > 0 {
			return false, fmt.Errorf("%w: %s contains %d tables but no stagehand application id",
				store.ErrNotStagehand, s.path, tables)
		}
		if !migrating {
			return false, fmt.Errorf("%w: %s is empty", store.ErrNotInitialized, s.path)
		}
		return true, nil
	}

	// Ours. A schema from the future is only fatal if we intend to change it: migrating one
	// would corrupt data a newer release still expects to read. Opening it without migrating
	// is how the version mismatch gets diagnosed in the first place, so that stays allowed.
	if migrating {
		latest, err := latestVersion()
		if err != nil {
			return false, err
		}
		if version > int64(latest) {
			return false, fmt.Errorf("%w: schema version %d, but this build only knows %d",
				store.ErrSchemaNewer, version, latest)
		}
	}
	return false, nil
}

// claim marks a brand new database as ours.
func (s *Store) claim(ctx context.Context) error {
	if _, err := s.writer.ExecContext(ctx, fmt.Sprintf("PRAGMA application_id = %d", ApplicationID)); err != nil {
		return fmt.Errorf("claiming application_id: %w", err)
	}
	log.Debug("initialized new database", "path", s.path)
	return nil
}

func (s *Store) openPools() error {
	// Write transactions take the write lock at BEGIN. A deferred transaction that reads first
	// starts as a reader and upgrades on its first write, and if another process wrote in
	// between, the upgrade fails with SQLITE_BUSY_SNAPSHOT, which busy_timeout doesn't retry.
	// The CLI writes alongside the daemon, so that's a real case rather than a theoretical one.
	writer, err := sql.Open("sqlite", dsn(s.path)+"&_txlock=immediate")
	if err != nil {
		return fmt.Errorf("opening database for writing: %w", err)
	}
	writer.SetMaxOpenConns(1)

	reader, err := sql.Open("sqlite", dsn(s.path))
	if err != nil {
		writer.Close()
		return fmt.Errorf("opening database for reading: %w", err)
	}
	reader.SetMaxOpenConns(maxReadConns)

	// sql.Open is lazy, so nothing has touched the file yet. Force a connection now so that
	// an unreadable or corrupt file fails here rather than at some later query.
	if err := writer.PingContext(context.Background()); err != nil {
		writer.Close()
		reader.Close()
		return fmt.Errorf("opening %s: %w", s.path, err)
	}

	s.writer, s.reader = writer, reader
	return nil
}

// acquireLock takes the exclusive advisory lock beside the database and records our PID in
// it, so a second process can say who holds it.
//
// Advisory locks are released by the kernel when a process dies, so kill -9 leaves no stale
// lock behind and there is no recovery path to write.
func (s *Store) acquireLock() error {
	path := s.path + ".lock"
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("creating database directory: %w", err)
	}
	lock := flock.New(path)
	held, err := lock.TryLock()
	if err != nil {
		return fmt.Errorf("locking %s: %w", path, err)
	}
	if !held {
		return &store.LockedError{Path: s.path, PID: readLockPID(path)}
	}

	// Truncate before writing: a shorter PID must not leave digits of a longer one behind.
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_TRUNC, 0o600)
	if err == nil {
		fmt.Fprintf(f, "%d\n", os.Getpid())
		f.Close()
	} else {
		// Not fatal. We hold the lock, we just can't name ourselves to the next process.
		log.Debug("could not record pid in lock file", "path", path, "err", err)
	}

	s.lock = lock
	return nil
}

func (s *Store) releaseLock() {
	if s.lock == nil {
		return
	}
	if err := s.lock.Unlock(); err != nil {
		log.Warn("could not release database lock", "err", err)
	}
	s.lock = nil
}

// readLockPID reports the PID recorded in a lock file, or 0 if it can't be read. Best effort
// by nature: the file is only advisory and the holder may not have written to it yet.
func readLockPID(path string) int {
	body, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(body)))
	if err != nil {
		return 0
	}
	return pid
}

// DataVersion implements store.Store. SQLite's data_version is per connection: it changes
// when any other connection commits, and not for the connection's own commits. Every write
// this store makes goes through the one writer connection, so read there it changes for other
// processes' writes and never for ours. The pool keeps that connection open between uses; if
// it were ever replaced, the reading would jump once, which only costs a spurious refresh.
func (s *Store) DataVersion(ctx context.Context) (int64, error) {
	var v int64
	if err := s.writer.QueryRowContext(ctx, "PRAGMA data_version").Scan(&v); err != nil {
		return 0, fmt.Errorf("reading data_version: %w", err)
	}
	return v, nil
}

// Close releases the connection pools and the lock, in that order.
func (s *Store) Close() error {
	// The pools are left in place rather than nilled. sql.DB.Close is idempotent and a
	// closed pool reports "database is closed" on use, so a second Close is harmless and a
	// use-after-close is an error rather than a panic.
	var errs []error
	if s.reader != nil {
		if err := s.reader.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	if s.writer != nil {
		if err := s.writer.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	s.releaseLock()
	return errors.Join(errs...)
}

// Backup writes a consistent snapshot to path.
//
// VACUUM INTO is plain SQLite SQL rather than a driver-specific Go API, which keeps the
// backend swappable, and it produces a defragmented copy that is safe to take while other
// connections are reading.
func (s *Store) Backup(ctx context.Context, path string) error {
	if path == "" {
		return errors.New("sqlite: no backup path given")
	}
	// VACUUM INTO won't overwrite, so a clear error beats SQLite's.
	if exists, err := fileExists(path); err != nil {
		return err
	} else if exists {
		return fmt.Errorf("backup target %s already exists", path)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("creating backup directory: %w", err)
	}
	if _, err := s.writer.ExecContext(ctx, "VACUUM INTO ?", path); err != nil {
		return fmt.Errorf("backing up to %s: %w", path, err)
	}
	return nil
}

func fileExists(path string) (bool, error) {
	_, err := os.Stat(path)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return false, fmt.Errorf("checking %s: %w", path, err)
}

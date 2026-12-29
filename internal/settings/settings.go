// Package settings reconciles configuration held in files, flags and the environment with
// the overrides stored in the database.
//
// The division of labour is deliberate. The config loader owns everything a config file,
// flag or environment variable can express, and this package owns the database layer on top
// of it. Nothing else layers configuration, and the value this package returns is the only
// one application code should treat as authoritative -- the loader's own view deliberately
// excludes stored overrides, because it is what bootstrap code reads before a database is
// even open.
package settings

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"go.urandom.ca/stagehand/internal/config"
	"go.urandom.ca/stagehand/internal/log"
	"go.urandom.ca/stagehand/internal/store"
)

// DefaultTTL bounds how long a stored override can take to be noticed. Nothing polls it, so
// this is simply how stale a value read on demand is allowed to be.
const DefaultTTL = 30 * time.Second

// refreshTimeout bounds a re-read of the stored overrides, which every other reader waits
// behind.
const refreshTimeout = 5 * time.Second

// nonOverridablePrefix names the keys that must never come from the database.
//
// These are the keys read in order to find the settings table in the first place, so a
// stored value could only ever describe a database other than the one already open, and
// every report of it would be a confident lie. Every other key is storable: it may not take
// effect until a restart, but lagging is not the same as contradicting.
const nonOverridablePrefix = "database."

// statePrefix names rows of the settings table that are the program's own bookkeeping, such as
// the layout stored scores were packed in, rather than configuration. They're never applied.
const statePrefix = "state."

var (
	// ErrNoStore reports that there is no database to read or write overrides in.
	ErrNoStore = errors.New("settings: no database is open")

	// ErrNotOverridable reports an attempt to store a key that must come from a file.
	ErrNotOverridable = errors.New("settings: key cannot be stored in the database")

	// ErrUnknownKey reports a key that is not part of the configuration surface.
	ErrUnknownKey = errors.New("settings: not a configuration key")

	// ErrInvalid reports a value refused before it was stored, because it, or the
	// configuration it would make, doesn't hold up.
	ErrInvalid = errors.New("settings: invalid value")
)

// invalidError is an ErrInvalid whose message is only the problem.
type invalidError struct{ err error }

func (e invalidError) Error() string        { return e.err.Error() }
func (e invalidError) Unwrap() error        { return e.err }
func (e invalidError) Is(target error) bool { return target == ErrInvalid }

// Observer hears that the resolved configuration changed, with what it was and what it is
// now. It's called after the change is resolved, on the goroutine whose read noticed it, so it
// must return quickly and must not wait on anything that reads settings.
type Observer func(old, new config.Root)

// StoredObserver hears which stored overrides were added, removed or changed, by key. That's
// not the same as the configuration changing: a value stored that's the same as the file's or
// the default leaves the configuration as it was, yet where the value comes from has changed,
// and anything showing that needs to know.
type StoredObserver func(keys []string)

// change is a resolved configuration change not yet told to the observers.
type change struct {
	old, new             config.Root
	oldStored, newStored map[string]any
}

// storedKeys are the keys whose stored row differs between two readings of the table.
func storedKeys(a, b map[string]any) []string {
	var keys []string
	for k, v := range a {
		if w, ok := b[k]; !ok || !reflect.DeepEqual(v, w) {
			keys = append(keys, k)
		}
	}
	for k := range b {
		if _, ok := a[k]; !ok {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	return keys
}

// Settings resolves the configuration, layering database overrides over a snapshot of
// everything else.
type Settings struct {
	loader *config.Loader
	store  store.SettingsStore
	ttl    time.Duration

	// The mutex is held across the database read rather than just around the fields. Two
	// callers arriving together on an expired cache would otherwise both query, which is
	// the one thing the cache exists to prevent.
	mu sync.Mutex

	// frozen is the resolved configuration as it stood at startup, with no database layer.
	// It is never written to after New returns: each refresh copies it.
	frozen map[string]any

	merged   map[string]any
	resolved config.Root

	// stored is every row read from the table and applied is the subset that survived the
	// overridable check and was not masked by a flag. Both are kept: a row that lost to a
	// flag still needs reporting, and it is not in applied precisely because it lost.
	stored  map[string]any
	applied map[string]any

	// attempted records the last refresh attempt, successful or not. Recording failures too
	// is what stops a database that has gone away from being queried, and warned about, on
	// every single read.
	attempted time.Time

	// valid says whether resolved holds a configuration that was successfully resolved at
	// some point, which is what makes serving it during an outage safe.
	valid bool

	// lastErr is what the last attempt produced, so a read inside the window gets the same
	// answer the attempt gave rather than repeating the work.
	lastErr error

	// pending is a change resolved under the lock, for the observers once it's released.
	pending *change

	observersMu     sync.Mutex
	observers       []Observer
	storedObservers []StoredObserver
}

// New captures the loaded configuration and returns a settings layer over it.
//
// The store may be nil, for commands that can usefully run without a database. Reads then
// resolve to the file and flag values alone, and writes fail.
//
// Nothing is read from the database here: call Refresh to do that, so the caller decides
// whether a failure is fatal.
func New(loader *config.Loader, st store.SettingsStore, ttl time.Duration) *Settings {
	if ttl <= 0 {
		ttl = DefaultTTL
	}
	return &Settings{
		loader: loader,
		store:  st,
		ttl:    ttl,
		frozen: copyTree(loader.Viper().AllSettings()),
	}
}

// Config returns the resolved configuration, refreshing the database layer if the cached
// copy has expired.
//
// It never fails. When a refresh errors the last good configuration is served instead,
// because a caller reading a setting mid-operation should not have to handle the database
// having gone away.
//
// The returned struct shares its maps and slices with every other caller in the same cache
// window, so treat them as read-only.
func (s *Settings) Config(ctx context.Context) config.Root {
	s.mu.Lock()
	defer s.notify()
	defer s.mu.Unlock()

	switch err := s.ensure(ctx); {
	case err == nil:
		return s.resolved
	case s.valid:
		return s.resolved
	default:
		// Nothing has ever resolved, so there is no last-good to fall back to. The loader's
		// view is missing only the database layer, which beats a zero struct.
		return s.loader.Get()
	}
}

// Observe has fn told about every change to the resolved configuration from now on, whatever
// made it: a write through Set or Unset, or another process's, noticed when the cache is next
// refreshed.
func (s *Settings) Observe(fn Observer) {
	s.observersMu.Lock()
	defer s.observersMu.Unlock()
	s.observers = append(s.observers, fn)
}

// ObserveStored registers fn to hear which stored overrides change.
func (s *Settings) ObserveStored(fn StoredObserver) {
	s.observersMu.Lock()
	defer s.observersMu.Unlock()
	s.storedObservers = append(s.storedObservers, fn)
}

// notify tells the observers about a pending change. Deferred by every method that can
// resolve, so it runs once the lock is released: an observer that read settings while it was
// held would deadlock.
func (s *Settings) notify() {
	s.mu.Lock()
	c := s.pending
	s.pending = nil
	s.mu.Unlock()
	if c == nil {
		return
	}
	keys := storedKeys(c.oldStored, c.newStored)
	changed := !reflect.DeepEqual(c.old, c.new)
	if !changed && len(keys) == 0 {
		return
	}
	s.observersMu.Lock()
	observers := slices.Clone(s.observers)
	storedObservers := slices.Clone(s.storedObservers)
	s.observersMu.Unlock()
	if changed {
		for _, fn := range observers {
			fn(c.old, c.new)
		}
	}
	if len(keys) > 0 {
		for _, fn := range storedObservers {
			fn(keys)
		}
	}
}

// Refresh re-reads the stored overrides and re-resolves the configuration, returning any
// error rather than falling back. Startup and the config subcommands use this, so a bad
// stored value is reported rather than quietly tolerated.
//
// Unlike a read, this always goes to the database: a caller asking to refresh has said it
// wants current values, not whatever the cache is holding.
func (s *Settings) Refresh(ctx context.Context) error {
	s.mu.Lock()
	defer s.notify()
	defer s.mu.Unlock()
	return s.refresh(ctx)
}

// ensure re-resolves only when the cache has expired. Callers must hold s.mu.
//
// A failed attempt counts as an attempt, so a database that has gone away is retried once
// per window rather than on every read. The failure is logged here rather than in refresh
// because this is the path with no caller to report it to: Refresh hands its error back for
// someone else to deal with.
func (s *Settings) ensure(ctx context.Context) error {
	if !s.attempted.IsZero() && time.Since(s.attempted) < s.ttl {
		return s.lastErr
	}
	if err := s.refresh(ctx); err != nil {
		if s.valid {
			log.Warn("cannot refresh stored settings, keeping the last good configuration", "error", err)
		} else {
			log.Warn("cannot resolve stored settings, using config file values only", "error", err)
		}
		return err
	}
	return nil
}

// refresh reads the stored overrides and re-resolves. Callers must hold s.mu.
//
// The caller's cancellation is deliberately ignored. The result is cached for everyone, so a
// caller that has given up (a closed tab, work stopping at shutdown) would otherwise leave
// its "context canceled" behind as the answer for the rest of the window, with stale values
// and a warning about a database that's fine.
func (s *Settings) refresh(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), refreshTimeout)
	defer cancel()
	s.attempted = time.Now()
	s.lastErr = s.resolve(ctx)
	return s.lastErr
}

// resolve does the work. Callers must hold s.mu.
func (s *Settings) resolve(ctx context.Context) error {
	stored, err := s.fetch(ctx)
	if err != nil {
		return err
	}
	merged, applied := s.apply(stored)
	cfg, err := s.loader.Decode(merged)
	if err != nil {
		return err
	}
	if s.valid {
		// Changes that pile up before anyone is told are told as one, from the first old to
		// the latest new.
		if s.pending == nil {
			s.pending = &change{old: s.resolved, oldStored: s.stored}
		}
		s.pending.new, s.pending.newStored = cfg, stored
	}
	s.merged = merged
	s.resolved = cfg
	s.stored = stored
	s.applied = applied
	s.valid = true
	return nil
}

// fetch reads the whole settings table and decodes each JSON value.
//
// The whole table rather than individual keys: it holds a handful of rows, so one query
// costs less than the bookkeeping needed to fetch them one at a time.
func (s *Settings) fetch(ctx context.Context) (map[string]any, error) {
	if s.store == nil {
		return nil, nil
	}
	rows, err := s.store.Settings(ctx)
	if err != nil {
		return nil, fmt.Errorf("settings: cannot read overrides: %w", err)
	}
	out := make(map[string]any, len(rows))
	for key, raw := range rows {
		var val any
		if err := json.Unmarshal(raw, &val); err != nil {
			// One unreadable row should not cost the whole configuration.
			log.Warn("ignoring unreadable stored setting", "key", key, "error", err)
			continue
		}
		lower := strings.ToLower(key)
		if strings.HasPrefix(lower, statePrefix) {
			continue
		}
		if _, dup := out[lower]; dup {
			// Keys are case-insensitive here but the table's are not, so two spellings of
			// one key can coexist. Which would win depends on map iteration order, so say
			// so rather than picking one quietly.
			log.Warn("duplicate stored setting differing only in case, one will be ignored", "key", lower)
		}
		out[lower] = val
	}
	return out, nil
}

// apply merges stored values over a copy of the frozen snapshot, returning the merged tree
// and the subset of stored values that were actually used.
func (s *Settings) apply(stored map[string]any) (map[string]any, map[string]any) {
	merged := copyTree(s.frozen)
	applied := make(map[string]any, len(stored))
	overridden := s.loader.Overridden()

	for key, val := range stored {
		if !Overridable(key) {
			// A row left behind by a downgrade, or inserted by hand. Ignoring it silently
			// would mean a value that appears to be in effect but is not.
			log.Debug("ignoring stored setting for a key that must come from a file", "key", key)
			continue
		}
		if overridden[key] {
			// An explicit instruction from the user outranks a stored value. The loader
			// applies the same rule to its own override layer.
			log.Debug("stored setting masked by a flag", "key", key)
			continue
		}
		if !s.loader.IsKnownKey(key) {
			// A row from a newer version, or a typo inserted by hand. Decoding ignores a
			// key it doesn't recognise, so applying it would change nothing while still
			// being reported as though it had.
			log.Debug("ignoring stored setting for an unknown configuration key", "key", key)
			continue
		}
		setPath(merged, key, val)
		applied[key] = val
	}
	return merged, applied
}

// Set stores an override for a key, after checking the resulting configuration is valid.
//
// The value is stored as the string it arrived as, which is what makes a stored value
// resolve through exactly the same conversions as a flag or an environment variable: "45s"
// becomes a duration, "4,11,16,21" becomes a list of integers, "off" becomes false.
//
// A value refused for what it is, or for the configuration it would make, fails with an
// error that is ErrInvalid.
func (s *Settings) Set(ctx context.Context, key, value string) error {
	key = strings.ToLower(key)
	if s.store == nil {
		return ErrNoStore
	}
	if !Overridable(key) {
		return fmt.Errorf("%w: %s", ErrNotOverridable, key)
	}
	if !s.loader.IsKnownKey(key) {
		// Storing this would succeed, report success, and do nothing, because decoding
		// ignores keys it doesn't recognise.
		return fmt.Errorf("%w: %s", ErrUnknownKey, key)
	}
	if def, ok := Lookup(key); ok {
		if err := def.Check(value); err != nil {
			return invalidError{err}
		}
	}

	s.mu.Lock()
	defer s.notify()
	defer s.mu.Unlock()

	if _, err := s.candidate(ctx, map[string]string{key: value}); err != nil {
		return err
	}

	raw, err := json.Marshal(value)
	if err != nil {
		return fmt.Errorf("settings: cannot encode value for %s: %w", key, err)
	}
	if err := s.store.SetSetting(ctx, key, raw); err != nil {
		return fmt.Errorf("settings: cannot store %s: %w", key, err)
	}
	s.invalidate()
	return nil
}

// Candidate returns the configuration as it would be with these values stored, validated as
// it would be at the next startup, without storing anything. It's for trying out values
// before saving them: previewing a naming template, or testing a password. A configuration
// that doesn't hold up fails with an error that is ErrInvalid.
func (s *Settings) Candidate(ctx context.Context, values map[string]string) (config.Root, error) {
	for key := range values {
		if !Overridable(key) || !s.loader.IsKnownKey(key) {
			return config.Root{}, fmt.Errorf("%w: %s", ErrUnknownKey, key)
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.candidate(ctx, values)
}

// candidate resolves the configuration with values stored over every row already stored.
// Callers must hold s.mu.
//
// The rows are read afresh rather than taken from the cache, so a value is judged against
// what's stored now, another process's writes included, and so it works for a caller that
// never resolved at all (config set, repairing a broken row). The question asked is whether
// the configuration would be valid at the next startup, not whether it takes effect right
// now, so a flag masking a key in this invocation is deliberately not considered: the value
// outlives the invocation, and accepting a broken one because something happens to be
// shadowing it today would just defer the failure.
func (s *Settings) candidate(ctx context.Context, values map[string]string) (config.Root, error) {
	stored, err := s.fetch(ctx)
	if err != nil {
		return config.Root{}, err
	}
	tree := copyTree(s.frozen)
	for key, val := range stored {
		if _, replaced := values[key]; replaced || !Overridable(key) || !s.loader.IsKnownKey(key) {
			continue
		}
		setPath(tree, key, val)
	}
	for key, val := range values {
		setPath(tree, strings.ToLower(key), val)
	}
	cfg, err := s.loader.Decode(tree)
	if err != nil {
		return config.Root{}, invalidError{err}
	}
	return cfg, nil
}

// Unset removes a stored override, leaving the file, environment or default value in effect.
func (s *Settings) Unset(ctx context.Context, key string) error {
	key = strings.ToLower(key)
	if s.store == nil {
		return ErrNoStore
	}
	s.mu.Lock()
	defer s.notify()
	defer s.mu.Unlock()

	if err := s.store.DeleteSetting(ctx, key); err != nil {
		return fmt.Errorf("settings: cannot remove %s: %w", key, err)
	}
	s.invalidate()
	return nil
}

// invalidate forces the next read to re-resolve. Callers must hold s.mu.
func (s *Settings) invalidate() {
	s.attempted = time.Time{}
	s.lastErr = nil
}

// Overridable reports whether a key may be stored in the database.
func Overridable(key string) bool {
	return !strings.HasPrefix(strings.ToLower(key), nonOverridablePrefix)
}

// copyTree duplicates the nested maps of a settings tree so a merge can write into the copy
// without reaching through into the original.
//
// Only the maps are duplicated. Leaf values are replaced wholesale by a merge rather than
// mutated in place, so sharing them costs nothing.
func copyTree(src map[string]any) map[string]any {
	out := make(map[string]any, len(src))
	for key, val := range src {
		if nested, ok := val.(map[string]any); ok {
			out[key] = copyTree(nested)
			continue
		}
		out[key] = val
	}
	return out
}

// setPath writes a value at a dotted path, creating intermediate maps as it goes.
func setPath(tree map[string]any, key string, val any) {
	parts := strings.Split(key, ".")
	for _, part := range parts[:len(parts)-1] {
		nested, ok := tree[part].(map[string]any)
		if !ok {
			nested = map[string]any{}
			tree[part] = nested
		}
		tree = nested
	}
	tree[parts[len(parts)-1]] = val
}

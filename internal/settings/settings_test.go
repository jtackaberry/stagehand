package settings_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"go.urandom.ca/stagehand/internal/config"
	"go.urandom.ca/stagehand/internal/settings"
)

// countingStore is a SettingsStore that records how many times the table was read, which is
// the only way to tell caching from coincidence.
type countingStore struct {
	mu     sync.Mutex
	rows   map[string]json.RawMessage
	reads  int
	writes int
	err    error
}

func newStore(pairs map[string]string) *countingStore {
	rows := make(map[string]json.RawMessage, len(pairs))
	for key, val := range pairs {
		raw, err := json.Marshal(val)
		if err != nil {
			panic(err)
		}
		rows[key] = raw
	}
	return &countingStore{rows: rows}
}

// fail makes every subsequent read return err, standing in for the database going away.
func (c *countingStore) fail(err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.err = err
}

func (c *countingStore) Settings(ctx context.Context) (map[string]json.RawMessage, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.reads++
	// A real database gives up on a canceled context, so this has to as well.
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if c.err != nil {
		return nil, c.err
	}
	out := make(map[string]json.RawMessage, len(c.rows))
	for key, val := range c.rows {
		out[key] = val
	}
	return out, nil
}

func (c *countingStore) Setting(ctx context.Context, key string) (json.RawMessage, bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	val, ok := c.rows[key]
	return val, ok, nil
}

func (c *countingStore) SetSetting(ctx context.Context, key string, value json.RawMessage) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.writes++
	c.rows[key] = value
	return nil
}

func (c *countingStore) DeleteSetting(ctx context.Context, key string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.rows, key)
	return nil
}

func (c *countingStore) readCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.reads
}

// newSettings builds a settings layer over a loader carrying the given config file body.
func newSettings(t *testing.T, body string, overrides []string, st *countingStore) *settings.Settings {
	return newSettingsTTL(t, body, overrides, st, 0)
}

// newSettingsTTL is the same with an explicit cache window, for the tests that need one to
// expire without waiting.
func newSettingsTTL(t *testing.T, body string, overrides []string, st *countingStore, ttl time.Duration) *settings.Settings {
	t.Helper()
	loader := config.New()
	var globs []string
	if body != "" {
		path := filepath.Join(t.TempDir(), "config.yaml")
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		globs = []string{path}
	}
	if _, err := loader.Load(globs, overrides); err != nil {
		t.Fatalf("Load: %v", err)
	}
	return settings.New(loader, st, ttl)
}

func sourceOf(t *testing.T, s *settings.Settings, key string) settings.Entry {
	t.Helper()
	entries, err := s.Provenance(context.Background())
	if err != nil {
		t.Fatalf("Provenance: %v", err)
	}
	for _, entry := range entries {
		if entry.Key == key {
			return entry
		}
	}
	t.Fatalf("key %s not reported", key)
	return settings.Entry{}
}

// Each layer has to win over the ones below it and report itself accurately. This is the
// whole purpose of the package, so it is tested one branch at a time.
func TestResolutionBranches(t *testing.T) {
	ctx := context.Background()

	t.Run("default", func(t *testing.T) {
		s := newSettings(t, "", nil, newStore(nil))
		entry := sourceOf(t, s, "misc.language")
		if entry.Source != settings.SourceDefault {
			t.Errorf("source = %q, want default", entry.Source)
		}
		if got := s.Config(ctx).Misc.Language; got != config.Defaults().Misc.Language {
			t.Errorf("language = %q, want the embedded default", got)
		}
	})

	t.Run("file beats default", func(t *testing.T) {
		s := newSettings(t, "misc:\n  language: fr\n", nil, newStore(nil))
		if entry := sourceOf(t, s, "misc.language"); entry.Source != settings.SourceFile {
			t.Errorf("source = %q, want file", entry.Source)
		}
		if got := s.Config(ctx).Misc.Language; got != "fr" {
			t.Errorf("language = %q, want fr", got)
		}
	})

	t.Run("env beats file", func(t *testing.T) {
		t.Setenv(envName("misc.language"), "de")
		s := newSettings(t, "misc:\n  language: fr\n", nil, newStore(nil))
		if entry := sourceOf(t, s, "misc.language"); entry.Source != settings.SourceEnv {
			t.Errorf("source = %q, want env", entry.Source)
		}
		if got := s.Config(ctx).Misc.Language; got != "de" {
			t.Errorf("language = %q, want de", got)
		}
	})

	t.Run("database beats file", func(t *testing.T) {
		s := newSettings(t, "misc:\n  language: fr\n", nil,
			newStore(map[string]string{"misc.language": "es"}))
		entry := sourceOf(t, s, "misc.language")
		if entry.Source != settings.SourceDatabase {
			t.Errorf("source = %q, want database", entry.Source)
		}
		if entry.Shadows != settings.SourceFile {
			t.Errorf("shadows = %q, want file", entry.Shadows)
		}
		if got := s.Config(ctx).Misc.Language; got != "es" {
			t.Errorf("language = %q, want es", got)
		}
	})

	t.Run("database beats env and says so", func(t *testing.T) {
		t.Setenv(envName("misc.language"), "de")
		s := newSettings(t, "", nil, newStore(map[string]string{"misc.language": "es"}))
		entry := sourceOf(t, s, "misc.language")
		if entry.Source != settings.SourceDatabase {
			t.Errorf("source = %q, want database", entry.Source)
		}
		if entry.Shadows != settings.SourceEnv {
			t.Errorf("shadows = %q, want env", entry.Shadows)
		}
	})

	t.Run("flag beats database", func(t *testing.T) {
		s := newSettings(t, "", []string{"misc.language=it"},
			newStore(map[string]string{"misc.language": "es"}))
		entry := sourceOf(t, s, "misc.language")
		if entry.Source != settings.SourceFlag {
			t.Errorf("source = %q, want flag", entry.Source)
		}
		if !entry.Masked {
			t.Error("a stored value lost to the flag but was not reported as masked")
		}
		if got := s.Config(ctx).Misc.Language; got != "it" {
			t.Errorf("language = %q, want it", got)
		}
	})
}

// A stored value has to convert exactly as the same value in a config file would. The stored
// side arrives as a string because that is all the command line can give us, so this is
// where a mismatch between the two decode paths would show up.
func TestStoredValuesConvertLikeFileValues(t *testing.T) {
	ctx := context.Background()

	fromFile := newSettings(t, `
searchers:
  hours: [1, 13]
naming:
  rename: false
web:
  shutdown_grace_period: 45s
scoring:
  modifiers:
    repack: 5
`, nil, newStore(nil)).Config(ctx)

	fromStore := newSettings(t, "", nil, newStore(map[string]string{
		"searchers.hours":           "1,13",
		"naming.rename":             "off",
		"web.shutdown_grace_period": "45s",
		"scoring.modifiers.repack":  "5",
	})).Config(ctx)

	if !slices.Equal(fromStore.Searchers.Hours, fromFile.Searchers.Hours) {
		t.Errorf("hours: store %v, file %v", fromStore.Searchers.Hours, fromFile.Searchers.Hours)
	}
	if fromStore.Naming.Rename != fromFile.Naming.Rename {
		t.Errorf("rename: store %v, file %v", fromStore.Naming.Rename, fromFile.Naming.Rename)
	}
	if fromStore.Web.ShutdownGracePeriod != fromFile.Web.ShutdownGracePeriod {
		t.Errorf("grace: store %v, file %v", fromStore.Web.ShutdownGracePeriod, fromFile.Web.ShutdownGracePeriod)
	}
	if fromStore.Scoring.Modifiers["repack"] != fromFile.Scoring.Modifiers["repack"] {
		t.Errorf("modifier: store %v, file %v",
			fromStore.Scoring.Modifiers["repack"], fromFile.Scoring.Modifiers["repack"])
	}
}

// The cache exists so a setting read on demand doesn't cost a query every time.
func TestCacheQueriesOncePerWindow(t *testing.T) {
	ctx := context.Background()
	st := newStore(map[string]string{"misc.language": "es"})
	s := newSettings(t, "", nil, st)

	for range 50 {
		s.Config(ctx)
	}
	if got := st.readCount(); got != 1 {
		t.Errorf("read the settings table %d times, want 1", got)
	}

	// A write must invalidate, or a value just set would not be visible until the window
	// expired.
	if err := s.Set(ctx, "misc.language", "pt"); err != nil {
		t.Fatalf("Set: %v", err)
	}
	if got := s.Config(ctx).Misc.Language; got != "pt" {
		t.Errorf("language = %q after Set, want pt", got)
	}
	// One read for Set, which validates against what's stored now, and one for the
	// re-resolve.
	if got := st.readCount(); got != 3 {
		t.Errorf("read %d times after a write, want 3", got)
	}
}

func TestSetRejects(t *testing.T) {
	ctx := context.Background()

	t.Run("keys that must come from a file", func(t *testing.T) {
		s := newSettings(t, "", nil, newStore(nil))
		if err := s.Set(ctx, "database.sqlite.path", "/tmp/other.db"); err == nil {
			t.Error("stored a database key, which could only ever contradict the open database")
		}
	})

	t.Run("values that would not survive a restart", func(t *testing.T) {
		st := newStore(nil)
		s := newSettings(t, "", nil, st)
		if err := s.Set(ctx, "misc.loglevel", "chatty"); err == nil {
			t.Error("stored a value the validators reject")
		}
		if st.writes != 0 {
			t.Error("wrote an invalid value before validating it")
		}
	})
}

// A row for a key that must come from a file has to be ignored rather than obeyed, because
// nothing stops one being inserted by hand or left behind by a downgrade.
func TestStoredRowsForFileOnlyKeysAreIgnored(t *testing.T) {
	want := config.Defaults().Database.SQLite.Path
	s := newSettings(t, "", nil, newStore(map[string]string{
		"database.sqlite.path": "/tmp/hand-inserted.db",
	}))
	if got := s.Config(context.Background()).Database.SQLite.Path; got != want {
		t.Errorf("path = %q, want the configured %q", got, want)
	}
}

// Config must keep working when the database does not, because a caller reading a setting
// mid-operation has no useful way to handle the failure.
//
// The cache window here is tiny on purpose. With the default window the value would still be
// cached when the assertion runs, and the test would pass whether or not the fallback works.
func TestConfigServesLastGoodOnRefreshFailure(t *testing.T) {
	ctx := context.Background()
	st := newStore(map[string]string{"misc.language": "es"})
	s := newSettingsTTL(t, "misc:\n  language: fr\n", nil, st, time.Millisecond)

	if got := s.Config(ctx).Misc.Language; got != "es" {
		t.Fatalf("language = %q, want es", got)
	}
	before := st.readCount()

	st.fail(errors.New("database is gone"))
	time.Sleep(2 * time.Millisecond)

	if got := s.Config(ctx).Misc.Language; got != "es" {
		t.Errorf("language = %q after the database failed, want the last good es", got)
	}
	if st.readCount() == before {
		t.Error("the cache had expired but no refresh was attempted, so the fallback was never exercised")
	}
}

// A database that stays broken must not be queried, or warned about, on every read.
func TestFailedRefreshIsThrottled(t *testing.T) {
	ctx := context.Background()
	st := newStore(map[string]string{"misc.language": "es"})
	s := newSettingsTTL(t, "", nil, st, 50*time.Millisecond)

	s.Config(ctx)
	st.fail(errors.New("database is gone"))
	time.Sleep(60 * time.Millisecond)

	s.Config(ctx)
	after := st.readCount()
	for range 20 {
		s.Config(ctx)
	}
	if got := st.readCount(); got != after {
		t.Errorf("a failing database was queried %d extra times inside one window", got-after)
	}
}

// The cache is shared, so one caller giving up (a closed tab, a shutdown) must not leave a
// failed refresh behind for everyone else.
func TestCanceledReadStillRefreshes(t *testing.T) {
	st := newStore(map[string]string{"misc.language": "es"})
	s := newSettings(t, "misc:\n  language: fr\n", nil, st)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if got := s.Config(ctx).Misc.Language; got != "es" {
		t.Errorf("language = %q for a canceled caller, want the stored es", got)
	}
	if _, err := s.Provenance(context.Background()); err != nil {
		t.Errorf("Provenance after a canceled read: %v", err)
	}
}

// Nothing has resolved yet and the database is unusable, so reads have to fall back to what
// the config file said rather than to a zero struct.
func TestConfigFallsBackWhenNothingHasResolved(t *testing.T) {
	st := newStore(nil)
	st.fail(errors.New("database is gone"))
	s := newSettings(t, "misc:\n  language: fr\n", nil, st)

	if got := s.Config(context.Background()).Misc.Language; got != "fr" {
		t.Errorf("language = %q, want the configured fr", got)
	}
}

// The comment on the mutex claims two callers arriving together cost one query. That is the
// reason it is held across the read, so it is worth holding it to account.
func TestConcurrentReadsShareOneQuery(t *testing.T) {
	ctx := context.Background()
	st := newStore(map[string]string{"misc.language": "es"})
	s := newSettings(t, "", nil, st)

	var wg sync.WaitGroup
	for range 32 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if got := s.Config(ctx).Misc.Language; got != "es" {
				t.Errorf("language = %q, want es", got)
			}
		}()
	}
	wg.Wait()

	if got := st.readCount(); got != 1 {
		t.Errorf("32 concurrent readers caused %d queries, want 1", got)
	}
}

// A misspelled key would otherwise be stored, reported as set, and do nothing for the rest of
// its life, because decoding ignores keys it does not recognise.
func TestSetRejectsUnknownKeys(t *testing.T) {
	ctx := context.Background()
	st := newStore(nil)
	s := newSettings(t, "", nil, st)

	if err := s.Set(ctx, "misc.languge", "es"); err == nil {
		t.Error("stored a misspelled key, which can never take effect")
	}
	if st.writes != 0 {
		t.Error("wrote an unknown key to the database")
	}

	// An entry in a map-valued key is not a typo, and has to keep working.
	if err := s.Set(ctx, "scoring.modifiers.repack", "5"); err != nil {
		t.Errorf("Set on a map entry: %v", err)
	}
	if got := s.Config(ctx).Scoring.Modifiers["repack"]; got != 5 {
		t.Errorf("scoring.modifiers.repack = %d, want 5", got)
	}
}

// Validation asks whether a value would be valid, not whether it happens to take effect in
// this invocation. A flag masking the key must not buy a pass for a broken value, or the
// failure just moves to the next start.
func TestSetValidatesEvenWhenMaskedByAFlag(t *testing.T) {
	ctx := context.Background()
	st := newStore(nil)
	s := newSettings(t, "", []string{"misc.loglevel=info"}, st)

	if err := s.Set(ctx, "misc.loglevel", "chatty"); err == nil {
		t.Error("stored an invalid log level because a flag was shadowing it")
	}
	if err := s.Set(ctx, "misc.loglevel", "debug"); err != nil {
		t.Errorf("refused a valid value that a flag happens to mask: %v", err)
	}
}

// envName mirrors what the loader looks for, so the environment tests set the variable the
// program would actually read.
func envName(key string) string {
	return config.New().EnvName(key)
}

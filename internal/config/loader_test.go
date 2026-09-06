package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/pflag"
)

// writeConfig writes a config file into a fresh temp dir and returns its path.
func writeConfig(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func mustLoad(t *testing.T, l *ConfigLoader, globs, overrides []string) Root {
	t.Helper()
	cfg, err := l.Load(globs, overrides)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	return cfg
}

// TestLoaderIsolation is the reason the loader is instance-based rather than driving
// package-level viper: two loaders in one test binary must not see each other's state.
func TestLoaderIsolation(t *testing.T) {
	t.Parallel()

	a := writeConfig(t, "misc:\n  language: fr\n")
	b := writeConfig(t, "misc:\n  language: de\n")

	for _, tc := range []struct{ path, want string }{{a, "fr"}, {b, "de"}} {
		t.Run(tc.want, func(t *testing.T) {
			t.Parallel()
			l := New()
			for range 3 {
				cfg := mustLoad(t, l, []string{tc.path}, nil)
				if cfg.Misc.Language != tc.want {
					t.Fatalf("misc.language = %q, want %q", cfg.Misc.Language, tc.want)
				}
			}
		})
	}
}

func TestDefaults(t *testing.T) {
	t.Parallel()
	cfg := mustLoad(t, New(), nil, nil)

	// From default.yaml.
	if cfg.Misc.LogLevel != "info" {
		t.Errorf("misc.loglevel = %q, want info", cfg.Misc.LogLevel)
	}
	if cfg.Misc.ObsoleteDays != 14 {
		t.Errorf("misc.obsolete_days = %d, want 14", cfg.Misc.ObsoleteDays)
	}
	// Computed, so it can't be a literal in default.yaml.
	if !strings.HasSuffix(cfg.Database.SQLite.Path, filepath.Join("stagehand", "tv.db")) {
		t.Errorf("database.sqlite.path = %q, want an XDG-derived path", cfg.Database.SQLite.Path)
	}
	if cfg.Misc.LogDir == "" {
		t.Error("misc.logdir is empty, want an XDG-derived path")
	}
}

// A file value must beat a default, and a later file must beat an earlier one -- that
// ordering is what makes the ConfigMap-plus-Secret pattern work.
func TestFileMergeOrder(t *testing.T) {
	t.Parallel()
	first := writeConfig(t, "misc:\n  language: fr\n  obsolete_days: 21\n")
	second := writeConfig(t, "misc:\n  language: de\n")

	cfg := mustLoad(t, New(), []string{first, second}, nil)
	if cfg.Misc.Language != "de" {
		t.Errorf("misc.language = %q, want de (later file wins)", cfg.Misc.Language)
	}
	if cfg.Misc.ObsoleteDays != 21 {
		t.Errorf("misc.obsolete_days = %d, want 21 (earlier file still applies)", cfg.Misc.ObsoleteDays)
	}
}

func TestOverrides(t *testing.T) {
	t.Parallel()
	path := writeConfig(t, "misc:\n  language: fr\n")
	l := New()

	// A postgres URL contains '=' in its query string, which is why only the first one
	// separates key from value.
	url := "postgres://u:p@host/db?sslmode=verify-full&x=1"
	cfg := mustLoad(t, l, []string{path}, []string{
		"misc.language=de",
		"misc.obsolete_days=30",
		"database.postgres.url=" + url,
	})

	if cfg.Misc.Language != "de" {
		t.Errorf("misc.language = %q, want de", cfg.Misc.Language)
	}
	// Overrides arrive as strings, so viper's weak typing has to survive our decode hooks.
	if cfg.Misc.ObsoleteDays != 30 {
		t.Errorf("misc.obsolete_days = %d, want 30", cfg.Misc.ObsoleteDays)
	}
	if cfg.Database.Postgres.URL != url {
		t.Errorf("database.postgres.url = %q, want %q", cfg.Database.Postgres.URL, url)
	}

	overridden := l.Overridden()
	for _, key := range []string{"misc.language", "misc.obsolete_days", "database.postgres.url"} {
		if !overridden[key] {
			t.Errorf("Overridden() is missing %s", key)
		}
	}
	if overridden["misc.logdir"] {
		t.Error("Overridden() contains a key nobody set")
	}

	if _, err := New().Load(nil, []string{"misc.language"}); err == nil {
		t.Error("Load accepted a malformed override, want an error")
	}
}

// A changed flag counts as overridden, an untouched one does not, even though it's bound.
func TestFlagBinding(t *testing.T) {
	t.Parallel()
	fs := pflag.NewFlagSet("test", pflag.ContinueOnError)
	fs.String("language", "en", "")
	fs.String("logdir", "", "")
	if err := fs.Parse([]string{"--language=es"}); err != nil {
		t.Fatal(err)
	}

	l := New()
	l.BindPFlag("misc.language", fs.Lookup("language"))
	l.BindPFlag("misc.logdir", fs.Lookup("logdir"))

	path := writeConfig(t, "misc:\n  language: fr\n")
	cfg := mustLoad(t, l, []string{path}, nil)
	if cfg.Misc.Language != "es" {
		t.Errorf("misc.language = %q, want es (changed flag beats file)", cfg.Misc.Language)
	}
	if cfg.Misc.LogDir == "" {
		t.Error("misc.logdir is empty; an unchanged flag should not mask the default")
	}
	if o := l.Overridden(); !o["misc.language"] || o["misc.logdir"] {
		t.Errorf("Overridden() = %v, want misc.language only", o)
	}
}

// The override provider is how internal/settings will inject database values: they beat
// the config file, but yield to anything the user named explicitly.
func TestOverrideProvider(t *testing.T) {
	t.Parallel()
	fs := pflag.NewFlagSet("test", pflag.ContinueOnError)
	fs.String("tvdir", "", "")
	if err := fs.Parse([]string{"--tvdir=/from/flag"}); err != nil {
		t.Fatal(err)
	}

	stored := map[string]any{
		"misc.language": "it",
		"misc.loglevel": "debug",
		"misc.tvdir":    "/from/db",
	}
	l := New()
	l.BindPFlag("misc.tvdir", fs.Lookup("tvdir"))
	l.AddOverrideProvider(func() map[string]any { return stored })

	path := writeConfig(t, "misc:\n  language: fr\n  loglevel: warn\n")
	cfg := mustLoad(t, l, []string{path}, []string{"misc.loglevel=trace"})

	if cfg.Misc.Language != "it" {
		t.Errorf("misc.language = %q, want it (provider beats file)", cfg.Misc.Language)
	}
	if cfg.Misc.LogLevel != "trace" {
		t.Errorf("misc.loglevel = %q, want trace (--set beats provider)", cfg.Misc.LogLevel)
	}
	if cfg.Misc.TVDir != "/from/flag" {
		t.Errorf("misc.tvdir = %q, want /from/flag (changed flag beats provider)", cfg.Misc.TVDir)
	}

	// Retracting a stored value must fall back to the file, which is why every load
	// builds a fresh viper instead of reusing one.
	delete(stored, "misc.language")
	cfg, changed, err := l.Reload()
	if err != nil {
		t.Fatalf("Reload: %v", err)
	}
	if !changed {
		t.Error("Reload reported no change after retracting an override")
	}
	if cfg.Misc.Language != "fr" {
		t.Errorf("misc.language = %q, want fr after retraction", cfg.Misc.Language)
	}
}

// A map-valued key set in a config file has to survive unmarshalling into a Go map.
// Viper needs no special handling for these -- it stores a map default in the same tree a
// dotted key reaches, and enumerates one key per entry either way.
func TestMapValueFromFile(t *testing.T) {
	t.Parallel()
	path := writeConfig(t, "scoring:\n  modifiers:\n    bluray: 10\n    web-dl: 3\n")
	cfg := mustLoad(t, New(), []string{path}, nil)

	if got := cfg.Scoring.Modifiers; got["bluray"] != 10 || got["web-dl"] != 3 || len(got) != 2 {
		t.Errorf("scoring.modifiers = %v, want {bluray:10, web-dl:3}", got)
	}
}

func TestValidation(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, body, wantKey string }{
		{"loglevel", "misc:\n  loglevel: chatty\n", "misc.loglevel"},
		{"database type", "database:\n  type: mysql\n", "database.type"},
		{"httpcache mode", "httpcache:\n  mode: sometimes\n", "httpcache.mode"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := New().Load([]string{writeConfig(t, tc.body)}, nil)
			if err == nil {
				t.Fatal("Load accepted an invalid value, want an error")
			}
			if !strings.Contains(err.Error(), tc.wantKey) {
				t.Errorf("error %q does not name the offending key %s", err, tc.wantKey)
			}
		})
	}
}

// A failed reload must leave the last good configuration in place, because the daemon
// reloads on a timer and can catch a half-written file.
func TestFailedReloadKeepsLastGood(t *testing.T) {
	t.Parallel()
	path := writeConfig(t, "misc:\n  language: fr\n")
	l := New()
	mustLoad(t, l, []string{path}, nil)

	if err := os.WriteFile(path, []byte("misc:\n  loglevel: nonsense\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, changed, err := l.Reload()
	if err == nil {
		t.Fatal("Reload accepted an invalid config, want an error")
	}
	if changed {
		t.Error("Reload reported a change despite failing")
	}
	if cfg.Misc.Language != "fr" || l.Get().Misc.Language != "fr" {
		t.Errorf("last good config was lost: %q", cfg.Misc.Language)
	}
}

// A glob that matches nothing is fine -- it's a conventional location that need not exist.
// A literal path that doesn't exist is a typo worth reporting.
func TestGlobExpansion(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.yaml"), []byte("misc:\n  language: fr\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "b.yaml"), []byte("misc:\n  language: de\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Not *.yaml, so it must be ignored.
	if err := os.WriteFile(filepath.Join(dir, "notes.txt"), []byte("junk"), 0o600); err != nil {
		t.Fatal(err)
	}

	// A directory expands to the *.yaml files inside it, in sorted order.
	cfg := mustLoad(t, New(), []string{dir}, nil)
	if cfg.Misc.Language != "de" {
		t.Errorf("misc.language = %q, want de (b.yaml sorts last)", cfg.Misc.Language)
	}

	if _, err := New().Load([]string{filepath.Join(dir, "none", "*.yaml")}, nil); err != nil {
		t.Errorf("an empty glob should not fail: %v", err)
	}
	if _, err := New().Load([]string{filepath.Join(dir, "missing.yaml")}, nil); err == nil {
		t.Error("a missing literal path should fail")
	}
}

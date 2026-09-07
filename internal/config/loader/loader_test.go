package loader

import (
	"net/netip"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/spf13/pflag"
)

// The configuration struct under test is deliberately nothing to do with the program this
// package happens to live in. If any of these tests need to know about the main
// application, the package has acquired a coupling it shouldn't have.
type testRoot struct {
	Service testService       `mapstructure:"service"`
	Tags    []string          `mapstructure:"tags"`
	Labels  map[string]string `mapstructure:"labels"`
	Listen  netip.AddrPort    `mapstructure:"listen"`
}

type testService struct {
	Name    string        `mapstructure:"name"`
	Port    int           `mapstructure:"port"`
	Timeout time.Duration `mapstructure:"timeout"`
	Verbose bool          `mapstructure:"verbose"`
}

var testDefaults = []byte(`
service:
  name: widget
  port: 80
  timeout: 30s
  verbose: false
tags: []
labels: {}
listen: 0.0.0.0:0
`)

func newTestLoader() *Loader[testRoot] {
	return New[testRoot](testDefaults)
}

func writeConfig(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func mustLoad(t *testing.T, l *Loader[testRoot], globs, overrides []string) testRoot {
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

	a := writeConfig(t, "service:\n  name: alpha\n")
	b := writeConfig(t, "service:\n  name: beta\n")

	for _, tc := range []struct{ path, want string }{{a, "alpha"}, {b, "beta"}} {
		t.Run(tc.want, func(t *testing.T) {
			t.Parallel()
			l := newTestLoader()
			for range 3 {
				cfg := mustLoad(t, l, []string{tc.path}, nil)
				if cfg.Service.Name != tc.want {
					t.Fatalf("service.name = %q, want %q", cfg.Service.Name, tc.want)
				}
			}
		})
	}
}

// Viper's DecodeHook option replaces its built-in hook rather than adding to it, so passing
// any custom hook silently costs duration and comma-separated-slice parsing. AddrPort is our
// own addition on top.
func TestBuiltInDecodeHooks(t *testing.T) {
	t.Parallel()
	cfg := mustLoad(t, newTestLoader(), nil, nil)

	if cfg.Service.Timeout != 30*time.Second {
		t.Errorf("service.timeout = %v, want 30s", cfg.Service.Timeout)
	}
	if got := cfg.Listen.String(); got != "0.0.0.0:0" {
		t.Errorf("listen = %q, want 0.0.0.0:0", got)
	}
}

// Registered defaulters supply what a literal can't, and outrank the embedded file.
func TestDefaulter(t *testing.T) {
	t.Parallel()
	l := newTestLoader()
	l.AddDefaulter(func() map[string]any {
		return map[string]any{"service.name": "computed", "service.port": 8080}
	})
	cfg := mustLoad(t, l, nil, nil)
	if cfg.Service.Name != "computed" || cfg.Service.Port != 8080 {
		t.Errorf("service = %+v, want the defaulter's values", cfg.Service)
	}
	// A file still beats a computed default.
	cfg = mustLoad(t, l, []string{writeConfig(t, "service:\n  name: fromfile\n")}, nil)
	if cfg.Service.Name != "fromfile" {
		t.Errorf("service.name = %q, want fromfile", cfg.Service.Name)
	}
}

// A file value must beat a default, and a later file must beat an earlier one -- that
// ordering is what makes the ConfigMap-plus-Secret pattern work.
func TestFileMergeOrder(t *testing.T) {
	t.Parallel()
	first := writeConfig(t, "service:\n  name: alpha\n  port: 21\n")
	second := writeConfig(t, "service:\n  name: beta\n")

	cfg := mustLoad(t, newTestLoader(), []string{first, second}, nil)
	if cfg.Service.Name != "beta" {
		t.Errorf("service.name = %q, want beta (later file wins)", cfg.Service.Name)
	}
	if cfg.Service.Port != 21 {
		t.Errorf("service.port = %d, want 21 (earlier file still applies)", cfg.Service.Port)
	}
}

func TestOverrides(t *testing.T) {
	t.Parallel()
	path := writeConfig(t, "service:\n  name: alpha\n")
	l := newTestLoader()

	// A connection URL contains '=' in its query string, which is why only the first one
	// separates key from value.
	url := "postgres://u:p@host/db?sslmode=verify-full&x=1"
	cfg := mustLoad(t, l, []string{path}, []string{
		"service.name=beta",
		"service.port=30",
		"labels.url=" + url,
	})

	if cfg.Service.Name != "beta" {
		t.Errorf("service.name = %q, want beta", cfg.Service.Name)
	}
	// Overrides arrive as strings, so viper's weak typing has to survive our decode hooks.
	if cfg.Service.Port != 30 {
		t.Errorf("service.port = %d, want 30", cfg.Service.Port)
	}
	if cfg.Labels["url"] != url {
		t.Errorf("labels.url = %q, want %q", cfg.Labels["url"], url)
	}

	overridden := l.Overridden()
	for _, key := range []string{"service.name", "service.port", "labels.url"} {
		if !overridden[key] {
			t.Errorf("Overridden() is missing %s", key)
		}
	}
	if overridden["service.timeout"] {
		t.Error("Overridden() contains a key nobody set")
	}

	if _, err := newTestLoader().Load(nil, []string{"service.name"}); err == nil {
		t.Error("Load accepted a malformed override, want an error")
	}
}

// A changed flag counts as overridden, an untouched one does not, even though it's bound.
func TestFlagBinding(t *testing.T) {
	t.Parallel()
	fs := pflag.NewFlagSet("test", pflag.ContinueOnError)
	fs.String("name", "unset", "")
	fs.Int("port", 0, "")
	if err := fs.Parse([]string{"--name=fromflag"}); err != nil {
		t.Fatal(err)
	}

	l := newTestLoader()
	l.BindPFlag("service.name", fs.Lookup("name"))
	l.BindPFlag("service.port", fs.Lookup("port"))

	path := writeConfig(t, "service:\n  name: alpha\n")
	cfg := mustLoad(t, l, []string{path}, nil)
	if cfg.Service.Name != "fromflag" {
		t.Errorf("service.name = %q, want fromflag (changed flag beats file)", cfg.Service.Name)
	}
	if cfg.Service.Port != 80 {
		t.Errorf("service.port = %d, want 80; an unchanged flag should not mask the default", cfg.Service.Port)
	}
	if o := l.Overridden(); !o["service.name"] || o["service.port"] {
		t.Errorf("Overridden() = %v, want service.name only", o)
	}
}

// The override provider is how a database-backed settings layer injects stored values: they
// beat the config file, but yield to anything the user named explicitly.
func TestOverrideProvider(t *testing.T) {
	t.Parallel()
	fs := pflag.NewFlagSet("test", pflag.ContinueOnError)
	fs.String("name", "", "")
	if err := fs.Parse([]string{"--name=fromflag"}); err != nil {
		t.Fatal(err)
	}

	stored := map[string]any{
		"service.name":    "fromdb",
		"service.port":    99,
		"service.verbose": true,
	}
	l := newTestLoader()
	l.BindPFlag("service.name", fs.Lookup("name"))
	l.AddOverrideProvider(func() map[string]any { return stored })

	path := writeConfig(t, "service:\n  name: alpha\n  port: 21\n  verbose: false\n")
	cfg := mustLoad(t, l, []string{path}, []string{"service.port=7"})

	if cfg.Service.Verbose != true {
		t.Error("service.verbose = false, want true (provider beats file)")
	}
	if cfg.Service.Port != 7 {
		t.Errorf("service.port = %d, want 7 (--set beats provider)", cfg.Service.Port)
	}
	if cfg.Service.Name != "fromflag" {
		t.Errorf("service.name = %q, want fromflag (changed flag beats provider)", cfg.Service.Name)
	}

	// Retracting a stored value must fall back to the file, which is why every load builds
	// a fresh viper instead of reusing one.
	delete(stored, "service.verbose")
	cfg, changed, err := l.Reload()
	if err != nil {
		t.Fatalf("Reload: %v", err)
	}
	if !changed {
		t.Error("Reload reported no change after retracting an override")
	}
	if cfg.Service.Verbose != false {
		t.Error("service.verbose = true, want false after retraction")
	}
}

// Automatic environment binding covers every key, and sits below flags and --set but above
// the config file.
func TestEnvBinding(t *testing.T) {
	t.Setenv("WIDGET_SERVICE_NAME", "fromenv")
	t.Setenv("WIDGET_SERVICE_PORT", "9999")
	t.Setenv("WIDGET_SERVICE_TIMEOUT", "90m")
	t.Setenv("WIDGET_TAGS", "a,b")

	l := newTestLoader()
	l.SetEnvPrefix("WIDGET")

	path := writeConfig(t, "service:\n  name: alpha\n  port: 21\n")
	cfg := mustLoad(t, l, []string{path}, nil)

	if cfg.Service.Name != "fromenv" {
		t.Errorf("service.name = %q, want fromenv (env beats file)", cfg.Service.Name)
	}
	if cfg.Service.Port != 9999 {
		t.Errorf("service.port = %d, want 9999", cfg.Service.Port)
	}
	// Env values are strings, so the decode hooks still have to apply.
	if cfg.Service.Timeout != 90*time.Minute {
		t.Errorf("service.timeout = %v, want 90m", cfg.Service.Timeout)
	}
	if len(cfg.Tags) != 2 || cfg.Tags[0] != "a" {
		t.Errorf("tags = %v, want [a b]", cfg.Tags)
	}

	// --set outranks the environment, being the more immediate instruction.
	cfg = mustLoad(t, l, []string{path}, []string{"service.name=fromset"})
	if cfg.Service.Name != "fromset" {
		t.Errorf("service.name = %q, want fromset", cfg.Service.Name)
	}
}

// A failed reload must leave the last good configuration in place, because a caller that
// reloads on a timer can catch a half-written file.
func TestFailedReloadKeepsLastGood(t *testing.T) {
	t.Parallel()
	path := writeConfig(t, "service:\n  name: alpha\n")
	l := newTestLoader()
	l.AddValidator(func(cfg *testRoot, last testRoot) error {
		if cfg.Service.Name == "bad" {
			return errRejected
		}
		return nil
	})
	mustLoad(t, l, []string{path}, nil)

	if err := os.WriteFile(path, []byte("service:\n  name: bad\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, changed, err := l.Reload()
	if err == nil {
		t.Fatal("Reload accepted an invalid config, want an error")
	}
	if changed {
		t.Error("Reload reported a change despite failing")
	}
	if cfg.Service.Name != "alpha" || l.Get().Service.Name != "alpha" {
		t.Errorf("last good config was lost: %q", cfg.Service.Name)
	}
}

// A glob that matches nothing is fine -- it's a conventional location that need not exist.
// A literal path that doesn't exist is a typo worth reporting.
func TestGlobExpansion(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.yaml"), []byte("service:\n  name: alpha\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "b.yaml"), []byte("service:\n  name: beta\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Not *.yaml, so it must be ignored.
	if err := os.WriteFile(filepath.Join(dir, "notes.txt"), []byte("junk"), 0o600); err != nil {
		t.Fatal(err)
	}

	// A directory expands to the *.yaml files inside it, in sorted order.
	cfg := mustLoad(t, newTestLoader(), []string{dir}, nil)
	if cfg.Service.Name != "beta" {
		t.Errorf("service.name = %q, want beta (b.yaml sorts last)", cfg.Service.Name)
	}

	if _, err := newTestLoader().Load([]string{filepath.Join(dir, "none", "*.yaml")}, nil); err != nil {
		t.Errorf("an empty glob should not fail: %v", err)
	}
	if _, err := newTestLoader().Load([]string{filepath.Join(dir, "missing.yaml")}, nil); err == nil {
		t.Error("a missing literal path should fail")
	}
}

var errRejected = errTest("rejected by validator")

type errTest string

func (e errTest) Error() string { return string(e) }

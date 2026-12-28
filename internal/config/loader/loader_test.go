package loader

import (
	"bytes"
	"log/slog"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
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
	Ports   []int             `mapstructure:"ports"`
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
ports: []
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

// Every load builds a fresh viper rather than reusing one, because viper offers no way to
// retract a value. This is the property that pays for it: a key removed from a config file
// has to fall back to the default on reload rather than keeping the value forever.
func TestReloadRetractsRemovedValues(t *testing.T) {
	t.Parallel()
	path := writeConfig(t, "service:\n  name: alpha\n  verbose: true\n")
	l := newTestLoader()

	cfg := mustLoad(t, l, []string{path}, nil)
	if !cfg.Service.Verbose {
		t.Fatal("service.verbose = false, want true from the file")
	}

	if err := os.WriteFile(path, []byte("service:\n  name: alpha\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, changed, err := l.Reload()
	if err != nil {
		t.Fatalf("Reload: %v", err)
	}
	if !changed {
		t.Error("Reload reported no change after a value was removed from the file")
	}
	if cfg.Service.Verbose {
		t.Error("service.verbose = true, want the default false once the file stopped setting it")
	}
	if cfg.Service.Name != "alpha" {
		t.Errorf("service.name = %q, want alpha still", cfg.Service.Name)
	}
}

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

// YAML 1.1 treated on/off/yes/no as booleans and YAML 1.2 doesn't, so a modern parser hands
// them over as strings that strconv.ParseBool rejects. People write them in config files
// regardless, and the resulting type error reads like a bug in the program.
func TestBoolSpellings(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		literal string
		want    bool
	}{
		{"true", true}, {"false", false},
		{"on", true}, {"off", false},
		{"yes", true}, {"no", false},
		{`"on"`, true}, {`"off"`, false},
		{"1", true}, {"0", false},
	} {
		path := writeConfig(t, "service:\n  verbose: "+tc.literal+"\n")
		cfg := mustLoad(t, newTestLoader(), []string{path}, nil)
		if cfg.Service.Verbose != tc.want {
			t.Errorf("verbose: %s -> %v, want %v", tc.literal, cfg.Service.Verbose, tc.want)
		}
	}
	// Genuine nonsense must still fail rather than being coerced to false.
	if _, err := newTestLoader().Load([]string{writeConfig(t, "service:\n  verbose: perhaps\n")}, nil); err == nil {
		t.Error("Load accepted a non-boolean value for a bool field")
	}
}

// A comma-separated value has to reach a slice of any element type, not just []string.
// mapstructure's own hook requires the target to be exactly reflect.SliceOf(source), so
// []int silently arrives as one unparseable element.
func TestStringToSlice(t *testing.T) {
	t.Parallel()
	l := newTestLoader()

	cfg := mustLoad(t, l, nil, []string{"ports=80,443", "tags=a,b"})
	if !slices.Equal(cfg.Ports, []int{80, 443}) {
		t.Errorf("ports = %v, want [80 443]", cfg.Ports)
	}
	if !slices.Equal(cfg.Tags, []string{"a", "b"}) {
		t.Errorf("tags = %v, want [a b]", cfg.Tags)
	}

	// Spaces after the separator are how people actually write these.
	cfg = mustLoad(t, l, nil, []string{"ports=8080, 8443 , 9000"})
	if !slices.Equal(cfg.Ports, []int{8080, 8443, 9000}) {
		t.Errorf("ports = %v, want [8080 8443 9000]", cfg.Ports)
	}

	// A YAML list still works and is unaffected by the hook.
	cfg = mustLoad(t, l, []string{writeConfig(t, "ports: [1, 2, 3]\n")}, nil)
	if !slices.Equal(cfg.Ports, []int{1, 2, 3}) {
		t.Errorf("ports = %v, want [1 2 3]", cfg.Ports)
	}
}

// Decode is how another source layers over the loaded configuration, so a value arriving
// through it must land on the same struct a config file would have produced. The stringly
// typed inputs here are the shape a database or a flag delivers, and they only resolve
// because the decoder matches viper's own weak typing.
func TestDecodeMatchesFileResolution(t *testing.T) {
	t.Parallel()
	l := newTestLoader()
	l.AddValidator(func(cfg *testRoot, last testRoot) error {
		if cfg.Service.Name == "bad" {
			return errRejected
		}
		return nil
	})

	fromFile := mustLoad(t, l, []string{writeConfig(t, `
service:
  timeout: 45s
ports: [80, 443]
tags: [a, b]
listen: 127.0.0.1:9000
`)}, nil)

	// The same values as strings, which is all a settings table or an environment
	// variable can hand back.
	fromDecode, err := l.Decode(map[string]any{
		"service": map[string]any{"timeout": "45s"},
		"ports":   "80,443",
		"tags":    "a,b",
		"listen":  "127.0.0.1:9000",
	})
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}

	if fromDecode.Service.Timeout != fromFile.Service.Timeout {
		t.Errorf("timeout: decode %v, file %v", fromDecode.Service.Timeout, fromFile.Service.Timeout)
	}
	if !slices.Equal(fromDecode.Ports, fromFile.Ports) {
		t.Errorf("ports: decode %v, file %v", fromDecode.Ports, fromFile.Ports)
	}
	if !slices.Equal(fromDecode.Tags, fromFile.Tags) {
		t.Errorf("tags: decode %v, file %v", fromDecode.Tags, fromFile.Tags)
	}
	if fromDecode.Listen != fromFile.Listen {
		t.Errorf("listen: decode %v, file %v", fromDecode.Listen, fromFile.Listen)
	}

	// Decode validates, so a caller cannot persist something that would break the next
	// startup.
	if _, err := l.Decode(map[string]any{"service": map[string]any{"name": "bad"}}); err == nil {
		t.Error("Decode accepted a value the validators reject")
	}

	// Decode must not disturb what was loaded.
	if got := l.Get(); !slices.Equal(got.Ports, fromFile.Ports) {
		t.Errorf("Decode mutated loader state: ports now %v", got.Ports)
	}
}

// The three branches that decide whether a key is real are worth pinning directly: descending
// the struct, stopping at a scalar, and treating a map as open however deep the key goes.
func TestIsKnownKey(t *testing.T) {
	t.Parallel()
	l := newTestLoader()

	for _, tc := range []struct {
		key  string
		want bool
		why  string
	}{
		{"tags", true, "a top-level field"},
		{"service.name", true, "a nested field"},
		{"SERVICE.NAME", true, "keys are case-insensitive"},
		{"service.nmae", false, "a misspelled leaf"},
		{"srvice.name", false, "a misspelled section"},
		{"service", true, "a section is a field too"},
		{"labels.anything", true, "entries of a map are the caller's to name"},
		{"labels.deeply.nested", true, "including below the first level"},
		{"service.name.extra", false, "reaching past a scalar"},
		{"tags.0", false, "a slice is not indexable by key"},
	} {
		if got := l.IsKnownKey(tc.key); got != tc.want {
			t.Errorf("IsKnownKey(%q) = %v, want %v (%s)", tc.key, got, tc.want, tc.why)
		}
	}
}

// A tag on a struct or a map has to cover everything under it. That inheritance is the whole
// point: the value worth hiding is often in a map whose entries nobody declared, so no rule
// based on how a key is spelled could find it.
func TestIsSensitive(t *testing.T) {
	t.Parallel()

	type creds struct {
		User string `mapstructure:"user"`
		Pass string `mapstructure:"pass" sensitive:"true"`
	}
	type vault struct {
		Name    string            `mapstructure:"name"`
		Secrets map[string]string `mapstructure:"secrets" sensitive:"true"`
		Inner   creds             `mapstructure:"inner" sensitive:"true"`
	}
	type root struct {
		Creds creds  `mapstructure:"creds"`
		Vault vault  `mapstructure:"vault"`
		Plain string `mapstructure:"plain"`
	}

	l := New[root](nil)
	for _, tc := range []struct {
		key  string
		want bool
		why  string
	}{
		{"creds.pass", true, "a tagged field"},
		{"CREDS.PASS", true, "keys are case-insensitive"},
		{"creds.user", false, "an untagged sibling"},
		{"plain", false, "an untagged top-level field"},
		{"vault.name", false, "an untagged field beside a tagged one"},
		{"vault.secrets", true, "a tagged map"},
		{"vault.secrets.authorization", true, "an entry nobody declared, under a tagged map"},
		{"vault.inner", true, "a tagged struct"},
		{"vault.inner.user", true, "everything under a tagged struct inherits it"},
		{"creds.passphrase", false, "a prefix match must not be a substring match"},
	} {
		if got := l.IsSensitive(tc.key); got != tc.want {
			t.Errorf("IsSensitive(%q) = %v, want %v (%s)", tc.key, got, tc.want, tc.why)
		}
	}

	if got := len(l.SensitiveKeys()); got != 3 {
		t.Errorf("SensitiveKeys() returned %d keys, want 3: %v", got, l.SensitiveKeys())
	}
}

func TestOverrideSecretsStayOutOfTheLog(t *testing.T) {
	type root struct {
		User string `mapstructure:"user"`
		Pass string `mapstructure:"pass" sensitive:"true"`
	}

	var out bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&out, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })

	_, err := New[root](nil).Load(nil, []string{"user=alice", "PASS=hunter2"})
	if err != nil {
		t.Fatal(err)
	}
	if got := out.String(); !strings.Contains(got, "alice") || strings.Contains(got, "hunter2") {
		t.Errorf("want the user logged and the password not:\n%s", got)
	}
}

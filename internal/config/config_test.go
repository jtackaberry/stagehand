package config

import (
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func writeConfig(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func mustLoad(t *testing.T, globs, overrides []string) Root {
	t.Helper()
	cfg, err := New().Load(globs, overrides)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	return cfg
}

// Every enum in the surface fails startup naming its own key, rather than producing a
// confusing failure later or silently accepting nonsense.
func TestValidation(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, body, wantKey string }{
		{"loglevel", "misc:\n  loglevel: chatty\n", "misc.loglevel"},
		{"database type", "database:\n  type: mysql\n", "database.type"},
		{"search hour out of range", "searchers:\n  hours: [4, 25]\n", "searchers.hours"},
		{"defaults resolution", "defaults:\n  resolutions: [UHD, 4K]\n", "defaults.resolutions"},
		{"defaults resolutions empty", "defaults:\n  resolutions: []\n", "defaults.resolutions"},
		{"defaults dynamic range twice", "defaults:\n  dynamic_range: [HDR, SDR, HDR]\n", "defaults.dynamic_range"},
		// Malformed template syntax.
		{"naming syntax", "naming:\n  code_style: \"s{{.Season\"\n", "naming.code_style"},
		// Valid syntax naming a field that doesn't exist. Parsing alone lets this through,
		// which is why the validator executes the template as well.
		{"naming unknown field", "naming:\n  episode_format: \"{{.Bogus}}\"\n", "naming.episode_format"},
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

// The environment prefix has to be registered, or every STAGEHAND_* variable is ignored.
func TestEnvPrefixIsWired(t *testing.T) {
	t.Setenv("STAGEHAND_MISC_LANGUAGE", "ja")
	cfg := mustLoad(t, nil, nil)
	if cfg.Misc.Language != "ja" {
		t.Errorf("misc.language = %q, want ja from STAGEHAND_MISC_LANGUAGE", cfg.Misc.Language)
	}
}

// A bad value in the environment is the operator's mistake, which the real load reports. The
// defaults that flag help is built from must not see it, or they'd panic as if the binary
// were broken.
func TestDefaultsIgnoreEnvironment(t *testing.T) {
	t.Setenv("STAGEHAND_MISC_LOGLEVEL", "bogus")
	cfg, err := loadDefaults()
	if err != nil {
		t.Fatalf("loadDefaults: %v", err)
	}
	if cfg.Misc.LogLevel != "info" {
		t.Errorf("misc.loglevel = %q, want the default info", cfg.Misc.LogLevel)
	}
	if _, err := New().Load(nil, nil); err == nil {
		t.Error("the real load accepted misc.loglevel=bogus from the environment")
	}
}

// Redaction is driven by a struct tag rather than a list of key names, so the marking lives
// next to the field. The two properties worth pinning: every known credential is covered,
// and nothing innocuous is swept up with them.
func TestSecrets(t *testing.T) {
	t.Parallel()
	secretLoader := New()
	for _, key := range []string{
		"database.postgres.url",
		"misc.proxy.password",
		"providers.thetvdb.pin",
		"searchers.easynews.password",
		"notifiers.email.password",
		"notifiers.jellyfin.api_key",
		"notifiers.webhook.headers",
		// A tag on a map covers its values, which no rule based on key spelling could do.
		"notifiers.webhook.headers.authorization",
	} {
		if !secretLoader.IsSensitive(key) {
			t.Errorf("%s is not marked sensitive", key)
		}
	}
	for _, key := range []string{
		"misc.proxy.username",
		"notifiers.email.username",
		"misc.language",
		"database.sqlite.path",
		"notifiers.webhook.url",
	} {
		if secretLoader.IsSensitive(key) {
			t.Errorf("%s is marked sensitive but shouldn't be", key)
		}
	}

	// Every secret must name a real key, or a renamed field silently stops being redacted.
	for _, key := range secretLoader.SensitiveKeys() {
		if !secretLoader.IsKnownKey(key) {
			t.Errorf("%s is marked sensitive but is not a configuration key", key)
		}
	}
}

// example.yaml is what users copy, so it drifting from the real defaults is a documentation
// bug that nothing else would catch. Every value in it is documented as the default and the
// host-dependent ones are left commented out, so loading it must reproduce Defaults exactly.
func TestExampleMatchesDefaults(t *testing.T) {
	t.Parallel()
	cfg, err := New().Load([]string{filepath.Join("..", "..", "example.yaml")}, nil)
	if err != nil {
		t.Fatalf("example.yaml does not load: %v", err)
	}
	if !reflect.DeepEqual(cfg, Defaults()) {
		t.Errorf("example.yaml has drifted from the defaults.\n got: %+v\nwant: %+v", cfg, Defaults())
	}
}

// Hours are a list of integers now rather than a string to be parsed, so they have to arrive
// intact from a file, from --set, and from the environment.
func TestSearchHours(t *testing.T) {
	want := []int{4, 11, 16, 21}

	t.Run("default", func(t *testing.T) {
		t.Parallel()
		if got := Defaults().Searchers.Hours; !slices.Equal(got, want) {
			t.Errorf("hours = %v, want %v", got, want)
		}
	})
	t.Run("file", func(t *testing.T) {
		t.Parallel()
		cfg := mustLoad(t, []string{writeConfig(t, "searchers:\n  hours: [1, 13]\n")}, nil)
		if got := cfg.Searchers.Hours; !slices.Equal(got, []int{1, 13}) {
			t.Errorf("hours = %v, want [1 13]", got)
		}
	})
	t.Run("set", func(t *testing.T) {
		t.Parallel()
		cfg := mustLoad(t, nil, []string{"searchers.hours=1,13"})
		if got := cfg.Searchers.Hours; !slices.Equal(got, []int{1, 13}) {
			t.Errorf("hours = %v, want [1 13]", got)
		}
	})
	t.Run("env", func(t *testing.T) {
		t.Setenv("STAGEHAND_SEARCHERS_HOURS", "2,14")
		cfg := mustLoad(t, nil, nil)
		if got := cfg.Searchers.Hours; !slices.Equal(got, []int{2, 14}) {
			t.Errorf("hours = %v, want [2 14]", got)
		}
	})
}

// The lists a new series starts from arrive as typed on the command line, in the order given,
// and come out in the series' own spellings.
func TestDefaultsRange(t *testing.T) {
	t.Parallel()
	cfg := mustLoad(t, nil, []string{"defaults.resolutions=hd,uhd", "defaults.dynamic_range=HDR10Plus,sdr"})
	rs, ds, err := cfg.Defaults.Range()
	if err != nil {
		t.Fatal(err)
	}
	if rs.String() != "HD,UHD" || ds.String() != "HDR10+,SDR" {
		t.Errorf("defaults = %s and %s, want HD,UHD and HDR10+,SDR", rs, ds)
	}
}

// The null device can't hold a log file, so it has to switch file logging off instead of
// producing a path underneath it.
func TestLogFileDisabled(t *testing.T) {
	for _, dir := range []string{"", os.DevNull, os.DevNull + "/"} {
		if got := (Misc{LogDir: dir}).LogFile(); got != "" {
			t.Errorf("LogFile() with logdir %q = %q, want empty", dir, got)
		}
	}
}

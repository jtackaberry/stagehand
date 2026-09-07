package config

import (
	"os"
	"path/filepath"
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

// The environment prefix has to be registered, or every STAGEHAND_* variable is ignored.
func TestEnvPrefixIsWired(t *testing.T) {
	t.Setenv("STAGEHAND_MISC_LANGUAGE", "ja")
	cfg := mustLoad(t, nil, nil)
	if cfg.Misc.Language != "ja" {
		t.Errorf("misc.language = %q, want ja from STAGEHAND_MISC_LANGUAGE", cfg.Misc.Language)
	}
}

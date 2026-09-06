package config

import (
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

// structKeys walks Root and returns the dotted config key for every leaf field, so the
// struct can be compared against what viper actually knows about.
func structKeys(t *testing.T, typ reflect.Type, prefix string) (leaves, maps []string) {
	t.Helper()
	for i := range typ.NumField() {
		field := typ.Field(i)
		tag := field.Tag.Get("mapstructure")
		if tag == "" {
			t.Errorf("%s.%s has no mapstructure tag", typ.Name(), field.Name)
			continue
		}
		key := tag
		if prefix != "" {
			key = prefix + "." + tag
		}
		switch field.Type.Kind() {
		case reflect.Struct:
			subLeaves, subMaps := structKeys(t, field.Type, key)
			leaves = append(leaves, subLeaves...)
			maps = append(maps, subMaps...)
		case reflect.Map:
			// A map-valued key defaults to empty, and viper reports one key per entry
			// rather than the key itself, so it legitimately won't appear in AllKeys.
			maps = append(maps, key)
		default:
			leaves = append(leaves, key)
		}
	}
	return leaves, maps
}

// TestSurfaceIsComplete is the guard for a mechanical transcription: the failure mode of
// typing out eighty keys is a mapstructure tag that doesn't match default.yaml, which is
// silent -- the field just keeps its zero value forever. Comparing the struct against the
// keys viper resolved catches it in both directions.
func TestSurfaceIsComplete(t *testing.T) {
	t.Parallel()
	l := New()
	if _, err := l.Load(nil, nil); err != nil {
		t.Fatalf("Load: %v", err)
	}

	viperKeys := l.Viper().AllKeys()
	leaves, mapKeys := structKeys(t, reflect.TypeFor[Root](), "")

	for _, key := range leaves {
		if !slices.Contains(viperKeys, key) {
			t.Errorf("%s is in the struct but has no default; add it to default.yaml or computedDefaults()", key)
		}
	}
	for _, key := range viperKeys {
		if slices.Contains(leaves, key) {
			continue
		}
		// An entry inside a map-valued key, e.g. scoring.modifiers.bluray.
		if slices.ContainsFunc(mapKeys, func(m string) bool { return strings.HasPrefix(key, m+".") }) {
			continue
		}
		t.Errorf("%s has a default but no struct field; check its mapstructure tag", key)
	}
}

// Every default must survive unmarshalling with the value default.yaml claims. Spot-checks
// one key per section, and the types that need a decode hook.
func TestSurfaceDefaults(t *testing.T) {
	t.Parallel()
	cfg := mustLoad(t, New(), nil, nil)

	if cfg.Web.Port != 8088 || cfg.Web.Logging {
		t.Errorf("web = %+v, want port 8088 and logging off", cfg.Web)
	}
	if cfg.Naming.CodeStyle != "s{season:02}e{episode:02}" || !cfg.Naming.Rename {
		t.Errorf("naming = %+v, want the documented code_style and rename on", cfg.Naming)
	}
	// Computed, because it's platform-dependent.
	if cfg.Naming.Separator != separator() {
		t.Errorf("naming.separator = %q, want %q", cfg.Naming.Separator, separator())
	}
	if !slices.Equal(cfg.Providers.Enabled, []string{"thetvdb", "tvmaze"}) {
		t.Errorf("providers.enabled = %v, want [thetvdb tvmaze]", cfg.Providers.Enabled)
	}
	if cfg.Searchers.Hours != "4, 11, 16, 21" || cfg.Searchers.Easynews.Retries != 5 {
		t.Errorf("searchers = %+v, want the documented hours and 5 retries", cfg.Searchers)
	}
	if cfg.Retrievers.Parallel != 1 || cfg.Retrievers.MaxAttempts != 3 {
		t.Errorf("retrievers = %+v, want parallel 1 and max_attempts 3", cfg.Retrievers)
	}
	if cfg.Notifiers.Email.Port != 587 || !cfg.Notifiers.Email.TLS {
		t.Errorf("notifiers.email = %+v, want port 587 and tls on", cfg.Notifiers.Email)
	}
	if cfg.Notifiers.Kodi.Hostname != "localhost" || cfg.Notifiers.Kodi.HTTPPort != 8080 {
		t.Errorf("notifiers.kodi = %+v, want localhost:8080", cfg.Notifiers.Kodi)
	}
	if cfg.Notifiers.Webhook.Method != "POST" {
		t.Errorf("notifiers.webhook.method = %q, want POST", cfg.Notifiers.Webhook.Method)
	}
	// A duration needs a decode hook, and viper.DecodeHook() replaces its built-in one
	// rather than adding to it, so this is what catches that regression.
	if cfg.HTTPCache.TTL != 24*time.Hour {
		t.Errorf("httpcache.ttl = %v, want 24h", cfg.HTTPCache.TTL)
	}
	if cfg.HTTPCache.Dir == "" {
		t.Error("httpcache.dir is empty, want an XDG-derived path")
	}
}

// "off" is a YAML 1.1 boolean and a YAML 1.2 string. httpcache.mode is the one enum in the
// surface that collides with it, so pin the behaviour rather than hope.
func TestModeOffIsAString(t *testing.T) {
	t.Parallel()
	if cfg := mustLoad(t, New(), nil, nil); cfg.HTTPCache.Mode != "off" {
		t.Errorf("default httpcache.mode = %q, want off", cfg.HTTPCache.Mode)
	}
	// Unquoted in a user's own config file, which is how they'll actually write it.
	path := writeConfig(t, "httpcache:\n  mode: off\n")
	if cfg := mustLoad(t, New(), []string{path}, nil); cfg.HTTPCache.Mode != "off" {
		t.Errorf("unquoted httpcache.mode = %q, want off", cfg.HTTPCache.Mode)
	}
}

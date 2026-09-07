package config

import (
	"reflect"
	"slices"
	"strings"
	"testing"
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

// "off" is a YAML 1.1 boolean and a YAML 1.2 string. httpcache.mode is the one enum in the
// surface that collides with it, so pin the behaviour rather than hope.
func TestModeOffIsAString(t *testing.T) {
	t.Parallel()
	if cfg := mustLoad(t, nil, nil); cfg.HTTPCache.Mode != "off" {
		t.Errorf("default httpcache.mode = %q, want off", cfg.HTTPCache.Mode)
	}
	// Unquoted in a user's own config file, which is how they'll actually write it.
	path := writeConfig(t, "httpcache:\n  mode: off\n")
	if cfg := mustLoad(t, []string{path}, nil); cfg.HTTPCache.Mode != "off" {
		t.Errorf("unquoted httpcache.mode = %q, want off", cfg.HTTPCache.Mode)
	}
}
